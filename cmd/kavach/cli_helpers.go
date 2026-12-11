package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/internal/kmap"
	"github.com/kavachlabs/kavach/journal"
)

func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("kavach "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func outFlag(fs *flag.FlagSet, dst *string, desc string) {
	fs.StringVar(dst, "o", "", desc)
	fs.StringVar(dst, "out", "", desc)
}

func oneFixture(name string, pos []string, stderr io.Writer) (string, bool) {
	if len(pos) != 1 {
		fmt.Fprintf(stderr, "kavach %s: expected exactly one fixture, got %d arguments\n", name, len(pos))
		return "", false
	}
	return pos[0], true
}

func optionalDirArg(cmdName string, pos []string, flagDir string, stderr io.Writer) (string, bool) {
	if len(pos) > 1 {
		fmt.Fprintf(stderr, "kavach %s: expected at most one directory argument, got %d\n", cmdName, len(pos))
		return "", false
	}
	if len(pos) == 1 {
		return pos[0], true
	}
	return flagDir, true
}

func dispatchSubcommand(
	cmdName, usageText string,
	args []string,
	stdout, stderr io.Writer,
	handlers map[string]func([]string) int,
) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return exitUsage
	}
	sub, rest := args[0], args[1:]
	if sub == "help" || sub == "-h" || sub == "--help" {
		fmt.Fprint(stdout, usageText)
		return exitPass
	}
	if fn, ok := handlers[sub]; ok {
		return fn(rest)
	}
	fmt.Fprintf(stderr, "kavach %s: unknown subcommand %q\n\n%s", cmdName, sub, usageText)
	return exitUsage
}

func exitPassOrFail(passed bool) int {
	if passed {
		return exitPass
	}
	return exitFail
}

func writeJSON(stdout, stderr io.Writer, v any) int {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	stdout.Write(append(b, '\n'))
	return exitPass
}

func ensureParentDir(path string) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		return os.MkdirAll(dir, 0o755)
	}
	return nil
}

func writeFileEnsuringDir(path string, data []byte, perm os.FileMode) error {
	if err := ensureParentDir(path); err != nil {
		return err
	}
	return os.WriteFile(path, data, perm)
}

func writeJSONFile(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileEnsuringDir(path, append(raw, '\n'), 0o644)
}

func renderAndWriteMapHTML(dest string, m *kmap.Model) (int, error) {
	var buf bytes.Buffer
	if err := kmap.RenderHTML(&buf, m); err != nil {
		return 0, err
	}
	if err := writeFileEnsuringDir(dest, buf.Bytes(), 0o644); err != nil {
		return 0, err
	}
	return buf.Len(), nil
}

func readJournals(paths []string) ([]*journal.Journal, error) {
	journals := make([]*journal.Journal, len(paths))
	for i, p := range paths {
		j, err := journal.ReadFile(p)
		if err != nil {
			return nil, err
		}
		journals[i] = j
	}
	return journals, nil
}

func resolveConfigFile(flagVal, fixturePath, filename string, findFn func(string) string) string {
	v := strings.TrimSpace(flagVal)
	if v != "" {
		if strings.EqualFold(v, "none") || strings.EqualFold(v, "off") {
			return ""
		}
		return v
	}
	if p := findFn("."); p != "" {
		return p
	}
	if fixturePath != "" {
		if abs, err := filepath.Abs(fixturePath); err == nil {
			dir := filepath.Dir(abs)
			for i := 0; i < 3; i++ {
				if p := findFn(dir); p != "" {
					return p
				}
				if filepath.Base(dir) == kconfig.DefaultDir {
					cand := filepath.Join(dir, filename)
					if st, err := os.Stat(cand); err == nil && !st.IsDir() {
						return cand
					}
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
		}
	}
	return ""
}

func resolveInvariantsPath(flagVal, fixturePath string) string {
	return resolveConfigFile(flagVal, fixturePath, "invariants.yaml", kconfig.FindInvariantsFile)
}

func resolveKnownFindingsPath(flagVal, fixturePath string) string {
	return resolveConfigFile(flagVal, fixturePath, "known-findings.yaml", kconfig.FindKnownFindingsFile)
}

func isFailureMarker(kind string) bool {
	switch kind {
	case journal.MarkerPanic, journal.MarkerError, journal.MarkerInvariant, journal.MarkerCrash:
		return true
	}
	return false
}

func nonNilSlice[T any](in []T) []T {
	if in == nil {
		return []T{}
	}
	return in
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

type optionalUint64 struct {
	set bool
	val uint64
}

func (o *optionalUint64) String() string {
	if !o.set {
		return ""
	}
	return strconv.FormatUint(o.val, 10)
}

func (o *optionalUint64) Set(s string) error {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return err
	}
	o.set, o.val = true, v
	return nil
}

func splitCommaFlags(vals []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			p := strings.TrimSpace(part)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}
