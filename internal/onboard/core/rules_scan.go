package core

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/astfe"
	"github.com/kavachlabs/kavach/internal/scanutil"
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
	RuleIDNonAtomicTxSeam             = "non_atomic_tx_seam"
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
			if p != "." && (scanutil.ShouldSkipRulesDir(d.Name()) || (!col.wants(RuleKindTests) && scanutil.IsTestSuiteDirName(d.Name()))) {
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
			(scanutil.IsTSRuleFile(lowerName) && isTSTestPath(rel)) ||
			(ext == ".py" && isPythonTestPath(rel)) ||
			(ext == ".rs" && isRustTestPath(rel))

		if scanutil.PathHasTestSuiteDir(rel) {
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
			if scanutil.IsGeneratedGoSource(src) {
				continue
			}
			rep.FilesScanned++
			if warn := scanGoRules(col, transport, rel, rel, src); warn != "" {
				rep.Warnings = append(rep.Warnings, warn)
			}
		case scanutil.IsTSRuleFile(lowerName):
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
		// Cross-hop multi-language non-atomic transaction seam analysis via pure-Go AST frontend.
		// (async_emit_before_fallible_call is already emitted by rules_transport*.go without duplicates.)
		if g, err := astfe.BuildFS(fsys, astfe.BuildOptions{}); err == nil && g != nil {
			for _, ft := range g.FaultTargets {
				if ft.SeamKind == "async_emit_before_fallible" {
					continue
				}
				conf := ConfidenceHigh
				if ft.Provenance == astfe.ProvenanceInferred {
					conf = ConfidenceMedium
				}
				col.addRule(RuleKindTransport, RuleIDNonAtomicTxSeam, ft.File, ft.Line, conf,
					fmt.Sprintf("[%s] %s", RuleIDNonAtomicTxSeam, ft.Summary),
					ft.CallerName, ft.FaultHypothesis)
			}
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
	valid := make(map[string]bool, len(allRuleKinds))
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

func isRulesTestHelperFile(lowerName, ext string) bool {
	if ext == ".go" {
		return scanutil.HasAnyPrefix(lowerName, "test_", "mock_", "fake_") ||
			scanutil.HasAnySuffix(lowerName, "_mock.go", "_fake.go")
	}
	if scanutil.IsTSRuleFile(lowerName) {
		stem := strings.TrimSuffix(lowerName, ext)
		return scanutil.ContainsAny(lowerName, ".mock.", ".fake.") ||
			scanutil.HasAnyPrefix(lowerName, "test_", "mock_", "fake_") ||
			scanutil.HasAnySuffix(stem, "_mock", "_fake")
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
	return scanutil.HasAnyPrefix(s, "dummy", "test_") || strings.HasSuffix(s, "_test")
}

func isRuleScannableFile(name string) bool {
	lower := strings.ToLower(name)
	if scanutil.IsTSRuleFile(lower) {
		return true
	}
	switch strings.ToLower(path.Ext(lower)) {
	case ".go", ".rs", ".py", ".sql", ".yaml", ".yml", ".json", ".proto", ".md", ".mdx", ".rb":
		return true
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
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	const maxLen = 160
	if len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	return s
}

// --- Shared regex patterns & cross-language rule helpers ---

var (
	rePromisePhrase  = regexp.MustCompile(`(?i)\b(never|must\s+not|must\s+never|shall\s+not|exactly[- ]once|at[- ]most(?:\s+once)?|idempoten(?:t|cy)|atomic(?:ally)?)\b`)
	reStateName      = regexp.MustCompile(`(?i)(?:status|state|phase|stage|lifecycle)`)
	reIdempotencyKey = regexp.MustCompile(`(?i)\b(?:x-?idempotency[-_]?key|idempotency[-_]?key|idempotencykey|dedup[-_]?key)\b`)

	reSQLOnConflict = regexp.MustCompile(`(?is)\bON\s+CONFLICT\b`)
	reSQLForUpdate  = regexp.MustCompile(`(?is)\bFOR\s+(?:UPDATE|NO\s+KEY\s+UPDATE|SHARE)\b`)
	reSQLWriteDML   = regexp.MustCompile(`(?is)\b(?:INSERT\s+INTO|UPDATE\s+[A-Za-z_"` + "`" + `][\w."` + "`" + `]*\s+SET|DELETE\s+FROM)\b`)
	reSQL23505      = regexp.MustCompile(`23505|duplicate key value violates unique constraint`)

	reSQLNowFn          = regexp.MustCompile(`(?i)\b(?:NOW|CLOCK_TIMESTAMP|STATEMENT_TIMESTAMP|TRANSACTION_TIMESTAMP)\s*\(\s*\)|\bCURRENT_TIMESTAMP\b|\bDATETIME\s*\(\s*'now'\s*\)`)
	reSQLNowCompare     = regexp.MustCompile(`(?i)(?:(?:<|<=|>|>=|=|!=|<>)\s*(?:NOW|CLOCK_TIMESTAMP)\s*\(\s*\)|(?:NOW|CLOCK_TIMESTAMP)\s*\(\s*\)\s*(?:<|<=|>|>=|=|!=|<>)|(?:<|<=|>|>=|=|!=|<>)\s*CURRENT_TIMESTAMP\b|\bCURRENT_TIMESTAMP\s*(?:<|<=|>|>=|=|!=|<>)|EXTRACT\s*\(\s*EPOCH\s+FROM\s+[^)]*(?:NOW|CURRENT_TIMESTAMP))`)
	reSQLNowInterval    = regexp.MustCompile(`(?i)(?:\b(?:NOW|CLOCK_TIMESTAMP)\s*\(\s*\)|\bCURRENT_TIMESTAMP\b)\s*[+-]\s*(?:INTERVAL\b|[0-9]+)`)
	reSQLAuditSetNow    = regexp.MustCompile(`(?i)\b(?:DEFAULT\s+(?:NOW\s*\(\s*\)|CURRENT_TIMESTAMP)|(?:created_at|updated_at|deleted_at|modified_at|inserted_at|logged_at)\s*=\s*(?:NOW\s*\(\s*\)|CURRENT_TIMESTAMP))`)
	reNonSQLDotColonNow = regexp.MustCompile(`(?i)(?:\.|::)\s*(?:NOW|CLOCK_TIMESTAMP|STATEMENT_TIMESTAMP|TRANSACTION_TIMESTAMP)\s*\(\s*\)`)
	reClockContextName  = regexp.MustCompile(`(?i)(?:expir|deadline|lease|ttl|lock|valid_?until|timeout|cutoff|retry_?after|backoff)`)

	goTestNegativeName      = regexp.MustCompile(`(?i)(?:duplicate|conflict|idempoten|concurrent|race|reject|negative|overdraft|insufficient|alreadyexists|double|retry|replay|expired|lease|timeout|invalid|forbid|never)`)
	reStopwatchIdent        = regexp.MustCompile(`(?i)^(?:start|start_?time|started|started_?at|t0|t_?start|begin|begun|timer|stopwatch|now|tick)$`)
	rePayloadTimestampIdent = regexp.MustCompile(`(?i)(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|event_?time|event_?ts|msg_?time|payload_?ts|timestamp|expires?_?at|expiry|deadline|valid_?until|origin_?time)`)
	reControlFlowPrefix     = regexp.MustCompile(`\b(?:if|elif|else\s+if|while|match|return)\b`)
	reComparisonOperator    = regexp.MustCompile(`(?:<=|>=|<|>|===?|!==?)`)
)

func hasEmbeddedSQLNowHazard(s string) bool {
	if reNonSQLDotColonNow.MatchString(s) {
		return false
	}
	return reSQLNowFn.MatchString(s) && !reSQLAuditSetNow.MatchString(s) &&
		(reSQLNowCompare.MatchString(s) || reSQLNowInterval.MatchString(s))
}

func hasEmbeddedSQLOrMarkerHint(s string) bool {
	if len(s) < 5 {
		return false
	}
	return scanutil.ContainsAnyFoldASCII(s, "select ", "insert ", "update ", "delete ", "create ", "alter ", "idempoten", "dedup") ||
		strings.Contains(s, "23505") ||
		strings.Contains(s, "duplicate key value violates unique constraint")
}

func scanEmbeddedSQLAndMarkers(col *ruleCollector, relPath string, baseLine int, s string, lines []string) {
	if s == "" {
		return
	}
	if col.wants(RuleKindWrites) && reIdempotencyKey.MatchString(s) && len(s) < 80 {
		col.add(RuleKindWrites, relPath, baseLine, ConfidenceHigh,
			fmt.Sprintf("Idempotency key identifier %q", s),
			scanutil.LineAt(lines, baseLine),
			"Verify duplicate requests with the same idempotency key return first outcome without re-executing side effects",
		)
	}

	isSQL := scanutil.ContainsAnyFoldASCII(s, "select ", "insert ", "update ", "delete ", "create ", "alter ")
	if !isSQL {
		if col.wants(RuleKindWrites) && reSQL23505.MatchString(s) {
			col.add(RuleKindWrites, relPath, baseLine, ConfidenceHigh,
				"Unique constraint conflict error handling (23505)",
				scanutil.LineAt(lines, baseLine),
				"Test ambiguous-commit retry returning SQLSTATE 23505",
			)
		}
		return
	}

	for i, sub := range scanutil.SplitLines(s) {
		ln := baseLine + i
		quote := scanutil.LineAt(lines, ln)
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
			switch {
			case reSQLOnConflict.MatchString(sub):
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL ON CONFLICT upsert/dedup clause", quote,
					"Verify ON CONFLICT semantics under duplicate delivery and ambiguous-commit retries",
				)
			case reSQLForUpdate.MatchString(sub):
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"SQL pessimistic row lock (FOR UPDATE/SHARE)", quote,
					"Verify row locking prevents concurrent double-spend or lost updates",
				)
			case reSQLWriteDML.MatchString(sub):
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"SQL write statement (INSERT/UPDATE/DELETE)", quote,
					"Verify write statement is idempotent or guarded against duplicate delivery",
				)
			}
		}
	}

	if col.wants(RuleKindSchema) {
		scanSQLStatementForSchema(col, relPath, baseLine, s, lines)
	}
}

func scanCommentDocs(col *ruleCollector, relPath string, lines []string, prefix string) {
	for i, raw := range lines {
		idx := strings.Index(raw, prefix)
		if idx < 0 {
			continue
		}
		comment := strings.TrimSpace(raw[idx+len(prefix):])
		if m := rePromisePhrase.FindString(comment); m != "" {
			col.add(RuleKindDocs, relPath, i+1, ConfidenceMedium,
				fmt.Sprintf("Documented code promise (%s): %s", strings.ToLower(m), cleanQuote(comment)),
				raw,
				"Encode documented promise as an executable Kavach invariant",
			)
		}
	}
}
