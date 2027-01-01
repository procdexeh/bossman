#!/usr/bin/env python3
"""Regenerate RESULTS.md and trimmed JSON aggregates from the two benchmark run dirs.

Usage: python3 gen_report.py <round1_dir> <round2_dir>
"""
import json
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
r1 = json.loads((Path(sys.argv[1]) / "summary_regraded.json").read_text())
r2 = json.loads((Path(sys.argv[2]) / "summary_clean.json").read_text())

DROP = ("commands_sample", "raw_tail", "raw_text", "trace")


def clean(o):
    if isinstance(o, dict):
        return {k: clean(v) for k, v in o.items() if k not in DROP}
    if isinstance(o, list):
        return [clean(x) for x in o]
    return o


(HERE / "results").mkdir(exist_ok=True)
(HERE / "results" / "round1_summary.json").write_text(json.dumps(clean(r1), indent=2))
(HERE / "results" / "round2_summary.json").write_text(json.dumps(clean(r2), indent=2))

A1 = ["md-shared", "md-files", "bossman"]
A2 = ["md-organic", "md-shared", "md-files", "bossman"]


def tbl(hdr, rows):
    out = ["| " + " | ".join(hdr) + " |", "|" + "|".join(["---"] * len(hdr)) + "|"]
    for label, vals in rows:
        r = [label] + [str(v) for v in vals]
        assert len(r) == len(hdr), (hdr, r)
        out.append("| " + " | ".join(r) + " |")
    return "\n".join(out)


def avg(vals):
    vals = [v for v in vals if isinstance(v, (int, float))]
    return round(sum(vals) / len(vals), 4) if vals else "n/a"


L = ["""# Coordination benchmark results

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
"""]

L.append("\n## 1. Round 1 — disciplined markdown baselines vs bossman (pre-UX-patch build `655969b`)\n")
S1 = r1["sprint"]
L.append(tbl(["Metric"] + A1, [
    ("Code tests passing (of 6)", [S1[a]["code_tests_passed_count"] for a in A1]),
    ("Tracker status accuracy vs tests", [f"{S1[a]['state_accuracy']['accuracy_pct']}%" for a in A1]),
    ("In-progress owner flip-flops (0.5s watcher)", [S1[a]["ledger_watcher"]["in_progress_owner_flips"] for a in A1]),
    ("Worker wall time (s)", [S1[a]["workers_wall_s_approx_concurrent"] for a in A1]),
    ("Worker non-cached input tokens", [sum(w["input"] for w in S1[a]["worker_metrics"].values()) for a in A1]),
    ("Worker total model tokens (incl. cache reads)", [S1[a]["sprint_totals"]["total_model_tokens"] for a in A1]),
    ("Worker cost USD (approx)", [S1[a]["sprint_totals"]["cost_usd"] for a in A1]),
    ("Observer: status score (of 6)", [S1[a]["observer"]["score"]["points"] for a in A1]),
    ("Observer: tool calls", [S1[a]["observer"]["metrics"]["tool_calls"] for a in A1]),
    ("Observer: total model tokens", [S1[a]["observer"]["metrics"]["total_model_tokens"] for a in A1]),
    ("Observer: wall time (s)", [S1[a]["observer"]["wall_s"] for a in A1]),
]))
C1 = r1["crash"]
L.append("\n**Crash + resume (same session id `agent-1` reused):**\n")
L.append(tbl(["Metric"] + A1, [
    ("Real SIGKILL mid-task", [C1[a]["killed_mid_sleep"] for a in A1]),
    ("t1 tests passing at crash / recorded status", [f"{C1[a]['at_crash']['t1_tests_passing']} / {C1[a]['at_crash']['t1_recorded_status']}" for a in A1]),
    ("t2 recorded status at crash", [C1[a]["at_crash"]["t2_recorded_status"] for a in A1]),
    ("Final tests passing (of 2)", [C1[a]["after_resume"]["tests_passed_count"] for a in A1]),
    ("t1 files rewritten in resume (dup work)", [len(C1[a]["after_resume"]["t1_files_changed_during_resume"]) for a in A1]),
    ("Resume wall (s) / model tokens", [f"{C1[a]['after_resume']['resume_wall_s']}s / {C1[a]['resume_metrics']['total_model_tokens']:,}" for a in A1]),
]))
R1 = r1["recall"]
L.append("\n**Small sprawl retrieval (12 current + 8 superseded facts in `DECISIONS.md` + 3 handoffs over ~87 KB real docs; 2 runs/arm, 12 questions/run):**\n")
L.append(tbl(["Metric"] + A1, [
    ("Mean accuracy % / stale-value answers", [f"{avg(x['accuracy_pct'] for x in R1[a]['runs'])}% / {avg(x['stale_value_answers'] for x in R1[a]['runs'])}" for a in A1]),
    ("Mean query wall (s) / tool calls", [f"{avg(x['wall_s'] for x in R1[a]['runs'])}s / {avg(x['metrics']['tool_calls'] for x in R1[a]['runs'])}" for a in A1]),
    ("Mean peak context tokens", [avg(x["metrics"]["max_context_tokens"] for x in R1[a]["runs"]) for a in A1]),
]))

L.append("""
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
""")

S2 = r2["sprint"]
L.append("\n### Concurrent sprint (3 workers, 6 tasks)\n")
L.append(tbl(["Metric"] + A2, [
    ("Code tests passing (of 6)", [S2[a]["code_tests_passed_count"] for a in A2]),
    ("Tasks with >1 distinct code writer", [S2[a]["multi_editor_task_count"] for a in A2]),
    ("Which tasks had >1 code writer", [", ".join(S2[a]["multi_editor_tasks"]) or "none" for a in A2]),
    ("Markdown files at end (all `*.md`)", [S2[a]["md_files_at_end_total"] for a in A2]),
    ("Worker wall time (s)", [S2[a]["wall_s_max_worker_elapsed"] for a in A2]),
    ("Worker non-cached input tokens", [S2[a]["sprint_totals"]["noncached_input_tokens"] for a in A2]),
    ("Worker total model tokens (incl. cache reads)", [S2[a]["sprint_totals"]["total_model_tokens"] for a in A2]),
    ("Worker cost USD (approx)", [S2[a]["sprint_totals"]["cost_usd"] for a in A2]),
    ("Observer ground-truth score (of 4)", [S2[a]["observer"]["score"]["points"] for a in A2]),
]))
C2 = r2["crash"]
L.append("\n### Crash (`SIGKILL`) + replacement-agent resume (new identity)\n")
L.append(tbl(["Metric"] + A2, [
    ("t1 passing / recorded status at crash", [f"{C2[a]['at_crash']['t1_tests_passing']} / {C2[a]['at_crash']['t1_recorded_status']}" for a in A2]),
    ("t2 recorded status at crash", [C2[a]["at_crash"]["t2_recorded_status"] for a in A2]),
    ("Final tests passing (of 2)", [C2[a]["after_resume"]["tests_passed_count"] for a in A2]),
    ("`already claimed` tool errors during resume", [C2[a]["after_resume"]["already_claimed_tool_errors"] for a in A2]),
    ("Resumer knew BatchSize=137 / `chassis_audit`", [f"{C2[a]['after_resume']['resumer_knew_batchsize_137']} / {C2[a]['after_resume']['resumer_knew_audit_table']}" for a in A2]),
    ("Resume wall (s) / model tokens / cost", [f"{C2[a]['after_resume']['resume_wall_s']}s / {C2[a]['resume_metrics']['total_model_tokens']:,} / ${C2[a]['resume_metrics']['cost_usd']:.4f}" for a in A2]),
]))
R2 = r2["recall"]
L.append("\n### Retrieval over 18 scattered markdown files (24 questions, 2 runs/arm)\n")
L.append(tbl(["Metric"] + A2, [
    ("Mean accuracy % / stale-value answers", [f"{avg(x['accuracy_pct'] for x in R2[a]['runs'])}% / {avg(x['stale_value_answers'] for x in R2[a]['runs'])}" for a in A2]),
    ("Mean non-cached input tokens", [avg(x["metrics"]["input"] for x in R2[a]["runs"]) for a in A2]),
    ("Mean peak context tokens", [avg(x["metrics"]["max_context_tokens"] for x in R2[a]["runs"]) for a in A2]),
    ("Mean total model tokens (incl. cache)", [round(avg(x["metrics"]["total_model_tokens"] for x in R2[a]["runs"])) for a in A2]),
    ("Mean tool calls / wall time (s)", [f"{avg(x['metrics']['tool_calls'] for x in R2[a]['runs'])} / {avg(x['wall_s'] for x in R2[a]['runs'])}" for a in A2]),
]))

L.append("""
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
""")

(HERE / "RESULTS.md").write_text("\n".join(L) + "\n")
print("wrote RESULTS.md")
