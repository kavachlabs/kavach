package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kmap"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

type shrinkCommandOptions struct {
	Fixture           string
	Bin               string
	InvariantsPath    string
	OutPath           string
	ShrinkFields      bool
	Causality         bool
	CausalityPoints   int
	CausalityBranches int
	CausalitySeed     int64
	OverlayOut        string
}

func cmdShrink(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("shrink", stderr)
	bin := fs.String("bin", os.Getenv("KAVACH_BIN"), "host command (kavach-host is appended)")
	invariantsPath := fs.String("invariants", "", "path to .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	var outPath string
	fs.StringVar(&outPath, "o", "", "output path for shrunk .kavach fixture")
	fs.StringVar(&outPath, "out", "", "output path for shrunk .kavach fixture")
	shrinkFields := fs.Bool("shrink-fields", false, "also minimize JSON payload fields using ddmin")
	causality := fs.Bool("causality", false, "run prefix causality analysis on the shrunk fixture")
	causalityPoints := fs.Int("causality-points", 8, "initial prefix points spread over 0..N for --causality")
	causalityBranches := fs.Int("causality-branches", 16, "perturbed continuations per prefix for --causality")
	causalitySeed := fs.Int64("causality-seed", 1, "deterministic PRNG seed for --causality")
	overlayOut := fs.String("overlay-out", "", "write a kavach map stage overlay JSON highlighting the causal root-cause step")
	asJSON := fs.Bool("json", false, "print shrink result as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	fixture, ok := oneFixture("shrink", pos, stderr)
	if !ok {
		return exitUsage
	}
	if strings.TrimSpace(*bin) == "" {
		fmt.Fprintln(stderr, "kavach shrink: --bin or KAVACH_BIN is required")
		return exitError
	}
	if *causalityPoints < 1 {
		fmt.Fprintln(stderr, "kavach shrink: --causality-points must be >= 1")
		return exitUsage
	}
	if *causalityBranches < 1 {
		fmt.Fprintln(stderr, "kavach shrink: --causality-branches must be >= 1")
		return exitUsage
	}

	useCausality := *causality || *overlayOut != ""
	invPath := resolveInvariantsPath(*invariantsPath, fixture)
	start := time.Now()
	sr, err := runShrinkCommandWithOptions(shrinkCommandOptions{
		Fixture:           fixture,
		Bin:               *bin,
		InvariantsPath:    invPath,
		OutPath:           outPath,
		ShrinkFields:      *shrinkFields,
		Causality:         useCausality,
		CausalityPoints:   *causalityPoints,
		CausalityBranches: *causalityBranches,
		CausalitySeed:     *causalitySeed,
		OverlayOut:        *overlayOut,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach shrink: %v\n", err)
		return exitError
	}
	wall := time.Since(start)

	if *asJSON {
		payload := map[string]any{
			"fixture":                 fixture,
			"out_file":                outPath,
			"failure":                 sr.Failure,
			"verdict":                 sr.Result.String(),
			"original_steps":          sr.OriginalSteps,
			"shrunk_steps":            sr.ShrunkSteps,
			"original_records":        sr.OriginalRecords,
			"shrunk_records":          sr.ShrunkRecords,
			"evaluations":             sr.Evaluations,
			"minimized_steps":         sr.MinimizedSteps,
			"minimized_batch_records": sr.MinimizedBatchRecords,
			"minimized_faults":        sr.MinimizedFaults,
			"minimized_clocks":        sr.MinimizedClocks,
			"minimized_fields":        sr.MinimizedFields,
			"wall_ms":                 ms(wall),
		}
		if sr.Causality != nil {
			payload["causality"] = sr.Causality
		}
		if *overlayOut != "" {
			payload["overlay_file"] = *overlayOut
		}
		if writeJSON(stdout, stderr, payload) != exitPass {
			return exitError
		}
		return exitPass
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH SHRINK")
	fmt.Fprintf(stdout, "%s%s\n", u.label("fixture", 12), fixture)
	fmt.Fprintf(stdout, "%s%s\n", u.label("failure", 12), sr.Failure)
	fmt.Fprintf(stdout, "%s%d → %d steps (%d → %d records, %d replay evals)\n",
		u.label("shrunk", 12), sr.OriginalSteps, sr.ShrunkSteps, sr.OriginalRecords, sr.ShrunkRecords, sr.Evaluations)
	if sr.Causality != nil {
		if sr.Causality.Jump != nil {
			fmt.Fprintf(stdout, "%sroot-cause step %d (seq %d): %.0f%% → %.0f%% failure rate (%d replays)\n",
				u.label("causality", 12),
				sr.Causality.Jump.Prefix,
				sr.Causality.Jump.Seq,
				sr.Causality.Jump.Before*100,
				sr.Causality.Jump.After*100,
				sr.Causality.Replays)
		} else {
			fmt.Fprintf(stdout, "%sno causal jump detected across %d prefix(es) (%d replays)\n",
				u.label("causality", 12), len(sr.Causality.Points), sr.Causality.Replays)
		}
	}
	if *overlayOut != "" {
		fmt.Fprintf(stdout, "%s%s\n", u.label("overlay", 12), *overlayOut)
	}
	if outPath != "" {
		fmt.Fprintf(stdout, "%s%s\n", u.label("saved", 12), outPath)
		fmt.Fprintf(stdout, "%skavach replay %s --bin %s\n", u.label("replay", 12), outPath, *bin)
	} else {
		fmt.Fprintf(stdout, "%s(pass -o out.kavach to write shrunk fixture)\n", u.label("note", 12))
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("wall", 12), u.paint(fmt.Sprintf("%.1f ms", ms(wall)), ansiYellow))
	return exitPass
}

func runShrinkCommand(fixture, bin, invPath, outPath string, shrinkFields bool) (*replay.ShrinkResult, error) {
	return runShrinkCommandWithOptions(shrinkCommandOptions{
		Fixture:        fixture,
		Bin:            bin,
		InvariantsPath: invPath,
		OutPath:        outPath,
		ShrinkFields:   shrinkFields,
	})
}

func runShrinkCommandWithOptions(opts shrinkCommandOptions) (*replay.ShrinkResult, error) {
	if opts.Fixture == "" {
		return nil, errors.New("fixture is required")
	}
	if strings.TrimSpace(opts.Bin) == "" {
		return nil, errors.New("host command (--bin or KAVACH_BIN) is required")
	}
	j, err := journal.ReadFile(opts.Fixture)
	if err != nil {
		return nil, err
	}
	pool, err := replay.NewHostPool(opts.Bin)
	if err != nil {
		return nil, err
	}
	defer pool.Close()

	useCausality := opts.Causality || opts.OverlayOut != ""
	sr, err := replay.ShrinkWith(j, pool.Run, replay.ShrinkOptions{
		InvariantsPath: opts.InvariantsPath,
		ShrinkFields:   opts.ShrinkFields,
		Causality:      useCausality,
		CausalityOptions: replay.CausalityOptions{
			Points:         opts.CausalityPoints,
			Branches:       opts.CausalityBranches,
			Seed:           opts.CausalitySeed,
			InvariantsPath: opts.InvariantsPath,
		},
	})
	if err != nil {
		return nil, err
	}
	if opts.OutPath != "" && sr.Shrunk != nil {
		if dir := filepath.Dir(opts.OutPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
		if err := journal.WriteFile(opts.OutPath, sr.Shrunk.Header.Meta, sr.Shrunk.Records); err != nil {
			return nil, err
		}
	}
	if opts.OverlayOut != "" && sr.Causality != nil {
		if err := writeCausalityOverlay(opts.OverlayOut, opts.Fixture, opts.OutPath, j, sr); err != nil {
			return nil, err
		}
	}
	return sr, nil
}

type shrinkStepMeta struct {
	seq      uint64
	source   string
	position string
	data     []byte
	sink     string
}

func extractShrinkJournalSteps(j *journal.Journal) []shrinkStepMeta {
	if j == nil {
		return nil
	}
	var steps []shrinkStepMeta
	var cur *shrinkStepMeta
	for _, r := range j.Records {
		switch r.Type {
		case journal.TypeInput:
			if cur != nil {
				steps = append(steps, *cur)
			}
			cur = &shrinkStepMeta{
				seq:      r.Seq,
				source:   r.Source,
				position: r.Position,
				data:     r.Data,
			}
		case journal.TypeOutput:
			if cur != nil && cur.sink == "" {
				cur.sink = r.Sink
			}
		}
	}
	if cur != nil {
		steps = append(steps, *cur)
	}
	return steps
}

// mapShrunkStepsToOriginal maps each step index in shrunk to the corresponding
// original input seq when the shrunk fixture was not saved with -o.
func mapShrunkStepsToOriginal(orig, shrunk *journal.Journal) []uint64 {
	origSteps := extractShrinkJournalSteps(orig)
	shrunkSteps := extractShrinkJournalSteps(shrunk)
	if len(shrunkSteps) == 0 {
		return nil
	}
	out := make([]uint64, len(shrunkSteps))
	cursor := 0
	for i, ss := range shrunkSteps {
		matched := false
		// 1. Exact (source, position, data) match in order.
		for j := cursor; j < len(origSteps); j++ {
			os := origSteps[j]
			if os.source == ss.source && os.position == ss.position && bytes.Equal(os.data, ss.data) {
				out[i] = os.seq
				cursor = j + 1
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		// 2. Fallback to (source, position) match (e.g. when --shrink-fields trimmed fields).
		for j := cursor; j < len(origSteps); j++ {
			os := origSteps[j]
			if os.source == ss.source && os.position == ss.position {
				out[i] = os.seq
				cursor = j + 1
				matched = true
				break
			}
		}
		if !matched {
			out[i] = ss.seq
		}
	}
	return out
}

func writeCausalityOverlay(overlayPath, origFixturePath, outPath string, origJ *journal.Journal, sr *replay.ShrinkResult) error {
	targetFixture := origFixturePath
	useShrunkFile := outPath != ""
	if useShrunkFile {
		targetFixture = outPath
	}

	absOv, err := filepath.Abs(overlayPath)
	if err != nil {
		return err
	}
	absFix, err := filepath.Abs(targetFixture)
	if err != nil {
		return err
	}
	relFix, err := filepath.Rel(filepath.Dir(absOv), absFix)
	if err != nil {
		relFix = absFix
	}
	relFix = filepath.ToSlash(relFix)

	shrunkSteps := extractShrinkJournalSteps(sr.Shrunk)
	origSteps := extractShrinkJournalSteps(origJ)
	var origSeqByShrunkIdx []uint64
	if !useShrunkFile {
		origSeqByShrunkIdx = mapShrunkStepsToOriginal(origJ, sr.Shrunk)
	}

	origBySeq := make(map[uint64]shrinkStepMeta, len(origSteps))
	for _, s := range origSteps {
		origBySeq[s.seq] = s
	}

	round3 := func(v float64) float64 {
		return math.Round(v*1000) / 1000
	}

	cr := sr.Causality
	summary := fmt.Sprintf("Prefix causality across %d prefix point(s) (%d replays)", len(cr.Points), cr.Replays)
	if cr.Jump != nil {
		jumpFixSeq := cr.Jump.Seq
		if !useShrunkFile && cr.Jump.Prefix > 0 && cr.Jump.Prefix <= len(origSeqByShrunkIdx) {
			jumpFixSeq = origSeqByShrunkIdx[cr.Jump.Prefix-1]
		}
		summary = fmt.Sprintf("Root-cause step at prefix %d (seq %d): failure rate jumped %.0f%% → %.0f%% (%d replays)",
			cr.Jump.Prefix, jumpFixSeq, cr.Jump.Before*100, cr.Jump.After*100, cr.Replays)
	}

	stages := make([]kmap.Stage, 0, len(cr.Points))
	for _, pt := range cr.Points {
		isJump := cr.Jump != nil && pt.Prefix == cr.Jump.Prefix
		fixSeq := pt.Seq
		if !useShrunkFile && pt.Prefix > 0 && pt.Prefix <= len(origSeqByShrunkIdx) {
			fixSeq = origSeqByShrunkIdx[pt.Prefix-1]
		}

		status := "info"
		switch {
		case isJump:
			status = "fail"
		case cr.Jump != nil && pt.Prefix > cr.Jump.Prefix:
			status = "warn"
		case pt.Rate == 0:
			status = "pass"
		}

		validRuns := pt.Runs - pt.Discarded
		if validRuns < 0 {
			validRuns = 0
		}

		var title, verdict, detail string
		if pt.Prefix == 0 {
			title = "Prefix 0 (empty)"
			verdict = fmt.Sprintf("rate=%.0f%% (%d/%d)", pt.Rate*100, pt.Failures, validRuns)
			detail = fmt.Sprintf("No prefix steps locked; %d/%d perturbed continuations failed with %s.", pt.Failures, validRuns, cr.Failure)
		} else if isJump {
			title = fmt.Sprintf("Root cause · step %d (seq %d)", pt.Prefix, fixSeq)
			verdict = fmt.Sprintf("root-cause: %.0f%% → %.0f%%", cr.Jump.Before*100, cr.Jump.After*100)
			detail = fmt.Sprintf("Root-cause step: locking prefix %d (through step seq %d) raised failure rate for %s from %.1f%% to %.1f%%.",
				pt.Prefix, fixSeq, cr.Failure, cr.Jump.Before*100, cr.Jump.After*100)
		} else {
			title = fmt.Sprintf("Prefix %d (seq %d)", pt.Prefix, fixSeq)
			verdict = fmt.Sprintf("rate=%.0f%% (%d/%d)", pt.Rate*100, pt.Failures, validRuns)
			detail = fmt.Sprintf("First %d step(s) kept verbatim (through seq %d); %d/%d valid continuations failed with %s.",
				pt.Prefix, fixSeq, pt.Failures, validRuns, cr.Failure)
		}

		metrics := map[string]any{
			"prefix":    pt.Prefix,
			"seq":       pt.Seq,
			"rate":      round3(pt.Rate),
			"runs":      pt.Runs,
			"failures":  pt.Failures,
			"discarded": pt.Discarded,
		}
		if fixSeq != pt.Seq {
			metrics["fixture_seq"] = fixSeq
		}
		if isJump {
			metrics["root_cause"] = true
			metrics["rate_before"] = round3(cr.Jump.Before)
			metrics["rate_after"] = round3(cr.Jump.After)
		}

		var items []kmap.Item
		if pt.Prefix > 0 && pt.Prefix <= len(shrunkSteps) {
			sm := shrunkSteps[pt.Prefix-1]
			sink := sm.sink
			if origM, ok := origBySeq[fixSeq]; ok {
				if sink == "" {
					sink = origM.sink
				}
			}
			label := "step"
			if isJump {
				label = "root-cause"
			}
			payload := strings.TrimSpace(string(sm.data))
			if len(payload) > 240 {
				payload = payload[:237] + "..."
			}
			posText := sm.source
			if sm.position != "" {
				posText += " @ " + sm.position
			}
			if payload != "" {
				posText += "\n" + payload
			}
			items = append(items, kmap.Item{
				Label:  label,
				Status: status,
				Text:   posText,
				Sink:   sink,
			})
		}

		stages = append(stages, kmap.Stage{
			ID:      fmt.Sprintf("prefix-%d", pt.Prefix),
			Title:   title,
			Status:  status,
			Verdict: verdict,
			Detail:  detail,
			Fixture: relFix,
			Metrics: metrics,
			Items:   items,
		})
	}

	ov := kmap.Overlay{
		Version: 1,
		Mode:    "causality",
		Title:   "Prefix Causality Analysis",
		Summary: summary,
		Lanes: []kmap.Lane{{
			ID:     "causality",
			Title:  fmt.Sprintf("%s · %s", filepath.Base(targetFixture), sr.Failure),
			Stages: stages,
		}},
	}

	if dir := filepath.Dir(absOv); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(ov, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(absOv, append(raw, '\n'), 0o644)
}
