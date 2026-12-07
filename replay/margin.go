package replay

import (
	"math"

	"github.com/kavachlabs/kavach/internal/kconfig"
)

// ComputeMarginScore measures distance-to-violation relative to a baseline run
// across declarative non_negative, at_most_once_emit, and anti_lobotomy rules.
// Higher scores indicate schedules closer to (or violating) an invariant; the
// returned score is the maximum non-negative rule score.
func ComputeMarginScore(res *Result, baseRes *Result, rules []kconfig.InvariantRule, baseOutputs map[string]int) float64 {
	return computeMarginScoreWithPrefix(res, baseRes, 0, rules, baseOutputs)
}

func computeMarginScoreWithPrefix(
	res *Result,
	baseRes *Result,
	basePrefixLen int,
	rules []kconfig.InvariantRule,
	baseOutputs map[string]int,
) float64 {
	if res == nil || baseRes == nil || len(rules) == 0 {
		return 0
	}
	baseSteps := baseRes.Steps
	fullBaseline := true
	if basePrefixLen > 0 && basePrefixLen < len(baseSteps) {
		baseSteps = baseSteps[:basePrefixLen]
		fullBaseline = false
	}

	best := 0.0
	for _, r := range rules {
		var score float64
		switch r.Kind {
		case kconfig.KindNonNegative:
			score = marginNonNegative(r, baseSteps, res.Steps)
		case kconfig.KindAtMostOnceEmit:
			score = marginAtMostOnceEmit(r, baseSteps, res.Steps)
		case kconfig.KindAntiLobotomy:
			var refOutputs map[string]int
			if fullBaseline && len(baseOutputs) > 0 {
				refOutputs = baseOutputs
			}
			score = marginAntiLobotomy(r, baseSteps, res.Steps, refOutputs)
		}
		if score > best && !math.IsNaN(score) && !math.IsInf(score, 0) {
			best = score
		}
	}
	return best
}

func marginNonNegative(r kconfig.InvariantRule, baseSteps, runSteps []StepResult) float64 {
	if r.Field == "" {
		return 0
	}
	baseMin, hasBase := minRuleFieldValue(r, baseSteps)
	runMin, hasRun := minRuleFieldValue(r, runSteps)
	if !hasBase || !hasRun {
		return 0
	}
	denom := math.Abs(baseMin)
	if denom < 1 {
		denom = 1
	}
	m := (baseMin - runMin) / denom
	if m < 0 {
		return 0
	}
	return m
}

func minRuleFieldValue(r kconfig.InvariantRule, steps []StepResult) (float64, bool) {
	var minVal float64
	found := false
	for _, sr := range steps {
		for _, o := range sr.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			for _, val := range extractJSONPathValues(o.Data, r.Field) {
				num, ok := toFloat64(val)
				if !ok {
					continue
				}
				if !found || num < minVal {
					minVal = num
					found = true
				}
			}
		}
	}
	return minVal, found
}

func marginAtMostOnceEmit(r kconfig.InvariantRule, baseSteps, runSteps []StepResult) float64 {
	baseMax := maxEmitsPerKey(r, baseSteps)
	runMax := maxEmitsPerKey(r, runSteps)
	if runMax <= baseMax {
		return 0
	}
	return float64(runMax - baseMax)
}

func maxEmitsPerKey(r kconfig.InvariantRule, steps []StepResult) int {
	counts := make(map[string]int)
	maxCount := 0
	for _, sr := range steps {
		for _, o := range sr.Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if r.Key != "" {
				for _, val := range extractJSONPathValues(o.Data, r.Key) {
					ks := formatJSONKey(val)
					if ks == "" {
						continue
					}
					ck := o.Sink + "\x00" + ks
					counts[ck]++
					if counts[ck] > maxCount {
						maxCount = counts[ck]
					}
				}
			} else {
				ck := o.Sink + "\x00" + string(o.Data)
				counts[ck]++
				if counts[ck] > maxCount {
					maxCount = counts[ck]
				}
			}
		}
	}
	return maxCount
}

func marginAntiLobotomy(r kconfig.InvariantRule, baseSteps, runSteps []StepResult, refOutputs map[string]int) float64 {
	baseResCounts := countStepOutputsBySink(baseSteps)
	if len(refOutputs) == 0 {
		refOutputs = baseResCounts
	}
	if len(refOutputs) == 0 {
		return 0
	}
	runCounts := countStepOutputsBySink(runSteps)

	targets := r.TargetSinks()
	if len(targets) > 0 {
		best := 0.0
		for _, target := range targets {
			baseCount := countMatchingSink(refOutputs, target)
			if baseCount == 0 {
				continue
			}
			baseGot := countMatchingSink(baseResCounts, target)
			runGot := countMatchingSink(runCounts, target)
			baseRatio := float64(baseGot) / float64(baseCount)
			runRatio := float64(runGot) / float64(baseCount)
			m := baseRatio - runRatio
			if m > best {
				best = m
			}
		}
		return best
	}

	totalRef := sumSinkCounts(refOutputs)
	if totalRef == 0 {
		return 0
	}
	baseRatio := float64(sumSinkCounts(baseResCounts)) / float64(totalRef)
	runRatio := float64(sumSinkCounts(runCounts)) / float64(totalRef)
	m := baseRatio - runRatio
	if m < 0 {
		return 0
	}
	return m
}

func countStepOutputsBySink(steps []StepResult) map[string]int {
	counts := make(map[string]int)
	for _, sr := range steps {
		for _, o := range sr.Outputs {
			counts[o.Sink]++
		}
	}
	return counts
}

func sumSinkCounts(counts map[string]int) int {
	total := 0
	for _, n := range counts {
		total += n
	}
	return total
}
