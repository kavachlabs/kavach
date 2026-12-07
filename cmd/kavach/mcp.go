package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/contract"
	"github.com/kavachlabs/kavach/internal/atlas"
	"github.com/kavachlabs/kavach/internal/kmap"
	kmapcore "github.com/kavachlabs/kavach/internal/kmap/core"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// The MCP server speaks JSON-RPC 2.0 over stdio, one message per line
// (https://modelcontextprotocol.io/specification). It implements only what
// tools need: initialize, ping, tools/list and tools/call.

const mcpLatestVersion = "2025-06-18"

var mcpVersions = []string{mcpLatestVersion, "2025-03-26", "2024-11-05"}

const mcpInstructions = `Kavach reproduces production bugs that won't reproduce locally, in services that handle events or requests one at a time and keep state (queue consumers, webhook handlers, ledgers, state machines): it replays a recorded incident (a *.kavach fixture) deterministically against any build, and accepts a fix only when it also holds on mutated variants of the incident. Use it whenever a fixture exists or a fix to such a service needs proof beyond one failing input.
Workflow: kavach_list_incidents to find fixtures; kavach_replay with the current build to reproduce (expect still_failing@N) before changing code; kavach_time_travel to replay up to a step N and send probe inputs to inspect live state before or at the failure; fix the handler, never the fixture; build old and new; kavach_diff to verify. A fix counts only when kavach_diff's verdict is "fixed". Report verdicts exactly as returned.
Building a feature against a contract (a contract/ directory from kavach contract init): kavach_contract_show shows it; a person approves it, never you; kavach_contract_check checks a build. Only "pass" passes. regression@N: a step outside the feature changed. changed steps: read each against the spec. Stop and report after the same outcome three rounds in a row (streak 3). Never edit the contract to make a check pass.
Proactive exploration & invariant verification: kavach_explore probes a single build across faults, clocks, reorderings, and boundary mutations (saving shrunk findings and integrating known-findings.yaml); kavach_shrink minimizes any failing fixture with ddmin; kavach_rules_check validates .kavach/invariants.yaml rules for vacuity and mutation sensitivity.
Visualizing data/call/invariant maps: kavach_map builds an interactive map (and optional self-contained HTML via out) from a map.json spec, *.kavach fixtures, optional replay builds, diff reports, or stage overlays.
Extracting visual invariants without executing code: atlas_list_invariants lists AST/schema/state/transport/clock invariants and drivers; atlas_trace_invariant returns the causal subgraph, guided flow, and source excerpts for one invariant; atlas_export_contract exports executable .kavach/invariants.yaml and driver-wrap snippets.`

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
)

func cmdMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlags("mcp", stderr)
	if _, err := parse(fs, args); err != nil {
		return exitUsage
	}
	if err := serveMCP(stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "kavach mcp: %v\n", err)
		return exitError
	}
	return exitPass
}

func serveMCP(r io.Reader, w io.Writer) error {
	in := bufio.NewReader(r)
	enc := json.NewEncoder(w)
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp := handleMCP(line); resp != nil {
				if werr := enc.Encode(resp); werr != nil {
					return werr
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func handleMCP(line []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return &rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{rpcParseError, "parse error: " + err.Error()}}
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil
	}
	resp := &rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if req.JSONRPC != "2.0" || req.Method == "" {
		resp.Error = &rpcError{rpcInvalidRequest, "not a JSON-RPC 2.0 request"}
		return resp
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		protocol := mcpLatestVersion
		for _, v := range mcpVersions {
			if v == p.ProtocolVersion {
				protocol = v
			}
		}
		resp.Result = map[string]any{
			"protocolVersion": protocol,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "kavach", "version": version},
			"instructions":    mcpInstructions,
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpTools}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{rpcInvalidParams, err.Error()}
			return resp
		}
		tool, ok := mcpHandlers[p.Name]
		if !ok {
			resp.Error = &rpcError{rpcInvalidParams, "unknown tool " + p.Name}
			return resp
		}
		if len(p.Arguments) == 0 {
			p.Arguments = json.RawMessage("{}")
		}
		out, err := tool(p.Arguments)
		resp.Result = toolResult(out, err)
	default:
		resp.Error = &rpcError{rpcMethodNotFound, "method not found: " + req.Method}
	}
	return resp
}

// toolResult wraps a tool's output. A verdict that is not a pass is a normal
// result; isError is reserved for tools that could not run.
func toolResult(out map[string]any, err error) map[string]any {
	if err != nil {
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": err.Error()}},
			"isError": true,
		}
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": out,
	}
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

var mcpTools = []map[string]any{
	{
		"name":        "kavach_list_incidents",
		"title":       "List incidents",
		"description": "List Kavach fixtures (*.kavach files) under a directory, recursively, with the failure each recorded: kind (panic, error, invariant), the seq of the failing input and the message. Saved variants of an incident are listed with their mutation.",
		"inputSchema": obj(map[string]any{
			"dir": str("directory to search; defaults to the server's working directory"),
		}),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":  "kavach_replay",
		"title": "Replay an incident",
		"description": "Replay a fixture through a host command (a service in any language that implements the Kavach host protocol; kavach-host is appended) and return the verdict. " +
			"Use it to reproduce an incident with the current build before changing code: expect still_failing@N, where N is the seq of the failing input. " +
			"Verdicts: still_failing@N, invariant_violated(X)@N, diverged@N, nondeterministic@N, fixed, ok.",
		"inputSchema": obj(map[string]any{
			"fixture":           str("path to the .kavach fixture"),
			"bin":               str("host command, e.g. ./ledger or \"python -m ledger\"; defaults to $KAVACH_BIN"),
			"invariants":        str("path to .kavach/invariants.yaml (auto-detected if omitted; \"none\" disables)"),
			"rebase_timestamps": map[string]any{"type": "boolean", "description": "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying the fixture"},
			"repeat":            map[string]any{"type": "integer", "minimum": 1, "description": "replay N times against fresh hosts to detect non-deterministic intra-step effect ordering"},
			"include_steps":     map[string]any{"type": "boolean", "description": "also return every step's outputs and effect timeline"},
		}, "fixture"),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":  "kavach_time_travel",
		"title": "Time-travel replay and inspect live state",
		"description": "Replay a fixture through a host command up to a given input seq (inclusive), hold the host there, and execute synthetic probe inputs against its live state. " +
			"Use this to inspect or query the service's in-memory state right before or at a crash (for example, sending read/status commands or diagnostic requests after step N). " +
			"Each call replays from the start of the fixture to until and runs the given probes in order, so probes cannot corrupt state for later calls.",
		"inputSchema": obj(map[string]any{
			"fixture": str("path to the .kavach fixture"),
			"bin":     str("host command, e.g. ./ledger or \"python -m ledger\"; defaults to $KAVACH_BIN"),
			"until": map[string]any{"type": "integer", "minimum": 0,
				"description": "stop replay after the last step whose input seq is <= until; omit to replay the full fixture before running probes"},
			"probes": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "synthetic inputs to send to the held host after replay stops, in order",
			},
			"include_steps": map[string]any{"type": "boolean", "description": "also return every replayed step's outputs"},
		}, "fixture"),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":  "kavach_diff",
		"title": "Verify a fix",
		"description": "Verify a candidate fix: replay the fixture with the old (failing) and new binaries, then check the new binary against variants of the incident on which the old one fails the same way. " +
			"The fix counts only when verdict is \"fixed\". variant_failed(K)@N: the fix is too narrow; the failing variant is saved (variants.checks[].file) and can be replayed with kavach_replay. " +
			"regressed(K)@N: the fix changed the outputs for a variant of an earlier input that resembles the failing one and that the old build handled without failing; regressions.checks[].file is the saved variant, to replay on both builds with include_steps and compare the outputs. " +
			"unverified: too few variants reproduce the incident to check the fix. Any other verdict is the new binary's replay of the fixture itself.",
		"inputSchema": obj(map[string]any{
			"fixture":    str("path to the .kavach fixture"),
			"old":        str("host command for the code that failed"),
			"new":        str("host command for the candidate fix"),
			"invariants": str("path to .kavach/invariants.yaml (auto-detected if omitted; \"none\" disables)"),
			"variants": map[string]any{"type": "integer", "minimum": 0,
				"description": fmt.Sprintf("variants that must reproduce the incident and pass; default %d, 0 checks only the fixture", replay.DefaultMinVariants)},
			"regressions": map[string]any{"type": "integer", "minimum": 0,
				"description": fmt.Sprintf("regression variants of earlier inputs that resemble the failing one; default %d, 0 skips them", replay.DefaultRegressions)},
			"without": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "mutation kinds to omit (gateway_fault, batch_commit_advance, clock, field, pair, move, drop, duplicate)",
			},
			"strict_effect_order": map[string]any{"type": "boolean", "description": "fail with reordered_effects@N whenever new swaps two mutating effects relative to old"},
			"rebase_timestamps":   map[string]any{"type": "boolean", "description": "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying the fixture"},
			"repeat":              map[string]any{"type": "integer", "minimum": 1, "description": "replay the recorded fixture N times per build to detect non-deterministic effect ordering"},
			"keep":                str("directory to save failing variants in; defaults to a new temporary directory"),
		}, "fixture", "old", "new"),
	},
	{
		"name":        "kavach_contract_show",
		"title":       "Show a contract",
		"description": "Show a behaviour contract: the spec it was written from, every input of its traffic with the feature steps marked, the invariants the build must declare, and whether a person has approved it. Show this to the person before implementing; they approve it with kavach contract approve.",
		"inputSchema": obj(map[string]any{
			"dir": str("contract directory; defaults to ./contract"),
		}),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":  "kavach_contract_check",
		"title": "Check a build against a contract",
		"description": "Replay the contract's traffic on a build. Steps outside the feature must produce the recorded outputs (else regression@N); feature steps should change (else unreached@N), and every change is listed with the old and new outputs to read against the spec; invariants must hold on the traffic and on variants of the feature steps (else invariant_violated(X)@N or variant_failed(K)@N, saved for kavach_replay). " +
			"Other verdicts: still_failing@N, nondeterministic@N, missing_invariant(X), baseline_mismatch(V), unapproved, stale_lock. Only \"pass\" passes. streak is how many checks in a row had the same outcome; at 3, stop and report.",
		"inputSchema": obj(map[string]any{
			"dir":                 str("contract directory; defaults to ./contract"),
			"old":                 str("host command for the base build; optional, checks that the traffic matches it"),
			"new":                 str("host command for the build under test"),
			"no_variants":         map[string]any{"type": "boolean", "description": "skip variants of the feature steps"},
			"strict_effect_order": map[string]any{"type": "boolean", "description": "fail with reordered_effects@N whenever new swaps two mutating effects relative to the baseline"},
			"rebase_timestamps":   map[string]any{"type": "boolean", "description": "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying traffic.kavach"},
			"invariants":          str("path to declarative .kavach/invariants.yaml (optional; \"none\" disables)"),
		}, "new"),
	},
	{
		"name":  "kavach_map",
		"title": "Build a data/call/invariant map",
		"description": "Build a data-flow, call-flow, and invariant map from a map.json spec, *.kavach fixtures, optional replay binaries, diff reports, or stage overlays, and optionally write a self-contained interactive HTML map to out. " +
			"Returns a concise structured summary by default; pass include_model:true to include the full kmap.Model JSON.",
		"inputSchema": obj(map[string]any{
			"spec": str("path to map.json spec"),
			"fixtures": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "paths to *.kavach fixtures",
			},
			"bin": str("host command to replay fixtures against (no env default)"),
			"new": str("candidate fixed host command (requires bin)"),
			"diffs": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "paths to kavach diff --json reports to attach",
			},
			"overlays": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "paths to stage overlay JSON files to attach",
			},
			"out": str("output path to write a self-contained HTML map"),
			"max_data": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"description": "max bytes of input/output payload previews; default 512, 0 omits payloads",
			},
			"title":         str("override the map title"),
			"include_model": map[string]any{"type": "boolean", "description": "include the full kmap.Model in the JSON result; default false returns a concise summary"},
		}),
	},
	{
		"name":        "kavach_explore",
		"title":       "Explore capsules for latent bugs",
		"description": "Proactively test a single build against recorded capsules using seeded schedules of gateway faults (including ambiguous-commit retries and stale reads), backward/calendar clocks, drops/duplicates/moves, and boundary field mutations. Deduplicates by normalized failure signature, classifies against .kavach/known-findings.yaml (new, pre-existing, fixed), and ddmin-shrinks unique findings.",
		"inputSchema": obj(map[string]any{
			"fixtures": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "paths to *.kavach capsules or directories containing them",
			},
			"bin":        str("host command, e.g. ./ledger or \"python -m ledger\"; defaults to $KAVACH_BIN"),
			"invariants": str("path to .kavach/invariants.yaml (auto-detected if omitted; \"none\" disables)"),
			"budget":     map[string]any{"type": "integer", "minimum": 1, "description": fmt.Sprintf("max schedules to evaluate; default %d", replay.DefaultExploreBudget)},
			"seed":       map[string]any{"type": "integer", "description": "deterministic PRNG seed; default 1"},
			"without": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "mutation kinds to omit (gateway_fault, batch_commit_advance, clock, field, pair, move, drop, duplicate)",
			},
			"rebase_timestamps": map[string]any{"type": "boolean", "description": "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) before exploring"},
			"known_findings":    str("path to .kavach/known-findings.yaml (auto-detected if omitted; \"none\" disables)"),
			"out":               str("directory to save shrunk finding .kavach files"),
			"no_shrink":         map[string]any{"type": "boolean", "description": "skip automatic ddmin shrinking"},
			"shrink_fields":     map[string]any{"type": "boolean", "description": "also minimize JSON payload fields during shrinking"},
			"climb":             map[string]any{"type": "boolean", "description": "enable Phase 2 SeedPool hill climbing across multi-hop perturbations"},
			"climb_budget":      map[string]any{"type": "integer", "minimum": 1, "description": "max Phase 2 climb schedules to evaluate; defaults to budget"},
			"target":            map[string]any{"type": "string", "enum": []string{"novelty", "margin", "amplification"}, "description": "climb feedback objective: novelty (default), margin, or amplification"},
			"pool":              map[string]any{"type": "string", "enum": []string{"heap", "fifo"}, "description": "climb SeedPool strategy: heap (default) or fifo"},
			"max_amplification": map[string]any{"type": "number", "minimum": 0, "description": "fail with work_amplification when (gateway calls + emits)/baseline exceeds this ratio (0 disables)"},
			"cover":             map[string]any{"type": "string", "enum": []string{"go", "node", "auto"}, "description": "collect subprocess coverage during exploration"},
			"causality":         map[string]any{"type": "boolean", "description": "run prefix causality analysis on each newly discovered finding"},
		}, "fixtures"),
	},
	{
		"name":        "kavach_shrink",
		"title":       "Shrink a failing fixture",
		"description": "Deterministically minimize a failing .kavach fixture using ddmin while preserving the exact failure class (steps, redundant gateway faults, redundant clock shifts, and optionally JSON payload fields).",
		"inputSchema": obj(map[string]any{
			"fixture":            str("path to the failing .kavach fixture"),
			"bin":                str("host command, e.g. ./ledger or \"python -m ledger\"; defaults to $KAVACH_BIN"),
			"invariants":         str("path to .kavach/invariants.yaml (auto-detected if omitted; \"none\" disables)"),
			"out":                str("optional output path to write the shrunk .kavach fixture"),
			"shrink_fields":      map[string]any{"type": "boolean", "description": "also minimize JSON payload fields using ddmin"},
			"causality":          map[string]any{"type": "boolean", "description": "run prefix causality analysis on the shrunk fixture"},
			"causality_points":   map[string]any{"type": "integer", "description": "initial prefix points spread over 0..N for causality (default 8)"},
			"causality_branches": map[string]any{"type": "integer", "description": "perturbed continuations per prefix for causality (default 16)"},
		}, "fixture"),
	},
	{
		"name":        "kavach_rules_check",
		"title":       "Check declarative invariants",
		"description": "Validate declarative .kavach/invariants.yaml rules against recorded capsules, reporting per-rule cases evaluated, vacuity (vacuous/not_exercised), and optional synthetic mutation sensitivity (caught/blind).",
		"inputSchema": obj(map[string]any{
			"fixtures": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "paths to *.kavach capsules or directories containing them",
			},
			"bin":            str("host command, e.g. ./ledger or \"python -m ledger\"; defaults to $KAVACH_BIN"),
			"invariants":     str("path to .kavach/invariants.yaml (auto-detected if omitted)"),
			"mutate":         map[string]any{"type": "boolean", "description": "run targeted synthetic corruptions to verify each rule catches mutations (not blind)"},
			"strict_vacuous": map[string]any{"type": "boolean", "description": "fail if any rule evaluates 0 cases"},
		}, "fixtures"),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":        "atlas_list_invariants",
		"title":       "List AST & schema invariants",
		"description": "List all AST-, schema-, state-, transport-, and clock-extracted system invariants and detected drivers for a local repository without executing code.",
		"inputSchema": obj(map[string]any{
			"repo":    str("local repository directory path; defaults to the server's working directory"),
			"service": str("optional monorepo subservice path (e.g., events-processor)"),
		}),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":        "atlas_trace_invariant",
		"title":       "Trace causal subgraph for an invariant",
		"description": "Trace the exact causal subgraph (Entry -> Handler -> State/Gateway -> Sink -> Invariant), guided flow steps, and bounded inline Model.Evidence source excerpts for a single invariant.",
		"inputSchema": obj(map[string]any{
			"repo":         str("local repository directory path; defaults to the server's working directory"),
			"invariant_id": str("invariant node ID or invariant name from atlas_list_invariants"),
			"service":      str("optional monorepo subservice path"),
		}, "invariant_id"),
		"annotations": map[string]any{"readOnlyHint": true},
	},
	{
		"name":        "atlas_export_contract",
		"title":       "Export starter .kavach/invariants.yaml contract",
		"description": "Export executable .kavach/invariants.yaml and the detected driver-wrap snippet for a local repository so an agent can wire and run kavach explore immediately.",
		"inputSchema": obj(map[string]any{
			"repo": str("local repository directory path; defaults to the server's working directory"),
			"invariant_ids": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "optional subset of invariant IDs or names to include",
			},
			"service": str("optional monorepo subservice path"),
		}),
		"annotations": map[string]any{"readOnlyHint": true},
	},
}

var mcpHandlers = map[string]func(json.RawMessage) (map[string]any, error){
	"kavach_list_incidents": mcpListIncidents,
	"kavach_replay":         mcpReplay,
	"kavach_time_travel":    mcpTimeTravel,
	"kavach_diff":           mcpDiff,
	"kavach_contract_show":  mcpContractShow,
	"kavach_contract_check": mcpContractCheck,
	"kavach_map":            mcpMap,
	"kavach_explore":        mcpExplore,
	"kavach_shrink":         mcpShrink,
	"kavach_rules_check":    mcpRulesCheck,
	"atlas_list_invariants": mcpAtlasListInvariants,
	"atlas_trace_invariant": mcpAtlasTraceInvariant,
	"atlas_export_contract": mcpAtlasExportContract,
}

func decodeArgs(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}

func mcpListIncidents(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Dir string `json:"dir"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Dir == "" {
		a.Dir = "."
	}
	list, truncated, err := listIncidents(a.Dir)
	if err != nil {
		return nil, err
	}
	return map[string]any{"root": a.Dir, "incidents": orEmpty(list), "truncated": truncated}, nil
}

func mcpReplay(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Fixture          string `json:"fixture"`
		Bin              string `json:"bin"`
		Invariants       string `json:"invariants"`
		RebaseTimestamps bool   `json:"rebase_timestamps"`
		Repeat           *int   `json:"repeat"`
		IncludeSteps     bool   `json:"include_steps"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	if a.Bin == "" {
		a.Bin = os.Getenv("KAVACH_BIN")
	}
	repeat := 1
	if a.Repeat != nil {
		if *a.Repeat < 1 {
			return nil, errors.New("repeat must be >= 1")
		}
		repeat = *a.Repeat
	}
	opts := replay.Options{
		InvariantsPath:   resolveInvariantsPath(a.Invariants, a.Fixture),
		RebaseTimestamps: a.RebaseTimestamps,
		Repeat:           repeat,
	}
	res, wall, err := replayWithOpts(a.Bin, a.Fixture, opts)
	if err != nil {
		return nil, err
	}
	return replayReport(a.Fixture, res, wall, a.IncludeSteps), nil
}

func mcpTimeTravel(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Fixture      string   `json:"fixture"`
		Bin          string   `json:"bin"`
		Until        *uint64  `json:"until"`
		Probes       []string `json:"probes"`
		IncludeSteps bool     `json:"include_steps"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	if a.Bin == "" {
		a.Bin = os.Getenv("KAVACH_BIN")
	}
	opts := replay.Options{Until: a.Until}
	for _, p := range a.Probes {
		opts.Probes = append(opts.Probes, kavach.Input{Source: "probe", Data: []byte(p)})
	}
	res, wall, err := replayWithOpts(a.Bin, a.Fixture, opts)
	if err != nil {
		return nil, err
	}
	out := replayReport(a.Fixture, res, wall, a.IncludeSteps)
	if res.Until != nil {
		out["until"] = *res.Until
	}
	if len(res.Steps) > 0 {
		out["held_at_seq"] = res.Steps[len(res.Steps)-1].Seq
	}
	probes := make([]map[string]any, len(res.Probes))
	for i, p := range res.Probes {
		outs := make([]map[string]any, len(p.Outputs))
		for j, o := range p.Outputs {
			om := map[string]any{"sink": o.Sink, "data": o.Data}
			if utf8.Valid(o.Data) {
				om["text"] = string(o.Data)
			}
			outs[j] = om
		}
		pm := map[string]any{
			"seq":     p.Seq,
			"input":   string(p.Input),
			"outcome": p.Outcome(),
			"outputs": outs,
		}
		if p.Panic != "" {
			pm["panic"] = p.Panic
		}
		if p.Error != "" {
			pm["error"] = p.Error
		}
		if p.Invariant != "" {
			pm["invariant"] = p.Invariant
		}
		if p.Detail != "" {
			pm["detail"] = p.Detail
		}
		if p.Crash != "" {
			pm["crash"] = p.Crash
		}
		if p.Timeout != "" {
			pm["timeout"] = p.Timeout
		}
		if p.Synthesized > 0 {
			pm["synthesized_reads"] = p.Synthesized
		}
		probes[i] = pm
	}
	out["probes"] = probes
	return out, nil
}

func replayReport(fixture string, res *replay.Result, wall time.Duration, includeSteps bool) map[string]any {
	out := map[string]any{
		"fixture": fixture, "verdict": res.String(), "passed": res.Passed(), "status": res.Status,
		"detail": res.Detail, "service": res.Service, "start": res.Start, "records": res.Records,
		"steps_replayed": len(res.Steps), "synthesized_reads": synthesized(res), "wall_ms": ms(wall),
	}
	if res.Seq != nil {
		out["seq"] = *res.Seq
	}
	if res.Recorded != nil {
		out["recorded_failure"] = res.Recorded
	}
	if res.Variant != "" {
		out["variant"] = res.Variant
	}
	if len(res.Drift) > 0 {
		out["drift"] = res.Drift
	}
	if len(res.EnvChanges) > 0 {
		out["environment_changes"] = res.EnvChanges
	}
	if len(res.Warnings) > 0 {
		out["warnings"] = res.Warnings
	}
	if res.EffectOrderVolatile {
		out["effect_order_volatile"] = true
	}
	if len(res.InvariantStats) > 0 {
		out["invariant_stats"] = res.InvariantStats
	}
	if includeSteps {
		out["steps"] = res.Steps
	}
	return out
}

func mcpDiff(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Fixture           string   `json:"fixture"`
		Old               string   `json:"old"`
		New               string   `json:"new"`
		Invariants        string   `json:"invariants"`
		Variants          *int     `json:"variants"`
		Regressions       *int     `json:"regressions"`
		Without           []string `json:"without"`
		StrictEffectOrder bool     `json:"strict_effect_order"`
		RebaseTimestamps  bool     `json:"rebase_timestamps"`
		Repeat            *int     `json:"repeat"`
		Keep              string   `json:"keep"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Fixture == "" || a.Old == "" || a.New == "" {
		return nil, errors.New("fixture, old and new are required")
	}
	min := replay.DefaultMinVariants
	if a.Variants != nil {
		if *a.Variants < 0 {
			return nil, errors.New("variants must not be negative")
		}
		min = *a.Variants
	}
	regs := replay.DefaultRegressions
	if a.Regressions != nil {
		if *a.Regressions < 0 {
			return nil, errors.New("regressions must not be negative")
		}
		regs = *a.Regressions
	}
	repeat := 1
	if a.Repeat != nil {
		if *a.Repeat < 1 {
			return nil, errors.New("repeat must be >= 1")
		}
		repeat = *a.Repeat
	}
	invPath := resolveInvariantsPath(a.Invariants, a.Fixture)
	o, err := verifyFixWithFullOptions(a.Fixture, a.Old, a.New, invPath, min, regs, splitCommaFlags(a.Without), diffRunOptions{
		StrictEffectOrder: a.StrictEffectOrder,
		RebaseTimestamps:  a.RebaseTimestamps,
		Repeat:            repeat,
	}, a.Keep)
	if err != nil {
		return nil, err
	}
	out := o.report()
	out["passed"] = o.v.Passed()
	return out, nil
}

func mcpContractShow(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Dir string `json:"dir"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Dir == "" {
		a.Dir = contract.DefaultDir
	}
	d, err := contract.Load(a.Dir)
	if err != nil {
		return nil, err
	}
	return showReport(d), nil
}

func mcpContractCheck(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Dir               string `json:"dir"`
		Old               string `json:"old"`
		New               string `json:"new"`
		NoVariants        bool   `json:"no_variants"`
		StrictEffectOrder bool   `json:"strict_effect_order"`
		RebaseTimestamps  bool   `json:"rebase_timestamps"`
		Invariants        string `json:"invariants"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.New == "" {
		return nil, errors.New("new is required")
	}
	if a.Dir == "" {
		a.Dir = contract.DefaultDir
	}
	r, wall, err := checkContractWithOptions(a.Dir, a.Old, a.New, a.NoVariants, "", contractCheckExtra{
		StrictEffectOrder: a.StrictEffectOrder,
		RebaseTimestamps:  a.RebaseTimestamps,
		InvariantsPath:    a.Invariants,
	})
	if err != nil {
		return nil, err
	}
	out := contractReport(a.Dir, r)
	out["wall_ms"] = ms(wall)
	return out, nil
}

func mcpMap(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Spec         string   `json:"spec"`
		Fixtures     []string `json:"fixtures"`
		Bin          string   `json:"bin"`
		New          string   `json:"new"`
		Diffs        []string `json:"diffs"`
		Overlays     []string `json:"overlays"`
		Out          string   `json:"out"`
		MaxData      *int     `json:"max_data"`
		Title        string   `json:"title"`
		IncludeModel bool     `json:"include_model"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Spec == "" && len(a.Fixtures) == 0 && len(a.Overlays) == 0 {
		return nil, errors.New("at least one of spec, fixtures, or overlays is required")
	}
	if a.New != "" && a.Bin == "" {
		return nil, errors.New("new requires bin")
	}
	maxData := 512
	if a.MaxData != nil {
		if *a.MaxData < 0 {
			return nil, errors.New("max_data must not be negative")
		}
		maxData = *a.MaxData
	}

	baseDir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	if a.Out != "" {
		absOut, err := filepath.Abs(a.Out)
		if err != nil {
			return nil, err
		}
		baseDir = filepath.Dir(absOut)
	}

	var spec *kmap.Spec
	if a.Spec != "" {
		spec, err = kmap.LoadSpec(a.Spec)
		if err != nil {
			return nil, err
		}
	}

	m, err := kmap.Build(kmap.Input{
		Spec:     spec,
		Fixtures: a.Fixtures,
		Bin:      a.Bin,
		New:      a.New,
		Diffs:    a.Diffs,
		Overlays: a.Overlays,
		MaxData:  maxData,
		BaseDir:  baseDir,
		Version:  version,
		Title:    a.Title,
	})
	if err != nil {
		return nil, err
	}

	var htmlBytes int
	if a.Out != "" {
		var buf bytes.Buffer
		if err := kmap.RenderHTML(&buf, m); err != nil {
			return nil, err
		}
		htmlBytes = buf.Len()
		if dir := filepath.Dir(a.Out); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
		if err := os.WriteFile(a.Out, buf.Bytes(), 0o644); err != nil {
			return nil, err
		}
	}

	out := mapSummary(m, a.Spec, a.Out, htmlBytes)
	if a.IncludeModel {
		out["model"] = m
	}
	return out, nil
}

func mapSummary(m *kmap.Model, specPath, outPath string, htmlBytes int) map[string]any {
	fixtures := make([]map[string]any, len(m.Fixtures))
	for i, fx := range m.Fixtures {
		runs := make([]map[string]any, len(fx.Runs))
		for j, rn := range fx.Runs {
			rm := map[string]any{
				"id":      rn.ID,
				"mode":    rn.Mode,
				"verdict": rn.Verdict,
				"status":  rn.Status,
				"steps":   len(rn.Steps),
			}
			var firstFailure map[string]any
			for _, st := range rn.Steps {
				if st.Outcome != "ok" && st.Outcome != "not_reached" {
					firstFailure = map[string]any{
						"seq":     st.Seq,
						"outcome": st.Outcome,
					}
					if st.Message != "" {
						firstFailure["message"] = st.Message
					}
					break
				}
			}
			if firstFailure == nil && rn.Seq != nil && rn.Status != "ok" && rn.Status != "fixed" {
				firstFailure = map[string]any{
					"seq":     *rn.Seq,
					"outcome": rn.Status,
				}
				if rn.Detail != "" {
					firstFailure["message"] = rn.Detail
				}
			}
			if firstFailure != nil {
				rm["first_failure"] = firstFailure
			}
			if rn.Error != "" {
				rm["error"] = rn.Error
			}
			runs[j] = rm
		}
		fm := map[string]any{
			"id":    fx.ID,
			"label": fx.Label,
			"path":  fx.Path,
			"runs":  runs,
		}
		if fx.Service != "" {
			fm["service"] = fx.Service
		}
		if fx.Recorded != nil {
			fm["recorded"] = fx.Recorded
		}
		fixtures[i] = fm
	}

	overlays := make([]map[string]any, len(m.Overlays))
	for i, ov := range m.Overlays {
		stages := 0
		for _, l := range ov.Lanes {
			stages += len(l.Stages)
		}
		overlays[i] = map[string]any{
			"mode":   ov.Mode,
			"title":  ov.Title,
			"lanes":  len(ov.Lanes),
			"stages": stages,
		}
	}

	stats := make(map[string]map[string]any, len(m.Stats))
	for id, st := range m.Stats {
		if st == nil {
			continue
		}
		sm := map[string]any{
			"hits":       len(st.Hits),
			"violations": len(st.Violations),
		}
		if st.VariantsOld > 0 {
			sm["variants_old"] = st.VariantsOld
		}
		if st.VariantsNew > 0 {
			sm["variants_new"] = st.VariantsNew
		}
		stats[id] = sm
	}

	warnings := m.Warnings
	if warnings == nil {
		warnings = []string{}
	}

	out := map[string]any{
		"title":    m.Title,
		"nodes":    len(m.Nodes),
		"edges":    len(m.Edges),
		"flows":    len(m.Flows),
		"fixtures": fixtures,
		"overlays": overlays,
		"warnings": warnings,
		"stats":    stats,
	}
	if specPath != "" {
		out["spec_path"] = specPath
	}
	if outPath != "" {
		out["out_path"] = outPath
		out["html_bytes"] = htmlBytes
	}
	return out
}

func mcpExplore(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Fixtures         []string `json:"fixtures"`
		Bin              string   `json:"bin"`
		Invariants       string   `json:"invariants"`
		Budget           *int     `json:"budget"`
		Seed             *int64   `json:"seed"`
		Without          []string `json:"without"`
		RebaseTimestamps bool     `json:"rebase_timestamps"`
		KnownFindings    string   `json:"known_findings"`
		Out              string   `json:"out"`
		NoShrink         bool     `json:"no_shrink"`
		ShrinkFields     bool     `json:"shrink_fields"`
		Climb            bool     `json:"climb"`
		ClimbBudget      *int     `json:"climb_budget"`
		Target           string   `json:"target"`
		Pool             string   `json:"pool"`
		MaxAmplification float64  `json:"max_amplification"`
		Cover            string   `json:"cover"`
		Causality        bool     `json:"causality"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if len(a.Fixtures) == 0 {
		return nil, errors.New("fixtures is required")
	}
	if a.Bin == "" {
		a.Bin = os.Getenv("KAVACH_BIN")
	}
	if a.Bin == "" {
		return nil, errors.New("no host command: pass bin or set KAVACH_BIN")
	}
	budget := replay.DefaultExploreBudget
	if a.Budget != nil {
		if *a.Budget < 1 {
			return nil, errors.New("budget must be >= 1")
		}
		budget = *a.Budget
	}
	climbBudget := 0
	if a.ClimbBudget != nil {
		if *a.ClimbBudget < 1 {
			return nil, errors.New("climb_budget must be >= 1")
		}
		climbBudget = *a.ClimbBudget
	}
	if a.MaxAmplification < 0 {
		return nil, errors.New("max_amplification must not be negative")
	}
	target, poolKind, cover, err := normalizeExploreModes(a.Target, a.Pool, a.Cover)
	if err != nil {
		return nil, err
	}
	var seed int64 = 1
	if a.Seed != nil {
		seed = *a.Seed
	}
	capsules, err := expandCapsulePaths(a.Fixtures)
	if err != nil {
		return nil, err
	}
	invPath := resolveInvariantsPath(a.Invariants, capsules[0])
	kfPath := resolveKnownFindingsPath(a.KnownFindings, capsules[0])

	start := time.Now()
	rep, err := runExploreCommand(exploreCommandParams{
		Capsules:          capsules,
		Bin:               a.Bin,
		InvariantsPath:    invPath,
		KnownFindingsPath: kfPath,
		Budget:            budget,
		Seed:              seed,
		ExcludeKinds:      splitCommaFlags(a.Without),
		RebaseTimestamps:  a.RebaseTimestamps,
		OutDir:            a.Out,
		NoShrink:          a.NoShrink,
		ShrinkFields:      a.ShrinkFields,
		Climb:             a.Climb,
		ClimbBudget:       climbBudget,
		Target:            target,
		Pool:              poolKind,
		MaxAmplification:  a.MaxAmplification,
		Cover:             cover,
		Causality:         a.Causality,
	})
	if err != nil {
		return nil, err
	}
	return exploreJSONPayload(rep, a.Bin, capsules, time.Since(start)), nil
}

func mcpShrink(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Fixture           string `json:"fixture"`
		Bin               string `json:"bin"`
		Invariants        string `json:"invariants"`
		Out               string `json:"out"`
		ShrinkFields      bool   `json:"shrink_fields"`
		Causality         bool   `json:"causality"`
		CausalityPoints   int    `json:"causality_points"`
		CausalityBranches int    `json:"causality_branches"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	if a.Bin == "" {
		a.Bin = os.Getenv("KAVACH_BIN")
	}
	if a.Bin == "" {
		return nil, errors.New("no host command: pass bin or set KAVACH_BIN")
	}
	if a.CausalityPoints < 0 {
		return nil, errors.New("causality_points must not be negative")
	}
	if a.CausalityBranches < 0 {
		return nil, errors.New("causality_branches must not be negative")
	}
	invPath := resolveInvariantsPath(a.Invariants, a.Fixture)
	start := time.Now()
	sr, err := runShrinkCommandWithOptions(shrinkCommandOptions{
		Fixture:           a.Fixture,
		Bin:               a.Bin,
		InvariantsPath:    invPath,
		OutPath:           a.Out,
		ShrinkFields:      a.ShrinkFields,
		Causality:         a.Causality,
		CausalityPoints:   a.CausalityPoints,
		CausalityBranches: a.CausalityBranches,
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"fixture":                 a.Fixture,
		"out_file":                a.Out,
		"failure":                 sr.Failure,
		"verdict":                 sr.Result.String(),
		"original_steps":          sr.OriginalSteps,
		"shrunk_steps":            sr.ShrunkSteps,
		"original_records":        sr.OriginalRecords,
		"shrunk_records":          sr.ShrunkRecords,
		"evaluations":             sr.Evaluations,
		"minimized_steps":         sr.MinimizedSteps,
		"minimized_batch_records": sr.MinimizedBatchRecords,
		"minimized_faults":        sr.MinimizedFaults,
		"minimized_clocks":        sr.MinimizedClocks,
		"minimized_fields":        sr.MinimizedFields,
		"wall_ms":                 ms(time.Since(start)),
	}
	if sr.Causality != nil {
		out["causality"] = sr.Causality
	}
	return out, nil
}

func mcpRulesCheck(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Fixtures      []string `json:"fixtures"`
		Bin           string   `json:"bin"`
		Invariants    string   `json:"invariants"`
		Mutate        bool     `json:"mutate"`
		StrictVacuous bool     `json:"strict_vacuous"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if len(a.Fixtures) == 0 {
		return nil, errors.New("fixtures is required")
	}
	if a.Bin == "" {
		a.Bin = os.Getenv("KAVACH_BIN")
	}
	if a.Bin == "" {
		return nil, errors.New("no host command: pass bin or set KAVACH_BIN")
	}
	capsules, err := expandCapsulePaths(a.Fixtures)
	if err != nil {
		return nil, err
	}
	invPath := resolveInvariantsPath(a.Invariants, capsules[0])
	if invPath == "" {
		return nil, errors.New("no invariants file found (pass invariants or create .kavach/invariants.yaml)")
	}
	start := time.Now()
	rep, err := runRulesCheck(capsules, a.Bin, invPath, a.Mutate, a.StrictVacuous)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"invariants_path": invPath,
		"capsules":        capsules,
		"passed":          rep.Passed,
		"summary":         rep.Summary,
		"rules":           rep.Rules,
		"wall_ms":         ms(time.Since(start)),
	}
	if len(rep.LintWarnings) > 0 {
		out["lint_warnings"] = rep.LintWarnings
	}
	return out, nil
}

func analyzeLocalAtlas(repo, service string) (*atlas.BundleV2, *kmapcore.Model, error) {
	if repo == "" {
		repo = "."
	}
	bundle, err := atlas.AnalyzeDir(repo, atlas.AnalyzeOptions{
		Subpath: service,
		Version: version,
	})
	if err != nil {
		return nil, nil, err
	}
	model, _ := bundle.MapModel.(*kmapcore.Model)
	if model == nil {
		return nil, nil, errors.New("atlas map_model is empty")
	}
	return bundle, model, nil
}

func mcpAtlasListInvariants(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Repo    string `json:"repo"`
		Service string `json:"service"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	bundle, model, err := analyzeLocalAtlas(a.Repo, a.Service)
	if err != nil {
		return nil, err
	}
	repoLabel := bundle.Repo.Name
	if bundle.Repo.Owner != "" {
		repoLabel = bundle.Repo.Owner + "/" + bundle.Repo.Name
	}
	return map[string]any{
		"repo":               repoLabel,
		"selected_subpath":   bundle.SelectedSubpath,
		"services":           bundle.Services,
		"stateful_supported": bundle.StatefulSupported,
		"proof_tier":         bundle.ProofTier,
		"drivers":            bundle.Summary.Drivers,
		"invariants":         atlas.ListInvariants(model),
	}, nil
}

func mcpAtlasTraceInvariant(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Repo        string `json:"repo"`
		InvariantID string `json:"invariant_id"`
		Service     string `json:"service"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	if a.InvariantID == "" {
		return nil, errors.New("invariant_id is required")
	}
	bundle, model, err := analyzeLocalAtlas(a.Repo, a.Service)
	if err != nil {
		return nil, err
	}
	trace, err := atlas.TraceInvariantSubgraph(model, a.InvariantID)
	if err != nil {
		return nil, err
	}
	repoLabel := bundle.Repo.Name
	if bundle.Repo.Owner != "" {
		repoLabel = bundle.Repo.Owner + "/" + bundle.Repo.Name
	}
	return map[string]any{
		"repo":             repoLabel,
		"selected_subpath": bundle.SelectedSubpath,
		"invariant":        trace.Invariant,
		"nodes":            trace.Nodes,
		"edges":            trace.Edges,
		"flows":            trace.Flows,
		"evidence":         trace.Evidence,
	}, nil
}

func mcpAtlasExportContract(raw json.RawMessage) (map[string]any, error) {
	var a struct {
		Repo         string   `json:"repo"`
		InvariantIDs []string `json:"invariant_ids"`
		Service      string   `json:"service"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, err
	}
	bundle, _, err := analyzeLocalAtlas(a.Repo, a.Service)
	if err != nil {
		return nil, err
	}
	yamlText, count, err := atlas.ExportContract(bundle, a.InvariantIDs)
	if err != nil {
		return nil, err
	}
	repoLabel := bundle.Repo.Name
	if bundle.Repo.Owner != "" {
		repoLabel = bundle.Repo.Owner + "/" + bundle.Repo.Name
	}
	return map[string]any{
		"repo":               repoLabel,
		"selected_subpath":   bundle.SelectedSubpath,
		"invariants_count":   count,
		"invariants_yaml":    yamlText,
		"suggested_snippet":  bundle.SuggestedSnippet,
		"agent_setup_prompt": bundle.AgentSetupPrompt,
	}, nil
}
