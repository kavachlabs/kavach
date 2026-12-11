package replay

import (
	"fmt"
	"sort"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
)

type invariantStatAggregator struct {
	order []string
	byKey map[string]*InvariantStat
}

func newInvariantStatAggregator(rules []kconfig.InvariantRule) *invariantStatAggregator {
	agg := &invariantStatAggregator{
		order: make([]string, 0, len(rules)),
		byKey: make(map[string]*InvariantStat, len(rules)),
	}
	for _, r := range rules {
		status := InvariantStatusVacuous
		if r.Kind == kconfig.KindSometimes {
			status = InvariantStatusNotExercised
		}
		agg.order = append(agg.order, r.Name)
		agg.byKey[r.Name] = &InvariantStat{Name: r.Name, Kind: r.Kind, Status: status}
	}
	return agg
}

func (a *invariantStatAggregator) observe(stats []InvariantStat) {
	for _, st := range stats {
		cur, ok := a.byKey[st.Name]
		if !ok {
			copySt := st
			a.order = append(a.order, st.Name)
			a.byKey[st.Name] = &copySt
			continue
		}
		cur.Cases += st.Cases
		if statPriority(st.Status) > statPriority(cur.Status) {
			cur.Status = st.Status
			if st.Detail != "" {
				cur.Detail = st.Detail
			}
		} else if cur.Detail == "" && st.Detail != "" {
			cur.Detail = st.Detail
		}
	}
}

func statPriority(status string) int {
	switch status {
	case InvariantStatusViolated:
		return 4
	case InvariantStatusHolds:
		return 3
	case InvariantStatusNotExercised:
		return 2
	case InvariantStatusVacuous:
		return 1
	default:
		return 0
	}
}

func (a *invariantStatAggregator) finalize() []InvariantStat {
	if len(a.order) == 0 {
		return nil
	}
	out := make([]InvariantStat, 0, len(a.order))
	for _, name := range a.order {
		st := *a.byKey[name]
		if st.Status != InvariantStatusViolated {
			if st.Cases > 0 {
				st.Status = InvariantStatusHolds
				st.Detail = ""
			} else if st.Kind == kconfig.KindSometimes {
				st.Status = InvariantStatusNotExercised
				if st.Detail == "" {
					st.Detail = "sometimes condition never matched across explored runs"
				}
			} else {
				st.Status = InvariantStatusVacuous
				if st.Detail == "" {
					st.Detail = "rule evaluated 0 cases across explored runs"
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// --- Domain-scoped invariant evaluation & sink idempotency suppression ---

// evaluateExploreResult applies domain-scoped declarative invariants and
// sink-idempotency semantics (v0.5 Section 5.1) to one explored schedule run.
func evaluateExploreResult(
	res *Result,
	j *journal.Journal,
	domain string,
	declRules []kconfig.InvariantRule,
	sinks map[string]kconfig.SinkSpec,
	ignoreFieldsBySink map[string][]string,
	baseline map[string]int,
	fixture string,
) []InformationalFinding {
	if res == nil {
		return nil
	}

	isRedeliveryDomain := domain == RetryDomainRebalance || domain == RetryDomainBrokerDuplicate
	var effectiveSinks map[string]kconfig.SinkSpec
	if len(sinks) > 0 {
		effectiveSinks = enrichSinkDedupKeys(sinks, declRules)
	}
	checkPayloadConsistency := func() bool {
		if len(effectiveSinks) == 0 {
			return false
		}
		if divs := CheckSinkPayloadConsistency(effectiveSinks, res.Steps, ignoreFieldsBySink); len(divs) > 0 {
			d := divs[0]
			res.Invariant = KindNonIdempotentDuplicate
			res.set(StatusInvariantViolated, d.SecondSeq, d.Detail)
			return true
		}
		return false
	}

	if isRedeliveryDomain && res.Status != StatusInvariantViolated && res.Status != StatusNondeterministic {
		if checkPayloadConsistency() {
			return nil
		}
	}

	var activeRules, suppressibleRules []kconfig.InvariantRule
	if isRedeliveryDomain && len(sinks) > 0 {
		for _, r := range declRules {
			if r.Kind == kconfig.KindAtMostOnceEmit && r.EffectiveRetryScope() == kconfig.RetryScopeAll {
				idempSinks, nonIdempSinks := splitRuleSinksByIdempotency(r, sinks)
				if len(idempSinks) > 0 {
					sr := r
					sr.Sink, sr.Sinks = "", idempSinks
					suppressibleRules = append(suppressibleRules, sr)
					if len(nonIdempSinks) > 0 {
						ar := r
						ar.Sink, ar.Sinks = "", nonIdempSinks
						activeRules = append(activeRules, ar)
					}
					continue
				}
			}
			activeRules = append(activeRules, r)
		}
	} else {
		activeRules = declRules
	}

	applyDeclarativeInvariantsWithDomain(res, activeRules, baseline, j, domain)

	if !isRedeliveryDomain && res.Passed() && checkPayloadConsistency() {
		return nil
	}
	if !isRedeliveryDomain || len(sinks) == 0 {
		return nil
	}
	return collectSuppressedIdempotentDuplicates(res, domain, suppressibleRules, sinks, ignoreFieldsBySink, fixture)
}

func enrichSinkDedupKeys(sinks map[string]kconfig.SinkSpec, rules []kconfig.InvariantRule) map[string]kconfig.SinkSpec {
	out := make(map[string]kconfig.SinkSpec, len(sinks))
	for k, v := range sinks {
		out[k] = v
	}
	for _, r := range rules {
		if r.Key == "" || (r.Kind != kconfig.KindAtMostOnceEmit && r.Kind != kconfig.KindAtLeastOnceEmit) {
			continue
		}
		for _, target := range r.TargetSinks() {
			if name, spec, ok := lookupSinkSpec(out, target); ok && spec.Idempotent && spec.DedupKey == "" {
				spec.DedupKey = r.Key
				out[name] = spec
			}
		}
	}
	return out
}

func splitRuleSinksByIdempotency(r kconfig.InvariantRule, sinks map[string]kconfig.SinkSpec) (idempotent, nonIdempotent []string) {
	for _, target := range r.TargetSinks() {
		if _, spec, ok := lookupSinkSpec(sinks, target); ok && spec.Idempotent {
			idempotent = append(idempotent, target)
		} else {
			nonIdempotent = append(nonIdempotent, target)
		}
	}
	return idempotent, nonIdempotent
}

func formatSuppressedDupMessage(cnt int, sink, domain, dedupKey string) string {
	msg := fmt.Sprintf("suppressed %d identical-payload duplicate emit(s) on idempotent sink %q in %s domain", cnt, sink, domain)
	if dedupKey != "" {
		msg += fmt.Sprintf(" (dedup_key %s)", dedupKey)
	}
	return msg
}

func collectSuppressedIdempotentDuplicates(
	res *Result,
	domain string,
	suppressibleRules []kconfig.InvariantRule,
	sinks map[string]kconfig.SinkSpec,
	ignoreFieldsBySink map[string][]string,
	fixture string,
) []InformationalFinding {
	if res == nil || len(res.Steps) == 0 {
		return nil
	}
	effectiveSinks := enrichSinkDedupKeys(sinks, suppressibleRules)
	ruleBySink := map[string]string{}
	for _, r := range suppressibleRules {
		for _, target := range r.TargetSinks() {
			if _, exists := ruleBySink[target]; !exists {
				ruleBySink[target] = r.Name
			}
		}
	}

	seen := map[string]string{}
	dupCountsBySink := map[string]int{}
	dedupKeyBySink := map[string]string{}

	for _, sr := range res.Steps {
		for _, o := range sr.Outputs {
			sinkName, spec, ok := lookupSinkSpec(effectiveSinks, o.Sink)
			if !ok || !spec.Idempotent {
				continue
			}
			keyVal, keyLabel, hasKey := extractOutputDedupKey(o.Data, spec.DedupKey)
			if !hasKey {
				continue
			}
			ignore := ignoreFieldsBySink[o.Sink]
			if len(ignore) == 0 && sinkName != o.Sink {
				ignore = ignoreFieldsBySink[sinkName]
			}
			canon := canonicalizeJSONIgnoring(o.Data, ignore)
			ck := o.Sink + "\x00" + keyVal
			if prevCanon, exists := seen[ck]; exists {
				if prevCanon == canon {
					dupCountsBySink[o.Sink]++
					if dedupKeyBySink[o.Sink] == "" {
						dk := spec.DedupKey
						if dk == "" {
							dk = keyLabel
						}
						dedupKeyBySink[o.Sink] = dk
					}
				}
			} else {
				seen[ck] = canon
			}
		}
	}

	if len(dupCountsBySink) == 0 {
		return nil
	}
	sinkNames := make([]string, 0, len(dupCountsBySink))
	for s := range dupCountsBySink {
		sinkNames = append(sinkNames, s)
	}
	sort.Strings(sinkNames)

	out := make([]InformationalFinding, 0, len(sinkNames))
	for _, sink := range sinkNames {
		cnt := dupCountsBySink[sink]
		ruleName := ruleBySink[sink]
		if ruleName == "" {
			for rSink, rName := range ruleBySink {
				if sinkMatchesTarget(sink, rSink) || sinkMatchesTarget(rSink, sink) {
					ruleName = rName
					break
				}
			}
		}
		dk := dedupKeyBySink[sink]
		out = append(out, InformationalFinding{
			Code:        InformationalSuppressedDuplicate,
			Sink:        sink,
			Rule:        ruleName,
			RetryDomain: domain,
			DedupKey:    dk,
			Count:       cnt,
			Fixture:     fixture,
			Message:     formatSuppressedDupMessage(cnt, sink, domain, dk),
		})
	}
	return out
}

type informationalAggregator struct {
	order []string
	byKey map[string]*InformationalFinding
	total int
}

func newInformationalAggregator() *informationalAggregator {
	return &informationalAggregator{byKey: map[string]*InformationalFinding{}}
}

func (a *informationalAggregator) add(inf InformationalFinding) {
	if inf.Count <= 0 {
		inf.Count = 1
	}
	a.total += inf.Count
	k := inf.Code + "\x00" + inf.Sink + "\x00" + inf.Rule + "\x00" + inf.RetryDomain + "\x00" + inf.Fixture
	if existing, ok := a.byKey[k]; ok {
		existing.Count += inf.Count
		existing.Message = formatSuppressedDupMessage(existing.Count, existing.Sink, existing.RetryDomain, existing.DedupKey)
		return
	}
	cp := inf
	a.order = append(a.order, k)
	a.byKey[k] = &cp
}

func (a *informationalAggregator) finalize() ([]InformationalFinding, int) {
	if len(a.order) == 0 {
		return nil, 0
	}
	out := make([]InformationalFinding, 0, len(a.order))
	for _, k := range a.order {
		out = append(out, *a.byKey[k])
	}
	return out, a.total
}
