package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/kavachlabs/kavach/internal/atlas"
	kmapcore "github.com/kavachlabs/kavach/internal/kmap/core"
)

const atlasUsage = `kavach atlas extracts a Visual Invariant Atlas (AtlasBundleV2) and optional interactive HTML map.

Usage:
  kavach atlas [dir] [--tarball -|FILE] [--subpath REL] [--repo owner/repo] [--sha COMMIT] [--branch NAME] [--stars N] [--description TEXT] [--license SPDX] [--json] [--html FILE]
`

func cmdAtlas(u ui, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(stdout, atlasUsage)
		return exitPass
	}

	cfg, err := atlas.ParseCLI("kavach atlas", args, true, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitPass
		}
		fmt.Fprintf(stderr, "kavach atlas: %v\n", err)
		return exitUsage
	}

	bundle, err := atlas.RunAnalyze(context.Background(), cfg, stdin, version)
	if err != nil {
		fmt.Fprintf(stderr, "kavach atlas: %v\n", err)
		return exitError
	}

	if cfg.HTMLOut != "" {
		coreModel, _ := bundle.MapModel.(*kmapcore.Model)
		if coreModel == nil {
			fmt.Fprintln(stderr, "kavach atlas: missing map model for HTML output")
			return exitError
		}
		if _, err := renderAndWriteMapHTML(cfg.HTMLOut, coreModel); err != nil {
			fmt.Fprintf(stderr, "kavach atlas: %v\n", err)
			return exitError
		}
	}

	if cfg.AsJSON {
		if err := atlas.WriteJSON(stdout, bundle); err != nil {
			fmt.Fprintf(stderr, "kavach atlas: encode json: %v\n", err)
			return exitError
		}
		return exitPass
	}

	u.printBanner(stdout)
	u.header(stdout, "KAVACH ATLAS")
	atlas.FormatSummary(stdout, bundle)
	if cfg.HTMLOut != "" {
		fmt.Fprintf(stdout, "%s%s\n", u.label("html", 10), cfg.HTMLOut)
	}
	return exitPass
}
