package replay_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type climbWallet struct {
	balances map[string]int64
}

func newClimbWallet() func() kavach.Handler {
	return func() kavach.Handler {
		w := &climbWallet{balances: map[string]int64{"alice": 100}}
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op      string `json:"op"`
				Account string `json:"account"`
				Amount  int64  `json:"amount"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if msg.Op != "withdraw" {
				return nil
			}
			// Per-request cap (80) prevents any single 1-hop field mutation from
			// overdrawing the 100 initial balance, while base amount 30 survives a
			// 1-hop redelivery (100 - 30 - 30 = 40 >= 0). Only a 2-hop compound
			// mutation (field 30->60 + duplicate) overdraws (-20).
			if msg.Amount <= 0 || msg.Amount > 80 {
				return nil
			}
			if _, ok := w.balances[msg.Account]; !ok {
				return nil
			}
			w.balances[msg.Account] -= msg.Amount
			b, _ := json.Marshal(struct {
				Account string `json:"account"`
				Balance int64  `json:"balance"`
				Op      string `json:"op"`
			}{
				Account: msg.Account,
				Balance: w.balances[msg.Account],
				Op:      msg.Op,
			})
			env.Emit("wallet.entries", b)
			return nil
		})
	}
}

func climbWalletJournal() *journal.Journal {
	return hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"withdraw","account":"alice","amount":30}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "wallet.entries", Data: []byte(`{"account":"alice","balance":70,"op":"withdraw"}`)},
	)
}

func climbWalletRules() []kconfig.InvariantRule {
	return []kconfig.InvariantRule{
		{
			Name:  "wallet_non_negative",
			Kind:  kconfig.KindNonNegative,
			Sink:  "wallet.entries",
			Field: "$.balance",
		},
	}
}

func TestExploreClimbFindsTwoHopCompoundBugMissedWithoutClimb(t *testing.T) {
	j := climbWalletJournal()
	rules := climbWalletRules()
	h := newClimbWallet()

	// Phase 1 only (Climb: false) must miss the 2-hop compound bug across a generous budget.
	repFlat, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
		Budget:     64,
		Seed:       1,
		Invariants: rules,
		Parallel:   4,
	})
	if err != nil {
		t.Fatalf("Explore flat: %v", err)
	}
	if !repFlat.Passed || repFlat.NewFindings != 0 {
		t.Fatalf("expected flat Phase 1 to miss 2-hop bug, got passed=%v findings=%+v", repFlat.Passed, repFlat.Findings)
	}
	if repFlat.Climb != nil {
		t.Fatalf("expected Climb stats nil when Climb=false, got %+v", repFlat.Climb)
	}

	// Phase 2 (Climb: true) discovers the 2-hop bug under novelty, margin, and fifo!
	for _, tc := range []struct {
		name   string
		target string
		pool   string
	}{
		{"novelty_heap", replay.TargetNovelty, replay.PoolHeap},
		{"margin_heap", replay.TargetMargin, replay.PoolHeap},
		{"novelty_fifo", replay.TargetNovelty, replay.PoolFifo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
				Budget:      64,
				Climb:       true,
				ClimbBudget: 128,
				Target:      tc.target,
				Pool:        tc.pool,
				MaxHops:     3,
				Seed:        1,
				Invariants:  rules,
				Parallel:    4,
			})
			if err != nil {
				t.Fatalf("Explore climb (%s): %v", tc.name, err)
			}
			if rep.Passed || rep.NewFindings == 0 {
				t.Fatalf("expected climb (%s) to find 2-hop bug, got passed=%v climb=%+v findings=%+v",
					tc.name, rep.Passed, rep.Climb, rep.Findings)
			}
			if rep.Climb == nil || rep.Climb.Target != tc.target || rep.Climb.Schedules == 0 || rep.Climb.MaxHopsReached < 2 {
				t.Fatalf("unexpected Climb stats: %+v", rep.Climb)
			}
			foundTwoHop := false
			for _, f := range rep.Findings {
				if f.Kind == replay.KindClimb && f.Hops >= 2 && strings.Contains(f.Mutation, " + ") {
					foundTwoHop = true
				}
			}
			if !foundTwoHop {
				t.Fatalf("expected finding with kind=%q, hops>=2, and chained ' + ' mutation; got %+v", replay.KindClimb, rep.Findings)
			}
		})
	}
}

func TestExploreClimbDeterminism(t *testing.T) {
	j := climbWalletJournal()
	rules := climbWalletRules()
	h := newClimbWallet()

	for _, target := range []string{replay.TargetNovelty, replay.TargetMargin, replay.TargetAmplification} {
		t.Run(target, func(t *testing.T) {
			opts := replay.ExploreOptions{
				Budget:      32,
				Climb:       true,
				ClimbBudget: 48,
				Target:      target,
				Pool:        replay.PoolHeap,
				Seed:        7,
				Invariants:  rules,
				Parallel:    4,
				NoShrink:    true,
			}
			r1, err := replay.Explore([]*journal.Journal{j}, h, opts)
			if err != nil {
				t.Fatalf("Explore 1: %v", err)
			}
			r2, err := replay.Explore([]*journal.Journal{j}, h, opts)
			if err != nil {
				t.Fatalf("Explore 2: %v", err)
			}
			b1, err := json.Marshal(r1)
			if err != nil {
				t.Fatal(err)
			}
			b2, err := json.Marshal(r2)
			if err != nil {
				t.Fatal(err)
			}
			if string(b1) != string(b2) {
				t.Fatalf("non-deterministic %s JSON:\nrun1=%s\nrun2=%s", target, b1, b2)
			}
		})
	}
}

func TestExploreWorkAmplificationFinding(t *testing.T) {
	// Baseline emits 1 output. On gateway fault + retry, handler retries and
	// loops 4 extra emits on kafka:fanout (5x amplification > max 2.5x).
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			_, err := env.Query("pg:insert", []byte("INSERT INTO jobs"))
			if err != nil {
				for i := 0; i < 4; i++ {
					env.Emit("kafka:fanout", []byte(fmt.Sprintf(`{"retry_idx":%d}`, i)))
				}
				return err
			}
			env.Emit("kafka:fanout", []byte(`{"ok":true}`))
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"job":"j1"}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:insert", Request: []byte("INSERT INTO jobs"), Response: []byte(`[{"ok":1}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:fanout", Data: []byte(`{"ok":true}`)},
	)

	rep, err := replay.Explore([]*journal.Journal{j}, handler, replay.ExploreOptions{
		Budget:           24,
		Seed:             1,
		MaxAmplification: 2.5,
		ExcludeKinds:     []string{replay.KindField, replay.KindPair, replay.KindClock, replay.KindDrop, replay.KindMove},
	})
	if err != nil {
		t.Fatalf("Explore amplification: %v", err)
	}
	if rep.Passed {
		t.Fatalf("expected work_amplification failure, got passed=true")
	}
	foundAmp := false
	for _, f := range rep.Findings {
		if f.Kind == replay.KindWorkAmplification && f.Signature == "work_amplification: kafka:fanout" {
			foundAmp = true
		}
	}
	if !foundAmp {
		t.Fatalf("expected work_amplification finding for kafka:fanout, got %+v", rep.Findings)
	}
}

func TestExploreIntegratedCausalityOnNewFinding(t *testing.T) {
	// Step 1 arms a corrupt state flag; step 2 is benign; step 3 panics when armed.
	handler := func() kavach.Handler {
		armed := false
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op string `json:"op"`
			}
			_ = json.Unmarshal(in.Data, &msg)
			switch msg.Op {
			case "arm":
				armed = true
			case "trigger":
				if armed {
					panic("armed failure")
				}
			}
			env.Emit("out", []byte(`{"ok":true}`))
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"arm"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "out", Data: []byte(`{"ok":true}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "out", Data: []byte(`{"ok":true}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"trigger"}`)},
		journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerPanic, Message: "armed failure"},
	)

	rep, err := replay.Explore([]*journal.Journal{j}, handler, replay.ExploreOptions{
		Budget:           4,
		Seed:             1,
		NoShrink:         true,
		Causality:        true,
		CausalityOptions: replay.CausalityOptions{Points: 4, Branches: 8, Seed: 1},
	})
	if err != nil {
		t.Fatalf("Explore with Causality: %v", err)
	}
	if rep.Passed || len(rep.Findings) == 0 {
		t.Fatalf("expected finding, got %+v", rep)
	}
	f := rep.Findings[0]
	if f.Causality == nil || f.Causality.Jump == nil {
		t.Fatalf("expected Causality.Jump populated on new finding, got %+v", f.Causality)
	}
	if f.Causality.Jump.Seq != 1 {
		t.Fatalf("expected causal jump at step seq 1 (arm), got %+v", f.Causality.Jump)
	}
}

func TestExploreIntegratedMetamorphicViolationAndInconclusive(t *testing.T) {
	// Buggy batch handler: deduplicates across the whole batch instead of per-record,
	// so batched execution emits 1 output while split single-record steps emit 2.
	batchHandler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if strings.HasPrefix(in.Source, "kafka-batch:") {
				var recs []struct {
					ValueB64 string `json:"value_b64"`
				}
				_ = json.Unmarshal(in.Data, &recs)
				if len(recs) > 0 {
					raw, _ := base64.StdEncoding.DecodeString(recs[0].ValueB64)
					env.Emit("kafka:events_enriched", raw)
				}
				return nil
			}
			env.Emit("kafka:events_enriched", in.Data)
			return nil
		})
	}

	b1 := base64.StdEncoding.EncodeToString([]byte(`{"id":"1"}`))
	b2 := base64.StdEncoding.EncodeToString([]byte(`{"id":"2"}`))
	batchPayload, _ := json.Marshal([]map[string]any{
		{"offset": 0, "value_b64": b1},
		{"offset": 1, "value_b64": b2},
	})
	jBatch := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka-batch:events", Position: "0:0-1", Data: batchPayload},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
	)

	rulesViol := []kconfig.InvariantRule{
		{
			Name:   "events_batch_eq",
			Kind:   kconfig.KindBatchFramingEquivalence,
			Source: "kafka:events",
			Sinks:  []string{"kafka:events_enriched"},
		},
	}
	repViol, err := replay.Explore([]*journal.Journal{jBatch}, batchHandler, replay.ExploreOptions{
		Budget:       4,
		Seed:         1,
		ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindDrop, replay.KindDuplicate, replay.KindMove, replay.KindField, replay.KindPair, replay.KindClock, replay.KindGatewayFault},
		Invariants:   rulesViol,
	})
	if err != nil {
		t.Fatalf("Explore metamorphic violation: %v", err)
	}
	if repViol.Passed || repViol.NewFindings == 0 {
		t.Fatalf("expected metamorphic violation failure, got %+v", repViol)
	}
	foundMeta := false
	for _, f := range repViol.Findings {
		if f.Kind == "metamorphic" && strings.HasPrefix(f.Signature, "metamorphic(events_batch_eq): ") {
			foundMeta = true
		}
	}
	if !foundMeta {
		t.Fatalf("expected kind=metamorphic finding with metamorphic(rule) signature, got %+v", repViol.Findings)
	}

	// Non-retrying handler under fault_absorption_equivalence produces inconclusive -> Informational, Passed=true.
	noRetryHandler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if _, err := env.Query("redis:get", []byte("GET k")); err != nil {
				return errors.New("no retry")
			}
			env.Emit("out", []byte(`{"ok":true}`))
			return nil
		})
	}
	jGW := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"k":"1"}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte("GET k"), Response: []byte("v")},
		journal.Record{Type: journal.TypeOutput, Sink: "out", Data: []byte(`{"ok":true}`)},
	)
	repInc, err := replay.Explore([]*journal.Journal{jGW}, noRetryHandler, replay.ExploreOptions{
		Budget:       4,
		Seed:         1,
		ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindDrop, replay.KindDuplicate, replay.KindMove, replay.KindField, replay.KindPair, replay.KindClock, replay.KindGatewayFault},
		Invariants: []kconfig.InvariantRule{
			{
				Name:  "absorb_faults",
				Kind:  kconfig.KindFaultAbsorptionEquivalence,
				Sinks: []string{"out"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Explore metamorphic inconclusive: %v", err)
	}
	if !repInc.Passed || len(repInc.Findings) != 0 {
		t.Fatalf("expected inconclusive not to fail explore, got passed=%v findings=%+v", repInc.Passed, repInc.Findings)
	}
	if len(repInc.Informational) == 0 || repInc.Informational[0].Code != replay.MetamorphicCodeFaultNotAbsorbed {
		t.Fatalf("expected %s in Informational, got %+v", replay.MetamorphicCodeFaultNotAbsorbed, repInc.Informational)
	}
	for _, w := range repInc.Warnings {
		if w.Code == replay.WarningUnexercisedRules {
			t.Fatalf("unexpected unexercised_rules warning on exercised metamorphic rule: %+v", repInc.Warnings)
		}
	}
}

func TestExploreIntegratedCoverageClimbAndReport(t *testing.T) {
	work := t.TempDir()
	binPath := filepath.Join(work, "ledger-cov")
	cmd := exec.Command("go", "build", "-cover", "-o", binPath, "../examples/ledger/sdk")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build -cover ledger: %v\n%s", err, out)
	}
	j, err := journal.ReadFile("../examples/ledger/testdata/null-amount.kavach")
	if err != nil {
		t.Fatal(err)
	}
	coverDir := filepath.Join(work, "cov")
	col, err := replay.NewCoverageCollector(replay.CoverageModeGo, coverDir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := replay.ExploreWith([]*journal.Journal{j}, col.ReplayFunc(binPath, replay.Options{}), replay.ExploreOptions{
		Budget:      16,
		Climb:       true,
		ClimbBudget: 4,
		Target:      replay.TargetNovelty,
		Seed:        1,
		NoShrink:    true,
		Parallel:    2,
		Coverage:    col,
	})
	if err != nil {
		t.Fatalf("ExploreWith coverage: %v", err)
	}
	if rep.Coverage == nil || rep.Coverage.BlocksCovered == 0 || rep.Coverage.BlocksTotal == 0 {
		t.Fatalf("expected populated Coverage summary, got %+v", rep.Coverage)
	}
	if len(rep.UncoveredHandlers) == 0 {
		t.Fatalf("expected UncoveredHandlers populated, got %+v", rep.UncoveredHandlers)
	}
	if rep.Climb == nil || rep.Climb.BestScore == 0 {
		t.Fatalf("expected Climb stats with BestScore > 0 from coverage/effect novelty, got %+v", rep.Climb)
	}
}
