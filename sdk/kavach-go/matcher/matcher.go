package matcher

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// MatchTier classifies how a Gateway call was resolved during replay.
type MatchTier uint8

const (
	TierStrictSeq MatchTier = iota
	TierKeyedTemplate
	TierFaultInjected
	TierUnmatched
	TierReadSpan
)

// String returns the canonical telemetry name for the match tier.
func (t MatchTier) String() string {
	switch t {
	case TierStrictSeq:
		return "strict_seq"
	case TierKeyedTemplate:
		return "keyed_template"
	case TierFaultInjected:
		return "fault_injected"
	case TierUnmatched:
		return "unmatched_gateway"
	case TierReadSpan:
		return "read_span"
	default:
		return "unknown"
	}
}

// GatewayCall represents one outbound read/RPC call at a driver boundary.
type GatewayCall struct {
	Driver        string   `json:"driver"`
	Gateway       string   `json:"gateway,omitempty"`
	Op            string   `json:"op,omitempty"`
	NormalizedOp  string   `json:"normalized_op,omitempty"`
	OpFingerprint string   `json:"op_fingerprint,omitempty"`
	KeyArgs       []string `json:"key_args,omitempty"`
	Request       []byte   `json:"request,omitempty"`
	Response      []byte   `json:"response,omitempty"`
	Error         string   `json:"error,omitempty"`
	Scope         uint8    `json:"scope,omitempty"`
}

// Canonicalize fills derived Driver, NormalizedOp, Gateway, OpFingerprint, and
// deterministic Request bytes without mutating caller slices.
func (g GatewayCall) Canonicalize() GatewayCall {
	out := g
	out.Driver = strings.ToLower(strings.TrimSpace(out.Driver))
	if out.Driver == "" && out.Gateway != "" {
		if idx := strings.IndexByte(out.Gateway, ':'); idx > 0 {
			out.Driver = strings.ToLower(strings.TrimSpace(out.Gateway[:idx]))
			if out.Op == "" {
				out.Op = strings.TrimSpace(out.Gateway[idx+1:])
			}
		} else {
			out.Driver = strings.ToLower(strings.TrimSpace(out.Gateway))
		}
	}
	if out.NormalizedOp == "" && out.Op != "" {
		out.NormalizedOp = NormalizeOp(out.Driver, out.Op)
	} else if out.NormalizedOp != "" {
		out.NormalizedOp = strings.TrimSpace(out.NormalizedOp)
	}
	if out.Gateway == "" {
		switch {
		case out.Driver != "" && (out.Driver == "pg" || out.Driver == "sql" || out.Driver == "postgres"):
			out.Gateway = out.Driver + ":" + SQLKind(out.NormalizedOp)
		case out.Driver == "redis" && out.NormalizedOp != "":
			out.Gateway = "redis:" + strings.ToLower(out.NormalizedOp)
		case out.Driver != "" && out.NormalizedOp != "":
			out.Gateway = out.Driver + ":" + out.NormalizedOp
		default:
			out.Gateway = out.Driver
		}
	}
	if len(out.KeyArgs) > 0 {
		cp := make([]string, len(out.KeyArgs))
		copy(cp, out.KeyArgs)
		out.KeyArgs = cp
	}
	if out.OpFingerprint == "" {
		out.OpFingerprint = ComputeFingerprint(out.Driver, out.NormalizedOp, out.KeyArgs)
	}
	if len(out.Request) == 0 {
		b, _ := json.Marshal(canonicalReqEnvelope{
			Driver:        out.Driver,
			NormalizedOp:  out.NormalizedOp,
			KeyArgs:       out.KeyArgs,
			OpFingerprint: out.OpFingerprint,
		})
		out.Request = b
	} else {
		out.Request = cloneBytes(out.Request)
	}
	out.Response = cloneBytes(out.Response)
	return out
}

// OutputRecord represents one outbound side effect emitted during a step.
type OutputRecord struct {
	Sink  string `json:"sink"`
	Key   string `json:"key,omitempty"`
	Data  []byte `json:"data"`
	Scope uint8  `json:"scope,omitempty"`
}

// TelemetryNote records non-fatal matcher events (such as reordered_gateway).
type TelemetryNote struct {
	Kind        string `json:"kind"`
	Driver      string `json:"driver"`
	Gateway     string `json:"gateway"`
	Normalized  string `json:"normalized_op,omitempty"`
	RecordedIdx int    `json:"recorded_idx,omitempty"`
	CallIdx     int    `json:"call_idx,omitempty"`
	Detail      string `json:"detail,omitempty"`
}

type recordedGateway struct {
	call             GatewayCall
	consumed         bool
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

// StepTable maintains separate Gateway and Output tables for a single step so
// reordering a Gateway check ahead of an Output emit never triggers a false
// divergence, while still catching unmatched reads and leaked emits.
type StepTable struct {
	mu                 sync.Mutex
	stepSeq            uint64
	gateways           []recordedGateway
	recordedOutputs    []OutputRecord
	emittedOutputs     []OutputRecord
	faults             []*FaultRule
	seqCursor          int
	callCount          int
	reorderedCount     int
	readSpanMatchCount int
	telemetry          []TelemetryNote
}

// NewStepTable builds a per-step matcher table with separate Gateway and Output streams,
// partitioning recorded gateways into commutative read spans delimited by mutating barriers.
func NewStepTable(stepSeq uint64, recordedGateways []GatewayCall, recordedOutputs []OutputRecord) *StepTable {
	gws := make([]recordedGateway, len(recordedGateways))
	spanID := 0
	ordinals := make(map[spanKeyTuple]int, len(recordedGateways))
	for i, g := range recordedGateways {
		c := g.Canonicalize()
		meta := classifyCallSpanMeta(c)
		meta.call = c
		if meta.isMutating {
			meta.spanID = spanID
			spanID++
		} else {
			meta.spanID = spanID
			k := spanKeyTuple{
				spanID:           meta.spanID,
				canonicalGateway: meta.canonicalGateway,
				normalizedOp:     meta.normalizedOp,
				keyHash:          meta.keyHash,
			}
			meta.perKeyOrdinal = ordinals[k]
			ordinals[k] = meta.perKeyOrdinal + 1
		}
		gws[i] = meta
	}
	outs := make([]OutputRecord, len(recordedOutputs))
	for i, o := range recordedOutputs {
		outs[i] = OutputRecord{Sink: o.Sink, Key: o.Key, Data: cloneBytes(o.Data), Scope: o.Scope}
	}
	return &StepTable{
		stepSeq:         stepSeq,
		gateways:        gws,
		recordedOutputs: outs,
	}
}

// InjectFault registers a driver-level fault rule on this step table.
func (t *StepTable) InjectFault(rule FaultRule) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := rule
	t.faults = append(t.faults, &r)
}

// MatchGateway resolves an outbound gateway call against this step's recorded
// gateway table using two-tier matching:
//  1. Primary (StrictSeq): next unconsumed slot matching (driver, op_fingerprint).
//  2. Fallback (KeyedTemplate): any unconsumed slot matching (driver, normalized_op, key_args),
//     recording a non-fatal "reordered_gateway" telemetry note.
//  3. Hard fail: returns *UnmatchedGatewayError with actionable diagnostics.
func (t *StepTable) MatchGateway(req GatewayCall) ([]byte, error, MatchTier) {
	t.mu.Lock()
	defer t.mu.Unlock()

	call := req.Canonicalize()
	callIdx := t.callCount
	t.callCount++

	// Check injected driver-level faults first.
	for _, rule := range t.faults {
		if rule.matches(call) {
			msg := ExpandFault(rule.ErrString)
			code := DetectFaultCode(rule.ErrString)
			if code == "" {
				code = DetectFaultCode(msg)
			}
			t.telemetry = append(t.telemetry, TelemetryNote{
				Kind:       "fault_injected",
				Driver:     call.Driver,
				Gateway:    call.Gateway,
				Normalized: call.NormalizedOp,
				CallIdx:    callIdx,
				Detail:     msg,
			})
			return nil, &FaultError{
				Code:    code,
				Message: msg,
				Driver:  call.Driver,
				Gateway: call.Gateway,
			}, TierFaultInjected
		}
	}

	// Advance StrictSeq cursor past slots already consumed by ReadSpan or KeyedTemplate.
	for t.seqCursor < len(t.gateways) && t.gateways[t.seqCursor].consumed {
		t.seqCursor++
	}

	callMeta := classifyCallSpanMeta(call)

	if !callMeta.isMutating {
		// Tier 1: StrictSeq on (driver, op_fingerprint) or exact (gateway, request), respecting barriers.
		if t.seqCursor < len(t.gateways) && !t.gateways[t.seqCursor].isMutating &&
			canMatchReadSlot(t.gateways, t.seqCursor) &&
			strictMatch(t.gateways[t.seqCursor].call, call) {
			t.gateways[t.seqCursor].consumed = true
			rec := t.gateways[t.seqCursor].call
			t.seqCursor++
			return gatewayResult(rec), gatewayErr(rec), TierStrictSeq
		}

		// Read-Span Partial-Order Tier: match within active read span by
		// (canonical_gateway, normalized_op, key_hash, per_key_ordinal).
		if idx := matchReadSpanSlot(t.gateways, callMeta); idx >= 0 {
			t.gateways[idx].consumed = true
			t.readSpanMatchCount++
			if idx != t.seqCursor {
				t.reorderedCount++
				t.telemetry = append(t.telemetry, TelemetryNote{
					Kind:        "reordered_gateway",
					Driver:      call.Driver,
					Gateway:     call.Gateway,
					Normalized:  call.NormalizedOp,
					RecordedIdx: idx,
					CallIdx:     callIdx,
					Detail:      fmt.Sprintf("matched recorded gateway #%d within read span", idx),
				})
			}
			return gatewayResult(t.gateways[idx].call), gatewayErr(t.gateways[idx].call), TierReadSpan
		}

		// Tier 2: Barrier-guarded KeyedTemplate fallback for read-only calls.
		for i := range t.gateways {
			if t.gateways[i].consumed || t.gateways[i].isMutating {
				continue
			}
			if !canMatchReadSlot(t.gateways, i) {
				continue
			}
			if keyedTemplateMatch(t.gateways[i].call, call) {
				t.gateways[i].consumed = true
				if i != t.seqCursor {
					t.reorderedCount++
					t.telemetry = append(t.telemetry, TelemetryNote{
						Kind:        "reordered_gateway",
						Driver:      call.Driver,
						Gateway:     call.Gateway,
						Normalized:  call.NormalizedOp,
						RecordedIdx: i,
						CallIdx:     callIdx,
						Detail:      fmt.Sprintf("matched recorded gateway #%d out of order via KeyedTemplate", i),
					})
				}
				return gatewayResult(t.gateways[i].call), gatewayErr(t.gateways[i].call), TierKeyedTemplate
			}
		}
	} else {
		// Mutating calls: Tier 1 StrictSeq -> Tier 2 KeyedTemplate across mutating slots.
		if t.seqCursor < len(t.gateways) {
			rec := &t.gateways[t.seqCursor]
			if strictMatch(rec.call, call) {
				rec.consumed = true
				t.seqCursor++
				return gatewayResult(rec.call), gatewayErr(rec.call), TierStrictSeq
			}
		}

		for i := range t.gateways {
			if t.gateways[i].consumed || !t.gateways[i].isMutating {
				continue
			}
			if keyedTemplateMatch(t.gateways[i].call, call) {
				t.gateways[i].consumed = true
				t.reorderedCount++
				t.telemetry = append(t.telemetry, TelemetryNote{
					Kind:        "reordered_gateway",
					Driver:      call.Driver,
					Gateway:     call.Gateway,
					Normalized:  call.NormalizedOp,
					RecordedIdx: i,
					CallIdx:     callIdx,
					Detail:      fmt.Sprintf("matched recorded gateway #%d out of order via KeyedTemplate", i),
				})
				return gatewayResult(t.gateways[i].call), gatewayErr(t.gateways[i].call), TierKeyedTemplate
			}
		}
	}

	// Tier 3: Hard fail with clear UnmatchedGateway diagnostics.
	avail := make([]string, 0, len(t.gateways))
	for i, g := range t.gateways {
		if g.consumed {
			continue
		}
		avail = append(avail, fmt.Sprintf("#%d(%s %q keys=%v)", i, g.call.Gateway, g.call.NormalizedOp, g.call.KeyArgs))
	}
	return nil, &UnmatchedGatewayError{
		Driver:       call.Driver,
		Gateway:      call.Gateway,
		Op:           call.Op,
		NormalizedOp: call.NormalizedOp,
		KeyArgs:      call.KeyArgs,
		StepSeq:      t.stepSeq,
		CallIndex:    callIdx,
		Available:    avail,
	}, TierUnmatched
}

func strictMatch(rec, call GatewayCall) bool {
	if !driverCompatible(rec, call) {
		return false
	}
	if rec.OpFingerprint != "" && call.OpFingerprint != "" && rec.OpFingerprint == call.OpFingerprint {
		return true
	}
	if rec.Gateway == call.Gateway && len(rec.Request) > 0 && bytes.Equal(rec.Request, call.Request) {
		return true
	}
	return false
}

func keyedTemplateMatch(rec, call GatewayCall) bool {
	if !driverCompatible(rec, call) {
		return false
	}
	if rec.NormalizedOp != "" && call.NormalizedOp != "" {
		if rec.NormalizedOp != call.NormalizedOp {
			return false
		}
		return slices.Equal(rec.KeyArgs, call.KeyArgs)
	}
	if rec.Gateway != "" && rec.Gateway == call.Gateway {
		return slices.Equal(rec.KeyArgs, call.KeyArgs)
	}
	return false
}

func driverCompatible(rec, call GatewayCall) bool {
	if rec.Driver != "" && call.Driver != "" {
		return strings.EqualFold(rec.Driver, call.Driver)
	}
	return strings.EqualFold(rec.Gateway, call.Gateway)
}

func gatewayResult(rec GatewayCall) []byte {
	if rec.Error != "" {
		return nil
	}
	return cloneBytes(rec.Response)
}

func gatewayErr(rec GatewayCall) error {
	if rec.Error == "" {
		return nil
	}
	code := DetectFaultCode(rec.Error)
	if code != "" {
		return &FaultError{Code: code, Message: rec.Error, Driver: rec.Driver, Gateway: rec.Gateway}
	}
	return errors.New(rec.Error)
}

// RecordOutput appends an emitted side effect into the step's Output table
// (completely independent of the Gateway table).
func (t *StepTable) RecordOutput(out OutputRecord) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.emittedOutputs = append(t.emittedOutputs, OutputRecord{
		Sink:  out.Sink,
		Key:   out.Key,
		Data:  cloneBytes(out.Data),
		Scope: out.Scope,
	})
}

// EmittedOutputs returns a snapshot copy of outputs emitted during replay.
func (t *StepTable) EmittedOutputs() []OutputRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]OutputRecord, len(t.emittedOutputs))
	for i, o := range t.emittedOutputs {
		out[i] = OutputRecord{Sink: o.Sink, Key: o.Key, Data: cloneBytes(o.Data), Scope: o.Scope}
	}
	return out
}

// RecordedOutputs returns the recorded baseline outputs for this step.
func (t *StepTable) RecordedOutputs() []OutputRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]OutputRecord, len(t.recordedOutputs))
	for i, o := range t.recordedOutputs {
		out[i] = OutputRecord{Sink: o.Sink, Key: o.Key, Data: cloneBytes(o.Data), Scope: o.Scope}
	}
	return out
}

// ReorderedCount returns how many gateway calls matched out of strict sequence order.
func (t *StepTable) ReorderedCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reorderedCount
}

// ReadSpanMatchCount returns how many read-only gateway calls matched via the Read-Span tier.
func (t *StepTable) ReadSpanMatchCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.readSpanMatchCount
}

// Telemetry returns a copy of non-fatal matcher telemetry notes recorded in this step.
func (t *StepTable) Telemetry() []TelemetryNote {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]TelemetryNote, len(t.telemetry))
	copy(out, t.telemetry)
	return out
}

// UnconsumedGateways returns any recorded gateway calls not consumed during replay.
func (t *StepTable) UnconsumedGateways() []GatewayCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []GatewayCall
	for _, g := range t.gateways {
		if !g.consumed {
			out = append(out, g.call)
		}
	}
	return out
}

// CompareOutputs compares emitted outputs against recorded baseline outputs at StepEnd.
func (t *StepTable) CompareOutputs() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	want := t.recordedOutputs
	got := t.emittedOutputs
	for i := 0; i < len(want) || i < len(got); i++ {
		switch {
		case i >= len(got):
			return fmt.Errorf("output %d missing: recorded sink=%q", i, want[i].Sink)
		case i >= len(want):
			return fmt.Errorf("output %d unexpected: emitted sink=%q", i, got[i].Sink)
		case want[i].Sink != got[i].Sink || !bytes.Equal(want[i].Data, got[i].Data):
			return fmt.Errorf("output %d differs: recorded (%s %q), replay (%s %q)",
				i, want[i].Sink, want[i].Data, got[i].Sink, got[i].Data)
		}
	}
	return nil
}

// CompareOutputsMultiset compares emitted vs recorded outputs independent of
// emission order (useful when concurrent errgroup goroutines emit to sinks).
func (t *StepTable) CompareOutputsMultiset() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	want := t.recordedOutputs
	got := t.emittedOutputs
	if len(want) != len(got) {
		return fmt.Errorf("output count differs: recorded %d, replay %d", len(want), len(got))
	}
	matched := make([]bool, len(got))
	for i, w := range want {
		found := false
		for j, g := range got {
			if !matched[j] && w.Sink == g.Sink && bytes.Equal(w.Data, g.Data) {
				matched[j] = true
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("output %d missing in multiset comparison: recorded (%s %q)", i, w.Sink, w.Data)
		}
	}
	return nil
}

func cloneBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp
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
	if fam == "sql" || fam == "redis" {
		return strings.ToLower(s)
	}
	if fam == "http" {
		drv := strings.ToLower(strings.TrimSpace(driver))
		if drv == "" {
			drv = "http"
		}
		if idx := strings.IndexByte(s, ':'); idx >= 0 {
			drv = strings.ToLower(strings.TrimSpace(s[:idx]))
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
		if normOp != "" {
			return drv + ":" + normOp
		}
		return drv
	}
	return strings.ToLower(s)
}

func classifyCallSpanMeta(call GatewayCall) recordedGateway {
	c := call
	if c.Op == "" && c.NormalizedOp == "" && len(c.KeyArgs) == 0 && len(c.Request) > 0 && c.Request[0] == '{' {
		c = ParseGatewayRequest(c.Gateway, c.Request)
	}
	fam := driverFamilyOf(c.Driver, c.Gateway)
	normOp := c.NormalizedOp
	if fam == "redis" && normOp != "" {
		fields := strings.Fields(normOp)
		if len(fields) > 0 {
			normOp = strings.ToUpper(fields[0])
		}
	}
	canonGW := canonicalGatewayForSpan(c.Driver, c.Gateway, normOp)
	keyArgs := extractMatcherKeyArgs(c, fam)
	keyHash := computeKeyHash(keyArgs)
	mut := isCallMutating(c, fam, normOp)
	return recordedGateway{
		canonicalGateway: canonGW,
		normalizedOp:     normOp,
		keyHash:          keyHash,
		isMutating:       mut,
		driverFamily:     fam,
	}
}

func extractMatcherKeyArgs(c GatewayCall, fam string) []string {
	if len(c.KeyArgs) > 0 {
		return c.KeyArgs
	}
	if fam == "http" && c.Op != "" {
		fields := strings.Fields(c.Op)
		if len(fields) >= 2 {
			return []string{fields[1]}
		}
	}
	if fam == "sql" && c.Op != "" {
		if lits := extractInlineSQLArgs(c.Op); len(lits) > 0 {
			return lits
		}
	}
	if fam == "redis" && c.Op != "" {
		fields := strings.Fields(c.Op)
		if len(fields) > 1 {
			return fields[1:]
		}
	}
	return nil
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

func isCallMutating(c GatewayCall, fam, normOp string) bool {
	rest := ""
	if idx := strings.IndexByte(c.Gateway, ':'); idx >= 0 {
		rest = strings.TrimSpace(c.Gateway[idx+1:])
	}
	firstTok := func(s string) string {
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
		cmd := strings.ToUpper(firstTok(normOp))
		if cmd == "" {
			cmd = strings.ToUpper(firstTok(c.Op))
		}
		if cmd == "" {
			cmd = strings.ToUpper(firstTok(rest))
		}
		if cmd == "" {
			return true
		}
		return !readSpanRedisReadOnly[cmd]
	case "http":
		method := strings.ToUpper(firstTok(normOp))
		if method == "" {
			method = strings.ToUpper(firstTok(c.Op))
		}
		if method == "" {
			method = strings.ToUpper(firstTok(rest))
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
		op := strings.ToLower(firstTok(rest))
		if op == "" {
			op = strings.ToLower(firstTok(normOp))
		}
		switch op {
		case "fetch", "poll", "consume", "read", "get", "list", "describe", "metadata":
			return false
		default:
			return true
		}
	default:
		op := strings.ToLower(firstTok(rest))
		if op == "" {
			op = strings.ToLower(firstTok(normOp))
		}
		switch op {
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
		if c >= '0' && c <= '9' && (i == 0 || !isIdentChar(sql[i-1])) {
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
			if j == n || !isIdentChar(sql[j]) {
				args = append(args, sql[i:j])
				i = j
				continue
			}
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
		if s.consumed || s.isMutating {
			continue
		}
		if !canMatchReadSlot(slots, i) {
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
