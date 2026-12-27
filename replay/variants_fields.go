package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

func fieldMutationsWith(base []vstep, k int, opts mutationOpts) []candidate {
	root, ok := parseRootObject(base[k].input.Data)
	if !ok {
		return nil
	}
	seen, recent, childOrder := seenFields(base, k)
	crossHandles, intraShared := collectSymbolicHandles(base, k, root)

	var semanticPerKey, metaPerKey [][]fieldMutation

	emitLeafMutations := func(rawVal json.RawMessage, segs, parentSegs []pathSeg, fieldKey string, parentLen int, path string, skipNear, alwaysAppend bool) bool {
		if IsMetadataKey(path) {
			var mms []fieldMutation
			for _, v := range seenReplacementsOnly(rawVal, seen[path]) {
				mms = append(mms, fieldMutation{
					desc: fmt.Sprintf("%q %s → %s", path, rawVal, v),
					data: setAtPath(root, segs, rawNode(v)).encode(),
				})
			}
			if len(mms) > 0 {
				metaPerKey = append(metaPerKey, mms)
			}
			return false
		}
		var ms []fieldMutation
		for _, v := range fieldReplacementsForPath(path, rawVal, seen[path], skipNear, opts) {
			ms = append(ms, fieldMutation{
				desc: fmt.Sprintf("%q %s → %s", path, rawVal, v),
				data: setAtPath(root, segs, rawNode(v)).encode(),
			})
		}
		if parentLen > 1 {
			ms = append(ms, fieldMutation{
				desc: fmt.Sprintf("%q removed", path),
				data: removeAtPath(root, parentSegs, fieldKey).encode(),
			})
		}
		if alwaysAppend || len(ms) > 0 {
			semanticPerKey = append(semanticPerKey, ms)
		}
		return true
	}

	addPrimitiveArray := func(n *jsonNode, segs, parentSegs []pathSeg, fieldKey string, parentLen int, path string) {
		if !emitLeafMutations(n.encode(), segs, parentSegs, fieldKey, parentLen, path, false, true) || len(n.elems) == 0 {
			return
		}
		elems := make([]json.RawMessage, len(n.elems))
		for ei, e := range n.elems {
			elems[ei] = e.encode()
		}
		var crossPerElem [][]fieldMutation
		for ei, e := range elems {
			s, isStr := jsonStringValue(e)
			if isStr && intraShared[s] {
				continue
			}
			setElem := func(v json.RawMessage) fieldMutation {
				es := append([]json.RawMessage(nil), elems...)
				es[ei] = v
				return fieldMutation{
					desc: fmt.Sprintf("%q[%d] %s → %s", path, ei, e, v),
					data: setAtPath(root, segs, rawNode(encodeArray(es))).encode(),
				}
			}
			same, cross, near := elemReplacementsWith(elems, ei, seen[path], recent[path], isStr && crossHandles[s], opts)
			var ems []fieldMutation
			for _, v := range append(same, near...) {
				ems = append(ems, setElem(v))
			}
			if len(ems) > 0 {
				semanticPerKey = append(semanticPerKey, ems)
			}
			var cms []fieldMutation
			for _, v := range cross {
				cms = append(cms, setElem(v))
			}
			if len(cms) > 0 {
				crossPerElem = append(crossPerElem, cms)
			}
		}
		if cms := interleaveSlices(crossPerElem); len(cms) > 0 {
			semanticPerKey = append(semanticPerKey, cms)
		}
	}

	var walk func(n *jsonNode, segs, parentSegs []pathSeg, fieldKey string, parentLen int, path string, depth int)
	walk = func(n *jsonNode, segs, parentSegs []pathSeg, fieldKey string, parentLen int, path string, depth int) {
		switch {
		case n.kind == nodeObject && len(n.fields) > 0:
			if depth >= maxMutationDepth {
				return
			}
			present := map[string]bool{}
			for _, f := range n.fields {
				present[f.key] = true
				walk(f.val, appendSeg(segs, pathSeg{key: f.key}), segs, f.key, len(n.fields), joinFieldPath(path, f.key), depth+1)
			}
			added := 0
			for _, key := range childOrder[path] {
				if present[key] || added == 2 {
					continue
				}
				fullPath := joinFieldPath(path, key)
				if IsMetadataKey(fullPath) {
					continue
				}
				added++
				v := seen[fullPath][0]
				semanticPerKey = append(semanticPerKey, []fieldMutation{{
					desc: fmt.Sprintf("%q: %s added", fullPath, v),
					data: addFieldAtPath(root, segs, key, rawNode(v)).encode(),
				}})
			}
			// Also seed absent optional fields discovered statically from AST (depth 0 root object).
			// Prioritize same-struct optional siblings of fields already present in this object.
			if depth == 0 && len(opts.vocabAddFields) > 0 && added < 2 {
				var candKeys []string
				seenCand := map[string]bool{}
				if len(opts.vocabFieldSiblings) > 0 {
					for _, f := range n.fields {
						for _, sib := range opts.vocabFieldSiblings[normalizeKeySegment(f.key)] {
							if !present[sib] && !seenCand[sib] {
								if _, ok := opts.vocabAddFields[sib]; ok {
									seenCand[sib] = true
									candKeys = append(candKeys, sib)
								}
							}
						}
					}
				}
				for _, key := range sortedRawMapKeys(opts.vocabAddFields) {
					if !present[key] && !seenCand[key] {
						seenCand[key] = true
						candKeys = append(candKeys, key)
					}
				}
				for _, key := range candKeys {
					if added >= 2 {
						break
					}
					fullPath := joinFieldPath(path, key)
					if IsMetadataKey(fullPath) {
						continue
					}
					v := opts.vocabAddFields[key]
					if len(v) == 0 {
						continue
					}
					added++
					semanticPerKey = append(semanticPerKey, []fieldMutation{{
						desc: fmt.Sprintf("%q: %s added (ast)", fullPath, v),
						data: addFieldAtPath(root, segs, key, rawNode(v)).encode(),
					}})
				}
			}
			if depth > 0 && parentLen > 1 && containerHasSemanticLeaf(n, path, depth) {
				semanticPerKey = append(semanticPerKey, []fieldMutation{{
					desc: fmt.Sprintf("%q removed", path),
					data: removeAtPath(root, parentSegs, fieldKey).encode(),
				}})
			}
		case n.kind == nodeArray && isContainerArray(n):
			if depth >= maxMutationDepth {
				return
			}
			for ei, e := range n.elems {
				walk(e, appendSeg(segs, pathSeg{isIndex: true, index: ei}), segs, "", 0, fmt.Sprintf("%s[%d]", path, ei), depth+1)
			}
			if depth > 0 && parentLen > 1 && containerHasSemanticLeaf(n, path, depth) {
				semanticPerKey = append(semanticPerKey, []fieldMutation{{
					desc: fmt.Sprintf("%q removed", path),
					data: removeAtPath(root, parentSegs, fieldKey).encode(),
				}})
			}
		case n.kind == nodeArray:
			addPrimitiveArray(n, segs, parentSegs, fieldKey, parentLen, path)
		default:
			rawVal := n.encode()
			if IsMetadataKey(path) {
				emitLeafMutations(rawVal, segs, parentSegs, fieldKey, parentLen, path, false, false)
				return
			}
			s, isStr := jsonStringValue(rawVal)
			if isStr && intraShared[s] {
				return
			}
			emitLeafMutations(rawVal, segs, parentSegs, fieldKey, parentLen, path, isStr && crossHandles[s], false)
		}
	}

	walk(root, nil, nil, "", 0, "", 0)

	if sem := interleaveSlices(semanticPerKey); len(sem) > 0 {
		return buildFieldCandidates(base, k, sem)
	}
	return buildFieldCandidates(base, k, interleaveSlices(metaPerKey))
}

func pairMutationsWith(base []vstep, k int, opts mutationOpts) []candidate {
	root, ok := parseRootObject(base[k].input.Data)
	if !ok {
		return nil
	}
	seen, recent, _ := seenFields(base, k)
	crossHandles, intraShared := collectSymbolicHandles(base, k, root)

	type leafTarget struct {
		segs []pathSeg
		path string
		val  json.RawMessage
		reps []json.RawMessage
	}
	type primArrayTarget struct {
		segs  []pathSeg
		path  string
		elems []json.RawMessage
	}

	var leafList []leafTarget
	var arrays []primArrayTarget

	var collect func(n *jsonNode, segs []pathSeg, path string, depth int)
	collect = func(n *jsonNode, segs []pathSeg, path string, depth int) {
		switch {
		case n.kind == nodeObject && len(n.fields) > 0:
			if depth >= maxMutationDepth {
				return
			}
			for _, f := range n.fields {
				collect(f.val, appendSeg(segs, pathSeg{key: f.key}), joinFieldPath(path, f.key), depth+1)
			}
		case n.kind == nodeArray && isContainerArray(n):
			if depth >= maxMutationDepth {
				return
			}
			for ei, e := range n.elems {
				collect(e, appendSeg(segs, pathSeg{isIndex: true, index: ei}), fmt.Sprintf("%s[%d]", path, ei), depth+1)
			}
		case n.kind == nodeArray:
			if IsMetadataKey(path) {
				return
			}
			rawVal := n.encode()
			leafList = append(leafList, leafTarget{segs: segs, path: path, val: rawVal, reps: fieldReplacementsWith(rawVal, seen[path], false, opts)})
			if len(n.elems) >= 2 {
				elems := make([]json.RawMessage, len(n.elems))
				for ei, e := range n.elems {
					elems[ei] = e.encode()
				}
				arrays = append(arrays, primArrayTarget{segs: segs, path: path, elems: elems})
			}
		default:
			if IsMetadataKey(path) {
				return
			}
			rawVal := n.encode()
			s, isStr := jsonStringValue(rawVal)
			if isStr && intraShared[s] {
				return
			}
			leafList = append(leafList, leafTarget{segs: segs, path: path, val: rawVal, reps: fieldReplacementsForPath(path, rawVal, seen[path], isStr && crossHandles[s], opts)})
		}
	}
	collect(root, nil, "", 0)

	var ms []fieldMutation
	for fj := len(leafList) - 1; fj >= 1; fj-- {
		for fi := fj - 1; fi >= 0; fi-- {
			vi, vj := leafList[fi].reps, leafList[fj].reps
			if len(vi) == 0 || len(vj) == 0 {
				continue
			}
			addPair := func(a, b json.RawMessage) {
				mutRoot := setAtPath(setAtPath(root, leafList[fi].segs, rawNode(a)), leafList[fj].segs, rawNode(b))
				ms = append(ms, fieldMutation{
					desc: fmt.Sprintf("%q %s → %s, %q %s → %s", leafList[fi].path, leafList[fi].val, a, leafList[fj].path, leafList[fj].val, b),
					data: mutRoot.encode(),
				})
			}
			addPair(vi[0], vj[0])
			if len(vi) > 1 {
				addPair(vi[1], vj[0])
			}
		}
	}

	for _, arr := range arrays {
		elems := arr.elems
		evals := make([][]json.RawMessage, len(elems))
		for ei := range elems {
			s, isStr := jsonStringValue(elems[ei])
			if isStr && intraShared[s] {
				continue
			}
			same, cross, near := elemReplacementsWith(elems, ei, seen[arr.path], recent[arr.path], isStr && crossHandles[s], opts)
			evals[ei] = append(append(same, cross...), near...)
		}
		for _, minIdx := range []int{1, 0} {
			for ej := len(elems) - 1; ej >= 1; ej-- {
				for ei := ej - 1; ei >= 0; ei-- {
					if (ei == 0) != (minIdx == 0) {
						continue
					}
					vi, vj := evals[ei], evals[ej]
					if len(vi) == 0 || len(vj) == 0 {
						continue
					}
					addElemPair := func(a, b json.RawMessage) {
						es := append([]json.RawMessage(nil), elems...)
						es[ei], es[ej] = a, b
						ms = append(ms, fieldMutation{
							desc: fmt.Sprintf("%q[%d] %s → %s, %q[%d] %s → %s", arr.path, ei, elems[ei], a, arr.path, ej, elems[ej], b),
							data: setAtPath(root, arr.segs, rawNode(encodeArray(es))).encode(),
						})
					}
					addElemPair(vi[0], vj[0])
					if len(vi) > 1 {
						addElemPair(vi[1], vj[0])
					}
					if len(vj) > 1 {
						addElemPair(vi[0], vj[1])
					}
				}
			}
		}
	}
	return buildFieldCandidates(base, k, ms)
}

func seenFields(base []vstep, k int) (seen, recent map[string][]json.RawMessage, childOrder map[string][]string) {
	seen = map[string][]json.RawMessage{}
	recent = map[string][]json.RawMessage{}
	childOrder = map[string][]string{}
	seenChild := map[string]map[string]bool{}

	var walkSeen func(n *jsonNode, parentPath string, depth int, onLeaf func(parent, key, path string, raw json.RawMessage))
	walkSeen = func(n *jsonNode, parentPath string, depth int, onLeaf func(parent, key, path string, raw json.RawMessage)) {
		if depth >= maxMutationDepth {
			return
		}
		switch n.kind {
		case nodeObject:
			for _, f := range n.fields {
				p := joinFieldPath(parentPath, f.key)
				onLeaf(parentPath, f.key, p, f.val.encode())
				if depth+1 < maxMutationDepth && ((f.val.kind == nodeObject && len(f.val.fields) > 0) || (f.val.kind == nodeArray && isContainerArray(f.val))) {
					walkSeen(f.val, p, depth+1, onLeaf)
				}
			}
		case nodeArray:
			for ei, e := range n.elems {
				ep := fmt.Sprintf("%s[%d]", parentPath, ei)
				if depth+1 < maxMutationDepth && ((e.kind == nodeObject && len(e.fields) > 0) || (e.kind == nodeArray && isContainerArray(e))) {
					walkSeen(e, ep, depth+1, onLeaf)
				} else {
					onLeaf("", "", ep, e.encode())
				}
			}
		}
	}

	for i, st := range base {
		if i == k {
			continue
		}
		root, ok := parseRootObject(st.input.Data)
		if !ok {
			continue
		}
		walkSeen(root, "", 0, func(parent, key, path string, raw json.RawMessage) {
			if key != "" {
				if seenChild[parent] == nil {
					seenChild[parent] = map[string]bool{}
				}
				if !seenChild[parent][key] {
					seenChild[parent][key] = true
					childOrder[parent] = append(childOrder[parent], key)
				}
			}
			if !containsRaw(seen[path], raw) {
				seen[path] = append(seen[path], raw)
			}
		})
	}
	for i := k - 1; i >= 0; i-- {
		root, ok := parseRootObject(base[i].input.Data)
		if !ok {
			continue
		}
		walkSeen(root, "", 0, func(_, _, path string, raw json.RawMessage) {
			if !containsRaw(recent[path], raw) {
				recent[path] = append(recent[path], raw)
			}
		})
	}
	return seen, recent, childOrder
}

func seenReplacementsOnly(val json.RawMessage, others []json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	for _, o := range others {
		if !bytes.Equal(o, val) && !containsRaw(out, o) {
			out = append(out, o)
			if len(out) == 3 {
				break
			}
		}
	}
	return out
}

func fieldReplacementsWith(val json.RawMessage, others []json.RawMessage, skipStringNearby bool, opts mutationOpts) []json.RawMessage {
	return fieldReplacementsForPath("", val, others, skipStringNearby, opts)
}

func fieldReplacementsForPath(path string, val json.RawMessage, others []json.RawMessage, skipStringNearby bool, opts mutationOpts) []json.RawMessage {
	out := seenReplacementsOnly(val, others)
	if len(opts.vocab) > 0 && path != "" {
		added := 0
		for _, v := range lookupVocabForPath(path, opts.vocab) {
			if !sameJSONType(v, val) {
				continue
			}
			if !bytes.Equal(v, val) && !containsRaw(out, v) {
				out = append(out, v)
				added++
				if added >= 4 {
					break
				}
			}
		}
	}
	for _, v := range nearbyWith(val, skipStringNearby, opts) {
		if !bytes.Equal(v, val) && !containsRaw(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func lookupVocabForPath(path string, vocab map[string][]json.RawMessage) []json.RawMessage {
	if vs, ok := vocab[path]; ok && len(vs) > 0 {
		return vs
	}
	leaf := path
	if i := strings.LastIndexByte(leaf, '.'); i >= 0 {
		leaf = leaf[i+1:]
	}
	if i := strings.IndexByte(leaf, '['); i >= 0 {
		leaf = leaf[:i]
	}
	if vs, ok := vocab[leaf]; ok && len(vs) > 0 {
		return vs
	}
	norm := normalizeKeySegment(leaf)
	if vs, ok := vocab[norm]; ok && len(vs) > 0 {
		return vs
	}
	return nil
}

func sameJSONType(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if a[0] == '"' || b[0] == '"' {
		return a[0] == '"' && b[0] == '"'
	}
	if (a[0] == 't' || a[0] == 'f') || (b[0] == 't' || b[0] == 'f') {
		return (a[0] == 't' || a[0] == 'f') && (b[0] == 't' || b[0] == 'f')
	}
	return (a[0] >= '0' && a[0] <= '9' || a[0] == '-') && (b[0] >= '0' && b[0] <= '9' || b[0] == '-')
}

func sortedRawMapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// deterministic insertion order without importing sort (simple insertion sort for small maps)
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func elemReplacementsWith(elems []json.RawMessage, ei int, others, recent []json.RawMessage, skipStringNearby bool, opts mutationOpts) (same, cross, near []json.RawMessage) {
	e := elems[ei]
	for _, o := range others {
		if oes, ok := arrayElements(o); ok && ei < len(oes) && !bytes.Equal(oes[ei], e) && !containsRaw(same, oes[ei]) {
			same = append(same, oes[ei])
			if len(same) == 3 {
				break
			}
		}
	}
	for _, o := range recent {
		oes, ok := arrayElements(o)
		if !ok {
			continue
		}
		shifted := false
		for ej, oe := range oes {
			if ej != ei && (ei == 0) == (ej == 0) && bytes.Equal(oe, e) {
				shifted = true
				break
			}
		}
		if !shifted {
			continue
		}
		for ej, oe := range oes {
			if (ei == 0) != (ej == 0) || bytes.Equal(oe, e) || containsRaw(same, oe) || containsRaw(cross, oe) {
				continue
			}
			cross = append(cross, oe)
			if len(cross) == 3 {
				break
			}
		}
		if len(cross) == 3 {
			break
		}
	}
	for _, v := range nearbyWith(e, skipStringNearby, opts) {
		if !bytes.Equal(v, e) && !containsRaw(same, v) && !containsRaw(cross, v) {
			near = append(near, v)
		}
	}
	return same, cross, near
}

func buildFieldCandidates(base []vstep, k int, ms []fieldMutation) []candidate {
	var out []candidate
	for _, m := range ms {
		s := cloneSteps(base)
		s[k].input.Data = m.data
		out = append(out, candidate{fmt.Sprintf("failing input (seq %d): %s", base[k].input.Seq, m.desc), s})
	}
	return out
}

var isoCurrencies = map[string]bool{
	"USD": true, "EUR": true, "GBP": true, "JPY": true, "BHD": true,
	"CLF": true, "CHF": true, "CAD": true, "AUD": true, "INR": true,
	"SGD": true, "CNY": true, "HKD": true, "KWD": true, "OMR": true,
	"JOD": true, "TND": true, "NZD": true, "SEK": true, "NOK": true,
	"DKK": true, "KRW": true, "BRL": true, "MXN": true, "ZAR": true,
	"PLN": true, "AED": true, "SAR": true, "THB": true, "IDR": true,
	"MYR": true, "PHP": true, "VND": true, "TWD": true, "ILS": true,
	"CZK": true, "HUF": true, "CLP": true, "COP": true, "ARS": true,
	"EGP": true, "NGN": true, "KES": true, "PKR": true, "BDT": true,
	"LKR": true, "QAR": true, "ISK": true, "RON": true, "BGN": true,
	"HRK": true, "RSD": true, "UAH": true,
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseRFC3339(s string) (t time.Time, hasSubSec bool, ok bool) {
	if len(s) < 20 || !strings.ContainsAny(s, "Tt") {
		return time.Time{}, false, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false, false
	}
	tIdx := strings.IndexAny(s, "Tt")
	return parsed, strings.ContainsRune(s[tIdx:], '.'), true
}

var timestampShifts = []time.Duration{
	time.Millisecond,
	-time.Millisecond,
	time.Second,
	-time.Second,
}

func nearbyWith(v json.RawMessage, skipStringNearby bool, opts mutationOpts) []json.RawMessage {
	switch {
	case len(v) == 0:
		return nil
	case v[0] == '"':
		s, ok := jsonStringValue(v)
		if !ok {
			return nil
		}
		if ts, hasSubSec, ok := parseRFC3339(s); ok {
			var out []json.RawMessage
			seen := map[string]bool{s: true}
			for _, d := range timestampShifts {
				shifted := ts.Add(d)
				layout := time.RFC3339
				if hasSubSec || shifted.Nanosecond() != 0 || d == time.Millisecond || d == -time.Millisecond {
					layout = time.RFC3339Nano
				}
				if formatted := shifted.Format(layout); !seen[formatted] {
					seen[formatted] = true
					out = append(out, marshalJSONNoEscape(formatted))
				}
			}
			return out
		}
		if skipStringNearby || isUUID(s) || isoCurrencies[s] {
			return nil
		}
		return []json.RawMessage{marshalJSONNoEscape(s + "-1")}
	case string(v) == "true":
		return []json.RawMessage{json.RawMessage("false")}
	case string(v) == "false":
		return []json.RawMessage{json.RawMessage("true")}
	}
	if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
		var cand []int64
		if opts.signPreserving && n > 0 {
			if n < math.MaxInt64 {
				cand = append(cand, n+1)
			}
			if n > 1 {
				cand = append(cand, n-1)
			}
			cand = append(cand, 1)
			if n <= math.MaxInt64/2 {
				cand = append(cand, n*2)
			}
		} else {
			if n < math.MaxInt64 {
				cand = append(cand, n+1)
			}
			if n != 0 && n != math.MinInt64 {
				cand = append(cand, -n)
			}
			if n > math.MinInt64 {
				cand = append(cand, n-1)
			}
			cand = append(cand, 0, 1)
			if n <= math.MaxInt64/2 && n >= math.MinInt64/2 {
				cand = append(cand, n*2)
			}
		}
		seen := map[int64]bool{n: true}
		var out []json.RawMessage
		for _, c := range cand {
			if !seen[c] {
				seen[c] = true
				out = append(out, json.RawMessage(strconv.FormatInt(c, 10)))
			}
		}
		return out
	}
	if f, err := strconv.ParseFloat(string(v), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		type fc struct {
			val   float64
			delta bool
		}
		var cand []fc
		if opts.signPreserving && f > 0 {
			cand = []fc{{f * 2, false}, {f + 0.01, true}}
			if f-0.01 > 0 {
				cand = append(cand, fc{f - 0.01, true})
			}
		} else {
			cand = []fc{{f * 2, false}, {f + 0.01, true}, {f - 0.01, true}, {0, false}}
		}
		seenF := map[float64]bool{f: true}
		seenS := map[string]bool{string(v): true}
		var out []json.RawMessage
		for _, c := range cand {
			if math.IsNaN(c.val) || math.IsInf(c.val, 0) || seenF[c.val] {
				continue
			}
			prec := -1
			if c.delta && math.Abs(c.val) < 1e9 {
				prec = 12
			}
			if s := strconv.FormatFloat(c.val, 'g', prec, 64); !seenS[s] {
				seenF[c.val] = true
				seenS[s] = true
				out = append(out, json.RawMessage(s))
			}
		}
		return out
	}
	return nil
}
