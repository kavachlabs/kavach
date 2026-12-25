package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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
	m, ok := decodeJSONObjectUseNumber(data)
	if !ok {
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

// --- Repeat execution, intermittent failures & effect-order volatility (Section 4.2) ---

// RepeatSummary counts the outcomes of the runs of a repeated replay
// (Options.Repeat > 1).
type RepeatSummary struct {
	Runs   int `json:"runs"`
	Failed int `json:"failed"`
	// Verdicts counts the runs by verdict, e.g. {"ok": 5, "still_failing@1": 7}.
	Verdicts map[string]int `json:"verdicts"`
}

// Intermittent reports whether some runs failed and others passed.
func (s *RepeatSummary) Intermittent() bool {
	return s != nil && s.Failed > 0 && s.Failed < s.Runs
}

// String formats the summary, e.g. "failed 7 of 12 runs (5 ok, 7 still_failing@1)".
func (s *RepeatSummary) String() string {
	verdicts := make([]string, 0, len(s.Verdicts))
	for v := range s.Verdicts {
		verdicts = append(verdicts, v)
	}
	sort.Strings(verdicts)
	for i, v := range verdicts {
		verdicts[i] = fmt.Sprintf("%d %s", s.Verdicts[v], v)
	}
	return fmt.Sprintf("failed %d of %d runs (%s)", s.Failed, s.Runs, strings.Join(verdicts, ", "))
}

// runWithRepeat runs runOnce repeat times and returns the first failing run, or
// the first run when all pass, with the outcomes of all runs in Result.Repeat.
func runWithRepeat(repeat int, runOnce func(iter int) (*Result, error)) (*Result, error) {
	first, err := runOnce(0)
	if err != nil || repeat <= 1 {
		return first, err
	}
	sum := &RepeatSummary{Runs: repeat, Verdicts: map[string]int{}}
	byVerdict := map[string]*Result{}
	chosen, volatile := first, false
	for i := 0; i < repeat; i++ {
		res := first
		if i > 0 {
			if res, err = runOnce(i); err != nil {
				return nil, err
			}
		}
		verdict := res.String()
		sum.Verdicts[verdict]++
		if !res.Passed() {
			sum.Failed++
			if chosen.Passed() {
				chosen = res
			}
		}
		// A failing run stops early, so only runs with the same verdict have
		// comparable effect orders.
		base, seen := byVerdict[verdict]
		if !seen {
			byVerdict[verdict] = res
			continue
		}
		markVolatileEffectOrder(base, res)
		volatile = volatile || base.EffectOrderVolatile
	}
	chosen.Repeat = sum
	chosen.EffectOrderVolatile = volatile
	chosen.Probes = first.Probes // only the first run executes probes
	return chosen, nil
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
