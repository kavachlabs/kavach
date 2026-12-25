# Triage & Evolution Reference (`kavach-hunt`)

Detailed decision rules for triaging `kavach explore` findings, validating invariants, and evolving a clean run.

## 1. The 4-Bucket Triage Gate

Every finding emitted by `kavach explore` (or `kavach_explore`) must be assigned to exactly one bucket before any bug report or code change.

### Bucket 1: `real_bug`

**Criteria (all must hold):**
1. The input payload and sequence are valid according to the project's docs, API schema, or protocol specification.
2. You can trace at least one real external/public caller path reaching the failing state (no artificial internal-helper state violating caller pre-seeding; see `../kavach-setup/SKILL.md` § Service-Boundary Rules).
3. The observed behaviour contradicts a quotable sentence in the docs, a type/code invariant, or a validated `.kavach/invariants.yaml` rule.
4. Replaying the shrunk capsule against the unpatched build reproduces the failure deterministically (`kavach replay <capsule> --bin <cmd>` exits 1 with the same signature).

**Actions:**
1. Shrink the finding to its minimal reproducing prefix and payload:
   ```bash
   kavach shrink <finding.kavach> --bin <host-cmd> --shrink-fields -o <finding.shrunk.kavach>
   ```
   (Or via MCP: `kavach_shrink` with `fixture`, `bin`, `shrink_fields: true`, `out`.)
   If `kavach shrink --causality --json` is supported (`kavach >= 0.7`), pass `--causality` (and optionally `--overlay-out causality.overlay.json`, then `kavach map <map.json> <finding.kavach> --overlay causality.overlay.json -o map.html`) to inspect `causality.jump.seq` and see which earlier step introduced the latent corruption before the final crash/violation. (Via MCP: `kavach_shrink` with `causality: true`.)
   Note that `inconclusive` entries from `fault_absorption_equivalence` / `batch_framing_equivalence` (surfaced under `informational` in `kavach explore`, or `inconclusive` in `kavach rules check`) are non-fatal diagnostics (e.g., `fault_not_absorbed`), never automatic `real_bug` violations unless a documented retry guarantee promises absorption.
2. Inspect the shrunk trace so you understand the exact root cause:
   ```bash
   kavach inspect <finding.shrunk.kavach> --full
   ```
3. Keep the reproducer permanently in `testdata/`:
   ```bash
   kavach promote <finding.shrunk.kavach> -o testdata/
   ```
4. **Do not edit the service code** unless the user asked you to fix bugs found during the hunt. When asked to fix, hand the shrunk `.kavach` capsule to `kavach-fix` (`kavach diff ... --variants 25` must report `fixed`).

---

### Bucket 2: `rule_bug`

**Criteria:**
- The service behaved within its real contract, and the failure came from an inaccurate rule or missing metadata in `.kavach/invariants.yaml`.
- **Audit trigger (>10% or baseline failure):** *If a newly written rule fails on more than 10% of schedules or on baseline traffic, audit the rule before blaming the service.*

**Common `rule_bug` causes and fixes:**
- **False duplicate on an idempotent sink:** The downstream store deduplicates on a transaction/event key (e.g. Postgres `ON CONFLICT`, ClickHouse `ReplacingMergeTree`, Redis `SET NX`), so `rebalance_redelivery` / `broker_duplicate` legitimately re-emits identical bytes.
  - *Fix:* Add top-level `sinks:` metadata (`delivery: at_least_once`, `idempotent: true`, `dedup_key: $.id`) and switch blanket `at_most_once_emit` to `at_least_once_emit` (`consistent_payload_on_retry: true`) or `retry_scope: in_process`.
- **`causal_order` on a fire-and-forget or conditional step:** `require_before_present: true` failed on a step where `before` only fires conditionally, or `after` is legitimately emitted independently.
  - *Fix:* Narrow `key` scoping, set `require_before_present: false` when appropriate, or split into separate per-command rules.
- **Timestamp/UUID drift in `consistent_payload_on_retry`:** Redeliveries legitimately regenerate `traced_at` / `emitted_at` fields.
  - *Fix:* Add non-semantic metadata paths to `ignore_fields: [$.traced_at]`.
- **Wrong `field` JSONPath or `sink` pattern:** `non_negative` or `conservation` matched an unrelated sink or unit mismatch.

After fixing `.kavach/invariants.yaml`, immediately run:
```bash
kavach rules check .kavach/capsules/*.kavach --bin <host-cmd> --mutate --strict-vacuous --json
```
and re-run `kavach explore`.

---

### Bucket 3: `intended`

**Criteria:**
- The docs, error comments, OpenAPI spec, or an existing test explicitly state that the observed rejection, status code, error, or drop is intended (for example, rejecting invalid combinations with an explicit domain error, or dropping expired messages past a documented SLA window).

**Actions:**
1. Record the finding in `.kavach/known-findings.yaml` with an explicit citation so future `kavach explore` runs classify it as `pre-existing` instead of failing CI:
   ```bash
   kavach findings accept "<exact-signature>" --reason "Intended per <doc/file:line or test name>"
   ```
2. Verify with `kavach findings list` and re-run `kavach explore` to confirm `new_findings: 0` for that signature.

---

### Bucket 4: `env/clock_rot`

**Criteria:**
- Replay warns `clock_rot_warning` because a capsule recorded days/weeks ago now fails wall-clock TTL checks (`time.Since(event.CreatedAt) > window`).
- A host command or external tool (`go`, `node`, coverage collector) failed to start or is missing from `PATH`.
- Explore warns `batch_format_unsupported`: the host cannot read `kafka-batch:<topic>` inputs, so merged and reordered polls were not tested. Decode them in the host (`INTEGRATING.md` § Kafka inputs), then re-run.
- The harness wrapped an internal function without caller-enforced setup, creating impossible states (e.g., nil maps or uninitialized structs that external callers always populate).

**Actions:**
- **Clock rot:** Rerun with `--rebase-timestamps` (`kavach explore ... --rebase-timestamps`, `kavach replay ... --rebase-timestamps`) or virtualize the clock call flagged by `kavach doctor` / `kavach rules scan --kinds clock` through `env.Now()`.
- **Harness / environment issue:** Fix the harness boundary or local tooling and rerun. Never report `env/clock_rot` findings as bugs in the service.

---

## 2. New vs Pre-Existing & Upstream Issue Check

1. **Local history check:** Check `findings[].status` (`new` vs `pre-existing`) in `kavach explore --json` output and inspect `kavach findings list --json`.
2. **Repository & issue check:** Before reporting a `real_bug` as newly discovered:
   - Check `git log -n 30 --oneline` to confirm the code under test is current `main` / target commit.
   - Search open and closed upstream issues for the failing symbol, error string, or mechanism:
     ```bash
     # Rate-limited GitHub Search API (works without a token):
     curl -fsSL "https://api.github.com/search/issues?q=repo:<OWNER>/<REPO>+<keyword>"
     ```
     (Or use `gh issue list -R <OWNER>/<REPO> --state all --search "<keyword>"` if `gh` is authenticated.)
3. **Upstream filing policy:**
   - **Never file upstream issues or PRs unless the user explicitly asks.**
   - When the user asks to report a finding upstream:
     - Read the repository's `CONTRIBUTING.md`, `SECURITY.md`, issue templates, and any AI-contribution policy (many projects forbid AI-written issue text or require human review).
     - Route potential security vulnerabilities through the project's private security advisory channel, never a public issue.
     - Include only verified facts: commit SHA, minimal reproducer capsule/steps, exact expected doc sentence vs actual output.

---

## 3. Evolving After a Clean Run

When `kavach explore` reports `passed: true` (`new_findings == 0`), inspect the report fields in order:

| Signal in `exploration.json` | What it means | Concrete next action |
| --- | --- | --- |
| `warnings[].code == "early_validation_discard"` | Over 50% of `field` schedules failed input validation before running any mutating gateway call. | Record richer valid seed capsules with `kavach dev` containing valid foreign keys, enum values, and non-trivial batches so mutations explore deeper branches. |
| `warnings[].code == "low_effect_diversity"` | Fewer than 20% of schedules changed the effect timeline relative to baseline. | Record capsules covering different command types, conditional branches, and error-recovery paths; increase `--budget` or run `--climb --target novelty`. |
| `warnings[].code == "unexercised_rules"` or `invariant_stats[].status` in `["vacuous", "not_exercised"]` | One or more `.kavach/invariants.yaml` rules saw 0 matching steps/sinks across exploration. | Record a capsule hitting that sink/topic with `kavach dev`, or fix a typo in the rule's `sink` / `source` / `key`. |
| `uncovered_handlers` (under `--cover`, `kavach >= 0.7`) | Specific handler functions in the service binary were never executed during replay. | Inspect those functions, write a request/event sequence that reaches them, and record a new capsule with `kavach dev`. |
| Clean run + diverse effects + exercised rules | Existing oracles did not fail on current seeds. | Add a **new invariant** on the same code (e.g., `causal_order`, `offset_safety`, `conservation`, `batch_framing_equivalence`, `fault_absorption_equivalence`, or `work_amplification` via `--max-amplification`). |

### Two-Round Pivot Rule

Track coverage (`uncovered_handlers`, `invariant_stats[].cases`) and distinct effect signatures across rounds:
- Round 1 clean -> fill the biggest gap above and/or add a new oracle.
- Round 2 clean with **flat coverage** (no new handlers reached, no previously vacuous rules exercised) -> **pivot** to another handler, endpoint, Kafka consumer, or workflow engine in the codebase.
