package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/kavachlabs/kavach/replay"
)

// The MCP server speaks JSON-RPC 2.0 over stdio, one message per line
// (https://modelcontextprotocol.io/specification). It implements only what
// tools need: initialize, ping, tools/list and tools/call, plus
// logging/setLevel for the one update notice it may send.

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

// mcpConn is one client connection. Besides answering requests, it tells
// the client once when a newer kavach release exists (see update.go): in the
// initialize instructions if the cache already knows, as a log notification
// if the background check finds it later, and in the first tool result.
type mcpConn struct {
	mu            sync.Mutex // guards the fields below and writes to enc
	enc           *json.Encoder
	notice        *updateInfo
	initialized   bool // the initialize response has been written
	initHadNotice bool // that response carried the notice
	logged        bool // a notifications/message was sent
	toolNoticed   bool // a tool result carried the notice
}

func serveMCP(r io.Reader, w io.Writer) error {
	s := &mcpConn{enc: json.NewEncoder(w), notice: updateNotice()}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.lateNotice(refreshUpdateCache(ctx))
	}()
	defer wg.Wait()
	defer cancel()

	in := bufio.NewReader(r)
	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp, isInit := s.handle(line); resp != nil {
				if werr := s.write(resp, isInit); werr != nil {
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

func (s *mcpConn) write(resp *rpcResponse, isInit bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enc.Encode(resp); err != nil {
		return err
	}
	if isInit && resp.Error == nil {
		s.initialized = true
		// The background check finished between building this response and
		// writing it: tell the client now.
		if s.notice != nil && !s.initHadNotice {
			return s.logNoticeLocked()
		}
	}
	return nil
}

// lateNotice records a newer release found by the background check.
func (s *mcpConn) lateNotice(info *updateInfo) {
	if info == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notice != nil {
		return // already known from the cache
	}
	s.notice = info
	if s.initialized {
		_ = s.logNoticeLocked()
	}
}

func (s *mcpConn) logNoticeLocked() error {
	if s.logged {
		return nil
	}
	s.logged = true
	return s.enc.Encode(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/message",
		"params": map[string]any{
			"level":  "warning",
			"logger": "kavach",
			"data":   s.notice.text(),
		},
	})
}

func (s *mcpConn) instructions() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initHadNotice = s.notice != nil
	if s.notice == nil {
		return mcpInstructions
	}
	return mcpInstructions + "\nUpdate available (mention it to the user once; do not run the upgrade yourself): " + s.notice.text()
}

// attachNotice adds the update notice to the session's first tool result as
// a second text block. structuredContent is left as the tool returned it.
func (s *mcpConn) attachNotice(result map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notice == nil || s.toolNoticed {
		return
	}
	s.toolNoticed = true
	content, _ := result["content"].([]map[string]any)
	result["content"] = append(content, map[string]any{"type": "text", "text": "Update available: " + s.notice.text()})
}

func (s *mcpConn) handle(line []byte) (_ *rpcResponse, isInit bool) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return &rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{rpcParseError, "parse error: " + err.Error()}}, false
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil, false
	}
	resp := &rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if req.JSONRPC != "2.0" || req.Method == "" {
		resp.Error = &rpcError{rpcInvalidRequest, "not a JSON-RPC 2.0 request"}
		return resp, false
	}
	switch req.Method {
	case "initialize":
		isInit = true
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
			"capabilities":    map[string]any{"tools": map[string]any{}, "logging": map[string]any{}},
			"serverInfo":      map[string]any{"name": "kavach", "version": version},
			"instructions":    s.instructions(),
		}
	case "ping", "logging/setLevel":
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
			return resp, false
		}
		tool, ok := mcpHandlers[p.Name]
		if !ok {
			resp.Error = &rpcError{rpcInvalidParams, "unknown tool " + p.Name}
			return resp, false
		}
		if len(p.Arguments) == 0 {
			p.Arguments = json.RawMessage("{}")
		}
		out, err := tool(p.Arguments)
		result := toolResult(out, err)
		s.attachNotice(result)
		resp.Result = result
	default:
		resp.Error = &rpcError{rpcMethodNotFound, "method not found: " + req.Method}
	}
	return resp, isInit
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

// --- Schema & Dispatch Helpers ---

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func propBool(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func propStrArray(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}
func propEnum(desc string, vals ...string) map[string]any {
	return map[string]any{"type": "string", "enum": vals, "description": desc}
}
func propNum(desc string, minVal float64) map[string]any {
	return map[string]any{"type": "number", "minimum": minVal, "description": desc}
}
func propInt(desc string, minVal ...int) map[string]any {
	m := map[string]any{"type": "integer", "description": desc}
	if len(minVal) > 0 {
		m["minimum"] = minVal[0]
	}
	return m
}

func decodeArgs(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}

func mcpHandler[A any](fn func(A) (map[string]any, error)) func(json.RawMessage) (map[string]any, error) {
	return func(raw json.RawMessage) (map[string]any, error) {
		var a A
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		return fn(a)
	}
}

// --- Unified Tool Registry ---

type mcpToolSpec struct {
	name, title, desc string
	schema            map[string]any
	readOnly          bool
	handler           func(json.RawMessage) (map[string]any, error)
}

var (
	mcpTools    []map[string]any
	mcpHandlers map[string]func(json.RawMessage) (map[string]any, error)
)

func init() {
	const (
		binDesc       = "host command, e.g. ./ledger or \"python -m ledger\"; defaults to $KAVACH_BIN"
		invAutoDesc   = "path to .kavach/invariants.yaml (auto-detected if omitted; \"none\" disables)"
		withoutDesc   = "mutation kinds to omit (gateway_fault, batch_commit_advance, clock, field, pair, move, drop, duplicate)"
		rebaseDesc    = "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying the fixture"
		capsulesDesc  = "paths to *.kavach capsules or directories containing them"
		atlasRepoDesc = "local repository directory path; defaults to the server's working directory"
	)

	specs := []mcpToolSpec{
		{
			name:     "kavach_list_incidents",
			title:    "List incidents",
			desc:     "List Kavach fixtures (*.kavach files) under a directory, recursively, with the failure each recorded: kind (panic, error, invariant), the seq of the failing input and the message. Saved variants of an incident are listed with their mutation.",
			schema:   obj(map[string]any{"dir": str("directory to search; defaults to the server's working directory")}),
			readOnly: true,
			handler:  mcpHandler(mcpListIncidents),
		},
		{
			name:  "kavach_replay",
			title: "Replay an incident",
			desc: "Replay a fixture through a host command (a service in any language that implements the Kavach host protocol; kavach-host is appended) and return the verdict. " +
				"Use it to reproduce an incident with the current build before changing code: expect still_failing@N, where N is the seq of the failing input. " +
				"Verdicts: still_failing@N, invariant_violated(X)@N, diverged@N, nondeterministic@N, fixed, ok.",
			schema: obj(map[string]any{
				"fixture":           str("path to the .kavach fixture"),
				"bin":               str(binDesc),
				"invariants":        str(invAutoDesc),
				"rebase_timestamps": propBool(rebaseDesc),
				"repeat":            propInt("replay N times against fresh hosts; the verdict fails if any run fails, and repeat counts the outcomes", 1),
				"include_steps":     propBool("also return every step's outputs and effect timeline"),
			}, "fixture"),
			readOnly: true,
			handler:  mcpHandler(mcpReplay),
		},
		{
			name:  "kavach_time_travel",
			title: "Time-travel replay and inspect live state",
			desc: "Replay a fixture through a host command up to a given input seq (inclusive), hold the host there, and execute synthetic probe inputs against its live state. " +
				"Use this to inspect or query the service's in-memory state right before or at a crash (for example, sending read/status commands or diagnostic requests after step N). " +
				"Each call replays from the start of the fixture to until and runs the given probes in order, so probes cannot corrupt state for later calls.",
			schema: obj(map[string]any{
				"fixture":       str("path to the .kavach fixture"),
				"bin":           str(binDesc),
				"until":         propInt("stop replay after the last step whose input seq is <= until; omit to replay the full fixture before running probes", 0),
				"probes":        propStrArray("synthetic inputs to send to the held host after replay stops, in order"),
				"include_steps": propBool("also return every replayed step's outputs"),
			}, "fixture"),
			readOnly: true,
			handler:  mcpHandler(mcpTimeTravel),
		},
		{
			name:  "kavach_diff",
			title: "Verify a fix",
			desc: "Verify a candidate fix: replay the fixture with the old (failing) and new binaries, then check the new binary against variants of the incident on which the old one fails the same way. " +
				"The fix counts only when verdict is \"fixed\". variant_failed(K)@N: the fix is too narrow; the failing variant is saved (variants.checks[].file) and can be replayed with kavach_replay. " +
				"regressed(K)@N: the fix changed the outputs for a variant of an earlier input that resembles the failing one and that the old build handled without failing; regressions.checks[].file is the saved variant, to replay on both builds with include_steps and compare the outputs. " +
				"unverified: too few variants reproduce the incident to check the fix, or the fixture recorded no failure so no variants could be built. Any other verdict is the new binary's replay of the fixture itself.",
			schema: obj(map[string]any{
				"fixture":             str("path to the .kavach fixture"),
				"old":                 str("host command for the code that failed"),
				"new":                 str("host command for the candidate fix"),
				"invariants":          str(invAutoDesc),
				"variants":            propInt(fmt.Sprintf("variants that must reproduce the incident and pass; default %d, 0 checks only the fixture", replay.DefaultMinVariants), 0),
				"regressions":         propInt(fmt.Sprintf("regression variants of earlier inputs that resemble the failing one; default %d, 0 skips them", replay.DefaultRegressions), 0),
				"without":             propStrArray(withoutDesc),
				"strict_effect_order": propBool("fail with reordered_effects@N whenever new swaps two mutating effects relative to old"),
				"rebase_timestamps":   propBool(rebaseDesc),
				"repeat":              propInt("replay the recorded fixture N times per build; a build fails if any run fails, and repeat/old_repeat count the outcomes", 1),
				"keep":                str("directory to save failing variants in; defaults to a new temporary directory"),
			}, "fixture", "old", "new"),
			handler: mcpHandler(mcpDiff),
		},
		{
			name:     "kavach_contract_show",
			title:    "Show a contract",
			desc:     "Show a behaviour contract: the spec it was written from, every input of its traffic with the feature steps marked, the invariants the build must declare, and whether a person has approved it. Show this to the person before implementing; they approve it with kavach contract approve.",
			schema:   obj(map[string]any{"dir": str("contract directory; defaults to ./contract")}),
			readOnly: true,
			handler:  mcpHandler(mcpContractShow),
		},
		{
			name:  "kavach_contract_check",
			title: "Check a build against a contract",
			desc: "Replay the contract's traffic on a build. Steps outside the feature must produce the recorded outputs (else regression@N); feature steps should change (else unreached@N), and every change is listed with the old and new outputs to read against the spec; invariants must hold on the traffic and on variants of the feature steps (else invariant_violated(X)@N or variant_failed(K)@N, saved for kavach_replay). " +
				"Other verdicts: still_failing@N, nondeterministic@N, missing_invariant(X), baseline_mismatch(V), unapproved, stale_lock. Only \"pass\" passes. streak is how many checks in a row had the same outcome; at 3, stop and report.",
			schema: obj(map[string]any{
				"dir":                 str("contract directory; defaults to ./contract"),
				"old":                 str("host command for the base build; optional, checks that the traffic matches it"),
				"new":                 str("host command for the build under test"),
				"no_variants":         propBool("skip variants of the feature steps"),
				"strict_effect_order": propBool("fail with reordered_effects@N whenever new swaps two mutating effects relative to the baseline"),
				"rebase_timestamps":   propBool("shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying traffic.kavach"),
				"invariants":          str("path to declarative .kavach/invariants.yaml (optional; \"none\" disables)"),
			}, "new"),
			handler: mcpHandler(mcpContractCheck),
		},
		{
			name:  "kavach_map",
			title: "Build a data/call/invariant map",
			desc: "Build a data-flow, call-flow, and invariant map from a map.json spec, *.kavach fixtures, optional replay binaries, diff reports, or stage overlays, and optionally write a self-contained interactive HTML map to out. " +
				"Returns a concise structured summary by default; pass include_model:true to include the full kmap.Model JSON.",
			schema: obj(map[string]any{
				"spec":          str("path to map.json spec"),
				"fixtures":      propStrArray("paths to *.kavach fixtures"),
				"bin":           str("host command to replay fixtures against (no env default)"),
				"new":           str("candidate fixed host command (requires bin)"),
				"diffs":         propStrArray("paths to kavach diff --json reports to attach"),
				"overlays":      propStrArray("paths to stage overlay JSON files to attach"),
				"out":           str("output path to write a self-contained HTML map"),
				"max_data":      propInt("max bytes of input/output payload previews; default 512, 0 omits payloads", 0),
				"title":         str("override the map title"),
				"include_model": propBool("include the full kmap.Model in the JSON result; default false returns a concise summary"),
			}),
			handler: mcpHandler(mcpMap),
		},
		{
			name:  "kavach_explore",
			title: "Explore capsules for latent bugs",
			desc:  "Proactively test a single build against recorded capsules using seeded schedules of gateway faults (including ambiguous-commit retries and stale reads), backward/calendar clocks, drops/duplicates/moves, and boundary field mutations. Deduplicates by normalized failure signature, classifies against .kavach/known-findings.yaml (new, pre-existing, fixed), and ddmin-shrinks unique findings.",
			schema: obj(map[string]any{
				"fixtures":          propStrArray(capsulesDesc),
				"bin":               str(binDesc),
				"invariants":        str(invAutoDesc),
				"budget":            propInt(fmt.Sprintf("max schedules to evaluate; default %d", replay.DefaultExploreBudget), 1),
				"seed":              propInt("deterministic PRNG seed; default 1"),
				"without":           propStrArray(withoutDesc + "; also batch_split, batch_merge, batch_reorder, schrodinger"),
				"rebase_timestamps": propBool("shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) before exploring"),
				"known_findings":    str("path to .kavach/known-findings.yaml (auto-detected if omitted; \"none\" disables)"),
				"out":               str("directory to save shrunk finding .kavach files"),
				"no_shrink":         propBool("skip automatic ddmin shrinking"),
				"shrink_fields":     propBool("also minimize JSON payload fields during shrinking"),
				"climb":             propBool("enable Phase 2 SeedPool hill climbing across multi-hop perturbations"),
				"climb_budget":      propInt("max Phase 2 climb schedules to evaluate; defaults to budget", 1),
				"target":            propEnum("climb feedback objective: novelty (default), margin, or amplification", "novelty", "margin", "amplification"),
				"pool":              propEnum("climb SeedPool strategy: heap (default) or fifo", "heap", "fifo"),
				"max_amplification": propNum("fail with work_amplification when (gateway calls + emits)/baseline exceeds this ratio (0 disables)", 0),
				"cover":             propEnum("collect subprocess coverage during exploration", "go", "node", "auto"),
				"causality":         propBool("run prefix causality analysis on each newly discovered finding"),
			}, "fixtures"),
			handler: mcpHandler(mcpExplore),
		},
		{
			name:  "kavach_shrink",
			title: "Shrink a failing fixture",
			desc:  "Deterministically minimize a failing .kavach fixture using ddmin while preserving the exact failure class (steps, redundant gateway faults, redundant clock shifts, and optionally JSON payload fields).",
			schema: obj(map[string]any{
				"fixture":            str("path to the failing .kavach fixture"),
				"bin":                str(binDesc),
				"invariants":         str(invAutoDesc),
				"out":                str("optional output path to write the shrunk .kavach fixture"),
				"shrink_fields":      propBool("also minimize JSON payload fields using ddmin"),
				"causality":          propBool("run prefix causality analysis on the shrunk fixture"),
				"causality_points":   propInt("initial prefix points spread over 0..N for causality (default 8)"),
				"causality_branches": propInt("perturbed continuations per prefix for causality (default 16)"),
			}, "fixture"),
			handler: mcpHandler(mcpShrink),
		},
		{
			name:  "kavach_rules_check",
			title: "Check declarative invariants",
			desc:  "Validate declarative .kavach/invariants.yaml rules against recorded capsules, reporting per-rule cases evaluated, vacuity (vacuous/not_exercised), and optional synthetic mutation sensitivity (caught/blind).",
			schema: obj(map[string]any{
				"fixtures":       propStrArray(capsulesDesc),
				"bin":            str(binDesc),
				"invariants":     str("path to .kavach/invariants.yaml (auto-detected if omitted)"),
				"mutate":         propBool("run targeted synthetic corruptions to verify each rule catches mutations (not blind)"),
				"strict_vacuous": propBool("fail if any rule evaluates 0 cases"),
			}, "fixtures"),
			readOnly: true,
			handler:  mcpHandler(mcpRulesCheck),
		},
		{
			name:  "atlas_list_invariants",
			title: "List AST & schema invariants",
			desc:  "List all AST-, schema-, state-, transport-, and clock-extracted system invariants and detected drivers for a local repository without executing code.",
			schema: obj(map[string]any{
				"repo":    str(atlasRepoDesc),
				"service": str("optional monorepo subservice path (e.g., events-processor)"),
			}),
			readOnly: true,
			handler:  mcpHandler(mcpAtlasListInvariants),
		},
		{
			name:  "atlas_trace_invariant",
			title: "Trace causal subgraph for an invariant",
			desc:  "Trace the exact causal subgraph (Entry -> Handler -> State/Gateway -> Sink -> Invariant), guided flow steps, and bounded inline Model.Evidence source excerpts for a single invariant.",
			schema: obj(map[string]any{
				"repo":         str(atlasRepoDesc),
				"invariant_id": str("invariant node ID or invariant name from atlas_list_invariants"),
				"service":      str("optional monorepo subservice path"),
			}, "invariant_id"),
			readOnly: true,
			handler:  mcpHandler(mcpAtlasTraceInvariant),
		},
		{
			name:  "atlas_export_contract",
			title: "Export starter .kavach/invariants.yaml contract",
			desc:  "Export executable .kavach/invariants.yaml and the detected driver-wrap snippet for a local repository so an agent can wire and run kavach explore immediately.",
			schema: obj(map[string]any{
				"repo":          str(atlasRepoDesc),
				"invariant_ids": propStrArray("optional subset of invariant IDs or names to include"),
				"service":       str("optional monorepo subservice path"),
			}),
			readOnly: true,
			handler:  mcpHandler(mcpAtlasExportContract),
		},
	}

	mcpTools = make([]map[string]any, 0, len(specs))
	mcpHandlers = make(map[string]func(json.RawMessage) (map[string]any, error), len(specs))
	for _, s := range specs {
		entry := map[string]any{
			"name":        s.name,
			"title":       s.title,
			"description": s.desc,
			"inputSchema": s.schema,
		}
		if s.readOnly {
			entry["annotations"] = map[string]any{"readOnlyHint": true}
		}
		mcpTools = append(mcpTools, entry)
		mcpHandlers[s.name] = s.handler
	}
}
