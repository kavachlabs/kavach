package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/compose"
	"github.com/kavachlabs/kavach/journal"
)

func writeStoreIncident(t *testing.T, dir string) string {
	t.Helper()
	setHello, _ := json.Marshal(map[string]any{"argv": []string{"SET", "greeting", "hello"}})
	setNum, _ := json.Marshal(map[string]any{"argv": []string{"SET", "n", "1"}})
	incrHello, _ := json.Marshal(map[string]any{"argv": []string{"INCR", "greeting"}})
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}},
		{Seq: 1, Type: journal.TypeInput, Source: "test", Data: setHello},
		{Seq: 2, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 3, Type: journal.TypeInput, Source: "test", Data: setNum},
		{Seq: 4, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 5, Type: journal.TypeInput, Source: "test", Data: incrHello},
		{Seq: 6, Type: journal.TypeMarker, Kind: journal.MarkerInvariant, Message: "counter-holds-integer"},
	}
	p := filepath.Join(dir, "incident.kavach")
	meta := journal.Meta{Service: "store", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(p, meta, recs); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRulesScanAndCheckCLI(t *testing.T) {
	host, work := storeContract(t)

	// 1. kavach rules scan on a sample Go file with a wall-clock hazard and schema constraint.
	repo := filepath.Join(work, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "lease.go"), []byte(`package main
import "time"
func renew(exp time.Time) bool {
	return time.Now().Before(exp)
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCLI(t, "rules", "scan", repo, "--kinds", "clock", "--json")
	if code != exitPass {
		t.Fatalf("rules scan exit %d:\n%s%s", code, out, errs)
	}
	if !strings.Contains(out, `"kind": "clock"`) {
		t.Fatalf("expected clock finding in rules scan JSON:\n%s", out)
	}

	// 2. kavach rules check with a vacuous rule fails under --strict-vacuous,
	//    and a real exercising rule passes under --mutate.
	traffic := filepath.Join(work, "traffic.kavach")
	invVac := filepath.Join(work, "inv-vacuous.yaml")
	if err := os.WriteFile(invVac, []byte(`service: store
invariants:
  - name: typo_non_neg
    kind: non_negative
    sink: missing_sink
    field: $.val
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCLI(t, "rules", "check", traffic, "--bin", host+" base", "--invariants", invVac, "--strict-vacuous", "--json")
	if code != exitFail {
		t.Fatalf("expected rules check --strict-vacuous to exit %d, got %d:\n%s%s", exitFail, code, out, errs)
	}
	if !strings.Contains(out, `"status": "vacuous"`) {
		t.Fatalf("expected vacuous status in rules check JSON:\n%s", out)
	}

	invGood := filepath.Join(work, "inv-good.yaml")
	if err := os.WriteFile(invGood, []byte(`service: store
invariants:
  - name: emit_replies
    kind: anti_lobotomy
    sink: reply
    min_ratio_vs_baseline: 1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCLI(t, "rules", "check", traffic, "--bin", host+" base", "--invariants", invGood, "--mutate", "--strict-vacuous")
	if code != exitPass {
		t.Fatalf("expected rules check --mutate to pass (exit %d):\n%s%s", code, out, errs)
	}
	if !strings.Contains(out, "PASS") || !strings.Contains(out, "caught") {
		t.Fatalf("expected PASS and caught in human output:\n%s", out)
	}
}

func TestExploreShrinkFindingsAndReportCLI(t *testing.T) {
	host, work := storeContract(t)
	inc := writeStoreIncident(t, work)
	outDir := filepath.Join(work, "findings-out")
	mdFile := filepath.Join(work, "explore.md")
	kfPath := filepath.Join(work, "known-findings.yaml")

	// 1. kavach explore discovers the counter-holds-integer failure, auto-shrinks it, saves it, and writes --md.
	code, out, errs := runCLI(t, "explore", inc, "--bin", host+" sloppy", "--invariants", "none",
		"--known-findings", "none", "--budget", "12", "--seed", "3", "--out", outDir, "--md", mdFile, "--json")
	if code != exitFail {
		t.Fatalf("explore exit %d, want %d:\n%s%s", code, exitFail, out, errs)
	}
	var exp struct {
		Passed      bool `json:"passed"`
		NewFindings int  `json:"new_findings"`
		Findings    []struct {
			ID          string `json:"id"`
			Signature   string `json:"signature"`
			Status      string `json:"status"`
			SavedFile   string `json:"saved_file"`
			ShrunkSteps int    `json:"shrunk_steps"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(out), &exp); err != nil {
		t.Fatalf("unmarshal explore json: %v\n%s", err, out)
	}
	if exp.Passed || exp.NewFindings == 0 || len(exp.Findings) != exp.NewFindings {
		t.Fatalf("unexpected explore json: %+v", exp)
	}
	f0 := exp.Findings[0]
	if f0.Status != "new" || f0.SavedFile == "" {
		t.Fatalf("unexpected finding: %+v", f0)
	}
	if _, err := os.Stat(f0.SavedFile); err != nil {
		t.Fatalf("saved finding missing at %s: %v", f0.SavedFile, err)
	}
	if mdBytes, err := os.ReadFile(mdFile); err != nil || !strings.Contains(string(mdBytes), "Autonomous Exploration") {
		t.Fatalf("expected explore markdown file, err=%v content=%s", err, string(mdBytes))
	}

	// Saved shrunk finding must replay as failing.
	code, rOut, rErr := runCLI(t, "replay", f0.SavedFile, "--bin", host+" sloppy", "--invariants", "none")
	if code != exitFail || !strings.Contains(rOut, "invariant_violated") {
		t.Fatalf("replay saved finding exit=%d:\n%s%s", code, rOut, rErr)
	}

	// 2. kavach report --format issue on the explore JSON.
	expJSONFile := filepath.Join(work, "explore.json")
	if err := os.WriteFile(expJSONFile, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	issueOutFile := filepath.Join(work, "issue.md")
	code, _, errs = runCLI(t, "report", expJSONFile, "--format", "issue", "-o", issueOutFile)
	if code != exitPass {
		t.Fatalf("report exit %d: %s", code, errs)
	}
	issueBytes, err := os.ReadFile(issueOutFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(issueBytes), "[kavach explore]") || !strings.Contains(string(issueBytes), f0.SavedFile) {
		t.Fatalf("unexpected issue report:\n%s", string(issueBytes))
	}

	// 3. kavach findings accept & list, then re-explore with --known-findings -> pre-existing & exit 0.
	for _, f := range exp.Findings {
		code, accOut, errs := runCLI(t, "findings", "accept", f.Signature, "--file", kfPath, "--reason", "known test bug", "--json")
		if code != exitPass || !strings.Contains(accOut, `"file"`) {
			t.Fatalf("findings accept exit %d:\n%s%s", code, accOut, errs)
		}
	}
	code, listOut, errs := runCLI(t, "findings", "list", "--file", kfPath)
	if code != exitPass || !strings.Contains(listOut, f0.Signature) {
		t.Fatalf("findings list exit %d:\n%s%s", code, listOut, errs)
	}

	code, reOut, errs := runCLI(t, "explore", inc, "--bin", host+" sloppy", "--invariants", "none",
		"--known-findings", kfPath, "--budget", "12", "--seed", "3", "--json")
	if code != exitPass {
		t.Fatalf("re-explore with known-findings expected exit 0, got %d:\n%s%s", code, reOut, errs)
	}
	if !strings.Contains(reOut, `"new_findings": 0`) || !strings.Contains(reOut, `"passed": true`) {
		t.Fatalf("expected new_findings=0 and passed=true:\n%s", reOut)
	}

	// 4. kavach shrink -o shrunk.kavach --shrink-fields --json.
	shrunkOut := filepath.Join(work, "shrunk.kavach")
	code, sOut, errs := runCLI(t, "shrink", inc, "--bin", host+" sloppy", "--invariants", "none", "-o", shrunkOut, "--shrink-fields", "--json")
	if code != exitPass {
		t.Fatalf("shrink exit %d:\n%s%s", code, sOut, errs)
	}
	var sr struct {
		OriginalSteps int `json:"original_steps"`
		ShrunkSteps   int `json:"shrunk_steps"`
	}
	if err := json.Unmarshal([]byte(sOut), &sr); err != nil {
		t.Fatalf("unmarshal shrink json: %v\n%s", err, sOut)
	}
	if sr.OriginalSteps != 3 || sr.ShrunkSteps >= sr.OriginalSteps {
		t.Fatalf("expected shrink 3 -> <3 steps, got %+v", sr)
	}
}

func TestDiffWithoutAndInvariantStatsDisplay(t *testing.T) {
	host, work := storeContract(t)
	inc := writeStoreIncident(t, work)
	invVac := filepath.Join(work, "inv.yaml")
	if err := os.WriteFile(invVac, []byte(`service: store
invariants:
  - name: typo_non_neg
    kind: non_negative
    sink: missing_sink
    field: $.val
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Replay displays VACUOUS warning in human output.
	code, rOut, errs := runCLI(t, "replay", inc, "--bin", host+" good", "--invariants", invVac)
	if code != exitPass {
		t.Fatalf("replay exit %d:\n%s%s", code, rOut, errs)
	}
	if !strings.Contains(rOut, "VACUOUS") || !strings.Contains(rOut, "typo_non_neg") {
		t.Fatalf("expected VACUOUS invariant stats in replay output:\n%s", rOut)
	}

	// Diff supports --without clock,move and displays InvariantStats + outputs invariant_stats in JSON.
	code, dOut, errs := runCLI(t, "diff", inc, "--old", host+" sloppy", "--new", host+" good",
		"--invariants", invVac, "--variants", "3", "--regressions", "0", "--without", "clock,move")
	if code != exitPass {
		t.Fatalf("diff exit %d:\n%s%s", code, dOut, errs)
	}
	if !strings.Contains(dOut, "VACUOUS") || !strings.Contains(dOut, "typo_non_neg") {
		t.Fatalf("expected VACUOUS invariant stats in diff output:\n%s", dOut)
	}

	code, dJSON, errs := runCLI(t, "diff", inc, "--old", host+" sloppy", "--new", host+" good",
		"--invariants", invVac, "--variants", "3", "--regressions", "0", "--without", "clock", "--json")
	if code != exitPass {
		t.Fatalf("diff json exit %d:\n%s%s", code, dJSON, errs)
	}
	if strings.Contains(dJSON, `"kind": "clock"`) {
		t.Fatalf("expected clock variants excluded by --without clock:\n%s", dJSON)
	}
	if !strings.Contains(dJSON, `"invariant_stats"`) {
		t.Fatalf("expected invariant_stats in diff JSON:\n%s", dJSON)
	}
}

func TestComposeCLIInitAndMockRunExplore(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "compose.yaml"), []byte(`services:
  api:
    image: nginx:alpine
    ports:
      - "8080:80"
  db:
    image: postgres:16
`), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errs := runCLI(t, "compose", "init", "--dir", work, "--auto", "--json")
	if code != exitPass {
		t.Fatalf("compose init exit %d:\n%s%s", code, out, errs)
	}
	cfgPath := filepath.Join(work, ".kavach", "compose.yaml")
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected %s created: %v", cfgPath, err)
	}

	// Test cmdComposeRun and cmdComposeExplore with MockDriver (no real Docker required).
	var runOut, runErr bytes.Buffer
	drv := compose.NewMockDriver("api", "db")
	rCode := cmdComposeRun(newUI(&runOut, true), []string{"--config", cfgPath, "--json"}, &runOut, &runErr, drv)
	if rCode != exitPass || !strings.Contains(runOut.String(), `"passed": true`) {
		t.Fatalf("compose run mock exit %d:\n%s%s", rCode, runOut.String(), runErr.String())
	}

	var expOut, expErr bytes.Buffer
	eCode := cmdComposeExplore(newUI(&expOut, true), []string{"--config", cfgPath, "--trials", "2", "--no-baseline", "--json"}, &expOut, &expErr, drv)
	if eCode != exitPass || !strings.Contains(expOut.String(), `"trials_run": 2`) {
		t.Fatalf("compose explore mock exit %d:\n%s%s", eCode, expOut.String(), expErr.String())
	}
}

func TestNewMCPToolsExploreShrinkRulesCheck(t *testing.T) {
	host, work := storeContract(t)
	inc := writeStoreIncident(t, work)
	invGood := filepath.Join(work, "inv.yaml")
	if err := os.WriteFile(invGood, []byte(`service: store
invariants:
  - name: emit_replies
    kind: anti_lobotomy
    sink: reply
    min_ratio_vs_baseline: 1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}
	traffic := filepath.Join(work, "traffic.kavach")
	shrunkPath := filepath.Join(work, "mcp-shrunk.kavach")
	outDir := filepath.Join(work, "mcp-explore-out")

	resps := mcpSession(t,
		call(1, "kavach_explore", `{"fixtures":[`+itoaStr(inc)+`],"bin":`+itoaStr(host+" sloppy")+`,"invariants":"none","known_findings":"none","budget":8,"seed":1,"out":`+itoaStr(outDir)+`}`),
		call(2, "kavach_shrink", `{"fixture":`+itoaStr(inc)+`,"bin":`+itoaStr(host+" sloppy")+`,"invariants":"none","out":`+itoaStr(shrunkPath)+`,"shrink_fields":true}`),
		call(3, "kavach_rules_check", `{"fixtures":[`+itoaStr(traffic)+`],"bin":`+itoaStr(host+" base")+`,"invariants":`+itoaStr(invGood)+`,"mutate":true,"strict_vacuous":true}`),
	)

	scExp, txtExp, errExp := toolOutput(t, resps[0])
	if errExp || scExp["passed"] != false || scExp["new_findings"] != 2.0 { // the baseline failure, and one a moved input causes
		t.Fatalf("kavach_explore unexpected: err=%v %s", errExp, txtExp)
	}
	scShrink, txtShrink, errShrink := toolOutput(t, resps[1])
	if errShrink || scShrink["shrunk_steps"].(float64) >= scShrink["original_steps"].(float64) {
		t.Fatalf("kavach_shrink unexpected: err=%v %s", errShrink, txtShrink)
	}
	if _, err := os.Stat(shrunkPath); err != nil {
		t.Fatalf("expected shrunk output at %s: %v", shrunkPath, err)
	}
	scRules, txtRules, errRules := toolOutput(t, resps[2])
	if errRules || scRules["passed"] != true {
		t.Fatalf("kavach_rules_check unexpected: err=%v %s", errRules, txtRules)
	}
}

func itoaStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
