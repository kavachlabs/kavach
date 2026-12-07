// Command kavach inspects, replays and compares Kavach fixtures.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

const (
	exitPass  = 0 // replay ok or fixed
	exitFail  = 1 // replay ran but did not pass
	exitUsage = 2
	exitError = 3 // the fixture or binary could not be used
)

const usage = `kavach inspects, replays and compares Kavach fixtures.

Usage:
  kavach [--no-banner] <command> ...

  kavach init        [--dir .] [--service NAME] [--mode driver|scoped] [--force] [--json]
  kavach doctor      [--dir .] [--json]
  kavach dev         --cmd "<command>" [--out .kavach/capsules/] [--service NAME] [--pii standard|off] [--ring-path PATH] [--json]
  kavach proxy       [--service NAME] [--pg-listen ADDR] [--pg-uds PATH] [--pg-target TARGET] [--redis-listen ADDR] [--redis-uds PATH] [--redis-target TARGET] [--http-listen ADDR] [--http-target URL] [--ring-path PATH] [--out FILE_OR_DIR] [--fault-pg-sqlstate CODE] [--fault-redis CODE] [--fault-drop] [--json]
  kavach skills      [--agent claude|cursor|codex|antigravity|all] [--dry-run] [--json]
  kavach install-mcp [--target .mcp.json|claude|cursor] [--dry-run] [--json]
  kavach list        [dir] [--json]
  kavach inspect     <fixture> [--json] [--full]
  kavach replay      <fixture> --bin <host-command> [--invariants FILE] [--until <seq>] [--probe <input>]... [--hold] [--rebase-timestamps] [--repeat N] [--json]
  kavach diff        <fixture>... --old <host-command> --new <host-command> [--invariants FILE] [--variants N] [--regressions N] [--without kind,...] [--strict-effect-order] [--rebase-timestamps] [--repeat N] [--keep DIR] [--json]
  kavach explore     <capsule>... --bin <host-command> [--invariants FILE] [--budget N] [--seed S] [--without kind,...] [--rebase-timestamps] [--known-findings FILE] [--out DIR] [--no-shrink] [--shrink-fields] [--climb] [--climb-budget N] [--target novelty|margin|amplification] [--pool heap|fifo] [--max-amplification X] [--cover go|node|auto] [--causality] [--md FILE] [--json]
  kavach shrink      <fixture> --bin <host-command> [--invariants FILE] [-o out.kavach] [--shrink-fields] [--causality] [--causality-points N] [--causality-branches N] [--causality-seed S] [--overlay-out FILE] [--json]
  kavach promote     <capsule-or-kar>... [-o OUT] [--invariants FILE] [--json]
  kavach rules       scan|check ...
  kavach findings    accept|list ...
  kavach report      <file> [--format md|pr|issue|json] [-o FILE]
  kavach compose     init|run|explore ...
  kavach contract    init|show|approve|check ...
  kavach map         [map.json] [fixture.kavach]... [--auto] [--open] [--dir DIR] [--bin H] [--new H] [--diff D.json]... [--overlay O.json]... [--source [GROUP=]DIR]... [--patch P.diff]... [--watch DIR]... [--listen ADDR] [--interval D] [-o out.html] [--json] [--max-data N]
  kavach atlas       [dir] [--tarball -|FILE] [--subpath REL] [--repo owner/repo] [--sha COMMIT] [--json] [--html FILE]
  kavach mcp
  kavach version

list finds fixtures (*.kavach) under dir (default: the current directory).
replay re-runs a fixture; --until N stops after the last step with input seq <= N,
--probe sends synthetic inputs to the held host at that point to inspect live
state, and --hold reads further probe inputs line-by-line from stdin until EOF.
contract checks a build against a behaviour contract when adding a feature;
kavach contract help says more. map renders one self-contained interactive HTML
file (or --json model) showing the call, data and invariant flow across a
map.json spec, recorded fixtures, optional --bin/--new replay runs, --diff
reports and --overlay stage lanes; --watch DIR serves a live auto-refreshing
map over HTTP/SSE (--listen, default 127.0.0.1:8090; --interval, default 500ms).
mcp serves kavach_list_incidents, kavach_replay, kavach_time_travel,
kavach_diff, kavach_contract_show, kavach_contract_check, kavach_map,
kavach_explore, kavach_shrink, kavach_rules_check, atlas_list_invariants,
atlas_trace_invariant and atlas_export_contract to an AI agent as a Model
Context Protocol server on stdin/stdout.

A host command starts a service that runs its own handler under the host
protocol (SPEC.md section 9), in any language: ./ledger, "python -m ledger",
"node dist/main.js". It is split into words like a shell would, and
kavach-host is appended. --bin defaults to $KAVACH_BIN.

diff accepts a fix only if the new binary replays the fixture as fixed and also
passes at least N (default 10) variants of the incident: the failing input with
fields changed, moved earlier, earlier inputs dropped or redelivered, the clock
shifted. A variant counts only if the old build fails on it exactly as it did
in production. Variants the new binary fails are saved for kavach replay.
It also checks up to N (default 48) regression variants: the same mutations
applied to earlier inputs that resemble the failing one, on which the old
build did not fail. The new binary must replay them as the old one did, or the
verdict is regressed(K)@N. --regressions 0 skips them.

On a terminal, output is colored and starts with a banner; --no-banner or
KAVACH_NO_BANNER=1 drops the banner, NO_COLOR=1 drops all styling. Piped output
and --json are never styled.

Exit status: 0 when the replay is ok or fixed (for diff: the verdict is fixed),
1 when it is not, 2 for usage errors, 3 when a fixture or binary is unusable.
`

// version is the CLI release version, overridable via -ldflags "-X main.version=...".
var version = kavach.Version

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	noBanner := false
	rest := args[:0:0]
	for _, a := range args {
		if a == "--no-banner" || a == "-no-banner" {
			noBanner = true
			continue
		}
		rest = append(rest, a)
	}
	args = rest
	u := newUI(stdout, noBanner)
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "init":
		return cmdInit(u, args, stdout, stderr)
	case "doctor":
		return cmdDoctor(u, args, stdout, stderr)
	case "dev":
		return cmdDev(u, args, stdout, stderr)
	case "proxy":
		return cmdProxy(u, args, stdout, stderr)
	case "skills":
		return cmdSkills(u, args, stdout, stderr)
	case "install-mcp":
		return cmdInstallMCP(u, args, stdout, stderr)
	case "inspect":
		return cmdInspect(u, args, stdout, stderr)
	case "replay":
		return cmdReplay(u, args, os.Stdin, stdout, stderr)
	case "diff":
		return cmdDiff(u, args, stdout, stderr)
	case "explore":
		return cmdExplore(u, args, stdout, stderr)
	case "shrink":
		return cmdShrink(u, args, stdout, stderr)
	case "promote":
		return cmdPromote(u, args, stdout, stderr)
	case "rules":
		return cmdRules(u, args, stdout, stderr)
	case "findings":
		return cmdFindings(u, args, stdout, stderr)
	case "report":
		return cmdReport(u, args, os.Stdin, stdout, stderr)
	case "compose":
		return cmdCompose(u, args, stdout, stderr)
	case "list":
		return cmdList(u, args, stdout, stderr)
	case "contract":
		return cmdContract(u, args, os.Stdin, stdout, stderr)
	case "map":
		return cmdMap(u, args, stdout, stderr)
	case "atlas":
		return cmdAtlas(u, args, os.Stdin, stdout, stderr)
	case "mcp":
		return cmdMCP(args, os.Stdin, stdout, stderr)
	case "version", "--version", "-version", "-v":
		u.printBanner(stdout)
		fmt.Fprintf(stdout, "kavach %s (journal format %d.%d)\n", version, journal.Major, journal.Minor)
		return exitPass
	case "help", "-h", "--help":
		u.printBanner(stdout)
		fmt.Fprint(stdout, usage)
		return exitPass
	}
	fmt.Fprintf(stderr, "kavach: unknown command %q\n\n%s", cmd, usage)
	return exitUsage
}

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

func oneFixture(name string, pos []string, stderr io.Writer) (string, bool) {
	if len(pos) != 1 {
		fmt.Fprintf(stderr, "kavach %s: expected exactly one fixture, got %d arguments\n", name, len(pos))
		return "", false
	}
	return pos[0], true
}

func cmdInspect(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("inspect", stderr)
	asJSON := fs.Bool("json", false, "print the decoded journal as JSON")
	full := fs.Bool("full", false, "do not truncate data")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	path, ok := oneFixture("inspect", pos, stderr)
	if !ok {
		return exitUsage
	}
	j, err := journal.ReadFile(path)
	if err != nil {
		fmt.Fprintf(stderr, "kavach inspect: %v\n", err)
		return exitError
	}
	if *asJSON {
		return writeJSON(stdout, stderr, map[string]any{
			"major": j.Header.Major, "minor": j.Header.Minor, "meta": j.Header.Meta,
			"records": j.Records, "truncated": j.Truncated,
		})
	}

	m := j.Header.Meta
	u.printBanner(stdout)
	u.header(stdout, "KAVACH INSPECT")
	fmt.Fprintf(stdout, "%s  %s\n", u.paint(path, ansiBold), u.paint(fmt.Sprintf("format %d.%d", j.Header.Major, j.Header.Minor), ansiDim))
	fmt.Fprintf(stdout, "%s %s · start %s · %d records\n", u.paint("service", ansiBold), m.Service, m.Start, len(j.Records))
	if m.Handler != "" || m.Producer != "" || m.RecordedAt != "" {
		fmt.Fprintln(stdout, u.paint(fmt.Sprintf("handler %s · producer %s · recorded %s", orDash(m.Handler), orDash(m.Producer), orDash(m.RecordedAt)), ansiDim))
	}
	if v := m.Variant; v != nil {
		fmt.Fprintln(stdout, u.paint(fmt.Sprintf("variant %d: %s · expected failure at seq %d: %s", v.ID, v.Mutation, v.Incident, v.Failure), ansiYellow))
	}
	if j.Truncated {
		fmt.Fprintln(stdout, u.paint(fmt.Sprintf("warning: file ends inside a block; ignored %d bytes, showing complete blocks only", j.IgnoredBytes), ansiYellow))
	}
	fmt.Fprintln(stdout)
	limit := 96
	if *full {
		limit = -1
	}
	for _, r := range j.Records {
		ty := fmt.Sprintf("%-8s", r.Type)
		desc := describeRecord(r, limit)
		if r.Type == journal.TypeMarker {
			desc = u.paint(desc, markerColor(r.Kind))
		}
		fmt.Fprintf(stdout, "%s  %s  %s\n", u.paint(fmt.Sprintf("%6d", r.Seq), ansiDim), u.paint(ty, ansiBold, typeColor[r.Type.String()]), desc)
	}
	return exitPass
}

func describeRecord(r journal.Record, limit int) string {
	switch r.Type {
	case journal.TypeInput:
		return fmt.Sprintf("%s @ %s  %s", r.Source, orDash(r.Position), showData(r.Data, limit))
	case journal.TypeClock:
		return time.Unix(0, r.UnixNanos).UTC().Format(time.RFC3339Nano)
	case journal.TypeRand:
		return fmt.Sprintf("%d bytes  %x", len(r.Data), r.Data)
	case journal.TypeOutput:
		s := fmt.Sprintf("%s  %s", r.Sink, showData(r.Data, limit))
		if r.Scope == journal.ScopeLocal {
			s += "  (local)"
		}
		return s
	case journal.TypeGateway:
		s := fmt.Sprintf("%s  %s -> ", r.Gateway, showData(r.Request, limit))
		if r.Error != "" {
			s += "error " + r.Error
		} else {
			s += showData(r.Response, limit)
		}
		if r.Scope == journal.ScopeLocal {
			s += "  (local)"
		}
		return s
	case journal.TypeConfig:
		if !r.Present {
			return fmt.Sprintf("%s  (not set)  from %s", r.Key, orDash(r.Source))
		}
		return fmt.Sprintf("%s = %s  from %s", r.Key, showData(r.Value, limit), orDash(r.Source))
	case journal.TypeEnvironment:
		return describeFacts(r.Facts, limit)
	case journal.TypeMarker:
		s := fmt.Sprintf("%s  %s", r.Kind, r.Message)
		if len(r.Data) > 0 && limit < 0 {
			s += "\n" + indent(string(r.Data))
		} else if len(r.Data) > 0 {
			s += fmt.Sprintf("  (+%d bytes detail, --full to show)", len(r.Data))
		}
		return s
	case journal.TypeSnapshot:
		return fmt.Sprintf("%d bytes  %s", len(r.Data), showData(r.Data, limit))
	}
	return fmt.Sprintf("%d bytes", len(r.Data))
}

func describeFacts(facts []journal.Fact, limit int) string {
	s := fmt.Sprintf("%d facts", len(facts))
	if limit >= 0 {
		return s + "  (--full to show)"
	}
	for _, f := range facts {
		var v string
		switch f.Form {
		case journal.FactSHA256:
			v = fmt.Sprintf("sha256:%x", f.Value)
		case journal.FactUnset:
			v = "(unset)"
		default:
			v = showData(f.Value, -1)
		}
		s += "\n" + indent(f.Key+" = "+v)
	}
	return s
}

func showData(b []byte, limit int) string {
	if len(b) == 0 {
		return "(empty)"
	}
	trunc := limit >= 0 && len(b) > limit
	if trunc {
		b = b[:limit]
	}
	var s string
	if utf8.Valid(b) && !bytes.ContainsAny(b, "\x00") {
		s = string(b)
	} else {
		s = fmt.Sprintf("%x", b)
	}
	if trunc {
		s += "…"
	}
	return s
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "          " + l
	}
	return strings.Join(lines, "\n")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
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

func replayWith(bin, fixture string) (*replay.Result, time.Duration, error) {
	return replayWithOpts(bin, fixture, replay.Options{})
}

func replayWithOpts(bin, fixture string, opts replay.Options) (*replay.Result, time.Duration, error) {
	if bin == "" {
		return nil, 0, errors.New("no host command: pass --bin or set KAVACH_BIN")
	}
	j, err := journal.ReadFile(fixture)
	if err != nil {
		return nil, 0, err
	}
	start := time.Now()
	res, err := replay.RunHostWith(j, bin, opts)
	return res, time.Since(start), err
}

func resolveInvariantsPath(flagVal, fixturePath string) string {
	v := strings.TrimSpace(flagVal)
	if v != "" {
		if strings.EqualFold(v, "none") || strings.EqualFold(v, "off") {
			return ""
		}
		return v
	}
	if p := kconfig.FindInvariantsFile("."); p != "" {
		return p
	}
	if fixturePath != "" {
		abs, err := filepath.Abs(fixturePath)
		if err == nil {
			// Check parent dirs up to 2 levels (e.g. <repo>/.kavach/capsules/foo.kavach -> <repo>/.kavach/invariants.yaml).
			dir := filepath.Dir(abs)
			for i := 0; i < 3; i++ {
				if p := kconfig.FindInvariantsFile(dir); p != "" {
					return p
				}
				if filepath.Base(dir) == kconfig.DefaultDir {
					cand := filepath.Join(dir, "invariants.yaml")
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

func cmdReplay(u ui, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlags("replay", stderr)
	bin := fs.String("bin", os.Getenv("KAVACH_BIN"), "host command, e.g. ./ledger or \"python -m ledger\" (kavach-host is appended)")
	invariantsPath := fs.String("invariants", "", "path to declarative .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	var until optionalUint64
	fs.Var(&until, "until", "stop replay after the last step with input seq <= N")
	var probes stringList
	fs.Var(&probes, "probe", "send a synthetic probe input to the held host after replay (may be repeated)")
	hold := fs.Bool("hold", false, "hold the host open after replay and read probe inputs line-by-line from stdin until EOF")
	rebaseTimestamps := fs.Bool("rebase-timestamps", false, "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying the fixture")
	repeat := fs.Int("repeat", 1, "replay N times against fresh hosts to detect non-deterministic intra-step effect ordering")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	path, ok := oneFixture("replay", pos, stderr)
	if !ok {
		return exitUsage
	}
	if *repeat < 1 {
		fmt.Fprintln(stderr, "kavach replay: --repeat must be >= 1")
		return exitUsage
	}
	var opts replay.Options
	opts.InvariantsPath = resolveInvariantsPath(*invariantsPath, path)
	opts.RebaseTimestamps = *rebaseTimestamps
	opts.Repeat = *repeat
	if until.set {
		uval := until.val
		opts.Until = &uval
	}
	for _, p := range probes {
		opts.Probes = append(opts.Probes, kavach.Input{Source: "probe", Data: []byte(p)})
	}
	if *hold {
		opts.OnHold = func(probe func(kavach.Input) (replay.ProbeResult, error)) error {
			sc := bufio.NewScanner(stdin)
			sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for sc.Scan() {
				line := sc.Text()
				if strings.TrimSpace(line) == "" {
					continue
				}
				pr, err := probe(kavach.Input{Source: "probe", Data: []byte(line)})
				if err != nil {
					return err
				}
				if pr.Crash != "" || pr.Timeout != "" {
					break
				}
			}
			return sc.Err()
		}
	}
	res, wall, err := replayWithOpts(*bin, path, opts)
	if err != nil {
		fmt.Fprintf(stderr, "kavach replay: %v\n", err)
		return exitError
	}
	if *asJSON {
		out := map[string]any{
			"fixture": path, "verdict": res.String(), "wall_ms": ms(wall), "result": res,
		}
		if len(res.Warnings) > 0 {
			out["warnings"] = res.Warnings
		}
		if res.EffectOrderVolatile {
			out["effect_order_volatile"] = true
		}
		if writeJSON(stdout, stderr, out) != exitPass {
			return exitError
		}
	} else {
		u.printBanner(stdout)
		u.header(stdout, "KAVACH DETERMINISTIC REPLAY")
		fmt.Fprintf(stdout, "%s%s\n", u.label("fixture", 10), path)
		fmt.Fprintf(stdout, "%s%s · start %s · %d records · %d steps replayed\n", u.label("service", 10), res.Service, res.Start, res.Records, len(res.Steps))
		if res.Until != nil {
			if len(res.Steps) > 0 {
				last := res.Steps[len(res.Steps)-1].Seq
				fmt.Fprintf(stdout, "%sseq %d (stopped at step seq %d)\n", u.label("until", 10), *res.Until, last)
			} else {
				fmt.Fprintf(stdout, "%sseq %d (no steps <= %d)\n", u.label("until", 10), *res.Until, *res.Until)
			}
		}
		if res.Variant != "" {
			fmt.Fprintf(stdout, "%s%s\n", u.label("variant", 10), u.paint(res.Variant, ansiYellow))
		} else if f := res.Recorded; f != nil {
			fmt.Fprintf(stdout, "%s%s\n", u.label("recorded", 10), u.paint(fmt.Sprintf("%s at seq %d: %s", f.Kind, f.Seq, f.Message), markerColor(f.Kind)))
		} else {
			fmt.Fprintf(stdout, "%s%s\n", u.label("recorded", 10), "no failure")
		}
		fmt.Fprintf(stdout, "%s%s\n", u.label("result", 10), u.verdict(res.Status, res.String()))
		if res.Detail != "" {
			fmt.Fprintf(stdout, "          %s\n", u.paint(res.Detail, verdictColor(res.Status)))
		}
		if res.EffectOrderVolatile {
			fmt.Fprintf(stdout, "%s%s\n", u.label("effects", 10), u.paint("non-deterministic intra-step effect ordering observed across repeated runs (--repeat)", ansiBold, ansiYellow))
		}
		if n := synthesized(res); n > 0 {
			fmt.Fprintf(stdout, "%s%d reads past the recorded failure were synthesized from no record\n", u.label("note", 10), n)
		}
		printProbes(u, stdout, res)
		printEnvironment(u, stdout, res)
		if len(res.Warnings) > 0 {
			printWarningsBlock(u, stdout, 10, res.Warnings, false)
		}
		if len(res.InvariantStats) > 0 {
			printInvariantStatsBlock(u, stdout, "invariants", res.InvariantStats)
		}
		fmt.Fprintf(stdout, "%s%s\n", u.label("wall", 10), u.paint(fmt.Sprintf("%.1f ms (including process start)", ms(wall)), ansiYellow))
		if u.color && res.Status == replay.StatusStillFailing {
			fmt.Fprintf(stdout, "\n%s\n", u.paint(fmt.Sprintf("next: fix the handler, build it, then run kavach diff %s --old %s --new <new-binary>", path, *bin), ansiDim))
		}
	}
	if res.Passed() {
		return exitPass
	}
	return exitFail
}

func printProbes(u ui, stdout io.Writer, res *replay.Result) {
	for i, p := range res.Probes {
		label := fmt.Sprintf("probe %d", i+1)
		status := u.paint("ok", ansiBold, ansiGreen)
		if p.Outcome() != "ok" {
			status = u.paint(p.FailureDetail(), ansiBold, ansiRed)
		}
		fmt.Fprintf(stdout, "%s%s -> %s\n", u.label(label, 10), showData(p.Input, 80), status)
		for _, o := range p.Outputs {
			fmt.Fprintf(stdout, "          %s  %s\n", u.paint(o.Sink, ansiBold), showData(o.Data, 160))
		}
	}
}

// printEnvironment shows how the replay's environment differs from production's
// and when production's environment changed (SPEC.md §6.2).
func printEnvironment(u ui, stdout io.Writer, res *replay.Result) {
	const shown = 10
	if n := len(res.Drift); n > 0 {
		fmt.Fprintf(stdout, "%s%d facts differ from the recorded environment\n", u.label("drift", 10), n)
		for i, d := range res.Drift {
			if i == shown {
				fmt.Fprintf(stdout, "          %s\n", u.paint(fmt.Sprintf("... and %d more (--json lists them all)", n-shown), ansiDim))
				break
			}
			fmt.Fprintf(stdout, "          %s  recorded %s  replay %s\n", d.Key, showData([]byte(d.Recorded), 60), showData([]byte(d.Replay), 60))
		}
	}
	for _, c := range res.EnvChanges {
		for _, f := range c.Facts {
			fmt.Fprintf(stdout, "%s%s = %s\n", u.label(fmt.Sprintf("after %d", c.After), 10), f.Key, showData([]byte(f.Value), 60))
		}
	}
}

func synthesized(res *replay.Result) int {
	n := 0
	for _, s := range res.Steps {
		n += s.Synthesized
	}
	return n
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func cmdDiff(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("diff", stderr)
	oldBin := fs.String("old", "", "host command for the code that failed")
	newBin := fs.String("new", "", "host command for the candidate fix")
	invariantsPath := fs.String("invariants", "", "path to declarative .kavach/invariants.yaml (auto-detected if present; \"none\" disables)")
	minVariants := fs.Int("variants", replay.DefaultMinVariants, "variants of the incident the fix must also pass; 0 checks only the recorded journal")
	regressions := fs.Int("regressions", replay.DefaultRegressions, "regression variants of earlier, similar inputs the fix must leave unchanged; 0 skips them")
	var withoutFlags stringList
	fs.Var(&withoutFlags, "without", "comma-separated mutation kinds to omit (gateway_fault,batch_commit_advance,clock,field,pair,move,drop,duplicate)")
	strictEffectOrder := fs.Bool("strict-effect-order", false, "fail with reordered_effects@N whenever --new swaps two mutating effects relative to --old")
	rebaseTimestamps := fs.Bool("rebase-timestamps", false, "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying the fixture")
	repeat := fs.Int("repeat", 1, "replay the recorded fixture N times per build to detect non-deterministic intra-step effect ordering")
	keep := fs.String("keep", "", "directory to save failing variants in (default: a new temporary directory)")
	asJSON := fs.Bool("json", false, "print the verification as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) == 0 {
		fmt.Fprintln(stderr, "kavach diff: expected at least one fixture, got 0 arguments")
		return exitUsage
	}
	if *oldBin == "" || *newBin == "" {
		fmt.Fprintln(stderr, "kavach diff: both --old and --new are required")
		return exitUsage
	}
	if *minVariants < 0 {
		fmt.Fprintln(stderr, "kavach diff: --variants must not be negative")
		return exitUsage
	}
	if *regressions < 0 {
		fmt.Fprintln(stderr, "kavach diff: --regressions must not be negative")
		return exitUsage
	}
	if *repeat < 1 {
		fmt.Fprintln(stderr, "kavach diff: --repeat must be >= 1")
		return exitUsage
	}

	excludeKinds := splitCommaFlags(withoutFlags)
	extra := diffRunOptions{
		StrictEffectOrder: *strictEffectOrder,
		RebaseTimestamps:  *rebaseTimestamps,
		Repeat:            *repeat,
	}

	if len(pos) > 1 {
		return cmdDiffMulti(u, pos, *oldBin, *newBin, *invariantsPath, *minVariants, *regressions, excludeKinds, extra, *keep, *asJSON, stdout, stderr)
	}

	path := pos[0]
	invPath := resolveInvariantsPath(*invariantsPath, path)
	o, err := verifyFixWithFullOptions(path, *oldBin, *newBin, invPath, *minVariants, *regressions, excludeKinds, extra, *keep)
	if err != nil {
		fmt.Fprintf(stderr, "kavach diff: %v\n", err)
		return exitError
	}
	v, saved, d, wall := o.v, o.saved, o.divergence, o.wall

	if *asJSON {
		if writeJSON(stdout, stderr, o.report()) != exitPass {
			return exitError
		}
	} else {
		printDiffOutcome(u, stdout, path, *oldBin, *newBin, *regressions, o, v, saved, d, wall)
	}
	if v.Passed() {
		return exitPass
	}
	return exitFail
}

type diffRunOptions struct {
	StrictEffectOrder bool
	RebaseTimestamps  bool
	Repeat            int
}

func cmdDiffMulti(u ui, paths []string, oldBin, newBin, invariantsFlag string, minVariants, regressions int, excludeKinds []string, extra diffRunOptions, keep string, asJSON bool, stdout, stderr io.Writer) int {
	var reports []map[string]any
	allPassed := true
	overallCode := exitPass
	for i, path := range paths {
		invPath := resolveInvariantsPath(invariantsFlag, path)
		o, err := verifyFixWithFullOptions(path, oldBin, newBin, invPath, minVariants, regressions, excludeKinds, extra, keep)
		if err != nil {
			fmt.Fprintf(stderr, "kavach diff (%s): %v\n", path, err)
			return exitError
		}
		if !o.v.Passed() {
			allPassed = false
			if overallCode == exitPass {
				overallCode = exitFail
			}
		}
		if asJSON {
			r := o.report()
			r["passed"] = o.v.Passed()
			reports = append(reports, r)
		} else {
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			printDiffOutcome(u, stdout, path, oldBin, newBin, regressions, o, o.v, o.saved, o.divergence, o.wall)
		}
	}
	if asJSON {
		if writeJSON(stdout, stderr, map[string]any{
			"passed":   allPassed,
			"fixtures": reports,
		}) != exitPass {
			return exitError
		}
	}
	return overallCode
}

func printDiffOutcome(u ui, stdout io.Writer, path, oldBin, newBin string, regressions int, o *diffOutcome, v *replay.Verification, saved map[int]string, d *replay.Divergence, wall time.Duration) {
	u.printBanner(stdout)
	u.header(stdout, "KAVACH FIX VERIFICATION")
	fmt.Fprintf(stdout, "%s%s\n", u.label("fixture", 10), path)
	fmt.Fprintf(stdout, "%s%s\n", u.label("old", 10), u.verdict(v.Old.Status, v.Old.String()))
	fmt.Fprintf(stdout, "%s%s\n", u.label("new", 10), u.verdict(v.New.Status, v.New.String()))
	if v.New.Detail != "" && !v.New.Passed() {
		fmt.Fprintf(stdout, "          %s\n", u.paint(v.New.Detail, verdictColor(v.New.Status)))
	}
	if d == nil {
		fmt.Fprintf(stdout, "%sidentical at every step\n", u.label("outputs", 10))
	} else {
		fmt.Fprintf(stdout, "%s\n", u.paint(fmt.Sprintf("first divergence at step seq %d: %s", d.Seq, d.Detail), ansiBold, ansiYellow))
		if d.Output >= 0 {
			fmt.Fprintf(stdout, "  %s  %s\n", u.paint("old", ansiBold, ansiRed), u.paint(showOutput(d.Old), ansiRed))
			fmt.Fprintf(stdout, "  %s  %s\n", u.paint("new", ansiBold, ansiGreen), u.paint(showOutput(d.New), ansiGreen))
		}
	}
	if v.Candidates > 0 {
		fmt.Fprintf(stdout, "%s%d of %d reproduce the incident on the old build · %d of those pass on the new build\n",
			u.label("variants", 10), v.Reproducing, v.Candidates, v.Passing)
		shown := 0
		for _, c := range v.Variants {
			if !c.Reproduces || c.Passed {
				continue
			}
			if shown == 5 {
				fmt.Fprintf(stdout, "          %s\n", u.paint(fmt.Sprintf("… and %d more (--json lists them all)", v.Reproducing-v.Passing-shown), ansiDim))
				break
			}
			shown++
			fmt.Fprintf(stdout, "  %s %s\n", u.paint(fmt.Sprintf("✗ %2d", c.ID), ansiBold, ansiRed), c.Mutation)
			fmt.Fprintf(stdout, "       %s\n", u.paint(c.Detail, ansiRed))
			if f := saved[c.ID]; f != "" {
				fmt.Fprintf(stdout, "       %s\n", u.paint("saved "+f, ansiDim))
			}
		}
	}
	if v.Candidates > 0 && regressions > 0 {
		if v.Neighbours == 0 {
			fmt.Fprintf(stdout, "%snone: no earlier input resembles the failing one\n", u.label("regressions", 12))
		} else {
			fmt.Fprintf(stdout, "%s%d of %d match the old build · %d variants of %d earlier inputs resembling the failing one\n",
				u.label("regressions", 12), v.RegressionPassing, v.RegressionCounted, v.RegressionCandidates, v.Neighbours)
		}
		shown := 0
		for _, c := range v.Regressions {
			if !c.Counted || c.Passed {
				continue
			}
			if shown == 5 {
				fmt.Fprintf(stdout, "            %s\n", u.paint(fmt.Sprintf("… and %d more (--json lists them all)", v.RegressionCounted-v.RegressionPassing-shown), ansiDim))
				break
			}
			shown++
			fmt.Fprintf(stdout, "  %s %s\n", u.paint(fmt.Sprintf("✗ %2d", c.ID), ansiBold, ansiRed), c.Mutation)
			fmt.Fprintf(stdout, "       %s\n", u.paint(c.Detail, ansiRed))
			if f := o.savedRegressions[c.ID]; f != "" {
				fmt.Fprintf(stdout, "       %s\n", u.paint("saved "+f, ansiDim))
			}
		}
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("verdict", 10), u.verdict(v.Status, v.String()))
	if v.Detail != "" && (v.Status == replay.StatusVariantFailed || v.Status == replay.StatusRegressed || v.Status == replay.StatusUnverified || v.Status == replay.StatusReorderedEffects || (v.Status == replay.StatusInvariantViolated && v.New != nil && v.New.Passed())) {
		fmt.Fprintf(stdout, "          %s\n", u.paint(v.Detail, verdictColor(v.Status)))
	}
	if len(v.ReorderedEffects) > 0 {
		printReorderedEffectsBlock(u, stdout, 10, v.ReorderedEffects)
	}
	if len(v.Warnings) > 0 {
		printWarningsBlock(u, stdout, 10, v.Warnings, len(v.ReorderedEffects) > 0)
	}
	if v.New != nil && v.New.EffectOrderVolatile {
		fmt.Fprintf(stdout, "%s%s\n", u.label("effects", 10), u.paint("non-deterministic intra-step effect ordering observed on --new across repeated runs (--repeat)", ansiBold, ansiYellow))
	}
	if v.New != nil && len(v.New.InvariantStats) > 0 {
		printInvariantStatsBlock(u, stdout, "invariants", v.New.InvariantStats)
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("wall", 10), u.paint(fmt.Sprintf("%.1f ms for %d replays", ms(wall), replays(v)), ansiYellow))
	if u.color && v.Status == replay.StatusVariantFailed {
		if f := saved[v.Variant]; f != "" {
			fmt.Fprintf(stdout, "\n%s\n", u.paint(fmt.Sprintf("next: kavach replay %s --bin %s", f, newBin), ansiDim))
		}
	}
	if u.color && v.Status == replay.StatusRegressed {
		if f := o.savedRegressions[v.Regression]; f != "" {
			fmt.Fprintf(stdout, "\n%s\n", u.paint(fmt.Sprintf("next: kavach replay %s --json --bin %s (and --bin %s), and compare the outputs", f, oldBin, newBin), ansiDim))
		}
	}
}

type diffOutcome struct {
	fixture          string
	oldBin           string
	newBin           string
	v                *replay.Verification
	saved            map[int]string
	savedRegressions map[int]string
	divergence       *replay.Divergence
	wall             time.Duration
}

func verifyFix(fixture, oldBin, newBin string, minVariants, regressions int, keep string) (*diffOutcome, error) {
	return verifyFixWithInvariants(fixture, oldBin, newBin, resolveInvariantsPath("", fixture), minVariants, regressions, keep)
}

func verifyFixWithInvariants(fixture, oldBin, newBin, invariantsPath string, minVariants, regressions int, keep string) (*diffOutcome, error) {
	return verifyFixWithOptions(fixture, oldBin, newBin, invariantsPath, minVariants, regressions, nil, keep)
}

func verifyFixWithOptions(fixture, oldBin, newBin, invariantsPath string, minVariants, regressions int, excludeKinds []string, keep string) (*diffOutcome, error) {
	return verifyFixWithFullOptions(fixture, oldBin, newBin, invariantsPath, minVariants, regressions, excludeKinds, diffRunOptions{}, keep)
}

func verifyFixWithFullOptions(fixture, oldBin, newBin, invariantsPath string, minVariants, regressions int, excludeKinds []string, extra diffRunOptions, keep string) (*diffOutcome, error) {
	j, err := journal.ReadFile(fixture)
	if err != nil {
		return nil, err
	}
	opts := replay.VerifyOptions{
		MinVariants:       minVariants,
		Parallel:          runtime.NumCPU(),
		InvariantsPath:    invariantsPath,
		ExcludeKinds:      excludeKinds,
		StrictEffectOrder: extra.StrictEffectOrder,
		RebaseTimestamps:  extra.RebaseTimestamps,
	}
	if minVariants == 0 {
		opts.MinVariants = -1
	}
	opts.Regressions = regressions
	if regressions == 0 {
		opts.Regressions = -1
	}
	oldPool, err := replay.NewHostPool(oldBin)
	if err != nil {
		return nil, fmt.Errorf("old build: %w", err)
	}
	defer oldPool.Close()
	newPool, err := replay.NewHostPool(newBin)
	if err != nil {
		return nil, fmt.Errorf("new build: %w", err)
	}
	defer newPool.Close()
	runOld := oldPool.Run
	runNew := newPool.Run
	if extra.Repeat > 1 {
		rep := extra.Repeat
		runOld = func(jj *journal.Journal) (*replay.Result, error) {
			if jj.Header.Meta.Variant == nil {
				return oldPool.RunWith(jj, replay.Options{Repeat: rep})
			}
			return oldPool.Run(jj)
		}
		runNew = func(jj *journal.Journal) (*replay.Result, error) {
			if jj.Header.Meta.Variant == nil {
				return newPool.RunWith(jj, replay.Options{Repeat: rep})
			}
			return newPool.Run(jj)
		}
	}
	start := time.Now()
	v, err := replay.VerifyWith(j, runOld, runNew, opts)
	wall := time.Since(start)
	if err != nil {
		return nil, err
	}
	saved, savedRegressions, err := saveFailingVariants(v, fixture, keep)
	if err != nil {
		return nil, fmt.Errorf("saving failing variants: %w", err)
	}
	return &diffOutcome{fixture, oldBin, newBin, v, saved, savedRegressions, replay.Compare(v.Old, v.New), wall}, nil
}

func (o *diffOutcome) report() map[string]any {
	v := o.v
	checks := make([]map[string]any, len(v.Variants))
	for i, c := range v.Variants {
		m := map[string]any{"id": c.ID, "mutation": c.Mutation, "incident_seq": c.Incident,
			"reproduces": c.Reproduces, "old": c.Old, "passed": c.Passed}
		if c.Kind != "" {
			m["kind"] = c.Kind
		}
		if c.Reproduces {
			m["new"] = c.New
		}
		if c.Detail != "" {
			m["detail"] = c.Detail
		}
		if f := o.saved[c.ID]; f != "" {
			m["file"] = f
		}
		checks[i] = m
	}
	rchecks := make([]map[string]any, len(v.Regressions))
	for i, c := range v.Regressions {
		m := map[string]any{"id": c.ID, "mutation": c.Mutation, "input_seq": c.Input,
			"counted": c.Counted, "old": c.Old, "passed": c.Passed}
		if c.Counted {
			m["new"] = c.New
		}
		if c.Detail != "" {
			m["detail"] = c.Detail
		}
		if f := o.savedRegressions[c.ID]; f != "" {
			m["file"] = f
		}
		rchecks[i] = m
	}
	variantsReport := map[string]any{
		"required": v.MinVariants, "candidates": v.Candidates, "reproducing": v.Reproducing,
		"passing": v.Passing, "checks": checks,
	}
	if len(v.ReproducingByKind) > 0 {
		variantsReport["reproducing_by_kind"] = v.ReproducingByKind
	}
	rep := map[string]any{
		"fixture": o.fixture, "verdict": v.String(), "status": v.Status, "detail": v.Detail,
		"old": v.Old.String(), "new": v.New.String(), "new_detail": v.New.Detail, "divergence": o.divergence,
		"old_bin": o.oldBin, "new_bin": o.newBin,
		"variants": variantsReport,
		"regressions": map[string]any{
			"neighbours": v.Neighbours, "candidates": v.RegressionCandidates, "counted": v.RegressionCounted,
			"passing": v.RegressionPassing, "checks": rchecks,
		},
		"wall_ms": ms(o.wall),
	}
	if v.New != nil && len(v.New.InvariantStats) > 0 {
		rep["invariant_stats"] = v.New.InvariantStats
	}
	if v.Old != nil && len(v.Old.InvariantStats) > 0 {
		rep["old_invariant_stats"] = v.Old.InvariantStats
	}
	if len(v.ReorderedEffects) > 0 {
		rep["reordered_effects"] = v.ReorderedEffects
	}
	if len(v.Warnings) > 0 {
		rep["warnings"] = v.Warnings
	}
	if v.New != nil && v.New.EffectOrderVolatile {
		rep["effect_order_volatile"] = true
	}
	if v.Old != nil && v.Old.EffectOrderVolatile {
		rep["old_effect_order_volatile"] = true
	}
	return rep
}

func printReorderedEffectsBlock(u ui, stdout io.Writer, labelWidth int, reordered []replay.ReorderedEffect) {
	if len(reordered) == 0 {
		return
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("reordered", labelWidth), u.paint(fmt.Sprintf("%d step(s) reordered mutating effects", len(reordered)), ansiBold, ansiYellow))
	pad := strings.Repeat(" ", labelWidth)
	for _, re := range reordered {
		for _, sp := range re.SwappedPairs {
			fmt.Fprintf(stdout, "  %s step %d: patch moved %s ahead of %s\n",
				u.paint("!", ansiBold, ansiYellow), re.Step,
				u.paint(sp.After, ansiBold), u.paint(sp.Before, ansiBold))
		}
		fmt.Fprintf(stdout, "%sold: %s\n", pad, strings.Join(re.OldOrder, " -> "))
		fmt.Fprintf(stdout, "%snew: %s\n", pad, strings.Join(re.NewOrder, " -> "))
	}
}

func printWarningsBlock(u ui, stdout io.Writer, labelWidth int, warnings []replay.Warning, skipReordered bool) {
	var filtered []replay.Warning
	for _, w := range warnings {
		if skipReordered && w.Code == replay.WarningReorderedEffects {
			continue
		}
		filtered = append(filtered, w)
	}
	if len(filtered) == 0 {
		return
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label("warnings", labelWidth), u.paint(fmt.Sprintf("%d advisory warning(s)", len(filtered)), ansiBold, ansiYellow))
	pad := strings.Repeat(" ", labelWidth)
	for _, w := range filtered {
		loc := ""
		if w.Step > 0 {
			loc = fmt.Sprintf("step %d: ", w.Step)
		}
		fmt.Fprintf(stdout, "  %s %s%s\n", u.paint("["+w.Code+"]", ansiBold, ansiYellow), loc, w.Message)
		if w.Detail != "" {
			fmt.Fprintf(stdout, "%s%s\n", pad, u.paint(w.Detail, ansiDim))
		}
	}
}

func saveFailingVariants(v *replay.Verification, fixture, dir string) (variants, regressions map[int]string, err error) {
	variants, regressions = map[int]string{}, map[int]string{}
	base := strings.TrimSuffix(filepath.Base(fixture), ".kavach")
	save := func(kind string, id int, j *journal.Journal) (string, error) {
		if dir == "" {
			var err error
			if dir, err = os.MkdirTemp("", "kavach-variants-"); err != nil {
				return "", err
			}
		} else if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		f := filepath.Join(dir, fmt.Sprintf("%s.%s-%02d.kavach", base, kind, id))
		return f, journal.WriteFile(f, j.Header.Meta, j.Records)
	}
	for _, c := range v.Variants {
		if !c.Reproduces || c.Passed {
			continue
		}
		if variants[c.ID], err = save("variant", c.ID, c.Journal); err != nil {
			return nil, nil, err
		}
	}
	for _, c := range v.Regressions {
		if !c.Counted || c.Passed {
			continue
		}
		if regressions[c.ID], err = save("regression", c.ID, c.Journal); err != nil {
			return nil, nil, err
		}
	}
	return variants, regressions, nil
}

func replays(v *replay.Verification) int {
	return 2 + v.Candidates + v.Reproducing + v.RegressionCandidates + v.RegressionCounted
}

func showOutput(o *kavach.Output) string {
	if o == nil {
		return "(none)"
	}
	return o.Sink + "  " + showData(o.Data, 160)
}

func markerColor(kind string) string {
	switch kind {
	case journal.MarkerPanic, journal.MarkerError:
		return ansiRed
	case journal.MarkerInvariant:
		return ansiMagenta
	}
	return ansiYellow
}
