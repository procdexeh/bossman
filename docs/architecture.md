# Bossman Architecture

Bossman is a single Go binary over project-local SQLite. It provides a CLI issue
ledger and an FTS5 memory index for coding agents. SQLite is the source of truth;
markdown is an optional export/view (`bossman export`).

## Binary and CLI

- Entry point: `cmd/bossman/main.go`; it parses and dispatches subcommands.
- Module path: `github.com/procdexeh/bossman` (matches the public GitHub repo), so
  `go install github.com/procdexeh/bossman/cmd/bossman@latest` works.
- Output: human-readable by default, `--json` on every command.
- Commands: `init`, `prime`, `add`, `list`, `show`, `ready`, `next`, `start`,
  `release`, `note`, `done`, `fail`, `block`, `unblock`, `link`, `remember`,
  `recall`, `search`, `status`, `export`, `import`, `hook`.
- `init` creates `.bossman/`, ensures the gitignore entry, installs the skill, writes
  hook scripts (`session-start.sh`, `post-tool.sh`, `stop.sh`) plus `.bossman/hooks.json`,
  idempotently merges `SessionStart`/`PostToolUse`/`Stop`/`SubagentStop` into
  `.claude/settings.json`, and installs the Pi extension bridge at
  `.pi/extensions/bossman.ts` (`--no-hooks` skips both).

## Output contract

- `list` and `ready` cap output at 50 tasks by default; `--limit 0` or `--all` is
  unlimited. Human output is one compact line per task. `--json` returns a top-level
  array of compact task summaries omitting `body`, `branch`, and `worktree`; `--full`
  returns full task objects including `body`. When capped, human output ends with
  `... +K more (use --limit N or --all)`.
- `note <id> "text"` prints one line: `noted <task-id> (<event-id>)`. `note --json`
  returns `{"task_id", "event_id", "lease_until"}` rather than the full task/event.
- `done` prints `done <id> [verified] <title>` followed by a `Next ready:` section (up to 5 compact
  ready tasks, or `  (none)`). `done --json` returns `{"task": <full updated task>,
  "next_ready": [<compact summaries without body>]}`. `--verify "<cmd>"` runs `sh -c`
  before the write transaction with `--verify-timeout` (default `2m`); exit 0 sets
  `verified=1`/`verify_cmd` plus a `verify passed` note, non-zero records a `verify failed`
  note and leaves the task `in_progress` unless `--unverified` forces an unverified close.
- `prime --compact` prints a deterministic, timestamp-free brief (static lines first,
  target <=1,400 chars, memory content trimmed first if needed). Compact mode defaults
  to 3 memories of 140 chars each; normal mode honors `--max-memories` (default 5) and
  `--max-memory-chars` (default 300). `prime --hook-json` wraps the compact brief as
  Claude Code SessionStart JSON: `hookSpecificOutput.additionalContext` with
  `hookEventName: "SessionStart"`.

## Storage and schema v4

`internal/db` owns a single SQLite database per project with WAL, `busy_timeout`,
`foreign_keys=ON`, and a single writer (`SetMaxOpenConns(1)`).

- `tasks`: id (`bm_` prefix), `kind` (`issue|spec|map|ticket|milestone`), `title`,
  `body`, `status` (`open|in_progress|blocked|done|failed|cancelled`), `priority`,
  `parent_id`, `labels`, `owner`, `branch`, `worktree`, `result`, `verified` (bool),
  `verify_cmd`, `lease_until`, timestamps.
- `edges`: `(from_id, to_id, kind)` where kinds include `blocks`, `child_of`,
  `relates`, `duplicates`, `supersedes`. A `blocks` edge means `from_id` blocks
  `to_id`.
- `memories`: `id`, `scope` (`project|global`), `kind` (`fact|decision|learning|
  glossary|adr|handoff`), `content`, `source`, `content_hash` (sha256, dedupes on
  insert), `tags`, `superseded_by`, timestamps. A memory with `superseded_by` set is
  hidden from recall and search.
- `files`: `(task_id, path, agent)` primary key with `action` and `updated_at`,
  recording auto-captured file touches for the active task (`ListFilesForTask`,
  `RecordFileTouch` upserts action/timestamp); indexes on `task_id` and `agent`.
- `memories_fts`: standalone FTS5 table over memories with `content`, `tags`
  (space-separated normalized tags), `source`, and `id UNINDEXED`. Schema v4 only
  drops/rebuilds this derived index when migrating from `version < 3`; v3→v4 keeps
  existing FTS rows intact and `ALTER TABLE`s new task columns (no duplicate FTS rows).
- `events`: append-only log `(id, task_id, agent, kind, payload, created_at)` for
  `started`, `progress`, `note`, `heartbeat`, `done`, `failed`. Status changes are
  recorded as events; leases and heartbeats live here and on `tasks.lease_until`.

## DB resolution

1. `BOSSMAN_DB` env var, if set.
2. Otherwise `<repo>/.bossman/bossman.db`, where the repo is located via
   `git rev-parse --git-common-dir` so all worktrees of a repo share one ledger.
3. `--global` memory commands use `~/.bossman/global.db` instead.

The SQLite files are gitignored (`.bossman/*.db*`) and must never be committed.

## Atomic lease claims

`bossman start <id>` claims a task in one transaction. The claim succeeds only when:

- the task is `open`, or
- the task is `in_progress` and its owner matches `--agent` (or `BOSSMAN_AGENT`), or
- the task is `in_progress` with an expired lease.

It is rejected if an unfinished `blocks` predecessor exists, or if another active
owner holds a live lease (strict claim by default). With `--force`, an `in_progress`
task whose owner is a dead agent with an unexpired lease may be taken over; takeover
still rejects unfinished blockers and records a `started` event with payload
`takeover from <old-owner>`. `bossman release <id>` returns an `in_progress` task to
`open`, clearing `owner` and `lease_until`, and records a `note` event
(`released by <agent>`). `bossman done` may close a task from any agent/orchestrator
and preserves the original `owner` when set. A successful claim sets `owner`,
`lease_until`, status `in_progress`, emits a `started` event, and prints task context
(parent chain, learnings, sibling status). `note` emits progress/heartbeat events;
`status --agents` reports active work, stale leases, recent completions, and
per-owner active/done summaries.

## Hooks (Claude Code and Pi)

`bossman hook post-tool` reads `PostToolUse` stdin JSON and records file touches for
`Edit|Write|MultiEdit|NotebookEdit` and, conservatively, `Bash` (`>`/`>>` redirects,
`tee`, `write_text(`, `sed -i`, `cp`/`mv` tokens; heredoc bodies stripped,
`.bossman/` and outside-project paths skipped, max 10 paths/call). Attribution is
per file: `hookActiveTasksPool` picks candidate `in_progress` tasks by owner priority
(payload `agent_id` → `BOSSMAN_AGENT` → `session_id` → `default`, else all active tasks),
and `pickHookTaskForFile` matches each touched path against task title/body specs
(path or unique basename mention wins even when other tasks are claimed). Unmatched
paths attach only when the pool has exactly one active task — never guessed across
multiple claims. `bossman hook stop` reads `Stop`/`SubagentStop`
JSON, checks candidate owners in priority order `agent_id` → `BOSSMAN_AGENT` →
`session_id` → `default` (first owner with open `in_progress` claims wins) and emits
`{"decision":"block","reason":...}` while claims remain open, recording a
`hook:stop-block agent=<owner>` note and capping at 2 blocks per task (honoring
`stop_hook_active` as an extra backstop alongside Claude Code's 8-continuation cap).
Both hooks are fail-open: malformed input, irrelevant tools, DB errors, or missing DBs
(no `.bossman` dir/file) exit 0 with no output.

### Pi extension bridge

Pi does not read `.claude/settings.json`. `bossman init` embeds
`internal/skill/pi-extension.ts` via `go:embed` and renders it to
`<project>/.pi/extensions/bossman.ts` (0644; absolute project dir baked in as a JSON
string literal) unless `--no-hooks` is passed. The file is plain TypeScript with no
external package imports (only `node:child_process`) so it bundles standalone. Pi
auto-discovers it when the project is trusted, or it can be loaded with
`pi -e .pi/extensions/bossman.ts`. All handlers are wrapped in try/catch and fail open:

- `resources_discover` returns `skillPaths: ["<project>/.agents/skills/bossman"]`.
- `before_agent_start` injects a persistent `customType: "bossman"` message containing
  the compact `bossman prime --compact` brief (capped at ~1600 chars) once per session,
  re-armed by `session_compact`; its header names the bridge's `agentId` and asks the
  model to pass `--agent <agentId>` (or set `BOSSMAN_AGENT`) so ownership matches.
- `tool_result` on non-error `bash`/`edit`/`write` maps to Claude-style
  `Bash`/`Edit`/`Write` payloads and runs `bossman hook post-tool` (4s timeout).
- `agent_before_settle` runs `bossman hook stop` (5s timeout) with
  `hook_event_name: "Stop"` and `stop_hook_active: settleBlocks > 0`. On
  `decision: "block"` it appends a hidden `custom_message` (`bossman-close-guard`) to
  `event.entries` and returns `continue: true`. The Go handler caps blocks at 2 per task;
  the bridge adds a hard safety cap of 8 per session lifetime (reset on `session_start`).

A single `agentId` is cached per extension instance (`BOSSMAN_AGENT` when set, otherwise
`pi-<first 8 chars of session id>`, or a random `pi-<6 hex>` fallback) and reused for the
prime hint, payload `agent_id`, and `BOSSMAN_AGENT` env on hook spawns so prime, post-tool
attribution, and stop ownership agree. The bridge never touches global `~/.pi` files.

## Retrieval

- Memory retrieval (`recall`) is FTS5 BM25 over `memories_fts` with column
  weights content 1.0, tags 5.0, source 2.0 (id unindexed), returning snippets
  via `snippet()` with ids and sources rather than full documents.
- `start` builds its context memory query from task title and body: file paths
  and `.go` basenames/stems, snake/kebab and CamelCase identifiers, then generic
  words (length >= 4, minus stopwords), capped at 12 unique terms.
- Task search in `search` uses tokenized SQL `LIKE` over task `title`/`body`
  (every whitespace token must match; AND across tokens), combined with `recall`
  over memories. A dedicated task FTS index is deferred.
- `recall` supports `--limit`, `--kind`, `--tag`, `--all`, and `--global`; `--all`
  or an empty query lists non-superseded memories (full content) without FTS syntax.
- `prime` assembles a token-bounded session brief (active task, ready tasks, recent
  memories, hint) constrained by `--max-tokens`, `--max-memories`, and
  `--max-memory-chars`; `--compact` emits the deterministic terse brief.
- No embeddings, vectors, or hybrid search are bundled.

## Git-facing artifacts and ingestion

- `export` writes `.bossman/export/issues.jsonl` and `.bossman/export/memories.jsonl`
  for commit and cross-machine exchange.
- `import` reads those JSONL files and existing markdown (e.g. glossary, ADRs, plans,
  handoffs) once; content hashes dedupe repeated imports. Markdown remains a
  human-facing view, not the store.

## Skill embedding

- `internal/skill/SKILL.md` (~450-token lean lifecycle core) and
  `internal/skill/references/commands.md` (one-level progressive-disclosure reference)
  are embedded with `go:embed` (mirrored at `skills/bossman/` for discoverability).
  `internal/skill/pi-extension.ts` is embedded the same way as `skill.PiExtension`.
- `bossman init` installs both skill files to `.agents/skills/bossman/` and
  `.claude/skills/bossman/` (preserving `references/commands.md`), writes hook scripts
  running `exec bossman prime --hook-json` (SessionStart), `exec bossman hook post-tool`
  (`PostToolUse` matcher `Edit|Write|MultiEdit|NotebookEdit|Bash`), and `exec bossman hook stop`
  (`Stop`/`SubagentStop`), merges them idempotently into `.claude/settings.json`, and
  installs `.pi/extensions/bossman.ts` unless `--no-hooks`.
- `AGENTS.md` gets a single pointer line to `bossman prime` and the skill.

## Design rationale (why these choices)

- **SQLite + `modernc.org/sqlite`, not CGO SQLite, libSQL, KV, or Dolt:** pure-Go builds
  cross-compile statically with FTS5 (`CGO_ENABLED=0`), and local queries on ~10k
  memories are sub-millisecond to ~1 ms — trivial beside multi-second LLM turns.
  Dolt (Beads' backend) adds per-invocation engine startup overhead for git-style
  merges bossman deliberately does not target; KV stores lack SQL joins/FTS5. Schema
  changes are gated by `PRAGMA user_version` so warm reads never run DDL write locks.
- **Stayed in Go (no rewrite in C, Rust, Odin, or Blood):** measured full process-spawn
  CLI `recall` on 10k memories on macOS was ~60 ms for Go+modernc vs ~20 ms for C/Rust
  linked to system libsqlite3 (~1% of a ~3s LLM turn; zero token savings). Rust remains
  the best fallback (`rusqlite` bundled) if ever needed. Blood (`anomalyco/blood`) is
  interesting (typed effects, model checking, pure-Blood `bsqlite`) but pre-alpha with
  no pre-1.0 compatibility and sharp `bsqlite` semantics — we borrowed its model-checking
  idea as a pure-Go model-check differential test (`internal/db/model_check_test.go`)
  instead of rewriting. Odin had no core/vendor SQLite package in the tested toolchain.
- **Compact default outputs + inline `--learn`:** unbounded `list --json` with `body`
  produced ~865 KB (~216k tokens) at 2k tasks, so list/note outputs are compact and
  capped by default. Inline `done --learn` in the skill raised captured task learnings
  to 6/6 per run vs 1–5 when `remember` was a separate step. Full experiments are in
  `benchmarks/` (`RESULTS.md`, `HOOKS_RESULTS.md`, `E2E_IMPROVEMENT.md`).
- **Hooks enforce and observe outside the model loop:** `PostToolUse`/`tool_result`
  telemetry records files for zero model tokens, `done --verify` machine-checks closes,
  and the close-guard caps blocks at 2 per task so a stale claim cannot trap a session.

## Deferred and non-goals

Deferred (not built yet — revisit only after real usage pulls for them):

- **MCP bridge (`bossman mcp`):** target MCP spec `2025-11-25` or later (stateless
  2026-07-28 if cheap), `outputSchema`/`structuredContent`, small tool set matching
  the CLI (`prime`, `ready`, `start`, `done`, `remember`, `recall`). No separate tool
  taxonomy from CLI; drop the deleted legacy MCP code's 2025-03-26 handshake/batching.
- **Dashboard (`bossman ui`):** read-only web view over `status`/tasks/memories; keep
  out of the core binary's default flow until usage warrants it.
- **Retrieval additions:** dedicated task FTS5 index (tasks currently use tokenized
  `LIKE`), FTS5 trigram index for path/symbol substrings, and optional hybrid vector
  search via an external embedder (keep model weights/ONNX out of the core binary).
- **Other harness hook bridges:** bossman ships native hooks for Claude Code
  (`.claude/settings.json`) and Pi (`.pi/extensions/bossman.ts`); other harnesses use
  the skill + `AGENTS.md` pointer + `bossman prime --compact`.

Explicit non-goals:

- Dolt or multi-machine merge sync daemons (use JSONL export for exchange).
- Hosted multi-user server, accounts, or permissions model.
- Vector DB / `sqlite-vec` dependency in core, code-mode tooling, replacing
  `AGENTS.md`/README/design docs, or a TUI. Schema v2+ already replaced the old
  `task_blockers` table with general `edges` (`blocks`, `child_of`, `relates`, etc.).
