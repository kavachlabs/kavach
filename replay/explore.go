package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"regexp"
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

// Kinds of findings that no single mutation kind causes.
const (
	kindBaseline    = "baseline"
	kindCompound    = "compound"
	kindMetamorphic = "metamorphic"
)

// findingKey identifies a finding: its failure signature and mutation kind.
type findingKey struct{ sig, kind string }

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
	Budget            int
	Seed              int64
	ExcludeKinds      []string
	InvariantsPath    string
	Invariants        []kconfig.InvariantRule
	Sinks             map[string]kconfig.SinkSpec
	KnownFindingsPath string
	KnownFindings     *kconfig.KnownFindingsFile
	NoShrink          bool
	ShrinkFields      bool
	Parallel          int
	FixtureNames      []string
	RebaseTimestamps  bool
	Now               func() time.Time
	Climb             bool
	ClimbBudget       int
	Target            string
	Pool              string
	Energy            int
	MaxHops           int
	MaxAmplification  float64
	Coverage          *CoverageCollector
	Causality         bool
	CausalityOptions  CausalityOptions
	// Vocab and VocabAddFields optionally seed field/pair exploration schedules
	// with deterministically extracted AST domain literals and optional fields.
	Vocab          map[string][]json.RawMessage
	VocabAddFields map[string]json.RawMessage
	// FaultTargets optionally prioritizes specific (gateway, op_index) seam calls
	// discovered by cross-hop AST transaction analysis ahead of uniform order.
	FaultTargets []ExploreFaultTarget
}

// ExploreFaultTarget describes a statically identified non-atomic gateway seam.
type ExploreFaultTarget struct {
	Entrypoint     string `json:"entrypoint,omitempty"`
	Gateway        string `json:"gateway"`
	GatewayOpIndex int    `json:"gateway_op_index,omitempty"`
	SeamKind       string `json:"seam_kind,omitempty"`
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
	SchedulesSkipped     int                    `json:"schedules_skipped,omitempty"` // repeats of another schedule, or of a seed or its beginning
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
	return strings.TrimSpace(sigSpaceRE.ReplaceAllString(s, " "))
}

// FailureSignature computes a normalized, deduplication-ready failure signature
// for a non-passing replay Result, or "" if res passed.
func FailureSignature(res *Result) string {
	if res == nil || res.Passed() {
		return ""
	}
	if res.Status == StatusStillFailing {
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
	}
	if res.Status == StatusInvariantViolated {
		name := res.Invariant
		if name == "" {
			name = "unknown"
		}
		if res.Detail != "" {
			return fmt.Sprintf("invariant(%s): %s", name, NormalizeSignatureText(res.Detail))
		}
		return fmt.Sprintf("invariant(%s)", name)
	}
	prefix := string(res.Status)
	if res.Detail != "" {
		return prefix + ": " + NormalizeSignatureText(res.Detail)
	}
	return prefix
}

// Explore runs single-build proactive exploration in process using newHandler.
func Explore(journals []*journal.Journal, newHandler func() kavach.Handler, opts ExploreOptions) (*ExploreReport, error) {
	ropts := Options{Now: opts.Now}
	return ExploreWith(journals, func(j *journal.Journal) (*Result, error) {
		return RunWith(j, newHandler, ropts)
	}, opts)
}

type exploreRunner struct {
	opts               ExploreOptions
	replayFn           ReplayFunc
	declRules          []kconfig.InvariantRule
	sinks              map[string]kconfig.SinkSpec
	ignoreFieldsBySink map[string][]string
	knownFile          *kconfig.KnownFindingsFile
	workJournals       []*journal.Journal
	exploreNow         time.Time
	budget             int
	climbBudget        int
	seed               int64
	target             string
	poolKind           string
	energy             int
	maxHops            int
	excluded           map[string]bool
	rng                *rand.Rand

	report        *ExploreReport
	baselines     []exploreBaseline
	seenTimelines map[string]bool
	schedules     *scheduleSet
	health        *exploreHealthTracker
	aggStats      *invariantStatAggregator
	infoAgg       *informationalAggregator
	seenSigs      map[findingKey]int
	// unreadableBatches holds the topics whose kafka-batch inputs the host
	// cannot read (see checkBatchFormat).
	unreadableBatches map[string]bool
	matchedKnown      map[int]bool
}

// ExploreWith probes a single build across seeded fault, clock, ordering,
// batch-commit, and boundary field schedules derived from journals,
// deduplicating failures by normalized FailureSignature and mutation kind, applying domain-scoped
// sink idempotency semantics, classifying findings against known-findings.yaml,
// and ddmin-shrinking unique findings unless opts.NoShrink is true.
func ExploreWith(journals []*journal.Journal, replayFn ReplayFunc, opts ExploreOptions) (*ExploreReport, error) {
	er, err := newExploreRunner(journals, replayFn, opts)
	if err != nil {
		return nil, err
	}
	return er.run()
}

func newExploreRunner(journals []*journal.Journal, replayFn ReplayFunc, opts ExploreOptions) (*exploreRunner, error) {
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

	declRules, sinks, err := resolveInvariantsAndSinks(opts.InvariantsPath, opts.Invariants, opts.Sinks)
	if err != nil {
		return nil, err
	}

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

	return &exploreRunner{
		opts:               opts,
		replayFn:           replayFn,
		declRules:          declRules,
		sinks:              sinks,
		ignoreFieldsBySink: CollectIgnoreFieldsBySink(declRules),
		knownFile:          knownFile,
		workJournals:       workJournals,
		exploreNow:         exploreNow,
		budget:             budget,
		climbBudget:        climbBudget,
		seed:               seed,
		target:             target,
		poolKind:           poolKind,
		energy:             energy,
		maxHops:            maxHops,
		excluded:           excludedKindSet(opts.ExcludeKinds),
		rng:                rand.New(rand.NewSource(seed)),
		report: &ExploreReport{
			Seed:            seed,
			Budget:          budget,
			CapsulesScanned: len(workJournals),
			Passed:          true,
			Findings:        []ExploreFinding{},
			ExcludeKinds:    append([]string(nil), opts.ExcludeKinds...),
		},
		baselines:     make([]exploreBaseline, len(workJournals)),
		seenTimelines: make(map[string]bool),
		schedules:     newScheduleSet(),
		health:        &exploreHealthTracker{},
		aggStats:      newInvariantStatAggregator(declRules),
		infoAgg:       newInformationalAggregator(),
		seenSigs:      map[findingKey]int{},
		matchedKnown:  map[int]bool{},
	}, nil
}

func (er *exploreRunner) fixtureNameFor(i int) string {
	if i < len(er.opts.FixtureNames) && er.opts.FixtureNames[i] != "" {
		return er.opts.FixtureNames[i]
	}
	if er.workJournals[i].Header.Meta.Service != "" {
		return er.workJournals[i].Header.Meta.Service
	}
	return fmt.Sprintf("capsule-%d", i+1)
}

func (er *exploreRunner) run() (*ExploreReport, error) {
	// Step 1: Run clean baseline replays and gather per-journal candidate streams.
	var streams [][]exploreCandidate
	for ji, j := range er.workJournals {
		fxName := er.fixtureNameFor(ji)
		baseBaseline := baselineForJournal(j)
		baseRes, err := er.replayFn(j)
		if err != nil {
			return nil, fmt.Errorf("kavach: baseline replay (%s): %w", fxName, err)
		}
		if baseRes == nil {
			return nil, fmt.Errorf("kavach: baseline replay (%s) returned nil result", fxName)
		}
		er.observeWarnings(j, baseRes)
		_ = evaluateExploreResult(baseRes, j, "", er.declRules, er.sinks, er.ignoreFieldsBySink, baseBaseline, fxName)
		er.aggStats.observe(baseRes.InvariantStats)

		_, _, origSteps, err := variantSource(j)
		if err != nil {
			return nil, fmt.Errorf("kavach: parse %s: %w", fxName, err)
		}
		er.baselines[ji] = newExploreBaseline(baseRes, baseBaseline, len(origSteps))
		if er.opts.Coverage != nil {
			_ = er.opts.Coverage.Novelty(baseRes.Coverage)
		}
		if er.opts.Climb && er.target == TargetNovelty {
			seedBaselineTimelines(er.seenTimelines, baseRes)
		}
		if !baseRes.Passed() {
			er.recordFailureWithSig(exploreCandidate{
				fixture:        fxName,
				journal:        j,
				kind:           kindBaseline,
				mutation:       "clean baseline replay",
				stepsCount:     len(origSteps),
				evalBaseline:   baseBaseline,
				shrinkBaseline: baseBaseline,
				baseIdx:        ji,
				basePrefixLen:  len(origSteps),
				mutatedStepIdx: -1,
			}, baseRes, "")
		}

		jStreams := buildExploreStreamsWithOpts(j, fxName, origSteps, er.excluded, er.budget, er.rng, true, false, exploreStreamExtras{
			vocab:          er.opts.Vocab,
			vocabAddFields: er.opts.VocabAddFields,
			faultTargets:   er.opts.FaultTargets,
		})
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

	if err := er.checkBatchFormat(streams); err != nil {
		return nil, err
	}
	streams = er.dropUnreadableBatches(streams)

	// Step 2: Phase 1 interleaved exploration up to budget.
	var phase1Seeds []scoredClimbSeed
	for _, j := range er.workJournals {
		er.schedules.addSeed(j)
	}
	schedule := interleaveExploreCandidates(streams, er.budget, er.schedules)
	er.report.SchedulesRun = len(schedule)

	if len(schedule) > 0 {
		for i := range schedule {
			if schedule[i].retryDomain == "" {
				schedule[i].retryDomain = inferScheduleRetryDomain(schedule[i].kind, schedule[i].mutation, schedule[i].journal)
			}
		}
		results, suppressedPerRun, err := er.runCandidateBatch(schedule, "explore replay")
		if err != nil {
			return nil, err
		}
		for i, c := range schedule {
			fb, passed := er.processOutcome(c, results[i], suppressedPerRun[i], false)
			if er.opts.Climb && passed && fb.Valid && fb.Score > 0 {
				phase1Seeds = append(phase1Seeds, scoredClimbSeed{seed: climbSeedFromCandidate(c, 1), fb: fb})
			}
		}
	}

	// Phase 2: SeedPool hill climbing.
	if er.opts.Climb {
		if err := er.runClimbPhase(phase1Seeds); err != nil {
			return nil, err
		}
	}

	// Opt-in metamorphic rules.
	metaInconclusive, err := er.runMetamorphicPhase()
	if err != nil {
		return nil, err
	}

	er.report.SchedulesSkipped = er.schedules.skipped

	// Step 3: Finalize fixed known findings, stats, warnings, coverage, and summary.
	er.collectFixedKnownFindings()
	er.report.Informational, er.report.SuppressedDuplicates = er.infoAgg.finalize()
	if len(metaInconclusive) > 0 {
		er.report.Informational = append(er.report.Informational, metaInconclusive...)
	}
	er.report.UniqueFindings = len(er.report.Findings)
	er.report.FixedFindings = len(er.report.Fixed)
	er.report.InvariantStats = er.aggStats.finalize()
	er.report.Warnings = appendUniqueWarnings(er.report.Warnings, evaluateExploreHealth(er.report, er.health)...)
	if er.opts.Coverage != nil {
		sum := er.opts.Coverage.Summary()
		er.report.Coverage = &sum
		er.report.UncoveredHandlers = er.opts.Coverage.Uncovered(0)
		for _, w := range er.opts.Coverage.Warnings() {
			er.report.Warnings = appendUniqueWarnings(er.report.Warnings, Warning{Code: "coverage_warning", Message: w})
		}
	}
	er.report.Summary = fmt.Sprintf("%d schedule(s) across %d capsule(s): %d unique finding(s) (%d new, %d pre-existing, %d fixed)",
		er.report.SchedulesRun, er.report.CapsulesScanned, er.report.UniqueFindings, er.report.NewFindings, er.report.PreExisting, er.report.FixedFindings)
	if er.report.SchedulesSkipped > 0 {
		er.report.Summary += fmt.Sprintf(", %d repeated schedule(s) skipped", er.report.SchedulesSkipped)
	}
	if er.report.SuppressedDuplicates > 0 {
		er.report.Summary += fmt.Sprintf(", %d suppressed idempotent duplicate(s)", er.report.SuppressedDuplicates)
	}
	return er.report, nil
}

func (er *exploreRunner) observeWarnings(j *journal.Journal, res *Result) {
	er.report.Warnings = appendUniqueWarnings(er.report.Warnings, res.Warnings...)
	if er.opts.Now != nil {
		er.report.Warnings = appendUniqueWarnings(er.report.Warnings, detectResultClockRot(j, res, er.exploreNow)...)
	}
}

func (er *exploreRunner) runCandidateBatch(batch []exploreCandidate, label string) ([]*Result, [][]InformationalFinding, error) {
	results := make([]*Result, len(batch))
	suppressed := make([][]InformationalFinding, len(batch))
	err := parallel(len(batch), er.opts.Parallel, func(i int) error {
		c := batch[i]
		res, rErr := er.replayFn(c.journal)
		if rErr != nil {
			return fmt.Errorf("kavach: %s (%s, %s): %w", label, c.fixture, c.mutation, rErr)
		}
		if res == nil {
			return fmt.Errorf("kavach: %s (%s, %s) returned nil result", label, c.fixture, c.mutation)
		}
		suppressed[i] = evaluateExploreResult(res, c.journal, c.retryDomain, er.declRules, er.sinks, er.ignoreFieldsBySink, c.evalBaseline, c.fixture)
		results[i] = res
		return nil
	})
	return results, suppressed, err
}

func (er *exploreRunner) wrapReplayForDomain(cand exploreCandidate) ReplayFunc {
	return func(cj *journal.Journal) (*Result, error) {
		r, rErr := er.replayFn(cj)
		if rErr != nil || r == nil {
			return r, rErr
		}
		_ = evaluateExploreResult(r, cj, cand.retryDomain, er.declRules, er.sinks, er.ignoreFieldsBySink, cand.shrinkBaseline, cand.fixture)
		return r, nil
	}
}

func (er *exploreRunner) matchKnown(sig, fixture string) (string, bool) {
	if er.knownFile == nil {
		return "", false
	}
	for i, kf := range er.knownFile.Findings {
		if kf.Signature != sig {
			continue
		}
		if kf.Fixture != "" && fixture != "" && kf.Fixture != fixture && filepath.Base(kf.Fixture) != filepath.Base(fixture) {
			continue
		}
		er.matchedKnown[i] = true
		return kf.Reason, true
	}
	return "", false
}

func (er *exploreRunner) classifyFindingStatus(sig, fixture string) (status, reason string) {
	if r, ok := er.matchKnown(sig, fixture); ok {
		er.report.PreExisting++
		return FindingStatusPreExisting, r
	}
	er.report.NewFindings++
	er.report.Passed = false
	return FindingStatusNew, ""
}

func shrinkResultWasMinimized(sr *ShrinkResult) bool {
	return sr.MinimizedSteps || sr.MinimizedBatchRecords || sr.MinimizedFaults || sr.MinimizedClocks || sr.MinimizedFields
}

func (er *exploreRunner) recordFailureWithSig(cand exploreCandidate, res *Result, explicitSig string) {
	er.report.TotalFailures++
	sig := explicitSig
	if sig == "" {
		sig = FailureSignature(res)
	}
	if idx, dup := er.findingFor(sig, cand.kind); dup {
		er.report.Findings[idx].HitCount++
		return
	}

	findingJ := cand.journal
	findingRes := res
	origSteps := cand.stepsCount
	shrunkSteps := cand.stepsCount
	wasShrunk := false
	shrinkEvals := 0

	needsDomainWrap := (cand.retryDomain != "" || len(er.sinks) > 0) && !isAntiLobotomyFailure(failureOf(res), er.declRules)

	if !er.opts.NoShrink && origSteps > 0 && cand.kind != KindWorkAmplification {
		shrinkReplayFn := er.replayFn
		shrinkRules := er.opts.Invariants
		shrinkInvPath := er.opts.InvariantsPath
		if needsDomainWrap {
			shrinkInvPath = ""
			shrinkRules = nil
			shrinkReplayFn = er.wrapReplayForDomain(cand)
		}
		sr, sErr := ShrinkWith(cand.journal, shrinkReplayFn, ShrinkOptions{
			InvariantsPath:  shrinkInvPath,
			Invariants:      shrinkRules,
			ShrinkFields:    er.opts.ShrinkFields,
			BaselineOutputs: cand.shrinkBaseline,
			TargetFailure:   failureOf(res),
		})
		if sErr == nil && sr != nil && sr.Shrunk != nil && sr.Result != nil && !sr.Result.Passed() {
			findingJ = sr.Shrunk
			findingRes = sr.Result
			origSteps = sr.OriginalSteps
			shrunkSteps = sr.ShrunkSteps
			shrinkEvals = sr.Evaluations
			wasShrunk = shrinkResultWasMinimized(sr)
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

	status, reason := er.classifyFindingStatus(sig, cand.fixture)

	var causalityRes *CausalityResult
	if er.opts.Causality && status == FindingStatusNew && findingJ != nil && cand.kind != KindWorkAmplification {
		copts := er.opts.CausalityOptions
		if copts.Seed == 0 {
			copts.Seed = er.seed
		}
		if len(copts.ExcludeKinds) == 0 && len(er.opts.ExcludeKinds) > 0 {
			copts.ExcludeKinds = append([]string(nil), er.opts.ExcludeKinds...)
		}
		causalityReplayFn := er.replayFn
		if (cand.retryDomain != "" || len(er.sinks) > 0) && !isAntiLobotomyFailure(failureOf(findingRes), er.declRules) {
			copts.InvariantsPath = ""
			copts.Invariants = nil
			causalityReplayFn = er.wrapReplayForDomain(cand)
		} else {
			if copts.InvariantsPath == "" {
				copts.InvariantsPath = er.opts.InvariantsPath
			}
			if len(copts.Invariants) == 0 && len(er.opts.Invariants) > 0 {
				copts.Invariants = er.opts.Invariants
			}
		}
		if cr, cErr := AnalyzeCausality(findingJ, causalityReplayFn, copts); cErr == nil && cr != nil {
			causalityRes = cr
		}
	}

	f := ExploreFinding{
		ID:            fmt.Sprintf("finding-%02d", len(er.report.Findings)+1),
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
	er.indexFinding(sig, cand.kind)
	er.report.Findings = append(er.report.Findings, f)
}

// findingFor returns the finding that a failure with signature sig, found by a
// mutation of the given kind, belongs to. Failures that different kinds cause
// are separate findings, since the kind says what triggers the bug. Baseline
// failures need no mutation, so every kind joins them; mixed mutations (climb,
// compound) name no single cause, so they join any finding with the signature.
func (er *exploreRunner) findingFor(sig, kind string) (int, bool) {
	if idx, ok := er.seenSigs[findingKey{sig, kindBaseline}]; ok {
		return idx, true
	}
	if kind == KindClimb || kind == kindCompound {
		idx, ok := er.seenSigs[findingKey{sig, ""}]
		return idx, ok
	}
	idx, ok := er.seenSigs[findingKey{sig, causeKind(kind)}]
	return idx, ok
}

// causeKind returns the kind that failures found by kind are grouped under: a
// pair mutation is two field mutations.
func causeKind(kind string) string {
	if kind == KindPair {
		return KindField
	}
	return kind
}

// indexFinding records that the next finding appended has this signature and kind.
func (er *exploreRunner) indexFinding(sig, kind string) {
	idx := len(er.report.Findings)
	er.seenSigs[findingKey{sig, causeKind(kind)}] = idx
	if _, ok := er.seenSigs[findingKey{sig, ""}]; !ok {
		er.seenSigs[findingKey{sig, ""}] = idx
	}
}

func (er *exploreRunner) processOutcome(c exploreCandidate, res *Result, suppressed []InformationalFinding, isPhase2 bool) (Feedback, bool) {
	er.observeWarnings(c.journal, res)
	er.aggStats.observe(res.InvariantStats)
	for _, inf := range suppressed {
		er.infoAgg.add(inf)
	}
	covNovelty := 0
	if er.opts.Coverage != nil {
		covNovelty = er.opts.Coverage.Novelty(res.Coverage)
	}

	base := er.baselines[c.baseIdx]
	er.health.observe(c, res, base.prefixRunSig(c.basePrefixLen), base.mutatingAt(c.mutatedStepIdx))

	if !res.Passed() {
		fc := c
		if isPhase2 {
			fc.kind = KindClimb
		}
		er.recordFailureWithSig(fc, res, "")
		return Feedback{}, false
	}

	if er.opts.MaxAmplification > 0 {
		ratio, runWork, baseWork, topTarget, baseCnt, runCnt := evaluateAmplification(res, base, c.basePrefixLen)
		if ratio > er.opts.MaxAmplification {
			er.recordAmplificationFinding(c, res, ratio, runWork, baseWork, topTarget, baseCnt, runCnt)
			return Feedback{}, false
		}
	}

	if !er.opts.Climb {
		return Feedback{}, true
	}
	return scoreExploreFeedback(er.target, res, base, c.basePrefixLen, er.declRules, er.seenTimelines, covNovelty), true
}

func (er *exploreRunner) recordAmplificationFinding(c exploreCandidate, res *Result, ratio float64, runWork, baseWork int, topTarget string, baseCnt, runCnt int) {
	ampCand := c
	ampCand.kind = KindWorkAmplification
	ampRes := *res
	ampRes.Invariant = KindWorkAmplification
	var seq uint64
	if len(res.Steps) > 0 {
		seq = res.Steps[len(res.Steps)-1].Seq
	}
	detail := fmt.Sprintf("work amplification %.2fx > %.2fx (%d vs baseline %d; biggest growth on %s: %d -> %d)",
		ratio, er.opts.MaxAmplification, runWork, baseWork, topTarget, baseCnt, runCnt)
	ampRes.set(StatusInvariantViolated, seq, detail)
	sig := KindWorkAmplification + ": " + topTarget
	er.recordFailureWithSig(ampCand, &ampRes, sig)

	if er.opts.NoShrink || len(er.report.Findings) == 0 || ampCand.stepsCount == 0 {
		return
	}
	lastIdx := len(er.report.Findings) - 1
	if er.report.Findings[lastIdx].Signature != sig || er.report.Findings[lastIdx].Shrunk {
		return
	}
	sr, sErr := ShrinkWith(ampCand.journal, func(cj *journal.Journal) (*Result, error) {
		r, rErr := er.replayFn(cj)
		if rErr != nil || r == nil {
			return r, rErr
		}
		_ = evaluateExploreResult(r, cj, ampCand.retryDomain, er.declRules, er.sinks, er.ignoreFieldsBySink, ampCand.shrinkBaseline, ampCand.fixture)
		if r.Passed() {
			rw, _ := countWorkAndTargets(r.Steps)
			if float64(rw)/float64(max(baseWork, 1)) > er.opts.MaxAmplification {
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
		ShrinkFields:  er.opts.ShrinkFields,
		TargetFailure: "invariant: " + KindWorkAmplification,
	})
	if sErr == nil && sr != nil && sr.Shrunk != nil && sr.Result != nil && !sr.Result.Passed() {
		er.report.Findings[lastIdx].Journal = sr.Shrunk
		er.report.Findings[lastIdx].ShrunkSteps = sr.ShrunkSteps
		er.report.Findings[lastIdx].ShrinkEvals = sr.Evaluations
		er.report.Findings[lastIdx].Shrunk = shrinkResultWasMinimized(sr)
	}
}

func (er *exploreRunner) runMetamorphicPhase() ([]InformationalFinding, error) {
	var metaRules []kconfig.InvariantRule
	for _, r := range er.declRules {
		if topic, ok := kconfig.KafkaTopicFromSource(r.Source); ok && r.Kind == kconfig.KindBatchFramingEquivalence && er.unreadableBatches[topic] {
			continue
		}
		if kconfig.IsMetamorphicKind(r.Kind) {
			metaRules = append(metaRules, r)
		}
	}
	if len(metaRules) == 0 {
		return nil, nil
	}
	fixtureNames := make([]string, len(er.workJournals))
	for i := range er.workJournals {
		fixtureNames[i] = er.fixtureNameFor(i)
	}
	metaReplayFn := er.replayFn
	if er.opts.Coverage != nil {
		metaReplayFn = func(mj *journal.Journal) (*Result, error) {
			r, mErr := er.replayFn(mj)
			if r != nil {
				_ = er.opts.Coverage.Novelty(r.Coverage)
			}
			return r, mErr
		}
	}
	metaRep, err := CheckMetamorphic(er.workJournals, fixtureNames, metaReplayFn, metaRules)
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
		er.report.TotalFailures++
		sig := fmt.Sprintf("metamorphic(%s): %s", v.Rule, NormalizeSignatureText(v.Detail))
		if idx, dup := er.findingFor(sig, kindMetamorphic); dup {
			er.report.Findings[idx].HitCount++
			continue
		}
		origSteps := 0
		if v.Journal != nil {
			if _, _, vs, vErr := variantSource(v.Journal); vErr == nil {
				origSteps = len(vs)
			}
		}
		status, reason := er.classifyFindingStatus(sig, v.Fixture)
		er.indexFinding(sig, kindMetamorphic)
		er.report.Findings = append(er.report.Findings, ExploreFinding{
			ID:            fmt.Sprintf("finding-%02d", len(er.report.Findings)+1),
			Signature:     sig,
			Status:        status,
			Reason:        reason,
			Fixture:       v.Fixture,
			Mutation:      v.Transform,
			Kind:          kindMetamorphic,
			Failure:       sig,
			Verdict:       fmt.Sprintf("metamorphic(%s)", v.Rule),
			Detail:        v.Detail,
			HitCount:      1,
			OriginalSteps: origSteps,
			ShrunkSteps:   origSteps,
			Journal:       v.Journal,
		})
	}
	incCountByRule := map[string]int{}
	for _, inf := range metaRep.Inconclusive {
		if inf.Rule != "" {
			incCountByRule[inf.Rule] += max(1, inf.Count)
		}
	}
	for _, r := range metaRules {
		st := er.aggStats.byKey[r.Name]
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
	return metaRep.Inconclusive, nil
}

func (er *exploreRunner) collectFixedKnownFindings() {
	if er.knownFile == nil {
		return
	}
	scannedSet := map[string]bool{}
	for i := range er.workJournals {
		n := er.fixtureNameFor(i)
		scannedSet[n] = true
		scannedSet[filepath.Base(n)] = true
	}
	for i, kf := range er.knownFile.Findings {
		if er.matchedKnown[i] {
			continue
		}
		if kf.Fixture != "" && len(er.opts.FixtureNames) > 0 && !scannedSet[kf.Fixture] && !scannedSet[filepath.Base(kf.Fixture)] {
			continue
		}
		er.report.Fixed = append(er.report.Fixed, ExploreFinding{
			ID:        fmt.Sprintf("fixed-%02d", len(er.report.Fixed)+1),
			Signature: kf.Signature,
			Status:    FindingStatusFixed,
			Reason:    kf.Reason,
			Fixture:   kf.Fixture,
		})
	}
}
