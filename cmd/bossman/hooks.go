package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/procdexeh/bossman/internal/db"
)

const (
	sessionStartScript = "#!/bin/sh\nexec bossman prime --hook-json\n"
	postToolScript     = "#!/bin/sh\nexec bossman hook post-tool\n"
	stopScript         = "#!/bin/sh\nexec bossman hook stop\n"

	postToolMatcher = "Edit|Write|MultiEdit|NotebookEdit|Bash"

	hookStopBlockPrefix = "hook:stop-block"
	hookStopMaxBlocks   = 2
	hookMaxFilesPerCall = 10
)

// hookPayload is the stdin JSON passed by Claude Code to hook commands. Only
// fields relevant to bossman hooks are decoded; unknown fields are ignored.
type hookPayload struct {
	SessionID            string `json:"session_id"`
	Cwd                  string `json:"cwd"`
	HookEventName        string `json:"hook_event_name"`
	StopHookActive       bool   `json:"stop_hook_active"`
	LastAssistantMessage string `json:"last_assistant_message"`
	ToolName             string `json:"tool_name"`
	ToolInput            struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
		Command      string `json:"command"`
	} `json:"tool_input"`
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
}

type stopBlockOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func (a *app) cmdHook(args []string) error {
	if len(args) == 0 {
		return errors.New("hook requires an event: post-tool or stop")
	}
	switch args[0] {
	case "post-tool":
		return hookPostTool(os.Stdin, os.Stdout)
	case "stop":
		return hookStop(os.Stdin, os.Stdout)
	case "session-start":
		return a.cmdPrime([]string{"--hook-json"})
	default:
		return fmt.Errorf("unknown hook event %q", args[0])
	}
}

func readHookPayload(r io.Reader) (hookPayload, bool) {
	data, err := io.ReadAll(r)
	if err != nil {
		return hookPayload{}, false
	}
	if strings.TrimSpace(string(data)) == "" {
		return hookPayload{}, false
	}
	var p hookPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return hookPayload{}, false
	}
	return p, true
}

func hookBaseDir(payloadCwd string) string {
	if cwd := strings.TrimSpace(payloadCwd); cwd != "" {
		if info, err := os.Stat(cwd); err == nil && info.IsDir() {
			if abs, err := filepath.Abs(cwd); err == nil {
				return abs
			}
			return filepath.Clean(cwd)
		}
	}
	return cwdOrDot()
}

// existingHookDBPath resolves the project DB relative to baseDir and only
// returns it when the file already exists, so hooks never create a .bossman
// directory in projects that do not use bossman.
func existingHookDBPath(baseDir string) (string, bool) {
	path := projectDBPathFor(baseDir)
	if strings.TrimSpace(path) == "" {
		return "", false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", false
	}
	return path, true
}

func hookOwnerCandidates(values ...string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// hookActiveTasksPool returns the candidate pool of in_progress tasks for hook
// attribution: tasks owned by the highest-priority matching owner candidate,
// falling back to all in_progress tasks when none match by owner.
func hookActiveTasksPool(ctx context.Context, conn *sqlx.DB, payload hookPayload) ([]db.Task, error) {
	for _, owner := range hookOwnerCandidates(payload.AgentID, envAgent(), payload.SessionID, "default") {
		tasks, err := db.InProgressByOwner(ctx, conn, owner)
		if err != nil {
			return nil, err
		}
		if len(tasks) > 0 {
			return tasks, nil
		}
	}
	return db.ListInProgress(ctx, conn)
}

// pickHookTaskForFile attributes a touched file conservatively: explicit path
// (or unique basename) mention in a task's body/title wins even when other
// tasks are also in_progress; otherwise only attach when the pool is unambiguous
// (exactly one task). Never guess across multiple active claims.
func pickHookTaskForFile(pool []db.Task, normRel string) *db.Task {
	bestScore := 0
	bestIdx := -1
	tie := false
	base := filepath.Base(normRel)
	for idx := range pool {
		text := pool[idx].Body + "\n" + pool[idx].Title
		score := 0
		if strings.Contains(text, normRel) {
			score += 2
		}
		if base != normRel && strings.Contains(text, base) {
			score += 1
		}
		if score > bestScore {
			bestScore = score
			bestIdx = idx
			tie = false
		} else if score == bestScore && score > 0 {
			tie = true
		}
	}
	if bestScore > 0 && !tie && bestIdx >= 0 {
		return &pool[bestIdx]
	}
	if len(pool) == 1 {
		return &pool[0]
	}
	return nil
}

// hookPostTool records file touches from PostToolUse payloads. It is strictly
// fail-open: malformed input, unknown tools, missing DBs, and DB errors all
// exit silently with code 0 so hooks never disrupt user sessions.
func hookPostTool(stdin io.Reader, stdout io.Writer) error {
	payload, ok := readHookPayload(stdin)
	if !ok {
		return nil
	}
	action := strings.ToLower(strings.TrimSpace(payload.ToolName))
	var rawPaths []string
	switch payload.ToolName {
	case "Edit", "Write", "MultiEdit":
		rawPaths = []string{payload.ToolInput.FilePath}
	case "NotebookEdit":
		np := payload.ToolInput.NotebookPath
		if np == "" {
			np = payload.ToolInput.FilePath
		}
		rawPaths = []string{np}
	case "Bash":
		action = "bash"
		rawPaths = extractBashWrittenPaths(payload.ToolInput.Command)
	default:
		return nil
	}
	hasRaw := false
	for _, p := range rawPaths {
		if strings.TrimSpace(p) != "" {
			hasRaw = true
			break
		}
	}
	if !hasRaw {
		return nil
	}

	baseDir := hookBaseDir(payload.Cwd)
	dbPath, ok := existingHookDBPath(baseDir)
	if !ok {
		return nil
	}
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		return nil
	}
	defer conn.Close()
	pool, err := hookActiveTasksPool(ctx, conn, payload)
	if err != nil || len(pool) == 0 {
		return nil
	}
	repoRoot := repoRootFor(baseDir)
	seen := map[string]bool{}
	recorded := 0
	for _, raw := range rawPaths {
		if recorded >= hookMaxFilesPerCall {
			break
		}
		norm, ok := normalizeHookPath(raw, baseDir, repoRoot)
		if !ok || seen[norm] {
			continue
		}
		seen[norm] = true
		task := pickHookTaskForFile(pool, norm)
		if task == nil {
			continue
		}
		if err := db.RecordFileTouch(ctx, conn, task.ID, norm, task.Owner, action); err != nil {
			return nil
		}
		recorded++
	}
	return nil
}

// hookStop blocks a session or subagent stop while the agent still holds
// unclosed in_progress claims, up to hookStopMaxBlocks per task. It is
// fail-open on malformed input, missing DBs, and DB errors.
func hookStop(stdin io.Reader, stdout io.Writer) error {
	payload, ok := readHookPayload(stdin)
	if !ok {
		return nil
	}
	baseDir := hookBaseDir(payload.Cwd)
	dbPath, ok := existingHookDBPath(baseDir)
	if !ok {
		return nil
	}
	ctx := context.Background()
	conn, err := db.Open(dbPath)
	if err != nil {
		return nil
	}
	defer conn.Close()

	tasks := hookStopTasks(ctx, conn, payload)
	if len(tasks) == 0 {
		return nil
	}
	var toBlock []db.Task
	var notes []db.TaskNote
	for _, t := range tasks {
		n, err := db.CountTaskNotesWithPrefix(ctx, conn, t.ID, hookStopBlockPrefix)
		if err != nil {
			return nil
		}
		if n >= hookStopMaxBlocks {
			continue
		}
		toBlock = append(toBlock, t)
		notes = append(notes, db.TaskNote{
			TaskID:  t.ID,
			Agent:   t.Owner,
			Payload: hookStopBlockPrefix + " agent=" + t.Owner,
		})
	}
	if len(toBlock) == 0 {
		return nil
	}
	if err := db.AddTaskNotes(ctx, conn, notes); err != nil {
		return nil
	}
	items := make([]string, len(toBlock))
	for i, t := range toBlock {
		items[i] = fmt.Sprintf("%s (%s)", t.ID, singleLine(t.Title))
	}
	reason := fmt.Sprintf("You still hold unclosed bossman task(s): %s. "+
		"Close each with `bossman done <id> --result \"...\" --verify \"<test cmd>\"` "+
		"(or `bossman done` without --verify if no test command), `bossman fail <id> --reason \"...\"`, "+
		"or `bossman release <id>` before finishing. Do not leave open claims unclosed.",
		strings.Join(items, ", "))
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(stopBlockOutput{Decision: "block", Reason: reason})
	return nil
}

// hookStopTasks selects the in_progress tasks relevant to a stop hook. Ordered
// by priority: payload agent_id (subagent on SubagentStop) first, then BOSSMAN_AGENT
// env, session_id, and "default" — matching hookActiveTask's owner priority.
func hookStopTasks(ctx context.Context, conn *sqlx.DB, payload hookPayload) []db.Task {
	candidates := hookOwnerCandidates(payload.AgentID, envAgent(), payload.SessionID, "default")
	for _, owner := range candidates {
		tasks, err := db.InProgressByOwner(ctx, conn, owner)
		if err != nil {
			return nil
		}
		if len(tasks) > 0 {
			return tasks
		}
	}
	return nil
}

var (
	reHeredoc        = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z0-9_]+)['"]?`)
	reStripStderr    = regexp.MustCompile(`2>\s*/dev/null|2>&1`)
	reRedirectTarget = regexp.MustCompile(`>{1,2}\s*(?:"([^"]+)"|'([^']+)'|([^\s;&|<>()]+))`)
	reTeeTarget      = regexp.MustCompile(`(?:^|[\s|;&])tee\s+([^|;&\n]+)`)
	reBashWriteInd   = regexp.MustCompile(`>|\btee\b|write_text\s*\(|\bsed\s+(?:-[^\s]*i|--in-place)|(?:^|[\s;|&])(?:cp|mv)\s`)
	rePathToken      = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])([A-Za-z0-9_./-]+\.(?:go|py|ts|tsx|js|json|md|sh|sql|yaml|yml|toml|txt|c|h|rs))`)
)

// stripHeredocBodies removes heredoc payload lines so content inside a
// heredoc does not look like written file paths.
func stripHeredocBodies(command string) string {
	lines := strings.Split(command, "\n")
	out := make([]string, 0, len(lines))
	delim := ""
	for _, line := range lines {
		if delim != "" {
			if strings.TrimSpace(line) == delim {
				delim = ""
			}
			continue
		}
		out = append(out, line)
		if m := reHeredoc.FindStringSubmatch(line); m != nil {
			delim = m[1]
		}
	}
	return strings.Join(out, "\n")
}

func isIgnoredBashPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" || p == "-" {
		return true
	}
	if p == "/dev/null" || strings.HasPrefix(p, "/dev/") || strings.HasPrefix(p, "&") {
		return true
	}
	if strings.Contains(p, "://") || strings.HasPrefix(p, "http:") || strings.HasPrefix(p, "https:") {
		return true
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		return true
	}
	return false
}

// extractBashWrittenPaths conservatively extracts candidate file paths written
// by a Bash command: redirect targets, tee targets, and extension-bearing
// tokens appearing in commands with a write indicator.
func extractBashWrittenPaths(command string) []string {
	cmd := stripHeredocBodies(command)
	cmd = reStripStderr.ReplaceAllString(cmd, " ")
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	if !reBashWriteInd.MatchString(cmd) {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		raw = strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `"'`))
		if isIgnoredBashPath(raw) || seen[raw] {
			return
		}
		seen[raw] = true
		out = append(out, raw)
	}
	for _, m := range reRedirectTarget.FindAllStringSubmatch(cmd, -1) {
		for _, g := range m[1:] {
			if g != "" {
				add(g)
				break
			}
		}
	}
	for _, m := range reTeeTarget.FindAllStringSubmatch(cmd, -1) {
		for _, field := range strings.Fields(m[1]) {
			field = strings.Trim(field, `"'`)
			if field == "" || strings.HasPrefix(field, "-") {
				continue
			}
			add(field)
		}
	}
	for _, m := range rePathToken.FindAllStringSubmatch(cmd, -1) {
		if m[1] != "" {
			add(m[1])
		}
	}
	return out
}

// normalizeHookPath resolves raw against baseDir/repoRoot and returns a clean
// relative slash path when inside either tree. When insideOnly is true,
// absolute paths outside the project (such as /tmp scratch files) are skipped.
func normalizeHookPath(raw, baseDir, repoRoot string) (string, bool) {
	raw = strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `"'`))
	if raw == "" || raw == "." || raw == ".." || isIgnoredBashPath(raw) {
		return "", false
	}
	var abs string
	if filepath.IsAbs(raw) {
		abs = filepath.Clean(raw)
	} else {
		abs = filepath.Clean(filepath.Join(baseDir, raw))
	}
	bases := []string{baseDir}
	if repoRoot != "" && repoRoot != baseDir {
		bases = append(bases, repoRoot)
	}
	for _, base := range bases {
		if base == "" {
			continue
		}
		rel, err := filepath.Rel(base, abs)
		if err != nil || !isInsideRel(rel) {
			continue
		}
		rel = filepath.ToSlash(rel)
		if isBossmanInternalPath(rel) {
			return "", false
		}
		return rel, true
	}
	return "", false
}

func isInsideRel(rel string) bool {
	if rel == "" || rel == "." || rel == ".." {
		return false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func isBossmanInternalPath(rel string) bool {
	return rel == ".bossman" || strings.HasPrefix(rel, ".bossman/") ||
		strings.Contains(rel, "/.bossman/") || strings.HasSuffix(rel, "/.bossman")
}

func hookScriptPath(projectDir, name string) string {
	return filepath.Join(projectDir, ".bossman", name)
}

func hookGroup(matcher, command string) map[string]any {
	g := map[string]any{
		"hooks": []any{
			map[string]any{"type": "command", "command": command},
		},
	}
	if matcher != "" {
		g["matcher"] = matcher
	}
	return g
}

// hooksConfig builds the Claude Code hooks definition for projectDir using
// absolute script paths under .bossman/.
func hooksConfig(projectDir string) (map[string]any, error) {
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	sessionStartCmd := hookScriptPath(abs, "session-start.sh")
	postToolCmd := hookScriptPath(abs, "post-tool.sh")
	stopCmd := hookScriptPath(abs, "stop.sh")
	return map[string]any{
		"SessionStart": []any{hookGroup("", sessionStartCmd)},
		"PostToolUse":  []any{hookGroup(postToolMatcher, postToolCmd)},
		"Stop":         []any{hookGroup("", stopCmd)},
		"SubagentStop": []any{hookGroup("", stopCmd)},
	}, nil
}

// mergeClaudeHooks idempotently merges bossman's hook groups into an existing
// (or new) .claude/settings.json, preserving all other keys and hook groups.
func mergeClaudeHooks(settingsPath string, hooksDef map[string]any) (bool, error) {
	root := map[string]any{}
	data, err := os.ReadFile(settingsPath)
	if err == nil {
		if strings.TrimSpace(string(data)) != "" {
			if err := json.Unmarshal(data, &root); err != nil {
				return false, fmt.Errorf("parse %s: %w", settingsPath, err)
			}
		}
		if root == nil {
			root = map[string]any{}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	var settingsHooks map[string]any
	if raw, ok := root["hooks"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return false, fmt.Errorf("%s: \"hooks\" must be a JSON object", settingsPath)
		}
		settingsHooks = m
	} else {
		settingsHooks = map[string]any{}
	}

	updated := false
	events := []string{"SessionStart", "PostToolUse", "Stop", "SubagentStop"}
	for _, event := range events {
		defRaw, ok := hooksDef[event]
		if !ok {
			continue
		}
		defGroups, ok := defRaw.([]any)
		if !ok {
			continue
		}
		var existing []any
		if raw, ok := settingsHooks[event]; ok && raw != nil {
			arr, ok := raw.([]any)
			if !ok {
				return false, fmt.Errorf("%s: hooks.%s must be a JSON array", settingsPath, event)
			}
			existing = arr
		}
		if existing == nil {
			existing = []any{}
		}
		for _, dg := range defGroups {
			group, ok := dg.(map[string]any)
			if !ok {
				continue
			}
			cmd, scriptName := hookGroupCommand(group)
			if cmd == "" {
				continue
			}
			if hasBossmanHook(existing, cmd, scriptName) {
				continue
			}
			existing = append(existing, group)
			updated = true
		}
		settingsHooks[event] = existing
	}
	root["hooks"] = settingsHooks

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	out = append(out, '\n')
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(settingsPath, out, 0o644); err != nil {
		return false, err
	}
	return updated, nil
}

func hookGroupCommand(group map[string]any) (cmd, scriptName string) {
	hooksRaw, ok := group["hooks"].([]any)
	if !ok || len(hooksRaw) == 0 {
		return "", ""
	}
	hm, ok := hooksRaw[0].(map[string]any)
	if !ok {
		return "", ""
	}
	c, _ := hm["command"].(string)
	if c == "" {
		return "", ""
	}
	return c, filepath.Base(c)
}

func hasBossmanHook(groups []any, cmd, scriptName string) bool {
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		hooksRaw, ok := gm["hooks"].([]any)
		if !ok {
			continue
		}
		for _, h := range hooksRaw {
			hm, ok := h.(map[string]any)
			if !ok {
				continue
			}
			c, ok := hm["command"].(string)
			if !ok {
				continue
			}
			if c == cmd {
				return true
			}
			if scriptName != "" {
				norm := filepath.ToSlash(c)
				if strings.Contains(norm, "/.bossman/"+scriptName) {
					return true
				}
			}
		}
	}
	return false
}
