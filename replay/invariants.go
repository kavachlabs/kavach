package replay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// InvariantStat statuses reported on Result.InvariantStats.
const (
	InvariantStatusHolds        = "holds"
	InvariantStatusVacuous      = "vacuous"
	InvariantStatusViolated     = "violated"
	InvariantStatusNotExercised = "not_exercised"
)

// InvariantStat records the evaluation summary of a single declarative
// invariant rule over a replay.
type InvariantStat struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Cases  int    `json:"cases"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// RuleCheckOptions configures CheckRules.
type RuleCheckOptions struct {
	Mutate        bool
	StrictVacuous bool
}

// RuleCheckResult reports how one declarative invariant rule fared under
// clean replay and (optionally) targeted mutation testing.
type RuleCheckResult struct {
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	Status         string `json:"status"` // "holds", "vacuous", "fails-clean", "unevaluated", "not_exercised"
	Cases          int    `json:"cases"`
	MutationStatus string `json:"mutation_status,omitempty"` // "caught", "blind", "skipped"
	Detail         string `json:"detail,omitempty"`
	MutationDetail string `json:"mutation_detail,omitempty"`
	Passed         bool   `json:"passed"`
}

// RuleCheckReport summarizes CheckRules across all supplied rules and journals.
type RuleCheckReport struct {
	Passed  bool              `json:"passed"`
	Rules   []RuleCheckResult `json:"rules"`
	Summary string            `json:"summary"`
}

// resolveInvariantRules loads rules from path (if non-empty) and appends any
// inline rules, validating all of them.
func resolveInvariantRules(path string, inline []kconfig.InvariantRule) ([]kconfig.InvariantRule, error) {
	var out []kconfig.InvariantRule
	if path != "" {
		f, err := kconfig.LoadInvariants(path)
		if err != nil {
			return nil, fmt.Errorf("kavach: loading invariants %s: %w", path, err)
		}
		out = append(out, f.Invariants...)
	}
	for i, r := range inline {
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("kavach: inline invariant[%d]: %w", i, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// recordBaselineOutputs counts recorded outputs per sink across steps.
func recordBaselineOutputs(steps []*step) map[string]int {
	counts := map[string]int{}
	for _, st := range steps {
		for _, o := range st.outputs {
			counts[o.Sink]++
		}
	}
	return counts
}

// resultBaselineOutputs counts emitted outputs per sink across a replay Result.
func resultBaselineOutputs(res *Result) map[string]int {
	counts := map[string]int{}
	if res == nil {
		return counts
	}
	for _, st := range res.Steps {
		for _, o := range st.Outputs {
			counts[o.Sink]++
		}
	}
	return counts
}

type invViolation struct {
	name   string
	seq    uint64
	detail string
}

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

type declarativeEvaluator struct {
	rules    []kconfig.InvariantRule
	baseline map[string]int

	// Per-rule state indexed by rule position.
	seenEmits      []map[string]uint64 // for at_most_once_emit: (sink + "\x00" + key) -> first seq
	groupSums      []map[string]float64
	groupSeqs      []map[string]uint64
	groupCount     []map[string]int
	pendingAnchors [][]eventuallyAnchor
	valueKeep      []map[string]*valueKeepEntry
	ruleCases      []int
	ruleStatus     []string
	ruleDetail     []string
	sinkCounts     map[string]int
	lastSeq        uint64
	stepsSeen      int

	curInput    *kavach.Input
	curTimeNS   int64
	curHasClock bool
	seenClock   bool
}

func newDeclarativeEvaluator(rules []kconfig.InvariantRule, baseline map[string]int) *declarativeEvaluator {
	if len(rules) == 0 {
		return nil
	}
	ev := &declarativeEvaluator{
		rules:          rules,
		baseline:       baseline,
		seenEmits:      make([]map[string]uint64, len(rules)),
		groupSums:      make([]map[string]float64, len(rules)),
		groupSeqs:      make([]map[string]uint64, len(rules)),
		groupCount:     make([]map[string]int, len(rules)),
		pendingAnchors: make([][]eventuallyAnchor, len(rules)),
		valueKeep:      make([]map[string]*valueKeepEntry, len(rules)),
		ruleCases:      make([]int, len(rules)),
		ruleStatus:     make([]string, len(rules)),
		ruleDetail:     make([]string, len(rules)),
		sinkCounts:     map[string]int{},
	}
	for i, r := range rules {
		switch r.Kind {
		case kconfig.KindAtMostOnceEmit:
			ev.seenEmits[i] = map[string]uint64{}
		case kconfig.KindConservation:
			if r.Key != "" {
				ev.groupSums[i] = map[string]float64{}
				ev.groupSeqs[i] = map[string]uint64{}
				ev.groupCount[i] = map[string]int{}
			}
		case kconfig.KindValueKeep:
			ev.valueKeep[i] = map[string]*valueKeepEntry{}
		}
	}
	return ev
}

// observeStep records the current step's input payload and virtual clock
// timestamp before checkStep runs.
func (ev *declarativeEvaluator) observeStep(st *step, lastClock int64) {
	if ev == nil || st == nil {
		return
	}
	hasClock := false
	for _, r := range st.reads {
		if r.Type == journal.TypeClock {
			hasClock = true
			ev.seenClock = true
		}
	}
	if !hasClock && ev.seenClock {
		hasClock = true
	}
	in := kavach.Input{
		Source:   st.input.Source,
		Position: st.input.Position,
		Data:     st.input.Data,
	}
	ev.observeStepContext(&in, lastClock, hasClock)
}

func (ev *declarativeEvaluator) observeStepContext(input *kavach.Input, timeNS int64, hasClock bool) {
	if ev == nil {
		return
	}
	ev.curInput = input
	ev.curTimeNS = timeNS
	ev.curHasClock = hasClock
	if hasClock {
		ev.seenClock = true
	}
}

func (ev *declarativeEvaluator) markViolated(idx int, v *invViolation) *invViolation {
	if v == nil {
		return nil
	}
	ev.ruleStatus[idx] = InvariantStatusViolated
	ev.ruleDetail[idx] = v.detail
	return v
}

func (ev *declarativeEvaluator) stats() []InvariantStat {
	if ev == nil || len(ev.rules) == 0 {
		return nil
	}
	out := make([]InvariantStat, len(ev.rules))
	for i, r := range ev.rules {
		st := InvariantStat{
			Name:  r.Name,
			Kind:  r.Kind,
			Cases: ev.ruleCases[i],
		}
		if ev.ruleStatus[i] == InvariantStatusViolated {
			st.Status = InvariantStatusViolated
			st.Detail = ev.ruleDetail[i]
		} else if r.Kind == kconfig.KindSometimes {
			if ev.ruleCases[i] > 0 {
				st.Status = InvariantStatusHolds
			} else {
				st.Status = InvariantStatusNotExercised
				st.Detail = fmt.Sprintf("sometimes condition never matched across %d step(s)", ev.stepsSeen)
			}
		} else if ev.ruleCases[i] > 0 {
			st.Status = InvariantStatusHolds
		} else {
			st.Status = InvariantStatusVacuous
			st.Detail = fmt.Sprintf("rule evaluated 0 cases across %d step(s)", ev.stepsSeen)
		}
		out[i] = st
	}
	return out
}

func (ev *declarativeEvaluator) attachStats(res *Result) {
	if ev == nil || res == nil {
		return
	}
	res.InvariantStats = ev.stats()
}

// checkStep evaluates all per-step declarative invariants on sr (including
// failed attempts so on_error_emit_count and leaked emits are caught).
func (ev *declarativeEvaluator) checkStep(sr StepResult) *invViolation {
	if ev == nil {
		return nil
	}
	stepIdx := ev.stepsSeen
	ev.stepsSeen++
	defer func() {
		ev.curInput = nil
	}()
	ev.lastSeq = sr.Seq
	for _, o := range sr.Outputs {
		ev.sinkCounts[o.Sink]++
	}
	stepFailed := sr.Error != "" || sr.Panic != "" || sr.Crash != "" || sr.Timeout != ""

	for i, r := range ev.rules {
		switch r.Kind {
		case kconfig.KindAtMostOnceEmit:
			if v := ev.checkAtMostOnce(i, r, sr, stepFailed); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindNonNegative:
			if v := ev.checkNonNegative(i, r, sr); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindConservation:
			if v := ev.checkConservationStep(i, r, sr, stepFailed); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindSometimes:
			ev.checkSometimesStep(i, r, sr)
		case kconfig.KindEventually:
			if v := ev.checkEventuallyStep(i, r, sr, stepIdx); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindValueKeep:
			if v := ev.checkValueKeepStep(i, r, sr); v != nil {
				return ev.markViolated(i, v)
			}
		}
	}
	return nil
}

// checkEnd evaluates end-of-run declarative invariants (anti_lobotomy,
// cross-step keyed conservation, and unresolved eventually anchors).
func (ev *declarativeEvaluator) checkEnd() *invViolation {
	if ev == nil {
		return nil
	}
	for i, r := range ev.rules {
		switch r.Kind {
		case kconfig.KindAntiLobotomy:
			if v := ev.checkAntiLobotomy(i, r); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindConservation:
			if r.Key != "" {
				if v := ev.checkConservationEnd(i, r); v != nil {
					return ev.markViolated(i, v)
				}
			}
		case kconfig.KindEventually:
			if v := ev.checkEventuallyEnd(i, r); v != nil {
				return ev.markViolated(i, v)
			}
		}
	}
	return nil
}

func (ev *declarativeEvaluator) checkAtMostOnce(idx int, r kconfig.InvariantRule, sr StepResult, stepFailed bool) *invViolation {
	matched := 0
	for _, o := range sr.Outputs {
		if ruleMatchesSink(r, o.Sink) {
			matched++
		}
	}
	if stepFailed && r.OnErrorEmitCount != nil {
		ev.ruleCases[idx]++
		if matched > *r.OnErrorEmitCount {
			return &invViolation{
				name: r.Name,
				seq:  sr.Seq,
				detail: fmt.Sprintf("step seq %d failed (%s) but emitted %d output(s) to %s (on_error_emit_count limit is %d)",
					sr.Seq, failure(sr), matched, sinkLabel(r), *r.OnErrorEmitCount),
			}
		}
	}
	seen := ev.seenEmits[idx]
	for _, o := range sr.Outputs {
		if !ruleMatchesSink(r, o.Sink) {
			continue
		}
		if r.Key != "" {
			vals := extractJSONPathValues(o.Data, r.Key)
			for _, val := range vals {
				ks := formatJSONKey(val)
				if ks == "" {
					continue
				}
				ev.ruleCases[idx]++
				ck := o.Sink + "\x00" + ks
				if prev, dup := seen[ck]; dup {
					return &invViolation{
						name: r.Name,
						seq:  sr.Seq,
						detail: fmt.Sprintf("duplicate emit on sink %q for key %s=%s (first emitted at step seq %d, again at step seq %d)",
							o.Sink, r.Key, ks, prev, sr.Seq),
					}
				}
				seen[ck] = sr.Seq
			}
		} else {
			ev.ruleCases[idx]++
			ck := o.Sink + "\x00" + string(o.Data)
			if prev, dup := seen[ck]; dup {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("duplicate emit on sink %q (first emitted at step seq %d, again at step seq %d)",
						o.Sink, prev, sr.Seq),
				}
			}
			seen[ck] = sr.Seq
		}
	}
	return nil
}

func (ev *declarativeEvaluator) checkNonNegative(idx int, r kconfig.InvariantRule, sr StepResult) *invViolation {
	field := r.Field
	if field == "" {
		return nil
	}
	for _, o := range sr.Outputs {
		if !ruleMatchesSink(r, o.Sink) {
			continue
		}
		for _, val := range extractJSONPathValues(o.Data, field) {
			num, ok := toFloat64(val)
			if !ok {
				continue
			}
			ev.ruleCases[idx]++
			if num < 0 {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("sink %q output field %s = %s is negative at step seq %d",
						o.Sink, field, formatJSONKey(val), sr.Seq),
				}
			}
		}
	}
	return nil
}

func (ev *declarativeEvaluator) checkConservationStep(idx int, r kconfig.InvariantRule, sr StepResult, stepFailed bool) *invViolation {
	if r.Field == "" {
		return nil
	}
	if r.Key != "" {
		// Accumulate per-key group deltas; validated at checkEnd.
		for _, o := range sr.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			keyVals := extractJSONPathValues(o.Data, r.Key)
			if len(keyVals) == 0 {
				continue
			}
			groupKey := formatJSONKey(keyVals[0])
			for _, dv := range extractJSONPathValues(o.Data, r.Field) {
				num, ok := toFloat64(dv)
				if !ok {
					continue
				}
				ev.groupSums[idx][groupKey] += num
				ev.groupSeqs[idx][groupKey] = sr.Seq
				ev.groupCount[idx][groupKey]++
				ev.ruleCases[idx]++
			}
		}
		return nil
	}
	if stepFailed {
		return nil
	}
	var sum float64
	count := 0
	for _, o := range sr.Outputs {
		if !ruleMatchesSink(r, o.Sink) {
			continue
		}
		for _, dv := range extractJSONPathValues(o.Data, r.Field) {
			num, ok := toFloat64(dv)
			if !ok {
				continue
			}
			sum += num
			count++
		}
	}
	ev.ruleCases[idx] += count
	if count > 0 && math.Abs(sum) > 1e-9 {
		return &invViolation{
			name: r.Name,
			seq:  sr.Seq,
			detail: fmt.Sprintf("conservation violated on %s field %s: sum of %d delta(s) = %g (want 0) at step seq %d",
				sinkLabel(r), r.Field, count, sum, sr.Seq),
		}
	}
	return nil
}

func (ev *declarativeEvaluator) checkConservationEnd(idx int, r kconfig.InvariantRule) *invViolation {
	// Check deterministically by smallest seq first.
	var best *invViolation
	for gk, sum := range ev.groupSums[idx] {
		if ev.groupCount[idx][gk] == 0 {
			continue
		}
		if math.Abs(sum) > 1e-9 {
			seq := ev.groupSeqs[idx][gk]
			v := &invViolation{
				name: r.Name,
				seq:  seq,
				detail: fmt.Sprintf("conservation violated on %s for %s=%s field %s: sum of %d delta(s) = %g (want 0)",
					sinkLabel(r), r.Key, gk, r.Field, ev.groupCount[idx][gk], sum),
			}
			if best == nil || v.seq < best.seq || (v.seq == best.seq && v.detail < best.detail) {
				best = v
			}
		}
	}
	return best
}

func (ev *declarativeEvaluator) checkAntiLobotomy(idx int, r kconfig.InvariantRule) *invViolation {
	if len(ev.baseline) == 0 {
		return nil
	}
	minRatio := r.MinRatioVsBaseline
	if minRatio == 0 {
		minRatio = 1.0
	}
	targets := r.TargetSinks()
	if len(targets) > 0 {
		for _, target := range targets {
			baseCount := countMatchingSink(ev.baseline, target)
			if baseCount == 0 {
				continue
			}
			ev.ruleCases[idx]++
			gotCount := countMatchingSink(ev.sinkCounts, target)
			ratio := float64(gotCount) / float64(baseCount)
			if ratio+1e-9 < minRatio {
				return &invViolation{
					name: r.Name,
					seq:  ev.lastSeq,
					detail: fmt.Sprintf("sink %q emitted %d output(s) vs baseline %d (ratio %.3f < min_ratio_vs_baseline %.3f)",
						target, gotCount, baseCount, ratio, minRatio),
				}
			}
		}
		return nil
	}
	totalBase, totalGot := 0, 0
	for _, c := range ev.baseline {
		totalBase += c
	}
	for _, c := range ev.sinkCounts {
		totalGot += c
	}
	if totalBase > 0 {
		ev.ruleCases[idx] = 1
		ratio := float64(totalGot) / float64(totalBase)
		if ratio+1e-9 < minRatio {
			return &invViolation{
				name: r.Name,
				seq:  ev.lastSeq,
				detail: fmt.Sprintf("emitted %d total output(s) vs baseline %d (ratio %.3f < min_ratio_vs_baseline %.3f)",
					totalGot, totalBase, ratio, minRatio),
			}
		}
	}
	return nil
}

func (ev *declarativeEvaluator) checkSometimesStep(idx int, r kconfig.InvariantRule, sr StepResult) {
	if matchSometimesStep(r, sr, ev.curInput) {
		ev.ruleCases[idx]++
	}
}

func (ev *declarativeEvaluator) checkEventuallyStep(idx int, r kconfig.InvariantRule, sr StepResult, stepIdx int) *invViolation {
	// Check if any already-open anchor exceeded its step or virtual-time window.
	for _, a := range ev.pendingAnchors[idx] {
		if reason := eventuallyExpiredReason(r, a, stepIdx, ev.curTimeNS, ev.curHasClock); reason != "" {
			ev.ruleCases[idx]++
			return &invViolation{
				name: r.Name,
				seq:  sr.Seq,
				detail: fmt.Sprintf("eventually %q triggered at step seq %d did not reach target %q (%s at step seq %d)",
					r.Anchor, a.seq, r.Target, reason, sr.Seq),
			}
		}
	}
	if matchRulePatternStep(r, r.Anchor, sr, ev.curInput) {
		ev.pendingAnchors[idx] = append(ev.pendingAnchors[idx], eventuallyAnchor{
			stepIdx:  stepIdx,
			seq:      sr.Seq,
			timeNS:   ev.curTimeNS,
			hasClock: ev.curHasClock,
		})
	}
	if len(ev.pendingAnchors[idx]) > 0 && matchRulePatternStep(r, r.Target, sr, ev.curInput) {
		ev.ruleCases[idx] += len(ev.pendingAnchors[idx])
		ev.pendingAnchors[idx] = nil
	}
	return nil
}

func (ev *declarativeEvaluator) checkEventuallyEnd(idx int, r kconfig.InvariantRule) *invViolation {
	if len(ev.pendingAnchors[idx]) == 0 {
		return nil
	}
	first := ev.pendingAnchors[idx][0]
	ev.ruleCases[idx] += len(ev.pendingAnchors[idx])
	return &invViolation{
		name: r.Name,
		seq:  first.seq,
		detail: fmt.Sprintf("eventually %q triggered at step seq %d never reached target %q before end of trace (%d unresolved)",
			r.Anchor, first.seq, r.Target, len(ev.pendingAnchors[idx])),
	}
}

func eventuallyExpiredReason(r kconfig.InvariantRule, a eventuallyAnchor, stepIdx int, curTimeNS int64, curHasClock bool) string {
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

func (ev *declarativeEvaluator) checkValueKeepStep(idx int, r kconfig.InvariantRule, sr StepResult) *invViolation {
	field := r.Field
	if field == "" {
		field = r.Expr
	}
	if field == "" {
		return nil
	}
	state := ev.valueKeep[idx]
	for _, o := range sr.Outputs {
		if !ruleMatchesSink(r, o.Sink) {
			continue
		}
		var groupKey string
		if r.Key != "" {
			keyVals := extractJSONPathValues(o.Data, r.Key)
			if len(keyVals) == 0 {
				continue
			}
			groupKey = formatJSONKey(keyVals[0])
			if groupKey == "" {
				continue
			}
		} else {
			if !json.Valid(o.Data) {
				continue
			}
			groupKey = "<global>"
		}
		fieldVals := extractJSONPathValues(o.Data, field)
		if len(fieldVals) == 0 {
			entry, exists := state[groupKey]
			if exists && r.OnceSet {
				ev.ruleCases[idx]++
				entry.hops = append(entry.hops, valueKeepHop{
					seq:     sr.Seq,
					sink:    o.Sink,
					present: false,
					value:   "<absent>",
				})
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("value_keep violated on %s field %s: became absent after being set to %s (lineage: %s)",
						formatValueKeepKeyLabel(r.Key, groupKey), field, entry.display, formatValueKeepLineage(entry.hops)),
				}
			}
			continue
		}
		ev.ruleCases[idx]++
		canon, disp := canonicalJSONValue(fieldVals[0])
		entry, exists := state[groupKey]
		if !exists {
			entry = &valueKeepEntry{
				canonical: canon,
				display:   disp,
				hops: []valueKeepHop{{
					seq:     sr.Seq,
					sink:    o.Sink,
					present: true,
					value:   disp,
				}},
			}
			state[groupKey] = entry
			if r.Value != "" && !valueMatchesExpected(fieldVals[0], disp, r.Value) {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("value_keep violated on %s field %s: expected %q, got %s (lineage: %s)",
						formatValueKeepKeyLabel(r.Key, groupKey), field, r.Value, disp, formatValueKeepLineage(entry.hops)),
				}
			}
			continue
		}
		entry.hops = append(entry.hops, valueKeepHop{
			seq:     sr.Seq,
			sink:    o.Sink,
			present: true,
			value:   disp,
		})
		if canon != entry.canonical {
			return &invViolation{
				name: r.Name,
				seq:  sr.Seq,
				detail: fmt.Sprintf("value_keep violated on %s field %s: silently mutated from %s to %s (lineage: %s)",
					formatValueKeepKeyLabel(r.Key, groupKey), field, entry.display, disp, formatValueKeepLineage(entry.hops)),
			}
		}
		if r.Value != "" && !valueMatchesExpected(fieldVals[0], disp, r.Value) {
			return &invViolation{
				name: r.Name,
				seq:  sr.Seq,
				detail: fmt.Sprintf("value_keep violated on %s field %s: expected %q, got %s (lineage: %s)",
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

func valueMatchesExpected(raw any, display string, expected string) bool {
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

// applyDeclarativeInvariants evaluates rules post-hoc against a Result (used by
// VerifyWith when ReplayFunc was not given Options.Invariants directly, or to
// enforce anti_lobotomy with per-variant baseline counts). It is idempotent if
// res already failed on an invariant or earlier error.
func applyDeclarativeInvariants(res *Result, rules []kconfig.InvariantRule, baseline map[string]int) {
	applyDeclarativeInvariantsWithJournal(res, rules, baseline, nil)
}

func applyDeclarativeInvariantsWithJournal(res *Result, rules []kconfig.InvariantRule, baseline map[string]int, j *journal.Journal) {
	if res == nil || len(rules) == 0 {
		return
	}
	res.Invariants = appendUniqueInvariantNames(res.Invariants, rules)
	if res.Status == StatusInvariantViolated || res.Status == StatusNondeterministic {
		return
	}
	prevStats := mapInvariantStats(res.InvariantStats)
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(j)

	ev := newDeclarativeEvaluator(rules, baseline)
	for i, sr := range res.Steps {
		if ctx, ok := stepCtxBySeq[sr.Seq]; ok {
			ev.observeStepContext(ctx.input, ctx.timeNS, ctx.hasClock)
		} else if i < len(stepCtxList) {
			ctx := stepCtxList[i]
			ev.observeStepContext(ctx.input, ctx.timeNS, ctx.hasClock)
		}
		if v := ev.checkStep(sr); v != nil {
			res.Steps = res.Steps[:i+1]
			res.Invariant = v.name
			res.set(StatusInvariantViolated, v.seq, v.detail)
			ev.attachStats(res)
			mergePreservedStats(res, prevStats, j != nil)
			return
		}
	}
	if !res.Passed() {
		ev.attachStats(res)
		mergePreservedStats(res, prevStats, j != nil)
		return
	}
	if v := ev.checkEnd(); v != nil {
		res.Invariant = v.name
		res.set(StatusInvariantViolated, v.seq, v.detail)
	}
	ev.attachStats(res)
	mergePreservedStats(res, prevStats, j != nil)
}

func mapInvariantStats(stats []InvariantStat) map[string]InvariantStat {
	if len(stats) == 0 {
		return nil
	}
	out := make(map[string]InvariantStat, len(stats))
	for _, s := range stats {
		out[s.Name] = s
	}
	return out
}

func mergePreservedStats(res *Result, prev map[string]InvariantStat, hadJournal bool) {
	if hadJournal || len(prev) == 0 || res == nil {
		return
	}
	for i, cur := range res.InvariantStats {
		if cur.Kind != kconfig.KindSometimes && cur.Kind != kconfig.KindEventually {
			continue
		}
		if old, ok := prev[cur.Name]; ok && cur.Cases == 0 && (old.Cases > 0 || old.Status == InvariantStatusViolated) {
			res.InvariantStats[i] = old
		}
	}
}

func appendUniqueInvariantNames(existing []string, rules []kconfig.InvariantRule) []string {
	seen := make(map[string]bool, len(existing))
	for _, n := range existing {
		seen[n] = true
	}
	for _, r := range rules {
		if r.Name != "" && !seen[r.Name] {
			seen[r.Name] = true
			existing = append(existing, r.Name)
		}
	}
	return existing
}

func ruleMatchesSink(r kconfig.InvariantRule, sink string) bool {
	targets := r.TargetSinks()
	if len(targets) == 0 {
		return true
	}
	for _, t := range targets {
		if sinkMatchesTarget(sink, t) {
			return true
		}
	}
	return false
}

func sinkMatchesTarget(sink, target string) bool {
	if sink == target {
		return true
	}
	// If target has no driver prefix (e.g. "events_charged_in_advance"),
	// also match "<driver>:events_charged_in_advance".
	if !strings.Contains(target, ":") && strings.HasSuffix(sink, ":"+target) {
		return true
	}
	return false
}

func countMatchingSink(counts map[string]int, target string) int {
	total := 0
	for sink, n := range counts {
		if sinkMatchesTarget(sink, target) {
			total += n
		}
	}
	return total
}

func sinkLabel(r kconfig.InvariantRule) string {
	targets := r.TargetSinks()
	if len(targets) == 0 {
		return "any sink"
	}
	if len(targets) == 1 {
		return fmt.Sprintf("sink %q", targets[0])
	}
	return fmt.Sprintf("sinks %v", targets)
}

type jpStep struct {
	key      string
	isIndex  bool
	wildcard bool
	index    int
}

func parseJSONPath(path string) []jpStep {
	p := strings.TrimSpace(path)
	p = strings.TrimPrefix(p, "$")
	p = strings.TrimPrefix(p, ".")
	if p == "" {
		return nil
	}
	var steps []jpStep
	i := 0
	for i < len(p) {
		if p[i] == '.' {
			i++
			continue
		}
		if p[i] == '[' {
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				break
			}
			inner := strings.TrimSpace(p[i+1 : i+end])
			if inner == "*" {
				steps = append(steps, jpStep{isIndex: true, wildcard: true})
			} else if idx, err := strconv.Atoi(inner); err == nil {
				steps = append(steps, jpStep{isIndex: true, index: idx})
			} else {
				inner = strings.Trim(inner, `"'`)
				steps = append(steps, jpStep{key: inner})
			}
			i += end + 1
			continue
		}
		j := i
		for j < len(p) && p[j] != '.' && p[j] != '[' {
			j++
		}
		if j > i {
			steps = append(steps, jpStep{key: p[i:j]})
		}
		i = j
	}
	return steps
}

// extractJSONPathValues extracts all values matching path from a JSON payload.
// Supports $.a.b, a.b, $.arr[0].x, and $.arr[*].x.
func extractJSONPathValues(data []byte, path string) []any {
	steps := parseJSONPath(path)
	if len(steps) == 0 || len(data) == 0 {
		return nil
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	cur := []any{root}
	for _, st := range steps {
		var next []any
		for _, node := range cur {
			if st.isIndex {
				arr, ok := node.([]any)
				if !ok {
					continue
				}
				if st.wildcard {
					next = append(next, arr...)
				} else if st.index >= 0 && st.index < len(arr) {
					next = append(next, arr[st.index])
				}
			} else {
				m, ok := node.(map[string]any)
				if !ok {
					continue
				}
				if v, exists := m[st.key]; exists {
					next = append(next, v)
				}
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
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

// baselineForJournal extracts recorded output counts per sink from j.
func baselineForJournal(j *journal.Journal) map[string]int {
	counts := map[string]int{}
	if j == nil {
		return counts
	}
	for _, r := range j.Records {
		if r.Type == journal.TypeOutput {
			counts[r.Sink]++
		}
	}
	return counts
}

// EvalInvariants evaluates declarative invariant rules against res and returns
// the updated Result (non-mutating copy if violated? No, evaluates in place
// matching applyDeclarativeInvariants). Exposed for callers inspecting Results.
func EvalInvariants(res *Result, rules []kconfig.InvariantRule, baseline map[string]int) {
	applyDeclarativeInvariants(res, rules, baseline)
}

// CheckRules evaluates declarative invariant rules across journals using
// replayFn, reporting vacuity/exercised stats on clean runs and (when
// opts.Mutate is true) running targeted synthetic corruptions per rule kind to
// confirm each rule flips to "caught" rather than staying "blind".
func CheckRules(journals []*journal.Journal, rules []kconfig.InvariantRule, replayFn ReplayFunc, opts RuleCheckOptions) (*RuleCheckReport, error) {
	for i, r := range rules {
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("kavach: invariant[%d]: %w", i, err)
		}
	}
	if replayFn == nil {
		return nil, errors.New("kavach: CheckRules requires a non-nil replayFn")
	}

	type cleanRun struct {
		j        *journal.Journal
		res      *Result
		baseline map[string]int
	}
	cleanRuns := make([]cleanRun, len(journals))
	for i, j := range journals {
		res, err := replayFn(j)
		if err != nil {
			return nil, fmt.Errorf("kavach: replay journal %d: %w", i, err)
		}
		if res == nil {
			return nil, fmt.Errorf("kavach: replay journal %d returned nil result", i)
		}
		cleanRuns[i] = cleanRun{
			j:        j,
			res:      res,
			baseline: baselineForJournal(j),
		}
	}

	report := &RuleCheckReport{
		Passed: true,
		Rules:  make([]RuleCheckResult, len(rules)),
	}

	var holdsCount, vacuousCount, failCleanCount, blindCount int
	for idx, r := range rules {
		rr := RuleCheckResult{
			Name: r.Name,
			Kind: r.Kind,
		}
		totalCases := 0
		totalSteps := 0
		failsClean := false
		sawHolds := false
		sawReplayFail := false
		var failDetail string

		for _, cr := range cleanRuns {
			totalSteps += len(cr.res.Steps)
			if !cr.res.Passed() && cr.res.Status != StatusInvariantViolated {
				sawReplayFail = true
			}
			st := evalSingleRuleOnResult(r, cr.res, cr.baseline, cr.j)
			totalCases += st.Cases
			switch st.Status {
			case InvariantStatusViolated:
				if !failsClean {
					failsClean = true
					failDetail = st.Detail
				}
			case InvariantStatusHolds:
				sawHolds = true
			}
		}

		rr.Cases = totalCases
		switch {
		case failsClean:
			rr.Status = "fails-clean"
			rr.Detail = failDetail
			failCleanCount++
		case len(cleanRuns) == 0:
			rr.Status = "unevaluated"
			rr.Detail = "no journals provided"
		case r.Kind == kconfig.KindSometimes:
			if totalCases > 0 {
				rr.Status = InvariantStatusHolds
				holdsCount++
			} else if totalSteps > 0 {
				rr.Status = InvariantStatusNotExercised
				rr.Detail = fmt.Sprintf("sometimes condition never matched across %d step(s)", totalSteps)
				vacuousCount++
			} else {
				rr.Status = "unevaluated"
				rr.Detail = "no steps replayed"
			}
		case sawHolds || totalCases > 0:
			rr.Status = InvariantStatusHolds
			holdsCount++
		case sawReplayFail && totalSteps == 0:
			rr.Status = "unevaluated"
			rr.Detail = "replay failed before any step completed"
		default:
			rr.Status = InvariantStatusVacuous
			rr.Detail = fmt.Sprintf("rule evaluated 0 cases across %d step(s)", totalSteps)
			vacuousCount++
		}

		if opts.Mutate {
			if rr.Status == "fails-clean" || rr.Status == "unevaluated" {
				rr.MutationStatus = "skipped"
			} else {
				caught := false
				var caughtDetail string
				for _, cr := range cleanRuns {
					mutRes, mutJ, applied := corruptForRule(r, cr.res, cr.j, cr.baseline)
					if !applied {
						continue
					}
					mutStat := evalSingleRuleOnResult(r, mutRes, cr.baseline, mutJ)
					if r.Kind == kconfig.KindSometimes {
						if rr.Status == InvariantStatusHolds && mutStat.Status == InvariantStatusNotExercised {
							caught = true
							caughtDetail = "removed matching target; rule flipped from holds to not_exercised"
							break
						}
					} else if mutStat.Status == InvariantStatusViolated {
						caught = true
						caughtDetail = mutStat.Detail
						break
					}
				}
				if caught {
					rr.MutationStatus = "caught"
					rr.MutationDetail = caughtDetail
				} else {
					rr.MutationStatus = "blind"
					rr.MutationDetail = fmt.Sprintf("synthetic corruption for %s did not trigger rule %q", r.Kind, r.Name)
					blindCount++
				}
			}
		}

		rr.Passed = true
		switch rr.Status {
		case "fails-clean", "unevaluated":
			rr.Passed = false
		case InvariantStatusVacuous, InvariantStatusNotExercised:
			if opts.StrictVacuous {
				rr.Passed = false
			}
		}
		if opts.Mutate && rr.MutationStatus == "blind" {
			rr.Passed = false
		}
		if !rr.Passed {
			report.Passed = false
		}
		report.Rules[idx] = rr
	}

	report.Summary = fmt.Sprintf("%d rule(s): %d holds, %d vacuous/not_exercised, %d fails-clean",
		len(rules), holdsCount, vacuousCount, failCleanCount)
	if opts.Mutate {
		report.Summary += fmt.Sprintf(", %d blind", blindCount)
	}
	return report, nil
}

func evalSingleRuleOnResult(r kconfig.InvariantRule, res *Result, baseline map[string]int, j *journal.Journal) InvariantStat {
	ev := newDeclarativeEvaluator([]kconfig.InvariantRule{r}, baseline)
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(j)
	for i, sr := range res.Steps {
		if ctx, ok := stepCtxBySeq[sr.Seq]; ok {
			ev.observeStepContext(ctx.input, ctx.timeNS, ctx.hasClock)
		} else if i < len(stepCtxList) {
			ctx := stepCtxList[i]
			ev.observeStepContext(ctx.input, ctx.timeNS, ctx.hasClock)
		}
		if v := ev.checkStep(sr); v != nil {
			ev.markViolated(0, v)
			return ev.stats()[0]
		}
	}
	if res.Passed() {
		if v := ev.checkEnd(); v != nil {
			ev.markViolated(0, v)
		}
	}
	return ev.stats()[0]
}

type stepContext struct {
	input    *kavach.Input
	timeNS   int64
	hasClock bool
}

func extractJournalStepContexts(j *journal.Journal) (map[uint64]stepContext, []stepContext) {
	if j == nil {
		return nil, nil
	}
	recs := j.Records
	if j.Header.Meta.Start == journal.StartSnapshot && len(recs) > 0 {
		recs = recs[1:]
	}
	steps, err := splitSteps(recs)
	if err != nil {
		return nil, nil
	}
	bySeq := make(map[uint64]stepContext, len(steps))
	list := make([]stepContext, len(steps))
	var lastClock int64
	seenClock := false
	for i, st := range steps {
		for _, r := range st.reads {
			if r.Type == journal.TypeClock {
				lastClock = r.UnixNanos
				seenClock = true
			}
		}
		in := &kavach.Input{
			Source:   st.input.Source,
			Position: st.input.Position,
			Data:     st.input.Data,
		}
		ctx := stepContext{
			input:    in,
			timeNS:   lastClock,
			hasClock: seenClock,
		}
		bySeq[st.input.Seq] = ctx
		list[i] = ctx
	}
	return bySeq, list
}

// --- Pattern matching for sometimes and eventually ---

func matchSometimesStep(r kconfig.InvariantRule, sr StepResult, in *kavach.Input) bool {
	if r.Match != "" {
		return matchRulePatternStep(r, r.Match, sr, in)
	}
	if r.Expr != "" {
		return matchRulePatternStep(r, r.Expr, sr, in)
	}
	if r.Field != "" {
		for _, o := range sr.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if matchFieldAndValue(o.Data, r.Field, r.Value) {
				return true
			}
		}
		if len(r.TargetSinks()) == 0 && in != nil && matchFieldAndValue(in.Data, r.Field, r.Value) {
			return true
		}
		return false
	}
	if r.Target != "" {
		return matchRulePatternStep(r, r.Target, sr, in)
	}
	if len(r.TargetSinks()) > 0 {
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) {
				return true
			}
		}
	}
	return false
}

func matchSometimesOutput(r kconfig.InvariantRule, o kavach.Output) bool {
	if !ruleMatchesSink(r, o.Sink) {
		return false
	}
	switch {
	case r.Match != "":
		return matchExpr(r.Match, o.Sink, o.Data, false)
	case r.Expr != "":
		return matchExpr(r.Expr, o.Sink, o.Data, false)
	case r.Field != "":
		return matchFieldAndValue(o.Data, r.Field, r.Value)
	case r.Target != "":
		return matchExpr(r.Target, o.Sink, o.Data, false)
	default:
		return len(r.TargetSinks()) > 0
	}
}

func matchFieldAndValue(data []byte, field, expected string) bool {
	vals := extractJSONPathValues(data, field)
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

func matchRulePatternStep(r kconfig.InvariantRule, pattern string, sr StepResult, in *kavach.Input) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	hasInputPrefix := strings.HasPrefix(pattern, "input:")
	hasOutputPrefix := strings.HasPrefix(pattern, "output:")

	if !hasInputPrefix {
		for _, o := range sr.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if matchExpr(pattern, o.Sink, o.Data, false) {
				return true
			}
		}
	}
	if !hasOutputPrefix && in != nil {
		if matchExpr(pattern, in.Source, in.Data, true) {
			return true
		}
	}
	return false
}

func matchRulePatternOutput(r kconfig.InvariantRule, pattern string, o kavach.Output) bool {
	if !ruleMatchesSink(r, o.Sink) {
		return false
	}
	return matchExpr(pattern, o.Sink, o.Data, false)
}

func matchExpr(expr string, sink string, data []byte, isInput bool) bool {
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
		return sinkMatchesTarget(sink, strings.TrimPrefix(expr, "sink:"))
	}

	if lhs, op, rhs, ok := splitComparisonExpr(expr); ok {
		vals := extractJSONPathValues(data, lhs)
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
		vals := extractJSONPathValues(data, expr)
		for _, v := range vals {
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

	if !isInput && !strings.ContainsAny(expr, " \t=<>!$") && sinkMatchesTarget(sink, expr) {
		return true
	}
	if !strings.ContainsAny(expr, " \t=<>!") {
		for _, v := range extractJSONPathValues(data, expr) {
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

// --- Synthetic corruption helpers for CheckRules(Mutate: true) ---

func corruptForRule(r kconfig.InvariantRule, res *Result, j *journal.Journal, baseline map[string]int) (*Result, *journal.Journal, bool) {
	mutRes := cloneResultForMutation(res)
	mutJ := cloneJournalForMutation(j)

	switch r.Kind {
	case kconfig.KindAtMostOnceEmit:
		for si := range mutRes.Steps {
			for oi, o := range mutRes.Steps[si].Outputs {
				if !ruleMatchesSink(r, o.Sink) {
					continue
				}
				dup := kavach.Output{Sink: o.Sink, Data: clone(o.Data)}
				outs := make([]kavach.Output, 0, len(mutRes.Steps[si].Outputs)+1)
				outs = append(outs, mutRes.Steps[si].Outputs[:oi+1]...)
				outs = append(outs, dup)
				outs = append(outs, mutRes.Steps[si].Outputs[oi+1:]...)
				mutRes.Steps[si].Outputs = outs
				return mutRes, mutJ, true
			}
		}
		return mutRes, mutJ, false

	case kconfig.KindNonNegative:
		for si := range mutRes.Steps {
			for oi, o := range mutRes.Steps[si].Outputs {
				if !ruleMatchesSink(r, o.Sink) {
					continue
				}
				mutated, ok := mutateJSONPathInBytes(o.Data, r.Field, func(v any) (any, bool) {
					if _, isNum := toFloat64(v); !isNum {
						return nil, false
					}
					if _, isStr := v.(string); isStr {
						return "-1", true
					}
					return json.Number("-1"), true
				})
				if ok {
					mutRes.Steps[si].Outputs[oi].Data = mutated
					return mutRes, mutJ, true
				}
			}
		}
		return mutRes, mutJ, false

	case kconfig.KindConservation:
		for si := range mutRes.Steps {
			for oi, o := range mutRes.Steps[si].Outputs {
				if !ruleMatchesSink(r, o.Sink) {
					continue
				}
				if r.Key != "" && len(extractJSONPathValues(o.Data, r.Key)) == 0 {
					continue
				}
				mutated, ok := mutateJSONPathInBytes(o.Data, r.Field, func(v any) (any, bool) {
					f, isNum := toFloat64(v)
					if !isNum {
						return nil, false
					}
					next := strconv.FormatFloat(f+1, 'f', -1, 64)
					if _, isStr := v.(string); isStr {
						return next, true
					}
					return json.Number(next), true
				})
				if ok {
					mutRes.Steps[si].Outputs[oi].Data = mutated
					return mutRes, mutJ, true
				}
			}
		}
		return mutRes, mutJ, false

	case kconfig.KindAntiLobotomy:
		if len(baseline) == 0 {
			return mutRes, mutJ, false
		}
		dropped := false
		for si := range mutRes.Steps {
			kept := mutRes.Steps[si].Outputs[:0]
			for _, o := range mutRes.Steps[si].Outputs {
				if ruleMatchesSink(r, o.Sink) {
					dropped = true
					continue
				}
				kept = append(kept, o)
			}
			mutRes.Steps[si].Outputs = kept
		}
		return mutRes, mutJ, dropped

	case kconfig.KindValueKeep:
		field := r.Field
		if field == "" {
			field = r.Expr
		}
		type loc struct{ si, oi int }
		hits := map[string][]loc{}
		var order []string
		for si := range mutRes.Steps {
			for oi, o := range mutRes.Steps[si].Outputs {
				if !ruleMatchesSink(r, o.Sink) {
					continue
				}
				var gk string
				if r.Key != "" {
					kvs := extractJSONPathValues(o.Data, r.Key)
					if len(kvs) == 0 {
						continue
					}
					gk = formatJSONKey(kvs[0])
					if gk == "" {
						continue
					}
				} else {
					if !json.Valid(o.Data) {
						continue
					}
					gk = "<global>"
				}
				if len(extractJSONPathValues(o.Data, field)) == 0 {
					continue
				}
				if _, seen := hits[gk]; !seen {
					order = append(order, gk)
				}
				hits[gk] = append(hits[gk], loc{si, oi})
			}
		}
		if len(order) == 0 {
			return mutRes, mutJ, false
		}
		for _, gk := range order {
			if len(hits[gk]) >= 2 {
				target := hits[gk][len(hits[gk])-1]
				o := mutRes.Steps[target.si].Outputs[target.oi]
				if mutated, ok := mutateJSONPathInBytes(o.Data, field, corruptValueForKeep); ok {
					mutRes.Steps[target.si].Outputs[target.oi].Data = mutated
					return mutRes, mutJ, true
				}
			}
		}
		// Single-hop key: mutate in place when Value is pinned, otherwise
		// append a synthetic second hop with a mutated field value.
		first := hits[order[0]][0]
		o := mutRes.Steps[first.si].Outputs[first.oi]
		mutated, ok := mutateJSONPathInBytes(o.Data, field, corruptValueForKeep)
		if !ok {
			return mutRes, mutJ, false
		}
		if r.Value != "" {
			mutRes.Steps[first.si].Outputs[first.oi].Data = mutated
			return mutRes, mutJ, true
		}
		nextSeq := uint64(len(mutRes.Steps) + 1)
		if len(mutRes.Steps) > 0 {
			nextSeq = mutRes.Steps[len(mutRes.Steps)-1].Seq + 1
		}
		mutRes.Steps = append(mutRes.Steps, StepResult{
			Seq:     nextSeq,
			Outputs: []kavach.Output{{Sink: o.Sink, Data: mutated}},
		})
		return mutRes, mutJ, true

	case kconfig.KindEventually:
		if !corruptRemovePattern(r, r.Target, r.Anchor, mutRes, mutJ) {
			return mutRes, mutJ, false
		}
		return mutRes, mutJ, true

	case kconfig.KindSometimes:
		changed := false
		for si := range mutRes.Steps {
			kept := mutRes.Steps[si].Outputs[:0]
			for _, o := range mutRes.Steps[si].Outputs {
				if matchSometimesOutput(r, o) {
					changed = true
					continue
				}
				kept = append(kept, o)
			}
			mutRes.Steps[si].Outputs = kept
		}
		if mutJ != nil && len(r.TargetSinks()) == 0 {
			pat := r.Match
			if pat == "" {
				pat = r.Expr
			}
			if pat == "" {
				pat = r.Target
			}
			if pat != "" {
				for idx := range mutJ.Records {
					rec := &mutJ.Records[idx]
					if rec.Type == journal.TypeInput && matchExpr(pat, rec.Source, rec.Data, true) {
						rec.Data = stripPatternFromBytes(rec.Data, pat)
						changed = true
					}
				}
			} else if r.Field != "" {
				for idx := range mutJ.Records {
					rec := &mutJ.Records[idx]
					if rec.Type == journal.TypeInput && matchFieldAndValue(rec.Data, r.Field, r.Value) {
						rec.Data = deleteJSONPathInBytes(rec.Data, r.Field)
						changed = true
					}
				}
			}
		}
		return mutRes, mutJ, changed
	}
	return mutRes, mutJ, false
}

func corruptValueForKeep(v any) (any, bool) {
	if s, ok := v.(string); ok && s == "__kavach_mutated__" {
		return "__kavach_mutated_2__", true
	}
	return "__kavach_mutated__", true
}

func corruptRemovePattern(r kconfig.InvariantRule, targetPat, anchorPat string, mutRes *Result, mutJ *journal.Journal) bool {
	changed := false
	for si := range mutRes.Steps {
		kept := make([]kavach.Output, 0, len(mutRes.Steps[si].Outputs))
		for _, o := range mutRes.Steps[si].Outputs {
			if matchRulePatternOutput(r, targetPat, o) {
				if !matchRulePatternOutput(r, anchorPat, o) {
					changed = true
					continue
				}
				o.Data = stripPatternFromBytes(o.Data, targetPat)
				changed = true
			}
			kept = append(kept, o)
		}
		mutRes.Steps[si].Outputs = kept
	}
	if mutJ != nil {
		for idx := range mutJ.Records {
			rec := &mutJ.Records[idx]
			if rec.Type == journal.TypeInput && matchExpr(targetPat, rec.Source, rec.Data, true) && !matchExpr(anchorPat, rec.Source, rec.Data, true) {
				rec.Data = stripPatternFromBytes(rec.Data, targetPat)
				changed = true
			}
		}
	}
	return changed
}

func stripPatternFromBytes(data []byte, pat string) []byte {
	p := strings.TrimSpace(pat)
	p = strings.TrimPrefix(p, "input:")
	p = strings.TrimPrefix(p, "output:")
	p = strings.TrimSpace(p)
	if clauses := splitLogicalExpr(p, "&&"); len(clauses) > 1 {
		out := clone(data)
		for _, cl := range clauses {
			out = stripPatternFromBytes(out, cl)
		}
		return out
	}
	if lhs, _, _, ok := splitComparisonExpr(p); ok {
		return deleteJSONPathInBytes(data, lhs)
	}
	if strings.HasPrefix(p, "$.") || strings.HasPrefix(p, "$[") {
		return deleteJSONPathInBytes(data, p)
	}
	if bytes.Contains(data, []byte(p)) {
		return bytes.ReplaceAll(data, []byte(p), []byte("__kavach_removed__"))
	}
	return []byte("{}")
}

func mutateJSONPathInBytes(data []byte, path string, fn func(any) (any, bool)) ([]byte, bool) {
	steps := parseJSONPath(path)
	if len(steps) == 0 || len(data) == 0 {
		return nil, false
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, false
	}
	next, changed := mutateJSONNode(root, steps, fn)
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(next)
	if err != nil {
		return nil, false
	}
	return out, true
}

func mutateJSONNode(node any, steps []jpStep, fn func(any) (any, bool)) (any, bool) {
	if len(steps) == 0 {
		return fn(node)
	}
	st := steps[0]
	rest := steps[1:]
	if st.isIndex {
		arr, ok := node.([]any)
		if !ok {
			return node, false
		}
		if st.wildcard {
			for i := range arr {
				if next, changed := mutateJSONNode(arr[i], rest, fn); changed {
					arr[i] = next
					return arr, true
				}
			}
			return arr, false
		}
		if st.index >= 0 && st.index < len(arr) {
			if next, changed := mutateJSONNode(arr[st.index], rest, fn); changed {
				arr[st.index] = next
				return arr, true
			}
		}
		return arr, false
	}
	m, ok := node.(map[string]any)
	if !ok {
		return node, false
	}
	child, exists := m[st.key]
	if !exists {
		return node, false
	}
	next, changed := mutateJSONNode(child, rest, fn)
	if !changed {
		return node, false
	}
	m[st.key] = next
	return m, true
}

func deleteJSONPathInBytes(data []byte, path string) []byte {
	steps := parseJSONPath(path)
	if len(steps) == 0 || len(data) == 0 {
		return clone(data)
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return clone(data)
	}
	next, changed := deleteJSONNode(root, steps)
	if !changed {
		return clone(data)
	}
	out, err := json.Marshal(next)
	if err != nil {
		return clone(data)
	}
	return out
}

func deleteJSONNode(node any, steps []jpStep) (any, bool) {
	if len(steps) == 0 {
		return node, false
	}
	st := steps[0]
	rest := steps[1:]
	if len(rest) == 0 && !st.isIndex {
		m, ok := node.(map[string]any)
		if !ok {
			return node, false
		}
		if _, exists := m[st.key]; exists {
			delete(m, st.key)
			return m, true
		}
		return node, false
	}
	if st.isIndex {
		arr, ok := node.([]any)
		if !ok {
			return node, false
		}
		if st.wildcard {
			changed := false
			for i := range arr {
				if next, ok := deleteJSONNode(arr[i], rest); ok {
					arr[i] = next
					changed = true
				}
			}
			return arr, changed
		}
		if st.index >= 0 && st.index < len(arr) {
			if next, ok := deleteJSONNode(arr[st.index], rest); ok {
				arr[st.index] = next
				return arr, true
			}
		}
		return arr, false
	}
	m, ok := node.(map[string]any)
	if !ok {
		return node, false
	}
	child, exists := m[st.key]
	if !exists {
		return node, false
	}
	next, changed := deleteJSONNode(child, rest)
	if !changed {
		return node, false
	}
	m[st.key] = next
	return m, true
}

func cloneResultForMutation(res *Result) *Result {
	if res == nil {
		return nil
	}
	out := *res
	if res.Seq != nil {
		s := *res.Seq
		out.Seq = &s
	}
	out.Steps = make([]StepResult, len(res.Steps))
	for i, sr := range res.Steps {
		cp := sr
		cp.Outputs = make([]kavach.Output, len(sr.Outputs))
		for k, o := range sr.Outputs {
			cp.Outputs[k] = kavach.Output{Sink: o.Sink, Data: clone(o.Data)}
		}
		out.Steps[i] = cp
	}
	return &out
}

func cloneJournalForMutation(j *journal.Journal) *journal.Journal {
	if j == nil {
		return nil
	}
	cp := *j
	cp.Records = make([]journal.Record, len(j.Records))
	for i, r := range j.Records {
		rc := r
		rc.Data = clone(r.Data)
		rc.Request = clone(r.Request)
		rc.Response = clone(r.Response)
		rc.Value = clone(r.Value)
		cp.Records[i] = rc
	}
	return &cp
}

// OutputSliceToMap is a small helper unused externally; keep kavach import used
// directly via StepResult.Outputs.
var _ = kavach.Output{}
