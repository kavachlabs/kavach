package replay

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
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
	InvariantStatusSkipped      = "skipped"
)

// Retry fault domains distinguishing in-process retries from rebalance
// redeliveries and upstream broker duplicates (v0.5 §5.1).
const (
	RetryDomainInProcess       = "in_process_retry"
	RetryDomainRebalance       = "rebalance_redelivery"
	RetryDomainBrokerDuplicate = "broker_duplicate"
)

// Static consistency lint warning codes emitted on RuleCheckReport.LintWarnings.
const (
	LintSinkSemanticsConflict = "sink_semantics_conflict"
	LintSagaEarlyEmitConflict = "saga_early_emit_conflict"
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

// RuleLintWarning records a static consistency lint warning between declared
// sink delivery metadata and invariant rules (v0.5 §5.1).
type RuleLintWarning struct {
	Code    string `json:"code"`
	Rule    string `json:"rule"`
	Sink    string `json:"sink,omitempty"`
	Message string `json:"message"`
}

// SinkPayloadDivergence records a non_idempotent_duplicate where an idempotent
// sink emitted two different canonical JSON payloads for the same dedup key.
type SinkPayloadDivergence struct {
	Sink          string `json:"sink"`
	DedupKey      string `json:"dedup_key"`
	KeyValue      string `json:"key_value"`
	FirstSeq      uint64 `json:"first_seq"`
	SecondSeq     uint64 `json:"second_seq"`
	FirstPayload  string `json:"first_payload,omitempty"`
	SecondPayload string `json:"second_payload,omitempty"`
	Detail        string `json:"detail"`
}

// RuleCheckOptions configures CheckRules.
type RuleCheckOptions struct {
	Mutate        bool
	StrictVacuous bool
	Sinks         map[string]kconfig.SinkSpec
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
	Passed       bool              `json:"passed"`
	Rules        []RuleCheckResult `json:"rules"`
	LintWarnings []RuleLintWarning `json:"lint_warnings,omitempty"`
	Summary      string            `json:"summary"`
}

// resolveInvariantsAndSinks loads rules and sink specs from path (if non-empty)
// and merges any inline rules and sinks, validating all of them.
func resolveInvariantsAndSinks(
	path string,
	inlineRules []kconfig.InvariantRule,
	inlineSinks map[string]kconfig.SinkSpec,
) ([]kconfig.InvariantRule, map[string]kconfig.SinkSpec, error) {
	var rules []kconfig.InvariantRule
	var sinks map[string]kconfig.SinkSpec
	if path != "" {
		f, err := kconfig.LoadInvariants(path)
		if err != nil {
			return nil, nil, fmt.Errorf("kavach: loading invariants %s: %w", path, err)
		}
		rules = append(rules, f.Invariants...)
		if len(f.Sinks) > 0 {
			sinks = make(map[string]kconfig.SinkSpec, len(f.Sinks)+len(inlineSinks))
			for k, v := range f.Sinks {
				sinks[k] = v
			}
		}
	}
	for i, r := range inlineRules {
		if err := r.Validate(); err != nil {
			return nil, nil, fmt.Errorf("kavach: inline invariant[%d]: %w", i, err)
		}
		rules = append(rules, r)
	}
	if len(inlineSinks) > 0 {
		if sinks == nil {
			sinks = make(map[string]kconfig.SinkSpec, len(inlineSinks))
		}
		for name, spec := range inlineSinks {
			if strings.TrimSpace(name) == "" {
				return nil, nil, fmt.Errorf("kavach: inline sink name must not be empty")
			}
			if err := spec.Validate(); err != nil {
				return nil, nil, fmt.Errorf("kavach: inline sink %q: %w", name, err)
			}
			sinks[name] = spec
		}
	}
	return rules, sinks, nil
}

// resolveInvariantRules loads rules from path (if non-empty) and appends any
// inline rules, validating all of them.
func resolveInvariantRules(path string, inline []kconfig.InvariantRule) ([]kconfig.InvariantRule, error) {
	rules, _, err := resolveInvariantsAndSinks(path, inline, nil)
	return rules, err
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

type emitRecord struct {
	seq   uint64
	epoch int
}

type causalTraceState struct {
	beforeSeen       bool
	beforeSeq        uint64
	beforeIdx        int
	firstAfterSeen   bool
	firstAfterTarget string
	firstAfterSeq    uint64
	firstAfterIdx    int
}

type offsetPartitionKey struct {
	topic     string
	partition int32
}

func (k offsetPartitionKey) String() string {
	return fmt.Sprintf("%q:%d", k.topic, k.partition)
}

type offsetPartitionState struct {
	delivered       map[int64]bool
	hasDelivered    bool
	maxDelivered    int64
	failedOffsets   map[int64]bool
	resolvedDLQ     map[int64]bool
	committedOffset int64
	hasCommitted    bool
	paused          bool
	hasSeek         bool
	seekOffset      int64
	rebalanced      bool
}

func newOffsetPartitionState() *offsetPartitionState {
	return &offsetPartitionState{
		delivered:     map[int64]bool{},
		failedOffsets: map[int64]bool{},
		resolvedDLQ:   map[int64]bool{},
	}
}

type payloadSeen struct {
	seq       uint64
	canonical string
}

type declarativeEvaluator struct {
	rules    []kconfig.InvariantRule
	baseline map[string]int
	domain   string

	// Per-rule state indexed by rule position.
	seenEmits                []map[string]emitRecord // for at_most_once_emit: (sink + "\x00" + key) -> last emit
	groupSums                []map[string]float64
	groupSeqs                []map[string]uint64
	groupCount               []map[string]int
	pendingAnchors           [][]eventuallyAnchor
	valueKeep                []map[string]*valueKeepEntry
	causalTrace              []map[string]*causalTraceState
	causalPausedBeforeDone   []bool
	offsetState              []map[offsetPartitionKey]*offsetPartitionState
	atLeastOncePayloads      []map[string]payloadSeen
	atLeastOnceEmittedKeys   []map[string]bool
	atLeastOnceEmittedInputs []map[string]bool
	ruleCases                []int
	ruleStatus               []string
	ruleDetail               []string
	sinkCounts               map[string]int
	pausedParts              map[offsetPartitionKey]bool
	lastSeq                  uint64
	stepsSeen                int
	epoch                    int
	sawExplicitRebalance     bool
	hasExplicitRebalance     bool

	curInput    *kavach.Input
	curTimeNS   int64
	curHasClock bool
	seenClock   bool
}

func newDeclarativeEvaluator(rules []kconfig.InvariantRule, baseline map[string]int) *declarativeEvaluator {
	return newDeclarativeEvaluatorWithDomain(rules, baseline, "")
}

func newDeclarativeEvaluatorWithDomain(rules []kconfig.InvariantRule, baseline map[string]int, domain string) *declarativeEvaluator {
	if len(rules) == 0 {
		return nil
	}
	n := len(rules)
	ev := &declarativeEvaluator{
		rules:                    rules,
		baseline:                 baseline,
		domain:                   domain,
		seenEmits:                make([]map[string]emitRecord, n),
		groupSums:                make([]map[string]float64, n),
		groupSeqs:                make([]map[string]uint64, n),
		groupCount:               make([]map[string]int, n),
		pendingAnchors:           make([][]eventuallyAnchor, n),
		valueKeep:                make([]map[string]*valueKeepEntry, n),
		causalTrace:              make([]map[string]*causalTraceState, n),
		causalPausedBeforeDone:   make([]bool, n),
		offsetState:              make([]map[offsetPartitionKey]*offsetPartitionState, n),
		atLeastOncePayloads:      make([]map[string]payloadSeen, n),
		atLeastOnceEmittedKeys:   make([]map[string]bool, n),
		atLeastOnceEmittedInputs: make([]map[string]bool, n),
		ruleCases:                make([]int, n),
		ruleStatus:               make([]string, n),
		ruleDetail:               make([]string, n),
		sinkCounts:               map[string]int{},
		pausedParts:              map[offsetPartitionKey]bool{},
	}
	for i, r := range rules {
		switch r.Kind {
		case kconfig.KindAtMostOnceEmit:
			ev.seenEmits[i] = map[string]emitRecord{}
		case kconfig.KindConservation:
			if r.Key != "" {
				ev.groupSums[i] = map[string]float64{}
				ev.groupSeqs[i] = map[string]uint64{}
				ev.groupCount[i] = map[string]int{}
			}
		case kconfig.KindValueKeep:
			ev.valueKeep[i] = map[string]*valueKeepEntry{}
		case kconfig.KindCausalOrder:
			if r.EffectiveScope() == kconfig.ScopeTrace {
				ev.causalTrace[i] = map[string]*causalTraceState{}
			}
		case kconfig.KindOffsetSafety:
			ev.offsetState[i] = map[offsetPartitionKey]*offsetPartitionState{}
		case kconfig.KindAtLeastOnceEmit:
			ev.atLeastOncePayloads[i] = map[string]payloadSeen{}
			ev.atLeastOnceEmittedKeys[i] = map[string]bool{}
			ev.atLeastOnceEmittedInputs[i] = map[string]bool{}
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
	hasClock := ev.seenClock
	for _, r := range st.reads {
		if r.Type == journal.TypeClock {
			hasClock = true
			ev.seenClock = true
		}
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
		switch {
		case ev.ruleStatus[i] == InvariantStatusViolated:
			st.Status = InvariantStatusViolated
			st.Detail = ev.ruleDetail[i]
		case kconfig.IsMetamorphicKind(r.Kind):
			st.Status = InvariantStatusSkipped
			st.Detail = "metamorphic rule evaluated across transformed runs"
		case ev.ruleCases[i] > 0:
			st.Status = InvariantStatusHolds
		case r.Kind == kconfig.KindSometimes:
			st.Status = InvariantStatusNotExercised
			st.Detail = fmt.Sprintf("sometimes condition never matched across %d step(s)", ev.stepsSeen)
		default:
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
		ev.updatePausedParts(sr)
		ev.curInput = nil
	}()
	ev.lastSeq = sr.Seq
	for _, o := range sr.Outputs {
		ev.sinkCounts[o.Sink]++
	}
	if ctrl, ok := parseKafkaControlEvent(ev.curInput); ok && strings.EqualFold(ctrl.Op, "rebalance") {
		ev.epoch++
		ev.sawExplicitRebalance = true
		ev.clearPausedPartsForControl(ctrl)
		for i := range ev.causalPausedBeforeDone {
			ev.causalPausedBeforeDone[i] = false
		}
	}
	stepFailed := sr.Error != "" || sr.Panic != "" || sr.Crash != "" || sr.Timeout != ""

	for i, r := range ev.rules {
		var v *invViolation
		switch r.Kind {
		case kconfig.KindAtMostOnceEmit:
			v = ev.checkAtMostOnce(i, r, sr, stepFailed)
		case kconfig.KindAtLeastOnceEmit:
			v = ev.checkAtLeastOnceStep(i, r, sr, stepFailed)
		case kconfig.KindNonNegative:
			v = ev.checkNonNegative(i, r, sr)
		case kconfig.KindConservation:
			v = ev.checkConservationStep(i, r, sr, stepFailed)
		case kconfig.KindSometimes:
			ev.checkSometimesStep(i, r, sr)
		case kconfig.KindEventually:
			v = ev.checkEventuallyStep(i, r, sr, stepIdx)
		case kconfig.KindValueKeep:
			v = ev.checkValueKeepStep(i, r, sr)
		case kconfig.KindCausalOrder:
			v = ev.checkCausalOrderStep(i, r, sr)
		case kconfig.KindOffsetSafety:
			v = ev.checkOffsetSafetyStep(i, r, sr, stepFailed)
		}
		if v != nil {
			return ev.markViolated(i, v)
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
		var v *invViolation
		switch r.Kind {
		case kconfig.KindAntiLobotomy:
			v = ev.checkAntiLobotomy(i, r)
		case kconfig.KindConservation:
			if r.Key != "" {
				v = ev.checkConservationEnd(i, r)
			}
		case kconfig.KindEventually:
			v = ev.checkEventuallyEnd(i, r)
		}
		if v != nil {
			return ev.markViolated(i, v)
		}
	}
	return nil
}

func (ev *declarativeEvaluator) shouldFlagDuplicate(r kconfig.InvariantRule, prev emitRecord, curSeq uint64) bool {
	switch r.EffectiveRetryScope() {
	case kconfig.RetryScopeInProcess:
		if prev.seq == curSeq {
			return true
		}
		if prev.epoch != ev.epoch {
			return false
		}
		if !ev.sawExplicitRebalance && !ev.hasExplicitRebalance && (ev.domain == RetryDomainRebalance || ev.domain == RetryDomainBrokerDuplicate) {
			return false
		}
		return true
	case kconfig.RetryScopeRebalance:
		if prev.epoch != ev.epoch {
			return true
		}
		return !ev.sawExplicitRebalance && !ev.hasExplicitRebalance && ev.domain == RetryDomainRebalance && prev.seq != curSeq
	default: // RetryScopeAll
		return true
	}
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
	recordEmit := func(sink, keyVal string, keyed bool) *invViolation {
		ev.ruleCases[idx]++
		ck := sink + "\x00" + keyVal
		if prev, dup := seen[ck]; dup && ev.shouldFlagDuplicate(r, prev, sr.Seq) {
			detail := fmt.Sprintf("duplicate emit on sink %q (first emitted at step seq %d, again at step seq %d)",
				sink, prev.seq, sr.Seq)
			if keyed {
				detail = fmt.Sprintf("duplicate emit on sink %q for key %s=%s (first emitted at step seq %d, again at step seq %d)",
					sink, r.Key, keyVal, prev.seq, sr.Seq)
			}
			return &invViolation{name: r.Name, seq: sr.Seq, detail: detail}
		}
		seen[ck] = emitRecord{seq: sr.Seq, epoch: ev.epoch}
		return nil
	}

	for _, o := range sr.Outputs {
		if !ruleMatchesSink(r, o.Sink) {
			continue
		}
		if r.Key != "" {
			for _, val := range extractJSONPathValues(o.Data, r.Key) {
				if ks := formatJSONKey(val); ks != "" {
					if v := recordEmit(o.Sink, ks, true); v != nil {
						return v
					}
				}
			}
		} else if v := recordEmit(o.Sink, string(o.Data), false); v != nil {
			return v
		}
	}
	return nil
}

func (ev *declarativeEvaluator) checkNonNegative(idx int, r kconfig.InvariantRule, sr StepResult) *invViolation {
	if r.Field == "" {
		return nil
	}
	for _, o := range sr.Outputs {
		if !ruleMatchesSink(r, o.Sink) {
			continue
		}
		for _, val := range extractJSONPathValues(o.Data, r.Field) {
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
						o.Sink, r.Field, formatJSONKey(val), sr.Seq),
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
				if num, ok := toFloat64(dv); ok {
					ev.groupSums[idx][groupKey] += num
					ev.groupSeqs[idx][groupKey] = sr.Seq
					ev.groupCount[idx][groupKey]++
					ev.ruleCases[idx]++
				}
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
			if num, ok := toFloat64(dv); ok {
				sum += num
				count++
			}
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
	var best *invViolation
	for gk, sum := range ev.groupSums[idx] {
		if ev.groupCount[idx][gk] == 0 || math.Abs(sum) <= 1e-9 {
			continue
		}
		v := &invViolation{
			name: r.Name,
			seq:  ev.groupSeqs[idx][gk],
			detail: fmt.Sprintf("conservation violated on %s for %s=%s field %s: sum of %d delta(s) = %g (want 0)",
				sinkLabel(r), r.Key, gk, r.Field, ev.groupCount[idx][gk], sum),
		}
		if best == nil || v.seq < best.seq || (v.seq == best.seq && v.detail < best.detail) {
			best = v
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
		if elapsedNS > r.WithinMS*int64(time.Millisecond) {
			return fmt.Sprintf("exceeded within_ms=%d (%dms elapsed)", r.WithinMS, elapsedNS/int64(time.Millisecond))
		}
	}
	return ""
}

func valueKeepGroupKey(r kconfig.InvariantRule, data []byte) (string, bool) {
	if r.Key != "" {
		kvs := extractJSONPathValues(data, r.Key)
		if len(kvs) == 0 {
			return "", false
		}
		gk := formatJSONKey(kvs[0])
		return gk, gk != ""
	}
	if !json.Valid(data) {
		return "", false
	}
	return "<global>", true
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
		groupKey, ok := valueKeepGroupKey(r, o.Data)
		if !ok {
			continue
		}
		fieldVals := extractJSONPathValues(o.Data, field)
		if len(fieldVals) == 0 {
			entry, exists := state[groupKey]
			if exists && r.OnceSet {
				ev.ruleCases[idx]++
				entry.hops = append(entry.hops, valueKeepHop{seq: sr.Seq, sink: o.Sink, value: "<absent>"})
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
		hop := valueKeepHop{seq: sr.Seq, sink: o.Sink, present: true, value: disp}
		entry, exists := state[groupKey]
		if !exists {
			entry = &valueKeepEntry{canonical: canon, display: disp, hops: []valueKeepHop{hop}}
			state[groupKey] = entry
		} else {
			entry.hops = append(entry.hops, hop)
			if canon != entry.canonical {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("value_keep violated on %s field %s: silently mutated from %s to %s (lineage: %s)",
						formatValueKeepKeyLabel(r.Key, groupKey), field, entry.display, disp, formatValueKeepLineage(entry.hops)),
				}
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

// applyDeclarativeInvariants evaluates rules post-hoc against a Result.
func applyDeclarativeInvariants(res *Result, rules []kconfig.InvariantRule, baseline map[string]int) {
	applyDeclarativeInvariantsWithDomain(res, rules, baseline, nil, "")
}

func applyDeclarativeInvariantsWithJournal(res *Result, rules []kconfig.InvariantRule, baseline map[string]int, j *journal.Journal) {
	applyDeclarativeInvariantsWithDomain(res, rules, baseline, j, "")
}

func applyDeclarativeInvariantsWithDomain(res *Result, rules []kconfig.InvariantRule, baseline map[string]int, j *journal.Journal, domain string) {
	if res == nil || len(rules) == 0 {
		return
	}
	res.Invariants = appendUniqueInvariantNames(res.Invariants, rules)
	if res.Status == StatusInvariantViolated || res.Status == StatusNondeterministic {
		return
	}
	prevStats := mapInvariantStats(res.InvariantStats)
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(j)

	ev := newDeclarativeEvaluatorWithDomain(rules, baseline, domain)
	ev.hasExplicitRebalance = journalHasRebalanceControl(j)
	for i, sr := range res.Steps {
		if ctx, ok := stepContextFor(i, sr.Seq, stepCtxBySeq, stepCtxList); ok {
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
		switch cur.Kind {
		case kconfig.KindSometimes, kconfig.KindEventually, kconfig.KindOffsetSafety, kconfig.KindCausalOrder:
		default:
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
	return len(targets) == 0 || matchesAnyTarget(sink, targets)
}

func sinkMatchesTarget(sink, target string) bool {
	if sink == target {
		return true
	}
	// If target has no driver prefix (e.g. "events_charged_in_advance"),
	// also match "<driver>:events_charged_in_advance".
	return !strings.Contains(target, ":") && strings.HasSuffix(sink, ":"+target)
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
	switch len(targets) {
	case 0:
		return "any sink"
	case 1:
		return fmt.Sprintf("sink %q", targets[0])
	default:
		return fmt.Sprintf("sinks %v", targets)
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

// EvalInvariants evaluates declarative invariant rules against res in place.
func EvalInvariants(res *Result, rules []kconfig.InvariantRule, baseline map[string]int) {
	applyDeclarativeInvariants(res, rules, baseline)
}

// EvaluateRulesWithDomain evaluates inv.Invariants against res under the given
// retry fault domain (RetryDomainInProcess, RetryDomainRebalance,
// RetryDomainBrokerDuplicate, or "" for default/all) so at_most_once_emit rules
// honor retry_scope cleanly.
func EvaluateRulesWithDomain(inv *kconfig.InvariantsFile, res *Result, domain string) {
	if inv == nil {
		return
	}
	applyDeclarativeInvariantsWithDomain(res, inv.Invariants, nil, nil, domain)
}

// EvaluateRulesWithJournalAndDomain is like EvaluateRulesWithDomain, also
// providing journal j and baseline output counts so offset_safety,
// at_least_once_emit, rebalance boundary inference, and anti_lobotomy receive
// full step input and baseline context.
func EvaluateRulesWithJournalAndDomain(inv *kconfig.InvariantsFile, res *Result, j *journal.Journal, baseline map[string]int, domain string) {
	if inv == nil {
		return
	}
	applyDeclarativeInvariantsWithDomain(res, inv.Invariants, baseline, j, domain)
}

// CollectIgnoreFieldsBySink aggregates ignore_fields declared on
// at_least_once_emit rules keyed by target sink name for reuse by explore.go
// and CheckSinkPayloadConsistency.
func CollectIgnoreFieldsBySink(rules []kconfig.InvariantRule) map[string][]string {
	var out map[string][]string
	for _, r := range rules {
		if r.Kind != kconfig.KindAtLeastOnceEmit || len(r.IgnoreFields) == 0 {
			continue
		}
		for _, sink := range r.TargetSinks() {
			if out == nil {
				out = map[string][]string{}
			}
			seen := map[string]bool{}
			for _, existing := range out[sink] {
				seen[existing] = true
			}
			for _, f := range r.IgnoreFields {
				if f != "" && !seen[f] {
					seen[f] = true
					out[sink] = append(out[sink], f)
				}
			}
		}
	}
	return out
}

// CheckSinkPayloadConsistency inspects steps for duplicate emits on sinks
// declared with Idempotent: true in sinks, normalizing JSON payloads while
// removing any configured ignoreFieldsBySink paths. Whenever two emits for the
// same dedup key have different canonical payloads, a SinkPayloadDivergence
// (non_idempotent_duplicate) is returned.
func CheckSinkPayloadConsistency(sinks map[string]kconfig.SinkSpec, steps []StepResult, ignoreFieldsBySink map[string][]string) []SinkPayloadDivergence {
	if len(sinks) == 0 || len(steps) == 0 {
		return nil
	}
	seen := map[string]payloadSeen{}
	var out []SinkPayloadDivergence

	for _, sr := range steps {
		for _, o := range sr.Outputs {
			sinkName, spec, ok := lookupSinkSpec(sinks, o.Sink)
			if !ok || !spec.Idempotent {
				continue
			}
			keyVal, keyLabel, hasKey := extractOutputDedupKey(o.Data, spec.DedupKey)
			if !hasKey {
				continue
			}
			ignore := ignoreFieldsBySink[o.Sink]
			if len(ignore) == 0 && sinkName != o.Sink {
				ignore = ignoreFieldsBySink[sinkName]
			}
			canon := canonicalizeJSONIgnoring(o.Data, ignore)
			ck := o.Sink + "\x00" + keyVal
			if prev, exists := seen[ck]; exists {
				if prev.canonical != canon {
					dedupKey := spec.DedupKey
					if dedupKey == "" {
						dedupKey = keyLabel
					}
					out = append(out, SinkPayloadDivergence{
						Sink:          o.Sink,
						DedupKey:      dedupKey,
						KeyValue:      keyVal,
						FirstSeq:      prev.seq,
						SecondSeq:     sr.Seq,
						FirstPayload:  prev.canonical,
						SecondPayload: canon,
						Detail: fmt.Sprintf("non_idempotent_duplicate: sink %q emitted divergent payloads for dedup_key %s=%s (step seq %d vs step seq %d)",
							o.Sink, dedupKey, keyVal, prev.seq, sr.Seq),
					})
				}
			} else {
				seen[ck] = payloadSeen{seq: sr.Seq, canonical: canon}
			}
		}
	}
	return out
}

func lookupSinkSpec(sinks map[string]kconfig.SinkSpec, target string) (string, kconfig.SinkSpec, bool) {
	if len(sinks) == 0 || target == "" {
		return "", kconfig.SinkSpec{}, false
	}
	if spec, ok := sinks[target]; ok {
		return target, spec, true
	}
	names := make([]string, 0, len(sinks))
	for name := range sinks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if sinkMatchesTarget(target, name) || sinkMatchesTarget(name, target) {
			return name, sinks[name], true
		}
	}
	return "", kconfig.SinkSpec{}, false
}

// LintRules runs static consistency lints across sink semantics and invariant
// rules (v0.5 §5.1):
//   - sink_semantics_conflict: blanket at_most_once_emit (retry_scope == "all")
//     on a sink declared at_least_once + idempotent: true.
//   - saga_early_emit_conflict: on_error_emit_count: 0 on a sink declared as
//     causal_order.before whose after list contains a retryable downstream effect.
func LintRules(sinks map[string]kconfig.SinkSpec, rules []kconfig.InvariantRule) []RuleLintWarning {
	var warnings []RuleLintWarning
	seenSaga := map[string]bool{}

	for _, r := range rules {
		if r.Kind != kconfig.KindAtMostOnceEmit {
			continue
		}
		targets := r.TargetSinks()
		if len(sinks) > 0 && r.EffectiveRetryScope() == kconfig.RetryScopeAll {
			for _, sink := range targets {
				_, spec, ok := lookupSinkSpec(sinks, sink)
				if ok && spec.Idempotent && spec.Delivery == kconfig.DeliveryAtLeastOnce {
					warnings = append(warnings, RuleLintWarning{
						Code: LintSinkSemanticsConflict,
						Rule: r.Name,
						Sink: sink,
						Message: fmt.Sprintf("rule %q enforces blanket at_most_once_emit (retry_scope: all) on sink %q declared at_least_once + idempotent: true; consider retry_scope: in_process or at_least_once_emit with consistent_payload_on_retry: true",
							r.Name, sink),
					})
				}
			}
		}

		if r.OnErrorEmitCount != nil && *r.OnErrorEmitCount == 0 {
			for _, sink := range targets {
				for _, cr := range rules {
					if cr.Kind != kconfig.KindCausalOrder {
						continue
					}
					if !sinkMatchesTarget(sink, cr.Before) && !sinkMatchesTarget(cr.Before, sink) {
						continue
					}
					retryableAfter := firstRetryableSagaEffect(cr.After)
					if retryableAfter == "" {
						continue
					}
					dedup := r.Name + "\x00" + sink
					if seenSaga[dedup] {
						continue
					}
					seenSaga[dedup] = true
					warnings = append(warnings, RuleLintWarning{
						Code: LintSagaEarlyEmitConflict,
						Rule: r.Name,
						Sink: sink,
						Message: fmt.Sprintf("rule %q sets on_error_emit_count: 0 on sink %q, which causal_order %q requires before retryable effect %q; checkpointed sagas legitimately emit %q before %q can fail",
							r.Name, sink, cr.Name, retryableAfter, sink, retryableAfter),
					})
				}
			}
		}
	}
	return warnings
}

func firstRetryableSagaEffect(after []string) string {
	for _, target := range after {
		if isRetryableSagaEffect(target) {
			return target
		}
	}
	return ""
}

func isRetryableSagaEffect(target string) bool {
	s := strings.ToLower(strings.TrimSpace(target))
	if s == "" || strings.Contains(s, "dlq") || strings.Contains(s, "dead_letter") {
		return false
	}
	prefix, _, hasColon := strings.Cut(s, ":")
	if !hasColon {
		return false
	}
	switch prefix {
	case "redis", "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite",
		"http", "https", "grpc", "dynamodb", "mongo", "s3":
		return true
	default:
		return false
	}
}
