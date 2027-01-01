# Bossman coordination benchmark

Compares three ways of coordinating parallel coding subagents and persisting project
knowledge on real local repos from this machine. Primary question: does moving agent
run-state and memory out of Markdown into a SQLite CLI clean up coordination (fewer
lost/stale updates, less duplicate work, better retrieval) while **improving** human
and orchestrator observability — not just shifting cost?

## Arms

| Arm | Workflow modeled | Storage |
|---|---|---|
| `md-shared` | Superpowers SDD shared progress ledger + per-agent handoff markdown files | `.superpowers/sdd/bench/progress.md` + `handoffs/<agent>.md` |
| `md-files` | Matt Pocock `to-tickets` one markdown file per ticket (`**Status:**`, `**Blocked by:**`, `**Owner:**`) + session handoffs | `tickets/NN-*.md` + `handoffs/<agent>.md` |
| `bossman` | Project-local SQLite issue ledger + FTS5 memory index, `bossman` CLI + bundled `skills/bossman/SKILL.md` | `<repo>/.bossman/bossman.db` |

All arms run headless `pi` processes (`pi -p --mode json --no-session --no-extensions
--no-skills --no-context-files --no-prompt-templates --no-themes --tools read,bash,edit,write`)
on `opencode-go/deepseek-v4.1-flash` (DeepSeek V4.1 Flash). `bossman` additionally receives
`--skill skills/bossman` (its intended distribution mechanism). Each worker has an
explicit agent id and equivalent tracker rules. No worker can spawn sub-subagents.

## Fixtures (real repos, copied to `/tmp`, originals never modified)

1. **`stint`** (`~/Code/stint`, Go HTTP service) — baseline bugs are real pre-existing
   issues in that repo (missing comma in `Migrate` SQL, missing `_ "modernc.org/sqlite"`
   import, slog vet arg mistakes). Only vet/import baseline fixes are applied uniformly
   so `go test` compiles; functional bugs are left for tasks. Six tasks `t1`–`t6` with
   disjoint implementation files and a dependency DAG:
   - Wave 1 (ready): `t1` DB store, `t2` CSV parser (`BatchSize = 137`, `chassis_audit`
     non-guessable strings), `t3` URL year parser.
   - Wave 2 (blocked): `t4` ← `t1,t2`; `t5` ← `t1,t3`.
   - Wave 3 (blocked): `t6` ← `t4`.
   Every task has a pristine `*_bench_test.go` file validated against a reference
   solution (6/6 pass) and the clean baseline (0/6 pass). Grader restores pristine test
   bytes before scoring and flags any test tampering.

2. **`crammr` + `crammr-mono` real docs** (`~/Code/crammr-mono/PLAN.md`, `crammr-2027.md`,
   `AGENTS.md`, `DESIGN.md`, `Crammr_Technical_Design_Document.md`, `UI-PLAN.md`, `CLAUDE.md`
   ≈ 87 KB of genuine accumulated markdown) for the knowledge retrieval experiment.

## Experiments

- **`sprint`** — 3 concurrent `pi` processes per arm (`agent-1`, `agent-2`, `agent-3`)
  on the 6-task DAG. Arms run sequentially (max 3 concurrent API streams throughout).
  A background thread samples shared state every 0.5s to catch `done` → not-done
  status regressions (lost updates), torn/missing-task reads, and owner flip-flops.
  After workers exit:
  - Restore pristine tests, measure real pass/fail per task = code ground truth.
  - Parse tracker state and compute status accuracy, `false_done` (marked done but
    tests fail), and `done_but_unmarked` (tests pass but not marked done).
  - Run a fresh cold read-only **observer** process with 6 deterministic questions
    (recorded-done set, not-done set, BatchSize=137, `chassis_audit`, in-progress count,
    owner of t2) to measure observability cost and accuracy without human guesswork.
- **`crash`** — one worker completes `t1`, then starts `t2` and runs
  `touch .crash-ready && sleep 120`; harness sends real `SIGKILL` to the `pi` process
  group on seeing `.crash-ready` (true process death mid-task, no clean handoff).
  A brand-new cold `pi` process resumes the repo and must finish `t1` and `t2` without
  needlessly rewriting already-passing `t1` code. Grades test pass rate, final status
  accuracy, `t1` files modified during resume (duplicate work), and exact recall of
  `batch_size=137` and `chassis_audit` in the resumer's report.
- **`recall`** — sprawl retrieval over the real `crammr*` docs. 12 non-guessable current
  facts and 8 superseded historical values are seeded: in markdown arms they live in an
  append-only `DECISIONS.md` (later dated entries supersede earlier ones without
  deleting them) and scattered `handoffs/*.md` files; in `bossman` they are seeded via
  `remember` + `--supersedes` chains so stale facts are marked `superseded_by`.
  Two fresh query agents per arm answer the same 12 questions (strict JSON, exact-match
  grading) and are scored on accuracy and **stale-value hits** (returning the old value).

## Metrics extracted from `pi` JSON events

- `input`, `cacheRead`, `output` summed per assistant `message_end` (`total_model_tokens`),
  `cost_usd` summed from usage cost, `max_context_tokens` (peak single-request context).
- Tool call counts, error counts, and `coord_result_chars` — characters of tool output
  returned by tracker operations (`bossman ...` outputs or reads/commands touching
  `progress.md`/`tickets/`/`handoffs/`), a model-independent proxy for tracker payload
  injected into context.

## Reproduce

```sh
cd /Users/conor/Code/bossman/benchmarks
python3 bench.py --exp all            # writes to /tmp/bossman-bench/run-<ts>/summary.json
python3 bench.py --exp sprint         # run one experiment only
```

Research sources informing baseline design and metric choices:
- Claude Code Agent Teams (state layout, failure modes): https://code.claude.com/docs/en/agent-teams
- Superpowers SDD / parallel dispatch: https://github.com/obra/superpowers/blob/main/skills/subagent-driven-development/SKILL.md , https://github.com/obra/superpowers/blob/main/skills/dispatching-parallel-agents/SKILL.md
- Matt Pocock `handoff` / `to-tickets`: https://github.com/mattpocock/skills/blob/main/skills/productivity/handoff/SKILL.md , https://github.com/mattpocock/skills/blob/main/skills/engineering/to-tickets/SKILL.md
- Beads README (atomic claim, prime, remember/recall, JSONL export role): https://github.com/steveyegge/beads
- Steve Yegge, *The Beads Revolution*: https://yegge.ai/essays/the-beads-revolution-how-i-built-the-todo-system-that-ai-agents-actually-want-to/
- Tiimi tracker token benchmark: https://tiimi.dev/benchmarks
- Frostbyte two-session tracker write-back/recovery test: https://dev.to/thomashamiltonsmith/beads-vs-backlogmd-vs-claude-code-tasks-jnm

## Results & Round 2

- Full write-up, tables, caveats, and qualitative log evidence: [RESULTS.md](RESULTS.md).
- Round 1 runner (disciplined `md-shared` / `md-files` vs `bossman`): `python3 bench.py --exp all`.
- Round 2 runner (adds `md-organic` free-form markdown arm, replacement-identity lease
  takeover after `SIGKILL`, and 24-fact sprawl over 18 random markdown paths):
  `python3 round2.py`.
- Pre-generated tables and trimmed raw metrics from our runs are committed in
  [RESULTS.md](RESULTS.md) and `results/`. `gen_report.py` renders them from a pair of
  result directories (used when producing the committed numbers).
