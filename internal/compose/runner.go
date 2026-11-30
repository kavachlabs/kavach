package compose

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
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
	Failures     []CheckFailure `json:"failures,omitempty"`
	Outcomes     OutcomeSummary `json:"outcomes"`
	CapsulePaths []string       `json:"capsule_paths,omitempty"`
	Duration     time.Duration  `json:"duration"`
}

// Finding represents a confirmed (and optionally shrunk) fault-exploration failure.
type Finding struct {
	ID                string    `json:"id"`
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
	Duration       time.Duration `json:"duration"`
}

// RunEnv provides runtime handles and paths to programmatic workload/check callbacks.
type RunEnv struct {
	RunID       string
	Step        int
	TotalSteps  int
	Config      *ComposeConfig
	Driver      ContainerDriver
	Proxies     map[string]*FaultProxy // keyed by service name
	OutcomeDir  string
	AckedFile   string
	FailedFile  string
	UnknownFile string
}

// RecordAcked appends an acknowledged operation ID to $KAVACH_ACKED.
func (e RunEnv) RecordAcked(id string) error {
	return appendLine(e.AckedFile, id)
}

// RecordFailed appends a failed operation ID to $KAVACH_FAILED.
func (e RunEnv) RecordFailed(id string) error {
	return appendLine(e.FailedFile, id)
}

// RecordUnknown appends an unknown-outcome operation ID to $KAVACH_UNKNOWN.
func (e RunEnv) RecordUnknown(id string) error {
	return appendLine(e.UnknownFile, id)
}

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

var defaultErrorLogPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bpanic:\s`),
	regexp.MustCompile(`(?i)\bfatal error:\s`),
	regexp.MustCompile(`(?i)\b(FATAL|PANIC)\b`),
	regexp.MustCompile(`(?i)segmentation fault`),
	regexp.MustCompile(`(?i)OOMKilled`),
	regexp.MustCompile(`UnhandledPromiseRejection`),
	regexp.MustCompile(`Traceback \(most recent call last\)`),
}

// Explore runs baseline verification (optional), randomized or explicit fault
// schedules, N-run reproducibility confirmation, and ddmin schedule shrinking.
func Explore(ctx context.Context, cfg *ComposeConfig, driver ContainerDriver, opts ExploreOptions) (*ExploreReport, error) {
	if cfg == nil {
		return nil, errors.New("compose: nil ComposeConfig")
	}
	if driver == nil {
		return nil, errors.New("compose: nil ContainerDriver")
	}
	DefaultComposeConfigValues(cfg)

	trials := opts.Trials
	if trials <= 0 {
		trials = cfg.Explore.Trials
	}
	seed := opts.Seed
	if seed == 0 {
		seed = cfg.Explore.Seed
	}
	if seed == 0 {
		seed = 1
	}
	confirmRuns := opts.ConfirmRuns
	if confirmRuns <= 0 {
		confirmRuns = cfg.Explore.ConfirmRuns
	}
	recoveryWait := opts.RecoveryWait
	if recoveryWait <= 0 {
		recoveryWait = cfg.Explore.RecoveryWait
	}
	stepInterval := opts.StepInterval
	if stepInterval <= 0 {
		stepInterval = 50 * time.Millisecond
	}
	excludeKinds := opts.ExcludeKinds
	if len(excludeKinds) == 0 {
		excludeKinds = cfg.Explore.ExcludeKinds
	}

	report := &ExploreReport{
		BaselinePassed: true,
	}
	startAll := time.Now()

	runCfg := *cfg
	if opts.MaxFaults > 0 {
		runCfg.Explore.MaxFaults = opts.MaxFaults
	}

	runOpts := opts
	runOpts.RecoveryWait = recoveryWait
	runOpts.StepInterval = stepInterval

	if opts.VerifyBaseline || cfg.Explore.VerifyBaseline {
		baseRes, err := RunSchedule(ctx, &runCfg, driver, Schedule{Seed: 0}, runOpts)
		if err != nil {
			return nil, fmt.Errorf("compose: baseline execution error: %w", err)
		}
		report.BaselineResult = &baseRes
		report.BaselinePassed = baseRes.Passed
		if !baseRes.Passed {
			report.Duration = time.Since(startAll)
			return report, nil
		}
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

		// Confirm reproducibility across N fresh runs.
		confirmSuccesses := 0
		for c := 0; c < confirmRuns; c++ {
			cRes, cErr := RunSchedule(ctx, &runCfg, driver, sched, runOpts)
			if cErr == nil && !cRes.Passed {
				confirmSuccesses++
			}
		}

		finding := Finding{
			ID:               fmt.Sprintf("finding-%03d-seed-%d", len(report.Findings)+1, sched.Seed),
			OriginalSchedule: sched.Clone(),
			MinimalSchedule:  sched.Clone(),
			Confirmed:        confirmRuns == 0 || confirmSuccesses > 0,
			ConfirmSuccesses: confirmSuccesses,
			ConfirmAttempts:  confirmRuns,
			InitialResult:    res,
			MinimalResult:    res,
		}

		shouldShrink := opts.Shrink || cfg.Explore.Shrink
		if shouldShrink && len(sched.Actions) > 1 {
			minSched, minRes, evals, sErr := ShrinkSchedule(ctx, sched, func(candidate Schedule) (RunResult, error) {
				return RunSchedule(ctx, &runCfg, driver, candidate, runOpts)
			})
			if sErr == nil && !minRes.Passed {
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
// a 1-minimal failing schedule.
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
			return cached, !cached.Passed, nil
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
		return res, !res.Passed, nil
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
			end := i + chunkSize
			if end > len(current) {
				end = len(current)
			}
			sub := append([]FaultAction(nil), current[i:end]...)
			if len(sub) == 0 || len(sub) == len(current) {
				continue
			}
			res, fails, err := testSubset(sub)
			if err != nil {
				return Schedule{Seed: sched.Seed, Actions: current}, bestRes, evalCount, err
			}
			if fails {
				current = sub
				bestRes = res
				n = 2
				reduced = true
				break
			}
		}
		if reduced {
			continue
		}

		// 2. Try complements (removing one chunk at a time).
		for i := 0; i < len(current); i += chunkSize {
			end := i + chunkSize
			if end > len(current) {
				end = len(current)
			}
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
				current = comp
				bestRes = res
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

	// Start proxies configured in cfg.Proxies.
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
		OutcomeDir:  outcomeDir,
		AckedFile:   ackedPath,
		FailedFile:  failedPath,
		UnknownFile: unknownPath,
	}

	svcMap := make(map[string]*ServiceTarget, len(cfg.Services))
	for i := range cfg.Services {
		svcMap[cfg.Services[i].Name] = &cfg.Services[i]
	}

	// Track active faults so we recover them at their scheduled end step or recovery phase.
	type activeRecovery struct {
		action FaultAction
		atStep int
		done   bool
	}
	var recoveries []activeRecovery
	var pauseMu sync.Mutex
	var activePauseTimers []*time.Timer

	triggerFaultsForStep := func(step int) {
		for _, p := range proxies {
			p.SetStep(step)
		}
		// 1. Recoveries due at this step.
		for i := range recoveries {
			rec := &recoveries[i]
			if !rec.done && rec.atStep == step {
				rec.done = true
				switch rec.action.Kind {
				case KindKill, KindTerm:
					_ = driver.Start(ctx, rec.action.Service)
				case KindPartition:
					netName := firstServiceNetwork(svcMap[rec.action.Service])
					_ = driver.ConnectNetwork(ctx, rec.action.Service, netName)
				}
			}
		}

		// 2. New faults scheduled at this step.
		for _, act := range sched.Actions {
			if act.Step != step {
				continue
			}
			switch act.Kind {
			case KindKill:
				_ = driver.Kill(ctx, act.Service)
				if act.RecoverAfter > 0 {
					recoveries = append(recoveries, activeRecovery{
						action: act,
						atStep: step + act.RecoverAfter,
					})
				}
			case KindTerm:
				_ = driver.Term(ctx, act.Service)
				if act.RecoverAfter > 0 {
					recoveries = append(recoveries, activeRecovery{
						action: act,
						atStep: step + act.RecoverAfter,
					})
				}
			case KindPause:
				_ = driver.Pause(ctx, act.Service)
				dur := act.Duration
				if dur <= 0 {
					dur = 250 * time.Millisecond
				}
				svcName := act.Service
				t := time.AfterFunc(dur, func() {
					_ = driver.Unpause(context.Background(), svcName)
				})
				pauseMu.Lock()
				activePauseTimers = append(activePauseTimers, t)
				pauseMu.Unlock()
				recoveries = append(recoveries, activeRecovery{
					action: act,
					atStep: totalSteps + 1,
				})
			case KindPartition:
				netName := firstServiceNetwork(svcMap[act.Service])
				_ = driver.DisconnectNetwork(ctx, act.Service, netName)
				if act.EndStep > 0 {
					recoveries = append(recoveries, activeRecovery{
						action: act,
						atStep: act.EndStep,
					})
				}
			case KindCorrupt:
				_ = ApplyVolumeCorruption(ctx, driver, svcMap[act.Service], act.Target, act.CorruptMode, sched.Seed+int64(step))
			case KindProxy:
				// Handled continuously by FaultProxy rules.
			}
		}
	}

	// Discover executable workload & check scripts.
	serialScripts, parallelScripts, err := discoverWorkloadScripts(resolveComposePath(cfg.BaseDir, cfg.Workload.Dir))
	if err != nil {
		return res, err
	}
	checks, err := discoverChecks(resolveComposePath(cfg.BaseDir, cfg.Checks.Dir))
	if err != nil {
		return res, err
	}

	// Step-paced workload & fault injection.
	stepInterval := opts.StepInterval
	if stepInterval <= 0 {
		stepInterval = 50 * time.Millisecond
	}

	// Execute custom Go WorkloadFunc if provided.
	if opts.WorkloadFunc != nil {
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
			if af := runAlwaysChecks(ctx, env, checks, opts.CheckFuncs); len(af) > 0 {
				res.Passed = false
				res.Failures = append(res.Failures, af...)
			}
		}
	} else if len(cfg.Workload.HTTPRequests) > 0 {
		if err := runBuiltinHTTPWorkload(ctx, env, cfg.Workload.HTTPRequests, totalSteps, triggerFaultsForStep, func() {
			if af := runAlwaysChecks(ctx, env, checks, opts.CheckFuncs); len(af) > 0 {
				res.Passed = false
				res.Failures = append(res.Failures, af...)
			}
		}); err != nil {
			res.Passed = false
			res.Failures = append(res.Failures, CheckFailure{
				Kind:    "workload",
				Name:    "http_workload",
				Message: err.Error(),
			})
		}
	} else if len(serialScripts) > 0 || len(parallelScripts) > 0 {
		// Run fault steps concurrently while workload scripts run.
		faultDone := make(chan struct{})
		var faultWG sync.WaitGroup
		faultWG.Add(1)
		go func() {
			defer faultWG.Done()
			for step := 1; step <= totalSteps; step++ {
				triggerFaultsForStep(step)
				stepEnv := env
				stepEnv.Step = step
				if af := runAlwaysChecks(ctx, stepEnv, checks, opts.CheckFuncs); len(af) > 0 {
					pauseMu.Lock()
					res.Passed = false
					res.Failures = append(res.Failures, af...)
					pauseMu.Unlock()
				}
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

		for _, werr := range wlErrs {
			res.Passed = false
			res.Failures = append(res.Failures, werr)
		}
	} else {
		// No external scripts or HTTP steps: step through schedule cleanly.
		for step := 1; step <= totalSteps; step++ {
			env.Step = step
			triggerFaultsForStep(step)
			if af := runAlwaysChecks(ctx, env, checks, opts.CheckFuncs); len(af) > 0 {
				res.Passed = false
				res.Failures = append(res.Failures, af...)
			}
		}
	}

	// Complete any remaining finite recoveries before final/eventually checks.
	pauseMu.Lock()
	for _, t := range activePauseTimers {
		t.Stop()
	}
	pauseMu.Unlock()

	for i := range recoveries {
		rec := &recoveries[i]
		if rec.done {
			continue
		}
		rec.done = true
		switch rec.action.Kind {
		case KindKill, KindTerm:
			_ = driver.Start(ctx, rec.action.Service)
		case KindPause:
			_ = driver.Unpause(ctx, rec.action.Service)
		case KindPartition:
			netName := firstServiceNetwork(svcMap[rec.action.Service])
			_ = driver.ConnectNetwork(ctx, rec.action.Service, netName)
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

	// Collect outcomes before running checks so check scripts can read $KAVACH_ACKED etc.
	res.Outcomes = collectOutcomes(ackedPath, failedPath, unknownPath)

	// Flush proxies so capsules on disk are readable if a check inspects them.
	for _, p := range proxies {
		if p.jf != nil {
			_ = p.jf.Flush()
		}
	}

	// Run eventually_* checks, final_* checks, final_*.sql, Go check funcs, and container log scanner.
	if ef := runEventuallyChecks(ctx, env, checks, opts.CheckFuncs); len(ef) > 0 {
		res.Passed = false
		res.Failures = append(res.Failures, ef...)
	}
	if ff := runFinalChecks(ctx, env, checks, opts.CheckFuncs); len(ff) > 0 {
		res.Passed = false
		res.Failures = append(res.Failures, ff...)
	}
	if lf := scanContainerLogs(ctx, cfg, driver); len(lf) > 0 {
		res.Passed = false
		res.Failures = append(res.Failures, lf...)
	}

	res.Duration = time.Since(start)
	return res, nil
}

func computeTotalSteps(cfg *ComposeConfig, sched Schedule) int {
	total := cfg.Workload.Steps
	if len(cfg.Workload.HTTPRequests) > total {
		total = len(cfg.Workload.HTTPRequests)
	}
	for _, a := range sched.Actions {
		if a.Step > total {
			total = a.Step
		}
		if (a.Kind == KindKill || a.Kind == KindTerm) && a.RecoverAfter > 0 && a.Step+a.RecoverAfter > total {
			total = a.Step + a.RecoverAfter
		}
		if a.Kind == KindPartition && a.EndStep > total {
			total = a.EndStep
		}
	}
	if total <= 0 {
		total = 1
	}
	return total
}

func firstServiceNetwork(svc *ServiceTarget) string {
	if svc != nil && len(svc.Networks) > 0 {
		return svc.Networks[0]
	}
	return ""
}

// --- Workload Discovery & Execution ---

func discoverWorkloadScripts(dir string) (serial, parallel []string, err error) {
	if dir == "" {
		return nil, nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("compose: read workload dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		full := filepath.Join(dir, name)
		info, ierr := e.Info()
		if ierr != nil || info.Mode()&0o111 == 0 {
			continue
		}
		switch {
		case strings.HasPrefix(name, "serial_"):
			serial = append(serial, full)
		case strings.HasPrefix(name, "parallel_"):
			parallel = append(parallel, full)
		}
	}
	sort.Strings(serial)
	sort.Strings(parallel)
	return serial, parallel, nil
}

func runWorkloadScripts(ctx context.Context, env RunEnv, serial, parallel []string) []CheckFailure {
	var failures []CheckFailure
	for _, script := range serial {
		out, err := execScript(ctx, script, env)
		parseOutcomesFromStdout(out, env)
		if err != nil {
			failures = append(failures, CheckFailure{
				Kind:    "workload",
				Name:    filepath.Base(script),
				Message: err.Error(),
				Output:  out,
			})
		}
	}
	if len(parallel) > 0 {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, script := range parallel {
			wg.Add(1)
			go func(sc string) {
				defer wg.Done()
				out, err := execScript(ctx, sc, env)
				mu.Lock()
				parseOutcomesFromStdout(out, env)
				if err != nil {
					failures = append(failures, CheckFailure{
						Kind:    "workload",
						Name:    filepath.Base(sc),
						Message: err.Error(),
						Output:  out,
					})
				}
				mu.Unlock()
			}(script)
		}
		wg.Wait()
	}
	return failures
}

func runBuiltinHTTPWorkload(ctx context.Context, env RunEnv, steps []HTTPWorkloadStep, totalSteps int, onStep func(int), afterStep func()) error {
	baseURL := env.Config.Workload.HTTPTarget
	if baseURL == "" {
		// Prefer first configured proxy URL.
		keys := make([]string, 0, len(env.Proxies))
		for k := range env.Proxies {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			baseURL = env.Proxies[keys[0]].URL()
		}
	}
	if baseURL == "" {
		return errors.New("no http_target or proxy configured for HTTP workload")
	}
	if !strings.Contains(baseURL, "://") {
		baseURL = "http://" + baseURL
	}

	client := &http.Client{Timeout: 5 * time.Second}
	for step := 1; step <= totalSteps; step++ {
		onStep(step)
		if step <= len(steps) {
			st := steps[step-1]
			opID := st.Name
			if opID == "" {
				opID = fmt.Sprintf("step-%d-%s", step, st.Path)
			}
			method := st.Method
			if method == "" {
				method = http.MethodGet
			}
			urlStr := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(st.Path, "/")
			req, err := http.NewRequestWithContext(ctx, method, urlStr, strings.NewReader(st.Body))
			if err != nil {
				_ = env.RecordFailed(opID)
				return err
			}
			for k, v := range st.Headers {
				req.Header.Set(k, v)
			}
			resp, err := client.Do(req)
			if err != nil {
				_ = env.RecordUnknown(opID)
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if st.ExpectedStatus > 0 && resp.StatusCode == st.ExpectedStatus {
					_ = env.RecordAcked(opID)
				} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					_ = env.RecordAcked(opID)
				} else if resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout {
					_ = env.RecordUnknown(opID)
				} else {
					_ = env.RecordFailed(opID)
				}
			}
		}
		afterStep()
	}
	return nil
}

// --- Check Discovery & Execution ---

type discoveredCheck struct {
	Kind   string // "always", "eventually", "final", "sql"
	Path   string
	Name   string
	Within time.Duration
	Poll   time.Duration
	Expect string // for SQL: "empty" (default), "zero", "exit0"
}

var (
	kavachDirectiveRe = regexp.MustCompile(`(?m)^(?:#|--|//)\s*kavach:\s*(.+)$`)
)

func discoverChecks(dir string) ([]discoveredCheck, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("compose: read checks dir %s: %w", dir, err)
	}

	var out []discoveredCheck
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		full := filepath.Join(dir, name)
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}

		if strings.HasPrefix(name, "final_") && strings.HasSuffix(name, ".sql") {
			chk := discoveredCheck{Kind: "sql", Path: full, Name: name, Expect: "empty"}
			parseCheckDirectives(&chk)
			out = append(out, chk)
			continue
		}
		if info.Mode()&0o111 == 0 {
			continue
		}
		switch {
		case strings.HasPrefix(name, "always_"):
			chk := discoveredCheck{Kind: "always", Path: full, Name: name}
			out = append(out, chk)
		case strings.HasPrefix(name, "eventually_"):
			chk := discoveredCheck{
				Kind:   "eventually",
				Path:   full,
				Name:   name,
				Within: 30 * time.Second,
				Poll:   500 * time.Millisecond,
			}
			parseCheckDirectives(&chk)
			out = append(out, chk)
		case strings.HasPrefix(name, "final_"):
			chk := discoveredCheck{Kind: "final", Path: full, Name: name}
			out = append(out, chk)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func parseCheckDirectives(chk *discoveredCheck) {
	data, err := os.ReadFile(chk.Path)
	if err != nil {
		return
	}
	head := string(data)
	if len(head) > 2048 {
		head = head[:2048]
	}
	matches := kavachDirectiveRe.FindAllStringSubmatch(head, -1)
	for _, m := range matches {
		for _, field := range strings.Fields(m[1]) {
			k, v, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			switch strings.ToLower(k) {
			case "within":
				if d, err := time.ParseDuration(v); err == nil && d > 0 {
					chk.Within = d
				}
			case "poll":
				if d, err := time.ParseDuration(v); err == nil && d > 0 {
					chk.Poll = d
				}
			case "expect":
				chk.Expect = strings.ToLower(v)
			}
		}
	}
}

func runAlwaysChecks(ctx context.Context, env RunEnv, checks []discoveredCheck, fnChecks []NamedCheckFunc) []CheckFailure {
	var failures []CheckFailure
	for _, chk := range checks {
		if chk.Kind != "always" {
			continue
		}
		out, err := execScript(ctx, chk.Path, env)
		if err != nil {
			failures = append(failures, CheckFailure{
				Kind:    "always",
				Name:    chk.Name,
				Message: err.Error(),
				Output:  out,
			})
		}
	}
	for _, fc := range fnChecks {
		if fc.Kind != "always" {
			continue
		}
		if err := fc.Fn(ctx, env); err != nil {
			failures = append(failures, CheckFailure{
				Kind:    "always",
				Name:    fc.Name,
				Message: err.Error(),
			})
		}
	}
	return failures
}

func runEventuallyChecks(ctx context.Context, env RunEnv, checks []discoveredCheck, fnChecks []NamedCheckFunc) []CheckFailure {
	var failures []CheckFailure
	for _, chk := range checks {
		if chk.Kind != "eventually" {
			continue
		}
		within := chk.Within
		if within <= 0 {
			within = env.Config.Checks.Timeout
		}
		poll := chk.Poll
		if poll <= 0 {
			poll = env.Config.Checks.PollInterval
		}
		deadline := time.Now().Add(within)
		var lastOut string
		var lastErr error
		passed := false
		for {
			lastOut, lastErr = execScript(ctx, chk.Path, env)
			if lastErr == nil {
				passed = true
				break
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				break
			}
			t := time.NewTimer(poll)
			select {
			case <-t.C:
			case <-ctx.Done():
			}
			t.Stop()
		}
		if !passed {
			failures = append(failures, CheckFailure{
				Kind:    "eventually",
				Name:    chk.Name,
				Message: fmt.Sprintf("check did not pass within %s: %v", within, lastErr),
				Output:  lastOut,
			})
		}
	}
	for _, fc := range fnChecks {
		if fc.Kind != "eventually" {
			continue
		}
		within := env.Config.Checks.Timeout
		poll := env.Config.Checks.PollInterval
		deadline := time.Now().Add(within)
		var lastErr error
		passed := false
		for {
			lastErr = fc.Fn(ctx, env)
			if lastErr == nil {
				passed = true
				break
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				break
			}
			t := time.NewTimer(poll)
			select {
			case <-t.C:
			case <-ctx.Done():
			}
			t.Stop()
		}
		if !passed {
			failures = append(failures, CheckFailure{
				Kind:    "eventually",
				Name:    fc.Name,
				Message: fmt.Sprintf("check did not pass within %s: %v", within, lastErr),
			})
		}
	}
	return failures
}

func runFinalChecks(ctx context.Context, env RunEnv, checks []discoveredCheck, fnChecks []NamedCheckFunc) []CheckFailure {
	var failures []CheckFailure
	for _, chk := range checks {
		switch chk.Kind {
		case "final":
			out, err := execScript(ctx, chk.Path, env)
			if err != nil {
				failures = append(failures, CheckFailure{
					Kind:    "final",
					Name:    chk.Name,
					Message: err.Error(),
					Output:  out,
				})
			}
		case "sql":
			if f := runSQLCheck(ctx, env, chk); f != nil {
				failures = append(failures, *f)
			}
		}
	}
	for _, fc := range fnChecks {
		if fc.Kind != "" && fc.Kind != "final" {
			continue
		}
		if err := fc.Fn(ctx, env); err != nil {
			failures = append(failures, CheckFailure{
				Kind:    "final",
				Name:    fc.Name,
				Message: err.Error(),
			})
		}
	}
	return failures
}

func runSQLCheck(ctx context.Context, env RunEnv, chk discoveredCheck) *CheckFailure {
	sqlBytes, err := os.ReadFile(chk.Path)
	if err != nil {
		return &CheckFailure{Kind: "sql", Name: chk.Name, Message: err.Error()}
	}
	sqlText := strings.TrimSpace(string(sqlBytes))
	sqlSvc := env.Config.Checks.SQLService
	if sqlSvc == "" {
		// Infer DB service if one looks like postgres/mysql/sqlite.
		for _, s := range env.Config.Services {
			img := strings.ToLower(s.Image)
			if strings.Contains(img, "postgres") || strings.Contains(img, "mysql") || strings.Contains(img, "mariadb") || s.Name == "db" || s.Name == "postgres" {
				sqlSvc = s.Name
				break
			}
		}
	}
	if sqlSvc == "" {
		return &CheckFailure{Kind: "sql", Name: chk.Name, Message: "no checks.sql_service configured or inferred"}
	}

	var cmd []string
	if len(env.Config.Checks.SQLCommand) > 0 {
		cmd = append(append([]string(nil), env.Config.Checks.SQLCommand...), sqlText)
	} else {
		cmd = []string{"psql", "-U", "postgres", "-Atq", "-c", sqlText}
	}

	res, err := env.Driver.Exec(ctx, sqlSvc, cmd)
	if err != nil || res.ExitCode != 0 {
		msg := fmt.Sprintf("SQL exit=%d", res.ExitCode)
		if err != nil {
			msg = err.Error()
		}
		return &CheckFailure{
			Kind:    "sql",
			Name:    chk.Name,
			Message: msg,
			Output:  strings.TrimSpace(res.Stdout + "\n" + res.Stderr),
		}
	}

	trimmed := strings.TrimSpace(res.Stdout)
	switch chk.Expect {
	case "exit0":
		return nil
	case "zero":
		if trimmed != "" && trimmed != "0" {
			return &CheckFailure{
				Kind:    "sql",
				Name:    chk.Name,
				Message: fmt.Sprintf("expected 0 from SQL check, got %q", trimmed),
				Output:  trimmed,
			}
		}
	default: // "empty": violating rows returned -> failure
		if trimmed != "" {
			return &CheckFailure{
				Kind:    "sql",
				Name:    chk.Name,
				Message: "SQL invariant check returned violating rows",
				Output:  trimmed,
			}
		}
	}
	return nil
}

func scanContainerLogs(ctx context.Context, cfg *ComposeConfig, driver ContainerDriver) []CheckFailure {
	customPatterns := make([]*regexp.Regexp, 0, len(cfg.Checks.ErrorLogPatterns))
	for _, pat := range cfg.Checks.ErrorLogPatterns {
		if re, err := regexp.Compile(pat); err == nil {
			customPatterns = append(customPatterns, re)
		}
	}
	ignorePatterns := make([]*regexp.Regexp, 0, len(cfg.Checks.IgnoreLogPatterns))
	for _, pat := range cfg.Checks.IgnoreLogPatterns {
		if re, err := regexp.Compile(pat); err == nil {
			ignorePatterns = append(ignorePatterns, re)
		}
	}

	var failures []CheckFailure
	for _, svc := range cfg.Services {
		logs, err := driver.Logs(ctx, svc.Name, 500)
		if err != nil && logs == "" {
			continue
		}
		for _, line := range strings.Split(logs, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			ignored := false
			for _, ig := range ignorePatterns {
				if ig.MatchString(line) {
					ignored = true
					break
				}
			}
			if ignored {
				continue
			}
			matched := false
			for _, re := range defaultErrorLogPatterns {
				if re.MatchString(line) {
					matched = true
					break
				}
			}
			if !matched {
				for _, re := range customPatterns {
					if re.MatchString(line) {
						matched = true
						break
					}
				}
			}
			if matched {
				failures = append(failures, CheckFailure{
					Kind:    "logs",
					Name:    svc.Name,
					Message: "error pattern found in container logs",
					Output:  line,
				})
				break
			}
		}
	}
	return failures
}

func resolveComposePath(baseDir, p string) string {
	if p == "" || filepath.IsAbs(p) || baseDir == "" {
		return p
	}
	return filepath.Join(baseDir, p)
}

func execScript(ctx context.Context, scriptPath string, env RunEnv) (string, error) {
	absScript := scriptPath
	if abs, err := filepath.Abs(scriptPath); err == nil {
		absScript = abs
	}
	cmd := exec.CommandContext(ctx, absScript)
	if env.Config != nil && env.Config.BaseDir != "" {
		cmd.Dir = env.Config.BaseDir
	}
	cmd.Env = buildScriptEnv(env)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func buildScriptEnv(env RunEnv) []string {
	base := os.Environ()
	extra := []string{
		"KAVACH_RUN_ID=" + env.RunID,
		"KAVACH_STEP=" + strconv.Itoa(env.Step),
		"KAVACH_WORKLOAD_STEP=" + strconv.Itoa(env.Step),
		"KAVACH_TOTAL_STEPS=" + strconv.Itoa(env.TotalSteps),
		"KAVACH_ACKED=" + env.AckedFile,
		"KAVACH_FAILED=" + env.FailedFile,
		"KAVACH_UNKNOWN=" + env.UnknownFile,
	}

	var composeFile, projectName, workDir string
	if env.Config != nil {
		composeFile = env.Config.ComposeFile
		projectName = env.Config.ProjectName
		workDir = env.Config.BaseDir
	}
	if dd, ok := env.Driver.(*DockerDriver); ok && dd != nil {
		if composeFile == "" {
			composeFile = dd.ComposeFile
		}
		if projectName == "" {
			projectName = dd.ProjectName
		}
		if workDir == "" {
			workDir = dd.WorkDir
		}
	}
	if composeFile != "" && workDir != "" && !filepath.IsAbs(composeFile) {
		composeFile = filepath.Join(workDir, composeFile)
	}
	if composeFile != "" {
		extra = append(extra, "KAVACH_COMPOSE_FILE="+composeFile)
	}
	if projectName != "" {
		extra = append(extra, "KAVACH_COMPOSE_PROJECT="+projectName)
	}
	if workDir != "" {
		extra = append(extra, "KAVACH_WORK_DIR="+workDir)
	}

	acked, failed, unknown := readOutcomeLines(env.AckedFile), readOutcomeLines(env.FailedFile), readOutcomeLines(env.UnknownFile)
	extra = append(extra,
		"KAVACH_ACKED_COUNT="+strconv.Itoa(len(acked)),
		"KAVACH_FAILED_COUNT="+strconv.Itoa(len(failed)),
		"KAVACH_UNKNOWN_COUNT="+strconv.Itoa(len(unknown)),
	)

	keys := make([]string, 0, len(env.Proxies))
	for k := range env.Proxies {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		p := env.Proxies[k]
		if i == 0 {
			extra = append(extra, "KAVACH_PROXY_URL="+p.URL())
			extra = append(extra, "KAVACH_TARGET_URL="+p.URL())
		}
		envName := "KAVACH_PROXY_" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "_URL"
		extra = append(extra, envName+"="+p.URL())
	}
	if len(keys) == 0 && env.Config != nil && env.Config.Workload.HTTPTarget != "" {
		extra = append(extra, "KAVACH_TARGET_URL="+env.Config.Workload.HTTPTarget)
	}

	return append(base, extra...)
}

func parseOutcomesFromStdout(out string, env RunEnv) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "KAVACH_ACKED="):
			_ = env.RecordAcked(strings.TrimPrefix(line, "KAVACH_ACKED="))
		case strings.HasPrefix(line, "KAVACH_FAILED="):
			_ = env.RecordFailed(strings.TrimPrefix(line, "KAVACH_FAILED="))
		case strings.HasPrefix(line, "KAVACH_UNKNOWN="):
			_ = env.RecordUnknown(strings.TrimPrefix(line, "KAVACH_UNKNOWN="))
		}
	}
}

func collectOutcomes(ackedPath, failedPath, unknownPath string) OutcomeSummary {
	return OutcomeSummary{
		Acked:   readOutcomeLines(ackedPath),
		Failed:  readOutcomeLines(failedPath),
		Unknown: readOutcomeLines(unknownPath),
	}
}

func readOutcomeLines(path string) []string {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		out = append(out, line)
	}
	return out
}

// --- Standalone Zero-Kavach repro.sh Exporter ---

// ExportNativeRepro generates a standalone, zero-Kavach executable `repro.sh`
// in outDir that reproduces finding using plain `docker compose` / `docker` /
// `curl` / workload and check scripts. Returns the path to `repro.sh`.
func ExportNativeRepro(outDir string, cfg *ComposeConfig, finding Finding) (string, error) {
	if cfg == nil {
		return "", errors.New("compose: nil ComposeConfig")
	}
	if outDir == "" {
		outDir = filepath.Join(DefaultFindingsDir, finding.ID)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("compose: create repro dir: %w", err)
	}

	sched := finding.MinimalSchedule
	if sched.Seed == 0 && len(sched.Actions) == 0 {
		sched = finding.OriginalSchedule
	}

	composeFile := cfg.ComposeFile
	if composeFile == "" {
		composeFile = "compose.yaml"
	}
	project := cfg.ProjectName
	if project == "" {
		project = "kavach-repro"
	}

	svcMap := make(map[string]ServiceTarget, len(cfg.Services))
	for _, s := range cfg.Services {
		svcMap[s.Name] = s
	}

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Standalone Kavach Compose Repro Script (zero Kavach dependencies)\n")
	fmt.Fprintf(&b, "# Finding:  %s\n", finding.ID)
	fmt.Fprintf(&b, "# Schedule: %s\n", sched.String())
	if finding.Confirmed {
		fmt.Fprintf(&b, "# Confirmed: %d/%d runs failed\n", finding.ConfirmSuccesses, finding.ConfirmAttempts)
	}
	if len(finding.MinimalResult.Failures) > 0 {
		f := finding.MinimalResult.Failures[0]
		fmt.Fprintf(&b, "# Failure:  [%s] %s: %s\n", f.Kind, f.Name, f.Message)
	}
	b.WriteString("set -euo pipefail\n\n")
	fmt.Fprintf(&b, "COMPOSE_FILE=%q\n", composeFile)
	fmt.Fprintf(&b, "PROJECT_NAME=%q\n", project)
	b.WriteString("DC=\"docker compose -f $COMPOSE_FILE -p $PROJECT_NAME\"\n\n")
	b.WriteString("TMP_OUTCOMES=$(mktemp -d)\n")
	b.WriteString("export KAVACH_ACKED=\"$TMP_OUTCOMES/acked.txt\"\n")
	b.WriteString("export KAVACH_FAILED=\"$TMP_OUTCOMES/failed.txt\"\n")
	b.WriteString("export KAVACH_UNKNOWN=\"$TMP_OUTCOMES/unknown.txt\"\n")
	b.WriteString(": > \"$KAVACH_ACKED\"\n: > \"$KAVACH_FAILED\"\n: > \"$KAVACH_UNKNOWN\"\n\n")
	b.WriteString("cleanup() {\n  $DC down -v --remove-orphans >/dev/null 2>&1 || true\n  rm -rf \"$TMP_OUTCOMES\"\n}\ntrap cleanup EXIT\n\n")
	b.WriteString("echo \"==> Starting compose stack\"\n")
	b.WriteString("$DC up -d --wait --remove-orphans\n\n")

	// Group actions by step for deterministic reproduction.
	totalSteps := computeTotalSteps(cfg, sched)
	serialScripts, parallelScripts, _ := discoverWorkloadScripts(resolveComposePath(cfg.BaseDir, cfg.Workload.Dir))
	checks, _ := discoverChecks(resolveComposePath(cfg.BaseDir, cfg.Checks.Dir))

	// Start background workload scripts if present.
	if len(parallelScripts) > 0 {
		b.WriteString("echo \"==> Launching parallel workload scripts\"\n")
		b.WriteString("WL_PIDS=()\n")
		for _, sc := range parallelScripts {
			fmt.Fprintf(&b, "%q &\nWL_PIDS+=($!)\n", sc)
		}
		b.WriteByte('\n')
	}

	type pendingRec struct {
		act    FaultAction
		atStep int
	}
	var recs []pendingRec

	b.WriteString("echo \"==> Replaying fault schedule\"\n")
	for step := 1; step <= totalSteps; step++ {
		fmt.Fprintf(&b, "# --- Step %d ---\n", step)
		for _, r := range recs {
			if r.atStep != step {
				continue
			}
			switch r.act.Kind {
			case KindKill, KindTerm:
				fmt.Fprintf(&b, "$DC start %s\n", shellQuote(r.act.Service))
			case KindPartition:
				netName := firstServiceNetworkStr(svcMap[r.act.Service], project)
				fmt.Fprintf(&b, "CID=$($DC ps -q %s | head -n1)\ndocker network connect %s \"$CID\"\n", shellQuote(r.act.Service), shellQuote(netName))
			}
		}
		for _, act := range sched.Actions {
			if act.Step != step {
				continue
			}
			switch act.Kind {
			case KindKill:
				fmt.Fprintf(&b, "$DC kill -s SIGKILL %s\n", shellQuote(act.Service))
				if act.RecoverAfter > 0 {
					recs = append(recs, pendingRec{act: act, atStep: step + act.RecoverAfter})
				}
			case KindTerm:
				fmt.Fprintf(&b, "$DC kill -s SIGTERM %s\n", shellQuote(act.Service))
				if act.RecoverAfter > 0 {
					recs = append(recs, pendingRec{act: act, atStep: step + act.RecoverAfter})
				}
			case KindPause:
				fmt.Fprintf(&b, "$DC pause %s\nsleep %.3f\n$DC unpause %s\n",
					shellQuote(act.Service), act.Duration.Seconds(), shellQuote(act.Service))
			case KindPartition:
				netName := firstServiceNetworkStr(svcMap[act.Service], project)
				fmt.Fprintf(&b, "CID=$($DC ps -q %s | head -n1)\ndocker network disconnect -f %s \"$CID\"\n",
					shellQuote(act.Service), shellQuote(netName))
				if act.EndStep > 0 {
					recs = append(recs, pendingRec{act: act, atStep: act.EndStep})
				}
			case KindCorrupt:
				target := act.Target
				if target == "" {
					if svc, ok := svcMap[act.Service]; ok {
						if svc.CorruptDir != "" {
							target = svc.CorruptDir
						} else if len(svc.Volumes) > 0 {
							target = svc.Volumes[0]
						}
					}
				}
				if target == "" {
					target = "/var/lib/data"
				}
				fmt.Fprintf(&b, "# Corrupt %s (%s) on %s\n", target, act.CorruptMode, act.Service)
				switch act.CorruptMode {
				case CorruptTrunc:
					fmt.Fprintf(&b, "$DC exec -T %s sh -c 'f=$(find %s -type f -size +0c | sort | head -n1); [ -n \"$f\" ] && truncate -s 50%% \"$f\"'\n",
						shellQuote(act.Service), shellQuote(target))
				case CorruptZero:
					fmt.Fprintf(&b, "$DC exec -T %s sh -c 'f=$(find %s -type f -size +0c | sort | head -n1); [ -n \"$f\" ] && dd if=/dev/zero of=\"$f\" bs=64 count=1 conv=notrunc 2>/dev/null'\n",
						shellQuote(act.Service), shellQuote(target))
				default:
					fmt.Fprintf(&b, "$DC exec -T %s sh -c 'f=$(find %s -type f -size +0c | sort | head -n1); [ -n \"$f\" ] && printf \"\\\\377\" | dd of=\"$f\" bs=1 count=1 conv=notrunc 2>/dev/null'\n",
						shellQuote(act.Service), shellQuote(target))
				}
			case KindProxy:
				fmt.Fprintf(&b, "# Proxy fault at step %d: %s:%s (emulate via reverse proxy or tc/netem)\n",
					step, act.Service, act.ProxyFault)
			}
		}
		if step <= len(cfg.Workload.HTTPRequests) {
			st := cfg.Workload.HTTPRequests[step-1]
			target := cfg.Workload.HTTPTarget
			if target == "" {
				target = "http://127.0.0.1:8080"
			}
			urlStr := strings.TrimRight(target, "/") + "/" + strings.TrimLeft(st.Path, "/")
			method := st.Method
			if method == "" {
				method = "GET"
			}
			if st.Body != "" {
				fmt.Fprintf(&b, "curl -sS -X %s %s -d %s >/dev/null || true\n", method, shellQuote(urlStr), shellQuote(st.Body))
			} else {
				fmt.Fprintf(&b, "curl -sS -X %s %s >/dev/null || true\n", method, shellQuote(urlStr))
			}
		} else {
			b.WriteString("sleep 0.1\n")
		}
	}

	if len(serialScripts) > 0 {
		b.WriteString("\necho \"==> Running serial workload scripts\"\n")
		for _, sc := range serialScripts {
			fmt.Fprintf(&b, "%q\n", sc)
		}
	}
	if len(parallelScripts) > 0 {
		b.WriteString("\nfor pid in \"${WL_PIDS[@]}\"; do wait \"$pid\"; done\n")
	}

	b.WriteString("\necho \"==> Running verification checks\"\n")
	b.WriteString("FAILED=0\n")
	for _, chk := range checks {
		switch chk.Kind {
		case "final":
			fmt.Fprintf(&b, "%q || FAILED=1\n", chk.Path)
		case "eventually":
			fmt.Fprintf(&b, "DEADLINE=$((SECONDS + %d))\nuntil %q; do\n  if [ $SECONDS -ge $DEADLINE ]; then FAILED=1; break; fi\n  sleep 1\ndone\n",
				int(chk.Within.Seconds()), chk.Path)
		case "sql":
			sqlBytes, _ := os.ReadFile(chk.Path)
			sqlSvc := cfg.Checks.SQLService
			if sqlSvc == "" {
				sqlSvc = "db"
			}
			fmt.Fprintf(&b, "OUT=$($DC exec -T %s psql -U postgres -Atq -c %s)\nif [ -n \"$OUT\" ]; then echo \"SQL violation in %s: $OUT\"; FAILED=1; fi\n",
				shellQuote(sqlSvc), shellQuote(strings.TrimSpace(string(sqlBytes))), chk.Name)
		}
	}

	b.WriteString("\necho \"==> Scanning container logs for panics/fatals\"\n")
	for _, svc := range cfg.Services {
		fmt.Fprintf(&b, "if $DC logs --no-color --tail 200 %s | grep -qE 'panic:|fatal error:|OOMKilled|Segmentation fault'; then\n  echo \"Fatal log detected in %s\"\n  FAILED=1\nfi\n",
			shellQuote(svc.Name), svc.Name)
	}
	b.WriteString("\nexit $FAILED\n")

	outPath := filepath.Join(outDir, "repro.sh")
	if err := os.WriteFile(outPath, []byte(b.String()), 0o755); err != nil {
		return "", fmt.Errorf("compose: write repro.sh: %w", err)
	}
	return outPath, nil
}

func firstServiceNetworkStr(svc ServiceTarget, project string) string {
	if len(svc.Networks) > 0 {
		return svc.Networks[0]
	}
	if project != "" {
		return project + "_default"
	}
	return "default"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
