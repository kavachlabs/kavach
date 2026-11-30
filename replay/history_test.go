package replay_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

func mkPair(proc, op string, argsIn, argsOut any, endKind string, pos *int) []replay.HistoryEvent {
	p0 := *pos
	*pos++
	p1 := *pos
	*pos++
	return []replay.HistoryEvent{
		{Process: proc, Kind: replay.HistoryKindInvoke, Op: op, Args: argsIn, Position: p0},
		{Process: proc, Kind: endKind, Op: op, Args: argsOut, Position: p1},
	}
}

func TestParseHistoryLines(t *testing.T) {
	input := strings.Join([]string{
		"# comment or unrelated log line",
		`2026-11-30T12:00:00Z INFO starting worker`,
		`KAVACH-HIST {"history":"reg","process":1,"kind":"invoke","time_ns":100,"op":"write","args":{"key":"x","value":42}}`,
		`[worker] HYDO-HIST: {"history":"reg","process":"1","kind":"ok","time":200,"op":"write","key":"x","value":42}`,
		`KAVACH-HIST history=reg process=p2 kind=invoke op=read key=x`,
		`HYDO-HIST history=reg process=p2 kind=ok op=read key=x value=42`,
		`{"process":"p3","kind":"info","op":"write","args":{"key":"x","value":99}}`,
		`{"unrelated_json": true}`,
	}, "\n")

	events, err := replay.ParseHistoryLines(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseHistoryLines failed: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("got %d events, want 5: %+v", len(events), events)
	}
	if events[0].Process != "1" || events[0].TimeNS != 100 || events[0].Position != 0 {
		t.Fatalf("unexpected event[0]: %+v", events[0])
	}
	if events[1].TimeNS != 200 || events[1].Position != 1 {
		t.Fatalf("unexpected event[1]: %+v", events[1])
	}
	if m, ok := events[1].Args.(map[string]any); !ok || m["key"] != "x" || fmt.Sprint(m["value"]) != "42" {
		t.Fatalf("expected lifted flat args in event[1], got %#v", events[1].Args)
	}
	if events[2].Process != "p2" || events[3].Kind != replay.HistoryKindOK || events[4].Kind != replay.HistoryKindInfo {
		t.Fatalf("unexpected parsed events: %+v", events[2:])
	}

	// Verify linearizability passes on the parsed prefix events[0..3].
	res := replay.CheckLinearizable(events[:4], replay.LinearizableOptions{Model: replay.ModelRegister})
	if !res.Passed {
		t.Fatalf("expected parsed history to pass linearizability, got: %+v", res)
	}

	// Malformed tagged line returns an error.
	_, badErr := replay.ParseHistoryLines(strings.NewReader(`KAVACH-HIST {bad json`))
	if badErr == nil {
		t.Fatal("expected error for malformed KAVACH-HIST line")
	}
	_, badKindErr := replay.ParseHistoryLines(strings.NewReader(`HYDO-HIST {"process":"p1","kind":"bogus","op":"read"}`))
	if badKindErr == nil {
		t.Fatal("expected error for invalid kind")
	}
}

func TestExtractAckedHistoryAndCheckOutcome(t *testing.T) {
	j := &journal.Journal{
		Header: journal.Header{
			Meta: journal.Meta{Service: "ledger-svc", Start: journal.StartGenesis},
		},
	}
	var seq uint64
	addStep := func(inJSON string, clock int64) uint64 {
		seq++
		inSeq := seq
		j.Records = append(j.Records, journal.Record{
			Type: journal.TypeInput, Seq: seq, Source: "kafka", Position: fmt.Sprint(seq), Data: []byte(inJSON),
		})
		seq++
		j.Records = append(j.Records, journal.Record{
			Type: journal.TypeClock, Seq: seq, UnixNanos: clock,
		})
		return inSeq
	}
	s1 := addStep(`{"process":"c1","op":"credit","id":"op-1","key":"acct-1","value":10}`, 1000)
	s2 := addStep(`{"process":"c2","op":"debit","id":"op-2","key":"acct-1","value":50}`, 2000)
	s3 := addStep(`{"process":"c1","op":"credit","id":"op-3","key":"acct-1","value":5}`, 3000)
	s4 := addStep(`{"process":"c3","op":"credit","id":"op-4","key":"acct-1","value":7}`, 4000)

	res := &replay.Result{
		Service: "ledger-svc",
		Steps: []replay.StepResult{
			{Seq: s1, Outputs: []kavach.Output{{Sink: "db", Data: []byte(`{"ok":true}`)}}},
			{Seq: s2, Error: "insufficient funds"},
			{Seq: s3, Timeout: "gateway timeout"},
			{Seq: s4, Error: "context deadline exceeded"},
		},
	}

	events, err := replay.ExtractAckedHistory(res, replay.AckedExtractOptions{
		Journal:           j,
		InfoErrorPatterns: []string{"deadline exceeded"},
	})
	if err != nil {
		t.Fatalf("ExtractAckedHistory failed: %v", err)
	}
	if len(events) != 8 {
		t.Fatalf("got %d events, want 8", len(events))
	}
	if events[0].Kind != replay.HistoryKindInvoke || events[1].Kind != replay.HistoryKindOK || events[1].TimeNS != 1000 {
		t.Fatalf("step 1 mismatch: %+v %+v", events[0], events[1])
	}
	if events[3].Kind != replay.HistoryKindFail {
		t.Fatalf("step 2 expected fail, got %+v", events[3])
	}
	if events[5].Kind != replay.HistoryKindInfo || events[7].Kind != replay.HistoryKindInfo {
		t.Fatalf("steps 3 and 4 expected info, got %+v and %+v", events[5], events[7])
	}

	// Generic rule: ok(op-1) present, fail(op-2) absent, info(op-3 present, op-4 absent) -> PASS!
	chk := replay.CheckAckedOutcome(events, replay.AckedOutcomeOptions{
		PresentIDs: []string{"op-1", "op-3"},
	})
	if !chk.Passed {
		t.Fatalf("expected CheckAckedOutcome to pass, got: %+v", chk)
	}

	// Missing acked op-1 -> FAIL (acked-missing).
	chkMissing := replay.CheckAckedOutcome(events, replay.AckedOutcomeOptions{
		PresentIDs: []string{"op-3"},
	})
	if chkMissing.Passed || len(chkMissing.Anomalies) != 1 || chkMissing.Anomalies[0].Kind != "acked-missing" {
		t.Fatalf("expected acked-missing anomaly, got: %+v", chkMissing)
	}
	if len(chkMissing.Witness) != 2 {
		t.Fatalf("expected 2-event minimal witness, got %d", len(chkMissing.Witness))
	}

	// Told-failed op-2 present -> FAIL (failed-present).
	chkGhost := replay.CheckAckedOutcome(events, replay.AckedOutcomeOptions{
		PresentIDs: []string{"op-1", "op-2"},
	})
	if chkGhost.Passed || len(chkGhost.Anomalies) != 1 || chkGhost.Anomalies[0].Kind != "failed-present" {
		t.Fatalf("expected failed-present anomaly, got: %+v", chkGhost)
	}
}

func TestLinearizableRegisterPassingAndFailing(t *testing.T) {
	passing := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 0},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 1},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 0}, Position: 2},
		{Process: "p1", Kind: replay.HistoryKindOK, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 3},
		{Process: "p3", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 4},
		{Process: "p3", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 1}, Position: 5},
	}
	res := replay.CheckLinearizable(passing, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: 0})
	if !res.Passed || res.Undecided {
		t.Fatalf("expected passing register history, got: %+v", res)
	}

	// Failing register history padded with 20 valid ops + 1 stale read bug, testing ddmin shrinking.
	var padded []replay.HistoryEvent
	pos := 0
	for i := 0; i < 10; i++ {
		padded = append(padded, mkPair("p1", "write", map[string]any{"key": "x", "value": i + 1}, map[string]any{"key": "x", "value": i + 1}, replay.HistoryKindOK, &pos)...)
		padded = append(padded, mkPair("p2", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": i + 1}, replay.HistoryKindOK, &pos)...)
	}
	padded = append(padded, mkPair("p3", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": 5}, replay.HistoryKindOK, &pos)...)

	failRes := replay.CheckLinearizable(padded, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: 0})
	if failRes.Passed || failRes.Undecided {
		t.Fatalf("expected non-linearizable failure, got: %+v", failRes)
	}
	if len(failRes.Witness) > 6 {
		t.Fatalf("expected ddmin witness <= 6 events (3 ops), got %d events: %+v", len(failRes.Witness), failRes.Witness)
	}
	if !strings.Contains(failRes.Summary, "non-linearizable") {
		t.Fatalf("expected plain-English explanation, got: %q", failRes.Summary)
	}
}

func TestLinearizableInitialModesAndInfoSemantics(t *testing.T) {
	read42 := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 0},
		{Process: "p1", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 42}, Position: 1},
	}
	if r := replay.CheckLinearizable(read42, replay.LinearizableOptions{Model: replay.ModelRegister}); r.Passed {
		t.Fatalf("expected read(42) with initial:nil to fail, got pass")
	}
	if r := replay.CheckLinearizable(read42, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: replay.InitialAny}); !r.Passed {
		t.Fatalf("expected read(42) with InitialAny to pass, got: %+v", r)
	}

	read42And43 := append(append([]replay.HistoryEvent(nil), read42...),
		replay.HistoryEvent{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 2},
		replay.HistoryEvent{Process: "p2", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 43}, Position: 3},
	)
	if r := replay.CheckLinearizable(read42And43, replay.LinearizableOptions{Model: replay.ModelRegister, InitialMode: "any"}); r.Passed {
		t.Fatalf("expected read(42) then read(43) with no write to fail under initial:any")
	}

	infoTookEffect := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 0},
		{Process: "p1", Kind: replay.HistoryKindInfo, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 1},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 2},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 1}, Position: 3},
	}
	if r := replay.CheckLinearizable(infoTookEffect, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: 0}); !r.Passed {
		t.Fatalf("expected info write followed by read(1) to pass, got: %+v", r)
	}

	infoDelayed := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 0},
		{Process: "p1", Kind: replay.HistoryKindInfo, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 1},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 2},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 0}, Position: 3},
		{Process: "p3", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 4},
		{Process: "p3", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 1}, Position: 5},
	}
	if r := replay.CheckLinearizable(infoDelayed, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: 0}); !r.Passed {
		t.Fatalf("expected delayed info write to linearize between read(0) and read(1), got: %+v", r)
	}

	infoThenFlipBack := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 0},
		{Process: "p1", Kind: replay.HistoryKindInfo, Op: "write", Args: map[string]any{"key": "x", "value": 1}, Position: 1},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 2},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 1}, Position: 3},
		{Process: "p3", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "x"}, Position: 4},
		{Process: "p3", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "x", "value": 0}, Position: 5},
	}
	rFlip := replay.CheckLinearizable(infoThenFlipBack, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: 0})
	if rFlip.Passed {
		t.Fatal("expected info write(1) -> read(1) -> read(0) to fail")
	}
	if len(rFlip.Witness) != 6 {
		t.Fatalf("expected sound witness to retain all 3 ops (6 events) including info write, got %d events: %+v", len(rFlip.Witness), rFlip.Witness)
	}
}

func TestLinearizableCASVersionAndBudget(t *testing.T) {
	pos := 0
	var aba []replay.HistoryEvent
	aba = append(aba, mkPair("p1", "write", map[string]any{"key": "k", "value": "a"}, map[string]any{"key": "k", "value": "a@1"}, replay.HistoryKindOK, &pos)...)
	aba = append(aba, mkPair("p1", "cas", map[string]any{"key": "k", "expected": "a", "new": "b"}, map[string]any{"key": "k", "expected": "a", "new": "b@2", "ok": true}, replay.HistoryKindOK, &pos)...)
	aba = append(aba, mkPair("p1", "cas", map[string]any{"key": "k", "expected": "b", "new": "a"}, map[string]any{"key": "k", "expected": "b", "new": "a@3", "ok": true}, replay.HistoryKindOK, &pos)...)
	aba = append(aba, mkPair("p2", "read", map[string]any{"key": "k"}, map[string]any{"key": "k", "value": "a@1"}, replay.HistoryKindOK, &pos)...)

	validVer := append([]replay.HistoryEvent(nil), aba[:6]...)
	validVer = append(validVer, mkPair("p2", "read", map[string]any{"key": "k"}, map[string]any{"key": "k", "value": "a@3"}, replay.HistoryKindOK, &pos)...)
	if r := replay.CheckLinearizable(validVer, replay.LinearizableOptions{Model: replay.ModelCAS, UseVersion: true}); !r.Passed {
		t.Fatalf("expected valid versioned CAS sequence to pass, got: %+v", r)
	}

	if r := replay.CheckLinearizable(aba, replay.LinearizableOptions{Model: replay.ModelCAS, UseVersion: true}); r.Passed {
		t.Fatal("expected stale @version ABA read to fail under UseVersion=true")
	}

	pos = 0
	var casMismatch []replay.HistoryEvent
	casMismatch = append(casMismatch, mkPair("p1", "write", map[string]any{"key": "k", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	casMismatch = append(casMismatch, mkPair("p2", "cas", map[string]any{"key": "k", "expected": 0, "new": 2}, map[string]any{"key": "k", "expected": 0, "new": 2, "ok": false}, replay.HistoryKindOK, &pos)...)
	if r := replay.CheckLinearizable(casMismatch, replay.LinearizableOptions{Model: replay.ModelCAS, Initial: 0}); !r.Passed {
		t.Fatalf("expected valid CAS mismatch to pass, got: %+v", r)
	}

	var wide []replay.HistoryEvent
	for i := 0; i < 12; i++ {
		wide = append(wide, replay.HistoryEvent{
			Process:  fmt.Sprintf("w%d", i),
			Kind:     replay.HistoryKindInvoke,
			Op:       "write",
			Args:     map[string]any{"key": "k", "value": i + 1},
			Position: i,
		})
	}
	for i := 0; i < 12; i++ {
		wide = append(wide, replay.HistoryEvent{
			Process:  fmt.Sprintf("w%d", i),
			Kind:     replay.HistoryKindOK,
			Op:       "write",
			Args:     map[string]any{"key": "k", "value": i + 1},
			Position: 12 + i,
		})
	}
	rBudget := replay.CheckLinearizable(wide, replay.LinearizableOptions{Model: replay.ModelRegister, StepBudget: 5})
	if rBudget.Passed || !rBudget.Undecided {
		t.Fatalf("expected Undecided when StepBudget=5 on 12 concurrent ops, got: %+v", rBudget)
	}
}

func TestElleDirectAnomalies(t *testing.T) {
	allLevels := []replay.ConsistencyLevel{
		replay.ConsistencyStrictSerializable,
		replay.ConsistencyStrongSessionSerializable,
		replay.ConsistencySerializable,
		replay.ConsistencyStrongSnapshotIsolation,
		replay.ConsistencyStrongSessionSnapshotIsolation,
		replay.ConsistencySnapshotIsolation,
	}

	pos := 0
	var passing []replay.HistoryEvent
	passing = append(passing, mkPair("p1", "txn",
		[]any{[]any{"append", "x", 1}, []any{"r", "y", nil}},
		[]any{[]any{"append", "x", 1}, []any{"r", "y", []any{}}},
		replay.HistoryKindOK, &pos)...)
	passing = append(passing, mkPair("p2", "txn",
		[]any{[]any{"append", "y", 2}, []any{"r", "x", nil}},
		[]any{[]any{"append", "y", 2}, []any{"r", "x", []any{1}}},
		replay.HistoryKindOK, &pos)...)
	for _, lvl := range allLevels {
		r := replay.CheckElleListAppend(passing, replay.ElleOptions{Consistency: lvl})
		if !r.Passed {
			t.Fatalf("expected passing history on %s, got: %+v", lvl, r)
		}
	}

	checkAnomaly := func(name, wantKind string, evs []replay.HistoryEvent, lvl replay.ConsistencyLevel) {
		t.Helper()
		r := replay.CheckElleListAppend(evs, replay.ElleOptions{Consistency: lvl})
		if r.Passed {
			t.Fatalf("%s (%s): expected failure (%s), got pass", name, lvl, wantKind)
		}
		found := false
		for _, a := range r.Anomalies {
			if a.Kind == wantKind {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s (%s): expected anomaly %q, got %+v", name, lvl, wantKind, r.Anomalies)
		}
	}

	// 1. duplicate-elements
	pos = 0
	dupEv := append(
		mkPair("p1", "append", map[string]any{"key": "x", "value": 1}, nil, replay.HistoryKindOK, &pos),
		mkPair("p2", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{1, 1}}, replay.HistoryKindOK, &pos)...,
	)
	checkAnomaly("duplicate-elements", "duplicate-elements", dupEv, replay.ConsistencySnapshotIsolation)

	// 2. garbage-read
	pos = 0
	garbageEv := mkPair("p1", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{999}}, replay.HistoryKindOK, &pos)
	checkAnomaly("garbage-read", "garbage-read", garbageEv, replay.ConsistencySnapshotIsolation)

	// 3. aborted-read
	pos = 0
	abortedEv := append(
		mkPair("p1", "append", map[string]any{"key": "x", "value": 7}, nil, replay.HistoryKindFail, &pos),
		mkPair("p2", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{7}}, replay.HistoryKindOK, &pos)...,
	)
	checkAnomaly("aborted-read", "aborted-read", abortedEv, replay.ConsistencySnapshotIsolation)

	// 4. internal
	pos = 0
	internalEv := mkPair("p1", "txn", nil, []any{[]any{"append", "x", 1}, []any{"r", "x", []any{}}}, replay.HistoryKindOK, &pos)
	checkAnomaly("internal", "internal", internalEv, replay.ConsistencySerializable)

	// 5. incompatible-order
	pos = 0
	var incompatEv []replay.HistoryEvent
	incompatEv = append(incompatEv, mkPair("p1", "append", map[string]any{"key": "x", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	incompatEv = append(incompatEv, mkPair("p2", "append", map[string]any{"key": "x", "value": 2}, nil, replay.HistoryKindOK, &pos)...)
	incompatEv = append(incompatEv, mkPair("p3", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{1}}, replay.HistoryKindOK, &pos)...)
	incompatEv = append(incompatEv, mkPair("p4", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{2}}, replay.HistoryKindOK, &pos)...)
	checkAnomaly("incompatible-order", "incompatible-order", incompatEv, replay.ConsistencySerializable)

	// 6. lost-append
	pos = 0
	var lostEv []replay.HistoryEvent
	lostEv = append(lostEv, mkPair("p1", "append", map[string]any{"key": "x", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	lostEv = append(lostEv, mkPair("p2", "append", map[string]any{"key": "x", "value": 2}, nil, replay.HistoryKindOK, &pos)...)
	lostEv = append(lostEv, mkPair("p3", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{2}}, replay.HistoryKindOK, &pos)...)
	checkAnomaly("lost-append", "lost-append", lostEv, replay.ConsistencyStrictSerializable)

	// 7. stale-read
	pos = 0
	var staleEv []replay.HistoryEvent
	staleEv = append(staleEv, mkPair("p1", "append", map[string]any{"key": "x", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	staleEv = append(staleEv, mkPair("p2", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{}}, replay.HistoryKindOK, &pos)...)
	staleEv = append(staleEv, mkPair("p3", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{1}}, replay.HistoryKindOK, &pos)...)
	checkAnomaly("stale-read", "stale-read", staleEv, replay.ConsistencyStrongSnapshotIsolation)

	// 8. monotonic-read
	pos = 0
	var monoEv []replay.HistoryEvent
	monoEv = append(monoEv, mkPair("p2", "append", map[string]any{"key": "x", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	monoEv = append(monoEv, mkPair("p1", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{1}}, replay.HistoryKindOK, &pos)...)
	monoEv = append(monoEv, mkPair("p1", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{}}, replay.HistoryKindOK, &pos)...)
	checkAnomaly("monotonic-read", "monotonic-read", monoEv, replay.ConsistencyStrongSessionSnapshotIsolation)
	if r := replay.CheckElleListAppend(monoEv, replay.ElleOptions{Consistency: replay.ConsistencySerializable}); !r.Passed {
		t.Fatalf("expected weak serializable to allow out-of-session-order read, got: %+v", r)
	}

	// 9. read-your-writes
	pos = 0
	var rywEv []replay.HistoryEvent
	rywEv = append(rywEv, mkPair("p1", "append", map[string]any{"key": "x", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	rywEv = append(rywEv, mkPair("p1", "read", map[string]any{"key": "x"}, map[string]any{"key": "x", "value": []any{}}, replay.HistoryKindOK, &pos)...)
	checkAnomaly("read-your-writes", "read-your-writes", rywEv, replay.ConsistencyStrongSessionSerializable)
}

func TestElleDependencyCycles(t *testing.T) {
	// 1. G0 (ww cycle)
	pos := 0
	var g0 []replay.HistoryEvent
	g0 = append(g0, mkPair("p1", "txn", nil, []any{[]any{"append", "x", 1}, []any{"append", "y", 1}}, replay.HistoryKindOK, &pos)...)
	g0 = append(g0, mkPair("p2", "txn", nil, []any{[]any{"append", "x", 2}, []any{"append", "y", 2}}, replay.HistoryKindOK, &pos)...)
	g0 = append(g0, mkPair("p3", "read", nil, map[string]any{"key": "x", "value": []any{1, 2}}, replay.HistoryKindOK, &pos)...)
	g0 = append(g0, mkPair("p4", "read", nil, map[string]any{"key": "y", "value": []any{2, 1}}, replay.HistoryKindOK, &pos)...)
	rG0 := replay.CheckElleListAppend(g0, replay.ElleOptions{Consistency: replay.ConsistencySnapshotIsolation})
	if rG0.Passed || rG0.Anomalies[0].Kind != "G0" {
		t.Fatalf("expected G0 cycle, got: %+v", rG0)
	}

	// 2. G1c (wr cycle)
	pos = 0
	g1c := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 0},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 1},
		{Process: "p1", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"append", "x", 1}, []any{"r", "y", []any{2}}}, Position: 2},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"append", "y", 2}, []any{"r", "x", []any{1}}}, Position: 3},
	}
	rG1c := replay.CheckElleListAppend(g1c, replay.ElleOptions{Consistency: replay.ConsistencySnapshotIsolation})
	if rG1c.Passed || rG1c.Anomalies[0].Kind != "G1c" {
		t.Fatalf("expected G1c cycle, got: %+v", rG1c)
	}

	// 3. G-single (read skew: 1 rw + wr)
	pos = 0
	gSingle := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 0},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 1},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"append", "x", 1}, []any{"append", "y", 2}}, Position: 2},
		{Process: "p1", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", "x", []any{}}, []any{"r", "y", []any{2}}}, Position: 3},
	}
	pos = 4
	gSingle = append(gSingle, mkPair("p3", "read", nil, map[string]any{"key": "x", "value": []any{1}}, replay.HistoryKindOK, &pos)...)
	rGS := replay.CheckElleListAppend(gSingle, replay.ElleOptions{Consistency: replay.ConsistencySnapshotIsolation})
	if rGS.Passed || rGS.Anomalies[0].Kind != "G-single" {
		t.Fatalf("expected G-single cycle under SI, got: %+v", rGS)
	}

	// 4. G2 (write skew: 2 rw edges) -> fails serializable levels, passes snapshot-isolation levels.
	g2 := []replay.HistoryEvent{
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 0},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 1},
		{Process: "p1", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", "x", []any{}}, []any{"append", "y", 1}}, Position: 2},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", "y", []any{}}, []any{"append", "x", 2}}, Position: 3},
	}
	pos = 4
	g2 = append(g2, mkPair("p3", "txn", nil, []any{[]any{"r", "x", []any{2}}, []any{"r", "y", []any{1}}}, replay.HistoryKindOK, &pos)...)

	for _, lvl := range []replay.ConsistencyLevel{
		replay.ConsistencyStrictSerializable,
		replay.ConsistencyStrongSessionSerializable,
		replay.ConsistencySerializable,
	} {
		r := replay.CheckElleListAppend(g2, replay.ElleOptions{Consistency: lvl})
		if r.Passed || len(r.Anomalies) == 0 || r.Anomalies[0].Kind != "G2" {
			t.Fatalf("expected G2 cycle under %s, got: %+v", lvl, r)
		}
		if len(r.Witness) != 4 {
			t.Fatalf("expected 4-event minimal cycle witness for G2, got %d: %+v", len(r.Witness), r.Witness)
		}
	}
	for _, lvl := range []replay.ConsistencyLevel{
		replay.ConsistencyStrongSnapshotIsolation,
		replay.ConsistencyStrongSessionSnapshotIsolation,
		replay.ConsistencySnapshotIsolation,
	} {
		r := replay.CheckElleListAppend(g2, replay.ElleOptions{Consistency: lvl})
		if !r.Passed {
			t.Fatalf("expected G2 write-skew to PASS under %s, got: %+v", lvl, r)
		}
	}
}

func TestCheckMessagesClaimsAndWitnesses(t *testing.T) {
	pos := 0
	var valid []replay.HistoryEvent
	valid = append(valid, mkPair("prod", "send", map[string]any{"msg_id": "m1", "key": "k1"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("prod", "send", map[string]any{"msg_id": "m2", "key": "k1"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("prod", "send", map[string]any{"msg_id": "m3", "key": "k2"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("prod", "send", map[string]any{"msg_id": "m-info", "key": "k1"}, nil, replay.HistoryKindInfo, &pos)...)
	valid = append(valid, mkPair("cons", "deliver", map[string]any{"msg_id": "m3"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("cons", "ack", map[string]any{"msg_id": "m3"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("cons", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindFail, &pos)...)
	valid = append(valid, mkPair("cons", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("cons", "ack", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("cons", "deliver", map[string]any{"msg_id": "m2"}, nil, replay.HistoryKindOK, &pos)...)
	valid = append(valid, mkPair("cons", "ack", map[string]any{"msg_id": "m2"}, nil, replay.HistoryKindOK, &pos)...)

	if r := replay.CheckMessages(valid, replay.MessagesOptions{}); !r.Passed {
		t.Fatalf("expected valid messaging history to pass, got: %+v", r)
	}

	// no_loss
	pos = 0
	noLoss := append(
		mkPair("prod", "send", map[string]any{"msg_id": "m1", "key": "k1"}, nil, replay.HistoryKindOK, &pos),
		mkPair("prod", "send", map[string]any{"msg_id": "m2", "key": "k1"}, nil, replay.HistoryKindOK, &pos)...,
	)
	noLoss = append(noLoss, mkPair("cons", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	rLoss := replay.CheckMessages(noLoss, replay.MessagesOptions{Claims: []string{replay.ClaimNoLoss}})
	if rLoss.Passed || rLoss.Anomalies[0].Kind != replay.ClaimNoLoss || len(rLoss.Witness) != 2 {
		t.Fatalf("expected no_loss with 2-event witness, got: %+v", rLoss)
	}

	// at_most_once
	pos = 0
	var dupDel []replay.HistoryEvent
	dupDel = append(dupDel, mkPair("prod", "send", map[string]any{"msg_id": "m1", "key": "k1"}, nil, replay.HistoryKindOK, &pos)...)
	dupDel = append(dupDel, mkPair("cons1", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	dupDel = append(dupDel, mkPair("cons2", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	rDup := replay.CheckMessages(dupDel, replay.MessagesOptions{Claims: []string{replay.ClaimAtMostOnce}})
	if rDup.Passed || rDup.Anomalies[0].Kind != replay.ClaimAtMostOnce || len(rDup.Witness) != 6 {
		t.Fatalf("expected at_most_once violation with 6-event witness, got: %+v", rDup)
	}

	// no_redelivery_after_ack
	pos = 0
	var redel []replay.HistoryEvent
	redel = append(redel, mkPair("prod", "send", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	redel = append(redel, mkPair("cons", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	redel = append(redel, mkPair("cons", "ack", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	redel = append(redel, mkPair("cons", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	rRedel := replay.CheckMessages(redel, replay.MessagesOptions{Claims: []string{replay.ClaimNoRedeliveryAfterAck}})
	if rRedel.Passed || rRedel.Anomalies[0].Kind != replay.ClaimNoRedeliveryAfterAck || len(rRedel.Witness) != 4 {
		t.Fatalf("expected no_redelivery_after_ack with 4-event witness, got: %+v", rRedel)
	}

	// fifo_per_key
	pos = 0
	var fifoBad []replay.HistoryEvent
	fifoBad = append(fifoBad, mkPair("prod", "send", map[string]any{"msg_id": "m1", "key": "acct-9"}, nil, replay.HistoryKindOK, &pos)...)
	fifoBad = append(fifoBad, mkPair("prod", "send", map[string]any{"msg_id": "m2", "key": "acct-9"}, nil, replay.HistoryKindOK, &pos)...)
	fifoBad = append(fifoBad, mkPair("cons", "deliver", map[string]any{"msg_id": "m2"}, nil, replay.HistoryKindOK, &pos)...)
	fifoBad = append(fifoBad, mkPair("cons", "deliver", map[string]any{"msg_id": "m1"}, nil, replay.HistoryKindOK, &pos)...)
	rFIFO := replay.CheckMessages(fifoBad, replay.MessagesOptions{Claims: []string{replay.ClaimFIFOPerKey}})
	if rFIFO.Passed || rFIFO.Anomalies[0].Kind != replay.ClaimFIFOPerKey || len(rFIFO.Witness) != 8 {
		t.Fatalf("expected fifo_per_key violation with 8-event witness, got: %+v", rFIFO)
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(rFIFO); err != nil {
		t.Fatalf("json encode HistoryCheckResult: %v", err)
	}
}

func TestHistoryEdgeCasesMultiKeyProbesAndShortestCycle(t *testing.T) {
	// 1. Multi-key linearizability isolates witness to failing key only.
	pos := 0
	var multi []replay.HistoryEvent
	multi = append(multi, mkPair("p1", "write", map[string]any{"key": "k1", "value": 10}, nil, replay.HistoryKindOK, &pos)...)
	multi = append(multi, mkPair("p2", "read", map[string]any{"key": "k1"}, map[string]any{"key": "k1", "value": 10}, replay.HistoryKindOK, &pos)...)
	multi = append(multi, mkPair("p1", "write", map[string]any{"key": "k2", "value": 1}, nil, replay.HistoryKindOK, &pos)...)
	multi = append(multi, mkPair("p2", "write", map[string]any{"key": "k2", "value": 2}, nil, replay.HistoryKindOK, &pos)...)
	multi = append(multi, mkPair("p3", "read", map[string]any{"key": "k2"}, map[string]any{"key": "k2", "value": 1}, replay.HistoryKindOK, &pos)...)
	rMulti := replay.CheckLinearizable(multi, replay.LinearizableOptions{Model: replay.ModelRegister, Initial: 0})
	if rMulti.Passed || rMulti.Keys != 2 {
		t.Fatalf("expected 2-key failure, got: %+v", rMulti)
	}
	for _, ev := range rMulti.Witness {
		if m, ok := ev.Args.(map[string]any); ok && m["key"] == "k1" {
			t.Fatalf("witness should only include failing key k2, got k1 event: %+v", ev)
		}
	}

	// 2. Concurrent 10-op linearizable history finishes well within default budget.
	var conc []replay.HistoryEvent
	for i := 0; i < 10; i++ {
		conc = append(conc, replay.HistoryEvent{
			Process: fmt.Sprintf("c%d", i), Kind: replay.HistoryKindInvoke, Op: "write",
			Args: map[string]any{"key": "hot", "value": i + 1}, Position: i,
		})
	}
	for i := 0; i < 10; i++ {
		conc = append(conc, replay.HistoryEvent{
			Process: fmt.Sprintf("c%d", i), Kind: replay.HistoryKindOK, Op: "write",
			Args: map[string]any{"key": "hot", "value": i + 1}, Position: 10 + i,
		})
	}
	conc = append(conc,
		replay.HistoryEvent{Process: "reader", Kind: replay.HistoryKindInvoke, Op: "read", Args: map[string]any{"key": "hot"}, Position: 20},
		replay.HistoryEvent{Process: "reader", Kind: replay.HistoryKindOK, Op: "read", Args: map[string]any{"key": "hot", "value": 7}, Position: 21},
	)
	if r := replay.CheckLinearizable(conc, replay.LinearizableOptions{Model: replay.ModelRegister}); !r.Passed {
		t.Fatalf("expected concurrent writes + read(7) to pass, got: %+v", r)
	}

	// 3. Elle: intra-txn multiple appends on same key + info txn observed in G1c vs unobserved excused.
	pos = 0
	var rmw []replay.HistoryEvent
	rmw = append(rmw, mkPair("p1", "txn", nil, []any{
		[]any{"append", "x", 1},
		[]any{"append", "x", 2},
		[]any{"r", "x", []any{1, 2}},
	}, replay.HistoryKindOK, &pos)...)
	rmw = append(rmw, mkPair("p2", "txn", nil, []any{
		[]any{"r", "x", []any{1, 2}},
		[]any{"append", "x", 3},
		[]any{"r", "x", []any{1, 2, 3}},
	}, replay.HistoryKindOK, &pos)...)
	// Unobserved info txn should be excused.
	rmw = append(rmw, mkPair("p3", "append", map[string]any{"key": "x", "value": 99}, nil, replay.HistoryKindInfo, &pos)...)
	if r := replay.CheckElleListAppend(rmw, replay.ElleOptions{Consistency: replay.ConsistencyStrictSerializable}); !r.Passed {
		t.Fatalf("expected RMW + unobserved info txn to pass, got: %+v", r)
	}

	// Shortest cycle check in Elle: 2-node G2 cycle preferred over a 4-node G2 cycle.
	// Short cycle: T0 -rw(x)-> T1 -rw(y)-> T0 (2 txns = 4 events)
	// Long cycle:  T2 -rw(a)-> T3 -ww(a)-> T4 -rw(b)-> T2 (3 txns = 6 events)
	shortest := []replay.HistoryEvent{
		{Process: "p0", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 0},
		{Process: "p1", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 1},
		{Process: "p0", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", "x", []any{}}, []any{"append", "y", 1}}, Position: 2},
		{Process: "p1", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", "y", []any{}}, []any{"append", "x", 2}}, Position: 3},
		{Process: "p2", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 4},
		{Process: "p3", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 5},
		{Process: "p4", Kind: replay.HistoryKindInvoke, Op: "txn", Position: 6},
		{Process: "p3", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"append", "a", 1}}, Position: 7},
		{Process: "p4", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"append", "a", 2}, []any{"append", "b", 1}}, Position: 8},
		{Process: "p2", Kind: replay.HistoryKindOK, Op: "txn", Args: []any{[]any{"r", "a", []any{}}, []any{"r", "b", []any{1}}}, Position: 9},
	}
	pos = 10
	shortest = append(shortest, mkPair("obs", "txn", nil, []any{
		[]any{"r", "x", []any{2}}, []any{"r", "y", []any{1}}, []any{"r", "a", []any{1, 2}},
	}, replay.HistoryKindOK, &pos)...)
	rShort := replay.CheckElleListAppend(shortest, replay.ElleOptions{Consistency: replay.ConsistencySerializable})
	if rShort.Passed {
		t.Fatal("expected cycle failure")
	}
	foundG2 := false
	for _, a := range rShort.Anomalies {
		if a.Kind == "G2" {
			foundG2 = true
			if len(a.Ops) != 2 {
				t.Fatalf("expected shortest 2-txn G2 cycle, got %d txns: %+v", len(a.Ops), a)
			}
		}
	}
	if !foundG2 {
		t.Fatalf("expected G2 anomaly, got: %+v", rShort.Anomalies)
	}

	// 4. ExtractAckedHistory with Panic and Probes.
	resWithProbe := &replay.Result{
		Service: "svc",
		Steps: []replay.StepResult{
			{Seq: 1, Panic: "nil pointer"},
		},
		Probes: []replay.ProbeResult{
			{Seq: 2, Input: []byte(`{"op":"check","id":"p-1"}`), Outputs: []kavach.Output{{Sink: "out", Data: []byte(`{"ok":true}`)}}},
		},
	}
	evInfo, err := replay.ExtractAckedHistory(resWithProbe, replay.AckedExtractOptions{IncludeProbes: true})
	if err != nil {
		t.Fatalf("ExtractAckedHistory with probes failed: %v", err)
	}
	if len(evInfo) != 4 || evInfo[1].Kind != replay.HistoryKindInfo || evInfo[3].Kind != replay.HistoryKindOK {
		t.Fatalf("expected panic=info and probe=ok, got: %+v", evInfo)
	}
	evFail, err := replay.ExtractAckedHistory(resWithProbe, replay.AckedExtractOptions{PanicAsFail: true})
	if err != nil {
		t.Fatalf("ExtractAckedHistory PanicAsFail failed: %v", err)
	}
	if len(evFail) != 2 || evFail[1].Kind != replay.HistoryKindFail {
		t.Fatalf("expected PanicAsFail=true -> fail, got: %+v", evFail)
	}
}
