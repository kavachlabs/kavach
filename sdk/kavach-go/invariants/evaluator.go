package invariants

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// RuleStat statuses reported by Evaluator.Stats (matching replay.InvariantStat).
const (
	StatusHolds        = "holds"
	StatusVacuous      = "vacuous"
	StatusViolated     = "violated"
	StatusNotExercised = "not_exercised"
)

// Output is a sink emission evaluated by declarative and code invariants.
type Output struct {
	Sink string `json:"sink"`
	Key  string `json:"key,omitempty"`
	Data []byte `json:"data"`
}

// InputSnapshot describes the inbound event/request for a step.
type InputSnapshot struct {
	Source   string `json:"source"`
	Position string `json:"position,omitempty"`
	Data     []byte `json:"data"`
}

// StepSnapshot holds the outputs, optional input/clock context, and outcome of a completed step.
type StepSnapshot struct {
	Seq             uint64
	Attempt         int
	Input           *InputSnapshot
	Outputs         []Output
	BaselineOutputs []Output
	Err             error
	Panicked        bool
	TimeNanos       int64
	HasClock        bool
}

// Violation reports a broken invariant with its name, kind, and diagnostic detail.
type Violation struct {
	Name   string
	Kind   string
	Detail string
}

// Error implements error.
func (v *Violation) Error() string {
	if v.Detail == "" {
		return fmt.Sprintf("invariant %s violated", v.Name)
	}
	return fmt.Sprintf("invariant %s violated: %s", v.Name, v.Detail)
}

// RuleStat records per-rule evaluation counts and vacuity status.
type RuleStat struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Cases   int    `json:"cases"`
	Vacuous bool   `json:"vacuous"`
	Status  string `json:"status"`
	Detail  string `json:"detail,omitempty"`
}

// InvariantStat is an alias for RuleStat matching replay.InvariantStat.
type InvariantStat = RuleStat

type eventuallyAnchor struct {
	stepIdx  int
	seq      uint64
	timeNS   int64
	hasClock bool
}

type valueKeepHop struct {
	seq     uint64
	sink    string
	present bool
	value   string
}

type valueKeepEntry struct {
	canonical string
	display   string
	hops      []valueKeepHop
}

// Evaluator evaluates declarative YAML rules and session-wide assertions
// (such as AssertAtMostOnceEmit) across all steps of a run.
type Evaluator struct {
	mu             sync.Mutex
	rules          []Rule
	seenByRule     map[string]map[string]uint64 // ruleKey -> keyVal -> first stepSeq
	emittedBySink  map[string]int
	baselineBySink map[string]int

	groupSums      []map[string]float64
	groupSeqs      []map[string]uint64
	groupCount     []map[string]int
	pendingAnchors [][]eventuallyAnchor
	valueKeep      []map[string]*valueKeepEntry
	ruleCases      []int
	ruleStatus     []string
	ruleDetail     []string
	stepsSeen      int
	lastTimeNS     int64
	seenClock      bool
}

// NewEvaluator constructs an Evaluator for the given declarative rules.
func NewEvaluator(rules []Rule) *Evaluator {
	cp := make([]Rule, len(rules))
	copy(cp, rules)
	ev := &Evaluator{
		rules:          cp,
		seenByRule:     make(map[string]map[string]uint64),
		emittedBySink:  make(map[string]int),
		baselineBySink: make(map[string]int),
	}
	ev.initRuleStateLocked()
	return ev
}

func (e *Evaluator) initRuleStateLocked() {
	n := len(e.rules)
	e.groupSums = make([]map[string]float64, n)
	e.groupSeqs = make([]map[string]uint64, n)
	e.groupCount = make([]map[string]int, n)
	e.pendingAnchors = make([][]eventuallyAnchor, n)
	e.valueKeep = make([]map[string]*valueKeepEntry, n)
	e.ruleCases = make([]int, n)
	e.ruleStatus = make([]string, n)
	e.ruleDetail = make([]string, n)
	e.stepsSeen = 0
	e.lastTimeNS = 0
	e.seenClock = false
	for i, r := range e.rules {
		switch r.Kind {
		case KindConservation:
			if r.Key != "" {
				e.groupSums[i] = make(map[string]float64)
				e.groupSeqs[i] = make(map[string]uint64)
				e.groupCount[i] = make(map[string]int)
			}
		case KindValueKeep:
			e.valueKeep[i] = make(map[string]*valueKeepEntry)
		}
	}
}

// Reset clears per-session state (seen keys, output counters, and telemetry) between replay runs.
func (e *Evaluator) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seenByRule = make(map[string]map[string]uint64)
	e.emittedBySink = make(map[string]int)
	e.initRuleStateLocked()
}

// Rules returns a copy of the registered declarative rules.
func (e *Evaluator) Rules() []Rule {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Rule, len(e.rules))
	copy(out, e.rules)
	return out
}

// RuleNames returns the names of all registered declarative rules.
func (e *Evaluator) RuleNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, len(e.rules))
	for i, r := range e.rules {
		names[i] = r.Name
	}
	return names
}

// Stats returns per-rule evaluation telemetry (cases, vacuous, status, detail).
func (e *Evaluator) Stats() []RuleStat {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]RuleStat, len(e.rules))
	for i, r := range e.rules {
		st := RuleStat{
			Name:  r.Name,
			Kind:  r.Kind,
			Cases: e.ruleCases[i],
		}
		switch {
		case e.ruleStatus[i] == StatusViolated:
			st.Status = StatusViolated
			st.Detail = e.ruleDetail[i]
		case e.ruleCases[i] > 0:
			st.Status = StatusHolds
		case r.Kind == KindSometimes:
			st.Status = StatusNotExercised
			st.Vacuous = true
			st.Detail = fmt.Sprintf("sometimes condition never matched across %d step(s)", e.stepsSeen)
		default:
			st.Status = StatusVacuous
			st.Vacuous = true
			st.Detail = fmt.Sprintf("rule evaluated 0 cases across %d step(s)", e.stepsSeen)
		}
		out[i] = st
	}
	return out
}

// SetBaselineCounts sets expected per-sink baseline emit counts for anti_lobotomy rules.
func (e *Evaluator) SetBaselineCounts(counts map[string]int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.baselineBySink = make(map[string]int, len(counts))
	for k, v := range counts {
		e.baselineBySink[k] = v
	}
}

// SinkMatches matches an output sink against a rule sink specification.
// Exact matches always succeed. When ruleSink has no prefix (no ':'), it also
// matches "<scheme>:<ruleSink>" (e.g., "events_charged_in_advance" matches
// "kafka:events_charged_in_advance").
func SinkMatches(outSink, ruleSink string) bool {
	if ruleSink == "" || ruleSink == "*" || outSink == ruleSink {
		return true
	}
	if !strings.Contains(ruleSink, ":") {
		if idx := strings.IndexByte(outSink, ':'); idx >= 0 && outSink[idx+1:] == ruleSink {
			return true
		}
	}
	return false
}

func matchesSinks(sinks []string, outSink string) bool {
	if len(sinks) == 0 {
		return true
	}
	for _, t := range sinks {
		if SinkMatches(outSink, t) {
			return true
		}
	}
	return false
}

func ruleMatchesSink(r Rule, sink string) bool {
	return matchesSinks(r.TargetSinks(), sink)
}

func formatSinkList(sinks []string) string {
	switch len(sinks) {
	case 0:
		return "any sink"
	case 1:
		return fmt.Sprintf("sink %q", sinks[0])
	default:
		return fmt.Sprintf("sinks %v", sinks)
	}
}

func sinkLabel(r Rule) string {
	return formatSinkList(r.TargetSinks())
}

func ruleField(r Rule, fallbackKey bool) string {
	if r.Field != "" {
		return r.Field
	}
	if r.Expr != "" {
		return r.Expr
	}
	if fallbackKey {
		return r.Key
	}
	return ""
}

func (e *Evaluator) markViolatedLocked(idx int, v *Violation) *Violation {
	if v == nil {
		return nil
	}
	e.ruleStatus[idx] = StatusViolated
	e.ruleDetail[idx] = v.Detail
	return v
}

// AssertAtMostOnceEmit verifies that no key extracted via jsonPathKey is emitted
// more than once to sink across the current session (including across retries).
// It is used by kavach.Step.AssertAtMostOnceEmit.
func (e *Evaluator) AssertAtMostOnceEmit(sink, jsonPathKey string, s StepSnapshot) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	bucketKey := "code:" + sink + ":" + jsonPathKey
	var sinks []string
	if sink != "" {
		sinks = []string{sink}
	}
	err, _ := e.checkAtMostOnceLocked(bucketKey, sinks, jsonPathKey, nil, s)
	return err
}

// CheckStep evaluates all declarative rules against step s.
// For failing steps (s.Err != nil || s.Panicked), it still records emitted keys
// for at_most_once_emit (so a subsequent retry catches duplicates) and enforces
// any explicit on_error_emit_count limit.
func (e *Evaluator) CheckStep(s StepSnapshot) *Violation {
	e.mu.Lock()
	defer e.mu.Unlock()

	stepIdx := e.stepsSeen
	e.stepsSeen++

	curTimeNS, curHasClock := s.TimeNanos, s.HasClock
	if curHasClock {
		e.lastTimeNS = curTimeNS
		e.seenClock = true
	} else if e.seenClock {
		curTimeNS = e.lastTimeNS
		curHasClock = true
	}

	for _, out := range s.Outputs {
		e.emittedBySink[out.Sink]++
	}

	failed := s.Err != nil || s.Panicked

	for i, r := range e.rules {
		var v *Violation
		switch r.Kind {
		case KindAtMostOnceEmit:
			err, cases := e.checkAtMostOnceLocked("rule:"+r.Name, r.TargetSinks(), r.Key, r.OnErrorEmitCount, s)
			e.ruleCases[i] += cases
			if err != nil {
				v = &Violation{Name: r.Name, Kind: r.Kind, Detail: err.Error()}
			}
		case KindAntiLobotomy:
			if !failed {
				v = e.checkAntiLobotomyStepLocked(i, r, s)
			}
		case KindNonNegative:
			v = e.checkNonNegativeLocked(i, r, s)
		case KindConservation:
			v = e.checkConservationStepLocked(i, r, s, failed)
		case KindSometimes:
			if matchSometimesStep(r, s) {
				e.ruleCases[i]++
			}
		case KindEventually:
			v = e.checkEventuallyStepLocked(i, r, s, stepIdx, curTimeNS, curHasClock)
		case KindValueKeep:
			v = e.checkValueKeepStepLocked(i, r, s)
		}
		if v != nil {
			return e.markViolatedLocked(i, v)
		}
	}
	return nil
}

// CheckSession evaluates whole-session rules such as aggregate anti_lobotomy,
// keyed conservation, and unresolved eventually anchors.
func (e *Evaluator) CheckSession() *Violation {
	e.mu.Lock()
	defer e.mu.Unlock()

	for i, r := range e.rules {
		var v *Violation
		switch r.Kind {
		case KindAntiLobotomy:
			v = e.checkAntiLobotomySessionLocked(i, r)
		case KindConservation:
			if r.Key != "" {
				v = e.checkConservationEndLocked(i, r)
			}
		case KindEventually:
			v = e.checkEventuallyEndLocked(i, r)
		}
		if v != nil {
			return e.markViolatedLocked(i, v)
		}
	}
	return nil
}

func (e *Evaluator) checkAtMostOnceLocked(bucketKey string, sinks []string, keyExpr string, onErrorLimit *int, s StepSnapshot) (error, int) {
	seen := e.seenByRule[bucketKey]
	if seen == nil {
		seen = make(map[string]uint64)
		e.seenByRule[bucketKey] = seen
	}

	matchingCount := 0
	cases := 0
	var dupErr error
	recordKey := func(sink, ks, keyDesc string) {
		cases++
		ck := sink + "\x00" + ks
		if prevSeq, exists := seen[ck]; exists {
			if dupErr == nil {
				if keyDesc != "" {
					dupErr = fmt.Errorf("duplicate emit to sink %q for key %q=%q (already emitted at step %d)", sink, keyDesc, ks, prevSeq)
				} else {
					dupErr = fmt.Errorf("duplicate emit to sink %q (already emitted at step %d)", sink, prevSeq)
				}
			}
		} else {
			seen[ck] = s.Seq
		}
	}

	for _, out := range s.Outputs {
		if !matchesSinks(sinks, out.Sink) {
			continue
		}
		matchingCount++
		if keyExpr != "" {
			if vals := extractJSONValues(out.Data, keyExpr); len(vals) > 0 {
				for _, val := range vals {
					if ks := formatJSONKey(val); ks != "" {
						recordKey(out.Sink, ks, keyExpr)
					}
				}
				continue
			}
			if out.Key == "" {
				continue
			}
		}
		ks := out.Key
		if ks == "" {
			ks = string(out.Data)
		}
		recordKey(out.Sink, ks, "")
	}

	if (s.Err != nil || s.Panicked) && onErrorLimit != nil {
		cases++
		if matchingCount > *onErrorLimit {
			label := "any sink"
			if len(sinks) == 1 {
				label = fmt.Sprintf("%q", sinks[0])
			} else if len(sinks) > 1 {
				label = fmt.Sprintf("%v", sinks)
			}
			return fmt.Errorf("emitted %d output(s) to sink %s during failing step %d (on_error_emit_count limit is %d)",
				matchingCount, label, s.Seq, *onErrorLimit), cases
		}
	}
	return dupErr, cases
}

func minRatioOf(r Rule) float64 {
	if r.MinRatioVsBaseline != nil {
		return *r.MinRatioVsBaseline
	}
	return 1.0
}

func checkAntiLobotomyRatio(r Rule, subject string, got, base int, totalWord bool) *Violation {
	minRatio := minRatioOf(r)
	ratio := float64(got) / float64(base)
	if ratio+1e-9 >= minRatio {
		return nil
	}
	noun := "output(s)"
	if totalWord {
		noun = "total output(s)"
	}
	prefix := ""
	if subject != "" {
		prefix = subject + " "
	}
	return &Violation{
		Name:   r.Name,
		Kind:   r.Kind,
		Detail: fmt.Sprintf("%semitted %d %s vs baseline %d (ratio %.2f < min %.2f)", prefix, got, noun, base, ratio, minRatio),
	}
}

func countOutputsMatching(outs []Output, wantSink string) int {
	n := 0
	for _, o := range outs {
		if SinkMatches(o.Sink, wantSink) {
			n++
		}
	}
	return n
}

func (e *Evaluator) checkAntiLobotomyStepLocked(idx int, r Rule, s StepSnapshot) *Violation {
	if len(s.BaselineOutputs) == 0 {
		return nil
	}
	sinks := r.TargetSinks()
	if len(sinks) == 0 {
		e.ruleCases[idx]++
		return checkAntiLobotomyRatio(r, fmt.Sprintf("step %d", s.Seq), len(s.Outputs), len(s.BaselineOutputs), true)
	}
	for _, wantSink := range sinks {
		base := countOutputsMatching(s.BaselineOutputs, wantSink)
		if base == 0 {
			continue
		}
		e.ruleCases[idx]++
		got := countOutputsMatching(s.Outputs, wantSink)
		if v := checkAntiLobotomyRatio(r, fmt.Sprintf("step %d sink %q", s.Seq, wantSink), got, base, false); v != nil {
			return v
		}
	}
	return nil
}

func (e *Evaluator) checkAntiLobotomySessionLocked(idx int, r Rule) *Violation {
	if len(e.baselineBySink) == 0 {
		return nil
	}
	sinks := r.TargetSinks()
	if len(sinks) > 0 {
		for _, wantSink := range sinks {
			baseCount := countMatchingSinks(e.baselineBySink, wantSink)
			if baseCount <= 0 {
				continue
			}
			e.ruleCases[idx]++
			gotCount := countMatchingSinks(e.emittedBySink, wantSink)
			if v := checkAntiLobotomyRatio(r, fmt.Sprintf("sink %q", wantSink), gotCount, baseCount, false); v != nil {
				return v
			}
		}
		return nil
	}
	totalBase, totalGot := 0, 0
	for _, c := range e.baselineBySink {
		totalBase += c
	}
	for _, c := range e.emittedBySink {
		totalGot += c
	}
	if totalBase > 0 {
		if e.ruleCases[idx] == 0 {
			e.ruleCases[idx] = 1
		}
		return checkAntiLobotomyRatio(r, "", totalGot, totalBase, true)
	}
	return nil
}

func (e *Evaluator) checkNonNegativeLocked(idx int, r Rule, s StepSnapshot) *Violation {
	field := ruleField(r, true)
	if field == "" {
		return nil
	}
	for _, out := range s.Outputs {
		if !ruleMatchesSink(r, out.Sink) {
			continue
		}
		for _, val := range extractJSONValues(out.Data, field) {
			num, ok := toFloat64(val)
			if !ok {
				continue
			}
			e.ruleCases[idx]++
			if num < 0 {
				return &Violation{
					Name:   r.Name,
					Kind:   r.Kind,
					Detail: fmt.Sprintf("sink %q field %q = %g < 0", out.Sink, field, num),
				}
			}
		}
	}
	return nil
}

func (e *Evaluator) checkConservationStepLocked(idx int, r Rule, s StepSnapshot, failed bool) *Violation {
	field := ruleField(r, false)
	if field == "" {
		return nil
	}
	if r.Key != "" {
		for _, out := range s.Outputs {
			if !ruleMatchesSink(r, out.Sink) {
				continue
			}
			keyVals := extractJSONValues(out.Data, r.Key)
			if len(keyVals) == 0 {
				continue
			}
			groupKey := formatJSONKey(keyVals[0])
			if groupKey == "" {
				continue
			}
			for _, dv := range extractJSONValues(out.Data, field) {
				if num, ok := toFloat64(dv); ok {
					e.groupSums[idx][groupKey] += num
					e.groupSeqs[idx][groupKey] = s.Seq
					e.groupCount[idx][groupKey]++
					e.ruleCases[idx]++
				}
			}
		}
		return nil
	}
	if failed {
		return nil
	}
	sum, count := 0.0, 0
	for _, out := range s.Outputs {
		if !ruleMatchesSink(r, out.Sink) {
			continue
		}
		for _, dv := range extractJSONValues(out.Data, field) {
			if num, ok := toFloat64(dv); ok {
				sum += num
				count++
			}
		}
	}
	e.ruleCases[idx] += count
	if count > 0 && math.Abs(sum) > 1e-9 {
		return &Violation{
			Name:   r.Name,
			Kind:   r.Kind,
			Detail: fmt.Sprintf("step %d %s field %q sum = %g != 0", s.Seq, sinkLabel(r), field, sum),
		}
	}
	return nil
}

func (e *Evaluator) checkConservationEndLocked(idx int, r Rule) *Violation {
	var best *Violation
	var bestSeq uint64
	for gk, sum := range e.groupSums[idx] {
		if e.groupCount[idx][gk] == 0 || math.Abs(sum) <= 1e-9 {
			continue
		}
		seq := e.groupSeqs[idx][gk]
		v := &Violation{
			Name: r.Name,
			Kind: r.Kind,
			Detail: fmt.Sprintf("conservation violated on %s for %s=%s field %s: sum of %d delta(s) = %g (want 0)",
				sinkLabel(r), r.Key, gk, r.Field, e.groupCount[idx][gk], sum),
		}
		if best == nil || seq < bestSeq || (seq == bestSeq && v.Detail < best.Detail) {
			best = v
			bestSeq = seq
		}
	}
	return best
}

func (e *Evaluator) checkEventuallyStepLocked(idx int, r Rule, s StepSnapshot, stepIdx int, curTimeNS int64, curHasClock bool) *Violation {
	for _, a := range e.pendingAnchors[idx] {
		if reason := eventuallyExpiredReason(r, a, stepIdx, curTimeNS, curHasClock); reason != "" {
			e.ruleCases[idx]++
			return &Violation{
				Name: r.Name,
				Kind: r.Kind,
				Detail: fmt.Sprintf("eventually %q triggered at step seq %d did not reach target %q (%s at step seq %d)",
					r.Anchor, a.seq, r.Target, reason, s.Seq),
			}
		}
	}
	if matchRulePatternStep(r, r.Anchor, s) {
		e.pendingAnchors[idx] = append(e.pendingAnchors[idx], eventuallyAnchor{
			stepIdx:  stepIdx,
			seq:      s.Seq,
			timeNS:   curTimeNS,
			hasClock: curHasClock,
		})
	}
	if len(e.pendingAnchors[idx]) > 0 && matchRulePatternStep(r, r.Target, s) {
		e.ruleCases[idx] += len(e.pendingAnchors[idx])
		e.pendingAnchors[idx] = nil
	}
	return nil
}

func (e *Evaluator) checkEventuallyEndLocked(idx int, r Rule) *Violation {
	if len(e.pendingAnchors[idx]) == 0 {
		return nil
	}
	first := e.pendingAnchors[idx][0]
	e.ruleCases[idx] += len(e.pendingAnchors[idx])
	return &Violation{
		Name: r.Name,
		Kind: r.Kind,
		Detail: fmt.Sprintf("eventually %q triggered at step seq %d never reached target %q before end of trace (%d unresolved)",
			r.Anchor, first.seq, r.Target, len(e.pendingAnchors[idx])),
	}
}

func eventuallyExpiredReason(r Rule, a eventuallyAnchor, stepIdx int, curTimeNS int64, curHasClock bool) string {
	if r.WithinSteps > 0 && stepIdx-a.stepIdx > r.WithinSteps {
		return fmt.Sprintf("exceeded within_steps=%d after %d steps", r.WithinSteps, stepIdx-a.stepIdx)
	}
	if r.WithinMS > 0 && a.hasClock && curHasClock {
		elapsedNS := curTimeNS - a.timeNS
		if elapsedNS > r.WithinMS*int64(time.Millisecond) {
			return fmt.Sprintf("exceeded within_ms=%d (%dms elapsed)", r.WithinMS, elapsedNS/int64(time.Millisecond))
		}
	}
	return ""
}

func (e *Evaluator) checkValueKeepStepLocked(idx int, r Rule, s StepSnapshot) *Violation {
	field := ruleField(r, false)
	if field == "" {
		return nil
	}
	state := e.valueKeep[idx]
	for _, out := range s.Outputs {
		if !ruleMatchesSink(r, out.Sink) {
			continue
		}
		groupKey := "<global>"
		if r.Key != "" {
			keyVals := extractJSONValues(out.Data, r.Key)
			if len(keyVals) == 0 {
				continue
			}
			groupKey = formatJSONKey(keyVals[0])
			if groupKey == "" {
				continue
			}
		} else if !json.Valid(out.Data) {
			continue
		}
		fieldVals := extractJSONValues(out.Data, field)
		if len(fieldVals) == 0 {
			entry, exists := state[groupKey]
			if exists && r.OnceSet {
				e.ruleCases[idx]++
				entry.hops = append(entry.hops, valueKeepHop{seq: s.Seq, sink: out.Sink, value: "<absent>"})
				return &Violation{
					Name: r.Name,
					Kind: r.Kind,
					Detail: fmt.Sprintf("value_keep violated on %s field %s: became absent after being set to %s (lineage: %s)",
						formatValueKeepKeyLabel(r.Key, groupKey), field, entry.display, formatValueKeepLineage(entry.hops)),
				}
			}
			continue
		}
		e.ruleCases[idx]++
		canon, disp := canonicalJSONValue(fieldVals[0])
		hop := valueKeepHop{seq: s.Seq, sink: out.Sink, present: true, value: disp}
		entry, exists := state[groupKey]
		if !exists {
			entry = &valueKeepEntry{canonical: canon, display: disp, hops: []valueKeepHop{hop}}
			state[groupKey] = entry
		} else {
			entry.hops = append(entry.hops, hop)
			if canon != entry.canonical {
				return &Violation{
					Name: r.Name,
					Kind: r.Kind,
					Detail: fmt.Sprintf("value_keep violated on %s field %s: silently mutated from %s to %s (lineage: %s)",
						formatValueKeepKeyLabel(r.Key, groupKey), field, entry.display, disp, formatValueKeepLineage(entry.hops)),
				}
			}
		}
		if r.Value != "" && !valueMatchesExpected(fieldVals[0], disp, r.Value) {
			return &Violation{
				Name: r.Name,
				Kind: r.Kind,
				Detail: fmt.Sprintf("value_keep violated on %s field %s: expected %q, got %s (lineage: %s)",
					formatValueKeepKeyLabel(r.Key, groupKey), field, r.Value, disp, formatValueKeepLineage(entry.hops)),
			}
		}
	}
	return nil
}

func formatValueKeepKeyLabel(keyPath, groupKey string) string {
	if keyPath == "" {
		return "output"
	}
	return fmt.Sprintf("key %s=%s", keyPath, groupKey)
}

func formatValueKeepLineage(hops []valueKeepHop) string {
	parts := make([]string, len(hops))
	for i, h := range hops {
		parts[i] = fmt.Sprintf("step seq %d [%s]=%s", h.seq, h.sink, h.value)
	}
	return strings.Join(parts, " -> ")
}

func countMatchingSinks(counts map[string]int, wantSink string) int {
	total := 0
	for s, n := range counts {
		if SinkMatches(s, wantSink) {
			total += n
		}
	}
	return total
}
