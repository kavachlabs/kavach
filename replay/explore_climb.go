package replay

import (
	"math/rand"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
)

type exploreBaseline struct {
	res          *Result
	runSig       string
	stepMutating []int
	outputs      map[string]int
	work         int
	targets      map[string]int
	stepsCount   int
}

func newExploreBaseline(res *Result, outputs map[string]int, stepsCount int) exploreBaseline {
	var stepMut []int
	var work int
	targets := make(map[string]int)
	var runSig string
	if res != nil {
		stepMut = make([]int, len(res.Steps))
		for i, sr := range res.Steps {
			stepMut[i] = countMutatingGatewayCalls(sr)
		}
		work, targets = countWorkAndTargets(res.Steps)
		runSig = runEffectSignatureSteps(res.Steps)
	}
	return exploreBaseline{
		res:          res,
		runSig:       runSig,
		stepMutating: stepMut,
		outputs:      outputs,
		work:         work,
		targets:      targets,
		stepsCount:   stepsCount,
	}
}

func (b exploreBaseline) stepsSlice(prefixLen int) []StepResult {
	if b.res == nil {
		return nil
	}
	if prefixLen > 0 && prefixLen < len(b.res.Steps) {
		return b.res.Steps[:prefixLen]
	}
	return b.res.Steps
}

func (b exploreBaseline) prefixRunSig(prefixLen int) string {
	if b.res == nil {
		return ""
	}
	if prefixLen <= 0 || prefixLen >= len(b.res.Steps) {
		return b.runSig
	}
	return runEffectSignatureSteps(b.res.Steps[:prefixLen])
}

func (b exploreBaseline) mutatingAt(idx int) int {
	if idx < 0 || idx >= len(b.stepMutating) {
		return 0
	}
	return b.stepMutating[idx]
}

type climbSeed struct {
	journal       *journal.Journal
	fixture       string
	kind          string
	hops          int
	mutation      string
	retryDomain   string
	baseIdx       int
	basePrefixLen int
	evalBaseline  map[string]int
}

type scoredClimbSeed struct {
	seed climbSeed
	fb   Feedback
}

func climbSeedFromCandidate(c exploreCandidate, hops int) climbSeed {
	return climbSeed{
		journal:       c.journal,
		fixture:       c.fixture,
		kind:          c.kind,
		hops:          hops,
		mutation:      c.mutation,
		retryDomain:   c.retryDomain,
		baseIdx:       c.baseIdx,
		basePrefixLen: c.basePrefixLen,
		evalBaseline:  c.evalBaseline,
	}
}

// climbPickTries bounds the search for a child that has not run yet.
const climbPickTries = 8

func (er *exploreRunner) runClimbPhase(phase1Seeds []scoredClimbSeed) error {
	climbStats := &ClimbStats{Target: er.target}
	var pool SeedPool[climbSeed]
	if er.poolKind == PoolFifo {
		pool = NewFifoSeedPool[climbSeed](er.energy)
	} else {
		hp := NewHeapSeedPool[climbSeed](er.energy)
		if er.target == TargetNovelty {
			hp.SetAnyPositiveUseful(true)
		}
		pool = hp
	}
	for _, s := range phase1Seeds {
		pool.Invest(s.seed, s.fb)
		climbStats.SeedsInvested++
		if s.fb.Score > climbStats.BestScore {
			climbStats.BestScore = s.fb.Score
		}
	}

	batchMax := max(er.opts.Parallel, 1)
	streamCache := make(map[*journal.Journal][][]exploreCandidate)
	for climbStats.Schedules < er.climbBudget {
		parent, ok := pool.Sample()
		if !ok {
			break
		}
		if parent.hops >= er.maxHops {
			pool.Revise()
			continue
		}

		batchSize := min(batchMax, er.climbBudget-climbStats.Schedules)
		if se := sampledSeedEnergy(pool); se > 0 && se < batchSize {
			batchSize = se
		}
		batchSize = max(batchSize, 1)

		parentStreams, cached := streamCache[parent.journal]
		if !cached {
			if _, _, pSteps, pErr := variantSource(parent.journal); pErr == nil && len(pSteps) > 0 {
				parentStreams = buildExploreStreamsWithOpts(parent.journal, parent.fixture, pSteps, er.excluded, max(er.budget, er.climbBudget), er.rng, false, true, exploreStreamExtras{
					vocab:          er.opts.Vocab,
					vocabAddFields: er.opts.VocabAddFields,
					faultTargets:   er.opts.FaultTargets,
				})
				parentStreams = er.dropUnreadableBatches(parentStreams)
			}
			streamCache[parent.journal] = parentStreams
		}
		if len(parentStreams) == 0 {
			pool.Revise()
			continue
		}

		batch := make([]exploreCandidate, 0, batchSize)
		for b := 0; b < batchSize; b++ {
			for try := 0; try < climbPickTries; try++ {
				if child, ok := pickClimbChild(parent, parentStreams, er.rng); ok && er.schedules.add(child) {
					batch = append(batch, child)
					break
				}
			}
		}
		if len(batch) == 0 {
			pool.Revise()
			continue
		}

		climbStats.Rounds++
		climbStats.Schedules += len(batch)
		er.report.SchedulesRun += len(batch)

		results, suppressedPerRun, err := er.runCandidateBatch(batch, "explore climb replay")
		if err != nil {
			return err
		}

		for i, c := range batch {
			if c.hops > climbStats.MaxHopsReached {
				climbStats.MaxHopsReached = c.hops
			}
			fb, passed := er.processOutcome(c, results[i], suppressedPerRun[i], true)
			if !passed {
				pool.Revise()
				continue
			}
			if fb.Valid && fb.Score > climbStats.BestScore {
				climbStats.BestScore = fb.Score
			}
			if pool.Useful(fb) && c.hops < er.maxHops {
				pool.Invest(climbSeedFromCandidate(c, c.hops), fb)
				climbStats.SeedsInvested++
			} else {
				pool.Revise()
			}
		}
	}
	er.report.Climb = climbStats
	return nil
}

func sampledSeedEnergy(pool SeedPool[climbSeed]) int {
	switch p := pool.(type) {
	case *HeapSeedPool[climbSeed]:
		if p.lastSampledSeq != 0 {
			if e, ok := p.bySeq[p.lastSampledSeq]; ok {
				return e.seed.Energy
			}
		}
		if len(p.items) > 0 {
			return p.items[0].seed.Energy
		}
	case *FifoSeedPool[climbSeed]:
		if len(p.queue) > 0 {
			return p.queue[0].seed.Energy
		}
	}
	return 0
}

func pickClimbChild(parent climbSeed, streams [][]exploreCandidate, rng *rand.Rand) (exploreCandidate, bool) {
	if len(streams) == 0 || rng == nil {
		return exploreCandidate{}, false
	}
	stream := streams[rng.Intn(len(streams))]
	if len(stream) == 0 {
		return exploreCandidate{}, false
	}
	pick := stream[rng.Intn(len(stream))]
	if pick.journal == nil {
		return exploreCandidate{}, false
	}

	chainedMut := pick.mutation
	if parent.mutation != "" {
		chainedMut = parent.mutation + " + " + pick.mutation
	}

	vj := *pick.journal
	meta := vj.Header.Meta
	if meta.Variant != nil {
		vc := *meta.Variant
		vc.Mutation = chainedMut
		if isFaultInjectionVariant(parent.journal) && !isFaultInjectionVariant(&vj) && parent.journal.Header.Meta.Variant != nil {
			vc.Kind = parent.journal.Header.Meta.Variant.Kind
		}
		meta.Variant = &vc
	} else {
		meta.Variant = &journal.Variant{Mutation: chainedMut, Kind: pick.kind}
	}
	vj.Header.Meta = meta

	domain := pick.retryDomain
	if domain == "" {
		domain = parent.retryDomain
	}

	evalBase := parent.evalBaseline
	if evalBase == nil || pick.kind == KindField || pick.kind == KindPair {
		evalBase = nil
	}

	mutIdx := pick.mutatedStepIdx
	if pick.kind != KindField {
		mutIdx = -1
	}

	return exploreCandidate{
		fixture:        parent.fixture,
		journal:        &vj,
		kind:           pick.kind,
		retryDomain:    domain,
		mutation:       chainedMut,
		stepsCount:     pick.stepsCount,
		evalBaseline:   evalBase,
		shrinkBaseline: evalBase,
		baseIdx:        parent.baseIdx,
		basePrefixLen:  parent.basePrefixLen,
		mutatedStepIdx: mutIdx,
		hops:           parent.hops + 1,
	}, true
}

func seedBaselineTimelines(seen map[string]bool, baseRes *Result) {
	if baseRes == nil || seen == nil {
		return
	}
	for _, sr := range baseRes.Steps {
		if s := stepEffectSignature(sr); s != "" {
			seen["step:"+s] = true
		}
	}
	for k := 0; k < len(baseRes.Steps); k++ {
		if rs := runEffectSignatureSteps(baseRes.Steps[:k+1]); rs != "" {
			seen["run:"+rs] = true
		}
	}
}

func scoreExploreFeedback(
	target string,
	res *Result,
	base exploreBaseline,
	basePrefixLen int,
	declRules []kconfig.InvariantRule,
	seenTimelines map[string]bool,
	covNovelty int,
) Feedback {
	if res == nil {
		return Feedback{}
	}
	switch target {
	case TargetMargin:
		return Feedback{
			Valid: true,
			Score: computeMarginScoreWithPrefix(res, base.res, basePrefixLen, declRules, base.outputs),
		}
	case TargetAmplification:
		ratio, _, _, _, _, _ := evaluateAmplification(res, base, basePrefixLen)
		return Feedback{Valid: true, Score: ratio}
	default: // TargetNovelty
		newCount := covNovelty
		for _, sr := range res.Steps {
			if s := stepEffectSignature(sr); s != "" {
				k := "step:" + s
				if !seenTimelines[k] {
					seenTimelines[k] = true
					newCount++
				}
			}
		}
		if rs := runEffectSignatureSteps(res.Steps); rs != "" {
			k := "run:" + rs
			if !seenTimelines[k] {
				seenTimelines[k] = true
				newCount++
			}
		}
		return Feedback{Valid: true, Score: float64(newCount)}
	}
}

func countWorkAndTargets(steps []StepResult) (int, map[string]int) {
	total := 0
	targets := make(map[string]int)
	for _, sr := range steps {
		for _, e := range effectiveStepEffects(sr) {
			if e.Kind == EffectKindGateway || e.Kind == EffectKindOutput {
				total++
				if e.Target != "" {
					targets[e.Target]++
				}
			}
		}
	}
	return total, targets
}

func evaluateAmplification(res *Result, base exploreBaseline, basePrefixLen int) (ratio float64, runWork, baseWork int, topTarget string, baseTargetCnt, runTargetCnt int) {
	if res == nil {
		return 0, 0, 0, "", 0, 0
	}
	baseWork, baseTargets := countWorkAndTargets(base.stepsSlice(basePrefixLen))
	var runTargets map[string]int
	runWork, runTargets = countWorkAndTargets(res.Steps)

	if runWork == 0 && baseWork == 0 {
		return 0, 0, 0, "", 0, 0
	}
	ratio = float64(runWork) / float64(max(baseWork, 1))

	bestDelta := -1
	bestTargetRatio := -1.0
	for tgt, rc := range runTargets {
		bc := baseTargets[tgt]
		delta := rc - bc
		tRatio := float64(rc) / float64(max(bc, 1))
		if delta > bestDelta || (delta == bestDelta && (tRatio > bestTargetRatio || (tRatio == bestTargetRatio && tgt < topTarget))) {
			bestDelta = delta
			bestTargetRatio = tRatio
			topTarget = tgt
			baseTargetCnt = bc
			runTargetCnt = rc
		}
	}
	if topTarget == "" {
		topTarget = "unknown"
	}
	return ratio, runWork, baseWork, topTarget, baseTargetCnt, runTargetCnt
}
