package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

type Task struct {
	ID         string     `db:"id" json:"id"`
	Kind       string     `db:"kind" json:"kind"`
	Title      string     `db:"title" json:"title"`
	Body       string     `db:"body" json:"body"`
	Status     string     `db:"status" json:"status"`
	Priority   int        `db:"priority" json:"priority"`
	ParentID   *string    `db:"parent_id" json:"parent_id"`
	Labels     StringList `db:"labels" json:"labels"`
	Owner      string     `db:"owner" json:"owner"`
	Branch     string     `db:"branch" json:"branch"`
	Worktree   string     `db:"worktree" json:"worktree"`
	Result     string     `db:"result" json:"result"`
	Verified   bool       `db:"verified" json:"verified"`
	VerifyCmd  string     `db:"verify_cmd" json:"verify_cmd"`
	LeaseUntil *string    `db:"lease_until" json:"lease_until"`
	CreatedAt  string     `db:"created_at" json:"created_at"`
	UpdatedAt  string     `db:"updated_at" json:"updated_at"`
	ClosedAt   *string    `db:"closed_at" json:"closed_at"`
	LeaseStale bool       `db:"-" json:"lease_stale"`
}

type Edge struct {
	FromID string `db:"from_id" json:"from_id"`
	ToID   string `db:"to_id" json:"to_id"`
	Kind   string `db:"kind" json:"kind"`
}

type Event struct {
	ID        string `db:"id" json:"id"`
	TaskID    string `db:"task_id" json:"task_id"`
	Agent     string `db:"agent" json:"agent"`
	Kind      string `db:"kind" json:"kind"`
	Payload   string `db:"payload" json:"payload"`
	CreatedAt string `db:"created_at" json:"created_at"`
}

const openBlockersQuery = `
SELECT b.* FROM tasks b
JOIN edges e ON e.from_id = b.id
WHERE e.to_id = ? AND e.kind = 'blocks'
  AND b.status NOT IN ('done', 'cancelled')
ORDER BY b.priority ASC, b.created_at ASC`

func markStale(tasks []Task, now time.Time) {
	for i := range tasks {
		tasks[i].LeaseStale = IsLeaseStale(tasks[i].LeaseUntil, now)
	}
}

func markStalePtr(t *Task, now time.Time) {
	if t != nil {
		t.LeaseStale = IsLeaseStale(t.LeaseUntil, now)
	}
}

func getTaskQ(ctx context.Context, q dbtx, idOrPrefix string) (*Task, error) {
	ref := strings.TrimSpace(idOrPrefix)
	if ref == "" {
		return nil, sql.ErrNoRows
	}
	var t Task
	err := q.GetContext(ctx, &t, `SELECT * FROM tasks WHERE id = ?`, ref)
	if err == nil {
		markStalePtr(&t, time.Now().UTC())
		return &t, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var matches []Task
	pattern := escapeLike(ref) + "%"
	if err := q.SelectContext(ctx, &matches, `SELECT * FROM tasks WHERE id LIKE ? ESCAPE '\' ORDER BY id LIMIT 2`, pattern); err != nil {
		return nil, err
	}
	switch len(matches) {
	case 0:
		return nil, sql.ErrNoRows
	case 1:
		markStalePtr(&matches[0], time.Now().UTC())
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("ambiguous task id prefix %q", ref)
	}
}

func GetTask(ctx context.Context, conn *sqlx.DB, idOrPrefix string) (*Task, error) {
	t, err := getTaskQ(ctx, conn, idOrPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", idOrPrefix, sql.ErrNoRows)
	}
	return t, err
}

type AddTaskInput struct {
	Title     string
	Body      string
	Kind      string
	ParentID  string
	BlockedBy []string
	Labels    []string
	Priority  int
}

func AddTask(ctx context.Context, conn *sqlx.DB, in AddTaskInput) (*Task, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("title is required")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "issue"
	}
	if !validKinds[kind] {
		return nil, fmt.Errorf("invalid kind %q", kind)
	}
	priority := in.Priority
	if priority == 0 {
		priority = 3
	}
	if priority < 1 || priority > 5 {
		return nil, fmt.Errorf("priority must be between 1 and 5, got %d", priority)
	}

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := Now()
	id := NewTaskID()

	var parentID *string
	if strings.TrimSpace(in.ParentID) != "" {
		parent, err := getTaskQ(ctx, tx, in.ParentID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("parent task not found: %s", in.ParentID)
		}
		if err != nil {
			return nil, err
		}
		parentID = &parent.ID
	}

	blockers := make([]string, 0, len(in.BlockedBy))
	seen := map[string]bool{}
	for _, ref := range in.BlockedBy {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		b, err := getTaskQ(ctx, tx, ref)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("blocker task not found: %s", ref)
		}
		if err != nil {
			return nil, err
		}
		if b.ID == id {
			return nil, errors.New("task cannot block itself")
		}
		if !seen[b.ID] {
			seen[b.ID] = true
			blockers = append(blockers, b.ID)
		}
	}

	labels := StringList{}
	for _, l := range in.Labels {
		l = strings.TrimSpace(l)
		if l != "" {
			labels = append(labels, l)
		}
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO tasks (id, kind, title, body, status, priority, parent_id, labels, created_at, updated_at)
VALUES (?, ?, ?, ?, 'open', ?, ?, ?, ?, ?)`,
		id, kind, in.Title, in.Body, priority, nullableString(parentID), encodeStringList(labels), now, now)
	if err != nil {
		return nil, fmt.Errorf("insert task: %w", err)
	}
	for _, blockerID := range blockers {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO edges (from_id, to_id, kind) VALUES (?, ?, 'blocks')`,
			blockerID, id); err != nil {
			return nil, fmt.Errorf("insert blocker edge: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return GetTask(ctx, conn, id)
}

type ListOpts struct {
	Status string
	Label  string
	Owner  string
	Limit  int
}

func taskListFilter(opts ListOpts) (string, []any, error) {
	filter := ``
	var args []any
	if opts.Status != "" {
		if !validStatuses[opts.Status] {
			return "", nil, fmt.Errorf("invalid status %q", opts.Status)
		}
		filter += ` AND status = ?`
		args = append(args, opts.Status)
	}
	if opts.Label != "" {
		filter += ` AND labels LIKE ? ESCAPE '\'`
		args = append(args, `%"`+escapeLike(opts.Label)+`"%`)
	}
	if opts.Owner != "" {
		filter += ` AND owner = ?`
		args = append(args, opts.Owner)
	}
	return filter, args, nil
}

func ListTasks(ctx context.Context, conn *sqlx.DB, opts ListOpts) ([]Task, error) {
	filter, args, err := taskListFilter(opts)
	if err != nil {
		return nil, err
	}
	query := `SELECT * FROM tasks WHERE 1=1` + filter + ` ORDER BY priority ASC, created_at ASC`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	tasks := []Task{}
	if err := conn.SelectContext(ctx, &tasks, query, args...); err != nil {
		return nil, err
	}
	markStale(tasks, time.Now().UTC())
	return tasks, nil
}

// CountTasks returns the number of tasks matching opts, ignoring opts.Limit.
func CountTasks(ctx context.Context, conn *sqlx.DB, opts ListOpts) (int, error) {
	filter, args, err := taskListFilter(opts)
	if err != nil {
		return 0, err
	}
	var n int
	if err := conn.GetContext(ctx, &n, `SELECT COUNT(*) FROM tasks WHERE 1=1`+filter, args...); err != nil {
		return 0, err
	}
	return n, nil
}

func OpenBlockers(ctx context.Context, conn *sqlx.DB, taskID string) ([]Task, error) {
	blockers := []Task{}
	if err := conn.SelectContext(ctx, &blockers, openBlockersQuery, taskID); err != nil {
		return nil, err
	}
	markStale(blockers, time.Now().UTC())
	return blockers, nil
}

func Children(ctx context.Context, conn *sqlx.DB, parentID string) ([]Task, error) {
	children := []Task{}
	if err := conn.SelectContext(ctx, &children,
		`SELECT * FROM tasks WHERE parent_id = ? ORDER BY priority ASC, created_at ASC`, parentID); err != nil {
		return nil, err
	}
	markStale(children, time.Now().UTC())
	return children, nil
}

// Ready returns open tasks with no unfinished blocks predecessor, ordered by
// priority ASC, created_at ASC. limit <= 0 returns all.
func Ready(ctx context.Context, conn *sqlx.DB, limit int) ([]Task, error) {
	query := `
SELECT t.* FROM tasks t
WHERE t.status = 'open'
  AND NOT EXISTS (
    SELECT 1 FROM edges e JOIN tasks b ON b.id = e.from_id
    WHERE e.to_id = t.id AND e.kind = 'blocks'
      AND b.status NOT IN ('done', 'cancelled')
  )
ORDER BY t.priority ASC, t.created_at ASC`
	var args []any
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	tasks := []Task{}
	if err := conn.SelectContext(ctx, &tasks, query, args...); err != nil {
		return nil, err
	}
	markStale(tasks, time.Now().UTC())
	return tasks, nil
}

// CountReady returns the number of open tasks with no unfinished blocks
// predecessor.
func CountReady(ctx context.Context, conn *sqlx.DB) (int, error) {
	var n int
	err := conn.GetContext(ctx, &n, `
SELECT COUNT(*) FROM tasks t
WHERE t.status = 'open'
  AND NOT EXISTS (
    SELECT 1 FROM edges e JOIN tasks b ON b.id = e.from_id
    WHERE e.to_id = t.id AND e.kind = 'blocks'
      AND b.status NOT IN ('done', 'cancelled')
  )`)
	return n, err
}

// Next returns the most recently updated in_progress task owned by agent, or
// else the first ready task. It returns (nil, nil) when neither exists.
func Next(ctx context.Context, conn *sqlx.DB, agent string) (*Task, error) {
	agent = defaultAgent(agent)
	var t Task
	err := conn.GetContext(ctx, &t,
		`SELECT * FROM tasks WHERE status = 'in_progress' AND owner = ? ORDER BY updated_at DESC, created_at DESC LIMIT 1`,
		agent)
	if err == nil {
		markStalePtr(&t, time.Now().UTC())
		return &t, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	ready, err := Ready(ctx, conn, 1)
	if err != nil {
		return nil, err
	}
	if len(ready) == 0 {
		return nil, nil
	}
	return &ready[0], nil
}

func defaultAgent(agent string) string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return "default"
	}
	return agent
}

type StartContext struct {
	Task         *Task          `json:"task"`
	ParentChain  []Task         `json:"parent_chain"`
	Blockers     []Task         `json:"blockers"`
	Siblings     []Task         `json:"siblings"`
	Memories     []RecallResult `json:"memories"`
	TookOverFrom string         `json:"took_over_from,omitempty"`
}

// StartTask atomically claims a task for agent with a lease. It rejects tasks
// with unfinished blockers and tasks claimed by another agent with an
// unexpired lease. When force is true, an in_progress task held by another
// agent with an unexpired lease may be taken over; the started event records
// the previous owner.
func StartTask(ctx context.Context, conn *sqlx.DB, idOrPrefix, agent string, lease time.Duration, force bool) (*StartContext, error) {
	agent = defaultAgent(agent)
	if lease == 0 {
		lease = 30 * time.Minute
	}
	now := time.Now().UTC()

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	task, err := getTaskQ(ctx, tx, idOrPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", idOrPrefix, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}

	var blockers []Task
	if err := tx.SelectContext(ctx, &blockers, openBlockersQuery, task.ID); err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		ids := make([]string, len(blockers))
		for i, b := range blockers {
			ids[i] = b.ID
		}
		return nil, fmt.Errorf("task %s is blocked by %s", task.ID, strings.Join(ids, ", "))
	}

	tookOverFrom := ""
	switch task.Status {
	case "open":
		// claimable
	case "in_progress":
		sameOwner := task.Owner == agent
		expired := IsLeaseStale(task.LeaseUntil, now)
		if !sameOwner && !expired {
			until := "unknown"
			if task.LeaseUntil != nil && *task.LeaseUntil != "" {
				until = *task.LeaseUntil
			}
			owner := task.Owner
			if owner == "" {
				owner = "unknown"
			}
			if !force {
				return nil, fmt.Errorf("already claimed by %s until %s", owner, until)
			}
			tookOverFrom = owner
		}
	default:
		return nil, fmt.Errorf("task %s has status %s and cannot be started", task.ID, task.Status)
	}

	leaseUntil := FormatTime(now.Add(lease))
	updatedAt := FormatTime(now)
	startedPayload := ""
	if tookOverFrom != "" {
		startedPayload = "takeover from " + tookOverFrom
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE tasks SET status = 'in_progress', owner = ?, lease_until = ?, updated_at = ?, closed_at = NULL
WHERE id = ?`, agent, leaseUntil, updatedAt, task.ID); err != nil {
		return nil, fmt.Errorf("claim task: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, 'started', ?, ?)`, newEventID(), task.ID, agent, startedPayload, updatedAt); err != nil {
		return nil, fmt.Errorf("insert started event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	fresh, err := GetTask(ctx, conn, task.ID)
	if err != nil {
		return nil, err
	}

	// Parent chain walking up parent_id.
	parents := []Task{}
	visited := map[string]bool{fresh.ID: true}
	cur := fresh.ParentID
	for cur != nil && *cur != "" && len(parents) < 100 {
		if visited[*cur] {
			break
		}
		visited[*cur] = true
		p, err := GetTask(ctx, conn, *cur)
		if err != nil {
			break
		}
		parents = append(parents, *p)
		cur = p.ParentID
	}

	siblings := []Task{}
	if fresh.ParentID == nil || *fresh.ParentID == "" {
		if err := conn.SelectContext(ctx, &siblings,
			`SELECT * FROM tasks WHERE parent_id IS NULL AND id != ? ORDER BY priority ASC, created_at ASC LIMIT 10`,
			fresh.ID); err != nil {
			return nil, err
		}
	} else {
		if err := conn.SelectContext(ctx, &siblings,
			`SELECT * FROM tasks WHERE parent_id = ? AND id != ? ORDER BY priority ASC, created_at ASC LIMIT 10`,
			*fresh.ParentID, fresh.ID); err != nil {
			return nil, err
		}
	}
	markStale(siblings, now)

	blockersFresh := []Task{}
	if err := conn.SelectContext(ctx, &blockersFresh, openBlockersQuery, fresh.ID); err != nil {
		return nil, err
	}
	markStale(blockersFresh, now)

	memories := []RecallResult{}
	if q := contextRecallQuery(fresh.Title + " " + fresh.Body); q != "" {
		if found, err := Recall(ctx, conn, RecallOpts{Query: q, Limit: 5}); err == nil {
			memories = found
		}
	}

	return &StartContext{
		Task:         fresh,
		ParentChain:  parents,
		Blockers:     blockersFresh,
		Siblings:     siblings,
		Memories:     memories,
		TookOverFrom: tookOverFrom,
	}, nil
}

// ReleaseTask returns an in_progress task to the open pool, clearing owner and
// lease, and records a note event attributing the release to agent.
func ReleaseTask(ctx context.Context, conn *sqlx.DB, idOrPrefix, agent string) (*Task, error) {
	agent = defaultAgent(agent)
	nowStr := Now()

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	task, err := getTaskQ(ctx, tx, idOrPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", idOrPrefix, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}
	if task.Status != "in_progress" {
		return nil, fmt.Errorf("task %s has status %s and cannot be released (must be in_progress)", task.ID, task.Status)
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE tasks SET status = 'open', owner = '', lease_until = NULL, updated_at = ?, closed_at = NULL
WHERE id = ?`, nowStr, task.ID); err != nil {
		return nil, fmt.Errorf("release task: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, 'note', ?, ?)`, newEventID(), task.ID, agent, "released by "+agent, nowStr); err != nil {
		return nil, fmt.Errorf("insert release event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return GetTask(ctx, conn, task.ID)
}

// AddNote appends a note event and, for in_progress tasks, extends the lease
// by 30 minutes from now.
func AddNote(ctx context.Context, conn *sqlx.DB, idOrPrefix, text, agent string) (*Task, *Event, error) {
	agent = defaultAgent(agent)
	now := time.Now().UTC()
	nowStr := FormatTime(now)

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	task, err := getTaskQ(ctx, tx, idOrPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("task not found: %s: %w", idOrPrefix, sql.ErrNoRows)
	}
	if err != nil {
		return nil, nil, err
	}

	ev := &Event{
		ID:        newEventID(),
		TaskID:    task.ID,
		Agent:     agent,
		Kind:      "note",
		Payload:   text,
		CreatedAt: nowStr,
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, ?, ?, ?)`, ev.ID, ev.TaskID, ev.Agent, ev.Kind, ev.Payload, ev.CreatedAt); err != nil {
		return nil, nil, err
	}
	if task.Status == "in_progress" {
		// Extend the lease by 30m, but never shorten a longer existing lease.
		newLease := now.Add(30 * time.Minute)
		if task.LeaseUntil != nil {
			if current, perr := ParseTime(*task.LeaseUntil); perr == nil && current.After(newLease) {
				newLease = current
			}
		}
		leaseUntil := FormatTime(newLease)
		if _, err := tx.ExecContext(ctx,
			`UPDATE tasks SET lease_until = ?, updated_at = ? WHERE id = ?`,
			leaseUntil, nowStr, task.ID); err != nil {
			return nil, nil, err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE tasks SET updated_at = ? WHERE id = ?`, nowStr, task.ID); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	fresh, err := GetTask(ctx, conn, task.ID)
	if err != nil {
		return nil, ev, err
	}
	return fresh, ev, nil
}

// DoneOptions carries completion fields for DoneTaskWithOptions.
type DoneOptions struct {
	Result    string
	Learn     string
	Agent     string
	Verified  bool
	VerifyCmd string
	// Note, when non-empty, is recorded as a note event immediately before the
	// done event in the same transaction (used for verification outcomes).
	Note string
}

// DoneTask marks a task done, records a done event, and optionally stores a
// learning memory (deduped by content hash) in the same transaction.
func DoneTask(ctx context.Context, conn *sqlx.DB, idOrPrefix, result, learn, agent string) (*Task, *Remembered, error) {
	return DoneTaskWithOptions(ctx, conn, idOrPrefix, DoneOptions{
		Result: result,
		Learn:  learn,
		Agent:  agent,
	})
}

// DoneTaskVerified closes a task with verification metadata. Existing callers
// can keep using DoneTask for unverified completions.
func DoneTaskVerified(ctx context.Context, conn *sqlx.DB, idOrPrefix, result, learn, agent string, verified bool, verifyCmd string) (*Task, *Remembered, error) {
	return DoneTaskWithOptions(ctx, conn, idOrPrefix, DoneOptions{
		Result:    result,
		Learn:     learn,
		Agent:     agent,
		Verified:  verified,
		VerifyCmd: verifyCmd,
	})
}

// DoneTaskWithOptions marks a task done, records optional verification metadata
// and note, inserts the done event, and optionally stores a learning memory in
// one transaction.
func DoneTaskWithOptions(ctx context.Context, conn *sqlx.DB, idOrPrefix string, opts DoneOptions) (*Task, *Remembered, error) {
	agent := defaultAgent(opts.Agent)
	nowStr := Now()

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	task, err := getTaskQ(ctx, tx, idOrPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("task not found: %s: %w", idOrPrefix, sql.ErrNoRows)
	}
	if err != nil {
		return nil, nil, err
	}

	if strings.TrimSpace(opts.Note) != "" {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, 'note', ?, ?)`, newEventID(), task.ID, agent, opts.Note, nowStr); err != nil {
			return nil, nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE tasks SET status = 'done', result = ?, verified = ?, verify_cmd = ?, closed_at = ?, updated_at = ?, lease_until = NULL
WHERE id = ?`, opts.Result, boolInt(opts.Verified), opts.VerifyCmd, nowStr, nowStr, task.ID); err != nil {
		return nil, nil, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, 'done', ?, ?)`, newEventID(), task.ID, agent, opts.Result, nowStr); err != nil {
		return nil, nil, err
	}

	var learned *Remembered
	if strings.TrimSpace(opts.Learn) != "" {
		mem, err := rememberQ(ctx, tx, RememberInput{
			Content: opts.Learn,
			Kind:    "learning",
			Scope:   "project",
			Source:  task.ID,
		})
		if err != nil {
			return nil, nil, err
		}
		learned = &mem
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	fresh, err := GetTask(ctx, conn, task.ID)
	if err != nil {
		return nil, learned, err
	}
	return fresh, learned, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TaskNote is a note event to append to a task.
type TaskNote struct {
	TaskID  string
	Agent   string
	Payload string
}

// AddTaskNotes appends note events in a single transaction without touching
// task status, owner, lease, or timestamps.
func AddTaskNotes(ctx context.Context, conn *sqlx.DB, notes []TaskNote) error {
	if len(notes) == 0 {
		return nil
	}
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	nowStr := Now()
	for _, n := range notes {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, 'note', ?, ?)`, newEventID(), n.TaskID, defaultAgent(n.Agent), n.Payload, nowStr); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddTaskNote appends a single note event without modifying the task row.
func AddTaskNote(ctx context.Context, conn *sqlx.DB, taskID, agent, payload string) error {
	return AddTaskNotes(ctx, conn, []TaskNote{{TaskID: taskID, Agent: agent, Payload: payload}})
}

// CountTaskNotesWithPrefix counts note events on taskID whose payload starts
// with prefix. Used to cap hook-injected stop blocks per task.
func CountTaskNotesWithPrefix(ctx context.Context, conn *sqlx.DB, taskID, prefix string) (int, error) {
	var n int
	err := conn.GetContext(ctx, &n,
		`SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = 'note' AND payload LIKE ? ESCAPE '\'`,
		taskID, escapeLike(prefix)+"%")
	return n, err
}

// InProgressByOwner returns in_progress tasks owned by owner, most recently
// updated first.
func InProgressByOwner(ctx context.Context, conn *sqlx.DB, owner string) ([]Task, error) {
	tasks := []Task{}
	if err := conn.SelectContext(ctx, &tasks,
		`SELECT * FROM tasks WHERE status = 'in_progress' AND owner = ? ORDER BY updated_at DESC, created_at DESC`,
		owner); err != nil {
		return nil, err
	}
	markStale(tasks, time.Now().UTC())
	return tasks, nil
}

// LatestInProgressByOwner returns the most recently updated in_progress task
// owned by owner, or nil when none exists.
func LatestInProgressByOwner(ctx context.Context, conn *sqlx.DB, owner string) (*Task, error) {
	tasks, err := InProgressByOwner(ctx, conn, owner)
	if err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, nil
	}
	return &tasks[0], nil
}

// ListInProgress returns all in_progress tasks, most recently updated first.
func ListInProgress(ctx context.Context, conn *sqlx.DB) ([]Task, error) {
	tasks := []Task{}
	if err := conn.SelectContext(ctx, &tasks,
		`SELECT * FROM tasks WHERE status = 'in_progress' ORDER BY updated_at DESC, created_at DESC`); err != nil {
		return nil, err
	}
	markStale(tasks, time.Now().UTC())
	return tasks, nil
}

// FailTask marks a task failed with a reason event.
func FailTask(ctx context.Context, conn *sqlx.DB, idOrPrefix, reason, agent string) (*Task, error) {
	agent = defaultAgent(agent)
	nowStr := Now()

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	task, err := getTaskQ(ctx, tx, idOrPrefix)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", idOrPrefix, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE tasks SET status = 'failed', result = ?, closed_at = ?, updated_at = ?, lease_until = NULL
WHERE id = ?`, reason, nowStr, nowStr, task.ID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, 'failed', ?, ?)`, newEventID(), task.ID, agent, reason, nowStr); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return GetTask(ctx, conn, task.ID)
}

// Block records that task a is blocked by task b: edge from b to a, kind blocks.
func Block(ctx context.Context, conn *sqlx.DB, aRef, bRef string) (*Edge, error) {
	return addEdgeByRefs(ctx, conn, bRef, aRef, "blocks")
}

func Unblock(ctx context.Context, conn *sqlx.DB, aRef, bRef string) (*Edge, error) {
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	a, err := getTaskQ(ctx, tx, aRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", aRef, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}
	b, err := getTaskQ(ctx, tx, bRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", bRef, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM edges WHERE from_id = ? AND to_id = ? AND kind = 'blocks'`, b.ID, a.ID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("task %s is not blocked by %s", a.ID, b.ID)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Edge{FromID: b.ID, ToID: a.ID, Kind: "blocks"}, nil
}

// Link records a relates edge from a to b.
func Link(ctx context.Context, conn *sqlx.DB, aRef, bRef string) (*Edge, error) {
	return addEdgeByRefs(ctx, conn, aRef, bRef, "relates")
}

func addEdgeByRefs(ctx context.Context, conn *sqlx.DB, fromRef, toRef, kind string) (*Edge, error) {
	if !validEdgeKinds[kind] {
		return nil, fmt.Errorf("invalid edge kind %q", kind)
	}
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	from, err := getTaskQ(ctx, tx, fromRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", fromRef, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}
	to, err := getTaskQ(ctx, tx, toRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task not found: %s: %w", toRef, sql.ErrNoRows)
	}
	if err != nil {
		return nil, err
	}
	if from.ID == to.ID {
		return nil, errors.New("cannot link a task to itself")
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO edges (from_id, to_id, kind) VALUES (?, ?, ?)`,
		from.ID, to.ID, kind); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Edge{FromID: from.ID, ToID: to.ID, Kind: kind}, nil
}

// RecentEvents returns up to limit events for a task, oldest first among the
// most recent limit events.
func RecentEvents(ctx context.Context, conn *sqlx.DB, taskID string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 10
	}
	events := []Event{}
	if err := conn.SelectContext(ctx, &events, `
SELECT * FROM events WHERE task_id = ?
ORDER BY created_at DESC, rowid DESC LIMIT ?`, taskID, limit); err != nil {
		return nil, err
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, nil
}

func lastEventQ(ctx context.Context, q dbtx, taskID string) (*Event, error) {
	var ev Event
	err := q.GetContext(ctx, &ev, `
SELECT * FROM events WHERE task_id = ?
ORDER BY created_at DESC, rowid DESC LIMIT 1`, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

type StatusEntry struct {
	Task
	LastEvent   *Event   `json:"last_event"`
	RecentFiles []string `json:"recent_files"`
	FileCount   int      `json:"file_count"`
}

type RecentDoneTask struct {
	ID       string  `db:"id" json:"id"`
	Title    string  `db:"title" json:"title"`
	Status   string  `db:"status" json:"status"`
	Owner    string  `db:"owner" json:"owner"`
	Result   string  `db:"result" json:"result"`
	Verified bool    `db:"verified" json:"verified"`
	ClosedAt *string `db:"closed_at" json:"closed_at"`
}

// AgentSummary groups active and recently completed work by owner.
type AgentSummary struct {
	Agent             string   `json:"agent"`
	ActiveCount       int      `json:"active_count"`
	ActiveTaskIDs     []string `json:"active_task_ids"`
	RecentDoneCount   int      `json:"recent_done_count"`
	RecentDoneTaskIDs []string `json:"recent_done_task_ids"`
}

type StatusResult struct {
	Counts      map[string]int          `json:"counts"`
	ActiveTasks []StatusEntry           `json:"active_tasks"`
	RecentDone  []RecentDoneTask        `json:"recent_done"`
	Agents      map[string]AgentSummary `json:"agents"`
}

func taskStatusCounts(ctx context.Context, conn *sqlx.DB) (map[string]int, error) {
	counts := map[string]int{
		"open": 0, "in_progress": 0, "blocked": 0,
		"done": 0, "failed": 0, "cancelled": 0,
	}
	var rows []struct {
		Status string `db:"status"`
		N      int    `db:"n"`
	}
	if err := conn.SelectContext(ctx, &rows, `SELECT status, COUNT(*) AS n FROM tasks GROUP BY status`); err != nil {
		return nil, err
	}
	for _, r := range rows {
		counts[r.Status] = r.N
	}
	return counts, nil
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

// Status returns status counts, active (in_progress) tasks with last event,
// the most recently closed tasks, and optionally groups active and recently
// completed tasks by owner.
func Status(ctx context.Context, conn *sqlx.DB, groupByAgent bool) (*StatusResult, error) {
	counts, err := taskStatusCounts(ctx, conn)
	if err != nil {
		return nil, err
	}
	res := &StatusResult{
		Counts:      counts,
		ActiveTasks: []StatusEntry{},
		RecentDone:  []RecentDoneTask{},
	}

	var active []Task
	if err := conn.SelectContext(ctx, &active,
		`SELECT * FROM tasks WHERE status = 'in_progress' ORDER BY updated_at DESC, created_at DESC`); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	markStale(active, now)
	if groupByAgent {
		res.Agents = map[string]AgentSummary{}
	}
	summaryFor := func(owner string) AgentSummary {
		s, ok := res.Agents[owner]
		if !ok {
			s = AgentSummary{
				Agent:             owner,
				ActiveTaskIDs:     []string{},
				RecentDoneTaskIDs: []string{},
			}
		}
		return s
	}
	for i := range active {
		ev, err := lastEventQ(ctx, conn, active[i].ID)
		if err != nil {
			return nil, err
		}
		recentFiles, err := ListRecentFilePaths(ctx, conn, active[i].ID, 5)
		if err != nil {
			return nil, err
		}
		fileCount, err := CountFilesForTask(ctx, conn, active[i].ID)
		if err != nil {
			return nil, err
		}
		entry := StatusEntry{Task: active[i], LastEvent: ev, RecentFiles: recentFiles, FileCount: fileCount}
		res.ActiveTasks = append(res.ActiveTasks, entry)
		if groupByAgent {
			owner := active[i].Owner
			s := summaryFor(owner)
			s.ActiveCount++
			s.ActiveTaskIDs = append(s.ActiveTaskIDs, active[i].ID)
			res.Agents[owner] = s
		}
	}

	recent := []RecentDoneTask{}
	if err := conn.SelectContext(ctx, &recent, `
SELECT id, title, status, owner, result, verified, closed_at FROM tasks
WHERE status IN ('done', 'failed')
ORDER BY closed_at DESC, updated_at DESC, id DESC LIMIT 10`); err != nil {
		return nil, err
	}
	if recent == nil {
		recent = []RecentDoneTask{}
	}
	for i := range recent {
		recent[i].Result = truncateRunes(recent[i].Result, 120)
	}
	res.RecentDone = recent
	if groupByAgent {
		for _, r := range recent {
			s := summaryFor(r.Owner)
			s.RecentDoneCount++
			s.RecentDoneTaskIDs = append(s.RecentDoneTaskIDs, r.ID)
			res.Agents[r.Owner] = s
		}
	}
	return res, nil
}

const (
	primeMaxActiveTasks = 10
	primeMaxTaskBody    = 160
)

type PrimeResult struct {
	Counts         map[string]int `json:"counts"`
	ActiveTasks    []Task         `json:"active_tasks"`
	ReadyTasks     []Task         `json:"ready_tasks"`
	RecentMemories []Memory       `json:"recent_memories"`
	OpenBlocked    int            `json:"open_blocked"`
	Hint           string         `json:"hint"`
}

type PrimeOpts struct {
	MaxTokens      int
	Agent          string
	MaxMemories    int
	MaxMemoryChars int
}

// Prime builds the single-call session-start payload with default memory
// limits (5 memories, 300 characters each).
func Prime(ctx context.Context, conn *sqlx.DB, maxTokens int, agent string) (*PrimeResult, error) {
	return PrimeWithOptions(ctx, conn, PrimeOpts{MaxTokens: maxTokens, Agent: agent})
}

// PrimeWithOptions builds the single-call session-start payload: status
// counts, up to 10 active tasks, top 5 ready tasks, up to MaxMemories
// non-superseded memories each capped to MaxMemoryChars characters and
// roughly MaxTokens (about 4 characters per token), and a hint. Task bodies
// are truncated to 160 bytes so task payloads cannot blow the session-start
// budget.
func PrimeWithOptions(ctx context.Context, conn *sqlx.DB, opts PrimeOpts) (*PrimeResult, error) {
	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 2000
	}
	maxMemories := opts.MaxMemories
	if maxMemories <= 0 {
		maxMemories = 5
	}
	maxMemoryChars := opts.MaxMemoryChars
	if maxMemoryChars <= 0 {
		maxMemoryChars = 300
	}
	now := time.Now().UTC()

	counts, err := taskStatusCounts(ctx, conn)
	if err != nil {
		return nil, err
	}

	var openBlocked int
	if err := conn.GetContext(ctx, &openBlocked, `
SELECT COUNT(*) FROM tasks t
WHERE t.status = 'open'
  AND EXISTS (
    SELECT 1 FROM edges e JOIN tasks b ON b.id = e.from_id
    WHERE e.to_id = t.id AND e.kind = 'blocks'
      AND b.status NOT IN ('done', 'cancelled')
  )`); err != nil {
		return nil, err
	}

	active := []Task{}
	if err := conn.SelectContext(ctx, &active,
		`SELECT * FROM tasks WHERE status = 'in_progress' ORDER BY updated_at DESC, created_at DESC LIMIT ?`, primeMaxActiveTasks); err != nil {
		return nil, err
	}
	markStale(active, now)
	for i := range active {
		active[i].Body = truncateBody(active[i].Body, primeMaxTaskBody)
	}

	ready, err := Ready(ctx, conn, 5)
	if err != nil {
		return nil, err
	}
	for i := range ready {
		ready[i].Body = truncateBody(ready[i].Body, primeMaxTaskBody)
	}

	memories := []Memory{}
	if err := conn.SelectContext(ctx, &memories, `
SELECT * FROM memories WHERE superseded_by IS NULL
ORDER BY created_at DESC, id DESC LIMIT ?`, maxMemories); err != nil {
		return nil, err
	}

	budget := maxTokens * 4
	trimmed := make([]Memory, 0, len(memories))
	for _, m := range memories {
		if budget <= 0 {
			break
		}
		content := truncateRunes(m.Content, maxMemoryChars)
		if len(content) > budget {
			cut := truncateUTF8(content, budget)
			if len(cut) < len(content) {
				cut += "…"
			}
			content = cut
		}
		m.Content = content
		trimmed = append(trimmed, m)
		budget -= len(content)
	}

	closed := counts["done"] + counts["failed"]
	total := 0
	for _, n := range counts {
		total += n
	}
	hint := ""
	switch {
	case len(active) > 0:
		if len(ready) == 0 {
			hint = fmt.Sprintf("Active task %s (%s); no ready tasks. Resume it with `bossman next` or inspect with `bossman status --agents`.", active[0].ID, active[0].Title)
		} else {
			hint = fmt.Sprintf("Active task %s (%s). Continue it or run `bossman next` for the next task; run `bossman status --agents` to inspect.", active[0].ID, active[0].Title)
		}
	case len(ready) > 0:
		hint = fmt.Sprintf("No active task. Start %s with `bossman start %s`.", ready[0].ID, ready[0].ID)
	case total == 0:
		hint = `No tasks yet. Add one with ` + "`bossman add \"title\"`" + ` and run ` + "`bossman next`" + `.`
	default:
		hint = fmt.Sprintf("No active or ready tasks: %d open tasks blocked by unfinished dependencies, %d tasks done. Run 'bossman status --agents' to inspect.", openBlocked, closed)
	}

	return &PrimeResult{
		Counts:         counts,
		ActiveTasks:    active,
		ReadyTasks:     ready,
		RecentMemories: trimmed,
		OpenBlocked:    openBlocked,
		Hint:           hint,
	}, nil
}

func truncateBody(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := truncateUTF8(s, maxBytes-len("…"))
	return cut + "…"
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// Avoid splitting a UTF-8 rune.
	i := maxBytes
	for i > 0 && (s[i]&0xC0) == 0x80 {
		i--
	}
	return s[:i]
}
