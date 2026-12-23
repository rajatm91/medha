package model_test

import (
	"math"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"testing"

	. "github.com/rajatm91/medha/medha/internal/model"
	"github.com/rajatm91/medha/medha/internal/runs"
	"github.com/rajatm91/medha/medha/internal/runstest"
)

func f(v float64) *float64 { return &v }

var std = Limits{TTFT: f(3), TPOT: f(0.5)}

// st is a stage that passes the Standard limits unless a field is overridden.
func st(load, rps float64) Stage {
	return Stage{Load: load, RequestedRate: load, AchievedRate: load, OK: 1000, RPS: rps, InTPS: rps * 1500, OutTPS: rps * 300,
		TotalTPS: rps * 1800, TTFT: Latency{"p50": 0.2, "p90": 1, "p99": 2}, TPOT: Latency{"p50": 0.02, "p90": 0.1, "p99": 0.2}}
}

func with(s Stage, change func(*Stage)) Stage {
	s.TTFT, s.TPOT = Latency{"p50": s.TTFT["p50"], "p90": s.TTFT["p90"], "p99": s.TTFT["p99"]}, Latency{"p50": s.TPOT["p50"], "p90": s.TPOT["p90"], "p99": s.TPOT["p99"]}
	change(&s)
	return s
}

func TestEachConditionFailsAStageAlone(t *testing.T) {
	ok := st(10, 10)
	if !Passes(ok, Rate, std) {
		t.Fatal("the base stage must pass")
	}
	for name, s := range map[string]Stage{
		"TTFT over":     with(ok, func(s *Stage) { s.TTFT["p90"] = 3.01 }),
		"TPOT over":     with(ok, func(s *Stage) { s.TPOT["p90"] = 0.51 }),
		"failures over": with(ok, func(s *Stage) { s.Failed = 11 }), // 11 of 1011 is over 1%
		"rate short":    with(ok, func(s *Stage) { s.AchievedRate = 9.4 }),
	} {
		if Passes(s, Rate, std) {
			t.Errorf("%s: passed", name)
		}
	}
	if !Passes(with(ok, func(s *Stage) { s.Failed = 10 }), Rate, std) { // 10 of 1010 is under 1%
		t.Error("just under 1% failures must pass")
	}
}

// A figure that is not there is not a figure of 0: it must not slip under a limit.
func TestMissingFiguresDoNotPass(t *testing.T) {
	noP99 := st(10, 10)
	delete(noP99.TTFT, "p99")
	if Passes(noP99, Rate, Limits{TTFT: f(3), Pct: "p99"}) {
		t.Error("a stage with no p99 passed a p99 limit")
	}
	noTPOT := st(10, 10)
	noTPOT.TPOT = Latency{}
	if Passes(noTPOT, Rate, std) {
		t.Error("a stage with no TPOT passed a TPOT limit")
	}
	if !Passes(noTPOT, Rate, Limits{TTFT: f(3)}) {
		t.Error("a figure that is not limited need not be there")
	}
	if Passes(Stage{Load: 64}, Users, Limits{}) || Passes(Stage{Load: 64}, Users, std) {
		t.Error("a stage in which no request succeeded passed")
	}
}

func TestLimitsNotAppliedAndPercentile(t *testing.T) {
	slow := with(st(10, 10), func(s *Stage) { s.TTFT["p90"], s.TPOT["p90"] = 60, 9 })
	if !Passes(slow, Rate, Limits{}) {
		t.Error("nil limits (the Batch tier) must not be applied")
	}
	if Passes(slow, Rate, Limits{TTFT: f(3)}) || Passes(slow, Rate, Limits{TPOT: f(0.5)}) {
		t.Error("one limit set must still be applied")
	}
	if !Passes(slow, Rate, Limits{TTFT: f(3), TPOT: f(0.5), Pct: "p50"}) || Passes(st(10, 10), Rate, Limits{TTFT: f(1.5), Pct: "p99"}) {
		t.Error("the percentile named must be the one tested")
	}
}

func TestUsersAndSessionsSkipTheRateCondition(t *testing.T) {
	s := with(st(64, 4), func(s *Stage) { s.RequestedRate, s.AchievedRate = 1280, 4.8 }) // a request count, not a rate
	if Passes(s, Rate, std) || !Passes(s, Users, std) || !Passes(with(s, func(s *Stage) { s.RequestedRate = 0 }), Sessions, std) {
		t.Fatal("only rate jobs are held to the requested rate")
	}
}

func TestKnee(t *testing.T) {
	over := func(s *Stage) { s.TTFT["p90"] = 9 }
	if k, n := Knee([]Stage{st(10, 10), st(20, 20), with(st(30, 27), over)}, Rate, std); k != 1 || n != 2 {
		t.Errorf("knee %d next %d, want 1 and 2", k, n)
	}
	if k, _ := Knee([]Stage{with(st(10, 10), over), st(20, 20), with(st(30, 27), over)}, Rate, std); k != 1 {
		t.Errorf("a failing stage below must not hide the knee: %d", k)
	}
	if k, n := Knee([]Stage{with(st(10, 10), over)}, Rate, std); k != -1 || n != -1 {
		t.Errorf("no passing stage: %d %d, want -1", k, n)
	}
	if k, n := Knee([]Stage{st(10, 10), with(st(20, 20), over), st(30, 27)}, Rate, std); k != 0 || n != 1 {
		t.Errorf("a stage that passes above a failing one is not the knee: %d %d", k, n)
	}
	if k, n := Knee([]Stage{st(30, 27), st(10, 10), with(st(20, 20), over)}, Rate, std); k != 1 || n != 2 {
		t.Errorf("stages are taken by rising load, not in file order: %d %d", k, n)
	}
	few := func(s *Stage) { s.OK = 29 }
	if k, n := Knee([]Stage{with(st(1, 1), few), st(10, 10), st(20, 20)}, Rate, std); k != 2 || n != -1 {
		t.Errorf("a stage with too few answers below the knee does not stop it: %d %d", k, n)
	}
}

func TestBestAtLiesBetweenTheTwoStages(t *testing.T) {
	near := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
	// 20 passes with a TTFT of 1 s, 30 breaks the 3 s limit with 5 s: the limit is crossed halfway, at 25.
	// The report's own req/s (16 and 26) include the wait for the last answers, so a rate job goes by the rate
	// sent: 20 and 30 req/s, 25 halfway, at the knee stage's 1,800 tokens per request.
	stages := []Stage{st(10, 10), st(20, 16), with(st(30, 26), func(s *Stage) { s.TTFT["p90"] = 5 })}
	b := BestAt(stages, 1, 2, Rate, std)
	if !near(b.Load, 25) || !near(b.RPS, 25) || !near(b.TotalTPS, 25*1800) || !near(b.InTPS+b.OutTPS, b.TotalTPS) {
		t.Errorf("%+v", b)
	}
	// Requests that failed or were not sent are not delivered: 19.5 req/s sent, 5 of 1,005 failed.
	lost := with(st(20, 16), func(s *Stage) { s.AchievedRate, s.Failed = 19.5, 5 })
	if b = BestAt([]Stage{lost}, 0, -1, Rate, std); !near(b.RPS, 19.5*1000/1005) || !near(b.TotalTPS, 1800*b.RPS) {
		t.Errorf("lost requests: %+v", b)
	}
	// More sent than asked for is chance in the arrivals, not capacity: the rate asked for is the ceiling.
	if b = BestAt([]Stage{with(st(20, 16), func(s *Stage) { s.AchievedRate = 21 })}, 0, -1, Rate, std); b.RPS != 20 {
		t.Errorf("sent more than asked: %+v", b)
	}
	// No rate sent in the report: the report's own figure stands.
	if b = BestAt([]Stage{with(st(20, 16), func(s *Stage) { s.AchievedRate = 0 })}, 0, -1, Users, std); b.RPS != 16 {
		t.Errorf("no rate sent: %+v", b)
	}
	// Nothing to draw a line to: no stage above, too few answers there, or a figure missing there.
	for name, next := range map[string]Stage{"few": with(st(30, 26), func(s *Stage) { s.OK = 5 }), "missing": with(st(30, 26), func(s *Stage) { delete(s.TTFT, "p90") })} {
		if b = BestAt([]Stage{st(20, 20), next}, 0, 1, Rate, std); b.Load != 20 || b.RPS != 20 {
			t.Errorf("%s: %+v", name, b)
		}
	}
	if b = BestAt(stages, 1, -1, Rate, std); b.Load != 20 || BestAt(stages, -1, -1, Rate, std) != nil {
		t.Errorf("%+v", b)
	}
	// Users: more users past the knee add little throughput, and the result follows what was measured.
	users := []Stage{st(100, 20), with(st(200, 22), func(s *Stage) { s.TTFT["p90"] = 5; s.RequestedRate, s.AchievedRate = 0, 0 })}
	users[0].RequestedRate, users[0].AchievedRate = 0, 0
	if b = BestAt(users, 0, 1, Users, std); !near(b.Load, 150) || !near(b.RPS, 21) {
		t.Errorf("users: %+v", b)
	}
	// The next stage delivered less than the knee stage: the knee stage's own throughput stands.
	users[1].RPS, users[1].TotalTPS = 5, 5*1800
	if b = BestAt(users, 0, 1, Users, std); !near(b.Load, 150) || b.RPS != 20 {
		t.Errorf("throughput must not fall below the knee stage: %+v", b)
	}
}

func try(name string, rps ...float64) Try {
	t := Try{Name: name, Complete: true}
	for i, r := range rps {
		s := st(float64(10*(i+1)), math.Abs(r))
		if r < 0 { // a negative rps marks a stage over the limit
			s.TTFT = Latency{"p90": 9}
		}
		s.N = i
		t.Stages = append(t.Stages, s)
	}
	return t
}

func TestRepresentativeIsTheMedianRepeat(t *testing.T) {
	// A users job, so that the repeats differ by the req/s the report gives: a rate job goes by the rate sent.
	r := Representative([]Try{try("t1", 10, 20, -27), try("t3", 10, 18, -27), try("t2", 10, 19, -27)}, Users, std)
	// The knee stage of t2 delivers 19 req/s; the next breaks the 3 s limit with 9 s, a quarter of the way up
	// from 1 s, so the best is 19 + (27 - 19) / 4 = 21 req/s at a load of 22.5.
	near := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
	if r.Attempt != "t2" || r.N != 3 || r.Knee != 1 || r.Next != 2 || !near(r.Best.RPS, 21) || !near(r.Best.TotalTPS, 21*1800) || !near(r.Best.Load, 22.5) || r.AtLastStage {
		t.Fatalf("%+v best %+v", r, r.Best)
	}
	r = Representative([]Try{try("t1", 10, 20, -27), try("t2", 10, 18, -27)}, Users, std)
	if r.Attempt != "t2" || !near(r.Best.RPS, 20.25) {
		t.Fatalf("with two repeats the lower one speaks: %+v", r)
	}
	// Knees at different stages: the range is reported, and a knee at the highest stage says the ceiling is higher.
	r = Representative([]Try{try("t1", 10, -20, -27), try("t2", 10, 20, 27), try("t3", 10, 20, -27)}, Rate, std)
	if r.Attempt != "t3" || *r.Low != 12.5 || *r.High != 30 || r.AtLastStage {
		t.Fatalf("%+v low %v high %v", r, *r.Low, *r.High)
	}
	if r = Representative([]Try{try("t1", 10, 20, 27)}, Rate, std); !r.AtLastStage {
		t.Fatal("the last stage passes: the ceiling was not reached")
	}
}

func TestRepresentativeEdges(t *testing.T) {
	if Representative([]Try{{Name: "t1", Stages: try("x", 10).Stages}}, Rate, std) != nil {
		t.Error("no complete attempt: nil")
	}
	r := Representative([]Try{try("t1", -10, -20), try("t2", -10, -20)}, Rate, std)
	if r == nil || r.Best != nil || r.Knee != -1 || r.Low != nil || r.N != 2 {
		t.Errorf("no passing stage must give no knee, not a panic: %+v", r)
	}
	// A run date resumed with another ladder: only the latest ladder's attempts are repeats.
	other := try("t0", 10, 20, 27, 30)
	r = Representative([]Try{other, try("t1", 10, 20, -27), {Name: "t9", Stages: try("x", 10).Stages}}, Rate, std)
	if r.Attempt != "t1" || r.N != 1 || !reflect.DeepEqual(r.LeftOut, []string{"t0"}) {
		t.Errorf("%+v", r)
	}
	r = Representative([]Try{try("t1", -10, 20, -27)}, Rate, std)
	if !reflect.DeepEqual(r.FailBelow, []int{0}) {
		t.Errorf("fail below: %v", r.FailBelow)
	}
	r = Representative([]Try{try("t1", 10, -20, 27, 28)}, Rate, std)
	if r.Knee != 0 || r.Next != 1 || !reflect.DeepEqual(r.PassAbove, []int{2, 3}) || r.AtLastStage {
		t.Errorf("stages that pass above the first failure are named, not counted: %+v", r)
	}
}

func TestMix(t *testing.T) {
	a, b := &Best{RPS: 30, OutTPS: 10000, TotalTPS: 60000}, &Best{RPS: 60, OutTPS: 3000, TotalTPS: 30000}
	m := MixOf(map[string]*Best{"a": a, "b": b}, map[string]float64{"a": 50, "b": 50})
	// 1 / (0.5/60000 + 0.5/30000) = 40000 tokens/s; each workload gets 20000 of them.
	if math.Abs(m.TotalTPS-40000) > 1e-6 || math.Abs(m.RPS-(20000*30.0/60000+20000*60.0/30000)) > 1e-9 ||
		math.Abs(m.OutTPS-(20000*10000.0/60000+20000*3000.0/30000)) > 1e-9 || m.ScaledFrom != 100 {
		t.Fatalf("%+v", m)
	}
	half := MixOf(map[string]*Best{"a": a, "b": b}, map[string]float64{"a": 25, "b": 25})
	if math.Abs(half.TotalTPS-40000) > 1e-6 || half.ScaledFrom != 50 {
		t.Errorf("shares that do not add to 100 are scaled: %+v", half)
	}
	blocked := MixOf(map[string]*Best{"a": a, "b": nil}, map[string]float64{"a": 50, "b": 50, "c": 0})
	if !reflect.DeepEqual(blocked.BlockedBy, []string{"b"}) || blocked.TotalTPS != 0 {
		t.Errorf("%+v", blocked)
	}
	if free := MixOf(map[string]*Best{"a": a, "b": nil}, map[string]float64{"a": 50, "b": 0}); len(free.BlockedBy) != 0 || free.TotalTPS != 60000 {
		t.Errorf("a workload with no share must not block: %+v", free)
	}
	if MixOf(map[string]*Best{"a": a}, map[string]float64{"a": 0}) != nil {
		t.Error("no shares: nil")
	}
}

// The page and the runner must name the same knee for the same folder at the Standard limits.
func TestAgreesWithBenchPy(t *testing.T) {
	script, _ := filepath.Abs(filepath.Join("..", "..", "..", "pipeline", "lib", "bench.py"))
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	dir := runstest.Make(t, t.TempDir(), runstest.Run{Plan: "tiered", RunDate: "d", Job: "gp-chat-sweep", Attempt: "t1", Stages: []runstest.S{
		{Load: 0.2, TTFT90: 0.3, TPOT90: 0.03, RPS: 0.2}, {Load: 20, TTFT90: 1, TPOT90: 0.08, RPS: 20},
		{Load: 40, TTFT90: 2.5, TPOT90: 0.2, RPS: 39, Failed: 30},                                                  // 30 of 1030 failed: over 1%
		{Load: 60, TTFT90: 2.9, TPOT90: 0.3, RPS: 58}, {Load: 80, TTFT90: 2.9, TPOT90: 0.3, RPS: 70, Achieved: 72}, // sent under 95%
		{Load: 100, TTFT90: 8, TPOT90: 0.6, RPS: 71}}})
	out, err := exec.Command(py, script, "knee", dir).Output()
	if err != nil {
		t.Fatalf("bench.py knee: %v", err)
	}
	m := regexp.MustCompile(`BENCH_CHAT_RATE=([0-9.e+]+)`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("no BENCH_CHAT_RATE in:\n%s", out)
	}
	want, _ := strconv.ParseFloat(string(m[1]), 64)
	a, err := runs.ParseAttempt(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Stage 20 passes, stage 40 lost 2.9% of its requests: the 1% limit is crossed at 26.9, and the stages that
	// pass above it (60) do not count. bench.py prints three significant digits.
	k, n := Knee(a.Stages, a.LoadType, std)
	b := BestAt(a.Stages, k, n, a.LoadType, std)
	if b == nil || a.Stages[k].Load != 20 || a.Stages[n].Load != 40 || math.Abs(b.Load-want) > 0.005*want || want != 26.9 {
		t.Fatalf("knee %d next %d best %+v, bench.py says %v, want 26.9", k, n, b, want)
	}
}
