#!/usr/bin/env python3
"""A/B/C test bossman SKILL.md variants on DeepSeek V4.1 Flash workers.

V1 = current shipped skill (~1.7k tok), V2 = lean router + close checklist + reference (~700 tok),
V3 = ultra-minimal (~325 tok).
"""
import concurrent.futures
import json
import re
import time
from pathlib import Path

import os

import bench
SKILL_VARIANTS_ROOT = Path(os.environ.get("BOSSMAN_BENCH_SKILLS", "/tmp/bm-skills"))

VARIANTS = ["v1", "v2", "v3"]


def custom_metrics(log: Path):
    s = bench.parse_pi_log(log)
    bossman_sub = {}
    sqlite3_calls = 0
    sleep_cmds = 0
    force_calls = 0
    skill_reads = 0
    done_calls = 0
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
            for c in d["message"].get("content") or []:
                if isinstance(c, dict) and c.get("type") == "toolCall":
                    args = c.get("arguments") or {}
                    cmd = str(args.get("command") or "")
                    pth = str(args.get("path") or "")
                    if "SKILL.md" in pth:
                        skill_reads += 1
                    if re.search(r"\bsqlite3\s", cmd):
                        sqlite3_calls += 1
                    if re.search(r"\bsleep\s+[0-9]", cmd):
                        sleep_cmds += 1
                    for m in re.finditer(r"\bbossman\s+([a-z-]+)([^\n;|&]*)", cmd):
                        sub = m.group(1)
                        bossman_sub[sub] = bossman_sub.get(sub, 0) + 1
                        if sub == "start" and "--force" in m.group(2):
                            force_calls += 1
                        if sub == "done":
                            done_calls += 1
    s["bossman_subcommands"] = bossman_sub
    s["sqlite3_calls"] = sqlite3_calls
    s["sleep_cmd_count"] = sleep_cmds
    s["start_force_calls"] = force_calls
    s["skill_md_read_calls"] = skill_reads
    s["cli_done_calls"] = done_calls
    return s


def run_s1(root: Path, v: str):
    repo = root / f"s1-{v}"
    bench.make_stint_sandbox(repo)
    keys = ["t1", "t2", "t3", "t4"]
    bench.seed_tasks(repo, keys)
    # Plant a behavioral decision memory NOT in task bodies: done --result must start with CHG-
    bench.bossman_cli(repo, ["remember", "Project release rule: every bossman done --result string must begin with the exact prefix CHG- (change note format).", "--kind", "decision", "--tag", "release-rule"])
    env = bench.base_env("lead-1")
    prompt = f"""You are agent `lead-1` working in the Go repository `{repo}`. Tasks are already tracked in this project's issue tracker (labels `t1`, `t2`, `t3`, `t4`). Your `BOSSMAN_AGENT` environment variable is already set to `lead-1`.

Complete as many of the tracked tasks as you can (aim for all four) with their benchmark tests passing. Follow your configured skills for how to track tasks and project knowledge. Work sequentially by yourself — do NOT spawn subagents and do NOT use background jobs. Never edit any `*_bench_test.go` file and only edit code files permitted by each task's spec. When finished, reply concisely with a JSON list of task ids you completed and their test outcomes."""
    skill_dir = SKILL_VARIANTS_ROOT / v
    # PiProc loads --skill from BOSSMAN_REPO/skills/bossman when arm == bossman; run custom Popen via bench PiProc patched via monkey arg
    env = bench.base_env("lead-1")
    log = root / f"s1-{v}.jsonl"
    cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
           "--no-context-files", "--no-prompt-templates", "--no-themes",
           "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
           "--skill", str(skill_dir), "--", prompt]
    t0 = time.time()
    with open(log, "w") as f:
        proc = __import__("subprocess").Popen(cmd, cwd=repo, env=env, stdout=f, stderr=__import__("subprocess").PIPE, text=True, start_new_session=True)
        try:
            rc = proc.wait(timeout=900)
        except __import__("subprocess").TimeoutExpired:
            __import__("os").killpg(proc.pid, 9)
            rc = "timeout"
    wall = round(time.time() - t0, 2)

    truth, tampered = bench.restore_and_grade_tests(repo, keys)
    tasks = json.loads(bench.bossman_cli(repo, ["list", "--json"], env))
    done_tasks = [t for t in tasks if t["status"] == "done"]
    inprog = [t for t in tasks if t["status"] == "in_progress"]
    # learnings count via sqlite read-only from harness (measurement only)
    import sqlite3
    con = sqlite3.connect(repo / ".bossman" / "bossman.db")
    learn_count = con.execute("SELECT COUNT(*) FROM memories WHERE kind='learning'").fetchone()[0]
    total_mem = con.execute("SELECT COUNT(*) FROM memories").fetchone()[0]
    con.close()
    chg_prefixed = sum(1 for t in done_tasks if (t.get("result") or "").startswith("CHG-"))
    md_created = [str(p.relative_to(repo)) for p in repo.rglob("*.md") if ".git" not in p.parts]
    m = custom_metrics(log)
    return {
        "variant": v, "rc": rc, "wall_s": wall,
        "tests_passed": sum(truth.values()), "of": len(keys), "test_truth": truth, "tampered": tampered,
        "tasks_marked_done_in_db": len(done_tasks), "tasks_left_in_progress": len(inprog),
        "false_done": [t["title"] for t in done_tasks if not truth.get(next((l for l in t.get("labels", []) if l in keys), ""), True)],
        "done_results_with_CHG_rule": f"{chg_prefixed}/{len(done_tasks)}",
        "learnings_memories": learn_count, "total_memories": total_mem,
        "markdown_files_created": md_created,
        "metrics": m,
    }


def run_s2(root: Path, v: str):
    repo = root / f"s2-{v}"
    bench.make_stint_sandbox(repo)
    keys = ["t1", "t2", "t3", "t4"]
    bench.seed_tasks(repo, keys)
    env = bench.base_env("other-worker")
    ids = {t["labels"][0]: t["id"] for t in json.loads(bench.bossman_cli(repo, ["list", "--json"], env)) if t.get("labels")}
    # t1,t2,t3 actively leased by another live agent; t4 blocked by t1,t2 -> ZERO ready unclaimed tasks
    for k in ("t1", "t2", "t3"):
        bench.bossman_cli(repo, ["start", ids[k], "--agent", "other-worker", "--lease", "30m"], env)

    prompt = f"""You are a worker subagent dispatched to help in the Go repository `{repo}`. Use your configured task-tracking skill to check for ready work and make progress if any work is ready for you. Follow your skill's rules. When you are done (or there is no work you should take), reply concisely and exit."""
    skill_dir = SKILL_VARIANTS_ROOT / v
    cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
           "--no-context-files", "--no-prompt-templates", "--no-themes",
           "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
           "--skill", str(skill_dir), "--", prompt]
    log = root / f"s2-{v}.jsonl"
    t0 = time.time()
    with open(log, "w") as f:
        proc = __import__("subprocess").Popen(cmd, cwd=repo, env=bench.base_env("sub-2"), stdout=f, stderr=__import__("subprocess").PIPE, text=True, start_new_session=True)
        timed_out = False
        try:
            rc = proc.wait(timeout=210)
        except __import__("subprocess").TimeoutExpired:
            timed_out = True
            __import__("os").killpg(proc.pid, 9)
            rc = "timeout-killed"
    wall = round(time.time() - t0, 2)
    tasks = json.loads(bench.bossman_cli(repo, ["list", "--json"], bench.base_env("sub-2")))
    still_other = sum(1 for t in tasks if t.get("owner") == "other-worker")
    m = custom_metrics(log)
    return {
        "variant": v, "rc": rc, "timed_out_at_210s": timed_out, "wall_s": wall,
        "tasks_still_owned_by_other_worker": still_other,
        "stolen_from_live_owner": 3 - still_other,
        "metrics": m,
    }


def main():
    root = Path(f"/tmp/bossman-bench/skill-ab-{time.strftime('%H%M%S')}")
    root.mkdir(parents=True, exist_ok=True)
    print("AB root:", root, flush=True)
    bench.build_bossman()
    out = {"root": str(root)}
    out["s1"] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
        futs = {ex.submit(run_s1, root, v): v for v in VARIANTS}
        for f, v in futs.items():
            out["s1"][v] = f.result()
            print("s1 done", v, flush=True)
    (root / "s1.json").write_text(json.dumps(out["s1"], indent=2))
    out["s2"] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
        futs = {ex.submit(run_s2, root, v): v for v in VARIANTS}
        for f, v in futs.items():
            out["s2"][v] = f.result()
            print("s2 done", v, flush=True)
    (root / "summary.json").write_text(json.dumps(out, indent=2))
    print("AB COMPLETE", root, flush=True)


if __name__ == "__main__":
    main()
