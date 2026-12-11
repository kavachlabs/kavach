package proxy

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config configures the zero-code local wire-protocol proxy across PG v3,
// Redis RESP2/3, and HTTP/1.1.
type Config struct {
	Service string

	PGListen         string
	PGUDS            string
	PGUDSPort        int
	PGTarget         string
	PGSSLPassThrough bool

	RedisListen string
	RedisUDS    string
	RedisTarget string

	HTTPListen string
	HTTPTarget string

	RingPath string
	RingSize uint64
	OutPath  string
	Stream   io.Writer

	FaultPGSQLState string // e.g. "40001", "25006", "40001|25006"
	FaultRedis      string // e.g. "LOADING", "READONLY", "LOADING|READONLY"
	FaultDrop       bool
	FaultAfter      int
	FaultCount      int
}

// Stats reports runtime counters for a Proxy instance.
type Stats struct {
	Steps          int64  `json:"steps"`
	Records        int64  `json:"records"`
	PGQueries      int64  `json:"pg_queries"`
	RedisCommands  int64  `json:"redis_commands"`
	HTTPRequests   int64  `json:"http_requests"`
	FaultsInjected int64  `json:"faults_injected"`
	DroppedFrames  uint64 `json:"dropped_frames"`
}

type faultSlot struct {
	seq   atomic.Int64
	fires atomic.Int64
}

// FaultController schedules deterministic fault injections for PG, Redis, and HTTP.
type FaultController struct {
	pgCodes    []string
	redisCodes []string
	drop       bool
	after      int
	count      int

	pg         faultSlot
	redis      faultSlot
	http       faultSlot
	totalFired atomic.Int64
}

func newFaultController(cfg Config) *FaultController {
	return &FaultController{
		pgCodes:    splitFaultList(cfg.FaultPGSQLState),
		redisCodes: splitFaultList(cfg.FaultRedis),
		drop:       cfg.FaultDrop,
		after:      cfg.FaultAfter,
		count:      cfg.FaultCount,
	}
}

func splitFaultList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	raw = strings.ReplaceAll(raw, ",", "|")
	parts := strings.Split(raw, "|")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (f *FaultController) withinBudget(seq, fires int64) bool {
	if seq <= int64(f.after) {
		return false
	}
	if f.count > 0 && fires >= int64(f.count) {
		return false
	}
	return true
}

func (f *FaultController) take(s *faultSlot, codes []string, upper bool) (string, bool) {
	if f == nil || (!f.drop && len(codes) == 0) {
		return "", false
	}
	seq := s.seq.Add(1)
	if !f.withinBudget(seq, s.fires.Load()) {
		return "", false
	}
	idx := s.fires.Add(1) - 1
	f.totalFired.Add(1)
	if f.drop {
		return "", true
	}
	code := codes[int(idx)%len(codes)]
	if upper {
		code = strings.ToUpper(code)
	}
	return code, false
}

// NextPG evaluates whether to inject a SQLSTATE or connection drop for a PG query.
func (f *FaultController) NextPG() (sqlstate string, drop bool) {
	return f.take(&f.pg, f.pgCodes, false)
}

// NextRedis evaluates whether to inject a Redis error or connection drop.
func (f *FaultController) NextRedis(cmd string) (errCode string, drop bool) {
	switch strings.ToUpper(cmd) {
	case "HELLO", "AUTH", "CLIENT", "QUIT":
		return "", false
	}
	return f.take(&f.redis, f.redisCodes, true)
}

// NextHTTP evaluates whether to inject a connection drop on an HTTP request.
func (f *FaultController) NextHTTP() bool {
	_, drop := f.take(&f.http, nil, false)
	return drop
}

// Proxy orchestrates PG v3, Redis RESP2/3, and HTTP/1.1 wire-protocol listeners.
type Proxy struct {
	cfg     Config
	emitter *RingEmitter
	faults  *FaultController

	pgTargetNet    string
	pgTargetAddr   string
	redisTargetNet string
	redisTarget    string
	httpTargetURL  *url.URL

	pgTCPListener    net.Listener
	pgUDSListener    net.Listener
	pgUDSPath        string
	redisTCPListener net.Listener
	redisUDSListener net.Listener
	redisUDSPath     string
	httpListener     net.Listener
	httpServer       *http.Server

	pgQueries     atomic.Int64
	redisCommands atomic.Int64
	httpRequests  atomic.Int64

	mu         sync.Mutex
	udsFiles   []string
	activeConn map[net.Conn]struct{}
	closed     bool
	closeCh    chan struct{}
	wg         sync.WaitGroup
}

// Start creates and starts all configured wire-protocol listeners.
func Start(cfg Config) (*Proxy, error) {
	if cfg.Service == "" {
		cfg.Service = "proxy"
	}
	if cfg.PGUDSPort <= 0 {
		cfg.PGUDSPort = 5432
	}
	if cfg.PGListen == "" && cfg.PGUDS == "" &&
		cfg.RedisListen == "" && cfg.RedisUDS == "" &&
		cfg.HTTPListen == "" {
		return nil, errors.New("proxy: at least one listener (--pg-listen, --pg-uds, --redis-listen, --redis-uds, or --http-listen) is required")
	}

	emitter, err := NewRingEmitter(cfg.Service, cfg.RingPath, cfg.RingSize, cfg.OutPath, cfg.Stream)
	if err != nil {
		return nil, err
	}

	p := &Proxy{
		cfg:        cfg,
		emitter:    emitter,
		faults:     newFaultController(cfg),
		activeConn: make(map[net.Conn]struct{}),
		closeCh:    make(chan struct{}),
	}

	cleanup := func(cause error) (*Proxy, error) {
		_ = p.Close()
		return nil, cause
	}

	if cfg.PGListen != "" || cfg.PGUDS != "" {
		if cfg.PGTarget == "" {
			return cleanup(errors.New("proxy: --pg-target is required when PG listener is enabled"))
		}
		p.pgTargetNet, p.pgTargetAddr, err = parseDialTarget(cfg.PGTarget, "5432")
		if err != nil {
			return cleanup(fmt.Errorf("proxy: invalid --pg-target: %w", err))
		}
	}

	if cfg.RedisListen != "" || cfg.RedisUDS != "" {
		if cfg.RedisTarget == "" {
			return cleanup(errors.New("proxy: --redis-target is required when Redis listener is enabled"))
		}
		p.redisTargetNet, p.redisTarget, err = parseDialTarget(cfg.RedisTarget, "6379")
		if err != nil {
			return cleanup(fmt.Errorf("proxy: invalid --redis-target: %w", err))
		}
	}

	if cfg.HTTPTarget != "" {
		u, uerr := parseHTTPTarget(cfg.HTTPTarget)
		if uerr != nil {
			return cleanup(fmt.Errorf("proxy: invalid --http-target: %w", uerr))
		}
		p.httpTargetURL = u
	}

	startAccept := func(ln net.Listener, handler func(net.Conn)) {
		p.wg.Add(1)
		go p.acceptLoop(ln, handler)
	}

	if cfg.PGListen != "" {
		ln, lerr := net.Listen("tcp", cfg.PGListen)
		if lerr != nil {
			return cleanup(fmt.Errorf("proxy: pg listen %s: %w", cfg.PGListen, lerr))
		}
		p.pgTCPListener = ln
		startAccept(ln, p.handlePGConn)
	}

	if cfg.PGUDS != "" {
		sockPath, serr := resolvePGUDSPath(cfg.PGUDS, cfg.PGUDSPort)
		if serr != nil {
			return cleanup(serr)
		}
		ln, lerr := listenUnix(sockPath)
		if lerr != nil {
			return cleanup(fmt.Errorf("proxy: pg uds %s: %w", sockPath, lerr))
		}
		p.pgUDSListener, p.pgUDSPath = ln, sockPath
		p.udsFiles = append(p.udsFiles, sockPath)
		startAccept(ln, p.handlePGConn)
	}

	if cfg.RedisListen != "" {
		ln, lerr := net.Listen("tcp", cfg.RedisListen)
		if lerr != nil {
			return cleanup(fmt.Errorf("proxy: redis listen %s: %w", cfg.RedisListen, lerr))
		}
		p.redisTCPListener = ln
		startAccept(ln, p.handleRedisConn)
	}

	if cfg.RedisUDS != "" {
		ln, lerr := listenUnix(cfg.RedisUDS)
		if lerr != nil {
			return cleanup(fmt.Errorf("proxy: redis uds %s: %w", cfg.RedisUDS, lerr))
		}
		p.redisUDSListener, p.redisUDSPath = ln, cfg.RedisUDS
		p.udsFiles = append(p.udsFiles, cfg.RedisUDS)
		startAccept(ln, p.handleRedisConn)
	}

	if cfg.HTTPListen != "" {
		ln, lerr := net.Listen("tcp", cfg.HTTPListen)
		if lerr != nil {
			return cleanup(fmt.Errorf("proxy: http listen %s: %w", cfg.HTTPListen, lerr))
		}
		p.httpListener = ln
		p.httpServer = &http.Server{
			Handler:           p.httpHandler(),
			ReadHeaderTimeout: 30 * time.Second,
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			_ = p.httpServer.Serve(ln)
		}()
	}

	return p, nil
}

func (p *Proxy) acceptLoop(ln net.Listener, handler func(net.Conn)) {
	defer p.wg.Done()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		p.trackConn(c)
		p.wg.Add(1)
		go func(conn net.Conn) {
			defer p.wg.Done()
			defer p.untrackConn(conn)
			handler(conn)
		}(c)
	}
}

func (p *Proxy) trackConn(c net.Conn) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = c.Close()
		return
	}
	p.activeConn[c] = struct{}{}
	p.mu.Unlock()
}

func (p *Proxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.activeConn, c)
	p.mu.Unlock()
}

func listenerAddr(ln net.Listener) string {
	if ln == nil {
		return ""
	}
	return ln.Addr().String()
}

func (p *Proxy) PGAddr() string       { return listenerAddr(p.pgTCPListener) }
func (p *Proxy) PGUDSPath() string    { return p.pgUDSPath }
func (p *Proxy) RedisAddr() string    { return listenerAddr(p.redisTCPListener) }
func (p *Proxy) RedisUDSPath() string { return p.redisUDSPath }
func (p *Proxy) HTTPAddr() string     { return listenerAddr(p.httpListener) }

func (p *Proxy) Stats() Stats {
	return Stats{
		Steps:          p.emitter.Steps(),
		Records:        p.emitter.Records(),
		PGQueries:      p.pgQueries.Load(),
		RedisCommands:  p.redisCommands.Load(),
		HTTPRequests:   p.httpRequests.Load(),
		FaultsInjected: p.faults.totalFired.Load(),
		DroppedFrames:  p.emitter.Dropped(),
	}
}

func (p *Proxy) Capsules() []string { return p.emitter.Capsules() }

func (p *Proxy) Flush() (string, error) { return p.emitter.FlushCapsule() }

// Close stops all listeners, closes active connections, flushes capsules, and closes the ring.
func (p *Proxy) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	close(p.closeCh)
	conns := make([]net.Conn, 0, len(p.activeConn))
	for c := range p.activeConn {
		conns = append(conns, c)
	}
	p.mu.Unlock()

	for _, ln := range []net.Listener{p.pgTCPListener, p.pgUDSListener, p.redisTCPListener, p.redisUDSListener, p.httpListener} {
		if ln != nil {
			_ = ln.Close()
		}
	}
	if p.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = p.httpServer.Shutdown(ctx)
		cancel()
	}
	for _, c := range conns {
		_ = c.Close()
	}

	p.wg.Wait()

	for _, sock := range p.udsFiles {
		_ = os.Remove(sock)
	}
	return p.emitter.Close()
}

func parseDialTarget(raw, defaultPort string) (network, addr string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("empty target")
	}
	if strings.HasPrefix(raw, "unix://") {
		p := strings.TrimPrefix(raw, "unix://")
		if p == "" {
			return "", "", errors.New("empty unix socket path")
		}
		return "unix", p, nil
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "./") {
		return "unix", raw, nil
	}
	if strings.Contains(raw, "://") {
		u, uerr := url.Parse(raw)
		if uerr != nil {
			return "", "", uerr
		}
		if host := u.Query().Get("host"); host != "" && strings.HasPrefix(host, "/") {
			port := u.Port()
			if port == "" {
				port = defaultPort
			}
			return "unix", filepath.Join(host, ".s.PGSQL."+port), nil
		}
		h := u.Hostname()
		if h == "" {
			h = "127.0.0.1"
		}
		port := u.Port()
		if port == "" {
			port = defaultPort
		}
		return "tcp", net.JoinHostPort(h, port), nil
	}
	if _, _, splitErr := net.SplitHostPort(raw); splitErr == nil {
		return "tcp", raw, nil
	}
	return "tcp", net.JoinHostPort(raw, defaultPort), nil
}

func parseHTTPTarget(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Host == "" {
		return nil, fmt.Errorf("missing host in %q", raw)
	}
	return u, nil
}

func resolvePGUDSPath(uds string, port int) (string, error) {
	uds = strings.TrimSpace(uds)
	if uds == "" {
		return "", errors.New("proxy: empty --pg-uds")
	}
	if port <= 0 {
		port = 5432
	}
	if strings.HasSuffix(uds, "/") {
		if err := os.MkdirAll(uds, 0o755); err != nil {
			return "", err
		}
		return filepath.Join(uds, fmt.Sprintf(".s.PGSQL.%d", port)), nil
	}
	if st, err := os.Stat(uds); err == nil && st.IsDir() {
		return filepath.Join(uds, fmt.Sprintf(".s.PGSQL.%d", port)), nil
	}
	return uds, nil
}

func listenUnix(sockPath string) (net.Listener, error) {
	if dir := filepath.Dir(sockPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if st, err := os.Lstat(sockPath); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("path %s exists and is not a socket", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, err
		}
	}
	return net.Listen("unix", sockPath)
}

type gatewayRequest struct {
	Driver        string   `json:"driver"`
	Op            string   `json:"op"`
	NormalizedOp  string   `json:"normalized_op"`
	KeyArgs       []string `json:"key_args,omitempty"`
	OpFingerprint string   `json:"op_fingerprint"`
	Args          []string `json:"args,omitempty"`
	Request       any      `json:"request,omitempty"`
}

func marshalGatewayRequest(driver, op, normOp string, keyArgs, args []string, req any) []byte {
	b, _ := json.Marshal(gatewayRequest{
		Driver:        driver,
		Op:            op,
		NormalizedOp:  normOp,
		KeyArgs:       keyArgs,
		OpFingerprint: computeFingerprint(driver, normOp, keyArgs),
		Args:          args,
		Request:       req,
	})
	return b
}

func computeFingerprint(driver, normalizedOp string, keyArgs []string) string {
	h := sha256.New()
	writePart := func(s string) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	writePart(strings.ToLower(strings.TrimSpace(driver)))
	writePart(normalizedOp)
	for _, k := range keyArgs {
		writePart(k)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func rawBidirectionalCopy(clientBR *bufio.Reader, client net.Conn, upBR *bufio.Reader, upstream net.Conn) {
	copyOne := func(dst net.Conn, br *bufio.Reader, src net.Conn, wg *sync.WaitGroup) {
		defer wg.Done()
		var r io.Reader = src
		if br != nil {
			r = br
		}
		_, _ = io.Copy(dst, r)
		if tc, ok := dst.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go copyOne(upstream, clientBR, client, &wg)
	go copyOne(client, upBR, upstream, &wg)
	wg.Wait()
}
