package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
)

// flakyHost writes a host that passes its first `passes` runs and then fails.
func flakyHost(t *testing.T, name string, passes int) string {
	t.Helper()
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	path := filepath.Join(dir, name)
	script := fmt.Sprintf(`#!/bin/sh
read hello; echo '{"t":"ready","protocol":1,"invariants":[],"environment":{}}'
read step
echo x >> %[1]q
if [ "$(wc -l < %[1]q)" -gt %[2]d ]; then
  echo '{"t":"done","outcome":"error","message":"double billed"}'
else
  echo '{"t":"done","outcome":"ok"}'
fi
read end
`, runs, passes)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRepeatReportsIntermittentFailure(t *testing.T) {
	fixture := filepath.Join(t.TempDir(), "flaky.kavach")
	if err := journal.WriteFile(fixture, journal.Meta{Service: "biller", Start: journal.StartGenesis}, []journal.Record{
		{Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Seq: 0},
		{Type: journal.TypeInput, Seq: 1, Source: "kafka:usage", Data: []byte(`{}`)},
	}); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCLI(t, "replay", fixture, "--bin", flakyHost(t, "host", 5), "--repeat", "12")
	if code != exitFail || !strings.Contains(stdout, "failed 7 of 12 runs (5 ok, 7 still_failing@1)") {
		t.Errorf("replay exit = %d, stderr %q, stdout:\n%s", code, stderr, stdout)
	}

	code, stdout, stderr = runCLI(t, "diff", fixture, "--old", flakyHost(t, "old", 100), "--new", flakyHost(t, "new", 5), "--repeat", "12", "--json")
	var rep struct {
		Verdict string `json:"verdict"`
		Repeat  struct{ Runs, Failed int }
	}
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("diff exit %d, stderr %q: %v", code, stderr, err)
	}
	if code != exitFail || rep.Verdict != "still_failing@1" || rep.Repeat.Failed != 7 || rep.Repeat.Runs != 12 {
		t.Errorf("diff exit = %d, report = %+v", code, rep)
	}
}
