package replay

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/kavachlabs/kavach/journal"
)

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
		s.spanID = spanID
		if s.isMutating {
			spanID++
		} else {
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
		if used[i] || s.isMutating || !canMatchReadSlot(used, slots, i) {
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
	if replayDriverFamily(s) != "http" {
		return strings.ToLower(s)
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		fields := strings.Fields(strings.TrimSpace(s[idx+1:]))
		if len(fields) >= 2 {
			return drv + ":" + strings.ToUpper(fields[0]) + " " + strings.Join(fields[1:], " ")
		}
		if len(fields) == 1 {
			return drv + ":" + strings.ToUpper(fields[0])
		}
	}
	return drv
}

func classifyReplayGatewayCall(gateway string, request []byte) gatewaySpanSlot {
	fam := replayDriverFamily(gateway)
	normOp, _ := gatewayNormalizedOpForSpan(gateway, request)
	return gatewaySpanSlot{
		canonicalGateway: canonicalSpanGateway(gateway),
		normalizedOp:     normOp,
		keyHash:          computeKeyHash(extractReplayKeyArgs(gateway, request)),
		isMutating:       isReplayGatewayMutating(gateway, normOp, request),
		driverFamily:     fam,
	}
}

func gatewayNormalizedOpForSpan(gateway string, req []byte) (string, bool) {
	trimmed := bytes.TrimSpace(req)
	drv := driverOf(gateway)
	fam := replayDriverFamily(gateway)
	if m, ok := decodeJSONObjectUseNumber(trimmed); ok {
		if fam == "sql" {
			if s, found := firstNonEmptyStringField(m, "normalized_op", "sql", "query", "statement", "op"); found {
				return normalizeSQLForSpan(s), true
			}
			return "", false
		}
		if drv == "redis" {
			if s, found := firstNonEmptyStringField(m, "normalized_op", "cmd", "command", "op"); found {
				if fields := strings.Fields(strings.TrimSpace(s)); len(fields) > 0 {
					return strings.ToUpper(fields[0]), true
				}
			}
			if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
				if cmd := strings.ToUpper(strings.TrimSpace(gateway[idx+1:])); cmd != "" {
					return cmd, true
				}
			}
			return "", false
		}
		if s, found := firstNonEmptyStringField(m, "normalized_op"); found {
			return strings.TrimSpace(s), true
		}
		if fam == "http" {
			if op, found := extractHTTPMethodPathFromMap(m); found {
				return op, true
			}
		}
	}
	if drv == "redis" {
		if arr, ok := decodeJSONArrayUseNumber(trimmed); ok && len(arr) > 0 {
			if s, ok := arr[0].(string); ok && strings.TrimSpace(s) != "" {
				return strings.ToUpper(strings.TrimSpace(s)), true
			}
		}
	}
	if fam == "sql" && len(trimmed) > 0 && trimmed[0] != '{' {
		return normalizeSQLForSpan(string(trimmed)), true
	}
	if drv == "redis" && len(trimmed) > 0 && trimmed[0] != '{' && trimmed[0] != '[' {
		if fields := strings.Fields(string(trimmed)); len(fields) > 0 {
			return strings.ToUpper(fields[0]), true
		}
	}
	if fam == "http" {
		if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
			fields := strings.Fields(strings.TrimSpace(gateway[idx+1:]))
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
	if m, ok := decodeJSONObjectUseNumber(trimmed); ok {
		for _, field := range []string{"key_args", "args", "params"} {
			if arr, ok := m[field].([]any); ok && len(arr) > 0 {
				return canonicalArgSlice(arr)
			}
		}
		if key, ok := m["key"]; ok && key != nil {
			return []string{canonicalArgString(key)}
		}
		if keys, ok := m["keys"].([]any); ok && len(keys) > 0 {
			return canonicalArgSlice(keys)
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
			if s, found := firstNonEmptyStringField(m, "sql", "query", "statement", "op"); found {
				if lits := extractInlineSQLArgs(s); len(lits) > 0 {
					return lits
				}
			}
			return nil
		}
		return []string{mustCanonical(m)}
	}
	if drv == "redis" {
		if arr, ok := decodeJSONArrayUseNumber(trimmed); ok && len(arr) > 1 {
			return canonicalArgSlice(arr[1:])
		}
		if fields := strings.Fields(string(trimmed)); len(fields) > 1 {
			return fields[1:]
		}
		return nil
	}
	if fam == "sql" {
		return extractInlineSQLArgs(string(trimmed))
	}
	if fam == "http" {
		if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
			if fields := strings.Fields(gateway[idx+1:]); len(fields) >= 2 {
				return []string{fields[1]}
			}
		}
	}
	return []string{string(req)}
}

func canonicalArgSlice(arr []any) []string {
	out := make([]string, len(arr))
	for i, v := range arr {
		out[i] = canonicalArgString(v)
	}
	return out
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

func firstNonEmptyTargetToken(candidates ...string) string {
	for _, c := range candidates {
		if tok := firstTargetToken(c); tok != "" {
			return tok
		}
	}
	return ""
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
		return cmd == "" || !readSpanRedisReadOnly[cmd]
	case "http":
		switch strings.ToUpper(firstNonEmptyTargetToken(normOp, rest)) {
		case "POST", "PUT", "PATCH", "DELETE":
			return true
		default:
			return false
		}
	case "queue":
		switch strings.ToLower(firstNonEmptyTargetToken(rest, normOp)) {
		case "fetch", "poll", "consume", "read", "get", "list", "describe", "metadata":
			return false
		default:
			return true
		}
	default:
		switch strings.ToLower(firstNonEmptyTargetToken(rest, normOp)) {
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
	if m, ok := decodeJSONObjectUseNumber(trimmed); ok {
		s, _ := firstNonEmptyStringField(m, "normalized_op", "sql", "query", "statement", "op")
		return s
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

func skipSQLComment(sql string, i int) (int, bool) {
	n := len(sql)
	if sql[i] == '-' && i+1 < n && sql[i+1] == '-' {
		for i < n && sql[i] != '\n' {
			i++
		}
		return i, true
	}
	if sql[i] == '/' && i+1 < n && sql[i+1] == '*' {
		i += 2
		for i+1 < n && !(sql[i] == '*' && sql[i+1] == '/') {
			i++
		}
		if i+1 < n {
			return i + 2, true
		}
		return n, true
	}
	return i, false
}

func scanSQLStringLiteral(sql string, i int) (int, bool) {
	n := len(sql)
	if sql[i] != '\'' {
		return i, false
	}
	i++
	for i < n {
		if sql[i] == '\'' {
			if i+1 < n && sql[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1, true
		}
		i++
	}
	return n, true
}

func scanSQLNumberLiteral(sql string, i int) (int, bool) {
	n := len(sql)
	c := sql[i]
	if c < '0' || c > '9' || (i > 0 && isSQLIdentChar(sql[i-1])) {
		return i, false
	}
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
		return j, true
	}
	return i, false
}

func stripSQLCommentsAndLiteralsUpper(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		if next, ok := skipSQLComment(sql, i); ok {
			i = next
			b.WriteByte(' ')
			continue
		}
		if next, ok := scanSQLStringLiteral(sql, i); ok {
			i = next
			b.WriteByte(' ')
			continue
		}
		c := sql[i]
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
		if next, ok := skipSQLComment(sql, i); ok {
			i = next
			writeSpace()
			continue
		}
		c := sql[i]
		if unicode.IsSpace(rune(c)) {
			writeSpace()
			i++
			continue
		}
		if next, ok := scanSQLStringLiteral(sql, i); ok {
			i = next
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
		if next, ok := scanSQLNumberLiteral(sql, i); ok {
			i = next
			b.WriteByte('?')
			inSpace = false
			continue
		}
		if isSQLIdentChar(c) && (i == 0 || !isSQLIdentChar(sql[i-1])) {
			j := i
			for j < n && isSQLIdentChar(sql[j]) {
				j++
			}
			word := sql[i:j]
			if upper := strings.ToUpper(word); sqlKeywords[upper] {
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
	for i := 0; i < len(sql); {
		if next, ok := skipSQLComment(sql, i); ok {
			i = next
			continue
		}
		if next, ok := scanSQLStringLiteral(sql, i); ok {
			args = append(args, sql[i:next])
			i = next
			continue
		}
		if next, ok := scanSQLNumberLiteral(sql, i); ok {
			args = append(args, sql[i:next])
			i = next
			continue
		}
		i++
	}
	return args
}
