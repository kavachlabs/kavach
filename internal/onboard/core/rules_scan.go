package core

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Supported rule-scan finding kinds.
const (
	RuleKindSchema    = "schema"
	RuleKindState     = "state"
	RuleKindAPI       = "api"
	RuleKindWrites    = "writes"
	RuleKindDocs      = "docs"
	RuleKindTests     = "tests"
	RuleKindClock     = "clock"
	RuleKindTransport = "transport"
	RuleKindAll       = "all"
)

// Stable rule IDs for targeted static hazard rules.
const (
	RuleIDCommitWithoutCursorRewind   = "commit_without_cursor_rewind"
	RuleIDAsyncEmitBeforeFallibleCall = "async_emit_before_fallible_call"
	RuleIDWallClockExpiryCondition    = "wall_clock_expiry_condition"
	RuleIDBatchFramingEquivalence     = "batch_framing_equivalence"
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
	RuleKindTransport,
}

// RuleFinding describes a single static promise, schema/state rule, write route,
// conflict/test signal, wall-clock hazard, or transport consumer hazard
// discovered in a repository.
type RuleFinding struct {
	Kind          string `json:"kind"`
	RuleID        string `json:"rule_id,omitempty"`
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
	rep, err := ScanRulesFS(os.DirFS(absDir), kinds)
	if err != nil {
		return nil, err
	}
	rep.Dir = absDir
	return rep, nil
}

// ScanRulesFS scans fsys for static invariants, promises, write routes, state
// machines, schema constraints, negative tests, and wall-clock hazards.
// When kinds is empty or contains "all", all supported kinds are enabled.
func ScanRulesFS(fsys fs.FS, kinds []string) (*RulesScanReport, error) {
	start := time.Now()
	if fsys == nil {
		return nil, fmt.Errorf("nil filesystem")
	}

	active, activeList, err := parseRuleKinds(kinds)
	if err != nil {
		return nil, err
	}

	rep := &RulesScanReport{
		Dir:      ".",
		Kinds:    activeList,
		Counts:   map[string]int{},
		Findings: []RuleFinding{},
	}
	for _, k := range activeList {
		rep.Counts[k] = 0
	}

	col := newRuleCollector(active)
	transport := newTransportTracker()

	var files []string
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == "." {
				return walkErr
			}
			return nil
		}
		if d.IsDir() {
			if p != "." && (shouldSkipRulesDir(d.Name()) || (!col.wants(RuleKindTests) && isTestSuiteDirName(d.Name()))) {
				return fs.SkipDir
			}
			return nil
		}
		if isRuleScannableFile(d.Name()) {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)

	for _, rel := range files {
		lowerName := strings.ToLower(path.Base(rel))
		ext := strings.ToLower(path.Ext(lowerName))

		if isRulesTestHelperFile(lowerName, ext) || isTestFixturePath(rel) {
			continue
		}

		isTestFile := (ext == ".go" && strings.HasSuffix(lowerName, "_test.go")) ||
			(isTSRuleFile(lowerName) && isTSTestPath(rel)) ||
			(ext == ".py" && isPythonTestPath(rel)) ||
			(ext == ".rs" && isRustTestPath(rel))

		if pathHasTestSuiteDir(rel) {
			if !col.wants(RuleKindTests) || !isTestFile {
				continue
			}
		} else if !col.wants(RuleKindTests) && isTestFile {
			continue
		}

		if (ext == ".md" || ext == ".mdx") && !col.wants(RuleKindDocs) {
			continue
		}
		if ext == ".json" {
			switch lowerName {
			case "package.json", "package-lock.json", "tsconfig.json", "jsconfig.json", "renovate.json", "turbo.json":
				continue
			}
		}
		if (ext == ".yaml" || ext == ".yml") && (lowerName == "pnpm-lock.yaml" || lowerName == "docker-compose.yaml" || lowerName == "docker-compose.yml") {
			continue
		}

		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped unreadable file %s: %v", rel, err))
			continue
		}
		src := string(raw)

		switch {
		case ext == ".go":
			if isGeneratedGoSource(src) {
				continue
			}
			rep.FilesScanned++
			if warn := scanGoRules(col, transport, rel, rel, src); warn != "" {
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

	if col.wants(RuleKindTransport) {
		transport.finalize(col)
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
			return nil, nil, fmt.Errorf("unknown rule scan kind %q (valid: schema, state, api, writes, docs, tests, clock, transport, all)", raw)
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
	switch strings.ToLower(name) {
	case ".git", "node_modules", "vendor", "dist", "build", "target", ".kavach",
		".next", ".nuxt", "__pycache__", ".venv", "venv", ".mypy_cache", ".pytest_cache",
		"testdata", "coverage", "__mocks__", "__snapshots__":
		return true
	}
	// Keep pure test-suite directories ("test", "tests", "__tests__") walkable
	// so ScanRulesFS can harvest RuleKindTests cases when requested, while
	// excluding all test-helper/mock/fixture/e2e directories unconditionally.
	if isTestHelperDirName(name) && !isTestSuiteDirName(name) {
		return true
	}
	return false
}

func pathHasTestSuiteDir(relPath string) bool {
	dir := path.Dir(path.Clean(strings.ReplaceAll(relPath, "\\", "/")))
	if dir == "." || dir == "" {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		if isTestSuiteDirName(seg) {
			return true
		}
	}
	return false
}

func isRulesTestHelperFile(lowerName, ext string) bool {
	if ext == ".go" {
		return strings.HasPrefix(lowerName, "test_") ||
			strings.HasSuffix(lowerName, "_mock.go") ||
			strings.HasPrefix(lowerName, "mock_") ||
			strings.HasSuffix(lowerName, "_fake.go") ||
			strings.HasPrefix(lowerName, "fake_")
	}
	if isTSRuleFile(lowerName) {
		stem := strings.TrimSuffix(lowerName, ext)
		return strings.Contains(lowerName, ".mock.") ||
			strings.Contains(lowerName, ".fake.") ||
			strings.HasPrefix(lowerName, "test_") ||
			strings.HasPrefix(lowerName, "mock_") ||
			strings.HasPrefix(lowerName, "fake_") ||
			strings.HasSuffix(stem, "_mock") ||
			strings.HasSuffix(stem, "_fake")
	}
	return false
}

func isTestFixturePath(relPath string) bool {
	norm := strings.ToLower(path.Clean(strings.ReplaceAll(relPath, "\\", "/")))
	for _, prefix := range []string{
		"rivermigrate/migration/commit_required/",
		"rivermigrate/migration/alternate/",
		"rivermigrate/migration/main/",
	} {
		if strings.HasPrefix(norm, prefix) || strings.Contains(norm, "/"+prefix) {
			return true
		}
	}
	return false
}

func isPlaceholderSQLIdentifier(ident string) bool {
	s := strings.TrimSpace(ident)
	if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.ToLower(strings.Trim(s, `"`+"`"+`'`))
	switch s {
	case "foo", "bar", "foobar", "baz", "qux", "quux", "example":
		return true
	}
	return strings.HasPrefix(s, "dummy") ||
		strings.HasPrefix(s, "test_") ||
		strings.HasSuffix(s, "_test")
}

func isTestOnlyStructName(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "testsignal") ||
		strings.Contains(lower, "testonly") ||
		strings.HasSuffix(lower, "testconfig") ||
		strings.HasSuffix(lower, "testopts")
}

func isNonStateGoFieldName(name string) bool {
	for _, suffix := range []string{"Mu", "Mutex", "Lock", "RWMutex", "Once", "WaitGroup", "Wg", "Cond"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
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
			typeStr := strings.ToLower(strings.TrimSpace(exprTypeString(expr)))
			if typeStr == "" {
				return false
			}
			switch typeStr {
			case "bool", "error", "any", "interface{}":
				return true
			case "context.context", "context.cancelfunc", "context.cancelcausefunc",
				"time.time", "time.duration":
				return true
			}
			if strings.HasPrefix(typeStr, "sync.") ||
				strings.HasPrefix(typeStr, "atomic.") ||
				strings.HasPrefix(typeStr, "testsignal.") ||
				strings.HasPrefix(typeStr, "testutil.") ||
				strings.HasPrefix(typeStr, "testing.") ||
				strings.HasPrefix(typeStr, "chan ") ||
				strings.HasPrefix(typeStr, "<-chan ") ||
				strings.HasPrefix(typeStr, "chan<- ") ||
				strings.HasPrefix(typeStr, "func(") {
				return true
			}
			return false
		}
	}
}

func isRuleScannableFile(name string) bool {
	lower := strings.ToLower(name)
	if isTSRuleFile(lower) {
		return true
	}
	switch strings.ToLower(path.Ext(lower)) {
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
	c.addRule(kind, "", file, line, conf, summary, quote, suggested)
}

func (c *ruleCollector) addRule(kind, ruleID, file string, line int, conf, summary, quote, suggested string) {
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
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", kind, ruleID, file, line, summary)
	if c.seen[key] {
		return
	}
	c.seen[key] = true
	c.findings = append(c.findings, RuleFinding{
		Kind:          kind,
		RuleID:        ruleID,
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
	if strings.Contains(src, "\r\n") {
		src = strings.ReplaceAll(src, "\r\n", "\n")
	}
	return strings.Split(src, "\n")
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

func isGeneratedGoSource(src string) bool {
	head := src
	if len(head) > 1024 {
		head = head[:1024]
	}
	return strings.Contains(head, "// Code generated") && strings.Contains(head, "DO NOT EDIT")
}

func containsFoldASCII(s, subLower string) bool {
	n := len(subLower)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := subLower[0]
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != subLower[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func hasEmbeddedSQLOrMarkerHint(s string) bool {
	if len(s) < 5 {
		return false
	}
	return containsFoldASCII(s, "select ") ||
		containsFoldASCII(s, "insert ") ||
		containsFoldASCII(s, "update ") ||
		containsFoldASCII(s, "delete ") ||
		containsFoldASCII(s, "create ") ||
		containsFoldASCII(s, "alter ") ||
		containsFoldASCII(s, "idempoten") ||
		containsFoldASCII(s, "dedup") ||
		strings.Contains(s, "23505") ||
		strings.Contains(s, "duplicate key value violates unique constraint")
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
	lines := splitLines(src)

	if isTest {
		scanGoTestFile(col, fset, file, relPath, lines)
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
						lineAt(lines, line),
						fmt.Sprintf("Enforce valid transitions and allowed values for %s", ts.Name.Name),
					)
				}
			}
			if st, isStruct := ts.Type.(*ast.StructType); isStruct && st.Fields != nil && !isTestOnlyStructName(ts.Name.Name) {
				for _, field := range st.Fields.List {
					fLine := fset.Position(field.Pos()).Line
					if col.wants(RuleKindState) && !isNonStateGoType(field.Type) {
						for _, name := range field.Names {
							if reStateName.MatchString(name.Name) && !isNonStateGoFieldName(name.Name) {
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
			if node.Kind == token.STRING && len(node.Value) >= 7 {
				if s, ok := stringLit(node); ok && hasEmbeddedSQLOrMarkerHint(s) {
					line := fset.Position(node.Pos()).Line
					scanEmbeddedSQLAndMarkers(col, relPath, line, s, lines)
				}
			}
		}
	})
}

func scanGoExprStrings(col *ruleCollector, fset *token.FileSet, expr ast.Expr, relPath string, lines []string) {
	ast.Inspect(expr, func(n ast.Node) bool {
		if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING && len(bl.Value) >= 7 {
			if s, ok := stringLit(bl); ok && hasEmbeddedSQLOrMarkerHint(s) {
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

	// Package-level call: pkg.Func(...)
	if pkgIdent, ok := sel.X.(*ast.Ident); ok {
		pkgPath := imports[pkgIdent.Name]
		if pkgPath == "time" && col.wants(RuleKindClock) {
			checkGoTimePkgCall(col, fset, call, method, parents, imports, clockCtx, relPath, lines)
		}
		if pkgPath == "net/http" && col.wants(RuleKindAPI) {
			checkGoNetHTTPRouteCall(col, fset, call, method, relPath, lines)
		}
	}

	// Method call on receiver: r.POST("/...", ...), time.Now().Sub(...), etc.
	if col.wants(RuleKindClock) {
		checkGoTimeMethodHazard(col, fset, call, sel, parents, imports, clockCtx, relPath, lines)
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

func checkGoTimePkgCall(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, method string, parents []ast.Node, imports map[string]string, clockCtx *goFuncClockContext, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line

	switch method {
	case "Since":
		if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
			return
		}
		inCompare := hasComparisonAncestor(parents)
		inControlFlow := hasControlFlowAncestor(parents)
		argIsLocalStart := isGoLocalStartArg(call.Args, clockCtx)
		argIsPayload := isGoPayloadTimestampExpr(call.Args, clockCtx)

		// Detect wall-clock expiry/TTL checks against payload/model timestamps in control flow
		// (e.g. if result.IsRetryable() && time.Since(event.IngestedTime()) < b.maxRetryAge),
		// while keeping bare telemetry (duration := time.Since(start)) ignored.
		if argIsPayload && (inCompare || inControlFlow || isAssignedVarComparedInFunc(parents, clockCtx)) {
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.Since(...)",
				lineAt(lines, line),
				"Use injected env.Now() / kavach/clock (clk.Since(...)) so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
			)
			return
		}
		if argIsLocalStart && !inCompare && !hasClockContextInParents(parents) {
			return
		}
		if argIsLocalStart && isTelemetryOnlyControlFlow(parents, imports) {
			return
		}
		argSel := len(call.Args) > 0 && isSelectorOrCall(call.Args[0])
		hasLeaseCtx := hasClockContextInParents(parents)
		if inCompare || argSel || hasLeaseCtx {
			conf := ConfidenceHigh
			if !inCompare && !argSel && !hasLeaseCtx {
				conf = ConfidenceMedium
			}
			col.add(RuleKindClock, relPath, line, conf,
				"Elapsed/deadline check via time.Since(...)",
				lineAt(lines, line),
				"Use env.Now() / deterministic lease timestamps and test under backward NTP clock skew",
			)
		}
	case "Until":
		if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
			return
		}
		inCompare := hasComparisonAncestor(parents)
		inControlFlow := hasControlFlowAncestor(parents)
		argIsPayload := isGoPayloadTimestampExpr(call.Args, clockCtx)
		if argIsPayload && (inCompare || inControlFlow || isAssignedVarComparedInFunc(parents, clockCtx)) {
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.Until(...)",
				lineAt(lines, line),
				"Use injected env.Now() / kavach/clock so aged capsules do not rot into expiry, or replay with --rebase-timestamps",
			)
			return
		}
		argSel := len(call.Args) > 0 && isSelectorOrCall(call.Args[0])
		hasLeaseCtx := hasClockContextInParents(parents)
		conf := ConfidenceHigh
		if !inCompare && !argSel && !hasLeaseCtx {
			conf = ConfidenceMedium
		}
		col.add(RuleKindClock, relPath, line, conf,
			"Elapsed/deadline check via time.Until(...)",
			lineAt(lines, line),
			"Use env.Now() / deterministic lease timestamps and test under backward NTP clock skew",
		)
	case "Now":
		// If time.Now() is the receiver of a chained method call (e.g., .Unix(), .Sub(), .Add()),
		// let checkGoTimeMethodHazard handle it so we don't emit duplicate findings on the same expression.
		if len(parents) > 0 {
			if sel, ok := parents[len(parents)-1].(*ast.SelectorExpr); ok && sel.X == call {
				return
			}
		}
		// Handled at the parent chain / method call level to avoid flagging bare logging timestamps.
		if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) || isSimpleAuditFieldAssign(call, parents) {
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

func checkGoTimeMethodHazard(col *ruleCollector, fset *token.FileSet, call *ast.CallExpr, sel *ast.SelectorExpr, parents []ast.Node, imports map[string]string, clockCtx *goFuncClockContext, relPath string, lines []string) {
	line := fset.Position(call.Pos()).Line
	method := sel.Sel.Name
	isReceiverNow := isGoTimeNowCall(sel.X, imports)
	isArgNow := len(call.Args) > 0 && isGoTimeNowCall(call.Args[0], imports)

	if !isReceiverNow && !isArgNow {
		return
	}
	if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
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
		if isReceiverNow && isGoPayloadTimestampExpr(call.Args, clockCtx) && (hasComparisonAncestor(parents) || hasControlFlowAncestor(parents)) {
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.Now().Sub(...)",
				lineAt(lines, line),
				"Use injected env.Now() / kavach/clock so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
			)
			return
		}
		col.add(RuleKindClock, relPath, line, ConfidenceHigh,
			"Wall-clock duration calculation via Sub(time.Now()) / time.Now().Sub(...)",
			lineAt(lines, line),
			"Guard against negative/skewed durations when subtracting wall-clock timestamps across NTP jumps",
		)
	case "Before", "After", "Equal", "Compare":
		payloadCompared := (isReceiverNow && isGoPayloadTimestampExpr(call.Args, clockCtx)) ||
			(isArgNow && isGoPayloadTimestampExpr([]ast.Expr{sel.X}, clockCtx))
		if payloadCompared && hasControlFlowAncestor(parents) {
			col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, line, ConfidenceHigh,
				fmt.Sprintf("[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via .%s(...)", method),
				lineAt(lines, line),
				"Use injected env.Now() / kavach/clock so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
			)
			return
		}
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
			if m := reSQLCreateEnum.FindStringSubmatch(st.text); m != nil && !isPlaceholderSQLIdentifier(m[1]) {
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
		strings.HasPrefix(lower, "__tests__/") ||
		strings.Contains(lower, "/tests/") ||
		strings.HasPrefix(lower, "tests/") ||
		strings.Contains(lower, "/test/") ||
		strings.HasPrefix(lower, "test/")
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

	stripped := src
	if strings.Contains(src, "//") || strings.Contains(src, "/*") {
		stripped = stripJSCommentsPreserveLines(src)
	}
	lines := splitLines(stripped)

	wantAPI := col.wants(RuleKindAPI)
	wantWrites := col.wants(RuleKindWrites)
	wantSchema := col.wants(RuleKindSchema)
	wantState := col.wants(RuleKindState)
	wantClock := col.wants(RuleKindClock)

	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ln := i + 1
		orig := rawLines[i]

		if wantAPI {
			matchedAPI := false
			if strings.Contains(l, ".") && strings.Contains(l, "/") &&
				(strings.Contains(l, "post") || strings.Contains(l, "put") || strings.Contains(l, "patch") || strings.Contains(l, "delete")) {
				if m := reTSWriteRoute.FindStringSubmatch(l); m != nil {
					matchedAPI = true
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s", strings.ToUpper(m[1]), m[2]),
						orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]),
					)
				}
			}
			if !matchedAPI && strings.Contains(l, "method") {
				if m := reTSFastifyRouteObj.FindStringSubmatch(l); m != nil {
					matchedAPI = true
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s (Fastify route object)", m[1]),
						orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s route", m[1]),
					)
				}
			}
			if !matchedAPI && strings.Contains(l, "export") {
				if m := reTSNextWriteMethod.FindStringSubmatch(l); m != nil {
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
		}

		if wantWrites {
			if (containsFoldASCII(l, "idempoten") || containsFoldASCII(l, "dedup")) && reIdempotencyKey.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Idempotency key check/header",
					orig,
					"Verify duplicate requests with same idempotency key return cached outcome",
				)
			}
			if (strings.Contains(l, "409") || strings.Contains(l, "422") || strings.Contains(l, "CONFLICT") || strings.Contains(l, "UNPROCESSABLE_ENTITY") || strings.Contains(l, "ConflictException")) &&
				reTSStatusConflict.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conflict/validation rejection response (409/422)",
					orig,
					"Assert conflict rejection leaves state unchanged",
				)
			}
			matchedORM := false
			if (containsFoldASCII(l, "setnx") || strings.Contains(l, "NX")) && reTSRedisSetNX.MatchString(l) {
				matchedORM = true
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conditional Redis lock/write (SET NX / setnx)",
					orig,
					"Verify lock TTL and behavior under retry/timeout",
				)
			}
			if !matchedORM && strings.Contains(l, ".") &&
				(strings.Contains(l, "create") || strings.Contains(l, "update") || strings.Contains(l, "upsert") || strings.Contains(l, "delete")) &&
				reTSPrismaWrite.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"ORM write mutation",
					orig,
					"Verify write mutation handles duplicate delivery and unique conflicts",
				)
			}
			matchedSQL := false
			if containsFoldASCII(l, "conflict") && reSQLOnConflict.MatchString(l) {
				matchedSQL = true
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/dedup clause",
					orig,
					"Verify ON CONFLICT semantics under duplicate delivery",
				)
			}
			if !matchedSQL && (containsFoldASCII(l, "update") || containsFoldASCII(l, "share")) && containsFoldASCII(l, "for") && reSQLForUpdate.MatchString(l) {
				matchedSQL = true
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL FOR UPDATE locking query",
					orig,
					"Verify row locking prevents lost updates",
				)
			}
			if !matchedSQL && ((containsFoldASCII(l, "insert") && containsFoldASCII(l, "into")) ||
				(containsFoldASCII(l, "update") && containsFoldASCII(l, "set")) ||
				(containsFoldASCII(l, "delete") && containsFoldASCII(l, "from"))) && reSQLWriteDML.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"Embedded SQL write statement",
					orig,
					"Verify SQL write is idempotent or guarded against duplicate delivery",
				)
			}
		}

		if wantSchema {
			if (strings.Contains(l, "@") && reTSSchemaDecorator.MatchString(l)) ||
				(strings.Contains(l, "unique") && reTSUniqueProp.MatchString(l)) ||
				((strings.Contains(l, ".nonnegative") || strings.Contains(l, ".positive") || strings.Contains(l, ".refine") || strings.Contains(l, ".superRefine")) && reTSZodBound.MatchString(l)) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
					"TypeScript schema/model constraint or uniqueness rule",
					orig,
					"Enforce schema constraint as a continuous Kavach invariant",
				)
			}
		}

		if wantState {
			matchedState := false
			if strings.Contains(l, "enum ") {
				if m := reTSEnumState.FindStringSubmatch(l); m != nil {
					matchedState = true
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status enum %s", m[1]),
						orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]),
					)
				}
			}
			if !matchedState && strings.Contains(l, "type ") {
				if m := reTSTypeUnionState.FindStringSubmatch(l); m != nil {
					matchedState = true
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status union type %s", m[1]),
						orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]),
					)
				}
			}
			if !matchedState && ((strings.Contains(l, "switch") && reTSStateSwitch.MatchString(l)) ||
				(containsFoldASCII(l, "transitions") && reTSTransitionIdent.MatchString(l))) {
				col.add(RuleKindState, relPath, ln, ConfidenceMedium,
					"State transition switch/table",
					orig,
					"Verify state transitions follow allowed transition graph",
				)
			}
		}

		if wantClock && (strings.Contains(l, "Date") || strings.Contains(l, "performance.now") || containsFoldASCII(l, "now(") || containsFoldASCII(l, "timestamp") || containsFoldASCII(l, "datetime(")) {
			if !reTSLogLine.MatchString(l) && !reTSTelemetryLine.MatchString(l) {
				if isTSWallClockExpiryCondition(l) {
					col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, ln, ConfidenceHigh,
						"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via Date.now()/new Date()",
						orig,
						"Use injected deterministic clock (kv.now()) so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
					)
				} else if isTSBareElapsedTelemetry(l) {
					// Ignore bare elapsed telemetry (e.g. const duration = Date.now() - start).
				} else if reTSDateArith.MatchString(l) || reTSNewDateCmp.MatchString(l) || reTSClockAssign.MatchString(l) {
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

	if col.wants(RuleKindTransport) {
		scanTSTransportRules(col, relPath, stripped, lines, rawLines)
	}
}

// --- Rust scanner ---

var (
	reRustAxumRoute     = regexp.MustCompile(`\.route\s*\(\s*"([^"]+)"\s*,\s*([^\n]+)`)
	reRustRouteMethods  = regexp.MustCompile(`\b(post|put|patch|delete)\s*\(`)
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
	stripped := src
	if strings.Contains(src, "//") || strings.Contains(src, "/*") {
		stripped = stripJSCommentsPreserveLines(src)
	}
	lines := splitLines(stripped)

	inTestFile := isRustTestPath(relPath)
	cfgTestDepth := -1
	testFnPending := false
	testFnDepth := -1
	braceDepth := 0
	nonTestMask := make([]bool, len(lines))

	wantTests := col.wants(RuleKindTests)
	wantAPI := col.wants(RuleKindAPI)
	wantWrites := col.wants(RuleKindWrites)
	wantState := col.wants(RuleKindState)
	wantSchema := col.wants(RuleKindSchema)
	wantClock := col.wants(RuleKindClock)

	for i, l := range lines {
		ln := i + 1
		orig := rawLines[i]

		if strings.Contains(l, "#[") {
			if reRustCfgTest.MatchString(l) && cfgTestDepth < 0 {
				cfgTestDepth = braceDepth
			}
			if reRustTestAttr.MatchString(l) {
				testFnPending = true
			}
		}

		isTestLine := inTestFile || cfgTestDepth >= 0 || testFnDepth >= 0
		nonTestMask[i] = !isTestLine

		if isTestLine {
			if wantTests {
				if testFnPending && strings.Contains(l, "fn ") {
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
				if (strings.Contains(l, "is_err") || strings.Contains(l, "should_panic") || strings.Contains(l, "CONFLICT") || strings.Contains(l, "UNPROCESSABLE_ENTITY") || strings.Contains(l, "409") || strings.Contains(l, "422")) &&
					reRustTestNegAssert.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict Rust test assertion",
						orig,
						"Verify rejection/conflict invariant holds across replay variants",
					)
				}
			}
		} else if strings.TrimSpace(l) != "" {
			if wantAPI {
				matchedAPI := false
				if strings.Contains(l, ".route") {
					if m := reRustAxumRoute.FindStringSubmatch(l); m != nil {
						matchedAPI = true
						for _, hm := range reRustRouteMethods.FindAllStringSubmatch(m[2], -1) {
							col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
								fmt.Sprintf("Write HTTP route %s %s (axum)", strings.ToUpper(hm[1]), m[1]),
								orig,
								fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(hm[1]), m[1]),
							)
						}
					}
				}
				if !matchedAPI && strings.Contains(l, "#[") {
					if m := reRustActixAttr.FindStringSubmatch(l); m != nil {
						matchedAPI = true
						col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("Write HTTP route %s %s (actix)", strings.ToUpper(m[1]), m[2]),
							orig,
							fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]),
						)
					}
				}
				if !matchedAPI && strings.Contains(l, "::") {
					if m := reRustRoutingCall.FindStringSubmatch(l); m != nil {
						col.add(RuleKindAPI, relPath, ln, ConfidenceMedium,
							fmt.Sprintf("Write HTTP routing handler (%s)", strings.ToUpper(m[1])),
							orig,
							"Verify idempotency and conflict handling on mutating route",
						)
					}
				}
			}

			if wantWrites {
				if (containsFoldASCII(l, "idempoten") || containsFoldASCII(l, "dedup")) && reIdempotencyKey.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"Idempotency key check",
						orig,
						"Verify duplicate requests with same idempotency key return cached outcome",
					)
				}
				if (strings.Contains(l, "CONFLICT") || strings.Contains(l, "UNPROCESSABLE_ENTITY") || strings.Contains(l, "409") || strings.Contains(l, "422")) &&
					reRustConflict.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"Conflict/validation rejection response (409/422)",
						orig,
						"Assert conflict rejection leaves state unchanged",
					)
				}
				matchedSQL := false
				if containsFoldASCII(l, "conflict") && reSQLOnConflict.MatchString(l) {
					matchedSQL = true
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"SQL ON CONFLICT upsert/dedup clause",
						orig,
						"Verify ON CONFLICT semantics under duplicate delivery",
					)
				}
				if !matchedSQL && (containsFoldASCII(l, "update") || containsFoldASCII(l, "share")) && containsFoldASCII(l, "for") && reSQLForUpdate.MatchString(l) {
					matchedSQL = true
					col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
						"SQL FOR UPDATE locking query",
						orig,
						"Verify row locking prevents lost updates",
					)
				}
				if !matchedSQL && ((containsFoldASCII(l, "insert") && containsFoldASCII(l, "into")) ||
					(containsFoldASCII(l, "update") && containsFoldASCII(l, "set")) ||
					(containsFoldASCII(l, "delete") && containsFoldASCII(l, "from"))) && reSQLWriteDML.MatchString(l) {
					col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
						"Embedded SQL write statement",
						orig,
						"Verify write statement is idempotent or guarded against retries",
					)
				}
			}

			if wantState {
				matchedState := false
				if strings.Contains(l, "enum ") {
					if m := reRustEnumState.FindStringSubmatch(l); m != nil {
						matchedState = true
						col.add(RuleKindState, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("State/status enum %s", m[1]),
							orig,
							fmt.Sprintf("Enforce valid transitions for %s", m[1]),
						)
					}
				}
				if !matchedState && strings.Contains(l, "match ") && reRustMatchState.MatchString(l) {
					col.add(RuleKindState, relPath, ln, ConfidenceMedium,
						"State match/transition dispatch",
						orig,
						"Verify state match covers all transitions safely",
					)
				}
			}

			if wantSchema && strings.Contains(l, "#[") && reRustSchemaAttr.MatchString(l) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
					"Rust model schema/validation attribute",
					orig,
					"Enforce schema constraint as a Kavach invariant",
				)
			}

			if wantClock && (strings.Contains(l, "::now") || strings.Contains(l, ".elapsed") || containsFoldASCII(l, "now(") || containsFoldASCII(l, "timestamp") || containsFoldASCII(l, "datetime(")) {
				if !reRustLogMacro.MatchString(l) && !reRustTelemetryLine.MatchString(l) {
					if isRustWallClockExpiryCondition(l) {
						col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, ln, ConfidenceHigh,
							"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via SystemTime::now()/Utc::now()/elapsed()",
							orig,
							"Use injected deterministic clock instead of wall-clock payload expiry comparison so aged capsules do not rot, or replay with --rebase-timestamps",
						)
					} else if isRustBareElapsedTelemetry(l) {
						// Ignore bare elapsed telemetry (e.g. let elapsed = start.elapsed()).
					} else if reRustSysTimeHazard.MatchString(l) || reRustChronoHazard.MatchString(l) {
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

	if col.wants(RuleKindTransport) && !inTestFile {
		scanRustTransportRules(col, relPath, stripped, lines, rawLines, nonTestMask)
	}
}

// --- Python scanner ---

var (
	rePyFastAPIRoute = regexp.MustCompile(`@[A-Za-z_][\w.]*\.(post|put|patch|delete)\s*\(\s*['"]([^'"]+)['"]`)
	rePyFlaskRoute   = regexp.MustCompile(`@[A-Za-z_][\w.]*\.route\s*\(\s*['"]([^'"]+)['"][^\n]*methods\s*=\s*\[([^\]]+)\]`)
	rePyFlaskMethods = regexp.MustCompile(`['"](POST|PUT|PATCH|DELETE)['"]`)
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
	base := path.Base(lower)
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
				if strings.Contains(l, "def ") {
					if m := rePyTestDef.FindStringSubmatch(l); m != nil && goTestNegativeName.MatchString(m[1]) {
						col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("Negative/conflict Python test %s", m[1]),
							l,
							fmt.Sprintf("Promote scenario from %s into a Kavach invariant", m[1]),
						)
					}
				}
				if (strings.Contains(l, "raises") || strings.Contains(l, "409") || strings.Contains(l, "422")) && rePyTestNegative.MatchString(l) {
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

	wantAPI := col.wants(RuleKindAPI)
	wantWrites := col.wants(RuleKindWrites)
	wantSchema := col.wants(RuleKindSchema)
	wantState := col.wants(RuleKindState)
	wantClock := col.wants(RuleKindClock)

	for i, orig := range lines {
		ln := i + 1
		code := orig
		if strings.Contains(orig, "#") {
			code = stripPythonLineComment(orig)
		}
		if strings.TrimSpace(code) == "" {
			continue
		}

		if wantAPI && strings.Contains(code, "@") {
			if m := rePyFastAPIRoute.FindStringSubmatch(code); m != nil {
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s", strings.ToUpper(m[1]), m[2]),
					orig,
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]),
				)
			} else if m := rePyFlaskRoute.FindStringSubmatch(code); m != nil {
				for _, hm := range rePyFlaskMethods.FindAllStringSubmatch(strings.ToUpper(m[2]), -1) {
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s (Flask)", hm[1], m[1]),
						orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", hm[1], m[1]),
					)
				}
			}
		}

		if wantWrites {
			if (containsFoldASCII(code, "idempoten") || containsFoldASCII(code, "dedup")) && reIdempotencyKey.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Idempotency key check",
					orig,
					"Verify duplicate requests with same idempotency key return cached outcome",
				)
			}
			if (strings.Contains(code, "409") || strings.Contains(code, "422")) && rePyConflict.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conflict/validation rejection response (409/422)",
					orig,
					"Assert conflict rejection leaves state unchanged",
				)
			}
			matchedSQL := false
			if strings.Contains(code, "with_for_update") || ((containsFoldASCII(code, "update") || containsFoldASCII(code, "share")) && containsFoldASCII(code, "for") && reSQLForUpdate.MatchString(code)) {
				matchedSQL = true
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Pessimistic row lock (FOR UPDATE / with_for_update)",
					orig,
					"Verify row locking prevents lost updates",
				)
			}
			if !matchedSQL && containsFoldASCII(code, "conflict") && reSQLOnConflict.MatchString(code) {
				matchedSQL = true
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/dedup clause",
					orig,
					"Verify ON CONFLICT semantics under duplicate delivery",
				)
			}
			if !matchedSQL && ((containsFoldASCII(code, "insert") && containsFoldASCII(code, "into")) ||
				(containsFoldASCII(code, "update") && containsFoldASCII(code, "set")) ||
				(containsFoldASCII(code, "delete") && containsFoldASCII(code, "from"))) && reSQLWriteDML.MatchString(code) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"SQL write statement",
					orig,
					"Verify write statement handles duplicate delivery",
				)
			}
		}

		if wantSchema && (strings.Contains(code, "Constraint") || strings.Contains(code, "ForeignKey") || strings.Contains(code, "unique")) && rePySchema.MatchString(code) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"Python model constraint (UniqueConstraint/CheckConstraint/ForeignKey)",
				orig,
				"Enforce schema constraint as a Kavach invariant",
			)
		}

		if wantState {
			matchedState := false
			if strings.Contains(code, "class ") {
				if m := rePyEnumState.FindStringSubmatch(code); m != nil {
					matchedState = true
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status enum %s", m[1]),
						orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]),
					)
				}
			}
			if !matchedState && containsFoldASCII(code, "transitions") && reTSTransitionIdent.MatchString(code) {
				col.add(RuleKindState, relPath, ln, ConfidenceMedium,
					"State transition mapping",
					orig,
					"Verify runtime transitions follow allowed transition table",
				)
			}
		}

		if wantClock && (strings.Contains(code, "time.") || strings.Contains(code, "datetime.") || containsFoldASCII(code, "now(") || containsFoldASCII(code, "timestamp") || containsFoldASCII(code, "datetime(")) {
			if !rePyLogLine.MatchString(code) && !rePyTelemetryLine.MatchString(code) {
				if isPythonWallClockExpiryCondition(code) {
					col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, ln, ConfidenceHigh,
						"[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.time()/datetime.now()",
						orig,
						"Use injected deterministic clock so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
					)
				} else if isPythonBareElapsedTelemetry(code) {
					// Ignore bare elapsed telemetry (e.g. elapsed = time.time() - start).
				} else if rePyClockHazard.MatchString(code) {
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

	if col.wants(RuleKindTransport) {
		scanPythonTransportRules(col, relPath, src, lines)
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
	wantSchema := col.wants(RuleKindSchema)
	wantState := col.wants(RuleKindState)
	wantClock := col.wants(RuleKindClock)
	for i, orig := range lines {
		ln := i + 1
		trimmed := strings.TrimSpace(orig)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if wantSchema && strings.Contains(orig, "validates") && reRubyValidatesUnique.MatchString(orig) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"ActiveRecord uniqueness validation",
				orig,
				"Enforce uniqueness invariant in DB and verify concurrent duplicate requests",
			)
		}
		if wantState && (strings.Contains(orig, "enum") || strings.Contains(orig, "aasm")) && reRubyEnumState.MatchString(orig) {
			col.add(RuleKindState, relPath, ln, ConfidenceHigh,
				"Ruby/Rails state enum or state machine",
				orig,
				"Enforce valid state transitions",
			)
		}
		if wantClock && strings.Contains(orig, "Time.") && reRubyClockHazard.MatchString(orig) {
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

// --- Wall-clock expiry condition helpers (Go / TS / Rust / Python) ---

var (
	reStopwatchIdent        = regexp.MustCompile(`(?i)^(?:start|start_?time|started|started_?at|t0|t_?start|begin|begun|timer|stopwatch|now|tick)$`)
	rePayloadTimestampIdent = regexp.MustCompile(`(?i)(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|event_?time|event_?ts|msg_?time|payload_?ts|timestamp|expires?_?at|expiry|deadline|valid_?until|origin_?time)`)

	reControlFlowPrefix  = regexp.MustCompile(`\b(?:if|elif|else\s+if|while|match|return)\b`)
	reComparisonOperator = regexp.MustCompile(`(?:<=|>=|<|>|===?|!==?)`)

	reTSTelemetryLine  = regexp.MustCompile(`\b(?:metrics|prom|histogram|gauge|counter|otel|tracer|span|statsd)\s*\.`)
	reTSWallClockExpr  = regexp.MustCompile(`\b(?:Date\.now\s*\(\s*\)|new\s+Date\s*\(\s*\)(?:\.getTime\s*\(\s*\))?)`)
	reTSPayloadTsRef   = regexp.MustCompile(`(?:[A-Za-z_$][\w$]*\.(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|timestamp|expires|expiry|deadline|eventTime|ingestedAt|createdAt|expiresAt|validUntil)[\w$]*(\s*\(\s*\))?|[A-Za-z_$][\w$]*\[\s*['"][^'"]*(?:ingested|created|timestamp|time|expir|deadline)[^'"]*['"]\s*\]|\b(?:ingestedAt|ingested_at|createdAt|created_at|expiresAt|expires_at|eventTime|event_time|payloadTimestamp)\b)`)
	reTSBareElapsedSub = regexp.MustCompile(`^\s*(?:const|let|var)?\s*(?:elapsed\w*|duration\w*|latency\w*|took\w*|ms)\s*=\s*(?:Date\.now\s*\(\s*\)|performance\.now\s*\(\s*\))\s*-\s*([A-Za-z_$][\w$]*)\s*;?\s*$`)

	reRustTelemetryLine  = regexp.MustCompile(`\b(?:metrics::|prometheus|histogram|gauge|counter|tracing::|span\.|otel)`)
	reRustWallClockExpr  = regexp.MustCompile(`\b(?:SystemTime::now\s*\(\s*\)|(?:chrono::)?(?:Utc|Local)::now\s*\(\s*\)|OffsetDateTime::now_utc\s*\(\s*\))`)
	reRustPayloadElapsed = regexp.MustCompile(`\b[A-Za-z_][\w]*\.[A-Za-z_][\w]*(?:\(\s*\))?\.elapsed\s*\(\s*\)`)
	reRustPayloadTsRef   = regexp.MustCompile(`(?:[A-Za-z_][\w]*\.(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|timestamp|expires|expiry|deadline|event_time|ingested_at|created_at|expires_at)[\w]*(?:\(\s*\))?|\b(?:ingested_at|created_at|expires_at|event_time|event_ts|payload_ts|timestamp)\b)`)
	reRustBareElapsed    = regexp.MustCompile(`^\s*let\s+(?:mut\s+)?(?:elapsed\w*|duration\w*|latency\w*|took\w*)\s*=\s*(?:[A-Za-z_][\w]*\.elapsed\s*\(\s*\)|Instant::now\s*\(\s*\)\.duration_since\s*\([^)]*\))`)

	rePyTelemetryLine  = regexp.MustCompile(`\b(?:metrics|prom|histogram|gauge|counter|statsd|span|tracer)\s*\.`)
	rePyWallClockExpr  = regexp.MustCompile(`\b(?:time\.time\s*\(\s*\)|datetime\.(?:now|utcnow)\s*\([^)]*\))`)
	rePyPayloadTsRef   = regexp.MustCompile(`(?:[A-Za-z_][\w]*\.(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|timestamp|expires|expiry|deadline|event_time|ingested_at|created_at|expires_at)[\w]*(?:\(\s*\))?|[A-Za-z_][\w]*\[\s*['"][^'"]*(?:ingested|created|timestamp|time|expir|deadline)[^'"]*['"]\s*\]|\b(?:ingested_at|created_at|expires_at|event_time|event_ts|payload_ts|timestamp)\b)`)
	rePyBareElapsedSub = regexp.MustCompile(`^\s*(?:elapsed\w*|duration\w*|latency\w*|took\w*)\s*=\s*(?:time\.time|time\.monotonic|time\.perf_counter)\s*\(\s*\)\s*-\s*([A-Za-z_][\w]*)\s*$`)
)

type goFuncClockContext struct {
	localNowVars map[string]bool
	comparedVars map[string]bool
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
	arg := unwrapGoExpr(args[0])
	id, ok := arg.(*ast.Ident)
	if !ok {
		return false
	}
	if clockCtx != nil && clockCtx.localNowVars[id.Name] {
		return true
	}
	return reStopwatchIdent.MatchString(id.Name)
}

func isGoPayloadTimestampExpr(args []ast.Expr, clockCtx *goFuncClockContext) bool {
	if len(args) == 0 {
		return false
	}
	arg := unwrapGoExpr(args[0])
	switch x := arg.(type) {
	case *ast.SelectorExpr:
		// Ignore stopwatch fields like timer.start or bench.startTime.
		recv := strings.ToLower(exprText(x.X))
		if (strings.Contains(recv, "timer") || strings.Contains(recv, "stopwatch") || strings.Contains(recv, "bench") || strings.Contains(recv, "metric")) &&
			reStopwatchIdent.MatchString(x.Sel.Name) {
			return false
		}
		return true
	case *ast.CallExpr:
		// Exclude bare time.Now().
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Now" {
			return false
		}
		return true
	case *ast.IndexExpr:
		return true
	case *ast.Ident:
		if clockCtx != nil && clockCtx.localNowVars[x.Name] {
			return false
		}
		if reStopwatchIdent.MatchString(x.Name) {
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
		if strings.Contains(recv, "metric") || strings.Contains(recv, "prom") ||
			strings.Contains(recv, "hist") || strings.Contains(recv, "gauge") ||
			strings.Contains(recv, "counter") || strings.Contains(recv, "stats") ||
			strings.Contains(recv, "otel") || strings.Contains(recv, "span") ||
			strings.Contains(recv, "tracer") || strings.Contains(recv, "telemetry") ||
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
			if !ok {
				allTelemetry = false
				break
			}
			if !isInsideGoLogger([]ast.Node{call}, imports) && !isInsideGoTelemetry([]ast.Node{call}) {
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

func isTSWallClockExpiryCondition(line string) bool {
	if !reControlFlowPrefix.MatchString(line) || !reComparisonOperator.MatchString(line) {
		return false
	}
	return reTSWallClockExpr.MatchString(line) && reTSPayloadTsRef.MatchString(line)
}

func isTSBareElapsedTelemetry(line string) bool {
	if reControlFlowPrefix.MatchString(line) || reComparisonOperator.MatchString(line) {
		return false
	}
	if m := reTSBareElapsedSub.FindStringSubmatch(line); m != nil {
		return reStopwatchIdent.MatchString(m[1])
	}
	return false
}

func isRustWallClockExpiryCondition(line string) bool {
	if strings.Contains(line, "Instant::now") {
		return false
	}
	if !reControlFlowPrefix.MatchString(line) || !reComparisonOperator.MatchString(line) {
		return false
	}
	if reRustPayloadElapsed.MatchString(line) && !reStopwatchIdent.MatchString(extractRustElapsedReceiver(line)) {
		return true
	}
	return reRustWallClockExpr.MatchString(line) && reRustPayloadTsRef.MatchString(line)
}

func extractRustElapsedReceiver(line string) string {
	idx := strings.Index(line, ".elapsed")
	if idx <= 0 {
		return ""
	}
	prefix := strings.TrimSpace(line[:idx])
	for i := len(prefix) - 1; i >= 0; i-- {
		c := prefix[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.') {
			return prefix[i+1:]
		}
	}
	return prefix
}

func isRustBareElapsedTelemetry(line string) bool {
	if reControlFlowPrefix.MatchString(line) || reComparisonOperator.MatchString(line) {
		return false
	}
	return reRustBareElapsed.MatchString(line)
}

func isPythonWallClockExpiryCondition(line string) bool {
	if !reControlFlowPrefix.MatchString(line) || !reComparisonOperator.MatchString(line) {
		return false
	}
	return rePyWallClockExpr.MatchString(line) && rePyPayloadTsRef.MatchString(line)
}

func isPythonBareElapsedTelemetry(line string) bool {
	if reControlFlowPrefix.MatchString(line) || reComparisonOperator.MatchString(line) {
		return false
	}
	if m := rePyBareElapsedSub.FindStringSubmatch(line); m != nil {
		return reStopwatchIdent.MatchString(m[1])
	}
	return false
}

// --- Transport hazard scanning (commit_without_cursor_rewind & async_emit_before_fallible_call) ---

const (
	suggestedOffsetSafetyContract = "Add offset_safety invariant (retry_containment: rewind_or_pause) and wire consumer with kavachkgo.WrapCommitLoop / WrapPollClient (or rewind cursor with SetOffsets/Seek / pause+in-place retry)"
	suggestedAsyncEmitContract    = "Architectural ambiguity (not an automatic bug): declare sinks: (delivery: at_least_once, idempotent: true, dedup_key), set retry_scope: in_process (avoid blanket on_error_emit_count: 0 for checkpointed sagas), and add causal_order if downstream triggers depend on this emit"
	suggestedBatchFramingContract = "Add a batch_framing_equivalence invariant (kind: batch_framing_equivalence, source: kafka:<topic>) in .kavach/invariants.yaml so batch split/merge preserves per-sink outputs and committed offsets"
)

type transportTracker struct {
	goPkgs     map[string]*transportPkgState
	candidates []commitHazardCandidate
}

type transportPkgState struct {
	hasRewind       bool
	hasPause        bool
	hasInPlaceRetry bool
}

type commitHazardCandidate struct {
	pkgKey string
	file   string
	line   int
	api    string
	quote  string
}

func newTransportTracker() *transportTracker {
	return &transportTracker{
		goPkgs: map[string]*transportPkgState{},
	}
}

func (t *transportTracker) goPkg(pkgKey string) *transportPkgState {
	st, ok := t.goPkgs[pkgKey]
	if !ok {
		st = &transportPkgState{}
		t.goPkgs[pkgKey] = st
	}
	return st
}

func (t *transportTracker) finalize(col *ruleCollector) {
	for _, c := range t.candidates {
		st := t.goPkgs[c.pkgKey]
		if st != nil && (st.hasRewind || (st.hasPause && st.hasInPlaceRetry)) {
			continue
		}
		col.addRule(RuleKindTransport, RuleIDCommitWithoutCursorRewind, c.file, c.line, ConfidenceHigh,
			fmt.Sprintf("[%s] Partial-batch or error-skipping commit via %s without cursor rewind (SetOffsets/Seek) or pause+retry loop", RuleIDCommitWithoutCursorRewind, c.api),
			c.quote,
			suggestedOffsetSafetyContract,
		)
	}
}

// --- Go AST transport scanner ---

var (
	goKafkaCommitMethods = map[string]bool{
		"CommitRecords":            true,
		"CommitOffsets":            true,
		"CommitUncommittedOffsets": true,
		"MarkCommitRecords":        true,
		"MarkCommitOffsets":        true,
		"MarkOffset":               true,
		"MarkMessage":              true,
		"CommitMessages":           true,
	}
	goRewindMethods = map[string]bool{
		"SetOffsets":     true,
		"SetOffset":      true,
		"SetOffsetAt":    true,
		"ResetOffset":    true,
		"Seek":           true,
		"SeekToOffset":   true,
		"SeekPartitions": true,
	}
	goPauseMethods = map[string]bool{
		"PauseFetchPartitions": true,
		"PauseFetchTopics":     true,
		"PausePartitions":      true,
		"Pause":                true,
		"PauseAll":             true,
	}
	reGoPartialFilterIdent = regexp.MustCompile(`(?i)(?:commitable|committable|lastrecordbefore|maxcommit|processedrecords|okrecords|succeededrecords|retryable|unprocessed|failedrecords)`)
	reGoRetryLoopHint      = regexp.MustCompile(`(?i)(?:retry|backoff|pending|remaining|progress|recordbatch|attempt|pausefetch|sleep|newtimer|after)`)
	reGoEmitMethod         = regexp.MustCompile(`^(?:Produce\w*|Publish\w*|Emit\w*|SendMessage\w*|SendEvent\w*|SendBatch|Send|WriteMessages|Enqueue\w*|Dispatch\w*|Notify\w*|Post|PostForm|PostJSON)$`)
	reGoEmitReceiver       = regexp.MustCompile(`(?i)(?:producer|publisher|kafka|nats|jetstream|emitter|webhook|eventbus|outbox|broker|queue|bus)`)
	reGoFallibleMethod     = regexp.MustCompile(`^(?:Exec\w*|Query\w*|Insert\w*|Update\w*|Delete\w*|Save\w*|Create\w*|Upsert\w*|Commit\w*|Tx\w*|Set\w*|Get\w*|ZAdd\w*|ZRem\w*|HSet\w*|HDel\w*|SAdd\w*|Del\w*|Incr\w*|Decr\w*|Eval\w*|Expire\w*|Pipeline|Do|Post|Put|Patch|Fetch\w*|Call\w*|Flag\w*|Refresh\w*|Has\w*|Charge\w*|Debit\w*|Credit\w*|Persist\w*|Store\w*|Write\w*)$`)
	reGoFallibleReceiver   = regexp.MustCompile(`(?i)(?:db|sql|pg|pgx|pool|tx|gorm|ent|repo|store|redis|rdb|cache|http|client|grpc|rpc|service|svc|refresh|enrich)`)
	reGoIgnoreFalliblePkg  = regexp.MustCompile(`^(?:json|fmt|strconv|strings|bytes|time|errors|log|slog|os|filepath|math|sort|regexp)$`)
)

func hasGoTransportImport(imports map[string]string) (hasKafka, hasNATS, hasErrgroup bool) {
	for _, p := range imports {
		lower := strings.ToLower(p)
		if strings.Contains(lower, "franz-go") || strings.Contains(lower, "sarama") ||
			strings.Contains(lower, "kafka-go") || strings.Contains(lower, "confluent-kafka-go") {
			hasKafka = true
		}
		if strings.Contains(lower, "nats-io/nats.go") || strings.Contains(lower, "jetstream") {
			hasNATS = true
		}
		if strings.Contains(lower, "sync/errgroup") {
			hasErrgroup = true
		}
	}
	return hasKafka, hasNATS, hasErrgroup
}

func scanGoTransportFile(col *ruleCollector, tracker *transportTracker, fset *token.FileSet, file *ast.File, imports map[string]string, relPath string, lines []string) {
	pkgKey := path.Dir(relPath) + "\x00" + file.Name.Name
	pkgState := tracker.goPkg(pkgKey)
	hasKafkaImp, hasNATSImp, hasErrgroupImp := hasGoTransportImport(imports)
	isGoTest := strings.HasSuffix(strings.ToLower(relPath), "_test.go")
	emittedBatchSuggestion := false

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		// 1. Update package-level containment signals (rewind, pause, in-place retry loop)
		// and collect commit_without_cursor_rewind candidates.
		scanGoFuncCommitTransport(tracker, pkgKey, pkgState, fset, fn, hasKafkaImp, hasNATSImp, relPath, lines)

		// 2. Detect async_emit_before_fallible_call inside the function.
		scanGoFuncAsyncEmit(col, fset, fn, imports, hasErrgroupImp, relPath, lines)

		// 3. Suggest batch_framing_equivalence once per non-test Kafka batch consumer file.
		if !isGoTest && !emittedBatchSuggestion {
			if batchLine, batchAPI, ok := detectGoKafkaBatchFunc(fset, fn, hasKafkaImp); ok {
				col.addRule(RuleKindTransport, RuleIDBatchFramingEquivalence, relPath, batchLine, ConfidenceMedium,
					fmt.Sprintf("[%s] Kafka batch consumer detected via %s; split/merge framing verifies batch handling equivalence", RuleIDBatchFramingEquivalence, batchAPI),
					lineAt(lines, batchLine),
					suggestedBatchFramingContract,
				)
				emittedBatchSuggestion = true
			}
		}
	}
}

var (
	reGoKafkaBatchType   = regexp.MustCompile(`(?:\[\s*\]\s*\*?\s*(?:kgo\.Record|sarama\.ConsumerMessage|kafka\.Message|confluentkafka\.Message)|\bkgo\.Fetches\b)`)
	goKafkaBatchCallAPIs = map[string]bool{
		"PollFetches":       true,
		"PollRecords":       true,
		"CommitRecords":     true,
		"MarkCommitRecords": true,
		"EachPartition":     true,
		"EachRecord":        true,
	}
)

func detectGoKafkaBatchFunc(fset *token.FileSet, fn *ast.FuncDecl, hasKafkaImp bool) (line int, api string, ok bool) {
	if fn.Type != nil && fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			ts := strings.ReplaceAll(exprText(field.Type), " ", "")
			if reGoKafkaBatchType.MatchString(ts) {
				return fset.Position(field.Pos()).Line, ts, true
			}
		}
	}
	foundLine := 0
	foundAPI := ""
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if foundLine > 0 || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, isSel := node.Fun.(*ast.SelectorExpr)
			if !isSel {
				return true
			}
			m := sel.Sel.Name
			if goKafkaBatchCallAPIs[m] && (hasKafkaImp || strings.Contains(strings.ToLower(exprText(sel.X)), "kgo") || strings.Contains(strings.ToLower(exprText(sel.X)), "kafka") || strings.Contains(strings.ToLower(exprText(sel.X)), "client") || strings.Contains(strings.ToLower(exprText(sel.X)), "fetches")) {
				foundLine = fset.Position(sel.Sel.Pos()).Line
				foundAPI = m
				return false
			}
		case *ast.ValueSpec:
			ts := strings.ReplaceAll(exprText(node.Type), " ", "")
			if reGoKafkaBatchType.MatchString(ts) {
				foundLine = fset.Position(node.Pos()).Line
				foundAPI = ts
				return false
			}
		}
		return true
	})
	return foundLine, foundAPI, foundLine > 0
}

func scanGoFuncCommitTransport(tracker *transportTracker, pkgKey string, pkgState *transportPkgState, fset *token.FileSet, fn *ast.FuncDecl, hasKafkaImp, hasNATSImp bool, relPath string, lines []string) {
	type commitCall struct {
		pos  token.Pos
		line int
		api  string
	}
	var commits []commitCall
	funcHasPause := false
	funcHasInPlaceRetry := false
	funcHasPartialFilter := false
	funcHasErrorSkip := false

	// First pass: detect rewind/pause calls, commit calls, and in-place retry loops.
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				if id, ok := node.Fun.(*ast.Ident); ok && reGoPartialFilterIdent.MatchString(id.Name) {
					funcHasPartialFilter = true
				}
				return
			}
			method := sel.Sel.Name
			recvLower := strings.ToLower(exprText(sel.X))

			if goRewindMethods[method] {
				pkgState.hasRewind = true
			}
			if hasNATSImp && (method == "Nak" || method == "NakWithDelay" || method == "InProgress") {
				pkgState.hasRewind = true
			}
			if goPauseMethods[method] {
				if method == "Pause" || method == "PauseAll" {
					if hasKafkaImp || strings.Contains(recvLower, "kafka") || strings.Contains(recvLower, "consumer") || strings.Contains(recvLower, "client") || strings.Contains(recvLower, "group") {
						pkgState.hasPause = true
						funcHasPause = true
					}
				} else {
					pkgState.hasPause = true
					funcHasPause = true
				}
			}

			if isGoTransportCommitCall(method, recvLower, hasKafkaImp, hasNATSImp) {
				commits = append(commits, commitCall{
					pos:  node.Pos(),
					line: fset.Position(node.Pos()).Line,
					api:  method,
				})
			}

			if reGoPartialFilterIdent.MatchString(method) {
				funcHasPartialFilter = true
			}

		case *ast.Ident:
			if reGoPartialFilterIdent.MatchString(node.Name) {
				funcHasPartialFilter = true
			}

		case *ast.BinaryExpr:
			// Partial-batch length comparison: len(processed) != len(records) or len(processed) < len(records)
			if node.Op == token.NEQ || node.Op == token.LSS || node.Op == token.GTR || node.Op == token.LEQ || node.Op == token.GEQ {
				if isGoLenCall(node.X) && isGoLenCall(node.Y) {
					funcHasPartialFilter = true
				}
			}

		case *ast.ForStmt:
			if goLoopLooksLikeInPlaceRetry(node.Cond, node.Body) {
				funcHasInPlaceRetry = true
			}
		case *ast.RangeStmt:
			if goLoopLooksLikeInPlaceRetry(nil, node.Body) {
				funcHasInPlaceRetry = true
			}
		}
	})

	if funcHasInPlaceRetry || (funcHasPause && hasGoAnyRetryLoop(fn.Body)) {
		pkgState.hasInPlaceRetry = true
	}

	if len(commits) == 0 {
		return
	}

	// Second pass: check if there is an error-skipping loop or pre-commit error skip feeding commit.
	firstCommitPos := commits[0].pos
	lastCommitPos := commits[len(commits)-1].pos
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok {
			return
		}
		if !goCondLooksLikeErrorOrFailure(ifStmt.Cond) {
			return
		}
		inLoop := hasAncestor[*ast.ForStmt](parents) || hasAncestor[*ast.RangeStmt](parents)
		hasSkipBranch := goBlockHasBranch(ifStmt.Body, token.CONTINUE, token.BREAK) ||
			(ifStmt.Pos() < lastCommitPos && goBlockHasReturn(ifStmt.Body))
		if inLoop && hasSkipBranch {
			funcHasErrorSkip = true
			return
		}
		// Pre-commit early return when partial batch check fails (e.g. if !ok { return }).
		if !inLoop && ifStmt.Pos() < firstCommitPos && goBlockHasReturn(ifStmt.Body) && funcHasPartialFilter {
			funcHasErrorSkip = true
		}
	})

	// Also detect loop appending successful items to a slice when errors are skipped.
	if !funcHasPartialFilter && !funcHasErrorSkip {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			var loopBody *ast.BlockStmt
			switch lp := n.(type) {
			case *ast.ForStmt:
				loopBody = lp.Body
			case *ast.RangeStmt:
				loopBody = lp.Body
			default:
				return true
			}
			if loopBody != nil && goLoopConditionallyAppendsBeforeCommit(loopBody) {
				funcHasPartialFilter = true
				return false
			}
			return true
		})
	}

	if !funcHasPartialFilter && !funcHasErrorSkip {
		return
	}

	// Record one candidate per function at the first commit site so output stays clean and actionable.
	c := commits[0]
	tracker.candidates = append(tracker.candidates, commitHazardCandidate{
		pkgKey: pkgKey,
		file:   relPath,
		line:   c.line,
		api:    c.api,
		quote:  lineAt(lines, c.line),
	})
}

func isGoTransportCommitCall(method, recvLower string, hasKafkaImp, hasNATSImp bool) bool {
	if goKafkaCommitMethods[method] {
		return true
	}
	if method == "Commit" {
		// Guard against SQL tx.Commit() / db.Commit()!
		if strings.Contains(recvLower, "tx") || strings.Contains(recvLower, "db") || strings.Contains(recvLower, "sql") || strings.Contains(recvLower, "gorm") {
			return false
		}
		return hasKafkaImp || strings.Contains(recvLower, "kafka") || strings.Contains(recvLower, "consumer") || strings.Contains(recvLower, "sess") || strings.Contains(recvLower, "sarama")
	}
	if hasNATSImp && (method == "AckAll" || method == "AckSync" || method == "Ack") {
		return true
	}
	return false
}

func isGoLenCall(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && id.Name == "len"
}

func goLoopLooksLikeInPlaceRetry(cond ast.Expr, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	hasRetryKeyword := false
	hasTimerOrBackoff := false
	hasWorkOrCommit := false
	hasPauseCall := false
	isMainConsumeChannelLoop := false

	if cond != nil && reGoRetryLoopHint.MatchString(exprText(cond)) {
		hasRetryKeyword = true
	}

	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.Ident:
			if reGoRetryLoopHint.MatchString(node.Name) {
				hasRetryKeyword = true
			}
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				m := sel.Sel.Name
				if goPauseMethods[m] {
					hasPauseCall = true
				}
				if m == "Sleep" || m == "After" || m == "NewTimer" || m == "NewTicker" || strings.Contains(strings.ToLower(m), "backoff") {
					hasTimerOrBackoff = true
				}
				if goKafkaCommitMethods[m] || strings.Contains(strings.ToLower(m), "process") || strings.Contains(strings.ToLower(m), "handle") || strings.Contains(strings.ToLower(m), "retry") {
					hasWorkOrCommit = true
				}
				if reGoRetryLoopHint.MatchString(m) {
					hasRetryKeyword = true
				}
			}
		case *ast.CommClause:
			if node.Comm != nil {
				if as, ok := node.Comm.(*ast.AssignStmt); ok {
					for _, rhs := range as.Rhs {
						if un, ok := rhs.(*ast.UnaryExpr); ok && un.Op == token.ARROW {
							txt := strings.ToLower(exprText(un.X))
							if strings.Contains(txt, "records") || strings.Contains(txt, "messages") {
								isMainConsumeChannelLoop = true
							}
							if strings.Contains(txt, "timer") || strings.Contains(txt, "ticker") || strings.Contains(txt, "backoff") || strings.Contains(txt, "after") || strings.Contains(txt, ".c") {
								hasTimerOrBackoff = true
							}
						}
					}
				} else if es, ok := node.Comm.(*ast.ExprStmt); ok {
					if un, ok := es.X.(*ast.UnaryExpr); ok && un.Op == token.ARROW {
						txt := strings.ToLower(exprText(un.X))
						if strings.Contains(txt, "timer") || strings.Contains(txt, "ticker") || strings.Contains(txt, "backoff") || strings.Contains(txt, "after") || strings.Contains(txt, ".c") {
							hasTimerOrBackoff = true
						}
					}
				}
			}
		}
		return true
	})

	if isMainConsumeChannelLoop && !hasTimerOrBackoff && !hasPauseCall {
		return false
	}
	return (hasPauseCall && (hasWorkOrCommit || hasTimerOrBackoff || hasRetryKeyword)) ||
		(hasTimerOrBackoff && (hasWorkOrCommit || hasRetryKeyword)) ||
		(hasRetryKeyword && hasWorkOrCommit)
}

func hasGoAnyRetryLoop(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if fs, ok := n.(*ast.ForStmt); ok {
			if goLoopLooksLikeInPlaceRetry(fs.Cond, fs.Body) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func goCondLooksLikeErrorOrFailure(cond ast.Expr) bool {
	matched := false
	ast.Inspect(cond, func(n ast.Node) bool {
		if matched {
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.NEQ || node.Op == token.EQL {
				l := strings.ToLower(exprText(node.X))
				r := strings.ToLower(exprText(node.Y))
				if (strings.Contains(l, "err") && r == "nil") || (strings.Contains(r, "err") && l == "nil") {
					matched = true
				}
			}
		case *ast.UnaryExpr:
			if node.Op == token.NOT {
				txt := strings.ToLower(exprText(node.X))
				if txt == "ok" || strings.Contains(txt, "ok") || strings.Contains(txt, "success") || strings.Contains(txt, "valid") {
					matched = true
				}
			}
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				m := strings.ToLower(sel.Sel.Name)
				if m == "failure" || m == "failed" || m == "iserr" || m == "haserror" || m == "isretryable" {
					matched = true
				}
			}
		case *ast.Ident:
			lower := strings.ToLower(node.Name)
			if lower == "failed" || lower == "retryable" || lower == "haserr" || lower == "haserror" {
				matched = true
			}
		}
		return true
	})
	return matched
}

func goBlockHasBranch(body *ast.BlockStmt, toks ...token.Token) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if br, ok := n.(*ast.BranchStmt); ok {
			for _, tok := range toks {
				if br.Tok == tok {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

func goBlockHasReturn(body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.ReturnStmt); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

func goLoopConditionallyAppendsBeforeCommit(loopBody *ast.BlockStmt) bool {
	hasAppend := false
	hasIf := false
	ast.Inspect(loopBody, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "append" {
				hasAppend = true
			}
		case *ast.IfStmt:
			if goCondLooksLikeErrorOrFailure(node.Cond) {
				hasIf = true
			}
		}
		return true
	})
	return hasAppend && hasIf
}

func scanGoFuncAsyncEmit(col *ruleCollector, fset *token.FileSet, fn *ast.FuncDecl, imports map[string]string, hasErrgroupImp bool, relPath string, lines []string) {
	type asyncEmitSite struct {
		node    ast.Node
		parents []ast.Node
		pos     token.Pos
		endPos  token.Pos
		line    int
		target  string
	}
	type fallibleSite struct {
		node    ast.Node
		parents []ast.Node
		pos     token.Pos
		target  string
	}

	var emits []asyncEmitSite
	var fallibles []fallibleSite

	// Walk function body, collecting async emissions and recording their byte spans so
	// calls *inside* an async goroutine/errgroup closure are not counted as subsequent handler calls.
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		switch node := n.(type) {
		case *ast.GoStmt:
			if target := findGoEmitCallInNode(node.Call, imports); target != "" {
				emits = append(emits, asyncEmitSite{
					node:    node,
					parents: append([]ast.Node(nil), parents...),
					pos:     node.Pos(),
					endPos:  node.End(),
					line:    fset.Position(node.Pos()).Line,
					target:  target,
				})
			}
		case *ast.CallExpr:
			if isGoErrgroupGoCall(node, hasErrgroupImp) {
				if target := findGoEmitCallInNode(node.Args[0], imports); target != "" {
					emits = append(emits, asyncEmitSite{
						node:    node,
						parents: append([]ast.Node(nil), parents...),
						pos:     node.Pos(),
						endPos:  node.End(),
						line:    fset.Position(node.Pos()).Line,
						target:  target,
					})
				}
			}
		}
	})

	if len(emits) == 0 {
		return
	}

	isInsideAsyncEmit := func(pos token.Pos) bool {
		for _, e := range emits {
			if pos >= e.pos && pos <= e.endPos {
				return true
			}
		}
		return false
	}

	// Collect subsequent fallible DB/Redis/HTTP/service calls in the same function.
	walkGoNodeWithParents(fn.Body, nil, func(n ast.Node, parents []ast.Node) {
		if isInsideAsyncEmit(n.Pos()) || hasAncestor[*ast.DeferStmt](parents) {
			return
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return
		}
		if isInsideGoLogger(parents, imports) || isInsideGoTelemetry(parents) {
			return
		}
		target := classifyGoFallibleCall(call, parents, imports)
		if target == "" {
			return
		}
		fallibles = append(fallibles, fallibleSite{
			node:    call,
			parents: append([]ast.Node(nil), parents...),
			pos:     call.Pos(),
			target:  target,
		})
	})

	if len(fallibles) == 0 {
		return
	}

	// Verify whether each async emit is followed by a fallible call in reachable control flow.
	for _, em := range emits {
		for _, fb := range fallibles {
			if fb.pos <= em.endPos {
				continue
			}
			if !goNodesMutuallyExclusive(em.node, em.parents, fb.node, fb.parents) {
				col.addRule(RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, relPath, em.line, ConfidenceMedium,
					fmt.Sprintf("[%s] Architectural ambiguity (not an automatic bug): async emit (%s) precedes fallible call (%s) in %s",
						RuleIDAsyncEmitBeforeFallibleCall, em.target, fb.target, fn.Name.Name),
					lineAt(lines, em.line),
					suggestedAsyncEmitContract,
				)
				break
			}
		}
	}
}

func isGoErrgroupGoCall(call *ast.CallExpr, hasErrgroupImp bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Go" || len(call.Args) != 1 {
		return false
	}
	if _, isFunc := call.Args[0].(*ast.FuncLit); !isFunc {
		return false
	}
	recv := strings.ToLower(exprText(sel.X))
	return hasErrgroupImp || recv == "eg" || recv == "g" || strings.Contains(recv, "group")
}

func findGoEmitCallInNode(root ast.Node, imports map[string]string) string {
	var found string
	ast.Inspect(root, func(n ast.Node) bool {
		if found != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if isInsideGoLogger([]ast.Node{call}, imports) || isInsideGoTelemetry([]ast.Node{call}) {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		method := sel.Sel.Name
		recv := exprText(sel.X)
		recvLower := strings.ToLower(recv)
		if method == "Close" || method == "Flush" || method == "Ping" || method == "Wait" || method == "End" {
			return true
		}
		if reGoEmitMethod.MatchString(method) {
			if method == "Send" || method == "Post" || method == "Do" {
				if reGoEmitReceiver.MatchString(recvLower) || strings.Contains(recvLower, "http") || strings.Contains(recvLower, "client") {
					found = recv + "." + method
					return false
				}
				return true
			}
			found = recv + "." + method
			return false
		}
		if (reGoEmitReceiver.MatchString(recvLower) || strings.Contains(recvLower, "http")) && (method == "Do" || method == "Put" || method == "Patch" || method == "Request") {
			found = recv + "." + method
			return false
		}
		return true
	})
	return found
}

func classifyGoFallibleCall(call *ast.CallExpr, parents []ast.Node, imports map[string]string) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	method := sel.Sel.Name
	if method == "Wait" || method == "Close" || method == "Flush" || method == "End" ||
		method == "Error" || method == "Failure" || method == "Value" || method == "Err" ||
		method == "ErrorCode" || method == "ErrorMessage" || method == "IsRetryable" {
		return ""
	}
	recv := exprText(sel.X)
	recvLower := strings.ToLower(recv)
	if id, ok := sel.X.(*ast.Ident); ok {
		if reGoIgnoreFalliblePkg.MatchString(id.Name) {
			return ""
		}
		if pkgPath := imports[id.Name]; pkgPath == "encoding/json" || pkgPath == "fmt" || pkgPath == "time" || pkgPath == "errors" || pkgPath == "strings" || pkgPath == "strconv" {
			return ""
		}
	}
	if reGoEmitMethod.MatchString(method) && reGoEmitReceiver.MatchString(recvLower) {
		return ""
	}
	looksFallibleTarget := reGoFallibleMethod.MatchString(method) || reGoFallibleReceiver.MatchString(recvLower)
	if !looksFallibleTarget {
		return ""
	}
	// Check whether the call's error/Result return value is captured, returned, or chained with .Err().
	if len(parents) == 0 {
		return ""
	}
	for i := len(parents) - 1; i >= 0; i-- {
		switch p := parents[i].(type) {
		case *ast.SelectorExpr:
			// e.g. rdb.ZAdd(...).Err()
			if p.Sel.Name == "Err" || p.Sel.Name == "Result" {
				return recv + "." + method
			}
		case *ast.AssignStmt:
			for _, lhs := range p.Lhs {
				name := strings.ToLower(exprText(lhs))
				if name == "err" || strings.HasSuffix(name, "err") || strings.Contains(name, "result") || strings.Contains(name, "res") || strings.Contains(name, "resp") {
					return recv + "." + method
				}
			}
			return ""
		case *ast.ReturnStmt:
			return recv + "." + method
		case *ast.IfStmt:
			if goCondLooksLikeErrorOrFailure(p.Cond) {
				return recv + "." + method
			}
			return ""
		case *ast.BlockStmt:
			return ""
		}
	}
	return ""
}

func goNodesMutuallyExclusive(a ast.Node, aParents []ast.Node, b ast.Node, bParents []ast.Node) bool {
	aChain := append(append([]ast.Node(nil), aParents...), a)
	bChain := append(append([]ast.Node(nil), bParents...), b)
	maxCommon := len(aChain)
	if len(bChain) < maxCommon {
		maxCommon = len(bChain)
	}
	lcaIdx := -1
	for i := 0; i < maxCommon; i++ {
		if aChain[i] == bChain[i] {
			lcaIdx = i
		} else {
			break
		}
	}
	if lcaIdx < 0 || lcaIdx+1 >= len(aChain) || lcaIdx+1 >= len(bChain) {
		return false
	}
	switch lca := aChain[lcaIdx].(type) {
	case *ast.IfStmt:
		aNext := aChain[lcaIdx+1]
		bNext := bChain[lcaIdx+1]
		if (aNext == lca.Body && bNext == lca.Else) || (aNext == lca.Else && bNext == lca.Body) {
			return true
		}
	case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		if aChain[lcaIdx+1] != bChain[lcaIdx+1] {
			return true
		}
	}
	return false
}

// --- Rust transport scanner ---

var (
	reRustTransportCtx  = regexp.MustCompile(`\b(?:rdkafka|StreamConsumer|BaseConsumer|CommitMode|commit_message|commit_consumer_state|store_offset|store_offsets|async_nats|jetstream)\b`)
	reRustCommitCall    = regexp.MustCompile(`\.(commit_message|commit_consumer_state|commit|store_offset|store_offsets|ack_all|double_ack|ack)\s*\(`)
	reRustRewindCall    = regexp.MustCompile(`\.(?:seek|seek_partitions|assign|nak|ack_with)\s*\(|AckKind::Nak`)
	reRustPauseCall     = regexp.MustCompile(`\.(?:pause|pause_partitions)\s*\(`)
	reRustRetryLoopLine = regexp.MustCompile(`(?i)\b(?:retry|backoff|pending|remaining|sleep|interval|tokio::select!)`)
	reRustPartialFilter = regexp.MustCompile(`(?i)(?:\.len\s*\(\s*\)\s*(?:!=|<)|commitable|committable|max_offset|last_ok|processed|unprocessed|\.filter\s*\(|\.retain\s*\()`)
	reRustErrorSkip     = regexp.MustCompile(`(?:Err\s*\(|\.is_err\s*\(\s*\)|\.is_none\s*\(\s*\))`)
	reRustTokioSpawn    = regexp.MustCompile(`\b(?:tokio::(?:task::)?spawn|actix_rt::spawn)\s*\(`)
	reRustEmitCall      = regexp.MustCompile(`(?i)(?:\.(?:send|send_result|publish|produce|emit|post|put)\s*\(|\b(?:producer|publisher|kafka|nats|jetstream)\b)`)
	reRustFallibleCall  = regexp.MustCompile(`(?is)(?:(?:sqlx::|redis|db\.|pool\.|tx\.|client\.|cache\.|store\.|repo\.)[^;]*\?|\.(?:execute|query|query_as|fetch_one|fetch_all|fetch_optional|zadd|set|hset|del|insert|update|delete|post|put|patch)\s*\([^;]*\?)`)
)

func scanRustTransportRules(col *ruleCollector, relPath, stripped string, lines, rawLines []string, nonTestMask []bool) {
	hasSpawn := strings.Contains(stripped, "spawn")
	hasCtxHint := strings.Contains(stripped, "rdkafka") ||
		strings.Contains(stripped, "Consumer") ||
		strings.Contains(stripped, "CommitMode") ||
		strings.Contains(stripped, "commit_message") ||
		strings.Contains(stripped, "commit_consumer_state") ||
		strings.Contains(stripped, "store_offset") ||
		strings.Contains(stripped, "async_nats") ||
		strings.Contains(stripped, "jetstream")
	if !hasSpawn && !hasCtxHint {
		return
	}

	// Build non-test source text for file/module-level containment checks.
	var nonTestJoined strings.Builder
	for i, l := range lines {
		if i < len(nonTestMask) && nonTestMask[i] {
			nonTestJoined.WriteString(l)
			nonTestJoined.WriteByte('\n')
		}
	}
	nonTestSrc := nonTestJoined.String()
	hasTransportCtx := reRustTransportCtx.MatchString(nonTestSrc)
	hasTokioSpawn := hasSpawn && reRustTokioSpawn.MatchString(nonTestSrc)
	if !hasTransportCtx && !hasTokioSpawn {
		return
	}
	hasRewind := reRustRewindCall.MatchString(nonTestSrc)
	hasPause := reRustPauseCall.MatchString(nonTestSrc)
	hasInPlaceRetry := hasPause && hasBraceBlockRetryLoop(lines, nonTestMask, reRustRetryLoopLine)

	blocks := extractBraceFuncBlocks(lines, nonTestMask, reRustFnDecl)
	for _, blk := range blocks {
		if hasTransportCtx && !hasRewind && !(hasPause && hasInPlaceRetry) {
			scanRustBlockCommitHazard(col, relPath, blk, lines, rawLines)
		}
		if hasTokioSpawn {
			scanRustBlockAsyncEmit(col, relPath, blk, lines, rawLines)
		}
	}
	if hasTransportCtx && !isRustTestPath(relPath) {
		for i, l := range lines {
			if i < len(nonTestMask) && !nonTestMask[i] {
				continue
			}
			if m := reRustKafkaBatch.FindString(l); m != "" {
				col.addRule(RuleKindTransport, RuleIDBatchFramingEquivalence, relPath, i+1, ConfidenceMedium,
					fmt.Sprintf("[%s] Kafka batch consumer detected via %s; split/merge framing verifies batch handling equivalence", RuleIDBatchFramingEquivalence, strings.TrimSpace(m)),
					rawLines[i],
					suggestedBatchFramingContract,
				)
				break
			}
		}
	}
}

var reRustKafkaBatch = regexp.MustCompile(`(?:\bVec\s*<\s*(?:BorrowedMessage|OwnedMessage)\b|&\s*\[\s*BorrowedMessage\b|\.(?:recv_batch|next_batch|store_offsets)\s*\()`)

type funcBlock struct {
	name      string
	startLine int // 0-based index
	endLine   int // 0-based inclusive index
}

func extractBraceFuncBlocks(lines []string, mask []bool, reHeader *regexp.Regexp) []funcBlock {
	var blocks []funcBlock
	for i := 0; i < len(lines); i++ {
		if mask != nil && (i >= len(mask) || !mask[i]) {
			continue
		}
		m := reHeader.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		name := "handler"
		for g := 1; g < len(m); g++ {
			if strings.TrimSpace(m[g]) != "" {
				name = strings.TrimSpace(m[g])
				break
			}
		}
		depth := 0
		opened := false
		endIdx := i
		for j := i; j < len(lines); j++ {
			if mask != nil && (j >= len(mask) || !mask[j]) {
				break
			}
			opens := strings.Count(lines[j], "{")
			closes := strings.Count(lines[j], "}")
			if opens > 0 {
				opened = true
			}
			depth += opens - closes
			endIdx = j
			if opened && depth <= 0 {
				break
			}
		}
		if opened {
			blocks = append(blocks, funcBlock{name: name, startLine: i, endLine: endIdx})
		}
	}
	return blocks
}

func hasBraceBlockRetryLoop(lines []string, mask []bool, reHint *regexp.Regexp) bool {
	inLoop := false
	loopDepth := 0
	depth := 0
	for i, l := range lines {
		if mask != nil && (i >= len(mask) || !mask[i]) {
			continue
		}
		trimmed := strings.TrimSpace(l)
		if !inLoop && (strings.HasPrefix(trimmed, "loop") || strings.HasPrefix(trimmed, "while ") || strings.HasPrefix(trimmed, "for ")) {
			inLoop = true
			loopDepth = depth
		}
		if inLoop && reHint.MatchString(l) {
			return true
		}
		depth += strings.Count(l, "{") - strings.Count(l, "}")
		if inLoop && depth <= loopDepth && strings.Contains(l, "}") {
			inLoop = false
		}
	}
	return false
}

func scanRustBlockCommitHazard(col *ruleCollector, relPath string, blk funcBlock, lines, rawLines []string) {
	commitLine := -1
	commitAPI := ""
	hasPartialOrSkip := false
	inLoop := false
	sawErrInLoop := false

	for i := blk.startLine; i <= blk.endLine; i++ {
		l := lines[i]
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "for ") || strings.HasPrefix(trimmed, "while ") || strings.HasPrefix(trimmed, "loop") {
			inLoop = true
		}
		if reRustPartialFilter.MatchString(l) {
			hasPartialOrSkip = true
		}
		if inLoop && reRustErrorSkip.MatchString(l) {
			sawErrInLoop = true
		}
		if inLoop && sawErrInLoop && (strings.Contains(l, "continue") || strings.Contains(l, "break") || strings.Contains(l, "return")) {
			hasPartialOrSkip = true
		}
		if m := reRustCommitCall.FindStringSubmatch(l); m != nil && commitLine < 0 {
			// Avoid flagging SQL tx.commit() in Rust files that also import Kafka/NATS.
			lower := strings.ToLower(l)
			if m[1] == "commit" && (strings.Contains(lower, "tx.commit") || strings.Contains(lower, "txn.commit") || strings.Contains(lower, "transaction")) {
				continue
			}
			commitLine = i
			commitAPI = m[1]
		}
	}

	if commitLine >= 0 && hasPartialOrSkip {
		col.addRule(RuleKindTransport, RuleIDCommitWithoutCursorRewind, relPath, commitLine+1, ConfidenceHigh,
			fmt.Sprintf("[%s] Partial-batch or error-skipping commit via %s without cursor rewind (seek/nak) or pause+retry loop", RuleIDCommitWithoutCursorRewind, commitAPI),
			rawLines[commitLine],
			suggestedOffsetSafetyContract,
		)
	}
}

func scanRustBlockAsyncEmit(col *ruleCollector, relPath string, blk funcBlock, lines, rawLines []string) {
	for i := blk.startLine; i <= blk.endLine; i++ {
		if !reRustTokioSpawn.MatchString(lines[i]) {
			continue
		}
		// Find extent of tokio::spawn(...) call.
		parenDepth := 0
		spawnEnd := i
		hasEmit := false
		for j := i; j <= blk.endLine; j++ {
			if reRustEmitCall.MatchString(lines[j]) {
				hasEmit = true
			}
			parenDepth += strings.Count(lines[j], "(") - strings.Count(lines[j], ")")
			spawnEnd = j
			if parenDepth <= 0 {
				break
			}
		}
		if !hasEmit {
			continue
		}
		if spawnEnd+1 <= blk.endLine {
			rest := strings.Join(lines[spawnEnd+1:blk.endLine+1], "\n")
			if reRustFallibleCall.MatchString(rest) {
				col.addRule(RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, relPath, i+1, ConfidenceMedium,
					fmt.Sprintf("[%s] Architectural ambiguity (not an automatic bug): async tokio::spawn emit precedes fallible call in %s",
						RuleIDAsyncEmitBeforeFallibleCall, blk.name),
					rawLines[i],
					suggestedAsyncEmitContract,
				)
				return
			}
		}
	}
}

// --- TypeScript / JavaScript transport scanner ---

var (
	reTSTransportCtx   = regexp.MustCompile(`\b(?:kafkajs|eachBatch|eachMessage|commitOffsets|commitOffsetsIfNecessary|resolveOffset)\b`)
	reTSCommitCall     = regexp.MustCompile(`(?:\b[A-Za-z_$][\w$.]*\.(commitOffsets|commitOffsetsIfNecessary)\s*\(|\b(resolveOffset)\s*\()`)
	reTSRewindCall     = regexp.MustCompile(`\.\s*seek\s*\(`)
	reTSPauseCall      = regexp.MustCompile(`\.\s*pause\s*\(`)
	reTSRetryLoopHint  = regexp.MustCompile(`(?i)\b(?:retry|backoff|pending|remaining|sleep|setTimeout|delay)\b`)
	reTSPartialFilter  = regexp.MustCompile(`(?i)(?:\.length\s*(?:!==?|!=|<)|commitable|committable|maxOffset|lastOk|processed|unprocessed|\.filter\s*\()`)
	reTSErrorSkip      = regexp.MustCompile(`(?:\bcatch\b|\bif\s*\([^)]*(?:err|!ok|failed|failure))`)
	reTSFuncBlockStart = regexp.MustCompile(`(?:(?:async\s+)?function\s+([A-Za-z_$][\w$]*)\s*\(|([A-Za-z_$][\w$]*)\s*:\s*(?:async\s*)?\([^)]*\)(?:\s*:\s*[^={]+)?\s*=>\s*\{|(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*(?:async\s*)?\([^)]*\)(?:\s*:\s*[^={]+)?\s*=>\s*\{|^\s*(?:public|private|protected)?\s*(?:async\s+)?([A-Za-z_$][\w$]*)\s*\([^)]*\)(?:\s*:\s*[^={]+)?\s*\{|(?:async\s*)?\([^)]*\)(?:\s*:\s*[^={]+)?\s*=>\s*\{)`)
	reTSControlKw      = regexp.MustCompile(`^(?:if|for|while|switch|catch|with)$`)
	reTSVoidEmit       = regexp.MustCompile(`\bvoid\s+[A-Za-z_$][\w$.]*\.(?:send|sendBatch|publish|produce|emit|post|fetch)\s*\(`)
	reTSUnawaitedEmit  = regexp.MustCompile(`^\s*[A-Za-z_$][\w$.]*(?:producer|publisher|kafka|nats|broker|queue|emitter)[\w$.]*\.(?:send|sendBatch|publish|produce|emit)\s*\(`)
	reTSFallibleCall   = regexp.MustCompile(`\bawait\s+(?:[A-Za-z_$][\w$.]*\.(?:query|execute|exec|insert|update|delete|create|upsert|save|zadd|set|setnx|hset|del|incr|post|put|patch|fetch|commit)\s*\(|fetch\s*\()`)
)

func scanTSTransportRules(col *ruleCollector, relPath, stripped string, lines, rawLines []string) {
	hasAsyncEmitHint := strings.Contains(stripped, "void ") ||
		containsFoldASCII(stripped, "producer") ||
		containsFoldASCII(stripped, "publisher") ||
		containsFoldASCII(stripped, "kafka") ||
		containsFoldASCII(stripped, "nats") ||
		containsFoldASCII(stripped, "broker") ||
		containsFoldASCII(stripped, "queue") ||
		containsFoldASCII(stripped, "emitter")
	hasCtxHint := strings.Contains(stripped, "kafkajs") ||
		strings.Contains(stripped, "eachBatch") ||
		strings.Contains(stripped, "eachMessage") ||
		strings.Contains(stripped, "commitOffsets") ||
		strings.Contains(stripped, "resolveOffset")
	if !hasAsyncEmitHint && !hasCtxHint {
		return
	}

	hasTransportCtx := hasCtxHint && reTSTransportCtx.MatchString(stripped)
	hasVoidOrUnawaited := hasAsyncEmitHint && (reTSVoidEmit.MatchString(stripped) || reTSUnawaitedEmit.MatchString(stripped))
	if !hasTransportCtx && !hasVoidOrUnawaited {
		return
	}
	hasRewind := hasTransportCtx && reTSRewindCall.MatchString(stripped)
	hasPause := hasTransportCtx && reTSPauseCall.MatchString(stripped)
	hasInPlaceRetry := hasPause && hasBraceBlockRetryLoop(lines, nil, reTSRetryLoopHint)

	rawBlocks := extractBraceFuncBlocks(lines, nil, reTSFuncBlockStart)
	var blocks []funcBlock
	for _, b := range rawBlocks {
		if reTSControlKw.MatchString(b.name) {
			continue
		}
		blocks = append(blocks, b)
	}
	if len(blocks) == 0 && len(lines) > 0 {
		blocks = []funcBlock{{name: "module", startLine: 0, endLine: len(lines) - 1}}
	}

	for _, blk := range blocks {
		if hasTransportCtx && !hasRewind && !(hasPause && hasInPlaceRetry) {
			scanTSBlockCommitHazard(col, relPath, blk, lines, rawLines)
		}
		if hasVoidOrUnawaited {
			scanTSBlockAsyncEmit(col, relPath, blk, lines, rawLines)
		}
	}
	if hasTransportCtx && !isTSTestPath(relPath) {
		for i, l := range lines {
			if m := reTSKafkaBatch.FindString(l); m != "" {
				col.addRule(RuleKindTransport, RuleIDBatchFramingEquivalence, relPath, i+1, ConfidenceMedium,
					fmt.Sprintf("[%s] Kafka batch consumer detected via %s; split/merge framing verifies batch handling equivalence", RuleIDBatchFramingEquivalence, strings.TrimSpace(m)),
					rawLines[i],
					suggestedBatchFramingContract,
				)
				break
			}
		}
	}
}

var reTSKafkaBatch = regexp.MustCompile(`\b(?:eachBatch|eachBatchAutoResolve)\b`)

func scanTSBlockCommitHazard(col *ruleCollector, relPath string, blk funcBlock, lines, rawLines []string) {
	commitLine := -1
	commitAPI := ""
	hasPartialOrSkip := false
	inLoop := false
	sawErrInLoop := false

	for i := blk.startLine; i <= blk.endLine; i++ {
		l := lines[i]
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, "for ") || strings.HasPrefix(trimmed, "for(") || strings.HasPrefix(trimmed, "while ") || strings.HasPrefix(trimmed, "while(") {
			inLoop = true
		}
		if reTSPartialFilter.MatchString(l) {
			hasPartialOrSkip = true
		}
		if inLoop && reTSErrorSkip.MatchString(l) {
			sawErrInLoop = true
		}
		if inLoop && sawErrInLoop && (strings.Contains(l, "continue") || strings.Contains(l, "break") || strings.Contains(l, "return")) {
			hasPartialOrSkip = true
		}
		if m := reTSCommitCall.FindStringSubmatch(l); m != nil && commitLine < 0 {
			api := m[1]
			if api == "" {
				api = m[2]
			}
			commitLine = i
			commitAPI = api
		}
	}

	if commitLine >= 0 && hasPartialOrSkip {
		col.addRule(RuleKindTransport, RuleIDCommitWithoutCursorRewind, relPath, commitLine+1, ConfidenceHigh,
			fmt.Sprintf("[%s] Partial-batch or error-skipping commit via %s without cursor rewind (seek) or pause+retry loop", RuleIDCommitWithoutCursorRewind, commitAPI),
			rawLines[commitLine],
			suggestedOffsetSafetyContract,
		)
	}
}

func scanTSBlockAsyncEmit(col *ruleCollector, relPath string, blk funcBlock, lines, rawLines []string) {
	for i := blk.startLine; i <= blk.endLine; i++ {
		l := lines[i]
		isVoid := reTSVoidEmit.MatchString(l)
		isUnawaited := !strings.Contains(l, "await ") && !strings.Contains(l, "return ") && reTSUnawaitedEmit.MatchString(l)
		if !isVoid && !isUnawaited {
			continue
		}
		for k := i + 1; k <= blk.endLine; k++ {
			if reTSFallibleCall.MatchString(lines[k]) {
				col.addRule(RuleKindTransport, RuleIDAsyncEmitBeforeFallibleCall, relPath, i+1, ConfidenceMedium,
					fmt.Sprintf("[%s] Architectural ambiguity (not an automatic bug): fire-and-forget emit precedes fallible call in %s",
						RuleIDAsyncEmitBeforeFallibleCall, blk.name),
					rawLines[i],
					suggestedAsyncEmitContract,
				)
				return
			}
		}
	}
}

// --- Python transport scanner ---

var (
	rePyTransportCtx  = regexp.MustCompile(`\b(?:confluent_kafka|aiokafka|AIOKafkaConsumer|KafkaConsumer|TopicPartition|store_offsets|getmany)\b`)
	rePyCommitCall    = regexp.MustCompile(`([A-Za-z_][\w.]*)\.(commit|store_offsets)\s*\(`)
	rePyRewindCall    = regexp.MustCompile(`\.\s*seek\s*\(`)
	rePyPauseCall     = regexp.MustCompile(`\.\s*pause\s*\(`)
	rePyRetryLoopHint = regexp.MustCompile(`(?i)\b(?:retry|backoff|pending|remaining|sleep)\b`)
	rePyPartialFilter = regexp.MustCompile(`(?i)(?:len\s*\([^)]+\)\s*(?:!=|<)\s*len\s*\(|commitable|committable|max_offset|last_ok|processed|unprocessed)`)
	rePyErrorSkip     = regexp.MustCompile(`(?:\bexcept\b|\bif\s+[^\n]*(?:err|not\s+ok|failed|failure))`)
	rePyDefStart      = regexp.MustCompile(`^(\s*)(?:async\s+)?def\s+([A-Za-z_][\w]*)\s*\(`)
	rePyKafkaBatch    = regexp.MustCompile(`\.(?:consume|getmany)\s*\(|\bcommit\s*\([^)]*\boffsets=`)
)

func scanPythonTransportRules(col *ruleCollector, relPath, src string, rawLines []string) {
	if !strings.Contains(src, "kafka") &&
		!strings.Contains(src, "Kafka") &&
		!strings.Contains(src, "TopicPartition") &&
		!strings.Contains(src, "store_offsets") &&
		!strings.Contains(src, "getmany") {
		return
	}
	codeLines := make([]string, len(rawLines))
	for i, orig := range rawLines {
		if strings.Contains(orig, "#") {
			codeLines[i] = stripPythonLineComment(orig)
		} else {
			codeLines[i] = orig
		}
	}
	joined := strings.Join(codeLines, "\n")
	if !rePyTransportCtx.MatchString(joined) {
		return
	}
	hasRewind := rePyRewindCall.MatchString(joined)
	hasPause := rePyPauseCall.MatchString(joined)
	hasInPlaceRetry := hasPause && hasPythonRetryLoop(codeLines)
	if !isPythonTestPath(relPath) {
		for i, l := range codeLines {
			if m := rePyKafkaBatch.FindString(l); m != "" {
				col.addRule(RuleKindTransport, RuleIDBatchFramingEquivalence, relPath, i+1, ConfidenceMedium,
					fmt.Sprintf("[%s] Kafka batch consumer detected via %s; split/merge framing verifies batch handling equivalence", RuleIDBatchFramingEquivalence, strings.TrimSpace(m)),
					rawLines[i],
					suggestedBatchFramingContract,
				)
				break
			}
		}
	}
	if hasRewind || (hasPause && hasInPlaceRetry) {
		return
	}

	blocks := extractPythonFuncBlocks(codeLines)
	if len(blocks) == 0 && len(codeLines) > 0 {
		blocks = []funcBlock{{name: "module", startLine: 0, endLine: len(codeLines) - 1}}
	}

	for _, blk := range blocks {
		commitLine := -1
		commitAPI := ""
		hasPartialOrSkip := false
		inLoop := false
		sawErrInLoop := false

		for i := blk.startLine; i <= blk.endLine; i++ {
			l := codeLines[i]
			trimmed := strings.TrimSpace(l)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "for ") || strings.HasPrefix(trimmed, "async for ") || strings.HasPrefix(trimmed, "while ") {
				inLoop = true
			}
			if rePyPartialFilter.MatchString(l) {
				hasPartialOrSkip = true
			}
			if inLoop && rePyErrorSkip.MatchString(l) {
				sawErrInLoop = true
			}
			if inLoop && sawErrInLoop && (strings.Contains(l, "continue") || strings.Contains(l, "break") || strings.Contains(l, "return")) {
				hasPartialOrSkip = true
			}
			if m := rePyCommitCall.FindStringSubmatch(l); m != nil && commitLine < 0 {
				recvLower := strings.ToLower(m[1])
				if strings.Contains(recvLower, "session") || strings.Contains(recvLower, "db") || strings.Contains(recvLower, "conn") || strings.Contains(recvLower, "tx") {
					continue
				}
				commitLine = i
				commitAPI = m[2]
			}
		}

		if commitLine >= 0 && hasPartialOrSkip {
			col.addRule(RuleKindTransport, RuleIDCommitWithoutCursorRewind, relPath, commitLine+1, ConfidenceHigh,
				fmt.Sprintf("[%s] Partial-batch or error-skipping commit via %s without cursor rewind (seek) or pause+retry loop", RuleIDCommitWithoutCursorRewind, commitAPI),
				rawLines[commitLine],
				suggestedOffsetSafetyContract,
			)
		}
	}
}

func hasPythonRetryLoop(codeLines []string) bool {
	inLoop := false
	loopIndent := -1
	for _, l := range codeLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " \t"))
		if inLoop && indent <= loopIndent {
			inLoop = false
		}
		if strings.HasPrefix(trimmed, "while ") || strings.HasPrefix(trimmed, "for ") || strings.HasPrefix(trimmed, "async for ") {
			inLoop = true
			loopIndent = indent
		}
		if inLoop && rePyRetryLoopHint.MatchString(l) {
			return true
		}
	}
	return false
}

func extractPythonFuncBlocks(codeLines []string) []funcBlock {
	var blocks []funcBlock
	for i := 0; i < len(codeLines); i++ {
		m := rePyDefStart.FindStringSubmatch(codeLines[i])
		if m == nil {
			continue
		}
		baseIndent := len(m[1])
		endIdx := i
		for j := i + 1; j < len(codeLines); j++ {
			trimmed := strings.TrimSpace(codeLines[j])
			if trimmed == "" {
				continue
			}
			indent := len(codeLines[j]) - len(strings.TrimLeft(codeLines[j], " \t"))
			if indent <= baseIndent {
				break
			}
			endIdx = j
		}
		blocks = append(blocks, funcBlock{name: m[2], startLine: i, endLine: endIdx})
	}
	return blocks
}
