package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

// liveStack scaffolds a live host in a new project and fills in its scripts to
// drive a small billing service that keeps its rows in a file and bills in the
// background, after the delivery has returned. It bills each event once, except
// that with BUG=late it bills an event again if it is late within its poll.
func liveStack(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	if code, out, errs := runCLI(t, "live", "init", "--dir", dir); code != exitPass {
		t.Fatalf("live init exit %d:\n%s%s", code, out, errs)
	}
	for name, body := range map[string]string{
		"live/reset.sh": `mkdir -p state; : > state/billed; rm -f state/busy`,
		"live/deliver.sh": `
cat > state/poll
if [ "$BUG" = broker ]; then echo "broker is down" >&2; exit 1; fi
if grep -q poison state/poll; then echo "KAVACH_ERROR=cannot parse event"; exit 0; fi
touch state/busy
(
  sleep 0.02; max=0
  while IFS= read -r e; do
    id=$(expr "$e" : '.*"id":"\([^"]*\)"'); ts=$(expr "$e" : '.*"ts":\([0-9]*\)')
    grep -q "\"$id\"" state/billed || echo "{\"id\":\"$id\"}" >> state/billed
    if [ "$BUG" = late ] && [ "$ts" -lt "$max" ]; then echo "{\"id\":\"$id\"}" >> state/billed; fi
    max=$ts
  done < state/poll
  rm state/busy
) > /dev/null 2>&1 &`,
		"live/observe_billed.sh": `while [ -e state/busy ]; do sleep 0.01; done; cat state/billed`,
		"rules.yaml": `service: billing
invariants:
  - name: bill_once
    kind: at_most_once_emit
    sink: billed
    key: id
`,
		"events.jsonl": `{"id":"a","ts":1}` + "\n" + `{"id":"b","ts":2}` + "\n" + `{"id":"c","ts":3}` + "\n",
	} {
		if strings.HasSuffix(name, ".sh") {
			body = "#!/usr/bin/env bash\nset -euo pipefail\n" + body + "\n"
		}
		if err := os.WriteFile(filepath.Join(dir, ".kavach", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	yaml := filepath.Join(dir, ".kavach/live.yaml")
	cfg, err := os.ReadFile(yaml)
	if err != nil {
		t.Fatal(err)
	}
	cfg = []byte(strings.NewReplacer("settle: 500ms", "settle: 20ms", "env: []", "env: [BUG]").Replace(string(cfg)))
	t.Setenv("BUG", "none")
	if err := os.WriteFile(yaml, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLiveHostEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	dir := liveStack(t)
	at := func(name string) string { return filepath.Join(dir, ".kavach", name) }
	bin := filepath.Join(t.TempDir(), "kavach")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	host := bin + " live host " + at("live.yaml")
	seed := filepath.Join(dir, "seed.kavach")

	record := []string{"live", "record", "--config", at("live.yaml"), "--events", at("events.jsonl"), "--source", "kafka:usage", "-o", seed}
	if code, out, errs := runCLI(t, record...); code != exitPass || !strings.Contains(out, "3 inputs, 3 outputs") {
		t.Fatalf("live record exit %d:\n%s%s", code, out, errs)
	}
	if code, _, errs := runCLI(t, record...); code != exitError || !strings.Contains(errs, "already exists") {
		t.Fatalf("a second record must not replace the capsule: exit %d: %s", code, errs)
	}
	j, err := journal.ReadFile(seed)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range j.Records {
		got = append(got, r.Type.String()+" "+string(r.Data))
	}
	want := `environment |input {"id":"a","ts":1}|output {"id":"a"}|input {"id":"b","ts":2}|output {"id":"b"}|input {"id":"c","ts":3}|output {"id":"c"}`
	if s := strings.Join(got, "|"); s != want {
		t.Fatalf("recorded %s\nwant %s", s, want)
	}

	if code, out, errs := runCLI(t, "replay", seed, "--bin", host, "--repeat", "2"); code != exitPass {
		t.Fatalf("replaying the seed: exit %d:\n%s%s", code, out, errs)
	}

	explore := func() (int, map[string]any, string) {
		code, out, errs := runCLI(t, "explore", seed, "--bin", host, "--invariants", at("rules.yaml"), "--budget", "8", "--no-shrink", "--json")
		var m map[string]any
		_ = json.Unmarshal([]byte(out), &m)
		return code, m, out + errs
	}
	if code, m, out := explore(); code != exitPass || m["schedules_run"] != 8.0 {
		t.Fatalf("healthy service: exit %d:\n%s", code, out)
	}

	t.Setenv("BUG", "late")
	code, m, out := explore()
	if code != exitFail {
		t.Fatalf("buggy service: exit %d:\n%s", code, out)
	}
	kinds := map[any]bool{}
	for _, f := range m["findings"].([]any) {
		kinds[f.(map[string]any)["kind"]] = true
	}
	if !kinds["batch_reorder"] || len(kinds) > 1 {
		t.Fatalf("want the bug found by reordering a poll and nothing else, got %v:\n%s", kinds, out)
	}

	// A broken setup stops the run with its own message.
	t.Setenv("BUG", "broker")
	if code, _, out := explore(); code != exitError || !strings.Contains(out, "broker is down") {
		t.Fatalf("broken delivery: exit %d, want %d and its message:\n%s", code, exitError, out)
	}
}

func TestLiveHostReportsServiceErrorsAndMisuse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	dir := liveStack(t)
	cfg := filepath.Join(dir, ".kavach/live.yaml")
	session := func(msgs ...string) string {
		var out, errs strings.Builder
		cmdLive(newUI(&out, true), []string{"host", cfg, "kavach-host"}, strings.NewReader(strings.Join(msgs, "\n")+"\n"), &out, &errs)
		return out.String()
	}
	const hello, end = `{"t":"hello","protocol":1,"start":"genesis"}`, `{"t":"end"}`
	step := func(source, data string) string {
		b, _ := json.Marshal(map[string]any{"t": "step", "seq": "1", "source": source, "position": "0:0", "data": []byte(data)})
		return string(b)
	}

	if out := session(hello, step("kafka:usage", `{"poison":1}`), end); !strings.Contains(out, `"message":"cannot parse event"`) || !strings.Contains(out, `"outcome":"error"`) {
		t.Errorf("a rejected event must be the service's error:\n%s", out)
	}
	if out := session(hello, step("kafka:control", `{"op":"rebalance"}`), end); !strings.Contains(out, `"outcome":"ok"`) {
		t.Errorf("a control input needs no command:\n%s", out)
	}
	if out := session(hello, step("http:refunds", `{}`), end); !strings.Contains(out, "fatal") || !strings.Contains(out, "http:refunds") {
		t.Errorf("an input nothing delivers must stop the replay:\n%s", out)
	}
	// A reset between replays leaves nothing of the one before.
	in := step("kafka:usage", `{"id":"a","ts":1}`)
	if out := session(hello, in, strings.Replace(hello, "hello", "reset", 1), in, end); strings.Count(out, `"emit"`) != 2 {
		t.Errorf("want the event billed in both replays:\n%s", out)
	}

	os.Unsetenv("BUG")
	if out := session(hello, end); !strings.Contains(out, "did not reach the host") {
		t.Errorf("a missing variable must be named:\n%s", out)
	}
	t.Setenv("BUG", "none")

	// The CLI runs in this process, so it leaves its setting behind.
	limit := replay.StepTimeout
	t.Cleanup(func() { replay.StepTimeout = limit })
	t.Setenv("KAVACH_STEP_TIMEOUT", "5s")
	if out := session(hello, end); !strings.Contains(out, "does not fit") {
		t.Errorf("a timeout above the driver's must be refused:\n%s", out)
	}
	if code, _, errs := runCLI(t, "live", "init", "--dir", dir); code != exitError || !strings.Contains(errs, "already exists") {
		t.Errorf("init must not replace files: exit %d: %s", code, errs)
	}
	if code, _, _ := runCLI(t, "live", "host", cfg); code != exitUsage {
		t.Errorf("running the host by hand: exit %d, want %d", code, exitUsage)
	}

	t.Setenv("KAVACH_PARALLEL", "3")
	for bin, want := range map[string]int{"/usr/bin/kavach live host x.yaml": 1, "kavach live host": 1, "./ledger": 3} {
		if n := hostParallelism("./old", bin); n != want {
			t.Errorf("hostParallelism(%q) = %d, want %d", bin, n, want)
		}
	}
	t.Setenv("KAVACH_STEP_TIMEOUT", "soon")
	if code, _, errs := runCLI(t, "version"); code != exitUsage || !strings.Contains(errs, "KAVACH_STEP_TIMEOUT") {
		t.Errorf("a bad KAVACH_STEP_TIMEOUT: exit %d: %s", code, errs)
	}
}
