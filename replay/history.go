package replay

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/journal"
)

// History event kinds in invocation/completion logs.
const (
	HistoryKindInvoke = "invoke"
	HistoryKindOK     = "ok"
	HistoryKindFail   = "fail"
	HistoryKindInfo   = "info"
)

// HistoryEvent is one event in an operation history stream.
type HistoryEvent struct {
	History  string `json:"history,omitempty"`
	Process  string `json:"process"`
	Kind     string `json:"kind"` // invoke | ok | fail | info
	TimeNS   int64  `json:"time_ns,omitempty"`
	Op       string `json:"op"`
	Args     any    `json:"args,omitempty"`
	Position int    `json:"position"`
}

// UnmarshalJSON decodes a HistoryEvent while accepting integer or string
// process identifiers, either time_ns or time, and optional flat key/value
// fields when args is omitted.
func (e *HistoryEvent) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if v, ok := raw["history"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("history: %w", err)
		}
		e.History = s
	}
	if v, ok := raw["process"]; ok {
		s, err := decodeScalarAsString(v)
		if err != nil {
			return fmt.Errorf("process: %w", err)
		}
		e.Process = s
	}
	if v, ok := raw["kind"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("kind: %w", err)
		}
		e.Kind = strings.ToLower(strings.TrimSpace(s))
	}
	if v, ok := raw["time_ns"]; ok {
		var t int64
		if err := json.Unmarshal(v, &t); err != nil {
			return fmt.Errorf("time_ns: %w", err)
		}
		e.TimeNS = t
	} else if v, ok := raw["time"]; ok {
		var t int64
		if err := json.Unmarshal(v, &t); err != nil {
			return fmt.Errorf("time: %w", err)
		}
		e.TimeNS = t
	}
	if v, ok := raw["op"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("op: %w", err)
		}
		e.Op = strings.TrimSpace(s)
	}
	if v, ok := raw["position"]; ok {
		var p int
		if err := json.Unmarshal(v, &p); err != nil {
			return fmt.Errorf("position: %w", err)
		}
		e.Position = p
	}
	if v, ok := raw["args"]; ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		var args any
		if err := json.Unmarshal(v, &args); err != nil {
			return fmt.Errorf("args: %w", err)
		}
		e.Args = args
	} else {
		// Lift common flat history fields into Args if args was omitted.
		flatKeys := []string{
			"key", "value", "val", "expected", "old", "new", "to", "from",
			"ok", "applied", "swapped", "success", "version", "ver", "rev",
			"id", "op_id", "msg_id", "tx_id", "ops", "error", "partition_key",
		}
		var lifted map[string]any
		for _, k := range flatKeys {
			if v, ok := raw[k]; ok {
				var val any
				if err := json.Unmarshal(v, &val); err != nil {
					return fmt.Errorf("%s: %w", k, err)
				}
				if lifted == nil {
					lifted = make(map[string]any)
				}
				lifted[k] = val
			}
		}
		if lifted != nil {
			e.Args = lifted
		}
	}
	return nil
}

func decodeScalarAsString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", err
		}
		return s, nil
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		return num.String(), nil
	}
	var b bool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		return strconv.FormatBool(b), nil
	}
	return "", fmt.Errorf("expected string or number, got %s", string(trimmed))
}

// HistoryAnomaly describes one detected violation in an operation history.
type HistoryAnomaly struct {
	Kind      string         `json:"kind"`
	Message   string         `json:"message"`
	Key       string         `json:"key,omitempty"`
	Ops       []int          `json:"ops,omitempty"`
	Processes []string       `json:"processes,omitempty"`
	Witness   []HistoryEvent `json:"witness,omitempty"`
	Detail    map[string]any `json:"detail,omitempty"`
}

// HistoryCheckResult is the unified result returned by all history checkers.
type HistoryCheckResult struct {
	Name      string           `json:"name"`
	Type      string           `json:"type"`
	Passed    bool             `json:"passed"`
	Undecided bool             `json:"undecided,omitempty"`
	Ops       int              `json:"ops"`
	Keys      int              `json:"keys"`
	Summary   string           `json:"summary"`
	Witness   []HistoryEvent   `json:"witness,omitempty"`
	Anomalies []HistoryAnomaly `json:"anomalies,omitempty"`
}

// ParseHistoryLines parses operation history events from a text stream.
// It supports lines prefixed or tagged with KAVACH-HIST or HYDO-HIST (JSON or
// key=value format) as well as standalone JSONL lines that carry valid history
// fields (kind in invoke|ok|fail|info and non-empty op). Unrelated log lines
// are skipped.
func ParseHistoryLines(r io.Reader) ([]HistoryEvent, error) {
	if r == nil {
		return nil, errors.New("kavach: nil reader")
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var events []HistoryEvent
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		if payload, tagged := extractHistTagPayload(line); tagged {
			ev, hasPos, err := parseTaggedHistoryPayload(payload)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			if !hasPos {
				ev.Position = len(events)
			}
			events = append(events, ev)
			continue
		}

		if strings.HasPrefix(line, "{") {
			ev, hasPos, ok, err := tryParseRawJSONHistory(line)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", lineNo, err)
			}
			if ok {
				if !hasPos {
					ev.Position = len(events)
				}
				events = append(events, ev)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("kavach: scanning history: %w", err)
	}
	return events, nil
}

func extractHistTagPayload(line string) (string, bool) {
	for _, tag := range []string{"KAVACH-HIST", "HYDO-HIST"} {
		idx := strings.Index(line, tag)
		if idx < 0 {
			continue
		}
		if idx > 0 {
			prev := line[idx-1]
			if prev != ' ' && prev != '\t' && prev != ']' && prev != ':' {
				continue
			}
		}
		rest := line[idx+len(tag):]
		if rest == "" {
			return "", true
		}
		first := rest[0]
		if first != ' ' && first != '\t' && first != ':' && first != '=' {
			continue
		}
		rest = strings.TrimLeft(rest, " \t:=")
		return rest, true
	}
	return "", false
}

func parseTaggedHistoryPayload(payload string) (HistoryEvent, bool, error) {
	if payload == "" {
		return HistoryEvent{}, false, errors.New("empty history payload")
	}
	if strings.HasPrefix(payload, "{") {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payload), &raw); err != nil {
			return HistoryEvent{}, false, fmt.Errorf("invalid history JSON: %w", err)
		}
		var ev HistoryEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return HistoryEvent{}, false, fmt.Errorf("invalid history event: %w", err)
		}
		if err := validateHistoryEvent(&ev); err != nil {
			return HistoryEvent{}, false, err
		}
		_, hasPos := raw["position"]
		return ev, hasPos, nil
	}

	// Fallback key=value parsing (e.g. process=p1 kind=invoke op=write key=x value=1).
	ev, hasPos, err := parseKeyValueHistory(payload)
	if err != nil {
		return HistoryEvent{}, false, err
	}
	if err := validateHistoryEvent(&ev); err != nil {
		return HistoryEvent{}, false, err
	}
	return ev, hasPos, nil
}

func parseKeyValueHistory(payload string) (HistoryEvent, bool, error) {
	fields := splitKVTokens(payload)
	if len(fields) == 0 {
		return HistoryEvent{}, false, errors.New("empty key=value history line")
	}
	var ev HistoryEvent
	var hasPos bool
	args := map[string]any{}
	for _, tok := range fields {
		eq := strings.IndexByte(tok, '=')
		if eq <= 0 {
			return HistoryEvent{}, false, fmt.Errorf("expected key=value token, got %q", tok)
		}
		k := tok[:eq]
		v := unquoteToken(tok[eq+1:])
		switch k {
		case "history":
			ev.History = v
		case "process", "proc":
			ev.Process = v
		case "kind":
			ev.Kind = strings.ToLower(v)
		case "op":
			ev.Op = v
		case "time_ns", "time":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return HistoryEvent{}, false, fmt.Errorf("invalid %s %q: %w", k, v, err)
			}
			ev.TimeNS = n
		case "position", "pos":
			p, err := strconv.Atoi(v)
			if err != nil {
				return HistoryEvent{}, false, fmt.Errorf("invalid %s %q: %w", k, v, err)
			}
			ev.Position = p
			hasPos = true
		case "args":
			var parsed any
			if err := json.Unmarshal([]byte(v), &parsed); err != nil {
				return HistoryEvent{}, false, fmt.Errorf("invalid args JSON: %w", err)
			}
			ev.Args = parsed
		default:
			var parsed any
			if err := json.Unmarshal([]byte(v), &parsed); err == nil {
				args[k] = parsed
			} else {
				args[k] = v
			}
		}
	}
	if ev.Args == nil && len(args) > 0 {
		ev.Args = args
	}
	return ev, hasPos, nil
}

func splitKVTokens(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && quote != 0 {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if quote != 0 {
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == ' ' || c == '\t' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func unquoteToken(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		if s[0] == '"' {
			if u, err := strconv.Unquote(s); err == nil {
				return u
			}
		}
		return s[1 : len(s)-1]
	}
	return s
}

func tryParseRawJSONHistory(line string) (HistoryEvent, bool, bool, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return HistoryEvent{}, false, false, nil
	}
	kindRaw, hasKind := raw["kind"]
	if !hasKind {
		return HistoryEvent{}, false, false, nil
	}
	var kind string
	if err := json.Unmarshal(kindRaw, &kind); err != nil {
		return HistoryEvent{}, false, false, nil
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if !validHistoryKind(kind) {
		return HistoryEvent{}, false, false, nil
	}
	var ev HistoryEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return HistoryEvent{}, false, false, fmt.Errorf("invalid history event: %w", err)
	}
	if err := validateHistoryEvent(&ev); err != nil {
		return HistoryEvent{}, false, false, err
	}
	_, hasPos := raw["position"]
	return ev, hasPos, true, nil
}

func validHistoryKind(k string) bool {
	switch k {
	case HistoryKindInvoke, HistoryKindOK, HistoryKindFail, HistoryKindInfo:
		return true
	default:
		return false
	}
}

func validateHistoryEvent(ev *HistoryEvent) error {
	ev.Kind = strings.ToLower(strings.TrimSpace(ev.Kind))
	if !validHistoryKind(ev.Kind) {
		return fmt.Errorf("invalid history kind %q (want invoke|ok|fail|info)", ev.Kind)
	}
	if strings.TrimSpace(ev.Op) == "" {
		return errors.New("history event missing op")
	}
	if strings.TrimSpace(ev.Process) == "" {
		ev.Process = "0"
	}
	return nil
}

// AckedExtractOptions controls how ExtractAckedHistory lifts a replay Result
// (and optional original Journal) into invoke/ok/fail/info HistoryEvents.
type AckedExtractOptions struct {
	History           string
	Journal           *journal.Journal
	AckSinks          []string
	FailSinks         []string
	OpField           string
	KeyField          string
	ValueField        string
	IDField           string
	ProcessField      string
	DefaultProcess    string
	DefaultOp         string
	PanicAsFail       bool
	InfoErrorPatterns []string
	IncludeProbes     bool
	OpExtractor       func(sr StepResult, input []byte) (op string, args map[string]any)
	OutcomeClassifier func(sr StepResult, input []byte) string
}

// ExtractAckedHistory lifts replay step inputs, outputs, and errors/panics/crashes
// into invoke and completion (ok/fail/info) HistoryEvents suitable for outcome
// checking and linearizability/message analysis.
func ExtractAckedHistory(res *Result, opts AckedExtractOptions) ([]HistoryEvent, error) {
	if res == nil {
		return nil, errors.New("kavach: nil replay result")
	}
	histName := opts.History
	if histName == "" {
		histName = res.Service
	}
	if histName == "" {
		histName = "default"
	}
	defaultProc := opts.DefaultProcess
	if defaultProc == "" {
		defaultProc = "p0"
	}
	defaultOp := opts.DefaultOp
	if defaultOp == "" {
		defaultOp = "step"
	}

	inputsBySeq, clocksBySeq := indexJournalSteps(opts.Journal)
	ackSinks := makeSinkSet(opts.AckSinks)
	failSinks := makeSinkSet(opts.FailSinks)

	var events []HistoryEvent
	pos := 0
	for _, sr := range res.Steps {
		inBytes := inputsBySeq[sr.Seq]
		clockNS := clocksBySeq[sr.Seq]

		proc := extractStepProcess(sr, inBytes, opts)
		if proc == "" {
			proc = defaultProc
		}

		op, invokeArgs, okArgs := extractStepOpAndArgs(sr, inBytes, opts, defaultOp)
		kind := classifyStepOutcome(sr, inBytes, opts, ackSinks, failSinks)

		events = append(events, HistoryEvent{
			History:  histName,
			Process:  proc,
			Kind:     HistoryKindInvoke,
			TimeNS:   clockNS,
			Op:       op,
			Args:     invokeArgs,
			Position: pos,
		})
		pos++

		events = append(events, HistoryEvent{
			History:  histName,
			Process:  proc,
			Kind:     kind,
			TimeNS:   clockNS,
			Op:       op,
			Args:     okArgs,
			Position: pos,
		})
		pos++
	}

	if opts.IncludeProbes {
		for _, pr := range res.Probes {
			sr := StepResult{
				Seq:         pr.Seq,
				Outputs:     pr.Outputs,
				Panic:       pr.Panic,
				Error:       pr.Error,
				Crash:       pr.Crash,
				Timeout:     pr.Timeout,
				Synthesized: pr.Synthesized,
			}
			if sr.Error == "" && pr.Invariant != "" {
				sr.Error = pr.FailureDetail()
			}
			proc := extractStepProcess(sr, pr.Input, opts)
			if proc == "" {
				proc = defaultProc
			}
			op, invokeArgs, okArgs := extractStepOpAndArgs(sr, pr.Input, opts, defaultOp)
			kind := classifyStepOutcome(sr, pr.Input, opts, ackSinks, failSinks)

			events = append(events, HistoryEvent{
				History:  histName,
				Process:  proc,
				Kind:     HistoryKindInvoke,
				Op:       op,
				Args:     invokeArgs,
				Position: pos,
			})
			pos++
			events = append(events, HistoryEvent{
				History:  histName,
				Process:  proc,
				Kind:     kind,
				Op:       op,
				Args:     okArgs,
				Position: pos,
			})
			pos++
		}
	}

	return events, nil
}

func indexJournalSteps(j *journal.Journal) (map[uint64][]byte, map[uint64]int64) {
	inputs := map[uint64][]byte{}
	clocks := map[uint64]int64{}
	if j == nil {
		return inputs, clocks
	}
	var currentInputSeq uint64
	hasInput := false
	for _, rec := range j.Records {
		switch rec.Type {
		case journal.TypeInput:
			currentInputSeq = rec.Seq
			hasInput = true
			cp := make([]byte, len(rec.Data))
			copy(cp, rec.Data)
			inputs[rec.Seq] = cp
		case journal.TypeClock:
			if hasInput {
				if _, exists := clocks[currentInputSeq]; !exists {
					clocks[currentInputSeq] = rec.UnixNanos
				}
			}
		}
	}
	return inputs, clocks
}

func makeSinkSet(sinks []string) map[string]bool {
	if len(sinks) == 0 {
		return nil
	}
	out := make(map[string]bool, len(sinks))
	for _, s := range sinks {
		out[s] = true
	}
	return out
}

func decodeJSONMap(data []byte) map[string]any {
	if len(data) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(data), &m); err == nil {
		return m
	}
	return nil
}

func extractStepProcess(sr StepResult, input []byte, opts AckedExtractOptions) string {
	fields := []string{"process", "client", "worker", "session"}
	if opts.ProcessField != "" {
		fields = append([]string{opts.ProcessField}, fields...)
	}
	if inMap := decodeJSONMap(input); inMap != nil {
		if s := extractStringField(inMap, fields...); s != "" {
			return s
		}
	}
	for _, o := range sr.Outputs {
		if om := decodeJSONMap(o.Data); om != nil {
			if s := extractStringField(om, fields...); s != "" {
				return s
			}
		}
	}
	return ""
}

func extractStepOpAndArgs(sr StepResult, input []byte, opts AckedExtractOptions, defaultOp string) (string, map[string]any, map[string]any) {
	if opts.OpExtractor != nil {
		op, custom := opts.OpExtractor(sr, input)
		if op == "" {
			op = defaultOp
		}
		inv := cloneMap(custom)
		if inv == nil {
			inv = map[string]any{}
		}
		if _, has := inv["seq"]; !has {
			inv["seq"] = sr.Seq
		}
		done := cloneMap(inv)
		attachStepOutcomeFields(done, sr)
		return op, inv, done
	}

	inMap := decodeJSONMap(input)
	opFields := []string{"op", "cmd", "command", "type", "action", "method"}
	if opts.OpField != "" {
		opFields = append([]string{opts.OpField}, opFields...)
	}
	keyFields := []string{"key", "k"}
	if opts.KeyField != "" {
		keyFields = append([]string{opts.KeyField}, keyFields...)
	}
	valFields := []string{"value", "val", "result", "out"}
	if opts.ValueField != "" {
		valFields = append([]string{opts.ValueField}, valFields...)
	}
	idFields := []string{"id", "op_id", "msg_id", "request_id", "tx_id"}
	if opts.IDField != "" {
		idFields = append([]string{opts.IDField}, idFields...)
	}

	var op string
	if inMap != nil {
		op = extractStringField(inMap, opFields...)
	}
	var outMaps []map[string]any
	for _, o := range sr.Outputs {
		if m := decodeJSONMap(o.Data); m != nil {
			outMaps = append(outMaps, m)
			if op == "" {
				op = extractStringField(m, opFields...)
			}
		}
	}
	if op == "" && len(sr.Outputs) == 1 && sr.Outputs[0].Sink != "" {
		op = sr.Outputs[0].Sink
	}
	if op == "" {
		op = defaultOp
	}

	invokeArgs := map[string]any{"seq": sr.Seq}
	if inMap != nil {
		invokeArgs["input"] = inMap
		if k := extractStringField(inMap, keyFields...); k != "" {
			invokeArgs["key"] = k
		}
		if v, ok := extractAnyField(inMap, valFields...); ok {
			invokeArgs["value"] = v
		}
		if id := extractStringField(inMap, idFields...); id != "" {
			invokeArgs["id"] = id
		}
		if exp, ok := extractAnyField(inMap, "expected", "old"); ok {
			invokeArgs["expected"] = exp
		}
		if nv, ok := extractAnyField(inMap, "new", "to"); ok {
			invokeArgs["new"] = nv
		}
	} else if len(input) > 0 {
		invokeArgs["input"] = string(input)
	}

	doneArgs := cloneMap(invokeArgs)
	for _, m := range outMaps {
		if _, has := doneArgs["key"]; !has {
			if k := extractStringField(m, keyFields...); k != "" {
				doneArgs["key"] = k
			}
		}
		if v, ok := extractAnyField(m, valFields...); ok {
			doneArgs["value"] = v
		}
		if _, has := doneArgs["id"]; !has {
			if id := extractStringField(m, idFields...); id != "" {
				doneArgs["id"] = id
			}
		}
		if ver, ok := extractAnyField(m, "version", "ver", "rev"); ok {
			doneArgs["version"] = ver
		}
		if okVal, ok := extractAnyField(m, "ok", "applied", "swapped", "success"); ok {
			doneArgs["ok"] = okVal
		}
	}
	if _, has := doneArgs["id"]; !has {
		doneArgs["id"] = fmt.Sprintf("seq-%d", sr.Seq)
		invokeArgs["id"] = fmt.Sprintf("seq-%d", sr.Seq)
	}
	attachStepOutcomeFields(doneArgs, sr)
	return op, invokeArgs, doneArgs
}

func attachStepOutcomeFields(args map[string]any, sr StepResult) {
	if len(sr.Outputs) > 0 {
		outs := make([]map[string]any, 0, len(sr.Outputs))
		for _, o := range sr.Outputs {
			entry := map[string]any{"sink": o.Sink}
			if m := decodeJSONMap(o.Data); m != nil {
				entry["data"] = m
			} else {
				entry["data"] = string(o.Data)
			}
			outs = append(outs, entry)
		}
		args["outputs"] = outs
	}
	if sr.Error != "" {
		args["error"] = sr.Error
	}
	if sr.Panic != "" {
		args["panic"] = sr.Panic
	}
	if sr.Crash != "" {
		args["crash"] = sr.Crash
	}
	if sr.Timeout != "" {
		args["timeout"] = sr.Timeout
	}
}

func classifyStepOutcome(sr StepResult, input []byte, opts AckedExtractOptions, ackSinks, failSinks map[string]bool) string {
	if opts.OutcomeClassifier != nil {
		k := strings.ToLower(strings.TrimSpace(opts.OutcomeClassifier(sr, input)))
		if validHistoryKind(k) && k != HistoryKindInvoke {
			return k
		}
	}
	if sr.Crash != "" || sr.Timeout != "" {
		return HistoryKindInfo
	}
	if sr.Panic != "" {
		if opts.PanicAsFail {
			return HistoryKindFail
		}
		return HistoryKindInfo
	}
	if sr.Error != "" {
		lowerErr := strings.ToLower(sr.Error)
		for _, pat := range opts.InfoErrorPatterns {
			if pat != "" && strings.Contains(lowerErr, strings.ToLower(pat)) {
				return HistoryKindInfo
			}
		}
		return HistoryKindFail
	}
	// Check outputs for explicit failure/ack sink or JSON status markers.
	hasAck := false
	hasFail := false
	for _, o := range sr.Outputs {
		if failSinks != nil && failSinks[o.Sink] {
			hasFail = true
		}
		if ackSinks != nil && ackSinks[o.Sink] {
			hasAck = true
		}
		if m := decodeJSONMap(o.Data); m != nil {
			if errStr := extractStringField(m, "error", "err"); errStr != "" {
				hasFail = true
			}
			if okVal, exists := m["ok"]; exists {
				if b, isBool := okVal.(bool); isBool {
					if !b {
						hasFail = true
					} else {
						hasAck = true
					}
				}
			}
			if ackVal, exists := m["acked"]; exists {
				if b, isBool := ackVal.(bool); isBool && !b {
					hasFail = true
				}
			}
			if st := strings.ToLower(extractStringField(m, "status", "outcome")); st != "" {
				switch st {
				case "fail", "failed", "error", "rejected", "nack":
					hasFail = true
				case "unknown", "timeout", "ambiguous", "info":
					return HistoryKindInfo
				}
			}
		}
	}
	if hasFail && !hasAck {
		return HistoryKindFail
	}
	return HistoryKindOK
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// --- Shared history operation pairing and canonicalization helpers ---

type pairedOp struct {
	idx      int
	process  string
	op       string
	invoke   *HistoryEvent
	end      *HistoryEvent
	kind     string // ok | fail | info
	startPos int
	endPos   int // math.MaxInt for open/info ops
	args     any
	endArgs  any
	events   []HistoryEvent
}

func pairHistoryEvents(events []HistoryEvent) ([]pairedOp, error) {
	sorted := make([]HistoryEvent, len(events))
	copy(sorted, events)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Position < sorted[j].Position
	})

	var ops []pairedOp
	pending := map[string]int{} // process -> index in ops

	for i := range sorted {
		ev := sorted[i]
		kind := strings.ToLower(strings.TrimSpace(ev.Kind))
		proc := ev.Process
		if proc == "" {
			proc = "0"
		}
		switch kind {
		case HistoryKindInvoke:
			if prevIdx, open := pending[proc]; open {
				// Previous op on this process was never closed; treat as info.
				ops[prevIdx].kind = HistoryKindInfo
				ops[prevIdx].endPos = math.MaxInt
			}
			evCopy := ev
			idx := len(ops)
			ops = append(ops, pairedOp{
				idx:      idx,
				process:  proc,
				op:       strings.ToLower(strings.TrimSpace(ev.Op)),
				invoke:   &evCopy,
				kind:     HistoryKindInfo,
				startPos: ev.Position,
				endPos:   math.MaxInt,
				args:     ev.Args,
				events:   []HistoryEvent{evCopy},
			})
			pending[proc] = idx

		case HistoryKindOK, HistoryKindFail, HistoryKindInfo:
			evCopy := ev
			if openIdx, ok := pending[proc]; ok {
				delete(pending, proc)
				p := &ops[openIdx]
				p.end = &evCopy
				p.kind = kind
				if kind == HistoryKindInfo {
					p.endPos = math.MaxInt
				} else {
					p.endPos = ev.Position
				}
				p.endArgs = ev.Args
				if p.op == "" {
					p.op = strings.ToLower(strings.TrimSpace(ev.Op))
				}
				p.events = append(p.events, evCopy)
			} else {
				// Unpaired completion event treated as instantaneous operation.
				endPos := ev.Position
				if kind == HistoryKindInfo {
					endPos = math.MaxInt
				}
				idx := len(ops)
				ops = append(ops, pairedOp{
					idx:      idx,
					process:  proc,
					op:       strings.ToLower(strings.TrimSpace(ev.Op)),
					end:      &evCopy,
					kind:     kind,
					startPos: ev.Position,
					endPos:   endPos,
					args:     ev.Args,
					endArgs:  ev.Args,
					events:   []HistoryEvent{evCopy},
				})
			}
		default:
			return nil, fmt.Errorf("unknown history event kind %q at position %d", ev.Kind, ev.Position)
		}
	}
	return ops, nil
}

func extractMap(args any) (map[string]any, bool) {
	if args == nil {
		return nil, false
	}
	m, ok := args.(map[string]any)
	return m, ok
}

func extractStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch t := v.(type) {
			case string:
				if t != "" {
					return t
				}
			case fmt.Stringer:
				return t.String()
			case float64:
				if t == float64(int64(t)) {
					return strconv.FormatInt(int64(t), 10)
				}
				return strconv.FormatFloat(t, 'g', -1, 64)
			case int:
				return strconv.Itoa(t)
			case int64:
				return strconv.FormatInt(t, 10)
			case uint64:
				return strconv.FormatUint(t, 10)
			case json.Number:
				return t.String()
			}
		}
	}
	return ""
}

func extractAnyField(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v, true
		}
	}
	return nil, false
}

// canonicalValue turns arbitrary Go/JSON values into a stable string key so
// numeric representations like int(1), int64(1), float64(1), and json.Number("1")
// compare identically.
func canonicalValue(v any) string {
	if v == nil {
		return "null"
	}
	switch t := v.(type) {
	case bool:
		if t {
			return "b:true"
		}
		return "b:false"
	case string:
		return "s:" + t
	case int:
		return "n:" + strconv.FormatInt(int64(t), 10)
	case int8:
		return "n:" + strconv.FormatInt(int64(t), 10)
	case int16:
		return "n:" + strconv.FormatInt(int64(t), 10)
	case int32:
		return "n:" + strconv.FormatInt(int64(t), 10)
	case int64:
		return "n:" + strconv.FormatInt(t, 10)
	case uint:
		return "n:" + strconv.FormatUint(uint64(t), 10)
	case uint8:
		return "n:" + strconv.FormatUint(uint64(t), 10)
	case uint16:
		return "n:" + strconv.FormatUint(uint64(t), 10)
	case uint32:
		return "n:" + strconv.FormatUint(uint64(t), 10)
	case uint64:
		return "n:" + strconv.FormatUint(t, 10)
	case float32:
		return canonicalFloat(float64(t))
	case float64:
		return canonicalFloat(t)
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return "n:" + strconv.FormatInt(i, 10)
		}
		if f, err := t.Float64(); err == nil {
			return canonicalFloat(f)
		}
		return "n:" + t.String()
	case []any:
		var b strings.Builder
		b.WriteByte('[')
		for i, elem := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(canonicalValue(elem))
		}
		b.WriteByte(']')
		return b.String()
	case []string:
		var b strings.Builder
		b.WriteByte('[')
		for i, elem := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("s:")
			b.WriteString(elem)
		}
		b.WriteByte(']')
		return b.String()
	case []int:
		var b strings.Builder
		b.WriteByte('[')
		for i, elem := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString("n:")
			b.WriteString(strconv.Itoa(elem))
		}
		b.WriteByte(']')
		return b.String()
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(k))
			b.WriteByte(':')
			b.WriteString(canonicalValue(t[k]))
		}
		b.WriteByte('}')
		return b.String()
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%T:%v", v, v)
		}
		return "j:" + string(b)
	}
}

func canonicalFloat(f float64) string {
	if !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) && f >= -9.007199254740991e15 && f <= 9.007199254740991e15 {
		return "n:" + strconv.FormatInt(int64(f), 10)
	}
	return "n:" + strconv.FormatFloat(f, 'g', -1, 64)
}

func formatDisplayValue(v any) string {
	if v == nil {
		return "nil"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func splitHistories(events []HistoryEvent) ([]string, map[string][]HistoryEvent) {
	groups := map[string][]HistoryEvent{}
	var order []string
	for _, ev := range events {
		name := ev.History
		if name == "" {
			name = "default"
		}
		if _, ok := groups[name]; !ok {
			order = append(order, name)
		}
		groups[name] = append(groups[name], ev)
	}
	return order, groups
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
