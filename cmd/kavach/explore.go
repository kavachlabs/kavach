package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/internal/kreport"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func cmdExplore(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("explore", stderr)
	bin := fs.String("bin", os.Getenv("KAVACH_BIN"), "host command (kavach-host is appended)")
	invariantsPath := fs.String("invariants", "", "path to .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	budget := fs.Int("budget", replay.DefaultExploreBudget, "maximum perturbed schedules to evaluate")
	seed := fs.Int64("seed", 1, "deterministic PRNG seed for exploration schedules")
	var withoutFlags stringList
	fs.Var(&withoutFlags, "without", "comma-separated mutation kinds to omit (schrodinger,gateway_fault,batch_commit_advance,clock,field,pair,move,drop,duplicate)")
	rebaseTimestamps := fs.Bool("rebase-timestamps", false, "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) before exploring")
	knownPath := fs.String("known-findings", "", "path to .kavach/known-findings.yaml (auto-detected if present; \"none\" disables)")
	outDir := fs.String("out", "", "directory to save shrunk finding .kavach files (default: temp dir when findings occur)")
	noShrink := fs.Bool("no-shrink", false, "skip automatic ddmin shrinking of unique findings")
	shrinkFields := fs.Bool("shrink-fields", false, "also minimize JSON payload fields when auto-shrinking")
	climb := fs.Bool("climb", false, "enable Phase 2 SeedPool hill climbing over passing Phase 1 schedules")
	climbBudget := fs.Int("climb-budget", 0, "maximum Phase 2 climb schedules to evaluate (default: --budget)")
	target := fs.String("target", replay.TargetNovelty, "climb feedback target: novelty, margin, or amplification")
	poolKind := fs.String("pool", replay.PoolHeap, "climb SeedPool strategy: heap or fifo")
	maxAmplification := fs.Float64("max-amplification", 0, "fail with work_amplification when (gateway calls + emits)/baseline exceeds X (0 disables)")
	coverMode := fs.String("cover", "", "collect subprocess coverage during exploration: go, node, or auto")
	causality := fs.Bool("causality", false, "run prefix causality analysis on newly discovered findings")
	mdOut := fs.String("md", "", "optional path to write a Markdown summary report")
	asJSON := fs.Bool("json", false, "print exploration report as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) == 0 {
		fmt.Fprintln(stderr, "kavach explore: expected at least one capsule path")
		return exitUsage
	}
	if strings.TrimSpace(*bin) == "" {
		fmt.Fprintln(stderr, "kavach explore: --bin or KAVACH_BIN is required")
		return exitError
	}
	if *budget < 1 {
		fmt.Fprintln(stderr, "kavach explore: --budget must be >= 1")
		return exitUsage
	}
	if *climbBudget < 0 {
		fmt.Fprintln(stderr, "kavach explore: --climb-budget must be >= 0")
		return exitUsage
	}
	if *maxAmplification < 0 {
		fmt.Fprintln(stderr, "kavach explore: --max-amplification must be >= 0")
		return exitUsage
	}
	normTarget, normPool, normCover, err := normalizeExploreModes(*target, *poolKind, *coverMode)
	if err != nil {
		fmt.Fprintf(stderr, "kavach explore: %v\n", err)
		return exitUsage
	}

	capsules, err := expandCapsulePaths(pos)
	if err != nil {
		fmt.Fprintf(stderr, "kavach explore: %v\n", err)
		return exitError
	}

	invPath := resolveInvariantsPath(*invariantsPath, capsules[0])
	kfPath := resolveKnownFindingsPath(*knownPath, capsules[0])
	excludeKinds := splitCommaFlags(withoutFlags)

	start := time.Now()
	rep, err := runExploreCommand(exploreCommandParams{
		Capsules:          capsules,
		Bin:               *bin,
		InvariantsPath:    invPath,
		KnownFindingsPath: kfPath,
		Budget:            *budget,
		Seed:              *seed,
		ExcludeKinds:      excludeKinds,
		RebaseTimestamps:  *rebaseTimestamps,
		OutDir:            *outDir,
		NoShrink:          *noShrink,
		ShrinkFields:      *shrinkFields,
		Climb:             *climb,
		ClimbBudget:       *climbBudget,
		Target:            normTarget,
		Pool:              normPool,
		MaxAmplification:  *maxAmplification,
		Cover:             normCover,
		Causality:         *causality,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach explore: %v\n", err)
		return exitError
	}
	wall := time.Since(start)

	payload := exploreJSONPayload(rep, *bin, capsules, wall)

	if *outDir != "" {
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			fmt.Fprintf(stderr, "kavach explore: create %s: %v\n", *outDir, err)
			return exitError
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "kavach explore: marshal exploration.json: %v\n", err)
			return exitError
		}
		expPath := filepath.Join(*outDir, "exploration.json")
		if err := os.WriteFile(expPath, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintf(stderr, "kavach explore: write %s: %v\n", expPath, err)
			return exitError
		}
	}

	if *mdOut != "" {
		raw, err := json.Marshal(payload)
		if err != nil {
			fmt.Fprintf(stderr, "kavach explore: marshal report: %v\n", err)
			return exitError
		}
		md, err := kreport.Render(raw, kreport.RenderOptions{
			Format: kreport.FormatMarkdown,
			Kind:   kreport.KindExplore,
			Bin:    *bin,
		})
		if err != nil {
			fmt.Fprintf(stderr, "kavach explore: render markdown: %v\n", err)
			return exitError
		}
		if dir := filepath.Dir(*mdOut); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				fmt.Fprintf(stderr, "kavach explore: %v\n", err)
				return exitError
			}
		}
		if err := os.WriteFile(*mdOut, []byte(md), 0o644); err != nil {
			fmt.Fprintf(stderr, "kavach explore: write %s: %v\n", *mdOut, err)
			return exitError
		}
	}

	if *asJSON {
		if writeJSON(stdout, stderr, payload) != exitPass {
			return exitError
		}
	} else {
		u.printBanner(stdout)
		u.header(stdout, "KAVACH EXPLORE")
		fmt.Fprintf(stdout, "%s%d capsule(s) · budget %d · seed %d · ran %d schedule(s)\n",
			u.label("scope", 12), rep.CapsulesScanned, rep.Budget, rep.Seed, rep.SchedulesRun)
		if invPath != "" {
			fmt.Fprintf(stdout, "%s%s\n", u.label("invariants", 12), invPath)
		}
		if kfPath != "" {
			fmt.Fprintf(stdout, "%s%s\n", u.label("known", 12), kfPath)
		}
		if len(excludeKinds) > 0 {
			fmt.Fprintf(stdout, "%s%s\n", u.label("without", 12), strings.Join(excludeKinds, ", "))
		}
		resLabel := u.paint("PASS", ansiBold, ansiGreen)
		if !rep.Passed {
			resLabel = u.paint("FAIL", ansiBold, ansiRed)
		}
		fmt.Fprintf(stdout, "%s%s  %s\n", u.label("result", 12), resLabel, rep.Summary)
		if rep.Climb != nil {
			fmt.Fprintf(stdout, "%starget=%s · rounds=%d · schedules=%d · seeds=%d · max_hops=%d · best_score=%.3f\n",
				u.label("climb", 12), rep.Climb.Target, rep.Climb.Rounds, rep.Climb.Schedules,
				rep.Climb.SeedsInvested, rep.Climb.MaxHopsReached, rep.Climb.BestScore)
		}

		for _, f := range rep.Findings {
			col := ansiRed
			if f.Status == replay.FindingStatusPreExisting {
				col = ansiYellow
			}
			stepsInfo := fmt.Sprintf("%d steps", f.OriginalSteps)
			if f.Shrunk {
				stepsInfo = fmt.Sprintf("%d→%d steps (shrunk)", f.OriginalSteps, f.ShrunkSteps)
			}
			kindDesc := orDash(f.Kind)
			if f.RetryDomain != "" {
				kindDesc += " · " + f.RetryDomain
			}
			if f.Hops > 0 {
				fmt.Fprintf(stdout, "\n  %s [%s] (%s · %s · hops=%d · hits=%d)\n",
					u.paint(f.ID, ansiBold, col), u.paint(f.Status, col), kindDesc, stepsInfo, f.Hops, f.HitCount)
			} else {
				fmt.Fprintf(stdout, "\n  %s [%s] (%s · %s · hits=%d)\n",
					u.paint(f.ID, ansiBold, col), u.paint(f.Status, col), kindDesc, stepsInfo, f.HitCount)
			}
			fmt.Fprintf(stdout, "    signature: %s\n", f.Signature)
			if f.Mutation != "" {
				fmt.Fprintf(stdout, "    trigger:   %s\n", f.Mutation)
			}
			if f.Reason != "" {
				fmt.Fprintf(stdout, "    reason:    %s\n", f.Reason)
			}
			if f.Causality != nil {
				if f.Causality.Jump != nil {
					fmt.Fprintf(stdout, "    causality: jump at seq %d (prefix %d: %.0f%% -> %.0f%% across %d replays)\n",
						f.Causality.Jump.Seq, f.Causality.Jump.Prefix, f.Causality.Jump.Before*100, f.Causality.Jump.After*100, f.Causality.Replays)
				} else {
					fmt.Fprintf(stdout, "    causality: %d point(s), %d replays\n", len(f.Causality.Points), f.Causality.Replays)
				}
			}
			if f.SavedFile != "" {
				fmt.Fprintf(stdout, "    replay:    kavach replay %s --bin %s\n", f.SavedFile, *bin)
			}
		}

		if rep.SuppressedDuplicates > 0 || len(rep.Informational) > 0 {
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "%s%d idempotent duplicate emit(s) downgraded to informational\n",
				u.label("suppressed", 12), rep.SuppressedDuplicates)
			for _, inf := range rep.Informational {
				fmt.Fprintf(stdout, "  %s sink=%s domain=%s count=%d",
					u.paint("["+inf.Code+"]", ansiCyan), orDash(inf.Sink), orDash(inf.RetryDomain), inf.Count)
				if inf.Rule != "" {
					fmt.Fprintf(stdout, " rule=%s", inf.Rule)
				}
				if inf.DedupKey != "" {
					fmt.Fprintf(stdout, " dedup_key=%s", inf.DedupKey)
				}
				fmt.Fprintln(stdout)
				if inf.Message != "" {
					fmt.Fprintf(stdout, "            %s\n", u.paint(inf.Message, ansiDim))
				}
			}
		}

		if len(rep.Warnings) > 0 {
			fmt.Fprintln(stdout)
			printWarningsBlock(u, stdout, 12, rep.Warnings, false)
		}

		if len(rep.Fixed) > 0 {
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "%s%d known finding(s) did not reproduce (fixed)\n", u.label("fixed", 12), len(rep.Fixed))
			for _, f := range rep.Fixed {
				fmt.Fprintf(stdout, "  %s %s\n", u.paint("✓", ansiGreen), f.Signature)
			}
		}

		if len(rep.InvariantStats) > 0 {
			fmt.Fprintln(stdout)
			printInvariantStatsBlock(u, stdout, "invariants", rep.InvariantStats)
		}
		if rep.Coverage != nil {
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "%s%s · %d/%d blocks (%.1f%%)\n",
				u.label("coverage", 12), rep.Coverage.Mode, rep.Coverage.BlocksCovered, rep.Coverage.BlocksTotal, rep.Coverage.Pct)
		}
		if len(rep.UncoveredHandlers) > 0 {
			limit := len(rep.UncoveredHandlers)
			if limit > 10 {
				limit = 10
			}
			fmt.Fprintf(stdout, "%stop %d uncovered handler(s) (of %d)\n", u.label("uncovered", 12), limit, len(rep.UncoveredHandlers))
			for _, uh := range rep.UncoveredHandlers[:limit] {
				fmt.Fprintf(stdout, "  %-32s %s:%d (%d uncovered block(s))\n", uh.Func, uh.File, uh.Line, uh.Blocks)
			}
		}
		fmt.Fprintf(stdout, "%s%s\n", u.label("wall", 12), u.paint(fmt.Sprintf("%.1f ms", ms(wall)), ansiYellow))
	}

	if rep.Passed {
		return exitPass
	}
	return exitFail
}

func normalizeExploreModes(target, poolKind, cover string) (string, string, string, error) {
	normTarget := strings.ToLower(strings.TrimSpace(target))
	switch normTarget {
	case "", replay.TargetNovelty, replay.TargetMargin, replay.TargetAmplification:
	default:
		return "", "", "", fmt.Errorf("unsupported target %q (want novelty, margin, or amplification)", target)
	}
	normPool := strings.ToLower(strings.TrimSpace(poolKind))
	switch normPool {
	case "", replay.PoolHeap, replay.PoolFifo:
	default:
		return "", "", "", fmt.Errorf("unsupported pool %q (want heap or fifo)", poolKind)
	}
	normCover := strings.ToLower(strings.TrimSpace(cover))
	switch normCover {
	case "", string(replay.CoverageModeGo), string(replay.CoverageModeNode), string(replay.CoverageModeAuto):
	default:
		return "", "", "", fmt.Errorf("unsupported cover mode %q (want go, node, or auto)", cover)
	}
	return normTarget, normPool, normCover, nil
}

type exploreCommandParams struct {
	Capsules          []string
	Bin               string
	InvariantsPath    string
	KnownFindingsPath string
	Budget            int
	Seed              int64
	ExcludeKinds      []string
	RebaseTimestamps  bool
	OutDir            string
	NoShrink          bool
	ShrinkFields      bool
	Climb             bool
	ClimbBudget       int
	Target            string
	Pool              string
	MaxAmplification  float64
	Cover             string
	Causality         bool
}

func runExploreCommand(p exploreCommandParams) (*replay.ExploreReport, error) {
	if len(p.Capsules) == 0 {
		return nil, errors.New("at least one capsule is required")
	}
	if strings.TrimSpace(p.Bin) == "" {
		return nil, errors.New("host command (--bin or KAVACH_BIN) is required")
	}
	journals := make([]*journal.Journal, len(p.Capsules))
	for i, c := range p.Capsules {
		j, err := journal.ReadFile(c)
		if err != nil {
			return nil, err
		}
		journals[i] = j
	}
	var replayFn replay.ReplayFunc
	var covCol *replay.CoverageCollector
	if p.Cover != "" {
		coverDir, err := os.MkdirTemp("", "kavach-cover-")
		if err != nil {
			return nil, fmt.Errorf("create coverage workdir: %w", err)
		}
		defer os.RemoveAll(coverDir)
		covCol, err = replay.NewCoverageCollector(replay.CoverageMode(p.Cover), coverDir)
		if err != nil {
			return nil, err
		}
		replayFn = covCol.ReplayFunc(p.Bin, replay.Options{})
	} else {
		pool, err := replay.NewHostPool(p.Bin)
		if err != nil {
			return nil, err
		}
		defer pool.Close()
		replayFn = pool.Run
	}

	rep, err := replay.ExploreWith(journals, replayFn, replay.ExploreOptions{
		Budget:            p.Budget,
		Seed:              p.Seed,
		ExcludeKinds:      p.ExcludeKinds,
		RebaseTimestamps:  p.RebaseTimestamps,
		InvariantsPath:    p.InvariantsPath,
		KnownFindingsPath: p.KnownFindingsPath,
		NoShrink:          p.NoShrink,
		ShrinkFields:      p.ShrinkFields,
		Parallel:          runtime.NumCPU(),
		FixtureNames:      p.Capsules,
		Climb:             p.Climb,
		ClimbBudget:       p.ClimbBudget,
		Target:            p.Target,
		Pool:              p.Pool,
		MaxAmplification:  p.MaxAmplification,
		Coverage:          covCol,
		Causality:         p.Causality,
	})
	if err != nil {
		return nil, err
	}

	if len(rep.Findings) > 0 {
		saveDir := p.OutDir
		if saveDir == "" {
			if d, err := os.MkdirTemp("", "kavach-explore-"); err == nil {
				saveDir = d
			}
		} else if err := os.MkdirAll(saveDir, 0o755); err != nil {
			return nil, fmt.Errorf("create output dir: %w", err)
		}
		if saveDir != "" {
			for i := range rep.Findings {
				fj := rep.Findings[i].Journal
				if fj == nil {
					continue
				}
				outPath := filepath.Join(saveDir, rep.Findings[i].ID+".kavach")
				if err := journal.WriteFile(outPath, fj.Header.Meta, fj.Records); err != nil {
					return nil, fmt.Errorf("write finding %s: %w", outPath, err)
				}
				rep.Findings[i].SavedFile = outPath
			}
		}
	}
	return rep, nil
}

func exploreJSONPayload(rep *replay.ExploreReport, bin string, capsules []string, wall time.Duration) map[string]any {
	out := map[string]any{
		"bin":                   bin,
		"fixtures":              capsules,
		"seed":                  rep.Seed,
		"budget":                rep.Budget,
		"schedules_run":         rep.SchedulesRun,
		"capsules_scanned":      rep.CapsulesScanned,
		"unique_findings":       rep.UniqueFindings,
		"new_findings":          rep.NewFindings,
		"pre_existing_findings": rep.PreExisting,
		"fixed_findings":        rep.FixedFindings,
		"total_failures":        rep.TotalFailures,
		"passed":                rep.Passed,
		"findings":              rep.Findings,
		"fixed":                 rep.Fixed,
		"invariant_stats":       rep.InvariantStats,
		"exclude_kinds":         rep.ExcludeKinds,
		"summary":               rep.Summary,
		"wall_ms":               ms(wall),
	}
	if rep.SuppressedDuplicates > 0 {
		out["suppressed_duplicates"] = rep.SuppressedDuplicates
	}
	if len(rep.Informational) > 0 {
		out["informational"] = rep.Informational
	}
	if len(rep.Warnings) > 0 {
		out["warnings"] = rep.Warnings
	}
	if rep.Climb != nil {
		out["climb"] = rep.Climb
	}
	if rep.Coverage != nil {
		out["coverage"] = rep.Coverage
	}
	if len(rep.UncoveredHandlers) > 0 {
		out["uncovered_handlers"] = rep.UncoveredHandlers
	}
	return out
}

func resolveKnownFindingsPath(flagVal, fixturePath string) string {
	v := strings.TrimSpace(flagVal)
	if v != "" {
		if strings.EqualFold(v, "none") || strings.EqualFold(v, "off") {
			return ""
		}
		return v
	}
	if p := kconfig.FindKnownFindingsFile("."); p != "" {
		return p
	}
	if fixturePath != "" {
		if abs, err := filepath.Abs(fixturePath); err == nil {
			dir := filepath.Dir(abs)
			for i := 0; i < 3; i++ {
				if p := kconfig.FindKnownFindingsFile(dir); p != "" {
					return p
				}
				if filepath.Base(dir) == kconfig.DefaultDir {
					cand := filepath.Join(dir, "known-findings.yaml")
					if st, err := os.Stat(cand); err == nil && !st.IsDir() {
						return cand
					}
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
		}
	}
	return ""
}
