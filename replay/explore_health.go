package replay

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Health warning codes emitted by ExploreWith on ExploreReport.Warnings.
const (
	WarningLowEffectDiversity     = "low_effect_diversity"
	WarningEarlyValidationDiscard = "early_validation_discard"
	WarningUnexercisedRules       = "unexercised_rules"
)

type exploreHealthTracker struct {
	totalSchedules          int
	diverseEffectSchedules  int
	fieldSchedules          int
	earlyValidationDiscards int
}

func (h *exploreHealthTracker) observe(cand exploreCandidate, res *Result, baseRunSig string, baseMutatingAtMutatedStep int) {
	if h == nil || res == nil {
		return
	}
	h.totalSchedules++
	runSig := runEffectSignatureSteps(res.Steps)
	if runSig != baseRunSig {
		h.diverseEffectSchedules++
	}
	if cand.kind == KindField {
		h.fieldSchedules++
		if baseMutatingAtMutatedStep >= 1 {
			runMut := 0
			if cand.mutatedStepIdx >= 0 && cand.mutatedStepIdx < len(res.Steps) {
				runMut = countMutatingGatewayCalls(res.Steps[cand.mutatedStepIdx])
			}
			if runMut == 0 {
				h.earlyValidationDiscards++
			}
		}
	}
}

func evaluateExploreHealth(report *ExploreReport, h *exploreHealthTracker) []Warning {
	if report == nil {
		return nil
	}
	var out []Warning
	if h != nil && report.SchedulesRun >= 20 && h.totalSchedules > 0 && h.diverseEffectSchedules*5 < h.totalSchedules {
		pct := (float64(h.diverseEffectSchedules) / float64(h.totalSchedules)) * 100
		out = append(out, Warning{
			Code: WarningLowEffectDiversity,
			Message: fmt.Sprintf("low effect diversity: only %d of %d schedule(s) (%.0f%%) produced an effect timeline different from baseline",
				h.diverseEffectSchedules, h.totalSchedules, pct),
			Detail: "most mutations exercised the same effect timeline; add capsules covering more branches or inspect early rejections",
		})
	}
	if h != nil && h.fieldSchedules >= 10 && h.earlyValidationDiscards*2 > h.fieldSchedules {
		pct := (float64(h.earlyValidationDiscards) / float64(h.fieldSchedules)) * 100
		out = append(out, Warning{
			Code: WarningEarlyValidationDiscard,
			Message: fmt.Sprintf("early validation discard: %d of %d field schedule(s) (%.0f%%) ran zero mutating gateway calls on the mutated step while baseline ran >= 1",
				h.earlyValidationDiscards, h.fieldSchedules, pct),
			Detail: "field mutations may be hitting input/schema validation before reaching side-effecting handler logic",
		})
	}
	if len(report.InvariantStats) > 0 {
		var unexercised []string
		for _, st := range report.InvariantStats {
			switch st.Status {
			case InvariantStatusVacuous, InvariantStatusNotExercised, "unevaluated":
				unexercised = append(unexercised, st.Name)
			}
		}
		if len(unexercised) > 0 {
			out = append(out, Warning{
				Code:    WarningUnexercisedRules,
				Message: fmt.Sprintf("unexercised invariant rule(s): %s", strings.Join(unexercised, ", ")),
				Detail:  "these rules evaluated 0 cases across exploration; verify sink/field selectors or record capsules that exercise them",
			})
		}
	}
	return out
}

func stepEffectSignature(sr StepResult) string {
	effects := effectiveStepEffects(sr)
	if len(effects) == 0 {
		return ""
	}
	var b strings.Builder
	for i, e := range effects {
		if i > 0 {
			b.WriteByte('\n')
		}
		if e.Kind == EffectKindGateway {
			errFlag := "0"
			if e.Err != "" {
				errFlag = "1"
			}
			fmt.Fprintf(&b, "G:%s:%s", e.Target, errFlag)
		} else {
			canon := canonicalizeJSONIgnoring(e.Data, nil)
			sum := sha256.Sum256([]byte(canon))
			fmt.Fprintf(&b, "O:%s:%x", e.Target, sum)
		}
	}
	return b.String()
}

func runEffectSignatureSteps(steps []StepResult) string {
	if len(steps) == 0 {
		return ""
	}
	var parts []string
	for _, sr := range steps {
		if sig := stepEffectSignature(sr); sig != "" {
			parts = append(parts, sig)
		}
	}
	return strings.Join(parts, "\n--\n")
}

func countMutatingGatewayCalls(sr StepResult) int {
	n := 0
	for _, e := range effectiveStepEffects(sr) {
		if e.Kind == EffectKindGateway && e.Mutating {
			n++
		}
	}
	return n
}
