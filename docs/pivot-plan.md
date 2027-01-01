# Bossman Pivot Plan

Date: 2027-01-01. Status: proposal.

## 1. Where the project is

**Stated goal (docs):** single Go binary over SQLite that gives coding agents task
orchestration: CLI (`add/list/done`), MCP server (`bossman mcp`), read-only HTTP
dashboard. Later `.opencode/` docs expand this to task trees, blockers, learnings,
`knowledge_search`, `task_next`, `task_start` context assembly, codemode.

**Actual state (~1.2k LOC):**

| Piece | State |
|---|---|
| `internal/db/db.go` | Real. `tasks` + `task_blockers`, WAL, `SetMaxOpenConns(1)`, xid IDs, context-aware queries. |
| `internal/mcp/*` | Real but hand-rolled against MCP **2025-03-26**: `initialize` handshake state machine, JSON-RPC batching, `ping`, cancellation. No `outputSchema`. |
| `internal/tools/*` | 5 task tools + 3 blocker tools via a clean registry. |
| `internal/http/server.go` | Stub `/`, `/health`, broken `POST /task` (`db.InsertTask` signature mismatch). **Does not compile.** |
| `cmd/bossman/main.go` | Only opens `./bossman.db` and runs HTTP. No subcommands at all. |
| Tests | None. |
| Docs | Ambitious (`docs/architecture.md`, `.opencode/*.md` ~3k lines) but describe things that don't exist. DB location conflicts: `~/.bossman/` vs `./bossman.db`. |

**Verdict:** ~40% of a generic task-CRUD library, 0% of a usable product. The task-tracker
framing competes with beads (30k★, now Dolt-backed), GitHub/Linear, and every GSD/BMAD/spec-kit
flow. It also loses the thing the user actually wants: *per-project* storage.

## 2. The real problem to own

Agent knowledge and run-state currently live in markdown:

- durable context: `AGENTS.md`, `CLAUDE.md`, `GLOSSARY.md`, `docs/adr/*.md`, `MEMORY.md`, `.opencode/*.md`
- plans/tickets: `PLAN.md`, spec-kit `.specify/`, BMAD `_bmad/`, handoff md in `$TMPDIR`
- parallel-subagent state: whoever wrote last to the md file wins; no query, no search,
  whole file re-read every turn (token cost), stale claims, racy updates, no links/deps.

Markdown is great for always-injected, human-read, git-diffed documents. It is a bad
database for queryable/retrievable/ephemeral state. That gap is the product.

**Positioning:** *a project-local SQLite issue tracker + knowledge index that agent skills
read and write through a small CLI.* Not a project manager, not a markdown replacement.

## 3. What the Jan 2027 landscape says (verified)

Sources: modelcontextprotocol.io, agentskills.io, github.com/gastownhall/beads,
github.com/mattpocock/skills, github.com/obra/superpowers, github.com/basicmachines-co/basic-memory,
Anthropic context-engineering post.

- **MCP spec latest stable is `2026-07-28`** (revisions: 2025-03-26, 2025-06-18, 2025-11-25,
  2026-07-28; next ~2027-03-30). Relevant changes: structured output (`outputSchema`/
  `structuredContent`) since 2025-06-18, batching **removed** 2025-06-18, stateless core
  (no `initialize` handshake, `server/discover`) 2026-07-28, Tasks as extension. Bossman's
  MCP layer targets a spec two revisions old.
- **Agent Skills are a cross-harness standard** (agentskills.io, `.agents/skills/`,
  `.claude/skills/`, `SKILL.md` + progressive disclosure). Most popular: `mattpocock/skills`
  (364k★), `obra/superpowers` (347k★), `anthropics/skills` (214k★).
- **The popular skills already assume an external tracker.** Matt Pocock's `to-tickets`,
  `to-spec`, `wayfinder`, `domain-modeling`, `retro`, `handoff` all publish to "the repo's
  issue tracker" plus `GLOSSARY.md`/`docs/adr/`; `handoff` is a throwaway md file in `$TMPDIR`.
  Superpowers' `dispatching-parallel-agents` / `subagent-driven-development` have no shared
  store for who is doing what. These are exactly the seams bossman should fill.
- **Beads validates task tracking but abandoned SQLite** (0.58.0, Mar 2026) for Dolt to get
  multi-agent merges/sync. Cost: heavy backend, embedded Dolt, migration pain (open issues),
  and memory model still under redesign. A single-binary SQLite tool for one repo/one machine
  (plus JSONL export) is a defensible niche, not a dead end.
- **Basic Memory is the closest proven pattern**: markdown as human-facing surface +
  rebuildable SQLite index, FTS + optional vectors. But it is doc-first; bossman can be
  db-first with optional markdown export.
- **Retrieval best practice:** FTS5/BM25 first (cheap, deterministic, good on identifiers and
  paths), snippets not whole documents, progressive disclosure. Embeddings/hybrid are additive,
  not table stakes; `sqlite-vec` is still pre-v1 (v0.1.9, Mar 2026).
- **Interface order:** CLI + hooks when the agent has a shell (beads docs explicitly prefer
  CLI for context efficiency); MCP for no-shell clients; a skill for discovery/triggering.
  Code mode is for large tool surfaces, not a small tool set — do not build it now.
- **Never commit a binary SQLite DB.** Working store local/gitignored; export JSONL/markdown
  for git and cross-machine exchange.

## 4. Proposed pivot

**Name the job:** `bossman` = the local issue tracker + memory index for coding agents in a
repo. SQLite is the source of truth; the agent talks to it through `bossman` CLI; a bundled
skill tells the agent when to use it; MCP is a thin optional bridge.

### 4.1 Storage layout

- Working DB: `<repo>/.bossman/bossman.db` (gitignored), resolved from repo root; with
  `git worktree` resolve to the common git dir so parallel worktrees share one ledger
  (`git rev-parse --git-common-dir`) — revisit if isolation is preferred.
- Global DB: `~/.bossman/global.db` for cross-project memories (`--global` flag only).
- `BOSSMAN_DB` env override. WAL, `busy_timeout=5000`, `foreign_keys=ON`, single writer.
- Git-facing artifacts: `bossman export` renders `.bossman/export/{issues,memories}.jsonl`
  and optionally markdown (glossary/ADRs) that *can* be committed. Import reads existing
  md (GLOSSARY.md, docs/adr, PLAN.md, handoffs) once, with content hashes to skip unchanged.

### 4.2 Schema v2 (4 tables + FTS)

- `tasks`: id (`bm_xxx`, short), kind (`issue|spec|map|ticket|milestone`), title, body (md),
  status (`open|in_progress|blocked|done|failed|cancelled`), priority, parent_id, labels (json),
  owner (agent/session id), branch, worktree, lease_until, created/updated/closed timestamps.
- `edges`: `(from_id, to_id, kind)` with kinds `blocks|child_of|relates|duplicates|supersedes`.
  Replaces `task_blockers`; `ready` = open tasks with no open `blocks` predecessor.
- `memories`: id, `scope` (`project|global`), `kind` (`fact|decision|learning|glossary|adr|handoff`),
  content, `source` (path or task id), `content_hash` (dedupe), tags, `superseded_by`,
  `created_at`, `last_used_at`. A `memories_fts` FTS5 virtual table (bm25 ranking) is the
  retrieval surface; return snippets + ids, not full bodies.
- `events`: append-only log `(id, task_id, agent, kind, payload, created_at)` for
  `started|progress|note|done|failed|heartbeat`. Task status is derived/validated from events,
  so "what are subagents doing" is a query (`bossman status --agents`), not a contested md file.
- Optional later: `files(path, task_id, agent, action)` for touched-files context.

### 4.3 Interface

CLI first (`--json` everywhere, human output by default):

```
bossman init                      # create .bossman/, gitignore entry, install skill
bossman prime                     # ONE-CALL session start: active task + inbox + recent learnings + hint
bossman add "..." [--parent --blocked-by --kind --label --priority]
bossman list [--status --label --mine]     bossman show <id>
bossman ready                     # unblocked open tasks, ordered
bossman next                      # best next task (ready => mine)
bossman start <id> [--lease 30m]  # atomic claim + heartbeat; prints context (parent chain, learnings, sibling status)
bossman note <id> "..."           # progress event
bossman done <id> --result "..." [--learn "..."]   bossman fail <id> --reason "..."
bossman block <a> <b> / unblock / link <a> <b>
bossman remember "..." [--kind --tag --source]     # dedupes by hash, returns existing id if dup
bossman recall "query" [--limit --kind]            # FTS5 snippets
bossman search "query"                             # tasks + memories
bossman status [--agents --json]                   # stale leases, in-progress work
bossman export / import
```

MCP (`bossman mcp`) stays, but as an optional bridge: move to spec 2025-11-25 minimum
(stateless 2026-07-28 if cheap), drop batching/`initialize` handshake as required by the
chosen revision, add `outputSchema`/`structuredContent`, annotations, small tool set
(`prime`, `ready`, `start`, `done`, `remember`, `recall`). No separate tool taxonomy from CLI.

HTTP dashboard: delete from core. Reintroduce later as `bossman ui` if the data is there.

Skill: `skills/bossman/SKILL.md` (progressive disclosure). `AGENTS.md` gets one pointer line:
"Track work and project knowledge with `bossman`; run `bossman prime` at session start."
SessionStart hook template runs `bossman prime --json` so compliance does not depend on
prompt adherence (which drifts).

### 4.4 How it plugs into existing popular skills

- Matt Pocock skills: provide a tracker adapter skill / doc mapping "create ticket / list
  ready / close" to `bossman add/ready/done`, and `kind=decision|spec|adr|glossary` memories.
  `bossman export --markdown` can materialize `GLOSSARY.md` + `docs/adr/` when a human wants
  files; markdown is a view, SQLite is the store.
- Superpowers parallel agents: `start` lease + `note` events give a shared, atomic status
  board across subagents and worktrees.
- spec-kit / BMAD / handoff: `bossman import <paths>` ingests their markdown once; `prime`
  replaces handoff files.

### 4.5 Retrieval

- v1: FTS5 BM25 over `memories` (and task title/body), `recall` returns top-N snippets with
  ids + source, token-bounded. Explicit `--kind`, `--tag`, scope filters.
- Dedupe/supersede: `content_hash` unique-ish; `superseded_by` hides stale facts.
- Compaction: closed tasks roll up a single learning memory; memories have a soft budget
  (e.g. `--max-tokens` on `prime`).
- Later (behind a flag): vectors in a plain table via an external embedder; hybrid fusion.
  Do not depend on `sqlite-vec` pre-v1.

## 5. Phases

| Phase | Work | Done when |
|---|---|---|
| 0. Repair (0.5d) | Delete/fix `internal/http`; `cmd/bossman` dispatch (`init/add/list/done`); move DB to `.bossman/` + `BOSSMAN_DB`; first db/mcp tests. | `go build ./... && go test ./...` green; `bossman add` works. |
| 1. Ledger (2-3d) | Schema v2 migration; `edges`/`events`; CLI `prime/ready/next/start/note/done/fail/block/status`; `--json`; `export/import` JSONL. | Fresh shell: `init` -> `add` -> `next` -> `start` -> process dies -> `prime` resumes with active task. |
| 2. Memory (2-3d) | `memories` + FTS5; `remember/recall/search`; dedupe/supersede; `done --learn` writes a memory. | `recall "auth"` returns relevant snippet, not a whole md file; `prime` token-bounded. |
| 3. Skill/hooks (1-2d) | `skills/bossman/SKILL.md`; `bossman init` installs to `.agents/skills/` (and `.claude/skills/`); SessionStart hook; `AGENTS.md` pointer. | An agent with only the skill runs the loop without human prompts; md state files not re-written. |
| 4. Multi-agent (2-3d) | Leases + heartbeat, stale detection, worktree-common DB resolution, `status --agents`. | Two concurrent agents/worktrees claim disjoint tasks; no double-claim; status shows both. |
| 5. Optional | MCP at 2025-11-25/2026-07-28; `bossman ui`; hybrid search; markdown export polish. | Only after 1-4 have users. |

**Explicit non-goals now:** Dolt/sync daemon, hosted multi-user, embeddings/vector DB,
code mode, replacing `AGENTS.md`/README, generic project management, TUI.

## 6. What survives / what goes

- Keep + adapt: `internal/db` schema/query patterns, `internal/tools` registry shape,
  `internal/mcp` transport/types (rewrite protocol target in phase 5).
- Delete: `internal/http/server.go` (rewrite later as optional UI), README install claims,
  `.opencode/*.md` design docs that describe unbuilt features (fold decisions into this plan
  or `docs/architecture.md`).
- Docs to fix: single canonical DB location; spec version reference; state exactly which
  commands exist.

## 7. Open questions

1. Shared DB across git worktrees vs per-worktree DB — shared is simpler for coordination,
   isolated is simpler for merges. Recommend shared for v1; export handles git.
2. Does the "tracker adapter" for Matt Pocock-style skills need to be upstream (a skill in
   their repo) or is a bossman-shipped adapter skill enough? Recommend ship the adapter first;
   ask upstream if it gets used.
3. Global memories: opt-in `--global` only, or auto-promote repeated project learnings?
   Recommend explicit only for v1.
4. X research: X/Twitter is login-walled to scrapers, so the "potato" account could not be
   identified. GitHub has `Potatohh/everyday-claude` (plain-English Claude skills,
   maintainer of everyday-claude). Need the handle to check the specific person's workflow.
