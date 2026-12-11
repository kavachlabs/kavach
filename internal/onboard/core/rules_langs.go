package core

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

// Shared cross-language line-level rule helpers for TS, Rust, Python, and Ruby.

type langClockConfig struct {
	reLog           *regexp.Regexp
	reTelemetry     *regexp.Regexp
	isExpiry        func(string) bool
	isBareElapsed   func(string) bool
	isHazard        func(string) bool
	expirySummary   string
	expirySuggested string
	hazardSummary   string
	hazardSuggested string
}

func scanLineWallClock(col *ruleCollector, relPath string, ln int, code, orig string, cfg langClockConfig) {
	if cfg.reLog.MatchString(code) || cfg.reTelemetry.MatchString(code) {
		return
	}
	switch {
	case cfg.isExpiry(code):
		col.addRule(RuleKindClock, RuleIDWallClockExpiryCondition, relPath, ln, ConfidenceHigh,
			cfg.expirySummary, orig, cfg.expirySuggested)
	case cfg.isBareElapsed(code):
		// Ignore bare elapsed stopwatch telemetry.
	case cfg.isHazard(code):
		col.add(RuleKindClock, relPath, ln, ConfidenceHigh, cfg.hazardSummary, orig, cfg.hazardSuggested)
	case hasEmbeddedSQLNowHazard(code):
		col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
			"Embedded SQL NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic", orig,
			"Pass deterministic timestamp parameter instead of SQL NOW() comparison")
	}
}

func scanLineIdempotencyAndConflict(
	col *ruleCollector, relPath string, ln int, code, orig string,
	idempSummary string, conflictHints []string, reConflict *regexp.Regexp,
) {
	if scanutil.ContainsAnyFoldASCII(code, "idempoten", "dedup") && reIdempotencyKey.MatchString(code) {
		col.add(RuleKindWrites, relPath, ln, ConfidenceHigh, idempSummary, orig,
			"Verify duplicate requests with same idempotency key return cached outcome")
	}
	if scanutil.ContainsAny(code, conflictHints...) && reConflict.MatchString(code) {
		col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
			"Conflict/validation rejection response (409/422)", orig,
			"Assert conflict rejection leaves state unchanged")
	}
}

func scanLineSQLWrites(
	col *ruleCollector, relPath string, ln int, code, orig string,
	checkPyForUpdate bool, dmlSummary, dmlSuggested string,
) {
	if checkPyForUpdate && (strings.Contains(code, "with_for_update") ||
		((scanutil.ContainsFoldASCII(code, "update") || scanutil.ContainsFoldASCII(code, "share")) &&
			scanutil.ContainsFoldASCII(code, "for") && reSQLForUpdate.MatchString(code))) {
		col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
			"Pessimistic row lock (FOR UPDATE / with_for_update)", orig,
			"Verify row locking prevents lost updates")
		return
	}
	if scanutil.ContainsFoldASCII(code, "conflict") && reSQLOnConflict.MatchString(code) {
		col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
			"SQL ON CONFLICT upsert/dedup clause", orig,
			"Verify ON CONFLICT semantics under duplicate delivery")
		return
	}
	if !checkPyForUpdate && (scanutil.ContainsFoldASCII(code, "update") || scanutil.ContainsFoldASCII(code, "share")) &&
		scanutil.ContainsFoldASCII(code, "for") && reSQLForUpdate.MatchString(code) {
		col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
			"SQL FOR UPDATE locking query", orig,
			"Verify row locking prevents lost updates")
		return
	}
	if ((scanutil.ContainsFoldASCII(code, "insert") && scanutil.ContainsFoldASCII(code, "into")) ||
		(scanutil.ContainsFoldASCII(code, "update") && scanutil.ContainsFoldASCII(code, "set")) ||
		(scanutil.ContainsFoldASCII(code, "delete") && scanutil.ContainsFoldASCII(code, "from"))) &&
		reSQLWriteDML.MatchString(code) {
		col.add(RuleKindWrites, relPath, ln, ConfidenceMedium, dmlSummary, orig, dmlSuggested)
	}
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

	reTSLogLine        = regexp.MustCompile(`\b(?:console\.(?:log|info|warn|debug|error|trace)|logger\.(?:info|debug|warn|error|trace)|log\.(?:info|debug|warn|error))\s*\(`)
	reTSTelemetryLine  = regexp.MustCompile(`\b(?:metrics|prom|histogram|gauge|counter|otel|tracer|span|statsd)\s*\.`)
	reTSWallClockExpr  = regexp.MustCompile(`\b(?:Date\.now\s*\(\s*\)|new\s+Date\s*\(\s*\)(?:\.getTime\s*\(\s*\))?)`)
	reTSPayloadTsRef   = regexp.MustCompile(`(?:[A-Za-z_$][\w$]*\.(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|timestamp|expires|expiry|deadline|eventTime|ingestedAt|createdAt|expiresAt|validUntil)[\w$]*(\s*\(\s*\))?|[A-Za-z_$][\w$]*\[\s*['"][^'"]*(?:ingested|created|timestamp|time|expir|deadline)[^'"]*['"]\s*\]|\b(?:ingestedAt|ingested_at|createdAt|created_at|expiresAt|expires_at|eventTime|event_time|payloadTimestamp)\b)`)
	reTSBareElapsedSub = regexp.MustCompile(`^\s*(?:const|let|var)?\s*(?:elapsed\w*|duration\w*|latency\w*|took\w*|ms)\s*=\s*(?:Date\.now\s*\(\s*\)|performance\.now\s*\(\s*\))\s*-\s*([A-Za-z_$][\w$]*)\s*;?\s*$`)
	reTSDateArith      = regexp.MustCompile(`(?:(?:Date\.now\s*\(\s*\)|new\s+Date\s*\(\s*\)\.getTime\s*\(\s*\))\s*(?:[+\-*/<>]=?|===?|!==?)|(?:[+\-*/<>]=?|===?|!==?)\s*(?:Date\.now\s*\(\s*\)|new\s+Date\s*\(\s*\)\.getTime\s*\(\s*\)))`)
	reTSNewDateCmp     = regexp.MustCompile(`(?:new\s+Date\s*\(\s*\)\s*(?:[<>]=?)|(?:[<>]=?)\s*new\s+Date\s*\(\s*\))`)
	reTSClockAssign    = regexp.MustCompile(`(?i)\b(?:expir\w*|deadline|lease\w*|ttl|lock_?until|valid_?until|timeout)\b\s*[:=].*(?:Date\.now\s*\(|new\s+Date\s*\()`)

	reTSTestName     = regexp.MustCompile(`(?i)\b(?:it|test|describe)\s*\(\s*['"]([^'"]*(?:duplicate|conflict|idempoten|409|422|concurrent|race|reject|negative|never|fail|already|expired|lease|double)[^'"]*)['"]`)
	reTSTestNegative = regexp.MustCompile(`(?:\.toBe\s*\(\s*(?:409|422)\s*\)|\.toEqual\s*\(\s*(?:409|422)\s*\)|\.rejects\.toThrow|\.toThrow\b|\.toHaveBeenCalledTimes\s*\(\s*1\s*\))`)

	tsClockCfg = langClockConfig{
		reLog:       reTSLogLine,
		reTelemetry: reTSTelemetryLine,
		isExpiry: func(l string) bool {
			return reControlFlowPrefix.MatchString(l) && reComparisonOperator.MatchString(l) &&
				reTSWallClockExpr.MatchString(l) && reTSPayloadTsRef.MatchString(l)
		},
		isBareElapsed: func(l string) bool {
			if reControlFlowPrefix.MatchString(l) || reComparisonOperator.MatchString(l) {
				return false
			}
			m := reTSBareElapsedSub.FindStringSubmatch(l)
			return m != nil && reStopwatchIdent.MatchString(m[1])
		},
		isHazard: func(l string) bool {
			return reTSDateArith.MatchString(l) || reTSNewDateCmp.MatchString(l) || reTSClockAssign.MatchString(l)
		},
		expirySummary:   "[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via Date.now()/new Date()",
		expirySuggested: "Use injected deterministic clock (kv.now()) so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
		hazardSummary:   "Wall-clock Date.now()/new Date() arithmetic, comparison, or lease expiry",
		hazardSuggested: "Inject deterministic clock instead of Date.now()/new Date() and test under backward NTP skew",
	}
)

func isTSTestPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	return scanutil.ContainsAny(lower, ".test.", ".spec.", "/__tests__/", "/tests/", "/test/") ||
		scanutil.HasAnyPrefix(lower, "__tests__/", "tests/", "test/")
}

func scanTSRules(col *ruleCollector, relPath, src string) {
	rawLines := scanutil.SplitLines(src)
	if isTSTestPath(relPath) {
		if col.wants(RuleKindTests) {
			for i, l := range rawLines {
				ln := i + 1
				if m := reTSTestName.FindStringSubmatch(l); m != nil {
					col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Negative/conflict test case %q", m[1]), l,
						"Promote negative test expectation into a Kavach invariant")
				}
				if reTSTestNegative.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict test assertion", l,
						"Verify rejection/single-execution property holds across replay variants")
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
		stripped = scanutil.StripCStyleCommentsPreserveLines(src)
	}
	lines := scanutil.SplitLines(stripped)

	wantAPI, wantWrites := col.wants(RuleKindAPI), col.wants(RuleKindWrites)
	wantSchema, wantState, wantClock := col.wants(RuleKindSchema), col.wants(RuleKindState), col.wants(RuleKindClock)

	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ln, orig := i+1, rawLines[i]

		if wantAPI {
			matchedAPI := false
			if strings.Contains(l, ".") && strings.Contains(l, "/") && scanutil.ContainsAny(l, "post", "put", "patch", "delete") {
				if m := reTSWriteRoute.FindStringSubmatch(l); m != nil {
					matchedAPI = true
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s", strings.ToUpper(m[1]), m[2]), orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]))
				}
			}
			if !matchedAPI && strings.Contains(l, "method") {
				if m := reTSFastifyRouteObj.FindStringSubmatch(l); m != nil {
					matchedAPI = true
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s (Fastify route object)", m[1]), orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s route", m[1]))
				}
			}
			if !matchedAPI && strings.Contains(l, "export") {
				if m := reTSNextWriteMethod.FindStringSubmatch(l); m != nil {
					route, ok := scanutil.NextAppRoutePath(relPath, true)
					if !ok {
						route = relPath
					}
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write Next.js route handler %s %s", m[1], route), orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", m[1], route))
				}
			}
		}

		if wantWrites {
			scanLineIdempotencyAndConflict(col, relPath, ln, l, orig, "Idempotency key check/header",
				[]string{"409", "422", "CONFLICT", "UNPROCESSABLE_ENTITY", "ConflictException"}, reTSStatusConflict)
			if (scanutil.ContainsFoldASCII(l, "setnx") || strings.Contains(l, "NX")) && reTSRedisSetNX.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"Conditional Redis lock/write (SET NX / setnx)", orig,
					"Verify lock TTL and behavior under retry/timeout")
			} else if strings.Contains(l, ".") && scanutil.ContainsAny(l, "create", "update", "upsert", "delete") && reTSPrismaWrite.MatchString(l) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceMedium,
					"ORM write mutation", orig,
					"Verify write mutation handles duplicate delivery and unique conflicts")
			}
			scanLineSQLWrites(col, relPath, ln, l, orig, false,
				"Embedded SQL write statement", "Verify SQL write is idempotent or guarded against duplicate delivery")
		}

		if wantSchema && ((strings.Contains(l, "@") && reTSSchemaDecorator.MatchString(l)) ||
			(strings.Contains(l, "unique") && reTSUniqueProp.MatchString(l)) ||
			(scanutil.ContainsAny(l, ".nonnegative", ".positive", ".refine", ".superRefine") && reTSZodBound.MatchString(l))) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"TypeScript schema/model constraint or uniqueness rule", orig,
				"Enforce schema constraint as a continuous Kavach invariant")
		}

		if wantState {
			if strings.Contains(l, "enum ") {
				if m := reTSEnumState.FindStringSubmatch(l); m != nil {
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status enum %s", m[1]), orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]))
					goto afterTSState
				}
			}
			if strings.Contains(l, "type ") {
				if m := reTSTypeUnionState.FindStringSubmatch(l); m != nil {
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status union type %s", m[1]), orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]))
					goto afterTSState
				}
			}
			if (strings.Contains(l, "switch") && reTSStateSwitch.MatchString(l)) ||
				(scanutil.ContainsFoldASCII(l, "transitions") && reTSTransitionIdent.MatchString(l)) {
				col.add(RuleKindState, relPath, ln, ConfidenceMedium,
					"State transition switch/table", orig,
					"Verify state transitions follow allowed transition graph")
			}
		}
	afterTSState:

		if wantClock && (scanutil.ContainsAny(l, "Date", "performance.now") || scanutil.ContainsAnyFoldASCII(l, "now(", "timestamp", "datetime(")) {
			scanLineWallClock(col, relPath, ln, l, orig, tsClockCfg)
		}
	}

	if col.wants(RuleKindTransport) {
		scanTSTransportRules(col, relPath, stripped, lines, rawLines)
	}
}

// --- Rust scanner ---

var (
	reRustAxumRoute      = regexp.MustCompile(`\.route\s*\(\s*"([^"]+)"\s*,\s*([^\n]+)`)
	reRustRouteMethods   = regexp.MustCompile(`\b(post|put|patch|delete)\s*\(`)
	reRustRoutingCall    = regexp.MustCompile(`\b(?:axum::routing|routing|web)::(post|put|patch|delete)\b`)
	reRustActixAttr      = regexp.MustCompile(`#\[\s*(post|put|patch|delete)\s*\(\s*"([^"]+)"`)
	reRustConflict       = regexp.MustCompile(`\b(?:StatusCode::CONFLICT|StatusCode::UNPROCESSABLE_ENTITY|409|422)\b`)
	reRustEnumState      = regexp.MustCompile(`\benum\s+([A-Za-z_][\w]*(?:Status|State|Phase|Stage|Lifecycle)[\w]*)\b`)
	reRustMatchState     = regexp.MustCompile(`\bmatch\s+[^\{]*\.(?:status|state|phase|stage)\b`)
	reRustSchemaAttr     = regexp.MustCompile(`#\[\s*(?:validate|diesel|sqlx)\b.*(?:unique|check|foreign_key|range|min)`)
	reRustLogMacro       = regexp.MustCompile(`\b(?:println|eprintln|print|eprint|tracing::(?:info|debug|warn|error|trace)|log::(?:info|debug|warn|error|trace))\s*!`)
	reRustTelemetryLine  = regexp.MustCompile(`\b(?:metrics::|prometheus|histogram|gauge|counter|tracing::|span\.|otel)`)
	reRustWallClockExpr  = regexp.MustCompile(`\b(?:SystemTime::now\s*\(\s*\)|(?:chrono::)?(?:Utc|Local)::now\s*\(\s*\)|OffsetDateTime::now_utc\s*\(\s*\))`)
	reRustPayloadElapsed = regexp.MustCompile(`\b[A-Za-z_][\w]*\.[A-Za-z_][\w]*(?:\(\s*\))?\.elapsed\s*\(\s*\)`)
	reRustPayloadTsRef   = regexp.MustCompile(`(?:[A-Za-z_][\w]*\.(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|timestamp|expires|expiry|deadline|event_time|ingested_at|created_at|expires_at)[\w]*(?:\(\s*\))?|\b(?:ingested_at|created_at|expires_at|event_time|event_ts|payload_ts|timestamp)\b)`)
	reRustBareElapsed    = regexp.MustCompile(`^\s*let\s+(?:mut\s+)?(?:elapsed\w*|duration\w*|latency\w*|took\w*)\s*=\s*(?:[A-Za-z_][\w]*\.elapsed\s*\(\s*\)|Instant::now\s*\(\s*\)\.duration_since\s*\([^)]*\))`)
	reRustSysTimeHazard  = regexp.MustCompile(`\bSystemTime::now\s*\(\s*\).*(?:\.elapsed\s*\(|\.duration_since\s*\(|\.checked_(?:add|sub)\s*\(|UNIX_EPOCH|[<>]=?)|\b(?:expir\w*|deadline|lease\w*|ttl|lock\w*)\s*[:=].*(?:SystemTime::now|Utc::now|Local::now)\s*\(`)
	reRustChronoHazard   = regexp.MustCompile(`\b(?:Utc|Local)::now\s*\(\s*\).*(?:[+\-<>]=?|signed_duration_since)|\b(?:[+\-<>]=?)\s*(?:Utc|Local)::now\s*\(\s*\)`)
	reRustTestAttr       = regexp.MustCompile(`#\[\s*(?:tokio::)?test\b`)
	reRustCfgTest        = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	reRustFnDecl         = regexp.MustCompile(`\bfn\s+([A-Za-z_][\w]*)\s*\(`)
	reRustTestNegAssert  = regexp.MustCompile(`(?:\.is_err\s*\(\s*\)|should_panic|StatusCode::CONFLICT|StatusCode::UNPROCESSABLE_ENTITY|\b409\b|\b422\b)`)

	rustClockCfg = langClockConfig{
		reLog:       reRustLogMacro,
		reTelemetry: reRustTelemetryLine,
		isExpiry: func(l string) bool {
			if strings.Contains(l, "Instant::now") || !reControlFlowPrefix.MatchString(l) || !reComparisonOperator.MatchString(l) {
				return false
			}
			if reRustPayloadElapsed.MatchString(l) && !reStopwatchIdent.MatchString(extractRustElapsedReceiver(l)) {
				return true
			}
			return reRustWallClockExpr.MatchString(l) && reRustPayloadTsRef.MatchString(l)
		},
		isBareElapsed: func(l string) bool {
			return !reControlFlowPrefix.MatchString(l) && !reComparisonOperator.MatchString(l) && reRustBareElapsed.MatchString(l)
		},
		isHazard: func(l string) bool {
			return reRustSysTimeHazard.MatchString(l) || reRustChronoHazard.MatchString(l)
		},
		expirySummary:   "[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via SystemTime::now()/Utc::now()/elapsed()",
		expirySuggested: "Use injected deterministic clock instead of wall-clock payload expiry comparison so aged capsules do not rot, or replay with --rebase-timestamps",
		hazardSummary:   "Wall-clock SystemTime::now()/Utc::now() elapsed, expiry, or ordering hazard",
		hazardSuggested: "Replace wall-clock arithmetic with injected deterministic clock or handle SystemTimeError",
	}
)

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

func isRustTestPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	return strings.HasSuffix(lower, "_test.rs") || strings.Contains(lower, "/tests/") || strings.HasPrefix(lower, "tests/")
}

func scanRustRules(col *ruleCollector, relPath, src string) {
	rawLines := scanutil.SplitLines(src)
	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, rawLines, "//")
	}
	stripped := src
	if strings.Contains(src, "//") || strings.Contains(src, "/*") {
		stripped = scanutil.StripCStyleCommentsPreserveLines(src)
	}
	lines := scanutil.SplitLines(stripped)

	inTestFile := isRustTestPath(relPath)
	cfgTestDepth, testFnDepth, braceDepth := -1, -1, 0
	testFnPending := false
	nonTestMask := make([]bool, len(lines))

	wantTests, wantAPI, wantWrites := col.wants(RuleKindTests), col.wants(RuleKindAPI), col.wants(RuleKindWrites)
	wantState, wantSchema, wantClock := col.wants(RuleKindState), col.wants(RuleKindSchema), col.wants(RuleKindClock)

	for i, l := range lines {
		ln, orig := i+1, rawLines[i]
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
					if m := reRustFnDecl.FindStringSubmatch(l); m != nil && goTestNegativeName.MatchString(m[1]) {
						col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("Negative/conflict Rust test %s", m[1]), orig,
							fmt.Sprintf("Promote scenario from %s into a Kavach invariant", m[1]))
					}
				}
				if scanutil.ContainsAny(l, "is_err", "should_panic", "CONFLICT", "UNPROCESSABLE_ENTITY", "409", "422") && reRustTestNegAssert.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict Rust test assertion", orig,
						"Verify rejection/conflict invariant holds across replay variants")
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
								fmt.Sprintf("Write HTTP route %s %s (axum)", strings.ToUpper(hm[1]), m[1]), orig,
								fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(hm[1]), m[1]))
						}
					}
				}
				if !matchedAPI && strings.Contains(l, "#[") {
					if m := reRustActixAttr.FindStringSubmatch(l); m != nil {
						matchedAPI = true
						col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("Write HTTP route %s %s (actix)", strings.ToUpper(m[1]), m[2]), orig,
							fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]))
					}
				}
				if !matchedAPI && strings.Contains(l, "::") {
					if m := reRustRoutingCall.FindStringSubmatch(l); m != nil {
						col.add(RuleKindAPI, relPath, ln, ConfidenceMedium,
							fmt.Sprintf("Write HTTP routing handler (%s)", strings.ToUpper(m[1])), orig,
							"Verify idempotency and conflict handling on mutating route")
					}
				}
			}

			if wantWrites {
				scanLineIdempotencyAndConflict(col, relPath, ln, l, orig, "Idempotency key check",
					[]string{"CONFLICT", "UNPROCESSABLE_ENTITY", "409", "422"}, reRustConflict)
				scanLineSQLWrites(col, relPath, ln, l, orig, false,
					"Embedded SQL write statement", "Verify write statement is idempotent or guarded against retries")
			}

			if wantState {
				matchedState := false
				if strings.Contains(l, "enum ") {
					if m := reRustEnumState.FindStringSubmatch(l); m != nil {
						matchedState = true
						col.add(RuleKindState, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("State/status enum %s", m[1]), orig,
							fmt.Sprintf("Enforce valid transitions for %s", m[1]))
					}
				}
				if !matchedState && strings.Contains(l, "match ") && reRustMatchState.MatchString(l) {
					col.add(RuleKindState, relPath, ln, ConfidenceMedium,
						"State match/transition dispatch", orig,
						"Verify state match covers all transitions safely")
				}
			}

			if wantSchema && strings.Contains(l, "#[") && reRustSchemaAttr.MatchString(l) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
					"Rust model schema/validation attribute", orig,
					"Enforce schema constraint as a Kavach invariant")
			}

			if wantClock && (scanutil.ContainsAny(l, "::now", ".elapsed") || scanutil.ContainsAnyFoldASCII(l, "now(", "timestamp", "datetime(")) {
				scanLineWallClock(col, relPath, ln, l, orig, rustClockCfg)
			}
		}

		opens, closes := strings.Count(l, "{"), strings.Count(l, "}")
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
	rePyFastAPIRoute   = regexp.MustCompile(`@[A-Za-z_][\w.]*\.(post|put|patch|delete)\s*\(\s*['"]([^'"]+)['"]`)
	rePyFlaskRoute     = regexp.MustCompile(`@[A-Za-z_][\w.]*\.route\s*\(\s*['"]([^'"]+)['"][^\n]*methods\s*=\s*\[([^\]]+)\]`)
	rePyFlaskMethods   = regexp.MustCompile(`['"](POST|PUT|PATCH|DELETE)['"]`)
	rePyConflict       = regexp.MustCompile(`\b(?:HTTP_409_CONFLICT|HTTP_422_UNPROCESSABLE_ENTITY|status_code\s*=\s*(?:409|422)|abort\s*\(\s*(?:409|422)\s*\))`)
	rePySchema         = regexp.MustCompile(`\b(?:UniqueConstraint|CheckConstraint|ForeignKey)\s*\(|\bunique\s*=\s*True\b`)
	rePyEnumState      = regexp.MustCompile(`\bclass\s+([A-Za-z_][\w]*(?:Status|State|Phase|Stage|Lifecycle)[\w]*)\s*\([^)]*(?:Enum|Choices)`)
	rePyLogLine        = regexp.MustCompile(`\b(?:print|logging\.\w+|logger\.\w+)\s*\(`)
	rePyTelemetryLine  = regexp.MustCompile(`\b(?:metrics|prom|histogram|gauge|counter|statsd|span|tracer)\s*\.`)
	rePyWallClockExpr  = regexp.MustCompile(`\b(?:time\.time\s*\(\s*\)|datetime\.(?:now|utcnow)\s*\([^)]*\))`)
	rePyPayloadTsRef   = regexp.MustCompile(`(?:[A-Za-z_][\w]*\.(?:ingested|created|updated|published|occurred|received|enqueued|queued|sent|issued|recorded|timestamp|expires|expiry|deadline|event_time|ingested_at|created_at|expires_at)[\w]*(?:\(\s*\))?|[A-Za-z_][\w]*\[\s*['"][^'"]*(?:ingested|created|timestamp|time|expir|deadline)[^'"]*['"]\s*\]|\b(?:ingested_at|created_at|expires_at|event_time|event_ts|payload_ts|timestamp)\b)`)
	rePyBareElapsedSub = regexp.MustCompile(`^\s*(?:elapsed\w*|duration\w*|latency\w*|took\w*)\s*=\s*(?:time\.time|time\.monotonic|time\.perf_counter)\s*\(\s*\)\s*-\s*([A-Za-z_][\w]*)\s*$`)
	rePyClockHazard    = regexp.MustCompile(`(?:(?:time\.time|datetime\.now|datetime\.utcnow)\s*\([^)]*\)\s*(?:[+\-*/<>]=?|==|!=|\.total_seconds)|(?:[+\-*/<>]=?|==|!=)\s*(?:time\.time|datetime\.now|datetime\.utcnow)\s*\([^)]*\)|\b(?:expir\w*|deadline|lease\w*|ttl|lock\w*)\s*=\s*.*(?:time\.time|datetime\.now|datetime\.utcnow)\s*\()`)
	rePyTestDef        = regexp.MustCompile(`^\s*(?:async\s+)?def\s+(test_[A-Za-z0-9_]+)\s*\(`)
	rePyTestNegative   = regexp.MustCompile(`(?:pytest\.raises|assertRaises|status_code\s*==\s*(?:409|422))`)

	pyClockCfg = langClockConfig{
		reLog:       rePyLogLine,
		reTelemetry: rePyTelemetryLine,
		isExpiry: func(l string) bool {
			return reControlFlowPrefix.MatchString(l) && reComparisonOperator.MatchString(l) &&
				rePyWallClockExpr.MatchString(l) && rePyPayloadTsRef.MatchString(l)
		},
		isBareElapsed: func(l string) bool {
			if reControlFlowPrefix.MatchString(l) || reComparisonOperator.MatchString(l) {
				return false
			}
			m := rePyBareElapsedSub.FindStringSubmatch(l)
			return m != nil && reStopwatchIdent.MatchString(m[1])
		},
		isHazard:        rePyClockHazard.MatchString,
		expirySummary:   "[wall_clock_expiry_condition] Wall-clock expiry/TTL condition on payload timestamp via time.time()/datetime.now()",
		expirySuggested: "Use injected deterministic clock so aged capsules do not rot into DLQ/expiry, or replay with --rebase-timestamps",
		hazardSummary:   "Wall-clock time.time()/datetime.now() arithmetic, comparison, or lease expiry",
		hazardSuggested: "Inject deterministic clock instead of time.time()/datetime.now() and test under NTP skew",
	}
)

func isPythonTestPath(relPath string) bool {
	lower := strings.ToLower(relPath)
	base := path.Base(lower)
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") ||
		strings.Contains(lower, "/tests/") || strings.HasPrefix(lower, "tests/")
}

func scanPythonRules(col *ruleCollector, relPath, src string) {
	lines := scanutil.SplitLines(src)
	if isPythonTestPath(relPath) {
		if col.wants(RuleKindTests) {
			for i, l := range lines {
				ln := i + 1
				if strings.Contains(l, "def ") {
					if m := rePyTestDef.FindStringSubmatch(l); m != nil && goTestNegativeName.MatchString(m[1]) {
						col.add(RuleKindTests, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("Negative/conflict Python test %s", m[1]), l,
							fmt.Sprintf("Promote scenario from %s into a Kavach invariant", m[1]))
					}
				}
				if scanutil.ContainsAny(l, "raises", "409", "422") && rePyTestNegative.MatchString(l) {
					col.add(RuleKindTests, relPath, ln, ConfidenceMedium,
						"Negative/conflict Python test assertion", l,
						"Verify rejection invariant holds across replay variants")
				}
			}
		}
		return
	}

	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, lines, "#")
	}

	wantAPI, wantWrites := col.wants(RuleKindAPI), col.wants(RuleKindWrites)
	wantSchema, wantState, wantClock := col.wants(RuleKindSchema), col.wants(RuleKindState), col.wants(RuleKindClock)

	for i, orig := range lines {
		ln := i + 1
		code := scanutil.StripHashComment(orig)
		if strings.TrimSpace(code) == "" {
			continue
		}

		if wantAPI && strings.Contains(code, "@") {
			if m := rePyFastAPIRoute.FindStringSubmatch(code); m != nil {
				col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Write HTTP route %s %s", strings.ToUpper(m[1]), m[2]), orig,
					fmt.Sprintf("Verify idempotency and conflict handling for %s %s", strings.ToUpper(m[1]), m[2]))
			} else if m := rePyFlaskRoute.FindStringSubmatch(code); m != nil {
				for _, hm := range rePyFlaskMethods.FindAllStringSubmatch(strings.ToUpper(m[2]), -1) {
					col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("Write HTTP route %s %s (Flask)", hm[1], m[1]), orig,
						fmt.Sprintf("Verify idempotency and conflict handling for %s %s", hm[1], m[1]))
				}
			}
		}

		if wantWrites {
			scanLineIdempotencyAndConflict(col, relPath, ln, code, orig, "Idempotency key check",
				[]string{"409", "422"}, rePyConflict)
			scanLineSQLWrites(col, relPath, ln, code, orig, true,
				"SQL write statement", "Verify write statement handles duplicate delivery")
		}

		if wantSchema && scanutil.ContainsAny(code, "Constraint", "ForeignKey", "unique") && rePySchema.MatchString(code) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"Python model constraint (UniqueConstraint/CheckConstraint/ForeignKey)", orig,
				"Enforce schema constraint as a Kavach invariant")
		}

		if wantState {
			matchedState := false
			if strings.Contains(code, "class ") {
				if m := rePyEnumState.FindStringSubmatch(code); m != nil {
					matchedState = true
					col.add(RuleKindState, relPath, ln, ConfidenceHigh,
						fmt.Sprintf("State/status enum %s", m[1]), orig,
						fmt.Sprintf("Enforce valid transitions for %s", m[1]))
				}
			}
			if !matchedState && scanutil.ContainsFoldASCII(code, "transitions") && reTSTransitionIdent.MatchString(code) {
				col.add(RuleKindState, relPath, ln, ConfidenceMedium,
					"State transition mapping", orig,
					"Verify runtime transitions follow allowed transition table")
			}
		}

		if wantClock && (scanutil.ContainsAny(code, "time.", "datetime.") || scanutil.ContainsAnyFoldASCII(code, "now(", "timestamp", "datetime(")) {
			scanLineWallClock(col, relPath, ln, code, orig, pyClockCfg)
		}
	}

	if col.wants(RuleKindTransport) {
		scanPythonTransportRules(col, relPath, src, lines)
	}
}

// --- Ruby scanner ---

var (
	reRubyValidatesUnique = regexp.MustCompile(`\bvalidates(?:_uniqueness_of|\s+[^\n]*\buniqueness\s*:)`)
	reRubyEnumState       = regexp.MustCompile(`\benum\s+:?(?:status|state|phase)\b|\baasm\b`)
	reRubyClockHazard     = regexp.MustCompile(`(?:Time\.(?:now|current).*[+\-<>]=?|[+\-<>]=?\s*Time\.(?:now|current))`)
)

func scanRubyRules(col *ruleCollector, relPath, src string) {
	lines := scanutil.SplitLines(src)
	if col.wants(RuleKindDocs) {
		scanCommentDocs(col, relPath, lines, "#")
	}
	wantSchema, wantState, wantClock := col.wants(RuleKindSchema), col.wants(RuleKindState), col.wants(RuleKindClock)
	for i, orig := range lines {
		ln := i + 1
		trimmed := strings.TrimSpace(orig)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if wantSchema && strings.Contains(orig, "validates") && reRubyValidatesUnique.MatchString(orig) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"ActiveRecord uniqueness validation", orig,
				"Enforce uniqueness invariant in DB and verify concurrent duplicate requests")
		}
		if wantState && (strings.Contains(orig, "enum") || strings.Contains(orig, "aasm")) && reRubyEnumState.MatchString(orig) {
			col.add(RuleKindState, relPath, ln, ConfidenceHigh,
				"Ruby/Rails state enum or state machine", orig,
				"Enforce valid state transitions")
		}
		if wantClock && strings.Contains(orig, "Time.") && reRubyClockHazard.MatchString(orig) {
			col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
				"Wall-clock Time.now/Time.current arithmetic or comparison", orig,
				"Inject deterministic clock and test under backward NTP skew")
		}
	}
}
