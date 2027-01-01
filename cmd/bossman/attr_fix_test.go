package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/procdexeh/bossman/internal/db"
)

func TestHookFileAttributionSplitsByTaskSpecNotLatestClaim(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	t.Setenv("BOSSMAN_AGENT", "w1")
	repo := t.TempDir()
	t.Chdir(repo)
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(repo, ".bossman", "bossman.db")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := t.Context()
	t1, _ := db.AddTask(ctx, conn, db.AddTaskInput{Title: "T1 store", Body: "Create internal/database/store.go and migrate.go"})
	t2, _ := db.AddTask(ctx, conn, db.AddTaskInput{Title: "T2 year", Body: "Create internal/scraper/year.go only"})
	if _, err := db.StartTask(ctx, conn, t1.ID, "w1", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := db.StartTask(ctx, conn, t2.ID, "w1", time.Minute, false); err != nil {
		t.Fatal(err)
	}

	// One bash call writes files for BOTH tasks plus an ambiguous file.
	cmd := "cat > internal/database/store.go <<'EOF'\na\nEOF\ncat > internal/scraper/year.go <<'EOF'\nb\nEOF\ncat > notes.txt <<'EOF'\nc\nEOF\n"
	payload, _ := json.Marshal(map[string]any{
		"tool_name": "Bash", "cwd": repo, "agent_id": "w1",
		"tool_input": map[string]any{"command": cmd},
	})
	if err := hookPostTool(bytes.NewReader(payload), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	f1, err := db.ListFilesForTask(ctx, conn, t1.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := db.ListFilesForTask(ctx, conn, t2.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(f1) != 1 || f1[0].Path != "internal/database/store.go" {
		t.Fatalf("T1 files = %+v, want only store.go", f1)
	}
	if len(f2) != 1 || f2[0].Path != "internal/scraper/year.go" {
		t.Fatalf("T2 files = %+v, want only year.go", f2)
	}
}

func TestCmdShowMultipleIDs(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	conn, err := db.Open(filepath.Join(dir, ".bossman", "bossman.db"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := db.AddTask(ctx, conn, db.AddTaskInput{Title: "first"})
	b, _ := db.AddTask(ctx, conn, db.AddTaskInput{Title: "second"})
	conn.Close()

	out, err := captureStdout(t, func() error { return (&app{json: true}).cmdShow([]string{a.ID, b.ID}) })
	if err != nil {
		t.Fatalf("multi show: %v", err)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 2 {
		t.Fatalf("expected 2-element JSON array, got %q err=%v", out, err)
	}
}
