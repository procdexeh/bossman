package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
)

type Memory struct {
	ID           string     `db:"id" json:"id"`
	Scope        string     `db:"scope" json:"scope"`
	Kind         string     `db:"kind" json:"kind"`
	Content      string     `db:"content" json:"content"`
	Source       string     `db:"source" json:"source"`
	ContentHash  string     `db:"content_hash" json:"content_hash"`
	Tags         StringList `db:"tags" json:"tags"`
	SupersededBy *string    `db:"superseded_by" json:"superseded_by"`
	CreatedAt    string     `db:"created_at" json:"created_at"`
	LastUsedAt   *string    `db:"last_used_at" json:"last_used_at"`
}

type Remembered struct {
	Memory
	Created bool `json:"created"`
}

type RememberInput struct {
	Content    string
	Kind       string
	Scope      string
	Source     string
	Tags       []string
	Supersedes string
}

func hashContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// Remember stores a memory, deduping by sha256(content). On duplicate it
// returns the existing row with Created=false and does not add an FTS row.
func Remember(ctx context.Context, conn *sqlx.DB, in RememberInput) (Remembered, error) {
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return Remembered{}, err
	}
	defer tx.Rollback()
	res, err := rememberQ(ctx, tx, in)
	if err != nil {
		return Remembered{}, err
	}
	if err := tx.Commit(); err != nil {
		return Remembered{}, err
	}
	return res, nil
}

func rememberQ(ctx context.Context, q dbtx, in RememberInput) (Remembered, error) {
	content := in.Content
	if strings.TrimSpace(content) == "" {
		return Remembered{}, errors.New("memory content is required")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" {
		kind = "fact"
	}
	if !validMemoryKinds[kind] {
		return Remembered{}, fmt.Errorf("invalid memory kind %q", kind)
	}
	scope := strings.TrimSpace(in.Scope)
	if scope == "" {
		scope = "project"
	}
	if !validMemoryScopes[scope] {
		return Remembered{}, fmt.Errorf("invalid memory scope %q", scope)
	}
	tags := StringList{}
	seenTags := map[string]bool{}
	for _, t := range in.Tags {
		t = strings.TrimSpace(t)
		if t == "" || seenTags[t] {
			continue
		}
		seenTags[t] = true
		tags = append(tags, t)
	}

	hash := hashContent(content)
	now := Now()
	supersedes := strings.TrimSpace(in.Supersedes)

	// Existing memory with the same content hash: return it, bump last_used_at,
	// and still apply supersedes if requested.
	var existing Memory
	err := q.GetContext(ctx, &existing, `SELECT * FROM memories WHERE content_hash = ?`, hash)
	if err == nil {
		if _, err := q.ExecContext(ctx, `UPDATE memories SET last_used_at = ? WHERE id = ?`, now, existing.ID); err != nil {
			return Remembered{}, err
		}
		existing.LastUsedAt = &now
		if supersedes != "" {
			changed, err := applySupersedesQ(ctx, q, supersedes, existing.ID)
			if err != nil {
				return Remembered{}, err
			}
			if changed {
				existing.SupersededBy = nil
			}
		}
		return Remembered{Memory: existing, Created: false}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Remembered{}, err
	}

	// Validate the supersede target before inserting.
	if supersedes != "" {
		if _, err := resolveMemoryQ(ctx, q, supersedes); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Remembered{}, fmt.Errorf("memory to supersede not found: %s: %w", supersedes, sql.ErrNoRows)
			}
			return Remembered{}, err
		}
	}

	id := newMemoryID()
	_, err = q.ExecContext(ctx, `
INSERT INTO memories (id, scope, kind, content, source, content_hash, tags, created_at, last_used_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, scope, kind, content, in.Source, hash, encodeStringList(tags), now, now)
	if err != nil {
		// Handle a concurrent/duplicate content hash insertion defensively.
		var dup Memory
		if e := q.GetContext(ctx, &dup, `SELECT * FROM memories WHERE content_hash = ?`, hash); e == nil {
			if _, uerr := q.ExecContext(ctx, `UPDATE memories SET last_used_at = ? WHERE id = ?`, now, dup.ID); uerr != nil {
				return Remembered{}, uerr
			}
			dup.LastUsedAt = &now
			if supersedes != "" {
				changed, serr := applySupersedesQ(ctx, q, supersedes, dup.ID)
				if serr != nil {
					return Remembered{}, serr
				}
				if changed {
					dup.SupersededBy = nil
				}
			}
			return Remembered{Memory: dup, Created: false}, nil
		}
		return Remembered{}, fmt.Errorf("insert memory: %w", err)
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO memories_fts (content, tags, source, id) VALUES (?, ?, ?, ?)`,
		content, tagsFTSText(encodeStringList(tags)), in.Source, id); err != nil {
		return Remembered{}, fmt.Errorf("index memory: %w", err)
	}
	if supersedes != "" {
		if _, err := applySupersedesQ(ctx, q, supersedes, id); err != nil {
			return Remembered{}, err
		}
	}

	return Remembered{
		Memory: Memory{
			ID:          id,
			Scope:       scope,
			Kind:        kind,
			Content:     content,
			Source:      in.Source,
			ContentHash: hash,
			Tags:        tags,
			CreatedAt:   now,
			LastUsedAt:  &now,
		},
		Created: true,
	}, nil
}

func resolveMemoryQ(ctx context.Context, q dbtx, ref string) (*Memory, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, sql.ErrNoRows
	}
	var m Memory
	err := q.GetContext(ctx, &m, `SELECT * FROM memories WHERE id = ?`, ref)
	if err == nil {
		return &m, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var matches []Memory
	pattern := escapeLike(ref) + "%"
	if err := q.SelectContext(ctx, &matches,
		`SELECT * FROM memories WHERE id LIKE ? ESCAPE '\' ORDER BY id LIMIT 2`, pattern); err != nil {
		return nil, err
	}
	switch len(matches) {
	case 0:
		return nil, sql.ErrNoRows
	case 1:
		return &matches[0], nil
	default:
		return nil, fmt.Errorf("ambiguous memory id prefix %q", ref)
	}
}

// applySupersedesQ marks targetRef as superseded by memID and clears
// memID's own superseded_by so a previously hidden memory becomes active
// again. If targetRef resolves to memID it is a no-op (avoids a self-loop).
func applySupersedesQ(ctx context.Context, q dbtx, targetRef, memID string) (bool, error) {
	target, err := resolveMemoryQ(ctx, q, targetRef)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("memory to supersede not found: %s: %w", targetRef, sql.ErrNoRows)
		}
		return false, err
	}
	if target.ID == memID {
		return false, nil
	}
	if _, err := q.ExecContext(ctx, `UPDATE memories SET superseded_by = ? WHERE id = ?`, memID, target.ID); err != nil {
		return false, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE memories SET superseded_by = NULL WHERE id = ?`, memID); err != nil {
		return false, err
	}
	return true, nil
}

type RecallOpts struct {
	Query string
	Limit int
	Kind  string
	Tag   string
	All   bool
}

type RecallResult struct {
	ID      string     `db:"id" json:"id"`
	Kind    string     `db:"kind" json:"kind"`
	Source  string     `db:"source" json:"source"`
	Tags    StringList `db:"tags" json:"tags"`
	Snippet string     `db:"snippet" json:"snippet"`
	Content string     `db:"content" json:"content"`
	Rank    float64    `db:"rank" json:"rank"`
}

// tagsFTSText normalizes the JSON tags array stored on a memory into plain
// space-separated text for the FTS tags column. Invalid JSON falls back to the
// raw input so indexing never fails on legacy rows.
func tagsFTSText(tagsJSON string) string {
	var tags []string
	if err := json.Unmarshal([]byte(tagsJSON), &tags); err != nil {
		return tagsJSON
	}
	parts := make([]string, 0, len(tags))
	for _, tag := range tags {
		if tag = strings.TrimSpace(tag); tag != "" {
			parts = append(parts, tag)
		}
	}
	return strings.Join(parts, " ")
}

var contextRecallStopwords = map[string]bool{
	"that": true, "this": true, "with": true, "from": true, "must": true,
	"only": true, "into": true, "test": true, "file": true, "run": true,
	"when": true, "then": true, "than": true, "have": true, "will": true,
	"should": true, "would": true, "could": true, "about": true, "over": true,
	"after": true, "before": true, "under": true, "where": true, "which": true,
	"while": true, "their": true, "there": true, "these": true, "those": true,
	"been": true, "were": true, "what": true, "just": true, "some": true,
	"more": true, "most": true, "such": true, "make": true, "made": true,
	"does": true, "done": true, "each": true, "also": true, "them": true,
	"they": true, "used": true, "using": true, "onto": true, "upon": true,
}

func hasAlnum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func splitContextTokens(text string) []string {
	var tokens []string
	var b strings.Builder
	flush := func() {
		if b.Len() == 0 {
			return
		}
		tok := strings.Trim(b.String(), ".-/")
		b.Reset()
		if tok != "" && hasAlnum(tok) {
			tokens = append(tokens, tok)
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '/' || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func isCamelToken(tok string) bool {
	if strings.ContainsAny(tok, "/._-") {
		return false
	}
	hasLower := false
	hasInnerUpper := false
	for i, r := range []rune(tok) {
		if unicode.IsLower(r) {
			hasLower = true
		}
		if i > 0 && unicode.IsUpper(r) {
			hasInnerUpper = true
		}
	}
	return hasLower && hasInnerUpper
}

func splitCamelWords(tok string) []string {
	runes := []rune(tok)
	var words []string
	start := 0
	for i := 1; i < len(runes); i++ {
		prev, cur := runes[i-1], runes[i]
		nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
		if unicode.IsUpper(cur) && (unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower)) {
			if i > start {
				words = append(words, string(runes[start:i]))
			}
			start = i
		}
	}
	if start < len(runes) {
		words = append(words, string(runes[start:]))
	}
	return words
}

// contextRecallQuery extracts high-signal search terms from a task title and
// body: file paths and .go filenames (plus basename/stem), snake_case and
// kebab-case identifiers (plus subwords), CamelCase identifiers (plus split
// words), then generic words of length >= 4 minus common stopwords. Terms are
// deduped case-insensitively and capped at 12, preserving priority order.
func contextRecallQuery(text string) string {
	var paths, snake, camel, generic []string
	addTerm := func(dst *[]string, term string) {
		if term != "" && hasAlnum(term) {
			*dst = append(*dst, term)
		}
	}
	shortEnoughSubword := func(s string) bool {
		return len([]rune(s)) >= 3 && !contextRecallStopwords[strings.ToLower(s)]
	}

	for _, tok := range splitContextTokens(text) {
		lower := strings.ToLower(tok)
		switch {
		case strings.Contains(tok, "/") || strings.HasSuffix(lower, ".go"):
			addTerm(&paths, tok)
			if strings.HasSuffix(lower, ".go") {
				base := tok
				if i := strings.LastIndex(base, "/"); i >= 0 {
					base = base[i+1:]
				}
				addTerm(&paths, base)
				if len(base) > 3 {
					addTerm(&paths, base[:len(base)-3])
				}
			}
		case strings.ContainsAny(tok, "_-"):
			addTerm(&snake, tok)
			for _, part := range strings.FieldsFunc(tok, func(r rune) bool { return r == '_' || r == '-' }) {
				if shortEnoughSubword(part) {
					addTerm(&snake, part)
				}
			}
		case isCamelToken(tok):
			if len(tok) <= 24 {
				addTerm(&camel, tok)
			}
			for _, part := range splitCamelWords(tok) {
				if shortEnoughSubword(part) {
					addTerm(&camel, part)
				}
			}
		default:
			if len([]rune(tok)) >= 4 && !contextRecallStopwords[lower] {
				addTerm(&generic, tok)
			}
		}
	}

	const maxTerms = 12
	terms := make([]string, 0, maxTerms)
	seen := map[string]bool{}
	for _, bucket := range [][]string{paths, snake, camel, generic} {
		for _, term := range bucket {
			if len(terms) >= maxTerms {
				return strings.Join(terms, " ")
			}
			key := strings.ToLower(term)
			if seen[key] {
				continue
			}
			seen[key] = true
			terms = append(terms, term)
		}
	}
	return strings.Join(terms, " ")
}

// SanitizeFTSQuery turns arbitrary user input into a safe FTS5 MATCH
// expression: each whitespace token is stripped of quotes, skipped if it has
// no letters/digits, double-quoted literally, and joined with OR.
func SanitizeFTSQuery(query string) string {
	fields := strings.Fields(query)
	tokens := make([]string, 0, len(fields))
	seen := map[string]bool{}
	for _, f := range fields {
		tok := strings.TrimSpace(strings.ReplaceAll(f, `"`, ""))
		if tok == "" {
			continue
		}
		hasAlnum := false
		for _, r := range tok {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasAlnum = true
				break
			}
		}
		if !hasAlnum {
			continue
		}
		key := strings.ToLower(tok)
		if seen[key] {
			continue
		}
		seen[key] = true
		// Strip embedded quotes already done; keep quoting defensive.
		escaped := strings.ReplaceAll(tok, `"`, `""`)
		tokens = append(tokens, `"`+escaped+`"`)
	}
	return strings.Join(tokens, " OR ")
}

// Recall performs an FTS5 BM25 search over non-superseded memories and returns
// snippets. It never fails with an FTS syntax error on arbitrary input. When
// opts.All is true or the query is empty/whitespace, it runs in list mode:
// up to opts.Limit (default 50) non-superseded memories ordered by created_at
// DESC, with full content in both snippet and content.
func Recall(ctx context.Context, conn *sqlx.DB, opts RecallOpts) ([]RecallResult, error) {
	if opts.All || strings.TrimSpace(opts.Query) == "" {
		return recallList(ctx, conn, opts)
	}
	ftsQuery := SanitizeFTSQuery(opts.Query)
	if ftsQuery == "" {
		return []RecallResult{}, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 5
	}
	query := `
SELECT memories_fts.id AS id, m.kind AS kind, m.source AS source, m.tags AS tags,
       m.content AS content,
       snippet(memories_fts, 0, '[', ']', '…', 12) AS snippet,
       bm25(memories_fts, 1.0, 5.0, 2.0, 0.0) AS rank
FROM memories_fts
JOIN memories m ON m.id = memories_fts.id
WHERE memories_fts MATCH ? AND m.superseded_by IS NULL`
	args := []any{ftsQuery}
	if kind := strings.TrimSpace(opts.Kind); kind != "" {
		if !validMemoryKinds[kind] {
			return nil, fmt.Errorf("invalid memory kind %q", kind)
		}
		query += ` AND m.kind = ?`
		args = append(args, kind)
	}
	if tag := strings.TrimSpace(opts.Tag); tag != "" {
		query += ` AND m.tags LIKE ? ESCAPE '\'`
		args = append(args, `%"`+escapeLike(tag)+`"%`)
	}
	query += ` ORDER BY rank LIMIT ?`
	args = append(args, limit)

	results := []RecallResult{}
	if err := conn.SelectContext(ctx, &results, query, args...); err != nil {
		return nil, fmt.Errorf("recall: %w", err)
	}

	// Best-effort bump of last_used_at.
	if len(results) > 0 {
		now := Now()
		for _, r := range results {
			_, _ = conn.ExecContext(ctx, `UPDATE memories SET last_used_at = ? WHERE id = ?`, now, r.ID)
		}
	}
	return results, nil
}

func recallList(ctx context.Context, conn *sqlx.DB, opts RecallOpts) ([]RecallResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	query := `
SELECT id, kind, source, tags, content, content AS snippet, 0 AS rank
FROM memories
WHERE superseded_by IS NULL`
	args := []any{}
	if kind := strings.TrimSpace(opts.Kind); kind != "" {
		if !validMemoryKinds[kind] {
			return nil, fmt.Errorf("invalid memory kind %q", kind)
		}
		query += ` AND kind = ?`
		args = append(args, kind)
	}
	if tag := strings.TrimSpace(opts.Tag); tag != "" {
		query += ` AND tags LIKE ? ESCAPE '\'`
		args = append(args, `%"`+escapeLike(tag)+`"%`)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	results := []RecallResult{}
	if err := conn.SelectContext(ctx, &results, query, args...); err != nil {
		return nil, fmt.Errorf("recall: %w", err)
	}
	return results, nil
}

type SearchResult struct {
	Tasks    []Task         `json:"tasks"`
	Memories []RecallResult `json:"memories"`
}

// Search matches tasks by tokenized LIKE over title/body (every whitespace
// token must match either title or body) and memories by FTS5 recall.
func Search(ctx context.Context, conn *sqlx.DB, query string, limit int) (*SearchResult, error) {
	if limit <= 0 {
		limit = 10
	}
	res := &SearchResult{Tasks: []Task{}, Memories: []RecallResult{}}
	tokens := strings.Fields(query)
	if len(tokens) == 0 {
		return res, nil
	}

	sqlQuery := `SELECT * FROM tasks WHERE 1=1`
	args := make([]any, 0, len(tokens)*2+1)
	for _, tok := range tokens {
		sqlQuery += ` AND (title LIKE ? ESCAPE '\' OR body LIKE ? ESCAPE '\')`
		pattern := "%" + escapeLike(tok) + "%"
		args = append(args, pattern, pattern)
	}
	sqlQuery += ` ORDER BY priority ASC, created_at ASC LIMIT ?`
	args = append(args, limit)

	tasks := []Task{}
	if err := conn.SelectContext(ctx, &tasks, sqlQuery, args...); err != nil {
		return nil, err
	}
	markStale(tasks, time.Now().UTC())
	res.Tasks = tasks
	mems, err := Recall(ctx, conn, RecallOpts{Query: query, Limit: limit})
	if err != nil {
		return nil, err
	}
	res.Memories = mems
	return res, nil
}
