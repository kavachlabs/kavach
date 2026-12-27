# Pure-Go Multi-Language AST / Tree-Sitter Frontend (`internal/astfe`)

- **Status:** Implemented (Waves 1–3 Verified)
- **Measured Metrics (`CGO_ENABLED=0`, `grammar_subset` across all 15 grammars):**
  - Stripped binary sizes: `kavach` `21M` (`linux/arm64`), `22M` (`darwin/arm64`), `23M` (`linux/amd64`); `kavach-atlas` `14M` (`linux/amd64`, zero `os/exec` reachability verified with and without `grammar_subset` tags).
  - Latency: `4.9 ms` (`kavach atlas ./examples/ledger/sdk`, 11 files); `1.71 s` full 11-language scan across the entire `kavach` monorepo (`566` files, `8,634` decls, `9,118` `EXTRACTED` + `2,669` `INFERRED` + `72` `AMBIGUOUS` edges).
  - Verification: `go test ./...` green across all packages (including `TestUnseenOp` and all 5 `unseenAxis` cases in `TestShortIncidentsWithASTVocab`); `kavach-enterprise` C++23 strict build + `operator_sim_test` & `fleet_replay_link_test` 100% green.
- **Target Packages:**
  - `kavach`: `internal/astfe/*`, `internal/kmap/core/*`, `internal/onboard/core/*`, `internal/atlas/*`, `replay/{variants.go,variants_fields.go,verify.go,explore.go,explore_streams.go,coverage.go}`, `cmd/kavach/{diff.go,explore.go,affected.go,main.go}`, `.github/workflows/release.yml`
  - `kavach-enterprise`: `include/kavach/daemon/fleet_replay.hpp`, `include/kavach/daemon/cli.hpp`
- **External Cost:** `$0.00` LLM tokens, `CGO_ENABLED=0`, zero `os/exec` reachability in `kavach-atlas`.

---

## 1. Architectural Strategy (Borrowed From Graphify `v8` + Extended For ART)

Rather than rebuilding a noisy 4,000-node code wiki or shipping a Python sidecar / CGo C toolchain, Kavach embeds a pure-Go Tree-sitter frontend (`github.com/odvcencio/gotreesitter` with `grammar_subset` build tags + stdlib `go/ast` for Go) that walks each source file **once** to emit a language-agnostic `FileFacts` IR, resolves multi-hop cross-file & interface edges deterministically (`EXTRACTED` / `INFERRED` / `AMBIGUOUS`), and outputs three verification artifacts:

1. **5-Column State-Effect Topology (`kmap.Spec` / `map.json`)** with multi-hop cross-file & interface effect propagation and honest static provenance alongside proof state (`enforced` / `implied` / `verified`).
2. **Per-Entrypoint Domain Vocabulary (`VocabDict` / `.kavach/vocab.json`)** extracting `switch`/`match`/`if ==`/enum/SQL `CHECK`/struct JSON tag literals to feed `kavach diff` and `explore` (closing the `"restock" → "return"` 42-replay closed-world blind spot).
3. **Fault Schedule Targets & Reverse-BFS Blast Radius (`FaultTarget`, `AffectedReport`)** pinpointing cross-hop non-atomic transaction seams (`BeginTx`/`$transaction`/`@Transactional` escapes) for `kavach explore` (`schrodinger`) and mapping PR diffs backward to affected entrypoints + edited AST branch ranges for `--simulate-pr` and `uncovered_patch_branch`.

### Supported Languages (Tier 1 + Tier 2)

| Tier | Languages | Parser Backend |
| :--- | :--- | :--- |
| **Tier 1 (Core Backend)** | Go, TypeScript, TSX, JavaScript, Rust, Python, Ruby, SQL | `go/ast` (Go) + pure-Go `gotreesitter` |
| **Tier 2 (Enterprise & SDKs)** | Java, Kotlin, C#, PHP, Elixir, C, C++, Protobuf | pure-Go `gotreesitter` (`LanguageConfig` tables) |

---

## 2. Complete 3-Wave Implementation Plan

### Wave 1 — Foundation, Pure-Go `gotreesitter`, Core IR, Go Native Adapter & AST Vocabulary → `kavach diff` / `explore`
- **W1.1 · Dependency & Build Guardrails:** Add `github.com/odvcencio/gotreesitter`, verify `CGO_ENABLED=0` cross-builds, `TestZeroOSExecReachability` in `cmd/kavach-atlas`, and grammar-subset binary size.
- **W1.2 · Core IR & Untrusted-Input Safety (`internal/astfe/{ir.go,limits.go}`):** Define `FileFacts`, `Decl`, `ImportFact`, `ExportFact`, `CallFact`, `TxScope`, `BranchLiteral`, `EntrypointFact`, `SinkFact`, `Provenance` (`EXTRACTED`/`INFERRED`/`AMBIGUOUS`), `Graph`, per-file size (`256 KiB`) & minified-line guards, and immediate CST disposal.
- **W1.3 · Table-Driven CST Engine (`internal/astfe/engine.go`):** Port Graphify's `LanguageConfig` recursive walker (decls, imports, exports, calls, closure/function boundaries, receiver/arity capture, branch literal & tx-scope hooks).
- **W1.4 · Native Go Adapter (`internal/astfe/lang_go.go`):** Emit full `FileFacts` via `go/ast` (structs, JSON field tags, interfaces & embeds, `switch`/`if` literals, `BeginTx`/`Commit`, SQL/Redis/Kafka/HTTP/Queue effects).
- **W1.5 · Vocabulary Harvester & Replay Mutator Hook (`internal/astfe/vocab.go`, `replay/{variants.go,variants_fields.go,verify.go,explore.go}`, `cmd/kavach/{diff.go,explore.go}`):**
  - Walk reachable callees from each entrypoint to build field-bound literal dictionaries + absent struct-field key hints (`Vocab`).
  - Wire `VariantOptions.Vocab` / `VerifyOptions.Vocab` / `ExploreOptions.Vocab` into `fieldReplacementsWith` & `fieldMutationsWith` (bounded to preserve `MaxCandidates = 64`), plus CLI `--vocab` / `--source-dir` / auto `.kavach/vocab.json` support.
  - **Gate:** Prove [bench/unseen_test.go](file:///Users/koustav/code/kavach-labs/kavach/bench/unseen_test.go) (`nil-map`) and `short_test.go` (`nil-map/1-3` & `empty-order/1-2`) reject narrow fixes with `StatusVariantFailed` when AST vocabulary is supplied!

### Wave 2 — Multi-Language Frontends (Tier 1 + Tier 2), Two-Pass Cross-File & Interface Resolver, and `kmap/core` + `atlas` Integration
- **W2.1 · Tier 1 Frontends (`internal/astfe/{lang_jsts.go,lang_rust.go,lang_python.go,lang_ruby.go,lang_sql.go}`):** TS/TSX/JS (routes, Prisma/Drizzle/`pg`/`ioredis`/KafkaJS/BullMQ, Zod/union literals, `$transaction`, barrel exports & `tsconfig.json` aliases), Rust (Actix/Axum/SQLx/Diesel/SeaORM/`rdkafka`, `match`/enums, `impl Trait for Struct`, `begin()`/`commit()`), Python (FastAPI/Django/Flask/SQLAlchemy/`asyncpg`/Celery, `Enum`/`Literal`/`match`, `with session.begin()`), Ruby (Rails/Sinatra/Sidekiq/ActiveRecord, `transaction`, `?`/`!`/`=` sanitization), SQL (`CREATE TABLE`/`CHECK`/`UNIQUE`/`FK`/`ENUM`).
- **W2.2 · Tier 2 Frontends (`internal/astfe/lang_tier2.go`) & Manifest Detection (`internal/onboard/core/detect.go`):** Java, Kotlin, C#, PHP, Elixir, C/C++, Protobuf via `LanguageConfig` tables + `pom.xml`/`build.gradle`/`*.csproj`/`composer.json`/`mix.exs` detection.
- **W2.3 · Two-Pass Cross-File & Interface Resolver (`internal/astfe/{resolve.go,dispatch.go}`):**
  - Pass 1: declaration + barrel export indexing.
  - Pass 2: cross-file import/call linking (`EXTRACTED`) + suffix-gated `ResolverRegistry` interface/trait dispatch (`INFERRED` / `AMBIGUOUS` — Go structural method sets with `<= 10` cap + same-pkg unexported guard; OOP `implements` with `match_arity=True`; Rust `impl Trait`; dynamic receiver binding).
  - Transitive multi-hop effect propagation (`Controller → Service → Interface → Store → PG/Kafka`).
- **W2.4 · Single-Pass `kmap/core` & `atlas` Integration (`internal/kmap/core/{auto.go,auto_astfe.go,spec.go}`, `internal/atlas/atlas.go`):**
  - Feed resolved multi-hop `astfe.Graph` effects into `AutoSpecFromFS` across all Tier 1 + Tier 2 languages, attach `provenance` (`EXTRACTED`/`INFERRED`) onto `kmap.Edge`, and build `astfe.Graph` once inside `atlas.AnalyzeFS`.

### Wave 3 — Cross-Hop Schrödinger Seams, `onboard/core` Rules Upgrade, Reverse-BFS Blast-Radius PR Gate (`kavach affected` + `uncovered_patch_branch` + `--simulate-pr`), & Release Polish
- **W3.1 · Cross-Hop Transaction Seam Analysis & Fault Targeting (`internal/astfe/seams.go`, `internal/onboard/core/rules_scan.go`, `replay/{explore.go,explore_streams.go,schrodinger.go}`):**
  - Trace `TxScopes` across resolved call hops to flag non-atomic side effects outside/before `Commit` across all Tier 1 + Tier 2 languages.
  - Feed prioritized `FaultTargets` (`(entrypoint, gateway, op_index)`) into `kavach explore` so Schrödinger fault schedules target exact non-atomic seams first.
- **W3.2 · Reverse-BFS Blast Radius (`internal/astfe/affected.go`), `kavach affected` CLI, & `uncovered_patch_branch` Gate (`replay/coverage.go`, `replay/verify.go`, `cmd/kavach/affected.go`, `kavach-enterprise/include/kavach/daemon/fleet_replay.hpp`):**
  - Reverse BFS over `calls`/`imports`/`dispatches_to`/`implements` from edited `(file, line_range)` hunks → `{affected_entrypoints, affected_symbols, edited_branches}`.
  - New `kavach affected` subcommand (`--dir`, `--hunk`, `--diff`, `--json`).
  - `CheckPatchBranches` in `replay/coverage.go` + `StatusUncoveredPatchBranch` (`uncovered_patch_branch`) when an edited AST branch gets `0` hits during replay.
  - Entrypoint filter in `kavach-enterprise`'s `FleetReplayConfig` (`--affected-entrypoints` / `--affected-json`) so `--simulate-pr` hydrates only matching `.kar` capsules from the 7-day Immunity Vault.
- **W3.3 · Release Pipeline & Full Verification:** Update `.github/workflows/release.yml` with `grammar_subset` tags, run full `go test ./...`, `TestZeroOSExecReachability`, `CGO_ENABLED=0` cross-builds, binary size & `<500 ms` parse latency benchmarks, and C++ fleet replay verification.
