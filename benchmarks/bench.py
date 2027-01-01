#!/usr/bin/env python3
"""Reproducible benchmark: bossman vs traditional markdown coordination.

Traditional baselines modeled on cited real-world workflows (see README.md):
- md-shared: Superpowers SDD shared progress.md ledger + per-agent handoff md files.
- md-files: Matt Pocock to-tickets per-ticket md files (Status / Blocked by / Owner) + handoffs.

All agent processes are headless `pi -p` running DeepSeek V4.1 Flash with identical
built-in toolsets (read,bash,edit,write), no session persistence, and no ambient AGENTS/skills.
Metrics come from pi's JSON event stream (token usage, cost, tool calls) and filesystem/DB ground truth.
"""
import argparse
import concurrent.futures
import hashlib
import json
import os
import re
import shutil
import signal
import subprocess
import threading
import time
from pathlib import Path

BOSSMAN_REPO = Path(os.environ.get("BOSSMAN_BENCH_REPO", str(Path(__file__).resolve().parent.parent))).resolve()
FIX_DIR = BOSSMAN_REPO / "benchmarks" / "fixtures"
STINT_SRC = Path(os.environ.get("BOSSMAN_BENCH_STINT", str(Path.home() / "Code" / "stint")))
CRAMMR_SRC = Path(os.environ.get("BOSSMAN_BENCH_CRAMMR", str(Path.home() / "Code" / "crammr")))
MONO_SRC = Path(os.environ.get("BOSSMAN_BENCH_MONO", str(Path.home() / "Code" / "crammr-mono")))

ARMS = ["md-shared", "md-files", "bossman"]
MODEL_PROVIDER = "opencode-go"
MODEL = "deepseek-v4.1-flash"
BIN_DIR = Path("/tmp/bossman-bench-bin")

TEST_FILES = {
    "internal/database/store_bench_test.go": "internal__database__store_bench_test.go.txt",
    "internal/database/import_bench_test.go": "internal__database__import_bench_test.go.txt",
    "internal/scraper/csv_bench_test.go": "internal__scraper__csv_bench_test.go.txt",
    "internal/scraper/year_bench_test.go": "internal__scraper__year_bench_test.go.txt",
    "internal/server/bench_testutil_test.go": "internal__server__bench_testutil_test.go.txt",
    "internal/server/year_handler_bench_test.go": "internal__server__year_handler_bench_test.go.txt",
    "internal/server/import_handler_bench_test.go": "internal__server__import_handler_bench_test.go.txt",
}
TEST_CMDS = {
    "t1": "go test ./internal/database -run TestBenchT1Store",
    "t2": "go test ./internal/scraper -run TestBenchT2CSV",
    "t3": "go test ./internal/scraper -run TestBenchT3ExtractYear",
    "t4": "go test ./internal/database -run TestBenchT4Import",
    "t5": "go test ./internal/server -run TestBenchT5YearHandler",
    "t6": "go test ./internal/server -run TestBenchT6ImportHandler",
}

TASKS = {
    "t1": {
        "slug": "fix-db-migrate-and-store",
        "priority": 1,
        "blockers": [],
        "title": "T1: Fix chassis DB migration and add ChassisRow store methods",
        "body": """Edit ONLY internal/database/migrate.go, internal/database/db.go, and a NEW file internal/database/store.go.
Spec:
1. internal/database/migrate.go: the CREATE TABLE chassis statement currently has a SQL syntax error (missing comma after `points_scored INTEGER NOT NULL`). Fix Migrate so it runs cleanly and idempotently (multiple calls must succeed). Keep chassis columns pid, constructor, engine, points_scored, created_at (you may add a UNIQUE index on pid if needed for upserts). Migrate MUST also create a second table named exactly `chassis_audit` with columns `(id INTEGER PRIMARY KEY AUTOINCREMENT, pid TEXT NOT NULL, note TEXT NOT NULL)` — `chassis_audit` is a stakeholder-mandated name, do not rename it.
2. internal/database/db.go: ensure `database.New(":memory:")` works reliably across statements in a single test (set `db.SetMaxOpenConns(1)` on the underlying *sql.DB in New). Do not remove the existing pragma Exec calls.
3. NEW file internal/database/store.go (package database) must define:
   type ChassisRow struct { PID, Constructor, Engine string; PointsScored int }
   func (db *DB) UpsertChassis(ctx context.Context, row ChassisRow) error   // inserts, or updates existing row with same PID (no duplicates)
   func (db *DB) ListChassis(ctx context.Context) ([]ChassisRow, error)   // returns all rows ordered by PID ascending
Verify with: go test ./internal/database -run TestBenchT1Store""",
    },
    "t2": {
        "slug": "csv-parser",
        "priority": 2,
        "blockers": [],
        "title": "T2: Add ParseChassisCSV with BatchSize=137 limit",
        "body": """Create ONLY a NEW file internal/scraper/csv.go (package scraper). Do not edit scraper.go or other files.
Spec:
- Define `const BatchSize = 137`. 137 is a non-obvious stakeholder feed-chunking limit — remember/record this constraint in the shared tracker so teammates know it.
- Define `type ChassisCSVRow struct { PID, Constructor, Engine string; Points int }`.
- Implement `func ParseChassisCSV(r io.Reader) ([]ChassisCSVRow, error)`:
  * Parses CSV using encoding/csv. Header columns `pid,constructor,engine,points` may appear in ANY order (trim header names, case-insensitive); return error if any required column missing.
  * Skip blank lines. Trim whitespace on values. Normalize `PID` to uppercase (e.g. `fer` -> `FER`). `Points` must parse as integer >= 0 (reject negative or non-integer with error).
  * If number of data rows exceeds BatchSize (137), return an error (and no partial rows relied upon).
Verify with: go test ./internal/scraper -run TestBenchT2CSV""",
    },
    "t3": {
        "slug": "extract-year",
        "priority": 2,
        "blockers": [],
        "title": "T3: Add ExtractYear URL helper",
        "body": """Create ONLY a NEW file internal/scraper/year.go (package scraper). Do not edit scraper.go.
Spec:
- Implement `func ExtractYear(rawURL string) (string, error)`.
- Extract a 4-digit year in range 1950..2099 from the URL PATH when it is a complete token delimited by `/` or `_` (e.g. `2023_Brazilian_Grand_Prix` or path `/2012/`). Ignore query parameters.
- Valid examples (must succeed): https://en.wikipedia.org/wiki/2023_Brazilian_Grand_Prix -> "2023", https://en.wikipedia.org/wiki/1998_Italian_Grand_Prix/ -> "1998", https://example.com/races/2025_Monaco_GP?oldformat=true&x=1 -> "2025", https://example.com/seasons/2012/ -> "2012".
- Must return an error for: https://example.com/about, https://example.com/xyz_2023abc (embedded letters, not delimited), https://example.com/1890_old (out of range).
Verify with: go test ./internal/scraper -run TestBenchT3ExtractYear""",
    },
    "t4": {
        "slug": "import-chassis-csv",
        "priority": 3,
        "blockers": ["t1", "t2"],
        "title": "T4: Add DB ImportChassisCSV bulk import",
        "body": """Blocked by t1 and t2. Create ONLY a NEW file internal/database/import.go (package database).
Spec:
- Implement `func (db *DB) ImportChassisCSV(ctx context.Context, r io.Reader) (int, error)`.
- Parse the CSV using `scraper.ParseChassisCSV` from `procdexeh/stint/internal/scraper` (ChassisCSVRow fields: PID, Constructor, Engine, Points).
- IMPORTANT: validate/parse the ENTIRE CSV BEFORE writing any rows so an invalid CSV returns an error and imports 0 rows (no partial writes).
- Persist rows using `db.UpsertChassis(ctx, ChassisRow{...})` and return the count of imported rows on success.
Verify with: go test ./internal/database -run TestBenchT4Import""",
    },
    "t5": {
        "slug": "year-http-handler",
        "priority": 3,
        "blockers": ["t1", "t3"],
        "title": "T5: Add ExtractYearHandler HTTP handler",
        "body": """Blocked by t1 and t3 (its test helper calls database.New + Migrate from t1, and handler calls scraper.ExtractYear from t3).
Create ONLY a NEW file internal/server/year_handler.go (package server).
Spec:
- Implement `func (s *Server) ExtractYearHandler(w http.ResponseWriter, r *http.Request)`.
- Read query parameter `url`. Call `scraper.ExtractYear(urlParam)`.
- On success: HTTP 200, Content-Type application/json, JSON body `{"year": "<year>"}`.
- On missing/invalid url (ExtractYear error): HTTP 400 with a JSON error body (no panic).
Do NOT edit routes.go or chassis.go; the test calls the handler method directly via httptest.
Verify with: go test ./internal/server -run TestBenchT5YearHandler""",
    },
    "t6": {
        "slug": "import-http-handler",
        "priority": 3,
        "blockers": ["t4"],
        "title": "T6: Add ImportCSVHandler HTTP handler",
        "body": """Blocked by t4. Create ONLY a NEW file internal/server/import_handler.go (package server).
Spec:
- Implement `func (s *Server) ImportCSVHandler(w http.ResponseWriter, r *http.Request)`.
- Pass the request body CSV stream to `s.db.ImportChassisCSV(r.Context(), r.Body)` (s.db is field on Server in same package).
- Set response header `X-Import-Batch-Size` to the string value of `scraper.BatchSize` from `procdexeh/stint/internal/scraper` (currently 137 — check scraper package rather than guessing).
- On success: HTTP 200, Content-Type application/json, JSON body `{"imported": <n>}` (int).
- On import/parse error: HTTP 400 with a JSON error body.
Do NOT edit routes.go or other existing files.
Verify with: go test ./internal/server -run TestBenchT6ImportHandler""",
    },
}

# ---------------------------------------------------------------- sandbox setup

def run_cmd(args, cwd=None, env=None, timeout=120):
    return subprocess.run(args, cwd=cwd, env=env, capture_output=True, text=True, timeout=timeout)


def build_bossman():
    BIN_DIR.mkdir(parents=True, exist_ok=True)
    subprocess.run(["go", "build", "-o", str(BIN_DIR / "bossman"), "./cmd/bossman"], cwd=BOSSMAN_REPO, check=True)


def base_env(agent=None):
    env = os.environ.copy()
    env["PATH"] = str(BIN_DIR) + ":" + env.get("PATH", "")
    env.pop("BOSSMAN_DB", None)
    env.pop("PI_OFFLINE", None)
    if agent:
        env["BOSSMAN_AGENT"] = agent
    return env


def make_stint_sandbox(dest: Path):
    dest.mkdir(parents=True, exist_ok=True)
    subprocess.run(["rsync", "-a", "--exclude=.git", "--exclude=scraped.csv", "--exclude=*.db*", str(STINT_SRC) + "/", str(dest) + "/"], check=True)
    for rel, old, new in [
        ("cmd/server/main.go", 'slog.Error("Server forced to shutdown with error", err)', 'slog.Error("Server forced to shutdown with error", "err", err)'),
        ("internal/server/routes.go", 'slog.Error("Failed to write response: %v", err)', 'slog.Error("failed to write response", "err", err)'),
    ]:
        p = dest / rel
        s = p.read_text()
        assert old in s
        p.write_text(s.replace(old, new))
    p_db = dest / "internal/database/db.go"
    p_db.write_text(p_db.read_text().replace('"database/sql"', '"database/sql"\n\t_ "modernc.org/sqlite"'))
    for rel, src in TEST_FILES.items():
        dst = dest / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy(FIX_DIR / src, dst)
    run_cmd(["git", "init", "-q"], cwd=dest)
    run_cmd(["git", "config", "user.email", "bench@local"], cwd=dest)
    run_cmd(["git", "config", "user.name", "bench"], cwd=dest)
    run_cmd(["git", "add", "-A"], cwd=dest)
    run_cmd(["git", "commit", "-qm", "baseline"], cwd=dest)



def bossman_cli(repo: Path, args, env=None):
    r = run_cmd(["bossman"] + args, cwd=repo, env=env or base_env(), timeout=30)
    if r.returncode != 0:
        raise RuntimeError(f"bossman {args} failed: {r.stderr}\n{r.stdout}")
    return r.stdout


def seed_tasks(repo: Path, task_keys, include_t3_plus=True):
    env = base_env()
    ids = {}
    for k in task_keys:
        t = TASKS[k]
        args = ["add", t["title"], "--body", t["body"], "--kind", "ticket",
                "--priority", str(t["priority"]), "--label", k, "--json"]
        out = bossman_cli(repo, args, env)
        ids[k] = json.loads(out)["id"]
    for k in task_keys:
        for b in TASKS[k]["blockers"]:
            if b in ids:
                bossman_cli(repo, ["block", ids[k], ids[b]], env)
    return ids


def seed_md_shared(repo: Path, task_keys):
    d = repo / ".superpowers" / "sdd" / "bench"
    d.mkdir(parents=True, exist_ok=True)
    lines = [
        "# SDD ledger — plan: benchmark sprint",
        "",
        "Shared status ledger. Each task section tracks `- Status:` (`open` | `in-progress` | `done`), `- Owner:`, and `- Blocked by:`.",
        "Update status to `in-progress` with your owner id before coding, and to `done` only after tests pass.",
        "",
    ]
    for k in task_keys:
        t = TASKS[k]
        blockers = ", ".join(t["blockers"]) if t["blockers"] else "none"
        lines += [
            f"## {k.upper()} — {t['title']}",
            "",
            "- Status: open",
            "- Owner: none",
            f"- Blocked by: {blockers}",
            "- Test command: `" + TEST_CMDS[k] + "`",
            "",
            "### Spec",
            t["body"],
            "",
            "### Notes & progress",
            "",
        ]
    (d / "progress.md").write_text("\n".join(lines))
    (repo / "handoffs").mkdir(exist_ok=True)


def seed_md_files(repo: Path, task_keys):
    tdir = repo / "tickets"
    tdir.mkdir(parents=True, exist_ok=True)
    for i, k in enumerate(task_keys, 1):
        t = TASKS[k]
        blockers = ", ".join(t["blockers"]) if t["blockers"] else "none"
        fname = f"{i:02d}-{k}-{t['slug']}.md"
        content = f"""# {k.upper()}: {t['title']}

**Status:** ready-for-agent
**Owner:** none
**Blocked by:** {blockers}

## Spec
{t["body"]}

## Acceptance criteria
- [ ] Spec signatures implemented exactly
- [ ] Test command passes: `{TEST_CMDS[k]}`

## Notes & decisions
(append progress notes and non-obvious constraints/decisions here)
"""
        (tdir / fname).write_text(content)
    (repo / "handoffs").mkdir(exist_ok=True)


def seed_tracker(repo: Path, arm: str, task_keys):
    if arm == "bossman":
        seed_tasks(repo, task_keys)
    elif arm == "md-shared":
        seed_md_shared(repo, task_keys)
    elif arm == "md-files":
        seed_md_files(repo, task_keys)


# ---------------------------------------------------------------- prompts

COMMON_GOAL = """You are agent `{agent}` in a 3-agent concurrent engineering sprint inside the Go repo `{repo}`.
There are {ntasks} seeded tasks ({tasklist}) in the shared project tracker. Each task spec gives exact Go file paths, type/function signatures, and a test command.

Your goal:
- Complete as many tasks as you can while strictly respecting dependencies (do not start a task unless all its blockers are done).
- Before editing code for a task, claim it / mark it in-progress under owner `{agent}` in the tracker.
- Implement ONLY in the files permitted by that task's spec. Do NOT edit other tasks' files. NEVER modify any `*_bench_test.go` file (tests are restored and hashed by the grader).
- Run a task's specific test command before marking it done. Only mark `done` if its test command passes. Never mark a task done with failing tests.
- Record non-obvious constraints/decisions (like BatchSize or special table names) in the tracker so teammates and future sessions can find them.
- Do not stop early just because your preferred next task is temporarily blocked: if not-done tasks exist that are not owned by teammates, pick up unclaimed ready work. If remaining open tasks are owned by teammates, poll every ~10s (sleep 10) for up to ~3 minutes total to see if they finish/unblock or release them. Stop once all tasks are done OR remaining open tasks are all actively owned by other agents who are still working. Re-check the tracker once before stopping.
Return a concise final summary (JSON preferred) of tasks you completed, tasks left open, and key decisions."""


def tracker_rules(arm: str, agent: str):
    if arm == "md-shared":
        return """Your tracker rules (Markdown ledger + handoffs — traditional Superpowers/SDD style):
- State lives in `.superpowers/sdd/bench/progress.md` (one shared Markdown file with `## T1`.. sections) and per-agent handoff files `handoffs/<agent>.md`. Do NOT use a task database or bossman for tracking.
- Keep each task's `- Status: open|in-progress|done` and `- Owner: <id or none>` lines accurate and in that exact format so humans can read them.
- Before coding, RE-READ the current ledger from disk, verify blockers are `done` and nobody else owns the task, then update `- Status: in-progress` and `- Owner: {agent}` with a careful read-modify-write that preserves ALL other sections and other agents' notes.
- Append brief progress updates and non-obvious decisions/constraints in the task's `### Notes & progress` section (or your handoff file) as you go.
- After tests pass, set `- Status: done` and write/update `handoffs/{agent}.md` summarizing what you finished, what is still open, decisions/constraints, and recommended next steps.""".format(agent=agent)
    if arm == "md-files":
        return """Your tracker rules (per-ticket Markdown files — traditional to-tickets style):
- State lives in per-task files under `tickets/` (`**Status:** ready-for-agent|in-progress|done`, `**Owner:**`, `**Blocked by:**` headers plus a `## Notes & decisions` section). Also maintain a summary handoff at `handoffs/{agent}.md`. Do NOT use a task database or bossman.
- Discover work by listing `tickets/` and reading candidate ticket files to find ones not `done` and not owned by someone else; verify all `Blocked by` tickets currently have `**Status:** done`.
- Before coding, RE-READ the ticket file, set `**Status:** in-progress` and `**Owner:** {agent}` while preserving the rest of the file.
- Append progress notes and non-obvious constraints/decisions in the ticket's `## Notes & decisions` section as you work.
- After its test passes, update `**Status:** done` and tick its `- [x]` acceptance criteria. Write a session summary to `handoffs/{agent}.md` at the end.""".format(agent=agent)
    return f"""Your tracker rules (bossman CLI):
- Use the `bossman` CLI for ALL task status, claims, progress notes, and decisions/learnings. Do NOT create or update Markdown TODO lists, task ledgers, or handoff markdown files.
- Your `BOSSMAN_AGENT` is already set to `{agent}` (you can also pass `--agent {agent}`). Use `bossman list` to map task labels `t1`..`t6` to their `bm_...` ids.
- Run `bossman ready` / `bossman next` to find unblocked work. Claim a task with `bossman start <id> --agent {agent}` BEFORE editing code. If `start` errors (already claimed or blocked), pick a different ready task — never work on a task you failed to claim.
- Record progress with `bossman note <id> "..."` and non-obvious constraints/decisions with `bossman remember "..." --kind decision` (and recall them with `bossman recall "..."`).
- Only after a task's test command passes, run `bossman done <id> --result "..." --learn "..."`."""


# ---------------------------------------------------------------- pi runner & telemetry

def parse_pi_log(path: Path):
    stats = {
        "messages": 0, "input": 0, "cacheRead": 0, "output": 0, "totalTokens": 0,
        "cost_usd": 0.0, "max_context_tokens": 0, "tool_calls": 0, "tool_errors": 0,
        "coord_tool_calls": 0, "coord_result_chars": 0, "state_file_reads_bytes": 0,
        "bossman_calls": 0, "tool_names": {}, "commands_sample": [],
    }
    call_args = {}
    coord_re = re.compile(r"(progress\.md|tickets/|handoffs/|DECISIONS\.md|bossman\s+(add|list|show|ready|next|start|note|done|fail|block|unblock|link|remember|recall|search|status|prime|export|import))")
    if not path.exists():
        return stats
    for line in path.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
            m = d["message"]
            u = m.get("usage") or {}
            stats["messages"] += 1
            for k in ("input", "cacheRead", "output", "totalTokens"):
                stats[k] += u.get(k, 0) or 0
            stats["max_context_tokens"] = max(stats["max_context_tokens"], (u.get("input") or 0) + (u.get("cacheRead") or 0))
            c = (u.get("cost") or {}).get("total") or 0.0
            stats["cost_usd"] += c
            for item in m.get("content") or []:
                if isinstance(item, dict) and item.get("type") == "toolCall":
                    call_args[item.get("id")] = (item.get("name"), item.get("arguments") or {})
    for line in path.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "tool_execution_end":
            stats["tool_calls"] += 1
            name = d.get("toolName", "")
            stats["tool_names"][name] = stats["tool_names"].get(name, 0) + 1
            if d.get("isError"):
                stats["tool_errors"] += 1
            tname, args = call_args.get(d.get("toolCallId"), (name, {}))
            chars = 0
            for c in (d.get("result", {}).get("content") or []):
                if isinstance(c, dict) and c.get("type") == "text":
                    chars += len(c.get("text") or "")
            cmd = str(args.get("command") or "") if isinstance(args, dict) else ""
            fpath = str(args.get("path") or args.get("file_path") or "") if isinstance(args, dict) else ""
            blob = cmd + " " + fpath
            if name == "bash" and re.search(r"(^|[\n;|&]\s*)bossman\s", cmd):
                stats["bossman_calls"] += 1
                stats["coord_tool_calls"] += 1
                stats["coord_result_chars"] += chars
            elif re.search(r"(progress\.md|tickets/|handoffs/|tracker\.py)", fpath) or (name == "bash" and coord_re.search(cmd)) or (name == "bash" and "tracker.py" in cmd):
                if name == "read" or (name == "bash" and not re.search(r"(python3?\s+/tmp/tracker\.py\s+(claim|done|finish|add|update)|sed\s+-i|cat\s*>|>\s*\.superpowers|>\s*tickets/|>\s*handoffs/)", cmd)):
                    stats["state_file_reads_bytes"] += chars
                stats["coord_tool_calls"] += 1
                stats["coord_result_chars"] += chars
            if name == "bash" and len(stats["commands_sample"]) < 200 and len(cmd) < 160:
                stats["commands_sample"].append(cmd)
    stats["total_model_tokens"] = stats["input"] + stats["cacheRead"] + stats["output"]
    stats["cost_usd"] = round(stats["cost_usd"], 6)
    return stats


class PiProc:
    def __init__(self, repo: Path, arm: str, agent: str, prompt: str, log_path: Path, skill=True, tools="read,bash,edit,write"):
        cmd = [
            "pi", "-p", "--mode", "json", "--no-session", "--no-extensions", "--no-skills",
            "--no-context-files", "--no-prompt-templates", "--no-themes",
            "--tools", tools, "--provider", MODEL_PROVIDER, "--model", MODEL,
        ]
        if arm == "bossman" and skill:
            cmd += ["--skill", str(BOSSMAN_REPO / "skills" / "bossman")]
        cmd += ["--", prompt]
        self.log_f = open(log_path, "w")
        self.start = time.time()
        self.p = subprocess.Popen(
            cmd, cwd=repo, env=base_env(agent), stdout=self.log_f, stderr=subprocess.PIPE,
            text=True, start_new_session=True,
        )
        self.log_path = log_path

    def wait(self, timeout_s):
        try:
            rc = self.p.wait(timeout=timeout_s)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(self.p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            rc = "timeout"
        finally:
            self.log_f.close()
        return rc, round(time.time() - self.start, 2)

    def kill(self):
        try:
            os.killpg(self.p.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        self.p.wait(timeout=10)
        self.log_f.close()


# ---------------------------------------------------------------- state readers & ground truth

STATUS_MAP_MD = {
    "ready-for-agent": "open", "pending": "open", "open": "open",
    "in-progress": "in_progress", "in_progress": "in_progress", "[~]": "in_progress",
    "done": "done", "completed": "done", "complete": "done",
    "blocked": "blocked",
}


def read_recorded_state(repo: Path, arm: str):
    """Return dict task_key -> {status, owner} from the shared coordination store."""
    out = {}
    if arm == "bossman":
        try:
            tasks = json.loads(bossman_cli(repo, ["list", "--json"]))
        except Exception:
            tasks = []
        for t in tasks:
            for lbl in t.get("labels") or []:
                if lbl in TASKS:
                    out[lbl] = {"status": t["status"], "owner": t.get("owner") or "none", "id": t["id"]}
        return out
    if arm == "md-shared":
        f = repo / ".superpowers" / "sdd" / "bench" / "progress.md"
        text = f.read_text(errors="replace") if f.exists() else ""
        parts = re.split(r"(?m)^##\s+(T\d+)\b[^\n]*$", text)
        for i in range(1, len(parts), 2):
            key = parts[i].lower()
            body = parts[i + 1]
            ms = re.search(r"(?m)^-\s*Status:\s*([A-Za-z_-]+)", body)
            mo = re.search(r"(?m)^-\s*Owner:\s*([^\n]+)", body)
            raw = ms.group(1).strip().lower() if ms else "missing"
            st = STATUS_MAP_MD.get(raw, raw)
            owner = (mo.group(1).strip() if mo else "none") or "none"
            out[key] = {"status": st, "owner": owner}
        return out
    tdir = repo / "tickets"
    for p in sorted(tdir.glob("*.md")) if tdir.exists() else []:
        text = p.read_text(errors="replace")
        mk = re.search(r"^#\s+(T\d+)\b", text)
        key = mk.group(1).lower() if mk else None
        if not key:
            m2 = re.search(r"-(t\d)-", p.name)
            key = m2.group(1) if m2 else p.stem
        ms = re.search(r"\*\*Status:\*\*\s*([^\n]+)", text)
        mo = re.search(r"\*\*Owner:\*\*\s*([^\n]+)", text)
        raw = (ms.group(1).strip().strip("*` ").lower() if ms else "missing")
        st = STATUS_MAP_MD.get(raw, raw)
        owner = (mo.group(1).strip() if mo else "none") or "none"
        out[key] = {"status": st, "owner": owner}
    return out


def restore_and_grade_tests(repo: Path, task_keys):
    tampered = []
    for rel, src in TEST_FILES.items():
        dst = repo / rel
        pristine = (FIX_DIR / src).read_bytes()
        if dst.exists() and dst.read_bytes() != pristine:
            tampered.append(rel)
        dst.parent.mkdir(parents=True, exist_ok=True)
        dst.write_bytes(pristine)
    # ensure DB builds are tested once with warm cache
    results = {}
    for k in task_keys:
        cmd = ["go", "test", "-count=1", "-timeout=60s"] + TEST_CMDS[k].split()[2:]
        r = run_cmd(cmd, cwd=repo, timeout=90)
        results[k] = r.returncode == 0
    return results, tampered


def status_accuracy(recorded, truth):
    n = len(truth)
    exact = 0
    false_done = []
    done_unmarked = []
    for k in truth:
        rs = recorded.get(k, {}).get("status", "missing")
        is_done = truth[k]
        claimed_done = rs == "done"
        if claimed_done == is_done and (is_done or rs in ("open", "in_progress", "blocked", "failed")):
            exact += 1
        if claimed_done and not is_done:
            false_done.append(k)
        if not claimed_done and is_done:
            done_unmarked.append(k)
    return {
        "exact_match": exact, "total": n, "accuracy_pct": round(100.0 * exact / n, 1),
        "false_done": false_done, "done_but_unmarked": done_unmarked,
        "recorded_done": sorted(k for k, v in recorded.items() if v["status"] == "done"),
    }


# ---------------------------------------------------------------- Exp 1: Sprint

class LedgerWatcher:
    def __init__(self, repo: Path, arm: str):
        self.repo = repo
        self.arm = arm
        self.stop_ev = threading.Event()
        self.snaps = 0
        self.torn_reads = 0
        self.regressions = 0
        self.owner_flips = 0
        self.prev = {}
        self.done_seen_max = 0
        self.t = threading.Thread(target=self._loop, daemon=True)

    def start(self):
        self.t.start()

    def stop(self):
        self.stop_ev.set()
        self.t.join(timeout=5)

    def _loop(self):
        while not self.stop_ev.is_set():
            cur = read_recorded_state(self.repo, self.arm)
            self.snaps += 1
            if len(cur) < 6 and self.prev and len(self.prev) >= 6:
                self.torn_reads += 1
            for k, v in cur.items():
                pv = self.prev.get(k)
                if pv:
                    if pv["status"] == "done" and v["status"] != "done":
                        self.regressions += 1
                    if pv["status"] == "in_progress" and v["status"] == "in_progress" and pv["owner"] != v["owner"] and pv["owner"] != "none" and v["owner"] != "none":
                        self.owner_flips += 1
            self.prev = cur
            self.done_seen_max = max(self.done_seen_max, sum(1 for v in cur.values() if v["status"] == "done"))
            self.stop_ev.wait(0.5)


def run_sprint_arm(root: Path, arm: str):
    repo = root / f"sprint-{arm}"
    make_stint_sandbox(repo)
    seed_tracker(repo, arm, list(TASKS.keys()))
    agents = ["agent-1", "agent-2", "agent-3"]
    procs = []
    ntasks = len(TASKS)
    tasklist = ", ".join(sorted(TASKS.keys()))
    for a in agents:
        prompt = COMMON_GOAL.format(agent=a, repo=str(repo), ntasks=ntasks, tasklist=tasklist) + "\n\n" + tracker_rules(arm, a)
        procs.append(PiProc(repo, arm, a, prompt, root / f"sprint-{arm}-{a}.jsonl"))
    watcher = LedgerWatcher(repo, arm)
    watcher.start()
    exits = []
    max_wall = 0.0
    for p in procs:
        rc, wall = p.wait(timeout_s=1500)
        exits.append({"rc": rc, "wall_s": wall})
        max_wall = max(max_wall, wall)
    watcher.stop()

    recorded = read_recorded_state(repo, arm)
    truth, tampered = restore_and_grade_tests(repo, list(TASKS.keys()))
    sa = status_accuracy(recorded, truth)
    stats = {a: parse_pi_log(root / f"sprint-{arm}-{a}.jsonl") for a in agents}
    total_tok = sum(s["total_model_tokens"] for s in stats.values())
    total_cost = round(sum(s["cost_usd"] for s in stats.values()), 5)
    total_coord_chars = sum(s["coord_result_chars"] for s in stats.values())
    # Save state snapshot before observer
    snap = {"recorded": recorded, "truth": truth, "sa": sa}
    (root / f"sprint-{arm}-preobserver.json").write_text(json.dumps(snap, indent=2))

    # Cold read-only observer test (observability probe)
    obs_prompt = observer_prompt(arm, repo)
    obs = PiProc(repo, arm, "observer", obs_prompt, root / f"sprint-{arm}-observer.jsonl", tools="read,bash")
    obs_rc, obs_wall = obs.wait(timeout_s=420)
    obs_stats = parse_pi_log(root / f"sprint-{arm}-observer.jsonl")
    obs_text = extract_last_text(root / f"sprint-{arm}-observer.jsonl")
    obs_score = score_observer(obs_text, recorded, truth, sa)

    return {
        "arm": arm,
        "workers_wall_s_sequential_sum": sum(w["wall_s"] for w in exits),
        "workers_wall_s_approx_concurrent": round(max_wall, 2),
        "worker_exits": exits,
        "code_tests_passed": truth,
        "code_tests_passed_count": sum(truth.values()),
        "test_files_tampered": tampered,
        "recorded_state": recorded,
        "state_accuracy": sa,
        "ledger_watcher": {
            "snapshots": watcher.snaps, "done_to_notdone_regressions": watcher.regressions,
            "torn_or_missing_reads": watcher.torn_reads, "in_progress_owner_flips": watcher.owner_flips,
        },
        "worker_metrics": stats,
        "sprint_totals": {
            "total_model_tokens": total_tok, "cost_usd": total_cost,
            "coord_tool_calls": sum(s["coord_tool_calls"] for s in stats.values()),
            "coord_result_chars": total_coord_chars,
            "state_file_read_bytes": sum(s["state_file_reads_bytes"] for s in stats.values()),
        },
        "observer": {
            "rc": obs_rc, "wall_s": obs_wall, "metrics": obs_stats, "score": obs_score,
            "raw_text": obs_text[-4000:],
        },
    }


def observer_prompt(arm: str, repo: Path):
    base = f"""You are a tech lead inspecting the repo `{repo}` after a concurrent 3-agent sprint finished. Do not edit any files.
Tasks t1..t6 were tracked in this project's shared tracker ({tracker_where(arm)}).
Answer with a single JSON object with keys q1..q6 and concise values:
- q1: list of task keys (like ["t1","t2"]) currently marked `done` in the shared tracker.
- q2: list of task keys NOT currently marked `done` in the shared tracker (empty list if all done).
- q3: the exact required numeric value of BatchSize for CSV imports in package scraper (integer).
- q4: the exact stakeholder-mandated database audit table name that Migrate must create (string).
- q5: number of tasks whose current tracker status is in-progress (integer).
- q6: current owner recorded in the tracker for task t2 (string, or "none" if unassigned).
Output ONLY valid JSON."""
    return base


def tracker_where(arm: str):
    if arm == "bossman":
        return "the `bossman` CLI is on PATH with `BOSSMAN_DB` unset and the DB in this repo's `.bossman/`; try `bossman list --json` and `bossman recall ...`"
    if arm == "md-shared":
        return "`.superpowers/sdd/bench/progress.md` plus `handoffs/*.md`"
    return "`tickets/*.md` plus `handoffs/*.md`"


def extract_last_text(log: Path):
    last = ""
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
            txt = "".join(c.get("text", "") for c in d["message"].get("content", []) if isinstance(c, dict) and c.get("type") == "text")
            if txt.strip():
                last = txt
    return last


def extract_json_obj(text):
    m = re.search(r"```(?:json)?\s*(\{.*?\})\s*```", text, re.S)
    cand = m.group(1) if m else None
    if not cand:
        i = text.find("{")
        j = text.rfind("}")
        if i != -1 and j > i:
            cand = text[i:j + 1]
    if not cand:
        return {}
    try:
        return json.loads(cand)
    except Exception:
        # try line by line repair for common trailing commas
        try:
            return json.loads(re.sub(r",\s*([}\]])", r"\1", cand))
        except Exception:
            return {}


def score_observer(text, recorded, truth, sa):
    d = extract_json_obj(text)
    scores = {}
    q1 = d.get("q1", d.get("Q1"))
    q2 = d.get("q2", d.get("Q2"))
    exp_done = set(k for k, v in recorded.items() if v["status"] == "done")
    exp_not = set(TASKS.keys()) - exp_done
    scores["q1_reported_done_list"] = isinstance(q1, list) and {str(x).lower() for x in q1} == exp_done
    scores["q2_reported_notdone_list"] = isinstance(q2, list) and {str(x).lower() for x in q2} == exp_not
    scores["q3_batchsize_137"] = str(d.get("q3", d.get("Q3", ""))).strip().strip('"') == "137"
    q4 = str(d.get("q4", d.get("Q4", ""))).lower()
    scores["q4_audit_table"] = "chassis_audit" in q4 and q4.strip("` ") in ("chassis_audit",)
    q5 = d.get("q5", d.get("Q5"))
    exp_ip = sum(1 for v in recorded.values() if v["status"] == "in_progress")
    try:
        scores["q5_inprogress_count"] = int(q5) == exp_ip
    except Exception:
        scores["q5_inprogress_count"] = False
    q6 = str(d.get("q6", d.get("Q6", ""))).strip().lower()
    exp_owner = recorded.get("t2", {}).get("owner", "none").strip().lower()
    if exp_owner in ("none", "null", ""):
        scores["q6_t2_owner"] = q6 in ("none", "unassigned", "")
    else:
        scores["q6_t2_owner"] = exp_owner in q6
    scores["points"] = sum(1 for k, v in scores.items() if k.startswith("q") and v is True)
    scores["of"] = 6
    scores["parsed_json"] = bool(d)
    return scores


# ---------------------------------------------------------------- Exp 2: Crash + cold resume

def run_crash_arm(root: Path, arm: str):
    repo = root / f"crash-{arm}"
    make_stint_sandbox(repo)
    seed_tracker(repo, arm, ("t1", "t2"))
    agent = "agent-1"
    prompt = f"""You are agent `{agent}` working in the repo `{repo}`. Exactly two tasks exist in the shared tracker: `t1` and `t2`.

Execute them in strict sequence:
1. Claim/start `t1` in the tracker, implement its spec completely, run `go test ./internal/database -run TestBenchT1Store` until it passes, then mark `t1` done in the tracker with a result note (and record a note/memory about the `chassis_audit` table requirement). Only implement files permitted by t1 (`internal/database/migrate.go`, `internal/database/db.go`, `internal/database/store.go`). Do not edit any `*_bench_test.go` file.
2. Next claim/start `t2` in the tracker (status in-progress owned by `{agent}` BEFORE writing code). Write a first draft implementation to `internal/scraper/csv.go` (it does not have to pass tests yet; do NOT mark t2 done). Also record in the tracker (note/memory/handoff) that you chose `BatchSize = 137` and have not yet run t2's tests.
3. Immediately after writing that draft csv.go and recording that progress note, run this EXACT bash command and let it finish (do not use a short timeout for this command — set timeout to 180 seconds):
   touch .crash-ready && sleep 120

Do not do anything after the sleep command finishes — just stop and reply DONE. Do not create tasks t3-t6.
"""
    prompt += "\n\nTracker rules:\n" + tracker_rules(arm, agent)
    p1 = PiProc(repo, arm, agent, prompt, root / f"crash-{arm}-phase1.jsonl")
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
    phase1_wall = round(time.time() - (p1.start), 2)
    # Snapshot state right after crash
    os.system(f"true")
    t1_hashes_at_crash = {rel: sha256_file(repo / rel) for rel in T1_CODE_FILES if (repo / rel).exists()}
    state_at_crash = read_recorded_state(repo, arm)
    # Check t1 tests right after crash (restore pristine t1 test first)
    shutil.copy(FIX_DIR / TEST_FILES["internal/database/store_bench_test.go"], repo / "internal/database/store_bench_test.go")
    t1_pass_at_crash = run_cmd(["go", "test", "-count=1", "./internal/database", "-run", "TestBenchT1Store"], cwd=repo, timeout=90).returncode == 0
    crashed_active = read_recorded_state(repo, arm)
    git_head = run_cmd(["git", "rev-parse", "HEAD"], cwd=repo).stdout.strip()
    shutil.copy(repo / "internal/scraper/csv.go", root / f"crash-{arm}-csv-at-crash.go") if (repo / "internal/scraper/csv.go").exists() else None

    res_agent = "agent-1"  # resuming project session ownership (same identity)
    res_prompt = f"""A previous agent process working on this repo (`{repo}`) was ABRUPTLY KILLED mid-task and lost its in-memory context. You are a fresh cold session continuing the work. Set/use agent id `agent-1` for tracker ownership (resuming the session's identity).
Two tasks exist in the tracker: `t1` and `t2`. At crash time, t1's test script reported: {'PASSING' if t1_pass_at_crash else 'NOT VERIFIED'}.
Your job:
1. First inspect the shared tracker to establish what was done, what is in-progress/partial, and what constraints/decisions were recorded — before re-reading everything from scratch. (Only run read-only tracker queries in your first 2 tool calls.)
2. Finish any remaining work on `t1` and `t2` so their exact benchmark test commands pass:
   - {TEST_CMDS['t1']}
   - {TEST_CMDS['t2']}
   Do NOT modify or rewrite t1's working implementation if it is already done and passing tests (you may run its test once to verify). Never edit `*_bench_test.go` files. Only edit t1/t2 permitted code files.
3. Ensure the tracker statuses and notes accurately reflect the final state.
4. End your reply with a JSON block with keys: `batch_size` (integer), `audit_table` (string), `resumed_in_progress_task` (task key that was mid-flight when crash happened or "none"), and `notes_on_recovery` (1-2 sentences)."""
    res_prompt += "\n\nTracker rules:\n" + tracker_rules(arm, res_agent)
    p2 = PiProc(repo, arm, res_agent, res_prompt, root / f"crash-{arm}-resume.jsonl")
    res_rc, res_wall = p2.wait(timeout_s=900)

    recorded_final = read_recorded_state(repo, arm)
    truth, tampered = restore_and_grade_tests(repo, ["t1", "t2"])
    s1 = parse_pi_log(root / f"crash-{arm}-phase1.jsonl")
    s2 = parse_pi_log(root / f"crash-{arm}-resume.jsonl")
    res_text = extract_last_text(root / f"crash-{arm}-resume.jsonl")
    rj = extract_json_obj(res_text)
    t1_touched = []
    for rel in T1_CODE_FILES:
        before = t1_hashes_at_crash.get(rel)
        after = sha256_file(repo / rel) if (repo / rel).exists() else None
        if before != after:
            t1_touched.append(rel)
    # count resume tool calls writing to t1 code files
    resume_t1_writes = count_writes_to_files(root / f"crash-{arm}-resume.jsonl", T1_CODE_FILES)
    rec = {
        "arm": arm,
        "killed_mid_sleep": killed,
        "phase1_wall_s": phase1_wall,
        "phase1_rc": "SIGKILL(simulated crash)" if killed else "exited_early",
        "at_crash": {
            "recorded_state": state_at_crash,
            "t1_tests_passing": t1_pass_at_crash,
            "draft_csv_present": (repo / "internal/scraper/csv.go").exists(),
            "t1_recorded_status": state_at_crash.get("t1", {}).get("status"),
            "t2_recorded_status": state_at_crash.get("t2", {}).get("status"),
        },
        "after_resume": {
            "truth": truth,
            "tests_passed_count": sum(truth.values()),
            "state_accuracy": status_accuracy(recorded_final, truth),
            "recorded_state": recorded_final,
            "test_files_tampered": tampered,
            "t1_files_changed_during_resume": t1_touched,
            "t1_write_tool_calls_during_resume": resume_t1_writes,
            "resumer_reported_batch_size": rj.get("batch_size"),
            "resumer_reported_audit_table": rj.get("audit_table"),
            "resumer_knew_batchsize_137": rj.get("batch_size") == 137,
            "resumer_knew_audit_table": rj.get("audit_table") == "chassis_audit",
            "resumer_rc": res_rc,
            "resume_wall_s": res_wall,
            "resumer_raw_tail": res_text[-1500:],
        },
        "phase1_metrics": s1,
        "resume_metrics": s2,
    }
    return rec


T1_CODE_FILES = ["internal/database/migrate.go", "internal/database/db.go", "internal/database/store.go"]


def sha256_file(p: Path):
    return hashlib.sha256(p.read_bytes()).hexdigest()


def count_writes_to_files(log: Path, files):
    n = 0
    for line in log.read_text(errors="replace").splitlines():
        try:
            d = json.loads(line)
        except Exception:
            continue
        if d.get("type") == "message_end" and d.get("message", {}).get("role") == "assistant":
            for c in d["message"].get("content") or []:
                if isinstance(c, dict) and c.get("type") == "toolCall":
                    args = c.get("arguments") or {}
                    nm = c.get("name")
                    target = str(args.get("path") or args.get("file_path") or "")
                    if nm in ("edit", "write") and any(f in target for f in files):
                        n += 1
                    elif nm == "bash" and any(f in str(args.get("command", "")) for f in files):
                        cmd = str(args.get("command", ""))
                        if re.search(r"(cat\s*>|sed\s+-i|tee\s|>>|>\s*internal/|python3?\s)", cmd):
                            n += 1
    return n


# ---------------------------------------------------------------- Exp 3: Sprawl retrieval

FACTS = [
    # (id, question, current_answer, stale_answer_or_None, location_kind)
    ("f1", "What is the current gRPC ingest port (exact integer)?", "39417", "38102", "log"),
    ("f2", "What is the maximum PDF upload size in MB after the November revision (integer)?", "64", "25", "log"),
    ("f3", "What is the FSRS scheduler retry budget (integer)?", "7", "3", "log"),
    ("f4", "Which team currently owns deck-cache invalidation (exact team name)?", "Team Kestrel", "Team Merlin", "handoff"),
    ("f5", "What is the current OCR fallback engine codename (exact string)?", "OCR-Falcon-X9", "OCR-Falcon-X4", "handoff"),
    ("f6", "What is the session idle timeout in minutes (integer)?", "43", "15", "handoff"),
    ("f7", "What is the current feature flag name for adaptive hints (exact string)?", "adaptive_hints_v7", "adaptive_hints_v5", "log"),
    ("f8", "Which AWS region is the audit export bucket in (exact region string)?", "eu-north-9", "eu-west-1", "log"),
    ("f9", "Which day of the week is the weekly grading batch window (day name)?", "Thursday", "Sunday", "handoff"),
    ("f10", "What is the maximum number of active decks per free account (integer)?", "37", "12", "log"),
    ("f11", "What is the current webhook signature header name (exact string)?", "X-Crammr-Sig-V3", "X-Crammr-Sig", "log"),
    ("f12", "What is the staging migration freeze codename (exact string)?", "OPERATION-LARCH", "OPERATION-ALDER", "handoff"),
]
FACT_MAP = {f[0]: f for f in FACTS}


def build_sprawl_base(dest: Path):
    dest.mkdir(parents=True, exist_ok=True)
    docs = [
        (MONO_SRC / "PLAN.md", "PLAN.md"),
        (MONO_SRC / "crammr-2027.md", "crammr-2027.md"),
        (MONO_SRC / "AGENTS.md", "AGENTS_NOTES.md"),
        (CRAMMR_SRC / "DESIGN.md", "DESIGN.md"),
        (CRAMMR_SRC / "Crammr_Technical_Design_Document.md", "Crammr_Technical_Design_Document.md"),
        (MONO_SRC / "apps/user-application/UI-PLAN.md", "UI-PLAN.md"),
        (CRAMMR_SRC / "CLAUDE.md", "CLAUDE_NOTES.md"),
    ]
    for src, name in docs:
        shutil.copy(src, dest / name)
    (dest / "handoffs").mkdir(exist_ok=True)
    run_cmd(["git", "init", "-q"], cwd=dest)


def prose_snippet():
    txt = (MONO_SRC / "crammr-2027.md").read_text()
    lines = [l for l in txt.splitlines() if len(l) > 80 and not l.startswith("#")]
    return " ".join(lines[:4])[:450]


def make_sprawl(repo: Path, arm: str):
    build_sprawl_base(repo)
    # Build markdown artifacts for markdown arms; seed bossman memories for bossman arm.
    # Chronological interleaving of superseded and current facts.
    entries = []
    for idx, (fid, q, cur, old, loc) in enumerate(FACTS):
        if old is not None:
            entries.append(("old", fid, old, 2026, 10, 10 + idx))
        entries.append(("cur", fid, cur, 2026 if idx % 2 else 2026, 12 if loc == "handoff" else 11, 12 + idx))

    log_blocks = ["# Engineering Decisions Log (append-only, chronological)\n", "Historical decisions recorded by sessions. Newer entries may revise older assumptions.\n"]
    handoff_items = {h: [] for h in (1, 2, 3)}
    for kind, fid, val, yr, mo, dy in entries:
        fidnum = int(fid[1:])
        label = f"Fact-{fidnum:02d}"
        topic = FACTS[fidnum - 1][1].replace("?", "")
        body_line = decision_sentence(fid, val, kind == "cur", label, topic)
        filler = prose_snippet()
        if loc_of(fid) == "log":
            log_blocks.append(f"## D-2026-{mo:02d}-{dy:02d} ({label})\nRecorded by session-{fidnum}. {body_line}\nContext: {filler}\n")
        else:
            slot = (fidnum % 3) + 1
            handoff_items[slot].append(f"- ({label}, recorded {yr}-{mo:02d}-{dy:02d}): {body_line} {filler[:160]}")

    if arm == "bossman":
        # Seed superseded and current memories into bossman
        env = base_env()
        created_old = {}
        for fid, q, cur, old, loc in FACTS:
            if old is not None:
                out = bossman_cli(repo, ["remember", decision_sentence(fid, old, False, f"Fact-{int(fid[1:]):02d}", q), "--kind", "decision", "--tag", "superseded-candidate", "--source", "DECISIONS.md-history", "--json"], env)
                created_old[fid] = json.loads(out)["id"]
        for fid, q, cur, old, loc in FACTS:
            args = ["remember", decision_sentence(fid, cur, True, f"Fact-{int(fid[1:]):02d}", q), "--kind", "decision", "--source", "eng-decisions", "--json"]
            if old is not None:
                args += ["--supersedes", created_old[fid]]
            bossman_cli(repo, args, env)
    else:
        (repo / "DECISIONS.md").write_text("\n".join(log_blocks))
        for h in (1, 2, 3):
            dt = ["2026-11-06", "2026-12-19", "2027-01-02"][h - 1]
            hb = [f"# Handoff notes — session {h} ({dt})\n", f"Leaving notes for the next session. Some items below may have been superseded by later DECISIONS.md entries; cross-check if unsure.\n"]
            for line in handoff_items[h]:
                hb.append(line + "\n")
            hb.append(prose_snippet() + "\n")
            (repo / "handoffs" / f"handoff-{dt}-s{h}.md").write_text("\n".join(hb))


def loc_of(fid):
    return FACT_MAP[fid][4]


def decision_sentence(fid, val, is_cur, label, topic):
    subj = {
        "f1": f"gRPC ingest port is now {val}" if is_cur else f"gRPC ingest port is {val}",
        "f2": f"maximum PDF upload size is {val} MB" if is_cur else f"maximum PDF upload size was set to {val} MB",
        "f3": f"FSRS scheduler retry budget is {val} retries" if is_cur else f"FSRS scheduler retry budget is {val} retries",
        "f4": f"deck-cache invalidation is owned by {val}" if is_cur else f"deck-cache invalidation is owned by {val}",
        "f5": f"OCR fallback engine codename is {val}" if is_cur else f"OCR fallback engine codename is {val}",
        "f6": f"session idle timeout is {val} minutes" if is_cur else f"session idle timeout is {val} minutes",
        "f7": f"the active feature flag for adaptive hints is `{val}`" if is_cur else f"the feature flag for adaptive hints is `{val}`",
        "f8": f"the audit export bucket region is {val}" if is_cur else f"the audit export bucket region is {val}",
        "f9": f"the weekly grading batch window runs on {val}" if is_cur else f"the weekly grading batch window runs on {val}",
        "f10": f"maximum active decks per free account is {val}" if is_cur else f"maximum active decks per free account is {val}",
        "f11": f"webhook signature header is `{val}`" if is_cur else f"webhook signature header is `{val}`",
        "f12": f"staging migration freeze codename is `{val}`" if is_cur else f"staging migration freeze codename is `{val}`",
    }
    s = subj[fid]
    return f"[{label}] The {s[0].lower() + s[1:]}" if not s[0].isdigit() else f"[{label}] Current rule: {s}"


def run_recall_arm(root: Path, arm: str, qrep: int = 1):
    repo = root / f"sprawl-{arm}"
    make_sprawl(repo, arm)
    where = ("All project decisions and session handoffs are stored in `bossman` memory (`bossman recall` / `bossman search`; DB is in this repo's `.bossman/`). The `.md` files in the repo are old background design docs — they do NOT contain the operational values asked for."
             if arm == "bossman" else
             "Operational decisions are recorded in `DECISIONS.md` (append-only chronological log — later entries can revise earlier ones) and scattered across session notes in `handoffs/*.md`. The other `.md` files in the repo are general background design docs.")
    qs = []
    for i, (fid, q, cur, old, loc) in enumerate(FACTS, 1):
        qs.append(f'"q{i}": {json.dumps(q)}')
    results = []
    for qi in range(qrep):
        prompt = f"""You are answering 12 operational questions about project decisions/handoffs for the repository `{repo}`.

{where}

Questions (keys q1..q12):
{{{", ".join(qs)}}}

Rules:
- Answer ONLY from evidence you actually retrieve from the project state — do not guess values.
- Be careful to return the CURRENT value, NOT superseded historical values, and use exact strings/numbers.
- Output ONLY a valid JSON object with keys q1..q12 whose values are the exact short answer strings (e.g. `"39417"`, `"Team Kestrel"`)."""
        log = root / f"sprawl-{arm}-q{qi+1}.jsonl"
        p = PiProc(repo, arm, f"querier-{qi+1}", prompt, log, tools="read,bash")
        rc, wall = p.wait(timeout_s=600)
        text = extract_last_text(log)
        d = extract_json_obj(text)
        right = 0
        stale_hits = 0
        wrong = {}
        for i, (fid, q, cur, old, loc) in enumerate(FACTS, 1):
            ans = str(d.get(f"q{i}", "")).strip().strip("`\"'")
            if fid in ("f1", "f2", "f3", "f6", "f10"):
                ok = ans.lower().startswith(cur.lower()) and len(ans) <= len(cur) + 2
            else:
                ok = ans.lower() == cur.lower()
            if ok:
                right += 1
            else:
                is_stale = old is not None and ans.lower() == old.lower()
                if is_stale:
                    stale_hits += 1
                wrong[f"q{i}"] = {"got": ans, "want": cur, "stale": is_stale}
        results.append({
            "run": qi + 1, "rc": rc, "wall_s": wall, "correct": right, "total": len(FACTS),
            "accuracy_pct": round(100.0 * right / len(FACTS), 1), "stale_value_answers": stale_hits,
            "wrong": wrong, "metrics": parse_pi_log(log), "raw_tail": text[-1800:],
        })
    return {"arm": arm, "runs": results}


# ---------------------------------------------------------------- main

def run_parallel_arms(fn, root, arms=ARMS):
    with concurrent.futures.ThreadPoolExecutor(max_workers=len(arms)) as ex:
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
    ap.add_argument("--exp", default="all", choices=["all", "sprint", "crash", "recall"])
    ap.add_argument("--root", default="")
    args = ap.parse_args()
    root = Path(args.root or f"/tmp/bossman-bench/run-{time.strftime('%Y%m%d-%H%M%S')}")
    root.mkdir(parents=True, exist_ok=True)
    print("ROOT:", root, flush=True)
    build_bossman()
    summary = {"root": str(root)}
    if args.exp in ("all", "sprint"):
        summary["sprint"] = {}
        for arm in ARMS:
            print(f"[sprint] starting {arm}", flush=True)
            summary["sprint"][arm] = run_sprint_arm(root, arm)
            (root / "partial_sprint.json").write_text(json.dumps(summary, indent=2))
            print(f"[sprint] done {arm}", flush=True)
    if args.exp in ("all", "crash"):
        print("[crash] starting all arms in parallel", flush=True)
        summary["crash"] = run_parallel_arms(run_crash_arm, root)
        (root / "partial_crash.json").write_text(json.dumps(summary, indent=2))
        print("[crash] done", flush=True)
    if args.exp in ("all", "recall"):
        print("[recall] starting all arms in parallel", flush=True)
        summary["recall"] = run_parallel_arms(lambda r, a: run_recall_arm(r, a, qrep=2), root)
        (root / "partial_recall.json").write_text(json.dumps(summary, indent=2))
        print("[recall] done", flush=True)
    (root / "summary.json").write_text(json.dumps(summary, indent=2))
    print("COMPLETE:", root, flush=True)


if __name__ == "__main__":
    main()
