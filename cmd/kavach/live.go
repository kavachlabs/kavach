package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/kavachlabs/kavach/internal/livehost"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

const liveUsage = `kavach live replays against a stack that is really running, with its real databases.

Usage:
  kavach live init   [--dir .] [--json]
  kavach live record --events FILE --source SOURCE [--config .kavach/live.yaml] [-o seed.kavach]
  kavach live host   [.kavach/live.yaml]

init writes .kavach/live.yaml and three scripts to fill in: reset the stack,
deliver a step, print a sink's rows. record sends events, one per line, through
them and writes a seed capsule. host is a host command for the other commands:

  kavach explore seed.kavach --bin "kavach live host .kavach/live.yaml"

One stack serves one replay at a time, so replays against it run one by one.
`

func cmdLive(u ui, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return dispatchSubcommand("live", liveUsage, args, stdout, stderr, map[string]func([]string) int{
		"init":   func(a []string) int { return cmdLiveInit(u, a, stdout, stderr) },
		"record": func(a []string) int { return cmdLiveRecord(u, a, stdout, stderr) },
		"host":   func(a []string) int { return cmdLiveHost(a, stdin, stdout, stderr) },
	})
}

func cmdLiveInit(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("live init", stderr)
	dir := fs.String("dir", ".", "project directory")
	asJSON := fs.Bool("json", false, "print the created files as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	target, ok := optionalDirArg("live init", pos, *dir, stderr)
	if !ok {
		return exitUsage
	}
	files, err := livehost.Scaffold(target)
	if err != nil {
		fmt.Fprintf(stderr, "kavach live init: %v\n", err)
		return exitError
	}
	if *asJSON {
		return writeJSON(stdout, stderr, map[string]any{"created_files": files})
	}
	u.printBanner(stdout)
	u.header(stdout, "KAVACH LIVE INIT")
	for _, f := range files {
		fmt.Fprintf(stdout, "%s%s\n", u.label("created", 10), f)
	}
	fmt.Fprintf(stdout, "\nFill in the scripts, then:\n  kavach live record --events events.jsonl --source kafka:usage -o seed.kavach\n")
	return exitPass
}

func cmdLiveRecord(u ui, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("live record", stderr)
	config := fs.String("config", livehost.DefaultConfig, "live stack configuration")
	events := fs.String("events", "", "file of events, one per line")
	source := fs.String("source", "", "input source of the events, e.g. kafka:usage")
	out := "seed.kavach"
	fs.StringVar(&out, "o", out, "capsule to write")
	fs.StringVar(&out, "out", out, "capsule to write")
	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 0 || *events == "" || *source == "" {
		fmt.Fprintln(stderr, "kavach live record: --events and --source are required, and nothing else is positional")
		return exitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "kavach live record: %v\n", err)
		return exitError
	}
	if _, err := os.Lstat(out); err == nil {
		return fail(fmt.Errorf("%s already exists; capsules are records, so none is replaced", out))
	}
	cfg, err := livehost.Load(*config)
	if err != nil {
		return fail(err)
	}
	data, err := os.ReadFile(*events)
	if err != nil {
		return fail(err)
	}
	meta, recs, err := livehost.Record(context.Background(), cfg, *source, data)
	if err != nil {
		return fail(err)
	}
	if err := journal.WriteFile(out, meta, recs); err != nil {
		return fail(err)
	}
	inputs, outputs := 0, 0
	for _, r := range recs {
		switch r.Type {
		case journal.TypeInput:
			inputs++
		case journal.TypeOutput:
			outputs++
		}
	}
	u.printBanner(stdout)
	u.header(stdout, "KAVACH LIVE RECORD")
	fmt.Fprintf(stdout, "%s%s (%d inputs, %d outputs)\n", u.label("capsule", 10), out, inputs, outputs)
	if outputs == 0 {
		fmt.Fprintln(stdout, "no row appeared in any sink: check the observe commands before exploring")
	}
	fmt.Fprintf(stdout, "%skavach replay %s --repeat 3 --bin \"kavach live host %s\"\n", u.label("check", 10), out, *config)
	return exitPass
}

func cmdLiveHost(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if n := len(args); n == 0 || args[n-1] != kavach.HostCommand {
		fmt.Fprintf(stderr, "kavach live host is a host command: pass it to --bin instead of running it\n\n%s", liveUsage)
		return exitUsage
	}
	args = args[:len(args)-1]
	if len(args) > 1 {
		fmt.Fprintln(stderr, "kavach live host: expected at most one configuration file")
		return exitUsage
	}
	path := livehost.DefaultConfig
	if len(args) == 1 {
		path = args[0]
	}
	cfg, err := livehost.Load(path)
	if err == nil {
		err = livehost.Serve(cfg, stdin, stdout)
	}
	if err != nil {
		fmt.Fprintf(stderr, "kavach live host: %v\n", err)
		return exitError
	}
	return exitPass
}

// hostParallelism is how many replays may run at once: one per CPU, or
// $KAVACH_PARALLEL, but only one if any host command drives a live stack.
func hostParallelism(bins ...string) int {
	for _, bin := range bins {
		words, err := replay.SplitCommand(bin)
		if err == nil && len(words) >= 3 && filepath.Base(words[0]) == "kavach" && words[1] == "live" && words[2] == "host" {
			return 1
		}
	}
	if n, err := strconv.Atoi(os.Getenv("KAVACH_PARALLEL")); err == nil && n > 0 {
		return n
	}
	return runtime.NumCPU()
}

// applyStepTimeout sets the limit on one replayed step from $KAVACH_STEP_TIMEOUT.
func applyStepTimeout() error {
	s := os.Getenv(livehost.StepTimeoutEnv)
	if s == "" {
		return nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return fmt.Errorf("%s=%q is not a positive duration such as 60s", livehost.StepTimeoutEnv, s)
	}
	replay.StepTimeout = d
	return nil
}
