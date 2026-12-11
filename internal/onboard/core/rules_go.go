package core

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

var (
	goWriteRouteMethods = map[string]string{
		"POST": "POST", "Post": "POST",
		"PUT": "PUT", "Put": "PUT",
		"PATCH": "PATCH", "Patch": "PATCH",
		"DELETE": "DELETE", "Delete": "DELETE",
	}
	goHTTPWritePattern = regexp.MustCompile(`^\s*(POST|PUT|PATCH|DELETE)\s+(\S+)`)
)

func isTestOnlyStructName(name string) bool {
	lower := strings.ToLower(name)
	return scanutil.ContainsAny(lower, "testsignal", "testonly") ||
		scanutil.HasAnySuffix(lower, "testconfig", "testopts")
}

func isNonStateGoFieldName(name string) bool {
	return scanutil.HasAnySuffix(name, "Mu", "Mutex", "Lock", "RWMutex", "Once", "WaitGroup", "Wg", "Cond")
}

func isNonStateGoType(expr ast.Expr) bool {
	for {
		switch x := expr.(type) {
		case *ast.StarExpr:
			expr = x.X
		case *ast.ArrayType:
			expr = x.Elt
		case *ast.ChanType, *ast.FuncType, *ast.MapType:
			return true
		default:
			typeStr := strings.ToLower(strings.TrimSpace(scanutil.ExprTypeString(expr)))
			if typeStr == "" {
				return false
			}
			switch typeStr {
			case "bool", "error", "any", "interface{}",
				"context.context", "context.cancelfunc", "context.cancelcausefunc",
				"time.time", "time.duration":
				return true
			}
			return scanutil.HasAnyPrefix(typeStr,
				"sync.", "atomic.", "testsignal.", "testutil.", "testing.",
				"chan ", "<-chan ", "chan<- ", "func(",
			)
		}
	}
}

func isConflictStatusText(txt string) bool {
	return txt == "409" || txt == "422" ||
		strings.HasSuffix(txt, ".StatusConflict") ||
		strings.HasSuffix(txt, ".StatusUnprocessableEntity")
}

func scanGoRules(col *ruleCollector, transport *transportTracker, fullPath, relPath, src string) string {
	isTest := strings.HasSuffix(relPath, "_test.go")
	if isTest && !col.wants(RuleKindTests) {
		return ""
	}
	parseMode := parser.Mode(0)
	if !isTest && col.wants(RuleKindDocs) {
		parseMode = parser.ParseComments
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, fullPath, src, parseMode)
	if err != nil {
		return fmt.Sprintf("skipped unparseable Go file %s: %v", relPath, err)
	}
	lines := scanutil.SplitLines(src)

	if isTest {
		scanGoTestFile(col, fset, file, relPath, lines)
		return ""
	}

	imports, _ := scanutil.ParseGoImports(file)

	if col.wants(RuleKindDocs) {
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				text := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.Text, "//"), "/*"))
				text = strings.TrimSuffix(text, "*/")
				for _, seg := range strings.Split(text, "\n") {
					seg = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(seg), "*"))
					if m := rePromisePhrase.FindString(seg); m != "" {
						col.add(RuleKindDocs, relPath, fset.Position(c.Pos()).Line, ConfidenceMedium,
							fmt.Sprintf("Documented promise (%s): %s", strings.ToLower(m), cleanQuote(seg)),
							seg, "Encode documented promise as an executable Kavach invariant")
					}
				}
			}
		}
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			scanGoGenDecl(col, fset, d, relPath, lines)
		case *ast.FuncDecl:
			scanGoFuncDecl(col, fset, d, imports, relPath, lines)
		}
	}
	if col.wants(RuleKindTransport) && transport != nil {
		scanGoTransportFile(col, transport, fset, file, imports, relPath, lines)
	}
	return ""
}

func scanGoGenDecl(col *ruleCollector, fset *token.FileSet, decl *ast.GenDecl, relPath string, lines []string) {
	switch decl.Tok {
	case token.TYPE:
		for _, spec := range decl.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			line := fset.Position(ts.Pos()).Line
			if col.wants(RuleKindState) && reStateName.MatchString(ts.Name.Name) {
				if _, isStruct := ts.Type.(*ast.StructType); !isStruct && !isNonStateGoType(ts.Type) {
					col.add(RuleKindState, relPath, line, ConfidenceHigh,
						fmt.Sprintf("State/status enum type %s", ts.Name.Name),
						scanutil.LineAt(lines, line),
						fmt.Sprintf("Enforce valid transitions and allowed values for %s", ts.Name.Name))
				}
			}
			if st, isStruct := ts.Type.(*ast.StructType); isStruct && st.Fields != nil && !isTestOnlyStructName(ts.Name.Name) {
				for _, field := range st.Fields.List {
					fLine := fset.Position(field.Pos()).Line
					if col.wants(RuleKindState) && !isNonStateGoType(field.Type) {
						for _, name := range field.Names {
							if reStateName.MatchString(name.Name) && !isNonStateGoFieldName(name.Name) {
								col.add(RuleKindState, relPath, fLine, ConfidenceMedium,
									fmt.Sprintf("State field %s.%s (%s)", ts.Name.Name, name.Name, scanutil.ExprTypeString(field.Type)),
									scanutil.LineAt(lines, fLine),
									fmt.Sprintf("Assert valid state transitions for %s.%s", ts.Name.Name, name.Name))
							}
						}
					}
					if col.wants(RuleKindSchema) && field.Tag != nil {
						if tagVal, ok := scanutil.StringLit(field.Tag); ok {
							scanGoStructTag(col, relPath, fLine, ts.Name.Name, field, tagVal, lines)
						}
					}
				}
			}
		}
	case token.CONST:
		if !col.wants(RuleKindState) {
			return
		}
		stateConsts, firstLine, typeName := 0, 0, ""
		for _, spec := range decl.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if vs.Type != nil {
				if t := scanutil.ExprTypeString(vs.Type); reStateName.MatchString(t) {
					typeName = t
				}
			}
			for _, n := range vs.Names {
				if reStateName.MatchString(n.Name) || typeName != "" {
					if firstLine == 0 {
						firstLine = fset.Position(vs.Pos()).Line
					}
					stateConsts++
				}
			}
		}
		if stateConsts >= 2 || (typeName != "" && stateConsts >= 1) {
			desc := "Status/state constants"
			if typeName != "" {
				desc = fmt.Sprintf("Status/state constants for %s", typeName)
			}
			col.add(RuleKindState, relPath, firstLine, ConfidenceHigh, desc, scanutil.LineAt(lines, firstLine),
				"Verify state enum coverage and forbid invalid state transitions")
		}
	case token.VAR:
		for _, spec := range decl.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if col.wants(RuleKindState) {
				for _, n := range vs.Names {
					if strings.Contains(strings.ToLower(n.Name), "transition") {
						line := fset.Position(vs.Pos()).Line
						col.add(RuleKindState, relPath, line, ConfidenceHigh,
							fmt.Sprintf("State transition table %s", n.Name),
							scanutil.LineAt(lines, line),
							fmt.Sprintf("Verify runtime state transitions match %s", n.Name))
					}
				}
			}
			for _, val := range vs.Values {
				scanGoExprStrings(col, fset, val, relPath, lines)
			}
		}
	}
}

func scanGoStructTag(col *ruleCollector, relPath string, line int, structName string, field *ast.Field, tagVal string, lines []string) {
	lower := strings.ToLower(tagVal)
	fieldName := ""
	if len(field.Names) > 0 {
		fieldName = field.Names[0].Name
	}
	target, quote := structName+"."+fieldName, scanutil.LineAt(lines, line)
	if strings.Contains(lower, "gorm:\"") {
		if strings.Contains(lower, "uniqueindex") || strings.Contains(lower, "unique") {
			col.add(RuleKindSchema, relPath, line, ConfidenceHigh, "GORM unique constraint on "+target, quote, "Assert uniqueness of "+target+" under concurrent writes")
		}
		if strings.Contains(lower, "check:") {
			col.add(RuleKindSchema, relPath, line, ConfidenceHigh, "GORM check constraint on "+target, quote, "Assert check constraint on "+target+" holds across all mutations")
		}
		if strings.Contains(lower, "foreignkey:") {
			col.add(RuleKindSchema, relPath, line, ConfidenceMedium, "GORM foreign key on "+target, quote, "Verify referential integrity for "+target)
		}
	}
	if strings.Contains(lower, "validate:\"") && scanutil.ContainsAny(lower, "gte=0", "gt=0", "min=") {
		col.add(RuleKindSchema, relPath, line, ConfidenceMedium, "Struct validation constraint on "+target, quote, "Verify domain bounds for "+target)
	}
}

func scanGoFuncDecl(col *ruleCollector, fset *token.FileSet, fn *ast.FuncDecl, imports map[string]string, relPath string, lines []string) {
	if fn.Body == nil {
		return
	}
	var clockCtx *goFuncClockContext
	if col.wants(RuleKindClock) {
		clockCtx = collectGoFuncClockContext(fn.Body, imports)
	}
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		switch node := n.(type) {
		case *ast.CallExpr:
			scanGoCallExpr(col, fset, node, parents, imports, clockCtx, relPath, lines)
		case *ast.SwitchStmt:
			if col.wants(RuleKindState) && node.Tag != nil {
				if tagStr := exprText(node.Tag); reStateName.MatchString(tagStr) {
					line := fset.Position(node.Pos()).Line
					col.add(RuleKindState, relPath, line, ConfidenceHigh,
						fmt.Sprintf("State transition switch on %s", tagStr),
						scanutil.LineAt(lines, line),
						fmt.Sprintf("Test all valid and invalid state transitions for %s", tagStr))
				}
			}
		case *ast.BinaryExpr:
			if col.wants(RuleKindAPI) {
				checkGoMethodComparison(col, fset, node, imports, relPath, lines)
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING && len(node.Value) >= 7 {
				if s, ok := scanutil.StringLit(node); ok && hasEmbeddedSQLOrMarkerHint(s) {
					scanEmbeddedSQLAndMarkers(col, relPath, fset.Position(node.Pos()).Line, s, lines)
				}
			}
		}
	})
}

func scanGoExprStrings(col *ruleCollector, fset *token.FileSet, expr ast.Expr, relPath string, lines []string) {
	ast.Inspect(expr, func(n ast.Node) bool {
		if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING && len(bl.Value) >= 7 {
			if s, ok := scanutil.StringLit(bl); ok && hasEmbeddedSQLOrMarkerHint(s) {
				scanEmbeddedSQLAndMarkers(col, relPath, fset.Position(bl.Pos()).Line, s, lines)
			}
		}
		return true
	})
}

func walkGoNodeWithParents(root ast.Node, parents []ast.Node, fn func(ast.Node, []ast.Node)) {
	if root == nil {
		return
	}
	baseLen := len(parents)
	stack := make([]ast.Node, baseLen, baseLen+32)
	copy(stack, parents)
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > baseLen {
				stack = stack[:len(stack)-1]
			}
			return false
		}
		fn(n, stack)
		stack = append(stack, n)
		return true
	})
}

func scanGoCallExpr(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, parents []ast.Node, imports map[string]string, clockCtx *goFuncClockContext, relPath string, lines []string) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	method := sel.Sel.Name

	if pkgIdent, ok := sel.X.(*ast.Ident); ok {
		pkgPath := imports[pkgIdent.Name]
		if pkgPath == "time" && col.wants(RuleKindClock) {
			checkGoTimePkgCall(col, fset, call, method, parents, imports, clockCtx, relPath, lines)
		}
		if pkgPath == "net/http" && col.wants(RuleKindAPI) {
			recordGoHTTPWritePattern(col, fset, call, method, " (net/http)", relPath, lines)
		}
	}

	if col.wants(RuleKindClock) {
		checkGoTimeMethodHazard(col, fset, call, sel, parents, imports, clockCtx, relPath, lines)
	}
	if col.wants(RuleKindAPI) {
		checkGoRouterWriteMethod(col, fset, call, sel, relPath, lines)
	}
	if col.wants(RuleKindWrites) {
		checkGoWriteCall(col, fset, call, sel, relPath, lines)
	}
}

func recordGoHTTPWritePattern(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, method, suffix, relPath string, lines []string) {
	if (method == "HandleFunc" || method == "Handle") && len(call.Args) >= 1 {
		if pat, ok := scanutil.StringLit(call.Args[0]); ok {
			if m := goHTTPWritePattern.FindStringSubmatch(pat); m != nil {
				line := fset.Position(call.Pos()).Line
				col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s%s", m[1], m[2], suffix),
					scanutil.LineAt(lines, line),
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", m[1], m[2]))
			}
		}
	}
}

func checkGoRouterWriteMethod(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, relPath string, lines []string) {
	method := sel.Sel.Name
	line := fset.Position(call.Pos()).Line
	if httpMethod, ok := goWriteRouteMethods[method]; ok && len(call.Args) >= 1 {
		if route, ok := scanutil.StringLit(call.Args[0]); ok && strings.HasPrefix(route, "/") {
			col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
				fmt.Sprintf("Write HTTP route %s %s", httpMethod, route),
				scanutil.LineAt(lines, line),
				fmt.Sprintf("Verify idempotency, retries, and conflict responses for %s %s", httpMethod, route))
			return
		}
	}
	recordGoHTTPWritePattern(col, fset, call, method, " (ServeMux)", relPath, lines)
	if (method == "Method" || method == "MethodFunc" || method == "Add") && len(call.Args) >= 2 {
		if httpMethod, ok := scanutil.StringLit(call.Args[0]); ok {
			upper := strings.ToUpper(httpMethod)
			if upper == "POST" || upper == "PUT" || upper == "PATCH" || upper == "DELETE" {
				if route, ok := scanutil.StringLit(call.Args[1]); ok {
					col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s", upper, route),
						scanutil.LineAt(lines, line),
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", upper, route))
				}
			}
		}
	}
}

func checkGoMethodComparison(col *ruleCollector, fset *token.FileSet, bin *ast.BinaryExpr, imports map[string]string, relPath string, lines []string) {
	if bin.Op != token.EQL && bin.Op != token.NEQ {
		return
	}
	if !strings.HasSuffix(exprText(bin.X), ".Method") && !strings.HasSuffix(exprText(bin.Y), ".Method") {
		return
	}
	httpMethodConst := map[string]string{
		"MethodPost": "POST", "MethodPut": "PUT", "MethodPatch": "PATCH", "MethodDelete": "DELETE",
	}
	checkVal := func(e ast.Expr) string {
		if s, ok := scanutil.StringLit(e); ok {
			switch u := strings.ToUpper(s); u {
			case "POST", "PUT", "PATCH", "DELETE":
				return u
			}
		}
		if sel, ok := e.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && imports[id.Name] == "net/http" {
				return httpMethodConst[sel.Sel.Name]
			}
		}
		return ""
	}
	m := checkVal(bin.X)
	if m == "" {
		m = checkVal(bin.Y)
	}
	if m != "" {
		line := fset.Position(bin.Pos()).Line
		col.add(RuleKindAPI, relPath, line, ConfidenceMedium,
			fmt.Sprintf("HTTP %s method dispatch check", m),
			scanutil.LineAt(lines, line),
			fmt.Sprintf("Verify idempotency and conflict handling on %s requests", m))
	}
}

func checkGoWriteCall(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line
	method := sel.Sel.Name

	if method == "SetNX" || method == "SetArgs" {
		col.add(RuleKindWrites, relPath, line, ConfidenceHigh,
			fmt.Sprintf("Conditional cache write / lock (%s)", method),
			scanutil.LineAt(lines, line),
			"Verify lock/dedup TTL and behavior on ambiguous timeout or retry")
	}
	if method == "WriteHeader" || method == "Status" || method == "JSON" || method == "String" || method == "Error" {
		for _, arg := range call.Args {
			if txt := exprText(arg); isConflictStatusText(txt) {
				col.add(RuleKindWrites, relPath, line, ConfidenceHigh,
					fmt.Sprintf("Conflict/validation rejection response (%s)", txt),
					scanutil.LineAt(lines, line),
					"Assert rejected write leaves persisted state unchanged (anti_lobotomy / conservation)")
				break
			}
		}
	}
	if method == "Get" && strings.Contains(strings.ToLower(exprText(sel.X)), "header") && len(call.Args) >= 1 {
		if hdr, ok := scanutil.StringLit(call.Args[0]); ok && reIdempotencyKey.MatchString(hdr) {
			col.add(RuleKindWrites, relPath, line, ConfidenceHigh,
				fmt.Sprintf("Idempotency header check (%s)", hdr),
				scanutil.LineAt(lines, line),
				"Verify duplicate requests with same idempotency key return cached outcome without double-applying")
		}
	}
}

func hasAncestor[T ast.Node](parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		if _, ok := parents[i].(T); ok {
			return true
		}
	}
	return false
}

func exprText(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprText(x.X) + "." + x.Sel.Name
	case *ast.BasicLit:
		return x.Value
	case *ast.CallExpr:
		return exprText(x.Fun) + "()"
	case *ast.StarExpr:
		return "*" + exprText(x.X)
	case *ast.IndexExpr:
		return exprText(x.X) + "[]"
	default:
		return ""
	}
}

func scanGoTestFile(col *ruleCollector, fset *token.FileSet, file *ast.File, relPath string, lines []string) {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		fnLine := fset.Position(fn.Pos()).Line
		if strings.HasPrefix(fn.Name.Name, "Test") && goTestNegativeName.MatchString(fn.Name.Name) {
			col.add(RuleKindTests, relPath, fnLine, ConfidenceHigh,
				fmt.Sprintf("Negative/conflict test case %s", fn.Name.Name),
				scanutil.LineAt(lines, fnLine),
				fmt.Sprintf("Promote scenario from %s into continuous Kavach invariant/variant regression", fn.Name.Name))
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				txt, line := exprText(node.Fun), fset.Position(node.Pos()).Line
				if scanutil.HasAnySuffix(txt, ".Error", ".ErrorIs", ".ErrorContains", ".NotEqual") {
					col.add(RuleKindTests, relPath, line, ConfidenceMedium,
						fmt.Sprintf("Negative test assertion %s", txt), scanutil.LineAt(lines, line),
						"Verify failure/rejection condition holds across mutated inputs")
				}
				for _, arg := range node.Args {
					if aTxt := exprText(arg); isConflictStatusText(aTxt) {
						col.add(RuleKindTests, relPath, line, ConfidenceHigh,
							fmt.Sprintf("Conflict status assertion (%s)", aTxt), scanutil.LineAt(lines, line),
							"Assert conflict response leaves state untouched during replay variants")
					}
				}
			case *ast.AssignStmt:
				for _, rhs := range node.Rhs {
					aTxt := exprText(rhs)
					if strings.HasSuffix(aTxt, ".StatusConflict") || strings.HasSuffix(aTxt, ".StatusUnprocessableEntity") {
						line := fset.Position(node.Pos()).Line
						col.add(RuleKindTests, relPath, line, ConfidenceHigh,
							fmt.Sprintf("Conflict status expectation (%s)", aTxt), scanutil.LineAt(lines, line),
							"Assert conflict response leaves state untouched during replay variants")
						break
					}
				}
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					for _, side := range []ast.Expr{node.X, node.Y} {
						if aTxt := exprText(side); isConflictStatusText(aTxt) {
							line := fset.Position(node.Pos()).Line
							col.add(RuleKindTests, relPath, line, ConfidenceHigh,
								fmt.Sprintf("Conflict status assertion (%s)", aTxt), scanutil.LineAt(lines, line),
								"Assert conflict response leaves state untouched during replay variants")
							break
						}
					}
				}
			case *ast.IfStmt:
				line := fset.Position(node.Pos()).Line
				if strings.Contains(exprText(node.Cond), "err") && strings.Contains(scanutil.LineAt(lines, line), "err == nil") {
					col.add(RuleKindTests, relPath, line, ConfidenceMedium,
						"Negative expectation (expected non-nil error)", scanutil.LineAt(lines, line),
						"Ensure rejection path is covered as a replay invariant")
				}
			}
			return true
		})
	}
}
