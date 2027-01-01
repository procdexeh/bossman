package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/procdexeh/bossman/internal/db"
)

func TestCLIDoneVerifyFlow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	capture := func(args ...string) (string, error) {
		return captureStdout(t, func() error { return run(args) })
	}
	addTask := func(title string) db.Task {
		t.Helper()
		out, err := capture("add", title, "--json")
		if err != nil {
			t.Fatalf("add: %v", err)
		}
		var task db.Task
		if err := json.Unmarshal([]byte(out), &task); err != nil {
			t.Fatalf("decode add: %v", err)
		}
		return task
	}
	startTask := func(id, agent string) {
		t.Helper()
		if _, err := capture("start", id, "--agent", agent); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
	}

	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer conn.Close()

	// Failing verify without --unverified leaves the task in_progress.
	task := addTask("verify failure task")
	startTask(task.ID, "alice")
	_, err = capture("done", task.ID, "--verify", "echo boom >&2; exit 3")
	if err == nil {
		t.Fatal("done --verify failing command returned nil error, want non-zero failure")
	}
	if !strings.Contains(err.Error(), "verification failed for "+task.ID) ||
		!strings.Contains(err.Error(), "exit 3") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("verify failure error = %q, want id, exit 3, and output tail", err)
	}
	got, err := db.GetTask(ctx, conn, task.ID)
	if err != nil {
		t.Fatalf("GetTask after failed verify: %v", err)
	}
	if got.Status != "in_progress" || got.Owner != "alice" || got.LeaseUntil == nil {
		t.Errorf("task after failed verify = %+v, want in_progress owned by alice with lease", got)
	}
	if got.Verified || got.VerifyCmd != "" {
		t.Errorf("task after failed verify verified=%v verify_cmd=%q, want false/\"\"", got.Verified, got.VerifyCmd)
	}
	events, err := db.RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("expected note event after failed verify")
	}
	last := events[len(events)-1]
	if last.Kind != "note" || !strings.Contains(last.Payload, "verify failed (exit 3)") || !strings.Contains(last.Payload, "boom") {
		t.Errorf("last event after failed verify = %+v, want verify failed note with output", last)
	}

	// Passing verify closes with verified=true and human output marks [verified].
	human, err := capture("done", task.ID, "--verify", "true", "--result", "verified result")
	if err != nil {
		t.Fatalf("done --verify true: %v", err)
	}
	if !strings.Contains(human, "done "+task.ID+" [verified] "+task.Title) {
		t.Errorf("human verified done output = %q, want [verified] marker", human)
	}
	got, err = db.GetTask(ctx, conn, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "done" || !got.Verified || got.VerifyCmd != "true" || got.Result != "verified result" {
		t.Errorf("verified done task = %+v, want done verified true verify_cmd true", got)
	}
	events, err = db.RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	foundPassNote := false
	for _, ev := range events {
		if ev.Kind == "note" && strings.Contains(ev.Payload, "verify passed (exit 0): true") {
			foundPassNote = true
		}
	}
	if !foundPassNote {
		t.Errorf("events = %+v, want verify passed note", events)
	}

	// Omitted --result defaults to "verified: <cmd>"; JSON exposes verified fields.
	task2 := addTask("verify default result")
	startTask(task2.ID, "alice")
	out, err := capture("done", task2.ID, "--verify", "true", "--json")
	if err != nil {
		t.Fatalf("done --verify true --json: %v", err)
	}
	var res doneResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode done --json: %v", err)
	}
	if !res.Task.Verified || res.Task.VerifyCmd != "true" || res.Task.Result != "verified: true" {
		t.Errorf("default verified done = %+v", res.Task)
	}

	// --unverified closes despite a failing verify command.
	task3 := addTask("verify unverified override")
	startTask(task3.ID, "alice")
	out, err = capture("done", task3.ID, "--verify", "exit 7", "--unverified", "--json")
	if err != nil {
		t.Fatalf("done --verify exit 7 --unverified: %v", err)
	}
	var res3 doneResult
	if err := json.Unmarshal([]byte(out), &res3); err != nil {
		t.Fatalf("decode unverified done: %v", err)
	}
	if res3.Task.Status != "done" || res3.Task.Verified || res3.Task.VerifyCmd != "exit 7" {
		t.Errorf("forced close task = %+v, want done verified=false verify_cmd=exit 7", res3.Task)
	}
	events3, err := db.RecentEvents(ctx, conn, task3.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	foundForced := false
	for _, ev := range events3 {
		if ev.Kind == "note" && strings.Contains(ev.Payload, "verify failed (exit 7)") && strings.Contains(ev.Payload, "forced close with --unverified") {
			foundForced = true
		}
	}
	if !foundForced {
		t.Errorf("events after --unverified = %+v, want forced-close note", events3)
	}

	// Plain done has verified=false, verify_cmd="".
	task4 := addTask("plain done task")
	out, err = capture("done", task4.ID, "--result", "plain", "--json")
	if err != nil {
		t.Fatalf("plain done: %v", err)
	}
	var res4 doneResult
	if err := json.Unmarshal([]byte(out), &res4); err != nil {
		t.Fatal(err)
	}
	if res4.Task.Verified || res4.Task.VerifyCmd != "" {
		t.Errorf("plain done verified=%v verify_cmd=%q, want false/\"\"", res4.Task.Verified, res4.Task.VerifyCmd)
	}

	// Human status marks verified completions.
	humanStatus, err := capture("status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(humanStatus, "[verified]") {
		t.Errorf("status human output missing [verified]:\n%s", humanStatus)
	}
	var st db.StatusResult
	if _, err := capture("status", "--json"); err != nil {
		t.Fatal(err)
	}
	statusOut, _ := capture("status", "--json")
	if err := json.Unmarshal([]byte(statusOut), &st); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	sawVerified := false
	for _, r := range st.RecentDone {
		if r.ID == task.ID && r.Verified {
			sawVerified = true
		}
	}
	if !sawVerified {
		t.Errorf("status recent_done missing verified task %s: %+v", task.ID, st.RecentDone)
	}
}

func TestCLIShowFilesAndStatusRecentFiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "bossman.db")
	t.Setenv("BOSSMAN_DB", dbPath)
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	task, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "touch files task"})
	if err != nil {
		t.Fatalf("add task: %v", err)
	}
	if _, err := db.StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatalf("start task: %v", err)
	}
	if err := db.RecordFileTouch(ctx, conn, task.ID, "internal/a.go", "alice", "edit"); err != nil {
		t.Fatalf("record a: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := db.RecordFileTouch(ctx, conn, task.ID, "internal/b.go", "alice", "write"); err != nil {
		t.Fatalf("record b: %v", err)
	}
	emptyTask, err := db.AddTask(ctx, conn, db.AddTaskInput{Title: "no files task"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	capture := func(args ...string) (string, error) {
		return captureStdout(t, func() error { return run(args) })
	}

	showOut, err := capture("show", task.ID, "--json")
	if err != nil {
		t.Fatalf("show --json: %v", err)
	}
	var show struct {
		Files []db.FileTouch `json:"files"`
	}
	if err := json.Unmarshal([]byte(showOut), &show); err != nil {
		t.Fatalf("decode show --json: %v", err)
	}
	if len(show.Files) != 2 {
		t.Fatalf("show files = %+v, want 2", show.Files)
	}
	if show.Files[0].Path != "internal/b.go" || show.Files[0].Action != "write" || show.Files[0].Agent != "alice" {
		t.Errorf("show files[0] = %+v, want internal/b.go write alice", show.Files[0])
	}
	if show.Files[1].Path != "internal/a.go" {
		t.Errorf("show files[1] = %+v, want internal/a.go", show.Files[1])
	}

	showHuman, err := capture("show", task.ID)
	if err != nil {
		t.Fatalf("show human: %v", err)
	}
	for _, want := range []string{"Files touched:", "internal/b.go", "write", "alice"} {
		if !strings.Contains(showHuman, want) {
			t.Errorf("show human output missing %q:\n%s", want, showHuman)
		}
	}
	showEmpty, err := capture("show", emptyTask.ID)
	if err != nil {
		t.Fatalf("show empty human: %v", err)
	}
	if !strings.Contains(showEmpty, "Files touched: (none)") {
		t.Errorf("show empty output = %s, want Files touched: (none)", showEmpty)
	}

	statusOut, err := capture("status", "--json")
	if err != nil {
		t.Fatalf("status --json: %v", err)
	}
	var st db.StatusResult
	if err := json.Unmarshal([]byte(statusOut), &st); err != nil {
		t.Fatalf("decode status --json: %v", err)
	}
	var entry *db.StatusEntry
	for i := range st.ActiveTasks {
		if st.ActiveTasks[i].ID == task.ID {
			entry = &st.ActiveTasks[i]
		}
	}
	if entry == nil {
		t.Fatalf("active task %s missing from status: %+v", task.ID, st.ActiveTasks)
	}
	if entry.FileCount != 2 || len(entry.RecentFiles) != 2 || entry.RecentFiles[0] != "internal/b.go" || entry.RecentFiles[1] != "internal/a.go" {
		t.Errorf("status active recent_files = %+v file_count=%d, want [internal/b.go internal/a.go] count 2", entry.RecentFiles, entry.FileCount)
	}

	statusHuman, err := capture("status")
	if err != nil {
		t.Fatalf("status human: %v", err)
	}
	if !strings.Contains(statusHuman, "files=2") || !strings.Contains(statusHuman, "(b.go, a.go)") {
		t.Errorf("status human output missing file summary:\n%s", statusHuman)
	}
}
