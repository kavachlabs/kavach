package core

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// ExtractedFinding mirrors a static finding (e.g. from onboard.ScanRulesFS)
// so kmap stays decoupled from internal/onboard.
type ExtractedFinding struct {
	Kind          string `json:"kind"`
	RuleID        string `json:"rule_id,omitempty"`
	File          string `json:"file"`
	Line          int    `json:"line"`
	Confidence    string `json:"confidence"`
	Summary       string `json:"summary"`
	Quote         string `json:"quote"`
	SuggestedRule string `json:"suggested_rule"`
}

// ExtractedDriver mirrors a detected dependency driver (e.g. from onboard.DetectRepoFS)
// so kmap stays decoupled from internal/onboard.
type ExtractedDriver struct {
	Name     string `json:"name"`
	Language string `json:"language"`
	Category string `json:"category"`
	Adapter  string `json:"adapter"`
}

type synthesizedInvariant struct {
	id              string
	title           string
	plain           string
	detail          string
	invariantName   string
	proofState      string // "verified" | "implied" | "enforced"
	category        string // "schema" | "state" | "conservation" | "transport" | "clock"
	ruleKind        string
	faultHypothesis string
	yamlRule        string
	defaultSelected bool
	confidence      string
	explicit        bool // came from .kavach/invariants.yaml or opts.Invariants
	hasGuard        bool
	ruleID          string
	codeRefs        []string
	files           []string
	sinkTargets     []string
	handlerHints    []string
	preferGateway   bool
	edgeKind        string // "checks" | "exposed"
	testEvidence    []string
}

var (
	reSchemaCheckCol   = regexp.MustCompile(`(?i)\bCHECK\s*\(\s*([a-zA-Z_][a-zA-Z0-9_.]*)`)
	reSchemaUniqueCols = regexp.MustCompile(`(?i)\bUNIQUE(?:\s+INDEX)?[^(]*\(([^)]+)\)`)
	reSchemaTableOn    = regexp.MustCompile(`(?i)\bON\s+([a-zA-Z_][a-zA-Z0-9_.]*)\s*\(([^)]+)\)`)
	reSchemaFKRef      = regexp.MustCompile(`(?i)\bREFERENCES\s+([a-zA-Z_][a-zA-Z0-9_.]*)`)
	reSchemaStructFld  = regexp.MustCompile(`\bon\s+([A-Za-z_][A-Za-z0-9_]*\.[A-Za-z_][A-Za-z0-9_]*)`)
	reStateTypeOrField = regexp.MustCompile(`(?:\btype|\bfor|\bon|\bfield|\btable)\s+([A-Za-z_][A-Za-z0-9_.]*)`)
	reAsyncEmitSummary = regexp.MustCompile(`async emit \(([^)]+)\) precedes fallible call \(([^)]+)\) in ([A-Za-z0-9_.]+)`)
	reParenSingle      = regexp.MustCompile(`\(([^)]+)\)`)
)

// extractVisualInvariants synthesizes deduplicated, ranked Column-5 invariant
// cards from static 5-source findings (schema, state, writes, transport, clock)
// and explicit declarative invariants. Docs and tests are hard-excluded as
// standalone invariants; test findings attach only as corroborating evidence.
func extractVisualInvariants(sd *autoScanData, opts AutoOptions) ([]synthesizedInvariant, int) {
	byKey := map[string]*synthesizedInvariant{}
	order := []string{}
	addOrMerge := func(key string, cand synthesizedInvariant) {
		if existing, ok := byKey[key]; ok {
			mergeSynthesizedInvariant(existing, cand)
			return
		}
		cp := cand
		byKey[key] = &cp
		order = append(order, key)
	}

	// 1. Explicit declarative invariants (.kavach/invariants.yaml / opts.Invariants) always retain their exact inv_<name> IDs.
	for _, inv := range sd.invariants {
		if strings.TrimSpace(inv.Name) == "" {
			continue
		}
		id := makeAutoID("inv", inv.Name)
		plain := fmt.Sprintf("Declarative %s rule", inv.Kind)
		var sinks []string
		if inv.Sink != "" {
			plain += " on " + inv.Sink
			sinks = append(sinks, inv.Sink)
		} else if len(inv.Sinks) > 0 {
			plain += " on " + strings.Join(inv.Sinks, ", ")
			sinks = append(sinks, inv.Sinks...)
		}
		if inv.Key != "" {
			plain += " (key " + inv.Key + ")"
		}
		cat := categoryFromRuleKind(inv.Kind)
		proof := inv.ProofState
		if proof == "" {
			proof = "enforced"
		}
		edgeKind := "checks"
		if proof == "implied" {
			edgeKind = "exposed"
		}
		addOrMerge("explicit:"+id, synthesizedInvariant{
			id:              id,
			title:           inv.Name,
			plain:           plain,
			invariantName:   inv.Name,
			proofState:      proof,
			category:        cat,
			ruleKind:        inv.Kind,
			yamlRule:        formatExplicitYAMLRule(inv),
			defaultSelected: true,
			confidence:      "high",
			explicit:        true,
			codeRefs:        []string{".kavach/invariants.yaml"},
			sinkTargets:     sinks,
			edgeKind:        edgeKind,
		})
	}

	// Collect test findings separately for corroboration only.
	var testFindings []ExtractedFinding
	for _, f := range opts.Findings {
		if f.Kind == "tests" {
			testFindings = append(testFindings, f)
		}
	}

	// 2. Five-source static invariant extraction (hard-excluding docs, tests, api, and test-helper paths).
	for _, f := range opts.Findings {
		if isTestHelperPath(f.File) {
			continue
		}
		switch f.Kind {
		case "docs", "tests", "api", "":
			continue
		case "schema":
			cand := synthesizeSchemaInvariant(f)
			key := "schema:" + cand.ruleKind + ":" + strings.ToLower(cand.title)
			addOrMerge(key, cand)
		case "state":
			cand, key := synthesizeStateInvariant(f)
			addOrMerge(key, cand)
		case "writes":
			cand, key := synthesizeWriteInvariant(f)
			addOrMerge(key, cand)
		case "transport":
			cand, key := synthesizeTransportInvariant(f, sd)
			addOrMerge(key, cand)
		case "clock":
			cand, key := synthesizeClockInvariant(f)
			addOrMerge(key, cand)
		}
	}

	// Attach corroborating test evidence to enforced schema/state/conservation invariants.
	for _, key := range order {
		inv := byKey[key]
		if inv.explicit || inv.proofState != "enforced" {
			continue
		}
		attachCorroboratingTests(inv, testFindings)
	}

	all := make([]synthesizedInvariant, 0, len(order))
	for _, key := range order {
		inv := *byKey[key]
		inv.codeRefs = limitStrings(dedupStrings(inv.codeRefs), 5)
		inv.files = dedupStrings(inv.files)
		inv.sinkTargets = dedupStrings(inv.sinkTargets)
		inv.handlerHints = dedupStrings(inv.handlerHints)
		all = append(all, inv)
	}

	// Rank invariants: explicit > verified > implied transport/clock > enforced schema/state > enforced conservation > implied state.
	sort.SliceStable(all, func(i, j int) bool {
		ri, rj := invariantRankScore(all[i]), invariantRankScore(all[j])
		if ri != rj {
			return ri > rj
		}
		ci, cj := confidenceWeight(all[i].confidence), confidenceWeight(all[j].confidence)
		if ci != cj {
			return ci > cj
		}
		if len(all[i].codeRefs) != len(all[j].codeRefs) {
			return len(all[i].codeRefs) > len(all[j].codeRefs)
		}
		return all[i].title < all[j].title
	})

	// Ensure unique IDs across synthesized invariants.
	usedIDs := map[string]bool{}
	for i := range all {
		id := all[i].id
		if id == "" {
			id = makeAutoID("inv", all[i].title)
		}
		if usedIDs[id] {
			n := 2
			for usedIDs[fmt.Sprintf("%s_%d", id, n)] {
				n++
			}
			id = fmt.Sprintf("%s_%d", id, n)
		}
		usedIDs[id] = true
		all[i].id = id
		if all[i].invariantName == "" {
			all[i].invariantName = cleanAutoSnake(all[i].title)
		}
	}

	total := len(all)
	maxInv := opts.MaxInvariants
	if maxInv <= 0 {
		maxInv = 12
	}
	all = selectDiverseTopInvariants(all, maxInv)

	// Pre-check high-signal invariants in the interactive contract builder.
	prechecked := 0
	for i := range all {
		if all[i].explicit {
			all[i].defaultSelected = true
			continue
		}
		if prechecked < 5 && (all[i].proofState == "verified" || (all[i].proofState == "implied" && (all[i].category == "transport" || all[i].category == "clock")) || all[i].confidence == "high") {
			all[i].defaultSelected = true
			prechecked++
		}
	}

	return all, total
}

// selectDiverseTopInvariants picks up to maxInv invariants from a ranked list
// while preventing any single noisy category (especially generic clock findings)
// from crowding out transport, schema, state, and conservation invariants.
func selectDiverseTopInvariants(ranked []synthesizedInvariant, maxInv int) []synthesizedInvariant {
	if len(ranked) <= maxInv {
		return ranked
	}
	const maxClockOnCanvas = 2
	const initialCatCap = 4

	selected := make([]synthesizedInvariant, 0, maxInv)
	used := make([]bool, len(ranked))
	catCounts := map[string]int{}

	// Pass 1: always take explicit & verified invariants, then take up to initialCatCap
	// per category (and at most maxClockOnCanvas for clock).
	for i, inv := range ranked {
		if len(selected) >= maxInv {
			break
		}
		if inv.explicit || inv.proofState == "verified" {
			selected = append(selected, inv)
			used[i] = true
			catCounts[inv.category]++
			continue
		}
		capForCat := initialCatCap
		if inv.category == "clock" {
			capForCat = maxClockOnCanvas
		}
		if catCounts[inv.category] < capForCat {
			selected = append(selected, inv)
			used[i] = true
			catCounts[inv.category]++
		}
	}

	// Pass 2: fill remaining slots with non-clock invariants by rank.
	for i, inv := range ranked {
		if len(selected) >= maxInv {
			break
		}
		if used[i] || inv.category == "clock" {
			continue
		}
		selected = append(selected, inv)
		used[i] = true
	}

	// Pass 3: if zero non-clock invariants exist, fill up to maxInv with remaining clock invariants;
	// otherwise keep clock capped at maxClockOnCanvas so noisy TTL checks don't flood the canvas.
	hasNonClock := false
	for _, inv := range ranked {
		if inv.category != "clock" {
			hasNonClock = true
			break
		}
	}
	if !hasNonClock {
		for i, inv := range ranked {
			if len(selected) >= maxInv {
				break
			}
			if used[i] {
				continue
			}
			selected = append(selected, inv)
			used[i] = true
		}
	}

	// Preserve overall rank ordering among the chosen cards.
	sort.SliceStable(selected, func(i, j int) bool {
		ri, rj := invariantRankScore(selected[i]), invariantRankScore(selected[j])
		if ri != rj {
			return ri > rj
		}
		ci, cj := confidenceWeight(selected[i].confidence), confidenceWeight(selected[j].confidence)
		if ci != cj {
			return ci > cj
		}
		return selected[i].title < selected[j].title
	})
	return selected
}

func mergeSynthesizedInvariant(dst *synthesizedInvariant, src synthesizedInvariant) {
	dst.codeRefs = append(dst.codeRefs, src.codeRefs...)
	dst.files = append(dst.files, src.files...)
	dst.sinkTargets = append(dst.sinkTargets, src.sinkTargets...)
	dst.handlerHints = append(dst.handlerHints, src.handlerHints...)
	if src.hasGuard {
		dst.hasGuard = true
		if dst.proofState == "implied" && dst.category == "state" {
			dst.proofState = "enforced"
			dst.edgeKind = "checks"
			dst.faultHypothesis = ""
		}
	}
	if confidenceWeight(src.confidence) > confidenceWeight(dst.confidence) {
		dst.confidence = src.confidence
	}
	if dst.faultHypothesis == "" && src.faultHypothesis != "" {
		dst.faultHypothesis = src.faultHypothesis
	}
	if src.proofState == "verified" {
		dst.proofState = "verified"
		dst.edgeKind = "checks"
	} else if src.proofState == "implied" && dst.proofState != "verified" && !dst.hasGuard {
		dst.proofState = "implied"
		dst.edgeKind = "exposed"
	}
	if dst.detail == "" && src.detail != "" {
		dst.detail = src.detail
	}
}

func synthesizeSchemaInvariant(f ExtractedFinding) synthesizedInvariant {
	lower := strings.ToLower(f.Summary + " " + f.Quote)
	target := extractSchemaTarget(f.Summary, f.Quote, f.File)
	ref := formatFindingRef(f)

	var ruleKind, title, plain, yamlRule string
	switch {
	case strings.Contains(lower, "check") || strings.Contains(lower, "gte=0") || strings.Contains(lower, "gt=0") || strings.Contains(lower, "min=") || strings.Contains(lower, ">= 0"):
		ruleKind = "non_negative"
		title = fmt.Sprintf("non_negative(%s)", target)
		plain = fmt.Sprintf("Schema/validation bound enforced on %s", target)
		colField := lastDotSegment(target)
		name := cleanAutoSnake("non_negative_" + target)
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: non_negative\n    field: $.%s", name, colField)
	case strings.Contains(lower, "unique") || strings.Contains(lower, "exclude"):
		ruleKind = "idempotency_key"
		title = fmt.Sprintf("idempotency_key(%s)", target)
		plain = fmt.Sprintf("Uniqueness constraint enforced on %s", target)
		colField := lastDotSegment(target)
		name := cleanAutoSnake("idempotency_" + target)
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: at_most_once_emit\n    sink: pg:exec\n    key: $.%s\n    on_error_emit_count: 0", name, colField)
	default:
		ruleKind = "referential_integrity"
		title = fmt.Sprintf("referential_integrity(%s)", target)
		plain = fmt.Sprintf("Foreign key / referential constraint enforced on %s", target)
		colField := lastDotSegment(target)
		name := cleanAutoSnake("ref_integrity_" + target)
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: conservation\n    field: $.%s", name, colField)
	}

	return synthesizedInvariant{
		id:            makeAutoID("inv", title),
		title:         title,
		plain:         plain,
		detail:        strings.TrimSpace(f.Summary),
		invariantName: cleanAutoSnake(title),
		proofState:    "enforced",
		category:      "schema",
		ruleKind:      ruleKind,
		yamlRule:      yamlRule,
		confidence:    orConfidence(f.Confidence, "high"),
		codeRefs:      nonEmptySlice(ref),
		files:         nonEmptySlice(f.File),
		preferGateway: true,
		edgeKind:      "checks",
	}
}

func synthesizeStateInvariant(f ExtractedFinding) (synthesizedInvariant, string) {
	entity := extractStateEntity(f.Summary, f.Quote, f.File)
	entitySlug := cleanAutoSnake(entity)
	if !strings.HasSuffix(entitySlug, "status") && !strings.HasSuffix(entitySlug, "state") {
		entitySlug += "_status"
	}
	title := fmt.Sprintf("state_machine(%s)", entitySlug)
	lower := strings.ToLower(f.Summary + " " + f.Quote)
	hasGuard := strings.Contains(lower, "switch") || strings.Contains(lower, "transition") || strings.Contains(lower, "match ") || strings.Contains(lower, "guard")
	proof := "implied"
	edgeKind := "exposed"
	faultHyp := fmt.Sprintf("Replay out-of-order or duplicate transition into %s without transition guard", entitySlug)
	plain := fmt.Sprintf("State enum/field %s extracted (transition guard unverified)", entitySlug)
	if hasGuard {
		proof = "enforced"
		edgeKind = "checks"
		faultHyp = ""
		plain = fmt.Sprintf("State machine transitions guarded for %s", entitySlug)
	}
	ref := formatFindingRef(f)
	name := cleanAutoSnake("state_machine_" + entitySlug)
	yamlRule := fmt.Sprintf("  - name: %s\n    kind: value_keep\n    field: $.status", name)

	key := "state:" + entitySlug
	return synthesizedInvariant{
		id:              makeAutoID("inv", title),
		title:           title,
		plain:           plain,
		detail:          strings.TrimSpace(f.Summary),
		invariantName:   name,
		proofState:      proof,
		category:        "state",
		ruleKind:        "state_machine",
		faultHypothesis: faultHyp,
		yamlRule:        yamlRule,
		confidence:      orConfidence(f.Confidence, "high"),
		hasGuard:        hasGuard,
		codeRefs:        nonEmptySlice(ref),
		files:           nonEmptySlice(f.File),
		preferGateway:   false,
		edgeKind:        edgeKind,
	}, key
}

func synthesizeWriteInvariant(f ExtractedFinding) (synthesizedInvariant, string) {
	lower := strings.ToLower(f.Summary + " " + f.Quote)
	ref := formatFindingRef(f)
	base := cleanFileStem(f.File)

	var ruleKind, title, plain, yamlRule string
	var sinkTargets []string
	switch {
	case strings.Contains(lower, "balance") || strings.Contains(lower, "insufficient") || strings.Contains(lower, "amount") || strings.Contains(lower, "conserv") || strings.Contains(lower, "rollback"):
		ruleKind = "conservation"
		target := base
		if m := reParenSingle.FindStringSubmatch(f.Summary); len(m) == 2 {
			target = cleanAutoSnake(m[1])
		}
		title = fmt.Sprintf("conservation(%s)", target)
		plain = fmt.Sprintf("Balance/amount domain guard enforced in %s", f.File)
		name := cleanAutoSnake("conservation_" + target)
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: conservation\n    field: $.amount", name)
	case strings.Contains(lower, "409") || strings.Contains(lower, "422") || strings.Contains(lower, "conflict") || strings.Contains(lower, "rejection"):
		ruleKind = "domain_guard"
		title = fmt.Sprintf("domain_guard(%s_conflict)", base)
		plain = fmt.Sprintf("Conflict/validation rejection guard enforced in %s", f.File)
		sinkTargets = []string{"http:response"}
		name := cleanAutoSnake("guard_" + base + "_conflict")
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: anti_lobotomy\n    sink: http:response\n    min_ratio_vs_baseline: 1.0", name)
	case strings.Contains(lower, "idempoten") || strings.Contains(lower, "setnx") || strings.Contains(lower, "lock"):
		ruleKind = "domain_guard"
		title = fmt.Sprintf("domain_guard(%s_idempotency)", base)
		plain = fmt.Sprintf("Idempotency / conditional lock guard enforced in %s", f.File)
		name := cleanAutoSnake("guard_" + base + "_idempotency")
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: at_most_once_emit\n    sink: pg:exec\n    key: $.idempotency_key\n    on_error_emit_count: 0", name)
	default:
		ruleKind = "domain_guard"
		title = fmt.Sprintf("domain_guard(%s)", base)
		plain = strings.TrimSpace(f.Summary)
		name := cleanAutoSnake("domain_guard_" + base)
		yamlRule = fmt.Sprintf("  - name: %s\n    kind: anti_lobotomy\n    sink: pg:exec\n    min_ratio_vs_baseline: 1.0", name)
	}

	return synthesizedInvariant{
		id:            makeAutoID("inv", title),
		title:         title,
		plain:         plain,
		detail:        strings.TrimSpace(f.Summary),
		invariantName: cleanAutoSnake(title),
		proofState:    "enforced",
		category:      "conservation",
		ruleKind:      ruleKind,
		yamlRule:      yamlRule,
		confidence:    orConfidence(f.Confidence, "medium"),
		codeRefs:      nonEmptySlice(ref),
		files:         nonEmptySlice(f.File),
		sinkTargets:   sinkTargets,
		edgeKind:      "checks",
	}, "writes:" + title
}

func synthesizeTransportInvariant(f ExtractedFinding, sd *autoScanData) (synthesizedInvariant, string) {
	lower := strings.ToLower(f.RuleID + " " + f.Summary)
	ref := formatFindingRef(f)
	base := cleanFileStem(f.File)

	if f.RuleID == "commit_without_cursor_rewind" || strings.Contains(lower, "commit_without_cursor_rewind") || strings.Contains(lower, "cursor rewind") {
		target := base
		if m := reParenSingle.FindStringSubmatch(f.Summary); len(m) == 2 && !strings.Contains(m[1], "not ") {
			target = cleanAutoSnake(m[1])
		}
		if target == "" {
			target = "consumer"
		}
		title := fmt.Sprintf("offset_safety(%s)", target)
		src := firstTransportConsumeSource(sd)
		name := cleanAutoSnake("offset_safety_" + target)
		yamlRule := fmt.Sprintf("  - name: %s\n    kind: offset_safety\n    source: %s\n    retry_containment: rewind_or_pause", name, src)
		return synthesizedInvariant{
			id:              makeAutoID("inv", title),
			title:           title,
			plain:           fmt.Sprintf("Consumer commits offset without cursor rewind / pause loop (%s)", f.File),
			detail:          strings.TrimSpace(f.Summary),
			invariantName:   name,
			proofState:      "implied",
			category:        "transport",
			ruleKind:        "offset_safety",
			faultHypothesis: fmt.Sprintf("Fail mid-batch record in %s and trigger rebalance; offset commit skips failed message without Seek/Pause.", base),
			yamlRule:        yamlRule,
			confidence:      orConfidence(f.Confidence, "high"),
			codeRefs:        nonEmptySlice(ref),
			files:           nonEmptySlice(f.File),
			preferGateway:   true,
			edgeKind:        "exposed",
		}, "transport:offset_safety:" + base
	}

	// async_emit_before_fallible_call -> at_most_once_emit(<sink>) or causal_order(<sink>, <store>)
	emitTarget := defaultTransportEmitTarget(sd)
	fallibleTarget := "downstream store"
	fnHint := ""
	if m := reAsyncEmitSummary.FindStringSubmatch(f.Summary); len(m) == 4 {
		emitTarget = strings.TrimSpace(m[1])
		fallibleTarget = strings.TrimSpace(m[2])
		fnHint = strings.TrimSpace(m[3])
	}
	sinkName := matchSinkNameForTarget(sd, emitTarget)
	label := sinkName
	if label == "" {
		label = emitTarget
	}
	ruleKind := "at_most_once_emit"
	title := fmt.Sprintf("at_most_once_emit(%s)", label)
	if strings.Contains(lower, "causal_order") {
		ruleKind = "causal_order"
		title = fmt.Sprintf("causal_order(%s, %s)", label, cleanAutoSnake(fallibleTarget))
	}
	name := cleanAutoSnake(ruleKind + "_" + label)
	yamlRule := fmt.Sprintf("  - name: %s\n    kind: at_most_once_emit\n    sink: %s\n    key: $.transaction_id\n    on_error_emit_count: 0", name, label)
	var sinks []string
	if sinkName != "" {
		sinks = []string{sinkName}
	}

	return synthesizedInvariant{
		id:              makeAutoID("inv", title),
		title:           title,
		plain:           fmt.Sprintf("Async emit (%s) precedes fallible call (%s); unverified under redelivery", label, fallibleTarget),
		detail:          strings.TrimSpace(f.Summary),
		invariantName:   name,
		proofState:      "implied",
		category:        "transport",
		ruleKind:        ruleKind,
		faultHypothesis: fmt.Sprintf("Inject %s failure after %s emit (%s) and redeliver input", fallibleTarget, label, ref),
		yamlRule:        yamlRule,
		confidence:      orConfidence(f.Confidence, "medium"),
		codeRefs:        nonEmptySlice(ref),
		files:           nonEmptySlice(f.File),
		sinkTargets:     sinks,
		handlerHints:    nonEmptySlice(fnHint),
		edgeKind:        "exposed",
	}, "transport:" + ruleKind + ":" + strings.ToLower(label)
}

func synthesizeClockInvariant(f ExtractedFinding) (synthesizedInvariant, string) {
	ref := formatFindingRef(f)
	base := cleanFileStem(f.File)
	// Merge generic wall-clock checks by package directory so per-file time.Now()
	// checks don't produce dozens of redundant cards; keep explicit expiry conditions per file.
	dedupTarget := base
	if f.RuleID != "wall_clock_expiry_condition" {
		dir := path.Dir(strings.ReplaceAll(f.File, "\\", "/"))
		if dir == "." || dir == "" {
			dedupTarget = "service"
		} else {
			dedupTarget = cleanAutoSnake(dir)
		}
	}
	title := fmt.Sprintf("expiry_monotonicity(%s)", dedupTarget)
	name := cleanAutoSnake("expiry_monotonicity_" + dedupTarget)
	yamlRule := fmt.Sprintf("  - name: %s\n    kind: sometimes\n    sink: pg:exec", name)
	return synthesizedInvariant{
		id:              makeAutoID("inv", title),
		title:           title,
		plain:           fmt.Sprintf("Wall-clock TTL/expiry comparison in %s; unverified under clock skew", f.File),
		detail:          strings.TrimSpace(f.Summary),
		invariantName:   name,
		proofState:      "implied",
		category:        "clock",
		ruleKind:        "expiry_monotonicity",
		ruleID:          f.RuleID,
		faultHypothesis: fmt.Sprintf("Inject clock_jump (+24h or backward NTP skew) at %s before evaluating expiry boundary", ref),
		yamlRule:        yamlRule,
		confidence:      orConfidence(f.Confidence, "high"),
		codeRefs:        nonEmptySlice(ref),
		files:           nonEmptySlice(f.File),
		edgeKind:        "exposed",
	}, "clock:expiry:" + dedupTarget
}

func attachCorroboratingTests(inv *synthesizedInvariant, tests []ExtractedFinding) {
	if len(tests) == 0 {
		return
	}
	invStems := map[string]bool{}
	for _, f := range inv.files {
		invStems[cleanFileStem(f)] = true
	}
	for _, tf := range tests {
		tStem := cleanFileStem(tf.File)
		matched := invStems[tStem]
		if !matched && inv.ruleKind == "domain_guard" && strings.Contains(inv.title, "conflict") {
			tl := strings.ToLower(tf.Summary)
			matched = strings.Contains(tl, "409") || strings.Contains(tl, "422") || strings.Contains(tl, "conflict")
		}
		if matched {
			inv.testEvidence = append(inv.testEvidence, formatFindingRef(tf))
			if len(inv.testEvidence) >= 2 {
				break
			}
		}
	}
	if len(inv.testEvidence) > 0 {
		badge := "Test evidence: " + strings.Join(inv.testEvidence, ", ")
		if inv.detail == "" {
			inv.detail = badge
		} else {
			inv.detail += " · " + badge
		}
	}
}

func invariantRankScore(inv synthesizedInvariant) int {
	if inv.explicit {
		return 100
	}
	switch inv.proofState {
	case "verified":
		return 90
	case "implied":
		switch inv.category {
		case "transport":
			return 85
		case "clock":
			if inv.ruleID == "wall_clock_expiry_condition" {
				return 65
			}
			return 55
		default:
			return 45
		}
	case "enforced":
		switch inv.category {
		case "schema":
			return 78
		case "state":
			return 74
		default:
			return 68
		}
	default:
		return 30
	}
}

func confidenceWeight(c string) int {
	switch strings.ToLower(c) {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

func categoryFromRuleKind(kind string) string {
	switch kind {
	case "at_most_once_emit", "at_least_once_emit", "causal_order", "offset_safety":
		return "transport"
	case "non_negative", "conservation", "anti_lobotomy":
		return "conservation"
	case "value_keep":
		return "state"
	case "sometimes", "eventually":
		return "clock"
	default:
		return "conservation"
	}
}

func formatExplicitYAMLRule(inv AutoInvariant) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  - name: %s\n    kind: %s", inv.Name, inv.Kind)
	if inv.Sink != "" {
		fmt.Fprintf(&b, "\n    sink: %s", inv.Sink)
	}
	if len(inv.Sinks) > 0 {
		fmt.Fprintf(&b, "\n    sinks: [%s]", strings.Join(inv.Sinks, ", "))
	}
	if inv.Key != "" {
		fmt.Fprintf(&b, "\n    key: %s", inv.Key)
	}
	if inv.Field != "" {
		fmt.Fprintf(&b, "\n    field: %s", inv.Field)
	}
	return b.String()
}

func extractSchemaTarget(summary, quote, file string) string {
	if m := reSchemaStructFld.FindStringSubmatch(summary); len(m) == 2 {
		return m[1]
	}
	if m := reSchemaTableOn.FindStringSubmatch(quote); len(m) == 3 {
		cols := strings.ReplaceAll(strings.TrimSpace(m[2]), " ", "")
		return m[1] + "." + cols
	}
	if m := reSchemaCheckCol.FindStringSubmatch(quote); len(m) == 2 {
		return m[1]
	}
	if m := reSchemaUniqueCols.FindStringSubmatch(quote); len(m) == 2 {
		return strings.ReplaceAll(strings.TrimSpace(m[1]), " ", "")
	}
	if m := reSchemaFKRef.FindStringSubmatch(quote); len(m) == 2 {
		return m[1]
	}
	// Try first identifier before SQL type in column constraint line like "balance BIGINT CHECK (...)"
	fields := strings.Fields(strings.TrimSpace(quote))
	if len(fields) >= 2 && isSimpleIdent(fields[0]) {
		return strings.ToLower(fields[0])
	}
	return cleanFileStem(file)
}

func extractStateEntity(summary, quote, file string) string {
	if m := reStateTypeOrField.FindStringSubmatch(summary); len(m) == 2 {
		return m[1]
	}
	if m := reSchemaStructFld.FindStringSubmatch(summary); len(m) == 2 {
		return m[1]
	}
	if strings.Contains(quote, "type ") {
		fields := strings.Fields(quote)
		for i, f := range fields {
			if f == "type" && i+1 < len(fields) {
				return strings.TrimRight(fields[i+1], "{")
			}
		}
	}
	return cleanFileStem(file)
}

func matchSinkNameForTarget(sd *autoScanData, target string) string {
	if sd == nil {
		return ""
	}
	lower := strings.ToLower(target)
	if _, ok := sd.sinks[target]; ok {
		return target
	}
	for name := range sd.sinks {
		if strings.Contains(lower, strings.ToLower(name)) || strings.Contains(strings.ToLower(name), lower) {
			return name
		}
	}
	if strings.Contains(lower, "produce") || strings.Contains(lower, "kafka") || strings.Contains(lower, "record") {
		for _, name := range autoSortedSinkKeys(sd.sinks) {
			if strings.HasPrefix(name, "kafka:") {
				return name
			}
		}
	}
	if strings.Contains(lower, "enqueue") || strings.Contains(lower, "queue") || strings.Contains(lower, "publish") || strings.Contains(lower, "job") {
		if _, ok := sd.sinks["queue:enqueue"]; ok {
			return "queue:enqueue"
		}
	}
	if strings.Contains(lower, "exec") || strings.Contains(lower, "sql") || strings.Contains(lower, "db") {
		if _, ok := sd.sinks["pg:exec"]; ok {
			return "pg:exec"
		}
	}
	return ""
}

func firstTransportConsumeSource(sd *autoScanData) string {
	if sd != nil {
		for _, r := range sd.routes {
			if r.method == "KAFKA" && r.path != "" {
				return "kafka:" + r.path
			}
		}
		if _, hasKafka := sd.gateways["gw_kafka"]; hasKafka {
			return "kafka:events"
		}
		if _, hasNATS := sd.gateways["gw_nats"]; hasNATS {
			return "nats:stream"
		}
		if _, hasRabbit := sd.gateways["gw_rabbitmq"]; hasRabbit {
			return "amqp:queue"
		}
		if _, hasQueue := sd.gateways["gw_queue"]; hasQueue {
			return "queue:jobs"
		}
	}
	return "queue:jobs"
}

func defaultTransportEmitTarget(sd *autoScanData) string {
	if sd != nil {
		if _, hasKafka := sd.gateways["gw_kafka"]; hasKafka {
			return "kafka:produce"
		}
		if hasNonKafkaQueueGateway(sd) {
			return "queue:enqueue"
		}
		if _, hasPG := sd.sinks["pg:exec"]; hasPG {
			return "pg:exec"
		}
	}
	return "service:output"
}

func formatFindingRef(f ExtractedFinding) string {
	if f.File == "" {
		return ""
	}
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d", f.File, f.Line)
	}
	return f.File
}

func cleanFileStem(p string) string {
	base := path.Base(strings.ReplaceAll(p, "\\", "/"))
	if base == "" || base == "." || base == "/" {
		return "service"
	}
	ext := path.Ext(base)
	base = strings.TrimSuffix(base, ext)
	base = strings.TrimSuffix(base, "_test")
	base = strings.TrimSuffix(base, ".test")
	base = strings.TrimSuffix(base, ".spec")
	return cleanAutoSnake(base)
}

func cleanAutoSnake(s string) string {
	var b strings.Builder
	prevUS := true
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevUS = false
		default:
			if !prevUS {
				b.WriteByte('_')
				prevUS = true
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "rule"
	}
	return out
}

func lastDotSegment(s string) string {
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 && idx+1 < len(s) {
		s = s[idx+1:]
	}
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		s = s[:idx]
	}
	return cleanAutoSnake(s)
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

func orConfidence(c, fallback string) string {
	if c != "" {
		return c
	}
	return fallback
}

func nonEmptySlice(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
