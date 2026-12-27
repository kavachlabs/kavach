package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// MaxCandidates bounds the number of variants generated from one incident.
const MaxCandidates = 64

const maxMutationDepth = 4

// vstep is one step of a variant under construction: an input and the reads
// served to whichever input runs in its slot. Gateway and config reads belong
// to the input they were recorded for and travel with it.
type vstep struct {
	input    journal.Record
	reads    []journal.Record
	incident bool
}

type candidate struct {
	mutation string
	steps    []vstep
}

type mutationOpts struct {
	signPreserving     bool
	vocab              map[string][]json.RawMessage
	vocabAddFields     map[string]json.RawMessage
	vocabFieldSiblings map[string][]string
}

const (
	KindField        = "field"         // one field or array element of the input changed, removed or added
	KindPair         = "pair"          // two fields or elements changed together
	KindMove         = "move"          // the input moved earlier
	KindDrop         = "drop"          // earlier inputs dropped
	KindDuplicate    = "duplicate"     // an earlier input delivered twice
	KindClock        = "clock"         // every clock read shifted
	KindGatewayFault = "gateway_fault" // transient driver/gateway error injected + redelivery

	// KindRegression marks a variant of an earlier input that resembles the
	// failing one, rather than of the failing input (RegressionVariants).
	KindRegression = "regression"
)

var kinds = []string{KindField, KindPair, KindMove, KindDrop, KindDuplicate, KindClock, KindGatewayFault}

var metadataKeys = map[string]bool{
	"email": true, "customer_email": true, "customer_name": true,
	"full_name": true, "first_name": true, "last_name": true,
	"phone": true, "phone_number": true, "ssn": true, "iban": true,
	"card_pan": true, "pan": true, "ip": true, "ip_address": true,
	"trace_id": true, "span_id": true, "request_id": true, "correlation_id": true,
	"user_agent": true, "api_key": true, "api_token": true, "jwt": true,
	"authorization": true, "password": true, "secret": true,
	"client_retry": true, "request_seq": true, "cost_center": true,
}

var metadataSuffixes = []string{
	"_email", "_phone", "_phone_number", "_ssn", "_iban", "_card_pan", "_pan",
	"_ip", "_ip_address", "_trace_id", "_span_id", "_request_id", "_correlation_id",
	"_user_agent", "_api_key", "_api_token", "_jwt", "_authorization",
	"_password", "_secret", "_client_retry", "_request_seq", "_cost_center",
}

// IsMetadataKey reports whether key (a field name or dot/index path) names a
// non-semantic PII, tracing, or telemetry metadata leaf rather than domain data.
func IsMetadataKey(key string) bool {
	if i := strings.LastIndexByte(key, '.'); i >= 0 {
		key = key[i+1:]
	}
	if i := strings.IndexByte(key, '['); i >= 0 {
		key = key[:i]
	}
	if key == "" {
		return false
	}
	norm := normalizeKeySegment(key)
	if metadataKeys[norm] {
		return true
	}
	if trimmed, ok := strings.CutPrefix(norm, "x_"); ok && metadataKeys[trimmed] {
		return true
	}
	for _, suf := range metadataSuffixes {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}
	return false
}

func normalizeKeySegment(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	runes := []rune(s)
	lastUnderscore := true
	for i, r := range runes {
		if r == '-' || r == ' ' || r == '_' {
			if !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
			continue
		}
		if unicode.IsUpper(r) && i > 0 && !lastUnderscore {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
		lastUnderscore = false
	}
	return strings.Trim(b.String(), "_")
}

// VariantOptions configure variant generation.
type VariantOptions struct {
	ExcludeKinds           []string
	IncludeAmbiguousCommit bool
	IncludeStaleReads      bool
	// Vocab optionally seeds field mutations with deterministically extracted
	// AST domain literals (field name/path -> JSON replacement values), closing
	// the closed-world blind spot on short recordings.
	Vocab map[string][]json.RawMessage
	// VocabAddFields optionally seeds absent optional JSON object fields
	// discovered statically (e.g. struct fields checked in handler branches).
	VocabAddFields map[string]json.RawMessage
	// VocabFieldSiblings maps present JSON field names to same-struct optional
	// fields so absent-field additions prioritize the matching handler schema.
	VocabFieldSiblings map[string][]string
}

// Variants derives perturbed versions of the incident recorded in j.
// It returns no variants when j recorded no failure.
func Variants(j *journal.Journal) ([]*journal.Journal, error) {
	return VariantsWithOptions(j, VariantOptions{})
}

// VariantsWithOptions is Variants configured by opts.
func VariantsWithOptions(j *journal.Journal, opts VariantOptions) ([]*journal.Journal, error) {
	snap, env, steps, err := variantSource(j)
	if err != nil {
		return nil, err
	}
	k := -1
	for i, st := range steps {
		if st.marker != nil {
			k = i
			break
		}
	}
	if k < 0 {
		return nil, nil
	}
	excluded := excludedKindSet(opts.ExcludeKinds)
	fopts := FaultVariantOptions{
		ExcludeKinds:           opts.ExcludeKinds,
		IncludeAmbiguousCommit: opts.IncludeAmbiguousCommit,
		IncludeStaleReads:      opts.IncludeStaleReads,
	}
	mopts := mutationOpts{
		vocab:              opts.Vocab,
		vocabAddFields:     opts.VocabAddFields,
		vocabFieldSiblings: opts.VocabFieldSiblings,
	}
	classes, activeKinds := candidatesFiltered(steps, k, mopts, excluded, fopts)
	if len(classes) == 0 {
		return nil, nil
	}
	failure := markerFailure(*steps[k].marker)
	out := interleave(j.Header.Meta, snap, env, [][][]candidate{classes}, failure, activeKinds, MaxCandidates)
	if len(out) < MaxCandidates {
		base := incidentBase(steps, k)
		extra, extraKinds := topUpCandidates(base, k, classes, excluded)
		for _, v := range interleave(j.Header.Meta, snap, env, [][][]candidate{extra}, failure, extraKinds, MaxCandidates-len(out)) {
			v.Header.Meta.Variant.ID = len(out) + 1
			out = append(out, v)
		}
	}
	return out, nil
}

// FeatureVariants derives variants of a journal's feature steps (SPEC.md §6.4).
func FeatureVariants(j *journal.Journal, features map[uint64]bool) ([]*journal.Journal, error) {
	snap, env, steps, err := variantSource(j)
	if err != nil {
		return nil, err
	}
	var each [][][]candidate
	for k, st := range steps {
		if features[st.input.Seq] {
			each = append(each, candidates(steps, k))
		}
	}
	return interleave(j.Header.Meta, snap, env, each, "", kinds, MaxCandidates), nil
}

func variantSource(j *journal.Journal) (snap, env *journal.Record, steps []*step, err error) {
	recs := j.Records
	if j.Header.Meta.Start == journal.StartSnapshot {
		if len(recs) == 0 || recs[0].Type != journal.TypeSnapshot {
			return nil, nil, nil, errors.New("kavach: snapshot journal has no snapshot record")
		}
		snap, recs = &recs[0], recs[1:]
	}
	env = genesisEnv(recs)
	steps, err = splitSteps(recs)
	return snap, env, steps, err
}

func candidates(steps []*step, k int) [][]candidate {
	return candidatesWith(steps, k, mutationOpts{})
}

func candidatesWith(steps []*step, k int, opts mutationOpts) [][]candidate {
	classes, _ := candidatesFiltered(steps, k, opts, nil, FaultVariantOptions{})
	return classes
}

func excludedKindSet(exclude []string) map[string]bool {
	if len(exclude) == 0 {
		return nil
	}
	out := make(map[string]bool, len(exclude))
	for _, k := range exclude {
		if norm := strings.ToLower(strings.TrimSpace(k)); norm != "" {
			out[norm] = true
		}
	}
	return out
}

func incidentBase(steps []*step, k int) []vstep {
	base := make([]vstep, k+1)
	for i, st := range steps[:k+1] {
		base[i] = vstep{input: st.input, reads: st.reads, incident: i == k}
	}
	return base
}

func candidatesFiltered(steps []*step, k int, opts mutationOpts, excluded map[string]bool, fopts FaultVariantOptions) ([][]candidate, []string) {
	base := incidentBase(steps, k)
	var classes [][]candidate
	var activeKinds []string
	addClass := func(kind string, cs []candidate) {
		if excluded[kind] {
			return
		}
		classes = append(classes, cs)
		activeKinds = append(activeKinds, kind)
	}
	addClass(KindField, fieldMutationsWith(base, k, opts))
	addClass(KindPair, pairMutationsWith(base, k, opts))
	addClass(KindMove, moves(base, k))
	addClass(KindDrop, drops(base, k))
	addClass(KindDuplicate, duplicates(base, k))
	addClass(KindClock, clockShifts(base, k))
	addClass(KindGatewayFault, gatewayFaultsWithOptions(base, steps, k, fopts))
	return classes, activeKinds
}

func interleaveSlices[T any](groups [][]T) []T {
	var out []T
	for i := 0; ; i++ {
		more := false
		for _, g := range groups {
			if i < len(g) {
				out = append(out, g[i])
				more = true
			}
		}
		if !more {
			return out
		}
	}
}

func interleave(meta journal.Meta, snap, env *journal.Record, targets [][][]candidate, failure string, classKinds []string, limit int) []*journal.Journal {
	var out []*journal.Journal
	for i := 0; len(out) < limit; i++ {
		added := false
		for _, classes := range targets {
			for ci, c := range classes {
				if i < len(c) && len(out) < limit {
					info := journal.Variant{ID: len(out) + 1, Mutation: c[i].mutation, Failure: failure, Kind: classKinds[ci]}
					out = append(out, buildVariant(meta, snap, env, c[i].steps, info))
					added = true
				}
			}
		}
		if !added {
			break
		}
	}
	return out
}

func markerFailure(m journal.Record) string {
	switch m.Kind {
	case journal.MarkerInvariant:
		return "invariant: " + m.Message
	case journal.MarkerCrash:
		return "crash" // SPEC.md §3.2: the whole failure string
	}
	return m.Kind + ": " + m.Message
}

func buildVariant(meta journal.Meta, snap, env *journal.Record, steps []vstep, info journal.Variant) *journal.Journal {
	var recs []journal.Record
	var seq uint64
	add := func(r journal.Record) {
		r.Seq = seq
		seq++
		recs = append(recs, r)
	}
	if snap != nil {
		add(*snap)
	}
	if env != nil {
		add(*env)
	}
	for _, st := range steps {
		if st.incident {
			info.Incident = seq
		}
		add(st.input)
		for _, r := range st.reads {
			add(r)
		}
	}
	meta.Producer = "kavach-go/" + kavach.Version
	meta.Variant = &info
	meta.Run, meta.Segment, meta.CutFrom = "", nil, nil
	return &journal.Journal{Header: journal.Header{Major: journal.Major, Minor: journal.Minor, Meta: meta}, Records: recs}
}

func cloneSteps(s []vstep) []vstep { return append([]vstep(nil), s...) }

func moves(base []vstep, k int) []candidate {
	var out []candidate
	for d := 1; d <= k; d++ {
		s := cloneSteps(base)
		to := k - d
		inc := s[k]
		copy(s[to+1:k+1], base[to:k])
		s[to] = inc
		for i := range s {
			s[i].reads = append(readsOf(base[i].reads, true), readsOf(s[i].reads, false)...)
		}
		n := "1 input"
		if d > 1 {
			n = fmt.Sprintf("%d inputs", d)
		}
		out = append(out, candidate{fmt.Sprintf("failing input (seq %d) moved %s earlier, before seq %d", base[k].input.Seq, n, base[to].input.Seq), s})
	}
	return out
}

func readsOf(rs []journal.Record, timeAndRand bool) []journal.Record {
	var out []journal.Record
	for _, r := range rs {
		if (r.Type == journal.TypeClock || r.Type == journal.TypeRand) == timeAndRand {
			out = append(out, r)
		}
	}
	return out
}

var commonOpVerbs = map[string]bool{
	"true": true, "false": true, "null": true,
	"get": true, "set": true, "put": true, "del": true, "delete": true,
	"post": true, "patch": true, "head": true, "options": true, "ping": true,
	"create": true, "update": true, "upsert": true, "insert": true, "select": true,
	"list": true, "read": true, "write": true, "transfer": true, "debit": true,
	"credit": true, "refund": true, "capture": true, "void": true, "cancel": true,
	"charge": true, "check": true, "verify": true, "auth": true, "authorize": true,
	"confirm": true, "complete": true, "fail": true, "retry": true, "ack": true,
	"nack": true, "publish": true, "consume": true, "emit": true, "send": true,
	"recv": true, "open": true, "close": true, "init": true, "start": true,
	"stop": true, "run": true, "exec": true, "eval": true, "bitpos": true,
	"bitcount": true, "setbit": true, "zadd": true, "zcard": true, "bzmpop": true,
	"incr": true, "decr": true, "add": true, "sub": true, "mul": true, "div": true,
	"none": true, "yes": true, "not": true, "err": true, "error": true,
	"info": true, "warn": true, "debug": true, "status": true, "pending": true,
	"active": true, "failed": true, "done": true, "success": true, "completed": true,
	"cancelled": true, "canceled": true,
}

func isSymbolicHandle(s string) bool {
	if len(s) < 3 || commonOpVerbs[strings.ToLower(s)] || isoCurrencies[s] {
		return false
	}
	if _, _, ok := parseRFC3339(s); ok {
		return false
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return false
	}
	return true
}

func extractHandles(data []byte) []string {
	seen := map[string]bool{}
	var out []string
	addToken := func(s string) {
		if isSymbolicHandle(s) && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if root, ok := parseJSONNode(data); ok {
		walkJSONStrings(root, addToken)
		return out
	}
	for _, tok := range splitPlainTokens(data) {
		addToken(tok)
	}
	return out
}

func collectSymbolicHandles(base []vstep, k int, root *jsonNode) (crossHandles, intraShared map[string]bool) {
	crossHandles = map[string]bool{}
	intraShared = map[string]bool{}
	counts := map[string]int{}
	walkJSONStrings(root, func(s string) {
		if isSymbolicHandle(s) {
			counts[s]++
		}
	})

	var cands []string
	for s, cnt := range counts {
		cands = append(cands, s)
		if cnt >= 2 {
			intraShared[s] = true
		}
	}
	if len(cands) > 0 && k > 0 {
		for i := 0; i < k; i++ {
			toks := collectStepTokens(base[i])
			for _, h := range cands {
				if toks[h] {
					crossHandles[h] = true
				}
			}
		}
	}
	return crossHandles, intraShared
}

func collectStepTokens(st vstep) map[string]bool {
	toks := map[string]bool{}
	addData := func(b []byte) {
		if len(b) == 0 {
			return
		}
		if root, ok := parseJSONNode(b); ok {
			walkJSONStrings(root, func(s string) {
				if len(s) >= 3 {
					toks[s] = true
				}
			})
			return
		}
		for _, tok := range splitPlainTokens(b) {
			if len(tok) >= 3 {
				toks[tok] = true
			}
		}
	}
	addData(st.input.Data)
	for _, r := range st.reads {
		addData(r.Data)
		addData(r.Request)
		addData(r.Response)
		addData(r.Value)
	}
	return toks
}

func splitPlainTokens(b []byte) []string {
	return strings.FieldsFunc(string(b), func(r rune) bool {
		switch r {
		case ':', ',', ';', '=', '"', '\'', '(', ')', '[', ']', '{', '}':
			return true
		}
		return unicode.IsSpace(r)
	})
}

func drops(base []vstep, k int) []candidate {
	handles := extractHandles(base[k].input.Data)
	var nonReferenced, referenced []candidate
	for i := k - 1; i >= 0; i-- {
		s := append(cloneSteps(base[:i]), base[i+1:]...)
		c := candidate{fmt.Sprintf("input seq %d dropped", base[i].input.Seq), s}
		if len(handles) > 0 && stepMentionsAny(base[i], handles) {
			referenced = append(referenced, c)
		} else {
			nonReferenced = append(nonReferenced, c)
		}
	}
	out := append(nonReferenced, referenced...)
	if k > 1 {
		out = append(out, candidate{fmt.Sprintf("all %d inputs before the failing one dropped", k), cloneSteps(base[k:])})
	}
	return out
}

func stepMentionsAny(st vstep, handles []string) bool {
	toks := collectStepTokens(st)
	for _, h := range handles {
		if toks[h] {
			return true
		}
	}
	return false
}

func maxClockInSteps(steps []vstep) (int64, bool) {
	var maxNanos int64
	has := false
	for _, st := range steps {
		for _, r := range st.reads {
			if r.Type == journal.TypeClock && (!has || r.UnixNanos > maxNanos) {
				maxNanos = r.UnixNanos
				has = true
			}
		}
	}
	return maxNanos, has
}

func clampClockReads(rs []journal.Record, minNanos int64, hasMin bool) []journal.Record {
	if !hasMin {
		return rs
	}
	cloned := append([]journal.Record(nil), rs...)
	for i := range cloned {
		if cloned[i].Type == journal.TypeClock && cloned[i].UnixNanos < minNanos {
			cloned[i].UnixNanos = minNanos
		}
	}
	return cloned
}

func duplicates(base []vstep, k int) []candidate {
	var immediate []candidate
	for i := k - 1; i >= 0; i-- {
		s := append(cloneSteps(base[:i+1]), base[i:]...)
		immediate = append(immediate, candidate{fmt.Sprintf("input seq %d delivered twice", base[i].input.Seq), s})
	}

	failing := make([]vstep, 0, len(base)+1)
	failing = append(failing, base[:k]...)
	first, second := base[k], base[k]
	first.incident, second.incident = false, true
	failing = append(failing, first, second)
	failingCand := candidate{fmt.Sprintf("failing input (seq %d) delivered twice", base[k].input.Seq), failing}

	maxPriorClock, hasPriorClock := maxClockInSteps(base[:k])
	var delayed []candidate
	for i := k - 2; i >= 0; i-- {
		s := make([]vstep, 0, len(base)+1)
		s = append(s, base[:k]...)
		dup := base[i]
		dup.incident = false
		dup.reads = clampClockReads(dup.reads, maxPriorClock, hasPriorClock)
		s = append(s, dup, base[k])
		delayed = append(delayed, candidate{fmt.Sprintf("input seq %d delivered twice (delayed before seq %d)", base[i].input.Seq, base[k].input.Seq), s})
	}

	if len(immediate) == 0 {
		return []candidate{failingCand}
	}
	out := []candidate{immediate[0], failingCand}
	return append(out, interleaveSlices([][]candidate{delayed, immediate[1:]})...)
}

type durationLabel struct {
	d     time.Duration
	label string
}

var (
	clockOffsets = []durationLabel{
		{90 * time.Minute, "+1h30m"},
		{36 * time.Hour, "+36h"},
		{-5*time.Hour - 30*time.Minute, "-5h30m"},
		{366 * 24 * time.Hour, "+366 days"},
	}
	relativeClockSkews = []durationLabel{
		{time.Millisecond, "+1ms"},
		{time.Second, "+1s"},
		{time.Minute, "+1m"},
		{time.Hour, "+1h"},
	}
	backwardNTPSkews = []durationLabel{
		{-500 * time.Millisecond, "-500ms"},
		{-5 * time.Second, "-5s"},
		{-5 * time.Minute, "-5m"},
		{-time.Hour, "-1h"},
	}
	intraStepBackwardSkews = []durationLabel{
		{500 * time.Millisecond, "-500ms"},
		{5 * time.Second, "-5s"},
	}
)

func hasClockReads(rs []journal.Record) bool {
	for _, r := range rs {
		if r.Type == journal.TypeClock {
			return true
		}
	}
	return false
}

func shiftReadsClockNanos(rs []journal.Record, deltaNanos int64) []journal.Record {
	reads := make([]journal.Record, len(rs))
	for j, r := range rs {
		if r.Type == journal.TypeClock {
			r.UnixNanos += deltaNanos
		}
		reads[j] = r
	}
	return reads
}

func shiftAllClocks(base []vstep, deltaNanos int64) []vstep {
	s := cloneSteps(base)
	for i := range s {
		s[i].reads = shiftReadsClockNanos(s[i].reads, deltaNanos)
	}
	return s
}

func shiftStepClocks(base []vstep, k int, deltaNanos int64) []vstep {
	s := cloneSteps(base)
	s[k].reads = shiftReadsClockNanos(s[k].reads, deltaNanos)
	return s
}

func referenceClockNanos(base []vstep, k int) (int64, bool) {
	for _, r := range base[k].reads {
		if r.Type == journal.TypeClock {
			return r.UnixNanos, true
		}
	}
	for i := k - 1; i >= 0; i-- {
		for j := len(base[i].reads) - 1; j >= 0; j-- {
			if base[i].reads[j].Type == journal.TypeClock {
				return base[i].reads[j].UnixNanos, true
			}
		}
	}
	return 0, false
}

func calendarBoundaryCandidates(base []vstep, k int) []candidate {
	refNanos, ok := referenceClockNanos(base, k)
	if !ok {
		return nil
	}
	refTime := time.Unix(0, refNanos).UTC()
	y, m, d := refTime.Date()
	boundaries := []struct {
		label string
		at    time.Time
	}{
		{"@day", time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)},
		{"@month", time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)},
		{"@year", time.Date(y+1, time.January, 1, 0, 0, 0, 0, time.UTC)},
		{"@hour", refTime.Truncate(time.Hour).Add(time.Hour)},
	}
	straddles := []durationLabel{{0, ""}, {-2 * time.Second, "-2s"}, {2 * time.Second, "+2s"}}
	var out []candidate
	for _, st := range straddles {
		for _, b := range boundaries {
			delta := b.at.Add(st.d).UnixNano() - refNanos
			out = append(out, candidate{
				mutation: "calendar boundary clock jump " + b.label + st.label,
				steps:    shiftAllClocks(base, delta),
			})
		}
	}
	return out
}

func clockShifts(base []vstep, k int) []candidate {
	if _, ok := maxClockInSteps(base); !ok {
		return nil // nothing to shift: a variant would be a copy of the incident
	}
	var out []candidate
	for _, off := range clockOffsets {
		out = append(out, candidate{"clock shifted by " + off.label, shiftAllClocks(base, int64(off.d))})
	}

	var subGroups [][]candidate
	if k > 0 && hasClockReads(base[k].reads) {
		var rel []candidate
		for _, skew := range relativeClockSkews {
			rel = append(rel, candidate{"failing step clock skewed by " + skew.label, shiftStepClocks(base, k, int64(skew.d))})
		}
		subGroups = append(subGroups, rel)
	}
	if hasClockReads(base[k].reads) {
		var ntp []candidate
		for _, skew := range backwardNTPSkews {
			ntp = append(ntp, candidate{"backward NTP clock step " + skew.label, shiftStepClocks(base, k, int64(skew.d))})
		}
		subGroups = append(subGroups, ntp)

		var clockIdxs []int
		for j, r := range base[k].reads {
			if r.Type == journal.TypeClock {
				clockIdxs = append(clockIdxs, j)
			}
		}
		if len(clockIdxs) >= 2 {
			t1 := base[k].reads[clockIdxs[0]].UnixNanos
			var intra []candidate
			for _, skew := range intraStepBackwardSkews {
				s := cloneSteps(base)
				reads := append([]journal.Record(nil), s[k].reads...)
				reads[clockIdxs[1]].UnixNanos = t1 - int64(skew.d)
				s[k].reads = reads
				intra = append(intra, candidate{"intra-step clock stepped backward " + skew.label, s})
			}
			subGroups = append(subGroups, intra)
		}
	}
	if cal := calendarBoundaryCandidates(base, k); len(cal) > 0 {
		subGroups = append(subGroups, cal)
	}

	return append(out, interleaveSlices(subGroups)...)
}
