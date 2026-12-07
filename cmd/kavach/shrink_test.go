package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kmap"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func stripJSONField(raw string, key string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil
	}
	delete(m, key)
	return m
}

func TestCmdShrinkCausalityJSONOverlayAndMap(t *testing.T) {
	oldBin, _ := buildLedgerHosts(t)
	tmp := t.TempDir()

	// 1. Existing no-new-flags behavior omits causality/overlay_file and stays deterministic.
	code, plain1, errb := runCLI(t, "shrink", fixture, "--bin", oldBin, "--json")
	if code != exitPass {
		t.Fatalf("shrink plain exit %d, stderr:\n%s", code, errb)
	}
	code, plain2, errb := runCLI(t, "shrink", fixture, "--bin", oldBin, "--json")
	if code != exitPass {
		t.Fatalf("shrink plain second run exit %d, stderr:\n%s", code, errb)
	}
	p1 := stripJSONField(plain1, "wall_ms")
	p2 := stripJSONField(plain2, "wall_ms")
	if p1 == nil || p2 == nil {
		t.Fatalf("failed to decode shrink plain json:\n%s", plain1)
	}
	if _, has := p1["causality"]; has {
		t.Fatalf("plain shrink JSON should omit causality, got %s", plain1)
	}
	if _, has := p1["overlay_file"]; has {
		t.Fatalf("plain shrink JSON should omit overlay_file, got %s", plain1)
	}
	b1, _ := json.Marshal(p1)
	b2, _ := json.Marshal(p2)
	if string(b1) != string(b2) {
		t.Fatalf("plain shrink non-deterministic:\nrun1=%s\nrun2=%s", b1, b2)
	}

	// 2. --causality --json --overlay-out produces deterministic causality + valid map overlay.
	ov1 := filepath.Join(tmp, "causality-1.overlay.json")
	ov2 := filepath.Join(tmp, "causality-2.overlay.json")
	shrunkOut := filepath.Join(tmp, "shrunk.kavach")

	code, cOut1, errb := runCLI(t, "shrink", fixture, "--bin", oldBin,
		"-o", shrunkOut,
		"--causality", "--causality-points", "6", "--causality-branches", "12",
		"--overlay-out", ov1, "--json")
	if code != exitPass {
		t.Fatalf("shrink --causality exit %d, stderr:\n%s\nstdout:\n%s", code, errb, cOut1)
	}
	code, cOut2, errb := runCLI(t, "shrink", fixture, "--bin", oldBin,
		"-o", shrunkOut,
		"--causality", "--causality-points", "6", "--causality-branches", "12",
		"--overlay-out", ov1, "--json")
	if code != exitPass {
		t.Fatalf("shrink --causality rerun exit %d, stderr:\n%s", code, errb)
	}

	m1 := stripJSONField(cOut1, "wall_ms")
	m2 := stripJSONField(cOut2, "wall_ms")
	mb1, _ := json.Marshal(m1)
	mb2, _ := json.Marshal(m2)
	if string(mb1) != string(mb2) {
		t.Fatalf("shrink --causality --json not deterministic:\nrun1=%s\nrun2=%s", mb1, mb2)
	}

	var parsed struct {
		OverlayFile string                  `json:"overlay_file"`
		ShrunkSteps int                     `json:"shrunk_steps"`
		Causality   *replay.CausalityResult `json:"causality"`
	}
	if err := json.Unmarshal([]byte(cOut1), &parsed); err != nil {
		t.Fatalf("unmarshal causality shrink json: %v\n%s", err, cOut1)
	}
	if parsed.OverlayFile != ov1 {
		t.Fatalf("overlay_file = %q, want %q", parsed.OverlayFile, ov1)
	}
	if parsed.Causality == nil {
		t.Fatalf("expected non-nil causality in JSON:\n%s", cOut1)
	}
	if parsed.Causality.Failure == "" {
		t.Fatalf("expected non-empty causality failure")
	}
	if max := 2 * 6 * 12; parsed.Causality.Replays > max {
		t.Fatalf("replays %d exceeds cap %d", parsed.Causality.Replays, max)
	}
	if len(parsed.Causality.Points) == 0 {
		t.Fatalf("expected non-empty causality points")
	}
	lastPt := parsed.Causality.Points[len(parsed.Causality.Points)-1]
	if lastPt.Prefix != parsed.ShrunkSteps || lastPt.Rate != 1.0 {
		t.Fatalf("final point = %+v, want Prefix=%d Rate=1.0", lastPt, parsed.ShrunkSteps)
	}

	// Verify human-readable text output without --json also renders causality summary.
	code, txtOut, errb := runCLI(t, "shrink", fixture, "--bin", oldBin,
		"--causality", "--causality-points", "4", "--causality-branches", "8",
		"--overlay-out", ov2)
	if code != exitPass {
		t.Fatalf("shrink --causality text exit %d, stderr:\n%s", code, errb)
	}
	if !strings.Contains(txtOut, "causality") || !strings.Contains(txtOut, "overlay") {
		t.Fatalf("expected causality/overlay summary in stdout:\n%s", txtOut)
	}

	// 3. Render both overlays (pointing to shrunkOut vs original fixture) via kavach map --overlay.
	specPath := "../../examples/ledger/.kavach/plan/map.json"
	code, mapJSON, errb := runCLI(t, "map", specPath, shrunkOut, "--overlay", ov1, "--json")
	if code != exitPass {
		t.Fatalf("map --overlay (shrunk) exit %d, stderr:\n%s", code, errb)
	}
	var km kmap.Model
	if err := json.Unmarshal([]byte(mapJSON), &km); err != nil {
		t.Fatalf("decode map json: %v\n%s", err, mapJSON)
	}
	if len(km.Overlays) != 1 || km.Overlays[0].Mode != "causality" {
		t.Fatalf("expected causality overlay in map model, got %+v", km.Overlays)
	}
	if len(km.Warnings) != 0 {
		t.Fatalf("unexpected map warnings: %v", km.Warnings)
	}

	outHTML := filepath.Join(tmp, "causality-map.html")
	code, mapTxt, errb := runCLI(t, "map", specPath, fixture, "--overlay", ov2, "-o", outHTML)
	if code != exitPass {
		t.Fatalf("map --overlay -o html exit %d, stderr:\n%s\nstdout:\n%s", code, errb, mapTxt)
	}
	if parsed.Causality.Jump != nil && !strings.Contains(mapTxt, "root-cause seq") {
		t.Fatalf("expected map summary to report root-cause seq when Jump != nil, got:\n%s", mapTxt)
	}
	htmlBytes, err := os.ReadFile(outHTML)
	if err != nil {
		t.Fatalf("read html: %v", err)
	}
	if !strings.Contains(string(htmlBytes), "root-cause") {
		t.Fatalf("rendered map HTML missing root-cause highlight styling/logic")
	}

	// 4. Flag validation for invalid counts.
	code, _, _ = runCLI(t, "shrink", fixture, "--bin", oldBin, "--causality", "--causality-points", "0")
	if code != exitUsage {
		t.Fatalf("invalid --causality-points exit %d, want %d", code, exitUsage)
	}
	code, _, _ = runCLI(t, "shrink", fixture, "--bin", oldBin, "--causality", "--causality-branches", "0")
	if code != exitUsage {
		t.Fatalf("invalid --causality-branches exit %d, want %d", code, exitUsage)
	}
}

func TestCmdShrinkCausalityMultiStepJumpAndRootCauseMap(t *testing.T) {
	host, work := storeContract(t)

	// 6-step store incident: step 3 (seq 5) writes non-integer "hello" into key
	// "greeting", steps 1/2/4/5 touch unrelated keys, step 6 runs INCR greeting
	// and violates invariant counter-holds-integer. Shrinking reduces to 2 steps
	// (original seq 5 + seq 11), and causality jumps at prefix 1 -> original seq 5.
	cmdRec := func(argv ...string) []byte {
		b, _ := json.Marshal(map[string]any{"argv": argv})
		return b
	}
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}},
		{Seq: 1, Type: journal.TypeInput, Source: "test", Data: cmdRec("SET", "k1", "1")},
		{Seq: 2, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 3, Type: journal.TypeInput, Source: "test", Data: cmdRec("SET", "k2", "2")},
		{Seq: 4, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 5, Type: journal.TypeInput, Source: "test", Data: cmdRec("SET", "greeting", "hello")},
		{Seq: 6, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 7, Type: journal.TypeInput, Source: "test", Data: cmdRec("SET", "k3", "3")},
		{Seq: 8, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 9, Type: journal.TypeInput, Source: "test", Data: cmdRec("SET", "k4", "4")},
		{Seq: 10, Type: journal.TypeOutput, Sink: "reply", Data: []byte("OK")},
		{Seq: 11, Type: journal.TypeInput, Source: "test", Data: cmdRec("INCR", "greeting")},
		{Seq: 12, Type: journal.TypeMarker, Kind: journal.MarkerInvariant, Message: "counter-holds-integer"},
	}
	incPath := filepath.Join(work, "multi-store-inc.kavach")
	meta := journal.Meta{Service: "store", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(incPath, meta, recs); err != nil {
		t.Fatal(err)
	}

	ovPath := filepath.Join(work, "store-causality.overlay.json")
	code, out, errb := runCLI(t, "shrink", incPath, "--bin", host+" sloppy",
		"--invariants", "none",
		"--causality", "--causality-points", "4", "--causality-branches", "16",
		"--overlay-out", ovPath, "--json")
	if code != exitPass {
		t.Fatalf("shrink --causality exit %d, stderr:\n%s\nstdout:\n%s", code, errb, out)
	}

	var parsed struct {
		OriginalSteps int                     `json:"original_steps"`
		ShrunkSteps   int                     `json:"shrunk_steps"`
		Causality     *replay.CausalityResult `json:"causality"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out)
	}
	if parsed.OriginalSteps != 6 || parsed.ShrunkSteps != 2 {
		t.Fatalf("steps = %d -> %d, want 6 -> 2", parsed.OriginalSteps, parsed.ShrunkSteps)
	}
	if parsed.Causality == nil || parsed.Causality.Jump == nil {
		t.Fatalf("expected non-nil Jump on 2-step shrunk store trace, got %+v", parsed.Causality)
	}
	if parsed.Causality.Jump.Prefix != 1 {
		t.Fatalf("Jump = %+v, want Prefix=1", parsed.Causality.Jump)
	}

	ovBytes, err := os.ReadFile(ovPath)
	if err != nil {
		t.Fatal(err)
	}
	var ov kmap.Overlay
	if err := json.Unmarshal(ovBytes, &ov); err != nil {
		t.Fatalf("decode overlay: %v\n%s", err, ovBytes)
	}
	var foundFailStage bool
	for _, st := range ov.Lanes[0].Stages {
		if st.Status == "fail" && strings.HasPrefix(st.Verdict, "root-cause:") {
			foundFailStage = true
			if rc, _ := st.Metrics["root_cause"].(bool); !rc {
				t.Errorf("fail stage missing metrics.root_cause=true: %+v", st.Metrics)
			}
			// Without -o, overlay maps shrunk step 1 back to original seq 5.
			if fs, _ := st.Metrics["fixture_seq"].(float64); fs != 5 {
				t.Errorf("fixture_seq = %v, want 5 (original seq of SET greeting hello)", st.Metrics["fixture_seq"])
			}
		}
	}
	if !foundFailStage {
		t.Fatalf("overlay missing fail/root-cause stage:\n%s", ovBytes)
	}

	// Render overlay with kavach map on the original fixture.
	htmlOut := filepath.Join(work, "store-causality-map.html")
	code, mapTxt, errb := runCLI(t, "map", incPath, "--overlay", ovPath, "-o", htmlOut)
	if code != exitPass {
		t.Fatalf("map --overlay exit %d, stderr:\n%s\nstdout:\n%s", code, errb, mapTxt)
	}
	if !strings.Contains(mapTxt, "root-cause seq 5") {
		t.Fatalf("expected map summary to report 'root-cause seq 5', got:\n%s", mapTxt)
	}
	htmlBytes, err := os.ReadFile(htmlOut)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(htmlBytes), "root-cause") || !strings.Contains(string(htmlBytes), "25% → 75%") {
		t.Fatalf("rendered map HTML missing root-cause highlight/jump rate")
	}
}
