package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type diffRunOptions struct {
	StrictEffectOrder bool
	RebaseTimestamps  bool
	Repeat            int
}

type diffOutcome struct {
	fixture          string
	oldBin           string
	newBin           string
	v                *replay.Verification
	saved            map[int]string
	savedRegressions map[int]string
	divergence       *replay.Divergence
	wall             time.Duration
}

func cmdDiff(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("diff", stderr)
	oldBin := fs.String("old", "", "host command for the code that failed")
	newBin := fs.String("new", "", "host command for the candidate fix")
	invariantsPath := fs.String("invariants", "", "path to declarative .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	minVariants := fs.Int("variants", replay.DefaultMinVariants, "variants of the incident the fix must also pass; 0 checks only the recorded journal")
	regressions := fs.Int("regressions", replay.DefaultRegressions, "regression variants of earlier, similar inputs the fix must leave unchanged; 0 skips them")
	var withoutFlags stringList
	fs.Var(&withoutFlags, "without", "comma-separated mutation kinds to omit (gateway_fault,batch_commit_advance,clock,field,pair,move,drop,duplicate)")
	strictEffectOrder := fs.Bool("strict-effect-order", false, "fail with reordered_effects@N whenever --new swaps two mutating effects relative to --old")
	rebaseTimestamps := fs.Bool("rebase-timestamps", false, "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying the fixture")
	repeat := fs.Int("repeat", 1, "replay the recorded fixture N times per build to detect non-deterministic intra-step effect ordering")
	keep := fs.String("keep", "", "directory to save failing variants in (default: a new temporary directory)")
	asJSON := fs.Bool("json", false, "print the verification as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) == 0 {
		fmt.Fprintln(stderr, "kavach diff: expected at least one fixture, got 0 arguments")
		return exitUsage
	}
	if *oldBin == "" || *newBin == "" {
		fmt.Fprintln(stderr, "kavach diff: both --old and --new are required")
		return exitUsage
	}
	if *minVariants < 0 {
		fmt.Fprintln(stderr, "kavach diff: --variants must not be negative")
		return exitUsage
	}
	if *regressions < 0 {
		fmt.Fprintln(stderr, "kavach diff: --regressions must not be negative")
		return exitUsage
	}
	if *repeat < 1 {
		fmt.Fprintln(stderr, "kavach diff: --repeat must be >= 1")
		return exitUsage
	}

	excludeKinds := splitCommaFlags(withoutFlags)
	extra := diffRunOptions{
		StrictEffectOrder: *strictEffectOrder,
		RebaseTimestamps:  *rebaseTimestamps,
		Repeat:            *repeat,
	}

	if len(pos) > 1 {
		return cmdDiffMulti(u, pos, *oldBin, *newBin, *invariantsPath, *minVariants, *regressions, excludeKinds, extra, *keep, *asJSON, stdout, stderr)
	}

	path := pos[0]
	invPath := resolveInvariantsPath(*invariantsPath, path)
	o, err := verifyFixWithFullOptions(path, *oldBin, *newBin, invPath, *minVariants, *regressions, excludeKinds, extra, *keep)
	if err != nil {
		fmt.Fprintf(stderr, "kavach diff: %v\n", err)
		return exitError
	}

	if *asJSON {
		if writeJSON(stdout, stderr, o.report()) != exitPass {
			return exitError
		}
	} else {
		printDiffOutcome(u, stdout, path, *oldBin, *newBin, *regressions, o)
	}
	return exitPassOrFail(o.v.Passed())
}

func cmdDiffMulti(u ui, paths []string, oldBin, newBin, invariantsFlag string, minVariants, regressions int, excludeKinds []string, extra diffRunOptions, keep string, asJSON bool, stdout, stderr io.Writer) int {
	var reports []map[string]any
	allPassed := true
	for i, path := range paths {
		invPath := resolveInvariantsPath(invariantsFlag, path)
		o, err := verifyFixWithFullOptions(path, oldBin, newBin, invPath, minVariants, regressions, excludeKinds, extra, keep)
		if err != nil {
			fmt.Fprintf(stderr, "kavach diff (%s): %v\n", path, err)
			return exitError
		}
		if !o.v.Passed() {
			allPassed = false
		}
		if asJSON {
			r := o.report()
			r["passed"] = o.v.Passed()
			reports = append(reports, r)
		} else {
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			printDiffOutcome(u, stdout, path, oldBin, newBin, regressions, o)
		}
	}
	if asJSON {
		if writeJSON(stdout, stderr, map[string]any{"passed": allPassed, "fixtures": reports}) != exitPass {
			return exitError
		}
	}
	return exitPassOrFail(allPassed)
}

type failedCheckLine struct {
	id       int
	mutation string
	detail   string
	file     string
}

func printFailedChecks(u ui, stdout io.Writer, items []failedCheckLine, morePad string) {
	for i, it := range items {
		if i == 5 {
			fmt.Fprintf(stdout, "%s%s\n", morePad, u.paint(fmt.Sprintf("… and %d more (--json lists them all)", len(items)-5), ansiDim))
			break
		}
		fmt.Fprintf(stdout, "  %s %s\n", u.paint(fmt.Sprintf("✗ %2d", it.id), ansiBold, ansiRed), it.mutation)
		fmt.Fprintf(stdout, "       %s\n", u.paint(it.detail, ansiRed))
		if it.file != "" {
			fmt.Fprintf(stdout, "       %s\n", u.paint("saved "+it.file, ansiDim))
		}
	}
}

func printDiffOutcome(u ui, stdout io.Writer, path, oldBin, newBin string, regressions int, o *diffOutcome) {
	v, saved, d, wall := o.v, o.saved, o.divergence, o.wall
	u.printBanner(stdout)
	u.header(stdout, "KAVACH FIX VERIFICATION")
	fmt.Fprintf(stdout, "%s%s\n", u.label("fixture", 10), path)
	fmt.Fprintf(stdout, "%s%s\n", u.label("old", 10), u.verdict(v.Old.Status, v.Old.String()))
	fmt.Fprintf(stdout, "%s%s\n", u.label("new", 10), u.verdict(v.New.Status, v.New.String()))
	if v.New.Detail != "" && !v.New.Passed() {
		fmt.Fprintf(stdout, "          %s\n", u.paint(v.New.Detail, verdictColor(v.New.Status)))
	}
	if d == nil {
		fmt.Fprintf(stdout, "%sidentical at every step\n", u.label("outputs", 10))
	} else {
		fmt.Fprintf(stdout, "%s\n", u.paint(fmt.Sprintf("first divergence at step seq %d: %s", d.Seq, d.Detail), ansiBold, ansiYellow))
		if d.Output >= 0 {
			fmt.Fprintf(stdout, "  %s  %s\n", u.paint("old", ansiBold, ansiRed), u.paint(showOutput(d.Old), ansiRed))
			fmt.Fprintf(stdout, "  %s  %s\n", u.paint("new", ansiBold, ansiGreen), u.paint(showOutput(d.New), ansiGreen))
		}
	}
	if v.Candidates > 0 {
		fmt.Fprintf(stdout, "%s%d of %d reproduce the incident on the old build · %d of those pass on the new build\n",
			u.label("variants", 10), v.Reproducing, v.Candidates, v.Passing)
		var failed []failedCheckLine
		for _, c := range v.Variants {
			if c.Reproduces && !c.Passed {
				failed = append(failed, failedCheckLine{c.ID, c.Mutation, c.Detail, saved[c.ID]})
			}
		}
		printFailedChecks(u, stdout, failed, "          ")
	}
	if v.Candidates > 0 && regressions > 0 {
		if v.Neighbours == 0 {
			fmt.Fprintf(stdout, "%snone: no earlier input resembles the failing one\n", u.label("regressions", 12))
		} else {
			fmt.Fprintf(stdout, "%s%d of %d match the old build · %d variants of %d earlier inputs resembling the failing one\n",
				u.label("regressions", 12), v.RegressionPassing, v.RegressionCounted, v.RegressionCandidates, v.Neighbours)
		}
		var failed []failedCheckLine
		for _, c := range v.Regressions {
			if c.Counted && !c.Passed {
				failed = append(failed, failedCheckLine{c.ID, c.Mutation, c.Detail, o.savedRegressions[c.ID]})
			}
		}
		printFailedChecks(u, stdout, failed, "            ")
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("verdict", 10), u.verdict(v.Status, v.String()))
	if v.Detail != "" && (v.Status == replay.StatusVariantFailed || v.Status == replay.StatusRegressed || v.Status == replay.StatusUnverified || v.Status == replay.StatusReorderedEffects || (v.Status == replay.StatusInvariantViolated && v.New != nil && v.New.Passed())) {
		fmt.Fprintf(stdout, "          %s\n", u.paint(v.Detail, verdictColor(v.Status)))
	}
	if len(v.ReorderedEffects) > 0 {
		printReorderedEffectsBlock(u, stdout, 10, v.ReorderedEffects)
	}
	if len(v.Warnings) > 0 {
		printWarningsBlock(u, stdout, 10, v.Warnings, len(v.ReorderedEffects) > 0)
	}
	if v.New != nil && v.New.EffectOrderVolatile {
		fmt.Fprintf(stdout, "%s%s\n", u.label("effects", 10), u.paint("non-deterministic intra-step effect ordering observed on --new across repeated runs (--repeat)", ansiBold, ansiYellow))
	}
	if v.New != nil && len(v.New.InvariantStats) > 0 {
		printInvariantStatsBlock(u, stdout, "invariants", v.New.InvariantStats)
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("wall", 10), u.paint(fmt.Sprintf("%.1f ms for %d replays", ms(wall), replays(v)), ansiYellow))
	if u.color && v.Status == replay.StatusVariantFailed {
		if f := saved[v.Variant]; f != "" {
			fmt.Fprintf(stdout, "\n%s\n", u.paint(fmt.Sprintf("next: kavach replay %s --bin %s", f, newBin), ansiDim))
		}
	}
	if u.color && v.Status == replay.StatusRegressed {
		if f := o.savedRegressions[v.Regression]; f != "" {
			fmt.Fprintf(stdout, "\n%s\n", u.paint(fmt.Sprintf("next: kavach replay %s --json --bin %s (and --bin %s), and compare the outputs", f, oldBin, newBin), ansiDim))
		}
	}
}

func wrapRepeatRun(pool *replay.HostPool, rep int) replay.ReplayFunc {
	if rep <= 1 {
		return pool.Run
	}
	return func(jj *journal.Journal) (*replay.Result, error) {
		if jj.Header.Meta.Variant == nil {
			return pool.RunWith(jj, replay.Options{Repeat: rep})
		}
		return pool.Run(jj)
	}
}

func verifyFixWithFullOptions(fixture, oldBin, newBin, invariantsPath string, minVariants, regressions int, excludeKinds []string, extra diffRunOptions, keep string) (*diffOutcome, error) {
	j, err := journal.ReadFile(fixture)
	if err != nil {
		return nil, err
	}
	opts := replay.VerifyOptions{
		MinVariants:       minVariants,
		Regressions:       regressions,
		Parallel:          runtime.NumCPU(),
		InvariantsPath:    invariantsPath,
		ExcludeKinds:      excludeKinds,
		StrictEffectOrder: extra.StrictEffectOrder,
		RebaseTimestamps:  extra.RebaseTimestamps,
	}
	if minVariants == 0 {
		opts.MinVariants = -1
	}
	if regressions == 0 {
		opts.Regressions = -1
	}
	oldPool, err := replay.NewHostPool(oldBin)
	if err != nil {
		return nil, fmt.Errorf("old build: %w", err)
	}
	defer oldPool.Close()
	newPool, err := replay.NewHostPool(newBin)
	if err != nil {
		return nil, fmt.Errorf("new build: %w", err)
	}
	defer newPool.Close()

	start := time.Now()
	v, err := replay.VerifyWith(j, wrapRepeatRun(oldPool, extra.Repeat), wrapRepeatRun(newPool, extra.Repeat), opts)
	wall := time.Since(start)
	if err != nil {
		return nil, err
	}
	saved, savedRegressions, err := saveFailingVariants(v, fixture, keep)
	if err != nil {
		return nil, fmt.Errorf("saving failing variants: %w", err)
	}
	return &diffOutcome{fixture, oldBin, newBin, v, saved, savedRegressions, replay.Compare(v.Old, v.New), wall}, nil
}

func (o *diffOutcome) report() map[string]any {
	v := o.v
	checks := make([]map[string]any, len(v.Variants))
	for i, c := range v.Variants {
		m := map[string]any{
			"id": c.ID, "mutation": c.Mutation, "incident_seq": c.Incident,
			"reproduces": c.Reproduces, "old": c.Old, "passed": c.Passed,
		}
		if c.Kind != "" {
			m["kind"] = c.Kind
		}
		if c.Reproduces {
			m["new"] = c.New
		}
		if c.Detail != "" {
			m["detail"] = c.Detail
		}
		if f := o.saved[c.ID]; f != "" {
			m["file"] = f
		}
		checks[i] = m
	}
	rchecks := make([]map[string]any, len(v.Regressions))
	for i, c := range v.Regressions {
		m := map[string]any{
			"id": c.ID, "mutation": c.Mutation, "input_seq": c.Input,
			"counted": c.Counted, "old": c.Old, "passed": c.Passed,
		}
		if c.Counted {
			m["new"] = c.New
		}
		if c.Detail != "" {
			m["detail"] = c.Detail
		}
		if f := o.savedRegressions[c.ID]; f != "" {
			m["file"] = f
		}
		rchecks[i] = m
	}
	variantsReport := map[string]any{
		"required": v.MinVariants, "candidates": v.Candidates, "reproducing": v.Reproducing,
		"passing": v.Passing, "checks": checks,
	}
	if len(v.ReproducingByKind) > 0 {
		variantsReport["reproducing_by_kind"] = v.ReproducingByKind
	}
	rep := map[string]any{
		"fixture": o.fixture, "verdict": v.String(), "status": v.Status, "detail": v.Detail,
		"old": v.Old.String(), "new": v.New.String(), "new_detail": v.New.Detail, "divergence": o.divergence,
		"old_bin": o.oldBin, "new_bin": o.newBin,
		"variants": variantsReport,
		"regressions": map[string]any{
			"neighbours": v.Neighbours, "candidates": v.RegressionCandidates, "counted": v.RegressionCounted,
			"passing": v.RegressionPassing, "checks": rchecks,
		},
		"wall_ms": ms(o.wall),
	}
	if v.New != nil && len(v.New.InvariantStats) > 0 {
		rep["invariant_stats"] = v.New.InvariantStats
	}
	if v.Old != nil && len(v.Old.InvariantStats) > 0 {
		rep["old_invariant_stats"] = v.Old.InvariantStats
	}
	if len(v.ReorderedEffects) > 0 {
		rep["reordered_effects"] = v.ReorderedEffects
	}
	if len(v.Warnings) > 0 {
		rep["warnings"] = v.Warnings
	}
	if v.New != nil && v.New.EffectOrderVolatile {
		rep["effect_order_volatile"] = true
	}
	if v.Old != nil && v.Old.EffectOrderVolatile {
		rep["old_effect_order_volatile"] = true
	}
	return rep
}

func printReorderedEffectsBlock(u ui, stdout io.Writer, labelWidth int, reordered []replay.ReorderedEffect) {
	if len(reordered) == 0 {
		return
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("reordered", labelWidth), u.paint(fmt.Sprintf("%d step(s) reordered mutating effects", len(reordered)), ansiBold, ansiYellow))
	pad := strings.Repeat(" ", labelWidth)
	for _, re := range reordered {
		for _, sp := range re.SwappedPairs {
			fmt.Fprintf(stdout, "  %s step %d: patch moved %s ahead of %s\n",
				u.paint("!", ansiBold, ansiYellow), re.Step,
				u.paint(sp.After, ansiBold), u.paint(sp.Before, ansiBold))
		}
		fmt.Fprintf(stdout, "%sold: %s\n", pad, strings.Join(re.OldOrder, " -> "))
		fmt.Fprintf(stdout, "%snew: %s\n", pad, strings.Join(re.NewOrder, " -> "))
	}
}

func printWarningsBlock(u ui, stdout io.Writer, labelWidth int, warnings []replay.Warning, skipReordered bool) {
	var filtered []replay.Warning
	for _, w := range warnings {
		if skipReordered && w.Code == replay.WarningReorderedEffects {
			continue
		}
		filtered = append(filtered, w)
	}
	if len(filtered) == 0 {
		return
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("warnings", labelWidth), u.paint(fmt.Sprintf("%d advisory warning(s)", len(filtered)), ansiBold, ansiYellow))
	pad := strings.Repeat(" ", labelWidth)
	for _, w := range filtered {
		loc := ""
		if w.Step > 0 {
			loc = fmt.Sprintf("step %d: ", w.Step)
		}
		fmt.Fprintf(stdout, "  %s %s%s\n", u.paint("["+w.Code+"]", ansiBold, ansiYellow), loc, w.Message)
		if w.Detail != "" {
			fmt.Fprintf(stdout, "%s%s\n", pad, u.paint(w.Detail, ansiDim))
		}
	}
}

func saveFailingVariants(v *replay.Verification, fixture, dir string) (variants, regressions map[int]string, err error) {
	variants, regressions = map[int]string{}, map[int]string{}
	base := strings.TrimSuffix(filepath.Base(fixture), ".kavach")
	save := func(kind string, id int, j *journal.Journal) (string, error) {
		if dir == "" {
			if dir, err = os.MkdirTemp("", "kavach-variants-"); err != nil {
				return "", err
			}
		} else if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		f := filepath.Join(dir, fmt.Sprintf("%s.%s-%02d.kavach", base, kind, id))
		return f, journal.WriteFile(f, j.Header.Meta, j.Records)
	}
	for _, c := range v.Variants {
		if c.Reproduces && !c.Passed {
			if variants[c.ID], err = save("variant", c.ID, c.Journal); err != nil {
				return nil, nil, err
			}
		}
	}
	for _, c := range v.Regressions {
		if c.Counted && !c.Passed {
			if regressions[c.ID], err = save("regression", c.ID, c.Journal); err != nil {
				return nil, nil, err
			}
		}
	}
	return variants, regressions, nil
}

func replays(v *replay.Verification) int {
	return 2 + v.Candidates + v.Reproducing + v.RegressionCandidates + v.RegressionCounted
}

func showOutput(o *kavach.Output) string {
	if o == nil {
		return "(none)"
	}
	return o.Sink + "  " + showData(o.Data, 160)
}
