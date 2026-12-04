package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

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
			sameGatewayName(e.gateways[nextIdx].Gateway, gateway) &&
			gatewayKeyedTemplate(e.gateways[nextIdx].Gateway, e.gateways[nextIdx].Request) == reqTpl {
			e.gwUsed[nextIdx] = true
			return e.gateways[nextIdx], true, nextIdx
		}
		for i, r := range e.gateways {
			if e.gwUsed[i] || i == nextIdx || slots[i].isMutating {
				continue
			}
			if !canMatchReadSlot(e.gwUsed, slots, i) {
				continue
			}
			if sameGatewayName(r.Gateway, gateway) &&
				gatewayKeyedTemplate(r.Gateway, r.Request) == reqTpl {
				e.gwUsed[i] = true
				e.reorderedGateways++
				return r, true, nextIdx
			}
		}
		return journal.Record{}, false, nextIdx
	}

	// Mutating calls: StrictSeq -> Tier 2a exact -> Tier 2b KeyedTemplate.
	if gatewayStrictMatch(e.gateways[nextIdx], gateway, request) {
		e.gwUsed[nextIdx] = true
		return e.gateways[nextIdx], true, nextIdx
	}

	for i, r := range e.gateways {
		if e.gwUsed[i] || i == nextIdx || !slots[i].isMutating {
			continue
		}
		if gatewayStrictMatch(r, gateway, request) {
			e.gwUsed[i] = true
			e.reorderedGateways++
			return r, true, nextIdx
		}
	}

	reqTpl := gatewayKeyedTemplate(gateway, request)
	if slots[nextIdx].isMutating && sameGatewayName(e.gateways[nextIdx].Gateway, gateway) &&
		gatewayKeyedTemplate(e.gateways[nextIdx].Gateway, e.gateways[nextIdx].Request) == reqTpl {
		e.gwUsed[nextIdx] = true
		return e.gateways[nextIdx], true, nextIdx
	}
	for i, r := range e.gateways {
		if e.gwUsed[i] || i == nextIdx || !slots[i].isMutating {
			continue
		}
		if sameGatewayName(r.Gateway, gateway) &&
			gatewayKeyedTemplate(r.Gateway, r.Request) == reqTpl {
			e.gwUsed[i] = true
			e.reorderedGateways++
			return r, true, nextIdx
		}
	}

	return journal.Record{}, false, nextIdx
}

type gatewaySpanSlot struct {
	canonicalGateway string
	normalizedOp     string
	keyHash          string
	perKeyOrdinal    int
	spanID           int
	isMutating       bool
	driverFamily     string
}

type spanKeyTuple struct {
	spanID           int
	canonicalGateway string
	normalizedOp     string
	keyHash          string
}

func buildGatewaySpans(recs []journal.Record) []gatewaySpanSlot {
	slots := make([]gatewaySpanSlot, len(recs))
	spanID := 0
	ordinals := make(map[spanKeyTuple]int, len(recs))
	for i, r := range recs {
		s := classifyReplayGatewayCall(r.Gateway, r.Request)
		if s.isMutating {
			s.spanID = spanID
			spanID++
		} else {
			s.spanID = spanID
			k := spanKeyTuple{
				spanID:           s.spanID,
				canonicalGateway: s.canonicalGateway,
				normalizedOp:     s.normalizedOp,
				keyHash:          s.keyHash,
			}
			s.perKeyOrdinal = ordinals[k]
			ordinals[k] = s.perKeyOrdinal + 1
		}
		slots[i] = s
	}
	return slots
}

func canMatchReadSlot(used []bool, slots []gatewaySpanSlot, idx int) bool {
	if idx < 0 || idx >= len(slots) || slots[idx].isMutating {
		return false
	}
	target := slots[idx]
	// Never match a post-barrier read before an earlier mutating barrier runs.
	for b := 0; b < idx; b++ {
		if slots[b].isMutating && !used[b] {
			return false
		}
	}
	// Never match a pre-barrier read after a same-driver mutating barrier has run.
	for b := idx + 1; b < len(slots); b++ {
		if slots[b].isMutating && used[b] && slots[b].driverFamily == target.driverFamily {
			return false
		}
	}
	return true
}

func matchReadSpanSlot(used []bool, slots []gatewaySpanSlot, call gatewaySpanSlot) int {
	// Track how many slots in each span have already been consumed for this key tuple.
	consumedInSpan := make(map[int]int)
	for i, s := range slots {
		if used[i] && !s.isMutating &&
			s.canonicalGateway == call.canonicalGateway &&
			s.normalizedOp == call.normalizedOp &&
			s.keyHash == call.keyHash {
			consumedInSpan[s.spanID]++
		}
	}
	for i, s := range slots {
		if used[i] || s.isMutating {
			continue
		}
		if !canMatchReadSlot(used, slots, i) {
			continue
		}
		if s.canonicalGateway == call.canonicalGateway &&
			s.normalizedOp == call.normalizedOp &&
			s.keyHash == call.keyHash &&
			s.perKeyOrdinal == consumedInSpan[s.spanID] {
			return i
		}
	}
	return -1
}

var readSpanRedisReadOnly = map[string]bool{
	"GET": true, "MGET": true, "HGET": true, "HGETALL": true, "HMGET": true,
	"HEXISTS": true, "HLEN": true, "HKEYS": true, "HVALS": true,
	"SMEMBERS": true, "SISMEMBER": true, "SMISMEMBER": true, "SCARD": true,
	"ZRANGE": true, "ZRANGEBYSCORE": true, "ZREVRANGE": true, "ZREVRANK": true,
	"ZSCORE": true, "ZCARD": true, "ZRANK": true, "ZCOUNT": true,
	"LRANGE": true, "LLEN": true, "LINDEX": true,
	"EXISTS": true, "TTL": true, "PTTL": true, "PING": true,
	"KEYS": true, "SCAN": true, "HSCAN": true, "SSCAN": true, "ZSCAN": true,
	"TYPE": true, "DBSIZE": true, "INFO": true, "ECHO": true,
	"STRLEN": true, "GETRANGE": true, "GETBIT": true, "BITCOUNT": true,
	"PFCOUNT": true, "XRANGE": true, "XLEN": true, "SUBSTR": true, "RANDOMKEY": true,
}

func replayDriverFamily(gateway string) string {
	drv := driverOf(gateway)
	switch drv {
	case "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite":
		return "sql"
	case "http", "https":
		return "http"
	case "kafka", "nats", "sqs", "sns", "rabbitmq", "amqp", "pubsub":
		return "queue"
	default:
		return drv
	}
}

func canonicalSpanGateway(gateway string) string {
	s := strings.TrimSpace(gateway)
	if s == "" {
		return ""
	}
	drv := driverOf(s)
	fam := replayDriverFamily(s)
	if fam == "sql" || fam == "redis" {
		return strings.ToLower(s)
	}
	if fam == "http" {
		if idx := strings.IndexByte(s, ':'); idx >= 0 {
			rest := strings.TrimSpace(s[idx+1:])
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				return drv + ":" + strings.ToUpper(fields[0]) + " " + strings.Join(fields[1:], " ")
			}
			if len(fields) == 1 {
				return drv + ":" + strings.ToUpper(fields[0])
			}
			return drv
		}
		return drv
	}
	return strings.ToLower(s)
}

func classifyReplayGatewayCall(gateway string, request []byte) gatewaySpanSlot {
	fam := replayDriverFamily(gateway)
	canonGW := canonicalSpanGateway(gateway)
	normOp, _ := gatewayNormalizedOpForSpan(gateway, request)
	keyArgs := extractReplayKeyArgs(gateway, request)
	keyHash := computeKeyHash(keyArgs)
	mut := isReplayGatewayMutating(gateway, normOp, request)
	return gatewaySpanSlot{
		canonicalGateway: canonGW,
		normalizedOp:     normOp,
		keyHash:          keyHash,
		isMutating:       mut,
		driverFamily:     fam,
	}
}

func gatewayNormalizedOpForSpan(gateway string, req []byte) (string, bool) {
	trimmed := bytes.TrimSpace(req)
	drv := driverOf(gateway)
	fam := replayDriverFamily(gateway)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
			if fam == "sql" {
				for _, k := range []string{"normalized_op", "sql", "query", "statement", "op"} {
					if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
						return normalizeSQLForSpan(s), true
					}
				}
				return "", false
			}
			if drv == "redis" {
				for _, k := range []string{"normalized_op", "cmd", "command", "op"} {
					if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
						fields := strings.Fields(strings.TrimSpace(s))
						if len(fields) > 0 {
							return strings.ToUpper(fields[0]), true
						}
					}
				}
				if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
					cmd := strings.ToUpper(strings.TrimSpace(gateway[idx+1:]))
					if cmd != "" {
						return cmd, true
					}
				}
				return "", false
			}
			if s, ok := m["normalized_op"].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s), true
			}
			if fam == "http" {
				method, _ := m["method"].(string)
				urlStr, _ := m["url"].(string)
				if urlStr == "" {
					urlStr, _ = m["path"].(string)
				}
				if method != "" && urlStr != "" {
					if qi := strings.IndexByte(urlStr, '?'); qi >= 0 {
						urlStr = urlStr[:qi]
					}
					return strings.ToUpper(strings.TrimSpace(method)) + " " + urlStr, true
				}
			}
		}
	}
	if len(trimmed) > 0 && trimmed[0] == '[' && drv == "redis" {
		var arr []any
		if json.Unmarshal(trimmed, &arr) == nil && len(arr) > 0 {
			if s, ok := arr[0].(string); ok && strings.TrimSpace(s) != "" {
				return strings.ToUpper(strings.TrimSpace(s)), true
			}
		}
	}
	if fam == "sql" && len(trimmed) > 0 && trimmed[0] != '{' {
		return normalizeSQLForSpan(string(trimmed)), true
	}
	if drv == "redis" && len(trimmed) > 0 && trimmed[0] != '{' && trimmed[0] != '[' {
		fields := strings.Fields(string(trimmed))
		if len(fields) > 0 {
			return strings.ToUpper(fields[0]), true
		}
	}
	if fam == "http" {
		if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
			rest := strings.TrimSpace(gateway[idx+1:])
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				u := fields[1]
				if qi := strings.IndexByte(u, '?'); qi >= 0 {
					u = u[:qi]
				}
				return strings.ToUpper(fields[0]) + " " + u, true
			}
		}
	}
	return gatewayNormalizedOp(gateway, req)
}

func extractReplayKeyArgs(gateway string, req []byte) []string {
	trimmed := bytes.TrimSpace(req)
	drv := driverOf(gateway)
	fam := replayDriverFamily(gateway)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
			for _, field := range []string{"key_args", "args", "params"} {
				if arr, ok := m[field].([]any); ok && len(arr) > 0 {
					out := make([]string, len(arr))
					for i, v := range arr {
						out[i] = canonicalArgString(v)
					}
					return out
				}
			}
			if key, ok := m["key"]; ok && key != nil {
				return []string{canonicalArgString(key)}
			}
			if keys, ok := m["keys"].([]any); ok && len(keys) > 0 {
				out := make([]string, len(keys))
				for i, v := range keys {
					out[i] = canonicalArgString(v)
				}
				return out
			}
			if fam == "http" {
				var out []string
				if u, ok := m["url"].(string); ok && u != "" {
					out = append(out, u)
				} else if p, ok := m["path"].(string); ok && p != "" {
					out = append(out, p)
				}
				if q, ok := m["query"].(string); ok && q != "" {
					out = append(out, q)
				}
				if b, ok := m["body"]; ok && b != nil {
					out = append(out, mustCanonical(b))
				}
				if len(out) > 0 {
					return out
				}
			}
			if fam == "sql" {
				for _, k := range []string{"sql", "query", "statement", "op"} {
					if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
						if lits := extractInlineSQLArgs(s); len(lits) > 0 {
							return lits
						}
					}
				}
				return nil
			}
			return []string{mustCanonical(m)}
		}
	}
	if trimmed[0] == '[' && drv == "redis" {
		var arr []any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&arr) == nil && len(arr) > 1 {
			out := make([]string, len(arr)-1)
			for i, v := range arr[1:] {
				out[i] = canonicalArgString(v)
			}
			return out
		}
	}
	if drv == "redis" {
		fields := strings.Fields(string(trimmed))
		if len(fields) > 1 {
			return fields[1:]
		}
		return nil
	}
	if fam == "sql" {
		return extractInlineSQLArgs(string(trimmed))
	}
	if fam == "http" {
		if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
			fields := strings.Fields(gateway[idx+1:])
			if len(fields) >= 2 {
				return []string{fields[1]}
			}
		}
	}
	return []string{string(req)}
}

func canonicalArgString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return mustCanonical(x)
	}
}

func computeKeyHash(args []string) string {
	h := sha256.New()
	var lenBuf [4]byte
	for _, a := range args {
		n := len(a)
		lenBuf[0] = byte(n >> 24)
		lenBuf[1] = byte(n >> 16)
		lenBuf[2] = byte(n >> 8)
		lenBuf[3] = byte(n)
		h.Write(lenBuf[:])
		h.Write([]byte(a))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isReplayGatewayMutating(gateway, normOp string, req []byte) bool {
	fam := replayDriverFamily(gateway)
	rest := ""
	if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
		rest = strings.TrimSpace(gateway[idx+1:])
	}
	switch fam {
	case "sql":
		suffix := strings.ToLower(firstTargetToken(rest))
		switch suffix {
		case "insert", "update", "delete", "upsert", "exec", "copy", "ddl", "tx_commit", "commit", "create", "alter", "drop", "truncate", "merge", "replace", "lock":
			return true
		}
		sqlText := normOp
		if sqlText == "" {
			sqlText = extractSQLFromRequest(req)
		}
		if sqlText != "" {
			return isSQLTextMutating(sqlText)
		}
		switch suffix {
		case "select", "query", "ping", "explain", "describe", "show", "begin", "tx_begin", "rollback", "tx_rollback":
			return false
		default:
			return suffix != ""
		}
	case "redis":
		cmd := strings.ToUpper(normOp)
		if cmd == "" {
			cmd = strings.ToUpper(firstTargetToken(rest))
		}
		if cmd == "" {
			return true
		}
		return !readSpanRedisReadOnly[cmd]
	case "http":
		method := strings.ToUpper(firstTargetToken(normOp))
		if method == "" {
			method = strings.ToUpper(firstTargetToken(rest))
		}
		switch method {
		case "GET", "HEAD", "OPTIONS", "TRACE":
			return false
		case "POST", "PUT", "PATCH", "DELETE":
			return true
		default:
			return false
		}
	case "queue":
		op := strings.ToLower(firstTargetToken(rest))
		if op == "" {
			op = strings.ToLower(firstTargetToken(normOp))
		}
		switch op {
		case "fetch", "poll", "consume", "read", "get", "list", "describe", "metadata":
			return false
		default:
			return true
		}
	default:
		op := strings.ToLower(firstTargetToken(rest))
		if op == "" {
			op = strings.ToLower(firstTargetToken(normOp))
		}
		switch op {
		case "write", "put", "post", "delete", "del", "insert", "update", "upsert", "exec", "commit", "lock", "set", "incr", "decr", "eval", "emit", "produce", "publish", "send":
			return true
		default:
			return false
		}
	}
}

func extractSQLFromRequest(req []byte) string {
	trimmed := bytes.TrimSpace(req)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' {
		var m map[string]any
		if json.Unmarshal(trimmed, &m) == nil {
			for _, k := range []string{"normalized_op", "sql", "query", "statement", "op"} {
				if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
		return ""
	}
	return string(trimmed)
}

func isSQLTextMutating(sql string) bool {
	upper := stripSQLCommentsAndLiteralsUpper(sql)
	if upper == "" {
		return false
	}
	tokens := strings.FieldsFunc(upper, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_')
	})
	if len(tokens) == 0 {
		return false
	}
	for i := 0; i < len(tokens); i++ {
		if tokens[i] == "FOR" {
			if i+1 < len(tokens) && (tokens[i+1] == "UPDATE" || tokens[i+1] == "SHARE") {
				return true
			}
			if i+2 < len(tokens) && tokens[i+1] == "KEY" && tokens[i+2] == "SHARE" {
				return true
			}
			if i+3 < len(tokens) && tokens[i+1] == "NO" && tokens[i+2] == "KEY" && tokens[i+3] == "UPDATE" {
				return true
			}
		}
		if tokens[i] == "LOCK" && (i == 0 || (i+1 < len(tokens) && (tokens[i+1] == "TABLE" || tokens[i+1] == "IN"))) {
			return true
		}
	}
	switch tokens[0] {
	case "SELECT", "SHOW", "EXPLAIN", "DESCRIBE", "VALUES", "PING", "BEGIN", "TX_BEGIN", "ROLLBACK", "TX_ROLLBACK":
		return false
	case "WITH":
		for _, tok := range tokens[1:] {
			switch tok {
			case "INSERT", "UPDATE", "DELETE", "MERGE", "UPSERT":
				return true
			}
		}
		return false
	default:
		return true
	}
}

func stripSQLCommentsAndLiteralsUpper(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			for i < n && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		}
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			b.WriteByte(' ')
			continue
		}
		if c == '\'' {
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteByte(' ')
			continue
		}
		if c >= 'a' && c <= 'z' {
			b.WriteByte(c - 'a' + 'A')
		} else {
			b.WriteByte(c)
		}
		i++
	}
	return b.String()
}

func normalizeSQLForSpan(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	n := len(sql)
	inSpace := false
	writeSpace := func() {
		if b.Len() > 0 && !inSpace {
			b.WriteByte(' ')
			inSpace = true
		}
	}
	for i := 0; i < n; {
		c := sql[i]
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			for i < n && sql[i] != '\n' {
				i++
			}
			writeSpace()
			continue
		}
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			writeSpace()
			continue
		}
		if unicode.IsSpace(rune(c)) {
			writeSpace()
			i++
			continue
		}
		if c == '\'' {
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteByte('?')
			inSpace = false
			continue
		}
		if c == '$' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9' {
			i++
			for i < n && sql[i] >= '0' && sql[i] <= '9' {
				i++
			}
			b.WriteByte('?')
			inSpace = false
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := i
			for j < n && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			if j < n && sql[j] == '.' && j+1 < n && sql[j+1] >= '0' && sql[j+1] <= '9' {
				j++
				for j < n && sql[j] >= '0' && sql[j] <= '9' {
					j++
				}
			}
			if j == n || !isSQLIdentChar(sql[j]) {
				b.WriteByte('?')
				inSpace = false
				i = j
				continue
			}
		}
		if isSQLIdentChar(c) && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := i
			for j < n && isSQLIdentChar(sql[j]) {
				j++
			}
			word := sql[i:j]
			upper := strings.ToUpper(word)
			if sqlKeywords[upper] {
				b.WriteString(upper)
			} else {
				b.WriteString(word)
			}
			inSpace = false
			i = j
			continue
		}
		b.WriteByte(c)
		inSpace = false
		i++
	}
	out := strings.TrimSpace(b.String())
	out = strings.TrimRight(out, ";")
	return strings.TrimSpace(out)
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func extractInlineSQLArgs(sql string) []string {
	var args []string
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		if c == '\'' {
			start := i
			i++
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			args = append(args, sql[start:i])
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := i
			for j < n && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			if j < n && sql[j] == '.' && j+1 < n && sql[j+1] >= '0' && sql[j+1] <= '9' {
				j++
				for j < n && sql[j] >= '0' && sql[j] <= '9' {
					j++
				}
			}
			if j == n || !isSQLIdentChar(sql[j]) {
				args = append(args, sql[i:j])
				i = j
				continue
			}
		}
		i++
	}
	return args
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
	switch driverOf(gateway) {
	case "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite":
		return true
	}
	return false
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
	if trimmed[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
			if isSQLGateway(gateway) {
				for _, k := range []string{"normalized_op", "sql", "query", "statement", "op"} {
					if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
						return normalizeSQLText(s), true
					}
				}
				return "", false
			}
			if drv == "redis" {
				for _, k := range []string{"normalized_op", "cmd", "command", "op"} {
					if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
						return strings.ToUpper(strings.TrimSpace(s)), true
					}
				}
				return "", false
			}
			if s, ok := m["normalized_op"].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s), true
			}
			if drv == "http" || drv == "https" {
				method, _ := m["method"].(string)
				urlStr, _ := m["url"].(string)
				if urlStr == "" {
					urlStr, _ = m["path"].(string)
				}
				if method != "" && urlStr != "" {
					if qi := strings.IndexByte(urlStr, '?'); qi >= 0 {
						urlStr = urlStr[:qi]
					}
					return strings.ToUpper(strings.TrimSpace(method)) + " " + urlStr, true
				}
			}
			return "", false
		}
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
	if req[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(req))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
			cmd := cmdFromGW
			for _, k := range []string{"normalized_op", "cmd", "command", "op"} {
				if s, ok := m[k].(string); ok && s != "" {
					cmd = strings.ToUpper(strings.TrimSpace(s))
					break
				}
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
	}
	if req[0] == '[' {
		var arr []any
		dec := json.NewDecoder(bytes.NewReader(req))
		dec.UseNumber()
		if dec.Decode(&arr) == nil && len(arr) > 0 {
			cmd := cmdFromGW
			rest := arr
			if s, ok := arr[0].(string); ok {
				cmd = strings.ToUpper(strings.TrimSpace(s))
				rest = arr[1:]
			}
			return redisCmdArgsKey(cmd, rest)
		}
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
	if req[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(req))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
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
	if req[0] == '{' {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(req))
		dec.UseNumber()
		if dec.Decode(&m) == nil {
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
	if len(want) != len(got) {
		return false
	}
	if len(want) <= 1 {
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
