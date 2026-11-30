package replay

import (
	"fmt"
	"sort"
	"strings"
)

// ConsistencyLevel selects the isolation/consistency level checked by Elle.
type ConsistencyLevel string

const (
	ConsistencyStrictSerializable             ConsistencyLevel = "strict-serializable"
	ConsistencyStrongSessionSerializable      ConsistencyLevel = "strong-session-serializable"
	ConsistencySerializable                   ConsistencyLevel = "serializable"
	ConsistencyStrongSnapshotIsolation        ConsistencyLevel = "strong-snapshot-isolation"
	ConsistencyStrongSessionSnapshotIsolation ConsistencyLevel = "strong-session-snapshot-isolation"
	ConsistencySnapshotIsolation              ConsistencyLevel = "snapshot-isolation"
)

// ElleOptions configures CheckElleListAppend.
type ElleOptions struct {
	Name        string
	Consistency ConsistencyLevel // default: strict-serializable
}

type elleMicroOpKind int

const (
	elleAppend elleMicroOpKind = iota
	elleRead
)

type elleElem struct {
	raw   any
	canon string
}

type elleMicroOp struct {
	kind      elleMicroOpKind
	key       string
	appendVal elleElem
	readList  []elleElem
	hasRead   bool
}

type elleTxn struct {
	id       int
	paired   pairedOp
	microOps []elleMicroOp
}

type elleEdgeKind string

const (
	edgeWW elleEdgeKind = "ww"
	edgeWR elleEdgeKind = "wr"
	edgeRW elleEdgeKind = "rw"
	edgeSO elleEdgeKind = "so"
	edgeRT elleEdgeKind = "rt"
)

type elleEdge struct {
	from int
	to   int
	kind elleEdgeKind
	key  string
}

func (e elleEdge) String() string {
	if e.key != "" {
		return fmt.Sprintf("T%d --[%s(%s)]--> T%d", e.from, e.kind, e.key, e.to)
	}
	return fmt.Sprintf("T%d --[%s]--> T%d", e.from, e.kind, e.to)
}

// CheckElleListAppend verifies an operation history against Elle's list_append
// model across all 6 consistency levels, checking direct anomalies and
// dependency-graph cycles (G0, G1c, G-single, G2) via SCC shortest-cycle search.
func CheckElleListAppend(events []HistoryEvent, opts ElleOptions) HistoryCheckResult {
	level := opts.Consistency
	if level == "" {
		level = ConsistencyStrictSerializable
	}
	name := opts.Name
	if name == "" {
		name = "default"
	}

	res := HistoryCheckResult{
		Name:   name,
		Type:   "elle:" + string(level),
		Passed: true,
	}

	useRT, useSO, forbidG2, validLevel := consistencyProps(level)
	if !validLevel {
		res.Passed = false
		res.Summary = fmt.Sprintf("unsupported consistency level %q", level)
		res.Anomalies = []HistoryAnomaly{{
			Kind:    "invalid-consistency",
			Message: res.Summary,
		}}
		return res
	}

	histOrder, histGroups := splitHistories(events)
	if len(histOrder) == 0 {
		res.Summary = fmt.Sprintf("elle list_append (%s): 0 transactions across 0 keys", level)
		return res
	}

	totalOps := 0
	totalKeys := 0

	for _, hName := range histOrder {
		paired, err := pairHistoryEvents(histGroups[hName])
		if err != nil {
			res.Passed = false
			res.Summary = err.Error()
			res.Anomalies = append(res.Anomalies, HistoryAnomaly{
				Kind:    "malformed-history",
				Message: err.Error(),
			})
			return res
		}

		txns, keysCount, parseErr := parseElleTxns(paired)
		if parseErr != nil {
			res.Passed = false
			res.Summary = parseErr.Error()
			res.Anomalies = append(res.Anomalies, HistoryAnomaly{
				Kind:    "malformed-transaction",
				Message: parseErr.Error(),
			})
			return res
		}
		totalOps += len(txns)
		totalKeys += keysCount

		anomalies := checkElleHistory(txns, useRT, useSO, forbidG2)
		res.Anomalies = append(res.Anomalies, anomalies...)
	}

	res.Ops = totalOps
	res.Keys = totalKeys

	if len(res.Anomalies) > 0 {
		res.Passed = false
		bestWitness := res.Anomalies[0].Witness
		for _, a := range res.Anomalies[1:] {
			if len(a.Witness) > 0 && (len(bestWitness) == 0 || len(a.Witness) < len(bestWitness)) {
				bestWitness = a.Witness
			}
		}
		res.Witness = bestWitness
		res.Summary = res.Anomalies[0].Message
		return res
	}

	res.Summary = fmt.Sprintf("elle list_append (%s): %d transaction(s) across %d key(s) passed", level, totalOps, totalKeys)
	return res
}

func consistencyProps(level ConsistencyLevel) (useRT, useSO, forbidG2, ok bool) {
	switch level {
	case ConsistencyStrictSerializable:
		return true, true, true, true
	case ConsistencyStrongSessionSerializable:
		return false, true, true, true
	case ConsistencySerializable:
		return false, false, true, true
	case ConsistencyStrongSnapshotIsolation:
		return true, true, false, true
	case ConsistencyStrongSessionSnapshotIsolation:
		return false, true, false, true
	case ConsistencySnapshotIsolation:
		return false, false, false, true
	default:
		return false, false, false, false
	}
}

func parseElleTxns(paired []pairedOp) ([]elleTxn, int, error) {
	var txns []elleTxn
	keySet := map[string]bool{}

	for _, p := range paired {
		mops, isElle, err := parseElleMicroOps(p)
		if err != nil {
			return nil, 0, err
		}
		if !isElle {
			continue
		}
		for _, m := range mops {
			keySet[m.key] = true
		}
		txns = append(txns, elleTxn{
			id:       len(txns),
			paired:   p,
			microOps: mops,
		})
	}
	return txns, len(keySet), nil
}

func parseElleMicroOps(p pairedOp) ([]elleMicroOp, bool, error) {
	opName := strings.ToLower(strings.TrimSpace(p.op))
	args := p.endArgs
	if args == nil {
		args = p.args
	}

	switch opName {
	case "append", "a", ":append":
		k, val, _, err := parseSingleKeyVal(args, p.args)
		if err != nil {
			return nil, true, fmt.Errorf("append at pos %d: %w", p.startPos, err)
		}
		return []elleMicroOp{{
			kind:      elleAppend,
			key:       k,
			appendVal: elleElem{raw: val, canon: canonicalValue(val)},
		}}, true, nil

	case "read", "r", ":r":
		k, val, hasVal, err := parseSingleKeyVal(args, p.args)
		if err != nil {
			return nil, true, fmt.Errorf("read at pos %d: %w", p.startPos, err)
		}
		var list []elleElem
		hasRead := false
		if p.kind == HistoryKindOK && hasVal {
			list, err = parseReadList(val)
			if err != nil {
				return nil, true, fmt.Errorf("read list at pos %d: %w", p.startPos, err)
			}
			hasRead = true
		}
		return []elleMicroOp{{
			kind:     elleRead,
			key:      k,
			readList: list,
			hasRead:  hasRead,
		}}, true, nil

	case "txn", "tx", "transaction":
		rawList := extractTxnSlice(args)
		if rawList == nil && p.args != nil {
			rawList = extractTxnSlice(p.args)
		}
		mops := make([]elleMicroOp, 0, len(rawList))
		for idx, item := range rawList {
			mop, err := parseMicroOpItem(item, p.kind == HistoryKindOK)
			if err != nil {
				return nil, true, fmt.Errorf("txn at pos %d micro-op %d: %w", p.startPos, idx, err)
			}
			mops = append(mops, mop)
		}
		return mops, true, nil
	default:
		return nil, false, nil
	}
}

func extractTxnSlice(args any) []any {
	switch t := args.(type) {
	case []any:
		return t
	case map[string]any:
		for _, k := range []string{"ops", "txn", "value", "val", "operations"} {
			if s, ok := t[k].([]any); ok {
				return s
			}
		}
	}
	return nil
}

func parseSingleKeyVal(primary any, fallback any) (string, any, bool, error) {
	extract := func(src any) (string, any, bool, bool) {
		switch t := src.(type) {
		case map[string]any:
			k := extractStringField(t, "key", "k")
			v, hasV := extractAnyField(t, "value", "val", "result", "out")
			return k, v, hasV, true
		case []any:
			if len(t) == 2 {
				k := fmt.Sprint(t[0])
				return k, t[1], true, true
			}
			if len(t) >= 3 {
				k := fmt.Sprint(t[1])
				return k, t[2], true, true
			}
		}
		return "", nil, false, false
	}

	k, v, hasV, ok := extract(primary)
	if !ok && fallback != nil {
		k, v, hasV, ok = extract(fallback)
	}
	if !ok {
		return "default", nil, false, nil
	}
	if k == "" && fallback != nil {
		fk, _, _, fok := extract(fallback)
		if fok && fk != "" {
			k = fk
		}
	}
	if k == "" {
		k = "default"
	}
	return k, v, hasV, nil
}

func parseMicroOpItem(item any, isOK bool) (elleMicroOp, error) {
	switch t := item.(type) {
	case []any:
		if len(t) < 2 {
			return elleMicroOp{}, fmt.Errorf("expected [op, key, val], got len %d", len(t))
		}
		fn := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(fmt.Sprint(t[0])), ":"))
		key := fmt.Sprint(t[1])
		var val any
		hasVal := false
		if len(t) >= 3 {
			val = t[2]
			hasVal = true
		}
		return buildMicroOp(fn, key, val, hasVal, isOK)

	case map[string]any:
		fn := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(extractStringField(t, "op", "f", "type", "fn")), ":"))
		key := extractStringField(t, "key", "k")
		if key == "" {
			key = "default"
		}
		val, hasVal := extractAnyField(t, "value", "val", "result")
		return buildMicroOp(fn, key, val, hasVal, isOK)
	default:
		return elleMicroOp{}, fmt.Errorf("unsupported micro-op type %T", item)
	}
}

func buildMicroOp(fn, key string, val any, hasVal, isOK bool) (elleMicroOp, error) {
	switch fn {
	case "append", "a":
		return elleMicroOp{
			kind:      elleAppend,
			key:       key,
			appendVal: elleElem{raw: val, canon: canonicalValue(val)},
		}, nil
	case "r", "read":
		var list []elleElem
		hasRead := false
		if isOK && hasVal {
			var err error
			list, err = parseReadList(val)
			if err != nil {
				return elleMicroOp{}, err
			}
			hasRead = true
		}
		return elleMicroOp{
			kind:     elleRead,
			key:      key,
			readList: list,
			hasRead:  hasRead,
		}, nil
	default:
		return elleMicroOp{}, fmt.Errorf("unknown micro-op %q", fn)
	}
}

func parseReadList(val any) ([]elleElem, error) {
	if val == nil {
		return nil, nil
	}
	switch s := val.(type) {
	case []any:
		out := make([]elleElem, len(s))
		for i, v := range s {
			out[i] = elleElem{raw: v, canon: canonicalValue(v)}
		}
		return out, nil
	case []int:
		out := make([]elleElem, len(s))
		for i, v := range s {
			out[i] = elleElem{raw: v, canon: canonicalValue(v)}
		}
		return out, nil
	case []string:
		out := make([]elleElem, len(s))
		for i, v := range s {
			out[i] = elleElem{raw: v, canon: canonicalValue(v)}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected list for read value, got %T", val)
	}
}

func checkElleHistory(txns []elleTxn, useRT, useSO, forbidG2 bool) []HistoryAnomaly {
	var anomalies []HistoryAnomaly

	// Index all appends by (key, elemCanon).
	allAppended := map[string]map[string]bool{}
	nonFailAppenders := map[string]map[string][]int{} // ok or info txns
	failAppenders := map[string]map[string][]int{}
	okAppenders := map[string]map[string][]int{}

	for _, t := range txns {
		for _, m := range t.microOps {
			if m.kind != elleAppend {
				continue
			}
			if allAppended[m.key] == nil {
				allAppended[m.key] = map[string]bool{}
				nonFailAppenders[m.key] = map[string][]int{}
				failAppenders[m.key] = map[string][]int{}
				okAppenders[m.key] = map[string][]int{}
			}
			allAppended[m.key][m.appendVal.canon] = true
			switch t.paired.kind {
			case HistoryKindFail:
				failAppenders[m.key][m.appendVal.canon] = append(failAppenders[m.key][m.appendVal.canon], t.id)
			case HistoryKindOK:
				nonFailAppenders[m.key][m.appendVal.canon] = append(nonFailAppenders[m.key][m.appendVal.canon], t.id)
				okAppenders[m.key][m.appendVal.canon] = append(okAppenders[m.key][m.appendVal.canon], t.id)
			case HistoryKindInfo:
				nonFailAppenders[m.key][m.appendVal.canon] = append(nonFailAppenders[m.key][m.appendVal.canon], t.id)
			}
		}
	}

	// Track which transactions actually committed or had their info writes observed.
	observedInfo := make([]bool, len(txns))
	corruptedKeys := map[string]bool{}

	// 1. Direct per-transaction checks: duplicate-elements, garbage-read, aborted-read, internal.
	for _, t := range txns {
		if t.paired.kind != HistoryKindOK {
			continue
		}

		// Per-key state within this transaction for internal consistency.
		type txnKeyState struct {
			hasKnown      bool
			known         []string
			pending       []string
			allAppendedIn map[string]bool
		}
		keyStates := map[string]*txnKeyState{}
		getKS := func(k string) *txnKeyState {
			ks := keyStates[k]
			if ks == nil {
				ks = &txnKeyState{allAppendedIn: map[string]bool{}}
				keyStates[k] = ks
			}
			return ks
		}

		for _, m := range t.microOps {
			ks := getKS(m.key)
			if m.kind == elleAppend {
				ks.allAppendedIn[m.appendVal.canon] = true
				if ks.hasKnown {
					ks.known = append(ks.known, m.appendVal.canon)
				} else {
					ks.pending = append(ks.pending, m.appendVal.canon)
				}
				continue
			}
			if !m.hasRead {
				continue
			}

			// duplicate-elements
			seen := map[string]bool{}
			hasDup := false
			for _, e := range m.readList {
				if seen[e.canon] {
					hasDup = true
					corruptedKeys[m.key] = true
					anomalies = append(anomalies, HistoryAnomaly{
						Kind:      "duplicate-elements",
						Key:       m.key,
						Ops:       []int{t.paired.startPos},
						Processes: []string{t.paired.process},
						Witness:   t.paired.events,
						Message:   fmt.Sprintf("duplicate-elements on key %q in txn T%d (process %s): element %s appears multiple times in %s", m.key, t.id, t.paired.process, formatDisplayValue(e.raw), formatReadList(m.readList)),
					})
					break
				}
				seen[e.canon] = true
			}

			// garbage-read & aborted-read
			for _, e := range m.readList {
				if !allAppended[m.key][e.canon] {
					corruptedKeys[m.key] = true
					anomalies = append(anomalies, HistoryAnomaly{
						Kind:      "garbage-read",
						Key:       m.key,
						Ops:       []int{t.paired.startPos},
						Processes: []string{t.paired.process},
						Witness:   t.paired.events,
						Message:   fmt.Sprintf("garbage-read on key %q in txn T%d (process %s): observed %s which was never appended", m.key, t.id, t.paired.process, formatDisplayValue(e.raw)),
					})
					continue
				}
				if len(nonFailAppenders[m.key][e.canon]) == 0 && len(failAppenders[m.key][e.canon]) > 0 {
					corruptedKeys[m.key] = true
					failTID := failAppenders[m.key][e.canon][0]
					failTxn := txns[failTID]
					anomalies = append(anomalies, HistoryAnomaly{
						Kind:      "aborted-read",
						Key:       m.key,
						Ops:       []int{failTxn.paired.startPos, t.paired.startPos},
						Processes: dedupStrings([]string{failTxn.paired.process, t.paired.process}),
						Witness:   mergeTxnWitness(failTxn, t),
						Message:   fmt.Sprintf("aborted-read (G1a) on key %q: committed txn T%d read %s written by failed txn T%d", m.key, t.id, formatDisplayValue(e.raw), failTID),
					})
					continue
				}
				// Mark any info appender whose element was read by a committed txn as effective.
				for _, appTID := range nonFailAppenders[m.key][e.canon] {
					if txns[appTID].paired.kind == HistoryKindInfo {
						observedInfo[appTID] = true
					}
				}
			}

			// internal consistency
			if !hasDup {
				cur := make([]string, len(m.readList))
				for i, e := range m.readList {
					cur[i] = e.canon
				}
				if ks.hasKnown {
					if !equalStringSlices(cur, ks.known) {
						corruptedKeys[m.key] = true
						anomalies = append(anomalies, HistoryAnomaly{
							Kind:      "internal",
							Key:       m.key,
							Ops:       []int{t.paired.startPos},
							Processes: []string{t.paired.process},
							Witness:   t.paired.events,
							Message:   fmt.Sprintf("internal inconsistency on key %q in txn T%d (process %s): read %s does not match prior intra-txn state", m.key, t.id, t.paired.process, formatReadList(m.readList)),
						})
					}
				} else {
					if !hasSuffix(cur, ks.pending) {
						corruptedKeys[m.key] = true
						anomalies = append(anomalies, HistoryAnomaly{
							Kind:      "internal",
							Key:       m.key,
							Ops:       []int{t.paired.startPos},
							Processes: []string{t.paired.process},
							Witness:   t.paired.events,
							Message:   fmt.Sprintf("internal inconsistency on key %q in txn T%d (process %s): read %s does not reflect preceding intra-txn append(s)", m.key, t.id, t.paired.process, formatReadList(m.readList)),
						})
					}
					ks.hasKnown = true
					ks.known = cur
					ks.pending = nil
				}
			}
		}
	}

	// Collect per-key observed reads from ok txns.
	type keyReadObs struct {
		txnID int
		list  []elleElem
	}
	readsByKey := map[string][]keyReadObs{}
	for _, t := range txns {
		if t.paired.kind != HistoryKindOK {
			continue
		}
		for _, m := range t.microOps {
			if m.kind == elleRead && m.hasRead {
				readsByKey[m.key] = append(readsByKey[m.key], keyReadObs{txnID: t.id, list: m.readList})
			}
		}
	}

	// 2. incompatible-order per key: all observed lists on a key must form a prefix chain.
	longestByKey := map[string][]elleElem{}
	var allKeys []string
	for k := range allAppended {
		allKeys = append(allKeys, k)
	}
	for k := range readsByKey {
		if _, exists := allAppended[k]; !exists {
			allKeys = append(allKeys, k)
		}
	}
	sort.Strings(allKeys)

	for _, k := range allKeys {
		obs := readsByKey[k]
		if len(obs) == 0 {
			continue
		}
		sortedObs := make([]keyReadObs, len(obs))
		copy(sortedObs, obs)
		sort.SliceStable(sortedObs, func(i, j int) bool {
			return len(sortedObs[i].list) < len(sortedObs[j].list)
		})

		incompat := false
		for i := 0; i+1 < len(sortedObs); i++ {
			a := sortedObs[i]
			b := sortedObs[i+1]
			if !isElemPrefix(a.list, b.list) {
				corruptedKeys[k] = true
				incompat = true
				tA := txns[a.txnID]
				tB := txns[b.txnID]
				anomalies = append(anomalies, HistoryAnomaly{
					Kind:      "incompatible-order",
					Key:       k,
					Ops:       []int{tA.paired.startPos, tB.paired.startPos},
					Processes: dedupStrings([]string{tA.paired.process, tB.paired.process}),
					Witness:   mergeTxnWitness(tA, tB),
					Message:   fmt.Sprintf("incompatible-order on key %q: T%d read %s while T%d read %s (neither is a prefix)", k, tA.id, formatReadList(a.list), tB.id, formatReadList(b.list)),
				})
				break
			}
		}
		if !incompat {
			longestByKey[k] = sortedObs[len(sortedObs)-1].list
		}
	}

	// 3. Session guarantees (monotonic-read, read-your-writes) when session/realtime order applies.
	if useSO || useRT {
		byProc := map[string][]elleTxn{}
		var procOrder []string
		for _, t := range txns {
			if t.paired.kind != HistoryKindOK {
				continue
			}
			if _, exists := byProc[t.paired.process]; !exists {
				procOrder = append(procOrder, t.paired.process)
			}
			byProc[t.paired.process] = append(byProc[t.paired.process], t)
		}
		for _, proc := range procOrder {
			procTxns := byProc[proc]
			sort.SliceStable(procTxns, func(i, j int) bool {
				return procTxns[i].paired.startPos < procTxns[j].paired.startPos
			})
			type prevRead struct {
				txnID int
				list  []elleElem
			}
			type ownAppend struct {
				txnID int
				canon string
				raw   any
			}
			lastRead := map[string]prevRead{}
			ownAppends := map[string][]ownAppend{}

			for _, t := range procTxns {
				for _, m := range t.microOps {
					if m.kind == elleRead && m.hasRead {
						if prev, ok := lastRead[m.key]; ok {
							if len(m.readList) < len(prev.list) || !isElemPrefix(prev.list, m.readList) {
								tPrev := txns[prev.txnID]
								anomalies = append(anomalies, HistoryAnomaly{
									Kind:      "monotonic-read",
									Key:       m.key,
									Ops:       []int{tPrev.paired.startPos, t.paired.startPos},
									Processes: []string{proc},
									Witness:   mergeTxnWitness(tPrev, t),
									Message:   fmt.Sprintf("monotonic-read violated on key %q for process %s: T%d read %s then later T%d read %s", m.key, proc, tPrev.id, formatReadList(prev.list), t.id, formatReadList(m.readList)),
								})
							}
						}
						if len(m.readList) >= len(lastRead[m.key].list) {
							lastRead[m.key] = prevRead{txnID: t.id, list: m.readList}
						}
						// read-your-writes check against prior ok txns in this session
						inRead := map[string]bool{}
						for _, e := range m.readList {
							inRead[e.canon] = true
						}
						for _, oa := range ownAppends[m.key] {
							if !inRead[oa.canon] {
								tApp := txns[oa.txnID]
								anomalies = append(anomalies, HistoryAnomaly{
									Kind:      "read-your-writes",
									Key:       m.key,
									Ops:       []int{tApp.paired.startPos, t.paired.startPos},
									Processes: []string{proc},
									Witness:   mergeTxnWitness(tApp, t),
									Message:   fmt.Sprintf("read-your-writes violated on key %q for process %s: T%d appended %s, missing in T%d read %s", m.key, proc, tApp.id, formatDisplayValue(oa.raw), t.id, formatReadList(m.readList)),
								})
								break
							}
						}
					}
				}
				for _, m := range t.microOps {
					if m.kind == elleAppend {
						ownAppends[m.key] = append(ownAppends[m.key], ownAppend{
							txnID: t.id,
							canon: m.appendVal.canon,
							raw:   m.appendVal.raw,
						})
					}
				}
			}
		}
	}

	// 4. stale-read and lost-append under realtime (or lost-append when missing from subsequent longest read).
	if useRT {
		for _, k := range allKeys {
			if corruptedKeys[k] {
				continue
			}
			lMax := longestByKey[k]
			inMax := map[string]bool{}
			for _, e := range lMax {
				inMax[e.canon] = true
			}
			obs := readsByKey[k]
			if len(obs) == 0 {
				continue
			}

			// Check committed appends vs subsequent reads in realtime order.
			for _, tW := range txns {
				if tW.paired.kind != HistoryKindOK {
					continue
				}
				for _, m := range tW.microOps {
					if m.kind != elleAppend || m.key != k {
						continue
					}
					for _, ro := range obs {
						tR := txns[ro.txnID]
						if tW.paired.endPos >= tR.paired.startPos {
							continue
						}
						found := false
						for _, e := range ro.list {
							if e.canon == m.appendVal.canon {
								found = true
								break
							}
						}
						if found {
							continue
						}
						if inMax[m.appendVal.canon] {
							anomalies = append(anomalies, HistoryAnomaly{
								Kind:      "stale-read",
								Key:       k,
								Ops:       []int{tW.paired.startPos, tR.paired.startPos},
								Processes: dedupStrings([]string{tW.paired.process, tR.paired.process}),
								Witness:   mergeTxnWitness(tW, tR),
								Message:   fmt.Sprintf("stale-read on key %q: T%d committed append(%s) before T%d started, but T%d read %s", k, tW.id, formatDisplayValue(m.appendVal.raw), tR.id, tR.id, formatReadList(ro.list)),
							})
						} else {
							anomalies = append(anomalies, HistoryAnomaly{
								Kind:      "lost-append",
								Key:       k,
								Ops:       []int{tW.paired.startPos, tR.paired.startPos},
								Processes: dedupStrings([]string{tW.paired.process, tR.paired.process}),
								Witness:   mergeTxnWitness(tW, tR),
								Message:   fmt.Sprintf("lost-append on key %q: T%d committed append(%s) before T%d started, but %s never appeared in %s", k, tW.id, formatDisplayValue(m.appendVal.raw), tR.id, formatDisplayValue(m.appendVal.raw), formatReadList(ro.list)),
							})
						}
						break
					}
				}
			}

			// Also detect realtime stale read between two reads (T1 read longer prefix before T2 started and read shorter prefix).
			for i := 0; i < len(obs); i++ {
				t1 := txns[obs[i].txnID]
				for j := 0; j < len(obs); j++ {
					if i == j {
						continue
					}
					t2 := txns[obs[j].txnID]
					if t1.paired.endPos < t2.paired.startPos && len(obs[j].list) < len(obs[i].list) {
						anomalies = append(anomalies, HistoryAnomaly{
							Kind:      "stale-read",
							Key:       k,
							Ops:       []int{t1.paired.startPos, t2.paired.startPos},
							Processes: dedupStrings([]string{t1.paired.process, t2.paired.process}),
							Witness:   mergeTxnWitness(t1, t2),
							Message:   fmt.Sprintf("stale-read on key %q: T%d observed %s before T%d started, yet T%d observed shorter prefix %s", k, t1.id, formatReadList(obs[i].list), t2.id, t2.id, formatReadList(obs[j].list)),
						})
						goto nextKeyRT
					}
				}
			}
		nextKeyRT:
		}
	}

	// 5. Dependency graph construction & SCC shortest-cycle search (G0, G1c, G-single, G2).
	active := make([]bool, len(txns))
	for i, t := range txns {
		if t.paired.kind == HistoryKindOK || observedInfo[i] {
			active[i] = true
		}
	}

	edges := buildElleGraph(txns, active, allKeys, corruptedKeys, longestByKey, useRT, useSO)
	cycles := findElleCycles(txns, edges, forbidG2)
	anomalies = append(anomalies, cycles...)

	return anomalies
}

func buildElleGraph(
	txns []elleTxn,
	active []bool,
	allKeys []string,
	corruptedKeys map[string]bool,
	longestByKey map[string][]elleElem,
	useRT, useSO bool,
) []elleEdge {
	n := len(txns)
	edgeSeen := map[string]bool{}
	var edges []elleEdge
	addEdge := func(from, to int, kind elleEdgeKind, key string) {
		if from == to || !active[from] || !active[to] {
			return
		}
		sig := fmt.Sprintf("%d>%d:%s:%s", from, to, kind, key)
		if edgeSeen[sig] {
			return
		}
		edgeSeen[sig] = true
		edges = append(edges, elleEdge{from: from, to: to, kind: kind, key: key})
	}

	for _, k := range allKeys {
		if corruptedKeys[k] {
			continue
		}
		lMax := longestByKey[k]
		// Map each element in lMax to its writer txn.
		writerOf := map[string]int{}
		for _, t := range txns {
			if !active[t.id] {
				continue
			}
			for _, m := range t.microOps {
				if m.kind == elleAppend && m.key == k {
					writerOf[m.appendVal.canon] = t.id
				}
			}
		}

		inMax := map[string]bool{}
		for i, e := range lMax {
			inMax[e.canon] = true
			if i+1 < len(lMax) {
				w1, ok1 := writerOf[e.canon]
				w2, ok2 := writerOf[lMax[i+1].canon]
				if ok1 && ok2 {
					addEdge(w1, w2, edgeWW, k)
				}
			}
		}

		// Any active (committed) append on k not observed in lMax must follow the tail of lMax
		// and be anti-depended on by reads that missed it.
		var unobservedWriters []int
		for _, t := range txns {
			if t.paired.kind != HistoryKindOK {
				continue
			}
			for _, m := range t.microOps {
				if m.kind == elleAppend && m.key == k && !inMax[m.appendVal.canon] {
					unobservedWriters = append(unobservedWriters, t.id)
					if len(lMax) > 0 {
						if tailW, ok := writerOf[lMax[len(lMax)-1].canon]; ok {
							addEdge(tailW, t.id, edgeWW, k)
						}
					}
				}
			}
		}

		// wr & rw edges for each committed read of key k.
		for _, t := range txns {
			if t.paired.kind != HistoryKindOK {
				continue
			}
			ownAppended := map[string]bool{}
			for _, m := range t.microOps {
				if m.kind == elleAppend && m.key == k {
					ownAppended[m.appendVal.canon] = true
				}
				if m.kind != elleRead || m.key != k || !m.hasRead {
					continue
				}
				// External prefix read by t (excluding elements appended earlier by t itself).
				extLen := 0
				for _, e := range m.readList {
					if ownAppended[e.canon] {
						break
					}
					extLen++
				}
				if extLen > 0 {
					lastExt := m.readList[extLen-1]
					if w, ok := writerOf[lastExt.canon]; ok {
						addEdge(w, t.id, edgeWR, k)
					}
				}
				// Anti-dependency to the next element in lMax not observed in m.readList.
				if extLen < len(lMax) && len(m.readList) < len(lMax) {
					nextElem := lMax[len(m.readList)]
					if w, ok := writerOf[nextElem.canon]; ok && w != t.id {
						addEdge(t.id, w, edgeRW, k)
					}
				}
				for _, uw := range unobservedWriters {
					if uw != t.id {
						addEdge(t.id, uw, edgeRW, k)
					}
				}
			}
		}
	}

	// Session order edges (so).
	if useSO {
		byProc := map[string][]int{}
		for i, t := range txns {
			if active[i] {
				byProc[t.paired.process] = append(byProc[t.paired.process], i)
			}
		}
		for _, ids := range byProc {
			sort.Slice(ids, func(i, j int) bool {
				return txns[ids[i]].paired.startPos < txns[ids[j]].paired.startPos
			})
			for i := 0; i+1 < len(ids); i++ {
				if txns[ids[i]].paired.endPos < txns[ids[i+1]].paired.startPos {
					addEdge(ids[i], ids[i+1], edgeSO, "")
				}
			}
		}
	}

	// Realtime order edges (rt) using exact interval-order transitive reduction.
	if useRT {
		activeIDs := make([]int, 0, n)
		for i := 0; i < n; i++ {
			if active[i] && txns[i].paired.kind == HistoryKindOK {
				activeIDs = append(activeIDs, i)
			}
		}
		sort.Slice(activeIDs, func(i, j int) bool {
			return txns[activeIDs[i]].paired.startPos < txns[activeIDs[j]].paired.startPos
		})
		for i, u := range activeIDs {
			uEnd := txns[u].paired.endPos
			minNextEnd := int(^uint(0) >> 1)
			for j := i + 1; j < len(activeIDs); j++ {
				v := activeIDs[j]
				vStart := txns[v].paired.startPos
				if vStart <= uEnd {
					continue
				}
				if vStart >= minNextEnd {
					break
				}
				addEdge(u, v, edgeRT, "")
				if txns[v].paired.endPos < minNextEnd {
					minNextEnd = txns[v].paired.endPos
				}
			}
		}
	}

	return edges
}

func findElleCycles(txns []elleTxn, edges []elleEdge, forbidG2 bool) []HistoryAnomaly {
	n := len(txns)
	if n == 0 || len(edges) == 0 {
		return nil
	}
	var out []HistoryAnomaly

	// Helper to build witness anomaly from a cycle of edges.
	makeCycleAnomaly := func(kind string, cycle []elleEdge) HistoryAnomaly {
		seenTxn := map[int]bool{}
		var witnessTxns []elleTxn
		var edgeDescs []string
		var opsIdx []int
		var procs []string
		for _, e := range cycle {
			edgeDescs = append(edgeDescs, e.String())
			if !seenTxn[e.from] {
				seenTxn[e.from] = true
				witnessTxns = append(witnessTxns, txns[e.from])
			}
			if !seenTxn[e.to] {
				seenTxn[e.to] = true
				witnessTxns = append(witnessTxns, txns[e.to])
			}
		}
		sort.Slice(witnessTxns, func(i, j int) bool {
			return witnessTxns[i].paired.startPos < witnessTxns[j].paired.startPos
		})
		var events []HistoryEvent
		for _, wt := range witnessTxns {
			opsIdx = append(opsIdx, wt.paired.startPos)
			procs = append(procs, wt.paired.process)
			events = append(events, wt.paired.events...)
		}
		sort.SliceStable(events, func(i, j int) bool {
			return events[i].Position < events[j].Position
		})
		return HistoryAnomaly{
			Kind:      kind,
			Ops:       opsIdx,
			Processes: dedupStrings(procs),
			Witness:   events,
			Detail: map[string]any{
				"cycle": edgeDescs,
			},
			Message: fmt.Sprintf("%s dependency cycle detected (%d edges): %s", kind, len(cycle), strings.Join(edgeDescs, "; ")),
		}
	}

	// 1. G0: shortest cycle using only ww edges.
	if c := shortestCycleInSubgraph(n, edges, func(e elleEdge) bool {
		return e.kind == edgeWW
	}); len(c) > 0 {
		out = append(out, makeCycleAnomaly("G0", c))
	}

	// 2. G1c: shortest cycle using non-rw edges (ww, wr, so, rt) that contains at least one non-ww edge.
	if c := shortestG1cCycle(n, edges); len(c) > 0 {
		out = append(out, makeCycleAnomaly("G1c", c))
	}

	// 3. G-single: shortest cycle using >=1 non-rw edges and exactly 1 rw edge.
	if c := shortestGSingleCycle(n, edges); len(c) > 0 {
		out = append(out, makeCycleAnomaly("G-single", c))
	}

	// 4. G2: shortest cycle using >= 2 rw edges (only forbidden under serializable levels).
	if forbidG2 {
		if c := shortestG2Cycle(n, edges); len(c) > 0 {
			out = append(out, makeCycleAnomaly("G2", c))
		}
	}

	return out
}

func tarjanSCC(n int, adj [][]elleEdge) [][]int {
	index := 0
	indices := make([]int, n)
	lowlink := make([]int, n)
	onStack := make([]bool, n)
	for i := range indices {
		indices[i] = -1
	}
	var stack []int
	var sccs [][]int

	var strongConnect func(v int)
	strongConnect = func(v int) {
		indices[v] = index
		lowlink[v] = index
		index++
		stack = append(stack, v)
		onStack[v] = true

		for _, e := range adj[v] {
			w := e.to
			if indices[w] == -1 {
				strongConnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] {
				if indices[w] < lowlink[v] {
					lowlink[v] = indices[w]
				}
			}
		}

		if lowlink[v] == indices[v] {
			var scc []int
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				scc = append(scc, w)
				if w == v {
					break
				}
			}
			sccs = append(sccs, scc)
		}
	}

	for v := 0; v < n; v++ {
		if indices[v] == -1 {
			strongConnect(v)
		}
	}
	return sccs
}

func shortestCycleInSubgraph(n int, edges []elleEdge, allow func(elleEdge) bool) []elleEdge {
	adj := make([][]elleEdge, n)
	for _, e := range edges {
		if allow(e) {
			adj[e.from] = append(adj[e.from], e)
		}
	}
	sccs := tarjanSCC(n, adj)
	var best []elleEdge

	for _, scc := range sccs {
		if len(scc) <= 1 {
			continue
		}
		inSCC := make([]bool, n)
		for _, v := range scc {
			inSCC[v] = true
		}
		for _, start := range scc {
			for _, e := range adj[start] {
				if !inSCC[e.to] {
					continue
				}
				if e.to == start {
					return []elleEdge{e}
				}
				rest := bfsShortestReturn(n, adj, inSCC, e.to, start, maxLenLimit(best, 1))
				if len(rest) > 0 {
					cand := append([]elleEdge{e}, rest...)
					if len(best) == 0 || len(cand) < len(best) {
						best = cand
					}
				}
			}
		}
	}
	return best
}

func shortestG1cCycle(n int, edges []elleEdge) []elleEdge {
	adj := make([][]elleEdge, n)
	for _, e := range edges {
		if e.kind != edgeRW {
			adj[e.from] = append(adj[e.from], e)
		}
	}
	sccs := tarjanSCC(n, adj)
	var best []elleEdge

	for _, scc := range sccs {
		if len(scc) <= 1 {
			continue
		}
		inSCC := make([]bool, n)
		for _, v := range scc {
			inSCC[v] = true
		}
		// Any G1c cycle must include at least one non-ww edge (e.g. wr, so, rt).
		for _, u := range scc {
			for _, e := range adj[u] {
				if !inSCC[e.to] || e.kind == edgeWW {
					continue
				}
				if e.to == u {
					return []elleEdge{e}
				}
				rest := bfsShortestReturn(n, adj, inSCC, e.to, u, maxLenLimit(best, 1))
				if len(rest) > 0 {
					cand := append([]elleEdge{e}, rest...)
					if len(best) == 0 || len(cand) < len(best) {
						best = cand
					}
				}
			}
		}
	}
	return best
}

func shortestGSingleCycle(n int, edges []elleEdge) []elleEdge {
	fullAdj := make([][]elleEdge, n)
	nonRWAdj := make([][]elleEdge, n)
	for _, e := range edges {
		fullAdj[e.from] = append(fullAdj[e.from], e)
		if e.kind != edgeRW {
			nonRWAdj[e.from] = append(nonRWAdj[e.from], e)
		}
	}
	sccs := tarjanSCC(n, fullAdj)
	var best []elleEdge

	for _, scc := range sccs {
		if len(scc) <= 1 {
			continue
		}
		inSCC := make([]bool, n)
		for _, v := range scc {
			inSCC[v] = true
		}
		for _, u := range scc {
			for _, rwEdge := range fullAdj[u] {
				if rwEdge.kind != edgeRW || !inSCC[rwEdge.to] {
					continue
				}
				rest := bfsShortestReturn(n, nonRWAdj, inSCC, rwEdge.to, u, maxLenLimit(best, 1))
				if len(rest) > 0 {
					cand := append([]elleEdge{rwEdge}, rest...)
					if len(best) == 0 || len(cand) < len(best) {
						best = cand
					}
				}
			}
		}
	}
	return best
}

func shortestG2Cycle(n int, edges []elleEdge) []elleEdge {
	fullAdj := make([][]elleEdge, n)
	for _, e := range edges {
		fullAdj[e.from] = append(fullAdj[e.from], e)
	}
	sccs := tarjanSCC(n, fullAdj)
	var best []elleEdge

	type state struct {
		v  int
		rw int // clamped to 0, 1, 2 (>=2)
	}

	for _, scc := range sccs {
		if len(scc) <= 1 {
			continue
		}
		inSCC := make([]bool, n)
		for _, v := range scc {
			inSCC[v] = true
		}
		for _, start := range scc {
			hasRW := false
			for _, e := range fullAdj[start] {
				if e.kind == edgeRW && inSCC[e.to] {
					hasRW = true
					break
				}
			}
			if !hasRW {
				continue
			}

			// State-space BFS from (start, 0) to (start, 2).
			totalStates := n * 3
			parentState := make([]int, totalStates)
			parentEdge := make([]elleEdge, totalStates)
			visited := make([]bool, totalStates)
			for i := range parentState {
				parentState[i] = -1
			}

			type qItem struct {
				st   state
				dist int
			}
			var queue []qItem

			for _, e := range fullAdj[start] {
				if !inSCC[e.to] {
					continue
				}
				rw := 0
				if e.kind == edgeRW {
					rw = 1
				}
				idx := e.to*3 + rw
				if !visited[idx] {
					visited[idx] = true
					parentState[idx] = start * 3
					parentEdge[idx] = e
					queue = append(queue, qItem{st: state{v: e.to, rw: rw}, dist: 1})
				}
			}

			limit := len(best)
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				if limit > 0 && cur.dist >= limit {
					break
				}
				if cur.st.v == start && cur.st.rw >= 2 {
					// Reconstruct cycle and ensure it is simple.
					var rev []elleEdge
					sIdx := start*3 + cur.st.rw
					for sIdx != start*3 {
						rev = append(rev, parentEdge[sIdx])
						sIdx = parentState[sIdx]
					}
					for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
						rev[i], rev[j] = rev[j], rev[i]
					}
					if isSimpleCycle(rev) && (len(best) == 0 || len(rev) < len(best)) {
						best = rev
					}
					break
				}
				for _, e := range fullAdj[cur.st.v] {
					if !inSCC[e.to] {
						continue
					}
					nextRW := cur.st.rw
					if e.kind == edgeRW && nextRW < 2 {
						nextRW++
					}
					// Never re-enter start with fewer than 2 rw edges (prevents looping
					// twice around a G-single cycle).
					if e.to == start && nextRW < 2 {
						continue
					}
					idx := e.to*3 + nextRW
					if !visited[idx] {
						visited[idx] = true
						parentState[idx] = cur.st.v*3 + cur.st.rw
						parentEdge[idx] = e
						queue = append(queue, qItem{st: state{v: e.to, rw: nextRW}, dist: cur.dist + 1})
					}
				}
			}
		}
	}
	return best
}

func maxLenLimit(best []elleEdge, prefixLen int) int {
	if len(best) == 0 {
		return 0
	}
	rem := len(best) - prefixLen
	if rem <= 1 {
		return 1
	}
	return rem
}

func bfsShortestReturn(n int, adj [][]elleEdge, inSCC []bool, src, dst, maxLen int) []elleEdge {
	if src == dst {
		return nil
	}
	visited := make([]bool, n)
	parent := make([]int, n)
	parentEdge := make([]elleEdge, n)
	for i := range parent {
		parent[i] = -1
	}
	type qNode struct {
		v    int
		dist int
	}
	visited[src] = true
	queue := []qNode{{v: src, dist: 0}}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if maxLen > 0 && cur.dist >= maxLen {
			break
		}
		for _, e := range adj[cur.v] {
			if !inSCC[e.to] {
				continue
			}
			if e.to == dst {
				var rev []elleEdge
				rev = append(rev, e)
				p := cur.v
				for p != src {
					rev = append(rev, parentEdge[p])
					p = parent[p]
				}
				for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
					rev[i], rev[j] = rev[j], rev[i]
				}
				return rev
			}
			if !visited[e.to] {
				visited[e.to] = true
				parent[e.to] = cur.v
				parentEdge[e.to] = e
				queue = append(queue, qNode{v: e.to, dist: cur.dist + 1})
			}
		}
	}
	return nil
}

func mergeTxnWitness(txns ...elleTxn) []HistoryEvent {
	var out []HistoryEvent
	seen := map[int]bool{}
	for _, t := range txns {
		for _, ev := range t.paired.events {
			if !seen[ev.Position] {
				seen[ev.Position] = true
				out = append(out, ev)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Position < out[j].Position
	})
	return out
}

func isElemPrefix(a, b []elleElem) bool {
	if len(a) > len(b) {
		return false
	}
	for i := range a {
		if a[i].canon != b[i].canon {
			return false
		}
	}
	return true
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasSuffix(list, suffix []string) bool {
	if len(suffix) > len(list) {
		return false
	}
	offset := len(list) - len(suffix)
	for i := range suffix {
		if list[offset+i] != suffix[i] {
			return false
		}
	}
	return true
}

func formatReadList(list []elleElem) string {
	if len(list) == 0 {
		return "[]"
	}
	parts := make([]string, len(list))
	for i, e := range list {
		parts[i] = formatDisplayValue(e.raw)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func isSimpleCycle(cycle []elleEdge) bool {
	if len(cycle) == 0 {
		return false
	}
	seen := make(map[int]bool, len(cycle))
	for _, e := range cycle {
		if seen[e.from] {
			return false
		}
		seen[e.from] = true
	}
	return true
}
