package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/rs/xid"
	_ "modernc.org/sqlite"
)

// TimeLayout is RFC3339 UTC with millisecond precision. Fixed-width
// milliseconds keep timestamps lexicographically sortable.
const TimeLayout = "2006-01-02T15:04:05.000Z07:00"

// schemaVersion is tracked via SQLite PRAGMA user_version so warm opens skip DDL.
const schemaVersion = 4

const Schema = `
CREATE TABLE IF NOT EXISTS tasks (
    id          TEXT PRIMARY KEY,
    kind        TEXT NOT NULL DEFAULT 'issue'
                CHECK (kind IN ('issue', 'spec', 'map', 'ticket', 'milestone')),
    title       TEXT NOT NULL,
    body        TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'open'
                CHECK (status IN ('open', 'in_progress', 'blocked', 'done', 'failed', 'cancelled')),
    priority    INTEGER NOT NULL DEFAULT 3
                CHECK (priority BETWEEN 1 AND 5),
    parent_id   TEXT REFERENCES tasks(id),
    labels      TEXT NOT NULL DEFAULT '[]',
    owner       TEXT NOT NULL DEFAULT '',
    branch      TEXT NOT NULL DEFAULT '',
    worktree    TEXT NOT NULL DEFAULT '',
    result      TEXT NOT NULL DEFAULT '',
    verified    INTEGER NOT NULL DEFAULT 0,
    verify_cmd  TEXT NOT NULL DEFAULT '',
    lease_until TEXT,
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL,
    closed_at   TEXT
);
CREATE TABLE IF NOT EXISTS edges (
    from_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    to_id   TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    kind    TEXT NOT NULL CHECK (kind IN ('blocks', 'child_of', 'relates', 'duplicates', 'supersedes')),
    PRIMARY KEY (from_id, to_id, kind),
    CHECK (from_id != to_id)
);
CREATE TABLE IF NOT EXISTS memories (
    id            TEXT PRIMARY KEY,
    scope         TEXT NOT NULL DEFAULT 'project' CHECK (scope IN ('project', 'global')),
    kind          TEXT NOT NULL DEFAULT 'fact'
                  CHECK (kind IN ('fact', 'decision', 'learning', 'glossary', 'adr', 'handoff')),
    content       TEXT NOT NULL,
    source        TEXT NOT NULL DEFAULT '',
    content_hash  TEXT NOT NULL UNIQUE,
    tags          TEXT NOT NULL DEFAULT '[]',
    superseded_by TEXT,
    created_at    TEXT NOT NULL,
    last_used_at  TEXT
);
CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(content, tags, source, id UNINDEXED);
CREATE TABLE IF NOT EXISTS events (
    id         TEXT PRIMARY KEY,
    task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    agent      TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL CHECK (kind IN ('started', 'progress', 'note', 'done', 'failed', 'heartbeat')),
    payload    TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_id);
CREATE INDEX IF NOT EXISTS idx_tasks_priority ON tasks(priority);
CREATE INDEX IF NOT EXISTS idx_edges_to ON edges(to_id, kind);
CREATE INDEX IF NOT EXISTS idx_edges_from ON edges(from_id, kind);
CREATE INDEX IF NOT EXISTS idx_memories_superseded ON memories(superseded_by);
CREATE INDEX IF NOT EXISTS idx_events_task_created ON events(task_id, created_at);
CREATE TABLE IF NOT EXISTS files (
    path       TEXT NOT NULL,
    task_id    TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    agent      TEXT NOT NULL DEFAULT '',
    action     TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (task_id, path, agent)
);
CREATE INDEX IF NOT EXISTS idx_files_task ON files(task_id);
CREATE INDEX IF NOT EXISTS idx_files_agent ON files(agent);
`

// Open opens the SQLite database at path (creating parent directories) and
// applies the schema idempotently. WAL, busy_timeout=5000 and foreign_keys=ON
// are set on every connection via the DSN, with a single writer connection.
func Open(path string) (*sqlx.DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("database path is empty")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	dsn := sqliteDSN(path)
	conn, err := sqlx.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	conn.SetMaxOpenConns(1)
	ctx := context.Background()
	var version int
	if err := conn.GetContext(ctx, &version, "PRAGMA user_version"); err != nil {
		conn.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if version < schemaVersion {
		// BEGIN IMMEDIATE (via _txlock=immediate) only on first open / migration, so
		// warm read-only commands never acquire a write lock for no-op DDL.
		tx, err := conn.BeginTxx(ctx, nil)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("begin schema init: %w", err)
		}
		defer tx.Rollback()
		if version < 3 {
			// memories_fts is a derived index: drop and recreate it when upgrading
			// to the weighted content/tags/source layout. Only rebuild it from
			// memories in that same upgrade; v3 databases already have an intact
			// index and must not get duplicate rows.
			if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS memories_fts`); err != nil {
				conn.Close()
				return nil, fmt.Errorf("drop memories_fts: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, Schema); err != nil {
			conn.Close()
			return nil, fmt.Errorf("init schema: %w", err)
		}
		// CREATE TABLE IF NOT EXISTS does not add columns to existing tables.
		if err := migrateTaskColumns(ctx, tx); err != nil {
			conn.Close()
			return nil, err
		}
		if version < 3 {
			var rows []struct {
				ID      string `db:"id"`
				Content string `db:"content"`
				Tags    string `db:"tags"`
				Source  string `db:"source"`
			}
			if err := tx.SelectContext(ctx, &rows,
				`SELECT id, content, tags, source FROM memories`); err != nil {
				conn.Close()
				return nil, fmt.Errorf("read memories for fts rebuild: %w", err)
			}
			for _, r := range rows {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO memories_fts (content, tags, source, id) VALUES (?, ?, ?, ?)`,
					r.Content, tagsFTSText(r.Tags), r.Source, r.ID); err != nil {
					conn.Close()
					return nil, fmt.Errorf("rebuild memories_fts for %s: %w", r.ID, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			conn.Close()
			return nil, fmt.Errorf("set schema version: %w", err)
		}
		if err := tx.Commit(); err != nil {
			conn.Close()
			return nil, fmt.Errorf("commit schema init: %w", err)
		}
	}
	return conn, nil
}

// migrateTaskColumns adds columns introduced after an existing tasks table was
// created. PRAGMA table_info makes it safe to run on fresh and upgraded DBs.
func migrateTaskColumns(ctx context.Context, tx *sqlx.Tx) error {
	var cols []struct {
		Name string `db:"name"`
	}
	if err := tx.SelectContext(ctx, &cols, `SELECT name FROM pragma_table_info('tasks')`); err != nil {
		return fmt.Errorf("inspect tasks columns: %w", err)
	}
	have := make(map[string]bool, len(cols))
	for _, c := range cols {
		have[strings.ToLower(c.Name)] = true
	}
	additions := []struct {
		name string
		ddl  string
	}{
		{"verified", `ALTER TABLE tasks ADD COLUMN verified INTEGER NOT NULL DEFAULT 0`},
		{"verify_cmd", `ALTER TABLE tasks ADD COLUMN verify_cmd TEXT NOT NULL DEFAULT ''`},
	}
	for _, add := range additions {
		if have[add.name] {
			continue
		}
		if _, err := tx.ExecContext(ctx, add.ddl); err != nil {
			return fmt.Errorf("add tasks.%s: %w", add.name, err)
		}
	}
	return nil
}

func sqliteDSN(path string) string {
	params := []string{
		"_pragma=busy_timeout(5000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=foreign_keys(1)",
		"_txlock=immediate",
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + strings.Join(params, "&")
}

// dbtx is satisfied by both *sqlx.DB and *sqlx.Tx.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	GetContext(ctx context.Context, dest any, query string, args ...any) error
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
}

// StringList is a JSON-encoded []string stored in a TEXT column.
type StringList []string

func (s *StringList) Scan(src any) error {
	var raw string
	switch v := src.(type) {
	case nil:
		*s = StringList{}
		return nil
	case []byte:
		raw = string(v)
	case string:
		raw = v
	default:
		return fmt.Errorf("cannot scan %T into StringList", src)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		*s = StringList{}
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return fmt.Errorf("decode JSON string list %q: %w", raw, err)
	}
	if out == nil {
		out = []string{}
	}
	*s = StringList(out)
	return nil
}

func (s StringList) Value() (driver.Value, error) {
	if s == nil {
		return "[]", nil
	}
	b, err := json.Marshal([]string(s))
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func encodeStringList(list []string) string {
	if list == nil {
		list = []string{}
	}
	b, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func Now() string {
	return time.Now().UTC().Format(TimeLayout)
}

func FormatTime(t time.Time) string {
	return t.UTC().Format(TimeLayout)
}

func ParseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// IsLeaseStale reports whether leaseUntil is set and in the past relative to now.
func IsLeaseStale(leaseUntil *string, now time.Time) bool {
	if leaseUntil == nil || strings.TrimSpace(*leaseUntil) == "" {
		return false
	}
	t, err := ParseTime(*leaseUntil)
	if err != nil {
		return false
	}
	return t.Before(now)
}

func NewTaskID() string {
	return "bm_" + xid.New().String()
}

func newMemoryID() string {
	return "mem_" + xid.New().String()
}

func newEventID() string {
	return "evt_" + xid.New().String()
}

func nullableString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// idArgs validates shared domain enumerations.
var (
	validKinds = map[string]bool{
		"issue": true, "spec": true, "map": true, "ticket": true, "milestone": true,
	}
	validStatuses = map[string]bool{
		"open": true, "in_progress": true, "blocked": true,
		"done": true, "failed": true, "cancelled": true,
	}
	validEdgeKinds = map[string]bool{
		"blocks": true, "child_of": true, "relates": true,
		"duplicates": true, "supersedes": true,
	}
	validMemoryScopes = map[string]bool{"project": true, "global": true}
	validMemoryKinds  = map[string]bool{
		"fact": true, "decision": true, "learning": true,
		"glossary": true, "adr": true, "handoff": true,
	}
)
