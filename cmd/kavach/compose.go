package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/compose"
)

const composeUsage = `kavach compose orchestrates black-box Docker Compose fault exploration.

Usage:
  kavach compose init    [--dir .] [--file compose.yaml] [--compose compose.yaml] [--auto] [--json]
  kavach compose run     [--dir .] [--config .kavach/compose.yaml] [--schedule SCHED] [--capture-dir DIR] [--keep-capsules] [--json]
  kavach compose explore [--dir .] [--config .kavach/compose.yaml] [--trials N] [--seed S] [--max-faults N] [--confirm N]
                         [--without kind,...] [--no-shrink] [--no-baseline] [--out DIR] [--capture-dir DIR] [--stop-on-first] [--json]
`

func cmdCompose(u ui, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, composeUsage)
		return exitUsage
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "init":
		return cmdComposeInit(u, args, stdout, stderr)
	case "run":
		return cmdComposeRun(u, args, stdout, stderr, nil)
	case "explore":
		return cmdComposeExplore(u, args, stdout, stderr, nil)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, composeUsage)
		return exitPass
	}
	fmt.Fprintf(stderr, "kavach compose: unknown subcommand %q\n\n%s", sub, composeUsage)
	return exitUsage
}

func cmdComposeInit(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("compose init", stderr)
	dir := fs.String("dir", ".", "repository root directory")
	file := fs.String("file", "", "path to docker-compose.yml / compose.yaml (auto-detected if omitted)")
	composeAlias := fs.String("compose", "", "alias for --file")
	auto := fs.Bool("auto", false, "also scaffold starter smoke workload and check scripts")
	asJSON := fs.Bool("json", false, "print init result as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 1 {
		fmt.Fprintf(stderr, "kavach compose init: expected at most one directory argument, got %d\n", len(pos))
		return exitUsage
	}
	composeFile := *file
	if *composeAlias != "" {
		if composeFile != "" && composeFile != *composeAlias {
			fmt.Fprintf(stderr, "kavach compose init: conflicting --file (%s) and --compose (%s)\n", composeFile, *composeAlias)
			return exitUsage
		}
		composeFile = *composeAlias
	}
	targetDir := *dir
	if len(pos) == 1 {
		targetDir = pos[0]
	}

	res, err := compose.Init(targetDir, composeFile, *auto)
	if err != nil {
		fmt.Fprintf(stderr, "kavach compose init: %v\n", err)
		return exitError
	}
	if *asJSON {
		return writeJSON(stdout, stderr, res)
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH COMPOSE INIT")
	fmt.Fprintf(stdout, "%s%s\n", u.label("compose", 12), res.ComposeFile)
	fmt.Fprintf(stdout, "%s%s\n", u.label("config", 12), res.ConfigPath)
	fmt.Fprintf(stdout, "%s%s\n", u.label("workload", 12), res.WorkloadDir)
	fmt.Fprintf(stdout, "%s%s\n", u.label("checks", 12), res.ChecksDir)
	if len(res.CreatedFiles) > 0 {
		fmt.Fprintf(stdout, "%s%s\n", u.label("created", 12), strings.Join(res.CreatedFiles, ", "))
	}
	return exitPass
}

func resolveEffectiveComposeConfig(dir, cfgPath string) (effectiveCfgPath string, baseDir string) {
	effectiveCfgPath = cfgPath
	if dir != "" && cfgPath == compose.DefaultComposeConfig {
		effectiveCfgPath = filepath.Join(dir, compose.DefaultComposeConfig)
	}
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			baseDir = abs
		} else {
			baseDir = dir
		}
	}
	return effectiveCfgPath, baseDir
}

func cmdComposeRun(u ui, args []string, stdout, stderr io.Writer, driverOverride compose.ContainerDriver) int {
	fs := newFlags("compose run", stderr)
	dir := fs.String("dir", "", "project directory containing .kavach/compose.yaml")
	cfgPath := fs.String("config", compose.DefaultComposeConfig, "path to .kavach/compose.yaml")
	schedStr := fs.String("schedule", "", "fault schedule grammar string (empty runs clean baseline)")
	captureDir := fs.String("capture-dir", "", "optional directory to capture per-run .kavach proxy capsules")
	keepCapsules := fs.Bool("keep-capsules", false, "keep captured capsules for passing runs too")
	asJSON := fs.Bool("json", false, "print run result as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "kavach compose run: unexpected positional arguments %v\n", pos)
		return exitUsage
	}

	effectiveCfgPath, baseDir := resolveEffectiveComposeConfig(*dir, *cfgPath)
	cfg, err := compose.LoadComposeConfig(effectiveCfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "kavach compose run: %v\n", err)
		return exitError
	}
	if baseDir != "" {
		cfg.BaseDir = baseDir
	}

	var sched compose.Schedule
	if strings.TrimSpace(*schedStr) != "" {
		sched, err = compose.ParseSchedule(*schedStr)
		if err != nil {
			fmt.Fprintf(stderr, "kavach compose run: invalid schedule: %v\n", err)
			return exitUsage
		}
	}

	driver := driverOverride
	if driver == nil {
		workDir := cfg.BaseDir
		if workDir == "" {
			workDir = filepath.Dir(filepath.Dir(effectiveCfgPath))
		}
		driver = compose.NewDockerDriver(cfg.ComposeFile, cfg.ProjectName, workDir)
	}

	start := time.Now()
	res, err := compose.RunSchedule(context.Background(), cfg, driver, sched, compose.ExploreOptions{
		CaptureDir:   *captureDir,
		KeepCapsules: *keepCapsules,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach compose run: %v\n", err)
		return exitError
	}
	wall := time.Since(start)

	if *asJSON {
		if writeJSON(stdout, stderr, map[string]any{
			"config_path":   effectiveCfgPath,
			"schedule":      res.Schedule,
			"passed":        res.Passed,
			"failures":      res.Failures,
			"outcomes":      res.Outcomes,
			"capsule_paths": res.CapsulePaths,
			"duration":      res.Duration,
			"wall_ms":       ms(wall),
		}) != exitPass {
			return exitError
		}
	} else {
		u.printBanner(stdout)
		u.header(stdout, "KAVACH COMPOSE RUN")
		fmt.Fprintf(stdout, "%s%s\n", u.label("config", 12), effectiveCfgPath)
		fmt.Fprintf(stdout, "%s%s\n", u.label("schedule", 12), orDash(res.Schedule.String()))
		st := u.paint("PASS", ansiBold, ansiGreen)
		if !res.Passed {
			st = u.paint("FAIL", ansiBold, ansiRed)
		}
		fmt.Fprintf(stdout, "%s%s\n", u.label("result", 12), st)
		for _, fl := range res.Failures {
			fmt.Fprintf(stdout, "  %s [%s] %s: %s\n", u.paint("✗", ansiRed), fl.Kind, fl.Name, fl.Message)
		}
		fmt.Fprintf(stdout, "%s%.1f ms\n", u.label("wall", 12), ms(wall))
	}

	if res.Passed {
		return exitPass
	}
	return exitFail
}

func cmdComposeExplore(u ui, args []string, stdout, stderr io.Writer, driverOverride compose.ContainerDriver) int {
	fs := newFlags("compose explore", stderr)
	dir := fs.String("dir", "", "project directory containing .kavach/compose.yaml")
	cfgPath := fs.String("config", compose.DefaultComposeConfig, "path to .kavach/compose.yaml")
	trials := fs.Int("trials", 0, "number of fault schedules to explore (defaults to config)")
	seed := fs.Int64("seed", 0, "seed for schedule generation (defaults to config)")
	maxFaults := fs.Int("max-faults", 0, "max fault actions per schedule (defaults to config)")
	confirmRuns := fs.Int("confirm", 0, "confirmation runs per finding (defaults to config)")
	var withoutFlags stringList
	fs.Var(&withoutFlags, "without", "comma-separated fault kinds to exclude")
	noShrink := fs.Bool("no-shrink", false, "disable ddmin schedule shrinking")
	noBaseline := fs.Bool("no-baseline", false, "skip initial baseline check")
	outDir := fs.String("out", "", "directory to export standalone repro.sh bundles")
	captureDir := fs.String("capture-dir", "", "optional directory for proxy .kavach capsules")
	stopOnFirst := fs.Bool("stop-on-first", false, "stop exploration after first finding")
	asJSON := fs.Bool("json", false, "print exploration report as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "kavach compose explore: unexpected positional arguments %v\n", pos)
		return exitUsage
	}

	effectiveCfgPath, baseDir := resolveEffectiveComposeConfig(*dir, *cfgPath)
	cfg, err := compose.LoadComposeConfig(effectiveCfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "kavach compose explore: %v\n", err)
		return exitError
	}
	if baseDir != "" {
		cfg.BaseDir = baseDir
	}
	if *noBaseline {
		cfg.Explore.VerifyBaseline = false
	}
	if *noShrink {
		cfg.Explore.Shrink = false
	}

	driver := driverOverride
	if driver == nil {
		workDir := cfg.BaseDir
		if workDir == "" {
			workDir = filepath.Dir(filepath.Dir(effectiveCfgPath))
		}
		driver = compose.NewDockerDriver(cfg.ComposeFile, cfg.ProjectName, workDir)
	}

	opts := compose.ExploreOptions{
		Trials:         *trials,
		Seed:           *seed,
		MaxFaults:      *maxFaults,
		ConfirmRuns:    *confirmRuns,
		Shrink:         !*noShrink && cfg.Explore.Shrink,
		VerifyBaseline: !*noBaseline && cfg.Explore.VerifyBaseline,
		ExcludeKinds:   splitCommaFlags(withoutFlags),
		CaptureDir:     *captureDir,
		StopOnFirst:    *stopOnFirst,
	}

	start := time.Now()
	rep, err := compose.Explore(context.Background(), cfg, driver, opts)
	if err != nil {
		fmt.Fprintf(stderr, "kavach compose explore: %v\n", err)
		return exitError
	}
	wall := time.Since(start)

	reproDirs := map[string]string{}
	exportBase := *outDir
	if exportBase == "" {
		exportBase = cfg.Explore.OutputDir
	}
	if exportBase != "" && len(rep.Findings) > 0 {
		for _, f := range rep.Findings {
			fDir := filepath.Join(exportBase, f.ID)
			if _, err := compose.ExportNativeRepro(fDir, cfg, f); err == nil {
				reproDirs[f.ID] = fDir
			}
		}
	}

	passed := rep.BaselinePassed && len(rep.Findings) == 0
	if *asJSON {
		if writeJSON(stdout, stderr, map[string]any{
			"config_path":     effectiveCfgPath,
			"baseline_passed": rep.BaselinePassed,
			"baseline_result": rep.BaselineResult,
			"trials_run":      rep.TrialsRun,
			"findings":        rep.Findings,
			"repro_dirs":      reproDirs,
			"passed":          passed,
			"duration":        rep.Duration,
			"wall_ms":         ms(wall),
		}) != exitPass {
			return exitError
		}
	} else {
		u.printBanner(stdout)
		u.header(stdout, "KAVACH COMPOSE EXPLORE")
		fmt.Fprintf(stdout, "%s%s\n", u.label("config", 12), effectiveCfgPath)
		fmt.Fprintf(stdout, "%s%v\n", u.label("baseline", 12), rep.BaselinePassed)
		fmt.Fprintf(stdout, "%s%d trials · %d finding(s)\n", u.label("summary", 12), rep.TrialsRun, len(rep.Findings))
		for _, f := range rep.Findings {
			fmt.Fprintf(stdout, "\n  %s confirmed=%v (%d/%d) schedule=%s\n",
				u.paint(f.ID, ansiBold, ansiRed), f.Confirmed, f.ConfirmSuccesses, f.ConfirmAttempts, f.MinimalSchedule.String())
			if dir := reproDirs[f.ID]; dir != "" {
				fmt.Fprintf(stdout, "    repro: %s/repro.sh\n", dir)
			}
		}
		fmt.Fprintf(stdout, "%s%.1f ms\n", u.label("wall", 12), ms(wall))
	}

	if passed {
		return exitPass
	}
	return exitFail
}

// Keep unused os import check clean if needed
var _ = os.ErrNotExist
