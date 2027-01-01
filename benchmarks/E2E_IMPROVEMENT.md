# End-to-end improvement benchmark: MVP `655969b` vs latest `bfc1905`

Compares the original post-pivot MVP build (`655969b`, schema v2 unweighted FTS, old 115-line
skill, no `start --force`/`release`, verbose list/note/done outputs) against the current build
(`bfc1905` plus earlier P0 commit `1e91bf7` — note `HEAD` at run time was `bfc1905`, which
includes P0 `1e91bf7` + P1 `bfc1905`) with **each build's own bundled skill and binary on PATH**.

Model: **DeepSeek V4.1 Flash** via headless `pi -p` (`read,bash,edit,write` tools only).
Repetitions: **N=3** independent sprints (3 concurrent workers each = 18 worker runs + 6
observers), and **N=4** isolated crash/resume trials (run separately after discovering a
cross-binary contamination in the first crash run — see §3). Scoring uses pristine Go tests
restored before grading and exact tracker/SQLite state inspection; no LLM judge.

## 1. Parallel sprint (3 workers, 6 tasks with dependencies on `stint`)

| Metric | `orig` (`655969b`) | `latest` (`bfc1905`) |
|---|---|---|
| Code tests passing (per run) | 6, 6, 6 (median 6/6) | 6, 6, 6 (median 6/6) |
| Tracker status accuracy vs tests | 100% on all runs | 100% on all runs |
| Dangling `in_progress` claims at exit | none in 3/3 runs | none in 3/3 runs |
| `learning` memories stored (`--learn`) | **1, 5, 3** (median **3**, spread 1–5) | **6, 6, 6** (median **6**, zero spread) |
| Sprint wall time (median, range) | **181.8s** (85.1–251.7s, spread 166.6s) | **110.8s** (81.6–121.9s, spread 40.3s) |
| Sprint model tokens (median, range, incl. cache) | 994k (871k–1.67M) | 897k (769k–2.00M) |
| Sprint non-cached input tokens (median) | 82.5k | 81.8k |
| Sprint cost USD (median) | $0.0260 | $0.0291 |
| `sleep` commands per sprint (sum over 3 workers) | 6, 6, 10 | 4, 7, 6 |
| Cold observer status score (of 6) | 6, 6, 6 | 6, 6, 6 |
| Cold observer median tokens / wall | 13.2k / 6.6s | 22.0k / 8.4s |

**Interpretation (honest):**
- **Knowledge capture doubled and became deterministic**: every task closed via `done` also
  wrote its `learning` memory on latest (6/6 in all 3 runs vs median 3/6, as low as 1/6 on orig).
  This directly comes from putting `--learn` inline in the lean skill's completion template.
- **Tail latency / predictability improved**: latest sprints finished within a tight
  81.6–121.9s band, whereas orig hit a 251.7s runaway polling tail (median 39% lower, max 52%
  lower). Token and cost totals overlap across N=3 — **we do not claim a proven sprint token
  reduction at this sample size** (one latest run had a worker looping `sleep 10 && bossman list --all`).
- **Observer accuracy saturated (6/6 on both)** on a small finished board. Latest observers
  spent more exploratory turns (up to 7 calls, running `bossman --help` and `grep` for
  `BatchSize`/`chassis_audit`) — both builds' observers hunted for those two specific
  constants because the prompt did not tell them memories live in `bossman recall`.

## 2. Crash (`SIGKILL`) + replacement-identity resume — clean isolated runs (N=4 per build)

Each trial: `agent-1` completes `t1` (tests pass), claims `t2` (`in_progress`, 30m lease),
writes a draft and progress note, then harness sends real `SIGKILL` to the process group on a
marker file. A fresh cold `pi` process as **new identity `replacement-agent`** must take over
`t2` and finish with both test suites passing. For this re-run, binaries, skills, and sandboxes
were placed in **unrelated private random temp directories** so no arm could discover another
arm's binary in a parent directory. Prompts did not mention `sqlite3` edits.

| Metric | `orig` (`655969b`) | `latest` (`bfc1905`) | Change (medians) |
|---|---|---|---|
| t1 tests passing & recorded `done` at kill | yes, 4/4 trials | yes, 4/4 trials | — |
| Final tests passing (of t1+t2) | 2, 2, 2, 2 | 2, 2, 2, 2 | tied (100%) |
| Final t2 status / owner / accuracy | done / `replacement-agent`, 100% | done / `replacement-agent`, 100% | tied final state |
| **Resume wall time median (range)** | **95.4s (73.9–154.0s)** | **36.4s (27.2–57.1s)** | **−62% wall time (2.6× faster)** |
| **Resume model tokens median (range)** | **631k (266k–883k)** | **81k (73k–170k)** | **−87% tokens** |
| Resume non-cached input tokens median | 62.3k | 11.8k | −81% non-cached input |
| Resume LLM turns / tool calls (median) | 18 / 25.5 | 9 / 15 | −50% turns |
| Resume cost USD (median) | $0.0185 | $0.0045 | −76% cost |
| `already claimed` error strings in resume | 3, 2, 3, 3 per run | **0, 0, 0, 0** | eliminated |
| `--force` claim calls used cleanly | 0 successful on `orig` binary | **1 per run (all succeeded first try)** | native path vs workaround |
| t1 code rewritten during resume | none | none | neither duplicated t1 |

**How `orig` achieved the owner change (the real story):**
Because `655969b` has no `start --force` and no `release` command, its replacement agents
hit `already claimed by agent-1` and then improvised expensive out-of-band workarounds:
- Tried nonexistent flags (`start --force`), then reverse-engineered the Go binary with
  **`strings` and `go tool nm`** searching for SQL `UPDATE` strings and env vars.
- Ran **export → edit JSONL in Python → delete `.bossman/bossman.db` → `import` into a fresh DB**
  (or copied rebuilt DB files over the original `.bossman/bossman.db`), plus experimented on
  `/tmp/bmtest*` copies before touching the live DB. (One of the 4 trials also found a leftover
  `/tmp/bossman-bench-bin/bossman` binary from an earlier benchmark and called `--force` on it.)
- Despite finding workarounds to get the final state right, every workaround cost **18–23
  model turns and ~63k non-cached input tokens** per replacement session, left scratch DB
  copies scattered in `/tmp`, and carried corruption risk (replacing live SQLite DB files).

**How `latest` did it:** every replacement session ran one documented command
`bossman start <t2> --force --agent replacement-agent` (1 call per run, succeeded every time),
logged **zero** `already claimed` errors, finished in a tight **27–57s** window with ~12 LLM
turns, and needed no DB surgery.

## 3. Benchmark hygiene note: contamination caught and corrected

The first crash run (`REPS=3`) placed both builds under one shared parent directory
(`/tmp/bossman-bench/e2e-.../bin-orig`, `bin-latest`, `skill-latest`, `crash-orig-*`).
`orig` replacement agents searching `/tmp` **discovered `../bin-latest/bossman` and
`../skill-latest/references/commands.md`** and used the newer binary's `start --force` to
reassign the `orig` DB. That first crash batch was discarded and rerun cleanly with random
unrelated private directories (results above). Leftover benchmark helper binaries and scratch
DB files in `/tmp` were also cleaned up so they cannot leak into future runs.

Sprint logs were checked programmatically: there were **zero invocations of the other build's
binary** (`bin-orig/bossman` or `bin-latest/bossman` cross-path calls) and zero `skill-` cross-path
reads in any sprint worker log. Two `latest` worker logs contain a parent `ls` listing that
showed the sibling folder *names* `bin-orig`/`bin-latest`, with no interaction with them.
Sprint sandboxes each used their own matching `bossman` binary via prepended `PATH` and seeded
their own DB schema.

## 4. Takeaways for bossman efficiency and observability

1. **Support complete lease lifecycle primitives — agents WILL find a way around missing ones.**
   The single highest-ROI change measured across all rounds is `--force` + `release` + skill
   instructions: they turned a ~95s, 630k-token binary-reverse-engineering / DB-rebuild ordeal
   into a ~36s, 81k-token single CLI call, with 0 claim errors.
2. **Inline atomic `--learn` beats optional learnings.** Median task learnings captured rose
   from 3/6 (1/6 worst run) to 6/6 on every run simply by changing the skill's close template
   from optional `[--learn]` + separate `remember` section to one inline `done ... --learn` step.
3. **Compact briefs help most when the reader knows where to look.** `prime --compact` /
   `prime --hook-json` (~220 tokens) is our compact injection surface, and `done` returning
   `next_ready` + compact `list` cut list/note JSON payload bytes by 48–88% (measured
   deterministically earlier). On an open-ended post-sprint audit prompt, observers still
   run `bossman --help` and grep source code to verify specific constants — adding a one-line
   hint in `prime`/`status` pointing to `bossman recall "query"` (and showing top memory
   snippets in compact prime) helps orient cold readers faster.
4. **Parallel sprint token spend is dominated by subagent polling loops, not CLI payload.**
   Both builds can be pushed into `sleep 10` bash loops by workers trying to wait out
   teammates. Orchestrator-driven one-task-per-subagent dispatch remains the biggest lever
   for predictable parallel cost; bossman cannot prevent an orchestrator prompt from
   encouraging self-polling, but its skill explicitly forbids it.

## 5. Caveats

- N=3 per arm for sprints and N=4 per arm for crash recovery (DeepSeek V4.1 Flash only).
- Sprint wall/token distributions have heavy tails from model-chosen shell loops; medians
  and ranges are reported alongside individual runs (raw JSON in `benchmarks/results/`).
- Tasks touched disjoint source files; overlapping source edits are outside this measurement.

