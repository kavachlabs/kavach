package replay_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func makeBatchInputJSON(t *testing.T, recs []struct {
	offset int64
	value  string
}) []byte {
	t.Helper()
	type wire struct {
		Offset   int64  `json:"offset"`
		ValueB64 string `json:"value_b64,omitempty"`
	}
	items := make([]wire, len(recs))
	for i, r := range recs {
		items[i] = wire{
			Offset:   r.offset,
			ValueB64: base64.StdEncoding.EncodeToString([]byte(r.value)),
		}
	}
	b, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}
	return b
}

func makeCommitJSON(topic string, part int32, committed int64, recordOffsets ...int64) []byte {
	if recordOffsets == nil {
		recordOffsets = []int64{}
	}
	b, _ := json.Marshal(map[string]any{
		"topic":            topic,
		"partition":        part,
		"committed_offset": committed,
		"record_offsets":   recordOffsets,
	})
	return b
}

func makeSeekJSON(topic string, part int32, offset int64) []byte {
	b, _ := json.Marshal(map[string]any{
		"topic":     topic,
		"partition": part,
		"offset":    offset,
	})
	return b
}

func makePauseJSON(topic string, parts ...int32) []byte {
	b, _ := json.Marshal(map[string]any{
		"topic":      topic,
		"partitions": parts,
	})
	return b
}

func makeSyntheticJournal(inputs ...journal.Record) *journal.Journal {
	j := &journal.Journal{
		Header: journal.Header{
			Meta: journal.Meta{Service: "v05-test"},
		},
	}
	for i, r := range inputs {
		if r.Seq == 0 {
			r.Seq = uint64(i + 1)
		}
		if r.Type == 0 {
			r.Type = journal.TypeInput
		}
		j.Records = append(j.Records, r)
	}
	return j
}

func TestV05CausalOrderStepAndTrace(t *testing.T) {
	ruleStep := kconfig.InvariantRule{
		Name:   "enriched_before_api_triggers",
		Kind:   kconfig.KindCausalOrder,
		Before: "kafka:events_enriched",
		After:  []string{"kafka:events_charged_in_advance", "redis:zadd"},
		Key:    "$.transaction_id",
	}

	t.Run("step_valid_order_holds", func(t *testing.T) {
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindGateway, Target: "pg:select", Mutating: false},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Data: json.RawMessage(`{"transaction_id":"tx1"}`), Mutating: true},
					{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Data: json.RawMessage(`{"transaction_id":"tx1"}`), Mutating: true},
					{Order: 3, Kind: replay.EffectKindGateway, Target: "redis:zadd", Data: json.RawMessage(`{"cmd":"ZADD"}`), Mutating: true},
				},
			}},
		}
		replay.EvalInvariants(res, []kconfig.InvariantRule{ruleStep}, nil)
		if !res.Passed() {
			t.Fatalf("expected valid causal order to pass, got %s (%s)", res.Status, res.Detail)
		}
		if len(res.InvariantStats) != 1 || res.InvariantStats[0].Cases != 3 || res.InvariantStats[0].Status != replay.InvariantStatusHolds {
			t.Fatalf("unexpected stats: %+v", res.InvariantStats)
		}
	})

	t.Run("step_naive_reorder_reports_exact_indices", func(t *testing.T) {
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 7,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
				},
			}},
		}
		replay.EvalInvariants(res, []kconfig.InvariantRule{ruleStep}, nil)
		if res.Status != replay.StatusInvariantViolated || res.Invariant != "enriched_before_api_triggers" {
			t.Fatalf("expected causal_order violation, got %s (%s)", res.Status, res.Detail)
		}
		wantSub := `"redis:zadd" at effect[0] preceded "kafka:events_enriched" at effect[1]`
		if !strings.Contains(res.Detail, wantSub) {
			t.Fatalf("detail %q does not contain %q", res.Detail, wantSub)
		}
	})

	t.Run("step_require_before_present_default_true_vs_false", func(t *testing.T) {
		// Default (nil -> true) rejects after without before.
		resDefault := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				},
			}},
		}
		replay.EvalInvariants(resDefault, []kconfig.InvariantRule{ruleStep}, nil)
		if resDefault.Status != replay.StatusInvariantViolated {
			t.Fatalf("expected violation when before is missing and require_before_present defaults true, got %s", resDefault.Status)
		}

		// Explicit require_before_present: false allows after alone.
		ruleOptionalBefore := ruleStep
		ruleOptionalBefore.RequireBeforePresent = kconfig.BoolPtr(false)
		resOpt := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				},
			}},
		}
		replay.EvalInvariants(resOpt, []kconfig.InvariantRule{ruleOptionalBefore}, nil)
		if !resOpt.Passed() {
			t.Fatalf("expected pass with require_before_present=false when before absent, got %s (%s)", resOpt.Status, resOpt.Detail)
		}
	})

	t.Run("step_ignores_failed_effects_accurately", func(t *testing.T) {
		// Succeeded before + failed after (Lago #894 round 1) -> holds.
		resOK := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 1, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
				},
			}},
		}
		replay.EvalInvariants(resOK, []kconfig.InvariantRule{ruleStep}, nil)
		if !resOK.Passed() {
			t.Fatalf("expected pass when before succeeded and after failed, got %s (%s)", resOK.Status, resOK.Detail)
		}

		// Failed before + succeeded after -> violation (failed before does not satisfy).
		resBad := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true, Err: "broker down"},
					{Order: 1, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				},
			}},
		}
		replay.EvalInvariants(resBad, []kconfig.InvariantRule{ruleStep}, nil)
		if resBad.Status != replay.StatusInvariantViolated {
			t.Fatalf("expected violation when before failed and after succeeded, got %s", resBad.Status)
		}
	})

	t.Run("trace_scope_keyed_and_input_inherited", func(t *testing.T) {
		traceRule := kconfig.InvariantRule{
			Name:   "outbox_before_webhook",
			Kind:   kconfig.KindCausalOrder,
			Before: "pg:insert",
			After:  []string{"http:POST", "redis:zadd"},
			Key:    "$.order_id",
			Scope:  kconfig.ScopeTrace,
		}
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka:orders", Data: []byte(`{"order_id":"o1"}`)},
			journal.Record{Seq: 2, Source: "kafka:orders", Data: []byte(`{"order_id":"o1"}`)},
		)
		resGood := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "pg:insert", Data: json.RawMessage(`{"order_id":"o1"}`), Mutating: true},
					},
				},
				{
					Seq: 2,
					Effects: []replay.EffectEvent{
						// Gateway payload omits order_id; correlates via step 2 input JSON.
						{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Data: json.RawMessage(`{"cmd":"ZADD"}`), Mutating: true},
					},
				},
			},
		}
		invFile := &kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{traceRule}}
		replay.EvaluateRulesWithJournalAndDomain(invFile, resGood, j, nil, "")
		if !resGood.Passed() {
			t.Fatalf("expected trace causal_order to pass across steps, got %s (%s)", resGood.Status, resGood.Detail)
		}

		// Inverted order across steps with require_before_present=false STILL violates once before arrives after after.
		traceOpt := traceRule
		traceOpt.RequireBeforePresent = kconfig.BoolPtr(false)
		resInv := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "http:POST", Data: json.RawMessage(`{"order_id":"o1"}`), Mutating: true},
					},
				},
				{
					Seq: 2,
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "pg:insert", Data: json.RawMessage(`{"order_id":"o1"}`), Mutating: true},
					},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{traceOpt}}, resInv, j, nil, "")
		if resInv.Status != replay.StatusInvariantViolated {
			t.Fatalf("expected inverted trace order to fail even with require_before_present=false, got %s", resInv.Status)
		}
	})
}

func TestV05OffsetSafetyStateMachine(t *testing.T) {
	baseRule := kconfig.InvariantRule{
		Name:             "no_skipped_uncommitted_offset",
		Kind:             kconfig.KindOffsetSafety,
		Source:           "kafka:events",
		CommitSink:       "kafka:commit",
		SeekSink:         "kafka:seek",
		DLQSink:          "kafka:events_dead_letter",
		RetryContainment: kconfig.RetryContainmentRewindOrPause,
	}

	batch1011 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{
		{10, `{"transaction_id":"tx10"}`},
		{11, `{"transaction_id":"tx11"}`},
	})
	batch12 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{{12, `{"transaction_id":"tx12"}`}})
	batch1112 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{
		{11, `{"transaction_id":"tx11"}`},
		{12, `{"transaction_id":"tx12"}`},
	})

	t.Run("pre_894_no_rewind_no_pause_fails_immediately", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch12},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq:     1,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)}},
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
						{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10), Mutating: true},
					},
				},
				{
					Seq:     2,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if res.Status != replay.StatusInvariantViolated || res.Invariant != baseRule.Name {
			t.Fatalf("expected pre-#894 offset_safety violation, got %s (%s)", res.Status, res.Detail)
		}
		if !strings.Contains(res.Detail, "retry_containment=rewind_or_pause") {
			t.Fatalf("expected immediate retry_containment detail, got %q", res.Detail)
		}
	})

	t.Run("committed_past_failed_caught_when_batch2_skips_failed_offset", func(t *testing.T) {
		// Step 1 pauses (satisfying retry_containment), then buggy Step 2 still commits offset 12 (committed_offset=13 > 11).
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch12},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Outputs: []kavach.Output{
						{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
					},
				},
				{
					Seq:     2,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if res.Status != replay.StatusInvariantViolated || !strings.Contains(res.Detail, "committed_past_failed") {
			t.Fatalf("expected committed_past_failed violation at step 2, got %s (%s)", res.Status, res.Detail)
		}
		if res.Seq == nil || *res.Seq != 2 {
			t.Fatalf("expected violation at seq 2, got %v", res.Seq)
		}
	})

	t.Run("commit_exceeds_fetched_caught", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq:     1,
				Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 15, 14)}},
			}},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if res.Status != replay.StatusInvariantViolated || !strings.Contains(res.Detail, "commit_exceeds_fetched") {
			t.Fatalf("expected commit_exceeds_fetched violation, got %s (%s)", res.Status, res.Detail)
		}
	})

	t.Run("pattern_A_rewind_passes_rewind_and_fails_pause", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:11-12", Data: batch1112},
		)
		makeRes := func() *replay.Result {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{
						Seq: 1,
						Outputs: []kavach.Output{
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
							{Sink: "kafka:seek", Data: makeSeekJSON("events", 0, 11)},
						},
					},
					{
						Seq: 2,
						Outputs: []kavach.Output{
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
						},
					},
				},
			}
		}

		// Passes rewind_or_pause and rewind.
		for _, mode := range []string{kconfig.RetryContainmentRewindOrPause, kconfig.RetryContainmentRewind} {
			r := baseRule
			r.RetryContainment = mode
			res := makeRes()
			replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{r}}, res, j, nil, "")
			if !res.Passed() {
				t.Fatalf("Pattern A should pass retry_containment=%s, got %s (%s)", mode, res.Status, res.Detail)
			}
		}

		// Fails strict pause-only mode.
		rPause := baseRule
		rPause.RetryContainment = kconfig.RetryContainmentPause
		resPause := makeRes()
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{rPause}}, resPause, j, nil, "")
		if resPause.Status != replay.StatusInvariantViolated {
			t.Fatalf("Pattern A without kafka:pause should fail retry_containment=pause, got %s", resPause.Status)
		}

		// Bad seek offset (12 > minFailed 11) fails even rewind mode.
		resBadSeek := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Outputs: []kavach.Output{
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
					{Sink: "kafka:seek", Data: makeSeekJSON("events", 0, 12)},
				},
			}},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, resBadSeek, j, nil, "")
		if resBadSeek.Status != replay.StatusInvariantViolated {
			t.Fatalf("seek past failed offset should violate offset_safety, got %s", resBadSeek.Status)
		}
	})

	t.Run("pattern_B_lago_894_pause_and_in_place_retry_passes", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch12},
			journal.Record{Seq: 3, Source: "kafka:control", Data: []byte(`{"op":"retry","topic":"events","partition":0}`)},
			journal.Record{Seq: 4, Source: "kafka:control", Data: []byte(`{"op":"drain","topic":"events","partition":0}`)},
		)
		makeRes := func() *replay.Result {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{
						Seq: 1,
						Outputs: []kavach.Output{
							{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
						},
					},
					{
						Seq: 2, // held while paused — no commit
					},
					{
						Seq: 3,
						Outputs: []kavach.Output{
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 11)},
							{Sink: "kafka:resume", Data: makePauseJSON("events", 0)},
						},
					},
					{
						Seq: 4,
						Outputs: []kavach.Output{
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
						},
					},
				},
			}
		}

		for _, mode := range []string{kconfig.RetryContainmentRewindOrPause, kconfig.RetryContainmentPause} {
			r := baseRule
			r.RetryContainment = mode
			res := makeRes()
			replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{r}}, res, j, nil, "")
			if !res.Passed() {
				t.Fatalf("Pattern B (#894) should pass retry_containment=%s, got %s (%s)", mode, res.Status, res.Detail)
			}
		}

		// Fails strict rewind-only mode.
		rRewind := baseRule
		rRewind.RetryContainment = kconfig.RetryContainmentRewind
		resRewind := makeRes()
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{rRewind}}, resRewind, j, nil, "")
		if resRewind.Status != replay.StatusInvariantViolated {
			t.Fatalf("Pattern B without seek should fail retry_containment=rewind, got %s", resRewind.Status)
		}
	})

	t.Run("pattern_B_rebalance_mid_pause_revokes_cleanly_and_redelivers", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch12},
			journal.Record{Seq: 3, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
			journal.Record{Seq: 4, Source: "kafka-batch:events", Position: "0:11-12", Data: batch1112},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Outputs: []kavach.Output{
						{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
					},
				},
				{Seq: 2}, // held while paused
				{Seq: 3}, // rebalance revokes without committing past 11
				{
					Seq:     4, // redelivered [11, 12] cleanly committed
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if !res.Passed() {
			t.Fatalf("mid-pause rebalance redelivery should pass offset_safety, got %s (%s)", res.Status, res.Detail)
		}

		// Buggy onRevoke committing past unresolved failed offset 11 MUST fail.
		resBadRevoke := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Outputs: []kavach.Output{
						{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
					},
				},
				{Seq: 2},
				{
					Seq:     3, // buggy onRevoke commits 12 skipping 11
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, resBadRevoke, j, nil, "")
		if resBadRevoke.Status != replay.StatusInvariantViolated || !strings.Contains(resBadRevoke.Detail, "committed_past_failed") {
			t.Fatalf("buggy onRevoke commit past failed offset should fail committed_past_failed, got %s (%s)", resBadRevoke.Status, resBadRevoke.Detail)
		}
	})

	t.Run("dlq_resolves_failed_offset", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1011},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch12},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Outputs: []kavach.Output{
						{Sink: "kafka:events_dead_letter", Data: []byte(`{"transaction_id":"tx11"}`)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 10, 11)},
					},
				},
				{
					Seq:     2,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if !res.Passed() {
			t.Fatalf("DLQ-resolved offset should pass offset_safety, got %s (%s)", res.Status, res.Detail)
		}
	})

	t.Run("variant_A_auto_retry_faulting_first_offset_in_batch_passes", func(t *testing.T) {
		// Concurrent errgroup faults offset 0 (not 1) in [0, 1], pausing with no commit;
		// Step 2 delivers [2] (held while paused), retries [0, 1] in-place emitting
		// commit {committed_offset: 2, record_offsets: [1]} BEFORE resume, then resumes & drains [2].
		b01 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{0, `{"transaction_id":"tx0"}`}, {1, `{"transaction_id":"tx1"}`}})
		b2 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{2, `{"transaction_id":"tx2"}`}})
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:0-1", Data: b01},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:2-2", Data: b2},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq:     1,
					Outputs: []kavach.Output{{Sink: "kafka:pause", Data: makePauseJSON("events", 0)}},
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
						{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:pause", Mutating: true},
					},
				},
				{
					Seq: 2,
					Outputs: []kavach.Output{
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 2, 1)},
						{Sink: "kafka:resume", Data: makePauseJSON("events", 0)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 3, 2)},
					},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if !res.Passed() {
			t.Fatalf("PR #894 auto-retry faulting offset 0 should pass offset_safety, got %s (%s)", res.Status, res.Detail)
		}
	})

	t.Run("variant_B_post_rebalance_virtual_log_redelivery_passes", func(t *testing.T) {
		// Step 1 faults offset 0 in [0, 1] and pauses; Step 2 rebalances;
		// Step 3 input [0:1-1] causes PartitionLedger to redeliver [0, 1] from virtual log
		// and PR #894 commits {committed_offset: 2, record_offsets: [1]} cleanly.
		b01 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{0, `{"transaction_id":"tx0"}`}, {1, `{"transaction_id":"tx1"}`}})
		b1 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{1, `{"transaction_id":"tx1"}`}})
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:0-1", Data: b01},
			journal.Record{Seq: 2, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
			journal.Record{Seq: 3, Source: "kafka-batch:events", Position: "0:1-1", Data: b1},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq:     1,
					Outputs: []kavach.Output{{Sink: "kafka:pause", Data: makePauseJSON("events", 0)}},
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
						{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:pause", Mutating: true},
					},
				},
				{Seq: 2},
				{
					Seq:     3,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 2, 1)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, res, j, nil, "")
		if !res.Passed() {
			t.Fatalf("Variant B post-rebalance virtual-log redelivery should pass offset_safety, got %s (%s)", res.Status, res.Detail)
		}
	})

	t.Run("variant_C_commit_gateway_only_fault_defers_to_rebalance_and_still_forbids_skip", func(t *testing.T) {
		b01 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{0, `{"transaction_id":"tx0"}`}, {1, `{"transaction_id":"tx1"}`}})
		b2 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{2, `{"transaction_id":"tx2"}`}})

		// Clean Variant C: commit gateway fails UNKNOWN_MEMBER_ID -> rebalance -> clean redelivery & commit.
		jClean := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:0-1", Data: b01},
			journal.Record{Seq: 2, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
			journal.Record{Seq: 3, Source: "kafka-batch:events", Position: "0:0-1", Data: b01},
		)
		resClean := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
						{Order: 1, Kind: replay.EffectKindGateway, Target: "kafka:commit", Mutating: true, Err: "UNKNOWN_MEMBER_ID: coordinator rejected offset commit"},
					},
				},
				{Seq: 2},
				{
					Seq:     3,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 2, 1)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, resClean, jClean, nil, "")
		if !resClean.Passed() {
			t.Fatalf("Variant C commit-only coordinator fault followed by rebalance should pass offset_safety, got %s (%s)", resClean.Status, resClean.Detail)
		}

		// If Step 2 skips rebalance and commits new batch [2] past uncommitted [0, 1], committed_past_failed MUST still catch it.
		jSkip := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:0-1", Data: b01},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:2-2", Data: b2},
		)
		resSkip := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "kafka:commit", Mutating: true, Err: "UNKNOWN_MEMBER_ID"},
					},
				},
				{
					Seq:     2,
					Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 3, 2)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{baseRule}}, resSkip, jSkip, nil, "")
		if resSkip.Status != replay.StatusInvariantViolated || !strings.Contains(resSkip.Detail, "committed_past_failed") {
			t.Fatalf("skipping uncommitted commit-fault offsets on next batch must still violate committed_past_failed, got %s (%s)", resSkip.Status, resSkip.Detail)
		}
	})
}

func TestV05AtLeastOnceEmitAndPayloadConsistency(t *testing.T) {
	rule := kconfig.InvariantRule{
		Name:                     "enriched_delivered_or_dlq",
		Kind:                     kconfig.KindAtLeastOnceEmit,
		Sink:                     "kafka:events_enriched",
		DLQSink:                  "kafka:events_dead_letter",
		Key:                      "$.transaction_id",
		ConsistentPayloadOnRetry: true,
		IgnoreFields:             []string{"$.ingested_at", "$.traced_at"},
	}

	t.Run("consistent_retry_ignoring_timestamps_and_dlq_passes", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Seq: 2, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Seq: 3, Source: "kafka:events", Position: "0:2", Data: []byte(`{"transaction_id":"tx2"}`)},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq:     1,
					Outputs: []kavach.Output{{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"2026-11-25T10:00:00Z","traced_at":"t1"}`)}},
				},
				{
					// Different key ordering, 100.0 == 100, different ignored timestamps -> identical canonical payload!
					Seq:     2,
					Outputs: []kavach.Output{{Sink: "kafka:events_enriched", Data: []byte(`{"ingested_at":"2026-12-01T10:00:00Z","amount":100.0,"traced_at":"t2","transaction_id":"tx1"}`)}},
				},
				{
					// DLQ escape hatch counts as handled.
					Seq:     3,
					Outputs: []kavach.Output{{Sink: "kafka:events_dead_letter", Data: []byte(`{"transaction_id":"tx2"}`)}},
				},
			},
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{rule}}, res, j, nil, "")
		if !res.Passed() {
			t.Fatalf("expected consistent retry + DLQ to pass, got %s (%s)", res.Status, res.Detail)
		}
	})

	t.Run("divergent_payload_on_retry_violates", func(t *testing.T) {
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq:     1,
					Outputs: []kavach.Output{{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"t1"}`)}},
				},
				{
					Seq:     2,
					Outputs: []kavach.Output{{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":250,"ingested_at":"t2"}`)}},
				},
			},
		}
		replay.EvalInvariants(res, []kconfig.InvariantRule{rule}, nil)
		if res.Status != replay.StatusInvariantViolated || !strings.Contains(res.Detail, "duplicate emit on dedup key changed payload") {
			t.Fatalf("expected payload divergence violation, got %s (%s)", res.Status, res.Detail)
		}
	})

	t.Run("silent_drop_on_resolved_step_violates", func(t *testing.T) {
		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
		)
		res := &replay.Result{
			Status: replay.StatusOK,
			Steps:  []replay.StepResult{{Seq: 1}}, // resolved without error, 0 outputs!
		}
		replay.EvaluateRulesWithJournalAndDomain(&kconfig.InvariantsFile{Invariants: []kconfig.InvariantRule{rule}}, res, j, nil, "")
		if res.Status != replay.StatusInvariantViolated || !strings.Contains(res.Detail, "0 outputs") {
			t.Fatalf("expected silent drop violation, got %s (%s)", res.Status, res.Detail)
		}
	})
}

func TestV05RetryDomainAndSinkPayloadConsistency(t *testing.T) {
	invInProc := &kconfig.InvariantsFile{
		Sinks: map[string]kconfig.SinkSpec{
			"kafka:events_charged_in_advance": {
				Delivery:   kconfig.DeliveryAtLeastOnce,
				Idempotent: true,
				DedupKey:   "$.transaction_id",
			},
			"kafka:non_idempotent": {
				Delivery:   kconfig.DeliveryAtMostOnce,
				Idempotent: false,
				DedupKey:   "$.transaction_id",
			},
		},
		Invariants: []kconfig.InvariantRule{
			{
				Name:       "no_in_process_dup",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_charged_in_advance",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeInProcess,
			},
		},
	}

	dupSteps := []replay.StepResult{
		{Seq: 1, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","fee":50,"ingested_at":"t1"}`)}}},
		{Seq: 2, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","fee":50,"ingested_at":"t2"}`)}}},
	}

	// 1. in_process_retry fails hard on cross-step duplicate.
	resInProc := &replay.Result{Status: replay.StatusOK, Steps: append([]replay.StepResult(nil), dupSteps...)}
	replay.EvaluateRulesWithDomain(invInProc, resInProc, replay.RetryDomainInProcess)
	if resInProc.Status != replay.StatusInvariantViolated {
		t.Fatalf("retry_scope=in_process should fail in in_process_retry domain, got %s", resInProc.Status)
	}

	// 2. rebalance_redelivery and broker_duplicate allow cross-step duplicate under retry_scope=in_process.
	for _, dom := range []string{replay.RetryDomainRebalance, replay.RetryDomainBrokerDuplicate} {
		res := &replay.Result{Status: replay.StatusOK, Steps: append([]replay.StepResult(nil), dupSteps...)}
		replay.EvaluateRulesWithDomain(invInProc, res, dom)
		if !res.Passed() {
			t.Fatalf("retry_scope=in_process should pass in %s domain, got %s (%s)", dom, res.Status, res.Detail)
		}
	}

	// 3. Explicit kafka:control rebalance step inside a single trace separates epochs:
	//    epoch 0 -> rebalance -> epoch 1 passes; epoch 1 -> epoch 1 STILL fails!
	jRebal := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
		journal.Record{Seq: 2, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
		journal.Record{Seq: 3, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
	)
	resCrossEpoch := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
			{Seq: 2},
			{Seq: 3, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invInProc, resCrossEpoch, jRebal, nil, replay.RetryDomainInProcess)
	if !resCrossEpoch.Passed() {
		t.Fatalf("expected rebalance boundary to allow epoch 0 -> epoch 1 re-emit, got %s (%s)", resCrossEpoch.Status, resCrossEpoch.Detail)
	}

	// Adding a 4th step emitting tx1 AGAIN in epoch 1 MUST fail retry_scope=in_process.
	jRebal2 := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
		journal.Record{Seq: 2, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
		journal.Record{Seq: 3, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
		journal.Record{Seq: 4, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
	)
	resSameEpochAfterRebal := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
			{Seq: 2},
			{Seq: 3, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
			{Seq: 4, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invInProc, resSameEpochAfterRebal, jRebal2, nil, replay.RetryDomainInProcess)
	if resSameEpochAfterRebal.Status != replay.StatusInvariantViolated || resSameEpochAfterRebal.Seq == nil || *resSameEpochAfterRebal.Seq != 4 {
		t.Fatalf("expected violation on epoch 1 duplicate at seq 4, got %s seq=%v", resSameEpochAfterRebal.Status, resSameEpochAfterRebal.Seq)
	}

	// 4. retry_scope: rebalance catches cross-rebalance duplicates while ignoring in-process ones.
	invRebalScope := &kconfig.InvariantsFile{
		Invariants: []kconfig.InvariantRule{{
			Name:       "no_rebalance_dup",
			Kind:       kconfig.KindAtMostOnceEmit,
			Sink:       "kafka:events_charged_in_advance",
			Key:        "$.transaction_id",
			RetryScope: kconfig.RetryScopeRebalance,
		}},
	}
	resRebalCatch := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{Seq: 1, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
			{Seq: 2},
			{Seq: 3, Outputs: []kavach.Output{{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)}}},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invRebalScope, resRebalCatch, jRebal, nil, "")
	if resRebalCatch.Status != replay.StatusInvariantViolated {
		t.Fatalf("expected retry_scope=rebalance to catch cross-rebalance duplicate, got %s", resRebalCatch.Status)
	}

	// 5. CheckSinkPayloadConsistency + CollectIgnoreFieldsBySink.
	ignoreMap := replay.CollectIgnoreFieldsBySink([]kconfig.InvariantRule{{
		Name:         "ignore_ts",
		Kind:         kconfig.KindAtLeastOnceEmit,
		Sink:         "kafka:events_charged_in_advance",
		IgnoreFields: []string{"$.ingested_at"},
	}})
	if divs := replay.CheckSinkPayloadConsistency(invInProc.Sinks, dupSteps, ignoreMap); len(divs) != 0 {
		t.Fatalf("expected 0 divergences when payloads match after ignoring ingested_at, got %+v", divs)
	}

	divergentSteps := []replay.StepResult{
		{Seq: 1, Outputs: []kavach.Output{
			{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","fee":50,"ingested_at":"t1"}`)},
			{Sink: "kafka:non_idempotent", Data: []byte(`{"transaction_id":"tx1","fee":1}`)},
		}},
		{Seq: 2, Outputs: []kavach.Output{
			{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","fee":75,"ingested_at":"t2"}`)},
			{Sink: "kafka:non_idempotent", Data: []byte(`{"transaction_id":"tx1","fee":2}`)},
		}},
	}
	divs := replay.CheckSinkPayloadConsistency(invInProc.Sinks, divergentSteps, ignoreMap)
	if len(divs) != 1 {
		t.Fatalf("expected 1 divergence on idempotent sink (ignoring non-idempotent sink), got %+v", divs)
	}
	if divs[0].Sink != "kafka:events_charged_in_advance" || divs[0].KeyValue != "tx1" || !strings.Contains(divs[0].Detail, "non_idempotent_duplicate") {
		t.Fatalf("unexpected divergence entry: %+v", divs[0])
	}
}

func TestV05RulesLintWarnings(t *testing.T) {
	sinks := map[string]kconfig.SinkSpec{
		"kafka:events_enriched": {
			Delivery:   kconfig.DeliveryAtLeastOnce,
			Idempotent: true,
			DedupKey:   "$.transaction_id",
		},
		"kafka:events_charged_in_advance": {
			Delivery:   kconfig.DeliveryAtLeastOnce,
			Idempotent: true,
			DedupKey:   "$.transaction_id",
		},
		"kafka:strict_sink": {
			Delivery:   kconfig.DeliveryAtMostOnce,
			Idempotent: false,
		},
	}

	// Conflicting v0.4-style rules trigger BOTH sink_semantics_conflict and saga_early_emit_conflict.
	conflicting := []kconfig.InvariantRule{
		{
			Name:             "blanket_enriched",
			Kind:             kconfig.KindAtMostOnceEmit,
			Sink:             "kafka:events_enriched",
			Key:              "$.transaction_id",
			OnErrorEmitCount: kconfig.IntPtr(0),
		},
		{
			Name:       "scoped_charged",
			Kind:       kconfig.KindAtMostOnceEmit,
			Sink:       "kafka:events_charged_in_advance",
			Key:        "$.transaction_id",
			RetryScope: kconfig.RetryScopeInProcess, // NOT blanket "all" -> no sink_semantics_conflict
		},
		{
			Name:   "enriched_before_api_triggers",
			Kind:   kconfig.KindCausalOrder,
			Before: "kafka:events_enriched",
			After:  []string{"kafka:events_charged_in_advance", "redis:zadd"},
		},
		{
			Name: "strict_no_dup",
			Kind: kconfig.KindAtMostOnceEmit,
			Sink: "kafka:strict_sink",
		},
	}

	lints := replay.LintRules(sinks, conflicting)
	if len(lints) != 2 {
		t.Fatalf("expected exactly 2 lint warnings, got %d: %+v", len(lints), lints)
	}
	codes := map[string]replay.RuleLintWarning{}
	for _, w := range lints {
		codes[w.Code] = w
	}
	if w, ok := codes[replay.LintSinkSemanticsConflict]; !ok || w.Rule != "blanket_enriched" || w.Sink != "kafka:events_enriched" {
		t.Fatalf("missing/wrong sink_semantics_conflict warning: %+v", lints)
	}
	if w, ok := codes[replay.LintSagaEarlyEmitConflict]; !ok || w.Rule != "blanket_enriched" || w.Sink != "kafka:events_enriched" {
		t.Fatalf("missing/wrong saga_early_emit_conflict warning: %+v", lints)
	}

	// Verify CheckRules populates LintWarnings cleanly without failing Passed.
	j := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
	)
	cleanReplay := func(*journal.Journal) (*replay.Result, error) {
		return &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{{
				Seq: 1,
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1"}`)},
					{Sink: "kafka:strict_sink", Data: []byte(`{"transaction_id":"tx1"}`)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Data: json.RawMessage(`{"transaction_id":"tx1"}`), Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Data: json.RawMessage(`{"transaction_id":"tx1"}`), Mutating: true},
					{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				},
			}},
		}, nil
	}
	rep, err := replay.CheckRules([]*journal.Journal{j}, conflicting, cleanReplay, replay.RuleCheckOptions{
		Sinks: sinks,
	})
	if err != nil {
		t.Fatalf("CheckRules failed: %v", err)
	}
	if !rep.Passed || len(rep.LintWarnings) != 2 || !strings.Contains(rep.Summary, "2 lint warning(s)") {
		t.Fatalf("unexpected CheckRules report: %+v", rep)
	}
}

func TestV05CheckRulesMutation100PercentAndBlindDetection(t *testing.T) {
	batch1 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{
		{10, `{"transaction_id":"tx10"}`},
		{11, `{"transaction_id":"tx11"}`},
	})
	batch2 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{{12, `{"transaction_id":"tx12"}`}})

	j := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1},
		journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch2},
	)

	replayFn := func(*journal.Journal) (*replay.Result, error) {
		return &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":100,"ingested_at":"t1"}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10","fee":10}`)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 10, 11)},
					},
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindGateway, Target: "pg:insert", Data: json.RawMessage(`{"transaction_id":"tx10"}`), Mutating: true},
						{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Data: json.RawMessage(`{"transaction_id":"tx10"}`), Mutating: true},
						{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Data: json.RawMessage(`{"transaction_id":"tx10"}`), Mutating: true},
						{Order: 3, Kind: replay.EffectKindGateway, Target: "redis:zadd", Data: json.RawMessage(`{"transaction_id":"tx10"}`), Mutating: true},
						{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 10, 11), Mutating: true},
					},
				},
				{
					Seq: 2,
					Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":200,"ingested_at":"t2"}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx12","fee":20}`)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
					},
					Effects: []replay.EffectEvent{
						{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Data: json.RawMessage(`{"transaction_id":"tx12"}`), Mutating: true},
						{Order: 1, Kind: replay.EffectKindGateway, Target: "http:POST", Data: json.RawMessage(`{"transaction_id":"tx10"}`), Mutating: true},
						{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Data: json.RawMessage(`{"transaction_id":"tx12"}`), Mutating: true},
						{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12), Mutating: true},
					},
				},
			},
		}, nil
	}

	validRules := []kconfig.InvariantRule{
		{
			Name:   "causal_step",
			Kind:   kconfig.KindCausalOrder,
			Before: "kafka:events_enriched",
			After:  []string{"kafka:events_charged_in_advance", "redis:zadd"},
			Scope:  kconfig.ScopeStep,
		},
		{
			Name:   "causal_trace",
			Kind:   kconfig.KindCausalOrder,
			Before: "pg:insert",
			After:  []string{"http:POST"},
			Key:    "$.transaction_id",
			Scope:  kconfig.ScopeTrace,
		},
		{
			Name:       "offset_safe",
			Kind:       kconfig.KindOffsetSafety,
			Source:     "kafka:events",
			CommitSink: "kafka:commit",
		},
		{
			Name:                   "offset_safe_exceeds_fetched_only",
			Kind:                   kconfig.KindOffsetSafety,
			Source:                 "kafka:events",
			CommitSink:             "kafka:commit",
			ForbidCommitPastFailed: kconfig.BoolPtr(false),
		},
		{
			Name:                     "at_least_once_consistent",
			Kind:                     kconfig.KindAtLeastOnceEmit,
			Sink:                     "kafka:events_enriched",
			Key:                      "$.transaction_id",
			ConsistentPayloadOnRetry: true,
			IgnoreFields:             []string{"$.ingested_at"},
		},
		{
			Name:       "at_most_once_in_process",
			Kind:       kconfig.KindAtMostOnceEmit,
			Sink:       "kafka:events_charged_in_advance",
			Key:        "$.transaction_id",
			RetryScope: kconfig.RetryScopeInProcess,
		},
		{
			Name:       "at_most_once_rebalance",
			Kind:       kconfig.KindAtMostOnceEmit,
			Sink:       "kafka:events_charged_in_advance",
			Key:        "$.transaction_id",
			RetryScope: kconfig.RetryScopeRebalance,
		},
	}

	rep, err := replay.CheckRules([]*journal.Journal{j}, validRules, replayFn, replay.RuleCheckOptions{
		Mutate:        true,
		StrictVacuous: true,
	})
	if err != nil {
		t.Fatalf("CheckRules valid failed: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected all valid v0.5 rules to pass CheckRules --mutate, got %+v", rep)
	}
	for _, rr := range rep.Rules {
		if rr.Status != replay.InvariantStatusHolds || rr.MutationStatus != "caught" {
			t.Errorf("rule %q (%s): status=%s mutation=%s detail=%s mutDetail=%s",
				rr.Name, rr.Kind, rr.Status, rr.MutationStatus, rr.Detail, rr.MutationDetail)
		}
	}

	// Blind / typo'd rules MUST stay blind (not falsely caught).
	blindRules := []kconfig.InvariantRule{
		{
			Name:   "blind_causal_after_typo",
			Kind:   kconfig.KindCausalOrder,
			Before: "kafka:events_enriched",
			After:  []string{"redis:nonexistent"},
		},
		{
			Name:       "blind_offset_commit_typo",
			Kind:       kconfig.KindOffsetSafety,
			Source:     "kafka:events",
			CommitSink: "kafka:wrong_commit",
		},
		{
			Name:       "blind_offset_source_typo",
			Kind:       kconfig.KindOffsetSafety,
			Source:     "kafka:wrong_topic",
			CommitSink: "kafka:commit",
		},
		{
			Name:                     "blind_at_least_once_key_typo",
			Kind:                     kconfig.KindAtLeastOnceEmit,
			Sink:                     "kafka:events_enriched",
			Key:                      "$.tx_typo",
			ConsistentPayloadOnRetry: true,
		},
	}
	blindRep, err := replay.CheckRules([]*journal.Journal{j}, blindRules, replayFn, replay.RuleCheckOptions{
		Mutate: true,
	})
	if err != nil {
		t.Fatalf("CheckRules blind failed: %v", err)
	}
	if blindRep.Passed {
		t.Fatalf("expected blind v0.5 rules to fail CheckRules --mutate, got %+v", blindRep)
	}
	for _, rr := range blindRep.Rules {
		if rr.MutationStatus != "blind" {
			t.Errorf("expected rule %q to be blind, got status=%s mutation=%s (%s)",
				rr.Name, rr.Status, rr.MutationStatus, rr.MutationDetail)
		}
	}

	// Verify offset_safety --mutate ALSO achieves 100% catch on an already-paused #894 retry trace (Case 1).
	jPaused := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1},
		journal.Record{Seq: 2, Source: "kafka:control", Data: []byte(`{"op":"retry","topic":"events","partition":0}`)},
	)
	pausedReplay := func(*journal.Journal) (*replay.Result, error) {
		return &replay.Result{
			Status: replay.StatusOK,
			Steps: []replay.StepResult{
				{
					Seq: 1,
					Outputs: []kavach.Output{
						{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
					},
				},
				{
					Seq: 2,
					Outputs: []kavach.Output{
						{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 11)},
						{Sink: "kafka:resume", Data: makePauseJSON("events", 0)},
					},
				},
			},
		}, nil
	}
	pausedRep, err := replay.CheckRules([]*journal.Journal{jPaused}, []kconfig.InvariantRule{{
		Name:       "offset_safe_paused",
		Kind:       kconfig.KindOffsetSafety,
		Source:     "kafka:events",
		CommitSink: "kafka:commit",
	}}, pausedReplay, replay.RuleCheckOptions{Mutate: true, StrictVacuous: true})
	if err != nil {
		t.Fatalf("CheckRules paused offset_safety failed: %v", err)
	}
	if !pausedRep.Passed || len(pausedRep.Rules) != 1 || pausedRep.Rules[0].MutationStatus != "caught" {
		t.Fatalf("expected paused offset_safety mutation caught, got %+v", pausedRep)
	}
}

func TestV05LagoEndToEndContractScenarios(t *testing.T) {
	// Parse full Lago v0.5 contract YAML end-to-end via kconfig.
	lagoYAML := `
service: events-processor
sinks:
  kafka:events_enriched:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.transaction_id
    downstream: clickhouse ReplacingMergeTree
  kafka:events_charged_in_advance:
    delivery: at_least_once
    idempotent: true
    dedup_key: $.transaction_id
    downstream: lago-api fee table
invariants:
  - name: enriched_before_api_triggers
    kind: causal_order
    before: kafka:events_enriched
    after:
      - kafka:events_charged_in_advance
      - redis:zadd
    key: $.transaction_id
    scope: step
    require_before_present: true

  - name: no_skipped_uncommitted_offset
    kind: offset_safety
    source: kafka:events
    commit_sink: kafka:commit
    seek_sink: kafka:seek
    dlq_sink: kafka:events_dead_letter
    forbid_commit_past_failed: true
    retry_containment: rewind_or_pause

  - name: enriched_delivered_or_dlq
    kind: at_least_once_emit
    sink: kafka:events_enriched
    dlq_sink: kafka:events_dead_letter
    key: $.transaction_id
    consistent_payload_on_retry: true
    ignore_fields: [$.ingested_at]

  - name: no_in_process_duplicate_emit
    kind: at_most_once_emit
    sink: kafka:events_charged_in_advance
    key: $.transaction_id
    retry_scope: in_process
`
	invFile, err := kconfig.ParseInvariants([]byte(lagoYAML))
	if err != nil {
		t.Fatalf("ParseInvariants(Lago v0.5): %v", err)
	}
	if lints := replay.LintRules(invFile.Sinks, invFile.Invariants); len(lints) != 0 {
		t.Fatalf("expected 0 lint warnings on clean Lago v0.5 contract, got %+v", lints)
	}

	batch1 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{
		{10, `{"transaction_id":"tx10"}`},
		{11, `{"transaction_id":"tx11"}`},
	})
	batch2 := makeBatchInputJSON(t, []struct {
		offset int64
		value  string
	}{{12, `{"transaction_id":"tx12"}`}})

	// 1. Pre-#894 Lago: commits 10, leaves 11 uncommitted without pause/seek -> caught by no_skipped_uncommitted_offset.
	jPre := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1},
		journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch2},
	)
	resPre := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{
				Seq: 1,
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":10,"ingested_at":"t1"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10"}`)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 3, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
					{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
			{
				Seq: 2,
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":12,"ingested_at":"t2"}`)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
				},
			},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invFile, resPre, jPre, nil, replay.RetryDomainInProcess)
	if resPre.Status != replay.StatusInvariantViolated || resPre.Invariant != "no_skipped_uncommitted_offset" {
		t.Fatalf("pre-#894 should violate no_skipped_uncommitted_offset, got %s (%s: %s)", resPre.Status, resPre.Invariant, resPre.Detail)
	}

	// 2. Naive reorder patch: moves redis:zadd ahead of kafka:events_enriched -> caught by enriched_before_api_triggers.
	resNaive := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{{
			Seq: 1,
			Outputs: []kavach.Output{
				{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":10,"ingested_at":"t1"}`)},
				{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10"}`)},
				{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 10, 11)},
			},
			Effects: []replay.EffectEvent{
				{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
				{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
			},
		}},
	}
	replay.EvaluateRulesWithJournalAndDomain(invFile, resNaive, jPre, nil, replay.RetryDomainInProcess)
	if resNaive.Status != replay.StatusInvariantViolated || resNaive.Invariant != "enriched_before_api_triggers" {
		t.Fatalf("naive reorder should violate enriched_before_api_triggers, got %s (%s: %s)", resNaive.Status, resNaive.Invariant, resNaive.Detail)
	}

	// 3. PR #893 + #894: pause + prefix commit + held batch + in-place retry preserving Progress
	//    (zero in-process duplicates) + resume + drain + rebalance redelivery with consistent payload -> ALL PASS!
	j894 := makeSyntheticJournal(
		journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1},
		journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch2},
		journal.Record{Seq: 3, Source: "kafka:control", Data: []byte(`{"op":"retry","topic":"events","partition":0}`)},
		journal.Record{Seq: 4, Source: "kafka:control", Data: []byte(`{"op":"drain","topic":"events","partition":0}`)},
		journal.Record{Seq: 5, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
		journal.Record{Seq: 6, Source: "kafka-batch:events", Position: "0:12-12", Data: batch2},
	)
	res894 := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{
				Seq: 1,
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":10,"ingested_at":"t1"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10"}`)},
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx11","amount":11,"ingested_at":"t1"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx11"}`)},
					{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
					{Order: 6, Kind: replay.EffectKindOutput, Target: "kafka:pause", Mutating: true},
					{Order: 7, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
			{
				Seq: 2, // held while paused — no outputs, no commit
			},
			{
				Seq: 3, // in-place retry finishes tx11's remaining Progress step (no duplicate Kafka emits!)
				Outputs: []kavach.Output{
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 11)},
					{Sink: "kafka:resume", Data: makePauseJSON("events", 0)},
				},
				Effects: []replay.EffectEvent{
					// Note: in-place retry runs only FlagSubscriptionRefresh; trace-level Progress already emitted enriched.
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:resume", Mutating: true},
				},
			},
			{
				Seq: 4, // drain held batch 12
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":12,"ingested_at":"t2"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx12"}`)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
			{
				Seq: 5, // rebalance boundary
			},
			{
				Seq: 6, // post-rebalance redelivery of tx12 with identical canonical payload (new ingested_at)
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":12,"ingested_at":"t3"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx12"}`)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invFile, res894, j894, nil, replay.RetryDomainInProcess)
	if !res894.Passed() {
		t.Fatalf("PR #893+#894 trace should pass ALL Lago v0.5 invariants, got %s (%s: %s)", res894.Status, res894.Invariant, res894.Detail)
	}
	for _, st := range res894.InvariantStats {
		if st.Status != replay.InvariantStatusHolds || st.Cases == 0 {
			t.Errorf("expected rule %q to hold with cases > 0, got %+v", st.Name, st)
		}
	}
	if divs := replay.CheckSinkPayloadConsistency(invFile.Sinks, res894.Steps, replay.CollectIgnoreFieldsBySink(invFile.Invariants)); len(divs) != 0 {
		t.Fatalf("expected 0 sink payload divergences on #894 trace, got %+v", divs)
	}

	// 4. PR #894 with WrapCommitLoop.WithAutoRetry(true) (exact 2-step trace from live smoke):
	//    Step 1: [10, 11] emits enriched+charged for both, 11 hits redis:zadd LOADING, pauses & commits 10.
	//    Step 2: [12] holds [12], retries 11 in-place (redis:zadd ok ONLY -> commit 11 -> resume),
	//            then immediately drains 12 (enriched -> charged -> redis:zadd -> commit 12) in the same step!
	res894Auto := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			{
				Seq: 1,
				Outputs: []kavach.Output{
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":10,"ingested_at":"t1"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10"}`)},
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx11","amount":11,"ingested_at":"t1"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx11"}`)},
					{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
					{Order: 6, Kind: replay.EffectKindOutput, Target: "kafka:pause", Mutating: true},
					{Order: 7, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
			{
				Seq: 2,
				Outputs: []kavach.Output{
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 11)},
					{Sink: "kafka:resume", Data: makePauseJSON("events", 0)},
					{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":12,"ingested_at":"t2"}`)},
					{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx12"}`)},
					{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
				},
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true}, // completes paused tx11 retry
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
					{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:resume", Mutating: true},
					{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true}, // drains tx12
					{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
					{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 6, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invFile, res894Auto, jPre, nil, replay.RetryDomainInProcess)
	if !res894Auto.Passed() {
		t.Fatalf("PR #894 WithAutoRetry(true) 2-step trace should pass ALL Lago v0.5 invariants, got %s (%s: %s)", res894Auto.Status, res894Auto.Invariant, res894Auto.Detail)
	}

	// And if post-resume drain in Step 2 reorders tx12 (redis:zadd before events_enriched), causal_order MUST still catch it!
	res894AutoBadDrain := &replay.Result{
		Status: replay.StatusOK,
		Steps: []replay.StepResult{
			res894Auto.Steps[0],
			{
				Seq:     2,
				Outputs: res894Auto.Steps[1].Outputs,
				Effects: []replay.EffectEvent{
					{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
					{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
					{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:resume", Mutating: true},
					{Order: 3, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true}, // REORDERED before events_enriched!
					{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
					{Order: 5, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
				},
			},
		},
	}
	replay.EvaluateRulesWithJournalAndDomain(invFile, res894AutoBadDrain, jPre, nil, replay.RetryDomainInProcess)
	if res894AutoBadDrain.Status != replay.StatusInvariantViolated || res894AutoBadDrain.Invariant != "enriched_before_api_triggers" {
		t.Fatalf("post-resume reordered drain should violate enriched_before_api_triggers, got %s (%s: %s)", res894AutoBadDrain.Status, res894AutoBadDrain.Invariant, res894AutoBadDrain.Detail)
	}
	_ = fmt.Sprintf("verified %d rules", len(res894.InvariantStats))
}

func TestV05VerifyWithOffsetSafetyCausalOrderAtLeastOnceAndRetryScope(t *testing.T) {
	t.Run("offset_safety_and_causal_order_and_at_least_once_receive_journal_inputs", func(t *testing.T) {
		batch1 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{
			{10, `{"transaction_id":"tx10"}`},
			{11, `{"transaction_id":"tx11"}`},
		})
		batch2 := makeBatchInputJSON(t, []struct {
			offset int64
			value  string
		}{{12, `{"transaction_id":"tx12"}`}})

		j := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka-batch:events", Position: "0:10-11", Data: batch1},
			journal.Record{Seq: 2, Source: "kafka-batch:events", Position: "0:12-12", Data: batch2},
		)

		rules := []kconfig.InvariantRule{
			{
				Name:   "enriched_before_api_triggers",
				Kind:   kconfig.KindCausalOrder,
				Before: "kafka:events_enriched",
				After:  []string{"kafka:events_charged_in_advance", "redis:zadd"},
			},
			{
				Name:             "no_skipped_uncommitted_offset",
				Kind:             kconfig.KindOffsetSafety,
				Source:           "kafka:events",
				CommitSink:       "kafka:commit",
				RetryContainment: kconfig.RetryContainmentRewindOrPause,
			},
			{
				Name:                     "enriched_delivered_or_dlq",
				Kind:                     kconfig.KindAtLeastOnceEmit,
				Sink:                     "kafka:events_enriched",
				Key:                      "$.transaction_id",
				ConsistentPayloadOnRetry: true,
				IgnoreFields:             []string{"$.ingested_at"},
			},
		}

		// Old build: pre-#894 skips offset 11 without pause/seek.
		replayPre894 := func(*journal.Journal) (*replay.Result, error) {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{
						Seq: 1,
						Outputs: []kavach.Output{
							{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":10,"ingested_at":"t1"}`)},
							{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10"}`)},
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
						},
						Effects: []replay.EffectEvent{
							{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
							{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
							{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
							{Order: 3, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
							{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
						},
					},
					{
						Seq: 2,
						Outputs: []kavach.Output{
							{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":12,"ingested_at":"t2"}`)},
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
						},
						Effects: []replay.EffectEvent{
							{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
							{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
						},
					},
				},
			}, nil
		}

		// New build (#894): pauses on 11, retries in-place in Step 2, resumes, and drains 12 cleanly.
		replayPR894 := func(*journal.Journal) (*replay.Result, error) {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{
						Seq: 1,
						Outputs: []kavach.Output{
							{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx10","amount":10,"ingested_at":"t1"}`)},
							{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx10"}`)},
							{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx11","amount":11,"ingested_at":"t1"}`)},
							{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx11"}`)},
							{Sink: "kafka:pause", Data: makePauseJSON("events", 0)},
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 11, 10)},
						},
						Effects: []replay.EffectEvent{
							{Order: 0, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
							{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
							{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
							{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
							{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
							{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true, Err: "LOADING"},
							{Order: 6, Kind: replay.EffectKindOutput, Target: "kafka:pause", Mutating: true},
							{Order: 7, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
						},
					},
					{
						Seq: 2,
						Outputs: []kavach.Output{
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 11)},
							{Sink: "kafka:resume", Data: makePauseJSON("events", 0)},
							{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx12","amount":12,"ingested_at":"t2"}`)},
							{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx12"}`)},
							{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 13, 12)},
						},
						Effects: []replay.EffectEvent{
							{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
							{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
							{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:resume", Mutating: true},
							{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
							{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
							{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
							{Order: 6, Kind: replay.EffectKindOutput, Target: "kafka:commit", Mutating: true},
						},
					},
				},
			}, nil
		}

		v, err := replay.VerifyWith(j, replayPre894, replayPR894, replay.VerifyOptions{
			MinVariants: -1,
			Invariants:  rules,
		})
		if err != nil {
			t.Fatalf("VerifyWith failed: %v", err)
		}
		if v.Old.Status != replay.StatusInvariantViolated || v.Old.Invariant != "no_skipped_uncommitted_offset" {
			t.Fatalf("expected VerifyWith old build to fail no_skipped_uncommitted_offset via vj inputs, got %s (%s: %s)", v.Old.Status, v.Old.Invariant, v.Old.Detail)
		}
		if !v.Passed() || !v.New.Passed() {
			t.Fatalf("expected VerifyWith #894 new build to pass all v0.5 rules, got %s (%s)", v.Verdict, v.Detail)
		}

		// Silent-drop new build fails at_least_once_emit inside VerifyWith.
		replayDrop := func(*journal.Journal) (*replay.Result, error) {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{
						Seq:     1,
						Outputs: []kavach.Output{{Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 12, 10, 11)}},
					},
				},
			}, nil
		}
		vDrop, err := replay.VerifyWith(j, replayPre894, replayDrop, replay.VerifyOptions{
			MinVariants: -1,
			Invariants:  rules,
		})
		if err != nil {
			t.Fatalf("VerifyWith drop failed: %v", err)
		}
		if vDrop.Status != replay.StatusInvariantViolated || vDrop.New.Invariant != "enriched_delivered_or_dlq" {
			t.Fatalf("expected drop build to violate enriched_delivered_or_dlq, got %s (%s: %s)", vDrop.Verdict, vDrop.New.Invariant, vDrop.Detail)
		}
	})

	t.Run("retry_scope_in_process_and_sinks_payload_consistency_across_diff_variants", func(t *testing.T) {
		// Healthy baseline journal with a redis:zadd gateway call so VerifyWith
		// runs verifyHealthyBaselineFaults (in_process_retry fault variants).
		healthyJ := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub:1"}`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"t1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
		)

		makeHandler := func(useProgress bool) func() kavach.Handler {
			return func() kavach.Handler {
				emitted := map[string]bool{}
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					var ev struct {
						TxID   string `json:"transaction_id"`
						Amount int    `json:"amount"`
					}
					if err := json.Unmarshal(in.Data, &ev); err != nil {
						return err
					}
					if !useProgress || !emitted[ev.TxID] {
						env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q,"amount":%d,"ingested_at":"t1"}`, ev.TxID, ev.Amount)))
						env.Emit("kafka:events_charged_in_advance", []byte(fmt.Sprintf(`{"transaction_id":%q,"amount":%d}`, ev.TxID, ev.Amount)))
						emitted[ev.TxID] = true
					}
					if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"sub:1"}`)); err != nil {
						return err
					}
					return nil
				})
			}
		}

		sinks := map[string]kconfig.SinkSpec{
			"kafka:events_charged_in_advance": {
				Delivery:   kconfig.DeliveryAtLeastOnce,
				Idempotent: true,
				DedupKey:   "$.transaction_id",
			},
		}
		rules := []kconfig.InvariantRule{
			{
				Name:       "no_in_process_dup",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_charged_in_advance",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeInProcess,
			},
			{
				Name:                     "enriched_consistent",
				Kind:                     kconfig.KindAtLeastOnceEmit,
				Sink:                     "kafka:events_enriched",
				Key:                      "$.transaction_id",
				ConsistentPayloadOnRetry: true,
				IgnoreFields:             []string{"$.ingested_at"},
			},
		}

		// Old handler (no Progress) fails in_process_retry fault variants; new handler (Progress) passes -> StatusFixed!
		vFixed, err := replay.Verify(healthyJ, makeHandler(false), makeHandler(true), replay.VerifyOptions{
			MinVariants: 1,
			Regressions: -1,
			Invariants:  rules,
			Sinks:       sinks,
		})
		if err != nil {
			t.Fatalf("Verify in_process_retry failed: %v", err)
		}
		if vFixed.Status != replay.StatusFixed || vFixed.Reproducing < 1 {
			t.Fatalf("expected StatusFixed with >=1 reproducing in_process_retry variant, got %s (repro=%d detail=%s)", vFixed.Verdict, vFixed.Reproducing, vFixed.Detail)
		}

		// Broker-duplicate variant (KindDuplicate) with identical payload MUST pass retry_scope: in_process;
		// divergent payload on an idempotent sink MUST be caught as non_idempotent_duplicate!
		dupJ := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Seq: 2, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
		)
		dupJ.Header.Meta.Variant = &journal.Variant{ID: 1, Kind: replay.KindDuplicate, Mutation: "input seq 1 delivered twice"}

		samePayloadReplay := func(*journal.Journal) (*replay.Result, error) {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{Seq: 1, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"t1"}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
					}},
					{Seq: 2, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"t2"}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
					}},
				},
			}, nil
		}
		vDupOK, err := replay.VerifyWith(dupJ, samePayloadReplay, samePayloadReplay, replay.VerifyOptions{
			MinVariants: -1,
			Invariants:  rules,
			Sinks:       sinks,
		})
		if err != nil {
			t.Fatalf("VerifyWith broker duplicate OK failed: %v", err)
		}
		if !vDupOK.Passed() {
			t.Fatalf("broker duplicate with identical payload should pass retry_scope=in_process, got %s (%s)", vDupOK.Verdict, vDupOK.Detail)
		}

		divergentPayloadReplay := func(*journal.Journal) (*replay.Result, error) {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{Seq: 1, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"t1"}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
					}},
					{Seq: 2, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100,"ingested_at":"t2"}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":999}`)},
					}},
				},
			}, nil
		}
		vDupBad, err := replay.VerifyWith(dupJ, samePayloadReplay, divergentPayloadReplay, replay.VerifyOptions{
			MinVariants: -1,
			Invariants:  rules,
			Sinks:       sinks,
		})
		if err != nil {
			t.Fatalf("VerifyWith broker duplicate divergent failed: %v", err)
		}
		if vDupBad.Status != replay.StatusInvariantViolated || vDupBad.New.Invariant != "non_idempotent_duplicate" {
			t.Fatalf("broker duplicate with divergent payload should fail non_idempotent_duplicate, got %s (%s: %s)", vDupBad.Verdict, vDupBad.New.Invariant, vDupBad.Detail)
		}

		// Journal with explicit kafka:control rebalance: pre-rebalance in-process duplicate MUST still fail!
		rebalPreDupJ := makeSyntheticJournal(
			journal.Record{Seq: 1, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Seq: 2, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Seq: 3, Source: "kafka:control", Data: []byte(`{"op":"rebalance","topic":"events","partition":0}`)},
			journal.Record{Seq: 4, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
		)
		preDupReplay := func(*journal.Journal) (*replay.Result, error) {
			return &replay.Result{
				Status: replay.StatusOK,
				Steps: []replay.StepResult{
					{Seq: 1, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
					}},
					{Seq: 2, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
					}},
					{Seq: 3},
					{Seq: 4, Outputs: []kavach.Output{
						{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
						{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx1","amount":100}`)},
					}},
				},
			}, nil
		}
		vPreDup, err := replay.VerifyWith(rebalPreDupJ, preDupReplay, preDupReplay, replay.VerifyOptions{
			MinVariants: -1,
			Invariants:  rules,
			Sinks:       sinks,
		})
		if err != nil {
			t.Fatalf("VerifyWith pre-rebalance duplicate failed: %v", err)
		}
		if vPreDup.Status != replay.StatusInvariantViolated || vPreDup.New.Invariant != "no_in_process_dup" || vPreDup.Seq == nil || *vPreDup.Seq != 2 {
			t.Fatalf("expected pre-rebalance in-process duplicate at seq 2 to fail no_in_process_dup, got %s (%s seq=%v)", vPreDup.Verdict, vPreDup.New.Invariant, vPreDup.Seq)
		}
	})

	t.Run("verify_healthy_baseline_interleaves_batch_commit_advance_and_respects_exclude", func(t *testing.T) {
		// Healthy 3-step Kafka baseline with redis:zadd gateway calls on the same partition
		// so verifyHealthyBaselineFaults generates BOTH gateway_fault AND batch_commit_advance
		// (Variants A/B/C) bundles and interleaves them with unique sequential variant IDs.
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx0"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub:0"}`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx0"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 1, 0)},

			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub:1"}`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx1"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 2, 1)},

			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:2", Data: []byte(`{"transaction_id":"tx2"}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub:2"}`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx2"}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: makeCommitJSON("events", 0, 3, 2)},
		)

		// Handler supporting single-record kafka:events, kafka-batch:events, and kafka:control rebalance.
		// When pauseAndRetry == false (pre-#894), partial failure commits prefix without pausing/rewinding.
		// When pauseAndRetry == true (#894), partial failure pauses, keeps Progress, retries in-place on next poll, resumes, and drains.
		makeConsumerHandler := func(pauseAndRetry bool) func() kavach.Handler {
			return func() kavach.Handler {
				type rec struct {
					offset int64
					txID   string
				}
				var paused bool
				var pending []rec
				var fetchCursor int64
				var committedOffset int64
				emitted := map[string]bool{}
				parseBatch := func(in kavach.Input) []rec {
					if strings.HasPrefix(in.Source, "kafka-batch:") {
						var items []struct {
							Offset   int64  `json:"offset"`
							ValueB64 string `json:"value_b64"`
						}
						if err := json.Unmarshal(in.Data, &items); err == nil {
							out := make([]rec, 0, len(items))
							for _, it := range items {
								raw, _ := base64.StdEncoding.DecodeString(it.ValueB64)
								var body struct {
									TxID string `json:"transaction_id"`
								}
								_ = json.Unmarshal(raw, &body)
								out = append(out, rec{offset: it.Offset, txID: body.TxID})
							}
							return out
						}
					}
					var body struct {
						TxID string `json:"transaction_id"`
					}
					_ = json.Unmarshal(in.Data, &body)
					var off int64
					if _, after, ok := strings.Cut(in.Position, ":"); ok {
						_, _ = fmt.Sscanf(after, "%d", &off)
					}
					return []rec{{offset: off, txID: body.TxID}}
				}

				processBatch := func(env kavach.Env, batch []rec) error {
					var lastOK *rec
					var failed []rec
					for i := range batch {
						r := batch[i]
						if !pauseAndRetry || !emitted[r.txID] {
							env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q}`, r.txID)))
							emitted[r.txID] = true
						}
						req := []byte(fmt.Sprintf(`{"cmd":"ZADD","key":"sub:%d"}`, r.offset))
						if _, err := env.Query("redis:zadd", req); err != nil {
							failed = append(failed, batch[i:]...)
							break
						}
						if len(failed) == 0 {
							rr := r
							lastOK = &rr
						}
					}
					if len(failed) > 0 {
						if pauseAndRetry {
							if !paused {
								env.Emit("kafka:pause", makePauseJSON("events", 0))
								paused = true
							}
							pending = failed
						}
						if lastOK != nil {
							if lastOK.offset+1 > committedOffset {
								committedOffset = lastOK.offset + 1
							}
							env.Emit("kafka:commit", makeCommitJSON("events", 0, lastOK.offset+1, lastOK.offset))
						}
						return nil
					}
					if lastOK != nil {
						// Check optional kafka:commit gateway (returns error only when injected).
						if _, err := env.Query("kafka:commit", makeCommitJSON("events", 0, lastOK.offset+1, lastOK.offset)); err != nil && !strings.Contains(err.Error(), "no recorded response") {
							return nil
						}
						if lastOK.offset+1 > committedOffset {
							committedOffset = lastOK.offset + 1
						}
						env.Emit("kafka:commit", makeCommitJSON("events", 0, lastOK.offset+1, lastOK.offset))
					}
					return nil
				}

				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					if in.Source == "kafka:control" {
						// Rebalance resets in-memory paused batch, Progress, and FetchCursor = CommittedOffset.
						paused = false
						pending = nil
						emitted = map[string]bool{}
						fetchCursor = committedOffset
						return nil
					}
					rawIncoming := parseBatch(in)
					var incoming []rec
					for _, r := range rawIncoming {
						if !pauseAndRetry || r.offset >= fetchCursor {
							incoming = append(incoming, r)
						}
					}
					if pauseAndRetry && paused && len(pending) > 0 {
						toRetry := pending
						pending = nil
						if err := processBatch(env, toRetry); err != nil {
							return err
						}
						if len(pending) == 0 {
							env.Emit("kafka:resume", makePauseJSON("events", 0))
							paused = false
						} else {
							return nil
						}
					}
					if len(incoming) == 0 {
						return nil
					}
					for _, r := range incoming {
						if r.offset+1 > fetchCursor {
							fetchCursor = r.offset + 1
						}
					}
					return processBatch(env, incoming)
				})
			}
		}

		rules := []kconfig.InvariantRule{
			{
				Name:   "enriched_before_zadd",
				Kind:   kconfig.KindCausalOrder,
				Before: "kafka:events_enriched",
				After:  []string{"redis:zadd"},
			},
			{
				Name:             "no_skipped_uncommitted_offset",
				Kind:             kconfig.KindOffsetSafety,
				Source:           "kafka:events",
				CommitSink:       "kafka:commit",
				RetryContainment: kconfig.RetryContainmentRewindOrPause,
			},
			{
				Name:                     "enriched_at_least_once",
				Kind:                     kconfig.KindAtLeastOnceEmit,
				Sink:                     "kafka:events_enriched",
				Key:                      "$.transaction_id",
				ConsistentPayloadOnRetry: true,
			},
			{
				Name:       "no_in_process_dup",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_enriched",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeInProcess,
			},
		}
		sinks := map[string]kconfig.SinkSpec{
			"kafka:events_enriched": {
				Delivery:   kconfig.DeliveryAtLeastOnce,
				Idempotent: true,
				DedupKey:   "$.transaction_id",
			},
		}

		// 1. Default verifyHealthyBaselineFaults interleaves batch_commit_advance + gateway_fault.
		v, err := replay.Verify(j, makeConsumerHandler(false), makeConsumerHandler(true), replay.VerifyOptions{
			MinVariants: 2,
			Invariants:  rules,
			Sinks:       sinks,
		})
		if err != nil {
			t.Fatalf("Verify with batch_commit_advance failed: %v", err)
		}
		if v.Status != replay.StatusFixed {
			t.Fatalf("expected StatusFixed across interleaved gateway_fault + batch_commit_advance, got %s (%s)", v.Verdict, v.Detail)
		}
		if v.ReproducingByKind[replay.KindBatchCommitAdvance] == 0 {
			t.Fatalf("expected reproducing batch_commit_advance variants, got ReproducingByKind=%+v", v.ReproducingByKind)
		}
		sawBatch, sawGW := false, false
		for idx, vc := range v.Variants {
			if vc.ID != idx+1 {
				t.Fatalf("expected sequential variant ID %d, got %d", idx+1, vc.ID)
			}
			if vc.Kind == replay.KindBatchCommitAdvance {
				sawBatch = true
			}
			if vc.Kind == replay.KindGatewayFault {
				sawGW = true
			}
		}
		if !sawBatch || !sawGW {
			t.Fatalf("expected interleaved gateway_fault (%v) and batch_commit_advance (%v) variants", sawGW, sawBatch)
		}

		// 2. ExcludeKinds: [batch_commit_advance] (--without batch_commit_advance) omits all batch_commit_advance variants.
		vNoBatch, err := replay.Verify(j, makeConsumerHandler(false), makeConsumerHandler(true), replay.VerifyOptions{
			MinVariants:  1,
			ExcludeKinds: []string{replay.KindBatchCommitAdvance},
			Invariants:   rules,
			Sinks:        sinks,
		})
		if err != nil {
			t.Fatalf("Verify --without batch_commit_advance failed: %v", err)
		}
		for _, vc := range vNoBatch.Variants {
			if vc.Kind == replay.KindBatchCommitAdvance {
				t.Fatalf("unexpected batch_commit_advance variant when excluded: %+v", vc)
			}
		}
	})
}
