---
name: bossman
description: Use bossman CLI (not markdown TODOs or sqlite3) to claim tasks, track parallel agent status, and store or recall project decisions and learnings.
---
# bossman

Local issue ledger + memory DB. Use ONLY the `bossman` CLI — never `sqlite3` or raw DB access, and never markdown task/TODO/handoff files for live state. Always pass `--agent <id>` (or set `BOSSMAN_AGENT`).

Loop:
- Orient: `bossman prime --compact` (or `bossman ready` / `bossman next`); `.bossman/session-start.sh` runs `bossman prime --hook-json`
- Claim (required BEFORE editing code): `bossman start <id> --agent <id>`
- Progress: `bossman note <id> "..."`
- Finish (tests must pass first): `bossman done <id> --result "..." --learn "one durable takeaway"` (prefer `--learn` over a separate `remember` on task completion) or `bossman fail <id> --reason "..."`
- Memory: `bossman recall "query" --limit 5` before re-reading large docs; `bossman remember "..." --kind decision --supersedes <old-id>` when replacing stale facts; `bossman recall --all --limit 50` to list memories.
- Board for humans/orchestrators: `bossman status --agents`
- Dead owner recovery: `bossman start <id> --force --agent <new-id>` (confirmed dead owner only); voluntarily drop own task: `bossman release <id>`.

Close-out rule before finishing your turn: every task you started is `done`, `fail`, or `release`d — if intentionally left `in_progress` because blocked, record a `note` explaining the blocker first. Never run `sleep` loops to wait on other agents. As a dispatched subagent: do your one assigned task and return its id + result summary to the orchestrator, then stop.

Read default (non-`--json`) output; pass `--json` only when a script/hook parses it, and keep `--limit` small. For exact flags on all subcommands read [references/commands.md](references/commands.md) or run `bossman <cmd> --help`.
