package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

// KindBatchCommitAdvance is the transport-aware perturbation class testing
// partial-batch failures, cursor advancement, rebalance redelivery, and broker
// commit faults (v0.5 Section 6.1).
const KindBatchCommitAdvance = "batch_commit_advance"

const (
	gatewayFaultMutationPrefix = "gateway fault"
	staleReadMutationTag       = "stale read"
	batchCommitAdvancePrefix   = "batch_commit_advance"
	batchVariantPartialNext    = "partial_batch_fail_then_next_batch"
	batchVariantPartialRebal   = "partial_batch_fail_then_rebalance"
	batchVariantCommitRebal    = "commit_fault_then_rebalance"

	kafkaSourcePrefix      = "kafka:"
	kafkaBatchSourcePrefix = "kafka-batch:"
	kafkaControlSource     = "kafka:control"
	kafkaCommitGateway     = "kafka:commit"
)

// FaultVariantOptions configure gateway fault-injection variant generation.
type FaultVariantOptions struct {
	// ExcludeKinds lists mutation kinds (e.g. KindGatewayFault, KindClock,
	// KindDrop, KindField) to omit.
	ExcludeKinds []string
	// IncludeAmbiguousCommit enables ambiguous-commit retry fault variants on
	// write-like gateway calls (Attempt 1 timeout/EOF/reset -> Attempt 2
	// post-commit conflict).
	IncludeAmbiguousCommit bool
	// IncludeStaleReads enables stale/reordered read injection variants when
	// >= 2 reads share (gateway, normalized_op).
	IncludeStaleReads bool
}

var ambiguousAttempt1Errors = []string{
	"context deadline exceeded",
	"EOF",
	"connection reset by peer",
}

var writeLikeGatewayVerbs = map[string]bool{
	"INSERT": true,
	"UPDATE": true,
	"DELETE": true,
	"POST":   true,
	"PUT":    true,
	"SET":    true,
	"HSET":   true,
}

func postCommitConflictForGateway(gateway string) string {
	if isSQLGateway(gateway) {
		return "ERROR: duplicate key value violates unique constraint (SQLSTATE 23505)"
	}
	if driverOf(gateway) == "redis" {
		return "ERR key already exists"
	}
	return "409 Conflict"
}

// transientFaultForGateway returns the primary realistic transient error
// injected for a gateway call during driver-level fault & retry mutation.
func transientFaultForGateway(gateway string) string {
	switch driverOf(gateway) {
	case "redis":
		return "LOADING Redis is loading the dataset in memory"
	case "pg", "pgx", "postgres", "postgresql", "sql":
		return "ERROR: could not serialize access due to concurrent update (SQLSTATE 40001)"
	default:
		return "context deadline exceeded"
	}
}

// alternateFaultsForGateway returns additional realistic transient errors for a
// driver so fault-injection schedules cover multiple failure modes.
func alternateFaultsForGateway(gateway string) []string {
	switch driverOf(gateway) {
	case "redis":
		return []string{
			"READONLY You can't write against a read only replica.",
			"CLUSTERDOWN Hash slot not served",
			"i/o timeout",
		}
	case "pg", "pgx", "postgres", "postgresql", "sql":
		return []string{
			"ERROR: deadlock detected (SQLSTATE 40P01)",
			"connection reset by peer",
			"context deadline exceeded",
		}
	default:
		return []string{
			"EOF",
			"503 Service Unavailable",
			"connection refused",
		}
	}
}

func hasGatewayRecords(j *journal.Journal) bool {
	if j == nil {
		return false
	}
	for _, r := range j.Records {
		if r.Type == journal.TypeGateway {
			return true
		}
	}
	return false
}

func isFaultInjectionVariant(j *journal.Journal) bool {
	if j == nil || j.Header.Meta.Variant == nil {
		return false
	}
	v := j.Header.Meta.Variant
	return v.Kind == KindGatewayFault ||
		v.Kind == KindBatchCommitAdvance ||
		isSchrodingerVariant(j) ||
		strings.HasPrefix(v.Mutation, gatewayFaultMutationPrefix) ||
		strings.Contains(v.Mutation, batchCommitAdvancePrefix)
}

func isBatchCommitAdvanceVariant(j *journal.Journal) bool {
	if j == nil || j.Header.Meta.Variant == nil {
		return false
	}
	v := j.Header.Meta.Variant
	return v.Kind == KindBatchCommitAdvance || strings.Contains(v.Mutation, batchCommitAdvancePrefix)
}

func isKafkaInputSource(source string) bool {
	return source != kafkaControlSource && (strings.HasPrefix(source, kafkaBatchSourcePrefix) || strings.HasPrefix(source, kafkaSourcePrefix))
}

func isStaleReadVariant(j *journal.Journal) bool {
	return isFaultInjectionVariant(j) && strings.Contains(j.Header.Meta.Variant.Mutation, ": "+staleReadMutationTag+" (")
}

// isRetryableFaultAttempt reports whether step idx inside a fault-injection
// variant journal is an error-injected attempt that is followed by a redelivery
// or transport follow-up step.
func isRetryableFaultAttempt(j *journal.Journal, steps []*step, idx int) bool {
	if !isFaultInjectionVariant(j) || idx < 0 || idx+1 >= len(steps) {
		return false
	}
	cur, next := steps[idx], steps[idx+1]
	hasFault := false
	for _, r := range cur.reads {
		if r.Type == journal.TypeGateway && r.Error != "" {
			hasFault = true
			break
		}
	}
	if !hasFault {
		return false
	}
	if cur.input.Source == next.input.Source && bytes.Equal(cur.input.Data, next.input.Data) {
		return true
	}
	return isBatchCommitAdvanceVariant(j) && isKafkaInputSource(cur.input.Source)
}

// faultAttemptStartSeq returns the seq of the first injected-fault attempt in
// a fault-injection variant journal, or (0, false) if none exists.
func faultAttemptStartSeq(j *journal.Journal) (uint64, bool) {
	if !isFaultInjectionVariant(j) {
		return 0, false
	}
	recs := j.Records
	if j.Header.Meta.Start == journal.StartSnapshot && len(recs) > 0 {
		recs = recs[1:]
	}
	steps, err := splitSteps(recs)
	if err != nil {
		return 0, false
	}
	for i := range steps {
		if isRetryableFaultAttempt(j, steps, i) {
			return steps[i].input.Seq, true
		}
	}
	return 0, false
}

type faultCandidate struct {
	cand     candidate
	baseline map[string]int
}

type variantBundle struct {
	journal     *journal.Journal
	baseline    map[string]int
	retryDomain string
}

func bundlesToJournals(bundles []variantBundle, err error) ([]*journal.Journal, error) {
	if err != nil {
		return nil, err
	}
	out := make([]*journal.Journal, len(bundles))
	for i, b := range bundles {
		out[i] = b.journal
	}
	return out, nil
}

func cloneReadsWithFault(reads []journal.Record, readIdx int, errMsg string) []journal.Record {
	out := cloneRecordsSlice(reads)
	out[readIdx].Response = nil
	out[readIdx].Error = errMsg
	return out
}

func cloneReadsShiftClock(reads []journal.Record, delta time.Duration) []journal.Record {
	out := make([]journal.Record, len(reads))
	for i, r := range reads {
		rc := r.Clone()
		if rc.Type == journal.TypeClock {
			rc.UnixNanos += int64(delta)
		}
		out[i] = rc
	}
	return out
}

func appendFaultContextSteps(dst, src []vstep, clockDelta time.Duration) []vstep {
	for _, s := range src {
		cp := s
		cp.incident = false
		if clockDelta != 0 {
			cp.reads = cloneReadsShiftClock(s.reads, clockDelta)
		}
		dst = append(dst, cp)
	}
	return dst
}

func buildRetryAttemptSteps(prefix, tail []vstep, st vstep, attempts, faultReadIdx int, errMsg string, inputOverride []byte, clockDelta time.Duration) []vstep {
	out := make([]vstep, 0, len(prefix)+attempts+1+len(tail))
	out = appendFaultContextSteps(out, prefix, clockDelta)
	targetIn := st.input.Clone()
	if inputOverride != nil {
		targetIn.Data = append([]byte(nil), inputOverride...)
	}
	for a := 0; a < attempts; a++ {
		reads := cloneReadsWithFault(st.reads, faultReadIdx, errMsg)
		if clockDelta != 0 || a > 0 {
			reads = cloneReadsShiftClock(reads, clockDelta+time.Duration(a)*100*time.Millisecond)
		}
		out = append(out, vstep{input: targetIn.Clone(), reads: reads, incident: false})
	}
	recReads := st.reads
	if clockDelta != 0 || attempts > 0 {
		recReads = cloneReadsShiftClock(st.reads, clockDelta+time.Duration(attempts)*100*time.Millisecond)
	}
	out = append(out, vstep{input: targetIn.Clone(), reads: recReads, incident: true})
	return appendFaultContextSteps(out, tail, clockDelta)
}

type retryFieldMutation struct {
	label string
	data  []byte
}

func collectRetryFieldMutations(base []vstep, sIdx, maxMuts int) []retryFieldMutation {
	fieldCands := fieldMutationsWith(base[:sIdx+1], sIdx, mutationOpts{signPreserving: true})
	var out []retryFieldMutation
	for _, fc := range fieldCands {
		if len(out) >= maxMuts {
			break
		}
		if strings.HasSuffix(fc.mutation, " removed") {
			continue
		}
		mutData := fc.steps[sIdx].input.Data
		if introducesCrossStepKeyCollision(base, sIdx, mutData) {
			continue
		}
		label := fc.mutation
		if idx := strings.Index(label, ": "); idx >= 0 {
			label = label[idx+2:]
		}
		out = append(out, retryFieldMutation{label: label, data: mutData})
	}
	return out
}

func buildPerStepFaultBundles(
	j *journal.Journal,
	limit int,
	kind, retryDomain string,
	excludeKinds []string,
	perStepFn func(base []vstep, steps []*step, sIdx int, excluded map[string]bool) []faultCandidate,
) ([]variantBundle, error) {
	excluded := excludedKindSet(excludeKinds)
	if excluded[kind] {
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

	var perStep [][]faultCandidate
	for sIdx := len(steps) - 1; sIdx >= 0; sIdx-- {
		if cs := perStepFn(base, steps, sIdx, excluded); len(cs) > 0 {
			perStep = append(perStep, cs)
		}
	}
	if len(perStep) == 0 {
		return nil, nil
	}

	var out []variantBundle
	for round := 0; len(out) < limit; round++ {
		added := false
		for _, cs := range perStep {
			if round < len(cs) && len(out) < limit {
				fc := cs[round]
				vj := buildVariant(j.Header.Meta, snap, env, fc.cand.steps, journal.Variant{
					ID:       len(out) + 1,
					Mutation: fc.cand.mutation,
					Kind:     kind,
				})
				out = append(out, variantBundle{journal: vj, baseline: fc.baseline, retryDomain: retryDomain})
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out, nil
}

// gatewayFaults generates driver-level fault-injection + redelivery candidates
// for step k inside base[0..k]. Returns nil if base[k] has no healthy Gateway reads.
func gatewayFaults(base []vstep, origSteps []*step, k int) []candidate {
	return gatewayFaultsWithOptions(base, origSteps, k, FaultVariantOptions{})
}

func gatewayFaultsWithOptions(base []vstep, origSteps []*step, k int, opts FaultVariantOptions) []candidate {
	raw := faultCandidatesForStep(base, origSteps, k, false, opts)
	if len(raw) == 0 {
		return nil
	}
	out := make([]candidate, len(raw))
	for i, fc := range raw {
		out[i] = fc.cand
	}
	return out
}

// BaselineFaultVariants generates driver-level fault-injection + redelivery
// variants directly from a healthy (or recorded) capsule containing Gateway calls.
func BaselineFaultVariants(j *journal.Journal, limit int) ([]*journal.Journal, error) {
	return BaselineFaultVariantsWithOptions(j, limit, FaultVariantOptions{})
}

// BaselineFaultVariantsWithOptions is BaselineFaultVariants configured by opts.
func BaselineFaultVariantsWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]*journal.Journal, error) {
	return bundlesToJournals(baselineFaultBundlesWithOptions(j, limit, opts))
}

func baselineFaultBundlesWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]variantBundle, error) {
	return buildPerStepFaultBundles(j, limit, KindGatewayFault, "", opts.ExcludeKinds,
		func(base []vstep, steps []*step, sIdx int, _ map[string]bool) []faultCandidate {
			return faultCandidatesForStep(base, steps, sIdx, true, opts)
		})
}

// faultCandidatesForStep generates deterministic, interleaved driver-level
// fault-injection + redelivery schedules for step sIdx.
func faultCandidatesForStep(base []vstep, origSteps []*step, sIdx int, keepTail bool, opts FaultVariantOptions) []faultCandidate {
	excluded := excludedKindSet(opts.ExcludeKinds)
	if excluded[KindGatewayFault] {
		return nil
	}
	st := base[sIdx]
	type gwSlot struct {
		readIdx       int
		callNum       int
		gateway       string
		outputsBefore int
	}
	var outSeqs []uint64
	if sIdx < len(origSteps) && origSteps[sIdx] != nil {
		outSeqs = origSteps[sIdx].outputSeqs
	}
	var slots []gwSlot
	gwNum := 0
	for i, r := range st.reads {
		if r.Type == journal.TypeGateway {
			gwNum++
			if r.Error == "" && !sameGatewayName(r.Gateway, kafkaCommitGateway) {
				ob := 0
				for _, oseq := range outSeqs {
					if oseq < r.Seq {
						ob++
					}
				}
				slots = append(slots, gwSlot{readIdx: i, callNum: gwNum, gateway: r.Gateway, outputsBefore: ob})
			}
		}
	}
	if len(slots) == 0 {
		return nil
	}
	for l, r := 0, len(slots)-1; l < r; l, r = l+1, r-1 {
		slots[l], slots[r] = slots[r], slots[l]
	}
	var postEmitSlots []gwSlot
	for _, sl := range slots {
		if sl.outputsBefore > 0 {
			postEmitSlots = append(postEmitSlots, sl)
		}
	}
	deepSlots := slots
	if len(postEmitSlots) > 0 {
		deepSlots = postEmitSlots
	}

	fullBaseline := computeStepBaseline(origSteps, 0, len(base), -1)
	if !keepTail {
		fullBaseline = computeStepBaseline(origSteps, 0, sIdx+1, -1)
	}

	var tail []vstep
	if keepTail && sIdx+1 < len(base) {
		tail = base[sIdx+1:]
	}
	prefix := base[:sIdx]

	var groups [][]faultCandidate

	// Group 1: Primary transient fault + single redelivery (1 per gateway slot).
	var gPrimary []faultCandidate
	for _, sl := range slots {
		errMsg := transientFaultForGateway(sl.gateway)
		desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery",
			gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg)
		gPrimary = append(gPrimary, faultCandidate{
			cand:     candidate{mutation: desc, steps: buildRetryAttemptSteps(prefix, tail, st, 1, sl.readIdx, errMsg, nil, 0)},
			baseline: fullBaseline,
		})
	}
	groups = append(groups, gPrimary)

	// Group 2: Double transient fault (2 failed attempts + 3rd recovery attempt).
	var gDouble []faultCandidate
	for _, sl := range deepSlots {
		errMsg := transientFaultForGateway(sl.gateway)
		desc := fmt.Sprintf("%s on step seq %d (%s #%d): 2x %s + redelivery",
			gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg)
		gDouble = append(gDouble, faultCandidate{
			cand:     candidate{mutation: desc, steps: buildRetryAttemptSteps(prefix, tail, st, 2, sl.readIdx, errMsg, nil, 0)},
			baseline: fullBaseline,
		})
	}
	groups = append(groups, gDouble)

	// Group 3: Alternate transient driver faults + redelivery.
	var gAlt []faultCandidate
	for altIdx := 0; altIdx < 3; altIdx++ {
		for _, sl := range deepSlots {
			alts := alternateFaultsForGateway(sl.gateway)
			if altIdx >= len(alts) {
				continue
			}
			errMsg := alts[altIdx]
			desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery",
				gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg)
			gAlt = append(gAlt, faultCandidate{
				cand:     candidate{mutation: desc, steps: buildRetryAttemptSteps(prefix, tail, st, 1, sl.readIdx, errMsg, nil, 0)},
				baseline: fullBaseline,
			})
		}
	}
	if len(gAlt) > 0 {
		groups = append(groups, gAlt)
	}

	// Group 4: Primary transient fault + clock shifts (only when clock reads exist).
	if !excluded[KindClock] && hasAnyClockReads(base) {
		faultClockShifts := []struct {
			d     time.Duration
			label string
		}{
			{time.Millisecond, "+1ms"},
			{time.Second, "+1s"},
			{time.Minute, "+1m"},
			{time.Hour, "+1h"},
			{90 * time.Minute, "+1h30m"},
			{-5*time.Hour - 30*time.Minute, "-5h30m"},
		}
		var gClock []faultCandidate
		for _, sh := range faultClockShifts {
			for _, sl := range deepSlots {
				errMsg := transientFaultForGateway(sl.gateway)
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery (clock %s)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg, sh.label)
				gClock = append(gClock, faultCandidate{
					cand:     candidate{mutation: desc, steps: buildRetryAttemptSteps(prefix, tail, st, 1, sl.readIdx, errMsg, nil, sh.d)},
					baseline: fullBaseline,
				})
			}
		}
		if len(gClock) > 0 {
			groups = append(groups, gClock)
		}
	}

	// Group 5: Primary transient fault + history drop (when sIdx > 0).
	if !excluded[KindDrop] && sIdx > 0 {
		var gHist []faultCandidate
		for d := sIdx - 1; d >= 0; d-- {
			droppedPrefix := append(cloneSteps(prefix[:d]), prefix[d+1:]...)
			endIdx := len(base)
			if !keepTail {
				endIdx = sIdx + 1
			}
			droppedBase := computeStepBaseline(origSteps, 0, endIdx, d)
			for _, sl := range deepSlots {
				errMsg := transientFaultForGateway(sl.gateway)
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery (input seq %d dropped)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg, prefix[d].input.Seq)
				gHist = append(gHist, faultCandidate{
					cand:     candidate{mutation: desc, steps: buildRetryAttemptSteps(droppedPrefix, tail, st, 1, sl.readIdx, errMsg, nil, 0)},
					baseline: droppedBase,
				})
			}
		}
		if len(gHist) > 0 {
			groups = append(groups, gHist)
		}
	}

	// Group 6: Primary transient fault + sign-preserving input field perturbations.
	if !excluded[KindField] {
		if fieldMuts := collectRetryFieldMutations(base, sIdx, 20); len(fieldMuts) > 0 {
			var gFields []faultCandidate
			for _, fm := range fieldMuts {
				for _, sl := range deepSlots {
					errMsg := transientFaultForGateway(sl.gateway)
					desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery (%s)",
						gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg, fm.label)
					gFields = append(gFields, faultCandidate{
						cand:     candidate{mutation: desc, steps: buildRetryAttemptSteps(prefix, tail, st, 1, sl.readIdx, errMsg, fm.data, 0)},
						baseline: fullBaseline,
					})
				}
			}
			if len(gFields) > 0 {
				groups = append(groups, gFields)
			}
		}
	}

	// Group 7: Ambiguous-commit retries on write-like gateway calls.
	if opts.IncludeAmbiguousCommit {
		var gAmb []faultCandidate
		for _, attempt1Err := range ambiguousAttempt1Errors {
			for _, sl := range slots {
				if !isWriteLikeGatewayCall(st.reads[sl.readIdx]) {
					continue
				}
				conflictErr := postCommitConflictForGateway(sl.gateway)
				steps := make([]vstep, 0, len(prefix)+2+len(tail))
				steps = appendFaultContextSteps(steps, prefix, 0)
				steps = append(steps,
					vstep{input: st.input.Clone(), reads: cloneReadsWithFault(st.reads, sl.readIdx, attempt1Err)},
					vstep{input: st.input.Clone(), reads: cloneReadsShiftClock(cloneReadsWithFault(st.reads, sl.readIdx, conflictErr), 100*time.Millisecond), incident: true},
				)
				steps = appendFaultContextSteps(steps, tail, 0)
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): ambiguous-commit (%s -> %s)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, attempt1Err, conflictErr)
				gAmb = append(gAmb, faultCandidate{
					cand:     candidate{mutation: desc, steps: steps},
					baseline: fullBaseline,
				})
			}
		}
		if len(gAmb) > 0 {
			groups = append(groups, gAmb)
		}
	}

	// Group 8: Stale/reordered read injection when >=2 reads share (gateway, normalized_op).
	if opts.IncludeStaleReads {
		var gStale []faultCandidate
		for _, sl := range slots {
			cur := st.reads[sl.readIdx]
			if isWriteLikeGatewayCall(cur) {
				continue
			}
			opKey, ok := staleReadOpKey(cur)
			if !ok {
				continue
			}
			for _, er := range collectEarlierReads(base, sIdx, sl.readIdx, cur, opKey) {
				steps := make([]vstep, 0, len(prefix)+1+len(tail))
				steps = appendFaultContextSteps(steps, prefix, 0)
				reads := cloneRecordsSlice(st.reads)
				reads[sl.readIdx].Response = append([]byte(nil), er.Response...)
				reads[sl.readIdx].Error = ""
				steps = append(steps, vstep{input: st.input.Clone(), reads: reads, incident: true})
				steps = appendFaultContextSteps(steps, tail, 0)
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s (replayed seq %d response)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, staleReadMutationTag, er.Seq)
				gStale = append(gStale, faultCandidate{
					cand:     candidate{mutation: desc, steps: steps},
					baseline: fullBaseline,
				})
			}
		}
		if len(gStale) > 0 {
			groups = append(groups, gStale)
		}
	}

	return interleaveSlices(groups)
}

func hasAnyClockReads(steps []vstep) bool {
	for _, st := range steps {
		if hasClockReads(st.reads) {
			return true
		}
	}
	return false
}

func computeStepBaseline(steps []*step, start, end, skipIdx int) map[string]int {
	if len(steps) == 0 {
		return nil
	}
	counts := map[string]int{}
	if end > len(steps) {
		end = len(steps)
	}
	for i := start; i < end; i++ {
		if i == skipIdx {
			continue
		}
		for _, o := range steps[i].outputs {
			counts[o.Sink]++
		}
	}
	return counts
}

// introducesCrossStepKeyCollision reports whether mutData replaces a
// unique-per-step leaf value at sIdx with a value already used at the same
// JSON path by a different step in base.
func introducesCrossStepKeyCollision(base []vstep, sIdx int, mutData []byte) bool {
	if len(base) <= 1 {
		return false
	}
	mutLeaves := leaves(mutData)
	if len(mutLeaves) == 0 {
		return false
	}
	origLeaves := leaves(base[sIdx].input.Data)
	for path, newVal := range mutLeaves {
		if origLeaves[path] == newVal || len(newVal) == 0 || newVal[0] != '"' {
			continue
		}
		seen := map[string]bool{}
		uniqueInBase := true
		collidesOther := false
		for i, st := range base {
			v, ok := leaves(st.input.Data)[path]
			if !ok {
				continue
			}
			if seen[v] {
				uniqueInBase = false
				break
			}
			seen[v] = true
			if i != sIdx && v == newVal {
				collidesOther = true
			}
		}
		if uniqueInBase && collidesOther {
			return true
		}
	}
	return false
}

func firstUpperWord(s string) string {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) == 0 {
		return ""
	}
	return strings.ToUpper(fields[0])
}

func gatewayVerb(r journal.Record) string {
	if op, ok := gatewayNormalizedOp(r.Gateway, r.Request); ok {
		if w := firstUpperWord(op); w != "" {
			return w
		}
	}
	trimmed := bytes.TrimSpace(r.Request)
	drv := driverOf(r.Gateway)
	if len(trimmed) > 0 {
		switch trimmed[0] {
		case '{':
			var m map[string]any
			if json.Unmarshal(trimmed, &m) == nil {
				for _, k := range []string{"method", "cmd", "command", "op", "normalized_op", "sql", "query", "statement"} {
					if s, ok := m[k].(string); ok {
						if w := firstUpperWord(s); w != "" {
							return w
						}
					}
				}
			}
		case '[':
			var arr []any
			if json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0 {
				if s, ok := arr[0].(string); ok {
					if w := firstUpperWord(s); w != "" {
						return w
					}
				}
			}
		default:
			if drv == "redis" || drv == "http" || drv == "https" {
				if w := firstUpperWord(string(trimmed)); w != "" {
					return w
				}
			}
		}
	}
	if idx := strings.IndexByte(r.Gateway, ':'); idx >= 0 {
		if w := firstUpperWord(r.Gateway[idx+1:]); w != "" {
			if slash := strings.IndexByte(w, '/'); slash > 0 {
				w = w[:slash]
			}
			return w
		}
	}
	return ""
}

func isWriteLikeGatewayCall(r journal.Record) bool {
	return writeLikeGatewayVerbs[gatewayVerb(r)]
}

func canonicalGatewayName(gw string) string {
	switch driverOf(gw) {
	case "redis", "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite", "http", "https":
		return strings.ToLower(strings.TrimSpace(gw))
	default:
		return strings.TrimSpace(gw)
	}
}

func staleReadOpKey(r journal.Record) (string, bool) {
	gw := canonicalGatewayName(r.Gateway)
	if op, ok := gatewayNormalizedOp(r.Gateway, r.Request); ok {
		return gw + "|" + op, true
	}
	trimmed := bytes.TrimSpace(r.Request)
	drv := driverOf(r.Gateway)
	if drv == "redis" && len(trimmed) > 0 {
		if trimmed[0] == '[' {
			var arr []any
			if json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0 {
				if s, ok := arr[0].(string); ok && strings.TrimSpace(s) != "" {
					return gw + "|" + strings.ToUpper(strings.TrimSpace(s)), true
				}
			}
		} else if w := firstUpperWord(string(trimmed)); w != "" {
			return gw + "|" + w, true
		}
	}
	if (drv == "http" || drv == "https") && strings.Contains(r.Gateway, ":") {
		idx := strings.IndexByte(r.Gateway, ':')
		if rest := strings.TrimSpace(r.Gateway[idx+1:]); rest != "" {
			if qi := strings.IndexByte(rest, '?'); qi >= 0 {
				rest = rest[:qi]
			}
			return gw + "|" + rest, true
		}
	}
	return "", false
}

func collectEarlierReads(base []vstep, sIdx, readIdx int, cur journal.Record, opKey string) []journal.Record {
	curTpl := gatewayKeyedTemplate(cur.Gateway, cur.Request)
	var exactReq, sameTpl []journal.Record
	consider := func(er journal.Record) {
		if er.Type != journal.TypeGateway || er.Error != "" || bytes.Equal(er.Response, cur.Response) {
			return
		}
		erKey, ok := staleReadOpKey(er)
		if !ok || erKey != opKey {
			return
		}
		if bytes.Equal(er.Request, cur.Request) {
			exactReq = append(exactReq, er)
		} else if curTpl != "" && gatewayKeyedTemplate(er.Gateway, er.Request) == curTpl {
			sameTpl = append(sameTpl, er)
		}
	}
	for j := readIdx - 1; j >= 0; j-- {
		consider(base[sIdx].reads[j])
	}
	for i := sIdx - 1; i >= 0; i-- {
		for j := len(base[i].reads) - 1; j >= 0; j-- {
			consider(base[i].reads[j])
		}
	}

	const maxStalePerSlot = 3
	seen := map[string]bool{}
	var out []journal.Record
	add := func(er journal.Record) {
		if len(out) >= maxStalePerSlot {
			return
		}
		respKey := string(er.Response)
		if seen[respKey] {
			return
		}
		seen[respKey] = true
		out = append(out, er)
	}
	for _, er := range exactReq {
		add(er)
	}
	for _, er := range sameTpl {
		add(er)
	}
	return out
}
