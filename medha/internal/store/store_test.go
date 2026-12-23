package store

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/rajatm91/medha/medha/internal/runs"
	"github.com/rajatm91/medha/medha/internal/runstest"
)

var ladder = []runstest.S{{Load: 10, TTFT90: 0.5, TPOT90: 0.05, RPS: 10}, {Load: 20, TTFT90: 1, TPOT90: 0.08, RPS: 20}}

func attempt(t *testing.T, root, plan, date, job string, n int) *runs.Attempt {
	t.Helper()
	a, err := runs.ParseAttempt(runstest.Make(t, root, runstest.Run{Plan: plan, RunDate: date, Job: job, Attempt: "t1", Stages: ladder[:n],
		LoadType: map[bool]string{true: "trace_session_replay"}[job == "agentic-replay"]}), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestAddReadFilterExclude(t *testing.T) {
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "medha.db")
	s := open(t, db)
	a, b, c := attempt(t, root, "tiered", "d1", "gp-chat", 2), attempt(t, root, "epp", "d1", "gp-chat", 1), attempt(t, root, "tiered", "d2", "agentic-replay", 2)
	for _, x := range []*runs.Attempt{a, b, c} {
		if added, err := s.Add(x, "local", "/data", "me@example.com"); err != nil || !added {
			t.Fatalf("add: %v %v", added, err)
		}
	}
	if added, err := s.Add(a, "upload", "x.tar.gz", "you@example.com"); err != nil || added {
		t.Fatalf("the same files must be stored once: %v %v", added, err)
	}
	all, err := s.Attempts(Filter{})
	if err != nil || len(all) != 3 {
		t.Fatalf("%d rows, %v", len(all), err)
	}
	got, _ := s.Attempts(Filter{Model: "org/m", Plan: "tiered", RunDate: "d1"})
	if len(got) != 1 || !reflect.DeepEqual(got[0].Stages, a.Stages) || got[0].Source != "local" || got[0].AddedBy != "me@example.com" || got[0].AddedAt == "" {
		t.Fatalf("stages must come back as stored, with the first add's source: %+v", got)
	}
	if got, _ = s.Attempts(Filter{RunDate: "d2"}); len(got) != 1 || !reflect.DeepEqual(got[0].Stages, c.Stages) || got[0].LoadType != "sessions" {
		t.Fatalf("session figures must survive the round trip: %+v", got)
	}

	why := "aborted run"
	if err := s.Exclude(all[0].ID, &why); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Attempts(Filter{}); len(got) != 2 {
		t.Fatalf("an excluded attempt must be hidden: %d", len(got))
	}
	if got, _ = s.Attempts(Filter{IncludeExcluded: true}); len(got) != 3 {
		t.Fatalf("unless asked for: %d", len(got))
	}
	list, _ := s.Listing()
	if len(list) != 3 || !list[0].Excluded || list[0].Reason != why || list[0].Stages != nil {
		t.Fatalf("listing: %+v", list[0])
	}
	if err := s.Exclude(all[0].ID, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Attempts(Filter{}); len(got) != 3 {
		t.Fatal("clearing the flag puts the attempt back")
	}
	if err := s.Exclude(999, &why); err != sql.ErrNoRows {
		t.Fatalf("unknown id: %v", err)
	}

	again := open(t, db) // a second opening of the same file sees the rows and does not rerun the set-up
	if got, _ = again.Attempts(Filter{}); len(got) != 3 {
		t.Fatalf("reopened: %d rows", len(got))
	}
}
