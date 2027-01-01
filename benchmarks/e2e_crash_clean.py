#!/usr/bin/env python3
"""Uncontaminated crash+resume isolation: binaries/skills in unrelated private dirs."""
import concurrent.futures
import json
import secrets
import subprocess
import time
from pathlib import Path

import bench
import e2e_improvement as e2e

REPS = 4


def isolated_build(rev: str, tag: str):
    # random unrelated top-level temp dirs (outside /tmp/bossman-bench shared root)
    bdir = Path(f"/tmp/bmbin-{tag}-{secrets.token_hex(6)}")
    bdir.mkdir(mode=0o700)
    wt = Path(f"/tmp/bmwt-{tag}-{secrets.token_hex(6)}")
    subprocess.run(["git", "worktree", "add", "-q", "--detach", str(wt), rev], cwd=bench.BOSSMAN_REPO, check=True)
    bpath = bdir / "bossman"
    subprocess.run(["go", "build", "-ldflags=-s -w", "-o", str(bpath), "./cmd/bossman"], cwd=wt, check=True)
    subprocess.run(["git", "worktree", "remove", "--force", str(wt)], cwd=bench.BOSSMAN_REPO, check=True)

    sdir = Path(f"/tmp/bmskill-{tag}-{secrets.token_hex(6)}")
    sdir.mkdir(mode=0o700)
    tree = subprocess.run(["git", "ls-tree", "-r", "--name-only", rev, "skills/bossman"], cwd=bench.BOSSMAN_REPO, capture_output=True, text=True, check=True).stdout.splitlines()
    for rel in tree:
        content = subprocess.run(["git", "show", f"{rev}:{rel}"], cwd=bench.BOSSMAN_REPO, capture_output=True, text=True, check=True).stdout
        dst = sdir / Path(rel).relative_to("skills/bossman")
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_text(content)
    return bpath, sdir, bdir, sdir


def main():
    root = Path(f"/tmp/bmwork-crash-{secrets.token_hex(6)}")
    root.mkdir(mode=0o700)
    print("clean crash root:", root, flush=True)
    ob, os_, obdir, osd = isolated_build("655969b", "o")
    lb, ls_, lbdir, lsd = isolated_build("HEAD", "l")
    print("orig bin:", ob, "latest bin:", lb, flush=True)

    out = {"root": str(root), "orig": [], "latest": []}
    for rep in range(1, REPS + 1):
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as ex:
            # Pass private root per call so sandbox sits outside any shared root containing binaries
            def run_one(label, bpath, sdir):
                subroot = Path(f"/tmp/bmrun-{label}-{secrets.token_hex(5)}")
                subroot.mkdir(mode=0o700)
                r = e2e.run_crash_once(subroot, label, rep, bpath, sdir)
                return r
            fo = ex.submit(run_one, "orig", ob, os_)
            fl = ex.submit(run_one, "latest", lb, ls_)
            ro, rl = fo.result(), fl.result()
        out["orig"].append(ro)
        out["latest"].append(rl)
        (root / "summary.json").write_text(json.dumps(out, indent=2))
        print(f"rep {rep} done: orig tests={ro['final_tests_passed']} t2={ro['t2_final_status']}/{ro['t2_final_owner']} wall={ro['resume_wall_s']} tok={ro['resume_metrics']['total_model_tokens']} sqlite3={ro['resumer_sqlite3_calls']} | latest tests={rl['final_tests_passed']} t2={rl['t2_final_status']}/{rl['t2_final_owner']} wall={rl['resume_wall_s']} tok={rl['resume_metrics']['total_model_tokens']} sqlite3={rl['resumer_sqlite3_calls']}", flush=True)

    # clean private binaries after run (sandboxes in /tmp remain for inspection)
    import shutil
    for d in (obdir, osd, lbdir, lsd):
        shutil.rmtree(d, ignore_errors=True)


if __name__ == "__main__":
    main()
