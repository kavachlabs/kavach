package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func cmdShrink(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("shrink", stderr)
	bin := fs.String("bin", os.Getenv("KAVACH_BIN"), "host command (kavach-host is appended)")
	invariantsPath := fs.String("invariants", "", "path to .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	var outPath string
	fs.StringVar(&outPath, "o", "", "output path for shrunk .kavach fixture")
	fs.StringVar(&outPath, "out", "", "output path for shrunk .kavach fixture")
	shrinkFields := fs.Bool("shrink-fields", false, "also minimize JSON payload fields using ddmin")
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

	invPath := resolveInvariantsPath(*invariantsPath, fixture)
	start := time.Now()
	sr, err := runShrinkCommand(fixture, *bin, invPath, outPath, *shrinkFields)
	if err != nil {
		fmt.Fprintf(stderr, "kavach shrink: %v\n", err)
		return exitError
	}
	wall := time.Since(start)

	if *asJSON {
		if writeJSON(stdout, stderr, map[string]any{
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
		}) != exitPass {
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
	if fixture == "" {
		return nil, errors.New("fixture is required")
	}
	if strings.TrimSpace(bin) == "" {
		return nil, errors.New("host command (--bin or KAVACH_BIN) is required")
	}
	j, err := journal.ReadFile(fixture)
	if err != nil {
		return nil, err
	}
	pool, err := replay.NewHostPool(bin)
	if err != nil {
		return nil, err
	}
	defer pool.Close()

	sr, err := replay.ShrinkWith(j, pool.Run, replay.ShrinkOptions{
		InvariantsPath: invPath,
		ShrinkFields:   shrinkFields,
	})
	if err != nil {
		return nil, err
	}
	if outPath != "" && sr.Shrunk != nil {
		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
		if err := journal.WriteFile(outPath, sr.Shrunk.Header.Meta, sr.Shrunk.Records); err != nil {
			return nil, err
		}
	}
	return sr, nil
}
