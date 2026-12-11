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

	"github.com/kavachlabs/kavach/journal"
)

// --- Wall-clock expiry rot detection (Section 4.4) ---

const (
	clockRotMinAge     = time.Hour
	clockRotWallWindow = 60 * time.Second
)

var clockRotOutputTimestampFields = map[string]bool{
	"failed_at":  true,
	"expired_at": true,
	"timestamp":  true,
}

func parseJournalRecordedAt(s string) (time.Time, bool) {
	t, _, ok := parseFormattedTimestamp(s)
	if !ok {
		return time.Time{}, false
	}
	return t.UTC(), true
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
	if age <= clockRotMinAge || recordedClockReads(st) > 0 {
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
		if w := detectStepClockRot(recordedAt, now, bySeq[sr.Seq], sr, variant, baseline); w != nil {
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
				if ts, ok := parseTimestampValue(val); ok && absDuration(now.Sub(ts)) <= window {
					return k, ts, true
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
	if j == nil {
		return nil
	}
	cp := *j
	cp.Header.Meta = cloneMeta(j.Header.Meta)
	cp.Records = cloneRecordsSlice(j.Records)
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
	rw := jsonRebaser{src: data, delta: delta, opts: opts}
	rw.skipWS()
	if !rw.rewriteValue("", false, false, false) || !rw.changed {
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
	for i := r.pos + 1; i < len(r.src); i++ {
		if r.src[i] == '\\' {
			i++
			continue
		}
		if r.src[i] == '"' {
			return i + 1, true
		}
	}
	return 0, false
}

func (r *jsonRebaser) emitJSONString(s string) bool {
	r.out = append(r.out, marshalJSONNoEscape(s)...)
	r.changed = true
	return true
}

func (r *jsonRebaser) emitShiftedString(s string, allowUnix bool) bool {
	if shifted, ok := shiftTimestampString(s, r.delta, allowUnix, r.opts.anchor, r.opts.maxAnchorDist); ok && shifted != s {
		return r.emitJSONString(shifted)
	}
	return false
}

func (r *jsonRebaser) nextContainerElem(closeByte byte) (done, ok bool) {
	r.skipWS()
	if r.pos >= len(r.src) {
		return false, false
	}
	switch r.src[r.pos] {
	case ',':
		r.out = append(r.out, ',')
		r.pos++
		r.skipWS()
		return false, true
	case closeByte:
		r.out = append(r.out, closeByte)
		r.pos++
		return true, true
	default:
		return false, false
	}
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
						return r.emitJSONString(base64.StdEncoding.EncodeToString(rebased))
					}
				}
			case checkField && inTypedTimeObj && fieldKey == "v":
				if r.emitShiftedString(s, false) {
					return true
				}
			case checkField && isTimestampFieldName(fieldKey):
				if r.emitShiftedString(s, true) {
					return true
				}
			case inArgArray:
				// Shift standalone ISO-8601/RFC3339 timestamps inside gateway
				// key_args/args/params arrays without touching plain numbers or IDs.
				if r.emitShiftedString(s, false) {
					return true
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
		done, ok := r.nextContainerElem('}')
		if !ok {
			return false
		}
		if done {
			return true
		}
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
		done, ok := r.nextContainerElem(']')
		if !ok {
			return false
		}
		if done {
			return true
		}
	}
}

// isTypedTimeObject reports whether the JSON object starting at b[0]=='{' is a
// kavachpgx typed time cell (e.g. {"t":"time","v":"2026-01-15T10:00:00Z"}).
func isTypedTimeObject(b []byte) bool {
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

func parseFormattedTimestamp(s string) (time.Time, tsFormat, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return time.Time{}, tsFormat{}, false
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
		return t, f, true
	}
	return time.Time{}, tsFormat{}, false
}

func shiftTimestampString(s string, delta time.Duration, allowUnixString bool, anchor time.Time, maxAnchorDist time.Duration) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return s, false
	}
	if t, f, ok := parseFormattedTimestamp(trimmed); ok {
		// Never shift sentinel/zero or pre-epoch timestamps (e.g. 0001-01-01T00:00:00Z).
		if t.Year() < 1971 || !withinAnchor(t, anchor, maxAnchorDist) {
			return s, false
		}
		return t.Add(delta).Format(f.formatLayout), true
	}
	if allowUnixString {
		if num, ok := shiftTimestampNumber(json.Number(trimmed), delta, anchor, maxAnchorDist); ok {
			return string(num), true
		}
	}
	return s, false
}

type unixScale uint8

const (
	unixNone unixScale = iota
	unixSec
	unixMilli
	unixMicro
	unixNano
	unixFloatSec
)

func parseUnixNumber(n json.Number) (time.Time, unixScale, int64, float64) {
	raw := strings.TrimSpace(string(n))
	if raw == "" {
		return time.Time{}, unixNone, 0, 0
	}
	if !strings.ContainsAny(raw, ".eE") {
		iv, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return time.Time{}, unixNone, 0, 0
		}
		switch {
		case iv >= 1_000_000_000 && iv < 100_000_000_000:
			return time.Unix(iv, 0).UTC(), unixSec, iv, 0
		case iv >= 1_000_000_000_000 && iv < 100_000_000_000_000:
			return time.UnixMilli(iv).UTC(), unixMilli, iv, 0
		case iv >= 1_000_000_000_000_000 && iv < 100_000_000_000_000_000:
			return time.UnixMicro(iv).UTC(), unixMicro, iv, 0
		case iv >= 1_000_000_000_000_000_000:
			return time.Unix(0, iv).UTC(), unixNano, iv, 0
		default:
			return time.Time{}, unixNone, 0, 0
		}
	}
	fv, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(fv) || math.IsInf(fv, 0) {
		return time.Time{}, unixNone, 0, 0
	}
	if fv >= 1e9 && fv < 1e11 {
		sec, frac := math.Modf(fv)
		return time.Unix(int64(sec), int64(frac*1e9)).UTC(), unixFloatSec, 0, fv
	}
	return time.Time{}, unixNone, 0, 0
}

// shiftTimestampNumber shifts plausible Unix epoch values (seconds,
// milliseconds, microseconds, nanoseconds, or float seconds) while ignoring
// small integers (e.g. durations or zero).
func shiftTimestampNumber(n json.Number, delta time.Duration, anchor time.Time, maxAnchorDist time.Duration) (json.Number, bool) {
	ts, scale, iv, fv := parseUnixNumber(n)
	if scale == unixNone || !withinAnchor(ts, anchor, maxAnchorDist) {
		return n, false
	}
	switch scale {
	case unixSec:
		return json.Number(strconv.FormatInt(iv+int64(math.Round(delta.Seconds())), 10)), true
	case unixMilli:
		return json.Number(strconv.FormatInt(iv+delta.Milliseconds(), 10)), true
	case unixMicro:
		return json.Number(strconv.FormatInt(iv+delta.Microseconds(), 10)), true
	case unixNano:
		return json.Number(strconv.FormatInt(iv+delta.Nanoseconds(), 10)), true
	case unixFloatSec:
		return json.Number(strconv.FormatFloat(fv+delta.Seconds(), 'f', -1, 64)), true
	default:
		return n, false
	}
}

func parseTimestampValue(val any) (time.Time, bool) {
	switch x := val.(type) {
	case string:
		if t, _, ok := parseFormattedTimestamp(x); ok {
			return t.UTC(), true
		}
		return parseTimestampNumber(json.Number(strings.TrimSpace(x)))
	case json.Number:
		return parseTimestampNumber(x)
	default:
		return time.Time{}, false
	}
}

func parseTimestampNumber(n json.Number) (time.Time, bool) {
	ts, scale, _, _ := parseUnixNumber(n)
	return ts, scale != unixNone
}
