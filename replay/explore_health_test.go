package replay_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestExploreHealthLowEffectDiversityAndUnexercisedRules(t *testing.T) {
	// Handler ignores input fields and always executes the exact same effect
	// timeline as baseline across field/pair/clock schedules -> low_effect_diversity.
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			_, _ = env.Query("pg:insert", []byte(`INSERT INTO audit (ok) VALUES (1)`))
			env.Emit("audit.log", []byte(`{"status":"ok"}`))
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"a":10,"b":"hello","c":true,"d":42}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:insert", Request: []byte(`INSERT INTO audit (ok) VALUES (1)`), Response: []byte(`[{"ok":1}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "audit.log", Data: []byte(`{"status":"ok"}`)},
	)

	rules := []kconfig.InvariantRule{
		{
			Name:  "unused_balance_rule",
			Kind:  kconfig.KindNonNegative,
			Sink:  "never.seen.sink",
			Field: "$.balance",
		},
	}

	rep, err := replay.Explore([]*journal.Journal{j}, handler, replay.ExploreOptions{
		Budget:       32,
		Seed:         1,
		ExcludeKinds: []string{replay.KindDuplicate, replay.KindGatewayFault, replay.KindClock},
		Invariants:   rules,
	})
	if err != nil {
		t.Fatalf("Explore: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected Passed=true even when health warnings fire, got passed=false findings=%+v", rep.Findings)
	}
	if rep.SchedulesRun < 20 {
		t.Fatalf("expected SchedulesRun >= 20, got %d", rep.SchedulesRun)
	}

	var sawLowDiv, sawUnexercised, sawEarly bool
	for _, w := range rep.Warnings {
		switch w.Code {
		case replay.WarningLowEffectDiversity:
			sawLowDiv = true
		case replay.WarningEarlyValidationDiscard:
			sawEarly = true
		case replay.WarningUnexercisedRules:
			sawUnexercised = true
			if !strings.Contains(w.Message, "unused_balance_rule") {
				t.Fatalf("unexercised_rules warning missing rule name: %+v", w)
			}
		}
	}
	if !sawLowDiv {
		t.Fatalf("expected %s warning, got warnings=%+v", replay.WarningLowEffectDiversity, rep.Warnings)
	}
	if sawEarly {
		t.Fatalf("did not expect %s when mutating gateway ran on every field schedule: %+v", replay.WarningEarlyValidationDiscard, rep.Warnings)
	}
	if !sawUnexercised {
		t.Fatalf("expected %s warning, got warnings=%+v", replay.WarningUnexercisedRules, rep.Warnings)
	}
}

func TestExploreHealthEarlyValidationDiscard(t *testing.T) {
	// Handler validates input strictly and discards mutated fields before calling
	// the mutating pg:insert gateway (even if it still calls read-only redis:get).
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Amount int    `json:"amount"`
				Code   string `json:"code"`
				Tag    string `json:"tag"`
				Note   string `json:"note"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return nil
			}
			_, _ = env.Query("redis:get", []byte("GET config"))
			if msg.Amount != 100 || msg.Code != "valid" || msg.Tag != "prod" || msg.Note != "keep" {
				// Early validation discard: zero mutating gateway calls.
				return nil
			}
			_, _ = env.Query("pg:insert", []byte(`INSERT INTO orders (amount) VALUES (100)`))
			env.Emit("orders.created", []byte(`{"amount":100}`))
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"amount":100,"code":"valid","tag":"prod","note":"keep"}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte("GET config"), Response: []byte("1")},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:insert", Request: []byte(`INSERT INTO orders (amount) VALUES (100)`), Response: []byte(`[{"ok":1}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "orders.created", Data: []byte(`{"amount":100}`)},
	)

	rep, err := replay.Explore([]*journal.Journal{j}, handler, replay.ExploreOptions{
		Budget:       32,
		Seed:         1,
		ExcludeKinds: []string{replay.KindDuplicate, replay.KindGatewayFault, replay.KindClock},
	})
	if err != nil {
		t.Fatalf("Explore: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected Passed=true, got findings=%+v", rep.Findings)
	}

	sawEarlyDiscard := false
	for _, w := range rep.Warnings {
		if w.Code == replay.WarningEarlyValidationDiscard {
			sawEarlyDiscard = true
		}
	}
	if !sawEarlyDiscard {
		t.Fatalf("expected %s warning, got warnings=%+v", replay.WarningEarlyValidationDiscard, rep.Warnings)
	}
}

func TestExploreHealthNoFalseWarningsOnDiverseRun(t *testing.T) {
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Amount int `json:"amount"`
			}
			_ = json.Unmarshal(in.Data, &msg)
			_, _ = env.Query("pg:insert", []byte(`INSERT INTO orders`))
			b, _ := json.Marshal(map[string]int{"amount": msg.Amount})
			env.Emit("orders.created", b)
			return nil
		})
	}
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"amount":50}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:insert", Request: []byte(`INSERT INTO orders`), Response: []byte(`[{"ok":1}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "orders.created", Data: []byte(`{"amount":50}`)},
	)
	rules := []kconfig.InvariantRule{
		{
			Name: "amt_positive_exercised",
			Kind: kconfig.KindAtMostOnceEmit,
			Sink: "orders.created",
			Key:  "$.amount",
		},
	}

	rep, err := replay.Explore([]*journal.Journal{j}, handler, replay.ExploreOptions{
		Budget:       24,
		Seed:         1,
		ExcludeKinds: []string{replay.KindDuplicate, replay.KindGatewayFault},
		Invariants:   rules,
	})
	if err != nil {
		t.Fatalf("Explore: %v", err)
	}
	for _, w := range rep.Warnings {
		switch w.Code {
		case replay.WarningLowEffectDiversity, replay.WarningEarlyValidationDiscard, replay.WarningUnexercisedRules:
			t.Fatalf("unexpected health warning on diverse run: %+v", w)
		}
	}
}
