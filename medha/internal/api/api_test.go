package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"mime/multipart"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rajatm91/medha/medha/internal/runstest"
)

const me = "prep@example.com"

func server(t *testing.T, change func(*Settings)) *Server {
	t.Helper()
	s := Settings{DB: filepath.Join(t.TempDir(), "medha.db"), Preparers: []string{me}, Approvers: []string{"boss@example.com"}, Host: "0.0.0.0"}
	if change != nil {
		change(&s)
	}
	v, err := New(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	return v
}

// suite writes one run date of one plan: a rate job with its knee at 20 req/s, a users job, a probe.
func suite(t *testing.T, root, plan, date string, chatKneeRPS float64) {
	t.Helper()
	runstest.Make(t, root, runstest.Run{Plan: plan, RunDate: date, Job: "gp-chat", Attempt: "t1", Sizing: "8 pods", Stages: []runstest.S{
		{Load: 10, TTFT90: 0.5, TPOT90: 0.05, RPS: 10}, {Load: 20, TTFT90: 1, TPOT90: 0.08, RPS: chatKneeRPS}, {Load: 30, TTFT90: 4, TPOT90: 0.2, RPS: 27}}})
	runstest.Make(t, root, runstest.Run{Plan: plan, RunDate: date, Job: "gp-multiturn", Attempt: "t1", LoadType: "concurrent", Stages: []runstest.S{
		{Load: 32, TTFT90: 1 + chatKneeRPS/1000, TPOT90: 0.05, RPS: 4}, {Load: 64, TTFT90: 2, TPOT90: 0.06, RPS: 6}}})
	runstest.Make(t, root, runstest.Run{Plan: plan, RunDate: date, Job: "shape-512x256", Attempt: "t1", NoPrometheus: true, Stages: []runstest.S{
		{Load: 5, TTFT90: 9 + chatKneeRPS/1000, TPOT90: 0.05, RPS: 5}}})
}

func tgz(t *testing.T, dir string, extra ...*tar.Header) *bytes.Buffer {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		b, _ := os.ReadFile(p)
		tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Typeflag: tar.TypeReg, Size: int64(len(b)), Mode: 0o644})
		tw.Write(b)
		return nil
	})
	for _, h := range extra {
		tw.WriteHeader(h)
	}
	tw.Close()
	gz.Close()
	return &buf
}

type call struct {
	method, path string
	user, token  string
	headers      map[string]string
	form         map[string]string
	file         []byte
	json         string
}

func do(t *testing.T, v *Server, c call) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	ctype := ""
	switch {
	case c.file != nil:
		mw := multipart.NewWriter(&body)
		for k, x := range c.form {
			mw.WriteField(k, x)
		}
		fw, _ := mw.CreateFormFile("file", "run.tar.gz")
		fw.Write(c.file)
		mw.Close()
		ctype = mw.FormDataContentType()
	case c.form != nil:
		vals := url.Values{}
		for k, x := range c.form {
			vals.Set(k, x)
		}
		body.WriteString(vals.Encode())
		ctype = "application/x-www-form-urlencoded"
	case c.json != "":
		body.WriteString(c.json)
		ctype = "application/json"
	}
	r := httptest.NewRequest(c.method, c.path, &body)
	if host := c.headers["Host"]; host != "" {
		r.Host = host
	}
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	if c.user != "" {
		r.Header.Set("X-Forwarded-Email", c.user)
	}
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, x := range c.headers {
		r.Header.Set(k, x)
	}
	w := httptest.NewRecorder()
	v.ServeHTTP(w, r)
	var out map[string]any
	if strings.HasPrefix(w.Body.String(), "{") {
		json.Unmarshal(w.Body.Bytes(), &out)
	} else if strings.HasPrefix(w.Body.String(), "[") {
		var arr []any
		json.Unmarshal(w.Body.Bytes(), &arr)
		out = map[string]any{"list": arr}
	}
	return w.Code, out
}

// at walks a decoded JSON value: at(v, "runs", 0, "jobs", "gp-chat").
func at(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			a, _ := v.([]any)
			if k >= len(a) {
				return nil
			}
			v = a[k]
		}
	}
	return v
}

func TestWhoMayDoWhat(t *testing.T) {
	root := t.TempDir()
	suite(t, root, "tiered", "20261218", 20)
	archive := tgz(t, root).Bytes()
	v := server(t, func(s *Settings) { s.UploadToken = "s3cret-token" })
	for name, c := range map[string]struct {
		call call
		want int
	}{
		"nobody lists runs":           {call{method: "GET", path: "/v1/runs"}, 401},
		"a reader lists runs":         {call{method: "GET", path: "/v1/runs", user: "reader@example.com"}, 403},
		"a reader reads benchmarks":   {call{method: "GET", path: "/v1/benchmarks", user: "reader@example.com"}, 403},
		"a reader adds a run":         {call{method: "POST", path: "/v1/runs", user: "reader@example.com", file: archive}, 403},
		"a wrong token adds a run":    {call{method: "POST", path: "/v1/runs", token: "s3cret-tokeX", file: archive}, 401},
		"the token lists runs":        {call{method: "GET", path: "/v1/runs", token: "s3cret-token"}, 401},
		"the token adds a run":        {call{method: "POST", path: "/v1/runs", token: "s3cret-token", file: archive}, 200},
		"an approver reads":           {call{method: "GET", path: "/v1/benchmarks", user: "Boss@Example.com"}, 200},
		"the IAP form of the name":    {call{method: "GET", path: "/v1/runs", user: "accounts.google.com:" + me}, 200},
		"another site posts for them": {call{method: "POST", path: "/v1/runs", user: me, file: archive, headers: map[string]string{"Sec-Fetch-Site": "cross-site"}}, 403},
		"another site patches":        {call{method: "PATCH", path: "/v1/runs/1", user: me, json: `{"excluded":false}`, headers: map[string]string{"Origin": "https://evil.example", "Host": "medha.example"}}, 403},
		"anyone asks who they are":    {call{method: "GET", path: "/v1/me"}, 200},
	} {
		if code, body := do(t, v, c.call); code != c.want {
			t.Errorf("%s: %d %v, want %d", name, code, body, c.want)
		}
	}
	if _, body := do(t, server(t, nil), call{method: "POST", path: "/v1/runs", token: "", headers: map[string]string{"Authorization": "Bearer "}, file: archive}); body["added"] != nil {
		t.Error("with no UPLOAD_TOKEN set, an empty token must not get in")
	}
	if _, err := New(Settings{DB: filepath.Join(t.TempDir(), "x.db"), DevUser: me, Host: "0.0.0.0"}); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("a dev user on a public address must be refused: %v", err)
	}
	// The dev user is on the platform team without being listed, and is served on this machine's names only:
	// a page on another site that points its own name at 127.0.0.1 must not act as the dev user.
	local := map[string]string{"Host": "127.0.0.1:8080"}
	dev := server(t, func(s *Settings) {
		s.DevUser, s.Host, s.Preparers, s.Approvers = "Dev@Example.com", "127.0.0.1", nil, nil
	})
	if code, body := do(t, dev, call{method: "GET", path: "/v1/me", headers: local}); code != 200 || body["user"] != "dev@example.com" || body["platform"] != true {
		t.Errorf("dev user: %d %v", code, body)
	}
	if code, _ := do(t, dev, call{method: "GET", path: "/v1/runs", headers: map[string]string{"Host": "localhost:8080"}}); code != 200 {
		t.Errorf("the dev user must be on the platform team: %d", code)
	}
	if code, _ := do(t, dev, call{method: "GET", path: "/v1/runs", headers: map[string]string{"Host": "rebound.evil.example:8080"}}); code != 403 {
		t.Errorf("dev mode answered a foreign host name: %d", code)
	}
	if _, body := do(t, v, call{method: "GET", path: "/v1/me", user: "reader@example.com"}); body["run_buckets"] != nil {
		t.Errorf("a reader is told the buckets: %v", body)
	}
	if _, body := do(t, v, call{method: "GET", path: "/v1/me"}); body["platform"] != false || body["run_buckets"] != nil || body["max_upload_mb"] != nil {
		t.Errorf("a caller with no name is on the team: %v", body)
	}
}

func TestAddRunsThenReadBenchmarks(t *testing.T) {
	root := t.TempDir()
	suite(t, root, "tiered", "20261218", 20)
	suite(t, root, "epp", "20261218", 16)
	v := server(t, func(s *Settings) { s.RunRoots = []string{root} })

	code, body := do(t, v, call{method: "POST", path: "/v1/runs", user: me, file: tgz(t, root).Bytes()})
	if code != 200 || body["added"] != 6.0 || body["already"] != 0.0 {
		t.Fatalf("upload: %d %v", code, body)
	}
	// The same attempts by a local path are already stored.
	if code, body = do(t, v, call{method: "POST", path: "/v1/runs", user: me, form: map[string]string{"path": root}}); code != 200 || body["added"] != 0.0 || body["already"] != 6.0 {
		t.Fatalf("same run by path: %d %v", code, body)
	}
	// The design's form of a path input: a JSON body.
	asJSON, _ := json.Marshal(map[string]string{"path": root})
	if code, body = do(t, v, call{method: "POST", path: "/v1/runs", user: me, json: string(asJSON)}); code != 200 || body["already"] != 6.0 {
		t.Fatalf("path as JSON: %d %v", code, body)
	}
	if code, _ = do(t, v, call{method: "POST", path: "/v1/runs", user: me, json: `{"path": 5}`}); code != 400 {
		t.Fatalf("bad JSON body: %d", code)
	}

	code, b := do(t, v, call{method: "GET", path: "/v1/benchmarks", user: me})
	if code != 200 || b["model"] != "org/m" || len(b["available"].([]any)) != 2 || b["job"] != "gp-chat" || b["pct"] != "p90" || b["ttft"] != 3.0 || b["tpot"] != 0.5 {
		t.Fatalf("view: %d %v", code, b)
	}
	if at(b, "runs", 0, "id") != "epp/20261218" || at(b, "runs", 1, "id") != "tiered/20261218" || at(b, "runs", 1, "sizing") != "8 pods" {
		t.Fatalf("runs: %v %v", at(b, "runs", 0, "id"), at(b, "runs", 1, "id"))
	}
	chat := at(b, "runs", 1, "jobs", "gp-chat")
	// Stage 20 passes with a TTFT of 1 s, stage 30 breaks the 3 s limit with 4 s: the knee is two thirds of the way
	// up, at 26.67 req/s. A rate job delivers the rate sent, at the knee stage's 1,800 tokens per request.
	near := func(v any, want float64) bool { f, ok := v.(float64); return ok && math.Abs(f-want) < 1e-6 }
	if at(chat, "knee") != 1.0 || at(chat, "next") != 2.0 || !near(at(chat, "best", "load"), 20+10*2.0/3) || !near(at(chat, "best", "total_tps"), 48000) ||
		!near(at(chat, "best", "rps"), 20+10*2.0/3) || at(chat, "has_server") != true || len(at(chat, "stages").([]any)) != 3 {
		t.Fatalf("gp-chat: %v", chat)
	}
	if at(b, "runs", 1, "jobs", "gp-multiturn", "best", "load") != 64.0 || at(b, "runs", 1, "jobs", "gp-multiturn", "at_last_stage") != true {
		t.Fatalf("users job: %v", at(b, "runs", 1, "jobs", "gp-multiturn"))
	}
	if at(b, "runs", 1, "jobs", "shape-512x256", "best") != nil || at(b, "shape", 0, "in") != 512.0 || at(b, "shape", 0, "out") != 256.0 {
		t.Fatalf("shape: %v", b["shape"])
	}
	// Default shares: equal over the two traffic-like jobs, none for the probe. Blend by hand:
	// 1 / (0.5/48000 + 0.5/10800) tokens/s.
	if at(b, "jobs", 0, "share") != 50.0 || at(b, "jobs", 2, "name") != "shape-512x256" || at(b, "jobs", 2, "share") != 0.0 || at(b, "jobs", 2, "probe") != true {
		t.Fatalf("jobs: %v", b["jobs"])
	}
	want := 1 / (0.5/48000 + 0.5/10800)
	if got := at(b, "runs", 1, "blend", "total_tps").(float64); got < want-1e-6 || got > want+1e-6 {
		t.Fatalf("blend %v, want %v", got, want)
	}
	// The grid for gp-chat: limits a stage meets exactly give that stage, the loosest the last one.
	grid := at(b, "grid", "tiered/20261218").([]any)
	if at(grid, 0, 0, "load") != 10.0 || !near(at(grid, 3, 3, "load"), 20+10*2.0/3) || at(grid, 5, 4, "load") != 30.0 {
		t.Fatalf("grid: %v", grid)
	}
	caveats := strings.Join(func() (s []string) {
		for _, c := range b["caveats"].([]any) {
			s = append(s, c.(string))
		}
		return
	}(), "\n")
	for _, wantText := range []string{"shape-512x256: no stage meets the limits", "gp-multiturn: the highest stage run (64 users) still meets the limits",
		"no model-server figures for shape-512x256", "counted 2.0 times the requests"} {
		if !strings.Contains(caveats, wantText) {
			t.Errorf("caveat missing: %q in\n%s", wantText, caveats)
		}
	}

	// Limits, percentile, run picks and shares from the query.
	_, b = do(t, v, call{method: "GET", path: "/v1/benchmarks?ttft=none&tpot=none&run=tiered/20261218&job=gp-multiturn&share=gp-chat:100&share=shape-512x256:1", user: me})
	if b["ttft"] != nil || len(b["runs"].([]any)) != 1 || b["job"] != "gp-multiturn" || at(b, "runs", 0, "jobs", "gp-chat", "best", "load") != 30.0 || at(b, "runs", 0, "blend", "blocked_by") != nil {
		t.Fatalf("no limits: %v", at(b, "runs", 0, "blend"))
	}
	_, b = do(t, v, call{method: "GET", path: "/v1/benchmarks?share=gp-chat:50&share=shape-512x256:50", user: me})
	if at(b, "runs", 0, "blend", "blocked_by", 0) != "shape-512x256" || at(b, "runs", 0, "blend", "total_tps") != 0.0 {
		t.Fatalf("a shared job with no knee must block the blend: %v", at(b, "runs", 0, "blend"))
	}
	_, b = do(t, v, call{method: "GET", path: "/v1/benchmarks?pct=p50&ttft=0.5", user: me})
	if at(b, "runs", 1, "jobs", "gp-chat", "best", "load") != 20.0 { // p50 is half of p90 in the fixture: 0.5 s at 20 req/s
		t.Fatalf("p50: %v", at(b, "runs", 1, "jobs", "gp-chat", "best"))
	}
	for _, bad := range []string{"ttft=-1", "ttft=abc", "tpot=0", "pct=p95", "share=gp-chat", "share=gp-chat:-5", "ttft=NaN"} {
		if code, _ := do(t, v, call{method: "GET", path: "/v1/benchmarks?" + bad, user: me}); code != 400 {
			t.Errorf("%s: %d, want 400", bad, code)
		}
	}

	// Leaving an attempt out takes it off the page; putting it back restores it.
	_, list := do(t, v, call{method: "GET", path: "/v1/runs", user: me})
	var id float64
	for _, row := range list["list"].([]any) {
		if at(row, "plan") == "tiered" && at(row, "job") == "gp-chat" {
			id = at(row, "id").(float64)
		}
		if at(row, "stages") != nil || at(row, "added_by") != me || at(row, "source") != "upload" {
			t.Fatalf("listing row: %v", row)
		}
	}
	path := fmt.Sprintf("/v1/runs/%d", int(id))
	if code, _ := do(t, v, call{method: "PATCH", path: path, user: me, json: `{"excluded":true}`}); code != 400 {
		t.Errorf("leaving out needs a reason: %d", code)
	}
	if code, _ := do(t, v, call{method: "PATCH", path: path, user: me, json: `{"excluded":true,"reason":"pod restarted mid-run"}`}); code != 200 {
		t.Fatalf("exclude: %d", code)
	}
	_, b = do(t, v, call{method: "GET", path: "/v1/benchmarks", user: me})
	if at(b, "runs", 1, "jobs", "gp-chat") != nil || !strings.Contains(fmt.Sprint(b["caveats"]), "tiered · 20261218: no attempt of gp-chat") {
		t.Fatalf("excluded attempt still shown: %v", b["caveats"])
	}
	do(t, v, call{method: "PATCH", path: path, user: me, json: `{"excluded":false}`})
	if _, b = do(t, v, call{method: "GET", path: "/v1/benchmarks?run=tiered/20261218", user: me}); at(b, "runs", 0, "jobs", "gp-chat") == nil {
		t.Fatal("put back, the attempt must show again")
	}
	if code, _ := do(t, v, call{method: "PATCH", path: "/v1/runs/9999", user: me, json: `{"excluded":false}`}); code != 404 {
		t.Errorf("unknown attempt: %d", code)
	}
}

func TestRefusedInputs(t *testing.T) {
	root := t.TempDir()
	suite(t, root, "tiered", "20261218", 20)
	v := server(t, func(s *Settings) { s.MaxUploadMB = 1 })
	for name, c := range map[string]struct {
		call call
		want int
		text string
	}{
		"paths are off by default": {call{method: "POST", path: "/v1/runs", user: me, form: map[string]string{"path": root}}, 403, "RUN_ROOTS"},
		"GCS is off by default":    {call{method: "POST", path: "/v1/runs", user: me, form: map[string]string{"path": "gs://any/where"}}, 403, "RUN_BUCKETS"},
		"nothing given":            {call{method: "POST", path: "/v1/runs", user: me, form: map[string]string{}}, 400, "give a file"},
		"not an archive":           {call{method: "POST", path: "/v1/runs", user: me, file: []byte("hello")}, 400, "not a .tar.gz"},
		"an archive with a link": {call{method: "POST", path: "/v1/runs", user: me,
			file: tgz(t, root, &tar.Header{Name: "m/tiered/20261218/gp-chat/t1/config.yaml", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}).Bytes()}, 400, "link"},
		"an archive that climbs out": {call{method: "POST", path: "/v1/runs", user: me,
			file: tgz(t, root, &tar.Header{Name: "../../stage_0_lifecycle_metrics.json", Typeflag: tar.TypeReg}).Bytes()}, 400, "leaves the archive"},
		"over the upload cap": {call{method: "POST", path: "/v1/runs", user: me, file: bytes.Repeat([]byte("x"), 2<<20)}, 413, "1 MB"},
		"a name with a slash": {call{method: "POST", path: "/v1/runs", user: me, file: tgz(t, root).Bytes(), form: map[string]string{"plan": "../x"}}, 400, "plan"},
	} {
		code, body := do(t, v, c.call)
		if msg, _ := body["error"].(string); code != c.want || !strings.Contains(msg, c.text) {
			t.Errorf("%s: %d %v, want %d naming %q", name, code, body, c.want, c.text)
		}
	}
	if _, list := do(t, v, call{method: "GET", path: "/v1/runs", user: me}); len(list["list"].([]any)) != 0 {
		t.Fatal("a refused input must store nothing")
	}
}

func TestPagesAreServed(t *testing.T) {
	v := server(t, nil)
	for path, want := range map[string]int{"/benchmarks": 200, "/static/benchmarks.html": 200, "/": 302, "/static/../../go.mod": 404, "/nothing": 404} {
		r := httptest.NewRequest("GET", "http://medha.example"+path, nil)
		r.URL.Path = path
		w := httptest.NewRecorder()
		v.ServeHTTP(w, r)
		if w.Code != want && !(want == 404 && w.Code >= 300 && w.Code < 500) {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}
