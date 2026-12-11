package invariants

import (
	"bytes"
	"math"
	"strconv"
	"strings"
)

// Pattern matching for sometimes and eventually (matching replay/invariants_expr.go).

func matchSometimesStep(r Rule, s StepSnapshot) bool {
	if r.Match != "" {
		return matchRulePatternStep(r, r.Match, s)
	}
	if r.Expr != "" {
		return matchRulePatternStep(r, r.Expr, s)
	}
	if r.Field != "" {
		for _, o := range s.Outputs {
			if ruleMatchesSink(r, o.Sink) && matchFieldAndValue(o.Data, r.Field, r.Value) {
				return true
			}
		}
		return len(r.TargetSinks()) == 0 && s.Input != nil && matchFieldAndValue(s.Input.Data, r.Field, r.Value)
	}
	if r.Target != "" {
		return matchRulePatternStep(r, r.Target, s)
	}
	if len(r.TargetSinks()) > 0 {
		for _, o := range s.Outputs {
			if ruleMatchesSink(r, o.Sink) {
				return true
			}
		}
	}
	return false
}

func matchFieldAndValue(data []byte, field, expected string) bool {
	for _, v := range extractJSONValues(data, field) {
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

func matchRulePatternStep(r Rule, pattern string, s StepSnapshot) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	hasInputPrefix := strings.HasPrefix(pattern, "input:")
	hasOutputPrefix := strings.HasPrefix(pattern, "output:")

	if !hasInputPrefix {
		for _, o := range s.Outputs {
			if ruleMatchesSink(r, o.Sink) && matchExpr(pattern, o.Sink, o.Data, false) {
				return true
			}
		}
	}
	if !hasOutputPrefix && s.Input != nil {
		if matchExpr(pattern, s.Input.Source, s.Input.Data, true) {
			return true
		}
	}
	return false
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
		return SinkMatches(sink, strings.TrimPrefix(expr, "sink:"))
	}

	if lhs, op, rhs, ok := splitComparisonExpr(expr); ok {
		for _, v := range extractJSONValues(data, lhs) {
			if evalComparison(v, op, rhs) {
				return true
			}
		}
		return false
	}

	if strings.HasPrefix(expr, "$.") || strings.HasPrefix(expr, "$[") {
		return hasTruthyJSONValue(data, expr)
	}

	if !isInput && !strings.ContainsAny(expr, " \t=<>!$") && SinkMatches(sink, expr) {
		return true
	}
	if !strings.ContainsAny(expr, " \t=<>!") && hasTruthyJSONValue(data, expr) {
		return true
	}
	return bytes.Contains(data, []byte(expr))
}

func hasTruthyJSONValue(data []byte, expr string) bool {
	for _, v := range extractJSONValues(data, expr) {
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

// scanUnquoted invokes fn at each unquoted byte index in s.
// If fn returns stop=true scanning terminates; otherwise index advances by max(1, advance).
func scanUnquoted(s string, fn func(i int) (advance int, stop bool)) {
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
	scanUnquoted(s, func(i int) (int, bool) {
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
	scanUnquoted(s, func(i int) (int, bool) {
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
	rhs := unquoteYAML(rawRHS)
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
