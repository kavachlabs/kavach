// Command kavach-atlas runs Kavach's static AST + schema + kmap invariant
// analyzer as a slim standalone binary with zero os/exec, replay, or compose
// dependencies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/kavachlabs/kavach/internal/atlas"
)

const (
	exitPass  = 0
	exitUsage = 2
	exitError = 3
)

const usage = `kavach-atlas extracts a Visual Invariant Atlas (AtlasBundleV2) without executing repository code.

Usage:
  kavach-atlas [dir] [--tarball -|FILE] [--subpath REL] [--repo owner/repo] [--sha COMMIT] [--branch NAME] [--stars N] [--description TEXT] [--license SPDX] [--json]
`

var version = atlas.AnalyzerVersion

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, usage)
		return exitPass
	}
	if len(args) > 0 && (args[0] == "version" || args[0] == "--version" || args[0] == "-v") {
		fmt.Fprintf(stdout, "kavach-atlas %s (schema %s)\n", version, atlas.SchemaVersion)
		return exitPass
	}

	cfg, err := atlas.ParseCLI("kavach-atlas", args, false, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitPass
		}
		fmt.Fprintf(stderr, "kavach-atlas: %v\n", err)
		return exitUsage
	}

	bundle, err := atlas.RunAnalyze(context.Background(), cfg, stdin, version)
	if err != nil {
		fmt.Fprintf(stderr, "kavach-atlas: %v\n", err)
		return exitError
	}

	if cfg.AsJSON {
		if err := atlas.WriteJSON(stdout, bundle); err != nil {
			fmt.Fprintf(stderr, "kavach-atlas: encode json: %v\n", err)
			return exitError
		}
		return exitPass
	}

	atlas.FormatSummary(stdout, bundle)
	return exitPass
}
