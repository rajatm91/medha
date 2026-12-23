// Package model holds the stage record and the arithmetic on it: the knee, the repeat that speaks for a job, and
// the traffic mix. It does no I/O and imports nothing else from this module, so other tools can reuse it.
package model

// Load types of a job.
const (
	Rate     = "rate"     // stages ask for requests per second
	Users    = "users"    // stages hold a number of concurrent users
	Sessions = "sessions" // stages hold a number of concurrent sessions
)

// Latency holds one latency figure's statistics in seconds, keyed "mean", "p50", "p90", "p99" and whatever other
// percentiles the report file carried.
type Latency map[string]float64

// Server holds figures only the model server sees, read from the Prometheus report of a stage. A nil field was
// not in the report.
type Server struct {
	KV          Latency  `json:"kv"` // KV cache utilization, a fraction from 0 to 1
	Preemptions *float64 `json:"preemptions"`
	QueueLen    *float64 `json:"queue_len"`
	Running     *float64 `json:"running"`
	QueueTime   *float64 `json:"queue_time"`
	PrefillTime *float64 `json:"prefill_time"`
	DecodeTime  *float64 `json:"decode_time"`
	Requests    *float64 `json:"requests"`
}

// Session holds the per-session figures of a session job's stage.
type Session struct {
	DurationP50  *float64 `json:"duration_p50"`
	TfutP90      *float64 `json:"tfut_p90"`
	SessionsPerS *float64 `json:"sessions_per_s"`
	KVHitPct     *float64 `json:"kv_hit_pct"`
}

// Stage is one load step of one attempt.
type Stage struct {
	N             int      `json:"n"`
	Load          float64  `json:"load"` // requests/s, users or sessions, by the job's load type
	RequestedRate float64  `json:"requested_rate"`
	AchievedRate  float64  `json:"achieved_rate"`
	OK            float64  `json:"ok"`
	Failed        float64  `json:"failed"`
	TTFT          Latency  `json:"ttft"`
	TPOT          Latency  `json:"tpot"`
	E2E           Latency  `json:"e2e"`
	RPS           float64  `json:"rps"` // completed requests per second
	InTPS         float64  `json:"in_tps"`
	OutTPS        float64  `json:"out_tps"`
	TotalTPS      float64  `json:"total_tps"`
	PromptTokens  float64  `json:"prompt_tokens"`
	CachedTokens  float64  `json:"cached_tokens"`
	Server        *Server  `json:"server,omitempty"`
	Session       *Session `json:"session,omitempty"`
}
