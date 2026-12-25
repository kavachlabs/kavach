package replay

import (
	"fmt"
	"slices"

	"github.com/kavachlabs/kavach/journal"
)

// Batch framing mutations change how records are grouped into polls, and their
// order inside a poll, without injecting any fault.
const (
	KindBatchSplit   = "batch_split"   // one poll delivered as several
	KindBatchMerge   = "batch_merge"   // consecutive polls delivered as one
	KindBatchReorder = "batch_reorder" // records reordered inside one poll
)

// batchRun is a run of adjacent steps polled from one topic and partition.
type batchRun []parsedKafkaStep

func (r batchRun) first() int { return r[0].stepIdx }
func (r batchRun) end() int   { return r[len(r)-1].stepIdx + 1 }

// merge returns the run's records as one poll, with ascending offsets, and the
// reads of its steps in order.
func (r batchRun) merge() ([]kafkaBatchRecord, []journal.Record) {
	var recs []kafkaBatchRecord
	var reads []journal.Record
	for _, ks := range r {
		for _, rec := range cloneKafkaBatchRecords(ks.records) {
			if n := len(recs); n > 0 && samePartition(recs[n-1], rec) && rec.Offset <= recs[n-1].Offset {
				rec.Offset = recs[n-1].Offset + 1
			}
			recs = append(recs, rec)
		}
		reads = append(reads, stripKafkaCommitGateways(ks.reads)...)
	}
	return recs, reads
}

func batchFramingStreams(meta journal.Meta, snap, env *journal.Record, fxName string, steps []*step, excluded map[string]bool, limit int) [][]exploreCandidate {
	runs := adjacentBatchRuns(steps)
	if len(runs) == 0 {
		return nil
	}
	base := make([]vstep, len(steps))
	for i, st := range steps {
		base[i] = vstep{input: st.input, reads: st.reads}
	}
	baseline := computeStepBaseline(steps, 0, len(steps), -1)
	// Framing changes how many offset commits a consumer makes, so commits do
	// not count as dropped outputs.
	for sink := range baseline {
		if sinkMatchesTarget(sink, kafkaCommitGateway) {
			delete(baseline, sink)
		}
	}

	var streams [][]exploreCandidate
	for _, class := range []struct {
		kind  string
		build func([]vstep, []batchRun, int) []candidate
	}{
		{KindBatchMerge, batchMerges},
		{KindBatchReorder, batchReorders},
		{KindBatchSplit, batchSplits},
	} {
		if excluded[class.kind] {
			continue
		}
		var stream []exploreCandidate
		for i, c := range class.build(base, runs, limit) {
			vj := buildVariant(meta, snap, env, c.steps, journal.Variant{ID: i + 1, Mutation: c.mutation, Kind: class.kind})
			b := variantBundle{journal: vj, baseline: baseline, retryDomain: inferScheduleRetryDomain(class.kind, c.mutation, vj)}
			stream = append(stream, bundleToExploreCandidate(fxName, class.kind, "", len(steps), b))
		}
		if class.kind == KindBatchReorder {
			// Two turns a round: a poll in reverse and a poll with one late
			// record are different bugs, and a small budget should try both.
			first, second := alternate(stream)
			streams = append(streams, first, second)
			continue
		}
		streams = append(streams, stream)
	}
	return slices.DeleteFunc(streams, func(st []exploreCandidate) bool { return len(st) == 0 })
}

// alternate deals s out into two halves.
func alternate(s []exploreCandidate) (first, second []exploreCandidate) {
	for i, c := range s {
		if i%2 == 0 {
			first = append(first, c)
		} else {
			second = append(second, c)
		}
	}
	return first, second
}

// adjacentBatchRuns groups the Kafka steps into maximal runs, last run first so
// that mutations hit the most built-up state first.
func adjacentBatchRuns(steps []*step) []batchRun {
	var runs []batchRun
	for i, st := range steps {
		ks, ok := parseKafkaStep(i, st)
		if !ok {
			continue
		}
		if n := len(runs); n > 0 {
			prev := runs[n-1][len(runs[n-1])-1]
			if prev.stepIdx == i-1 && prev.topic == ks.topic && prev.partition == ks.partition {
				runs[n-1] = append(runs[n-1], ks)
				continue
			}
		}
		runs = append(runs, batchRun{ks})
	}
	slices.Reverse(runs)
	return runs
}

// batchMerges merges each whole run into one poll, then each adjacent pair.
func batchMerges(base []vstep, runs []batchRun, limit int) []candidate {
	var out []candidate
	add := func(r batchRun) {
		if len(r) < 2 || len(out) >= limit {
			return
		}
		recs, reads := r.merge()
		in := makeKafkaBatchInputRecord(r[0].topic, r[0].partition, recs)
		out = append(out, candidate{
			mutation: fmt.Sprintf("%d polls of %s (%s) merged into one poll of %d records", len(r), r[0].topic, seqRange(base, r), len(recs)),
			steps:    spliceSteps(base, r.first(), r.end(), vstep{input: in, reads: reads, incident: true}),
		})
	}
	for _, r := range runs {
		add(r)
	}
	for _, r := range runs {
		if len(r) == 2 {
			continue // the pair is the whole run
		}
		for i := len(r) - 2; i >= 0; i-- {
			add(r[i : i+2])
		}
	}
	return out
}

// batchSplits delivers each multi-record poll one record at a time, then cut in
// two at each position.
func batchSplits(base []vstep, runs []batchRun, limit int) []candidate {
	var out []candidate
	add := func(ks parsedKafkaStep, cuts []int, how string) {
		if len(out) >= limit {
			return
		}
		perRec := partitionBatchReads(stripKafkaCommitGateways(ks.reads), ks.records)
		shared := !readsPartitioned(ks, perRec)
		var polls []vstep
		start := 0
		for _, end := range append(cuts, len(ks.records)) {
			reads := perRec[start]
			if !shared {
				reads = slices.Concat(perRec[start:end]...)
			}
			recs := ks.records[start:end]
			part := ks.partition
			if recs[0].Partition != nil {
				part = *recs[0].Partition
			}
			polls = append(polls, vstep{input: makeKafkaBatchInputRecord(ks.topic, part, recs), reads: reads})
			start = end
		}
		polls[len(polls)-1].incident = true
		out = append(out, candidate{
			mutation: fmt.Sprintf("poll of %s (seq %d) of %d records split %s", ks.topic, base[ks.stepIdx].input.Seq, len(ks.records), how),
			steps:    spliceSteps(base, ks.stepIdx, ks.stepIdx+1, polls...),
		})
	}
	polls := multiRecordPolls(runs)
	for _, ks := range polls {
		cuts := make([]int, 0, len(ks.records)-1)
		for i := 1; i < len(ks.records); i++ {
			cuts = append(cuts, i)
		}
		add(ks, cuts, "into one poll per record")
	}
	for _, ks := range polls {
		if len(ks.records) == 2 {
			continue // the only cut is one poll per record
		}
		for i := len(ks.records) - 1; i > 0; i-- {
			add(ks, []int{i}, fmt.Sprintf("in two after record %d", i))
		}
	}
	return out
}

// batchReorders permutes the records of each multi-record poll. Runs of
// single-record polls are merged first, since they have no order inside a poll.
func batchReorders(base []vstep, runs []batchRun, limit int) []candidate {
	var perPoll [][]candidate
	for _, ks := range multiRecordPolls(runs) {
		desc := fmt.Sprintf("poll of %s (seq %d)", ks.topic, base[ks.stepIdx].input.Seq)
		reads := stripKafkaCommitGateways(ks.reads)
		perRec := partitionBatchReads(reads, ks.records)
		if !readsPartitioned(ks, perRec) {
			perRec = nil
		}
		perPoll = append(perPoll, pollReorders(base, ks, reads, perRec, ks.stepIdx, ks.stepIdx+1, desc, limit))
	}
	for _, r := range runs {
		if len(r) < 2 || slices.ContainsFunc(r, func(ks parsedKafkaStep) bool { return len(ks.records) > 1 }) {
			continue
		}
		merged := r[0]
		var reads []journal.Record
		merged.records, reads = r.merge()
		perRec := make([][]journal.Record, len(r))
		for i, ks := range r {
			perRec[i] = stripKafkaCommitGateways(ks.reads)
		}
		desc := fmt.Sprintf("%d polls of %s (%s) merged into one poll", len(r), merged.topic, seqRange(base, r))
		perPoll = append(perPoll, pollReorders(base, merged, reads, perRec, r.first(), r.end(), desc, limit))
	}
	out := interleaveSlices(perPoll)
	return out[:min(len(out), limit)]
}

// pollReorders replaces steps [from, to) with permutations of the poll ks.
// perRec holds the reads of each record, or is nil when they are shared.
func pollReorders(base []vstep, ks parsedKafkaStep, reads []journal.Record, perRec [][]journal.Record, from, to int, desc string, limit int) []candidate {
	n := len(ks.records)
	original := makeKafkaBatchInputRecord(ks.topic, ks.partition, ks.records).Data
	seen := map[string]bool{string(original): true}

	var out []candidate
	add := func(how string, order []int) {
		if len(out) >= limit {
			return
		}
		in := makeKafkaBatchInputRecord(ks.topic, ks.partition, permuteBatchRecords(ks.records, order))
		if seen[string(in.Data)] {
			return
		}
		seen[string(in.Data)] = true
		// Gateway reads travel with their record; the clock keeps its order.
		permReads := cloneRecordsSlice(reads)
		if perRec != nil {
			permReads = readsOf(reads, true)
			for _, i := range order {
				permReads = append(permReads, readsOf(perRec[i], false)...)
			}
		}
		out = append(out, candidate{
			mutation: fmt.Sprintf("%s, records reordered: %s", desc, how),
			steps:    spliceSteps(base, from, to, vstep{input: in, reads: permReads, incident: true}),
		})
	}

	identity := make([]int, n)
	for i := range identity {
		identity[i] = i
	}
	reversed := slices.Clone(identity)
	slices.Reverse(reversed)
	add("reversed", reversed)
	add("first record last", append(slices.Clone(identity[1:]), 0))
	add("last record first", append([]int{n - 1}, identity[:n-1]...))
	for i := n - 2; i >= 0; i-- {
		swapped := slices.Clone(identity)
		swapped[i], swapped[i+1] = swapped[i+1], swapped[i]
		add(fmt.Sprintf("records %d and %d swapped", i+1, i+2), swapped)
	}
	return out
}

// permuteBatchRecords returns recs in the given order. A partition's offsets
// always ascend within a poll, so each partition's offsets are dealt out again
// in the new order: the mutation models records produced in another order.
func permuteBatchRecords(recs []kafkaBatchRecord, order []int) []kafkaBatchRecord {
	const unset = int32(-1)
	partOf := func(r kafkaBatchRecord) int32 {
		if r.Partition == nil {
			return unset
		}
		return *r.Partition
	}
	offsets := map[int32][]int64{}
	for _, r := range recs {
		offsets[partOf(r)] = append(offsets[partOf(r)], r.Offset)
	}
	out := make([]kafkaBatchRecord, len(order))
	src := cloneKafkaBatchRecords(recs)
	for i, from := range order {
		out[i] = src[from]
		p := partOf(out[i])
		out[i].Offset, offsets[p] = offsets[p][0], offsets[p][1:]
	}
	return out
}

// readsPartitioned reports whether partitionBatchReads attributed each read to
// one record, rather than falling back to giving every record all the reads.
func readsPartitioned(ks parsedKafkaStep, perRec [][]journal.Record) bool {
	total := 0
	for _, reads := range perRec {
		total += len(reads)
	}
	return total == len(stripKafkaCommitGateways(ks.reads))
}

func multiRecordPolls(runs []batchRun) []parsedKafkaStep {
	var out []parsedKafkaStep
	for _, r := range runs {
		for i := len(r) - 1; i >= 0; i-- {
			if len(r[i].records) > 1 {
				out = append(out, r[i])
			}
		}
	}
	return out
}

func samePartition(a, b kafkaBatchRecord) bool {
	if a.Partition == nil || b.Partition == nil {
		return a.Partition == b.Partition
	}
	return *a.Partition == *b.Partition
}

func seqRange(base []vstep, r batchRun) string {
	return fmt.Sprintf("seq %d to %d", base[r.first()].input.Seq, base[r.end()-1].input.Seq)
}

// spliceSteps returns base with steps [from, to) replaced by repl.
func spliceSteps(base []vstep, from, to int, repl ...vstep) []vstep {
	return slices.Concat(base[:from], repl, base[to:])
}
