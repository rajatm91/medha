// Package runstest builds result trees shaped like the runner's for tests, so no real run folder has to live in
// the repo.
package runstest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// S describes one stage to write. Zero OutTPS and InTPS default to 300 and 1500 tokens per request; zero OK
// defaults to 1000 requests; zero Achieved defaults to the load.
type S struct {
	Load, TTFT90, TPOT90, RPS float64
	OK, Failed, Achieved      float64
	OutTPS, InTPS, Cached     float64
}

// Run describes one attempt to write.
type Run struct {
	Plan, RunDate, Job, Attempt string
	Stages                      []S
	LoadType                    string // inference-perf load type: "poisson" (default), "concurrent", "trace_session_replay"
	Model                       string // default "org/m"
	NoPrometheus                bool
	Sizing                      string
	DropStage                   int // 1-based stage to leave out, 0 for none
}

func lat(p90 float64) map[string]float64 {
	return map[string]float64{"mean": p90 * 0.6, "min": p90 * 0.1, "max": p90 * 2, "median": p90 * 0.5, "p90": p90, "p99": p90 * 1.5}
}

func write(t testing.TB, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err == nil {
		err = os.WriteFile(path, b, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Make writes the attempt under root as <model>/<plan>/<run date>/<job>/<attempt>/ and returns that folder.
func Make(t testing.TB, root string, r Run) string {
	t.Helper()
	if r.Model == "" {
		r.Model = "org/m"
	}
	if r.LoadType == "" {
		r.LoadType = "poisson"
	}
	runDir := filepath.Join(root, r.Model[strings.LastIndex(r.Model, "/")+1:], r.Plan, r.RunDate)
	d := filepath.Join(runDir, r.Job, r.Attempt)
	// The per-request entry is a folder: any attempt to open it as a file fails.
	if err := os.MkdirAll(filepath.Join(d, "per_request_lifecycle_metrics.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	rate := r.LoadType != "concurrent" && r.LoadType != "trace_session_replay"
	var declared []map[string]any
	for n, s := range r.Stages {
		if s.OK == 0 {
			s.OK = 1000
		}
		if s.OutTPS == 0 {
			s.OutTPS = s.RPS * 300
		}
		if s.InTPS == 0 {
			s.InTPS = s.RPS * 1500
		}
		req, ach := s.Load, s.Load
		switch r.LoadType {
		case "trace_session_replay":
			declared = append(declared, map[string]any{"concurrent_sessions": s.Load, "duration": 600.0})
			req, ach = 0, s.RPS
		case "concurrent":
			declared = append(declared, map[string]any{"num_requests": s.Load * 20, "concurrency_level": s.Load, "rate": s.Load * 20, "duration": 1})
			req, ach = s.Load*20, s.RPS
		default:
			declared = append(declared, map[string]any{"rate": s.Load, "duration": 180})
		}
		if rate && s.Achieved != 0 {
			ach = s.Achieved
		}
		if n+1 == r.DropStage {
			continue
		}
		write(t, filepath.Join(d, fmt.Sprintf("stage_%d_lifecycle_metrics.json", n)), map[string]any{
			"load_summary": map[string]any{"count": s.OK + s.Failed, "requested_rate": req, "achieved_rate": ach},
			"successes": map[string]any{"count": s.OK,
				"latency": map[string]any{"time_to_first_token": lat(s.TTFT90), "time_per_output_token": lat(s.TPOT90),
					"request_latency": lat(s.TTFT90 + 300*s.TPOT90)},
				"throughput": map[string]any{"input_tokens_per_sec": s.InTPS, "output_tokens_per_sec": s.OutTPS,
					"total_tokens_per_sec": s.InTPS + s.OutTPS, "requests_per_sec": s.RPS},
				"prompt_tokens": map[string]any{"total": 1500 * s.OK, "cached": s.Cached * 1500 * s.OK}},
			"failures": map[string]any{"count": s.Failed}})
		if !r.NoPrometheus {
			write(t, filepath.Join(d, fmt.Sprintf("stage_%d_prometheus_metrics.json", n)), map[string]any{
				"benchmark_time_seconds": 0, "load_summary": map[string]any{},
				"successes": map[string]any{"count": s.OK * 2, "rate": s.RPS,
					"kv_cache_usage_percentage": map[string]any{"mean": 0.25, "median": 0.28, "p90": 0.33, "p99": 0.35},
					"num_preemptions_total":     map[string]any{"mean": 3}, "queue_len": map[string]any{"mean": 1.5},
					"num_requests_running": map[string]any{"mean": 16}, "request_queue_time": map[string]any{"mean": 0.6},
					"request_prefill_time": map[string]any{"mean": 0.4}, "request_decode_time": map[string]any{"mean": 8.6}},
				"failures": map[string]any{}})
		}
		if r.LoadType == "trace_session_replay" {
			write(t, filepath.Join(d, fmt.Sprintf("stage_%d_session_lifecycle_metrics.json", n)), map[string]any{
				"sessions_per_second": 0.5, "session_duration_sec": map[string]any{"median": 40.0, "p90": 80.0},
				"tfut_sec": map[string]any{"median": 1.0, "p90": 2.5}, "kv_cache_hit_percent": 80.0})
		}
	}
	write(t, filepath.Join(d, "config.yaml"), map[string]any{
		"load": map[string]any{"type": r.LoadType, "stages": declared}, "server": map[string]any{"type": "vllm", "model_name": r.Model}})
	if r.Sizing != "" {
		if err := os.MkdirAll(filepath.Join(runDir, "_run"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "_run", "sizing.txt"), []byte(r.Sizing), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}
