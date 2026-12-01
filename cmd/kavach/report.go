package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/kavachlabs/kavach/internal/kreport"
)

func cmdReport(u ui, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlags("report", stderr)
	format := fs.String("format", kreport.FormatMarkdown, "output format: md|pr|issue|json")
	kind := fs.String("kind", kreport.KindAuto, "input JSON kind: auto|explore|diff|compose|rules_check")
	bin := fs.String("bin", "", "override host command in generated replay commands")
	var outPath string
	fs.StringVar(&outPath, "o", "", "write rendered report to FILE instead of stdout")
	fs.StringVar(&outPath, "out", "", "write rendered report to FILE instead of stdout")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) != 1 {
		fmt.Fprintln(stderr, "kavach report: expected exactly one JSON file argument (or '-' for stdin)")
		return exitUsage
	}

	var raw []byte
	if pos[0] == "-" {
		raw, err = io.ReadAll(stdin)
	} else {
		raw, err = os.ReadFile(pos[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "kavach report: %v\n", err)
		return exitError
	}

	rendered, err := kreport.Render(raw, kreport.RenderOptions{
		Format: *format,
		Kind:   *kind,
		Bin:    *bin,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach report: %v\n", err)
		return exitError
	}

	if outPath != "" {
		if dir := filepath.Dir(outPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				fmt.Fprintf(stderr, "kavach report: %v\n", err)
				return exitError
			}
		}
		if err := os.WriteFile(outPath, []byte(rendered), 0o644); err != nil {
			fmt.Fprintf(stderr, "kavach report: %v\n", err)
			return exitError
		}
		return exitPass
	}
	_, _ = io.WriteString(stdout, rendered)
	return exitPass
}
