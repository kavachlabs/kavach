package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/compose"
	"github.com/kavachlabs/kavach/internal/kreport"
)

// A workload that dies without faults must be told apart from a failed check,
// in every output, and must not look like a pass.
func TestComposeCLIReportsInconclusiveRuns(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "compose.yaml"), []byte("services:\n  api:\n    image: nginx:alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := runCLI(t, "compose", "init", "--dir", work, "--json"); code != exitPass {
		t.Fatalf("init exit %d:\n%s%s", code, out, errs)
	}
	if err := os.WriteFile(filepath.Join(work, ".kavach/workload/serial_01.sh"), []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	drv := compose.NewMockDriver("api")
	run := func(cmd func(ui, []string, *bytes.Buffer) int, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if code := cmd(newUI(&out, true), append([]string{"--dir", work}, args...), &out); code != exitFail {
			t.Fatalf("exit %d, want %d:\n%s", code, exitFail, out.String())
		}
		return out.String()
	}
	runCmd := func(u ui, a []string, o *bytes.Buffer) int { return cmdComposeRun(u, a, o, o, drv) }
	explore := func(u ui, a []string, o *bytes.Buffer) int { return cmdComposeExplore(u, a, o, o, drv) }

	if out := run(runCmd); !strings.Contains(out, "INCONCLUSIVE") || strings.Contains(out, "FAIL") {
		t.Errorf("compose run:\n%s", out)
	}
	if out := run(explore); !strings.Contains(out, "0 finding(s) · 1 inconclusive") || !strings.Contains(out, "exit status 7") {
		t.Errorf("compose explore:\n%s", out)
	}
	for _, cmd := range []func(ui, []string, *bytes.Buffer) int{runCmd, explore} {
		raw := run(cmd, "--json")
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		if m["passed"] != false || m["inconclusive"] == nil || m["inconclusive"] == false {
			t.Errorf("json: %s", raw)
		}
		md, err := kreport.Render([]byte(raw), kreport.RenderOptions{Format: kreport.FormatPR})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(md, "INCONCLUSIVE") || strings.Contains(md, "FAILURES FOUND") {
			t.Errorf("report:\n%s", md)
		}
	}
}
