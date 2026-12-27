package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/kavachlabs/kavach/internal/astfe"
)

const affectedUsage = `kavach affected traces edited PR diff hunks backward through the deterministic
multi-language AST graph to find affected entrypoints, edited AST branches, and
non-atomic transaction seams at $0 LLM tokens.

Usage:
  kavach affected [--dir .] [--diff BASE..HEAD] [--diff-file FILE] [--hunk file:start-end]... [--vocab-out FILE] [--json]
`

func cmdAffected(u ui, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, affectedUsage)
		return exitPass
	}

	fs := newFlags("affected", stderr)
	dir := fs.String("dir", ".", "repository directory to analyze")
	diffRange := fs.String("diff", "", "git diff range (e.g. origin/main...HEAD or HEAD~1..HEAD)")
	diffFile := fs.String("diff-file", "", "path to a unified diff file (or '-' for stdin)")
	var hunksFlag stringList
	fs.Var(&hunksFlag, "hunk", "explicit edited hunk as file:line or file:start-end (repeatable)")
	vocabOut := fs.String("vocab-out", "", "optional path to write extracted .kavach/vocab.json")
	asJSON := fs.Bool("json", false, "print machine-readable JSON")

	if _, err := parse(fs, args); err != nil {
		return exitUsage
	}

	var hunks []astfe.DiffHunk
	for _, spec := range hunksFlag {
		h, err := astfe.ParseHunkSpec(spec)
		if err != nil {
			fmt.Fprintf(stderr, "kavach affected: %v\n", err)
			return exitUsage
		}
		hunks = append(hunks, h)
	}
	if strings.TrimSpace(*diffFile) != "" {
		var raw []byte
		var err error
		if *diffFile == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(*diffFile)
		}
		if err != nil {
			fmt.Fprintf(stderr, "kavach affected: read diff: %v\n", err)
			return exitError
		}
		hunks = append(hunks, astfe.ParseUnifiedDiff(raw)...)
	}
	if strings.TrimSpace(*diffRange) != "" {
		cmd := exec.Command("git", "-C", *dir, "diff", "-U0", *diffRange)
		out, err := cmd.Output()
		if err != nil {
			fmt.Fprintf(stderr, "kavach affected: git diff %s: %v\n", *diffRange, err)
			return exitError
		}
		hunks = append(hunks, astfe.ParseUnifiedDiff(out)...)
	}

	g, err := astfe.BuildFS(os.DirFS(*dir), astfe.BuildOptions{})
	if err != nil {
		fmt.Fprintf(stderr, "kavach affected: %v\n", err)
		return exitError
	}
	if strings.TrimSpace(*vocabOut) != "" {
		if err := astfe.SaveVocabFile(*vocabOut, g.Vocab); err != nil {
			fmt.Fprintf(stderr, "kavach affected: write vocab %s: %v\n", *vocabOut, err)
			return exitError
		}
	}

	rep := astfe.ComputeAffected(g, hunks)
	if *asJSON {
		payload := map[string]any{
			"dir":                  *dir,
			"hunks":                rep.Hunks,
			"directly_edited":      rep.DirectlyEdited,
			"affected_symbols":     rep.AffectedSymbols,
			"affected_entrypoints": rep.AffectedEntrypoints,
			"edited_branches":      rep.EditedBranches,
			"fault_targets":        rep.FaultTargets,
			"stats":                g.Stats,
		}
		return writeJSON(stdout, stderr, payload)
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH BLAST RADIUS")
	fmt.Fprintf(stdout, "%s%d files · %d decls · %d EXTRACTED · %d INFERRED · %.1f ms\n",
		u.label("graph", 12), g.Stats.FilesScanned, g.Stats.DeclsCount,
		g.Stats.EdgesExtracted, g.Stats.EdgesInferred, g.Stats.DurationMS)
	fmt.Fprintf(stdout, "%s%d hunk(s) · %d affected symbol(s) · %d entrypoint(s) · %d edited branch(es)\n",
		u.label("impact", 12), len(rep.Hunks), len(rep.AffectedSymbols),
		len(rep.AffectedEntrypoints), len(rep.EditedBranches))
	for _, ep := range rep.AffectedEntrypoints {
		fmt.Fprintf(stdout, "  entrypoint  %s  (%s:%d, depth=%d)\n", ep.Source, ep.File, ep.Line, ep.Depth)
	}
	for _, br := range rep.EditedBranches {
		fmt.Fprintf(stdout, "  branch      %s:%d-%d  [%s] in %s\n", br.File, br.StartLine, br.EndLine, br.Kind, br.FuncName)
	}
	for _, ft := range rep.FaultTargets {
		fmt.Fprintf(stdout, "  seam        %s  %s:%d  %s\n", ft.SeamKind, ft.File, ft.Line, ft.Summary)
	}
	return exitPass
}
