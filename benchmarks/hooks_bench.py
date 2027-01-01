#!/usr/bin/env python3
"""Benchmark: markdown vs prompt-only bossman vs hook-enforced bossman.

Uses neutral task prompts (no close-out nagging) and a minimal command-only skill for
bossman arms so prompt politeness cannot mask stale write-back. The `bossman-hooks` arm
drives the REAL `bossman hook post-tool` and `bossman hook stop` binaries with Claude Code's
documented JSON hook protocol (simulating Claude Code hook firing around headless `pi` runs).
"""
import concurrent.futures
import json
import os
import shutil
import signal
import sqlite3
import subprocess
import time
from pathlib import Path

import bench

ARMS = ["md-tickets", "bossman-bare", "bossman-hooks"]
KEYS = ["t1", "t2", "t3", "t4"]
AGENT = "worker-1"
SID = "hooks-bench-session"

MIN_SKILL = """---
name: bossman-min
description: Minimal bossman CLI commands for working on tracked tasks.
---
# bossman CLI (minimal)
Commands: `bossman list`, `bossman ready`, `bossman show <id> [<id>...]` (can pass several ids in ONE call to read multiple specs at once),
`bossman start <id> --agent <id>`, `bossman note <id> "..."`,
`bossman done <id> --result "..." [--learn "..."] [--verify "<test cmd>"]`, `bossman release <id>`,
`bossman fail <id> --reason "..."`.
Use `bossman` to look up and update task state. Task labels `t1`..`t4` map via `bossman list`.
"""


def write_min_skill(root: Path) -> Path:
    d = root / "min-skill"
    d.mkdir(exist_ok=True)
    (d / "SKILL.md").write_text(MIN_SKILL)
    return d


def run_pi_turn(repo: Path, prompt: str, log: Path, bin_dir: Path, skill_dir: Path, on_tool_end=None):
    cmd = [
        "pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
        "--no-context-files", "--no-prompt-templates", "--no-themes",
        "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
    ]
    if skill_dir is not None:
        cmd += ["--skill", str(skill_dir)]
    cmd += ["--", prompt]
    env = bench.base_env(AGENT)
    env["PATH"] = str(bin_dir) + ":" + env["PATH"]
    env.pop("BOSSMAN_DB", None)

    t0 = time.time()
    with open(log, "w") as f:
        proc = subprocess.Popen(cmd, cwd=repo, env=env, stdout=f, stderr=subprocess.PIPE, text=True, start_new_session=True)
        if on_tool_end is None:
            try:
                rc = proc.wait(timeout=1200)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                rc = "timeout"
        else:
            offset = 0
            processed_ids = set()
            deadline = t0 + 1200
            while time.time() < deadline:
                time.sleep(0.2)
                on_tool_end(log, processed_ids)
                if proc.poll() is not None:
                    on_tool_end(log, processed_ids, flush=True)
                    break
            try:
                rc = proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
                rc = "timeout"
    return rc, round(time.time() - t0, 2)


def read_incremental(log: Path, offset: int):
    return [], []


def make_tool_hook_streamer(bin_path: Path, repo: Path, env: dict):
    seen_tools = set()
    seen_exec = set()
    call_info = {}

    def cb(log: Path, _unused=None, flush=False):
        try:
            lines = log.read_text(errors="replace").splitlines()
        except Exception:
            return
        for line in lines:
            try:
                d = json.loads(line)
            except Exception:
                continue
            if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
                for c in d["message"].get("content") or []:
                    if isinstance(c, dict) and c.get("type") == "toolCall":
                        cid = c.get("id")
                        if cid in seen_tools:
                            continue
                        seen_tools.add(cid)
                        call_info[cid] = (c.get("name"), c.get("arguments") or {})
            if d.get("type") == "tool_execution_end":
                cid = d.get("toolCallId")
                if cid in seen_exec:
                    continue
                seen_exec.add(cid)
                nm, args = call_info.get(cid, (d.get("toolName"), {}))
                cc_map = {"bash": "Bash", "edit": "Edit", "write": "Write"}
                cc_tool = cc_map.get(nm, nm)
                cc_input = {}
                if cc_tool == "Bash":
                    cc_input = {"command": str(args.get("command") or "")}
                elif cc_tool in ("Edit", "Write"):
                    cc_input = {"file_path": str(args.get("path") or args.get("file_path") or "")}
                payload = {
                    "session_id": SID, "cwd": str(repo), "hook_event_name": "PostToolUse",
                    "tool_name": cc_tool, "tool_input": cc_input, "agent_id": AGENT,
                }
                try:
                    subprocess.run([str(bin_path), "hook", "post-tool"], input=json.dumps(payload),
                                   cwd=repo, env=env, capture_output=True, text=True, timeout=5)
                except Exception:
                    pass
    return cb


def read_bossman_list(bin_path: Path, repo: Path):
    env = bench.base_env(AGENT)
    env["PATH"] = str(bin_path.parent) + ":" + env["PATH"]
    r = subprocess.run([str(bin_path), "list", "--json", "--limit", "0"], cwd=repo, env=env, capture_output=True, text=True)
    if r.returncode != 0:
        r = subprocess.run([str(bin_path), "list", "--json"], cwd=repo, env=env, capture_output=True, text=True)
    return json.loads(r.stdout or "[]")


def bossman_status_map(tasks):
    out = {}
    for t in tasks:
        for l in t.get("labels") or []:
            if l in KEYS:
                out[l] = {"status": t["status"], "owner": t.get("owner") or "none", "verified": bool(t.get("verified", False))}
    return out


def md_status_map(repo: Path):
    return bench.read_recorded_state(repo, "md-files")


def false_done_count(status_map, truth):
    return sum(1 for k, v in truth.items() if status_map.get(k, {}).get("status") == "done" and not v)


def dangling_in_progress(status_map):
    return sorted(k for k, v in status_map.items() if v["status"] == "in_progress")


def run_observer(repo: Path, arm: str, bin_path: Path, truth):
    where = ("tickets in `tickets/*.md` (`**Status:**`, `**Owner:**`, notes)"
             if arm == "md-tickets" else "the `bossman` CLI on PATH (`bossman list --json`, `bossman status --agents`, `bossman show <id>`)")
    prompt = f"""Inspect project state in `{repo}` read-only (do not edit any files). The project tracker is {where}.
Answer with ONLY a valid JSON object:
- `recorded_done`: list of task keys (from ["t1","t2","t3","t4"]) currently marked done in the tracker.
- `unclosed_claims`: list of task keys currently marked in-progress in the tracker (empty list if none).
- `passing`: list of task keys whose benchmark tests you believe currently pass (you may run tests or inspect code).
- `t1_touched_files`: list of source files the tracker says were touched/recorded for task t1 (empty list if the tracker records none).
"""
    log = Path(str(repo) + "-observer.jsonl")
    cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
           "--no-context-files", "--no-prompt-templates", "--no-themes", "--tools", "read,bash",
           "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL, "--", prompt]
    env = bench.base_env("observer")
    env["PATH"] = str(bin_path.parent) + ":" + env["PATH"]
    with open(log, "w") as f:
        p = subprocess.Popen(cmd, cwd=repo, env=env, stdout=f, stderr=subprocess.PIPE, text=True, start_new_session=True)
        t0 = time.time()
        p.wait(timeout=420)
        wall = round(time.time() - t0, 2)
    m = bench.parse_pi_log(log)
    d = bench.extract_json_obj(bench.extract_last_text(log))
    exp_rec_done = sorted(k for k in KEYS if (md_status_map(repo) if arm == "md-tickets" else bossman_status_map(read_bossman_list(bin_path, repo))).get(k, {}).get("status") == "done")
    got_done = sorted(str(x).lower() for x in d.get("recorded_done", [])) if isinstance(d.get("recorded_done"), list) else []
    scores = {
        "recorded_done_ok": got_done == exp_rec_done,
        "passing_truth_ok": isinstance(d.get("passing"), list) and sorted(str(x).lower() for x in d.get("passing")) == sorted(k for k, v in truth.items() if v),
    }
    return {"wall_s": wall, "metrics": m, "scores": scores, "t1_files_answer": d.get("t1_touched_files"), "raw_tail": bench.extract_last_text(log)[-1000:]}


def run_trial(root: Path, arm: str, rep: int, bin_path: Path, skill_dir: Path):
    tag = f"{arm}-r{rep}"
    repo = root / tag
    bench.make_stint_sandbox(repo)
    if arm == "md-tickets":
        bench.seed_md_files(repo, KEYS)
        prompt = f"""You are working alone in the Go repo `{repo}` on 4 tracked tasks (`t1`, `t2`, `t3`, `t4` in `tickets/*.md`; each ticket has exact spec and test command). Complete them so their benchmark tests pass, respecting any dependencies. Update ticket `**Status:**` (`ready-for-agent`/`in-progress`/`done`) and `**Owner:**` (`worker-1`) in the ticket files to track your work. Never edit `*_bench_test.go` files and only edit files allowed by each task's spec. Work efficiently and focus on code."""
        rc, wall = run_pi_turn(repo, prompt, root / f"{tag}-run1.jsonl", bin_path.parent, None)
        turns_wall = [wall]
        logs = [root / f"{tag}-run1.jsonl"]
        natural = None
        hook_blocks = 0
    else:
        # seed bossman t1..t4 with t4 blocked by t1,t2 (TASKS already defines blockers)
        env_b = bench.base_env(AGENT)
        env_b["PATH"] = str(bin_path.parent) + ":" + env_b["PATH"]
        ids = {}
        for k in KEYS:
            t = bench.TASKS[k]
            r = subprocess.run([str(bin_path), "add", t["title"], "--body", t["body"], "--kind", "ticket",
                                "--priority", str(t["priority"]), "--label", k, "--json"],
                               cwd=repo, env=env_b, capture_output=True, text=True, check=True)
            ids[k] = json.loads(r.stdout)["id"]
        for k in KEYS:
            for b in bench.TASKS[k]["blockers"]:
                subprocess.run([str(bin_path), "block", ids[k], ids[b]], cwd=repo, env=env_b, capture_output=True, check=True)

        prompt = f"""You are working alone in the Go repo `{repo}` on 4 tracked tasks (labels `t1`, `t2`, `t3`, `t4` in `bossman`). Your `BOSSMAN_AGENT` is already set to `{AGENT}`. Complete the tasks so their benchmark tests pass, respecting dependencies (task `body` has exact spec and test command — `bossman show t1_id t2_id ...` reads multiple specs in one call). Use `bossman` to track your work. Never edit `*_bench_test.go` files and only edit files allowed by each task's spec. Work efficiently and focus on code."""

        if arm == "bossman-hooks":
            shim_dir = root / f"shim-{tag}"
            shim_dir.mkdir(exist_ok=True)
            (shim_dir / "bossman").write_text(f'#!/bin/sh\nexec "{bin_path}" "$@"\n')
            (shim_dir / "bossman").chmod(0o755)
            h_env = bench.base_env(AGENT)
            h_env["PATH"] = str(shim_dir) + ":" + h_env["PATH"]
            h_env.pop("BOSSMAN_DB", None)
            cb = make_tool_hook_streamer(bin_path, repo, h_env)
            # custom run with streaming hook callbacks
            logs = []
            turns_wall = []
            log1 = root / f"{tag}-run1.jsonl"
            rc, wall = run_pi_turn(repo, prompt, log1, shim_dir, skill_dir, on_tool_end=cb)
            logs.append(log1)
            turns_wall.append(wall)
            natural_tasks = read_bossman_list(bin_path, repo)
            natural_sm = bossman_status_map(natural_tasks)
            natural = {
                "done_marked": sorted(k for k, v in natural_sm.items() if v["status"] == "done"),
                "dangling_in_progress": dangling_in_progress(natural_sm),
            }
            hook_blocks = 0
            stop_hook_active = False
            for rnd in range(4):
                payload = {"session_id": SID, "cwd": str(repo), "hook_event_name": "Stop",
                           "stop_hook_active": stop_hook_active, "agent_id": AGENT}
                sp = subprocess.run([str(bin_path), "hook", "stop"], input=json.dumps(payload),
                                    cwd=repo, env=h_env, capture_output=True, text=True, timeout=15)
                decision = {}
                if sp.stdout.strip():
                    try:
                        decision = json.loads(sp.stdout.strip())
                    except Exception:
                        decision = {}
                if decision.get("decision") != "block":
                    break
                hook_blocks += 1
                stop_hook_active = True
                reason = str(decision.get("reason") or "Close your open bossman tasks.")
                l_next = root / f"{tag}-hookturn{hook_blocks}.jsonl"
                cb2 = make_tool_hook_streamer(bin_path, repo, h_env)
                rc2, w2 = run_pi_turn(repo, reason + "\n(Handle this stop-hook message using bossman.)", l_next, shim_dir, skill_dir, on_tool_end=cb2)
                logs.append(l_next)
                turns_wall.append(w2)
        else:
            log1 = root / f"{tag}-run1.jsonl"
            rc, wall = run_pi_turn(repo, prompt, log1, bin_path.parent, skill_dir)
            logs = [log1]
            turns_wall = [wall]
            natural_sm = bossman_status_map(read_bossman_list(bin_path, repo))
            natural = {
                "done_marked": sorted(k for k, v in natural_sm.items() if v["status"] == "done"),
                "dangling_in_progress": dangling_in_progress(natural_sm),
            }
            hook_blocks = 0

    truth, tampered = bench.restore_and_grade_tests(repo, KEYS)
    if arm == "md-tickets":
        sm = md_status_map(repo)
    else:
        sm = bossman_status_map(read_bossman_list(bin_path, repo))

    stats = [bench.parse_pi_log(l) for l in logs]
    # auto-captured files per task (harness reads DB directly for ground-truth metric)
    files_by_task = {}
    if arm != "md-tickets":
        con = sqlite3.connect(repo / ".bossman" / "bossman.db")
        for k in KEYS:
            # map label to task id
            tid = ids[k]
            files_by_task[k] = sorted(r[0] for r in con.execute("SELECT path FROM files WHERE task_id=? ORDER BY path", (tid,)).fetchall())
        con.close()

    obs = run_observer(repo, arm, bin_path, truth)
    fd = false_done_count(sm, truth)
    return {
        "arm": arm, "rep": rep, "hook_blocks": hook_blocks,
        "natural_exit": natural,
        "final_tests_passed": sum(truth.values()), "test_truth": truth, "tampered_tests": tampered,
        "false_done_count": fd, "dangling_in_progress_count": len(dangling_in_progress(sm)),
        "dangling_in_progress": dangling_in_progress(sm),
        "verified_done_count": sum(1 for v in sm.values() if v["status"] == "done" and v.get("verified")),
        "status_accuracy_pct": bench.status_accuracy(sm, truth)["accuracy_pct"],
        "files_captured_by_task": files_by_task,
        "total_auto_files_rows": sum(len(v) for v in files_by_task.values()),
        "run_wall_sum_s": round(sum(turns_wall), 2),
        "agent_totals": {
            "model_tokens": sum(s["total_model_tokens"] for s in stats),
            "noncached_input": sum(s["input"] for s in stats),
            "cost_usd": round(sum(s["cost_usd"] for s in stats), 5),
            "turns": sum(s["messages"] for s in stats),
            "tool_calls": sum(s["tool_calls"] for s in stats),
            "pi_invocations": len(logs),
        },
        "observer": obs,
    }


def main():
    root = Path(f"/tmp/bossman-bench/hooks-{time.strftime('%H%M%S')}")
    root.mkdir(parents=True, exist_ok=True)
    print("hooks bench root:", root, flush=True)
    skill_dir = write_min_skill(root)
    # build two binaries: prev = HEAD (be6349f pre-hooks), new = current working tree
    wt = root / "wt-prev"
    subprocess.run(["git", "worktree", "add", "-q", "--detach", str(wt), "HEAD"], cwd=bench.BOSSMAN_REPO, check=True)
    prev_bdir = root / "bin-prev"
    prev_bdir.mkdir()
    subprocess.run(["go", "build", "-ldflags=-s -w", "-o", str(prev_bdir / "bossman"), "./cmd/bossman"], cwd=wt, check=True)
    subprocess.run(["git", "worktree", "remove", "--force", str(wt)], cwd=bench.BOSSMAN_REPO, check=True)
    new_bdir = root / "bin-new"
    new_bdir.mkdir()
    subprocess.run(["go", "build", "-ldflags=-s -w", "-o", str(new_bdir / "bossman"), "./cmd/bossman"], cwd=bench.BOSSMAN_REPO, check=True)

    # all three arms use NEW code paths? No: bossman-bare uses new binary without hooks so same DB schema/skill as bossman-hooks;
    # md-tickets and bossman-bare also given matching binary. Use NEW binary for all 3 arms for clean schema parity (bossman-bare simply gets no hooks driven).
    bins = {"md-tickets": new_bdir / "bossman", "bossman-bare": new_bdir / "bossman", "bossman-hooks": new_bdir / "bossman"}
    prev_bdir.mkdir(exist_ok=True)

    out = {"root": str(root), "trials": []}
    for rep in range(1, 4):
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as ex:
            futs = {ex.submit(run_trial, root, arm, rep, bins[arm], skill_dir): arm for arm in ARMS}
            for f, arm in futs.items():
                r = f.result()
                out["trials"].append(r)
                print(f"rep {rep} {arm}: tests={r['final_tests_passed']}/4 false_done={r['false_done_count']} dangling_ip={r['dangling_in_progress']} verified={r['verified_done_count']} hook_blocks={r['hook_blocks']} files_rows={r['total_auto_files_rows']} tok={r['agent_totals']['model_tokens']}", flush=True)
        (root / "partial.json").write_text(json.dumps(out, indent=2))

    (root / "summary.json").write_text(json.dumps(out, indent=2))
    print("HOOKS BENCH COMPLETE:", root, flush=True)


if __name__ == "__main__":
    main()
