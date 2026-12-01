package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

// buildV05TestHost builds ./testdata/v05host inside work.
func buildV05TestHost(t *testing.T, work string) string {
	t.Helper()
	binPath := filepath.Join(work, "v05host-bin")
	cmd := exec.Command("go", "build", "-o", binPath, "./testdata/v05host")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build v05host: %v\n%s", err, out)
	}
	return binPath
}

func writeOrderCapsule(t *testing.T, path string) {
	t.Helper()
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"op":"EVENT"}`)},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"ver":"v1"}`)},
		{Seq: 3, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"key":"refresh"}`), Response: []byte(`1`)},
	}
	meta := journal.Meta{Service: "events", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func writeAgedTTLCapsule(t *testing.T, path string) {
	t.Helper()
	oldTime := time.Now().UTC().Add(-7 * 24 * time.Hour).Truncate(time.Second)
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"op":"EVENT","ingested_at":"` + oldTime.Format(time.RFC3339) + `"}`)},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"ver":"v1"}`)},
	}
	meta := journal.Meta{
		Service:     "events",
		Compression: journal.CompressionNone,
		Start:       journal.StartGenesis,
		RecordedAt:  oldTime.Format(time.RFC3339),
	}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func writeVolatileCapsule(t *testing.T, path string) {
	t.Helper()
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"op":"EVENT"}`)},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:a", Data: []byte("a")},
		{Seq: 3, Type: journal.TypeOutput, Sink: "kafka:b", Data: []byte("b")},
	}
	meta := journal.Meta{Service: "events", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func TestV05ReplayDiffAndContractCLI(t *testing.T) {
	work := t.TempDir()
	host := buildV05TestHost(t, work)

	orderFx := filepath.Join(work, "order.kavach")
	writeOrderCapsule(t, orderFx)
	agedFx := filepath.Join(work, "aged.kavach")
	writeAgedTTLCapsule(t, agedFx)
	volFx := filepath.Join(work, "volatile.kavach")
	writeVolatileCapsule(t, volFx)
	volState := filepath.Join(work, "vol.count")

	// 1. kavach rules scan --kinds transport (verifies CLI wiring & alignment).
	repo := filepath.Join(work, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "consumer.go"), []byte(`package kafka
import (
	"context"
	"github.com/twmb/franz-go/pkg/kgo"
)
func consume(ctx context.Context, cl *kgo.Client, recs []*kgo.Record) {
	var ok []*kgo.Record
	for _, r := range recs {
		if err := handle(r); err != nil {
			continue
		}
		ok = append(ok, r)
	}
	if len(ok) != len(recs) && len(ok) == 0 {
		return
	}
	_ = cl.CommitRecords(ctx, ok...)
}
func handle(*kgo.Record) error { return nil }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, scanOut, scanErr := runCLI(t, "rules", "scan", repo, "--kinds", "transport")
	if code != exitPass || !strings.Contains(scanOut, "transport") || !strings.Contains(scanOut, "commit_without_cursor_rewind") {
		t.Fatalf("rules scan --kinds transport exit=%d:\n%s%s", code, scanOut, scanErr)
	}
	_, helpOut, _ := runCLI(t, "rules", "help")
	if !strings.Contains(helpOut, "transport") {
		t.Fatalf("rules help missing transport:\n%s", helpOut)
	}

	// 2. kavach replay: aged capsule emits clock_rot_warning; --rebase-timestamps clears it.
	code, repOut, repErr := runCLI(t, "replay", agedFx, "--bin", host+" ttlrot", "--invariants", "none")
	if code != exitFail || !strings.Contains(repOut, "clock_rot_warning") {
		t.Fatalf("aged replay without rebase: exit=%d:\n%s%s", code, repOut, repErr)
	}
	code, repRebaseOut, repRebaseErr := runCLI(t, "replay", agedFx, "--bin", host+" ttlrot", "--invariants", "none", "--rebase-timestamps", "--json")
	if code != exitPass || strings.Contains(repRebaseOut, "clock_rot_warning") {
		t.Fatalf("aged replay with --rebase-timestamps: exit=%d:\n%s%s", code, repRebaseOut, repRebaseErr)
	}

	// 3. kavach replay --repeat 2 flags effect_order_volatile on volatile host.
	code, volOut, volErr := runCLI(t, "replay", volFx, "--bin", host+" volatile "+volState, "--invariants", "none", "--repeat", "2", "--json")
	if !strings.Contains(volOut, `"effect_order_volatile": true`) {
		t.Fatalf("replay --repeat 2 expected effect_order_volatile (exit=%d):\n%s%s", code, volOut, volErr)
	}

	// 4. kavach diff: default warns reordered_effects; --strict-effect-order fails with reordered_effects@1.
	code, diffWarnOut, diffWarnErr := runCLI(t, "diff", orderFx, "--old", host+" normal", "--new", host+" swapped",
		"--invariants", "none", "--variants", "0", "--regressions", "0")
	if code != exitPass || !strings.Contains(diffWarnOut, "reordered") || !strings.Contains(diffWarnOut, "redis:zadd") {
		t.Fatalf("diff default reorder warning: exit=%d:\n%s%s", code, diffWarnOut, diffWarnErr)
	}
	code, diffStrictOut, diffStrictErr := runCLI(t, "diff", orderFx, "--old", host+" normal", "--new", host+" swapped",
		"--invariants", "none", "--variants", "0", "--regressions", "0", "--strict-effect-order", "--json")
	if code != exitFail || !strings.Contains(diffStrictOut, `"verdict": "reordered_effects@1"`) || !strings.Contains(diffStrictOut, `"reordered_effects"`) {
		t.Fatalf("diff --strict-effect-order: exit=%d:\n%s%s", code, diffStrictOut, diffStrictErr)
	}

	// 5. kavach contract check: --strict-effect-order and --rebase-timestamps.
	spec := filepath.Join(work, "SPEC.md")
	os.WriteFile(spec, []byte("Emit enriched v2.\n"), 0o644)

	orderContractDir := filepath.Join(work, "contract-order")
	code, _, errs := runCLI(t, "contract", "init", "--dir", orderContractDir, "--spec", spec, "--traffic", orderFx, "--feature-match", `$.op=="EVENT"`)
	if code != exitPass {
		t.Fatalf("contract init order: %s", errs)
	}
	code, _, errs = runCLI(t, "contract", "approve", "--dir", orderContractDir, "--yes")
	if code != exitPass {
		t.Fatalf("contract approve order: %s", errs)
	}
	code, ccWarnOut, ccWarnErr := runCLI(t, "contract", "check", "--dir", orderContractDir, "--old", host+" normal", "--new", host+" swapped_v2", "--no-variants")
	if code != exitPass || !strings.Contains(ccWarnOut, "reordered") || !strings.Contains(ccWarnOut, "redis:zadd") {
		t.Fatalf("contract check default reorder warning: exit=%d:\n%s%s", code, ccWarnOut, ccWarnErr)
	}
	code, ccStrictOut, ccStrictErr := runCLI(t, "contract", "check", "--dir", orderContractDir, "--old", host+" normal", "--new", host+" swapped_v2", "--no-variants", "--strict-effect-order", "--json")
	if code != exitFail || !strings.Contains(ccStrictOut, `"verdict": "reordered_effects@1"`) {
		t.Fatalf("contract check --strict-effect-order: exit=%d:\n%s%s", code, ccStrictOut, ccStrictErr)
	}

	agedContractDir := filepath.Join(work, "contract-aged")
	code, _, errs = runCLI(t, "contract", "init", "--dir", agedContractDir, "--spec", spec, "--traffic", agedFx, "--feature-match", `$.op=="EVENT"`)
	if code != exitPass {
		t.Fatalf("contract init aged: %s", errs)
	}
	code, _, errs = runCLI(t, "contract", "approve", "--dir", agedContractDir, "--yes")
	if code != exitPass {
		t.Fatalf("contract approve aged: %s", errs)
	}
	code, ccRebaseOut, ccRebaseErr := runCLI(t, "contract", "check", "--dir", agedContractDir, "--new", host+" ttlrot_v2", "--no-variants", "--rebase-timestamps", "--json")
	if code != exitPass || !strings.Contains(ccRebaseOut, `"verdict": "pass"`) || strings.Contains(ccRebaseOut, "clock_rot_warning") {
		t.Fatalf("contract check --rebase-timestamps: exit=%d:\n%s%s", code, ccRebaseOut, ccRebaseErr)
	}

	// 6. MCP tools expose and honor strict_effect_order, rebase_timestamps, repeat, reordered_effects, warnings.
	resps := mcpSession(t,
		call(1, "kavach_replay", `{"fixture":`+itoaStr(agedFx)+`,"bin":`+itoaStr(host+" ttlrot")+`,"invariants":"none","rebase_timestamps":true}`),
		call(2, "kavach_diff", `{"fixture":`+itoaStr(orderFx)+`,"old":`+itoaStr(host+" normal")+`,"new":`+itoaStr(host+" swapped")+`,"invariants":"none","variants":0,"regressions":0,"strict_effect_order":true}`),
		call(3, "kavach_contract_check", `{"dir":`+itoaStr(orderContractDir)+`,"old":`+itoaStr(host+" normal")+`,"new":`+itoaStr(host+" swapped_v2")+`,"no_variants":true,"strict_effect_order":true}`),
	)
	sc1, txt1, err1 := toolOutput(t, resps[0])
	if err1 || sc1["passed"] != true {
		t.Fatalf("mcp kavach_replay rebase_timestamps: err=%v %s", err1, txt1)
	}
	sc2, txt2, err2 := toolOutput(t, resps[1])
	if err2 || sc2["verdict"] != "reordered_effects@1" || sc2["reordered_effects"] == nil {
		t.Fatalf("mcp kavach_diff strict_effect_order: err=%v %s", err2, txt2)
	}
	sc3, txt3, err3 := toolOutput(t, resps[2])
	if err3 || sc3["verdict"] != "reordered_effects@1" || sc3["reordered_effects"] == nil {
		t.Fatalf("mcp kavach_contract_check strict_effect_order: err=%v %s", err3, txt3)
	}

	// Verify MCP tools/list schemas expose the new properties.
	listResp := mcpSession(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)[0]
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	wantSchemaProps := map[string][]string{
		"kavach_replay":         {"rebase_timestamps", "repeat"},
		"kavach_diff":           {"strict_effect_order", "rebase_timestamps", "repeat"},
		"kavach_contract_check": {"strict_effect_order", "rebase_timestamps"},
		"kavach_explore":        {"rebase_timestamps"},
	}
	for _, rawTool := range tools {
		tm := rawTool.(map[string]any)
		name := tm["name"].(string)
		if wantProps, ok := wantSchemaProps[name]; ok {
			props := tm["inputSchema"].(map[string]any)["properties"].(map[string]any)
			for _, p := range wantProps {
				if _, exists := props[p]; !exists {
					t.Errorf("MCP tool %s schema missing property %q", name, p)
				}
			}
		}
	}
	// 7. kavach rules check CLI + MCP surfaces sink_semantics_conflict & saga_early_emit_conflict lint warnings.
	lintInv := filepath.Join(work, "lint-invariants.yaml")
	if err := os.WriteFile(lintInv, []byte(`service: events
sinks:
  kafka:events_enriched:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.ver
invariants:
  - name: no_dup_enriched
    kind: at_most_once_emit
    sink: kafka:events_enriched
    key: $.ver
    on_error_emit_count: 0
  - name: enriched_before_refresh
    kind: causal_order
    before: kafka:events_enriched
    after:
      - redis:zadd
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, rcOut, rcErr := runCLI(t, "rules", "check", orderFx, "--bin", host+" normal", "--invariants", lintInv)
	if code != exitPass || !strings.Contains(rcOut, "sink_semantics_conflict") || !strings.Contains(rcOut, "saga_early_emit_conflict") {
		t.Fatalf("rules check human lint output: exit=%d:\n%s%s", code, rcOut, rcErr)
	}
	code, rcJSON, rcJErr := runCLI(t, "rules", "check", orderFx, "--bin", host+" normal", "--invariants", lintInv, "--json")
	if code != exitPass || !strings.Contains(rcJSON, `"lint_warnings"`) || !strings.Contains(rcJSON, `"sink_semantics_conflict"`) || !strings.Contains(rcJSON, `"saga_early_emit_conflict"`) {
		t.Fatalf("rules check json lint output: exit=%d:\n%s%s", code, rcJSON, rcJErr)
	}
	lintMCP := mcpSession(t, call(1, "kavach_rules_check", `{"fixtures":[`+itoaStr(orderFx)+`],"bin":`+itoaStr(host+" normal")+`,"invariants":`+itoaStr(lintInv)+`}`))
	scLint, txtLint, errLint := toolOutput(t, lintMCP[0])
	if errLint || scLint["lint_warnings"] == nil || !strings.Contains(txtLint, "sink_semantics_conflict") || !strings.Contains(txtLint, "saga_early_emit_conflict") {
		t.Fatalf("mcp kavach_rules_check lint_warnings: err=%v %s", errLint, txtLint)
	}

	// 8. kavach explore CLI + MCP: --rebase-timestamps, --without batch_commit_advance, and suppressed_duplicates / informational display.
	code, expRebaseOut, expRebaseErr := runCLI(t, "explore", agedFx, "--bin", host+" ttlrot", "--invariants", "none",
		"--known-findings", "none", "--budget", "4", "--seed", "1", "--without", "batch_commit_advance,clock", "--rebase-timestamps", "--json")
	if code != exitPass || strings.Contains(expRebaseOut, "clock_rot_warning") {
		t.Fatalf("explore --rebase-timestamps exit=%d:\n%s%s", code, expRebaseOut, expRebaseErr)
	}

	// Verify explore suppresses identical-payload duplicates on an idempotent sink during duplicate schedules
	// and renders suppressed/informational stats cleanly in human output, JSON, and MCP.
	idemInv := filepath.Join(work, "idem-invariants.yaml")
	if err := os.WriteFile(idemInv, []byte(`service: events
sinks:
  kafka:events_enriched:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.ver
invariants:
  - name: no_dup_enriched
    kind: at_most_once_emit
    sink: kafka:events_enriched
    key: $.ver
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, expHuman, expHErr := runCLI(t, "explore", orderFx, "--bin", host+" normal", "--invariants", idemInv,
		"--known-findings", "none", "--budget", "12", "--seed", "1", "--without", "gateway_fault,batch_commit_advance,clock,field,pair,move,drop")
	if code != exitPass || !strings.Contains(expHuman, "suppressed") || !strings.Contains(expHuman, "suppressed_idempotent_duplicate") {
		t.Fatalf("explore suppressed duplicates human output exit=%d:\n%s%s", code, expHuman, expHErr)
	}
	code, expJSON, expJErr := runCLI(t, "explore", orderFx, "--bin", host+" normal", "--invariants", idemInv,
		"--known-findings", "none", "--budget", "12", "--seed", "1", "--without", "gateway_fault,batch_commit_advance,clock,field,pair,move,drop", "--json")
	if code != exitPass || !strings.Contains(expJSON, `"suppressed_duplicates"`) || !strings.Contains(expJSON, `"informational"`) {
		t.Fatalf("explore suppressed duplicates JSON exit=%d:\n%s%s", code, expJSON, expJErr)
	}
	expMCP := mcpSession(t, call(1, "kavach_explore", `{"fixtures":[`+itoaStr(orderFx)+`],"bin":`+itoaStr(host+" normal")+`,"invariants":`+itoaStr(idemInv)+`,"known_findings":"none","budget":12,"seed":1,"without":["gateway_fault","batch_commit_advance","clock","field","pair","move","drop"],"rebase_timestamps":true}`))
	scExp, txtExp, errExp := toolOutput(t, expMCP[0])
	if errExp || scExp["passed"] != true || scExp["suppressed_duplicates"] == nil || scExp["informational"] == nil {
		t.Fatalf("mcp kavach_explore informational/rebase_timestamps: err=%v %s", errExp, txtExp)
	}
}
