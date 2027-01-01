package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procdexeh/bossman/internal/db"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fnErr := fn()
	os.Stdout = old
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out, fnErr
}

func TestStripJSONFlagRespectsTerminator(t *testing.T) {
	cleaned, jsonMode := stripJSONFlag([]string{"remember", "--", "--json"})
	if jsonMode {
		t.Fatalf("--json after -- must not enable JSON mode")
	}
	if strings.Join(cleaned, "\x00") != strings.Join([]string{"remember", "--", "--json"}, "\x00") {
		t.Fatalf("cleaned = %#v, want terminator and literal preserved", cleaned)
	}

	cleaned, jsonMode = stripJSONFlag([]string{"--json", "remember", "--", "--json"})
	if !jsonMode {
		t.Fatalf("--json before -- should enable JSON mode")
	}
	if strings.Join(cleaned, "\x00") != strings.Join([]string{"remember", "--", "--json"}, "\x00") {
		t.Fatalf("cleaned = %#v, want literal after -- preserved", cleaned)
	}

	// parseArgs must keep a dash-prefixed positional after -- as positional.
	fs := newFlagSet("remember")
	var kind string
	fs.StringVar(&kind, "kind", "fact", "kind")
	pos, err := parseArgs(fs, []string{"--", "--json"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if len(pos) != 1 || pos[0] != "--json" {
		t.Fatalf("pos = %#v, want [--json]", pos)
	}
}

func TestRememberLiteralJSONAfterTerminator(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)

	if _, err := captureStdout(t, func() error {
		return run([]string{"remember", "--", "--json"})
	}); err != nil {
		t.Fatalf("run remember -- --json: %v", err)
	}

	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()
	var content string
	if err := conn.Get(&content, `SELECT content FROM memories LIMIT 1`); err != nil {
		t.Fatalf("select memory: %v", err)
	}
	if content != "--json" {
		t.Fatalf("stored content = %q, want %q", content, "--json")
	}
}

func TestDefaultImportFromSubdirAfterExport(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	if out, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}

	ctx := context.Background()
	conn, _, err := openStore(false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	task, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "repo task", Body: "exported body"})
	if err != nil {
		t.Fatalf("AddTask: %v", err)
	}
	if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute); err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	if _, err := db.Remember(ctx, conn, db.RememberInput{Content: "repo memory fact", Kind: "fact"}); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	exp, err := db.Export(ctx, conn, filepath.Join(exportBaseDir(), ".bossman", "export"))
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	// Default markdown sources at repo root must also resolve from a subdir.
	glossaryPath := filepath.Join(repoDir, "GLOSSARY.md")
	if err := os.WriteFile(glossaryPath, []byte("# Glossary\n\n- Thing: stuff\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	adrDir := filepath.Join(repoDir, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	adrPath := filepath.Join(adrDir, "ADR-001.md")
	if err := os.WriteFile(adrPath, []byte("# ADR\n\nUse SQLite.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Remove the project DB so default import must recreate and populate it.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(filepath.Join(repoDir, ".bossman", "bossman.db") + suffix)
	}

	sub := filepath.Join(repoDir, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)

	paths := defaultImportPaths()
	for _, want := range []string{exp.IssuesPath, exp.MemoriesPath, glossaryPath, adrPath} {
		found := false
		for _, p := range paths {
			if p == want {
				found = true
			}
		}
		if !found {
			t.Errorf("defaultImportPaths from subdir missing %s (got %v)", want, paths)
		}
	}

	out, err := captureStdout(t, func() error {
		return (&app{json: true}).cmdImport(nil)
	})
	if err != nil {
		t.Fatalf("cmdImport from subdir: %v", err)
	}
	var res db.ImportResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode import output %q: %v", out, err)
	}
	if res.Tasks != 1 || res.Events != 1 || res.Memories != 3 {
		t.Fatalf("default import from subdir = %+v, want tasks=1 events=1 memories=3 (files=%v)", res, res.Files)
	}

	conn2, _, err := openStore(false)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer conn2.Close()
	got, err := db.GetTask(ctx, conn2, task.ID)
	if err != nil {
		t.Fatalf("GetTask after import: %v", err)
	}
	if got.Title != "repo task" || got.Status != "in_progress" || got.Owner != "alice" {
		t.Errorf("imported task = %+v", got)
	}
}
