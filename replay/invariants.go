package replay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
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
	ev := &declarativeEvaluator{
		rules:                    rules,
		baseline:                 baseline,
		domain:                   domain,
		seenEmits:                make([]map[string]emitRecord, len(rules)),
		groupSums:                make([]map[string]float64, len(rules)),
		groupSeqs:                make([]map[string]uint64, len(rules)),
		groupCount:               make([]map[string]int, len(rules)),
		pendingAnchors:           make([][]eventuallyAnchor, len(rules)),
		valueKeep:                make([]map[string]*valueKeepEntry, len(rules)),
		causalTrace:              make([]map[string]*causalTraceState, len(rules)),
		causalPausedBeforeDone:   make([]bool, len(rules)),
		offsetState:              make([]map[offsetPartitionKey]*offsetPartitionState, len(rules)),
		atLeastOncePayloads:      make([]map[string]payloadSeen, len(rules)),
		atLeastOnceEmittedKeys:   make([]map[string]bool, len(rules)),
		atLeastOnceEmittedInputs: make([]map[string]bool, len(rules)),
		ruleCases:                make([]int, len(rules)),
		ruleStatus:               make([]string, len(rules)),
		ruleDetail:               make([]string, len(rules)),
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
		} else if kconfig.IsMetamorphicKind(r.Kind) {
			st.Status = InvariantStatusSkipped
			st.Detail = "metamorphic rule evaluated across transformed runs"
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
		switch r.Kind {
		case kconfig.KindAtMostOnceEmit:
			if v := ev.checkAtMostOnce(i, r, sr, stepFailed); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindAtLeastOnceEmit:
			if v := ev.checkAtLeastOnceStep(i, r, sr, stepFailed); v != nil {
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
		case kconfig.KindCausalOrder:
			if v := ev.checkCausalOrderStep(i, r, sr); v != nil {
				return ev.markViolated(i, v)
			}
		case kconfig.KindOffsetSafety:
			if v := ev.checkOffsetSafetyStep(i, r, sr, stepFailed); v != nil {
				return ev.markViolated(i, v)
			}
		}
	}
	return nil
}

func (ev *declarativeEvaluator) updatePausedParts(sr StepResult) {
	for _, o := range sr.Outputs {
		switch {
		case sinkMatchesTarget(o.Sink, "kafka:pause"):
			if p, ok := parsePauseOutput(o.Data); ok {
				for _, part := range p.partitions {
					ev.pausedParts[offsetPartitionKey{topic: p.topic, partition: part}] = true
				}
			}
		case sinkMatchesTarget(o.Sink, "kafka:resume"):
			if p, ok := parsePauseOutput(o.Data); ok {
				for _, part := range p.partitions {
					delete(ev.pausedParts, offsetPartitionKey{topic: p.topic, partition: part})
				}
			}
		}
	}
}

func (ev *declarativeEvaluator) clearPausedPartsForControl(ctrl kafkaControlEvent) {
	targets := ctrl.targetPartitions(nil)
	if len(targets) == 0 {
		for pk := range ev.pausedParts {
			delete(ev.pausedParts, pk)
		}
		return
	}
	for pk := range targets {
		delete(ev.pausedParts, pk)
	}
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

func (ev *declarativeEvaluator) shouldFlagDuplicate(r kconfig.InvariantRule, prev emitRecord, curSeq uint64) bool {
	switch r.EffectiveRetryScope() {
	case kconfig.RetryScopeInProcess:
		// Two emits of the same key within one step are always an in-process duplicate.
		if prev.seq == curSeq {
			return true
		}
		// Separated by an explicit kafka:control rebalance step -> rebalance redelivery.
		if prev.epoch != ev.epoch {
			return false
		}
		// External rebalance/broker-duplicate schedule without an explicit control step.
		if !ev.sawExplicitRebalance && !ev.hasExplicitRebalance && (ev.domain == RetryDomainRebalance || ev.domain == RetryDomainBrokerDuplicate) {
			return false
		}
		return true
	case kconfig.RetryScopeRebalance:
		if prev.epoch != ev.epoch {
			return true
		}
		if !ev.sawExplicitRebalance && !ev.hasExplicitRebalance && ev.domain == RetryDomainRebalance && prev.seq != curSeq {
			return true
		}
		return false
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
					if ev.shouldFlagDuplicate(r, prev, sr.Seq) {
						return &invViolation{
							name: r.Name,
							seq:  sr.Seq,
							detail: fmt.Sprintf("duplicate emit on sink %q for key %s=%s (first emitted at step seq %d, again at step seq %d)",
								o.Sink, r.Key, ks, prev.seq, sr.Seq),
						}
					}
				}
				seen[ck] = emitRecord{seq: sr.Seq, epoch: ev.epoch}
			}
		} else {
			ev.ruleCases[idx]++
			ck := o.Sink + "\x00" + string(o.Data)
			if prev, dup := seen[ck]; dup {
				if ev.shouldFlagDuplicate(r, prev, sr.Seq) {
					return &invViolation{
						name: r.Name,
						seq:  sr.Seq,
						detail: fmt.Sprintf("duplicate emit on sink %q (first emitted at step seq %d, again at step seq %d)",
							o.Sink, prev.seq, sr.Seq),
					}
				}
			}
			seen[ck] = emitRecord{seq: sr.Seq, epoch: ev.epoch}
		}
	}
	return nil
}

// --- v0.5 Pillar 3 Evaluators: causal_order, offset_safety, at_least_once_emit ---

func effectiveStepEffects(sr StepResult) []EffectEvent {
	if len(sr.Effects) > 0 {
		return sr.Effects
	}
	if len(sr.Outputs) == 0 {
		return nil
	}
	out := make([]EffectEvent, len(sr.Outputs))
	for i, o := range sr.Outputs {
		out[i] = effectFromOutput(i, o.Sink, o.Data)
	}
	return out
}

func matchesAnyTarget(target string, list []string) bool {
	for _, want := range list {
		if sinkMatchesTarget(target, want) {
			return true
		}
	}
	return false
}

func (ev *declarativeEvaluator) checkCausalOrderStep(idx int, r kconfig.InvariantRule, sr StepResult) *invViolation {
	effects := effectiveStepEffects(sr)
	if len(effects) == 0 {
		return nil
	}
	requireBefore := r.EffectiveRequireBeforePresent()

	if r.EffectiveScope() == kconfig.ScopeTrace {
		state := ev.causalTrace[idx]
		for ei, e := range effects {
			if e.Err != "" {
				continue
			}
			isBefore := sinkMatchesTarget(e.Target, r.Before)
			isAfter := matchesAnyTarget(e.Target, r.After)
			if !isBefore && !isAfter {
				continue
			}
			ck, ok := ev.extractCausalTraceKey(r.Key, e)
			if !ok {
				continue
			}
			ev.ruleCases[idx]++
			st := state[ck]
			if st == nil {
				st = &causalTraceState{}
				state[ck] = st
			}
			if isBefore {
				if !st.beforeSeen {
					st.beforeSeen = true
					st.beforeSeq = sr.Seq
					st.beforeIdx = ei
				}
				if st.firstAfterSeen {
					return &invViolation{
						name: r.Name,
						seq:  sr.Seq,
						detail: fmt.Sprintf("causal_order %q violated%s: %q at step seq %d effect[%d] preceded %q at step seq %d effect[%d]",
							r.Name, formatCausalKeySuffix(r.Key, ck), st.firstAfterTarget, st.firstAfterSeq, st.firstAfterIdx, e.Target, sr.Seq, ei),
					}
				}
			}
			if isAfter {
				if !st.beforeSeen {
					if requireBefore {
						return &invViolation{
							name: r.Name,
							seq:  sr.Seq,
							detail: fmt.Sprintf("causal_order %q violated on step seq %d%s: %q at effect[%d] occurred without required preceding %q",
								r.Name, sr.Seq, formatCausalKeySuffix(r.Key, ck), e.Target, ei, r.Before),
						}
					}
					if !st.firstAfterSeen {
						st.firstAfterSeen = true
						st.firstAfterTarget = e.Target
						st.firstAfterSeq = sr.Seq
						st.firstAfterIdx = ei
					}
				}
			}
		}
		return nil
	}

	// Default scope: "step".
	// When a preceding step paused the partition (kafka:pause) after `before`
	// already succeeded while an `after` effect failed retryably (e.g. Lago #894
	// checkpointed in-place retry preserving pipeline.Progress), `after` effects
	// completing that paused retry prior to `kafka:resume` inherit the satisfied
	// `before` from the paused step; once `kafka:resume` fires, subsequent
	// drained effects in the same step are checked strictly in-segment.
	inPausedRetrySegment := ev.causalPausedBeforeDone[idx]
	firstBeforeIdx := -1
	type afterHit struct {
		idx    int
		target string
	}
	var afterHits []afterHit
	sawBeforeOK := false
	sawAfterFailed := false
	sawPause := false
	sawResume := false

	checkSegment := func() *invViolation {
		for _, ah := range afterHits {
			if firstBeforeIdx == -1 {
				if requireBefore {
					return &invViolation{
						name: r.Name,
						seq:  sr.Seq,
						detail: fmt.Sprintf("causal_order %q violated on step seq %d: %q at effect[%d] occurred without required preceding %q",
							r.Name, sr.Seq, ah.target, ah.idx, r.Before),
					}
				}
				continue
			}
			if ah.idx < firstBeforeIdx {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("causal_order %q violated on step seq %d: %q at effect[%d] preceded %q at effect[%d]",
						r.Name, sr.Seq, ah.target, ah.idx, r.Before, firstBeforeIdx),
				}
			}
		}
		return nil
	}

	for ei, e := range effects {
		if sinkMatchesTarget(e.Target, "kafka:pause") && e.Err == "" {
			sawPause = true
			continue
		}
		if sinkMatchesTarget(e.Target, "kafka:resume") && e.Err == "" {
			if v := checkSegment(); v != nil {
				return v
			}
			sawResume = true
			inPausedRetrySegment = false
			ev.causalPausedBeforeDone[idx] = false
			firstBeforeIdx = -1
			afterHits = nil
			continue
		}
		if e.Err != "" {
			if matchesAnyTarget(e.Target, r.After) {
				sawAfterFailed = true
			}
			continue
		}
		if sinkMatchesTarget(e.Target, r.Before) {
			ev.ruleCases[idx]++
			sawBeforeOK = true
			if firstBeforeIdx == -1 {
				firstBeforeIdx = ei
			}
		}
		if matchesAnyTarget(e.Target, r.After) {
			ev.ruleCases[idx]++
			if !inPausedRetrySegment {
				afterHits = append(afterHits, afterHit{idx: ei, target: e.Target})
			}
		}
	}

	if v := checkSegment(); v != nil {
		return v
	}

	if sawPause && !sawResume && sawBeforeOK && sawAfterFailed {
		ev.causalPausedBeforeDone[idx] = true
	}
	return nil
}

func (ev *declarativeEvaluator) extractCausalTraceKey(keyPath string, e EffectEvent) (string, bool) {
	if keyPath == "" {
		return "<global>", true
	}
	if len(e.Data) > 0 {
		for _, v := range extractJSONPathValues(e.Data, keyPath) {
			if k := formatJSONKey(v); k != "" {
				return k, true
			}
		}
	}
	if ev.curInput != nil && len(ev.curInput.Data) > 0 {
		for _, v := range extractJSONPathValues(ev.curInput.Data, keyPath) {
			if k := formatJSONKey(v); k != "" {
				return k, true
			}
		}
	}
	return "", false
}

func formatCausalKeySuffix(keyPath, keyVal string) string {
	if keyPath == "" {
		return ""
	}
	return fmt.Sprintf(" (key %s=%s)", keyPath, keyVal)
}

// --- offset_safety ---

type deliveredRecordMeta struct {
	offset int64
	key    []byte
	value  []byte
}

type kafkaBatchRecordWire struct {
	Offset      int64             `json:"offset"`
	Partition   *int32            `json:"partition,omitempty"`
	KeyB64      string            `json:"key_b64,omitempty"`
	ValueB64    string            `json:"value_b64,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	TimestampMS int64             `json:"timestamp_ms,omitempty"`
}

type kafkaControlEvent struct {
	Op              string             `json:"op"`
	Topic           string             `json:"topic,omitempty"`
	Partition       *int32             `json:"partition,omitempty"`
	Partitions      []int32            `json:"partitions,omitempty"`
	TopicPartitions map[string][]int32 `json:"topic_partitions,omitempty"`
}

func (c kafkaControlEvent) targetPartitions(known map[offsetPartitionKey]*offsetPartitionState) map[offsetPartitionKey]bool {
	out := map[offsetPartitionKey]bool{}
	for topic, parts := range c.TopicPartitions {
		for _, p := range parts {
			out[offsetPartitionKey{topic: topic, partition: p}] = true
		}
	}
	if c.Topic != "" {
		added := false
		if c.Partition != nil {
			out[offsetPartitionKey{topic: c.Topic, partition: *c.Partition}] = true
			added = true
		}
		for _, p := range c.Partitions {
			out[offsetPartitionKey{topic: c.Topic, partition: p}] = true
			added = true
		}
		if !added && len(known) > 0 {
			for pk := range known {
				if pk.topic == c.Topic {
					out[pk] = true
					added = true
				}
			}
		}
		if !added {
			out[offsetPartitionKey{topic: c.Topic, partition: 0}] = true
		}
	}
	if len(out) == 0 && len(known) > 0 {
		for pk := range known {
			out[pk] = true
		}
	}
	return out
}

func parseKafkaControlEvent(in *kavach.Input) (kafkaControlEvent, bool) {
	if in == nil || in.Source != "kafka:control" || len(in.Data) == 0 {
		return kafkaControlEvent{}, false
	}
	var ev kafkaControlEvent
	if err := json.Unmarshal(in.Data, &ev); err != nil || ev.Op == "" {
		return kafkaControlEvent{}, false
	}
	return ev, true
}

func journalHasRebalanceControl(j *journal.Journal) bool {
	if j == nil {
		return false
	}
	for _, r := range j.Records {
		if r.Type != journal.TypeInput || r.Source != "kafka:control" {
			continue
		}
		if ctrl, ok := parseKafkaControlEvent(&kavach.Input{Source: r.Source, Data: r.Data}); ok && strings.EqualFold(ctrl.Op, "rebalance") {
			return true
		}
	}
	return false
}

func kafkaTopicFromSource(source string) string {
	switch {
	case strings.HasPrefix(source, "kafka-batch:"):
		return strings.TrimPrefix(source, "kafka-batch:")
	case strings.HasPrefix(source, "kafka:"):
		return strings.TrimPrefix(source, "kafka:")
	default:
		return source
	}
}

func parsePositionPartitionOffsets(pos string) (int32, []int64, bool) {
	pos = strings.TrimSpace(pos)
	if pos == "" {
		return 0, nil, false
	}
	partStr, rest, hasColon := strings.Cut(pos, ":")
	var part int32
	offPart := pos
	if hasColon {
		p, err := strconv.ParseInt(strings.TrimSpace(partStr), 10, 32)
		if err == nil {
			part = int32(p)
		}
		offPart = strings.TrimSpace(rest)
	}
	if offPart == "" {
		return part, nil, false
	}
	if a, b, isRange := strings.Cut(offPart, "-"); isRange {
		start, err1 := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
		end, err2 := strconv.ParseInt(strings.TrimSpace(b), 10, 64)
		if err1 == nil && err2 == nil && end >= start && end-start <= 10000 {
			offs := make([]int64, 0, end-start+1)
			for o := start; o <= end; o++ {
				offs = append(offs, o)
			}
			return part, offs, true
		}
	}
	if single, err := strconv.ParseInt(offPart, 10, 64); err == nil {
		return part, []int64{single}, true
	}
	return part, nil, false
}

func extractStepDeliveredOffsets(in *kavach.Input) map[offsetPartitionKey][]deliveredRecordMeta {
	if in == nil {
		return nil
	}
	topic := kafkaTopicFromSource(in.Source)
	defaultPart, posOffsets, hasPos := parsePositionPartitionOffsets(in.Position)
	out := map[offsetPartitionKey][]deliveredRecordMeta{}

	if strings.HasPrefix(in.Source, "kafka-batch:") {
		trimmed := bytes.TrimSpace(in.Data)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var recs []kafkaBatchRecordWire
			if err := json.Unmarshal(trimmed, &recs); err == nil && len(recs) > 0 {
				for _, rec := range recs {
					part := defaultPart
					if rec.Partition != nil {
						part = *rec.Partition
					}
					var keyBytes, valBytes []byte
					if rec.KeyB64 != "" {
						keyBytes, _ = base64.StdEncoding.DecodeString(rec.KeyB64)
					}
					if rec.ValueB64 != "" {
						valBytes, _ = base64.StdEncoding.DecodeString(rec.ValueB64)
					}
					pk := offsetPartitionKey{topic: topic, partition: part}
					out[pk] = append(out[pk], deliveredRecordMeta{
						offset: rec.Offset,
						key:    keyBytes,
						value:  valBytes,
					})
				}
				return out
			}
		}
	}

	if hasPos {
		pk := offsetPartitionKey{topic: topic, partition: defaultPart}
		for _, off := range posOffsets {
			out[pk] = append(out[pk], deliveredRecordMeta{
				offset: off,
				value:  in.Data,
			})
		}
		return out
	}
	return nil
}

type commitOutputWire struct {
	Topic           string  `json:"topic"`
	Partition       int32   `json:"partition"`
	CommittedOffset int64   `json:"committed_offset"`
	RecordOffsets   []int64 `json:"record_offsets"`
	hasOffset       bool
}

func parseCommitOutput(data []byte, fallbackTopic string) (commitOutputWire, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return commitOutputWire{}, false
	}
	if _, ok := raw["committed_offset"]; !ok {
		return commitOutputWire{}, false
	}
	var c commitOutputWire
	if err := json.Unmarshal(data, &c); err != nil {
		return commitOutputWire{}, false
	}
	if c.Topic == "" {
		c.Topic = fallbackTopic
	}
	c.hasOffset = true
	return c, true
}

type seekOutputWire struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	Offset    int64  `json:"offset"`
}

func parseSeekOutput(data []byte, fallbackTopic string) (seekOutputWire, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return seekOutputWire{}, false
	}
	if _, ok := raw["offset"]; !ok {
		return seekOutputWire{}, false
	}
	var s seekOutputWire
	if err := json.Unmarshal(data, &s); err != nil {
		return seekOutputWire{}, false
	}
	if s.Topic == "" {
		s.Topic = fallbackTopic
	}
	return s, true
}

type pauseOutputWire struct {
	topic      string
	partitions []int32
}

func parsePauseOutput(data []byte) (pauseOutputWire, bool) {
	var raw struct {
		Topic      string  `json:"topic"`
		Partition  *int32  `json:"partition,omitempty"`
		Partitions []int32 `json:"partitions,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return pauseOutputWire{}, false
	}
	parts := append([]int32(nil), raw.Partitions...)
	if raw.Partition != nil {
		parts = append(parts, *raw.Partition)
	}
	if len(parts) == 0 {
		parts = []int32{0}
	}
	return pauseOutputWire{topic: raw.Topic, partitions: parts}, true
}

func stepHasGatewayError(sr StepResult) bool {
	for _, e := range sr.Effects {
		if e.Kind == EffectKindGateway && e.Err != "" {
			return true
		}
	}
	return false
}

// stepOnlyCommitGatewayError reports whether the step's only recorded effect
// failure was a gateway error on commitSink (e.g. kafka:commit coordinator
// rejection UNKNOWN_MEMBER_ID / NOT_COORDINATOR), where Kafka consumers rely
// on a group rebalance rather than SetOffsets/PauseFetchPartitions.
func stepOnlyCommitGatewayError(sr StepResult, commitSink string) bool {
	if commitSink == "" {
		return false
	}
	sawCommitErr := false
	for _, e := range sr.Effects {
		if e.Err == "" {
			continue
		}
		if e.Kind == EffectKindGateway && sinkMatchesTarget(e.Target, commitSink) {
			sawCommitErr = true
			continue
		}
		return false
	}
	return sawCommitErr
}

func sortedInt64Keys(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (ev *declarativeEvaluator) checkOffsetSafetyStep(idx int, r kconfig.InvariantRule, sr StepResult, stepFailed bool) *invViolation {
	partMap := ev.offsetState[idx]
	getState := func(pk offsetPartitionKey) *offsetPartitionState {
		st := partMap[pk]
		if st == nil {
			st = newOffsetPartitionState()
			partMap[pk] = st
		}
		return st
	}

	ruleTopic := ""
	if r.Source != "" {
		ruleTopic = kafkaTopicFromSource(r.Source)
	}
	topicMatchesRule := func(topic string) bool {
		return ruleTopic == "" || topic == "" || topic == ruleTopic
	}

	// Handle rebalance control input: clears paused flag and prior seek cursor;
	// uncommitted failed offsets remain tracked until resolved or DLQ'd.
	isRebalanceStep := false
	if ctrl, ok := parseKafkaControlEvent(ev.curInput); ok && strings.EqualFold(ctrl.Op, "rebalance") {
		isRebalanceStep = true
		for pk := range ctrl.targetPartitions(partMap) {
			if !topicMatchesRule(pk.topic) {
				continue
			}
			if st := partMap[pk]; st != nil {
				st.paused = false
				st.hasSeek = false
				st.rebalanced = true
			}
		}
	}

	// Track delivered offsets for inputs matching r.Source.
	stepDelivered := map[offsetPartitionKey][]deliveredRecordMeta{}
	stepDeliveredSet := map[offsetPartitionKey]map[int64]bool{}
	touchedParts := map[offsetPartitionKey]bool{}
	if ev.curInput != nil && r.MatchesOffsetSource(ev.curInput.Source) {
		delivered := extractStepDeliveredOffsets(ev.curInput)
		for pk, recs := range delivered {
			st := getState(pk)
			// A new poll on pk consumes any previous step's seek cursor.
			st.hasSeek = false
			touchedParts[pk] = true
			if stepDeliveredSet[pk] == nil {
				stepDeliveredSet[pk] = map[int64]bool{}
			}
			for _, rec := range recs {
				st.delivered[rec.offset] = true
				if !st.hasDelivered || rec.offset > st.maxDelivered {
					st.maxDelivered = rec.offset
					st.hasDelivered = true
				}
				stepDelivered[pk] = append(stepDelivered[pk], rec)
				stepDeliveredSet[pk][rec.offset] = true
			}
		}
	}

	hasGatewayErr := stepHasGatewayError(sr)
	onlyCommitGatewayErr := stepOnlyCommitGatewayError(sr, r.CommitSink)
	seekSink := r.EffectiveSeekSink()
	forbidPastFailed := r.EffectiveForbidCommitPastFailed()

	// Collect DLQ outputs emitted during this step.
	var dlqOutputs []kavach.Output
	if r.DLQSink != "" {
		for _, o := range sr.Outputs {
			if sinkMatchesTarget(o.Sink, r.DLQSink) {
				dlqOutputs = append(dlqOutputs, o)
			}
		}
	}

	// First resolve any previously-failed offsets explicitly sent to DLQ in this step.
	dlqResolvedInStep := map[offsetPartitionKey]map[int64]bool{}
	markDLQResolved := func(pk offsetPartitionKey, off int64) {
		st := getState(pk)
		delete(st.failedOffsets, off)
		st.resolvedDLQ[off] = true
		if dlqResolvedInStep[pk] == nil {
			dlqResolvedInStep[pk] = map[int64]bool{}
		}
		dlqResolvedInStep[pk][off] = true
	}

	// Resolve DLQ outputs that explicitly carry an offset or match a delivered/failed record.
	unmatchedDLQ := 0
	for _, dlqOut := range dlqOutputs {
		matched := false
		if offs := extractJSONPathValues(dlqOut.Data, "$.offset"); len(offs) > 0 {
			if f, ok := toFloat64(offs[0]); ok {
				off := int64(f)
				part := int32(0)
				if parts := extractJSONPathValues(dlqOut.Data, "$.partition"); len(parts) > 0 {
					if pf, pok := toFloat64(parts[0]); pok {
						part = int32(pf)
					}
				}
				topic := ruleTopic
				if topics := extractJSONPathValues(dlqOut.Data, "$.topic"); len(topics) > 0 {
					if ts := formatJSONKey(topics[0]); ts != "" {
						topic = ts
					}
				}
				markDLQResolved(offsetPartitionKey{topic: topic, partition: part}, off)
				matched = true
			}
		}
		if !matched && len(stepDelivered) > 0 {
			// Try matching by transaction_id / id / key payload bytes against stepDelivered.
			if dlqID := firstNonEmptyJSONField(dlqOut.Data, "$.transaction_id", "$.id", "$.key"); dlqID != "" {
				for pk, recs := range stepDelivered {
					for _, rec := range recs {
						if len(rec.value) > 0 && firstNonEmptyJSONField(rec.value, "$.transaction_id", "$.id", "$.key") == dlqID {
							markDLQResolved(pk, rec.offset)
							matched = true
							break
						}
						if len(rec.key) > 0 && string(rec.key) == dlqID {
							markDLQResolved(pk, rec.offset)
							matched = true
							break
						}
					}
					if matched {
						break
					}
				}
			}
		}
		if !matched {
			unmatchedDLQ++
		}
	}

	// Track highest committed_offset per partition within this step.
	stepCommittedMax := map[offsetPartitionKey]int64{}
	stepHasCommit := map[offsetPartitionKey]bool{}

	// Process pause, resume, seek, and commit outputs in exact execution order.
	for _, o := range sr.Outputs {
		switch {
		case sinkMatchesTarget(o.Sink, "kafka:pause"):
			if p, ok := parsePauseOutput(o.Data); ok && topicMatchesRule(p.topic) {
				topic := p.topic
				if topic == "" {
					topic = ruleTopic
				}
				for _, part := range p.partitions {
					pk := offsetPartitionKey{topic: topic, partition: part}
					st := getState(pk)
					st.paused = true
					touchedParts[pk] = true
					ev.ruleCases[idx]++
				}
			}
		case sinkMatchesTarget(o.Sink, "kafka:resume"):
			if p, ok := parsePauseOutput(o.Data); ok && topicMatchesRule(p.topic) {
				topic := p.topic
				if topic == "" {
					topic = ruleTopic
				}
				for _, part := range p.partitions {
					pk := offsetPartitionKey{topic: topic, partition: part}
					st := getState(pk)
					st.paused = false
					touchedParts[pk] = true
				}
			}
		case sinkMatchesTarget(o.Sink, seekSink):
			if sk, ok := parseSeekOutput(o.Data, ruleTopic); ok && topicMatchesRule(sk.Topic) {
				pk := offsetPartitionKey{topic: sk.Topic, partition: sk.Partition}
				st := getState(pk)
				st.hasSeek = true
				st.seekOffset = sk.Offset
				touchedParts[pk] = true
				ev.ruleCases[idx]++
			}
		case sinkMatchesTarget(o.Sink, r.CommitSink):
			c, ok := parseCommitOutput(o.Data, ruleTopic)
			if !ok || !topicMatchesRule(c.Topic) {
				continue
			}
			pk := offsetPartitionKey{topic: c.Topic, partition: c.Partition}
			st := getState(pk)
			touchedParts[pk] = true
			ev.ruleCases[idx]++

			// Check commit_exceeds_fetched when we have observed deliveries on pk.
			if st.hasDelivered && c.CommittedOffset > st.maxDelivered+1 {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("offset_safety violated (commit_exceeds_fetched): %s advanced partition %s committed_offset to %d exceeding max delivered offset %d + 1",
						r.CommitSink, pk, c.CommittedOffset, st.maxDelivered),
				}
			}

			// Resolve any previously failed offsets that were cleanly reprocessed
			// and covered by this commit (either explicitly listed in record_offsets,
			// cleanly redelivered in this step, cleanly retried in-place while paused
			// before advancing into any newly held batch, or cleanly redelivered from
			// PartitionLedger's virtual log immediately after a rebalance).
			recOffSet := make(map[int64]bool, len(c.RecordOffsets))
			for _, ro := range c.RecordOffsets {
				recOffSet[ro] = true
			}
			hasMinDelivered := false
			var minDeliveredInStep int64
			for _, rec := range stepDelivered[pk] {
				if !hasMinDelivered || rec.offset < minDeliveredInStep {
					minDeliveredInStep = rec.offset
					hasMinDelivered = true
				}
			}
			inPlacePausedRetry := st.paused && !stepFailed && !hasGatewayErr && !isRebalanceStep &&
				(!hasMinDelivered || c.CommittedOffset <= minDeliveredInStep)
			postRebalanceRedelivery := st.rebalanced && !isRebalanceStep && hasMinDelivered && !stepFailed && !hasGatewayErr
			for _, f := range sortedInt64Keys(st.failedOffsets) {
				if f >= c.CommittedOffset {
					continue
				}
				if recOffSet[f] {
					delete(st.failedOffsets, f)
					continue
				}
				if stepDeliveredSet[pk][f] && !stepFailed && !hasGatewayErr {
					delete(st.failedOffsets, f)
					continue
				}
				if inPlacePausedRetry || postRebalanceRedelivery {
					delete(st.failedOffsets, f)
					continue
				}
			}
			if postRebalanceRedelivery {
				st.rebalanced = false
			}

			// If DLQ outputs were emitted during an in-place retry without explicit
			// offset tags, resolve failed offsets below CommittedOffset up to unmatchedDLQ.
			if unmatchedDLQ > 0 && len(st.failedOffsets) > 0 && len(stepDelivered[pk]) == 0 {
				for _, f := range sortedInt64Keys(st.failedOffsets) {
					if unmatchedDLQ <= 0 {
						break
					}
					if f < c.CommittedOffset {
						markDLQResolved(pk, f)
						unmatchedDLQ--
					}
				}
			}

			// Check forbid_commit_past_failed against remaining unresolved failed offsets.
			if forbidPastFailed && len(st.failedOffsets) > 0 {
				for _, f := range sortedInt64Keys(st.failedOffsets) {
					if c.CommittedOffset > f {
						return &invViolation{
							name: r.Name,
							seq:  sr.Seq,
							detail: fmt.Sprintf("offset_safety violated (committed_past_failed): %s advanced partition %s committed_offset to %d past unresolved failed offset %d",
								r.CommitSink, pk, c.CommittedOffset, f),
						}
					}
				}
			}

			if !st.hasCommitted || c.CommittedOffset > st.committedOffset {
				st.committedOffset = c.CommittedOffset
				st.hasCommitted = true
			}
			if !stepHasCommit[pk] || c.CommittedOffset > stepCommittedMax[pk] {
				stepCommittedMax[pk] = c.CommittedOffset
				stepHasCommit[pk] = true
			}
		}
	}

	// Determine newly failed (unresolved retryable) offsets from this step's deliveries.
	// Deterministic iteration over touched partitions.
	partKeys := make([]offsetPartitionKey, 0, len(touchedParts))
	for pk := range touchedParts {
		partKeys = append(partKeys, pk)
	}
	sort.Slice(partKeys, func(i, j int) bool {
		if partKeys[i].topic != partKeys[j].topic {
			return partKeys[i].topic < partKeys[j].topic
		}
		return partKeys[i].partition < partKeys[j].partition
	})

	for _, pk := range partKeys {
		st := partMap[pk]
		if st == nil {
			continue
		}
		recs := stepDelivered[pk]
		if len(recs) > 0 {
			// Identify delivered offsets in this step that were NOT committed by stepCommittedMax[pk].
			var uncommitted []int64
			for _, rec := range recs {
				if dlqResolvedInStep[pk][rec.offset] {
					continue
				}
				if stepHasCommit[pk] && rec.offset < stepCommittedMax[pk] {
					continue
				}
				uncommitted = append(uncommitted, rec.offset)
			}
			// Match any remaining untagged DLQ outputs to uncommitted offsets on pk.
			if unmatchedDLQ > 0 && len(uncommitted) > 0 {
				sort.Slice(uncommitted, func(i, j int) bool { return uncommitted[i] < uncommitted[j] })
				keep := uncommitted[:0]
				for _, off := range uncommitted {
					if unmatchedDLQ > 0 {
						markDLQResolved(pk, off)
						unmatchedDLQ--
						continue
					}
					keep = append(keep, off)
				}
				uncommitted = keep
			}
			// Mark uncommitted offsets as failed when the step errored, had a gateway error,
			// or issued a partial commit leaving trailing delivered offsets uncommitted.
			partialCommit := stepHasCommit[pk] && len(uncommitted) > 0
			if len(uncommitted) > 0 && (stepFailed || hasGatewayErr || partialCommit) {
				for _, off := range uncommitted {
					st.failedOffsets[off] = true
				}
				ev.ruleCases[idx]++
			}
		} else if unmatchedDLQ > 0 && len(st.failedOffsets) > 0 {
			// In-place retry step expiring failed offset(s) to DLQ without commit.
			for _, f := range sortedInt64Keys(st.failedOffsets) {
				if unmatchedDLQ <= 0 {
					break
				}
				markDLQResolved(pk, f)
				unmatchedDLQ--
			}
		}
		if len(recs) > 0 && !isRebalanceStep {
			st.rebalanced = false
		}
	}

	// Enforce retry_containment immediately on any touched partition that ends
	// the step with unresolved failed offsets (except during a rebalance revocation
	// step or when the step's only failure was a broker commit-coordinator error
	// on CommitSink, where the consumer relies on a subsequent coordinator rebalance).
	if !isRebalanceStep && !onlyCommitGatewayErr {
		containment := r.EffectiveRetryContainment()
		for _, pk := range partKeys {
			st := partMap[pk]
			if st == nil || len(st.failedOffsets) == 0 {
				continue
			}
			failed := sortedInt64Keys(st.failedOffsets)
			minFailed := failed[0]
			rewound := st.hasSeek && st.seekOffset <= minFailed
			paused := st.paused
			satisfied := false
			switch containment {
			case kconfig.RetryContainmentRewind:
				satisfied = rewound
			case kconfig.RetryContainmentPause:
				satisfied = paused
			default: // RetryContainmentRewindOrPause
				satisfied = rewound || paused
			}
			if !satisfied {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("offset_safety violated (retry_containment=%s): partition %s left unresolved failed offset(s) %v without %s",
						containment, pk, failed, describeContainmentExpectation(containment, seekSink, minFailed)),
				}
			}
		}
	}
	return nil
}

func describeContainmentExpectation(containment, seekSink string, minFailed int64) string {
	switch containment {
	case kconfig.RetryContainmentRewind:
		return fmt.Sprintf("%s rewind to <= %d", seekSink, minFailed)
	case kconfig.RetryContainmentPause:
		return "kafka:pause holding subsequent batches"
	default:
		return fmt.Sprintf("%s rewind to <= %d or kafka:pause", seekSink, minFailed)
	}
}

func firstNonEmptyJSONField(data []byte, paths ...string) string {
	for _, p := range paths {
		for _, v := range extractJSONPathValues(data, p) {
			if s := formatJSONKey(v); s != "" {
				return s
			}
		}
	}
	return ""
}

// --- at_least_once_emit ---

func (ev *declarativeEvaluator) checkAtLeastOnceStep(idx int, r kconfig.InvariantRule, sr StepResult, stepFailed bool) *invViolation {
	isControl := ev.curInput != nil && ev.curInput.Source == "kafka:control"
	hasGatewayErr := stepHasGatewayError(sr)

	// Determine whether this step committed offsets and count matched outputs / DLQ outputs.
	matchedPrimary := 0
	matchedDLQ := 0
	hasCommit := false
	for _, o := range sr.Outputs {
		isPrimary := ruleMatchesSink(r, o.Sink)
		isDLQ := r.DLQSink != "" && sinkMatchesTarget(o.Sink, r.DLQSink)
		if isPrimary {
			matchedPrimary++
		}
		if isDLQ {
			matchedDLQ++
		}
		if isPrimary || isDLQ {
			if keyVal, _, ok := extractOutputDedupKey(o.Data, r.Key); ok {
				ev.atLeastOnceEmittedKeys[idx][keyVal] = true
			}
		}
		if sinkMatchesTarget(o.Sink, "kafka:commit") {
			hasCommit = true
		}
	}
	if matchedPrimary+matchedDLQ > 0 && ev.curInput != nil {
		for _, k := range extractInputDedupKeys(ev.curInput, r.Key) {
			ev.atLeastOnceEmittedKeys[idx][k] = true
		}
		ev.atLeastOnceEmittedInputs[idx][ev.curInput.Source+"\x00"+string(ev.curInput.Data)] = true
	}

	// Check payload consistency on retry across all emits to the target sink
	// (including retry steps, rebalance redeliveries, and control retry/drain steps).
	if r.ConsistentPayloadOnRetry {
		seen := ev.atLeastOncePayloads[idx]
		for _, o := range sr.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			keyVal, keyLabel, ok := extractOutputDedupKey(o.Data, r.Key)
			if !ok {
				continue
			}
			ev.ruleCases[idx]++
			canon := canonicalizeJSONIgnoring(o.Data, r.IgnoreFields)
			ck := o.Sink + "\x00" + keyVal
			if prev, exists := seen[ck]; exists {
				if prev.canonical != canon {
					return &invViolation{
						name: r.Name,
						seq:  sr.Seq,
						detail: fmt.Sprintf("duplicate emit on dedup key changed payload: sink %q %s=%s differed between step seq %d and step seq %d",
							o.Sink, keyLabel, keyVal, prev.seq, sr.Seq),
					}
				}
			} else {
				seen[ck] = payloadSeen{seq: sr.Seq, canonical: canon}
			}
		}
	}

	// Control steps (rebalance/retry/drain) are not business input events for drop detection.
	if isControl {
		return nil
	}

	// If the incoming batch landed on an already-paused partition and was held
	// (no outputs and no commit), it is waiting for resume/drain rather than dropped.
	if ev.isHeldPausedInput(ev.curInput) && !hasCommit && matchedPrimary == 0 && matchedDLQ == 0 {
		return nil
	}

	// Check no-drop on resolved (non-failed, non-gateway-error) OR committed input steps.
	// If this input (or every record key in it) was already emitted to sink/dlq_sink
	// on an earlier retry attempt (e.g. a checkpointed saga retry preserving Progress),
	// it has already been delivered at least once.
	stepResolved := (!stepFailed && !hasGatewayErr) || hasCommit
	if stepResolved {
		ev.ruleCases[idx]++
		if matchedPrimary+matchedDLQ == 0 && !ev.alreadyDeliveredAtLeastOnce(idx, r, ev.curInput) {
			dlqNote := ""
			if r.DLQSink != "" {
				dlqNote = fmt.Sprintf(" or dlq_sink %q", r.DLQSink)
			}
			return &invViolation{
				name: r.Name,
				seq:  sr.Seq,
				detail: fmt.Sprintf("at_least_once_emit violated on step seq %d: resolved input produced 0 outputs on %s%s",
					sr.Seq, sinkLabel(r), dlqNote),
			}
		}
	}
	return nil
}

func (ev *declarativeEvaluator) alreadyDeliveredAtLeastOnce(idx int, r kconfig.InvariantRule, in *kavach.Input) bool {
	if in == nil {
		return false
	}
	if r.Key != "" {
		inKeys := extractInputDedupKeys(in, r.Key)
		if len(inKeys) > 0 {
			for _, k := range inKeys {
				if !ev.atLeastOnceEmittedKeys[idx][k] {
					return false
				}
			}
			return true
		}
	}
	return ev.atLeastOnceEmittedInputs[idx][in.Source+"\x00"+string(in.Data)]
}

func extractInputDedupKeys(in *kavach.Input, keyPath string) []string {
	if in == nil || keyPath == "" {
		return nil
	}
	if strings.HasPrefix(in.Source, "kafka-batch:") {
		delivered := extractStepDeliveredOffsets(in)
		var out []string
		for _, recs := range delivered {
			for _, rec := range recs {
				if k, _, ok := extractOutputDedupKey(rec.value, keyPath); ok {
					out = append(out, k)
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if k, _, ok := extractOutputDedupKey(in.Data, keyPath); ok {
		return []string{k}
	}
	return nil
}

func (ev *declarativeEvaluator) isHeldPausedInput(in *kavach.Input) bool {
	if in == nil || len(ev.pausedParts) == 0 {
		return false
	}
	if !strings.HasPrefix(in.Source, "kafka:") && !strings.HasPrefix(in.Source, "kafka-batch:") {
		return false
	}
	delivered := extractStepDeliveredOffsets(in)
	if len(delivered) == 0 {
		return false
	}
	for pk := range delivered {
		if !ev.pausedParts[pk] {
			return false
		}
	}
	return true
}

func extractOutputDedupKey(data []byte, keyPath string) (keyVal string, keyLabel string, ok bool) {
	if keyPath != "" {
		for _, v := range extractJSONPathValues(data, keyPath) {
			if ks := formatJSONKey(v); ks != "" {
				return ks, "key " + keyPath, true
			}
		}
		return "", "", false
	}
	if k := extractEffectKey(data); k != "" {
		return k, "key", true
	}
	return "", "", false
}

// canonicalizeJSONIgnoring parses data as JSON, removes every path in
// ignoreFields, normalizes numeric representations and sorts object keys,
// returning deterministic canonical bytes (or trimmed raw string for non-JSON).
func canonicalizeJSONIgnoring(data []byte, ignoreFields []string) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ""
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return string(trimmed)
	}
	for _, p := range ignoreFields {
		steps := parseJSONPath(p)
		if len(steps) > 0 {
			root, _ = deleteJSONNode(root, steps)
		}
	}
	norm := normalizeJSONForCompare(root)
	b, err := json.Marshal(norm)
	if err != nil {
		return string(trimmed)
	}
	return string(b)
}

func normalizeJSONForCompare(node any) any {
	switch x := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			out[k] = normalizeJSONForCompare(v)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, v := range x {
			out[i] = normalizeJSONForCompare(v)
		}
		return out
	case json.Number:
		s := x.String()
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			return iv
		}
		if fv, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
			if math.Trunc(fv) == fv && fv >= -1e15 && fv <= 1e15 {
				return int64(fv)
			}
			return fv
		}
		return s
	default:
		return x
	}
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
	// Deterministic fallback match without driver prefix.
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
		// 1. sink_semantics_conflict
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

		// 2. saga_early_emit_conflict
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
		Passed:       true,
		Rules:        make([]RuleCheckResult, len(rules)),
		LintWarnings: LintRules(opts.Sinks, rules),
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
				var missReason string
				if r.Kind == kconfig.KindAtLeastOnceEmit && r.ConsistentPayloadOnRetry {
					// Verify BOTH drop detection AND duplicate-payload divergence detection.
					dropCaught, payloadCaught := false, false
					var dropDetail, payloadDetail string
					for _, cr := range cleanRuns {
						if !dropCaught {
							mutRes, mutJ, applied := corruptForRule(r, cr.res, cr.j, cr.baseline)
							if applied {
								if ms := evalSingleRuleOnResult(r, mutRes, cr.baseline, mutJ); ms.Status == InvariantStatusViolated {
									dropCaught = true
									dropDetail = ms.Detail
								}
							}
						}
						if !payloadCaught {
							mutRes, mutJ, applied := corruptAtLeastOncePayloadMutation(r, cr.res, cr.j)
							if applied {
								if ms := evalSingleRuleOnResult(r, mutRes, cr.baseline, mutJ); ms.Status == InvariantStatusViolated {
									payloadCaught = true
									payloadDetail = ms.Detail
								}
							}
						}
						if dropCaught && payloadCaught {
							break
						}
					}
					if dropCaught && payloadCaught {
						caught = true
						caughtDetail = fmt.Sprintf("drop: %s; payload: %s", dropDetail, payloadDetail)
					} else if !dropCaught {
						missReason = fmt.Sprintf("synthetic sink-drop corruption for %s did not trigger rule %q", r.Kind, r.Name)
					} else {
						missReason = fmt.Sprintf("synthetic duplicate-payload corruption for %s did not trigger rule %q (check key %q)", r.Kind, r.Name, r.Key)
					}
				} else {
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
				}
				if caught {
					rr.MutationStatus = "caught"
					rr.MutationDetail = caughtDetail
				} else {
					rr.MutationStatus = "blind"
					if missReason != "" {
						rr.MutationDetail = missReason
					} else {
						rr.MutationDetail = fmt.Sprintf("synthetic corruption for %s did not trigger rule %q", r.Kind, r.Name)
					}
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
	if len(report.LintWarnings) > 0 {
		report.Summary += fmt.Sprintf(", %d lint warning(s)", len(report.LintWarnings))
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
				if r.EffectiveRetryScope() == kconfig.RetryScopeRebalance {
					// Insert a synthetic rebalance boundary + duplicate emit step so
					// retry_scope: rebalance rules catch cross-rebalance duplicates.
					nextSeq := nextStepSeq(mutRes, mutJ)
					rebalIn := journal.Record{
						Seq:    nextSeq,
						Type:   journal.TypeInput,
						Source: "kafka:control",
						Data:   []byte(`{"op":"rebalance"}`),
					}
					dupSeq := nextSeq + 1
					dupIn := journal.Record{
						Seq:    dupSeq,
						Type:   journal.TypeInput,
						Source: "kafka:redelivery",
						Data:   []byte(`{}`),
					}
					if mutJ != nil {
						mutJ.Records = append(mutJ.Records, rebalIn, dupIn)
					}
					mutRes.Steps = append(mutRes.Steps,
						StepResult{Seq: nextSeq},
						StepResult{Seq: dupSeq, Outputs: []kavach.Output{{Sink: o.Sink, Data: clone(o.Data)}}},
					)
					return mutRes, mutJ, true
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

	case kconfig.KindCausalOrder:
		return corruptForCausalOrder(r, mutRes, mutJ)

	case kconfig.KindOffsetSafety:
		return corruptForOffsetSafety(r, mutRes, mutJ)

	case kconfig.KindAtLeastOnceEmit:
		return corruptAtLeastOnceDropMutation(r, mutRes, mutJ)
	}
	return mutRes, mutJ, false
}

func nextStepSeq(res *Result, j *journal.Journal) uint64 {
	var maxSeq uint64
	if res != nil {
		for _, sr := range res.Steps {
			if sr.Seq > maxSeq {
				maxSeq = sr.Seq
			}
		}
	}
	if j != nil {
		for _, rec := range j.Records {
			if rec.Seq > maxSeq {
				maxSeq = rec.Seq
			}
		}
	}
	return maxSeq + 1
}

func corruptForCausalOrder(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) (*Result, *journal.Journal, bool) {
	if r.EffectiveScope() == kconfig.ScopeTrace {
		stepCtxBySeq, stepCtxList := extractJournalStepContexts(mutJ)
		type effectLoc struct {
			si int
			ei int
		}
		beforeByKey := map[string]effectLoc{}
		afterByKey := map[string]effectLoc{}
		var keyOrder []string

		for si := range mutRes.Steps {
			var curIn *kavach.Input
			if ctx, ok := stepCtxBySeq[mutRes.Steps[si].Seq]; ok {
				curIn = ctx.input
			} else if si < len(stepCtxList) {
				curIn = stepCtxList[si].input
			}
			effects := effectiveStepEffects(mutRes.Steps[si])
			for ei, e := range effects {
				if e.Err != "" {
					continue
				}
				isBefore := sinkMatchesTarget(e.Target, r.Before)
				isAfter := matchesAnyTarget(e.Target, r.After)
				if !isBefore && !isAfter {
					continue
				}
				ck, ok := extractCausalKeyForMutant(r.Key, e, curIn)
				if !ok {
					continue
				}
				if isBefore {
					if _, exists := beforeByKey[ck]; !exists {
						beforeByKey[ck] = effectLoc{si: si, ei: ei}
						keyOrder = append(keyOrder, ck)
					}
				}
				if isAfter {
					if _, exists := afterByKey[ck]; !exists {
						afterByKey[ck] = effectLoc{si: si, ei: ei}
					}
				}
			}
		}

		for _, ck := range keyOrder {
			bl := beforeByKey[ck]
			al, hasAfter := afterByKey[ck]
			if !hasAfter {
				continue
			}
			if bl.si == al.si && bl.ei < al.ei {
				if len(mutRes.Steps[bl.si].Effects) == 0 {
					mutRes.Steps[bl.si].Effects = effectiveStepEffects(mutRes.Steps[bl.si])
				}
				effs := mutRes.Steps[bl.si].Effects
				effs[bl.ei], effs[al.ei] = effs[al.ei], effs[bl.ei]
				effs[bl.ei].Order = bl.ei
				effs[al.ei].Order = al.ei
				return mutRes, mutJ, true
			}
			if bl.si < al.si {
				if len(mutRes.Steps[bl.si].Effects) == 0 {
					mutRes.Steps[bl.si].Effects = effectiveStepEffects(mutRes.Steps[bl.si])
				}
				if len(mutRes.Steps[al.si].Effects) == 0 {
					mutRes.Steps[al.si].Effects = effectiveStepEffects(mutRes.Steps[al.si])
				}
				movedBefore := mutRes.Steps[bl.si].Effects[bl.ei]
				// Remove before from bl.si.
				bEffs := mutRes.Steps[bl.si].Effects
				mutRes.Steps[bl.si].Effects = append(bEffs[:bl.ei], bEffs[bl.ei+1:]...)
				for k := range mutRes.Steps[bl.si].Effects {
					mutRes.Steps[bl.si].Effects[k].Order = k
				}
				// If require_before_present == false, re-insert before AFTER after in al.si
				// so the inverted order still violates causal_order.
				if !r.EffectiveRequireBeforePresent() {
					movedBefore.Order = len(mutRes.Steps[al.si].Effects)
					mutRes.Steps[al.si].Effects = append(mutRes.Steps[al.si].Effects, movedBefore)
				}
				return mutRes, mutJ, true
			}
		}
		return mutRes, mutJ, false
	}

	// Scope: "step" — swap first succeeded `before` and first succeeded `after`
	// within an exercising step (or drop `before` when require_before_present).
	for si := range mutRes.Steps {
		effects := effectiveStepEffects(mutRes.Steps[si])
		if len(effects) == 0 {
			continue
		}
		firstBefore := -1
		firstAfter := -1
		for ei, e := range effects {
			if e.Err != "" {
				continue
			}
			if firstBefore == -1 && sinkMatchesTarget(e.Target, r.Before) {
				firstBefore = ei
			}
			if firstAfter == -1 && matchesAnyTarget(e.Target, r.After) {
				firstAfter = ei
			}
		}
		if firstBefore >= 0 && firstAfter >= 0 && firstBefore < firstAfter {
			if len(mutRes.Steps[si].Effects) == 0 {
				mutRes.Steps[si].Effects = effects
			}
			effs := mutRes.Steps[si].Effects
			effs[firstBefore], effs[firstAfter] = effs[firstAfter], effs[firstBefore]
			effs[firstBefore].Order = firstBefore
			effs[firstAfter].Order = firstAfter
			return mutRes, mutJ, true
		}
	}
	return mutRes, mutJ, false
}

func extractCausalKeyForMutant(keyPath string, e EffectEvent, curIn *kavach.Input) (string, bool) {
	if keyPath == "" {
		return "<global>", true
	}
	if len(e.Data) > 0 {
		for _, v := range extractJSONPathValues(e.Data, keyPath) {
			if k := formatJSONKey(v); k != "" {
				return k, true
			}
		}
	}
	if curIn != nil && len(curIn.Data) > 0 {
		for _, v := range extractJSONPathValues(curIn.Data, keyPath) {
			if k := formatJSONKey(v); k != "" {
				return k, true
			}
		}
	}
	return "", false
}

func corruptForOffsetSafety(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) (*Result, *journal.Journal, bool) {
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(mutJ)
	ruleTopic := ""
	if r.Source != "" {
		ruleTopic = kafkaTopicFromSource(r.Source)
	}

	// Only mutate when the clean run actually exercised BOTH r.Source and r.CommitSink
	// so rules with typo'd source or commit_sink stay "blind".
	sawSource := false
	sawCommit := false
	var targetPK offsetPartitionKey
	var maxDelivered int64 = -1
	failedStepIdx := -1
	var failedOffset int64

	for si, sr := range mutRes.Steps {
		var curIn *kavach.Input
		if ctx, ok := stepCtxBySeq[sr.Seq]; ok {
			curIn = ctx.input
		} else if si < len(stepCtxList) {
			curIn = stepCtxList[si].input
		}
		var stepOffs []int64
		var stepPK offsetPartitionKey
		if curIn != nil && r.MatchesOffsetSource(curIn.Source) {
			delivered := extractStepDeliveredOffsets(curIn)
			for pk, recs := range delivered {
				sawSource = true
				stepPK = pk
				for _, rec := range recs {
					stepOffs = append(stepOffs, rec.offset)
					if rec.offset > maxDelivered {
						maxDelivered = rec.offset
						targetPK = pk
					}
				}
			}
		}
		var stepCommitOff int64 = -1
		for _, o := range sr.Outputs {
			if sinkMatchesTarget(o.Sink, r.CommitSink) {
				if c, ok := parseCommitOutput(o.Data, ruleTopic); ok {
					if ruleTopic == "" || c.Topic == "" || c.Topic == ruleTopic {
						sawCommit = true
						stepCommitOff = c.CommittedOffset
						if maxDelivered < 0 {
							targetPK = offsetPartitionKey{topic: c.Topic, partition: c.Partition}
						}
					}
				}
			}
		}
		// Detect if this step already had an uncommitted failed offset (e.g. pause/seek trace).
		if failedStepIdx < 0 && len(stepOffs) > 0 {
			sort.Slice(stepOffs, func(i, j int) bool { return stepOffs[i] < stepOffs[j] })
			for _, off := range stepOffs {
				if (stepCommitOff >= 0 && off >= stepCommitOff) || (stepCommitOff < 0 && (sr.Error != "" || stepHasGatewayError(sr))) {
					failedStepIdx = si
					failedOffset = off
					targetPK = stepPK
					break
				}
			}
		}
	}

	if !sawSource || !sawCommit {
		return mutRes, mutJ, false
	}
	if targetPK.topic == "" {
		targetPK.topic = ruleTopic
	}

	// If forbid_commit_past_failed is false, corrupt by committing past maxDelivered + 1.
	if !r.EffectiveForbidCommitPastFailed() {
		nextSeq := nextStepSeq(mutRes, mutJ)
		badCommit, _ := json.Marshal(commitOutputWire{
			Topic:           targetPK.topic,
			Partition:       targetPK.partition,
			CommittedOffset: maxDelivered + 5,
			RecordOffsets:   []int64{maxDelivered + 4},
		})
		if mutJ != nil {
			mutJ.Records = append(mutJ.Records, journal.Record{
				Seq:    nextSeq,
				Type:   journal.TypeInput,
				Source: "kafka:control",
				Data:   []byte(`{"op":"drain"}`),
			})
		}
		mutRes.Steps = append(mutRes.Steps, StepResult{
			Seq:     nextSeq,
			Outputs: []kavach.Output{{Sink: r.CommitSink, Data: badCommit}},
		})
		return mutRes, mutJ, true
	}

	// Case 1: Existing trace already had a failed/paused/rewound step; inject a
	// synthetic follow-up batch committing past failedOffset immediately after it.
	if failedStepIdx >= 0 {
		nextSeq := nextStepSeq(mutRes, mutJ)
		skipOff := failedOffset + 1
		batchData, _ := json.Marshal([]kafkaBatchRecordWire{{Offset: skipOff, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{}`))}})
		badCommit, _ := json.Marshal(commitOutputWire{
			Topic:           targetPK.topic,
			Partition:       targetPK.partition,
			CommittedOffset: failedOffset + 2,
			RecordOffsets:   []int64{skipOff},
		})
		injIn := journal.Record{
			Seq:      nextSeq,
			Type:     journal.TypeInput,
			Source:   "kafka-batch:" + targetPK.topic,
			Position: fmt.Sprintf("%d:%d-%d", targetPK.partition, skipOff, skipOff),
			Data:     batchData,
		}
		injStep := StepResult{
			Seq:     nextSeq,
			Outputs: []kavach.Output{{Sink: r.CommitSink, Data: badCommit}},
		}
		if mutJ != nil {
			mutJ.Records = append(mutJ.Records, injIn)
		}
		steps := make([]StepResult, 0, len(mutRes.Steps)+1)
		steps = append(steps, mutRes.Steps[:failedStepIdx+1]...)
		steps = append(steps, injStep)
		steps = append(steps, mutRes.Steps[failedStepIdx+1:]...)
		mutRes.Steps = steps
		return mutRes, mutJ, true
	}

	// Case 2: Clean healthy trace (no failures yet) — append a synthetic paused
	// partial-failure batch [M+1, M+2] (committing M+1, leaving M+2 failed) followed
	// by a batch [M+3] committing M+4 past failed offset M+2.
	seqA := nextStepSeq(mutRes, mutJ)
	seqB := seqA + 1
	off1 := maxDelivered + 1
	off2 := maxDelivered + 2
	off3 := maxDelivered + 3

	batchA, _ := json.Marshal([]kafkaBatchRecordWire{
		{Offset: off1, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{"seq":1}`))},
		{Offset: off2, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{"seq":2}`))},
	})
	batchB, _ := json.Marshal([]kafkaBatchRecordWire{
		{Offset: off3, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{"seq":3}`))},
	})
	pauseData, _ := json.Marshal(map[string]any{"topic": targetPK.topic, "partitions": []int32{targetPK.partition}})
	commitA, _ := json.Marshal(commitOutputWire{
		Topic:           targetPK.topic,
		Partition:       targetPK.partition,
		CommittedOffset: off2,
		RecordOffsets:   []int64{off1},
	})
	commitB, _ := json.Marshal(commitOutputWire{
		Topic:           targetPK.topic,
		Partition:       targetPK.partition,
		CommittedOffset: off3 + 1,
		RecordOffsets:   []int64{off3},
	})
	if mutJ != nil {
		mutJ.Records = append(mutJ.Records,
			journal.Record{
				Seq:      seqA,
				Type:     journal.TypeInput,
				Source:   "kafka-batch:" + targetPK.topic,
				Position: fmt.Sprintf("%d:%d-%d", targetPK.partition, off1, off2),
				Data:     batchA,
			},
			journal.Record{
				Seq:      seqB,
				Type:     journal.TypeInput,
				Source:   "kafka-batch:" + targetPK.topic,
				Position: fmt.Sprintf("%d:%d-%d", targetPK.partition, off3, off3),
				Data:     batchB,
			},
		)
	}
	mutRes.Steps = append(mutRes.Steps,
		StepResult{
			Seq:   seqA,
			Error: "synthetic retryable failure",
			Outputs: []kavach.Output{
				{Sink: "kafka:pause", Data: pauseData},
				{Sink: r.CommitSink, Data: commitA},
			},
		},
		StepResult{
			Seq:     seqB,
			Outputs: []kavach.Output{{Sink: r.CommitSink, Data: commitB}},
		},
	)
	return mutRes, mutJ, true
}

func corruptAtLeastOnceDropMutation(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) (*Result, *journal.Journal, bool) {
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(mutJ)
	for si := range mutRes.Steps {
		sr := &mutRes.Steps[si]
		if sr.Error != "" || sr.Panic != "" || sr.Crash != "" || sr.Timeout != "" {
			continue
		}
		var curIn *kavach.Input
		if ctx, ok := stepCtxBySeq[sr.Seq]; ok {
			curIn = ctx.input
		} else if si < len(stepCtxList) {
			curIn = stepCtxList[si].input
		}
		if curIn != nil && curIn.Source == "kafka:control" {
			continue
		}
		found := false
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) || (r.DLQSink != "" && sinkMatchesTarget(o.Sink, r.DLQSink)) {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		kept := make([]kavach.Output, 0, len(sr.Outputs))
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) || (r.DLQSink != "" && sinkMatchesTarget(o.Sink, r.DLQSink)) {
				continue
			}
			kept = append(kept, o)
		}
		sr.Outputs = kept
		return mutRes, mutJ, true
	}
	return mutRes, mutJ, false
}

func corruptAtLeastOncePayloadMutation(r kconfig.InvariantRule, res *Result, j *journal.Journal) (*Result, *journal.Journal, bool) {
	mutRes := cloneResultForMutation(res)
	mutJ := cloneJournalForMutation(j)
	for si := range mutRes.Steps {
		for oi, o := range mutRes.Steps[si].Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if _, _, hasKey := extractOutputDedupKey(o.Data, r.Key); !hasKey {
				continue
			}
			mutData := mutatePayloadPreservingKey(o.Data)
			dup := kavach.Output{Sink: o.Sink, Data: mutData}
			outs := make([]kavach.Output, 0, len(mutRes.Steps[si].Outputs)+1)
			outs = append(outs, mutRes.Steps[si].Outputs[:oi+1]...)
			outs = append(outs, dup)
			outs = append(outs, mutRes.Steps[si].Outputs[oi+1:]...)
			mutRes.Steps[si].Outputs = outs
			return mutRes, mutJ, true
		}
	}
	return mutRes, mutJ, false
}

func mutatePayloadPreservingKey(data []byte) []byte {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&m); err == nil && m != nil {
		m["__kavach_mutated_payload__"] = true
		if b, err := json.Marshal(m); err == nil {
			return b
		}
	}
	out := make([]byte, len(data)+len("_mutated"))
	copy(out, data)
	copy(out[len(data):], "_mutated")
	return out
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
		cp.Effects = cloneEffects(sr.Effects)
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
