# bossman command reference

Read this only when you need exact flags beyond the core loop in SKILL.md.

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
