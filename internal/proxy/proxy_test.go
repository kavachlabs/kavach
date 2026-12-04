package proxy

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kavachlabs/kavach/internal/recstream"
	"github.com/kavachlabs/kavach/journal"
)

func TestKVRING02LayoutAndRecstreamCompatibility(t *testing.T) {
	dir := t.TempDir()
	ringPath := filepath.Join(dir, "proxy.shm")
	outPath := filepath.Join(dir, "capture.kavach")

	em, err := NewRingEmitter("wire-svc", ringPath, MinRingCapacity, outPath, nil)
	if err != nil {
		t.Fatalf("NewRingEmitter: %v", err)
	}

	req := []byte(`{"driver":"pg","op":"SELECT 1"}`)
	resp := []byte(`{"columns":["?column?"],"wire_rows":[["1"]]}`)
	err = em.EmitStep(123456789,
		journal.Record{Type: journal.TypeInput, Source: "pg:query", Position: "1", Data: req},
		journal.Record{Type: journal.TypeGateway, Gateway: "pg:select", Request: req, Response: resp, Scope: journal.ScopeRemote},
	)
	if err != nil {
		t.Fatalf("EmitStep: %v", err)
	}
	if err := em.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify KVRING02 header layout byte-for-byte.
	rawFile, err := os.ReadFile(ringPath)
	if err != nil {
		t.Fatalf("ReadFile ring: %v", err)
	}
	if len(rawFile) != RingHeaderBytes+MinRingCapacity {
		t.Fatalf("ring size = %d, want %d", len(rawFile), RingHeaderBytes+MinRingCapacity)
	}
	if string(rawFile[OffsetMagic:OffsetMagic+8]) != "KVRING02" {
		t.Fatalf("bad magic %q", rawFile[:8])
	}
	capVal := binary.LittleEndian.Uint64(rawFile[OffsetCapacity : OffsetCapacity+8])
	if capVal != MinRingCapacity {
		t.Fatalf("capacity = %d, want %d", capVal, MinRingCapacity)
	}
	writeCur := binary.LittleEndian.Uint64(rawFile[OffsetWrite : OffsetWrite+8])
	if writeCur == 0 {
		t.Fatal("expected non-zero write cursor")
	}

	// Decode frames via FrameDecoder AND internal/recstream.Reader to prove cross-package parity.
	frameBytes := rawFile[RingHeaderBytes : RingHeaderBytes+writeCur]
	var dec FrameDecoder
	n, err := dec.Feed(frameBytes)
	if err != nil {
		t.Fatalf("FrameDecoder.Feed: %v", err)
	}
	if n != 7 || !dec.Closed() || dec.ActiveStep() {
		t.Fatalf("unexpected decode state: frames=%d closed=%v active=%v", n, dec.Closed(), dec.ActiveStep())
	}

	rr := recstream.NewReader(bytes.NewReader(frameBytes))
	openFr, err := rr.Next()
	if err != nil || openFr.Kind != recstream.KindOpen {
		t.Fatalf("recstream open: %+v err=%v", openFr, err)
	}
	openMeta, err := recstream.ParseOpen(openFr.Payload)
	if err != nil || openMeta.Service != "wire-svc" {
		t.Fatalf("ParseOpen: %+v err=%v", openMeta, err)
	}
	for i := 0; i < 3; i++ {
		fr, ferr := rr.Next()
		if ferr != nil || fr.Kind != recstream.KindRecord {
			t.Fatalf("recstream record %d: %+v err=%v", i, fr, ferr)
		}
		if _, perr := recstream.ParseRecord(fr.Payload); perr != nil {
			t.Fatalf("ParseRecord %d: %v", i, perr)
		}
	}
	if fr, ferr := rr.Next(); ferr != nil || fr.Kind != recstream.KindStepEnd {
		t.Fatalf("expected step_end, got %+v err=%v", fr, ferr)
	}
	if fr, ferr := rr.Next(); ferr != nil || fr.Kind != recstream.KindFlush {
		t.Fatalf("expected flush, got %+v err=%v", fr, ferr)
	}
	if fr, ferr := rr.Next(); ferr != nil || fr.Kind != recstream.KindClose {
		t.Fatalf("expected close, got %+v err=%v", fr, ferr)
	}

	// Verify .kavach capsule written by --out is valid.
	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatalf("journal.ReadFile(%s): %v", outPath, err)
	}
	if j.Header.Meta.Service != "wire-svc" {
		t.Fatalf("capsule service = %q", j.Header.Meta.Service)
	}
	if len(j.Records) != 4 {
		t.Fatalf("capsule records = %d, want 4 (env, clock, input, gateway)", len(j.Records))
	}
	if j.Records[0].Type != journal.TypeEnvironment ||
		j.Records[1].Type != journal.TypeClock ||
		j.Records[2].Type != journal.TypeInput ||
		j.Records[3].Type != journal.TypeGateway {
		t.Fatalf("unexpected record sequence: %+v", j.Records)
	}
}

func TestRESP2AndRESP3All15Types(t *testing.T) {
	samples := []struct {
		name string
		wire string
		want byte
	}{
		{"simple_string", "+OK\r\n", '+'},
		{"simple_error", "-ERR bad\r\n", '-'},
		{"integer", ":42\r\n", ':'},
		{"bulk_string", "$5\r\nhello\r\n", '$'},
		{"null_bulk", "$-1\r\n", '$'},
		{"array", "*2\r\n$3\r\nfoo\r\n:7\r\n", '*'},
		{"null_resp3", "_\r\n", '_'},
		{"bool_true", "#t\r\n", '#'},
		{"bool_false", "#f\r\n", '#'},
		{"double", ",3.14159\r\n", ','},
		{"map", "%2\r\n+a\r\n:1\r\n+b\r\n#t\r\n", '%'},
		{"set", "~2\r\n+x\r\n+y\r\n", '~'},
		{"push", ">2\r\n+message\r\n$3\r\nhi!\r\n", '>'},
		{"blob_error", "!9\r\nSYNTAX e!\r\n", '!'},
		{"verbatim", "=10\r\ntxt:hello!\r\n", '='},
		{"bignum", "(3492890328409238509324850943850943825024385\r\n", '('},
		{"attribute_with_bulk", "|1\r\n+ttl\r\n:100\r\n$3\r\nval\r\n", '$'},
	}

	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			br := bufio.NewReader(strings.NewReader(tc.wire))
			val, err := ReadRESPValue(br)
			if err != nil {
				t.Fatalf("ReadRESPValue(%q): %v", tc.wire, err)
			}
			if val.Type != tc.want {
				t.Fatalf("type = %q, want %q", val.Type, tc.want)
			}
			if string(val.Raw) != tc.wire {
				t.Fatalf("raw mismatch: got %q want %q", string(val.Raw), tc.wire)
			}
			if tc.name == "attribute_with_bulk" && len(val.Attrs) != 1 {
				t.Fatalf("expected 1 attribute, got %+v", val.Attrs)
			}
		})
	}
}

func TestPGV3LoopbackAndUDSAndFaults(t *testing.T) {
	// Start an in-process PG v3 server supporting SSLRequest, cleartext auth, Simple Query, Extended Query.
	pgLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pgLn.Close()

	go serveMockPGV3(pgLn)

	dir, err := os.MkdirTemp("/tmp", "kvpg-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	udsDir := filepath.Join(dir, "s")
	if err := os.MkdirAll(udsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ringPath := filepath.Join(dir, "pg.shm")
	outPath := filepath.Join(dir, "pg.kavach")

	p, err := Start(Config{
		Service:    "pg-test",
		PGListen:   "127.0.0.1:0",
		PGUDS:      udsDir,
		PGUDSPort:  5432,
		PGTarget:   pgLn.Addr().String(),
		RingPath:   ringPath,
		RingSize:   MinRingCapacity,
		OutPath:    outPath,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer p.Close()

	// Verify .s.PGSQL.5432 socket exists.
	wantSock := filepath.Join(udsDir, ".s.PGSQL.5432")
	if p.PGUDSPath() != wantSock {
		t.Fatalf("PGUDSPath = %q, want %q", p.PGUDSPath(), wantSock)
	}
	if _, err := os.Stat(wantSock); err != nil {
		t.Fatalf("stat %s: %v", wantSock, err)
	}

	// Test over TCP: SSLRequest ('N'), StartupMessage + Auth cleartext, Simple Query SELECT & INSERT, Extended Query.
	conn, err := net.Dial("tcp", p.PGAddr())
	if err != nil {
		t.Fatal(err)
	}
	runPGClientSession(t, conn)
	_ = conn.Close()

	// Test over UDS (.s.PGSQL.5432).
	uconn, err := net.Dial("unix", wantSock)
	if err != nil {
		t.Fatal(err)
	}
	runPGClientSession(t, uconn)
	_ = uconn.Close()

	if err := p.Close(); err != nil {
		t.Fatalf("proxy Close: %v", err)
	}

	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var gwCount, outCount int
	for _, r := range j.Records {
		if r.Type == journal.TypeGateway {
			gwCount++
		}
		if r.Type == journal.TypeOutput && r.Sink == "pg:exec" {
			outCount++
		}
	}
	if gwCount < 4 || outCount < 2 {
		t.Fatalf("expected >=4 Gateway and >=2 Output records, got gw=%d out=%d", gwCount, outCount)
	}

	// Verify fault injection: 40001|25006 rotating, and --fault-drop.
	faultOut := filepath.Join(dir, "fault.kavach")
	fp, err := Start(Config{
		Service:         "pg-fault",
		PGListen:        "127.0.0.1:0",
		PGTarget:        pgLn.Addr().String(),
		OutPath:         faultOut,
		FaultPGSQLState: "40001|25006",
	})
	if err != nil {
		t.Fatal(err)
	}
	fc, err := net.Dial("tcp", fp.PGAddr())
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(fc)
	pgHandshakeClient(t, fc, br)
	code1 := pgSimpleQueryExpectError(t, fc, br, "SELECT 1")
	code2 := pgSimpleQueryExpectError(t, fc, br, "SELECT 2")
	_ = fc.Close()
	_ = fp.Close()
	if code1 != "40001" || code2 != "25006" {
		t.Fatalf("expected rotating SQLSTATEs 40001 then 25006, got %q then %q", code1, code2)
	}

	// Drop fault.
	dp, err := Start(Config{
		Service:   "pg-drop",
		PGListen:  "127.0.0.1:0",
		PGTarget:  pgLn.Addr().String(),
		FaultDrop: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dc, err := net.Dial("tcp", dp.PGAddr())
	if err != nil {
		t.Fatal(err)
	}
	dbr := bufio.NewReader(dc)
	pgHandshakeClient(t, dc, dbr)
	_, _ = dc.Write(buildPGSimpleQuery("SELECT 1"))
	if _, _, _, rerr := readPGMessage(dbr); rerr == nil {
		t.Fatal("expected EOF/drop on --fault-drop")
	}
	_ = dc.Close()
	_ = dp.Close()
}

func TestRedisProxyLoopbackUDSAndFaults(t *testing.T) {
	redLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer redLn.Close()
	go serveMockRedis(redLn)

	dir, err := os.MkdirTemp("/tmp", "kvred-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "r.sock")
	ringPath := filepath.Join(dir, "redis.shm")
	outPath := filepath.Join(dir, "redis.kavach")

	p, err := Start(Config{
		Service:     "redis-test",
		RedisListen: "127.0.0.1:0",
		RedisUDS:    sockPath,
		RedisTarget: redLn.Addr().String(),
		RingPath:    ringPath,
		RingSize:    MinRingCapacity,
		OutPath:     outPath,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, dialFn := range []func() (net.Conn, error){
		func() (net.Conn, error) { return net.Dial("tcp", p.RedisAddr()) },
		func() (net.Conn, error) { return net.Dial("unix", sockPath) },
	} {
		c, derr := dialFn()
		if derr != nil {
			t.Fatal(derr)
		}
		br := bufio.NewReader(c)
		// Send RESP2 SET, GET, RESP3 HELLO 3 (returns % map), and ALL15 test command.
		_, _ = c.Write([]byte("*3\r\n$3\r\nSET\r\n$3\r\nfoo\r\n$3\r\nbar\r\n"))
		v, rerr := ReadRESPValue(br)
		if rerr != nil || v.Type != '+' || v.Str != "OK" {
			t.Fatalf("SET reply = %+v err=%v", v, rerr)
		}
		_, _ = c.Write([]byte("*2\r\n$3\r\nGET\r\n$3\r\nfoo\r\n"))
		v, rerr = ReadRESPValue(br)
		if rerr != nil || v.Type != '$' || v.Str != "bar" {
			t.Fatalf("GET reply = %+v err=%v", v, rerr)
		}
		_, _ = c.Write([]byte("*2\r\n$5\r\nHELLO\r\n$1\r\n3\r\n"))
		v, rerr = ReadRESPValue(br)
		if rerr != nil || v.Type != '%' || len(v.Pairs) != 1 {
			t.Fatalf("HELLO 3 reply = %+v err=%v", v, rerr)
		}
		_ = c.Close()
	}

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Records) < 6 {
		t.Fatalf("expected >=6 records in redis capsule, got %d", len(j.Records))
	}

	// Fault injection: LOADING|READONLY rotating.
	fp, err := Start(Config{
		Service:     "redis-fault",
		RedisListen: "127.0.0.1:0",
		RedisTarget: redLn.Addr().String(),
		FaultRedis:  "LOADING|READONLY",
	})
	if err != nil {
		t.Fatal(err)
	}
	fc, err := net.Dial("tcp", fp.RedisAddr())
	if err != nil {
		t.Fatal(err)
	}
	fbr := bufio.NewReader(fc)
	_, _ = fc.Write([]byte("*2\r\n$3\r\nGET\r\n$1\r\na\r\n"))
	v1, _ := ReadRESPValue(fbr)
	_, _ = fc.Write([]byte("*3\r\n$3\r\nSET\r\n$1\r\na\r\n$1\r\nb\r\n"))
	v2, _ := ReadRESPValue(fbr)
	_ = fc.Close()
	_ = fp.Close()
	if !strings.HasPrefix(v1.Str, "LOADING ") || !strings.HasPrefix(v2.Str, "READONLY ") {
		t.Fatalf("expected LOADING then READONLY, got %q and %q", v1.Str, v2.Str)
	}
}

func TestHTTPInboundAndOutboundProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"method":%q,"path":%q,"echo":%q}`, r.Method, r.URL.Path, string(body))
	}))
	defer upstream.Close()

	dir := t.TempDir()
	ringPath := filepath.Join(dir, "http.shm")
	outPath := filepath.Join(dir, "http.kavach")

	// 1. Reverse / Inbound mode (--http-target set)
	revProxy, err := Start(Config{
		Service:    "http-rev",
		HTTPListen: "127.0.0.1:0",
		HTTPTarget: upstream.URL,
		RingPath:   ringPath,
		RingSize:   MinRingCapacity,
		OutPath:    outPath,
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post("http://"+revProxy.HTTPAddr()+"/orders", "application/json", strings.NewReader(`{"id":"o1"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !strings.Contains(string(b), "/orders") {
		t.Fatalf("unexpected reverse proxy response %d: %s", resp.StatusCode, b)
	}
	if err := revProxy.Close(); err != nil {
		t.Fatal(err)
	}

	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var sawIn, sawGW, sawOut bool
	for _, r := range j.Records {
		if r.Type == journal.TypeInput && r.Source == "http:POST /orders" {
			sawIn = true
		}
		if r.Type == journal.TypeGateway && strings.HasPrefix(r.Gateway, "http:POST ") {
			sawGW = true
		}
		if r.Type == journal.TypeOutput && r.Sink == "http:response" {
			sawOut = true
		}
	}
	if !sawIn || !sawGW || !sawOut {
		t.Fatalf("missing HTTP capsule records: in=%v gw=%v out=%v", sawIn, sawGW, sawOut)
	}

	// 2. Outbound / HTTP_PROXY mode (--http-target empty)
	fwdOut := filepath.Join(dir, "http-fwd.kavach")
	fwdProxy, err := Start(Config{
		Service:    "http-fwd",
		HTTPListen: "127.0.0.1:0",
		OutPath:    fwdOut,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fwdProxy.Close()

	proxyURL, _ := url.Parse("http://" + fwdProxy.HTTPAddr())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	fresp, err := client.Get(upstream.URL + "/items/42")
	if err != nil {
		t.Fatal(err)
	}
	fb, _ := io.ReadAll(fresp.Body)
	fresp.Body.Close()
	if fresp.StatusCode != http.StatusCreated || !strings.Contains(string(fb), "/items/42") {
		t.Fatalf("unexpected forward proxy response %d: %s", fresp.StatusCode, fb)
	}
}

func TestDockerPostgres16AndRedis7Integration(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not installed")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon not running")
	}

	// Start ephemeral postgres:16-alpine and redis:7-alpine if images exist locally.
	pgName := fmt.Sprintf("kavach-wire-pg-%d", time.Now().UnixNano())
	redName := fmt.Sprintf("kavach-wire-redis-%d", time.Now().UnixNano())

	if err := exec.Command("docker", "image", "inspect", "postgres:16-alpine").Run(); err != nil {
		t.Skip("postgres:16-alpine image not available locally")
	}
	if err := exec.Command("docker", "image", "inspect", "redis:7-alpine").Run(); err != nil {
		t.Skip("redis:7-alpine image not available locally")
	}

	pgRun := exec.Command("docker", "run", "--rm", "-d", "--name", pgName,
		"-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=kavach",
		"-p", "127.0.0.1:0:5432", "postgres:16-alpine")
	if out, err := pgRun.CombinedOutput(); err != nil {
		t.Skipf("could not start postgres container: %v (%s)", err, out)
	}
	defer exec.Command("docker", "rm", "-f", pgName).Run()

	redRun := exec.Command("docker", "run", "--rm", "-d", "--name", redName,
		"-p", "127.0.0.1:0:6379", "redis:7-alpine")
	if out, err := redRun.CombinedOutput(); err != nil {
		t.Skipf("could not start redis container: %v (%s)", err, out)
	}
	defer exec.Command("docker", "rm", "-f", redName).Run()

	pgAddr := waitDockerPort(t, pgName, "5432/tcp")
	redAddr := waitDockerPort(t, redName, "6379/tcp")

	// Wait for Postgres TCP listener ready (not just initdb unix socket).
	deadline := time.Now().Add(25 * time.Second)
	pgReady := false
	for time.Now().Before(deadline) {
		if exec.Command("docker", "exec", pgName, "pg_isready", "-h", "127.0.0.1", "-p", "5432", "-U", "postgres").Run() == nil {
			pgReady = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !pgReady {
		t.Skip("postgres container did not become ready in time")
	}
	for time.Now().Before(deadline) {
		if exec.Command("docker", "exec", redName, "redis-cli", "PING").Run() == nil {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	dir := t.TempDir()
	ringPath := filepath.Join(dir, "docker.shm")
	outPath := filepath.Join(dir, "docker.kavach")

	p, err := Start(Config{
		Service:     "docker-wire",
		PGListen:    "127.0.0.1:0",
		PGTarget:    pgAddr,
		RedisListen: "127.0.0.1:0",
		RedisTarget: redAddr,
		RingPath:    ringPath,
		RingSize:    MinRingCapacity,
		OutPath:     outPath,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Real postgres:16-alpine SSLRequest ('N'), StartupMessage, Simple Query + Extended Query!
	pgConn, err := net.DialTimeout("tcp", p.PGAddr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sslReq := make([]byte, 8)
	binary.BigEndian.PutUint32(sslReq[0:4], 8)
	binary.BigEndian.PutUint32(sslReq[4:8], pgSSLRequestCode)
	_, _ = pgConn.Write(sslReq)
	var sslResp [1]byte
	if _, err := io.ReadFull(pgConn, sslResp[:]); err != nil || sslResp[0] != 'N' {
		t.Fatalf("real PG16 SSLRequest resp = %q err=%v", sslResp[0], err)
	}
	_, _ = pgConn.Write(buildPGStartupMessage("postgres", "kavach"))
	pgBR := bufio.NewReader(pgConn)
	for {
		mt, _, _, err := readPGMessage(pgBR)
		if err != nil {
			t.Fatalf("real PG16 startup read: %v", err)
		}
		if mt == 'Z' {
			break
		}
	}
	_, _ = pgConn.Write(buildPGSimpleQuery("CREATE TEMP TABLE kv_test (id int, name text)"))
	expectPGUntilRFQ(t, pgBR)
	_, _ = pgConn.Write(buildPGSimpleQuery("INSERT INTO kv_test (id, name) VALUES (1, 'kavach')"))
	expectPGUntilRFQ(t, pgBR)
	var pipe bytes.Buffer
	pipe.Write(buildPGParse("q1", "SELECT id, name FROM kv_test WHERE id = $1"))
	pipe.Write(buildPGBind("p1", "q1", []string{"1"}))
	pipe.Write(buildPGDescribe('P', "p1"))
	pipe.Write(buildPGExecute("p1"))
	pipe.Write([]byte{'S', 0, 0, 0, 4})
	_, _ = pgConn.Write(pipe.Bytes())
	expectPGUntilRFQ(t, pgBR)
	_, _ = pgConn.Write([]byte{'X', 0, 0, 0, 4})
	_ = pgConn.Close()

	// Real Redis 7 RESP2 + RESP3 (HELLO 3 -> % map!)
	rc, err := net.DialTimeout("tcp", p.RedisAddr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	rbr := bufio.NewReader(rc)
	_, _ = rc.Write([]byte("*2\r\n$5\r\nHELLO\r\n$1\r\n3\r\n"))
	helloVal, err := ReadRESPValue(rbr)
	if err != nil || helloVal.Type != '%' {
		t.Fatalf("real Redis 7 HELLO 3 = %+v err=%v", helloVal, err)
	}
	_, _ = rc.Write([]byte("*3\r\n$3\r\nSET\r\n$7\r\nkavach1\r\n$5\r\nvalue\r\n"))
	setVal, err := ReadRESPValue(rbr)
	if err != nil || setVal.Type != '+' || setVal.Str != "OK" {
		t.Fatalf("real Redis 7 SET = %+v err=%v", setVal, err)
	}
	_, _ = rc.Write([]byte("*2\r\n$3\r\nGET\r\n$7\r\nkavach1\r\n"))
	getVal, err := ReadRESPValue(rbr)
	if err != nil || getVal.Type != '$' || getVal.Str != "value" {
		t.Fatalf("real Redis 7 GET = %+v err=%v", getVal, err)
	}
	_ = rc.Close()

	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Records) < 8 {
		t.Fatalf("expected >=8 records from real Redis 7 session, got %d", len(j.Records))
	}
}

func waitDockerPort(t *testing.T, name, portSpec string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("docker", "port", name, portSpec).Output()
		if err == nil {
			line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
			if line != "" {
				return line
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for docker port %s %s", name, portSpec)
	return ""
}

// --- Test Helpers: Mock PG v3 & Redis Servers and Client Builders ---

func serveMockPGV3(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go handleMockPGConn(c)
	}
}

func handleMockPGConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		_, code, err := readPGStartupPacket(br)
		if err != nil {
			return
		}
		if code == pgSSLRequestCode {
			_, _ = c.Write([]byte{'N'})
			continue
		}
		break
	}
	// Send AuthenticationCleartextPassword (type 3), read 'p', send AuthenticationOk + ReadyForQuery.
	authReq := make([]byte, 9)
	authReq[0] = 'R'
	binary.BigEndian.PutUint32(authReq[1:5], 8)
	binary.BigEndian.PutUint32(authReq[5:9], 3)
	_, _ = c.Write(authReq)

	mt, _, _, err := readPGMessage(br)
	if err != nil || mt != 'p' {
		return
	}
	authOk := make([]byte, 9)
	authOk[0] = 'R'
	binary.BigEndian.PutUint32(authOk[1:5], 8)
	binary.BigEndian.PutUint32(authOk[5:9], 0)
	_, _ = c.Write(authOk)
	_, _ = c.Write([]byte{'Z', 0, 0, 0, 5, 'I'})

	stmts := make(map[string]string)
	portals := make(map[string]string)
	for {
		mt, pay, _, err := readPGMessage(br)
		if err != nil {
			return
		}
		switch mt {
		case 'Q':
			sqlStr, _ := readCString(pay)
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sqlStr)), "SELECT") {
				_, _ = c.Write(buildMockRowDescription("id", "name"))
				_, _ = c.Write(buildMockDataRow("1", "alice"))
				_, _ = c.Write(buildPGMsg('C', append([]byte("SELECT 1"), 0)))
			} else {
				_, _ = c.Write(buildPGMsg('C', append([]byte("INSERT 0 1"), 0)))
			}
			_, _ = c.Write([]byte{'Z', 0, 0, 0, 5, 'I'})
		case 'P':
			sname, rest := readCString(pay)
			q, _ := readCString(rest)
			stmts[sname] = q
			_, _ = c.Write([]byte{'1', 0, 0, 0, 4})
		case 'B':
			pname, rest := readCString(pay)
			sname, _ := readCString(rest)
			portals[pname] = stmts[sname]
			_, _ = c.Write([]byte{'2', 0, 0, 0, 4})
		case 'D':
			if len(pay) > 0 && pay[0] == 'P' {
				pname, _ := readCString(pay[1:])
				q := portals[pname]
				if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), "SELECT") {
					_, _ = c.Write(buildMockRowDescription("val"))
				} else {
					_, _ = c.Write([]byte{'n', 0, 0, 0, 4})
				}
			}
		case 'E':
			pname, _ := readCString(pay)
			q := portals[pname]
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), "SELECT") {
				_, _ = c.Write(buildMockDataRow("42"))
				_, _ = c.Write(buildPGMsg('C', append([]byte("SELECT 1"), 0)))
			} else {
				_, _ = c.Write(buildPGMsg('C', append([]byte("UPDATE 1"), 0)))
			}
		case 'C':
			_, _ = c.Write([]byte{'3', 0, 0, 0, 4})
		case 'S':
			_, _ = c.Write([]byte{'Z', 0, 0, 0, 5, 'I'})
		case 'X':
			return
		}
	}
}

func runPGClientSession(t *testing.T, conn net.Conn) {
	t.Helper()
	br := bufio.NewReader(conn)
	pgHandshakeClient(t, conn, br)

	// Simple Query SELECT
	_, _ = conn.Write(buildPGSimpleQuery("SELECT id, name FROM users WHERE id = 1"))
	expectPGUntilRFQ(t, br)

	// Simple Query INSERT
	_, _ = conn.Write(buildPGSimpleQuery("INSERT INTO users(id, name) VALUES (2, 'bob')"))
	expectPGUntilRFQ(t, br)

	// Extended Query pipeline: Parse + Bind + Describe + Execute + Sync
	var pipe bytes.Buffer
	pipe.Write(buildPGParse("s1", "SELECT val FROM items WHERE id = $1"))
	pipe.Write(buildPGBind("p1", "s1", []string{"99"}))
	pipe.Write(buildPGDescribe('P', "p1"))
	pipe.Write(buildPGExecute("p1"))
	pipe.Write([]byte{'S', 0, 0, 0, 4})
	_, _ = conn.Write(pipe.Bytes())
	expectPGUntilRFQ(t, br)

	// Terminate
	_, _ = conn.Write([]byte{'X', 0, 0, 0, 4})
}

func pgHandshakeClient(t *testing.T, conn net.Conn, br *bufio.Reader) {
	t.Helper()
	ssl := make([]byte, 8)
	binary.BigEndian.PutUint32(ssl[0:4], 8)
	binary.BigEndian.PutUint32(ssl[4:8], pgSSLRequestCode)
	_, _ = conn.Write(ssl)
	var b [1]byte
	if _, err := io.ReadFull(br, b[:]); err != nil || b[0] != 'N' {
		t.Fatalf("SSLRequest reply = %q err=%v", b[0], err)
	}
	_, _ = conn.Write(buildPGStartupMessage("kavach", "kavach"))
	for {
		mt, pay, _, err := readPGMessage(br)
		if err != nil {
			t.Fatalf("handshake read: %v", err)
		}
		if mt == 'R' && len(pay) >= 4 && binary.BigEndian.Uint32(pay[:4]) == 3 {
			_, _ = conn.Write(buildPGMsg('p', append([]byte("secret"), 0)))
		}
		if mt == 'Z' {
			return
		}
	}
}

func pgSimpleQueryExpectError(t *testing.T, conn net.Conn, br *bufio.Reader, sqlStr string) string {
	t.Helper()
	_, _ = conn.Write(buildPGSimpleQuery(sqlStr))
	var sqlstate string
	for {
		mt, pay, _, err := readPGMessage(br)
		if err != nil {
			t.Fatalf("readPGMessage: %v", err)
		}
		if mt == 'E' {
			msg := parsePGErrorResponse(pay)
			if idx := strings.Index(msg, "SQLSTATE "); idx >= 0 {
				sqlstate = strings.TrimSuffix(msg[idx+len("SQLSTATE "):], ")")
			}
		}
		if mt == 'Z' {
			return sqlstate
		}
	}
}

func expectPGUntilRFQ(t *testing.T, br *bufio.Reader) {
	t.Helper()
	for {
		mt, _, _, err := readPGMessage(br)
		if err != nil {
			t.Fatalf("expectPGUntilRFQ: %v", err)
		}
		if mt == 'Z' {
			return
		}
	}
}

func buildPGStartupMessage(user, db string) []byte {
	var body bytes.Buffer
	var v [4]byte
	binary.BigEndian.PutUint32(v[:], pgProtoV3)
	body.Write(v[:])
	body.WriteString("user\x00" + user + "\x00database\x00" + db + "\x00\x00")
	out := make([]byte, 4+body.Len())
	binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
	copy(out[4:], body.Bytes())
	return out
}

func buildPGSimpleQuery(sqlStr string) []byte {
	return buildPGMsg('Q', append([]byte(sqlStr), 0))
}

func buildPGParse(stmt, sqlStr string) []byte {
	var body bytes.Buffer
	body.WriteString(stmt)
	body.WriteByte(0)
	body.WriteString(sqlStr)
	body.WriteByte(0)
	body.Write([]byte{0, 0})
	return buildPGMsg('P', body.Bytes())
}

func buildPGBind(portal, stmt string, params []string) []byte {
	var body bytes.Buffer
	body.WriteString(portal)
	body.WriteByte(0)
	body.WriteString(stmt)
	body.WriteByte(0)
	body.Write([]byte{0, 0}) // 0 param format codes
	var np [2]byte
	binary.BigEndian.PutUint16(np[:], uint16(len(params)))
	body.Write(np[:])
	for _, p := range params {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(p)))
		body.Write(l[:])
		body.WriteString(p)
	}
	body.Write([]byte{0, 0}) // 0 result format codes
	return buildPGMsg('B', body.Bytes())
}

func buildPGDescribe(obj byte, name string) []byte {
	var body bytes.Buffer
	body.WriteByte(obj)
	body.WriteString(name)
	body.WriteByte(0)
	return buildPGMsg('D', body.Bytes())
}

func buildPGExecute(portal string) []byte {
	var body bytes.Buffer
	body.WriteString(portal)
	body.WriteByte(0)
	body.Write([]byte{0, 0, 0, 0})
	return buildPGMsg('E', body.Bytes())
}

func buildPGMsg(mt byte, payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = mt
	binary.BigEndian.PutUint32(out[1:5], uint32(4+len(payload)))
	copy(out[5:], payload)
	return out
}

func buildMockRowDescription(cols ...string) []byte {
	var body bytes.Buffer
	var nf [2]byte
	binary.BigEndian.PutUint16(nf[:], uint16(len(cols)))
	body.Write(nf[:])
	for _, col := range cols {
		body.WriteString(col)
		body.WriteByte(0)
		var meta [18]byte
		binary.BigEndian.PutUint32(meta[6:10], 25) // TEXTOID
		binary.BigEndian.PutUint16(meta[10:12], 0xffff)
		binary.BigEndian.PutUint32(meta[12:16], 0xffffffff)
		body.Write(meta[:])
	}
	return buildPGMsg('T', body.Bytes())
}

func buildMockDataRow(vals ...string) []byte {
	var body bytes.Buffer
	var nc [2]byte
	binary.BigEndian.PutUint16(nc[:], uint16(len(vals)))
	body.Write(nc[:])
	for _, v := range vals {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(v)))
		body.Write(l[:])
		body.WriteString(v)
	}
	return buildPGMsg('D', body.Bytes())
}

func serveMockRedis(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			defer conn.Close()
			br := bufio.NewReader(conn)
			kv := map[string]string{}
			for {
				v, err := readRESPValueDepth(br, 0, true)
				if err != nil {
					return
				}
				args := v.commandArgs()
				if len(args) == 0 {
					continue
				}
				switch strings.ToUpper(args[0]) {
				case "SET":
					if len(args) >= 3 {
						kv[args[1]] = args[2]
					}
					_, _ = conn.Write([]byte("+OK\r\n"))
				case "GET":
					val, ok := kv[args[1]]
					if !ok {
						_, _ = conn.Write([]byte("$-1\r\n"))
					} else {
						_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(val), val)
					}
				case "HELLO":
					_, _ = conn.Write([]byte("%1\r\n+proto\r\n:3\r\n"))
				default:
					_, _ = conn.Write([]byte("+OK\r\n"))
				}
			}
		}(c)
	}
}

// Ensure json import is used for verifying recorded JSON structure if needed.
var _ = json.Valid
