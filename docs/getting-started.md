# Getting started with Kavach

[Back to the overview](../README.md) · [CLI flags](../CLI.md) · [How the recorder works](../SPEC.md)

## Compare three ledger builds

These commands start in a new shell with Go 1.23.8+ installed. The example includes a recorded crash, so you can skip the recorder and run both comparisons offline after building.

```sh
git clone https://github.com/kavachlabs/kavach.git
cd kavach
go build -o ./bin/kavach ./cmd/kavach
go build -o ./bin/ledger-old ./examples/ledger/sdk
go build -tags ledgerpartialfix -o ./bin/ledger-partial ./examples/ledger/sdk
go build -tags ledgerfix -o ./bin/ledger-new ./examples/ledger/sdk
fixture=examples/ledger/testdata/null-amount.kavach
./bin/kavach inspect "$fixture"
```

The next two commands deliberately exit with status 1. Run them individually. The first reproduces the crash. The second prints the first failing variant and the saved file paths.

```sh
./bin/kavach replay "$fixture" --bin ./bin/ledger-old
./bin/kavach diff "$fixture" --old ./bin/ledger-old --new ./bin/ledger-partial
```

Now compare the general fix. Expect `fixed` and status 0.

```sh
./bin/kavach diff "$fixture" --old ./bin/ledger-old --new ./bin/ledger-new
```

To record a fresh example, run `go build -o ./bin/kavach-recorder ./cmd/kavach-recorder` and then `KAVACH_RECORDER="$PWD/bin/kavach-recorder" ./bin/ledger-old -in examples/ledger/testdata/events.jsonl`. The deliberate panic leaves a recording under `kavach/fixtures/`. The [24-second walkthrough](../assets/kavach-hero-dark.mp4) and [longer version](../assets/kavach-motion-dark.mp4) show the workflow.

## Record your own service

Start in development. Review the SDK's capture and redaction settings before recording any sensitive traffic.

### 1. Install & equip your coding agent

```bash
# Install Kavach CLI
brew install kavachlabs/tap/kavach        # or: curl -fsSL https://www.thekavachlabs.com/install.sh | sh

# Install Go or TypeScript/Node 22 driver SDK
go get github.com/kavachlabs/kavach-go@v0.6.0                                            # Go (+ adapters/{kavachpgx,kavachredis,kavachkgo}@v0.6.0)
npm install @kavachlabs/core @kavachlabs/http @kavachlabs/pg @kavachlabs/ioredis @kavachlabs/kafkajs  # TypeScript

# Equip Claude Code / Cursor / Codex / Antigravity + scaffold .kavach/ & CI workflow
npx skills@latest add kavachlabs/kavach --skill kavach-setup --skill kavach-invariants
kavach init
```

### 2. Wrap your clients

**Go (`sdk/kavach-go`)**

```go
kv := kavach.Init(kavach.Config{
	Service:  "events-processor",
	RingPath: "/dev/shm/kavach/events.shm", // no-op if unset; replay mode if KAVACH_HOST=1
	PII:      kavach.ScrubStandard,
})
defer kv.Close()

pool  := kavachpgx.Wrap(kv, rawPgxPool)
rdb   := kavachredis.Wrap(kv, rawRedisClient)
kafka := kavachkgo.Wrap(kv, rawKafkaClient)
mux   := kavachhttp.Wrap(kv, appRouter(pool, rdb, kafka))

if err := kv.ServeOrReplay(mux); err != nil { log.Fatal(err) }
```

**TypeScript / Node 22 (`sdk/kavach-ts`)**

```ts
import { init } from "@kavachlabs/core";
import { wrapHandler } from "@kavachlabs/http";
import { wrapPool } from "@kavachlabs/pg";
import { wrapRedis } from "@kavachlabs/ioredis";
import { wrapKafka } from "@kavachlabs/kafkajs";

const kv = init({ service: "events-processor", pii: "standard" });
const pool = wrapPool(kv, rawPool);
const redis = wrapRedis(kv, rawRedis);
const kafka = wrapKafka(kv, rawKafka);
const app = wrapHandler(kv, expressApp);

await kv.serveOrReplay(app);
```

### 3. Record traffic and compare two builds

Start your application with the recorder, drive representative requests through it and stop the recorder before comparing your two host builds. Substitute your own paths.

```bash
kavach dev --cmd "go run ./cmd/events-processor" --out .kavach/capsules/   # or: --cmd "node dist/main.js"
kavach map --open                                                          # inspect state & sink topology
kavach diff .kavach/capsules/*.kavach --old ./bin/main --new ./bin/pr --variants 25  # require at least 25 reproducing incident variants
```

## Install CLI

Install prebuilt `kavach` and `kavach-recorder` binaries via Homebrew or our zero-dependency shell installer (Linux/macOS `amd64` / `arm64`, also installs all six Kavach agent skills):

```bash
brew install kavachlabs/tap/kavach
# or:
curl -fsSL https://www.thekavachlabs.com/install.sh | sh
```

Or build from source with Go 1.23.8+ on the build machine.

```bash
go install github.com/kavachlabs/kavach/cmd/kavach@latest
go install github.com/kavachlabs/kavach/cmd/kavach-recorder@latest
```

## See the flow: `kavach map`

Render an interactive, self-contained HTML map showing how events flow from entrypoints through handlers, gateways, sinks, and invariant checks—with recorded/replayed step highlighting and diff verification:

```bash
kavach map --auto --open                               # Day-0 map from static Go/TS scan + .kavach/invariants.yaml
kavach map examples/ledger/.kavach/plan/map.json examples/ledger/testdata/null-amount.kavach \
  --bin ./bin/ledger-old --new ./bin/ledger-new -o ledger-map.html
```

See [MAP.md](../MAP.md) for the `map.json` schema, live `--watch` mode, replay/invariant semantics, and stage overlay format.

## With an AI agent

### Visual Invariant Atlas & Zero-Auth Public MCP

Swap `github.com/<owner>/<repo>` for `https://kavachlabs.dev/<owner>/<repo>` to inspect any public stateful repo's state map, SQL/state/transport invariants, and guided flows—or connect your coding agent directly to our hosted **Streamable HTTP MCP server** (`https://mcp.kavachlabs.dev/mcp`, exposing `atlas_list_invariants`, `atlas_trace_invariant`, and `atlas_export_contract`):

[![Install in Cursor](https://img.shields.io/badge/Cursor-Install_MCP-7855FA?style=flat-square)](https://cursor.com/en/install-mcp?name=kavach-atlas&config=eyJ1cmwiOiJodHRwczovL21jcC5rYXZhY2hsYWJzLmRldi9tY3AifQ==)
[![Install in VS Code](https://img.shields.io/badge/VS_Code-Install_MCP-0098FF?style=flat-square&logo=visualstudiocode&logoColor=ffffff)](https://vscode.dev/redirect/mcp/install?name=kavach-atlas&config=%7B%22type%22%3A%22http%22%2C%22url%22%3A%22https%3A%2F%2Fmcp.kavachlabs.dev%2Fmcp%22%7D)

```bash
claude mcp add --transport http kavach-atlas https://mcp.kavachlabs.dev/mcp
codex mcp add kavach-atlas --url https://mcp.kavachlabs.dev/mcp
# or configure .mcp.json / cursor / vscode / antigravity via CLI:
kavach install-mcp --atlas --target cursor
```

### Local `kavach mcp` (Private Repos & Replay)

`kavach mcp` is a local [Model Context Protocol](https://modelcontextprotocol.io) server with thirteen tools (`kavach_list_incidents`, `kavach_replay`, `kavach_time_travel`, `kavach_diff`, `kavach_contract_show`, `kavach_contract_check`, `kavach_map`, `kavach_explore`, `kavach_shrink`, `kavach_rules_check`, and `atlas_{list_invariants,trace_invariant,export_contract}`):

```bash
kavach install-mcp          # configures .mcp.json (or --target claude | cursor | vscode | antigravity)
kavach skills               # installs all 6 Agent Skills (or: npx skills@latest add kavachlabs/kavach)
```

When a newer release is out, `kavach mcp` and `kavach version` tell you once, with the upgrade command for how you installed it. The check runs at most once a day, never blocks, and stays off in CI; set `KAVACH_NO_UPDATE_CHECK=1` to turn it off.

| Skill | What it teaches your agent |
| --- | --- |
| [`/kavach-hunt`](../skills/kavach-hunt/SKILL.md) | Hunt proactively before production crashes: write 3–5 doc-quoted invariants, record seed flows with `kavach dev`, run `kavach explore`, and triage every finding. |
| [`/kavach-fix`](../skills/kavach-fix/SKILL.md) | Reproduce a `.kavach` crash fixture and generalize the fix until `kavach diff` returns `fixed` across all incident and regression variants. |
| [`/kavach-implement`](../skills/kavach-implement/SKILL.md) | Build a new feature contract-first: record baseline traffic, declare spec invariants, stop for human `kavach contract approve`, and iterate until `pass`. |
| [`/kavach-setup`](../skills/kavach-setup/SKILL.md) | Map state boundaries into [`.kavach/plan/state-map.md`](../examples/ledger/.kavach/plan/state-map.md), then wrap drivers or build a `kavach-host` harness. |
| [`/kavach-verify`](../skills/kavach-verify/SKILL.md) | Check another agent's fix or feature and post the verdict without touching code. |
| [`/kavach-invariants`](../skills/kavach-invariants/SKILL.md) | Declare invariants in `.kavach/invariants.yaml` or code and mutation-test each one with `kavach replay` and `kavach diff`. |

See [AGENTS.md](../AGENTS.md) for the complete verdict loop and rules.

## SDKs

| Language | SDK |
| --- | --- |
| Go (driver adapters) | [sdk/kavach-go](../sdk/kavach-go) |
| TypeScript / Node 22 (driver adapters) | [sdk/kavach-ts](../sdk/kavach-ts) |
| Go (direct `env` SDK) | [sdk/go](../sdk/go) |
| Python | [sdk/python](../sdk/python) |
| TypeScript / JavaScript (direct `env` SDK) | [sdk/typescript](../sdk/typescript) |
| Rust | [sdk/rust](../sdk/rust) |
| Java | [sdk/java](../sdk/java) |
| C and C++ | [sdk/c](../sdk/c) |
| Julia | [sdk/julia](../sdk/julia) |
| Ruby | [sdk/ruby](../sdk/ruby) |
| PHP | [sdk/php](../sdk/php) |
| Elixir | [sdk/elixir](../sdk/elixir) |
| Haskell | [sdk/haskell](../sdk/haskell) |
| OCaml | [sdk/ocaml](../sdk/ocaml) |

No SDK for your language? Speak the host & recorder wire protocols directly via [INTEGRATING.md](../INTEGRATING.md) and [SPEC.md](../SPEC.md) §9–§10.

## In CI (GitHub Actions)

`kavach init` generates a ready-to-commit `.github/workflows/kavach.yml` (Go or Node 22), or use the composite action directly:

```yaml
- uses: kavachlabs/kavach@v0.8.0
  with:
    fixtures: .kavach/capsules/*.kavach
    old: ./bin/service-base
    new: ./bin/service-pr
    variants: 25
```

## Repository guide

| File | What it is |
| --- | --- |
| [sdk/kavach-go](../sdk/kavach-go) | Zero-`memrepo` Go SDK + driver adapters (`kavachhttp`, `kavachpgx`, `kavachredis`, `kavachkgo` with `PartitionLedger`/`WrapCommitLoop`/`WrapPollClient`) |
| [sdk/kavach-ts](../sdk/kavach-ts) | Zero-`memrepo` TypeScript / Node 22 SDK + driver adapters (`@kavachlabs/{core,http,pg,ioredis,kafkajs}`) |
| [CLI.md](../CLI.md) | Complete CLI quick reference and per-command flag documentation |
| [TROPHIES.md](../TROPHIES.md) | Local replay results and upstream outcomes |
| [SPEC.md](../SPEC.md) | Journal and fixture format, and the host and recorder protocols |
| [MAP.md](../MAP.md) | `kavach map` CLI usage, `map.json` spec, invariant rules, and overlay schema |
| [AGENTS.md](../AGENTS.md) | How an AI coding agent should use Kavach |
| [INTEGRATING.md](../INTEGRATING.md) | Using Kavach from a language with no SDK |
| [action.yml](../action.yml) | Composite GitHub Action for `kavach replay` and `kavach diff` in CI |
| [scripts/install.sh](../scripts/install.sh) | Zero-dependency installer for Linux and macOS (`amd64` / `arm64`) |
| [BENCHMARKS.md](../BENCHMARKS.md) | Every measured number, with its command |
| [examples/ledger](../examples/ledger) | The demo wallet ledger service |
| [bench](../bench) | Ten planted bugs, each with a correct and a too-narrow fix |
| [CONTRIBUTING.md](../CONTRIBUTING.md) | How to contribute (DCO sign-off required) |
