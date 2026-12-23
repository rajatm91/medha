package api

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/rajatm91/medha/medha/internal/model"
	"github.com/rajatm91/medha/medha/internal/store"
)

var (
	probe = regexp.MustCompile(`^(shape-|prefix-hit-|gp-chat-sweep$)`) // jobs that test one thing, not traffic: share 0 by default
	shape = regexp.MustCompile(`^shape-(\d+)x(\d+)$`)
	units = map[string]string{model.Rate: "req/s", model.Users: "users", model.Sessions: "sessions"}
)

// Query is what the Benchmarks page asks for.
type Query struct {
	Model  string
	Runs   []string           // "<plan>/<run date>"; empty means every run of the model
	Job    string             // the workload the grid is for; empty means the first traffic-like one
	Limits model.Limits       // the limits in force
	Shares map[string]float64 // nil means equal shares over the traffic-like jobs
}

// RunRef names a run: one pass of the suite, all jobs of one model, plan and run date.
type RunRef struct {
	ID      string `json:"id"` // "<plan>/<run date>"
	Label   string `json:"label"`
	Plan    string `json:"plan"`
	RunDate string `json:"run_date"`
}

// JobInfo describes a workload across the picked runs.
type JobInfo struct {
	Name     string  `json:"name"`
	LoadType string  `json:"load_type"`
	Unit     string  `json:"unit"`
	Probe    bool    `json:"probe"`
	Share    float64 `json:"share"`
}

// JobView is one job in one run: the repeat that speaks for it, with its knee at the limits in force.
type JobView struct {
	*model.Rep
	HasServer bool `json:"has_server"` // the stages carry model-server figures
	SameLoads bool `json:"same_loads"` // its stage loads equal the first picked run's, so stages can be compared one to one
}

// RunView is one picked run.
type RunView struct {
	RunRef
	Sizing string              `json:"sizing"`
	Jobs   map[string]*JobView `json:"jobs"`
	Blend  *model.Mix          `json:"blend"`
}

// ShapeCell is one cell of the input × output grid of shape jobs.
type ShapeCell struct {
	Job  string                 `json:"job"`
	In   int                    `json:"in"`
	Out  int                    `json:"out"`
	Best map[string]*model.Best `json:"best"` // by run id; nil when no knee
}

// View is everything the Benchmarks page draws.
type View struct {
	Models    []string                   `json:"models"`
	Model     string                     `json:"model"`
	TTFT      *float64                   `json:"ttft"`
	TPOT      *float64                   `json:"tpot"`
	Pct       string                     `json:"pct"`
	Available []RunRef                   `json:"available"`
	Jobs      []JobInfo                  `json:"jobs"`
	Job       string                     `json:"job"`
	Runs      []RunView                  `json:"runs"`
	GridTTFT  []float64                  `json:"grid_ttft"`
	GridTPOT  []float64                  `json:"grid_tpot"`
	Grid      map[string][][]*model.Best `json:"grid"` // by run id, [ttft][tpot], for Job
	Shape     []ShapeCell                `json:"shape"`
	Caveats   []string                   `json:"caveats"`
}

type jobTries struct {
	loadType   string
	tries      []model.Try
	incomplete []string
}

func num(f float64) string { return strconv.FormatFloat(f, 'g', 4, 64) }

// BuildView works out the view from the stored attempts of the model asked for (excluded ones already left out).
// models lists every model in the store; an empty q.Model means the first.
func BuildView(models []string, rows []store.Row, q Query) *View {
	v := &View{Model: q.Model, TTFT: q.Limits.TTFT, TPOT: q.Limits.TPOT, Pct: q.Limits.Pct, GridTTFT: model.GridTTFT, GridTPOT: model.GridTPOT,
		Available: []RunRef{}, Jobs: []JobInfo{}, Runs: []RunView{}, Grid: map[string][][]*model.Best{}, Shape: []ShapeCell{}, Caveats: []string{}}
	if v.Pct == "" {
		v.Pct = "p90"
	}
	v.Models = append([]string{}, models...)
	sort.Strings(v.Models)
	if v.Model == "" && len(v.Models) > 0 {
		v.Model = v.Models[0]
	}

	byRun, sizing := map[string]map[string]*jobTries{}, map[string]string{}
	for _, r := range rows {
		if r.Model != v.Model {
			continue
		}
		id := r.Plan + "/" + r.RunDate
		if byRun[id] == nil {
			byRun[id] = map[string]*jobTries{}
			v.Available = append(v.Available, RunRef{ID: id, Label: r.Plan + " · " + r.RunDate, Plan: r.Plan, RunDate: r.RunDate})
		}
		jt := byRun[id][r.Job]
		if jt == nil {
			jt = &jobTries{loadType: r.LoadType}
			byRun[id][r.Job] = jt
		}
		jt.tries = append(jt.tries, model.Try{Name: r.Attempt.Attempt, Complete: r.Complete, Stages: r.Stages})
		if !r.Complete {
			jt.incomplete = append(jt.incomplete, r.Attempt.Attempt)
		}
		if r.Sizing != "" {
			sizing[id] = r.Sizing
		}
	}
	picked := q.Runs
	if len(picked) == 0 {
		for _, a := range v.Available {
			picked = append(picked, a.ID)
		}
	}

	// The jobs of the picked runs, traffic-like ones first.
	loadTypes := map[string]string{}
	for _, id := range picked {
		for job, jt := range byRun[id] {
			loadTypes[job] = jt.loadType
		}
	}
	var names []string
	for j := range loadTypes {
		names = append(names, j)
	}
	sort.Slice(names, func(i, j int) bool {
		if pi, pj := probe.MatchString(names[i]), probe.MatchString(names[j]); pi != pj {
			return pj
		}
		return names[i] < names[j]
	})
	shares, traffic := q.Shares, 0
	for _, j := range names {
		if !probe.MatchString(j) {
			traffic++
		}
	}
	if shares == nil {
		shares = map[string]float64{}
		for _, j := range names {
			if !probe.MatchString(j) {
				shares[j] = 100 / float64(traffic)
			}
		}
	}
	for _, j := range names {
		v.Jobs = append(v.Jobs, JobInfo{Name: j, LoadType: loadTypes[j], Unit: units[loadTypes[j]], Probe: probe.MatchString(j), Share: shares[j]})
	}
	v.Job = q.Job
	if _, ok := loadTypes[v.Job]; !ok && len(names) > 0 {
		v.Job = names[0]
	}

	note := func(format string, a ...any) { v.Caveats = append(v.Caveats, fmt.Sprintf(format, a...)) }
	for i, id := range picked {
		jobs, ok := byRun[id]
		if !ok {
			note("Run %s is not in the store.", id)
			continue
		}
		plan, date, _ := strings.Cut(id, "/")
		rv := RunView{RunRef: RunRef{ID: id, Label: plan + " · " + date, Plan: plan, RunDate: date}, Sizing: sizing[id], Jobs: map[string]*JobView{}}
		bests, noServer := map[string]*model.Best{}, []string{}
		for _, job := range names {
			jt := jobs[job]
			if jt == nil {
				note("%s: no attempt of %s.", rv.Label, job)
				continue
			}
			if len(jt.incomplete) > 0 {
				note("%s, %s: %d incomplete attempt(s) ignored (%s).", rv.Label, job, len(jt.incomplete), strings.Join(jt.incomplete, ", "))
			}
			rep := model.Representative(jt.tries, jt.loadType, q.Limits)
			if rep == nil {
				note("%s: no complete attempt of %s.", rv.Label, job)
				continue
			}
			jv := &JobView{Rep: rep, SameLoads: true}
			for _, s := range rep.Stages {
				jv.HasServer = jv.HasServer || s.Server != nil
			}
			if !jv.HasServer {
				noServer = append(noServer, job)
			}
			if i > 0 && len(v.Runs) > 0 {
				if base := v.Runs[0].Jobs[job]; base != nil {
					jv.SameLoads = len(base.Stages) == len(rep.Stages)
					for k := 0; jv.SameLoads && k < len(rep.Stages); k++ {
						b, s := base.Stages[k].Load, rep.Stages[k].Load
						jv.SameLoads = b == s || (b != 0 && (s-b)/b < 0.01 && (b-s)/b < 0.01)
					}
					if !jv.SameLoads {
						note("%s, %s: stage loads differ from %s, so they are compared at the knee and as curves, not stage by stage.", rv.Label, job, v.Runs[0].Label)
					}
				}
			}
			unit := units[jt.loadType]
			switch {
			case rep.Best == nil:
				note("%s, %s: no stage meets the limits.", rv.Label, job)
			case rep.AtLastStage:
				note("%s, %s: the highest stage run (%s %s) still meets the limits, so the real ceiling is higher.", rv.Label, job, num(rep.Best.Load), unit)
			}
			if len(rep.PassAbove) > 0 {
				note("%s, %s: stage(s) %s meet the limits above stage %d, which does not. They are not counted: the knee is under the first stage that fails.",
					rv.Label, job, strings.Trim(strings.Join(strings.Fields(fmt.Sprint(rep.PassAbove)), ", "), "[]"), rep.Stages[rep.Next].N)
			}
			if len(rep.FailBelow) > 0 {
				note("%s, %s: stage(s) %s below the knee do not meet the limits.", rv.Label, job, strings.Trim(strings.Join(strings.Fields(fmt.Sprint(rep.FailBelow)), ", "), "[]"))
			}
			if len(rep.LeftOut) > 0 {
				note("%s, %s: attempt(s) %s have other stage loads than the latest attempt and are left out.", rv.Label, job, strings.Join(rep.LeftOut, ", "))
			}
			for _, s := range rep.Stages {
				if s.Server != nil && s.Server.Requests != nil && s.OK+s.Failed > 0 && *s.Server.Requests >= 1.5*(s.OK+s.Failed) {
					note("%s, %s: the model server counted %.1f times the requests the load generator sent. Server counts such as preemptions are shown as reported and may be too high by that factor.",
						rv.Label, job, *s.Server.Requests/(s.OK+s.Failed))
					break
				}
			}
			rv.Jobs[job] = jv
			bests[job] = rep.Best
		}
		switch {
		case len(noServer) == len(rv.Jobs) && len(noServer) > 0:
			note("%s: no model-server figures recorded (KV cache utilization, preemptions).", rv.Label)
		case len(noServer) > 0:
			note("%s: no model-server figures for %s.", rv.Label, strings.Join(noServer, ", "))
		}
		rv.Blend = model.MixOf(bests, shares)

		if jt := jobs[v.Job]; jt != nil {
			grid := make([][]*model.Best, len(model.GridTTFT))
			for a, ttft := range model.GridTTFT {
				grid[a] = make([]*model.Best, len(model.GridTPOT))
				for b, tpot := range model.GridTPOT {
					if rep := model.Representative(jt.tries, jt.loadType, model.Limits{TTFT: &ttft, TPOT: &tpot, Pct: q.Limits.Pct}); rep != nil {
						grid[a][b] = rep.Best
					}
				}
			}
			v.Grid[id] = grid
		}
		v.Runs = append(v.Runs, rv)
	}

	for _, job := range names {
		m := shape.FindStringSubmatch(job)
		if m == nil {
			continue
		}
		c := ShapeCell{Job: job, Best: map[string]*model.Best{}}
		c.In, _ = strconv.Atoi(m[1])
		c.Out, _ = strconv.Atoi(m[2])
		for _, rv := range v.Runs {
			if jv := rv.Jobs[job]; jv != nil {
				c.Best[rv.ID] = jv.Best
			}
		}
		v.Shape = append(v.Shape, c)
	}
	sort.Slice(v.Shape, func(i, j int) bool {
		if v.Shape[i].In != v.Shape[j].In {
			return v.Shape[i].In < v.Shape[j].In
		}
		return v.Shape[i].Out < v.Shape[j].Out
	})
	return v
}
