package replay_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestAnalyzeCausalityFindsCorruptingStepDeterministicallyAndCapsReplays(t *testing.T) {
	// 8-step trace:
	// Steps 1-2: healthy deposits
	// Step 3 (seq 5): corrupts internal balance/poison flag
	// Steps 4-7: healthy deposits
	// Step 8 (seq 15): withdrawal checks invariant/panics when state was corrupted at step 3
	t0 := int64(1_700_000_000_000_000_000)

	handler := func() kavach.Handler {
		corrupted := false
		balance := 0
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			_ = env.Now()
			var msg struct {
				Op      string `json:"op"`
				Account string `json:"account"`
				Amount  int    `json:"amount"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			switch msg.Op {
			case "deposit":
				balance += msg.Amount
			case "corrupt_adjust":
				if msg.Amount > 500 {
					corrupted = true
				}
				balance += msg.Amount
			case "withdraw":
				if corrupted {
					panic(fmt.Sprintf("corrupted ledger state on withdraw for %s (bal=%d)", msg.Account, balance))
				}
				balance -= msg.Amount
			}
			return nil
		})
	}

	var recs []journal.Record
	stepInputs := []string{
		`{"op":"deposit","account":"alice","amount":100}`,
		`{"op":"deposit","account":"alice","amount":100}`,
		`{"op":"corrupt_adjust","account":"alice","amount":9999}`,
		`{"op":"deposit","account":"alice","amount":50}`,
		`{"op":"deposit","account":"alice","amount":50}`,
		`{"op":"deposit","account":"alice","amount":50}`,
		`{"op":"deposit","account":"alice","amount":50}`,
		`{"op":"withdraw","account":"alice","amount":20}`,
	}
	var step3Seq uint64
	for i, data := range stepInputs {
		inSeq := uint64(1 + i*2)
		if i == 2 {
			step3Seq = inSeq
		}
		recs = append(recs,
			journal.Record{Seq: inSeq, Type: journal.TypeInput, Source: "q", Data: []byte(data)},
			journal.Record{Seq: inSeq + 1, Type: journal.TypeClock, UnixNanos: t0 + int64(i)*int64(time.Second)},
		)
	}
	recs = append(recs, journal.Record{
		Seq:     uint64(1 + len(stepInputs)*2),
		Type:    journal.TypeMarker,
		Kind:    journal.MarkerPanic,
		Message: "corrupted ledger state on withdraw for alice (bal=10399)",
	})
	j := hostJournal(nil, recs...)

	replayFn := func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}

	opts := replay.CausalityOptions{
		Points:   8,
		Branches: 16,
		Seed:     1,
	}
	r1, err := replay.AnalyzeCausality(j, replayFn, opts)
	if err != nil {
		t.Fatalf("AnalyzeCausality error: %v", err)
	}
	r2, err := replay.AnalyzeCausality(j, replayFn, opts)
	if err != nil {
		t.Fatalf("AnalyzeCausality second run error: %v", err)
	}

	// Deterministic across identical seeds.
	b1, _ := json.Marshal(r1)
	b2, _ := json.Marshal(r2)
	if string(b1) != string(b2) {
		t.Fatalf("non-deterministic causality result:\nrun1=%s\nrun2=%s", b1, b2)
	}

	// Replay budget cap holds: <= 2 * Points * Branches.
	if max := 2 * opts.Points * opts.Branches; r1.Replays > max {
		t.Fatalf("replays %d exceeds cap %d", r1.Replays, max)
	}

	// Whole trace (prefix N=8) has rate 1.0 by definition.
	last := r1.Points[len(r1.Points)-1]
	if last.Prefix != len(stepInputs) || last.Rate != 1.0 {
		t.Fatalf("final point = %+v, want Prefix=%d Rate=1.0", last, len(stepInputs))
	}

	// Causal jump points directly to step 3 (seq 5).
	if r1.Jump == nil {
		t.Fatalf("expected non-nil Jump, got nil (points=%+v)", r1.Points)
	}
	if r1.Jump.Seq != step3Seq || r1.Jump.Prefix != 3 {
		t.Fatalf("Jump = %+v, want Seq=%d Prefix=3 (points=%+v)", r1.Jump, step3Seq, r1.Points)
	}
	if r1.Jump.After <= r1.Jump.Before {
		t.Fatalf("expected positive jump rate increase, got %+v", r1.Jump)
	}
}

func TestAnalyzeCausalitySimpleEightStepsNoClock(t *testing.T) {
	// Even without clock or gateway reads, a step-3 state corruption + step-8 panic
	// should still pinpoint step 3.
	handler := func() kavach.Handler {
		corrupt := false
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op   string `json:"op"`
				User string `json:"user"`
				Amt  int    `json:"amt"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			switch msg.Op {
			case "corrupt":
				if msg.Amt > 100 {
					corrupt = true
				}
			case "withdraw":
				if corrupt {
					panic("corrupted on withdraw")
				}
			}
			return nil
		})
	}

	var recs []journal.Record
	inputs := []string{
		`{"op":"deposit","user":"a","amt":10}`,
		`{"op":"deposit","user":"a","amt":10}`,
		`{"op":"corrupt","user":"a","amt":500}`,
		`{"op":"deposit","user":"a","amt":10}`,
		`{"op":"deposit","user":"a","amt":10}`,
		`{"op":"deposit","user":"a","amt":10}`,
		`{"op":"deposit","user":"a","amt":10}`,
		`{"op":"withdraw","user":"a","amt":10}`,
	}
	for i, data := range inputs {
		recs = append(recs, journal.Record{Seq: uint64(i + 1), Type: journal.TypeInput, Source: "q", Data: []byte(data)})
	}
	recs = append(recs, journal.Record{Seq: 9, Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "corrupted on withdraw"})
	j := hostJournal(nil, recs...)

	res, err := replay.AnalyzeCausality(j, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.CausalityOptions{Points: 8, Branches: 16, Seed: 1})
	if err != nil {
		t.Fatalf("AnalyzeCausality: %v", err)
	}
	if res.Jump == nil || res.Jump.Seq != 3 {
		t.Fatalf("Jump = %+v, want Seq=3 (points=%+v)", res.Jump, res.Points)
	}
}

func TestAnalyzeCausalityPreservesPrefixVerbatimAndRespectsExcludeKinds(t *testing.T) {
	t0 := int64(1_700_000_000_000_000_000)
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			now := env.Now()
			var msg struct {
				Op string `json:"op"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if msg.Op == "check" && now.UnixNano() > t0+int64(time.Hour) {
				return nil
			}
			if msg.Op == "check" {
				panic("expired check")
			}
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Seq: 1, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop"}`)},
		journal.Record{Seq: 2, Type: journal.TypeClock, UnixNanos: t0},
		journal.Record{Seq: 3, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop"}`)},
		journal.Record{Seq: 4, Type: journal.TypeClock, UnixNanos: t0 + int64(time.Second)},
		journal.Record{Seq: 5, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"check"}`)},
		journal.Record{Seq: 6, Type: journal.TypeClock, UnixNanos: t0 + 2*int64(time.Second)},
		journal.Record{Seq: 7, Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "expired check"},
	)

	// Verify prefix 2 keeps steps 0 and 1 (Seq 1..4) verbatim in every replay,
	// and ExcludeKinds: ["clock", "field"] prevents clock shifts and field mutations.
	var seenClocksStep1, seenClocksStep2 []int64
	var seenInputsStep1, seenInputsStep2 []string
	var seenVariantKinds []string

	wrappedReplay := func(vj *journal.Journal) (*replay.Result, error) {
		if vj.Header.Meta.Variant != nil {
			seenVariantKinds = append(seenVariantKinds, vj.Header.Meta.Variant.Kind)
			if vj.Header.Meta.Variant.Kind == replay.KindClock || vj.Header.Meta.Variant.Kind == replay.KindField {
				t.Errorf("unexpected excluded kind %q", vj.Header.Meta.Variant.Kind)
			}
			var inputs []journal.Record
			var clocks []journal.Record
			for _, r := range vj.Records {
				if r.Type == journal.TypeInput {
					inputs = append(inputs, r)
				} else if r.Type == journal.TypeClock {
					clocks = append(clocks, r)
				}
			}
			// On prefix=2 calls, first 2 inputs and clocks must stay verbatim.
			if len(inputs) >= 2 && string(inputs[0].Data) == `{"op":"noop"}` && string(inputs[1].Data) == `{"op":"noop"}` {
				if len(clocks) >= 2 {
					seenClocksStep1 = append(seenClocksStep1, clocks[0].UnixNanos)
					seenClocksStep2 = append(seenClocksStep2, clocks[1].UnixNanos)
				}
				seenInputsStep1 = append(seenInputsStep1, string(inputs[0].Data))
				seenInputsStep2 = append(seenInputsStep2, string(inputs[1].Data))
			}
		}
		return replay.Run(vj, handler)
	}

	res, err := replay.AnalyzeCausality(j, wrappedReplay, replay.CausalityOptions{
		Points:       4,
		Branches:     8,
		Seed:         2,
		ExcludeKinds: []string{replay.KindClock, replay.KindField},
	})
	if err != nil {
		t.Fatalf("AnalyzeCausality: %v", err)
	}
	if res.Replays > 2*4*8 {
		t.Fatalf("replays %d > cap %d", res.Replays, 2*4*8)
	}
	if len(seenVariantKinds) == 0 {
		t.Fatalf("expected variant replays")
	}
	for _, clk := range seenClocksStep1 {
		if clk != t0 {
			t.Fatalf("step 1 clock mutated: got %d, want %d", clk, t0)
		}
	}
	if len(seenClocksStep2) == 0 || len(seenInputsStep1) == 0 || len(seenInputsStep2) == 0 {
		t.Fatalf("expected prefix steps recorded")
	}
}

func TestAnalyzeCausalityNondeterminismDiscardedAndLongTraceCap(t *testing.T) {
	// 20-step trace where step 7 sets poison and step 20 panics, plus a custom
	// ReplayFunc that returns StatusNondeterministic on prefix 0 branches with an
	// odd variant ID to verify Discarded accounting and exclusion from Rate.
	handler := func() kavach.Handler {
		poison := false
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op  string `json:"op"`
				Val int    `json:"val"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			switch msg.Op {
			case "poison":
				if msg.Val > 50 {
					poison = true
				}
			case "boom":
				if poison {
					panic("boom after poison")
				}
			}
			return nil
		})
	}

	var recs []journal.Record
	for i := 0; i < 20; i++ {
		payload := fmt.Sprintf(`{"op":"noop","val":%d}`, i+1)
		if i == 6 {
			payload = `{"op":"poison","val":999}`
		} else if i == 19 {
			payload = `{"op":"boom","val":1}`
		}
		recs = append(recs, journal.Record{Seq: uint64(i + 1), Type: journal.TypeInput, Source: "q", Data: []byte(payload)})
	}
	recs = append(recs, journal.Record{Seq: 21, Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "boom after poison"})
	j := hostJournal(nil, recs...)

	// 1. Verify replay cap and bisection on 20-step trace with small Points=4, Branches=6.
	res, err := replay.AnalyzeCausality(j, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.CausalityOptions{Points: 4, Branches: 6, Seed: 1})
	if err != nil {
		t.Fatalf("AnalyzeCausality(20 steps): %v", err)
	}
	if capLimit := 2 * 4 * 6; res.Replays > capLimit {
		t.Fatalf("replays %d exceeds cap %d", res.Replays, capLimit)
	}
	if res.Jump == nil {
		t.Fatalf("expected non-nil Jump on 20-step trace, points=%+v", res.Points)
	}

	// 2. Verify nondeterministic results count as Discarded and are excluded from Rate.
	ndReplay := func(vj *journal.Journal) (*replay.Result, error) {
		if vj.Header.Meta.Variant != nil && vj.Header.Meta.Variant.ID%2 == 1 {
			return &replay.Result{Status: replay.StatusNondeterministic, Detail: "nd"}, nil
		}
		return replay.Run(vj, handler)
	}
	ndRes, err := replay.AnalyzeCausality(j, ndReplay, replay.CausalityOptions{Points: 3, Branches: 6, Seed: 1})
	if err != nil {
		t.Fatalf("AnalyzeCausality(nd): %v", err)
	}
	p0 := ndRes.Points[0]
	if p0.Prefix != 0 || p0.Runs != 6 || p0.Discarded != 3 {
		t.Fatalf("prefix 0 point = %+v, want Runs=6 Discarded=3", p0)
	}
	wantRate := float64(p0.Failures) / float64(p0.Runs-p0.Discarded)
	if p0.Rate != wantRate {
		t.Fatalf("prefix 0 Rate = %v, want %v (Failures=%d Runs=%d Discarded=%d)", p0.Rate, wantRate, p0.Failures, p0.Runs, p0.Discarded)
	}
}

func TestAnalyzeCausalityErrorWhenInitialReplayPassesAndInvariantsSupport(t *testing.T) {
	okHandler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			env.Emit("ledger", []byte(`{"balance":100}`))
			return nil
		})
	}
	jOk := hostJournal(nil,
		journal.Record{Seq: 1, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"ok"}`)},
		journal.Record{Seq: 2, Type: journal.TypeOutput, Sink: "ledger", Data: []byte(`{"balance":100}`)},
	)
	if _, err := replay.AnalyzeCausality(jOk, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, okHandler)
	}, replay.CausalityOptions{}); err == nil {
		t.Fatal("expected error when initial replay passes, got nil")
	}

	// Declarative invariant failure works with AnalyzeCausality.
	invHandler := func() kavach.Handler {
		bad := false
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op  string `json:"op"`
				Amt int    `json:"amt"`
			}
			_ = json.Unmarshal(in.Data, &msg)
			switch msg.Op {
			case "corrupt":
				if msg.Amt > 50 {
					bad = true
				}
				env.Emit("ledger", []byte(`{"balance":100}`))
			case "settle":
				bal := 100
				if bad {
					bal = -10
				}
				env.Emit("ledger", []byte(fmt.Sprintf(`{"balance":%d}`, bal)))
			default:
				env.Emit("ledger", []byte(`{"balance":100}`))
			}
			return nil
		})
	}
	rules := []kconfig.InvariantRule{
		{Name: "bal_non_neg", Kind: kconfig.KindNonNegative, Sink: "ledger", Field: "$.balance"},
	}
	jInv := hostJournal(nil,
		journal.Record{Seq: 1, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop","amt":10}`)},
		journal.Record{Seq: 2, Type: journal.TypeOutput, Sink: "ledger", Data: []byte(`{"balance":100}`)},
		journal.Record{Seq: 3, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"corrupt","amt":500}`)},
		journal.Record{Seq: 4, Type: journal.TypeOutput, Sink: "ledger", Data: []byte(`{"balance":100}`)},
		journal.Record{Seq: 5, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop","amt":10}`)},
		journal.Record{Seq: 6, Type: journal.TypeOutput, Sink: "ledger", Data: []byte(`{"balance":100}`)},
		journal.Record{Seq: 7, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"settle","amt":10}`)},
		journal.Record{Seq: 8, Type: journal.TypeOutput, Sink: "ledger", Data: []byte(`{"balance":-10}`)},
	)
	invRes, err := replay.AnalyzeCausality(jInv, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, invHandler)
	}, replay.CausalityOptions{Points: 5, Branches: 16, Seed: 1, Invariants: rules})
	if err != nil {
		t.Fatalf("AnalyzeCausality(invariant): %v", err)
	}
	if invRes.Jump == nil || invRes.Jump.Seq != 3 {
		t.Fatalf("invariant Jump = %+v, want Seq=3 (points=%+v)", invRes.Jump, invRes.Points)
	}
	if !reflect.DeepEqual(invRes.Points[len(invRes.Points)-1].Rate, 1.0) {
		t.Fatalf("last point rate = %v, want 1.0", invRes.Points[len(invRes.Points)-1].Rate)
	}
}

func TestAnalyzeCausalityGatewayFaultSchrodingerAndExclude(t *testing.T) {
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op string `json:"op"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			switch msg.Op {
			case "db":
				_, _ = env.Query("pg:orders", []byte(`INSERT INTO orders (id) VALUES ('o1')`))
			case "pay":
				_, _ = env.Query("http:billing", []byte("POST /charge"))
			case "boom":
				panic("terminal boom")
			}
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Seq: 1, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"db"}`)},
		journal.Record{Seq: 2, Type: journal.TypeGateway, Gateway: "pg:orders", Request: []byte(`INSERT INTO orders (id) VALUES ('o1')`), Response: []byte(`[{"ok":1}]`)},
		journal.Record{Seq: 3, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"pay"}`)},
		journal.Record{Seq: 4, Type: journal.TypeGateway, Gateway: "http:billing", Request: []byte("POST /charge"), Response: []byte(`{"ok":true}`)},
		journal.Record{Seq: 5, Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"boom"}`)},
		journal.Record{Seq: 6, Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "terminal boom"},
	)

	seenKinds := map[string]int{}
	wrapped := func(vj *journal.Journal) (*replay.Result, error) {
		if vj.Header.Meta.Variant != nil {
			seenKinds[vj.Header.Meta.Variant.Kind]++
		}
		return replay.Run(vj, handler)
	}

	res, err := replay.AnalyzeCausality(j, wrapped, replay.CausalityOptions{
		Points:   4,
		Branches: 24,
		Seed:     1,
	})
	if err != nil {
		t.Fatalf("AnalyzeCausality(gw+schrodinger): %v", err)
	}
	if res.Replays > 2*4*24 {
		t.Fatalf("replays %d > cap %d", res.Replays, 2*4*24)
	}
	if seenKinds[replay.KindGatewayFault] == 0 {
		t.Errorf("expected %s continuations to be exercised, got kinds=%v", replay.KindGatewayFault, seenKinds)
	}
	if seenKinds[replay.KindSchrodingerFault] == 0 {
		t.Errorf("expected %s continuations to be exercised, got kinds=%v", replay.KindSchrodingerFault, seenKinds)
	}

	// Excluding gateway_fault and schrodinger ensures neither is emitted.
	seenExcl := map[string]int{}
	wrappedExcl := func(vj *journal.Journal) (*replay.Result, error) {
		if vj.Header.Meta.Variant != nil {
			k := vj.Header.Meta.Variant.Kind
			seenExcl[k]++
			if k == replay.KindGatewayFault || k == replay.KindSchrodingerFault {
				t.Errorf("unexpected excluded kind %q", k)
			}
		}
		return replay.Run(vj, handler)
	}
	if _, err := replay.AnalyzeCausality(j, wrappedExcl, replay.CausalityOptions{
		Points:       4,
		Branches:     16,
		Seed:         1,
		ExcludeKinds: []string{replay.KindGatewayFault, replay.KindSchrodingerFault},
	}); err != nil {
		t.Fatalf("AnalyzeCausality(excluded): %v", err)
	}
	if len(seenExcl) == 0 {
		t.Fatalf("expected non-excluded variants to still run")
	}
}

func TestShrinkWithCausalityComputesOnShrunkJournal(t *testing.T) {
	handler := func() kavach.Handler {
		armed := false
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Cmd string `json:"cmd"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			switch msg.Cmd {
			case "arm":
				armed = true
			case "boom":
				if armed {
					panic("armed boom")
				}
			}
			return nil
		})
	}

	var recs []journal.Record
	for i := 0; i < 8; i++ {
		data := fmt.Sprintf(`{"cmd":"noop","i":%d}`, i)
		if i == 2 {
			data = `{"cmd":"arm"}`
		} else if i == 6 {
			data = `{"cmd":"boom"}`
		}
		recs = append(recs, journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(data)})
	}
	recs = append(recs, journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "armed boom"})
	j := hostJournal(nil, recs...)

	replayFn := func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}

	// Default behavior leaves Causality nil.
	srPlain, err := replay.ShrinkWith(j, replayFn, replay.ShrinkOptions{})
	if err != nil {
		t.Fatalf("ShrinkWith(plain): %v", err)
	}
	if srPlain.Causality != nil {
		t.Fatalf("expected nil Causality when disabled, got %+v", srPlain.Causality)
	}

	// With Causality: true, Causality runs on the shrunk 2-step journal.
	sr, err := replay.ShrinkWith(j, replayFn, replay.ShrinkOptions{
		Causality: true,
		CausalityOptions: replay.CausalityOptions{
			Points:   4,
			Branches: 8,
			Seed:     1,
		},
	})
	if err != nil {
		t.Fatalf("ShrinkWith(causality): %v", err)
	}
	if sr.ShrunkSteps != 2 {
		t.Fatalf("ShrunkSteps = %d, want 2", sr.ShrunkSteps)
	}
	if sr.Causality == nil {
		t.Fatalf("expected non-nil Causality")
	}
	lastPt := sr.Causality.Points[len(sr.Causality.Points)-1]
	if lastPt.Prefix != 2 || lastPt.Rate != 1.0 {
		t.Fatalf("Causality final point = %+v, want Prefix=2 Rate=1.0 (run on shrunk journal)", lastPt)
	}
	if sr.Causality.Jump == nil || sr.Causality.Jump.Prefix != 1 {
		t.Fatalf("Causality Jump = %+v, want Prefix=1 (arm step of 2-step shrunk trace)", sr.Causality.Jump)
	}
}
