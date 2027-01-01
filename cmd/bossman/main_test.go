package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"procdexeh/bossman/internal/skill"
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

func TestCLIStartForceReleaseStatusAndPrime(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)

	runJSON := func(args []string, v any) string {
		t.Helper()
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("run %v: %v", args, err)
		}
		if v != nil {
			if err := json.Unmarshal([]byte(out), v); err != nil {
				t.Fatalf("decode %v output %q: %v", args, out, err)
			}
		}
		return out
	}

	var task db.Task
	runJSON([]string{"add", "cli takeover task", "--json"}, &task)

	var sc db.StartContext
	runJSON([]string{"start", task.ID, "--agent", "alice", "--json"}, &sc)
	if sc.Task.Owner != "alice" {
		t.Fatalf("start owner = %q, want alice", sc.Task.Owner)
	}

	// Without --force, start must reject the other agent.
	if _, err := captureStdout(t, func() error {
		return run([]string{"start", task.ID, "--agent", "bob"})
	}); err == nil || !strings.Contains(err.Error(), "already claimed by alice until") {
		t.Fatalf("start without force error = %v, want already claimed by alice until", err)
	}

	// With --force, start succeeds and reports the takeover.
	var forced db.StartContext
	out := runJSON([]string{"start", task.ID, "--force", "--agent", "bob", "--json"}, &forced)
	if forced.Task.Owner != "bob" || forced.TookOverFrom != "alice" {
		t.Fatalf("forced start = owner %q took_over_from %q, want bob/alice", forced.Task.Owner, forced.TookOverFrom)
	}
	if !strings.Contains(out, `"took_over_from": "alice"`) {
		t.Errorf("forced start JSON missing took_over_from: %s", out)
	}

	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	events, err := db.RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[len(events)-1].Payload != "takeover from alice" {
		t.Errorf("takeover events = %+v, want last payload takeover from alice", events)
	}

	// release returns the task to open and clears owner/lease.
	var released db.Task
	runJSON([]string{"release", task.ID, "--agent", "bob", "--json"}, &released)
	if released.Status != "open" || released.Owner != "" || released.LeaseUntil != nil {
		t.Fatalf("released task = %+v, want open with empty owner and nil lease", released)
	}
	if _, err := captureStdout(t, func() error {
		return run([]string{"release", task.ID, "--agent", "bob"})
	}); err == nil || !strings.Contains(err.Error(), "cannot be released") {
		t.Fatalf("release open task error = %v, want cannot be released", err)
	}

	// Human release line for a fresh in_progress task.
	var task2 db.Task
	runJSON([]string{"add", "cli done task", "--json"}, &task2)
	if _, err := captureStdout(t, func() error {
		return run([]string{"start", task2.ID, "--agent", "agent-1"})
	}); err != nil {
		t.Fatalf("start agent-1: %v", err)
	}
	if _, err := captureStdout(t, func() error {
		return run([]string{"done", task2.ID, "--result", "finished", "--agent", "orchestrator"})
	}); err != nil {
		t.Fatalf("done by orchestrator: %v", err)
	}
	got2, err := db.GetTask(ctx, conn, task2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Owner != "agent-1" {
		t.Fatalf("done task owner = %q, want preserved agent-1", got2.Owner)
	}

	var status db.StatusResult
	runJSON([]string{"status", "--agents", "--json"}, &status)
	if len(status.ActiveTasks) != 0 {
		t.Fatalf("active tasks = %+v, want none", status.ActiveTasks)
	}
	if len(status.RecentDone) != 1 || status.RecentDone[0].ID != task2.ID {
		t.Fatalf("recent_done = %+v, want [%s]", status.RecentDone, task2.ID)
	}
	agent1 := status.Agents["agent-1"]
	if agent1.RecentDoneCount != 1 || len(agent1.RecentDoneTaskIDs) != 1 || agent1.RecentDoneTaskIDs[0] != task2.ID {
		t.Fatalf("agent-1 summary = %+v, want 1 done %s", agent1, task2.ID)
	}

	humanStatus, err := captureStdout(t, func() error { return run([]string{"status", "--agents"}) })
	if err != nil {
		t.Fatalf("status --agents: %v", err)
	}
	for _, want := range []string{"Recent completed (1)", "agent-1: 0 active (-), 1 done (", "cli done task"} {
		if !strings.Contains(humanStatus, want) {
			t.Errorf("status --agents output missing %q:\n%s", want, humanStatus)
		}
	}

	// Human prime starts with the counts line; JSON exposes open_blocked.
	humanPrime, err := captureStdout(t, func() error { return run([]string{"prime"}) })
	if err != nil {
		t.Fatalf("prime: %v", err)
	}
	firstLine := strings.SplitN(humanPrime, "\n", 2)[0]
	if !strings.HasPrefix(firstLine, "Counts: ") || !strings.Contains(firstLine, "done=1") {
		t.Errorf("prime first line = %q, want counts line with done=1", firstLine)
	}
	primeOut := runJSON([]string{"prime", "--json"}, nil)
	if !strings.Contains(primeOut, `"open_blocked"`) {
		t.Errorf("prime JSON missing open_blocked: %s", primeOut)
	}
}

func TestCLIRecallListModeAndHelp(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)

	runJSON := func(args []string, v any) string {
		t.Helper()
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("run %v: %v", args, err)
		}
		if v != nil {
			if err := json.Unmarshal([]byte(out), v); err != nil {
				t.Fatalf("decode %v output %q: %v", args, out, err)
			}
		}
		return out
	}

	var oldMem db.Remembered
	runJSON([]string{"remember", "old superseded fact content", "--kind", "fact", "--tag", "auth", "--json"}, &oldMem)
	var factMem db.Remembered
	runJSON([]string{"remember", "active fact full content for list", "--kind", "fact", "--tag", "auth", "--json"}, &factMem)
	var decMem db.Remembered
	runJSON([]string{"remember", "active decision full content", "--kind", "decision", "--tag", "backend", "--json"}, &decMem)
	var newMem db.Remembered
	runJSON([]string{"remember", "new auth decision content", "--kind", "decision", "--tag", "auth", "--supersedes", oldMem.ID, "--json"}, &newMem)

	var all []db.RecallResult
	out := runJSON([]string{"recall", "--all", "--json"}, &all)
	if len(all) != 3 {
		t.Fatalf("recall --all len = %d, want 3: %+v", len(all), all)
	}
	for _, r := range all {
		if r.ID == oldMem.ID {
			t.Errorf("recall --all included superseded memory %s", oldMem.ID)
		}
		if r.Content == "" || r.Snippet != r.Content {
			t.Errorf("recall --all entry snippet/content = %q/%q", r.Snippet, r.Content)
		}
	}
	if !strings.Contains(out, `"content"`) || !strings.Contains(out, `"tags"`) {
		t.Errorf("recall --all JSON missing content/tags keys: %s", out)
	}

	var emptyQuery []db.RecallResult
	runJSON([]string{"recall", "", "--json"}, &emptyQuery)
	if len(emptyQuery) != 3 {
		t.Fatalf("recall \"\" len = %d, want 3", len(emptyQuery))
	}
	var noQuery []db.RecallResult
	runJSON([]string{"recall", "--json"}, &noQuery)
	if len(noQuery) != 3 {
		t.Fatalf("recall (no query) len = %d, want 3", len(noQuery))
	}
	var limited []db.RecallResult
	runJSON([]string{"recall", "--all", "--limit", "1", "--json"}, &limited)
	if len(limited) != 1 {
		t.Fatalf("recall --all --limit 1 len = %d, want 1", len(limited))
	}
	var factOnly []db.RecallResult
	runJSON([]string{"recall", "--all", "--kind", "fact", "--json"}, &factOnly)
	if len(factOnly) != 1 || factOnly[0].ID != factMem.ID {
		t.Fatalf("recall --all --kind fact = %+v, want only %s", factOnly, factMem.ID)
	}
	var tagOnly []db.RecallResult
	runJSON([]string{"recall", "--all", "--tag", "backend", "--json"}, &tagOnly)
	if len(tagOnly) != 1 || tagOnly[0].ID != decMem.ID {
		t.Fatalf("recall --all --tag backend = %+v, want only %s", tagOnly, decMem.ID)
	}

	humanList, err := captureStdout(t, func() error { return run([]string{"recall", "--all"}) })
	if err != nil {
		t.Fatalf("human recall --all: %v", err)
	}
	if !strings.Contains(humanList, "active fact full content for list") {
		t.Errorf("human recall --all output missing full content:\n%s", humanList)
	}

	helpOut, err := captureStdout(t, func() error { return run([]string{"help"}) })
	if err != nil {
		t.Fatalf("help: %v", err)
	}
	for _, want := range []string{
		"release", "--force", "--all", "Examples:",
		"bossman prime --json",
		"bossman ready --json",
		"bossman start <id> --agent worker-1",
		"bossman start <id> --force --agent replacement",
		`bossman recall "auth timeout" --limit 10 --json`,
		"bossman recall --all --limit 50 --json",
		"bossman status --agents",
		"bossman list --status done --json",
	} {
		if !strings.Contains(helpOut, want) {
			t.Errorf("help output missing %q:\n%s", want, helpOut)
		}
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
	if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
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

func TestInitInstallsProgressiveDisclosureSkill(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	if out, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	if _, err := captureStdout(t, func() error { return (&app{}).cmdInit(nil) }); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	for _, dir := range []string{".agents", ".claude"} {
		skillPath := filepath.Join(repoDir, dir, "skills", "bossman", "SKILL.md")
		refPath := filepath.Join(repoDir, dir, "skills", "bossman", "references", "commands.md")
		b1, err := os.ReadFile(skillPath)
		if err != nil || string(b1) != skill.Content {
			t.Fatalf("installed SKILL.md mismatch at %s: err=%v", skillPath, err)
		}
		b2, err := os.ReadFile(refPath)
		if err != nil || string(b2) != skill.CommandsRef {
			t.Fatalf("installed reference mismatch at %s: err=%v", refPath, err)
		}
	}
}
