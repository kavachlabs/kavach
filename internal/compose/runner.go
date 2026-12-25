package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// OutcomeSummary tracks operation IDs reported via $KAVACH_ACKED,
// $KAVACH_FAILED, and $KAVACH_UNKNOWN.
type OutcomeSummary struct {
	Acked   []string `json:"acked,omitempty"`
	Failed  []string `json:"failed,omitempty"`
	Unknown []string `json:"unknown,omitempty"`
}

// CheckFailure describes a single failed invariant, check script, SQL query, or log scan.
type CheckFailure struct {
	Kind    string `json:"kind"` // "always", "eventually", "final", "sql", "logs", "workload", "outcome"
	Name    string `json:"name"`
	Message string `json:"message"`
	Output  string `json:"output,omitempty"`
}

// RunResult captures the complete result of executing one Schedule.
type RunResult struct {
	Schedule     Schedule       `json:"schedule"`
	Passed       bool           `json:"passed"`
	Inconclusive bool           `json:"inconclusive,omitempty"` // only the workload failed, so the checks say nothing
	Failures     []CheckFailure `json:"failures,omitempty"`
	Outcomes     OutcomeSummary `json:"outcomes"`
	CapsulePaths []string       `json:"capsule_paths,omitempty"`
	Duration     time.Duration  `json:"duration"`
}

// Failed reports whether a check failed. A run whose workload died with every
// check passing did not: the checks saw an unfinished workload.
func (r RunResult) Failed() bool { return !r.Passed && !r.Inconclusive }

// Finding represents a confirmed (and optionally shrunk) fault-exploration failure.
type Finding struct {
	ID                string    `json:"id"`
	Baseline          bool      `json:"baseline,omitempty"` // fails without any fault
	OriginalSchedule  Schedule  `json:"original_schedule"`
	MinimalSchedule   Schedule  `json:"minimal_schedule"`
	Confirmed         bool      `json:"confirmed"`
	ConfirmSuccesses  int       `json:"confirm_successes"`
	ConfirmAttempts   int       `json:"confirm_attempts"`
	InitialResult     RunResult `json:"initial_result"`
	MinimalResult     RunResult `json:"minimal_result"`
	ShrinkEvaluations int       `json:"shrink_evaluations"`
}

// ExploreReport summarizes an Explore run.
type ExploreReport struct {
	BaselinePassed bool          `json:"baseline_passed"`
	BaselineResult *RunResult    `json:"baseline_result,omitempty"`
	TrialsRun      int           `json:"trials_run"`
	Findings       []Finding     `json:"findings,omitempty"`
	Inconclusive   []RunResult   `json:"inconclusive,omitempty"` // runs whose workload died, baseline included
	Duration       time.Duration `json:"duration"`
}

// Passed reports whether the baseline and every trial ran to the end with all
// checks passing.
func (r *ExploreReport) Passed() bool {
	return r.BaselinePassed && len(r.Findings) == 0 && len(r.Inconclusive) == 0
}

// RunEnv provides runtime handles and paths to programmatic workload/check callbacks.
type RunEnv struct {
	RunID       string
	Step        int
	TotalSteps  int
	Config      *ComposeConfig
	Driver      ContainerDriver
	Proxies     map[string]*FaultProxy // keyed by service name
	Schedule    Schedule
	BatchDir    string // the workload's events, one file per batch, when workload.events is set
	OutcomeDir  string
	AckedFile   string
	FailedFile  string
	UnknownFile string
}

// RecordAcked appends an acknowledged operation ID to $KAVACH_ACKED.
func (e RunEnv) RecordAcked(id string) error { return appendLine(e.AckedFile, id) }

// RecordFailed appends a failed operation ID to $KAVACH_FAILED.
func (e RunEnv) RecordFailed(id string) error { return appendLine(e.FailedFile, id) }

// RecordUnknown appends an unknown-outcome operation ID to $KAVACH_UNKNOWN.
func (e RunEnv) RecordUnknown(id string) error { return appendLine(e.UnknownFile, id) }

func appendLine(path, line string) error {
	if path == "" || line == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, line)
	return err
}

// ExploreOptions configures Explore and RunSchedule.
type ExploreOptions struct {
	Trials         int
	Seed           int64
	MaxFaults      int
	ConfirmRuns    int
	Shrink         bool
	VerifyBaseline bool
	ExcludeKinds   []string
	Schedules      []Schedule    // optional explicit schedules instead of random generation
	StepInterval   time.Duration // pacing between steps when running background scripts (default 50ms)
	RecoveryWait   time.Duration // wait after recovery before final checks
	CaptureDir     string        // optional directory to store per-run .kavach proxy capsules
	KeepCapsules   bool          // keep capsules for passing runs too (default keeps failing/confirmed)
	WorkloadFunc   func(ctx context.Context, env RunEnv) error
	CheckFuncs     []NamedCheckFunc
	StopOnFirst    bool
}

// NamedCheckFunc is a programmatic Go check invoked during final checks.
type NamedCheckFunc struct {
	Name string
	Kind string // "always", "eventually", "final" (default "final")
	Fn   func(ctx context.Context, env RunEnv) error
}

func firstPositive[T ~int | ~int64](v, fallback T) T {
	if v > 0 {
		return v
	}
	return fallback
}

// Explore runs baseline verification (optional), randomized or explicit
// schedules, N-run reproducibility confirmation, and ddmin schedule shrinking.
// A baseline that fails a check is a finding of its own and ends the
// exploration: under faults, nothing could be told apart from it.
func Explore(ctx context.Context, cfg *ComposeConfig, driver ContainerDriver, opts ExploreOptions) (*ExploreReport, error) {
	if cfg == nil {
		return nil, errors.New("compose: nil ComposeConfig")
	}
	if driver == nil {
		return nil, errors.New("compose: nil ContainerDriver")
	}
	DefaultComposeConfigValues(cfg)

	trials := firstPositive(opts.Trials, cfg.Explore.Trials)
	seed := opts.Seed
	if seed == 0 {
		seed = cfg.Explore.Seed
	}
	if seed == 0 {
		seed = 1
	}
	confirmRuns := firstPositive(opts.ConfirmRuns, cfg.Explore.ConfirmRuns)
	excludeKinds := opts.ExcludeKinds
	if len(excludeKinds) == 0 {
		excludeKinds = cfg.Explore.ExcludeKinds
	}

	report := &ExploreReport{BaselinePassed: true}
	startAll := time.Now()

	runCfg := *cfg
	if opts.MaxFaults > 0 {
		runCfg.Explore.MaxFaults = opts.MaxFaults
	}

	runOpts := opts
	runOpts.RecoveryWait = firstPositive(opts.RecoveryWait, cfg.Explore.RecoveryWait)
	runOpts.StepInterval = firstPositive(opts.StepInterval, 50*time.Millisecond)

	// newFinding repeats a failed run to see how often it fails.
	newFinding := func(id string, res RunResult) Finding {
		f := Finding{
			ID:               id,
			OriginalSchedule: res.Schedule.Clone(),
			MinimalSchedule:  res.Schedule.Clone(),
			ConfirmAttempts:  confirmRuns,
			InitialResult:    res,
			MinimalResult:    res,
		}
		for c := 0; c < confirmRuns; c++ {
			if cRes, cErr := RunSchedule(ctx, &runCfg, driver, res.Schedule, runOpts); cErr == nil && cRes.Failed() {
				f.ConfirmSuccesses++
			}
		}
		f.Confirmed = confirmRuns == 0 || f.ConfirmSuccesses > 0
		return f
	}

	if opts.VerifyBaseline || cfg.Explore.VerifyBaseline {
		baseRes, err := RunSchedule(ctx, &runCfg, driver, Schedule{Seed: 0}, runOpts)
		if err != nil {
			return nil, fmt.Errorf("compose: baseline execution error: %w", err)
		}
		report.BaselineResult = &baseRes
		report.BaselinePassed = baseRes.Passed
		if !baseRes.Passed {
			if baseRes.Failed() {
				f := newFinding("finding-001-baseline", baseRes)
				f.Baseline = true
				report.Findings = append(report.Findings, f)
			} else {
				report.Inconclusive = append(report.Inconclusive, baseRes)
			}
			report.Duration = time.Since(startAll)
			return report, nil
		}
	}

	if runCfg.Workload.Events != "" {
		events, err := readEvents(&runCfg)
		if err != nil {
			return nil, err
		}
		runCfg.Workload.BatchSizes = distinctBatchSizes(runCfg.Workload.BatchSizes, len(events))
	}
	schedules := opts.Schedules
	if len(schedules) == 0 {
		schedules = make([]Schedule, trials)
		for i := 0; i < trials; i++ {
			schedules[i] = GenerateSchedule(&runCfg, seed+int64(i), excludeKinds)
		}
	}

	for i, sched := range schedules {
		if ctx.Err() != nil {
			break
		}
		report.TrialsRun++
		res, err := RunSchedule(ctx, &runCfg, driver, sched, runOpts)
		if err != nil {
			return nil, fmt.Errorf("compose: trial %d (%s): %w", i, sched.String(), err)
		}
		if res.Passed {
			continue
		}

		if res.Inconclusive {
			report.Inconclusive = append(report.Inconclusive, res)
			continue
		}

		finding := newFinding(fmt.Sprintf("finding-%03d-seed-%d", len(report.Findings)+1, sched.Seed), res)

		if (opts.Shrink || cfg.Explore.Shrink) && len(sched.Actions) > 1 {
			minSched, minRes, evals, sErr := ShrinkSchedule(ctx, sched, func(candidate Schedule) (RunResult, error) {
				return RunSchedule(ctx, &runCfg, driver, candidate, runOpts)
			})
			if sErr == nil && minRes.Failed() {
				finding.MinimalSchedule = minSched
				finding.MinimalResult = minRes
				finding.ShrinkEvaluations = evals
			}
		}

		report.Findings = append(report.Findings, finding)
		if opts.StopOnFirst {
			break
		}
	}

	report.Duration = time.Since(startAll)
	return report, nil
}

// ShrinkSchedule applies ddmin (delta debugging) to minimize sched.Actions to
// a 1-minimal failing schedule. An inconclusive run does not count as failing.
func ShrinkSchedule(ctx context.Context, sched Schedule, eval func(Schedule) (RunResult, error)) (Schedule, RunResult, int, error) {
	if len(sched.Actions) <= 1 {
		res, err := eval(sched)
		return sched, res, 1, err
	}

	cache := make(map[string]RunResult)
	evalCount := 0
	testSubset := func(actions []FaultAction) (RunResult, bool, error) {
		cand := Schedule{Seed: sched.Seed, Actions: actions}
		key := cand.String()
		if cached, ok := cache[key]; ok {
			return cached, cached.Failed(), nil
		}
		if ctx.Err() != nil {
			return RunResult{}, false, ctx.Err()
		}
		evalCount++
		res, err := eval(cand)
		if err != nil {
			return RunResult{}, false, err
		}
		cache[key] = res
		return res, res.Failed(), nil
	}

	current := append([]FaultAction(nil), sched.Actions...)
	bestRes, bestFailed, err := testSubset(current)
	if err != nil || !bestFailed {
		return sched, bestRes, evalCount, err
	}

	n := 2
	for len(current) >= 2 {
		if n > len(current) {
			n = len(current)
		}
		chunkSize := (len(current) + n - 1) / n
		reduced := false

		// 1. Try each individual chunk alone (aggressive reduction).
		for i := 0; i < len(current); i += chunkSize {
			end := min(i+chunkSize, len(current))
			sub := append([]FaultAction(nil), current[i:end]...)
			if len(sub) == 0 || len(sub) == len(current) {
				continue
			}
			res, fails, err := testSubset(sub)
			if err != nil {
				return Schedule{Seed: sched.Seed, Actions: current}, bestRes, evalCount, err
			}
			if fails {
				current, bestRes, n, reduced = sub, res, 2, true
				break
			}
		}
		if reduced {
			continue
		}

		// 2. Try complements (removing one chunk at a time).
		for i := 0; i < len(current); i += chunkSize {
			end := min(i+chunkSize, len(current))
			comp := make([]FaultAction, 0, len(current)-(end-i))
			comp = append(comp, current[:i]...)
			comp = append(comp, current[end:]...)
			if len(comp) == 0 {
				continue
			}
			res, fails, err := testSubset(comp)
			if err != nil {
				return Schedule{Seed: sched.Seed, Actions: current}, bestRes, evalCount, err
			}
			if fails {
				current, bestRes, reduced = comp, res, true
				if n > 2 {
					n--
				}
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

	return Schedule{Seed: sched.Seed, Actions: current}, bestRes, evalCount, nil
}

// RunSchedule executes a single deterministic fault schedule against driver,
// proxies, workloads, and checks, returning the full RunResult.
func RunSchedule(ctx context.Context, cfg *ComposeConfig, driver ContainerDriver, sched Schedule, opts ExploreOptions) (RunResult, error) {
	start := time.Now()
	res := RunResult{
		Schedule: sched.Clone(),
		Passed:   true,
	}

	runID := fmt.Sprintf("run-%d-%d", sched.Seed, time.Now().UnixNano())
	outcomeDir, err := os.MkdirTemp("", "kavach-compose-run-*")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(outcomeDir)

	ackedPath := filepath.Join(outcomeDir, "acked.txt")
	failedPath := filepath.Join(outcomeDir, "failed.txt")
	unknownPath := filepath.Join(outcomeDir, "unknown.txt")
	for _, p := range []string{ackedPath, failedPath, unknownPath} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			return res, err
		}
	}

	var batchDir string
	if cfg.Workload.Events != "" {
		batchDir = filepath.Join(outcomeDir, "batches")
		if err := writeBatches(batchDir, cfg, sched); err != nil {
			return res, err
		}
	}

	proxies := make(map[string]*FaultProxy, len(cfg.Proxies))
	var capsulePaths []string
	closeProxies := func() {
		for _, p := range proxies {
			_ = p.Close()
		}
	}

	for _, pc := range cfg.Proxies {
		capPath := pc.CapturePath
		if capPath == "" && opts.CaptureDir != "" {
			capPath = filepath.Join(opts.CaptureDir, fmt.Sprintf("%s-%s.kavach", runID, pc.Service))
		}
		if capPath != "" {
			capsulePaths = append(capsulePaths, capPath)
		}
		p, err := NewFaultProxy(ProxyOptions{
			Name:        pc.Name,
			Service:     pc.Service,
			Mode:        pc.Mode,
			ListenAddr:  pc.ListenAddr,
			TargetAddr:  pc.TargetAddr,
			CapturePath: capPath,
			MatchByStep: pc.MatchByStep,
			Rules:       RulesFromSchedule(sched, pc.Service),
		})
		if err != nil {
			closeProxies()
			return res, err
		}
		proxies[pc.Service] = p
	}
	res.CapsulePaths = capsulePaths

	if err := driver.Up(ctx); err != nil {
		closeProxies()
		return res, fmt.Errorf("compose: driver.Up: %w", err)
	}
	defer func() {
		downCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = driver.Down(downCtx)
		cancel()
		closeProxies()
		if res.Passed && !opts.KeepCapsules && opts.CaptureDir != "" {
			for _, cp := range capsulePaths {
				_ = os.Remove(cp)
			}
		}
	}()

	totalSteps := computeTotalSteps(cfg, sched)
	env := RunEnv{
		RunID:       runID,
		TotalSteps:  totalSteps,
		Config:      cfg,
		Driver:      driver,
		Proxies:     proxies,
		Schedule:    res.Schedule,
		BatchDir:    batchDir,
		OutcomeDir:  outcomeDir,
		AckedFile:   ackedPath,
		FailedFile:  failedPath,
		UnknownFile: unknownPath,
	}

	svcMap := make(map[string]*ServiceTarget, len(cfg.Services))
	for i := range cfg.Services {
		svcMap[cfg.Services[i].Name] = &cfg.Services[i]
	}

	type activeRecovery struct {
		action FaultAction
		atStep int
		done   bool
	}
	var recoveries []activeRecovery
	var stateMu sync.Mutex
	var activePauseTimers []*time.Timer

	triggerFaultsForStep := func(step int) {
		for _, p := range proxies {
			p.SetStep(step)
		}
		for i := range recoveries {
			rec := &recoveries[i]
			if !rec.done && rec.atStep == step {
				rec.done = true
				applyRecovery(ctx, driver, svcMap, rec.action)
			}
		}
		for _, act := range sched.Actions {
			if act.Step != step {
				continue
			}
			switch act.Kind {
			case KindKill, KindTerm:
				if act.Kind == KindKill {
					_ = driver.Kill(ctx, act.Service)
				} else {
					_ = driver.Term(ctx, act.Service)
				}
				if act.RecoverAfter > 0 {
					recoveries = append(recoveries, activeRecovery{action: act, atStep: step + act.RecoverAfter})
				}
			case KindPause:
				_ = driver.Pause(ctx, act.Service)
				dur := firstPositive(act.Duration, 250*time.Millisecond)
				svcName := act.Service
				t := time.AfterFunc(dur, func() {
					_ = driver.Unpause(context.Background(), svcName)
				})
				stateMu.Lock()
				activePauseTimers = append(activePauseTimers, t)
				stateMu.Unlock()
				recoveries = append(recoveries, activeRecovery{action: act, atStep: totalSteps + 1})
			case KindPartition:
				_ = driver.DisconnectNetwork(ctx, act.Service, firstServiceNetwork(svcMap[act.Service]))
				if act.EndStep > 0 {
					recoveries = append(recoveries, activeRecovery{action: act, atStep: act.EndStep})
				}
			case KindCorrupt:
				_ = ApplyVolumeCorruption(ctx, driver, svcMap[act.Service], act.Target, act.CorruptMode, sched.Seed+int64(step))
			case KindProxy:
				// Handled continuously by FaultProxy rules.
			}
		}
	}

	serialScripts, parallelScripts, err := discoverWorkloadScripts(resolveComposePath(cfg.BaseDir, cfg.Workload.Dir))
	if err != nil {
		return res, err
	}
	checks, err := discoverChecks(resolveComposePath(cfg.BaseDir, cfg.Checks.Dir))
	if err != nil {
		return res, err
	}

	checkAlways := func(step int) {
		stepEnv := env
		stepEnv.Step = step
		if af := runAlwaysChecks(ctx, stepEnv, checks, opts.CheckFuncs); len(af) > 0 {
			stateMu.Lock()
			res.Passed = false
			res.Failures = append(res.Failures, af...)
			stateMu.Unlock()
		}
	}

	stepInterval := firstPositive(opts.StepInterval, 50*time.Millisecond)

	switch {
	case opts.WorkloadFunc != nil:
		for step := 1; step <= totalSteps; step++ {
			env.Step = step
			triggerFaultsForStep(step)
			if err := opts.WorkloadFunc(ctx, env); err != nil {
				res.Passed = false
				res.Failures = append(res.Failures, CheckFailure{
					Kind:    "workload",
					Name:    "workload_func",
					Message: err.Error(),
				})
			}
			checkAlways(step)
		}
	case len(cfg.Workload.HTTPRequests) > 0:
		if err := runBuiltinHTTPWorkload(ctx, env, orderedRequests(cfg, sched), totalSteps, triggerFaultsForStep, checkAlways); err != nil {
			res.Passed = false
			res.Failures = append(res.Failures, CheckFailure{
				Kind:    "workload",
				Name:    "http_workload",
				Message: err.Error(),
			})
		}
	case len(serialScripts) > 0 || len(parallelScripts) > 0:
		faultDone := make(chan struct{})
		var faultWG sync.WaitGroup
		faultWG.Add(1)
		go func() {
			defer faultWG.Done()
			for step := 1; step <= totalSteps; step++ {
				triggerFaultsForStep(step)
				checkAlways(step)
				select {
				case <-faultDone:
					return
				case <-ctx.Done():
					return
				case <-time.After(stepInterval):
				}
			}
		}()

		wlCtx, cancelWL := context.WithTimeout(ctx, cfg.Workload.Timeout)
		wlErrs := runWorkloadScripts(wlCtx, env, serialScripts, parallelScripts)
		cancelWL()
		close(faultDone)
		faultWG.Wait()

		if len(wlErrs) > 0 {
			res.Passed = false
			res.Failures = append(res.Failures, wlErrs...)
		}
	default:
		for step := 1; step <= totalSteps; step++ {
			triggerFaultsForStep(step)
			checkAlways(step)
		}
	}

	// Complete any remaining finite recoveries before final/eventually checks.
	stateMu.Lock()
	for _, t := range activePauseTimers {
		t.Stop()
	}
	stateMu.Unlock()

	for i := range recoveries {
		rec := &recoveries[i]
		if !rec.done {
			rec.done = true
			applyRecovery(ctx, driver, svcMap, rec.action)
		}
	}

	if opts.RecoveryWait > 0 {
		timer := time.NewTimer(opts.RecoveryWait)
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}

	res.Outcomes = collectOutcomes(ackedPath, failedPath, unknownPath)

	for _, p := range proxies {
		if p.jf != nil {
			_ = p.jf.Flush()
		}
	}

	for _, batch := range [][]CheckFailure{
		runEventuallyChecks(ctx, env, checks, opts.CheckFuncs),
		runFinalChecks(ctx, env, checks, opts.CheckFuncs),
		scanContainerLogs(ctx, cfg, driver),
	} {
		if len(batch) > 0 {
			res.Passed = false
			res.Failures = append(res.Failures, batch...)
		}
	}

	res.Inconclusive = !res.Passed && !slices.ContainsFunc(res.Failures, func(f CheckFailure) bool { return f.Kind != "workload" })
	res.Duration = time.Since(start)
	return res, nil
}

func applyRecovery(ctx context.Context, driver ContainerDriver, svcMap map[string]*ServiceTarget, act FaultAction) {
	switch act.Kind {
	case KindKill, KindTerm:
		_ = driver.Start(ctx, act.Service)
	case KindPause:
		_ = driver.Unpause(ctx, act.Service)
	case KindPartition:
		_ = driver.ConnectNetwork(ctx, act.Service, firstServiceNetwork(svcMap[act.Service]))
	}
}

func computeTotalSteps(cfg *ComposeConfig, sched Schedule) int {
	total := max(cfg.Workload.Steps, len(cfg.Workload.HTTPRequests))
	for _, a := range sched.Actions {
		total = max(total, a.Step)
		if (a.Kind == KindKill || a.Kind == KindTerm) && a.RecoverAfter > 0 {
			total = max(total, a.Step+a.RecoverAfter)
		}
		if a.Kind == KindPartition {
			total = max(total, a.EndStep)
		}
	}
	return max(total, 1)
}

func firstServiceNetwork(svc *ServiceTarget) string {
	if svc != nil && len(svc.Networks) > 0 {
		return svc.Networks[0]
	}
	return ""
}
