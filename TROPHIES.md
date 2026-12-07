# Trophies — Found with Kavach

21 bugs in 7 open-source backends, each reproduced from a `.kavach` capsule and fix-verified locally with `kavach diff` (`verdict: fixed`). Not yet reported upstream; maintainers have not confirmed them.

![Found with Kavach — 21 bugs in 7 open-source backends](assets/trophies.svg)

## [juspay/hyperswitch](https://github.com/juspay/hyperswitch) — Juspay Hyperswitch

- **Stars:** 45,859 · **Language:** `rust` · **Subpath:** `/` (repo root) · **Commit:** [`b748596a95b8`](https://github.com/juspay/hyperswitch/tree/b748596a95b8af82c1c550ee30876e4c08d3cffc) · **Atlas:** [juspay/hyperswitch](https://www.thekavachlabs.com/oss/juspay/hyperswitch)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `HS1` | VirInterpreterBackend Numeric NotEqual Double-Negation | `validation bypass` | Inverts /= routing DSL rules (!(ctx != prog) == (ctx == prog)), misrouting payments. | [`crates/euclid/src/frontend/ast/lowering.rs:72-96`](https://github.com/juspay/hyperswitch/blob/b748596a95b8af82c1c550ee30876e4c08d3cffc/crates/euclid/src/frontend/ast/lowering.rs#L72-L96) | 37/37 variants, 43/43 regressions (`fixed`) |
| `HS2` | IEEE-754 f64 Surcharge & Compounding Tax Overcharge | `numeric precision` | Float drift turns exact integer percentages into +1c overcharges on surcharge and tax. | [`crates/common_utils/src/types.rs:97-116`](https://github.com/juspay/hyperswitch/blob/b748596a95b8af82c1c550ee30876e4c08d3cffc/crates/common_utils/src/types.rs#L97-L116) | 37/37 variants, 47/47 regressions (`fixed`) |
| `HS3` | CLF 4-Decimal 100x Scaling & BHD 3-Decimal Truncation | `numeric precision` | Omits 4-decimal currency checks and formats 3-decimal currencies with {:.2}. | [`crates/common_utils/src/types.rs:452-486`](https://github.com/juspay/hyperswitch/blob/b748596a95b8af82c1c550ee30876e4c08d3cffc/crates/common_utils/src/types.rs#L452-L486) | 114/114 variants, 94/94 regressions (`fixed`) |

## [nautechsystems/nautilus_trader](https://github.com/nautechsystems/nautilus_trader) — NautilusTrader Core

- **Stars:** 31,728 · **Language:** `rust` · **Subpath:** `/` (repo root) · **Commit:** [`056f31ebd43d`](https://github.com/nautechsystems/nautilus_trader/tree/056f31ebd43d84df9a3afde2e58ef2167759d061) · **Atlas:** [nautechsystems/nautilus_trader](https://www.thekavachlabs.com/oss/nautechsystems/nautilus_trader)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `N1` | OrderManager OUO Partial-Fill Hedge Under-Sizing | `partial commit/state leak` | Passes sibling leaves_qty instead of filled_qty() + leaves_qty, shrinking open hedge orders. | [`crates/execution/src/order_manager/manager.rs:538-548`](https://github.com/nautechsystems/nautilus_trader/blob/056f31ebd43d84df9a3afde2e58ef2167759d061/crates/execution/src/order_manager/manager.rs#L538-L548) | 45/45 variants, 42/42 regressions (`fixed`) |
| `N2` | OrderMatchingEngine Overwrites Total Quantity on OUO Fill | `partial commit/state leak` | Drops engine_filled_qty(order) on L2 partial fills and ModifyOrder updates. | [`crates/execution/src/matching_engine/mod.rs:7972-8040`](https://github.com/nautechsystems/nautilus_trader/blob/056f31ebd43d84df9a3afde2e58ef2167759d061/crates/execution/src/matching_engine/mod.rs#L7972-L8040) | 47/47 variants, 44/44 regressions (`fixed`) |
| `N3` | Single-Currency MarginAccount Skips Foreign FX Liquidations | `validation bypass` | Buckets by settlement_currency without FX conversion, leaving insolvent USD/JPY positions unliquidated. | [`crates/backtest/src/exchange.rs:1802-1905`](https://github.com/nautechsystems/nautilus_trader/blob/056f31ebd43d84df9a3afde2e58ef2167759d061/crates/backtest/src/exchange.rs#L1802-L1905) | 58/58 variants, 45/45 regressions (`fixed`) |

## [getlago/lago](https://github.com/getlago/lago) — Lago — Events Processor

- **Stars:** 10,908 · **Language:** `go` · **Subpath:** `events-processor` · **Commit:** [`1a30b73b951c`](https://github.com/getlago/lago/tree/1a30b73b951cc14e329605b1329207ffbb93fc8c) · **Atlas:** [getlago/lago](https://www.thekavachlabs.com/oss/getlago/lago)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `L1` | Non-Atomic Kafka Emit Before Retryable Redis Check | `retry/duplicate` | Transient Redis error during Kafka retry bills customer usage twice (total_in_advance = 2). | [`events-processor/processors/events_processor/processor.go:53-78`](https://github.com/getlago/lago/blob/1a30b73b951cc14e329605b1329207ffbb93fc8c/events-processor/processors/events_processor/processor.go#L53-L78) | 64/64 variants, 10/10 regressions (`fixed`) |
| `L2` | BadgerDB Cache vs SQL date_trunc Boundary Mismatch | `numeric precision` | Raw microsecond comparisons silently drop active grace-period subscriptions. | [`events-processor/cache/subscriptions.go:60-65`](https://github.com/getlago/lago/blob/1a30b73b951cc14e329605b1329207ffbb93fc8c/events-processor/cache/subscriptions.go#L60-L65) | 64/64 variants, 10/10 regressions (`fixed`) |
| `L3` | IEEE-754 Unix Float Timestamp 1ms Subtraction Drift | `numeric precision` | Loses 1ms on 496/1,000 sub-second timestamps, dropping boundary billing events. | [`events-processor/utils/time.go:42-48`](https://github.com/getlago/lago/blob/1a30b73b951cc14e329605b1329207ffbb93fc8c/events-processor/utils/time.go#L42-L48) | 64/64 variants, 10/10 regressions (`fixed`) |

## [hatchet-dev/hatchet](https://github.com/hatchet-dev/hatchet) — Hatchet Durable Workflows

- **Stars:** 8,329 · **Language:** `go` · **Subpath:** `/` (repo root) · **Commit:** [`26386fbc3fea`](https://github.com/hatchet-dev/hatchet/tree/26386fbc3feaf7e9e66447bd1c17edf437a695e8) · **Atlas:** [hatchet-dev/hatchet](https://www.thekavachlabs.com/oss/hatchet-dev/hatchet)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `HT1` | Sticky Mode Bypasses Required Worker PCI Labels | `validation bypass` | Sticky SOFT/HARD scheduling routes sensitive compliance_zone workloads to non-compliant workers. | [`pkg/scheduling/v1/scheduler.go:1473-1541`](https://github.com/hatchet-dev/hatchet/blob/26386fbc3feaf7e9e66447bd1c17edf437a695e8/pkg/scheduling/v1/scheduler.go#L1473-L1541) | 62/62 variants, 43/43 regressions (`fixed`) |
| `HT2` | BatchScheduler Partial Commit Leaks unackedSlots | `partial commit/state leak` | Multi-queue Postgres SQLSTATE 40001 fault permanently leaks worker slots and strands committed runs. | [`pkg/scheduling/v1/batch_scheduler.go:775-1057`](https://github.com/hatchet-dev/hatchet/blob/26386fbc3feaf7e9e66447bd1c17edf437a695e8/pkg/scheduling/v1/batch_scheduler.go#L775-L1057) | 53/53 variants, 19/19 regressions (`fixed`) |
| `HT3` | DAG Operator Bypasses Multi-Group AND Event Gates | `validation bypass` | evaluateParentConditions skips mandatory compliance USEREVENT gates on SKIP/CANCEL. | [`pkg/operator/dagoperator/dag.go:485-556`](https://github.com/hatchet-dev/hatchet/blob/26386fbc3feaf7e9e66447bd1c17edf437a695e8/pkg/operator/dagoperator/dag.go#L485-L556) | 47/47 variants, 0/0 regressions (`fixed`) |

## [openmeterio/openmeter](https://github.com/openmeterio/openmeter) — OpenMeter

- **Stars:** 2,460 · **Language:** `go` · **Subpath:** `/` (repo root) · **Commit:** [`f2da4096547f`](https://github.com/openmeterio/openmeter/tree/f2da4096547f9e7f69ce1e2cde0525c2c2c01cea) · **Atlas:** [openmeterio/openmeter](https://www.thekavachlabs.com/oss/openmeterio/openmeter)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `O1` | Recurring Grant Snapshot Resume Double-Credit | `retry/duplicate` | Resuming from a reset-boundary snapshot re-applies recurring grants, minting +120 phantom credits. | [`openmeter/credit/engine/run.go:170-174`](https://github.com/openmeterio/openmeter/blob/f2da4096547f9e7f69ce1e2cde0525c2c2c01cea/openmeter/credit/engine/run.go#L170-L174) | 37/37 variants, 46/46 regressions (`fixed`) |
| `O2` | Entitlement Balance History 2x Overage Inflation | `retry/duplicate` | Seeds anchor with end-of-segment overage instead of OverageAtStart, doubling reported overage. | [`openmeter/entitlement/metered/balance.go:285-288`](https://github.com/openmeterio/openmeter/blob/f2da4096547f9e7f69ce1e2cde0525c2c2c01cea/openmeter/entitlement/metered/balance.go#L285-L288) | 43/43 variants, 42/42 regressions (`fixed`) |
| `O3` | Multi-Reset Scheduled Grant Pairing Failure | `partial commit/state leak` | Period 1 crashes in ExactlyForGrants when a future scheduled grant activates post-reset. | [`openmeter/credit/engine/run.go:56-64`](https://github.com/openmeterio/openmeter/blob/f2da4096547f9e7f69ce1e2cde0525c2c2c01cea/openmeter/credit/engine/run.go#L56-L64) | 52/52 variants, 38/38 regressions (`fixed`) |

## [formancehq/ledger](https://github.com/formancehq/ledger) — Formance Ledger v3

- **Stars:** 1,485 · **Language:** `go` · **Subpath:** `/` (repo root) · **Commit:** [`c3dc255e2eac`](https://github.com/formancehq/ledger/tree/c3dc255e2eacda0ce4c44799ea8cd57ba5198805) · **Atlas:** [formancehq/ledger](https://www.thekavachlabs.com/oss/formancehq/ledger)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `F1` | Skipped Duplicate Order Leaks Metadata Budget | `retry/duplicate` | Retrying an atomic settlement batch charges discarded duplicate metadata against METADATA_LIMIT_EXCEEDED. | [`internal/domain/processing/processor.go:324-358`](https://github.com/formancehq/ledger/blob/c3dc255e2eacda0ce4c44799ea8cd57ba5198805/internal/domain/processing/processor.go#L324-L358) | 40/40 variants, 40/40 regressions (`fixed`) |
| `F2` | CreateLedger Chart-of-Accounts Validation Bypass | `validation bypass` | Omits ValidateSegmentTypes & PatternsConflict, silently shadowing ACCOUNT_TYPE_TRANSIENT. | [`internal/domain/processing/processor_ledger.go:53-70`](https://github.com/formancehq/ledger/blob/c3dc255e2eacda0ce4c44799ea8cd57ba5198805/internal/domain/processing/processor_ledger.go#L53-L70) | 39/39 variants, 40/40 regressions (`fixed`) |
| `F3` | v2-to-v3 Mirror Pre-Epoch Timestamp uint64 Underflow | `numeric precision` | Unchecked uint64(ts.UnixMicro()) wraps pre-1970 backdated timestamps to +586,524 AD. | [`internal/adapter/v2/translator.go:208-213`](https://github.com/formancehq/ledger/blob/c3dc255e2eacda0ce4c44799ea8cd57ba5198805/internal/adapter/v2/translator.go#L208-L213) | 79/79 variants, 80/80 regressions (`fixed`) |

## [blnkfinance/blnk](https://github.com/blnkfinance/blnk) — Blnk Finance

- **Stars:** 598 · **Language:** `go` · **Subpath:** `/` (repo root) · **Commit:** [`064daa37b90e`](https://github.com/blnkfinance/blnk/tree/064daa37b90e279f5b73957fc2239e0cd886db0c) · **Atlas:** [blnkfinance/blnk](https://www.thekavachlabs.com/oss/blnkfinance/blnk)

| ID | Bug | Class | Impact | Code Ref | Variants Passed |
| --- | --- | --- | --- | --- | --- |
| `B1` | Repeated-Identifier Split Overwrite & Misdirection | `partial commit/state leak` | Repeating a payee ID in a split overwrites the earlier share and credits it to an unrelated party. | [`model/transaction.go:165`](https://github.com/blnkfinance/blnk/blob/064daa37b90e279f5b73957fc2239e0cd886db0c/model/transaction.go#L165) | 52/52 variants, 36/36 regressions (`fixed`) |
| `B2` | Mixed Fixed + Percentage Split Over-Allocation | `validation bypass` | Validates % <= 100 and fixed <= total separately, allowing >100% over-debits before abort. | [`model/transaction.go:229-235`](https://github.com/blnkfinance/blnk/blob/064daa37b90e279f5b73957fc2239e0cd886db0c/model/transaction.go#L229-L235) | 52/52 variants, 36/36 regressions (`fixed`) |
| `B3` | Sync Atomic Bulk Split Rollback Drop | `partial commit/state leak` | Atomic bulk abort fails to link split legs via QUEUED_PARENT_TRANSACTION, leaving debits committed. | [`transaction_queue.go:97-128`](https://github.com/blnkfinance/blnk/blob/064daa37b90e279f5b73957fc2239e0cd886db0c/transaction_queue.go#L97-L128) | 104/104 variants, 72/72 regressions (`fixed`) |
