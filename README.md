# Bossman

A local SQLite issue tracker and full-text memory index for coding agents.

Bossman gives agents one shared, queryable place for tasks, dependencies, claims
(leases), progress events, and project learnings — instead of scattering state
across `PLAN.md` checklists, `.opencode/` plans, and throwaway handoff files. It is
a single Go binary, CLI-first, with a bundled agent skill and optional Claude Code and
Pi hooks. SQLite is the source of truth.

## Give it to your agent

Open your coding agent in **your project's folder** (not this repo) and paste:

```text
Set up and start using bossman (https://github.com/procdexeh/bossman) in this project.

bossman is a local SQLite issue tracker and memory index for coding agents. It runs
locally with no server or daemon; its database lives in .bossman/bossman.db (gitignored).

1. Install the CLI onto my PATH (either method is fine):
   - Go install: `go install github.com/procdexeh/bossman/cmd/bossman@latest` (requires Go 1.25+).
     The binary lands in `$(go env GOPATH)/bin`, which must be on my PATH.
   - Or from source: in a temporary directory outside this project, run
     `git clone --depth 1 https://github.com/procdexeh/bossman.git`, build with
     `go build -o bossman-bin ./cmd/bossman` inside that clone, install `bossman-bin` as
     ~/.local/bin/bossman (creating ~/.local/bin if needed), and clean up the temporary clone.
   - Do not clone bossman into this project. Verify `command -v bossman` resolves bossman on
     PATH in a normal shell; if the install directory is not on PATH, tell me the exact line
     to add to my shell profile.

2. Initialize in THIS project's root directory:
   - Run `bossman init` (this creates .bossman/, adds `.bossman/*.db*` to .gitignore, installs
     the skill to .agents/skills/bossman/ and .claude/skills/bossman/, adds one pointer line
     to AGENTS.md, sets up Claude Code hooks in .claude/settings.json, and installs the Pi
     extension bridge to .pi/extensions/bossman.ts).
   - If I tell you not to modify hook/extension files, run `bossman init --no-hooks` instead,
     then manually install `.agents/skills/bossman` for your harness and run
     `bossman prime --compact` at session start.

3. Verify:
   - Run `bossman prime --compact` and confirm it exits 0.
   - Confirm you can read the installed skill file `.agents/skills/bossman/SKILL.md`.

4. Tell me in a few sentences:
   - That bossman is set up and how you will use it.
   - The daily loop: `bossman prime` -> `bossman ready`/`next` -> `bossman start <id>` ->
     work -> `bossman done <id> --verify "<test cmd>" --learn "..."`.
   - That you will never run sqlite3 against its DB and will not keep task state in markdown TODOs.

Safety rules: do not commit anything to my project without asking me. Do not read or edit
.env files or secrets. Never edit `.bossman/bossman.db` directly with sqlite3 or scripts.
```

Prefer to do it yourself? The manual steps are 4 commands:

```sh
# Option A: install from GitHub (binary lands in $(go env GOPATH)/bin; make sure it is on PATH)
go install github.com/procdexeh/bossman/cmd/bossman@latest

# Option B: build from source into ~/.local/bin
git clone https://github.com/procdexeh/bossman.git
cd bossman
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/bossman" ./cmd/bossman   # make sure ~/.local/bin is on your PATH
cd /path/to/your/project

# Then initialize your project:
bossman init
```

### Optional: paste into `AGENTS.md` or `CLAUDE.md`

`bossman init` already adds one pointer line to `AGENTS.md` and installs the skill.
If you want a slightly fuller rule block for a harness that reads `AGENTS.md`/`CLAUDE.md`:

```markdown
This project tracks tasks and durable agent knowledge with `bossman` (CLI).

- Start sessions with `bossman prime --compact`; use `bossman ready` / `bossman next` to find work.
- Claim before editing code with `bossman start <id> --agent <id>`; never work unclaimed tasks.
- Close with `bossman done <id> --verify "<test command>" --learn "<durable takeaway>"`, or `bossman release <id>` if dropping work.
- Store project decisions/facts with `bossman remember` and search before re-reading docs with `bossman recall "query"`.
- Never use sqlite3 on `.bossman/bossman.db`, and never track live task status in markdown TODO or handoff files.
```

## What you can do with it

- **Coordinate parallel subagents without racing on files.**
  `bossman start <id>` is an atomic claim with a lease (`--lease 30m`) in SQLite. Two
  processes cannot claim the same task; `bossman block <a> <b>` keeps `a` out of
  `bossman ready` until `b` is done. Git worktrees share one ledger via
  `git rev-parse --git-common-dir`, so agents in separate worktrees see the same board.
  A dead owner's lease can be reclaimed (`--force`) or handed back (`release`).
- **Survive context compaction and session restarts.**
  Tasks, `note` progress events, and memories live outside the model context. Run
  `bossman prime` (or `bossman prime --compact`, ~220 tokens) at session start or after
  compaction to reload active tasks, ready work, and recent learnings in one call.
- **Keep project memory queryable and retire stale facts.**
  `bossman remember "..." --kind decision --tag auth` dedupes by content hash.
  `bossman recall "..."` returns top-K FTS5 BM25 snippets (weighted toward tags and
  source) with superseded facts hidden via `--supersedes <old-id>`. `--global` stores
  cross-project memories in `~/.bossman/global.db`.
- **Have machine-checked status, not unchecked `- [x]` boxes.**
  `bossman done <id> --verify "go test ./..."` runs the command before closing and
  refuses to mark `done` if it fails. Verified tasks show `verified=true` in `done`,
  `show`, `list`, and `status`.
- **Observe a whole agent fleet in one command.**
  `bossman status --agents` shows counts, active owners, stale leases, files touched,
  and recent completions grouped by owner.

## When NOT to use it

Honest trade-offs (informed by our own [benchmarks](benchmarks/RESULTS.md) and
[hook results](benchmarks/HOOKS_RESULTS.md)):

- **One agent doing a few small tasks in a single session.** A `TODO.md` is simpler
  and cheaper: in our 4-task solo runs, per-ticket markdown took ~24s and ~37k tokens
  vs ~60–90s and ~120–200k tokens with per-task CLI calls. Bossman pays off when
  **multiple agents** or **multiple sessions** coordinate.
- **Disciplined per-ticket markdown already working for you.** One file per ticket
  (`tickets/01.md` with `Status`/`Owner`/`Blocked by`) matched bossman on write-back
  accuracy on clean disjoint tasks. Don't migrate for its own sake.
- **You want task state in git PR diffs and cross-machine merge sync.** The working
  DB is local and gitignored. `bossman export` writes JSONL you *can* commit, but it
  is an interchange view, not a git-style multi-writer merge system (Beads uses Dolt
  for that; bossman intentionally stays a single-machine local ledger).
- **You can't commit to one source of truth.** Running bossman *alongside* agents
  editing `PLAN.md` for the same tasks causes drift. Use bossman for live run-state
  and keep markdown for human-authored durable docs (`AGENTS.md`, design docs).
- **MCP-only or web-dashboard-first setups.** There is no MCP server or web UI today
  (deferred; see [docs/pivot-plan.md](docs/pivot-plan.md) Phase 5). Claude Code hooks
  (`.claude/settings.json`) and the Pi extension bridge (`.pi/extensions/bossman.ts`) are
  supported out of the box; other harnesses use the skill + `prime` + their own hooks.

## The agent workflow loop

```sh
# Lead / orchestrator sets up a small DAG once:
id1=$(bossman add "Fix auth refresh rotation" --label auth --json | jq -r .id)
id2=$(bossman add "Add refresh regression tests" --blocked-by "$id1" --label auth --json | jq -r .id)

# Worker session (or subagent):
bossman prime --compact
bossman ready
bossman start "$id1" --agent worker-1          # atomic claim; prints task + context memories
# ... write code ...
bossman note "$id1" "Root cause isolated; verifying fix"   # progress note + lease refresh
bossman done "$id1" --verify "go test ./..." --result "Rotation fixed" --learn "Refresh tokens are single-use"
# Output includes `Next ready:` — newly unblocked tasks like id2, no extra query needed.

# Inspect learnings later:
bossman recall "refresh token" --limit 5
bossman status --agents
```

For subagents, give each one a distinct `--agent` id (or set `BOSSMAN_AGENT`) and have
it claim **one** ready task, close or release it, and report back — avoid letting
subagents sit in `sleep` polling loops. More orchestration recipes and tracker-adapter
mappings for skills like `to-tickets` are in [docs/integrations.md](docs/integrations.md).

## Storage and files on disk

- **Working DB:** `<repo>/.bossman/bossman.db` (WAL mode), gitignored via `.bossman/*.db*`.
  Shared across git worktrees because resolution follows the common git dir.
- **Override:** set `BOSSMAN_DB=/path/to/db` to point anywhere explicitly.
- **Global memories:** `--global` on `remember`/`recall`/`search` uses `~/.bossman/global.db`.
- **Git-committable export:** `bossman export` writes `.bossman/export/{issues,memories}.jsonl`
  (the DB itself must never be committed). `bossman import` loads JSONL exports back and
  can ingest markdown files (`GLOSSARY.md`, `docs/adr/*.md`, `PLAN.md`, handoffs) once with
  content-hash dedupe.
- **Schema upgrades:** migrations run automatically via `PRAGMA user_version` (currently
  version 4, including `verified` columns and the `files` telemetry table). Before
  downgrading to an older binary on a database with live work, run `bossman export` first.

## What `bossman init` changes in your repo

Run inside a project root:

- Creates `.bossman/` (and the SQLite DB) and ensures `.bossman/*.db*` is in `.gitignore`.
- Installs the skill + command reference to `.agents/skills/bossman/` and
  `.claude/skills/bossman/`.
- Appends one pointer line to `AGENTS.md` if not already present.
- Unless `--no-hooks` is passed, writes executable scripts in `.bossman/`, merges four
  hook groups into `.claude/settings.json` **idempotently** (preserving existing settings
  and hooks): `SessionStart`, `PostToolUse` (`Edit|Write|MultiEdit|NotebookEdit|Bash`),
  `Stop`, and `SubagentStop`; and installs the Pi extension bridge at
  `.pi/extensions/bossman.ts`. A standalone template is also saved to `.bossman/hooks.json`.
  `--no-hooks` skips both `.claude/settings.json` and `.pi/extensions/bossman.ts`.

### Hooks (Claude Code & Pi) & verified completion

With hooks installed in Claude Code:

- **`SessionStart`** injects `bossman prime --compact` wrapped in Claude Code's
  `hookSpecificOutput.additionalContext` JSON envelope (compact, stable brief).
- **`PostToolUse`** calls `bossman hook post-tool`, which records touched files into
  the `files` table on the agent's active task — with **zero model tokens** and no
  context output. It attributes files by matching task specs and never guesses when
  multiple active claims make ownership ambiguous.
- **`Stop` / `SubagentStop`** call `bossman hook stop`, which blocks finishing up to
  **2 times per task** while that agent still holds `in_progress` claims, prompting
  it to close (`done`), `fail`, or `release` first. Claude Code's own continuation cap
  is an extra backstop.
- **Fail-open design:** malformed input, irrelevant tools, missing DBs, and DB errors
  exit 0 silently. Hooks never disrupt a session and never create a `.bossman` DB in
  non-bossman projects.

Pi (`@earendil-works/pi-coding-agent`) does not read `.claude/settings.json`, so
`bossman init` also writes `.pi/extensions/bossman.ts`. Pi auto-discovers it once the
project is trusted, or load it explicitly with `pi -e .pi/extensions/bossman.ts`:

- **`resources_discover`** registers `.agents/skills/bossman` as a skill path.
- **`before_agent_start`** injects a compact `bossman prime --compact` brief once per
  session, and again after `session_compact`; the brief starts with the bridge's agent id
  and tells the model to pass `--agent <agentId>` (or set `BOSSMAN_AGENT`) so hook
  ownership matches.
- **`tool_result`** forwards successful `bash`/`edit`/`write` results to
  `bossman hook post-tool` to record touched files.
- **`agent_before_settle`** calls `bossman hook stop`; when it returns
  `decision: "block"`, the bridge appends a hidden close-guard message and requests
  continuation. The Go handler caps blocks at **2 per task** (the bridge has an extra
  safety cap of 8 per session).
- **Fail-open & isolated:** every handler is wrapped in try/catch and fails silently, and
  the bridge never writes global `~/.pi` files.

## Commands

All commands support `--json`. IDs accept unique prefixes (e.g. first 8 chars).
Set `BOSSMAN_AGENT` or pass `--agent <id>` to identify workers.

| Command | Description |
|---|---|
| `init [--no-hooks]` | Create DB, gitignore rule, skill, `AGENTS.md` pointer, and (by default) Claude Code hooks + Pi extension |
| `prime [--compact] [--hook-json] [--max-tokens N] [--max-memories N] [--max-memory-chars C]` | Session-start brief: counts, active tasks, ready tasks, recent memories, hint |
| `add "title" [--body s] [--parent id] [--blocked-by id,id] [--kind k] [--label l] [--priority 1-5]` | Create a task (`kind`: `issue`, `spec`, `map`, `ticket`, `milestone`) |
| `list [--status s] [--label l] [--mine] [--limit N] [--all] [--full]` | List tasks; default limit 50, compact output omits `body` unless `--full` |
| `show <id> [<id>...]` | Task detail: body, blockers, children, touched files, last events (batch ids supported) |
| `ready [--limit N] [--all] [--full]` | Open tasks with no unfinished blockers, priority order |
| `next [--agent id]` | Your active in-progress task, else best ready task |
| `start <id> [--lease 30m] [--agent id] [--force]` | Atomic claim; prints context (parents, siblings, related memories). `--force` takes over a dead owner's lease |
| `release <id> [--agent id]` | Return an `in_progress` task to the open pool |
| `note <id> "text" [--agent id]` | Append a progress note (extends lease while in progress); terse output |
| `done <id> [--result s] [--learn s] [--verify cmd] [--verify-timeout 2m] [--unverified]` | Close task, optionally verify + write a `learning` memory; returns `next_ready` |
| `fail <id> [--reason s]` | Mark task failed with reason event |
| `block <a> <b>` / `unblock <a> <b>` / `link <a> <b>` | `block a b` = `a` blocked by `b`; `link` adds a `relates` edge |
| `remember "text" [--kind k] [--tag t] [--source s] [--supersedes id] [--global]` | Store deduped memory (`kind`: `fact`, `decision`, `learning`, `glossary`, `adr`, `handoff`) |
| `recall ["query"] [--limit N] [--kind k] [--tag t] [--all] [--global]` | Weighted FTS5 snippets; `--all` or empty query lists non-superseded memories with full content |
| `search "query" [--limit N] [--global]` | Tokenized keyword match over tasks + FTS5 recall over memories |
| `status [--agents]` | Status counts, active tasks with leases/recent files, recent completions grouped by owner |
| `export` / `import [paths...]` | Write committable JSONL / ingest JSONL and markdown files |
| `hook post-tool` / `hook stop` | Hook entrypoints reading Claude Code JSON on stdin (used by scripts installed by `init` and by the Pi extension bridge) |

Run `bossman --help` or `bossman <command> --help` for exact flags.

## Benchmarks and design notes

We benchmarked bossman against shared markdown ledgers, per-ticket markdown files, and
free-form "random md files" using concurrent DeepSeek agents on real local repos,
including real `SIGKILL` crashes:

- Atomic `start` prevented duplicate implementations where free-form markdown had
  multiple agents rewriting the same files; `start --force` cut dead-owner takeover
  tokens by ~87% vs prompt-only agents doing DB workarounds.
- On small solo tasks, per-ticket markdown was faster and cheaper than CLI round trips.
- Full methodology, numbers, caveats, and sources:
  - [benchmarks/RESULTS.md](benchmarks/RESULTS.md) — markdown vs bossman across rounds
  - [benchmarks/HOOKS_RESULTS.md](benchmarks/HOOKS_RESULTS.md) — hook telemetry & `--verify`
  - [docs/improvement-research.md](docs/improvement-research.md) — skill/storage/language research
  - [docs/architecture.md](docs/architecture.md) and [docs/pivot-plan.md](docs/pivot-plan.md)

## Develop

Requires Go 1.25+ (pure Go SQLite via `modernc.org/sqlite` — no CGO needed to build).

```sh
go build ./...
go vet ./...
go test ./...
```
