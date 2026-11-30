package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

// ProxyFaultRule defines one deterministic fault injection rule on a FaultProxy.
type ProxyFaultRule struct {
	AtStep     int    `json:"at_step"`     // 1-based request count (or runner step when MatchByStep is true)
	Count      int    `json:"count"`       // how many consecutive matches (default 1)
	Spec       string `json:"spec"`        // timeout, reset, status=503|409, duplicate, reorder, delay=Nms
	MatchCount int    `json:"-"`           // internal counter for deterministic status rotation
}

// ProxyOptions configures a FaultProxy instance.
type ProxyOptions struct {
	Name            string
	Service         string
	Mode            string // "http" (default) or "tcp"
	ListenAddr      string // e.g. "127.0.0.1:0"
	TargetAddr      string // e.g. "127.0.0.1:8080" or "http://127.0.0.1:8080"
	CapturePath     string // optional path to write a valid .kavach v0.2 journal
	MatchByStep     bool
	Rules           []ProxyFaultRule
	TimeoutDuration time.Duration // duration to hold on "timeout" fault (default 2s)
	ReorderWait     time.Duration // max wait for next request on "reorder" fault (default 250ms)
}

// ProxyStats reports runtime counters for a FaultProxy.
type ProxyStats struct {
	Requests        int64 `json:"requests"`
	FaultsInjected  int64 `json:"faults_injected"`
	CapturedRecords int64 `json:"captured_records"`
}

// FaultProxy is a transparent HTTP or TCP reverse proxy that injects
// deterministic faults and optionally captures traffic into a .kavach v0.2
// journal file.
type FaultProxy struct {
	opts      ProxyOptions
	targetURL *url.URL

	ln       net.Listener
	httpSrv  *http.Server
	client   *http.Client
	closed   chan struct{}
	closeOnce sync.Once
	wg       sync.WaitGroup

	reqSeq        atomic.Int64
	currentStep   atomic.Int64
	faultsApplied atomic.Int64
	capturedRecs  atomic.Int64

	rulesMu sync.Mutex
	rules   []ProxyFaultRule

	reorderMu      sync.Mutex
	reorderWaiters []chan struct{}

	jmu sync.Mutex
	jf  *journal.File
}

// NewFaultProxy creates and starts a listening FaultProxy (HTTP or TCP).
func NewFaultProxy(opts ProxyOptions) (*FaultProxy, error) {
	if opts.Mode == "" {
		opts.Mode = "http"
	}
	opts.Mode = strings.ToLower(opts.Mode)
	if opts.Mode != "http" && opts.Mode != "tcp" {
		return nil, fmt.Errorf("compose: unsupported proxy mode %q", opts.Mode)
	}
	if opts.ListenAddr == "" {
		opts.ListenAddr = "127.0.0.1:0"
	}
	if opts.TargetAddr == "" {
		return nil, errors.New("compose: proxy TargetAddr is required")
	}
	if opts.Service == "" {
		opts.Service = opts.Name
	}
	if opts.Service == "" {
		opts.Service = "proxy"
	}
	if opts.Name == "" {
		opts.Name = opts.Service
	}
	if opts.TimeoutDuration <= 0 {
		opts.TimeoutDuration = 2 * time.Second
	}
	if opts.ReorderWait <= 0 {
		opts.ReorderWait = 250 * time.Millisecond
	}

	var parsedURL *url.URL
	if opts.Mode == "http" {
		rawTarget := opts.TargetAddr
		if !strings.Contains(rawTarget, "://") {
			rawTarget = "http://" + rawTarget
		}
		var err error
		parsedURL, err = url.Parse(rawTarget)
		if err != nil {
			return nil, fmt.Errorf("compose: invalid target addr %q: %w", opts.TargetAddr, err)
		}
	}

	p := &FaultProxy{
		opts:      opts,
		targetURL: parsedURL,
		closed:    make(chan struct{}),
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	p.SetRules(opts.Rules)

	if opts.CapturePath != "" {
		if err := p.openJournal(opts.CapturePath); err != nil {
			return nil, err
		}
	}

	ln, err := net.Listen("tcp", opts.ListenAddr)
	if err != nil {
		p.closeJournal()
		return nil, fmt.Errorf("compose: proxy listen %s: %w", opts.ListenAddr, err)
	}
	p.ln = ln

	if opts.Mode == "http" {
		p.httpSrv = &http.Server{
			Handler: p,
		}
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			_ = p.httpSrv.Serve(ln)
		}()
	} else {
		p.wg.Add(1)
		go p.serveTCP()
	}

	return p, nil
}

func (p *FaultProxy) openJournal(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("compose: create capsule dir: %w", err)
	}
	meta := journal.Meta{
		Service:     p.opts.Service,
		Start:       journal.StartGenesis,
		Compression: journal.CompressionZstd,
		Producer:    "kavach-compose-proxy",
		RecordedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	jf, err := journal.OpenFile(path, meta, journal.FileOptions{})
	if err != nil {
		return fmt.Errorf("compose: open capsule %s: %w", path, err)
	}
	facts := []journal.Fact{
		{Key: "KAVACH_PROXY_MODE", Form: journal.FactValue, Value: []byte(p.opts.Mode)},
		{Key: "KAVACH_PROXY_SERVICE", Form: journal.FactValue, Value: []byte(p.opts.Service)},
		{Key: "KAVACH_PROXY_TARGET", Form: journal.FactValue, Value: []byte(p.opts.TargetAddr)},
	}
	journal.SortFacts(facts)
	if _, err := jf.Append(journal.Record{
		Type:  journal.TypeEnvironment,
		Flags: journal.FlagCritical,
		Facts: facts,
	}); err != nil {
		_ = jf.Close()
		return fmt.Errorf("compose: write genesis env: %w", err)
	}
	p.capturedRecs.Add(1)
	p.jf = jf
	return nil
}

func (p *FaultProxy) closeJournal() error {
	p.jmu.Lock()
	defer p.jmu.Unlock()
	if p.jf == nil {
		return nil
	}
	err := p.jf.Close()
	p.jf = nil
	return err
}

// Addr returns the listener address (e.g. "127.0.0.1:54321").
func (p *FaultProxy) Addr() string {
	if p.ln == nil {
		return ""
	}
	return p.ln.Addr().String()
}

// URL returns the HTTP base URL for HTTP-mode proxies.
func (p *FaultProxy) URL() string {
	return "http://" + p.Addr()
}

// SetStep updates the logical workload step for MatchByStep rules.
func (p *FaultProxy) SetStep(step int) {
	p.currentStep.Store(int64(step))
}

// SetRules replaces the active fault injection rules.
func (p *FaultProxy) SetRules(rules []ProxyFaultRule) {
	p.rulesMu.Lock()
	defer p.rulesMu.Unlock()
	copied := make([]ProxyFaultRule, len(rules))
	for i, r := range rules {
		if r.Count <= 0 {
			r.Count = 1
		}
		copied[i] = r
	}
	p.rules = copied
}

// RulesFromSchedule extracts ProxyFaultRules for service from sched.
func RulesFromSchedule(sched Schedule, service string) []ProxyFaultRule {
	var out []ProxyFaultRule
	for _, a := range sched.Actions {
		if a.Kind != KindProxy || a.Service != service {
			continue
		}
		cnt := a.RecoverAfter
		if cnt <= 0 {
			cnt = 1
		}
		out = append(out, ProxyFaultRule{
			AtStep: a.Step,
			Count:  cnt,
			Spec:   a.ProxyFault,
		})
	}
	return out
}

// Stats returns a snapshot of proxy counters.
func (p *FaultProxy) Stats() ProxyStats {
	return ProxyStats{
		Requests:        p.reqSeq.Load(),
		FaultsInjected:  p.faultsApplied.Load(),
		CapturedRecords: p.capturedRecs.Load(),
	}
}

// Close shuts down the proxy and flushes/closes any open .kavach capsule.
func (p *FaultProxy) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		close(p.closed)
		p.wakeReorderWaiters()
		if p.httpSrv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = p.httpSrv.Shutdown(ctx)
			cancel()
		}
		if p.ln != nil {
			_ = p.ln.Close()
		}
		p.wg.Wait()
		closeErr = p.closeJournal()
	})
	return closeErr
}

func (p *FaultProxy) matchRule(reqSeq int64) (string, int, bool) {
	key := reqSeq
	if p.opts.MatchByStep {
		step := p.currentStep.Load()
		if step > 0 {
			key = step
		}
	}
	p.rulesMu.Lock()
	defer p.rulesMu.Unlock()
	for i := range p.rules {
		r := &p.rules[i]
		if key >= int64(r.AtStep) && key < int64(r.AtStep+r.Count) {
			idx := r.MatchCount
			r.MatchCount++
			return r.Spec, idx, true
		}
	}
	return "", 0, false
}

func (p *FaultProxy) popReorderWaiters() []chan struct{} {
	p.reorderMu.Lock()
	defer p.reorderMu.Unlock()
	if len(p.reorderWaiters) == 0 {
		return nil
	}
	waiters := p.reorderWaiters
	p.reorderWaiters = nil
	return waiters
}

func (p *FaultProxy) pushReorderWaiter() chan struct{} {
	ch := make(chan struct{})
	p.reorderMu.Lock()
	p.reorderWaiters = append(p.reorderWaiters, ch)
	p.reorderMu.Unlock()
	return ch
}

func (p *FaultProxy) wakeReorderWaiters() {
	for _, ch := range p.popReorderWaiters() {
		close(ch)
	}
}

// ServeHTTP handles proxied HTTP requests, deterministic fault injection, and capsule capture.
func (p *FaultProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqSeq := p.reqSeq.Add(1)
	arrivalNanos := time.Now().UTC().UnixNano()

	reqBody, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		http.Error(w, "failed reading request body", http.StatusBadRequest)
		return
	}

	faultSpec, matchIdx, hasFault := p.matchRule(reqSeq)

	// If another request is waiting to be reordered behind this one, release it
	// only after this request finishes forwarding to upstream.
	var pendingToWake []chan struct{}
	if !hasFault || faultSpec != "reorder" {
		pendingToWake = p.popReorderWaiters()
	}
	defer func() {
		for _, ch := range pendingToWake {
			close(ch)
		}
	}()

	if hasFault {
		p.faultsApplied.Add(1)
		switch {
		case faultSpec == "timeout":
			p.handleHTTPTimeout(w, r, reqSeq, arrivalNanos, reqBody)
			return
		case faultSpec == "reset":
			p.handleHTTPReset(w, r, reqSeq, arrivalNanos, reqBody)
			return
		case strings.HasPrefix(faultSpec, "status="):
			p.handleHTTPStatus(w, r, reqSeq, arrivalNanos, reqBody, faultSpec, matchIdx)
			return
		case faultSpec == "duplicate":
			p.handleHTTPDuplicate(w, r, reqSeq, arrivalNanos, reqBody)
			return
		case faultSpec == "reorder":
			waitCh := p.pushReorderWaiter()
			timer := time.NewTimer(p.opts.ReorderWait)
			select {
			case <-waitCh:
			case <-timer.C:
			case <-r.Context().Done():
			case <-p.closed:
			}
			timer.Stop()
			p.forwardHTTPAndRecord(w, r, reqSeq, arrivalNanos, reqBody, "reorder")
			return
		case strings.HasPrefix(faultSpec, "delay="):
			d, _ := time.ParseDuration(strings.TrimPrefix(faultSpec, "delay="))
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-p.closed:
				timer.Stop()
				return
			}
			p.forwardHTTPAndRecord(w, r, reqSeq, arrivalNanos, reqBody, faultSpec)
			return
		}
	}

	p.forwardHTTPAndRecord(w, r, reqSeq, arrivalNanos, reqBody, "")
}

func (p *FaultProxy) handleHTTPTimeout(w http.ResponseWriter, r *http.Request, seq, arrivalNanos int64, reqBody []byte) {
	timer := time.NewTimer(p.opts.TimeoutDuration)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
	case <-p.closed:
	case <-timer.C:
	}

	p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, http.StatusGatewayTimeout, nil, []byte("upstream timeout (fault injected)"), "timeout", "timeout")

	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	http.Error(w, "gateway timeout (kavach fault)", http.StatusGatewayTimeout)
}

func (p *FaultProxy) handleHTTPReset(w http.ResponseWriter, r *http.Request, seq, arrivalNanos int64, reqBody []byte) {
	p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, 0, nil, nil, "connection reset by peer", "reset")
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = conn.Close()
			return
		}
	}
	http.Error(w, "connection reset (kavach fault)", http.StatusBadGateway)
}

func (p *FaultProxy) handleHTTPStatus(w http.ResponseWriter, r *http.Request, seq, arrivalNanos int64, reqBody []byte, spec string, matchIdx int) {
	codes := strings.Split(strings.TrimPrefix(spec, "status="), "|")
	codeStr := codes[matchIdx%len(codes)]
	code, err := strconv.Atoi(codeStr)
	if err != nil {
		code = http.StatusServiceUnavailable
	}
	respBody := []byte(fmt.Sprintf(`{"error":"kavach injected status %d"}`, code))
	hdr := http.Header{"Content-Type": []string{"application/json"}}
	p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, code, hdr, respBody, fmt.Sprintf("http %d", code), spec)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(respBody)
}

func (p *FaultProxy) handleHTTPDuplicate(w http.ResponseWriter, r *http.Request, seq, arrivalNanos int64, reqBody []byte) {
	status1, hdr1, body1, err1 := p.doForwardHTTP(r, reqBody)
	status2, hdr2, body2, err2 := p.doForwardHTTP(r, reqBody)

	// Prefer returning the second response if it succeeded (or first if second errored).
	status, hdr, body, ferr := status2, hdr2, body2, err2
	if ferr != nil && err1 == nil {
		status, hdr, body, ferr = status1, hdr1, body1, err1
	}
	errStr := ""
	if ferr != nil {
		errStr = ferr.Error()
		p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, http.StatusBadGateway, nil, nil, errStr, "duplicate")
		http.Error(w, ferr.Error(), http.StatusBadGateway)
		return
	}
	p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, status, hdr, body, "", "duplicate")
	writeHTTPResponse(w, status, hdr, body)
}

func (p *FaultProxy) forwardHTTPAndRecord(w http.ResponseWriter, r *http.Request, seq, arrivalNanos int64, reqBody []byte, faultSpec string) {
	status, hdr, body, err := p.doForwardHTTP(r, reqBody)
	if err != nil {
		p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, http.StatusBadGateway, nil, nil, err.Error(), faultSpec)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	p.recordHTTPCapture(seq, arrivalNanos, r, reqBody, status, hdr, body, "", faultSpec)
	writeHTTPResponse(w, status, hdr, body)
}

func (p *FaultProxy) doForwardHTTP(r *http.Request, reqBody []byte) (int, http.Header, []byte, error) {
	outURL := *p.targetURL
	outURL.Path = singleJoiningSlash(p.targetURL.Path, r.URL.Path)
	outURL.RawQuery = r.URL.RawQuery

	req, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), bytes.NewReader(reqBody))
	if err != nil {
		return 0, nil, nil, err
	}
	for k, vals := range r.Header {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, body, nil
}

func writeHTTPResponse(w http.ResponseWriter, status int, hdr http.Header, body []byte) {
	for k, vals := range hdr {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func singleJoiningSlash(a, b string) string {
	aslash := strings.HasSuffix(a, "/")
	bslash := strings.HasPrefix(b, "/")
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		if b == "" {
			return a
		}
		return a + "/" + b
	}
	return a + b
}

type capturedHTTPPayload struct {
	Seq     int64             `json:"seq"`
	Method  string            `json:"method,omitempty"`
	Path    string            `json:"path,omitempty"`
	Query   string            `json:"query,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
	Status  int               `json:"status,omitempty"`
	Fault   string            `json:"fault,omitempty"`
	Error   string            `json:"error,omitempty"`
}

func (p *FaultProxy) recordHTTPCapture(seq, arrivalNanos int64, r *http.Request, reqBody []byte, status int, respHdr http.Header, respBody []byte, errStr, faultSpec string) {
	p.jmu.Lock()
	defer p.jmu.Unlock()
	if p.jf == nil {
		return
	}

	reqHeaders := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		reqHeaders[k] = strings.Join(vals, ", ")
	}
	reqJSON, _ := json.Marshal(capturedHTTPPayload{
		Seq:     seq,
		Method:  r.Method,
		Path:    r.URL.Path,
		Query:   r.URL.RawQuery,
		Headers: reqHeaders,
		Body:    string(reqBody),
		Fault:   faultSpec,
	})

	respHeaders := make(map[string]string, len(respHdr))
	for k, vals := range respHdr {
		respHeaders[k] = strings.Join(vals, ", ")
	}
	respJSON, _ := json.Marshal(capturedHTTPPayload{
		Seq:     seq,
		Status:  status,
		Headers: respHeaders,
		Body:    string(respBody),
		Fault:   faultSpec,
		Error:   errStr,
	})

	records := []journal.Record{
		{
			Type:      journal.TypeClock,
			UnixNanos: arrivalNanos,
		},
		{
			Type:     journal.TypeInput,
			Source:   "http:" + r.Method,
			Position: strconv.FormatInt(seq, 10),
			Data:     reqJSON,
		},
		{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  p.opts.Service,
			Request:  reqJSON,
			Response: respJSON,
			Error:    errStr,
			Scope:    journal.ScopeRemote,
		},
		{
			Type:  journal.TypeOutput,
			Sink:  "http:response",
			Data:  respJSON,
			Scope: journal.ScopeRemote,
		},
	}
	for _, rec := range records {
		if _, err := p.jf.Append(rec); err == nil {
			p.capturedRecs.Add(1)
		}
	}
}

// --- TCP Proxy Mode ---

func (p *FaultProxy) serveTCP() {
	defer p.wg.Done()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			p.handleTCPConn(c)
		}(conn)
	}
}

func (p *FaultProxy) handleTCPConn(client net.Conn) {
	defer client.Close()
	seq := p.reqSeq.Add(1)
	arrivalNanos := time.Now().UTC().UnixNano()

	faultSpec, _, hasFault := p.matchRule(seq)
	var pendingToWake []chan struct{}
	if !hasFault || faultSpec != "reorder" {
		pendingToWake = p.popReorderWaiters()
	}
	defer func() {
		for _, ch := range pendingToWake {
			close(ch)
		}
	}()

	if hasFault {
		p.faultsApplied.Add(1)
		switch {
		case faultSpec == "reset":
			if tcp, ok := client.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			p.recordTCPCapture(seq, arrivalNanos, nil, nil, "connection reset by peer", "reset")
			return
		case faultSpec == "timeout":
			timer := time.NewTimer(p.opts.TimeoutDuration)
			select {
			case <-timer.C:
			case <-p.closed:
			}
			timer.Stop()
			p.recordTCPCapture(seq, arrivalNanos, nil, nil, "timeout", "timeout")
			return
		case faultSpec == "reorder":
			waitCh := p.pushReorderWaiter()
			timer := time.NewTimer(p.opts.ReorderWait)
			select {
			case <-waitCh:
			case <-timer.C:
			case <-p.closed:
			}
			timer.Stop()
		case strings.HasPrefix(faultSpec, "delay="):
			d, _ := time.ParseDuration(strings.TrimPrefix(faultSpec, "delay="))
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-p.closed:
				timer.Stop()
				return
			}
			timer.Stop()
		}
	}

	upstream, err := net.DialTimeout("tcp", p.opts.TargetAddr, 5*time.Second)
	if err != nil {
		p.recordTCPCapture(seq, arrivalNanos, nil, nil, err.Error(), faultSpec)
		return
	}
	defer upstream.Close()

	var reqBuf, respBuf bytes.Buffer
	var bufMu sync.Mutex

	var wg sync.WaitGroup
	wg.Add(2)

	// client -> upstream (with duplicate support for initial payload)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		first := true
		for {
			n, rerr := client.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				bufMu.Lock()
				reqBuf.Write(chunk)
				bufMu.Unlock()
				if _, werr := upstream.Write(chunk); werr != nil {
					break
				}
				if first && hasFault && faultSpec == "duplicate" {
					_, _ = upstream.Write(chunk)
				}
				first = false
			}
			if rerr != nil {
				break
			}
		}
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()

	// upstream -> client
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := upstream.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				bufMu.Lock()
				respBuf.Write(chunk)
				bufMu.Unlock()
				if _, werr := client.Write(chunk); werr != nil {
					break
				}
			}
			if rerr != nil {
				break
			}
		}
		if tcp, ok := client.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()

	wg.Wait()
	bufMu.Lock()
	reqBytes := append([]byte(nil), reqBuf.Bytes()...)
	respBytes := append([]byte(nil), respBuf.Bytes()...)
	bufMu.Unlock()
	p.recordTCPCapture(seq, arrivalNanos, reqBytes, respBytes, "", faultSpec)
}

func (p *FaultProxy) recordTCPCapture(seq, arrivalNanos int64, reqBytes, respBytes []byte, errStr, faultSpec string) {
	p.jmu.Lock()
	defer p.jmu.Unlock()
	if p.jf == nil {
		return
	}
	records := []journal.Record{
		{
			Type:      journal.TypeClock,
			UnixNanos: arrivalNanos,
		},
		{
			Type:     journal.TypeInput,
			Source:   "tcp",
			Position: strconv.FormatInt(seq, 10),
			Data:     reqBytes,
		},
		{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  p.opts.Service,
			Request:  reqBytes,
			Response: respBytes,
			Error:    errStr,
			Scope:    journal.ScopeRemote,
		},
		{
			Type:  journal.TypeOutput,
			Sink:  "tcp:response",
			Data:  respBytes,
			Scope: journal.ScopeRemote,
		},
	}
	if faultSpec != "" {
		records[2].Gateway = p.opts.Service + ":" + faultSpec
	}
	for _, rec := range records {
		if _, err := p.jf.Append(rec); err == nil {
			p.capturedRecs.Add(1)
		}
	}
}
