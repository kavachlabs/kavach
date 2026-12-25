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

var defaultErrorLogPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bpanic:\s`),
	regexp.MustCompile(`(?i)\bfatal error:\s`),
	regexp.MustCompile(`(?i)\b(FATAL|PANIC)\b`),
	regexp.MustCompile(`(?i)segmentation fault`),
	regexp.MustCompile(`(?i)OOMKilled`),
	regexp.MustCompile(`UnhandledPromiseRejection`),
	regexp.MustCompile(`Traceback \(most recent call last\)`),
}

var kavachDirectiveRe = regexp.MustCompile(`(?m)^(?:#|--|//)\s*kavach:\s*(.+)$`)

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
		info, ierr := e.Info()
		if ierr != nil || info.Mode()&0o111 == 0 {
			continue
		}
		full := filepath.Join(dir, name)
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
	record := func(script, out string, err error) {
		parseOutcomesFromStdout(out, env)
		for _, v := range reportedViolations(out) {
			failures = append(failures, CheckFailure{Kind: "outcome", Name: filepath.Base(script), Message: v, Output: out})
		}
		if err != nil {
			failures = append(failures, CheckFailure{
				Kind:    "workload",
				Name:    filepath.Base(script),
				Message: err.Error(),
				Output:  out,
			})
		}
	}
	for _, script := range serial {
		out, err := execScript(ctx, script, env)
		record(script, out, err)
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
				record(sc, out, err)
				mu.Unlock()
			}(script)
		}
		wg.Wait()
	}
	return failures
}

func sortedProxyNames(proxies map[string]*FaultProxy) []string {
	keys := make([]string, 0, len(proxies))
	for k := range proxies {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func runBuiltinHTTPWorkload(ctx context.Context, env RunEnv, steps []HTTPWorkloadStep, totalSteps int, onStep func(int), afterStep func(int)) error {
	baseURL := env.Config.Workload.HTTPTarget
	if baseURL == "" {
		if keys := sortedProxyNames(env.Proxies); len(keys) > 0 {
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
				switch {
				case st.ExpectedStatus > 0 && resp.StatusCode == st.ExpectedStatus,
					resp.StatusCode >= 200 && resp.StatusCode < 300:
					_ = env.RecordAcked(opID)
				case resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout:
					_ = env.RecordUnknown(opID)
				default:
					_ = env.RecordFailed(opID)
				}
			}
		}
		afterStep(step)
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
			out = append(out, discoveredCheck{Kind: "always", Path: full, Name: name})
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
			out = append(out, discoveredCheck{Kind: "final", Path: full, Name: name})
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
	for _, m := range kavachDirectiveRe.FindAllStringSubmatch(head, -1) {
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
		if out, err := execScript(ctx, chk.Path, env); err != nil {
			failures = append(failures, CheckFailure{Kind: "always", Name: chk.Name, Message: err.Error(), Output: out})
		}
	}
	for _, fc := range fnChecks {
		if fc.Kind != "always" {
			continue
		}
		if err := fc.Fn(ctx, env); err != nil {
			failures = append(failures, CheckFailure{Kind: "always", Name: fc.Name, Message: err.Error()})
		}
	}
	return failures
}

func pollUntilPass(ctx context.Context, within, poll time.Duration, fn func() (string, error)) (bool, string, error) {
	deadline := time.Now().Add(within)
	for {
		out, err := fn()
		if err == nil {
			return true, out, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false, out, err
		}
		t := time.NewTimer(poll)
		select {
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
}

func runEventuallyChecks(ctx context.Context, env RunEnv, checks []discoveredCheck, fnChecks []NamedCheckFunc) []CheckFailure {
	var failures []CheckFailure
	for _, chk := range checks {
		if chk.Kind != "eventually" {
			continue
		}
		within := firstPositive(chk.Within, env.Config.Checks.Timeout)
		poll := firstPositive(chk.Poll, env.Config.Checks.PollInterval)
		if ok, out, err := pollUntilPass(ctx, within, poll, func() (string, error) {
			return execScript(ctx, chk.Path, env)
		}); !ok {
			failures = append(failures, CheckFailure{
				Kind:    "eventually",
				Name:    chk.Name,
				Message: fmt.Sprintf("check did not pass within %s: %v", within, err),
				Output:  out,
			})
		}
	}
	for _, fc := range fnChecks {
		if fc.Kind != "eventually" {
			continue
		}
		within := env.Config.Checks.Timeout
		poll := env.Config.Checks.PollInterval
		if ok, _, err := pollUntilPass(ctx, within, poll, func() (string, error) {
			return "", fc.Fn(ctx, env)
		}); !ok {
			failures = append(failures, CheckFailure{
				Kind:    "eventually",
				Name:    fc.Name,
				Message: fmt.Sprintf("check did not pass within %s: %v", within, err),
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
			if out, err := execScript(ctx, chk.Path, env); err != nil {
				failures = append(failures, CheckFailure{Kind: "final", Name: chk.Name, Message: err.Error(), Output: out})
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
			failures = append(failures, CheckFailure{Kind: "final", Name: fc.Name, Message: err.Error()})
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
		for _, s := range env.Config.Services {
			if isSQLImage(strings.ToLower(s.Image)) || s.Name == "db" || s.Name == "postgres" {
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

func compileRegexps(patterns []string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, pat := range patterns {
		if re, err := regexp.Compile(pat); err == nil {
			out = append(out, re)
		}
	}
	return out
}

func matchesAny(patterns []*regexp.Regexp, line string) bool {
	for _, re := range patterns {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

func scanContainerLogs(ctx context.Context, cfg *ComposeConfig, driver ContainerDriver) []CheckFailure {
	customPatterns := compileRegexps(cfg.Checks.ErrorLogPatterns)
	ignorePatterns := compileRegexps(cfg.Checks.IgnoreLogPatterns)

	var failures []CheckFailure
	for _, svc := range cfg.Services {
		logs, err := driver.Logs(ctx, svc.Name, 500)
		if err != nil && logs == "" {
			continue
		}
		for _, line := range strings.Split(logs, "\n") {
			if strings.TrimSpace(line) == "" || matchesAny(ignorePatterns, line) {
				continue
			}
			if matchesAny(defaultErrorLogPatterns, line) || matchesAny(customPatterns, line) {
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

// --- Script Execution & Outcomes ---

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
	batchSize, order := env.Schedule.variation()
	if env.Config != nil {
		batchSize, order = effectiveVariation(env.Config, env.Schedule)
	}
	extra := []string{
		"KAVACH_SEED=" + strconv.FormatInt(env.Schedule.Seed, 10),
		"KAVACH_BATCH_SIZE=" + strconv.Itoa(max(batchSize, 1)),
		"KAVACH_ORDER=" + order,
		"KAVACH_BATCH_DIR=" + env.BatchDir,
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

	extra = append(extra,
		"KAVACH_ACKED_COUNT="+strconv.Itoa(len(readOutcomeLines(env.AckedFile))),
		"KAVACH_FAILED_COUNT="+strconv.Itoa(len(readOutcomeLines(env.FailedFile))),
		"KAVACH_UNKNOWN_COUNT="+strconv.Itoa(len(readOutcomeLines(env.UnknownFile))),
	)

	keys := sortedProxyNames(env.Proxies)
	for i, k := range keys {
		p := env.Proxies[k]
		if i == 0 {
			extra = append(extra, "KAVACH_PROXY_URL="+p.URL(), "KAVACH_TARGET_URL="+p.URL())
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

// reportedViolations returns the KAVACH_VIOLATION= lines of a workload script:
// a check of its own that failed, as opposed to the script itself failing.
func reportedViolations(out string) []string {
	var msgs []string
	for _, line := range strings.Split(out, "\n") {
		if msg, ok := strings.CutPrefix(strings.TrimSpace(line), "KAVACH_VIOLATION="); ok {
			msgs = append(msgs, msg)
		}
	}
	return msgs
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
