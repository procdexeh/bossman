package db

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRecordFileTouchUpsertAndQueries(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "file touch task"})
	other := mustAdd(t, conn, AddTaskInput{Title: "other task"})

	if err := RecordFileTouch(ctx, conn, task.ID, "internal/a.go", "alice", "write"); err != nil {
		t.Fatalf("RecordFileTouch first: %v", err)
	}
	first, err := ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatalf("ListFilesForTask: %v", err)
	}
	if len(first) != 1 || first[0].Action != "write" || first[0].Agent != "alice" || first[0].Path != "internal/a.go" {
		t.Fatalf("first file touch = %+v", first)
	}
	firstUpdated := first[0].UpdatedAt

	time.Sleep(5 * time.Millisecond)
	if err := RecordFileTouch(ctx, conn, task.ID, "internal/a.go", "alice", "edit"); err != nil {
		t.Fatalf("RecordFileTouch upsert: %v", err)
	}
	rows, err := ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("after upsert rows = %d, want 1: %+v", len(rows), rows)
	}
	if rows[0].Action != "edit" {
		t.Errorf("upsert action = %q, want edit", rows[0].Action)
	}
	if rows[0].UpdatedAt <= firstUpdated {
		t.Errorf("upsert updated_at = %q, want > %q", rows[0].UpdatedAt, firstUpdated)
	}

	// Different agent keeps a separate row for the same path.
	time.Sleep(5 * time.Millisecond)
	if err := RecordFileTouch(ctx, conn, task.ID, "internal/a.go", "bob", "write"); err != nil {
		t.Fatal(err)
	}
	// Another path for alice, most recent.
	time.Sleep(5 * time.Millisecond)
	if err := RecordFileTouch(ctx, conn, task.ID, "internal/b.go", "alice", "edit"); err != nil {
		t.Fatal(err)
	}
	rows, err = ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3: %+v", len(rows), rows)
	}
	if rows[0].Path != "internal/b.go" {
		t.Errorf("most recent path = %q, want internal/b.go", rows[0].Path)
	}

	paths, err := ListRecentFilePaths(ctx, conn, task.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || paths[0] != "internal/b.go" || paths[1] != "internal/a.go" {
		t.Errorf("recent paths = %v, want [internal/b.go internal/a.go]", paths)
	}
	count, err := CountFilesForTask(ctx, conn, task.ID)
	if err != nil || count != 2 {
		t.Errorf("CountFilesForTask = %d err=%v, want 2", count, err)
	}
	otherRows, err := ListFilesForTask(ctx, conn, other.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(otherRows) != 0 {
		t.Errorf("other task files = %+v, want none", otherRows)
	}
}

func TestDoneTaskVerifiedAndOptions(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	verifiedTask := mustAdd(t, conn, AddTaskInput{Title: "verified done"})
	done, _, err := DoneTaskWithOptions(ctx, conn, verifiedTask.ID, DoneOptions{
		Result:    "all green",
		Agent:     "alice",
		Verified:  true,
		VerifyCmd: "go test ./...",
		Note:      "verify passed (exit 0): go test ./...",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !done.Verified || done.VerifyCmd != "go test ./..." {
		t.Fatalf("done verified fields = %v/%q", done.Verified, done.VerifyCmd)
	}
	events, err := RecentEvents(ctx, conn, verifiedTask.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Kind != "note" || !strings.Contains(events[0].Payload, "verify passed") || events[1].Kind != "done" {
		t.Fatalf("events = %+v, want note then done", events)
	}

	plainTask := mustAdd(t, conn, AddTaskInput{Title: "plain done"})
	plain, _, err := DoneTask(ctx, conn, plainTask.ID, "plain result", "", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if plain.Verified || plain.VerifyCmd != "" {
		t.Errorf("plain done verified fields = %v/%q, want false/\"\"", plain.Verified, plain.VerifyCmd)
	}
}
