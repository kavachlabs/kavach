package replay_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func TestIsMutatingGateway(t *testing.T) {
	cases := []struct {
		target string
		want   bool
	}{
		// Redis read-only commands (Section 4.1)
		{"redis:get", false},
		{"redis:mget", false},
		{"redis:hget", false},
		{"redis:hgetall", false},
		{"redis:smembers", false},
		{"redis:sismember", false},
		{"redis:zrange", false},
		{"redis:zscore", false},
		{"redis:exists", false},
		{"redis:ttl", false},
		{"redis:pttl", false},
		{"redis:ping", false},
		{"REDIS:GET", false},

		// Redis mutating commands (Section 4.1) + unknown redis command
		{"redis:set", true},
		{"redis:setnx", true},
		{"redis:mset", true},
		{"redis:del", true},
		{"redis:unlink", true},
		{"redis:hset", true},
		{"redis:hdel", true},
		{"redis:sadd", true},
		{"redis:srem", true},
		{"redis:zadd", true},
		{"redis:zrem", true},
		{"redis:lpush", true},
		{"redis:rpush", true},
		{"redis:xadd", true},
		{"redis:incr", true},
		{"redis:decr", true},
		{"redis:expire", true},
		{"redis:publish", true},
		{"redis:eval", true},
		{"redis:evalsha", true},
		{"redis:custom_write", true},
		{"REDIS:ZADD", true},

		// SQL / Postgres read-only ops (Section 4.1)
		{"pg:select", false},
		{"pg:ping", false},
		{"pg:explain", false},
		{"pg:describe", false},
		{"sql:select", false},
		{"sql:ping", false},
		{"sql:explain", false},
		{"PG:SELECT", false},

		// SQL / Postgres mutating ops (Section 4.1)
		{"pg:insert", true},
		{"pg:update", true},
		{"pg:delete", true},
		{"pg:upsert", true},
		{"pg:exec", true},
		{"pg:copy", true},
		{"pg:ddl", true},
		{"pg:tx_commit", true},
		{"sql:insert", true},
		{"sql:update", true},
		{"sql:delete", true},
		{"sql:upsert", true},
		{"sql:exec", true},
		{"sql:copy", true},
		{"sql:ddl", true},
		{"sql:tx_commit", true},
		{"pgx:insert", true},

		// HTTP read-only methods (Section 4.1)
		{"http:GET", false},
		{"http:HEAD", false},
		{"http:OPTIONS", false},
		{"http:GET fx.svc/v1/fx", false},
		{"https:get api.example.com/items", false},

		// HTTP mutating methods (Section 4.1)
		{"http:POST", true},
		{"http:PUT", true},
		{"http:PATCH", true},
		{"http:DELETE", true},
		{"http:POST stripe.com/v1/charges", true},
		{"https:delete /v1/orders/42", true},

		// Empty / opaque lookup gateways
		{"", false},
		{"fx", false},
		{"geo:lookup", false},
	}

	for _, tc := range cases {
		if got := replay.IsMutatingGateway(tc.target); got != tc.want {
			t.Errorf("IsMutatingGateway(%q) = %v, want %v", tc.target, got, tc.want)
		}
	}
}

func TestEffectsJournalReconstructionOrder(t *testing.T) {
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"transaction_id":"tx_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1","key":"sub_1"}`), Response: []byte(`[{"id":"ch_1"}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"transaction_id":"tx_1","key":"tx_1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_charged_in_advance", Data: []byte(`plain-text-payload`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"subscription_refreshed_v2"}`), Error: "LOADING Redis is loading"},
		journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerError, Message: "LOADING Redis is loading"},
	)

	steps, err := replay.StepsFromJournal(j)
	if err != nil {
		t.Fatalf("StepsFromJournal: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("got %d steps, want 1", len(steps))
	}
	st := steps[0]
	if st.Seq != 1 {
		t.Fatalf("step seq = %d, want 1", st.Seq)
	}
	if len(st.Outputs) != 2 {
		t.Fatalf("outputs len = %d, want 2 (backwards compatible)", len(st.Outputs))
	}
	if st.Error != "LOADING Redis is loading" {
		t.Fatalf("step error = %q", st.Error)
	}
	if len(st.Effects) != 4 {
		t.Fatalf("effects len = %d, want 4: %+v", len(st.Effects), st.Effects)
	}

	want := []struct {
		order    int
		kind     string
		target   string
		key      string
		mutating bool
		errStr   string
	}{
		{0, replay.EffectKindGateway, "pg:select", "sub_1", false, ""},
		{1, replay.EffectKindOutput, "kafka:events_enriched", "tx_1", true, ""},
		{2, replay.EffectKindOutput, "kafka:events_charged_in_advance", "", true, ""},
		{3, replay.EffectKindGateway, "redis:zadd", "subscription_refreshed_v2", true, "LOADING Redis is loading"},
	}
	for i, w := range want {
		e := st.Effects[i]
		if e.Order != w.order || e.Kind != w.kind || e.Target != w.target || e.Key != w.key || e.Mutating != w.mutating || e.Err != w.errStr {
			t.Errorf("effect[%d] = %+v, want %+v", i, e, w)
		}
	}

	// Ensure Result/StepResult with plain-text output data still marshals cleanly as JSON.
	if _, err := json.Marshal(steps); err != nil {
		t.Fatalf("json.Marshal(steps) failed: %v", err)
	}
}

func TestEffectsInProcessAndHostWireOrder(t *testing.T) {
	// 1. In-process replay preserves exact interleaved gateway + output order.
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[{"id":"1"}]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub_1"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_charged_in_advance", Data: []byte(`{"id":"1"}`)},
	)

	h := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if _, err := env.Query("pg:select", []byte(`{"sql":"SELECT 1"}`)); err != nil {
				return err
			}
			env.Emit("kafka:events_enriched", []byte(`{"id":"1"}`))
			if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"sub_1"}`)); err != nil {
				return err
			}
			env.Emit("kafka:events_charged_in_advance", []byte(`{"id":"1"}`))
			return nil
		})
	}

	res, err := replay.Run(j, h)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Passed() || len(res.Steps) != 1 {
		t.Fatalf("unexpected result: %s (%s)", res, res.Detail)
	}
	wantTargets := []string{"pg:select", "kafka:events_enriched", "redis:zadd", "kafka:events_charged_in_advance"}
	wantMut := []bool{false, true, true, true}
	gotEffects := res.Steps[0].Effects
	if len(gotEffects) != len(wantTargets) {
		t.Fatalf("in-process effects len = %d, want %d: %+v", len(gotEffects), len(wantTargets), gotEffects)
	}
	for i := range wantTargets {
		if gotEffects[i].Order != i || gotEffects[i].Target != wantTargets[i] || gotEffects[i].Mutating != wantMut[i] {
			t.Errorf("in-process effect[%d] = %+v, want target=%s mutating=%v", i, gotEffects[i], wantTargets[i], wantMut[i])
		}
	}
	if len(res.Steps[0].Outputs) != 2 {
		t.Fatalf("in-process outputs len = %d, want 2", len(res.Steps[0].Outputs))
	}

	// 2. Host protocol replay preserves exact wire order across gateway + emit messages.
	hostJ := hostJournal(nil,
		opsInput(`[{"op":"gateway","gateway":"pg:select","request":"q1"},{"op":"emit","sink":"kafka:events_enriched","data":"{\"id\":\"1\"}"},{"op":"gateway","gateway":"redis:zadd","request":"{\"key\":\"k1\"}"},{"op":"emit","sink":"kafka:events_charged_in_advance","data":"{\"id\":\"1\"}"}]`),
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte("q1"), Response: []byte("r1")},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"key":"k1"}`), Response: []byte("1")},
		trace("r1"),
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
		trace("1"),
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_charged_in_advance", Data: []byte(`{"id":"1"}`)},
	)

	hres, err := replay.RunHost(hostJ, conformanceHost(t))
	if err != nil {
		t.Fatalf("RunHost: %v", err)
	}
	if hres.Status != replay.StatusOK || len(hres.Steps) != 1 {
		t.Fatalf("RunHost: %s (%s)", hres, hres.Detail)
	}
	// conformance-host emits a "trace" output after each gateway response, so exact wire order is:
	// pg:select -> trace -> kafka:events_enriched -> redis:zadd -> trace -> kafka:events_charged_in_advance
	wantHost := []struct {
		kind     string
		target   string
		mutating bool
	}{
		{replay.EffectKindGateway, "pg:select", false},
		{replay.EffectKindOutput, "trace", true},
		{replay.EffectKindOutput, "kafka:events_enriched", true},
		{replay.EffectKindGateway, "redis:zadd", true},
		{replay.EffectKindOutput, "trace", true},
		{replay.EffectKindOutput, "kafka:events_charged_in_advance", true},
	}
	he := hres.Steps[0].Effects
	if len(he) != len(wantHost) {
		t.Fatalf("host effects len = %d, want %d: %+v", len(he), len(wantHost), he)
	}
	for i, w := range wantHost {
		if he[i].Order != i || he[i].Kind != w.kind || he[i].Target != w.target || he[i].Mutating != w.mutating {
			t.Errorf("host effect[%d] = %+v, want %+v", i, he[i], w)
		}
	}
	if _, err := json.Marshal(hres); err != nil {
		t.Fatalf("json.Marshal(hres): %v", err)
	}
}

func TestReplayRepeatDetectsEffectOrderVolatility(t *testing.T) {
	// 1. In-process: stable handler vs volatile handler across Repeat runs.
	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "sink:a", Data: []byte(`"a"`)},
		journal.Record{Type: journal.TypeOutput, Sink: "sink:b", Data: []byte(`"b"`)},
		journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerError, Message: "recorded failure"},
	)

	stable := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			env.Emit("sink:a", []byte(`"a"`))
			env.Emit("sink:b", []byte(`"b"`))
			return nil
		})
	}
	resStable, err := replay.RunWith(j, stable, replay.Options{Repeat: 3})
	if err != nil {
		t.Fatalf("RunWith stable: %v", err)
	}
	if resStable.EffectOrderVolatile || resStable.Steps[0].EffectOrderVolatile {
		t.Fatalf("stable handler flagged volatile: result=%v step=%v", resStable.EffectOrderVolatile, resStable.Steps[0].EffectOrderVolatile)
	}

	var runCounter atomic.Int32
	volatile := func() kavach.Handler {
		run := runCounter.Add(1)
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if run%2 == 1 {
				env.Emit("sink:a", []byte(`"a"`))
				env.Emit("sink:b", []byte(`"b"`))
			} else {
				env.Emit("sink:b", []byte(`"b"`))
				env.Emit("sink:a", []byte(`"a"`))
			}
			return nil
		})
	}
	resVol, err := replay.RunWith(j, volatile, replay.Options{Repeat: 3})
	if err != nil {
		t.Fatalf("RunWith volatile: %v", err)
	}
	if !resVol.EffectOrderVolatile || !resVol.Steps[0].EffectOrderVolatile {
		t.Fatalf("volatile handler not flagged: result=%v step=%v", resVol.EffectOrderVolatile, resVol.Steps[0].EffectOrderVolatile)
	}

	// 2. Host subprocess with Repeat: shell host alternates emit order using a temp state file.
	counterFile := filepath.Join(t.TempDir(), "run_count")
	scriptBody := fmt.Sprintf(
		`read hello; echo '{"t":"ready","protocol":1,"invariants":[],"environment":{}}'; `+
			`read step; `+
			`if [ -f %q ]; then `+
			`echo '{"t":"emit","sink":"sink:b","data":"ImIi"}'; echo '{"t":"emit","sink":"sink:a","data":"ImEi"}'; `+
			`else touch %q; `+
			`echo '{"t":"emit","sink":"sink:a","data":"ImEi"}'; echo '{"t":"emit","sink":"sink:b","data":"ImIi"}'; `+
			`fi; `+
			`echo '{"t":"done","outcome":"ok"}'; read end`,
		counterFile, counterFile,
	)
	hostScript := filepath.Join(t.TempDir(), "volatile-host.sh")
	if err := os.WriteFile(hostScript, []byte("#!/bin/sh\n"+scriptBody+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	hres, err := replay.RunHostWith(j, hostScript, replay.Options{Repeat: 2})
	if err != nil {
		t.Fatalf("RunHostWith repeat: %v", err)
	}
	if !hres.EffectOrderVolatile || !hres.Steps[0].EffectOrderVolatile {
		t.Fatalf("volatile host not flagged: result=%v step=%v", hres.EffectOrderVolatile, hres.Steps[0].EffectOrderVolatile)
	}

	// 3. HostPool.RunWith with Repeat also flags volatility and cleanly releases pooled hosts.
	if err := os.Remove(counterFile); err != nil {
		t.Fatal(err)
	}
	pool, err := replay.NewHostPool(hostScript)
	if err != nil {
		t.Fatalf("NewHostPool: %v", err)
	}
	defer pool.Close()
	pres, err := pool.RunWith(j, replay.Options{Repeat: 2})
	if err != nil {
		t.Fatalf("HostPool.RunWith repeat: %v", err)
	}
	if !pres.EffectOrderVolatile || !pres.Steps[0].EffectOrderVolatile {
		t.Fatalf("pooled volatile host not flagged: result=%v step=%v", pres.EffectOrderVolatile, pres.Steps[0].EffectOrderVolatile)
	}
}

func TestDetectReorderedEffects(t *testing.T) {
	// Section 4.3 canonical Lago example: read-only gateways ignored, consecutive
	// duplicates collapsed, swapped mutating pairs recorded accurately.
	oldSteps := []replay.StepResult{
		{
			Seq: 3,
			Effects: []replay.EffectEvent{
				{Order: 0, Kind: replay.EffectKindGateway, Target: "pg:select", Mutating: false},
				{Order: 1, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
				{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true}, // consecutive dup
				{Order: 3, Kind: replay.EffectKindGateway, Target: "redis:get", Mutating: false},
				{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
				{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
			},
		},
	}
	newSteps := []replay.StepResult{
		{
			Seq: 3,
			Effects: []replay.EffectEvent{
				{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:get", Mutating: false},
				{Order: 1, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				{Order: 2, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true}, // consecutive dup
				{Order: 3, Kind: replay.EffectKindGateway, Target: "pg:select", Mutating: false},
				{Order: 4, Kind: replay.EffectKindOutput, Target: "kafka:events_enriched", Mutating: true},
				{Order: 5, Kind: replay.EffectKindOutput, Target: "kafka:events_charged_in_advance", Mutating: true},
			},
		},
	}

	got := replay.DetectReorderedEffects(oldSteps, newSteps)
	if len(got) != 1 {
		t.Fatalf("got %d reordered entries, want 1: %+v", len(got), got)
	}
	re := got[0]
	wantOld := []string{"kafka:events_enriched", "kafka:events_charged_in_advance", "redis:zadd"}
	wantNew := []string{"redis:zadd", "kafka:events_enriched", "kafka:events_charged_in_advance"}
	wantPairs := []replay.SwappedPair{
		{Before: "kafka:events_enriched", After: "redis:zadd"},
		{Before: "kafka:events_charged_in_advance", After: "redis:zadd"},
	}
	if re.Step != 3 {
		t.Errorf("Step = %d, want 3", re.Step)
	}
	if !reflect.DeepEqual(re.OldOrder, wantOld) {
		t.Errorf("OldOrder = %v, want %v", re.OldOrder, wantOld)
	}
	if !reflect.DeepEqual(re.NewOrder, wantNew) {
		t.Errorf("NewOrder = %v, want %v", re.NewOrder, wantNew)
	}
	if !reflect.DeepEqual(re.SwappedPairs, wantPairs) {
		t.Errorf("SwappedPairs = %+v, want %+v", re.SwappedPairs, wantPairs)
	}

	// Verify JSON field names match Section 4.3 schema.
	raw, err := json.Marshal(re)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"step", "old_order", "new_order", "swapped_pairs"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing JSON key %q in %s", k, raw)
		}
	}

	// Read-only reordering + consecutive dedup + added/removed targets must NOT fire.
	noReorderOld := []replay.StepResult{
		{
			Seq: 1,
			Effects: []replay.EffectEvent{
				{Order: 0, Kind: replay.EffectKindGateway, Target: "pg:select", Mutating: false},
				{Order: 1, Kind: replay.EffectKindGateway, Target: "redis:get", Mutating: false},
				{Order: 2, Kind: replay.EffectKindOutput, Target: "kafka:a", Mutating: true},
				{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:a", Mutating: true},
				{Order: 4, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				{Order: 5, Kind: replay.EffectKindOutput, Target: "kafka:a", Mutating: true},
			},
		},
	}
	noReorderNew := []replay.StepResult{
		{
			Seq: 1,
			Effects: []replay.EffectEvent{
				{Order: 0, Kind: replay.EffectKindGateway, Target: "redis:get", Mutating: false},
				{Order: 1, Kind: replay.EffectKindGateway, Target: "pg:select", Mutating: false},
				{Order: 2, Kind: replay.EffectKindGateway, Target: "http:POST /audit", Mutating: true}, // newly added
				{Order: 3, Kind: replay.EffectKindOutput, Target: "kafka:a", Mutating: true},
				{Order: 4, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				{Order: 5, Kind: replay.EffectKindGateway, Target: "redis:zadd", Mutating: true},
				{Order: 6, Kind: replay.EffectKindOutput, Target: "kafka:a", Mutating: true},
			},
		},
	}
	if reorders := replay.DetectReorderedEffects(noReorderOld, noReorderNew); len(reorders) != 0 {
		t.Fatalf("expected no reorders, got %+v", reorders)
	}
}

func TestVerifyReorderedEffectsWarningStrictAndCausalOrder(t *testing.T) {
	// Incident fixture: step 1 succeeds emitting kafka:events_enriched then redis:zadd;
	// step 2 fails on nil/bad field after emitting kafka:events_enriched and calling redis:zadd.
	type payload struct {
		ID  string `json:"id"`
		Bad bool   `json:"bad,omitempty"`
	}
	makeHandler := func(reorder, fix bool) func() kavach.Handler {
		return func() kavach.Handler {
			return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
				var p payload
				if err := json.Unmarshal(in.Data, &p); err != nil {
					return err
				}
				if _, err := env.Query("pg:select", []byte(`{"sql":"SELECT 1"}`)); err != nil {
					return err
				}
				if reorder {
					if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"sub"}`)); err != nil {
						return err
					}
					env.Emit("kafka:events_enriched", []byte(`{"id":"`+p.ID+`"}`))
				} else {
					env.Emit("kafka:events_enriched", []byte(`{"id":"`+p.ID+`"}`))
					if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"sub"}`)); err != nil {
						return err
					}
				}
				if p.Bad && !fix {
					return errors.New("boom on bad event")
				}
				return nil
			})
		}
	}

	j := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"id":"ok_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"ok_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:2", Data: []byte(`{"id":"bad_1","bad":true}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"bad_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub"}`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeMarker, Kind: journal.MarkerError, Message: "boom on bad event"},
	)

	// 1. Default policy: reorder emits prominent warning and ReorderedEffects, verdict stays fixed.
	vWarn, err := replay.Verify(j, makeHandler(false, false), makeHandler(true, true), replay.VerifyOptions{
		MinVariants: -1,
	})
	if err != nil {
		t.Fatalf("Verify warning mode: %v", err)
	}
	if vWarn.Status != replay.StatusFixed || !vWarn.Passed() {
		t.Fatalf("warning mode: got %s (%s), want fixed", vWarn, vWarn.Detail)
	}
	if len(vWarn.ReorderedEffects) != 2 {
		t.Fatalf("warning mode: got %d ReorderedEffects, want 2: %+v", len(vWarn.ReorderedEffects), vWarn.ReorderedEffects)
	}
	if vWarn.ReorderedEffects[0].SwappedPairs[0] != (replay.SwappedPair{Before: "kafka:events_enriched", After: "redis:zadd"}) {
		t.Fatalf("unexpected swapped pair: %+v", vWarn.ReorderedEffects[0].SwappedPairs)
	}
	foundWarn := false
	for _, w := range vWarn.Warnings {
		if w.Code == replay.WarningReorderedEffects {
			foundWarn = true
			if !strings.Contains(w.Message, "redis:zadd") || !strings.Contains(w.Message, "kafka:events_enriched") {
				t.Errorf("warning message missing targets: %q", w.Message)
			}
		}
	}
	if !foundWarn {
		t.Fatalf("expected reordered_effects warning in %+v", vWarn.Warnings)
	}

	// 2. Strict policy (--strict-effect-order): upgrades to reordered_effects@N hard failure.
	vStrict, err := replay.Verify(j, makeHandler(false, false), makeHandler(true, true), replay.VerifyOptions{
		MinVariants:       -1,
		StrictEffectOrder: true,
	})
	if err != nil {
		t.Fatalf("Verify strict mode: %v", err)
	}
	if vStrict.Status != replay.VerdictReorderedEffects || replay.StatusReorderedEffects != replay.VerdictReorderedEffects {
		t.Fatalf("strict mode: status = %q, want %q", vStrict.Status, replay.VerdictReorderedEffects)
	}
	if vStrict.Passed() {
		t.Fatalf("strict mode should not pass")
	}
	if vStrict.Verdict != "reordered_effects@1" {
		t.Fatalf("strict mode verdict = %q, want reordered_effects@1", vStrict.Verdict)
	}
	if vStrict.Seq == nil || *vStrict.Seq != 1 {
		t.Fatalf("strict mode seq = %v, want 1", vStrict.Seq)
	}

	// 3. Matching causal_order invariant upgrades reorder to invariant_violated(<name>)@N.
	vCausal, err := replay.Verify(j, makeHandler(false, false), makeHandler(true, true), replay.VerifyOptions{
		MinVariants: -1,
		Invariants: []kconfig.InvariantRule{
			{
				Name:   "enriched_before_api_triggers",
				Kind:   kconfig.KindCausalOrder,
				Before: "kafka:events_enriched",
				After:  []string{"kafka:events_charged_in_advance", "redis:zadd"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Verify causal_order mode: %v", err)
	}
	if vCausal.Status != replay.StatusInvariantViolated || vCausal.Verdict != "invariant_violated(enriched_before_api_triggers)@1" {
		t.Fatalf("causal_order mode: got status=%s verdict=%s detail=%s", vCausal.Status, vCausal.Verdict, vCausal.Detail)
	}

	// 4. Clean fix preserving effect order passes even under StrictEffectOrder.
	vClean, err := replay.Verify(j, makeHandler(false, false), makeHandler(false, true), replay.VerifyOptions{
		MinVariants:       -1,
		StrictEffectOrder: true,
	})
	if err != nil {
		t.Fatalf("Verify clean strict mode: %v", err)
	}
	if vClean.Status != replay.StatusFixed || !vClean.Passed() || len(vClean.ReorderedEffects) != 0 {
		t.Fatalf("clean strict mode: got %s reordered=%+v", vClean, vClean.ReorderedEffects)
	}

	// 5. Healthy baseline (StatusOK) with reordered effects: warning by default, hard failure under StrictEffectOrder.
	healthyJ := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:1", Data: []byte(`{"id":"ok_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"ok_1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub"}`), Response: []byte(`1`)},
	)
	vHealthyWarn, err := replay.Verify(healthyJ, makeHandler(false, true), makeHandler(true, true), replay.VerifyOptions{
		MinVariants: -1,
	})
	if err != nil {
		t.Fatalf("Verify healthy warning mode: %v", err)
	}
	if vHealthyWarn.Status != replay.StatusOK || len(vHealthyWarn.ReorderedEffects) != 1 {
		t.Fatalf("healthy warning mode: got status=%s reordered=%+v", vHealthyWarn.Status, vHealthyWarn.ReorderedEffects)
	}
	vHealthyStrict, err := replay.Verify(healthyJ, makeHandler(false, true), makeHandler(true, true), replay.VerifyOptions{
		MinVariants:       -1,
		StrictEffectOrder: true,
	})
	if err != nil {
		t.Fatalf("Verify healthy strict mode: %v", err)
	}
	if vHealthyStrict.Status != replay.StatusReorderedEffects || vHealthyStrict.Verdict != "reordered_effects@1" {
		t.Fatalf("healthy strict mode: got status=%s verdict=%s", vHealthyStrict.Status, vHealthyStrict.Verdict)
	}

	// 6. Verify JSON marshaling of Verification includes reordered_effects and warnings.
	rawV, err := json.Marshal(vWarn)
	if err != nil {
		t.Fatalf("json.Marshal(vWarn): %v", err)
	}
	var vm map[string]any
	if err := json.Unmarshal(rawV, &vm); err != nil {
		t.Fatal(err)
	}
	if _, ok := vm["reordered_effects"]; !ok {
		t.Errorf("Verification JSON missing reordered_effects: %s", rawV)
	}
	if _, ok := vm["warnings"]; !ok {
		t.Errorf("Verification JSON missing warnings: %s", rawV)
	}
}

func TestOptionalKafkaCommitGateway(t *testing.T) {
	// Simulates a WrapCommitLoop handler whose CommitRecords calls
	// env.Query("kafka:commit", ...) to allow fault injection, treating
	// "kavach: no recorded response" as no fault and emitting Output("kafka:commit").
	makeCommitLoopHandler := func() kavach.Handler {
		return kavach.HandlerFunc(func(env kavach.Env, in kavach.Input) error {
			if _, err := env.Query("pg:select", []byte(`{"sql":"SELECT 1"}`)); err != nil {
				return err
			}
			env.Emit("kafka:events_enriched", []byte(`{"id":"1"}`))
			if _, err := env.Query("kafka:commit", []byte(`{"topic":"events","partition":0,"committed_offset":11}`)); err != nil {
				if !strings.Contains(err.Error(), "no recorded response") {
					return err
				}
			}
			env.Emit("kafka:commit", []byte(`{"topic":"events","partition":0,"committed_offset":11}`))
			if _, err := env.Query("redis:zadd", []byte(`{"cmd":"ZADD","key":"sub"}`)); err != nil {
				return err
			}
			return nil
		})
	}

	// 1. Strict mode on a v0.4 capsule lacking any recorded kafka:commit gateway record:
	// must NOT panic nondeterministic, must NOT bump Synthesized, and must NOT append
	// a spurious failed gateway EffectEvent before Output("kafka:commit").
	strictJ := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[]`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events_enriched", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:commit", Data: []byte(`{"topic":"events","partition":0,"committed_offset":11}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub"}`), Response: []byte(`1`)},
	)
	resStrict, err := replay.Run(strictJ, makeCommitLoopHandler)
	if err != nil {
		t.Fatalf("strict Run: %v", err)
	}
	if resStrict.Status != replay.StatusOK {
		t.Fatalf("strict kafka:commit without record: got %s (%s), want ok", resStrict, resStrict.Detail)
	}
	st := resStrict.Steps[0]
	if st.Synthesized != 0 {
		t.Errorf("strict Synthesized = %d, want 0", st.Synthesized)
	}
	wantEffects := []struct {
		kind   string
		target string
		errStr string
	}{
		{replay.EffectKindGateway, "pg:select", ""},
		{replay.EffectKindOutput, "kafka:events_enriched", ""},
		{replay.EffectKindOutput, "kafka:commit", ""},
		{replay.EffectKindGateway, "redis:zadd", ""},
	}
	if len(st.Effects) != len(wantEffects) {
		t.Fatalf("strict Effects len = %d, want %d: %+v", len(st.Effects), len(wantEffects), st.Effects)
	}
	for i, w := range wantEffects {
		if st.Effects[i].Kind != w.kind || st.Effects[i].Target != w.target || st.Effects[i].Err != w.errStr {
			t.Errorf("strict Effects[%d] = %+v, want %+v", i, st.Effects[i], w)
		}
	}

	// 2. Lenient mode (variant) without a recorded kafka:commit gateway record:
	// also must NOT append a spurious failed gateway EffectEvent or bump Synthesized.
	lenientJ := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"id":"1"}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[]`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:zadd", Request: []byte(`{"cmd":"ZADD","key":"sub"}`), Response: []byte(`1`)},
	)
	lenientJ.Header.Meta.Variant = &journal.Variant{ID: 1, Mutation: "test variant", Incident: 1}
	resLenient, err := replay.Run(lenientJ, makeCommitLoopHandler)
	if err != nil {
		t.Fatalf("lenient Run: %v", err)
	}
	if resLenient.Status != replay.StatusOK {
		t.Fatalf("lenient status = %s (%s), want ok", resLenient, resLenient.Detail)
	}
	if resLenient.Steps[0].Synthesized != 0 || len(resLenient.Steps[0].Effects) != 4 {
		t.Fatalf("lenient unexpected synthesized=%d effects=%+v", resLenient.Steps[0].Synthesized, resLenient.Steps[0].Effects)
	}

	// 3. Fault-injected kafka:commit gateway record IS returned as error and recorded in Effects!
	for _, tc := range []struct {
		name    string
		variant bool
		req     []byte
	}{
		{name: "strict matching request", variant: false, req: []byte(`{"topic":"events","partition":0,"committed_offset":11}`)},
		{name: "strict wildcard empty request", variant: false, req: nil},
		{name: "lenient variant fault", variant: true, req: []byte(`{"topic":"events","partition":0}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fj := hostJournal(nil,
				journal.Record{Type: journal.TypeInput, Source: "kafka:events", Position: "0:10", Data: []byte(`{"id":"1"}`)},
				journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT 1"}`), Response: []byte(`[]`)},
				journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "kafka:commit", Request: tc.req, Error: "UNKNOWN_MEMBER_ID"},
			)
			if tc.variant {
				fj.Header.Meta.Variant = &journal.Variant{ID: 2, Mutation: "commit_fault_then_rebalance", Incident: 1}
			}
			res, err := replay.Run(fj, makeCommitLoopHandler)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Status != replay.StatusStillFailing || !strings.Contains(res.Steps[0].Error, "UNKNOWN_MEMBER_ID") {
				t.Fatalf("expected commit fault failure, got status=%s err=%q", res.Status, res.Steps[0].Error)
			}
			if tc.variant && res.Steps[0].FaultsInjected != 1 {
				t.Errorf("FaultsInjected = %d, want 1", res.Steps[0].FaultsInjected)
			}
			effects := res.Steps[0].Effects
			if len(effects) != 3 || effects[2].Kind != replay.EffectKindGateway || effects[2].Target != "kafka:commit" || !effects[2].Mutating || effects[2].Err != "UNKNOWN_MEMBER_ID" {
				t.Fatalf("expected recorded kafka:commit fault EffectEvent, got %+v", effects)
			}
		})
	}
}
