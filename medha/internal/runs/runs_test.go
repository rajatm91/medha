package runs

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rajatm91/medha/medha/internal/model"
	"github.com/rajatm91/medha/medha/internal/runstest"
)

var ladder = []runstest.S{{Load: 10, TTFT90: 0.5, TPOT90: 0.05, RPS: 10}, {Load: 20, TTFT90: 1, TPOT90: 0.08, RPS: 20}, {Load: 30, TTFT90: 4, TPOT90: 0.2, RPS: 27}}

func parse(t *testing.T, dir string) *Attempt {
	t.Helper()
	a, err := ParseAttempt(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestParsesRateJob(t *testing.T) {
	a := parse(t, runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "20261218", Job: "gp-chat", Attempt: "t1", Stages: ladder}))
	if got := [7]any{a.Model, a.Plan, a.RunDate, a.Job, a.Attempt, a.LoadType, a.Complete}; got != [7]any{"org/m", "tiered", "20261218", "gp-chat", "t1", model.Rate, true} {
		t.Fatalf("attempt: %v", got)
	}
	s := a.Stages[1]
	if s.N != 1 || s.Load != 20 || s.OK != 1000 || s.Failed != 0 || s.RPS != 20 || s.RequestedRate != 20 || s.AchievedRate != 20 {
		t.Fatalf("stage: %+v", s)
	}
	if s.TTFT["p90"] != 1 || s.TTFT["p50"] != 0.5 || math.Abs(s.TPOT["p99"]-0.12) > 1e-9 {
		t.Fatalf("latency: %v %v", s.TTFT, s.TPOT)
	}
	if s.InTPS != 30000 || s.OutTPS != 6000 || s.TotalTPS != 36000 {
		t.Fatalf("tokens/s: %+v", s)
	}
}

func TestLoadTypes(t *testing.T) {
	root := t.TempDir()
	u := parse(t, runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-multiturn", Attempt: "t1", LoadType: "concurrent", Stages: []runstest.S{{Load: 64, TTFT90: 1, TPOT90: 0.05, RPS: 4}}}))
	s := parse(t, runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "d", Job: "agentic-replay", Attempt: "t1", LoadType: "trace_session_replay", Stages: []runstest.S{{Load: 8, TTFT90: 1, TPOT90: 0.05, RPS: 3}}}))
	if u.LoadType != model.Users || u.Stages[0].Load != 64 || s.LoadType != model.Sessions || s.Stages[0].Load != 8 {
		t.Fatalf("users %s %v, sessions %s %v", u.LoadType, u.Stages[0].Load, s.LoadType, s.Stages[0].Load)
	}
	ss := s.Stages[0].Session
	if ss == nil || *ss.DurationP50 != 40 || *ss.TfutP90 != 2.5 || *ss.SessionsPerS != 0.5 || *ss.KVHitPct != 80 {
		t.Fatalf("session: %+v", ss)
	}
}

func TestNames(t *testing.T) {
	for _, c := range []struct {
		parts []string
		fill  map[string]string
		want  Names
		err   string
	}{
		{[]string{"x", "qwen", "tiered", "20261218", "gp-chat", "20261218-200741"}, nil, Names{"tiered", "20261218", "gp-chat", "20261218-200741"}, ""},
		{[]string{"tiered", "t1-e", "20261209", "gp-chat", "20261211-010959"}, nil, Names{"tiered", "20261209", "gp-chat", "20261211-010959"}, ""}, // old layout: the arm folder is skipped
		{[]string{"gp-chat", "t1"}, nil, Names{}, "plan, run_date"},
		{[]string{"gp-chat", "t1"}, map[string]string{"plan": "epp", "run_date": "20261218"}, Names{"epp", "20261218", "gp-chat", "t1"}, ""},
		{[]string{"t1"}, map[string]string{"plan": "epp", "run_date": "d", "job": "gp-chat"}, Names{"epp", "d", "gp-chat", "t1"}, ""},
		{[]string{"a", "tiered", "d", "gp-chat", "t1"}, map[string]string{"plan": "ignored"}, Names{"tiered", "d", "gp-chat", "t1"}, ""}, // the path wins over fill
	} {
		got, err := NamesFor(c.parts, c.fill)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%v: error %v, want one naming %q", c.parts, err, c.err)
			}
		} else if err != nil || got != c.want {
			t.Errorf("%v: %v %v, want %v", c.parts, got, err, c.want)
		}
	}
}

func TestIncompleteWhenStageMissing(t *testing.T) {
	a := parse(t, runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder, DropStage: 2}))
	if a.Complete || len(a.Stages) != 2 || a.Stages[0].N != 0 || a.Stages[1].N != 2 {
		t.Fatalf("complete %v, stages %+v", a.Complete, a.Stages)
	}
}

func TestServerAndSessionOptional(t *testing.T) {
	root := t.TempDir()
	with := parse(t, runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder}))
	without := parse(t, runstest.Make(t, root, runstest.Run{Plan: "epp", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder, NoPrometheus: true}))
	sv := with.Stages[0].Server
	if sv == nil || !reflect.DeepEqual(sv.KV, model.Latency{"mean": 0.25, "median": 0.28, "p90": 0.33, "p99": 0.35, "p50": 0.28}) ||
		*sv.Preemptions != 3 || *sv.QueueLen != 1.5 || *sv.Running != 16 || *sv.QueueTime != 0.6 || *sv.PrefillTime != 0.4 || *sv.DecodeTime != 8.6 || *sv.Requests != 2000 {
		t.Fatalf("server: %+v", sv)
	}
	if without.Stages[0].Server != nil || without.Stages[0].Session != nil {
		t.Fatal("a run without the files must have no server or session figures, not zeros")
	}
}

func TestSizingReadFromRunDir(t *testing.T) {
	root := t.TempDir()
	a := runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder, Sizing: "context 65536, 8 pods\n"})
	b := runstest.Make(t, root, runstest.Run{Plan: "epp", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	if got, none := ReadSizing(a, root), ReadSizing(b, root); got != "context 65536, 8 pods" || none != "" {
		t.Fatalf("%q %q", got, none)
	}
	// The note is one line and is stored with every attempt: a long one is not read.
	long := runstest.Make(t, root, runstest.Run{Plan: "direct", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder, Sizing: strings.Repeat("x", 5<<10)})
	if got := ReadSizing(long, root); got != "" {
		t.Fatalf("read a note of %d bytes", len(got))
	}
	// The note is above the attempt: it is not read when that is above the allowed folder, or through a link.
	if got := ReadSizing(a, filepath.Dir(a)); got != "" {
		t.Fatalf("read a note outside the allowed folder: %q", got)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("not yours"), 0o644)
	note := filepath.Join(root, "m", "tiered", "d", "_run", "sizing.txt")
	os.Remove(note)
	os.Symlink(secret, note)
	if got := ReadSizing(a, root); got != "" {
		t.Fatalf("followed a link out of the allowed folder: %q", got)
	}
}

func TestFindAttemptsAndPerRequestNeverOpened(t *testing.T) {
	root := t.TempDir()
	d1 := runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	d2 := runstest.Make(t, root, runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t2", Stages: ladder})
	got, err := FindAttempts(root)
	if err != nil || !reflect.DeepEqual(got, []string{d1, d2}) {
		t.Fatalf("%v %v", got, err)
	}
	parse(t, d1) // the per-request entry is a folder: reading it as a file would fail
}

func TestSameFilesSameSHA(t *testing.T) {
	root := t.TempDir()
	r := runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder}
	a, b := parse(t, runstest.Make(t, filepath.Join(root, "a"), r)), parse(t, runstest.Make(t, filepath.Join(root, "b"), r))
	r.Stages = ladder[:2]
	c := parse(t, runstest.Make(t, filepath.Join(root, "c"), r))
	if a.SHA256 != b.SHA256 || a.SHA256 == c.SHA256 || len(a.SHA256) != 64 {
		t.Fatalf("%s %s %s", a.SHA256, b.SHA256, c.SHA256)
	}
}

func TestOversizedFileIsRefused(t *testing.T) {
	d := runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	os.WriteFile(filepath.Join(d, "stage_0_lifecycle_metrics.json"), []byte("{\"x\":\""+strings.Repeat("a", 1<<20)+"\"}"), 0o644)
	if _, err := ParseAttempt(d, nil); err == nil || !strings.Contains(err.Error(), "stage_0_lifecycle_metrics.json") || !strings.Contains(err.Error(), "1 MB") || strings.Contains(err.Error(), d) {
		t.Fatalf("error %v, want one naming the file and the limit, not the folder", err)
	}
	// Many files, each under the limit: the attempt as a whole has a limit too.
	for i := 0; i < 10; i++ {
		os.WriteFile(filepath.Join(d, fmt.Sprintf("stage_%d_lifecycle_metrics.json", i)), []byte("{\"x\":\""+strings.Repeat("a", 900<<10)+"\"}"), 0o644)
	}
	if _, err := ParseAttempt(d, nil); err == nil || !strings.Contains(err.Error(), "8 MB together") {
		t.Fatalf("error %v, want one naming the limit of the attempt", err)
	}
	// Thousands of empty stage files are a few kilobytes on disk, and a stage in memory each.
	d = runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	for i := 0; i < 8200; i++ {
		os.WriteFile(filepath.Join(d, fmt.Sprintf("stage_%d_lifecycle_metrics.json", i)), []byte("{}"), 0o644)
	}
	if _, err := ParseAttempt(d, nil); err == nil || !strings.Contains(err.Error(), "8 MB together") {
		t.Fatalf("error %v, want the limit of the attempt to count files, not only bytes", err)
	}
}

func TestStageNumbersAreWrittenOneWay(t *testing.T) {
	d := runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	want := parse(t, d)
	for _, alias := range []string{"00", "000", "01", "99999999999999999999"} {
		os.WriteFile(filepath.Join(d, "stage_"+alias+"_lifecycle_metrics.json"), []byte("{}"), 0o644)
	}
	if got := parse(t, d); len(got.Stages) != len(want.Stages) || !got.Complete || got.SHA256 != want.SHA256 {
		t.Fatalf("%d stages, complete %v: another spelling of a stage number must not be read", len(got.Stages), got.Complete)
	}
}

func TestConfigMustBeJSON(t *testing.T) {
	d := runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat", Attempt: "t1", Stages: ladder})
	os.WriteFile(filepath.Join(d, "config.yaml"), []byte("load:\n  type: poisson\n"), 0o644)
	if _, err := ParseAttempt(d, nil); err == nil || !strings.Contains(err.Error(), "config.yaml") {
		t.Fatalf("error %v, want one naming config.yaml", err)
	}
}

func TestRealGemmaFolders(t *testing.T) {
	root := filepath.Join("..", "..", "..", "llm-d-benchmark-reports", "tiered")
	if _, err := os.Stat(root); err != nil {
		t.Skip("the old Gemma result folders are not in this checkout")
	}
	found, err := FindAttempts(root)
	if err != nil || len(found) == 0 {
		t.Fatalf("%v %v", found, err)
	}
	for _, d := range found {
		a := parse(t, d)
		if a.Model != "google/gemma-4-31B-it" || a.Plan != "tiered" || len(a.Stages) == 0 || a.Stages[0].Server != nil {
			t.Errorf("%s: model %q plan %q stages %d", d, a.Model, a.Plan, len(a.Stages))
		}
	}
}
