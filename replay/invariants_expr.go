package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// --- JSONPath parsing, extraction, mutation & deletion ---

type jpStep struct {
	key      string
	isIndex  bool
	wildcard bool
	index    int
}

func parseJSONPath(path string) []jpStep {
	p := strings.TrimSpace(path)
	p = strings.TrimPrefix(p, "$")
	p = strings.TrimPrefix(p, ".")
	if p == "" {
		return nil
	}
	var steps []jpStep
	for i := 0; i < len(p); {
		if p[i] == '.' {
			i++
			continue
		}
		if p[i] == '[' {
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				break
			}
			inner := strings.TrimSpace(p[i+1 : i+end])
			if inner == "*" {
				steps = append(steps, jpStep{isIndex: true, wildcard: true})
			} else if idx, err := strconv.Atoi(inner); err == nil {
				steps = append(steps, jpStep{isIndex: true, index: idx})
			} else {
				steps = append(steps, jpStep{key: strings.Trim(inner, `"'`)})
			}
			i += end + 1
			continue
		}
		j := i
		for j < len(p) && p[j] != '.' && p[j] != '[' {
			j++
		}
		if j > i {
			steps = append(steps, jpStep{key: p[i:j]})
		}
		i = j
	}
	return steps
}

// extractJSONPathValues extracts all values matching path from a JSON payload.
// Supports $.a.b, a.b, $.arr[0].x, and $.arr[*].x.
func extractJSONPathValues(data []byte, path string) []any {
	steps := parseJSONPath(path)
	if len(steps) == 0 || len(data) == 0 {
		return nil
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	cur := []any{root}
	for _, st := range steps {
		var next []any
		for _, node := range cur {
			if st.isIndex {
				arr, ok := node.([]any)
				if !ok {
					continue
				}
				if st.wildcard {
					next = append(next, arr...)
				} else if st.index >= 0 && st.index < len(arr) {
					next = append(next, arr[st.index])
				}
			} else if m, ok := node.(map[string]any); ok {
				if v, exists := m[st.key]; exists {
					next = append(next, v)
				}
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
	}
	return cur
}

func formatJSONKey(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

func toFloat64(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case json.Number:
		var err error
		if f, err = x.Float64(); err != nil {
			return 0, false
		}
	case float64:
		f = x
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case string:
		var err error
		if f, err = strconv.ParseFloat(strings.TrimSpace(x), 64); err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func canonicalJSONValue(v any) (canonical string, display string) {
	switch x := v.(type) {
	case nil:
		return "null", "null"
	case string:
		return "s:" + x, strconv.Quote(x)
	case json.Number:
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return "n:" + strconv.FormatFloat(f, 'g', -1, 64), x.String()
		}
		return "n:" + x.String(), x.String()
	case bool:
		b := strconv.FormatBool(x)
		return "b:" + b, b
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			s := fmt.Sprint(x)
			return "o:" + s, s
		}
		return "j:" + string(raw), string(raw)
	}
}

func valueMatchesExpected(raw any, display, expected string) bool {
	if s, ok := raw.(string); ok && s == expected {
		return true
	}
	return display == expected || formatJSONKey(raw) == expected
}

func transformJSONPathInBytes(data []byte, path string, transform func(any, []jpStep) (any, bool)) ([]byte, bool) {
	steps := parseJSONPath(path)
	if len(steps) == 0 || len(data) == 0 {
		return nil, false
	}
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, false
	}
	next, changed := transform(root, steps)
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(next)
	if err != nil {
		return nil, false
	}
	return out, true
}

func mutateJSONPathInBytes(data []byte, path string, fn func(any) (any, bool)) ([]byte, bool) {
	return transformJSONPathInBytes(data, path, func(root any, steps []jpStep) (any, bool) {
		return walkTransformJSONNode(root, steps, false, false, fn)
	})
}

func deleteJSONPathInBytes(data []byte, path string) []byte {
	if out, ok := transformJSONPathInBytes(data, path, deleteJSONNode); ok {
		return out
	}
	return clone(data)
}

func deleteJSONNode(node any, steps []jpStep) (any, bool) {
	return walkTransformJSONNode(node, steps, true, true, nil)
}

// walkTransformJSONNode descends along steps and either mutates the leaf value
// via fn (deleteLeaf=false) or deletes the final object key (deleteLeaf=true).
// When wildcardAll is true, [*] visits every element; otherwise it stops at the first change.
func walkTransformJSONNode(node any, steps []jpStep, deleteLeaf, wildcardAll bool, fn func(any) (any, bool)) (any, bool) {
	if len(steps) == 0 {
		if deleteLeaf || fn == nil {
			return node, false
		}
		return fn(node)
	}
	st, rest := steps[0], steps[1:]
	if deleteLeaf && len(rest) == 0 && !st.isIndex {
		m, ok := node.(map[string]any)
		if !ok {
			return node, false
		}
		if _, exists := m[st.key]; exists {
			delete(m, st.key)
			return m, true
		}
		return node, false
	}
	if st.isIndex {
		arr, ok := node.([]any)
		if !ok {
			return node, false
		}
		if st.wildcard {
			changed := false
			for i := range arr {
				if next, ok := walkTransformJSONNode(arr[i], rest, deleteLeaf, wildcardAll, fn); ok {
					arr[i] = next
					changed = true
					if !wildcardAll {
						return arr, true
					}
				}
			}
			return arr, changed
		}
		if st.index >= 0 && st.index < len(arr) {
			if next, ok := walkTransformJSONNode(arr[st.index], rest, deleteLeaf, wildcardAll, fn); ok {
				arr[st.index] = next
				return arr, true
			}
		}
		return arr, false
	}
	m, ok := node.(map[string]any)
	if !ok {
		return node, false
	}
	child, exists := m[st.key]
	if !exists {
		return node, false
	}
	next, changed := walkTransformJSONNode(child, rest, deleteLeaf, wildcardAll, fn)
	if !changed {
		return node, false
	}
	m[st.key] = next
	return m, true
}

// --- Pattern matching for sometimes and eventually ---

func matchSometimesStep(r kconfig.InvariantRule, sr StepResult, in *kavach.Input) bool {
	if r.Match != "" {
		return matchRulePatternStep(r, r.Match, sr, in)
	}
	if r.Expr != "" {
		return matchRulePatternStep(r, r.Expr, sr, in)
	}
	if r.Field != "" {
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) && matchFieldAndValue(o.Data, r.Field, r.Value) {
				return true
			}
		}
		return len(r.TargetSinks()) == 0 && in != nil && matchFieldAndValue(in.Data, r.Field, r.Value)
	}
	if r.Target != "" {
		return matchRulePatternStep(r, r.Target, sr, in)
	}
	if len(r.TargetSinks()) > 0 {
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) {
				return true
			}
		}
	}
	return false
}

func matchSometimesOutput(r kconfig.InvariantRule, o kavach.Output) bool {
	if !ruleMatchesSink(r, o.Sink) {
		return false
	}
	switch {
	case r.Match != "":
		return matchExpr(r.Match, o.Sink, o.Data, false)
	case r.Expr != "":
		return matchExpr(r.Expr, o.Sink, o.Data, false)
	case r.Field != "":
		return matchFieldAndValue(o.Data, r.Field, r.Value)
	case r.Target != "":
		return matchExpr(r.Target, o.Sink, o.Data, false)
	default:
		return len(r.TargetSinks()) > 0
	}
}

func matchFieldAndValue(data []byte, field, expected string) bool {
	for _, v := range extractJSONPathValues(data, field) {
		if expected == "" {
			if v != nil {
				return true
			}
			continue
		}
		_, disp := canonicalJSONValue(v)
		if valueMatchesExpected(v, disp, expected) {
			return true
		}
	}
	return false
}

func matchRulePatternStep(r kconfig.InvariantRule, pattern string, sr StepResult, in *kavach.Input) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	hasInputPrefix := strings.HasPrefix(pattern, "input:")
	hasOutputPrefix := strings.HasPrefix(pattern, "output:")

	if !hasInputPrefix {
		for _, o := range sr.Outputs {
			if ruleMatchesSink(r, o.Sink) && matchExpr(pattern, o.Sink, o.Data, false) {
				return true
			}
		}
	}
	if !hasOutputPrefix && in != nil {
		if matchExpr(pattern, in.Source, in.Data, true) {
			return true
		}
	}
	return false
}

func matchRulePatternOutput(r kconfig.InvariantRule, pattern string, o kavach.Output) bool {
	return ruleMatchesSink(r, o.Sink) && matchExpr(pattern, o.Sink, o.Data, false)
}

func matchExpr(expr, sink string, data []byte, isInput bool) bool {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return false
	}
	if strings.HasPrefix(expr, "input:") {
		if !isInput {
			return false
		}
		expr = strings.TrimSpace(strings.TrimPrefix(expr, "input:"))
	} else if strings.HasPrefix(expr, "output:") {
		if isInput {
			return false
		}
		expr = strings.TrimSpace(strings.TrimPrefix(expr, "output:"))
	}

	if clauses := splitLogicalExpr(expr, "||"); len(clauses) > 1 {
		for _, cl := range clauses {
			if matchExpr(cl, sink, data, isInput) {
				return true
			}
		}
		return false
	}
	if clauses := splitLogicalExpr(expr, "&&"); len(clauses) > 1 {
		for _, cl := range clauses {
			if !matchExpr(cl, sink, data, isInput) {
				return false
			}
		}
		return true
	}

	if !isInput && strings.HasPrefix(expr, "sink:") && !strings.ContainsAny(expr, " \t=<>!") {
		return sinkMatchesTarget(sink, strings.TrimPrefix(expr, "sink:"))
	}

	if lhs, op, rhs, ok := splitComparisonExpr(expr); ok {
		for _, v := range extractJSONPathValues(data, lhs) {
			if evalComparison(v, op, rhs) {
				return true
			}
		}
		return false
	}

	if strings.HasPrefix(expr, "$.") || strings.HasPrefix(expr, "$[") {
		return hasTruthyJSONPathValue(data, expr)
	}

	if !isInput && !strings.ContainsAny(expr, " \t=<>!$") && sinkMatchesTarget(sink, expr) {
		return true
	}
	if !strings.ContainsAny(expr, " \t=<>!") && hasTruthyJSONPathValue(data, expr) {
		return true
	}
	return bytes.Contains(data, []byte(expr))
}

func hasTruthyJSONPathValue(data []byte, expr string) bool {
	for _, v := range extractJSONPathValues(data, expr) {
		if v == nil {
			continue
		}
		if b, ok := v.(bool); ok {
			if b {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func scanUnquotedExpr(s string, fn func(i int) (advance int, stop bool)) {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '"' {
			inDouble = true
			continue
		}
		if c == '\'' {
			inSingle = true
			continue
		}
		adv, stop := fn(i)
		if stop {
			return
		}
		if adv > 1 {
			i += adv - 1
		}
	}
}

func splitLogicalExpr(s, sep string) []string {
	var parts []string
	start := 0
	scanUnquotedExpr(s, func(i int) (int, bool) {
		if strings.HasPrefix(s[i:], sep) {
			parts = append(parts, strings.TrimSpace(s[start:i]))
			start = i + len(sep)
			return len(sep), false
		}
		return 1, false
	})
	if len(parts) == 0 {
		return nil
	}
	parts = append(parts, strings.TrimSpace(s[start:]))
	return parts
}

func splitComparisonExpr(s string) (lhs, op, rhs string, ok bool) {
	ops := []string{"==", "!=", ">=", "<=", ">", "<"}
	scanUnquotedExpr(s, func(i int) (int, bool) {
		for _, candidateOp := range ops {
			if strings.HasPrefix(s[i:], candidateOp) {
				l := strings.TrimSpace(s[:i])
				r := strings.TrimSpace(s[i+len(candidateOp):])
				if l != "" && r != "" {
					lhs, op, rhs, ok = l, candidateOp, r, true
					return 0, true
				}
			}
		}
		return 1, false
	})
	return lhs, op, rhs, ok
}

func evalComparison(val any, op, rawRHS string) bool {
	rhs := unquoteExprLiteral(rawRHS)
	if op == "==" || op == "!=" {
		var eq bool
		switch v := val.(type) {
		case nil:
			eq = strings.EqualFold(rhs, "null")
		case bool:
			eq = strings.EqualFold(rhs, strconv.FormatBool(v))
		default:
			if lf, lok := toFloat64(val); lok {
				if rf, rok := strconv.ParseFloat(rhs, 64); rok == nil {
					eq = math.Abs(lf-rf) <= 1e-9
					break
				}
			}
			eq = formatJSONKey(val) == rhs
		}
		if op == "==" {
			return eq
		}
		return !eq
	}
	lf, lok := toFloat64(val)
	rf, rok := strconv.ParseFloat(rhs, 64)
	if !lok || rok != nil {
		return false
	}
	switch op {
	case ">":
		return lf > rf
	case ">=":
		return lf >= rf
	case "<":
		return lf < rf
	case "<=":
		return lf <= rf
	default:
		return false
	}
}

func unquoteExprLiteral(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
		return s[1 : len(s)-1]
	}
	return s
}
