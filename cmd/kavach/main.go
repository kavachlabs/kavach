// Command kavach inspects, replays and compares Kavach fixtures.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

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
  kavach live        init|record|host ...
  kavach contract    init|show|approve|check ...
  kavach map         [map.json] [fixture.kavach]... [--auto] [--open] [--dir DIR] [--bin H] [--new H] [--diff D.json]... [--overlay O.json]... [--source [GROUP=]DIR]... [--patch P.diff]... [--watch DIR]... [--listen ADDR] [--interval D] [-o out.html] [--json] [--max-data N]
  kavach atlas       [dir] [--tarball -|FILE] [--subpath REL] [--repo owner/repo] [--sha COMMIT] [--json] [--html FILE]
  kavach affected    [--dir .] [--diff BASE..HEAD] [--diff-file FILE] [--hunk file:start-end]... [--vocab-out FILE] [--json]
  kavach mcp
  kavach version

list finds fixtures (*.kavach) under dir (default: the current directory).
replay re-runs a fixture; --until N stops after the last step with input seq <= N,
--probe sends synthetic inputs to the held host at that point to inspect live
state, and --hold reads further probe inputs line-by-line from stdin until EOF.
live replays against a running stack with its real databases; kavach live help
says more. contract checks a build against a behaviour contract when adding a feature;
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
kavach-host is appended. --bin defaults to $KAVACH_BIN. A step may take 10s, or
$KAVACH_STEP_TIMEOUT. $KAVACH_PARALLEL limits how many hosts run at once.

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

var (
	uiCommands = map[string]func(ui, []string, io.Writer, io.Writer) int{
		"init":        cmdInit,
		"doctor":      cmdDoctor,
		"dev":         cmdDev,
		"proxy":       cmdProxy,
		"skills":      cmdSkills,
		"install-mcp": cmdInstallMCP,
		"inspect":     cmdInspect,
		"diff":        cmdDiff,
		"explore":     cmdExplore,
		"shrink":      cmdShrink,
		"promote":     cmdPromote,
		"rules":       cmdRules,
		"findings":    cmdFindings,
		"affected":    cmdAffected,
		"compose":     cmdCompose,
		"list":        cmdList,
		"map":         cmdMap,
	}
	stdinCommands = map[string]func(ui, []string, io.Reader, io.Writer, io.Writer) int{
		"replay":   cmdReplay,
		"report":   cmdReport,
		"contract": cmdContract,
		"atlas":    cmdAtlas,
		"live":     cmdLive,
	}
)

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
	if err := applyStepTimeout(); err != nil {
		fmt.Fprintf(stderr, "kavach: %v\n", err)
		return exitUsage
	}
	cmd, args := args[0], args[1:]
	if fn, ok := uiCommands[cmd]; ok {
		return fn(u, args, stdout, stderr)
	}
	if fn, ok := stdinCommands[cmd]; ok {
		return fn(u, args, os.Stdin, stdout, stderr)
	}
	switch cmd {
	case "mcp":
		return cmdMCP(args, os.Stdin, stdout, stderr)
	case "version", "--version", "-version", "-v":
		u.printBanner(stdout)
		fmt.Fprintf(stdout, "kavach %s (journal format %d.%d)\n", version, journal.Major, journal.Minor)
		// Check only for a person at a terminal; scripts get the cached answer.
		if isTerminal(stdout) {
			refreshUpdateCache(context.Background())
		}
		if info := updateNotice(); info != nil {
			fmt.Fprintf(stderr, "update available: %s -> %s\n  %s\n", displayVersion(info.Current), info.Latest, info.Upgrade)
		}
		return exitPass
	case "help", "-h", "--help":
		u.printBanner(stdout)
		fmt.Fprint(stdout, usage)
		return exitPass
	}
	fmt.Fprintf(stderr, "kavach: unknown command %q\n\n%s", cmd, usage)
	return exitUsage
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
	repeat := fs.Int("repeat", 1, "replay N times against fresh hosts; fails if any run fails, and reports varying intra-step effect order")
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
	opts := replay.Options{
		InvariantsPath:   resolveInvariantsPath(*invariantsPath, path),
		RebaseTimestamps: *rebaseTimestamps,
		Repeat:           *repeat,
	}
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
		if res.Repeat != nil {
			out["repeat"] = res.Repeat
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
				fmt.Fprintf(stdout, "%sseq %d (stopped at step seq %d)\n", u.label("until", 10), *res.Until, res.Steps[len(res.Steps)-1].Seq)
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
		printRepeat(u, stdout, "repeat", res.Repeat)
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
	return exitPassOrFail(res.Passed())
}

func printRepeat(u ui, stdout io.Writer, label string, sum *replay.RepeatSummary) {
	if sum == nil {
		return
	}
	text := sum.String()
	switch {
	case sum.Intermittent():
		text = u.paint("intermittent: "+text, ansiBold, ansiRed)
	case sum.Failed > 0:
		text = u.paint(text, ansiRed)
	}
	fmt.Fprintf(stdout, "%s%s\n", u.label(label, 10), text)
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

func markerColor(kind string) string {
	switch kind {
	case journal.MarkerPanic, journal.MarkerError:
		return ansiRed
	case journal.MarkerInvariant:
		return ansiMagenta
	}
	return ansiYellow
}
