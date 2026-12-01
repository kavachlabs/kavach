package replay_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type testBatchRec struct {
	Offset      int64             `json:"offset"`
	Partition   *int32            `json:"partition,omitempty"`
	KeyB64      string            `json:"key_b64,omitempty"`
	ValueB64    string            `json:"value_b64,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	TimestampMS int64             `json:"timestamp_ms,omitempty"`
}

func encodeBatchStep(topic string, partition int32, recs []testBatchRec) journal.Record {
	data, _ := json.Marshal(recs)
	first, last := recs[0].Offset, recs[0].Offset
	for _, r := range recs[1:] {
		if r.Offset < first {
			first = r.Offset
		}
		if r.Offset > last {
			last = r.Offset
		}
	}
	return journal.Record{
		Type:     journal.TypeInput,
		Source:   "kafka-batch:" + topic,
		Position: fmt.Sprintf("%d:%d-%d", partition, first, last),
		Data:     data,
	}
}

func makeBatchRec(offset int64, payload string) testBatchRec {
	return testBatchRec{
		Offset:   offset,
		ValueB64: base64.StdEncoding.EncodeToString([]byte(payload)),
	}
}

func decodeBatchStep(t *testing.T, data []byte) []testBatchRec {
	t.Helper()
	var out []testBatchRec
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode kafka-batch data %s: %v", data, err)
	}
	return out
}

func TestBatchCommitAdvanceVariantsGenerationAndOptOut(t *testing.T) {
	// Single-record kafka:<topic> capsule with 3 consecutive steps on partition 0.
	jSingle := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"transaction_id":"tx-10"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub","args":["sub",1,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10"}`)},

		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:11", Data: []byte(`{"transaction_id":"tx-11"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub","args":["sub",2,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-11"}`)},

		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:12", Data: []byte(`{"transaction_id":"tx-12"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub","args":["sub",3,"tx-12"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-12"}`)},
	)

	vs, err := replay.BatchCommitAdvanceVariants(jSingle, 16)
	if err != nil {
		t.Fatalf("BatchCommitAdvanceVariants: %v", err)
	}
	if len(vs) < 3 {
		t.Fatalf("expected >= 3 batch_commit_advance variants (A, B, C), got %d", len(vs))
	}

	var sawA, sawB, sawC bool
	for _, vj := range vs {
		v := vj.Header.Meta.Variant
		if v == nil || v.Kind != replay.KindBatchCommitAdvance {
			t.Fatalf("unexpected variant meta: %+v", v)
		}
		var inputs []journal.Record
		var gateways []journal.Record
		for _, r := range vj.Records {
			if r.Type == journal.TypeInput {
				inputs = append(inputs, r)
			}
			if r.Type == journal.TypeGateway {
				gateways = append(gateways, r)
			}
		}
		switch {
		case strings.Contains(v.Mutation, "partial_batch_fail_then_next_batch"):
			sawA = true
			// Expect a 2-record kafka-batch:events step followed by clean next batch [r_3] with NO rebalance.
			foundTwoRec := false
			for _, in := range inputs {
				if in.Source == "kafka:control" {
					t.Errorf("Variant A must not contain rebalance control step: %s", v.Mutation)
				}
				if in.Source == "kafka-batch:events" {
					recs := decodeBatchStep(t, in.Data)
					if len(recs) == 2 && in.Position == fmt.Sprintf("0:%d-%d", recs[0].Offset, recs[1].Offset) {
						foundTwoRec = true
					}
				}
			}
			if !foundTwoRec {
				t.Errorf("Variant A missing grouped 2-record kafka-batch step: %+v", inputs)
			}
			hasErrGW := false
			for _, g := range gateways {
				if g.Gateway == "redis:zadd" && g.Error != "" {
					hasErrGW = true
				}
			}
			if !hasErrGW {
				t.Errorf("Variant A missing injected redis:zadd fault")
			}

		case strings.Contains(v.Mutation, "partial_batch_fail_then_rebalance"):
			sawB = true
			sawCtrl := false
			for _, in := range inputs {
				if in.Source == "kafka:control" && strings.Contains(string(in.Data), `"rebalance"`) {
					sawCtrl = true
				}
			}
			if !sawCtrl {
				t.Errorf("Variant B missing kafka:control rebalance step: %+v", inputs)
			}
			lastIn := inputs[len(inputs)-1]
			if lastIn.Source != "kafka-batch:events" {
				t.Errorf("Variant B final step = %q, want kafka-batch:events redelivery", lastIn.Source)
			}
			if recs := decodeBatchStep(t, lastIn.Data); len(recs) != 1 {
				t.Errorf("Variant B should redeliver single uncommitted record, got %d", len(recs))
			}

		case strings.Contains(v.Mutation, "commit_fault_then_rebalance"):
			sawC = true
			hasCommitFault := false
			for _, g := range gateways {
				if g.Gateway == "kafka:commit" && g.Error != "" {
					hasCommitFault = true
				}
			}
			if !hasCommitFault {
				t.Errorf("Variant C missing injected kafka:commit gateway fault")
			}
			sawCtrl := false
			for _, in := range inputs {
				if in.Source == "kafka:control" && strings.Contains(string(in.Data), `"rebalance"`) {
					sawCtrl = true
				}
			}
			if !sawCtrl {
				t.Errorf("Variant C missing kafka:control rebalance step")
			}
		}
	}
	if !sawA || !sawB || !sawC {
		t.Fatalf("missing schedule variants: sawA=%v sawB=%v sawC=%v", sawA, sawB, sawC)
	}

	// Verify --without batch_commit_advance opts out completely.
	excluded, err := replay.BatchCommitAdvanceVariantsWithOptions(jSingle, 16, replay.FaultVariantOptions{
		ExcludeKinds: []string{replay.KindBatchCommitAdvance},
	})
	if err != nil {
		t.Fatalf("ExcludeKinds: %v", err)
	}
	if len(excluded) != 0 {
		t.Fatalf("expected 0 variants when excluding %s, got %d", replay.KindBatchCommitAdvance, len(excluded))
	}
}

// simConsumerMode models pre-#894 (silent commit-past-failed) vs #894
// (PauseFetchPartitions + prefix commit + in-place Progress retry).
type simConsumerMode int

const (
	simPre894 simConsumerMode = iota
	simPR894
)

type simConsumer struct {
	mode      simConsumerMode
	cursor    int64
	committed int64
	hasCommit bool
	paused    bool
	held      []testBatchRec
	// Pattern B in-place batch progress (cleared on rebalance).
	activeBatch []testBatchRec
	progress    map[int64]uint8 // bit 1 = enriched, bit 2 = flagged
}

func newSimConsumer(mode simConsumerMode) func() kavach.Handler {
	return func() kavach.Handler {
		return &simConsumer{
			mode:     mode,
			progress: map[int64]uint8{},
		}
	}
}

func (c *simConsumer) decodeInput(in kavach.Input) (recs []testBatchRec, isRebalance bool) {
	if in.Source == "kafka:control" {
		if strings.Contains(string(in.Data), `"rebalance"`) {
			return nil, true
		}
		return nil, false
	}
	if strings.HasPrefix(in.Source, "kafka-batch:") {
		_ = json.Unmarshal(in.Data, &recs)
		return recs, false
	}
	// Single-record kafka:<topic>
	var off int64
	if _, oStr, ok := strings.Cut(in.Position, ":"); ok {
		fmt.Sscanf(oStr, "%d", &off)
	}
	return []testBatchRec{makeBatchRec(off, string(in.Data))}, false
}

func (c *simConsumer) processBatch(env kavach.Env, batch []testBatchRec) error {
	const (
		stepEnriched uint8 = 1 << 0
		stepFlagged  uint8 = 1 << 1
	)
	var succeeded []int64
	var firstFailedIdx = -1

	for i, r := range batch {
		raw, _ := base64.StdEncoding.DecodeString(r.ValueB64)
		var ev struct {
			TxID string `json:"transaction_id"`
		}
		_ = json.Unmarshal(raw, &ev)
		if ev.TxID == "" {
			ev.TxID = fmt.Sprintf("tx-%d", r.Offset)
		}

		// Causal order: kafka:events_enriched BEFORE redis:zadd.
		if c.progress[r.Offset]&stepEnriched == 0 {
			env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q,"offset":%d}`, ev.TxID, r.Offset)))
			if c.mode == simPR894 {
				c.progress[r.Offset] |= stepEnriched
			}
		}
		if c.progress[r.Offset]&stepFlagged == 0 {
			req := fmt.Sprintf(`{"cmd":"ZADD","key":"subscription_refreshed_v2","transaction_id":%q,"args":["subscription_refreshed_v2",1,%q]}`, ev.TxID, ev.TxID)
			if _, err := env.Query("redis:zadd", []byte(req)); err != nil {
				if firstFailedIdx == -1 {
					firstFailedIdx = i
				}
				continue
			}
			if c.mode == simPR894 {
				c.progress[r.Offset] |= stepFlagged
			}
		}
		succeeded = append(succeeded, r.Offset)
	}

	// Prefix commit: commit contiguous completed records strictly before firstFailedIdx.
	var prefix []int64
	if firstFailedIdx == -1 {
		prefix = succeeded
	} else {
		for _, off := range succeeded {
			if off < batch[firstFailedIdx].Offset {
				prefix = append(prefix, off)
			}
		}
	}

	if firstFailedIdx != -1 {
		if c.mode == simPR894 && !c.paused {
			c.paused = true
			c.activeBatch = append([]testBatchRec(nil), batch[firstFailedIdx:]...)
			env.Emit("kafka:pause", []byte(`{"topic":"events","partitions":[0]}`))
		}
		if len(prefix) > 0 {
			if err := c.commit(env, prefix); err != nil {
				return err
			}
		}
		return errors.New("retryable batch failure")
	}

	if len(prefix) > 0 {
		if err := c.commit(env, prefix); err != nil {
			return err
		}
	}
	if c.mode == simPR894 && c.paused {
		c.paused = false
		c.activeBatch = nil
		env.Emit("kafka:resume", []byte(`{"topic":"events","partitions":[0]}`))
	}
	return nil
}

type testCommitPayload struct {
	Topic           string  `json:"topic"`
	Partition       int32   `json:"partition"`
	CommittedOffset int64   `json:"committed_offset"`
	RecordOffsets   []int64 `json:"record_offsets"`
}

func (c *simConsumer) commit(env kavach.Env, offsets []int64) error {
	maxOff := offsets[len(offsets)-1]
	nextOff := maxOff + 1
	req := fmt.Sprintf(`{"topic":"events","partition":0,"committed_offset":%d}`, nextOff)
	if _, err := env.Query("kafka:commit", []byte(req)); err != nil {
		if !strings.Contains(err.Error(), "no recorded response") {
			if c.mode == simPR894 && !c.paused {
				// Pause partition on commit fault so subsequent polls cannot
				// commit past uncommitted offsets before rebalance/retry.
				c.paused = true
				env.Emit("kafka:pause", []byte(`{"topic":"events","partitions":[0]}`))
			}
			return err
		}
	}
	if nextOff > c.committed {
		c.committed = nextOff
	}
	c.hasCommit = true
	payload, _ := json.Marshal(testCommitPayload{
		Topic:           "events",
		Partition:       0,
		CommittedOffset: c.committed,
		RecordOffsets:   offsets,
	})
	env.Emit("kafka:commit", payload)
	return nil
}

func (c *simConsumer) Handle(env kavach.Env, in kavach.Input) error {
	recs, isRebal := c.decodeInput(in)
	if isRebal {
		// Partition revocation resets cursor to CommittedOffset and clears
		// in-memory Pattern B RecordBatch / Progress.
		c.paused = false
		c.held = nil
		c.activeBatch = nil
		c.progress = map[int64]uint8{}
		if c.hasCommit {
			c.cursor = c.committed
		} else {
			c.cursor = 0
		}
		return nil
	}

	if c.paused {
		// Pattern B (#894): hold incoming batch and auto-retry activeBatch in-place.
		c.held = append(c.held, recs...)
		if err := c.processBatch(env, c.activeBatch); err != nil {
			return err
		}
		// Resumed: drain held records cleanly.
		toDrain := c.held
		c.held = nil
		if len(toDrain) > 0 {
			for _, r := range toDrain {
				if r.Offset >= c.cursor {
					c.cursor = r.Offset + 1
				}
			}
			return c.processBatch(env, toDrain)
		}
		return nil
	}

	var yielded []testBatchRec
	for _, r := range recs {
		if r.Offset >= c.cursor {
			yielded = append(yielded, r)
		}
	}
	if len(yielded) == 0 {
		return nil
	}
	for _, r := range yielded {
		if r.Offset >= c.cursor {
			c.cursor = r.Offset + 1
		}
	}
	return c.processBatch(env, yielded)
}

func TestExploreBatchCommitAdvanceCatchesPre894AndPasses894(t *testing.T) {
	// Healthy 2-batch baseline capsule (Batch 0: offsets [10, 11], Batch 1: offset [12]).
	b0 := encodeBatchStep("events", 0, []testBatchRec{
		makeBatchRec(10, `{"transaction_id":"tx-10"}`),
		makeBatchRec(11, `{"transaction_id":"tx-11"}`),
	})
	b1 := encodeBatchStep("events", 0, []testBatchRec{
		makeBatchRec(12, `{"transaction_id":"tx-12"}`),
	})

	j := hostJournal(nil,
		b0,
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","offset":10}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"subscription_refreshed_v2","transaction_id":"tx-10","args":["subscription_refreshed_v2",1,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-11","offset":11}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"subscription_refreshed_v2","transaction_id":"tx-11","args":["subscription_refreshed_v2",1,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":12,"record_offsets":[10,11]}`)},

		b1,
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-12","offset":12}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"subscription_refreshed_v2","transaction_id":"tx-12","args":["subscription_refreshed_v2",1,"tx-12"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":13,"record_offsets":[12]}`)},
	)

	sinks := map[string]kconfig.SinkSpec{
		"kafka:events_enriched": {
			Delivery:   kconfig.DeliveryAtLeastOnce,
			Idempotent: true,
			DedupKey:   "$.transaction_id",
		},
	}
	rules := []kconfig.InvariantRule{
		{
			Name:                   "no_skipped_uncommitted_offset",
			Kind:                   kconfig.KindOffsetSafety,
			Source:                 "kafka:events",
			CommitSink:             "kafka:commit",
			ForbidCommitPastFailed: kconfig.BoolPtr(true),
			RetryContainment:       kconfig.RetryContainmentRewindOrPause,
		},
		{
			Name:   "enriched_before_redis",
			Kind:   kconfig.KindCausalOrder,
			Before: "kafka:events_enriched",
			After:  []string{"redis:zadd"},
			Key:    "$.transaction_id",
			Scope:  kconfig.ScopeTrace,
		},
		{
			Name:                     "enriched_delivered",
			Kind:                     kconfig.KindAtLeastOnceEmit,
			Sink:                     "kafka:events_enriched",
			Key:                      "$.transaction_id",
			ConsistentPayloadOnRetry: true,
		},
		{
			Name:       "no_in_process_dup_enriched",
			Kind:       kconfig.KindAtMostOnceEmit,
			Sink:       "kafka:events_enriched",
			Key:        "$.transaction_id",
			RetryScope: kconfig.RetryScopeInProcess,
		},
	}

	// 1. Pre-#894 consumer: Explore MUST catch no_skipped_uncommitted_offset via batch_commit_advance!
	repPre, err := replay.Explore([]*journal.Journal{j}, newSimConsumer(simPre894), replay.ExploreOptions{
		Budget:       24,
		Seed:         1,
		Invariants:   rules,
		Sinks:        sinks,
		ExcludeKinds: []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindGatewayFault, replay.KindDuplicate},
	})
	if err != nil {
		t.Fatalf("Explore pre-#894: %v", err)
	}
	if repPre.Passed || repPre.NewFindings == 0 {
		t.Fatalf("pre-#894 should fail with offset_safety finding, got passed=%v findings=%+v", repPre.Passed, repPre.Findings)
	}
	foundOffsetBug := false
	for _, f := range repPre.Findings {
		if strings.Contains(f.Verdict, "no_skipped_uncommitted_offset") && f.Kind == replay.KindBatchCommitAdvance && f.RetryDomain == replay.RetryDomainInProcess {
			foundOffsetBug = true
		}
	}
	if !foundOffsetBug {
		t.Fatalf("expected no_skipped_uncommitted_offset via batch_commit_advance (%s), got findings: %+v", replay.RetryDomainInProcess, repPre.Findings)
	}

	// 2. PR #894 consumer (pause + prefix commit + in-place Progress retry): Explore MUST PASS!
	rep894, err := replay.Explore([]*journal.Journal{j}, newSimConsumer(simPR894), replay.ExploreOptions{
		Budget:       24,
		Seed:         1,
		Invariants:   rules,
		Sinks:        sinks,
		ExcludeKinds: []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindGatewayFault, replay.KindDuplicate},
	})
	if err != nil {
		t.Fatalf("Explore PR #894: %v", err)
	}
	if !rep894.Passed || rep894.NewFindings != 0 {
		t.Fatalf("PR #894 should pass all batch_commit_advance variants (A, B, C), got passed=%v findings=%+v", rep894.Passed, rep894.Findings)
	}
	// Variants B & C trigger benign rebalance/broker duplicate emits on idempotent kafka:events_enriched.
	if rep894.SuppressedDuplicates == 0 || len(rep894.Informational) == 0 {
		t.Fatalf("expected suppressed idempotent duplicates in Informational stats, got suppressed=%d info=%+v", rep894.SuppressedDuplicates, rep894.Informational)
	}
}

func TestExploreDomainScopedSuppressionAndNonIdempotentDuplicate(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"transaction_id":"tx-10","amount":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"k"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","amount":100,"traced_at":"t1"}`)},

		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:11", Data: []byte(`{"transaction_id":"tx-11","amount":200}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"k"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-11","amount":200,"traced_at":"t2"}`)},
	)

	sinks := map[string]kconfig.SinkSpec{
		"kafka:events_enriched": {
			Delivery:   kconfig.DeliveryAtLeastOnce,
			Idempotent: true,
			DedupKey:   "$.transaction_id",
		},
	}

	// 1. Identical payload (modulo ignore_fields: [$.traced_at]) in broker_duplicate /
	// rebalance_redelivery downgrades at_most_once_emit to Informational!
	t.Run("identical payload downgraded to informational", func(t *testing.T) {
		var seqNum int
		h := func() kavach.Handler {
			seqNum = 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if in.Source == "kafka:control" {
					return nil
				}
				recs := []testBatchRec{}
				if strings.HasPrefix(in.Source, "kafka-batch:") {
					_ = json.Unmarshal(in.Data, &recs)
				} else {
					recs = []testBatchRec{makeBatchRec(0, string(in.Data))}
				}
				for _, r := range recs {
					raw, _ := base64.StdEncoding.DecodeString(r.ValueB64)
					var ev struct {
						TxID   string `json:"transaction_id"`
						Amount int    `json:"amount"`
					}
					_ = json.Unmarshal(raw, &ev)
					seqNum++
					// Emit identical business payload; only ignored field traced_at changes.
					env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q,"amount":%d,"traced_at":"t%d"}`, ev.TxID, ev.Amount, seqNum)))
					_, _ = env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"k"}`))
				}
				return nil
			})
		}

		rules := []kconfig.InvariantRule{
			{
				Name: "blanket_at_most_once",
				Kind: kconfig.KindAtMostOnceEmit,
				Sink: "kafka:events_enriched",
				Key:  "$.transaction_id",
			},
			{
				Name:                     "consistent_enriched",
				Kind:                     kconfig.KindAtLeastOnceEmit,
				Sink:                     "kafka:events_enriched",
				Key:                      "$.transaction_id",
				ConsistentPayloadOnRetry: true,
				IgnoreFields:             []string{"$.traced_at"},
			},
		}

		rep, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
			Budget:       16,
			Seed:         1,
			Invariants:   rules,
			Sinks:        sinks,
			ExcludeKinds: []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindGatewayFault, replay.KindBatchCommitAdvance},
		})
		if err != nil {
			t.Fatalf("Explore identical duplicate: %v", err)
		}
		if !rep.Passed || rep.NewFindings != 0 {
			t.Fatalf("expected identical-payload duplicates on idempotent sink to be suppressed, got passed=%v findings=%+v", rep.Passed, rep.Findings)
		}
		if rep.SuppressedDuplicates == 0 || len(rep.Informational) == 0 {
			t.Fatalf("expected Informational suppressed duplicates, got suppressed=%d info=%+v", rep.SuppressedDuplicates, rep.Informational)
		}
		if rep.Informational[0].Code != replay.InformationalSuppressedDuplicate || rep.Informational[0].Sink != "kafka:events_enriched" {
			t.Errorf("unexpected informational entry: %+v", rep.Informational[0])
		}
	})

	// 2. Divergent payload on the SAME dedup_key MUST fail hard as non_idempotent_duplicate!
	t.Run("divergent payload fails hard as non_idempotent_duplicate", func(t *testing.T) {
		h := func() kavach.Handler {
			seen := map[string]int{}
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if in.Source == "kafka:control" {
					return nil
				}
				recs := []testBatchRec{}
				if strings.HasPrefix(in.Source, "kafka-batch:") {
					_ = json.Unmarshal(in.Data, &recs)
				} else {
					recs = []testBatchRec{makeBatchRec(0, string(in.Data))}
				}
				for _, r := range recs {
					raw, _ := base64.StdEncoding.DecodeString(r.ValueB64)
					var ev struct {
						TxID   string `json:"transaction_id"`
						Amount int    `json:"amount"`
					}
					_ = json.Unmarshal(raw, &ev)
					seen[ev.TxID]++
					// Buggy non-idempotent retry: mutates amount on second emit for same transaction_id!
					emittedAmount := ev.Amount * seen[ev.TxID]
					env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q,"amount":%d}`, ev.TxID, emittedAmount)))
					_, _ = env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"k"}`))
				}
				return nil
			})
		}

		rep, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
			Budget:       12,
			Seed:         1,
			Sinks:        sinks,
			ExcludeKinds: []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindGatewayFault, replay.KindBatchCommitAdvance},
		})
		if err != nil {
			t.Fatalf("Explore divergent duplicate: %v", err)
		}
		if rep.Passed || rep.NewFindings == 0 {
			t.Fatalf("divergent duplicate MUST fail hard, got passed=%v findings=%+v", rep.Passed, rep.Findings)
		}
		foundNonIdemp := false
		for _, f := range rep.Findings {
			if strings.Contains(f.Verdict, replay.KindNonIdempotentDuplicate) && strings.Contains(f.Detail, replay.KindNonIdempotentDuplicate) {
				foundNonIdemp = true
			}
		}
		if !foundNonIdemp {
			t.Fatalf("expected non_idempotent_duplicate finding, got %+v", rep.Findings)
		}
	})

	// 3. In-process duplicate under retry_scope: in_process MUST fail hard even when sink is idempotent: true!
	t.Run("in_process_retry duplicate fails hard on retry_scope in_process", func(t *testing.T) {
		h := func() kavach.Handler {
			n := 0
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var ev struct {
					TxID   string `json:"transaction_id"`
					Amount int    `json:"amount"`
				}
				_ = json.Unmarshal(in.Data, &ev)
				n++
				// Buggy handler emits BEFORE fallible redis:zadd with no Progress checkpoint ->
				// duplicates on in-process gateway_fault redelivery!
				env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q,"amount":%d,"traced_at":"t%d"}`, ev.TxID, ev.Amount, n)))
				if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"k"}`)); err != nil {
					return err
				}
				return nil
			})
		}

		rules := []kconfig.InvariantRule{
			{
				Name:       "no_in_process_dup",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_enriched",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeInProcess,
			},
		}

		rep, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
			Budget:       12,
			Seed:         1,
			Invariants:   rules,
			Sinks:        sinks,
			ExcludeKinds: []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindDuplicate, replay.KindBatchCommitAdvance},
		})
		if err != nil {
			t.Fatalf("Explore in_process_retry: %v", err)
		}
		if rep.Passed || rep.NewFindings == 0 {
			t.Fatalf("in_process duplicate MUST fail hard under retry_scope: in_process, got passed=%v findings=%+v", rep.Passed, rep.Findings)
		}
		if !strings.Contains(rep.Findings[0].Verdict, "no_in_process_dup") {
			t.Fatalf("expected no_in_process_dup violation, got %+v", rep.Findings[0])
		}
	})
}

func TestExploreRebaseTimestamps(t *testing.T) {
	recorded := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	replayNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	j := agedJournal(recorded.Format(time.RFC3339), nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx-1","ingested_at":"2026-11-25T11:55:00Z"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-1","ingested_at":"2026-11-25T11:55:00Z"}`)},
	)

	h := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var ev struct {
				TxID       string `json:"transaction_id"`
				IngestedAt string `json:"ingested_at"`
			}
			if err := json.Unmarshal(in.Data, &ev); err != nil {
				return err
			}
			ts, err := time.Parse(time.RFC3339, ev.IngestedAt)
			if err != nil {
				return err
			}
			if replayNow.Sub(ts) >= 12*time.Hour {
				env.Emit("kafka:events_dead_letter", []byte(`{"transaction_id":"tx-1","failed_at":"`+replayNow.Format(time.RFC3339)+`"}`))
				return nil
			}
			env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(`{"transaction_id":%q,"ingested_at":%q}`, ev.TxID, ev.IngestedAt)))
			return nil
		})
	}

	// Without RebaseTimestamps: baseline diverges to DLQ and emits clock_rot_warning.
	repRot, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
		Budget:       4,
		NoShrink:     true,
		Now:          fixedClock(replayNow),
		ExcludeKinds: []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindDuplicate, replay.KindGatewayFault, replay.KindBatchCommitAdvance},
	})
	if err != nil {
		t.Fatalf("Explore without rebase: %v", err)
	}
	if repRot.Passed || !hasWarningCode(repRot.Warnings, replay.WarningClockRot) {
		t.Fatalf("without rebase expected failure + clock_rot_warning, got passed=%v warnings=%+v", repRot.Passed, repRot.Warnings)
	}

	// With RebaseTimestamps: passes cleanly with 0 clock_rot_warning and original j untouched!
	repOK, err := replay.Explore([]*journal.Journal{j}, h, replay.ExploreOptions{
		Budget:           4,
		NoShrink:         true,
		RebaseTimestamps: true,
		Now:              fixedClock(replayNow),
		ExcludeKinds:     []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindDuplicate, replay.KindGatewayFault, replay.KindBatchCommitAdvance},
	})
	if err != nil {
		t.Fatalf("Explore with rebase: %v", err)
	}
	if !repOK.Passed || hasWarningCode(repOK.Warnings, replay.WarningClockRot) {
		t.Fatalf("with rebase expected pass + 0 warnings, got passed=%v findings=%+v warnings=%+v", repOK.Passed, repOK.Findings, repOK.Warnings)
	}
	if j.Header.Meta.RecordedAt != recorded.Format(time.RFC3339) {
		t.Fatalf("original journal RecordedAt was mutated: %q", j.Header.Meta.RecordedAt)
	}
}

func TestShrinkKafkaBatchReducesToMinimalWitness(t *testing.T) {
	// 3-batch trace:
	//   Batch 0 (5 records, offsets 10..14): r10..r12 succeed, r13 fails retryably, r14 succeeds.
	//   Batch 1 (3 records, offsets 15..17): all succeed -> buggy pre-#894 consumer commits past r13!
	//   Batch 2 (2 records, offsets 18..19): trailing unrelated filler batch.
	// To trigger the partial-batch prefix-commit + next-batch skip witness, Batch 0 needs
	// at least one succeeding prefix record + the failing record [r_ok, r_fail] (2 records)
	// and Batch 1 needs 1 succeeding record [r_next] -> minimal witness: 2 steps, 3 records!
	b0 := encodeBatchStep("events", 0, []testBatchRec{
		makeBatchRec(10, `{"transaction_id":"tx-10","extra":"noise-10"}`),
		makeBatchRec(11, `{"transaction_id":"tx-11","extra":"noise-11"}`),
		makeBatchRec(12, `{"transaction_id":"tx-12","extra":"noise-12"}`),
		makeBatchRec(13, `{"transaction_id":"tx-13","fail":true,"extra":"noise-13"}`),
		makeBatchRec(14, `{"transaction_id":"tx-14","extra":"noise-14"}`),
	})
	b1 := encodeBatchStep("events", 0, []testBatchRec{
		makeBatchRec(15, `{"transaction_id":"tx-15","extra":"noise-15"}`),
		makeBatchRec(16, `{"transaction_id":"tx-16","extra":"noise-16"}`),
		makeBatchRec(17, `{"transaction_id":"tx-17","extra":"noise-17"}`),
	})
	b2 := encodeBatchStep("events", 0, []testBatchRec{
		makeBatchRec(18, `{"transaction_id":"tx-18","extra":"noise-18"}`),
		makeBatchRec(19, `{"transaction_id":"tx-19","extra":"noise-19"}`),
	})

	j := hostJournal(nil,
		b0,
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"k","args":["k",1,"tx-13"]}`), Error: "LOADING Redis is loading"},
		b1,
		b2,
	)
	j.Header.Meta.Variant = &journal.Variant{
		ID:       1,
		Kind:     replay.KindBatchCommitAdvance,
		Mutation: "batch_commit_advance (partial_batch_fail_then_next_batch) on kafka-batch:events [0:10-14]",
		Incident: 3,
	}

	// Buggy pre-#894 handler that only exhibits the partial-batch prefix-commit
	// + commit-past-failed bug when Batch 0 has >= 1 succeeding record before the
	// failing record (mirroring findMaxCommitableRecord returning a prefix record)
	// followed by a succeeding next batch.
	buggyHandler := func() kavach.Handler {
		var cursor int64
		var committed int64
		var partialPrefixCommitted bool
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var recs []testBatchRec
			if err := json.Unmarshal(in.Data, &recs); err != nil {
				return err
			}
			var yielded []testBatchRec
			for _, r := range recs {
				if r.Offset >= cursor {
					yielded = append(yielded, r)
				}
			}
			if len(yielded) == 0 {
				return nil
			}
			for _, r := range yielded {
				if r.Offset >= cursor {
					cursor = r.Offset + 1
				}
			}
			var prefix []int64
			failedIdx := -1
			for i, r := range yielded {
				raw, _ := base64.StdEncoding.DecodeString(r.ValueB64)
				var ev struct {
					Fail bool `json:"fail"`
				}
				_ = json.Unmarshal(raw, &ev)
				if ev.Fail {
					if failedIdx == -1 {
						failedIdx = i
					}
					continue
				}
				if failedIdx == -1 {
					prefix = append(prefix, r.Offset)
				}
			}
			if failedIdx != -1 {
				if len(prefix) == 0 {
					// Whole-batch failure pauses cleanly and blocks later batches;
					// only a partial-batch prefix commit triggers the buggy advance!
					cursor = yielded[0].Offset
					env.Emit("kafka:pause", []byte(`{"topic":"events","partitions":[0]}`))
					return errors.New("whole batch failed")
				}
				partialPrefixCommitted = true
				env.Emit("kafka:pause", []byte(`{"topic":"events","partitions":[0]}`))
				committed = prefix[len(prefix)-1] + 1
				payload, _ := json.Marshal(testCommitPayload{
					Topic:           "events",
					Partition:       0,
					CommittedOffset: committed,
					RecordOffsets:   prefix,
				})
				env.Emit("kafka:commit", payload)
				return errors.New("partial batch retryable failure")
			}
			if !partialPrefixCommitted {
				// Partition remained cleanly paused when no partial prefix commit occurred.
				return nil
			}
			lastOff := yielded[len(yielded)-1].Offset
			committed = lastOff + 1
			var offs []int64
			for _, r := range yielded {
				offs = append(offs, r.Offset)
			}
			payload, _ := json.Marshal(map[string]any{
				"topic":            "events",
				"partition":        0,
				"committed_offset": committed,
				"record_offsets":   offs,
			})
			env.Emit("kafka:commit", payload)
			return nil
		})
	}

	rules := []kconfig.InvariantRule{
		{
			Name:                   "no_skipped_uncommitted_offset",
			Kind:                   kconfig.KindOffsetSafety,
			Source:                 "kafka:events",
			CommitSink:             "kafka:commit",
			ForbidCommitPastFailed: kconfig.BoolPtr(true),
			// Only check committed_past_failed (not immediate containment) so
			// shrinking specifically requires Batch 0 [r_ok, r_fail] + Batch 1 [r_next].
			RetryContainment: "",
		},
	}

	sr, err := replay.ShrinkWith(j, func(cj *journal.Journal) (*replay.Result, error) {
		return replay.Run(cj, buggyHandler)
	}, replay.ShrinkOptions{
		Invariants:   rules,
		ShrinkFields: true,
	})
	if err != nil {
		t.Fatalf("ShrinkWith: %v", err)
	}
	if sr.OriginalSteps != 3 || sr.ShrunkSteps != 2 {
		t.Fatalf("expected 3 -> 2 steps, got %d -> %d", sr.OriginalSteps, sr.ShrunkSteps)
	}
	if !sr.MinimizedSteps || !sr.MinimizedBatchRecords {
		t.Fatalf("expected MinimizedSteps=true and MinimizedBatchRecords=true, got %+v", sr)
	}

	// Inspect shrunk batch steps: expect Batch 0 has 2 records [r_ok, r_fail] and
	// Batch 1 has 1 record [r_next] -> total 3 records with updated Positions!
	var shrunkInputs []journal.Record
	for _, r := range sr.Shrunk.Records {
		if r.Type == journal.TypeInput {
			shrunkInputs = append(shrunkInputs, r)
		}
	}
	if len(shrunkInputs) != 2 {
		t.Fatalf("expected 2 shrunk input steps, got %d", len(shrunkInputs))
	}
	recs0 := decodeBatchStep(t, shrunkInputs[0].Data)
	recs1 := decodeBatchStep(t, shrunkInputs[1].Data)
	if len(recs0) != 2 || len(recs1) != 1 {
		t.Fatalf("expected minimal witness [2 records, 1 record] = 3 records total, got [%d, %d]", len(recs0), len(recs1))
	}
	wantPos0 := fmt.Sprintf("0:%d-%d", recs0[0].Offset, recs0[1].Offset)
	wantPos1 := fmt.Sprintf("0:%d-%d", recs1[0].Offset, recs1[0].Offset)
	if shrunkInputs[0].Position != wantPos0 || shrunkInputs[1].Position != wantPos1 {
		t.Errorf("shrunk positions = [%q, %q], want [%q, %q]", shrunkInputs[0].Position, shrunkInputs[1].Position, wantPos0, wantPos1)
	}
	if !sr.MinimizedFields {
		t.Errorf("expected ShrinkFields to also prune unused JSON fields inside value_b64")
	}

	// Replaying the shrunk journal MUST reproduce the exact violation.
	recheck, err := replay.RunWith(sr.Shrunk, buggyHandler, replay.Options{Invariants: rules})
	if err != nil {
		t.Fatalf("recheck RunWith: %v", err)
	}
	if recheck.Status != replay.StatusInvariantViolated || recheck.Invariant != "no_skipped_uncommitted_offset" {
		t.Fatalf("shrunk journal did not reproduce violation: got %s (%s)", recheck, recheck.Detail)
	}
}

func TestBatchCommitAdvanceStripsRecordedCommitsAndCarriesFullBatchRetryReads(t *testing.T) {
	// Baseline capsule recorded with v0.5 WrapCommitLoop where EVERY step
	// records a healthy kafka:commit gateway call alongside keyed pg:select
	// and redis:zadd calls.
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-a","org":"org-a"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"org":"org-a"}`), Response: []byte(`{"sub":"sub-a"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"refresh"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "kafka:commit", Request: []byte(`[{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}]`), Response: []byte(`[{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-a","sub":"sub-a"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}`)},

		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx-b","org":"org-b"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"org":"org-b"}`), Response: []byte(`{"sub":"sub-b"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"refresh"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "kafka:commit", Request: []byte(`[{"topic":"events","partition":0,"committed_offset":2,"record_offsets":[1]}]`), Response: []byte(`[{"topic":"events","partition":0,"committed_offset":2,"record_offsets":[1]}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-b","sub":"sub-b"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":2,"record_offsets":[1]}`)},
	)

	vs, err := replay.BatchCommitAdvanceVariants(j, 16)
	if err != nil {
		t.Fatalf("BatchCommitAdvanceVariants: %v", err)
	}

	var checkedC, checkedB bool
	for _, vj := range vs {
		mut := vj.Header.Meta.Variant.Mutation
		switch {
		case strings.Contains(mut, "commit_fault_then_rebalance"):
			checkedC = true
			// Split into per-input-step slices so healthy prefix steps are
			// checked separately from the faulted batch step and redelivery step.
			type stepRecs struct {
				in  journal.Record
				gws []journal.Record
			}
			var steps []stepRecs
			for _, r := range vj.Records {
				if r.Type == journal.TypeInput {
					steps = append(steps, stepRecs{in: r})
				} else if r.Type == journal.TypeGateway && len(steps) > 0 {
					steps[len(steps)-1].gws = append(steps[len(steps)-1].gws, r)
				}
			}
			if len(steps) < 3 {
				t.Fatalf("Variant C expected >= 3 steps, got %d: %s", len(steps), mut)
			}
			faultStep := steps[len(steps)-3]
			redeliverStep := steps[len(steps)-1]
			// Healthy recorded kafka:commit records MUST be stripped from the
			// faulted batch step so ONLY the single injected commit fault exists.
			healthyCommitGWs := 0
			faultedCommitGWs := 0
			for _, r := range faultStep.gws {
				if r.Gateway == "kafka:commit" {
					if r.Error == "" {
						healthyCommitGWs++
					} else {
						faultedCommitGWs++
					}
				}
			}
			if healthyCommitGWs != 0 {
				t.Errorf("Variant C faulted step retained %d healthy recorded kafka:commit gateway(s) that would shadow injected commit fault: %s", healthyCommitGWs, mut)
			}
			if faultedCommitGWs != 1 {
				t.Errorf("Variant C faulted step has %d faulted kafka:commit gateway(s), want 1: %s", faultedCommitGWs, mut)
			}
			for _, r := range redeliverStep.gws {
				if r.Gateway == "kafka:commit" {
					t.Errorf("Variant C redelivered step retained stale kafka:commit gateway: %s", mut)
				}
			}

		case strings.Contains(mut, "partial_batch_fail_then_rebalance"):
			checkedB = true
			// Step 3 (redelivery after rebalance) must carry clean reads for BOTH
			// org-a and org-b (with no stale kafka:commit gateway records) so
			// concurrent batch handlers that rewind both records replay cleanly.
			inputIdx := 0
			var step3GWs []journal.Record
			for _, r := range vj.Records {
				if r.Type == journal.TypeInput {
					inputIdx++
					continue
				}
				if inputIdx == 3 && r.Type == journal.TypeGateway {
					step3GWs = append(step3GWs, r)
				}
			}
			var sawOrgA, sawOrgB bool
			zadds := 0
			for _, gw := range step3GWs {
				if gw.Gateway == "kafka:commit" {
					t.Errorf("Variant B step 3 should not contain stale kafka:commit gateway: %s", mut)
				}
				if gw.Gateway == "pg:select" && strings.Contains(string(gw.Request), "org-a") {
					sawOrgA = true
				}
				if gw.Gateway == "pg:select" && strings.Contains(string(gw.Request), "org-b") {
					sawOrgB = true
				}
				if gw.Gateway == "redis:zadd" && gw.Error == "" {
					zadds++
				}
			}
			if !sawOrgA || !sawOrgB || zadds < 2 {
				t.Errorf("Variant B step 3 missing full-batch retry reads (sawOrgA=%v sawOrgB=%v zadds=%d) in %s", sawOrgA, sawOrgB, zadds, mut)
			}
		}
	}
	if !checkedC || !checkedB {
		t.Fatalf("expected both Variant B and Variant C schedules, got checkedB=%v checkedC=%v", checkedB, checkedC)
	}
}

func TestExploreVerifierReviewEdgeCases(t *testing.T) {
	sinks := map[string]kconfig.SinkSpec{
		"kafka:events_enriched": {
			Delivery:   kconfig.DeliveryAtLeastOnce,
			Idempotent: true,
			DedupKey:   "$.transaction_id",
		},
	}

	t.Run("explicit_retry_scope_rebalance_stays_enforced_on_rebalance_redelivery", func(t *testing.T) {
		j := hostJournal(nil,
			encodeBatchStep("events", 0, []testBatchRec{
				makeBatchRec(0, `{"transaction_id":"tx-r1","amount":10}`),
				makeBatchRec(1, `{"transaction_id":"tx-r2","amount":20}`),
			}),
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-r1`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-r2`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-r1","amount":10}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-r2","amount":20}`)},
		)

		// Handler emits kafka:events_enriched before redis:zadd; on rebalance
		// it re-emits the identical payload for tx-r2.
		handler := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if in.Source == "kafka:control" {
					return nil
				}
				var recs []testBatchRec
				if err := json.Unmarshal(in.Data, &recs); err != nil {
					return err
				}
				for _, rec := range recs {
					raw, _ := base64.StdEncoding.DecodeString(rec.ValueB64)
					var ev struct {
						TxID   string `json:"transaction_id"`
						Amount int    `json:"amount"`
					}
					_ = json.Unmarshal(raw, &ev)
					env.Emit("kafka:events_enriched", raw)
					if _, err := env.Query("redis:zadd", []byte(ev.TxID)); err != nil {
						return err
					}
				}
				return nil
			})
		}

		rules := []kconfig.InvariantRule{
			{
				Name:       "no_rebalance_dup",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_enriched",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeRebalance,
			},
		}

		// Variant B (rebalance_redelivery) MUST still fail hard on explicit retry_scope: rebalance
		// even though sinks["kafka:events_enriched"].Idempotent == true.
		repRebal, err := replay.ExploreWith([]*journal.Journal{j}, func(cj *journal.Journal) (*replay.Result, error) {
			return replay.Run(cj, handler)
		}, replay.ExploreOptions{
			Budget:       8,
			Seed:         1,
			Invariants:   rules,
			Sinks:        sinks,
			NoShrink:     true,
			ExcludeKinds: []string{replay.KindClock, replay.KindDrop, replay.KindDuplicate, replay.KindMove, replay.KindField, replay.KindPair, replay.KindGatewayFault},
		})
		if err != nil {
			t.Fatalf("ExploreWith rebalance: %v", err)
		}
		foundRebalRule := false
		for _, f := range repRebal.Findings {
			if f.RetryDomain == replay.RetryDomainRebalance && strings.Contains(f.Verdict, "invariant_violated(no_rebalance_dup)") {
				foundRebalRule = true
			}
		}
		if !foundRebalRule {
			t.Fatalf("expected explicit retry_scope: rebalance rule to fail hard on rebalance_redelivery, got findings=%+v", repRebal.Findings)
		}

		// Pure broker_duplicate (KindDuplicate, no rebalance epoch transition) MUST
		// be skipped cleanly by explicit retry_scope: rebalance.
		repDup, err := replay.ExploreWith([]*journal.Journal{j}, func(cj *journal.Journal) (*replay.Result, error) {
			return replay.Run(cj, handler)
		}, replay.ExploreOptions{
			Budget:       4,
			Seed:         1,
			Invariants:   rules,
			Sinks:        sinks,
			NoShrink:     true,
			ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindClock, replay.KindDrop, replay.KindMove, replay.KindField, replay.KindPair, replay.KindGatewayFault},
		})
		if err != nil {
			t.Fatalf("ExploreWith broker duplicate: %v", err)
		}
		if !repDup.Passed {
			t.Fatalf("expected explicit retry_scope: rebalance to skip non-rebalance broker_duplicate schedules, got findings=%+v", repDup.Findings)
		}
	})

	t.Run("divergent_payload_in_process_retry_and_baseline_fail_hard", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-inproc","amount":100}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-inproc`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-inproc","amount":100}`)},
		)

		// Handler mutates output payload on retry attempt 2 (in_process_retry domain).
		// Note: ZERO declarative invariant rules — ONLY sinks metadata is supplied!
		divergentInProcHandler := func() kavach.Handler {
			attempts := map[string]int{}
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var ev struct {
					TxID   string `json:"transaction_id"`
					Amount int    `json:"amount"`
				}
				_ = json.Unmarshal(in.Data, &ev)
				attempts[ev.TxID]++
				out, _ := json.Marshal(map[string]any{
					"transaction_id": ev.TxID,
					"amount":         ev.Amount + attempts[ev.TxID],
				})
				env.Emit("kafka:events_enriched", out)
				_, err := env.Query("redis:zadd", []byte(ev.TxID))
				return err
			})
		}

		rep, err := replay.ExploreWith([]*journal.Journal{j}, func(cj *journal.Journal) (*replay.Result, error) {
			return replay.Run(cj, divergentInProcHandler)
		}, replay.ExploreOptions{
			Budget:       6,
			Seed:         1,
			Sinks:        sinks,
			ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindClock, replay.KindDrop, replay.KindDuplicate, replay.KindMove, replay.KindField, replay.KindPair},
		})
		if err != nil {
			t.Fatalf("ExploreWith in_process divergent: %v", err)
		}
		if rep.Passed {
			t.Fatalf("expected non_idempotent_duplicate failure on in_process_retry, got Passed=true")
		}
		foundNonIdemp := false
		for _, f := range rep.Findings {
			if strings.Contains(f.Verdict, replay.KindNonIdempotentDuplicate) && f.RetryDomain == replay.RetryDomainInProcess {
				foundNonIdemp = true
			}
		}
		if !foundNonIdemp {
			t.Fatalf("expected finding with %s in %s domain, got %+v", replay.KindNonIdempotentDuplicate, replay.RetryDomainInProcess, rep.Findings)
		}

		// Also check clean baseline divergence when only sinks metadata is provided.
		jBaseDiv := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-base","amount":1}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-base","amount":1}`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-base","amount":2}`)},
		)
		baseDivHandler := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("kafka:events_enriched", []byte(`{"transaction_id":"tx-base","amount":1}`))
				env.Emit("kafka:events_enriched", []byte(`{"transaction_id":"tx-base","amount":2}`))
				return nil
			})
		}
		repBase, err := replay.ExploreWith([]*journal.Journal{jBaseDiv}, func(cj *journal.Journal) (*replay.Result, error) {
			return replay.Run(cj, baseDivHandler)
		}, replay.ExploreOptions{
			Budget: 1,
			Sinks:  sinks,
		})
		if err != nil {
			t.Fatalf("ExploreWith baseline divergent: %v", err)
		}
		if repBase.Passed || len(repBase.Findings) == 0 || !strings.Contains(repBase.Findings[0].Verdict, replay.KindNonIdempotentDuplicate) {
			t.Fatalf("expected clean baseline non_idempotent_duplicate finding, got passed=%v findings=%+v", repBase.Passed, repBase.Findings)
		}
	})

	t.Run("compound_clock_plus_duplicate_is_broker_duplicate_and_incident_retry_domain_persisted", func(t *testing.T) {
		t0 := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC).UnixNano()
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-c1","amount":10}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: t0},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-c1`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-c1","amount":10}`)},

			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx-c2","amount":20}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: t0 + int64(time.Second)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-c2`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-c2","amount":20}`)},
		)

		// Handler checkpoints in-process failed retries (so gateway_fault retries emit
		// kafka:events_enriched strictly once) while cleanly re-emitting identical
		// payloads when an already-completed message arrives again as a broker duplicate.
		handler := func() kavach.Handler {
			inFlightEmitted := map[string]bool{}
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				_ = env.Now()
				var ev struct {
					TxID   string `json:"transaction_id"`
					Amount int    `json:"amount"`
				}
				_ = json.Unmarshal(in.Data, &ev)
				if !inFlightEmitted[ev.TxID] {
					env.Emit("kafka:events_enriched", in.Data)
					inFlightEmitted[ev.TxID] = true
				}
				if _, err := env.Query("redis:zadd", []byte(ev.TxID)); err != nil {
					return err
				}
				delete(inFlightEmitted, ev.TxID)
				return nil
			})
		}

		rules := []kconfig.InvariantRule{
			{
				Name:       "in_process_no_dup",
				Kind:       kconfig.KindAtMostOnceEmit,
				Sink:       "kafka:events_enriched",
				Key:        "$.transaction_id",
				RetryScope: kconfig.RetryScopeInProcess,
			},
		}

		// With clock + duplicate + gateway_fault active (and seeded compound schedules
		// enabled), clock+duplicate compounds MUST classify as broker_duplicate (never
		// empty and never mixed with gateway_fault) so retry_scope: in_process passes!
		rep, err := replay.ExploreWith([]*journal.Journal{j}, func(cj *journal.Journal) (*replay.Result, error) {
			return replay.Run(cj, handler)
		}, replay.ExploreOptions{
			Budget:       40,
			Seed:         7,
			Invariants:   rules,
			Sinks:        sinks,
			ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindDrop, replay.KindMove, replay.KindField, replay.KindPair},
		})
		if err != nil {
			t.Fatalf("ExploreWith compound: %v", err)
		}
		if !rep.Passed {
			t.Fatalf("expected retry_scope: in_process to pass across clock+duplicate compounds and gateway_faults, got findings=%+v", rep.Findings)
		}
		if rep.SuppressedDuplicates == 0 {
			t.Fatalf("expected suppressed broker duplicates from duplicate / clock+duplicate compounds, got 0")
		}

		// Incident-marker journal (incStream): verify RetryDomain is persisted onto
		// ExploreFinding when a gateway_fault incident variant fails.
		jInc := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-inc","amount":5}`)},
			journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-inc`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerError, Message: "transient boom"},
		)
		buggyIncHandler := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				env.Emit("kafka:events_enriched", in.Data)
				_, err := env.Query("redis:zadd", []byte("tx-inc"))
				return err
			})
		}
		repInc, err := replay.ExploreWith([]*journal.Journal{jInc}, func(cj *journal.Journal) (*replay.Result, error) {
			return replay.Run(cj, buggyIncHandler)
		}, replay.ExploreOptions{
			Budget:       12,
			Seed:         1,
			Invariants:   rules,
			Sinks:        sinks,
			ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindClock, replay.KindDrop, replay.KindDuplicate, replay.KindMove, replay.KindField, replay.KindPair},
		})
		if err != nil {
			t.Fatalf("ExploreWith incident stream: %v", err)
		}
		foundPersistedDomain := false
		for _, f := range repInc.Findings {
			if f.Kind == replay.KindGatewayFault && f.RetryDomain == replay.RetryDomainInProcess {
				foundPersistedDomain = true
			}
		}
		if !foundPersistedDomain {
			t.Fatalf("expected incident-stream gateway_fault finding to persist RetryDomain=%q, got %+v", replay.RetryDomainInProcess, repInc.Findings)
		}
	})
}

func TestGenericGatewayFaultSkipsKafkaCommitWhileVariantCExercisesIt(t *testing.T) {
	jMixed := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-1`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "kafka:commit", Request: []byte(`[{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}]`), Response: []byte(`[{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-1"}`)},

		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"transaction_id":"tx-2"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-2`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "kafka:commit", Request: []byte(`[{"topic":"events","partition":0,"committed_offset":2,"record_offsets":[1]}]`), Response: []byte(`[{"topic":"events","partition":0,"committed_offset":2,"record_offsets":[1]}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-2"}`)},
	)

	gwVars, err := replay.BaselineFaultVariantsWithOptions(jMixed, 32, replay.FaultVariantOptions{
		IncludeAmbiguousCommit: true,
		IncludeStaleReads:      true,
	})
	if err != nil {
		t.Fatalf("BaselineFaultVariantsWithOptions: %v", err)
	}
	if len(gwVars) == 0 {
		t.Fatalf("expected generic gateway_fault variants for redis:zadd, got 0")
	}
	for _, vj := range gwVars {
		if strings.Contains(strings.ToLower(vj.Header.Meta.Variant.Mutation), "kafka:commit") {
			t.Errorf("generic gateway_fault unexpectedly targeted kafka:commit: %s", vj.Header.Meta.Variant.Mutation)
		}
		for _, r := range vj.Records {
			if r.Type == journal.TypeGateway && r.Gateway == "kafka:commit" && r.Error != "" {
				t.Errorf("generic gateway_fault injected error into kafka:commit gateway: %s", vj.Header.Meta.Variant.Mutation)
			}
		}
	}

	// Capsule whose ONLY gateway is kafka:commit must produce 0 generic gateway_fault
	// variants (and 0 compound gateway faults in ExploreWith), while Variant C still
	// exercises kafka:commit faults with rebalance + redelivery.
	jCommitOnly := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-only"}`)},
		journal.Record{Type: journal.TypeClock, UnixNanos: time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC).UnixNano()},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "kafka:commit", Request: []byte(`[{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}]`), Response: []byte(`[{"topic":"events","partition":0,"committed_offset":1,"record_offsets":[0]}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-only"}`)},
	)

	onlyGWVars, err := replay.BaselineFaultVariants(jCommitOnly, 16)
	if err != nil {
		t.Fatalf("BaselineFaultVariants(commitOnly): %v", err)
	}
	if len(onlyGWVars) != 0 {
		t.Fatalf("expected 0 generic gateway_fault variants when kafka:commit is the only gateway, got %d", len(onlyGWVars))
	}

	var seenCompoundCommitFault bool
	_, err = replay.ExploreWith([]*journal.Journal{jCommitOnly}, func(cj *journal.Journal) (*replay.Result, error) {
		for _, r := range cj.Records {
			if r.Type == journal.TypeGateway && r.Gateway == "kafka:commit" && r.Error != "" {
				seenCompoundCommitFault = true
			}
		}
		return &replay.Result{Status: replay.StatusOK}, nil
	}, replay.ExploreOptions{
		Budget:       24,
		Seed:         1,
		ExcludeKinds: []string{replay.KindBatchCommitAdvance},
	})
	if err != nil {
		t.Fatalf("ExploreWith(commitOnly): %v", err)
	}
	if seenCompoundCommitFault {
		t.Fatalf("ExploreWith injected a kafka:commit fault outside batch_commit_advance")
	}

	bcaVars, err := replay.BatchCommitAdvanceVariants(jMixed, 16)
	if err != nil {
		t.Fatalf("BatchCommitAdvanceVariants: %v", err)
	}
	sawVariantCCommitFault := false
	for _, vj := range bcaVars {
		if strings.Contains(vj.Header.Meta.Variant.Mutation, "commit_fault_then_rebalance") {
			for _, r := range vj.Records {
				if r.Type == journal.TypeGateway && r.Gateway == "kafka:commit" && r.Error != "" {
					sawVariantCCommitFault = true
				}
			}
		}
	}
	if !sawVariantCCommitFault {
		t.Fatalf("expected batch_commit_advance Variant C to still exercise kafka:commit faults")
	}
}

func TestExploreCollectsScheduleWarnings(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:0", Data: []byte(`{"transaction_id":"tx-w1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`tx-w1`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-w1"}`)},
	)

	calls := 0
	rep, err := replay.ExploreWith([]*journal.Journal{j}, func(cj *journal.Journal) (*replay.Result, error) {
		calls++
		res := &replay.Result{Status: replay.StatusOK}
		if cj.Header.Meta.Variant != nil {
			// Emit the same warning across multiple schedule runs to verify both
			// collection from explored schedules and deduplication.
			res.Warnings = []replay.Warning{
				{
					Code:    replay.WarningClockRot,
					Step:    1,
					Message: "recorded capsule is aged and emitted wall-clock expiry output",
				},
			}
		}
		return res, nil
	}, replay.ExploreOptions{
		Budget:       6,
		Seed:         1,
		ExcludeKinds: []string{replay.KindBatchCommitAdvance, replay.KindClock, replay.KindDrop, replay.KindMove, replay.KindField, replay.KindPair},
	})
	if err != nil {
		t.Fatalf("ExploreWith: %v", err)
	}
	if calls < 2 {
		t.Fatalf("expected baseline + >=1 schedule replay, got %d", calls)
	}
	if len(rep.Warnings) != 1 || rep.Warnings[0].Code != replay.WarningClockRot {
		t.Fatalf("expected 1 deduplicated %s warning from schedule runs, got %+v", replay.WarningClockRot, rep.Warnings)
	}
}
