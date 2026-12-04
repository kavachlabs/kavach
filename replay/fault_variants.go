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
	drv := driverOf(gateway)
	if isSQLGateway(gateway) {
		return "ERROR: duplicate key value violates unique constraint (SQLSTATE 23505)"
	}
	switch drv {
	case "http", "https":
		return "409 Conflict"
	case "redis":
		return "ERR key already exists"
	default:
		return "409 Conflict"
	}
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
	if source == kafkaControlSource {
		return false
	}
	return strings.HasPrefix(source, kafkaBatchSourcePrefix) || strings.HasPrefix(source, kafkaSourcePrefix)
}

func isStaleReadVariant(j *journal.Journal) bool {
	if !isFaultInjectionVariant(j) {
		return false
	}
	return strings.Contains(j.Header.Meta.Variant.Mutation, ": "+staleReadMutationTag+" (")
}

// isRetryableFaultAttempt reports whether step idx inside a fault-injection
// variant journal is an error-injected attempt that is followed by a redelivery
// or transport follow-up step (such as next-batch delivery or a kafka:control
// rebalance in batch_commit_advance schedules).
func isRetryableFaultAttempt(j *journal.Journal, steps []*step, idx int) bool {
	if !isFaultInjectionVariant(j) || idx < 0 || idx+1 >= len(steps) {
		return false
	}
	cur := steps[idx]
	next := steps[idx+1]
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
	if isBatchCommitAdvanceVariant(j) && isKafkaInputSource(cur.input.Source) {
		return true
	}
	return false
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

func cloneReadsWithFault(reads []journal.Record, readIdx int, errMsg string) []journal.Record {
	out := make([]journal.Record, len(reads))
	for i, r := range reads {
		out[i] = r.Clone()
	}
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

// gatewayFaults generates driver-level fault-injection + redelivery candidates
// for step k inside base[0..k] (used by Variants on incident journals that
// contain Gateway calls). Returns nil if base[k] has no healthy Gateway reads.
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
// variants directly from a healthy (or recorded) capsule containing Gateway
// calls. Each variant injects a transient error on the k-th gateway call of a
// step and immediately redelivers the identical input with the original
// recorded gateway responses.
func BaselineFaultVariants(j *journal.Journal, limit int) ([]*journal.Journal, error) {
	return BaselineFaultVariantsWithOptions(j, limit, FaultVariantOptions{})
}

// BaselineFaultVariantsWithOptions is BaselineFaultVariants configured by opts.
func BaselineFaultVariantsWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]*journal.Journal, error) {
	bundles, err := baselineFaultBundlesWithOptions(j, limit, opts)
	if err != nil {
		return nil, err
	}
	out := make([]*journal.Journal, len(bundles))
	for i, b := range bundles {
		out[i] = b.journal
	}
	return out, nil
}

func baselineFaultBundles(j *journal.Journal, limit int) ([]variantBundle, error) {
	return baselineFaultBundlesWithOptions(j, limit, FaultVariantOptions{})
}

func baselineFaultBundlesWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]variantBundle, error) {
	if excludedKindSet(opts.ExcludeKinds)[KindGatewayFault] {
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

	// Build fault candidate streams per step (interleaved across steps so every
	// step and driver gets covered early).
	var perStep [][]faultCandidate
	for sIdx := len(steps) - 1; sIdx >= 0; sIdx-- {
		cs := faultCandidatesForStep(base, steps, sIdx, true, opts)
		if len(cs) > 0 {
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
				info := journal.Variant{
					ID:       len(out) + 1,
					Mutation: fc.cand.mutation,
					Kind:     KindGatewayFault,
				}
				vj := buildVariant(j.Header.Meta, snap, env, fc.cand.steps, info)
				out = append(out, variantBundle{journal: vj, baseline: fc.baseline})
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out, nil
}

// faultCandidatesForStep generates deterministic, interleaved driver-level
// fault-injection + redelivery schedules for step sIdx.
// When keepTail is true (healthy baseline capsules), steps after sIdx are
// preserved so full-trace invariants (like anti_lobotomy) remain accurate.
func faultCandidatesForStep(base []vstep, origSteps []*step, sIdx int, keepTail bool, opts FaultVariantOptions) []faultCandidate {
	excluded := excludedKindSet(opts.ExcludeKinds)
	if excluded[KindGatewayFault] {
		return nil
	}
	st := base[sIdx]
	type gwSlot struct {
		readIdx       int
		callNum       int // 1-based gateway call index within step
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
			// Skip kafka:commit in generic gateway_fault slots: Kafka offset commit
			// faults require a broker rebalance (batch_commit_advance Variant C)
			// rather than an impossible non-rebalance same-offset redelivery.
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
	// Order slots from LAST gateway call to FIRST (and highest outputsBefore first)
	// so the earliest variants hit the deepest point in the handler where side
	// effects have already been emitted (e.g. Lago L1's trailing Redis ZADD).
	for l, r := 0, len(slots)-1; l < r; l, r = l+1, r-1 {
		slots[l], slots[r] = slots[r], slots[l]
	}
	// Separate post-emit slots (gateways issued after >= 1 output in the recorded
	// step). Group 1 always probes ALL slots; deeper mutation groups focus on
	// post-emit slots when any exist so high-risk retry-leak paths get full
	// variant budget coverage (e.g. --variants 25 on multi-query handlers).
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

	makeSteps := func(prefix []vstep, attempts int, faultReadIdx int, errMsg string, inputOverride []byte, clockDelta time.Duration, tail []vstep) []vstep {
		out := make([]vstep, 0, len(prefix)+attempts+1+len(tail))
		for _, p := range prefix {
			cp := p
			cp.incident = false
			if clockDelta != 0 {
				cp.reads = cloneReadsShiftClock(p.reads, clockDelta)
			}
			out = append(out, cp)
		}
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
		for _, t := range tail {
			ct := t
			ct.incident = false
			if clockDelta != 0 {
				ct.reads = cloneReadsShiftClock(t.reads, clockDelta)
			}
			out = append(out, ct)
		}
		return out
	}

	makeAmbiguousCommitSteps := func(prefix []vstep, faultReadIdx int, attempt1Err, conflictErr string, tail []vstep) []vstep {
		out := make([]vstep, 0, len(prefix)+2+len(tail))
		for _, p := range prefix {
			cp := p
			cp.incident = false
			out = append(out, cp)
		}
		a1Reads := cloneReadsWithFault(st.reads, faultReadIdx, attempt1Err)
		out = append(out, vstep{input: st.input.Clone(), reads: a1Reads, incident: false})

		a2Reads := cloneReadsWithFault(st.reads, faultReadIdx, conflictErr)
		a2Reads = cloneReadsShiftClock(a2Reads, 100*time.Millisecond)
		out = append(out, vstep{input: st.input.Clone(), reads: a2Reads, incident: true})

		for _, t := range tail {
			ct := t
			ct.incident = false
			out = append(out, ct)
		}
		return out
	}

	makeStaleReadSteps := func(prefix []vstep, readIdx int, staleResp []byte, tail []vstep) []vstep {
		out := make([]vstep, 0, len(prefix)+1+len(tail))
		for _, p := range prefix {
			cp := p
			cp.incident = false
			out = append(out, cp)
		}
		reads := make([]journal.Record, len(st.reads))
		for i, r := range st.reads {
			reads[i] = r.Clone()
		}
		reads[readIdx].Response = append([]byte(nil), staleResp...)
		reads[readIdx].Error = ""
		out = append(out, vstep{input: st.input.Clone(), reads: reads, incident: true})

		for _, t := range tail {
			ct := t
			ct.incident = false
			out = append(out, ct)
		}
		return out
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
			cand:     candidate{mutation: desc, steps: makeSteps(prefix, 1, sl.readIdx, errMsg, nil, 0, tail)},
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
			cand:     candidate{mutation: desc, steps: makeSteps(prefix, 2, sl.readIdx, errMsg, nil, 0, tail)},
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
				cand:     candidate{mutation: desc, steps: makeSteps(prefix, 1, sl.readIdx, errMsg, nil, 0, tail)},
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
					cand:     candidate{mutation: desc, steps: makeSteps(prefix, 1, sl.readIdx, errMsg, nil, sh.d, tail)},
					baseline: fullBaseline,
				})
			}
		}
		if len(gClock) > 0 {
			groups = append(groups, gClock)
		}
	}

	// Group 5: Primary transient fault + history drop / prior redelivery (when sIdx > 0).
	if !excluded[KindDrop] && sIdx > 0 {
		var gHist []faultCandidate
		for d := sIdx - 1; d >= 0; d-- {
			droppedPrefix := append(cloneSteps(prefix[:d]), prefix[d+1:]...)
			droppedBase := computeStepBaseline(origSteps, 0, len(base), d)
			if !keepTail {
				droppedBase = computeStepBaseline(origSteps, 0, sIdx+1, d)
			}
			for _, sl := range deepSlots {
				errMsg := transientFaultForGateway(sl.gateway)
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery (input seq %d dropped)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg, prefix[d].input.Seq)
				gHist = append(gHist, faultCandidate{
					cand:     candidate{mutation: desc, steps: makeSteps(droppedPrefix, 1, sl.readIdx, errMsg, nil, 0, tail)},
					baseline: droppedBase,
				})
			}
		}
		if len(gHist) > 0 {
			groups = append(groups, gHist)
		}
	}

	// Group 6: Primary transient fault + input field perturbations (same mutated
	// input delivered on both Attempt 1 and Attempt 2). Skip mutations that
	// copy a unique-per-step identifier/key from another step (which would
	// create an artificial cross-step duplicate key collision under
	// at_most_once_emit).
	if !excluded[KindField] {
		fieldCands := fieldMutationsWith(base[:sIdx+1], sIdx, mutationOpts{signPreserving: true})
		if len(fieldCands) > 0 {
			var gFields []faultCandidate
			added := 0
			const maxFieldMuts = 20
			for _, fc := range fieldCands {
				if added >= maxFieldMuts {
					break
				}
				// Skip field removals on fault-injection variants so required schema
				// keys aren't stripped before the handler even reaches the gateway.
				if strings.HasSuffix(fc.mutation, " removed") {
					continue
				}
				mutData := fc.steps[sIdx].input.Data
				if introducesCrossStepKeyCollision(base, sIdx, mutData) {
					continue
				}
				added++
				mutLabel := fc.mutation
				if idx := strings.Index(mutLabel, ": "); idx >= 0 {
					mutLabel = mutLabel[idx+2:]
				}
				for _, sl := range deepSlots {
					errMsg := transientFaultForGateway(sl.gateway)
					desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s + redelivery (%s)",
						gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, errMsg, mutLabel)
					gFields = append(gFields, faultCandidate{
						cand:     candidate{mutation: desc, steps: makeSteps(prefix, 1, sl.readIdx, errMsg, mutData, 0, tail)},
						baseline: fullBaseline,
					})
				}
			}
			if len(gFields) > 0 {
				groups = append(groups, gFields)
			}
		}
	}

	// Group 7: Ambiguous-commit retries on write-like gateway calls:
	// Attempt 1 injects timeout/EOF/reset, Attempt 2 returns post-commit conflict.
	if opts.IncludeAmbiguousCommit {
		var gAmb []faultCandidate
		for _, attempt1Err := range ambiguousAttempt1Errors {
			for _, sl := range slots {
				if !isWriteLikeGatewayCall(st.reads[sl.readIdx]) {
					continue
				}
				conflictErr := postCommitConflictForGateway(sl.gateway)
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): ambiguous-commit (%s -> %s)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, attempt1Err, conflictErr)
				gAmb = append(gAmb, faultCandidate{
					cand:     candidate{mutation: desc, steps: makeAmbiguousCommitSteps(prefix, sl.readIdx, attempt1Err, conflictErr, tail)},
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
			earlier := collectEarlierReads(base, sIdx, sl.readIdx, cur, opKey)
			for _, er := range earlier {
				desc := fmt.Sprintf("%s on step seq %d (%s #%d): %s (replayed seq %d response)",
					gatewayFaultMutationPrefix, st.input.Seq, sl.gateway, sl.callNum, staleReadMutationTag, er.Seq)
				gStale = append(gStale, faultCandidate{
					cand:     candidate{mutation: desc, steps: makeStaleReadSteps(prefix, sl.readIdx, er.Response, tail)},
					baseline: fullBaseline,
				})
			}
		}
		if len(gStale) > 0 {
			groups = append(groups, gStale)
		}
	}

	// Interleave across groups so early candidates test diverse fault classes
	// (primary, double-retry, alt faults, clock shifts, history drops, field mutations,
	// ambiguous-commit, stale reads).
	var out []faultCandidate
	for i := 0; ; i++ {
		more := false
		for _, g := range groups {
			if i < len(g) {
				out = append(out, g[i])
				more = true
			}
		}
		if !more {
			break
		}
	}
	return out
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
// JSON path by a different step in base. That prevents fault-injection input
// perturbations from synthesizing fake duplicate transaction/event IDs across
// unrelated steps.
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
		if origLeaves[path] == newVal {
			continue
		}
		// Only guard string leaves (IDs, keys, tokens) that were distinct
		// across all steps of base before mutation.
		if len(newVal) == 0 || newVal[0] != '"' {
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
		rest := strings.TrimSpace(r.Gateway[idx+1:])
		if w := firstUpperWord(rest); w != "" {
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
		if er.Type != journal.TypeGateway || er.Error != "" {
			return
		}
		if bytes.Equal(er.Response, cur.Response) {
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

// --- Pillar 4: batch_commit_advance transport-aware perturbation schedules ---

const (
	retryDomainInProcess       = "in_process_retry"
	retryDomainRebalance       = "rebalance_redelivery"
	retryDomainBrokerDuplicate = "broker_duplicate"
)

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
	bundles, err := batchCommitAdvanceBundlesWithOptions(j, limit, opts)
	if err != nil {
		return nil, err
	}
	out := make([]*journal.Journal, len(bundles))
	for i, b := range bundles {
		out[i] = b.journal
	}
	return out, nil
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

	for ki := 0; ki < len(ksteps); ki++ {
		cur := ksteps[ki]

		// Determine the multi-record batch [r_1..r_m] (m >= 2) either from an
		// existing multi-record kafka-batch step or by grouping two consecutive
		// same-(topic, partition) single-record steps.
		var (
			prefix       []vstep
			batchRecs    []kafkaBatchRecord
			batchReads   []journal.Record
			rLast        kafkaBatchRecord
			rLastReads   []journal.Record
			retryReads   []journal.Record
			faultSlots   []int // indices into batchReads belonging to r_last (or trailing record)
			nextStartIdx int
			hasMulti     bool
		)

		prefix = cloneSteps(base[:cur.stepIdx])

		if len(cur.records) >= 2 {
			hasMulti = true
			batchRecs = cloneKafkaBatchRecords(cur.records)
			batchReads = stripKafkaCommitGateways(cur.reads)
			rLast = batchRecs[len(batchRecs)-1]
			rLastReads = cloneRecordsSlice(batchReads)
			retryReads = cloneRecordsSlice(batchReads)
			// Only the trailing non-commit gateway call is guaranteed to belong
			// to rLast when a multi-record batch was recorded as one step.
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
			r1 := cur.records[0]
			r2 := nextKS.records[0]
			if r2.Offset <= r1.Offset {
				r2.Offset = r1.Offset + 1
			}
			batchRecs = []kafkaBatchRecord{r1, r2}
			if len(nextKS.records) > 1 {
				for _, extra := range nextKS.records[1:] {
					prev := batchRecs[len(batchRecs)-1].Offset
					if extra.Offset <= prev {
						extra.Offset = prev + 1
					}
					batchRecs = append(batchRecs, extra)
				}
			}
			rLast = batchRecs[len(batchRecs)-1]
			rPrefixReads := stripKafkaCommitGateways(cur.reads)
			rLastReads = stripKafkaCommitGateways(nextKS.reads)
			r1ReadCount := len(rPrefixReads)
			batchReads = make([]journal.Record, 0, len(rPrefixReads)+len(rLastReads))
			batchReads = append(batchReads, cloneRecordsSlice(rPrefixReads)...)
			batchReads = append(batchReads, cloneRecordsSlice(rLastReads)...)
			// Place rLastReads before rPrefixReads so sequential handlers retrying
			// only r_last match its reads first, while concurrent batch handlers
			// that may fail r_1 and redeliver [r_1..r_m] still have all reads.
			retryReads = make([]journal.Record, 0, len(rLastReads)+len(rPrefixReads))
			retryReads = append(retryReads, cloneRecordsSlice(rLastReads)...)
			retryReads = append(retryReads, cloneRecordsSlice(rPrefixReads)...)
			// Only fault gateway slots belonging to r2 (nextKS.reads) so r1
			// succeeds cleanly as the committed prefix and r2 is the failing tail.
			faultSlots = trailingGatewaySlots(batchReads, r1ReadCount)
			nextStartIdx = nextKS.stepIdx + 1
		}

		// Variant C (commit_fault_then_rebalance) works for any batch (even 1 record).
		commitBatchRecs := batchRecs
		commitBatchReads := batchReads
		commitEndIdx := nextStartIdx
		if !hasMulti {
			commitBatchRecs = cloneKafkaBatchRecords(cur.records)
			commitBatchReads = stripKafkaCommitGateways(cur.reads)
			commitEndIdx = cur.stepIdx + 1
		}
		commitBaseline := computeStepBaseline(steps, 0, commitEndIdx, -1)
		commitBatchInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, commitBatchRecs)
		rebalInput := makeKafkaRebalanceInputRecord(cur.topic, cur.partition)
		for _, commitErr := range kafkaCommitFaultErrors {
			faultedReads := cloneRecordsSlice(commitBatchReads)
			faultedReads = append(faultedReads, journal.Record{
				Type:    journal.TypeGateway,
				Flags:   journal.FlagCritical,
				Gateway: kafkaCommitGateway,
				Error:   commitErr,
			})
			stepsC := make([]vstep, 0, len(prefix)+3)
			stepsC = append(stepsC, cloneSteps(prefix)...)
			stepsC = append(stepsC,
				vstep{input: commitBatchInput.Clone(), reads: faultedReads, incident: false},
				vstep{input: rebalInput.Clone(), reads: nil, incident: false},
				vstep{input: commitBatchInput.Clone(), reads: cloneReadsShiftClock(commitBatchReads, 100*time.Millisecond), incident: true},
			)
			desc := fmt.Sprintf("%s (%s) on %s [%s]: %s + rebalance + redelivery",
				batchCommitAdvancePrefix, batchVariantCommitRebal, commitBatchInput.Source, commitBatchInput.Position, commitErr)
			groupC = append(groupC, batchCandidate{
				cand:        candidate{mutation: desc, steps: stepsC},
				baseline:    commitBaseline,
				retryDomain: retryDomainBrokerDuplicate,
			})
		}

		if !hasMulti || len(faultSlots) == 0 {
			continue
		}

		// Limit per-batch gateway fault slots to the top 2 deepest non-commit calls
		// so budgets remain well-balanced across batches and variants A/B/C.
		if len(faultSlots) > 2 {
			faultSlots = faultSlots[:2]
		}

		failBatchInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, batchRecs)
		maxOff := maxBatchOffset(batchRecs)
		batchBaseline := computeStepBaseline(steps, 0, nextStartIdx, -1)

		// Find or synthesize clean follow-up batch [r_3] on the same (topic, partition)
		// for Variant A (partial_batch_fail_then_next_batch).
		nextRecs, nextReads := findOrSynthFollowupBatch(ksteps, cur.topic, cur.partition, nextStartIdx, maxOff, batchRecs[0], cur.reads)
		nextReads = stripKafkaCommitGateways(nextReads)
		nextBatchInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, nextRecs)

		for _, slotIdx := range faultSlots {
			gw := batchReads[slotIdx].Gateway
			errMsg := transientFaultForGateway(gw)
			faultedBatchReads := cloneReadsWithFault(batchReads, slotIdx, errMsg)

			// Variant A: partial_batch_fail_then_next_batch (in_process_retry domain).
			// Step 2 carries clean reads for any retried record(s) from [r_1..r_m]
			// plus nextBatch (for Pattern A rewind or Pattern B auto-retry + drain).
			step2Reads := make([]journal.Record, 0, len(retryReads)+len(nextReads))
			step2Reads = append(step2Reads, cloneReadsShiftClock(retryReads, 100*time.Millisecond)...)
			step2Reads = append(step2Reads, cloneReadsShiftClock(nextReads, 200*time.Millisecond)...)

			stepsA := make([]vstep, 0, len(prefix)+2)
			stepsA = append(stepsA, cloneSteps(prefix)...)
			stepsA = append(stepsA,
				vstep{input: failBatchInput.Clone(), reads: faultedBatchReads, incident: false},
				vstep{input: nextBatchInput.Clone(), reads: step2Reads, incident: true},
			)
			descA := fmt.Sprintf("%s (%s) on %s [%s] (%s): %s -> next batch [%s]",
				batchCommitAdvancePrefix, batchVariantPartialNext, failBatchInput.Source, failBatchInput.Position, gw, errMsg, nextBatchInput.Position)
			groupA = append(groupA, batchCandidate{
				cand:        candidate{mutation: descA, steps: stepsA},
				baseline:    batchBaseline,
				retryDomain: retryDomainInProcess,
			})

			// Variant B: partial_batch_fail_then_rebalance (rebalance_redelivery domain).
			// Step 3 carries clean reads for all records in [r_1..r_m] (rLast first)
			// so concurrent batch processors that fail an earlier record and rewind
			// to CommittedOffset on rebalance replay cleanly.
			redeliverInput := makeKafkaBatchInputRecord(cur.topic, cur.partition, []kafkaBatchRecord{rLast})
			stepsB := make([]vstep, 0, len(prefix)+3)
			stepsB = append(stepsB, cloneSteps(prefix)...)
			stepsB = append(stepsB,
				vstep{input: failBatchInput.Clone(), reads: cloneRecordsSlice(faultedBatchReads), incident: false},
				vstep{input: rebalInput.Clone(), reads: nil, incident: false},
				vstep{input: redeliverInput, reads: cloneReadsShiftClock(retryReads, 100*time.Millisecond), incident: true},
			)
			descB := fmt.Sprintf("%s (%s) on %s [%s] (%s): %s -> rebalance -> redeliver [%s]",
				batchCommitAdvancePrefix, batchVariantPartialRebal, failBatchInput.Source, failBatchInput.Position, gw, errMsg, redeliverInput.Position)
			groupB = append(groupB, batchCandidate{
				cand:        candidate{mutation: descB, steps: stepsB},
				baseline:    batchBaseline,
				retryDomain: retryDomainRebalance,
			})
		}
	}

	// Interleave Variants A, B, and C round-robin so every schedule class is
	// exercised early even under small explore budgets.
	groups := [][]batchCandidate{groupA, groupB, groupC}
	var out []variantBundle
	for round := 0; len(out) < limit; round++ {
		added := false
		for _, g := range groups {
			if round < len(g) && len(out) < limit {
				bc := g[round]
				info := journal.Variant{
					ID:       len(out) + 1,
					Mutation: bc.cand.mutation,
					Kind:     KindBatchCommitAdvance,
				}
				vj := buildVariant(j.Header.Meta, snap, env, bc.cand.steps, info)
				out = append(out, variantBundle{
					journal:     vj,
					baseline:    bc.baseline,
					retryDomain: bc.retryDomain,
				})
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
		part := parseKafkaPartitionFromPos(st.input.Position, recs)
		return parsedKafkaStep{
			stepIdx:   stepIdx,
			topic:     topic,
			partition: part,
			records:   recs,
			reads:     st.reads,
		}, true
	}
	if topic, ok := strings.CutPrefix(src, kafkaSourcePrefix); ok && topic != "" {
		part, off := parseKafkaSinglePosition(st.input.Position, int64(stepIdx))
		rec := kafkaBatchRecord{
			Offset: off,
		}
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
			if r.Offset < firstOff {
				firstOff = r.Offset
			}
			if r.Offset > lastOff {
				lastOff = r.Offset
			}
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
	data, _ := json.Marshal(kafkaControlPayload{
		Op:        "rebalance",
		Topic:     topic,
		Partition: &p,
	})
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
		if r.Offset > m {
			m = r.Offset
		}
	}
	return m
}

// stripKafkaCommitGateways returns a deep copy of reads with all kafka:commit
// TypeGateway records removed so healthy recorded commits from v0.5 capsules
// cannot shadow injected commit faults (Variant C) or mismatch synthetic batch
// commit offsets (Variants A & B).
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

// trailingGatewaySlots returns indices into reads[minIdx:] of healthy non-commit
// TypeGateway records, ordered from LAST to FIRST so the deepest side-effect
// seam (e.g. redis:zadd on the trailing batch record) is faulted first.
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
	// No later batch on the same (topic, partition): synthesize a clean [r_3]
	// at offset prevMaxOffset+1 with a distinct unique ID suffix so it never
	// creates artificial dedup-key collisions with r_1.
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
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return data, false
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return data, false
	}
	changed := false
	for k, v := range m {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		lk := strings.ToLower(k)
		if lk == "id" || lk == "transaction_id" || lk == "event_id" || lk == "message_id" || lk == "dedup_key" || lk == "idempotency_key" {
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
		return retryDomainRebalance
	case strings.Contains(mutation, batchVariantCommitRebal):
		return retryDomainBrokerDuplicate
	case strings.Contains(mutation, batchVariantPartialNext):
		return retryDomainInProcess
	}
	if j != nil {
		for _, r := range j.Records {
			if r.Type == journal.TypeInput && r.Source == kafkaControlSource && strings.Contains(strings.ToLower(string(r.Data)), `"rebalance"`) {
				return retryDomainRebalance
			}
		}
	}
	lowerMut := strings.ToLower(mutation)
	switch {
	case kind == KindDuplicate || strings.Contains(lowerMut, "delivered twice") || strings.Contains(lowerMut, "duplicated"):
		return retryDomainBrokerDuplicate
	case kind == KindSchrodingerFault || strings.Contains(mutation, schrodingerPreCommitTag) || strings.Contains(mutation, schrodingerPostCommitTag):
		return retryDomainInProcess
	case kind == KindGatewayFault || strings.Contains(mutation, gatewayFaultMutationPrefix):
		return retryDomainInProcess
	default:
		return ""
	}
}
