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
| Close an issue | `bossman done <id> --verify "<test cmd>" --result "..." [--learn "..."]` (also returns `next_ready`; omit `--verify` if unverified) |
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
5. On completion: `bossman done <id> --verify "<test cmd>" --result "..." --learn "..."`,
   which runs the verification, stores a learning memory, and refuses to close on a
   non-zero exit unless `--unverified` is passed.

The orchestrator polls `bossman status --agents --json` for active owners and stale
leases rather than reading handoff markdown from a temp directory.

## Claude Code hooks

`bossman init` now installs all hooks automatically: it writes
`.bossman/session-start.sh`, `.bossman/post-tool.sh`, `.bossman/stop.sh` (0755) and
`.bossman/hooks.json`, then idempotently merges `SessionStart`, `PostToolUse` (matcher
`Edit|Write|MultiEdit|NotebookEdit|Bash`), `Stop`, and `SubagentStop` hook groups into
`.claude/settings.json` using absolute script paths. Existing settings keys and custom
hook groups are preserved, and re-running `init` never duplicates bossman hooks.

- `SessionStart` → `exec bossman prime --hook-json` (compact brief wrapped in
  `hookSpecificOutput.additionalContext`; plain-text hooks can use `--compact`).
- `PostToolUse` → `exec bossman hook post-tool` records touched files into `files` for
  the active claimed task (Edit/Write/MultiEdit/NotebookEdit plus conservative Bash
  write-path extraction) with no model tokens spent.
- `Stop` / `SubagentStop` → `exec bossman hook stop` blocks finishing while unclosed
  `in_progress` claims remain (up to 2 blocks per task) and resolves owners via
  `BOSSMAN_AGENT`/`agent_id`/`session_id`/`default`; subagent stops include `agent_id`.

All hooks are fail-open (exit 0 silently on errors/irrelevant tools) and never create a
DB in a non-bossman project. Pass `bossman init --no-hooks` to skip modifying
`.claude/settings.json`; `.bossman/hooks.json` is still written as a manual template.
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
