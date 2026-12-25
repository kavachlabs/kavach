package replay

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kavachlabs/kavach/journal"
)

// WarningBatchFormatUnsupported is emitted by ExploreWith when the host cannot
// read the kafka-batch:<topic> inputs that merged polls are delivered as.
const WarningBatchFormatUnsupported = "batch_format_unsupported"

const kindBatchFormatProbe = "batch_format_probe"

// checkBatchFormat finds the topics whose schedules contain kafka-batch inputs
// though every capsule recorded single records, and asks the host to handle a
// recorded record as a batch of one. That changes only the format, so a host
// that fails on it cannot read the format, and its failures on merged polls
// would say nothing about the service.
func (er *exploreRunner) checkBatchFormat(streams [][]exploreCandidate) error {
	recorded := map[string]bool{}
	for _, j := range er.workJournals {
		for _, topic := range batchTopics(j) {
			recorded[topic] = true
		}
	}
	needed := map[string]bool{}
	for _, stream := range streams {
		for _, c := range stream {
			for _, topic := range batchTopics(c.journal) {
				if !recorded[topic] {
					needed[topic] = true
				}
			}
		}
	}
	topics := make([]string, 0, len(needed))
	for topic := range needed {
		topics = append(topics, topic)
	}
	slices.Sort(topics)

	er.unreadableBatches = map[string]bool{}
	for _, topic := range topics {
		problem, err := er.probeBatchFormat(topic)
		if err != nil {
			return err
		}
		if problem == "" {
			continue
		}
		er.unreadableBatches[topic] = true
		er.report.Warnings = appendUniqueWarnings(er.report.Warnings, Warning{
			Code:    WarningBatchFormatUnsupported,
			Message: fmt.Sprintf("the host cannot read %s%s inputs, so schedules that need them were skipped", kafkaBatchSourcePrefix, topic),
			Detail:  fmt.Sprintf("a recorded %s%s record delivered as a batch of one %s; see \"Kafka inputs\" in INTEGRATING.md", kafkaSourcePrefix, topic, problem),
		})
	}
	return nil
}

// probeBatchFormat returns what went wrong when the host was given a recorded
// record of topic as a batch of one, or "" if nothing did or no step can tell.
func (er *exploreRunner) probeBatchFormat(topic string) (string, error) {
	for ji, j := range er.workJournals {
		snap, env, steps, err := variantSource(j)
		if err != nil {
			return "", err
		}
		baseRes := er.baselines[ji].res
		k := probeStep(steps, baseRes, topic)
		if k < 0 {
			continue
		}
		ks, _ := parseKafkaStep(k, steps[k])
		probe := make([]vstep, k+1)
		for i, st := range steps[:k+1] {
			probe[i] = vstep{input: st.input, reads: st.reads}
		}
		probe[k].input = makeKafkaBatchInputRecord(topic, ks.partition, ks.records)
		probe[k].incident = true
		vj := buildVariant(j.Header.Meta, snap, env, probe, journal.Variant{
			ID: 1, Kind: kindBatchFormatProbe, Mutation: "one record delivered as a batch of one",
		})
		res, err := er.replayFn(vj)
		if err != nil {
			return "", fmt.Errorf("kavach: batch format probe (%s): %w", er.fixtureNameFor(ji), err)
		}
		switch {
		case res == nil || len(res.Steps) <= k:
			return "", nil // it failed before reaching the probed step
		case res.Status == StatusStillFailing:
			return "failed: " + failureOf(res), nil
		case len(effectiveStepEffects(res.Steps[k])) == 0 && len(effectiveStepEffects(baseRes.Steps[k])) > 0:
			return "had no effect, though the record alone had", nil
		}
		return "", nil
	}
	return "", nil
}

// probeStep returns the first step of topic that the baseline handled with an
// effect, else the first that it handled, else -1.
func probeStep(steps []*step, base *Result, topic string) int {
	if base == nil {
		return -1
	}
	handled := len(base.Steps)
	if !base.Passed() {
		handled-- // the last step is the one that failed
	}
	first := -1
	for i := 0; i < min(handled, len(steps)); i++ {
		if steps[i].input.Source != kafkaSourcePrefix+topic {
			continue
		}
		if len(effectiveStepEffects(base.Steps[i])) > 0 {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return first
}

func (er *exploreRunner) dropUnreadableBatches(streams [][]exploreCandidate) [][]exploreCandidate {
	if len(er.unreadableBatches) == 0 {
		return streams
	}
	var out [][]exploreCandidate
	for _, stream := range streams {
		kept := slices.DeleteFunc(slices.Clone(stream), func(c exploreCandidate) bool {
			return slices.ContainsFunc(batchTopics(c.journal), func(t string) bool { return er.unreadableBatches[t] })
		})
		if len(kept) > 0 {
			out = append(out, kept)
		}
	}
	return out
}

// batchTopics returns the topics that j delivers as kafka-batch inputs.
func batchTopics(j *journal.Journal) []string {
	if j == nil {
		return nil
	}
	var topics []string
	for _, r := range j.Records {
		if r.Type != journal.TypeInput {
			continue
		}
		if topic, ok := strings.CutPrefix(r.Source, kafkaBatchSourcePrefix); ok && !slices.Contains(topics, topic) {
			topics = append(topics, topic)
		}
	}
	return topics
}
