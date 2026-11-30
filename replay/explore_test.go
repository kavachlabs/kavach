package replay_test

import (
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

func TestExploreWithFindsAmbiguousCommitAndDeduplicatesAndShrinks(t *testing.T) {
	// Healthy capsule with 5 steps; step 3 writes to postgres via INSERT.
	// On ambiguous-commit retry (Attempt 1 timeout -> Attempt 2 SQLSTATE 23505),
	// a naive handler fails or double-emits to kafka:charged (caught by at_most_once_emit).
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op      string `json:"op"`
				OrderID string `json:"order_id"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if msg.Op == "noop" {
				return nil
			}
			// Naive write: emits kafka event even before confirming DB insert, or
			// retries and fails with 23505 after already emitting on Attempt 1.
			env.Emit("kafka:charged", []byte(fmt.Sprintf(`{"order_id":%q}`, msg.OrderID)))
			_, err := env.Query("pg:orders", []byte(fmt.Sprintf(`INSERT INTO orders (id) VALUES (%q)`, msg.OrderID)))
			if err != nil {
				return err
			}
			return nil
		})
	}

	rules := []kconfig.InvariantRule{
		{
			Name:             "no_emit_on_failed_charge",
			Kind:             kconfig.KindAtMostOnceEmit,
			Sink:             "kafka:charged",
			Key:              "$.order_id",
			OnErrorEmitCount: kconfig.IntPtr(0),
		},
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop","order_id":"o-1"}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop","order_id":"o-2"}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"charge","order_id":"o-3"}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:orders", Request: []byte(`INSERT INTO orders (id) VALUES ("o-3")`), Response: []byte(`[{"ok":1}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:charged", Data: []byte(`{"order_id":"o-3"}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop","order_id":"o-4"}`)},
	)

	rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget:       32,
		Seed:         7,
		Invariants:   rules,
		FixtureNames: []string{"testdata/orders.kavach"},
		Parallel:     4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed {
		t.Fatalf("expected ExploreWith to find failure, got passed=true: %+v", rep)
	}
	if rep.NewFindings == 0 || len(rep.Findings) == 0 {
		t.Fatalf("expected at least 1 new finding, got %+v", rep)
	}
	// Multiple gateway fault variants fail with the same invariant violation;
	// deduplication should collapse them and report HitCount > 1.
	foundShrunk := false
	maxHits := 0
	for _, f := range rep.Findings {
		if f.Status != replay.FindingStatusNew {
			t.Fatalf("expected status=new, got %q", f.Status)
		}
		if f.ShrunkSteps <= 2 && f.OriginalSteps > f.ShrunkSteps {
			foundShrunk = true
		}
		if f.HitCount > maxHits {
			maxHits = f.HitCount
		}
	}
	if maxHits < 2 {
		t.Fatalf("expected deduplication HitCount >= 2 on repeated failure mode, got findings=%+v", rep.Findings)
	}
	if !foundShrunk {
		t.Fatalf("expected auto-shrink to reduce steps, got findings=%+v", rep.Findings)
	}
	if len(rep.InvariantStats) != 1 || rep.InvariantStats[0].Name != "no_emit_on_failed_charge" {
		t.Fatalf("expected InvariantStats populated, got %+v", rep.InvariantStats)
	}

	// Verify NoShrink: true skips shrinking.
	repNoShrink, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget:     32,
		Seed:       7,
		Invariants: rules,
		NoShrink:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range repNoShrink.Findings {
		if f.Shrunk {
			t.Fatalf("expected Shrunk=false when NoShrink=true, got %+v", f)
		}
	}
}

func TestExploreWithKnownFindingsAndSignatureNormalization(t *testing.T) {
	// Handler panics with dynamic UUID, timestamp, and numbers whenever amount <= 0.
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				ID     string `json:"id"`
				Amount int    `json:"amount"`
				TS     string `json:"ts"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if msg.Amount <= 0 {
				panic(fmt.Sprintf("invalid amount %d for order %s at %s", msg.Amount, msg.ID, msg.TS))
			}
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"id":"550e8400-e29b-41d4-a716-446655440000","amount":100,"ts":"2026-11-30T10:00:00Z"}`)},
	)

	// 1. Explore without known findings -> discovers 1 deduplicated "new" finding.
	rep1, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget:       24,
		Seed:         1,
		FixtureNames: []string{"orders.kavach"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Passed || rep1.NewFindings != 1 || len(rep1.Findings) != 1 {
		t.Fatalf("expected 1 deduplicated new finding, got %+v", rep1)
	}
	sig := rep1.Findings[0].Signature
	if !strings.Contains(sig, "<num>") || !strings.Contains(sig, "<uuid>") || !strings.Contains(sig, "<ts>") {
		t.Fatalf("expected normalized signature with <num>, <uuid>, <ts>, got %q", sig)
	}

	// 2. Explore with known-findings.yaml containing both this active sig and a
	//    stale resolved sig -> active becomes "pre-existing", stale becomes "fixed", Passed == true.
	kf := &kconfig.KnownFindingsFile{
		Service: "orders",
		Findings: []kconfig.KnownFinding{
			{Signature: sig, Reason: "tracked in ISSUE-101", Fixture: "orders.kavach"},
			{Signature: "panic: already fixed bug", Reason: "old bug", Fixture: "orders.kavach"},
		},
	}
	rep2, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget:        24,
		Seed:          1,
		KnownFindings: kf,
		FixtureNames:  []string{"orders.kavach"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep2.Passed || rep2.NewFindings != 0 || rep2.PreExisting != 1 || rep2.FixedFindings != 1 {
		t.Fatalf("expected passed=true, new=0, pre_existing=1, fixed=1; got %+v", rep2)
	}
	if rep2.Findings[0].Status != replay.FindingStatusPreExisting || rep2.Findings[0].Reason != "tracked in ISSUE-101" {
		t.Fatalf("unexpected pre-existing finding: %+v", rep2.Findings[0])
	}
	if rep2.Fixed[0].Status != replay.FindingStatusFixed || rep2.Fixed[0].Signature != "panic: already fixed bug" {
		t.Fatalf("unexpected fixed finding: %+v", rep2.Fixed[0])
	}
}

func TestExploreWithStaleReadsClockSkewsAndExcludeKinds(t *testing.T) {
	t0 := int64(1_700_000_000_000_000_000)

	// Handler that panics if balance read returns stale higher value on second read,
	// or errors if backward clock skew happens.
	handler := func() kavach.Handler {
		var prevTime time.Time
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			now := env.Now()
			if !prevTime.IsZero() && now.Before(prevTime) {
				return errors.New("clock moved backward")
			}
			prevTime = now
			r1, err := env.Query("redis:get", []byte("GET bal"))
			if err != nil {
				return err
			}
			r2, err := env.Query("redis:get", []byte("GET bal"))
			if err != nil {
				return err
			}
			if string(r1) == "10" && string(r2) == "100" {
				panic("stale read reverted balance from 10 to 100")
			}
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"check"}`)},
		journal.Record{Type: journal.TypeClock, UnixNanos: t0},
		journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte("GET bal"), Response: []byte("100")},
		journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte("GET bal"), Response: []byte("10")},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"check2"}`)},
		journal.Record{Type: journal.TypeClock, UnixNanos: t0 + int64(time.Second)},
		journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte("GET bal"), Response: []byte("10")},
		journal.Record{Type: journal.TypeGateway, Gateway: "redis:get", Request: []byte("GET bal"), Response: []byte("10")},
	)

	// With clock and gateway_fault enabled, ExploreWith finds both clock skew and stale read!
	rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget: 64,
		Seed:   3,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawClock, sawStale bool
	for _, f := range rep.Findings {
		if strings.Contains(f.Signature, "clock moved backward") {
			sawClock = true
		}
		if strings.Contains(f.Signature, "stale read reverted balance") {
			sawStale = true
		}
	}
	if !sawClock || !sawStale {
		t.Fatalf("expected both clock and stale read findings, got %+v", rep.Findings)
	}

	// Excluding both clock and gateway_fault suppresses both findings!
	repExcl, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget:       32,
		Seed:         3,
		ExcludeKinds: []string{replay.KindClock, replay.KindGatewayFault},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !repExcl.Passed || repExcl.NewFindings != 0 {
		t.Fatalf("expected clean pass when clock & gateway_fault excluded, got %+v", repExcl)
	}
}

func TestExploreWithFindsAmbiguousCommitOnlyBugWithSmallBudget(t *testing.T) {
	// Handler gracefully retries on transient timeout, and ONLY panics when an
	// ambiguous-commit timeout on Attempt 1 is followed by SQLSTATE 23505 on Attempt 2.
	handler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				Op string `json:"op"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if msg.Op != "insert" {
				return nil
			}
			_, err := env.Query("pg:users", []byte("INSERT INTO users (id) VALUES ('u1')"))
			if err != nil {
				if strings.Contains(err.Error(), "23505") {
					panic("unhandled ambiguous-commit 23505 conflict")
				}
				return err
			}
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop"}`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"insert"}`)},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:users", Request: []byte("INSERT INTO users (id) VALUES ('u1')"), Response: []byte(`[{"id":"u1"}]`)},
		journal.Record{Type: journal.TypeInput, Source: "q", Data: []byte(`{"op":"noop2"}`)},
	)

	rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget: 16,
		Seed:   42,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed || rep.NewFindings == 0 {
		t.Fatalf("expected ambiguous-commit finding within budget 16, got %+v", rep)
	}
	if !strings.Contains(rep.Findings[0].Signature, "ambiguous-commit") {
		t.Fatalf("expected ambiguous-commit panic signature, got %q", rep.Findings[0].Signature)
	}
}

func TestExploreWithSkipsCrossStepUniqueKeyCollision(t *testing.T) {
	seen := map[string]bool{}
	handler := func() kavach.Handler {
		seen = map[string]bool{}
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			var msg struct {
				TransactionID string `json:"transaction_id"`
			}
			if err := json.Unmarshal(in.Data, &msg); err != nil {
				return err
			}
			if seen[msg.TransactionID] {
				panic("duplicate transaction_id across steps: " + msg.TransactionID)
			}
			seen[msg.TransactionID] = true
			return nil
		})
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "webhook", Data: []byte(`{"transaction_id":"tx-1"}`)},
		journal.Record{Type: journal.TypeInput, Source: "webhook", Data: []byte(`{"transaction_id":"tx-2"}`)},
		journal.Record{Type: journal.TypeInput, Source: "webhook", Data: []byte(`{"transaction_id":"tx-3"}`)},
	)

	rep, err := replay.ExploreWith([]*journal.Journal{j}, func(vj *journal.Journal) (*replay.Result, error) {
		return replay.Run(vj, handler)
	}, replay.ExploreOptions{
		Budget:       32,
		Seed:         1,
		ExcludeKinds: []string{replay.KindDuplicate, replay.KindMove, replay.KindDrop, replay.KindClock, replay.KindGatewayFault},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed || rep.NewFindings != 0 {
		t.Fatalf("expected field/pair exploration not to collide unique transaction_id across steps, got %+v", rep.Findings)
	}
}
