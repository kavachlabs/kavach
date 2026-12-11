package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// matchGateway implements barrier-disciplined commutative Read-Span + two-tier
// Gateway matching within a single step:
//   - Partition recorded gateways into read spans separated by mutating
//     barriers (SQL writes/locks, mutating Redis/HTTP/queue ops).
//   - Tier 1 (StrictSeq): matches the next unconsumed gateway record by
//     (gateway, exact request or op_fingerprint), respecting read barriers.
//   - Read-Span Partial-Order Tier: for read-only calls, matches any unconsumed
//     read-only slot in the same active read span by
//     (canonical_gateway, normalized_op, key_hash, per_key_ordinal) without
//     crossing barriers and without incrementing ReorderedGateways.
//   - Tier 2 (KeyedTemplate): fallback for mutating calls and cross-driver or
//     header-normalized reorders, enforcing same-driver barrier discipline and
//     never matching a post-barrier read before its barrier executes.
//
// Returns (rec, matched, nextUnreadIdx).
func (e *replayEnv) matchGateway(gateway string, request []byte) (journal.Record, bool, int) {
	nextIdx := e.nextUnusedGateway()
	if nextIdx < 0 {
		return journal.Record{}, false, -1
	}

	slots := buildGatewaySpans(e.gateways)
	callSlot := classifyReplayGatewayCall(gateway, request)

	// Read-only calls: StrictSeq -> Commutative Read-Span -> barrier-guarded KeyedTemplate.
	if !callSlot.isMutating {
		if !slots[nextIdx].isMutating && canMatchReadSlot(e.gwUsed, slots, nextIdx) &&
			gatewayStrictMatch(e.gateways[nextIdx], gateway, request) {
			e.gwUsed[nextIdx] = true
			return e.gateways[nextIdx], true, nextIdx
		}

		if idx := matchReadSpanSlot(e.gwUsed, slots, callSlot); idx >= 0 {
			e.gwUsed[idx] = true
			return e.gateways[idx], true, nextIdx
		}

		reqTpl := gatewayKeyedTemplate(gateway, request)
		if !slots[nextIdx].isMutating && canMatchReadSlot(e.gwUsed, slots, nextIdx) &&
			gatewayTemplateMatches(e.gateways[nextIdx], gateway, reqTpl) {
			e.gwUsed[nextIdx] = true
			return e.gateways[nextIdx], true, nextIdx
		}
		if rec, ok := e.takeReorderedGateway(nextIdx, func(i int, r journal.Record) bool {
			return !slots[i].isMutating && canMatchReadSlot(e.gwUsed, slots, i) &&
				gatewayTemplateMatches(r, gateway, reqTpl)
		}); ok {
			return rec, true, nextIdx
		}
		return journal.Record{}, false, nextIdx
	}

	// Mutating calls: StrictSeq -> Tier 2a exact -> Tier 2b KeyedTemplate.
	if gatewayStrictMatch(e.gateways[nextIdx], gateway, request) {
		e.gwUsed[nextIdx] = true
		return e.gateways[nextIdx], true, nextIdx
	}
	if rec, ok := e.takeReorderedGateway(nextIdx, func(i int, r journal.Record) bool {
		return slots[i].isMutating && gatewayStrictMatch(r, gateway, request)
	}); ok {
		return rec, true, nextIdx
	}

	reqTpl := gatewayKeyedTemplate(gateway, request)
	if slots[nextIdx].isMutating && gatewayTemplateMatches(e.gateways[nextIdx], gateway, reqTpl) {
		e.gwUsed[nextIdx] = true
		return e.gateways[nextIdx], true, nextIdx
	}
	if rec, ok := e.takeReorderedGateway(nextIdx, func(i int, r journal.Record) bool {
		return slots[i].isMutating && gatewayTemplateMatches(r, gateway, reqTpl)
	}); ok {
		return rec, true, nextIdx
	}

	return journal.Record{}, false, nextIdx
}

func gatewayTemplateMatches(rec journal.Record, gateway, reqTpl string) bool {
	return sameGatewayName(rec.Gateway, gateway) &&
		gatewayKeyedTemplate(rec.Gateway, rec.Request) == reqTpl
}

func (e *replayEnv) takeReorderedGateway(skipIdx int, match func(i int, r journal.Record) bool) (journal.Record, bool) {
	for i, r := range e.gateways {
		if e.gwUsed[i] || i == skipIdx || !match(i, r) {
			continue
		}
		e.gwUsed[i] = true
		e.reorderedGateways++
		return r, true
	}
	return journal.Record{}, false
}

func (e *replayEnv) nextUnusedGateway() int {
	for i := range e.gateways {
		if !e.gwUsed[i] {
			return i
		}
	}
	return -1
}

func (e *replayEnv) takeUnreadGateway(match func(journal.Record) bool) (journal.Record, bool) {
	for i, r := range e.gateways {
		if !e.gwUsed[i] && match(r) {
			e.gwUsed[i] = true
			return r, true
		}
	}
	return journal.Record{}, false
}

// lenientFallbackGateway resolves a gateway call on a lenient step after
// StrictSeq and KeyedTemplate both missed (e.g. a variant mutated key_args or
// a SQL parameter shifted). It prefers an unread record with the same
// normalized operation so queries with different schemas never cross-match.
func (e *replayEnv) lenientFallbackGateway(gateway string, request []byte) (journal.Record, bool) {
	reqOp, hasOp := gatewayNormalizedOp(gateway, request)
	if hasOp {
		// 1. Prefer an unread gateway matching (sameGatewayName, same normalized_op).
		if rec, ok := e.takeUnreadGateway(func(r journal.Record) bool {
			if !sameGatewayName(r.Gateway, gateway) {
				return false
			}
			recOp, rok := gatewayNormalizedOp(r.Gateway, r.Request)
			return rok && recOp == reqOp
		}); ok {
			return rec, true
		}
		// 2. For SQL gateways, NEVER cross-match against a different SQL
		// statement/column schema. Reuse the last matching same-normalized_op
		// record in the step (preferring a non-error response) if one exists;
		// otherwise report no recorded response.
		if isSQLGateway(gateway) {
			var fallback journal.Record
			found := false
			for _, r := range e.gateways {
				if !sameGatewayName(r.Gateway, gateway) {
					continue
				}
				recOp, rok := gatewayNormalizedOp(r.Gateway, r.Request)
				if !rok || recOp != reqOp {
					continue
				}
				if r.Error == "" || !found {
					fallback = r
					found = true
				}
			}
			if found {
				return fallback, true
			}
			return journal.Record{}, false
		}
	}
	// Fallback for opaque/unstructured gateways (e.g. SPEC §6 lenient replay).
	return e.takeUnreadGateway(func(r journal.Record) bool { return sameGatewayName(r.Gateway, gateway) })
}

func isSQLGateway(gateway string) bool {
	return replayDriverFamily(gateway) == "sql"
}

func decodeJSONObjectUseNumber(b []byte) (map[string]any, bool) {
	if len(b) == 0 || b[0] != '{' {
		return nil, false
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return nil, false
	}
	return m, true
}

func decodeJSONArrayUseNumber(b []byte) ([]any, bool) {
	if len(b) == 0 || b[0] != '[' {
		return nil, false
	}
	var arr []any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&arr) != nil {
		return nil, false
	}
	return arr, true
}

func firstNonEmptyStringField(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s, true
		}
	}
	return "", false
}

func extractHTTPMethodPathFromMap(m map[string]any) (string, bool) {
	method, _ := m["method"].(string)
	urlStr, _ := m["url"].(string)
	if urlStr == "" {
		urlStr, _ = m["path"].(string)
	}
	if method == "" || urlStr == "" {
		return "", false
	}
	if qi := strings.IndexByte(urlStr, '?'); qi >= 0 {
		urlStr = urlStr[:qi]
	}
	return strings.ToUpper(strings.TrimSpace(method)) + " " + urlStr, true
}

// gatewayNormalizedOp extracts the operation template (independent of key_args
// / bind parameters) from a structured gateway request. Returns ("", false)
// for opaque payloads so callers fall back to raw gateway-name matching.
func gatewayNormalizedOp(gateway string, req []byte) (string, bool) {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) == 0 {
		return "", false
	}
	drv := driverOf(gateway)
	if m, ok := decodeJSONObjectUseNumber(trimmed); ok {
		if isSQLGateway(gateway) {
			if s, found := firstNonEmptyStringField(m, "normalized_op", "sql", "query", "statement", "op"); found {
				return normalizeSQLText(s), true
			}
			return "", false
		}
		if drv == "redis" {
			if s, found := firstNonEmptyStringField(m, "normalized_op", "cmd", "command", "op"); found {
				return strings.ToUpper(strings.TrimSpace(s)), true
			}
			return "", false
		}
		if s, found := firstNonEmptyStringField(m, "normalized_op"); found {
			return strings.TrimSpace(s), true
		}
		if drv == "http" || drv == "https" {
			if op, found := extractHTTPMethodPathFromMap(m); found {
				return op, true
			}
		}
		return "", false
	}
	if isSQLGateway(gateway) {
		return normalizeSQLText(string(trimmed)), true
	}
	return "", false
}

func gatewayStrictMatch(rec journal.Record, gateway string, request []byte) bool {
	if rec.Gateway != gateway {
		return false
	}
	if bytes.Equal(rec.Request, request) {
		return true
	}
	// If both requests carry an explicit op_fingerprint, match on it.
	if fpA, okA := extractOpFingerprint(rec.Request); okA {
		if fpB, okB := extractOpFingerprint(request); okB && fpA == fpB {
			return true
		}
	}
	return false
}

func extractOpFingerprint(req []byte) (string, bool) {
	if len(req) < 2 || req[0] != '{' {
		return "", false
	}
	var m map[string]any
	if json.Unmarshal(req, &m) != nil {
		return "", false
	}
	for _, k := range []string{"op_fingerprint", "fingerprint"} {
		if s, ok := m[k].(string); ok && s != "" {
			return s, true
		}
	}
	return "", false
}

func driverOf(gateway string) string {
	drv := gateway
	if idx := strings.IndexByte(drv, ':'); idx >= 0 {
		drv = drv[:idx]
	}
	return strings.ToLower(strings.TrimSpace(drv))
}

func sameGatewayName(a, b string) bool {
	if a == b {
		return true
	}
	da, db := driverOf(a), driverOf(b)
	if da != db {
		return false
	}
	switch da {
	case "redis", "pg", "pgx", "postgres", "postgresql", "sql", "http", "https":
		return strings.EqualFold(a, b)
	}
	return false
}

var redisKeyOnlyCommands = map[string]bool{
	"ZADD": true, "ZREM": true, "ZRANGEBYSCORE": true, "ZREMRANGEBYSCORE": true,
	"SET": true, "SETEX": true, "PSETEX": true, "SETNX": true,
	"EXPIRE": true, "PEXPIRE": true, "EXPIREAT": true, "PEXPIREAT": true,
	"HSET": true, "INCR": true, "INCRBY": true, "DECR": true, "DECRBY": true,
	"LPUSH": true, "RPUSH": true, "SADD": true, "SREM": true, "PUBLISH": true,
}

var sqlKeywords = map[string]bool{
	"SELECT": true, "FROM": true, "WHERE": true, "AND": true, "OR": true, "NOT": true,
	"IN": true, "IS": true, "NULL": true, "TRUE": true, "FALSE": true,
	"AS": true, "ON": true, "JOIN": true, "LEFT": true, "RIGHT": true, "INNER": true, "OUTER": true,
	"ORDER": true, "BY": true, "GROUP": true, "HAVING": true, "LIMIT": true, "OFFSET": true,
	"DISTINCT": true, "EXISTS": true, "CASE": true, "WHEN": true, "THEN": true, "ELSE": true, "END": true,
	"INSERT": true, "INTO": true, "VALUES": true, "UPDATE": true, "SET": true, "DELETE": true, "RETURNING": true,
	"ASC": true, "DESC": true, "UNION": true, "ALL": true, "FOR": true, "BETWEEN": true, "LIKE": true, "ILIKE": true,
}

var volatileHTTPHeaders = map[string]bool{
	"x-request-id":     true,
	"x-correlation-id": true,
	"traceparent":      true,
	"tracestate":       true,
	"x-b3-traceid":     true,
	"x-b3-spanid":      true,
	"x-b3-sampled":     true,
	"date":             true,
	"user-agent":       true,
}

// gatewayKeyedTemplate computes a canonical (normalized_op, key_args) signature
// for Tier 2 fallback matching. Opaque non-JSON payloads for unknown gateways
// are returned verbatim so unrelated requests never collide.
func gatewayKeyedTemplate(gateway string, req []byte) string {
	drv := driverOf(gateway)
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) == 0 {
		return ""
	}
	switch drv {
	case "redis":
		return normalizeRedisTemplate(gateway, trimmed)
	case "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite":
		return normalizeSQLTemplate(trimmed)
	case "http", "https":
		return normalizeHTTPTemplate(trimmed)
	}
	// Generic JSON canonicalization (key order & whitespace independent) while
	// keeping plain opaque bytes exact.
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if canon, ok := canonicalizeJSONValue(trimmed); ok {
			return canon
		}
	}
	return string(req)
}

func normalizeRedisTemplate(gateway string, req []byte) string {
	cmdFromGW := ""
	if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
		cmdFromGW = strings.ToUpper(strings.TrimSpace(gateway[idx+1:]))
	}
	if m, ok := decodeJSONObjectUseNumber(req); ok {
		cmd := cmdFromGW
		if s, found := firstNonEmptyStringField(m, "normalized_op", "cmd", "command", "op"); found {
			cmd = strings.ToUpper(strings.TrimSpace(s))
		}
		if key, ok := m["key"]; ok && key != nil {
			return "redis:" + cmd + ":" + mustCanonical(key)
		}
		if keys, ok := m["keys"]; ok && keys != nil {
			return "redis:" + cmd + ":" + mustCanonical(keys)
		}
		if args, ok := m["args"].([]any); ok {
			return redisCmdArgsKey(cmd, args)
		}
		if args, ok := m["key_args"].([]any); ok {
			return redisCmdArgsKey(cmd, args)
		}
		return "redis:" + cmd + ":" + mustCanonical(m)
	}
	if arr, ok := decodeJSONArrayUseNumber(req); ok && len(arr) > 0 {
		cmd := cmdFromGW
		rest := arr
		if s, ok := arr[0].(string); ok {
			cmd = strings.ToUpper(strings.TrimSpace(s))
			rest = arr[1:]
		}
		return redisCmdArgsKey(cmd, rest)
	}
	// Plain text Redis command, e.g. "ZADD subscription_refreshed_v2 1700000 sub|1".
	fields := strings.Fields(string(req))
	if len(fields) == 0 {
		return "redis:" + cmdFromGW
	}
	cmd := strings.ToUpper(fields[0])
	rest := make([]any, 0, len(fields)-1)
	for _, f := range fields[1:] {
		rest = append(rest, f)
	}
	return redisCmdArgsKey(cmd, rest)
}

func redisCmdArgsKey(cmd string, args []any) string {
	if len(args) == 0 {
		return "redis:" + cmd
	}
	if redisKeyOnlyCommands[cmd] {
		return "redis:" + cmd + ":" + mustCanonical(args[0])
	}
	return "redis:" + cmd + ":" + mustCanonical(args)
}

func normalizeSQLTemplate(req []byte) string {
	if m, ok := decodeJSONObjectUseNumber(req); ok {
		clean := make(map[string]any, len(m))
		for k, v := range m {
			switch k {
			case "duration_ms", "latency_ms", "trace_id", "span_id", "request_id", "op_fingerprint", "fingerprint", "driver":
				continue
			case "normalized_op", "sql", "query", "statement", "op":
				if s, ok := v.(string); ok {
					clean["sql"] = normalizeSQLText(s)
					continue
				}
			case "params", "args", "key_args":
				clean["args"] = v
				continue
			}
			clean[k] = v
		}
		return "sql:" + mustCanonical(clean)
	}
	return "sql:" + normalizeSQLText(string(req))
}

func normalizeSQLText(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, ";")
	fields := strings.Fields(s)
	for i, f := range fields {
		upper := strings.ToUpper(f)
		if sqlKeywords[upper] {
			fields[i] = upper
		}
	}
	return strings.Join(fields, " ")
}

func normalizeHTTPTemplate(req []byte) string {
	if m, ok := decodeJSONObjectUseNumber(req); ok {
		clean := make(map[string]any, len(m))
		for k, v := range m {
			switch k {
			case "method":
				if s, ok := v.(string); ok {
					clean[k] = strings.ToUpper(strings.TrimSpace(s))
					continue
				}
			case "headers":
				if hm, ok := v.(map[string]any); ok {
					ch := map[string]any{}
					for hk, hv := range hm {
						lk := strings.ToLower(hk)
						if volatileHTTPHeaders[lk] {
							continue
						}
						ch[lk] = hv
					}
					clean[k] = ch
					continue
				}
			case "duration_ms", "latency_ms", "trace_id", "span_id", "request_id":
				continue
			}
			clean[k] = v
		}
		return "http:" + mustCanonical(clean)
	}
	return string(req)
}

func canonicalizeJSONValue(b []byte) (string, bool) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	return mustCanonical(v), true
}

func mustCanonical(v any) string {
	var buf bytes.Buffer
	writeCanonicalJSON(&buf, v)
	return buf.String()
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			b, _ := json.Marshal(k)
			buf.Write(b)
			buf.WriteByte(':')
			writeCanonicalJSON(buf, x[k])
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalJSON(buf, e)
		}
		buf.WriteByte(']')
	case json.Number:
		buf.WriteString(x.String())
	default:
		b, err := json.Marshal(x)
		if err != nil {
			fmt.Fprintf(buf, "%q", fmt.Sprint(x))
			return
		}
		buf.Write(b)
	}
}

// sameOutputsPerSink reports whether want and got have the exact same outputs
// within every sink in the same per-sink order, allowing independent sinks
// emitted concurrently (e.g. via errgroup) to finish in any relative order
// without causing false divergence.
func sameOutputsPerSink(want, got []kavach.Output) bool {
	if len(want) != len(got) || len(want) <= 1 {
		return false
	}
	wantBySink := make(map[string][][]byte)
	gotBySink := make(map[string][][]byte)
	for _, o := range want {
		wantBySink[o.Sink] = append(wantBySink[o.Sink], o.Data)
	}
	for _, o := range got {
		gotBySink[o.Sink] = append(gotBySink[o.Sink], o.Data)
	}
	if len(wantBySink) != len(gotBySink) {
		return false
	}
	for sink, ws := range wantBySink {
		gs := gotBySink[sink]
		if len(ws) != len(gs) {
			return false
		}
		for i := range ws {
			if !bytes.Equal(ws[i], gs[i]) {
				return false
			}
		}
	}
	return true
}
