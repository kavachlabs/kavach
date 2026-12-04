package matcher

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
)

func TestNormalizeSQL(t *testing.T) {
	q1 := "SELECT id, plan_id FROM subscriptions WHERE organization_id = 'org-1' AND amount > 42 -- comment\nLIMIT $1;"
	q2 := "SELECT  id, plan_id\nFROM subscriptions\nWHERE organization_id = 'org-2' AND amount > 99.5 LIMIT $2"
	n1 := NormalizeSQL(q1)
	n2 := NormalizeSQL(q2)
	if n1 != n2 {
		t.Fatalf("normalized SQL mismatch:\n  q1: %q\n  q2: %q", n1, n2)
	}
	if strings.Contains(n1, "org-1") || strings.Contains(n1, "$1") || strings.Contains(n1, "42") {
		t.Fatalf("literals/placeholders not stripped: %q", n1)
	}
}

func TestTwoTierMatchingStrictSeqKeyedTemplateAndUnmatched(t *testing.T) {
	recorded := []GatewayCall{
		{
			Driver:   "pg",
			Op:       "SELECT id FROM charges WHERE plan_id = $1 AND pay_in_advance IS TRUE",
			KeyArgs:  []string{"plan-vertex"},
			Response: []byte(`{"rows":[{"id":"ch-1"}]}`),
		},
		{
			Driver:   "redis",
			Op:       "ZADD",
			KeyArgs:  []string{"subscription_refreshed_v2"},
			Response: []byte(`1`),
		},
	}

	// 1. StrictSeq match in exact order.
	tbl1 := NewStepTable(9, recorded, nil)
	resp, err, tier := tbl1.MatchGateway(GatewayCall{
		Driver:  "pg",
		Op:      "SELECT id FROM charges WHERE plan_id = $1 AND pay_in_advance IS TRUE",
		KeyArgs: []string{"plan-vertex"},
	})
	if err != nil || tier != TierStrictSeq || string(resp) != `{"rows":[{"id":"ch-1"}]}` {
		t.Fatalf("tier1 pg failed: resp=%q err=%v tier=%v", resp, err, tier)
	}
	resp, err, tier = tbl1.MatchGateway(GatewayCall{
		Driver:  "redis",
		Op:      "ZADD",
		KeyArgs: []string{"subscription_refreshed_v2"},
	})
	if err != nil || tier != TierStrictSeq || string(resp) != "1" {
		t.Fatalf("tier1 redis failed: resp=%q err=%v tier=%v", resp, err, tier)
	}
	if tbl1.ReorderedCount() != 0 {
		t.Fatalf("ReorderedCount = %d, want 0", tbl1.ReorderedCount())
	}

	// 2. Reordered reads (Redis before Postgres) -> KeyedTemplate fallback + telemetry.
	tbl2 := NewStepTable(9, recorded, nil)
	resp, err, tier = tbl2.MatchGateway(GatewayCall{
		Driver:  "redis",
		Op:      "zadd", // case-insensitive command normalization
		KeyArgs: []string{"subscription_refreshed_v2"},
	})
	if err != nil || tier != TierKeyedTemplate || string(resp) != "1" {
		t.Fatalf("tier2 redis failed: resp=%q err=%v tier=%v", resp, err, tier)
	}
	// Next call (Postgres) now hits StrictSeq cursor 0 cleanly.
	resp, err, tier = tbl2.MatchGateway(GatewayCall{
		Driver:  "pg",
		Op:      "SELECT   id FROM charges WHERE plan_id = 'other-literal' AND pay_in_advance IS TRUE",
		KeyArgs: []string{"plan-vertex"},
	})
	if err != nil || tier != TierStrictSeq || string(resp) != `{"rows":[{"id":"ch-1"}]}` {
		t.Fatalf("subsequent pg failed: resp=%q err=%v tier=%v", resp, err, tier)
	}
	if tbl2.ReorderedCount() != 1 {
		t.Fatalf("ReorderedCount = %d, want 1", tbl2.ReorderedCount())
	}
	notes := tbl2.Telemetry()
	if len(notes) != 1 || notes[0].Kind != "reordered_gateway" {
		t.Fatalf("expected reordered_gateway telemetry, got %+v", notes)
	}

	// 3. Brand-new unknown read -> hard fail UnmatchedGatewayError with diagnostics.
	_, err, tier = tbl2.MatchGateway(GatewayCall{
		Driver:  "pg",
		Op:      "SELECT * FROM unknown_table WHERE id = $1",
		KeyArgs: []string{"id-999"},
	})
	if tier != TierUnmatched {
		t.Fatalf("expected TierUnmatched, got %v", tier)
	}
	var uge *UnmatchedGatewayError
	if !errors.As(err, &uge) {
		t.Fatalf("expected *UnmatchedGatewayError, got %T (%v)", err, err)
	}
	if !strings.Contains(uge.Error(), "unknown_table") || !strings.Contains(uge.Error(), "id-999") {
		t.Fatalf("diagnostic missing query/keys: %s", uge.Error())
	}
}

func TestSeparateGatewayAndOutputTablesLagoL1Reorder(t *testing.T) {
	// Recorded unpatched Lago L1 order: Output(enriched) -> Gateway(pg) -> Output(advance) -> Gateway(redis)
	recordedGW := []GatewayCall{
		{Driver: "pg", Op: "SELECT id FROM charges WHERE plan_id = $1", KeyArgs: []string{"plan-1"}, Response: []byte(`true`)},
		{Driver: "redis", Op: "ZADD", KeyArgs: []string{"subscription_refreshed_v2"}, Response: []byte(`1`)},
	}
	recordedOut := []OutputRecord{
		{Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx-1"}`)},
		{Sink: "kafka:events_charged_in_advance", Data: []byte(`{"transaction_id":"tx-1"}`)},
	}

	// Patched order runs BOTH Gateways BEFORE BOTH Outputs.
	tbl := NewStepTable(9, recordedGW, recordedOut)
	if _, err, _ := tbl.MatchGateway(recordedGW[0]); err != nil {
		t.Fatalf("pg gateway: %v", err)
	}
	if _, err, _ := tbl.MatchGateway(recordedGW[1]); err != nil {
		t.Fatalf("redis gateway: %v", err)
	}
	tbl.RecordOutput(recordedOut[0])
	tbl.RecordOutput(recordedOut[1])

	if err := tbl.CompareOutputs(); err != nil {
		t.Fatalf("CompareOutputs failed after gateway-before-output reorder: %v", err)
	}
}

func TestFaultInjectionAndRetry(t *testing.T) {
	recorded := []GatewayCall{
		{Driver: "redis", Op: "ZADD", KeyArgs: []string{"subscription_refreshed_v2"}, Response: []byte(`1`)},
		{Driver: "pg", Op: "SELECT balance FROM wallets WHERE id = $1", KeyArgs: []string{"w-1"}, Response: []byte(`100`)},
		{Driver: "http", Op: "POST /webhooks", KeyArgs: []string{"wh-1"}, Response: []byte(`200`)},
	}

	tbl := NewStepTable(1, recorded, nil)
	tbl.InjectFault(FaultRule{Driver: "redis", ErrString: CodeRedisLoading, Once: true})
	tbl.InjectFault(FaultRule{Driver: "pg", ErrString: CodePG40001, Once: true})
	tbl.InjectFault(FaultRule{Driver: "http", ErrString: CodeETIMEDOUT, Once: true})

	// 1st attempt on Redis hits REDIS_LOADING fault.
	_, err, tier := tbl.MatchGateway(recorded[0])
	if tier != TierFaultInjected || !IsFault(err, CodeRedisLoading) || err.Error() != FaultRedisLoading {
		t.Fatalf("expected REDIS_LOADING fault, got err=%v tier=%v", err, tier)
	}
	// Retry on Redis succeeds cleanly because Once=true and recorded slot wasn't consumed.
	resp, err, tier := tbl.MatchGateway(recorded[0])
	if err != nil || tier != TierStrictSeq || string(resp) != "1" {
		t.Fatalf("retry after fault failed: resp=%q err=%v tier=%v", resp, err, tier)
	}

	// PG_40001 and ETIMEDOUT
	_, err, _ = tbl.MatchGateway(recorded[1])
	if !IsFault(err, CodePG40001) {
		t.Fatalf("expected PG_40001, got %v", err)
	}
	_, err, _ = tbl.MatchGateway(recorded[2])
	if !IsFault(err, CodeETIMEDOUT) {
		t.Fatalf("expected ETIMEDOUT, got %v", err)
	}
}

func TestReadSpanRandomized50SeedsConcurrentAndMapIteration(t *testing.T) {
	keys := []string{"acct-1", "acct-2", "acct-3", "acct-4", "acct-5", "acct-6"}
	recorded := make([]GatewayCall, 0, len(keys)+2)
	for _, k := range keys {
		recorded = append(recorded, GatewayCall{
			Driver:   "pg",
			Op:       "SELECT balance FROM accounts WHERE id = $1",
			KeyArgs:  []string{k},
			Response: []byte(`{"id":"` + k + `"}`),
		})
	}
	recorded = append(recorded,
		GatewayCall{Driver: "pg", Op: "UPDATE accounts SET seen = true WHERE id = $1", KeyArgs: []string{"acct-1"}, Response: []byte(`ok`)},
		GatewayCall{Driver: "redis", Op: "GET", KeyArgs: []string{"final"}, Response: []byte(`"done"`)},
	)

	for seed := int64(1); seed <= 50; seed++ {
		tbl := NewStepTable(uint64(seed), recorded, nil)
		rng := rand.New(rand.NewSource(seed))
		order := append([]string(nil), keys...)
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })

		// Concurrent goroutine fan-out (simulating errgroup.Group) + Go map iteration.
		var wg sync.WaitGroup
		errCh := make(chan error, len(order))
		if seed%2 == 0 {
			for _, k := range order {
				key := k
				wg.Add(1)
				go func() {
					defer wg.Done()
					resp, err, tier := tbl.MatchGateway(GatewayCall{
						Driver:  "pg",
						Op:      "SELECT balance FROM accounts WHERE id = $1",
						KeyArgs: []string{key},
					})
					if err != nil {
						errCh <- fmt.Errorf("seed %d key %s: %w", seed, key, err)
						return
					}
					if tier != TierStrictSeq && tier != TierReadSpan {
						errCh <- fmt.Errorf("seed %d key %s unexpected tier %v", seed, key, tier)
						return
					}
					if string(resp) != `{"id":"`+key+`"}` {
						errCh <- fmt.Errorf("seed %d key %s wrong resp %q", seed, key, resp)
					}
				}()
			}
			wg.Wait()
		} else {
			m := make(map[string]struct{}, len(order))
			for _, k := range order {
				m[k] = struct{}{}
			}
			for key := range m {
				resp, err, tier := tbl.MatchGateway(GatewayCall{
					Driver:  "pg",
					Op:      "SELECT balance FROM accounts WHERE id = $1",
					KeyArgs: []string{key},
				})
				if err != nil {
					t.Fatalf("seed %d map key %s: %v", seed, key, err)
				}
				if tier != TierStrictSeq && tier != TierReadSpan {
					t.Fatalf("seed %d map key %s unexpected tier %v", seed, key, tier)
				}
				if string(resp) != `{"id":"`+key+`"}` {
					t.Fatalf("seed %d map key %s wrong resp %q", seed, key, resp)
				}
			}
		}
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		// Barrier executes cleanly after span 0, then span 1 read succeeds.
		if _, err, _ := tbl.MatchGateway(GatewayCall{
			Driver:  "pg",
			Op:      "UPDATE accounts SET seen = true WHERE id = $1",
			KeyArgs: []string{"acct-1"},
		}); err != nil {
			t.Fatalf("seed %d barrier: %v", seed, err)
		}
		if resp, err, _ := tbl.MatchGateway(GatewayCall{
			Driver:  "redis",
			Op:      "GET",
			KeyArgs: []string{"final"},
		}); err != nil || string(resp) != `"done"` {
			t.Fatalf("seed %d post-barrier read: resp=%q err=%v", seed, resp, err)
		}
	}
}

func TestReadSpanRepeatedKeyOrdinalAndBarriers(t *testing.T) {
	t.Run("per-key-ordinal-distinguishes-repeated-reads", func(t *testing.T) {
		recorded := []GatewayCall{
			{Driver: "redis", Op: "GET", KeyArgs: []string{"k1"}, Response: []byte(`"v1-a"`)},
			{Driver: "redis", Op: "GET", KeyArgs: []string{"k2"}, Response: []byte(`"v2"`)},
			{Driver: "redis", Op: "GET", KeyArgs: []string{"k1"}, Response: []byte(`"v1-b"`)},
		}
		tbl := NewStepTable(1, recorded, nil)
		r2, err, tier := tbl.MatchGateway(GatewayCall{Driver: "redis", Op: "GET", KeyArgs: []string{"k2"}})
		if err != nil || tier != TierReadSpan || string(r2) != `"v2"` {
			t.Fatalf("k2 failed: resp=%q err=%v tier=%v", r2, err, tier)
		}
		r1a, err, _ := tbl.MatchGateway(GatewayCall{Driver: "redis", Op: "GET", KeyArgs: []string{"k1"}})
		if err != nil || string(r1a) != `"v1-a"` {
			t.Fatalf("k1 ord 0 failed: resp=%q err=%v", r1a, err)
		}
		r1b, err, _ := tbl.MatchGateway(GatewayCall{Driver: "redis", Op: "GET", KeyArgs: []string{"k1"}})
		if err != nil || string(r1b) != `"v1-b"` {
			t.Fatalf("k1 ord 1 failed: resp=%q err=%v", r1b, err)
		}
	})

	t.Run("barrier-crossing-negative", func(t *testing.T) {
		// 1. SELECT FOR UPDATE / FOR NO KEY UPDATE / FOR KEY SHARE / LOCK act as SQL barriers.
		recorded := []GatewayCall{
			{Driver: "pg", Op: "SELECT v FROM t WHERE id = $1", KeyArgs: []string{"a"}, Response: []byte(`1`)},
			{Driver: "pg", Op: "SELECT v FROM t WHERE id = $1 FOR NO KEY UPDATE", KeyArgs: []string{"a"}, Response: []byte(`1`)},
			{Driver: "pg", Op: "SELECT v FROM t WHERE id = $1", KeyArgs: []string{"b"}, Response: []byte(`2`)},
		}
		tbl := NewStepTable(2, recorded, nil)
		// Attempt post-barrier read "b" BEFORE FOR NO KEY UPDATE barrier -> must fail!
		_, err, tier := tbl.MatchGateway(GatewayCall{Driver: "pg", Op: "SELECT v FROM t WHERE id = $1", KeyArgs: []string{"b"}})
		if tier != TierUnmatched || err == nil {
			t.Fatalf("expected TierUnmatched crossing FOR NO KEY UPDATE barrier, got tier=%v err=%v", tier, err)
		}

		// Execute barrier first without consuming pre-barrier read "a" -> "a" must NOT match after barrier!
		tbl2 := NewStepTable(3, recorded[:2], nil)
		if _, err, _ := tbl2.MatchGateway(recorded[1]); err != nil {
			t.Fatalf("barrier match failed: %v", err)
		}
		_, err, tier = tbl2.MatchGateway(recorded[0])
		if tier != TierUnmatched || err == nil {
			t.Fatalf("expected TierUnmatched for pre-barrier pg read after pg barrier, got tier=%v err=%v", tier, err)
		}

		// 2. Redis SET/DEL/INCR/EVAL act as redis barriers, HTTP POST/PUT/PATCH/DELETE act as http barriers.
		for _, tc := range []struct {
			read GatewayCall
			bar  GatewayCall
		}{
			{
				read: GatewayCall{Driver: "redis", Op: "LRANGE", KeyArgs: []string{"q", "0", "10"}, Response: []byte(`[]`)},
				bar:  GatewayCall{Driver: "redis", Op: "LPUSH", KeyArgs: []string{"q"}, Response: []byte(`1`)},
			},
			{
				read: GatewayCall{Driver: "redis", Op: "ZSCORE", KeyArgs: []string{"z", "m"}, Response: []byte(`1`)},
				bar:  GatewayCall{Driver: "redis", Op: "EVAL", KeyArgs: []string{"script"}, Response: []byte(`1`)},
			},
			{
				read: GatewayCall{Driver: "http", Op: "OPTIONS /v1/pay", KeyArgs: []string{"/v1/pay"}, Response: []byte(`204`)},
				bar:  GatewayCall{Driver: "http", Op: "PATCH /v1/pay", KeyArgs: []string{"/v1/pay"}, Response: []byte(`200`)},
			},
		} {
			tbl3 := NewStepTable(4, []GatewayCall{tc.read, tc.bar}, nil)
			if _, err, _ := tbl3.MatchGateway(tc.bar); err != nil {
				t.Fatalf("barrier %s failed: %v", tc.bar.Op, err)
			}
			if _, err, tier := tbl3.MatchGateway(tc.read); tier != TierUnmatched || err == nil {
				t.Fatalf("read %s crossed same-driver barrier %s (tier=%v err=%v)", tc.read.Op, tc.bar.Op, tier, err)
			}
		}
	})
}
