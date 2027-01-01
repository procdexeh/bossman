# Bossman Architecture

Bossman is a project-local SQLite issue tracker + knowledge index that coding agents
read and write through a small CLI. See [pivot-plan.md](pivot-plan.md) for the product
plan and phased implementation.

## Current Status

This repo is being trimmed toward the pivot. The old HTTP server and `.opencode` design
docs are removed. The following internals are kept for reuse:

| Component | Location | State |
|---|---|---|
| SQLite task layer (schema v1) | `internal/db/db.go` | Works: `tasks` + `task_blockers`, WAL, `SetMaxOpenConns(1)`, context-aware queries |
| Tool registry | `internal/tools/*.go` | Works: 5 task tools + 3 blocker tools |
| MCP server | `internal/mcp/*.go` | Works against MCP `2025-03-26`; protocol target rewrite is phase 5 |
| Entry point | `cmd/bossman/main.go` | Stub: no commands implemented yet |

There is no CLI yet. The pivot plan defines the target commands (`init`, `prime`, `add`,
`list`, `show`, `ready`, `next`, `start`, `note`, `done`, `fail`, `block`, `unblock`,
`link`, `remember`, `recall`, `search`, `status`, `export`, `import`, `mcp`); none are
implemented.

## Storage

- Working DB: `<repo>/.bossman/bossman.db` (gitignored), shared across git worktrees via
  the common git dir.
- Global DB: `~/.bossman/global.db` for cross-project memories (`--global` only).
- Override: `BOSSMAN_DB`.
- Connection settings: WAL, `busy_timeout=5000`, `foreign_keys=ON`, `SetMaxOpenConns(1)`.
- Exports: `.bossman/export/{issues,memories}.jsonl` (committable); never commit the
  binary SQLite DB.

Schema v2 (`tasks`, `edges`, `memories` + `memories_fts`, `events`) is specified in
`docs/pivot-plan.md` section 4.2. The current `internal/db` still implements schema v1
(`tasks` + `task_blockers`).

## Interfaces

- CLI first: `bossman` subcommands, human output by default, `--json` everywhere.
- MCP optional bridge: exists in `internal/mcp`, currently targets spec `2025-03-26`.
  Target is `2025-11-25` minimum or stateless `2026-07-28` in phase 5, with
  `outputSchema`/`structuredContent`; batching and the required `initialize` handshake
  are obsolete in newer revisions.
- HTTP dashboard: removed from core; may return later as `bossman ui`.
- Skill: `skills/bossman/SKILL.md` (not created yet).

## Key Invariants

- SQLite is the source of truth; markdown is an optional exported view.
- The repo-local DB is gitignored; JSONL/markdown exports are the git-facing artifacts.
- CLI and MCP share one tool/taxonomy surface; no separate MCP-only semantics.
