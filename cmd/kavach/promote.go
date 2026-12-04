package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func cmdPromote(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("promote", stderr)
	var outPath string
	fs.StringVar(&outPath, "o", "", "output .kavach file (single capsule) or directory (multiple capsules)")
	fs.StringVar(&outPath, "out", "", "output .kavach file (single capsule) or directory (multiple capsules)")
	invariantsPath := fs.String("invariants", "", "path to .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	asJSON := fs.Bool("json", false, "print promotion summary as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) == 0 {
		fmt.Fprintln(stderr, "kavach promote: expected at least one <capsule-or-kar> path")
		return exitUsage
	}

	start := time.Now()
	type batch struct {
		source  string
		results []*replay.PromoteResult
	}
	var batches []batch
	total := 0
	for _, p := range pos {
		invPath := resolveInvariantsPath(*invariantsPath, p)
		rs, err := replay.PromoteFile(p, replay.PromoteOptions{
			InvariantsPath: invPath,
		})
		if err != nil {
			fmt.Fprintf(stderr, "kavach promote: %v\n", err)
			return exitError
		}
		batches = append(batches, batch{source: p, results: rs})
		total += len(rs)
	}

	outIsDir := false
	if outPath != "" {
		if st, err := os.Stat(outPath); err == nil && st.IsDir() {
			outIsDir = true
		} else if strings.HasSuffix(outPath, "/") || strings.HasSuffix(outPath, string(os.PathSeparator)) {
			outIsDir = true
		} else if total > 1 && !strings.HasSuffix(strings.ToLower(outPath), ".kavach") {
			outIsDir = true
		}
		if total > 1 && !outIsDir {
			fmt.Fprintf(stderr, "kavach promote: -o %q must be a directory when promoting %d capsules\n", outPath, total)
			return exitUsage
		}
	}

	usedPaths := map[string]int{}
	all := make([]*replay.PromoteResult, 0, total)
	for _, b := range batches {
		for idx, pr := range b.results {
			var target string
			if outPath != "" && !outIsDir {
				target = outPath
			} else {
				dir := filepath.Dir(b.source)
				if outIsDir {
					dir = outPath
				}
				name := defaultAntibodyFilename(pr, idx, len(b.results))
				target = filepath.Join(dir, name)
				if n := usedPaths[target]; n > 0 {
					stem := strings.TrimSuffix(name, ".antibody.kavach")
					target = filepath.Join(dir, fmt.Sprintf("%s-%d.antibody.kavach", stem, n+1))
				}
				usedPaths[filepath.Join(dir, name)]++
			}
			if parent := filepath.Dir(target); parent != "" && parent != "." {
				if err := os.MkdirAll(parent, 0o755); err != nil {
					fmt.Fprintf(stderr, "kavach promote: %v\n", err)
					return exitError
				}
			}
			if err := journal.WriteFile(target, pr.Antibody.Header.Meta, pr.Antibody.Records); err != nil {
				fmt.Fprintf(stderr, "kavach promote: writing %s: %v\n", target, err)
				return exitError
			}
			pr.OutFile = target
			all = append(all, pr)
		}
	}

	wall := time.Since(start)
	if *asJSON {
		return writeJSON(stdout, stderr, map[string]any{
			"count":      len(all),
			"antibodies": all,
			"wall_ms":    ms(wall),
		})
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH PROMOTE")
	for _, pr := range all {
		fmt.Fprintf(stdout, "%s%s\n", u.label("source", 14), pr.Source)
		if pr.Cell != "" {
			fmt.Fprintf(stdout, "%s%s\n", u.label("cell", 14), pr.Cell)
		}
		fmt.Fprintf(stdout, "%s%s\n", u.label("antibody", 14), pr.OutFile)
		fmt.Fprintf(stdout, "%s%s (tier=%s, from=%s)\n", u.label("service", 14), pr.Service, pr.Tier, pr.PromotedFrom)
		fmt.Fprintf(stdout, "%s%d -> %d records (stripped %d gateways, %d outputs; retained %d seeds, %d stubs, %d sinks)\n",
			u.label("records", 14), pr.OriginalRecords, pr.RetainedRecords, pr.StrippedGateways, pr.StrippedOutputs, pr.RetainedSeedRecords, pr.RetainedGateways, pr.RetainedOutputs)
		if len(pr.InvariantStats) > 0 {
			printInvariantStatsBlock(u, stdout, "invariants", pr.InvariantStats)
		}
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("wall", 14), u.paint(fmt.Sprintf("%.1f ms", ms(wall)), ansiYellow))
	return exitPass
}

func defaultAntibodyFilename(pr *replay.PromoteResult, idx, total int) string {
	base := filepath.Base(pr.Source)
	stem := base
	for _, ext := range []string{".kavach", ".kar"} {
		if strings.HasSuffix(strings.ToLower(stem), ext) {
			stem = stem[:len(stem)-len(ext)]
			break
		}
	}
	if total <= 1 {
		return stem + ".antibody.kavach"
	}
	if pr.Cell != "" {
		return fmt.Sprintf("%s-%d-%s.antibody.kavach", stem, idx+1, sanitizeCellName(pr.Cell))
	}
	return fmt.Sprintf("%s-%d.antibody.kavach", stem, idx+1)
}

func sanitizeCellName(cell string) string {
	var b strings.Builder
	for _, r := range cell {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "cell"
	}
	return b.String()
}
