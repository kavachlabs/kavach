package replay_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestWallClockLeaseBreaksUnderBackwardNTPAndIntraStepSkew(t *testing.T) {
	t.Run("backward-NTP-across-steps", func(t *testing.T) {
		newLeaseHandler := func(monotonic bool) func() kavach.Handler {
			return func() kavach.Handler {
				var grantedAt time.Time
				var hasLease bool
				var lastElapsed time.Duration
				return &invHandler{
					handle: func(env kavach.Env, in kavach.Input) error {
						now := env.Now()
						var cmd struct {
							Op  string `json:"op"`
							TTL int    `json:"ttl_sec"`
						}
						if err := json.Unmarshal(in.Data, &cmd); err != nil {
							return err
						}
						switch cmd.Op {
						case "acquire":
							grantedAt = now
							hasLease = true
							lastElapsed = 0
							env.Emit("lease", []byte("acquired"))
						case "renew":
							if !hasLease {
								return errors.New("no active lease")
							}
							if monotonic && now.Before(grantedAt) {
								now = grantedAt
							}
							lastElapsed = now.Sub(grantedAt)
							if lastElapsed > time.Duration(cmd.TTL)*time.Second {
								return errors.New("lease expired")
							}
							env.Emit("lease", []byte("renewed"))
						}
						return nil
					},
					inv: kavach.Invariant{
						Name: "lease_elapsed_non_negative",
						Check: func() error {
							if lastElapsed < 0 {
								return fmt.Errorf("negative lease elapsed %v under backward clock skew", lastElapsed)
							}
							return nil
						},
					},
				}
			}
		}

		// Record a normal lease acquire at t0 followed by an expired renew at t0 + 15s.
		t0 := int64(1_700_000_000_000_000_000)
		j := makeJSONIncidentJournal(
			[]string{
				`{"op":"acquire","ttl_sec":10}`,
				`{"op":"renew","ttl_sec":10}`,
			},
			[]int64{t0, t0 + int64(15*time.Second)},
			nil,
		)

		vs, err := replay.Variants(j)
		if err != nil {
			t.Fatal(err)
		}

		// Confirm backward NTP clock steps are generated AND that the backward
		// clamp is gone (step 1 clock goes below step 0 clock on -5m and -1h).
		foundLabels := map[string]bool{}
		var backwardVariant *journal.Journal
		for _, v := range vs {
			info := v.Header.Meta.Variant
			if info.Kind != replay.KindClock {
				continue
			}
			if strings.HasPrefix(info.Mutation, "backward NTP clock step ") {
				foundLabels[info.Mutation] = true
				var clocks []int64
				for _, r := range v.Records {
					if r.Type == journal.TypeClock {
						clocks = append(clocks, r.UnixNanos)
					}
				}
				if len(clocks) != 2 {
					t.Fatalf("%s: expected 2 clock records, got %d", info.Mutation, len(clocks))
				}
				if info.Mutation == "backward NTP clock step -5m" || info.Mutation == "backward NTP clock step -1h" {
					if clocks[1] >= clocks[0] {
						t.Fatalf("%s: expected step 1 clock %d < step 0 clock %d (clamp should be removed)", info.Mutation, clocks[1], clocks[0])
					}
					if backwardVariant == nil {
						backwardVariant = v
					}
				}
			}
		}
		for _, want := range []string{
			"backward NTP clock step -500ms",
			"backward NTP clock step -5s",
			"backward NTP clock step -5m",
			"backward NTP clock step -1h",
		} {
			if !foundLabels[want] {
				t.Fatalf("missing clock variant %q", want)
			}
		}

		resBuggy, err := replay.Run(backwardVariant, newLeaseHandler(false))
		if err != nil {
			t.Fatal(err)
		}
		if resBuggy.Status != replay.StatusInvariantViolated || resBuggy.Invariant != "lease_elapsed_non_negative" {
			t.Fatalf("wall-clock lease handler on backward NTP skew: got %s (%s), want invariant_violated(lease_elapsed_non_negative)", resBuggy, resBuggy.Detail)
		}

		resFixed, err := replay.Run(backwardVariant, newLeaseHandler(true))
		if err != nil {
			t.Fatal(err)
		}
		if resFixed.Status != replay.StatusOK {
			t.Fatalf("monotonic lease handler on backward NTP skew: got %s (%s), want ok", resFixed, resFixed.Detail)
		}
	})

	t.Run("intra-step-backward-clock", func(t *testing.T) {
		newIntraHandler := func(monotonic bool) func() kavach.Handler {
			return func() kavach.Handler {
				var elapsed time.Duration
				return &invHandler{
					handle: func(env kavach.Env, in kavach.Input) error {
						start := env.Now()
						end := env.Now()
						if monotonic && end.Before(start) {
							end = start
						}
						elapsed = end.Sub(start)
						var req struct {
							Fail bool `json:"fail"`
						}
						_ = json.Unmarshal(in.Data, &req)
						if req.Fail {
							return errors.New("lease check failed")
						}
						env.Emit("lease", []byte("ok"))
						return nil
					},
					inv: kavach.Invariant{
						Name: "intra_step_non_negative",
						Check: func() error {
							if elapsed < 0 {
								return fmt.Errorf("negative intra-step duration: %v", elapsed)
							}
							return nil
						},
					},
				}
			}
		}

		t1 := int64(1_700_000_000_000_000_000)
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "api", Data: []byte(`{"fail":true}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: t1},
			journal.Record{Type: journal.TypeClock, UnixNanos: t1 + int64(5*time.Millisecond)},
			marker(journal.MarkerError, "lease check failed"),
		)

		vs, err := replay.Variants(j)
		if err != nil {
			t.Fatal(err)
		}
		var intraVar *journal.Journal
		for _, v := range vs {
			info := v.Header.Meta.Variant
			if info.Kind == replay.KindClock && strings.HasPrefix(info.Mutation, "intra-step clock stepped backward ") {
				var clocks []int64
				for _, r := range v.Records {
					if r.Type == journal.TypeClock {
						clocks = append(clocks, r.UnixNanos)
					}
				}
				if len(clocks) != 2 || clocks[1] >= clocks[0] {
					t.Fatalf("%s: expected clock[1] < clock[0], got %v", info.Mutation, clocks)
				}
				if intraVar == nil {
					intraVar = v
				}
			}
		}
		if intraVar == nil {
			t.Fatal("expected intra-step backward clock variant")
		}

		// Test invariant violation on intra-step backward clock variant (using non-erroring input).
		intraHealthy := *intraVar
		intraHealthy.Records = append([]journal.Record(nil), intraVar.Records...)
		for i := range intraHealthy.Records {
			if intraHealthy.Records[i].Type == journal.TypeInput {
				intraHealthy.Records[i].Data = []byte(`{"fail":false}`)
			}
		}
		resBuggy, err := replay.Run(&intraHealthy, newIntraHandler(false))
		if err != nil {
			t.Fatal(err)
		}
		if resBuggy.Status != replay.StatusInvariantViolated || resBuggy.Invariant != "intra_step_non_negative" {
			t.Fatalf("buggy intra-step handler: got %s (%s), want invariant_violated(intra_step_non_negative)", resBuggy, resBuggy.Detail)
		}

		resFixedHealthy, err := replay.Run(&intraHealthy, newIntraHandler(true))
		if err != nil {
			t.Fatal(err)
		}
		if resFixedHealthy.Status != replay.StatusOK {
			t.Fatalf("monotonic intra-step handler: got %s (%s), want ok", resFixedHealthy, resFixedHealthy.Detail)
		}
	})
}

func TestBillingBoundaryBreaksUnderCalendarBoundaryJump(t *testing.T) {
	// Buggy handler opens an invoice in step 0 and closes it in step 1, assuming
	// both timestamps fall on the same UTC month/day (fails when straddling
	// midnight or month-end). Fixed handler pins the billing period on open.
	newBilling := func(pinPeriod bool) func() kavach.Handler {
		return func() kavach.Handler {
			var openPeriod string
			var crossBoundary bool
			return &invHandler{
				handle: func(env kavach.Env, in kavach.Input) error {
					now := env.Now().UTC()
					var ev struct {
						Op string `json:"op"`
					}
					if err := json.Unmarshal(in.Data, &ev); err != nil {
						return err
					}
					switch ev.Op {
					case "open":
						openPeriod = now.Format("2006-01-02")
						env.Emit("invoice", []byte(openPeriod))
					case "close":
						period := now.Format("2006-01-02")
						if !pinPeriod && period != openPeriod {
							crossBoundary = true
						}
						if now.Day() == 1 && now.Hour() == 0 && now.Minute() == 0 && now.Second() == 0 && !pinPeriod {
							return errors.New("billing rollover panic")
						}
						env.Emit("invoice", []byte("closed"))
					}
					return nil
				},
				inv: kavach.Invariant{
					Name: "single_period_invoice",
					Check: func() error {
						if crossBoundary {
							return errors.New("invoice straddled calendar boundary without pinned period")
						}
						return nil
					},
				},
			}
		}
	}

	t0 := time.Date(2026, 3, 15, 14, 22, 10, 0, time.UTC).UnixNano()
	t1 := t0 + int64(5*time.Second)
	j := makeJSONIncidentJournal(
		[]string{`{"op":"open"}`, `{"op":"close"}`},
		[]int64{t0, t1},
		nil,
	)

	vs, err := replay.Variants(j)
	if err != nil {
		t.Fatal(err)
	}

	seenBoundaries := map[string]bool{}
	var straddleDayVar *journal.Journal
	for _, v := range vs {
		info := v.Header.Meta.Variant
		if info.Kind != replay.KindClock {
			continue
		}
		if strings.HasPrefix(info.Mutation, "calendar boundary clock jump ") {
			seenBoundaries[info.Mutation] = true
			if info.Mutation == "calendar boundary clock jump @day" {
				straddleDayVar = v
			}
		}
	}

	for _, baseLabel := range []string{"@hour", "@day", "@month", "@year"} {
		for _, suffix := range []string{"", "-2s", "+2s"} {
			want := "calendar boundary clock jump " + baseLabel + suffix
			if !seenBoundaries[want] {
				t.Fatalf("missing calendar boundary variant %q", want)
			}
		}
	}

	resBuggy, err := replay.Run(straddleDayVar, newBilling(false))
	if err != nil {
		t.Fatal(err)
	}
	if resBuggy.Status != replay.StatusInvariantViolated || resBuggy.Invariant != "single_period_invoice" {
		t.Fatalf("buggy billing handler on @day boundary: got %s (%s), want invariant_violated(single_period_invoice)", resBuggy, resBuggy.Detail)
	}

	resFixed, err := replay.Run(straddleDayVar, newBilling(true))
	if err != nil {
		t.Fatal(err)
	}
	if resFixed.Status != replay.StatusOK {
		t.Fatalf("pinned billing handler on @day boundary: got %s (%s), want ok", resFixed, resFixed.Detail)
	}
}

func TestAmbiguousCommitRetriesAndIdempotentUpsert(t *testing.T) {
	t.Run("sql-insert-23505", func(t *testing.T) {
		newOrderHandler := func(idempotent bool) func() kavach.Handler {
			return func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					_, err := env.Query("pg:insert", []byte(`{"sql":"INSERT INTO orders (id, amount) VALUES ($1, $2)","args":["ord_1",100]}`))
					if err != nil {
						if idempotent && strings.Contains(err.Error(), "SQLSTATE 23505") {
							env.Emit("orders:created", []byte(`{"id":"ord_1","status":"ok"}`))
							return nil
						}
						return err
					}
					env.Emit("orders:created", []byte(`{"id":"ord_1","status":"ok"}`))
					return nil
				})
			}
		}

		opts := testOptions(t)
		opts.Gateway = func(gateway string, request []byte) ([]byte, error) {
			return []byte(`[{"id":"ord_1"}]`), nil
		}
		rec := newRecorder(t, newOrderHandler(false)(), opts)
		if err := feed(t, rec, `{"order_id":"ord_1","amount":100}`); err != nil {
			t.Fatal(err)
		}
		if err := rec.Flush(true); err != nil {
			t.Fatal(err)
		}
		j, err := journal.ReadFile(rec.File())
		if err != nil {
			t.Fatal(err)
		}

		// Default BaselineFaultVariants must NOT include ambiguous-commit (keeps existing suites stable).
		defFvs, err := replay.BaselineFaultVariants(j, 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, fv := range defFvs {
			if strings.Contains(fv.Header.Meta.Variant.Mutation, "ambiguous-commit") {
				t.Fatalf("default BaselineFaultVariants unexpectedly included ambiguous-commit: %s", fv.Header.Meta.Variant.Mutation)
			}
		}

		// With IncludeAmbiguousCommit: true, Attempt 1 gets timeout/EOF/reset and Attempt 2 gets SQLSTATE 23505.
		ambFvs, err := replay.BaselineFaultVariantsWithOptions(j, 64, replay.FaultVariantOptions{
			IncludeAmbiguousCommit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		saw23505 := false
		for _, fv := range ambFvs {
			m := fv.Header.Meta.Variant.Mutation
			if strings.Contains(m, "ambiguous-commit") && strings.Contains(m, "SQLSTATE 23505") {
				saw23505 = true
				var gwErrs []string
				for _, r := range fv.Records {
					if r.Type == journal.TypeGateway && r.Error != "" {
						gwErrs = append(gwErrs, r.Error)
					}
				}
				if len(gwErrs) != 2 || gwErrs[1] != "ERROR: duplicate key value violates unique constraint (SQLSTATE 23505)" {
					t.Fatalf("unexpected ambiguous-commit gateway errors: %v", gwErrs)
				}
			}
		}
		if !saw23505 {
			t.Fatal("expected SQLSTATE 23505 ambiguous-commit variant")
		}

		// Non-idempotent vs non-idempotent fails; non-idempotent vs idempotent upsert passes!
		vFail, err := replay.Verify(j, newOrderHandler(false), newOrderHandler(false), replay.VerifyOptions{
			MinVariants:            1,
			IncludeAmbiguousCommit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if vFail.Status != replay.StatusVariantFailed {
			t.Fatalf("non-idempotent vs non-idempotent: got %s (%s), want variant_failed", vFail, vFail.Detail)
		}

		vPass, err := replay.Verify(j, newOrderHandler(false), newOrderHandler(true), replay.VerifyOptions{
			MinVariants:            1,
			IncludeAmbiguousCommit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if vPass.Status != replay.StatusFixed {
			t.Fatalf("non-idempotent vs idempotent upsert: got %s (%s), want fixed", vPass, vPass.Detail)
		}
	})

	t.Run("http-post-409-and-redis-set-hset-vs-zadd-select", func(t *testing.T) {
		newChargeHandler := func(idempotent bool) func() kavach.Handler {
			return func() kavach.Handler {
				return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
					// Read SELECT + write POST + write SET + write ZADD.
					if _, err := env.Query("pg:select", []byte(`{"sql":"SELECT id FROM users WHERE deleted_at IS NULL","args":["u1"]}`)); err != nil {
						return err
					}
					if _, err := env.Query("http:POST", []byte(`{"method":"POST","url":"/v1/charges"}`)); err != nil {
						if !idempotent || !strings.Contains(err.Error(), "409 Conflict") {
							return err
						}
					}
					if _, err := env.Query("redis:set", []byte(`{"cmd":"SET","key":"idem:ch_1"}`)); err != nil {
						if !idempotent || !strings.Contains(err.Error(), "ERR key already exists") {
							return err
						}
					}
					if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"charges","args":["charges",1,"ch_1"]}`)); err != nil {
						return err
					}
					env.Emit("charges:done", []byte("ch_1"))
					return nil
				})
			}
		}

		opts := testOptions(t)
		opts.Gateway = func(gateway string, request []byte) ([]byte, error) {
			return []byte("ok"), nil
		}
		rec := newRecorder(t, newChargeHandler(false)(), opts)
		if err := feed(t, rec, `{"id":"ch_1"}`); err != nil {
			t.Fatal(err)
		}
		if err := rec.Flush(true); err != nil {
			t.Fatal(err)
		}
		j, err := journal.ReadFile(rec.File())
		if err != nil {
			t.Fatal(err)
		}

		fvs, err := replay.BaselineFaultVariantsWithOptions(j, 64, replay.FaultVariantOptions{
			IncludeAmbiguousCommit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var sawHTTP409, sawRedisExists bool
		for _, fv := range fvs {
			m := fv.Header.Meta.Variant.Mutation
			if !strings.Contains(m, "ambiguous-commit") {
				continue
			}
			if strings.Contains(m, "pg:select") || strings.Contains(m, "redis:zadd") {
				t.Fatalf("non-write / ZADD should not get ambiguous-commit: %s", m)
			}
			if strings.Contains(m, "http:POST") && strings.Contains(m, "409 Conflict") {
				sawHTTP409 = true
			}
			if strings.Contains(m, "redis:set") && strings.Contains(m, "ERR key already exists") {
				sawRedisExists = true
			}
		}
		if !sawHTTP409 || !sawRedisExists {
			t.Fatalf("expected HTTP 409 (%v) and Redis ERR key already exists (%v)", sawHTTP409, sawRedisExists)
		}

		vFixed, err := replay.Verify(j, newChargeHandler(false), newChargeHandler(true), replay.VerifyOptions{
			MinVariants:            1,
			IncludeAmbiguousCommit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if vFixed.Status != replay.StatusFixed {
			t.Fatalf("HTTP+Redis ambiguous-commit verify: got %s (%s), want fixed", vFixed, vFixed.Detail)
		}
	})

	t.Run("write-verbs-update-delete-put-hset-and-incident-options", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "api", Data: []byte(`{"op":"mutate"}`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "pg:exec", Request: []byte(`{"sql":"UPDATE items SET qty = $1 WHERE id = $2","args":[1,"i1"]}`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "pg:exec", Request: []byte(`{"sql":"DELETE FROM items WHERE id = $1","args":["i2"]}`), Response: []byte(`1`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "http:PUT", Request: []byte(`{"method":"PUT","url":"/v1/items/i1"}`), Response: []byte(`{"ok":true}`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "redis:hset", Request: []byte(`{"cmd":"HSET","key":"item:i1"}`), Response: []byte(`1`)},
			marker(journal.MarkerError, "downstream failure"),
		)
		vs, err := replay.VariantsWithOptions(j, replay.VariantOptions{
			ExcludeKinds:           []string{replay.KindField, replay.KindPair, replay.KindMove, replay.KindDrop, replay.KindDuplicate, replay.KindClock},
			IncludeAmbiguousCommit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		verbsMatched := map[string]bool{}
		for _, v := range vs {
			m := v.Header.Meta.Variant.Mutation
			if !strings.Contains(m, "ambiguous-commit") {
				continue
			}
			for _, gw := range []string{"pg:exec #1", "pg:exec #2", "http:PUT #3", "redis:hset #4"} {
				if strings.Contains(m, gw) {
					verbsMatched[gw] = true
				}
			}
		}
		for _, want := range []string{"pg:exec #1", "pg:exec #2", "http:PUT #3", "redis:hset #4"} {
			if !verbsMatched[want] {
				t.Fatalf("expected ambiguous-commit variant for %s", want)
			}
		}
	})
}

func TestStaleReadInjection(t *testing.T) {
	t.Run("cross-step-stale-read", func(t *testing.T) {
		// Model a handler where step 0 reads version 1 and step 1 reads version 2,
		// so if stale-read replays step 0's version 1 in step 1, unguarded handler regresses.
		newVersioned := func(guardStale bool) func() kavach.Handler {
			return func() kavach.Handler {
				var highWater int
				var regressed bool
				return &invHandler{
					handle: func(env kavach.Env, in kavach.Input) error {
						raw, err := env.Query("pg:select", []byte(`{"sql":"SELECT version FROM orders WHERE id = $1","args":["ord_1"]}`))
						if err != nil {
							return err
						}
						var resp struct {
							Version int `json:"version"`
						}
						if err := json.Unmarshal(raw, &resp); err != nil {
							return err
						}
						if resp.Version < highWater {
							if guardStale {
								env.Emit("order:state", []byte(fmt.Sprintf(`{"version":%d}`, highWater)))
								return nil
							}
							regressed = true
						}
						highWater = resp.Version
						env.Emit("order:state", raw)
						return nil
					},
					inv: kavach.Invariant{
						Name: "version_never_regresses",
						Check: func() error {
							if regressed {
								return errors.New("observed stale version regression")
							}
							return nil
						},
					},
				}
			}
		}

		callCount := 0
		opts := testOptions(t)
		opts.Gateway = func(gateway string, request []byte) ([]byte, error) {
			callCount++
			return []byte(fmt.Sprintf(`{"version":%d}`, callCount)), nil
		}
		rec := newRecorder(t, newVersioned(false)(), opts)
		if err := feed(t, rec, `{"op":"poll"}`, `{"op":"poll"}`, `{"op":"poll"}`); err != nil {
			t.Fatal(err)
		}
		if err := rec.Flush(true); err != nil {
			t.Fatal(err)
		}
		j, err := journal.ReadFile(rec.File())
		if err != nil {
			t.Fatal(err)
		}

		fvs, err := replay.BaselineFaultVariantsWithOptions(j, 64, replay.FaultVariantOptions{
			IncludeStaleReads: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sawStale := false
		for _, fv := range fvs {
			if strings.Contains(fv.Header.Meta.Variant.Mutation, "stale read") {
				sawStale = true
				break
			}
		}
		if !sawStale {
			t.Fatal("expected stale read variant")
		}

		vFail, err := replay.Verify(j, newVersioned(false), newVersioned(false), replay.VerifyOptions{
			MinVariants:       1,
			IncludeStaleReads: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if vFail.Status != replay.StatusVariantFailed || !strings.Contains(vFail.Detail, "version_never_regresses") {
			t.Fatalf("unguarded vs unguarded: got %s (%s), want variant_failed(version_never_regresses)", vFail, vFail.Detail)
		}

		vFixed, err := replay.Verify(j, newVersioned(false), newVersioned(true), replay.VerifyOptions{
			MinVariants:       1,
			IncludeStaleReads: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if vFixed.Status != replay.StatusFixed {
			t.Fatalf("unguarded vs guarded: got %s (%s), want fixed", vFixed, vFixed.Detail)
		}
	})

	t.Run("intra-step-stale-read", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "api", Data: []byte(`{"op":"sync"}`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT seq FROM cursor WHERE id = $1","args":["c1"]}`), Response: []byte(`{"seq":10}`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT seq FROM cursor WHERE id = $1","args":["c1"]}`), Response: []byte(`{"seq":11}`)},
		)
		fvs, err := replay.BaselineFaultVariantsWithOptions(j, 64, replay.FaultVariantOptions{
			IncludeStaleReads: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var stale *journal.Journal
		for _, fv := range fvs {
			if strings.Contains(fv.Header.Meta.Variant.Mutation, "stale read") {
				stale = fv
				break
			}
		}
		if stale == nil {
			t.Fatal("expected intra-step stale read variant")
		}
		var resps []string
		for _, r := range stale.Records {
			if r.Type == journal.TypeGateway {
				resps = append(resps, string(r.Response))
			}
		}
		if len(resps) != 2 || resps[0] != `{"seq":10}` || resps[1] != `{"seq":10}` {
			t.Fatalf("expected second read to receive stale response {\"seq\":10}, got %v", resps)
		}
	})

	t.Run("distinct-entity-args-not-mixed", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "api", Data: []byte(`{"sub":"sub_a"}`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT plan FROM subscriptions WHERE id = $1","args":["sub_a"]}`), Response: []byte(`{"plan":"pro"}`)},
			journal.Record{Type: journal.TypeInput, Source: "api", Data: []byte(`{"sub":"sub_b"}`)},
			journal.Record{Type: journal.TypeGateway, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT plan FROM subscriptions WHERE id = $1","args":["sub_b"]}`), Response: []byte(`{"plan":"free"}`)},
		)
		fvs, err := replay.BaselineFaultVariantsWithOptions(j, 64, replay.FaultVariantOptions{
			IncludeStaleReads: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, fv := range fvs {
			if strings.Contains(fv.Header.Meta.Variant.Mutation, "stale read") {
				t.Fatalf("unexpected stale read across distinct entity args: %s", fv.Header.Meta.Variant.Mutation)
			}
		}
	})
}

func TestExcludeKindsFiltering(t *testing.T) {
	t.Run("VariantsWithOptions", func(t *testing.T) {
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"amount":50,"tag":"a"}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: 1_700_000_000_000_000_000},
			journal.Record{Type: journal.TypeGateway, Gateway: "http:POST /pay", Request: []byte(`{"amount":50}`), Response: []byte(`{"ok":true}`)},
			journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"amount":100,"tag":"b"}`)},
			journal.Record{Type: journal.TypeClock, UnixNanos: 1_700_000_005_000_000_000},
			journal.Record{Type: journal.TypeGateway, Gateway: "http:POST /pay", Request: []byte(`{"amount":100}`), Response: []byte(`{"ok":true}`)},
			marker(journal.MarkerError, "boom"),
		)

		vsNoClockNoGW, err := replay.VariantsWithOptions(j, replay.VariantOptions{
			ExcludeKinds: []string{replay.KindClock, replay.KindGatewayFault},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(vsNoClockNoGW) == 0 {
			t.Fatal("expected remaining variants when only clock and gateway_fault are excluded")
		}
		for i, v := range vsNoClockNoGW {
			info := v.Header.Meta.Variant
			if info.ID != i+1 {
				t.Fatalf("variant %d has non-contiguous ID %d", i, info.ID)
			}
			if info.Kind == replay.KindClock || info.Kind == replay.KindGatewayFault {
				t.Fatalf("excluded kind %q leaked into VariantsWithOptions: %s", info.Kind, info.Mutation)
			}
		}

		allExcluded, err := replay.VariantsWithOptions(j, replay.VariantOptions{
			ExcludeKinds: []string{
				replay.KindField, replay.KindPair, replay.KindMove,
				replay.KindDrop, replay.KindDuplicate, replay.KindClock, replay.KindGatewayFault,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(allExcluded) != 0 {
			t.Fatalf("expected 0 variants when all kinds excluded, got %d", len(allExcluded))
		}
	})

	t.Run("BaselineFaultVariantsWithOptions-and-VerifyOptions", func(t *testing.T) {
		j := recordHealthyLagoBaseline(t)
		invPath := writeLagoInvariants(t)

		none, err := replay.BaselineFaultVariantsWithOptions(j, 32, replay.FaultVariantOptions{
			ExcludeKinds: []string{replay.KindGatewayFault},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(none) != 0 {
			t.Fatalf("expected 0 variants when gateway_fault excluded, got %d", len(none))
		}

		filtered, err := replay.BaselineFaultVariantsWithOptions(j, 64, replay.FaultVariantOptions{
			ExcludeKinds: []string{replay.KindClock, replay.KindDrop, replay.KindField},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(filtered) == 0 {
			t.Fatal("expected primary/double/alt gateway fault variants")
		}
		for _, fv := range filtered {
			m := fv.Header.Meta.Variant.Mutation
			if strings.Contains(m, "(clock ") || strings.Contains(m, "dropped)") {
				t.Fatalf("excluded sub-mutation leaked: %s", m)
			}
		}

		// VerifyWith on healthy baseline honors ExcludeKinds: []string{KindGatewayFault} -> StatusOK.
		vOK, err := replay.Verify(j, newLagoSim(lagoOld), newLagoSim(lagoFixed), replay.VerifyOptions{
			MinVariants:    5,
			InvariantsPath: invPath,
			ExcludeKinds:   []string{replay.KindGatewayFault},
		})
		if err != nil {
			t.Fatal(err)
		}
		if vOK.Status != replay.StatusOK || vOK.Candidates != 0 {
			t.Fatalf("expected ok with 0 candidates when gateway_fault excluded, got %s (candidates=%d)", vOK, vOK.Candidates)
		}

		// VerifyWith on incident honors ExcludeKinds.
		inc := crashJournal(t)
		vInc, err := replay.Verify(inc, newWallet, fixedWallet, replay.VerifyOptions{
			MinVariants:  1,
			ExcludeKinds: []string{replay.KindClock, replay.KindMove, replay.KindDrop, replay.KindDuplicate},
		})
		if err != nil {
			t.Fatal(err)
		}
		if vInc.Status != replay.StatusUnverified || vInc.Candidates != 0 {
			t.Fatalf("expected unverified with 0 candidates when all non-JSON kinds excluded, got %s (candidates=%d)", vInc, vInc.Candidates)
		}
	})
}
