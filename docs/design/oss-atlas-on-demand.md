# Visual Invariant Atlas (`kavachlabs.dev/<owner>/<repo>`)

- **Status:** Draft Spec v2 (AST + `kavach map`-First Architecture — Deferred for Phase 1 / Phase 2 GTM launch)
- **Target Packages:**
  - `kavach`: `cmd/kavach/atlas.go`, `cmd/kavach-atlas/main.go`, `internal/onboard/{detect.go,doctor.go,rules_scan.go}`, `internal/kmap/{spec.go,auto.go,auto_invariants.go,evidence.go,assets/}`
  - `web`: `app/(site)/oss/page.tsx`, `app/(site)/oss/[owner]/[repo]/page.tsx`, `app/oss/md/[owner]/[repo]/route.ts`, `app/api/oss/mcp/route.ts`, `app/og/oss/[owner]/[repo]/route.tsx`, `lib/oss-atlas.ts`, `content/oss-verified/`, `next.config.ts`
- **External Cost:** `$0.00` LLM tokens per scan (100% deterministic AST/schema/state extraction + immutable SHA object cache)

---

## 1. Motivation & Strategic Positioning: "DeepWiki for System Invariants"

Cold-opening unsolicited PRs on open-source repositories creates maintainer friction and risks spam perception. A **URL-swappable public atlas** (`github.com/<owner>/<repo>` → `kavachlabs.dev/<owner>/<repo>`) turns distribution into a **100% pull mechanic**—but to earn real developer pull, it cannot be another static linter table or a weaker clone of DeepWiki.

**DeepWiki extracts *prose documentation* from code** (*"what does this file do?"*).  
**Kavach Atlas extracts *system invariants* visually into `kavach map`** (*"what MUST stay true in this codebase, where is it enforced, and where can it break?"*).

| Dimension | DeepWiki (`deepwiki.com`) | Kavach Visual Invariant Atlas (`kavachlabs.dev`) |
| :--- | :--- | :--- |
| **Core artifact** | Multi-page LLM prose + static Mermaid diagrams | Interactive 5-column **`kavach map`** (`Entries → Handlers → State → Sinks → Invariants`) |
| **Accuracy** | LLM-synthesized edges can hallucinate or drift | **100% AST/schema-verified** nodes, call paths, and inline source excerpts (`file:line`) |
| **Cold latency & cost** | Multi-minute indexing queue, high LLM token burn | **50 ms – 2.5 s** deterministic AST pass, **`$0.00` LLM tokens** |
| **What it reveals** | Happy-path file & module summaries | **Hidden laws:** SQL `CHECK`/`UNIQUE` constraints, state machines, domain guards, retry/offset/effect-order contracts, and replay proofs |
| **Coding-agent MCP** | Prose wiki pages (`read_wiki_contents`) | Structured, token-lean **Invariant Graph MCP** (`atlas_list_invariants`, `atlas_trace_invariant`, `atlas_export_contract`) |
| **Private repos** | Cloud-only SaaS upload | **100% offline local parity:** `kavach map --auto --open` + `kavach mcp` runs the exact same engine with zero upload |

### Positioning Guardrail: Never Look Like a Static Linter
Kavach’s moat is **deterministic fault replay**, not noisy static alerts. Publicly stamping an arbitrary third-party repo with "High-Confidence Bug" from heuristics invites HN/maintainer pushback and muddies positioning.

Every extracted Invariant card therefore carries an explicit, honest **Proof State**:
1. **`enforced`** — Statically backed by a SQL `CHECK`/`UNIQUE`/`FK` constraint, explicit state-machine transition guard, or domain validation guard (with linked negative test where present).
2. **`implied`** — Inferred from handler/sink/transport topology (e.g., `at_most_once_emit`, `offset_safety`, `causal_order`, `expiry_monotonicity`) and **unverified under faults** until replayed. Exposed call paths carry a concrete **Fault Hypothesis** (e.g., *"Inject `REDIS_LOADING` after Kafka emit + redeliver"*).
3. **`verified`** — Deterministically proven across mutated failure schedules via `.kavach` replay (either curated `content/oss-verified/` Gold Overlays or live CI results via GitHub OIDC badge ingest from [pr-badges-and-verification-cards.md](pr-badges-and-verification-cards.md)).

---

## 2. Goals & Non-Goals

### Goals
- **Visual Invariant Extraction on Day 0 (`< 3 s` p95 cold):** Turn any public stateful repository into an interactive `kavach map` where Column 5 (`Invariants`) is populated automatically from AST, SQL schemas, state machines, and transport rules—no pre-existing `.kavach/invariants.yaml` required.
- **Single Shared Engine (`local CLI` = `public Web`):** Local `kavach map --auto --open` and public `kavachlabs.dev/<owner>/<repo>` run the exact same `kmap` extraction, flow synthesis, and interactive canvas.
- **Sub-50 ms Cached Reads:** Immutable `AtlasBundleV2` JSON cached in R2 / Vercel Blob keyed by analyzer version, repo, commit SHA, and subpath, served via Next.js 16 Cache Components (`"use cache"`).
- **Monorepo Subservice Support:** Automatically discover stateful sub-packages (`getlago/lago` → `events-processor/`, `medusajs/medusa`, `calcom/cal.com`) and switch cleanly via `?service=<subpath>`.
- **Interactive Contract Export:** Clicking checkboxes on visual Invariant cards live-compiles `.kavach/invariants.yaml` + a 1-click CLI/agent setup prompt.
- **First-Class Agent Surfaces:** Expose both `/oss/<owner>/<repo>.md` and a zero-auth public Streamable HTTP MCP server (`https://mcp.kavachlabs.dev/mcp`) backed by the same cached invariant graph.

### Non-Goals
- Executing *any* code, compiler, build script, or package manager (`go list`, `npm install`, `cargo metadata`, `build.rs`) from untrusted repositories.
- Calling LLMs to invent architecture diagrams or prose summaries on cold scans.
- Manufacturing fake invariants for pure UI/CSS/CLI repositories (render an honest, cached empty state instead).
- Running live Docker Compose or `kavach explore` fault injection on arbitrary untrusted repos on our servers (live replay proofs come from curated Gold Overlays, CI OIDC ingestion, or local CLI runs).

---

## 3. URL Design, Canonical Hosts & Agent Surfaces

`web/lib/site.ts` uses `https://www.thekavachlabs.com` as canonical `SITE_URL`; all redirects target `www.` directly to avoid double-redirect hops for browsers and OG unfurlers.

| Surface / URL | Behavior |
| :--- | :--- |
| `https://www.thekavachlabs.com/oss` | Atlas directory & search bar (`owner/repo` input + category chips: Ledgers, Billing, Queues, Workflows, Payments + Replay-Verified showcases). |
| `https://www.thekavachlabs.com/oss/<owner>/<repo>` | Canonical Visual Invariant Atlas (`?service=<subpath>` selects a monorepo service; defaults to highest-signal stateful service). |
| `https://www.thekavachlabs.com/oss/<owner>/<repo>.md` | Plain Markdown invariant contract & topology summary (rewritten via `next.config.ts` → `/oss/md/[owner]/[repo]`). |
| `https://www.thekavachlabs.com/og/oss/<owner>/<repo>` | Dynamic OG share card (**strictly cache-only**—never triggers a cold scan; falls back to lightweight GitHub metadata card if uncached). |
| `https://kavachlabs.dev/<owner>/<repo>` | Direct URL-swap alias (`github.com` → `kavachlabs.dev`), edge-redirecting (`308`) directly to `https://www.thekavachlabs.com/oss/<owner>/<repo>`. |
| `https://mcp.kavachlabs.dev/mcp` | Public Streamable HTTP MCP endpoint exposing `atlas_list_invariants`, `atlas_trace_invariant`, and `atlas_export_contract` over cached `AtlasBundleV2` data (rewritten to `/api/oss/mcp`). |

---

## 4. End-to-End Architecture & Zero-Disk Streaming Flow

Rather than extracting untrusted GitHub tarballs onto `/tmp` in Node and spawning Go over disk, Next.js pipes `codeload.github.com` directly into a slim static `kavach-atlas` Go binary (`--tarball -`). Go’s stdlib `compress/gzip` + `archive/tar` filters allowlisted files straight into a bounded **in-memory `fs.FS`** (`fstest.MapFS`), eliminating `/tmp` exhaustion (Vercel 512 MB cap), symlink/zip-slip traversal, disk I/O latency, and cleanup races.

```mermaid
sequenceDiagram
    participant Browser
    participant Next as "Next.js 16 (/oss/[owner]/[repo])"
    participant Store as "R2 / Vercel Blob Cache"
    participant GH as "GitHub API + Codeload CDN"
    participant Bin as "kavach-atlas (Slim Go Binary, stdin tarball)"

    Browser->>Next: GET /oss/getlago/lago
    Next->>GH: GET /repos/getlago/lago (If-None-Match ETag, cached 1h)
    GH-->>Next: "{ default_branch, size, stars, head_sha } (or 304 free)"
    Next->>Store: GET atlas/v2/<analyzer_ver>/getlago/lago/<sha>/<subpath>.json
    alt Cache Hit (~99% of traffic)
        Store-->>Next: AtlasBundleV2 JSON (+ optional verified/CI overlay)
        Next-->>Browser: Stream SSR HTML (< 50ms)
    else Cold Miss (Rate-limited via WAF/Redis, coalesced)
        Next-->>Browser: Suspense skeleton ("Streaming AST -> Extracting Invariants...")
        Next->>GH: Stream codeload.github.com/getlago/lago/tar.gz/<sha>
        GH-->>Bin: Pipe compressed stream to stdin (40 MiB / 8s hard cap)
        Bin->>Bin: Filter allowlisted source files into bounded in-memory fs.FS
        Bin->>Bin: Single-pass Detect + AST + Rules + kmap Invariant & Flow Synthesis
        Bin-->>Next: AtlasBundleV2 JSON with Model.Evidence (stdout, 50ms-2.5s)
        Next->>Store: PUT atlas/v2/<analyzer_ver>/getlago/lago/<sha>/<subpath>.json (immutable)
        Next-->>Browser: Stream Interactive Visual Invariant Map
    end
```

---

## 5. Part A (`kavach` Repo): AST Visual Invariant Extraction Engine

Today, producing a full onboarding + map + rules view requires four separate walks (`DetectRepo`, `ScanRepo`, `ScanRules`, `AutoSpecFromDir`), `kmap/auto.go` leaves Column 5 (`Invariants`) empty unless `.kavach/invariants.yaml` already exists, and `AutoSpecFromDir` leaks tracing hooks (such as `datadogConsumeHook`) into Column 2.

### 5.1 Single-Pass `fs.FS` Core, Monorepo Discovery & Driver Accuracy (`internal/onboard`)

1. **In-Memory `fs.FS` Support:** Refactor `DetectRepo`, `ScanRepo`, `ScanRules`, and `AutoSpecFromDir` to accept `fs.FS` (wrapping `os.DirFS(dir)` for CLI paths and bounded `fstest.MapFS` for `--tarball -`).
2. **Monorepo Subservice Discovery (`DiscoverServices(fsys)`):**
   - Walk up to depth 3 (skipping `vendor/`, `node_modules/`, `.git/`, `testdata/`, `examples/`, `bench/`, `docs/`, `dist/`, `build/`, `target/`) for `go.mod`, `package.json`, `Cargo.toml`, `pyproject.toml`, and `Gemfile`.
   - Score candidate roots by `(statefulDriverCount desc, handlerCount desc)` so backend worker directories (like `events-processor/` in `getlago/lago`) win over frontend/docs roots.
3. **Fix False-Positive `stateful_supported` Detection (`detect.go`):**
   - **Exclude `devDependencies`** from `parsePackageJSON` driver scoring (currently `detect.go:322` scans `DevDependencies`, causing frontend repos with test-only `express`/`pg` to false-positive).
   - **Require real stateful infrastructure:** `next` (or standalone HTTP frameworks with zero DB/cache/queue/broker drivers and zero state/schema invariants) must **not** set `stateful_supported = true`.
4. **Expand Driver Catalogs to Match Real Backends (`detect.go`):**
   - **Go:** add `entgo.io/ent`, `github.com/jmoiron/sqlx`, `github.com/nats-io/nats.go`, `github.com/rabbitmq/amqp091-go`, `github.com/riverqueue/river`, `go.temporal.io/sdk`, `github.com/ClickHouse/clickhouse-go`, `github.com/gofiber/fiber`, `connectrpc.com/connect`.
   - **TypeScript:** add `bullmq`, `@mikro-orm/core`, `typeorm`, `sequelize`, `knex`, `@nestjs/core`, `amqplib`, `stripe`.
   - **Rust:** add `actix-web`, `diesel`, `sea-orm`, `tokio-postgres`, `tonic`, `lapin`, `deadpool-redis` (needed for real Rust backends like `juspay/hyperswitch` and `nautechsystems/nautilus_trader`).
   - **Python & Ruby (manifest parity with `rules_scan.go` which already scans `.py` and `.rb`):** parse `pyproject.toml` / `requirements.txt` (`sqlalchemy`, `asyncpg`, `psycopg`, `django`, `fastapi`, `celery`, `redis`, `aiokafka`) and `Gemfile` (`activerecord`, `sidekiq`, `karafka`, `redis`, `pg`).
5. **Memory-Bounded Go AST Concurrency Lint (`doctor.go`):**
   - Currently `doctor.go:224-243` retains every parsed `*ast.File` in `parsedGo` across the whole repo until `lintGoRepoConcurrency` runs. Group `.go` files by package directory, parse + scan + lint one package at a time, and drop ASTs per package so peak RSS stays well under `350 MiB` even on 5,000-file repos.

### 5.2 The 5-Source Visual Invariant Extractor (`internal/kmap/auto_invariants.go`)

Instead of dumping raw `ScanRules` rows into a table below the fold, synthesize **first-class `kmap.Node{Kind: "invariant"}` cards** wired directly into Column 5 of `kmap.Spec` from five deterministic AST/schema sources:

| Source (`onboard.ScanRules` / AST) | Extracted Invariant Card (`kind: "invariant"`) | Proof State | Graph Edge Wired |
| :--- | :--- | :--- | :--- |
| **1. SQL / ORM Schema (`schema`)** — `CHECK (balance >= 0)`, `UNIQUE (org_id, tx_id)`, `FK`, `FOR UPDATE` | `non_negative(<table>.<col>)`, `idempotency_key(<table>.<cols>)`, `referential_integrity` | `enforced` | Green **`checks`** edge: State/DB node → Invariant |
| **2. State Machines (`state`)** — status enums + transition `switch`/`match` guards | `state_machine(<entity>_status)` listing extracted states/transitions | `enforced` (guarded) or `implied` (unguarded writes) | **`checks`** / **`exposed`** edges from handlers mutating status → Invariant |
| **3. Domain Guards (`writes`)** — validation errors (`ErrInsufficientFunds`, `amount <= 0`, split-sum conservation, rollback checks) | `conservation(...)` / `domain_guard(<rule>)` linking enforcing line + matching negative test if found | `enforced` | **`checks`** edge: Handler → Invariant |
| **4. Transport & Effect Order (`transport`)** — `commit_without_cursor_rewind`, `async_emit_before_fallible_call` | `offset_safety(<consumer>)`, `at_most_once_emit(<sink>)`, `causal_order(<sink>, <store>)` | `implied` *(until replayed)* | Amber/red dashed **`exposed`** edge: Handler / Sink → Invariant + concrete `fault_hypothesis` |
| **5. Clock & Expiry Boundaries (`clock`)** — `wall_clock_expiry_condition` | `expiry_monotonicity(<handler>)` | `implied` *(until replayed)* | Amber dashed **`exposed`** edge: Handler → Invariant + `clock_jump` hypothesis |

**Deduplication & Ranking (Legibility Gate):**
- Merge multiple findings targeting the same `(sink/table/entity, rule_kind)` into a **single Invariant card** carrying multiple `Code` refs.
- Rank invariants (`verified` > `implied + exposed transport/clock` > `enforced schema/state` > `enforced domain guard`) and show the **top 12** on the primary canvas (`total_invariants` preserved with an "Expand all" filter in the left rail).
- Hard-exclude `docs` and `tests` as standalone invariant sources (`tests` are used *only* as corroborating evidence badges on an existing code/schema invariant).

### 5.3 Signal-First Graph Pruning, Auto-Flows & Inline Code Evidence (`internal/kmap/auto.go`)

1. **Prune Instrumentation & Noise from Column 2 (`handlers`):**
   - Filter out tracing/metrics/logging hooks (`*Hook`, `*Tracer`, `*Metrics`, `*Logger`, `OnFetchRecord*`, `OnProduceRecord*`—removing clutter like `datadogConsumeHook` currently seen in auto-scanned maps), middleware wrappers, CLI flag handlers, and unreferenced helper functions.
   - Cap Column 2 to the **top 18 domain handlers** prioritized by connectivity to extracted Invariants, State Stores, and Sinks (with remaining handlers collapsed into a single `other_handlers` overflow summary node if needed).
   - Note: `scanAutoTSFiles` already exists in `internal/kmap/auto.go:1138`; extend `auto.go` cleanly for Rust (`actix`/`axum`/`sqlx`/`diesel`/`rdkafka`) and Python/Ruby handler + gateway extraction so non-Go backends also render connected 5-column maps.
2. **Auto-Synthesize Guided Invariant Walkthroughs (`Spec.Flows[]`):**
   - `kmap.Spec` already models interactive step-by-step tours (`Flow{ ID, Title, Plain, Steps: []FlowStep{ Node, Text } }`).
   - For each top extracted Invariant (up to 8), deterministically trace the shortest causal chain `Entry → Handler → State/Gateway → Sink → Invariant` and emit a `Flow` whose step captions cite exact symbols and lines (e.g., *"1. Kafka record enters `EventProcessor.ProcessEvents` (`processor.go:30`)"* → *"2. Emits `kafka:events_charged_in_advance` (`processor.go:64`)"* → *"3. Fallible Redis lookup runs after emit (`processor.go:71`) — redelivery can re-enter Step 1"*).
3. **Zero-Disk `Model.Evidence` & GitHub `CodeBase`:**
   - Set `Group.CodeBase = "https://github.com/<owner>/<repo>/blob/<head_sha>/<subpath>/"` so `Spec.NormalizeAndValidate()` (`buildCodeLinks` in `spec.go:333`) automatically emits exact `#L<start>-L<end>` GitHub permalinks on every node.
   - Run `kmap.Build` with an `fs.FS`-backed `SourceRoot` so compact inline code excerpts (`Model.Evidence`, 3 lines context, bounded by `ExcerptMaxBytes`) ship directly inside the model—users read the exact enforcing/exposed code right inside the canvas without tab-switching to GitHub.

### 5.4 Additive Schema Extensions (`kmap.Model` v1 — Backwards Compatible)

All additions to `kmap.Spec` / `kmap.Model` are strictly optional fields on `kavach_map_model: 1` (fully compatible with [next-gen-replay-and-triage-ui.md](next-gen-replay-and-triage-ui.md)):

- **`kmap.Edge.Kind`:** Add `"exposed"` alongside `"calls" | "reads" | "writes" | "emits" | "checks" | "breaks" | "flows"` (`"exposed"` renders as an amber dashed edge for statically inferred unguarded paths; `"breaks"` stays strictly reserved for replay-proven violations).
- **`kmap.Node` (optional invariant metadata when `kind == "invariant"`):**
  ```go
  ProofState      string `json:"proof_state,omitempty"`      // "enforced" | "implied" | "verified"
  Category        string `json:"category,omitempty"`         // "schema" | "state" | "conservation" | "transport" | "clock"
  RuleKind        string `json:"rule_kind,omitempty"`        // "at_most_once_emit" | "offset_safety" | "causal_order" | "non_negative" | "state_machine" | ...
  FaultHypothesis string `json:"fault_hypothesis,omitempty"` // e.g. "Inject REDIS_LOADING after emit + redeliver"
  YAMLRule        string `json:"yaml_rule,omitempty"`        // Ready-to-export .kavach/invariants.yaml rule block
  DefaultSelected bool   `json:"default_selected,omitempty"` // Pre-checked in the interactive contract builder
  ```

### 5.5 Unified CLI & `AtlasBundleV2` Schema (`cmd/kavach/atlas.go`)

```text
kavach atlas [dir] [--tarball -|FILE] [--subpath REL] [--repo owner/repo] [--sha COMMIT] [--json] [--html FILE]
```

And `cmd/kavach-atlas/main.go` builds a **slim static binary** (`~5–7 MiB`, excluding Docker/compose/replay/embedded HTML assets) strictly for serverless web invocation, while `kavach map --auto --open` invokes the identical extraction library locally.

```ts
export type AtlasBundleV2 = {
  schema_version: "2.0";
  analyzer_version: string; // e.g. "atlas-ast-2026.12.1" — included in object-store cache key
  generated_at: string;
  scan_duration_ms: number;
  truncated?: boolean;
  repo: {
    owner: string;
    name: string;
    default_branch: string;
    head_sha: string;
    stars: number;
    description: string;
    license?: string;
  };
  selected_subpath: string; // "" for root, e.g. "events-processor"
  services: Array<{
    subpath: string;
    service: string;
    language: "go" | "typescript" | "rust" | "python" | "ruby" | "unknown";
    stateful_drivers_count: number;
    handlers_count: number;
    invariants_count: number;
  }>;
  stateful_supported: boolean; // true only when real state/queue/cache drivers or stateful invariants exist
  proof_tier: "ast_mapped" | "ci_verified" | "gold_showcase";
  summary: {
    files_scanned: number;
    drivers: Array<{
      name: string;
      language: string;
      category: "database" | "cache" | "queue" | "http" | "rpc";
      adapter: string;
      version?: string;
    }>;
    invariants_by_proof_state: {
      verified: number;
      implied: number;
      enforced: number;
    };
    invariants_by_category: Record<string, number>;
  };
  map_model: Record<string, unknown>; // Full kavach_map_model: 1 (Groups, Nodes, Edges, Flows, Evidence, optional Fixtures/Diffs)
  suggested_snippet: string;          // 6-line driver wrap snippet for detected stack
  starter_invariants_yaml: string;    // Default combined YAML from DefaultSelected invariants
  agent_setup_prompt: string;         // 1-click prompt for Claude Code / Cursor / Codex / Antigravity
};
```

---

## 6. Part B (`web` + Shared `kmap` Viewer): Visual Invariant Explorer UI

Rather than building a document page with a small diagram above a long static table, `/oss/[owner]/[repo]` puts the **interactive `kavach map` canvas** front and center—sharing the exact same visual invariant interaction model with local `kavach map --auto --open`.

### 6.1 Split-Workspace Page Anatomy (`/oss/[owner]/[repo]`)

```text
+------------------------------------------------------------------------------------------------+
| OSS Atlas / getlago / lago @1a30b73  [events-processor (Go) ▾]  ● Replay-Verified (64/64)      |
| 82 ms · 0 LLM tokens · 57 files   [Invariant Map | Live Fault Replay]   [.md] [Copy MCP]       |
+-----------------------+------------------------------------------------+-----------------------+
| INVARIANTS (7)        |   INTERACTIVE 5-COLUMN KAVACH MAP CANVAS       | INSPECTOR & CONTRACT  |
|                       |                                                |                       |
| VERIFIED / EXPOSED    |  [Entries] -> [Handlers] -> [State] -> [Sinks] | processor.go:53-78    |
| ☑ at_most_once_emit   |                                                |   62  ProduceCharged  |
|   kafka:charged  [!]  |   (Clicking an invariant isolates ONLY its     |   68  HasPayInAdvance |
| ☑ offset_safety       |    Entry -> Handler -> State -> Sink slice     |                       |
|   consumer.go    [!]  |    and dims unrelated nodes.)                  | Fault Hypothesis:     |
|                       |                                                | Inject REDIS_LOADING  |
| ENFORCED IN SCHEMA    |  [ Guided Flow Stepper: < Step 2 of 4 > ]      | at :68 + redeliver.   |
| ☑ idempotency_key     |  "Emits charged event before fallible Redis"   |                       |
|   events.tx_id   [✓]  |                                                | [Export YAML (3)]     |
| ☐ non_negative        |                                                | [6-Line Wrap] [Agent] |
+-----------------------+------------------------------------------------+-----------------------+
| Run this exact visual invariant map on your private repo (0 upload):                           |
|   brew install kavachlabs/tap/kavach && kavach map --auto --open             [Try Live Sim ->] |
+------------------------------------------------------------------------------------------------+
```

### 6.2 Core Visual Interactions (Why It Feels Better Than DeepWiki)

1. **Invariant-First Causal Slice Isolation:**
   - Clicking any Invariant card in the left rail (or Column 5) immediately dims unrelated nodes and spotlights **only** the causal path (`Entry → Handler → State/Gateway → Sink → Invariant`).
   - Enforced constraints glow green (`checks`); unguarded fault surfaces show amber dashed edges (`exposed`); replay-proven bugs show red (`breaks`).
2. **Synchronized Guided Flow Stepper (Auto-Generated `Spec.Flows`):**
   - Selecting an invariant activates its deterministic 3–5 step walkthrough bar at the bottom of the canvas (`< Step 1 / 4 >`), panning to each node and opening its inline `Model.Evidence` excerpt in the right drawer with the exact lines highlighted and linked to GitHub (`#L`).
3. **Interactive `.kavach/invariants.yaml` Contract Builder:**
   - Each extracted Invariant card has a checkbox. Toggling cards dynamically recomputes the right-drawer `.kavach/invariants.yaml` from each node’s `yaml_rule`, paired with the stack’s 6-line driver wrap (`suggested_snippet`) and a 1-click coding-agent prompt.
4. **Live Fault Replay Tab (`Gold Overlays` + `CI-Verified` Flywheel):**
   - **Curated Gold Showcases:** For the 7 verified engines (`lago`, `blnk`, `openmeter`, `hatchet`, `formance-ledger`, `nautilus-trader`, `hyperswitch`), `content/oss-verified/<owner>__<repo>.json` merges real `.kavach` fixtures, diffs, and `deck.js` replay timelines so users can toggle **`Invariant Map` | `Live Fault Replay`** and watch the invariant break on the old build and hold across all mutated variants.
   - **Live CI Auto-Upgrade:** Connect directly to [pr-badges-and-verification-cards.md](pr-badges-and-verification-cards.md) — whenever any public OSS repo runs `kavachlabs/kavach` in GitHub Actions with `upload_badge: true` (OIDC-verified), `POST /api/badge/ingest` writes a CI proof record that automatically upgrades its `/oss/<owner>/<repo>` page from `AST Invariant Map` → **`Replay-Verified (CI · N/N variants)`**.
5. **Honest Non-Stateful Empty State:**
   - When `stateful_supported === false` (e.g., `facebook/react`, `tailwindlabs/tailwindcss`), return in `< 1 s`, cache the negative result, and explain cleanly that Kavach maps stateful backend laws (databases, caches, queues, workflows), linking directly to the Gold Showcases and the local CLI command.

---

## 7. Part C: Public Invariant MCP (`mcp.kavachlabs.dev/mcp`)

DeepWiki’s quiet viral distribution channel is its zero-auth public MCP server. Kavach exposes an objectively denser, AST-verified public MCP endpoint over Streamable HTTP backed by the **exact same `AtlasBundleV2` cache** (zero extra compute on cache hits), with 100% tool-schema parity in local `kavach mcp` for private repos:

| MCP Tool | Input | Output |
| :--- | :--- | :--- |
| `atlas_list_invariants` | `{ repo, service? }` | Compact JSON list of all extracted invariants (`id`, `title`, `proof_state`, `category`, `rule_kind`, `fault_hypothesis`, `code_links`) + detected drivers. |
| `atlas_trace_invariant` | `{ repo, invariant_id, service? }` | Exact causal subgraph (`nodes`, `edges`, `flow.steps`) and bounded inline `Model.Evidence` source excerpts for that single invariant. |
| `atlas_export_contract` | `{ repo, invariant_ids?, service? }` | Executable `.kavach/invariants.yaml` + detected driver wrap snippet so an agent can wire and run `kavach explore` immediately. |

---

## 8. Security, Sandboxing & HN-Traffic Guardrails

All six guardrails are mandatory before opening arbitrary `<owner>/<repo>` URLs to the public internet:

1. **Strict Slug & Subpath Validation:**
   - `owner` and `repo` must match `/^[A-Za-z0-9_.-]{1,100}$/` (reject `.` / `..` / reserved paths); `?service=` must be a clean relative path with no `..`, leading `/`, or control characters.
2. **GitHub Metadata Quota Protection & Negative Caching:**
   - Authenticate `GET /repos/:owner/:repo` with a dedicated GitHub App installation token (`5,000–15,000 req/hr`) and send `If-None-Match` (`ETag`) so `304 Not Modified` responses cost **0 rate-limit quota**.
   - **Negative-cache** `404` / private, oversize (`> 250_000` KB without curated monorepo allowlist), and `stateful_supported: false` results for 15–60 min so bots or invalid URLs cannot drain GitHub quota.
   - Keep `/og/oss/[owner]/[repo]` **strictly cache-only** (never trigger a cold scan from X/Slack/Discord unfurlers), and serve `noindex` / `robots.txt` exclusions on non-prewarmed arbitrary `/oss/*` paths so search/SEO crawlers don't mass-scan random repos.
3. **Zero-Disk In-Memory Tarball Streaming (No `git`, No `/tmp`, No Shell `tar`):**
   - Stream `https://codeload.github.com/<owner>/<repo>/tar.gz/<head_sha>` straight into `kavach-atlas --tarball -`.
   - Enforce hard streaming limits inside Go’s `archive/tar` reader:
     - Abort if compressed stream exceeds `40 MiB` or wall time exceeds `8 s`.
     - Ignore all `TypeSymlink`, `TypeLink`, `TypeChar`, `TypeBlock`, `TypeFifo` entries, paths containing `..`, and ignored directories (`node_modules/`, `vendor/`, `.git/`, `dist/`, `build/`, `target/`, `testdata/`, `__snapshots__/`).
     - Load **only** allowlisted source/schema extensions (`.go`, `.mod`, `.ts`, `.tsx`, `.js`, `.mjs`, `.rs`, `.py`, `.rb`, `.sql`, `.proto`, `.yaml`, `.yml`, `.toml`, `package.json`, `Gemfile`, `requirements.txt`).
     - Skip individual files `> 1 MiB`; cap extraction at `5,000` files or `30 MiB` total uncompressed bytes (setting `truncated: true` rather than failing).
4. **Zero Untrusted Code Execution & Strict Memory/Timeout Bounds:**
   - `kavach-atlas` uses only `go/parser`, `go/ast`, RE2 regex/lexers, and JSON/YAML/TOML readers. Enforce via unit test that `os/exec` is never imported or reachable from `cmd/kavach-atlas`.
   - Spawn `kavach-atlas` with minimal env (`PATH=""`, `HOME=/tmp/empty`, `GOMEMLIMIT=512MiB`), `10 s` `AbortSignal.timeout`, and explicit `outputFileTracingIncludes` in `web/next.config.ts` so Vercel bundles the pinned `linux/amd64` binary reliably.
5. **Distributed Cold-Miss Rate Limiting & Coalescing:**
   - Enforce cold-miss throttling (`10 uncached repos / min / IP`, HTTP `429` with friendly retry UI) via **Vercel Firewall WAF / Upstash Redis** (never an in-memory Map, which breaks across serverless instances); cached pages never touch the limiter.
   - Coalesce concurrent cold misses for `<owner>/<repo>@<sha>` using a short-TTL distributed lock key in KV/Redis alongside in-process singleflight.
6. **Versioned Cache Keys & Opt-Out Respect:**
   - Object storage key: `atlas/v2/<analyzer_version>/<owner>/<repo>/<head_sha>/<subpath_hash>.json` so analyzer upgrades roll forward cleanly without serving stale maps.
   - Support a static `OPT_OUT_REPOS` denylist in config so any maintainer requesting removal is delisted in 1 commit.

---

## 9. Phased Implementation Plan & Pre-Launch Precision Gate

### Milestone 1: `kavach` Invariant Extraction & In-Memory `atlas` Engine (~1.5–2 days)
- [ ] Port `DetectRepo`, `ScanRepo`, `ScanRules`, and `AutoSpecFromDir` to `fs.FS`; fix `detect.go` (`devDependencies` exclusion, `next`-only non-stateful guard, expanded Go/TS/Rust/Python/Ruby driver catalogs) and per-package AST release in `doctor.go`.
- [ ] Add `internal/kmap/auto_invariants.go`: synthesize deduplicated Column-5 `Invariant` nodes (`proof_state`, `category`, `rule_kind`, `fault_hypothesis`, `yaml_rule`), `"exposed"` vs. `"checks"` edges, pruned Column-2 handlers (strip telemetry hooks), auto-generated `Spec.Flows[]`, and inline `Model.Evidence`.
- [ ] Implement `cmd/kavach/atlas.go` + slim `cmd/kavach-atlas/main.go` (`--tarball -` bounded in-memory streaming) and wire the exact same extractor into `kavach map --auto --open`.
- [ ] Add `cmd/kavach/atlas_test.go` verifying deterministic output, symlink/zip-bomb rejection, `GOMEMLIMIT` behavior, and zero `os/exec` reachability.

### Milestone 2: Shared Visual Invariant Canvas & `web` Routes (~2–3 days)
- [ ] Upgrade the `kmap` interactive canvas (`internal/kmap/assets/` + `web` React shell wrapper) with **Invariant-First Causal Slice Isolation**, **Guided Flow Stepper**, **Inline `Model.Evidence` Inspector**, and **Interactive `.kavach/invariants.yaml` Checkbox Builder**.
- [ ] Ship `web` routes: `/oss`, `/oss/[owner]/[repo]` (`<Suspense>` streaming + R2/Blob cache), `/oss/md/[owner]/[repo]` (`.md` rewrite), cache-only `/og/oss/[owner]/[repo]`, and `kavachlabs.dev` `308` redirect → `www.thekavachlabs.com`.
- [ ] Wire `POST /api/badge/ingest` (from [pr-badges-and-verification-cards.md](pr-badges-and-verification-cards.md)) to populate `ci_verified` overlays automatically.

### Milestone 3: Public MCP, Gold Overlays & 200-Repo Precision Audit (~1–1.5 days)
- [ ] Implement `/api/oss/mcp` (`mcp.kavachlabs.dev/mcp`) exposing `atlas_list_invariants`, `atlas_trace_invariant`, and `atlas_export_contract` + matching local `kavach mcp` tools.
- [ ] Export `content/oss-verified/*.json` from `kavach-enterprise/showcase/` for the 7 Replay-Verified engines (`lago`, `blnk`, `openmeter`, `hatchet`, `formance-ledger`, `nautilus-trader`, `hyperswitch`).
- [ ] Run `scripts/prewarm-oss-atlas.ts` on 200 stateful OSS repos and pass the **Mandatory Pre-Launch Precision Gate** (spot-audit 20 sampled repos):
  - `0%` frontend/UI false positives on `stateful_supported`
  - `< 5%` false-positive rate on `exposed` transport/clock edges
  - `p95 < 3.0 s` cold scan duration and peak RSS `< 350 MiB`
