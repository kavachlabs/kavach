package matcher

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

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

func driverFamilyOf(driver, gateway string) string {
	drv := strings.ToLower(strings.TrimSpace(driver))
	if drv == "" && gateway != "" {
		if idx := strings.IndexByte(gateway, ':'); idx >= 0 {
			drv = strings.ToLower(strings.TrimSpace(gateway[:idx]))
		} else {
			drv = strings.ToLower(strings.TrimSpace(gateway))
		}
	}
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

func canonicalGatewayForSpan(driver, gateway, normOp string) string {
	fam := driverFamilyOf(driver, gateway)
	s := strings.TrimSpace(gateway)
	if fam != "http" {
		return strings.ToLower(s)
	}
	drv := strings.ToLower(strings.TrimSpace(driver))
	if drv == "" {
		drv = "http"
	}
	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		drv = strings.ToLower(strings.TrimSpace(s[:idx]))
		fields := strings.Fields(strings.TrimSpace(s[idx+1:]))
		if len(fields) >= 2 {
			return drv + ":" + strings.ToUpper(fields[0]) + " " + strings.Join(fields[1:], " ")
		}
		if len(fields) == 1 {
			return drv + ":" + strings.ToUpper(fields[0])
		}
		return drv
	}
	if normOp != "" {
		return drv + ":" + normOp
	}
	return drv
}

func classifyCallSpanMeta(call GatewayCall) recordedGateway {
	c := call
	if c.Op == "" && c.NormalizedOp == "" && len(c.KeyArgs) == 0 && len(c.Request) > 0 && c.Request[0] == '{' {
		c = ParseGatewayRequest(c.Gateway, c.Request)
	}
	fam := driverFamilyOf(c.Driver, c.Gateway)
	normOp := c.NormalizedOp
	if fam == "redis" && normOp != "" {
		if fields := strings.Fields(normOp); len(fields) > 0 {
			normOp = strings.ToUpper(fields[0])
		}
	}
	return recordedGateway{
		canonicalGateway: canonicalGatewayForSpan(c.Driver, c.Gateway, normOp),
		normalizedOp:     normOp,
		keyHash:          computeKeyHash(extractMatcherKeyArgs(c, fam)),
		isMutating:       isCallMutating(c, fam, normOp),
		driverFamily:     fam,
	}
}

func extractMatcherKeyArgs(c GatewayCall, fam string) []string {
	if len(c.KeyArgs) > 0 {
		return c.KeyArgs
	}
	if c.Op == "" {
		return nil
	}
	switch fam {
	case "http":
		if fields := strings.Fields(c.Op); len(fields) >= 2 {
			return []string{fields[1]}
		}
	case "sql":
		if lits := extractInlineSQLArgs(c.Op); len(lits) > 0 {
			return lits
		}
	case "redis":
		if fields := strings.Fields(c.Op); len(fields) > 1 {
			return fields[1:]
		}
	}
	return nil
}

func computeKeyHash(args []string) string {
	h := sha256.New()
	for _, a := range args {
		writeHashPart(h, a)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func firstTok(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	tok := fields[0]
	if sl := strings.IndexByte(tok, '/'); sl > 0 {
		tok = tok[:sl]
	}
	return tok
}

func firstNonEmptyTok(candidates ...string) string {
	for _, c := range candidates {
		if tok := firstTok(c); tok != "" {
			return tok
		}
	}
	return ""
}

func isCallMutating(c GatewayCall, fam, normOp string) bool {
	rest := ""
	if idx := strings.IndexByte(c.Gateway, ':'); idx >= 0 {
		rest = strings.TrimSpace(c.Gateway[idx+1:])
	}
	switch fam {
	case "sql":
		suffix := strings.ToLower(firstTok(rest))
		switch suffix {
		case "insert", "update", "delete", "upsert", "exec", "copy", "ddl", "tx_commit", "commit", "create", "alter", "drop", "truncate", "merge", "replace", "lock":
			return true
		}
		sqlText := c.Op
		if sqlText == "" {
			sqlText = normOp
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
		cmd := strings.ToUpper(firstNonEmptyTok(normOp, c.Op, rest))
		return cmd == "" || !readSpanRedisReadOnly[cmd]
	case "http":
		switch strings.ToUpper(firstNonEmptyTok(normOp, c.Op, rest)) {
		case "POST", "PUT", "PATCH", "DELETE":
			return true
		default:
			return false
		}
	case "queue":
		switch strings.ToLower(firstNonEmptyTok(rest, normOp)) {
		case "fetch", "poll", "consume", "read", "get", "list", "describe", "metadata":
			return false
		default:
			return true
		}
	default:
		switch strings.ToLower(firstNonEmptyTok(rest, normOp)) {
		case "write", "put", "post", "delete", "del", "insert", "update", "upsert", "exec", "commit", "lock", "set", "incr", "decr", "eval", "emit", "produce", "publish", "send":
			return true
		default:
			return false
		}
	}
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

func canMatchReadSlot(slots []recordedGateway, idx int) bool {
	if idx < 0 || idx >= len(slots) || slots[idx].isMutating {
		return false
	}
	target := slots[idx]
	// Never match a post-barrier read before an earlier mutating barrier runs.
	for b := 0; b < idx; b++ {
		if slots[b].isMutating && !slots[b].consumed {
			return false
		}
	}
	// Never match a pre-barrier read after a same-driver mutating barrier has run.
	for b := idx + 1; b < len(slots); b++ {
		if slots[b].isMutating && slots[b].consumed && slots[b].driverFamily == target.driverFamily {
			return false
		}
	}
	return true
}

func matchReadSpanSlot(slots []recordedGateway, call recordedGateway) int {
	consumedInSpan := make(map[int]int)
	for _, s := range slots {
		if s.consumed && !s.isMutating &&
			s.canonicalGateway == call.canonicalGateway &&
			s.normalizedOp == call.normalizedOp &&
			s.keyHash == call.keyHash {
			consumedInSpan[s.spanID]++
		}
	}
	for i, s := range slots {
		if s.consumed || s.isMutating || !canMatchReadSlot(slots, i) {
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
