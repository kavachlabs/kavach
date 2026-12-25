# Using Kavach as an AI coding agent

Kavach gives you an objective check on whether a fix actually fixed a
production incident. Use it instead of reasoning from logs.

A **fixture** (`*.kavach`) is a recording of what a service did before it
failed: every input, every clock and random read, every output, and a marker
saying how it failed. A **host command** starts the service's own build in a
mode where the `kavach` CLI drives it over a pipe, in any language: `./ledger`
for a compiled service, `python -m ledger`, `node dist/main.js`. Each SDK's
README under `sdk/` says how its service starts as a host. `--bin`, `--old` and `--new` all take a host command; a
string is split into words like a shell would, and `kavach-host` is appended.

No SDK for your language? [INTEGRATING.md](INTEGRATING.md) shows how to speak
the protocols directly.

## The loop

1. **Read the incident.**
   `kavach inspect <fixture>` prints each record; add `--full` for the panic
   stack and untruncated data, or `--json` to parse it.
2. **Reproduce it before changing code.**
   Make a host command for the code as it is now: for a compiled service, build
   it (`go build -o /tmp/old ./path/to/service`, `cargo build`, ...); for an
   interpreted one, copy the checkout (`git worktree add /tmp/old HEAD`) and
   point the command at the copy. Then
   `kavach replay <fixture> --bin /tmp/old`. Expect `still_failing@N`, where `N`
   is the seq of the input that failed. If replay does not reproduce the
   failure, stop and report that; do not guess at a fix.
   To inspect the service's live state right before or at the failing step, use
   time-travel replay:
   `kavach replay <fixture> --bin /tmp/old --until <seq> --probe <input>` (or
   `--hold` to feed probe inputs line-by-line from stdin), or call
   `kavach_time_travel` over MCP.
3. **Fix the handler.** Change code, never the fixture.
4. **Verify.**
   Make a host command for the changed code the same way (`/tmp/new`, or the
   working tree itself), then
   `kavach diff <fixture> --old /tmp/old --new /tmp/new --json`.
   The fix is accepted only when `verdict` is `fixed`. Besides the recorded
   incident, `diff` replays at least 10 **variants** of it (the failing input
   with fields changed or removed, moved earlier, earlier inputs dropped or
   redelivered, the clock shifted) that make the old build fail the same way.
   A fix that only handles the exact recorded input fails one of them.
   `diff` also replays up to 48 **regression variants**: the same mutations
   applied to earlier inputs that resemble the failing one (they share, for
   example, the command name) and that the old build handled without failing.
   The new build must produce the old build's outputs on them.
   If the verdict is `variant_failed(K)@N`, the variant is saved (its path is
   under `variants.checks[].file` in the JSON); reproduce it with
   `kavach replay <variant> --bin /tmp/new` and generalize the fix. Never
   special-case the variant. If it is `regressed(K)@N`, the saved variant
   (under `regressions.checks[].file`) is an input the old build handled
   without failing. A variant records no outputs, so plain `replay` prints `ok`
   on both builds: run `kavach replay <variant> --bin <build> --json` on each
   and compare `steps[].outputs`. If the specification calls for the old
   build's output, narrow your change; if it calls for yours, the old build was
   wrong there too, so report that instead of changing code.
5. **Keep it as a regression test.** Copy the fixture into the service's
   `testdata/` and have its test suite run
   `kavach replay <fixture> --bin <host command>`, which exits 0 on `fixed`.
   With the Go SDK, `kavachtest.Run` does the same inside `go test`.

## Building a feature

For a feature rather than an incident, the check is a **contract**: traffic
recorded on the build before the feature, the steps of it that reach the
feature, and invariants written from the specification (SPEC.md §6.4). The
`/kavach-implement` command ([commands/kavach-implement.md](commands/kavach-implement.md))
walks through this loop.

1. **Write the contract before any code.** Record traffic on the current build:
   realistic inputs for what exists, and inputs that reach the new feature.
   Declare invariants in the service's code from the specification alone, as
   an operator would state the feature's contract. Then
   `kavach contract init --spec SPEC.md --traffic traffic.kavach --feature-match '$.argv[0]=="NEWCMD"' --invariant NAME --invariant-source FILE`.
   A step that reads what a feature step wrote is a feature step too
   (`--feature-steps`).
2. **Check the contract on the current build.**
   `kavach contract check --old /tmp/old --new /tmp/old` must report
   `unreached@N` and nothing worse.
3. **Stop and ask a person to approve it.** Show `kavach contract show`. Never
   run `kavach contract approve` yourself.
4. **Implement, then check.**
   `kavach contract check --old /tmp/old --new /tmp/new --json`. Fix every
   `regression`, `still_failing`, `invariant_violated` and `variant_failed`;
   read every changed step against the specification.
5. **Stop when the rules say so.** Done at `pass`. When `streak` reaches 3 (the
   same outcome three checks in a row), or after 8 rounds, stop and report what
   fails. Never edit the contract to make a check pass; if it is wrong, say so.
6. **Report** the verdict, and each changed step with why the specification
   calls for it.

| Verdict | Meaning | What to do |
| --- | --- | --- |
| `pass` | Approved contract; no regressions; every feature step changed; invariants hold on the traffic and on every feature variant. | Report the changed steps. |
| `regression@N` | Step `N` is not a feature step, and its outputs changed. | Fix it, or say why the contract should mark it. |
| `unreached@N` | Feature step `N` produced the old build's outputs. | The feature is not wired in for that input. |
| `variant_failed(K)@N` | A variant of a feature step broke an invariant or failed. | Replay the saved variant; generalize. |
| `missing_invariant(X)` | The build does not declare invariant `X`. | Declare it as the specification states it. |
| `baseline_mismatch(V)` | `--old` does not replay the traffic. | Wrong old build, or the traffic is not from it. |
| `unapproved`, `stale_lock` | The build meets the contract, but no one approved it, or it changed since. | Ask the person. |

## Proactive exploration & rule checking

- For autonomous pre-incident bug hunting before any crash occurs, follow the `kavach-hunt` skill ([skills/kavach-hunt/SKILL.md](skills/kavach-hunt/SKILL.md)): set up drivers, write 3–5 doc-quoted invariants verified with `--mutate --strict-vacuous`, record seed capsules with `kavach dev`, run `kavach explore`, triage findings into `real_bug` / `rule_bug` / `intended` / `env/clock_rot`, and evolve seeds or oracles on clean runs.
- `kavach rules scan [--dir .] [--kinds schema,state,api,writes,docs,tests,clock,transport] [--json]` discovers invariant candidates, transport offset/async-emit hazards (`commit_without_cursor_rewind`, `async_emit_before_fallible_call`, `batch_framing_equivalence` candidates for Kafka batch consumers), and wall-clock expiry hazards (`wall_clock_expiry_condition`) across Go, TS/JS, Rust, Python, Ruby, SQL, OpenAPI, Proto, and Markdown.
- `kavach rules check <capsule>... --bin <host> [--mutate] [--strict-vacuous] [--json]` verifies `.kavach/invariants.yaml` rules — including `sinks:` metadata (`delivery`, `idempotent`, `dedup_key`), `causal_order`, `offset_safety`, `at_least_once_emit`, `retry_scope`-scoped `at_most_once_emit`, and metamorphic `batch_framing_equivalence` / `fault_absorption_equivalence` (`holds`/`violated`/`vacuous`, with non-absorbing or nondeterministic cases reported under `inconclusive`) — catching vacuous rules (`0` evaluated cases) and blind rules (`--mutate`).
- `kavach explore <capsule>... --bin <host> [--budget N] [--seed S] [--without kind,...] [--rebase-timestamps] [--known-findings FILE] [--out DIR] [--climb] [--climb-budget N] [--target novelty|margin|amplification] [--pool heap|fifo] [--max-amplification X] [--cover go|node|auto] [--causality] [--json]` hunts for bugs in a single build across gateway faults, `schrodinger` pre/post-commit outbound HTTP/RPC faults, `batch_commit_advance`, poll framing and order (`batch_merge`, `batch_split`, `batch_reorder`), clock jumps, duplicates, drops, reorderings, field mutations, optional SeedPool hill climbing (`--climb`), subprocess coverage (`--cover`, surfacing `uncovered_handlers`), amplification limits (`--max-amplification`), and prefix causality (`--causality`), emitting advisory health warnings (`low_effect_diversity`, `early_validation_discard`, `unexercised_rules`), auto-shrinking findings, and writing `<out>/exploration.json` + `finding-XX.kavach`.
- `kavach proxy` runs a zero-code local wire-protocol capture proxy for Postgres v3, Redis RESP2/3, and HTTP/1.1 emitting `KVRING02` / `.kavach` capsules.
- `kavach promote <capsule|bundle.kar>... [-o OUT]` promotes `.kavach` capsules or `.kar` bundles into deterministic regression fixtures with invariant verification.
- `kavach contract link` pipes Producer A's replayed outputs into Consumer B's replay to catch cross-service contract breaks.
- `kavach shrink <fixture> --bin <host> [--shrink-fields] [--causality] [--causality-points N] [--causality-branches N] [--causality-seed S] [--overlay-out FILE] -o minimal.kavach` delta-debugs (`ddmin`) a failing capsule to the smallest reproducing step/record prefix and optionally localizes `causality.jump.seq` (`kavach map ... --overlay FILE` highlights `root-cause seq`).
- `kavach findings list` / `kavach findings accept <signature> --reason "<why>"` records acknowledged baseline issues in `.kavach/known-findings.yaml`.
- `kavach report <exploration-or-diff.json> [--format md|pr|issue|json|card|png] [-o FILE]` renders Markdown/PR/issue summaries from `explore --json`, `diff --json`, or `compose explore --json`. `--format card` turns a diff report into a 1200x630 SVG verdict card (e.g. "Narrow fix rejected, 39 / 47 variants pass") that is safe to post: it shows the fixture's base name only, never host commands or paths. `--format png` (or `card` with `-o FILE.png`) renders the same card as a PNG with the site's fonts embedded (`internal/kreport/assets`, SIL OFL), for places that refuse SVG. `kavach diff --card FILE` writes the same card straight from a run, PNG when FILE ends in `.png`. SVG and PNG share one layout (`cardLayout` in `internal/kreport/card.go`).
- `kavach compose init|run|explore` orchestrates black-box Docker Compose fault injection (`kill`, `term`, `pause`, `partition`, `corrupt`, HTTP/TCP fault proxy with `.kavach` capture, and standalone `repro.sh` export), and with `workload.events` also varies batch size and event order (`batch=N`, `order=late|reverse|shuffle`). A failing baseline is a finding. A run listed under `inconclusive` proves nothing either way: its workload died, so fix the workload and never report the run as a bug or as a pass.
- `kavach live init|record|host` replays against a stack that is really running, for bugs that recorded database answers would hide. Fill in the reset, deliver and observe scripts, `record` a seed, then pass `--bin "kavach live host .kavach/live.yaml"` to `replay` or `explore`. Its `reset` wipes the stack before every replay: point it only at a disposable one.
- `kavach replay`, `kavach diff`, `kavach explore`, and `kavach contract check` support `--rebase-timestamps` to neutralize stale-capsule TTL rot (`clock_rot_warning`); `kavach diff` and `kavach contract check` also support `--strict-effect-order` to reject patches that swap intra-step gateway/output effect ordering (`reordered_effects@N`).
- `kavach replay --repeat N` and `kavach diff --repeat N` fail if any of the `N` runs fails, and report how many did (`repeat.failed` of `repeat.runs`). Use it when a failure is intermittent; one passing run proves nothing.
- Both `kavach diff` and `kavach explore` accept `--without <kind,...>` (e.g. `--without clock,batch_commit_advance`) to skip specific perturbation classes when debugging or isolating regressions.
- For Go `franz-go` Kafka consumers, use `kavachkgo.WrapCommitLoop` / `kavachkgo.WrapPollClient` backed by `kavachkgo.PartitionLedger` so real fetch-cursor, commit, seek, pause/resume, and rebalance semantics execute offline during replay.

## Verdicts

| Verdict | Meaning | What to do |
| --- | --- | --- |
| `fixed` | The recorded failure is gone, invariants hold, earlier steps match production, and every variant passes. | Done. |
| `variant_failed(K)@N` | The recorded incident passes, but variant `K` still fails at its input `N`. | Your fix is too narrow. Replay the saved variant. |
| `regressed(K)@N` | The recorded incident and its variants pass, but on regression variant `K` the new build's outputs at input `N` differ from the old build's (or it failed). | Your fix changed behaviour on an input like the failing one that the old build handled without failing. Replay the saved variant (`regressions.checks[].file`) on both builds with `--json`, and check which output the specification calls for before changing code. |
| `reordered_effects@N` | With `--strict-effect-order`, `--new` swapped the intra-step execution order of mutating gateway calls and emitted outputs at input `N` relative to `--old`. | Check cross-service causal ordering before reordering side effects, or declare an explicit `causal_order` invariant. |
| `unverified` | The recorded incident passes, but fewer than 10 variants reproduce it on the old build, or the journal recorded no failure (an explore finding) so no variants could be built. | Report it; do not claim the fix is verified. Record the failure on the old build to get a real verdict. |
| `still_failing@N` | The step of input `N` panicked or returned an error. | Keep working. |
| `invariant_violated(X)@N` | Declared invariant `X` broke after input `N`. | Your fix corrupted state. |
| `diverged@N` | A step before the failure produced different outputs from production. | Your fix changed behavior it should not have. |
| `nondeterministic@N` | The handler read time or randomness differently from the recording. | Read time and randomness only through `env`, in the same order. |
| `ok` | The fixture recorded no failure and replay matched. | Nothing to fix. |

`still_failing`, `invariant_violated`, `diverged` and `nondeterministic` from
`diff` refer to the recorded fixture; on a replayed variant they refer to the
variant.

Exit codes: `0` for `fixed` or `ok`, `1` for any other verdict, `2` for usage
errors, `3` when the fixture or binary cannot be used.

## Rules

- Never edit, regenerate or delete a fixture to make a test pass. A fixture is
  a record of what happened in production.
- Handlers must read the clock, random bytes, gateways and config, and emit
  effects, only through the env their SDK gives them (in Go, `env.Now()`,
  `env.Read()`, `env.Emit()`), never through the language's own clock or
  random generator, or by performing effects directly.
- Report the verdict exactly as Kavach prints it.

## Over MCP

`kavach mcp` serves the same loop as a Model Context Protocol server on
stdin/stdout. Register it with your client, e.g. for Claude Code:

```bash
claude mcp add kavach -- kavach mcp
```

(This repository's `.mcp.json` does the same with `go run ./cmd/kavach mcp`.)

| Tool | Arguments | Returns |
| --- | --- | --- |
| `kavach_list_incidents` | `dir` (default: working directory) | every `*.kavach` under it, with the recorded failure's kind, seq and message |
| `kavach_replay` | `fixture`, `bin` (default `$KAVACH_BIN`), `invariants`, `rebase_timestamps`, `include_steps` | `verdict`, `passed`, `detail`, `recorded_failure`, `warnings` (including `clock_rot_warning`) |
| `kavach_time_travel` | `fixture`, `bin` (default `$KAVACH_BIN`), `until`, `probes`, `include_steps` | `verdict`, `passed`, `until`, `held_at_seq`, and `probes` with each probe's outcome and outputs |
| `kavach_diff` | `fixture`, `old`, `new`, `invariants`, `variants` (default 10), `regressions` (default 48, 0 skips), `without`, `strict_effect_order`, `rebase_timestamps`, `keep` | `verdict`, `passed`, `warnings`, `effect_order_diffs`, old/new replays, `variants`, and `regressions` |
| `kavach_contract_show` | `dir` (default `./contract`) | the contract, every input with the feature steps marked, and the lock |
| `kavach_contract_check` | `dir`, `new`, `old`, `no_variants`, `strict_effect_order`, `rebase_timestamps` | `verdict`, `passed`, and `report`: changed and unreached steps, variant failures, `round` and `streak` |
| `kavach_map` | `spec`, `fixtures`, `bin`, `new`, `diffs`, `overlays`, `out`, `max_data`, `title`, `include_model` | lean map summary (`nodes`, `edges`, `flows`, per-fixture `runs`/`first_failure`, `stats`, optional `out_path`/`html_bytes`), or full `model` when `include_model: true` |
| `kavach_explore` | `fixtures`, `bin`, `invariants`, `known_findings`, `budget`, `seed`, `without`, `rebase_timestamps`, `out`, `no_shrink`, `shrink_fields`, `climb`, `climb_budget`, `target`, `pool`, `max_amplification`, `cover`, `causality` | `passed`, `schedules_run`, `new_findings`, `pre_existing_findings`, `climb`, `coverage`, `uncovered_handlers`, `warnings`, `findings` with kind, retry domain, hits, hops, causality, steps, and saved shrunk capsules |
| `kavach_shrink` | `fixture`, `bin`, `invariants`, `out`, `shrink_fields`, `causality`, `causality_points`, `causality_branches` | `reduced`, original vs shrunk steps/records/evaluations, optional `causality` (`jump.seq`), and written fixture path |
| `kavach_rules_check` | `fixtures`, `bin`, `invariants`, `mutate`, `strict_vacuous` | `passed`, per-rule vacuity status (`holds`, `vacuous`, `violated`), and mutation catch rates |

There is no tool to approve a contract: a person does that.

When a newer kavach release exists, the server says so once per session: in
the `initialize` instructions, as a `warning` log notification, and as a
second text block on the first tool result (`structuredContent` is never
changed). Mention it to the person with the upgrade command it gives; do not
run the upgrade yourself. The check asks GitHub at most once a day, never
blocks a request, and is off for dev builds, when `CI` is set, and with
`KAVACH_NO_UPDATE_CHECK=1` or `DO_NOT_TRACK=1`.

A verdict that is not a pass is a normal tool result; `isError` is set only
when a tool could not run (missing file, a host command that does not start as a host).
