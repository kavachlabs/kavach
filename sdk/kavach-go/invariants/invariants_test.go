package invariants

import (
	"errors"
	"strings"
	"testing"
)

func TestParseYAMLAllKinds(t *testing.T) {
	raw := `
# Kavach declarative invariants
service: events-processor
invariants:
  - name: atomic_single_emit_on_retry
    kind: at_most_once_emit
    sink: kafka:events_charged_in_advance
    key: $.transaction_id
    on_error_emit_count: 0

  - name: no_silent_billing_drop
    kind: anti_lobotomy
    sinks: [kafka:events_enriched, kafka:events_charged_in_advance]
    min_ratio_vs_baseline: 1.0

  - name: no_negative_balance
    kind: non_negative
    sink: ledger:balance
    field: $.balance

  - name: transfer_conserves_money
    kind: conservation
    sinks:
      - ledger:posting
    field: $.entries[*].delta
`
	f, err := ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if f.Service != "events-processor" {
		t.Fatalf("service = %q, want events-processor", f.Service)
	}
	if len(f.Invariants) != 4 {
		t.Fatalf("got %d invariants, want 4", len(f.Invariants))
	}
	if f.Invariants[0].OnErrorEmitCount == nil || *f.Invariants[0].OnErrorEmitCount != 0 {
		t.Fatalf("expected on_error_emit_count=0, got %v", f.Invariants[0].OnErrorEmitCount)
	}
	if len(f.Invariants[1].Sinks) != 2 || f.Invariants[1].Sinks[1] != "kafka:events_charged_in_advance" {
		t.Fatalf("inline sinks mismatch: %v", f.Invariants[1].Sinks)
	}
	if len(f.Invariants[3].Sinks) != 1 || f.Invariants[3].Sinks[0] != "ledger:posting" {
		t.Fatalf("block sinks mismatch: %v", f.Invariants[3].Sinks)
	}
}

func TestEvaluateAtMostOnceEmitOnErrorAndRetry(t *testing.T) {
	zero := 0
	eval := NewEvaluator([]Rule{{
		Name:             "atomic_single_emit_on_retry",
		Kind:             KindAtMostOnceEmit,
		Sink:             "kafka:events_charged_in_advance",
		Key:              "$.transaction_id",
		OnErrorEmitCount: &zero,
	}})

	// Unpatched attempt 1: emits before failing on Redis LOADING -> violated!
	v := eval.CheckStep(StepSnapshot{
		Seq:     9,
		Attempt: 1,
		Err:     errors.New("LOADING Redis is loading the dataset in memory"),
		Outputs: []Output{{
			Sink: "kafka:events_charged_in_advance",
			Data: []byte(`{"transaction_id":"tx-vertex-003"}`),
		}},
	})
	if v == nil || v.Name != "atomic_single_emit_on_retry" {
		t.Fatalf("expected on_error_emit_count violation, got %+v", v)
	}

	// Attempt 2 (retry) emits same transaction_id -> ALSO caught as duplicate emit!
	v2 := eval.CheckStep(StepSnapshot{
		Seq:     10,
		Attempt: 2,
		Outputs: []Output{{
			Sink: "kafka:events_charged_in_advance",
			Data: []byte(`{"transaction_id":"tx-vertex-003"}`),
		}},
	})
	if v2 == nil || v2.Name != "atomic_single_emit_on_retry" {
		t.Fatalf("expected duplicate emit violation on retry, got %+v", v2)
	}

	// Reset and test patched sequence: Attempt 1 fails with 0 emits, Attempt 2 succeeds with 1 emit.
	eval.Reset()
	if v := eval.CheckStep(StepSnapshot{Seq: 9, Attempt: 1, Err: errors.New("LOADING")}); v != nil {
		t.Fatalf("patched attempt 1 should pass, got %v", v)
	}
	if v := eval.CheckStep(StepSnapshot{
		Seq:     10,
		Attempt: 2,
		Outputs: []Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx-vertex-003"}`)}},
	}); v != nil {
		t.Fatalf("patched attempt 2 should pass, got %v", v)
	}
}

func TestEvaluateAntiLobotomyNonNegativeConservation(t *testing.T) {
	ratio := 1.0
	eval := NewEvaluator([]Rule{
		{Name: "no_drop", Kind: KindAntiLobotomy, Sinks: []string{"kafka:events_enriched"}, MinRatioVsBaseline: &ratio},
		{Name: "non_neg", Kind: KindNonNegative, Sink: "ledger:balance", Field: "$.balance"},
		{Name: "conserve", Kind: KindConservation, Sink: "ledger:transfer", Field: "$.entries[*].delta"},
	})
	eval.SetBaselineCounts(map[string]int{"kafka:events_enriched": 2})

	// Valid step
	if v := eval.CheckStep(StepSnapshot{
		Seq: 1,
		Outputs: []Output{
			{Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
			{Sink: "ledger:balance", Data: []byte(`{"balance":25.50}`)},
			{Sink: "ledger:transfer", Data: []byte(`{"entries":[{"delta":-10},{"delta":10}]}`)},
		},
	}); v != nil {
		t.Fatalf("valid step failed: %v", v)
	}

	// Session anti-lobotomy fails because only 1 of 2 baseline emits happened.
	if v := eval.CheckSession(); v == nil || v.Name != "no_drop" {
		t.Fatalf("expected anti_lobotomy session violation, got %v", v)
	}

	// Negative balance fails non_negative.
	if v := eval.CheckStep(StepSnapshot{
		Seq:     2,
		Outputs: []Output{{Sink: "ledger:balance", Data: []byte(`{"balance":-0.01}`)}},
	}); v == nil || v.Name != "non_neg" {
		t.Fatalf("expected non_negative violation, got %v", v)
	}

	// Unbalanced transfer fails conservation.
	if v := eval.CheckStep(StepSnapshot{
		Seq:     3,
		Outputs: []Output{{Sink: "ledger:transfer", Data: []byte(`{"entries":[{"delta":-10},{"delta":12}]}`)}},
	}); v == nil || v.Name != "conserve" {
		t.Fatalf("expected conservation violation, got %v", v)
	}
}

func TestParseYAMLAllSevenKindsAndAdditiveFields(t *testing.T) {
	raw := `
service: billing
invariants:
  - name: saw_settled
    kind: sometimes
    sink: kafka:orders
    match: $.status == "settled"

  - name: order_settles_quickly
    kind: eventually
    anchor: 'input:$.cmd == "create"'
    target: '$.status == "settled"'
    within_steps: 2
    within_ms: 5000

  - name: currency_immutable
    kind: value_keep
    sinks: [ledger:hop1, ledger:hop2]
    key: $.order_id
    field: $.currency
    once_set: yes
    value: USD
`
	f, err := ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if len(f.Invariants) != 3 {
		t.Fatalf("got %d invariants, want 3", len(f.Invariants))
	}
	if f.Invariants[0].Kind != KindSometimes || f.Invariants[0].Match != `$.status == "settled"` {
		t.Fatalf("sometimes rule mismatch: %+v", f.Invariants[0])
	}
	ev := f.Invariants[1]
	if ev.Kind != KindEventually || ev.Anchor != `input:$.cmd == "create"` || ev.Target != `$.status == "settled"` || ev.WithinSteps != 2 || ev.WithinMS != 5000 {
		t.Fatalf("eventually rule mismatch: %+v", ev)
	}
	vk := f.Invariants[2]
	if vk.Kind != KindValueKeep || !vk.OnceSet || vk.Value != "USD" || len(vk.Sinks) != 2 {
		t.Fatalf("value_keep rule mismatch: %+v", vk)
	}

	if _, err := ParseYAML([]byte("invariants:\n  - name: bad\n    kind: eventually\n    within_steps: -1\n")); err == nil {
		t.Fatal("expected error for negative within_steps")
	}
	if _, err := ParseYAML([]byte("invariants:\n  - name: bad\n    kind: value_keep\n    once_set: maybe\n")); err == nil {
		t.Fatal("expected error for invalid once_set")
	}
}

func TestStatsTelemetryVacuousAndNotExercised(t *testing.T) {
	eval := NewEvaluator([]Rule{
		{Name: "bal_non_neg", Kind: KindNonNegative, Sink: "ledger:bal", Field: "$.balance"},
		{Name: "typo_vacuous", Kind: KindNonNegative, Sink: "ledger:bal", Field: "$.bal_typo"},
		{Name: "saw_high", Kind: KindSometimes, Sink: "ledger:bal", Match: "$.balance >= 100"},
		{Name: "never_chargeback", Kind: KindSometimes, Sink: "ledger:bal", Match: `$.kind == "chargeback"`},
	})

	if v := eval.CheckStep(StepSnapshot{
		Seq:     1,
		Outputs: []Output{{Sink: "ledger:bal", Data: []byte(`{"balance":100}`)}},
	}); v != nil {
		t.Fatalf("unexpected violation: %v", v)
	}
	if v := eval.CheckStep(StepSnapshot{
		Seq:     2,
		Outputs: []Output{{Sink: "ledger:bal", Data: []byte(`{"balance":50}`)}},
	}); v != nil {
		t.Fatalf("unexpected violation: %v", v)
	}

	stats := eval.Stats()
	if len(stats) != 4 {
		t.Fatalf("got %d stats, want 4", len(stats))
	}
	assertStat := func(st RuleStat, status string, cases int, vacuous bool) {
		t.Helper()
		if st.Status != status || st.Cases != cases || st.Vacuous != vacuous {
			t.Fatalf("stat %s = %+v, want status=%q cases=%d vacuous=%v", st.Name, st, status, cases, vacuous)
		}
	}
	assertStat(stats[0], StatusHolds, 2, false)
	assertStat(stats[1], StatusVacuous, 0, true)
	assertStat(stats[2], StatusHolds, 1, false)
	assertStat(stats[3], StatusNotExercised, 0, true)

	eval.Reset()
	for _, st := range eval.Stats() {
		if st.Cases != 0 || !st.Vacuous {
			t.Fatalf("expected reset stat cases=0 vacuous=true, got %+v", st)
		}
	}
}

func TestEvaluateEventuallyWithinStepsAndWithinMS(t *testing.T) {
	ruleSteps := Rule{
		Name:        "settled_in_1_step",
		Kind:        KindEventually,
		Anchor:      `input:$.cmd == "create"`,
		Target:      `$.status == "settled"`,
		WithinSteps: 1,
	}
	eval := NewEvaluator([]Rule{ruleSteps})
	if v := eval.CheckStep(StepSnapshot{
		Seq:     1,
		Input:   &InputSnapshot{Source: "q", Data: []byte(`{"cmd":"create"}`)},
		Outputs: []Output{{Sink: "orders", Data: []byte(`{"status":"pending"}`)}},
	}); v != nil {
		t.Fatalf("step 1 unexpected violation: %v", v)
	}
	if v := eval.CheckStep(StepSnapshot{
		Seq:     2,
		Input:   &InputSnapshot{Source: "q", Data: []byte(`{"cmd":"tick"}`)},
		Outputs: []Output{{Sink: "orders", Data: []byte(`{"status":"settled"}`)}},
	}); v != nil {
		t.Fatalf("step 2 unexpected violation: %v", v)
	}
	if v := eval.CheckSession(); v != nil {
		t.Fatalf("CheckSession unexpected violation: %v", v)
	}
	if stats := eval.Stats(); stats[0].Cases != 1 || stats[0].Status != StatusHolds || stats[0].Vacuous {
		t.Fatalf("unexpected stats: %+v", stats[0])
	}

	// Exceeding within_steps fails on step 3.
	eval.Reset()
	_ = eval.CheckStep(StepSnapshot{Seq: 1, Input: &InputSnapshot{Source: "q", Data: []byte(`{"cmd":"create"}`)}})
	_ = eval.CheckStep(StepSnapshot{Seq: 2, Input: &InputSnapshot{Source: "q", Data: []byte(`{"cmd":"tick"}`)}})
	vStep := eval.CheckStep(StepSnapshot{
		Seq:     3,
		Input:   &InputSnapshot{Source: "q", Data: []byte(`{"cmd":"finish"}`)},
		Outputs: []Output{{Sink: "orders", Data: []byte(`{"status":"settled"}`)}},
	})
	if vStep == nil || !strings.Contains(vStep.Detail, "within_steps=1") {
		t.Fatalf("expected within_steps=1 violation, got %+v", vStep)
	}

	// Virtual clock within_ms boundary.
	evalMS := NewEvaluator([]Rule{{
		Name:     "settled_within_5s",
		Kind:     KindEventually,
		Anchor:   `$.status == "pending"`,
		Target:   `$.status == "settled"`,
		WithinMS: 5000,
	}})
	_ = evalMS.CheckStep(StepSnapshot{
		Seq:       1,
		HasClock:  true,
		TimeNanos: 1000 * 1_000_000,
		Outputs:   []Output{{Sink: "orders", Data: []byte(`{"status":"pending"}`)}},
	})
	vMS := evalMS.CheckStep(StepSnapshot{
		Seq:       2,
		HasClock:  true,
		TimeNanos: 6001 * 1_000_000,
		Outputs:   []Output{{Sink: "orders", Data: []byte(`{"status":"settled"}`)}},
	})
	if vMS == nil || !strings.Contains(vMS.Detail, "within_ms=5000") {
		t.Fatalf("expected within_ms=5000 violation, got %+v", vMS)
	}

	// Unresolved anchor at CheckSession.
	evalEnd := NewEvaluator([]Rule{{
		Name:   "must_settle",
		Kind:   KindEventually,
		Anchor: `$.status == "pending"`,
		Target: `$.status == "settled"`,
	}})
	_ = evalEnd.CheckStep(StepSnapshot{Seq: 1, Outputs: []Output{{Sink: "orders", Data: []byte(`{"status":"pending"}`)}}})
	if vEnd := evalEnd.CheckSession(); vEnd == nil || !strings.Contains(vEnd.Detail, "before end of trace") {
		t.Fatalf("expected end-of-trace violation, got %+v", vEnd)
	}
}

func TestEvaluateValueKeepAndKeyedConservation(t *testing.T) {
	eval := NewEvaluator([]Rule{
		{Name: "currency_keep", Kind: KindValueKeep, Key: "$.order_id", Field: "$.currency", OnceSet: true, Value: "USD"},
		{Name: "tx_conserve", Kind: KindConservation, Key: "$.tx", Field: "$.delta"},
	})
	if v := eval.CheckStep(StepSnapshot{
		Seq: 1,
		Outputs: []Output{
			{Sink: "hop1", Data: []byte(`{"order_id":"o1","currency":"USD"}`)},
			{Sink: "post", Data: []byte(`{"tx":"t1","delta":-25}`)},
		},
	}); v != nil {
		t.Fatalf("step 1 failed: %v", v)
	}
	if v := eval.CheckStep(StepSnapshot{
		Seq: 2,
		Outputs: []Output{
			{Sink: "hop2", Data: []byte(`{"order_id":"o1","currency":"USD"}`)},
			{Sink: "post", Data: []byte(`{"tx":"t1","delta":25}`)},
		},
	}); v != nil {
		t.Fatalf("step 2 failed: %v", v)
	}
	if v := eval.CheckSession(); v != nil {
		t.Fatalf("CheckSession failed: %v", v)
	}

	// Silent mutation reports lineage.
	vMut := eval.CheckStep(StepSnapshot{
		Seq:     3,
		Outputs: []Output{{Sink: "hop3", Data: []byte(`{"order_id":"o1","currency":"EUR"}`)}},
	})
	if vMut == nil || vMut.Name != "currency_keep" || !strings.Contains(vMut.Detail, "lineage:") {
		t.Fatalf("expected value_keep lineage violation, got %+v", vMut)
	}

	// OnceSet=true fails when field becomes absent.
	evalAbs := NewEvaluator([]Rule{{Name: "keep", Kind: KindValueKeep, Key: "$.order_id", Field: "$.currency", OnceSet: true}})
	_ = evalAbs.CheckStep(StepSnapshot{Seq: 1, Outputs: []Output{{Sink: "hop1", Data: []byte(`{"order_id":"o1","currency":"USD"}`)}}})
	vAbs := evalAbs.CheckStep(StepSnapshot{Seq: 2, Outputs: []Output{{Sink: "hop2", Data: []byte(`{"order_id":"o1"}`)}}})
	if vAbs == nil || !strings.Contains(vAbs.Detail, "<absent>") {
		t.Fatalf("expected absent violation, got %+v", vAbs)
	}

	// Keyed conservation imbalance caught at CheckSession.
	evalCons := NewEvaluator([]Rule{{Name: "tx_conserve", Kind: KindConservation, Key: "$.tx", Field: "$.delta"}})
	_ = evalCons.CheckStep(StepSnapshot{Seq: 1, Outputs: []Output{{Sink: "post", Data: []byte(`{"tx":"t1","delta":-25}`)}}})
	_ = evalCons.CheckStep(StepSnapshot{Seq: 2, Outputs: []Output{{Sink: "post", Data: []byte(`{"tx":"t1","delta":20}`)}}})
	if vCons := evalCons.CheckSession(); vCons == nil || vCons.Name != "tx_conserve" {
		t.Fatalf("expected keyed conservation violation, got %+v", vCons)
	}
}
