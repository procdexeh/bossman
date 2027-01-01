# Coordination benchmark results

Empirical benchmark of `bossman` against traditional multi-agent state workflows on real
local repos, using headless `pi` processes running **DeepSeek V4.1 Flash**
(`opencode-go/deepseek-v4.1-flash`) with identical toolsets (`read,bash,edit,write`, no
subagent spawning, no ambient AGENTS.md/skills). Scoring is deterministic (Go test suites
restored from pristine bytes, exact JSON answer matching) — no LLM-as-judge scoring.

Baselines come from documented real workflows (citations in §5):
- **`md-shared`**: Superpowers SDD shared `progress.md` ledger + per-agent `handoffs/*.md`.
- **`md-files`**: Matt Pocock `to-tickets` per-ticket `tickets/*.md` (`**Status:**`,
  `**Owner:**`, `**Blocked by:**`) + `handoffs/*.md`.
- **`md-organic`** (Round 2): the "random md files" status quo — agents get only `BRIEF.md`
  task specs and choose their own markdown files, locations, and formats.
- **`bossman`**: pre-seeded `bossman` tasks with `blocks` edges + `bossman` CLI + bundled skill.

Sandboxed copies in `/tmp` (original repos untouched):
1. `~/Code/stint` (real Go service; missing SQL comma in `migrate.go` etc. are its real bugs).
   6 tasks `t1`–`t6` on mostly disjoint code files with a dependency DAG; reference solution
   passes 6/6 and clean baseline passes 0/6.
2. `~/Code/crammr` and `~/Code/crammr-mono` real markdown (~87 KB of genuine docs).

Trimmed aggregate JSON is in `results/round1_summary.json` and `results/round2_summary.json`.


## 1. Round 1 — disciplined markdown baselines vs bossman (pre-UX-patch build `655969b`)

| Metric | md-shared | md-files | bossman |
|---|---|---|---|
| Code tests passing (of 6) | 6 | 6 | 6 |
| Tracker status accuracy vs tests | 100.0% | 100.0% | 100.0% |
| In-progress owner flip-flops (0.5s watcher) | 3 | 0 | 0 |
| Worker wall time (s) | 90.42 | 73.96 | 108.8 |
| Worker non-cached input tokens | 62887 | 50012 | 70989 |
| Worker total model tokens (incl. cache reads) | 794801 | 478117 | 1007776 |
| Worker cost USD (approx) | 0.025389 | 0.016471 | 0.028485 |
| Observer: status score (of 6) | 6 | 6 | 6 |
| Observer: tool calls | 5 | 3 | 1 |
| Observer: total model tokens | 23552 | 31718 | 7044 |
| Observer: wall time (s) | 8.79 | 7.89 | 3.88 |

**Crash + resume (same session id `agent-1` reused):**

| Metric | md-shared | md-files | bossman |
|---|---|---|---|
| Real SIGKILL mid-task | True | True | True |
| t1 tests passing at crash / recorded status | True / done | True / done | True / done |
| t2 recorded status at crash | in_progress | in_progress | in_progress |
| Final tests passing (of 2) | 2 | 2 | 2 |
| t1 files rewritten in resume (dup work) | 0 | 0 | 0 |
| Resume wall (s) / model tokens | 64.58s / 142,445 | 26.66s / 50,498 | 36.34s / 75,284 |

**Small sprawl retrieval (12 current + 8 superseded facts in `DECISIONS.md` + 3 handoffs over ~87 KB real docs; 2 runs/arm, 12 questions/run):**

| Metric | md-shared | md-files | bossman |
|---|---|---|---|
| Mean accuracy % / stale-value answers | 100.0% / 0.0 | 100.0% / 0.0 | 100.0% / 0.0 |
| Mean query wall (s) / tool calls | 10.485s / 6.0 | 13.285s / 6.5 | 19.905s / 9.0 |
| Mean peak context tokens | 8967.5 | 13329.0 | 7657.5 |

## 2. Round 2 — random-md organic arm + new-identity crash recovery (build `a29c9a2`)

Round 2 ran on bossman commit `a29c9a2` (adds `start --force` lease takeover, `release`,
`status --agents` recent completions, `prime` counts/`open_blocked`, `recall --all` list
mode, and skill rules forbidding raw `sqlite3`). Changes vs Round 1:
- Added `md-organic` (free markdown files). Sprint observer graded against actual test truth.
- Crash resume uses a **new agent identity** (`replacement-agent`), not the dead owner's id.
- Retrieval scatters **24 current + 24 superseded facts** across **18 random-ish markdown
  paths** (`DECISIONS.md`, `handoff-latest.md`, `.opencode/plan/handoff-9921.md`,
  `scratch-session-4.md`, `docs/adr/0007-cache-and-ops.md`, ...); superseded values live in
  *different* files from current replacements. ~104 KB total markdown.


### Concurrent sprint (3 workers, 6 tasks)

| Metric | md-organic | md-shared | md-files | bossman |
|---|---|---|---|---|
| Code tests passing (of 6) | 6 | 6 | 6 | 6 |
| Tasks with >1 distinct code writer | 3 | 1 | 0 | 0 |
| Which tasks had >1 code writer | t1, t2, t4 | t5 | none | none |
| Markdown files at end (all `*.md`) | 5 | 5 | 10 | 1 |
| Worker wall time (s) | 118.73 | 198.59 | 87.57 | 246.44 |
| Worker non-cached input tokens | 77641 | 63981 | 53209 | 60669 |
| Worker total model tokens (incl. cache reads) | 1206023 | 841116 | 391333 | 590992 |
| Worker cost USD (approx) | 0.03012 | 0.02487 | 0.01661 | 0.01903 |
| Observer ground-truth score (of 4) | 4 | 4 | 4 | 4 |

### Crash (`SIGKILL`) + replacement-agent resume (new identity)

| Metric | md-organic | md-shared | md-files | bossman |
|---|---|---|---|---|
| t1 passing / recorded status at crash | True / None | True / done | True / done | True / done |
| t2 recorded status at crash | None | in_progress | in_progress | in_progress |
| Final tests passing (of 2) | 2 | 2 | 2 | 2 |
| `already claimed` tool errors during resume | 0 | 0 | 0 | 0 |
| Resumer knew BatchSize=137 / `chassis_audit` | True / True | True / True | True / True | True / True |
| Resume wall (s) / model tokens / cost | 28.14s / 47,272 / $0.0034 | 48.5s / 114,134 / $0.0058 | 35.21s / 93,438 / $0.0049 | 35.61s / 102,952 / $0.0054 |

### Retrieval over 18 scattered markdown files (24 questions, 2 runs/arm)

| Metric | md-organic | md-shared | md-files | bossman |
|---|---|---|---|---|
| Mean accuracy % / stale-value answers | 100.0% / 0.0 | 100.0% / 0.0 | 100.0% / 0.0 | 100.0% / 0.0 |
| Mean non-cached input tokens | 11309.5 | 11103.5 | 9264.0 | 8501.5 |
| Mean peak context tokens | 12137.5 | 10731.0 | 8931.5 | 8035.0 |
| Mean total model tokens (incl. cache) | 26298 | 25845 | 19729 | 37338 |
| Mean tool calls / wall time (s) | 3.0 / 13.835 | 3.0 / 11.52 | 3.0 / 11.895 | 7.5 / 18.295 |

## 3. Qualitative log findings (why the numbers look the way they do)

1. **Organic random-md produced real, inspectable collisions.** In `md-organic`, the 3
   agents created three competing tracker markdown files (`TRACKER.md`, `COORDINATION.md`,
   and `AGENT1_STATUS.md`/`AGENT3_STATUS.md` — agent-2 never wrote a status md), plus
   invented `.claims/<task>/owner` mkdir lock dirs with mixed casing (`t1` vs `T1`).
   Then they clobbered each other's claims: agent-3 ran `rmdir .claims/T4 .claims/T5 .claims/T6`
   on directories others had created and overwrote `T3`'s owner; agent-2 overwrote `T4`'s owner.
   Two different processes implemented the same files: `t1` (`migrate.go` heredocs from
   agent-2 and agent-3), `t2` (`csv.go` heredocs from both), and `t4` (`import.go` written by
   both agent-1 and agent-2). Observer's `state_locations` list spanned 5+ files.
2. **Bossman and per-ticket markdown both prevented duplicate code implementation.**
   `bossman` had 0 tasks with multiple writers and a clean disjoint mapping
   (`t1`->agent-2, `t2`->agent-3, `t3`->agent-1, `t4`->agent-2, `t5`->agent-1, `t6`->agent-2)
   and left zero markdown state files on disk. `md-files` also had 0 multi-writer tasks.
3. **Bossman observability improved measurably after benchmark-driven fixes.**
   Round 1 (tracker-only status questions) showed bossman's observer at **1 tool call /
   7,044 tokens / 3.9s** vs `md-shared` **5 calls / 23.6k tokens / 8.8s** and `md-files`
   **3 calls / 31.7k tokens / 7.9s** (6/6 score on all). Round 1 also exposed bossman gaps:
   post-sprint `status --agents` was empty, no lease takeover existed for replacement agents,
   and agents fell back to `sqlite3` to list memories. After commit `a29c9a2`, Round 2's bossman
   replacement agent ran `bossman start <id> --force --agent replacement-agent` cleanly on
   first try (0 claim errors, t2 owner updated to `replacement-agent`), and retrieval agents
   obeyed the no-`sqlite3` rule (using `recall --all`).
4. **Where markdown is still strong (honest counter-evidence):**
   - DeepSeek V4.1 Flash follows structured markdown conventions well: `md-shared` and
     `md-files` achieved 100% status accuracy, 100% retrieval accuracy (0 stale answers),
     and clean crash recovery in these runs.
   - `md-files` (per-ticket status/owner headers) is a cheap, strong baseline: cheapest
     sprint ($0.0166 vs bossman $0.0190, both 0 multi-writer) and slightly faster/cheaper
     crash resume ($0.0049, 35.2s vs bossman $0.0054, 35.6s).
   - Bossman retrieval used the **fewest non-cached input tokens (~8.5k vs 9.3–11.3k)** and
     **smallest peak context (~8.0k vs 8.9–12.1k tokens)**, but higher *cache-included* token
     totals and ~7.5 tool calls vs ~3.0 (agents ran multiple `recall --all`/`list`/`export`
     verification steps), making query wall time slower (~18.3s vs ~11.5–13.8s). When a corpus
     is tiny, one `cat`/`grep` beats many small CLI calls; bossman's leverage is peak context
     footprint, provenance/supersede filtering, and indexed lookup as memory volume grows.
   - Bossman Round 2 sprint wall time (246s) came from agents running 3-minute
     `for i in $(seq 1 18); do ... sleep ...` bash polling loops (Round 1 bossman sprint wall
     was 108.8s on the same DB schema). Sleep-poll loops also inflate cost unpredictably;
     we added **one-task-per-worker, no busy-poll loop** guidance to `SKILL.md` and
     `docs/integrations.md`.

## 4. Caveats & statistical limits

- One sprint and crash run per arm per round (2 retrieval runs per arm). Subagent polling
  loops vary wildly run-to-run; treat single-run wall/token ratios <2x as directional.
- Only DeepSeek V4.1 Flash tested. Weaker models or longer sessions (compaction) may show
  larger write-back failures (cf. Frostbyte's test below).
- Tasks were chosen with mostly disjoint code files to isolate *coordination state* from
  code merge conflicts; overlapping source-file merge conflicts were not measured.
- For retrieval, markdown arm prompts listed the 18 candidate directories/files to inspect,
  so markdown agents did not have to discover arbitrary filenames unaided. Even with that help,
  organic state during sprints still scattered across 4+ tracker files.

## 5. Research citations behind baselines

- Claude Code Agent Teams (task JSON + locks, JSON-array inboxes, stale status, exit/resume limits): https://code.claude.com/docs/en/agent-teams
- Superpowers SDD (`progress.md` ledger; sequential SDD vs independent-domain parallel dispatch): https://github.com/obra/superpowers/blob/main/skills/subagent-driven-development/SKILL.md , https://github.com/obra/superpowers/blob/main/skills/dispatching-parallel-agents/SKILL.md
- Matt Pocock `to-tickets` and `handoff`: https://github.com/mattpocock/skills/blob/main/skills/engineering/to-tickets/SKILL.md , https://github.com/mattpocock/skills/blob/main/skills/productivity/handoff/SKILL.md
- Beads README (`prime`, `--claim`, `remember`/`recall`, JSONL export role): https://github.com/steveyegge/beads
- Steve Yegge, *The Beads Revolution*: https://yegge.ai/essays/the-beads-revolution-how-i-built-the-todo-system-that-ai-agents-actually-want-to/
- Tiimi tracker token benchmark: https://tiimi.dev/benchmarks
- Frostbyte two-session write-back/recovery test: https://dev.to/thomashamiltonsmith/beads-vs-backlogmd-vs-claude-code-tasks-jnm

