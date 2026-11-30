package onboard

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Supported rule-scan finding kinds.
const (
	RuleKindSchema = "schema"
	RuleKindState  = "state"
	RuleKindAPI    = "api"
	RuleKindWrites = "writes"
	RuleKindDocs   = "docs"
	RuleKindTests  = "tests"
	RuleKindClock  = "clock"
	RuleKindAll    = "all"
)

// Finding confidence levels.
const (
	ConfidenceHigh   = "high"
	ConfidenceMedium = "medium"
	ConfidenceLow    = "low"
)

var allRuleKinds = []string{
	RuleKindSchema,
	RuleKindState,
	RuleKindAPI,
	RuleKindWrites,
	RuleKindDocs,
	RuleKindTests,
	RuleKindClock,
}

// RuleFinding describes a single static promise, schema/state rule, write route,
// conflict/test signal, or wall-clock hazard discovered in a repository.
type RuleFinding struct {
	Kind          string `json:"kind"`
	File          string `json:"file"`
	Line          int    `json:"line"`
	Confidence    string `json:"confidence"`
	Summary       string `json:"summary"`
	Quote         string `json:"quote"`
	SuggestedRule string `json:"suggested_rule"`
}

// RulesScanReport is the output of ScanRules.
type RulesScanReport struct {
	Dir          string         `json:"dir"`
	Kinds        []string       `json:"kinds"`
	FilesScanned int            `json:"files_scanned"`
	DurationMS   float64        `json:"duration_ms"`
	Counts       map[string]int `json:"counts"`
	Findings     []RuleFinding  `json:"findings"`
	Warnings     []string       `json:"warnings,omitempty"`
}

// ScanRules scans dir for static invariants, promises, write routes, state
// machines, schema constraints, negative tests, and wall-clock hazards.
// When kinds is empty or contains "all", all supported kinds are enabled.
func ScanRules(dir string, kinds []string) (*RulesScanReport, error) {
	start := time.Now()
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", absDir)
	}

	active, activeList, err := parseRuleKinds(kinds)
	if err != nil {
		return nil, err
	}

	rep := &RulesScanReport{
		Dir:      absDir,
		Kinds:    activeList,
		Counts:   map[string]int{},
		Findings: []RuleFinding{},
	}
	for _, k := range activeList {
		rep.Counts[k] = 0
	}

	var files []string
	err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == absDir {
				return walkErr
			}
			return nil
		}
		if d.IsDir() {
			if path != absDir && shouldSkipRulesDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if isRuleScannableFile(d.Name()) {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)

	col := newRuleCollector(active)

	for _, fullPath := range files {
		rel, err := filepath.Rel(absDir, fullPath)
		if err != nil {
			rel = filepath.Base(fullPath)
		}
		rel = filepath.ToSlash(rel)

		raw, err := os.ReadFile(fullPath)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped unreadable file %s: %v", rel, err))
			continue
		}
		src := string(raw)
		lowerName := strings.ToLower(filepath.Base(fullPath))
		ext := strings.ToLower(filepath.Ext(lowerName))

		switch {
		case ext == ".go":
			rep.FilesScanned++
			if warn := scanGoRules(col, fullPath, rel, src); warn != "" {
				rep.Warnings = append(rep.Warnings, warn)
			}
		case isTSRuleFile(lowerName):
			rep.FilesScanned++
			scanTSRules(col, rel, src)
		case ext == ".rs":
			rep.FilesScanned++
			scanRustRules(col, rel, src)
		case ext == ".py":
			rep.FilesScanned++
			scanPythonRules(col, rel, src)
		case ext == ".sql":
			rep.FilesScanned++
			scanSQLRules(col, rel, src)
		case ext == ".yaml" || ext == ".yml":
			if looksLikeOpenAPI(src) {
				rep.FilesScanned++
				scanOpenAPIYAMLRules(col, rel, src)
			}
		case ext == ".json":
			if looksLikeOpenAPI(src) {
				rep.FilesScanned++
				scanOpenAPIJSONRules(col, rel, src)
			}
		case ext == ".proto":
			rep.FilesScanned++
			scanProtoRules(col, rel, src)
		case ext == ".md" || ext == ".mdx":
			rep.FilesScanned++
			scanMarkdownRules(col, rel, src)
		case ext == ".rb":
			rep.FilesScanned++
			scanRubyRules(col, rel, src)
		}
	}

	rep.Findings = col.sorted()
	for _, f := range rep.Findings {
		rep.Counts[f.Kind]++
	}
	rep.DurationMS = float64(time.Since(start).Microseconds()) / 1000.0
	return rep, nil
}

func parseRuleKinds(kinds []string) (map[string]bool, []string, error) {
	valid := map[string]bool{}
	for _, k := range allRuleKinds {
		valid[k] = true
	}

	active := map[string]bool{}
	if len(kinds) == 0 {
		for _, k := range allRuleKinds {
			active[k] = true
		}
		return active, append([]string(nil), allRuleKinds...), nil
	}

	useAll := false
	for _, raw := range kinds {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		if k == RuleKindAll {
			useAll = true
			continue
		}
		if !valid[k] {
			return nil, nil, fmt.Errorf("unknown rule scan kind %q (valid: schema, state, api, writes, docs, tests, clock, all)", raw)
		}
		active[k] = true
	}
	if useAll || len(active) == 0 {
		for _, k := range allRuleKinds {
			active[k] = true
		}
	}

	var list []string
	for _, k := range allRuleKinds {
		if active[k] {
			list = append(list, k)
		}
	}
	return active, list, nil
}

func shouldSkipRulesDir(name string) bool {
	switch name {
	case ".git", "node_modules", "vendor", "dist", "build", "target", ".kavach",
		".next", ".nuxt", "__pycache__", ".venv", "venv", ".mypy_cache", ".pytest_cache":
		return true
	}
	return false
}

func isRuleScannableFile(name string) bool {
	lower := strings.ToLower(name)
	if isTSRuleFile(lower) {
		return true
	}
	switch strings.ToLower(filepath.Ext(lower)) {
	case ".go", ".rs", ".py", ".sql", ".yaml", ".yml", ".json", ".proto", ".md", ".mdx", ".rb":
		return true
	}
	return false
}

func isTSRuleFile(lowerName string) bool {
	if strings.HasSuffix(lowerName, ".d.ts") ||
		strings.HasSuffix(lowerName, ".min.js") ||
		strings.HasSuffix(lowerName, ".min.mjs") {
		return false
	}
	for _, ext := range []string{".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs"} {
		if strings.HasSuffix(lowerName, ext) {
			return true
		}
	}
	return false
}

type ruleCollector struct {
	active   map[string]bool
	seen     map[string]bool
	findings []RuleFinding
}

func newRuleCollector(active map[string]bool) *ruleCollector {
	return &ruleCollector{
		active:   active,
		seen:     map[string]bool{},
		findings: []RuleFinding{},
	}
}

func (c *ruleCollector) wants(kind string) bool {
	return c.active[kind]
}

func (c *ruleCollector) add(kind, file string, line int, conf, summary, quote, suggested string) {
	if !c.active[kind] {
		return
	}
	if line < 1 {
		line = 1
	}
	quote = cleanQuote(quote)
	if quote == "" {
		quote = summary
	}
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", kind, file, line, summary)
	if c.seen[key] {
		return
	}
	c.seen[key] = true
	c.findings = append(c.findings, RuleFinding{
		Kind:          kind,
		File:          file,
		Line:          line,
		Confidence:    conf,
		Summary:       summary,
		Quote:         quote,
		SuggestedRule: suggested,
	})
}

func (c *ruleCollector) sorted() []RuleFinding {
	out := append([]RuleFinding(nil), c.findings...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Summary < out[j].Summary
	})
	return out
}

func cleanQuote(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Join(strings.Fields(s), " ")
	const maxLen = 160
	if len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	return s
}

func splitLines(src string) []string {
	return strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
}

func lineAt(lines []string, line int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	return lines[line-1]
}

// --- Shared regex patterns ---

var (
	// Promise phrases for docs & comments.
	rePromisePhrase = regexp.MustCompile(`(?i)\b(never|must\s+not|must\s+never|shall\s+not|exactly[- ]once|at[- ]most(?:\s+once)?|idempoten(?:t|cy)|atomic(?:ally)?)\b`)

	// State / status naming.
	reStateName = regexp.MustCompile(`(?i)(?:status|state|phase|stage|lifecycle)`)

	// Idempotency and conflict signals.
	reIdempotencyKey = regexp.MustCompile(`(?i)\b(?:x-?idempotency[-_]?key|idempotency[-_]?key|idempotencykey|dedup[-_]?key)\b`)
	reConflictCode   = regexp.MustCompile(`\b(?:409|422|StatusConflict|StatusUnprocessableEntity|HTTP_409_CONFLICT|HTTP_422_UNPROCESSABLE_ENTITY|CONFLICT|UNPROCESSABLE_ENTITY|ConflictException)\b`)

	// Embedded SQL signals inside application strings.
	reSQLOnConflict = regexp.MustCompile(`(?is)\bON\s+CONFLICT\b`)
	reSQLForUpdate  = regexp.MustCompile(`(?is)\bFOR\s+(?:UPDATE|NO\s+KEY\s+UPDATE|SHARE)\b`)
	reSQLWriteDML   = regexp.MustCompile(`(?is)\b(?:INSERT\s+INTO|UPDATE\s+[A-Za-z_"` + "`" + `][\w."` + "`" + `]*\s+SET|DELETE\s+FROM)\b`)
	reSQL23505      = regexp.MustCompile(`23505|duplicate key value violates unique constraint`)

	// SQL clock hazard patterns (excluding DEFAULT NOW() and SET updated_at = NOW()).
	reSQLNowFn          = regexp.MustCompile(`(?i)\b(?:NOW|CLOCK_TIMESTAMP|STATEMENT_TIMESTAMP|TRANSACTION_TIMESTAMP)\s*\(\s*\)|\bCURRENT_TIMESTAMP\b|\bDATETIME\s*\(\s*'now'\s*\)`)
	reSQLNowCompare     = regexp.MustCompile(`(?i)(?:(?:<|<=|>|>=|=|!=|<>)\s*(?:NOW|CLOCK_TIMESTAMP)\s*\(\s*\)|(?:NOW|CLOCK_TIMESTAMP)\s*\(\s*\)\s*(?:<|<=|>|>=|=|!=|<>)|(?:<|<=|>|>=|=|!=|<>)\s*CURRENT_TIMESTAMP\b|\bCURRENT_TIMESTAMP\s*(?:<|<=|>|>=|=|!=|<>)|EXTRACT\s*\(\s*EPOCH\s+FROM\s+[^)]*(?:NOW|CURRENT_TIMESTAMP))`)
	reSQLNowInterval    = regexp.MustCompile(`(?i)(?:\b(?:NOW|CLOCK_TIMESTAMP)\s*\(\s*\)|\bCURRENT_TIMESTAMP\b)\s*[+-]\s*(?:INTERVAL\b|[0-9]+)`)
	reSQLAuditSetNow    = regexp.MustCompile(`(?i)\b(?:DEFAULT\s+(?:NOW\s*\(\s*\)|CURRENT_TIMESTAMP)|(?:created_at|updated_at|deleted_at|modified_at|inserted_at|logged_at)\s*=\s*(?:NOW\s*\(\s*\)|CURRENT_TIMESTAMP))`)
	reNonSQLDotColonNow = regexp.MustCompile(`(?i)(?:\.|::)\s*(?:NOW|CLOCK_TIMESTAMP|STATEMENT_TIMESTAMP|TRANSACTION_TIMESTAMP)\s*\(\s*\)`)
	reClockContextName  = regexp.MustCompile(`(?i)(?:expir|deadline|lease|ttl|lock|valid_?until|timeout|cutoff|retry_?after|backoff)`)
)

func hasEmbeddedSQLNowHazard(s string) bool {
	if reNonSQLDotColonNow.MatchString(s) {
		return false
	}
	return reSQLNowFn.MatchString(s) && !reSQLAuditSetNow.MatchString(s) &&
		(reSQLNowCompare.MatchString(s) || reSQLNowInterval.MatchString(s))
}

// --- Go AST scanner ---

var goWriteRouteMethods = map[string]string{
	"POST": "POST", "Post": "POST",
	"PUT": "PUT", "Put": "PUT",
	"PATCH": "PATCH", "Patch": "PATCH",
	"DELETE": "DELETE", "Delete": "DELETE",
}

var goHTTPWritePattern = regexp.MustCompile(`^\s*(POST|PUT|PATCH|DELETE)\s+(\S+)`)

var goTestNegativeName = regexp.MustCompile(`(?i)(?:duplicate|conflict|idempoten|concurrent|race|reject|negative|overdraft|insufficient|alreadyexists|double|retry|replay|expired|lease|timeout|invalid|forbid|never)`)

var goAuditTimeFields = map[string]bool{
	"createdat": true, "updatedat": true, "deletedat": true,
	"loggedat": true, "recordedat": true, "timestamp": true,
	"insertedat": true, "modifiedat": true, "occurredat": true,
}

func scanGoRules(col *ruleCollector, fullPath, relPath, src string) string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, fullPath, src, parser.ParseComments)
	if err != nil {
		return fmt.Sprintf("skipped unparseable Go file %s: %v", relPath, err)
	}
	lines := splitLines(src)
	isTest := strings.HasSuffix(relPath, "_test.go")

	if isTest {
		if col.wants(RuleKindTests) {
			scanGoTestFile(col, fset, file, relPath, lines)
		}
		return ""
	}

	imports := map[string]string{}
	for _, imp := range file.Imports {
		pkgPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		var local string
		if imp.Name != nil {
			local = imp.Name.Name
		} else {
			local = defaultImportName(pkgPath)
		}
		if local != "_" && local != "." && local != "" {
			imports[local] = pkgPath
		}
	}

	if col.wants(RuleKindDocs) {
		for _, cg := range file.Comments {
			for _, c := range cg.List {
				text := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.Text, "//"), "/*"))
				text = strings.TrimSuffix(text, "*/")
				for _, seg := range strings.Split(text, "\n") {
					seg = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(seg), "*"))
					if m := rePromisePhrase.FindString(seg); m != "" {
						line := fset.Position(c.Pos()).Line
						col.add(RuleKindDocs, relPath, line, ConfidenceMedium,
							fmt.Sprintf("Documented promise (%s): %s", strings.ToLower(m), cleanQuote(seg)),
							seg,
							"Encode documented promise as an executable Kavach invariant",
						)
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
				if _, isStruct := ts.Type.(*ast.StructType); !isStruct {
					col.add(RuleKindState, relPath, line, ConfidenceHigh,
						fmt.Sprintf("State/status enum type %s", ts.Name.Name),
						lineAt(lines, line),
						fmt.Sprintf("Enforce valid transitions and allowed values for %s", ts.Name.Name),
					)
				}
			}
			if st, isStruct := ts.Type.(*ast.StructType); isStruct && st.Fields != nil {
				for _, field := range st.Fields.List {
					fLine := fset.Position(field.Pos()).Line
					if col.wants(RuleKindState) {
						for _, name := range field.Names {
							if reStateName.MatchString(name.Name) {
								col.add(RuleKindState, relPath, fLine, ConfidenceMedium,
									fmt.Sprintf("State field %s.%s (%s)", ts.Name.Name, name.Name, exprTypeString(field.Type)),
									lineAt(lines, fLine),
									fmt.Sprintf("Assert valid state transitions for %s.%s", ts.Name.Name, name.Name),
								)
							}
						}
					}
					if col.wants(RuleKindSchema) && field.Tag != nil {
						if tagVal, ok := stringLit(field.Tag); ok {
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
		stateConsts := 0
		firstLine := 0
		var typeName string
		for _, spec := range decl.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if vs.Type != nil {
				t := exprTypeString(vs.Type)
				if reStateName.MatchString(t) {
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
			col.add(RuleKindState, relPath, firstLine, ConfidenceHigh, desc, lineAt(lines, firstLine),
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
							lineAt(lines, line),
							fmt.Sprintf("Verify runtime state transitions match %s", n.Name),
						)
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
	if strings.Contains(lower, "gorm:\"") {
		if strings.Contains(lower, "uniqueindex") || strings.Contains(lower, "unique") {
			col.add(RuleKindSchema, relPath, line, ConfidenceHigh,
				fmt.Sprintf("GORM unique constraint on %s.%s", structName, fieldName),
				lineAt(lines, line),
				fmt.Sprintf("Assert uniqueness of %s.%s under concurrent writes", structName, fieldName),
			)
		}
		if strings.Contains(lower, "check:") {
			col.add(RuleKindSchema, relPath, line, ConfidenceHigh,
				fmt.Sprintf("GORM check constraint on %s.%s", structName, fieldName),
				lineAt(lines, line),
				fmt.Sprintf("Assert check constraint on %s.%s holds across all mutations", structName, fieldName),
			)
		}
		if strings.Contains(lower, "foreignkey:") {
			col.add(RuleKindSchema, relPath, line, ConfidenceMedium,
				fmt.Sprintf("GORM foreign key on %s.%s", structName, fieldName),
				lineAt(lines, line),
				fmt.Sprintf("Verify referential integrity for %s.%s", structName, fieldName),
			)
		}
	}
	if strings.Contains(lower, "validate:\"") && (strings.Contains(lower, "gte=0") || strings.Contains(lower, "gt=0") || strings.Contains(lower, "min=")) {
		col.add(RuleKindSchema, relPath, line, ConfidenceMedium,
			fmt.Sprintf("Struct validation constraint on %s.%s", structName, fieldName),
			lineAt(lines, line),
			fmt.Sprintf("Verify domain bounds for %s.%s", structName, fieldName),
		)
	}
}

func scanGoFuncDecl(col *ruleCollector, fset *token.FileSet, fn *ast.FuncDecl, imports map[string]string, relPath string, lines []string) {
	if fn.Body == nil {
		return
	}
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		switch node := n.(type) {
		case *ast.CallExpr:
			scanGoCallExpr(col, fset, node, parents, imports, relPath, lines)
		case *ast.SwitchStmt:
			if col.wants(RuleKindState) && node.Tag != nil {
				tagStr := exprText(node.Tag)
				if reStateName.MatchString(tagStr) {
					line := fset.Position(node.Pos()).Line
					col.add(RuleKindState, relPath, line, ConfidenceHigh,
						fmt.Sprintf("State transition switch on %s", tagStr),
						lineAt(lines, line),
						fmt.Sprintf("Test all valid and invalid state transitions for %s", tagStr),
					)
				}
			}
		case *ast.BinaryExpr:
			if col.wants(RuleKindAPI) {
				checkGoMethodComparison(col, fset, node, imports, relPath, lines)
			}
		case *ast.BasicLit:
			if node.Kind == token.STRING {
				if s, ok := stringLit(node); ok {
					line := fset.Position(node.Pos()).Line
					scanEmbeddedSQLAndMarkers(col, relPath, line, s, lines)
				}
			}
		}
	})
}

func scanGoExprStrings(col *ruleCollector, fset *token.FileSet, expr ast.Expr, relPath string, lines []string) {
	ast.Inspect(expr, func(n ast.Node) bool {
		if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING {
			if s, ok := stringLit(bl); ok {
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
	fn(root, parents)
	nextParents := append(parents[:len(parents):len(parents)], root)
	ast.Inspect(root, func(child ast.Node) bool {
		if child == nil || child == root {
			return child == root
		}
		walkGoNodeWithParents(child, nextParents, fn)
		return false
	})
}

func scanGoCallExpr(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, parents []ast.Node, imports map[string]string, relPath string, lines []string) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	method := sel.Sel.Name

	// Package-level call: pkg.Func(...)
	if pkgIdent, ok := sel.X.(*ast.Ident); ok {
		pkgPath := imports[pkgIdent.Name]
		if pkgPath == "time" && col.wants(RuleKindClock) {
			checkGoTimePkgCall(col, fset, call, method, parents, relPath, lines)
		}
		if pkgPath == "net/http" && col.wants(RuleKindAPI) {
			checkGoNetHTTPRouteCall(col, fset, call, method, relPath, lines)
		}
	}

	// Method call on receiver: r.POST("/...", ...), time.Now().Sub(...), etc.
	if col.wants(RuleKindClock) {
		checkGoTimeMethodHazard(col, fset, call, sel, parents, imports, relPath, lines)
	}
	if col.wants(RuleKindAPI) {
		checkGoRouterWriteMethod(col, fset, call, sel, relPath, lines)
	}
	if col.wants(RuleKindWrites) {
		checkGoWriteCall(col, fset, call, sel, imports, relPath, lines)
	}
}

func checkGoNetHTTPRouteCall(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, method, relPath string, lines []string) {
	if (method == "HandleFunc" || method == "Handle") && len(call.Args) >= 1 {
		if pat, ok := stringLit(call.Args[0]); ok {
			if m := goHTTPWritePattern.FindStringSubmatch(pat); m != nil {
				line := fset.Position(call.Pos()).Line
				col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s (net/http)", m[1], m[2]),
					lineAt(lines, line),
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", m[1], m[2]),
				)
			}
		}
	}
}

func checkGoRouterWriteMethod(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, relPath string, lines []string) {
	method := sel.Sel.Name
	line := fset.Position(call.Pos()).Line
	if httpMethod, ok := goWriteRouteMethods[method]; ok && len(call.Args) >= 1 {
		if route, ok := stringLit(call.Args[0]); ok && strings.HasPrefix(route, "/") {
			col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
				fmt.Sprintf("Write HTTP route %s %s", httpMethod, route),
				lineAt(lines, line),
				fmt.Sprintf("Verify idempotency, retries, and conflict responses for %s %s", httpMethod, route),
			)
			return
		}
	}
	// net/http mux.HandleFunc("POST /path", ...) or chi r.Method("POST", "/path", ...)
	if (method == "HandleFunc" || method == "Handle") && len(call.Args) >= 1 {
		if pat, ok := stringLit(call.Args[0]); ok {
			if m := goHTTPWritePattern.FindStringSubmatch(pat); m != nil {
				col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s (ServeMux)", m[1], m[2]),
					lineAt(lines, line),
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", m[1], m[2]),
				)
			}
		}
	}
	if (method == "Method" || method == "MethodFunc" || method == "Add") && len(call.Args) >= 2 {
		if httpMethod, ok := stringLit(call.Args[0]); ok {
			upper := strings.ToUpper(httpMethod)
			if upper == "POST" || upper == "PUT" || upper == "PATCH" || upper == "DELETE" {
				if route, ok := stringLit(call.Args[1]); ok {
					col.add(RuleKindAPI, relPath, line, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s", upper, route),
						lineAt(lines, line),
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", upper, route),
					)
				}
			}
		}
	}
}

func checkGoMethodComparison(col *ruleCollector, fset *token.FileSet, bin *ast.BinaryExpr, imports map[string]string, relPath string, lines []string) {
	if bin.Op != token.EQL && bin.Op != token.NEQ {
		return
	}
	left := exprText(bin.X)
	right := exprText(bin.Y)
	isMethodCheck := strings.HasSuffix(left, ".Method") || strings.HasSuffix(right, ".Method")
	if !isMethodCheck {
		return
	}
	checkVal := func(e ast.Expr) string {
		if s, ok := stringLit(e); ok {
			u := strings.ToUpper(s)
			if u == "POST" || u == "PUT" || u == "PATCH" || u == "DELETE" {
				return u
			}
		}
		if sel, ok := e.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && imports[id.Name] == "net/http" {
				switch sel.Sel.Name {
				case "MethodPost":
					return "POST"
				case "MethodPut":
					return "PUT"
				case "MethodPatch":
					return "PATCH"
				case "MethodDelete":
					return "DELETE"
				}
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
			lineAt(lines, line),
			fmt.Sprintf("Verify idempotency and conflict handling on %s requests", m),
		)
	}
}

func checkGoWriteCall(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, imports map[string]string, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line
	method := sel.Sel.Name

	if method == "SetNX" || method == "SetArgs" {
		col.add(RuleKindWrites, relPath, line, ConfidenceHigh,
			fmt.Sprintf("Conditional cache write / lock (%s)", method),
			lineAt(lines, line),
			"Verify lock/dedup TTL and behavior on ambiguous timeout or retry",
		)
	}

	if method == "WriteHeader" || method == "Status" || method == "JSON" || method == "String" || method == "Error" {
		for _, arg := range call.Args {
			txt := exprText(arg)
			if txt == "409" || strings.HasSuffix(txt, ".StatusConflict") ||
				txt == "422" || strings.HasSuffix(txt, ".StatusUnprocessableEntity") {
				col.add(RuleKindWrites, relPath, line, ConfidenceHigh,
					fmt.Sprintf("Conflict/validation rejection response (%s)", txt),
					lineAt(lines, line),
					"Assert rejected write leaves persisted state unchanged (anti_lobotomy / conservation)",
				)
				break
			}
		}
	}

	if method == "Get" && strings.Contains(strings.ToLower(exprText(sel.X)), "header") && len(call.Args) >= 1 {
		if hdr, ok := stringLit(call.Args[0]); ok && reIdempotencyKey.MatchString(hdr) {
			col.add(RuleKindWrites, relPath, line, ConfidenceHigh,
				fmt.Sprintf("Idempotency header check (%s)", hdr),
				lineAt(lines, line),
				"Verify duplicate requests with same idempotency key return cached outcome without double-applying",
			)
		}
	}

	// Suppress unused warning on imports if needed; imports checked for http constants.
	_ = imports
}

func checkGoTimePkgCall(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, method string, parents []ast.Node, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line

	switch method {
	case "Since", "Until":
		if isInsideGoLogger(parents, nil) {
			return
		}
		// time.Until(deadline) or time.Since(persisted.CreatedAt) or used in comparison/lease logic.
		inCompare := hasAncestor[*ast.BinaryExpr](parents)
		argSel := len(call.Args) > 0 && isSelectorOrCall(call.Args[0])
		hasLeaseCtx := hasClockContextInParents(parents)
		if method == "Until" || inCompare || argSel || hasLeaseCtx {
			conf := ConfidenceHigh
			if !inCompare && !argSel && !hasLeaseCtx {
				conf = ConfidenceMedium
			}
			col.add(RuleKindClock, relPath, line, conf,
				fmt.Sprintf("Elapsed/deadline check via time.%s(...)", method),
				lineAt(lines, line),
				"Use env.Now() / deterministic lease timestamps and test under backward NTP clock skew",
			)
		}
	case "Now":
		// If time.Now() is the receiver of a chained method call (e.g., .Unix(), .Sub(), .Add()),
		// let checkGoTimeMethodHazard handle it so we don't emit duplicate findings on the same expression.
		if len(parents) > 0 {
			if sel, ok := parents[len(parents)-1].(*ast.SelectorExpr); ok && sel.X == call {
				return
			}
		}
		// Handled at the parent chain / method call level to avoid flagging bare logging timestamps.
		if isInsideGoLogger(parents, nil) || isSimpleAuditFieldAssign(call, parents) {
			return
		}
		// Check if time.Now() is directly compared or used in arithmetic without a chained method.
		if bin := immediateBinaryParent(call, parents); bin != nil {
			col.add(RuleKindClock, relPath, line, ConfidenceHigh,
				"Wall-clock time.Now() used in arithmetic or comparison",
				lineAt(lines, line),
				"Replace direct time.Now() with injected env.Now() and test under clock skew",
			)
			return
		}
		// Check if time.Now() is assigned to a lease/expiry/deadline variable or struct field.
		if hasLeaseOrDeadlineAssign(call, parents) {
			col.add(RuleKindClock, relPath, line, ConfidenceHigh,
				"Wall-clock time.Now() used for lease, TTL, or deadline",
				lineAt(lines, line),
				"Inject clock via env.Now() and test lease/TTL expiry under backward NTP jumps",
			)
		}
	}
}

func checkGoTimeMethodHazard(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, parents []ast.Node, imports map[string]string, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line
	method := sel.Sel.Name
	isReceiverNow := isGoTimeNowCall(sel.X, imports)
	isArgNow := len(call.Args) > 0 && isGoTimeNowCall(call.Args[0], imports)

	if !isReceiverNow && !isArgNow {
		return
	}
	if isInsideGoLogger(parents, imports) {
		return
	}

	switch method {
	case "Unix", "UnixMilli", "UnixMicro", "UnixNano":
		if isReceiverNow {
			conf := ConfidenceHigh
			if immediateBinaryParent(call, parents) == nil && !hasClockContextInParents(parents) {
				conf = ConfidenceMedium
			}
			col.add(RuleKindClock, relPath, line, conf,
				fmt.Sprintf("Wall-clock epoch call time.Now().%s()", method),
				lineAt(lines, line),
				"Replace time.Now() epoch math with env.Now() and verify behavior under backward NTP skew",
			)
		}
	case "Sub":
		col.add(RuleKindClock, relPath, line, ConfidenceHigh,
			"Wall-clock duration calculation via Sub(time.Now()) / time.Now().Sub(...)",
			lineAt(lines, line),
			"Guard against negative/skewed durations when subtracting wall-clock timestamps across NTP jumps",
		)
	case "Before", "After", "Equal", "Compare":
		col.add(RuleKindClock, relPath, line, ConfidenceHigh,
			fmt.Sprintf("Wall-clock ordering comparison via .%s(...)", method),
			lineAt(lines, line),
			"Use injected env.Now() for deadline/ordering checks and test backward/boundary clock jumps",
		)
	case "Add", "AddDate":
		if isReceiverNow && (hasAncestor[*ast.BinaryExpr](parents) || hasLeaseOrDeadlineAssign(call, parents) || hasClockContextInParents(parents) || isChainedComparisonReceiver(call, parents)) {
			col.add(RuleKindClock, relPath, line, ConfidenceHigh,
				fmt.Sprintf("Wall-clock deadline/TTL calculation via time.Now().%s(...)", method),
				lineAt(lines, line),
				"Compute deadlines from env.Now() and test TTL/lease behavior under NTP skew",
			)
		}
	case "Truncate", "Round", "Format", "Year", "Month", "Day", "Hour":
		if isReceiverNow && !isSimpleAuditFieldAssign(call, parents) {
			col.add(RuleKindClock, relPath, line, ConfidenceMedium,
				fmt.Sprintf("Calendar/wall-clock boundary dependency time.Now().%s()", method),
				lineAt(lines, line),
				"Test handler across hour/day/month/year boundaries using deterministic env.Now()",
			)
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
	if !ok {
		return false
	}
	return imports[id.Name] == "time"
}

func isInsideGoLogger(parents []ast.Node, imports map[string]string) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		call, ok := parents[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		switch fn := call.Fun.(type) {
		case *ast.SelectorExpr:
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
					if p == "log" || p == "log/slog" || strings.Contains(p, "zap") || strings.Contains(p, "zerolog") || strings.Contains(p, "logrus") {
						return true
					}
				}
			}
		}
	}
	return false
}

func isSimpleAuditFieldAssign(target ast.Node, parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		if kv, ok := parents[i].(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				if goAuditTimeFields[strings.ToLower(id.Name)] && kv.Value == target {
					return true
				}
			}
		}
		if as, ok := parents[i].(*ast.AssignStmt); ok {
			for _, lhs := range as.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok {
					if goAuditTimeFields[strings.ToLower(sel.Sel.Name)] {
						return true
					}
				}
			}
		}
	}
	return false
}

func hasLeaseOrDeadlineAssign(target ast.Node, parents []ast.Node) bool {
	_ = target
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

func immediateBinaryParent(target ast.Node, parents []ast.Node) *ast.BinaryExpr {
	for i := len(parents) - 1; i >= 0; i-- {
		if bin, ok := parents[i].(*ast.BinaryExpr); ok {
			_ = target
			return bin
		}
		if _, ok := parents[i].(*ast.ParenExpr); ok {
			continue
		}
		break
	}
	return nil
}

func hasAncestor[T ast.Node](parents []ast.Node) bool {
	for i := len(parents) - 1; i >= 0; i-- {
		if _, ok := parents[i].(T); ok {
			return true
		}
	}
	return false
}

func isSelectorOrCall(e ast.Expr) bool {
	switch e.(type) {
	case *ast.SelectorExpr, *ast.CallExpr:
		return true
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
				lineAt(lines, fnLine),
				fmt.Sprintf("Promote scenario from %s into continuous Kavach invariant/variant regression", fn.Name.Name),
			)
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				txt := exprText(node.Fun)
				line := fset.Position(node.Pos()).Line
				if strings.HasSuffix(txt, ".Error") || strings.HasSuffix(txt, ".ErrorIs") ||
					strings.HasSuffix(txt, ".ErrorContains") || strings.HasSuffix(txt, ".NotEqual") {
					col.add(RuleKindTests, relPath, line, ConfidenceMedium,
						fmt.Sprintf("Negative test assertion %s", txt),
						lineAt(lines, line),
						"Verify failure/rejection condition holds across mutated inputs",
					)
				}
				for _, arg := range node.Args {
					aTxt := exprText(arg)
					if aTxt == "409" || aTxt == "422" ||
						strings.HasSuffix(aTxt, ".StatusConflict") ||
						strings.HasSuffix(aTxt, ".StatusUnprocessableEntity") {
						col.add(RuleKindTests, relPath, line, ConfidenceHigh,
							fmt.Sprintf("Conflict status assertion (%s)", aTxt),
							lineAt(lines, line),
							"Assert conflict response leaves state untouched during replay variants",
						)
					}
				}
			case *ast.AssignStmt:
				for _, rhs := range node.Rhs {
					aTxt := exprText(rhs)
					if strings.HasSuffix(aTxt, ".StatusConflict") ||
						strings.HasSuffix(aTxt, ".StatusUnprocessableEntity") {
						line := fset.Position(node.Pos()).Line
						col.add(RuleKindTests, relPath, line, ConfidenceHigh,
							fmt.Sprintf("Conflict status expectation (%s)", aTxt),
							lineAt(lines, line),
							"Assert conflict response leaves state untouched during replay variants",
						)
						break
					}
				}
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					for _, side := range []ast.Expr{node.X, node.Y} {
						aTxt := exprText(side)
						if aTxt == "409" || aTxt == "422" ||
							strings.HasSuffix(aTxt, ".StatusConflict") ||
							strings.HasSuffix(aTxt, ".StatusUnprocessableEntity") {
							line := fset.Position(node.Pos()).Line
							col.add(RuleKindTests, relPath, line, ConfidenceHigh,
								fmt.Sprintf("Conflict status assertion (%s)", aTxt),
								lineAt(lines, line),
								"Assert conflict response leaves state untouched during replay variants",
							)
							break
						}
					}
				}
			case *ast.IfStmt:
				cond := exprText(node.Cond)
				if strings.Contains(cond, "err") && strings.Contains(lineAt(lines, fset.Position(node.Pos()).Line), "err == nil") {
					line := fset.Position(node.Pos()).Line
					col.add(RuleKindTests, relPath, line, ConfidenceMedium,
						"Negative expectation (expected non-nil error)",
						lineAt(lines, line),
						"Ensure rejection path is covered as a replay invariant",
					)
				}
			}
			return true
		})
	}
}

// --- Embedded SQL & cross-language helper ---

func scanEmbeddedSQLAndMarkers(col *ruleCollector, relPath string, baseLine int, s string, lines []string) {
	if s == "" {
		return
	}
	// Idempotency key literal
	if col.wants(RuleKindWrites) && reIdempotencyKey.MatchString(s) && len(s) < 80 {
		col.add(RuleKindWrites, relPath, baseLine, ConfidenceHigh,
			fmt.Sprintf("Idempotency key identifier %q", s),
			lineAt(lines, baseLine),
			"Verify duplicate requests with the same idempotency key return first outcome without re-executing side effects",
		)
	}

	upper := strings.ToUpper(s)
	isSQL := strings.Contains(upper, "SELECT ") || strings.Contains(upper, "INSERT ") ||
		strings.Contains(upper, "UPDATE ") || strings.Contains(upper, "DELETE ") ||
		strings.Contains(upper, "CREATE ") || strings.Contains(upper, "ALTER ")
	if !isSQL {
		if col.wants(RuleKindWrites) && reSQL23505.MatchString(s) {
			col.add(RuleKindWrites, relPath, baseLine, ConfidenceHigh,
				"Unique constraint conflict error handling (23505)",
				lineAt(lines, baseLine),
				"Test ambiguous-commit retry returning SQLSTATE 23505",
			)
		}
		return
	}

	subLines := splitLines(s)
	for i, sub := range subLines {
		ln := baseLine + i
		quote := lineAt(lines, ln)
		if quote == "" {
			quote = sub
		}
		if col.wants(RuleKindClock) && reSQLNowFn.MatchString(sub) && !reSQLAuditSetNow.MatchString(sub) {
			if reSQLNowCompare.MatchString(sub) || reSQLNowInterval.MatchString(sub) || reClockContextName.MatchString(sub) {
				col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
					"SQL wall-clock NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic",
					quote,
					"Pass deterministic timestamp from env.Now() instead of SQL NOW() comparisons",
				)
			}
		}
		if col.wants(RuleKindWrites) {
			if reSQLOnConflict.MatchString(sub) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/dedup clause",
					quote,
					"Verify ON CONFLICT semantics under duplicate delivery and ambiguous-commit retries",
				)
			} else if reSQLForUpdate.MatchString(sub) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL pessimistic row lock (FOR UPDATE/SHARE)",
					quote,
					"Verify row locking prevents concurrent double-spend or lost updates",
				)
			} else if reSQLWriteDML.MatchString(sub) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"SQL write statement (INSERT/UPDATE/DELETE)",
					quote,
					"Verify write statement is idempotent or guarded against duplicate delivery",
				)
			}
		}
	}

	if col.wants(RuleKindSchema) {
		scanSQLStatementForSchema(col, relPath, baseLine, s, lines)
	}
}

// --- SQL scanner ---

var (
	reSQLPartialUniqueIdx = regexp.MustCompile(`(?is)\bCREATE\s+UNIQUE\s+INDEX\b[^;]*?\bWHERE\b`)
	reSQLUniqueIdx        = regexp.MustCompile(`(?is)\bCREATE\s+UNIQUE\s+INDEX\b`)
	reSQLCheckConstraint  = regexp.MustCompile(`(?is)\bCHECK\s*\(`)
	reSQLUniqueConstraint = regexp.MustCompile(`(?is)\bUNIQUE\b`)
	reSQLForeignKey       = regexp.MustCompile(`(?is)\bFOREIGN\s+KEY\b|\bREFERENCES\s+[A-Za-z_"` + "`" + `]`)
	reSQLExcludeUsing     = regexp.MustCompile(`(?is)\bEXCLUDE\s+USING\b`)
	reSQLCreateEnum       = regexp.MustCompile(`(?is)\bCREATE\s+TYPE\s+([A-Za-z_"][\w."]*)\s+AS\s+ENUM\b`)
	reSQLStateColumn      = regexp.MustCompile(`(?im)^\s*"?(?:status|state|phase|stage|lifecycle_state)"?\s+(?:TEXT|VARCHAR|INT|INTEGER|SMALLINT|[A-Z_]+)\b`)
)

func scanSQLRules(col *ruleCollector, relPath, src string) {
	lines := splitLines(src)
	if col.wants(RuleKindDocs) {
		for idx, raw := range lines {
			if pos := strings.Index(raw, "--"); pos >= 0 {
				comment := strings.TrimSpace(raw[pos+2:])
				if m := rePromisePhrase.FindString(comment); m != "" {
					col.add(RuleKindDocs, relPath, idx+1, ConfidenceMedium,
						fmt.Sprintf("Documented SQL promise (%s)", strings.ToLower(m)),
						raw,
						"Encode documented promise as a Kavach invariant",
					)
				}
			}
		}
	}

	cleaned := stripSQLCommentsPreserveLines(src)
	stmts := splitSQLStatementsWithLines(cleaned)

	for _, st := range stmts {
		if col.wants(RuleKindSchema) {
			scanSQLStatementForSchema(col, relPath, st.startLine, st.text, lines)
		}
		if col.wants(RuleKindState) {
			if m := reSQLCreateEnum.FindStringSubmatch(st.text); m != nil {
				col.add(RuleKindState, relPath, st.startLine, ConfidenceHigh,
					fmt.Sprintf("SQL enum type %s", m[1]),
					lineAt(lines, st.startLine),
					fmt.Sprintf("Enforce valid enum values and transitions for %s", m[1]),
				)
			}
		}
		if col.wants(RuleKindWrites) {
			if reSQLOnConflict.MatchString(st.text) {
				ln := findPatternLine(st.text, st.startLine, reSQLOnConflict)
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/idempotent write",
					lineAt(lines, ln),
					"Verify ON CONFLICT behavior preserves state on retries",
				)
			}
			if reSQLForUpdate.MatchString(st.text) {
				ln := findPatternLine(st.text, st.startLine, reSQLForUpdate)
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL FOR UPDATE locking read",
					lineAt(lines, ln),
					"Verify transactional lock prevents lost updates",
				)
			}
			if reSQLWriteDML.MatchString(st.text) {
				ln := findPatternLine(st.text, st.startLine, reSQLWriteDML)
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"SQL write statement",
					lineAt(lines, ln),
					"Verify write operation under duplicate delivery and partial failure",
				)
			}
		}
		if col.wants(RuleKindClock) {
			stmtLines := splitLines(st.text)
			for i, l := range stmtLines {
				ln := st.startLine + i
				if !reSQLNowFn.MatchString(l) || reSQLAuditSetNow.MatchString(l) {
					continue
				}
				if reSQLNowCompare.MatchString(l) || reSQLNowInterval.MatchString(l) || reClockContextName.MatchString(l) {
					col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
						"SQL wall-clock NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic",
						lineAt(lines, ln),
						"Replace SQL NOW() comparison with explicit deterministic timestamp parameter",
					)
				}
			}
		}
	}

	if col.wants(RuleKindState) {
		cleanedLines := splitLines(cleaned)
		for i, l := range cleanedLines {
			if reSQLStateColumn.MatchString(l) {
				col.add(RuleKindState, relPath, i+1, ConfidenceMedium,
					"SQL status/state column definition",
					lineAt(lines, i+1),
					"Enforce valid state column transitions in Kavach contract/invariants",
				)
			}
		}
	}
}

func scanSQLStatementForSchema(col *ruleCollector, relPath string, startLine int, stmt string, origLines []string) {
	if reSQLPartialUniqueIdx.MatchString(stmt) {
		col.add(RuleKindSchema, relPath, startLine, ConfidenceHigh,
			"SQL partial unique index (CREATE UNIQUE INDEX ... WHERE)",
			lineAt(origLines, startLine),
			"Enforce conditional uniqueness invariant matching partial index WHERE predicate",
		)
	} else if reSQLUniqueIdx.MatchString(stmt) {
		col.add(RuleKindSchema, relPath, startLine, ConfidenceHigh,
			"SQL unique index (CREATE UNIQUE INDEX)",
			lineAt(origLines, startLine),
			"Enforce uniqueness invariant under concurrent writes and retries",
		)
	}
	if reSQLExcludeUsing.MatchString(stmt) {
		ln := findPatternLine(stmt, startLine, reSQLExcludeUsing)
		col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
			"SQL exclusion constraint (EXCLUDE USING)",
			lineAt(origLines, ln),
			"Enforce non-overlapping interval/resource invariant",
		)
	}

	// Scan individual lines within the statement for CHECK, inline UNIQUE, FOREIGN KEY.
	for i, l := range splitLines(stmt) {
		ln := startLine + i
		if reSQLCheckConstraint.MatchString(l) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"SQL CHECK constraint",
				lineAt(origLines, ln),
				"Verify CHECK predicate holds after every event/mutation",
			)
		}
		if reSQLUniqueConstraint.MatchString(l) && !reSQLUniqueIdx.MatchString(l) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"SQL UNIQUE constraint",
				lineAt(origLines, ln),
				"Verify uniqueness invariant and duplicate-key conflict handling",
			)
		}
		if reSQLForeignKey.MatchString(l) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
				"SQL foreign key / REFERENCES constraint",
				lineAt(origLines, ln),
				"Verify referential integrity across inserts, updates, and deletes",
			)
		}
	}
}

type sqlStmt struct {
	startLine int
	text      string
}

func splitSQLStatementsWithLines(src string) []sqlStmt {
	var out []sqlStmt
	var b strings.Builder
	line := 1
	stmtStart := 1
	var quote byte
	hasNonSpace := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == '\n' {
				line++
			}
			if c == quote {
				if i+1 < len(src) && src[i+1] == quote {
					b.WriteByte(src[i+1])
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '\'' || c == '"' {
			if !hasNonSpace {
				stmtStart = line
				hasNonSpace = true
			}
			quote = c
			b.WriteByte(c)
			continue
		}
		if c == ';' {
			if txt := strings.TrimSpace(b.String()); txt != "" {
				out = append(out, sqlStmt{startLine: stmtStart, text: b.String()})
			}
			b.Reset()
			hasNonSpace = false
			stmtStart = line
			continue
		}
		if c == '\n' {
			line++
			if !hasNonSpace {
				continue
			}
		} else if c == ' ' || c == '\t' || c == '\r' {
			if !hasNonSpace {
				continue
			}
		} else if !hasNonSpace {
			stmtStart = line
			hasNonSpace = true
		}
		b.WriteByte(c)
	}
	if txt := strings.TrimSpace(b.String()); txt != "" {
		out = append(out, sqlStmt{startLine: stmtStart, text: b.String()})
	}
	return out
}

func stripSQLCommentsPreserveLines(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	n := len(src)
	var quote byte
	inLine := false
	inBlock := false
	for i := 0; i < n; i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlock {
			if c == '\n' {
				b.WriteByte('\n')
			} else if c == '*' && i+1 < n && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if quote != 0 {
			b.WriteByte(c)
			if c == quote {
				if i+1 < n && src[i+1] == quote {
					b.WriteByte(src[i+1])
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			b.WriteByte(c)
			continue
		}
		if c == '-' && i+1 < n && src[i+1] == '-' {
			inLine = true
			i++
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			inBlock = true
			i++
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func findPatternLine(block string, startLine int, re *regexp.Regexp) int {
	loc := re.FindStringIndex(block)
	if loc == nil {
		return startLine
	}
	return startLine + strings.Count(block[:loc[0]], "\n")
}

// --- TypeScript / JavaScript scanner ---

var (
	reTSWriteRoute      = regexp.MustCompile(`\b[A-Za-z_$][\w$.]*\.(post|put|patch|delete)\s*\(\s*['"](/[^'"]*)['"]`)
	reTSFastifyRouteObj = regexp.MustCompile(`\bmethod\s*:\s*['"](POST|PUT|PATCH|DELETE)['"]`)
	reTSNextWriteMethod = regexp.MustCompile(`\bexport\s+(?:async\s+)?(?:function|const)\s+(POST|PUT|PATCH|DELETE)\b`)
	reTSStatusConflict  = regexp.MustCompile(`(?:\.(?:status|code)\s*\(\s*(?:409|422)\s*\)|StatusCodes\.(?:CONFLICT|UNPROCESSABLE_ENTITY)|HttpStatus\.(?:CONFLICT|UNPROCESSABLE_ENTITY)|new\s+ConflictException\b)`)
	reTSPrismaWrite     = regexp.MustCompile(`\.\s*(?:create|createMany|update|updateMany|upsert|delete|deleteMany)\s*\(`)
	reTSRedisSetNX      = regexp.MustCompile(`\.(?:setnx|setNX|set)\s*\([^)]*['"]NX['"]|\bsetnx\s*\(`)

	reTSSchemaDecorator = regexp.MustCompile(`@(?:Unique|Check|ForeignKey|JoinColumn)\s*\(`)
	reTSUniqueProp      = regexp.MustCompile(`\bunique\s*:\s*true\b|\buniqueIndex\s*\(|\.unique\s*\(`)
	reTSZodBound        = regexp.MustCompile(`\.(?:nonnegative|positive|refine|superRefine)\s*\(`)

	reTSEnumState       = regexp.MustCompile(`\b(?:export\s+)?enum\s+([A-Za-z_$][\w$]*(?:Status|State|Phase|Stage|Lifecycle)[\w$]*)\b`)
	reTSTypeUnionState  = regexp.MustCompile(`\b(?:export\s+)?type\s+([A-Za-z_$][\w$]*(?:Status|State|Phase|Stage)[\w$]*)\s*=\s*['"][^'"]+['"]\s*\|`)
	reTSStateSwitch     = regexp.MustCompile(`\bswitch\s*\([^)]*\.(?:status|state|phase|stage)\b`)
	reTSTransitionIdent = regexp.MustCompile(`(?i)\b(?:valid|allowed)?_?transitions\b`)

	reTSLogLine     = regexp.MustCompile(`\b(?:console\.(?:log|info|warn|debug|error|trace)|logger\.(?:info|debug|warn|error|trace)|log\.(?:info|debug|warn|error))\s*\(`)
	reTSDateArith   = regexp.MustCompile(`(?:(?:Date\.now\s*\(\s*\)|new\s+Date\s*\(\s*\)\.getTime\s*\(\s*\))\s*(?:[+\-*/<>]=?|===?|!==?)|(?:[+\-*/<>]=?|===?|!==?)\s*(?:Date\.now\s*\(\s*\)|new\s+Date\s*\(\s*\)\.getTime\s*\(\s*\)))`)
	reTSNewDateCmp  = regexp.MustCompile(`(?:new\s+Date\s*\(\s*\)\s*(?:[<>]=?)|(?:[<>]=?)\s*new\s+Date\s*\(\s*\))`)
	reTSClockAssign = regexp.MustCompile(`(?i)\b(?:expir\w*|deadline|lease\w*|ttl|lock_?until|valid_?until|timeout)\b\s*[:=].*(?:Date\.now\s*\(|new\s+Date\s*\()`)

	reTSTestName     = regexp.MustCompile(`(?i)\b(?:it|test|describe)\s*\(\s*['"]([^'"]*(?:duplicate|conflict|idempoten|409|422|concurrent|race|reject|negative|never|fail|already|expired|lease|double)[^'"]*)['"]`)
	reTSTestNegative = regexp.MustCompile(`(?:\.toBe\s*\(\s*(?:409|422)\s*\)|\.toEqual\s*\(\s*(?:409|422)\s*\)|\.rejects\.toThrow|\.toThrow\b|\.toHaveBeenCalledTimes\s*\(\s*1\s*\))`)
)

func isTSTestPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	return strings.Contains(lower, ".test.") ||
		strings.Contains(lower, ".spec.") ||
		strings.Contains(lower, "/__tests__/") ||
		strings.HasPrefix(lower, "__tests__/")
}

func scanTSRules(col *ruleCollector, relPath, src string) {
	rawLines := splitLines(src)
	if isTSTestPath(relPath) {
		if col.wants(RuleKindTests) {
			for i, l := range rawLines {
				ln := i + 1
				if m := reTSTestName.FindStringSubmatch(l); m != nil {
					col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Negative/conflict test case %q", m[1]),
						l,
						"Promote negative test expectation into a Kavach invariant",
					)
				}
				if reTSTestNegative.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict test assertion",
						l,
						"Verify rejection/single-execution property holds across replay variants",
					)
				}
			}
		}
		return
	}

	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, rawLines, "//")
	}

	stripped := stripJSCommentsPreserveLines(src)
	lines := splitLines(stripped)

	for i, l := range lines {
		ln := i + 1
		orig := rawLines[i]

		if col.wants(RuleKindAPI) {
			if m := reTSWriteRoute.FindStringSubmatch(l); m != nil {
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s", strings.ToUpper(m[1]), m[2]),
					orig,
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]),
				)
			} else if m := reTSFastifyRouteObj.FindStringSubmatch(l); m != nil {
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s (Fastify route object)", m[1]),
					orig,
					fmt.Sprintf("Verify idempotency and conflict handling for %s route", m[1]),
				)
			} else if m := reTSNextWriteMethod.FindStringSubmatch(l); m != nil {
				route, ok := nextAppRoutePath(relPath)
				if !ok {
					route = relPath
				}
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Write Next.js route handler %s %s", m[1], route),
					orig,
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", m[1], route),
				)
			}
		}

		if col.wants(RuleKindWrites) {
			if reIdempotencyKey.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Idempotency key check/header",
					orig,
					"Verify duplicate requests with same idempotency key return cached outcome",
				)
			}
			if reTSStatusConflict.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conflict/validation rejection response (409/422)",
					orig,
					"Assert conflict rejection leaves state unchanged",
				)
			}
			if reTSRedisSetNX.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conditional Redis lock/write (SET NX / setnx)",
					orig,
					"Verify lock TTL and behavior under retry/timeout",
				)
			} else if reTSPrismaWrite.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"ORM write mutation",
					orig,
					"Verify write mutation handles duplicate delivery and unique conflicts",
				)
			}
			if reSQLOnConflict.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/dedup clause",
					orig,
					"Verify ON CONFLICT semantics under duplicate delivery",
				)
			} else if reSQLForUpdate.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL FOR UPDATE locking query",
					orig,
					"Verify row locking prevents lost updates",
				)
			} else if reSQLWriteDML.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"Embedded SQL write statement",
					orig,
					"Verify SQL write is idempotent or guarded against duplicate delivery",
				)
			}
		}

		if col.wants(RuleKindSchema) {
			if reTSSchemaDecorator.MatchString(l) || reTSUniqueProp.MatchString(l) || reTSZodBound.MatchString(l) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
					"TypeScript schema/model constraint or uniqueness rule",
					orig,
					"Enforce schema constraint as a continuous Kavach invariant",
				)
			}
		}

		if col.wants(RuleKindState) {
			if m := reTSEnumState.FindStringSubmatch(l); m != nil {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("State/status enum %s", m[1]),
					orig,
					fmt.Sprintf("Enforce valid transitions for %s", m[1]),
				)
			} else if m := reTSTypeUnionState.FindStringSubmatch(l); m != nil {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("State/status union type %s", m[1]),
					orig,
					fmt.Sprintf("Enforce valid transitions for %s", m[1]),
				)
			} else if reTSStateSwitch.MatchString(l) || reTSTransitionIdent.MatchString(l) {
				col.add(RuleKindState, relPath, ln, ConfidenceMedium,
					"State transition switch/table",
					orig,
					"Verify state transitions follow allowed transition graph",
				)
			}
		}

		if col.wants(RuleKindClock) && !reTSLogLine.MatchString(l) {
			if reTSDateArith.MatchString(l) || reTSNewDateCmp.MatchString(l) || reTSClockAssign.MatchString(l) {
				col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
					"Wall-clock Date.now()/new Date() arithmetic, comparison, or lease expiry",
					orig,
					"Inject deterministic clock instead of Date.now()/new Date() and test under backward NTP skew",
				)
			} else if hasEmbeddedSQLNowHazard(l) {
				col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
					"Embedded SQL NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic",
					orig,
					"Pass deterministic timestamp parameter instead of SQL NOW() comparison",
				)
			}
		}
	}
}

// --- Rust scanner ---

var (
	reRustAxumRoute     = regexp.MustCompile(`\.route\s*\(\s*"([^"]+)"\s*,\s*([^\n]+)`)
	reRustRoutingCall   = regexp.MustCompile(`\b(?:axum::routing|routing|web)::(post|put|patch|delete)\b`)
	reRustActixAttr     = regexp.MustCompile(`#\[\s*(post|put|patch|delete)\s*\(\s*"([^"]+)"`)
	reRustConflict      = regexp.MustCompile(`\b(?:StatusCode::CONFLICT|StatusCode::UNPROCESSABLE_ENTITY|409|422)\b`)
	reRustEnumState     = regexp.MustCompile(`\benum\s+([A-Za-z_][\w]*(?:Status|State|Phase|Stage|Lifecycle)[\w]*)\b`)
	reRustMatchState    = regexp.MustCompile(`\bmatch\s+[^\{]*\.(?:status|state|phase|stage)\b`)
	reRustSchemaAttr    = regexp.MustCompile(`#\[\s*(?:validate|diesel|sqlx)\b.*(?:unique|check|foreign_key|range|min)`)
	reRustLogMacro      = regexp.MustCompile(`\b(?:println|eprintln|print|eprint|tracing::(?:info|debug|warn|error|trace)|log::(?:info|debug|warn|error|trace))\s*!`)
	reRustSysTimeHazard = regexp.MustCompile(`\bSystemTime::now\s*\(\s*\).*(?:\.elapsed\s*\(|\.duration_since\s*\(|\.checked_(?:add|sub)\s*\(|UNIX_EPOCH|[<>]=?)|\b(?:expir\w*|deadline|lease\w*|ttl|lock\w*)\s*[:=].*(?:SystemTime::now|Utc::now|Local::now)\s*\(`)
	reRustChronoHazard  = regexp.MustCompile(`\b(?:Utc|Local)::now\s*\(\s*\).*(?:[+\-<>]=?|signed_duration_since)|\b(?:[+\-<>]=?)\s*(?:Utc|Local)::now\s*\(\s*\)`)
	reRustTestAttr      = regexp.MustCompile(`#\[\s*(?:tokio::)?test\b`)
	reRustCfgTest       = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	reRustFnDecl        = regexp.MustCompile(`\bfn\s+([A-Za-z_][\w]*)\s*\(`)
	reRustTestNegAssert = regexp.MustCompile(`(?:\.is_err\s*\(\s*\)|should_panic|StatusCode::CONFLICT|StatusCode::UNPROCESSABLE_ENTITY|\b409\b|\b422\b)`)
)

func isRustTestPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	return strings.HasSuffix(lower, "_test.rs") ||
		strings.Contains(lower, "/tests/") ||
		strings.HasPrefix(lower, "tests/")
}

func scanRustRules(col *ruleCollector, relPath, src string) {
	rawLines := splitLines(src)
	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, rawLines, "//")
	}
	stripped := stripJSCommentsPreserveLines(src)
	lines := splitLines(stripped)

	inTestFile := isRustTestPath(relPath)
	cfgTestDepth := -1
	testFnPending := false
	testFnDepth := -1
	braceDepth := 0

	for i, l := range lines {
		ln := i + 1
		orig := rawLines[i]

		if reRustCfgTest.MatchString(l) && cfgTestDepth < 0 {
			cfgTestDepth = braceDepth
		}
		if reRustTestAttr.MatchString(l) {
			testFnPending = true
		}

		isTestLine := inTestFile || cfgTestDepth >= 0 || testFnDepth >= 0

		if isTestLine {
			if col.wants(RuleKindTests) {
				if testFnPending {
					if m := reRustFnDecl.FindStringSubmatch(l); m != nil {
						if goTestNegativeName.MatchString(m[1]) {
							col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
								fmt.Sprintf("Negative/conflict Rust test %s", m[1]),
								orig,
								fmt.Sprintf("Promote scenario from %s into a Kavach invariant", m[1]),
							)
						}
					}
				}
				if reRustTestNegAssert.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict Rust test assertion",
						orig,
						"Verify rejection/conflict invariant holds across replay variants",
					)
				}
			}
		} else {
			if col.wants(RuleKindAPI) {
				if m := reRustAxumRoute.FindStringSubmatch(l); m != nil {
					for _, hm := range regexp.MustCompile(`\b(post|put|patch|delete)\s*\(`).FindAllStringSubmatch(m[2], -1) {
						col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("Write HTTP route %s %s (axum)", strings.ToUpper(hm[1]), m[1]),
							orig,
							fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(hm[1]), m[1]),
						)
					}
				} else if m := reRustActixAttr.FindStringSubmatch(l); m != nil {
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s (actix)", strings.ToUpper(m[1]), m[2]),
						orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]),
					)
				} else if m := reRustRoutingCall.FindStringSubmatch(l); m != nil {
					col.add(RuleKindAPI, relPath, ln, ConfidenceMedium,
						fmt.Sprintf("Write HTTP routing handler (%s)", strings.ToUpper(m[1])),
						orig,
						"Verify idempotency and conflict handling on mutating route",
					)
				}
			}

			if col.wants(RuleKindWrites) {
				if reIdempotencyKey.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"Idempotency key check",
						orig,
						"Verify duplicate requests with same idempotency key return cached outcome",
					)
				}
				if reRustConflict.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"Conflict/validation rejection response (409/422)",
						orig,
						"Assert conflict rejection leaves state unchanged",
					)
				}
				if reSQLOnConflict.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"SQL ON CONFLICT upsert/dedup clause",
						orig,
						"Verify ON CONFLICT semantics under duplicate delivery",
					)
				} else if reSQLForUpdate.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"SQL FOR UPDATE locking query",
						orig,
						"Verify row locking prevents lost updates",
					)
				} else if reSQLWriteDML.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
						"Embedded SQL write statement",
						orig,
						"Verify write statement is idempotent or guarded against retries",
					)
				}
			}

			if col.wants(RuleKindState) {
				if m := reRustEnumState.FindStringSubmatch(l); m != nil {
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status enum %s", m[1]),
						orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]),
					)
				} else if reRustMatchState.MatchString(l) {
					col.add(RuleKindState, relPath, ln, ConfidenceMedium,
						"State match/transition dispatch",
						orig,
						"Verify state match covers all transitions safely",
					)
				}
			}

			if col.wants(RuleKindSchema) && reRustSchemaAttr.MatchString(l) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
					"Rust model schema/validation attribute",
					orig,
					"Enforce schema constraint as a Kavach invariant",
				)
			}

			if col.wants(RuleKindClock) && !reRustLogMacro.MatchString(l) {
				if reRustSysTimeHazard.MatchString(l) || reRustChronoHazard.MatchString(l) {
					col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
						"Wall-clock SystemTime::now()/Utc::now() elapsed, expiry, or ordering hazard",
						orig,
						"Replace wall-clock arithmetic with injected deterministic clock or handle SystemTimeError",
					)
				} else if hasEmbeddedSQLNowHazard(l) {
					col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
						"Embedded SQL NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic",
						orig,
						"Pass deterministic timestamp parameter instead of SQL NOW() comparison",
					)
				}
			}
		}

		// Update brace depth after evaluating line.
		opens := strings.Count(l, "{")
		closes := strings.Count(l, "}")
		if testFnPending && opens > 0 && testFnDepth < 0 {
			testFnDepth = braceDepth
			testFnPending = false
		}
		braceDepth += opens - closes
		if cfgTestDepth >= 0 && braceDepth <= cfgTestDepth && closes > 0 {
			cfgTestDepth = -1
		}
		if testFnDepth >= 0 && braceDepth <= testFnDepth && closes > 0 {
			testFnDepth = -1
		}
	}
}

// --- Python scanner ---

var (
	rePyFastAPIRoute = regexp.MustCompile(`@[A-Za-z_][\w.]*\.(post|put|patch|delete)\s*\(\s*['"]([^'"]+)['"]`)
	rePyFlaskRoute   = regexp.MustCompile(`@[A-Za-z_][\w.]*\.route\s*\(\s*['"]([^'"]+)['"][^\n]*methods\s*=\s*\[([^\]]+)\]`)
	rePyConflict     = regexp.MustCompile(`\b(?:HTTP_409_CONFLICT|HTTP_422_UNPROCESSABLE_ENTITY|status_code\s*=\s*(?:409|422)|abort\s*\(\s*(?:409|422)\s*\))`)
	rePySchema       = regexp.MustCompile(`\b(?:UniqueConstraint|CheckConstraint|ForeignKey)\s*\(|\bunique\s*=\s*True\b`)
	rePyEnumState    = regexp.MustCompile(`\bclass\s+([A-Za-z_][\w]*(?:Status|State|Phase|Stage|Lifecycle)[\w]*)\s*\([^)]*(?:Enum|Choices)`)
	rePyLogLine      = regexp.MustCompile(`\b(?:print|logging\.\w+|logger\.\w+)\s*\(`)
	rePyClockHazard  = regexp.MustCompile(`(?:(?:time\.time|datetime\.now|datetime\.utcnow)\s*\([^)]*\)\s*(?:[+\-*/<>]=?|==|!=|\.total_seconds)|(?:[+\-*/<>]=?|==|!=)\s*(?:time\.time|datetime\.now|datetime\.utcnow)\s*\([^)]*\)|\b(?:expir\w*|deadline|lease\w*|ttl|lock\w*)\s*=\s*.*(?:time\.time|datetime\.now|datetime\.utcnow)\s*\()`)
	rePyTestDef      = regexp.MustCompile(`^\s*(?:async\s+)?def\s+(test_[A-Za-z0-9_]+)\s*\(`)
	rePyTestNegative = regexp.MustCompile(`(?:pytest\.raises|assertRaises|status_code\s*==\s*(?:409|422))`)
)

func isPythonTestPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	base := filepath.Base(lower)
	return strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.Contains(lower, "/tests/") ||
		strings.HasPrefix(lower, "tests/")
}

func scanPythonRules(col *ruleCollector, relPath, src string) {
	lines := splitLines(src)
	if isPythonTestPath(relPath) {
		if col.wants(RuleKindTests) {
			for i, l := range lines {
				ln := i + 1
				if m := rePyTestDef.FindStringSubmatch(l); m != nil && goTestNegativeName.MatchString(m[1]) {
					col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Negative/conflict Python test %s", m[1]),
						l,
						fmt.Sprintf("Promote scenario from %s into a Kavach invariant", m[1]),
					)
				}
				if rePyTestNegative.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict Python test assertion",
						l,
						"Verify rejection invariant holds across replay variants",
					)
				}
			}
		}
		return
	}

	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, lines, "#")
	}

	for i, orig := range lines {
		ln := i + 1
		code := stripPythonLineComment(orig)
		if strings.TrimSpace(code) == "" {
			continue
		}

		if col.wants(RuleKindAPI) {
			if m := rePyFastAPIRoute.FindStringSubmatch(code); m != nil {
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s", strings.ToUpper(m[1]), m[2]),
					orig,
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]),
				)
			} else if m := rePyFlaskRoute.FindStringSubmatch(code); m != nil {
				for _, hm := range regexp.MustCompile(`['"](POST|PUT|PATCH|DELETE)['"]`).FindAllStringSubmatch(strings.ToUpper(m[2]), -1) {
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s (Flask)", hm[1], m[1]),
						orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", hm[1], m[1]),
					)
				}
			}
		}

		if col.wants(RuleKindWrites) {
			if reIdempotencyKey.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Idempotency key check",
					orig,
					"Verify duplicate requests with same idempotency key return cached outcome",
				)
			}
			if rePyConflict.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conflict/validation rejection response (409/422)",
					orig,
					"Assert conflict rejection leaves state unchanged",
				)
			}
			if strings.Contains(code, "with_for_update") || reSQLForUpdate.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Pessimistic row lock (FOR UPDATE / with_for_update)",
					orig,
					"Verify row locking prevents lost updates",
				)
			} else if reSQLOnConflict.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/dedup clause",
					orig,
					"Verify ON CONFLICT semantics under duplicate delivery",
				)
			} else if reSQLWriteDML.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"SQL write statement",
					orig,
					"Verify write statement handles duplicate delivery",
				)
			}
		}

		if col.wants(RuleKindSchema) && rePySchema.MatchString(code) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"Python model constraint (UniqueConstraint/CheckConstraint/ForeignKey)",
				orig,
				"Enforce schema constraint as a Kavach invariant",
			)
		}

		if col.wants(RuleKindState) {
			if m := rePyEnumState.FindStringSubmatch(code); m != nil {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("State/status enum %s", m[1]),
					orig,
					fmt.Sprintf("Enforce valid transitions for %s", m[1]),
				)
			} else if reTSTransitionIdent.MatchString(code) {
				col.add(RuleKindState, relPath, ln, ConfidenceMedium,
					"State transition mapping",
					orig,
					"Verify runtime transitions follow allowed transition table",
				)
			}
		}

		if col.wants(RuleKindClock) && !rePyLogLine.MatchString(code) {
			if rePyClockHazard.MatchString(code) {
				col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
					"Wall-clock time.time()/datetime.now() arithmetic, comparison, or lease expiry",
					orig,
					"Inject deterministic clock instead of time.time()/datetime.now() and test under NTP skew",
				)
			} else if hasEmbeddedSQLNowHazard(code) {
				col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
					"Embedded SQL NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic",
					orig,
					"Pass deterministic timestamp parameter instead of SQL NOW() comparison",
				)
			}
		}
	}
}

func stripPythonLineComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' {
			return line[:i]
		}
	}
	return line
}

// --- Ruby scanner (for model validations like validates ... uniqueness) ---

var (
	reRubyValidatesUnique = regexp.MustCompile(`\bvalidates(?:_uniqueness_of|\s+[^\n]*\buniqueness\s*:)`)
	reRubyEnumState       = regexp.MustCompile(`\benum\s+:?(?:status|state|phase)\b|\baasm\b`)
	reRubyClockHazard     = regexp.MustCompile(`(?:Time\.(?:now|current).*[+\-<>]=?|[+\-<>]=?\s*Time\.(?:now|current))`)
)

func scanRubyRules(col *ruleCollector, relPath, src string) {
	lines := splitLines(src)
	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, lines, "#")
	}
	for i, orig := range lines {
		ln := i + 1
		trimmed := strings.TrimSpace(orig)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if col.wants(RuleKindSchema) && reRubyValidatesUnique.MatchString(orig) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"ActiveRecord uniqueness validation",
				orig,
				"Enforce uniqueness invariant in DB and verify concurrent duplicate requests",
			)
		}
		if col.wants(RuleKindState) && reRubyEnumState.MatchString(orig) {
			col.add(RuleKindState, relPath, ln, ConfidenceHigh,
				"Ruby/Rails state enum or state machine",
				orig,
				"Enforce valid state transitions",
			)
		}
		if col.wants(RuleKindClock) && reRubyClockHazard.MatchString(orig) {
			col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
				"Wall-clock Time.now/Time.current arithmetic or comparison",
				orig,
				"Inject deterministic clock and test under backward NTP skew",
			)
		}
	}
}

// --- OpenAPI scanner (YAML & JSON) ---

func looksLikeOpenAPI(src string) bool {
	head := src
	if len(head) > 4096 {
		head = head[:4096]
	}
	return strings.Contains(head, "openapi:") ||
		strings.Contains(head, "\"openapi\"") ||
		strings.Contains(head, "swagger:") ||
		strings.Contains(head, "\"swagger\"")
}

var (
	reYAMLPathsKey      = regexp.MustCompile(`^paths\s*:`)
	reYAMLComponentsKey = regexp.MustCompile(`^components\s*:`)
	reYAMLPathEntry     = regexp.MustCompile(`^(\s+)['"]?(/[^'":\s]+)['"]?\s*:`)
	reYAMLHTTPMethod    = regexp.MustCompile(`^(\s+)(post|put|patch|delete|get|head|options)\s*:`)
	reYAMLRespConflict  = regexp.MustCompile(`^(\s+)['"]?(409|422)['"]?\s*:`)
	reYAMLDesc          = regexp.MustCompile(`^\s+(?:description|summary)\s*:\s*(.+)$`)
	reYAMLUniqueItems   = regexp.MustCompile(`^\s+uniqueItems\s*:\s*true\b`)
	reYAMLStateProp     = regexp.MustCompile(`^\s+(?:status|state|phase)\s*:`)
)

func scanOpenAPIYAMLRules(col *ruleCollector, relPath, src string) {
	lines := splitLines(src)
	inPaths := false
	inComponents := false
	currentPath := ""
	pathIndent := -1
	currentMethod := ""
	methodIndent := -1
	inStateProp := false
	statePropIndent := -1

	for i, raw := range lines {
		ln := i + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))

		if indent == 0 {
			inPaths = reYAMLPathsKey.MatchString(trimmed)
			inComponents = reYAMLComponentsKey.MatchString(trimmed)
			currentPath = ""
			currentMethod = ""
			inStateProp = false
			continue
		}

		if col.wants(RuleKindDocs) {
			if m := reYAMLDesc.FindStringSubmatch(raw); m != nil {
				if pm := rePromisePhrase.FindString(m[1]); pm != "" {
					col.add(RuleKindDocs, relPath, ln, ConfidenceMedium,
						fmt.Sprintf("OpenAPI promise (%s)", strings.ToLower(pm)),
						raw,
						"Encode OpenAPI promise as an executable Kavach invariant",
					)
				}
			}
		}

		if inPaths {
			if m := reYAMLPathEntry.FindStringSubmatch(raw); m != nil {
				pathIndent = len(m[1])
				currentPath = m[2]
				currentMethod = ""
				methodIndent = -1
				continue
			}
			if pathIndent >= 0 && indent <= pathIndent {
				currentPath = ""
				currentMethod = ""
			}
			if currentPath != "" {
				if m := reYAMLHTTPMethod.FindStringSubmatch(raw); m != nil {
					methodIndent = len(m[1])
					currentMethod = strings.ToUpper(m[2])
					if currentMethod == "POST" || currentMethod == "PUT" || currentMethod == "PATCH" || currentMethod == "DELETE" {
						col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("OpenAPI write route %s %s", currentMethod, currentPath),
							raw,
							fmt.Sprintf("Verify idempotency and conflict handling for %s %s", currentMethod, currentPath),
						)
					}
					continue
				}
				if methodIndent >= 0 && indent <= methodIndent {
					currentMethod = ""
				}
				if col.wants(RuleKindWrites) {
					if m := reYAMLRespConflict.FindStringSubmatch(raw); m != nil {
						target := currentPath
						if currentMethod != "" {
							target = currentMethod + " " + currentPath
						}
						col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("OpenAPI conflict/validation response %s on %s", m[2], target),
							raw,
							fmt.Sprintf("Assert %s response on %s leaves state unchanged", m[2], target),
						)
					}
					if reIdempotencyKey.MatchString(raw) {
						col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("OpenAPI idempotency header on %s %s", currentMethod, currentPath),
							raw,
							"Verify idempotency key deduplicates retries",
						)
					}
				}
			}
		}

		if inComponents {
			if reYAMLStateProp.MatchString(raw) {
				inStateProp = true
				statePropIndent = indent
			} else if inStateProp && indent <= statePropIndent {
				inStateProp = false
			}
			if inStateProp && col.wants(RuleKindState) && strings.HasPrefix(trimmed, "enum:") {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					"OpenAPI state/status enum schema",
					raw,
					"Enforce valid state enum values and transitions",
				)
			}
			if col.wants(RuleKindSchema) && reYAMLUniqueItems.MatchString(raw) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
					"OpenAPI uniqueItems schema constraint",
					raw,
					"Verify collection uniqueness invariant",
				)
			}
			if col.wants(RuleKindWrites) && reIdempotencyKey.MatchString(raw) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"OpenAPI idempotency header parameter",
					raw,
					"Verify idempotency key deduplicates retries",
				)
			}
		}
	}
}

func scanOpenAPIJSONRules(col *ruleCollector, relPath, src string) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(src), &doc); err != nil {
		return
	}
	lines := splitLines(src)

	if paths, ok := doc["paths"].(map[string]any); ok {
		pathNames := make([]string, 0, len(paths))
		for p := range paths {
			pathNames = append(pathNames, p)
		}
		sort.Strings(pathNames)

		for _, p := range pathNames {
			pathObj, ok := paths[p].(map[string]any)
			if !ok {
				continue
			}
			pathLine := findJSONKeyLine(lines, p, 1)
			for _, m := range []string{"post", "put", "patch", "delete"} {
				op, ok := pathObj[m].(map[string]any)
				if !ok {
					continue
				}
				upper := strings.ToUpper(m)
				opLine := findJSONKeyLine(lines, m, pathLine)
				col.add(RuleKindAPI, relPath, opLine, ConfidenceHigh,
					fmt.Sprintf("OpenAPI write route %s %s", upper, p),
					lineAt(lines, opLine),
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", upper, p),
				)
				if resps, ok := op["responses"].(map[string]any); ok {
					for _, code := range []string{"409", "422"} {
						if _, hasCode := resps[code]; hasCode {
							codeLine := findJSONKeyLine(lines, code, opLine)
							col.add(RuleKindWrites, relPath, codeLine, ConfidenceHigh,
								fmt.Sprintf("OpenAPI conflict/validation response %s on %s %s", code, upper, p),
								lineAt(lines, codeLine),
								fmt.Sprintf("Assert %s response on %s %s leaves state unchanged", code, upper, p),
							)
						}
					}
				}
				if col.wants(RuleKindWrites) {
					if params, ok := op["parameters"].([]any); ok {
						for _, rawParam := range params {
							if pm, ok := rawParam.(map[string]any); ok {
								if name, ok := pm["name"].(string); ok && reIdempotencyKey.MatchString(name) {
									kLine := findJSONKeyLine(lines, name, opLine)
									col.add(RuleKindWrites, relPath, kLine, ConfidenceHigh,
										fmt.Sprintf("OpenAPI idempotency header %s on %s %s", name, upper, p),
										lineAt(lines, kLine),
										"Verify idempotency key deduplicates retries",
									)
								}
							}
						}
					}
				}
				if col.wants(RuleKindDocs) {
					for _, field := range []string{"summary", "description"} {
						if txt, ok := op[field].(string); ok {
							if pm := rePromisePhrase.FindString(txt); pm != "" {
								dLine := findJSONKeyLine(lines, field, opLine)
								col.add(RuleKindDocs, relPath, dLine, ConfidenceMedium,
									fmt.Sprintf("OpenAPI promise (%s)", strings.ToLower(pm)),
									txt,
									"Encode OpenAPI promise as an executable Kavach invariant",
								)
							}
						}
					}
				}
			}
		}
	}
}

func findJSONKeyLine(lines []string, key string, startLine int) int {
	needle := `"` + key + `"`
	if startLine < 1 {
		startLine = 1
	}
	for i := startLine - 1; i < len(lines); i++ {
		if strings.Contains(lines[i], needle) {
			return i + 1
		}
	}
	return startLine
}

// --- Protobuf scanner ---

var (
	reProtoService = regexp.MustCompile(`^\s*service\s+([A-Za-z_][\w]*)\s*\{`)
	reProtoRPC     = regexp.MustCompile(`^\s*rpc\s+([A-Za-z_][\w]*)\s*\(([^)]+)\)\s*returns\s*\(([^)]+)\)`)
	reProtoEnum    = regexp.MustCompile(`^\s*enum\s+([A-Za-z_][\w]*(?:Status|State|Phase|Stage)[\w]*)\s*\{`)
)

func scanProtoRules(col *ruleCollector, relPath, src string) {
	lines := splitLines(src)
	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, lines, "//")
	}
	currentService := ""
	for i, raw := range lines {
		ln := i + 1
		code := raw
		if pos := strings.Index(code, "//"); pos >= 0 {
			code = code[:pos]
		}
		if m := reProtoService.FindStringSubmatch(code); m != nil {
			currentService = m[1]
		}
		if col.wants(RuleKindAPI) {
			if m := reProtoRPC.FindStringSubmatch(code); m != nil {
				svcPrefix := ""
				if currentService != "" {
					svcPrefix = currentService + "."
				}
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("gRPC endpoint %s%s(%s) -> %s", svcPrefix, m[1], strings.TrimSpace(m[2]), strings.TrimSpace(m[3])),
					raw,
					fmt.Sprintf("Verify idempotency and failure handling for RPC %s%s", svcPrefix, m[1]),
				)
			}
		}
		if col.wants(RuleKindState) {
			if m := reProtoEnum.FindStringSubmatch(code); m != nil {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Protobuf state/status enum %s", m[1]),
					raw,
					fmt.Sprintf("Enforce valid transitions for %s", m[1]),
				)
			}
		}
	}
}

// --- Markdown & Comment Docs scanners ---

func scanMarkdownRules(col *ruleCollector, relPath, src string) {
	if !col.wants(RuleKindDocs) {
		return
	}
	lines := splitLines(src)
	inCodeBlock := false
	for i, raw := range lines {
		ln := i + 1
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock || trimmed == "" || trimmed == "---" {
			continue
		}
		if m := rePromisePhrase.FindString(trimmed); m != "" {
			col.add(RuleKindDocs, relPath, ln, ConfidenceHigh,
				fmt.Sprintf("Documented promise (%s): %s", strings.ToLower(m), cleanQuote(trimmed)),
				trimmed,
				"Encode documented promise as an executable Kavach invariant",
			)
		}
	}
}

func scanCommentDocs(col *ruleCollector, relPath string, lines []string, prefix string) {
	for i, raw := range lines {
		ln := i + 1
		idx := strings.Index(raw, prefix)
		if idx < 0 {
			continue
		}
		comment := strings.TrimSpace(raw[idx+len(prefix):])
		if m := rePromisePhrase.FindString(comment); m != "" {
			col.add(RuleKindDocs, relPath, ln, ConfidenceMedium,
				fmt.Sprintf("Documented code promise (%s): %s", strings.ToLower(m), cleanQuote(comment)),
				raw,
				"Encode documented promise as an executable Kavach invariant",
			)
		}
	}
}
