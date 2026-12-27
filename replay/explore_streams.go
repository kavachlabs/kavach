package replay

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

type exploreStreamExtras struct {
	vocab          map[string][]json.RawMessage
	vocabAddFields map[string]json.RawMessage
	faultTargets   []ExploreFaultTarget
}

type exploreCandidate struct {
	fixture        string
	journal        *journal.Journal
	kind           string
	retryDomain    string
	mutation       string
	stepsCount     int
	evalBaseline   map[string]int
	shrinkBaseline map[string]int
	baseIdx        int
	basePrefixLen  int
	mutatedStepIdx int
	hops           int
}

func bundleToExploreCandidate(fxName, kind, domain string, origStepsLen int, b variantBundle) exploreCandidate {
	_, _, vsteps, _ := variantSource(b.journal)
	if domain == "" {
		domain = b.retryDomain
	}
	return exploreCandidate{
		fixture:        fxName,
		journal:        b.journal,
		kind:           kind,
		retryDomain:    domain,
		mutation:       b.journal.Header.Meta.Variant.Mutation,
		stepsCount:     len(vsteps),
		evalBaseline:   b.baseline,
		shrinkBaseline: b.baseline,
		basePrefixLen:  origStepsLen,
		mutatedStepIdx: -1,
	}
}

func buildExploreStreamsWithOpts(j *journal.Journal, fxName string, origSteps []*step, excluded map[string]bool, budget int, rng *rand.Rand, includeCompound, keepPerKindTail bool, extras ...exploreStreamExtras) [][]exploreCandidate {
	var ext exploreStreamExtras
	if len(extras) > 0 {
		ext = extras[0]
	}
	if len(origSteps) == 0 {
		return nil
	}
	snap, env, _, err := variantSource(j)
	if err != nil {
		return nil
	}

	var streams [][]exploreCandidate
	exclSlice := excludedKeysSlice(excluded)
	bundleLimit := max(budget, MaxCandidates)

	// If j already carries a failure marker, include standard incident variants
	// with ambiguous-commit and stale-read fault injection enabled.
	markerStepIdx := -1
	for si, st := range origSteps {
		if st.marker != nil {
			markerStepIdx = si
			break
		}
	}
	if markerStepIdx >= 0 {
		if ivs, err := VariantsWithOptions(j, VariantOptions{
			ExcludeKinds:           exclSlice,
			IncludeAmbiguousCommit: true,
			IncludeStaleReads:      true,
			Vocab:                  ext.vocab,
			VocabAddFields:         ext.vocabAddFields,
		}); err == nil && len(ivs) > 0 {
			incStream := make([]exploreCandidate, 0, len(ivs))
			for _, vj := range ivs {
				_, _, vsteps, _ := variantSource(vj)
				k := vj.Header.Meta.Variant.Kind
				var base map[string]int
				if k == KindGatewayFault || k == KindClock || k == KindDuplicate {
					base = computeStepBaseline(origSteps, 0, len(origSteps), -1)
				}
				mut := vj.Header.Meta.Variant.Mutation
				mutIdx := -1
				if k == KindField {
					mutIdx = markerStepIdx
				}
				incStream = append(incStream, exploreCandidate{
					fixture:        fxName,
					journal:        vj,
					kind:           k,
					retryDomain:    inferScheduleRetryDomain(k, mut, vj),
					mutation:       mut,
					stepsCount:     len(vsteps),
					evalBaseline:   base,
					shrinkBaseline: base,
					basePrefixLen:  len(origSteps),
					mutatedStepIdx: mutIdx,
				})
			}
			streams = append(streams, incStream)
		}
	}

	// Framing and order come first, so that small budgets reach them. They must
	// also run before batch_commit_advance, which merges single-record polls
	// too: a bug caused by framing or order alone is then reported as such
	// rather than as a commit fault.
	perKind := perKindExploreStreams(j, fxName, snap, env, origSteps, excluded, exclSlice, keepPerKindTail, ext)
	streams = append(streams, batchFramingStreams(j.Header.Meta, snap, env, fxName, origSteps, excluded, bundleLimit)...)
	if moves := perKind[KindMove]; len(moves) > 0 {
		streams = append(streams, moves)
	}

	// Transport-aware consumer-loop batch_commit_advance stream (Variants A, B, C).
	if !excluded[KindBatchCommitAdvance] {
		if bcaBundles, err := batchCommitAdvanceBundlesWithOptions(j, bundleLimit, FaultVariantOptions{ExcludeKinds: exclSlice}); err == nil && len(bcaBundles) > 0 {
			bcaStream := make([]exploreCandidate, 0, len(bcaBundles))
			for _, b := range bcaBundles {
				bcaStream = append(bcaStream, bundleToExploreCandidate(fxName, KindBatchCommitAdvance, "", len(origSteps), b))
			}
			streams = append(streams, bcaStream)
		}
	}

	// Schrodinger paired pre-commit / post-commit outbound HTTP/RPC fault stream.
	if !excluded[KindSchrodingerFault] {
		if schBundles, err := schrodingerFaultBundlesWithOptions(j, bundleLimit, FaultVariantOptions{ExcludeKinds: exclSlice}); err == nil && len(schBundles) > 0 {
			schStream := make([]exploreCandidate, 0, len(schBundles))
			for _, b := range schBundles {
				schStream = append(schStream, bundleToExploreCandidate(fxName, KindSchrodingerFault, RetryDomainInProcess, len(origSteps), b))
			}
			schStream = prioritizeByFaultTargets(schStream, ext.faultTargets)
			streams = append(streams, schStream)
		}
	}

	// Gateway fault stream (includes primary/double/alt faults, clock+fault,
	// history-drop+fault, field+fault, ambiguous-commit, and stale reads).
	if !excluded[KindGatewayFault] {
		if bundles, err := baselineFaultBundlesWithOptions(j, bundleLimit, FaultVariantOptions{
			ExcludeKinds:           exclSlice,
			IncludeAmbiguousCommit: true,
			IncludeStaleReads:      true,
		}); err == nil && len(bundles) > 0 {
			var gwCore, gwAmbStale []exploreCandidate
			for _, b := range bundles {
				ec := bundleToExploreCandidate(fxName, KindGatewayFault, RetryDomainInProcess, len(origSteps), b)
				if strings.Contains(ec.mutation, "ambiguous-commit") || strings.Contains(ec.mutation, staleReadMutationTag) {
					gwAmbStale = append(gwAmbStale, ec)
				} else {
					gwCore = append(gwCore, ec)
				}
			}
			gwCore = prioritizeByFaultTargets(gwCore, ext.faultTargets)
			if len(gwCore) > 0 {
				streams = append(streams, gwCore)
			}
			if len(gwAmbStale) > 0 {
				streams = append(streams, gwAmbStale)
			}
		}
	}

	for _, kind := range []string{KindClock, KindDuplicate, KindDrop, KindField, KindPair} {
		if cs := perKind[kind]; len(cs) > 0 {
			streams = append(streams, cs)
		}
	}

	if includeCompound {
		if compound := buildSeededCompoundCandidates(j, fxName, snap, env, origSteps, excluded, budget, rng); len(compound) > 0 {
			for ci := range compound {
				compound[ci].basePrefixLen = len(origSteps)
				compound[ci].mutatedStepIdx = -1
			}
			streams = append(streams, compound)
		}
	}

	return streams
}

// perKindExploreStreams mutates every step in turn, last step first, and groups
// the results by mutation kind.
func perKindExploreStreams(j *journal.Journal, fxName string, snap, env *journal.Record, origSteps []*step, excluded map[string]bool, exclSlice []string, keepPerKindTail bool, ext exploreStreamExtras) map[string][]exploreCandidate {
	origBase := make([]vstep, len(origSteps))
	for i, st := range origSteps {
		origBase[i] = vstep{input: st.input.Clone(), reads: cloneRecordsSlice(st.reads)}
	}
	perKind := map[string][]exploreCandidate{}

	fopts := FaultVariantOptions{
		ExcludeKinds:           exclSlice,
		IncludeAmbiguousCommit: true,
		IncludeStaleReads:      true,
	}
	mopts := mutationOpts{
		signPreserving: false,
		vocab:          ext.vocab,
		vocabAddFields: ext.vocabAddFields,
	}
	for k := len(origSteps) - 1; k >= 0; k-- {
		classes, activeKinds := candidatesFiltered(origSteps, k, mopts, excluded, fopts)
		prefixBase := computeStepBaseline(origSteps, 0, k+1, -1)
		for ci, kind := range activeKinds {
			if kind == KindGatewayFault || len(classes[ci]) == 0 {
				continue
			}
			var evalBase map[string]int
			if kind == KindClock || kind == KindDuplicate || kind == KindMove {
				evalBase = prefixBase
			}
			for _, c := range classes[ci] {
				if (kind == KindField || kind == KindPair) && k < len(c.steps) && introducesCrossStepKeyCollision(origBase, k, c.steps[k].input.Data) {
					continue
				}
				steps := c.steps
				baseLen := k + 1
				if keepPerKindTail && k < len(origBase)-1 {
					if kind == KindClock && !strings.HasPrefix(c.mutation, "failing step clock") && !strings.HasPrefix(c.mutation, "backward NTP") && !strings.HasPrefix(c.mutation, "intra-step clock") {
						continue
					}
					steps = append(cloneSteps(c.steps), cloneVStepsDeep(origBase[k+1:])...)
					baseLen = len(origBase)
				}
				mutIdx := -1
				if kind == KindField {
					mutIdx = k
				}
				info := journal.Variant{ID: len(perKind[kind]) + 1, Mutation: c.mutation, Kind: kind}
				vj := buildVariant(j.Header.Meta, snap, env, steps, info)
				perKind[kind] = append(perKind[kind], exploreCandidate{
					fixture:        fxName,
					journal:        vj,
					kind:           kind,
					retryDomain:    inferScheduleRetryDomain(kind, c.mutation, vj),
					mutation:       c.mutation,
					stepsCount:     len(steps),
					evalBaseline:   evalBase,
					shrinkBaseline: evalBase,
					basePrefixLen:  baseLen,
					mutatedStepIdx: mutIdx,
				})
			}
		}
	}
	return perKind
}

func prioritizeByFaultTargets(stream []exploreCandidate, targets []ExploreFaultTarget) []exploreCandidate {
	if len(stream) <= 1 || len(targets) == 0 {
		return stream
	}
	var prioritized, rest []exploreCandidate
	for _, c := range stream {
		low := strings.ToLower(c.mutation)
		matched := false
		for _, t := range targets {
			gw := strings.ToLower(strings.TrimSpace(t.Gateway))
			if gw == "" {
				continue
			}
			if strings.Contains(low, gw) {
				if t.GatewayOpIndex <= 0 || strings.Contains(low, fmt.Sprintf("#%d", t.GatewayOpIndex)) {
					matched = true
					break
				}
			}
		}
		if matched {
			prioritized = append(prioritized, c)
		} else {
			rest = append(rest, c)
		}
	}
	if len(prioritized) == 0 {
		return stream
	}
	return append(prioritized, rest...)
}

func buildSeededCompoundCandidates(
	j *journal.Journal,
	fxName string,
	snap, env *journal.Record,
	origSteps []*step,
	excluded map[string]bool,
	budget int,
	rng *rand.Rand,
) []exploreCandidate {
	if rng == nil || len(origSteps) == 0 {
		return nil
	}
	maxCompound := min(max(4, budget/4), 24)

	var out []exploreCandidate
	for n := 0; n < maxCompound; n++ {
		k := rng.Intn(len(origSteps))
		base := make([]vstep, len(origSteps))
		for i, st := range origSteps {
			base[i] = vstep{input: st.input.Clone(), reads: cloneRecordsSlice(st.reads), incident: i == k}
		}

		var parts []string
		// 1. Optional clock perturbation.
		if !excluded[KindClock] && hasAnyClockReads(base) {
			if clocks := clockShifts(base[:k+1], k); len(clocks) > 0 {
				pick := clocks[rng.Intn(len(clocks))]
				for i := 0; i <= k && i < len(pick.steps); i++ {
					base[i].reads = pick.steps[i].reads
				}
				parts = append(parts, pick.mutation)
			}
		}

		// 2. Optional field perturbation on step k (or drop/dup on earlier step).
		appliedSecond, appliedDuplicate := false, false
		if !excluded[KindField] && rng.Intn(2) == 0 {
			var filtered []candidate
			for _, fm := range fieldMutationsWith(base[:k+1], k, mutationOpts{signPreserving: false}) {
				if k < len(fm.steps) && !introducesCrossStepKeyCollision(base, k, fm.steps[k].input.Data) {
					filtered = append(filtered, fm)
				}
			}
			if len(filtered) > 0 {
				pick := filtered[rng.Intn(len(filtered))]
				base[k].input.Data = pick.steps[k].input.Data
				parts = append(parts, pick.mutation)
				appliedSecond = true
			}
		}
		if !appliedSecond && !excluded[KindDuplicate] {
			if dups := duplicates(base[:k+1], k); len(dups) > 0 {
				pick := dups[rng.Intn(len(dups))]
				base = append(cloneSteps(pick.steps), cloneSteps(base[k+1:])...)
				parts = append(parts, pick.mutation)
				appliedSecond = true
				appliedDuplicate = true
			}
		}
		if !appliedSecond && !excluded[KindDrop] && k > 0 {
			dropIdx := rng.Intn(k)
			parts = append(parts, fmt.Sprintf("input seq %d dropped", base[dropIdx].input.Seq))
			base = append(cloneSteps(base[:dropIdx]), base[dropIdx+1:]...)
		}

		// 3. Optional gateway fault on a step with gateway calls.
		appliedGatewayFault := false
		if !excluded[KindGatewayFault] && !appliedDuplicate {
			var gwStepIdxs []int
			for si, st := range base {
				for _, r := range st.reads {
					if r.Type == journal.TypeGateway && r.Error == "" && !sameGatewayName(r.Gateway, kafkaCommitGateway) {
						gwStepIdxs = append(gwStepIdxs, si)
						break
					}
				}
			}
			if len(gwStepIdxs) > 0 {
				si := gwStepIdxs[rng.Intn(len(gwStepIdxs))]
				var gwReadIdxs []int
				for ri, r := range base[si].reads {
					if r.Type == journal.TypeGateway && r.Error == "" && !sameGatewayName(r.Gateway, kafkaCommitGateway) {
						gwReadIdxs = append(gwReadIdxs, ri)
					}
				}
				if len(gwReadIdxs) > 0 {
					ri := gwReadIdxs[rng.Intn(len(gwReadIdxs))]
					gw := base[si].reads[ri].Gateway
					errMsg := transientFaultForGateway(gw)
					faulted := vstep{input: base[si].input.Clone(), reads: cloneReadsWithFault(base[si].reads, ri, errMsg)}
					retry := vstep{input: base[si].input.Clone(), reads: cloneReadsShiftClock(base[si].reads, 100*time.Millisecond), incident: true}
					nextBase := make([]vstep, 0, len(base)+1)
					nextBase = append(nextBase, base[:si]...)
					nextBase = append(nextBase, faulted, retry)
					nextBase = append(nextBase, base[si+1:]...)
					base = nextBase
					parts = append(parts, fmt.Sprintf("%s on %s: %s + redelivery", gatewayFaultMutationPrefix, gw, errMsg))
					appliedGatewayFault = true
				}
			}
		}

		if len(parts) < 2 {
			continue
		}
		kind := kindCompound
		if appliedGatewayFault {
			kind = KindGatewayFault
		}
		desc := "seeded compound: " + strings.Join(parts, " + ")
		vj := buildVariant(j.Header.Meta, snap, env, base, journal.Variant{ID: n + 1, Mutation: desc, Kind: kind})
		out = append(out, exploreCandidate{
			fixture:     fxName,
			journal:     vj,
			kind:        kind,
			retryDomain: inferScheduleRetryDomain(kind, desc, vj),
			mutation:    desc,
			stepsCount:  len(base),
		})
	}
	return out
}

// interleaveExploreCandidates takes one candidate per stream in turn until
// budget is spent. Schedules already in seen cost nothing: the stream's next
// new one runs in their place.
func interleaveExploreCandidates(streams [][]exploreCandidate, budget int, seen *scheduleSet) []exploreCandidate {
	if budget <= 0 || len(streams) == 0 {
		return nil
	}
	out := make([]exploreCandidate, 0, budget)
	next := make([]int, len(streams))
	for len(out) < budget {
		added := false
		for si, st := range streams {
			for next[si] < len(st) && !seen.add(st[next[si]]) {
				next[si]++
			}
			if next[si] == len(st) {
				continue
			}
			cand := st[next[si]]
			next[si]++
			if cand.journal != nil && cand.journal.Header.Meta.Variant != nil {
				cj := *cand.journal
				vcopy := *cj.Header.Meta.Variant
				vcopy.ID = len(out) + 1
				cj.Header.Meta.Variant = &vcopy
				cand.journal = &cj
			}
			out = append(out, cand)
			added = true
			if len(out) == budget {
				break
			}
		}
		if !added {
			break
		}
	}
	return out
}

func excludedKeysSlice(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	seen := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		seen[k] = true
		if m[k] {
			out = append(out, k)
		}
	}
	for k := range m {
		if !seen[k] {
			out = append(out, k)
		}
	}
	return out
}
