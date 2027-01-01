package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// FileTouch records that agent touched path while working on task_id.
type FileTouch struct {
	Path      string `db:"path" json:"path"`
	TaskID    string `db:"task_id" json:"task_id"`
	Agent     string `db:"agent" json:"agent"`
	Action    string `db:"action" json:"action"`
	UpdatedAt string `db:"updated_at" json:"updated_at"`
}

// RecordFileTouch upserts a file-touch row keyed by (task_id, path, agent),
// updating action and updated_at on repeat edits.
func RecordFileTouch(ctx context.Context, conn *sqlx.DB, taskID, path, agent, action string) error {
	taskID = strings.TrimSpace(taskID)
	path = strings.TrimSpace(path)
	if taskID == "" || path == "" {
		return fmt.Errorf("file touch requires task_id and path")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if action == "" {
		action = "edit"
	}
	_, err := conn.ExecContext(ctx, `
INSERT INTO files (path, task_id, agent, action, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(task_id, path, agent) DO UPDATE SET
    action = excluded.action,
    updated_at = excluded.updated_at`,
		path, taskID, agent, action, Now())
	return err
}

// ListFilesForTask returns file touches for taskID ordered by updated_at DESC
// then path ASC. limit <= 0 returns all rows.
func ListFilesForTask(ctx context.Context, conn *sqlx.DB, taskID string, limit int) ([]FileTouch, error) {
	files := []FileTouch{}
	query := `SELECT path, task_id, agent, action, updated_at FROM files WHERE task_id = ? ORDER BY updated_at DESC, path ASC`
	args := []any{taskID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	if err := conn.SelectContext(ctx, &files, query, args...); err != nil {
		return nil, err
	}
	return files, nil
}

// ListRecentFilePaths returns up to limit distinct paths touched for taskID,
// ordered by most recent touch first then path.
func ListRecentFilePaths(ctx context.Context, conn *sqlx.DB, taskID string, limit int) ([]string, error) {
	var rows []struct {
		Path string `db:"path"`
	}
	query := `SELECT path FROM files WHERE task_id = ? GROUP BY path ORDER BY MAX(updated_at) DESC, path ASC`
	args := []any{taskID}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	if err := conn.SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(rows))
	for _, r := range rows {
		paths = append(paths, r.Path)
	}
	return paths, nil
}

// CountFilesForTask returns the number of distinct paths touched for taskID.
func CountFilesForTask(ctx context.Context, conn *sqlx.DB, taskID string) (int, error) {
	var n int
	err := conn.GetContext(ctx, &n, `SELECT COUNT(DISTINCT path) FROM files WHERE task_id = ?`, taskID)
	return n, err
}
