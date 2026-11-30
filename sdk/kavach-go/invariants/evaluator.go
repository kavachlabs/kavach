package invariants

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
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
		if e.ruleStatus[i] == StatusViolated {
			st.Status = StatusViolated
			st.Detail = e.ruleDetail[i]
		} else if r.Kind == KindSometimes {
			if e.ruleCases[i] > 0 {
				st.Status = StatusHolds
			} else {
				st.Status = StatusNotExercised
				st.Vacuous = true
				st.Detail = fmt.Sprintf("sometimes condition never matched across %d step(s)", e.stepsSeen)
			}
		} else if e.ruleCases[i] > 0 {
			st.Status = StatusHolds
		} else {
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
	if ruleSink == "" || ruleSink == "*" {
		return true
	}
	if outSink == ruleSink {
		return true
	}
	if !strings.Contains(ruleSink, ":") {
		if idx := strings.IndexByte(outSink, ':'); idx >= 0 && outSink[idx+1:] == ruleSink {
			return true
		}
	}
	return false
}

func ruleMatchesSink(r Rule, sink string) bool {
	targets := r.TargetSinks()
	if len(targets) == 0 {
		return true
	}
	for _, t := range targets {
		if SinkMatches(sink, t) {
			return true
		}
	}
	return false
}

func sinkLabel(r Rule) string {
	targets := r.TargetSinks()
	if len(targets) == 0 {
		return "any sink"
	}
	if len(targets) == 1 {
		return fmt.Sprintf("sink %q", targets[0])
	}
	return fmt.Sprintf("sinks %v", targets)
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

	curTimeNS := s.TimeNanos
	curHasClock := s.HasClock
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
		switch r.Kind {
		case KindAtMostOnceEmit:
			err, cases := e.checkAtMostOnceLocked("rule:"+r.Name, r.TargetSinks(), r.Key, r.OnErrorEmitCount, s)
			e.ruleCases[i] += cases
			if err != nil {
				return e.markViolatedLocked(i, &Violation{Name: r.Name, Kind: r.Kind, Detail: err.Error()})
			}
		case KindAntiLobotomy:
			if failed {
				continue
			}
			if v := e.checkAntiLobotomyStepLocked(i, r, s); v != nil {
				return e.markViolatedLocked(i, v)
			}
		case KindNonNegative:
			if v := e.checkNonNegativeLocked(i, r, s); v != nil {
				return e.markViolatedLocked(i, v)
			}
		case KindConservation:
			if v := e.checkConservationStepLocked(i, r, s, failed); v != nil {
				return e.markViolatedLocked(i, v)
			}
		case KindSometimes:
			if matchSometimesStep(r, s) {
				e.ruleCases[i]++
			}
		case KindEventually:
			if v := e.checkEventuallyStepLocked(i, r, s, stepIdx, curTimeNS, curHasClock); v != nil {
				return e.markViolatedLocked(i, v)
			}
		case KindValueKeep:
			if v := e.checkValueKeepStepLocked(i, r, s); v != nil {
				return e.markViolatedLocked(i, v)
			}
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
		switch r.Kind {
		case KindAntiLobotomy:
			if v := e.checkAntiLobotomySessionLocked(i, r); v != nil {
				return e.markViolatedLocked(i, v)
			}
		case KindConservation:
			if r.Key != "" {
				if v := e.checkConservationEndLocked(i, r); v != nil {
					return e.markViolatedLocked(i, v)
				}
			}
		case KindEventually:
			if v := e.checkEventuallyEndLocked(i, r); v != nil {
				return e.markViolatedLocked(i, v)
			}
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

	matches := func(outSink string) bool {
		if len(sinks) == 0 {
			return true
		}
		for _, want := range sinks {
			if SinkMatches(outSink, want) {
				return true
			}
		}
		return false
	}

	matchingCount := 0
	cases := 0
	var dupErr error
	for _, out := range s.Outputs {
		if !matches(out.Sink) {
			continue
		}
		matchingCount++
		if keyExpr != "" {
			vals := extractJSONValues(out.Data, keyExpr)
			if len(vals) > 0 {
				for _, val := range vals {
					ks := formatJSONKey(val)
					if ks == "" {
						continue
					}
					cases++
					ck := out.Sink + "\x00" + ks
					if prevSeq, exists := seen[ck]; exists {
						if dupErr == nil {
							dupErr = fmt.Errorf("duplicate emit to sink %q for key %q=%q (already emitted at step %d)",
								out.Sink, keyExpr, ks, prevSeq)
						}
					} else {
						seen[ck] = s.Seq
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
		cases++
		ck := out.Sink + "\x00" + ks
		if prevSeq, exists := seen[ck]; exists {
			if dupErr == nil {
				dupErr = fmt.Errorf("duplicate emit to sink %q (already emitted at step %d)", out.Sink, prevSeq)
			}
		} else {
			seen[ck] = s.Seq
		}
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

func (e *Evaluator) checkAntiLobotomyStepLocked(idx int, r Rule, s StepSnapshot) *Violation {
	if len(s.BaselineOutputs) == 0 {
		return nil
	}
	minRatio := 1.0
	if r.MinRatioVsBaseline != nil {
		minRatio = *r.MinRatioVsBaseline
	}
	sinks := r.TargetSinks()
	if len(sinks) == 0 {
		base := len(s.BaselineOutputs)
		got := len(s.Outputs)
		e.ruleCases[idx]++
		ratio := float64(got) / float64(base)
		if ratio+1e-9 < minRatio {
			return &Violation{
				Name: r.Name,
				Kind: r.Kind,
				Detail: fmt.Sprintf("step %d emitted %d total output(s) vs baseline %d (ratio %.2f < min %.2f)",
					s.Seq, got, base, ratio, minRatio),
			}
		}
		return nil
	}
	for _, wantSink := range sinks {
		base := 0
		for _, o := range s.BaselineOutputs {
			if SinkMatches(o.Sink, wantSink) {
				base++
			}
		}
		if base == 0 {
			continue
		}
		e.ruleCases[idx]++
		got := 0
		for _, o := range s.Outputs {
			if SinkMatches(o.Sink, wantSink) {
				got++
			}
		}
		ratio := float64(got) / float64(base)
		if ratio+1e-9 < minRatio {
			return &Violation{
				Name: r.Name,
				Kind: r.Kind,
				Detail: fmt.Sprintf("step %d sink %q emitted %d output(s) vs baseline %d (ratio %.2f < min %.2f)",
					s.Seq, wantSink, got, base, ratio, minRatio),
			}
		}
	}
	return nil
}

func (e *Evaluator) checkAntiLobotomySessionLocked(idx int, r Rule) *Violation {
	if len(e.baselineBySink) == 0 {
		return nil
	}
	minRatio := 1.0
	if r.MinRatioVsBaseline != nil {
		minRatio = *r.MinRatioVsBaseline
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
			ratio := float64(gotCount) / float64(baseCount)
			if ratio+1e-9 < minRatio {
				return &Violation{
					Name: r.Name,
					Kind: r.Kind,
					Detail: fmt.Sprintf("sink %q emitted %d output(s) vs baseline %d (ratio %.2f < min %.2f)",
						wantSink, gotCount, baseCount, ratio, minRatio),
				}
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
		ratio := float64(totalGot) / float64(totalBase)
		if ratio+1e-9 < minRatio {
			return &Violation{
				Name: r.Name,
				Kind: r.Kind,
				Detail: fmt.Sprintf("emitted %d total output(s) vs baseline %d (ratio %.2f < min %.2f)",
					totalGot, totalBase, ratio, minRatio),
			}
		}
	}
	return nil
}

func (e *Evaluator) checkNonNegativeLocked(idx int, r Rule, s StepSnapshot) *Violation {
	field := r.Field
	if field == "" {
		field = r.Expr
	}
	if field == "" {
		field = r.Key
	}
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
	field := r.Field
	if field == "" {
		field = r.Expr
	}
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
				num, ok := toFloat64(dv)
				if !ok {
					continue
				}
				e.groupSums[idx][groupKey] += num
				e.groupSeqs[idx][groupKey] = s.Seq
				e.groupCount[idx][groupKey]++
				e.ruleCases[idx]++
			}
		}
		return nil
	}
	if failed {
		return nil
	}
	sum := 0.0
	count := 0
	for _, out := range s.Outputs {
		if !ruleMatchesSink(r, out.Sink) {
			continue
		}
		for _, dv := range extractJSONValues(out.Data, field) {
			num, ok := toFloat64(dv)
			if !ok {
				continue
			}
			sum += num
			count++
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
		if e.groupCount[idx][gk] == 0 {
			continue
		}
		if math.Abs(sum) > 1e-9 {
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
		limitNS := r.WithinMS * int64(time.Millisecond)
		if elapsedNS > limitNS {
			return fmt.Sprintf("exceeded within_ms=%d (%dms elapsed)", r.WithinMS, elapsedNS/int64(time.Millisecond))
		}
	}
	return ""
}

func (e *Evaluator) checkValueKeepStepLocked(idx int, r Rule, s StepSnapshot) *Violation {
	field := r.Field
	if field == "" {
		field = r.Expr
	}
	if field == "" {
		return nil
	}
	state := e.valueKeep[idx]
	for _, out := range s.Outputs {
		if !ruleMatchesSink(r, out.Sink) {
			continue
		}
		var groupKey string
		if r.Key != "" {
			keyVals := extractJSONValues(out.Data, r.Key)
			if len(keyVals) == 0 {
				continue
			}
			groupKey = formatJSONKey(keyVals[0])
			if groupKey == "" {
				continue
			}
		} else {
			if !json.Valid(out.Data) {
				continue
			}
			groupKey = "<global>"
		}
		fieldVals := extractJSONValues(out.Data, field)
		if len(fieldVals) == 0 {
			entry, exists := state[groupKey]
			if exists && r.OnceSet {
				e.ruleCases[idx]++
				entry.hops = append(entry.hops, valueKeepHop{
					seq:     s.Seq,
					sink:    out.Sink,
					present: false,
					value:   "<absent>",
				})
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
		entry, exists := state[groupKey]
		if !exists {
			entry = &valueKeepEntry{
				canonical: canon,
				display:   disp,
				hops: []valueKeepHop{{
					seq:     s.Seq,
					sink:    out.Sink,
					present: true,
					value:   disp,
				}},
			}
			state[groupKey] = entry
			if r.Value != "" && !valueMatchesExpected(fieldVals[0], disp, r.Value) {
				return &Violation{
					Name: r.Name,
					Kind: r.Kind,
					Detail: fmt.Sprintf("value_keep violated on %s field %s: expected %q, got %s (lineage: %s)",
						formatValueKeepKeyLabel(r.Key, groupKey), field, r.Value, disp, formatValueKeepLineage(entry.hops)),
				}
			}
			continue
		}
		entry.hops = append(entry.hops, valueKeepHop{
			seq:     s.Seq,
			sink:    out.Sink,
			present: true,
			value:   disp,
		})
		if canon != entry.canonical {
			return &Violation{
				Name: r.Name,
				Kind: r.Kind,
				Detail: fmt.Sprintf("value_keep violated on %s field %s: silently mutated from %s to %s (lineage: %s)",
					formatValueKeepKeyLabel(r.Key, groupKey), field, entry.display, disp, formatValueKeepLineage(entry.hops)),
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

// --- Pattern matching for sometimes and eventually (matching replay/invariants.go) ---

func matchSometimesStep(r Rule, s StepSnapshot) bool {
	if r.Match != "" {
		return matchRulePatternStep(r, r.Match, s)
	}
	if r.Expr != "" {
		return matchRulePatternStep(r, r.Expr, s)
	}
	if r.Field != "" {
		for _, o := range s.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if matchFieldAndValue(o.Data, r.Field, r.Value) {
				return true
			}
		}
		if len(r.TargetSinks()) == 0 && s.Input != nil && matchFieldAndValue(s.Input.Data, r.Field, r.Value) {
			return true
		}
		return false
	}
	if r.Target != "" {
		return matchRulePatternStep(r, r.Target, s)
	}
	if len(r.TargetSinks()) > 0 {
		for _, o := range s.Outputs {
			if ruleMatchesSink(r, o.Sink) {
				return true
			}
		}
	}
	return false
}

func matchFieldAndValue(data []byte, field, expected string) bool {
	vals := extractJSONValues(data, field)
	if len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		if expected == "" {
			if v != nil {
				return true
			}
			continue
		}
		_, disp := canonicalJSONValue(v)
		if valueMatchesExpected(v, disp, expected) {
			return true
		}
	}
	return false
}

func matchRulePatternStep(r Rule, pattern string, s StepSnapshot) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	hasInputPrefix := strings.HasPrefix(pattern, "input:")
	hasOutputPrefix := strings.HasPrefix(pattern, "output:")

	if !hasInputPrefix {
		for _, o := range s.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if matchExpr(pattern, o.Sink, o.Data, false) {
				return true
			}
		}
	}
	if !hasOutputPrefix && s.Input != nil {
		if matchExpr(pattern, s.Input.Source, s.Input.Data, true) {
			return true
		}
	}
	return false
}

func matchExpr(expr, sink string, data []byte, isInput bool) bool {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return false
	}
	if strings.HasPrefix(expr, "input:") {
		if !isInput {
			return false
		}
		expr = strings.TrimSpace(strings.TrimPrefix(expr, "input:"))
	} else if strings.HasPrefix(expr, "output:") {
		if isInput {
			return false
		}
		expr = strings.TrimSpace(strings.TrimPrefix(expr, "output:"))
	}

	if clauses := splitLogicalExpr(expr, "||"); len(clauses) > 1 {
		for _, cl := range clauses {
			if matchExpr(cl, sink, data, isInput) {
				return true
			}
		}
		return false
	}
	if clauses := splitLogicalExpr(expr, "&&"); len(clauses) > 1 {
		for _, cl := range clauses {
			if !matchExpr(cl, sink, data, isInput) {
				return false
			}
		}
		return true
	}

	if !isInput && strings.HasPrefix(expr, "sink:") && !strings.ContainsAny(expr, " \t=<>!") {
		return SinkMatches(sink, strings.TrimPrefix(expr, "sink:"))
	}

	if lhs, op, rhs, ok := splitComparisonExpr(expr); ok {
		vals := extractJSONValues(data, lhs)
		if len(vals) == 0 {
			return false
		}
		for _, v := range vals {
			if evalComparison(v, op, rhs) {
				return true
			}
		}
		return false
	}

	if strings.HasPrefix(expr, "$.") || strings.HasPrefix(expr, "$[") {
		for _, v := range extractJSONValues(data, expr) {
			if v == nil {
				continue
			}
			if b, ok := v.(bool); ok {
				if b {
					return true
				}
				continue
			}
			return true
		}
		return false
	}

	if !isInput && !strings.ContainsAny(expr, " \t=<>!$") && SinkMatches(sink, expr) {
		return true
	}
	if !strings.ContainsAny(expr, " \t=<>!") {
		for _, v := range extractJSONValues(data, expr) {
			if v == nil {
				continue
			}
			if b, ok := v.(bool); ok {
				if b {
					return true
				}
				continue
			}
			return true
		}
	}
	return bytes.Contains(data, []byte(expr))
}

func splitLogicalExpr(s, sep string) []string {
	var parts []string
	inSingle, inDouble, escaped := false, false, false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		if strings.HasPrefix(s[i:], sep) {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			i += len(sep) - 1
			start = i + 1
		}
	}
	if len(parts) == 0 {
		return nil
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func splitComparisonExpr(s string) (lhs, op, rhs string, ok bool) {
	ops := []string{"==", "!=", ">=", "<=", ">", "<"}
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		for _, candidateOp := range ops {
			if strings.HasPrefix(s[i:], candidateOp) {
				l := strings.TrimSpace(s[:i])
				r := strings.TrimSpace(s[i+len(candidateOp):])
				if l != "" && r != "" {
					return l, candidateOp, r, true
				}
			}
		}
	}
	return "", "", "", false
}

func evalComparison(val any, op, rawRHS string) bool {
	rhs := unquoteExprLiteral(rawRHS)
	if op == "==" || op == "!=" {
		eq := false
		switch {
		case val == nil:
			eq = strings.EqualFold(rhs, "null")
		case isBoolVal(val):
			b, _ := val.(bool)
			eq = strings.EqualFold(rhs, strconv.FormatBool(b))
		default:
			if lf, lok := toFloat64(val); lok {
				if rf, rok := strconv.ParseFloat(rhs, 64); rok == nil {
					eq = math.Abs(lf-rf) <= 1e-9
					break
				}
			}
			eq = formatJSONKey(val) == rhs
		}
		if op == "==" {
			return eq
		}
		return !eq
	}
	lf, lok := toFloat64(val)
	rf, rok := strconv.ParseFloat(rhs, 64)
	if !lok || rok != nil {
		return false
	}
	switch op {
	case ">":
		return lf > rf
	case ">=":
		return lf >= rf
	case "<":
		return lf < rf
	case "<=":
		return lf <= rf
	default:
		return false
	}
}

func isBoolVal(v any) bool {
	_, ok := v.(bool)
	return ok
}

func unquoteExprLiteral(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			if u, err := strconv.Unquote(s); err == nil {
				return u
			}
			return s[1 : len(s)-1]
		}
	}
	return s
}

func extractJSONValues(data []byte, path string) []any {
	tokens := parsePathTokens(path)
	if len(tokens) == 0 || len(data) == 0 {
		return nil
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	cur := []any{root}
	for _, tok := range tokens {
		var next []any
		for _, node := range cur {
			switch tok.kind {
			case tokField:
				if m, ok := node.(map[string]any); ok {
					if v, exists := m[tok.field]; exists {
						next = append(next, v)
					}
				}
			case tokIndex:
				if arr, ok := node.([]any); ok && tok.index >= 0 && tok.index < len(arr) {
					next = append(next, arr[tok.index])
				}
			case tokWildcard:
				if arr, ok := node.([]any); ok {
					next = append(next, arr...)
				} else if m, ok := node.(map[string]any); ok {
					for _, v := range m {
						next = append(next, v)
					}
				}
			}
		}
		if len(next) == 0 {
			return nil
		}
		cur = next
	}
	return cur
}

func formatJSONKey(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

func toFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func canonicalJSONValue(v any) (canonical string, display string) {
	switch x := v.(type) {
	case nil:
		return "null", "null"
	case string:
		return "s:" + x, strconv.Quote(x)
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return "n:" + strconv.FormatFloat(f, 'g', -1, 64), x.String()
		}
		return "n:" + x.String(), x.String()
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			s := strconv.FormatFloat(x, 'g', -1, 64)
			return "n:" + s, s
		}
		s := strconv.FormatFloat(x, 'f', -1, 64)
		return "n:" + s, s
	case bool:
		b := strconv.FormatBool(x)
		return "b:" + b, b
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			s := fmt.Sprint(x)
			return "o:" + s, s
		}
		return "j:" + string(raw), string(raw)
	}
}

func valueMatchesExpected(raw any, display, expected string) bool {
	if s, ok := raw.(string); ok && s == expected {
		return true
	}
	if display == expected {
		return true
	}
	if formatJSONKey(raw) == expected {
		return true
	}
	return false
}
