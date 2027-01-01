---
name: bossman
description: Local issue tracker and memory index for coding agents. Use when creating, claiming, tracking, or closing tasks, checking ready work or blockers, coordinating parallel agents, or storing and recalling project facts, decisions, and learnings.
---

# bossman

`bossman` is the repo's local issue tracker and queryable memory index, backed by
`.bossman/bossman.db` (SQLite, gitignored). The CLI is the interface; `--json` works on
every command for machine-readable output.

**Never query or modify `.bossman/bossman.db` with `sqlite3`.** Use the `bossman` CLI
for all reads and writes (`bossman recall --all --limit 100 --json` to list memories,
`bossman list --status done --json` to list tasks).

## When to use bossman (and when not)

Use bossman for **ephemeral, queryable, or concurrent state**:

- tasks, specs, tickets, milestones, dependencies/blockers
- what each agent is working on right now (leases, notes, status)
- facts, decisions, learnings, glossaries, ADRs, handoffs that you want to retrieve
  without re-reading whole documents

Keep in markdown (do NOT migrate):

- `AGENTS.md` / `CLAUDE.md` durable instructions and human rules
- prose docs, architecture narratives, READMEs
- anything a human edits as the source of truth and expects in git diffs

If a repo skill asks you to "create a ticket", "list ready issues", or "close an issue",
map it to `bossman add`, `bossman ready`, and `bossman done`.

## Session loop

1. At session start run `bossman prime` (or `bossman prime --json` in hooks). It returns
   status counts, active tasks, ready tasks, recent memories, and a hint in one call.
2. Pick work with `bossman next` (your in-progress task, else top ready task) or
   `bossman ready`.
3. Claim it with `bossman start <id> [--lease 30m]`. Never work on a task unless `start`
   succeeds. It prints the parent chain, blockers, siblings, and related memories.
4. As you make milestones, add `bossman note <id> "what changed / what's next"`. Notes
   extend the lease while `in_progress`.
5. Finish with `bossman done <id> --result "..." [--learn "durable takeaway"]` or
   `bossman fail <id> --reason "..."`. `--learn` stores a `learning` memory linked to the
   task in the same transaction.
6. If work turns out blocked by another task, run `bossman block <this> <blocker>`.

## Remember and recall

- Store **short, atomic** items with `bossman remember "..."`:
  - `--kind fact|decision|learning|glossary|adr|handoff`
  - `--tag <tag>` (repeatable), `--source <path-or-task-id>`
  - `--supersedes <memory-id>` when replacing stale knowledge
- Deduping is automatic by content hash; a duplicate returns the existing id with
  `created: false`.
- Before re-reading large docs or source files, try `bossman recall "query"` (BM25
  snippets, superseded memories hidden) or `bossman search "query"` (tasks + memories).
- To list memories, run `bossman recall --all --limit 100 --json` (or `bossman recall`
  with no query). List mode returns full content for non-superseded memories and
  supports `--limit`, `--kind`, and `--tag`.
- Prefer many small facts over one huge dump: snippets are cheaper than whole files.
- Use `--global` on `remember`/`recall`/`search` only for cross-project knowledge.

## Parallel agents and worktrees

- Always identify yourself: pass `--agent <session-or-role-id>` or export `BOSSMAN_AGENT`.
- `bossman start` is an atomic claim with a lease. A different agent cannot claim an
  unexpired lease; expired leases can be reclaimed. Renew with `note`, or re-run `start`.
- Never work a task without a successful `start`. Check `bossman status --agents` to see
  active owners, stale leases, and recent completions even after tasks are done.
- Dead-agent recovery: if a task is leased to a dead agent whose lease has not expired,
  take over with `bossman start <id> --force --agent <new-id>` (or return it to the open
  pool with `bossman release <id>`). Never wait on dead owners. `release` only works on
  `in_progress` tasks and records who released it; `done` preserves the original owner.
- Humans/orchestrators: use `bossman prime` for the session-start brief (including
  counts) and `bossman status --agents` for active work plus recent completions.
- Use `bossman block <a> <b>` (a is blocked by b) instead of informal notes; blocked tasks
  stay out of `bossman ready`.
- **Worker subagents run one task, not a busy-poll loop:** as a spawned subagent, claim
  and finish one ready task (`start` -> work -> `done`/`fail`), then return its id and
  result summary to the orchestrator. Do NOT run `sleep` shell loops waiting on blockers
  or teammates — orchestrators re-dispatch from `bossman ready` / `status --agents`.
- Worktrees share the same database via the repo's common git dir.
- Stop touching markdown state files (`PLAN.md`, handoff files) for live agent state.

## Command quick reference

```
bossman init                                  # create .bossman/, DB, skill, AGENTS.md pointer
bossman prime [--max-tokens 2000]             # one-call session start (counts + brief)
bossman add "title" [--body] [--kind issue|spec|map|ticket|milestone]
                    [--parent id] [--blocked-by id,id] [--label l] [--priority 1..5]
bossman list [--status s] [--label l] [--mine]
bossman show <id>                             # task, blockers, children, last events
bossman ready                                 # unblocked open tasks, ordered
bossman next [--agent id]                     # your active task, else top ready
bossman start <id> [--lease 30m] [--agent id] [--force] # atomic claim + context
bossman release <id> [--agent id]             # return in_progress task to open pool
bossman note <id> "text" [--agent id]         # progress event + lease renewal
bossman done <id> [--result "..."] [--learn "..."] [--agent id]
bossman fail <id> [--reason "..."] [--agent id]
bossman block <a> <b> / unblock <a> <b> / link <a> <b>
bossman remember "content" [--kind k] [--tag t] [--source s] [--global] [--supersedes id]
bossman recall "query" [--limit 5] [--kind k] [--tag t] [--global]
bossman recall [--all] [--limit 50] [--kind k] [--tag t] [--global] # list memories
bossman search "query" [--limit 10] [--global]
bossman status [--agents]                    # counts, active, recent completions
bossman export                                # .bossman/export/{issues,memories}.jsonl
bossman import [files...]                     # JSONL exports and/or markdown docs
```

`bossman export` writes line-delimited JSON to `.bossman/export/`; commit those files to
share task and memory state across machines. `bossman import` loads existing JSONL,
`GLOSSARY.md`, `docs/adr/*.md`, and `PLAN.md` into the store.
