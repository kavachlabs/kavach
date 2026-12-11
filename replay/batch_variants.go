package replay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

// Pillar 4: batch_commit_advance transport-aware perturbation schedules.

var kafkaCommitFaultErrors = []string{
	"UNKNOWN_MEMBER_ID: coordinator rejected offset commit",
	"NOT_COORDINATOR: group coordinator moved",
}

type kafkaBatchRecord struct {
	Offset      int64             `json:"offset"`
	Partition   *int32            `json:"partition,omitempty"`
	KeyB64      string            `json:"key_b64,omitempty"`
	ValueB64    string            `json:"value_b64,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	TimestampMS int64             `json:"timestamp_ms,omitempty"`
}

type kafkaControlPayload struct {
	Op        string `json:"op"`
	Topic     string `json:"topic,omitempty"`
	Partition *int32 `json:"partition,omitempty"`
}

type parsedKafkaStep struct {
	stepIdx    int
	topic      string
	partition  int32
	records    []kafkaBatchRecord
	reads      []journal.Record
	fromSingle bool
}

type batchCandidate struct {
	cand        candidate
	baseline    map[string]int
	retryDomain string
}

// BatchCommitAdvanceVariants generates transport-aware Kafka consumer-loop
// fault schedules (Section 6.1 Variants A, B, and C) from j.
func BatchCommitAdvanceVariants(j *journal.Journal, limit int) ([]*journal.Journal, error) {
	return BatchCommitAdvanceVariantsWithOptions(j, limit, FaultVariantOptions{})
}

// BatchCommitAdvanceVariantsWithOptions is BatchCommitAdvanceVariants configured by opts.
func BatchCommitAdvanceVariantsWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]*journal.Journal, error) {
	return bundlesToJournals(batchCommitAdvanceBundlesWithOptions(j, limit, opts))
}

func batchCommitAdvanceBundlesWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]variantBundle, error) {
	if excludedKindSet(opts.ExcludeKinds)[KindBatchCommitAdvance] {
		return nil, nil
	}
	if limit <= 0 {
		limit = MaxCandidates
	}
	snap, env, steps, err := variantSource(j)
	if err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		return nil, nil
	}

	base := make([]vstep, len(steps))
	for i, st := range steps {
		base[i] = vstep{input: st.input, reads: st.reads}
	}

	var ksteps []parsedKafkaStep
	for i, st := range steps {
		if ks, ok := parseKafkaStep(i, st); ok && len(ks.records) > 0 {
			ksteps = append(ksteps, ks)
		}
	}
	if len(ksteps) == 0 {
		return nil, nil
	}

	var groupA, groupB, groupC []batchCandidate

	for ki, cur := range ksteps {
		var (
			batchRecs    []kafkaBatchRecord
			batchReads   []journal.Record
			rLast        kafkaBatchRecord
			retryReads   []journal.Record
			faultSlots   []int
			nextStartIdx int
			hasMulti     bool
		)

		prefix := cloneSteps(base[:cur.stepIdx])

		if len(cur.records) >= 2 {
			hasMulti = true
			batchRecs = cloneKafkaBatchRecords(cur.records)
			batchReads = stripKafkaCommitGateways(cur.reads)
			rLast = batchRecs[len(batchRecs)-1]
			retryReads = cloneRecordsSlice(batchReads)
			faultSlots = trailingGatewaySlots(batchReads, 0)
			if len(faultSlots) > 1 {
				faultSlots = faultSlots[:1]
			}
			nextStartIdx = cur.stepIdx + 1
		} else if ki+1 < len(ksteps) &&
			ksteps[ki+1].topic == cur.topic &&
			ksteps[ki+1].partition == cur.partition &&
			ksteps[ki+1].stepIdx == cur.stepIdx+1 {
			nextKS := ksteps[ki+1]
			hasMulti = true
			r1, r2 := cur.records[0], nextKS.records[0]
			if r2.Offset <= r1.Offset {
				r2.Offset = r1.Offset + 1
			}
			batchRecs = []kafkaBatchRecord{r1, r2}
			for _, extra := range nextKS.records[1:] {
				if prev := batchRecs[len(batchRecs)-1].Offset; extra.Offset <= prev {
					extra.Offset = prev + 1
				}
				batchRecs = append(batchRecs, extra)
			}
			rLast = batchRecs[len(batchRecs)-1]
			rPrefixReads := stripKafkaCommitGateways(cur.reads)
			rLastReads := stripKafkaCommitGateways(nextKS.reads)
			batchReads = append(cloneRecordsSlice(rPrefixReads), cloneRecordsSlice(rLastReads)...)
			retryReads = append(cloneRecordsSlice(rLastReads), cloneRecordsSlice(rPrefixReads)...)
			faultSlots = trailingGatewaySlots(batchReads, len(rPrefixReads))
			nextStartIdx = nextKS.stepIdx + 1
		}

		// Variant C (commit_fault_then_rebalance) works for any batch (even 1 record).
		commitBatchRecs, commitBatchReads, commitEndIdx := batchRecs, batchReads, nextStartIdx
		if !hasMulti {
			commitBatchRecs = cloneKafkaBatchRecords(cur.records)
			commitBatchReads = stripKafkaCommitGateways(cur.reads)
			commitEndIdx = cur.stepIdx + 1
		}
		commitBaseline := computeStepBaseline(steps, 0, commitEndIdx, -1)
		commitBatchInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, commitBatchRecs)
		rebalInput := makeKafkaRebalanceInputRecord(cur.topic, cur.partition)
		for _, commitErr := range kafkaCommitFaultErrors {
			faultedReads := append(cloneRecordsSlice(commitBatchReads), journal.Record{
				Type:    journal.TypeGateway,
				Flags:   journal.FlagCritical,
				Gateway: kafkaCommitGateway,
				Error:   commitErr,
			})
			stepsC := append(cloneSteps(prefix),
				vstep{input: commitBatchInput.Clone(), reads: faultedReads},
				vstep{input: rebalInput.Clone()},
				vstep{input: commitBatchInput.Clone(), reads: cloneReadsShiftClock(commitBatchReads, 100*time.Millisecond), incident: true},
			)
			desc := fmt.Sprintf("%s (%s) on %s [%s]: %s + rebalance + redelivery",
				batchCommitAdvancePrefix, batchVariantCommitRebal, commitBatchInput.Source, commitBatchInput.Position, commitErr)
			groupC = append(groupC, batchCandidate{
				cand:        candidate{mutation: desc, steps: stepsC},
				baseline:    commitBaseline,
				retryDomain: RetryDomainBrokerDuplicate,
			})
		}

		if !hasMulti || len(faultSlots) == 0 {
			continue
		}
		if len(faultSlots) > 2 {
			faultSlots = faultSlots[:2]
		}

		failBatchInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, batchRecs)
		batchBaseline := computeStepBaseline(steps, 0, nextStartIdx, -1)
		nextRecs, nextReads := findOrSynthFollowupBatch(ksteps, cur.topic, cur.partition, nextStartIdx, maxBatchOffset(batchRecs), batchRecs[0], cur.reads)
		nextReads = stripKafkaCommitGateways(nextReads)
		nextBatchInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, nextRecs)

		for _, slotIdx := range faultSlots {
			gw := batchReads[slotIdx].Gateway
			errMsg := transientFaultForGateway(gw)
			faultedBatchReads := cloneReadsWithFault(batchReads, slotIdx, errMsg)

			// Variant A: partial_batch_fail_then_next_batch (in_process_retry domain).
			step2Reads := append(
				cloneReadsShiftClock(retryReads, 100*time.Millisecond),
				cloneReadsShiftClock(nextReads, 200*time.Millisecond)...,
			)
			stepsA := append(cloneSteps(prefix),
				vstep{input: failBatchInput.Clone(), reads: faultedBatchReads},
				vstep{input: nextBatchInput.Clone(), reads: step2Reads, incident: true},
			)
			descA := fmt.Sprintf("%s (%s) on %s [%s] (%s): %s -> next batch [%s]",
				batchCommitAdvancePrefix, batchVariantPartialNext, failBatchInput.Source, failBatchInput.Position, gw, errMsg, nextBatchInput.Position)
			groupA = append(groupA, batchCandidate{
				cand:        candidate{mutation: descA, steps: stepsA},
				baseline:    batchBaseline,
				retryDomain: RetryDomainInProcess,
			})

			// Variant B: partial_batch_fail_then_rebalance (rebalance_redelivery domain).
			redeliverInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, []kafkaBatchRecord{rLast})
			stepsB := append(cloneSteps(prefix),
				vstep{input: failBatchInput.Clone(), reads: cloneRecordsSlice(faultedBatchReads)},
				vstep{input: rebalInput.Clone()},
				vstep{input: redeliverInput, reads: cloneReadsShiftClock(retryReads, 100*time.Millisecond), incident: true},
			)
			descB := fmt.Sprintf("%s (%s) on %s [%s] (%s): %s -> rebalance -> redeliver [%s]",
				batchCommitAdvancePrefix, batchVariantPartialRebal, failBatchInput.Source, failBatchInput.Position, gw, errMsg, redeliverInput.Position)
			groupB = append(groupB, batchCandidate{
				cand:        candidate{mutation: descB, steps: stepsB},
				baseline:    batchBaseline,
				retryDomain: RetryDomainRebalance,
			})
		}
	}

	groups := [][]batchCandidate{groupA, groupB, groupC}
	var out []variantBundle
	for round := 0; len(out) < limit; round++ {
		added := false
		for _, g := range groups {
			if round < len(g) && len(out) < limit {
				bc := g[round]
				vj := buildVariant(j.Header.Meta, snap, env, bc.cand.steps, journal.Variant{
					ID:       len(out) + 1,
					Mutation: bc.cand.mutation,
					Kind:     KindBatchCommitAdvance,
				})
				out = append(out, variantBundle{journal: vj, baseline: bc.baseline, retryDomain: bc.retryDomain})
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out, nil
}

func parseKafkaStep(stepIdx int, st *step) (parsedKafkaStep, bool) {
	src := st.input.Source
	if src == kafkaControlSource {
		return parsedKafkaStep{}, false
	}
	if topic, ok := strings.CutPrefix(src, kafkaBatchSourcePrefix); ok && topic != "" {
		var recs []kafkaBatchRecord
		if len(bytes.TrimSpace(st.input.Data)) > 0 {
			if err := json.Unmarshal(st.input.Data, &recs); err != nil {
				return parsedKafkaStep{}, false
			}
		}
		if len(recs) == 0 {
			return parsedKafkaStep{}, false
		}
		return parsedKafkaStep{
			stepIdx:   stepIdx,
			topic:     topic,
			partition: parseKafkaPartitionFromPos(st.input.Position, recs),
			records:   recs,
			reads:     st.reads,
		}, true
	}
	if topic, ok := strings.CutPrefix(src, kafkaSourcePrefix); ok && topic != "" {
		part, off := parseKafkaSinglePosition(st.input.Position, int64(stepIdx))
		rec := kafkaBatchRecord{Offset: off}
		if len(st.input.Data) > 0 {
			rec.ValueB64 = base64.StdEncoding.EncodeToString(st.input.Data)
		}
		return parsedKafkaStep{
			stepIdx:    stepIdx,
			topic:      topic,
			partition:  part,
			records:    []kafkaBatchRecord{rec},
			reads:      st.reads,
			fromSingle: true,
		}, true
	}
	return parsedKafkaStep{}, false
}

func parseKafkaPartitionFromPos(pos string, recs []kafkaBatchRecord) int32 {
	if pStr, _, ok := strings.Cut(pos, ":"); ok {
		if p, err := strconv.ParseInt(strings.TrimSpace(pStr), 10, 32); err == nil {
			return int32(p)
		}
	}
	for _, r := range recs {
		if r.Partition != nil {
			return *r.Partition
		}
	}
	return 0
}

func parseKafkaSinglePosition(pos string, fallbackOffset int64) (int32, int64) {
	var part int32
	off := fallbackOffset
	if pStr, oStr, ok := strings.Cut(pos, ":"); ok {
		if p, err := strconv.ParseInt(strings.TrimSpace(pStr), 10, 32); err == nil {
			part = int32(p)
		}
		if o, err := strconv.ParseInt(strings.TrimSpace(oStr), 10, 64); err == nil {
			off = o
		}
	}
	return part, off
}

func cloneKafkaBatchRecords(in []kafkaBatchRecord) []kafkaBatchRecord {
	out := make([]kafkaBatchRecord, len(in))
	for i, r := range in {
		cp := r
		if r.Partition != nil {
			p := *r.Partition
			cp.Partition = &p
		}
		if r.Headers != nil {
			cp.Headers = make(map[string]string, len(r.Headers))
			for k, v := range r.Headers {
				cp.Headers[k] = v
			}
		}
		out[i] = cp
	}
	return out
}

func makeKafkaBatchInputRecord(topic string, partition int32, recs []kafkaBatchRecord) journal.Record {
	firstOff, lastOff := int64(0), int64(0)
	if len(recs) > 0 {
		firstOff, lastOff = recs[0].Offset, recs[0].Offset
		for _, r := range recs[1:] {
			firstOff = min(firstOff, r.Offset)
			lastOff = max(lastOff, r.Offset)
		}
	}
	data, _ := json.Marshal(recs)
	return journal.Record{
		Type:     journal.TypeInput,
		Source:   kafkaBatchSourcePrefix + topic,
		Position: fmt.Sprintf("%d:%d-%d", partition, firstOff, lastOff),
		Data:     data,
	}
}

func makeKafkaRebalanceInputRecord(topic string, partition int32) journal.Record {
	p := partition
	data, _ := json.Marshal(kafkaControlPayload{Op: "rebalance", Topic: topic, Partition: &p})
	return journal.Record{
		Type:     journal.TypeInput,
		Source:   kafkaControlSource,
		Position: fmt.Sprintf("%s:%d", topic, partition),
		Data:     data,
	}
}

func maxBatchOffset(recs []kafkaBatchRecord) int64 {
	if len(recs) == 0 {
		return 0
	}
	m := recs[0].Offset
	for _, r := range recs[1:] {
		m = max(m, r.Offset)
	}
	return m
}

func stripKafkaCommitGateways(reads []journal.Record) []journal.Record {
	if len(reads) == 0 {
		return nil
	}
	out := make([]journal.Record, 0, len(reads))
	for _, r := range reads {
		if r.Type == journal.TypeGateway && sameGatewayName(r.Gateway, kafkaCommitGateway) {
			continue
		}
		out = append(out, r.Clone())
	}
	return out
}

func trailingGatewaySlots(reads []journal.Record, minIdx int) []int {
	if minIdx < 0 {
		minIdx = 0
	}
	var slots []int
	for i := len(reads) - 1; i >= minIdx; i-- {
		r := reads[i]
		if r.Type == journal.TypeGateway && r.Error == "" && !sameGatewayName(r.Gateway, kafkaCommitGateway) {
			slots = append(slots, i)
		}
	}
	return slots
}

func findOrSynthFollowupBatch(
	ksteps []parsedKafkaStep,
	topic string,
	partition int32,
	minStepIdx int,
	prevMaxOffset int64,
	templateRec kafkaBatchRecord,
	templateReads []journal.Record,
) ([]kafkaBatchRecord, []journal.Record) {
	for _, ks := range ksteps {
		if ks.stepIdx >= minStepIdx && ks.topic == topic && ks.partition == partition && len(ks.records) > 0 {
			recs := cloneKafkaBatchRecords(ks.records)
			nextOff := prevMaxOffset + 1
			for i := range recs {
				if recs[i].Offset < nextOff {
					recs[i].Offset = nextOff
				}
				nextOff = recs[i].Offset + 1
			}
			return recs, cloneRecordsSlice(ks.reads)
		}
	}
	synth := cloneKafkaBatchRecords([]kafkaBatchRecord{templateRec})[0]
	synth.Offset = prevMaxOffset + 1
	if synth.ValueB64 != "" {
		if raw, err := base64.StdEncoding.DecodeString(synth.ValueB64); err == nil {
			if mutated, ok := suffixSyntheticIDs(raw, "-next"); ok {
				synth.ValueB64 = base64.StdEncoding.EncodeToString(mutated)
			}
		}
	}
	return []kafkaBatchRecord{synth}, cloneRecordsSlice(templateReads)
}

func suffixSyntheticIDs(data []byte, suffix string) ([]byte, bool) {
	m, ok := decodeJSONObjectUseNumber(bytes.TrimSpace(data))
	if !ok {
		return data, false
	}
	changed := false
	for k, v := range m {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		switch strings.ToLower(k) {
		case "id", "transaction_id", "event_id", "message_id", "dedup_key", "idempotency_key":
			m[k] = s + suffix
			changed = true
		}
	}
	if !changed {
		return data, false
	}
	out, err := json.Marshal(m)
	if err != nil {
		return data, false
	}
	return out, true
}

func inferScheduleRetryDomain(kind, mutation string, j *journal.Journal) string {
	switch {
	case strings.Contains(mutation, batchVariantPartialRebal):
		return RetryDomainRebalance
	case strings.Contains(mutation, batchVariantCommitRebal):
		return RetryDomainBrokerDuplicate
	case strings.Contains(mutation, batchVariantPartialNext):
		return RetryDomainInProcess
	}
	if j != nil {
		for _, r := range j.Records {
			if r.Type == journal.TypeInput && r.Source == kafkaControlSource && strings.Contains(strings.ToLower(string(r.Data)), `"rebalance"`) {
				return RetryDomainRebalance
			}
		}
	}
	lowerMut := strings.ToLower(mutation)
	switch {
	case kind == KindDuplicate || strings.Contains(lowerMut, "delivered twice") || strings.Contains(lowerMut, "duplicated"):
		return RetryDomainBrokerDuplicate
	case kind == KindSchrodingerFault || strings.Contains(mutation, schrodingerPreCommitTag) || strings.Contains(mutation, schrodingerPostCommitTag):
		return RetryDomainInProcess
	case kind == KindGatewayFault || strings.Contains(mutation, gatewayFaultMutationPrefix):
		return RetryDomainInProcess
	default:
		return ""
	}
}
