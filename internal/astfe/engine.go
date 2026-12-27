package astfe

import (
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/odvcencio/gotreesitter"
)

// LanguageConfig parameterizes the generic pure-Go Tree-sitter CST walker
// (inspired by Graphify's extractors/models.py + engine.py), allowing new
// languages to plug in as concise declarative tables plus small hooks.
type LanguageConfig struct {
	Name       string
	Extensions []string
	LanguageFn func() *gotreesitter.Language

	// Structural CST node types
	ClassTypes            map[string]DeclKind // e.g. "class_declaration": DeclClass
	FunctionTypes         map[string]bool     // e.g. "function_declaration": true
	ImportTypes           map[string]bool     // e.g. "import_statement": true
	ExportTypes           map[string]bool     // e.g. "export_statement": true
	CallTypes             map[string]bool     // e.g. "call_expression": true
	FunctionBoundaryTypes map[string]bool     // stop attributing inner closure calls to outer fn only when tracked
	BranchTypes           map[string]string   // e.g. "if_statement": "if", "switch_case": "case"
	SwitchTypes           map[string]bool     // e.g. "switch_statement", "match_expression"
	CaseTypes             map[string]bool     // e.g. "switch_case", "match_arm"
	BinaryExprTypes       map[string]bool     // e.g. "binary_expression", "comparison_operator"
	StringLitTypes        map[string]bool     // e.g. "string", "string_fragment", "string_literal"
	EnumMemberTypes       map[string]bool     // e.g. "enum_constant", "enum_assignment", "enum_variant"

	// Field names for generic extraction
	NameField         string
	NameFallbackTypes []string
	BodyField         string
	CallFunctionField string
	CallAccessorTypes map[string]bool
	CallAccessorField string
	CallObjectField   string
	CallArgsField     string
	SwitchValueField  string
	CaseValueField    string
	ImplementsField   string

	// Optional per-language hooks (keep generic walker small and clean)
	SanitizeName   func(string) string
	ImportHook     func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, f *FileFacts)
	ExportHook     func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, f *FileFacts)
	ExtraNodeHook  func(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, owner, callerID string, inTx bool, txID string, f *FileFacts)
	ClassifyEffect func(call *CallFact, f *FileFacts)
	IsTxBegin      func(callee, receiver string) bool
	IsTxCommit     func(callee, receiver string) bool
	IsTxClosure    func(callee, receiver string) bool
	IsExportedFn   func(name string, n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool
}

// FileExtractor is implemented by bespoke extractors (Go via go/ast, SQL, Proto, etc.).
type FileExtractor func(rel string, src []byte, opts BuildOptions) (*FileFacts, error)

var (
	extConfigs    = map[string]*LanguageConfig{}
	extExtractors = map[string]FileExtractor{}
)

// RegisterLanguageConfig registers a declarative LanguageConfig for its file extensions.
func RegisterLanguageConfig(cfg *LanguageConfig) {
	if cfg == nil {
		return
	}
	for _, ext := range cfg.Extensions {
		extConfigs[strings.ToLower(ext)] = cfg
	}
}

// RegisterFileExtractor registers a bespoke extractor for specific extensions (e.g. .go).
func RegisterFileExtractor(fn FileExtractor, exts ...string) {
	for _, ext := range exts {
		extExtractors[strings.ToLower(ext)] = fn
	}
}

// SupportedExtensions returns a sorted list of all file extensions supported by astfe.
func SupportedExtensions() []string {
	seen := map[string]bool{}
	for ext := range extConfigs {
		seen[ext] = true
	}
	for ext := range extExtractors {
		seen[ext] = true
	}
	out := make([]string, 0, len(seen))
	for ext := range seen {
		out = append(out, ext)
	}
	sort.Strings(out)
	return out
}

// LanguageForPath returns the canonical language identifier for a file path.
func LanguageForPath(rel string) string {
	ext := strings.ToLower(path.Ext(rel))
	if ext == ".go" {
		return "go"
	}
	if cfg, ok := extConfigs[ext]; ok {
		return cfg.Name
	}
	switch ext {
	case ".sql":
		return "sql"
	case ".proto":
		return "proto"
	}
	return ""
}

// ExtractFile extracts FileFacts for a single source file using the registered
// native or pure-Go Tree-sitter extractor.
func ExtractFile(rel string, src []byte, opts BuildOptions) (*FileFacts, error) {
	rel = filepath.ToSlash(rel)
	ext := strings.ToLower(path.Ext(rel))
	if reason := checkSourceSafety(rel, src, opts.maxFileBytes()); reason != "" {
		return &FileFacts{Path: rel, Language: LanguageForPath(rel), SkippedReason: reason}, nil
	}
	hash := sha256Hex(src)
	if opts.Cache != nil {
		if cached, ok := opts.Cache.Get(rel, hash); ok && cached != nil {
			return cached, nil
		}
	}

	var (
		facts *FileFacts
		err   error
	)
	if fn, ok := extExtractors[ext]; ok {
		facts, err = fn(rel, src, opts)
	} else if cfg, ok := extConfigs[ext]; ok {
		facts, err = extractWithConfig(rel, src, cfg, opts)
	} else {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if facts != nil {
		facts.Path = rel
		facts.SHA256 = hash
		if opts.Cache != nil {
			opts.Cache.Put(rel, hash, facts)
		}
	}
	return facts, nil
}

// extractWithConfig runs the shared generic pure-Go Tree-sitter CST walk.
func extractWithConfig(rel string, src []byte, cfg *LanguageConfig, opts BuildOptions) (*FileFacts, error) {
	facts := &FileFacts{
		Path:     rel,
		Language: cfg.Name,
		Package:  path.Dir(rel),
	}
	lang := cfg.LanguageFn()
	if lang == nil {
		return facts, nil
	}

	err := parseBounded(lang, src, opts.timeoutUS(), func(root *gotreesitter.Node) {
		walkCtx := &cstWalkState{
			cfg:       cfg,
			lang:      lang,
			src:       src,
			facts:     facts,
			callOrder: map[string]int{},
			txCounter: 0,
		}
		walkCtx.walk(root, "", fileScopeID(rel), false, "", 0)
	})
	if err != nil {
		facts.SkippedReason = "parse_error"
		return facts, nil
	}
	return facts, nil
}

type cstWalkState struct {
	cfg       *LanguageConfig
	lang      *gotreesitter.Language
	src       []byte
	facts     *FileFacts
	visited   int
	callOrder map[string]int
	txCounter int
	activeTx  map[string]*TxScope // callerID -> open imperative tx scope
}

func fileScopeID(rel string) string {
	return rel + "::<file>"
}

func makeDeclID(rel, owner, name string, line int) string {
	if owner != "" {
		return fmt.Sprintf("%s::%s.%s", rel, owner, name)
	}
	if name == "" {
		return fmt.Sprintf("%s::anon@%d", rel, line)
	}
	return fmt.Sprintf("%s::%s", rel, name)
}

func (w *cstWalkState) walk(n *gotreesitter.Node, owner, callerID string, inTx bool, txID string, depth int) {
	if n == nil || w.visited >= DefaultMaxWalkNodes || depth > 96 {
		return
	}
	w.visited++
	nt := n.Type(w.lang)
	startLine := int(n.StartPoint().Row) + 1
	endLine := int(n.EndPoint().Row) + 1

	// 1. Imports / Exports
	if w.cfg.ImportTypes[nt] && w.cfg.ImportHook != nil {
		w.cfg.ImportHook(n, w.lang, w.src, w.facts)
	}
	if w.cfg.ExportTypes[nt] && w.cfg.ExportHook != nil {
		w.cfg.ExportHook(n, w.lang, w.src, w.facts)
	}

	// 2. Class / Struct / Interface / Trait / Enum container declarations
	if kind, isClass := w.cfg.ClassTypes[nt]; isClass {
		name := w.extractName(n)
		if name != "" {
			if w.cfg.SanitizeName != nil {
				name = w.cfg.SanitizeName(name)
			}
			id := makeDeclID(w.facts.Path, owner, name, startLine)
			decl := Decl{
				ID:        id,
				Name:      name,
				BareName:  name,
				Owner:     owner,
				Kind:      kind,
				Language:  w.cfg.Name,
				File:      w.facts.Path,
				Package:   w.facts.Package,
				StartLine: startLine,
				EndLine:   endLine,
				Arity:     -1,
				Exported:  w.isExported(name, n),
			}
			if w.cfg.ImplementsField != "" {
				if implNode := n.ChildByFieldName(w.cfg.ImplementsField, w.lang); implNode != nil {
					decl.Implements = append(decl.Implements, collectTypeIdents(implNode, w.lang, w.src)...)
				}
			}
			// Also inspect heritage / supertype children for languages where implements is unnamed.
			decl.Implements = appendUniqueStrings(decl.Implements, collectHeritageIdents(n, w.lang, w.src)...)
			w.facts.Decls = append(w.facts.Decls, decl)

			// If enum, harvest enum member names as domain vocabulary!
			if kind == DeclEnum {
				vals := w.collectEnumMembers(n)
				if len(vals) > 0 {
					w.facts.BranchLiterals = append(w.facts.BranchLiterals, BranchLiteral{
						CallerID:   callerID,
						File:       w.facts.Path,
						Line:       startLine,
						FieldHint:  normalizeFieldHint(name),
						Values:     vals,
						ValueKind:  "string",
						SourceKind: "enum",
					})
				}
			}

			if w.cfg.ExtraNodeHook != nil {
				w.cfg.ExtraNodeHook(n, w.lang, w.src, owner, callerID, inTx, txID, w.facts)
			}
			// Recurse into class body with updated owner.
			for _, ch := range n.Children() {
				w.walk(ch, name, callerID, inTx, txID, depth+1)
			}
			return
		}
	}

	// 3. Function / Method declarations
	if w.cfg.FunctionTypes[nt] {
		bare := w.extractName(n)
		if bare != "" {
			if w.cfg.SanitizeName != nil {
				bare = w.cfg.SanitizeName(bare)
			}
			fullName := bare
			kind := DeclFunction
			if owner != "" {
				fullName = owner + "." + bare
				kind = DeclMethod
			}
			id := makeDeclID(w.facts.Path, owner, bare, startLine)
			hasTxAttr := hasTransactionalAnnotation(n, w.lang, w.src)
			decl := Decl{
				ID:        id,
				Name:      fullName,
				BareName:  bare,
				Owner:     owner,
				Kind:      kind,
				Language:  w.cfg.Name,
				File:      w.facts.Path,
				Package:   w.facts.Package,
				StartLine: startLine,
				EndLine:   endLine,
				Arity:     countParamArity(n, w.lang),
				Exported:  w.isExported(bare, n),
				HasTxAttr: hasTxAttr,
			}
			w.facts.Decls = append(w.facts.Decls, decl)
			fnInTx := inTx || hasTxAttr
			fnTxID := txID
			if hasTxAttr {
				w.txCounter++
				fnTxID = fmt.Sprintf("%s#tx%d", id, w.txCounter)
				w.facts.TxScopes = append(w.facts.TxScopes, TxScope{
					ID:        fnTxID,
					CallerID:  id,
					File:      w.facts.Path,
					BeginLine: startLine,
					Kind:      "decorator",
				})
			}
			if w.cfg.ExtraNodeHook != nil {
				w.cfg.ExtraNodeHook(n, w.lang, w.src, owner, id, fnInTx, fnTxID, w.facts)
			}
			for _, ch := range n.Children() {
				w.walk(ch, owner, id, fnInTx, fnTxID, depth+1)
			}
			return
		}
	}

	// 4. Branch blocks (for PR uncovered_patch_branch checking)
	if brKind, ok := w.cfg.BranchTypes[nt]; ok {
		w.facts.Branches = append(w.facts.Branches, BranchBlock{
			CallerID:  callerID,
			FuncName:  callerFuncName(callerID),
			File:      w.facts.Path,
			Kind:      brKind,
			StartLine: startLine,
			EndLine:   endLine,
		})
	}

	// 5. Switch / Match vocabulary harvesting
	if w.cfg.SwitchTypes[nt] {
		w.harvestSwitchLiterals(n, callerID)
	}

	// 6. Equality guard vocabulary harvesting (e.g. if ev.op === "return" or x == "paid")
	if w.cfg.BinaryExprTypes[nt] {
		w.harvestEqualityLiteral(n, callerID)
	}

	// 7. Calls + Transaction Scope Detection
	childInTx := inTx
	childTxID := txID
	if w.activeTx != nil {
		if open, ok := w.activeTx[callerID]; ok && open != nil {
			childInTx = true
			childTxID = open.ID
		}
	}

	if w.cfg.CallTypes[nt] {
		callee, recv, arity, argLits := w.extractCall(n)
		if callee != "" {
			if w.cfg.SanitizeName != nil {
				callee = w.cfg.SanitizeName(callee)
			}
			// Detect imperative BeginTx / Commit or lexical closure transaction
			if w.cfg.IsTxBegin != nil && w.cfg.IsTxBegin(callee, recv) {
				w.txCounter++
				tid := fmt.Sprintf("%s#tx%d", callerID, w.txCounter)
				scope := &TxScope{
					ID:        tid,
					CallerID:  callerID,
					File:      w.facts.Path,
					BeginLine: startLine,
					Kind:      "begin_commit",
				}
				w.facts.TxScopes = append(w.facts.TxScopes, *scope)
				if w.activeTx == nil {
					w.activeTx = map[string]*TxScope{}
				}
				w.activeTx[callerID] = scope
				childInTx = true
				childTxID = tid
			} else if w.cfg.IsTxCommit != nil && w.cfg.IsTxCommit(callee, recv) {
				if w.activeTx != nil {
					if open := w.activeTx[callerID]; open != nil {
						for i := len(w.facts.TxScopes) - 1; i >= 0; i-- {
							if w.facts.TxScopes[i].ID == open.ID {
								w.facts.TxScopes[i].CommitLine = startLine
								break
							}
						}
						delete(w.activeTx, callerID)
					}
				}
			} else if w.cfg.IsTxClosure != nil && w.cfg.IsTxClosure(callee, recv) {
				w.txCounter++
				childTxID = fmt.Sprintf("%s#tx%d", callerID, w.txCounter)
				childInTx = true
				w.facts.TxScopes = append(w.facts.TxScopes, TxScope{
					ID:         childTxID,
					CallerID:   callerID,
					File:       w.facts.Path,
					BeginLine:  startLine,
					CommitLine: endLine,
					Kind:       "closure",
				})
			}

			w.callOrder[callerID]++
			cf := CallFact{
				CallerID: callerID,
				File:     w.facts.Path,
				Line:     startLine,
				Callee:   callee,
				Receiver: recv,
				Arity:    arity,
				OrderIdx: w.callOrder[callerID],
				InTx:     childInTx,
				TxID:     childTxID,
				ArgLits:  argLits,
			}
			if w.cfg.ClassifyEffect != nil {
				w.cfg.ClassifyEffect(&cf, w.facts)
			}
			classifyCommonCallEffect(&cf, w.facts)
			w.facts.Calls = append(w.facts.Calls, cf)
		}
	}

	// 8. Per-language extra hook (routes, decorators, Zod enums, arrow functions, etc.)
	if w.cfg.ExtraNodeHook != nil {
		w.cfg.ExtraNodeHook(n, w.lang, w.src, owner, callerID, childInTx, childTxID, w.facts)
	}

	for _, ch := range n.Children() {
		w.walk(ch, owner, callerID, childInTx, childTxID, depth+1)
	}
}

func (w *cstWalkState) extractName(n *gotreesitter.Node) string {
	field := w.cfg.NameField
	if field == "" {
		field = "name"
	}
	if c := n.ChildByFieldName(field, w.lang); c != nil {
		return strings.TrimSpace(c.Text(w.src))
	}
	for _, wantType := range w.cfg.NameFallbackTypes {
		for _, ch := range n.Children() {
			if ch.Type(w.lang) == wantType {
				return strings.TrimSpace(ch.Text(w.src))
			}
		}
	}
	return ""
}

func (w *cstWalkState) isExported(name string, n *gotreesitter.Node) bool {
	if w.cfg.IsExportedFn != nil {
		return w.cfg.IsExportedFn(name, n, w.lang, w.src)
	}
	if name == "" {
		return false
	}
	return !strings.HasPrefix(name, "_")
}

func (w *cstWalkState) extractCall(n *gotreesitter.Node) (callee, receiver string, arity int, argLits []string) {
	arity = -1
	fnField := w.cfg.CallFunctionField
	if fnField == "" {
		fnField = "function"
	}
	fnNode := n.ChildByFieldName(fnField, w.lang)
	if fnNode == nil && n.NamedChildCount() > 0 {
		fnNode = n.NamedChild(0)
	}
	if fnNode != nil {
		ft := fnNode.Type(w.lang)
		if w.cfg.CallAccessorTypes[ft] {
			if prop := fnNode.ChildByFieldName(w.cfg.CallAccessorField, w.lang); prop != nil {
				callee = strings.TrimSpace(prop.Text(w.src))
			}
			if w.cfg.CallObjectField != "" {
				if obj := fnNode.ChildByFieldName(w.cfg.CallObjectField, w.lang); obj != nil {
					receiver = strings.TrimSpace(obj.Text(w.src))
				}
			}
			// Fallback when grammar doesn't expose field names on accessor node
			if callee == "" && fnNode.NamedChildCount() >= 2 {
				receiver = strings.TrimSpace(fnNode.NamedChild(0).Text(w.src))
				callee = strings.TrimSpace(fnNode.NamedChild(fnNode.NamedChildCount() - 1).Text(w.src))
			}
		} else {
			txt := strings.TrimSpace(fnNode.Text(w.src))
			if idx := strings.LastIndexAny(txt, ".:"); idx >= 0 && idx+1 < len(txt) {
				receiver = strings.TrimRight(txt[:idx], ".:")
				callee = txt[idx+1:]
			} else {
				callee = txt
			}
		}
	}
	if receiver == "" && w.cfg.CallObjectField != "" {
		if obj := n.ChildByFieldName(w.cfg.CallObjectField, w.lang); obj != nil {
			receiver = strings.TrimSpace(obj.Text(w.src))
		}
	}

	argsField := w.cfg.CallArgsField
	if argsField == "" {
		argsField = "arguments"
	}
	argsNode := n.ChildByFieldName(argsField, w.lang)
	if argsNode == nil {
		for _, ch := range n.Children() {
			ct := ch.Type(w.lang)
			if ct == "arguments" || ct == "argument_list" || ct == "call_arguments" || ct == "value_arguments" {
				argsNode = ch
				break
			}
		}
	}
	if argsNode != nil {
		arity = argsNode.NamedChildCount()
		for i := 0; i < argsNode.NamedChildCount() && len(argLits) < 4; i++ {
			arg := argsNode.NamedChild(i)
			if lit, ok := unquoteStringNode(arg, w.lang, w.src); ok {
				argLits = append(argLits, lit)
			}
		}
	}
	// Clean receiver if multiline
	if idx := strings.IndexByte(receiver, '\n'); idx >= 0 {
		receiver = strings.TrimSpace(receiver[:idx])
	}
	if len(receiver) > 64 {
		receiver = receiver[:64]
	}
	if len(callee) > 64 || strings.ContainsAny(callee, " \t\n(){}") {
		return "", "", -1, nil
	}
	return callee, receiver, arity, argLits
}

func (w *cstWalkState) collectEnumMembers(enumNode *gotreesitter.Node) []string {
	var out []string
	var rec func(n *gotreesitter.Node, d int)
	rec = func(n *gotreesitter.Node, d int) {
		if n == nil || d > 8 {
			return
		}
		nt := n.Type(w.lang)
		if w.cfg.EnumMemberTypes[nt] {
			// Check for string value first (e.g. Paid = "paid"), otherwise identifier name
			if lit, ok := findFirstStringLit(n, w.lang, w.src, 3); ok {
				out = appendUniqueStrings(out, lit)
			} else if name := w.extractName(n); name != "" {
				out = appendUniqueStrings(out, name)
			} else if n.NamedChildCount() > 0 {
				t := strings.TrimSpace(n.NamedChild(0).Text(w.src))
				if isCleanIdentOrLit(t) {
					out = appendUniqueStrings(out, t)
				}
			}
			return
		}
		for _, ch := range n.Children() {
			rec(ch, d+1)
		}
	}
	rec(enumNode, 0)
	return out
}

func (w *cstWalkState) harvestSwitchLiterals(sw *gotreesitter.Node, callerID string) {
	fieldHint := ""
	if w.cfg.SwitchValueField != "" {
		if val := sw.ChildByFieldName(w.cfg.SwitchValueField, w.lang); val != nil {
			fieldHint = extractFieldHintFromExpr(val.Text(w.src))
		}
	}
	if fieldHint == "" && sw.NamedChildCount() > 0 {
		fieldHint = extractFieldHintFromExpr(sw.NamedChild(0).Text(w.src))
	}
	if fieldHint == "" {
		return
	}

	var vals []string
	var rec func(n *gotreesitter.Node, d int)
	rec = func(n *gotreesitter.Node, d int) {
		if n == nil || d > 6 {
			return
		}
		nt := n.Type(w.lang)
		if w.cfg.CaseTypes[nt] {
			// Inspect direct value field or leading non-body children of case/arm
			if w.cfg.CaseValueField != "" {
				if cv := n.ChildByFieldName(w.cfg.CaseValueField, w.lang); cv != nil {
					vals = appendUniqueStrings(vals, collectStringLits(cv, w.lang, w.src, 4)...)
					return
				}
			}
			for _, ch := range n.Children() {
				ct := ch.Type(w.lang)
				if ct == "statement_block" || ct == "block" || ct == "body" {
					break
				}
				vals = appendUniqueStrings(vals, collectStringLits(ch, w.lang, w.src, 3)...)
			}
			return
		}
		for _, ch := range n.Children() {
			rec(ch, d+1)
		}
	}
	rec(sw, 0)
	if len(vals) > 0 {
		w.facts.BranchLiterals = append(w.facts.BranchLiterals, BranchLiteral{
			CallerID:   callerID,
			File:       w.facts.Path,
			Line:       int(sw.StartPoint().Row) + 1,
			FieldHint:  fieldHint,
			Values:     vals,
			ValueKind:  "string",
			SourceKind: "switch",
		})
	}
}

func (w *cstWalkState) harvestEqualityLiteral(bin *gotreesitter.Node, callerID string) {
	txt := bin.Text(w.src)
	if !strings.Contains(txt, "==") && !strings.Contains(txt, "!=") {
		return
	}
	if bin.NamedChildCount() < 2 {
		return
	}
	left := bin.NamedChild(0)
	right := bin.NamedChild(bin.NamedChildCount() - 1)
	if lit, ok := unquoteStringNode(right, w.lang, w.src); ok {
		if fh := extractFieldHintFromExpr(left.Text(w.src)); fh != "" {
			w.facts.BranchLiterals = append(w.facts.BranchLiterals, BranchLiteral{
				CallerID:   callerID,
				File:       w.facts.Path,
				Line:       int(bin.StartPoint().Row) + 1,
				FieldHint:  fh,
				Values:     []string{lit},
				ValueKind:  "string",
				SourceKind: "eq_guard",
			})
		}
	} else if lit, ok := unquoteStringNode(left, w.lang, w.src); ok {
		if fh := extractFieldHintFromExpr(right.Text(w.src)); fh != "" {
			w.facts.BranchLiterals = append(w.facts.BranchLiterals, BranchLiteral{
				CallerID:   callerID,
				File:       w.facts.Path,
				Line:       int(bin.StartPoint().Row) + 1,
				FieldHint:  fh,
				Values:     []string{lit},
				ValueKind:  "string",
				SourceKind: "eq_guard",
			})
		}
	}
}

// --- Shared CST & text helpers ---

func unquoteStringNode(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	if n == nil {
		return "", false
	}
	raw := strings.TrimSpace(n.Text(src))
	if len(raw) < 2 {
		return "", false
	}
	// Handle JS/TS/Python/Rust/SQL/Java/Ruby string literals
	first, last := raw[0], raw[len(raw)-1]
	if (first == '"' && last == '"') || (first == '\'' && last == '\'') || (first == '`' && last == '`') {
		inner := raw[1 : len(raw)-1]
		if len(inner) == 0 || len(inner) > 64 || strings.ContainsAny(inner, "\n\r\t${}") {
			return "", false
		}
		return inner, true
	}
	return "", false
}

func findFirstStringLit(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, maxDepth int) (string, bool) {
	lits := collectStringLits(n, lang, src, maxDepth)
	if len(lits) > 0 {
		return lits[0], true
	}
	return "", false
}

func collectStringLits(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, maxDepth int) []string {
	if n == nil || maxDepth < 0 {
		return nil
	}
	if lit, ok := unquoteStringNode(n, lang, src); ok {
		return []string{lit}
	}
	var out []string
	for _, ch := range n.Children() {
		out = appendUniqueStrings(out, collectStringLits(ch, lang, src, maxDepth-1)...)
	}
	return out
}

func collectTypeIdents(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []string {
	var out []string
	var rec func(*gotreesitter.Node, int)
	rec = func(cur *gotreesitter.Node, d int) {
		if cur == nil || d > 5 {
			return
		}
		t := cur.Type(lang)
		if t == "type_identifier" || t == "identifier" || t == "constant" || t == "simple_identifier" || t == "qualified_name" {
			txt := strings.TrimSpace(cur.Text(src))
			if txt != "" && txt != "implements" && txt != "extends" {
				out = appendUniqueStrings(out, txt)
			}
			return
		}
		for _, ch := range cur.Children() {
			rec(ch, d+1)
		}
	}
	rec(n, 0)
	return out
}

func collectHeritageIdents(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []string {
	var out []string
	for _, ch := range n.Children() {
		ct := ch.Type(lang)
		if strings.Contains(ct, "heritage") || strings.Contains(ct, "implements") ||
			strings.Contains(ct, "super") || ct == "base_list" || ct == "delegation_specifiers" ||
			ct == "base_class_clause" || ct == "class_interface_clause" {
			out = appendUniqueStrings(out, collectTypeIdents(ch, lang, src)...)
		}
	}
	return out
}

func countParamArity(fn *gotreesitter.Node, lang *gotreesitter.Language) int {
	for _, field := range []string{"parameters", "formal_parameters", "params"} {
		if p := fn.ChildByFieldName(field, lang); p != nil {
			return p.NamedChildCount()
		}
	}
	for _, ch := range fn.Children() {
		ct := ch.Type(lang)
		if ct == "parameters" || ct == "formal_parameters" || ct == "parameter_list" || ct == "method_parameters" || ct == "function_value_parameters" {
			return ch.NamedChildCount()
		}
	}
	return -1
}

func hasTransactionalAnnotation(fn *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	if fn == nil {
		return false
	}
	// Check modifiers/decorators inside fn or immediately preceding sibling
	head := fn.Text(src)
	if len(head) > 160 {
		head = head[:160]
	}
	if strings.Contains(head, "@Transactional") || strings.Contains(head, "@atomic") || strings.Contains(head, "@transaction.atomic") {
		return true
	}
	if prev := fn.PrevSibling(); prev != nil {
		pt := prev.Text(src)
		if strings.Contains(pt, "@Transactional") || strings.Contains(pt, "@transaction.atomic") {
			return true
		}
	}
	return false
}

func extractFieldHintFromExpr(expr string) string {
	expr = strings.TrimSpace(expr)
	expr = strings.Trim(expr, "()")
	if expr == "" || len(expr) > 80 {
		return ""
	}
	// Strip index/call suffixes e.g. ev["op"] or req.body.op
	if i := strings.LastIndexAny(expr, ".["); i >= 0 {
		tail := strings.Trim(expr[i+1:], "\"'`] ")
		if isCleanIdentOrLit(tail) {
			return normalizeFieldHint(tail)
		}
	}
	if isCleanIdentOrLit(expr) {
		return normalizeFieldHint(expr)
	}
	return ""
}

func normalizeFieldHint(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Convert CamelCase -> snake_case for matching JSON field keys cleanly,
	// while also keeping simple lowercase words intact (e.g. Op -> op, OrderStatus -> order_status).
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || ((prev >= 'A' && prev <= 'Z') && nextLower) {
					b.WriteByte('_')
				}
			}
			b.WriteRune(r + ('a' - 'A'))
		} else {
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "_")
}

func isCleanIdentOrLit(s string) bool {
	if len(s) == 0 || len(s) > 48 {
		return false
	}
	for i, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && ((r >= '0' && r <= '9') || r == '-'))
		if !ok {
			return false
		}
	}
	return true
}

func callerFuncName(callerID string) string {
	if idx := strings.LastIndex(callerID, "::"); idx >= 0 {
		return callerID[idx+2:]
	}
	return callerID
}

func appendUniqueStrings(dst []string, items ...string) []string {
	for _, it := range items {
		if it == "" {
			continue
		}
		found := false
		for _, cur := range dst {
			if cur == it {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, it)
		}
	}
	return dst
}

// classifyCommonCallEffect applies language-agnostic heuristics for common DB,
// Redis, Kafka, queue, HTTP, and wall-clock calls across all languages.
func classifyCommonCallEffect(cf *CallFact, f *FileFacts) {
	if cf.Effect != "" {
		return
	}
	cl := strings.ToLower(cf.Callee)
	rl := strings.ToLower(cf.Receiver)

	// Redis
	if strings.Contains(rl, "redis") || strings.Contains(rl, "rdb") || strings.Contains(rl, "cache") {
		switch cl {
		case "get", "set", "setnx", "hget", "hset", "hgetall", "del", "incr", "incrby", "decr", "sadd", "zadd", "expire", "pipeline", "multi", "eval":
			cf.Effect = EffectRedis
			cf.Gateway = "redis"
			return
		}
	}
	// Kafka
	if strings.Contains(rl, "kafka") || strings.Contains(rl, "producer") || strings.Contains(rl, "kgo") {
		switch cl {
		case "produce", "producesync", "send", "sendmessage", "send_and_wait", "writemessages", "publish":
			cf.Effect = EffectKafkaProduce
			cf.Gateway = "kafka"
			return
		}
	}
	if strings.Contains(rl, "kafka") || strings.Contains(rl, "consumer") || strings.Contains(rl, "kgo") {
		switch cl {
		case "commit", "commitoffsets", "commitrecords", "commitmessages", "markcommitrecords", "markoffset":
			cf.Effect = EffectKafkaCommit
			cf.Gateway = "kafka"
			return
		case "seek", "setoffsets", "setoffset", "resetoffset", "pausefetchpartitions", "pause":
			cf.Effect = EffectKafkaRewind
			cf.Gateway = "kafka"
			return
		case "pollfetches", "poll", "subscribe", "fetchmessage", "consume":
			cf.Effect = EffectKafkaConsume
			cf.Gateway = "kafka"
			return
		}
	}
	// SQL / ORM writes & reads
	if strings.Contains(rl, "db") || strings.Contains(rl, "tx") || strings.Contains(rl, "pool") ||
		strings.Contains(rl, "conn") || strings.Contains(rl, "session") || strings.Contains(rl, "prisma") ||
		strings.Contains(rl, "repo") || strings.Contains(rl, "store") || strings.Contains(rl, "entitymanager") ||
		strings.Contains(rl, "sql") || strings.Contains(rl, "pg") || strings.Contains(rl, "ecto") {
		switch cl {
		case "exec", "execcontext", "execute", "insert", "insertmany", "create", "createmany", "save", "saveandflush", "update", "updatemany", "upsert", "delete", "deletemany", "persist", "destroy":
			cf.Effect = EffectDBWrite
			cf.Gateway = "postgres"
			return
		case "query", "queryrow", "querycontext", "find", "findone", "findmany", "findfirst", "findunique", "findbyid", "select", "fetchone", "fetchall", "first", "take", "count", "get", "getcontext", "where":
			cf.Effect = EffectDBRead
			cf.Gateway = "postgres"
			return
		}
	}
	// Check SQL DML inside string literal args (e.g. client.query("INSERT INTO ..."))
	for _, arg := range cf.ArgLits {
		up := strings.ToUpper(arg)
		if strings.Contains(up, "INSERT INTO") || strings.Contains(up, "UPDATE ") && strings.Contains(up, " SET ") || strings.Contains(up, "DELETE FROM") {
			cf.Effect = EffectDBWrite
			cf.Gateway = "postgres"
			return
		}
		if strings.Contains(up, "SELECT ") && strings.Contains(up, " FROM ") {
			cf.Effect = EffectDBRead
			cf.Gateway = "postgres"
			return
		}
	}
	// Outbound HTTP (mutating or generic client)
	if cl == "fetch" || ((strings.Contains(rl, "http") || strings.Contains(rl, "axios") || strings.Contains(rl, "client") || strings.Contains(rl, "reqwest") || strings.Contains(rl, "stripe") || strings.Contains(rl, "webhook")) &&
		(cl == "post" || cl == "put" || cl == "patch" || cl == "delete" || cl == "do" || cl == "request" || cl == "postjson")) {
		cf.Effect = EffectHTTPOutbound
		cf.Gateway = "http"
		return
	}
	// Job queues
	if strings.Contains(rl, "queue") || strings.Contains(rl, "celery") || strings.Contains(rl, "sidekiq") || strings.Contains(rl, "oban") || strings.Contains(rl, "river") || strings.Contains(rl, "bull") {
		switch cl {
		case "add", "enqueue", "delay", "apply_async", "perform_async", "perform_later", "insert", "inserttx":
			cf.Effect = EffectQueueEnqueue
			cf.Gateway = "queue"
			return
		}
	}
}

var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".next":        true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"testdata":     true,
	"coverage":     true,
	"graphify-out": true,
	"docs":         true,
}

// BuildFS walks fsys once, parses all supported source files within safety bounds,
// resolves cross-file & interface edges, propagates multi-hop effects, and builds
// vocabulary + fault targets.
func BuildFS(fsys fs.FS, opts BuildOptions) (*Graph, error) {
	start := time.Now()
	if fsys == nil {
		return nil, fmt.Errorf("astfe: nil fs.FS")
	}

	g := &Graph{
		DeclsByID:      map[string]*Decl{},
		HandlerEffects: map[string]*HandlerEffects{},
		Stats:          GraphStats{ByLanguage: map[string]int{}},
	}

	var paths []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != "." && (skipDirs[name] || strings.HasPrefix(name, ".")) {
				return fs.SkipDir
			}
			return nil
		}
		if !opts.IncludeTests && isTestPath(p) {
			return nil
		}
		ext := strings.ToLower(path.Ext(p))
		if _, ok := extExtractors[ext]; !ok {
			if _, ok := extConfigs[ext]; !ok {
				return nil
			}
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	maxFiles := opts.maxFiles()
	if len(paths) > maxFiles {
		paths = paths[:maxFiles]
	}

	for _, rel := range paths {
		src, readErr := fs.ReadFile(fsys, rel)
		if readErr != nil {
			continue
		}
		ff, exErr := ExtractFile(rel, src, opts)
		if exErr != nil || ff == nil {
			continue
		}
		g.Files = append(g.Files, ff)
		if ff.SkippedReason != "" {
			g.Stats.FilesSkipped++
			continue
		}
		g.Stats.FilesScanned++
		if ff.Language != "" {
			g.Stats.ByLanguage[ff.Language]++
		}
		for i := range ff.Decls {
			d := &ff.Decls[i]
			g.DeclsByID[d.ID] = d
			g.Stats.DeclsCount++
		}
		g.Entrypoints = append(g.Entrypoints, ff.Entrypoints...)
		g.Sinks = append(g.Sinks, ff.Sinks...)
	}

	// Pass 2: cross-file symbol/import resolution + suffix-gated interface dispatch
	// (populated in Wave 2 resolve.go/dispatch.go; safe baseline in Wave 1).
	resolveGraph(g)
	g.Vocab = extractVocabFromGraph(g)
	g.FaultTargets = extractFaultTargetsFromGraph(g)

	g.Stats.VocabFieldCount = len(g.Vocab.Fields)
	g.Stats.FaultTargetCnt = len(g.FaultTargets)
	g.Stats.DurationMS = float64(time.Since(start).Microseconds()) / 1000.0
	return g, nil
}

func isTestPath(p string) bool {
	base := strings.ToLower(path.Base(p))
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".test.tsx") || strings.HasSuffix(base, ".spec.tsx") ||
		strings.HasSuffix(base, ".test.js") || strings.HasSuffix(base, ".spec.js") ||
		strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, "_spec.rb") ||
		strings.HasSuffix(base, "_test.exs") ||
		strings.HasSuffix(base, "test.java") || strings.HasSuffix(base, "tests.cs") {
		return true
	}
	return false
}
