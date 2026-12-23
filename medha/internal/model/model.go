package model

import (
	"math"
	"sort"
)

// Limits are the latency limits a stage is held to. A nil limit is not applied. Pct names the percentile tested:
// "p50", "p90" or "p99"; empty means "p90".
type Limits struct {
	TTFT *float64 // seconds
	TPOT *float64 // seconds per output token
	Pct  string
}

// The limit grid of the Benchmarks page, in seconds.
var (
	GridTTFT = []float64{0.5, 1, 2, 3, 5, 10}
	GridTPOT = []float64{0.05, 0.1, 0.2, 0.5, 1.0}
)

const (
	maxFailed   = 0.01 // share of requests that may fail
	minAchieved = 0.95 // share of the requested rate a rate job must reach
	minOK       = 30   // answered requests a stage needs before its percentiles are read: under that they are noise
)

// used returns every condition of a stage as a share of its limit: over 1 is broken, +Inf a figure the report
// does not have (a figure that is not in the report is not 0).
func used(s Stage, loadType string, l Limits) []float64 {
	pct := l.Pct
	if pct == "" {
		pct = "p90"
	}
	share := func(v, limit float64) float64 {
		switch {
		case limit > 0:
			return v / limit
		case v <= limit:
			return 0
		}
		return math.Inf(1)
	}
	var u []float64
	for _, f := range []struct {
		limit *float64
		lat   Latency
	}{{l.TTFT, s.TTFT}, {l.TPOT, s.TPOT}} {
		if f.limit == nil {
			continue
		}
		if v, ok := f.lat[pct]; ok {
			u = append(u, share(v, *f.limit))
		} else {
			u = append(u, math.Inf(1))
		}
	}
	u = append(u, share(s.Failed, maxFailed*(s.OK+s.Failed)))
	if loadType == Rate {
		u = append(u, share(minAchieved*s.RequestedRate, s.AchievedRate))
	}
	return u
}

// Passes reports whether a stage meets the limits, lost at most 1% of its requests and, for a rate job, sent at
// least 95% of the rate asked for. The last two stop a stage that met its latency limits by failing or shedding
// requests from counting. A stage with fewer than 30 answered requests does not pass: its percentiles are noise.
// Same rule as `bench.py knee`.
func Passes(s Stage, loadType string, l Limits) bool {
	if s.OK < minOK {
		return false
	}
	for _, u := range used(s, loadType, l) {
		if !(u <= 1) {
			return false
		}
	}
	return true
}

// Knee returns the index of the last stage that passes before the first, by rising load, that does not, and the
// index of that one. A stage that passes above a failing one is not the knee: past the first failure the
// deployment is over its limit, whatever a later stage shows. knee is -1 when no stage passes, next is -1 when
// every stage above the knee is missing: the knee is then the highest stage run.
func Knee(stages []Stage, loadType string, l Limits) (knee, next int) {
	order := make([]int, len(stages))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return stages[order[a]].Load < stages[order[b]].Load })
	knee = -1
	for _, i := range order {
		if Passes(stages[i], loadType, l) {
			knee = i
		} else if knee >= 0 {
			return knee, i
		}
	}
	return knee, -1
}

// BestAt is what the deployment delivers at the knee. The knee lies between the stage that passes and the next
// one, where the first limit is crossed on a straight line between the two: taking the passing stage alone reads
// the capacity low by up to one step of the ladder. Latency bends upward near the knee, so the line crosses the
// limit before the deployment does: the result is on the low side of the real knee, never above it.
// Throughput grows by the same share of what the next stage delivered over the knee stage, and never falls
// below the knee stage's own. For a rate job both are the sustained figures (sustained). It returns nil when
// knee is -1.
func BestAt(stages []Stage, knee, next int, loadType string, l Limits) *Best {
	if knee < 0 {
		return nil
	}
	k := stages[knee]
	rk := sustained(k, loadType)
	f := 1.0 // the knee stage's token rates follow its request rate: tokens per request do not change
	if k.RPS > 0 {
		f = rk / k.RPS
	}
	b := &Best{Load: k.Load, RPS: rk, InTPS: f * k.InTPS, OutTPS: f * k.OutTPS, TotalTPS: f * k.TotalTPS}
	if next < 0 || stages[next].OK < minOK { // too few answers above the knee to draw a line to
		return b
	}
	n, t := stages[next], 1.0
	uk, un := used(k, loadType, l), used(n, loadType, l)
	for i := range uk {
		if un[i] > 1 {
			t = math.Min(t, (1-uk[i])/(un[i]-uk[i]))
		}
	}
	if !(t > 0 && t < 1) {
		return b
	}
	b.Load += t * (n.Load - k.Load)
	lk, ln := k.TotalTPS, n.TotalTPS
	if loadType == Rate {
		lk, ln = rk, sustained(n, loadType)
	}
	if lk > 0 && ln > lk {
		g := 1 + t*(ln-lk)/lk
		b.RPS, b.InTPS, b.OutTPS, b.TotalTPS = g*b.RPS, g*b.InTPS, g*b.OutTPS, g*b.TotalTPS
	}
	return b
}

// sustained is the request rate a stage holds for as long as the load lasts. The report divides the answered
// requests by the time from the first request sent to the last answer received, so the wait for the last
// answers after sending stopped counts as time: a stage whose replies take a third of its length reads a
// quarter low. A rate stage that meets the limits answers requests as fast as they arrive, so its sustained
// rate is the rate sent times the share answered. Jobs with a fixed number of users or sessions keep the
// report's figure: they have no rate sent to go by. The rate sent counts up to the rate asked for: arrivals are
// random, so a stage can send a few percent more than asked, and that is not capacity the limits were tested at.
func sustained(s Stage, loadType string) float64 {
	if loadType != Rate || s.AchievedRate <= 0 || s.OK <= 0 {
		return s.RPS
	}
	sent := s.AchievedRate
	if s.RequestedRate > 0 {
		sent = math.Min(sent, s.RequestedRate)
	}
	return sent * s.OK / (s.OK + s.Failed)
}

// Best is what the deployment delivers at the knee (BestAt).
type Best struct {
	Load     float64 `json:"load"`
	RPS      float64 `json:"rps"`
	InTPS    float64 `json:"in_tps"`
	OutTPS   float64 `json:"out_tps"`
	TotalTPS float64 `json:"total_tps"`
}

// Try is one attempt of a job, as far as the arithmetic needs it.
type Try struct {
	Name     string // the attempt's folder name; later names are later attempts
	Complete bool
	Stages   []Stage
}

func sameLoads(a, b []Stage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Load != b[i].Load {
			return false
		}
	}
	return true
}

// Repeats returns the complete attempts that have the same stage loads as the latest complete one, oldest first,
// and the names of complete attempts left out for having other loads (a run date resumed at another rate).
func Repeats(tries []Try) (used []Try, leftOut []string) {
	var done []Try
	for _, t := range tries {
		if t.Complete {
			done = append(done, t)
		}
	}
	if len(done) == 0 {
		return nil, nil
	}
	sort.SliceStable(done, func(i, j int) bool { return done[i].Name < done[j].Name })
	latest := done[len(done)-1].Stages
	for _, t := range done {
		if sameLoads(t.Stages, latest) {
			used = append(used, t)
		} else {
			leftOut = append(leftOut, t.Name)
		}
	}
	return used, leftOut
}

// Rep is the one attempt that speaks for a job at given limits.
type Rep struct {
	Attempt     string   `json:"attempt"`
	Stages      []Stage  `json:"stages"`
	Knee        int      `json:"knee"` // index into Stages of the last stage that passes, -1 when none does
	Next        int      `json:"next"` // index of the first stage above it that does not pass, -1 when there is none
	Best        *Best    `json:"best"` // at the knee, between those two stages; nil when no stage passes
	N           int      `json:"repeats"`
	Low         *float64 `json:"knee_low"`      // lowest and highest load at the knee among the repeats
	High        *float64 `json:"knee_high"`     // nil when no repeat has a knee
	AtLastStage bool     `json:"at_last_stage"` // the knee is the highest stage run: the real ceiling is higher
	LeftOut     []string `json:"left_out"`
	FailBelow   []int    `json:"fail_below"` // stage numbers under the knee that do not pass
	PassAbove   []int    `json:"pass_above"` // stage numbers above the first failing stage that pass: not counted
}

// Representative finds the knee of every repeat and returns the repeat with the median best requests/s; with an
// even number of repeats, the lower of the middle two. It returns nil when the job has no complete attempt.
func Representative(tries []Try, loadType string, l Limits) *Rep {
	used, leftOut := Repeats(tries)
	if len(used) == 0 {
		return nil
	}
	type scored struct {
		t          Try
		knee, next int
		best       *Best
		rps        float64
	}
	var all []scored
	r := &Rep{N: len(used), LeftOut: leftOut, Knee: -1, Next: -1}
	for _, t := range used {
		sc := scored{t: t}
		sc.knee, sc.next = Knee(t.Stages, loadType, l)
		if sc.best = BestAt(t.Stages, sc.knee, sc.next, loadType, l); sc.best != nil {
			sc.rps = sc.best.RPS
			load := sc.best.Load
			if r.Low == nil || load < *r.Low {
				r.Low = &load
			}
			if r.High == nil || load > *r.High {
				r.High = &load
			}
		}
		all = append(all, sc)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].rps < all[j].rps })
	pick := all[(len(all)-1)/2]
	r.Attempt, r.Stages, r.Knee, r.Next, r.Best = pick.t.Name, pick.t.Stages, pick.knee, pick.next, pick.best
	if pick.knee < 0 {
		return r
	}
	k := pick.t.Stages[pick.knee]
	r.AtLastStage = true
	for _, s := range pick.t.Stages {
		pass := Passes(s, loadType, l)
		if s.Load > k.Load {
			r.AtLastStage = false
			if pass {
				r.PassAbove = append(r.PassAbove, s.N)
			}
		}
		if s.Load < k.Load && !pass {
			r.FailBelow = append(r.FailBelow, s.N)
		}
	}
	return r
}

// Mix is the blended throughput of several workloads sharing one deployment.
type Mix struct {
	TotalTPS   float64  `json:"total_tps"`
	RPS        float64  `json:"rps"`
	OutTPS     float64  `json:"out_tps"`
	ScaledFrom float64  `json:"scaled_from"` // the share total given; shares are scaled to 1
	BlockedBy  []string `json:"blocked_by"`  // workloads with a share and no knee: the mix cannot meet the limits
}

// MixOf averages GPU time per token over workloads, by their share of tokens (the pricing design, section 3):
//
//	mix tokens/s = 1 / Σ(share_i / tokens/s_i at the knee)
//
// It returns nil when no workload has a share. When a workload with a share has no knee, only BlockedBy is set.
func MixOf(bests map[string]*Best, shares map[string]float64) *Mix {
	var total float64
	var jobs []string
	for j, s := range shares {
		if s > 0 {
			total += s
			jobs = append(jobs, j)
		}
	}
	if total == 0 {
		return nil
	}
	sort.Strings(jobs)
	m := &Mix{ScaledFrom: total}
	var inv float64
	for _, j := range jobs {
		if b := bests[j]; b == nil || b.TotalTPS <= 0 {
			m.BlockedBy = append(m.BlockedBy, j)
		} else {
			inv += shares[j] / total / b.TotalTPS
		}
	}
	if len(m.BlockedBy) > 0 {
		return m
	}
	m.TotalTPS = 1 / inv
	for _, j := range jobs {
		b, tokens := bests[j], shares[j]/total*m.TotalTPS // this workload's tokens/s inside the mix
		m.RPS += tokens * b.RPS / b.TotalTPS
		m.OutTPS += tokens * b.OutTPS / b.TotalTPS
	}
	return m
}
