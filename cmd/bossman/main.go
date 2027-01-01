package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/procdexeh/bossman/internal/db"
	"github.com/procdexeh/bossman/internal/skill"
)

const agentsLine = "Track work and project knowledge with `bossman`; run `bossman prime` at session start."

const (
	defaultListLimit     = 50
	nextReadyLimit       = 5
	compactBriefMaxChars = 1400
)

type app struct {
	json bool
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "bossman: %v\n", err)
		os.Exit(1)
	}
}

func run(argv []string) error {
	args, jsonMode := stripJSONFlag(argv)
	a := &app{json: jsonMode}
	if len(args) == 0 {
		printUsage(os.Stderr)
		return errors.New("missing command")
	}
	cmd := args[0]
	rest := args[1:]
	switch cmd {
	case "init":
		return a.cmdInit(rest)
	case "prime":
		return a.cmdPrime(rest)
	case "add":
		return a.cmdAdd(rest)
	case "list":
		return a.cmdList(rest)
	case "show":
		return a.cmdShow(rest)
	case "ready":
		return a.cmdReady(rest)
	case "next":
		return a.cmdNext(rest)
	case "start":
		return a.cmdStart(rest)
	case "release":
		return a.cmdRelease(rest)
	case "note":
		return a.cmdNote(rest)
	case "done":
		return a.cmdDone(rest)
	case "fail":
		return a.cmdFail(rest)
	case "block":
		return a.cmdBlock(rest)
	case "unblock":
		return a.cmdUnblock(rest)
	case "link":
		return a.cmdLink(rest)
	case "remember":
		return a.cmdRemember(rest)
	case "recall":
		return a.cmdRecall(rest)
	case "search":
		return a.cmdSearch(rest)
	case "status":
		return a.cmdStatus(rest)
	case "export":
		return a.cmdExport(rest)
	case "import":
		return a.cmdImport(rest)
	case "hook":
		return a.cmdHook(rest)
	case "help", "-h", "--help":
		printUsage(os.Stdout)
		return nil
	default:
		printUsage(os.Stderr)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: bossman <command> [flags] [args]

Commands:
  init        create .bossman/, database, skill install, AGENTS.md pointer, hook scripts + Claude Code/Pi hooks (--no-hooks)
  prime       one-call session start (counts, active tasks, ready tasks, memories, hint)
  add         create a task
  list        list tasks (--limit default 50, --all, --full)
  show        show a task with blockers, children, and recent events
  ready       list unblocked open tasks (--limit default 50, --all, --full)
  next        best next task (own active task, else first ready)
  start       atomically claim a task and print context (--lease, --agent, --force)
  release     return an in_progress task to the open pool (--agent)
  note        add a progress note; prints one-line ack (extends lease while in_progress)
  done        mark a task done and return next_ready (--result, --learn, --verify, --verify-timeout, --unverified)
  fail        mark a task failed (--reason)
  block       block task A by task B
  unblock     remove block of A by B
  link        link task A relates to task B
  remember    store a deduped memory
  recall      FTS5 search over memories (--limit, --kind, --tag, --all, --global)
  search      search tasks and memories
  status      task counts, active tasks, recent completions (--agents groups by owner)
  export      write .bossman/export/{issues,memories}.jsonl
  import      import JSONL exports and/or markdown docs
  hook        hook entry points (Claude Code hooks / Pi bridge): post-tool (file telemetry), stop (close guard)

Flag notes:
  list     --limit N (default 50; 0 = unlimited), --all (same as --limit 0), --full (include body)
  ready    --limit N (default 50; 0 = unlimited), --all (same as --limit 0), --full (include body)
  prime    --compact (deterministic brief), --hook-json (Claude Code SessionStart JSON),
           --max-memories N (default 5; 3 compact), --max-memory-chars C (default 300; 140 compact),
           --max-tokens N
  note     human output is one line: noted <task-id> (<event-id>); --json returns
           {task_id, event_id, lease_until}
  init     --no-hooks skips installing hooks (.claude/settings.json and .pi/extensions/bossman.ts)
  done     closes the task and includes up to 5 next_ready compact summaries;
           --verify "<cmd>" runs the command first (must exit 0 unless --unverified),
           --verify-timeout 2m bounds it, --unverified closes despite verify failure
  start    --lease 30m --agent <id> --force (take over an unexpired lease from a dead agent)
  release  --agent <id>
  recall   --limit N --kind k --tag t --all --global; omit the query (or pass "") for list mode
  SessionStart script: use 'bossman prime --hook-json' for Claude Code hooks
           (wraps compact brief in hookSpecificOutput.additionalContext); use
           'bossman prime --compact' for plain-text output hooks

Examples:
  bossman prime --json
  bossman prime --compact
  bossman prime --hook-json
  bossman ready --json
  bossman ready --all
  bossman list --limit 20
  bossman start <id> --agent worker-1
  bossman start <id> --force --agent replacement
  bossman recall "auth timeout" --limit 10 --json
  bossman recall --all --limit 50 --json
  bossman status --agents
  bossman list --status done --json
  bossman done bm_abc123 --verify "go test ./..." --result "all green"

All commands accept --json.
`)
}

func stripJSONFlag(args []string) ([]string, bool) {
	out := make([]string, 0, len(args))
	jsonMode := false
	afterTerminator := false
	for _, a := range args {
		if afterTerminator {
			out = append(out, a)
			continue
		}
		if a == "--" {
			afterTerminator = true
			out = append(out, a)
			continue
		}
		if a == "--json" || a == "-json" {
			jsonMode = true
			continue
		}
		out = append(out, a)
	}
	return out, jsonMode
}

// listFlag supports repeatable and comma-separated flag values.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*l = append(*l, part)
		}
	}
	return nil
}

// parseArgs parses flags registered on fs while allowing flags to appear
// anywhere among positional arguments (stdlib flag stops at the first
// positional, so we reorder).
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "--help" || a == "-h" {
			printFlagSetUsage(os.Stdout, fs)
			return nil, flag.ErrHelp
		}
		if len(a) > 1 && a[0] == '-' && a != "-" {
			name := strings.TrimLeft(a, "-")
			if idx := strings.IndexByte(name, '='); idx >= 0 {
				key := name[:idx]
				if fs.Lookup(key) == nil {
					return nil, fmt.Errorf("flag provided but not defined: %s", a)
				}
				flagArgs = append(flagArgs, a)
				continue
			}
			f := fs.Lookup(name)
			if f == nil {
				return nil, fmt.Errorf("flag provided but not defined: %s", a)
			}
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
				flagArgs = append(flagArgs, a)
				continue
			}
			if i+1 >= len(args) {
				return nil, fmt.Errorf("flag needs an argument: %s", a)
			}
			flagArgs = append(flagArgs, a, args[i+1])
			i++
			continue
		}
		pos = append(pos, a)
	}
	// Parse only the extracted flag arguments so positional values after
	// `--` (including values that look like flags) are never reinterpreted.
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	return pos, nil
}

func printFlagSetUsage(w io.Writer, fs *flag.FlagSet) {
	fmt.Fprintf(w, "Usage: bossman %s [flags] [args]\n\nFlags (global --json also supported):\n", fs.Name())
	fs.VisitAll(func(f *flag.Flag) {
		label := "  --" + f.Name
		if _, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok {
			label += " <val>"
		}
		fmt.Fprintf(w, "  %-28s %s (default %s)\n", label, f.Usage, f.DefValue)
	})
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func envAgent() string { return strings.TrimSpace(os.Getenv("BOSSMAN_AGENT")) }

func resolveAgent(flagVal string) string {
	if v := strings.TrimSpace(flagVal); v != "" {
		return v
	}
	if v := envAgent(); v != "" {
		return v
	}
	return "default"
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cwdOrDot() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return cwd
}

// repoRootFor returns the repo root derived from git's common dir so linked
// worktrees share the same ledger. Falls back to dir outside git.
func repoRootFor(dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = cwdOrDot()
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return dir
	}
	common := strings.TrimSpace(string(out))
	if common == "" {
		return dir
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	abs, err := filepath.Abs(common)
	if err != nil {
		return dir
	}
	return filepath.Dir(abs)
}

// repoRoot returns the repo root derived from git's common dir so linked
// worktrees share the same ledger. Falls back to cwd outside git.
func repoRoot() string {
	return repoRootFor(cwdOrDot())
}

func projectDBPathFor(dir string) string {
	if p := strings.TrimSpace(os.Getenv("BOSSMAN_DB")); p != "" {
		return p
	}
	return filepath.Join(repoRootFor(dir), ".bossman", "bossman.db")
}

func projectDBPath() string {
	return projectDBPathFor(cwdOrDot())
}

func globalDBPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".bossman", "global.db"), nil
}

func openStore(global bool) (*sqlx.DB, string, error) {
	var path string
	var err error
	if global {
		path, err = globalDBPath()
		if err != nil {
			return nil, "", err
		}
	} else {
		path = projectDBPath()
	}
	conn, err := db.Open(path)
	if err != nil {
		return nil, "", err
	}
	return conn, path, nil
}

func exportBaseDir() string {
	cwd := cwdOrDot()
	if strings.TrimSpace(os.Getenv("BOSSMAN_DB")) != "" {
		return cwd
	}
	return repoRoot()
}

// defaultImportPaths resolves default import sources (export JSONL, glossary,
// ADRs, plan) from the same base directory export writes to.
func defaultImportPaths() []string {
	return db.DefaultImportPathsFor(exportBaseDir())
}

func ensureLine(path, line string) (bool, error) {
	data, err := os.ReadFile(path)
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	content := string(data)
	for _, l := range strings.Split(content, "\n") {
		if strings.TrimSpace(l) == strings.TrimSpace(line) {
			return false, nil
		}
	}
	if existed && len(content) > 0 && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += line + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

const piProjectDirPlaceholder = "__BOSSMAN_PROJECT_DIR__"

// renderPiExtension embeds the project directory as a JSON string literal (a
// valid TypeScript string literal) so paths with spaces or quotes stay safe.
func renderPiExtension(projectDir string) (string, error) {
	quoted, err := json.Marshal(projectDir)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(skill.PiExtension, piProjectDirPlaceholder, string(quoted)), nil
}

func (a *app) cmdInit(args []string) error {
	fs := newFlagSet("init")
	noHooks := fs.Bool("no-hooks", false, "skip installing Claude Code hooks (.claude/settings.json) and Pi extension (.pi/extensions/bossman.ts)")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	projectDir := repoRoot()
	cwd := cwdOrDot()
	bmDir := filepath.Join(projectDir, ".bossman")
	if err := os.MkdirAll(bmDir, 0o755); err != nil {
		return err
	}

	dbPath := projectDBPath()
	conn, err := db.Open(dbPath)
	if err != nil {
		return err
	}
	_ = conn.Close()

	gitignorePath := filepath.Join(projectDir, ".gitignore")
	gitignoreUpdated, err := ensureLine(gitignorePath, ".bossman/*.db*")
	if err != nil {
		return err
	}

	skillDirs := []string{
		filepath.Join(projectDir, ".agents", "skills", "bossman"),
		filepath.Join(projectDir, ".claude", "skills", "bossman"),
	}
	var skillPaths []string
	for _, dir := range skillDirs {
		if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(skill.Content), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "references", "commands.md"), []byte(skill.CommandsRef), 0o644); err != nil {
			return err
		}
		skillPaths = append(skillPaths, filepath.Join(dir, "SKILL.md"), filepath.Join(dir, "references", "commands.md"))
	}

	agentsPath := filepath.Join(cwd, "AGENTS.md")
	agentsUpdated, err := ensureLine(agentsPath, agentsLine)
	if err != nil {
		return err
	}

	scripts := []struct {
		name    string
		content string
	}{
		{"session-start.sh", sessionStartScript},
		{"post-tool.sh", postToolScript},
		{"stop.sh", stopScript},
	}
	var scriptPaths []string
	for _, s := range scripts {
		p := filepath.Join(bmDir, s.name)
		if err := os.WriteFile(p, []byte(s.content), 0o755); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return err
		}
		scriptPaths = append(scriptPaths, p)
	}
	scriptPath := filepath.Join(bmDir, "session-start.sh")

	hooksMap, err := hooksConfig(projectDir)
	if err != nil {
		return err
	}
	hooksJSONPath := filepath.Join(bmDir, "hooks.json")
	hooksJSON, err := json.MarshalIndent(map[string]any{"hooks": hooksMap}, "", "  ")
	if err != nil {
		return err
	}
	hooksJSON = append(hooksJSON, '\n')
	if err := os.WriteFile(hooksJSONPath, hooksJSON, 0o644); err != nil {
		return err
	}

	settingsPath := filepath.Join(projectDir, ".claude", "settings.json")
	hooksInstalled := false
	if !*noHooks {
		if _, err := mergeClaudeHooks(settingsPath, hooksMap); err != nil {
			return err
		}
		hooksInstalled = true
	}

	piExtensionPath := filepath.Join(projectDir, ".pi", "extensions", "bossman.ts")
	if !*noHooks {
		rendered, err := renderPiExtension(projectDir)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(piExtensionPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(piExtensionPath, []byte(rendered), 0o644); err != nil {
			return err
		}
	}

	result := map[string]any{
		"project_dir":          projectDir,
		"db_path":              dbPath,
		"gitignore":            gitignorePath,
		"gitignore_updated":    gitignoreUpdated,
		"skill_paths":          skillPaths,
		"agents_md":            agentsPath,
		"agents_md_updated":    agentsUpdated,
		"session_start_script": scriptPath,
		"session_start_hook":   "SessionStart: " + scriptPath,
		"hook_scripts":         scriptPaths,
		"hooks_json_path":      hooksJSONPath,
		"claude_settings_path": settingsPath,
		"pi_extension_path":    piExtensionPath,
		"hooks_installed":      hooksInstalled,
	}
	if a.json {
		return a.printJSON(result)
	}
	fmt.Printf("Initialized bossman in %s\n", projectDir)
	fmt.Printf("  database: %s\n", dbPath)
	fmt.Printf("  skills: %s\n", strings.Join(skillPaths, ", "))
	if agentsUpdated {
		fmt.Printf("  AGENTS.md: added pointer line (%s)\n", agentsPath)
	} else {
		fmt.Printf("  AGENTS.md: pointer already present (%s)\n", agentsPath)
	}
	if gitignoreUpdated {
		fmt.Printf("  .gitignore: added .bossman/*.db*\n")
	} else {
		fmt.Printf("  .gitignore: already ignores .bossman/*.db*\n")
	}
	fmt.Printf("  SessionStart hook template: %s\n", scriptPath)
	if hooksInstalled {
		fmt.Printf("  hooks: .claude/settings.json (SessionStart, PostToolUse, Stop, SubagentStop)\n")
		fmt.Printf("  pi hooks: .pi/extensions/bossman.ts (loads when project trusted)\n")
	} else {
		fmt.Printf("  hooks: skipped (--no-hooks)\n")
	}
	return nil
}

type hookSpecificOutput struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

type hookJSONResult struct {
	HookSpecificOutput hookSpecificOutput `json:"hookSpecificOutput"`
}

func (a *app) cmdPrime(args []string) error {
	fs := newFlagSet("prime")
	maxTokens := fs.Int("max-tokens", 2000, "approximate token budget for recent memories")
	agent := fs.String("agent", envAgent(), "agent id")
	maxMemories := fs.Int("max-memories", 5, "maximum recent memories to include")
	maxMemoryChars := fs.Int("max-memory-chars", 300, "maximum characters per memory")
	compact := fs.Bool("compact", false, "print deterministic compact brief")
	hookJSON := fs.Bool("hook-json", false, "print Claude Code SessionStart hook JSON wrapping the compact brief")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	explicitMaxMemories := false
	explicitMaxMemoryChars := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-memories":
			explicitMaxMemories = true
		case "max-memory-chars":
			explicitMaxMemoryChars = true
		}
	})
	compactMode := *compact || *hookJSON
	if compactMode {
		if !explicitMaxMemories {
			*maxMemories = 3
		}
		if !explicitMaxMemoryChars {
			*maxMemoryChars = 140
		}
	}
	if *maxMemories < 0 {
		return errors.New("--max-memories must be >= 0")
	}
	if *maxMemoryChars < 0 {
		return errors.New("--max-memory-chars must be >= 0")
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	res, err := db.PrimeWithOptions(context.Background(), conn, db.PrimeOpts{
		MaxTokens:      *maxTokens,
		Agent:          resolveAgent(*agent),
		MaxMemories:    *maxMemories,
		MaxMemoryChars: *maxMemoryChars,
	})
	if err != nil {
		return err
	}
	if *hookJSON {
		brief := buildCompactBrief(res)
		return a.printJSON(hookJSONResult{
			HookSpecificOutput: hookSpecificOutput{
				HookEventName:     "SessionStart",
				AdditionalContext: brief,
			},
		})
	}
	if *compact {
		fmt.Print(buildCompactBrief(res))
		return nil
	}
	if a.json {
		return a.printJSON(res)
	}
	fmt.Printf("Counts: open=%d in_progress=%d blocked=%d done=%d failed=%d cancelled=%d\n",
		res.Counts["open"], res.Counts["in_progress"], res.Counts["blocked"],
		res.Counts["done"], res.Counts["failed"], res.Counts["cancelled"])
	fmt.Printf("Active tasks (%d)\n", len(res.ActiveTasks))
	printTaskLines(res.ActiveTasks)
	fmt.Printf("Ready tasks (%d)\n", len(res.ReadyTasks))
	printTaskLines(res.ReadyTasks)
	fmt.Printf("Recent memories (%d)\n", len(res.RecentMemories))
	for _, m := range res.RecentMemories {
		fmt.Printf("  %s [%s] %s\n", m.ID, m.Kind, firstLine(m.Content))
	}
	fmt.Printf("Hint: %s\n", res.Hint)
	return nil
}

type compactMemory struct {
	kind    string
	content string
}

func buildCompactBrief(res *db.PrimeResult) string {
	statusLine := fmt.Sprintf("Status: open=%d in_progress=%d open_blocked=%d done=%d failed=%d",
		res.Counts["open"], res.Counts["in_progress"], res.OpenBlocked,
		res.Counts["done"], res.Counts["failed"])
	memories := make([]compactMemory, 0, len(res.RecentMemories))
	for _, m := range res.RecentMemories {
		memories = append(memories, compactMemory{kind: m.Kind, content: singleLine(m.Content)})
	}
	render := func(mems []compactMemory) string {
		var b strings.Builder
		b.WriteString("# bossman brief\n")
		b.WriteString("Loop: start <id> --agent <a> -> done <id> --result ... --learn ... | recall \"q\" | status --agents\n")
		b.WriteString("Rules: never leave a claim open without done/fail/release; never sleep-poll.\n")
		b.WriteString(statusLine)
		b.WriteString("\n")
		active := res.ActiveTasks
		if len(active) > 3 {
			active = active[:3]
		}
		if len(active) == 0 {
			b.WriteString("Active: none\n")
		} else {
			b.WriteString("Active:\n")
			for _, t := range active {
				owner := t.Owner
				if owner == "" {
					owner = "-"
				}
				fmt.Fprintf(&b, "  %s P%d %s: %s\n", t.ID, t.Priority, owner, singleLine(t.Title))
			}
		}
		ready := res.ReadyTasks
		if len(ready) > 5 {
			ready = ready[:5]
		}
		if len(ready) == 0 {
			b.WriteString("Ready: none\n")
		} else {
			b.WriteString("Ready:\n")
			for _, t := range ready {
				fmt.Fprintf(&b, "  %s P%d %s\n", t.ID, t.Priority, singleLine(t.Title))
			}
		}
		if len(mems) == 0 {
			b.WriteString("Memories: none\n")
		} else {
			b.WriteString("Memories:\n")
			for _, m := range mems {
				fmt.Fprintf(&b, "  - [%s] %s\n", m.kind, m.content)
			}
		}
		return b.String()
	}
	text := render(memories)
	// Enforce the compact brief budget by trimming memory content first.
	for len(text) > compactBriefMaxChars {
		longest := -1
		longestRun := 0
		for i, m := range memories {
			if n := utf8.RuneCountInString(m.content); n > longestRun {
				longestRun = n
				longest = i
			}
		}
		if longest < 0 {
			break
		}
		runes := []rune(memories[longest].content)
		memories[longest].content = string(runes[:len(runes)-1])
		text = render(memories)
	}
	// Final safety net if non-memory sections alone exceed the budget.
	for len(text) > compactBriefMaxChars {
		_, size := utf8.DecodeLastRuneInString(text)
		if size <= 0 {
			size = 1
		}
		text = text[:len(text)-size]
	}
	return text
}

func (a *app) cmdAdd(args []string) error {
	fs := newFlagSet("add")
	body := fs.String("body", "", "task body (markdown)")
	kind := fs.String("kind", "issue", "issue|spec|map|ticket|milestone")
	parent := fs.String("parent", "", "parent task id")
	priority := fs.Int("priority", 3, "1..5 (1 highest)")
	var blockedBy, labels listFlag
	fs.Var(&blockedBy, "blocked-by", "blocker task id (repeatable or comma-separated)")
	fs.Var(&labels, "label", "label (repeatable or comma-separated)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("add requires a title")
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	task, err := db.AddTask(context.Background(), conn, db.AddTaskInput{
		Title:     strings.Join(pos, " "),
		Body:      *body,
		Kind:      *kind,
		ParentID:  *parent,
		BlockedBy: blockedBy,
		Labels:    labels,
		Priority:  *priority,
	})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(task)
	}
	fmt.Printf("added %s [%s] P%d %s\n", task.ID, task.Kind, task.Priority, task.Title)
	return nil
}

type taskSummary struct {
	ID         string        `json:"id"`
	Kind       string        `json:"kind"`
	Title      string        `json:"title"`
	Status     string        `json:"status"`
	Priority   int           `json:"priority"`
	ParentID   *string       `json:"parent_id"`
	Labels     db.StringList `json:"labels"`
	Owner      string        `json:"owner"`
	Result     string        `json:"result"`
	Verified   bool          `json:"verified"`
	LeaseUntil *string       `json:"lease_until"`
	CreatedAt  string        `json:"created_at"`
	UpdatedAt  string        `json:"updated_at"`
	ClosedAt   *string       `json:"closed_at"`
	LeaseStale bool          `json:"lease_stale"`
}

func summarizeTask(t db.Task) taskSummary {
	labels := t.Labels
	if labels == nil {
		labels = db.StringList{}
	}
	return taskSummary{
		ID:         t.ID,
		Kind:       t.Kind,
		Title:      t.Title,
		Status:     t.Status,
		Priority:   t.Priority,
		ParentID:   t.ParentID,
		Labels:     labels,
		Owner:      t.Owner,
		Result:     t.Result,
		Verified:   t.Verified,
		LeaseUntil: t.LeaseUntil,
		CreatedAt:  t.CreatedAt,
		UpdatedAt:  t.UpdatedAt,
		ClosedAt:   t.ClosedAt,
		LeaseStale: t.LeaseStale,
	}
}

func summarizeTasks(tasks []db.Task) []taskSummary {
	out := make([]taskSummary, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, summarizeTask(t))
	}
	return out
}

func (a *app) cmdList(args []string) error {
	fs := newFlagSet("list")
	status := fs.String("status", "", "filter by status")
	label := fs.String("label", "", "filter by label")
	mine := fs.Bool("mine", false, "only tasks owned by agent")
	agent := fs.String("agent", envAgent(), "agent id")
	limit := fs.Int("limit", defaultListLimit, "max tasks (0 = unlimited)")
	all := fs.Bool("all", false, "show all tasks (same as --limit 0)")
	full := fs.Bool("full", false, "include task body in output")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	max := *limit
	if *all {
		max = 0
	}
	if max < 0 {
		return errors.New("--limit must be >= 0")
	}
	opts := db.ListOpts{Status: *status, Label: *label}
	if *mine {
		opts.Owner = resolveAgent(*agent)
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	fetchOpts := opts
	if max > 0 {
		fetchOpts.Limit = max + 1
	}
	tasks, err := db.ListTasks(context.Background(), conn, fetchOpts)
	if err != nil {
		return err
	}
	more := 0
	if max > 0 && len(tasks) > max {
		tasks = tasks[:max]
		total, err := db.CountTasks(context.Background(), conn, opts)
		if err != nil {
			return err
		}
		more = total - len(tasks)
		if more < 1 {
			more = 1
		}
	}
	if a.json {
		if *full {
			return a.printJSON(tasks)
		}
		return a.printJSON(summarizeTasks(tasks))
	}
	printTaskLinesOpt(tasks, *full)
	if more > 0 {
		fmt.Printf("... +%d more (use --limit %d or --all)\n", more, len(tasks)+more)
	}
	return nil
}

type showResult struct {
	Task     *db.Task       `json:"task"`
	Blockers []db.Task      `json:"blockers"`
	Children []db.Task      `json:"children"`
	Events   []db.Event     `json:"events"`
	Files    []db.FileTouch `json:"files"`
}

func (a *app) cmdShow(args []string) error {
	fs := newFlagSet("show")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("show requires one or more task ids")
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx := context.Background()
	results := make([]showResult, 0, len(pos))
	for _, id := range pos {
		r, err := buildShowResult(ctx, conn, id)
		if err != nil {
			return err
		}
		results = append(results, *r)
	}
	if len(results) == 1 {
		r := results[0]
		if a.json {
			return a.printJSON(r)
		}
		printShowResult(&r)
		return nil
	}
	if a.json {
		return a.printJSON(results)
	}
	for i := range results {
		if i > 0 {
			fmt.Println()
		}
		printShowResult(&results[i])
	}
	return nil
}

func buildShowResult(ctx context.Context, conn *sqlx.DB, id string) (*showResult, error) {
	task, err := db.GetTask(ctx, conn, id)
	if err != nil {
		return nil, err
	}
	blockers, err := db.OpenBlockers(ctx, conn, task.ID)
	if err != nil {
		return nil, err
	}
	children, err := db.Children(ctx, conn, task.ID)
	if err != nil {
		return nil, err
	}
	events, err := db.RecentEvents(ctx, conn, task.ID, 10)
	if err != nil {
		return nil, err
	}
	files, err := db.ListFilesForTask(ctx, conn, task.ID, 10)
	if err != nil {
		return nil, err
	}
	return &showResult{Task: task, Blockers: blockers, Children: children, Events: events, Files: files}, nil
}

func printShowResult(res *showResult) {
	printTaskDetail(*res.Task)
	if len(res.Blockers) > 0 {
		fmt.Println("Blocked by:")
		printTaskLines(res.Blockers)
	}
	if len(res.Children) > 0 {
		fmt.Println("Children:")
		printTaskLines(res.Children)
	}
	if len(res.Files) > 0 {
		fmt.Println("Files touched:")
		for _, f := range res.Files {
			fmt.Printf("  %s %s %s\n", f.Path, f.Action, f.Agent)
		}
	} else {
		fmt.Println("Files touched: (none)")
	}
	if len(res.Events) > 0 {
		fmt.Println("Events:")
		for _, ev := range res.Events {
			fmt.Printf("  %s %-9s %s %s\n", ev.CreatedAt, ev.Kind, ev.Agent, firstLine(ev.Payload))
		}
	}
}

func (a *app) cmdReady(args []string) error {
	fs := newFlagSet("ready")
	limit := fs.Int("limit", defaultListLimit, "max tasks (0 = unlimited)")
	all := fs.Bool("all", false, "show all tasks (same as --limit 0)")
	full := fs.Bool("full", false, "include task body in output")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	max := *limit
	if *all {
		max = 0
	}
	if max < 0 {
		return errors.New("--limit must be >= 0")
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	fetchLimit := 0
	if max > 0 {
		fetchLimit = max + 1
	}
	tasks, err := db.Ready(context.Background(), conn, fetchLimit)
	if err != nil {
		return err
	}
	more := 0
	if max > 0 && len(tasks) > max {
		tasks = tasks[:max]
		total, err := db.CountReady(context.Background(), conn)
		if err != nil {
			return err
		}
		more = total - len(tasks)
		if more < 1 {
			more = 1
		}
	}
	if a.json {
		if *full {
			return a.printJSON(tasks)
		}
		return a.printJSON(summarizeTasks(tasks))
	}
	if len(tasks) == 0 {
		fmt.Println("no ready tasks")
		return nil
	}
	printTaskLinesOpt(tasks, *full)
	if more > 0 {
		fmt.Printf("... +%d more (use --limit %d or --all)\n", more, len(tasks)+more)
	}
	return nil
}

func (a *app) cmdNext(args []string) error {
	fs := newFlagSet("next")
	agent := fs.String("agent", envAgent(), "agent id")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	task, err := db.Next(context.Background(), conn, resolveAgent(*agent))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(task)
	}
	if task == nil {
		fmt.Println("no task available")
		return nil
	}
	printTaskDetail(*task)
	return nil
}

func (a *app) cmdStart(args []string) error {
	fs := newFlagSet("start")
	leaseStr := fs.String("lease", "30m", "lease duration (e.g. 30m)")
	agent := fs.String("agent", envAgent(), "agent id")
	force := fs.Bool("force", false, "take over an unexpired lease from another agent")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("start requires a task id")
	}
	lease, err := time.ParseDuration(*leaseStr)
	if err != nil {
		return fmt.Errorf("invalid --lease duration %q: %w", *leaseStr, err)
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	sc, err := db.StartTask(context.Background(), conn, pos[0], resolveAgent(*agent), lease, *force)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(sc)
	}
	if sc.TookOverFrom != "" {
		fmt.Printf("took over %s from %s\n", sc.Task.ID, sc.TookOverFrom)
	}
	printTaskDetail(*sc.Task)
	if len(sc.ParentChain) > 0 {
		fmt.Println("Parent chain:")
		printTaskLines(sc.ParentChain)
	}
	if len(sc.Blockers) > 0 {
		fmt.Println("Open blockers:")
		printTaskLines(sc.Blockers)
	}
	if len(sc.Siblings) > 0 {
		fmt.Println("Siblings:")
		printTaskLines(sc.Siblings)
	}
	if len(sc.Memories) > 0 {
		fmt.Println("Related memories:")
		for _, m := range sc.Memories {
			fmt.Printf("  %s [%s]%s %s\n", m.ID, m.Kind, sourceSuffix(m.Source), singleLine(m.Snippet))
		}
	}
	return nil
}

func (a *app) cmdRelease(args []string) error {
	fs := newFlagSet("release")
	agent := fs.String("agent", envAgent(), "agent id")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("release requires a task id")
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	task, err := db.ReleaseTask(context.Background(), conn, pos[0], resolveAgent(*agent))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(task)
	}
	fmt.Printf("released %s (%s)\n", task.ID, task.Status)
	return nil
}

type noteResult struct {
	TaskID     string  `json:"task_id"`
	EventID    string  `json:"event_id"`
	LeaseUntil *string `json:"lease_until"`
}

func (a *app) cmdNote(args []string) error {
	fs := newFlagSet("note")
	agent := fs.String("agent", envAgent(), "agent id")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return errors.New(`note requires <id> and "text"`)
	}
	text := strings.Join(pos[1:], " ")
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	task, ev, err := db.AddNote(context.Background(), conn, pos[0], text, resolveAgent(*agent))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(noteResult{TaskID: task.ID, EventID: ev.ID, LeaseUntil: task.LeaseUntil})
	}
	fmt.Printf("noted %s (%s)\n", task.ID, ev.ID)
	return nil
}

type doneResult struct {
	Task      *db.Task      `json:"task"`
	NextReady []taskSummary `json:"next_ready"`
}

func (a *app) cmdDone(args []string) error {
	fs := newFlagSet("done")
	result := fs.String("result", "", "result summary")
	learn := fs.String("learn", "", "durable learning to remember")
	agent := fs.String("agent", envAgent(), "agent id")
	verify := fs.String("verify", "", "shell command to run before closing")
	verifyTimeout := fs.String("verify-timeout", "2m", "timeout for --verify")
	unverified := fs.Bool("unverified", false, "close even when --verify fails")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("done requires a task id")
	}
	timeout := 2 * time.Minute
	if strings.TrimSpace(*verifyTimeout) != "" {
		parsed, err := time.ParseDuration(*verifyTimeout)
		if err != nil {
			return fmt.Errorf("invalid --verify-timeout duration %q: %w", *verifyTimeout, err)
		}
		if parsed <= 0 {
			return errors.New("--verify-timeout must be > 0")
		}
		timeout = parsed
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx := context.Background()
	agentID := resolveAgent(*agent)
	verifyCmd := strings.TrimSpace(*verify)
	if verifyCmd != "" {
		task, err := db.GetTask(ctx, conn, pos[0])
		if err != nil {
			return err
		}
		exitCode, output := runVerifyCommand(verifyCmd, timeout)
		tail := tailRunes(strings.TrimSpace(output), 4000)
		noteTail := tailRunes(tail, 1500)
		if exitCode != 0 {
			failPayload := fmt.Sprintf("verify failed (exit %d): %s", exitCode, verifyCmd)
			if noteTail != "" {
				failPayload += "\n" + noteTail
			}
			if *unverified {
				note := failPayload + "\nforced close with --unverified"
				task, _, err = db.DoneTaskWithOptions(ctx, conn, task.ID, db.DoneOptions{
					Result:    *result,
					Learn:     *learn,
					Agent:     agentID,
					Verified:  false,
					VerifyCmd: verifyCmd,
					Note:      note,
				})
				if err != nil {
					return err
				}
			} else {
				if err := db.AddTaskNote(ctx, conn, task.ID, agentID, failPayload); err != nil {
					return err
				}
				return fmt.Errorf("verification failed for %s (exit %d) — task left in_progress (last output):\n%s", task.ID, exitCode, tail)
			}
		} else {
			res := *result
			if strings.TrimSpace(res) == "" {
				res = "verified: " + verifyCmd
			}
			note := fmt.Sprintf("verify passed (exit 0): %s", verifyCmd)
			if noteTail != "" {
				note += "\n" + noteTail
			}
			task, _, err = db.DoneTaskWithOptions(ctx, conn, task.ID, db.DoneOptions{
				Result:    res,
				Learn:     *learn,
				Agent:     agentID,
				Verified:  true,
				VerifyCmd: verifyCmd,
				Note:      note,
			})
			if err != nil {
				return err
			}
		}
		return a.finishDone(ctx, conn, task)
	}
	task, _, err := db.DoneTaskVerified(ctx, conn, pos[0], *result, *learn, agentID, false, "")
	if err != nil {
		return err
	}
	return a.finishDone(ctx, conn, task)
}

func (a *app) finishDone(ctx context.Context, conn *sqlx.DB, task *db.Task) error {
	nextReady, err := db.Ready(ctx, conn, nextReadyLimit)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(doneResult{Task: task, NextReady: summarizeTasks(nextReady)})
	}
	if task.Verified {
		fmt.Printf("done %s [verified] %s\n", task.ID, singleLine(task.Title))
	} else {
		fmt.Printf("done %s %s\n", task.ID, singleLine(task.Title))
	}
	fmt.Println("Next ready:")
	printTaskLines(nextReady)
	return nil
}

// runVerifyCommand runs command through sh -c with timeout and returns the
// exit code (124 on timeout) plus combined stdout/stderr.
func runVerifyCommand(command string, timeout time.Duration) (int, string) {
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, "sh", "-c", command)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process != nil {
			return syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	c.WaitDelay = 2 * time.Second
	out, err := c.CombinedOutput()
	output := string(out)
	if err == nil {
		if ctx.Err() == context.DeadlineExceeded {
			return 124, output
		}
		return 0, output
	}
	if ctx.Err() == context.DeadlineExceeded {
		return 124, output
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode()
		if code < 0 {
			code = 1
		}
		return code, output
	}
	if output == "" {
		output = err.Error()
	} else {
		output += "\n" + err.Error()
	}
	return 1, output
}

func tailRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[len(r)-max:])
}

func (a *app) cmdFail(args []string) error {
	fs := newFlagSet("fail")
	reason := fs.String("reason", "", "failure reason")
	agent := fs.String("agent", envAgent(), "agent id")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("fail requires a task id")
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	task, err := db.FailTask(context.Background(), conn, pos[0], *reason, resolveAgent(*agent))
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(task)
	}
	fmt.Printf("failed %s: %s\n", task.ID, singleLine(*reason))
	return nil
}

func (a *app) cmdBlock(args []string) error   { return a.cmdEdge(args, "block") }
func (a *app) cmdUnblock(args []string) error { return a.cmdEdge(args, "unblock") }
func (a *app) cmdLink(args []string) error    { return a.cmdEdge(args, "link") }

func (a *app) cmdEdge(args []string, action string) error {
	fs := newFlagSet(action)
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("%s requires two task ids", action)
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx := context.Background()
	var edge *db.Edge
	switch action {
	case "block":
		edge, err = db.Block(ctx, conn, pos[0], pos[1])
	case "unblock":
		edge, err = db.Unblock(ctx, conn, pos[0], pos[1])
	case "link":
		edge, err = db.Link(ctx, conn, pos[0], pos[1])
	}
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(edge)
	}
	switch action {
	case "block":
		fmt.Printf("%s is now blocked by %s\n", edge.ToID, edge.FromID)
	case "unblock":
		fmt.Printf("%s is no longer blocked by %s\n", edge.ToID, edge.FromID)
	case "link":
		fmt.Printf("linked %s -> %s (relates)\n", edge.FromID, edge.ToID)
	}
	return nil
}

func (a *app) cmdRemember(args []string) error {
	fs := newFlagSet("remember")
	kind := fs.String("kind", "fact", "fact|decision|learning|glossary|adr|handoff")
	source := fs.String("source", "", "source path or task id")
	supersedes := fs.String("supersedes", "", "memory id to mark superseded")
	global := fs.Bool("global", false, "use global memory database")
	var tags listFlag
	fs.Var(&tags, "tag", "tag (repeatable or comma-separated)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("remember requires content")
	}
	scope := "project"
	if *global {
		scope = "global"
	}
	conn, _, err := openStore(*global)
	if err != nil {
		return err
	}
	defer conn.Close()
	mem, err := db.Remember(context.Background(), conn, db.RememberInput{
		Content:    strings.Join(pos, " "),
		Kind:       *kind,
		Scope:      scope,
		Source:     *source,
		Tags:       tags,
		Supersedes: *supersedes,
	})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(mem)
	}
	if mem.Created {
		fmt.Printf("remembered %s [%s]\n", mem.ID, mem.Kind)
	} else {
		fmt.Printf("memory already exists: %s [%s]\n", mem.ID, mem.Kind)
	}
	return nil
}

func (a *app) cmdRecall(args []string) error {
	fs := newFlagSet("recall")
	limit := fs.Int("limit", 0, "max results (default 5; 50 in list mode)")
	kind := fs.String("kind", "", "filter by memory kind")
	tag := fs.String("tag", "", "filter by tag")
	global := fs.Bool("global", false, "use global memory database")
	all := fs.Bool("all", false, "list non-superseded memories (no query needed)")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	query := strings.Join(pos, " ")
	listMode := *all || strings.TrimSpace(query) == ""
	conn, _, err := openStore(*global)
	if err != nil {
		return err
	}
	defer conn.Close()
	results, err := db.Recall(context.Background(), conn, db.RecallOpts{
		Query: query,
		Limit: *limit,
		Kind:  *kind,
		Tag:   *tag,
		All:   *all,
	})
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(results)
	}
	if len(results) == 0 {
		fmt.Println("no matching memories")
		return nil
	}
	for _, r := range results {
		if listMode {
			fmt.Printf("%s [%s]%s %s\n", r.ID, r.Kind, sourceSuffix(r.Source), r.Snippet)
		} else {
			fmt.Printf("%s [%s]%s %s\n", r.ID, r.Kind, sourceSuffix(r.Source), singleLine(r.Snippet))
		}
	}
	return nil
}

func (a *app) cmdSearch(args []string) error {
	fs := newFlagSet("search")
	limit := fs.Int("limit", 10, "max results per section")
	global := fs.Bool("global", false, "use global memory database")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("search requires a query")
	}
	conn, _, err := openStore(*global)
	if err != nil {
		return err
	}
	defer conn.Close()
	res, err := db.Search(context.Background(), conn, strings.Join(pos, " "), *limit)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(res)
	}
	fmt.Printf("Tasks (%d)\n", len(res.Tasks))
	printTaskLines(res.Tasks)
	fmt.Printf("Memories (%d)\n", len(res.Memories))
	for _, r := range res.Memories {
		fmt.Printf("  %s [%s]%s %s\n", r.ID, r.Kind, sourceSuffix(r.Source), singleLine(r.Snippet))
	}
	return nil
}

func (a *app) cmdStatus(args []string) error {
	fs := newFlagSet("status")
	agents := fs.Bool("agents", false, "group active and recently completed tasks by owner")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	res, err := db.Status(context.Background(), conn, *agents)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(res)
	}
	fmt.Printf("Counts: open=%d in_progress=%d blocked=%d done=%d failed=%d cancelled=%d\n",
		res.Counts["open"], res.Counts["in_progress"], res.Counts["blocked"],
		res.Counts["done"], res.Counts["failed"], res.Counts["cancelled"])
	fmt.Printf("Active tasks (%d)\n", len(res.ActiveTasks))
	for _, e := range res.ActiveTasks {
		line := fmt.Sprintf("  %s P%d %s owner=%s lease=%s stale=%v",
			e.ID, e.Priority, e.Title, e.Owner, leaseStr(e.LeaseUntil), e.LeaseStale)
		if e.LastEvent != nil {
			line += fmt.Sprintf(" last=%s %q", e.LastEvent.Kind, singleLine(e.LastEvent.Payload))
		}
		if e.FileCount > 0 {
			line += fmt.Sprintf(" files=%d", e.FileCount)
			names := make([]string, 0, 3)
			for i, p := range e.RecentFiles {
				if i >= 3 {
					break
				}
				names = append(names, filepath.Base(p))
			}
			if len(names) > 0 {
				line += fmt.Sprintf(" (%s)", strings.Join(names, ", "))
			}
		}
		fmt.Println(line)
	}
	fmt.Printf("Recent completed (%d)\n", len(res.RecentDone))
	for _, r := range res.RecentDone {
		statusTag := r.Status
		if r.Verified {
			statusTag += "] [verified"
		}
		line := fmt.Sprintf("  %s [%s] %s owner=%s closed=%s",
			r.ID, statusTag, r.Title, r.Owner, leaseStr(r.ClosedAt))
		if r.Result != "" {
			line += fmt.Sprintf(" result=%q", singleLine(r.Result))
		}
		fmt.Println(line)
	}
	if *agents && len(res.Agents) > 0 {
		fmt.Println("Agents:")
		owners := make([]string, 0, len(res.Agents))
		for owner := range res.Agents {
			owners = append(owners, owner)
		}
		sort.Strings(owners)
		recentTitle := make(map[string]string, len(res.RecentDone))
		for _, r := range res.RecentDone {
			recentTitle[r.ID] = r.Title
		}
		for _, owner := range owners {
			sum := res.Agents[owner]
			activeIDs := strings.Join(sum.ActiveTaskIDs, ", ")
			if activeIDs == "" {
				activeIDs = "-"
			}
			doneItems := make([]string, 0, len(sum.RecentDoneTaskIDs))
			for _, id := range sum.RecentDoneTaskIDs {
				if title := singleLine(recentTitle[id]); title != "" {
					doneItems = append(doneItems, id+" "+title)
				} else {
					doneItems = append(doneItems, id)
				}
			}
			doneList := strings.Join(doneItems, ", ")
			if doneList == "" {
				doneList = "-"
			}
			displayOwner := owner
			if displayOwner == "" {
				displayOwner = "(unassigned)"
			}
			fmt.Printf("  %s: %d active (%s), %d done (%s)\n",
				displayOwner, sum.ActiveCount, activeIDs, sum.RecentDoneCount, doneList)
		}
	}
	return nil
}

func (a *app) cmdExport(args []string) error {
	fs := newFlagSet("export")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	dir := filepath.Join(exportBaseDir(), ".bossman", "export")
	res, err := db.Export(context.Background(), conn, dir)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(res)
	}
	fmt.Printf("exported %d tasks, %d edges, %d events, %d memories\n", res.Tasks, res.Edges, res.Events, res.Memories)
	fmt.Printf("  %s\n", res.IssuesPath)
	fmt.Printf("  %s\n", res.MemoriesPath)
	return nil
}

func (a *app) cmdImport(args []string) error {
	fs := newFlagSet("import")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	var paths []string
	if len(pos) == 0 {
		paths = defaultImportPaths()
		if paths == nil {
			paths = []string{}
		}
	} else {
		paths = pos
	}
	conn, _, err := openStore(false)
	if err != nil {
		return err
	}
	defer conn.Close()
	res, err := db.Import(context.Background(), conn, paths)
	if err != nil {
		return err
	}
	if a.json {
		return a.printJSON(res)
	}
	if len(res.Files) == 0 {
		fmt.Println("nothing to import")
		return nil
	}
	fmt.Printf("imported from %d file(s): %d tasks, %d edges, %d events, %d memories (%d skipped)\n",
		len(res.Files), res.Tasks, res.Edges, res.Events, res.Memories, res.Skipped)
	for _, f := range res.Files {
		fmt.Printf("  %s\n", f)
	}
	return nil
}

func printTaskLines(tasks []db.Task) {
	printTaskLinesOpt(tasks, false)
}

func printTaskLinesOpt(tasks []db.Task, includeBody bool) {
	if len(tasks) == 0 {
		fmt.Println("  (none)")
		return
	}
	for _, t := range tasks {
		line := fmt.Sprintf("  %s [%s] P%d %s", t.ID, t.Status, t.Priority, t.Title)
		if t.Owner != "" {
			line += fmt.Sprintf(" owner=%s", t.Owner)
		}
		if t.LeaseStale {
			line += " lease=STALE"
		}
		if len(t.Labels) > 0 {
			line += fmt.Sprintf(" labels=%s", strings.Join(t.Labels, ","))
		}
		fmt.Println(line)
		if includeBody && t.Body != "" {
			fmt.Printf("    %s\n", firstLine(t.Body))
		}
	}
}

func printTaskDetail(t db.Task) {
	fmt.Printf("%s [%s] %s P%d\n", t.ID, t.Status, t.Kind, t.Priority)
	fmt.Printf("  title: %s\n", t.Title)
	if t.Body != "" {
		fmt.Printf("  body: %s\n", firstLine(t.Body))
	}
	if t.ParentID != nil && *t.ParentID != "" {
		fmt.Printf("  parent: %s\n", *t.ParentID)
	}
	if len(t.Labels) > 0 {
		fmt.Printf("  labels: %s\n", strings.Join(t.Labels, ", "))
	}
	if t.Owner != "" {
		fmt.Printf("  owner: %s\n", t.Owner)
	}
	if t.LeaseUntil != nil && *t.LeaseUntil != "" {
		fmt.Printf("  lease_until: %s stale=%v\n", *t.LeaseUntil, t.LeaseStale)
	}
	if t.Result != "" {
		fmt.Printf("  result: %s\n", firstLine(t.Result))
	}
	if t.Verified {
		fmt.Printf("  verified: true\n")
	} else {
		fmt.Printf("  verified: false\n")
	}
	if t.VerifyCmd != "" {
		fmt.Printf("  verify_cmd: %s\n", t.VerifyCmd)
	}
}

func leaseStr(p *string) string {
	if p == nil || *p == "" {
		return "-"
	}
	return *p
}

func sourceSuffix(source string) string {
	if source == "" {
		return ""
	}
	return " (" + source + ")"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.TrimSpace(s)
}
