package db

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// Abstract lease/claim model for two tasks T1 (index 0) and T2 (index 1)
// where T1 blocks T2. Each task tracks its status, owner, whether a lease is
// present, and whether that lease is expired. The model transitions mirror the
// real StartTask/ReleaseTask/DoneTask/FailTask/AddNote semantics; Expire is an
// abstract harness action that backdates real lease_until values in SQL.

const (
	mcOpen       = "open"
	mcInProgress = "in_progress"
	mcDone       = "done"
	mcFailed     = "failed"
)

type mcTask struct {
	Status  string
	Owner   string
	Leased  bool
	Expired bool
}

type mcState struct {
	Tasks [2]mcTask
}

type mcActionKind int

const (
	mcStart mcActionKind = iota
	mcRelease
	mcDoneAct
	mcFailAct
	mcNote
	mcExpire
)

type mcAction struct {
	Kind  mcActionKind
	Task  int
	Agent string
	Force bool
}

func (a mcAction) String() string {
	switch a.Kind {
	case mcStart:
		return fmt.Sprintf("start(T%d,%s,force=%v)", a.Task+1, a.Agent, a.Force)
	case mcRelease:
		return fmt.Sprintf("release(T%d,%s)", a.Task+1, a.Agent)
	case mcDoneAct:
		return fmt.Sprintf("done(T%d,%s)", a.Task+1, a.Agent)
	case mcFailAct:
		return fmt.Sprintf("fail(T%d,%s)", a.Task+1, a.Agent)
	case mcNote:
		return fmt.Sprintf("note(T%d,%s)", a.Task+1, a.Agent)
	case mcExpire:
		return "expire"
	default:
		return fmt.Sprintf("unknown(%d)", a.Kind)
	}
}

func mcInitialState() mcState {
	return mcState{Tasks: [2]mcTask{
		{Status: mcOpen},
		{Status: mcOpen},
	}}
}

func mcHasOpenBlocker(st mcState, task int) bool {
	if task == 0 {
		return false
	}
	// T1 blocks T2 until T1 is done or cancelled.
	blocker := st.Tasks[0].Status
	return blocker != mcDone && blocker != "cancelled"
}

// mcApply returns the next abstract state and whether the real DB call is
// expected to succeed. Rejected actions leave state untouched.
func mcApply(st mcState, act mcAction) (mcState, bool) {
	next := st
	if act.Kind == mcExpire {
		for i := range next.Tasks {
			if next.Tasks[i].Leased {
				next.Tasks[i].Expired = true
			}
		}
		return next, true
	}
	t := &next.Tasks[act.Task]
	switch act.Kind {
	case mcStart:
		if mcHasOpenBlocker(st, act.Task) {
			return st, false
		}
		switch t.Status {
		case mcOpen:
			// claimable
		case mcInProgress:
			if t.Owner != act.Agent && !t.Expired && !act.Force {
				return st, false
			}
		default:
			return st, false
		}
		t.Status = mcInProgress
		t.Owner = act.Agent
		t.Leased = true
		t.Expired = false
	case mcRelease:
		if t.Status != mcInProgress {
			return st, false
		}
		t.Status = mcOpen
		t.Owner = ""
		t.Leased = false
		t.Expired = false
	case mcDoneAct:
		t.Status = mcDone
		t.Leased = false
		t.Expired = false
	case mcFailAct:
		t.Status = mcFailed
		t.Leased = false
		t.Expired = false
	case mcNote:
		if t.Status == mcInProgress {
			// AddNote extends the lease to at least now+30m.
			t.Leased = true
			t.Expired = false
		}
	default:
		return st, false
	}
	return next, true
}

func mcReadySet(st mcState) map[int]bool {
	ready := map[int]bool{}
	for i := range st.Tasks {
		if st.Tasks[i].Status != mcOpen {
			continue
		}
		if !mcHasOpenBlocker(st, i) {
			ready[i] = true
		}
	}
	return ready
}

func mcActions() []mcAction {
	agents := []string{"a1", "a2"}
	actions := make([]mcAction, 0, 25)
	for task := 0; task < 2; task++ {
		for _, agent := range agents {
			for _, force := range []bool{false, true} {
				actions = append(actions, mcAction{Kind: mcStart, Task: task, Agent: agent, Force: force})
			}
			actions = append(actions, mcAction{Kind: mcRelease, Task: task, Agent: agent})
			actions = append(actions, mcAction{Kind: mcNote, Task: task, Agent: agent})
			actions = append(actions, mcAction{Kind: mcDoneAct, Task: task, Agent: agent})
			actions = append(actions, mcAction{Kind: mcFailAct, Task: task, Agent: agent})
		}
	}
	actions = append(actions, mcAction{Kind: mcExpire, Task: -1, Agent: "system"})
	return actions
}

type mcStateKey struct {
	State     mcState
	LastActor string
}

func mcCollectTraces(maxDepth, maxTraces int) [][]mcAction {
	init := mcInitialState()
	actions := mcActions()
	visited := map[mcStateKey]bool{{State: init}: true}
	traces := [][]mcAction{}

	type item struct {
		state mcState
		trace []mcAction
		depth int
	}
	queue := []item{{state: init, depth: 0}}
	for len(queue) > 0 && len(traces) < maxTraces {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxDepth {
			continue
		}
		for _, act := range actions {
			next, _ := mcApply(cur.state, act)
			key := mcStateKey{State: next, LastActor: act.Agent}
			if visited[key] {
				continue
			}
			visited[key] = true
			tr := make([]mcAction, len(cur.trace)+1)
			copy(tr, cur.trace)
			tr[len(cur.trace)] = act
			traces = append(traces, tr)
			if len(traces) >= maxTraces {
				break
			}
			if cur.depth+1 < maxDepth {
				queue = append(queue, item{state: next, trace: tr, depth: cur.depth + 1})
			}
		}
	}
	return traces
}

func mcExecReal(ctx context.Context, conn *sqlx.DB, ids [2]string, act mcAction) error {
	switch act.Kind {
	case mcStart:
		_, err := StartTask(ctx, conn, ids[act.Task], act.Agent, 30*time.Minute, act.Force)
		return err
	case mcRelease:
		_, err := ReleaseTask(ctx, conn, ids[act.Task], act.Agent)
		return err
	case mcDoneAct:
		_, _, err := DoneTask(ctx, conn, ids[act.Task], "model-check result", "", act.Agent)
		return err
	case mcFailAct:
		_, err := FailTask(ctx, conn, ids[act.Task], "model-check failure", act.Agent)
		return err
	case mcNote:
		_, _, err := AddNote(ctx, conn, ids[act.Task], "model-check note", act.Agent)
		return err
	case mcExpire:
		past := FormatTime(time.Now().UTC().Add(-time.Hour))
		_, err := conn.ExecContext(ctx,
			`UPDATE tasks SET lease_until = ? WHERE status = 'in_progress'`, past)
		return err
	default:
		return fmt.Errorf("unknown action kind %d", act.Kind)
	}
}

func mcAssertParityAndInvariants(t *testing.T, ctx context.Context, conn *sqlx.DB, ids [2]string, model mcState, label string) {
	t.Helper()
	now := time.Now().UTC()
	for i, id := range ids {
		var row struct {
			Status     string  `db:"status"`
			Owner      string  `db:"owner"`
			LeaseUntil *string `db:"lease_until"`
			ClosedAt   *string `db:"closed_at"`
		}
		if err := conn.GetContext(ctx, &row,
			`SELECT status, owner, lease_until, closed_at FROM tasks WHERE id = ?`, id); err != nil {
			t.Fatalf("%s: load T%d: %v", label, i+1, err)
		}
		mt := model.Tasks[i]
		if row.Status != mt.Status || row.Owner != mt.Owner {
			t.Fatalf("%s: T%d parity mismatch: model status=%s owner=%q, db status=%s owner=%q",
				label, i+1, mt.Status, mt.Owner, row.Status, row.Owner)
		}
		if mt.Leased {
			if row.LeaseUntil == nil {
				t.Fatalf("%s: T%d model leased but db lease_until is NULL", label, i+1)
			}
			if stale := IsLeaseStale(row.LeaseUntil, now); stale != mt.Expired {
				t.Fatalf("%s: T%d lease expired mismatch: model=%v db=%v (lease=%v)",
					label, i+1, mt.Expired, stale, *row.LeaseUntil)
			}
		} else if row.LeaseUntil != nil {
			t.Fatalf("%s: T%d model unleased but db lease_until=%v", label, i+1, *row.LeaseUntil)
		}
		if mt.Status == mcDone {
			if row.LeaseUntil != nil || row.ClosedAt == nil || *row.ClosedAt == "" {
				t.Fatalf("%s: T%d done task must have lease_until NULL and closed_at set (lease=%v closed=%v)",
					label, i+1, row.LeaseUntil, row.ClosedAt)
			}
		}
	}

	var n int
	checks := []struct {
		name  string
		query string
	}{
		{
			name:  "in_progress must have owner and lease",
			query: `SELECT COUNT(*) FROM tasks WHERE status = 'in_progress' AND (owner = '' OR lease_until IS NULL)`,
		},
		{
			name:  "open must not carry a lease",
			query: `SELECT COUNT(*) FROM tasks WHERE status = 'open' AND lease_until IS NOT NULL`,
		},
		{
			name:  "done must be closed without a lease",
			query: `SELECT COUNT(*) FROM tasks WHERE status = 'done' AND (lease_until IS NOT NULL OR closed_at IS NULL)`,
		},
	}
	for _, c := range checks {
		if err := conn.GetContext(ctx, &n, c.query); err != nil {
			t.Fatalf("%s: invariant query %q: %v", label, c.name, err)
		}
		if n != 0 {
			t.Fatalf("%s: invariant violated (%s): %d rows", label, c.name, n)
		}
	}

	ready, err := Ready(ctx, conn, 0)
	if err != nil {
		t.Fatalf("%s: Ready: %v", label, err)
	}
	wantReady := map[string]bool{}
	for idx := range mcReadySet(model) {
		wantReady[ids[idx]] = true
	}
	gotReady := map[string]bool{}
	for _, rt := range ready {
		gotReady[rt.ID] = true
	}
	if len(gotReady) != len(wantReady) {
		t.Fatalf("%s: Ready set mismatch: model=%v db=%v", label, wantReady, gotReady)
	}
	for id := range wantReady {
		if !gotReady[id] {
			t.Fatalf("%s: Ready missing model-ready task %s (db=%v)", label, id, gotReady)
		}
	}
	for id := range gotReady {
		if !wantReady[id] {
			t.Fatalf("%s: Ready returned task %s not ready in model (model=%v)", label, id, wantReady)
		}
	}
}

func mcReplayTrace(t *testing.T, ctx context.Context, conn *sqlx.DB, trace []mcAction) mcState {
	t.Helper()
	// Reuse one temp DB, clearing task rows (edges/events cascade) per trace.
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatalf("cleanup begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events`); err != nil {
		t.Fatalf("cleanup events: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM edges`); err != nil {
		t.Fatalf("cleanup edges: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tasks`); err != nil {
		t.Fatalf("cleanup tasks: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("cleanup commit: %v", err)
	}

	t1, err := AddTask(ctx, conn, AddTaskInput{Title: "T1", Priority: 1})
	if err != nil {
		t.Fatalf("AddTask T1: %v", err)
	}
	t2, err := AddTask(ctx, conn, AddTaskInput{Title: "T2", Priority: 2, BlockedBy: []string{t1.ID}})
	if err != nil {
		t.Fatalf("AddTask T2: %v", err)
	}
	ids := [2]string{t1.ID, t2.ID}

	model := mcInitialState()
	mcAssertParityAndInvariants(t, ctx, conn, ids, model, "initial")
	for step, act := range trace {
		next, predictedOK := mcApply(model, act)
		realErr := mcExecReal(ctx, conn, ids, act)
		realOK := realErr == nil
		label := fmt.Sprintf("trace %v step %d %s", trace, step, act)
		if realOK != predictedOK {
			t.Fatalf("%s: real ok=%v (err=%v), model predicted ok=%v", label, realOK, realErr, predictedOK)
		}
		model = next
		mcAssertParityAndInvariants(t, ctx, conn, ids, model, label)
	}
	return model
}

func TestLeaseClaimModelCheckDifferential(t *testing.T) {
	start := time.Now()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "modelcheck.db")
	conn, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open model-check db: %v", err)
	}
	defer conn.Close()

	actions := mcActions()
	maxTraceLen := 0
	// Exhaustive BFS over abstract states up to depth 6, pruned by state and
	// last actor, capped so the full differential suite stays fast.
	traces := mcCollectTraces(6, 200)
	for _, tr := range traces {
		if len(tr) > maxTraceLen {
			maxTraceLen = len(tr)
		}
		mcReplayTrace(t, ctx, conn, tr)
	}

	// All single-action permutations from the initial state as smoke cases.
	for _, act := range actions {
		tr := []mcAction{act}
		mcReplayTrace(t, ctx, conn, tr)
	}

	// Explicit expiry trace: claim by a1, backdate the lease, then a different
	// agent claims without --force once the lease is expired.
	explicit := []mcAction{
		{Kind: mcStart, Task: 0, Agent: "a1", Force: false},
		{Kind: mcExpire, Task: -1, Agent: "system"},
		{Kind: mcStart, Task: 0, Agent: "a2", Force: false},
	}
	final := mcReplayTrace(t, ctx, conn, explicit)
	if final.Tasks[0].Status != mcInProgress || final.Tasks[0].Owner != "a2" || !final.Tasks[0].Leased || final.Tasks[0].Expired {
		t.Fatalf("explicit expire trace final T1 state = %+v, want in_progress owned by a2 with active lease", final.Tasks[0])
	}

	elapsed := time.Since(start)
	t.Logf("model check replayed %d BFS traces (max len %d), %d single-action cases, 1 expire trace on one reused temp DB in %s",
		len(traces), maxTraceLen, len(actions), elapsed)
	if elapsed >= 15*time.Second {
		t.Errorf("model check took %s, want < 15s", elapsed)
	}
}
