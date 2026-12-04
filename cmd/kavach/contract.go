package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/contract"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

const contractUsage = `kavach contract checks a build against a behaviour contract: traffic recorded
on the build before a feature, the steps that reach the feature, and the
invariants the feature must keep (SPEC.md section 6.4).

Usage:
  kavach contract init    --spec FILE --traffic FIXTURE [--feature-steps 40-52,60] [--feature-match EXPR]...
                          [--invariant NAME]... [--invariant-source FILE]... [--dir DIR] [--force]
  kavach contract show    [--dir DIR] [--json]
  kavach contract approve [--dir DIR] [--yes]
  kavach contract check   --new <host-command> [--old <host-command>] [--dir DIR] [--no-variants] [--strict-effect-order]
                          [--rebase-timestamps] [--invariants FILE] [--json] [--save-replays DIR]
  kavach contract link    --producer-capsule FILE --producer-new <host-command> [--producer-old <host-command>]
                          --consumer-bin <host-command> --sink PATTERN [--consumer-source SRC]
                          [--consumer-invariants FILE] [--out PIPED.kavach] [--json]

DIR defaults to ./contract. A match expression selects inputs by a value in
their JSON data: '$.argv[0]=="HSETEX"'. A step whose output depends on the
feature, such as a read of a key the feature writes, is a feature step too.

approve locks the contract: it asks for confirmation at a terminal, and
otherwise needs --yes, which the lock records. An agent must not approve its
own contract; it shows it with kavach contract show and asks.

check replays the traffic on the new build. Steps other than feature steps
must produce the recorded outputs; feature steps should change; invariants
must hold, on the traffic and on variants of the feature steps. Verdicts:
pass, regression@N, still_failing@N, invariant_violated(X)@N,
nondeterministic@N, reordered_effects@N, variant_failed(K)@N, unreached@N,
missing_invariant(X), baseline_mismatch(V), unapproved, stale_lock. Exit status 0 only for pass.
Each check is a round in DIR/rounds.jsonl; "streak" counts rounds in a row
with the same outcome. The round's failing variants are saved to DIR/variants/
(replaced by each check) and kept in DIR/rounds/N/: variant-K.kavach and
variant-K.json, the new build's replay of it. --save-replays writes each
build's replay of the traffic, as kavach replay --json prints it, to
replay-old.json and replay-new.json in the directory it names.
`

func cmdContract(u ui, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, contractUsage)
		return exitUsage
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "init":
		return contractInit(u, args, stdout, stderr)
	case "show":
		return contractShow(u, args, stdout, stderr)
	case "approve":
		return contractApprove(u, args, stdin, stdout, stderr)
	case "check":
		return contractCheck(u, args, stdout, stderr)
	case "link":
		return contractLink(u, args, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, contractUsage)
		return exitPass
	}
	fmt.Fprintf(stderr, "kavach contract: unknown command %q\n\n%s", sub, contractUsage)
	return exitUsage
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func contractInit(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("contract init", stderr)
	dir := fs.String("dir", contract.DefaultDir, "contract directory")
	spec := fs.String("spec", "", "the specification the contract is written from")
	traffic := fs.String("traffic", "", "journal recorded on the base build")
	steps := fs.String("feature-steps", "", "seqs of feature inputs, e.g. 40-52,60")
	force := fs.Bool("force", false, "replace an existing contract")
	var match, invs, srcs stringList
	fs.Var(&match, "feature-match", "select feature inputs by a JSON value, e.g. '$.argv[0]==\"HSETEX\"' (repeatable)")
	fs.Var(&invs, "invariant", "an invariant the build must declare (repeatable)")
	fs.Var(&srcs, "invariant-source", "a file that declares invariants; the lock covers it (repeatable)")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) != 0 || *spec == "" || *traffic == "" {
		fmt.Fprintln(stderr, "kavach contract init: --spec and --traffic are required, and nothing else is positional")
		return exitUsage
	}
	seqs, err := contract.ParseSteps(*steps)
	if err != nil {
		fmt.Fprintf(stderr, "kavach contract init: %v\n", err)
		return exitUsage
	}
	d, err := contract.Init(*dir, contract.InitOptions{
		Spec: *spec, Traffic: *traffic, FeatureSteps: seqs, FeatureMatch: match,
		Invariants: invs, InvariantSources: srcs, Force: *force,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach contract init: %v\n", err)
		return exitError
	}
	printContract(u, stdout, d)
	fmt.Fprintf(stdout, "\nnext: check the base build with kavach contract check --dir %s --old <base> --new <base>\n(expect unreached@N and no other problem), then show the contract to a person to approve.\n", d.Path)
	return exitPass
}

func contractShow(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("contract show", stderr)
	dir := fs.String("dir", contract.DefaultDir, "contract directory")
	asJSON := fs.Bool("json", false, "print the contract as JSON")
	if pos, err := parse(fs, args); err != nil || len(pos) != 0 {
		return exitUsage
	}
	d, err := contract.Load(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "kavach contract show: %v\n", err)
		return exitError
	}
	if *asJSON {
		return writeJSON(stdout, stderr, showReport(d))
	}
	printContract(u, stdout, d)
	return exitPass
}

func showReport(d *contract.Dir) map[string]any {
	var steps []map[string]any
	for _, r := range d.Traffic.Records {
		if r.Type == journal.TypeInput {
			steps = append(steps, map[string]any{"seq": r.Seq, "feature": d.Features[r.Seq], "input": showData(r.Data, -1)})
		}
	}
	return map[string]any{"dir": d.Path, "contract": d.Contract, "lock": d.Lock(), "feature_steps": d.FeatureSeqs(), "steps": steps}
}

func printContract(u ui, w io.Writer, d *contract.Dir) {
	u.printBanner(w)
	u.header(w, "KAVACH CONTRACT")
	c := d.Contract
	n := 0
	for _, r := range d.Traffic.Records {
		if r.Type == journal.TypeInput {
			n++
		}
	}
	fmt.Fprintf(w, "%s%s\n", u.label("dir", 12), d.Path)
	fmt.Fprintf(w, "%s%s\n", u.label("spec", 12), c.Spec)
	fmt.Fprintf(w, "%s%s · %d steps · %d feature steps\n", u.label("traffic", 12), contract.FileTraffic, n, len(d.Features))
	for _, m := range c.FeatureMatch {
		fmt.Fprintf(w, "%s%s\n", u.label("match", 12), m)
	}
	fmt.Fprintf(w, "%s%s\n", u.label("invariants", 12), orDash(strings.Join(c.Invariants, ", ")))
	if len(c.InvariantSources) > 0 {
		fmt.Fprintf(w, "%s%s\n", u.label("declared in", 12), strings.Join(c.InvariantSources, ", "))
	}
	l := d.Lock()
	state := l.State
	switch {
	case l.State == "approved" && !l.Interactive:
		state += " (with --yes, not at a terminal)"
	case l.State == "stale":
		state += fmt.Sprintf(": changed since approval: %s", strings.Join(l.Changed, ", "))
	}
	fmt.Fprintf(w, "%s%s\n\n", u.label("lock", 12), state)
	for _, r := range d.Traffic.Records {
		if r.Type != journal.TypeInput {
			continue
		}
		mark, style := "  ", ansiDim
		if d.Features[r.Seq] {
			mark, style = "F ", ansiYellow
		}
		fmt.Fprintf(w, "%s%s  %s\n", u.paint(mark, ansiBold, style), u.paint(fmt.Sprintf("%6d", r.Seq), ansiDim), showData(r.Data, 100))
	}
}

func contractApprove(u ui, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := newFlags("contract approve", stderr)
	dir := fs.String("dir", contract.DefaultDir, "contract directory")
	yes := fs.Bool("yes", false, "approve without asking; the lock records that no one was asked")
	if pos, err := parse(fs, args); err != nil || len(pos) != 0 {
		return exitUsage
	}
	d, err := contract.Load(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "kavach contract approve: %v\n", err)
		return exitError
	}
	interactive := false
	if !*yes {
		f, ok := stdin.(*os.File)
		if !ok || !isTerminal(f) {
			fmt.Fprintln(stderr, "kavach contract approve: not at a terminal; a person approves a contract. Pass --yes only if one has.")
			return exitUsage
		}
		printContract(u, stdout, d)
		fmt.Fprint(stdout, "\nApprove this contract? [y/N] ")
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Fprintln(stdout, "not approved")
			return exitFail
		}
		interactive = true
	}
	if _, err := d.Approve(interactive, time.Now()); err != nil {
		fmt.Fprintf(stderr, "kavach contract approve: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "approved: %s\n", d.Path)
	return exitPass
}

func contractCheck(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("contract check", stderr)
	dir := fs.String("dir", contract.DefaultDir, "contract directory")
	oldBin := fs.String("old", "", "host command for the base build (checks that the traffic matches it)")
	newBin := fs.String("new", "", "host command for the build under test")
	noVariants := fs.Bool("no-variants", false, "skip variants of the feature steps")
	strictEffectOrder := fs.Bool("strict-effect-order", false, "fail with reordered_effects@N whenever --new swaps two mutating effects relative to the baseline")
	rebaseTimestamps := fs.Bool("rebase-timestamps", false, "shift recorded ISO-8601/Unix timestamp fields in-memory by (now - recorded_at) without modifying traffic.kavach")
	invariantsPath := fs.String("invariants", "", "path to declarative .kavach/invariants.yaml (optional; \"none\" disables)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	saveReplays := fs.String("save-replays", "", "write each build's replay of the traffic to `DIR`/replay-old.json and replay-new.json, as kavach replay --json prints it")
	if pos, err := parse(fs, args); err != nil || len(pos) != 0 {
		return exitUsage
	}
	if *newBin == "" {
		fmt.Fprintln(stderr, "kavach contract check: --new is required")
		return exitUsage
	}
	r, wall, err := checkContractWithOptions(*dir, *oldBin, *newBin, *noVariants, *saveReplays, contractCheckExtra{
		StrictEffectOrder: *strictEffectOrder,
		RebaseTimestamps:  *rebaseTimestamps,
		InvariantsPath:    *invariantsPath,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach contract check: %v\n", err)
		return exitError
	}
	if *asJSON {
		out := contractReport(*dir, r)
		out["wall_ms"] = ms(wall)
		if writeJSON(stdout, stderr, out) != exitPass {
			return exitError
		}
	} else {
		printCheck(u, stdout, *dir, r, wall)
	}
	if r.Passed {
		return exitPass
	}
	return exitFail
}

type contractCheckExtra struct {
	StrictEffectOrder bool
	RebaseTimestamps  bool
	InvariantsPath    string
}

// checkContract checks the build newBin against the contract in dir. With
// save set, each build's replay of the traffic (not of its variants) is
// written there too, as kavach replay --json prints it: replay-old.json, and
// replay-new.json unless the base build's replay already failed the check.
func checkContract(dir, oldBin, newBin string, noVariants bool, save string) (*contract.Report, time.Duration, error) {
	return checkContractWithOptions(dir, oldBin, newBin, noVariants, save, contractCheckExtra{})
}

func checkContractWithOptions(dir, oldBin, newBin string, noVariants bool, save string, extra contractCheckExtra) (*contract.Report, time.Duration, error) {
	d, err := contract.Load(dir)
	if err != nil {
		return nil, 0, err
	}
	if save != "" {
		if err := os.MkdirAll(save, 0o755); err != nil {
			return nil, 0, err
		}
	}
	traffic := filepath.Join(d.Path, contract.FileTraffic)
	wrapSave := func(run contract.ReplayFunc, name string) contract.ReplayFunc {
		if save == "" {
			return run
		}
		return func(j *journal.Journal, opts replay.Options) (*replay.Result, error) {
			start := time.Now()
			res, err := run(j, opts)
			if err != nil || j != d.Traffic {
				return res, err
			}
			b, err := json.MarshalIndent(map[string]any{
				"fixture": traffic, "verdict": res.String(), "wall_ms": ms(time.Since(start)), "result": res,
			}, "", "  ")
			if err == nil {
				err = os.WriteFile(filepath.Join(save, name), append(b, '\n'), 0o644)
			}
			return res, err
		}
	}
	newRun, closeNew, err := hostContractReplayer(newBin)
	if err != nil {
		return nil, 0, fmt.Errorf("new build: %w", err)
	}
	defer closeNew()
	invPath := strings.TrimSpace(extra.InvariantsPath)
	if strings.EqualFold(invPath, "none") || strings.EqualFold(invPath, "off") {
		invPath = ""
	}
	o := contract.CheckOptions{
		New:               wrapSave(newRun, "replay-new.json"),
		NoVariants:        noVariants,
		Parallel:          runtime.NumCPU(),
		Build:             newBin,
		StrictEffectOrder: extra.StrictEffectOrder,
		RebaseTimestamps:  extra.RebaseTimestamps,
		InvariantsPath:    invPath,
	}
	if oldBin != "" {
		oldRun, closeOld, err := hostContractReplayer(oldBin)
		if err != nil {
			return nil, 0, fmt.Errorf("old build: %w", err)
		}
		defer closeOld()
		o.Old = wrapSave(oldRun, "replay-old.json")
	}
	start := time.Now()
	r, err := d.Check(o)
	return r, time.Since(start), err
}

func hostContractReplayer(bin string) (contract.ReplayFunc, func() error, error) {
	pool, err := replay.NewHostPool(bin)
	if err != nil {
		return nil, nil, err
	}
	return pool.RunWith, pool.Close, nil
}

func contractReport(dir string, r *contract.Report) map[string]any {
	out := map[string]any{"dir": dir, "report": r, "verdict": r.Verdict, "passed": r.Passed}
	if len(r.ReorderedEffects) > 0 {
		out["reordered_effects"] = r.ReorderedEffects
	}
	if len(r.Warnings) > 0 {
		out["warnings"] = r.Warnings
	}
	return out
}

func printCheck(u ui, w io.Writer, dir string, r *contract.Report, wall time.Duration) {
	u.printBanner(w)
	u.header(w, "KAVACH CONTRACT CHECK")
	fmt.Fprintf(w, "%s%s · lock %s\n", u.label("contract", 10), dir, r.Lock.State)
	if r.Baseline != "" {
		fmt.Fprintf(w, "%s%s\n", u.label("baseline", 10), r.Baseline)
	}
	if r.New != "" {
		fmt.Fprintf(w, "%s%s\n", u.label("new", 10), r.New)
	}
	fmt.Fprintf(w, "%s%d of %d feature steps changed\n", u.label("features", 10), len(r.Changed), len(r.Features))
	for _, c := range r.Changed {
		fmt.Fprintf(w, "  %s\n", u.paint(fmt.Sprintf("step %d", c.Seq), ansiBold, ansiYellow))
		for i := 0; i < len(c.Recorded) || i < len(c.Replay); i++ {
			if i < len(c.Recorded) {
				fmt.Fprintf(w, "    %s %s\n", u.paint("was", ansiRed), showOutput(&c.Recorded[i]))
			}
			if i < len(c.Replay) {
				fmt.Fprintf(w, "    %s %s\n", u.paint("now", ansiGreen), showOutput(&c.Replay[i]))
			}
		}
	}
	if len(r.Unreached) > 0 {
		fmt.Fprintf(w, "%s%v\n", u.label("unreached", 10), r.Unreached)
	}
	if r.VariantCandidates > 0 {
		fmt.Fprintf(w, "%s%d of %d pass", u.label("variants", 10), r.VariantsPassed, r.VariantCandidates)
		if r.VariantsPreexisting > 0 {
			fmt.Fprintf(w, " · %d fail on the base build too", r.VariantsPreexisting)
		}
		fmt.Fprintln(w)
		for i, f := range r.VariantFailures {
			if i == 5 {
				fmt.Fprintf(w, "          %s\n", u.paint(fmt.Sprintf("… and %d more (--json lists them all)", len(r.VariantFailures)-i), ansiDim))
				break
			}
			fmt.Fprintf(w, "  %s %s\n       %s\n       %s\n", u.paint(fmt.Sprintf("✗ %2d", f.ID), ansiBold, ansiRed), f.Mutation, u.paint(f.Verdict+": "+f.Detail, ansiRed), u.paint("saved "+f.File, ansiDim))
		}
	}
	style := ansiRed
	if r.Passed {
		style = ansiGreen
	}
	fmt.Fprintf(w, "%s%s\n", u.label("verdict", 10), u.paint(r.Verdict, ansiBold, style))
	if r.Detail != "" && !r.Passed {
		fmt.Fprintf(w, "          %s\n", u.paint(r.Detail, style))
	}
	if len(r.ReorderedEffects) > 0 {
		printReorderedEffectsBlock(u, w, 10, r.ReorderedEffects)
	}
	if len(r.Warnings) > 0 {
		printWarningsBlock(u, w, 10, r.Warnings, len(r.ReorderedEffects) > 0)
	}
	fmt.Fprintf(w, "%s%d (same outcome %d in a row)\n", u.label("round", 10), r.Round, r.Streak)
	fmt.Fprintf(w, "%s%s\n", u.label("wall", 10), u.paint(fmt.Sprintf("%.1f ms", ms(wall)), ansiYellow))
	if r.Streak >= 3 && !r.Passed {
		fmt.Fprintf(w, "\n%s\n", u.paint("The same outcome three rounds in a row: stop, and report what fails instead of trying another theory.", ansiBold, ansiYellow))
	}
}

func contractLink(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("contract link", stderr)
	producerCapsule := fs.String("producer-capsule", "", "producer .kavach capsule to replay")
	producerNew := fs.String("producer-new", "", "host command for the producer PR build")
	producerOld := fs.String("producer-old", "", "optional host command for the producer baseline build")
	consumerBin := fs.String("consumer-bin", "", "host command for the downstream consumer build")
	var sinks stringList
	fs.Var(&sinks, "sink", "sink pattern to pipe from producer outputs to consumer inputs (e.g. kafka:billing.events, kafka:*, http:*, webhook:*)")
	consumerSource := fs.String("consumer-source", "", "override Input.Source on piped consumer records")
	consumerInvariants := fs.String("consumer-invariants", "", "path to consumer .kavach/invariants.yaml (optional)")
	outCapsule := fs.String("out", "", "optional path to write the generated piped consumer .kavach capsule")
	asJSON := fs.Bool("json", false, "print the report as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) != 0 || strings.TrimSpace(*producerCapsule) == "" || strings.TrimSpace(*producerNew) == "" ||
		strings.TrimSpace(*consumerBin) == "" || len(sinks) == 0 {
		fmt.Fprintln(stderr, "kavach contract link: --producer-capsule, --producer-new, --consumer-bin, and --sink are required (no positional args)")
		return exitUsage
	}

	start := time.Now()
	rep, err := contract.Link(contract.LinkOptions{
		ProducerCapsule:    *producerCapsule,
		ProducerNew:        *producerNew,
		ProducerOld:        *producerOld,
		ConsumerBin:        *consumerBin,
		SinkPatterns:       sinks,
		ConsumerSource:     *consumerSource,
		ConsumerInvariants: *consumerInvariants,
		OutCapsule:         *outCapsule,
	})
	wall := time.Since(start)
	if err != nil {
		fmt.Fprintf(stderr, "kavach contract link: %v\n", err)
		return exitError
	}
	if *asJSON {
		out := map[string]any{
			"verdict":             rep.Verdict,
			"passed":              rep.Passed,
			"detail":              rep.Detail,
			"producer_capsule":    rep.ProducerCapsule,
			"producer_service":    rep.ProducerService,
			"producer_old":        rep.ProducerOld,
			"producer_new":        rep.ProducerNew,
			"sink_patterns":       rep.SinkPatterns,
			"consumer_bin":        rep.ConsumerBin,
			"consumer_source":     rep.ConsumerSource,
			"out_capsule":         rep.OutCapsule,
			"matched_outputs":     rep.MatchedOutputs,
			"consumer_verdict":    rep.ConsumerVerdict,
			"consumer_invariants": rep.ConsumerInvariants,
			"piped":               rep.Piped,
			"break":               rep.Break,
			"warnings":            rep.Warnings,
			"wall_ms":             ms(wall),
		}
		if writeJSON(stdout, stderr, out) != exitPass {
			return exitError
		}
	} else {
		printLink(u, stdout, rep, wall)
	}
	if rep.Passed {
		return exitPass
	}
	return exitFail
}

func printLink(u ui, w io.Writer, r *contract.LinkReport, wall time.Duration) {
	u.printBanner(w)
	u.header(w, "KAVACH CONTRACT LINK")
	fmt.Fprintf(w, "%s%s\n", u.label("producer", 10), r.ProducerCapsule)
	fmt.Fprintf(w, "%s%s\n", u.label("sink", 10), strings.Join(r.SinkPatterns, ", "))
	fmt.Fprintf(w, "%s%s\n", u.label("consumer", 10), r.ConsumerBin)
	fmt.Fprintf(w, "%s%d output(s) piped\n", u.label("piped", 10), r.MatchedOutputs)
	if r.OutCapsule != "" {
		fmt.Fprintf(w, "%s%s\n", u.label("capsule", 10), r.OutCapsule)
	}
	if r.ConsumerVerdict != "" {
		fmt.Fprintf(w, "%s%s\n", u.label("replay", 10), r.ConsumerVerdict)
	}
	style := ansiRed
	if r.Passed {
		style = ansiGreen
	}
	fmt.Fprintf(w, "%s%s\n", u.label("verdict", 10), u.paint(r.Verdict, ansiBold, style))
	if r.Detail != "" && !r.Passed {
		fmt.Fprintf(w, "          %s\n", u.paint(r.Detail, style))
	}
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "%s%s\n", u.label("warning", 10), u.paint(warn, ansiYellow))
	}
	fmt.Fprintf(w, "%s%s\n", u.label("wall", 10), u.paint(fmt.Sprintf("%.1f ms", ms(wall)), ansiYellow))
}
