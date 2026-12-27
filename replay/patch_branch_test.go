package replay

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestUncoveredPatchBranchGateRefusesFixed(t *testing.T) {
	// Minimal recorded incident: buggy panics on op == "bad", fixed rejects cleanly.
	oldH := func() kavach.Handler {
		return handlerFunc(func(env kavach.Env, in kavach.Input) error {
			var ev struct {
				Op   string `json:"op"`
				User string `json:"user"`
				Qty  int    `json:"qty"`
			}
			_ = json.Unmarshal(in.Data, &ev)
			if ev.Op == "bad" {
				return errors.New("boom")
			}
			env.Emit("out", []byte(`{"ok":true}`))
			return nil
		})
	}
	newH := func() kavach.Handler {
		return handlerFunc(func(env kavach.Env, in kavach.Input) error {
			env.Emit("out", []byte(`{"ok":true}`))
			return nil
		})
	}

	j := &journal.Journal{
		Header: journal.Header{Meta: journal.Meta{Service: "test", Start: journal.StartGenesis}},
		Records: []journal.Record{
			{Seq: 1, Type: journal.TypeInput, Source: "http:POST /x", Data: []byte(`{"op":"bad","user":"alice","qty":3}`)},
			{Seq: 2, Type: journal.TypeMarker, Kind: "error", Message: "boom"},
		},
	}

	cov, err := NewCoverageCollector(CoverageModeGo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Simulate coverage profile covering lines 10-14 (branch 1) but NOT lines 20-24 (branch 2).
	replayNewWithCov := func(vj *journal.Journal) (*Result, error) {
		res, err := RunWith(vj, newH, Options{})
		if err != nil {
			return nil, err
		}
		res.Coverage = &CoverageProfile{
			Mode: CoverageModeGo,
			Blocks: map[string]uint32{
				"utils/time.go:10.1,14.2": 3,
				"utils/time.go:20.1,24.2": 0,
			},
		}
		return res, nil
	}
	replayOld := func(vj *journal.Journal) (*Result, error) {
		return RunWith(vj, oldH, Options{})
	}

	// 1. Uncovered edited branch (lines 20-24) MUST fail with StatusUncoveredPatchBranch!
	v, err := VerifyWith(j, replayOld, replayNewWithCov, VerifyOptions{
		MinVariants: 5,
		Regressions: -1,
		Coverage:    cov,
		PatchBranches: []PatchBranch{
			{File: "utils/time.go", FuncName: "CheckDeadline", Kind: "if", StartLine: 10, EndLine: 14},
			{File: "utils/time.go", FuncName: "CheckDeadline", Kind: "else", StartLine: 20, EndLine: 24},
		},
	})
	if err != nil {
		t.Fatalf("VerifyWith: %v", err)
	}
	if v.Status != StatusUncoveredPatchBranch {
		t.Fatalf("got status %s (%s), want %s", v.Status, v.Detail, StatusUncoveredPatchBranch)
	}
	if len(v.UncoveredPatchBranches) != 1 || v.UncoveredPatchBranches[0].StartLine != 20 {
		t.Fatalf("unexpected uncovered branches: %+v", v.UncoveredPatchBranches)
	}

	// 2. When all edited branches are hit, VerifyWith returns StatusFixed!
	cov2, _ := NewCoverageCollector(CoverageModeGo, t.TempDir())
	v2, err := VerifyWith(j, replayOld, replayNewWithCov, VerifyOptions{
		MinVariants: 5,
		Regressions: -1,
		Coverage:    cov2,
		PatchBranches: []PatchBranch{
			{File: "utils/time.go", FuncName: "CheckDeadline", Kind: "if", StartLine: 10, EndLine: 14},
		},
	})
	if err != nil {
		t.Fatalf("VerifyWith covered: %v", err)
	}
	if v2.Status != StatusFixed {
		t.Fatalf("got status %s (%s), want fixed", v2.Status, v2.Detail)
	}
}

func TestPrioritizeByFaultTargets(t *testing.T) {
	stream := []exploreCandidate{
		{mutation: "gateway fault on step seq 1 (pg #1): timeout"},
		{mutation: "schrodinger_post_commit on step seq 1 (http #2): 504 Gateway Timeout"},
		{mutation: "gateway fault on step seq 1 (redis #3): LOADING"},
	}
	out := prioritizeByFaultTargets(stream, []ExploreFaultTarget{
		{Gateway: "http", GatewayOpIndex: 2, SeamKind: "outbound_before_tx_commit"},
	})
	if len(out) != 3 || out[0].mutation != stream[1].mutation {
		t.Fatalf("expected targeted http #2 schedule first, got %+v", out)
	}
}

type handlerFunc func(env kavach.Env, in kavach.Input) error

func (f handlerFunc) Handle(env kavach.Env, in kavach.Input) error { return f(env, in) }
