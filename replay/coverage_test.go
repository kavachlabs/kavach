package replay_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func TestParseGoTextfmtSample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "coverage", "sample.textfmt"))
	if err != nil {
		t.Fatalf("read sample.textfmt: %v", err)
	}
	prof, err := replay.ParseGoTextfmt(raw)
	if err != nil {
		t.Fatalf("ParseGoTextfmt: %v", err)
	}
	if prof.Mode != replay.CoverageModeGo {
		t.Fatalf("mode = %q, want go", prof.Mode)
	}
	wantIncluded := map[string]uint32{
		"github.com/example/ledger/handler.go:10.2,12.16": 1,
		"github.com/example/ledger/handler.go:13.3,15.1":  0,
		"github.com/example/ledger/handler.go:20.2,22.10": 1,
		"github.com/example/ledger/validate.go:5.2,7.12":  0,
		"github.com/example/ledger/validate.go:8.3,10.1":  0,
	}
	if len(prof.Blocks) != len(wantIncluded) {
		t.Fatalf("got %d blocks %v, want %d blocks %v", len(prof.Blocks), prof.Blocks, len(wantIncluded), wantIncluded)
	}
	for id, wantHits := range wantIncluded {
		if got, ok := prof.Blocks[id]; !ok || got != wantHits {
			t.Errorf("block %q = (%d, %v), want (%d, true)", id, got, ok, wantHits)
		}
	}

	c, err := replay.NewCoverageCollector(replay.CoverageModeGo, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	if nov := c.Novelty(prof); nov != 2 {
		t.Fatalf("first Novelty = %d, want 2", nov)
	}
	if nov := c.Novelty(prof); nov != 0 {
		t.Fatalf("repeat Novelty = %d, want 0", nov)
	}
	sum := c.Summary()
	if sum.Mode != replay.CoverageModeGo || sum.BlocksTotal != 5 || sum.BlocksCovered != 2 || sum.Pct != 40 {
		t.Fatalf("unexpected Summary: %+v", sum)
	}
	unc := c.Uncovered(10)
	if len(unc) != 2 {
		t.Fatalf("Uncovered len = %d, want 2 (%+v)", len(unc), unc)
	}
	if unc[0].File != "github.com/example/ledger/validate.go" || unc[0].Blocks != 2 {
		t.Fatalf("unc[0] = %+v, want validate.go with 2 uncovered blocks", unc[0])
	}
	if unc[1].File != "github.com/example/ledger/handler.go" || unc[1].Blocks != 1 {
		t.Fatalf("unc[1] = %+v, want handler.go with 1 uncovered block", unc[1])
	}
}

func TestParseV8CoverageSample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "coverage", "sample-v8.json"))
	if err != nil {
		t.Fatalf("read sample-v8.json: %v", err)
	}
	prof, err := replay.ParseV8Coverage(raw)
	if err != nil {
		t.Fatalf("ParseV8Coverage: %v", err)
	}
	if prof.Mode != replay.CoverageModeNode {
		t.Fatalf("mode = %q, want node", prof.Mode)
	}
	wantBlocks := map[string]uint32{
		"file:///app/src/ledger.js#handle@50-450":  2,
		"file:///app/src/ledger.js#handle@180-260": 0,
		"file:///app/src/ledger.js#post@460-620":   2,
		"file:///app/src/ledger.js#reject@630-780": 0,
		"file:///app/src/ledger.js#reject@700-760": 0,
	}
	if len(prof.Blocks) != len(wantBlocks) {
		t.Fatalf("got %d blocks %v, want %d", len(prof.Blocks), prof.Blocks, len(wantBlocks))
	}
	for id, wantHits := range wantBlocks {
		if got, ok := prof.Blocks[id]; !ok || got != wantHits {
			t.Errorf("block %q = (%d, %v), want (%d, true)", id, got, ok, wantHits)
		}
	}

	c, err := replay.NewCoverageCollector(replay.CoverageModeNode, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	if nov := c.Novelty(prof); nov != 2 {
		t.Fatalf("first Novelty = %d, want 2", nov)
	}
	if nov := c.Novelty(prof); nov != 0 {
		t.Fatalf("repeat Novelty = %d, want 0", nov)
	}
	unc := c.Uncovered(10)
	if len(unc) != 2 {
		t.Fatalf("Uncovered len = %d, want 2 (%+v)", len(unc), unc)
	}
	if unc[0].File != "/app/src/ledger.js" || unc[0].Func != "reject" || unc[0].Blocks != 2 {
		t.Fatalf("unc[0] = %+v, want reject in /app/src/ledger.js with 2 blocks", unc[0])
	}
	if unc[1].File != "/app/src/ledger.js" || unc[1].Func != "handle" || unc[1].Blocks != 1 {
		t.Fatalf("unc[1] = %+v, want handle in /app/src/ledger.js with 1 block", unc[1])
	}

	// Simulate a second V8 run where handle's 180-260 branch was executed and
	// merged into handle's outer 50-450 range.
	prof2Raw := []byte(`{
	  "result": [{
	    "scriptId": "5",
	    "url": "file:///app/src/ledger.js",
	    "functions": [
	      {"functionName": "handle", "ranges": [{"startOffset": 50, "endOffset": 450, "count": 1}], "isBlockCoverage": true},
	      {"functionName": "post", "ranges": [{"startOffset": 460, "endOffset": 620, "count": 1}], "isBlockCoverage": true},
	      {"functionName": "reject", "ranges": [{"startOffset": 630, "endOffset": 780, "count": 0}, {"startOffset": 700, "endOffset": 760, "count": 0}], "isBlockCoverage": false}
	    ]
	  }]
	}`)
	prof2, err := replay.ParseV8Coverage(prof2Raw)
	if err != nil {
		t.Fatalf("ParseV8Coverage prof2: %v", err)
	}
	if nov := c.Novelty(prof2); nov != 1 {
		t.Fatalf("merged-branch Novelty = %d, want 1", nov)
	}
	sum := c.Summary()
	if sum.BlocksTotal != 5 || sum.BlocksCovered != 3 || sum.Pct != 60 {
		t.Fatalf("Summary after prof2 = %+v, want 3/5 (60%%)", sum)
	}
}

func buildLedgerBinary(t *testing.T, withCover bool) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ledger-host")
	args := []string{"build"}
	if withCover {
		args = append(args, "-cover")
	}
	args = append(args, "-o", bin, ".")
	cmd := exec.Command("go", args...)
	cmd.Dir = filepath.Join("..", "examples", "ledger", "sdk")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %v: %v\n%s", args, err, out)
	}
	return bin
}

func TestCoverageCollector_GoLedger(t *testing.T) {
	bin := buildLedgerBinary(t, true)
	j, err := journal.ReadFile(filepath.Join("..", "examples", "ledger", "testdata", "null-amount.kavach"))
	if err != nil {
		t.Fatalf("ReadFile null-amount.kavach: %v", err)
	}

	c, err := replay.NewCoverageCollector(replay.CoverageModeGo, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	fn := c.ReplayFunc(bin, replay.Options{})

	res1, err := fn(j)
	if err != nil {
		t.Fatalf("ReplayFunc run 1: %v", err)
	}
	if res1.Status != replay.StatusStillFailing {
		t.Fatalf("run 1 status = %q, want still_failing", res1.Status)
	}
	if res1.Coverage == nil || len(res1.Coverage.Blocks) == 0 {
		t.Fatalf("expected non-empty Go CoverageProfile, got %+v", res1.Coverage)
	}
	if res1.Coverage.Mode != replay.CoverageModeGo {
		t.Fatalf("profile mode = %q, want go", res1.Coverage.Mode)
	}
	// Verify ReplayFunc does not serialize Coverage into Result JSON.
	rawJSON, err := json.Marshal(res1)
	if err != nil {
		t.Fatalf("marshal res1: %v", err)
	}
	if strings.Contains(string(rawJSON), `"Coverage"`) || strings.Contains(string(rawJSON), `"coverage"`) {
		t.Fatalf("Result JSON unexpectedly contains Coverage: %s", rawJSON)
	}

	nov1 := c.Novelty(res1.Coverage)
	if nov1 <= 0 {
		t.Fatalf("first Novelty = %d, want > 0", nov1)
	}

	res2, err := fn(j)
	if err != nil {
		t.Fatalf("ReplayFunc run 2: %v", err)
	}
	nov2 := c.Novelty(res2.Coverage)
	if nov2 != 0 {
		t.Fatalf("second identical run Novelty = %d, want 0", nov2)
	}

	if warns := c.Warnings(); len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}

	sum := c.Summary()
	if sum.Mode != replay.CoverageModeGo || sum.BlocksTotal == 0 || sum.BlocksCovered == 0 || sum.Pct <= 0 {
		t.Fatalf("unexpected Summary: %+v", sum)
	}

	unc := c.Uncovered(20)
	if len(unc) == 0 {
		t.Fatal("expected non-empty Uncovered list")
	}
	foundLedgerHandler := false
	for _, u := range unc {
		if strings.Contains(u.File, "/sdk/go/") || strings.Contains(u.File, "/internal/") || strings.Contains(u.File, "/journal/") {
			t.Errorf("SDK package leaked into Uncovered: %+v", u)
		}
		if strings.HasSuffix(u.File, "examples/ledger/sdk/ledger.go") &&
			(strings.Contains(u.Func, "Handle") || strings.Contains(u.Func, "Snapshot") || strings.Contains(u.Func, "Restore")) {
			foundLedgerHandler = true
		}
	}
	if !foundLedgerHandler {
		t.Fatalf("Uncovered did not list ledger handler functions: %+v", unc)
	}
}

func TestCoverageCollector_GoAutoAndConcurrent(t *testing.T) {
	bin := buildLedgerBinary(t, true)
	j, err := journal.ReadFile(filepath.Join("..", "examples", "ledger", "testdata", "null-amount.kavach"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	c, err := replay.NewCoverageCollector(replay.CoverageModeAuto, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	fn := c.ReplayFunc(bin, replay.Options{})

	const n = 4
	results := make([]*replay.Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = fn(j)
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent run %d failed: %v", i, errs[i])
		}
		nov := c.Novelty(results[i].Coverage)
		if i == 0 && nov <= 0 {
			t.Fatalf("run 0 Novelty = %d, want > 0", nov)
		}
		if i > 0 && nov != 0 {
			t.Fatalf("run %d Novelty = %d, want 0", i, nov)
		}
	}
	if sum := c.Summary(); sum.Mode != replay.CoverageModeGo {
		t.Fatalf("auto Summary mode = %q, want go", sum.Mode)
	}
}

func TestCoverageCollector_MissingAndErrors(t *testing.T) {
	// Missing/empty profiles passed directly to Novelty must not crash and
	// must surface a single warning.
	c0, err := replay.NewCoverageCollector(replay.CoverageModeAuto, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	if nov := c0.Novelty(nil); nov != 0 {
		t.Fatalf("Novelty(nil) = %d, want 0", nov)
	}
	if nov := c0.Novelty(&replay.CoverageProfile{}); nov != 0 {
		t.Fatalf("Novelty(empty) = %d, want 0", nov)
	}
	if warns := c0.Warnings(); len(warns) != 1 {
		t.Fatalf("Warnings len = %d (%v), want 1", len(warns), warns)
	}

	// Binary built without -cover produces empty coverage output and one warning.
	plainBin := buildLedgerBinary(t, false)
	j, err := journal.ReadFile(filepath.Join("..", "examples", "ledger", "testdata", "null-amount.kavach"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	c1, err := replay.NewCoverageCollector(replay.CoverageModeGo, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	fn1 := c1.ReplayFunc(plainBin, replay.Options{})
	res1, err := fn1(j)
	if err != nil {
		t.Fatalf("plain binary ReplayFunc: %v", err)
	}
	if nov := c1.Novelty(res1.Coverage); nov != 0 {
		t.Fatalf("plain binary Novelty = %d, want 0", nov)
	}
	res2, err := fn1(j)
	if err != nil {
		t.Fatalf("plain binary ReplayFunc 2: %v", err)
	}
	if nov := c1.Novelty(res2.Coverage); nov != 0 {
		t.Fatalf("plain binary Novelty 2 = %d, want 0", nov)
	}
	if warns := c1.Warnings(); len(warns) != 1 {
		t.Fatalf("plain binary Warnings len = %d (%v), want 1", len(warns), warns)
	}

	// Invalid mode rejected.
	if _, err := replay.NewCoverageCollector("python", t.TempDir()); err == nil {
		t.Fatal("expected error for invalid CoverageMode")
	}

	// Missing go executable on PATH returns a clear error.
	c2, err := replay.NewCoverageCollector(replay.CoverageModeGo, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	t.Setenv("PATH", "")
	if _, err := c2.ReplayFunc(plainBin, replay.Options{})(j); err == nil || !strings.Contains(err.Error(), "go") {
		t.Fatalf("expected clear missing-go error, got %v", err)
	}
}

func requireNode22(t *testing.T) string {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH: %v", err)
	}
	out, err := exec.Command(nodeBin, "-p", "process.versions.node.split('.')[0]").Output()
	if err != nil {
		t.Skipf("failed to probe node version: %v", err)
	}
	major, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || major < 22 {
		t.Skipf("node >= 22 required for NODE_V8_COVERAGE (got %q)", strings.TrimSpace(string(out)))
	}
	return nodeBin
}

func TestCoverageCollector_NodeLedger(t *testing.T) {
	nodeBin := requireNode22(t)
	mainJS := filepath.Join("..", "sdk", "typescript", "dist", "examples", "ledger", "main.js")
	if _, err := os.Stat(mainJS); err != nil {
		t.Skipf("TS ledger port not built at %s (%v)", mainJS, err)
	}

	j, err := journal.ReadFile(filepath.Join("..", "examples", "ledger", "testdata", "null-amount.kavach"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	c, err := replay.NewCoverageCollector(replay.CoverageModeNode, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	fn := c.ReplayFunc(strconv.Quote(nodeBin)+" "+strconv.Quote(mainJS), replay.Options{})

	res1, err := fn(j)
	if err != nil {
		t.Fatalf("TS ledger ReplayFunc 1: %v", err)
	}
	if res1.Coverage == nil || len(res1.Coverage.Blocks) == 0 {
		t.Fatalf("expected non-empty Node CoverageProfile, got %+v", res1.Coverage)
	}
	if nov1 := c.Novelty(res1.Coverage); nov1 <= 0 {
		t.Fatalf("first Node Novelty = %d, want > 0", nov1)
	}

	res2, err := fn(j)
	if err != nil {
		t.Fatalf("TS ledger ReplayFunc 2: %v", err)
	}
	if nov2 := c.Novelty(res2.Coverage); nov2 != 0 {
		t.Fatalf("second identical Node Novelty = %d, want 0", nov2)
	}

	unc := c.Uncovered(20)
	if len(unc) == 0 {
		t.Fatal("expected non-empty Node Uncovered list")
	}
	foundLedgerJS := false
	for _, u := range unc {
		if strings.Contains(u.File, "node_modules") || strings.HasPrefix(u.File, "node:") {
			t.Errorf("excluded Node path leaked into Uncovered: %+v", u)
		}
		if strings.HasSuffix(u.File, filepath.Join("examples", "ledger", "ledger.js")) && u.Line > 0 {
			foundLedgerJS = true
		}
	}
	if !foundLedgerJS {
		t.Fatalf("Uncovered did not list ledger.js functions with line numbers: %+v", unc)
	}
}

func TestCoverageCollector_NodeSelfContained(t *testing.T) {
	nodeBin := requireNode22(t)
	dir := t.TempDir()
	hostPath := filepath.Join(dir, "host.mjs")
	// Keep line numbers predictable so we can assert offset->line mapping.
	script := strings.Join([]string{
		`import { readSync, writeSync } from "node:fs";`,
		`function send(obj) { writeSync(1, JSON.stringify(obj) + "\n"); }`,
		`function readLine() {`,
		`  let buf = "";`,
		`  const ch = Buffer.alloc(1);`,
		`  for (;;) {`,
		`    const n = readSync(0, ch, 0, 1, null);`,
		`    if (n === 0) return buf || null;`,
		`    const c = ch.toString("utf8");`,
		`    if (c === "\n") return buf;`,
		`    buf += c;`,
		`  }`,
		`}`,
		`function branchA() { return "a"; }`,
		`function branchB() { return "b"; }`,
		`function neverCalled() {`,
		`  const x = 42;`,
		`  return x + 1;`,
		`}`,
		`const hello = JSON.parse(readLine());`,
		`if (hello.t !== "hello") process.exit(1);`,
		`send({ t: "ready", protocol: 1, sdk: "test-node/1.0", invariants: [] });`,
		`for (;;) {`,
		`  const line = readLine();`,
		`  if (line === null) break;`,
		`  const m = JSON.parse(line);`,
		`  if (m.t === "end") break;`,
		`  if (m.t === "step") {`,
		`    const payload = JSON.parse(Buffer.from(m.data, "base64").toString("utf8"));`,
		`    const val = payload.cmd === "a" ? branchA() : branchB();`,
		`    send({ t: "emit", sink: "out", data: Buffer.from(val).toString("base64"), scope: "remote" });`,
		`    send({ t: "done", outcome: "ok" });`,
		`  }`,
		`}`,
		`process.exit(0);`,
	}, "\n") + "\n"
	if err := os.WriteFile(hostPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write host.mjs: %v", err)
	}

	makeJournal := func(cmd, out string) *journal.Journal {
		inBytes := []byte(`{"cmd":"` + cmd + `"}`)
		j := hostJournal(nil,
			journal.Record{Type: journal.TypeInput, Source: "test", Position: "1", Data: inBytes},
			journal.Record{Type: journal.TypeOutput, Sink: "out", Data: []byte(out)},
		)
		return j
	}
	jA := makeJournal("a", "a")
	jB := makeJournal("b", "b")

	c, err := replay.NewCoverageCollector(replay.CoverageModeAuto, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	fn := c.ReplayFunc(strconv.Quote(nodeBin)+" "+strconv.Quote(hostPath), replay.Options{})

	res1, err := fn(jA)
	if err != nil {
		t.Fatalf("run 1 (a): %v", err)
	}
	if !res1.Passed() {
		t.Fatalf("run 1 status = %v, want ok", res1)
	}
	if res1.Coverage == nil || res1.Coverage.Mode != replay.CoverageModeNode {
		t.Fatalf("auto mode = %+v, want node", res1.Coverage)
	}
	if nov1 := c.Novelty(res1.Coverage); nov1 <= 0 {
		t.Fatalf("nov1 = %d, want > 0", nov1)
	}
	// Verify every block ID uses <url>#<func>@<start>-<end>.
	for id := range res1.Coverage.Blocks {
		if !strings.HasPrefix(id, "file://") || !strings.Contains(id, "#") || !strings.Contains(id, "@") {
			t.Fatalf("unexpected Node block ID format: %q", id)
		}
		if _ = base64.StdEncoding; strings.HasPrefix(id, "node:") {
			t.Fatalf("node: internal leaked into Blocks: %q", id)
		}
	}

	res2, err := fn(jA)
	if err != nil {
		t.Fatalf("run 2 (a): %v", err)
	}
	if nov2 := c.Novelty(res2.Coverage); nov2 != 0 {
		t.Fatalf("identical run nov2 = %d, want 0", nov2)
	}

	res3, err := fn(jB)
	if err != nil {
		t.Fatalf("run 3 (b): %v", err)
	}
	if nov3 := c.Novelty(res3.Coverage); nov3 <= 0 {
		t.Fatalf("new branch (b) nov3 = %d, want > 0", nov3)
	}

	resolvedHostPath, err := filepath.EvalSymlinks(hostPath)
	if err != nil {
		resolvedHostPath = hostPath
	}
	unc := c.Uncovered(10)
	foundNeverCalled := false
	for _, u := range unc {
		if u.File == resolvedHostPath && u.Func == "neverCalled" {
			foundNeverCalled = true
			if u.Line != 16 {
				t.Errorf("neverCalled Line = %d, want 16", u.Line)
			}
		}
	}
	if !foundNeverCalled {
		t.Fatalf("Uncovered did not include neverCalled in %s: %+v", resolvedHostPath, unc)
	}
	if unc1 := c.Uncovered(1); len(unc1) != 1 {
		t.Fatalf("Uncovered(1) len = %d, want 1", len(unc1))
	}
	if sum := c.Summary(); sum.Mode != replay.CoverageModeNode || sum.BlocksTotal == 0 || sum.BlocksCovered == 0 {
		t.Fatalf("unexpected auto/node Summary: %+v", sum)
	}
}

func TestCoverageCollector_EdgeCases(t *testing.T) {
	// Nested non-existent workDir is created automatically.
	c, err := replay.NewCoverageCollector(replay.CoverageModeAuto, filepath.Join(t.TempDir(), "nested", "cov"))
	if err != nil {
		t.Fatalf("NewCoverageCollector nested workDir: %v", err)
	}
	if sum := c.Summary(); sum.Mode != replay.CoverageModeAuto || sum.BlocksTotal != 0 || sum.Pct != 0 {
		t.Fatalf("initial Summary = %+v", sum)
	}

	// Malformed parser inputs return clear errors.
	if _, err := replay.ParseGoTextfmt([]byte("not-a-valid-line\n")); err == nil {
		t.Fatal("expected error for malformed textfmt")
	}
	if _, err := replay.ParseV8Coverage([]byte("{invalid-json")); err == nil {
		t.Fatal("expected error for malformed V8 JSON")
	}

	// Malformed Node coverage-*.json in runDir does not crash and yields 0 novelty + warning.
	shBin, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("sh not on PATH: %v", err)
	}
	dir := t.TempDir()
	badHost := filepath.Join(dir, "bad.sh")
	script := `#!/bin/sh
IFS= read -r _
printf '{"t":"ready","protocol":1,"sdk":"sh/1","invariants":[]}\n'
IFS= read -r _
printf '{corrupt' > "$NODE_V8_COVERAGE/coverage-bad.json"
exit 0
`
	if err := os.WriteFile(badHost, []byte(script), 0o755); err != nil {
		t.Fatalf("write bad.sh: %v", err)
	}
	j := hostJournal(nil)
	cNode, err := replay.NewCoverageCollector(replay.CoverageModeNode, t.TempDir())
	if err != nil {
		t.Fatalf("NewCoverageCollector: %v", err)
	}
	res, err := cNode.ReplayFunc(strconv.Quote(shBin)+" "+strconv.Quote(badHost), replay.Options{})(j)
	if err != nil {
		t.Fatalf("ReplayFunc bad.sh: %v", err)
	}
	if nov := cNode.Novelty(res.Coverage); nov != 0 {
		t.Fatalf("Novelty on corrupt V8 = %d, want 0", nov)
	}
	if len(cNode.Warnings()) == 0 {
		t.Fatal("expected warning for corrupt V8 JSON")
	}
}
