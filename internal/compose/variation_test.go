package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var fastRun = ExploreOptions{StepInterval: time.Millisecond, RecoveryWait: time.Millisecond}

// billingStack is a project whose workload sends its events in batches to a
// "service" that bills an event twice when it arrives after a later one.
func billingStack(t *testing.T, workload string) *ComposeConfig {
	t.Helper()
	root := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("events.jsonl", "1\n2\n3\n4\n5\n\n6\n", 0o644)
	write("workload/serial_01_send.sh", "#!/usr/bin/env bash\nset -eu\n"+workload, 0o755)
	write("checks/final_01_billed_once.sh", `#!/usr/bin/env bash
if grep -q twice bill.txt; then echo "billed twice"; exit 1; fi
`, 0o755)
	return &ComposeConfig{
		BaseDir:  root,
		Workload: WorkloadConfig{Dir: "workload", Steps: 1, Timeout: 20 * time.Second, Events: "events.jsonl"},
		Checks:   ChecksConfig{Dir: "checks"},
	}
}

const sendInOrder = `
: > bill.txt; max=0
for f in "$KAVACH_BATCH_DIR"/*.jsonl; do
  while read -r ts; do
    if [ "$ts" -lt "$max" ]; then echo "$ts twice" >> bill.txt; else max=$ts; fi
  done < "$f"
done
`

func TestExploreFindsOrderBugWithoutFaults(t *testing.T) {
	cfg := billingStack(t, sendInOrder)
	opts := fastRun
	opts.VerifyBaseline, opts.Shrink, opts.Trials, opts.ConfirmRuns, opts.StopOnFirst = true, true, 12, 2, true
	rep, err := Explore(context.Background(), cfg, NewMockDriver("api"), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.BaselinePassed || len(rep.Findings) != 1 || len(rep.Inconclusive) != 0 {
		t.Fatalf("want a passing baseline and one finding, got %+v", rep)
	}
	f := rep.Findings[0]
	if f.ConfirmSuccesses != 2 || len(f.MinimalSchedule.Actions) != 1 || f.MinimalSchedule.Actions[0].Kind != KindOrder {
		t.Fatalf("want the order alone, confirmed twice, got %+v", f)
	}

	// The exported script reproduces it with the same batches, without Kavach.
	out := filepath.Join(t.TempDir(), "repro")
	script, err := ExportNativeRepro(out, cfg, f)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script)
	cmd.Dir = cfg.BaseDir
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if msg, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(msg), "billed twice") {
		t.Fatalf("repro.sh: err=%v\n%s", err, msg)
	}
}

func TestInconclusiveRunsAreNotFindings(t *testing.T) {
	driver := NewMockDriver("api")
	ups := func() (n int) {
		for _, op := range driver.Ops {
			if op.Op == "up" {
				n++
			}
		}
		return n
	}
	late := []Schedule{{Seed: 1, Actions: []FaultAction{{Kind: KindOrder, Order: OrderLate}, {Kind: KindBatch, BatchSize: 2}}}}

	// Dies under the variation, before anything was checked.
	cfg := billingStack(t, sendInOrder+`rm bill.txt; [ -z "$KAVACH_ORDER" ]`)
	opts := fastRun
	opts.VerifyBaseline, opts.Shrink, opts.ConfirmRuns, opts.Schedules = true, true, 3, late
	rep, err := Explore(context.Background(), cfg, driver, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 0 || len(rep.Inconclusive) != 1 || rep.Passed() {
		t.Fatalf("want one inconclusive run, no finding and no pass, got %+v", rep)
	}
	if n := ups(); n != 2 {
		t.Fatalf("the stack started %d times, want 2: baseline and trial, no confirmation", n)
	}

	// A workload that dies without faults is a broken setup, not a finding.
	rep, err = Explore(context.Background(), billingStack(t, "exit 3"), driver, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BaselinePassed || len(rep.Findings) != 0 || len(rep.Inconclusive) != 1 || rep.TrialsRun != 0 {
		t.Fatalf("want an inconclusive baseline, got %+v", rep)
	}

	// Dying does not hide a check that failed, nor a violation the script reported.
	for _, workload := range []string{
		sendInOrder + `[ -z "$KAVACH_ORDER" ]`,
		`if [ -n "$KAVACH_ORDER" ]; then echo "KAVACH_VIOLATION=event 2 billed twice"; exit 1; fi`,
	} {
		rep, err = Explore(context.Background(), billingStack(t, workload), driver, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Findings) != 1 || len(rep.Inconclusive) != 0 {
			t.Fatalf("want a finding, got %+v", rep)
		}
	}
}

func TestShrinkIgnoresInconclusiveRuns(t *testing.T) {
	sched, err := ParseSchedule("seed=1 | order=late batch=10 kill=api@1")
	if err != nil {
		t.Fatal(err)
	}
	// Without the kill, the workload dies instead of a check failing.
	min, res, _, err := ShrinkSchedule(context.Background(), sched, func(s Schedule) (RunResult, error) {
		killed := slices.ContainsFunc(s.Actions, func(a FaultAction) bool { return a.Kind == KindKill })
		return RunResult{Schedule: s, Inconclusive: !killed}, nil
	})
	if err != nil || !res.Failed() || min.String() != "seed=1 | kill=api@1" {
		t.Fatalf("shrunk to %s (%+v, %v)", min, res, err)
	}
}

func TestFailingBaselineIsRepeatedAndReported(t *testing.T) {
	runs := 0
	opts := fastRun
	opts.VerifyBaseline, opts.ConfirmRuns, opts.Trials = true, 5, 4
	opts.CheckFuncs = []NamedCheckFunc{{Name: "billed_once", Fn: func(context.Context, RunEnv) error {
		if runs++; runs%2 == 1 {
			return errors.New("event 2 billed twice")
		}
		return nil
	}}}
	rep, err := Explore(context.Background(), &ComposeConfig{Workload: WorkloadConfig{Steps: 1}}, NewMockDriver("api"), opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BaselinePassed || rep.TrialsRun != 0 || len(rep.Findings) != 1 {
		t.Fatalf("want the baseline as the only finding, got %+v", rep)
	}
	if f := rep.Findings[0]; !f.Baseline || !f.Confirmed || f.ConfirmSuccesses != 2 || f.ConfirmAttempts != 5 || runs != 6 {
		t.Fatalf("want 2 of 5 repeats to fail, got %+v after %d runs", f, runs)
	}
}

func TestReorderAndBatches(t *testing.T) {
	in := []int{1, 2, 3, 4, 5, 6}
	if got := reorder(in, OrderReverse, 1); !reflect.DeepEqual(got, []int{6, 5, 4, 3, 2, 1}) {
		t.Errorf("reverse: %v", got)
	}
	for seed := int64(0); seed < 20; seed++ {
		late := reorder(in, OrderLate, seed)
		if !slices.IsSorted(late[:5]) || late[5] == 6 {
			t.Errorf("late(%d) = %v, want one event moved to the end", seed, late)
		}
		shuffled := reorder(in, OrderShuffle, seed)
		if !reflect.DeepEqual(shuffled, reorder(in, OrderShuffle, seed)) {
			t.Errorf("shuffle(%d) is not deterministic", seed)
		}
		if slices.Sort(shuffled); !reflect.DeepEqual(shuffled, in) {
			t.Errorf("shuffle(%d) lost events: %v", seed, shuffled)
		}
	}
	if !slices.IsSorted(in) {
		t.Errorf("reorder changed its input: %v", in)
	}

	cfg := billingStack(t, "")
	dir := t.TempDir()
	for _, tc := range []struct {
		sched string
		want  string
	}{
		{"seed=1 | batch=1", "1|2|3|4|5|6"}, // leftovers of it must not survive the next
		{"seed=1 | batch=4 order=reverse", "6 5 4 3|2 1"},
		{"seed=1 | batch=100", "1 2 3 4 5 6"},
	} {
		s, err := ParseSchedule(tc.sched)
		if err != nil {
			t.Fatal(err)
		}
		if s.String() != tc.sched {
			t.Errorf("%q round-trips to %q", tc.sched, s)
		}
		if err := writeBatches(dir, cfg, s); err != nil {
			t.Fatal(err)
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*"))
		var got []string
		for _, f := range files {
			b, _ := os.ReadFile(f)
			got = append(got, strings.Join(strings.Fields(string(b)), " "))
		}
		if g := strings.Join(got, "|"); g != tc.want {
			t.Errorf("%s wrote %q, want %q", tc.sched, g, tc.want)
		}
	}
	if got := distinctBatchSizes([]int{1, 2, 10, 100}, 6); !reflect.DeepEqual(got, []int{1, 2, 6}) {
		t.Errorf("distinctBatchSizes = %v", got)
	}
	for _, bad := range []string{"batch=0", "batch=x", "order=sideways", "order="} {
		if _, err := ParseSchedule("seed=1 | " + bad); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

func TestGeneratedVariations(t *testing.T) {
	cfg := &ComposeConfig{
		Services: []ServiceTarget{{Name: "api", Faultable: true}},
		Workload: WorkloadConfig{Steps: 4, BatchSizes: []int{1, 5}, Orders: []string{OrderLate}},
	}
	count := func(exclude ...string) map[string]int {
		n := map[string]int{}
		for seed := int64(1); seed <= 200; seed++ {
			s := GenerateSchedule(cfg, seed, exclude)
			if !reflect.DeepEqual(s, GenerateSchedule(cfg, seed, exclude)) {
				t.Fatalf("seed %d is not deterministic", seed)
			}
			varied := slices.ContainsFunc(s.Actions, FaultAction.isVariation)
			faulted := slices.ContainsFunc(s.Actions, func(a FaultAction) bool { return !a.isVariation() })
			n[fmt.Sprintf("varied=%v faulted=%v", varied, faulted)]++
			for _, a := range s.Actions {
				n[string(a.Kind)]++
				if a.Kind == KindBatch && a.BatchSize != 5 {
					t.Fatalf("batch=%d is the baseline's or unknown", a.BatchSize)
				}
			}
		}
		return n
	}
	n := count()
	for _, k := range []string{"varied=true faulted=false", "varied=false faulted=true", "varied=true faulted=true", "batch", "order"} {
		if n[k] < 20 {
			t.Errorf("%s: only %d of 200 schedules", k, n[k])
		}
	}
	if n := count("batch", "order"); n["batch"]+n["order"] > 0 {
		t.Errorf("excluded variations were generated: %v", n)
	}
	if n := count("kill", "term", "pause"); n["varied=true faulted=false"] != 200 {
		t.Errorf("without faults, every schedule should vary the workload: %v", n)
	}
}

func TestVariationConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yaml")
	in := &ComposeConfig{ComposeFile: "c.yaml", Workload: WorkloadConfig{Dir: "w", Events: "events.jsonl", BatchSizes: []int{1, 50}, Orders: []string{OrderLate, OrderShuffle}}}
	if err := WriteComposeConfig(path, in); err != nil {
		t.Fatal(err)
	}
	got, err := LoadComposeConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if w := got.Workload; w.Events != "events.jsonl" || !reflect.DeepEqual(w.BatchSizes, in.Workload.BatchSizes) || !reflect.DeepEqual(w.Orders, in.Workload.Orders) {
		t.Fatalf("got %+v", w)
	}
	for _, wl := range []WorkloadConfig{{BatchSizes: []int{0}}, {Orders: []string{"sideways"}}} {
		if err := (&ComposeConfig{Workload: wl}).Validate(); err == nil {
			t.Errorf("%+v validated", wl)
		}
	}
}
