// Package runs turns inference-perf v0.7.1 result folders into attempt and stage records.
//
// An attempt is one timestamp folder of one job: config.yaml plus stage_<n>_*.json. Its plan, run date and job
// are the three folder names above it.
package runs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/rajatm91/medha/medha/internal/model"
)

const (
	// Skip is the per-request report, about 89 MB per job: never opened, downloaded or unpacked.
	Skip = "per_request_lifecycle_metrics.json"
	// Sizing is the runner's sizing note, relative to the run date folder.
	Sizing = "_run/sizing.txt"
)

var (
	arm = regexp.MustCompile(`^t\d+-\w+$`) // the old layout has an arm folder between setup and day
	// A stage number is written one way only (no leading zeros, at most four digits): with "00" and "000" also
	// read as stage 0, many small files would each become another copy of the real stage 0 in memory.
	lifecycle = regexp.MustCompile(`^stage_(0|[1-9]\d{0,3})_lifecycle_metrics\.json$`)
	// Wanted matches the files of an attempt folder that are read.
	Wanted = regexp.MustCompile(`^(config\.yaml|stage_(0|[1-9]\d{0,3})_(lifecycle|prometheus|session_lifecycle)_metrics\.json)$`)
)

// Attempt is one timestamp folder of one job.
type Attempt struct {
	Model    string          `json:"model"`
	Plan     string          `json:"plan"`
	RunDate  string          `json:"run_date"`
	Job      string          `json:"job"`
	Attempt  string          `json:"attempt"`
	LoadType string          `json:"load_type"` // model.Rate, model.Users or model.Sessions
	Complete bool            `json:"complete"`  // a stage file for every stage config.yaml declares
	Sizing   string          `json:"sizing"`    // the runner's sizing note, set by the caller from ReadSizing
	Config   json.RawMessage `json:"-"`
	Bytes    int             `json:"-"` // size of the result files read: an upper bound on what the attempt holds in memory
	SHA256   string          `json:"sha256"`
	Stages   []model.Stage   `json:"stages,omitempty"`
}

// FindAttempts returns every folder under root (root included) that holds a stage lifecycle file, sorted.
func FindAttempts(root string) ([]string, error) {
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && lifecycle.MatchString(d.Name()) {
			seen[filepath.Dir(p)] = true
		}
		return nil
	})
	out := make([]string, 0, len(seen))
	for d := range seen {
		out = append(out, d)
	}
	sort.Strings(out)
	return out, err
}

// Names holds where an attempt sits: the three folder names above it and its own.
type Names struct{ Plan, RunDate, Job, Attempt string }

// NamesFor reads Names from the path parts ending at the attempt folder. fill supplies "plan", "run_date" and
// "job" when the path is too short to hold them.
func NamesFor(parts []string, fill map[string]string) (Names, error) {
	var p []string
	for _, x := range parts {
		if x != "" && x != "/" && x != "." {
			p = append(p, x)
		}
	}
	at := func(back int) string {
		if len(p) >= back {
			return p[len(p)-back]
		}
		return ""
	}
	n := Names{Attempt: at(1), Job: at(2), RunDate: at(3), Plan: at(4)}
	if arm.MatchString(n.Plan) {
		n.Plan = at(5)
	}
	var missing []string
	for _, f := range []struct {
		key string
		v   *string
	}{{"plan", &n.Plan}, {"run_date", &n.RunDate}, {"job", &n.Job}} {
		if *f.v == "" {
			*f.v = fill[f.key]
		}
		if *f.v == "" {
			missing = append(missing, f.key)
		}
	}
	if len(missing) > 0 {
		m := strings.Join(missing, ", ")
		return n, fmt.Errorf("cannot tell the %s of this run from its folders: give %s", m, m)
	}
	return n, nil
}

type obj = map[string]any

func sub(m obj, keys ...string) obj {
	for _, k := range keys {
		m, _ = m[k].(obj)
	}
	return m
}

func num(m obj, key string) float64 { f, _ := m[key].(float64); return f }

func ptr(m obj, key string) *float64 {
	if f, ok := m[key].(float64); ok {
		return &f
	}
	return nil
}

func latency(m obj) model.Latency {
	out := model.Latency{}
	for k, v := range m {
		if f, ok := v.(float64); ok {
			out[k] = f
		}
	}
	if f, ok := out["median"]; ok {
		out["p50"] = f
	}
	return out
}

var loadTypes = map[string][2]string{
	"trace_session_replay": {model.Sessions, "concurrent_sessions"},
	"concurrent":           {model.Users, "concurrency_level"},
}

// ParseAttempt reads one attempt folder. names overrides what the folder's own path says, for an archive unpacked
// into a scratch folder or a GCS prefix; pass nil to read them from the path.
func ParseAttempt(folder string, names *Names) (*Attempt, error) {
	if names == nil {
		abs, err := filepath.Abs(folder)
		if err != nil {
			return nil, err
		}
		n, err := NamesFor(strings.Split(filepath.ToSlash(abs), "/"), nil)
		if err != nil {
			return nil, err
		}
		names = &n
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, fmt.Errorf("cannot read the folder")
	}
	sum, read, total := sha256.New(), map[string]obj{}, 0
	var raw json.RawMessage
	for _, e := range entries { // ReadDir sorts by name, so the hash does not depend on the file system
		if !e.Type().IsRegular() || !Wanted.MatchString(e.Name()) { // regular files only: a link could lead out of an allowed folder
			continue
		}
		b, err := readCapped(filepath.Join(folder, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %v", e.Name(), err) // the caller shows this: no server path in it
		}
		if total += len(b) + fileCost; total > maxAttempt { // every file is under the limit, but there can be many
			return nil, fmt.Errorf("its result files are larger than %d MB together", maxAttempt>>20)
		}
		sum.Write([]byte(e.Name() + "\x00"))
		sum.Write(b)
		var m obj
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("%s is not JSON: inference-perf v0.7.1 writes these files as JSON", e.Name())
		}
		read[e.Name()] = m
		if e.Name() == "config.yaml" {
			raw = b
		}
	}
	config, ok := read["config.yaml"]
	if !ok {
		return nil, fmt.Errorf("it has no config.yaml")
	}
	load := sub(config, "load")
	lt, known := loadTypes[fmt.Sprint(load["type"])]
	if !known {
		lt = [2]string{model.Rate, "rate"}
	}
	declared, _ := load["stages"].([]any)

	a := &Attempt{Bytes: total, Model: "unknown", Plan: names.Plan, RunDate: names.RunDate, Job: names.Job, Attempt: names.Attempt,
		LoadType: lt[0], Config: raw, SHA256: hex.EncodeToString(sum.Sum(nil))}
	if m, _ := sub(config, "server")["model_name"].(string); m != "" {
		a.Model = m
	}
	var ns []int
	for name := range read {
		if m := lifecycle.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			ns = append(ns, n)
		}
	}
	sort.Ints(ns)
	a.Complete = len(declared) > 0 && len(ns) == len(declared)
	for i, n := range ns {
		a.Complete = a.Complete && n == i
		d := read[fmt.Sprintf("stage_%d_lifecycle_metrics.json", n)]
		ls, okk := sub(d, "load_summary"), sub(d, "successes")
		lat, thr, pt := sub(okk, "latency"), sub(okk, "throughput"), sub(okk, "prompt_tokens")
		s := model.Stage{N: n, RequestedRate: num(ls, "requested_rate"), AchievedRate: num(ls, "achieved_rate"),
			OK: num(okk, "count"), Failed: num(sub(d, "failures"), "count"),
			TTFT: latency(sub(lat, "time_to_first_token")), TPOT: latency(sub(lat, "time_per_output_token")),
			E2E: latency(sub(lat, "request_latency")),
			RPS: num(thr, "requests_per_sec"), InTPS: num(thr, "input_tokens_per_sec"),
			OutTPS: num(thr, "output_tokens_per_sec"), TotalTPS: num(thr, "total_tokens_per_sec"),
			PromptTokens: num(pt, "total"), CachedTokens: num(pt, "cached")}
		if n < len(declared) {
			st, _ := declared[n].(obj)
			s.Load = num(st, lt[1])
		}
		if p := sub(read[fmt.Sprintf("stage_%d_prometheus_metrics.json", n)], "successes"); len(p) > 0 {
			s.Server = &model.Server{KV: latency(sub(p, "kv_cache_usage_percentage")),
				Preemptions: ptr(sub(p, "num_preemptions_total"), "mean"), QueueLen: ptr(sub(p, "queue_len"), "mean"),
				Running: ptr(sub(p, "num_requests_running"), "mean"), QueueTime: ptr(sub(p, "request_queue_time"), "mean"),
				PrefillTime: ptr(sub(p, "request_prefill_time"), "mean"), DecodeTime: ptr(sub(p, "request_decode_time"), "mean"),
				Requests: ptr(p, "count")}
		}
		if ss, ok := read[fmt.Sprintf("stage_%d_session_lifecycle_metrics.json", n)]; ok {
			s.Session = &model.Session{DurationP50: ptr(sub(ss, "session_duration_sec"), "median"),
				TfutP90: ptr(sub(ss, "tfut_sec"), "p90"), SessionsPerS: ptr(ss, "sessions_per_second"),
				KVHitPct: ptr(ss, "kv_cache_hit_percent")}
		}
		a.Stages = append(a.Stages, s)
	}
	return a, nil
}

// maxFile is the largest result file that is read, and maxAttempt the most that all files of one attempt may add
// up to. A stage summary is under ten kilobytes; every file of an attempt is held in memory parsed, so without
// limits one upload could take all the memory the portal has.
const (
	maxFile    = 1 << 20
	maxAttempt = 8 << 20
	fileCost   = 1024    // counted for every file on top of its size: a stage parsed from "{}" still takes memory
	maxSizing  = 4 << 10 // the sizing note is one line, and it is stored with every attempt of its run date
)

// readCapped reads a file of at most maxFile bytes. Its errors carry no path.
func readCapped(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, errors.New("it cannot be opened")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, errors.New("it cannot be read")
	}
	if len(b) > maxFile {
		return nil, fmt.Errorf("it is larger than %d MB", maxFile>>20)
	}
	return b, nil
}

// ReadSizing returns the runner's sizing note of the run an attempt folder belongs to, or "" when there is none.
// The note sits two folders above the attempt, so it is read only when it is a regular file that, with every
// link resolved, lies inside within: a path given at attempt level must not reach above an allowed folder.
func ReadSizing(folder, within string) string {
	real, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return ""
	}
	p, err := filepath.EvalSymlinks(filepath.Join(real, "..", "..", filepath.FromSlash(Sizing)))
	if err != nil {
		return ""
	}
	base, err := filepath.EvalSymlinks(within)
	if err != nil {
		return ""
	}
	if rel, err := filepath.Rel(base, p); err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	if st, err := os.Lstat(p); err != nil || !st.Mode().IsRegular() || st.Size() > maxSizing {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
