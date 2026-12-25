package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func buildLedgerTestBin(t *testing.T, work string) string {
	t.Helper()
	binPath := filepath.Join(work, "ledger-bin")
	cmd := exec.Command("go", "build", "-o", binPath, "../../examples/ledger/sdk")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ledger: %v\n%s", err, out)
	}
	return binPath
}

func TestExploreCLIClimbFlagsWarningsAndMCP(t *testing.T) {
	work := t.TempDir()
	host := buildV05TestHost(t, work)
	capPath := filepath.Join(work, "order.kavach")
	writeOrderCapsule(t, capPath)

	// Invalid flag values return exitUsage.
	for _, badArgs := range [][]string{
		{"explore", capPath, "--bin", host + " normal", "--target", "bogus"},
		{"explore", capPath, "--bin", host + " normal", "--pool", "bogus"},
		{"explore", capPath, "--bin", host + " normal", "--cover", "python"},
		{"explore", capPath, "--bin", host + " normal", "--climb-budget", "-1"},
		{"explore", capPath, "--bin", host + " normal", "--max-amplification", "-0.5"},
	} {
		code, _, errOut := runCLI(t, badArgs...)
		if code != exitUsage {
			t.Fatalf("args %v: got exit %d, want exitUsage (%d); stderr=%s", badArgs, code, exitUsage, errOut)
		}
	}

	// Text mode prints climb stats and health warnings (unexercised_rules).
	invPath := filepath.Join(work, "inv.yaml")
	if err := os.WriteFile(invPath, []byte(`service: events
invariants:
  - name: unused_balance_rule
    kind: non_negative
    sink: never.seen.sink
    field: $.balance
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, txtOut, txtErr := runCLI(t, "explore", capPath, "--bin", host+" normal",
		"--invariants", invPath, "--known-findings", "none",
		"--budget", "8", "--climb", "--climb-budget", "6", "--target", "novelty", "--pool", "heap", "--seed", "1")
	if code != exitPass {
		t.Fatalf("explore text exit=%d:\n%s%s", code, txtOut, txtErr)
	}
	for _, want := range []string{"climb", "target=novelty", "warnings", "[unexercised_rules]", "unused_balance_rule"} {
		if !strings.Contains(txtOut, want) {
			t.Errorf("explore text output missing %q:\n%s", want, txtOut)
		}
	}

	// JSON mode includes climb and warnings, and is deterministic across same seed.
	argsJSON := []string{"explore", capPath, "--bin", host + " normal",
		"--invariants", invPath, "--known-findings", "none",
		"--budget", "8", "--climb", "--climb-budget", "6", "--target", "novelty", "--pool", "fifo", "--seed", "3", "--json"}
	c1, j1, je1 := runCLI(t, argsJSON...)
	c2, j2, je2 := runCLI(t, argsJSON...)
	if c1 != exitPass || c2 != exitPass {
		t.Fatalf("explore json exit=(%d,%d):\n%s\n%s", c1, c2, je1, je2)
	}
	normJSON := func(raw string) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("unmarshal explore json: %v\n%s", err, raw)
		}
		delete(m, "wall_ms")
		b, _ := json.Marshal(m)
		return string(b)
	}
	if n1, n2 := normJSON(j1), normJSON(j2); n1 != n2 {
		t.Fatalf("non-deterministic CLI explore --climb --json:\nrun1=%s\nrun2=%s", n1, n2)
	}

	// MCP tools/list exposes new kavach_explore properties and tools/call returns climb + warnings.
	listResp := mcpSession(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)[0]
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	foundExplore := false
	for _, rawTool := range tools {
		tm := rawTool.(map[string]any)
		if tm["name"] == "kavach_explore" {
			foundExplore = true
			props := tm["inputSchema"].(map[string]any)["properties"].(map[string]any)
			for _, wantProp := range []string{"climb", "climb_budget", "target", "pool", "max_amplification", "cover", "causality"} {
				if _, ok := props[wantProp]; !ok {
					t.Errorf("MCP kavach_explore missing property %q", wantProp)
				}
			}
		}
	}
	if !foundExplore {
		t.Fatal("kavach_explore missing from MCP tools/list")
	}

	resps := mcpSession(t,
		call(1, "kavach_explore", `{"fixtures":[`+itoaStr(capPath)+`],"bin":`+itoaStr(host+" normal")+`,"invariants":`+itoaStr(invPath)+`,"known_findings":"none","budget":8,"climb":true,"climb_budget":6,"target":"novelty","seed":1}`),
	)
	sc, txt, isErr := toolOutput(t, resps[0])
	if isErr || sc["passed"] != true || sc["climb"] == nil || sc["warnings"] == nil {
		t.Fatalf("mcp kavach_explore climb/warnings unexpected: err=%v %s", isErr, txt)
	}
}

func TestExploreCLINoFlagsLedgerBaselineRegression(t *testing.T) {
	work := t.TempDir()
	ledger := buildLedgerTestBin(t, work)

	code, out, errOut := runCLI(t, "explore", fixture, "--bin", ledger, "--json")
	if code != exitFail {
		t.Fatalf("expected exitFail (1) for null-amount.kavach, got %d:\n%s%s", code, out, errOut)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out)
	}
	if m["passed"] != false || m["schedules_run"] != 64.0 || m["unique_findings"] != 1.0 || m["schedules_skipped"] != 27.0 || m["total_failures"] != 51.0 {
		t.Fatalf("unexpected null-amount explore baseline summary: %s", out)
	}
	for _, newField := range []string{"climb", "coverage", "uncovered_handlers", "warnings"} {
		if _, exists := m[newField]; exists {
			t.Fatalf("unexpected %q field on default no-flags null-amount explore report: %s", newField, out)
		}
	}
	findings := m["findings"].([]any)
	f0 := findings[0].(map[string]any)
	if f0["verdict"] != "still_failing@1" || f0["hit_count"] != 51.0 || f0["shrunk"] != true {
		t.Fatalf("unexpected finding[0] on null-amount.kavach: %v", f0)
	}
	if _, hasHops := f0["hops"]; hasHops {
		t.Fatalf("unexpected hops field on Phase 1 null-amount finding: %v", f0)
	}
	if _, hasCausality := f0["causality"]; hasCausality {
		t.Fatalf("unexpected causality field when --causality is off: %v", f0)
	}
}

func TestExploreCLIWorkAmplification(t *testing.T) {
	work := t.TempDir()
	host := buildV05TestHost(t, work)

	// Capsule with 1 input + 1 output; duplicate schedule runs 2 outputs (2x amplification).
	capPath := filepath.Join(work, "amp.kavach")
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"op":"EVENT"}`)},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"ver":"v1"}`)},
	}
	if err := journal.WriteFile(capPath, journal.Meta{Service: "events", Compression: journal.CompressionNone, Start: journal.StartGenesis}, recs); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCLI(t, "explore", capPath, "--bin", host+" normal",
		"--invariants", "none", "--known-findings", "none",
		"--budget", "4", "--seed", "1", "--max-amplification", "1.5",
		"--without", "gateway_fault,batch_commit_advance,clock,field,pair,move,drop", "--json")
	if code != exitFail {
		t.Fatalf("expected exitFail for work_amplification, got %d:\n%s%s", code, out, errOut)
	}
	if !strings.Contains(out, replay.KindWorkAmplification) {
		t.Fatalf("expected %s in output:\n%s", replay.KindWorkAmplification, out)
	}
}

func TestExploreCLICoverCausalityAndMCPShrinkCausality(t *testing.T) {
	work := t.TempDir()
	ledgerCov := filepath.Join(work, "ledger-cov")
	buildCmd := exec.Command("go", "build", "-cover", "-o", ledgerCov, "../../examples/ledger/sdk")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build -cover ledger: %v\n%s", err, out)
	}

	// Text mode --cover go prints coverage summary and top uncovered handlers.
	code, txtOut, txtErr := runCLI(t, "explore", fixture, "--bin", ledgerCov, "--cover", "go", "--budget", "4", "--no-shrink")
	if code != exitFail {
		t.Fatalf("explore --cover go text exit=%d:\n%s%s", code, txtOut, txtErr)
	}
	for _, want := range []string{"coverage", "uncovered", "blocks"} {
		if !strings.Contains(txtOut, want) {
			t.Errorf("explore --cover text missing %q:\n%s", want, txtOut)
		}
	}

	// JSON mode --cover go --causality includes coverage, uncovered_handlers, and findings[].causality.
	code, jsonOut, jsonErr := runCLI(t, "explore", fixture, "--bin", ledgerCov, "--cover", "go", "--causality", "--budget", "4", "--no-shrink", "--json")
	if code != exitFail {
		t.Fatalf("explore --cover go --causality json exit=%d:\n%s%s", code, jsonOut, jsonErr)
	}
	var expMap map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &expMap); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, jsonOut)
	}
	if expMap["coverage"] == nil || expMap["uncovered_handlers"] == nil {
		t.Fatalf("expected coverage and uncovered_handlers in JSON: %s", jsonOut)
	}
	findings := expMap["findings"].([]any)
	f0 := findings[0].(map[string]any)
	if f0["causality"] == nil {
		t.Fatalf("expected findings[0].causality populated with --causality: %v", f0)
	}

	// MCP kavach_shrink exposes causality args in tools/list and returns causality when requested.
	listResp := mcpSession(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)[0]
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	for _, rawTool := range tools {
		tm := rawTool.(map[string]any)
		if tm["name"] == "kavach_shrink" {
			props := tm["inputSchema"].(map[string]any)["properties"].(map[string]any)
			for _, wantProp := range []string{"causality", "causality_points", "causality_branches"} {
				if _, ok := props[wantProp]; !ok {
					t.Errorf("MCP kavach_shrink missing property %q", wantProp)
				}
			}
		}
	}

	resps := mcpSession(t,
		call(1, "kavach_shrink", `{"fixture":`+itoaStr(fixture)+`,"bin":`+itoaStr(ledgerCov)+`,"invariants":"none","causality":true,"causality_points":4,"causality_branches":4}`),
	)
	sc, txt, isErr := toolOutput(t, resps[0])
	if isErr || sc["causality"] == nil {
		t.Fatalf("mcp kavach_shrink causality unexpected: err=%v %s", isErr, txt)
	}
}
