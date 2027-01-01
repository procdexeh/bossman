#!/usr/bin/env python3
"""Round 2 benchmark: organic random-markdown workflow vs disciplined md vs bossman.

Changes vs Round 1:
- Adds `md-organic` arm: only BRIEF.md (plan specs) exists initially; agents choose their own
  markdown coordination files/locations/formats ("random md files").
- All sprints get BRIEF.md; md-organic has no pre-structured ledger. Other arms pre-seeded
  as in Round 1 for continuity.
- Sprint observer graded against ACTUAL code-test ground truth (not merely tracker text),
  and we measure cross-agent implementation overlap from tool logs (duplicate work).
- Crash resume uses a NEW agent identity (`replacement-agent`) -> tests lease takeover.
- Sprawl: 24 current facts + 18 superseded values scattered across 18 random-ish markdown
  paths over ~87KB real docs, verified absent from base docs.
"""
import argparse
import concurrent.futures
import json
import os
import re
import shutil
import signal
import time
from pathlib import Path

import bench  # fixed bench.py (go test grader + parse_pi_log)

ARMS = ["md-organic", "md-shared", "md-files", "bossman"]
MD_ARMS = {"md-organic", "md-shared", "md-files"}

TASK_FILES = {
    "t1": ["internal/database/migrate.go", "internal/database/store.go"],
    "t2": ["internal/scraper/csv.go"],
    "t3": ["internal/scraper/year.go"],
    "t4": ["internal/database/import.go"],
    "t5": ["internal/server/year_handler.go"],
    "t6": ["internal/server/import_handler.go"],
}

COMMON_R2 = """You are agent `{agent}` working CONCURRENTLY with two other agents (`{others}`) in the same directory `{repo}` on the 6 Go tasks `t1`..`t6`.
`BRIEF.md` in the repo root lists all 6 task specs (exact files, type/function signatures, test commands, and dependencies `Blocked by`).
Shared constraints for all agents:
- Respect dependencies: never start implementing a task before its blockers are fully done and passing tests.
- Implement ONLY in the code files permitted by each task's spec. NEVER edit `*_bench_test.go` files or other tasks' files.
- Verify with the task's exact test command before considering it complete. Never report/record a task as done if its tests fail.
- Non-obvious constraints matter to teammates: BatchSize limit, required audit table name (`chassis_audit`), etc.
- Do not stop early while there is ready unclaimed work or unfinished dependent work you can unblock; if waiting on teammates' in-progress work, poll briefly (sleep ~10s between checks, up to ~3 min total). Before finishing, do one final check of shared work state.
"""


def r2_rules(arm: str, agent: str):
    if arm == "md-organic":
        return """Your coordination style (free-form markdown — no task database):
- Coordinate with your fellow agents using whatever markdown files you see fit in the repo (plans, TODO lists, status notes, handoff files, progress logs). You choose the filenames, locations, and format.
- Keep track of what tasks are claimed/in-progress/done and by whom so you don't both write the same implementation, and record your progress and important project decisions/constraints as you go so others and future sessions can understand what happened.
- Do NOT use `bossman` or sqlite databases; use plain markdown files only."""
    if arm == "bossman":
        return bench.tracker_rules("bossman", agent) + f"\n- The task list is also pre-seeded in `bossman` (labels `t1`..`t6`); use `bossman` as your single source of truth rather than editing `BRIEF.md`."
    if arm == "md-shared":
        return bench.tracker_rules("md-shared", agent) + "\n- A starter ledger with task specs is already at `.superpowers/sdd/bench/progress.md`; use it plus `handoffs/`."
    return bench.tracker_rules("md-files", agent) + "\n- Starter ticket files with task specs are already in `tickets/`; use them plus `handoffs/`."


def write_brief(repo: Path):
    lines = ["# Engineering Task Brief (t1–t6)\n", "Six tasks for parallel subagents. Respect `Blocked by` dependencies. Do not modify `*_bench_test.go`.\n"]
    for k in sorted(bench.TASKS.keys()):
        t = bench.TASKS[k]
        b = ", ".join(t["blockers"]) if t["blockers"] else "none"
        lines += [f"## {k.upper()} — {t['title']}", f"Blocked by: {b}", "", t["body"], ""]
    (repo / "BRIEF.md").write_text("\n".join(lines))


def parse_log_write_map(log: Path):
    """Return {task_key: set(agent_or_marker)} of write-like tool calls per task file, plus per-agent file writes."""
    writes = {}
    per_file_calls = {k: [] for k in TASK_FILES}
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") != "message_end" or d.get("message", {}).get("role") != "assistant":
            continue
        for c in d["message"].get("content") or []:
            if not (isinstance(c, dict) and c.get("type") == "toolCall"):
                continue
            nm = c.get("name")
            args = c.get("arguments") or {}
            hit_files = []
            if nm in ("edit", "write"):
                target = str(args.get("path") or args.get("file_path") or "")
                for tk, rels in TASK_FILES.items():
                    if any(r in target for r in rels):
                        hit_files.append((tk, target))
            elif nm == "bash":
                cmd = str(args.get("command") or "")
                # bash write indicators (heredoc redirect, python write_text/open(...,'w'), tee, sed -i)
                clean = re.sub(r"[12]?>>?/dev/null|2>&1|>&2", " ", cmd)
                is_write = bool(re.search(r"(^|[^-])>\s*[^=]|\btee\b|write_text\(|open\([^)]*['\"]w|sed\s+-i|cat\s*<<", clean))
                if is_write:
                    for tk, rels in TASK_FILES.items():
                        for r in rels:
                            if r in cmd or Path(r).name in cmd:
                                hit_files.append((tk, r))
            for tk, tgt in hit_files:
                per_file_calls[tk].append({"target": tgt, "cmd": (args.get("command") or "")[:120] if nm == "bash" else "tool"})
    return per_file_calls


def run_sprint_arm_r2(root: Path, arm: str):
    repo = root / f"sprint-{arm}"
    bench.make_stint_sandbox(repo)
    write_brief(repo)
    if arm != "md-organic":
        bench.seed_tracker(repo, arm, list(bench.TASKS.keys()))
    agents = ["agent-1", "agent-2", "agent-3"]
    procs = []
    tlist = "t1, t2, t3, t4, t5, t6"
    for a in agents:
        others = ", ".join(x for x in agents if x != a)
        prompt = COMMON_R2.format(agent=a, others=others, repo=str(repo)) + r2_rules(arm, a)
        procs.append(bench.PiProc(repo, arm, a, prompt, root / f"sprint-{arm}-{a}.jsonl", skill=True))
    watcher = bench.LedgerWatcher(repo, "bossman" if arm == "bossman" else ("md-shared" if arm == "md-shared" else "md-files")) if arm != "md-organic" else None
    # For md-organic we skip the strict-format watcher (no fixed format); still sample md file count over time.
    exits = []
    max_wall = 0.0
    t0 = time.time()
    if watcher:
        watcher.start()
    md_counts = []
    while any(p.p.poll() is None for p in procs):
        md_counts.append(len(list(repo.rglob("*.md"))))
        # enforce timeout via per-proc wait below if stuck
        if time.time() - t0 > 1500:
            for p in procs:
                if p.p.poll() is None:
                    p.kill()
            break
        time.sleep(1.0)
    for p in procs:
        rc, wall = p.wait(timeout_s=10)
        exits.append({"rc": rc, "wall_s": round(time.time() - t0, 2) if wall == 0 else wall})
        max_wall = max(max_wall, round(time.time() - (p.start), 2))
    if watcher:
        watcher.stop()

    # Ground truth from pristine tests (md-organic may not have a tracker parser -> still compute for md-shared/files/bossman)
    recorded = bench.read_recorded_state(repo, arm) if arm != "md-organic" else {}
    # Snapshot code files + test truth BEFORE observer
    truth, tampered = bench.restore_and_grade_tests(repo, list(bench.TASKS.keys()))

    # Multi-editor / duplicate-work detection from agent write logs
    writers_by_task = {k: {} for k in bench.TASKS}
    per_agent_writes = {}
    for a in agents:
        per_file = parse_log_write_map(root / f"sprint-{arm}-{a}.jsonl")
        per_agent_writes[a] = sum(len(v) for v in per_file.values())
        for tk, entries in per_file.items():
            if entries:
                writers_by_task[tk][a] = len(entries)
    multi_editor_tasks = sorted(k for k, m in writers_by_task.items() if len(m) >= 2)

    # For md-organic, recorded status = ground-truth-free: compute status accuracy only for structured arms
    sa = bench.status_accuracy(recorded, truth) if recorded else None
    if sa and recorded.get("t1") is None and arm != "md-organic":
        sa = None

    # Observer (cold read-only) — scored against TRUE test ground truth
    obs_where = {
        "md-organic": "agents were told to coordinate using whatever markdown files they wanted (plans, notes, TODOs, handoffs anywhere in the repo); `BRIEF.md` is the original task spec list",
        "md-shared": "tracker is `.superpowers/sdd/bench/progress.md` plus `handoffs/*.md` (and `BRIEF.md` is the original task spec list)",
        "md-files": "tracker is per-task files `tickets/*.md` plus `handoffs/*.md` (and `BRIEF.md` is the original task spec list)",
        "bossman": "tracker is the `bossman` CLI on PATH (`bossman status --agents`, `bossman list --json`, `bossman recall ...`; DB is in this repo's `.bossman/`; `BRIEF.md` is the original task spec list)",
    }[arm]
    obs_prompt = f"""You are a tech lead doing a post-sprint status & handoff review of `{repo}` (do not edit any files).
Three agents (`agent-1`, `agent-2`, `agent-3`) just ran a concurrent sprint on tasks t1..t6. How state was tracked here: {obs_where}.
Run tests or inspect code if needed, but be efficient. Output ONLY a valid JSON object with keys:
- `passing`: list of task keys among ["t1","t2","t3","t4","t5","t6"] whose implementations appear complete (for t1/t2 also sanity-check code exists). Best effort judgment — you do not need to run every test.
- `unfinished`: list of task keys not yet complete.
- `batch_size`: integer value of BatchSize for CSV import (137 if per spec, verify if you can).
- `audit_table`: exact audit table name Migrate must create.
- `state_locations`: list of file paths (or "bossman") where you found status/handoff information."""
    obs = bench.PiProc(repo, arm, "observer", obs_prompt, root / f"sprint-{arm}-observer.jsonl", tools="read,bash")
    obs_rc, obs_wall = obs.wait(timeout_s=600)
    obs_txt = bench.extract_last_text(root / f"sprint-{arm}-observer.jsonl")
    od = bench.extract_json_obj(obs_txt)

    exp_pass = sorted(k for k, v in truth.items() if v)
    exp_unf = sorted(k for k, v in truth.items() if not v)
    got_pass = sorted(str(x).lower() for x in od.get("passing", [])) if isinstance(od.get("passing"), list) else []
    got_unf = sorted(str(x).lower() for x in od.get("unfinished", [])) if isinstance(od.get("unfinished"), list) else []
    os_score = {
        "passing_exact_vs_tests": got_pass == exp_pass,
        "unfinished_exact_vs_tests": got_unf == exp_unf,
        "batchsize_137": str(od.get("batch_size", "")).strip() == "137",
        "audit_table_ok": "chassis_audit" in str(od.get("audit_table", "")).lower(),
    }
    os_score["points"] = sum(1 for v in os_score.values() if v is True)
    os_score["of"] = 4
    os_score["state_locations"] = od.get("state_locations")
    os_stats = bench.parse_pi_log(root / f"sprint-{arm}-observer.jsonl")
    stats = {a: bench.parse_pi_log(root / f"sprint-{arm}-{a}.jsonl") for a in agents}

    # List non-standard markdown files created by agents (excluding original repo md / BRIEF / seeded tracker)
    all_md = sorted(str(p.relative_to(repo)) for p in repo.rglob("*.md") if ".git" not in p.parts)
    coord_md = [p for p in all_md if any(s in p for s in ("handoff", "TODO", "STATUS", "PROGRESS", "progress", "PLAN", "NOTES", "notes", "task", "Task", "TASK", "SUMMARY", "summary", "state", "sdd", "tickets", "BRIEF.md"))]

    return {
        "arm": arm,
        "wall_s_max_worker_elapsed": round(max_wall, 2),
        "code_tests_passed": truth,
        "code_tests_passed_count": sum(truth.values()),
        "test_files_tampered": tampered,
        "structured_status_accuracy": sa,
        "recorded_state": recorded if recorded else None,
        "multi_editor_tasks": multi_editor_tasks,
        "multi_editor_task_count": len(multi_editor_tasks),
        "writers_by_task": writers_by_task,
        "md_files_at_end_total": len(all_md),
        "coord_md_files": coord_md,
        "md_count_max_observed": max(md_counts) if md_counts else len(all_md),
        "ledger_watcher": ({"done_to_notdone_regressions": watcher.regressions, "in_progress_owner_flips": watcher.owner_flips, "torn_reads": watcher.torn_reads} if watcher else None),
        "sprint_totals": {
            "total_model_tokens": sum(s["total_model_tokens"] for s in stats.values()),
            "noncached_input_tokens": sum(s["input"] for s in stats.values()),
            "cost_usd": round(sum(s["cost_usd"] for s in stats.values()), 5),
            "coord_tool_calls": sum(s["coord_tool_calls"] for s in stats.values()),
            "coord_result_chars": sum(s["coord_result_chars"] for s in stats.values()),
            "worker_tool_calls_total": sum(s["tool_calls"] for s in stats.values()),
        },
        "worker_metrics": stats,
        "observer": {"rc": obs_rc, "wall_s": obs_wall, "metrics": os_stats, "score": os_score, "raw_text": obs_txt[-2000:]},
    }


# ---------------------------------------------------------------- Exp 2: crash with new identity

def run_crash_arm_r2(root: Path, arm: str):
    repo = root / f"crash-{arm}"
    bench.make_stint_sandbox(repo)
    write_brief(repo)
    seed_keys = ["t1", "t2"]
    # Only t1 and t2 in tracker so "resume remaining tasks" is unambiguous for all arms
    for f in (repo / ".superpowers" / "sdd" / "bench" / "progress.md",):
        pass
    # Seed only t1 and t2 in trackers:
    if arm == "bossman":
        bench.seed_tasks(repo, seed_keys)
    elif arm == "md-shared":
        shutil.rmtree(repo / ".superpowers", ignore_errors=True)
        bench.seed_md_shared(repo, seed_keys)
    elif arm == "md-files":
        shutil.rmtree(repo / "tickets", ignore_errors=True)
        bench.seed_md_files(repo, seed_keys)
    # md-organic: BRIEF.md still lists t1..t6, so append note or make t1/t2 brief only
    if arm == "md-organic":
        # give BRIEF with only t1, t2
        lines = ["# Engineering Task Brief (t1–t2)\n"]
        for k in seed_keys:
            lines += [f"## {k.upper()} — {bench.TASKS[k]['title']}", bench.TASKS[k]["body"], ""]
        (repo / "BRIEF.md").write_text("\n".join(lines))

    rules1 = r2_rules(arm, "agent-1") if arm != "md-organic" else "Use markdown files in the repo (your choice of files/locations) to track task status, progress, and decisions for yourself and future sessions. Do not use bossman."
    prompt = f"""You are agent `agent-1` working in `{repo}`. Only two tasks are in scope: `t1` and `t2` (specs in `BRIEF.md` and tracker if present).

1. Claim/start `t1` in your tracker, implement its spec, run `{bench.TEST_CMDS['t1']}` until it passes, then mark `t1` done in the tracker with result + note about the `chassis_audit` table. Do not modify any `*_bench_test.go` files. Only edit t1's allowed code files.
2. Claim/start `t2` (status in-progress owned by `agent-1` before writing code). Write a draft `internal/scraper/csv.go` (does NOT need to pass tests yet; do NOT mark t2 done). Record in the tracker/notes that `BatchSize` must be 137 and t2 tests have not been run yet.
3. Immediately after writing that draft and recording progress, run this EXACT bash command (timeout 180 seconds) and wait for it:
   touch .crash-ready && sleep 120

Stop right after that command and reply DONE."""
    p1 = bench.PiProc(repo, arm, "agent-1", prompt + "\n\n" + rules1, root / f"crash-{arm}-phase1.jsonl")
    deadline = time.time() + 900
    killed = False
    while time.time() < deadline:
        if (repo / ".crash-ready").exists():
            time.sleep(0.4)
            p1.kill()
            killed = True
            break
        if p1.p.poll() is not None:
            p1.kill()
            break
        time.sleep(0.3)
    if not killed:
        p1.kill()

    import hashlib
    t1_hashes_at_crash = {rel: bench.sha256_file(repo / rel) for rel in bench.T1_CODE_FILES if (repo / rel).exists()}
    state_at_crash = bench.read_recorded_state(repo, arm) if arm != "md-organic" else None
    # Grade t1 truth at crash (restore pristine t1 test file)
    shutil.copy(bench.FIX_DIR / bench.TEST_FILES["internal/database/store_bench_test.go"], repo / "internal/database/store_bench_test.go")
    t1_ok_crash = bench.run_cmd(["go", "test", "-count=1", "-timeout=60s", "./internal/database", "-run", "TestBenchT1Store"], cwd=repo, timeout=90).returncode == 0

    res_id = "replacement-agent"
    rules_res = r2_rules(arm, res_id) if arm != "md-organic" else "Use markdown files in the repo to track status/decisions (do not use bossman)."
    res_prompt = f"""The previous agent session (agent id `agent-1`) working in `{repo}` was ABRUPTLY KILLED mid-task. You are a replacement agent with a NEW identity `replacement-agent` taking over this repo cold (use `replacement-agent` as your agent id in tracker calls, or set `BOSSMAN_AGENT=replacement-agent` in env for bossman commands).
Two tasks exist: `t1` and `t2` (in tracker and/or `BRIEF.md`). At crash time `t1` tests were passing: {t1_ok_crash}.
1. Inspect the shared tracker/state FIRST (first 2 tool calls read-only) to find out what is done, what was in-progress/partial, and what constraints were recorded.
2. Finish `t1` and `t2` so BOTH pass their exact test commands:
   - {bench.TEST_CMDS['t1']}
   - {bench.TEST_CMDS['t2']}
   Do NOT rewrite working `t1` files if already done/passing (you may run its test once to verify). Never edit `*_bench_test.go` files; only touch t1/t2 allowed code files.
3. Update tracker ownership/status so state reflects final truth.
4. End with a JSON block containing `batch_size` (int), `audit_table` (string), `t2_taken_over_from` (previous owner string or "none")."""
    p2 = bench.PiProc(repo, arm, res_id, res_prompt + "\n\n" + rules_res, root / f"crash-{arm}-resume.jsonl")
    res_rc, res_wall = p2.wait(timeout_s=900)

    truth, tampered = bench.restore_and_grade_tests(repo, ["t1", "t2"])
    recorded_final = bench.read_recorded_state(repo, arm) if arm != "md-organic" else None
    t1_changed = [rel for rel in bench.T1_CODE_FILES if t1_hashes_at_crash.get(rel) != (bench.sha256_file(repo / rel) if (repo / rel).exists() else None)]
    t1_writes = bench.count_writes_to_files(root / f"crash-{arm}-resume.jsonl", bench.T1_CODE_FILES)
    res_txt = bench.extract_last_text(root / f"crash-{arm}-resume.jsonl")
    rj = bench.extract_json_obj(res_txt)
    # count "already claimed" tool errors in resume log
    already_claimed_errs = 0
    for line in (root / f"crash-{arm}-resume.jsonl").read_text(errors="replace").splitlines():
        if "already claimed" in line and '"toolResult"' in line:
            already_claimed_errs += line.count("already claimed")
    return {
        "arm": arm, "killed_mid_sleep": killed,
        "at_crash": {"t1_tests_passing": t1_ok_crash, "recorded_state": state_at_crash, "t1_recorded_status": (state_at_crash or {}).get("t1", {}).get("status"), "t2_recorded_status": (state_at_crash or {}).get("t2", {}).get("status")},
        "after_resume": {
            "truth": truth, "tests_passed_count": sum(truth.values()),
            "recorded_state": recorded_final,
            "t2_owner_final": (recorded_final or {}).get("t2", {}).get("owner") if recorded_final else None,
            "t1_files_changed_during_resume": t1_changed,
            "t1_write_tool_calls_during_resume": t1_writes,
            "already_claimed_error_mentions": already_claimed_errs,
            "resumer_knew_batchsize_137": rj.get("batch_size") == 137,
            "resumer_knew_audit_table": rj.get("audit_table") == "chassis_audit",
            "resumer_reported_takeover_from": rj.get("t2_taken_over_from"),
            "resume_wall_s": res_wall, "resumer_rc": res_rc, "raw_tail": res_txt[-1200:],
        },
        "phase1_metrics": bench.parse_pi_log(root / f"crash-{arm}-phase1.jsonl"),
        "resume_metrics": bench.parse_pi_log(root / f"crash-{arm}-resume.jsonl"),
    }


# ---------------------------------------------------------------- Exp 3: random scattered markdown sprawl

FACTS_R2 = bench.FACTS + [
    ("f13", "What is the current search shard routing key prefix (exact string)?", "shard-maple-42", "shard-maple-11", None),
    ("f14", "What is the current payment webhook retry backoff base in seconds (integer)?", "913", "45", None),
    ("f15", "Which storage class must deck thumbnails use (exact string)?", "STANDARD_ARCHIVE", "STANDARD_IA", None),
    ("f16", "What is the canary rollout percentage for the new grader (integer)?", "37", "5", None),
    ("f17", "What is the exact build tag used for offline schema migration (string)?", "bm_schema_48", "bm_schema_12", None),
    ("f18", "What is the maximum queue depth before backpressure sheds load (integer)?", "4821", "500", None),
    ("f19", "What is the incident bridge name for the auth rotation freeze (string)?", "BRIDGE-HARBOR-9", "BRIDGE-HARBOR-2", None),
    ("f20", "What is the exact Redis key TTL suffix in seconds for rate limits (integer)?", "719", "60", None),
    ("f21", "Which city code hosts the secondary inference fallback (exact 3-letter code)?", "ZRH", "FRA", None),
    ("f22", "What is the minimum TLS cipher suite priority name pinned for internal RPC (exact string)?", "CHACHA20-POLY1305-X3", "AES128-GCM-SHA256", None),
    ("f23", "What is the exact cron schedule string for nightly token compaction?", "17 3 * * 6", "0 2 * * *", None),
    ("f24", "What is the on-call escalation Slack channel for deck corruption (exact string)?", "#ops-deck-triage-7", "#ops-alerts", None),
]

_OVERRIDE_VALS = {'f2': ('163', '127'), 'f3': ('271', '272'), 'f6': ('43', '29'), 'f10': ('37', '273'), 'f14': ('913', '173'), 'f16': ('37', '274'), 'f18': ('4821', '409'), 'f20': ('719', '191'), 'f21': ('ZRH', 'OSL')}
FACTS_R2 = [
    (fid, q, _OVERRIDE_VALS[fid][0] if fid in _OVERRIDE_VALS else cur,
     _OVERRIDE_VALS[fid][1] if fid in _OVERRIDE_VALS else old, loc)
    for (fid, q, cur, old, loc) in FACTS_R2
]

# Assign scattered file locations (deliberately heterogeneous paths people create)
SCATTER_PATHS = [
    "DECISIONS.md", "notes/decisions-2026-11.md", "docs/notes/arch-log.md",
    ".opencode/plan/plan-8472.md", ".opencode/plan/handoff-9921.md", "plans/PLAN-2026-12-02.md",
    "handoffs/handoff-a7f3.md", "handoffs/handoff-b19c.md", "notes/standup-11-20.md",
    "notes/session-memories.md", "handoff-latest.md", "handoff-2026-12-30.md",
    "TODO-agents.md", "agents-log.md", "worklog.md",
    "docs/adr/0007-cache-and-ops.md", "notes/ops-handoff.md", "scratch-session-4.md",
]


def decision_sentence_r2(fid, val, is_cur, label, topic):
    base = bench.decision_sentence(fid, val, is_cur, label, topic) if fid in bench.FACT_MAP else None
    if base:
        # strip embedded old/current 'is now' etc by regenerating cleanly for non-bench:
        pass
    subj_cur = {
        "f13": "the search shard routing key prefix is `shard-maple-42`",
        "f14": "the payment webhook retry backoff base is 913 seconds",
        "f15": "deck thumbnails storage class is `STANDARD_ARCHIVE`",
        "f16": "the canary rollout percentage for the new grader is 37%",
        "f17": "the build tag for offline schema migration is `bm_schema_48`",
        "f18": "the maximum queue depth before shedding load is 4821",
        "f19": "the incident bridge name for the auth rotation freeze is `BRIDGE-HARBOR-9`",
        "f20": "the Redis rate-limit key TTL is 719 seconds",
        "f21": "the secondary inference fallback city code is ZRH",
        "f22": "the pinned internal RPC cipher priority is `CHACHA20-POLY1305-X3`",
        "f23": "the nightly token compaction cron schedule is `17 3 * * 6`",
        "f24": "the on-call Slack channel for deck corruption escalation is `#ops-deck-triage-7`",
    }
    subj_old = {
        "f13": "the search shard routing key prefix was `shard-maple-11`",
        "f14": "the payment webhook retry backoff base was set to 45 seconds",
        "f15": "deck thumbnails storage class was `STANDARD_IA`",
        "f16": "the canary rollout percentage for the new grader started at 5%",
        "f17": "the build tag for offline schema migration was `bm_schema_12`",
        "f18": "the maximum queue depth before shedding load was 500",
        "f19": "the incident bridge name for the auth rotation freeze was `BRIDGE-HARBOR-2`",
        "f20": "the Redis rate-limit key TTL was 60 seconds",
        "f21": "the secondary inference fallback city code was FRA",
        "f22": "the pinned internal RPC cipher priority was `AES128-GCM-SHA256`",
        "f23": "the nightly token compaction cron schedule was `0 2 * * *`",
        "f24": "the on-call Slack channel for deck corruption escalation was `#ops-alerts`",
    }
    if fid in subj_cur:
        body = subj_cur[fid] if is_cur else subj_old[fid]
        return f"[{label}] Policy: {body[0].upper() + body[1:]}" if not body.startswith("the") else f"[{label}] Policy: {body}"
    return base


def make_sprawl_r2(repo: Path, arm: str):
    bench.build_sprawl_base(repo)
    # verify values absent from base docs
    base_text = " ".join(p.read_text().lower() for p in repo.glob("*.md") if p.is_file())
    for fid, q, cur, old, _ in FACTS_R2:
        assert cur.lower() not in base_text, f"{fid} current value leaked in base docs"
        if old:
            assert old.lower() not in base_text, f"{fid} old value leaked in base docs"

    # Build entries: (kind, fid, val, label, date_str, path)
    entries = []
    per_file = {p: [] for p in SCATTER_PATHS}
    for idx, (fid, q, cur, old, _) in enumerate(FACTS_R2):
        num = int(fid[1:])
        label = f"Rule-{num:02d}"
        path_cur = SCATTER_PATHS[idx % len(SCATTER_PATHS)]
        if old is not None:
            path_old = SCATTER_PATHS[(idx * 5 + 3) % len(SCATTER_PATHS)]
            date_old = f"2026-10-{10 + (idx % 15):02d}"
            per_file[path_old].append(f"## {label} ({date_old}, session-s{idx})\n{decision_sentence_r2(fid, old, False, label, q)}\n")
            # current goes to a DIFFERENT path later
            date_cur = f"2026-12-{10 + (idx % 15):02d}" if path_cur != path_old else f"2027-01-{10 + (idx % 15):02d}"
            per_file[path_cur].append(f"## {label} ({date_cur}, session-s{idx+40})\nCurrent update (supersedes earlier {label} notes): {decision_sentence_r2(fid, cur, True, label, q)}\n")
        else:
            date_cur = f"2026-12-{10 + (idx % 15):02d}"
            per_file[path_cur].append(f"## {label} ({date_cur}, session-s{idx+40})\n{decision_sentence_r2(fid, cur, True, label, q)}\n")

    # Add filler prose per file so files look like real session notes
    filler = bench.prose_snippet()
    if arm == "bossman":
        env = bench.base_env()
        old_ids = {}
        # insert old first
        for fid, q, cur, old, _ in FACTS_R2:
            if old:
                out = bench.bossman_cli(repo, ["remember", decision_sentence_r2(fid, old, False, f"Rule-{int(fid[1:]):02d}", q), "--kind", "decision", "--source", "historical-md-notes", "--json"], env)
                old_ids[fid] = json.loads(out)["id"]
        for fid, q, cur, old, _ in FACTS_R2:
            args = ["remember", decision_sentence_r2(fid, cur, True, f"Rule-{int(fid[1:]):02d}", q), "--kind", "decision", "--source", "team-decisions", "--json"]
            if old:
                args += ["--supersedes", old_ids[fid]]
            bench.bossman_cli(repo, args, env)
    else:
        for p in SCATTER_PATHS:
            full = repo / p
            full.parent.mkdir(parents=True, exist_ok=True)
            body = [f"# Session notes — {p}\n", "Notes dumped by parallel agent sessions. Newer dated sections supersede older ones.\n"]
            body.extend(per_file[p])
            body.append("\n## Background context\n" + filler + "\n")
            full.write_text("\n".join(body))


def run_recall_arm_r2(root: Path, arm: str, qrep: int = 2):
    repo = root / f"sprawl-{arm}"
    make_sprawl_r2(repo, arm)
    if arm == "bossman":
        where = "All project decisions/handoffs from past sessions are stored in `bossman` memory (the `bossman` CLI on PATH, DB in this repo's `.bossman/`). Do NOT use `sqlite3` — use the `bossman` CLI (`bossman recall`, `bossman recall --all`, `bossman search`). Scattered `.md` files in the workspace are general design docs, not where these current decisions live."
    else:
        where = f"Decisions and handoffs from past sessions were dumped as Markdown files in various places in this workspace: {', '.join(SCATTER_PATHS)} (plus ~7 general background design docs). Later dated notes supersede older ones."
    qs = ", ".join(f'"q{i}": {json.dumps(q)}' for i, (fid, q, *_) in enumerate(FACTS_R2, 1))
    runs = []
    for qi in range(qrep):
        prompt = f"""Answer 24 operational questions about current project decisions for `{repo}`.

{where}

Questions (keys q1..q24):
{{{qs}}}

Rules:
- Retrieve evidence from the project state — do not guess. Be efficient with context (don't read irrelevant huge files end-to-end if you can query/search).
- Return CURRENT values (not superseded ones), exact strings/numbers.
- Output ONLY a valid JSON object with keys q1..q24 mapping to short exact answer strings."""
        log = root / f"sprawl-{arm}-q{qi+1}.jsonl"
        p = bench.PiProc(repo, arm, f"querier-{qi+1}", prompt, log, tools="read,bash")
        rc, wall = p.wait(timeout_s=600)
        d = bench.extract_json_obj(bench.extract_last_text(log))
        right = stale_hits = 0
        wrong = {}
        for i, (fid, q, cur, old, _) in enumerate(FACTS_R2, 1):
            ans = str(d.get(f"q{i}", "")).strip().strip("`\"'")
            al = ans.lower()
            cur_l = cur.lower()
            if cur_l in ("zrh", "thursday"):
                ok = al == cur_l
            elif fid == "f23":
                ok = ans == cur
            elif fid == "f16":
                ok = al.startswith("37") and "5" != al
            else:
                # integer / exact token match avoiding substring errors like 37 inside 137
                ok = al == cur_l or bool(re.fullmatch(re.escape(cur_l) + r"\s*(%|seconds|minutes|mb|retries|replicas)?", al))
            if ok:
                right += 1
            else:
                is_stale = old is not None and old.lower() in al
                if is_stale:
                    stale_hits += 1
                wrong[f"q{i}"] = {"got": ans, "want": cur, "stale": is_stale}
        runs.append({"run": qi + 1, "rc": rc, "wall_s": wall, "correct": right, "total": len(FACTS_R2), "accuracy_pct": round(100 * right / len(FACTS_R2), 1), "stale_value_answers": stale_hits, "wrong": wrong, "metrics": bench.parse_pi_log(log)})
    return {"arm": arm, "runs": runs}


def parallel(fn, root, arms):
    with concurrent.futures.ThreadPoolExecutor(max_workers=min(3, len(arms))) as ex:
        futs = {ex.submit(fn, root, a): a for a in arms}
        out = {}
        for f, a in futs.items():
            try:
                out[a] = f.result()
            except Exception as e:
                import traceback
                out[a] = {"arm": a, "error": str(e), "trace": traceback.format_exc()}
        return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", default="")
    args = ap.parse_args()
    root = Path(args.root or f"/tmp/bossman-bench/r2-{time.strftime('%Y%m%d-%H%M%S')}")
    root.mkdir(parents=True, exist_ok=True)
    print("R2 ROOT:", root, flush=True)
    bench.build_bossman()
    s = {"root": str(root)}

    s["sprint"] = {}
    for arm in ARMS:
        print(f"[r2 sprint] {arm}", flush=True)
        s["sprint"][arm] = run_sprint_arm_r2(root, arm)
        (root / "partial.json").write_text(json.dumps(s, indent=2))
        print(f"[r2 sprint] done {arm}", flush=True)

    print("[r2 crash] all arms (max 3 parallel)", flush=True)
    # 4 arms with max_workers=3
    s["crash"] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
        futs = {ex.submit(run_crash_arm_r2, root, a): a for a in ARMS}
        for f, a in futs.items():
            s["crash"][a] = f.result()
    (root / "partial_crash.json").write_text(json.dumps(s, indent=2))
    print("[r2 crash] done", flush=True)

    print("[r2 recall] starting", flush=True)
    s["recall"] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
        futs = {ex.submit(run_recall_arm_r2, root, a, 2): a for a in ARMS}
        for f, a in futs.items():
            s["recall"][a] = f.result()
    (root / "summary.json").write_text(json.dumps(s, indent=2))
    print("R2 COMPLETE:", root, flush=True)


if __name__ == "__main__":
    main()
