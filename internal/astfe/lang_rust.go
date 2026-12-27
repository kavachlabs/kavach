package astfe

import (
	"regexp"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/rust"
)

var (
	reRustUsePath   = regexp.MustCompile(`use\s+([^;]+);`)
	reRustRouteAttr = regexp.MustCompile(`#\[(get|post|put|patch|delete)\(\s*"([^"]+)"`)
	reRustImplFor   = regexp.MustCompile(`impl(?:<[^>]+>)?\s+([A-Za-z_][\w:]*)\s+for\s+([A-Za-z_][\w]*)`)
)

func init() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "rust",
		Extensions: []string{".rs"},
		LanguageFn: rust.Language,
		ClassTypes: map[string]DeclKind{
			"struct_item": DeclStruct,
			"enum_item":   DeclEnum,
			"trait_item":  DeclTrait,
		},
		FunctionTypes: map[string]bool{
			"function_item":           true,
			"function_signature_item": true,
		},
		ImportTypes: map[string]bool{
			"use_declaration": true,
		},
		CallTypes: map[string]bool{
			"call_expression":  true,
			"macro_invocation": true,
		},
		FunctionBoundaryTypes: map[string]bool{
			"function_item":      true,
			"closure_expression": true,
		},
		BranchTypes: map[string]string{
			"if_expression": "if",
			"else_clause":   "else",
			"match_arm":     "match_arm",
		},
		SwitchTypes: map[string]bool{"match_expression": true},
		CaseTypes:   map[string]bool{"match_arm": true},
		BinaryExprTypes: map[string]bool{
			"binary_expression": true,
		},
		EnumMemberTypes: map[string]bool{
			"enum_variant": true,
		},
		NameField:         "name",
		NameFallbackTypes: []string{"type_identifier", "identifier"},
		CallFunctionField: "function",
		CallAccessorTypes: map[string]bool{"field_expression": true, "scoped_identifier": true},
		CallAccessorField: "field",
		CallObjectField:   "value",
		CallArgsField:     "arguments",
		SwitchValueField:  "value",
		CaseValueField:    "pattern",
		ImportHook:        rustImportHook,
		ExtraNodeHook:     rustExtraNodeHook,
		ClassifyEffect:    rustClassifyEffect,
		IsTxBegin: func(callee, recv string) bool {
			return callee == "begin" || callee == "transaction"
		},
		IsTxCommit: func(callee, recv string) bool {
			return callee == "commit"
		},
		IsExportedFn: func(name string, n *gotreesitter.Node, _ *gotreesitter.Language, src []byte) bool {
			return strings.HasPrefix(strings.TrimSpace(n.Text(src)), "pub")
		},
	})
}

func rustImportHook(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
	m := reRustUsePath.FindStringSubmatch(n.Text(src))
	if len(m) < 2 {
		return
	}
	line := int(n.StartPoint().Row) + 1
	raw := strings.TrimSpace(m[1])
	// Expand simple brace groups: crate::repo::{OrderRepo, PgRepo}
	if l := strings.IndexByte(raw, '{'); l >= 0 {
		if r := strings.LastIndexByte(raw, '}'); r > l {
			prefix := strings.TrimRight(raw[:l], ":")
			for _, item := range strings.Split(raw[l+1:r], ",") {
				item = strings.TrimSpace(item)
				if item == "" || item == "self" {
					continue
				}
				orig, local := item, item
				if ap := strings.Split(item, " as "); len(ap) == 2 {
					orig, local = strings.TrimSpace(ap[0]), strings.TrimSpace(ap[1])
				}
				f.Imports = append(f.Imports, ImportFact{
					File:         f.Path,
					Line:         line,
					RawPath:      prefix + "::" + orig,
					LocalName:    local,
					ImportedName: orig,
				})
			}
			return
		}
	}
	local := raw
	if idx := strings.LastIndex(raw, "::"); idx >= 0 {
		local = raw[idx+2:]
	}
	f.Imports = append(f.Imports, ImportFact{
		File:         f.Path,
		Line:         line,
		RawPath:      raw,
		LocalName:    local,
		ImportedName: local,
	})
}

func rustExtraNodeHook(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, inTx bool, txID string, f *FileFacts) {
	nt := n.Type(lang)
	line := int(n.StartPoint().Row) + 1

	switch nt {
	case "impl_item":
		// Record `impl Trait for ConcreteStruct` and bind inner methods to ConcreteStruct!
		txt := n.Text(src)
		head := txt
		if idx := strings.IndexByte(head, '{'); idx >= 0 {
			head = head[:idx]
		}
		if m := reRustImplFor.FindStringSubmatch(head); len(m) == 3 {
			traitName := m[1]
			if idx := strings.LastIndex(traitName, "::"); idx >= 0 {
				traitName = traitName[idx+2:]
			}
			structName := m[2]
			id := makeDeclID(f.Path, "", structName, line)
			f.Decls = append(f.Decls, Decl{
				ID:         id,
				Name:       structName,
				BareName:   structName,
				Kind:       DeclStruct,
				Language:   "rust",
				File:       f.Path,
				Package:    f.Package,
				StartLine:  line,
				EndLine:    int(n.EndPoint().Row) + 1,
				Arity:      -1,
				Exported:   true,
				Implements: []string{traitName},
			})
		}

	case "attribute_item":
		if m := reRustRouteAttr.FindStringSubmatch(n.Text(src)); len(m) == 3 {
			f.Entrypoints = append(f.Entrypoints, EntrypointFact{
				Kind:      "http",
				Method:    strings.ToUpper(m[1]),
				Path:      m[2],
				HandlerID: callerID,
				File:      f.Path,
				Line:      line,
			})
		}

	case "field_declaration":
		nm := n.ChildByFieldName("name", lang)
		tp := n.ChildByFieldName("type", lang)
		if nm == nil {
			return
		}
		fn := normalizeFieldHint(nm.Text(src))
		if fn == "" {
			return
		}
		tpTxt := ""
		if tp != nil {
			tpTxt = tp.Text(src)
		}
		f.StructFields = append(f.StructFields, StructField{
			Owner:     owner,
			CallerID:  callerID,
			File:      f.Path,
			Line:      line,
			JSONName:  fn,
			FieldType: rustFieldType(tpTxt),
			Optional:  strings.HasPrefix(strings.TrimSpace(tpTxt), "Option<"),
		})
	}
}

func rustFieldType(tp string) string {
	low := strings.ToLower(tp)
	switch {
	case strings.Contains(low, "bool"):
		return "bool"
	case strings.Contains(low, "i32") || strings.Contains(low, "i64") || strings.Contains(low, "u32") || strings.Contains(low, "u64") || strings.Contains(low, "f64") || strings.Contains(low, "usize"):
		return "number"
	case strings.Contains(low, "vec<"):
		return "array"
	default:
		return "string"
	}
}

func rustClassifyEffect(cf *CallFact, f *FileFacts) {
	cl := strings.ToLower(cf.Callee)
	rl := strings.ToLower(cf.Receiver)
	if cl == "route" && len(cf.ArgLits) > 0 && strings.HasPrefix(cf.ArgLits[0], "/") {
		f.Entrypoints = append(f.Entrypoints, EntrypointFact{
			Kind:      "http",
			Method:    "ANY",
			Path:      cf.ArgLits[0],
			HandlerID: cf.CallerID,
			File:      f.Path,
			Line:      cf.Line,
		})
		return
	}
	if cl == "execute" || cl == "query" || cl == "query_as" || cl == "fetch_one" || cl == "fetch_all" {
		if strings.Contains(rl, "sqlx") || strings.Contains(rl, "pool") || strings.Contains(rl, "tx") || strings.Contains(rl, "conn") || strings.Contains(rl, "db") {
			if cl == "execute" {
				cf.Effect = EffectDBWrite
				f.Sinks = append(f.Sinks, SinkFact{Sink: "pg:exec", Title: "pg:exec", Plain: "SQLx execute", CallerID: cf.CallerID, File: f.Path, Line: cf.Line})
			} else {
				cf.Effect = EffectDBRead
			}
			cf.Gateway = "postgres"
			return
		}
	}
	if cl == "now" && (strings.Contains(rl, "utc") || strings.Contains(rl, "systemtime") || strings.Contains(rl, "chrono")) {
		cf.Effect = EffectClockWall
		cf.Gateway = "clock"
	}
}
