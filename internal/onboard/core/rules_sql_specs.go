package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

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
	lines := scanutil.SplitLines(src)
	if col.wants(RuleKindDocs) {
		for idx, raw := range lines {
			if pos := strings.Index(raw, "--"); pos >= 0 {
				if m := rePromisePhrase.FindString(strings.TrimSpace(raw[pos+2:])); m != "" {
					col.add(RuleKindDocs, relPath, idx+1, ConfidenceMedium,
						fmt.Sprintf("Documented SQL promise (%s)", strings.ToLower(m)),
						raw, "Encode documented promise as a Kavach invariant")
				}
			}
		}
	}

	cleaned := scanutil.StripSQLCommentsPreserveLines(src)
	for _, st := range splitSQLStatementsWithLines(cleaned) {
		if col.wants(RuleKindSchema) {
			scanSQLStatementForSchema(col, relPath, st.startLine, st.text, lines)
		}
		if col.wants(RuleKindState) {
			if m := reSQLCreateEnum.FindStringSubmatch(st.text); m != nil && !isPlaceholderSQLIdentifier(m[1]) {
				col.add(RuleKindState, relPath, st.startLine, ConfidenceHigh,
					fmt.Sprintf("SQL enum type %s", m[1]),
					scanutil.LineAt(lines, st.startLine),
					fmt.Sprintf("Enforce valid enum values and transitions for %s", m[1]),
				)
			}
		}
		if col.wants(RuleKindWrites) {
			for _, w := range []struct {
				re        *regexp.Regexp
				conf      string
				summary   string
				suggested string
			}{
				{reSQLOnConflict, ConfidenceHigh, "SQL ON CONFLICT upsert/idempotent write", "Verify ON CONFLICT behavior preserves state on retries"},
				{reSQLForUpdate, ConfidenceHigh, "SQL FOR UPDATE locking read", "Verify transactional lock prevents lost updates"},
				{reSQLWriteDML, ConfidenceMedium, "SQL write statement", "Verify write operation under duplicate delivery and partial failure"},
			} {
				if w.re.MatchString(st.text) {
					ln := findPatternLine(st.text, st.startLine, w.re)
					col.add(RuleKindWrites, relPath, ln, w.conf, w.summary, scanutil.LineAt(lines, ln), w.suggested)
				}
			}
		}
		if col.wants(RuleKindClock) {
			for i, l := range scanutil.SplitLines(st.text) {
				ln := st.startLine + i
				if !reSQLNowFn.MatchString(l) || reSQLAuditSetNow.MatchString(l) {
					continue
				}
				if reSQLNowCompare.MatchString(l) || reSQLNowInterval.MatchString(l) || reClockContextName.MatchString(l) {
					col.add(RuleKindClock, relPath, ln, ConfidenceHigh,
						"SQL wall-clock NOW()/CURRENT_TIMESTAMP comparison or interval arithmetic",
						scanutil.LineAt(lines, ln),
						"Replace SQL NOW() comparison with explicit deterministic timestamp parameter",
					)
				}
			}
		}
	}

	if col.wants(RuleKindState) {
		for i, l := range scanutil.SplitLines(cleaned) {
			if reSQLStateColumn.MatchString(l) {
				col.add(RuleKindState, relPath, i+1, ConfidenceMedium,
					"SQL status/state column definition",
					scanutil.LineAt(lines, i+1),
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
			scanutil.LineAt(origLines, startLine),
			"Enforce conditional uniqueness invariant matching partial index WHERE predicate",
		)
	} else if reSQLUniqueIdx.MatchString(stmt) {
		col.add(RuleKindSchema, relPath, startLine, ConfidenceHigh,
			"SQL unique index (CREATE UNIQUE INDEX)",
			scanutil.LineAt(origLines, startLine),
			"Enforce uniqueness invariant under concurrent writes and retries",
		)
	}
	if reSQLExcludeUsing.MatchString(stmt) {
		ln := findPatternLine(stmt, startLine, reSQLExcludeUsing)
		col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
			"SQL exclusion constraint (EXCLUDE USING)",
			scanutil.LineAt(origLines, ln),
			"Enforce non-overlapping interval/resource invariant",
		)
	}

	for i, l := range scanutil.SplitLines(stmt) {
		ln := startLine + i
		if reSQLCheckConstraint.MatchString(l) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"SQL CHECK constraint", scanutil.LineAt(origLines, ln),
				"Verify CHECK predicate holds after every event/mutation")
		}
		if reSQLUniqueConstraint.MatchString(l) && !reSQLUniqueIdx.MatchString(l) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceHigh,
				"SQL UNIQUE constraint", scanutil.LineAt(origLines, ln),
				"Verify uniqueness invariant and duplicate-key conflict handling")
		}
		if reSQLForeignKey.MatchString(l) {
			col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
				"SQL foreign key / REFERENCES constraint", scanutil.LineAt(origLines, ln),
				"Verify referential integrity across inserts, updates, and deletes")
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
	line, stmtStart := 1, 1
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
			if strings.TrimSpace(b.String()) != "" {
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
	if strings.TrimSpace(b.String()) != "" {
		out = append(out, sqlStmt{startLine: stmtStart, text: b.String()})
	}
	return out
}

func findPatternLine(block string, startLine int, re *regexp.Regexp) int {
	loc := re.FindStringIndex(block)
	if loc == nil {
		return startLine
	}
	return startLine + strings.Count(block[:loc[0]], "\n")
}

// --- OpenAPI scanner (YAML & JSON) ---

func looksLikeOpenAPI(src string) bool {
	head := src
	if len(head) > 4096 {
		head = head[:4096]
	}
	return scanutil.ContainsAny(head, "openapi:", `"openapi"`, "swagger:", `"swagger"`)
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
	lines := scanutil.SplitLines(src)
	var inPaths, inComponents, inStateProp bool
	currentPath, currentMethod := "", ""
	pathIndent, methodIndent, statePropIndent := -1, -1, -1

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
			currentPath, currentMethod, inStateProp = "", "", false
			continue
		}

		if col.wants(RuleKindDocs) {
			if m := reYAMLDesc.FindStringSubmatch(raw); m != nil {
				if pm := rePromisePhrase.FindString(m[1]); pm != "" {
					col.add(RuleKindDocs, relPath, ln, ConfidenceMedium,
						fmt.Sprintf("OpenAPI promise (%s)", strings.ToLower(pm)),
						raw, "Encode OpenAPI promise as an executable Kavach invariant")
				}
			}
		}

		if inPaths {
			if m := reYAMLPathEntry.FindStringSubmatch(raw); m != nil {
				pathIndent, currentPath, currentMethod, methodIndent = len(m[1]), m[2], "", -1
				continue
			}
			if pathIndent >= 0 && indent <= pathIndent {
				currentPath, currentMethod = "", ""
			}
			if currentPath != "" {
				if m := reYAMLHTTPMethod.FindStringSubmatch(raw); m != nil {
					methodIndent, currentMethod = len(m[1]), strings.ToUpper(m[2])
					if currentMethod == "POST" || currentMethod == "PUT" || currentMethod == "PATCH" || currentMethod == "DELETE" {
						col.add(RuleKindAPI, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("OpenAPI write route %s %s", currentMethod, currentPath),
							raw, fmt.Sprintf("Verify idempotency and conflict handling for %s %s", currentMethod, currentPath))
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
							raw, fmt.Sprintf("Assert %s response on %s leaves state unchanged", m[2], target))
					}
					if reIdempotencyKey.MatchString(raw) {
						col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
							fmt.Sprintf("OpenAPI idempotency header on %s %s", currentMethod, currentPath),
							raw, "Verify idempotency key deduplicates retries")
					}
				}
			}
		}

		if inComponents {
			if reYAMLStateProp.MatchString(raw) {
				inStateProp, statePropIndent = true, indent
			} else if inStateProp && indent <= statePropIndent {
				inStateProp = false
			}
			if inStateProp && col.wants(RuleKindState) && strings.HasPrefix(trimmed, "enum:") {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					"OpenAPI state/status enum schema", raw, "Enforce valid state enum values and transitions")
			}
			if col.wants(RuleKindSchema) && reYAMLUniqueItems.MatchString(raw) {
				col.add(RuleKindSchema, relPath, ln, ConfidenceMedium,
					"OpenAPI uniqueItems schema constraint", raw, "Verify collection uniqueness invariant")
			}
			if col.wants(RuleKindWrites) && reIdempotencyKey.MatchString(raw) {
				col.add(RuleKindWrites, relPath, ln, ConfidenceHigh,
					"OpenAPI idempotency header parameter", raw, "Verify idempotency key deduplicates retries")
			}
		}
	}
}

func scanOpenAPIJSONRules(col *ruleCollector, relPath, src string) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(src), &doc); err != nil {
		return
	}
	lines := scanutil.SplitLines(src)

	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		return
	}
	for _, p := range scanutil.SortedMapKeys(paths) {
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
				scanutil.LineAt(lines, opLine),
				fmt.Sprintf("Verify idempotency and conflict handling for %s %s", upper, p),
			)
			if resps, ok := op["responses"].(map[string]any); ok {
				for _, code := range []string{"409", "422"} {
					if _, hasCode := resps[code]; hasCode {
						codeLine := findJSONKeyLine(lines, code, opLine)
						col.add(RuleKindWrites, relPath, codeLine, ConfidenceHigh,
							fmt.Sprintf("OpenAPI conflict/validation response %s on %s %s", code, upper, p),
							scanutil.LineAt(lines, codeLine),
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
									scanutil.LineAt(lines, kLine),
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
								txt, "Encode OpenAPI promise as an executable Kavach invariant")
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

// --- Protobuf & Markdown scanners ---

var (
	reProtoService = regexp.MustCompile(`^\s*service\s+([A-Za-z_][\w]*)\s*\{`)
	reProtoRPC     = regexp.MustCompile(`^\s*rpc\s+([A-Za-z_][\w]*)\s*\(([^)]+)\)\s*returns\s*\(([^)]+)\)`)
	reProtoEnum    = regexp.MustCompile(`^\s*enum\s+([A-Za-z_][\w]*(?:Status|State|Phase|Stage)[\w]*)\s*\{`)
)

func scanProtoRules(col *ruleCollector, relPath, src string) {
	lines := scanutil.SplitLines(src)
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
					raw, fmt.Sprintf("Verify idempotency and failure handling for RPC %s%s", svcPrefix, m[1]))
			}
		}
		if col.wants(RuleKindState) {
			if m := reProtoEnum.FindStringSubmatch(code); m != nil {
				col.add(RuleKindState, relPath, ln, ConfidenceHigh,
					fmt.Sprintf("Protobuf state/status enum %s", m[1]),
					raw, fmt.Sprintf("Enforce valid transitions for %s", m[1]))
			}
		}
	}
}

func scanMarkdownRules(col *ruleCollector, relPath, src string) {
	if !col.wants(RuleKindDocs) {
		return
	}
	inCodeBlock := false
	for i, raw := range scanutil.SplitLines(src) {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock || trimmed == "" || trimmed == "---" {
			continue
		}
		if m := rePromisePhrase.FindString(trimmed); m != "" {
			col.add(RuleKindDocs, relPath, i+1, ConfidenceHigh,
				fmt.Sprintf("Documented promise (%s): %s", strings.ToLower(m), cleanQuote(trimmed)),
				trimmed, "Encode documented promise as an executable Kavach invariant")
		}
	}
}
