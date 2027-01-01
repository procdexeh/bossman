package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

func legacyV3Schema(t *testing.T) string {
	t.Helper()
	s := Schema
	verifiedCols := "    verified    INTEGER NOT NULL DEFAULT 0,\n    verify_cmd  TEXT NOT NULL DEFAULT '',\n"
	if !strings.Contains(s, verifiedCols) {
		t.Fatal("failed to find v4 task columns in Schema")
	}
	s = strings.Replace(s, verifiedCols, "", 1)
	filesBlock := `CREATE TABLE IF NOT EXISTS files (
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
	if !strings.Contains(s, filesBlock) {
		t.Fatal("failed to find files table block in Schema")
	}
	s = strings.Replace(s, filesBlock, "", 1)
	return s
}

func TestMigrationV3ToV4PreservesFTSRowsAndAddsColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-v3.db")
	raw, err := sqlx.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatalf("open legacy: %v", err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(legacyV3Schema(t)); err != nil {
		t.Fatalf("exec v3 schema: %v", err)
	}
	now := Now()
	if _, err := raw.Exec(`
INSERT INTO tasks (id, title, status, created_at, updated_at)
VALUES ('bm_v3task', 'legacy task', 'open', ?, ?)`, now, now); err != nil {
		t.Fatalf("insert legacy task: %v", err)
	}
	if _, err := raw.Exec(`
INSERT INTO memories (id, scope, kind, content, source, content_hash, tags, created_at)
VALUES ('mem_v3a', 'project', 'fact', 'v3 legacy alpha memory', 'docs/a.md', 'hashv3a', '["legacy"]', ?),
       ('mem_v3b', 'project', 'fact', 'v3 legacy beta memory', 'docs/b.md', 'hashv3b', '["legacy"]', ?)`,
		now, now); err != nil {
		t.Fatalf("insert legacy memories: %v", err)
	}
	if _, err := raw.Exec(`
INSERT INTO memories_fts (content, tags, source, id)
VALUES ('v3 legacy alpha memory', 'legacy', 'docs/a.md', 'mem_v3a'),
       ('v3 legacy beta memory', 'legacy', 'docs/b.md', 'mem_v3b')`); err != nil {
		t.Fatalf("insert legacy fts: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 3`); err != nil {
		t.Fatalf("set v3 user_version: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy: %v", err)
	}

	conn, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrated v3 db: %v", err)
	}
	defer conn.Close()
	ctx := context.Background()

	var version int
	if err := conn.Get(&version, `PRAGMA user_version`); err != nil || version != 4 {
		t.Fatalf("user_version = %d err=%v, want 4", version, err)
	}
	var task VerifiedTaskRow
	if err := conn.Get(&task, `SELECT verified, verify_cmd FROM tasks WHERE id = 'bm_v3task'`); err != nil {
		t.Fatalf("read migrated task columns: %v", err)
	}
	if task.Verified != 0 || task.VerifyCmd != "" {
		t.Errorf("migrated task defaults verified=%d verify_cmd=%q, want 0/\"\"", task.Verified, task.VerifyCmd)
	}
	var filesTable string
	if err := conn.Get(&filesTable, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'files'`); err != nil || filesTable != "files" {
		t.Fatalf("files table missing after v3->v4 migration: %q err=%v", filesTable, err)
	}
	var memCount, ftsCount int
	if err := conn.Get(&memCount, `SELECT COUNT(*) FROM memories`); err != nil {
		t.Fatal(err)
	}
	if err := conn.Get(&ftsCount, `SELECT COUNT(*) FROM memories_fts`); err != nil {
		t.Fatal(err)
	}
	if memCount != 2 || ftsCount != 2 {
		t.Fatalf("counts after v3->v4 migration memories=%d fts=%d, want 2/2 (no doubled FTS rows)", memCount, ftsCount)
	}
	res, err := Recall(ctx, conn, RecallOpts{Query: "legacy alpha", Limit: 5})
	if err != nil {
		t.Fatalf("recall after migration: %v", err)
	}
	if len(res) != 2 || res[0].ID != "mem_v3a" {
		t.Fatalf("recall after migration = %+v, want both with mem_v3a first", res)
	}
}

type VerifiedTaskRow struct {
	Verified  int    `db:"verified"`
	VerifyCmd string `db:"verify_cmd"`
}
