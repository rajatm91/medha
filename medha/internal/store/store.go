// Package store keeps attempts and their stages in one SQLite file.
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/rajatm91/medha/medha/internal/model"
	"github.com/rajatm91/medha/medha/internal/runs"
)

// migrations are applied in order, once each; the count applied is kept in PRAGMA user_version. Append only.
var migrations = []string{
	`CREATE TABLE runs (
		id INTEGER PRIMARY KEY, model TEXT NOT NULL, plan TEXT NOT NULL, run_date TEXT NOT NULL, job TEXT NOT NULL,
		attempt TEXT NOT NULL, load_type TEXT NOT NULL, complete INTEGER NOT NULL, sizing TEXT NOT NULL, config TEXT NOT NULL,
		sha256 TEXT NOT NULL UNIQUE, source TEXT NOT NULL, location TEXT NOT NULL, added_by TEXT NOT NULL, added_at TEXT NOT NULL,
		excluded INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT '');
	 CREATE INDEX runs_by_run ON runs (model, plan, run_date, job);
	 CREATE TABLE stages (run_id INTEGER NOT NULL REFERENCES runs(id), n INTEGER NOT NULL, data TEXT NOT NULL, PRIMARY KEY (run_id, n));`,
}

// Store is the run store. It is safe for concurrent use: one connection serializes every statement.
type Store struct{ db *sql.DB }

// Row is a stored attempt.
type Row struct {
	ID int64 `json:"id"`
	runs.Attempt
	Source   string `json:"source"` // upload, local or gcs
	Location string `json:"location"`
	AddedBy  string `json:"added_by"`
	AddedAt  string `json:"added_at"`
	Excluded bool   `json:"excluded"`
	Reason   string `json:"reason"`
}

// Filter narrows Attempts. Empty fields match everything.
type Filter struct {
	Model, Plan, RunDate string
	IncludeExcluded      bool
}

// Open opens the database file, creating it and its tables when new.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite has one writer; one connection also keeps a multi-statement Add in order
	var done int
	if err := db.QueryRow("PRAGMA user_version").Scan(&done); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	for i := done; i < len(migrations); i++ {
		if _, err := db.Exec(migrations[i] + fmt.Sprintf("; PRAGMA user_version = %d", i+1)); err != nil {
			db.Close()
			return nil, fmt.Errorf("set up %s, step %d: %w", path, i+1, err)
		}
	}
	return &Store{db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Add stores an attempt and its stages. It returns false, and changes nothing, when an attempt with the same
// files (SHA-256) is already stored.
func (s *Store) Add(a *runs.Attempt, source, location, by string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO runs (model, plan, run_date, job, attempt, load_type, complete, sizing, config, sha256, source, location, added_by, added_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT (sha256) DO NOTHING`,
		a.Model, a.Plan, a.RunDate, a.Job, a.Attempt, a.LoadType, a.Complete, a.Sizing, string(a.Config), a.SHA256, source, location, by,
		time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	id, _ := res.LastInsertId()
	for _, st := range a.Stages {
		b, err := json.Marshal(st)
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec("INSERT INTO stages (run_id, n, data) VALUES (?,?,?)", id, st.N, string(b)); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

const columns = "id, model, plan, run_date, job, attempt, load_type, complete, sizing, sha256, source, location, added_by, added_at, excluded, reason"

func (s *Store) rows(where string, args ...any) ([]Row, error) {
	rs, err := s.db.Query("SELECT "+columns+" FROM runs "+where+" ORDER BY model, plan, run_date, job, attempt", args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	out := []Row{}
	for rs.Next() {
		var r Row
		if err := rs.Scan(&r.ID, &r.Model, &r.Plan, &r.RunDate, &r.Job, &r.Attempt.Attempt, &r.LoadType, &r.Complete, &r.Sizing, &r.SHA256,
			&r.Source, &r.Location, &r.AddedBy, &r.AddedAt, &r.Excluded, &r.Reason); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rs.Err()
}

// Listing returns every attempt, excluded ones too, without stages.
func (s *Store) Listing() ([]Row, error) { return s.rows("") }

// Attempts returns the attempts matching the filter, with their stages in stage order.
func (s *Store) Attempts(f Filter) ([]Row, error) {
	var where []string
	var args []any
	for col, v := range map[string]string{"model": f.Model, "plan": f.Plan, "run_date": f.RunDate} {
		if v != "" {
			where, args = append(where, col+" = ?"), append(args, v)
		}
	}
	if !f.IncludeExcluded {
		where = append(where, "excluded = 0")
	}
	clause := ""
	if len(where) > 0 {
		clause = "WHERE " + strings.Join(where, " AND ")
	}
	out, err := s.rows(clause, args...)
	if err != nil {
		return nil, err
	}
	for i := range out {
		rs, err := s.db.Query("SELECT data FROM stages WHERE run_id = ? ORDER BY n", out[i].ID)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var data string
			var st model.Stage
			if err = rs.Scan(&data); err == nil {
				err = json.Unmarshal([]byte(data), &st)
			}
			if err != nil {
				rs.Close()
				return nil, err
			}
			out[i].Stages = append(out[i].Stages, st)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Exclude marks an attempt as left out of every page, with a reason; a nil reason puts it back. It returns
// sql.ErrNoRows when there is no such attempt.
func (s *Store) Exclude(id int64, reason *string) error {
	excluded, why := reason != nil, ""
	if reason != nil {
		why = *reason
	}
	res, err := s.db.Exec("UPDATE runs SET excluded = ?, reason = ? WHERE id = ?", excluded, why, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
