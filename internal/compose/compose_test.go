package compose

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

func TestParseComposeSpec(t *testing.T) {
	raw := `
version: "3.9"
name: demo-stack
services:
  db:
    image: postgres:16-alpine
    environment:
      POSTGRES_USER: postgres
      POSTGRES_DB: app
    ports:
      - "127.0.0.1:5432:5432/tcp"
    volumes:
      - pgdata:/var/lib/postgresql/data:rw
      - ./init.sql:/docker-entrypoint-initdb.d/init.sql:ro
    networks:
      - backend
  redis:
    image: redis:7
    ports:
      - "6379:6379"
  api:
    build:
      context: ./cmd/api
    container_name: demo-api
    command: ["./api", "--port", "8080"]
    depends_on:
      db:
        condition: service_healthy
      redis:
        condition: service_started
    ports:
      - target: 8080
        published: 18080
        protocol: tcp
    environment:
      - DATABASE_URL=postgres://postgres@db:5432/app
      - LOG_LEVEL=debug
    volumes:
      - type: bind
        source: ./data
        target: /app/data
        read_only: false
    networks: [frontend, backend]
volumes:
  pgdata: {}
networks:
  frontend: {}
  backend: {}
`
	spec, err := ParseComposeSpec([]byte(raw))
	if err != nil {
		t.Fatalf("ParseComposeSpec failed: %v", err)
	}
	if spec.Name != "demo-stack" || spec.Version != "3.9" {
		t.Fatalf("unexpected header: name=%q version=%q", spec.Name, spec.Version)
	}
	if len(spec.ServiceOrder) != 3 {
		t.Fatalf("expected 3 services, got %v", spec.ServiceOrder)
	}

	db := spec.Services["db"]
	if db.Image != "postgres:16-alpine" {
		t.Fatalf("db image = %q", db.Image)
	}
	if len(db.Ports) != 1 || db.Ports[0].HostIP != "127.0.0.1" || db.Ports[0].Published != 5432 || db.Ports[0].Target != 5432 {
		t.Fatalf("unexpected db ports: %+v", db.Ports)
	}
	if len(db.Volumes) != 2 || db.Volumes[1].Type != "bind" || !db.Volumes[1].ReadOnly {
		t.Fatalf("unexpected db volumes: %+v", db.Volumes)
	}
	if db.Environment["POSTGRES_DB"] != "app" {
		t.Fatalf("unexpected db env: %+v", db.Environment)
	}

	api := spec.Services["api"]
	if api.Build != "./cmd/api" || api.ContainerName != "demo-api" {
		t.Fatalf("unexpected api build/container: %+v", api)
	}
	if len(api.Command) != 3 || api.Command[0] != "./api" {
		t.Fatalf("unexpected api command: %+v", api.Command)
	}
	if len(api.DependsOn) != 2 || api.DependsOn[0].Service != "db" || api.DependsOn[0].Condition != "service_healthy" {
		t.Fatalf("unexpected api depends_on: %+v", api.DependsOn)
	}
	if len(api.Ports) != 1 || api.Ports[0].Published != 18080 || api.Ports[0].Target != 8080 {
		t.Fatalf("unexpected api ports: %+v", api.Ports)
	}
	if api.Environment["DATABASE_URL"] != "postgres://postgres@db:5432/app" {
		t.Fatalf("unexpected api env: %+v", api.Environment)
	}
	if len(api.Networks) != 2 || api.Networks[0] != "frontend" || api.Networks[1] != "backend" {
		t.Fatalf("unexpected api networks: %+v", api.Networks)
	}
}

func TestInitAndConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	composePath := filepath.Join(dir, "compose.yaml")
	composeYAML := `
name: orders
services:
  postgres:
    image: postgres:16
    ports: ["5432:5432"]
  api:
    image: example/orders-api:latest
    ports: ["8080:8080"]
    depends_on: [postgres]
    volumes:
      - ./state:/var/lib/orders
`
	if err := os.WriteFile(composePath, []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Init(dir, "", true)
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if res.ComposeFile != "compose.yaml" {
		t.Fatalf("ComposeFile = %q, want compose.yaml", res.ComposeFile)
	}
	if _, err := os.Stat(res.ConfigPath); err != nil {
		t.Fatalf("missing config file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res.WorkloadDir, "serial_01_smoke.sh")); err != nil {
		t.Fatalf("missing starter workload script: %v", err)
	}
	if _, err := os.Stat(filepath.Join(res.ChecksDir, "eventually_01_ready.sh")); err != nil {
		t.Fatalf("missing starter check script: %v", err)
	}

	loaded, err := LoadComposeConfig(res.ConfigPath)
	if err != nil {
		t.Fatalf("LoadComposeConfig failed: %v", err)
	}
	if loaded.ProjectName != "orders" || loaded.Checks.SQLService != "postgres" {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}
	if len(loaded.Proxies) != 1 || loaded.Proxies[0].Service != "api" {
		t.Fatalf("expected auto proxy for api, got %+v", loaded.Proxies)
	}
}

func TestScheduleParseSerializeAndGenerate(t *testing.T) {
	line := "seed=42 | kill=redis@3+2 term=api@5+1 pause=worker@4~2000ms partition=db/api@2-5 proxy=api:timeout@4 corrupt=db@6:flip"
	sched, err := ParseSchedule(line)
	if err != nil {
		t.Fatalf("ParseSchedule failed: %v", err)
	}
	if sched.Seed != 42 || len(sched.Actions) != 6 {
		t.Fatalf("unexpected parsed schedule: %+v", sched)
	}
	if got := sched.String(); got != line {
		t.Fatalf("round-trip mismatch:\n got: %s\nwant: %s", got, line)
	}

	// Extra proxy and corrupt variants.
	extra := "seed=7 | proxy=api:status=503|409@2+3 proxy=api:delay=150ms@4 proxy=api:duplicate@5 proxy=api:reorder@6 proxy=api:reset@7 corrupt=db@8:zero corrupt=db@9:trunc"
	sched2, err := ParseSchedule(extra)
	if err != nil {
		t.Fatalf("ParseSchedule(extra) failed: %v", err)
	}
	if got := sched2.String(); got != extra {
		t.Fatalf("extra round-trip mismatch:\n got: %s\nwant: %s", got, extra)
	}

	for _, bad := range []string{"", "noseed=1", "seed=abc", "seed=1 | unknown=api@1", "seed=1 | pause=api@1", "seed=1 | proxy=api:bogus@1", "seed=1 | corrupt=db@1:badmode"} {
		if _, err := ParseSchedule(bad); err == nil {
			t.Fatalf("expected error parsing invalid schedule %q", bad)
		}
	}

	cfg := &ComposeConfig{
		Services: []ServiceTarget{
			{Name: "api", Faultable: true, Ports: []int{8080}},
			{Name: "db", Faultable: true, Volumes: []string{"/tmp/dbdata"}},
			{Name: "redis", Faultable: true},
		},
		Proxies: []ProxyConfig{
			{Name: "api-proxy", Service: "api", Mode: "http", ListenAddr: "127.0.0.1:0", TargetAddr: "127.0.0.1:8080"},
		},
		Workload: WorkloadConfig{Steps: 6},
		Explore:  ExploreConfig{MaxFaults: 4},
	}

	g1 := GenerateSchedule(cfg, 99, nil)
	g2 := GenerateSchedule(cfg, 99, nil)
	if g1.String() != g2.String() {
		t.Fatalf("non-deterministic GenerateSchedule: %q vs %q", g1.String(), g2.String())
	}
	if len(g1.Actions) == 0 {
		t.Fatal("expected generated actions")
	}

	// Exclude kill, term, corrupt across many seeds.
	for s := int64(1); s <= 20; s++ {
		gs := GenerateSchedule(cfg, s, []string{"kill", "term", "corrupt"})
		for _, a := range gs.Actions {
			if a.Kind == KindKill || a.Kind == KindTerm || a.Kind == KindCorrupt {
				t.Fatalf("seed %d produced excluded kind %s", s, a.Kind)
			}
		}
	}
}

func TestFaultProxyHTTPAndCapsuleCapture(t *testing.T) {
	var mu sync.Mutex
	var upstreamLog []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		upstreamLog = append(upstreamLog, fmt.Sprintf("%s %s %s", r.Method, r.URL.Path, string(body)))
		mu.Unlock()
		w.Header().Set("X-Upstream", "ok")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "ok:%s", r.URL.Path)
	}))
	defer upstream.Close()

	capsulePath := filepath.Join(t.TempDir(), "proxy.kavach")
	proxy, err := NewFaultProxy(ProxyOptions{
		Name:            "api-proxy",
		Service:         "api",
		Mode:            "http",
		ListenAddr:      "127.0.0.1:0",
		TargetAddr:      upstream.URL,
		CapturePath:     capsulePath,
		TimeoutDuration: 120 * time.Millisecond,
		ReorderWait:     300 * time.Millisecond,
		Rules: []ProxyFaultRule{
			{AtStep: 1, Count: 1, Spec: "delay=40ms"},
			{AtStep: 2, Count: 2, Spec: "status=503|409"},
			{AtStep: 4, Count: 1, Spec: "duplicate"},
			{AtStep: 5, Count: 1, Spec: "reset"},
			{AtStep: 6, Count: 1, Spec: "timeout"},
			{AtStep: 7, Count: 1, Spec: "reorder"},
		},
	})
	if err != nil {
		t.Fatalf("NewFaultProxy failed: %v", err)
	}

	client := &http.Client{Timeout: 500 * time.Millisecond}

	// Step 1: delay=40ms
	t0 := time.Now()
	resp, err := client.Get(proxy.URL() + "/step1")
	if err != nil {
		t.Fatalf("step 1 failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || time.Since(t0) < 35*time.Millisecond {
		t.Fatalf("step 1 unexpected status=%d elapsed=%s", resp.StatusCode, time.Since(t0))
	}

	// Step 2 & 3: status=503|409 rotation
	r2, err := client.Get(proxy.URL() + "/step2")
	if err != nil {
		t.Fatalf("step 2 err: %v", err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != 503 {
		t.Fatalf("step 2 status = %d, want 503", r2.StatusCode)
	}
	r3, err := client.Get(proxy.URL() + "/step3")
	if err != nil {
		t.Fatalf("step 3 err: %v", err)
	}
	_ = r3.Body.Close()
	if r3.StatusCode != 409 {
		t.Fatalf("step 3 status = %d, want 409", r3.StatusCode)
	}

	// Step 4: duplicate
	r4, err := client.Post(proxy.URL()+"/step4", "text/plain", strings.NewReader("tx=4"))
	if err != nil {
		t.Fatalf("step 4 err: %v", err)
	}
	_ = r4.Body.Close()
	if r4.StatusCode != 200 {
		t.Fatalf("step 4 status = %d, want 200", r4.StatusCode)
	}

	// Step 5: reset (POST with body is non-idempotent so http.Client does not silently auto-retry)
	r5, err := client.Post(proxy.URL()+"/step5", "text/plain", strings.NewReader("tx=5"))
	if err == nil {
		_ = r5.Body.Close()
		t.Fatalf("step 5 expected reset error, got status %d", r5.StatusCode)
	}

	// Step 6: timeout
	shortClient := &http.Client{Timeout: 60 * time.Millisecond}
	r6, err := shortClient.Get(proxy.URL() + "/step6")
	if err == nil {
		_ = r6.Body.Close()
		t.Fatalf("step 6 expected timeout error, got status %d", r6.StatusCode)
	}

	// Step 7 & 8: reorder -> step 7 arrives first, held until step 8 completes at upstream.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp7, err7 := client.Get(proxy.URL() + "/step7-first")
		if err7 == nil {
			_ = resp7.Body.Close()
		}
	}()
	time.Sleep(25 * time.Millisecond)
	r8, err := client.Get(proxy.URL() + "/step8-second")
	if err != nil {
		t.Fatalf("step 8 err: %v", err)
	}
	_ = r8.Body.Close()
	wg.Wait()

	// Step 9: clean pass-through
	r9, err := client.Get(proxy.URL() + "/step9")
	if err != nil {
		t.Fatalf("step 9 err: %v", err)
	}
	_ = r9.Body.Close()

	if err := proxy.Close(); err != nil {
		t.Fatalf("proxy.Close failed: %v", err)
	}

	mu.Lock()
	logCopy := append([]string(nil), upstreamLog...)
	mu.Unlock()

	// Verify duplicate delivered /step4 twice and reorder delivered /step8-second before /step7-first.
	dupCount := 0
	idx7, idx8 := -1, -1
	for i, entry := range logCopy {
		if strings.Contains(entry, "/step4") {
			dupCount++
		}
		if strings.Contains(entry, "/step7-first") {
			idx7 = i
		}
		if strings.Contains(entry, "/step8-second") {
			idx8 = i
		}
	}
	if dupCount != 2 {
		t.Fatalf("expected /step4 delivered twice, got %d (%v)", dupCount, logCopy)
	}
	if idx8 < 0 || idx7 < 0 || idx8 > idx7 {
		t.Fatalf("expected /step8-second before /step7-first, log=%v", logCopy)
	}

	// Verify .kavach v0.2 capsule round-trip via journal.ReadFile.
	j, err := journal.ReadFile(capsulePath)
	if err != nil {
		t.Fatalf("journal.ReadFile(%s) failed: %v", capsulePath, err)
	}
	if j.Header.Meta.Service != "api" || j.Header.Meta.Start != journal.StartGenesis {
		t.Fatalf("unexpected journal header meta: %+v", j.Header.Meta)
	}
	if len(j.Records) < 1+9*4 {
		t.Fatalf("expected >= 37 records (env + 9*(clock+input+gateway+output)), got %d", len(j.Records))
	}
	if j.Records[0].Type != journal.TypeEnvironment || !j.Records[0].Critical() {
		t.Fatalf("record 0 must be critical TypeEnvironment, got %+v", j.Records[0])
	}
	var sawInput, sawGateway, sawOutput int
	for i, rec := range j.Records {
		if rec.Seq != uint64(i) {
			t.Fatalf("non-contiguous seq at %d: got %d", i, rec.Seq)
		}
		switch rec.Type {
		case journal.TypeInput:
			sawInput++
		case journal.TypeGateway:
			if !rec.Critical() {
				t.Fatalf("gateway record %d missing FlagCritical", i)
			}
			sawGateway++
		case journal.TypeOutput:
			sawOutput++
		}
	}
	if sawInput != 9 || sawGateway != 9 || sawOutput != 9 {
		t.Fatalf("unexpected counts input=%d gateway=%d output=%d", sawInput, sawGateway, sawOutput)
	}
}

func TestFaultProxyTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var received [][]byte
	var recMu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				data, _ := io.ReadAll(conn)
				recMu.Lock()
				received = append(received, data)
				recMu.Unlock()
				_, _ = conn.Write([]byte("ack:" + string(data)))
			}(c)
		}
	}()

	capsulePath := filepath.Join(t.TempDir(), "tcp.kavach")
	proxy, err := NewFaultProxy(ProxyOptions{
		Name:        "redis-proxy",
		Service:     "redis",
		Mode:        "tcp",
		ListenAddr:  "127.0.0.1:0",
		TargetAddr:  ln.Addr().String(),
		CapturePath: capsulePath,
		Rules: []ProxyFaultRule{
			{AtStep: 2, Count: 1, Spec: "duplicate"},
			{AtStep: 3, Count: 1, Spec: "reset"},
		},
	})
	if err != nil {
		t.Fatalf("NewFaultProxy(tcp) failed: %v", err)
	}

	// Conn 1: normal
	c1, err := net.Dial("tcp", proxy.Addr())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c1.Write([]byte("PING"))
	_ = c1.(*net.TCPConn).CloseWrite()
	b1, _ := io.ReadAll(c1)
	_ = c1.Close()
	if string(b1) != "ack:PING" {
		t.Fatalf("conn 1 got %q, want ack:PING", string(b1))
	}

	// Conn 2: duplicate initial chunk
	c2, err := net.Dial("tcp", proxy.Addr())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c2.Write([]byte("INCR"))
	_ = c2.(*net.TCPConn).CloseWrite()
	b2, _ := io.ReadAll(c2)
	_ = c2.Close()
	if string(b2) != "ack:INCRINCR" {
		t.Fatalf("conn 2 got %q, want ack:INCRINCR", string(b2))
	}

	// Conn 3: reset
	c3, err := net.Dial("tcp", proxy.Addr())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c3.Write([]byte("QUIT"))
	b3, _ := io.ReadAll(c3)
	_ = c3.Close()
	if len(b3) != 0 {
		t.Fatalf("conn 3 expected empty/reset, got %q", string(b3))
	}

	if err := proxy.Close(); err != nil {
		t.Fatal(err)
	}

	j, err := journal.ReadFile(capsulePath)
	if err != nil {
		t.Fatalf("ReadFile tcp capsule failed: %v", err)
	}
	if len(j.Records) != 1+3*4 {
		t.Fatalf("expected 13 records, got %d", len(j.Records))
	}
}

func TestCorruptFileModes(t *testing.T) {
	dir := t.TempDir()
	orig := bytes.Repeat([]byte("ABCDEFGH"), 128) // 1024 bytes

	for _, mode := range []CorruptMode{CorruptFlip, CorruptZero, CorruptTrunc} {
		p := filepath.Join(dir, string(mode)+".dat")
		if err := os.WriteFile(p, orig, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := CorruptFile(p, mode, 42); err != nil {
			t.Fatalf("CorruptFile(%s) failed: %v", mode, err)
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(got, orig) {
			t.Fatalf("CorruptFile(%s) made no change", mode)
		}
		if mode == CorruptTrunc && len(got) >= len(orig) {
			t.Fatalf("CorruptTrunc did not shrink file: %d >= %d", len(got), len(orig))
		}
	}
}

func TestWorkloadComposerChecksAndLogScanner(t *testing.T) {
	root := t.TempDir()
	wlDir := filepath.Join(root, "workload")
	chkDir := filepath.Join(root, "checks")
	if err := os.MkdirAll(wlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(chkDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Serial + parallel workload scripts recording ACKED/FAILED/UNKNOWN.
	serialScript := `#!/usr/bin/env bash
set -euo pipefail
echo "op-serial-1" >> "$KAVACH_ACKED"
echo "op-serial-2" >> "$KAVACH_FAILED"
`
	parallelScript := `#!/usr/bin/env bash
set -euo pipefail
echo "op-parallel-1" >> "$KAVACH_UNKNOWN"
`
	if err := os.WriteFile(filepath.Join(wlDir, "serial_01.sh"), []byte(serialScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wlDir, "parallel_01.sh"), []byte(parallelScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// eventually_* check that fails on first attempt and passes on second!
	markerFile := filepath.Join(root, "ready_flag")
	eventuallyScript := fmt.Sprintf(`#!/usr/bin/env bash
# kavach: within=2s poll=30ms
if [ ! -f %q ]; then
  touch %q
  exit 1
fi
exit 0
`, markerFile, markerFile)
	if err := os.WriteFile(filepath.Join(chkDir, "eventually_01_ready.sh"), []byte(eventuallyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// always_* check
	alwaysScript := `#!/usr/bin/env bash
exit 0
`
	if err := os.WriteFile(filepath.Join(chkDir, "always_01_health.sh"), []byte(alwaysScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// final_* check verifying $KAVACH_ACKED/$KAVACH_FAILED/$KAVACH_UNKNOWN
	finalScript := `#!/usr/bin/env bash
set -euo pipefail
grep -q "op-serial-1" "$KAVACH_ACKED"
grep -q "op-serial-2" "$KAVACH_FAILED"
grep -q "op-parallel-1" "$KAVACH_UNKNOWN"
`
	if err := os.WriteFile(filepath.Join(chkDir, "final_01_outcomes.sh"), []byte(finalScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// final_*.sql check
	if err := os.WriteFile(filepath.Join(chkDir, "final_02_balance.sql"), []byte("SELECT id FROM accounts WHERE balance < 0;"), 0o644); err != nil {
		t.Fatal(err)
	}

	driver := NewMockDriver("api", "db")
	var sqlCalled atomic.Bool
	driver.OnExec = func(_ context.Context, svc string, cmd []string) (ExecResult, error) {
		if svc == "db" && len(cmd) > 0 {
			sqlCalled.Store(true)
		}
		return ExecResult{ExitCode: 0, Stdout: ""}, nil
	}

	cfg := &ComposeConfig{
		Services: []ServiceTarget{
			{Name: "api", Faultable: true},
			{Name: "db", Image: "postgres:16", Faultable: true},
		},
		Workload: WorkloadConfig{Dir: wlDir, Steps: 2, Timeout: 5 * time.Second},
		Checks:   ChecksConfig{Dir: chkDir, SQLService: "db", Timeout: 3 * time.Second, PollInterval: 30 * time.Millisecond},
		Explore:  ExploreConfig{RecoveryWait: 10 * time.Millisecond},
	}

	res, err := RunSchedule(context.Background(), cfg, driver, Schedule{Seed: 1}, ExploreOptions{StepInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("RunSchedule failed: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected passing run, got failures: %+v", res.Failures)
	}
	if !sqlCalled.Load() {
		t.Fatal("expected final_02_balance.sql to execute against db")
	}
	if len(res.Outcomes.Acked) != 1 || len(res.Outcomes.Failed) != 1 || len(res.Outcomes.Unknown) != 1 {
		t.Fatalf("unexpected outcomes: %+v", res.Outcomes)
	}

	// Now inject a panic log and verify log scanner catches it.
	driver.AppendLog("api", "INFO starting", "panic: nil pointer dereference")
	res2, err := RunSchedule(context.Background(), cfg, driver, Schedule{Seed: 2}, ExploreOptions{StepInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("RunSchedule(log panic) err: %v", err)
	}
	if res2.Passed || len(res2.Failures) == 0 || res2.Failures[0].Kind != "logs" {
		t.Fatalf("expected logs failure, got %+v", res2)
	}
}

func TestExploreConfirmShrinkAndExportNativeRepro(t *testing.T) {
	// Simulated stateful API server with a real duplicate-request double-debit bug:
	// when POST /debit is duplicated by the proxy without idempotency keys,
	// balance drops below 0 or exceeds total debits!
	var mu sync.Mutex
	balance := 100
	var debitCalls int
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/reset":
			mu.Lock()
			balance = 100
			debitCalls = 0
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/debit":
			mu.Lock()
			balance -= 60
			debitCalls++
			b := balance
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"balance":%d}`, b)
		case "/balance":
			mu.Lock()
			b := balance
			dc := debitCalls
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"balance":%d,"debits":%d}`, b, dc)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer apiSrv.Close()

	driver := NewMockDriver("api", "redis", "db")
	driver.OnOp = func(op DriverOp) error {
		if op.Op == "up" {
			resp, err := http.Post(apiSrv.URL+"/reset", "application/json", nil)
			if err == nil {
				_ = resp.Body.Close()
			}
		}
		return nil
	}

	capsuleDir := filepath.Join(t.TempDir(), "capsules")
	cfg := &ComposeConfig{
		ComposeFile: "compose.yaml",
		ProjectName: "ledger-demo",
		Services: []ServiceTarget{
			{Name: "api", Faultable: true, Ports: []int{8080}, Networks: []string{"appnet"}},
			{Name: "redis", Faultable: true, Networks: []string{"appnet"}},
			{Name: "db", Faultable: true, Volumes: []string{"/var/lib/pgdata"}, Networks: []string{"appnet"}},
		},
		Proxies: []ProxyConfig{
			{
				Name:        "api-proxy",
				Service:     "api",
				Mode:        "http",
				ListenAddr:  "127.0.0.1:0",
				TargetAddr:  apiSrv.URL,
				MatchByStep: true,
			},
		},
		Workload: WorkloadConfig{
			Steps: 4,
			HTTPRequests: []HTTPWorkloadStep{
				{Name: "health", Method: "GET", Path: "/balance", ExpectedStatus: 200},
				{Name: "debit-1", Method: "POST", Path: "/debit", Body: `{"amount":60}`, ExpectedStatus: 200},
				{Name: "check-2", Method: "GET", Path: "/balance", ExpectedStatus: 200},
				{Name: "check-3", Method: "GET", Path: "/balance", ExpectedStatus: 200},
			},
		},
		Explore: ExploreConfig{
			ConfirmRuns:    2,
			Shrink:         true,
			VerifyBaseline: true,
			RecoveryWait:   5 * time.Millisecond,
		},
	}

	// Schedule has 4 faults, only proxy=api:duplicate@2 actually triggers the bug!
	failingSched, err := ParseSchedule("seed=77 | kill=redis@1+1 pause=db@1~20ms proxy=api:duplicate@2 term=redis@3+1")
	if err != nil {
		t.Fatal(err)
	}

	report, err := Explore(context.Background(), cfg, driver, ExploreOptions{
		VerifyBaseline: true,
		ConfirmRuns:    2,
		Shrink:         true,
		CaptureDir:     capsuleDir,
		Schedules:      []Schedule{failingSched},
		CheckFuncs: []NamedCheckFunc{
			{
				Name: "no_double_debit",
				Kind: "final",
				Fn: func(_ context.Context, _ RunEnv) error {
					mu.Lock()
					b := balance
					dc := debitCalls
					mu.Unlock()
					if b < 0 || dc > 1 {
						return fmt.Errorf("double-debit detected: balance=%d debitCalls=%d", b, dc)
					}
					return nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Explore failed: %v", err)
	}
	if !report.BaselinePassed {
		t.Fatalf("expected baseline to pass, failures: %+v", report.BaselineResult.Failures)
	}
	if len(report.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(report.Findings))
	}

	f := report.Findings[0]
	if !f.Confirmed || f.ConfirmSuccesses != 2 || f.ConfirmAttempts != 2 {
		t.Fatalf("expected 2/2 repro confirmation, got %+v", f)
	}
	if len(f.MinimalSchedule.Actions) != 1 || f.MinimalSchedule.Actions[0].Kind != KindProxy || f.MinimalSchedule.Actions[0].ProxyFault != "duplicate" {
		t.Fatalf("expected ddmin to shrink to single proxy:duplicate fault, got %s", f.MinimalSchedule.String())
	}
	if len(f.MinimalResult.CapsulePaths) != 1 {
		t.Fatalf("expected capsule path recorded, got %+v", f.MinimalResult.CapsulePaths)
	}
	if _, err := journal.ReadFile(f.MinimalResult.CapsulePaths[0]); err != nil {
		t.Fatalf("captured finding capsule unreadable: %v", err)
	}

	// Export standalone repro.sh and validate syntax with bash -n.
	reproOutDir := filepath.Join(t.TempDir(), "repro")
	reproPath, err := ExportNativeRepro(reproOutDir, cfg, f)
	if err != nil {
		t.Fatalf("ExportNativeRepro failed: %v", err)
	}
	st, err := os.Stat(reproPath)
	if err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("expected executable repro.sh, stat=%v err=%v", st, err)
	}
	reproBytes, err := os.ReadFile(reproPath)
	if err != nil {
		t.Fatal(err)
	}
	reproText := string(reproBytes)
	if !strings.Contains(reproText, "docker compose") || !strings.Contains(reproText, f.MinimalSchedule.String()) {
		t.Fatalf("repro.sh missing expected docker compose or schedule header:\n%s", reproText)
	}
	if strings.Contains(reproText, "kavach explore") || strings.Contains(reproText, "kavach replay") {
		t.Fatalf("repro.sh must not invoke kavach CLI:\n%s", reproText)
	}
	if bashPath, err := exec.LookPath("bash"); err == nil {
		cmd := exec.Command(bashPath, "-n", reproPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bash -n repro.sh failed: %v\n%s", err, string(out))
		}
	}
}

func TestDockerDriverLive(t *testing.T) {
	if os.Getenv("KAVACH_TEST_DOCKER") != "1" {
		t.Skip("skipping live Docker test (set KAVACH_TEST_DOCKER=1 to enable)")
	}
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "compose.yaml")
	yaml := `
services:
  alpine:
    image: alpine:3.20
    command: ["sleep", "30"]
`
	if err := os.WriteFile(composeFile, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	drv := NewDockerDriver(composeFile, "kavach-live-test", dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := drv.Up(ctx); err != nil {
		t.Fatalf("Up failed: %v", err)
	}
	defer func() { _ = drv.Down(context.Background()) }()
	res, err := drv.Exec(ctx, "alpine", []string{"echo", "hello"})
	if err != nil || strings.TrimSpace(res.Stdout) != "hello" {
		t.Fatalf("Exec failed: res=%+v err=%v", res, err)
	}
	if err := drv.Pause(ctx, "alpine"); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if err := drv.Unpause(ctx, "alpine"); err != nil {
		t.Fatalf("Unpause failed: %v", err)
	}
}

func TestFaultExecutionLifecycleAndEdgeCases(t *testing.T) {
	// 1. Verify MockDriver records all fault lifecycle ops + recoveries + local bind corrupt.
	bindDir := t.TempDir()
	dataFile := filepath.Join(bindDir, "wal.log")
	orig := bytes.Repeat([]byte("WALENTRY"), 32)
	if err := os.WriteFile(dataFile, orig, 0o644); err != nil {
		t.Fatal(err)
	}

	driver := NewMockDriver("api", "redis", "db")
	cfg := &ComposeConfig{
		Services: []ServiceTarget{
			{Name: "api", Faultable: true, Networks: []string{"net1"}},
			{Name: "redis", Faultable: true, Networks: []string{"net1"}},
			{Name: "db", Faultable: true, CorruptDir: bindDir, Networks: []string{"net1"}},
		},
		Workload: WorkloadConfig{Steps: 5},
		Explore:  ExploreConfig{RecoveryWait: 10 * time.Millisecond},
	}

	sched, err := ParseSchedule("seed=11 | kill=redis@1+2 term=api@2+2 pause=api@1~20ms partition=db/api@2-4 corrupt=db@3:flip")
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunSchedule(context.Background(), cfg, driver, sched, ExploreOptions{})
	if err != nil {
		t.Fatalf("RunSchedule failed: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected passing run, got failures: %+v", res.Failures)
	}
	gotBytes, err := os.ReadFile(dataFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(gotBytes, orig) {
		t.Fatal("expected corrupt fault to mutate bind-mounted file")
	}

	ops := driver.SnapshotOps()
	seen := make(map[string]bool)
	for _, op := range ops {
		seen[op.Op] = true
	}
	for _, wantOp := range []string{"up", "kill", "term", "start", "pause", "unpause", "disconnect", "connect", "down"} {
		if !seen[wantOp] {
			t.Fatalf("expected driver op %q in %+v", wantOp, ops)
		}
	}

	// 2. Verify eventually_* timeout, always_* failure, and final_*.sql violation rows.
	chkDir := t.TempDir()
	evFail := "#!/usr/bin/env bash\n# kavach: within=120ms poll=25ms\nexit 1\n"
	if err := os.WriteFile(filepath.Join(chkDir, "eventually_timeout.sh"), []byte(evFail), 0o755); err != nil {
		t.Fatal(err)
	}
	alFail := "#!/usr/bin/env bash\nexit 1\n"
	if err := os.WriteFile(filepath.Join(chkDir, "always_broken.sh"), []byte(alFail), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chkDir, "final_bad.sql"), []byte("SELECT 1;"), 0o644); err != nil {
		t.Fatal(err)
	}

	driver2 := NewMockDriver("db")
	driver2.OnExec = func(_ context.Context, _ string, _ []string) (ExecResult, error) {
		return ExecResult{ExitCode: 0, Stdout: "row_1_violation\n"}, nil
	}
	cfg2 := &ComposeConfig{
		Services: []ServiceTarget{{Name: "db", Image: "postgres:16", Faultable: true}},
		Workload: WorkloadConfig{Steps: 1},
		Checks:   ChecksConfig{Dir: chkDir, SQLService: "db"},
	}
	res2, err := RunSchedule(context.Background(), cfg2, driver2, Schedule{Seed: 1}, ExploreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Passed {
		t.Fatal("expected checks to fail")
	}
	kinds := make(map[string]bool)
	for _, f := range res2.Failures {
		kinds[f.Kind] = true
	}
	for _, wantKind := range []string{"always", "eventually", "sql"} {
		if !kinds[wantKind] {
			t.Fatalf("expected failure kind %q, got %+v", wantKind, res2.Failures)
		}
	}

	// 3. Verify Explore stops when VerifyBaseline fails, and MatchByStep on FaultProxy.
	rep, err := Explore(context.Background(), cfg2, driver2, ExploreOptions{VerifyBaseline: true, Trials: 5})
	if err != nil {
		t.Fatal(err)
	}
	if rep.BaselinePassed || rep.TrialsRun != 0 {
		t.Fatalf("expected BaselinePassed=false and TrialsRun=0, got %+v", rep)
	}
}

func TestFaultProxyMatchByStep(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	proxy, err := NewFaultProxy(ProxyOptions{
		Service:     "api",
		Mode:        "http",
		ListenAddr:  "127.0.0.1:0",
		TargetAddr:  upstream.URL,
		MatchByStep: true,
		Rules:       []ProxyFaultRule{{AtStep: 2, Count: 1, Spec: "status=503"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	proxy.SetStep(1)
	r1, err := http.Get(proxy.URL() + "/a")
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	r2, err := http.Get(proxy.URL() + "/b")
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r1.StatusCode != 200 || r2.StatusCode != 200 {
		t.Fatalf("step 1 requests should pass, got %d, %d", r1.StatusCode, r2.StatusCode)
	}

	proxy.SetStep(2)
	r3, err := http.Get(proxy.URL() + "/c")
	if err != nil {
		t.Fatal(err)
	}
	_ = r3.Body.Close()
	if r3.StatusCode != 503 {
		t.Fatalf("step 2 request expected 503, got %d", r3.StatusCode)
	}
}

func TestParseComposeYAMLAnchorsMergeFlowAndEnvPorts(t *testing.T) {
	raw := `
x-postgres-image: &postgres-image
  image: postgres:16-alpine
  environment:
    POSTGRES_USER: postgres
x-extra-env: &extra-env
  FOO: from-extra
  OVERRIDE: from-extra
x-second-env: &second-env
  FOO: from-second
  SECOND_ONLY: ok

services:
  db:
    <<: *postgres-image
    healthcheck:
      test:
        [
          "CMD-SHELL",
          "pg_isready -U postgres",
        ]
    ports:
      - "${PG_PORT:-5432}:5432"
  api:
    image: example/orders:v1
    command:
      ["--port", "8080"]
    environment:
      <<: [*extra-env, *second-env]
      OVERRIDE: explicit-wins
    ports:
      - "${UNSET_NO_DEFAULT}:8080"
  pgbouncer:
    image: bitnami/pgbouncer:latest
    ports:
      - "6432:6432"
    volumes:
      - ./hack/dev/pgbouncer.ini:/etc/pgbouncer/pgbouncer.ini
      - /var/run/docker.sock:/var/run/docker.sock
      - ./:/app
      - ./readonly:/ro:ro
      - ./data/wal:/var/lib/pgbouncer
`
	spec, err := ParseComposeSpec([]byte(raw))
	if err != nil {
		t.Fatalf("ParseComposeSpec failed: %v", err)
	}
	db := spec.Services["db"]
	if db.Image != "postgres:16-alpine" {
		t.Fatalf("expected merged anchor image on db, got %q", db.Image)
	}
	if len(db.Ports) != 1 || db.Ports[0].Published != 5432 || db.Ports[0].Target != 5432 {
		t.Fatalf("expected ${PG_PORT:-5432}:5432 to resolve to 5432:5432, got %+v", db.Ports)
	}
	api := spec.Services["api"]
	if len(api.Command) != 2 || api.Command[0] != "--port" || api.Command[1] != "8080" {
		t.Fatalf("expected indented flow command to parse, got %v", api.Command)
	}
	if api.Environment["OVERRIDE"] != "explicit-wins" || api.Environment["FOO"] != "from-extra" || api.Environment["SECOND_ONLY"] != "ok" {
		t.Fatalf("unexpected merged env precedence: %+v", api.Environment)
	}
	if len(api.Ports) != 1 || api.Ports[0].Target != 8080 {
		t.Fatalf("expected unresolved env host port still to parse container port 8080, got %+v", api.Ports)
	}

	cfg := buildConfigFromSpec("/tmp/compose.yaml", spec)
	var bouncerSvc ServiceTarget
	for _, s := range cfg.Services {
		if s.Name == "pgbouncer" {
			bouncerSvc = s
		}
	}
	if bouncerSvc.CorruptDir != "./data/wal" {
		t.Fatalf("expected CorruptDir to skip .ini and :ro mounts and pick ./data/wal, got %q", bouncerSvc.CorruptDir)
	}
	for _, p := range cfg.Proxies {
		if p.Service == "pgbouncer" {
			t.Fatalf("expected pgbouncer to be classified as infra image with no HTTP proxy, got %+v", p)
		}
	}
}

func TestRunScheduleExportsComposeEnvAndResolvesBaseDir(t *testing.T) {
	baseDir := t.TempDir()
	wlDir := filepath.Join(baseDir, DefaultWorkloadDir)
	chkDir := filepath.Join(baseDir, DefaultChecksDir)
	if err := os.MkdirAll(wlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(chkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	composeFile := filepath.Join(baseDir, "compose.yaml")
	if err := os.WriteFile(composeFile, []byte("services:\n  redis:\n    image: redis:7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	kavachCfg := filepath.Join(baseDir, DefaultComposeConfig)
	if err := WriteComposeConfig(kavachCfg, &ComposeConfig{
		ComposeFile: "compose.yaml",
		ProjectName: "env-proj",
		Services:    []ServiceTarget{{Name: "redis", Image: "redis:7", Faultable: true}},
		Workload:    WorkloadConfig{Dir: DefaultWorkloadDir, Steps: 1},
		Checks:      ChecksConfig{Dir: DefaultChecksDir},
	}); err != nil {
		t.Fatal(err)
	}

	envOut := filepath.Join(baseDir, "seen-env.txt")
	wlScript := fmt.Sprintf("#!/usr/bin/env bash\nset -euo pipefail\nprintf 'cwd=%%s\\ncf=%%s\\nproj=%%s\\nwd=%%s\\n' \"$PWD\" \"$KAVACH_COMPOSE_FILE\" \"$KAVACH_COMPOSE_PROJECT\" \"$KAVACH_WORK_DIR\" > %q\n", envOut)
	if err := os.WriteFile(filepath.Join(wlDir, "serial_step.sh"), []byte(wlScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadComposeConfig(kavachCfg)
	if err != nil {
		t.Fatal(err)
	}
	// Run from a different working directory than baseDir.
	origCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	otherDir := t.TempDir()
	if err := os.Chdir(otherDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origCwd) }()

	drv := NewMockDriver("redis")
	res, err := RunSchedule(context.Background(), cfg, drv, Schedule{Seed: 1}, ExploreOptions{})
	if err != nil {
		t.Fatalf("RunSchedule failed: %v", err)
	}
	if !res.Passed {
		t.Fatalf("expected passing run, got failures: %+v", res.Failures)
	}
	rawEnv, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read script output: %v", err)
	}
	got := string(rawEnv)
	resolvedBase, _ := filepath.EvalSymlinks(baseDir)
	if !strings.Contains(got, "cf="+filepath.Join(baseDir, "compose.yaml")) {
		t.Fatalf("expected KAVACH_COMPOSE_FILE in env, got:\n%s", got)
	}
	if !strings.Contains(got, "proj=env-proj") || !strings.Contains(got, "wd="+baseDir) {
		t.Fatalf("expected KAVACH_COMPOSE_PROJECT & KAVACH_WORK_DIR in env, got:\n%s", got)
	}
	if !strings.Contains(got, "cwd="+baseDir) && (resolvedBase == "" || !strings.Contains(got, "cwd="+resolvedBase)) {
		t.Fatalf("expected script CWD to be baseDir %q, got:\n%s", baseDir, got)
	}
}

func TestComposeYAMLBlockScalarHTTPRequestsAndReproAllFaults(t *testing.T) {
	// 1. Parse compose.yaml with block scalar and config with http_requests + headers.
	specYAML := `
services:
  worker:
    image: example/worker:v1
    environment:
      SCRIPT: |
        echo hello
        echo world
    command: >-
      ./worker --once
`
	spec, err := ParseComposeSpec([]byte(specYAML))
	if err != nil {
		t.Fatalf("ParseComposeSpec(block scalar) failed: %v", err)
	}
	w := spec.Services["worker"]
	if w.Environment["SCRIPT"] != "echo hello\necho world" {
		t.Fatalf("unexpected block scalar env: %q", w.Environment["SCRIPT"])
	}
	if len(w.Command) != 2 || w.Command[0] != "./worker" || w.Command[1] != "--once" {
		t.Fatalf("unexpected folded command: %v", w.Command)
	}

	cfgYAML := `
compose_file: compose.yaml
project_name: shop
services:
  - name: api
    image: example/api:v1
    ports: [8080]
    networks: [net_a]
    faultable: true
  - name: db
    image: postgres:16
    volumes: [/var/lib/pgdata]
    faultable: true
proxies:
  - name: api-proxy
    service: api
    mode: http
    listen_addr: 127.0.0.1:0
    target_addr: 127.0.0.1:8080
    match_by_step: true
workload:
  dir: .kavach/workload
  timeout: 30s
  steps: 4
  concurrency: 2
  http_target: http://127.0.0.1:8080
  http_requests:
    - name: create
      method: post
      path: /orders
      headers:
        Content-Type: application/json
      body: '{"id":1}'
      expected_status: 201
checks:
  dir: .kavach/checks
  sql_service: db
  timeout: 15s
  poll_interval: 250ms
explore:
  trials: 5
  seed: 7
  max_faults: 2
  confirm_runs: 1
  shrink: true
  verify_baseline: false
  recovery_wait: 100ms
  exclude_kinds: [corrupt]
`
	cfg, err := ParseComposeConfig([]byte(cfgYAML))
	if err != nil {
		t.Fatalf("ParseComposeConfig failed: %v", err)
	}
	if len(cfg.Workload.HTTPRequests) != 1 || cfg.Workload.HTTPRequests[0].Method != "POST" ||
		cfg.Workload.HTTPRequests[0].ExpectedStatus != 201 || cfg.Workload.HTTPRequests[0].Headers["Content-Type"] != "application/json" {
		t.Fatalf("unexpected parsed http_requests: %+v", cfg.Workload.HTTPRequests)
	}
	if got := cfg.SortedServices(); len(got) != 2 || got[0] != "api" || got[1] != "db" {
		t.Fatalf("unexpected SortedServices: %v", got)
	}

	// 2. Container-exec fallback for ApplyVolumeCorruption across all corrupt modes.
	drv := NewMockDriver("db")
	_ = drv.Up(context.Background())
	var execCmds []string
	drv.OnExec = func(_ context.Context, _ string, cmd []string) (ExecResult, error) {
		execCmds = append(execCmds, strings.Join(cmd, " "))
		return ExecResult{ExitCode: 0}, nil
	}
	dbTarget := &ServiceTarget{Name: "db", Volumes: []string{"/nonexistent-container-vol"}}
	for _, mode := range []CorruptMode{CorruptFlip, CorruptZero, CorruptTrunc} {
		if err := ApplyVolumeCorruption(context.Background(), drv, dbTarget, "", mode, 1); err != nil {
			t.Fatalf("ApplyVolumeCorruption(%s) failed: %v", mode, err)
		}
	}
	if len(execCmds) != 3 || !strings.Contains(execCmds[2], "truncate") {
		t.Fatalf("unexpected container corrupt exec cmds: %v", execCmds)
	}

	// 3. ExportNativeRepro with all fault kinds and bash -n syntax validation.
	sched, err := ParseSchedule("seed=9 | kill=api@1+1 term=db@1+2 pause=api@2~100ms partition=api/db@2-3 corrupt=db@3:trunc corrupt=db@3:zero corrupt=db@3:flip proxy=api:reset@4")
	if err != nil {
		t.Fatal(err)
	}
	reproPath, err := ExportNativeRepro(t.TempDir(), cfg, Finding{
		ID:               "finding-all-faults",
		MinimalSchedule:  sched,
		Confirmed:        true,
		ConfirmSuccesses: 1,
		ConfirmAttempts:  1,
	})
	if err != nil {
		t.Fatalf("ExportNativeRepro(all faults) failed: %v", err)
	}
	reproRaw, err := os.ReadFile(reproPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SIGKILL", "SIGTERM", "pause", "network disconnect", "network connect", "truncate -s 50%", "/dev/zero", `printf "\377"`, "curl -sS -X POST"} {
		if !strings.Contains(string(reproRaw), want) {
			t.Fatalf("repro.sh missing %q:\n%s", want, string(reproRaw))
		}
	}
	if bashPath, err := exec.LookPath("bash"); err == nil {
		if out, err := exec.Command(bashPath, "-n", reproPath).CombinedOutput(); err != nil {
			t.Fatalf("bash -n repro.sh failed: %v\n%s", err, string(out))
		}
	}
}
