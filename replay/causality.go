package replay

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
)

const (
	defaultCausalityPoints   = 8
	defaultCausalityBranches = 16
	defaultCausalitySeed     = int64(1)
)

// CausalityOptions configures prefix causality analysis in AnalyzeCausality.
type CausalityOptions struct {
	// Points is the number of initial prefix points spread evenly across 0..N
	// before bisecting the largest rate jump (default 8).
	Points int
	// Branches is the number of perturbed continuations evaluated per prefix
	// (default 16).
	Branches int
	// Seed seeds deterministic continuation sampling (default 1).
	Seed int64
	// ExcludeKinds lists mutation kinds (drop, duplicate, move, field, clock,
	// gateway_fault, schrodinger) to exclude from continuations.
	ExcludeKinds []string
	// InvariantsPath optionally loads declarative invariants and sink metadata
	// from YAML.
	InvariantsPath string
	// Invariants are inline declarative invariant rules evaluated alongside
	// InvariantsPath rules and handler-declared invariants.
	Invariants []kconfig.InvariantRule
	// TargetFailure overrides the failure signature to match across
	// continuations (default: FailureSignature of the initial replay).
	TargetFailure string
}

// CausalPoint summarizes failure likelihood when keeping the first Prefix steps
// verbatim and perturbing only steps after Prefix.
type CausalPoint struct {
	Prefix    int     `json:"prefix"`
	Seq       uint64  `json:"seq"`
	Rate      float64 `json:"rate"`
	Runs      int     `json:"runs"`
	Failures  int     `json:"failures"`
	Discarded int     `json:"discarded"`
}

// CausalJump identifies the single-step transition with the largest increase
// in failure rate.
type CausalJump struct {
	Seq    uint64  `json:"seq"`
	Prefix int     `json:"prefix"`
	Before float64 `json:"rate_before"`
	After  float64 `json:"rate_after"`
}

// CausalityResult reports prefix failure rates and the inferred root-cause step.
type CausalityResult struct {
	Failure string        `json:"failure"`
	Points  []CausalPoint `json:"points"`
	Jump    *CausalJump   `json:"jump,omitempty"`
	Replays int           `json:"replays"`
}

type causalCandidate struct {
	kind         string
	mutation     string
	stepIdx      int // primary step index >= k targeted by this mutation (-1 for global/drop-all)
	steps        []vstep
	evalBaseline map[string]int
}

type causalFamily struct {
	kind  string
	cands []causalCandidate
}

// causalBranchSpec stores Common Random Numbers (CRN) preferences per branch
// index so adjacent prefixes k and k+1 share identical perturbation choices
// wherever the target step remains >= k+1, avoiding binomial clumping noise.
type causalBranchSpec struct {
	famOrder   []string
	stepPref   []int
	dropAllPos int
	choiceSeed int64
}

func buildCausalBranchSpecs(activeTraceKinds []string, n, branches int, seed int64) []causalBranchSpec {
	rng := rand.New(rand.NewSource(seed))
	specs := make([]causalBranchSpec, branches)

	// Base step permutation per family round so early branches cover distinct steps.
	famStepBase := make(map[string][]int, len(activeTraceKinds))
	famCount := make(map[string]int, len(activeTraceKinds))
	for _, kind := range activeTraceKinds {
		famStepBase[kind] = rng.Perm(n)
	}

	var famOrderRound []int
	for b := 0; b < branches; b++ {
		var famOrder []string
		if len(activeTraceKinds) > 0 {
			if b%len(activeTraceKinds) == 0 {
				famOrderRound = rng.Perm(len(activeTraceKinds))
			}
			primary := activeTraceKinds[famOrderRound[b%len(activeTraceKinds)]]
			famOrder = make([]string, 0, len(activeTraceKinds))
			famOrder = append(famOrder, primary)
			// Prefer non-field schedule/timing perturbations as fallbacks before field
			// edits so payload-mutation weight does not artificially double at k=N-1
			// when drop/move have 0 suffix targets.
			var nonField, fieldFallback []string
			for _, ri := range rng.Perm(len(activeTraceKinds)) {
				knd := activeTraceKinds[ri]
				if knd == primary {
					continue
				}
				if knd == KindField {
					fieldFallback = append(fieldFallback, knd)
				} else {
					nonField = append(nonField, knd)
				}
			}
			famOrder = append(famOrder, nonField...)
			famOrder = append(famOrder, fieldFallback...)
		}

		var stepPref []int
		if len(famOrder) > 0 && n > 0 {
			primary := famOrder[0]
			idxInFam := famCount[primary]
			famCount[primary] = idxInFam + 1
			base := famStepBase[primary]
			stepPref = make([]int, n)
			shift := idxInFam % n
			for i := 0; i < n; i++ {
				stepPref[i] = base[(i+shift)%n]
			}
			// Re-shuffle tail beyond the first few entries if multiple wraps occur.
			if idxInFam >= n {
				stepPref = rng.Perm(n)
			}
		} else if n > 0 {
			stepPref = rng.Perm(n)
		}

		specs[b] = causalBranchSpec{
			famOrder:   famOrder,
			stepPref:   stepPref,
			dropAllPos: rng.Intn(max(n, 2)),
			choiceSeed: rng.Int63(),
		}
	}
	return specs
}

func (sp causalBranchSpec) pickCandidate(byKind map[string][]causalCandidate, k, n int, usedTargets map[string]map[int]int) (causalCandidate, bool) {
	for _, kind := range sp.famOrder {
		cands := byKind[kind]
		if len(cands) == 0 {
			continue
		}
		if usedTargets[kind] == nil {
			usedTargets[kind] = make(map[int]int)
		}
		if kind == KindClock {
			minUse := -1
			var best []int
			for i := range cands {
				u := usedTargets[kind][i]
				if minUse < 0 || u < minUse {
					minUse = u
					best = []int{i}
				} else if u == minUse {
					best = append(best, i)
				}
			}
			idx := best[int(sp.choiceSeed%int64(len(best)))]
			usedTargets[kind][idx]++
			return cands[idx], true
		}

		// Group candidates by targeted stepIdx (-1 for drop-all).
		byStep := make(map[int][]causalCandidate)
		var hasGlobal bool
		for _, c := range cands {
			byStep[c.stepIdx] = append(byStep[c.stepIdx], c)
			if c.stepIdx < 0 {
				hasGlobal = true
			}
		}

		// Walk sp.stepPref in deterministic CRN order (inserting -1 at dropAllPos).
		var ordered []int
		insertedGlobal := false
		for pos, sIdx := range sp.stepPref {
			if hasGlobal && !insertedGlobal && pos == sp.dropAllPos%max(len(sp.stepPref), 1) {
				ordered = append(ordered, -1)
				insertedGlobal = true
			}
			if sIdx >= k && len(byStep[sIdx]) > 0 {
				ordered = append(ordered, sIdx)
			}
		}
		if hasGlobal && !insertedGlobal {
			ordered = append(ordered, -1)
		}

		if len(ordered) > 0 {
			// Pick the least-visited step in ordered (preserving CRN priority on ties)
			// so branches within the same family spread across distinct suffix steps
			// without colliding on a single step when earlier steps are filtered out.
			chosenStep := ordered[0]
			minUse := usedTargets[kind][chosenStep]
			for _, s := range ordered[1:] {
				if u := usedTargets[kind][s]; u < minUse {
					minUse = u
					chosenStep = s
				}
			}
			visit := usedTargets[kind][chosenStep]
			usedTargets[kind][chosenStep] = visit + 1
			group := byStep[chosenStep]
			ci := int((sp.choiceSeed + int64(visit)) % int64(len(group)))
			return group[ci], true
		}
		ci := int(sp.choiceSeed % int64(len(cands)))
		return cands[ci], true
	}
	return causalCandidate{}, false
}

// AnalyzeCausality performs Antithesis/Ephyra-style prefix causality analysis on
// a failing journal j. It keeps the first k input steps verbatim, perturbs only
// steps after k with one seeded mutation from the variant families, measures
// evenly spaced prefixes from 0..N, and bisects the largest failure-rate rise
// down to a single step within <= 2*Points*Branches total replays.
func AnalyzeCausality(j *journal.Journal, replayFn ReplayFunc, opts CausalityOptions) (*CausalityResult, error) {
	if j == nil {
		return nil, errors.New("kavach: AnalyzeCausality requires a non-nil journal")
	}
	if replayFn == nil {
		return nil, errors.New("kavach: AnalyzeCausality requires a non-nil replayFn")
	}

	declRules, sinks, err := resolveInvariantsAndSinks(opts.InvariantsPath, opts.Invariants, nil)
	if err != nil {
		return nil, err
	}
	ignoreFieldsBySink := CollectIgnoreFieldsBySink(declRules)

	snap, env, origSteps, err := variantSource(j)
	if err != nil {
		return nil, err
	}
	n := len(origSteps)
	if n == 0 {
		return nil, errors.New("kavach: cannot analyze causality on journal with 0 steps")
	}

	var initBaseline map[string]int
	if j.Header.Meta.Variant == nil {
		initBaseline = baselineForJournal(j)
	}

	points := opts.Points
	if points <= 0 {
		points = defaultCausalityPoints
	}
	branches := opts.Branches
	if branches <= 0 {
		branches = defaultCausalityBranches
	}
	seed := opts.Seed
	if seed == 0 {
		seed = defaultCausalitySeed
	}
	maxReplays := 2 * points * branches

	replays := 1
	initRes, err := replayFn(j)
	if err != nil {
		return nil, fmt.Errorf("kavach: initial replay: %w", err)
	}
	if initRes == nil {
		return nil, errors.New("kavach: initial replay returned nil result")
	}
	_ = evaluateExploreResult(initRes, j, "", declRules, sinks, ignoreFieldsBySink, initBaseline, "")
	if initRes.Passed() {
		return nil, fmt.Errorf("kavach: journal does not fail on replay (%s)", initRes)
	}

	target := opts.TargetFailure
	if target == "" {
		target = FailureSignature(initRes)
	}
	if target == "" {
		return nil, errors.New("kavach: initial replay produced empty failure signature")
	}

	failIdx := causalityFailStepIndex(origSteps, initRes)
	base := make([]vstep, n)
	for i, st := range origSteps {
		base[i] = vstep{
			input:    st.input.Clone(),
			reads:    cloneRecordsSlice(st.reads),
			incident: i == failIdx,
		}
	}
	excluded := excludedKindSet(opts.ExcludeKinds)

	// Collect all families applicable across the trace (k=0) so CRN branch specs
	// assign stable family and step priorities across all prefixes.
	traceFams := buildCausalityFamilies(base, origSteps, 0, failIdx, initBaseline, excluded, opts.ExcludeKinds)
	activeTraceKinds := make([]string, 0, len(traceFams))
	for _, fam := range traceFams {
		activeTraceKinds = append(activeTraceKinds, fam.kind)
	}
	branchSpecs := buildCausalBranchSpecs(activeTraceKinds, n, branches, seed)

	measured := map[int]CausalPoint{}
	evalPrefix := func(k int) (CausalPoint, error) {
		if pt, ok := measured[k]; ok {
			return pt, nil
		}
		if k >= n {
			pt := CausalPoint{
				Prefix:   n,
				Seq:      prefixInputSeq(origSteps, n),
				Rate:     1.0,
				Runs:     1,
				Failures: 1,
			}
			measured[k] = pt
			return pt, nil
		}

		families := buildCausalityFamilies(base, origSteps, k, failIdx, initBaseline, excluded, opts.ExcludeKinds)
		byKind := make(map[string][]causalCandidate, len(families))
		for _, fam := range families {
			byKind[fam.kind] = fam.cands
		}

		var runs, failures, discarded int
		variantID := 0
		usedTargets := make(map[string]map[int]int)
		for b := 0; b < branches; b++ {
			if replays >= maxReplays {
				break
			}
			cand, ok := branchSpecs[b].pickCandidate(byKind, k, n, usedTargets)
			if !ok {
				cand = causalCandidate{
					kind:         "unperturbed",
					mutation:     fmt.Sprintf("prefix %d continuation (unperturbed)", k),
					steps:        cloneVStepsDeep(base),
					evalBaseline: initBaseline,
				}
			}

			variantID++
			info := journal.Variant{
				ID:       variantID,
				Mutation: cand.mutation,
				Kind:     cand.kind,
			}
			vj := buildVariant(j.Header.Meta, snap, env, cand.steps, info)
			replays++
			runs++

			res, err := replayFn(vj)
			if err != nil {
				return CausalPoint{}, fmt.Errorf("kavach: causality replay (prefix=%d, branch=%d): %w", k, b+1, err)
			}
			if res == nil {
				return CausalPoint{}, fmt.Errorf("kavach: causality replay (prefix=%d, branch=%d) returned nil result", k, b+1)
			}

			domain := inferScheduleRetryDomain(cand.kind, cand.mutation, vj)
			_ = evaluateExploreResult(res, vj, domain, declRules, sinks, ignoreFieldsBySink, cand.evalBaseline, "")

			if res.Status == StatusNondeterministic {
				discarded++
			} else if FailureSignature(res) == target {
				failures++
			}

			if !ok {
				break
			}
		}

		rate := 0.0
		valid := runs - discarded
		if valid > 0 {
			rate = float64(failures) / float64(valid)
		}
		pt := CausalPoint{
			Prefix:    k,
			Seq:       prefixInputSeq(origSteps, k),
			Rate:      rate,
			Runs:      runs,
			Failures:  failures,
			Discarded: discarded,
		}
		measured[k] = pt
		return pt, nil
	}

	grid := spreadPrefixes(n, points)
	pts := make([]CausalPoint, 0, len(grid)+4)
	for _, k := range grid {
		if k < n && replays >= maxReplays {
			continue
		}
		pt, err := evalPrefix(k)
		if err != nil {
			return nil, err
		}
		pts = insertCausalPoint(pts, pt)
	}

	// Ensure endpoint N is always present with rate 1.0 by definition.
	if _, ok := measured[n]; !ok {
		pt, err := evalPrefix(n)
		if err != nil {
			return nil, err
		}
		pts = insertCausalPoint(pts, pt)
	}

	// Bisect the largest rise until it spans a single step or replay budget is reached.
	for {
		bestIdx := largestCausalRiseIndex(pts)
		if bestIdx < 0 {
			break
		}
		if pts[bestIdx+1].Prefix-pts[bestIdx].Prefix <= 1 {
			break
		}
		if replays+branches > maxReplays {
			break
		}
		mid := (pts[bestIdx].Prefix + pts[bestIdx+1].Prefix) / 2
		if _, ok := measured[mid]; ok {
			break
		}
		pt, err := evalPrefix(mid)
		if err != nil {
			return nil, err
		}
		pts = insertCausalPoint(pts, pt)
	}

	var jump *CausalJump
	if bestIdx := largestCausalRiseIndex(pts); bestIdx >= 0 {
		lo := pts[bestIdx]
		hi := pts[bestIdx+1]
		jump = &CausalJump{
			Seq:    hi.Seq,
			Prefix: hi.Prefix,
			Before: lo.Rate,
			After:  hi.Rate,
		}
	}

	return &CausalityResult{
		Failure: target,
		Points:  pts,
		Jump:    jump,
		Replays: replays,
	}, nil
}

func prefixInputSeq(steps []*step, prefix int) uint64 {
	if prefix <= 0 || len(steps) == 0 {
		return 0
	}
	if prefix > len(steps) {
		prefix = len(steps)
	}
	return steps[prefix-1].input.Seq
}

func causalityFailStepIndex(steps []*step, res *Result) int {
	if res != nil && res.Seq != nil {
		targetSeq := *res.Seq
		lastLE := -1
		for i, st := range steps {
			if st.input.Seq == targetSeq {
				return i
			}
			if st.input.Seq <= targetSeq {
				lastLE = i
			}
		}
		if lastLE >= 0 {
			return lastLE
		}
	}
	for i, st := range steps {
		if st.marker != nil {
			return i
		}
	}
	return len(steps) - 1
}

func spreadPrefixes(n, points int) []int {
	if points <= 1 {
		if n == 0 {
			return []int{0}
		}
		return []int{0, n}
	}
	if n+1 <= points {
		out := make([]int, n+1)
		for i := 0; i <= n; i++ {
			out[i] = i
		}
		return out
	}
	out := make([]int, 0, points)
	seen := make(map[int]bool, points)
	for i := 0; i < points; i++ {
		p := int(math.Round(float64(i) * float64(n) / float64(points-1)))
		if p < 0 {
			p = 0
		}
		if p > n {
			p = n
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if !seen[n] {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

func insertCausalPoint(pts []CausalPoint, pt CausalPoint) []CausalPoint {
	for i, existing := range pts {
		if existing.Prefix == pt.Prefix {
			pts[i] = pt
			return pts
		}
		if existing.Prefix > pt.Prefix {
			pts = append(pts, CausalPoint{})
			copy(pts[i+1:], pts[i:])
			pts[i] = pt
			return pts
		}
	}
	return append(pts, pt)
}

func largestCausalRiseIndex(pts []CausalPoint) int {
	bestIdx := -1
	bestRise := 0.0
	for i := 0; i < len(pts)-1; i++ {
		rise := pts[i+1].Rate - pts[i].Rate
		if rise > bestRise {
			bestRise = rise
			bestIdx = i
		}
	}
	return bestIdx
}

func cloneVStepsDeep(in []vstep) []vstep {
	out := make([]vstep, len(in))
	for i, s := range in {
		out[i] = vstep{
			input:    s.input.Clone(),
			reads:    cloneRecordsSlice(s.reads),
			incident: s.incident,
		}
	}
	return out
}

func subtractStepsBaseline(base map[string]int, origSteps []*step, droppedIdxs []int) map[string]int {
	if base == nil {
		return nil
	}
	out := make(map[string]int, len(base))
	for k, v := range base {
		out[k] = v
	}
	for _, idx := range droppedIdxs {
		if idx < 0 || idx >= len(origSteps) {
			continue
		}
		for _, o := range origSteps[idx].outputs {
			out[o.Sink]--
			if out[o.Sink] < 0 {
				out[o.Sink] = 0
			}
		}
	}
	return out
}

func buildCausalityFamilies(
	base []vstep,
	origSteps []*step,
	k int,
	failIdx int,
	initBaseline map[string]int,
	excluded map[string]bool,
	excludeSlice []string,
) []causalFamily {
	n := len(base)
	if k < 0 || k >= n {
		return nil
	}
	prefix := cloneVStepsDeep(base[:k])
	for i := range prefix {
		prefix[i].incident = false
	}
	var tailAfterFail []vstep
	if failIdx+1 < n {
		tailAfterFail = cloneVStepsDeep(base[failIdx+1:])
		for i := range tailAfterFail {
			tailAfterFail[i].incident = false
		}
	}

	var out []causalFamily

	// 1. drop: reuse drops() over base[k : failIdx+1] so prefix[:k] stays verbatim.
	if !excluded[KindDrop] && k < failIdx {
		sub := cloneVStepsDeep(base[k : failIdx+1])
		sub[len(sub)-1].incident = true
		dcands := drops(sub, len(sub)-1)
		var cands []causalCandidate
		for _, c := range dcands {
			var dropped []int
			targetStep := -1
			if len(c.steps) == 1 && failIdx-k > 1 {
				for idx := k; idx < failIdx; idx++ {
					dropped = append(dropped, idx)
				}
			} else {
				ci := 0
				for si := 0; si < len(sub)-1; si++ {
					if ci < len(c.steps)-1 && c.steps[ci].input.Seq == sub[si].input.Seq {
						ci++
					} else {
						dropped = append(dropped, k+si)
						targetStep = k + si
					}
				}
			}
			steps := make([]vstep, 0, len(prefix)+len(c.steps)+len(tailAfterFail))
			steps = append(steps, cloneVStepsDeep(prefix)...)
			steps = append(steps, cloneVStepsDeep(c.steps)...)
			steps = append(steps, cloneVStepsDeep(tailAfterFail)...)
			cands = append(cands, causalCandidate{
				kind:         KindDrop,
				mutation:     c.mutation,
				stepIdx:      targetStep,
				steps:        steps,
				evalBaseline: subtractStepsBaseline(initBaseline, origSteps, dropped),
			})
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindDrop, cands: cands})
		}
	}

	// 2. duplicate: reuse duplicates() over base[k:].
	if !excluded[KindDuplicate] {
		sub := cloneVStepsDeep(base[k:])
		subFail := len(sub) - 1
		if failIdx >= k && failIdx < n {
			subFail = failIdx - k
		}
		dcands := duplicates(sub, subFail)
		var cands []causalCandidate
		for _, c := range dcands {
			// Identify duplicated source step index in base[k:] (first step whose Seq appears twice).
			dupStep := k + subFail
			seqCounts := make(map[uint64]int, len(c.steps))
			for _, st := range c.steps {
				seqCounts[st.input.Seq]++
				if seqCounts[st.input.Seq] > 1 {
					for si := range sub {
						if sub[si].input.Seq == st.input.Seq {
							dupStep = k + si
							break
						}
					}
					break
				}
			}
			steps := make([]vstep, 0, len(prefix)+len(c.steps)+len(tailAfterFail))
			steps = append(steps, cloneVStepsDeep(prefix)...)
			steps = append(steps, cloneVStepsDeep(c.steps)...)
			if subFail < len(sub)-1 {
				steps = append(steps, cloneVStepsDeep(base[failIdx+1:])...)
			}
			cands = append(cands, causalCandidate{
				kind:         KindDuplicate,
				mutation:     c.mutation,
				stepIdx:      dupStep,
				steps:        steps,
				evalBaseline: initBaseline,
			})
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindDuplicate, cands: cands})
		}
	}

	// 3. move: reuse moves() over base[k : failIdx+1] so prefix[:k] stays verbatim.
	if !excluded[KindMove] && k < failIdx {
		sub := cloneVStepsDeep(base[k : failIdx+1])
		sub[len(sub)-1].incident = true
		mcands := moves(sub, len(sub)-1)
		var cands []causalCandidate
		for _, c := range mcands {
			// Identify destination slot to in base[k:failIdx] where sub[len-1] moved.
			destStep := k
			incSeq := sub[len(sub)-1].input.Seq
			for si, st := range c.steps {
				if st.input.Seq == incSeq {
					destStep = k + si
					break
				}
			}
			steps := make([]vstep, 0, len(prefix)+len(c.steps)+len(tailAfterFail))
			steps = append(steps, cloneVStepsDeep(prefix)...)
			steps = append(steps, cloneVStepsDeep(c.steps)...)
			steps = append(steps, cloneVStepsDeep(tailAfterFail)...)
			cands = append(cands, causalCandidate{
				kind:         KindMove,
				mutation:     c.mutation,
				stepIdx:      destStep,
				steps:        steps,
				evalBaseline: initBaseline,
			})
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindMove, cands: cands})
		}
	}

	// 4. field: reuse fieldMutationsWith() per step in [k..N-1].
	if !excluded[KindField] {
		var cands []causalCandidate
		for sIdx := k; sIdx < n; sIdx++ {
			fcands := fieldMutationsWith(base, sIdx, mutationOpts{})
			for _, c := range fcands {
				cands = append(cands, causalCandidate{
					kind:         KindField,
					mutation:     c.mutation,
					stepIdx:      sIdx,
					steps:        cloneVStepsDeep(c.steps),
					evalBaseline: initBaseline,
				})
			}
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindField, cands: cands})
		}
	}

	// 5. clock: reuse clockShifts() over base[k:] so prefix[:k] clocks stay verbatim.
	if !excluded[KindClock] && hasAnyClockReads(base[k:]) {
		sub := cloneVStepsDeep(base[k:])
		targetInSub := len(sub) - 1
		if !hasClockReads(sub[targetInSub].reads) {
			for i := len(sub) - 1; i >= 0; i-- {
				if hasClockReads(sub[i].reads) {
					targetInSub = i
					break
				}
			}
		}
		ccands := clockShifts(sub, targetInSub)
		var cands []causalCandidate
		for _, c := range ccands {
			if !clocksDiffer(sub, c.steps) {
				continue
			}
			steps := make([]vstep, 0, len(prefix)+len(c.steps))
			steps = append(steps, cloneVStepsDeep(prefix)...)
			steps = append(steps, cloneVStepsDeep(c.steps)...)
			cands = append(cands, causalCandidate{
				kind:         KindClock,
				mutation:     c.mutation,
				stepIdx:      k + targetInSub,
				steps:        steps,
				evalBaseline: initBaseline,
			})
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindClock, cands: cands})
		}
	}

	// 6. gateway_fault: reuse faultCandidatesForStep() on steps in [k..N-1].
	if !excluded[KindGatewayFault] {
		gwExcl := append(append([]string(nil), excludeSlice...), KindDrop, KindClock, KindField)
		fopts := FaultVariantOptions{
			ExcludeKinds:           gwExcl,
			IncludeAmbiguousCommit: true,
			IncludeStaleReads:      true,
		}
		var cands []causalCandidate
		for sIdx := k; sIdx < n; sIdx++ {
			fcands := faultCandidatesForStep(base, origSteps, sIdx, true, fopts)
			for _, fc := range fcands {
				cands = append(cands, causalCandidate{
					kind:         KindGatewayFault,
					mutation:     fc.cand.mutation,
					stepIdx:      sIdx,
					steps:        cloneVStepsDeep(fc.cand.steps),
					evalBaseline: fc.baseline,
				})
			}
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindGatewayFault, cands: cands})
		}
	}

	// 7. schrodinger: reuse schrodingerCandidatesForStep() on steps in [k..N-1].
	if !excluded[KindSchrodingerFault] {
		schExcl := map[string]bool{
			KindClock: true,
			KindField: true,
		}
		var cands []causalCandidate
		for sIdx := k; sIdx < n; sIdx++ {
			scands := schrodingerCandidatesForStep(base, origSteps, sIdx, schExcl)
			for _, sc := range scands {
				cands = append(cands, causalCandidate{
					kind:         KindSchrodingerFault,
					mutation:     sc.cand.mutation,
					stepIdx:      sIdx,
					steps:        cloneVStepsDeep(sc.cand.steps),
					evalBaseline: sc.baseline,
				})
			}
		}
		if len(cands) > 0 {
			out = append(out, causalFamily{kind: KindSchrodingerFault, cands: cands})
		}
	}

	return out
}

func clocksDiffer(a, b []vstep) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if len(a[i].reads) != len(b[i].reads) {
			return true
		}
		for j := range a[i].reads {
			if a[i].reads[j].Type == journal.TypeClock && b[i].reads[j].Type == journal.TypeClock &&
				a[i].reads[j].UnixNanos != b[i].reads[j].UnixNanos {
				return true
			}
		}
	}
	return false
}
