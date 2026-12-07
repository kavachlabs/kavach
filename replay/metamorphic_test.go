package replay_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type metaEvent struct {
	TxID       string `json:"transaction_id"`
	CustomerID string `json:"customer_id"`
	Amount     int    `json:"amount"`
}

func decodeMetaBatch(in kavach.Input) ([]struct {
	Offset int64
	Event  metaEvent
}, error) {
	if strings.HasPrefix(in.Source, "kafka-batch:") {
		var recs []testBatchRec
		if err := json.Unmarshal(in.Data, &recs); err != nil {
			return nil, err
		}
		out := make([]struct {
			Offset int64
			Event  metaEvent
		}, 0, len(recs))
		for _, r := range recs {
			raw, err := base64.StdEncoding.DecodeString(r.ValueB64)
			if err != nil {
				return nil, err
			}
			var ev metaEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				return nil, err
			}
			out = append(out, struct {
				Offset int64
				Event  metaEvent
			}{Offset: r.Offset, Event: ev})
		}
		return out, nil
	}
	var off int64
	if _, after, ok := strings.Cut(in.Position, ":"); ok {
		_, _ = fmt.Sscanf(after, "%d", &off)
	}
	var ev metaEvent
	if err := json.Unmarshal(in.Data, &ev); err != nil {
		return nil, err
	}
	return []struct {
		Offset int64
		Event  metaEvent
	}{{Offset: off, Event: ev}}, nil
}

// newBatchFramingTestHandler builds an in-process handler for batch_framing_equivalence tests:
//   - wrongBatchDedup: wrongly deduplicates emissions by customer_id within a single batch invocation
//   - wrongBatchCommit: commits first offset instead of last offset when batched
func newBatchFramingTestHandler(wrongBatchDedup, wrongBatchCommit bool) func() kavach.Handler {
	return func() kavach.Handler {
		var seq int
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			recs, err := decodeMetaBatch(in)
			if err != nil {
				return err
			}
			if len(recs) == 0 {
				return nil
			}
			batchSeenCust := map[string]bool{}
			var maxOff int64 = recs[0].Offset
			var recOffs []int64
			for _, item := range recs {
				seq++
				req := fmt.Sprintf(`{"cmd":"ZADD","key":"cust:%s","args":["cust:%s",%d,%q]}`,
					item.Event.CustomerID, item.Event.CustomerID, item.Event.Amount, item.Event.TxID)
				if _, err := env.Query("redis:zadd", []byte(req)); err != nil {
					return err
				}
				if item.Offset > maxOff {
					maxOff = item.Offset
				}
				recOffs = append(recOffs, item.Offset)
				if wrongBatchDedup && batchSeenCust[item.Event.CustomerID] {
					// Buggy cross-batch deduplication by customer_id skips emitting valid distinct tx!
					continue
				}
				batchSeenCust[item.Event.CustomerID] = true
				env.Emit("kafka:events_enriched", []byte(fmt.Sprintf(
					`{"transaction_id":%q,"customer_id":%q,"amount":%d,"processed_at":"step-%d"}`,
					item.Event.TxID, item.Event.CustomerID, item.Event.Amount, seq,
				)))
			}
			commitNext := maxOff + 1
			if wrongBatchCommit && len(recs) > 1 {
				// Buggy batch commit forgets to advance past the first record.
				commitNext = recs[0].Offset + 1
			}
			commitJSON, _ := json.Marshal(struct {
				Topic           string  `json:"topic"`
				Partition       int32   `json:"partition"`
				CommittedOffset int64   `json:"committed_offset"`
				RecordOffsets   []int64 `json:"record_offsets"`
			}{
				Topic:           "events",
				Partition:       0,
				CommittedOffset: commitNext,
				RecordOffsets:   recOffs,
			})
			env.Emit("kafka:commit", commitJSON)
			return nil
		})
	}
}

func TestMetamorphicBatchFramingBugCaughtAndCorrectHolds(t *testing.T) {
	batchStep := encodeBatchStep("events", 0, []testBatchRec{
		makeBatchRec(10, `{"transaction_id":"tx-10","customer_id":"cust-1","amount":100}`),
		makeBatchRec(11, `{"transaction_id":"tx-11","customer_id":"cust-1","amount":200}`),
	})
	jBatch := hostJournal(nil,
		batchStep,
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",100,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100,"processed_at":"step-1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",200,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-11","customer_id":"cust-1","amount":200,"processed_at":"step-2"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":12,"record_offsets":[10,11]}`)},
	)
	jBatchBuggy := hostJournal(nil,
		batchStep,
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",100,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100,"processed_at":"step-1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",200,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":12,"record_offsets":[10,11]}`)},
	)

	jSingle := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",100,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100,"processed_at":"step-1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":11,"record_offsets":[10]}`)},
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:11", Data: []byte(`{"transaction_id":"tx-11","customer_id":"cust-1","amount":200}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",200,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-11","customer_id":"cust-1","amount":200,"processed_at":"step-2"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":12,"record_offsets":[11]}`)},
	)

	rules := []kconfig.InvariantRule{
		{
			Name:         "events_batch_framing_eq",
			Kind:         kconfig.KindBatchFramingEquivalence,
			Source:       "kafka:events",
			IgnoreFields: []string{"$.processed_at"},
			CommitSink:   "kafka:commit",
		},
	}

	t.Run("buggy_batch_dedup_caught_on_split", func(t *testing.T) {
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jBatchBuggy},
			[]string{"batch.kavach"},
			func(j *journal.Journal) (*replay.Result, error) {
				return replay.Run(j, newBatchFramingTestHandler(true, false))
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 1 || len(rep.Violations) != 1 || len(rep.Inconclusive) != 0 {
			t.Fatalf("expected 1 violation and 0 inconclusive, got %+v", rep)
		}
		v := rep.Violations[0]
		if v.Rule != "events_batch_framing_eq" || v.Sink != "kafka:events_enriched" {
			t.Fatalf("unexpected violation metadata: %+v", v)
		}
		if !strings.Contains(v.Detail, "baseline=1") || !strings.Contains(v.Detail, "transformed=2") {
			t.Fatalf("expected baseline=1 vs transformed=2 detail, got %q", v.Detail)
		}
	})

	t.Run("buggy_batch_dedup_caught_on_merge", func(t *testing.T) {
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jSingle},
			[]string{"single.kavach"},
			func(j *journal.Journal) (*replay.Result, error) {
				return replay.Run(j, newBatchFramingTestHandler(true, false))
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 1 || len(rep.Violations) != 1 || len(rep.Inconclusive) != 0 {
			t.Fatalf("expected 1 violation and 0 inconclusive, got %+v", rep)
		}
		v := rep.Violations[0]
		if v.Sink != "kafka:events_enriched" || !strings.Contains(v.Detail, "baseline=2") || !strings.Contains(v.Detail, "transformed=1") {
			t.Fatalf("unexpected merge violation: %+v", v)
		}
	})

	t.Run("buggy_batch_commit_offset_caught", func(t *testing.T) {
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jSingle},
			[]string{"single.kavach"},
			func(j *journal.Journal) (*replay.Result, error) {
				return replay.Run(j, newBatchFramingTestHandler(false, true))
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 1 || len(rep.Violations) != 1 {
			t.Fatalf("expected 1 commit_sink violation, got %+v", rep)
		}
		if rep.Violations[0].Sink != "kafka:commit" || !strings.Contains(rep.Violations[0].Detail, "baseline=12 transformed=11") {
			t.Fatalf("unexpected commit offset violation: %+v", rep.Violations[0])
		}
	})

	t.Run("correct_handler_holds_both_split_and_merge", func(t *testing.T) {
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jBatch, jSingle},
			[]string{"batch.kavach", "single.kavach"},
			func(j *journal.Journal) (*replay.Result, error) {
				return replay.Run(j, newBatchFramingTestHandler(false, false))
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 2 || len(rep.Violations) != 0 || len(rep.Inconclusive) != 0 {
			t.Fatalf("expected 2 checked, 0 violations, 0 inconclusive, got %+v", rep)
		}
	})
}

func TestMetamorphicFaultAbsorptionRetrySwallowAndInconclusive(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:orders", Position: "0:1", Data: []byte(`{"order_id":"ord-1","amount":500}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"rate:usd"}`), Response: []byte(`{"rate":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"ord-1"},"body":{"order_id":"ord-1","amount":500}}`), Response: []byte(`{"charge_id":"ch-1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:charged", Data: []byte(`{"order_id":"ord-1","total":600,"attempt_ts":"t1"}`)},
	)
	jNoRetry := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:orders", Position: "0:1", Data: []byte(`{"order_id":"ord-1","amount":500}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"rate:usd"}`), Response: []byte(`{"rate":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"ord-1"},"body":{"order_id":"ord-1","amount":500}}`), Response: []byte(`{"charge_id":"ch-1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:charged", Data: []byte(`{"order_id":"ord-1","total":600}`)},
	)
	jBuggy := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:orders", Position: "0:1", Data: []byte(`{"order_id":"ord-1","amount":500}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"rate:usd"}`), Response: []byte(`{"rate":100}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:charged", Data: []byte(`{"order_id":"ord-1","total":500}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":"ord-1"},"body":{"order_id":"ord-1","amount":500}}`), Response: []byte(`{"charge_id":"ch-1"}`)},
	)

	rules := []kconfig.InvariantRule{
		{
			Name:         "fault_eq_all",
			Kind:         kconfig.KindFaultAbsorptionEquivalence,
			Sinks:        []string{"kafka:charged"},
			IgnoreFields: []string{"$.attempt_ts"},
		},
	}

	// (2) Correct handler: retries both redis:get and http:POST in-process and emits once cleanly.
	t.Run("correct_in_process_retry_holds", func(t *testing.T) {
		newCorrect := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var ord struct {
					OrderID string `json:"order_id"`
					Amount  int    `json:"amount"`
				}
				if err := json.Unmarshal(in.Data, &ord); err != nil {
					return err
				}
				var rateResp []byte
				var err error
				for a := 0; a < 2; a++ {
					rateResp, err = env.Query("redis:get", []byte(`{"cmd":"GET","key":"rate:usd"}`))
					if err == nil {
						break
					}
				}
				if err != nil {
					return err
				}
				var rateObj struct {
					Rate int `json:"rate"`
				}
				_ = json.Unmarshal(rateResp, &rateObj)

				for a := 0; a < 2; a++ {
					req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":%q},"body":{"order_id":%q,"amount":%d}}`,
						ord.OrderID, ord.OrderID, ord.Amount)
					_, err = env.Query("http:POST /v1/charges", []byte(req))
					if err == nil {
						break
					}
				}
				if err != nil {
					return err
				}
				env.Emit("kafka:charged", []byte(fmt.Sprintf(
					`{"order_id":%q,"total":%d,"attempt_ts":"t1"}`,
					ord.OrderID, ord.Amount+rateObj.Rate,
				)))
				return nil
			})
		}

		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{j},
			[]string{"orders.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, newCorrect)
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 2 || len(rep.Violations) != 0 || len(rep.Inconclusive) != 0 {
			t.Fatalf("expected 2 checked, 0 violations, 0 inconclusive, got %+v", rep)
		}
	})

	// (3) Handler that does NOT retry gives inconclusive ("fault_not_absorbed"), never a violation.
	t.Run("no_retry_handler_gives_inconclusive_not_violation", func(t *testing.T) {
		newNoRetry := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var ord struct {
					OrderID string `json:"order_id"`
					Amount  int    `json:"amount"`
				}
				if err := json.Unmarshal(in.Data, &ord); err != nil {
					return err
				}
				rateResp, err := env.Query("redis:get", []byte(`{"cmd":"GET","key":"rate:usd"}`))
				if err != nil {
					return err
				}
				var rateObj struct {
					Rate int `json:"rate"`
				}
				_ = json.Unmarshal(rateResp, &rateObj)
				req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":%q},"body":{"order_id":%q,"amount":%d}}`,
					ord.OrderID, ord.OrderID, ord.Amount)
				if _, err := env.Query("http:POST /v1/charges", []byte(req)); err != nil {
					return err
				}
				env.Emit("kafka:charged", []byte(fmt.Sprintf(`{"order_id":%q,"total":%d}`, ord.OrderID, ord.Amount+rateObj.Rate)))
				return nil
			})
		}

		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jNoRetry},
			[]string{"orders.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, newNoRetry)
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 2 || len(rep.Violations) != 0 {
			t.Fatalf("expected 2 checked and 0 violations, got %+v", rep)
		}
		if len(rep.Inconclusive) != 2 {
			t.Fatalf("expected 2 inconclusive entries (one per gateway), got %+v", rep.Inconclusive)
		}
		for _, inf := range rep.Inconclusive {
			if inf.Code != replay.MetamorphicCodeFaultNotAbsorbed {
				t.Errorf("expected code %q, got %+v", replay.MetamorphicCodeFaultNotAbsorbed, inf)
			}
		}
	})

	// Buggy retry handler that emits before retrying without idempotency guard -> caught as violation.
	t.Run("buggy_retry_double_emit_caught", func(t *testing.T) {
		newBuggyRetry := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var ord struct {
					OrderID string `json:"order_id"`
					Amount  int    `json:"amount"`
				}
				_ = json.Unmarshal(in.Data, &ord)
				_, _ = env.Query("redis:get", []byte(`{"cmd":"GET","key":"rate:usd"}`))
				for a := 0; a < 2; a++ {
					// Bug: emits before http:POST inside retry loop!
					env.Emit("kafka:charged", []byte(fmt.Sprintf(`{"order_id":%q,"total":%d}`, ord.OrderID, ord.Amount)))
					req := fmt.Sprintf(`{"method":"POST","url":"/v1/charges","headers":{"Idempotency-Key":%q},"body":{"order_id":%q,"amount":%d}}`,
						ord.OrderID, ord.OrderID, ord.Amount)
					if _, err := env.Query("http:POST /v1/charges", []byte(req)); err == nil {
						return nil
					}
				}
				return errors.New("exhausted")
			})
		}

		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jBuggy},
			[]string{"orders.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, newBuggyRetry)
			},
			[]kconfig.InvariantRule{{
				Name:     "fault_eq_http",
				Kind:     kconfig.KindFaultAbsorptionEquivalence,
				Sinks:    []string{"kafka:charged"},
				Gateways: []string{"http:POST /v1/charges"},
			}},
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 1 || len(rep.Violations) != 1 || len(rep.Inconclusive) != 0 {
			t.Fatalf("expected 1 violation, got %+v", rep)
		}
		if rep.Violations[0].Sink != "kafka:charged" {
			t.Fatalf("unexpected violation sink: %+v", rep.Violations[0])
		}
	})
}

func TestMetamorphicNondeterministicAndUnmatchedGatewayAreInconclusive(t *testing.T) {
	jBatch := hostJournal(nil,
		encodeBatchStep("events", 0, []testBatchRec{
			makeBatchRec(1, `{"id":"a"}`),
			makeBatchRec(2, `{"id":"b"}`),
		}),
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:query", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:exec", Request: []byte(`{"sql":"INSERT INTO t VALUES ('a')"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:query", Request: []byte(`{"sql":"SELECT 2"}`), Response: []byte(`2`)},
		journal.Record{Type: journal.TypeOutput, Sink: "out", Data: []byte(`{"ok":true}`)},
	)

	// Handler queries pg:query with unrecorded SQL when split, causing unmatched gateway in gateway_match.go.
	t.Run("unmatched_gateway_is_inconclusive", func(t *testing.T) {
		newHandler := func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				if strings.HasPrefix(in.Source, "kafka-batch:") {
					_, _ = env.Query("pg:query", []byte(`{"sql":"SELECT 1"}`))
					_, _ = env.Query("pg:exec", []byte(`{"sql":"INSERT INTO t VALUES ('a')"}`))
					_, _ = env.Query("pg:query", []byte(`{"sql":"SELECT 2"}`))
					env.Emit("out", []byte(`{"ok":true}`))
					return nil
				}
				if _, err := env.Query("pg:query", []byte(`{"sql":"SELECT * FROM missing_table WHERE id = $1"}`)); err != nil {
					env.Emit("out", []byte(`{"fallback":true}`))
					return nil
				}
				env.Emit("out", []byte(`{"ok":true}`))
				return nil
			})
		}

		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jBatch},
			[]string{"barrier.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, newHandler)
			},
			[]kconfig.InvariantRule{{
				Name:   "batch_eq",
				Kind:   kconfig.KindBatchFramingEquivalence,
				Source: "kafka:events",
			}},
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if len(rep.Violations) != 0 {
			t.Fatalf("unmatched gateway must NEVER produce a violation, got %+v", rep.Violations)
		}
		if len(rep.Inconclusive) != 1 || rep.Inconclusive[0].Code != replay.MetamorphicCodeGatewayUnmatched {
			t.Fatalf("expected 1 gateway_unmatched inconclusive finding, got %+v", rep.Inconclusive)
		}
	})

	// Explicit StatusNondeterministic from replayFn must produce inconclusive, never violation.
	t.Run("nondeterministic_replay_is_inconclusive", func(t *testing.T) {
		calls := 0
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jBatch},
			[]string{"nd.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				calls++
				if calls == 1 {
					return &replay.Result{Status: replay.StatusOK, Steps: []replay.StepResult{{Seq: 1}}}, nil
				}
				return &replay.Result{Status: replay.StatusNondeterministic, Detail: "clock mismatch at seq 2"}, nil
			},
			[]kconfig.InvariantRule{{
				Name:   "batch_eq",
				Kind:   kconfig.KindBatchFramingEquivalence,
				Source: "kafka:events",
			}},
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if len(rep.Violations) != 0 {
			t.Fatalf("nondeterministic must NEVER produce a violation, got %+v", rep.Violations)
		}
		if len(rep.Inconclusive) != 1 || rep.Inconclusive[0].Code != replay.MetamorphicCodeNondeterministic {
			t.Fatalf("expected 1 nondeterministic inconclusive finding, got %+v", rep.Inconclusive)
		}
	})

	// Vacuous case: no applicable inputs/gateways.
	t.Run("vacuous_when_no_applicable_inputs", func(t *testing.T) {
		jHTTP := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "http:POST /ping", Data: []byte(`{}`)},
		)
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jHTTP},
			[]string{"http.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				return &replay.Result{Status: replay.StatusOK}, nil
			},
			[]kconfig.InvariantRule{
				{Name: "batch_eq", Kind: kconfig.KindBatchFramingEquivalence, Source: "kafka:events"},
				{Name: "fault_eq", Kind: kconfig.KindFaultAbsorptionEquivalence},
			},
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		if rep.Checked != 0 || len(rep.Violations) != 0 || len(rep.Inconclusive) != 0 {
			t.Fatalf("expected vacuous report (checked=0, 0 violations, 0 inconclusive), got %+v", rep)
		}
	})
}

func TestMetamorphicDeterminism(t *testing.T) {
	jBatchBuggy := hostJournal(nil,
		encodeBatchStep("events", 0, []testBatchRec{
			makeBatchRec(10, `{"transaction_id":"tx-10","customer_id":"cust-1","amount":100}`),
			makeBatchRec(11, `{"transaction_id":"tx-11","customer_id":"cust-1","amount":200}`),
		}),
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",100,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100,"processed_at":"step-1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",200,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":12,"record_offsets":[10,11]}`)},
	)
	jSingle := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",100,"tx-10"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-10","customer_id":"cust-1","amount":100,"processed_at":"step-1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":11,"record_offsets":[10]}`)},
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:11", Data: []byte(`{"transaction_id":"tx-11","customer_id":"cust-1","amount":200}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"cust:cust-1","args":["cust:cust-1",200,"tx-11"]}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-11","customer_id":"cust-1","amount":200,"processed_at":"step-2"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":12,"record_offsets":[11]}`)},
	)
	rules := []kconfig.InvariantRule{
		{
			Name:         "batch_eq",
			Kind:         kconfig.KindBatchFramingEquivalence,
			Source:       "kafka:events",
			IgnoreFields: []string{"$.processed_at"},
			CommitSink:   "kafka:commit",
		},
		{
			Name:       "fault_eq",
			Kind:       kconfig.KindFaultAbsorptionEquivalence,
			CommitSink: "kafka:commit",
		},
	}

	run := func() []byte {
		rep, err := replay.CheckMetamorphic(
			[]*journal.Journal{jBatchBuggy, jSingle},
			[]string{"b.kavach", "s.kavach"},
			func(vj *journal.Journal) (*replay.Result, error) {
				return replay.Run(vj, newBatchFramingTestHandler(true, true))
			},
			rules,
		)
		if err != nil {
			t.Fatalf("CheckMetamorphic: %v", err)
		}
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			t.Fatalf("json.MarshalIndent: %v", err)
		}
		return b
	}

	first := run()
	second := run()
	if !bytes.Equal(first, second) {
		t.Fatalf("CheckMetamorphic output is not deterministic:\n--- run 1 ---\n%s\n--- run 2 ---\n%s", first, second)
	}
	var parsed replay.MetamorphicReport
	if err := json.Unmarshal(first, &parsed); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if parsed.Checked == 0 || len(parsed.Violations) == 0 || len(parsed.Inconclusive) == 0 {
		t.Fatalf("expected non-trivial deterministic report with checked, violations, and inconclusive, got %+v", parsed)
	}
}
