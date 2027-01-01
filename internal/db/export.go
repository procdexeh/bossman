package db

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jmoiron/sqlx"
)

type ExportResult struct {
	Dir          string `json:"dir"`
	IssuesPath   string `json:"issues_path"`
	MemoriesPath string `json:"memories_path"`
	Tasks        int    `json:"tasks"`
	Edges        int    `json:"edges"`
	Events       int    `json:"events"`
	Memories     int    `json:"memories"`
}

type taskExportRecord struct {
	Type string `json:"type"`
	Task
}

type edgeExportRecord struct {
	Type string `json:"type"`
	Edge
}

type eventExportRecord struct {
	Type string `json:"type"`
	Event
}

type memoryExportRecord struct {
	Type string `json:"type"`
	Memory
}

// Export writes issues.jsonl (tasks + edges + events) and memories.jsonl into
// dir.
func Export(ctx context.Context, conn *sqlx.DB, dir string) (*ExportResult, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create export dir: %w", err)
	}
	tasks := []Task{}
	if err := conn.SelectContext(ctx, &tasks, `SELECT * FROM tasks ORDER BY created_at ASC, id ASC`); err != nil {
		return nil, err
	}
	edges := []Edge{}
	if err := conn.SelectContext(ctx, &edges, `SELECT from_id, to_id, kind FROM edges ORDER BY from_id ASC, to_id ASC, kind ASC`); err != nil {
		return nil, err
	}
	events := []Event{}
	if err := conn.SelectContext(ctx, &events, `SELECT * FROM events ORDER BY created_at ASC, rowid ASC`); err != nil {
		return nil, err
	}
	memories := []Memory{}
	if err := conn.SelectContext(ctx, &memories, `SELECT * FROM memories ORDER BY created_at ASC, id ASC`); err != nil {
		return nil, err
	}

	var issues strings.Builder
	for _, t := range tasks {
		t.LeaseStale = false
		b, err := json.Marshal(taskExportRecord{Type: "task", Task: t})
		if err != nil {
			return nil, err
		}
		issues.Write(b)
		issues.WriteByte('\n')
	}
	for _, e := range edges {
		b, err := json.Marshal(edgeExportRecord{Type: "edge", Edge: e})
		if err != nil {
			return nil, err
		}
		issues.Write(b)
		issues.WriteByte('\n')
	}
	for _, ev := range events {
		b, err := json.Marshal(eventExportRecord{Type: "event", Event: ev})
		if err != nil {
			return nil, err
		}
		issues.Write(b)
		issues.WriteByte('\n')
	}

	var memBuf strings.Builder
	for _, m := range memories {
		b, err := json.Marshal(memoryExportRecord{Type: "memory", Memory: m})
		if err != nil {
			return nil, err
		}
		memBuf.Write(b)
		memBuf.WriteByte('\n')
	}

	issuesPath := filepath.Join(dir, "issues.jsonl")
	memoriesPath := filepath.Join(dir, "memories.jsonl")
	if err := os.WriteFile(issuesPath, []byte(issues.String()), 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", issuesPath, err)
	}
	if err := os.WriteFile(memoriesPath, []byte(memBuf.String()), 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", memoriesPath, err)
	}

	return &ExportResult{
		Dir:          dir,
		IssuesPath:   issuesPath,
		MemoriesPath: memoriesPath,
		Tasks:        len(tasks),
		Edges:        len(edges),
		Events:       len(events),
		Memories:     len(memories),
	}, nil
}

type ImportResult struct {
	Files    []string `json:"files"`
	Tasks    int      `json:"tasks"`
	Edges    int      `json:"edges"`
	Events   int      `json:"events"`
	Memories int      `json:"memories"`
	Skipped  int      `json:"skipped"`
}

// DefaultImportPaths returns existing default import sources relative to cwd.
func DefaultImportPaths() []string {
	return DefaultImportPathsFor(".")
}

// DefaultImportPathsFor returns existing default import sources under baseDir:
// <base>/.bossman/export/*.jsonl, <base>/GLOSSARY.md, <base>/docs/adr/*.md,
// and <base>/PLAN.md. Callers pass the same base directory export writes to.
func DefaultImportPathsFor(baseDir string) []string {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = "."
	}
	var paths []string
	jsonls, _ := filepath.Glob(filepath.Join(baseDir, ".bossman", "export", "*.jsonl"))
	sort.Strings(jsonls)
	paths = append(paths, jsonls...)

	glossary := filepath.Join(baseDir, "GLOSSARY.md")
	if info, err := os.Stat(glossary); err == nil && !info.IsDir() {
		paths = append(paths, glossary)
	}
	adrs, _ := filepath.Glob(filepath.Join(baseDir, "docs", "adr", "*.md"))
	sort.Strings(adrs)
	paths = append(paths, adrs...)
	plan := filepath.Join(baseDir, "PLAN.md")
	if info, err := os.Stat(plan); err == nil && !info.IsDir() {
		paths = append(paths, plan)
	}
	return paths
}

// Import imports JSONL exports and markdown documents. A nil paths slice uses
// DefaultImportPaths() for backwards compatibility; a non-nil empty slice
// imports nothing.
func Import(ctx context.Context, conn *sqlx.DB, paths []string) (*ImportResult, error) {
	if paths == nil {
		paths = DefaultImportPaths()
	}
	res := &ImportResult{Files: []string{}}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("import path is a directory: %s", path)
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".jsonl":
			t, e, ev, m, skipped, err := importJSONL(ctx, conn, path)
			if err != nil {
				return nil, err
			}
			res.Tasks += t
			res.Edges += e
			res.Events += ev
			res.Memories += m
			res.Skipped += skipped
		case ".md":
			inserted, skipped, err := importMarkdown(ctx, conn, path)
			if err != nil {
				return nil, err
			}
			res.Memories += inserted
			res.Skipped += skipped
		default:
			return nil, fmt.Errorf("unsupported import file (want .jsonl or .md): %s", path)
		}
		res.Files = append(res.Files, path)
	}
	return res, nil
}

func importJSONL(ctx context.Context, conn *sqlx.DB, path string) (tasks, edges, events, memories, skipped int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	defer f.Close()

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	defer tx.Rollback()

	// Allow tasks/edges/events to reference rows inserted later in the same file.
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys = ON"); err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("defer foreign keys: %w", err)
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var head struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &head); err != nil {
			return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: invalid JSON: %w", path, lineNo, err)
		}
		now := Now()
		switch head.Type {
		case "task":
			var rec struct {
				Type string `json:"type"`
				Task
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: invalid task record: %w", path, lineNo, err)
			}
			if strings.TrimSpace(rec.ID) == "" {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: task record missing id", path, lineNo)
			}
			if rec.Kind == "" {
				rec.Kind = "issue"
			}
			if rec.Status == "" {
				rec.Status = "open"
			}
			if rec.Priority == 0 {
				rec.Priority = 3
			}
			if rec.CreatedAt == "" {
				rec.CreatedAt = now
			}
			if rec.UpdatedAt == "" {
				rec.UpdatedAt = rec.CreatedAt
			}
			result, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO tasks
(id, kind, title, body, status, priority, parent_id, labels, owner, branch, worktree, result, verified, verify_cmd, lease_until, created_at, updated_at, closed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				rec.ID, rec.Kind, rec.Title, rec.Body, rec.Status, rec.Priority,
				nullableString(rec.ParentID), encodeStringList(rec.Labels), rec.Owner,
				rec.Branch, rec.Worktree, rec.Result, boolInt(rec.Verified), rec.VerifyCmd,
				nullableString(rec.LeaseUntil), rec.CreatedAt, rec.UpdatedAt, nullableString(rec.ClosedAt))
			if err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: import task %s: %w", path, lineNo, rec.ID, err)
			}
			if n, _ := result.RowsAffected(); n > 0 {
				tasks++
			} else {
				skipped++
			}
		case "edge":
			var rec struct {
				Type string `json:"type"`
				Edge
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: invalid edge record: %w", path, lineNo, err)
			}
			result, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO edges (from_id, to_id, kind) VALUES (?, ?, ?)`,
				rec.FromID, rec.ToID, rec.Kind)
			if err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: import edge: %w", path, lineNo, err)
			}
			if n, _ := result.RowsAffected(); n > 0 {
				edges++
			} else {
				skipped++
			}
		case "event":
			var rec struct {
				Type string `json:"type"`
				Event
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: invalid event record: %w", path, lineNo, err)
			}
			if strings.TrimSpace(rec.ID) == "" || strings.TrimSpace(rec.TaskID) == "" {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: event record missing id or task_id", path, lineNo)
			}
			if rec.CreatedAt == "" {
				rec.CreatedAt = now
			}
			result, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO events (id, task_id, agent, kind, payload, created_at)
VALUES (?, ?, ?, ?, ?, ?)`,
				rec.ID, rec.TaskID, rec.Agent, rec.Kind, rec.Payload, rec.CreatedAt)
			if err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: import event %s: %w", path, lineNo, rec.ID, err)
			}
			if n, _ := result.RowsAffected(); n > 0 {
				events++
			} else {
				skipped++
			}
		case "memory":
			var rec struct {
				Type string `json:"type"`
				Memory
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: invalid memory record: %w", path, lineNo, err)
			}
			if strings.TrimSpace(rec.ID) == "" {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: memory record missing id", path, lineNo)
			}
			if rec.Scope == "" {
				rec.Scope = "project"
			}
			if rec.Kind == "" {
				rec.Kind = "fact"
			}
			if rec.ContentHash == "" {
				rec.ContentHash = hashContent(rec.Content)
			}
			if rec.CreatedAt == "" {
				rec.CreatedAt = now
			}
			result, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO memories
(id, scope, kind, content, source, content_hash, tags, superseded_by, created_at, last_used_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				rec.ID, rec.Scope, rec.Kind, rec.Content, rec.Source, rec.ContentHash,
				encodeStringList(rec.Tags), nullableString(rec.SupersededBy),
				rec.CreatedAt, nullableString(rec.LastUsedAt))
			if err != nil {
				return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: import memory %s: %w", path, lineNo, rec.ID, err)
			}
			if n, _ := result.RowsAffected(); n > 0 {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO memories_fts (content, tags, source, id) VALUES (?, ?, ?, ?)`,
					rec.Content, tagsFTSText(encodeStringList(rec.Tags)), rec.Source, rec.ID); err != nil {
					return 0, 0, 0, 0, 0, fmt.Errorf("%s:%d: index memory %s: %w", path, lineNo, rec.ID, err)
				}
				memories++
			} else {
				skipped++
			}
		default:
			skipped++
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("read %s: %w", path, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, 0, 0, fmt.Errorf("import %s: %w", path, err)
	}
	return tasks, edges, events, memories, skipped, nil
}

func importMarkdown(ctx context.Context, conn *sqlx.DB, path string) (inserted, skipped int, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return 0, 0, nil
	}
	kind := markdownKind(path)
	for _, chunk := range chunkMarkdown(content, 4000) {
		res, err := Remember(ctx, conn, RememberInput{
			Content: chunk,
			Kind:    kind,
			Scope:   "project",
			Source:  path,
		})
		if err != nil {
			return inserted, skipped, fmt.Errorf("import %s: %w", path, err)
		}
		if res.Created {
			inserted++
		} else {
			skipped++
		}
	}
	return inserted, skipped, nil
}

func markdownKind(path string) string {
	base := filepath.Base(path)
	lowerBase := strings.ToLower(base)
	slash := strings.ToLower(filepath.ToSlash(path))
	switch {
	case strings.EqualFold(base, "GLOSSARY.md"):
		return "glossary"
	case strings.HasPrefix(lowerBase, "adr") || strings.Contains(slash, "docs/adr/"):
		return "adr"
	default:
		return "fact"
	}
}

func chunkMarkdown(content string, max int) []string {
	if len(content) <= max {
		return []string{content}
	}
	lines := strings.SplitAfter(content, "\n")
	var chunks []string
	var b strings.Builder
	flush := func() {
		if s := strings.TrimSpace(b.String()); s != "" {
			chunks = append(chunks, s)
		}
		b.Reset()
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") && b.Len() > 0 {
			flush()
		}
		b.WriteString(line)
	}
	flush()
	if len(chunks) == 0 {
		return []string{content}
	}
	return chunks
}
