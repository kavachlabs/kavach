package replay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// CheckRules evaluates declarative invariant rules across journals using
// replayFn, reporting vacuity/exercised stats on clean runs and (when
// opts.Mutate is true) running targeted synthetic corruptions per rule kind to
// confirm each rule flips to "caught" rather than staying "blind".
func CheckRules(journals []*journal.Journal, rules []kconfig.InvariantRule, replayFn ReplayFunc, opts RuleCheckOptions) (*RuleCheckReport, error) {
	for i, r := range rules {
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("kavach: invariant[%d]: %w", i, err)
		}
	}
	if replayFn == nil {
		return nil, errors.New("kavach: CheckRules requires a non-nil replayFn")
	}

	type cleanRun struct {
		j        *journal.Journal
		res      *Result
		baseline map[string]int
	}
	cleanRuns := make([]cleanRun, len(journals))
	for i, j := range journals {
		res, err := replayFn(j)
		if err != nil {
			return nil, fmt.Errorf("kavach: replay journal %d: %w", i, err)
		}
		if res == nil {
			return nil, fmt.Errorf("kavach: replay journal %d returned nil result", i)
		}
		cleanRuns[i] = cleanRun{j: j, res: res, baseline: baselineForJournal(j)}
	}

	report := &RuleCheckReport{
		Passed:       true,
		Rules:        make([]RuleCheckResult, len(rules)),
		LintWarnings: LintRules(opts.Sinks, rules),
	}

	var holdsCount, vacuousCount, failCleanCount, blindCount int
	for idx, r := range rules {
		rr := RuleCheckResult{Name: r.Name, Kind: r.Kind}
		totalCases, totalSteps := 0, 0
		failsClean, sawHolds, sawReplayFail := false, false, false
		var failDetail string

		for _, cr := range cleanRuns {
			totalSteps += len(cr.res.Steps)
			if !cr.res.Passed() && cr.res.Status != StatusInvariantViolated {
				sawReplayFail = true
			}
			st := evalSingleRuleOnResult(r, cr.res, cr.baseline, cr.j)
			totalCases += st.Cases
			switch st.Status {
			case InvariantStatusViolated:
				if !failsClean {
					failsClean = true
					failDetail = st.Detail
				}
			case InvariantStatusHolds:
				sawHolds = true
			}
		}

		rr.Cases = totalCases
		switch {
		case failsClean:
			rr.Status = "fails-clean"
			rr.Detail = failDetail
			failCleanCount++
		case len(cleanRuns) == 0:
			rr.Status = "unevaluated"
			rr.Detail = "no journals provided"
		case r.Kind == kconfig.KindSometimes:
			if totalCases > 0 {
				rr.Status = InvariantStatusHolds
				holdsCount++
			} else if totalSteps > 0 {
				rr.Status = InvariantStatusNotExercised
				rr.Detail = fmt.Sprintf("sometimes condition never matched across %d step(s)", totalSteps)
				vacuousCount++
			} else {
				rr.Status = "unevaluated"
				rr.Detail = "no steps replayed"
			}
		case sawHolds || totalCases > 0:
			rr.Status = InvariantStatusHolds
			holdsCount++
		case sawReplayFail && totalSteps == 0:
			rr.Status = "unevaluated"
			rr.Detail = "replay failed before any step completed"
		default:
			rr.Status = InvariantStatusVacuous
			rr.Detail = fmt.Sprintf("rule evaluated 0 cases across %d step(s)", totalSteps)
			vacuousCount++
		}

		if opts.Mutate {
			if rr.Status == "fails-clean" || rr.Status == "unevaluated" {
				rr.MutationStatus = "skipped"
			} else {
				caught, caughtDetail, missReason := false, "", ""
				if r.Kind == kconfig.KindAtLeastOnceEmit && r.ConsistentPayloadOnRetry {
					dropCaught, payloadCaught := false, false
					var dropDetail, payloadDetail string
					for _, cr := range cleanRuns {
						if !dropCaught {
							if mutRes, mutJ, applied := corruptForRule(r, cr.res, cr.j, cr.baseline); applied {
								if ms := evalSingleRuleOnResult(r, mutRes, cr.baseline, mutJ); ms.Status == InvariantStatusViolated {
									dropCaught, dropDetail = true, ms.Detail
								}
							}
						}
						if !payloadCaught {
							if mutRes, mutJ, applied := corruptAtLeastOncePayloadMutation(r, cr.res, cr.j); applied {
								if ms := evalSingleRuleOnResult(r, mutRes, cr.baseline, mutJ); ms.Status == InvariantStatusViolated {
									payloadCaught, payloadDetail = true, ms.Detail
								}
							}
						}
						if dropCaught && payloadCaught {
							break
						}
					}
					if dropCaught && payloadCaught {
						caught = true
						caughtDetail = fmt.Sprintf("drop: %s; payload: %s", dropDetail, payloadDetail)
					} else if !dropCaught {
						missReason = fmt.Sprintf("synthetic sink-drop corruption for %s did not trigger rule %q", r.Kind, r.Name)
					} else {
						missReason = fmt.Sprintf("synthetic duplicate-payload corruption for %s did not trigger rule %q (check key %q)", r.Kind, r.Name, r.Key)
					}
				} else {
					for _, cr := range cleanRuns {
						mutRes, mutJ, applied := corruptForRule(r, cr.res, cr.j, cr.baseline)
						if !applied {
							continue
						}
						mutStat := evalSingleRuleOnResult(r, mutRes, cr.baseline, mutJ)
						if r.Kind == kconfig.KindSometimes {
							if rr.Status == InvariantStatusHolds && mutStat.Status == InvariantStatusNotExercised {
								caught = true
								caughtDetail = "removed matching target; rule flipped from holds to not_exercised"
								break
							}
						} else if mutStat.Status == InvariantStatusViolated {
							caught = true
							caughtDetail = mutStat.Detail
							break
						}
					}
				}
				if caught {
					rr.MutationStatus = "caught"
					rr.MutationDetail = caughtDetail
				} else {
					rr.MutationStatus = "blind"
					if missReason != "" {
						rr.MutationDetail = missReason
					} else {
						rr.MutationDetail = fmt.Sprintf("synthetic corruption for %s did not trigger rule %q", r.Kind, r.Name)
					}
					blindCount++
				}
			}
		}

		rr.Passed = true
		switch rr.Status {
		case "fails-clean", "unevaluated":
			rr.Passed = false
		case InvariantStatusVacuous, InvariantStatusNotExercised:
			if opts.StrictVacuous {
				rr.Passed = false
			}
		}
		if opts.Mutate && rr.MutationStatus == "blind" {
			rr.Passed = false
		}
		if !rr.Passed {
			report.Passed = false
		}
		report.Rules[idx] = rr
	}

	report.Summary = fmt.Sprintf("%d rule(s): %d holds, %d vacuous/not_exercised, %d fails-clean",
		len(rules), holdsCount, vacuousCount, failCleanCount)
	if opts.Mutate {
		report.Summary += fmt.Sprintf(", %d blind", blindCount)
	}
	if len(report.LintWarnings) > 0 {
		report.Summary += fmt.Sprintf(", %d lint warning(s)", len(report.LintWarnings))
	}
	return report, nil
}

func evalSingleRuleOnResult(r kconfig.InvariantRule, res *Result, baseline map[string]int, j *journal.Journal) InvariantStat {
	ev := newDeclarativeEvaluator([]kconfig.InvariantRule{r}, baseline)
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(j)
	for i, sr := range res.Steps {
		if ctx, ok := stepContextFor(i, sr.Seq, stepCtxBySeq, stepCtxList); ok {
			ev.observeStepContext(ctx.input, ctx.timeNS, ctx.hasClock)
		}
		if v := ev.checkStep(sr); v != nil {
			ev.markViolated(0, v)
			return ev.stats()[0]
		}
	}
	if res.Passed() {
		if v := ev.checkEnd(); v != nil {
			ev.markViolated(0, v)
		}
	}
	return ev.stats()[0]
}

type stepContext struct {
	input    *kavach.Input
	timeNS   int64
	hasClock bool
}

func stepContextFor(idx int, seq uint64, bySeq map[uint64]stepContext, list []stepContext) (stepContext, bool) {
	if ctx, ok := bySeq[seq]; ok {
		return ctx, true
	}
	if idx >= 0 && idx < len(list) {
		return list[idx], true
	}
	return stepContext{}, false
}

func extractJournalStepContexts(j *journal.Journal) (map[uint64]stepContext, []stepContext) {
	if j == nil {
		return nil, nil
	}
	recs := j.Records
	if j.Header.Meta.Start == journal.StartSnapshot && len(recs) > 0 {
		recs = recs[1:]
	}
	steps, err := splitSteps(recs)
	if err != nil {
		return nil, nil
	}
	bySeq := make(map[uint64]stepContext, len(steps))
	list := make([]stepContext, len(steps))
	var lastClock int64
	seenClock := false
	for i, st := range steps {
		for _, r := range st.reads {
			if r.Type == journal.TypeClock {
				lastClock = r.UnixNanos
				seenClock = true
			}
		}
		ctx := stepContext{
			input: &kavach.Input{
				Source:   st.input.Source,
				Position: st.input.Position,
				Data:     st.input.Data,
			},
			timeNS:   lastClock,
			hasClock: seenClock,
		}
		bySeq[st.input.Seq] = ctx
		list[i] = ctx
	}
	return bySeq, list
}

// --- Synthetic corruption helpers for CheckRules(Mutate: true) ---

func insertOutputAfter(outs []kavach.Output, idx int, extra kavach.Output) []kavach.Output {
	res := make([]kavach.Output, 0, len(outs)+1)
	res = append(res, outs[:idx+1]...)
	res = append(res, extra)
	return append(res, outs[idx+1:]...)
}

func mutateFirstMatchingOutputField(res *Result, r kconfig.InvariantRule, requireKey bool, fn func(any) (any, bool)) bool {
	for si := range res.Steps {
		for oi, o := range res.Steps[si].Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if requireKey && r.Key != "" && len(extractJSONPathValues(o.Data, r.Key)) == 0 {
				continue
			}
			if mutated, ok := mutateJSONPathInBytes(o.Data, r.Field, fn); ok {
				res.Steps[si].Outputs[oi].Data = mutated
				return true
			}
		}
	}
	return false
}

func corruptForRule(r kconfig.InvariantRule, res *Result, j *journal.Journal, baseline map[string]int) (*Result, *journal.Journal, bool) {
	mutRes := cloneResultForMutation(res)
	mutJ := cloneJournalDeep(j)

	switch r.Kind {
	case kconfig.KindAtMostOnceEmit:
		for si := range mutRes.Steps {
			for oi, o := range mutRes.Steps[si].Outputs {
				if !ruleMatchesSink(r, o.Sink) {
					continue
				}
				if r.EffectiveRetryScope() == kconfig.RetryScopeRebalance {
					nextSeq := nextStepSeq(mutRes, mutJ)
					dupSeq := nextSeq + 1
					if mutJ != nil {
						mutJ.Records = append(mutJ.Records,
							journal.Record{Seq: nextSeq, Type: journal.TypeInput, Source: "kafka:control", Data: []byte(`{"op":"rebalance"}`)},
							journal.Record{Seq: dupSeq, Type: journal.TypeInput, Source: "kafka:redelivery", Data: []byte(`{}`)},
						)
					}
					mutRes.Steps = append(mutRes.Steps,
						StepResult{Seq: nextSeq},
						StepResult{Seq: dupSeq, Outputs: []kavach.Output{{Sink: o.Sink, Data: clone(o.Data)}}},
					)
					return mutRes, mutJ, true
				}
				mutRes.Steps[si].Outputs = insertOutputAfter(mutRes.Steps[si].Outputs, oi, kavach.Output{Sink: o.Sink, Data: clone(o.Data)})
				return mutRes, mutJ, true
			}
		}
		return mutRes, mutJ, false

	case kconfig.KindNonNegative:
		ok := mutateFirstMatchingOutputField(mutRes, r, false, func(v any) (any, bool) {
			if _, isNum := toFloat64(v); !isNum {
				return nil, false
			}
			if _, isStr := v.(string); isStr {
				return "-1", true
			}
			return json.Number("-1"), true
		})
		return mutRes, mutJ, ok

	case kconfig.KindConservation:
		ok := mutateFirstMatchingOutputField(mutRes, r, true, func(v any) (any, bool) {
			f, isNum := toFloat64(v)
			if !isNum {
				return nil, false
			}
			next := strconv.FormatFloat(f+1, 'f', -1, 64)
			if _, isStr := v.(string); isStr {
				return next, true
			}
			return json.Number(next), true
		})
		return mutRes, mutJ, ok

	case kconfig.KindAntiLobotomy:
		if len(baseline) == 0 {
			return mutRes, mutJ, false
		}
		dropped := false
		for si := range mutRes.Steps {
			kept := mutRes.Steps[si].Outputs[:0]
			for _, o := range mutRes.Steps[si].Outputs {
				if ruleMatchesSink(r, o.Sink) {
					dropped = true
					continue
				}
				kept = append(kept, o)
			}
			mutRes.Steps[si].Outputs = kept
		}
		return mutRes, mutJ, dropped

	case kconfig.KindValueKeep:
		return mutRes, mutJ, corruptValueKeep(r, mutRes)

	case kconfig.KindEventually:
		return mutRes, mutJ, corruptRemovePattern(r, r.Target, r.Anchor, mutRes, mutJ)

	case kconfig.KindSometimes:
		return mutRes, mutJ, corruptSometimes(r, mutRes, mutJ)

	case kconfig.KindCausalOrder:
		return corruptForCausalOrder(r, mutRes, mutJ)

	case kconfig.KindOffsetSafety:
		return corruptForOffsetSafety(r, mutRes, mutJ)

	case kconfig.KindAtLeastOnceEmit:
		return corruptAtLeastOnceDropMutation(r, mutRes, mutJ)
	}
	return mutRes, mutJ, false
}

func corruptValueKeep(r kconfig.InvariantRule, mutRes *Result) bool {
	field := r.Field
	if field == "" {
		field = r.Expr
	}
	type loc struct{ si, oi int }
	hits := map[string][]loc{}
	var order []string
	for si := range mutRes.Steps {
		for oi, o := range mutRes.Steps[si].Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			gk, ok := valueKeepGroupKey(r, o.Data)
			if !ok || len(extractJSONPathValues(o.Data, field)) == 0 {
				continue
			}
			if _, seen := hits[gk]; !seen {
				order = append(order, gk)
			}
			hits[gk] = append(hits[gk], loc{si, oi})
		}
	}
	if len(order) == 0 {
		return false
	}
	for _, gk := range order {
		if len(hits[gk]) >= 2 {
			target := hits[gk][len(hits[gk])-1]
			o := mutRes.Steps[target.si].Outputs[target.oi]
			if mutated, ok := mutateJSONPathInBytes(o.Data, field, corruptValueForKeep); ok {
				mutRes.Steps[target.si].Outputs[target.oi].Data = mutated
				return true
			}
		}
	}
	first := hits[order[0]][0]
	o := mutRes.Steps[first.si].Outputs[first.oi]
	mutated, ok := mutateJSONPathInBytes(o.Data, field, corruptValueForKeep)
	if !ok {
		return false
	}
	if r.Value != "" {
		mutRes.Steps[first.si].Outputs[first.oi].Data = mutated
		return true
	}
	nextSeq := uint64(len(mutRes.Steps) + 1)
	if len(mutRes.Steps) > 0 {
		nextSeq = mutRes.Steps[len(mutRes.Steps)-1].Seq + 1
	}
	mutRes.Steps = append(mutRes.Steps, StepResult{
		Seq:     nextSeq,
		Outputs: []kavach.Output{{Sink: o.Sink, Data: mutated}},
	})
	return true
}

func corruptSometimes(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) bool {
	changed := false
	for si := range mutRes.Steps {
		kept := mutRes.Steps[si].Outputs[:0]
		for _, o := range mutRes.Steps[si].Outputs {
			if matchSometimesOutput(r, o) {
				changed = true
				continue
			}
			kept = append(kept, o)
		}
		mutRes.Steps[si].Outputs = kept
	}
	if mutJ != nil && len(r.TargetSinks()) == 0 {
		pat := r.Match
		if pat == "" {
			pat = r.Expr
		}
		if pat == "" {
			pat = r.Target
		}
		if pat != "" {
			for idx := range mutJ.Records {
				rec := &mutJ.Records[idx]
				if rec.Type == journal.TypeInput && matchExpr(pat, rec.Source, rec.Data, true) {
					rec.Data = stripPatternFromBytes(rec.Data, pat)
					changed = true
				}
			}
		} else if r.Field != "" {
			for idx := range mutJ.Records {
				rec := &mutJ.Records[idx]
				if rec.Type == journal.TypeInput && matchFieldAndValue(rec.Data, r.Field, r.Value) {
					rec.Data = deleteJSONPathInBytes(rec.Data, r.Field)
					changed = true
				}
			}
		}
	}
	return changed
}

func nextStepSeq(res *Result, j *journal.Journal) uint64 {
	var maxSeq uint64
	if res != nil {
		for _, sr := range res.Steps {
			if sr.Seq > maxSeq {
				maxSeq = sr.Seq
			}
		}
	}
	if j != nil {
		for _, rec := range j.Records {
			if rec.Seq > maxSeq {
				maxSeq = rec.Seq
			}
		}
	}
	return maxSeq + 1
}

func swapStepEffects(sr *StepResult, a, b int) {
	if len(sr.Effects) == 0 {
		sr.Effects = effectiveStepEffects(*sr)
	}
	sr.Effects[a], sr.Effects[b] = sr.Effects[b], sr.Effects[a]
	sr.Effects[a].Order = a
	sr.Effects[b].Order = b
}

func corruptForCausalOrder(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) (*Result, *journal.Journal, bool) {
	if r.EffectiveScope() == kconfig.ScopeTrace {
		stepCtxBySeq, stepCtxList := extractJournalStepContexts(mutJ)
		type effectLoc struct{ si, ei int }
		beforeByKey := map[string]effectLoc{}
		afterByKey := map[string]effectLoc{}
		var keyOrder []string

		for si := range mutRes.Steps {
			var curIn *kavach.Input
			if ctx, ok := stepContextFor(si, mutRes.Steps[si].Seq, stepCtxBySeq, stepCtxList); ok {
				curIn = ctx.input
			}
			for ei, e := range effectiveStepEffects(mutRes.Steps[si]) {
				if e.Err != "" {
					continue
				}
				isBefore := sinkMatchesTarget(e.Target, r.Before)
				isAfter := matchesAnyTarget(e.Target, r.After)
				if !isBefore && !isAfter {
					continue
				}
				ck, ok := extractCausalKey(r.Key, e, curIn)
				if !ok {
					continue
				}
				if isBefore {
					if _, exists := beforeByKey[ck]; !exists {
						beforeByKey[ck] = effectLoc{si: si, ei: ei}
						keyOrder = append(keyOrder, ck)
					}
				}
				if isAfter {
					if _, exists := afterByKey[ck]; !exists {
						afterByKey[ck] = effectLoc{si: si, ei: ei}
					}
				}
			}
		}

		for _, ck := range keyOrder {
			bl := beforeByKey[ck]
			al, hasAfter := afterByKey[ck]
			if !hasAfter {
				continue
			}
			if bl.si == al.si && bl.ei < al.ei {
				swapStepEffects(&mutRes.Steps[bl.si], bl.ei, al.ei)
				return mutRes, mutJ, true
			}
			if bl.si < al.si {
				if len(mutRes.Steps[bl.si].Effects) == 0 {
					mutRes.Steps[bl.si].Effects = effectiveStepEffects(mutRes.Steps[bl.si])
				}
				if len(mutRes.Steps[al.si].Effects) == 0 {
					mutRes.Steps[al.si].Effects = effectiveStepEffects(mutRes.Steps[al.si])
				}
				movedBefore := mutRes.Steps[bl.si].Effects[bl.ei]
				bEffs := mutRes.Steps[bl.si].Effects
				mutRes.Steps[bl.si].Effects = append(bEffs[:bl.ei], bEffs[bl.ei+1:]...)
				for k := range mutRes.Steps[bl.si].Effects {
					mutRes.Steps[bl.si].Effects[k].Order = k
				}
				if !r.EffectiveRequireBeforePresent() {
					movedBefore.Order = len(mutRes.Steps[al.si].Effects)
					mutRes.Steps[al.si].Effects = append(mutRes.Steps[al.si].Effects, movedBefore)
				}
				return mutRes, mutJ, true
			}
		}
		return mutRes, mutJ, false
	}

	for si := range mutRes.Steps {
		effects := effectiveStepEffects(mutRes.Steps[si])
		if len(effects) == 0 {
			continue
		}
		firstBefore, firstAfter := -1, -1
		for ei, e := range effects {
			if e.Err != "" {
				continue
			}
			if firstBefore == -1 && sinkMatchesTarget(e.Target, r.Before) {
				firstBefore = ei
			}
			if firstAfter == -1 && matchesAnyTarget(e.Target, r.After) {
				firstAfter = ei
			}
		}
		if firstBefore >= 0 && firstAfter >= 0 && firstBefore < firstAfter {
			swapStepEffects(&mutRes.Steps[si], firstBefore, firstAfter)
			return mutRes, mutJ, true
		}
	}
	return mutRes, mutJ, false
}

func corruptForOffsetSafety(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) (*Result, *journal.Journal, bool) {
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(mutJ)
	ruleTopic := ""
	if r.Source != "" {
		ruleTopic = kafkaTopicFromSource(r.Source)
	}

	sawSource, sawCommit := false, false
	var targetPK offsetPartitionKey
	var maxDelivered int64 = -1
	failedStepIdx := -1
	var failedOffset int64

	for si, sr := range mutRes.Steps {
		var curIn *kavach.Input
		if ctx, ok := stepContextFor(si, sr.Seq, stepCtxBySeq, stepCtxList); ok {
			curIn = ctx.input
		}
		var stepOffs []int64
		var stepPK offsetPartitionKey
		if curIn != nil && r.MatchesOffsetSource(curIn.Source) {
			for pk, recs := range extractStepDeliveredOffsets(curIn) {
				sawSource = true
				stepPK = pk
				for _, rec := range recs {
					stepOffs = append(stepOffs, rec.offset)
					if rec.offset > maxDelivered {
						maxDelivered = rec.offset
						targetPK = pk
					}
				}
			}
		}
		var stepCommitOff int64 = -1
		for _, o := range sr.Outputs {
			if sinkMatchesTarget(o.Sink, r.CommitSink) {
				if c, ok := parseCommitOutput(o.Data, ruleTopic); ok && (ruleTopic == "" || c.Topic == "" || c.Topic == ruleTopic) {
					sawCommit = true
					stepCommitOff = c.CommittedOffset
					if maxDelivered < 0 {
						targetPK = offsetPartitionKey{topic: c.Topic, partition: c.Partition}
					}
				}
			}
		}
		if failedStepIdx < 0 && len(stepOffs) > 0 {
			sort.Slice(stepOffs, func(i, j int) bool { return stepOffs[i] < stepOffs[j] })
			for _, off := range stepOffs {
				if (stepCommitOff >= 0 && off >= stepCommitOff) || (stepCommitOff < 0 && (sr.Error != "" || stepHasGatewayError(sr))) {
					failedStepIdx = si
					failedOffset = off
					targetPK = stepPK
					break
				}
			}
		}
	}

	if !sawSource || !sawCommit {
		return mutRes, mutJ, false
	}
	if targetPK.topic == "" {
		targetPK.topic = ruleTopic
	}

	if !r.EffectiveForbidCommitPastFailed() {
		nextSeq := nextStepSeq(mutRes, mutJ)
		badCommit, _ := json.Marshal(commitOutputWire{
			Topic: targetPK.topic, Partition: targetPK.partition,
			CommittedOffset: maxDelivered + 5, RecordOffsets: []int64{maxDelivered + 4},
		})
		if mutJ != nil {
			mutJ.Records = append(mutJ.Records, journal.Record{
				Seq: nextSeq, Type: journal.TypeInput, Source: "kafka:control", Data: []byte(`{"op":"drain"}`),
			})
		}
		mutRes.Steps = append(mutRes.Steps, StepResult{
			Seq:     nextSeq,
			Outputs: []kavach.Output{{Sink: r.CommitSink, Data: badCommit}},
		})
		return mutRes, mutJ, true
	}

	if failedStepIdx >= 0 {
		nextSeq := nextStepSeq(mutRes, mutJ)
		skipOff := failedOffset + 1
		batchData, _ := json.Marshal([]kafkaBatchRecord{{Offset: skipOff, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{}`))}})
		badCommit, _ := json.Marshal(commitOutputWire{
			Topic: targetPK.topic, Partition: targetPK.partition,
			CommittedOffset: failedOffset + 2, RecordOffsets: []int64{skipOff},
		})
		if mutJ != nil {
			mutJ.Records = append(mutJ.Records, journal.Record{
				Seq: nextSeq, Type: journal.TypeInput,
				Source:   "kafka-batch:" + targetPK.topic,
				Position: fmt.Sprintf("%d:%d-%d", targetPK.partition, skipOff, skipOff),
				Data:     batchData,
			})
		}
		injStep := StepResult{Seq: nextSeq, Outputs: []kavach.Output{{Sink: r.CommitSink, Data: badCommit}}}
		steps := make([]StepResult, 0, len(mutRes.Steps)+1)
		steps = append(steps, mutRes.Steps[:failedStepIdx+1]...)
		steps = append(steps, injStep)
		steps = append(steps, mutRes.Steps[failedStepIdx+1:]...)
		mutRes.Steps = steps
		return mutRes, mutJ, true
	}

	seqA := nextStepSeq(mutRes, mutJ)
	seqB := seqA + 1
	off1, off2, off3 := maxDelivered+1, maxDelivered+2, maxDelivered+3
	batchA, _ := json.Marshal([]kafkaBatchRecord{
		{Offset: off1, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{"seq":1}`))},
		{Offset: off2, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{"seq":2}`))},
	})
	batchB, _ := json.Marshal([]kafkaBatchRecord{
		{Offset: off3, ValueB64: base64.StdEncoding.EncodeToString([]byte(`{"seq":3}`))},
	})
	pauseData, _ := json.Marshal(map[string]any{"topic": targetPK.topic, "partitions": []int32{targetPK.partition}})
	commitA, _ := json.Marshal(commitOutputWire{
		Topic: targetPK.topic, Partition: targetPK.partition, CommittedOffset: off2, RecordOffsets: []int64{off1},
	})
	commitB, _ := json.Marshal(commitOutputWire{
		Topic: targetPK.topic, Partition: targetPK.partition, CommittedOffset: off3 + 1, RecordOffsets: []int64{off3},
	})
	if mutJ != nil {
		mutJ.Records = append(mutJ.Records,
			journal.Record{Seq: seqA, Type: journal.TypeInput, Source: "kafka-batch:" + targetPK.topic, Position: fmt.Sprintf("%d:%d-%d", targetPK.partition, off1, off2), Data: batchA},
			journal.Record{Seq: seqB, Type: journal.TypeInput, Source: "kafka-batch:" + targetPK.topic, Position: fmt.Sprintf("%d:%d-%d", targetPK.partition, off3, off3), Data: batchB},
		)
	}
	mutRes.Steps = append(mutRes.Steps,
		StepResult{
			Seq:     seqA,
			Error:   "synthetic retryable failure",
			Outputs: []kavach.Output{{Sink: "kafka:pause", Data: pauseData}, {Sink: r.CommitSink, Data: commitA}},
		},
		StepResult{Seq: seqB, Outputs: []kavach.Output{{Sink: r.CommitSink, Data: commitB}}},
	)
	return mutRes, mutJ, true
}

func corruptAtLeastOnceDropMutation(r kconfig.InvariantRule, mutRes *Result, mutJ *journal.Journal) (*Result, *journal.Journal, bool) {
	stepCtxBySeq, stepCtxList := extractJournalStepContexts(mutJ)
	for si := range mutRes.Steps {
		sr := &mutRes.Steps[si]
		if sr.Error != "" || sr.Panic != "" || sr.Crash != "" || sr.Timeout != "" {
			continue
		}
		if ctx, ok := stepContextFor(si, sr.Seq, stepCtxBySeq, stepCtxList); ok && ctx.input != nil && ctx.input.Source == "kafka:control" {
			continue
		}
		kept := make([]kavach.Output, 0, len(sr.Outputs))
		dropped := false
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) || (r.DLQSink != "" && sinkMatchesTarget(o.Sink, r.DLQSink)) {
				dropped = true
				continue
			}
			kept = append(kept, o)
		}
		if dropped {
			sr.Outputs = kept
			return mutRes, mutJ, true
		}
	}
	return mutRes, mutJ, false
}

func corruptAtLeastOncePayloadMutation(r kconfig.InvariantRule, res *Result, j *journal.Journal) (*Result, *journal.Journal, bool) {
	mutRes := cloneResultForMutation(res)
	mutJ := cloneJournalDeep(j)
	for si := range mutRes.Steps {
		for oi, o := range mutRes.Steps[si].Outputs {
			if !ruleMatchesSink(r, o.Sink) {
				continue
			}
			if _, _, hasKey := extractOutputDedupKey(o.Data, r.Key); !hasKey {
				continue
			}
			dup := kavach.Output{Sink: o.Sink, Data: mutatePayloadPreservingKey(o.Data)}
			mutRes.Steps[si].Outputs = insertOutputAfter(mutRes.Steps[si].Outputs, oi, dup)
			return mutRes, mutJ, true
		}
	}
	return mutRes, mutJ, false
}

func mutatePayloadPreservingKey(data []byte) []byte {
	if m, ok := decodeJSONObjectUseNumber(data); ok && m != nil {
		m["__kavach_mutated_payload__"] = true
		if b, err := json.Marshal(m); err == nil {
			return b
		}
	}
	out := make([]byte, len(data)+len("_mutated"))
	copy(out, data)
	copy(out[len(data):], "_mutated")
	return out
}

func corruptValueForKeep(v any) (any, bool) {
	if s, ok := v.(string); ok && s == "__kavach_mutated__" {
		return "__kavach_mutated_2__", true
	}
	return "__kavach_mutated__", true
}

func corruptRemovePattern(r kconfig.InvariantRule, targetPat, anchorPat string, mutRes *Result, mutJ *journal.Journal) bool {
	changed := false
	for si := range mutRes.Steps {
		kept := make([]kavach.Output, 0, len(mutRes.Steps[si].Outputs))
		for _, o := range mutRes.Steps[si].Outputs {
			if matchRulePatternOutput(r, targetPat, o) {
				if !matchRulePatternOutput(r, anchorPat, o) {
					changed = true
					continue
				}
				o.Data = stripPatternFromBytes(o.Data, targetPat)
				changed = true
			}
			kept = append(kept, o)
		}
		mutRes.Steps[si].Outputs = kept
	}
	if mutJ != nil {
		for idx := range mutJ.Records {
			rec := &mutJ.Records[idx]
			if rec.Type == journal.TypeInput && matchExpr(targetPat, rec.Source, rec.Data, true) && !matchExpr(anchorPat, rec.Source, rec.Data, true) {
				rec.Data = stripPatternFromBytes(rec.Data, targetPat)
				changed = true
			}
		}
	}
	return changed
}

func stripPatternFromBytes(data []byte, pat string) []byte {
	p := strings.TrimSpace(pat)
	p = strings.TrimPrefix(p, "input:")
	p = strings.TrimPrefix(p, "output:")
	p = strings.TrimSpace(p)
	if clauses := splitLogicalExpr(p, "&&"); len(clauses) > 1 {
		out := clone(data)
		for _, cl := range clauses {
			out = stripPatternFromBytes(out, cl)
		}
		return out
	}
	if lhs, _, _, ok := splitComparisonExpr(p); ok {
		return deleteJSONPathInBytes(data, lhs)
	}
	if strings.HasPrefix(p, "$.") || strings.HasPrefix(p, "$[") {
		return deleteJSONPathInBytes(data, p)
	}
	if bytes.Contains(data, []byte(p)) {
		return bytes.ReplaceAll(data, []byte(p), []byte("__kavach_removed__"))
	}
	return []byte("{}")
}

func cloneResultForMutation(res *Result) *Result {
	if res == nil {
		return nil
	}
	out := *res
	if res.Seq != nil {
		s := *res.Seq
		out.Seq = &s
	}
	out.Steps = make([]StepResult, len(res.Steps))
	for i, sr := range res.Steps {
		cp := sr
		cp.Outputs = make([]kavach.Output, len(sr.Outputs))
		for k, o := range sr.Outputs {
			cp.Outputs[k] = kavach.Output{Sink: o.Sink, Data: clone(o.Data)}
		}
		cp.Effects = cloneEffects(sr.Effects)
		out.Steps[i] = cp
	}
	return &out
}
