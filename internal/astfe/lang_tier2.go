package astfe

import (
	"path"
	"regexp"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/c"
	"github.com/odvcencio/gotreesitter/grammars/c_sharp"
	"github.com/odvcencio/gotreesitter/grammars/cpp"
	"github.com/odvcencio/gotreesitter/grammars/elixir"
	"github.com/odvcencio/gotreesitter/grammars/java"
	"github.com/odvcencio/gotreesitter/grammars/kotlin"
	"github.com/odvcencio/gotreesitter/grammars/php"
	"github.com/odvcencio/gotreesitter/grammars/proto"
)

var (
	reSpringMapping = regexp.MustCompile(`@(Get|Post|Put|Patch|Delete|Request)Mapping\s*\(\s*(?:value\s*=\s*)?"([^"]+)"`)
	reCSharpHttp    = regexp.MustCompile(`\[Http(Get|Post|Put|Patch|Delete)\s*\(\s*"([^"]*)"`)
	reProtoEnum     = regexp.MustCompile(`\benum\s+([A-Za-z_]\w*)\s*\{([^}]*)\}`)
	reProtoEnumVal  = regexp.MustCompile(`\b([A-Z][A-Z0-9_]+)\s*=\s*\d+`)
	reProtoRPC      = regexp.MustCompile(`\brpc\s+([A-Za-z_]\w*)\s*\(`)
	reElixirAtom    = regexp.MustCompile(`:([a-z_][a-z0-9_]*)`)
)

func init() {
	registerJavaConfig()
	registerKotlinConfig()
	registerCSharpConfig()
	registerPHPConfig()
	registerElixirConfig()
	registerNativeCCppConfigs()
	RegisterFileExtractor(extractProtoFile, ".proto")
}

func registerJavaConfig() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "java",
		Extensions: []string{".java"},
		LanguageFn: java.Language,
		ClassTypes: map[string]DeclKind{
			"class_declaration":     DeclClass,
			"interface_declaration": DeclInterface,
			"enum_declaration":      DeclEnum,
			"record_declaration":    DeclClass,
		},
		FunctionTypes: map[string]bool{
			"method_declaration":      true,
			"constructor_declaration": true,
		},
		ImportTypes: map[string]bool{"import_declaration": true},
		CallTypes:   map[string]bool{"method_invocation": true, "object_creation_expression": true},
		BranchTypes: map[string]string{
			"if_statement":                 "if",
			"switch_block_statement_group": "case",
			"switch_rule":                  "case",
			"catch_clause":                 "catch",
		},
		SwitchTypes:       map[string]bool{"switch_expression": true, "switch_statement": true},
		CaseTypes:         map[string]bool{"switch_label": true, "switch_rule": true},
		BinaryExprTypes:   map[string]bool{"binary_expression": true},
		EnumMemberTypes:   map[string]bool{"enum_constant": true},
		NameField:         "name",
		CallFunctionField: "name",
		CallObjectField:   "object",
		CallArgsField:     "arguments",
		SwitchValueField:  "condition",
		ImportHook: func(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
			raw := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(n.Text(src)), "import "), ";"))
			raw = strings.TrimPrefix(raw, "static ")
			local := raw
			if dot := strings.LastIndexByte(raw, '.'); dot >= 0 {
				local = raw[dot+1:]
			}
			f.Imports = append(f.Imports, ImportFact{
				File: f.Path, Line: int(n.StartPoint().Row) + 1, RawPath: raw, LocalName: local, ImportedName: local,
			})
		},
		ExtraNodeHook: func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, _ bool, _ string, f *FileFacts) {
			nt := n.Type(lang)
			if nt == "annotation" || nt == "marker_annotation" {
				if m := reSpringMapping.FindStringSubmatch(n.Text(src)); len(m) == 3 {
					method := strings.ToUpper(m[1])
					if method == "REQUEST" {
						method = "ANY"
					}
					f.Entrypoints = append(f.Entrypoints, EntrypointFact{
						Kind: "http", Method: method, Path: m[2], HandlerID: callerID, File: f.Path, Line: int(n.StartPoint().Row) + 1,
					})
				}
			}
		},
		IsTxBegin:  func(callee, _ string) bool { return callee == "begin" || callee == "beginTransaction" },
		IsTxCommit: func(callee, _ string) bool { return callee == "commit" },
		IsTxClosure: func(callee, _ string) bool {
			return callee == "execute" || callee == "executeWithoutResult"
		},
	})
}

func registerKotlinConfig() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "kotlin",
		Extensions: []string{".kt", ".kts"},
		LanguageFn: kotlin.Language,
		ClassTypes: map[string]DeclKind{
			"class_declaration":  DeclClass,
			"object_declaration": DeclClass,
		},
		FunctionTypes: map[string]bool{"function_declaration": true},
		ImportTypes:   map[string]bool{"import_header": true, "import": true},
		CallTypes:     map[string]bool{"call_expression": true},
		BranchTypes: map[string]string{
			"if_expression": "if",
			"when_entry":    "case",
			"catch_block":   "catch",
		},
		SwitchTypes:       map[string]bool{"when_expression": true},
		CaseTypes:         map[string]bool{"when_entry": true},
		BinaryExprTypes:   map[string]bool{"equality_expression": true},
		EnumMemberTypes:   map[string]bool{"enum_entry": true},
		NameField:         "name",
		NameFallbackTypes: []string{"simple_identifier", "type_identifier", "identifier"},
		CallAccessorTypes: map[string]bool{"navigation_expression": true},
		ImportHook: func(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
			raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(n.Text(src)), "import "))
			local := raw
			if dot := strings.LastIndexByte(raw, '.'); dot >= 0 {
				local = raw[dot+1:]
			}
			f.Imports = append(f.Imports, ImportFact{
				File: f.Path, Line: int(n.StartPoint().Row) + 1, RawPath: raw, LocalName: local, ImportedName: local,
			})
		},
		ExtraNodeHook: func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, _ bool, _ string, f *FileFacts) {
			if n.Type(lang) == "annotation" {
				if m := reSpringMapping.FindStringSubmatch(n.Text(src)); len(m) == 3 {
					method := strings.ToUpper(m[1])
					if method == "REQUEST" {
						method = "ANY"
					}
					f.Entrypoints = append(f.Entrypoints, EntrypointFact{
						Kind: "http", Method: method, Path: m[2], HandlerID: callerID, File: f.Path, Line: int(n.StartPoint().Row) + 1,
					})
				}
			}
		},
		IsTxBegin:   func(callee, _ string) bool { return callee == "begin" || callee == "beginTransaction" },
		IsTxCommit:  func(callee, _ string) bool { return callee == "commit" },
		IsTxClosure: func(callee, _ string) bool { return callee == "transaction" },
	})
}

func registerCSharpConfig() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "csharp",
		Extensions: []string{".cs"},
		LanguageFn: c_sharp.Language,
		ClassTypes: map[string]DeclKind{
			"class_declaration":     DeclClass,
			"interface_declaration": DeclInterface,
			"struct_declaration":    DeclStruct,
			"record_declaration":    DeclClass,
			"enum_declaration":      DeclEnum,
		},
		FunctionTypes: map[string]bool{"method_declaration": true},
		ImportTypes:   map[string]bool{"using_directive": true},
		CallTypes:     map[string]bool{"invocation_expression": true, "object_creation_expression": true},
		BranchTypes: map[string]string{
			"if_statement":   "if",
			"switch_section": "case",
			"catch_clause":   "catch",
		},
		SwitchTypes:       map[string]bool{"switch_statement": true, "switch_expression": true},
		CaseTypes:         map[string]bool{"case_switch_label": true, "switch_expression_arm": true},
		BinaryExprTypes:   map[string]bool{"binary_expression": true},
		EnumMemberTypes:   map[string]bool{"enum_member_declaration": true},
		NameField:         "name",
		NameFallbackTypes: []string{"identifier"},
		CallFunctionField: "function",
		CallAccessorTypes: map[string]bool{"member_access_expression": true},
		CallAccessorField: "name",
		CallObjectField:   "expression",
		CallArgsField:     "arguments",
		SwitchValueField:  "value",
		ImportHook: func(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
			raw := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(n.Text(src)), "using "), ";"))
			local := raw
			if dot := strings.LastIndexByte(raw, '.'); dot >= 0 {
				local = raw[dot+1:]
			}
			f.Imports = append(f.Imports, ImportFact{
				File: f.Path, Line: int(n.StartPoint().Row) + 1, RawPath: raw, LocalName: local,
			})
		},
		ExtraNodeHook: func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, _ bool, _ string, f *FileFacts) {
			if n.Type(lang) == "attribute_list" {
				if m := reCSharpHttp.FindStringSubmatch(n.Text(src)); len(m) == 3 {
					p := m[2]
					if !strings.HasPrefix(p, "/") {
						p = "/" + p
					}
					f.Entrypoints = append(f.Entrypoints, EntrypointFact{
						Kind: "http", Method: strings.ToUpper(m[1]), Path: p, HandlerID: callerID, File: f.Path, Line: int(n.StartPoint().Row) + 1,
					})
				}
			}
		},
		IsTxBegin: func(callee, _ string) bool {
			cl := strings.ToLower(callee)
			return cl == "begintransaction" || cl == "begintransactionasync"
		},
		IsTxCommit: func(callee, _ string) bool {
			cl := strings.ToLower(callee)
			return cl == "commit" || cl == "commitasync"
		},
	})
}

func registerPHPConfig() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "php",
		Extensions: []string{".php"},
		LanguageFn: php.Language,
		ClassTypes: map[string]DeclKind{
			"class_declaration":     DeclClass,
			"interface_declaration": DeclInterface,
			"trait_declaration":     DeclTrait,
			"enum_declaration":      DeclEnum,
		},
		FunctionTypes: map[string]bool{
			"function_definition": true,
			"method_declaration":  true,
		},
		ImportTypes: map[string]bool{"namespace_use_clause": true},
		CallTypes: map[string]bool{
			"function_call_expression": true,
			"member_call_expression":   true,
			"scoped_call_expression":   true,
		},
		BranchTypes: map[string]string{
			"if_statement":                 "if",
			"case_statement":               "case",
			"match_conditional_expression": "match_arm",
			"catch_clause":                 "catch",
		},
		SwitchTypes:       map[string]bool{"switch_statement": true, "match_expression": true},
		CaseTypes:         map[string]bool{"case_statement": true, "match_conditional_expression": true},
		BinaryExprTypes:   map[string]bool{"binary_expression": true},
		EnumMemberTypes:   map[string]bool{"enum_case": true},
		NameField:         "name",
		NameFallbackTypes: []string{"name"},
		CallFunctionField: "function",
		CallAccessorTypes: map[string]bool{"member_call_expression": true, "scoped_call_expression": true},
		CallAccessorField: "name",
		CallObjectField:   "object",
		CallArgsField:     "arguments",
		ImportHook: func(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
			raw := strings.TrimSpace(n.Text(src))
			local := raw
			if idx := strings.LastIndexByte(raw, '\\'); idx >= 0 {
				local = raw[idx+1:]
			}
			f.Imports = append(f.Imports, ImportFact{
				File: f.Path, Line: int(n.StartPoint().Row) + 1, RawPath: raw, LocalName: local, ImportedName: local,
			})
		},
		IsTxBegin:   func(callee, _ string) bool { return strings.ToLower(callee) == "begintransaction" },
		IsTxCommit:  func(callee, _ string) bool { return strings.ToLower(callee) == "commit" },
		IsTxClosure: func(callee, _ string) bool { return strings.ToLower(callee) == "transaction" },
	})
}

func registerElixirConfig() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "elixir",
		Extensions: []string{".ex", ".exs"},
		LanguageFn: elixir.Language,
		CallTypes:  map[string]bool{"call": true},
		BranchTypes: map[string]string{
			"stab_clause": "case",
		},
		NameFallbackTypes: []string{"alias", "identifier"},
		CallFunctionField: "target",
		CallArgsField:     "arguments",
		ExtraNodeHook: func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, _ bool, _ string, f *FileFacts) {
			if n.Type(lang) != "call" {
				return
			}
			txt := strings.TrimSpace(n.Text(src))
			line := int(n.StartPoint().Row) + 1
			switch {
			case strings.HasPrefix(txt, "defmodule "):
				rest := strings.TrimPrefix(txt, "defmodule ")
				if sp := strings.IndexAny(rest, " \t\n,"); sp > 0 {
					mod := strings.TrimSpace(rest[:sp])
					f.Decls = append(f.Decls, Decl{
						ID: makeDeclID(f.Path, "", mod, line), Name: mod, BareName: mod, Kind: DeclModule,
						Language: "elixir", File: f.Path, Package: f.Package, StartLine: line, EndLine: int(n.EndPoint().Row) + 1, Arity: -1, Exported: true,
					})
				}
			case strings.HasPrefix(txt, "def ") || strings.HasPrefix(txt, "defp "):
				exported := strings.HasPrefix(txt, "def ")
				rest := strings.TrimPrefix(strings.TrimPrefix(txt, "def "), "defp ")
				if sp := strings.IndexAny(rest, " (\t\n"); sp > 0 {
					fn := strings.TrimSpace(rest[:sp])
					if isCleanIdentOrLit(fn) {
						f.Decls = append(f.Decls, Decl{
							ID: makeDeclID(f.Path, owner, fn, line), Name: fn, BareName: fn, Owner: owner, Kind: DeclFunction,
							Language: "elixir", File: f.Path, Package: f.Package, StartLine: line, EndLine: int(n.EndPoint().Row) + 1, Arity: -1, Exported: exported,
						})
					}
				}
			case strings.HasPrefix(txt, "case "):
				var vals []string
				for _, m := range reElixirAtom.FindAllStringSubmatch(txt, 8) {
					if m[1] != "ok" && m[1] != "error" && m[1] != "nil" {
						vals = appendUniqueStrings(vals, m[1])
					}
				}
				if len(vals) >= 2 {
					head := txt[5:]
					if sp := strings.Index(head, " do"); sp > 0 {
						fh := extractFieldHintFromExpr(head[:sp])
						if fh != "" {
							f.BranchLiterals = append(f.BranchLiterals, BranchLiteral{
								CallerID: callerID, File: f.Path, Line: line, FieldHint: fh, Values: vals, ValueKind: "string", SourceKind: "match",
							})
						}
					}
				}
			}
		},
		IsTxClosure: func(callee, _ string) bool { return callee == "transaction" },
	})
}

func registerNativeCCppConfigs() {
	makeCfg := func(name string, exts []string, langFn func() *gotreesitter.Language) *LanguageConfig {
		return &LanguageConfig{
			Name:       name,
			Extensions: exts,
			LanguageFn: langFn,
			ClassTypes: map[string]DeclKind{
				"class_specifier":  DeclClass,
				"struct_specifier": DeclStruct,
				"enum_specifier":   DeclEnum,
			},
			FunctionTypes: map[string]bool{"function_definition": true},
			ImportTypes:   map[string]bool{"preproc_include": true},
			CallTypes:     map[string]bool{"call_expression": true},
			BranchTypes: map[string]string{
				"if_statement":   "if",
				"case_statement": "case",
				"catch_clause":   "catch",
			},
			SwitchTypes:       map[string]bool{"switch_statement": true},
			CaseTypes:         map[string]bool{"case_statement": true},
			BinaryExprTypes:   map[string]bool{"binary_expression": true},
			EnumMemberTypes:   map[string]bool{"enumerator": true},
			NameField:         "name",
			NameFallbackTypes: []string{"type_identifier", "identifier", "field_identifier"},
			CallFunctionField: "function",
			CallAccessorTypes: map[string]bool{"field_expression": true, "qualified_identifier": true},
			CallAccessorField: "field",
			CallObjectField:   "argument",
			CallArgsField:     "arguments",
			SwitchValueField:  "condition",
			CaseValueField:    "value",
			ImportHook: func(n *gotreesitter.Node, _ *gotreesitter.Language, src []byte, f *FileFacts) {
				txt := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(n.Text(src)), "#include"))
				raw := strings.Trim(strings.TrimSpace(txt), `"<>`)
				if raw != "" {
					f.Imports = append(f.Imports, ImportFact{
						File: f.Path, Line: int(n.StartPoint().Row) + 1, RawPath: raw, LocalName: path.Base(raw),
					})
				}
			},
			IsTxBegin:  func(callee, _ string) bool { return strings.ToLower(callee) == "begin" },
			IsTxCommit: func(callee, _ string) bool { return strings.ToLower(callee) == "commit" },
		}
	}
	RegisterLanguageConfig(makeCfg("c", []string{".c", ".h"}, c.Language))
	RegisterLanguageConfig(makeCfg("cpp", []string{".cc", ".cpp", ".cxx", ".hpp", ".hh"}, cpp.Language))
}

// extractProtoFile extracts Protobuf enums (for domain vocabulary) and service RPC entrypoints.
func extractProtoFile(rel string, src []byte, opts BuildOptions) (*FileFacts, error) {
	facts := &FileFacts{
		Path:     rel,
		Language: "proto",
		Package:  path.Dir(rel),
	}
	lang := proto.Language()
	_ = parseBounded(lang, src, opts.timeoutUS(), func(root *gotreesitter.Node) {
		var walk func(*gotreesitter.Node, int)
		walk = func(n *gotreesitter.Node, d int) {
			if n == nil || d > 16 {
				return
			}
			nt := n.Type(lang)
			line := int(n.StartPoint().Row) + 1
			if nt == "enum" {
				extractProtoEnumBlock(rel, line, n.Text(src), facts)
				return
			}
			if nt == "rpc" {
				if m := reProtoRPC.FindStringSubmatch(n.Text(src)); len(m) == 2 {
					facts.Entrypoints = append(facts.Entrypoints, EntrypointFact{
						Kind: "grpc", Method: "GRPC", Path: m[1], HandlerName: m[1], File: rel, Line: line,
					})
				}
				return
			}
			for _, ch := range n.Children() {
				walk(ch, d+1)
			}
		}
		walk(root, 0)
	})
	if len(facts.BranchLiterals) == 0 && len(facts.Entrypoints) == 0 {
		extractProtoEnumBlock(rel, 1, string(src), facts)
		for _, m := range reProtoRPC.FindAllStringSubmatch(string(src), -1) {
			facts.Entrypoints = append(facts.Entrypoints, EntrypointFact{
				Kind: "grpc", Method: "GRPC", Path: m[1], HandlerName: m[1], File: rel, Line: 1,
			})
		}
	}
	return facts, nil
}

func extractProtoEnumBlock(rel string, line int, txt string, facts *FileFacts) {
	for _, em := range reProtoEnum.FindAllStringSubmatch(txt, -1) {
		name := em[1]
		var vals []string
		for _, vm := range reProtoEnumVal.FindAllStringSubmatch(em[2], -1) {
			v := vm[1]
			if strings.HasSuffix(v, "_UNSPECIFIED") || strings.HasSuffix(v, "_UNKNOWN") {
				continue
			}
			vals = appendUniqueStrings(vals, v, strings.ToLower(v))
		}
		if len(vals) > 0 {
			facts.BranchLiterals = append(facts.BranchLiterals, BranchLiteral{
				File: rel, Line: line, FieldHint: normalizeFieldHint(name), Values: vals, ValueKind: "string", SourceKind: "proto",
			})
		}
	}
}
