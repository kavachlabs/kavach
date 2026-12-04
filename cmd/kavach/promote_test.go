package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func writeSampleRawCapsule(t *testing.T, path string) {
	t.Helper()
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{
			{Key: "env.ENV", Form: journal.FactValue, Value: []byte("prod")},
		}},
		{Seq: 1, Type: journal.TypeInput, Source: "http:POST /pay", Position: "1", Data: []byte(`{"id":"p1","amount":250}`)},
		{Seq: 2, Type: journal.TypeClock, UnixNanos: 1_700_000_000_000_000_000},
		{Seq: 3, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT * FROM accounts"}`), Response: []byte(`{"bal":500}`)},
		{Seq: 4, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"acct:1"}`), Response: []byte(`"hit"`)},
		{Seq: 5, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST", Request: []byte(`{"url":"https://psp.test/pay"}`), Response: []byte(`{"ok":true}`)},
		{Seq: 6, Type: journal.TypeOutput, Sink: "pg:exec", Data: []byte(`UPDATE accounts SET bal=250`)},
		{Seq: 7, Type: journal.TypeOutput, Sink: "redis:set", Data: []byte(`SET acct:1 250`)},
		{Seq: 8, Type: journal.TypeOutput, Sink: "kafka:payments.settled", Data: []byte(`{"id":"p1","status":"settled"}`)},
	}
	meta := journal.Meta{
		Service:     "payments",
		Start:       journal.StartGenesis,
		Compression: journal.CompressionZstd,
		Run:         "run-99",
	}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func TestPromoteCLIKavachAndKAR(t *testing.T) {
	dir := t.TempDir()
	rawPath := filepath.Join(dir, "raw-incident.kavach")
	writeSampleRawCapsule(t, rawPath)

	invPath := filepath.Join(dir, "invariants.yaml")
	if err := os.WriteFile(invPath, []byte(`service: payments
invariants:
  - name: settled_anti_lobotomy
    kind: anti_lobotomy
    sink: kafka:payments.settled
    min_ratio_vs_baseline: 1.0
`), 0o644); err != nil {
		t.Fatal(err)
	}

	outPath := filepath.Join(dir, "out", "ab.kavach")
	code, out, errs := runCLI(t, "promote", rawPath, "-o", outPath, "--invariants", invPath, "--json")
	if code != exitPass {
		t.Fatalf("kavach promote failed: code=%d stderr=%s stdout=%s", code, errs, out)
	}

	var report struct {
		Count      int                    `json:"count"`
		Antibodies []replay.PromoteResult `json:"antibodies"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("unmarshal promote JSON: %v\n%s", err, out)
	}
	if report.Count != 1 || len(report.Antibodies) != 1 {
		t.Fatalf("unexpected count=%d len=%d", report.Count, len(report.Antibodies))
	}
	ab := report.Antibodies[0]
	if ab.Tier != journal.TierAntibody || ab.StrippedGateways != 2 || ab.StrippedOutputs != 2 || ab.RetainedGateways != 1 || ab.RetainedOutputs != 1 {
		t.Fatalf("unexpected promote summary: %+v", ab)
	}
	if len(ab.InvariantStats) != 1 || ab.InvariantStats[0].Status != replay.InvariantStatusHolds {
		t.Fatalf("unexpected invariant stats: %+v", ab.InvariantStats)
	}

	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if j.Header.Meta.Tier != journal.TierAntibody {
		t.Fatalf("Tier = %q, want antibody", j.Header.Meta.Tier)
	}
	if j.Header.Meta.PromotedFrom != "raw-incident.kavach" {
		t.Fatalf("PromotedFrom = %q, want raw-incident.kavach", j.Header.Meta.PromotedFrom)
	}

	// Also test .kar input into an output directory.
	rawBytes, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	karBytes, err := replay.EncodeKAR([]replay.KAREntry{
		{Cell: "c1", CellEpoch: 1, TxID: 1, Bytes: rawBytes},
		{Cell: "c2", CellEpoch: 1, TxID: 2, Bytes: rawBytes},
	})
	if err != nil {
		t.Fatal(err)
	}
	karPath := filepath.Join(dir, "incidents.kar")
	if err := os.WriteFile(karPath, karBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	karOutDir := filepath.Join(dir, "kar-antibodies")
	code, out, errs = runCLI(t, "promote", karPath, "-o", karOutDir)
	if code != exitPass {
		t.Fatalf("kavach promote .kar failed: code=%d stderr=%s stdout=%s", code, errs, out)
	}
	if !strings.Contains(out, "tier=antibody") || !strings.Contains(out, "stripped 2 gateways, 2 outputs") {
		t.Fatalf("unexpected text output:\n%s", out)
	}
	matches, err := filepath.Glob(filepath.Join(karOutDir, "*.antibody.kavach"))
	if err != nil || len(matches) != 2 {
		t.Fatalf("expected 2 promoted files in %s, got %v (err=%v)", karOutDir, matches, err)
	}
}

func TestPromoteCLIUsageErrors(t *testing.T) {
	if code, _, _ := runCLI(t, "promote"); code != exitUsage {
		t.Fatalf("expected exitUsage for missing args, got %d", code)
	}
	dir := t.TempDir()
	p1 := filepath.Join(dir, "a.kavach")
	p2 := filepath.Join(dir, "b.kavach")
	writeSampleRawCapsule(t, p1)
	writeSampleRawCapsule(t, p2)

	if code, _, _ := runCLI(t, "promote", p1, p2, "-o", filepath.Join(dir, "single.kavach")); code != exitUsage {
		t.Fatalf("expected exitUsage when -o is .kavach file for multiple inputs, got %d", code)
	}
	var buf bytes.Buffer
	_ = buf
}
