package replay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// EffectEvent.Kind values.
const (
	EffectKindOutput  = "output"
	EffectKindGateway = "gateway"
)

// Warning.Code values.
const (
	WarningClockRot         = "clock_rot_warning"
	WarningReorderedEffects = "reordered_effects"
)

const (
	clockRotMinAge     = time.Hour
	clockRotWallWindow = 60 * time.Second
)

// EffectEvent is one ordered side effect or gateway interaction within a step,
// unifying Output emits and Gateway calls into a single causal timeline
// without changing the journal 0.2 binary format.
type EffectEvent struct {
	Order    int             `json:"order"`
	Kind     string          `json:"kind"` // "output" | "gateway"
	Target   string          `json:"target"`
	Key      string          `json:"key,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Mutating bool            `json:"mutating"`
	Err      string          `json:"err,omitempty"`
}

// SwappedPair records two distinct mutating effect targets whose relative
// execution order was inverted between the old and new builds.
type SwappedPair struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

// ReorderedEffect reports that the new build inverted the relative execution
// order of two or more mutating effects on a step compared to the old build.
type ReorderedEffect struct {
	Step         int           `json:"step"`
	Seq          uint64        `json:"seq,omitempty"`
	OldOrder     []string      `json:"old_order"`
	NewOrder     []string      `json:"new_order"`
	SwappedPairs []SwappedPair `json:"swapped_pairs"`
}

func (r ReorderedEffect) effectiveSeq() uint64 {
	if r.Seq > 0 {
		return r.Seq
	}
	if r.Step > 0 {
		return uint64(r.Step)
	}
	return 0
}

// Warning is a non-fatal diagnostic advisory emitted during replay or fix
// verification (for example, clock_rot_warning or reordered_effects).
type Warning struct {
	Code    string `json:"code"`
	Step    int    `json:"step,omitempty"`
	Seq     uint64 `json:"seq,omitempty"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

// CausalOrderRule is a lightweight (before -> after[]) causal constraint that
// can be matched against ReorderedEffect entries (and constructed from
// kconfig.InvariantRule once kind=="causal_order" is wired).
type CausalOrderRule struct {
	Name   string
	Before string
	After  []string
}

var redisReadOnlyCommands = map[string]bool{
	"get":           true,
	"mget":          true,
	"hget":          true,
	"hgetall":       true,
	"hmget":         true,
	"hexists":       true,
	"hlen":          true,
	"hkeys":         true,
	"hvals":         true,
	"smembers":      true,
	"sismember":     true,
	"scard":         true,
	"zrange":        true,
	"zrangebyscore": true,
	"zrevrange":     true,
	"zscore":        true,
	"zcard":         true,
	"zrank":         true,
	"lrange":        true,
	"llen":          true,
	"lindex":        true,
	"exists":        true,
	"ttl":           true,
	"pttl":          true,
	"ping":          true,
	"keys":          true,
	"scan":          true,
	"type":          true,
	"dbsize":        true,
	"info":          true,
	"echo":          true,
	"strlen":        true,
	"getrange":      true,
	"xrange":        true,
	"xlen":          true,
}

var sqlReadOnlyOps = map[string]bool{
	"select":      true,
	"ping":        true,
	"explain":     true,
	"describe":    true,
	"show":        true,
	"begin":       true,
	"tx_begin":    true,
	"rollback":    true,
	"tx_rollback": true,
}

var sqlMutatingOps = map[string]bool{
	"insert":    true,
	"update":    true,
	"delete":    true,
	"upsert":    true,
	"exec":      true,
	"copy":      true,
	"ddl":       true,
	"tx_commit": true,
	"commit":    true,
	"create":    true,
	"alter":     true,
	"drop":      true,
	"truncate":  true,
	"merge":     true,
	"replace":   true,
}

// IsMutatingGateway reports whether a gateway target name represents a
// mutating side effect according to the v0.5 Section 4.1 classification table.
// Outputs (Kind == EffectKindOutput) are always Mutating: true.
func IsMutatingGateway(target string) bool {
	s := strings.TrimSpace(target)
	if s == "" {
		return false
	}
	prefix, rest, hasColon := strings.Cut(s, ":")
	if !hasColon {
		return false
	}
	drv := strings.ToLower(strings.TrimSpace(prefix))
	op := firstTargetToken(rest)

	switch drv {
	case "redis":
		cmd := strings.ToLower(op)
		if cmd == "" {
			return true
		}
		return !redisReadOnlyCommands[cmd]
	case "pg", "pgx", "postgres", "postgresql", "sql", "mysql", "sqlite":
		sqlOp := strings.ToLower(op)
		if sqlReadOnlyOps[sqlOp] {
			return false
		}
		return sqlMutatingOps[sqlOp]
	case "http", "https":
		switch strings.ToUpper(op) {
		case "GET", "HEAD", "OPTIONS", "TRACE":
			return false
		case "POST", "PUT", "PATCH", "DELETE":
			return true
		default:
			return false
		}
	case "kafka", "nats", "sqs", "sns", "rabbitmq", "amqp", "pubsub":
		switch strings.ToLower(op) {
		case "fetch", "poll", "consume", "read", "get", "list", "describe", "metadata":
			return false
		default:
			return true
		}
	default:
		return false
	}
}

func firstTargetToken(rest string) string {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	tok := fields[0]
	if slash := strings.IndexByte(tok, '/'); slash > 0 {
		tok = tok[:slash]
	}
	return tok
}

func effectFromOutput(order int, sink string, data []byte) EffectEvent {
	return EffectEvent{
		Order:    order,
		Kind:     EffectKindOutput,
		Target:   sink,
		Key:      extractEffectKey(data),
		Data:     toRawJSON(data),
		Mutating: true,
	}
}

func effectFromGateway(order int, gateway string, request []byte, errStr string) EffectEvent {
	return EffectEvent{
		Order:    order,
		Kind:     EffectKindGateway,
		Target:   gateway,
		Key:      extractEffectKey(request),
		Data:     toRawJSON(request),
		Mutating: IsMutatingGateway(gateway),
		Err:      errStr,
	}
}

// toRawJSON converts arbitrary payload bytes into valid json.RawMessage so
// Result / StepResult JSON marshaling always succeeds even for plain-text or
// binary payloads.
func toRawJSON(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) > 0 && json.Valid(trimmed) {
		return json.RawMessage(clone(trimmed))
	}
	if utf8.Valid(b) {
		if enc, err := json.Marshal(string(b)); err == nil {
			return json.RawMessage(enc)
		}
	}
	if enc, err := json.Marshal(b); err == nil {
		return json.RawMessage(enc)
	}
	return nil
}

func extractEffectKey(data []byte) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return ""
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return ""
	}
	if k, ok := m["key"].(string); ok && k != "" {
		return k
	}
	if args, ok := m["key_args"].([]any); ok && len(args) > 0 {
		if s, ok := args[0].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func cloneEffects(src []EffectEvent) []EffectEvent {
	if len(src) == 0 {
		return nil
	}
	out := make([]EffectEvent, len(src))
	for i, e := range src {
		e.Data = json.RawMessage(clone([]byte(e.Data)))
		out[i] = e
	}
	return out
}

// StepsFromJournal reconstructs per-step StepResults directly from a recorded
// journal without running a handler, populating Outputs and Effects in exact
// ascending journal Seq order.
func StepsFromJournal(j *journal.Journal) ([]StepResult, error) {
	if j == nil {
		return nil, nil
	}
	recs := j.Records
	if j.Header.Meta.Start == journal.StartSnapshot && len(recs) > 0 {
		recs = recs[1:]
	}
	steps, err := splitSteps(recs)
	if err != nil {
		return nil, err
	}
	out := make([]StepResult, len(steps))
	for i, st := range steps {
		sr := StepResult{
			Seq:     st.input.Seq,
			Outputs: make([]kavach.Output, len(st.outputs)),
			Effects: cloneEffects(st.effects),
		}
		for k, o := range st.outputs {
			sr.Outputs[k] = kavach.Output{Sink: o.Sink, Data: clone(o.Data)}
		}
		if st.marker != nil {
			switch st.marker.Kind {
			case journal.MarkerPanic:
				sr.Panic = st.marker.Message
			case journal.MarkerError:
				sr.Error = st.marker.Message
			case journal.MarkerCrash:
				sr.Crash = st.marker.Message
			}
		}
		out[i] = sr
	}
	return out, nil
}

// DetectReorderedEffects compares mutating effect timelines step-by-step
// between oldSteps and newSteps. Read-only gateways (Mutating == false) are
// ignored and consecutive identical targets are deduplicated before checking
// for inverted (before, after) target pairs.
func DetectReorderedEffects(oldSteps, newSteps []StepResult) []ReorderedEffect {
	if len(oldSteps) == 0 || len(newSteps) == 0 {
		return nil
	}
	// Match by Seq when every step carries a unique non-zero Seq (all real
	// journals), falling back to positional matching for synthetic slices.
	bySeq := indexStepsByUniqueSeq(oldSteps, newSteps)

	var out []ReorderedEffect
	for i, ost := range oldSteps {
		var nst StepResult
		var ok bool
		if bySeq != nil {
			nst, ok = bySeq[ost.Seq]
		} else if i < len(newSteps) {
			nst, ok = newSteps[i], true
		}
		if !ok {
			continue
		}

		oldMut := dedupConsecutiveTargets(extractMutatingTargets(ost.Effects))
		newMut := dedupConsecutiveTargets(extractMutatingTargets(nst.Effects))
		if len(oldMut) < 2 || len(newMut) < 2 {
			continue
		}

		swapped := findSwappedPairs(oldMut, newMut)
		if len(swapped) == 0 {
			continue
		}

		stepNum := int(ost.Seq)
		if ost.Seq == 0 {
			stepNum = i + 1
		}
		out = append(out, ReorderedEffect{
			Step:         stepNum,
			Seq:          ost.Seq,
			OldOrder:     oldMut,
			NewOrder:     newMut,
			SwappedPairs: swapped,
		})
	}
	return out
}

func indexStepsByUniqueSeq(oldSteps, newSteps []StepResult) map[uint64]StepResult {
	seenOld := make(map[uint64]bool, len(oldSteps))
	for _, st := range oldSteps {
		if st.Seq == 0 || seenOld[st.Seq] {
			return nil
		}
		seenOld[st.Seq] = true
	}
	bySeq := make(map[uint64]StepResult, len(newSteps))
	for _, st := range newSteps {
		if st.Seq == 0 {
			return nil
		}
		if _, dup := bySeq[st.Seq]; dup {
			return nil
		}
		bySeq[st.Seq] = st
	}
	return bySeq
}

func extractMutatingTargets(effects []EffectEvent) []string {
	var out []string
	for _, e := range effects {
		if e.Target == "" {
			continue
		}
		if e.Mutating || e.Kind == EffectKindOutput {
			out = append(out, e.Target)
		}
	}
	return out
}

func dedupConsecutiveTargets(targets []string) []string {
	if len(targets) == 0 {
		return nil
	}
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		if len(out) > 0 && out[len(out)-1] == t {
			continue
		}
		out = append(out, t)
	}
	return out
}

func findSwappedPairs(oldOrder, newOrder []string) []SwappedPair {
	firstOld := make(map[string]int, len(oldOrder))
	distinctOld := make([]string, 0, len(oldOrder))
	for i, t := range oldOrder {
		if _, seen := firstOld[t]; !seen {
			firstOld[t] = i
			distinctOld = append(distinctOld, t)
		}
	}
	firstNew := make(map[string]int, len(newOrder))
	for i, t := range newOrder {
		if _, seen := firstNew[t]; !seen {
			firstNew[t] = i
		}
	}

	var swapped []SwappedPair
	for i := 0; i < len(distinctOld); i++ {
		a := distinctOld[i]
		newIdxA, okA := firstNew[a]
		if !okA {
			continue
		}
		for j := i + 1; j < len(distinctOld); j++ {
			b := distinctOld[j]
			newIdxB, okB := firstNew[b]
			if !okB {
				continue
			}
			if newIdxB < newIdxA {
				swapped = append(swapped, SwappedPair{Before: a, After: b})
			}
		}
	}
	return swapped
}

// MatchCausalOrderReorders returns the first (rule, reorderedEffect, swappedPair)
// where a detected ReorderedEffect inverted a declared CausalOrderRule's
// before -> after relationship.
func MatchCausalOrderReorders(rules []CausalOrderRule, reordered []ReorderedEffect) (*CausalOrderRule, *ReorderedEffect, *SwappedPair) {
	if len(rules) == 0 || len(reordered) == 0 {
		return nil, nil, nil
	}
	for ri := range reordered {
		re := &reordered[ri]
		for pi := range re.SwappedPairs {
			sp := &re.SwappedPairs[pi]
			for ci := range rules {
				rule := &rules[ci]
				if rule.Before != sp.Before {
					continue
				}
				for _, after := range rule.After {
					if after == sp.After {
						return rule, re, sp
					}
				}
			}
		}
	}
	return nil, nil, nil
}

func extractCausalOrderRules(rules []kconfig.InvariantRule) []CausalOrderRule {
	var out []CausalOrderRule
	for _, r := range rules {
		if r.Kind != kconfig.KindCausalOrder {
			continue
		}
		out = append(out, CausalOrderRule{
			Name:   r.Name,
			Before: r.Before,
			After:  append([]string(nil), r.After...),
		})
	}
	return out
}

func formatReorderedEffectMessage(re ReorderedEffect) string {
	if len(re.SwappedPairs) == 0 {
		return fmt.Sprintf("step %d reordered mutating effects", re.Step)
	}
	first := re.SwappedPairs[0]
	if len(re.SwappedPairs) == 1 {
		return fmt.Sprintf("patch moved %q ahead of %q on step %d", first.After, first.Before, re.Step)
	}
	return fmt.Sprintf("patch moved %q ahead of %q (%d swapped mutating effect pairs) on step %d",
		first.After, first.Before, len(re.SwappedPairs), re.Step)
}

func formatReorderedEffectDetail(re ReorderedEffect) string {
	return fmt.Sprintf("step %d mutating effect order changed from [%s] to [%s]",
		re.Step, strings.Join(re.OldOrder, " -> "), strings.Join(re.NewOrder, " -> "))
}

// --- Repeat execution & effect-order volatility detection (Section 4.2) ---

func runWithRepeat(repeat int, runOnce func(iter int) (*Result, error)) (*Result, error) {
	first, err := runOnce(0)
	if err != nil || repeat <= 1 {
		return first, err
	}
	for i := 1; i < repeat; i++ {
		next, err := runOnce(i)
		if err != nil {
			return nil, err
		}
		markVolatileEffectOrder(first, next)
	}
	return first, nil
}

func markVolatileEffectOrder(base, other *Result) {
	if base == nil || other == nil {
		return
	}
	otherBySeq := indexStepsByUniqueSeq(base.Steps, other.Steps)
	for i := range base.Steps {
		var ost StepResult
		var ok bool
		if otherBySeq != nil {
			ost, ok = otherBySeq[base.Steps[i].Seq]
		} else if i < len(other.Steps) {
			ost, ok = other.Steps[i], true
		}
		if !ok {
			base.Steps[i].EffectOrderVolatile = true
			base.EffectOrderVolatile = true
			continue
		}
		if !sameEffectOrder(base.Steps[i].Effects, ost.Effects) {
			base.Steps[i].EffectOrderVolatile = true
			base.EffectOrderVolatile = true
		}
	}
}

func sameEffectOrder(a, b []EffectEvent) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Kind != b[i].Kind || a[i].Target != b[i].Target {
			return false
		}
	}
	return true
}

// --- Wall-clock expiry rot detection (Section 4.4) ---

var clockRotOutputTimestampFields = map[string]bool{
	"failed_at":  true,
	"expired_at": true,
	"timestamp":  true,
}

func parseJournalRecordedAt(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func recordedClockReads(st *step) int {
	if st == nil {
		return 0
	}
	n := 0
	for _, r := range st.reads {
		if r.Type == journal.TypeClock {
			n++
		}
	}
	return n
}

func isDLQSink(sink string) bool {
	low := strings.ToLower(strings.TrimSpace(sink))
	if low == "" {
		return false
	}
	return strings.Contains(low, "dead_letter") ||
		strings.Contains(low, "dead-letter") ||
		strings.Contains(low, "deadletter") ||
		strings.Contains(low, "dlq")
}

func detectStepClockRot(
	recordedAt time.Time,
	now time.Time,
	st *step,
	sr StepResult,
	variant bool,
	baselineCounts map[string]int,
) *Warning {
	if recordedAt.IsZero() || st == nil {
		return nil
	}
	age := now.Sub(recordedAt)
	if age <= clockRotMinAge {
		return nil
	}
	if recordedClockReads(st) > 0 {
		return nil
	}

	var reasons []string

	// Trigger A: replay emitted an expiry/DLQ output absent from baseline.
	baseDLQSinks := map[string]bool{}
	if !variant {
		for _, bo := range st.outputs {
			if isDLQSink(bo.Sink) {
				baseDLQSinks[strings.ToLower(bo.Sink)] = true
			}
		}
	}
	var newDLQSinks []string
	seenDLQ := map[string]bool{}
	for _, o := range sr.Outputs {
		if !isDLQSink(o.Sink) {
			continue
		}
		low := strings.ToLower(o.Sink)
		if seenDLQ[low] {
			continue
		}
		inBaseline := false
		if !variant {
			inBaseline = baseDLQSinks[low]
		} else if baselineCounts != nil {
			inBaseline = baselineCounts[o.Sink] > 0
		}
		if !inBaseline {
			seenDLQ[low] = true
			newDLQSinks = append(newDLQSinks, o.Sink)
		}
	}
	if len(newDLQSinks) > 0 {
		reasons = append(reasons, fmt.Sprintf("emitted expiry/DLQ output(s) %v absent from baseline", newDLQSinks))
	}

	// Trigger B: replay emitted a timestamp field (failed_at, expired_at,
	// timestamp) within 60s of current wall-clock time while baseline did not.
	baselineHasWallTS := false
	if !variant {
		for _, bo := range st.outputs {
			if _, _, ok := findRecentWallClockTimestampField(bo.Data, now, clockRotWallWindow); ok {
				baselineHasWallTS = true
				break
			}
		}
	}
	if !baselineHasWallTS {
		for _, o := range sr.Outputs {
			if field, ts, ok := findRecentWallClockTimestampField(o.Data, now, clockRotWallWindow); ok {
				reasons = append(reasons, fmt.Sprintf("output %q field %q (%s) is within %s of current wall clock",
					o.Sink, field, ts.UTC().Format(time.RFC3339), clockRotWallWindow))
				break
			}
		}
	}

	if len(reasons) == 0 {
		return nil
	}

	stepNum := int(sr.Seq)
	return &Warning{
		Code: WarningClockRot,
		Step: stepNum,
		Seq:  sr.Seq,
		Message: fmt.Sprintf("possible wall-clock expiry rot on step %d: capsule is %s old with 0 recorded clock reads",
			stepNum, age.Truncate(time.Second)),
		Detail: fmt.Sprintf("%s; virtualize payload TTL checks via kavach/clock (env.Now) or replay with --rebase-timestamps",
			strings.Join(reasons, "; ")),
	}
}

func detectResultClockRot(j *journal.Journal, res *Result, now time.Time) []Warning {
	if j == nil || res == nil {
		return nil
	}
	recordedAt, ok := parseJournalRecordedAt(j.Header.Meta.RecordedAt)
	if !ok || now.Sub(recordedAt) <= clockRotMinAge {
		return nil
	}
	recs := j.Records
	if j.Header.Meta.Start == journal.StartSnapshot && len(recs) > 0 {
		recs = recs[1:]
	}
	steps, err := splitSteps(recs)
	if err != nil {
		return nil
	}
	bySeq := make(map[uint64]*step, len(steps))
	for _, st := range steps {
		bySeq[st.input.Seq] = st
	}
	variant := j.Header.Meta.Variant != nil
	var baseline map[string]int
	if !variant {
		baseline = recordBaselineOutputs(steps)
	}
	var out []Warning
	for _, sr := range res.Steps {
		st := bySeq[sr.Seq]
		if w := detectStepClockRot(recordedAt, now, st, sr, variant, baseline); w != nil {
			out = append(out, *w)
		}
	}
	return out
}

func appendUniqueWarnings(dst []Warning, more ...Warning) []Warning {
	type key struct {
		code string
		step int
		msg  string
	}
	seen := make(map[key]bool, len(dst))
	for _, w := range dst {
		seen[key{w.Code, w.Step, w.Message}] = true
	}
	for _, w := range more {
		k := key{w.Code, w.Step, w.Message}
		if seen[k] {
			continue
		}
		seen[k] = true
		dst = append(dst, w)
	}
	return dst
}

func findRecentWallClockTimestampField(data []byte, now time.Time, window time.Duration) (string, time.Time, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return "", time.Time{}, false
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return "", time.Time{}, false
	}
	return walkRecentWallClockTimestamp(root, now, window)
}

func walkRecentWallClockTimestamp(node any, now time.Time, window time.Duration) (string, time.Time, bool) {
	switch v := node.(type) {
	case map[string]any:
		for k, val := range v {
			if clockRotOutputTimestampFields[strings.ToLower(k)] {
				if ts, ok := parseTimestampValue(val); ok {
					if absDuration(now.Sub(ts)) <= window {
						return k, ts, true
					}
				}
			}
			if f, ts, ok := walkRecentWallClockTimestamp(val, now, window); ok {
				return f, ts, true
			}
		}
	case []any:
		for _, elem := range v {
			if f, ts, ok := walkRecentWallClockTimestamp(elem, now, window); ok {
				return f, ts, true
			}
		}
	}
	return "", time.Time{}, false
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// --- Timestamp rebasing (--rebase-timestamps, Section 4.4) ---

var knownTimestampFieldNames = map[string]bool{
	"ingested_at":     true,
	"timestamp":       true,
	"timestamp_ms":    true,
	"timestamp_s":     true,
	"timestamp_sec":   true,
	"timestamp_ns":    true,
	"ts":              true,
	"created_at":      true,
	"updated_at":      true,
	"occurred_at":     true,
	"event_time":      true,
	"event_timestamp": true,
	"event_at":        true,
	"sent_at":         true,
	"received_at":     true,
	"published_at":    true,
	"processed_at":    true,
	"started_at":      true,
	"ended_at":        true,
	"finished_at":     true,
	"completed_at":    true,
	"expires_at":      true,
	"expired_at":      true,
	"expiry_at":       true,
	"expiration_time": true,
	"failed_at":       true,
	"retried_at":      true,
	"retry_at":        true,
	"next_retry_at":   true,
	"recorded_at":     true,
	"emitted_at":      true,
	"queued_at":       true,
	"enqueued_at":     true,
	"dispatched_at":   true,
	"traced_at":       true,
	"time":            true,
	"datetime":        true,
}

func isTimestampFieldName(name string) bool {
	if name == "" {
		return false
	}
	snake := normalizeFieldName(name)
	if knownTimestampFieldNames[snake] {
		return true
	}
	for _, suffix := range []string{"_at", "_time", "_timestamp", "_timestamp_ms", "_timestamp_s", "_timestamp_ns"} {
		if strings.HasSuffix(snake, suffix) {
			return true
		}
	}
	return false
}

// normalizeFieldName converts camelCase / kebab-case / uppercase keys into
// lowercase snake_case (e.g. "ingestedAt" -> "ingested_at", "EVENT_TIME" -> "event_time").
func normalizeFieldName(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' || c == '.' || c == ' ' {
			b.WriteByte('_')
			continue
		}
		if c >= 'A' && c <= 'Z' {
			if i > 0 && s[i-1] >= 'a' && s[i-1] <= 'z' {
				b.WriteByte('_')
			}
			b.WriteByte(c + ('a' - 'A'))
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// RebaseJournalTimestamps returns a deep in-memory clone of j with recorded
// ISO-8601/RFC3339 and Unix timestamp fields in JSON inputs, environment facts,
// clocks, gateway requests (including key_args/args/params arrays), gateway
// responses (including typed {"t":"time","v":"..."} cells), and outputs shifted
// uniformly by whole-second delta = (now - journal.Header.Meta.RecordedAt).
// The original j and any file on disk are never modified.
func RebaseJournalTimestamps(j *journal.Journal, now time.Time) (*journal.Journal, time.Duration) {
	if j == nil {
		return nil, 0
	}
	recordedAt, ok := parseJournalRecordedAt(j.Header.Meta.RecordedAt)
	if !ok {
		return j, 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	// Truncate delta to whole seconds so Unix-second, RFC3339, and naive
	// ISO-8601 timestamps always shift by the exact same offset with zero
	// subsecond rounding skew.
	delta := now.Sub(recordedAt).Truncate(time.Second)

	cp := cloneJournalDeep(j)
	cp.Header.Meta.RecordedAt = recordedAt.Add(delta).UTC().Format(time.RFC3339Nano)
	if delta == 0 {
		return cp, 0
	}

	inputOpts := jsonRebaseOptions{decodeBatchValues: true}
	gwReqOpts := jsonRebaseOptions{rebaseArgArrays: true}
	gwRespOpts := jsonRebaseOptions{rebaseTypedTimes: true}
	outOpts := jsonRebaseOptions{}

	for i := range cp.Records {
		rec := &cp.Records[i]
		switch rec.Type {
		case journal.TypeInput:
			if rebased, changed := rebaseJSONBytes(rec.Data, delta, inputOpts); changed {
				rec.Data = rebased
			}
		case journal.TypeEnvironment:
			for fi := range rec.Facts {
				f := &rec.Facts[fi]
				if f.Form != journal.FactValue || len(f.Value) == 0 {
					continue
				}
				if rebased, changed := rebaseEnvFactValue(f.Key, f.Value, delta); changed {
					f.Value = rebased
				}
			}
		case journal.TypeClock:
			rec.UnixNanos += delta.Nanoseconds()
		case journal.TypeGateway:
			if rebased, changed := rebaseJSONBytes(rec.Request, delta, gwReqOpts); changed {
				rec.Request = rebased
			}
			if rebased, changed := rebaseJSONBytes(rec.Response, delta, gwRespOpts); changed {
				rec.Response = rebased
			}
		case journal.TypeOutput:
			if rebased, changed := rebaseJSONBytes(rec.Data, delta, outOpts); changed {
				rec.Data = rebased
			}
		}
	}
	return cp, delta
}

func cloneJournalDeep(j *journal.Journal) *journal.Journal {
	cp := *j
	if j.Header.Meta.Segment != nil {
		seg := *j.Header.Meta.Segment
		cp.Header.Meta.Segment = &seg
	}
	if j.Header.Meta.CutFrom != nil {
		cf := *j.Header.Meta.CutFrom
		cp.Header.Meta.CutFrom = &cf
	}
	if j.Header.Meta.Variant != nil {
		v := *j.Header.Meta.Variant
		cp.Header.Meta.Variant = &v
	}
	cp.Records = make([]journal.Record, len(j.Records))
	for i, r := range j.Records {
		cp.Records[i] = r.Clone()
	}
	return &cp
}

func rebaseEnvFactValue(key string, val []byte, delta time.Duration) ([]byte, bool) {
	trimmed := bytes.TrimSpace(val)
	if len(trimmed) == 0 {
		return val, false
	}
	// JSON object/array env fact.
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if rebased, changed := rebaseJSONBytes(trimmed, delta, jsonRebaseOptions{}); changed {
			return rebased, true
		}
		return val, false
	}
	s := string(trimmed)
	// Any standalone ISO-8601/RFC3339 timestamp string in environment facts.
	if shifted, ok := shiftTimestampString(s, delta, false, time.Time{}, 0); ok {
		return []byte(shifted), true
	}
	// For env keys explicitly named as timestamps (e.g. env.STARTED_AT, env.EVENT_TIMESTAMP),
	// also shift plausible Unix epoch integer/float values.
	baseKey := key
	if dot := strings.LastIndexByte(baseKey, '.'); dot >= 0 {
		baseKey = baseKey[dot+1:]
	}
	if isTimestampFieldName(baseKey) {
		if shifted, ok := shiftTimestampString(s, delta, true, time.Time{}, 0); ok {
			return []byte(shifted), true
		}
	}
	return val, false
}

type jsonRebaseOptions struct {
	anchor            time.Time
	maxAnchorDist     time.Duration
	decodeBatchValues bool // decode and rebase JSON inside kafka-batch value_b64
	rebaseArgArrays   bool // rebase standalone ISO-8601/RFC3339 strings inside key_args/args/params arrays
	rebaseTypedTimes  bool // rebase {"t":"time","v":"..."} cells in SQL gateway responses
}

func isGatewayArgArrayKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "key_args", "args", "params":
		return true
	default:
		return false
	}
}

// rebaseJSONBytes rewrites recognized timestamp fields inside valid JSON bytes
// while preserving exact key ordering, whitespace, and non-timestamp bytes
// verbatim (so Go struct-marshaled outputs and StrictSeq gateway requests keep
// exact byte-for-byte layout).
func rebaseJSONBytes(data []byte, delta time.Duration, opts jsonRebaseOptions) ([]byte, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid(data) {
		return data, false
	}
	rw := jsonRebaser{
		src:   data,
		delta: delta,
		opts:  opts,
	}
	rw.skipWS()
	if !rw.rewriteValue("", false, false, false) {
		return data, false
	}
	if !rw.changed {
		return data, false
	}
	rw.out = append(rw.out, rw.src[rw.pos:]...)
	return rw.out, true
}

type jsonRebaser struct {
	src     []byte
	pos     int
	out     []byte
	changed bool
	delta   time.Duration
	opts    jsonRebaseOptions
}

func (r *jsonRebaser) skipWS() {
	start := r.pos
	for r.pos < len(r.src) {
		switch r.src[r.pos] {
		case ' ', '\t', '\r', '\n':
			r.pos++
		default:
			r.out = append(r.out, r.src[start:r.pos]...)
			return
		}
	}
	r.out = append(r.out, r.src[start:r.pos]...)
}

func (r *jsonRebaser) scanStringEnd() (int, bool) {
	if r.pos >= len(r.src) || r.src[r.pos] != '"' {
		return 0, false
	}
	i := r.pos + 1
	for i < len(r.src) {
		c := r.src[i]
		if c == '\\' {
			i += 2
			continue
		}
		if c == '"' {
			return i + 1, true
		}
		i++
	}
	return 0, false
}

func (r *jsonRebaser) rewriteValue(fieldKey string, checkField, inArgArray, inTypedTimeObj bool) bool {
	if r.pos >= len(r.src) {
		return false
	}
	switch r.src[r.pos] {
	case '{':
		return r.rewriteObject()
	case '[':
		argArr := inArgArray || (r.opts.rebaseArgArrays && checkField && isGatewayArgArrayKey(fieldKey))
		return r.rewriteArray(argArr)
	case '"':
		end, ok := r.scanStringEnd()
		if !ok {
			return false
		}
		rawTok := r.src[r.pos:end]
		r.pos = end
		var s string
		if json.Unmarshal(rawTok, &s) == nil {
			switch {
			case checkField && r.opts.decodeBatchValues && fieldKey == "value_b64" && s != "":
				if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
					if rebased, rc := rebaseJSONBytes(raw, r.delta, jsonRebaseOptions{anchor: r.opts.anchor, maxAnchorDist: r.opts.maxAnchorDist}); rc {
						encoded := base64.StdEncoding.EncodeToString(rebased)
						if marshaled, err := marshalJSONStringNoEscape(encoded); err == nil {
							r.out = append(r.out, marshaled...)
							r.changed = true
							return true
						}
					}
				}
			case checkField && inTypedTimeObj && fieldKey == "v":
				if shifted, ok := shiftTimestampString(s, r.delta, false, r.opts.anchor, r.opts.maxAnchorDist); ok && shifted != s {
					if marshaled, err := marshalJSONStringNoEscape(shifted); err == nil {
						r.out = append(r.out, marshaled...)
						r.changed = true
						return true
					}
				}
			case checkField && isTimestampFieldName(fieldKey):
				if shifted, ok := shiftTimestampString(s, r.delta, true, r.opts.anchor, r.opts.maxAnchorDist); ok && shifted != s {
					if marshaled, err := marshalJSONStringNoEscape(shifted); err == nil {
						r.out = append(r.out, marshaled...)
						r.changed = true
						return true
					}
				}
			case inArgArray:
				// Shift standalone ISO-8601/RFC3339 timestamps inside gateway
				// key_args/args/params arrays without touching plain numbers or IDs.
				if shifted, ok := shiftTimestampString(s, r.delta, false, r.opts.anchor, r.opts.maxAnchorDist); ok && shifted != s {
					if marshaled, err := marshalJSONStringNoEscape(shifted); err == nil {
						r.out = append(r.out, marshaled...)
						r.changed = true
						return true
					}
				}
			}
		}
		r.out = append(r.out, rawTok...)
		return true
	case 't', 'f', 'n':
		start := r.pos
		for r.pos < len(r.src) && r.src[r.pos] >= 'a' && r.src[r.pos] <= 'z' {
			r.pos++
		}
		r.out = append(r.out, r.src[start:r.pos]...)
		return true
	default:
		// JSON number.
		start := r.pos
		for r.pos < len(r.src) {
			switch r.src[r.pos] {
			case '-', '+', '.', 'e', 'E', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
				r.pos++
			default:
				goto doneNum
			}
		}
	doneNum:
		if r.pos == start {
			return false
		}
		rawNum := r.src[start:r.pos]
		if checkField && isTimestampFieldName(fieldKey) {
			if shifted, ok := shiftTimestampNumber(json.Number(rawNum), r.delta, r.opts.anchor, r.opts.maxAnchorDist); ok && string(shifted) != string(rawNum) {
				r.out = append(r.out, shifted...)
				r.changed = true
				return true
			}
		}
		r.out = append(r.out, rawNum...)
		return true
	}
}

func (r *jsonRebaser) rewriteObject() bool {
	typedTimeObj := r.opts.rebaseTypedTimes && isTypedTimeObject(r.src[r.pos:])
	r.out = append(r.out, '{')
	r.pos++
	r.skipWS()
	if r.pos < len(r.src) && r.src[r.pos] == '}' {
		r.out = append(r.out, '}')
		r.pos++
		return true
	}
	for {
		end, ok := r.scanStringEnd()
		if !ok {
			return false
		}
		rawKey := r.src[r.pos:end]
		var key string
		if err := json.Unmarshal(rawKey, &key); err != nil {
			return false
		}
		r.out = append(r.out, rawKey...)
		r.pos = end
		r.skipWS()
		if r.pos >= len(r.src) || r.src[r.pos] != ':' {
			return false
		}
		r.out = append(r.out, ':')
		r.pos++
		r.skipWS()
		if !r.rewriteValue(key, true, false, typedTimeObj) {
			return false
		}
		r.skipWS()
		if r.pos >= len(r.src) {
			return false
		}
		if r.src[r.pos] == ',' {
			r.out = append(r.out, ',')
			r.pos++
			r.skipWS()
			continue
		}
		if r.src[r.pos] == '}' {
			r.out = append(r.out, '}')
			r.pos++
			return true
		}
		return false
	}
}

func (r *jsonRebaser) rewriteArray(inArgArray bool) bool {
	r.out = append(r.out, '[')
	r.pos++
	r.skipWS()
	if r.pos < len(r.src) && r.src[r.pos] == ']' {
		r.out = append(r.out, ']')
		r.pos++
		return true
	}
	for {
		if !r.rewriteValue("", false, inArgArray, false) {
			return false
		}
		r.skipWS()
		if r.pos >= len(r.src) {
			return false
		}
		if r.src[r.pos] == ',' {
			r.out = append(r.out, ',')
			r.pos++
			r.skipWS()
			continue
		}
		if r.src[r.pos] == ']' {
			r.out = append(r.out, ']')
			r.pos++
			return true
		}
		return false
	}
}

// isTypedTimeObject reports whether the JSON object starting at b[0]=='{' is a
// kavachpgx typed time cell (e.g. {"t":"time","v":"2026-01-15T10:00:00Z"}).
func isTypedTimeObject(b []byte) bool {
	if len(b) < 2 || b[0] != '{' {
		return false
	}
	// Only check small flat objects (typed SQL cells have {"t":..., "v":...}).
	end := findFlatObjectEnd(b, 256)
	if end <= 0 {
		return false
	}
	var cell struct {
		T string `json:"t"`
		V string `json:"v"`
	}
	if json.Unmarshal(b[:end], &cell) != nil || cell.V == "" {
		return false
	}
	switch strings.ToLower(cell.T) {
	case "time", "timestamp", "timestamptz":
		return true
	default:
		return false
	}
}

func findFlatObjectEnd(b []byte, limit int) int {
	if len(b) == 0 || b[0] != '{' {
		return -1
	}
	maxLen := len(b)
	if maxLen > limit {
		maxLen = limit
	}
	inStr := false
	for i := 1; i < maxLen; i++ {
		c := b[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			return -1
		case '}':
			return i + 1
		}
	}
	return -1
}

func marshalJSONStringNoEscape(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func withinAnchor(ts, anchor time.Time, maxDist time.Duration) bool {
	if anchor.IsZero() || maxDist <= 0 {
		return true
	}
	return absDuration(ts.Sub(anchor)) <= maxDist
}

type tsFormat struct {
	parseLayout  string
	formatLayout string
	assumeUTC    bool
	needsDot     bool
}

var timestampStringFormats = []tsFormat{
	{parseLayout: time.RFC3339Nano, formatLayout: time.RFC3339Nano, needsDot: true},
	{parseLayout: time.RFC3339, formatLayout: time.RFC3339, needsDot: false},
	{parseLayout: "2006-01-02T15:04:05.999999999", formatLayout: "2006-01-02T15:04:05.999999999", assumeUTC: true, needsDot: true},
	{parseLayout: "2006-01-02T15:04:05", formatLayout: "2006-01-02T15:04:05", assumeUTC: true, needsDot: false},
	{parseLayout: "2006-01-02 15:04:05.999999999Z07:00", formatLayout: "2006-01-02 15:04:05.999999999Z07:00", needsDot: true},
	{parseLayout: "2006-01-02 15:04:05Z07:00", formatLayout: "2006-01-02 15:04:05Z07:00", needsDot: false},
	{parseLayout: "2006-01-02 15:04:05.999999999", formatLayout: "2006-01-02 15:04:05.999999999", assumeUTC: true, needsDot: true},
	{parseLayout: "2006-01-02 15:04:05", formatLayout: "2006-01-02 15:04:05", assumeUTC: true, needsDot: false},
}

func shiftTimestampString(s string, delta time.Duration, allowUnixString bool, anchor time.Time, maxAnchorDist time.Duration) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return s, false
	}
	hasDot := strings.Contains(trimmed, ".")
	for _, f := range timestampStringFormats {
		if f.needsDot != hasDot {
			continue
		}
		t, err := time.Parse(f.parseLayout, trimmed)
		if err != nil {
			continue
		}
		if f.assumeUTC {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
		}
		// Never shift sentinel/zero or pre-epoch timestamps (e.g. 0001-01-01T00:00:00Z).
		if t.Year() < 1971 {
			return s, false
		}
		if !withinAnchor(t, anchor, maxAnchorDist) {
			return s, false
		}
		shifted := t.Add(delta)
		return shifted.Format(f.formatLayout), true
	}
	if allowUnixString {
		if num, ok := shiftTimestampNumber(json.Number(trimmed), delta, anchor, maxAnchorDist); ok {
			return string(num), true
		}
	}
	return s, false
}

// shiftTimestampNumber shifts plausible Unix epoch values (seconds,
// milliseconds, microseconds, nanoseconds, or float seconds) while ignoring
// small integers (e.g. durations or zero).
func shiftTimestampNumber(n json.Number, delta time.Duration, anchor time.Time, maxAnchorDist time.Duration) (json.Number, bool) {
	raw := strings.TrimSpace(string(n))
	if raw == "" {
		return n, false
	}
	if !strings.ContainsAny(raw, ".eE") {
		iv, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return n, false
		}
		switch {
		case iv >= 1_000_000_000 && iv < 100_000_000_000:
			ts := time.Unix(iv, 0).UTC()
			if !withinAnchor(ts, anchor, maxAnchorDist) {
				return n, false
			}
			shifted := iv + int64(math.Round(delta.Seconds()))
			return json.Number(strconv.FormatInt(shifted, 10)), true
		case iv >= 1_000_000_000_000 && iv < 100_000_000_000_000:
			ts := time.UnixMilli(iv).UTC()
			if !withinAnchor(ts, anchor, maxAnchorDist) {
				return n, false
			}
			shifted := iv + delta.Milliseconds()
			return json.Number(strconv.FormatInt(shifted, 10)), true
		case iv >= 1_000_000_000_000_000 && iv < 100_000_000_000_000_000:
			ts := time.UnixMicro(iv).UTC()
			if !withinAnchor(ts, anchor, maxAnchorDist) {
				return n, false
			}
			shifted := iv + delta.Microseconds()
			return json.Number(strconv.FormatInt(shifted, 10)), true
		case iv >= 1_000_000_000_000_000_000:
			ts := time.Unix(0, iv).UTC()
			if !withinAnchor(ts, anchor, maxAnchorDist) {
				return n, false
			}
			shifted := iv + delta.Nanoseconds()
			return json.Number(strconv.FormatInt(shifted, 10)), true
		default:
			return n, false
		}
	}
	fv, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
		return n, false
	}
	if fv >= 1e9 && fv < 1e11 {
		sec, frac := math.Modf(fv)
		ts := time.Unix(int64(sec), int64(frac*1e9)).UTC()
		if !withinAnchor(ts, anchor, maxAnchorDist) {
			return n, false
		}
		shifted := fv + delta.Seconds()
		return json.Number(strconv.FormatFloat(shifted, 'f', -1, 64)), true
	}
	return n, false
}

func parseTimestampValue(val any) (time.Time, bool) {
	switch x := val.(type) {
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return time.Time{}, false
		}
		hasDot := strings.Contains(trimmed, ".")
		for _, f := range timestampStringFormats {
			if f.needsDot != hasDot {
				continue
			}
			if t, err := time.Parse(f.parseLayout, trimmed); err == nil {
				if f.assumeUTC {
					t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
				}
				return t.UTC(), true
			}
		}
		return parseTimestampNumber(json.Number(trimmed))
	case json.Number:
		return parseTimestampNumber(x)
	default:
		return time.Time{}, false
	}
}

func parseTimestampNumber(n json.Number) (time.Time, bool) {
	raw := strings.TrimSpace(string(n))
	if raw == "" {
		return time.Time{}, false
	}
	if !strings.ContainsAny(raw, ".eE") {
		iv, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return time.Time{}, false
		}
		switch {
		case iv >= 1_000_000_000 && iv < 100_000_000_000:
			return time.Unix(iv, 0).UTC(), true
		case iv >= 1_000_000_000_000 && iv < 100_000_000_000_000:
			return time.UnixMilli(iv).UTC(), true
		case iv >= 1_000_000_000_000_000 && iv < 100_000_000_000_000_000:
			return time.UnixMicro(iv).UTC(), true
		case iv >= 1_000_000_000_000_000_000:
			return time.Unix(0, iv).UTC(), true
		default:
			return time.Time{}, false
		}
	}
	fv, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
		return time.Time{}, false
	}
	if fv >= 1e9 && fv < 1e11 {
		sec, frac := math.Modf(fv)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
	}
	return time.Time{}, false
}
