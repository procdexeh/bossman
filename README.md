# Bossman

Bossman is a project-local SQLite issue tracker and FTS5 knowledge/memory index for
coding agents. SQLite is the source of truth: agents coordinate tasks, leases, notes,
and learnings through a small CLI instead of racing on markdown files. It is CLI-first
with an optional bundled skill that tells agents when to use it; an MCP bridge and
web UI are deferred (see [docs/pivot-plan.md](docs/pivot-plan.md), Phase 5).

## Storage

- Working DB: `<repo>/.bossman/bossman.db`, gitignored via `.bossman/*.db*`. Resolved
  from the git common dir (`git rev-parse --git-common-dir`), so parallel worktrees
  share one ledger.
- Override: `BOSSMAN_DB`.
- Global memories: `~/.bossman/global.db` (`--global` on `remember`, `recall`, `search`).
- Never commit the SQLite DB. `bossman export` writes committable
  `.bossman/export/{issues,memories}.jsonl`; `bossman import` reads them back along
  with existing markdown files.
- Claude Code hooks: `bossman init` writes `.bossman/{session-start,post-tool,stop}.sh`
  and `.bossman/hooks.json`, merging `SessionStart`, `PostToolUse`, `Stop`, and
  `SubagentStop` hooks into `.claude/settings.json` (`--no-hooks` opts out).
  `session-start.sh` runs `exec bossman prime --hook-json`; plain-text hooks can use
  `bossman prime --compact`.

See [docs/architecture.md](docs/architecture.md) for internals and
[docs/integrations.md](docs/integrations.md) for skill, hook, and subagent patterns.

## Build

```sh
go build -o bossman ./cmd/bossman
# or
go install ./cmd/bossman
```

## Commands

Every command supports `--json`; `remember`, `recall`, and `search` support `--global`.

| Command | Purpose |
|---|---|
| `init [--no-hooks]` | Create `.bossman/`, gitignore entry, install skill, hook scripts + `.bossman/hooks.json`, and merge hooks into `.claude/settings.json` (`--no-hooks` skips settings merge) |
| `prime [--compact] [--hook-json] [--max-memories N] [--max-memory-chars C] [--max-tokens N] [--agent id]` | One-call session start: counts, active, ready, recent memories, hint; `--compact` deterministic brief; `--hook-json` Claude Code SessionStart JSON |
| `add "title" [--body --parent --blocked-by --kind --label --priority]` | Create a task |
| `list [--status --label --mine] [--limit 50] [--all] [--full]` | List tasks; capped at 50, compact JSON omits `body` unless `--full` |
| `show <id>` | Show one task and its context |
| `ready [--limit 50] [--all] [--full]` | Open, unblocked tasks, ordered; same compact/limit flags as `list` |
| `next [--agent]` | Best next task (ready, then mine) |
| `start <id> [--lease 30m] [--agent] [--force]` | Atomic claim; prints context (with title/body identifier expansion for memory recall); `--force` takes over an unexpired lease from a dead owner |
| `release <id> [--agent]` | Return an `in_progress` task to the open pool |
| `note <id> "text"` | Append a progress note; terse one-line ack (`--json`: `task_id`, `event_id`, `lease_until`) |
| `done <id> [--verify "<cmd>"] [--verify-timeout 2m] [--unverified] [--result ...] [--learn ...]` | Close a task; `--verify` runs a command and refuses non-zero exits unless `--unverified`, recording `verified`; `--learn` writes a memory; returns up to 5 `next_ready` tasks |
| `fail <id> [--reason ...]` | Mark a task failed |
| `block <a> <b>` | `a` is blocked by `b` |
| `unblock <a> <b>` | Remove a `blocks` edge |
| `link <a> <b>` | Relate two tasks |
| `remember "text" [--kind --tag --source --global --supersedes]` | Store a memory (deduped by content hash) |
| `recall ["query"] [--all] [--limit --kind --tag --global]` | FTS5 snippet search over memories weighted toward tags/source; `--all` or empty query lists non-superseded memories with full content |
| `search "query" [--limit --global]` | FTS5 search over tasks and memories |
| `status [--agents]` | Counts, in-progress work, stale leases, and recent completions; `--agents` groups owners across active and recently completed tasks |
| `export` | Write `.bossman/export/{issues,memories}.jsonl` |
| `import [paths...]` | Ingest JSONL and markdown files (content-hash deduped) |
| `hook post-tool` | Claude Code PostToolUse hook: auto-record touched `files` on the active claimed task (fail-open, silent) |
| `hook stop` | Claude Code Stop/SubagentStop close-guard: block stop up to 2 times while `in_progress` claims remain (fail-open, silent) |

## Claude Code hooks & verified completion

`bossman init` writes `.bossman/{session-start,post-tool,stop}.sh` (0755) and
`.bossman/hooks.json`, then idempotently merges these groups into
`.claude/settings.json` while preserving existing settings/hooks: `SessionStart`
(→ `bossman prime --hook-json`), `PostToolUse` matcher `Edit|Write|MultiEdit|NotebookEdit|Bash`
(→ `bossman hook post-tool`), and `Stop` + `SubagentStop` (→ `bossman hook stop`).
Pass `init --no-hooks` to opt out of touching `.claude/settings.json` (template still
written for manual setup). Hooks are fail-open: malformed input, irrelevant tools, DB
errors, and missing project DBs exit 0 with no output and never create a `.bossman`
dir in non-bossman projects.

`PostToolUse` records touched files into the `files` table for the active claimed task
(owner priority `agent_id` → `BOSSMAN_AGENT` → `session_id` → `default`, falling back
to the sole active task; bash heredoc/redirect/tee/write_text/sed -i targets are
extracted conservatively) without spending model tokens. `Stop`/`SubagentStop` block
exit while the agent holds unclosed `in_progress` claims, capped at 2 blocks per task
(Claude Code's own 8-continuation cap plus `stop_hook_active` are extra backstops).

`done --verify "<cmd>"` runs the command in the repo dir before closing: exit 0 sets
`verified=1`/`verify_cmd`, non-zero leaves the task `in_progress` with a `verify
failed` note (force close with `--unverified`). `verified` appears in `done`, `status`,
`show`, and compact `list`. Schema upgrades to `PRAGMA user_version=4` automatically;
`memories_fts` is only rebuilt when migrating from pre-v3 layouts (v3→v4 keeps rows,
no duplicates).

## Quickstart

```sh
bossman init
bossman add "Fix session expiry on refresh" --kind ticket --label auth
bossman next
bossman start bm_abc123 --lease 30m
bossman note bm_abc123 "Reproduced; refresh token reused after rotation"
bossman done bm_abc123 --result "Fixed rotation race" --learn "Refresh tokens are single-use; detect reuse"
bossman remember "Auth sessions live in cookies; tokens are single-use" --kind fact --tag auth
bossman recall "auth token rotation"
```

Not in the MVP: the MCP server and HTTP dashboard are intentionally deferred; see
[docs/pivot-plan.md](docs/pivot-plan.md) Phase 5.
