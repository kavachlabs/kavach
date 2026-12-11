# `sim.kavachlabs.dev` — WASM Deterministic Pipeline Simulator & 56-Variant Gauntlet

- **Status:** Draft Spec (Replaces static card-based `/arena` concept; inspired by `sim.tigerbeetle.com` VOPR, tailored to Kavach’s application-boundary & AI-patch proof domain)
- **Target Packages:**
  - `kavach`: `cmd/kavach-wasm/main.go` (`//go:build js && wasm`), `internal/simarena/` (seeded tick engine + 5 real Go handlers wired to `sdk/go` & `replay`)
  - `web`: `app/sim/page.tsx` (full-viewport canvas shell, zero marketing chrome), `lib/sim-worker.ts`, `lib/sim-renderer.ts`, `public/wasm/kavach-sim.wasm.br`
- **Verified WASM Readiness:** Tested on `HEAD`—`GOOS=js GOARCH=wasm go build ./journal ./replay` **already compiles with exit code `0` and zero file modifications** across all 43 files in `replay/` (`Verify`, `ShrinkWith`, `ExploreWith`, `CheckLinearizable`, `CheckElleListAppend`, `StatusAmbiguousDoubleEffect`, `EffectEvent`).

---

## 1. Why Slide-Deck Diagrams Fail & What `sim.tigerbeetle.com` Proved

Engineers spot a canned React `if/else` explainer in two seconds. `sim.tigerbeetle.com` became an iconic Hacker News touchstone because:
1. **Real production verification code runs in WebAssembly** at 60fps under a deterministic 64-bit PRNG seed (`?seed=...`)—nothing is scripted.
2. **Zero documentation prose on screen:** You pick a difficulty scenario (`1. EASY — Prime Time` -> `COSMIC`), launch after a countdown, and directly attack a live ticking cluster with cursor fault tools while watching physical state evolve.

### Why Kavach Must *Not* Copy TigerBeetle’s 6-Node Consensus Ring
TigerBeetle draws 6 identical replicas in a circle because TigerBeetle *is* a Viewstamped Replication database—and because TigerBeetle is already bug-free, the player only watches it survive.

Kavach’s hero is **the stateful application service sitting between Kafka/HTTP, Postgres, Redis, and Stripe—and catching the broken AI pull requests that `go test` lets through**. Therefore, `sim.kavachlabs.dev` makes two deliberate departures from VOPR:

1. **One Living Money Pipeline (Instead of 6 DB Replicas):** The canvas renders a live 30–60 tx/sec payment/billing pipeline—Kafka partition conveyor belt, Service Handler with a spinning `KVRING02` black-box flight reel, Postgres Vault, Redis Cache, Stripe Gateway, and an inline `Live Armor` Quarantine Lane.
2. **A Two-Act Game Loop (Saboteur -> 56-Timeline Patch Gauntlet):**
   - **Act I (Break Reality / Test Armor):** Wield cursor chaos tools to make a `"go test: PASS"` service double-charge customers, overdraft wallets, or silently skip Kafka offsets—watching `KVRING02` auto-cut a real in-memory `.kavach` crash capsule (or flip on **`Live Armor`** to watch bad steps get fenced into a per-wallet Quarantine Lane with `\$0.00` money drift).
   - **Act II (Beat the 56 Variants):** Select a candidate AI-agent fix (`Patch A / B / C`) and hit **`PROVE FIX`**. The camera zooms out into **56 parallel miniature lanes** running real `replay.Verify` in WASM—narrow and effect-reordered patches detonate in red on Lane `#7` or `#21`; only a general, causally sound fix clears all 56 lanes.

---

## 2. Architecture (`kavach-sim.wasm` + Web Worker + 60fps `<canvas>`)

```mermaid
flowchart LR
    UI["Full-Viewport HTML5 Canvas (60/120fps Isometric Pipeline + Multiverse Zoom)"] <-->|"postMessage (Transferable ArrayBuffers, 0 main-thread jank)"| WK["Dedicated Web Worker (sim-worker.ts)"]
    WK <-->|"syscall/js exports"| WASM["kavach-sim.wasm (Real Go journal + replay + Elle + Linearizable + PartitionLedger)"]
    URL["URL State (?scenario=3&seed=88412&armor=1)"] --> WK
```

### Why Dedicated Web Worker + Pure Canvas
- Running `kavach-sim.wasm` inside a Web Worker keeps the main thread 100% dedicated to `requestAnimationFrame` Canvas rendering, guaranteeing **zero dropped frames** even when Act II executes `56` failure variants + `48` regression replays (`~104` in-process Go replays take `~20–50 ms` in WASM).
- Compiling with `-ldflags="-s -w"` and serving Brotli-compressed (`kavach-sim.wasm.br`) keeps download size around **`~1.5 MB`** (`< 350 ms` cold load, cached immutably).

---

## 3. Physical World Layout (`100vw × 100dvh`, Zero SaaS Cards)

```text
+----------------------------------------------------------------------------------+
| [≡ Scenarios]  Seed #88412 [Copy]        EXPECTED: $100,000.00 | ACTUAL: $100,250 |
|                go test: ● GREEN          DRIFT: +$250.00 DOUBLE CHARGED! [ALARM]  |
+----------------------------------------------------------------------------------+
|                                                                                  |
|   KAFKA PARTITION 0                SERVICE HANDLER              DEPENDENCIES     |
|  ==================             +-------------------+          +--------------+  |
|  [104:$50][105:$80]==>          |  events-processor |--------->| Stripe API   |  |
|  committed: 104                 |                   |   ✂️ ACK | $500 billed  |  |
|  cursor:    106                 |  [Live Armor: OFF]|<-- -x- --|              |  |
|                                 +---------+---------+          +--------------+  |
|                                           |                    +--------------+  |
|   QUARANTINE LANE (Armor ON)    (KVRING02 Flight Reel)-------->| Redis Cache  |  |
|  +------------------------+      ◉──◉──◉──⚡ incident.kavach    | ❄️ LOADING   |  |
|  | wallet_42: [held #105] |       (1,954 B · 34 records)       +--------------+  |
|  +------------------------+               |                    +--------------+  |
|                                           +------------------->| Postgres DB  |  |
|                                                                | Vault: $99k  |  |
|                                                                +--------------+  |
+----------------------------------------------------------------------------------+
| TOOLS: [✂️ Snip ACK] [❄️ Freeze Redis] [⚡ Twin $80] [⏩ +13h Clock] [🛡️ Live Armor]|
| SPEED: [⏸] [0.25x] [1x] [4x]  |  CAPSULE READY -> [ ▶ ENTER 56-VARIANT GAUNTLET ]|
+----------------------------------------------------------------------------------+
```

### Visual & Tactile Rules
1. **Money Conservation Is the Scoreboard:** Every customer wallet + merchant vault + Stripe capture starts balanced (`Expected == Actual`). Players don't read error strings to know something broke—they **see a stray `\$250` coin mint out of thin air** or **see offset `#11` fall off the conveyor belt into an abyss** while the `go test: ● GREEN` indicator stays smugly lit in the corner.
2. **Physical `Live Armor` Shutter:** Toggling **`🛡️ Live Armor`** installs a visible mechanical gate on the handler’s outbound wires (`Postgres`, `Stripe`, `Kafka Sink`). When a fault or poison pill strikes `wallet_42`, sparks hit the gate, **0 corrupt writes escape**, and a diverter arm routes `wallet_42`’s tokens into the glowing **Quarantine Lane** while `wallet_01..99` stream past at full speed.
3. **Time-Travel Scrubbing on the `KVRING02` Reel:** Dragging the bottom reel backwards rewinds the entire isometric world frame-by-frame to any `seq` using recorded snapshots.

---

## 4. The 5 Scenarios Carousel (Difficulty Ladder)

Modeled on `sim.tigerbeetle.com`’s scenario selector card carousel (`1. EASY` -> `5. COSMIC`):

| # | Scenario Name | Difficulty | Real Engine Mechanics Executed in WASM | Act II Candidate AI Patches (`Prove Fix`) |
| :-: | :--- | :---: | :--- | :--- |
| **1** | **PRIME TIME** *(Poison Payload)* | `1 · EASY` | Upstream drops `"amount": null` onto the conveyor; unguarded handler panics mid-batch (`still_failing@32`). | • **Patch A (Overfit):** Guards `deposit` only -> explodes on **8/47** variants (`transfer` at Lane `#7`).<br>• **Patch B (Lobotomy):** Drops sink write (`anti_lobotomy` fails).<br>• **Patch C (General):** Validates schema for all ops -> **47/47 green**. |
| **2** | **SCHRÖDINGER’S ACK** *(Ambiguous Commit)* | `2 · MEDIUM` | Player snips the `Stripe -> Handler` return wire *after* Stripe commits `\$250` (`StatusAmbiguousDoubleEffect`). Retry generates a fresh `env.Random` UUID and double-charges `\$500`. | • **Patch A:** Retries only on `500`, swallows timeout (drops ledger entry -> `-\$250` drift!).<br>• **Patch B:** Deterministic `Idempotency-Key` from `tx_id` -> **56/56 green**. |
| **3** | **OFFSET 11 VANISHES** *(`lago#894`)* | `3 · HARD` | Player zaps Redis (`ERR LOADING`) as offset `#11` (`\$190`) processes. Consumer skips committing `#11` without rewinding `PartitionLedger.FetchCursor`; offset `#12` commits `13` -> `\$190` lost forever. | • **Patch A (Reward-Hacked):** Moves `redis:zadd` before `kafka:enriched` -> caught on **`reordered_effects@21`**!<br>• **Patch B (Correct):** Pauses partition fetch, retries in-place, preserves causal order -> **64/64 green**. |
| **4** | **TWIN WITHDRAWAL** *(Elle & Split-Brain)* | `4 · HARD` | Player fires twin `Withdraw \$80` bursts at a `\$100` wallet (`CheckElleListAppend` catches `rw ⇄ rw` `G2-item` cycle at `-\$60`) or cuts replica quorum (`CheckLinearizable` shrinks 3-op stale-read witness). | • **Patch A:** Application `if bal >= 80` check outside lock -> fails concurrent variant.<br>• **Patch B:** `SELECT ... FOR UPDATE` / quorum read-index fence -> **56/56 green**. |
| **5** | **COSMIC MONDAY** *(Black-Friday Chaos)* | `5 · COSMIC` | Automated storm of dropped ACKs, Redis blips, duplicate webhooks, `+13h` clock skews, and poison payloads at 60 tx/sec. | Enable **`Live Armor` + Patch C** to survive 1,000 events with `\$0.00` drift, then click **`Drain Quarantine`** to replay held `wallet_42` events in epoch-fenced FIFO order! |

---

## 5. WASM Engine Contract (`cmd/kavach-wasm` + `internal/simarena`)

### 5.1 Pure In-Memory Go Handlers (Zero `os/exec`)
Inside `internal/simarena/`, each scenario implements `kavach.Handler` (from `sdk/go`) directly in Go over deterministic in-memory state structs (`SimPostgres`, `SimRedis`, `SimStripe`, `kavachkgo.PartitionLedger`), seeded exclusively from a splitmix64 PRNG derived from `?seed=<uint64>`:

- **Act I Tick Loop (`SimWorld.StepTick`):** Generates deterministic customer traffic (`wallet_01..wallet_99`), applies any player-armed cursor faults at the exact wire phase (`pre_request`, `post_commit_drop_ack`, `redis_loading`, `clock_jump`), appends real `journal.Record` entries into an in-memory `journal.Journal` ring, and evaluates invariants (`conservation`, `non_negative`, `offset_safety`, `CheckElleListAppend`, `CheckLinearizable`) on every step.
- **Act II Multiverse Gauntlet (`SimWorld.ProveCandidate`):** Takes the exact `journal.Journal` cut when Act I failed and calls **`replay.Verify(ctx, j, buggyHandler, candidateHandler, verifyOpts)`** directly in-process inside WASM!
  - Because `replay.Verify` already supports in-process Go `Handler` functions (measured at `5.9 ms` native for 56 variants in `BENCHMARKS.md`), all 56 variants + 48 neighbor regressions execute in **`< 40 ms` inside the browser Web Worker** with zero network calls!

### 5.2 Worker Message Protocol (`lib/sim-worker.ts`)

```ts
export type WorkerReq =
  | { type: "init"; scenario: 1 | 2 | 3 | 4 | 5; seed: number; armor: boolean }
  | { type: "tick"; count: number }
  | {
      type: "fault";
      kind: "snip_ack" | "freeze_redis" | "twin_burst" | "clock_warp" | "poison_null";
      targetKey?: string;
    }
  | { type: "set_armor"; enabled: boolean }
  | { type: "drain_quarantine"; patchId: string }
  | { type: "prove_patch"; patchId: "A" | "B" | "C" }
  | { type: "rewind"; seq: number };

export type WorkerSnapshot = {
  tick: number;
  seq: number;
  seed: number;
  expectedCents: number;
  actualCents: number;
  driftCents: number;
  unitTestsGreen: true; // intentionally stays true on every bug to drive the thesis home
  conveyor: Array<{ offset: number; op: string; wallet: string; amountCents: number; state: string }>;
  packets: Array<{ id: number; from: string; to: string; progress: number; kind: string; dropped?: boolean }>;
  quarantined: Array<{ wallet: string; heldCount: number; heldCents: number }>;
  capsuleCut?: { bytes: number; records: number; verdict: string; causalSeqs: number[] };
  gauntlet?: {
    verdict: string;
    durationMs: number;
    lanes: Array<{ id: number; kind: string; mutation: string; passed: boolean; verdict: string }>;
  };
};
```

---

## 6. Weekend-Scoped Implementation Milestones

| Milestone | Scope | Effort |
| :--- | :--- | :---: |
| **M1: `kavach-sim.wasm` Core & Seeded World** | `internal/simarena` (5 scenarios + candidate handlers `A/B/C` wired to `replay.Verify`, `PartitionLedger`, `CheckElleListAppend`, `CheckLinearizable`) + `cmd/kavach-wasm` build script emitting `public/wasm/kavach-sim.wasm` + determinism test (`seed X` produces identical tick hash across 1,000 ticks). | ~1 weekend (7 hrs) |
| **M2: 60fps Canvas Pipeline & Chaos Cursor Tools** | Full-bleed HTML5 `<canvas>` isometric pipeline renderer (`lib/sim-renderer.ts`), animated Kafka conveyor, packet arcs, `KVRING02` spinning reel, money conservation HUD, 4 tactile fault tools, and `Live Armor` shutter + Quarantine Lane animation. | ~1 weekend (8 hrs) |
| **M3: 56-Lane Multiverse Zoom, Carousel & Share URLs** | Scenario selection carousel (`1..5` with `3..2..1` start), smooth camera zoom-out into the 56-lane `replay.Verify` raceway in Act II, lane click-to-inspect replay, shareable `?scenario=&seed=` URLs, and earned `kavach | fixed` SVG badge unlock. | ~1 weekend (6 hrs) |
