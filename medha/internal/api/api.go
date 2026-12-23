// Package api serves the portal: the JSON API under /v1 and the pages.
package api

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rajatm91/medha/medha/internal/sources"
	"github.com/rajatm91/medha/medha/internal/store"
	"github.com/rajatm91/medha/medha/web"
)

// Settings are the operator's choices. FromEnv reads them from the environment.
type Settings struct {
	DB            string   // MEDHA_DB: the SQLite file
	RunRoots      []string // RUN_ROOTS: folders a local path may lie in; empty switches local paths off
	RunBuckets    []string // RUN_BUCKETS: buckets a gs:// path may name; empty switches GCS paths off
	Preparers     []string // PREPARERS and APPROVERS: the platform team's sign-in names
	Approvers     []string
	AuthHeader    string      // AUTH_HEADER: the header the sign-in proxy puts the user's email in
	DevUser       string      // MEDHA_DEV_USER: act as this user without a proxy; only when listening on 127.0.0.1
	UploadToken   string      // UPLOAD_TOKEN: lets a job add runs with "Authorization: Bearer <token>"
	MaxUploadMB   int         // MAX_UPLOAD_MB
	MaxUnpackedMB int         // MAX_UNPACKED_MB
	Host          string      // HOST
	Port          string      // PORT
	GCS           sources.GCS // nil uses Cloud Storage with the service's own identity
}

func list(v string) []string {
	var out []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// FromEnv reads Settings through get (os.Getenv), with the defaults filled in.
func FromEnv(get func(string) string) (Settings, error) {
	or := func(key, def string) string {
		if v := get(key); v != "" {
			return v
		}
		return def
	}
	s := Settings{DB: or("MEDHA_DB", "medha.db"), RunRoots: list(get("RUN_ROOTS")), RunBuckets: list(get("RUN_BUCKETS")),
		Preparers: list(get("PREPARERS")), Approvers: list(get("APPROVERS")), AuthHeader: or("AUTH_HEADER", "X-Forwarded-Email"),
		DevUser: get("MEDHA_DEV_USER"), UploadToken: get("UPLOAD_TOKEN"), Host: or("HOST", "127.0.0.1"), Port: or("PORT", "8080")}
	var err error
	if s.MaxUploadMB, err = strconv.Atoi(or("MAX_UPLOAD_MB", "200")); err != nil || s.MaxUploadMB <= 0 {
		return s, fmt.Errorf("MAX_UPLOAD_MB must be a positive whole number")
	}
	if s.MaxUnpackedMB, err = strconv.Atoi(or("MAX_UNPACKED_MB", "2048")); err != nil || s.MaxUnpackedMB <= 0 {
		return s, fmt.Errorf("MAX_UNPACKED_MB must be a positive whole number")
	}
	return s, nil
}

// Server is the portal. It is an http.Handler.
type Server struct {
	s        Settings
	st       *store.Store
	platform map[string]bool
	h        http.Handler
}

// New opens the store and builds the routes.
func New(s Settings) (*Server, error) {
	if s.DevUser != "" && s.Host != "127.0.0.1" {
		return nil, fmt.Errorf("MEDHA_DEV_USER skips sign-in, so it is refused unless HOST is 127.0.0.1 (HOST is %q)", s.Host)
	}
	if s.AuthHeader == "" {
		s.AuthHeader = "X-Forwarded-Email"
	}
	if s.MaxUploadMB <= 0 {
		s.MaxUploadMB = 200
	}
	if s.MaxUnpackedMB <= 0 {
		s.MaxUnpackedMB = 2048
	}
	st, err := store.Open(s.DB)
	if err != nil {
		return nil, err
	}
	v := &Server{s: s, st: st, platform: map[string]bool{}}
	for _, u := range append(append([]string{s.DevUser}, s.Preparers...), s.Approvers...) { // the dev user is on the team
		if u != "" { // no dev user is the usual case: a caller with no name must not be on the team
			v.platform[strings.ToLower(u)] = true
		}
	}
	static, _ := fs.Sub(web.Static, "static")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/me", v.me)
	mux.HandleFunc("POST /v1/runs", v.addRuns)
	mux.HandleFunc("GET /v1/runs", v.team(v.listRuns))
	mux.HandleFunc("PATCH /v1/runs/{id}", v.team(v.patchRun))
	mux.HandleFunc("GET /v1/benchmarks", v.team(v.benchmarks))
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /benchmarks", func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, static, "benchmarks.html") })
	// The Price list takes this address in the prices stage.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/benchmarks", http.StatusFound) })
	// A page on another site must not be able to add or exclude runs with a signed-in reader's browser.
	v.h = http.NewCrossOriginProtection().Handler(mux)
	return v, nil
}

func (v *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'")
	// With a dev user every request is signed in, so only this machine's own names are answered: a page elsewhere
	// that points its name at 127.0.0.1 would otherwise count as the same site.
	if host, _, err := net.SplitHostPort(r.Host); v.s.DevUser != "" && (err != nil || (host != "127.0.0.1" && host != "localhost")) {
		fail(w, 403, "with MEDHA_DEV_USER set, open the portal as 127.0.0.1 or localhost")
		return
	}
	v.h.ServeHTTP(w, r)
}

// Close closes the store.
func (v *Server) Close() error { return v.st.Close() }

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, status int, format string, a ...any) {
	reply(w, status, map[string]string{"error": fmt.Sprintf(format, a...)})
}

func internal(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err) // the detail stays in the log: it can hold paths
	fail(w, 500, "the service hit an error; see its log")
}

// user returns who is asking: the dev user, or the name the sign-in proxy put in the header. The header is
// trusted, so the service must only be reachable through that proxy.
func (v *Server) user(r *http.Request) string {
	if v.s.DevUser != "" {
		return strings.ToLower(v.s.DevUser)
	}
	u := strings.TrimSpace(r.Header.Get(v.s.AuthHeader))
	return strings.ToLower(u[strings.LastIndex(u, ":")+1:]) // IAP writes "accounts.google.com:<email>"
}

func (v *Server) allowed(w http.ResponseWriter, r *http.Request) (string, bool) {
	u := v.user(r)
	switch {
	case u == "":
		fail(w, 401, "sign in first")
	case !v.platform[u]:
		fail(w, 403, "this is for the platform team: %s is not in PREPARERS or APPROVERS", u)
	default:
		return u, true
	}
	return "", false
}

func (v *Server) team(h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := v.allowed(w, r); ok {
			h(w, r)
		}
	}
}

func (v *Server) me(w http.ResponseWriter, r *http.Request) {
	u := v.user(r)
	out := map[string]any{"user": u, "platform": v.platform[u]}
	if v.platform[u] {
		out["local_paths"], out["gcs_paths"], out["run_buckets"], out["max_upload_mb"] = len(v.s.RunRoots) > 0, len(v.s.RunBuckets) > 0, v.s.RunBuckets, v.s.MaxUploadMB
	}
	reply(w, 200, out)
}

func (v *Server) addRuns(w http.ResponseWriter, r *http.Request) {
	by := ""
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && v.s.UploadToken != "" &&
		subtle.ConstantTimeCompare([]byte(t), []byte(v.s.UploadToken)) == 1 {
		by = "upload-token"
	} else if by, ok = v.allowed(w, r); !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(v.s.MaxUploadMB)<<20)
	field := r.FormValue
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			fail(w, 400, `send {"path": "..."}, with "plan", "run_date" and "job" when the folders do not say them`)
			return
		}
		field = func(k string) string { return body[k] }
	} else if err := r.ParseMultipartForm(8 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		var big *http.MaxBytesError
		if errors.As(err, &big) || strings.Contains(err.Error(), "request body too large") {
			fail(w, 413, "the upload is over %d MB", v.s.MaxUploadMB)
		} else {
			fail(w, 400, "cannot read the form: %v", err)
		}
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	var upload io.Reader
	if f, _, err := r.FormFile("file"); err == nil {
		defer f.Close()
		upload = f
	}
	fill := map[string]string{}
	for _, k := range []string{"plan", "run_date", "job"} {
		if x := strings.TrimSpace(field(k)); x != "" {
			if strings.ContainsAny(x, "/\\") || len(x) > 100 {
				fail(w, 400, "%s must be a short name without slashes", k)
				return
			}
			fill[k] = x
		}
	}
	found, err := sources.Collect(r.Context(), strings.TrimSpace(field("path")), upload, sources.Options{Roots: v.s.RunRoots,
		Buckets: v.s.RunBuckets, Fill: fill, MaxUnpacked: int64(v.s.MaxUnpackedMB) << 20, GCS: v.s.GCS})
	var refused *sources.Refused
	if errors.As(err, &refused) {
		fail(w, refused.Status, "%s", refused.Msg)
		return
	} else if err != nil {
		internal(w, err)
		return
	}
	type line struct {
		Model    string `json:"model"`
		Plan     string `json:"plan"`
		RunDate  string `json:"run_date"`
		Job      string `json:"job"`
		Attempt  string `json:"attempt"`
		Complete bool   `json:"complete"`
		Added    bool   `json:"added"` // false: the same files were already stored
	}
	out := struct {
		Added    int      `json:"added"`
		Already  int      `json:"already"`
		Attempts []line   `json:"attempts"`
		Notes    []string `json:"notes"`
	}{Attempts: []line{}, Notes: append([]string{}, found.Notes...)}
	for _, a := range found.Attempts {
		added, err := v.st.Add(a, found.Source, found.Location, by)
		if err != nil {
			internal(w, err)
			return
		}
		if added {
			out.Added++
		} else {
			out.Already++
		}
		out.Attempts = append(out.Attempts, line{a.Model, a.Plan, a.RunDate, a.Job, a.Attempt, a.Complete, added})
	}
	reply(w, 200, out)
}

func (v *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	rows, err := v.st.Listing()
	if err != nil {
		internal(w, err)
		return
	}
	reply(w, 200, rows)
}

func (v *Server) patchRun(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Excluded *bool  `json:"excluded"`
		Reason   string `json:"reason"`
	}
	if err != nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body) != nil || body.Excluded == nil {
		fail(w, 400, `send {"excluded": true, "reason": "..."} or {"excluded": false}`)
		return
	}
	var reason *string
	if *body.Excluded {
		if body.Reason = strings.TrimSpace(body.Reason); body.Reason == "" || len(body.Reason) > 500 {
			fail(w, 400, "say why the attempt is left out, in at most 500 characters")
			return
		}
		reason = &body.Reason
	}
	switch err := v.st.Exclude(id, reason); {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "no attempt %d", id)
	case err != nil:
		internal(w, err)
	default:
		reply(w, 200, map[string]any{"id": id, "excluded": *body.Excluded})
	}
}

// limit reads a latency limit in seconds: absent gives the default, "none" gives no limit.
func limit(q url.Values, key string, def float64) (*float64, error) {
	switch x := q.Get(key); x {
	case "":
		return &def, nil
	case "none":
		return nil, nil
	default:
		f, err := strconv.ParseFloat(x, 64)
		if err != nil || !(f > 0) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%s must be a number of seconds above 0, or none", key)
		}
		return &f, nil
	}
}

func (v *Server) benchmarks(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query()
	q := Query{Model: p.Get("model"), Runs: p["run"], Job: p.Get("job")}
	var err error
	if q.Limits.TTFT, err = limit(p, "ttft", 3); err == nil {
		q.Limits.TPOT, err = limit(p, "tpot", 0.5)
	}
	if q.Limits.Pct = p.Get("pct"); q.Limits.Pct == "" {
		q.Limits.Pct = "p90"
	}
	if err == nil && q.Limits.Pct != "p50" && q.Limits.Pct != "p90" && q.Limits.Pct != "p99" {
		err = fmt.Errorf("pct must be p50, p90 or p99")
	}
	if err == nil && len(p["share"]) > 0 { // share=gp-chat:60&share=gp-heavy-tail:40
		q.Shares = map[string]float64{}
		for _, pair := range p["share"] {
			at := strings.LastIndex(pair, ":") // the last one: a job name may hold a colon
			f, perr := strconv.ParseFloat(pair[at+1:], 64)
			if at < 1 || perr != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
				err = fmt.Errorf("a share must look like share=gp-chat:60")
				break
			}
			q.Shares[pair[:at]] = f
		}
	}
	if err != nil {
		fail(w, 400, "%v", err)
		return
	}
	all, err := v.st.Listing()
	if err != nil {
		internal(w, err)
		return
	}
	seen, models := map[string]bool{}, []string{}
	for _, row := range all {
		if !row.Excluded && !seen[row.Model] {
			seen[row.Model], models = true, append(models, row.Model)
		}
	}
	view := BuildView(models, nil, q)
	if view.Model != "" {
		rows, err := v.st.Attempts(store.Filter{Model: view.Model})
		if err != nil {
			internal(w, err)
			return
		}
		view = BuildView(models, rows, Query{Model: view.Model, Runs: q.Runs, Job: q.Job, Limits: q.Limits, Shares: q.Shares})
	}
	reply(w, 200, view)
}
