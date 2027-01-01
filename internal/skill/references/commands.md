# bossman command reference

Read this only when you need exact flags beyond the core loop in SKILL.md.

## Command quick reference

```
bossman init [--no-hooks]                     # .bossman/, DB, skill, AGENTS.md pointer, hooks (.claude + .pi/extensions)
bossman prime [--compact] [--hook-json] [--max-tokens 2000]
              [--max-memories 5] [--max-memory-chars 300] [--agent id] # session brief
bossman add "title" [--body] [--kind issue|spec|map|ticket|milestone]
                    [--parent id] [--blocked-by id,id] [--label l] [--priority 1..5]
bossman list [--status s] [--label l] [--mine] [--limit 50] [--all] [--full]
bossman show <id> [<id>...]                             # task, blockers, children, touched files, last events
bossman ready [--limit 50] [--all] [--full]   # unblocked open tasks, ordered
bossman next [--agent id]                     # your active task, else top ready
bossman start <id> [--lease 30m] [--agent id] [--force] # atomic claim + context
bossman release <id> [--agent id]             # return in_progress task to open pool
bossman note <id> "text" [--agent id]         # progress event + lease renewal; one-line ack
bossman done <id> [--verify "<cmd>"] [--verify-timeout 2m] [--unverified]
              [--result "..."] [--learn "..."] [--agent id] # closes + next_ready (<=5)
bossman fail <id> [--reason "..."] [--agent id]
bossman block <a> <b> / unblock <a> <b> / link <a> <b>
bossman remember "content" [--kind k] [--tag t] [--source s] [--global] [--supersedes id]
bossman recall "query" [--limit 5] [--kind k] [--tag t] [--global]
bossman recall [--all] [--limit 50] [--kind k] [--tag t] [--global] # list memories
bossman search "query" [--limit 10] [--global]
bossman status [--agents]                    # counts, active (with recent_files), recent completions
bossman export                                # .bossman/export/{issues,memories}.jsonl
bossman import [files...]                     # JSONL exports and/or markdown docs
bossman hook post-tool                        # PostToolUse/Pi tool_result: auto-record touched files (stdin JSON)
bossman hook stop                             # Stop/SubagentStop/Pi settle: block while claims are unclosed
```

`list`/`ready` cap at 50 tasks by default (`--limit 0` or `--all` = unlimited) and omit
`body` from `--json` output unless `--full` is passed. `note --json` returns
`{task_id, event_id, lease_until}`. `done --json` returns `{task, next_ready}` where
`next_ready` lists up to 5 ready compact task summaries without `body`.
`done --verify "<cmd>"` runs the command first (exit 0 required unless `--unverified`),
sets `verified`/`verify_cmd`, and leaves the task `in_progress` on failure;
`--verify-timeout` defaults to `2m`. Plain `done` closes unverified.
`show` includes task `verified`, `verify_cmd`, and `files`; `status` active tasks include
`recent_files` (up to 5 paths). `hook post-tool` and `hook stop` are hook entry points for
Claude Code and the installed Pi extension (fail-open, exit 0 silently); `init --no-hooks`
skips installing `.claude/settings.json` and `.pi/extensions/bossman.ts` while still
writing `.bossman/hooks.json`.
`prime --compact` prints a deterministic <=1,400-char brief; `prime --hook-json` wraps it
in Claude Code SessionStart JSON (`hookSpecificOutput.additionalContext`). Compact mode
defaults to 3 memories of 140 chars each.

`bossman export` writes line-delimited JSON to `.bossman/export/`; commit those files to
share task and memory state across machines. `bossman import` loads existing JSONL,
`GLOSSARY.md`, `docs/adr/*.md`, and `PLAN.md` into the store.
