package replay

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
)

// Inconclusive InformationalFinding codes emitted by CheckMetamorphic.
const (
	MetamorphicCodeNondeterministic   = "nondeterministic"
	MetamorphicCodeGatewayUnmatched   = "gateway_unmatched"
	MetamorphicCodeFaultNotAbsorbed   = "fault_not_absorbed"
	MetamorphicCodeStepFailed         = "step_failed"
	MetamorphicCodeBaselineFailed     = "baseline_failed"
	MetamorphicCodeInvalidBatchRecord = "invalid_batch_record"
)

// MetamorphicViolation records a sink-effect or committed-offset divergence
// between baseline execution and a metamorphic transform of the same input.
type MetamorphicViolation struct {
	Rule      string           `json:"rule"`
	Kind      string           `json:"kind"`
	Fixture   string           `json:"fixture,omitempty"`
	Transform string           `json:"transform"`
	Sink      string           `json:"sink"`
	Detail    string           `json:"detail"`
	Journal   *journal.Journal `json:"-"`
}

// MetamorphicReport summarizes CheckMetamorphic across all supplied rules and
// capsules.
type MetamorphicReport struct {
	Checked      int                    `json:"checked"`
	Inconclusive []InformationalFinding `json:"inconclusive,omitempty"`
	Violations   []MetamorphicViolation `json:"violations"`
}

// CheckMetamorphic evaluates opt-in metamorphic rules (batch_framing_equivalence
// and fault_absorption_equivalence) across journals using replayFn.
func CheckMetamorphic(journals []*journal.Journal, names []string, replayFn ReplayFunc, rules []kconfig.InvariantRule) (*MetamorphicReport, error) {
	if replayFn == nil {
		return nil, errors.New("kavach: CheckMetamorphic requires a non-nil replayFn")
	}
	for i, j := range journals {
		if j == nil {
			return nil, fmt.Errorf("kavach: journal[%d] is nil", i)
		}
	}

	var metaRules []kconfig.InvariantRule
	for i, r := range rules {
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("kavach: invariant[%d]: %w", i, err)
		}
		if kconfig.IsMetamorphicKind(r.Kind) {
			metaRules = append(metaRules, r)
		}
	}

	rep := &MetamorphicReport{
		Violations: []MetamorphicViolation{},
	}
	if len(metaRules) == 0 || len(journals) == 0 {
		return rep, nil
	}

	fixtureNameFor := func(i int) string {
		if i < len(names) && names[i] != "" {
			return names[i]
		}
		if journals[i].Header.Meta.Service != "" {
			return journals[i].Header.Meta.Service
		}
		return fmt.Sprintf("capsule-%d", i+1)
	}

	baseCache := make(map[int]*Result, len(journals))
	getBaseline := func(ji int) (*Result, error) {
		if res, ok := baseCache[ji]; ok {
			return res, nil
		}
		fx := fixtureNameFor(ji)
		res, err := replayFn(journals[ji])
		if err != nil {
			return nil, fmt.Errorf("kavach: baseline replay (%s): %w", fx, err)
		}
		if res == nil {
			return nil, fmt.Errorf("kavach: baseline replay (%s) returned nil result", fx)
		}
		baseCache[ji] = res
		return res, nil
	}

	incAgg := &metamorphicInfoAgg{index: map[string]int{}}

	for _, rule := range metaRules {
		for ji, j := range journals {
			fxName := fixtureNameFor(ji)

			var transforms []metamorphicTransform
			var preInconclusive []InformationalFinding
			switch rule.Kind {
			case kconfig.KindBatchFramingEquivalence:
				transforms, preInconclusive = buildBatchFramingTransforms(j, fxName, rule)
			case kconfig.KindFaultAbsorptionEquivalence:
				transforms = buildFaultAbsorptionTransforms(j, rule)
			}

			for _, inf := range preInconclusive {
				rep.Checked++
				incAgg.add(inf)
			}
			if len(transforms) == 0 {
				continue
			}

			baseRes, err := getBaseline(ji)
			if err != nil {
				return nil, err
			}
			if baseRes.Status == StatusNondeterministic {
				rep.Checked += len(transforms)
				incAgg.add(InformationalFinding{
					Code:    MetamorphicCodeNondeterministic,
					Rule:    rule.Name,
					Fixture: fxName,
					Sink:    "*",
					Count:   len(transforms),
					Message: fmt.Sprintf("baseline replay returned nondeterministic: %s", baseRes.Detail),
				})
				continue
			}
			if hasStepFailure(baseRes) || (baseRes.Status != StatusOK && baseRes.Status != StatusDiverged && baseRes.Status != StatusInvariantViolated) {
				rep.Checked += len(transforms)
				incAgg.add(InformationalFinding{
					Code:    MetamorphicCodeBaselineFailed,
					Rule:    rule.Name,
					Fixture: fxName,
					Sink:    "*",
					Count:   len(transforms),
					Message: fmt.Sprintf("baseline replay did not complete cleanly (%s)", baseRes.String()),
				})
				continue
			}

			for _, tr := range transforms {
				rep.Checked++
				transRes, err := replayFn(tr.journal)
				if err != nil {
					return nil, fmt.Errorf("kavach: metamorphic replay (%s, %s): %w", fxName, tr.desc, err)
				}
				if transRes == nil {
					return nil, fmt.Errorf("kavach: metamorphic replay (%s, %s) returned nil result", fxName, tr.desc)
				}

				if transRes.Status == StatusNondeterministic {
					incAgg.add(InformationalFinding{
						Code:        MetamorphicCodeNondeterministic,
						Rule:        rule.Name,
						Fixture:     fxName,
						Sink:        tr.targetSink,
						RetryDomain: tr.retryDomain,
						Count:       1,
						Message:     fmt.Sprintf("%s produced nondeterministic replay: %s", tr.desc, transRes.Detail),
					})
					continue
				}

				if reason, unmatched := hasUnmatchedGatewayRead(tr.journal, transRes); unmatched {
					incAgg.add(InformationalFinding{
						Code:        MetamorphicCodeGatewayUnmatched,
						Rule:        rule.Name,
						Fixture:     fxName,
						Sink:        tr.targetSink,
						RetryDomain: tr.retryDomain,
						Count:       1,
						Message:     fmt.Sprintf("%s could not match gateway read: %s", tr.desc, reason),
					})
					continue
				}

				if !transRes.Passed() || hasStepFailure(transRes) {
					code := MetamorphicCodeFaultNotAbsorbed
					if rule.Kind == kconfig.KindBatchFramingEquivalence {
						code = MetamorphicCodeStepFailed
					}
					incAgg.add(InformationalFinding{
						Code:        code,
						Rule:        rule.Name,
						Fixture:     fxName,
						Sink:        tr.targetSink,
						RetryDomain: tr.retryDomain,
						Count:       1,
						Message:     fmt.Sprintf("%s did not complete cleanly (%s)", tr.desc, firstFailureSummary(transRes)),
					})
					continue
				}

				vs := compareMetamorphicEquivalence(rule, fxName, tr.desc, baseRes, transRes, tr.journal)
				rep.Violations = append(rep.Violations, vs...)
			}
		}
	}

	if len(incAgg.items) > 0 {
		rep.Inconclusive = incAgg.items
	}
	return rep, nil
}

type metamorphicTransform struct {
	desc        string
	targetSink  string
	retryDomain string
	journal     *journal.Journal
}

type metamorphicInfoAgg struct {
	index map[string]int
	items []InformationalFinding
}

func (a *metamorphicInfoAgg) add(inf InformationalFinding) {
	if inf.Count <= 0 {
		inf.Count = 1
	}
	if inf.Sink == "" {
		inf.Sink = "*"
	}
	key := inf.Code + "\x00" + inf.Rule + "\x00" + inf.Fixture + "\x00" + inf.Sink + "\x00" + inf.RetryDomain
	if idx, ok := a.index[key]; ok {
		a.items[idx].Count += inf.Count
		return
	}
	a.index[key] = len(a.items)
	a.items = append(a.items, inf)
}

func hasStepFailure(res *Result) bool {
	if res == nil {
		return true
	}
	for _, sr := range res.Steps {
		if sr.Error != "" || sr.Panic != "" || sr.Crash != "" || sr.Timeout != "" {
			return true
		}
	}
	return false
}

func firstFailureSummary(res *Result) string {
	if res == nil {
		return "nil result"
	}
	for _, sr := range res.Steps {
		if f := failure(sr); f != "no failure" {
			return fmt.Sprintf("step seq %d %s", sr.Seq, f)
		}
	}
	return res.String()
}

func hasUnmatchedGatewayRead(vj *journal.Journal, res *Result) (string, bool) {
	if vj == nil || res == nil {
		return "", false
	}
	for _, sr := range res.Steps {
		if strings.Contains(sr.Error, "kavach: no recorded response") {
			return fmt.Sprintf("step seq %d: %s", sr.Seq, sr.Error), true
		}
		if strings.Contains(sr.Panic, "UnmatchedGateway") {
			return fmt.Sprintf("step seq %d: %s", sr.Seq, sr.Panic), true
		}
		for _, ef := range sr.Effects {
			if ef.Kind == EffectKindGateway && ef.Err == "kavach: no recorded response" {
				return fmt.Sprintf("step seq %d: gateway %s returned no recorded response", sr.Seq, ef.Target), true
			}
		}
	}

	// Check if any step with Synthesized > 0 had an unmatched gateway read in
	// replay/gateway_match.go (distinguishing gateway misses from benign clock/rand
	// synthesis during lenient replay).
	hasAnySynth := false
	for _, sr := range res.Steps {
		if sr.Synthesized > 0 {
			hasAnySynth = true
			break
		}
	}
	if !hasAnySynth {
		return "", false
	}

	_, _, vSteps, err := variantSource(vj)
	if err != nil {
		return "", false
	}
	antibody := IsAntibodyJournal(vj)
	for i, sr := range res.Steps {
		if sr.Synthesized == 0 || i >= len(vSteps) {
			continue
		}
		simEnv := &replayEnv{antibody: antibody}
		simEnv.reset(vSteps[i], true)
		hasCommitRec := false
		for _, r := range simEnv.gateways {
			if sameGatewayName(r.Gateway, kafkaCommitGateway) {
				hasCommitRec = true
				break
			}
		}
		for _, ef := range sr.Effects {
			if ef.Kind != EffectKindGateway {
				continue
			}
			if sameGatewayName(ef.Target, kafkaCommitGateway) && !hasCommitRec {
				continue
			}
			if !simMatchGatewayEffect(simEnv, ef) {
				return fmt.Sprintf("step seq %d: gateway %s unmatched in gateway_match (synthesized=%d)", sr.Seq, ef.Target, sr.Synthesized), true
			}
		}
	}
	return "", false
}

func simMatchGatewayEffect(env *replayEnv, ef EffectEvent) bool {
	raw := []byte(ef.Data)
	if _, ok, _ := env.matchGateway(ef.Target, raw); ok {
		return true
	}
	if len(raw) >= 2 && raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if _, ok, _ := env.matchGateway(ef.Target, []byte(s)); ok {
				return true
			}
		}
	}
	return false
}

// --- batch_framing_equivalence transform ---

func buildBatchFramingTransforms(j *journal.Journal, fxName string, rule kconfig.InvariantRule) ([]metamorphicTransform, []InformationalFinding) {
	ruleTopic, ok := kconfig.KafkaTopicFromSource(rule.Source)
	if !ok {
		return nil, nil
	}
	snap, env, steps, err := variantSource(j)
	if err != nil || len(steps) == 0 {
		return nil, nil
	}

	batchSource := kafkaBatchSourcePrefix + ruleTopic
	singleSource := kafkaSourcePrefix + ruleTopic

	hasMultiBatch := false
	hasAnyBatch := false
	for i, st := range steps {
		if st.input.Source == batchSource {
			hasAnyBatch = true
			if ks, ok := parseKafkaStep(i, st); ok && len(ks.records) > 1 {
				hasMultiBatch = true
			}
		}
	}

	if hasMultiBatch {
		var splitSteps []vstep
		splitCount := 0
		for i, st := range steps {
			if st.input.Source == batchSource {
				ks, ok := parseKafkaStep(i, st)
				if ok && len(ks.records) > 1 {
					splitCount++
					nonCommitReads := stripKafkaCommitGateways(st.reads)
					partReads := partitionBatchReads(nonCommitReads, ks.records)
					for ri, rec := range ks.records {
						recPart := ks.partition
						if rec.Partition != nil {
							recPart = *rec.Partition
						}
						var valBytes []byte
						if rec.ValueB64 != "" {
							dec, derr := base64.StdEncoding.DecodeString(rec.ValueB64)
							if derr != nil {
								return nil, []InformationalFinding{{
									Code:    MetamorphicCodeInvalidBatchRecord,
									Rule:    rule.Name,
									Fixture: fxName,
									Sink:    rule.Source,
									Count:   1,
									Message: fmt.Sprintf("step seq %d batch record %d invalid base64 value: %v", st.input.Seq, ri, derr),
								}}
							}
							valBytes = dec
						}
						splitSteps = append(splitSteps, vstep{
							input: journal.Record{
								Type:     journal.TypeInput,
								Source:   singleSource,
								Position: fmt.Sprintf("%d:%d", recPart, rec.Offset),
								Data:     valBytes,
							},
							reads: cloneRecordsSlice(partReads[ri]),
						})
					}
					continue
				}
			}
			splitSteps = append(splitSteps, vstep{
				input: st.input.Clone(),
				reads: cloneRecordsSlice(st.reads),
			})
		}

		desc := fmt.Sprintf("batch_framing_split(%s): split %d multi-record batch(es) into %d steps", rule.Source, splitCount, len(splitSteps))
		vj := buildVariant(j.Header.Meta, snap, env, splitSteps, journal.Variant{
			ID:       1,
			Kind:     kconfig.KindBatchFramingEquivalence,
			Mutation: desc,
		})
		return []metamorphicTransform{{
			desc:       desc,
			targetSink: rule.Source,
			journal:    vj,
		}}, nil
	}

	if hasAnyBatch {
		// Capsule already uses kafka-batch:<topic>, and every batch has <= 1 record.
		return nil, nil
	}

	// Single-record kafka:<topic> capsule: merge runs of >= 2 consecutive steps
	// on the same (topic, partition) into one kafka-batch:<topic> step.
	var mergedSteps []vstep
	mergedRuns := 0
	for i := 0; i < len(steps); {
		st := steps[i]
		if st.input.Source != singleSource {
			mergedSteps = append(mergedSteps, vstep{
				input: st.input.Clone(),
				reads: cloneRecordsSlice(st.reads),
			})
			i++
			continue
		}
		ks0, ok0 := parseKafkaStep(i, st)
		if !ok0 || len(ks0.records) == 0 {
			mergedSteps = append(mergedSteps, vstep{
				input: st.input.Clone(),
				reads: cloneRecordsSlice(st.reads),
			})
			i++
			continue
		}

		end := i + 1
		recs := []kafkaBatchRecord{ks0.records[0]}
		reads := stripKafkaCommitGateways(st.reads)
		for end < len(steps) {
			nextSt := steps[end]
			if nextSt.input.Source != singleSource {
				break
			}
			ksNext, okNext := parseKafkaStep(end, nextSt)
			if !okNext || len(ksNext.records) == 0 || ksNext.partition != ks0.partition {
				break
			}
			rec := ksNext.records[0]
			prevOff := recs[len(recs)-1].Offset
			if rec.Offset <= prevOff {
				rec.Offset = prevOff + 1
			}
			recs = append(recs, rec)
			reads = append(reads, stripKafkaCommitGateways(nextSt.reads)...)
			end++
		}

		if end-i >= 2 {
			mergedRuns++
			mergedSteps = append(mergedSteps, vstep{
				input: makeKafkaBatchInputRecord(ruleTopic, ks0.partition, recs),
				reads: reads,
			})
		} else {
			mergedSteps = append(mergedSteps, vstep{
				input: st.input.Clone(),
				reads: cloneRecordsSlice(st.reads),
			})
		}
		i = end
	}

	if mergedRuns == 0 {
		return nil, nil
	}

	desc := fmt.Sprintf("batch_framing_merge(%s): merged %d consecutive single-record run(s) into batch(es)", rule.Source, mergedRuns)
	vj := buildVariant(j.Header.Meta, snap, env, mergedSteps, journal.Variant{
		ID:       1,
		Kind:     kconfig.KindBatchFramingEquivalence,
		Mutation: desc,
	})
	return []metamorphicTransform{{
		desc:       desc,
		targetSink: rule.Source,
		journal:    vj,
	}}, nil
}

// partitionBatchReads splits non-commit reads of a multi-record batch step across
// its N records using (1) uniform per-record structural chunking when clean,
// (2) monotonic unique-token attribution when record identifiers appear in
// gateway requests, or (3) cloning all reads to every split step as fallback.
func partitionBatchReads(reads []journal.Record, recs []kafkaBatchRecord) [][]journal.Record {
	n := len(recs)
	out := make([][]journal.Record, n)
	if len(reads) == 0 || n <= 0 {
		return out
	}

	uniqueTokens := extractUniqueBatchRecordTokens(recs)
	readTag := make([]int, len(reads))
	for ri, rd := range reads {
		readTag[ri] = matchSingleRecordToken(rd, uniqueTokens)
	}

	// 1. Uniform structural chunking.
	if len(reads)%n == 0 {
		chunkLen := len(reads) / n
		uniform := true
		for c := 1; c < n && uniform; c++ {
			for k := 0; k < chunkLen; k++ {
				a := reads[k]
				b := reads[c*chunkLen+k]
				if a.Type != b.Type || a.Key != b.Key || !sameGatewayName(a.Gateway, b.Gateway) {
					uniform = false
					break
				}
			}
		}
		if uniform {
			for c := 0; c < n && uniform; c++ {
				for k := 0; k < chunkLen; k++ {
					if tag := readTag[c*chunkLen+k]; tag >= 0 && tag != c {
						uniform = false
						break
					}
				}
			}
		}
		if uniform {
			for c := 0; c < n; c++ {
				out[c] = cloneRecordsSlice(reads[c*chunkLen : (c+1)*chunkLen])
			}
			return out
		}
	}

	// 2. Monotonic unique-token partitioning across all N records.
	firstTag := make([]int, n)
	lastTag := make([]int, n)
	for i := 0; i < n; i++ {
		firstTag[i] = -1
		lastTag[i] = -1
	}
	prevTag := -1
	monotonic := true
	for ri, tag := range readTag {
		if tag < 0 {
			continue
		}
		if tag < prevTag {
			monotonic = false
			break
		}
		prevTag = tag
		if firstTag[tag] < 0 {
			firstTag[tag] = ri
		}
		lastTag[tag] = ri
	}
	allTagged := monotonic
	if allTagged {
		for i := 0; i < n; i++ {
			if firstTag[i] < 0 {
				allTagged = false
				break
			}
		}
	}
	if allTagged {
		start := 0
		for i := 0; i < n-1; i++ {
			end := lastTag[i] + 1
			out[i] = cloneRecordsSlice(reads[start:end])
			start = end
		}
		out[n-1] = cloneRecordsSlice(reads[start:])
		return out
	}

	// 3. Fallback: provide all non-commit reads to each split step (handles shared
	// batch-level lookups; gateway_match barriers safely turn unmatched cases
	// into inconclusive).
	for i := 0; i < n; i++ {
		out[i] = cloneRecordsSlice(reads)
	}
	return out
}

func extractUniqueBatchRecordTokens(recs []kafkaBatchRecord) [][]string {
	perRec := make([]map[string]bool, len(recs))
	docFreq := map[string]int{}
	for i, rec := range recs {
		toks := map[string]bool{}
		if rec.KeyB64 != "" {
			if kb, err := base64.StdEncoding.DecodeString(rec.KeyB64); err == nil {
				if s := strings.TrimSpace(string(kb)); len(s) >= 2 {
					toks[s] = true
				}
			}
		}
		if rec.ValueB64 != "" {
			if vb, err := base64.StdEncoding.DecodeString(rec.ValueB64); err == nil {
				collectJSONStringTokens(vb, toks)
			}
		}
		perRec[i] = toks
		for tok := range toks {
			docFreq[tok]++
		}
	}

	out := make([][]string, len(recs))
	for i, toks := range perRec {
		var unique []string
		for tok := range toks {
			if docFreq[tok] == 1 {
				unique = append(unique, tok)
			}
		}
		sort.Strings(unique)
		out[i] = unique
	}
	return out
}

func collectJSONStringTokens(data []byte, dst map[string]bool) {
	var root any
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return
	}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, mv := range x {
				walk(mv)
			}
		case []any:
			for _, av := range x {
				walk(av)
			}
		case string:
			s := strings.TrimSpace(x)
			if len(s) >= 2 {
				dst[s] = true
			}
		}
	}
	walk(root)
}

func matchSingleRecordToken(r journal.Record, uniqueTokens [][]string) int {
	if r.Type != journal.TypeGateway && r.Type != journal.TypeConfig {
		return -1
	}
	haystack := string(r.Request)
	if haystack == "" {
		haystack = r.Key
	}
	if haystack == "" {
		return -1
	}
	matched := -1
	for i, toks := range uniqueTokens {
		for _, tok := range toks {
			if strings.Contains(haystack, tok) {
				if matched != -1 && matched != i {
					return -1
				}
				matched = i
				break
			}
		}
	}
	return matched
}

// --- fault_absorption_equivalence transform ---

func buildFaultAbsorptionTransforms(j *journal.Journal, rule kconfig.InvariantRule) []metamorphicTransform {
	snap, env, steps, err := variantSource(j)
	if err != nil || len(steps) == 0 {
		return nil
	}

	base := make([]vstep, len(steps))
	for i, st := range steps {
		base[i] = vstep{input: st.input, reads: st.reads}
	}

	var out []metamorphicTransform
	variantID := 0
	for sIdx, st := range steps {
		gwNum := 0
		for rIdx, r := range st.reads {
			if r.Type != journal.TypeGateway {
				continue
			}
			gwNum++
			if r.Error != "" || isSQLSeedName(r.Gateway) || sameGatewayName(r.Gateway, kafkaCommitGateway) {
				continue
			}
			if !matchesGatewayFilter(r, rule.Gateways) {
				continue
			}

			var errMsg, variantKind, desc string
			if isOutboundMutatingHTTPRPCCall(r.Gateway, r.Request) {
				errMsg = schrodingerFaultErrors[0]
				variantKind = KindSchrodingerFault
				desc = fmt.Sprintf("%s on step seq %d (%s #%d): %s", schrodingerPreCommitTag, st.input.Seq, r.Gateway, gwNum, errMsg)
			} else {
				errMsg = transientFaultForGateway(r.Gateway)
				variantKind = KindGatewayFault
				desc = fmt.Sprintf("%s on step seq %d (%s #%d): %s", gatewayFaultMutationPrefix, st.input.Seq, r.Gateway, gwNum, errMsg)
			}

			// Replace the single target gateway read with [faulted, healthy] in-step
			// so an in-process retry inside the step receives the transient fault on
			// attempt 1 and the original recorded response on attempt 2, without
			// requiring a cross-step redelivery that would count as a step failure.
			faultedReads := make([]journal.Record, 0, len(st.reads)+1)
			for i := 0; i < rIdx; i++ {
				faultedReads = append(faultedReads, st.reads[i].Clone())
			}
			faultedRec := r.Clone()
			faultedRec.Response = nil
			faultedRec.Error = errMsg
			faultedReads = append(faultedReads, faultedRec, r.Clone())
			for i := rIdx + 1; i < len(st.reads); i++ {
				faultedReads = append(faultedReads, st.reads[i].Clone())
			}

			vSteps := make([]vstep, 0, len(base))
			for i := 0; i < sIdx; i++ {
				vSteps = append(vSteps, vstep{
					input: base[i].input.Clone(),
					reads: cloneRecordsSlice(base[i].reads),
				})
			}
			vSteps = append(vSteps, vstep{
				input:    st.input.Clone(),
				reads:    faultedReads,
				incident: true,
			})
			for i := sIdx + 1; i < len(base); i++ {
				vSteps = append(vSteps, vstep{
					input: base[i].input.Clone(),
					reads: cloneRecordsSlice(base[i].reads),
				})
			}

			variantID++
			vj := buildVariant(j.Header.Meta, snap, env, vSteps, journal.Variant{
				ID:       variantID,
				Kind:     variantKind,
				Mutation: desc,
			})
			out = append(out, metamorphicTransform{
				desc:        desc,
				targetSink:  r.Gateway,
				retryDomain: RetryDomainInProcess,
				journal:     vj,
			})
		}
	}
	return out
}

func matchesGatewayFilter(r journal.Record, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	drv := driverOf(r.Gateway)
	lowerGW := strings.ToLower(strings.TrimSpace(r.Gateway))
	normOp, hasOp := gatewayNormalizedOp(r.Gateway, r.Request)
	for _, pat := range filter {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if sameGatewayName(r.Gateway, p) || sinkMatchesTarget(r.Gateway, p) || sinkMatchesTarget(p, r.Gateway) {
			return true
		}
		lp := strings.ToLower(p)
		if drv != "" && lp == drv {
			return true
		}
		if strings.HasPrefix(lowerGW, lp) {
			return true
		}
		if hasOp && strings.EqualFold(normOp, p) {
			return true
		}
	}
	return false
}

// --- Equivalence comparison ---

func compareMetamorphicEquivalence(
	rule kconfig.InvariantRule,
	fxName, transformDesc string,
	baseRes, transRes *Result,
	transJ *journal.Journal,
) []MetamorphicViolation {
	var violations []MetamorphicViolation

	basePayloads := collectSinkPayloadMultisets(baseRes, rule.IgnoreFields)
	transPayloads := collectSinkPayloadMultisets(transRes, rule.IgnoreFields)

	targetSinks := rule.TargetSinks()
	var sinksToCheck []string
	if len(targetSinks) > 0 {
		sinksToCheck = append(sinksToCheck, targetSinks...)
	} else {
		union := map[string]bool{}
		for s := range basePayloads {
			union[s] = true
		}
		for s := range transPayloads {
			union[s] = true
		}
		for s := range union {
			if rule.CommitSink != "" && (sinkMatchesTarget(s, rule.CommitSink) || sinkMatchesTarget(rule.CommitSink, s)) {
				continue
			}
			sinksToCheck = append(sinksToCheck, s)
		}
		sort.Strings(sinksToCheck)
	}

	for _, sink := range sinksToCheck {
		var bm, tm map[string]int
		if len(targetSinks) > 0 {
			bm = mergedPayloadMultisetForTarget(basePayloads, sink)
			tm = mergedPayloadMultisetForTarget(transPayloads, sink)
		} else {
			bm = basePayloads[sink]
			tm = transPayloads[sink]
		}
		if !equalMultisets(bm, tm) {
			violations = append(violations, MetamorphicViolation{
				Rule:      rule.Name,
				Kind:      rule.Kind,
				Fixture:   fxName,
				Transform: transformDesc,
				Sink:      sink,
				Detail:    diffPayloadMultisets(sink, bm, tm),
				Journal:   transJ,
			})
		}
	}

	if commitSink := strings.TrimSpace(rule.CommitSink); commitSink != "" {
		fallbackTopic, _ := kconfig.KafkaTopicFromSource(rule.Source)
		baseOffsets := collectFinalCommittedOffsets(baseRes, commitSink, fallbackTopic)
		transOffsets := collectFinalCommittedOffsets(transRes, commitSink, fallbackTopic)
		if detail, mismatch := diffFinalCommittedOffsets(commitSink, baseOffsets, transOffsets); mismatch {
			violations = append(violations, MetamorphicViolation{
				Rule:      rule.Name,
				Kind:      rule.Kind,
				Fixture:   fxName,
				Transform: transformDesc,
				Sink:      commitSink,
				Detail:    detail,
				Journal:   transJ,
			})
		}
	}

	return violations
}

func mergedPayloadMultisetForTarget(multisets map[string]map[string]int, target string) map[string]int {
	if exact, ok := multisets[target]; ok && strings.Contains(target, ":") {
		return exact
	}
	var merged map[string]int
	for sink, counts := range multisets {
		if !sinkMatchesTarget(sink, target) {
			continue
		}
		if merged == nil {
			merged = map[string]int{}
		}
		for payload, n := range counts {
			merged[payload] += n
		}
	}
	return merged
}

func collectSinkPayloadMultisets(res *Result, ignoreFields []string) map[string]map[string]int {
	out := map[string]map[string]int{}
	if res == nil {
		return out
	}
	for _, sr := range res.Steps {
		for _, o := range sr.Outputs {
			canon := canonicalizeJSONIgnoring(o.Data, ignoreFields)
			m := out[o.Sink]
			if m == nil {
				m = map[string]int{}
				out[o.Sink] = m
			}
			m[canon]++
		}
	}
	return out
}

func equalMultisets(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if b[k] != va {
			return false
		}
	}
	return true
}

func diffPayloadMultisets(sink string, base, trans map[string]int) string {
	keys := map[string]bool{}
	var baseTotal, transTotal int
	for k, c := range base {
		keys[k] = true
		baseTotal += c
	}
	for k, c := range trans {
		keys[k] = true
		transTotal += c
	}
	sortedKeys := make([]string, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)

	var parts []string
	for _, k := range sortedKeys {
		bc := base[k]
		tc := trans[k]
		if bc == tc {
			continue
		}
		preview := k
		if len(preview) > 96 {
			preview = preview[:93] + "..."
		}
		parts = append(parts, fmt.Sprintf("%s (baseline=%d transformed=%d)", preview, bc, tc))
		if len(parts) >= 3 {
			break
		}
	}
	return fmt.Sprintf("sink %q payload multiset mismatch (baseline=%d emit(s), transformed=%d emit(s)): %s",
		sink, baseTotal, transTotal, strings.Join(parts, "; "))
}

func collectFinalCommittedOffsets(res *Result, commitSink, fallbackTopic string) map[offsetPartitionKey]int64 {
	out := map[offsetPartitionKey]int64{}
	if res == nil {
		return out
	}
	for _, sr := range res.Steps {
		for _, o := range sr.Outputs {
			if !sinkMatchesTarget(o.Sink, commitSink) && !sinkMatchesTarget(commitSink, o.Sink) {
				continue
			}
			c, ok := parseCommitOutput(o.Data, fallbackTopic)
			if !ok || !c.hasOffset {
				continue
			}
			pk := offsetPartitionKey{topic: c.Topic, partition: c.Partition}
			out[pk] = c.CommittedOffset
		}
	}
	return out
}

func diffFinalCommittedOffsets(commitSink string, base, trans map[offsetPartitionKey]int64) (string, bool) {
	keys := map[offsetPartitionKey]bool{}
	for k := range base {
		keys[k] = true
	}
	for k := range trans {
		keys[k] = true
	}
	if len(keys) == 0 {
		return "", false
	}
	sortedKeys := make([]offsetPartitionKey, 0, len(keys))
	for k := range keys {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Slice(sortedKeys, func(i, j int) bool {
		if sortedKeys[i].topic != sortedKeys[j].topic {
			return sortedKeys[i].topic < sortedKeys[j].topic
		}
		return sortedKeys[i].partition < sortedKeys[j].partition
	})

	var diffs []string
	for _, pk := range sortedKeys {
		bo, bok := base[pk]
		to, tok := trans[pk]
		if !bok || !tok || bo != to {
			bStr := "none"
			if bok {
				bStr = strconv.FormatInt(bo, 10)
			}
			tStr := "none"
			if tok {
				tStr = strconv.FormatInt(to, 10)
			}
			diffs = append(diffs, fmt.Sprintf("%s (baseline=%s transformed=%s)", pk.String(), bStr, tStr))
		}
	}
	if len(diffs) == 0 {
		return "", false
	}
	return fmt.Sprintf("commit_sink %q final committed offset mismatch: %s", commitSink, strings.Join(diffs, "; ")), true
}
