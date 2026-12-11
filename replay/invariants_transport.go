package replay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// v0.5 Pillar 3 Evaluators: causal_order, offset_safety, at_least_once_emit.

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
		clear(ev.pausedParts)
		return
	}
	for pk := range targets {
		delete(ev.pausedParts, pk)
	}
}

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

func extractCausalKey(keyPath string, e EffectEvent, curIn *kavach.Input) (string, bool) {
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

func formatCausalKeySuffix(keyPath, keyVal string) string {
	if keyPath == "" {
		return ""
	}
	return fmt.Sprintf(" (key %s=%s)", keyPath, keyVal)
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
			ck, ok := extractCausalKey(r.Key, e, ev.curInput)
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
			if isAfter && !st.beforeSeen {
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
		return nil
	}

	// Default scope: "step".
	// When a preceding step paused the partition (kafka:pause) after `before`
	// already succeeded while an `after` effect failed retryably, `after` effects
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
	sawBeforeOK, sawAfterFailed, sawPause, sawResume := false, false, false, false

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

// --- offset_safety ---

type deliveredRecordMeta struct {
	offset int64
	key    []byte
	value  []byte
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
		if p, err := strconv.ParseInt(strings.TrimSpace(partStr), 10, 32); err == nil {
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
			var recs []kafkaBatchRecord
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
			out[pk] = append(out[pk], deliveredRecordMeta{offset: off, value: in.Data})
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

func jsonHasField(data []byte, field string) bool {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return false
	}
	_, ok := raw[field]
	return ok
}

func parseCommitOutput(data []byte, fallbackTopic string) (commitOutputWire, bool) {
	if !jsonHasField(data, "committed_offset") {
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
	if !jsonHasField(data, "offset") {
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

	stepDelivered := map[offsetPartitionKey][]deliveredRecordMeta{}
	stepDeliveredSet := map[offsetPartitionKey]map[int64]bool{}
	touchedParts := map[offsetPartitionKey]bool{}
	if ev.curInput != nil && r.MatchesOffsetSource(ev.curInput.Source) {
		for pk, recs := range extractStepDeliveredOffsets(ev.curInput) {
			st := getState(pk)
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

	unmatchedDLQ := resolveStepDLQOutputs(r.DLQSink, ruleTopic, sr.Outputs, stepDelivered, markDLQResolved)

	stepCommittedMax := map[offsetPartitionKey]int64{}
	stepHasCommit := map[offsetPartitionKey]bool{}

	applyPauseToggle := func(data []byte, paused bool) {
		p, ok := parsePauseOutput(data)
		if !ok || !topicMatchesRule(p.topic) {
			return
		}
		topic := p.topic
		if topic == "" {
			topic = ruleTopic
		}
		for _, part := range p.partitions {
			pk := offsetPartitionKey{topic: topic, partition: part}
			getState(pk).paused = paused
			touchedParts[pk] = true
			if paused {
				ev.ruleCases[idx]++
			}
		}
	}

	for _, o := range sr.Outputs {
		switch {
		case sinkMatchesTarget(o.Sink, "kafka:pause"):
			applyPauseToggle(o.Data, true)
		case sinkMatchesTarget(o.Sink, "kafka:resume"):
			applyPauseToggle(o.Data, false)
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

			if st.hasDelivered && c.CommittedOffset > st.maxDelivered+1 {
				return &invViolation{
					name: r.Name,
					seq:  sr.Seq,
					detail: fmt.Sprintf("offset_safety violated (commit_exceeds_fetched): %s advanced partition %s committed_offset to %d exceeding max delivered offset %d + 1",
						r.CommitSink, pk, c.CommittedOffset, st.maxDelivered),
				}
			}

			resolveCommittedFailedOffsets(st, c, stepDelivered[pk], stepDeliveredSet[pk], stepFailed, hasGatewayErr, isRebalanceStep)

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

	partKeys := sortedPartitionKeys(touchedParts)
	for _, pk := range partKeys {
		st := partMap[pk]
		if st == nil {
			continue
		}
		recs := stepDelivered[pk]
		if len(recs) > 0 {
			var uncommitted []int64
			for _, rec := range recs {
				if dlqResolvedInStep[pk][rec.offset] || (stepHasCommit[pk] && rec.offset < stepCommittedMax[pk]) {
					continue
				}
				uncommitted = append(uncommitted, rec.offset)
			}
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
			partialCommit := stepHasCommit[pk] && len(uncommitted) > 0
			if len(uncommitted) > 0 && (stepFailed || hasGatewayErr || partialCommit) {
				for _, off := range uncommitted {
					st.failedOffsets[off] = true
				}
				ev.ruleCases[idx]++
			}
		} else if unmatchedDLQ > 0 && len(st.failedOffsets) > 0 {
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

	if !isRebalanceStep && !onlyCommitGatewayErr {
		return checkOffsetRetryContainment(r, sr.Seq, seekSink, partKeys, partMap)
	}
	return nil
}

func resolveStepDLQOutputs(
	dlqSink, ruleTopic string,
	outputs []kavach.Output,
	stepDelivered map[offsetPartitionKey][]deliveredRecordMeta,
	markDLQResolved func(offsetPartitionKey, int64),
) int {
	if dlqSink == "" {
		return 0
	}
	unmatchedDLQ := 0
	for _, dlqOut := range outputs {
		if !sinkMatchesTarget(dlqOut.Sink, dlqSink) {
			continue
		}
		matched := false
		if offs := extractJSONPathValues(dlqOut.Data, "$.offset"); len(offs) > 0 {
			if f, ok := toFloat64(offs[0]); ok {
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
				markDLQResolved(offsetPartitionKey{topic: topic, partition: part}, int64(f))
				matched = true
			}
		}
		if !matched && len(stepDelivered) > 0 {
			if dlqID := firstNonEmptyJSONField(dlqOut.Data, "$.transaction_id", "$.id", "$.key"); dlqID != "" {
				for pk, recs := range stepDelivered {
					for _, rec := range recs {
						if (len(rec.value) > 0 && firstNonEmptyJSONField(rec.value, "$.transaction_id", "$.id", "$.key") == dlqID) ||
							(len(rec.key) > 0 && string(rec.key) == dlqID) {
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
	return unmatchedDLQ
}

func resolveCommittedFailedOffsets(
	st *offsetPartitionState,
	c commitOutputWire,
	deliveredRecs []deliveredRecordMeta,
	deliveredSet map[int64]bool,
	stepFailed, hasGatewayErr, isRebalanceStep bool,
) {
	recOffSet := make(map[int64]bool, len(c.RecordOffsets))
	for _, ro := range c.RecordOffsets {
		recOffSet[ro] = true
	}
	hasMinDelivered := false
	var minDeliveredInStep int64
	for _, rec := range deliveredRecs {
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
		if recOffSet[f] || (deliveredSet[f] && !stepFailed && !hasGatewayErr) || inPlacePausedRetry || postRebalanceRedelivery {
			delete(st.failedOffsets, f)
		}
	}
	if postRebalanceRedelivery {
		st.rebalanced = false
	}
}

func sortedPartitionKeys(m map[offsetPartitionKey]bool) []offsetPartitionKey {
	keys := make([]offsetPartitionKey, 0, len(m))
	for pk := range m {
		keys = append(keys, pk)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].topic != keys[j].topic {
			return keys[i].topic < keys[j].topic
		}
		return keys[i].partition < keys[j].partition
	})
	return keys
}

func checkOffsetRetryContainment(
	r kconfig.InvariantRule,
	seq uint64,
	seekSink string,
	partKeys []offsetPartitionKey,
	partMap map[offsetPartitionKey]*offsetPartitionState,
) *invViolation {
	containment := r.EffectiveRetryContainment()
	for _, pk := range partKeys {
		st := partMap[pk]
		if st == nil || len(st.failedOffsets) == 0 {
			continue
		}
		failed := sortedInt64Keys(st.failedOffsets)
		minFailed := failed[0]
		rewound := st.hasSeek && st.seekOffset <= minFailed
		var satisfied bool
		switch containment {
		case kconfig.RetryContainmentRewind:
			satisfied = rewound
		case kconfig.RetryContainmentPause:
			satisfied = st.paused
		default: // RetryContainmentRewindOrPause
			satisfied = rewound || st.paused
		}
		if !satisfied {
			return &invViolation{
				name: r.Name,
				seq:  seq,
				detail: fmt.Sprintf("offset_safety violated (retry_containment=%s): partition %s left unresolved failed offset(s) %v without %s",
					containment, pk, failed, describeContainmentExpectation(containment, seekSink, minFailed)),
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

	matchedPrimary, matchedDLQ := 0, 0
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

	if isControl {
		return nil
	}
	if ev.isHeldPausedInput(ev.curInput) && !hasCommit && matchedPrimary == 0 && matchedDLQ == 0 {
		return nil
	}
	if (!stepFailed && !hasGatewayErr) || hasCommit {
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
		if inKeys := extractInputDedupKeys(in, r.Key); len(inKeys) > 0 {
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
		var out []string
		for _, recs := range extractStepDeliveredOffsets(in) {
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
		if steps := parseJSONPath(p); len(steps) > 0 {
			root, _ = deleteJSONNode(root, steps)
		}
	}
	b, err := json.Marshal(normalizeJSONForCompare(root))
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
