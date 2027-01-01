# Hook instrumentation & verified completion benchmark

Compares three ways of running **one DeepSeek V4.1 Flash agent** through 4 tasks (`t1`–`t4`
on `stint`, `t4` blocked by `t1`/`t2`) with **neutral prompts that do NOT nag about closing
tasks** (`N=3` per arm):
- **`md-tickets`**: per-ticket `tickets/*.md` files with `**Status:**`/`**Owner:**`, updated by the model via bash/edit.
- **`bossman-bare`**: current bossman CLI + a minimal command-only skill (lists command syntax, includes `done --verify`), **no hooks driven**.
- **`bossman-hooks`**: **identical minimal skill and identical prompt** to `bossman-bare`, plus external hook execution using Claude Code's documented JSON protocol: harness invokes the real `bossman hook post-tool` binary on each tool completion and `bossman hook stop` binary on model stop (re-running the agent on `{"decision":"block"}` with the hook `reason` as feedback, up to Claude Code's cap semantics). Both bossman arms used the same binary commit so schema/CLI behavior was identical.

Grading restores pristine Go tests before scoring; no LLM judge. Hook simulator note: because
headless benchmark processes were `pi -p` (which does not run `.claude/settings.json` hooks),
the harness translated `pi`'s tool events into Claude Code `PostToolUse`/`Stop` JSON payloads
and executed the exact `bossman hook ...` entrypoints (`init` installs real `.claude/settings.json`
hooks for Claude Code itself). Unit tests cover direct hook JSON contracts and settings merges.

## Results

| Metric (per run, median of 3) | `md-tickets` | `bossman-bare` | `bossman-hooks` |
|---|---|---|---|
| Final tests passing (of 4) | 4, 4, 4 | 4, 4, 4 | 4, 4, 4 |
| False `done` claims / dangling `in_progress` | 0 / none (all runs) | 0 / none (all runs) | 0 / none (all runs) |
| Tracker status accuracy vs tests | 100% all runs | 100% all runs | 100% all runs |
| **Stop close-guard blocks triggered** | n/a | n/a | **0, 0, 0** (natural close rate already 100%) |
| **Tasks closed with `done --verify` (`verified=true`)** | 0 (no CLI) | **4, 4, 4** (median 4/4) | 4, 1, 4 (median 4/4) |
| **Structured per-task touched-file records** | **0** (no file field in tickets) | **0** | **5, 5, 4 rows** — **0 cross-task misattributions after fix** |
| Agent wall time (median sum, s) | 23.7s (21.5–26.3s) | 80.3s (59.2–91.9s) | 71.7s (55.1–74.4s) |
| Agent model tokens (median, range) | **37.1k** (27.6k–42.1k) | 173.9k (158.6k–202.1k) | 149.5k (119.5k–192.4k) |
| Agent non-cached input tokens (median) | 9.0k | 18.2k | 14.7k |
| Agent turns (median) | 5 | 12 | 11 |
| Agent cost USD (median) | $0.0031 | $0.0098 | $0.0077 |
| Cold observer: status & pass-set accuracy | 3/3 runs (both checks) | 3/3 runs | 3/3 runs |
| Cold observer: t1 touched files from tracker | 2/3 `[]`, 1 guessed 3 files | `[]` all 3 (tracker has none) | **3/3 exact recorded file list** |
| Cold observer median tokens / calls | 18.7k / 5 | 19.6k / 6 | 21.3k / 6 |

## What this actually proves (and what it doesn't)

1. **Prompt politeness is not where DeepSeek fails — at least on small solo tasks.** Even
   with a minimal command-only skill and no close-out nagging, DeepSeek V4.1 Flash closed all
   4 tasks with passing tests on all 6 bossman runs and all 3 markdown runs. So the Stop
   close-guard's block path **never fired in live runs** — its value here is insurance for
   crashes/context-compaction/weaker models, verified by unit tests (blocks open claims twice,
   records `hook:stop-block` notes, respects per-task cap and missing-DB fail-open), not by
   observed write-back gains on DeepSeek. We deliberately do NOT claim hook blocks improved
   write-back on this test.

2. **Verified completion (`done --verify`) has real voluntary pull.** Merely exposing the flag
   in a minimal command list made agents run tests *through* `done --verify` on 4/4 tasks in
   both `bossman-bare` (3/3 runs, 12/12 tasks) and 2/3 `bossman-hooks` runs — producing a
   machine-checked `verified=true` bit and test output tail in the task's event log that
   markdown ticket statuses cannot carry. Unit tests + smoke runs verify failing verify
   commands exit non-zero, keep the task `in_progress`, and record the failure output.

3. **Automatic file telemetry works with zero model tokens — after fixing an attribution bug
   caught by this benchmark.** First pilot run showed naive "latest `in_progress` task"
   attribution dumping `t1`+`t2` files onto `t3` (identical wrong 5-file bundle on all 3 pilot
   runs). Fixed to **per-file spec-path matching** (file must be mentioned in a task's spec/body,
   or pool must contain exactly one active task — otherwise left unattributed rather than
   misassigned) and batch `show <id1> <id2>...` (also cut bossman `show` round-trips from
   4–5 per run and dropped `bossman-bare` median tokens from 233k in pilot to 174k in re-run).
   In re-run, hook file records matched the right tasks cleanly (`t1` -> store/migrate/db.go,
   `t2` -> `csv.go`, `t3` -> `year.go`, `t4` -> `import.go`), and a cold observer got exact
   recorded `t1` files on **3/3 runs** from tracker queries vs **`[]` on 5/6 non-hook runs**
   (tracker simply had no per-task file lineage). Zero model tokens were spent logging files.

4. **Markdown still wins on tiny single-agent task lists.** On one agent doing 4 small
   independent-ish tasks start to finish, `md-tickets` took ~24s median and ~37k tokens vs
   ~60–90s and ~120–200k tokens for bossman. CLI round trips per task (`list`/`start`/`done`)
   are pure overhead when one model owns everything and nothing crashes. Bossman only earns
   that overhead when **multiple concurrent agents** (atomic claims) or **hook-instrumented,
   verified, cross-session state** is actually being used.

Raw aggregates: `results/hooks_bench.json` (harness: `hooks_bench.py`).
