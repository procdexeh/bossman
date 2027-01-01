# Benchmarks

Harnesses and committed results comparing `bossman` coordination against markdown
workflows on real local repos. All benchmark agents run headless `pi -p` processes on
DeepSeek V4.1 Flash (`opencode-go/deepseek-v4.1-flash`), scored deterministically
(pristine Go tests restored before grading, exact-match JSON checks — no LLM judge).

Committed results are self-contained — you do **not** need to re-run agents to read
the findings. Start with these reports:

| Report | What it covers | Raw aggregates |
|---|---|---|
| [RESULTS.md](RESULTS.md) | Round 1 & Round 2: `md-shared` (Superpowers ledger), `md-files` (per-ticket md), `md-organic` (free-form random md) vs `bossman` — sprints, SIGKILL crash resume, retrieval over scattered markdown | `results/round1_summary.json`, `results/round2_summary.json` |
| [E2E_IMPROVEMENT.md](E2E_IMPROVEMENT.md) | Original MVP (`655969b`) vs improved build (`bfc1905`): N=3 sprints, N=4 isolated SIGKILL crash + replacement-identity resume (includes cross-contamination catch and clean re-run) | `results/e2e_sprint.json`, `results/e2e_crash_clean.json` |
| [HOOKS_RESULTS.md](HOOKS_RESULTS.md) | Markdown tickets vs prompt-only bossman vs hook-driven bossman (`done --verify`, `hook post-tool` file telemetry, Stop close-guard) | `results/hooks_bench.json` |
| — (skill A/B, in [architecture.md](../docs/architecture.md#design-rationale-why-these-choices)) | V1/V2/V3 `SKILL.md` variants: write-back, inline `--learn` capture, token cost | `results/skill_ab.json` |
| — (`p0_ab.py` output) | Pre-P0 vs P0 CLI binary payload sizes and lifecycle tokens | `results/p0_ab.json` |

## Harness scripts

- `bench.py` — shared Round 1 runner and fixtures/helpers (`TASKS` specs, `stint`
  sandbox builder, pristine Go test grader, pi JSON telemetry parser). Round 1
  compares `md-shared` and `md-files` against `bossman`.
- `round2.py` — Round 2 runner: adds `md-organic` free-form markdown arm,
  replacement-identity crash resume, and 24-fact retrieval across 18 scattered md paths.
- `e2e_improvement.py` — build-vs-build sprint/crash runner comparing two git commits
  of `bossman` (each with its own skill and binary). `e2e_crash_clean.py` re-ran crash
  trials with isolated random private binary/skill directories after cross-binary
  contamination was found in the first run.
- `hooks_bench.py` — markdown tickets vs prompt-only bossman vs simulated Claude Code
  hook driver (invokes real `bossman hook post-tool` / `hook stop` binaries using
  Claude Code's documented JSON protocol around `pi -p` processes).
- `skill_ab.py` — skill A/B/C runner (expects variant skill directories at
  `$BOSSMAN_BENCH_SKILLS/{v1,v2,v3}/SKILL.md`, default `/tmp/bm-skills` — archival
  experiment script; see committed `results/skill_ab.json`).
- `p0_ab.py` — P0 output-compaction before/after binary benchmark.
- `gen_report.py` — formats the committed `RESULTS.md` tables from pre-aggregated run
  summary files (`results/*.json` are the canonical raw aggregates).
- `fixtures/` — pristine `*_bench_test.go.txt` templates for `t1`–`t6` (validated to
  pass 6/6 on a reference solution and fail 6/6 on clean baseline). Kept as `.txt` so
  `go test ./...` ignores them.

## Re-running on your machine (notes for contributors)

Paths resolve relative to the repo checkout by default (`BOSSMAN_REPO` is computed
from each script's location). Fixture repos are not bundled with bossman, so scripts
that use them read environment overrides (falling back to `~/Code/<name>`):

- `BOSSMAN_BENCH_REPO` — path to this repo (defaults to auto-detected checkout root).
- `BOSSMAN_BENCH_STINT` — path to a local `stint` Go checkout (defaults to `~/Code/stint`;
  tasks target its specific `internal/database`, `internal/scraper`, and `internal/server`
  files and pre-existing bugs, and fixtures place `*_bench_test.go` specs against it).
- `BOSSMAN_BENCH_CRAMMR` and `BOSSMAN_BENCH_MONO` — paths to `crammr` / `crammr-mono`
  markdown checkouts (defaults `~/Code/crammr` and `~/Code/crammr-mono`; provide the
  ~87 KB of real docs for the retrieval experiments).
- `BOSSMAN_BENCH_SKILLS` — variant skill directory for `skill_ab.py` (default `/tmp/bm-skills`).

Other requirements: `pi` CLI on PATH with credentials configured for provider
`opencode-go` model `deepseek-v4.1-flash`, Python 3 stdlib, Go 1.25+, and `git`. All
agent sandboxes are created in temporary directories; source fixture repos are never
modified.

Example:

```sh
python3 bench.py --exp all        # Round 1 experiments -> summary.json in run dir
python3 round2.py                # Round 2 experiments -> summary.json in run dir
```

## Research sources behind baselines

- Claude Code Agent Teams: https://code.claude.com/docs/en/agent-teams
- Superpowers SDD / parallel dispatch: https://github.com/obra/superpowers/blob/main/skills/subagent-driven-development/SKILL.md , https://github.com/obra/superpowers/blob/main/skills/dispatching-parallel-agents/SKILL.md
- Matt Pocock `to-tickets` / `handoff`: https://github.com/mattpocock/skills/blob/main/skills/engineering/to-tickets/SKILL.md , https://github.com/mattpocock/skills/blob/main/skills/productivity/handoff/SKILL.md
- Beads README: https://github.com/steveyegge/beads
- Steve Yegge, *The Beads Revolution*: https://yegge.ai/essays/the-beads-revolution-how-i-built-the-todo-system-that-ai-agents-actually-want-to/
- Tiimi tracker token benchmark: https://tiimi.dev/benchmarks
- Frostbyte write-back/recovery test: https://dev.to/thomashamiltonsmith/beads-vs-backlogmd-vs-claude-code-tasks-jnm
