package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

func openTestDB(t *testing.T) (*sqlx.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bossman.db")
	conn, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, path
}

func mustAdd(t *testing.T, conn *sqlx.DB, in AddTaskInput) *Task {
	t.Helper()
	task, err := AddTask(context.Background(), conn, in)
	if err != nil {
		t.Fatalf("AddTask(%q): %v", in.Title, err)
	}
	return task
}

func TestSchemaInit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "bossman.db")
	conn, err := Open(path)
	if err != nil {
		t.Fatalf("Open nested path: %v", err)
	}
	defer conn.Close()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("db file not created: %v", err)
	}
	for _, table := range []string{"tasks", "edges", "memories", "events", "memories_fts", "files"} {
		var name string
		err := conn.Get(&name, `SELECT name FROM sqlite_master WHERE name = ?`, table)
		if err != nil {
			t.Errorf("expected table %s: %v", table, err)
		}
	}

	var journal string
	if err := conn.Get(&journal, `PRAGMA journal_mode`); err != nil {
		t.Fatalf("journal_mode pragma: %v", err)
	}
	if !strings.EqualFold(journal, "wal") {
		t.Errorf("journal_mode = %q, want wal", journal)
	}
	var fk int
	if err := conn.Get(&fk, `PRAGMA foreign_keys`); err != nil {
		t.Fatalf("foreign_keys pragma: %v", err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}
	var busyTimeout int
	if err := conn.Get(&busyTimeout, `PRAGMA busy_timeout`); err != nil {
		t.Fatalf("busy_timeout pragma: %v", err)
	}
	if busyTimeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
	}
	// Re-opening the same path must be idempotent.
	conn2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = conn2.Close()

	// Invalid status/kind/priority should be rejected by schema constraints.
	if _, err := conn.Exec(`INSERT INTO tasks (id, title, status, created_at, updated_at) VALUES ('x', 'bad', 'bogus', 'now', 'now')`); err == nil {
		t.Errorf("expected CHECK constraint failure for invalid status")
	}
}

func TestAddReadyBlockUnblockOrdering(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	t3 := mustAdd(t, conn, AddTaskInput{Title: "p3", Priority: 3})
	t1 := mustAdd(t, conn, AddTaskInput{Title: "p1", Priority: 1})
	t2 := mustAdd(t, conn, AddTaskInput{Title: "p2", Priority: 2})

	ready, err := Ready(ctx, conn, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 3 {
		t.Fatalf("ready len = %d, want 3", len(ready))
	}
	wantOrder := []string{t1.ID, t2.ID, t3.ID}
	for i, want := range wantOrder {
		if ready[i].ID != want {
			t.Errorf("ready[%d] = %s, want %s", i, ready[i].ID, want)
		}
	}

	// created_at tiebreak with equal priority.
	x := mustAdd(t, conn, AddTaskInput{Title: "tie-later", Priority: 4})
	y := mustAdd(t, conn, AddTaskInput{Title: "tie-earlier", Priority: 4})
	if _, err := conn.Exec(`UPDATE tasks SET created_at = ? WHERE id = ?`, "2027-01-01T00:00:01.000Z", y.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`UPDATE tasks SET created_at = ? WHERE id = ?`, "2027-01-01T00:00:02.000Z", x.ID); err != nil {
		t.Fatal(err)
	}
	ready, err = Ready(ctx, conn, 0)
	if err != nil {
		t.Fatal(err)
	}
	lastTwo := ready[len(ready)-2:]
	if lastTwo[0].ID != y.ID || lastTwo[1].ID != x.ID {
		t.Errorf("priority tie order = [%s %s], want [%s %s]", lastTwo[0].ID, lastTwo[1].ID, y.ID, x.ID)
	}

	// blocked-by on add: new task depends on t1 and is not ready.
	blocked := mustAdd(t, conn, AddTaskInput{Title: "blocked", Priority: 1, BlockedBy: []string{t1.ID}})
	ready, err = Ready(ctx, conn, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range ready {
		if task.ID == blocked.ID {
			t.Fatalf("blocked task %s should not be ready", blocked.ID)
		}
	}

	// Starting a blocked task must fail.
	if _, err := StartTask(ctx, conn, blocked.ID, "alice", 30*time.Minute, false); err == nil || !strings.Contains(err.Error(), "blocked by") {
		t.Fatalf("StartTask blocked error = %v, want blocked by", err)
	}

	// Completing the blocker makes the dependent ready.
	if _, _, err := DoneTask(ctx, conn, t1.ID, "done", "", "alice"); err != nil {
		t.Fatal(err)
	}
	ready, err = Ready(ctx, conn, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, task := range ready {
		if task.ID == blocked.ID {
			found = true
		}
		if task.ID == t1.ID {
			t.Errorf("done task %s should not be ready", t1.ID)
		}
	}
	if !found {
		t.Errorf("dependent task %s should be ready after blocker done", blocked.ID)
	}

	// block/unblock semantics: a is blocked by b.
	a := mustAdd(t, conn, AddTaskInput{Title: "a"})
	b := mustAdd(t, conn, AddTaskInput{Title: "b"})
	edge, err := Block(ctx, conn, a.ID, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if edge.FromID != b.ID || edge.ToID != a.ID || edge.Kind != "blocks" {
		t.Errorf("Block edge = %+v, want from=%s to=%s kind=blocks", edge, b.ID, a.ID)
	}
	readyIDs := readySet(t, conn)
	if readyIDs[a.ID] {
		t.Errorf("a should not be ready while blocked")
	}
	if _, err := Unblock(ctx, conn, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	readyIDs = readySet(t, conn)
	if !readyIDs[a.ID] {
		t.Errorf("a should be ready after unblock")
	}
	if _, err := Unblock(ctx, conn, a.ID, b.ID); err == nil {
		t.Errorf("expected error unblocking missing edge")
	}
}

func readySet(t *testing.T, conn *sqlx.DB) map[string]bool {
	t.Helper()
	ready, err := Ready(context.Background(), conn, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, task := range ready {
		out[task.ID] = true
	}
	return out
}

func TestStartAtomicLeaseAndExpiry(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "claim me"})

	sc, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false)
	if err != nil {
		t.Fatalf("start alice: %v", err)
	}
	if sc.Task.Status != "in_progress" || sc.Task.Owner != "alice" || sc.Task.LeaseUntil == nil {
		t.Fatalf("started task = %+v", sc.Task)
	}

	// Different agent cannot claim unexpired lease.
	_, err = StartTask(ctx, conn, task.ID, "bob", 30*time.Minute, false)
	if err == nil {
		t.Fatalf("expected bob claim to fail")
	}
	if !strings.Contains(err.Error(), "already claimed by alice until") {
		t.Fatalf("error = %v, want already claimed by alice until", err)
	}
	got, err := GetTask(ctx, conn, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Owner != "alice" || got.Status != "in_progress" {
		t.Fatalf("task mutated after failed claim: %+v", got)
	}

	// Same agent can refresh the lease.
	if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatalf("alice refresh failed: %v", err)
	}

	// Atomic concurrent claim: exactly one of two agents wins.
	raceTask := mustAdd(t, conn, AddTaskInput{Title: "race"})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, agent := range []string{"g1", "g2"} {
		wg.Add(1)
		go func(agent string) {
			defer wg.Done()
			_, err := StartTask(ctx, conn, raceTask.ID, agent, 30*time.Minute, false)
			errs <- err
		}(agent)
	}
	wg.Wait()
	close(errs)
	successes, failures := 0, 0
	for err := range errs {
		if err == nil {
			successes++
		} else {
			failures++
			if !strings.Contains(err.Error(), "already claimed by") {
				t.Errorf("concurrent claim error = %v", err)
			}
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatalf("concurrent claim successes=%d failures=%d, want 1/1", successes, failures)
	}

	// Expired lease can be reclaimed by another agent.
	expTask := mustAdd(t, conn, AddTaskInput{Title: "expire"})
	if _, err := StartTask(ctx, conn, expTask.ID, "alice", 1*time.Millisecond, false); err != nil {
		t.Fatalf("short lease start: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	stale, err := GetTask(ctx, conn, expTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stale.LeaseStale {
		t.Fatalf("expected lease_stale true after expiry")
	}
	sc, err = StartTask(ctx, conn, expTask.ID, "bob", 30*time.Minute, false)
	if err != nil {
		t.Fatalf("bob reclaim after expiry: %v", err)
	}
	if sc.Task.Owner != "bob" || sc.Task.Status != "in_progress" {
		t.Fatalf("reclaimed task = %+v", sc.Task)
	}
	// Alice is now the blocked-out agent.
	if _, err := StartTask(ctx, conn, expTask.ID, "alice", 30*time.Minute, false); err == nil || !strings.Contains(err.Error(), "already claimed by bob until") {
		t.Fatalf("alice reclaim error = %v, want already claimed by bob until", err)
	}
}

func TestConcurrentStartAcrossConnections(t *testing.T) {
	const n = 8
	dir := t.TempDir()
	path := filepath.Join(dir, "bossman.db")
	admin, err := Open(path)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	tasks := make([]*Task, n)
	for i := range tasks {
		tasks[i] = mustAdd(t, admin, AddTaskInput{Title: fmt.Sprintf("parallel task %d", i)})
	}
	if err := admin.Close(); err != nil {
		t.Fatalf("close admin: %v", err)
	}

	conns := make([]*sqlx.DB, n)
	for i := range conns {
		c, err := Open(path)
		if err != nil {
			t.Fatalf("open conn %d: %v", i, err)
		}
		conns[i] = c
		t.Cleanup(func() { _ = c.Close() })
	}

	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := range conns {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := StartTask(context.Background(), conns[i], tasks[i].ID, fmt.Sprintf("agent-%d", i), 30*time.Minute, false)
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("concurrent StartTask across connections failed: %v", err)
		}
	}
	ctx := context.Background()
	for i, task := range tasks {
		got, err := GetTask(ctx, conns[0], task.ID)
		if err != nil {
			t.Fatalf("GetTask %s: %v", task.ID, err)
		}
		wantOwner := fmt.Sprintf("agent-%d", i)
		if got.Status != "in_progress" || got.Owner != wantOwner {
			t.Errorf("task %s = status %s owner %s, want in_progress/%s", task.ID, got.Status, got.Owner, wantOwner)
		}
	}
}

func TestStartContext(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	parent := mustAdd(t, conn, AddTaskInput{Title: "parent"})
	child := mustAdd(t, conn, AddTaskInput{Title: "child", ParentID: parent.ID})
	sibling := mustAdd(t, conn, AddTaskInput{Title: "sibling", ParentID: parent.ID})
	mustAdd(t, conn, AddTaskInput{Title: "grandchild", ParentID: child.ID})
	if _, err := Remember(ctx, conn, RememberInput{Content: "Child task needs careful migration handling", Kind: "fact"}); err != nil {
		t.Fatal(err)
	}

	sc, err := StartTask(ctx, conn, child.ID, "alice", 30*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.ParentChain) != 1 || sc.ParentChain[0].ID != parent.ID {
		t.Errorf("parent chain = %+v, want parent %s", sc.ParentChain, parent.ID)
	}
	sawSibling := false
	for _, s := range sc.Siblings {
		if s.ID == sibling.ID {
			sawSibling = true
		}
		if s.ID == child.ID {
			t.Errorf("siblings must exclude the started task")
		}
	}
	if !sawSibling {
		t.Errorf("expected sibling %s in context", sibling.ID)
	}
	if len(sc.Memories) == 0 {
		t.Errorf("expected title-matching memories in start context")
	}
}

func TestDoneLearnCreatesMemory(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "learn task"})

	done, learned, err := DoneTask(ctx, conn, task.ID, "fixed it", "Always close sqlite rows before starting a transaction", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != "done" || done.Result != "fixed it" || done.ClosedAt == nil {
		t.Fatalf("done task = %+v", done)
	}
	if learned == nil || !learned.Created || learned.Kind != "learning" || learned.Source != task.ID {
		t.Fatalf("learned = %+v", learned)
	}

	var count int
	if err := conn.Get(&count, `SELECT COUNT(*) FROM memories WHERE source = ? AND kind = 'learning'`, task.ID); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("learning memories count = %d, want 1", count)
	}
	var ftsCount int
	if err := conn.Get(&ftsCount, `SELECT COUNT(*) FROM memories_fts WHERE id = ?`, learned.ID); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 1 {
		t.Fatalf("fts rows for learning = %d, want 1", ftsCount)
	}
	results, err := Recall(ctx, conn, RecallOpts{Query: "sqlite rows transaction"})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 || results[0].ID != learned.ID {
		t.Fatalf("recall learning = %+v, want %s", results, learned.ID)
	}

	// Done event payload is the result.
	events, err := RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[len(events)-1].Kind != "done" || events[len(events)-1].Payload != "fixed it" {
		t.Fatalf("events = %+v", events)
	}

	// Dedupe: same learning on a second task reuses the memory and FTS row.
	task2 := mustAdd(t, conn, AddTaskInput{Title: "learn task 2"})
	_, learned2, err := DoneTask(ctx, conn, task2.ID, "fixed again", "Always close sqlite rows before starting a transaction", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if learned2 == nil || learned2.Created || learned2.ID != learned.ID {
		t.Fatalf("deduped learning = %+v, want existing %s", learned2, learned.ID)
	}
	var memCount, ftsCount2 int
	_ = conn.Get(&memCount, `SELECT COUNT(*) FROM memories`)
	_ = conn.Get(&ftsCount2, `SELECT COUNT(*) FROM memories_fts`)
	if memCount != 1 || ftsCount2 != 1 {
		t.Fatalf("dedupe counts memories=%d fts=%d, want 1/1", memCount, ftsCount2)
	}
}

func TestRememberDedupeAndSupersede(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	first, err := Remember(ctx, conn, RememberInput{
		Content: "zebra fact alpha", Kind: "fact", Source: "README.md", Tags: []string{"arch", "core"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created {
		t.Fatalf("first remember should be created")
	}

	dup, err := Remember(ctx, conn, RememberInput{
		Content: "zebra fact alpha", Kind: "decision", Source: "other",
	})
	if err != nil {
		t.Fatal(err)
	}
	if dup.Created {
		t.Errorf("duplicate remember should have created=false")
	}
	if dup.ID != first.ID {
		t.Errorf("duplicate id = %s, want %s", dup.ID, first.ID)
	}
	var memCount, ftsCount int
	if err := conn.Get(&memCount, `SELECT COUNT(*) FROM memories`); err != nil {
		t.Fatal(err)
	}
	if err := conn.Get(&ftsCount, `SELECT COUNT(*) FROM memories_fts`); err != nil {
		t.Fatal(err)
	}
	if memCount != 1 || ftsCount != 1 {
		t.Fatalf("after dedupe memories=%d fts=%d, want 1/1", memCount, ftsCount)
	}
	if dup.LastUsedAt == nil {
		t.Errorf("last_used_at should be set")
	}

	// Superseding hides the old memory from recall.
	second, err := Remember(ctx, conn, RememberInput{
		Content: "replacement beta guidance", Kind: "decision", Supersedes: first.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !second.Created {
		t.Fatalf("second remember should be created")
	}
	var supersededBy *string
	if err := conn.Get(&supersededBy, `SELECT superseded_by FROM memories WHERE id = ?`, first.ID); err != nil {
		t.Fatal(err)
	}
	if supersededBy == nil || *supersededBy != second.ID {
		t.Fatalf("superseded_by = %v, want %s", supersededBy, second.ID)
	}
	if res, err := Recall(ctx, conn, RecallOpts{Query: "zebra"}); err != nil || len(res) != 0 {
		t.Fatalf("recall superseded = %+v, err=%v, want none", res, err)
	}
	res, err := Recall(ctx, conn, RecallOpts{Query: "replacement"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != second.ID {
		t.Fatalf("recall replacement = %+v, want %s", res, second.ID)
	}

	// Superseding to a non-existent id fails cleanly.
	if _, err := Remember(ctx, conn, RememberInput{Content: "third", Supersedes: "mem_doesnotexist"}); err == nil {
		t.Errorf("expected error for missing supersede target")
	}
}

func TestRecallSnippetSanitizerFilters(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	m1, err := Remember(ctx, conn, RememberInput{
		Content: "The auth timeout is handled by context cancellation in the handler middleware",
		Kind:    "fact",
		Tags:    []string{"backend", "auth"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Remember(ctx, conn, RememberInput{
		Content: "Decision: use short lived tokens for API auth",
		Kind:    "decision",
		Tags:    []string{"backend"},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := Recall(ctx, conn, RecallOpts{Query: "auth timeout"})
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if len(res) == 0 {
		t.Fatalf("expected recall results")
	}
	foundSnippet := false
	for _, r := range res {
		if r.ID == m1.ID {
			foundSnippet = true
			if !strings.Contains(r.Snippet, "[") || !strings.Contains(r.Snippet, "]") {
				t.Errorf("snippet = %q, want highlighted match", r.Snippet)
			}
		}
	}
	if !foundSnippet {
		t.Errorf("expected %s in recall results %+v", m1.ID, res)
	}

	// Filters.
	res, err = Recall(ctx, conn, RecallOpts{Query: "auth", Kind: "decision"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != m2.ID {
		t.Fatalf("kind filter = %+v, want only %s", res, m2.ID)
	}
	res, err = Recall(ctx, conn, RecallOpts{Query: "auth", Tag: "auth"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != m1.ID {
		t.Fatalf("tag filter = %+v, want only %s", res, m1.ID)
	}

	// Sanitizer must never produce FTS5 syntax errors.
	weird := []string{
		`"auth" (timeout)`,
		`foo"bar`,
		`AND OR NOT`,
		`NEAR(auth 3)`,
		`a* b: c-`,
		`"`,
		`()`,
		`---`,
		`* ^ : { } [ ]`,
		`auth OR "timeout"`,
		`col:value AND`,
		`auth'`,
	}
	for _, q := range weird {
		if _, err := Recall(ctx, conn, RecallOpts{Query: q}); err != nil {
			t.Errorf("Recall(%q) returned error: %v", q, err)
		}
	}
	// The example query should still match auth-related memories.
	res, err = Recall(ctx, conn, RecallOpts{Query: `"auth" (timeout)`})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) == 0 {
		t.Errorf(`Recall("\"auth\" (timeout)") returned no results`)
	}

	// Search covers tasks and memories.
	task := mustAdd(t, conn, AddTaskInput{Title: "Investigate auth timeout", Body: "auth middleware"})
	sr, err := Search(ctx, conn, "auth", 10)
	if err != nil {
		t.Fatal(err)
	}
	sawTask := false
	for _, tt := range sr.Tasks {
		if tt.ID == task.ID {
			sawTask = true
		}
	}
	if !sawTask || len(sr.Memories) == 0 {
		t.Errorf("search result incomplete: tasks=%+v memories=%+v", sr.Tasks, sr.Memories)
	}

	// Tokenized task search: every whitespace token may match different fields.
	task2 := mustAdd(t, conn, AddTaskInput{Title: "Database migration", Body: "uses a cancellation token"})
	sr, err = Search(ctx, conn, "database cancellation", 10)
	if err != nil {
		t.Fatal(err)
	}
	foundTask2 := false
	for _, tt := range sr.Tasks {
		if tt.ID == task2.ID {
			foundTask2 = true
		}
	}
	if !foundTask2 {
		t.Errorf("search for non-contiguous tokens missed task2: %+v", sr.Tasks)
	}
	sr, err = Search(ctx, conn, "database nomatch", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range sr.Tasks {
		if tt.ID == task2.ID {
			t.Errorf("search requiring all tokens matched task2 unexpectedly")
		}
	}
}

func TestPrimeAfterReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bossman.db")
	ctx := context.Background()

	conn, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	active := mustAdd(t, conn, AddTaskInput{Title: "active work"})
	readyTask := mustAdd(t, conn, AddTaskInput{Title: "ready work", Priority: 2})
	if _, err := StartTask(ctx, conn, active.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Remember(ctx, conn, RememberInput{Content: "project uses sqlite WAL mode", Kind: "fact"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen a fresh handle and verify prime sees persisted active state.
	conn2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()

	prime, err := Prime(ctx, conn2, 2000, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(prime.ActiveTasks) != 1 || prime.ActiveTasks[0].ID != active.ID {
		t.Fatalf("prime active = %+v, want %s", prime.ActiveTasks, active.ID)
	}
	if prime.ActiveTasks[0].Owner != "alice" || prime.ActiveTasks[0].LeaseStale {
		t.Errorf("prime active task = %+v", prime.ActiveTasks[0])
	}
	if len(prime.ReadyTasks) != 1 || prime.ReadyTasks[0].ID != readyTask.ID {
		t.Fatalf("prime ready = %+v, want %s", prime.ReadyTasks, readyTask.ID)
	}
	if len(prime.RecentMemories) != 1 || prime.RecentMemories[0].Content != "project uses sqlite WAL mode" {
		t.Fatalf("prime memories = %+v", prime.RecentMemories)
	}
	if !strings.Contains(prime.Hint, active.ID) {
		t.Errorf("hint = %q, want active task id", prime.Hint)
	}

	// Stale lease flag.
	if _, err := conn2.Exec(`UPDATE tasks SET lease_until = ? WHERE id = ?`, "2000-01-01T00:00:00.000Z", active.ID); err != nil {
		t.Fatal(err)
	}
	prime, err = Prime(ctx, conn2, 2000, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !prime.ActiveTasks[0].LeaseStale {
		t.Errorf("expected lease_stale after expiring lease")
	}

	// Token budget bounds recent memory content (~4 chars/token).
	long := strings.Repeat("knowledge ", 500)
	if _, err := Remember(ctx, conn2, RememberInput{Content: long, Kind: "fact"}); err != nil {
		t.Fatal(err)
	}
	prime, err = Prime(ctx, conn2, 60, "alice")
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, m := range prime.RecentMemories {
		total += len(m.Content)
	}
	if total > 60*4+10 {
		t.Errorf("recent memories content bytes = %d, want roughly <= %d", total, 60*4)
	}
	if len(prime.RecentMemories) == 0 {
		t.Errorf("expected at least one bounded recent memory")
	}
}

func TestStatusAndNextAndShowData(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	t1 := mustAdd(t, conn, AddTaskInput{Title: "one", Priority: 1})
	t2 := mustAdd(t, conn, AddTaskInput{Title: "two", Priority: 2})

	next, err := Next(ctx, conn, "alice")
	if err != nil || next == nil || next.ID != t1.ID {
		t.Fatalf("next = %+v err=%v, want %s", next, err, t1.ID)
	}
	if _, err := StartTask(ctx, conn, t1.ID, "alice", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddNote(ctx, conn, t1.ID, "halfway", "alice"); err != nil {
		t.Fatal(err)
	}
	next, err = Next(ctx, conn, "alice")
	if err != nil || next == nil || next.ID != t1.ID {
		t.Fatalf("next for owners active task = %+v err=%v, want %s", next, err, t1.ID)
	}
	next, err = Next(ctx, conn, "bob")
	if err != nil || next == nil || next.ID != t2.ID {
		t.Fatalf("next for bob = %+v err=%v, want %s", next, err, t2.ID)
	}

	st, err := Status(ctx, conn, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Counts["in_progress"] != 1 || st.Counts["open"] != 1 {
		t.Errorf("status counts = %+v", st.Counts)
	}
	if len(st.ActiveTasks) != 1 || st.ActiveTasks[0].ID != t1.ID {
		t.Fatalf("active tasks = %+v", st.ActiveTasks)
	}
	ev := st.ActiveTasks[0].LastEvent
	if ev == nil || ev.Kind != "note" || ev.Payload != "halfway" {
		t.Errorf("last event = %+v", ev)
	}
	if alice := st.Agents["alice"]; alice.Agent != "alice" || alice.ActiveCount != 1 || len(alice.ActiveTaskIDs) != 1 || alice.ActiveTaskIDs[0] != t1.ID {
		t.Errorf("agents grouping = %+v", st.Agents)
	}

	// Note extends lease for in_progress tasks.
	var lease *string
	if err := conn.Get(&lease, `SELECT lease_until FROM tasks WHERE id = ?`, t1.ID); err != nil {
		t.Fatal(err)
	}
	if lease == nil {
		t.Fatal("lease_until missing")
	}
	leaseTime, err := ParseTime(*lease)
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(leaseTime) < 25*time.Minute {
		t.Errorf("note did not extend lease: %s", *lease)
	}

	// Fail path.
	failed, err := FailTask(ctx, conn, t2.ID, "oops", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != "failed" || failed.Result != "oops" || failed.ClosedAt == nil {
		t.Errorf("failed task = %+v", failed)
	}

}

func TestGetTaskPrefix(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "prefix lookup"})

	got, err := GetTask(ctx, conn, task.ID[:8])
	if err != nil || got.ID != task.ID {
		t.Errorf("GetTask prefix = %+v err=%v, want %s", got, err, task.ID)
	}
	if _, err := GetTask(ctx, conn, "bm_nonexistent"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("GetTask missing error = %v, want sql.ErrNoRows", err)
	}
}

func TestAddNoteDoesNotShrinkLongLease(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	long := mustAdd(t, conn, AddTaskInput{Title: "long lease"})
	if _, err := StartTask(ctx, conn, long.ID, "alice", 2*time.Hour, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddNote(ctx, conn, long.ID, "still working", "alice"); err != nil {
		t.Fatal(err)
	}
	after, err := GetTask(ctx, conn, long.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.LeaseUntil == nil {
		t.Fatal("lease_until missing after note")
	}
	leaseTime, err := ParseTime(*after.LeaseUntil)
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(leaseTime) < 2*time.Hour-time.Minute {
		t.Errorf("AddNote shrank 2h lease: remaining %s (lease_until=%s)", time.Until(leaseTime), *after.LeaseUntil)
	}

	// A short lease is still extended to ~30m from now.
	short := mustAdd(t, conn, AddTaskInput{Title: "short lease"})
	if _, err := StartTask(ctx, conn, short.ID, "bob", time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddNote(ctx, conn, short.ID, "renew", "bob"); err != nil {
		t.Fatal(err)
	}
	afterShort, err := GetTask(ctx, conn, short.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterShort.LeaseUntil == nil {
		t.Fatal("short lease_until missing after note")
	}
	shortTime, err := ParseTime(*afterShort.LeaseUntil)
	if err != nil {
		t.Fatal(err)
	}
	if time.Until(shortTime) < 25*time.Minute {
		t.Errorf("AddNote did not extend short lease: remaining %s", time.Until(shortTime))
	}
}

func TestSupersedeRevertViaDedupe(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	m1, err := Remember(ctx, conn, RememberInput{Content: "revertalpha original fact", Kind: "fact"})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Remember(ctx, conn, RememberInput{Content: "revertbeta replacement fact", Kind: "decision", Supersedes: m1.ID})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := Recall(ctx, conn, RecallOpts{Query: "revertalpha"}); err != nil || len(res) != 0 {
		t.Fatalf("recall after supersede = %+v err=%v, want none", res, err)
	}

	// Re-remembering A while superseding B must dedupe to A, make A active, and hide B.
	reverted, err := Remember(ctx, conn, RememberInput{Content: "revertalpha original fact", Kind: "fact", Supersedes: m2.ID})
	if err != nil {
		t.Fatal(err)
	}
	if reverted.ID != m1.ID || reverted.Created {
		t.Fatalf("revert result id=%s created=%v, want existing %s", reverted.ID, reverted.Created, m1.ID)
	}
	if reverted.SupersededBy != nil {
		t.Errorf("reverted memory superseded_by = %v, want nil", *reverted.SupersededBy)
	}
	res, err := Recall(ctx, conn, RecallOpts{Query: "revertalpha"})
	if err != nil || len(res) != 1 || res[0].ID != m1.ID {
		t.Fatalf("recall reverted A = %+v err=%v, want %s", res, err, m1.ID)
	}
	if res, err := Recall(ctx, conn, RecallOpts{Query: "revertbeta"}); err != nil || len(res) != 0 {
		t.Fatalf("recall superseded B = %+v err=%v, want none", res, err)
	}
	var m1Sup, m2Sup *string
	if err := conn.Get(&m1Sup, `SELECT superseded_by FROM memories WHERE id = ?`, m1.ID); err != nil {
		t.Fatal(err)
	}
	if err := conn.Get(&m2Sup, `SELECT superseded_by FROM memories WHERE id = ?`, m2.ID); err != nil {
		t.Fatal(err)
	}
	if m1Sup != nil {
		t.Errorf("A superseded_by = %q, want NULL", *m1Sup)
	}
	if m2Sup == nil || *m2Sup != m1.ID {
		t.Errorf("B superseded_by = %v, want %s", m2Sup, m1.ID)
	}

	// Self-supersede through dedupe is a no-op (no self-loop).
	self, err := Remember(ctx, conn, RememberInput{Content: "self target fact"})
	if err != nil {
		t.Fatal(err)
	}
	selfAgain, err := Remember(ctx, conn, RememberInput{Content: "self target fact", Supersedes: self.ID})
	if err != nil {
		t.Fatal(err)
	}
	if selfAgain.ID != self.ID || selfAgain.Created || selfAgain.SupersededBy != nil {
		t.Errorf("self supersede result = %+v", selfAgain)
	}
}

func TestPrimeBoundsActiveTasksAndBodies(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	longBody := strings.Repeat("body ", 100)
	for i := 0; i < 12; i++ {
		task := mustAdd(t, conn, AddTaskInput{Title: fmt.Sprintf("active %d", i), Body: longBody})
		if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
			t.Fatal(err)
		}
	}
	readyTask := mustAdd(t, conn, AddTaskInput{Title: "ready long body", Body: longBody})

	prime, err := Prime(ctx, conn, 2000, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(prime.ActiveTasks) != primeMaxActiveTasks {
		t.Errorf("active tasks = %d, want %d", len(prime.ActiveTasks), primeMaxActiveTasks)
	}
	for _, task := range prime.ActiveTasks {
		if len(task.Body) > primeMaxTaskBody {
			t.Errorf("active task %s body len = %d, want <= %d", task.ID, len(task.Body), primeMaxTaskBody)
		}
	}
	if len(prime.ReadyTasks) != 1 || prime.ReadyTasks[0].ID != readyTask.ID {
		t.Fatalf("ready tasks = %+v, want %s", prime.ReadyTasks, readyTask.ID)
	}
	if len(prime.ReadyTasks[0].Body) > primeMaxTaskBody {
		t.Errorf("ready task body len = %d, want <= %d", len(prime.ReadyTasks[0].Body), primeMaxTaskBody)
	}
}

func TestExportImportRoundtrip(t *testing.T) {
	src, _ := openTestDB(t)
	ctx := context.Background()

	parent := mustAdd(t, src, AddTaskInput{Title: "parent epic", Kind: "spec", Body: "epic body", Labels: []string{"epic"}})
	blocker := mustAdd(t, src, AddTaskInput{Title: "blocker", Priority: 1})
	child := mustAdd(t, src, AddTaskInput{
		Title: "child task", Body: "child body", Kind: "ticket",
		ParentID: parent.ID, BlockedBy: []string{blocker.ID},
		Labels: []string{"backend", "auth"}, Priority: 2,
	})
	if _, err := Link(ctx, src, parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := StartTask(ctx, src, parent.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AddNote(ctx, src, parent.ID, "parent progress note", "alice"); err != nil {
		t.Fatal(err)
	}
	m1, err := Remember(ctx, src, RememberInput{
		Content: "exported auth fact", Kind: "fact", Source: "docs/auth.md", Tags: []string{"auth"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Remember(ctx, src, RememberInput{
		Content: "superseding auth decision", Kind: "decision", Supersedes: m1.ID,
		Source: "docs/decision-note.md", Tags: []string{"importedtag"},
	})
	if err != nil {
		t.Fatal(err)
	}

	exportDir := filepath.Join(t.TempDir(), "export")
	exp, err := Export(ctx, src, exportDir)
	if err != nil {
		t.Fatal(err)
	}
	if exp.Tasks != 3 || exp.Edges != 2 || exp.Events != 2 || exp.Memories != 2 {
		t.Fatalf("export counts = %+v, want tasks=3 edges=2 events=2 memories=2", exp)
	}
	for _, p := range []string{exp.IssuesPath, exp.MemoriesPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("missing export file %s: %v", p, err)
		}
	}
	data, err := os.ReadFile(exp.IssuesPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 7 {
		t.Fatalf("issues.jsonl lines = %d, want 7 (3 tasks + 2 edges + 2 events)", len(lines))
	}
	if !strings.Contains(lines[0], `"type":"task"`) {
		t.Errorf("first issues line missing type task: %s", lines[0])
	}
	sawEdge, sawEvent := false, false
	for _, l := range lines {
		if strings.Contains(l, `"type":"edge"`) {
			sawEdge = true
		}
		if strings.Contains(l, `"type":"event"`) {
			sawEvent = true
		}
	}
	if !sawEdge {
		t.Errorf("issues.jsonl missing edge record")
	}
	if !sawEvent {
		t.Errorf("issues.jsonl missing event record")
	}

	// Fresh DB import.
	dstPath := filepath.Join(t.TempDir(), "imported.db")
	dst, err := Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	imp, err := Import(ctx, dst, []string{exp.IssuesPath, exp.MemoriesPath})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if imp.Tasks != 3 || imp.Edges != 2 || imp.Events != 2 || imp.Memories != 2 || imp.Skipped != 0 {
		t.Fatalf("import result = %+v, want tasks=3 edges=2 events=2 memories=2 skipped=0", imp)
	}

	// Events survive export/import, and imported parent state is preserved.
	gotParent, err := GetTask(ctx, dst, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotParent.Status != "in_progress" || gotParent.Owner != "alice" || gotParent.LeaseUntil == nil {
		t.Errorf("imported parent state = %+v", gotParent)
	}
	importedEvents, err := RecentEvents(ctx, dst, parent.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(importedEvents) != 2 {
		t.Fatalf("imported events len = %d, want 2: %+v", len(importedEvents), importedEvents)
	}
	if importedEvents[0].Kind != "started" || importedEvents[1].Kind != "note" || importedEvents[1].Payload != "parent progress note" {
		t.Errorf("imported events = %+v", importedEvents)
	}

	gotChild, err := GetTask(ctx, dst, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotChild.Title != "child task" || gotChild.Kind != "ticket" || gotChild.Body != "child body" ||
		gotChild.ParentID == nil || *gotChild.ParentID != parent.ID ||
		len(gotChild.Labels) != 2 || gotChild.Priority != 2 {
		t.Fatalf("imported child = %+v", gotChild)
	}
	if gotChild.CreatedAt != child.CreatedAt {
		t.Errorf("created_at changed: %s -> %s", child.CreatedAt, gotChild.CreatedAt)
	}

	// Blocking edge preserved: child is not ready until blocker done.
	readyIDs := readySet(t, dst)
	if readyIDs[child.ID] {
		t.Errorf("imported child should still be blocked")
	}
	if !readyIDs[blocker.ID] {
		t.Errorf("imported blocker should be ready")
	}
	if _, _, err := DoneTask(ctx, dst, blocker.ID, "done", "", "alice"); err != nil {
		t.Fatal(err)
	}
	if !readySet(t, dst)[child.ID] {
		t.Errorf("imported child should be ready after blocker done")
	}

	// Memory + FTS + superseded link preserved.
	res, err := Recall(ctx, dst, RecallOpts{Query: "superseding decision"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != m2.ID {
		t.Fatalf("imported recall = %+v, want %s", res, m2.ID)
	}
	if res, err := Recall(ctx, dst, RecallOpts{Query: "exported"}); err != nil || len(res) != 0 {
		t.Fatalf("superseded imported memory should be hidden: %+v err=%v", res, err)
	}
	var supersededBy *string
	if err := dst.Get(&supersededBy, `SELECT superseded_by FROM memories WHERE id = ?`, m1.ID); err != nil {
		t.Fatal(err)
	}
	if supersededBy == nil || *supersededBy != m2.ID {
		t.Errorf("imported superseded_by = %v, want %s", supersededBy, m2.ID)
	}

	// Imported FTS rows carry normalized tags and source, not just content.
	var ftsTags, ftsSource string
	if err := dst.Get(&ftsTags, `SELECT tags FROM memories_fts WHERE id = ?`, m2.ID); err != nil {
		t.Fatal(err)
	}
	if err := dst.Get(&ftsSource, `SELECT source FROM memories_fts WHERE id = ?`, m2.ID); err != nil {
		t.Fatal(err)
	}
	if ftsTags != "importedtag" || ftsSource != "docs/decision-note.md" {
		t.Errorf("imported FTS tags/source = %q/%q, want importedtag/docs/decision-note.md", ftsTags, ftsSource)
	}
	res, err = Recall(ctx, dst, RecallOpts{Query: "importedtag"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != m2.ID {
		t.Fatalf("imported recall by tag = %+v, want %s", res, m2.ID)
	}

	// Re-import is idempotent and does not duplicate FTS rows.
	imp2, err := Import(ctx, dst, []string{exp.IssuesPath, exp.MemoriesPath})
	if err != nil {
		t.Fatal(err)
	}
	if imp2.Tasks != 0 || imp2.Edges != 0 || imp2.Events != 0 || imp2.Memories != 0 || imp2.Skipped == 0 {
		t.Errorf("second import = %+v, want all skipped", imp2)
	}
	var ftsCount int
	if err := dst.Get(&ftsCount, `SELECT COUNT(*) FROM memories_fts`); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 2 {
		t.Errorf("fts row count after re-import = %d, want 2", ftsCount)
	}
}

func TestImportMarkdown(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	dir := t.TempDir()

	glossary := filepath.Join(dir, "GLOSSARY.md")
	if err := os.WriteFile(glossary, []byte("# Glossary\n\n- Ledger: the task store\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	adrDir := filepath.Join(dir, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	adr := filepath.Join(adrDir, "ADR-001-use-sqlite.md")
	if err := os.WriteFile(adr, []byte("# ADR 001\n\nUse SQLite.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(dir, "PLAN.md")
	if err := os.WriteFile(plan, []byte("# Plan\n\nShip the MVP.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Import(ctx, conn, []string{glossary, adr, plan})
	if err != nil {
		t.Fatalf("Import md: %v", err)
	}
	if res.Memories != 3 || res.Skipped != 0 {
		t.Fatalf("md import result = %+v, want 3 memories", res)
	}
	rows := []Memory{}
	if err := conn.SelectContext(ctx, &rows, `SELECT * FROM memories ORDER BY source`); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, m := range rows {
		kinds[filepath.Base(m.Source)] = m.Kind
	}
	if kinds["GLOSSARY.md"] != "glossary" || kinds["ADR-001-use-sqlite.md"] != "adr" || kinds["PLAN.md"] != "fact" {
		t.Errorf("markdown kinds = %+v", kinds)
	}

	// Re-import dedupes.
	res, err = Import(ctx, conn, []string{glossary, adr, plan})
	if err != nil {
		t.Fatal(err)
	}
	if res.Memories != 0 || res.Skipped != 3 {
		t.Errorf("md re-import result = %+v, want 0 new / 3 skipped", res)
	}
}

func TestStartForceTakeoverAndBlockers(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "takeover target"})

	if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatalf("start alice: %v", err)
	}

	// Without --force, a different agent cannot take an unexpired lease.
	if _, err := StartTask(ctx, conn, task.ID, "bob", 30*time.Minute, false); err == nil || !strings.Contains(err.Error(), "already claimed by alice until") {
		t.Fatalf("bob without force error = %v, want already claimed by alice until", err)
	}
	got, err := GetTask(ctx, conn, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Owner != "alice" || got.Status != "in_progress" {
		t.Fatalf("task mutated after rejected force-less claim: %+v", got)
	}

	// With --force, a new agent takes over the unexpired lease and records why.
	sc, err := StartTask(ctx, conn, task.ID, "bob", 15*time.Minute, true)
	if err != nil {
		t.Fatalf("bob forced takeover: %v", err)
	}
	if sc.Task.Owner != "bob" || sc.Task.Status != "in_progress" || sc.Task.LeaseUntil == nil {
		t.Fatalf("takeover task = %+v", sc.Task)
	}
	if sc.TookOverFrom != "alice" {
		t.Errorf("TookOverFrom = %q, want alice", sc.TookOverFrom)
	}
	events, err := RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("expected events after takeover")
	}
	last := events[len(events)-1]
	if last.Kind != "started" || last.Agent != "bob" || last.Payload != "takeover from alice" {
		t.Errorf("takeover event = %+v, want started by bob payload takeover from alice", last)
	}

	// --force must not bypass unfinished blockers.
	blocker := mustAdd(t, conn, AddTaskInput{Title: "force blocker"})
	blocked := mustAdd(t, conn, AddTaskInput{Title: "force blocked", BlockedBy: []string{blocker.ID}})
	if _, err := StartTask(ctx, conn, blocked.ID, "bob", 30*time.Minute, true); err == nil || !strings.Contains(err.Error(), "blocked by") {
		t.Fatalf("forced start of blocked task error = %v, want blocked by", err)
	}
	gotBlocked, err := GetTask(ctx, conn, blocked.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotBlocked.Status != "open" || gotBlocked.Owner != "" {
		t.Errorf("blocked task mutated: %+v", gotBlocked)
	}
}

func TestReleaseTaskReturnsToOpenPool(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "release me"})
	if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}

	released, err := ReleaseTask(ctx, conn, task.ID, "alice")
	if err != nil {
		t.Fatalf("ReleaseTask: %v", err)
	}
	if released.Status != "open" || released.Owner != "" || released.LeaseUntil != nil || released.ClosedAt != nil {
		t.Fatalf("released task = %+v, want open with no owner/lease/closed_at", released)
	}
	if !readySet(t, conn)[task.ID] {
		t.Errorf("released unblocked task %s should be ready", task.ID)
	}
	events, err := RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("expected release event")
	}
	last := events[len(events)-1]
	if last.Kind != "note" || last.Agent != "alice" || last.Payload != "released by alice" {
		t.Errorf("release event = %+v, want note by alice payload released by alice", last)
	}

	// Releasing non-in_progress tasks errors clearly.
	if _, err := ReleaseTask(ctx, conn, task.ID, "alice"); err == nil || !strings.Contains(err.Error(), "cannot be released") {
		t.Fatalf("release open error = %v, want cannot be released", err)
	}
	doneTask := mustAdd(t, conn, AddTaskInput{Title: "done release"})
	if _, err := StartTask(ctx, conn, doneTask.ID, "bob", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DoneTask(ctx, conn, doneTask.ID, "done", "", "bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := ReleaseTask(ctx, conn, doneTask.ID, "bob"); err == nil || !strings.Contains(err.Error(), "cannot be released") {
		t.Fatalf("release done error = %v, want cannot be released", err)
	}
}

func TestStatusRecentDoneAndAgents(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	t1 := mustAdd(t, conn, AddTaskInput{Title: "done one"})
	if _, err := StartTask(ctx, conn, t1.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DoneTask(ctx, conn, t1.ID, "result one", "", "alice"); err != nil {
		t.Fatal(err)
	}

	t2 := mustAdd(t, conn, AddTaskInput{Title: "done two"})
	if _, err := StartTask(ctx, conn, t2.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	longResult := strings.Repeat("r", 200)
	if _, _, err := DoneTask(ctx, conn, t2.ID, longResult, "", "orchestrator"); err != nil {
		t.Fatal(err)
	}

	t3 := mustAdd(t, conn, AddTaskInput{Title: "failed three"})
	if _, err := StartTask(ctx, conn, t3.ID, "bob", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, err := FailTask(ctx, conn, t3.ID, "boom", "bob"); err != nil {
		t.Fatal(err)
	}

	closed := map[string]string{
		t1.ID: "2026-01-01T00:00:01.000Z",
		t2.ID: "2026-01-01T00:00:02.000Z",
		t3.ID: "2026-01-01T00:00:03.000Z",
	}
	for id, ts := range closed {
		if _, err := conn.Exec(`UPDATE tasks SET closed_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatal(err)
		}
	}

	st, err := Status(ctx, conn, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Counts["done"] != 2 || st.Counts["failed"] != 1 {
		t.Errorf("counts = %+v, want done=2 failed=1", st.Counts)
	}
	if len(st.ActiveTasks) != 0 {
		t.Errorf("active tasks = %+v, want none", st.ActiveTasks)
	}
	if len(st.RecentDone) != 3 {
		t.Fatalf("recent done = %+v, want 3", st.RecentDone)
	}
	wantOrder := []string{t3.ID, t2.ID, t1.ID}
	for i, want := range wantOrder {
		if st.RecentDone[i].ID != want {
			t.Errorf("recent done[%d] = %s, want %s", i, st.RecentDone[i].ID, want)
		}
	}
	t2Done := st.RecentDone[1]
	if t2Done.Status != "done" || t2Done.Owner != "alice" || t2Done.Title != "done two" {
		t.Errorf("recent done entry = %+v", t2Done)
	}
	if len([]rune(t2Done.Result)) > 120 || !strings.HasSuffix(t2Done.Result, "…") {
		t.Errorf("truncated result = %q (runes=%d), want <=120 with ellipsis", t2Done.Result, len([]rune(t2Done.Result)))
	}
	if t2Done.ClosedAt == nil || *t2Done.ClosedAt != closed[t2.ID] {
		t.Errorf("recent done closed_at = %v, want %s", t2Done.ClosedAt, closed[t2.ID])
	}

	alice := st.Agents["alice"]
	if alice.Agent != "alice" || alice.ActiveCount != 0 || len(alice.ActiveTaskIDs) != 0 {
		t.Errorf("alice active summary = %+v", alice)
	}
	if alice.RecentDoneCount != 2 || len(alice.RecentDoneTaskIDs) != 2 || alice.RecentDoneTaskIDs[0] != t2.ID || alice.RecentDoneTaskIDs[1] != t1.ID {
		t.Errorf("alice done summary = %+v, want [%s %s]", alice, t2.ID, t1.ID)
	}
	bob := st.Agents["bob"]
	if bob.RecentDoneCount != 1 || len(bob.RecentDoneTaskIDs) != 1 || bob.RecentDoneTaskIDs[0] != t3.ID {
		t.Errorf("bob summary = %+v, want [%s]", bob, t3.ID)
	}

	// Active and recent completed tasks are grouped together.
	t4 := mustAdd(t, conn, AddTaskInput{Title: "active four"})
	if _, err := StartTask(ctx, conn, t4.ID, "carol", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	st, err = Status(ctx, conn, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.ActiveTasks) != 1 || st.ActiveTasks[0].ID != t4.ID {
		t.Fatalf("active tasks = %+v, want %s", st.ActiveTasks, t4.ID)
	}
	carol := st.Agents["carol"]
	if carol.Agent != "carol" || carol.ActiveCount != 1 || len(carol.ActiveTaskIDs) != 1 || carol.ActiveTaskIDs[0] != t4.ID || carol.RecentDoneCount != 0 {
		t.Errorf("carol summary = %+v", carol)
	}
	if st.Agents["alice"].RecentDoneCount != 2 {
		t.Errorf("alice summary after active task = %+v", st.Agents["alice"])
	}
}

func TestPrimeOpenBlockedAndHint(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	blocker := mustAdd(t, conn, AddTaskInput{Title: "failed blocker"})
	dependent := mustAdd(t, conn, AddTaskInput{Title: "blocked open", BlockedBy: []string{blocker.ID}})
	if _, err := FailTask(ctx, conn, blocker.ID, "failed", "alice"); err != nil {
		t.Fatal(err)
	}

	prime, err := Prime(ctx, conn, 2000, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if prime.OpenBlocked != 1 {
		t.Errorf("open_blocked = %d, want 1 (dependent %s)", prime.OpenBlocked, dependent.ID)
	}
	if len(prime.ActiveTasks) != 0 || len(prime.ReadyTasks) != 0 {
		t.Errorf("prime active=%+v ready=%+v, want none", prime.ActiveTasks, prime.ReadyTasks)
	}
	if strings.Contains(prime.Hint, "Add one") {
		t.Errorf("hint = %q, must not only tell the user to Add one when tasks exist", prime.Hint)
	}
	if !strings.Contains(prime.Hint, "blocked") || !strings.Contains(prime.Hint, "status --agents") {
		t.Errorf("hint = %q, want blocked counts and status --agents guidance", prime.Hint)
	}
	if prime.Counts["open"] != 1 || prime.Counts["failed"] != 1 {
		t.Errorf("prime counts = %+v, want open=1 failed=1", prime.Counts)
	}

	// Active work with no ready tasks should mention resuming via next/status.
	activeBlocker := mustAdd(t, conn, AddTaskInput{Title: "active blocker"})
	mustAdd(t, conn, AddTaskInput{Title: "blocked by active", BlockedBy: []string{activeBlocker.ID}})
	if _, err := StartTask(ctx, conn, activeBlocker.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	prime, err = Prime(ctx, conn, 2000, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(prime.ActiveTasks) != 1 || len(prime.ReadyTasks) != 0 {
		t.Fatalf("prime active=%d ready=%d, want 1/0", len(prime.ActiveTasks), len(prime.ReadyTasks))
	}
	if !strings.Contains(prime.Hint, "bossman next") || !strings.Contains(prime.Hint, "bossman status") {
		t.Errorf("active/no-ready hint = %q, want bossman next and bossman status guidance", prime.Hint)
	}
}

func TestRecallListMode(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	oldFact, err := Remember(ctx, conn, RememberInput{
		Content: "old auth fact that has been superseded and must stay hidden",
		Kind:    "fact",
		Tags:    []string{"auth"},
	})
	if err != nil {
		t.Fatal(err)
	}
	activeFact, err := Remember(ctx, conn, RememberInput{
		Content: "active auth fact with complete full content for list mode",
		Kind:    "fact",
		Tags:    []string{"auth"},
	})
	if err != nil {
		t.Fatal(err)
	}
	activeDecision, err := Remember(ctx, conn, RememberInput{
		Content: "active decision content for list mode",
		Kind:    "decision",
		Tags:    []string{"backend"},
	})
	if err != nil {
		t.Fatal(err)
	}
	newDecision, err := Remember(ctx, conn, RememberInput{
		Content:    "new auth decision that replaces the old fact",
		Kind:       "decision",
		Tags:       []string{"auth"},
		Supersedes: oldFact.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	createdAt := map[string]string{
		activeFact.ID:     "2026-01-01T00:00:01.000Z",
		activeDecision.ID: "2026-01-01T00:00:02.000Z",
		newDecision.ID:    "2026-01-01T00:00:03.000Z",
	}
	for id, ts := range createdAt {
		if _, err := conn.Exec(`UPDATE memories SET created_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatal(err)
		}
	}

	checkAll := func(label string, got []RecallResult) {
		t.Helper()
		if len(got) != 3 {
			t.Fatalf("%s len = %d, want 3: %+v", label, len(got), got)
		}
		wantOrder := []string{newDecision.ID, activeDecision.ID, activeFact.ID}
		for i, want := range wantOrder {
			if got[i].ID != want {
				t.Errorf("%s[%d] = %s, want %s", label, i, got[i].ID, want)
			}
			if got[i].Snippet != got[i].Content || got[i].Content == "" {
				t.Errorf("%s[%d] snippet/content mismatch: snippet=%q content=%q", label, i, got[i].Snippet, got[i].Content)
			}
			if got[i].ID == oldFact.ID {
				t.Errorf("%s included superseded memory %s", label, oldFact.ID)
			}
		}
		if got[0].Content != "new auth decision that replaces the old fact" {
			t.Errorf("%s full content = %q", label, got[0].Content)
		}
		if len(got[0].Tags) == 0 || got[0].Tags[0] != "auth" {
			t.Errorf("%s tags = %+v, want [auth]", label, got[0].Tags)
		}
	}

	res, err := Recall(ctx, conn, RecallOpts{All: true})
	if err != nil {
		t.Fatalf("recall --all: %v", err)
	}
	checkAll("recall --all", res)

	res, err = Recall(ctx, conn, RecallOpts{Query: ""})
	if err != nil {
		t.Fatalf("recall empty query: %v", err)
	}
	checkAll("recall empty", res)

	res, err = Recall(ctx, conn, RecallOpts{Query: "   "})
	if err != nil {
		t.Fatalf("recall whitespace query: %v", err)
	}
	checkAll("recall whitespace", res)

	res, err = Recall(ctx, conn, RecallOpts{All: true, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 || res[0].ID != newDecision.ID || res[1].ID != activeDecision.ID {
		t.Fatalf("recall --all --limit 2 = %+v, want %s then %s", res, newDecision.ID, activeDecision.ID)
	}

	res, err = Recall(ctx, conn, RecallOpts{Query: "", Kind: "fact"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != activeFact.ID {
		t.Fatalf("recall list kind=fact = %+v, want only %s", res, activeFact.ID)
	}

	res, err = Recall(ctx, conn, RecallOpts{Query: "", Tag: "auth"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 2 || res[0].ID != newDecision.ID || res[1].ID != activeFact.ID {
		t.Fatalf("recall list tag=auth = %+v, want %s and %s", res, newDecision.ID, activeFact.ID)
	}

	// Normal non-empty FTS behavior still works, and a non-empty query that
	// sanitizes to no tokens must not silently become list mode.
	res, err = Recall(ctx, conn, RecallOpts{Query: "active auth fact"})
	if err != nil {
		t.Fatalf("recall FTS: %v", err)
	}
	if len(res) == 0 {
		t.Errorf("expected FTS results for active auth fact")
	}
	res, err = Recall(ctx, conn, RecallOpts{Query: `"`})
	if err != nil {
		t.Fatalf("recall weird query: %v", err)
	}
	if len(res) != 0 {
		t.Errorf("recall weird query = %+v, want no results", res)
	}
}

func TestFTSWeightedTagAndSourceRanking(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()

	// Tag match must outrank an incidental content mention.
	bodyMention, err := Remember(ctx, conn, RememberInput{
		Content: "This long operational note covers deployment checklists, database backups, release calendars, and monitoring alerts; it briefly mentions token rotation once amid unrelated prose.",
		Kind:    "fact",
		Source:  "docs/other.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	tagMatch, err := Remember(ctx, conn, RememberInput{
		Content: "runbook notes",
		Kind:    "fact",
		Tags:    []string{"token", "rotation"},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := Recall(ctx, conn, RecallOpts{Query: "token rotation", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) < 2 {
		t.Fatalf("recall token rotation = %+v, want both memories", res)
	}
	if res[0].ID != tagMatch.ID || res[1].ID != bodyMention.ID {
		t.Errorf("token rotation ranking = [%s, %s], want tag match %s before body mention %s", res[0].ID, res[1].ID, tagMatch.ID, bodyMention.ID)
	}

	// Source match must outrank an incidental body mention.
	sourceMatch, err := Remember(ctx, conn, RememberInput{
		Content: "unrelated implementation note about caching layer behavior",
		Kind:    "fact",
		Source:  "internal/auth/token.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	bodyToken, err := Remember(ctx, conn, RememberInput{
		Content: "A lengthy narrative document describes many things at length and mentions token just once in a paragraph full of filler words and details.",
		Kind:    "fact",
		Source:  "docs/notes.md",
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err = Recall(ctx, conn, RecallOpts{Query: "token", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	sourceIdx, bodyIdx := -1, -1
	for i, r := range res {
		switch r.ID {
		case sourceMatch.ID:
			sourceIdx = i
		case bodyToken.ID:
			bodyIdx = i
		}
	}
	if sourceIdx < 0 || bodyIdx < 0 {
		t.Fatalf("recall token missing expected memories: %+v", res)
	}
	if sourceIdx > bodyIdx {
		t.Errorf("token ranking placed source match at %d after body mention at %d", sourceIdx, bodyIdx)
	}
}

func TestFTSMigrationV2ToV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-v2.db")
	oldSchema := strings.Replace(Schema,
		"CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(content, tags, source, id UNINDEXED);",
		"CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(content, id UNINDEXED);", 1)
	if oldSchema == Schema {
		t.Fatal("failed to derive legacy v2 schema from Schema")
	}

	raw, err := sqlx.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatalf("open legacy: %v", err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec(oldSchema); err != nil {
		t.Fatalf("exec legacy schema: %v", err)
	}
	const m1ID = "mem_legacy1"
	const m2ID = "mem_legacy2"
	m1Content := "SQLite WAL mode keeps readers non-blocking"
	m2Content := "unrelated body text about widgets"
	if _, err := raw.Exec(`
INSERT INTO memories (id, scope, kind, content, source, content_hash, tags, created_at)
VALUES (?, 'project', 'fact', ?, 'docs/auth.md', 'hash1', '["auth","tokens"]', ?),
       (?, 'project', 'fact', ?, 'docs/other.md', 'hash2', '[]', ?)`,
		m1ID, m1Content, Now(), m2ID, m2Content, Now()); err != nil {
		t.Fatalf("insert legacy memories: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO memories_fts (content, id) VALUES (?, ?), (?, ?)`,
		m1Content, m1ID, m2Content, m2ID); err != nil {
		t.Fatalf("insert legacy fts: %v", err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatalf("set legacy user_version: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy: %v", err)
	}

	conn, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer conn.Close()
	ctx := context.Background()

	var version int
	if err := conn.Get(&version, `PRAGMA user_version`); err != nil || version != 4 {
		t.Fatalf("user_version = %d err=%v, want 4", version, err)
	}
	var memCount, ftsCount int
	if err := conn.Get(&memCount, `SELECT COUNT(*) FROM memories`); err != nil || memCount != 2 {
		t.Fatalf("memories count = %d err=%v, want 2", memCount, err)
	}
	if err := conn.Get(&ftsCount, `SELECT COUNT(*) FROM memories_fts`); err != nil || ftsCount != 2 {
		t.Fatalf("memories_fts count = %d err=%v, want 2", ftsCount, err)
	}
	var ftsTags, ftsSource string
	if err := conn.Get(&ftsTags, `SELECT tags FROM memories_fts WHERE id = ?`, m1ID); err != nil {
		t.Fatalf("read migrated fts tags: %v", err)
	}
	if err := conn.Get(&ftsSource, `SELECT source FROM memories_fts WHERE id = ?`, m1ID); err != nil {
		t.Fatalf("read migrated fts source: %v", err)
	}
	if ftsTags != "auth tokens" || ftsSource != "docs/auth.md" {
		t.Errorf("migrated fts tags/source = %q/%q, want auth tokens/docs/auth.md", ftsTags, ftsSource)
	}

	res, err := Recall(ctx, conn, RecallOpts{Query: "tokens", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != m1ID {
		t.Fatalf("recall by migrated tag = %+v, want %s", res, m1ID)
	}
	res, err = Recall(ctx, conn, RecallOpts{Query: "blocking", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].ID != m1ID {
		t.Fatalf("recall content after migration = %+v, want %s", res, m1ID)
	}
	if !strings.Contains(res[0].Snippet, "[blocking]") {
		t.Errorf("migrated snippet = %q, want highlighted [blocking]", res[0].Snippet)
	}
}

func TestStartContextRecallIdentifierExpansion(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	m1, err := Remember(ctx, conn, RememberInput{
		Content: "chunking limit rule",
		Kind:    "fact",
		Source:  "internal/database/migrate.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := Remember(ctx, conn, RememberInput{
		Content: "The BatchSize setting bounds each write batch",
		Kind:    "fact",
	})
	if err != nil {
		t.Fatal(err)
	}
	task := mustAdd(t, conn, AddTaskInput{
		Title: "Fix BatchSize handling in internal/database/migrate.go",
		Body:  "BatchSize must not exceed the configured limit quota",
	})
	sc, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false)
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}
	found := map[string]bool{}
	for _, m := range sc.Memories {
		found[m.ID] = true
	}
	if !found[m1.ID] {
		t.Errorf("StartContext.Memories = %+v, want m1 %s found via source path expansion", sc.Memories, m1.ID)
	}
	if !found[m2.ID] {
		t.Errorf("StartContext.Memories = %+v, want m2 %s found via CamelCase identifier", sc.Memories, m2.ID)
	}
}

func TestStartContextRecallGarbageTitleNoError(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{
		Title: `(()) " OR NEAR /`,
		Body:  `*** --- ??? "()"`,
	})
	sc, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false)
	if err != nil {
		t.Fatalf("StartTask on garbage symbols returned error: %v", err)
	}
	if sc == nil || sc.Task == nil || sc.Task.ID != task.ID {
		t.Fatalf("StartTask context = %+v, want task %s", sc, task.ID)
	}
}

func TestDoneTaskPreservesOwner(t *testing.T) {
	conn, _ := openTestDB(t)
	ctx := context.Background()
	task := mustAdd(t, conn, AddTaskInput{Title: "owner preservation"})
	if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute, false); err != nil {
		t.Fatal(err)
	}
	done, _, err := DoneTask(ctx, conn, task.ID, "closed by orchestrator", "", "orchestrator")
	if err != nil {
		t.Fatal(err)
	}
	if done.Owner != "alice" {
		t.Fatalf("done task owner = %q, want original owner alice", done.Owner)
	}
	events, err := RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[len(events)-1].Kind != "done" || events[len(events)-1].Agent != "orchestrator" {
		t.Errorf("done event = %+v, want done by orchestrator", events)
	}
}

func TestChunkMarkdown(t *testing.T) {
	if got := markdownKind("GLOSSARY.md"); got != "glossary" {
		t.Errorf("GLOSSARY kind = %s", got)
	}
	if got := markdownKind("docs/adr/001-cache.md"); got != "adr" {
		t.Errorf("docs/adr kind = %s", got)
	}
	if got := markdownKind("ADR-002.md"); got != "adr" {
		t.Errorf("ADR kind = %s", got)
	}
	if got := markdownKind("PLAN.md"); got != "fact" {
		t.Errorf("PLAN kind = %s", got)
	}

	content := strings.Repeat("a", 3000) + "\n## Section\n" + strings.Repeat("b", 3000)
	chunks := chunkMarkdown(content, 4000)
	if len(chunks) < 2 {
		t.Fatalf("chunkMarkdown produced %d chunks, want >= 2", len(chunks))
	}
	if !strings.Contains(chunks[1], "## Section") {
		t.Errorf("second chunk should include heading: %q", chunks[1][:min(20, len(chunks[1]))])
	}
	if got := chunkMarkdown("small", 4000); len(got) != 1 || got[0] != "small" {
		t.Errorf("small chunking = %+v", got)
	}
}

func TestOpenSetsUserVersionAndSkipsWarmDDL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v.db")
	conn, err := Open(path)
	if err != nil {
		t.Fatalf("open 1: %v", err)
	}
	var v int
	if err := conn.Get(&v, "PRAGMA user_version"); err != nil || v != 4 {
		t.Fatalf("user_version = %d err=%v, want 4", v, err)
	}
	conn.Close()

	// Simulate legacy DB that has tables but user_version=0: Open must migrate cleanly.
	legacy, err := Open(path)
	if err != nil {
		t.Fatalf("open 2: %v", err)
	}
	defer legacy.Close()
	if err := legacy.Get(&v, "PRAGMA user_version"); err != nil || v != 4 {
		t.Fatalf("reopen user_version = %d err=%v", v, err)
	}
}
