// Package kreport renders Kavach explore, diff, and compose JSON reports into
// honest Markdown, PR-comment, issue-ready, and normalized JSON formats.
package kreport

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kavachlabs/kavach/internal/compose"
	"github.com/kavachlabs/kavach/replay"
)

// Supported output formats.
const (
	FormatMarkdown = "md"
	FormatPR       = "pr"
	FormatIssue    = "issue"
	FormatJSON     = "json"
)

// Supported source report kinds.
const (
	KindAuto       = "auto"
	KindExplore    = "explore"
	KindDiff       = "diff"
	KindCompose    = "compose"
	KindRulesCheck = "rules_check"
)

// RenderOptions configures report rendering.
type RenderOptions struct {
	Format string // "md" (default), "pr", "issue", "json", "card" (SVG, diff only), "png" (the card as PNG bytes)
	Kind   string // "auto" (default), "explore", "diff", "compose"
	Bin    string // optional host command override for exact replay commands
}

// ExploreJSON models `kavach explore --json` output (and raw replay.ExploreReport).
type ExploreJSON struct {
	replay.ExploreReport
	Bin      string   `json:"bin,omitempty"`
	Fixtures []string `json:"fixtures,omitempty"`
	WallMS   float64  `json:"wall_ms,omitempty"`
}

// DiffVariantCheck models one variant entry in `kavach diff --json`.
type DiffVariantCheck struct {
	ID          int     `json:"id"`
	Mutation    string  `json:"mutation"`
	Kind        string  `json:"kind,omitempty"`
	IncidentSeq uint64  `json:"incident_seq"`
	Reproduces  bool    `json:"reproduces"`
	Old         string  `json:"old"`
	New         string  `json:"new,omitempty"`
	Passed      bool    `json:"passed"`
	Seq         *uint64 `json:"seq,omitempty"`
	Detail      string  `json:"detail,omitempty"`
	File        string  `json:"file,omitempty"`
}

// DiffRegressionCheck models one regression entry in `kavach diff --json`.
type DiffRegressionCheck struct {
	ID       int     `json:"id"`
	Mutation string  `json:"mutation"`
	InputSeq uint64  `json:"input_seq"`
	Counted  bool    `json:"counted"`
	Old      string  `json:"old"`
	New      string  `json:"new,omitempty"`
	Passed   bool    `json:"passed"`
	Seq      *uint64 `json:"seq,omitempty"`
	Detail   string  `json:"detail,omitempty"`
	File     string  `json:"file,omitempty"`
}

// DiffJSON models single-fixture `kavach diff --json` output.
type DiffJSON struct {
	Fixture    string             `json:"fixture"`
	Verdict    string             `json:"verdict"`
	Status     string             `json:"status"`
	Detail     string             `json:"detail,omitempty"`
	Old        string             `json:"old"`
	New        string             `json:"new"`
	NewDetail  string             `json:"new_detail,omitempty"`
	Passed     *bool              `json:"passed,omitempty"`
	OldBin     string             `json:"old_bin,omitempty"`
	NewBin     string             `json:"new_bin,omitempty"`
	Divergence *replay.Divergence `json:"divergence,omitempty"`
	Variants   struct {
		Required          int                `json:"required"`
		Candidates        int                `json:"candidates"`
		Reproducing       int                `json:"reproducing"`
		Passing           int                `json:"passing"`
		ReproducingByKind map[string]int     `json:"reproducing_by_kind,omitempty"`
		Checks            []DiffVariantCheck `json:"checks"`
	} `json:"variants"`
	Regressions struct {
		Neighbours int                   `json:"neighbours"`
		Candidates int                   `json:"candidates"`
		Counted    int                   `json:"counted"`
		Passing    int                   `json:"passing"`
		Checks     []DiffRegressionCheck `json:"checks"`
	} `json:"regressions"`
	InvariantStats         []replay.InvariantStat   `json:"invariant_stats,omitempty"`
	OldInvariantStats      []replay.InvariantStat   `json:"old_invariant_stats,omitempty"`
	ReorderedEffects       []replay.ReorderedEffect `json:"reordered_effects,omitempty"`
	Warnings               []replay.Warning         `json:"warnings,omitempty"`
	EffectOrderVolatile    bool                     `json:"effect_order_volatile,omitempty"`
	OldEffectOrderVolatile bool                     `json:"old_effect_order_volatile,omitempty"`
	Repeat                 *replay.RepeatSummary    `json:"repeat,omitempty"`
	OldRepeat              *replay.RepeatSummary    `json:"old_repeat,omitempty"`
	WallMS                 float64                  `json:"wall_ms,omitempty"`
}

// DiffMultiJSON models multi-fixture `kavach diff --json` output.
type DiffMultiJSON struct {
	Passed   bool       `json:"passed"`
	Fixtures []DiffJSON `json:"fixtures"`
}

// ComposeJSON models `kavach compose explore --json` output.
type ComposeJSON struct {
	compose.ExploreReport
	ConfigPath string            `json:"config_path,omitempty"`
	ReproDirs  map[string]string `json:"repro_dirs,omitempty"`
	WallMS     float64           `json:"wall_ms,omitempty"`
}

// ComposeRunJSON models `kavach compose run --json` output.
type ComposeRunJSON struct {
	compose.RunResult
	ConfigPath string  `json:"config_path,omitempty"`
	WallMS     float64 `json:"wall_ms,omitempty"`
}

// RulesCheckJSON models `kavach rules check --json` output (and raw replay.RuleCheckReport).
type RulesCheckJSON struct {
	replay.RuleCheckReport
	InvariantsPath string   `json:"invariants_path,omitempty"`
	Capsules       []string `json:"capsules,omitempty"`
	WallMS         float64  `json:"wall_ms,omitempty"`
}

// NormalizedReport is the structured summary produced by FormatJSON.
type NormalizedReport struct {
	Kind                 string                        `json:"kind"`
	Title                string                        `json:"title"`
	Passed               bool                          `json:"passed"`
	Summary              string                        `json:"summary"`
	Commands             []string                      `json:"replay_commands,omitempty"`
	InvariantStats       []replay.InvariantStat        `json:"invariant_stats,omitempty"`
	ReorderedEffects     []replay.ReorderedEffect      `json:"reordered_effects,omitempty"`
	Warnings             []replay.Warning              `json:"warnings,omitempty"`
	LintWarnings         []replay.RuleLintWarning      `json:"lint_warnings,omitempty"`
	SuppressedDuplicates int                           `json:"suppressed_duplicates,omitempty"`
	Informational        []replay.InformationalFinding `json:"informational,omitempty"`
	Climb                *replay.ClimbStats            `json:"climb,omitempty"`
	Coverage             *replay.CoverageSummary       `json:"coverage,omitempty"`
	UncoveredHandlers    []replay.UncoveredFunc        `json:"uncovered_handlers,omitempty"`
	Markdown             string                        `json:"markdown"`
}

// Render parses raw JSON from `kavach explore --json`, `kavach diff --json`, or
// `kavach compose explore|run --json` and renders it in opts.Format.
func Render(raw []byte, opts RenderOptions) (string, error) {
	format := normalizeFormat(opts.Format)
	if format == "" {
		return "", fmt.Errorf("kreport: unsupported format %q (expected md, pr, issue, json, card, or png)", opts.Format)
	}
	kind := strings.ToLower(strings.TrimSpace(opts.Kind))
	if kind == "" {
		kind = KindAuto
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return "", fmt.Errorf("kreport: invalid JSON input: %w", err)
	}

	if kind == KindAuto {
		detected, err := detectKind(top)
		if err != nil {
			return "", err
		}
		kind = detected
	}
	isCard := format == FormatCard || format == FormatCardPNG
	if isCard && kind != KindDiff {
		return "", fmt.Errorf("kreport: the card format renders kavach diff reports only, got %s", kind)
	}

	switch kind {
	case KindExplore:
		var exp ExploreJSON
		if err := json.Unmarshal(raw, &exp); err != nil {
			return "", fmt.Errorf("kreport: decode explore JSON: %w", err)
		}
		if opts.Bin != "" {
			exp.Bin = opts.Bin
		}
		return renderExplore(&exp, format)
	case KindDiff:
		if _, isMulti := top["fixtures"]; isMulti {
			var multi DiffMultiJSON
			if err := json.Unmarshal(raw, &multi); err != nil {
				return "", fmt.Errorf("kreport: decode multi-fixture diff JSON: %w", err)
			}
			if isCard {
				return renderCard(mergeDiffs(&multi), format)
			}
			return renderDiffMulti(&multi, format, opts.Bin)
		}
		var diff DiffJSON
		if err := json.Unmarshal(raw, &diff); err != nil {
			return "", fmt.Errorf("kreport: decode diff JSON: %w", err)
		}
		if isCard {
			return renderCard(&diff, format)
		}
		return renderDiffSingle(&diff, format, opts.Bin)
	case KindCompose:
		if _, isExplore := top["trials_run"]; isExplore {
			var comp ComposeJSON
			if err := json.Unmarshal(raw, &comp); err != nil {
				return "", fmt.Errorf("kreport: decode compose explore JSON: %w", err)
			}
			return renderComposeExplore(&comp, format)
		}
		var crun ComposeRunJSON
		if err := json.Unmarshal(raw, &crun); err != nil {
			return "", fmt.Errorf("kreport: decode compose run JSON: %w", err)
		}
		return renderComposeRun(&crun, format)
	case KindRulesCheck:
		var rc RulesCheckJSON
		if err := json.Unmarshal(raw, &rc); err != nil {
			return "", fmt.Errorf("kreport: decode rules check JSON: %w", err)
		}
		return renderRulesCheck(&rc, format)
	default:
		return "", fmt.Errorf("kreport: unsupported report kind %q", kind)
	}
}

func normalizeFormat(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "", "md", "markdown":
		return FormatMarkdown
	case "pr", "pr-comment":
		return FormatPR
	case "issue":
		return FormatIssue
	case "json":
		return FormatJSON
	case "card", "svg":
		return FormatCard
	case "png", "card-png":
		return FormatCardPNG
	default:
		return ""
	}
}

// renderCard returns the card as SVG text, or as PNG bytes in a string.
func renderCard(d *DiffJSON, format string) (string, error) {
	if format == FormatCardPNG {
		b, err := renderDiffCardPNG(d)
		return string(b), err
	}
	return renderDiffCard(d), nil
}

func detectKind(top map[string]json.RawMessage) (string, error) {
	if _, ok := top["schedules_run"]; ok {
		return KindExplore, nil
	}
	if _, ok := top["capsules_scanned"]; ok {
		return KindExplore, nil
	}
	if _, ok := top["new_findings"]; ok {
		return KindExplore, nil
	}
	if _, ok := top["verdict"]; ok {
		if _, hasVariants := top["variants"]; hasVariants {
			return KindDiff, nil
		}
	}
	if _, ok := top["fixtures"]; ok {
		if _, hasPassed := top["passed"]; hasPassed {
			return KindDiff, nil
		}
	}
	if _, ok := top["trials_run"]; ok {
		return KindCompose, nil
	}
	if _, ok := top["schedule"]; ok {
		if _, hasOutcomes := top["outcomes"]; hasOutcomes {
			return KindCompose, nil
		}
	}
	if _, ok := top["rules"]; ok {
		if _, hasInv := top["invariants_path"]; hasInv {
			return KindRulesCheck, nil
		}
		if _, hasLint := top["lint_warnings"]; hasLint {
			return KindRulesCheck, nil
		}
	}
	return "", errors.New("kreport: unable to detect report kind (expected explore, diff, compose, or rules_check JSON)")
}

func renderExplore(exp *ExploreJSON, format string) (string, error) {
	binCmd := exp.Bin
	if binCmd == "" {
		binCmd = "<host-command>"
	}
	var commands []string
	for _, f := range exp.Findings {
		if f.SavedFile != "" {
			commands = append(commands, fmt.Sprintf("kavach replay %s --bin %s", shellArg(f.SavedFile), shellArg(binCmd)))
		}
	}

	var b strings.Builder
	switch format {
	case FormatIssue:
		title := fmt.Sprintf("[kavach explore] %d new failure signature(s) discovered under autonomous exploration", exp.NewFindings)
		if exp.NewFindings == 0 {
			title = fmt.Sprintf("[kavach explore] No new failures (%d pre-existing, %d fixed)", exp.PreExisting, exp.FixedFindings)
		}
		fmt.Fprintf(&b, "# %s\n\n", title)
		b.WriteString("> **Source**: Autonomous single-build fault exploration (`kavach explore`).\n")
		b.WriteString("> These failures were discovered proactively by replaying recorded capsules under synthetic faults, clock skews, reorderings, and boundary mutations — not from a `kavach diff` fix verification.\n\n")
		fmt.Fprintf(&b, "- **Result**: %s\n", passFailLabel(exp.Passed))
		fmt.Fprintf(&b, "- **Schedules Run**: %d (budget %d, seed %d)\n", exp.SchedulesRun, exp.Budget, exp.Seed)
		fmt.Fprintf(&b, "- **Capsules Scanned**: %d\n", exp.CapsulesScanned)
		fmt.Fprintf(&b, "- **Breakdown**: %d new · %d pre-existing · %d fixed (%d total failure hits)\n",
			exp.NewFindings, exp.PreExisting, exp.FixedFindings, exp.TotalFailures)
		if exp.SuppressedDuplicates > 0 {
			fmt.Fprintf(&b, "- **Suppressed Idempotent Duplicates**: %d (downgraded to informational on `idempotent: true` sinks)\n", exp.SuppressedDuplicates)
		}
		if exp.Climb != nil {
			fmt.Fprintf(&b, "- **Climb**: target `%s` · rounds `%d` · schedules `%d` · seeds `%d` · max hops `%d` · best score `%.3f`\n",
				exp.Climb.Target, exp.Climb.Rounds, exp.Climb.Schedules, exp.Climb.SeedsInvested, exp.Climb.MaxHopsReached, exp.Climb.BestScore)
		}
		b.WriteByte('\n')
	case FormatPR:
		badge := "✅ PASS"
		if !exp.Passed {
			badge = "❌ NEW FINDINGS"
		}
		fmt.Fprintf(&b, "### %s — Kavach Autonomous Exploration (`kavach explore`)\n\n", badge)
		b.WriteString("*Proactive single-build exploration across gateway faults, batch commit/rebalance schedules, clock skews, reorderings, and boundary mutations (distinct from `kavach diff` fix verification).*\n\n")
		if exp.SuppressedDuplicates > 0 {
			fmt.Fprintf(&b, "| Capsules | Schedules | Seed | New | Pre-existing | Fixed | Suppressed Dups |\n")
			fmt.Fprintf(&b, "| ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
			fmt.Fprintf(&b, "| %d | %d | %d | **%d** | %d | %d | %d |\n\n",
				exp.CapsulesScanned, exp.SchedulesRun, exp.Seed, exp.NewFindings, exp.PreExisting, exp.FixedFindings, exp.SuppressedDuplicates)
		} else {
			fmt.Fprintf(&b, "| Capsules | Schedules | Seed | New | Pre-existing | Fixed |\n")
			fmt.Fprintf(&b, "| ---: | ---: | ---: | ---: | ---: | ---: |\n")
			fmt.Fprintf(&b, "| %d | %d | %d | **%d** | %d | %d |\n\n",
				exp.CapsulesScanned, exp.SchedulesRun, exp.Seed, exp.NewFindings, exp.PreExisting, exp.FixedFindings)
		}
	default:
		b.WriteString("## Kavach Autonomous Exploration (`kavach explore`)\n\n")
		b.WriteString("*Single-build proactive fault/transport/clock/input exploration (distinct from `kavach diff` fix verification).*\n\n")
		fmt.Fprintf(&b, "- **Status**: %s\n", passFailLabel(exp.Passed))
		fmt.Fprintf(&b, "- **Summary**: %s\n", exp.Summary)
		fmt.Fprintf(&b, "- **Seed / Budget**: seed `%d` · budget `%d` · ran `%d` schedule(s) across `%d` capsule(s)\n",
			exp.Seed, exp.Budget, exp.SchedulesRun, exp.CapsulesScanned)
		if exp.SuppressedDuplicates > 0 {
			fmt.Fprintf(&b, "- **Suppressed Idempotent Duplicates**: %d (informational)\n", exp.SuppressedDuplicates)
		}
		if exp.Climb != nil {
			fmt.Fprintf(&b, "- **Climb**: target `%s` · rounds `%d` · schedules `%d` · seeds `%d` · max hops `%d` · best score `%.3f`\n",
				exp.Climb.Target, exp.Climb.Rounds, exp.Climb.Schedules, exp.Climb.SeedsInvested, exp.Climb.MaxHopsReached, exp.Climb.BestScore)
		}
		b.WriteByte('\n')
	}

	appendWarningsSection(&b, exp.Warnings, false)

	if len(exp.Findings) > 0 {
		hasRetryDomain := false
		for _, f := range exp.Findings {
			if f.RetryDomain != "" {
				hasRetryDomain = true
				break
			}
		}
		b.WriteString("### Findings\n\n")
		if hasRetryDomain {
			b.WriteString("| ID | Status | Kind | Retry Domain | Steps | Hits | Verdict | Signature |\n")
			b.WriteString("| --- | --- | --- | --- | --- | ---: | --- | --- |\n")
		} else {
			b.WriteString("| ID | Status | Kind | Steps | Hits | Verdict | Signature |\n")
			b.WriteString("| --- | --- | --- | --- | ---: | --- | --- |\n")
		}
		for _, f := range exp.Findings {
			stepStr := fmt.Sprintf("%d", f.OriginalSteps)
			if f.Shrunk && f.ShrunkSteps > 0 {
				stepStr = fmt.Sprintf("%d → %d (shrunk)", f.OriginalSteps, f.ShrunkSteps)
			}
			if hasRetryDomain {
				fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | %s | %d | `%s` | `%s` |\n",
					f.ID, f.Status, orNA(f.Kind), orNA(f.RetryDomain), stepStr, f.HitCount, orNA(f.Verdict), escapeMDCell(f.Signature))
			} else {
				fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s | %d | `%s` | `%s` |\n",
					f.ID, f.Status, orNA(f.Kind), stepStr, f.HitCount, orNA(f.Verdict), escapeMDCell(f.Signature))
			}
		}
		b.WriteByte('\n')

		if format == FormatPR && len(exp.Findings) > 3 {
			b.WriteString("<details>\n<summary>Exact replay commands & finding details</summary>\n\n")
		}
		b.WriteString("### Reproduction & Details\n\n")
		for _, f := range exp.Findings {
			fmt.Fprintf(&b, "#### `%s` (`%s`)\n\n", f.ID, f.Status)
			if f.Kind != "" {
				fmt.Fprintf(&b, "- **Kind**: `%s`\n", f.Kind)
			}
			if f.Hops > 0 {
				fmt.Fprintf(&b, "- **Hops**: `%d`\n", f.Hops)
			}
			if f.Causality != nil && f.Causality.Jump != nil {
				fmt.Fprintf(&b, "- **Causal Jump**: seq `%d` (prefix `%d`: %.0f%% → %.0f%% across %d replays)\n",
					f.Causality.Jump.Seq, f.Causality.Jump.Prefix, f.Causality.Jump.Before*100, f.Causality.Jump.After*100, f.Causality.Replays)
			}
			if f.RetryDomain != "" {
				fmt.Fprintf(&b, "- **Retry Domain**: `%s`\n", f.RetryDomain)
			}
			if f.Fixture != "" {
				fmt.Fprintf(&b, "- **Capsule**: `%s`\n", f.Fixture)
			}
			if f.Mutation != "" {
				fmt.Fprintf(&b, "- **Trigger**: %s\n", f.Mutation)
			}
			if f.Detail != "" {
				fmt.Fprintf(&b, "- **Detail**: %s\n", f.Detail)
			}
			if f.Reason != "" {
				fmt.Fprintf(&b, "- **Known-Finding Reason**: %s\n", f.Reason)
			}
			if f.SavedFile != "" {
				fmt.Fprintf(&b, "- **Replay**:\n  ```sh\n  kavach replay %s --bin %s\n  ```\n", shellArg(f.SavedFile), shellArg(binCmd))
			}
			if f.Status == replay.FindingStatusNew {
				fmt.Fprintf(&b, "- **Acknowledge if pre-existing**:\n  ```sh\n  kavach findings accept %s --reason \"<why>\"\n  ```\n", shellArg(f.Signature))
			}
			b.WriteByte('\n')
		}
		if format == FormatPR && len(exp.Findings) > 3 {
			b.WriteString("</details>\n\n")
		}
	} else {
		b.WriteString("No active failures found during exploration.\n\n")
	}

	if exp.SuppressedDuplicates > 0 || len(exp.Informational) > 0 {
		b.WriteString("### ℹ️ Informational (Suppressed Idempotent Duplicates)\n\n")
		fmt.Fprintf(&b, "> **Note**: %d identical-payload duplicate emit(s) on `idempotent: true` sinks were downgraded to informational under `rebalance_redelivery` / `broker_duplicate` schedules. Any payload divergence on the same `dedup_key` remains a hard `non_idempotent_duplicate` failure.\n\n", exp.SuppressedDuplicates)
		if len(exp.Informational) > 0 {
			b.WriteString("| Code | Sink | Retry Domain | Dedup Key | Count | Rule | Message |\n")
			b.WriteString("| --- | --- | --- | --- | ---: | --- | --- |\n")
			for _, inf := range exp.Informational {
				fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | %d | `%s` | %s |\n",
					orNA(inf.Code), orNA(inf.Sink), orNA(inf.RetryDomain), orNA(inf.DedupKey), inf.Count, orNA(inf.Rule), escapeMDCell(orNA(inf.Message)))
			}
			b.WriteByte('\n')
		}
	}

	if len(exp.Fixed) > 0 {
		b.WriteString("### Fixed Known Findings\n\n")
		b.WriteString("| ID | Fixture | Signature | Former Reason |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		for _, f := range exp.Fixed {
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s |\n",
				f.ID, orNA(f.Fixture), escapeMDCell(f.Signature), escapeMDCell(orNA(f.Reason)))
		}
		b.WriteByte('\n')
	}

	appendInvariantCasesTable(&b, "Invariant Coverage (`cases`)", exp.InvariantStats, format == FormatPR)

	if exp.Coverage != nil {
		b.WriteString("### Subprocess Coverage\n\n")
		fmt.Fprintf(&b, "- **Mode**: `%s` · **Blocks Covered**: %d / %d (%.1f%%)\n\n",
			exp.Coverage.Mode, exp.Coverage.BlocksCovered, exp.Coverage.BlocksTotal, exp.Coverage.Pct)
	}
	if len(exp.UncoveredHandlers) > 0 {
		limit := len(exp.UncoveredHandlers)
		if limit > 10 {
			limit = 10
		}
		b.WriteString("### Top Uncovered Handlers\n\n")
		b.WriteString("| Function | File | Line | Uncovered Blocks |\n")
		b.WriteString("| --- | --- | ---: | ---: |\n")
		for _, uh := range exp.UncoveredHandlers[:limit] {
			fmt.Fprintf(&b, "| `%s` | `%s` | %d | %d |\n",
				escapeMDCell(uh.Func), escapeMDCell(uh.File), uh.Line, uh.Blocks)
		}
		b.WriteByte('\n')
	}

	md := b.String()
	if format == FormatJSON {
		norm := NormalizedReport{
			Kind:                 KindExplore,
			Title:                "Kavach Autonomous Exploration",
			Passed:               exp.Passed,
			Summary:              exp.Summary,
			Commands:             commands,
			InvariantStats:       exp.InvariantStats,
			Warnings:             exp.Warnings,
			SuppressedDuplicates: exp.SuppressedDuplicates,
			Informational:        exp.Informational,
			Climb:                exp.Climb,
			Coverage:             exp.Coverage,
			UncoveredHandlers:    exp.UncoveredHandlers,
			Markdown:             md,
		}
		out, err := json.MarshalIndent(norm, "", "  ")
		return string(out) + "\n", err
	}
	return md, nil
}

func renderDiffSingle(d *DiffJSON, format, binOverride string) (string, error) {
	passed := d.Verdict == string(replay.StatusFixed) || d.Verdict == string(replay.StatusOK)
	if d.Passed != nil {
		passed = *d.Passed
	}
	oldBin := d.OldBin
	if oldBin == "" {
		oldBin = "<old-host-command>"
	}
	newBin := binOverride
	if newBin == "" {
		newBin = d.NewBin
	}
	if newBin == "" {
		newBin = "<new-host-command>"
	}

	var commands []string
	for _, c := range d.Variants.Checks {
		if c.Reproduces && !c.Passed && c.File != "" {
			commands = append(commands, fmt.Sprintf("kavach replay %s --bin %s", shellArg(c.File), shellArg(newBin)))
		}
	}
	for _, c := range d.Regressions.Checks {
		if c.Counted && !c.Passed && c.File != "" {
			commands = append(commands, fmt.Sprintf("kavach replay %s --json --bin %s", shellArg(c.File), shellArg(oldBin)))
			commands = append(commands, fmt.Sprintf("kavach replay %s --json --bin %s", shellArg(c.File), shellArg(newBin)))
		}
	}
	if !passed && len(commands) == 0 && d.Fixture != "" {
		commands = append(commands, fmt.Sprintf("kavach diff %s --old %s --new %s", shellArg(d.Fixture), shellArg(oldBin), shellArg(newBin)))
	}

	var b strings.Builder
	switch format {
	case FormatIssue:
		title := fmt.Sprintf("[kavach diff] Fix verification %s for %s", d.Verdict, d.Fixture)
		fmt.Fprintf(&b, "# %s\n\n", title)
		b.WriteString("> **Source**: Fix verification (`kavach diff` comparing `--old` vs `--new` builds).\n")
		b.WriteString("> This evaluates whether a candidate patch resolves a recorded production incident across reproducing variants without regressing neighbour inputs.\n\n")
	case FormatPR:
		badge := "✅ FIXED"
		if !passed {
			badge = "❌ " + strings.ToUpper(d.Verdict)
		}
		fmt.Fprintf(&b, "### %s — Kavach Fix Verification (`kavach diff`)\n\n", badge)
	default:
		b.WriteString("## Kavach Fix Verification (`kavach diff`)\n\n")
		b.WriteString("*Dual-build (`--old` vs `--new`) verification of a recorded incident and its variants (distinct from `kavach explore`).*\n\n")
	}

	fmt.Fprintf(&b, "| Fixture | Old Build | New Build | Variants (Pass / Repro) | Regressions | Verdict |\n")
	fmt.Fprintf(&b, "| --- | --- | --- | ---: | ---: | --- |\n")
	fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %d / %d | %d / %d | **`%s`** |\n\n",
		d.Fixture, d.Old, d.New, d.Variants.Passing, d.Variants.Reproducing, d.Regressions.Passing, d.Regressions.Counted, d.Verdict)

	if d.Detail != "" {
		fmt.Fprintf(&b, "- **Detail**: %s\n", d.Detail)
	}
	if d.NewDetail != "" && d.NewDetail != d.Detail {
		fmt.Fprintf(&b, "- **New Build Detail**: %s\n", d.NewDetail)
	}
	if d.Detail != "" || d.NewDetail != "" {
		b.WriteByte('\n')
	}

	appendReorderedEffectsSection(&b, d.ReorderedEffects)
	appendWarningsSection(&b, d.Warnings, len(d.ReorderedEffects) > 0)
	if d.OldRepeat != nil {
		fmt.Fprintf(&b, "- **Old build, repeated**: %s\n", d.OldRepeat)
	}
	if d.Repeat != nil {
		fmt.Fprintf(&b, "- **New build, repeated**: %s\n", d.Repeat)
	}
	if d.OldRepeat != nil || d.Repeat != nil {
		b.WriteByte('\n')
	}
	if d.EffectOrderVolatile {
		b.WriteString("> ⚠️ **Effect Order Volatility**: Non-deterministic intra-step effect ordering was observed on `--new` across repeated runs (`--repeat`).\n\n")
	}

	var failedVars []DiffVariantCheck
	for _, c := range d.Variants.Checks {
		if c.Reproduces && !c.Passed {
			failedVars = append(failedVars, c)
		}
	}
	if len(failedVars) > 0 {
		b.WriteString("### Failing Reproducing Variants\n\n")
		for _, c := range failedVars {
			fmt.Fprintf(&b, "- **Variant #%d** (`%s`): %s\n", c.ID, orNA(c.Kind), c.Mutation)
			if c.Detail != "" {
				fmt.Fprintf(&b, "  - Detail: %s\n", c.Detail)
			}
			if c.File != "" {
				fmt.Fprintf(&b, "  - Replay:\n    ```sh\n    kavach replay %s --bin %s\n    ```\n", shellArg(c.File), shellArg(newBin))
			}
		}
		b.WriteByte('\n')
	}

	var failedRegs []DiffRegressionCheck
	for _, c := range d.Regressions.Checks {
		if c.Counted && !c.Passed {
			failedRegs = append(failedRegs, c)
		}
	}
	if len(failedRegs) > 0 {
		b.WriteString("### Regressions\n\n")
		for _, c := range failedRegs {
			fmt.Fprintf(&b, "- **Regression #%d** (input seq %d): %s\n", c.ID, c.InputSeq, c.Mutation)
			if c.Detail != "" {
				fmt.Fprintf(&b, "  - Detail: %s\n", c.Detail)
			}
			if c.File != "" {
				fmt.Fprintf(&b, "  - Compare builds:\n    ```sh\n    kavach replay %s --json --bin %s\n    kavach replay %s --json --bin %s\n    ```\n",
					shellArg(c.File), shellArg(oldBin), shellArg(c.File), shellArg(newBin))
			}
		}
		b.WriteByte('\n')
	}

	if len(commands) > 0 && len(failedVars) == 0 && len(failedRegs) == 0 {
		b.WriteString("### Replay Command\n\n```sh\n")
		for _, cmd := range commands {
			b.WriteString(cmd + "\n")
		}
		b.WriteString("```\n\n")
	}

	appendInvariantCasesTable(&b, "New Build Invariant Coverage (`cases`)", d.InvariantStats, format == FormatPR)

	md := b.String()
	if format == FormatJSON {
		norm := NormalizedReport{
			Kind:             KindDiff,
			Title:            "Kavach Fix Verification",
			Passed:           passed,
			Summary:          fmt.Sprintf("%s: %s (variants %d/%d, regressions %d/%d)", d.Fixture, d.Verdict, d.Variants.Passing, d.Variants.Reproducing, d.Regressions.Passing, d.Regressions.Counted),
			Commands:         commands,
			InvariantStats:   d.InvariantStats,
			ReorderedEffects: d.ReorderedEffects,
			Warnings:         d.Warnings,
			Markdown:         md,
		}
		out, err := json.MarshalIndent(norm, "", "  ")
		return string(out) + "\n", err
	}
	return md, nil
}

func renderDiffMulti(m *DiffMultiJSON, format, binOverride string) (string, error) {
	var b strings.Builder
	switch format {
	case FormatIssue:
		fmt.Fprintf(&b, "# [kavach diff] Fix verification across %d fixture(s)\n\n", len(m.Fixtures))
		b.WriteString("> **Source**: Fix verification (`kavach diff` comparing `--old` vs `--new` builds).\n\n")
	case FormatPR:
		badge := "✅ FIXED"
		if !m.Passed {
			badge = "❌ FAILED"
		}
		fmt.Fprintf(&b, "### %s — Kavach Fix Verification (%d fixtures)\n\n", badge, len(m.Fixtures))
	default:
		fmt.Fprintf(&b, "## Kavach Fix Verification (%d fixtures)\n\n", len(m.Fixtures))
	}

	b.WriteString("| Fixture | Old | New | Variants (Pass / Repro) | Regressions | Verdict |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | --- |\n")
	var commands []string
	var stats []replay.InvariantStat
	var allReordered []replay.ReorderedEffect
	var allWarnings []replay.Warning
	for _, d := range m.Fixtures {
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %d / %d | %d / %d | **`%s`** |\n",
			d.Fixture, d.Old, d.New, d.Variants.Passing, d.Variants.Reproducing, d.Regressions.Passing, d.Regressions.Counted, d.Verdict)
		newBin := binOverride
		if newBin == "" {
			newBin = d.NewBin
		}
		if newBin == "" {
			newBin = "<new-host-command>"
		}
		for _, c := range d.Variants.Checks {
			if c.Reproduces && !c.Passed && c.File != "" {
				commands = append(commands, fmt.Sprintf("kavach replay %s --bin %s", shellArg(c.File), shellArg(newBin)))
			}
		}
		stats = append(stats, d.InvariantStats...)
		allReordered = append(allReordered, d.ReorderedEffects...)
		allWarnings = append(allWarnings, d.Warnings...)
	}
	b.WriteByte('\n')

	appendReorderedEffectsSection(&b, allReordered)
	appendWarningsSection(&b, allWarnings, len(allReordered) > 0)

	if len(commands) > 0 {
		b.WriteString("### Reproduction Commands\n\n```sh\n")
		for _, c := range commands {
			b.WriteString(c + "\n")
		}
		b.WriteString("```\n\n")
	}

	appendInvariantCasesTable(&b, "Invariant Coverage (`cases`)", stats, format == FormatPR)

	md := b.String()
	if format == FormatJSON {
		norm := NormalizedReport{
			Kind:             KindDiff,
			Title:            "Kavach Fix Verification (Multi-Fixture)",
			Passed:           m.Passed,
			Summary:          fmt.Sprintf("%d fixture(s), passed=%v", len(m.Fixtures), m.Passed),
			Commands:         commands,
			InvariantStats:   stats,
			ReorderedEffects: allReordered,
			Warnings:         allWarnings,
			Markdown:         md,
		}
		out, err := json.MarshalIndent(norm, "", "  ")
		return string(out) + "\n", err
	}
	return md, nil
}

func renderComposeExplore(c *ComposeJSON, format string) (string, error) {
	passed := c.Passed()
	var commands []string
	for _, f := range c.Findings {
		if dir := c.ReproDirs[f.ID]; dir != "" {
			commands = append(commands, fmt.Sprintf("./%s/repro.sh", strings.TrimSuffix(dir, "/")))
		}
		commands = append(commands, fmt.Sprintf("kavach compose run --schedule %q", f.MinimalSchedule.String()))
	}

	var b strings.Builder
	switch format {
	case FormatIssue:
		title := fmt.Sprintf("[kavach compose] %d failure(s) discovered under Docker Compose fault exploration", len(c.Findings))
		if len(c.Findings) == 0 && len(c.Inconclusive) > 0 {
			title = fmt.Sprintf("[kavach compose] %d inconclusive run(s): the workload did not finish", len(c.Inconclusive))
		} else if !c.BaselinePassed {
			title = "[kavach compose] Baseline check failed before fault injection"
		} else if len(c.Findings) == 0 {
			title = fmt.Sprintf("[kavach compose] 0 failures across %d fault trial(s)", c.TrialsRun)
		}
		fmt.Fprintf(&b, "# %s\n\n", title)
		b.WriteString("> **Source**: Black-box Docker Compose fault exploration (`kavach compose explore`).\n")
		b.WriteString("> Failures were triggered by deterministic fault schedules (kills, pauses, partitions, proxy faults, clock skews) against live containers.\n\n")
	case FormatPR:
		badge := "✅ PASS"
		if !passed {
			badge = "❌ FAILURES FOUND"
		}
		if len(c.Findings) == 0 && len(c.Inconclusive) > 0 {
			badge = "⚠️ INCONCLUSIVE"
		}
		fmt.Fprintf(&b, "### %s — Kavach Compose Exploration (`kavach compose`)\n\n", badge)
	default:
		b.WriteString("## Kavach Compose Exploration (`kavach compose`)\n\n")
	}

	fmt.Fprintf(&b, "- **Baseline Passed**: `%v`\n", c.BaselinePassed)
	fmt.Fprintf(&b, "- **Trials Run**: %d\n", c.TrialsRun)
	fmt.Fprintf(&b, "- **Findings**: %d\n", len(c.Findings))
	fmt.Fprintf(&b, "- **Inconclusive**: %d\n\n", len(c.Inconclusive))

	if !c.BaselinePassed && c.BaselineResult != nil && len(c.BaselineResult.Failures) > 0 {
		b.WriteString("### Baseline Failures\n\n")
		for _, fl := range c.BaselineResult.Failures {
			fmt.Fprintf(&b, "- **[%s] %s**: %s\n", fl.Kind, fl.Name, fl.Message)
		}
		b.WriteByte('\n')
	}

	if len(c.Findings) > 0 {
		b.WriteString("### Findings\n\n")
		b.WriteString("| ID | Confirmed | Actions (Orig → Min) | Minimal Schedule | Failure |\n")
		b.WriteString("| --- | --- | ---: | --- | --- |\n")
		for _, f := range c.Findings {
			failMsg := ""
			if len(f.MinimalResult.Failures) > 0 {
				fl := f.MinimalResult.Failures[0]
				failMsg = fmt.Sprintf("[%s] %s: %s", fl.Kind, fl.Name, fl.Message)
			}
			confStr := fmt.Sprintf("%v (%d/%d)", f.Confirmed, f.ConfirmSuccesses, f.ConfirmAttempts)
			fmt.Fprintf(&b, "| `%s` | %s | %d → %d | `%s` | %s |\n",
				f.ID, confStr, len(f.OriginalSchedule.Actions), len(f.MinimalSchedule.Actions),
				escapeMDCell(f.MinimalSchedule.String()), escapeMDCell(failMsg))
		}
		b.WriteByte('\n')

		b.WriteString("### Reproduction\n\n")
		for _, f := range c.Findings {
			fmt.Fprintf(&b, "- **`%s`**:\n  ```sh\n  kavach compose run --schedule %q\n  ```\n", f.ID, f.MinimalSchedule.String())
			if dir := c.ReproDirs[f.ID]; dir != "" {
				fmt.Fprintf(&b, "  Zero-Kavach repro script: `%s/repro.sh`\n", strings.TrimSuffix(dir, "/"))
			}
		}
		b.WriteByte('\n')
	}

	if len(c.Inconclusive) > 0 {
		b.WriteString("### Inconclusive\n\nThe workload died in these runs, so their checks prove nothing.\n\n")
		for _, r := range c.Inconclusive {
			msg := ""
			if len(r.Failures) > 0 {
				msg = fmt.Sprintf(": %s: %s", r.Failures[0].Name, r.Failures[0].Message)
			}
			fmt.Fprintf(&b, "- `%s`%s\n", r.Schedule.String(), msg)
		}
		b.WriteByte('\n')
	}

	md := b.String()
	if format == FormatJSON {
		norm := NormalizedReport{
			Kind:     KindCompose,
			Title:    "Kavach Compose Exploration",
			Passed:   passed,
			Summary:  fmt.Sprintf("baseline_passed=%v, trials=%d, findings=%d, inconclusive=%d", c.BaselinePassed, c.TrialsRun, len(c.Findings), len(c.Inconclusive)),
			Commands: commands,
			Markdown: md,
		}
		out, err := json.MarshalIndent(norm, "", "  ")
		return string(out) + "\n", err
	}
	return md, nil
}

func renderComposeRun(r *ComposeRunJSON, format string) (string, error) {
	schedStr := r.Schedule.String()
	cmd := fmt.Sprintf("kavach compose run --schedule %q", schedStr)

	status, badge := passFailLabel(r.Passed), "✅ PASS"
	if r.Inconclusive {
		status, badge = "INCONCLUSIVE (the workload did not finish)", "⚠️ INCONCLUSIVE"
	} else if !r.Passed {
		badge = "❌ FAILED"
	}

	var b strings.Builder
	switch format {
	case FormatIssue:
		fmt.Fprintf(&b, "# [kavach compose run] Schedule `%s` %s\n\n", schedStr, status)
		b.WriteString("> **Source**: Black-box Docker Compose schedule execution (`kavach compose run`).\n\n")
	case FormatPR:
		fmt.Fprintf(&b, "### %s — Kavach Compose Run\n\n", badge)
	default:
		b.WriteString("## Kavach Compose Schedule Run\n\n")
	}
	fmt.Fprintf(&b, "- **Status**: %s\n", status)
	fmt.Fprintf(&b, "- **Schedule**: `%s`\n", orNA(schedStr))
	fmt.Fprintf(&b, "- **Outcomes**: acked=%d, failed=%d, unknown=%d\n\n",
		len(r.Outcomes.Acked), len(r.Outcomes.Failed), len(r.Outcomes.Unknown))
	if len(r.Failures) > 0 {
		b.WriteString("### Failures\n\n")
		for _, fl := range r.Failures {
			fmt.Fprintf(&b, "- **[%s] %s**: %s\n", fl.Kind, fl.Name, fl.Message)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "### Replay Command\n\n```sh\n%s\n```\n\n", cmd)

	md := b.String()
	if format == FormatJSON {
		norm := NormalizedReport{
			Kind:     KindCompose,
			Title:    "Kavach Compose Run",
			Passed:   r.Passed,
			Summary:  fmt.Sprintf("schedule=%s passed=%v inconclusive=%v failures=%d", schedStr, r.Passed, r.Inconclusive, len(r.Failures)),
			Commands: []string{cmd},
			Markdown: md,
		}
		out, err := json.MarshalIndent(norm, "", "  ")
		return string(out) + "\n", err
	}
	return md, nil
}

func renderRulesCheck(rc *RulesCheckJSON, format string) (string, error) {
	var b strings.Builder
	switch format {
	case FormatIssue:
		fmt.Fprintf(&b, "# [kavach rules check] %s (%s)\n\n", passFailLabel(rc.Passed), orNA(rc.Summary))
		b.WriteString("> **Source**: Declarative invariant verification (`kavach rules check`).\n\n")
	case FormatPR:
		badge := "✅ PASS"
		if !rc.Passed {
			badge = "❌ FAIL"
		}
		fmt.Fprintf(&b, "### %s — Kavach Invariant Rules Check (`kavach rules check`)\n\n", badge)
	default:
		b.WriteString("## Kavach Invariant Rules Check (`kavach rules check`)\n\n")
	}

	if rc.InvariantsPath != "" {
		fmt.Fprintf(&b, "- **Invariants File**: `%s`\n", rc.InvariantsPath)
	}
	if len(rc.Capsules) > 0 {
		fmt.Fprintf(&b, "- **Capsules**: %d\n", len(rc.Capsules))
	}
	fmt.Fprintf(&b, "- **Status**: %s\n", passFailLabel(rc.Passed))
	if rc.Summary != "" {
		fmt.Fprintf(&b, "- **Summary**: %s\n", rc.Summary)
	}
	b.WriteByte('\n')

	if len(rc.Rules) > 0 {
		b.WriteString("### Rules\n\n")
		b.WriteString("| Rule | Kind | Cases | Status | Mutation | Detail |\n")
		b.WriteString("| --- | --- | ---: | --- | --- | --- |\n")
		for _, r := range rc.Rules {
			detail := r.Detail
			if r.MutationDetail != "" && r.MutationStatus == "blind" {
				if detail != "" {
					detail += "; "
				}
				detail += r.MutationDetail
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | %d | `%s` | `%s` | %s |\n",
				r.Name, r.Kind, r.Cases, r.Status, orNA(r.MutationStatus), escapeMDCell(orNA(detail)))
		}
		b.WriteByte('\n')
	}

	appendRuleLintWarningsSection(&b, rc.LintWarnings)

	md := b.String()
	if format == FormatJSON {
		norm := NormalizedReport{
			Kind:         KindRulesCheck,
			Title:        "Kavach Invariant Rules Check",
			Passed:       rc.Passed,
			Summary:      rc.Summary,
			LintWarnings: rc.LintWarnings,
			Markdown:     md,
		}
		out, err := json.MarshalIndent(norm, "", "  ")
		return string(out) + "\n", err
	}
	return md, nil
}

func appendRuleLintWarningsSection(b *strings.Builder, lints []replay.RuleLintWarning) {
	if len(lints) == 0 {
		return
	}
	b.WriteString("### ⚠️ Contract Consistency Lint Warnings\n\n")
	for _, lw := range lints {
		target := lw.Rule
		if lw.Sink != "" {
			if target != "" {
				target += " (`" + lw.Sink + "`)"
			} else {
				target = "`" + lw.Sink + "`"
			}
		}
		if target != "" {
			fmt.Fprintf(b, "- **`%s`** — %s: %s\n", lw.Code, target, lw.Message)
		} else {
			fmt.Fprintf(b, "- **`%s`**: %s\n", lw.Code, lw.Message)
		}
	}
	b.WriteByte('\n')
}

func appendReorderedEffectsSection(b *strings.Builder, reordered []replay.ReorderedEffect) {
	if len(reordered) == 0 {
		return
	}
	b.WriteString("### ⚠️ Reordered Mutating Effects (`reordered_effects`)\n\n")
	b.WriteString("> **Warning**: The new build inverted the relative execution order of mutating effects compared to `--old`. Verify cross-service causal contracts (`causal_order`) or re-run with `--strict-effect-order` to fail hard.\n\n")
	for _, re := range reordered {
		for _, sp := range re.SwappedPairs {
			fmt.Fprintf(b, "- **Step %d**: Patch moved `%s` ahead of `%s`\n", re.Step, sp.After, sp.Before)
		}
		if len(re.SwappedPairs) == 0 {
			fmt.Fprintf(b, "- **Step %d**: Mutating effect order changed\n", re.Step)
		}
		fmt.Fprintf(b, "  - **Old order**: `%s`\n", strings.Join(re.OldOrder, " → "))
		fmt.Fprintf(b, "  - **New order**: `%s`\n", strings.Join(re.NewOrder, " → "))
	}
	b.WriteByte('\n')
}

func appendWarningsSection(b *strings.Builder, warnings []replay.Warning, skipReordered bool) {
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
	b.WriteString("### ⚠️ Diagnostic Warnings\n\n")
	for _, w := range filtered {
		loc := ""
		if w.Step > 0 {
			loc = fmt.Sprintf(" (step %d)", w.Step)
		}
		fmt.Fprintf(b, "- **`%s`**%s: %s\n", w.Code, loc, w.Message)
		if w.Detail != "" {
			fmt.Fprintf(b, "  - %s\n", w.Detail)
		}
		if w.Code == replay.WarningClockRot && !strings.Contains(w.Detail, "--rebase-timestamps") {
			b.WriteString("  - **Remediation**: Virtualize payload TTL checks via `env.Now()` / `kavach/clock`, or replay aged capsules with `--rebase-timestamps`.\n")
		}
	}
	b.WriteByte('\n')
}

func appendInvariantCasesTable(b *strings.Builder, heading string, stats []replay.InvariantStat, collapsible bool) {
	if len(stats) == 0 {
		return
	}
	vacuousCount := 0
	for _, st := range stats {
		if st.Status == replay.InvariantStatusVacuous || st.Status == replay.InvariantStatusNotExercised {
			vacuousCount++
		}
	}
	if collapsible && len(stats) > 5 {
		fmt.Fprintf(b, "<details>\n<summary>%s (%d rules, %d vacuous/not_exercised)</summary>\n\n", heading, len(stats), vacuousCount)
	} else {
		fmt.Fprintf(b, "### %s\n\n", heading)
	}
	if vacuousCount > 0 {
		fmt.Fprintf(b, "> **Warning**: %d invariant rule(s) evaluated `0` cases (`vacuous` / `not_exercised`) — verify field/sink selectors.\n\n", vacuousCount)
	}
	b.WriteString("| Invariant | Kind | Cases | Status | Detail |\n")
	b.WriteString("| --- | --- | ---: | --- | --- |\n")
	for _, st := range stats {
		statusDisp := "`" + st.Status + "`"
		if st.Status == replay.InvariantStatusVacuous || st.Status == replay.InvariantStatusNotExercised {
			statusDisp = "⚠️ `" + st.Status + "`"
		} else if st.Status == replay.InvariantStatusViolated {
			statusDisp = "❌ `" + st.Status + "`"
		}
		fmt.Fprintf(b, "| `%s` | `%s` | %d | %s | %s |\n",
			st.Name, st.Kind, st.Cases, statusDisp, escapeMDCell(orNA(st.Detail)))
	}
	b.WriteByte('\n')
	if collapsible && len(stats) > 5 {
		b.WriteString("</details>\n\n")
	}
}

func passFailLabel(passed bool) string {
	if passed {
		return "PASS"
	}
	return "FAIL"
}

func orNA(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func shellArg(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\n'\"\\$`!*?()[]{}<>|;&") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
