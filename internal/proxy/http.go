package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/journal"
)

const httpMaxBodyBytes = 4 << 20

type httpRecordedReq struct {
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	RawQuery string            `json:"raw_query,omitempty"`
	Host     string            `json:"host,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	BodyJSON json.RawMessage   `json:"body_json,omitempty"`
	Body     []byte            `json:"body,omitempty"`
}

type httpRecordedResp struct {
	StatusCode int               `json:"status_code"`
	Status     string            `json:"status,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	BodyJSON   json.RawMessage   `json:"body_json,omitempty"`
	Body       []byte            `json:"body,omitempty"`
	Error      string            `json:"error,omitempty"`
}

func (p *Proxy) httpHandler() http.Handler {
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seq := p.httpRequests.Add(1)
		arrival := time.Now().UTC().UnixNano()

		if r.Method == http.MethodConnect {
			p.handleHTTPConnect(w, r, seq, arrival)
			return
		}

		reqBody, err := readLimitedBody(r.Body, httpMaxBodyBytes)
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}

		if p.faults.NextHTTP() {
			p.recordHTTPDrop(seq, arrival, r, reqBody)
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, herr := hj.Hijack(); herr == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "connection dropped by kavach proxy", http.StatusBadGateway)
			return
		}

		targetURL := p.resolveHTTPTargetURL(r)
		if targetURL == nil {
			http.Error(w, "kavach proxy: no --http-target and request URL is relative", http.StatusBadGateway)
			return
		}

		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), bytes.NewReader(reqBody))
		if err != nil {
			p.recordHTTPStep(seq, arrival, r, targetURL, reqBody, http.StatusBadGateway, "", nil, nil, err.Error())
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		copyHTTPHeaders(outReq.Header, r.Header)
		stripHopByHopHeaders(outReq.Header)
		if p.httpTargetURL != nil {
			outReq.Host = p.httpTargetURL.Host
		} else {
			outReq.Host = targetURL.Host
		}

		resp, doErr := client.Do(outReq)
		if doErr != nil {
			p.recordHTTPStep(seq, arrival, r, targetURL, reqBody, http.StatusBadGateway, "", nil, nil, doErr.Error())
			http.Error(w, doErr.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		respBody, rerr := readLimitedBody(resp.Body, httpMaxBodyBytes)
		if rerr != nil {
			p.recordHTTPStep(seq, arrival, r, targetURL, reqBody, http.StatusBadGateway, "", nil, nil, rerr.Error())
			http.Error(w, rerr.Error(), http.StatusBadGateway)
			return
		}

		p.recordHTTPStep(seq, arrival, r, targetURL, reqBody, resp.StatusCode, resp.Status, resp.Header, respBody, "")

		copyHTTPHeaders(w.Header(), resp.Header)
		stripHopByHopHeaders(w.Header())
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	})
}

func (p *Proxy) handleHTTPConnect(w http.ResponseWriter, r *http.Request, seq, arrival int64) {
	if p.faults.NextHTTP() {
		p.recordHTTPDrop(seq, arrival, r, nil)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, herr := hj.Hijack(); herr == nil {
				_ = conn.Close()
				return
			}
		}
		http.Error(w, "connection dropped by kavach proxy", http.StatusBadGateway)
		return
	}

	upstream, err := net.DialTimeout("tcp", r.Host, 10*time.Second)
	if err != nil {
		p.recordHTTPStep(seq, arrival, r, r.URL, nil, http.StatusBadGateway, "", nil, nil, err.Error())
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, bufRW, err := hj.Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer clientConn.Close()

	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	p.recordHTTPStep(seq, arrival, r, r.URL, nil, http.StatusOK, "200 Connection Established", nil, nil, "")
	rawBidirectionalCopy(bufRW.Reader, clientConn, nil, upstream)
}

func (p *Proxy) resolveHTTPTargetURL(r *http.Request) *url.URL {
	if p.httpTargetURL != nil {
		u := *p.httpTargetURL
		u.Path = joinURLPath(p.httpTargetURL.Path, r.URL.Path)
		u.RawQuery = r.URL.RawQuery
		return &u
	}
	if r.URL != nil && r.URL.IsAbs() {
		cp := *r.URL
		return &cp
	}
	if r.Host != "" {
		return &url.URL{
			Scheme:   "http",
			Host:     r.Host,
			Path:     r.URL.Path,
			RawQuery: r.URL.RawQuery,
		}
	}
	return nil
}

func (p *Proxy) recordHTTPDrop(seq, arrival int64, r *http.Request, reqBody []byte) {
	u := p.resolveHTTPTargetURL(r)
	p.recordHTTPStep(seq, arrival, r, u, reqBody, 0, "", nil, nil, "connection dropped by fault injection")
}

func (p *Proxy) recordHTTPStep(
	seq, arrival int64,
	r *http.Request,
	target *url.URL,
	reqBody []byte,
	statusCode int,
	statusText string,
	respHdr http.Header,
	respBody []byte,
	errStr string,
) {
	method := strings.ToUpper(r.Method)
	if method == "" {
		method = http.MethodGet
	}
	path := r.URL.Path
	rawQuery := r.URL.RawQuery
	host := r.Host
	if target != nil {
		if target.Host != "" {
			host = target.Host
		}
		if target.Path != "" {
			path = target.Path
		}
		if target.RawQuery != "" {
			rawQuery = target.RawQuery
		}
	}
	hostPath := host + path
	op := method + " " + hostPath

	var keyArgs []string
	keyArgs = append(keyArgs, hostPath)
	if rawQuery != "" {
		keyArgs = append(keyArgs, rawQuery)
	}
	if len(reqBody) > 0 {
		sum := sha256.Sum256(reqBody)
		keyArgs = append(keyArgs, "body:"+hex.EncodeToString(sum[:8]))
	}

	reqEnv := httpRecordedReq{
		Method:   method,
		Path:     path,
		RawQuery: rawQuery,
		Host:     host,
		Headers:  flattenHTTPHeader(r.Header),
	}
	assignRecordedBody(&reqEnv.BodyJSON, &reqEnv.Body, reqBody)
	inputData, _ := json.Marshal(reqEnv)

	gwReqData, _ := json.Marshal(struct {
		Driver        string   `json:"driver"`
		Op            string   `json:"op"`
		NormalizedOp  string   `json:"normalized_op"`
		KeyArgs       []string `json:"key_args,omitempty"`
		OpFingerprint string   `json:"op_fingerprint"`
		Request       any      `json:"request,omitempty"`
	}{
		Driver:        "http",
		Op:            op,
		NormalizedOp:  op,
		KeyArgs:       keyArgs,
		OpFingerprint: computeFingerprint("http", op, keyArgs),
		Request:       reqEnv,
	})

	respEnv := httpRecordedResp{
		StatusCode: statusCode,
		Status:     statusText,
		Headers:    flattenHTTPHeader(respHdr),
		Error:      errStr,
	}
	assignRecordedBody(&respEnv.BodyJSON, &respEnv.Body, respBody)
	respData, _ := json.Marshal(respEnv)

	inputRec := journal.Record{
		Type:     journal.TypeInput,
		Source:   "http:" + method + " " + path,
		Position: strconv.FormatInt(seq, 10),
		Data:     inputData,
	}

	interior := []journal.Record{
		{
			Type:     journal.TypeGateway,
			Flags:    journal.FlagCritical,
			Gateway:  "http:" + op,
			Request:  gwReqData,
			Response: respData,
			Error:    errStr,
			Scope:    journal.ScopeRemote,
		},
		{
			Type:  journal.TypeOutput,
			Sink:  "http:response",
			Data:  respData,
			Scope: journal.ScopeRemote,
		},
	}

	if errStr != "" || statusCode >= 500 {
		msg := errStr
		if msg == "" {
			msg = fmt.Sprintf("http status %d", statusCode)
		}
		interior = append(interior, journal.Record{
			Type:    journal.TypeMarker,
			Flags:   journal.FlagCritical,
			Kind:    journal.MarkerError,
			Message: msg,
		})
	}

	_ = p.emitter.EmitStep(arrival, inputRec, interior...)
}

func readLimitedBody(rc io.ReadCloser, maxBytes int64) ([]byte, error) {
	if rc == nil || rc == http.NoBody {
		return nil, nil
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, maxBytes))
}

func flattenHTTPHeader(h http.Header) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, vals := range h {
		out[k] = strings.Join(vals, ", ")
	}
	return out
}

func copyHTTPHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func stripHopByHopHeaders(h http.Header) {
	for _, k := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive",
		"Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailers", "Transfer-Encoding", "Upgrade",
	} {
		h.Del(k)
	}
}

func joinURLPath(a, b string) string {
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

func assignRecordedBody(dstJSON *json.RawMessage, dstRaw *[]byte, body []byte) {
	if len(body) == 0 {
		return
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		cp := make([]byte, len(trimmed))
		copy(cp, trimmed)
		*dstJSON = cp
		return
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	*dstRaw = cp
}
