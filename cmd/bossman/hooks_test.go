package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/procdexeh/bossman/internal/db"
)

func marshalHookPayload(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal hook payload: %v", err)
	}
	return string(b)
}

func TestHookPostToolRecordsTouchedFiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	t.Setenv("BOSSMAN_AGENT", "")
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	task, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "post tool task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	baseDir := t.TempDir()
	var buf bytes.Buffer

	// Empty and malformed stdin are silent no-ops.
	if err := hookPostTool(strings.NewReader(""), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("empty stdin err=%v out=%q, want silent no-op", err, buf.String())
	}
	if err := hookPostTool(strings.NewReader("{not json"), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("malformed stdin err=%v out=%q, want silent no-op", err, buf.String())
	}

	// Non-write tools are ignored.
	for _, tool := range []string{"Read", "Bash"} {
		input := map[string]any{"file_path": "internal/ignored.go"}
		if tool == "Bash" {
			input = map[string]any{"command": "ls -la"}
		}
		payload := marshalHookPayload(t, map[string]any{
			"tool_name":  tool,
			"tool_input": input,
			"session_id": "sess-1",
			"cwd":        baseDir,
		})
		if err := hookPostTool(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
			t.Fatalf("tool %s err=%v out=%q, want silent no-op", tool, err, buf.String())
		}
	}

	// Write on a single active task falls back to that task.
	payload := marshalHookPayload(t, map[string]any{
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": "internal/db/tasks.go"},
		"session_id": "sess-1",
		"cwd":        baseDir,
	})
	if err := hookPostTool(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("Write hook err=%v out=%q, want silent no-op", err, buf.String())
	}

	// Absolute path inside the hook cwd is normalized to a relative path.
	absPath := filepath.Join(baseDir, "cmd", "main.go")
	payload = marshalHookPayload(t, map[string]any{
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": absPath},
		"session_id": "sess-1",
		"cwd":        baseDir,
	})
	if err := hookPostTool(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("absolute Write hook err=%v out=%q", err, buf.String())
	}

	conn, err = db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	files, err := db.ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v, want 2", files)
	}
	byPath := map[string]db.FileTouch{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	if f, ok := byPath["internal/db/tasks.go"]; !ok || f.Action != "write" || f.Agent != "alice" {
		t.Errorf("tasks.go touch = %+v (ok=%v), want write alice", f, ok)
	}
	if f, ok := byPath["cmd/main.go"]; !ok || f.Action != "write" || f.Agent != "alice" {
		t.Errorf("cmd/main.go touch = %+v (ok=%v), want relative write alice", f, ok)
	}
}

func TestHookPostToolBashHeredocExtraction(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	t.Setenv("BOSSMAN_AGENT", "")
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	task, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "bash write task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	baseDir := t.TempDir()
	command := "cat > internal/foo/bar.go <<'EOF'\npackage foo\n// see internal/ignored.go and /tmp/x\nEOF\n" +
		"echo ok 2>/dev/null > /tmp/x\n" +
		"echo skip >> .bossman/skip.txt\n"
	payload := marshalHookPayload(t, map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": command},
		"session_id": "sess-bash",
		"cwd":        baseDir,
	})
	var buf bytes.Buffer
	if err := hookPostTool(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("Bash hook err=%v out=%q, want silent no-op", err, buf.String())
	}

	conn, err = db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	files, err := db.ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("files = %+v, want only internal/foo/bar.go", files)
	}
	if files[0].Path != "internal/foo/bar.go" || files[0].Action != "bash" || files[0].Agent != "alice" {
		t.Errorf("bash touch = %+v, want internal/foo/bar.go bash alice", files[0])
	}
}

func TestExtractBashWrittenPaths(t *testing.T) {
	contains := func(paths []string, want string) bool {
		for _, p := range paths {
			if p == want {
				return true
			}
		}
		return false
	}
	if got := extractBashWrittenPaths("cat internal/a.go"); len(got) != 0 {
		t.Errorf("read-only command extracted %v, want none", got)
	}
	got := extractBashWrittenPaths(`python3 -c "from pathlib import Path; Path('internal/x.py').write_text('hi')"`)
	if !contains(got, "internal/x.py") {
		t.Errorf("write_text extracted %v, want internal/x.py", got)
	}
	got = extractBashWrittenPaths("sed -i 's/a/b/' internal/y.go")
	if !contains(got, "internal/y.go") {
		t.Errorf("sed -i extracted %v, want internal/y.go", got)
	}
	got = extractBashWrittenPaths("echo hi | tee internal/z.md")
	if !contains(got, "internal/z.md") {
		t.Errorf("tee extracted %v, want internal/z.md", got)
	}
	got = extractBashWrittenPaths("cp internal/a.go internal/b.go")
	if !contains(got, "internal/b.go") {
		t.Errorf("cp extracted %v, want internal/b.go", got)
	}
}

func TestHookPostToolSkipsAmbiguousAndUsesOwnerPriority(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	t.Setenv("BOSSMAN_AGENT", "")
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	a, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "alice task"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "bob task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, a.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, b.ID, "bob", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	baseDir := t.TempDir()
	var buf bytes.Buffer
	// With two active tasks and no matching owner candidate, hook must not guess.
	payload := marshalHookPayload(t, map[string]any{
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": "internal/unmatched.go"},
		"session_id": "sess-nomatch",
		"cwd":        baseDir,
	})
	if err := hookPostTool(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("ambiguous hook err=%v out=%q, want silent no-op", err, buf.String())
	}
	conn, err = db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, b.ID} {
		files, err := db.ListFilesForTask(ctx, conn, id, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 0 {
			t.Errorf("task %s got files %+v despite ambiguous owners, want none", id, files)
		}
	}

	// payload agent_id outranks BOSSMAN_AGENT env in the candidate order.
	t.Setenv("BOSSMAN_AGENT", "bob")
	payload = marshalHookPayload(t, map[string]any{
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": "internal/priority.go"},
		"agent_id":   "alice",
		"session_id": "sess-1",
		"cwd":        baseDir,
	})
	if err := hookPostTool(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("priority hook err=%v out=%q", err, buf.String())
	}
	filesA, err := db.ListFilesForTask(ctx, conn, a.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	filesB, err := db.ListFilesForTask(ctx, conn, b.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filesA) != 1 || filesA[0].Path != "internal/priority.go" {
		t.Errorf("alice files = %+v, want internal/priority.go from payload agent_id priority", filesA)
	}
	if len(filesB) != 0 {
		t.Errorf("bob files = %+v, want none", filesB)
	}
	_ = conn.Close()
}

func TestHookStopBlocksCapsAndRespectsClosure(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	t.Setenv("BOSSMAN_AGENT", "alice")
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	aliceTask, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "alice open task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, aliceTask.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	bobTask, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "bob open task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, bobTask.ID, "bob", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	baseDir := t.TempDir()
	stopPayload := func(active bool) string {
		return marshalHookPayload(t, map[string]any{
			"session_id":       "sess-1",
			"cwd":              baseDir,
			"hook_event_name":  "Stop",
			"stop_hook_active": active,
		})
	}

	var buf bytes.Buffer
	for i := 0; i < 2; i++ {
		buf.Reset()
		if err := hookStop(strings.NewReader(stopPayload(i == 1)), &buf); err != nil {
			t.Fatalf("stop call %d err: %v", i+1, err)
		}
		var out stopBlockOutput
		if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
			t.Fatalf("decode stop call %d output %q: %v", i+1, buf.String(), err)
		}
		if out.Decision != "block" {
			t.Errorf("stop call %d decision = %q, want block", i+1, out.Decision)
		}
		if !strings.Contains(out.Reason, aliceTask.ID) {
			t.Errorf("stop call %d reason missing task id %s: %s", i+1, aliceTask.ID, out.Reason)
		}
		if strings.Contains(out.Reason, bobTask.ID) {
			t.Errorf("stop call %d reason unexpectedly includes other owner's task %s: %s", i+1, bobTask.ID, out.Reason)
		}
	}

	conn, err = db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	count, err := db.CountTaskNotesWithPrefix(ctx, conn, aliceTask.ID, hookStopBlockPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("stop-block notes after 2 blocks = %d, want 2", count)
	}
	bobCount, err := db.CountTaskNotesWithPrefix(ctx, conn, bobTask.ID, hookStopBlockPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if bobCount != 0 {
		t.Errorf("other owner task stop-block notes = %d, want 0", bobCount)
	}

	// Third call is capped and allows stop.
	buf.Reset()
	if err := hookStop(strings.NewReader(stopPayload(false)), &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("stop after cap output = %q, want empty allow", buf.String())
	}
	count, err = db.CountTaskNotesWithPrefix(ctx, conn, aliceTask.ID, hookStopBlockPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("stop-block notes after capped call = %d, want still 2", count)
	}

	// Closing the task allows stop immediately.
	if _, _, err := db.DoneTask(ctx, conn, aliceTask.ID, "done", "", "alice"); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	buf.Reset()
	if err := hookStop(strings.NewReader(stopPayload(false)), &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("stop after task done output = %q, want empty allow", buf.String())
	}
}

func TestHookStopNoOpenTaskAndMissingDB(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	t.Setenv("BOSSMAN_AGENT", "alice")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "already closed"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.DoneTask(ctx, conn, task.ID, "done", "", "alice"); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()

	baseDir := t.TempDir()
	var buf bytes.Buffer
	payload := marshalHookPayload(t, map[string]any{
		"session_id":      "sess-1",
		"cwd":             baseDir,
		"hook_event_name": "Stop",
	})
	if err := hookStop(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("stop with closed task err=%v out=%q, want empty allow", err, buf.String())
	}

	// Missing project DB: silent and must not create .bossman.
	t.Setenv("BOSSMAN_DB", "")
	missingDir := t.TempDir()
	buf.Reset()
	payload = marshalHookPayload(t, map[string]any{
		"session_id":      "sess-1",
		"cwd":             missingDir,
		"hook_event_name": "Stop",
	})
	if err := hookStop(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("stop missing project db err=%v out=%q, want silent", err, buf.String())
	}
	if _, err := os.Stat(filepath.Join(missingDir, ".bossman")); !os.IsNotExist(err) {
		t.Errorf("hook stop created .bossman dir in non-bossman project: err=%v", err)
	}

	// Missing BOSSMAN_DB path: silent and must not create parent dirs.
	missingDBDir := t.TempDir()
	missingDBPath := filepath.Join(missingDBDir, "nested", "bossman.db")
	t.Setenv("BOSSMAN_DB", missingDBPath)
	buf.Reset()
	payload = marshalHookPayload(t, map[string]any{
		"session_id":      "sess-1",
		"cwd":             missingDBDir,
		"hook_event_name": "Stop",
	})
	if err := hookStop(strings.NewReader(payload), &buf); err != nil || buf.Len() != 0 {
		t.Fatalf("stop missing BOSSMAN_DB err=%v out=%q, want silent", err, buf.String())
	}
	if _, err := os.Stat(filepath.Dir(missingDBPath)); !os.IsNotExist(err) {
		t.Errorf("hook stop created parent dir for missing BOSSMAN_DB: err=%v", err)
	}
}
