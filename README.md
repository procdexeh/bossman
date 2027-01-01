# Bossman

Project-local SQLite issue tracker + knowledge index for coding agents.

Status: pre-pivot scaffolding. The schema v2, CLI, and skill described in
[docs/pivot-plan.md](docs/pivot-plan.md) are not built yet. No `bossman` commands exist yet.

Existing internals retained for the pivot:

- `internal/db` - SQLite task layer (schema v1)
- `internal/tools` - task/blocker tool registry
- `internal/mcp` - hand-rolled stdio MCP server targeting spec `2025-03-26` (rewrite in phase 5)

Storage target: `<repo>/.bossman/bossman.db` (gitignored, shared across worktrees),
`BOSSMAN_DB` override, and `~/.bossman/global.db` for `--global` memories.

See [docs/architecture.md](docs/architecture.md) for current internals.

## Build

```sh
go build ./...
go test ./...
```
