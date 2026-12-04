package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/journal"
)

// KindSchrodingerFault is the fault-injection variant kind for paired
// pre-commit / post-commit outbound mutating HTTP/RPC fault schedules.
const KindSchrodingerFault = "schrodinger"

const (
	schrodingerPreCommitTag  = "schrodinger_pre_commit"
	schrodingerPostCommitTag = "schrodinger_post_commit"
)

var schrodingerFaultErrors = []string{
	"502 Bad Gateway",
	"504 Gateway Timeout",
	"ECONNRESET",
}

var schrodingerExcludedDrivers = map[string]bool{
	"pg":         true,
	"pgx":        true,
	"postgres":   true,
	"postgresql": true,
	"sql":        true,
	"mysql":      true,
	"sqlite":     true,
	"redis":      true,
	"memcached":  true,
	"kafka":      true,
	"nats":       true,
	"sqs":        true,
	"sns":        true,
	"rabbitmq":   true,
	"amqp":       true,
	"pubsub":     true,
}

var schrodingerHTTPMutatingMethods = map[string]bool{
	"POST":   true,
	"PUT":    true,
	"PATCH":  true,
	"DELETE": true,
}

var schrodingerHTTPReadOnlyMethods = map[string]bool{
	"GET":     true,
	"HEAD":    true,
	"OPTIONS": true,
	"TRACE":   true,
}

var schrodingerRPCReadOnlyPrefixes = []string{
	"get", "list", "describe", "fetch", "read", "check", "lookup",
	"query", "find", "search", "exists", "head", "ping", "health",
	"status", "watch",
}

type schrodingerCallTrace struct {
	StepSeq uint64
	Gateway string
	Request []byte
	Err     string
}

type schrodingerViolation struct {
	Seq    uint64
	Detail string
}

type schrodingerCallMeta struct {
	HasKey        bool
	KeyHeader     string
	KeyValue      string
	CanonicalBody string
	TargetDetail  string
}

func isSchrodingerVariant(j *journal.Journal) bool {
	if j == nil || j.Header.Meta.Variant == nil {
		return false
	}
	v := j.Header.Meta.Variant
	return v.Kind == KindSchrodingerFault ||
		strings.Contains(v.Mutation, schrodingerPreCommitTag) ||
		strings.Contains(v.Mutation, schrodingerPostCommitTag) ||
		strings.HasPrefix(v.Failure, string(StatusAmbiguousDoubleEffect))
}

func isSchrodingerPreCommitVariant(j *journal.Journal) bool {
	if !isSchrodingerVariant(j) {
		return false
	}
	return strings.Contains(j.Header.Meta.Variant.Mutation, schrodingerPreCommitTag)
}

func isSchrodingerPostCommitVariant(j *journal.Journal) bool {
	if !isSchrodingerVariant(j) {
		return false
	}
	v := j.Header.Meta.Variant
	return strings.Contains(v.Mutation, schrodingerPostCommitTag) ||
		strings.HasPrefix(v.Failure, string(StatusAmbiguousDoubleEffect))
}

func isSchrodingerFaultError(errStr string) bool {
	if errStr == "" {
		return false
	}
	lower := strings.ToLower(errStr)
	return strings.Contains(lower, "502") ||
		strings.Contains(lower, "bad gateway") ||
		strings.Contains(lower, "504") ||
		strings.Contains(lower, "gateway timeout") ||
		strings.Contains(lower, "econnreset")
}

// isOutboundMutatingHTTPRPCCall reports whether gateway/req represents an
// outbound mutating HTTP, webhook, or RPC/gRPC call eligible for paired
// Schrodinger pre-commit / post-commit fault injection.
func isOutboundMutatingHTTPRPCCall(gateway string, req []byte) bool {
	drv := driverOf(gateway)
	if drv == "" {
		drv = extractDriverFromJSON(req)
	}
	if schrodingerExcludedDrivers[drv] {
		return false
	}

	switch drv {
	case "http", "https":
		method := extractHTTPMethod(gateway, req)
		return schrodingerHTTPMutatingMethods[method]
	case "webhook":
		method := extractHTTPMethod(gateway, req)
		if schrodingerHTTPReadOnlyMethods[method] {
			return false
		}
		if method == "LIST" || method == "FETCH" || method == "DESCRIBE" || method == "STATUS" || method == "PING" {
			return false
		}
		return true
	case "grpc", "rpc":
		if isExplicitReadOnlyJSON(req) {
			return false
		}
		if m := extractHTTPMethod(gateway, req); schrodingerHTTPReadOnlyMethods[m] {
			return false
		}
		methodName := extractRPCMethodName(gateway, req)
		if methodName != "" && isReadOnlyRPCMethodName(methodName) {
			return false
		}
		return methodName != "" || len(bytes.TrimSpace(req)) > 0
	default:
		method := extractHTTPMethod(gateway, req)
		if schrodingerHTTPMutatingMethods[method] {
			return true
		}
		lowerGW := strings.ToLower(gateway)
		if strings.Contains(lowerGW, "webhook") && !schrodingerHTTPReadOnlyMethods[method] {
			return true
		}
		return false
	}
}

func extractDriverFromJSON(req []byte) string {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(trimmed, &m) != nil {
		return ""
	}
	if d, ok := m["driver"].(string); ok {
		return strings.ToLower(strings.TrimSpace(d))
	}
	return ""
}

func isExplicitReadOnlyJSON(req []byte) bool {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	var m map[string]any
	if json.Unmarshal(trimmed, &m) != nil {
		return false
	}
	if ro, ok := m["read_only"].(bool); ok && ro {
		return true
	}
	if inner, ok := m["request"].(map[string]any); ok {
		if ro, ok := inner["read_only"].(bool); ok && ro {
			return true
		}
	}
	return false
}

func extractHTTPMethod(gateway string, req []byte) string {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil {
			for _, obj := range unwrapRequestMaps(m) {
				for _, k := range []string{"method", "http_method", "verb"} {
					if s, ok := obj[k].(string); ok {
						if w := firstUpperWord(s); w != "" {
							return w
						}
					}
				}
				for _, k := range []string{"normalized_op", "op"} {
					if s, ok := obj[k].(string); ok {
						if w := firstUpperWord(s); w != "" {
							return w
						}
					}
				}
			}
		}
	} else if len(trimmed) > 0 {
		if w := firstUpperWord(string(trimmed)); schrodingerHTTPMutatingMethods[w] || schrodingerHTTPReadOnlyMethods[w] {
			return w
		}
	}
	if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
		rest := strings.TrimSpace(gateway[idx+1:])
		if w := firstUpperWord(rest); w != "" {
			if slash := strings.IndexByte(w, '/'); slash > 0 {
				w = w[:slash]
			}
			return w
		}
	}
	return ""
}

func extractRPCMethodName(gateway string, req []byte) string {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil {
			for _, obj := range unwrapRequestMaps(m) {
				for _, k := range []string{"method", "rpc", "procedure", "op", "normalized_op"} {
					if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
						return lastRPCComponent(s)
					}
				}
			}
		}
	}
	if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
		rest := strings.TrimSpace(gateway[idx+1:])
		if rest != "" {
			return lastRPCComponent(rest)
		}
	}
	return ""
}

func lastRPCComponent(s string) string {
	s = strings.TrimSpace(s)
	if fields := strings.Fields(s); len(fields) > 0 {
		s = fields[len(fields)-1]
	}
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}

func isReadOnlyRPCMethodName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	for _, pref := range schrodingerRPCReadOnlyPrefixes {
		if lower == pref || strings.HasPrefix(lower, pref) {
			if len(lower) == len(pref) {
				return true
			}
			next := name[len(pref)]
			if (next >= 'A' && next <= 'Z') || next == '_' || next == '-' {
				return true
			}
		}
	}
	return false
}

func unwrapRequestMaps(m map[string]any) []map[string]any {
	if reqSub, ok := m["request"].(map[string]any); ok {
		return []map[string]any{reqSub, m}
	}
	return []map[string]any{m}
}

func schrodingerTargetKey(gateway string, req []byte) string {
	drv := driverOf(gateway)
	if drv == "" {
		drv = extractDriverFromJSON(req)
	}
	switch drv {
	case "http", "https":
		method := extractHTTPMethod(gateway, req)
		path := extractHTTPTargetPath(gateway, req)
		if path != "" {
			return drv + ":" + method + " " + path
		}
		if method != "" {
			return drv + ":" + method
		}
	case "webhook":
		path := extractHTTPTargetPath(gateway, req)
		if path != "" {
			return "webhook:" + path
		}
	case "grpc", "rpc":
		if full := extractFullRPCTarget(gateway, req); full != "" {
			return drv + ":" + strings.ToLower(full)
		}
	}
	return strings.ToLower(strings.TrimSpace(gateway))
}

func extractHTTPTargetPath(gateway string, req []byte) string {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil {
			for _, obj := range unwrapRequestMaps(m) {
				for _, k := range []string{"url", "path"} {
					if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
						u := strings.TrimSpace(s)
						if qi := strings.IndexByte(u, '?'); qi >= 0 {
							u = u[:qi]
						}
						return u
					}
				}
			}
		}
	}
	if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
		fields := strings.Fields(strings.TrimSpace(gateway[idx+1:]))
		if len(fields) >= 2 {
			u := fields[1]
			if qi := strings.IndexByte(u, '?'); qi >= 0 {
				u = u[:qi]
			}
			return u
		}
	}
	return ""
}

func extractFullRPCTarget(gateway string, req []byte) string {
	if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
		if rest := strings.TrimSpace(gateway[idx+1:]); rest != "" {
			return rest
		}
	}
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil {
			for _, obj := range unwrapRequestMaps(m) {
				svc, _ := obj["service"].(string)
				meth, _ := obj["method"].(string)
				if svc != "" && meth != "" {
					return svc + "/" + meth
				}
				if meth != "" {
					return meth
				}
			}
		}
	}
	return ""
}

func matchesSchrodingerTarget(a, b schrodingerCallTrace) bool {
	if sameGatewayName(a.Gateway, b.Gateway) {
		return true
	}
	ka := schrodingerTargetKey(a.Gateway, a.Request)
	kb := schrodingerTargetKey(b.Gateway, b.Request)
	return ka != "" && ka == kb
}

func extractSchrodingerCallMeta(gateway string, req []byte) schrodingerCallMeta {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) == 0 {
		return schrodingerCallMeta{}
	}
	drv := driverOf(gateway)
	if drv == "" {
		drv = extractDriverFromJSON(req)
	}

	if trimmed[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
			return extractMetaFromJSONMaps(drv, unwrapRequestMaps(m))
		}
	}

	if headers, body, targetDetail, ok := parseRawHTTPWireRequest(req); ok {
		hdrName, keyVal, hasKey := lookupIdempotencyHeader(headers, false)
		return schrodingerCallMeta{
			HasKey:        hasKey,
			KeyHeader:     hdrName,
			KeyValue:      keyVal,
			CanonicalBody: canonicalBodyFromBytes(body),
			TargetDetail:  targetDetail,
		}
	}

	return schrodingerCallMeta{
		HasKey:        false,
		CanonicalBody: canonicalBodyFromBytes(req),
	}
}

func extractMetaFromJSONMaps(drv string, maps []map[string]any) schrodingerCallMeta {
	var meta schrodingerCallMeta

	// 1. Extract Idempotency-Key / X-Idempotency-Key from headers / metadata maps.
	allowUnderscoreTop := drv == "grpc" || drv == "rpc"
	for _, obj := range maps {
		for _, hdrField := range []string{"headers", "header", "metadata"} {
			if hm, ok := obj[hdrField].(map[string]any); ok {
				if name, val, found := lookupIdempotencyHeader(hm, true); found {
					meta.HasKey = true
					meta.KeyHeader = name
					meta.KeyValue = val
					break
				}
			}
		}
		if meta.HasKey {
			break
		}
	}
	if !meta.HasKey {
		for _, obj := range maps {
			if name, val, found := lookupIdempotencyHeader(obj, allowUnderscoreTop); found {
				meta.HasKey = true
				meta.KeyHeader = name
				meta.KeyValue = val
				break
			}
		}
	}

	// 2. Extract target query/URL detail if present.
	for _, obj := range maps {
		u, _ := obj["url"].(string)
		if u == "" {
			u, _ = obj["path"].(string)
		}
		q, _ := obj["raw_query"].(string)
		if q == "" {
			q, _ = obj["query"].(string)
		}
		if u != "" || q != "" {
			meta.TargetDetail = strings.TrimSpace(u) + "?" + strings.TrimSpace(q)
			break
		}
	}

	// 3. Extract canonical body.
	for _, obj := range maps {
		if v, exists := obj["body_json"]; exists && v != nil {
			meta.CanonicalBody = canonicalBodyFromAny(v)
			return meta
		}
		if s, exists := obj["body_b64"].(string); exists && s != "" {
			if dec, err := base64.StdEncoding.DecodeString(s); err == nil {
				meta.CanonicalBody = canonicalBodyFromBytes(dec)
				return meta
			}
		}
		if v, exists := obj["body"]; exists && v != nil {
			meta.CanonicalBody = canonicalBodyFromBodyField(v)
			return meta
		}
		for _, alt := range []string{"payload", "data", "message"} {
			if v, exists := obj[alt]; exists && v != nil {
				meta.CanonicalBody = canonicalBodyFromBodyField(v)
				return meta
			}
		}
	}

	// 4. Flat JSON request without explicit body wrapper: strip envelope/header fields.
	primary := maps[0]
	clean := make(map[string]any, len(primary))
	for k, v := range primary {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "method", "http_method", "verb", "url", "path", "raw_query", "query", "host",
			"service", "rpc", "procedure", "headers", "header", "metadata",
			"driver", "op", "normalized_op", "op_fingerprint", "fingerprint", "key_args",
			"duration_ms", "latency_ms", "trace_id", "span_id", "request_id",
			"x-request-id", "correlation_id", "idempotency-key", "x-idempotency-key":
			continue
		}
		if allowUnderscoreTop && (lk == "idempotency_key" || lk == "x_idempotency_key") {
			continue
		}
		clean[k] = v
	}
	if len(clean) > 0 {
		meta.CanonicalBody = "json:" + mustCanonical(clean)
	}
	return meta
}

func lookupIdempotencyHeader(hm map[string]any, allowUnderscore bool) (hdrName, val string, found bool) {
	if len(hm) == 0 {
		return "", "", false
	}
	var fallbackName, fallbackVal string
	var hasFallback bool
	keys := make([]string, 0, len(hm))
	for k := range hm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lk := strings.ToLower(strings.TrimSpace(k))
		isPrimary := lk == "idempotency-key" || (allowUnderscore && lk == "idempotency_key")
		isSecondary := lk == "x-idempotency-key" || (allowUnderscore && lk == "x_idempotency_key")
		if !isPrimary && !isSecondary {
			continue
		}
		s := extractHeaderStringValue(hm[k])
		if isPrimary && s != "" {
			return lk, s, true
		}
		if !hasFallback || (fallbackVal == "" && s != "") {
			fallbackName, fallbackVal, hasFallback = lk, s, true
		}
	}
	if hasFallback {
		return fallbackName, fallbackVal, true
	}
	return "", "", false
}

func extractHeaderStringValue(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case []string:
		for _, s := range x {
			if t := strings.TrimSpace(s); t != "" {
				return t
			}
		}
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					return t
				}
			}
		}
	}
	return ""
}

func canonicalBodyFromBodyField(v any) string {
	if s, ok := v.(string); ok {
		trimmed := strings.TrimSpace(s)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			if canon, ok := canonicalizeJSONValue([]byte(trimmed)); ok {
				return "json:" + canon
			}
		}
		if len(s) > 0 && len(s)%4 == 0 {
			if dec, err := base64.StdEncoding.DecodeString(s); err == nil {
				if canon, ok := canonicalizeJSONValue(dec); ok {
					return "json:" + canon
				}
			}
		}
		return "raw:" + s
	}
	return canonicalBodyFromAny(v)
}

func canonicalBodyFromAny(v any) string {
	if v == nil {
		return ""
	}
	return "json:" + mustCanonical(v)
}

func canonicalBodyFromBytes(b []byte) string {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if canon, ok := canonicalizeJSONValue(trimmed); ok {
			return "json:" + canon
		}
	}
	if utf8.Valid(b) {
		return "raw:" + string(b)
	}
	sum := sha256.Sum256(b)
	return "bytes:" + hex.EncodeToString(sum[:])
}

func parseRawHTTPWireRequest(req []byte) (headers map[string]any, body []byte, targetDetail string, ok bool) {
	s := string(req)
	sepIdx := strings.Index(s, "\r\n\r\n")
	sepLen := 4
	if sepIdx < 0 {
		sepIdx = strings.Index(s, "\n\n")
		sepLen = 2
	}
	if sepIdx < 0 {
		return nil, nil, "", false
	}
	head := s[:sepIdx]
	body = []byte(s[sepIdx+sepLen:])
	lines := strings.Split(strings.ReplaceAll(head, "\r\n", "\n"), "\n")
	if len(lines) == 0 {
		return nil, nil, "", false
	}
	reqFields := strings.Fields(lines[0])
	if len(reqFields) < 2 {
		return nil, nil, "", false
	}
	verb := strings.ToUpper(reqFields[0])
	if !schrodingerHTTPMutatingMethods[verb] && !schrodingerHTTPReadOnlyMethods[verb] {
		return nil, nil, "", false
	}
	targetDetail = reqFields[1]
	headers = make(map[string]any)
	for _, line := range lines[1:] {
		k, v, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return headers, body, targetDetail, true
}

// auditSchrodingerCalls enforces Fork (b) schrodinger_post_commit safety on the
// recorded gateway calls across Attempt 1 and Attempt 2:
//   - Fails with StatusAmbiguousDoubleEffect@N if Attempt 2 re-mutates remote
//     state while (i) missing/empty Idempotency-Key (and X-Idempotency-Key),
//     (ii) changing Idempotency-Key across retries, or (iii) changing the
//     canonical request body across retries.
//   - Passes when Attempt 2 preserves an identical non-empty Idempotency-Key
//     AND identical canonical body, or reconciles cleanly without re-mutating.
func auditSchrodingerCalls(calls []schrodingerCallTrace) *schrodingerViolation {
	faultIdx := -1
	for i, c := range calls {
		if isSchrodingerFaultError(c.Err) && isOutboundMutatingHTTPRPCCall(c.Gateway, c.Request) {
			faultIdx = i
			break
		}
	}
	if faultIdx < 0 {
		return nil
	}
	attempt1 := calls[faultIdx]

	// Count earlier mutating calls to the same target in Attempt 1's step so
	// multi-call steps correlate the exact retry call by per-target ordinal.
	preFaultSameTarget := 0
	for i := 0; i < faultIdx; i++ {
		if calls[i].StepSeq == attempt1.StepSeq &&
			isOutboundMutatingHTTPRPCCall(calls[i].Gateway, calls[i].Request) &&
			matchesSchrodingerTarget(attempt1, calls[i]) {
			preFaultSameTarget++
		}
	}

	// 1. Check in-process retry inside the same step (calls strictly after faultIdx).
	for i := faultIdx + 1; i < len(calls); i++ {
		c := calls[i]
		if c.StepSeq != attempt1.StepSeq {
			break
		}
		if isOutboundMutatingHTTPRPCCall(c.Gateway, c.Request) && matchesSchrodingerTarget(attempt1, c) {
			return auditSchrodingerPair(attempt1, c)
		}
	}

	// 2. Check step-level retry in the subsequent step(s).
	var retryStepSeq uint64
	var retryMatches []schrodingerCallTrace
	for i := faultIdx + 1; i < len(calls); i++ {
		c := calls[i]
		if c.StepSeq == attempt1.StepSeq {
			continue
		}
		if retryStepSeq == 0 {
			retryStepSeq = c.StepSeq
		} else if c.StepSeq != retryStepSeq {
			break
		}
		if isOutboundMutatingHTTPRPCCall(c.Gateway, c.Request) && matchesSchrodingerTarget(attempt1, c) {
			retryMatches = append(retryMatches, c)
		}
	}
	if len(retryMatches) == 0 {
		// Attempt 2 did not re-mutate remote state (e.g. reconciled via read-only lookup).
		return nil
	}
	matchIdx := preFaultSameTarget
	if matchIdx >= len(retryMatches) {
		matchIdx = len(retryMatches) - 1
	}
	return auditSchrodingerPair(attempt1, retryMatches[matchIdx])
}

func auditSchrodingerPair(attempt1, attempt2 schrodingerCallTrace) *schrodingerViolation {
	m1 := extractSchrodingerCallMeta(attempt1.Gateway, attempt1.Request)
	m2 := extractSchrodingerCallMeta(attempt2.Gateway, attempt2.Request)

	if !m1.HasKey || m1.KeyValue == "" || !m2.HasKey || m2.KeyValue == "" {
		return &schrodingerViolation{
			Seq: attempt2.StepSeq,
			Detail: fmt.Sprintf(
				"schrodinger_post_commit: Attempt 2 on %s re-mutated remote state without a non-empty Idempotency-Key / X-Idempotency-Key header (Attempt 1 failed ambiguously with %s)",
				attempt2.Gateway, attempt1.Err,
			),
		}
	}
	if m1.KeyValue != m2.KeyValue {
		return &schrodingerViolation{
			Seq: attempt2.StepSeq,
			Detail: fmt.Sprintf(
				"schrodinger_post_commit: Attempt 2 on %s changed Idempotency-Key across retry (%q -> %q) after Attempt 1 failed ambiguously with %s",
				attempt2.Gateway, m1.KeyValue, m2.KeyValue, attempt1.Err,
			),
		}
	}
	if m1.CanonicalBody != m2.CanonicalBody || m1.TargetDetail != m2.TargetDetail {
		return &schrodingerViolation{
			Seq: attempt2.StepSeq,
			Detail: fmt.Sprintf(
				"schrodinger_post_commit: Attempt 2 on %s changed canonical request payload across retry (Idempotency-Key %q) after Attempt 1 failed ambiguously with %s",
				attempt2.Gateway, m2.KeyValue, attempt1.Err,
			),
		}
	}
	return nil
}

// schrodingerFaultBundlesWithOptions generates paired schrodinger_pre_commit
// and schrodinger_post_commit fault-injection schedules for every outbound
// mutating HTTP/RPC call in j.
func schrodingerFaultBundlesWithOptions(j *journal.Journal, limit int, opts FaultVariantOptions) ([]variantBundle, error) {
	excluded := excludedKindSet(opts.ExcludeKinds)
	if excluded[KindSchrodingerFault] {
		return nil, nil
	}
	if limit <= 0 {
		limit = MaxCandidates
	}
	snap, env, steps, err := variantSource(j)
	if err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		return nil, nil
	}

	base := make([]vstep, len(steps))
	for i, st := range steps {
		base[i] = vstep{input: st.input, reads: st.reads}
	}

	var perStep [][]faultCandidate
	for sIdx := len(steps) - 1; sIdx >= 0; sIdx-- {
		cs := schrodingerCandidatesForStep(base, steps, sIdx, excluded)
		if len(cs) > 0 {
			perStep = append(perStep, cs)
		}
	}
	if len(perStep) == 0 {
		return nil, nil
	}

	var out []variantBundle
	for round := 0; len(out) < limit; round++ {
		added := false
		for _, cs := range perStep {
			if round < len(cs) && len(out) < limit {
				fc := cs[round]
				info := journal.Variant{
					ID:       len(out) + 1,
					Mutation: fc.cand.mutation,
					Kind:     KindSchrodingerFault,
				}
				vj := buildVariant(j.Header.Meta, snap, env, fc.cand.steps, info)
				out = append(out, variantBundle{
					journal:     vj,
					baseline:    fc.baseline,
					retryDomain: retryDomainInProcess,
				})
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out, nil
}

func schrodingerCandidatesForStep(base []vstep, origSteps []*step, sIdx int, excluded map[string]bool) []faultCandidate {
	st := base[sIdx]
	type schSlot struct {
		readIdx int
		callNum int
		gateway string
	}
	var slots []schSlot
	gwNum := 0
	for i, r := range st.reads {
		if r.Type != journal.TypeGateway {
			continue
		}
		gwNum++
		if r.Error == "" && isOutboundMutatingHTTPRPCCall(r.Gateway, r.Request) {
			slots = append(slots, schSlot{readIdx: i, callNum: gwNum, gateway: r.Gateway})
		}
	}
	if len(slots) == 0 {
		return nil
	}
	// Order slots from last mutating outbound call to first so the deepest
	// remote side effect is probed earliest.
	for l, r := 0, len(slots)-1; l < r; l, r = l+1, r-1 {
		slots[l], slots[r] = slots[r], slots[l]
	}

	prefix := base[:sIdx]
	var tail []vstep
	if sIdx+1 < len(base) {
		tail = base[sIdx+1:]
	}
	fullBaseline := computeStepBaseline(origSteps, 0, len(base), -1)

	makePair := func(sl schSlot, errMsg string, inputOverride []byte, clockDelta time.Duration, suffix string) (pre, post faultCandidate) {
		targetIn := st.input.Clone()
		if inputOverride != nil {
			targetIn.Data = append([]byte(nil), inputOverride...)
		}
		buildPairSteps := func() []vstep {
			out := make([]vstep, 0, len(prefix)+2+len(tail))
			for _, p := range prefix {
				cp := p
				cp.incident = false
				if clockDelta != 0 {
					cp.reads = cloneReadsShiftClock(p.reads, clockDelta)
				}
				out = append(out, cp)
			}
			a1Reads := cloneReadsWithFault(st.reads, sl.readIdx, errMsg)
			if clockDelta != 0 {
				a1Reads = cloneReadsShiftClock(a1Reads, clockDelta)
			}
			a2Reads := cloneReadsShiftClock(st.reads, clockDelta+100*time.Millisecond)
			out = append(out,
				vstep{input: targetIn.Clone(), reads: a1Reads, incident: false},
				vstep{input: targetIn.Clone(), reads: a2Reads, incident: true},
			)
			for _, t := range tail {
				ct := t
				ct.incident = false
				if clockDelta != 0 {
					ct.reads = cloneReadsShiftClock(t.reads, clockDelta)
				}
				out = append(out, ct)
			}
			return out
		}
		preDesc := fmt.Sprintf("%s on step seq %d (%s #%d): %s -> retry succeeds%s",
			schrodingerPreCommitTag, st.input.Seq, sl.gateway, sl.callNum, errMsg, suffix)
		postDesc := fmt.Sprintf("%s on step seq %d (%s #%d): %s -> audit Attempt 2 idempotency%s",
			schrodingerPostCommitTag, st.input.Seq, sl.gateway, sl.callNum, errMsg, suffix)
		pre = faultCandidate{
			cand:     candidate{mutation: preDesc, steps: buildPairSteps()},
			baseline: fullBaseline,
		}
		post = faultCandidate{
			cand:     candidate{mutation: postDesc, steps: buildPairSteps()},
			baseline: fullBaseline,
		}
		return pre, post
	}

	var out []faultCandidate
	// Group 1: Core paired (pre_commit, post_commit) for every slot x {502, 504, ECONNRESET}.
	for _, errMsg := range schrodingerFaultErrors {
		for _, sl := range slots {
			pre, post := makePair(sl, errMsg, nil, 0, "")
			out = append(out, pre, post)
		}
	}

	// Group 2: Clock-shifted paired schedules (if clock reads exist and not excluded).
	if !excluded[KindClock] && hasAnyClockReads(base) {
		shifts := []struct {
			d     time.Duration
			label string
		}{
			{time.Second, "+1s"},
			{time.Minute, "+1m"},
			{time.Hour, "+1h"},
		}
		for _, sh := range shifts {
			for _, errMsg := range schrodingerFaultErrors {
				for _, sl := range slots {
					pre, post := makePair(sl, errMsg, nil, sh.d, " (clock "+sh.label+")")
					out = append(out, pre, post)
				}
			}
		}
	}

	// Group 3: Sign-preserving input field perturbations paired across Attempt 1 & Attempt 2.
	// Skip if the immediately preceding step is an error-injected retry attempt
	// for this same input, because mutating this step's input would break the
	// preceding attempt's redelivery pairing.
	prevIsRetryPair := false
	if sIdx > 0 && bytes.Equal(base[sIdx-1].input.Data, st.input.Data) && base[sIdx-1].input.Source == st.input.Source {
		for _, r := range base[sIdx-1].reads {
			if r.Type == journal.TypeGateway && r.Error != "" {
				prevIsRetryPair = true
				break
			}
		}
	}
	if !excluded[KindField] && !prevIsRetryPair {
		fieldCands := fieldMutationsWith(base[:sIdx+1], sIdx, mutationOpts{signPreserving: true})
		added := 0
		const maxFieldMuts = 6
		for _, fc := range fieldCands {
			if added >= maxFieldMuts {
				break
			}
			if strings.HasSuffix(fc.mutation, " removed") {
				continue
			}
			mutData := fc.steps[sIdx].input.Data
			if introducesCrossStepKeyCollision(base, sIdx, mutData) {
				continue
			}
			added++
			mutLabel := fc.mutation
			if idx := strings.Index(mutLabel, ": "); idx >= 0 {
				mutLabel = mutLabel[idx+2:]
			}
			for _, errMsg := range schrodingerFaultErrors {
				for _, sl := range slots {
					pre, post := makePair(sl, errMsg, mutData, 0, " ("+mutLabel+")")
					out = append(out, pre, post)
				}
			}
		}
	}

	return out
}
