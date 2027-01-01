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
	for _, table := range []string{"tasks", "edges", "memories", "events", "memories_fts"} {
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
	if _, err := StartTask(ctx, conn, blocked.ID, "alice", 30*time.Minute); err == nil || !strings.Contains(err.Error(), "blocked by") {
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

	sc, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute)
	if err != nil {
		t.Fatalf("start alice: %v", err)
	}
	if sc.Task.Status != "in_progress" || sc.Task.Owner != "alice" || sc.Task.LeaseUntil == nil {
		t.Fatalf("started task = %+v", sc.Task)
	}

	// Different agent cannot claim unexpired lease.
	_, err = StartTask(ctx, conn, task.ID, "bob", 30*time.Minute)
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
	if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute); err != nil {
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
			_, err := StartTask(ctx, conn, raceTask.ID, agent, 30*time.Minute)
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
	if _, err := StartTask(ctx, conn, expTask.ID, "alice", 1*time.Millisecond); err != nil {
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
	sc, err = StartTask(ctx, conn, expTask.ID, "bob", 30*time.Minute)
	if err != nil {
		t.Fatalf("bob reclaim after expiry: %v", err)
	}
	if sc.Task.Owner != "bob" || sc.Task.Status != "in_progress" {
		t.Fatalf("reclaimed task = %+v", sc.Task)
	}
	// Alice is now the blocked-out agent.
	if _, err := StartTask(ctx, conn, expTask.ID, "alice", 30*time.Minute); err == nil || !strings.Contains(err.Error(), "already claimed by bob until") {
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
			_, err := StartTask(context.Background(), conns[i], tasks[i].ID, fmt.Sprintf("agent-%d", i), 30*time.Minute)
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

	sc, err := StartTask(ctx, conn, child.ID, "alice", 30*time.Minute)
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
	if _, err := StartTask(ctx, conn, active.ID, "alice", 30*time.Minute); err != nil {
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
	if _, err := StartTask(ctx, conn, t1.ID, "alice", time.Minute); err != nil {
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
	if len(st.Agents["alice"]) != 1 || st.Agents["alice"][0].ID != t1.ID {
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
	if _, err := StartTask(ctx, conn, long.ID, "alice", 2*time.Hour); err != nil {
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
	if _, err := StartTask(ctx, conn, short.ID, "bob", time.Minute); err != nil {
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
		if _, err := StartTask(ctx, conn, task.ID, "alice", 30*time.Minute); err != nil {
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
	if _, err := StartTask(ctx, src, parent.ID, "alice", 30*time.Minute); err != nil {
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
