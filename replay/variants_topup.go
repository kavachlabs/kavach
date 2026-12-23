package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

const (
	// maxPairLeaves bounds the inputs that get extra pair mutations. A larger
	// input has enough single-field ones.
	maxPairLeaves = 8
	longStringLen = 256
)

var eventTimeSkews = []durationLabel{
	{time.Minute, "+1m"},
	{time.Hour, "+1h"},
	{-5 * time.Minute, "-5m"},
	{-time.Hour, "-1h"},
}

// topUpCandidates derives further variants of the failing input, for the part
// of the budget that classes leaves unused: a short incident has little history
// to perturb and few fields to vary. None repeats the incident or another
// field or pair variant, since a copy would pass without testing anything.
func topUpCandidates(base []vstep, k int, classes [][]candidate, excluded map[string]bool) ([][]candidate, []string) {
	seen := map[string]bool{string(base[k].input.Data): true}
	if root, ok := parseRootObject(base[k].input.Data); ok {
		seen[string(root.encode())] = true
	}
	for _, c := range classes {
		for _, cand := range c {
			// Only variants that differ from the incident in nothing but the
			// failing input make a later variant with the same input a copy.
			if len(cand.steps) == len(base) && cand.steps[k].incident {
				seen[string(cand.steps[k].input.Data)] = true
			}
		}
	}

	var out [][]candidate
	var kinds []string
	add := func(kind string, gen func() []candidate) {
		if !excluded[kind] {
			out = append(out, gen())
			kinds = append(kinds, kind)
		}
	}
	add(KindField, func() []candidate { return buildFieldCandidates(base, k, boundaryMutations(base, k, seen)) })
	add(KindPair, func() []candidate { return buildFieldCandidates(base, k, morePairs(base, k, seen)) })
	add(KindClock, func() []candidate { return eventTimeShifts(base, k, seen) })
	return out, kinds
}

// mutableLeaf is a value of the failing input that boundary values may replace.
type mutableLeaf struct {
	segs   []pathSeg
	label  string // as it appears in a mutation description
	path   string
	val    json.RawMessage
	handle bool // names something an earlier input also names
	elem   bool // an element of an array of primitives
}

// mutableLeaves returns the values of root in order, skipping metadata and
// strings that occur twice in root, where changing one would break the link.
// Containers follow their contents.
func mutableLeaves(base []vstep, k int, root *jsonNode) []mutableLeaf {
	cross, shared := collectSymbolicHandles(base, k, root)
	var out []mutableLeaf
	var walk func(n *jsonNode, segs []pathSeg, path string, depth int)
	walk = func(n *jsonNode, segs []pathSeg, path string, depth int) {
		if depth > 0 && !containerHasSemanticLeaf(n, path, depth) {
			return
		}
		add := func(n *jsonNode, segs []pathSeg, label string, elem bool) {
			raw := json.RawMessage(n.encode())
			s, isStr := jsonStringValue(raw)
			if isStr && shared[s] {
				return
			}
			out = append(out, mutableLeaf{segs: segs, label: label, path: path, val: raw, handle: isStr && cross[s], elem: elem})
		}
		children := (n.kind == nodeObject && len(n.fields) > 0) || isContainerArray(n)
		switch {
		case children && depth >= maxMutationDepth:
			return
		case n.kind == nodeObject:
			for _, f := range n.fields {
				walk(f.val, appendSeg(segs, pathSeg{key: f.key}), joinFieldPath(path, f.key), depth+1)
			}
		case isContainerArray(n):
			for i, e := range n.elems {
				walk(e, appendSeg(segs, pathSeg{isIndex: true, index: i}), fmt.Sprintf("%s[%d]", path, i), depth+1)
			}
		case n.kind == nodeArray:
			for i, e := range n.elems {
				add(e, appendSeg(segs, pathSeg{isIndex: true, index: i}), fmt.Sprintf("%q[%d]", path, i), true)
			}
		}
		if depth > 0 {
			add(n, segs, strconv.Quote(path), false)
		}
	}
	walk(root, nil, "", 0)
	return out
}

// boundaryValues returns the edge values and other types to try in place of v.
func boundaryValues(v json.RawMessage, handle bool) []json.RawMessage {
	raw := func(ss ...string) []json.RawMessage {
		out := make([]json.RawMessage, len(ss))
		for i, s := range ss {
			out[i] = json.RawMessage(s)
		}
		return out
	}
	if len(v) == 0 {
		return nil
	}
	switch v[0] {
	case '{':
		return raw("null", "{}")
	case '[':
		return raw("null", "[]")
	case 'n':
		return raw(`""`, "0", "false")
	case 't', 'f':
		return raw("null", strconv.Quote(string(v)), "0")
	case '"':
		s, ok := jsonStringValue(v)
		if !ok || isUUID(s) || isoCurrencies[s] {
			return nil // only ever replaced by recorded values
		}
		out := raw("null", `""`)
		if _, _, isTime := parseRFC3339(s); isTime || handle {
			return out
		}
		swapped := strings.ToUpper(s)
		if swapped == s {
			swapped = strings.ToLower(s)
		}
		number := "0"
		if json.Valid([]byte(s)) && strings.ContainsRune("-0123456789", rune(s[0])) {
			number = s
		}
		return append(out,
			marshalJSONNoEscape(swapped),
			json.RawMessage(number),
			marshalJSONNoEscape(s+" "),
			marshalJSONNoEscape(strings.Repeat("x", longStringLen)))
	}
	out := raw("null", "-1", strconv.Quote(string(v)))
	if _, err := strconv.ParseInt(string(v), 10, 64); err == nil {
		return append(out, raw(strconv.Itoa(math.MaxInt32), strconv.Itoa(math.MaxInt64))...)
	}
	if neg, ok := strings.CutPrefix(string(v), "-"); ok {
		return append(out, json.RawMessage(neg))
	}
	return append(out, json.RawMessage("-"+string(v)))
}

func boundaryMutations(base []vstep, k int, seen map[string]bool) []fieldMutation {
	root, ok := parseRootObject(base[k].input.Data)
	if !ok {
		return nil
	}
	var perLeaf [][]fieldMutation
	for _, l := range mutableLeaves(base, k, root) {
		var ms []fieldMutation
		for _, v := range boundaryValues(l.val, l.handle) {
			data := setAtPath(root, l.segs, rawNode(v)).encode()
			if !seen[string(data)] {
				seen[string(data)] = true
				ms = append(ms, fieldMutation{desc: fmt.Sprintf("%s %s → %s", l.label, l.val, v), data: data})
			}
		}
		perLeaf = append(perLeaf, ms)
	}
	return interleaveSlices(perLeaf)
}

// morePairs combines the first replacements of every two fields of a small
// input, beyond the one or two combinations pairMutationsWith makes.
func morePairs(base []vstep, k int, seen map[string]bool) []fieldMutation {
	root, ok := parseRootObject(base[k].input.Data)
	if !ok {
		return nil
	}
	recorded, _, _ := seenFields(base, k)
	type target struct {
		mutableLeaf
		reps []json.RawMessage
	}
	var ts []target
	for _, l := range mutableLeaves(base, k, root) {
		if l.elem || l.val[0] == '{' || (l.val[0] == '[' && isContainerRaw(l.val)) {
			continue
		}
		near := fieldReplacementsWith(l.val, recorded[l.path], l.handle, mutationOpts{})
		edge := boundaryValues(l.val, l.handle)
		reps := append(near[:min(len(near), 3):min(len(near), 3)], edge[:min(len(edge), 2)]...)
		if len(reps) > 0 {
			ts = append(ts, target{l, reps})
		}
	}
	if len(ts) > maxPairLeaves {
		return nil
	}
	var perPair [][]fieldMutation
	for j := len(ts) - 1; j >= 1; j-- {
		for i := j - 1; i >= 0; i-- {
			a, b := ts[i], ts[j]
			var ms []fieldMutation
			for _, va := range a.reps {
				for _, vb := range b.reps {
					data := setAtPath(setAtPath(root, a.segs, rawNode(va)), b.segs, rawNode(vb)).encode()
					if !seen[string(data)] {
						seen[string(data)] = true
						ms = append(ms, fieldMutation{desc: fmt.Sprintf("%s %s → %s, %s %s → %s", a.label, a.val, va, b.label, b.val, vb), data: data})
					}
				}
			}
			perPair = append(perPair, ms)
		}
	}
	return interleaveSlices(perPair)
}

func isContainerRaw(v json.RawMessage) bool {
	n, ok := parseJSONNode(v)
	return ok && isContainerArray(n)
}

// eventTimeShifts moves the timestamps the inputs carry: all of them with the
// recorded clock, then the failing input's alone. Clock reads by themselves
// give nothing to vary when a service takes the time from its events, or reads
// it other than through the SDK. Without such timestamps there are none.
func eventTimeShifts(base []vstep, k int, seen map[string]bool) []candidate {
	opts := jsonRebaseOptions{decodeBatchValues: true}
	var all, failing []candidate
	for _, off := range clockOffsets {
		s := shiftAllClocks(base, int64(off.d))
		changed := false
		for i := range s {
			data, ok := rebaseJSONBytes(s[i].input.Data, off.d, opts)
			changed = changed || (ok && !bytes.Equal(data, s[i].input.Data))
			s[i].input.Data = data
			for r := range s[i].reads {
				if rec := &s[i].reads[r]; rec.Type == journal.TypeGateway {
					rec.Request, _ = rebaseJSONBytes(rec.Request, off.d, jsonRebaseOptions{rebaseArgArrays: true})
					rec.Response, _ = rebaseJSONBytes(rec.Response, off.d, jsonRebaseOptions{rebaseTypedTimes: true})
				}
			}
		}
		if changed {
			all = append(all, candidate{"clock and event times shifted by " + off.label, s})
		}
	}
	for _, skew := range eventTimeSkews {
		data, ok := rebaseJSONBytes(base[k].input.Data, skew.d, opts)
		if !ok || seen[string(data)] {
			continue
		}
		seen[string(data)] = true
		s := cloneSteps(base)
		s[k].input.Data = data
		failing = append(failing, candidate{fmt.Sprintf("failing input (seq %d): event time skewed by %s", base[k].input.Seq, skew.label), s})
	}
	return interleaveSlices([][]candidate{all, failing})
}
