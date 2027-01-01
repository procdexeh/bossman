package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/procdexeh/bossman/internal/db"
)

func TestHookPostToolRejectsOutsideEditPathAndNotebookFallback(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	t.Setenv("BOSSMAN_AGENT", "w1")
	repo := t.TempDir()
	t.Chdir(repo)
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	conn, err := db.Open(filepath.Join(repo, ".bossman", "bossman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := t.Context()
	task, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, task.ID, "w1", time.Minute, false); err != nil {
		t.Fatal(err)
	}

	// Outside-project Edit file must be ignored.
	outside := filepath.Join(os.TempDir(), "outside-edit-999.go")
	p1, _ := json.Marshal(map[string]any{
		"tool_name": "Edit", "cwd": repo, "agent_id": "w1",
		"tool_input": map[string]any{"file_path": outside},
	})
	if err := hookPostTool(bytes.NewReader(p1), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	files, err := db.ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil || len(files) != 0 {
		t.Fatalf("outside edit path recorded: %+v err=%v", files, err)
	}

	// NotebookEdit supplying file_path fallback must be recorded.
	p2, _ := json.Marshal(map[string]any{
		"tool_name": "NotebookEdit", "cwd": repo, "agent_id": "w1",
		"tool_input": map[string]any{"file_path": "notebooks/a.ipynb"},
	})
	if err := hookPostTool(bytes.NewReader(p2), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	files, err = db.ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil || len(files) != 1 {
		t.Fatalf("notebook file_path fallback not recorded: %+v err=%v", files, err)
	}
	if !strings.Contains(postToolMatcher, "NotebookEdit") {
		t.Fatalf("matcher missing NotebookEdit: %s", postToolMatcher)
	}
}

func TestHookStopPrefersPayloadAgentIDOverEnv(t *testing.T) {
	t.Setenv("BOSSMAN_DB", "")
	repo := t.TempDir()
	dbPath := filepath.Join(repo, ".bossman", "bossman.db")
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := t.Context()
	tp, _ := db.AddTask(ctx, conn, db.AddTaskInput{Title: "parent task"})
	ts, _ := db.AddTask(ctx, conn, db.AddTaskInput{Title: "sub task"})
	if _, err := db.StartTask(ctx, conn, tp.ID, "parent-agent", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.StartTask(ctx, conn, ts.ID, "sub-agent", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOSSMAN_AGENT", "parent-agent")
	payload := hookPayload{AgentID: "sub-agent", Cwd: repo}
	got := hookStopTasks(ctx, conn, payload)
	if len(got) != 1 || got[0].ID != ts.ID {
		t.Fatalf("expected sub-agent task %s, got %+v", ts.ID, got)
	}
	// When subagent has no active tasks, falls back to env BOSSMAN_AGENT tasks.
	payload.AgentID = "idle-agent"
	got = hookStopTasks(ctx, conn, payload)
	if len(got) != 1 || got[0].ID != tp.ID {
		t.Fatalf("expected fallback parent task %s, got %+v", tp.ID, got)
	}
}

func TestRunVerifyCommandKillsProcessGroupOnTimeout(t *testing.T) {
	marker := fmt.Sprintf("bmverifymarker%d", time.Now().UnixNano())
	start := time.Now()
	code, _ := runVerifyCommand("sleep 30 & exec -a "+marker+" sleep 30", 200*time.Millisecond)
	elapsed := time.Since(start)
	if code == 0 {
		t.Fatal("expected non-zero exit on timeout")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("verify timeout took too long (orphan child holding pipes?): %v", elapsed)
	}
	// Give OS a moment to reap and confirm no marker process remains.
	time.Sleep(100 * time.Millisecond)
	out, err := exec.Command("pgrep", "-f", marker).CombinedOutput()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		t.Fatalf("orphan process still running after timeout (%s): %s", marker, out)
	}
}
