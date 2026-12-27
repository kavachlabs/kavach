package astfe

import (
	"regexp"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/javascript"
	"github.com/odvcencio/gotreesitter/grammars/tsx"
	"github.com/odvcencio/gotreesitter/grammars/typescript"
)

var (
	reJSImportFrom    = regexp.MustCompile(`from\s*['"]([^'"]+)['"]`)
	reJSNamedBindings = regexp.MustCompile(`\{([^}]+)\}`)
	reJSUnionLiteral  = regexp.MustCompile(`['"]([A-Za-z0-9._:-]+)['"]`)
	reJSRouteDecor    = regexp.MustCompile(`@(Get|Post|Put|Patch|Delete|All)\s*\(\s*['"]([^'"]*)['"]`)
)

func init() {
	RegisterLanguageConfig(makeJSTSConfig("typescript", []string{".ts", ".mts", ".cts"}, typescript.Language))
	RegisterLanguageConfig(makeJSTSConfig("typescript", []string{".tsx"}, tsx.Language))
	RegisterLanguageConfig(makeJSTSConfig("javascript", []string{".js", ".jsx", ".mjs", ".cjs"}, javascript.Language))
}

func makeJSTSConfig(name string, exts []string, langFn func() *gotreesitter.Language) *LanguageConfig {
	return &LanguageConfig{
		Name:       name,
		Extensions: exts,
		LanguageFn: langFn,
		ClassTypes: map[string]DeclKind{
			"class_declaration":          DeclClass,
			"abstract_class_declaration": DeclClass,
			"interface_declaration":      DeclInterface,
			"enum_declaration":           DeclEnum,
			"type_alias_declaration":     DeclTypeAlias,
		},
		FunctionTypes: map[string]bool{
			"function_declaration":           true,
			"generator_function_declaration": true,
			"method_definition":              true,
			"method_signature":               true,
			"abstract_method_signature":      true,
		},
		ImportTypes: map[string]bool{
			"import_statement": true,
		},
		ExportTypes: map[string]bool{
			"export_statement": true,
		},
		CallTypes: map[string]bool{
			"call_expression": true,
			"new_expression":  true,
		},
		FunctionBoundaryTypes: map[string]bool{
			"function_declaration": true,
			"method_definition":    true,
			"arrow_function":       true,
			"function_expression":  true,
		},
		BranchTypes: map[string]string{
			"if_statement": "if",
			"else_clause":  "else",
			"switch_case":  "case",
			"catch_clause": "catch",
		},
		SwitchTypes: map[string]bool{"switch_statement": true},
		CaseTypes:   map[string]bool{"switch_case": true},
		BinaryExprTypes: map[string]bool{
			"binary_expression": true,
		},
		EnumMemberTypes: map[string]bool{
			"enum_assignment":     true,
			"property_identifier": true,
		},
		NameField:         "name",
		NameFallbackTypes: []string{"type_identifier", "identifier", "property_identifier"},
		CallFunctionField: "function",
		CallAccessorTypes: map[string]bool{"member_expression": true},
		CallAccessorField: "property",
		CallObjectField:   "object",
		CallArgsField:     "arguments",
		SwitchValueField:  "value",
		CaseValueField:    "value",
		ImportHook:        jstsImportHook,
		ExportHook:        jstsExportHook,
		ExtraNodeHook:     jstsExtraNodeHook,
		ClassifyEffect:    jstsClassifyEffect,
		IsTxBegin: func(callee, recv string) bool {
			cl := strings.ToLower(callee)
			return cl == "begintransaction" || cl == "starttransaction"
		},
		IsTxCommit: func(callee, recv string) bool {
			return strings.ToLower(callee) == "commit"
		},
		IsTxClosure: func(callee, recv string) bool {
			cl := strings.ToLower(callee)
			return cl == "$transaction" || cl == "transaction"
		},
	}
}

func jstsImportHook(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
	txt := n.Text(src)
	line := int(n.StartPoint().Row) + 1
	m := reJSImportFrom.FindStringSubmatch(txt)
	if len(m) < 2 {
		return
	}
	rawPath := m[1]
	typeOnly := strings.Contains(txt, "import type ")

	if bm := reJSNamedBindings.FindStringSubmatch(txt); len(bm) == 2 {
		for _, part := range strings.Split(bm[1], ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			part = strings.TrimPrefix(part, "type ")
			orig, local := part, part
			if asParts := strings.Split(part, " as "); len(asParts) == 2 {
				orig = strings.TrimSpace(asParts[0])
				local = strings.TrimSpace(asParts[1])
			}
			f.Imports = append(f.Imports, ImportFact{
				File:         f.Path,
				Line:         line,
				RawPath:      rawPath,
				LocalName:    local,
				ImportedName: orig,
				TypeOnly:     typeOnly,
			})
		}
		return
	}
	// Default or namespace import
	local := ""
	if idx := strings.Index(txt, " as "); idx >= 0 {
		rest := strings.TrimSpace(txt[idx+4:])
		if sp := strings.IndexAny(rest, " \t\n"); sp > 0 {
			local = rest[:sp]
		}
	} else {
		trimmed := strings.TrimPrefix(strings.TrimSpace(txt), "import ")
		trimmed = strings.TrimPrefix(trimmed, "type ")
		if sp := strings.IndexAny(trimmed, " \t\n,"); sp > 0 {
			cand := trimmed[:sp]
			if cand != "from" && !strings.HasPrefix(cand, "{") && cand != "*" {
				local = cand
			}
		}
	}
	f.Imports = append(f.Imports, ImportFact{
		File:       f.Path,
		Line:       line,
		RawPath:    rawPath,
		LocalName:  local,
		IsDefault:  !strings.Contains(txt, "* as "),
		IsWildcard: strings.Contains(txt, "* as "),
		TypeOnly:   typeOnly,
	})
}

func jstsExportHook(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
	txt := n.Text(src)
	line := int(n.StartPoint().Row) + 1
	typeOnly := strings.Contains(txt, "export type ")

	fromMatch := reJSImportFrom.FindStringSubmatch(txt)
	targetPath := ""
	if len(fromMatch) == 2 {
		targetPath = fromMatch[1]
	}

	if strings.Contains(txt, "export *") && targetPath != "" {
		f.Exports = append(f.Exports, ExportFact{
			File:       f.Path,
			Line:       line,
			TargetPath: targetPath,
			IsStar:     true,
			TypeOnly:   typeOnly,
		})
		return
	}
	if bm := reJSNamedBindings.FindStringSubmatch(txt); len(bm) == 2 {
		for _, part := range strings.Split(bm[1], ",") {
			part = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "type "))
			if part == "" {
				continue
			}
			local, exported := part, part
			if asParts := strings.Split(part, " as "); len(asParts) == 2 {
				local = strings.TrimSpace(asParts[0])
				exported = strings.TrimSpace(asParts[1])
			}
			ef := ExportFact{
				File:         f.Path,
				Line:         line,
				ExportedName: exported,
				LocalName:    local,
				TargetPath:   targetPath,
				TypeOnly:     typeOnly,
			}
			if targetPath != "" {
				ef.TargetName = local
			}
			f.Exports = append(f.Exports, ef)
		}
	}
}

func jstsExtraNodeHook(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, inTx bool, txID string, f *FileFacts) {
	nt := n.Type(lang)
	line := int(n.StartPoint().Row) + 1

	switch nt {
	case "lexical_declaration", "variable_declaration":
		// Capture top-level arrow function declarations: export const createOrder = async (...) => { ... }
		for _, ch := range n.Children() {
			if ch.Type(lang) != "variable_declarator" {
				continue
			}
			nm := ch.ChildByFieldName("name", lang)
			val := ch.ChildByFieldName("value", lang)
			if nm == nil || val == nil {
				continue
			}
			vt := val.Type(lang)
			if vt == "arrow_function" || vt == "function_expression" {
				fnName := strings.TrimSpace(nm.Text(src))
				if isCleanIdentOrLit(fnName) {
					id := makeDeclID(f.Path, owner, fnName, line)
					f.Decls = append(f.Decls, Decl{
						ID:        id,
						Name:      fnName,
						BareName:  fnName,
						Owner:     owner,
						Kind:      DeclFunction,
						Language:  f.Language,
						File:      f.Path,
						Package:   f.Package,
						StartLine: line,
						EndLine:   int(ch.EndPoint().Row) + 1,
						Arity:     countParamArity(val, lang),
						Exported:  strings.HasPrefix(strings.TrimSpace(n.Text(src)), "export"),
					})
				}
			}
		}

	case "type_alias_declaration":
		// Harvest TypeScript string union types: type OrderOp = "restock" | "return" | "ship"
		txt := n.Text(src)
		if !strings.Contains(txt, "|") {
			return
		}
		nm := n.ChildByFieldName("name", lang)
		if nm == nil {
			return
		}
		field := normalizeFieldHint(nm.Text(src))
		var vals []string
		for _, m := range reJSUnionLiteral.FindAllStringSubmatch(txt, -1) {
			if len(m) == 2 {
				vals = appendUniqueStrings(vals, m[1])
			}
		}
		if len(vals) >= 2 {
			f.BranchLiterals = append(f.BranchLiterals, BranchLiteral{
				CallerID:   callerID,
				File:       f.Path,
				Line:       line,
				FieldHint:  field,
				Values:     vals,
				ValueKind:  "string",
				SourceKind: "enum",
			})
		}

	case "property_signature":
		// Harvest interface/type optional fields: coupon?: string
		txt := n.Text(src)
		nm := n.ChildByFieldName("name", lang)
		if nm == nil {
			return
		}
		field := normalizeFieldHint(nm.Text(src))
		if field == "" {
			return
		}
		f.StructFields = append(f.StructFields, StructField{
			Owner:     owner,
			CallerID:  callerID,
			File:      f.Path,
			Line:      line,
			JSONName:  field,
			FieldType: jsFieldType(txt),
			Optional:  strings.Contains(txt, "?:") || strings.Contains(txt, "| null") || strings.Contains(txt, "| undefined"),
		})

	case "decorator":
		// NestJS HTTP routes: @Post('/orders')
		if m := reJSRouteDecor.FindStringSubmatch(n.Text(src)); len(m) == 3 {
			routePath := m[2]
			if !strings.HasPrefix(routePath, "/") {
				routePath = "/" + routePath
			}
			f.Entrypoints = append(f.Entrypoints, EntrypointFact{
				Kind:      "http",
				Method:    strings.ToUpper(m[1]),
				Path:      routePath,
				HandlerID: callerID,
				File:      f.Path,
				Line:      line,
			})
		}

	case "call_expression":
		// Harvest Zod z.enum(['restock', 'return']) and Express/Fastify/Hono routes
		txt := n.Text(src)
		if strings.Contains(txt, "z.enum(") || strings.Contains(txt, ".enum([") {
			var vals []string
			for _, m := range reJSUnionLiteral.FindAllStringSubmatch(txt, -1) {
				if len(m) == 2 {
					vals = appendUniqueStrings(vals, m[1])
				}
			}
			if len(vals) >= 2 {
				hint := inferZodFieldHint(n, lang, src)
				if hint != "" {
					f.BranchLiterals = append(f.BranchLiterals, BranchLiteral{
						CallerID:   callerID,
						File:       f.Path,
						Line:       line,
						FieldHint:  hint,
						Values:     vals,
						ValueKind:  "string",
						SourceKind: "zod",
					})
				}
			}
		}
	}
}

func inferZodFieldHint(call *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	for cur := call.Parent(); cur != nil; cur = cur.Parent() {
		ct := cur.Type(lang)
		if ct == "pair" {
			if k := cur.ChildByFieldName("key", lang); k != nil {
				return normalizeFieldHint(strings.Trim(k.Text(src), "\"'` "))
			}
		}
		if ct == "variable_declarator" {
			if k := cur.ChildByFieldName("name", lang); k != nil {
				return normalizeFieldHint(strings.TrimSuffix(k.Text(src), "Schema"))
			}
		}
	}
	return ""
}

func jsFieldType(decl string) string {
	low := strings.ToLower(decl)
	switch {
	case strings.Contains(low, "number"):
		return "number"
	case strings.Contains(low, "boolean"):
		return "bool"
	case strings.Contains(low, "[]") || strings.Contains(low, "array<"):
		return "array"
	default:
		return "string"
	}
}

func jstsClassifyEffect(cf *CallFact, f *FileFacts) {
	cl := strings.ToLower(cf.Callee)
	rl := strings.ToLower(cf.Receiver)

	// Express / Fastify / Hono route registration: app.post('/v1/orders', createOrder)
	switch cl {
	case "get", "post", "put", "patch", "delete", "all":
		if len(cf.ArgLits) > 0 && strings.HasPrefix(cf.ArgLits[0], "/") &&
			(rl == "app" || rl == "router" || rl == "fastify" || rl == "server" || strings.Contains(rl, "route")) {
			f.Entrypoints = append(f.Entrypoints, EntrypointFact{
				Kind:      "http",
				Method:    strings.ToUpper(cl),
				Path:      cf.ArgLits[0],
				HandlerID: cf.CallerID,
				File:      f.Path,
				Line:      cf.Line,
			})
			return
		}
	}

	// SQL BEGIN / COMMIT via pg client.query("BEGIN")
	if cl == "query" && len(cf.ArgLits) > 0 {
		up := strings.ToUpper(strings.TrimSpace(cf.ArgLits[0]))
		if up == "BEGIN" || strings.HasPrefix(up, "BEGIN ") {
			f.TxScopes = append(f.TxScopes, TxScope{
				ID:        cf.CallerID + "#pgtx",
				CallerID:  cf.CallerID,
				File:      f.Path,
				BeginLine: cf.Line,
				Kind:      "begin_commit",
				Driver:    "postgres",
			})
			return
		}
		if up == "COMMIT" {
			for i := len(f.TxScopes) - 1; i >= 0; i-- {
				if f.TxScopes[i].CallerID == cf.CallerID && f.TxScopes[i].CommitLine == 0 {
					f.TxScopes[i].CommitLine = cf.Line
					break
				}
			}
			return
		}
	}

	// Wall clock
	if (rl == "date" && cl == "now") || cl == "date" {
		cf.Effect = EffectClockWall
		cf.Gateway = "clock"
		return
	}

	// KafkaJS producer/consumer
	if cl == "send" && strings.Contains(rl, "producer") {
		cf.Effect = EffectKafkaProduce
		cf.Gateway = "kafka"
		f.Sinks = append(f.Sinks, SinkFact{Sink: "kafka:produce", Title: "kafka:produce", Plain: "KafkaJS producer send", CallerID: cf.CallerID, File: f.Path, Line: cf.Line})
		return
	}
	if cl == "run" && strings.Contains(rl, "consumer") {
		cf.Effect = EffectKafkaConsume
		cf.Gateway = "kafka"
		return
	}
	if cl == "commitoffsets" {
		cf.Effect = EffectKafkaCommit
		cf.Gateway = "kafka"
		return
	}
}
