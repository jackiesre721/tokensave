// Package store owns the single SQLite database used by all tokensave features:
// command history, recall store, output index (FTS5), event journal and code graph.
package store

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"tokensave/internal/app"
)

type Store struct {
	DB *sql.DB
	mu sync.Mutex
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS history(
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts INTEGER NOT NULL,
		project TEXT,
		agent TEXT,
		original_cmd TEXT,
		run_cmd TEXT,
		raw_bytes INTEGER,
		out_bytes INTEGER,
		in_tokens INTEGER,
		out_tokens INTEGER,
		saved_tokens INTEGER,
		exec_ms INTEGER
	)`,
	`CREATE TABLE IF NOT EXISTS recall(
		hash TEXT PRIMARY KEY,
		ts INTEGER,
		command TEXT,
		bytes INTEGER,
		body BLOB
	)`,
	`CREATE TABLE IF NOT EXISTS sources(
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT,
		session TEXT,
		agent TEXT,
		kind TEXT,
		label TEXT,
		bytes INTEGER,
		chunks INTEGER,
		created_at INTEGER
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sources_proj ON sources(project, session)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
		source_id UNINDEXED, project UNINDEXED, session UNINDEXED, ord UNINDEXED, title, body,
		tokenize='porter unicode61 remove_diacritics 2'
	)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_tri USING fts5(
		source_id UNINDEXED, project UNINDEXED, session UNINDEXED, ord UNINDEXED, body,
		tokenize='trigram'
	)`,
	`CREATE TABLE IF NOT EXISTS events(
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT,
		session TEXT,
		agent TEXT,
		kind TEXT,
		tool TEXT,
		key TEXT,
		path TEXT,
		ok INTEGER,
		exit_code INTEGER,
		bytes INTEGER,
		body TEXT,
		turn INTEGER,
		raw_bytes INTEGER,
		returned_bytes INTEGER,
		created_at INTEGER
	)`,
	`CREATE INDEX IF NOT EXISTS idx_events_session ON events(session, kind, seq)`,
	`CREATE TABLE IF NOT EXISTS acp_sessions(
		session TEXT PRIMARY KEY,
		state TEXT,
		updated_at INTEGER
	)`,
	`CREATE TABLE IF NOT EXISTS gnodes(
		project TEXT, id TEXT, kind TEXT, name TEXT, qualified_name TEXT,
		file_path TEXT, language TEXT, start_line INTEGER, end_line INTEGER,
		signature TEXT, docstring TEXT, is_exported INTEGER,
		PRIMARY KEY(project, id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_gnodes_name ON gnodes(project, name)`,
	`CREATE INDEX IF NOT EXISTS idx_gnodes_file ON gnodes(project, file_path)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS gnodes_fts USING fts5(
		id UNINDEXED, project UNINDEXED, name, qualified_name, signature, docstring,
		tokenize='porter unicode61 remove_diacritics 2'
	)`,
	`CREATE TABLE IF NOT EXISTS gedges(
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT, source TEXT, target TEXT, kind TEXT,
		line INTEGER, file_path TEXT, target_name TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_gedges_src ON gedges(project, source, kind)`,
	`CREATE INDEX IF NOT EXISTS idx_gedges_tgt ON gedges(project, target, kind)`,
	`CREATE INDEX IF NOT EXISTS idx_gedges_tname ON gedges(project, target_name, kind)`,
	`CREATE TABLE IF NOT EXISTS gfiles(
		project TEXT, path TEXT, hash TEXT, language TEXT, size INTEGER,
		mtime INTEGER, nodes INTEGER, edges INTEGER, indexed_at INTEGER,
		PRIMARY KEY(project, path)
	)`,
	`CREATE TABLE IF NOT EXISTS gmeta(
		project TEXT, key TEXT, value TEXT, PRIMARY KEY(project, key)
	)`,
}

var traceSchema = []string{
	`CREATE TABLE IF NOT EXISTS traces(
		trace_id TEXT PRIMARY KEY,
		session TEXT DEFAULT '', project TEXT DEFAULT '', agent TEXT DEFAULT '',
		tool TEXT DEFAULT '', call_id TEXT DEFAULT '', message_id TEXT DEFAULT '',
		started_ns INTEGER DEFAULT 0, ended_ns INTEGER DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_traces_started ON traces(started_ns DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_traces_session ON traces(session, started_ns DESC)`,
	`CREATE TABLE IF NOT EXISTS trace_spans(
		trace_id TEXT NOT NULL, span_id TEXT NOT NULL, parent_span_id TEXT DEFAULT '',
		name TEXT NOT NULL, start_ns INTEGER NOT NULL, end_ns INTEGER NOT NULL,
		duration_ms INTEGER DEFAULT 0, status TEXT DEFAULT '', attrs TEXT DEFAULT '{}',
		PRIMARY KEY(trace_id, span_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_trace_spans_trace ON trace_spans(trace_id, start_ns)`,
}

// Open opens (and migrates) the tokensave database.
func Open() (*Store, error) {
	dir := app.DataDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := app.DBPath()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{DB: db}
	for _, q := range append(schema, traceSchema...) {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrate: %w", err)
		}
	}
	// One-time cleanup for events recorded before the no-increase fix:
	// an index event whose returned bytes exceeded raw never replaced the
	// tool output, so normalize it to zero savings (no "increase" rows).
	_, _ = db.Exec(`UPDATE events SET returned_bytes=raw_bytes WHERE kind='index' AND returned_bytes > raw_bytes`)
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

// ---------- history ----------

type HistoryRow struct {
	TS        int64
	Project   string
	Agent     string
	Original  string
	RunCmd    string
	RawBytes  int
	OutBytes  int
	InTokens  int
	OutTokens int
	Saved     int
	ExecMS    int64
}

func (s *Store) AddHistory(r HistoryRow) error {
	if r.TS == 0 {
		r.TS = time.Now().Unix()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.DB.Exec(`INSERT INTO history(ts,project,agent,original_cmd,run_cmd,raw_bytes,out_bytes,in_tokens,out_tokens,saved_tokens,exec_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		r.TS, r.Project, r.Agent, r.Original, r.RunCmd, r.RawBytes, r.OutBytes, r.RawBytes/4, r.OutBytes/4,
		r.RawBytes/4-r.OutBytes/4, r.ExecMS)
	return err
}

type GainSummary struct {
	Commands   int
	RawBytes   int
	OutBytes   int
	SavedBytes int
	InTokens   int
	OutTokens  int
	SavedTok   int
	Pct        float64
}

func (s *Store) Gain(project string) (GainSummary, error) {
	q := `SELECT COUNT(*), COALESCE(SUM(raw_bytes),0), COALESCE(SUM(out_bytes),0), COALESCE(SUM(in_tokens),0), COALESCE(SUM(out_tokens),0), COALESCE(SUM(saved_tokens),0) FROM history`
	var args []any
	if project != "" {
		q += ` WHERE project=?`
		args = append(args, project)
	}
	var g GainSummary
	err := s.DB.QueryRow(q, args...).Scan(&g.Commands, &g.RawBytes, &g.OutBytes, &g.InTokens, &g.OutTokens, &g.SavedTok)
	g.SavedBytes = g.RawBytes - g.OutBytes
	if g.RawBytes > 0 {
		g.Pct = float64(g.SavedBytes) * 100 / float64(g.RawBytes)
	}
	return g, err
}

// ---------- recall ----------

// PutRecall stores gzipped raw output and returns its hash.
func (s *Store) PutRecall(command, body string) (string, error) {
	sum := sha256.Sum256([]byte(body))
	h := hex.EncodeToString(sum[:])[:12]
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(body)); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO recall(hash,ts,command,bytes,body) VALUES(?,?,?,?,?)`,
		h, time.Now().Unix(), command, len(body), buf.Bytes())
	return h, err
}

func (s *Store) GetRecall(hash string) (string, string, error) {
	var cmd string
	var gz []byte
	err := s.DB.QueryRow(`SELECT command, body FROM recall WHERE hash=?`, hash).Scan(&cmd, &gz)
	if err != nil {
		return "", "", err
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return "", "", err
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	return cmd, string(out), err
}

func (s *Store) RecallCount() int {
	var n int
	s.DB.QueryRow(`SELECT COUNT(*) FROM recall`).Scan(&n)
	return n
}

// ---------- events ----------

type Event struct {
	Seq           int64
	Project       string
	Session       string
	Agent         string
	Kind          string
	Tool          string
	Key           string
	Path          string
	OK            bool
	ExitCode      int
	Bytes         int
	Body          string
	Turn          int
	RawBytes      int
	ReturnedBytes int
	CreatedAt     int64
}

func (s *Store) AddEvent(e Event) (int64, error) {
	if e.CreatedAt == 0 {
		e.CreatedAt = time.Now().Unix()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.DB.Exec(`INSERT INTO events(project,session,agent,kind,tool,key,path,ok,exit_code,bytes,body,turn,raw_bytes,returned_bytes,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.Project, e.Session, e.Agent, e.Kind, e.Tool, e.Key, e.Path, boolInt(e.OK), e.ExitCode, e.Bytes, e.Body, e.Turn, e.RawBytes, e.ReturnedBytes, e.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) RecentEvents(session, project string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if session != "" {
		rows, err = s.DB.Query(`SELECT seq,project,session,agent,kind,COALESCE(tool,''),COALESCE(key,''),COALESCE(path,''),COALESCE(ok,1),COALESCE(exit_code,0),COALESCE(bytes,0),COALESCE(body,''),COALESCE(turn,0),COALESCE(raw_bytes,0),COALESCE(returned_bytes,0),created_at
			FROM events WHERE session=? ORDER BY seq DESC LIMIT ?`, session, limit)
	} else {
		rows, err = s.DB.Query(`SELECT seq,project,session,agent,kind,COALESCE(tool,''),COALESCE(key,''),COALESCE(path,''),COALESCE(ok,1),COALESCE(exit_code,0),COALESCE(bytes,0),COALESCE(body,''),COALESCE(turn,0),COALESCE(raw_bytes,0),COALESCE(returned_bytes,0),created_at
			FROM events WHERE project=? ORDER BY seq DESC LIMIT ?`, project, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var ok int
		if err := rows.Scan(&e.Seq, &e.Project, &e.Session, &e.Agent, &e.Kind, &e.Tool, &e.Key, &e.Path, &ok, &e.ExitCode, &e.Bytes, &e.Body, &e.Turn, &e.RawBytes, &e.ReturnedBytes, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.OK = ok != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) EventBody(seq int64) (Event, error) {
	e := Event{}
	var ok int
	err := s.DB.QueryRow(`SELECT seq,project,session,agent,kind,COALESCE(tool,''),COALESCE(key,''),COALESCE(path,''),COALESCE(ok,1),COALESCE(exit_code,0),COALESCE(bytes,0),COALESCE(body,''),COALESCE(turn,0),COALESCE(raw_bytes,0),COALESCE(returned_bytes,0),created_at FROM events WHERE seq=?`, seq).
		Scan(&e.Seq, &e.Project, &e.Session, &e.Agent, &e.Kind, &e.Tool, &e.Key, &e.Path, &ok, &e.ExitCode, &e.Bytes, &e.Body, &e.Turn, &e.RawBytes, &e.ReturnedBytes, &e.CreatedAt)
	e.OK = ok != 0
	return e, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------- acp state ----------

func (s *Store) SaveACP(session, stateJSON string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.DB.Exec(`INSERT INTO acp_sessions(session,state,updated_at) VALUES(?,?,?)
		ON CONFLICT(session) DO UPDATE SET state=excluded.state, updated_at=excluded.updated_at`, session, stateJSON, time.Now().Unix())
	return err
}

func (s *Store) LoadACP(session string) (string, error) {
	var st string
	err := s.DB.QueryRow(`SELECT state FROM acp_sessions WHERE session=?`, session).Scan(&st)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return st, err
}

// Mu exposes the store write mutex for packages that batch multi-statement
// writes (e.g. indexing a source's chunks).
func (s *Store) Mu() *sync.Mutex { return &s.mu }

// EnsureDir is a small helper used by tests and installers.
func EnsureDir(path string) error { return os.MkdirAll(filepath.Dir(path), 0o755) }

// HookStats summarizes PostToolUse/After indexing events (kind='index').
// SavedBytes is a conservative count of bytes removed from model context:
// replaced outputs count raw-returned ; pointer-only or future events count
// the recorded returned bytes directly.
type HookStats struct {
	Events     int     `json:"events"`
	RawBytes   int     `json:"rawBytes"`
	SavedBytes int     `json:"savedBytes"`
	Pct        float64 `json:"pct"`
}

func (s *Store) HookStats(project string) HookStats {
	q := `SELECT COUNT(*), COALESCE(SUM(raw_bytes),0),
		COALESCE(SUM(CASE WHEN raw_bytes > COALESCE(returned_bytes,0)
			THEN raw_bytes - COALESCE(returned_bytes,0) ELSE 0 END),0)
		FROM events WHERE kind='index'`
	var args []any
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	var h HookStats
	_ = s.DB.QueryRow(q, args...).Scan(&h.Events, &h.RawBytes, &h.SavedBytes)
	if h.RawBytes > 0 {
		h.Pct = float64(h.SavedBytes) * 100 / float64(h.RawBytes)
	}
	return h
}

// SourceStats summarizes chunk-indexed data available to ts_search.
type SourceStats struct {
	Sources int `json:"sources"`
	Bytes   int `json:"bytes"`
	Chunks  int `json:"chunks"`
}

func (s *Store) SourceStats(project string) SourceStats {
	q := `SELECT COUNT(*), COALESCE(SUM(bytes),0), COALESCE(SUM(chunks),0) FROM sources`
	var args []any
	if project != "" {
		q += ` WHERE project=?`
		args = append(args, project)
	}
	var st SourceStats
	_ = s.DB.QueryRow(q, args...).Scan(&st.Sources, &st.Bytes, &st.Chunks)
	return st
}
