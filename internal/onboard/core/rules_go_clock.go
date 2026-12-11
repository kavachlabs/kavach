package core

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

var goAuditTimeFields = map[string]bool{
	"createdat": true, "updatedat": true, "deletedat": true,
	"loggedat": true, "recordedat": true, "timestamp": true,
	"insertedat": true, "modifiedat": true, "occurredat": true,
}

type goFuncClockContext struct {
	localNowVars map[string]bool
	comparedVars map[string]bool
}

func checkGoTimePkgCall(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, method string, parents []ast.Node, imports map[string]string, clockCtx *goFuncClockContext, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line

	switch method {
	case "Since", "Until":
		if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
			return
		}
		inCompare := hasComparisonAncestor(parents)
		inControlFlow := hasControlFlowAncestor(parents)
		if isGoPayloadTimestampExpr(call.Args, clockCtx) && (inCompare || inControlFlow || isAssignedVarComparedInFunc(parents, clockCtx)) {
			suggested := "Use injected env.Now() / kavach/clock so aged capsules do not rot into expiry, or replay with --rebase-timestamps"
			if method == "Since" {
				suggested = "Use injected env.Now() / kavach/clock (clk.Since(...)) so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps"
			}
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				fmt.Sprintf("[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.%s(...)", method),
				scanutil.LineAt(lines, line), suggested)
			return
		}
		if method == "Since" && isGoLocalStartArg(call.Args, clockCtx) {
			if (!inCompare && !hasClockContextInParents(parents)) || isTelemetryOnlyControlFlow(parents, imports) {
				return
			}
		}
		argSel := len(call.Args) > 0 && isSelectorOrCall(call.Args[0])
		hasLeaseCtx := hasClockContextInParents(parents)
		if method == "Since" && !inCompare && !argSel && !hasLeaseCtx {
			return
		}
		conf := ConfidenceHigh
		if !inCompare && !argSel && !hasLeaseCtx {
			conf = ConfidenceMedium
		}
		col.add(RuleKindClock, relPath, line, conf,
			fmt.Sprintf("Elapsed/deadline check via time.%s(...)", method),
			scanutil.LineAt(lines, line),
			"Use env.Now() / deterministic lease timestamps and test under backward NTP clock skew")
	case "Now":
		if len(parents) > 0 {
			if sel, ok := parents[len(parents)-1].(*ast.SelectorExpr); ok && sel.X == call {
				return
			}
		}
		if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) || isSimpleAuditFieldAssign(call, parents) {
			return
		}
		if immediateBinaryParent(parents) != nil {
			col.add(RuleKindClock, relPath, line, ConfidenceHigh,
				"Wall-clock time.Now() used in arithmetic or comparison",
				scanutil.LineAt(lines, line),
				"Replace direct time.Now() with injected env.Now() and test under clock skew")
			return
		}
		if hasLeaseOrDeadlineAssign(parents) {
			col.add(RuleKindClock, relPath, line, ConfidenceHigh,
				"Wall-clock time.Now() used for lease, TTL, or deadline",
				scanutil.LineAt(lines, line),
				"Inject clock via env.Now() and test lease/TTL expiry under backward NTP jumps")
		}
	}
}

func checkGoTimeMethodHazard(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, parents []ast.Node, imports map[string]string, clockCtx *goFuncClockContext, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line
	method := sel.Sel.Name
	isReceiverNow := isGoTimeNowCall(sel.X, imports)
	isArgNow := len(call.Args) > 0 && isGoTimeNowCall(call.Args[0], imports)

	if (!isReceiverNow && !isArgNow) || isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
		return
	}

	switch method {
	case "Unix", "UnixMilli", "UnixMicro", "UnixNano":
		if isReceiverNow {
			conf := ConfidenceHigh
			if immediateBinaryParent(parents) == nil && !hasClockContextInParents(parents) {
				conf = ConfidenceMedium
			}
			col.add(RuleKindClock, relPath, line, conf,
				fmt.Sprintf("Wall-clock epoch call time.Now().%s()", method),
				scanutil.LineAt(lines, line),
				"Replace time.Now() epoch math with env.Now() and verify behavior under backward NTP skew")
		}
	case "Sub":
		if isReceiverNow && isGoPayloadTimestampExpr(call.Args, clockCtx) && (hasComparisonAncestor(parents) || hasControlFlowAncestor(parents)) {
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.Now().Sub(...)",
				scanutil.LineAt(lines, line),
				"Use injected env.Now() / kavach/clock so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps")
			return
		}
		col.add(RuleKindClock, relPath, line, ConfidenceHigh,
			"Wall-clock duration calculation via Sub(time.Now()) / time.Now().Sub(...)",
			scanutil.LineAt(lines, line),
			"Guard against negative/skewed durations when subtracting wall-clock timestamps across NTP jumps")
	case "Before", "After", "Equal", "Compare":
		payloadCompared := (isReceiverNow && isGoPayloadTimestampExpr(call.Args, clockCtx)) ||
			(isArgNow && isGoPayloadTimestampExpr([]ast.Expr{sel.X}, clockCtx))
		if payloadCompared && hasControlFlowAncestor(parents) {
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				fmt.Sprintf("[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via .%s(...)", method),
				scanutil.LineAt(lines, line),
				"Use injected env.Now() / kavach/clock so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps")
			return
		}
		col.add(RuleKindClock, relPath, line, ConfidenceHigh,
			fmt.Sprintf("Wall-clock ordering comparison via .%s(...)", method),
			scanutil.LineAt(lines, line),
			"Use injected env.Now() for deadline/ordering checks and test backward/boundary clock jumps")
	case "Add", "AddDate":
		if isReceiverNow && (hasAncestor[*ast.BinaryExpr](parents) || hasLeaseOrDeadlineAssign(parents) || hasClockContextInParents(parents) || isChainedComparisonReceiver(call, parents)) {
			col.add(RuleKindClock, relPath, line, ConfidenceHigh,
				fmt.Sprintf("Wall-clock deadline/TTL calculation via time.Now().%s(...)", method),
				scanutil.LineAt(lines, line),
				"Compute deadlines from env.Now() and test TTL/lease behavior under NTP skew")
		}
	case "Truncate", "Round", "Format", "Year", "Month", "Day", "Hour":
		if isReceiverNow && !isSimpleAuditFieldAssign(call, parents) {
			col.add(RuleKindClock, relPath, line, ConfidenceMedium,
				fmt.Sprintf("Calendar/wall-clock boundary dependency time.Now().%s()", method),
				scanutil.LineAt(lines, line),
				"Test handler across hour/day/month/year boundaries using deterministic env.Now()")
		}
	}
}

func isChainedComparisonReceiver(call *ast.CallExpr, parents []ast.Node) bool {
	if len(parents) == 0 {
		return false
	}
	sel, ok := parents[len(parents)-1].(*ast.SelectorExpr)
	if !ok || sel.X != call {
		return false
	}
	switch sel.Sel.Name {
	case "Before", "After", "Equal", "Compare", "Sub", "Unix", "UnixMilli", "UnixMicro", "UnixNano":
		return true
	}
	return false
}

func isGoTimeNowCall(e ast.Expr, imports map[string]string) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Now" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && imports[id.Name] == "time"
}

func isInsideGoLogger(parents []ast.Node, imports map[string]string) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		call, ok := parents[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		fn, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		recv := strings.ToLower(exprText(fn.X))
		m := strings.ToLower(fn.Sel.Name)
		if recv == "log" || recv == "slog" || recv == "zap" || recv == "zerolog" ||
			recv == "logrus" || recv == "klog" || strings.Contains(recv, "logger") ||
			(recv == "fmt" && strings.HasPrefix(m, "print")) {
			return true
		}
		if imports != nil {
			if id, ok := fn.X.(*ast.Ident); ok {
				p := imports[id.Name]
				if p == "log" || p == "log/slog" || scanutil.ContainsAny(p, "zap", "zerolog", "logrus") {
					return true
				}
			}
		}
	}
	return false
}

func isSimpleAuditFieldAssign(target ast.Node, parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		switch p := parents[i].(type) {
		case *ast.KeyValueExpr:
			if id, ok := p.Key.(*ast.Ident); ok && goAuditTimeFields[strings.ToLower(id.Name)] && p.Value == target {
				return true
			}
		case *ast.AssignStmt:
			for _, lhs := range p.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && goAuditTimeFields[strings.ToLower(sel.Sel.Name)] {
					return true
				}
			}
		}
	}
	return false
}

func hasLeaseOrDeadlineAssign(parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		switch p := parents[i].(type) {
		case *ast.KeyValueExpr:
			if reClockContextName.MatchString(exprText(p.Key)) {
				return true
			}
		case *ast.AssignStmt:
			for _, lhs := range p.Lhs {
				if reClockContextName.MatchString(exprText(lhs)) {
					return true
				}
			}
		case *ast.ValueSpec:
			for _, n := range p.Names {
				if reClockContextName.MatchString(n.Name) {
					return true
				}
			}
		}
	}
	return false
}

func hasClockContextInParents(parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		switch p := parents[i].(type) {
		case *ast.AssignStmt:
			for _, lhs := range p.Lhs {
				if reClockContextName.MatchString(exprText(lhs)) {
					return true
				}
			}
		case *ast.KeyValueExpr:
			if reClockContextName.MatchString(exprText(p.Key)) {
				return true
			}
		case *ast.IfStmt:
			if reClockContextName.MatchString(exprText(p.Cond)) {
				return true
			}
		case *ast.CallExpr:
			if reClockContextName.MatchString(exprText(p.Fun)) {
				return true
			}
		}
	}
	return false
}

func immediateBinaryParent(parents []ast.Node) *ast.BinaryExpr {
	for i := len(parents) - 1; i >= 0; i-- {
		if bin, ok := parents[i].(*ast.BinaryExpr); ok {
			return bin
		}
		if _, ok := parents[i].(*ast.ParenExpr); !ok {
			break
		}
	}
	return nil
}

func isSelectorOrCall(e ast.Expr) bool {
	switch e.(type) {
	case *ast.SelectorExpr, *ast.CallExpr:
		return true
	}
	return false
}

func collectGoFuncClockContext(body *ast.BlockStmt, imports map[string]string) *goFuncClockContext {
	ctx := &goFuncClockContext{
		localNowVars: map[string]bool{},
		comparedVars: map[string]bool{},
	}
	if body == nil {
		return ctx
	}
	walkGoNodeWithParents(body, nil, func(n ast.Node, parents []ast.Node) {
		switch node := n.(type) {
		case *ast.AssignStmt:
			if len(node.Lhs) == len(node.Rhs) {
				for i, rhs := range node.Rhs {
					if isGoTimeNowCall(rhs, imports) {
						if id, ok := node.Lhs[i].(*ast.Ident); ok {
							ctx.localNowVars[id.Name] = true
						}
					}
				}
			}
		case *ast.ValueSpec:
			if len(node.Names) == len(node.Values) {
				for i, val := range node.Values {
					if isGoTimeNowCall(val, imports) {
						ctx.localNowVars[node.Names[i].Name] = true
					}
				}
			}
		case *ast.BinaryExpr:
			if isGoComparisonOp(node.Op) && hasControlFlowAncestor(parents) {
				for _, side := range []ast.Expr{node.X, node.Y} {
					ast.Inspect(side, func(sub ast.Node) bool {
						if id, ok := sub.(*ast.Ident); ok {
							ctx.comparedVars[id.Name] = true
						}
						return true
					})
				}
			}
		}
	})
	return ctx
}

func isGoComparisonOp(op token.Token) bool {
	switch op {
	case token.LSS, token.LEQ, token.GTR, token.GEQ, token.EQL, token.NEQ:
		return true
	}
	return false
}

func hasComparisonAncestor(parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		if bin, ok := parents[i].(*ast.BinaryExpr); ok && isGoComparisonOp(bin.Op) {
			return true
		}
	}
	return false
}

func hasControlFlowAncestor(parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		switch parents[i].(type) {
		case *ast.IfStmt, *ast.SwitchStmt, *ast.CaseClause, *ast.ForStmt, *ast.ReturnStmt:
			return true
		}
	}
	return false
}

func isGoLocalStartArg(args []ast.Expr, clockCtx *goFuncClockContext) bool {
	if len(args) == 0 {
		return false
	}
	id, ok := unwrapGoExpr(args[0]).(*ast.Ident)
	if !ok {
		return false
	}
	return (clockCtx != nil && clockCtx.localNowVars[id.Name]) || reStopwatchIdent.MatchString(id.Name)
}

func isGoPayloadTimestampExpr(args []ast.Expr, clockCtx *goFuncClockContext) bool {
	if len(args) == 0 {
		return false
	}
	switch x := unwrapGoExpr(args[0]).(type) {
	case *ast.SelectorExpr:
		recv := strings.ToLower(exprText(x.X))
		if scanutil.ContainsAny(recv, "timer", "stopwatch", "bench", "metric") && reStopwatchIdent.MatchString(x.Sel.Name) {
			return false
		}
		return true
	case *ast.CallExpr:
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Now" {
			return false
		}
		return true
	case *ast.IndexExpr:
		return true
	case *ast.Ident:
		if (clockCtx != nil && clockCtx.localNowVars[x.Name]) || reStopwatchIdent.MatchString(x.Name) {
			return false
		}
		return rePayloadTimestampIdent.MatchString(x.Name)
	}
	return false
}

func isAssignedVarComparedInFunc(parents []ast.Node, clockCtx *goFuncClockContext) bool {
	if clockCtx == nil || len(clockCtx.comparedVars) == 0 {
		return false
	}
	for i := len(parents) - 1; i >= 0; i-- {
		switch p := parents[i].(type) {
		case *ast.AssignStmt:
			for _, lhs := range p.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && clockCtx.comparedVars[id.Name] {
					return true
				}
			}
			return false
		case *ast.ValueSpec:
			for _, n := range p.Names {
				if clockCtx.comparedVars[n.Name] {
					return true
				}
			}
			return false
		}
	}
	return false
}

func isInsideGoTelemetry(parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		call, ok := parents[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		recv := strings.ToLower(exprText(sel.X))
		m := strings.ToLower(sel.Sel.Name)
		if scanutil.ContainsAny(recv, "metric", "prom", "hist", "gauge", "counter", "stats", "otel", "span", "tracer", "telemetry") ||
			m == "observe" || m == "recordduration" || m == "setattribute" {
			return true
		}
	}
	return false
}

func isTelemetryOnlyControlFlow(parents []ast.Node, imports map[string]string) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		ifStmt, ok := parents[i].(*ast.IfStmt)
		if !ok || ifStmt.Body == nil || len(ifStmt.Body.List) == 0 || ifStmt.Else != nil {
			continue
		}
		allTelemetry := true
		for _, st := range ifStmt.Body.List {
			es, ok := st.(*ast.ExprStmt)
			if !ok {
				allTelemetry = false
				break
			}
			call, ok := es.X.(*ast.CallExpr)
			if !ok || (!isInsideGoLogger([]ast.Node{call}, imports) && !isInsideGoTelemetry([]ast.Node{call})) {
				allTelemetry = false
				break
			}
		}
		if allTelemetry {
			return true
		}
	}
	return false
}

func unwrapGoExpr(e ast.Expr) ast.Expr {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		default:
			return e
		}
	}
}
