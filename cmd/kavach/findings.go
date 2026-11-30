package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
)

const findingsUsage = `kavach findings manages acknowledged findings in .kavach/known-findings.yaml.

Usage:
  kavach findings list   [--file .kavach/known-findings.yaml] [--json]
  kavach findings accept <signature> [--reason TEXT] [--fixture PATH] [--service NAME] [--file .kavach/known-findings.yaml] [--json]
`

func cmdFindings(u ui, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, findingsUsage)
		return exitUsage
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "list":
		return cmdFindingsList(u, args, stdout, stderr)
	case "accept":
		return cmdFindingsAccept(u, args, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, findingsUsage)
		return exitPass
	}
	fmt.Fprintf(stderr, "kavach findings: unknown subcommand %q\n\n%s", sub, findingsUsage)
	return exitUsage
}

func cmdFindingsList(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("findings list", stderr)
	file := fs.String("file", kconfig.DefaultKnownFindingsFile, "path to known-findings.yaml")
	asJSON := fs.Bool("json", false, "print known findings as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "kavach findings list: unexpected positional arguments %v\n", pos)
		return exitUsage
	}

	kf, err := loadOrEmptyKnownFindings(*file)
	if err != nil {
		fmt.Fprintf(stderr, "kavach findings list: %v\n", err)
		return exitError
	}
	if *asJSON {
		return writeJSON(stdout, stderr, map[string]any{
			"file":     *file,
			"service":  kf.Service,
			"findings": orEmptyFindings(kf.Findings),
		})
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH KNOWN FINDINGS")
	fmt.Fprintf(stdout, "%s%s (%d finding(s))\n", u.label("file", 10), *file, len(kf.Findings))
	if len(kf.Findings) == 0 {
		fmt.Fprintln(stdout, "  none")
		return exitPass
	}
	fmt.Fprintln(stdout)
	for i, f := range kf.Findings {
		fmt.Fprintf(stdout, "  %2d. %s\n", i+1, u.paint(f.Signature, ansiBold))
		if f.Fixture != "" {
			fmt.Fprintf(stdout, "      fixture:  %s\n", f.Fixture)
		}
		if f.Reason != "" {
			fmt.Fprintf(stdout, "      reason:   %s\n", f.Reason)
		}
		if f.AddedAt != "" {
			fmt.Fprintf(stdout, "      added_at: %s\n", f.AddedAt)
		}
	}
	return exitPass
}

func cmdFindingsAccept(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("findings accept", stderr)
	file := fs.String("file", kconfig.DefaultKnownFindingsFile, "path to known-findings.yaml")
	reason := fs.String("reason", "", "explanation or tracking issue for acknowledging this finding")
	fixture := fs.String("fixture", "", "optional fixture scope for this known finding")
	service := fs.String("service", "", "optional service name metadata")
	asJSON := fs.Bool("json", false, "print updated known finding as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) != 1 {
		fmt.Fprintln(stderr, "kavach findings accept: expected exactly one <signature> argument")
		return exitUsage
	}
	sig := strings.TrimSpace(pos[0])
	if sig == "" {
		fmt.Fprintln(stderr, "kavach findings accept: signature must not be empty")
		return exitUsage
	}

	kf, err := loadOrEmptyKnownFindings(*file)
	if err != nil {
		fmt.Fprintf(stderr, "kavach findings accept: %v\n", err)
		return exitError
	}
	if *service != "" {
		kf.Service = *service
	}

	now := time.Now().UTC().Format(time.RFC3339)
	entry := kconfig.KnownFinding{
		Signature: sig,
		Reason:    *reason,
		AddedAt:   now,
		Fixture:   *fixture,
	}
	updated := false
	for i, existing := range kf.Findings {
		if existing.Signature == sig && existing.Fixture == *fixture {
			if *reason != "" {
				kf.Findings[i].Reason = *reason
			}
			kf.Findings[i].AddedAt = now
			entry = kf.Findings[i]
			updated = true
			break
		}
	}
	if !updated {
		kf.Findings = append(kf.Findings, entry)
	}
	if err := kconfig.WriteKnownFindings(*file, kf); err != nil {
		fmt.Fprintf(stderr, "kavach findings accept: %v\n", err)
		return exitError
	}

	if *asJSON {
		return writeJSON(stdout, stderr, map[string]any{
			"file":    *file,
			"updated": updated,
			"finding": entry,
			"total":   len(kf.Findings),
		})
	}
	u.printBanner(stdout)
	u.header(stdout, "KAVACH KNOWN FINDINGS")
	action := "accepted"
	if updated {
		action = "updated"
	}
	fmt.Fprintf(stdout, "%s%s in %s (%d total)\n", u.label("status", 10), u.paint(action, ansiGreen), *file, len(kf.Findings))
	fmt.Fprintf(stdout, "%s%s\n", u.label("signature", 10), entry.Signature)
	if entry.Reason != "" {
		fmt.Fprintf(stdout, "%s%s\n", u.label("reason", 10), entry.Reason)
	}
	return exitPass
}

func loadOrEmptyKnownFindings(path string) (*kconfig.KnownFindingsFile, error) {
	kf, err := kconfig.LoadKnownFindings(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &kconfig.KnownFindingsFile{Findings: []kconfig.KnownFinding{}}, nil
		}
		return nil, err
	}
	return kf, nil
}

func orEmptyFindings(in []kconfig.KnownFinding) []kconfig.KnownFinding {
	if in == nil {
		return []kconfig.KnownFinding{}
	}
	return in
}
