package replay_test

import (
	"math"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestComputeMarginScoreNonNegative(t *testing.T) {
	rules := []kconfig.InvariantRule{
		{
			Name:  "bal_non_neg",
			Kind:  kconfig.KindNonNegative,
			Sink:  "ledger.entries",
			Field: "$.balance",
		},
	}
	baseRes := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "ledger.entries", Data: []byte(`{"balance":100}`)}}},
			{Seq: 2, Outputs: []kavach.Output{{Sink: "ledger.entries", Data: []byte(`{"balance":50}`)}}},
		},
	}
	// Run stays higher than baseline -> clipped at 0.
	higher := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "ledger.entries", Data: []byte(`{"balance":80}`)}}},
		},
	}
	if got := replay.ComputeMarginScore(higher, baseRes, rules, nil); got != 0 {
		t.Fatalf("higher balance score = %v, want 0", got)
	}

	// Run drops min from 50 to 10 -> (50 - 10) / 50 = 0.8.
	closer := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "ledger.entries", Data: []byte(`{"balance":10}`)}}},
		},
	}
	if got := replay.ComputeMarginScore(closer, baseRes, rules, nil); math.Abs(got-0.8) > 1e-9 {
		t.Fatalf("closer balance score = %v, want 0.8", got)
	}

	// When baseMin == 0, denom = max(|0|, 1) = 1; runMin = -5 -> 5.0.
	zeroBase := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "ledger.entries", Data: []byte(`{"balance":0}`)}}},
		},
	}
	negRun := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "ledger.entries", Data: []byte(`{"balance":-5}`)}}},
		},
	}
	if got := replay.ComputeMarginScore(negRun, zeroBase, rules, nil); math.Abs(got-5.0) > 1e-9 {
		t.Fatalf("zero base negative run score = %v, want 5.0", got)
	}
}

func TestComputeMarginScoreAtMostOnceAndAntiLobotomyAndMax(t *testing.T) {
	rules := []kconfig.InvariantRule{
		{
			Name: "once_per_order",
			Kind: kconfig.KindAtMostOnceEmit,
			Sink: "kafka:charged",
			Key:  "$.order_id",
		},
		{
			Name:               "keep_emits",
			Kind:               kconfig.KindAntiLobotomy,
			Sink:               "kafka:charged",
			MinRatioVsBaseline: 0.5,
		},
	}
	baseRes := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "kafka:charged", Data: []byte(`{"order_id":"o-1"}`)}}},
			{Seq: 2, Outputs: []kavach.Output{{Sink: "kafka:charged", Data: []byte(`{"order_id":"o-2"}`)}}},
		},
	}
	baseOutputs := map[string]int{"kafka:charged": 2}

	// Emitting 0 outputs -> anti_lobotomy margin = 1.0 - 0.0 = 1.0, at_most_once = 0.
	dropped := &replay.Result{Status: replay.StatusOK, Steps: []replay.StepResult{{Seq: 1}}}
	if got := replay.ComputeMarginScore(dropped, baseRes, rules, baseOutputs); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("anti_lobotomy score = %v, want 1.0", got)
	}

	// Emitting 3 times for o-1 -> at_most_once = 3 - 1 = 2.0 (max over rules).
	duped := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{
				{Sink: "kafka:charged", Data: []byte(`{"order_id":"o-1"}`)},
				{Sink: "kafka:charged", Data: []byte(`{"order_id":"o-1"}`)},
				{Sink: "kafka:charged", Data: []byte(`{"order_id":"o-1"}`)},
			}},
		},
	}
	if got := replay.ComputeMarginScore(duped, baseRes, rules, baseOutputs); math.Abs(got-2.0) > 1e-9 {
		t.Fatalf("max over rules score = %v, want 2.0", got)
	}
}
