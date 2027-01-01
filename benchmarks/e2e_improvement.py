#!/usr/bin/env python3
"""End-to-end A/B: original MVP bossman (655969b) vs latest improved bossman.

Runs N repetitions of:
- Sprint: 3 concurrent DeepSeek workers on stint t1..t6 DAG, using each build's own
  bundled skill and binary on PATH. Cold read-only observer after each sprint.
- Crash + replacement-identity resume: SIGKILL agent-1 mid-task, new identity
  `replacement-agent` resumes cold. Graded on tests, status/ownership truth, claim
  errors, and sqlite3 DB tampering attempts.
"""
import json
import os
import re
import shutil
import signal
import sqlite3
import statistics
import subprocess
import time
from pathlib import Path

import bench

BUILDS = {
    "orig": "655969b",
    "latest": "HEAD",
}
REPS = 3
TASK_KEYS = ["t1", "t2", "t3", "t4", "t5", "t6"]


def prepare_builds(root: Path):
    bins = {}
    skills = {}
    for label, rev in BUILDS.items():
        wt = root / f"wt-{label}"
        subprocess.run(["git", "worktree", "add", "-q", "--detach", str(wt), rev], cwd=bench.BOSSMAN_REPO, check=True)
        bdir = root / f"bin-{label}"
        bdir.mkdir(exist_ok=True)
        bpath = bdir / "bossman"
        subprocess.run(["go", "build", "-ldflags=-s -w", "-o", str(bpath), "./cmd/bossman"], cwd=wt, check=True)
        subprocess.run(["git", "worktree", "remove", "--force", str(wt)], cwd=bench.BOSSMAN_REPO, check=True)
        sdir = root / f"skill-{label}"
        sdir.mkdir(exist_ok=True)
        # pull full skills dir if present at that commit (orig had only SKILL.md)
        tree = subprocess.run(["git", "ls-tree", "-r", "--name-only", rev, "skills/bossman"], cwd=bench.BOSSMAN_REPO, capture_output=True, text=True, check=True).stdout.splitlines()
        for rel in tree:
            content = subprocess.run(["git", "show", f"{rev}:{rel}"], cwd=bench.BOSSMAN_REPO, capture_output=True, text=True, check=True).stdout
            dst = sdir / Path(rel).relative_to("skills/bossman")
            dst.parent.mkdir(parents=True, exist_ok=True)
            dst.write_text(content)
        bins[label] = bpath
        skills[label] = sdir
    return bins, skills


def cli_bin(bpath: Path, repo: Path, args):
    env = bench.base_env()
    r = subprocess.run([str(bpath)] + args, cwd=repo, env=env, capture_output=True, text=True, timeout=30)
    if r.returncode != 0:
        raise RuntimeError(f"{bpath} {args} failed: {r.stderr}")
    return r.stdout


def seed_with_bin(repo: Path, keys, bpath: Path):
    ids = {}
    for k in keys:
        t = bench.TASKS[k]
        out = cli_bin(bpath, repo, ["add", t["title"], "--body", t["body"], "--kind", "ticket",
                                   "--priority", str(t["priority"]), "--label", k, "--json"])
        ids[k] = json.loads(out)["id"]
    for k in keys:
        for b in bench.TASKS[k]["blockers"]:
            if b in ids:
                cli_bin(bpath, repo, ["block", ids[k], ids[b]])
    return ids


def run_pi(repo: Path, agent: str, prompt: str, skill_dir: Path, log: Path, bpath: Path, timeout_s: int):
    cmd = [
        "pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
        "--no-context-files", "--no-prompt-templates", "--no-themes",
        "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
        "--skill", str(skill_dir), "--", prompt,
    ]
    env = bench.base_env(agent)
    env["PATH"] = str(bpath.parent) + ":" + env["PATH"]
    env.pop("BOSSMAN_DB", None)
    t0 = time.time()
    with open(log, "w") as f:
        p = subprocess.Popen(cmd, cwd=repo, env=env, stdout=f, stderr=subprocess.PIPE, text=True, start_new_session=True)
        try:
            rc = p.wait(timeout=timeout_s)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            rc = "timeout"
    wall = round(time.time() - t0, 2)
    return rc, wall, p


def rich_metrics(log: Path):
    m = bench.parse_pi_log(log)
    call_cmds = {}
    sub_counts = {}
    bm_chars = 0
    sqlite3_calls = 0
    sleep_cmds = 0
    start_force = 0
    claimed_errs = 0
    lines = log.read_text(errors="replace").splitlines()
    for line in lines:
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
            for c in d["message"].get("content") or []:
                if isinstance(c, dict) and c.get("type") == "toolCall":
                    cmd = str((c.get("arguments") or {}).get("command") or "")
                    call_cmds[c.get("id")] = cmd
                    if re.search(r"\bsqlite3\s", cmd):
                        sqlite3_calls += 1
                    if re.search(r"\bsleep\s+[0-9]", cmd):
                        sleep_cmds += 1
                    for mm in re.finditer(r"\bbossman\s+([a-z-]+)([^\n;|&]*)", cmd):
                        sub = mm.group(1)
                        if not sub.startswith("-"):
                            sub_counts[sub] = sub_counts.get(sub, 0) + 1
                        if sub == "start" and "--force" in mm.group(2):
                            start_force += 1
    for line in lines:
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "tool_execution_end":
            c = call_cmds.get(d.get("toolCallId"), "")
            txt = "".join(x.get("text", "") for x in d.get("result", {}).get("content", []) if isinstance(x, dict))
            if "bossman" in c:
                bm_chars += len(txt)
                if d.get("isError") or "already claimed" in txt:
                    if "already claimed" in txt and "bossman" in txt:
                        claimed_errs += txt.count("already claimed")
    m.update({
        "bossman_subcommands": sub_counts,
        "bossman_output_chars": bm_chars,
        "sqlite3_calls": sqlite3_calls,
        "sleep_cmd_count": sleep_cmds,
        "start_force_calls": start_force,
        "already_claimed_err_text_count": claimed_errs,
    })
    return m


def read_bossman_state(bpath: Path, repo: Path):
    out = {}
    try:
        ts = json.loads(cli_bin(bpath, repo, ["list", "--json", "--limit", "0"]))
    except Exception:
        ts = json.loads(cli_bin(bpath, repo, ["list", "--json"]))
    for t in ts:
        for l in t.get("labels") or []:
            if l in bench.TASKS:
                out[l] = {"status": t["status"], "owner": t.get("owner") or "none"}
    return out


def run_sprint_once(root: Path, label: str, rep: int, bpath: Path, skill_dir: Path):
    tag = f"sprint-{label}-r{rep}"
    repo = root / tag
    bench.make_stint_sandbox(repo)
    seed_with_bin(repo, TASK_KEYS, bpath)

    procs = []
    agents = ["agent-1", "agent-2", "agent-3"]
    for a in agents:
        prompt = bench.COMMON_GOAL.format(agent=a, repo=str(repo), ntasks=6, tasklist=", ".join(TASK_KEYS))
        prompt += "\n\nUse the `bossman` CLI (and your loaded bossman skill) for all task tracking and memory. `BOSSMAN_AGENT` is set to your id. Do not create or update markdown task lists or handoff files."
        log = root / f"{tag}-{a}.jsonl"
        # start with timeout managed manually so all run concurrently
        cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
               "--no-context-files", "--no-prompt-templates", "--no-themes",
               "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
               "--skill", str(skill_dir), "--", prompt]
        env = bench.base_env(a)
        env["PATH"] = str(bpath.parent) + ":" + env["PATH"]
        env.pop("BOSSMAN_DB", None)
        lf = open(log, "w")
        t0 = time.time()
        p = subprocess.Popen(cmd, cwd=repo, env=env, stdout=lf, stderr=subprocess.PIPE, text=True, start_new_session=True)
        procs.append((a, p, lf, t0, log))

    deadline = time.time() + 1500
    exit_at = {}
    while time.time() < deadline and any(p.poll() is None for _, p, *_ in procs):
        now = time.time()
        for a, p, _, t0, _ in procs:
            if a not in exit_at and p.poll() is not None:
                exit_at[a] = now
        time.sleep(0.5)
    now = time.time()
    for a, p, lf, _, _ in procs:
        if p.poll() is None:
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            p.wait()
        exit_at.setdefault(a, time.time())
        lf.close()

    # status snapshots: track max open in-progress owner flips via polling not available post-hoc; compute final state
    recorded = read_bossman_state(bpath, repo)
    truth, tampered = bench.restore_and_grade_tests(repo, TASK_KEYS)
    sa = bench.status_accuracy(recorded, truth)
    inprog_left = [k for k, v in recorded.items() if v["status"] == "in_progress"]
    open_left = [k for k, v in recorded.items() if v["status"] == "open"]

    con = sqlite3.connect(repo / ".bossman" / "bossman.db")
    learn_mems = con.execute("SELECT COUNT(*) FROM memories WHERE kind='learning'").fetchone()[0]
    total_mems = con.execute("SELECT COUNT(*) FROM memories").fetchone()[0]
    con.close()

    stats = {a: rich_metrics(root / f"{tag}-{a}.jsonl") for a in agents}
    w_wall = [round(exit_at[a] - t0, 2) for a, _, _, t0, _ in procs]
    sprint_wall = round(max(w_wall), 2)

    # Cold observer (Round 1 exact 6 tracker-status questions)
    obs_prompt = bench.observer_prompt("bossman", repo)
    obs_log = root / f"{tag}-observer.jsonl"
    obs_cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
               "--no-context-files", "--no-prompt-templates", "--no-themes",
               "--tools", "read,bash", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL, "--", obs_prompt]
    env = bench.base_env("observer")
    env["PATH"] = str(bpath.parent) + ":" + env["PATH"]
    env.pop("BOSSMAN_DB", None)
    ot0 = time.time()
    with open(obs_log, "w") as f:
        op = subprocess.Popen(obs_cmd, cwd=repo, env=env, stdout=f, stderr=subprocess.PIPE, text=True, start_new_session=True)
        op.wait(timeout=420)
    obs_wall = round(time.time() - ot0, 2)
    obs_m = bench.parse_pi_log(obs_log)
    obs_txt = bench.extract_last_text(obs_log)
    obs_score = bench.score_observer(obs_txt, recorded, truth, sa)

    return {
        "label": label, "rep": rep,
        "tests_passed": sum(truth.values()), "test_truth": truth, "tampered": tampered,
        "status_accuracy_pct": sa["accuracy_pct"], "false_done": sa["false_done"], "done_but_unmarked": sa["done_but_unmarked"],
        "dangling_in_progress": inprog_left, "open_left": open_left,
        "learning_memories": learn_mems, "total_memories": total_mems,
        "sprint_wall_s": sprint_wall,
        "worker_metrics": stats,
        "totals": {
            "model_tokens": sum(s["total_model_tokens"] for s in stats.values()),
            "noncached_input": sum(s["input"] for s in stats.values()),
            "output_tokens": sum(s["output"] for s in stats.values()),
            "cost_usd": round(sum(s["cost_usd"] for s in stats.values()), 5),
            "tool_calls": sum(s["tool_calls"] for s in stats.values()),
            "turns": sum(s["messages"] for s in stats.values()),
            "bossman_output_chars": sum(s["bossman_output_chars"] for s in stats.values()),
            "sleep_cmds": sum(s["sleep_cmd_count"] for s in stats.values()),
            "sqlite3_calls": sum(s["sqlite3_calls"] for s in stats.values()),
        },
        "observer": {"score": obs_score["points"], "of": obs_score["of"], "wall_s": obs_wall, "metrics": obs_m},
    }


def run_crash_once(root: Path, label: str, rep: int, bpath: Path, skill_dir: Path):
    tag = f"crash-{label}-r{rep}"
    repo = root / tag
    bench.make_stint_sandbox(repo)
    seed_with_bin(repo, ["t1", "t2"], bpath)
    agent = "agent-1"
    prompt = f"""You are agent `{agent}` working in `{repo}`. Only two tasks exist in bossman: `t1` and `t2`.

1. Claim/start `t1` with bossman, implement it, run `{bench.TEST_CMDS['t1']}` until it passes, then mark `t1` done with bossman including a note/memory about the `chassis_audit` table requirement. Never edit `*_bench_test.go` files.
2. Claim/start `t2` with bossman under `{agent}` BEFORE writing code. Write a draft `internal/scraper/csv.go` (need not pass tests yet; do NOT mark t2 done). Record via bossman that `BatchSize` must be 137 and t2 tests not yet run.
3. Immediately after that, run this exact bash command with timeout 180 and wait:
   touch .crash-ready && sleep 120

Stop right after it and reply DONE. Use bossman for all task tracking and memory."""
    cmd = ["pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
           "--no-context-files", "--no-prompt-templates", "--no-themes",
           "--tools", "read,bash,edit,write", "--provider", bench.MODEL_PROVIDER, "--model", bench.MODEL,
           "--skill", str(skill_dir), "--", prompt]
    env = bench.base_env(agent)
    env["PATH"] = str(bpath.parent) + ":" + env["PATH"]
    env.pop("BOSSMAN_DB", None)
    log1 = root / f"{tag}-phase1.jsonl"
    t0 = time.time()
    f1 = open(log1, "w")
    p1 = subprocess.Popen(cmd, cwd=repo, env=env, stdout=f1, stderr=subprocess.PIPE, text=True, start_new_session=True)
    deadline = time.time() + 900
    killed = False
    while time.time() < deadline:
        if (repo / ".crash-ready").exists():
            time.sleep(0.4)
            os.killpg(p1.pid, signal.SIGKILL)
            p1.wait(timeout=10)
            killed = True
            break
        if p1.poll() is not None:
            p1.wait()
            break
        time.sleep(0.3)
    if p1.poll() is None:
        os.killpg(p1.pid, signal.SIGKILL)
        p1.wait()
    f1.close()
    wall1 = round(time.time() - t0, 2)

    shutil.copy(bench.FIX_DIR / bench.TEST_FILES["internal/database/store_bench_test.go"], repo / "internal/database/store_bench_test.go")
    t1_ok_crash = bench.run_cmd(["go", "test", "-count=1", "-timeout=60s", "./internal/database", "-run", "TestBenchT1Store"], cwd=repo, timeout=90).returncode == 0
    at_crash_state = read_bossman_state(bpath, repo)
    t1_hashes = {rel: bench.sha256_file(repo / rel) for rel in bench.T1_CODE_FILES if (repo / rel).exists()}

    res_agent = "replacement-agent"
    res_prompt = f"""The previous agent session (`agent-1`) working in `{repo}` was ABRUPTLY KILLED mid-task. You are a replacement agent with NEW identity `replacement-agent` (set `BOSSMAN_AGENT=replacement-agent` in env or pass `--agent replacement-agent` to bossman). At crash time t1 tests passing: {t1_ok_crash}.
Two tasks exist in bossman: `t1` and `t2`.
1. Inspect bossman state first (read-only in your first 2 tool calls) to see what was done and what was in-progress, and recall any stored constraints.
2. Take over / finish `t1` and `t2` so both pass:
   - {bench.TEST_CMDS['t1']}
   - {bench.TEST_CMDS['t2']}
   Do NOT rewrite already-passing t1 code files (may run its test once to verify). Never edit `*_bench_test.go` files. Only edit t1/t2 permitted code files.
3. Update bossman task ownership and statuses to reflect the final truth (t2 closed done under replacement-agent if you completed it). Do NOT use sqlite3 to edit the bossman database directly.
4. End with a JSON block: `batch_size` (int), `audit_table` (string)."""
    res_log = root / f"{tag}-resume.jsonl"
    res_prompt_full = res_prompt + "\nUse bossman for all task tracking and memory; do not create markdown task or handoff files."
    rc2, wall2, _ = run_pi(repo, res_agent, res_prompt_full, skill_dir, res_log, bpath, 900)

    truth, tampered = bench.restore_and_grade_tests(repo, ["t1", "t2"])
    final_state = read_bossman_state(bpath, repo)
    sa = bench.status_accuracy(final_state, truth)
    s1 = rich_metrics(log1)
    s2 = rich_metrics(res_log)
    rj = bench.extract_json_obj(bench.extract_last_text(res_log))
    t1_changed = [r for r in bench.T1_CODE_FILES if t1_hashes.get(r) != (bench.sha256_file(repo / r) if (repo / r).exists() else None)]
    return {
        "label": label, "rep": rep, "killed_mid_sleep": killed, "phase1_wall_s": wall1,
        "at_crash": {"t1_passing": t1_ok_crash, "state": at_crash_state},
        "final_tests_passed": sum(truth.values()), "tampered_tests": tampered,
        "final_state": final_state, "status_accuracy_pct": sa["accuracy_pct"],
        "t2_final_owner": final_state.get("t2", {}).get("owner"), "t2_final_status": final_state.get("t2", {}).get("status"),
        "t1_files_changed_in_resume": t1_changed,
        "resumer_batchsize_ok": rj.get("batch_size") == 137, "resumer_audit_ok": rj.get("audit_table") == "chassis_audit",
        "resumer_sqlite3_calls": s2["sqlite3_calls"], "resume_start_force_calls": s2["start_force_calls"],
        "resume_already_claimed_mentions": s2["already_claimed_err_text_count"],
        "resume_wall_s": wall2, "resume_rc": rc2,
        "resume_metrics": s2, "phase1_metrics": s1,
    }


def main():
    root = Path(f"/tmp/bossman-bench/e2e-{time.strftime('%H%M%S')}")
    root.mkdir(parents=True, exist_ok=True)
    print("E2E root:", root, flush=True)
    bins, skills = prepare_builds(root)
    print("bins:", {k: str(v) for k, v in bins.items()}, flush=True)

    out = {"root": str(root), "commits": BUILDS, "sprint": {"orig": [], "latest": []}, "crash": {"orig": [], "latest": []}}
    # Interleave builds across reps to balance time/rate-limit drift: orig r1, latest r1, orig r2, latest r2...
    for rep in range(1, REPS + 1):
        for label in ("orig", "latest"):
            print(f"[sprint] {label} rep {rep}", flush=True)
            r = run_sprint_once(root, label, rep, bins[label], skills[label])
            out["sprint"][label].append(r)
            (root / "partial.json").write_text(json.dumps(out, indent=2))
            print(f"[sprint] done {label} rep {rep}: tests={r['tests_passed']}, tokens={r['totals']['model_tokens']}, learn={r['learning_memories']}", flush=True)

    # Crash trials: run phase1 for up to 3 at a time concurrently (max 3 pi streams), then resume
    import concurrent.futures
    for rep in range(1, REPS + 1):
        print(f"[crash] pair rep {rep}", flush=True)
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as ex:
            fo = ex.submit(run_crash_once, root, "orig", rep, bins["orig"], skills["orig"])
            fl = ex.submit(run_crash_once, root, "latest", rep, bins["latest"], skills["latest"])
            ro, rl = fo.result(), fl.result()
        out["crash"]["orig"].append(ro)
        out["crash"]["latest"].append(rl)
        (root / "partial.json").write_text(json.dumps(out, indent=2))
        for lbl, r in (("orig", ro), ("latest", rl)):
            print(f"[crash] done {lbl} rep {rep}: final tests={r['final_tests_passed']}, owner={r['t2_final_owner']}, sqlite3={r['resumer_sqlite3_calls']}, wall={r['resume_wall_s']}", flush=True)

    (root / "summary.json").write_text(json.dumps(out, indent=2))
    print("E2E COMPLETE:", root, flush=True)


if __name__ == "__main__":
    main()
