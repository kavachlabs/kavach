package astfe

import (
	"regexp"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars/python"
)

var (
	rePyRouteDecor  = regexp.MustCompile(`@[A-Za-z_][\w.]*\.(get|post|put|patch|delete|route)\(\s*['"]([^'"]+)['"]`)
	rePyLiteralType = regexp.MustCompile(`Literal\[([^\]]+)\]`)
	rePyStrLit      = regexp.MustCompile(`['"]([A-Za-z0-9._:-]+)['"]`)
)

func init() {
	RegisterLanguageConfig(&LanguageConfig{
		Name:       "python",
		Extensions: []string{".py"},
		LanguageFn: python.Language,
		ClassTypes: map[string]DeclKind{
			"class_definition": DeclClass,
		},
		FunctionTypes: map[string]bool{
			"function_definition": true,
		},
		ImportTypes: map[string]bool{
			"import_statement":      true,
			"import_from_statement": true,
		},
		CallTypes: map[string]bool{
			"call": true,
		},
		FunctionBoundaryTypes: map[string]bool{
			"function_definition": true,
			"lambda":              true,
		},
		BranchTypes: map[string]string{
			"if_statement":  "if",
			"elif_clause":   "if",
			"else_clause":   "else",
			"case_clause":   "match_arm",
			"except_clause": "catch",
		},
		SwitchTypes: map[string]bool{"match_statement": true},
		CaseTypes:   map[string]bool{"case_clause": true},
		BinaryExprTypes: map[string]bool{
			"comparison_operator": true,
		},
		NameField:         "name",
		NameFallbackTypes: []string{"identifier"},
		CallFunctionField: "function",
		CallAccessorTypes: map[string]bool{"attribute": true},
		CallAccessorField: "attribute",
		CallObjectField:   "object",
		CallArgsField:     "arguments",
		SwitchValueField:  "subject",
		ImportHook:        pythonImportHook,
		ExtraNodeHook:     pythonExtraNodeHook,
		ClassifyEffect:    pythonClassifyEffect,
		IsTxBegin: func(callee, recv string) bool {
			cl := strings.ToLower(callee)
			return cl == "begin" || cl == "transaction"
		},
		IsTxCommit: func(callee, recv string) bool {
			return strings.ToLower(callee) == "commit"
		},
		IsTxClosure: func(callee, recv string) bool {
			cl := strings.ToLower(callee)
			return cl == "atomic"
		},
	})
}

func pythonImportHook(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, f *FileFacts) {
	txt := strings.TrimSpace(n.Text(src))
	line := int(n.StartPoint().Row) + 1
	nt := n.Type(lang)
	if nt == "import_from_statement" {
		// from pkg.sub import Foo, Bar as Baz
		parts := strings.SplitN(txt, " import ", 2)
		if len(parts) != 2 {
			return
		}
		mod := strings.TrimSpace(strings.TrimPrefix(parts[0], "from "))
		names := strings.Trim(strings.TrimSpace(parts[1]), "()")
		for _, item := range strings.Split(names, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			orig, local := item, item
			if ap := strings.Split(item, " as "); len(ap) == 2 {
				orig, local = strings.TrimSpace(ap[0]), strings.TrimSpace(ap[1])
			}
			f.Imports = append(f.Imports, ImportFact{
				File:         f.Path,
				Line:         line,
				RawPath:      mod,
				LocalName:    local,
				ImportedName: orig,
			})
		}
		return
	}
	rest := strings.TrimPrefix(txt, "import ")
	for _, item := range strings.Split(rest, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		raw, local := item, item
		if ap := strings.Split(item, " as "); len(ap) == 2 {
			raw, local = strings.TrimSpace(ap[0]), strings.TrimSpace(ap[1])
		} else if dot := strings.LastIndexByte(raw, '.'); dot >= 0 {
			local = raw[dot+1:]
		}
		f.Imports = append(f.Imports, ImportFact{
			File:      f.Path,
			Line:      line,
			RawPath:   raw,
			LocalName: local,
		})
	}
}

func pythonExtraNodeHook(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, inTx bool, txID string, f *FileFacts) {
	nt := n.Type(lang)
	line := int(n.StartPoint().Row) + 1
	switch nt {
	case "decorator":
		txt := n.Text(src)
		if m := rePyRouteDecor.FindStringSubmatch(txt); len(m) == 3 {
			method := strings.ToUpper(m[1])
			if method == "ROUTE" {
				method = "ANY"
			}
			f.Entrypoints = append(f.Entrypoints, EntrypointFact{
				Kind:      "http",
				Method:    method,
				Path:      m[2],
				HandlerID: callerID,
				File:      f.Path,
				Line:      line,
			})
		}
	case "with_statement":
		// Lexical transaction context managers: `with session.begin():` / `async with conn.transaction():`
		txt := n.Text(src)
		head := txt
		if idx := strings.IndexByte(head, ':'); idx >= 0 {
			head = head[:idx]
		}
		low := strings.ToLower(head)
		if strings.Contains(low, ".begin(") || strings.Contains(low, ".transaction(") || strings.Contains(low, "transaction.atomic") {
			f.TxScopes = append(f.TxScopes, TxScope{
				ID:         callerID + "#pytx",
				CallerID:   callerID,
				File:       f.Path,
				BeginLine:  line,
				CommitLine: int(n.EndPoint().Row) + 1,
				Kind:       "closure",
				Driver:     "postgres",
			})
		}
	case "assignment":
		// Harvest Python Enum members or Pydantic Literal["restock", "return"] annotations
		txt := n.Text(src)
		if lm := rePyLiteralType.FindStringSubmatch(txt); len(lm) == 2 {
			var vals []string
			for _, sm := range rePyStrLit.FindAllStringSubmatch(lm[1], -1) {
				if len(sm) == 2 {
					vals = appendUniqueStrings(vals, sm[1])
				}
			}
			if len(vals) >= 2 && n.NamedChildCount() > 0 {
				fh := normalizeFieldHint(n.NamedChild(0).Text(src))
				if fh != "" {
					f.BranchLiterals = append(f.BranchLiterals, BranchLiteral{
						CallerID:   callerID,
						File:       f.Path,
						Line:       line,
						FieldHint:  fh,
						Values:     vals,
						ValueKind:  "string",
						SourceKind: "enum",
					})
				}
			}
		}
		// Optional fields in dataclasses / Pydantic models: coupon: Optional[str] = None
		if strings.Contains(txt, "Optional[") || strings.Contains(txt, "| None") {
			if n.NamedChildCount() > 0 {
				fh := normalizeFieldHint(n.NamedChild(0).Text(src))
				if fh != "" {
					f.StructFields = append(f.StructFields, StructField{
						Owner:     owner,
						CallerID:  callerID,
						File:      f.Path,
						Line:      line,
						JSONName:  fh,
						FieldType: "string",
						Optional:  true,
					})
				}
			}
		}
	}
}

func pythonClassifyEffect(cf *CallFact, f *FileFacts) {
	cl := strings.ToLower(cf.Callee)
	rl := strings.ToLower(cf.Receiver)
	if (cl == "now" || cl == "utcnow" || cl == "time") && (strings.Contains(rl, "datetime") || rl == "time") {
		cf.Effect = EffectClockWall
		cf.Gateway = "clock"
		return
	}
	if cl == "delay" || cl == "apply_async" {
		cf.Effect = EffectQueueEnqueue
		cf.Gateway = "queue"
		f.Sinks = append(f.Sinks, SinkFact{Sink: "queue:enqueue", Title: "queue:enqueue", Plain: "Celery task enqueue", CallerID: cf.CallerID, File: f.Path, Line: cf.Line})
	}
}
