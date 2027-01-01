# Integrations

Practical patterns for using bossman with existing agent skills and workflows.
All commands support `--json` for machine-readable output.

## Matt Pocock-style tracker skills

Popular tracker skills assume "the repo's issue tracker" and separate markdown for
glossary/ADRs. Map them to bossman as follows:

| Skill intent | Bossman command |
|---|---|
| Create a ticket / spec | `bossman add "<title>" --kind ticket` or `--kind spec --body ...` |
| List ready issues | `bossman ready --json` |
| Show an issue | `bossman show <id>` |
| Close an issue | `bossman done <id> --result "..." [--learn "..."]` (also returns `next_ready`) |
| Capture a glossary term | `bossman remember "..." --kind glossary --source GLOSSARY.md` |
| Capture an ADR / decision | `bossman remember "..." --kind adr --source docs/adr/...` or `--kind decision` |

`GLOSSARY.md`, `docs/adr/`, and specs remain human-readable views. `bossman import`
ingests existing markdown once; content hashes skip unchanged entries on later runs.
`bossman export` produces `.bossman/export/{issues,memories}.jsonl` when a committed
artifact is wanted.

## Superpowers / parallel subagent coordination

Use bossman as the shared board so parallel subagents and worktrees do not overwrite
handoff or status markdown:

1. The dispatcher creates tasks and orders them with `block` edges
   (`bossman add ...`; `bossman block <a> <b>` means `a` is blocked by `b`).
2. Give each subagent an identity: `BOSSMAN_AGENT=<role>` in the environment (or pass
   `--agent <role>` explicitly).
3. Each subagent runs `bossman next --json` and then `bossman start <id> --agent <role>`.
   If the claim fails (already leased or blocked), it aborts cleanly instead of
   working on a taken task.
4. During work it records progress and heartbeats with `bossman note <id> "..."`.
5. On completion: `bossman done <id> --result "..." --learn "..."`, which also stores
   a learning memory.

The orchestrator polls `bossman status --agents --json` for active owners and stale
leases rather than reading handoff markdown from a temp directory.

## SessionStart hook

`bossman init` generates `.bossman/session-start.sh`:

```sh
#!/bin/sh
exec bossman prime --hook-json
```

`--hook-json` wraps the compact plain-text brief in Claude Code's SessionStart JSON
(`hookSpecificOutput.additionalContext`). For hooks that consume plain text instead,
use `bossman prime --compact`.

Register it in Claude Code's `.claude/settings.json` (the empty matcher is optional):

```json
{
  "hooks": {
    "SessionStart": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "bossman prime --hook-json"
          }
        ]
      }
    ]
  }
}
```

Add one pointer line to `AGENTS.md`:

```md
Track work and project knowledge with `bossman`; run `bossman prime` at session start.
```

`bossman prime` replaces ad hoc handoff files: it returns counts, active tasks, ready
tasks, recent memories, and a next-step hint in one token-bounded call. `bossman prime
--compact` is the deterministic short brief; `bossman prime --hook-json` is its Claude
Code SessionStart wrapper, while `bossman prime --compact` suits plain-text output hooks.

## Subagent lifecycle note (from coordination benchmarks)

In parallel benchmarks, self-coordinating subagents told to keep working until all tasks
finished spent large fractions of wall time and tokens in shell `sleep` polling loops.
Prefer **orchestrator-dispatched, one-task-per-worker** runs: dispatcher assigns or lets a
subagent claim one ready task, subagent runs `start` -> work -> `done`/`fail` and exits,
and orchestrator re-dispatches from `bossman ready` / `bossman status --agents`. Reserve
`start --force` for replacement agents recovering a dead owner's lease.
