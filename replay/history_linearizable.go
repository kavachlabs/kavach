package replay

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// LinearizableModel selects the state-machine semantics for linearizability checking.
type LinearizableModel string

const (
	ModelRegister LinearizableModel = "register"
	ModelCAS      LinearizableModel = "cas"
)

const defaultLinearizableStepBudget = 2_000_000

type initialAnySentinel struct{}

// InitialAny is a sentinel value for LinearizableOptions.Initial indicating
// that the register may start in any arbitrary pre-existing value.
var InitialAny any = initialAnySentinel{}

// LinearizableOptions configures CheckLinearizable.
type LinearizableOptions struct {
	Name        string
	Model       LinearizableModel // "register" (default) or "cas"
	Initial     any               // initial register value (nil by default; InitialAny allows any initial value)
	InitialMode string            // "", "nil", "any", or "exact"
	UseVersion  bool              // parse and enforce store-assigned @version metadata
	StepBudget  int               // search step budget (default 2_000_000; <=0 uses default)
	NoShrink    bool              // disable ddmin witness minimization
}

type versionedVal struct {
	valCanon string
	valRaw   any
	hasVer   bool
	ver      int64
}

type linOpKind int

const (
	linOpRead linOpKind = iota
	linOpWrite
	linOpCAS
)

type linOp struct {
	paired      pairedOp
	key         string
	opKind      linOpKind
	isInfo      bool
	readVal     versionedVal
	writeVal    versionedVal
	casExpected versionedVal
	casNew      versionedVal
	casApplied  bool
}

type regState struct {
	unconstrained bool
	valCanon      string
	valRaw        any
	ver           int64
}

func (s regState) key(useVersion bool) string {
	if s.unconstrained {
		return "?"
	}
	if useVersion {
		return s.valCanon + "@" + strconv.FormatInt(s.ver, 10)
	}
	return s.valCanon
}

// CheckLinearizable verifies linearizability per key using Wing-Gong-Lowe (WGL)
// search with state memoization, proper info (unknown outcome) semantics,
// optional @version tracking, configurable step budget, and ddmin minimal
// sound witness extraction.
func CheckLinearizable(events []HistoryEvent, opts LinearizableOptions) HistoryCheckResult {
	model := opts.Model
	if model == "" {
		model = ModelRegister
	}
	budget := opts.StepBudget
	if budget <= 0 {
		budget = defaultLinearizableStepBudget
	}
	name := opts.Name
	if name == "" {
		name = "default"
	}

	res := HistoryCheckResult{
		Name:   name,
		Type:   "linearizable:" + string(model),
		Passed: true,
	}

	if model != ModelRegister && model != ModelCAS {
		res.Passed = false
		res.Summary = fmt.Sprintf("unsupported linearizability model %q", model)
		res.Anomalies = []HistoryAnomaly{{
			Kind:    "invalid-model",
			Message: res.Summary,
		}}
		return res
	}

	histOrder, histGroups := splitHistories(events)
	if len(histOrder) == 0 {
		res.Summary = fmt.Sprintf("linearizable (%s): 0 operations across 0 keys", model)
		return res
	}

	totalOps := 0
	totalKeys := 0
	remainingBudget := budget

	for _, hName := range histOrder {
		hEvents := histGroups[hName]
		paired, err := pairHistoryEvents(hEvents)
		if err != nil {
			res.Passed = false
			res.Summary = err.Error()
			res.Anomalies = append(res.Anomalies, HistoryAnomaly{
				Kind:    "malformed-history",
				Message: err.Error(),
			})
			return res
		}

		byKey := map[string][]linOp{}
		var keyOrder []string
		for _, p := range paired {
			lop, ok, parseErr := parseLinOp(p, model, opts.UseVersion)
			if parseErr != nil {
				res.Passed = false
				res.Summary = parseErr.Error()
				res.Anomalies = append(res.Anomalies, HistoryAnomaly{
					Kind:    "malformed-operation",
					Message: parseErr.Error(),
					Ops:     []int{p.startPos},
					Witness: p.events,
				})
				return res
			}
			if !ok {
				continue
			}
			totalOps++
			if _, exists := byKey[lop.key]; !exists {
				keyOrder = append(keyOrder, lop.key)
			}
			byKey[lop.key] = append(byKey[lop.key], lop)
		}
		sort.Strings(keyOrder)
		totalKeys += len(keyOrder)

		for _, key := range keyOrder {
			keyOps := byKey[key]
			// Filter out definite fail ops and pure info reads (cannot mutate or observe).
			searchOps := filterActiveLinOps(keyOps)
			status, stepsUsed := checkKeyWGL(searchOps, opts, remainingBudget)
			remainingBudget -= stepsUsed
			if remainingBudget < 0 {
				remainingBudget = 0
			}

			switch status {
			case wglLinearizable:
				continue
			case wglUndecided:
				res.Passed = false
				res.Undecided = true
				res.Anomalies = append(res.Anomalies, HistoryAnomaly{
					Kind:    "undecided",
					Key:     key,
					Message: fmt.Sprintf("key %q exceeded search step budget (%d steps) without finding a linearization or counterexample", key, budget),
				})
			case wglNonLinearizable:
				res.Passed = false
				witnessOps := searchOps
				if !opts.NoShrink {
					witnessOps = shrinkLinWitnessDDMin(searchOps, opts, budget)
				}
				witnessEvents := flattenLinEvents(witnessOps)
				explanation := explainLinViolation(key, model, witnessOps, opts)
				var opsIdx []int
				var procs []string
				for _, op := range witnessOps {
					opsIdx = append(opsIdx, op.paired.startPos)
					procs = append(procs, op.paired.process)
				}
				res.Anomalies = append(res.Anomalies, HistoryAnomaly{
					Kind:      "non-linearizable",
					Key:       key,
					Message:   explanation,
					Ops:       opsIdx,
					Processes: dedupStrings(procs),
					Witness:   witnessEvents,
				})
				if len(res.Witness) == 0 || len(witnessEvents) < len(res.Witness) {
					res.Witness = witnessEvents
				}
			}
		}
	}

	res.Ops = totalOps
	res.Keys = totalKeys

	if !res.Passed {
		// If at least one definite non-linearizable anomaly was found, prefer reporting
		// non-linearizable (Undecided=false) over undecided on another key.
		hasDefinite := false
		for _, a := range res.Anomalies {
			if a.Kind != "undecided" {
				hasDefinite = true
				break
			}
		}
		if hasDefinite {
			res.Undecided = false
		}
		res.Summary = res.Anomalies[0].Message
		return res
	}

	res.Summary = fmt.Sprintf("linearizable (%s): %d operations across %d key(s)", model, totalOps, totalKeys)
	return res
}

func initialState(opts LinearizableOptions) regState {
	mode := strings.ToLower(strings.TrimSpace(opts.InitialMode))
	if mode == "any" || opts.Initial == InitialAny {
		return regState{unconstrained: true}
	}
	if mode == "nil" || (mode == "" && opts.Initial == nil) {
		return regState{
			unconstrained: false,
			valCanon:      canonicalValue(nil),
			valRaw:        nil,
			ver:           0,
		}
	}
	vv := parseVersionedVal(opts.Initial, nil, opts.UseVersion)
	return regState{
		unconstrained: false,
		valCanon:      vv.valCanon,
		valRaw:        vv.valRaw,
		ver:           vv.ver,
	}
}

func parseLinOp(p pairedOp, model LinearizableModel, useVersion bool) (linOp, bool, error) {
	opName := strings.ToLower(strings.TrimSpace(p.op))
	var kind linOpKind
	switch opName {
	case "read", "r", "get":
		kind = linOpRead
	case "write", "w", "put", "set":
		kind = linOpWrite
	case "cas", "compare_and_set", "compare-and-set":
		if model != ModelCAS {
			return linOp{}, false, fmt.Errorf("cas operation at position %d is not supported under %s model", p.startPos, model)
		}
		kind = linOpCAS
	default:
		return linOp{}, false, nil
	}

	key, val, expVal, newVal, casOK, verHint := extractLinArgs(p, kind)
	if key == "" {
		key = "default"
	}

	lo := linOp{
		paired: p,
		key:    key,
		opKind: kind,
		isInfo: p.kind == HistoryKindInfo,
	}

	switch kind {
	case linOpRead:
		lo.readVal = parseVersionedVal(val, verHint, useVersion)
	case linOpWrite:
		lo.writeVal = parseVersionedVal(val, verHint, useVersion)
	case linOpCAS:
		lo.casExpected = parseVersionedVal(expVal, nil, useVersion)
		lo.casNew = parseVersionedVal(newVal, verHint, useVersion)
		lo.casApplied = casOK
	}
	return lo, true, nil
}

func extractLinArgs(p pairedOp, kind linOpKind) (key string, val any, expVal any, newVal any, casOK bool, verHint any) {
	casOK = p.kind == HistoryKindOK

	// Helper to inspect either map or slice args.
	readSource := func(src any, isEnd bool) {
		if src == nil {
			return
		}
		switch t := src.(type) {
		case map[string]any:
			if k := extractStringField(t, "key", "k"); k != "" {
				key = k
			}
			if vh, ok := extractAnyField(t, "version", "ver", "rev"); ok {
				verHint = vh
			}
			switch kind {
			case linOpRead, linOpWrite:
				if v, ok := extractAnyField(t, "value", "val", "result", "out", "in"); ok {
					val = v
				}
			case linOpCAS:
				if e, ok := extractAnyField(t, "expected", "old", "from", "cmp"); ok {
					expVal = e
				}
				if n, ok := extractAnyField(t, "new", "to", "value", "val"); ok {
					newVal = n
				}
				if isEnd {
					if okv, ok := extractAnyField(t, "ok", "applied", "swapped", "success", "result"); ok {
						if b, isBool := okv.(bool); isBool {
							casOK = b
						}
					}
				}
			}
		case []any:
			switch kind {
			case linOpRead, linOpWrite:
				if len(t) == 1 {
					val = t[0]
				} else if len(t) >= 2 {
					if ks, ok := t[0].(string); ok && ks != "" {
						key = ks
					}
					val = t[1]
				}
			case linOpCAS:
				if len(t) == 2 {
					expVal = t[0]
					newVal = t[1]
				} else if len(t) >= 3 {
					if ks, ok := t[0].(string); ok && ks != "" {
						key = ks
					}
					expVal = t[1]
					newVal = t[2]
					if len(t) >= 4 && isEnd {
						if b, isBool := t[3].(bool); isBool {
							casOK = b
						}
					}
				}
			}
		default:
			if isEnd && kind == linOpRead {
				val = src
			} else if !isEnd && kind == linOpWrite {
				val = src
			}
		}
	}

	readSource(p.args, false)
	if p.endArgs != nil {
		readSource(p.endArgs, true)
	}
	return key, val, expVal, newVal, casOK, verHint
}

func parseVersionedVal(v any, verHint any, useVersion bool) versionedVal {
	if !useVersion {
		return versionedVal{
			valCanon: canonicalValue(v),
			valRaw:   v,
		}
	}
	if verHint != nil {
		if ver, ok := asInt64(verHint); ok {
			// Still strip @ver if v also includes it.
			base, _, _ := splitAtVersion(v)
			return versionedVal{
				valCanon: canonicalValue(base),
				valRaw:   base,
				hasVer:   true,
				ver:      ver,
			}
		}
	}
	base, ver, hasVer := splitAtVersion(v)
	return versionedVal{
		valCanon: canonicalValue(base),
		valRaw:   base,
		hasVer:   hasVer,
		ver:      ver,
	}
}

func splitAtVersion(v any) (any, int64, bool) {
	s, ok := v.(string)
	if !ok {
		return v, 0, false
	}
	idx := strings.LastIndexByte(s, '@')
	if idx < 0 || idx == len(s)-1 {
		return v, 0, false
	}
	verStr := s[idx+1:]
	ver, err := strconv.ParseInt(verStr, 10, 64)
	if err != nil {
		return v, 0, false
	}
	prefix := s[:idx]
	if prefix == "nil" || prefix == "null" {
		return nil, ver, true
	}
	if n, err := strconv.ParseInt(prefix, 10, 64); err == nil {
		return n, ver, true
	}
	return prefix, ver, true
}

func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int64:
		return t, true
	case uint64:
		return int64(t), true
	case float64:
		if t == math.Trunc(t) {
			return int64(t), true
		}
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func filterActiveLinOps(keyOps []linOp) []linOp {
	out := make([]linOp, 0, len(keyOps))
	for _, op := range keyOps {
		if op.paired.kind == HistoryKindFail {
			continue
		}
		// An info read has unknown return value and cannot mutate state, so it
		// can never help or hurt linearizability.
		if op.isInfo && op.opKind == linOpRead {
			continue
		}
		out = append(out, op)
	}
	return out
}

type wglStatus int

const (
	wglLinearizable wglStatus = iota
	wglNonLinearizable
	wglUndecided
)

type wglEntry struct {
	pos      int
	isReturn bool
	opIdx    int
}

func applyLinOp(st regState, op linOp, useVersion bool) (regState, bool) {
	switch op.opKind {
	case linOpRead:
		if st.unconstrained {
			next := regState{
				unconstrained: false,
				valCanon:      op.readVal.valCanon,
				valRaw:        op.readVal.valRaw,
				ver:           op.readVal.ver,
			}
			return next, true
		}
		if op.readVal.valCanon != st.valCanon {
			return st, false
		}
		if useVersion && op.readVal.hasVer && op.readVal.ver != st.ver {
			return st, false
		}
		return st, true

	case linOpWrite:
		nextVer := st.ver + 1
		if useVersion && op.writeVal.hasVer {
			if !st.unconstrained && op.writeVal.ver <= st.ver {
				return st, false
			}
			nextVer = op.writeVal.ver
		}
		return regState{
			unconstrained: false,
			valCanon:      op.writeVal.valCanon,
			valRaw:        op.writeVal.valRaw,
			ver:           nextVer,
		}, true

	case linOpCAS:
		if !op.casApplied {
			// Completed CAS that returned false (precondition mismatch).
			if st.unconstrained {
				// Any initial value != expected could explain mismatch.
				return st, true
			}
			if op.casExpected.valCanon != st.valCanon {
				return st, true
			}
			if useVersion && op.casExpected.hasVer && op.casExpected.ver != st.ver {
				return st, true
			}
			return st, false
		}
		// Successful CAS (or info CAS tentatively applied).
		if !st.unconstrained {
			if op.casExpected.valCanon != st.valCanon {
				return st, false
			}
			if useVersion && op.casExpected.hasVer && op.casExpected.ver != st.ver {
				return st, false
			}
		}
		nextVer := st.ver + 1
		if useVersion && op.casNew.hasVer {
			if !st.unconstrained && op.casNew.ver <= st.ver {
				return st, false
			}
			nextVer = op.casNew.ver
		}
		return regState{
			unconstrained: false,
			valCanon:      op.casNew.valCanon,
			valRaw:        op.casNew.valRaw,
			ver:           nextVer,
		}, true
	}
	return st, false
}

func checkKeyWGL(ops []linOp, opts LinearizableOptions, budget int) (wglStatus, int) {
	n := len(ops)
	if n == 0 {
		return wglLinearizable, 0
	}
	requiredCount := 0
	for _, op := range ops {
		if !op.isInfo {
			requiredCount++
		}
	}
	if requiredCount == 0 {
		return wglLinearizable, 0
	}

	entries := make([]wglEntry, 0, 2*n)
	for i, op := range ops {
		entries = append(entries, wglEntry{
			pos:      op.paired.startPos,
			isReturn: false,
			opIdx:    i,
		})
		if !op.isInfo {
			entries = append(entries, wglEntry{
				pos:      op.paired.endPos,
				isReturn: true,
				opIdx:    i,
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].pos != entries[j].pos {
			return entries[i].pos < entries[j].pos
		}
		if entries[i].opIdx == entries[j].opIdx {
			return !entries[i].isReturn && entries[j].isReturn
		}
		if entries[i].isReturn != entries[j].isReturn {
			return !entries[i].isReturn
		}
		return entries[i].opIdx < entries[j].opIdx
	})

	// Doubly-linked list with node 0 as dummy head.
	m := len(entries)
	next := make([]int, m+1)
	prev := make([]int, m+1)
	for i := 0; i <= m; i++ {
		next[i] = i + 1
		prev[i] = i - 1
	}
	next[m] = -1

	callNode := make([]int, n)
	retNode := make([]int, n)
	for i := range retNode {
		retNode[i] = -1
	}
	for idx, e := range entries {
		node := idx + 1
		if e.isReturn {
			retNode[e.opIdx] = node
		} else {
			callNode[e.opIdx] = node
		}
	}

	unlink := func(node int) {
		p := prev[node]
		nx := next[node]
		next[p] = nx
		if nx != -1 {
			prev[nx] = p
		}
	}
	relink := func(node int) {
		p := prev[node]
		nx := next[node]
		if nx != -1 {
			prev[nx] = node
		}
		next[p] = node
	}
	liftOp := func(opIdx int) {
		unlink(callNode[opIdx])
		if retNode[opIdx] != -1 {
			unlink(retNode[opIdx])
		}
	}
	unliftOp := func(opIdx int) {
		if retNode[opIdx] != -1 {
			relink(retNode[opIdx])
		}
		relink(callNode[opIdx])
	}

	bitsetLen := (n + 7) / 8
	bitset := make([]byte, bitsetLen)
	visited := map[string]struct{}{}

	type frame struct {
		candidates []int
		candPos    int
		chosenOp   int
		prevState  regState
		hasChosen  bool
	}

	collectCandidates := func() []int {
		var cands []int
		for cur := next[0]; cur != -1; cur = next[cur] {
			e := entries[cur-1]
			if e.isReturn {
				break
			}
			cands = append(cands, e.opIdx)
		}
		return cands
	}

	initSt := initialState(opts)
	stack := []frame{{
		candidates: collectCandidates(),
		prevState:  initSt,
	}}
	curState := initSt
	remainingReq := requiredCount
	steps := 0

	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.hasChosen {
			// Returned from exploring top.chosenOp; undo its transition.
			opIdx := top.chosenOp
			unliftOp(opIdx)
			bitset[opIdx>>3] &^= 1 << uint(opIdx&7)
			if !ops[opIdx].isInfo {
				remainingReq++
			}
			curState = top.prevState
			top.hasChosen = false
			top.candPos++
		}

		if top.candPos >= len(top.candidates) {
			stack = stack[:len(stack)-1]
			continue
		}

		opIdx := top.candidates[top.candPos]
		steps++
		if steps > budget {
			return wglUndecided, steps
		}

		nextSt, ok := applyLinOp(curState, ops[opIdx], opts.UseVersion)
		if !ok {
			top.candPos++
			continue
		}

		// Compute next bitset + state memo key.
		bitset[opIdx>>3] |= 1 << uint(opIdx&7)
		memoKey := string(bitset) + "|" + nextSt.key(opts.UseVersion)
		if _, seen := visited[memoKey]; seen {
			bitset[opIdx>>3] &^= 1 << uint(opIdx&7)
			top.candPos++
			continue
		}
		visited[memoKey] = struct{}{}

		if !ops[opIdx].isInfo {
			remainingReq--
		}
		if remainingReq == 0 {
			return wglLinearizable, steps
		}

		liftOp(opIdx)
		top.chosenOp = opIdx
		top.hasChosen = true
		curState = nextSt

		stack = append(stack, frame{
			candidates: collectCandidates(),
			prevState:  nextSt,
		})
	}

	return wglNonLinearizable, steps
}

// shrinkLinWitnessDDMin runs ddmin over paired operations while preserving soundness:
// a subset is accepted as a witness only if every observed non-initial value that
// had a causal/overlapping producer in the full history retains at least one such
// producer, and WGL confirms the subset is strictly non-linearizable.
func shrinkLinWitnessDDMin(fullOps []linOp, opts LinearizableOptions, budget int) []linOp {
	if len(fullOps) <= 1 {
		return fullOps
	}
	initSt := initialState(opts)

	// Build producer sets for soundness: for each op i, producers[i] lists indices
	// of operations j != i in fullOps that can produce the value observed/matched by i.
	producers := make([][]int, len(fullOps))
	antiInitial := make([][]int, len(fullOps))
	for i, op := range fullOps {
		var needVal *versionedVal
		switch op.opKind {
		case linOpRead:
			v := op.readVal
			needVal = &v
		case linOpCAS:
			if op.casApplied {
				v := op.casExpected
				needVal = &v
			} else if !initSt.unconstrained && op.casExpected.valCanon == initSt.valCanon &&
				(!opts.UseVersion || !op.casExpected.hasVer || op.casExpected.ver == initSt.ver) {
				// Failed CAS when initial state matches expected needs a mutating op.
				for j, w := range fullOps {
					if j == i || w.paired.startPos >= op.paired.endPos {
						continue
					}
					if w.opKind == linOpWrite && (w.writeVal.valCanon != op.casExpected.valCanon || opts.UseVersion) {
						antiInitial[i] = append(antiInitial[i], j)
					} else if w.opKind == linOpCAS && w.casApplied && (w.casNew.valCanon != op.casExpected.valCanon || opts.UseVersion) {
						antiInitial[i] = append(antiInitial[i], j)
					}
				}
			}
		}
		if needVal == nil {
			continue
		}
		matchesInit := !initSt.unconstrained && needVal.valCanon == initSt.valCanon &&
			(!opts.UseVersion || !needVal.hasVer || needVal.ver == initSt.ver)
		if matchesInit {
			continue
		}
		for j, w := range fullOps {
			if j == i || w.paired.startPos >= op.paired.endPos {
				continue
			}
			var wrote versionedVal
			canProduce := false
			if w.opKind == linOpWrite {
				wrote = w.writeVal
				canProduce = true
			} else if w.opKind == linOpCAS && w.casApplied {
				wrote = w.casNew
				canProduce = true
			}
			if !canProduce {
				continue
			}
			if wrote.valCanon != needVal.valCanon {
				continue
			}
			if opts.UseVersion && needVal.hasVer && wrote.hasVer && wrote.ver != needVal.ver {
				continue
			}
			producers[i] = append(producers[i], j)
		}
	}

	probeBudget := budget
	if probeBudget > 200_000 {
		probeBudget = 200_000
	}

	isSoundFailing := func(indices []int) bool {
		if len(indices) == 0 {
			return false
		}
		inSet := make([]bool, len(fullOps))
		for _, idx := range indices {
			inSet[idx] = true
		}
		for _, idx := range indices {
			if len(producers[idx]) > 0 {
				hasProd := false
				for _, p := range producers[idx] {
					if inSet[p] {
						hasProd = true
						break
					}
				}
				if !hasProd {
					return false
				}
			}
			if len(antiInitial[idx]) > 0 {
				hasMut := false
				for _, p := range antiInitial[idx] {
					if inSet[p] {
						hasMut = true
						break
					}
				}
				if !hasMut {
					return false
				}
			}
		}
		sub := make([]linOp, len(indices))
		for k, idx := range indices {
			sub[k] = fullOps[idx]
		}
		status, _ := checkKeyWGL(sub, opts, probeBudget)
		return status == wglNonLinearizable
	}

	current := make([]int, len(fullOps))
	for i := range current {
		current[i] = i
	}

	n := 2
	for len(current) >= 2 {
		chunkSize := (len(current) + n - 1) / n
		if chunkSize < 1 {
			chunkSize = 1
		}
		reduced := false

		// 1. Try each individual chunk.
		for start := 0; start < len(current); start += chunkSize {
			end := start + chunkSize
			if end > len(current) {
				end = len(current)
			}
			chunk := current[start:end]
			if len(chunk) < len(current) && isSoundFailing(chunk) {
				current = append([]int(nil), chunk...)
				n = 2
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		// 2. Try complements (removing each chunk).
		if n > 2 || len(current) > 2 {
			for start := 0; start < len(current); start += chunkSize {
				end := start + chunkSize
				if end > len(current) {
					end = len(current)
				}
				comp := make([]int, 0, len(current)-(end-start))
				comp = append(comp, current[:start]...)
				comp = append(comp, current[end:]...)
				if len(comp) > 0 && len(comp) < len(current) && isSoundFailing(comp) {
					current = comp
					if n > 2 {
						n--
					}
					reduced = true
					break
				}
			}
			if reduced {
				continue
			}
		}

		if n >= len(current) {
			break
		}
		n *= 2
		if n > len(current) {
			n = len(current)
		}
	}

	out := make([]linOp, len(current))
	for i, idx := range current {
		out[i] = fullOps[idx]
	}
	return out
}

func flattenLinEvents(ops []linOp) []HistoryEvent {
	var out []HistoryEvent
	for _, op := range ops {
		out = append(out, op.paired.events...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Position < out[j].Position
	})
	return out
}

func explainLinViolation(key string, model LinearizableModel, witness []linOp, opts LinearizableOptions) string {
	var parts []string
	for _, op := range witness {
		switch op.opKind {
		case linOpRead:
			parts = append(parts, fmt.Sprintf("%s:read()->%s@pos%d..%d",
				op.paired.process, formatLinVal(op.readVal, opts.UseVersion), op.paired.startPos, op.paired.endPos))
		case linOpWrite:
			tag := ""
			if op.isInfo {
				tag = "(info)"
			}
			parts = append(parts, fmt.Sprintf("%s:write(%s)%s@pos%d",
				op.paired.process, formatLinVal(op.writeVal, opts.UseVersion), tag, op.paired.startPos))
		case linOpCAS:
			tag := fmt.Sprintf("->%v", op.casApplied)
			if op.isInfo {
				tag = "(info)"
			}
			parts = append(parts, fmt.Sprintf("%s:cas(%s->%s)%s@pos%d",
				op.paired.process, formatLinVal(op.casExpected, opts.UseVersion), formatLinVal(op.casNew, opts.UseVersion), tag, op.paired.startPos))
		}
	}

	if len(witness) == 1 && witness[0].opKind == linOpRead {
		op := witness[0]
		initDesc := "nil"
		if opts.InitialMode == "any" || opts.Initial == InitialAny {
			initDesc = "any"
		} else if opts.Initial != nil {
			initDesc = formatDisplayValue(opts.Initial)
		}
		return fmt.Sprintf("non-linearizable %s on key %q: process %s read %s (pos %d), which was never written (initial=%s)",
			model, key, op.paired.process, formatLinVal(op.readVal, opts.UseVersion), op.paired.startPos, initDesc)
	}

	return fmt.Sprintf("non-linearizable %s on key %q (minimal witness %d op(s): %s)",
		model, key, len(witness), strings.Join(parts, ", "))
}

func formatLinVal(v versionedVal, useVersion bool) string {
	s := formatDisplayValue(v.valRaw)
	if useVersion && v.hasVer {
		return s + "@" + strconv.FormatInt(v.ver, 10)
	}
	return s
}
