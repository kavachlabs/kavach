# Transport-Fidelity Replay, Sink Semantics, and Causal Contracts (v0.5 Design Spec)

- **Status:** Implemented (v0.5.0 — validated end-to-end against `getlago/lago#894` (`030afa21` vs `4c2c32d2`); motivated by field validation on `getlago/lago#888`, `#889`, `#890`, `#893`, `#894` and `openmeterio/openmeter#5672`/`#5673`, `#5674`/`#5675`)
- **Target Packages:** `sdk/kavach-go/adapters/kavachkgo`, `replay/`, `internal/kconfig`, `internal/onboard`, `internal/kreport`, `cmd/kavach`, `skills/kavach-setup`, `skills/kavach-invariants`
- **Compatibility:** Preserves `journal` format `0.2`, existing `kavachkgo.BatchConsumer` / `RecordConsumer` APIs, and zero-dependency YAML parsing in `internal/kconfig`

---

## 1. The "Why" — Field Evidence from `getlago/lago#890` and Product Implications

### 1.1 What Actually Happened in the Field

During Wave 1 upstream bug hunting with Kavach `v0.4.0`, `kavach explore` injected a transient `redis:zadd` failure followed by simulated redelivery against Lago's `events-processor` (`showcase/lago`). That fault-injection trace surfaced `getlago/lago#890` (`EventProcessor.processEvent` starting `ProduceEnrichedEvent` and `ProduceChargedInAdvanceEvent` inside an `errgroup` before `HasPayInAdvanceCharge` and `FlagSubscriptionRefresh` finish).

Lago maintainer `@vincent-pochet` merged our companion precision fix (`getlago/lago#889`) and investigated `#890`. His response gave Kavach one of the clearest possible product lessons:

1. **Fault injection hit a real bug seam that unit tests missed.** He explicitly noted: *"Thanks again for the fault-injection work: it led us to the real problem."*
2. **Downstream deduplicates intentionally.** `events_enriched` writes into a ClickHouse `ReplacingMergeTree` keyed on `transaction_id`, and `lago-api`'s pay-in-advance consumer skips events when a fee with the same `pay_in_advance_event_transaction_id` already exists. Duplicate Kafka emits on retry do **not** cause double billing.
3. **Causal ordering is a hard cross-service invariant.** `ProduceEnrichedEvent` **must** be emitted before `ProduceChargedInAdvanceEvent` and `FlagSubscriptionRefresh` (`redis:zadd`), because both trigger `lago-api` to compute usage that must already include the enriched event. Moving `ProduceEnrichedEvent` after those steps — the exact fix our `showcase/lago/fix.patch` proposed and Kavach `diff` certified as `fixed` — would expose downstream usage computation to missed/racy reads or lost enriched events.
4. **The real P0 production bug was one layer higher — silent data loss in the Kafka consumer commit loop.** In `events-processor/config/kafka/consumer.go:92-104` (`PartitionConsumer.processRecordsAndCommit`), leaving a retryable record uncommitted skips committing its offset via `findMaxCommitableRecord`, **but nothing rewinds `franz-go`'s fetch cursor**. The next `PollFetches` batch on the same partition succeeds and calls `CommitRecords`, committing **past** the failed offset and silently dropping the retryable record unless a rebalance or restart happens first.

```mermaid
flowchart LR
    B1["Batch 1 polled (offsets 10, 11)"] --> P10["Offset 10 succeeds"]
    B1 --> P11["Offset 11 fails retryably"]
    P10 --> C10["CommitRecords commits offset 10 (committed = 11)"]
    P11 --> NOSEEK["Fetch cursor stays at 12 (no SetOffsets rewind)"]
    NOSEEK --> B2["Next poll returns Batch 2 (offset 12)"]
    B2 --> P12["Offset 12 succeeds"]
    P12 --> C12["CommitRecords commits offset 12 (committed = 13) -> OFFSET 11 SILENTLY LOST"]
```

### 1.1.2 Follow-Up Empirical Validation (`getlago/lago#893` + `#894` & `openmeterio/openmeter#5672`/`#5673`)

Two subsequent real-world maintainer responses sharp-tested our diagnosis against production fixes:

1. **Lago `ING-943` (`#893` + `#894`) vs. Kavach `v0.4.0`:**
   - **PR `#893`** moved `HasPayInAdvanceCharge` before `ProduceEnrichedEvent`, preserved causal order (`ProduceEnrichedEvent` → `ProduceChargedInAdvanceEvent` → `FlagSubscriptionRefresh`), and introduced an in-memory `pipeline.Progress` bitmask (`StepEnriched`, `StepChargedInAdvance`, `StepFlagged`).
   - **PR `#894`** fixed the consumer offset-skip bug **not** by calling `SetOffsets` to rewind, but by switching `PartitionConsumer.processRecordsAndCommit` to **pause partition fetches (`PauseFetchPartitions`) during retry**, retry only pending records/steps in-place on the same `RecordBatch`, commit only completed prefixes (`lastRecordBefore`), and exit without committing on partition revocation (`defer ResumeFetchPartitions`).
   - Replaying the real `01_non_atomic_retry_double_charge.kavach` capsule (`2026-11-25`) against compiled host binaries for `#894` uncovered **two additional Kavach failures**:
     - **`on_error_emit_count: 0` false-rejected a correct saga:** Under `showcase/lago/.kavach/invariants.yaml`, `kavach diff` failed at step `21` (`variant_failed(1)@21`) because step `21` emitted `events_charged_in_advance` before `redis:zadd` (`FlagSubscriptionRefresh`) failed — even though `#894` emitted **zero duplicates** across in-process retries. Switching to deduplication-only invariants passed `64/64` variants (`fixed`, `11/11` regressions pass) in-process.
     - **Wall-clock capsule rot:** Replaying the 6-day-old (`2026-11-25`) capsule on `2026-12-01` hit `time.Since(event.IngestedTime()) < b.maxRetryAge` (`12h` default) in `pipeline/records.go`, immediately expiring the event to `kafka:events_dead_letter` instead of exercising PR `#894`'s retry path (`Progress` was dropped). Passing `LAGO_EVENTS_PROCESSOR_RETRY_MAX_AGE=8760h` restored the retry behavior.
2. **OpenMeter `#5672` / `#5673` (`OM3`) vs. `#5674` / `#5675` (`OM2`):**
   - Maintainer `@GAlexIHU` closed `#5672` / `#5673` (`NOT_PLANNED`) as **working as intended**: internal `credit/engine.Run` requires callers to pre-seed `0.0` balances for future grants in `startingSnapshot.Balances`, so invoking `engine.Run` directly with an empty balance map broke an undocumented caller precondition.
   - By contrast, `#5674` / `#5675` (`OM2`, entered via the public `GetEntitlementBalanceHistory` boundary against real Postgres) had no synthetic caller precondition issue and remained open.

### 1.2 Root-Cause Diagnosis Inside Kavach `v0.4` (Six Architectural Gaps)

#### Gap 1: Harness Boundary Bypass (`sdk/kavach-go/adapters/kavachkgo/kgo.go`)
- `BatchConsumer.Run` (`kgo.go:354-360`) short-circuits `ConsumerGroup.Start`, feeding single records directly from Kavach's replay loop into `cfg.ProcessRecords` (`pipeline.ProcessRecords`).
- `PartitionConsumer.consume`, `processRecordsAndCommit`, and `findMaxCommitableRecord` in Lago's `events-processor/config/kafka/consumer.go` never executed during replay.
- `Client.CommitRecords` (`kgo.go:97-105`) is a silent no-op (`if c.isOffline() { return nil }`) and `PollRecords`/`PollFetches` (`kgo.go:108-121`) return `nil`.
- **Consequence:** Kavach tested a *synthetic* retry assumption ("an uncommitted record will be redelivered") instead of Lago's *actual* consumer loop ("an uncommitted record advances past the failed offset on the next batch").

#### Gap 2: Strictly-Once Fallacy (`internal/kconfig/kconfig.go`)
- Kavach `v0.4` provides seven declarative invariant kinds (`at_most_once_emit`, `anti_lobotomy`, `non_negative`, `conservation`, `sometimes`, `eventually`, `value_keep`) with no way to describe **sink delivery semantics** (`at_least_once` vs `at_most_once`, `idempotent: true`, `dedup_key`).
- In `showcase/lago/.kavach/invariants.yaml`, the service declared `at_most_once_emit` (`on_error_emit_count: 0`) on `kafka:events_enriched` and `kafka:events_charged_in_advance`.
- **Consequence:** Kavach flagged benign at-least-once retries against a ClickHouse `ReplacingMergeTree` sink as errors while failing to model payload consistency or no-skip offset guarantees.

#### Gap 3: Unmodeled Intra-Step Causal Effect Ordering (`replay/replay.go`, `replay/driver.go`, `replay/invariants.go`)
- `replay.step` (`replay/replay.go:230-238`) splits intra-step activity into `reads []journal.Record` (which holds mutating `Gateway` calls like `redis:zadd` and `pg:insert`) and `outputs []kavach.Output` (`kafka:*`), discarding their relative execution order even though:
  - the journal records already carry monotonic `Seq` numbers, and
  - the `kavach-host` protocol (`replay/driver.go:582`: `case "emit", "clock", "rand", "gateway", "config":`) receives both in exact execution order.
- Neither `kavach diff` nor `.kavach/invariants.yaml` checks whether `--new` swapped the relative order of two side effects.
- **Consequence:** An AI coding agent optimizing for `kavach diff == fixed` reordered `kafka:events_enriched` *after* `redis:zadd` (even documented explicitly in `sdk/kavach-go/adapters/kavachredis/redis_test.go:331`: `// Patched Lago L1 order: Redis ZADD Gateway BEFORE Kafka Output!`), breaking Lago's cross-service causal contract while Kavach reported `fixed`.

#### Gap 4: Blind Spots in `kavach explore` and `kavach rules scan`
- `kavach explore` (`replay/explore.go`, `replay/fault_variants.go`) mutates single steps (`drop`, `duplicate`, `move`, `field`, `clock`, `gateway_fault`), but never injects a multi-record batch partial failure followed by a succeeding next batch on the same partition (`batch_commit_advance`) or a partition rebalance rewind.
- `kavach rules scan` (`internal/onboard/rules_scan.go`) scans 7 kinds (`schema`, `state`, `api`, `writes`, `docs`, `tests`, `clock`) with zero detection for consumer-commit-without-rewind hazards or async-emit-before-fallible-check ambiguity.

#### Gap 5: Internal-Function Entrypoint & Caller-Precondition Fallacy
- Wrapping or unit-testing an internal engine directly (e.g., `credit/engine.Run` or `processEvent`) rather than the external service boundary allows tests and mutations to construct input states that real callers never pass (like unseeded future-grant keys in `startingSnapshot.Balances`).
- **Consequence:** False-positive "bugs" that maintainers reject as working as intended (`openmeterio/openmeter#5672`/`#5673`).

#### Gap 6: Wall-Clock Expiry Rot on Saved Capsules
- Production retry/TTL logic such as `time.Since(event.IngestedTime()) < 12*time.Hour` (`pipeline/records.go`) compares the *payload timestamp* against raw `time.Now()` instead of an injected virtual clock (`env.Now()`).
- **Consequence:** Regression capsules recorded cleanly on day 0 silently rot once wall-clock age exceeds the TTL (12 hours later), routing historical retry steps straight to DLQ / expiry and breaking deterministic regression testing in CI.

### 1.3 Why Fixing This Matters Strategically for Kavach as a Product

1. **Real distributed backends run at-least-once with idempotent sinks and causal triggers.** If Kavach equates "duplicate emit under retry" with a bug and misses "silent offset skip on partial batch failure," engineers will distrust alerts on idempotent pipelines while shipping real data-loss bugs.
2. **Eliminates AI-agent "reward hacking" against `kavach diff`.** Coding agents routinely reorder writes or side effects to satisfy local invariants. Automatically flagging `reordered_effects` in `diff`/`contract check` and enforcing explicit `causal_order` invariants prevents silent cross-service regressions.
3. **Deepens the git-native contract moat (`kavach contract approve`).** External static tools cannot infer that `events_enriched` lands in a `ReplacingMergeTree` or that `FlagSubscriptionRefresh` triggers `lago-api` to query ClickHouse. Once a team records sink semantics, `causal_order`, and `offset_safety` in `.kavach/invariants.yaml`, Kavach enforces organizational architecture that unit tests cannot see.
4. **Expands automated detection directly to P0 data loss.** Silent offset advancement, unrewound cursors, and partial-batch skips across Kafka, NATS JetStream, and SQS consumers are among the most destructive, hardest-to-reproduce bugs in billing, ledger, and order-processing systems.

---

## 2. Goals, Non-Goals, and Compatibility Constraints

### Goals
1. **Offline Transport-Fidelity Replay:** Deterministically emulate Kafka/stream partition fetch cursors, offset commits, explicit seeks, partition pause/resume, and rebalances inside `kavachkgo` with zero live broker connections.
2. **Unified Intra-Step Effect Timeline:** Capture and preserve the exact ordered sequence of `Output` emits and `Gateway` calls per step without changing the `0.2` binary journal format.
3. **Expressive Distributed Contracts:** Add `sinks:` metadata plus `causal_order`, `offset_safety`, and `at_least_once_emit` invariant kinds to `.kavach/invariants.yaml`, with vacuity and mutation checks in `kavach rules check --mutate`.
4. **Implicit Reorder Warnings:** Detect and surface `reordered_effects` in `kavach diff` and `kavach contract check`.
5. **Transport-Aware Exploration & Static Scan:** Add `batch_commit_advance` perturbations to `kavach explore` and `rules scan --kinds transport`.
6. **Entrypoint & Precondition Fidelity:** Enforce external service-boundary wiring and caller-reachability checks before treating internal helper failures as user-facing bugs.
7. **Clock-Rot Detection & Wall-Clock Resilience:** Automatically detect unvirtualized payload-TTL rot during historical capsule replay (`clock_rot_warning`) and flag business-logic `time.Since(<model_field>)` conditions in `rules scan --kinds clock`.

### Non-Goals
- Emulating full multi-broker Kafka coordinator consensus, Raft/ISR replication, or network partition timing inside `kavachkgo` (that remains the role of `kavach compose`).
- Breaking backwards compatibility with existing `journal` format `0.2` files or existing single-record `kavachkgo.BatchConsumer` / `RecordConsumer` integrations.
- Adding third-party YAML/expression parser dependencies to `internal/kconfig`.

---

## 3. Pillar 1: Transport-Fidelity Replay (`kavachkgo` Virtual Partition Ledger)

### 3.1 Partition Cursor & Offset State Machine (`sdk/kavach-go/adapters/kavachkgo/ledger.go`)

`kavachkgo.Client` gains an embedded deterministic `PartitionLedger` tracking real consumer offset state per `(topic, partition)` in both `ModeRecord` (observing real `kgo.Client` behavior) and `ModeReplay` / `NewOfflineClient` (enforcing `franz-go` cursor semantics locally without a broker):

```go
type PartitionKey struct {
	Topic     string
	Partition int32
}

type PartitionState struct {
	FetchCursor     int64
	CommittedOffset int64
	HasCommitted    bool
	Paused          bool
	DeliveredMax    int64 // highest offset yielded to handler in active epoch
	LastBatchOffsets []int64
}

type PartitionLedger struct {
	mu         sync.Mutex
	partitions map[PartitionKey]*PartitionState
	onRevoke   func(context.Context, *Client, map[string][]int32)
	onAssign   func(context.Context, *Client, map[string][]int32)
}
```

#### Exact `franz-go` Semantics Enforced Offline
1. **Fetch advances `FetchCursor` eagerly (never auto-rewinds on application error):**
   When `PollFetches` / `PollRecords` yields a batch `[o_1, ..., o_k]` on `(topic, partition)`:
   - Records queued with `Paused == true` are **not** yielded until resumed.
   - Records with `offset < st.FetchCursor` are skipped (not re-polled) unless `SetOffsets` or a rebalance moved `FetchCursor` backwards.
   - Immediately on poll return, `st.FetchCursor = maxOffset + 1` and `st.DeliveredMax = max(st.DeliveredMax, maxOffset)`.
   - Crucially: if the user handler declines to pass a record to `CommitRecords` (like Lago's `ProcessEvents` omitting a retryable failure), `st.FetchCursor` **stays at `maxOffset + 1`**, matching real `franz-go`.
2. **Explicit Offset Commit (`CommitRecords` / `CommitOffsets`):**
   - For each committed partition, computes `nextOffset = maxCommittedOffset + 1` and sets `st.CommittedOffset = max(st.CommittedOffset, nextOffset)`, `st.HasCommitted = true`.
   - Emits a structured Kavach `Output`:
     - `Sink`: `"kafka:commit"`
     - `Key`: `"<topic>:<partition>"`
     - `Data`: `{"topic":"events","partition":0,"committed_offset":11,"record_offsets":[10]}`
   - Supports fault injection during replay/explore: if the journal or explorer injects a gateway/commit error, returns that error just like a coordinator `CommitRecords` failure.
3. **Explicit Rewind / Seek (`SetOffsets`):**
   - Updates `st.FetchCursor = seekOffset` in `PartitionLedger` (if `SetOffsets` wraps/tracks `franz-go`'s cursor reset API) so subsequent offline polls re-yield `[seekOffset, ...]` rather than advancing past failed records.
   - Emits a structured Kavach `Output`:
     - `Sink`: `"kafka:seek"`
     - `Key`: `"<topic>:<partition>"`
     - `Data`: `{"topic":"events","partition":0,"offset":11}`
4. **Pause / Resume (`PauseFetchPartitions` / `ResumeFetchPartitions`):**
   - Sets `st.Paused = true|false` and emits `Sink: "kafka:pause"` / `"kafka:resume"` with `{"topic":"...","partitions":[0]}`.
5. **Rebalance Control Input (`Source: "kafka:control"`):**
   - When a journal/explore trace feeds a control input `{"op":"rebalance","topic":"events","partition":0}`:
     - Invokes `onRevoke` (if registered), resets `st.FetchCursor = st.CommittedOffset` (when `HasCommitted == true`), invokes `onAssign`, and records any commits performed inside `onRevoke`.

### 3.2 Multi-Record Batch Inputs (Backwards-Compatible with Journal `0.2`)

Existing journals emit `Source: "kafka:<topic>"` for one record per step. To test partial batch commits (`findMaxCommitableRecord` and next-batch cursor advancement), `kavachkgo` adds batch input encoding inside the existing `kavach.Input` envelope:

- `Source`: `"kafka-batch:<topic>"`
- `Position`: `"<partition>:<firstOffset>-<lastOffset>"`
- `Data`: JSON array of serialized records:
  ```json
  [
    {
      "offset": 10,
      "key_b64": "...",
      "value_b64": "...",
      "headers": {"traceparent": "..."},
      "timestamp_ms": 1733011200123
    },
    {
      "offset": 11,
      "value_b64": "..."
    }
  ]
  ```
- Single-record `kafka:<topic>` inputs decode identically into a 1-element `[]*kgo.Record` slice.
- `BatchConsumer.RunStep` and `WrapCommitLoop` filter yielded records through `ledger.FilterForPoll(...)` before invoking the consumer loop, so a second batch starting at offset `12` leaves `FetchCursor` unrewound unless the patched service explicitly calls `SetOffsets` (rewinding `FetchCursor` back to `11`) or a synthetic rebalance runs.

### 3.3 Two Non-Bypassing Wiring Modes & Both Real Retry Containment Patterns

Field validation across Lago `#894` confirms there are **two valid production containment patterns** in `franz-go` (either must pass Kavach without false positives):

- **Pattern A — Explicit Cursor Rewind:** Leave failed offsets uncommitted and call `SetOffsets` / `Seek` back to the failed offset before the next poll.
- **Pattern B — Pause + In-Place Batch Retry (Lago `#894`):** Keep the fetched batch in a `RecordBatch` (preserving monotonic per-record `Progress`), call `PauseFetchPartitions` so later polls cannot commit past it, commit only the finished prefix (`lastRecordBefore`), and exit without committing (`defer ResumeFetchPartitions`) if the partition is revoked.

| Mode | Entrypoint | What Stays Inside Replay Boundary | Best Fit |
| --- | --- | --- | --- |
| **Mode A: Commit Loop Wrapper** | `kavachkgo.WrapCommitLoop(kv, client, topic, handleBatchAndCommit)` | Multi-record batch decoding, prefix commits, `SetOffsets` rewind **or** stateful in-place `RecordBatch` retries preserving `Progress` across rounds (cleared on rebalance/revocation) | Drop-in upgrade for `WrapBatchConsumer` (matches Lago's pre-`#894` & `#894` `PartitionConsumer.processRecordsAndCommit` directly) |
| **Mode B: Poll Client Loop** | `kavachkgo.WrapPollClient(kv, opts...)` + step-driven `PollFetches` | Full `ConsumerGroup.poll` loop, `PauseFetchPartitions`/`ResumeFetchPartitions`, `OnPartitionsRevoked`/`Assigned`, `CommitRecords`, `SetOffsets` | Consumers implementing explicit partition pausing or stateful `poll()` loops |

> **Why keep `WrapBatchConsumer` for backwards compatibility?** Existing capsules recorded with `WrapBatchConsumer` must still replay unchanged. `kavach-setup` and `kavach rules scan` will treat `WrapCommitLoop` / `WrapPollClient` as the default recommendation whenever `CommitRecords` or `CommitOffsets` is found in the target codebase.

### 3.4 Walkthrough: How Pillar 1 Catches Pre-`#894` Lago (`consumer.go:92-104`) and Passes `#894`

Consider a 2-step trace feeding Lago's `PartitionConsumer.processRecordsAndCommit`:

1. **Step 1 (`kafka-batch:events`, offsets `[10, 11]`):**
   - `ledger.Yield` sets `FetchCursor = 12`.
   - Record `10` succeeds (`EnrichEvent` -> `ProduceEnrichedEvent` -> `FlagSubscriptionRefresh`).
   - Record `11` gets an injected `redis:zadd` error (`LOADING`) on `FlagSubscriptionRefresh`, returning retryable failure (`processedRecords = [rec10]`).
   - `findMaxCommitableRecord([rec10], [rec10, rec11])` returns `rec10` (`consumer.go:94`).
   - `client.CommitRecords(ctx, rec10)` updates `CommittedOffset = 11` and emits `kafka:commit {"partition":0,"committed_offset":11,"record_offsets":[10]}`.
   - **No `client.SetOffsets` is called**, so `FetchCursor` remains `12`.
2. **Step 2 (`kafka-batch:events`, offset `[12]`):**
   - `ledger.Yield` delivers `[12]` (`offset >= FetchCursor (12)`), sets `FetchCursor = 13`.
   - Record `12` succeeds (`processedRecords = [rec12]`).
   - `client.CommitRecords(ctx, rec12)` updates `CommittedOffset = 13` and emits `kafka:commit {"partition":0,"committed_offset":13,"record_offsets":[12]}`.
3. **`offset_safety` evaluator check after Step 2:**
   - Offset `11` is in state `failed_retryable` (never `resolved_ok` and never `resolved_dlq`).
   - `kafka:commit` moved `committed_offset` from `11` to `13` (`13 > 11`), skipping uncommitted failed offset `11`!
   - **Verdict on pre-`#894` Lago:** `invariant_violated(no_skipped_uncommitted_offset)@2` with exact witness `Batch 1 [10, 11]` -> `Batch 2 [12]`.
   - **Verdict on `#894` Lago:** Round 1 emits `kafka:pause` + commits prefix `10`; Batch 2 is paused/held rather than committed ahead; Round 2 finishes `11` preserving `Progress` (zero duplicates) -> commits `11` -> resumes -> Batch 2 commits `12` (`fixed`).

### 3.5 Service-Boundary Entrypoint & Caller-Precondition Rule (OpenMeter Lesson)

As `openmeterio/openmeter#5672`/`#5673` demonstrated, wrapping or testing an internal helper (`credit/engine.Run`) makes it easy to synthesize states that upstream callers never permit (e.g., unseeded `startingSnapshot.Balances` keys for future grants).

- **Harness Rule (`kavach-setup`):** Always attach drivers at the outermost process boundary (HTTP/gRPC router, Kafka `PartitionConsumer`, cron/worker entrypoint, or public service interface) where production callers validate and prepare inputs.
- **Caller-Reachability Gate (`kavach-fix` / `kavach explore`):** If a harness or test wraps an internal package directly, Kavach tooling and skill checklists MUST require tracing at least one real caller path showing how the failing state (or unseeded map/nil field) can actually arise from external input or gateway state before classifying a failure as a defect.

---

## 4. Pillar 2: Unified Intra-Step Effect Timeline (`replay/`)

### 4.1 `EffectEvent` Data Model

Currently `replay.StepResult` exposes `Outputs []kavach.Output` separately from `reads`/`Gateway`, discarding whether `kafka:events_enriched` occurred before or after `redis:zadd`. Since `journal.Record.Seq` is strictly monotonic across all record types (`TypeGateway`, `TypeOutput`, etc.) and `replay/driver.go:582` receives `"emit"` and `"gateway"` events sequentially over stdout from `kavach-host`, no journal format change is needed.

Add a unified timeline slice to `replay/replay.go`:

```go
type EffectEvent struct {
	Order    int             `json:"order"`
	Kind     string          `json:"kind"`     // "output" | "gateway"
	Target   string          `json:"target"`   // e.g. "kafka:events_enriched", "redis:zadd", "kafka:commit"
	Key      string          `json:"key,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Mutating bool            `json:"mutating"` // false for read-only lookups like pg:select / redis:get
	Err      string          `json:"err,omitempty"`
}
```

Add `Effects []EffectEvent` to `replay.StepResult` (kept alongside `Outputs` for 100% backwards compatibility).

#### Deterministic `Mutating` Classification Rules

| Adapter Prefix | Classified `Mutating: false` (Read-Only) | Classified `Mutating: true` (Side Effect) |
| --- | --- | --- |
| `redis:<cmd>` | `get`, `mget`, `hget`, `hgetall`, `smembers`, `sismember`, `zrange`, `zscore`, `exists`, `ttl`, `pttl`, `ping` | `set`, `setnx`, `mset`, `del`, `unlink`, `hset`, `hdel`, `sadd`, `srem`, `zadd`, `zrem`, `lpush`, `rpush`, `xadd`, `incr`, `decr`, `expire`, `publish`, `eval`, `evalsha` (and any unknown mutating command) |
| `pg:<op>` / `sql:<op>` | `select`, `ping`, `explain` | `insert`, `update`, `delete`, `upsert`, `exec`, `copy`, `ddl`, `tx_commit` |
| `http:<method>` | `GET`, `HEAD`, `OPTIONS` | `POST`, `PUT`, `PATCH`, `DELETE` |
| Any `Output` (`Kind == "output"`) | *(never)* | **Always `true`** (`kafka:*`, `kafka:commit`, `kafka:seek`, `http_response`, `dlq`, etc.) |

### 4.2 Populating `Effects` in Both Execution Paths

1. **Journal Reconstruction (`replay.stepsFromJournal` / `RunWith`):**
   Within each step, iterate recorded `journal.Record`s in ascending `Seq` order. Every `TypeOutput` becomes an `EffectEvent{Kind: "output", Mutating: true, ...}`; every `TypeGateway` becomes `EffectEvent{Kind: "gateway", Target: r.Gateway, Err: ..., Mutating: isMutatingGateway(r.Gateway)}`.
2. **Host Protocol (`replay/driver.go`):**
   Inside `replayStep` (`driver.go:582`), whenever the `"emit"` or `"gateway"` case runs, append the corresponding `EffectEvent` (with monotonically incrementing `Order`) to the step's `Effects` buffer.
   - **Important detail for Go async calls:** Inside the service (`kavach.BeginStep` -> `EndStep`), `RecordGateway` and `RecordOutput` already append atomically to the step's active ring buffer and flush in order. However, when a handler launches `errgroup.Go(ProduceEnrichedEvent)` *concurrently* with downstream code (`processor.go:53`), wire order between concurrent goroutines can race!
   - **Race / Concurrency Hardening:** `kavach-go`'s `stepContext` records a lightweight sequence dependency tag (`synced_before`) or optional `go test -race` guidance, and `kavach replay --repeat N` can optionally flag **non-deterministic effect order** within `--old` itself (`EffectOrderVolatile: true`) when an effect is fired in an unawaited goroutine (like `go ReportAttributionValues` in `processor.go:59`). Wait-synchronization guarantees deterministic ordering (`errgroup.Wait()` vs barriered steps).

### 4.3 Automatic `reordered_effects` Detection in `kavach diff` and `kavach contract check`

Even before a user writes any `causal_order` rule, `kavach diff` has both `--old` and `--new` step timelines on every step before (and at) divergence.

- Extract the subsequence of **mutating** `EffectEvent.Target` values on step `s` in `--old` (`O_mut`) and `--new` (`N_mut`).
- Ignore repeated retries of the same target (`dedupConsecutiveTargets`) and ignore non-mutating reads (`pg:select`, `redis:get`) so purely refactored DB query caching doesn't trigger noise.
- If a pair `(A, B)` of distinct mutating targets appears with `index_old(A) < index_old(B)` in `--old`, and `--new` contains both `A` and `B` with `index_new(B) < index_new(A)`:
  - Record an entry in `DiffReport.ReorderedEffects`:
    ```json
    {
      "step": 3,
      "old_order": ["kafka:events_enriched", "kafka:events_charged_in_advance", "redis:zadd"],
      "new_order": ["redis:zadd", "kafka:events_enriched", "kafka:events_charged_in_advance"],
      "swapped_pairs": [
        {"before": "kafka:events_enriched", "after": "redis:zadd"},
        {"before": "kafka:events_charged_in_advance", "after": "redis:zadd"}
      ]
    }
    ```
- **Policy Behavior:**
  - By default in `kavach diff`: emits a prominent **`reordered_effects` warning** in JSON, CLI summary, and `kavach report` PR/issue Markdown (so reviewers see immediately: *"Patch moved `redis:zadd` ahead of `kafka:events_enriched`"*).
  - With `--strict-effect-order` (or whenever a matching `causal_order` invariant exists): upgrades the verdict to a hard failure (`reordered_effects@N` / `invariant_violated(<name>)@N`).

### 4.4 Detecting & Preventing Wall-Clock Expiry Rot (`clock_rot_warning`)

When our 6-day-old `2026-11-25` Lago capsule was replayed on `2026-12-01` against PR `#894`, `time.Since(event.IngestedTime()) < 12h` evaluated against wall-clock `time.Now()` rather than the recorded capsule time, unexpectedly short-circuiting the retry path to `kafka:events_dead_letter` (with `"failed_at": "2026-12-01..."`).

1. **Automatic Replay Detection (`replay/replay.go`):**
   Emit `clock_rot_warning` in `Result.Warnings` and `DiffReport` whenever **all** of the following hold during replay:
   - `time.Since(journal.RecordedAt) > 1*time.Hour`, AND
   - the replay step recorded `0` `TypeClock` reads (i.e., time was not virtualized via `env.Now()` / `kavach/clock`), AND
   - replay either emits an expiry/DLQ output absent from baseline (`*dead_letter*`, `*dlq*`) or emits timestamp fields (`failed_at`, `expired_at`, `timestamp`) within 60s of current wall-clock time while baseline did not.
2. **Two Remediation Paths:**
   - **Preferred (Service SDK):** Business-logic TTL checks against payload timestamps (`time.Since(event.IngestedTime())`) should read through injected `kavach/clock` (`clk.Since(...)` / `env.Now()`).
   - **Zero-Code Fallback for Regression Capsules (`--rebase-timestamps`):** Add an explicit opt-in flag `kavach replay --rebase-timestamps` / `kavach diff --rebase-timestamps` that computes `delta = replayNow - journal.RecordedAt` and shifts recorded ISO-8601/Unix timestamp fields in JSON inputs (`ingested_at`, `timestamp`, etc.) and `environment` consistently in-memory during replay without modifying the `.kavach` file on disk.

---

## 5. Pillar 3: Distributed Contract Primitives (`.kavach/invariants.yaml`)

### 5.1 Top-Level `sinks:` Metadata Schema

Allow services to declare what guarantees each downstream sink actually provides, decoupling **delivery semantics** from bug detection:

```go
type SinkSpec struct {
	Delivery   string `yaml:"delivery" json:"delivery"`       // "at_least_once" | "at_most_once" | "exactly_once"
	Idempotent bool   `yaml:"idempotent,omitempty" json:"idempotent,omitempty"`
	DedupKey   string `yaml:"dedup_key,omitempty" json:"dedup_key,omitempty"`
	Downstream string `yaml:"downstream,omitempty" json:"downstream,omitempty"`
}

type InvariantsFile struct {
	Service    string              `yaml:"service" json:"service"`
	Sinks      map[string]SinkSpec `yaml:"sinks,omitempty" json:"sinks,omitempty"`
	Invariants []InvariantRule     `yaml:"invariants" json:"invariants"`
}
```

#### Behavioral Impact Across Tools & Retry Fault Domains
Lago `#893` / `#894` proved that distributed consumers operate across **three distinct retry domains** with different guarantees:
1. **`in_process_retry`** (same `RecordBatch` / `pipeline.Progress` retained across rounds during a transient Postgres/Redis outage): `Progress` checkpoints ensure **strictly zero duplicate emits** for completed saga steps (`ProduceEnrichedEvent`, `ProduceChargedInAdvanceEvent`).
2. **`rebalance_redelivery`** (partition revoked or pod restarted mid-retry, creating a fresh `RecordBatch` with empty `Progress`): already-emitted steps may re-fire, which is safe **if and only if** `sinks[S].idempotent == true` and payloads match on `dedup_key`.
3. **`broker_duplicate`** (an already-committed Kafka message is redelivered upstream): safe iff `sinks[S].idempotent == true`.

Because of domain differences and monotonic-progress sagas:
1. **`kavach rules check` consistency lint:**
   - If an invariant has `kind: at_most_once_emit` targeting sink `S` where `sinks[S].idempotent == true && sinks[S].delivery == "at_least_once"`, `rules check` emits `sink_semantics_conflict`.
   - If `on_error_emit_count: 0` is paired with a sink declared inside a `causal_order.before` rule whose downstream `after` effect is retryable (`redis:zadd`), `rules check` emits `saga_early_emit_conflict`: checkpointed sagas (like `#893`/`#894`) **legitimately** emit step 1 (`kafka:events_enriched`) before step 3 (`redis:zadd`) can fail!
2. **`kavach explore` domain-scoped suppression & `retry_scope`:**
   - Support optional `retry_scope: in_process | rebalance | all` on `at_most_once_emit` (default `all` for backwards compatibility): when set to `in_process`, duplicates during an in-process `PartitionConsumer` retry fail hard, whereas `rebalance_redelivery` / `broker_duplicate` emits on an `idempotent: true` sink with identical canonical payload for `dedup_key` downgrade to `informational` stats. Emitting **different payloads** for the same `dedup_key` (corrupting ClickHouse `ReplacingMergeTree` / downstream state) always remains a hard bug (`non_idempotent_duplicate`).

### 5.2 New Invariant Kind: `causal_order` (`KindCausalOrder`)

Declares a happens-before ordering requirement across `Output` emits and mutating `Gateway` effects.

#### YAML Schema
```yaml
- name: enriched_before_api_triggers
  kind: causal_order
  before: kafka:events_enriched
  after:
    - kafka:events_charged_in_advance
    - redis:zadd
  key: $.transaction_id            # optional correlation key across trace scope
  scope: step                      # "step" (default) | "trace"
  require_before_present: true     # if an `after` effect occurs, `before` MUST have occurred earlier
```

#### Go Fields Added to `kconfig.InvariantRule`
```go
Before               string   `yaml:"before,omitempty" json:"before,omitempty"`
After                []string `yaml:"after,omitempty" json:"after,omitempty"`
Scope                string   `yaml:"scope,omitempty" json:"scope,omitempty"` // "step" | "trace"
RequireBeforePresent *bool    `yaml:"require_before_present,omitempty" json:"require_before_present,omitempty"`
```

#### Exact Evaluation Algorithm (`replay/invariants.go`)
- Match any `EffectEvent` whose `Target` equals `before` or matches an entry in `after` (ignoring failed effects where `Err != ""` unless evaluating attempted calls — specifically, an `after` trigger counts as fired when `Err == ""`; `before` counts as satisfied only when `Err == ""`).
- **`scope: step`:** Within a single step's ordered `Effects`:
  - Track `firstBeforeIdx` (`-1` if never succeeded).
  - Increment `ruleCases[i]` whenever either `before` succeeds or any `after` target succeeds (so vacuity tracking works cleanly).
  - Violation if any `after` effect at `idx` occurs with `firstBeforeIdx == -1` (when `require_before_present == true`) or `idx < firstBeforeIdx` -> `invariant_violated(<name>)@<seq>` reporting exact order indices (`"redis:zadd" at effect[0] preceded "kafka:events_enriched" at effect[1]`).
- **`scope: trace`:** Keyed by JSONPath `rule.Key` across the full journal/explore trace (useful for outbox/worker pipelines where step 1 writes DB and step 2 triggers webhook).
- **Mutation Testing (`kavach rules check --mutate`):**
  Generates a synthetic mutant by swapping the positions of the first `before` and first `after` `EffectEvent`s in exercising steps (or dropping `before` when `require_before_present == true`). The rule passes mutation check only if the mutant triggers `invariant_violated(<name>)`.

### 5.3 New Invariant Kind: `offset_safety` (`KindOffsetSafety`)

Declares consumer offset commit & cursor safety across `kafka-batch:<topic>` / `kafka:<topic>` steps and `kafka:commit` / `kafka:seek` / DLQ outputs.

#### YAML Schema
```yaml
- name: no_skipped_uncommitted_offset
  kind: offset_safety
  source: kafka:events             # matches both "kafka:events" and "kafka-batch:events"
  commit_sink: kafka:commit
  seek_sink: kafka:seek            # optional, default "kafka:seek"
  dlq_sink: kafka:events_dlq       # optional: records sent to DLQ count as resolved
  forbid_commit_past_failed: true
  retry_containment: rewind_or_pause # "rewind" | "pause" | "rewind_or_pause" (default)
```

#### Go Fields Added to `kconfig.InvariantRule`
```go
Source                 string `yaml:"source,omitempty" json:"source,omitempty"`
CommitSink             string `yaml:"commit_sink,omitempty" json:"commit_sink,omitempty"`
SeekSink               string `yaml:"seek_sink,omitempty" json:"seek_sink,omitempty"`
DLQSink                string `yaml:"dlq_sink,omitempty" json:"dlq_sink,omitempty"`
ForbidCommitPastFailed *bool  `yaml:"forbid_commit_past_failed,omitempty" json:"forbid_commit_past_failed,omitempty"`
RetryContainment       string `yaml:"retry_containment,omitempty" json:"retry_containment,omitempty"` // "rewind" | "pause" | "rewind_or_pause"
RetryScope             string `yaml:"retry_scope,omitempty" json:"retry_scope,omitempty"`             // for at_most_once_emit: "in_process" | "rebalance" | "all"
```

#### Exact Per-`(topic, partition)` State Machine
Maintains per partition state `P`:
1. **`deliveredOffsets[offset]`**: populated on each `kafka:<topic>` or `kafka-batch:<topic>` step.
   - If step ended without error (or if batch partially succeeded and record wasn't failed), wait for resolution:
     - If step errored (or `dlq_sink` emitted for that record):
       - Sent to `dlq_sink` (matching record key/offset) -> mark `resolved_dlq`.
       - Retryable error (`Err != ""` and no DLQ output) -> mark `failed_offsets[offset] = true`, increment `ruleCases[i]`.
2. **On `seek_sink` (`kafka:seek`) with `seekOffset`, or `kafka:pause` + blocking retry:**
   - Resets cursor back or pauses fetches on `(topic, partition)`, preventing later batches from committing past `failed_offsets`.
3. **On `commit_sink` (`kafka:commit`) with `committed_offset` (meaning "next offset to fetch; all offsets `< committed_offset` are now committed"):**
   - Increment `ruleCases[i]`.
   - If `committed_offset > maxDeliveredOffset + 1`: violation `commit_exceeds_fetched`.
   - For every `f` in `failed_offsets` on this partition:
     - If `forbid_commit_past_failed && committed_offset > f`: **VIOLATION** (`committed_past_failed`):
       `offset_safety violated: kafka:commit advanced partition 0 committed_offset to 13 past unresolved failed offset 11`
4. **Optional Containment Check (`retry_containment: rewind | pause | rewind_or_pause`):**
   - If a step on partition `p` leaves `failed_offsets` non-empty and finishes without satisfying `retry_containment` (`seek_sink` rewinding `offset <= min(failed_offsets)` for `"rewind"`, `kafka:pause` + holding later batches for `"pause"` as in Lago `#894`, or either for `"rewind_or_pause"`), report immediately on that step rather than waiting for the next batch commit.
5. **Mutation Testing (`kavach rules check --mutate`):**
   Injects a synthetic follow-up commit output (`committed_offset = minFailed + 2`) and verifies the rule transitions from `holds` to `violated` (`caught`).

### 5.4 New Invariant Kind: `at_least_once_emit` (`KindAtLeastOnceEmit`)

Replaces misuse of `at_most_once_emit` for idempotent at-least-once pipelines while guaranteeing **no silent drops** and **payload determinism across retries**.

#### YAML Schema
```yaml
- name: enriched_delivered_or_dlq
  kind: at_least_once_emit
  sink: kafka:events_enriched
  dlq_sink: kafka:events_dlq       # optional escape hatch: DLQ counts as handled
  key: $.transaction_id
  consistent_payload_on_retry: true
  ignore_fields: [$.ingested_at, $.traced_at]
```

#### Go Fields Added to `kconfig.InvariantRule`
```go
ConsistentPayloadOnRetry bool     `yaml:"consistent_payload_on_retry,omitempty" json:"consistent_payload_on_retry,omitempty"`
IgnoreFields             []string `yaml:"ignore_fields,omitempty" json:"ignore_fields,omitempty"`
```

#### Evaluation Semantics
- **No drop at trace completion / on committed input:** If an input step resolved without retryable error (or had its partition offset committed by `kafka:commit`), it must have produced `>= 1` output on `sink` (or `dlq_sink`).
- **Payload consistency on redelivery:** Whenever `sink` emits a second time with the same extracted `key`, normalize JSON and remove any `ignore_fields`; if normalized bytes differ, fail with `invariant_violated(<name>)@<seq>` (`"duplicate emit on dedup key changed payload"`).

### 5.5 Side-by-Side Comparison: Lago `events-processor` (Pre-Fix & PR `#893`/`#894`) Under v0.4 vs. v0.5

| Dimension | Kavach `v0.4` (`showcase/lago/.kavach/invariants.yaml`) | Kavach `v0.5` Spec |
| --- | --- | --- |
| **Consumer wiring** | `BatchConsumer.Run` bypassed `PartitionConsumer.processRecordsAndCommit` & `CommitRecords` | `WrapCommitLoop` / `WrapPollClient` runs `processRecordsAndCommit` + `PartitionLedger` tracking real cursor, `PauseFetchPartitions`, & `kafka:commit` / `kafka:seek` |
| **`events_enriched` contract** | `at_most_once_emit` + `on_error_emit_count: 0` (false-rejected PR `#894` at step `21`) | `sinks.kafka:events_enriched: {delivery: at_least_once, idempotent: true, dedup_key: $.transaction_id}` + `at_least_once_emit` (`consistent_payload_on_retry: true`) + `at_most_once_emit` (`retry_scope: in_process` only) |
| **Causal ordering** | Unchecked (naive reorder `fix.patch` passed as `fixed`!) | `causal_order`: `before: kafka:events_enriched`, `after: [kafka:events_charged_in_advance, redis:zadd]` |
| **Offset safety** | Unchecked (silent commit skip invisible) | `offset_safety`: `no_skipped_uncommitted_offset` (`forbid_commit_past_failed: true`, `retry_containment: rewind_or_pause`) |
| **Clock rot safety** | Aged (`>12h`) capsules hit `time.Since(IngestedTime())` -> DLQ silently | Emits `clock_rot_warning` (`rules scan` flags `pipeline/records.go`; `--rebase-timestamps` preserves historical replay) |
| **Outcome on pre-`#894` Lago** | Flagged `#890` duplicate emit; missed `consumer.go` offset-skip data loss | Does **not** false-alarm on benign deduped retry; catches **`consumer.go` silent offset-skip bug**; rejects naive reorder fix |
| **Outcome on PR `#893` + `#894`** | Reported `variant_failed(1)@21` (`on_error_emit_count: 0`) & expired aged capsule to DLQ | Passes **`fixed`** across `in_process_retry`, `rebalance_redelivery`, `causal_order`, and `offset_safety` (`PauseFetchPartitions` + prefix commits + `Progress`!) |

---

## 6. Pillar 4: Consumer-Loop Fault Exploration & Static Hazard Scanning

### 6.1 New `kavach explore` Perturbation Class: `batch_commit_advance`

Add `KindBatchCommitAdvance = "batch_commit_advance"` alongside `clock`, `drop`, `duplicate`, `move`, `field`, `pair`, and `gateway_fault` in `replay/fault_variants.go` and `replay/explore.go` (opt-out via `--without batch_commit_advance`):

1. **Schedule Variant A — `partial_batch_fail_then_next_batch` (cursor advance test):**
   - Takes any `kafka-batch:<topic>` (or groups two consecutive single-record `kafka:<topic>` steps into a 2-record batch `[r_1, r_2]` on the same partition) -> injects a retryable downstream `gateway_fault` (`redis` / `pg` / `http`) on `r_2` -> immediately appends a clean follow-up batch `[r_3]` on the same partition with no rebalance.
   - Tests whether the consumer erroneously commits past `r_2` without calling `SetOffsets` (`kafka:seek`) or pausing (`kafka:pause`) + retrying in-place (`in_process_retry`).
2. **Schedule Variant B — `partial_batch_fail_then_rebalance` (`rebalance_redelivery` domain):**
   - Takes the same failing batch `[r_1, r_2]`, injects a synthetic `{"op":"rebalance"}` control step (clearing in-memory `RecordBatch` / `Progress` and resetting `FetchCursor = CommittedOffset`), and re-delivers uncommitted `r_2` cleanly.
   - Tests that completed prefix `r_1` is not broken, `r_2` obeys `causal_order` and `at_least_once_emit` payload consistency, and `retry_scope: in_process` rules do not false-fail on intentional rebalance redelivery.
3. **Schedule Variant C — `commit_fault_then_rebalance` (`broker_duplicate` / coordinator fault domain):**
   - Injects a transient error on `kafka:commit` at batch `N`, followed by a synthetic rebalance and batch `N` redelivery.
   - Verifies clean idempotency under broker commit failures.
4. **Shrinking (`replay/shrink.go`):**
   Extend `shrink` to support pruning unrelated records out of `kafka-batch:<topic>` JSON arrays (`[r_1..r_m]` -> minimal 2-record witness `[r_ok, r_fail]` followed by `[r_next]`) while maintaining failing reproducibility.

### 6.2 Static Hazard Scanning (`kavach rules scan --kinds transport,clock`)

Add a new scan kind `transport` and refine `clock` in `internal/onboard/rules_scan.go` (enabled by default in `kavach rules scan`):

| Kind / Rule ID | Languages Covered | Pattern Detected | Why It Matters & Suggested Contract |
| --- | --- | --- | --- |
| `transport`: `commit_without_cursor_rewind` | Go (`franz-go`, `sarama`, `kafka-go`, `nats.go`), Rust (`rdkafka`, `async-nats`), TS (`kafkajs`), Python (`confluent-kafka`, `aiokafka`) | Partial-batch filtering or error-skipping loop feeding `CommitRecords` / `CommitOffsets` / `MarkOffset` / `commitSync`, with **neither** `SetOffsets`/`Seek` cursor rewind **nor** `PauseFetchPartitions` + blocking retry loop in the package/module | Classic silent-skip trap: catches pre-`#894` Lago (`consumer.go:92-104`) and cleanly clears once `#894` adds `PauseFetchPartitions` + in-place retry loop. |
| `transport`: `async_emit_before_fallible_call` | Go (`go ...`, `errgroup.Go` calling Kafka/HTTP/NATS producer), Rust (`tokio::spawn`), TS (`void producer.send`) | Fire-and-forget or `errgroup.Go` emission followed in the same handler by error-returning DB/Redis/HTTP calls | Flags **architectural ambiguity** (NOT an automatic bug): prompts the engineer to declare whether the sink is `at_least_once` + `idempotent`, whether in-process retry uses checkpointed `Progress`, and whether `causal_order` applies. |
| `clock`: `wall_clock_expiry_condition` | Go (`time.Since(<field>) <op> ...`), Rust, TS, Python | Wall-clock comparison against a payload/model timestamp inside control flow (e.g., `if ... && time.Since(event.IngestedTime()) < 12*time.Hour`) while keeping bare telemetry `duration := time.Since(start)` ignored | Prevents aged capsules from silently rotting into DLQ/expiry during replay (exact pattern in Lago `pipeline/records.go:70,1245`). |

---

## 7. Skill & Workflow Updates + Phased Rollout Plan

### 7.1 Skill Updates
1. **`skills/kavach-setup/SKILL.md`:**
   - **External boundary first (OpenMeter lesson):** Never attach harnesses or file bugs from an internal helper function (`credit/engine.Run`) without confirming a public/external caller path can produce that input state without caller-enforced pre-seeding/validation.
   - **Preserve commit loops:** When integrating `kavachkgo` into a service with batch commits (`CommitRecords`, `CommitOffsets`, `SetOffsets`, `PauseFetchPartitions`), prefer `WrapCommitLoop` / `WrapPollClient` so the real commit/pause/cursor loop executes inside replay.
2. **`skills/kavach-invariants/SKILL.md`:**
   - Add a mandatory 4-question check before emitting `at_most_once_emit` (or `on_error_emit_count: 0`):
     1. *Does the downstream store deduplicate (`ReplacingMergeTree`, unique constraint, idempotency table)?* If yes, declare `sinks:` metadata + `at_least_once_emit` (or `retry_scope: in_process`) instead of blanket `at_most_once_emit`.
     2. *Does this pipeline intentionally checkpoint and keep earlier emits across downstream step retries (`pipeline.Progress` / saga)?* If yes, do **not** set `on_error_emit_count: 0` on the early step; guard `before -> after` with `causal_order` and retry safety with `retry_scope: in_process`.
     3. *Must effect `A` be visible downstream before trigger `B` fires?* If yes, add a `causal_order` rule locking `(before: A, after: [B])`.
     4. *If a Kafka/queue handler leaves a record uncommitted, does it rewind the cursor or pause & retry in-place?* Add `offset_safety` (`retry_containment: rewind_or_pause`) targeting the commit loop.

### 7.2 Phased Implementation Roadmap & Acceptance Criteria

| Phase | Deliverables & Files | Acceptance Criteria (Verifiable Checks) |
| --- | --- | --- |
| **Phase 1: Effect Timeline + `causal_order` + `reordered_effects` + `clock_rot_warning`** | `replay/replay.go`, `replay/driver.go`, `replay/verify.go`, `replay/invariants.go`, `internal/kconfig/kconfig.go`, `internal/kreport/` | 1. `StepResult.Effects` preserves exact `Seq`/wire order across `Output` and `Gateway` calls on both journal and host replay.<br>2. `causal_order` (`step` and `trace` scopes) catches swapped `before`/`after` pairs in unit tests and `kavach rules check --mutate` achieves 100% mutant catch rate.<br>3. `kavach diff` reports `reordered_effects` whenever a patch flips two mutating targets, and emits `clock_rot_warning` (plus `--rebase-timestamps` option) on unvirtualized aged payload TTLs. |
| **Phase 2: `sinks:` Metadata + `at_least_once_emit` + `retry_scope`** | `internal/kconfig/kconfig.go`, `replay/invariants.go`, `replay/explore.go` | 1. Zero-dep YAML parser round-trips `sinks:`, `causal_order`, `offset_safety`, `at_least_once_emit`, `retry_scope`, `retry_containment`.<br>2. `rules check` warns on `sink_semantics_conflict` and `saga_early_emit_conflict`.<br>3. `explore` downgrades identical-payload retries in `rebalance_redelivery`/`broker_duplicate` on `idempotent: true` sinks while failing payload divergence on the same `dedup_key`. |
| **Phase 3: `kavachkgo` Partition Ledger + `offset_safety` + `batch_commit_advance`** | `sdk/kavach-go/adapters/kavachkgo/ledger.go`, `kgo.go`, `replay/fault_variants.go`, `replay/explore.go`, `replay/shrink.go` | 1. `WrapCommitLoop` replays `kafka-batch:<topic>` offline with faithful `franz-go` eager `FetchCursor`, `PauseFetchPartitions`, `SetOffsets` rewind, stateful in-place `RecordBatch` retries, and `Rebalance` reset.<br>2. `offset_safety` emits `committed_past_failed` whenever a commit passes an unresolved failed offset and accepts both explicit rewind and `#894`-style pause+in-place retry.<br>3. `kavach explore` discovers commit-skip bugs automatically via `batch_commit_advance` and `kavach shrink` reduces failing batches to a minimal 2-step / 3-record capsule. |
| **Phase 4: Static `transport`/`clock` Scan + Skills + Lago PR `#894` & OpenMeter End-to-End Proof** | `internal/onboard/rules_scan.go`, `skills/kavach-setup/SKILL.md`, `skills/kavach-invariants/SKILL.md` | End-to-end dogfood test against `getlago/lago` (`030afa21` vs PR `#894` `4c2c32d2`) proves all 5 outcomes:<br>1. `rules scan --kinds transport,clock` flags pre-`#894` `consumer.go:92` (`commit_without_cursor_rewind`), clears `#894`'s `PauseFetchPartitions` loop, and flags `time.Since(event.IngestedTime())` in `pipeline/records.go`.<br>2. `kavach replay` without `--rebase-timestamps` fires `clock_rot_warning` on the Nov 25 capsule.<br>3. `kavach explore` on pre-`#894` Lago automatically finds `invariant_violated(no_skipped_uncommitted_offset)`.<br>4. Naive reorder patch (`ProduceEnrichedEvent` after `FlagSubscriptionRefresh`) is **rejected** by `enriched_before_api_triggers` + `reordered_effects`.<br>5. PR `#894` passes `kavach diff` as **`fixed`** across `in_process_retry`, `rebalance_redelivery`, `causal_order`, and `offset_safety`. |
