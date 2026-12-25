---
name: kavach-hunt
description: >
  Run an autonomous pre-incident bug-hunting campaign on a stateful service
  before a crash occurs in production: audit drivers, write 3-5 doc-quoted
  invariants in `.kavach/invariants.yaml` and falsify them with
  `kavach rules check --mutate --strict-vacuous`, record real seed flows with
  `kavach dev`, run `kavach explore` (and `kavach_explore`) across retries,
  faults, clocks, and multi-hop hill-climbing, triage every finding through a
  4-bucket gate, and evolve seeds/oracles on clean runs. Use when asked to hunt,
  audit, or proactively test a queue consumer, webhook handler, payment/ledger
  pipeline, or state machine for latent retry, duplicate-emit, offset-skip, or
  pre/post-commit bugs with no pre-existing `.kavach` incident fixture. Not for
  fixing an already-recorded incident (use kavach-fix), building a contract-first
  feature (use kavach-implement), or verifying another agent's patch (use
  kavach-verify).
compatibility: Requires the `kavach` CLI on PATH (or `kavach mcp` registered).
metadata:
  version: "0.8.0"
---

# Hunt for Latent State Bugs with Kavach (`kavach-hunt`)

This skill drives an autonomous **pre-incident** bug-hunting campaign (adapted from Ephyra's systematic testing workflow to Kavach's deterministic record/replay engine). The goal is real, minimized `.kavach` reproducers for bugs that break a documented or code-proven guarantee — not speculative alerts and not unverified code edits.

Use both the `kavach` CLI and the `kavach mcp` tools (`kavach_rules_check`, `kavach_explore`, `kavach_shrink`, `kavach_replay`, `kavach_map`).

## Hard Rules

1. **Never edit, regenerate, or delete a `.kavach` fixture** to make a check pass.
2. **Never weaken an invariant or silence a rule** to get a clean run. Only use `kavach findings accept` for genuinely `intended` behaviour backed by docs or existing tests.
3. **Never change code under test without a failing capsule first.** If the user asks you to fix bugs you find, hand off each triaged `real_bug` capsule to `kavach-fix` (or fix only after reproducing the failure deterministically — no reproducer, no fix).
4. **Never run `kavach contract approve`** or alter an approved `contract/`.
5. **Never file issues or PRs upstream unless the user explicitly asks.** When they do, follow the repository's `CONTRIBUTING.md`, issue templates, and AI disclosure policy, and report potential security vulnerabilities privately through the project's security channel.
6. **Report results exactly as Kavach prints them:** exact `schedules_run`, `passed`, `findings[].signature`, `findings[].kind`, `findings[].retry_domain`, and saved capsule paths.

---

## Workflow

### Step 1: Set up (`kavach init` / `kavach doctor` / wrap drivers)

Follow [`../kavach-setup/SKILL.md`](../kavach-setup/SKILL.md) to prepare the service if it is not already wired for Kavach replay:

```bash
kavach init
kavach doctor
kavach rules scan --dir . --kinds transport,clock
```

- Always wrap drivers at the **outermost service boundary** (HTTP/gRPC router, Kafka `PartitionConsumer` commit loop via `kavachkgo.WrapCommitLoop` / `WrapPollClient`, or worker entrypoint) so caller-enforced validation and pre-seeding run on replay. Never fuzz or harness an internal helper directly unless you can prove external traffic reaches the failing state.
- For Go/Node services without SDK driver wrapping yet, or to isolate a non-Go/TS service, follow `kavach-setup` Mode 2 (`kavach-host` harness) or capture Postgres/Redis/HTTP traffic with `kavach proxy`.
- If you intend to run coverage-guided exploration (`--cover go`, requires `kavach >= 0.7`), build the host binary with coverage instrumentation:
  ```bash
  go build -cover -o /tmp/svc-cover ./cmd/<service>
  ```

### Step 2: Decide what correct means BEFORE exploring (doc-quoted oracles)

Do not start `kavach explore` with empty rules or blind heuristics. Decide what the service promises before perturbing anything:

1. **Scan for signals:**
   ```bash
   kavach rules scan --dir . --kinds all --json
   ```
   Read the project's `README.md`, `SPEC.md` / design docs, OpenAPI / SQL schemas, existing tests, and handler source code.
2. **Write 3–5 invariants into `.kavach/invariants.yaml`:**
   Choose the 3–5 places where a state, retry, or ordering bug would hurt most (see [`../kavach-invariants/SKILL.md`](../kavach-invariants/SKILL.md) for `sinks:` metadata, the Mandatory 4-Question Check, and all declarative rule kinds).
   **Every invariant must cite an exact `file:line` or doc sentence** proving why the service promises it.
3. **Publish your property list before running exploration:**
   Show the list to the user; if running unattended without a user present, write it to `.kavach/plan/hunt.md` with:
   - Invariant `name` and `kind`
   - Exact source citation (`path/to/file.go:123` or verbatim quote from `docs/...`)
   - Target endpoint, topic, or consumer loop

   Example `.kavach/plan/hunt.md` table:
   ```markdown
   | Invariant | Kind | Source Citation | Target |
   | --- | --- | --- | --- |
   | `no_skipped_uncommitted_offset` | `offset_safety` | `consumer.go:92` & README ("at-least-once per partition") | `kafka:events` |
   | `enriched_before_api_triggers` | `causal_order` | `docs/architecture.md`: "Enriched events must land before advance billing triggers" | `kafka:events_enriched -> kafka:events_charged_in_advance` |
   | `balances_non_negative` | `non_negative` | `ledger/account.go:44` ("Debit rejects amount > available") | `pg:exec` (`$.balance_cents`) |
   ```

4. **Falsify every invariant first** (after recording seed capsules in Step 3):
   ```bash
   kavach rules check .kavach/capsules/*.kavach --bin /tmp/svc --mutate --strict-vacuous --json
   ```
   (Or call the `kavach_rules_check` MCP tool with `mutate: true, strict_vacuous: true`.)
   Fix any `vacuous`, `not_exercised`, or `blind` rule before trusting exploration results.

### Step 3: Record seed capsules (`kavach dev`)

`kavach explore` mutates existing `.kavach` capsules. Every endpoint, topic, or consumer path touched by your `.kavach/invariants.yaml` rules needs at least one recorded seed capsule:

```bash
kavach dev --cmd "go run ./cmd/<service>" --out .kavach/capsules/
# Send realistic multi-step requests / events covering each target flow, then stop cleanly (Ctrl-C)
```

Seed quality rules:
- **Prefer multi-step sequences over single isolated calls:** e.g. create account -> credit -> partial transfer -> retry, or a multi-record Kafka batch where record 1 succeeds and record 2 hits a transient dependency failure.
- **Cover every rule target:** if an invariant watches `kafka:dead_letter` or a refund endpoint, record at least one capsule exercising that flow so `kavach rules check --strict-vacuous` sees non-zero evaluated cases.
- **Keep baseline clean:** replay each seed with `kavach replay <capsule> --bin /tmp/svc` and `kavach rules check` so you know baseline traffic passes with `ok`.

If a bug may live in the real database or between services, recorded answers will hide it. Use `kavach live init` to drive the running (disposable) stack, `kavach live record` for the seed, and `--bin "kavach live host .kavach/live.yaml"` in the steps below.

### Step 4: Run `kavach explore` (baseline sweep -> hill-climbing, coverage, causality)

1. **Standard exploration sweep:**
   ```bash
   kavach explore .kavach/capsules/*.kavach --bin /tmp/svc --out .kavach/explore --json
   ```
   (Or call the `kavach_explore` MCP tool with `fixtures`, `bin`, `out`.)
   Note that `kavach explore` defaults `--seed 1` for reproducible runs; run additional seeds (`--seed 2`, `--seed 3`) or higher `--budget` once the initial pass stabilizes.

2. **Targeted exploration modes** *(requires `kavach >= 0.7`; check `kavach explore --help` first and skip any flag that is unknown on your installed binary)*:
   - **Hill-climbing (`--climb`)** across multi-hop compound schedules (tune with `--climb-budget N`, `--pool heap|fifo`, `--max-amplification X`):
     ```bash
     kavach explore .kavach/capsules/*.kavach --bin /tmp/svc --climb --target margin --out .kavach/explore-margin --json
     kavach explore .kavach/capsules/*.kavach --bin /tmp/svc --climb --target novelty --out .kavach/explore-novelty --json
     kavach explore .kavach/capsules/*.kavach --bin /tmp/svc --climb --target amplification --max-amplification 2.0 --out .kavach/explore-amp --json
     ```
   - **Coverage-guided exploration (`--cover go|node|auto`)** to surface `uncovered_handlers` and boost novelty:
     ```bash
     kavach explore .kavach/capsules/*.kavach --bin /tmp/svc-cover --climb --target novelty --cover go --out .kavach/explore-cover --json
     ```
   - **Causal prefix localization (`--causality`)** to pinpoint the step (`causality.jump.seq`) where failure probability jumps (or run `kavach shrink <finding.kavach> --bin /tmp/svc --causality --overlay-out causality.overlay.json` and highlight `root-cause seq` in `kavach map --overlay causality.overlay.json`):
     ```bash
     kavach explore .kavach/capsules/*.kavach --bin /tmp/svc --climb --causality --out .kavach/explore-causal --json
     ```

3. **Render a readable summary** when needed:
   ```bash
   kavach report .kavach/explore/exploration.json --format md
   ```

### Step 5: Triage every finding through the 4-bucket gate

Never report raw `kavach explore` findings unvetted. Classify **every** finding into one of four buckets (see [`references/triage.md`](./references/triage.md) for the full procedure, caller-reachability proof, and issue-search checklist):

| Bucket | Signs | Action |
| --- | --- | --- |
| `real_bug` | Input is valid per docs/schema, external callers can reach it, and the result contradicts a quotable doc sentence, code assertion, or validated invariant. | Minimize with `kavach shrink` (`kavach_shrink`), verify replay on unpatched code, preserve the shrunk `.kavach` capsule (`kavach promote <capsule> -o testdata/`), and report with citation + repro command. |
| `rule_bug` | The invariant YAML, `sinks:` metadata (`delivery`, `idempotent`, `dedup_key`), `retry_scope`, `ignore_fields`, or JSONPath misstates the real contract. | Fix `.kavach/invariants.yaml`, re-verify with `kavach rules check --mutate --strict-vacuous`, and re-run `kavach explore`. |
| `intended` | Docs, spec comments, or existing tests explicitly require or allow this error/drop/retry behaviour. | Acknowledge narrowly with `kavach findings accept "<signature>" --reason "<doc or test citation>"` so future runs mark it `pre-existing`. |
| `env/clock_rot` | Triggered by `clock_rot_warning`, stale capsule timestamps, missing external tool, or an internal-helper harness lacking caller pre-seeding. | Rerun with `--rebase-timestamps` (for clock rot) or fix the harness/environment; do **not** report as a service bug. |

**Mandatory audit heuristic:**
> **If a newly written rule fails on more than 10% of schedules or on baseline traffic, audit the rule before blaming the service.** Re-read the docs and downstream sink semantics before assuming the handler is broken.

Before reporting any `real_bug`:
- Check `status` (`new` vs `pre-existing`) against `.kavach/known-findings.yaml` (`kavach findings list`).
- Search the project's existing open and closed issues (and recent commits) to confirm it is not already tracked or fixed on `main`.
- Ensure the failing capsule is minimized cleanly:
  ```bash
  kavach shrink .kavach/explore/finding-01.kavach --bin /tmp/svc --shrink-fields -o .kavach/explore/finding-01.shrunk.kavach
  ```
  (Or call `kavach_shrink` via MCP.)

### Step 6: A clean run is a reason to evolve, not to stop

When `kavach explore` finishes with `passed: true` (zero `new` findings), do **not** declare the service bug-free and exit:

1. **Inspect diagnostics in the JSON report:**
   - `warnings`: look for `low_effect_diversity`, `early_validation_discard`, and `unexercised_rules`.
   - `uncovered_handlers` (when `--cover` is enabled): handlers and lines never executed across all schedules.
   - `invariant_stats`: rules with `status: "vacuous"` / `"not_exercised"` or low `cases` counts.
2. **Record new edge-case capsules with `kavach dev` aimed at the gaps:**
   - If `early_validation_discard` fires, field mutations are failing shallow request parsing before reaching business logic — record seeds with valid enums, realistic IDs, and rich multi-record batches.
   - If `low_effect_diversity` fires or `uncovered_handlers` lists critical code paths, record capsules targeting those specific endpoints, error branches, and state transitions.
3. **Add a new invariant on the same code:**
   Adding a fresh oracle (e.g., `causal_order`, `offset_safety`, `conservation`, `at_least_once_emit`, or metamorphic `batch_framing_equivalence` / `fault_absorption_equivalence`) regularly catches bugs on the first run that existing oracles miss even with 5x the budget.
4. **Pivot after two clean rounds with flat coverage:**
   If two consecutive rounds produce 0 new findings and neither `uncovered_handlers` nor exercised `invariant_stats` improves, pivot to another handler, queue consumer, or subsystem.

---

## Report Format

End every hunting campaign with a structured report containing:

1. **Properties Written & Sources:** Each rule in `.kavach/invariants.yaml`, its exact `file:line` or doc quote, and its `kavach rules check --mutate` status.
2. **Schedules & Coverage:** Seed capsules used, `schedules_run` (standard + `--climb` modes if supported), coverage summary / top `uncovered_handlers`, and any health `warnings` resolved.
3. **Findings, Verdicts & Triage Bucket:** Every unique finding (`signature`, `kind`, `retry_domain`, `hops` / `causality.jump.seq` if present, `new` vs `pre-existing`), its assigned triage bucket (`real_bug`, `rule_bug`, `intended`, `env/clock_rot`), and issue-search status.
4. **Reproducers:** Exact shrunk `.kavach` capsule paths (or `testdata/*.antibody.kavach` from `kavach promote`) and `kavach replay <capsule> --bin <host-cmd>` commands.
5. **What to Hunt Next:** Uncovered handlers, unexercised rules, or adjacent subsystems to target next.
