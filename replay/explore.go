package replay

import (
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// DefaultExploreBudget is the default number of variant schedules evaluated by
// ExploreWith when ExploreOptions.Budget <= 0.
const DefaultExploreBudget = 64

// DefaultMaxHops is the default maximum perturbation hop depth in Phase 2 climbing.
const DefaultMaxHops = 4

// Climb target objectives and SeedPool implementations.
const (
	TargetNovelty       = "novelty"
	TargetMargin        = "margin"
	TargetAmplification = "amplification"

	PoolHeap = "heap"
	PoolFifo = "fifo"
)

// KindClimb and KindWorkAmplification identify Phase 2 climb failures and work amplification findings.
const (
	KindClimb             = "climb"
	KindWorkAmplification = "work_amplification"
)

// ExploreFinding statuses relative to .kavach/known-findings.yaml.
const (
	FindingStatusNew         = "new"
	FindingStatusPreExisting = "pre-existing"
	FindingStatusFixed       = "fixed"
)

// KindNonIdempotentDuplicate identifies a hard finding where an idempotent: true
// sink emitted two divergent canonical JSON payloads for the same dedup_key.
const KindNonIdempotentDuplicate = "non_idempotent_duplicate"

// InformationalSuppressedDuplicate is the InformationalFinding.Code used when
// an identical-payload duplicate emit on an idempotent: true sink under
// rebalance_redelivery or broker_duplicate is downgraded from a hard finding.
const InformationalSuppressedDuplicate = "suppressed_idempotent_duplicate"

// ExploreOptions configures single-build proactive exploration in ExploreWith.
type ExploreOptions struct {
	// Budget bounds the total number of perturbed schedules evaluated across all
	// supplied journals (0 defaults to DefaultExploreBudget).
	Budget int
	// Seed seeds deterministic schedule selection and compound fault generation
	// (0 defaults to 1).
	Seed int64
	// ExcludeKinds lists mutation kinds (schrodinger, batch_commit_advance,
	// gateway_fault, clock, field, pair, move, drop, duplicate) to omit during
	// exploration.
	ExcludeKinds []string
	// InvariantsPath optionally loads declarative invariants and sinks metadata
	// from YAML.
	InvariantsPath string
	// Invariants are inline declarative invariant rules evaluated alongside
	// InvariantsPath rules and handler-declared invariants.
	Invariants []kconfig.InvariantRule
	// Sinks optionally supplies sink delivery/idempotency metadata (matching
	// InvariantsFile.Sinks) alongside or instead of InvariantsPath.
	Sinks map[string]kconfig.SinkSpec
	// KnownFindingsPath optionally loads .kavach/known-findings.yaml to
	// classify findings as new, pre-existing, or fixed.
	KnownFindingsPath string
	// KnownFindings overrides loading from KnownFindingsPath when non-nil.
	KnownFindings *kconfig.KnownFindingsFile
	// NoShrink disables automatic ddmin shrinking of unique findings.
	NoShrink bool
	// ShrinkFields enables payload JSON field minimization when shrinking.
	ShrinkFields bool
	// Parallel bounds concurrent replay evaluations (<= 1 runs sequentially).
	Parallel int
	// FixtureNames optionally gives display/path names corresponding 1:1 with
	// the journals slice for reporting and known-findings fixture matching.
	FixtureNames []string
	// RebaseTimestamps shifts recorded ISO-8601/RFC3339 and Unix timestamp
	// fields in-memory by (now - journal.RecordedAt) before exploring without
	// modifying capsules on disk.
	RebaseTimestamps bool
	// Now overrides wall-clock time.Now for deterministic RebaseTimestamps and
	// clock-rot detection during exploration. When nil, time.Now is used.
	Now func() time.Time
	// Climb enables Phase 2 SeedPool hill climbing over passing schedules from Phase 1.
	Climb bool
	// ClimbBudget bounds the number of Phase 2 climb schedules evaluated (<= 0 defaults to Budget).
	ClimbBudget int
	// Target selects the climb feedback objective: "novelty" (default), "margin", or "amplification".
	Target string
	// Pool selects the SeedPool strategy: "heap" (default) or "fifo".
	Pool string
	// Energy sets initial seed energy in the SeedPool (<= 0 defaults to DefaultSeedEnergy).
	Energy int
	// MaxHops bounds the maximum hop depth during Phase 2 climbing (<= 0 defaults to DefaultMaxHops).
	MaxHops int
	// MaxAmplification fails any schedule whose (gateway calls + emits) / baseline
	// ratio exceeds this value (0 disables).
	MaxAmplification float64
	// Coverage optionally collects subprocess block coverage across runs.
	Coverage *CoverageCollector
	// Causality enables prefix causality analysis on newly discovered findings.
	Causality bool
	// CausalityOptions configures AnalyzeCausality when Causality is true.
	CausalityOptions CausalityOptions
}

// ExploreFinding describes one deduplicated failure discovered (or a known
// finding marked fixed) during ExploreWith.
type ExploreFinding struct {
	ID            string           `json:"id"`
	Signature     string           `json:"signature"`
	Status        string           `json:"status"` // "new", "pre-existing", "fixed"
	Reason        string           `json:"reason,omitempty"`
	Fixture       string           `json:"fixture,omitempty"`
	Mutation      string           `json:"mutation,omitempty"`
	Kind          string           `json:"kind,omitempty"`
	RetryDomain   string           `json:"retry_domain,omitempty"`
	Failure       string           `json:"failure,omitempty"`
	Verdict       string           `json:"verdict,omitempty"`
	Detail        string           `json:"detail,omitempty"`
	Seq           *uint64          `json:"seq,omitempty"`
	HitCount      int              `json:"hit_count"`
	OriginalSteps int              `json:"original_steps,omitempty"`
	ShrunkSteps   int              `json:"shrunk_steps,omitempty"`
	Shrunk        bool             `json:"shrunk,omitempty"`
	ShrinkEvals   int              `json:"shrink_evaluations,omitempty"`
	SavedFile     string           `json:"saved_file,omitempty"`
	Hops          int              `json:"hops,omitempty"`
	Causality     *CausalityResult `json:"causality,omitempty"`
	Journal       *journal.Journal `json:"-"`
	Result        *Result          `json:"-"`
}

// ClimbStats summarizes Phase 2 SeedPool hill climbing during ExploreWith.
type ClimbStats struct {
	Target         string  `json:"target"`
	Rounds         int     `json:"rounds"`
	Schedules      int     `json:"schedules"`
	SeedsInvested  int     `json:"seeds_invested"`
	MaxHopsReached int     `json:"max_hops_reached"`
	BestScore      float64 `json:"best_score"`
}

// InformationalFinding records a benign event observed during exploration that
// was downgraded from a hard finding (for example, identical-payload duplicate
// emits on an idempotent: true sink during rebalance_redelivery or
// broker_duplicate).
type InformationalFinding struct {
	Code        string `json:"code"`
	Sink        string `json:"sink"`
	Rule        string `json:"rule,omitempty"`
	RetryDomain string `json:"retry_domain,omitempty"`
	DedupKey    string `json:"dedup_key,omitempty"`
	Count       int    `json:"count"`
	Fixture     string `json:"fixture,omitempty"`
	Message     string `json:"message"`
}

// ExploreReport summarizes an ExploreWith run across one or more capsules.
type ExploreReport struct {
	Seed                 int64                  `json:"seed"`
	Budget               int                    `json:"budget"`
	SchedulesRun         int                    `json:"schedules_run"`
	CapsulesScanned      int                    `json:"capsules_scanned"`
	UniqueFindings       int                    `json:"unique_findings"`
	NewFindings          int                    `json:"new_findings"`
	PreExisting          int                    `json:"pre_existing_findings"`
	FixedFindings        int                    `json:"fixed_findings"`
	TotalFailures        int                    `json:"total_failures"`
	SuppressedDuplicates int                    `json:"suppressed_duplicates,omitempty"`
	Passed               bool                   `json:"passed"`
	Findings             []ExploreFinding       `json:"findings"`
	Fixed                []ExploreFinding       `json:"fixed,omitempty"`
	Informational        []InformationalFinding `json:"informational,omitempty"`
	Warnings             []Warning              `json:"warnings,omitempty"`
	InvariantStats       []InvariantStat        `json:"invariant_stats,omitempty"`
	ExcludeKinds         []string               `json:"exclude_kinds,omitempty"`
	Climb                *ClimbStats            `json:"climb,omitempty"`
	Coverage             *CoverageSummary       `json:"coverage,omitempty"`
	UncoveredHandlers    []UncoveredFunc        `json:"uncovered_handlers,omitempty"`
	Summary              string                 `json:"summary"`
}

var (
	sigRFC3339RE = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[Tt ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:?\d{2})?`)
	sigDateRE    = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
	sigUUIDRE    = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	sigSeqRE     = regexp.MustCompile(`(?i)\bseq(?:\s*[:=]\s*|\s+)\d+\b`)
	sigAtSeqRE   = regexp.MustCompile(`@\d+\b`)
	sigHexRE     = regexp.MustCompile(`\b(?:0[xX][0-9a-fA-F]+|[0-9a-fA-F]{16,})\b`)
	sigNumRE     = regexp.MustCompile(`(?:(?:^|[\s=:(\[,<>])[+-]?\d+|\b\d+)(?:\.\d+)?(?:[eE][+-]?\d+)?`)
	sigSpaceRE   = regexp.MustCompile(`\s+`)
)

// NormalizeSignatureText canonicalizes variable runtime literals (timestamps,
// dates, UUIDs, step seq numbers, hex hashes, and numeric values) so equivalent
// failure modes collapse to a single deterministic signature.
func NormalizeSignatureText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = sigRFC3339RE.ReplaceAllString(s, "<ts>")
	s = sigUUIDRE.ReplaceAllString(s, "<uuid>")
	s = sigDateRE.ReplaceAllString(s, "<date>")
	s = sigSeqRE.ReplaceAllString(s, "seq <seq>")
	s = sigAtSeqRE.ReplaceAllString(s, "@<seq>")
	s = sigHexRE.ReplaceAllString(s, "<hex>")
	s = sigNumRE.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) > 0 {
			switch m[0] {
			case ' ', '\t', '\n', '\r', '=', ':', '(', '[', ',', '<', '>':
				return m[:1] + "<num>"
			}
		}
		return "<num>"
	})
	s = sigSpaceRE.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// FailureSignature computes a normalized, deduplication-ready failure signature
// for a non-passing replay Result, or "" if res passed.
func FailureSignature(res *Result) string {
	if res == nil || res.Passed() {
		return ""
	}
	switch res.Status {
	case StatusStillFailing:
		if len(res.Steps) > 0 {
			last := res.Steps[len(res.Steps)-1]
			switch {
			case last.Crash != "":
				return "crash: " + NormalizeSignatureText(last.Crash)
			case last.Timeout != "":
				return "timeout: " + NormalizeSignatureText(last.Timeout)
			case last.Panic != "":
				return "panic: " + NormalizeSignatureText(last.Panic)
			case last.Error != "":
				return "error: " + NormalizeSignatureText(last.Error)
			}
		}
		if res.Detail != "" {
			return "still_failing: " + NormalizeSignatureText(res.Detail)
		}
		return "still_failing"
	case StatusInvariantViolated:
		name := res.Invariant
		if name == "" {
			name = "unknown"
		}
		if res.Detail != "" {
			return fmt.Sprintf("invariant(%s): %s", name, NormalizeSignatureText(res.Detail))
		}
		return fmt.Sprintf("invariant(%s)", name)
	case StatusNondeterministic:
		if res.Detail != "" {
			return "nondeterministic: " + NormalizeSignatureText(res.Detail)
		}
		return "nondeterministic"
	case StatusDiverged:
		if res.Detail != "" {
			return "diverged: " + NormalizeSignatureText(res.Detail)
		}
		return "diverged"
	case StatusAmbiguousDoubleEffect:
		if res.Detail != "" {
			return string(StatusAmbiguousDoubleEffect) + ": " + NormalizeSignatureText(res.Detail)
		}
		return string(StatusAmbiguousDoubleEffect)
	default:
		if res.Detail != "" {
			return string(res.Status) + ": " + NormalizeSignatureText(res.Detail)
		}
		return string(res.Status)
	}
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

// Explore runs single-build proactive exploration in process using newHandler.
func Explore(journals []*journal.Journal, newHandler func() kavach.Handler, opts ExploreOptions) (*ExploreReport, error) {
	// Declarative invariants and sink idempotency are evaluated post-replay by
	// ExploreWith with full schedule RetryDomain context (matching cmdExplore).
	ropts := Options{Now: opts.Now}
	return ExploreWith(journals, func(j *journal.Journal) (*Result, error) {
		return RunWith(j, newHandler, ropts)
	}, opts)
}

// ExploreWith probes a single build across seeded fault, clock, ordering,
// batch-commit, and boundary field schedules derived from journals,
// deduplicating failures by normalized FailureSignature, applying domain-scoped
// sink idempotency semantics, classifying findings against known-findings.yaml,
// and ddmin-shrinking unique findings unless opts.NoShrink is true.
func ExploreWith(journals []*journal.Journal, replayFn ReplayFunc, opts ExploreOptions) (*ExploreReport, error) {
	if replayFn == nil {
		return nil, errors.New("kavach: ExploreWith requires a non-nil replayFn")
	}
	if len(journals) == 0 {
		return nil, errors.New("kavach: ExploreWith requires at least one journal")
	}
	for i, j := range journals {
		if j == nil {
			return nil, fmt.Errorf("kavach: journal[%d] is nil", i)
		}
	}

	declRules, sinks, err := resolveExploreInvariants(opts.InvariantsPath, opts.Invariants, opts.Sinks)
	if err != nil {
		return nil, err
	}
	ignoreFieldsBySink := collectSinkIgnoreFields(declRules)

	knownFile := opts.KnownFindings
	if knownFile == nil && opts.KnownFindingsPath != "" {
		kf, err := kconfig.LoadKnownFindings(opts.KnownFindingsPath)
		if err != nil {
			return nil, fmt.Errorf("kavach: loading known findings %s: %w", opts.KnownFindingsPath, err)
		}
		knownFile = kf
	}

	exploreNow := time.Now().UTC()
	if opts.Now != nil {
		exploreNow = opts.Now().UTC()
	}
	workJournals := make([]*journal.Journal, len(journals))
	for i, j := range journals {
		if opts.RebaseTimestamps {
			workJournals[i], _ = RebaseJournalTimestamps(j, exploreNow)
		} else {
			workJournals[i] = j
		}
	}

	budget := opts.Budget
	if budget <= 0 {
		budget = DefaultExploreBudget
	}
	seed := opts.Seed
	if seed == 0 {
		seed = 1
	}
	excluded := excludedKindSet(opts.ExcludeKinds)

	target := strings.ToLower(strings.TrimSpace(opts.Target))
	if target == "" {
		target = TargetNovelty
	}
	switch target {
	case TargetNovelty, TargetMargin, TargetAmplification:
	default:
		return nil, fmt.Errorf("kavach: unsupported climb target %q (want novelty, margin, or amplification)", opts.Target)
	}
	poolKind := strings.ToLower(strings.TrimSpace(opts.Pool))
	if poolKind == "" {
		poolKind = PoolHeap
	}
	switch poolKind {
	case PoolHeap, PoolFifo:
	default:
		return nil, fmt.Errorf("kavach: unsupported climb pool %q (want heap or fifo)", opts.Pool)
	}
	if opts.MaxAmplification < 0 {
		return nil, fmt.Errorf("kavach: max_amplification must not be negative (%v)", opts.MaxAmplification)
	}
	climbBudget := opts.ClimbBudget
	if climbBudget <= 0 {
		climbBudget = budget
	}
	energy := opts.Energy
	if energy <= 0 {
		energy = DefaultSeedEnergy
	}
	maxHops := opts.MaxHops
	if maxHops <= 0 {
		maxHops = DefaultMaxHops
	}

	report := &ExploreReport{
		Seed:            seed,
		Budget:          budget,
		CapsulesScanned: len(workJournals),
		Passed:          true,
		Findings:        []ExploreFinding{},
		ExcludeKinds:    append([]string(nil), opts.ExcludeKinds...),
	}

	fixtureNameFor := func(i int) string {
		if i < len(opts.FixtureNames) && opts.FixtureNames[i] != "" {
			return opts.FixtureNames[i]
		}
		if workJournals[i].Header.Meta.Service != "" {
			return workJournals[i].Header.Meta.Service
		}
		return fmt.Sprintf("capsule-%d", i+1)
	}

	// Track aggregated InvariantStats across baseline & explored runs.
	aggStats := newInvariantStatAggregator(declRules)
	infoAgg := newInformationalAggregator()

	// Deduplication index by normalized FailureSignature.
	seenSigs := map[string]int{}
	matchedKnown := map[int]bool{}

	matchKnown := func(sig, fixture string) (reason string, ok bool) {
		if knownFile == nil {
			return "", false
		}
		for i, kf := range knownFile.Findings {
			if kf.Signature != sig {
				continue
			}
			if kf.Fixture != "" && fixture != "" && kf.Fixture != fixture && filepath.Base(kf.Fixture) != filepath.Base(fixture) {
				continue
			}
			matchedKnown[i] = true
			return kf.Reason, true
		}
		return "", false
	}

	recordFailureWithSig := func(cand exploreCandidate, res *Result, explicitSig string) error {
		report.TotalFailures++
		sig := explicitSig
		if sig == "" {
			sig = FailureSignature(res)
		}
		if idx, dup := seenSigs[sig]; dup {
			report.Findings[idx].HitCount++
			return nil
		}

		findingJ := cand.journal
		findingRes := res
		origSteps := cand.stepsCount
		shrunkSteps := cand.stepsCount
		wasShrunk := false
		shrinkEvals := 0

		if !opts.NoShrink && origSteps > 0 {
			shrinkReplayFn := replayFn
			shrinkRules := opts.Invariants
			shrinkInvPath := opts.InvariantsPath
			if cand.kind == KindWorkAmplification && opts.MaxAmplification > 0 {
				shrinkInvPath = ""
				shrinkRules = nil
				baseWork := cand.basePrefixLen // unused for amp; use explicit base work stored below
				_ = baseWork
			} else if (cand.retryDomain != "" || len(sinks) > 0) && !isAntiLobotomyFailure(failureOf(res), declRules) {
				// Wrap replayFn so ddmin evaluates candidates with the exact same
				// retry-domain and sink-idempotency semantics as ExploreWith.
				shrinkInvPath = ""
				shrinkRules = nil
				shrinkReplayFn = func(cj *journal.Journal) (*Result, error) {
					r, rErr := replayFn(cj)
					if rErr != nil || r == nil {
						return r, rErr
					}
					_ = evaluateExploreResult(r, cj, cand.retryDomain, declRules, sinks, ignoreFieldsBySink, cand.shrinkBaseline, cand.fixture)
					return r, nil
				}
			}
			if cand.kind != KindWorkAmplification {
				sr, sErr := ShrinkWith(cand.journal, shrinkReplayFn, ShrinkOptions{
					InvariantsPath:  shrinkInvPath,
					Invariants:      shrinkRules,
					ShrinkFields:    opts.ShrinkFields,
					BaselineOutputs: cand.shrinkBaseline,
					TargetFailure:   failureOf(res),
				})
				if sErr == nil && sr != nil && sr.Shrunk != nil && sr.Result != nil && !sr.Result.Passed() {
					findingJ = sr.Shrunk
					findingRes = sr.Result
					origSteps = sr.OriginalSteps
					shrunkSteps = sr.ShrunkSteps
					shrinkEvals = sr.Evaluations
					wasShrunk = sr.MinimizedSteps || sr.MinimizedBatchRecords || sr.MinimizedFaults || sr.MinimizedClocks || sr.MinimizedFields
					if cand.kind == KindSchrodingerFault && findingJ.Header.Meta.Variant != nil {
						vc := *findingJ.Header.Meta.Variant
						vc.Mutation = cand.mutation
						if wasShrunk {
							vc.Mutation += " (shrunk)"
						}
						findingJ.Header.Meta.Variant = &vc
					}
				}
			}
		}

		status := FindingStatusNew
		reason := ""
		if r, ok := matchKnown(sig, cand.fixture); ok {
			status = FindingStatusPreExisting
			reason = r
			report.PreExisting++
		} else {
			report.NewFindings++
			report.Passed = false
		}

		var causalityRes *CausalityResult
		if opts.Causality && status == FindingStatusNew && findingJ != nil && cand.kind != KindWorkAmplification {
			copts := opts.CausalityOptions
			if copts.Seed == 0 {
				copts.Seed = seed
			}
			if len(copts.ExcludeKinds) == 0 && len(opts.ExcludeKinds) > 0 {
				copts.ExcludeKinds = append([]string(nil), opts.ExcludeKinds...)
			}
			causalityReplayFn := replayFn
			if (cand.retryDomain != "" || len(sinks) > 0) && !isAntiLobotomyFailure(failureOf(findingRes), declRules) {
				copts.InvariantsPath = ""
				copts.Invariants = nil
				causalityReplayFn = func(cj *journal.Journal) (*Result, error) {
					r, rErr := replayFn(cj)
					if rErr != nil || r == nil {
						return r, rErr
					}
					_ = evaluateExploreResult(r, cj, cand.retryDomain, declRules, sinks, ignoreFieldsBySink, cand.shrinkBaseline, cand.fixture)
					return r, nil
				}
			} else {
				if copts.InvariantsPath == "" {
					copts.InvariantsPath = opts.InvariantsPath
				}
				if len(copts.Invariants) == 0 && len(opts.Invariants) > 0 {
					copts.Invariants = opts.Invariants
				}
			}
			if cr, cErr := AnalyzeCausality(findingJ, causalityReplayFn, copts); cErr == nil && cr != nil {
				causalityRes = cr
			}
		}

		id := fmt.Sprintf("finding-%02d", len(report.Findings)+1)
		f := ExploreFinding{
			ID:            id,
			Signature:     sig,
			Status:        status,
			Reason:        reason,
			Fixture:       cand.fixture,
			Mutation:      cand.mutation,
			Kind:          cand.kind,
			RetryDomain:   cand.retryDomain,
			Failure:       failureOf(findingRes),
			Verdict:       findingRes.String(),
			Detail:        findingRes.Detail,
			Seq:           findingRes.Seq,
			HitCount:      1,
			OriginalSteps: origSteps,
			ShrunkSteps:   shrunkSteps,
			Shrunk:        wasShrunk,
			ShrinkEvals:   shrinkEvals,
			Hops:          cand.hops,
			Causality:     causalityRes,
			Journal:       findingJ,
			Result:        findingRes,
		}
		if explicitSig != "" && cand.kind == KindWorkAmplification {
			f.Failure = sig
			f.Verdict = KindWorkAmplification
		}
		seenSigs[sig] = len(report.Findings)
		report.Findings = append(report.Findings, f)
		return nil
	}
	recordFailure := func(cand exploreCandidate, res *Result) error {
		return recordFailureWithSig(cand, res, "")
	}

	// Step 1: Run clean baseline replays and gather per-journal candidate streams.
	rng := rand.New(rand.NewSource(seed))
	var streams [][]exploreCandidate
	baselines := make([]exploreBaseline, len(workJournals))
	seenTimelines := make(map[string]bool)
	health := &exploreHealthTracker{}

	for ji, j := range workJournals {
		fxName := fixtureNameFor(ji)
		baseBaseline := baselineForJournal(j)
		baseRes, err := replayFn(j)
		if err != nil {
			return nil, fmt.Errorf("kavach: baseline replay (%s): %w", fxName, err)
		}
		if baseRes == nil {
			return nil, fmt.Errorf("kavach: baseline replay (%s) returned nil result", fxName)
		}
		report.Warnings = appendUniqueWarnings(report.Warnings, baseRes.Warnings...)
		if opts.Now != nil {
			report.Warnings = appendUniqueWarnings(report.Warnings, detectResultClockRot(j, baseRes, exploreNow)...)
		}
		_ = evaluateExploreResult(baseRes, j, "", declRules, sinks, ignoreFieldsBySink, baseBaseline, fxName)
		aggStats.observe(baseRes.InvariantStats)

		_, _, origSteps, err := variantSource(j)
		if err != nil {
			return nil, fmt.Errorf("kavach: parse %s: %w", fxName, err)
		}
		baselines[ji] = newExploreBaseline(baseRes, baseBaseline, len(origSteps))
		if opts.Coverage != nil {
			_ = opts.Coverage.Novelty(baseRes.Coverage)
		}
		if opts.Climb && target == TargetNovelty {
			seedBaselineTimelines(seenTimelines, baseRes)
		}

		if !baseRes.Passed() {
			if err := recordFailure(exploreCandidate{
				fixture:        fxName,
				journal:        j,
				kind:           "baseline",
				mutation:       "clean baseline replay",
				stepsCount:     len(origSteps),
				evalBaseline:   baseBaseline,
				shrinkBaseline: baseBaseline,
				baseIdx:        ji,
				basePrefixLen:  len(origSteps),
				mutatedStepIdx: -1,
			}, baseRes); err != nil {
				return nil, err
			}
		}

		jStreams := buildExploreStreamsWithOpts(j, fxName, origSteps, excluded, budget, rng, true, false)
		for si := range jStreams {
			for ci := range jStreams[si] {
				jStreams[si][ci].baseIdx = ji
				if jStreams[si][ci].basePrefixLen == 0 {
					jStreams[si][ci].basePrefixLen = len(origSteps)
				}
			}
		}
		streams = append(streams, jStreams...)
	}

	type scoredSeed struct {
		seed climbSeed
		fb   Feedback
	}
	var phase1Seeds []scoredSeed

	processOutcome := func(c exploreCandidate, res *Result, suppressed []InformationalFinding, isPhase2 bool) (Feedback, bool, error) {
		report.Warnings = appendUniqueWarnings(report.Warnings, res.Warnings...)
		if opts.Now != nil {
			report.Warnings = appendUniqueWarnings(report.Warnings, detectResultClockRot(c.journal, res, exploreNow)...)
		}
		aggStats.observe(res.InvariantStats)
		for _, inf := range suppressed {
			infoAgg.add(inf)
		}
		covNovelty := 0
		if opts.Coverage != nil {
			covNovelty = opts.Coverage.Novelty(res.Coverage)
		}

		base := baselines[c.baseIdx]
		health.observe(c, res, base.prefixRunSig(c.basePrefixLen), base.mutatingAt(c.mutatedStepIdx))

		if !res.Passed() {
			fc := c
			if isPhase2 {
				fc.kind = KindClimb
			}
			if err := recordFailure(fc, res); err != nil {
				return Feedback{}, false, err
			}
			return Feedback{}, false, nil
		}

		if opts.MaxAmplification > 0 {
			ratio, runWork, baseWork, topTarget, baseCnt, runCnt := evaluateAmplification(res, base, c.basePrefixLen)
			if ratio > opts.MaxAmplification {
				ampCand := c
				ampCand.kind = KindWorkAmplification
				ampRes := *res
				ampRes.Invariant = KindWorkAmplification
				var seq uint64
				if len(res.Steps) > 0 {
					seq = res.Steps[len(res.Steps)-1].Seq
				}
				detail := fmt.Sprintf("work amplification %.2fx > %.2fx (%d vs baseline %d; biggest growth on %s: %d -> %d)",
					ratio, opts.MaxAmplification, runWork, baseWork, topTarget, baseCnt, runCnt)
				ampRes.set(StatusInvariantViolated, seq, detail)
				sig := KindWorkAmplification + ": " + topTarget
				if err := recordFailureWithSig(ampCand, &ampRes, sig); err != nil {
					return Feedback{}, false, err
				}
				// Allow amplification shrinking if NoShrink is false.
				if !opts.NoShrink && len(report.Findings) > 0 {
					lastIdx := len(report.Findings) - 1
					if report.Findings[lastIdx].Signature == sig && !report.Findings[lastIdx].Shrunk && ampCand.stepsCount > 0 {
						sr, sErr := ShrinkWith(ampCand.journal, func(cj *journal.Journal) (*Result, error) {
							r, rErr := replayFn(cj)
							if rErr != nil || r == nil {
								return r, rErr
							}
							_ = evaluateExploreResult(r, cj, ampCand.retryDomain, declRules, sinks, ignoreFieldsBySink, ampCand.shrinkBaseline, ampCand.fixture)
							if r.Passed() {
								rw, _ := countWorkAndTargets(r.Steps)
								bw := max(baseWork, 1)
								if float64(rw)/float64(bw) > opts.MaxAmplification {
									r.Invariant = KindWorkAmplification
									var s uint64
									if len(r.Steps) > 0 {
										s = r.Steps[len(r.Steps)-1].Seq
									}
									r.set(StatusInvariantViolated, s, detail)
								}
							}
							return r, nil
						}, ShrinkOptions{
							ShrinkFields:  opts.ShrinkFields,
							TargetFailure: "invariant: " + KindWorkAmplification,
						})
						if sErr == nil && sr != nil && sr.Shrunk != nil && sr.Result != nil && !sr.Result.Passed() {
							report.Findings[lastIdx].Journal = sr.Shrunk
							report.Findings[lastIdx].ShrunkSteps = sr.ShrunkSteps
							report.Findings[lastIdx].ShrinkEvals = sr.Evaluations
							report.Findings[lastIdx].Shrunk = sr.MinimizedSteps || sr.MinimizedBatchRecords || sr.MinimizedFaults || sr.MinimizedClocks || sr.MinimizedFields
						}
					}
				}
				return Feedback{}, false, nil
			}
		}

		if !opts.Climb {
			return Feedback{}, true, nil
		}
		fb := scoreExploreFeedback(target, res, base, c.basePrefixLen, declRules, seenTimelines, covNovelty)
		return fb, true, nil
	}

	// Step 2: Interleave candidates across streams up to budget (Phase 1).
	schedule := interleaveExploreCandidates(streams, budget)
	report.SchedulesRun = len(schedule)

	if len(schedule) > 0 {
		for i := range schedule {
			if schedule[i].retryDomain == "" {
				schedule[i].retryDomain = inferScheduleRetryDomain(schedule[i].kind, schedule[i].mutation, schedule[i].journal)
			}
		}
		results := make([]*Result, len(schedule))
		suppressedPerRun := make([][]InformationalFinding, len(schedule))
		if err := parallel(len(schedule), opts.Parallel, func(i int) error {
			c := schedule[i]
			res, err := replayFn(c.journal)
			if err != nil {
				return fmt.Errorf("kavach: explore replay (%s, %s): %w", c.fixture, c.mutation, err)
			}
			if res == nil {
				return fmt.Errorf("kavach: explore replay (%s, %s) returned nil result", c.fixture, c.mutation)
			}
			suppressedPerRun[i] = evaluateExploreResult(res, c.journal, c.retryDomain, declRules, sinks, ignoreFieldsBySink, c.evalBaseline, c.fixture)
			results[i] = res
			return nil
		}); err != nil {
			return nil, err
		}

		for i, c := range schedule {
			fb, passed, err := processOutcome(c, results[i], suppressedPerRun[i], false)
			if err != nil {
				return nil, err
			}
			if opts.Climb && passed && fb.Valid && fb.Score > 0 {
				phase1Seeds = append(phase1Seeds, scoredSeed{
					seed: climbSeed{
						journal:       c.journal,
						fixture:       c.fixture,
						kind:          c.kind,
						hops:          1,
						mutation:      c.mutation,
						retryDomain:   c.retryDomain,
						baseIdx:       c.baseIdx,
						basePrefixLen: c.basePrefixLen,
						evalBaseline:  c.evalBaseline,
					},
					fb: fb,
				})
			}
		}
	}

	// Phase 2: SeedPool hill climbing (runs only when ExploreOptions.Climb is set).
	if opts.Climb {
		climbStats := &ClimbStats{
			Target: target,
		}
		var pool SeedPool[climbSeed]
		if poolKind == PoolFifo {
			pool = NewFifoSeedPool[climbSeed](energy)
		} else {
			hp := NewHeapSeedPool[climbSeed](energy)
			if target == TargetNovelty {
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

		batchMax := opts.Parallel
		if batchMax < 1 {
			batchMax = 1
		}
		streamCache := make(map[*journal.Journal][][]exploreCandidate)
		for climbStats.Schedules < climbBudget {
			parent, ok := pool.Sample()
			if !ok {
				break
			}
			if parent.hops >= maxHops {
				pool.Revise()
				continue
			}

			rem := climbBudget - climbStats.Schedules
			batchSize := batchMax
			if rem < batchSize {
				batchSize = rem
			}
			if se := sampledSeedEnergy(pool); se > 0 && se < batchSize {
				batchSize = se
			}
			if batchSize < 1 {
				batchSize = 1
			}

			parentStreams, cached := streamCache[parent.journal]
			if !cached {
				_, _, pSteps, pErr := variantSource(parent.journal)
				if pErr == nil && len(pSteps) > 0 {
					parentStreams = buildExploreStreamsWithOpts(parent.journal, parent.fixture, pSteps, excluded, max(budget, climbBudget), rng, false, true)
				}
				streamCache[parent.journal] = parentStreams
			}
			if len(parentStreams) == 0 {
				pool.Revise()
				continue
			}

			batch := make([]exploreCandidate, 0, batchSize)
			for b := 0; b < batchSize; b++ {
				child, ok := pickClimbChild(parent, parentStreams, rng)
				if ok {
					batch = append(batch, child)
				}
			}
			if len(batch) == 0 {
				pool.Revise()
				continue
			}

			climbStats.Rounds++
			climbStats.Schedules += len(batch)
			report.SchedulesRun += len(batch)

			results := make([]*Result, len(batch))
			suppressedPerRun := make([][]InformationalFinding, len(batch))
			if err := parallel(len(batch), opts.Parallel, func(i int) error {
				c := batch[i]
				res, err := replayFn(c.journal)
				if err != nil {
					return fmt.Errorf("kavach: explore climb replay (%s, %s): %w", c.fixture, c.mutation, err)
				}
				if res == nil {
					return fmt.Errorf("kavach: explore climb replay (%s, %s) returned nil result", c.fixture, c.mutation)
				}
				suppressedPerRun[i] = evaluateExploreResult(res, c.journal, c.retryDomain, declRules, sinks, ignoreFieldsBySink, c.evalBaseline, c.fixture)
				results[i] = res
				return nil
			}); err != nil {
				return nil, err
			}

			for i, c := range batch {
				if c.hops > climbStats.MaxHopsReached {
					climbStats.MaxHopsReached = c.hops
				}
				fb, passed, err := processOutcome(c, results[i], suppressedPerRun[i], true)
				if err != nil {
					return nil, err
				}
				if !passed {
					pool.Revise()
					continue
				}
				if fb.Valid && fb.Score > climbStats.BestScore {
					climbStats.BestScore = fb.Score
				}
				if pool.Useful(fb) && c.hops < maxHops {
					pool.Invest(climbSeed{
						journal:       c.journal,
						fixture:       c.fixture,
						kind:          c.kind,
						hops:          c.hops,
						mutation:      c.mutation,
						retryDomain:   c.retryDomain,
						baseIdx:       c.baseIdx,
						basePrefixLen: c.basePrefixLen,
						evalBaseline:  c.evalBaseline,
					}, fb)
					climbStats.SeedsInvested++
				} else {
					pool.Revise()
				}
			}
		}
		report.Climb = climbStats
	}

	// Run opt-in metamorphic rules once over workJournals when present.
	var metaInconclusive []InformationalFinding
	var metaRules []kconfig.InvariantRule
	for _, r := range declRules {
		if kconfig.IsMetamorphicKind(r.Kind) {
			metaRules = append(metaRules, r)
		}
	}
	if len(metaRules) > 0 {
		fixtureNames := make([]string, len(workJournals))
		for i := range workJournals {
			fixtureNames[i] = fixtureNameFor(i)
		}
		metaReplayFn := replayFn
		if opts.Coverage != nil {
			metaReplayFn = func(mj *journal.Journal) (*Result, error) {
				r, mErr := replayFn(mj)
				if r != nil {
					_ = opts.Coverage.Novelty(r.Coverage)
				}
				return r, mErr
			}
		}
		metaRep, err := CheckMetamorphic(workJournals, fixtureNames, metaReplayFn, metaRules)
		if err != nil {
			return nil, fmt.Errorf("kavach: metamorphic check: %w", err)
		}
		violCountByRule := map[string]int{}
		firstViolByRule := map[string]MetamorphicViolation{}
		for _, v := range metaRep.Violations {
			violCountByRule[v.Rule]++
			if _, exists := firstViolByRule[v.Rule]; !exists {
				firstViolByRule[v.Rule] = v
			}
			report.TotalFailures++
			sig := fmt.Sprintf("metamorphic(%s): %s", v.Rule, NormalizeSignatureText(v.Detail))
			if idx, dup := seenSigs[sig]; dup {
				report.Findings[idx].HitCount++
				continue
			}
			origSteps := 0
			if v.Journal != nil {
				if _, _, vs, vErr := variantSource(v.Journal); vErr == nil {
					origSteps = len(vs)
				}
			}
			status := FindingStatusNew
			reason := ""
			if r, ok := matchKnown(sig, v.Fixture); ok {
				status = FindingStatusPreExisting
				reason = r
				report.PreExisting++
			} else {
				report.NewFindings++
				report.Passed = false
			}
			id := fmt.Sprintf("finding-%02d", len(report.Findings)+1)
			f := ExploreFinding{
				ID:            id,
				Signature:     sig,
				Status:        status,
				Reason:        reason,
				Fixture:       v.Fixture,
				Mutation:      v.Transform,
				Kind:          "metamorphic",
				Failure:       sig,
				Verdict:       fmt.Sprintf("metamorphic(%s)", v.Rule),
				Detail:        v.Detail,
				HitCount:      1,
				OriginalSteps: origSteps,
				ShrunkSteps:   origSteps,
				Journal:       v.Journal,
			}
			seenSigs[sig] = len(report.Findings)
			report.Findings = append(report.Findings, f)
		}
		incCountByRule := map[string]int{}
		for _, inf := range metaRep.Inconclusive {
			if inf.Rule != "" {
				incCountByRule[inf.Rule] += max(1, inf.Count)
			}
		}
		metaInconclusive = append(metaInconclusive, metaRep.Inconclusive...)
		for _, r := range metaRules {
			st := aggStats.byKey[r.Name]
			if st == nil {
				continue
			}
			if vc := violCountByRule[r.Name]; vc > 0 {
				st.Status = InvariantStatusViolated
				st.Cases = vc
				st.Detail = firstViolByRule[r.Name].Detail
			} else if ic := incCountByRule[r.Name]; ic > 0 {
				st.Status = InvariantStatusHolds
				st.Cases = ic
				st.Detail = ""
			} else if metaRep.Checked > 0 {
				st.Status = InvariantStatusHolds
				st.Cases = metaRep.Checked
				st.Detail = ""
			}
		}
	}

	// Step 3: Identify any known findings that were not observed (fixed).
	if knownFile != nil {
		scannedSet := map[string]bool{}
		for i := range workJournals {
			n := fixtureNameFor(i)
			scannedSet[n] = true
			scannedSet[filepath.Base(n)] = true
		}
		for i, kf := range knownFile.Findings {
			if matchedKnown[i] {
				continue
			}
			if kf.Fixture != "" && len(opts.FixtureNames) > 0 && !scannedSet[kf.Fixture] && !scannedSet[filepath.Base(kf.Fixture)] {
				continue
			}
			report.Fixed = append(report.Fixed, ExploreFinding{
				ID:        fmt.Sprintf("fixed-%02d", len(report.Fixed)+1),
				Signature: kf.Signature,
				Status:    FindingStatusFixed,
				Reason:    kf.Reason,
				Fixture:   kf.Fixture,
			})
		}
	}

	report.Informational, report.SuppressedDuplicates = infoAgg.finalize()
	if len(metaInconclusive) > 0 {
		report.Informational = append(report.Informational, metaInconclusive...)
	}
	report.UniqueFindings = len(report.Findings)
	report.FixedFindings = len(report.Fixed)
	report.InvariantStats = aggStats.finalize()
	report.Warnings = appendUniqueWarnings(report.Warnings, evaluateExploreHealth(report, health)...)
	if opts.Coverage != nil {
		sum := opts.Coverage.Summary()
		report.Coverage = &sum
		report.UncoveredHandlers = opts.Coverage.Uncovered(0)
		for _, w := range opts.Coverage.Warnings() {
			report.Warnings = appendUniqueWarnings(report.Warnings, Warning{
				Code:    "coverage_warning",
				Message: w,
			})
		}
	}
	report.Summary = fmt.Sprintf("%d schedule(s) across %d capsule(s): %d unique finding(s) (%d new, %d pre-existing, %d fixed)",
		report.SchedulesRun, report.CapsulesScanned, report.UniqueFindings, report.NewFindings, report.PreExisting, report.FixedFindings)
	if report.SuppressedDuplicates > 0 {
		report.Summary += fmt.Sprintf(", %d suppressed idempotent duplicate(s)", report.SuppressedDuplicates)
	}
	return report, nil
}

func buildExploreStreams(j *journal.Journal, fxName string, origSteps []*step, excluded map[string]bool, budget int, rng *rand.Rand) [][]exploreCandidate {
	return buildExploreStreamsWithOpts(j, fxName, origSteps, excluded, budget, rng, true, false)
}

func buildExploreStreamsWithOpts(j *journal.Journal, fxName string, origSteps []*step, excluded map[string]bool, budget int, rng *rand.Rand, includeCompound, keepPerKindTail bool) [][]exploreCandidate {
	if len(origSteps) == 0 {
		return nil
	}
	snap, env, _, err := variantSource(j)
	if err != nil {
		return nil
	}

	var streams [][]exploreCandidate

	// If j already carries a failure marker, include standard incident variants
	// with ambiguous-commit and stale-read fault injection enabled.
	hasMarker := false
	for _, st := range origSteps {
		if st.marker != nil {
			hasMarker = true
			break
		}
	}
	if hasMarker {
		if ivs, err := VariantsWithOptions(j, VariantOptions{
			ExcludeKinds:           excludedKeysSlice(excluded),
			IncludeAmbiguousCommit: true,
			IncludeStaleReads:      true,
		}); err == nil && len(ivs) > 0 {
			var incStream []exploreCandidate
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
					for si, st := range origSteps {
						if st.marker != nil {
							mutIdx = si
							break
						}
					}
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
			if len(incStream) > 0 {
				streams = append(streams, incStream)
			}
		}
	}

	// Transport-aware consumer-loop batch_commit_advance stream (Variants A, B, C).
	// Enabled by default; opt-out via --without batch_commit_advance.
	if !excluded[KindBatchCommitAdvance] {
		if bcaBundles, err := batchCommitAdvanceBundlesWithOptions(j, max(budget, MaxCandidates), FaultVariantOptions{
			ExcludeKinds: excludedKeysSlice(excluded),
		}); err == nil && len(bcaBundles) > 0 {
			var bcaStream []exploreCandidate
			for _, b := range bcaBundles {
				_, _, vsteps, _ := variantSource(b.journal)
				mut := b.journal.Header.Meta.Variant.Mutation
				bcaStream = append(bcaStream, exploreCandidate{
					fixture:        fxName,
					journal:        b.journal,
					kind:           KindBatchCommitAdvance,
					retryDomain:    b.retryDomain,
					mutation:       mut,
					stepsCount:     len(vsteps),
					evalBaseline:   b.baseline,
					shrinkBaseline: b.baseline,
					basePrefixLen:  len(origSteps),
					mutatedStepIdx: -1,
				})
			}
			if len(bcaStream) > 0 {
				streams = append(streams, bcaStream)
			}
		}
	}

	// Schrodinger paired pre-commit / post-commit outbound HTTP/RPC fault stream.
	// Enabled by default; opt-out via --without schrodinger.
	if !excluded[KindSchrodingerFault] {
		if schBundles, err := schrodingerFaultBundlesWithOptions(j, max(budget, MaxCandidates), FaultVariantOptions{
			ExcludeKinds: excludedKeysSlice(excluded),
		}); err == nil && len(schBundles) > 0 {
			var schStream []exploreCandidate
			for _, b := range schBundles {
				_, _, vsteps, _ := variantSource(b.journal)
				mut := b.journal.Header.Meta.Variant.Mutation
				schStream = append(schStream, exploreCandidate{
					fixture:        fxName,
					journal:        b.journal,
					kind:           KindSchrodingerFault,
					retryDomain:    RetryDomainInProcess,
					mutation:       mut,
					stepsCount:     len(vsteps),
					evalBaseline:   b.baseline,
					shrinkBaseline: b.baseline,
					basePrefixLen:  len(origSteps),
					mutatedStepIdx: -1,
				})
			}
			if len(schStream) > 0 {
				streams = append(streams, schStream)
			}
		}
	}

	// Gateway fault stream (includes primary/double/alt faults, clock+fault,
	// history-drop+fault, field+fault, ambiguous-commit, and stale reads),
	// keeping trailing steps intact for full-trace invariants.
	if !excluded[KindGatewayFault] {
		bundles, err := baselineFaultBundlesWithOptions(j, max(budget, MaxCandidates), FaultVariantOptions{
			ExcludeKinds:           excludedKeysSlice(excluded),
			IncludeAmbiguousCommit: true,
			IncludeStaleReads:      true,
		})
		if err == nil && len(bundles) > 0 {
			var gwCore, gwAmbStale []exploreCandidate
			for _, b := range bundles {
				_, _, vsteps, _ := variantSource(b.journal)
				mut := b.journal.Header.Meta.Variant.Mutation
				ec := exploreCandidate{
					fixture:        fxName,
					journal:        b.journal,
					kind:           KindGatewayFault,
					retryDomain:    RetryDomainInProcess,
					mutation:       mut,
					stepsCount:     len(vsteps),
					evalBaseline:   b.baseline,
					shrinkBaseline: b.baseline,
					basePrefixLen:  len(origSteps),
					mutatedStepIdx: -1,
				}
				if strings.Contains(mut, "ambiguous-commit") || strings.Contains(mut, staleReadMutationTag) {
					gwAmbStale = append(gwAmbStale, ec)
				} else {
					gwCore = append(gwCore, ec)
				}
			}
			if len(gwCore) > 0 {
				streams = append(streams, gwCore)
			}
			if len(gwAmbStale) > 0 {
				streams = append(streams, gwAmbStale)
			}
		}
	}

	// Per-kind streams across all steps (from last step backward, interleaved).
	origBase := make([]vstep, len(origSteps))
	for i, st := range origSteps {
		origBase[i] = vstep{input: st.input.Clone(), reads: cloneRecordsSlice(st.reads)}
	}
	perKind := map[string][]exploreCandidate{}
	kindOrder := []string{KindClock, KindDuplicate, KindDrop, KindMove, KindField, KindPair}

	fopts := FaultVariantOptions{
		ExcludeKinds:           excludedKeysSlice(excluded),
		IncludeAmbiguousCommit: true,
		IncludeStaleReads:      true,
	}
	for k := len(origSteps) - 1; k >= 0; k-- {
		classes, activeKinds := candidatesFiltered(origSteps, k, mutationOpts{signPreserving: false}, excluded, fopts)
		prefixBase := computeStepBaseline(origSteps, 0, k+1, -1)
		for ci, kind := range activeKinds {
			if kind == KindGatewayFault {
				continue // already covered with full tail above
			}
			cands := classes[ci]
			if len(cands) == 0 {
				continue
			}
			var evalBase map[string]int
			if kind == KindClock || kind == KindDuplicate || kind == KindMove {
				evalBase = prefixBase
			}
			for _, c := range cands {
				if (kind == KindField || kind == KindPair) && k < len(c.steps) && introducesCrossStepKeyCollision(origBase, k, c.steps[k].input.Data) {
					continue
				}
				steps := c.steps
				baseLen := k + 1
				if keepPerKindTail && k < len(origBase)-1 {
					if kind == KindClock && !strings.HasPrefix(c.mutation, "failing step clock") && !strings.HasPrefix(c.mutation, "backward NTP") && !strings.HasPrefix(c.mutation, "intra-step clock") {
						// Full-trace clock shifts are already emitted at k == len(origBase)-1.
						continue
					}
					tail := make([]vstep, len(origBase)-1-k)
					for ti, ts := range origBase[k+1:] {
						tail[ti] = vstep{input: ts.input.Clone(), reads: cloneRecordsSlice(ts.reads)}
					}
					steps = append(cloneSteps(c.steps), tail...)
					baseLen = len(origBase)
				}
				mutIdx := -1
				if kind == KindField {
					mutIdx = k
				}
				info := journal.Variant{
					ID:       len(perKind[kind]) + 1,
					Mutation: c.mutation,
					Kind:     kind,
				}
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

	for _, kind := range kindOrder {
		if cs := perKind[kind]; len(cs) > 0 {
			streams = append(streams, cs)
		}
	}

	// Seeded compound schedules combining multiple fault classes (e.g., clock
	// skew + duplicate/drop/field/gateway fault) so seed variations explore
	// multi-fault interactions deterministically.
	if includeCompound {
		if compound := buildSeededCompoundCandidates(j, fxName, snap, env, origSteps, perKind, excluded, budget, rng); len(compound) > 0 {
			for ci := range compound {
				compound[ci].basePrefixLen = len(origSteps)
				compound[ci].mutatedStepIdx = -1
			}
			streams = append(streams, compound)
		}
	}

	return streams
}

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
	streams       [][]exploreCandidate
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
		return Feedback{
			Valid: true,
			Score: ratio,
		}
	default: // TargetNovelty
		newCount := 0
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
		newCount += covNovelty
		return Feedback{
			Valid: true,
			Score: float64(newCount),
		}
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
	baseSteps := base.stepsSlice(basePrefixLen)
	baseWork, baseTargets := countWorkAndTargets(baseSteps)
	var runTargets map[string]int
	runWork, runTargets = countWorkAndTargets(res.Steps)

	if runWork == 0 && baseWork == 0 {
		return 0, 0, 0, "", 0, 0
	}
	denom := baseWork
	if denom < 1 {
		denom = 1
	}
	ratio = float64(runWork) / float64(denom)

	bestDelta := -1
	bestTargetRatio := -1.0
	for tgt, rc := range runTargets {
		bc := baseTargets[tgt]
		delta := rc - bc
		bDenom := bc
		if bDenom < 1 {
			bDenom = 1
		}
		tRatio := float64(rc) / float64(bDenom)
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

func buildSeededCompoundCandidates(
	j *journal.Journal,
	fxName string,
	snap, env *journal.Record,
	origSteps []*step,
	perKind map[string][]exploreCandidate,
	excluded map[string]bool,
	budget int,
	rng *rand.Rand,
) []exploreCandidate {
	if rng == nil || len(origSteps) == 0 {
		return nil
	}
	maxCompound := max(4, budget/4)
	if maxCompound > 24 {
		maxCompound = 24
	}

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
			clocks := clockShifts(base[:k+1], k)
			if len(clocks) > 0 {
				pick := clocks[rng.Intn(len(clocks))]
				for i := 0; i <= k && i < len(pick.steps); i++ {
					base[i].reads = pick.steps[i].reads
				}
				parts = append(parts, pick.mutation)
			}
		}

		// 2. Optional field perturbation on step k (or drop/dup on earlier step).
		appliedSecond := false
		appliedDuplicate := false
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
			dups := duplicates(base[:k+1], k)
			if len(dups) > 0 {
				pick := dups[rng.Intn(len(dups))]
				tail := cloneSteps(base[k+1:])
				base = append(cloneSteps(pick.steps), tail...)
				parts = append(parts, pick.mutation)
				appliedSecond = true
				appliedDuplicate = true
			}
		}
		if !appliedSecond && !excluded[KindDrop] && k > 0 {
			dropIdx := rng.Intn(k)
			parts = append(parts, fmt.Sprintf("input seq %d dropped", base[dropIdx].input.Seq))
			base = append(cloneSteps(base[:dropIdx]), base[dropIdx+1:]...)
			appliedSecond = true
		}

		// 3. Optional gateway fault on a step with gateway calls. Skip when a
		// broker duplicate was already injected so broker_duplicate and
		// in_process_retry domains stay cleanly separated.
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
					faulted := vstep{
						input:    base[si].input.Clone(),
						reads:    cloneReadsWithFault(base[si].reads, ri, errMsg),
						incident: false,
					}
					retry := vstep{
						input:    base[si].input.Clone(),
						reads:    cloneReadsShiftClock(base[si].reads, 100*time.Millisecond),
						incident: true,
					}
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
		kind := "compound"
		if appliedGatewayFault {
			kind = KindGatewayFault
		}
		desc := "seeded compound: " + strings.Join(parts, " + ")
		info := journal.Variant{
			ID:       n + 1,
			Mutation: desc,
			Kind:     kind,
		}
		vj := buildVariant(j.Header.Meta, snap, env, base, info)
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

func interleaveExploreCandidates(streams [][]exploreCandidate, budget int) []exploreCandidate {
	if budget <= 0 || len(streams) == 0 {
		return nil
	}
	out := make([]exploreCandidate, 0, budget)
	for round := 0; len(out) < budget; round++ {
		added := false
		for _, st := range streams {
			if round < len(st) && len(out) < budget {
				cand := st[round]
				if cand.journal != nil && cand.journal.Header.Meta.Variant != nil {
					// Copy Meta.Variant ID sequentially for clean numbering.
					cj := *cand.journal
					meta := cj.Header.Meta
					vcopy := *meta.Variant
					vcopy.ID = len(out) + 1
					meta.Variant = &vcopy
					cj.Header.Meta = meta
					cand.journal = &cj
				}
				out = append(out, cand)
				added = true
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
	for _, k := range kinds {
		if m[k] {
			out = append(out, k)
		}
	}
	for k := range m {
		known := false
		for _, std := range kinds {
			if k == std {
				known = true
				break
			}
		}
		if !known {
			out = append(out, k)
		}
	}
	return out
}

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
		agg.order = append(agg.order, r.Name)
		agg.byKey[r.Name] = &InvariantStat{
			Name:   r.Name,
			Kind:   r.Kind,
			Status: InvariantStatusVacuous,
		}
		if r.Kind == kconfig.KindSometimes {
			agg.byKey[r.Name].Status = InvariantStatusNotExercised
		}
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
		if st.Status == InvariantStatusViolated {
			out = append(out, st)
			continue
		}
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
		out = append(out, st)
	}
	return out
}

// --- Domain-scoped invariant evaluation & sink idempotency suppression ---

func resolveExploreInvariants(path string, inline []kconfig.InvariantRule, inlineSinks map[string]kconfig.SinkSpec) ([]kconfig.InvariantRule, map[string]kconfig.SinkSpec, error) {
	var rules []kconfig.InvariantRule
	var sinks map[string]kconfig.SinkSpec
	if path != "" {
		f, err := kconfig.LoadInvariants(path)
		if err != nil {
			return nil, nil, fmt.Errorf("kavach: loading invariants %s: %w", path, err)
		}
		rules = append(rules, f.Invariants...)
		if len(f.Sinks) > 0 {
			sinks = make(map[string]kconfig.SinkSpec, len(f.Sinks))
			for k, v := range f.Sinks {
				sinks[k] = v
			}
		}
	}
	for i, r := range inline {
		if err := r.Validate(); err != nil {
			return nil, nil, fmt.Errorf("kavach: inline invariant[%d]: %w", i, err)
		}
		rules = append(rules, r)
	}
	if len(inlineSinks) > 0 {
		if sinks == nil {
			sinks = make(map[string]kconfig.SinkSpec, len(inlineSinks))
		}
		for k, v := range inlineSinks {
			if err := v.Validate(); err != nil {
				return nil, nil, fmt.Errorf("kavach: inline sink %q: %w", k, err)
			}
			sinks[k] = v
		}
	}
	return rules, sinks, nil
}

func collectSinkIgnoreFields(rules []kconfig.InvariantRule) map[string][]string {
	return CollectIgnoreFieldsBySink(rules)
}

// evaluateExploreResult applies domain-scoped declarative invariants and
// sink-idempotency semantics (v0.5 Section 5.1) to one explored schedule run:
//   - In rebalance_redelivery / broker_duplicate, divergent duplicate payloads
//     on any idempotent: true sink ALWAYS fail hard as non_idempotent_duplicate.
//   - In rebalance_redelivery / broker_duplicate, identical-payload duplicate
//     emits on idempotent: true sinks downgrade at_most_once_emit violations to
//     InformationalFinding entries rather than hard findings.
//   - In in_process_retry, retry_scope: in_process / all duplicates fail hard.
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
	if isRedeliveryDomain && len(effectiveSinks) > 0 && res.Status != StatusInvariantViolated && res.Status != StatusNondeterministic {
		if divs := CheckSinkPayloadConsistency(effectiveSinks, res.Steps, ignoreFieldsBySink); len(divs) > 0 {
			d := divs[0]
			res.Invariant = KindNonIdempotentDuplicate
			res.set(StatusInvariantViolated, d.SecondSeq, d.Detail)
			return nil
		}
	}

	var activeRules []kconfig.InvariantRule
	var suppressibleRules []kconfig.InvariantRule
	if isRedeliveryDomain && len(sinks) > 0 {
		for _, r := range declRules {
			if r.Kind == kconfig.KindAtMostOnceEmit && r.EffectiveRetryScope() == kconfig.RetryScopeAll {
				idempSinks, nonIdempSinks := splitRuleSinksByIdempotency(r, sinks)
				if len(idempSinks) > 0 {
					sr := r
					sr.Sink = ""
					sr.Sinks = idempSinks
					suppressibleRules = append(suppressibleRules, sr)
					if len(nonIdempSinks) > 0 {
						ar := r
						ar.Sink = ""
						ar.Sinks = nonIdempSinks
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

	// Spec §5.1: divergent duplicate payloads on an idempotent: true sink
	// ALWAYS fail hard as non_idempotent_duplicate across all retry domains
	// (including in_process_retry and clean baseline runs where only sinks:
	// metadata is declared).
	if !isRedeliveryDomain && len(effectiveSinks) > 0 && res.Passed() {
		if divs := CheckSinkPayloadConsistency(effectiveSinks, res.Steps, ignoreFieldsBySink); len(divs) > 0 {
			d := divs[0]
			res.Invariant = KindNonIdempotentDuplicate
			res.set(StatusInvariantViolated, d.SecondSeq, d.Detail)
			return nil
		}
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
		if r.Key == "" {
			continue
		}
		if r.Kind != kconfig.KindAtMostOnceEmit && r.Kind != kconfig.KindAtLeastOnceEmit {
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

	type dupTrack struct {
		canonical string
		dups      int
		dedupKey  string
	}
	seen := map[string]*dupTrack{}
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
			if prev, exists := seen[ck]; exists {
				if prev.canonical == canon {
					prev.dups++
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
				dk := spec.DedupKey
				if dk == "" {
					dk = keyLabel
				}
				seen[ck] = &dupTrack{canonical: canon, dedupKey: dk}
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
		msg := fmt.Sprintf("suppressed %d identical-payload duplicate emit(s) on idempotent sink %q in %s domain", cnt, sink, domain)
		if dk != "" {
			msg += fmt.Sprintf(" (dedup_key %s)", dk)
		}
		out = append(out, InformationalFinding{
			Code:        InformationalSuppressedDuplicate,
			Sink:        sink,
			Rule:        ruleName,
			RetryDomain: domain,
			DedupKey:    dk,
			Count:       cnt,
			Fixture:     fixture,
			Message:     msg,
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
		existing.Message = fmt.Sprintf("suppressed %d identical-payload duplicate emit(s) on idempotent sink %q in %s domain", existing.Count, existing.Sink, existing.RetryDomain)
		if existing.DedupKey != "" {
			existing.Message += fmt.Sprintf(" (dedup_key %s)", existing.DedupKey)
		}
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
