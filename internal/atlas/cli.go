package atlas

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// CLIConfig holds parsed flags and inputs for `kavach atlas` / `kavach-atlas`.
type CLIConfig struct {
	Dir         string
	Tarball     string
	Subpath     string
	Repo        string
	SHA         string
	Branch      string
	Stars       int
	Description string
	License     string
	AsJSON      bool
	HTMLOut     string
}

// ParseCLI parses flags and positional [dir] using the same positional-mixed
// flag behavior as `kavach`.
func ParseCLI(name string, args []string, allowHTML bool, stderr io.Writer) (*CLIConfig, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)

	var cfg CLIConfig
	fs.StringVar(&cfg.Tarball, "tarball", "", "read gzipped tar archive from FILE or '-' for stdin")
	fs.StringVar(&cfg.Subpath, "subpath", "", "monorepo subdirectory to analyze")
	fs.StringVar(&cfg.Repo, "repo", "", "repository slug (owner/repo) for GitHub #L links")
	fs.StringVar(&cfg.SHA, "sha", "", "commit SHA for GitHub #L links")
	fs.StringVar(&cfg.Branch, "branch", "", "default branch name")
	fs.IntVar(&cfg.Stars, "stars", 0, "GitHub star count metadata")
	fs.StringVar(&cfg.Description, "description", "", "repository description metadata")
	fs.StringVar(&cfg.License, "license", "", "repository license SPDX metadata")
	fs.BoolVar(&cfg.AsJSON, "json", false, "print AtlasBundleV2 as JSON")
	var htmlFlag string
	if allowHTML {
		fs.StringVar(&htmlFlag, "html", "", "write interactive HTML map to FILE")
	}

	var pos []string
	cur := args
	for {
		if err := fs.Parse(cur); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		cur = fs.Args()[1:]
	}
	cfg.HTMLOut = htmlFlag

	if len(pos) > 1 {
		return nil, fmt.Errorf("expected at most one directory argument, got %d", len(pos))
	}
	if len(pos) == 1 {
		if cfg.Tarball != "" {
			return nil, fmt.Errorf("cannot specify both directory %q and --tarball", pos[0])
		}
		cfg.Dir = pos[0]
	} else if cfg.Tarball == "" {
		cfg.Dir = "."
	}

	return &cfg, nil
}

// RunAnalyze executes the atlas scan configured by cfg (streaming tarball or dir).
func RunAnalyze(ctx context.Context, cfg *CLIConfig, stdin io.Reader, version string) (*BundleV2, error) {
	opts := AnalyzeOptions{
		Repo:          cfg.Repo,
		DefaultBranch: cfg.Branch,
		HeadSHA:       cfg.SHA,
		Stars:         cfg.Stars,
		Description:   cfg.Description,
		License:       cfg.License,
		Subpath:       cfg.Subpath,
		Version:       version,
	}

	if cfg.Tarball != "" {
		var r io.Reader
		if cfg.Tarball == "-" {
			r = stdin
		} else {
			f, err := os.Open(cfg.Tarball)
			if err != nil {
				return nil, fmt.Errorf("open tarball %s: %w", cfg.Tarball, err)
			}
			defer f.Close()
			r = f
		}
		tarRes, err := ReadTarball(ctx, r, TarballOptions{})
		if err != nil {
			return nil, err
		}
		opts.Truncated = tarRes.Truncated
		return AnalyzeFS(tarRes.FS, opts)
	}

	return AnalyzeDir(cfg.Dir, opts)
}

// WriteJSON encodes v cleanly to stdout.
func WriteJSON(stdout io.Writer, v any) error {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// FormatSummary writes a concise plain-text summary of a BundleV2.
func FormatSummary(w io.Writer, b *BundleV2) {
	target := b.Repo.Name
	if b.Repo.Owner != "" {
		target = b.Repo.Owner + "/" + b.Repo.Name
	}
	if b.SelectedSubpath != "" {
		target += " (" + b.SelectedSubpath + ")"
	}
	fmt.Fprintf(w, "atlas     %s · stateful=%v · proof=%s · %.1f ms\n",
		target, b.StatefulSupported, b.ProofTier, b.ScanDurationMS)
	fmt.Fprintf(w, "files     %d scanned · %d drivers · %d services\n",
		b.Summary.FilesScanned, len(b.Summary.Drivers), len(b.Services))
	fmt.Fprintf(w, "invariants verified=%d implied=%d enforced=%d\n",
		b.Summary.InvariantsByProofState.Verified,
		b.Summary.InvariantsByProofState.Implied,
		b.Summary.InvariantsByProofState.Enforced)
	if len(b.Summary.InvariantsByCategory) > 0 {
		var cats []string
		for k, v := range b.Summary.InvariantsByCategory {
			cats = append(cats, fmt.Sprintf("%s=%d", k, v))
		}
		sort.Strings(cats)
		fmt.Fprintf(w, "categories %s\n", strings.Join(cats, " "))
	}
}
