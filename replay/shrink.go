package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// ShrinkOptions configures deterministic ddmin shrinking in ShrinkWith.
type ShrinkOptions struct {
	// InvariantsPath optionally loads declarative invariants from YAML.
	InvariantsPath string
	// Invariants are inline declarative invariant rules evaluated alongside
	// InvariantsPath rules and handler-declared invariants.
	Invariants []kconfig.InvariantRule
	// ShrinkFields enables ddmin minimization of JSON payload fields and array
	// elements inside the remaining input steps.
	ShrinkFields bool
	// MaxEvaluations caps total replay evaluations (0 means unlimited).
	MaxEvaluations int
	// BaselineOutputs overrides baseline output counts for anti_lobotomy checks.
	BaselineOutputs map[string]int
	// TargetFailure overrides the failure string matched by failureMatches.
	// When empty, it is derived from the initial replay of j.
	TargetFailure string
	// Causality enables prefix causality analysis on the shrunk journal.
	Causality bool
	// CausalityOptions configures AnalyzeCausality when Causality is true.
	CausalityOptions CausalityOptions
}

// ShrinkResult summarizes a deterministic ddmin shrink run.
type ShrinkResult struct {
	Shrunk                *journal.Journal `json:"-"`
	Result                *Result          `json:"result"`
	Failure               string           `json:"failure"`
	OriginalSteps         int              `json:"original_steps"`
	ShrunkSteps           int              `json:"shrunk_steps"`
	OriginalRecords       int              `json:"original_records"`
	ShrunkRecords         int              `json:"shrunk_records"`
	Evaluations           int              `json:"evaluations"`
	MinimizedSteps        bool             `json:"minimized_steps"`
	MinimizedBatchRecords bool             `json:"minimized_batch_records,omitempty"`
	MinimizedFaults       bool             `json:"minimized_faults"`
	MinimizedClocks       bool             `json:"minimized_clocks"`
	MinimizedFields       bool             `json:"minimized_fields"`
	Causality             *CausalityResult `json:"causality,omitempty"`
}

type shrinkStep struct {
	v       vstep
	outputs []kavach.Output
}

func cloneShrinkSteps(in []shrinkStep) []shrinkStep {
	out := make([]shrinkStep, len(in))
	for i, s := range in {
		reads := make([]journal.Record, len(s.v.reads))
		for j, r := range s.v.reads {
			reads[j] = r.Clone()
		}
		out[i] = shrinkStep{
			v: vstep{
				input:    s.v.input.Clone(),
				reads:    reads,
				incident: s.v.incident,
			},
			outputs: s.outputs,
		}
	}
	return out
}

// ShrinkWith deterministically minimizes j using ddmin (delta debugging) while
// preserving the exact failure class via failureMatches. It minimizes steps,
// redundant gateway faults, redundant clock shifts, and optionally payload fields.
func ShrinkWith(j *journal.Journal, replayFn ReplayFunc, opts ShrinkOptions) (*ShrinkResult, error) {
	if j == nil {
		return nil, errors.New("kavach: ShrinkWith requires a non-nil journal")
	}
	if replayFn == nil {
		return nil, errors.New("kavach: ShrinkWith requires a non-nil replayFn")
	}
	declRules, err := resolveInvariantRules(opts.InvariantsPath, opts.Invariants)
	if err != nil {
		return nil, err
	}
	snap, env, origSteps, err := variantSource(j)
	if err != nil {
		return nil, err
	}
	if len(origSteps) == 0 {
		return nil, errors.New("kavach: cannot shrink journal with 0 steps")
	}

	initBaseline := opts.BaselineOutputs
	if initBaseline == nil && j.Header.Meta.Variant == nil {
		initBaseline = baselineForJournal(j)
	}

	evalCount := 1
	initRes, err := replayFn(j)
	if err != nil {
		return nil, fmt.Errorf("kavach: initial replay: %w", err)
	}
	if initRes == nil {
		return nil, errors.New("kavach: initial replay returned nil result")
	}
	applyDeclarativeInvariantsWithJournal(initRes, declRules, initBaseline, j)
	if initRes.Passed() {
		return nil, fmt.Errorf("kavach: journal does not fail on replay (%s)", initRes)
	}

	targetFailure := opts.TargetFailure
	if targetFailure == "" {
		targetFailure = failureOf(initRes)
	}
	initStatus := initRes.Status
	antiLobotomyTarget := isAntiLobotomyFailure(targetFailure, declRules)

	matches := func(res *Result) bool {
		if res == nil || res.Passed() {
			return false
		}
		if targetFailure != "" {
			return failureMatches(failureOf(res), targetFailure)
		}
		return res.Status == initStatus
	}

	origVariantKind := ""
	origVariantID := 1
	var origIncidentSeq uint64
	if j.Header.Meta.Variant != nil {
		origVariantKind = j.Header.Meta.Variant.Kind
		origVariantID = j.Header.Meta.Variant.ID
		if origVariantID == 0 {
			origVariantID = 1
		}
		origIncidentSeq = j.Header.Meta.Variant.Incident
	}

	current := make([]shrinkStep, len(origSteps))
	incidentAssigned := false
	for i, st := range origSteps {
		isIncident := st.marker != nil || (origIncidentSeq != 0 && st.input.Seq == origIncidentSeq)
		if isIncident {
			incidentAssigned = true
		}
		current[i] = shrinkStep{
			v: vstep{
				input:    st.input.Clone(),
				reads:    cloneRecordsSlice(st.reads),
				incident: isIncident,
			},
			outputs: st.outputs,
		}
	}
	if !incidentAssigned {
		current[len(current)-1].v.incident = true
	}

	// Collect healthy gateway responses observed anywhere in the original
	// journal so Phase 2 can test restoring faulted gateway calls.
	healthyGatewayResponses := collectHealthyGatewayResponses(origSteps)

	// Determine baseline outputs for a candidate step slice.
	baselineFor := func(cand []shrinkStep) map[string]int {
		if opts.BaselineOutputs != nil && (antiLobotomyTarget || len(cand) == len(origSteps)) {
			return opts.BaselineOutputs
		}
		var hasOutputs bool
		counts := map[string]int{}
		for _, s := range cand {
			if len(s.outputs) > 0 {
				hasOutputs = true
				for _, o := range s.outputs {
					counts[o.Sink]++
				}
			}
		}
		if hasOutputs {
			return counts
		}
		return nil
	}

	buildCandidateJournal := func(cand []shrinkStep, mutation string) *journal.Journal {
		vsteps := make([]vstep, len(cand))
		hasInc := false
		for i, s := range cand {
			vs := s.v
			if vs.incident {
				hasInc = true
			}
			vsteps[i] = vs
		}
		if !hasInc && len(vsteps) > 0 {
			vsteps[len(vsteps)-1].incident = true
		}
		kind := origVariantKind
		if kind == "" && hasAnyGatewayFault(vsteps) {
			kind = KindGatewayFault
		}
		info := journal.Variant{
			ID:       origVariantID,
			Mutation: mutation,
			Failure:  targetFailure,
			Kind:     kind,
		}
		return buildVariant(j.Header.Meta, snap, env, vsteps, info)
	}

	type cachedEval struct {
		matched bool
		res     *Result
		journal *journal.Journal
	}
	cache := map[[32]byte]cachedEval{}

	bestJ := j
	bestRes := initRes
	budgetExhausted := false

	testCand := func(cand []shrinkStep, mutation string) (bool, *journal.Journal, *Result, error) {
		if len(cand) == 0 {
			return false, nil, nil, nil
		}
		key := shrinkCandidateKey(cand)
		if cached, ok := cache[key]; ok {
			return cached.matched, cached.journal, cached.res, nil
		}
		if opts.MaxEvaluations > 0 && evalCount >= opts.MaxEvaluations {
			budgetExhausted = true
			return false, nil, nil, nil
		}
		cj := buildCandidateJournal(cand, mutation)
		evalCount++
		res, err := replayFn(cj)
		if err != nil {
			return false, nil, nil, err
		}
		if res == nil {
			return false, nil, nil, errors.New("kavach: replay returned nil result during shrinking")
		}
		applyDeclarativeInvariantsWithJournal(res, declRules, baselineFor(cand), cj)
		ok := matches(res)
		cache[key] = cachedEval{matched: ok, res: res, journal: cj}
		return ok, cj, res, nil
	}

	computeCausality := func(shrunkJ *journal.Journal, cur []shrinkStep) (*CausalityResult, error) {
		if !opts.Causality || shrunkJ == nil {
			return nil, nil
		}
		cOpts := opts.CausalityOptions
		if cOpts.InvariantsPath == "" && opts.InvariantsPath != "" {
			cOpts.InvariantsPath = opts.InvariantsPath
		}
		if len(cOpts.Invariants) == 0 && len(opts.Invariants) > 0 {
			cOpts.Invariants = append([]kconfig.InvariantRule(nil), opts.Invariants...)
		}
		causalReplayFn := replayFn
		if antiLobotomyTarget || opts.BaselineOutputs != nil {
			if base := baselineFor(cur); len(base) > 0 {
				causalReplayFn = func(cj *journal.Journal) (*Result, error) {
					r, err := replayFn(cj)
					if err != nil || r == nil {
						return r, err
					}
					applyDeclarativeInvariantsWithJournal(r, declRules, base, cj)
					return r, nil
				}
			}
		}
		return AnalyzeCausality(shrunkJ, causalReplayFn, cOpts)
	}

	// Ensure our baseline shrink representation reproduces on the replay function
	// (if the original journal was recorded with outputs/markers, verify our
	// stripped variant representation still triggers the same failure).
	if ok, cj, res, err := testCand(current, "shrunk"); err != nil {
		return nil, err
	} else if ok {
		bestJ = cj
		bestRes = res
	} else {
		// Cannot safely strip recorded outputs/markers without changing replay;
		// return original journal as minimal.
		causalRes, err := computeCausality(j, current)
		if err != nil {
			return nil, err
		}
		return &ShrinkResult{
			Shrunk:          j,
			Result:          initRes,
			Failure:         targetFailure,
			OriginalSteps:   len(origSteps),
			ShrunkSteps:     len(origSteps),
			OriginalRecords: len(j.Records),
			ShrunkRecords:   len(j.Records),
			Evaluations:     evalCount,
			Causality:       causalRes,
		}, nil
	}

	// Phase 1: Deterministic ddmin over steps.
	if len(current) > 1 && !budgetExhausted {
		n := 2
		for len(current) >= 2 && !budgetExhausted {
			if n > len(current) {
				n = len(current)
			}
			chunkSize := (len(current) + n - 1) / n
			reduced := false

			// 1a. Try keeping each single chunk.
			for i := 0; i < len(current) && !budgetExhausted; i += chunkSize {
				end := i + chunkSize
				if end > len(current) {
					end = len(current)
				}
				if end-i == len(current) {
					continue
				}
				sub := cloneShrinkSteps(current[i:end])
				ok, cj, res, err := testCand(sub, "shrunk")
				if err != nil {
					return nil, err
				}
				if ok {
					current = sub
					bestJ = cj
					bestRes = res
					n = 2
					reduced = true
					break
				}
			}
			if reduced || budgetExhausted {
				continue
			}

			// 1b. Try removing each single chunk (complement).
			for i := 0; i < len(current) && !budgetExhausted; i += chunkSize {
				end := i + chunkSize
				if end > len(current) {
					end = len(current)
				}
				comp := make([]shrinkStep, 0, len(current)-(end-i))
				comp = append(comp, cloneShrinkSteps(current[:i])...)
				comp = append(comp, cloneShrinkSteps(current[end:])...)
				if len(comp) == 0 {
					continue
				}
				ok, cj, res, err := testCand(comp, "shrunk")
				if err != nil {
					return nil, err
				}
				if ok {
					current = comp
					bestJ = cj
					bestRes = res
					if n > 2 {
						n--
					}
					reduced = true
					break
				}
			}
			if reduced || budgetExhausted {
				continue
			}

			if n >= len(current) {
				break
			}
			n *= 2
		}
	}

	// Trim any trailing steps strictly after the failing step if present.
	if len(current) > 1 && !budgetExhausted && bestRes.Seq != nil && len(bestRes.Steps) > 0 && len(bestRes.Steps) < len(current) {
		prefix := cloneShrinkSteps(current[:len(bestRes.Steps)])
		ok, cj, res, err := testCand(prefix, "shrunk")
		if err != nil {
			return nil, err
		}
		if ok {
			current = prefix
			bestJ = cj
			bestRes = res
		}
	}

	// Phase 1b: Minimize unrelated records inside kafka-batch:<topic> JSON
	// arrays using ddmin while updating Position to "<part>:<first>-<last>".
	minimizedBatchRecords := false
	if !budgetExhausted {
		for si := range current {
			if budgetExhausted {
				break
			}
			if !strings.HasPrefix(current[si].v.input.Source, kafkaBatchSourcePrefix) {
				continue
			}
			elems, ok := parseBatchRawElements(current[si].v.input.Data)
			if !ok || len(elems) <= 1 {
				continue
			}
			part := parseKafkaPartitionFromPos(current[si].v.input.Position, batchRecordsFromRaw(elems))
			_, changed, err := ddminSlice(elems, func(sub []batchRawElem) (bool, error) {
				if budgetExhausted || len(sub) == 0 {
					return false, nil
				}
				cand := cloneShrinkSteps(current)
				cand[si].v.input.Data = encodeBatchRawElements(sub)
				cand[si].v.input.Position = formatBatchRawPosition(part, sub)
				matched, cj, res, err := testCand(cand, "shrunk")
				if err != nil {
					return false, err
				}
				if matched {
					current = cand
					bestJ = cj
					bestRes = res
					return true, nil
				}
				return false, nil
			})
			if err != nil {
				return nil, err
			}
			if changed {
				minimizedBatchRecords = true
			}
		}
	}

	// Phase 2: Minimize redundant gateway faults (restore faulted gateway reads
	// where a known healthy response exists for the same (gateway, request)).
	minimizedFaults := false
	if !budgetExhausted && len(healthyGatewayResponses) > 0 {
		type faultSlot struct {
			stepIdx int
			readIdx int
			resp    []byte
		}
		var slots []faultSlot
		for si, s := range current {
			for ri, r := range s.v.reads {
				if r.Type == journal.TypeGateway && r.Error != "" {
					if resp, ok := healthyGatewayResponses[gatewayReqKey(r.Gateway, r.Request)]; ok {
						slots = append(slots, faultSlot{stepIdx: si, readIdx: ri, resp: resp})
					}
				}
			}
		}
		for _, sl := range slots {
			if budgetExhausted {
				break
			}
			cand := cloneShrinkSteps(current)
			cand[sl.stepIdx].v.reads[sl.readIdx].Error = ""
			cand[sl.stepIdx].v.reads[sl.readIdx].Response = append([]byte(nil), sl.resp...)
			ok, cj, res, err := testCand(cand, "shrunk")
			if err != nil {
				return nil, err
			}
			if ok {
				current = cand
				bestJ = cj
				bestRes = res
				minimizedFaults = true
			}
		}
	}

	// Phase 3: Minimize redundant clock shifts / skews.
	minimizedClocks := false
	if !budgetExhausted {
		firstClock, hasClock := firstClockNanos(current)
		if hasClock && hasDistinctClocks(current) {
			// 3a. Try flattening all clock reads to the initial clock value.
			flat := cloneShrinkSteps(current)
			for si := range flat {
				for ri := range flat[si].v.reads {
					if flat[si].v.reads[ri].Type == journal.TypeClock {
						flat[si].v.reads[ri].UnixNanos = firstClock
					}
				}
			}
			ok, cj, res, err := testCand(flat, "shrunk")
			if err != nil {
				return nil, err
			}
			if ok {
				current = flat
				bestJ = cj
				bestRes = res
				minimizedClocks = true
			} else {
				// 3b. Try normalizing intra-step clock skews and backward cross-step skews per step.
				var prevMax int64
				hasPrev := false
				for si := range current {
					if budgetExhausted {
						break
					}
					stepFirst := int64(0)
					stepHas := false
					stepHasMultiple := false
					for _, r := range current[si].v.reads {
						if r.Type == journal.TypeClock {
							if !stepHas {
								stepFirst = r.UnixNanos
								stepHas = true
							} else if r.UnixNanos != stepFirst {
								stepHasMultiple = true
							}
						}
					}
					if stepHasMultiple {
						cand := cloneShrinkSteps(current)
						for ri := range cand[si].v.reads {
							if cand[si].v.reads[ri].Type == journal.TypeClock {
								cand[si].v.reads[ri].UnixNanos = stepFirst
							}
						}
						ok, cj, res, err := testCand(cand, "shrunk")
						if err != nil {
							return nil, err
						}
						if ok {
							current = cand
							bestJ = cj
							bestRes = res
							minimizedClocks = true
						}
					}
					if hasPrev && stepHas && stepFirst < prevMax {
						cand := cloneShrinkSteps(current)
						for ri := range cand[si].v.reads {
							if cand[si].v.reads[ri].Type == journal.TypeClock {
								cand[si].v.reads[ri].UnixNanos = prevMax
							}
						}
						ok, cj, res, err := testCand(cand, "shrunk")
						if err != nil {
							return nil, err
						}
						if ok {
							current = cand
							bestJ = cj
							bestRes = res
							minimizedClocks = true
						}
					}
					for _, r := range current[si].v.reads {
						if r.Type == journal.TypeClock && (!hasPrev || r.UnixNanos > prevMax) {
							prevMax = r.UnixNanos
							hasPrev = true
						}
					}
				}
			}
		}
	}

	// Phase 4: Optional payload field minimization (ShrinkFields: true).
	minimizedFields := false
	if opts.ShrinkFields && !budgetExhausted {
		for si := range current {
			if budgetExhausted {
				break
			}
			if strings.HasPrefix(current[si].v.input.Source, kafkaBatchSourcePrefix) {
				var recs []kafkaBatchRecord
				if json.Unmarshal(current[si].v.input.Data, &recs) == nil && len(recs) > 0 {
					for ri := range recs {
						if budgetExhausted || recs[ri].ValueB64 == "" {
							continue
						}
						rawVal, err := base64.StdEncoding.DecodeString(recs[ri].ValueB64)
						if err != nil {
							continue
						}
						root, ok := parseJSONNode(rawVal)
						if !ok || root.kind != nodeObject || len(root.fields) == 0 {
							continue
						}
						shrunkNode, changed, err := shrinkJSONNode(root, func(candNode *jsonNode) (bool, error) {
							if budgetExhausted {
								return false, nil
							}
							cand := cloneShrinkSteps(current)
							candRecs := cloneKafkaBatchRecords(recs)
							candRecs[ri].ValueB64 = base64.StdEncoding.EncodeToString(candNode.encode())
							enc, mErr := json.Marshal(candRecs)
							if mErr != nil {
								return false, nil
							}
							cand[si].v.input.Data = enc
							matched, cj, res, err := testCand(cand, "shrunk")
							if err != nil {
								return false, err
							}
							if matched {
								current = cand
								recs = candRecs
								bestJ = cj
								bestRes = res
								return true, nil
							}
							return false, nil
						})
						if err != nil {
							return nil, err
						}
						if changed && shrunkNode != nil {
							minimizedFields = true
						}
					}
				}
				continue
			}
			root, ok := parseJSONNode(current[si].v.input.Data)
			if !ok || root.kind != nodeObject || len(root.fields) == 0 {
				continue
			}
			shrunkNode, changed, err := shrinkJSONNode(root, func(candNode *jsonNode) (bool, error) {
				if budgetExhausted {
					return false, nil
				}
				cand := cloneShrinkSteps(current)
				cand[si].v.input.Data = candNode.encode()
				matched, cj, res, err := testCand(cand, "shrunk")
				if err != nil {
					return false, err
				}
				if matched {
					current = cand
					bestJ = cj
					bestRes = res
					return true, nil
				}
				return false, nil
			})
			if err != nil {
				return nil, err
			}
			if changed && shrunkNode != nil {
				minimizedFields = true
			}
		}
	}

	// Align final incident marker and mutation label cleanly on bestJ.
	if len(current) > 0 {
		incIdx := len(current) - 1
		if bestRes != nil && bestRes.Seq != nil {
			for i := range bestRes.Steps {
				if bestRes.Steps[i].Seq == *bestRes.Seq && i < len(current) {
					incIdx = i
					break
				}
			}
		}
		for i := range current {
			current[i].v.incident = i == incIdx
		}
		mutationDesc := fmt.Sprintf("shrunk (%d→%d steps)", len(origSteps), len(current))
		if j.Header.Meta.Variant != nil && j.Header.Meta.Variant.Mutation != "" && !strings.HasPrefix(j.Header.Meta.Variant.Mutation, "shrunk") {
			mutationDesc = fmt.Sprintf("shrunk (%d→%d steps) from %s", len(origSteps), len(current), j.Header.Meta.Variant.Mutation)
		}
		bestJ = buildCandidateJournal(current, mutationDesc)
	}

	causalRes, err := computeCausality(bestJ, current)
	if err != nil {
		return nil, err
	}

	return &ShrinkResult{
		Shrunk:                bestJ,
		Result:                bestRes,
		Failure:               targetFailure,
		OriginalSteps:         len(origSteps),
		ShrunkSteps:           len(current),
		OriginalRecords:       len(j.Records),
		ShrunkRecords:         len(bestJ.Records),
		Evaluations:           evalCount,
		MinimizedSteps:        len(current) < len(origSteps),
		MinimizedBatchRecords: minimizedBatchRecords,
		MinimizedFaults:       minimizedFaults,
		MinimizedClocks:       minimizedClocks,
		MinimizedFields:       minimizedFields,
		Causality:             causalRes,
	}, nil
}

type batchRawElem struct {
	raw    json.RawMessage
	offset int64
	part   *int32
}

func parseBatchRawElements(data []byte) ([]batchRawElem, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return nil, false
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(trimmed, &raws); err != nil || len(raws) == 0 {
		return nil, false
	}
	elems := make([]batchRawElem, len(raws))
	for i, r := range raws {
		var meta struct {
			Offset    int64  `json:"offset"`
			Partition *int32 `json:"partition,omitempty"`
		}
		if err := json.Unmarshal(r, &meta); err != nil {
			return nil, false
		}
		elems[i] = batchRawElem{
			raw:    append(json.RawMessage(nil), bytes.TrimSpace(r)...),
			offset: meta.Offset,
			part:   meta.Partition,
		}
	}
	return elems, true
}

func batchRecordsFromRaw(elems []batchRawElem) []kafkaBatchRecord {
	out := make([]kafkaBatchRecord, len(elems))
	for i, e := range elems {
		out[i] = kafkaBatchRecord{Offset: e.offset, Partition: e.part}
	}
	return out
}

func encodeBatchRawElements(elems []batchRawElem) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, e := range elems {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(e.raw)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func formatBatchRawPosition(defaultPart int32, elems []batchRawElem) string {
	if len(elems) == 0 {
		return fmt.Sprintf("%d:0-0", defaultPart)
	}
	part := defaultPart
	if elems[0].part != nil {
		part = *elems[0].part
	}
	firstOff, lastOff := elems[0].offset, elems[0].offset
	for _, e := range elems[1:] {
		if e.offset < firstOff {
			firstOff = e.offset
		}
		if e.offset > lastOff {
			lastOff = e.offset
		}
	}
	return fmt.Sprintf("%d:%d-%d", part, firstOff, lastOff)
}

// shrinkJSONNode runs ddmin over object fields and array elements of n.
func shrinkJSONNode(n *jsonNode, tryNode func(*jsonNode) (bool, error)) (*jsonNode, bool, error) {
	if n == nil {
		return nil, false, nil
	}
	changed := false
	switch n.kind {
	case nodeObject:
		fields := append([]jsonField(nil), n.fields...)
		if len(fields) > 0 {
			// Try empty object {} first if possible.
			empty := &jsonNode{kind: nodeObject}
			if ok, err := tryNode(empty); err != nil {
				return nil, false, err
			} else if ok {
				return empty, true, nil
			}
		}
		if len(fields) > 1 {
			ddminFields, ddChanged, err := ddminSlice(fields, func(sub []jsonField) (bool, error) {
				if len(sub) == 0 {
					return false, nil
				}
				return tryNode(&jsonNode{kind: nodeObject, fields: sub})
			})
			if err != nil {
				return nil, false, err
			}
			if ddChanged {
				fields = ddminFields
				changed = true
			}
		}
		// Recursively shrink nested objects/arrays inside remaining fields.
		for i := range fields {
			if fields[i].val.kind == nodeObject || fields[i].val.kind == nodeArray {
				subShrunk, subChanged, err := shrinkJSONNode(fields[i].val, func(subVal *jsonNode) (bool, error) {
					next := append([]jsonField(nil), fields...)
					next[i] = jsonField{key: fields[i].key, val: subVal}
					return tryNode(&jsonNode{kind: nodeObject, fields: next})
				})
				if err != nil {
					return nil, false, err
				}
				if subChanged {
					fields[i].val = subShrunk
					changed = true
				}
			}
		}
		return &jsonNode{kind: nodeObject, fields: fields}, changed, nil

	case nodeArray:
		elems := append([]*jsonNode(nil), n.elems...)
		if len(elems) > 0 {
			empty := &jsonNode{kind: nodeArray}
			if ok, err := tryNode(empty); err != nil {
				return nil, false, err
			} else if ok {
				return empty, true, nil
			}
		}
		if len(elems) > 1 {
			ddminElems, ddChanged, err := ddminSlice(elems, func(sub []*jsonNode) (bool, error) {
				if len(sub) == 0 {
					return false, nil
				}
				return tryNode(&jsonNode{kind: nodeArray, elems: sub})
			})
			if err != nil {
				return nil, false, err
			}
			if ddChanged {
				elems = ddminElems
				changed = true
			}
		}
		for i := range elems {
			if elems[i].kind == nodeObject || elems[i].kind == nodeArray {
				subShrunk, subChanged, err := shrinkJSONNode(elems[i], func(subVal *jsonNode) (bool, error) {
					next := append([]*jsonNode(nil), elems...)
					next[i] = subVal
					return tryNode(&jsonNode{kind: nodeArray, elems: next})
				})
				if err != nil {
					return nil, false, err
				}
				if subChanged {
					elems[i] = subShrunk
					changed = true
				}
			}
		}
		return &jsonNode{kind: nodeArray, elems: elems}, changed, nil
	}
	return n, false, nil
}

func ddminSlice[T any](items []T, test func([]T) (bool, error)) ([]T, bool, error) {
	current := append([]T(nil), items...)
	origLen := len(current)
	if origLen <= 1 {
		return current, false, nil
	}
	n := 2
	for len(current) >= 2 {
		if n > len(current) {
			n = len(current)
		}
		chunkSize := (len(current) + n - 1) / n
		reduced := false

		for i := 0; i < len(current); i += chunkSize {
			end := i + chunkSize
			if end > len(current) {
				end = len(current)
			}
			if end-i == len(current) {
				continue
			}
			sub := append([]T(nil), current[i:end]...)
			ok, err := test(sub)
			if err != nil {
				return current, len(current) < origLen, err
			}
			if ok {
				current = sub
				n = 2
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		for i := 0; i < len(current); i += chunkSize {
			end := i + chunkSize
			if end > len(current) {
				end = len(current)
			}
			comp := make([]T, 0, len(current)-(end-i))
			comp = append(comp, current[:i]...)
			comp = append(comp, current[end:]...)
			if len(comp) == 0 {
				continue
			}
			ok, err := test(comp)
			if err != nil {
				return current, len(current) < origLen, err
			}
			if ok {
				current = comp
				if n > 2 {
					n--
				}
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		if n >= len(current) {
			break
		}
		n *= 2
	}
	return current, len(current) < origLen, nil
}

func cloneRecordsSlice(in []journal.Record) []journal.Record {
	out := make([]journal.Record, len(in))
	for i, r := range in {
		out[i] = r.Clone()
	}
	return out
}

func hasAnyGatewayFault(steps []vstep) bool {
	for _, s := range steps {
		for _, r := range s.reads {
			if r.Type == journal.TypeGateway && r.Error != "" {
				return true
			}
		}
	}
	return false
}

func gatewayReqKey(gateway string, req []byte) string {
	return gateway + "\x00" + string(req)
}

func collectHealthyGatewayResponses(steps []*step) map[string][]byte {
	out := map[string][]byte{}
	for _, s := range steps {
		for _, r := range s.reads {
			if r.Type == journal.TypeGateway && r.Error == "" {
				k := gatewayReqKey(r.Gateway, r.Request)
				if _, exists := out[k]; !exists {
					out[k] = append([]byte(nil), r.Response...)
				}
			}
		}
	}
	return out
}

func firstClockNanos(steps []shrinkStep) (int64, bool) {
	for _, s := range steps {
		for _, r := range s.v.reads {
			if r.Type == journal.TypeClock {
				return r.UnixNanos, true
			}
		}
	}
	return 0, false
}

func hasDistinctClocks(steps []shrinkStep) bool {
	var first int64
	seen := false
	for _, s := range steps {
		for _, r := range s.v.reads {
			if r.Type == journal.TypeClock {
				if !seen {
					first = r.UnixNanos
					seen = true
				} else if r.UnixNanos != first {
					return true
				}
			}
		}
	}
	return false
}

func isAntiLobotomyFailure(targetFailure string, rules []kconfig.InvariantRule) bool {
	name, ok := strings.CutPrefix(targetFailure, "invariant: ")
	if !ok {
		return false
	}
	for _, r := range rules {
		if r.Name == name && r.Kind == kconfig.KindAntiLobotomy {
			return true
		}
	}
	return false
}

func shrinkCandidateKey(cand []shrinkStep) [32]byte {
	h := sha256.New()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(cand)))
	h.Write(buf[:])
	for _, s := range cand {
		h.Write([]byte(s.v.input.Source))
		h.Write([]byte{0})
		h.Write([]byte(s.v.input.Position))
		h.Write([]byte{0})
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s.v.input.Data)))
		h.Write(buf[:])
		h.Write(s.v.input.Data)
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s.v.reads)))
		h.Write(buf[:])
		for _, r := range s.v.reads {
			h.Write([]byte{byte(r.Type)})
			binary.LittleEndian.PutUint64(buf[:], uint64(r.UnixNanos))
			h.Write(buf[:])
			h.Write([]byte(r.Gateway))
			h.Write([]byte{0})
			h.Write([]byte(r.Error))
			h.Write([]byte{0})
			binary.LittleEndian.PutUint64(buf[:], uint64(len(r.Request)))
			h.Write(buf[:])
			h.Write(r.Request)
			binary.LittleEndian.PutUint64(buf[:], uint64(len(r.Response)))
			h.Write(buf[:])
			h.Write(r.Response)
			h.Write(r.Data)
			h.Write([]byte(r.Key))
			h.Write(r.Value)
		}
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}
