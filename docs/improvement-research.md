# Improving bossman: skill, storage, language, and efficiency research

Status: research + measured pilots (Jan 2027). Combines external primary-source research
with local microbenchmarks on this Mac and controlled A/B runs of DeepSeek V4.1 Flash
workers using the existing `benchmarks/` harness.

## TL;DR

- **Tokens, turns, and output payload size are the bottleneck — not SQLite and not Go.**
  A `bossman` CLI call takes **~25–60 ms** on 10k memories; a DeepSeek LLM turn takes
  **~3,000 ms**. Language/DB rewrites move <1–2% of wall time and **0%** of tokens.
- **Highest ROI lever: fewer model turns and smaller tool outputs.** In Tiimi's tracker
  benchmark, `tk` beat Beads 42k vs 75k tracker tokens largely on **3 vs 4 turns** and a
  ~200-token brief vs ~2k-token `prime`. Every extra tool call costs a full LLM round trip
  re-reading context.
- **Shipped now from this research (tested, measured):**
  1. Lean progressive-disclosure skill (`SKILL.md` cut from ~1,680 → **~450 tokens**) +
     `references/commands.md` (one level deep), installed by `bossman init` to both
     `.agents/skills/` and `.claude/skills/`. In our skill A/B, the lean-skill family
     (`V3`/`V2`) drove **`done --learn` adoption to 4/4 tasks vs 0/4** with the old skill
     (which led agents to do separate `remember` calls or skip learnings), cut S1 total
     model tokens by **~28%** (174k vs 242k with V3), and cut a no-ready-work check from
     **22.3k tokens / 9.4s / 6 calls** (V1) to **7.1k tokens / 6.1s / 3 calls** (V3).
  2. `internal/db.Open` now checks `PRAGMA user_version` instead of executing `Schema`
     DDL inside a write transaction on every command. Single-process latency barely
     changed (0–2%, honestly measured — DDL was already ~1 ms), but **8-process concurrent
     read throughput rose ~29%** (160 `prime` calls in 1.21s → 0.86s; 7.6 → 5.3 ms/call)
     because read-only commands no longer serialize on an immediate write lock.

---

## 1. Locking in on a good bossman skill

### Evidence

- Agent Skills spec/best practices: only `name` + `description` (~100 tokens) sit in
  context until triggered; `SKILL.md` body should be concise (<500 lines / <5,000 tokens
  hard limit; much tighter is better in practice), give **defaults instead of menus**,
  use exact copyable command templates over prose, and keep `references/` **one level deep**
  ([agentskills.io best practices](https://agentskills.io/skill-creation/best-practices),
  [Anthropic skill best practices](https://platform.claude.com/docs/en/agents-and-tools/agent-skills/best-practices)).
- Write-back failure is the classic tracker failure mode: Anthropic's Agent Teams docs note
  teammates sometimes fail to mark tasks completed, blocking dependents; Frostbyte's
  two-session test found task write-back/recovery failing across Beads, Backlog.md, and
  Claude Code Tasks ([Agent Teams](https://code.claude.com/docs/en/agent-teams),
  [Frostbyte](https://dev.to/thomashamiltonsmith/beads-vs-backlogmd-vs-claude-code-tasks-jnm)).
- Beads `bd prime` leads with a **session close protocol** checklist before saying "done"
  and injects ~1–2k tokens in CLI mode (~50 in MCP mode), with `--max-memories` /
  `--max-memory-chars` bounds ([bd prime docs](https://beads.gascity.com/cli-reference/prime)).
  Superpowers excludes subagents from recursive skill-loading pressure via `<SUBAGENT-STOP>`.

### Local skill A/B (DeepSeek V4.1 Flash, `--skill` loaded per variant)

| Variant | SKILL.md size | S1: 4 tasks (write-back) | S1 `--learn` memories | S1 total model tokens / cost | S2: no ready work (wall, tokens, calls) |
|---|---|---|---|---|---|
| V1 old skill | 6,724 chars (~1,680 tok) | 4/4 done, 0 left open | **0** (used separate `remember` or skipped) | 241.7k / $0.0076 (57.9s) | 9.4s, 22,268 tok, 6 calls |
| V2 lean + reference | 2,857 chars (~714 tok) | 4/4 done, 0 left open | **4/4** | 263.1k / $0.0099 (88.3s — extra reference reads) | 11.7s, 17,444 tok, 5 calls |
| V3 ultra-lean | 1,302 chars (~325 tok) | 4/4 done, 0 left open | **4/4** | **174.3k / $0.0080** (64.8s; lowest non-cached input 18.7k) | **6.1s, 7,143 tok, 3 calls** |

All three variants had **0 `sqlite3` calls, 0 markdown task files, 0 `sleep` loops, 0 stolen
live leases**, and 4/4 compliance with a planted `--result` prefix rule retrieved from memory
(`CHG-`). Raw data: `benchmarks/results/skill_ab.json`, runner: `benchmarks/skill_ab.py`.
Caveat: one run per variant — directional, but `--learn` behavior gap is stark and consistent.

### What we locked in (now in repo) and what remains

Locked in: ~450-token `SKILL.md` combining V3's compactness with V2's explicit close-out
check and one-level `references/commands.md`, `done --learn` inline default, `recall` before
large doc reads, `status --agents` for board checks, no `sleep` polling, one-task-per-subagent
return rule, and default human output unless a script parses (`--json` opt-in).

Next skill-adjacent improvements (proposed):
- Add a dedicated **orchestrator brief** section (or `references/orchestrator.md`) for the
  lead session: create tasks + `block` DAG up front, dispatch 1 task per subagent, check
  `status --agents` only on worker return — workers only get worker loop rules (prevents
  workers self-dispatching more work or running `--force` without cause).
- Sharpen `description` trigger text with concrete verbs users/hosts trigger on
  ("Track tasks, claim work atomically, coordinate parallel subagents, and store or recall
  project decisions and learnings" — ours is already close; avoid vague "helps with tasks").

---

## 2. Storage: faster and cheaper

### Engine & driver: keep SQLite + `modernc.org/sqlite`

- Measured DB size with **2,000 tasks + 10,000 memories = 3.44 MB**. At <50 writes/sec,
  local SQLite work per command is **sub-millisecond to ~1 ms**.
- modernc.org/sqlite CPU time is measured at **1.3–2.0× C SQLite** (e.g. 1.3× indexed text
  subquery, 2.0× unindexed ORDER BY) — on a ~1 ms query that's <0.5 ms absolute cost, and it
  is **CGO-free**: `GOOS=linux go build ./cmd/bossman` produces a single static binary with
  FTS5 with zero cross-toolchain setup. Switching to `mattn/go-sqlite3` (CGO) saves ~2–4 MB
  binary size and microseconds per query but **breaks trivial cross-compilation** and adds
  ~20s C compile ([modernc docs](https://pkg.go.dev/modernc.org/sqlite)).
- Rejected alternatives:
  - **libSQL / Turso**: `libsql-client-go` is deprecated; Turso Go embedded/sync (`tursogo`)
    steers toward cloud-sync primary writes; no benefit for single-machine repo ledger.
  - **DuckDB**: OLAP engine, wrong workload (tiny transactional lookups).
  - **bbolt / Pebble / Badger**: pure KV, no SQL joins or built-in BM25 FTS5 — we'd have to
    rebuild dependency graphs and an inverted index ourselves for zero gain.
  - **Dolt (Beads' path)**: Beads moved to embedded Dolt for git-style merge/sync and now
    pays heavy per-invocation startup (~130–190 ms reported in `beads-viewer` notes; Beads
    docs recommend `bd batch` or server mode to amortize startup). Bossman's niche is
    explicitly single-repo, single-machine fast local coordination with JSONL export.
    Sources: [libsql-client-go](https://github.com/tursodatabase/libsql-client-go),
    [Turso Go reference](https://docs.turso.tech/sdk/go/reference),
    [Beads architecture](https://beads.gascity.com/architecture/dolt).

### The real storage/output costs are *payload shapes* and *index quality*

1. **Unbounded JSON dumps are a token bomb.**
   Measured locally:
   - 50 tasks `list --json` (includes `body`): **30,393 bytes (~8.7k tokens)**.
   - Same 50 tasks, minified 4 fields: **6,091 bytes (~1.7k tok)**.
   - Same 50 tasks, pipe-delimited rows + header: **4,121 bytes (~1.2k tok, −86% vs default)**.
   - With 2,000 seeded tasks, `list --json` was **864,893 bytes (~216,000 tokens)** in one call!
   Fix: compact line/tabular output by default for `list`/`ready`/`status` (pipe rows or
   TOON-like `tasks[n]{id,status,p,title}:` header — TOON reports ~40% fewer tokens than JSON
   on homogeneous tables; plain pipe/CSV is within ~5–10% of TOON and simpler to read).
   Omit `body` from `list`/`ready` (keep full body in `show`/`start`), add `--limit` default
   caps with `… +K more` trailers, and keep `--json` for programmatic consumers. Sources:
   [TOON](https://github.com/toon-format/toon), [TOON evaluation](https://doi.org/10.1109/access.2026.3707409).
2. **FTS5 retrieval improvements before any vectors:**
   - Currently `memories_fts` indexes only `content` with default `bm25` weights. Weight
     metadata (index `tags` and `source`/`title` summary in weighted FTS columns) so exact
     tags and file paths rank above incidental prose mentions.
   - Query expansion from task title/context: extract identifiers, file paths, symbols, and
     error codes and add them to `recall` queries on `start`. RepoPremium (2026, 91 repos)
     found **identifier/error-enriched BM25 (+0.11–0.19 nDCG@10) beat dense embeddings**;
     dense's advantage on whole-file BM25 shrank from +0.121 to +0.034 on curated queries
     ([RepoPremium](https://arxiv.org/html/2611.20455v1)).
   - Optional **trigram FTS5 index** (`tokenize='trigram'`, SQLite 3.34+) for substring/path
     matching (`auth_token.go`) alongside unicode61 word FTS — note larger index and no
     `<3`-char terms ([SQLite FTS5](https://www.sqlite.org/fts5.html)).
   - Anthropic Contextual Retrieval shows BM25+dense hybrids cut retrieval failures
     (−49% top-20 failure, −67% with reranking) — so **hybrid is a real later lever**, but
     bundle it behind an optional external embedder flag, NOT inside core binary. Local
     `bge-small-en-v1.5` is ~67 MB weights plus ONNX runtime/tokenizer ([FastEmbed](https://qdrant.github.io/fastembed/examples/Supported_Models/)).
3. **Skip-on-read schema init (shipped):** `PRAGMA user_version` gate removed write-lock
   serialization on warm reads (+29% concurrent throughput measured).
4. **SessionStart / `prime` token budget:** current `prime --json` is ~1,100 tokens; our
   hook script (`session-start.sh`) pipes full `prime --json` into hooks. Provide
   `prime --compact` (~200–350 tokens plain brief: 5-line command card + active tasks + top 3
   memory lines) and `prime --hook-json` for Claude Code's
   `{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":...}}`
   envelope. Keep **stable ordering** (static command card first, volatile task/memory
   lines last) so prompt prefixes cache (cache reads cost **0.1×** input vs 1.0× input, 1.25×
   cache write; [Anthropic prompt caching](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)).
   Add `--max-memories` and `--max-memory-chars` flags (like `bd prime`).

---

## 3. Would a different language help? (C / Rust / Blood / Odin)

Measured on this machine, linking the same system `libsqlite3` for C and Rust and running
the real Go binary (`modernc`), interleaved full **process-spawn-to-exit** `recall` calls on
10,000 memories (45 runs each, randomized order, including FTS5 `snippet()` + JSON/lines):

| Implementation | Median wall per CLI call | p95 | Binary size | Notes |
|---|---|---|---|---|
| Go + `modernc.org/sqlite` (current CLI) | **60.0 ms** | 61.4 ms | **7.34 MB** (stripped 7.0 MB) | RSS ~17.6 MB; pure-Go cross-compile |
| C (`clang -O2`) + system `libsqlite3` | **20.2 ms** | 20.8 ms | **34 KB** (dynamic sqlite) | raw C SQL/JSON boilerplate |
| Rust (`rustc -O`, extern C) + system `libsqlite3` | **20.7 ms** | 21.3 ms | **457 KB** (dynamic sqlite) | bundled static sqlite in Rust would be ~1–3 MB |

The Go↔native delta is **~40 ms per CLI call**. Even with 25 CLI calls in a session that is
**~1 second total vs ~3,000 ms per LLM turn** (~1% of session wall time) and **0 tokens saved**.
Odin: your installed Odin (`dev-2026-10`) ships **no `core:` or `vendor:` SQLite package**
(checked `$(odin root)` — none found), so Odin would mean hand-written `libsqlite3` FFI plus
manual JSON binding work for the same ~20 ms startup.

### Per-language verdict

- **C — No.** Great binary size (34 KB), worst ergonomics for evolving schema, JSON-RPC/MCP
  later, and string/JSON marshaling. Saves ~40 ms/call, costs weeks of memory-safety bugs.
- **Rust — Not now (best fallback if ever needed).** `rusqlite` with `bundled` feature
  preserves static cross-compilation and FTS5, and `clap` + `serde` are mature. But it's a
  full rewrite for ~1% wall-time gain. Keep Go.
- **Odin — No.** Clean language, but no built-in/vendor SQLite binding in your toolchain
  and no ecosystem upside for a SQLite+FTS5+JSON CLI. Zero benefit over Rust/Go here.
- **Blood (`anomalyco/blood`, Anomaly/OpenCode team) — Fascinating, wrong timing.**
  Released late Dec 2026; explicit README warning: **"early pre-alpha and will change a
  lot, with no backward compatibility before 1.0"** (skill snapshot `v0.0.30`).
  - Genuinely relevant ideas: typed effects (`needs`/`fails`) so tests can swap in memory FS
    and simulated clocks, property tests, and **model checking (`verify`)** — Blood's model
    checker could formally verify lease/claim state-machine invariants. Ships an agent skill
    (`skills/blood/SKILL.md`) and batteries-included packages (`sql`, `bsqlite`, `tui`, etc.).
  - Surprisingly, `bsqlite` is a real pure-Blood SQLite engine with FTS5 (`bm25`/`MATCH`)
    and POSIX `fcntl` WAL locks — but it has sharp edges documented in its README: fresh
    connections have a **stopped clock at 2026-12-15 16:00 UTC** until `set_clock` is called,
    unseeded randomness by default, strict `-shm` size admission, contention returns
    `database is locked` for batch retry, and refused DDL forms (expression indexes, etc.).
    A multi-process coordination ledger needs battle-tested SQLite WAL edge-case behavior,
    not pre-alpha storage semantics.
  - Also requires specific toolchains (macOS 15+ Apple Silicon, Clang 17+; Linux specific
    x86-64 CPU baselines like Haswell/Zen; Windows experimental) and Anomaly is not accepting
    outside PRs.
  - **Verdict:** keep bossman in Go. Steal Blood's best ideas *in Go tests* — e.g. a small BFS
    state-space model checker over `open/in_progress/done/failed` + lease transitions
    asserting "never two live owners on one task" and "ready implies no open blockers"
    (pure Go test, ~100 lines, no rewrite). Revisit Blood at 1.0 or for an experimental side
    branch only.
  Sources: [blood-lang.org](https://blood-lang.org/), [anomalyco/blood README](https://github.com/anomalyco/blood),
  `pkg/bsqlite/README.md`, `pkg/bsqlite/compat/README.md`, `skills/blood/SKILL.md`.

---

## 4. How we really improve efficiency (prioritized by ROI)

1. **Eliminate whole model turns (biggest multiplier).**
   Every extra CLI call costs ~50 ms local + **~3,000 ms LLM round trip** plus context
   re-processing. Add **action chaining** to CLI outputs:
   - `bossman done <id>` → also compute and include `next_ready` (newly unblocked ready
     tasks — the `bd close --suggest-next` pattern) in JSON and human trailer. Removes a
     `done` → `ready` turn pair.
   - `bossman note` → terse one-line ack (don't echo full task + events; current `note` returns
     `{task, event}` which re-injects full task body).
   - `bossman start` already bundles context — keep its memory section capped (~5 short
     snippets) so it's high signal per token.
2. **Compact default CLI formats with hard budgets.**
   - Human/agent default output of `list`, `ready`, `status` → compact fixed columns
     (`bm_id status pri title` lines, 1 line/task), **no `body`**, default limit (e.g. 50) +
     `… +K more` trailer. Keep `--json` for scripts/MCP, and offer `--json-compact` (fields
     `id,st,p,title` or pipe output even when `--json` is requested by scripts).
   - Token-budgeted `prime` default (target ≤500 tokens; `--max-tokens` enforced over total
     serialized brief, not only memories) and SessionStart hook defaulting to a compact
     brief instead of verbose `prime --json`.
   - Stable key/line ordering for prompt caching; never prepend timestamps in system/hook
     briefs (breaks prompt-cache prefix match on every call).
3. **Lean skill + orchestrator dispatch (locked in core; enforce lifecycle).**
   - Worker runs 1 task (`start` → `done --learn` → return summary) and exits — **no sleep
     loops** (benchmarks showed 3-minute shell loops blowing up wall time from ~100s to 246s).
   - Orchestrator owns DAG decomposition and re-dispatch from `bossman ready`.
   - Enforce clean ownership on writes? We kept `done` permissive for orchestrator close-out;
     instead surface a warning in `done`/`status` JSON when `done` is called by an agent that
     doesn't hold the current lease (non-breaking visibility signal).
4. **Retrieval quality via identifiers/tags before embeddings.**
   - Add weighted FTS columns (`content`, `tags`, `source`) with `bm25(memories_fts, 1.0, 5.0, 2.0)`.
   - Auto-extract file paths, CamelCase/snake_case identifiers, and error codes from `start`
     task title/body into a focused `recall` query (plus tag boost).
   - Track closed-loop retrieval value: record which memory ids were surfaced by `start` in
     an event (`payload` includes memory ids — event log already exists!) so we can measure
     later which retrieved memories correlate with successful `done` vs `fail`/rework.
5. **Only later (behind flags, measured against labeled recall pairs):**
   - Optional external embedding provider + RRF fusion (keep weights/ONNX out of core).
   - Optional MCP bridge (`2025-11-25`+ stateless, `structuredContent` + compact schemas) for
     no-shell clients — keep CLI primary for shell-capable coding agents (cheaper discovery
     via skill + bash vs N tool schemas in every context).
   - Revisit `tk`-style minimal brief philosophy: `tk`'s brief ~200 tokens vs `bd prime` ~2k
     is directly aligned with bossman `prime --compact` ([Tiimi](https://tiimi.dev/benchmarks)).

### Suggested implementation order (small, verifiable PRs)

- **P0 (token savers, low risk):**
  1. Compact default line output without `body` + `--limit` caps on `list`/`ready`/`status`;
     terse `note` ack. (Keep `--json` available; decide whether `--json` defaults to compact
     fields with `--json-full` for bodies — recommend `--json` stays full-ish for compat but
     list defaults `limit=50`.)
  2. `done` returns `next_ready` compact lines; `prime --compact` (~250–350 tok) +
     `prime --hook-json` + point `session-start.sh` at compact output; add `--max-memories`.
- **P1 (retrieval & verification):**
  3. FTS weighted columns (`content`, `tags`, `source`) + identifier-aware query expansion
     on `start` context memories.
  4. Pure-Go model-check test over lease/claim state machine (Blood-inspired invariant test).
- **P2 (later, evidence-gated):**
  5. Optional hybrid embeddings via external command/flag; MCP bridge at 2025-11-25+.
  6. No language rewrite; revisit Blood only post-1.0.
