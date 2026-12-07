package replay_test

import (
	"encoding/json"
	"fmt"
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
