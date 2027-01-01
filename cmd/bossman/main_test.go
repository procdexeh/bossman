package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/procdexeh/bossman/internal/skill"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/procdexeh/bossman/internal/db"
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
		"bossman prime --compact",
		"bossman prime --hook-json",
		"--max-memories",
		"--max-memory-chars",
		"--limit N",
		"--full",
		"next_ready",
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

func TestCLIListLimitCompactAndFull(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()
	ctx := context.Background()
	for i := 0; i < 55; i++ {
		if _, err := db.AddTask(ctx, conn, db.AddTaskInput{
			Title:    fmt.Sprintf("task %02d", i),
			Body:     fmt.Sprintf("body-%02d", i),
			Priority: 3,
		}); err != nil {
			t.Fatalf("AddTask %d: %v", i, err)
		}
	}
	capture := func(args ...string) string {
		t.Helper()
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("run %v: %v", args, err)
		}
		return out
	}

	human := capture("list")
	lines := strings.Split(strings.TrimSpace(human), "\n")
	if len(lines) != 51 {
		t.Fatalf("list default lines = %d, want 50 tasks + footer: %s", len(lines), human)
	}
	if !strings.Contains(human, "... +5 more") || !strings.Contains(human, "--all") {
		t.Errorf("list default output missing +5 more footer:\n%s", human)
	}

	var compact []map[string]any
	if err := json.Unmarshal([]byte(capture("list", "--json")), &compact); err != nil {
		t.Fatalf("decode list --json: %v", err)
	}
	if len(compact) != 50 {
		t.Fatalf("list --json len = %d, want 50", len(compact))
	}
	for _, item := range compact {
		if _, ok := item["body"]; ok {
			t.Fatalf("compact list item includes body: %+v", item)
		}
		if _, ok := item["branch"]; ok {
			t.Fatalf("compact list item includes branch: %+v", item)
		}
		if _, ok := item["worktree"]; ok {
			t.Fatalf("compact list item includes worktree: %+v", item)
		}
		for _, key := range []string{"id", "status", "labels", "owner", "result"} {
			if _, ok := item[key]; !ok {
				t.Fatalf("compact list item missing %q: %+v", key, item)
			}
		}
	}

	var full []map[string]any
	if err := json.Unmarshal([]byte(capture("list", "--json", "--full")), &full); err != nil {
		t.Fatalf("decode list --json --full: %v", err)
	}
	if len(full) != 50 {
		t.Fatalf("list --json --full len = %d, want 50", len(full))
	}
	for _, item := range full {
		body, ok := item["body"].(string)
		if !ok || body == "" {
			t.Fatalf("full list item missing body: %+v", item)
		}
	}

	var all []map[string]any
	if err := json.Unmarshal([]byte(capture("list", "--json", "--all")), &all); err != nil {
		t.Fatalf("decode list --json --all: %v", err)
	}
	if len(all) != 55 {
		t.Fatalf("list --json --all len = %d, want 55", len(all))
	}
	var zero []map[string]any
	if err := json.Unmarshal([]byte(capture("list", "--json", "--limit", "0")), &zero); err != nil {
		t.Fatalf("decode list --json --limit 0: %v", err)
	}
	if len(zero) != 55 {
		t.Fatalf("list --json --limit 0 len = %d, want 55", len(zero))
	}
	allHuman := capture("list", "--all")
	if strings.Contains(allHuman, "more (use --limit") {
		t.Errorf("list --all should not print capped footer:\n%s", allHuman)
	}
	if got := len(strings.Split(strings.TrimSpace(allHuman), "\n")); got != 55 {
		t.Errorf("list --all lines = %d, want 55", got)
	}
}

func TestCLIReadyLimit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()
	ctx := context.Background()
	for i := 0; i < 55; i++ {
		if _, err := db.AddTask(ctx, conn, db.AddTaskInput{
			Title:    fmt.Sprintf("ready %02d", i),
			Body:     fmt.Sprintf("body-%02d", i),
			Priority: (i % 5) + 1,
		}); err != nil {
			t.Fatalf("AddTask %d: %v", i, err)
		}
	}
	capture := func(args ...string) string {
		t.Helper()
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("run %v: %v", args, err)
		}
		return out
	}

	human := capture("ready")
	if !strings.Contains(human, "... +5 more") {
		t.Errorf("ready default output missing +5 more footer:\n%s", human)
	}
	var limited []map[string]any
	if err := json.Unmarshal([]byte(capture("ready", "--limit", "3", "--json")), &limited); err != nil {
		t.Fatalf("decode ready --limit 3 --json: %v", err)
	}
	if len(limited) != 3 {
		t.Fatalf("ready --limit 3 len = %d, want 3", len(limited))
	}
	for _, item := range limited {
		if _, ok := item["body"]; ok {
			t.Fatalf("compact ready item includes body: %+v", item)
		}
	}
	var all []map[string]any
	if err := json.Unmarshal([]byte(capture("ready", "--all", "--json")), &all); err != nil {
		t.Fatalf("decode ready --all --json: %v", err)
	}
	if len(all) != 55 {
		t.Fatalf("ready --all len = %d, want 55", len(all))
	}
	var zero []map[string]any
	if err := json.Unmarshal([]byte(capture("ready", "--limit", "0", "--json")), &zero); err != nil {
		t.Fatalf("decode ready --limit 0 --json: %v", err)
	}
	if len(zero) != 55 {
		t.Fatalf("ready --limit 0 len = %d, want 55", len(zero))
	}
}

func TestCLINoteTerseOutput(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	capture := func(args ...string) (string, error) {
		return captureStdout(t, func() error { return run(args) })
	}
	addTask := func(title, body string) db.Task {
		t.Helper()
		out, err := capture("add", title, "--body", body, "--json")
		if err != nil {
			t.Fatalf("add: %v", err)
		}
		var task db.Task
		if err := json.Unmarshal([]byte(out), &task); err != nil {
			t.Fatalf("decode add: %v", err)
		}
		return task
	}
	task := addTask("note task title", "secret body should not print")
	if _, err := capture("start", task.ID, "--agent", "alice"); err != nil {
		t.Fatalf("start: %v", err)
	}
	human, err := capture("note", task.ID, "progress update")
	if err != nil {
		t.Fatalf("note: %v", err)
	}
	if strings.Count(human, "\n") != 1 {
		t.Fatalf("note human output = %q, want single line", human)
	}
	line := strings.TrimSpace(human)
	if !strings.HasPrefix(line, "noted "+task.ID+" (") || !strings.HasSuffix(line, ")") {
		t.Fatalf("note human output = %q, want noted <id> (<event-id>)", line)
	}
	if strings.Contains(human, "secret body") || strings.Contains(human, "progress update") {
		t.Fatalf("note human output leaked task/body content: %q", human)
	}

	noteOut, err := capture("note", task.ID, "second update", "--json")
	if err != nil {
		t.Fatalf("note --json: %v", err)
	}
	var note map[string]any
	if err := json.Unmarshal([]byte(noteOut), &note); err != nil {
		t.Fatalf("decode note --json: %v", err)
	}
	if len(note) != 3 {
		t.Fatalf("note --json keys = %v, want exactly task_id, event_id, lease_until", note)
	}
	if note["task_id"] != task.ID {
		t.Errorf("note --json task_id = %v, want %s", note["task_id"], task.ID)
	}
	if ev, _ := note["event_id"].(string); ev == "" {
		t.Errorf("note --json event_id missing/empty: %v", note)
	}
	if lease, ok := note["lease_until"].(string); !ok || lease == "" {
		t.Errorf("note --json lease_until = %v, want non-empty string for in_progress task", note["lease_until"])
	}

	openTask := addTask("open note task", "")
	openOut, err := capture("note", openTask.ID, "note on open", "--json")
	if err != nil {
		t.Fatalf("note open --json: %v", err)
	}
	var openNote map[string]any
	if err := json.Unmarshal([]byte(openOut), &openNote); err != nil {
		t.Fatalf("decode open note --json: %v", err)
	}
	if lease, present := openNote["lease_until"]; !present || lease != nil {
		t.Errorf("open task note lease_until = %v present=%v, want explicit null", lease, present)
	}
}

func TestCLIDoneReturnsNextReady(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	capture := func(args ...string) (string, error) {
		return captureStdout(t, func() error { return run(args) })
	}
	addTask := func(title, body string) db.Task {
		t.Helper()
		args := []string{"add", title, "--json"}
		if body != "" {
			args = []string{"add", title, "--body", body, "--json"}
		}
		out, err := capture(args...)
		if err != nil {
			t.Fatalf("add: %v", err)
		}
		var task db.Task
		if err := json.Unmarshal([]byte(out), &task); err != nil {
			t.Fatalf("decode add: %v", err)
		}
		return task
	}

	// Human done output includes the newly unblocked task in Next ready.
	a := addTask("blocked human task", "A body")
	b := addTask("blocker human task", "B body")
	if _, err := capture("block", a.ID, b.ID); err != nil {
		t.Fatalf("block: %v", err)
	}
	human, err := capture("done", b.ID, "--result", "fixed")
	if err != nil {
		t.Fatalf("done human: %v", err)
	}
	if !strings.Contains(human, "done "+b.ID+" "+b.Title) {
		t.Errorf("done human output missing confirmation line:\n%s", human)
	}
	if !strings.Contains(human, "Next ready:") || !strings.Contains(human, a.ID) {
		t.Errorf("done human output missing next ready task %s:\n%s", a.ID, human)
	}

	// JSON done output returns full task plus compact next_ready summaries.
	a2 := addTask("blocked json task", "A2 secret body")
	b2 := addTask("blocker json task", "B2 body")
	if _, err := capture("block", a2.ID, b2.ID); err != nil {
		t.Fatalf("block 2: %v", err)
	}
	doneOut, err := capture("done", b2.ID, "--result", "fixed json", "--json")
	if err != nil {
		t.Fatalf("done --json: %v", err)
	}
	var res struct {
		Task      db.Task          `json:"task"`
		NextReady []map[string]any `json:"next_ready"`
	}
	if err := json.Unmarshal([]byte(doneOut), &res); err != nil {
		t.Fatalf("decode done --json: %v", err)
	}
	if res.Task.ID != b2.ID || res.Task.Status != "done" || res.Task.Body != "B2 body" {
		t.Errorf("done --json task = %+v, want full updated task %s with body", res.Task, b2.ID)
	}
	found := false
	for _, item := range res.NextReady {
		if _, hasBody := item["body"]; hasBody {
			t.Errorf("next_ready item includes body: %+v", item)
		}
		if item["id"] == a2.ID {
			found = true
		}
	}
	if !found {
		t.Errorf("done --json next_ready = %+v, want task %s", res.NextReady, a2.ID)
	}
}

func TestCLIPrimeCompactDeterministicAndBounded(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()
	ctx := context.Background()
	longMemory := strings.Repeat("long memory content ", 30)
	for i := 0; i < 20; i++ {
		if _, err := db.Remember(ctx, conn, db.RememberInput{
			Content: fmt.Sprintf("memory %02d %s", i, longMemory),
			Kind:    "fact",
		}); err != nil {
			t.Fatalf("Remember %d: %v", i, err)
		}
	}
	for i := 0; i < 10; i++ {
		task, err := db.AddTask(ctx, conn, db.AddTaskInput{
			Title:    fmt.Sprintf("active task %02d %s", i, strings.Repeat("work ", 8)),
			Body:     strings.Repeat("body ", 50),
			Priority: 2,
		})
		if err != nil {
			t.Fatalf("AddTask %d: %v", i, err)
		}
		if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
			t.Fatalf("StartTask %d: %v", i, err)
		}
	}

	first, err := captureStdout(t, func() error { return run([]string{"prime", "--compact"}) })
	if err != nil {
		t.Fatalf("prime --compact: %v", err)
	}
	second, err := captureStdout(t, func() error { return run([]string{"prime", "--compact"}) })
	if err != nil {
		t.Fatalf("prime --compact second run: %v", err)
	}
	if first != second {
		t.Errorf("prime --compact not deterministic:\nfirst: %q\nsecond: %q", first, second)
	}
	if !strings.Contains(first, "Status:") {
		t.Errorf("prime --compact missing Status line:\n%s", first)
	}
	if len(first) > 1400 {
		t.Errorf("prime --compact len = %d, want <= 1400", len(first))
	}
	if got := strings.Count(first, "  - ["); got > 3 {
		t.Errorf("prime --compact memories = %d, want <= 3 default", got)
	}

	// Normal prime honors --max-memories and --max-memory-chars.
	normal, err := captureStdout(t, func() error {
		return run([]string{"prime", "--json", "--max-memories", "2", "--max-memory-chars", "20"})
	})
	if err != nil {
		t.Fatalf("prime --json caps: %v", err)
	}
	var res db.PrimeResult
	if err := json.Unmarshal([]byte(normal), &res); err != nil {
		t.Fatalf("decode prime --json: %v", err)
	}
	if len(res.RecentMemories) != 2 {
		t.Fatalf("prime --max-memories 2 returned %d memories, want 2", len(res.RecentMemories))
	}
	for _, m := range res.RecentMemories {
		if got := len([]rune(m.Content)); got > 20 {
			t.Errorf("memory content runes = %d, want <= 20: %q", got, m.Content)
		}
	}
}

func TestCLIPrimeHookJSON(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	capture := func(args ...string) string {
		t.Helper()
		out, err := captureStdout(t, func() error { return run(args) })
		if err != nil {
			t.Fatalf("run %v: %v", args, err)
		}
		return out
	}
	if out, err := captureStdout(t, func() error { return run([]string{"add", "hook task", "--json"}) }); err != nil {
		t.Fatalf("add: %v (%s)", err, out)
	}
	if _, err := captureStdout(t, func() error { return run([]string{"remember", "hook memory fact --kind fact"}) }); err != nil {
		t.Fatalf("remember: %v", err)
	}
	compact := capture("prime", "--compact")
	hookOut := capture("prime", "--hook-json")
	var hook struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(hookOut), &hook); err != nil {
		t.Fatalf("decode prime --hook-json %q: %v", hookOut, err)
	}
	if hook.HookSpecificOutput.HookEventName != "SessionStart" {
		t.Errorf("hookEventName = %q, want SessionStart", hook.HookSpecificOutput.HookEventName)
	}
	if strings.TrimSpace(hook.HookSpecificOutput.AdditionalContext) == "" {
		t.Fatal("additionalContext is empty")
	}
	if hook.HookSpecificOutput.AdditionalContext != compact {
		t.Errorf("additionalContext = %q, want compact brief %q", hook.HookSpecificOutput.AdditionalContext, compact)
	}
}

func TestInitWritesHookJSONSessionStartScript(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	repoDir := t.TempDir()
	t.Chdir(repoDir)
	if out, err := exec.Command("git", "init", "-q").CombinedOutput(); err != nil {
		t.Skipf("git init unavailable: %v (%s)", err, out)
	}
	if _, err := captureStdout(t, func() error { return (&app{}).cmdInit(nil) }); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	scriptPath := filepath.Join(repoDir, ".bossman", "session-start.sh")
	data, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read session-start.sh: %v", err)
	}
	if !strings.Contains(string(data), "bossman prime --hook-json") {
		t.Errorf("session-start.sh = %q, want bossman prime --hook-json", string(data))
	}
	info, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("stat session-start.sh: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Errorf("session-start.sh mode = %v, want executable", info.Mode().Perm())
	}
}
