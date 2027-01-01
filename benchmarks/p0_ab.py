#!/usr/bin/env python3
"""Compare pre-P0 bossman binary vs P0 binary on payload sizes and S1 lifecycle efficiency."""
import json
import os
import shutil
import subprocess
import time
from pathlib import Path

import bench


def build_old_binary(out: Path):
    wt = out / "old-wt"
    subprocess.run(["git", "worktree", "add", "-q", "--detach", str(wt), "HEAD"], cwd=bench.BOSSMAN_REPO, check=True)
    subprocess.run(["go", "build", "-ldflags=-s -w", "-o", str(out / "bm-old"), "./cmd/bossman"], cwd=wt, check=True)
    subprocess.run(["git", "worktree", "remove", "--force", str(wt)], cwd=bench.BOSSMAN_REPO, check=True)
    subprocess.run(["go", "build", "-ldflags=-s -w", "-o", str(out / "bm-new"), "./cmd/bossman"], cwd=bench.BOSSMAN_REPO, check=True)


def run_cli(binpath, repo, args):
    env = bench.base_env()
    r = subprocess.run([str(binpath)] + args, cwd=repo, env=env, capture_output=True, text=True, timeout=30)
    return r.returncode, r.stdout, r.stderr


def seed_payload_db(repo: Path, binpath: Path):
    repo.mkdir(parents=True, exist_ok=True)
    subprocess.run(["git", "init", "-q"], cwd=repo, check=True)
    env = bench.base_env()
    env["BOSSMAN_DB"] = str(repo / ".bossman" / "bossman.db")
    ids = []
    for i in range(55):
        r = subprocess.run([str(binpath), "add", f"Task {i} implement auth token handler", "--body", "B" * 250, "--json"], cwd=repo, env=env, capture_output=True, text=True)
        ids.append(json.loads(r.stdout)["id"])
    # block task 10 by task 9 (so completing 9 unblocks 10)
    subprocess.run([str(binpath), "block", ids[10], ids[9]], cwd=repo, env=env, check=True)
    for i in range(20):
        subprocess.run([str(binpath), "remember", f"Decision number {i}: cache TTL is {100+i}s for module {i} with extra explanation text here"], cwd=repo, env=env, stdout=subprocess.DEVNULL)
    return ids


def payload_comparison(root: Path, old_bin: Path, new_bin: Path):
    out = {}
    for label, b in (("old", old_bin), ("new", new_bin)):
        repo = root / f"payload-{label}"
        ids = seed_payload_db(repo, b)
        cases = {
            "list --json": ["list", "--json"],
            "ready --json": ["ready", "--json"],
            "note --json": ["note", ids[0], "progress update", "--json"],
            "prime default (no --json)": ["prime"],
            "prime --json": ["prime", "--json"],
        }
        if label == "new":
            cases["prime --compact"] = ["prime", "--compact"]
            cases["prime --hook-json"] = ["prime", "--hook-json"]
        stats = {}
        for name, args in cases.items():
            rc, so, se = run_cli(b, repo, args)
            stats[name] = {"rc": rc, "bytes": len(so), "approx_tokens_chars_div_4": round(len(so) / 4)}
        # compare done on blocker id[9] (run last since mutates status)
        for name, args in (("done (blocker)", ["done", ids[9], "--result", "fixed", "--json"]), ("done human", ["done", ids[9], "--result", "fixed"])):
            pass
        rc, so, _ = run_cli(b, repo, ["done", ids[9], "--result", "fixed", "--json"])
        stats["done --json"] = {"rc": rc, "bytes": len(so), "approx_tokens_chars_div_4": round(len(so) / 4)}
        out[label] = stats
    # separate fresh pair for human done comparison
    for label, b in (("old_human_done", old_bin), ("new_human_done", new_bin)):
        repo = root / f"doneh-{label}"
        ids = seed_payload_db(repo, b)
        rc, so, _ = run_cli(b, repo, ["done", ids[9], "--result", "fixed"])
        out.setdefault("human_done_cmp", {})[label] = {"bytes": len(so), "preview": so[:600]}
    return out


def run_s1(root: Path, label: str, binpath: Path, rep: int, skill_dir: Path):
    tag = f"s1-{label}-r{rep}"
    repo = root / tag
    bench.make_stint_sandbox(repo)
    keys = ["t1", "t2", "t3", "t4"]
    ids = bench.seed_tasks(repo, keys)
    # Make bossman invocations use this specific binary regardless of PATH
    shim = root / f"shim-{tag}"
    shim.mkdir()
    (shim / "bossman").write_text(f'#!/bin/sh\nexec "{binpath}" "$@"\n')
    (shim / "bossman").chmod(0o755)
    env = bench.base_env("lead-1")
    env["PATH"] = str(shim) + ":" + env["PATH"]

    prompt = f"""You are agent `lead-1` working in the Go repository `{repo}`. Tasks are already tracked in this project's issue tracker (labels `t1`, `t2`, `t3`, `t4`). Your `BOSSMAN_AGENT` environment variable is already set to `lead-1`.

Complete all four tracked tasks with their benchmark tests passing. Follow your configured skills for how to track tasks and project knowledge. Work sequentially by yourself — do NOT spawn subagents and do NOT use background jobs. Never edit any `*_bench_test.go` file and only edit code files permitted by each task's spec. When finished, reply concisely with a JSON list of task ids you completed and their test outcomes."""
    cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
           "--no-context-files", "--no-prompt-templates", "--no-themes",
           "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
           "--skill", str(skill_dir), "--", prompt]
    log = root / f"{tag}.jsonl"
    t0 = time.time()
    with open(log, "w") as f:
        proc = subprocess.Popen(cmd, cwd=repo, env=env, stdout=f, stderr=subprocess.PIPE, text=True, start_new_session=True)
        try:
            rc = proc.wait(timeout=900)
        except subprocess.TimeoutExpired:
            import signal
            os.killpg(proc.pid, signal.SIGKILL)
            rc = "timeout"
    wall = round(time.time() - t0, 2)

    truth, tampered = bench.restore_and_grade_tests(repo, keys)
    tasks = json.loads(run_cli(binpath, repo, ["list", "--json"])[1])
    m = bench.parse_pi_log(log)
    # exact tracker result chars injected into context from bossman commands
    bossman_result_chars = 0
    ready_list_status_calls_after_done = 0
    seen_done = False
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "tool_execution_end":
            cmd_str = line # fallback below via result content check
            txt = "".join(c.get("text", "") for c in d.get("result", {}).get("content", []) if isinstance(c, dict))
            # map call id via precomputed map
    call_cmds = {}
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
            for c in d["message"].get("content") or []:
                if isinstance(c, dict) and c.get("type") == "toolCall":
                    cmd_s = str((c.get("arguments") or {}).get("command") or "")
                    call_cmds[c.get("id")] = cmd_s
                    if "bossman done" in cmd_s:
                        seen_done = True
                    elif seen_done and any(w in cmd_s for w in ("bossman ready", "bossman list", "bossman status", "bossman next")) and "done" not in cmd_s.split("bossman")[-1][:15]:
                        ready_list_status_calls_after_done += 1
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "tool_execution_end":
            c = call_cmds.get(d.get("toolCallId"), "")
            if "bossman" in c:
                bossman_result_chars += sum(len(x.get("text", "")) for x in d.get("result", {}).get("content", []) if isinstance(x, dict))

    return {
        "label": label, "rep": rep, "rc": rc, "wall_s": wall,
        "tests_passed": sum(truth.values()),
        "tasks_done_in_db": sum(1 for t in tasks if t["status"] == "done"),
        "tasks_in_progress_left": sum(1 for t in tasks if t["status"] == "in_progress"),
        "extra_poll_calls_after_first_done": ready_list_status_calls_after_done,
        "bossman_output_chars_read_into_context": bossman_result_chars,
        "metrics": m,
    }


def main():
    root = Path(f"/tmp/bossman-bench/p0-ab-{time.strftime('%H%M%S')}")
    root.mkdir(parents=True, exist_ok=True)
    print("P0 AB root:", root, flush=True)
    build_old_binary(root)
    old_bin, new_bin = root / "bm-old", root / "bm-new"

    # Use identical lean skill (pre-P0 SKILL.md from git HEAD) for both binary arms
    sk_dir = root / "skill"
    sk_dir.mkdir()
    (sk_dir / "SKILL.md").write_text(subprocess.run(["git", "show", "HEAD:internal/skill/SKILL.md"], cwd=bench.BOSSMAN_REPO, capture_output=True, text=True, check=True).stdout)

    out = {"root": str(root)}
    out["payloads"] = payload_comparison(root, old_bin, new_bin)
    (root / "payloads.json").write_text(json.dumps(out["payloads"], indent=2))
    print("payloads done", flush=True)

    out["s1"] = []
    # run old rep1 and new rep1 in parallel (2 concurrent pi streams), then rep2 pair
    import concurrent.futures
    for rep in (1, 2):
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as ex:
            f_old = ex.submit(run_s1, root, "old", old_bin, rep, sk_dir)
            f_new = ex.submit(run_s1, root, "new", new_bin, rep, sk_dir)
            r_old, r_new = f_old.result(), f_new.result()
        out["s1"].extend([r_old, r_new])
        (root / "partial_s1.json").write_text(json.dumps(out["s1"], indent=2))
        print(f"s1 pair {rep} done", flush=True)

    (root / "summary.json").write_text(json.dumps(out, indent=2))
    print("P0 AB COMPLETE:", root, flush=True)


if __name__ == "__main__":
    main()
