# Kavach CLI Reference

Complete command and flag reference for `kavach`.

- **Global flags:** `--no-banner` (or `KAVACH_NO_BANNER=1`) suppresses the terminal banner; `NO_COLOR=1` disables ANSI styling.
- **Host commands (`--bin`, `--old`, `--new`):** Split into words like a shell (`./ledger`, `"python -m ledger"`, `"node dist/main.js"`) with `kavach-host` appended. `--bin` defaults to `$KAVACH_BIN` on `replay`, `explore`, `shrink`, and `rules check` (`kavach map --bin` has no env default).
- **Exit codes:** `0` for `ok` / `fixed` / `pass` / success; `1` when replay, diff, explore, rules check, compose, or contract check fails; `2` for usage errors; `3` when a fixture, binary, or external input cannot be used.

## CLI quick reference

| Command | What it does |
| --- | --- |
| `kavach init` | Detects Go/TS/Rust drivers, scaffolds `.kavach/{config,invariants}.yaml`, Day-0 `.kavach/map.{json,html}`, and `.github/workflows/kavach.yml` |
| `kavach doctor` | Static Go & TypeScript/JS audit (<2s): driver init sites, bare clock (`time.Now`/`Date.now`), rand/UUID, detached contexts, concurrency/map-order hazards, and tailored wrap snippet |
| `kavach proxy` | Zero-code local wire-protocol capture proxy (Postgres v3, Redis RESP2/3, HTTP/1.1) emitting `KVRING02` / `.kavach` capsules |
| `kavach promote <capsule\|bundle.kar>...` | Promotes `.kavach` capsules or `.kar` (Kavach Archive) bundles into deterministic regression fixtures with invariant verification |
| `kavach contract init\|show\|approve\|check` | Contract-first feature verification (`SPEC.md §6.4`): baseline traffic + feature step markers + human approval lock |
| `kavach contract link` | Cross-service contract piping: feeds Producer A's replayed outputs into Consumer B's replay to catch cross-service schema/contract breaks |
| `kavach rules scan` | Multi-language repo scan (Go, TS/JS, Rust, Python, Ruby, SQL, OpenAPI, Proto, Markdown) for `schema`, `state`, `api`, `writes`, `docs`, `tests`, `clock`, and `transport` (offset commit / async-emit / wall-clock expiry / Kafka batch `batch_framing_equivalence` suggestion) hazards |
| `kavach rules check` | Evaluates `.kavach/invariants.yaml` (`sinks:` + `causal_order`, `offset_safety`, `at_least_once_emit`, `at_most_once_emit` with `retry_scope`, `batch_framing_equivalence`, `fault_absorption_equivalence`, etc.), flags vacuous rules (`--strict-vacuous`), and runs synthetic mutations (`--mutate`) to detect blind rules |
| `kavach dev --cmd "..."` | Runs your Go or Node service locally over a temp `KVRING02` ring and writes `.kavach` capsules to `.kavach/capsules/` with no external daemon |
| `kavach explore <capsule>... --bin <cmd>` | Proactively injects gateway faults, `schrodinger` pre/post-commit outbound HTTP/RPC faults, `batch_commit_advance`, clock jumps, redeliveries, drops, reorderings, and optional SeedPool hill climbing (`--climb`, `--target`), subprocess coverage (`--cover`), amplification bounds (`--max-amplification`), and prefix causality (`--causality`), emitting health warnings and ddmin-shrunk findings |
| `kavach shrink <fixture> --bin <cmd>` | Minimizes any failing `.kavach` capsule with delta debugging (`ddmin`), optionally shrinking JSON payload fields (`--shrink-fields`), running prefix causality analysis (`--causality`), and emitting a map stage overlay (`--overlay-out`) |
| `kavach findings [list\|accept]` | Lists or acknowledges known findings in `.kavach/known-findings.yaml` so `kavach explore` separates `new` from `pre-existing` bugs |
| `kavach report <json>` | Renders `kavach explore`, `diff --json`, `rules check --json`, or `compose explore --json` output into Markdown/PR/issue reports (`--format md\|pr\|issue\|json`) |
| `kavach live [init\|record\|host]` | Replays and explores against a stack that is really running, driven by three small scripts (reset, deliver, observe) |
| `kavach compose [init\|run\|explore]` | Black-box Docker Compose fault exploration (`kill`, `term`, `pause`, `partition`, `corrupt`, `batch` size, event `order`, HTTP/TCP fault proxy with `.kavach` capture, and standalone `repro.sh` export) |
| `kavach map [--auto] [--open]` | Generates & opens a standalone interactive HTML flow canvas (`--watch DIR` serves live updates over SSE) |
| `kavach atlas [dir]` | Extracts a read-only Visual Invariant Atlas (`AtlasBundleV2`, supports `--tarball -`, `--json`, `--html`) |
| `kavach list [dir]` | Recursively lists `*.kavach` fixtures under `dir` with recorded service, step count, and first failure marker |
| `kavach inspect <fixture>` | Prints the decoded journal records and metadata (`--full` for untruncated payloads and panic stacks, `--json` for raw records) |
| `kavach replay <fixture> --bin <cmd>` | Deterministically replays a `.kavach` capsule offline (supports `--invariants`, `--rebase-timestamps`, `--until`, `--probe`, `--hold`, `--repeat`, and `clock_rot_warning` detection) |
| `kavach diff <fixture>... --old <cmd> --new <cmd>` | Proves a fix across mutated retry, gateway fault-injection, `batch_commit_advance`, clock-shift, and regression variants (supports `--strict-effect-order` for `reordered_effects`, `--rebase-timestamps`, `--repeat`, and `--without`) |
| `kavach skills` / `kavach install-mcp` | 1-command Agent Skills & MCP server setup (`--atlas` registers `https://mcp.kavachlabs.dev/mcp`) |
| `kavach mcp` | Runs the stdio Model Context Protocol (MCP) server for AI coding agents |
| `kavach version` | Prints the `kavach` CLI version and journal format major/minor version |

---

## Onboarding & Recording

### `kavach init`

```text
kavach init [dir] [--dir .] [--service NAME] [--mode driver|scoped] [--force] [--json]
```

Detects drivers and entrypoints, scaffolds `.kavach/config.yaml`, `.kavach/invariants.yaml`, `.kavach/map.json`, `.kavach/map.html`, and `.github/workflows/kavach.yml`.

### `kavach doctor`

```text
kavach doctor [dir] [--dir .] [--json]
```

Audits Go and TypeScript/JS repositories for driver init sites, bare clock reads (`time.Now`/`Since`/`Until` or `Date.now`/`new Date`/`performance.now`), bare RNG/UUID calls, detached contexts, concurrency hazards, and generates a tailored driver-wrap snippet.

### `kavach dev`

```text
kavach dev --cmd "<command>" [--out .kavach/capsules/] [--service NAME] [--pii standard|strict|off] [--ring-path PATH] [--ring-size BYTES] [--json]
```

Starts a temporary `KVRING02` ring consumer, runs `--cmd` locally with ring capture enabled, and writes `.kavach` capsules to `--out`.

### `kavach proxy`

```text
kavach proxy [--service NAME] [--pg-listen ADDR] [--pg-uds PATH] [--pg-uds-port 5432] [--pg-target TARGET] [--pg-ssl-passthrough]
             [--redis-listen ADDR] [--redis-uds PATH] [--redis-target TARGET]
             [--http-listen ADDR] [--http-target URL]
             [--ring-path PATH] [--ring-size BYTES] [--out FILE_OR_DIR]
             [--fault-pg-sqlstate CODE] [--fault-redis CODE] [--fault-drop] [--fault-after N] [--fault-count N] [--json]
```

Zero-code local wire-protocol capture proxy for Postgres v3, Redis RESP2/3, and HTTP/1.1 with optional fault injection.

### `kavach skills`

```text
kavach skills [--agent claude|cursor|codex|antigravity|all] [--dir PATH] [--dry-run] [--json]
```

Installs the six Kavach agent skills (`kavach-fix`, `kavach-hunt`, `kavach-implement`, `kavach-invariants`, `kavach-setup`, `kavach-verify`) into coding agent skill directories.

### `kavach install-mcp`

```text
kavach install-mcp [--target .mcp.json|claude|cursor|vscode|antigravity|PATH.json] [--command kavach] [--atlas] [--url https://mcp.kavachlabs.dev/mcp] [--dry-run] [--json]
```

Writes or updates MCP configuration for local `kavach mcp` or hosted Visual Invariant Atlas (`--atlas`).

---

## Replay & Fix Verification

### `kavach list`

```text
kavach list [dir] [--json]
```

Walks `dir` (default `.`) and lists up to 500 `*.kavach` fixtures with service name, record count, size, and recorded failure/trigger marker.

### `kavach inspect`

```text
kavach inspect <fixture> [--full] [--json]
```

Displays every journal record in `<fixture>`. Pass `--full` for untruncated payloads, environment facts, and panic stacks.

### `kavach replay`

```text
kavach replay <fixture> --bin <host-command> [--invariants FILE] [--until SEQ] [--probe INPUT]... [--hold] [--rebase-timestamps] [--repeat N] [--json]
```

Replays `<fixture>` deterministically offline. Use `--until SEQ` with `--probe` or `--hold` to inspect live state before or at a failing step. `--rebase-timestamps` shifts recorded ISO-8601/Unix timestamp fields by `now - recorded_at` in memory; `--repeat N` replays `N` times and fails if any run fails: the verdict is the first failing run's, and `repeat` counts the outcomes (`failed 7 of 12 runs`). It also reports intra-step effect order that varies between runs.

### `kavach diff`

```text
kavach diff <fixture>... --old <host-command> --new <host-command> [--invariants FILE] [--variants N] [--regressions N]
            [--without kind,...] [--strict-effect-order] [--rebase-timestamps] [--repeat N] [--keep DIR] [--json]
```

Verifies a fix against the recorded incident, mutated incident variants (default `10`), and earlier neighbour regression variants (default `48`, `0` skips). `--without` omits mutation kinds (`gateway_fault`, `batch_commit_advance`, `clock`, `field`, `pair`, `move`, `drop`, `duplicate`). `--strict-effect-order` fails with `reordered_effects@N` when `--new` swaps mutating effect order relative to `--old`. `--repeat N` replays the recorded fixture `N` times per build, and a build fails if any run fails (`repeat` and `old_repeat` in the JSON); variants still run once.

---

## Proactive Exploration, Rules & Shrinking

### `kavach rules scan` & `kavach rules check`

```text
kavach rules scan  [dir] [--dir .] [--kinds schema,state,api,writes,docs,tests,clock,transport|all] [--json]
kavach rules check <capsule>... --bin <host-command> [--invariants FILE] [--mutate] [--strict-vacuous] [--json]
```

`scan` discovers multi-language invariant candidates and transport/clock hazards (`commit_without_cursor_rewind`, `async_emit_before_fallible_call`, `wall_clock_expiry_condition`, plus `batch_framing_equivalence` suggestions for Kafka batch consumers). `check` verifies `.kavach/invariants.yaml` rules against recorded capsules—including metamorphic rules (`batch_framing_equivalence`, `fault_absorption_equivalence`), reporting `holds`/`violated`/`vacuous` (`mutation_status: skipped` under `--mutate`) and surfacing `inconclusive` cases without failing—catching vacuous rules (`--strict-vacuous`) and blind rules (`--mutate`).

### `kavach explore`

```text
kavach explore <capsule>... --bin <host-command> [--invariants FILE] [--budget N] [--seed S]
               [--without kind,...] [--rebase-timestamps] [--known-findings FILE]
               [--out DIR] [--no-shrink] [--shrink-fields]
               [--climb] [--climb-budget N] [--target novelty|margin|amplification]
               [--pool heap|fifo] [--max-amplification X] [--cover go|node|auto]
               [--causality] [--md FILE] [--json]
```

Perturbs one or more capsules against a single build across gateway faults, `schrodinger` pre/post-commit outbound faults, `batch_commit_advance`, batch framing, clock shifts, drops, duplicates, reorderings, and field mutations. Deduplicates by normalized failure signature and mutation kind (one signature that two kinds trigger is two findings, and accepting the signature covers both), classifies `new` vs `pre-existing` against `.kavach/known-findings.yaml`, and auto-shrinks unique findings:

- A schedule that equals another one, the capsule, or a beginning of the capsule is skipped without using budget; `schedules_skipped` counts them.
- Batch framing on Kafka inputs injects no fault: `batch_merge` delivers adjacent polls of one topic and partition as one, `batch_split` delivers one poll as several, and `batch_reorder` reorders records inside a poll (offsets still ascend). Merging `kafka:<topic>` polls delivers a `kafka-batch:<topic>` input, as `batch_commit_advance` does; if the host cannot read that [format](INTEGRATING.md#kafka-inputs), `explore` warns `batch_format_unsupported` and skips those schedules instead of reporting findings.
- `--climb`, `--climb-budget N` (default `--budget`), `--target novelty|margin|amplification`, `--pool heap|fifo`: runs Phase 2 SeedPool hill climbing over passing Phase 1 schedules to find multi-hop compound bugs (`hops` recorded on findings).
- `--max-amplification X`: fails with `work_amplification` when `(gateway calls + emits) / baseline` exceeds `X` (`0` disables).
- `--cover go|node|auto`: runs each schedule in a fresh non-pooled host under `GOCOVERDIR` (`go build -cover`) or `NODE_V8_COVERAGE`, feeding newly-hit blocks into novelty and reporting `coverage` plus top `uncovered_handlers`.
- `--causality`: runs prefix causality analysis (`causality.jump.seq`) on newly discovered findings.
- Post-run health warnings (`warnings` in JSON): `low_effect_diversity`, `early_validation_discard`, and `unexercised_rules` (advisory only; do not alter `passed` or exit codes).

### `kavach shrink`

```text
kavach shrink <fixture> --bin <host-command> [--invariants FILE] [-o out.kavach|--out out.kavach] [--shrink-fields]
              [--causality] [--causality-points 8] [--causality-branches 16] [--causality-seed 1] [--overlay-out FILE] [--json]
```

Delta-debugs (`ddmin`) `<fixture>` to the smallest step/record prefix preserving the exact failure signature (`--shrink-fields` also minimizes JSON input payloads). With `--causality` (auto-enabled by `--overlay-out`), localizes the prefix step `causality.jump.seq` where failure probability jumps (`rate_before` -> `rate_after`) within `<= 2 * points * branches` replays, and optionally writes a `kavach_map_overlay: 1` stage overlay JSON (`--overlay-out`) for `kavach map --overlay`.

### `kavach promote`

```text
kavach promote <capsule-or-kar>... [-o OUT|--out OUT] [--invariants FILE] [--json]
```

Promotes raw `.kavach` capsules or `.kar` (Kavach Archive) bundles into deterministic regression antibody fixtures (`*.antibody.kavach`), stripping redundant captures while verifying invariants.

### `kavach findings`

```text
kavach findings list   [--file .kavach/known-findings.yaml] [--json]
kavach findings accept <signature> [--reason TEXT] [--fixture PATH] [--service NAME] [--file .kavach/known-findings.yaml] [--json]
```

Manages acknowledged baseline findings in `.kavach/known-findings.yaml`.

### `kavach report`

```text
kavach report <file-or-stdin> [--format md|pr|issue|json] [--kind auto|explore|diff|compose|rules_check] [--bin HOST] [-o FILE|--out FILE]
```

Formats JSON reports from `explore`, `diff`, `rules check`, or `compose explore` into Markdown, PR comments, or issue templates.

---

## Live Stacks, Compose & Contracts

### `kavach live`

```text
kavach live init   [--dir .] [--json]
kavach live record --events FILE --source SOURCE [--config .kavach/live.yaml] [-o seed.kavach]
kavach live host   [.kavach/live.yaml]
```

Replays against a stack that is really running, for bugs that recorded database answers would hide. `init` writes `.kavach/live.yaml` and three scripts to fill in, with examples for Postgres, ClickHouse, Kafka, HTTP and Rails:

| Command in `live.yaml` | Does |
| --- | --- |
| `reset` | Puts the stack back to its starting state. **It runs before every replay, so use a disposable stack.** |
| `sources: {"kafka:usage": ...}` | Delivers one step. The records are on stdin, one per line; a poll (`kafka-batch:usage`) goes to the same command with several lines. |
| `observe: {billed: ...}` | Prints every row of a sink. Rows that are new since the last step are the step's outputs. |

`record` sends a file of events, one per line, through these commands and writes a seed capsule. `host` is a host command:

```bash
kavach live record --events events.jsonl --source kafka:usage -o seed.kavach
kavach replay seed.kavach --repeat 5 --bin "kavach live host .kavach/live.yaml"   # is the seed stable?
kavach explore seed.kavach --invariants rules.yaml --bin "kavach live host .kavach/live.yaml"
```

- A step ends when no row has changed for `settle` (default `500ms`). `timeout` (default `8s`) limits a step; for `10s` or more also set `KAVACH_STEP_TIMEOUT`, e.g. to `60s`.
- A command that exits nonzero stops the run with exit code `3`: a broken setup is not a finding. If the service itself refused the input, print `KAVACH_ERROR=<message>`.
- List variables the commands need, such as `DATABASE_URL`, under `env`. Nothing else but `PATH` and `HOME` reaches them, and the capsule keeps only a hash of each value.
- Replays against a live stack run one at a time. If `--bin` is a script that starts `kavach live host`, set `KAVACH_PARALLEL=1`.
- Clock and database faults cannot be injected into a live stack. Order, batching, duplicates, drops and field changes can.

### `kavach compose`

```text
kavach compose init    [--dir .] [--file compose.yaml] [--compose compose.yaml] [--auto] [--json]
kavach compose run     [--dir .] [--config .kavach/compose.yaml] [--schedule SCHED] [--capture-dir DIR] [--keep-capsules] [--json]
kavach compose explore [--dir .] [--config .kavach/compose.yaml] [--trials N] [--seed S] [--max-faults N] [--confirm N]
                       [--without kind,...] [--no-shrink] [--no-baseline] [--out DIR] [--capture-dir DIR] [--stop-on-first] [--json]
```

Runs black-box Docker Compose fault exploration (`kill`, `term`, `pause`, `partition`, `corrupt`, HTTP/TCP fault proxy capture) and exports standalone `repro.sh` bundles.

**Batch size and event order.** Set `workload.events` in `.kavach/compose.yaml` to a file of events, one per line, and send each file in `$KAVACH_BATCH_DIR` from the workload script:

```yaml
workload:
  events: .kavach/events.jsonl
  batch_sizes: [1, 2, 10, 100]      # default; the baseline uses the first
  orders: [late, reverse, shuffle]  # default; late = one event arrives after all others
```

```bash
for batch in "$KAVACH_BATCH_DIR"/*.jsonl; do curl -sS --data-binary @"$batch" "$KAVACH_TARGET_URL/usage"; done
```

Schedules then also contain `batch=N` and `order=late|reverse|shuffle`, alone or with faults. They shrink like faults, work in `--schedule`, and `--without batch,order` turns them off. Without an events file, set `batch_sizes` or `orders` and read `$KAVACH_BATCH_SIZE`, `$KAVACH_ORDER` and `$KAVACH_SEED`; `orders` also reorders `http_requests`.

**A failing baseline** is reported as finding `finding-001-baseline`, with how many of the `--confirm` repeats failed. No fault trials run after it.

**Inconclusive runs.** If a workload script exits nonzero and no check failed, the run is listed under `inconclusive`, not as a finding, and is neither confirmed nor shrunk. The command still exits `1`. A script that checks something itself must print `KAVACH_VIOLATION=<what broke>` to report a finding.

### `kavach contract`

```text
kavach contract init    --spec FILE --traffic FIXTURE [--feature-steps 40-52,60] [--feature-match EXPR]...
                        [--invariant NAME]... [--invariant-source FILE]... [--dir DIR] [--force]
kavach contract show    [--dir DIR] [--json]
kavach contract approve [--dir DIR] [--yes]
kavach contract check   --new <host-command> [--old <host-command>] [--dir DIR] [--no-variants] [--strict-effect-order]
                        [--rebase-timestamps] [--invariants FILE] [--save-replays DIR] [--json]
kavach contract link    --producer-capsule FILE --producer-new <host-command> [--producer-old <host-command>]
                        --consumer-bin <host-command> --sink PATTERN [--consumer-source SRC]
                        [--consumer-invariants FILE] [--out PIPED.kavach] [--json]
```

Contract-first feature verification (`SPEC.md §6.4`) and producer-to-consumer contract piping (`link`).

---

## Map, Atlas & MCP

### `kavach map`

```text
kavach map [map.json] [fixture.kavach]... [--auto] [--open] [--dir .] [--bin HOST] [--new HOST]
           [--diff D.json]... [--overlay O.json]... [--source [GROUP=]DIR]... [--patch P.diff]...
           [--watch DIR]... [--listen 127.0.0.1:8090] [--interval 500ms] [-o out.html|--out out.html]
           [--max-data 512] [--title TITLE] [--json]
```

Renders a standalone interactive HTML flow canvas (or `--json` model), optionally serving live SSE updates via `--watch`. Passing `--overlay` with a `--overlay-out` causality overlay (`mode: "causality"`) auto-resolves nodes via `metrics.fixture_seq` -> `metrics.seq`, prints `root-cause seq ...`, and highlights the causal step on the canvas, stage lane, and timeline tape. See [MAP.md](MAP.md).

### `kavach atlas`

```text
kavach atlas [dir] [--tarball -|FILE] [--subpath REL] [--repo owner/repo] [--sha COMMIT] [--branch NAME]
             [--stars N] [--description TEXT] [--license SPDX] [--json] [--html FILE]
```

Extracts a read-only `AtlasBundleV2` invariant bundle from source or a gzipped tarball stream.

### `kavach mcp` & `kavach version`

```text
kavach mcp
kavach version
```

`kavach mcp` runs the Model Context Protocol server over stdio. `kavach version` prints the CLI and journal format version.
