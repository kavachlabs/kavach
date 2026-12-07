package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/internal/onboard"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

const rulesUsage = `kavach rules scans source code for invariant/hazard signals and validates
declarative .kavach/invariants.yaml rules against recorded capsules.

Usage:
  kavach rules scan  [dir] [--dir DIR] [--kinds schema,state,api,writes,docs,tests,clock,transport|all] [--json]
  kavach rules check <capsule>... --bin <host-command> [--invariants FILE] [--mutate] [--strict-vacuous] [--json]
`

func cmdRules(u ui, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, rulesUsage)
		return exitUsage
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "scan":
		return cmdRulesScan(u, args, stdout, stderr)
	case "check":
		return cmdRulesCheck(u, args, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, rulesUsage)
		return exitPass
	}
	fmt.Fprintf(stderr, "kavach rules: unknown subcommand %q\n\n%s", sub, rulesUsage)
	return exitUsage
}

func cmdRulesScan(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("rules scan", stderr)
	dir := fs.String("dir", ".", "repository root directory to scan")
	var kindsFlags stringList
	fs.Var(&kindsFlags, "kinds", "comma-separated kinds: schema,state,api,writes,docs,tests,clock,transport,all")
	asJSON := fs.Bool("json", false, "print scan report as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 1 {
		fmt.Fprintf(stderr, "kavach rules scan: expected at most one directory argument, got %d\n", len(pos))
		return exitUsage
	}
	targetDir := *dir
	if len(pos) == 1 {
		targetDir = pos[0]
	}

	kinds := splitCommaFlags(kindsFlags)
	rep, err := onboard.ScanRules(targetDir, kinds)
	if err != nil {
		fmt.Fprintf(stderr, "kavach rules scan: %v\n", err)
		return exitError
	}
	if *asJSON {
		return writeJSON(stdout, stderr, rep)
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH RULES SCAN")
	fmt.Fprintf(stdout, "%s%s (%d files in %.1f ms)\n", u.label("dir", 10), rep.Dir, rep.FilesScanned, rep.DurationMS)
	fmt.Fprintf(stdout, "%s%s\n", u.label("kinds", 10), strings.Join(rep.Kinds, ", "))
	fmt.Fprintf(stdout, "%s%d finding(s)\n", u.label("findings", 10), len(rep.Findings))
	if len(rep.Findings) > 0 {
		fmt.Fprintln(stdout)
		for _, f := range rep.Findings {
			confColor := ansiYellow
			if f.Confidence == onboard.ConfidenceHigh {
				confColor = ansiGreen
			} else if f.Confidence == onboard.ConfidenceLow {
				confColor = ansiDim
			}
			fmt.Fprintf(stdout, "  %-9s %-6s %s:%d  %s\n",
				u.paint(f.Kind, ansiBold, ansiCyan),
				u.paint(f.Confidence, confColor),
				f.File, f.Line, f.Summary)
			if f.SuggestedRule != "" {
				fmt.Fprintf(stdout, "                 %s %s\n", u.paint("suggest:", ansiDim), f.SuggestedRule)
			}
		}
	}
	for _, w := range rep.Warnings {
		fmt.Fprintf(stdout, "%s%s\n", u.label("warning", 10), u.paint(w, ansiYellow))
	}
	return exitPass
}

func cmdRulesCheck(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("rules check", stderr)
	bin := fs.String("bin", os.Getenv("KAVACH_BIN"), "host command (kavach-host is appended)")
	invariantsPath := fs.String("invariants", "", "path to .kavach/invariants.yaml (auto-detected if omitted)")
	mutate := fs.Bool("mutate", false, "run targeted synthetic mutations to detect blind rules")
	strictVacuous := fs.Bool("strict-vacuous", false, "fail if any rule evaluates 0 cases (vacuous or not_exercised)")
	asJSON := fs.Bool("json", false, "print rule check report as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) == 0 {
		fmt.Fprintln(stderr, "kavach rules check: expected at least one capsule path")
		return exitUsage
	}
	if strings.TrimSpace(*bin) == "" {
		fmt.Fprintln(stderr, "kavach rules check: --bin or KAVACH_BIN is required")
		return exitError
	}

	capsules, err := expandCapsulePaths(pos)
	if err != nil {
		fmt.Fprintf(stderr, "kavach rules check: %v\n", err)
		return exitError
	}
	if len(capsules) == 0 {
		fmt.Fprintln(stderr, "kavach rules check: no .kavach fixtures found")
		return exitError
	}

	invPath := resolveInvariantsPath(*invariantsPath, capsules[0])
	if invPath == "" {
		fmt.Fprintln(stderr, "kavach rules check: no invariants file found (pass --invariants or create .kavach/invariants.yaml)")
		return exitError
	}

	rep, inconclusive, err := runRulesCheckWithMeta(capsules, *bin, invPath, *mutate, *strictVacuous)
	if err != nil {
		fmt.Fprintf(stderr, "kavach rules check: %v\n", err)
		return exitError
	}

	if *asJSON {
		out := map[string]any{
			"invariants_path": invPath,
			"capsules":        capsules,
			"passed":          rep.Passed,
			"summary":         rep.Summary,
			"rules":           rep.Rules,
		}
		if len(inconclusive) > 0 {
			out["inconclusive"] = inconclusive
		}
		if len(rep.LintWarnings) > 0 {
			out["lint_warnings"] = rep.LintWarnings
		}
		if writeJSON(stdout, stderr, out) != exitPass {
			return exitError
		}
	} else {
		u.printBanner(stdout)
		u.header(stdout, "KAVACH RULES CHECK")
		fmt.Fprintf(stdout, "%s%s\n", u.label("rules", 12), invPath)
		fmt.Fprintf(stdout, "%s%d capsule(s)\n", u.label("capsules", 12), len(capsules))
		fmt.Fprintf(stdout, "%s%s\n\n", u.label("summary", 12), rep.Summary)
		for _, r := range rep.Rules {
			stCol := ansiGreen
			if !r.Passed || r.Status == "fails-clean" || r.Status == "unevaluated" {
				stCol = ansiRed
			} else if r.Status == replay.InvariantStatusVacuous || r.Status == replay.InvariantStatusNotExercised {
				stCol = ansiYellow
			}
			mutInfo := ""
			if r.MutationStatus != "" {
				mCol := ansiGreen
				if r.MutationStatus == "blind" {
					mCol = ansiRed
				} else if r.MutationStatus == "skipped" {
					mCol = ansiDim
				}
				mutInfo = "  mutation=" + u.paint(r.MutationStatus, mCol)
			}
			passLabel := u.paint("PASS", ansiBold, ansiGreen)
			if !r.Passed {
				passLabel = u.paint("FAIL", ansiBold, ansiRed)
			}
			fmt.Fprintf(stdout, "  %-6s %-26s %-18s status=%-14s cases=%-4d%s\n",
				passLabel, r.Name, r.Kind, u.paint(r.Status, stCol), r.Cases, mutInfo)
			if r.Detail != "" {
				fmt.Fprintf(stdout, "         %s\n", u.paint(r.Detail, ansiDim))
			}
			if r.MutationDetail != "" && r.MutationStatus == "blind" {
				fmt.Fprintf(stdout, "         %s\n", u.paint(r.MutationDetail, ansiRed))
			}
		}
		if len(inconclusive) > 0 {
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "%s%s\n", u.label("inconclusive", 12), u.paint(fmt.Sprintf("%d metamorphic check(s) inconclusive", len(inconclusive)), ansiBold, ansiYellow))
			for _, inc := range inconclusive {
				target := inc.Rule
				if inc.Fixture != "" {
					target += " (" + inc.Fixture + ")"
				}
				fmt.Fprintf(stdout, "  %s %s: %s\n", u.paint("["+inc.Code+"]", ansiBold, ansiYellow), u.paint(target, ansiBold), inc.Message)
			}
		}
		if len(rep.LintWarnings) > 0 {
			fmt.Fprintln(stdout)
			fmt.Fprintf(stdout, "%s%s\n", u.label("lint", 12), u.paint(fmt.Sprintf("%d consistency warning(s)", len(rep.LintWarnings)), ansiBold, ansiYellow))
			for _, lw := range rep.LintWarnings {
				target := lw.Rule
				if lw.Sink != "" {
					if target != "" {
						target += " (" + lw.Sink + ")"
					} else {
						target = lw.Sink
					}
				}
				if target != "" {
					fmt.Fprintf(stdout, "  %s %s: %s\n", u.paint("["+lw.Code+"]", ansiBold, ansiYellow), u.paint(target, ansiBold), lw.Message)
				} else {
					fmt.Fprintf(stdout, "  %s %s\n", u.paint("["+lw.Code+"]", ansiBold, ansiYellow), lw.Message)
				}
			}
		}
	}

	if rep.Passed {
		return exitPass
	}
	return exitFail
}

func runRulesCheck(capsules []string, bin, invPath string, mutate, strictVacuous bool) (*replay.RuleCheckReport, error) {
	rep, _, err := runRulesCheckWithMeta(capsules, bin, invPath, mutate, strictVacuous)
	return rep, err
}

func runRulesCheckWithMeta(capsules []string, bin, invPath string, mutate, strictVacuous bool) (*replay.RuleCheckReport, []replay.InformationalFinding, error) {
	invFile, err := kconfig.LoadInvariants(invPath)
	if err != nil {
		return nil, nil, err
	}
	journals := make([]*journal.Journal, len(capsules))
	for i, c := range capsules {
		j, err := journal.ReadFile(c)
		if err != nil {
			return nil, nil, err
		}
		journals[i] = j
	}
	pool, err := replay.NewHostPool(bin)
	if err != nil {
		return nil, nil, err
	}
	defer pool.Close()

	var stdRules, metaRules []kconfig.InvariantRule
	var stdIndices, metaIndices []int
	for i, r := range invFile.Invariants {
		if kconfig.IsMetamorphicKind(r.Kind) {
			metaRules = append(metaRules, r)
			metaIndices = append(metaIndices, i)
		} else {
			stdRules = append(stdRules, r)
			stdIndices = append(stdIndices, i)
		}
	}

	if len(metaRules) == 0 {
		rep, err := replay.CheckRules(journals, invFile.Invariants, pool.Run, replay.RuleCheckOptions{
			Mutate:        mutate,
			StrictVacuous: strictVacuous,
			Sinks:         invFile.Sinks,
		})
		return rep, nil, err
	}

	origSet := make(map[*journal.Journal]bool, len(journals))
	for _, j := range journals {
		origSet[j] = true
	}
	baseCache := make(map[*journal.Journal]*replay.Result, len(journals))
	memoReplay := func(j *journal.Journal) (*replay.Result, error) {
		if origSet[j] {
			if cached, ok := baseCache[j]; ok {
				return cached, nil
			}
		}
		res, err := pool.Run(j)
		if err != nil || res == nil {
			return res, err
		}
		if origSet[j] {
			baseCache[j] = res
		}
		return res, nil
	}

	merged := make([]replay.RuleCheckResult, len(invFile.Invariants))
	if len(stdRules) > 0 {
		stdRep, err := replay.CheckRules(journals, stdRules, memoReplay, replay.RuleCheckOptions{
			Mutate:        mutate,
			StrictVacuous: strictVacuous,
			Sinks:         invFile.Sinks,
		})
		if err != nil {
			return nil, nil, err
		}
		for i, rr := range stdRep.Rules {
			merged[stdIndices[i]] = rr
		}
	}

	var allInconclusive []replay.InformationalFinding
	for mi, r := range metaRules {
		mrep, err := replay.CheckMetamorphic(journals, capsules, memoReplay, []kconfig.InvariantRule{r})
		if err != nil {
			return nil, nil, err
		}
		rr := metamorphicRuleCheckResult(r, mrep, len(capsules), mutate, strictVacuous)
		merged[metaIndices[mi]] = rr
		allInconclusive = append(allInconclusive, mrep.Inconclusive...)
	}

	report := &replay.RuleCheckReport{
		Passed:       true,
		Rules:        merged,
		LintWarnings: replay.LintRules(invFile.Sinks, invFile.Invariants),
	}
	var holdsCount, vacuousCount, failCleanCount, blindCount int
	for _, rr := range merged {
		if !rr.Passed {
			report.Passed = false
		}
		switch rr.Status {
		case replay.InvariantStatusHolds:
			holdsCount++
		case replay.InvariantStatusVacuous, replay.InvariantStatusNotExercised:
			vacuousCount++
		case replay.InvariantStatusViolated, "fails-clean", "unevaluated":
			failCleanCount++
		}
		if mutate && rr.MutationStatus == "blind" {
			blindCount++
		}
	}
	report.Summary = fmt.Sprintf("%d rule(s): %d holds, %d vacuous/not_exercised, %d fails-clean",
		len(merged), holdsCount, vacuousCount, failCleanCount)
	if mutate {
		report.Summary += fmt.Sprintf(", %d blind", blindCount)
	}
	if len(allInconclusive) > 0 {
		report.Summary += fmt.Sprintf(", %d inconclusive", len(allInconclusive))
	}
	if len(report.LintWarnings) > 0 {
		report.Summary += fmt.Sprintf(", %d lint warning(s)", len(report.LintWarnings))
	}
	return report, allInconclusive, nil
}

func metamorphicRuleCheckResult(r kconfig.InvariantRule, mrep *replay.MetamorphicReport, capsuleCount int, mutate, strictVacuous bool) replay.RuleCheckResult {
	rr := replay.RuleCheckResult{
		Name:  r.Name,
		Kind:  r.Kind,
		Cases: mrep.Checked,
	}
	switch {
	case len(mrep.Violations) > 0:
		rr.Status = replay.InvariantStatusViolated
		rr.Passed = false
		first := mrep.Violations[0]
		rr.Detail = fmt.Sprintf("[%s] %s: %s", first.Transform, first.Sink, first.Detail)
		if len(mrep.Violations) > 1 {
			rr.Detail += fmt.Sprintf(" (+%d more violation(s))", len(mrep.Violations)-1)
		}
	case mrep.Checked == 0 && len(mrep.Inconclusive) == 0:
		rr.Status = replay.InvariantStatusVacuous
		rr.Passed = !strictVacuous
		rr.Detail = fmt.Sprintf("rule evaluated 0 applicable inputs across %d capsule(s)", capsuleCount)
	default:
		rr.Status = replay.InvariantStatusHolds
		rr.Passed = true
		if len(mrep.Inconclusive) > 0 {
			rr.Detail = formatMetamorphicInconclusiveDetail(mrep.Inconclusive)
		}
	}
	if mutate {
		rr.MutationStatus = "skipped"
		rr.MutationDetail = "metamorphic rule evaluates transformed executions directly"
	}
	return rr
}

func formatMetamorphicInconclusiveDetail(items []replay.InformationalFinding) string {
	total := 0
	for _, it := range items {
		c := it.Count
		if c <= 0 {
			c = 1
		}
		total += c
	}
	first := items[0]
	suffix := ""
	if len(items) > 1 {
		suffix = fmt.Sprintf(" (+%d more group(s))", len(items)-1)
	}
	return fmt.Sprintf("inconclusive (%d case(s)): %s on %s%s", total, first.Code, first.Sink, suffix)
}

func splitCommaFlags(vals []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			p := strings.TrimSpace(part)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func expandCapsulePaths(inputs []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range inputs {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			add(p)
			continue
		}
		var dirFiles []string
		err = filepath.WalkDir(p, func(sub string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".kavach") {
				dirFiles = append(dirFiles, sub)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		sort.Strings(dirFiles)
		for _, df := range dirFiles {
			add(df)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no .kavach files found")
	}
	return out, nil
}

func printInvariantStatsBlock(u ui, w io.Writer, heading string, stats []replay.InvariantStat) {
	if len(stats) == 0 {
		return
	}
	fmt.Fprintf(w, "%s", u.label(heading, 12))
	vacuous := 0
	for _, st := range stats {
		if st.Status == replay.InvariantStatusVacuous || st.Status == replay.InvariantStatusNotExercised {
			vacuous++
		}
	}
	if vacuous > 0 {
		fmt.Fprintf(w, "%d rule(s), %s\n", len(stats), u.paint(fmt.Sprintf("%d vacuous/not_exercised!", vacuous), ansiBold, ansiYellow))
	} else {
		fmt.Fprintf(w, "%d rule(s) evaluated\n", len(stats))
	}
	for _, st := range stats {
		stText := st.Status
		col := ansiGreen
		switch st.Status {
		case replay.InvariantStatusVacuous, replay.InvariantStatusNotExercised:
			col = ansiYellow
			stText = "VACUOUS (" + st.Status + ")"
		case replay.InvariantStatusViolated:
			col = ansiRed
		}
		fmt.Fprintf(w, "            %-24s %-16s cases=%-4d %s\n",
			st.Name, st.Kind, st.Cases, u.paint(stText, col))
		if st.Detail != "" && st.Status != replay.InvariantStatusHolds {
			fmt.Fprintf(w, "              %s\n", u.paint(st.Detail, ansiDim))
		}
	}
}

// unused runtime reference avoided if parallel is used elsewhere
var _ = runtime.NumCPU
