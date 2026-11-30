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

func TestInvariantStatsInRunWithAndApplyPostHoc(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "ledger:bal", Data: []byte(`{"id":"1","balance":100}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"id":"2"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "ledger:bal", Data: []byte(`{"id":"2","balance":50}`)},
	)
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if strings.Contains(string(in.Data), `"1"`) {
				env.Emit("ledger:bal", []byte(`{"id":"1","balance":100}`))
			} else {
				env.Emit("ledger:bal", []byte(`{"id":"2","balance":50}`))
			}
			return nil
		})
	}
	rules := []kconfig.InvariantRule{
		{
			Name:  "bal_non_neg",
			Kind:  kconfig.KindNonNegative,
			Sink:  "ledger:bal",
			Field: "$.balance",
		},
		{
			Name:  "typo_vacuous",
			Kind:  kconfig.KindNonNegative,
			Sink:  "ledger:bal",
			Field: "$.balnce_typo",
		},
		{
			Name:  "saw_high_balance",
			Kind:  kconfig.KindSometimes,
			Sink:  "ledger:bal",
			Match: "$.balance >= 100",
		},
		{
			Name:  "never_seen_negative_event",
			Kind:  kconfig.KindSometimes,
			Sink:  "ledger:bal",
			Match: `$.kind == "chargeback"`,
		},
	}

	// 1. Populated directly during RunWith.
	res, err := replay.RunWith(j, handler, replay.Options{Invariants: rules})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != replay.StatusOK {
		t.Fatalf("got %s (%s), want ok", res, res.Detail)
	}
	assertStat := func(stats []replay.InvariantStat, name, wantStatus string, wantCases int) {
		t.Helper()
		for _, s := range stats {
			if s.Name == name {
				if s.Status != wantStatus || s.Cases != wantCases {
					t.Fatalf("stat %s = %+v, want status=%q cases=%d", name, s, wantStatus, wantCases)
				}
				return
			}
		}
		t.Fatalf("missing InvariantStat for %q in %+v", name, stats)
	}
	assertStat(res.InvariantStats, "bal_non_neg", replay.InvariantStatusHolds, 2)
	assertStat(res.InvariantStats, "typo_vacuous", replay.InvariantStatusVacuous, 0)
	assertStat(res.InvariantStats, "saw_high_balance", replay.InvariantStatusHolds, 1)
	assertStat(res.InvariantStats, "never_seen_negative_event", replay.InvariantStatusNotExercised, 0)

	// Verify JSON serialization includes invariant_stats.
	rawJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawJSON), `"invariant_stats"`) {
		t.Fatalf("expected invariant_stats in JSON: %s", rawJSON)
	}

	// 2. Populated post-hoc via EvalInvariants (applyDeclarativeInvariants).
	plainRes, err := replay.Run(j, handler)
	if err != nil {
		t.Fatal(err)
	}
	if len(plainRes.InvariantStats) != 0 {
		t.Fatalf("expected empty InvariantStats without rules, got %+v", plainRes.InvariantStats)
	}
	replay.EvalInvariants(plainRes, rules, nil)
	assertStat(plainRes.InvariantStats, "bal_non_neg", replay.InvariantStatusHolds, 2)
	assertStat(plainRes.InvariantStats, "typo_vacuous", replay.InvariantStatusVacuous, 0)
	assertStat(plainRes.InvariantStats, "saw_high_balance", replay.InvariantStatusHolds, 1)
	assertStat(plainRes.InvariantStats, "never_seen_negative_event", replay.InvariantStatusNotExercised, 0)
}

func TestSometimesModality(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"pay","tx":"t1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events", Data: []byte(`{"type":"charge","tx":"t1"}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"refund","tx":"t2"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events", Data: []byte(`{"type":"refund","tx":"t2"}`)},
	)
	replayFn := func(jr *journal.Journal) (*replay.Result, error) {
		return replay.Run(jr, func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if strings.Contains(string(in.Data), "refund") {
					env.Emit("kafka:events", []byte(`{"type":"refund","tx":"t2"}`))
				} else {
					env.Emit("kafka:events", []byte(`{"type":"charge","tx":"t1"}`))
				}
				return nil
			})
		})
	}

	rules := []kconfig.InvariantRule{
		{
			Name:  "saw_refund",
			Kind:  kconfig.KindSometimes,
			Sink:  "kafka:events",
			Field: "$.type",
			Value: "refund",
		},
		{
			Name:  "never_saw_void",
			Kind:  kconfig.KindSometimes,
			Sink:  "kafka:events",
			Match: `$.type == "void"`,
		},
	}

	// Non-strict CheckRules passes, reporting not_exercised for never_saw_void.
	rep, err := replay.CheckRules([]*journal.Journal{j}, rules, replayFn, replay.RuleCheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed {
		t.Fatalf("non-strict CheckRules should pass, got %+v", rep)
	}
	if rep.Rules[0].Status != replay.InvariantStatusHolds || rep.Rules[0].Cases != 1 {
		t.Fatalf("rule 0 = %+v, want holds cases=1", rep.Rules[0])
	}
	if rep.Rules[1].Status != replay.InvariantStatusNotExercised || rep.Rules[1].Cases != 0 {
		t.Fatalf("rule 1 = %+v, want not_exercised cases=0", rep.Rules[1])
	}

	// StrictVacuous fails on not_exercised.
	strictRep, err := replay.CheckRules([]*journal.Journal{j}, rules, replayFn, replay.RuleCheckOptions{StrictVacuous: true})
	if err != nil {
		t.Fatal(err)
	}
	if strictRep.Passed || strictRep.Rules[1].Passed {
		t.Fatalf("strict CheckRules should fail on not_exercised: %+v", strictRep)
	}
}

func TestEventuallyModalityWithinStepsAndWithinMS(t *testing.T) {
	// Helper to build a 3-step journal with controlled TypeClock virtual timestamps.
	makeJournal := func(t1MS, t2MS, t3MS int64, emitAtStep int) *journal.Journal {
		recs := []journal.Record{
			{Type: journal.TypeInput, Source: "q", Data: []byte(`{"cmd":"create_order","id":"o1"}`)},
			{Type: journal.TypeClock, UnixNanos: t1MS * 1_000_000},
		}
		if emitAtStep == 1 {
			recs = append(recs, journal.Record{Type: journal.TypeOutput, Sink: "kafka:orders", Data: []byte(`{"id":"o1","status":"settled"}`)})
		} else {
			recs = append(recs, journal.Record{Type: journal.TypeOutput, Sink: "kafka:orders", Data: []byte(`{"id":"o1","status":"pending"}`)})
		}
		recs = append(recs,
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"cmd":"tick"}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: t2MS * 1_000_000},
		)
		if emitAtStep == 2 {
			recs = append(recs, journal.Record{Type: journal.TypeOutput, Sink: "kafka:orders", Data: []byte(`{"id":"o1","status":"settled"}`)})
		} else {
			recs = append(recs, journal.Record{Type: journal.TypeOutput, Sink: "kafka:orders", Data: []byte(`{"id":"o1","status":"processing"}`)})
		}
		recs = append(recs,
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"cmd":"finish"}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: t3MS * 1_000_000},
		)
		if emitAtStep == 3 {
			recs = append(recs, journal.Record{Type: journal.TypeOutput, Sink: "kafka:orders", Data: []byte(`{"id":"o1","status":"settled"}`)})
		} else {
			recs = append(recs, journal.Record{Type: journal.TypeOutput, Sink: "kafka:orders", Data: []byte(`{"id":"o1","status":"done_other"}`)})
		}
		return hostJournal(nil, recs...)
	}

	makeHandler := func(emitAtStep int) func() kavach.Handler {
		return func() kavach.Handler {
			step := 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				step++
				_ = env.Now()
				switch step {
				case 1:
					if emitAtStep == 1 {
						env.Emit("kafka:orders", []byte(`{"id":"o1","status":"settled"}`))
					} else {
						env.Emit("kafka:orders", []byte(`{"id":"o1","status":"pending"}`))
					}
				case 2:
					if emitAtStep == 2 {
						env.Emit("kafka:orders", []byte(`{"id":"o1","status":"settled"}`))
					} else {
						env.Emit("kafka:orders", []byte(`{"id":"o1","status":"processing"}`))
					}
				case 3:
					if emitAtStep == 3 {
						env.Emit("kafka:orders", []byte(`{"id":"o1","status":"settled"}`))
					} else {
						env.Emit("kafka:orders", []byte(`{"id":"o1","status":"done_other"}`))
					}
				}
				return nil
			})
		}
	}

	t.Run("within_steps_passes_and_fails", func(t *testing.T) {
		rule := kconfig.InvariantRule{
			Name:        "order_settled_in_2_steps",
			Kind:        kconfig.KindEventually,
			Anchor:      `input:$.cmd == "create_order"`,
			Target:      `$.status == "settled"`,
			WithinSteps: 1,
		}
		// Step 1 -> Step 2 (diff=1 <= 1): holds!
		resOK, err := replay.RunWith(makeJournal(1000, 2000, 3000, 2), makeHandler(2), replay.Options{
			Invariants: []kconfig.InvariantRule{rule},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resOK.Status != replay.StatusOK || resOK.InvariantStats[0].Status != replay.InvariantStatusHolds || resOK.InvariantStats[0].Cases != 1 {
			t.Fatalf("expected holds cases=1, got status=%s stats=%+v", resOK.Status, resOK.InvariantStats)
		}

		// Step 1 -> Step 3 (diff=2 > 1): violates on step 3!
		resFail, err := replay.RunWith(makeJournal(1000, 2000, 3000, 3), makeHandler(3), replay.Options{
			Invariants: []kconfig.InvariantRule{rule},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resFail.Status != replay.StatusInvariantViolated || resFail.Invariant != "order_settled_in_2_steps" {
			t.Fatalf("expected invariant_violated, got %s (%s)", resFail, resFail.Detail)
		}
		if !strings.Contains(resFail.Detail, "within_steps=1") {
			t.Fatalf("expected within_steps detail, got %q", resFail.Detail)
		}
	})

	t.Run("within_ms_virtual_clock_passes_and_fails", func(t *testing.T) {
		rule := kconfig.InvariantRule{
			Name:     "order_settled_within_5s",
			Kind:     kconfig.KindEventually,
			Anchor:   `$.status == "pending"`,
			Target:   `$.status == "settled"`,
			WithinMS: 5000,
		}
		// 1000ms -> 6000ms (delta 5000ms <= 5000ms): holds!
		resOK, err := replay.RunWith(makeJournal(1000, 6000, 7000, 2), makeHandler(2), replay.Options{
			Invariants: []kconfig.InvariantRule{rule},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resOK.Status != replay.StatusOK {
			t.Fatalf("expected ok at exact 5000ms boundary, got %s (%s)", resOK, resOK.Detail)
		}

		// 1000ms -> 6001ms (delta 5001ms > 5000ms): violates!
		resFail, err := replay.RunWith(makeJournal(1000, 6001, 7000, 2), makeHandler(2), replay.Options{
			Invariants: []kconfig.InvariantRule{rule},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resFail.Status != replay.StatusInvariantViolated || !strings.Contains(resFail.Detail, "within_ms=5000") {
			t.Fatalf("expected within_ms violation, got %s (%s)", resFail, resFail.Detail)
		}
	})

	t.Run("unresolved_at_end_of_trace", func(t *testing.T) {
		rule := kconfig.InvariantRule{
			Name:   "must_settle",
			Kind:   kconfig.KindEventually,
			Anchor: `$.status == "pending"`,
			Target: `$.status == "settled"`,
		}
		resFail, err := replay.RunWith(makeJournal(1000, 2000, 3000, 0), makeHandler(0), replay.Options{
			Invariants: []kconfig.InvariantRule{rule},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resFail.Status != replay.StatusInvariantViolated || !strings.Contains(resFail.Detail, "before end of trace") {
			t.Fatalf("expected end-of-trace eventually violation, got %s (%s)", resFail, resFail.Detail)
		}
	})
}

func TestValueKeepLineageAndOnceSet(t *testing.T) {
	t.Run("consistent_and_silent_mutation_lineage", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("1")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop1", Data: []byte(`{"order_id":"ord_1","currency":"USD"}`)},
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("2")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop2", Data: []byte(`{"order_id":"ord_1","currency":"USD"}`)},
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("3")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop3", Data: []byte(`{"order_id":"ord_1","currency":"EUR"}`)},
		)
		hGood := func() kavach.Handler {
			i := 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				i++
				switch i {
				case 1:
					env.Emit("ledger:hop1", []byte(`{"order_id":"ord_1","currency":"USD"}`))
				case 2:
					env.Emit("ledger:hop2", []byte(`{"order_id":"ord_1","currency":"USD"}`))
				case 3:
					env.Emit("ledger:hop3", []byte(`{"order_id":"ord_1","currency":"USD"}`))
				}
				return nil
			})
		}
		// Good run on 2-step journal holds.
		j2 := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("1")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop1", Data: []byte(`{"order_id":"ord_1","currency":"USD"}`)},
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("2")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop2", Data: []byte(`{"order_id":"ord_1","currency":"USD"}`)},
		)
		resOK, err := replay.RunWith(j2, hGood, replay.Options{
			Invariants: []kconfig.InvariantRule{{
				Name:    "currency_keep",
				Kind:    kconfig.KindValueKeep,
				Key:     "$.order_id",
				Field:   "$.currency",
				OnceSet: true,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resOK.Status != replay.StatusOK || resOK.InvariantStats[0].Status != replay.InvariantStatusHolds || resOK.InvariantStats[0].Cases != 2 {
			t.Fatalf("expected holds cases=2, got %s %+v", resOK, resOK.InvariantStats)
		}

		// Mutating hop 3 from USD to EUR fails with exact hop-by-hop lineage.
		hBad := func() kavach.Handler {
			i := 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				i++
				switch i {
				case 1:
					env.Emit("ledger:hop1", []byte(`{"order_id":"ord_1","currency":"USD"}`))
				case 2:
					env.Emit("ledger:hop2", []byte(`{"order_id":"ord_1","currency":"USD"}`))
				case 3:
					env.Emit("ledger:hop3", []byte(`{"order_id":"ord_1","currency":"EUR"}`))
				}
				return nil
			})
		}
		resBad, err := replay.RunWith(j, hBad, replay.Options{
			Invariants: []kconfig.InvariantRule{{
				Name:    "currency_keep",
				Kind:    kconfig.KindValueKeep,
				Key:     "$.order_id",
				Field:   "$.currency",
				OnceSet: true,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resBad.Status != replay.StatusInvariantViolated || resBad.Invariant != "currency_keep" {
			t.Fatalf("expected invariant_violated, got %s (%s)", resBad, resBad.Detail)
		}
		for _, want := range []string{"lineage:", "ledger:hop1", "ledger:hop2", "ledger:hop3", `"USD"`, `"EUR"`} {
			if !strings.Contains(resBad.Detail, want) {
				t.Fatalf("expected lineage detail to contain %q, got %q", want, resBad.Detail)
			}
		}
	})

	t.Run("once_set_absent_fails_while_once_set_false_allows", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("1")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop1", Data: []byte(`{"order_id":"ord_1","currency":"USD"}`)},
			journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte("2")},
			journal.Record{Type: journal.TypeOutput, Sink: "ledger:hop2", Data: []byte(`{"order_id":"ord_1"}`)},
		)
		h := func() kavach.Handler {
			i := 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				i++
				if i == 1 {
					env.Emit("ledger:hop1", []byte(`{"order_id":"ord_1","currency":"USD"}`))
				} else {
					env.Emit("ledger:hop2", []byte(`{"order_id":"ord_1"}`))
				}
				return nil
			})
		}
		// OnceSet: true -> fails with <absent> in lineage.
		resFail, err := replay.RunWith(j, h, replay.Options{
			Invariants: []kconfig.InvariantRule{{
				Name:    "currency_keep",
				Kind:    kconfig.KindValueKeep,
				Key:     "$.order_id",
				Field:   "$.currency",
				OnceSet: true,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resFail.Status != replay.StatusInvariantViolated || !strings.Contains(resFail.Detail, "<absent>") {
			t.Fatalf("expected absent violation, got %s (%s)", resFail, resFail.Detail)
		}

		// OnceSet: false -> allows absent field on hop 2.
		resOK, err := replay.RunWith(j, h, replay.Options{
			Invariants: []kconfig.InvariantRule{{
				Name:    "currency_keep",
				Kind:    kconfig.KindValueKeep,
				Key:     "$.order_id",
				Field:   "$.currency",
				OnceSet: false,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resOK.Status != replay.StatusOK {
			t.Fatalf("expected ok when OnceSet=false, got %s (%s)", resOK, resOK.Detail)
		}
	})
}

func TestCheckRulesMutationAllKindsAndBlindDetection(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"cmd":"start","tx":"t1"}`)},
		journal.Record{Type: journal.TypeClock, UnixNanos: 1_000_000_000},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:billed", Data: []byte(`{"tx":"t1","currency":"USD","balance":100,"entries":[{"delta":-50},{"delta":50}]}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"cmd":"finish","tx":"t1"}`)},
		journal.Record{Type: journal.TypeClock, UnixNanos: 2_000_000_000},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:billed", Data: []byte(`{"tx":"t2","currency":"USD","balance":50,"entries":[{"delta":-25},{"delta":25}],"status":"settled"}`)},
		// Second emission for t1 with same currency to test multi-hop value_keep.
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"cmd":"audit","tx":"t1"}`)},
		journal.Record{Type: journal.TypeClock, UnixNanos: 3_000_000_000},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:audit", Data: []byte(`{"tx":"t1","currency":"USD"}`)},
	)
	replayFn := func(jr *journal.Journal) (*replay.Result, error) {
		return replay.Run(jr, func() kavach.Handler {
			step := 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				step++
				_ = env.Now()
				switch step {
				case 1:
					env.Emit("kafka:billed", []byte(`{"tx":"t1","currency":"USD","balance":100,"entries":[{"delta":-50},{"delta":50}]}`))
				case 2:
					env.Emit("kafka:billed", []byte(`{"tx":"t2","currency":"USD","balance":50,"entries":[{"delta":-25},{"delta":25}],"status":"settled"}`))
				case 3:
					env.Emit("kafka:audit", []byte(`{"tx":"t1","currency":"USD"}`))
				}
				return nil
			})
		})
	}

	// All 7 rule kinds well-configured: clean holds, Mutate:true catches all 7!
	validRules := []kconfig.InvariantRule{
		{Name: "r_at_most_once", Kind: kconfig.KindAtMostOnceEmit, Sink: "kafka:billed", Key: "$.tx"},
		{Name: "r_non_negative", Kind: kconfig.KindNonNegative, Sink: "kafka:billed", Field: "$.balance"},
		{Name: "r_conservation", Kind: kconfig.KindConservation, Sink: "kafka:billed", Field: "$.entries[*].delta"},
		{Name: "r_anti_lobotomy", Kind: kconfig.KindAntiLobotomy, Sink: "kafka:billed", MinRatioVsBaseline: 1.0},
		{Name: "r_value_keep", Kind: kconfig.KindValueKeep, Key: "$.tx", Field: "$.currency", OnceSet: true},
		{Name: "r_eventually", Kind: kconfig.KindEventually, Anchor: `input:$.cmd == "start"`, Target: `$.status == "settled"`, WithinSteps: 2},
		{Name: "r_sometimes", Kind: kconfig.KindSometimes, Sink: "kafka:billed", Match: `$.status == "settled"`},
	}

	rep, err := replay.CheckRules([]*journal.Journal{j}, validRules, replayFn, replay.RuleCheckOptions{
		Mutate:        true,
		StrictVacuous: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed {
		t.Fatalf("expected all 7 rules to pass clean+mutate+strict, got report: %+v", rep)
	}
	for _, rr := range rep.Rules {
		if rr.Status != replay.InvariantStatusHolds || rr.MutationStatus != "caught" || !rr.Passed {
			t.Fatalf("rule %s unexpected result: %+v", rr.Name, rr)
		}
	}

	// Misconfigured/typo rules MUST report vacuous/not_exercised and blind under Mutate:true!
	blindRules := []kconfig.InvariantRule{
		{Name: "blind_at_most_once_key_typo", Kind: kconfig.KindAtMostOnceEmit, Sink: "kafka:billed", Key: "$.tx_typo"},
		{Name: "blind_non_negative_field_typo", Kind: kconfig.KindNonNegative, Sink: "kafka:billed", Field: "$.bal_typo"},
		{Name: "blind_conservation_sink_typo", Kind: kconfig.KindConservation, Sink: "kafka:wrong", Field: "$.entries[*].delta"},
		{Name: "blind_anti_lobotomy_sink_typo", Kind: kconfig.KindAntiLobotomy, Sink: "kafka:wrong", MinRatioVsBaseline: 1.0},
		{Name: "blind_value_keep_field_typo", Kind: kconfig.KindValueKeep, Key: "$.tx", Field: "$.curr_typo", OnceSet: true},
		{Name: "blind_eventually_unreached", Kind: kconfig.KindEventually, Anchor: `$.cmd == "never"`, Target: `$.status == "settled"`, WithinSteps: 2},
		{Name: "blind_sometimes_unexercised", Kind: kconfig.KindSometimes, Sink: "kafka:billed", Match: `$.status == "voided"`},
	}

	blindRep, err := replay.CheckRules([]*journal.Journal{j}, blindRules, replayFn, replay.RuleCheckOptions{
		Mutate:        true,
		StrictVacuous: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if blindRep.Passed {
		t.Fatalf("expected blind rules report to fail, got %+v", blindRep)
	}
	for _, rr := range blindRep.Rules {
		if rr.MutationStatus != "blind" || rr.Passed {
			t.Fatalf("rule %s should be blind & failed, got %+v", rr.Name, rr)
		}
	}

	// Fails-clean rule reports fails-clean and skipped mutation.
	badRule := []kconfig.InvariantRule{
		{Name: "bad_limit", Kind: kconfig.KindNonNegative, Sink: "kafka:billed", Field: "$.entries[*].delta"},
	}
	failRep, err := replay.CheckRules([]*journal.Journal{j}, badRule, replayFn, replay.RuleCheckOptions{Mutate: true})
	if err != nil {
		t.Fatal(err)
	}
	if failRep.Passed || failRep.Rules[0].Status != "fails-clean" || failRep.Rules[0].MutationStatus != "skipped" {
		t.Fatalf("expected fails-clean + skipped, got %+v", failRep)
	}

	// Empty journals report unevaluated.
	emptyRep, err := replay.CheckRules(nil, validRules[:1], replayFn, replay.RuleCheckOptions{StrictVacuous: true})
	if err != nil {
		t.Fatal(err)
	}
	if emptyRep.Passed || emptyRep.Rules[0].Status != "unevaluated" {
		t.Fatalf("expected unevaluated, got %+v", emptyRep)
	}
}
