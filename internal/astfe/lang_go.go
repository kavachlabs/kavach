package astfe

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"reflect"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

func init() {
	RegisterFileExtractor(extractGoFile, ".go")
}

// extractGoFile uses Go's stdlib go/ast to emit normalized FileFacts including
// structs, JSON field tags, interfaces & embeds, switch/if branch literals,
// BeginTx/Commit scopes, DB/Redis/Kafka/HTTP/Queue calls, routes, and branch blocks.
func extractGoFile(rel string, src []byte, _ BuildOptions) (*FileFacts, error) {
	if scanutil.IsGeneratedGoBytes(src) {
		return &FileFacts{Path: rel, Language: "go", SkippedReason: "generated"}, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		return &FileFacts{Path: rel, Language: "go", SkippedReason: "parse_error"}, nil
	}

	facts := &FileFacts{
		Path:     rel,
		Language: "go",
		Package:  path.Dir(rel),
	}

	// 1. Imports
	importAlias := map[string]string{}
	fileHasKafkaImport := false
	for _, imp := range f.Imports {
		raw, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if scanutil.IsGoKafkaImportPath(raw) {
			fileHasKafkaImport = true
		}
		local := path.Base(raw)
		if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" && imp.Name.Name != "." {
			local = imp.Name.Name
		}
		importAlias[local] = raw
		facts.Imports = append(facts.Imports, ImportFact{
			File:      rel,
			Line:      fset.Position(imp.Pos()).Line,
			RawPath:   raw,
			LocalName: local,
		})
	}

	// 2. Type declarations (structs, interfaces, JSON tags, embedded interfaces)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name == nil {
				continue
			}
			sLine := fset.Position(ts.Pos()).Line
			eLine := fset.Position(ts.End()).Line
			name := ts.Name.Name
			id := makeDeclID(rel, "", name, sLine)
			switch t := ts.Type.(type) {
			case *ast.StructType:
				d := Decl{
					ID:        id,
					Name:      name,
					BareName:  name,
					Kind:      DeclStruct,
					Language:  "go",
					File:      rel,
					Package:   facts.Package,
					StartLine: sLine,
					EndLine:   eLine,
					Arity:     -1,
					Exported:  ast.IsExported(name),
				}
				extractGoStructFields(fset, rel, name, "", t, &d, facts)
				facts.Decls = append(facts.Decls, d)
			case *ast.InterfaceType:
				d := Decl{
					ID:        id,
					Name:      name,
					BareName:  name,
					Kind:      DeclInterface,
					Language:  "go",
					File:      rel,
					Package:   facts.Package,
					StartLine: sLine,
					EndLine:   eLine,
					Arity:     -1,
					Exported:  ast.IsExported(name),
				}
				if t.Methods != nil {
					for _, m := range t.Methods.List {
						if len(m.Names) == 0 {
							// Embedded interface
							emb := strings.TrimSpace(goExprString(m.Type))
							if emb != "" {
								d.Embeds = appendUniqueStrings(d.Embeds, emb)
							}
							continue
						}
						for _, mn := range m.Names {
							mLine := fset.Position(mn.Pos()).Line
							arity := -1
							if ft, ok := m.Type.(*ast.FuncType); ok {
								arity = goFieldListCount(ft.Params)
							}
							facts.Decls = append(facts.Decls, Decl{
								ID:        makeDeclID(rel, name, mn.Name, mLine),
								Name:      name + "." + mn.Name,
								BareName:  mn.Name,
								Owner:     name,
								Kind:      DeclMethod,
								Language:  "go",
								File:      rel,
								Package:   facts.Package,
								StartLine: mLine,
								EndLine:   fset.Position(m.End()).Line,
								Arity:     arity,
								Exported:  ast.IsExported(mn.Name),
							})
						}
					}
				}
				facts.Decls = append(facts.Decls, d)
			}
		}
	}

	// 3. Functions & Methods
	txSeq := 0
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil {
			continue
		}
		sLine := fset.Position(fn.Pos()).Line
		eLine := fset.Position(fn.End()).Line
		recvType := scanutil.FuncReceiverType(fn)
		recvIdent := scanutil.FuncReceiverIdent(fn)
		bare := fn.Name.Name
		fullName := bare
		kind := DeclFunction
		if recvType != "" {
			fullName = recvType + "." + bare
			kind = DeclMethod
		}
		fnID := makeDeclID(rel, recvType, bare, sLine)
		facts.Decls = append(facts.Decls, Decl{
			ID:        fnID,
			Name:      fullName,
			BareName:  bare,
			Owner:     recvType,
			Kind:      kind,
			Language:  "go",
			File:      rel,
			Package:   facts.Package,
			StartLine: sLine,
			EndLine:   eLine,
			Arity:     goFieldListCount(fn.Type.Params),
			Exported:  fn.Name.IsExported(),
		})

		if fn.Body == nil {
			continue
		}

		// Track local var -> JSON struct field map (for inline var ev struct { Op string; Coupon string })
		localStructFields := map[string]map[string]StructField{}
		callOrder := 0
		var activeTxID string
		var activeTxIdx int = -1

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.ValueSpec:
				if st, ok := x.Type.(*ast.StructType); ok {
					var dummy Decl
					before := len(facts.StructFields)
					extractGoStructFields(fset, rel, fullName, fnID, st, &dummy, facts)
					for _, vn := range x.Names {
						if localStructFields[vn.Name] == nil {
							localStructFields[vn.Name] = map[string]StructField{}
						}
						for _, sf := range facts.StructFields[before:] {
							localStructFields[vn.Name][strings.ToLower(sf.JSONName)] = sf
						}
					}
				}

			case *ast.IfStmt:
				facts.Branches = append(facts.Branches, BranchBlock{
					CallerID:  fnID,
					FuncName:  fullName,
					File:      rel,
					Kind:      "if",
					StartLine: fset.Position(x.Pos()).Line,
					EndLine:   fset.Position(x.Body.End()).Line,
				})
				if x.Else != nil {
					facts.Branches = append(facts.Branches, BranchBlock{
						CallerID:  fnID,
						FuncName:  fullName,
						File:      rel,
						Kind:      "else",
						StartLine: fset.Position(x.Else.Pos()).Line,
						EndLine:   fset.Position(x.Else.End()).Line,
					})
				}
				harvestGoCondLiterals(fset, rel, fnID, x.Cond, facts)

			case *ast.SwitchStmt:
				tagHint := goFieldHint(x.Tag)
				if x.Body != nil {
					var switchVals []string
					for _, stmt := range x.Body.List {
						cc, ok := stmt.(*ast.CaseClause)
						if !ok {
							continue
						}
						facts.Branches = append(facts.Branches, BranchBlock{
							CallerID:  fnID,
							FuncName:  fullName,
							File:      rel,
							Kind:      "case",
							StartLine: fset.Position(cc.Pos()).Line,
							EndLine:   fset.Position(cc.End()).Line,
						})
						if tagHint != "" {
							for _, expr := range cc.List {
								if lit, ok := goStringLit(expr); ok {
									switchVals = appendUniqueStrings(switchVals, lit)
								}
							}
						}
					}
					if tagHint != "" && len(switchVals) > 0 {
						facts.BranchLiterals = append(facts.BranchLiterals, BranchLiteral{
							CallerID:   fnID,
							File:       rel,
							Line:       fset.Position(x.Pos()).Line,
							FieldHint:  tagHint,
							Values:     switchVals,
							ValueKind:  "string",
							SourceKind: "switch",
						})
					}
				}

			case *ast.GoStmt:
				if x.Call != nil {
					if cf, ok := buildGoCallFact(fset, rel, fnID, recvType, recvIdent, importAlias, fileHasKafkaImport, x.Call, callOrder+1, activeTxID, true, facts); ok {
						callOrder++
						facts.Calls = append(facts.Calls, cf)
					}
				}

			case *ast.CallExpr:
				line := fset.Position(x.Pos()).Line
				callee, _ := goCallNameAndRecv(x, recvType, recvIdent)
				if callee == "" {
					return true
				}
				// Imperative transaction begin/commit tracking
				if isGoTxBegin(callee) {
					txSeq++
					activeTxID = fmt.Sprintf("%s#tx%d", fnID, txSeq)
					facts.TxScopes = append(facts.TxScopes, TxScope{
						ID:        activeTxID,
						CallerID:  fnID,
						File:      rel,
						BeginLine: line,
						Kind:      "begin_commit",
						Driver:    "postgres",
					})
					activeTxIdx = len(facts.TxScopes) - 1
				} else if isGoTxCommit(callee) && activeTxIdx >= 0 && activeTxIdx < len(facts.TxScopes) {
					facts.TxScopes[activeTxIdx].CommitLine = line
					activeTxID = ""
					activeTxIdx = -1
				}

				callOrder++
				if cf, ok := buildGoCallFact(fset, rel, fnID, recvType, recvIdent, importAlias, fileHasKafkaImport, x, callOrder, activeTxID, false, facts); ok {
					facts.Calls = append(facts.Calls, cf)
				}
			}
			return true
		})
	}

	return facts, nil
}

func extractGoStructFields(fset *token.FileSet, rel, owner, callerID string, st *ast.StructType, d *Decl, facts *FileFacts) {
	if st == nil || st.Fields == nil {
		return
	}
	for _, fld := range st.Fields.List {
		if len(fld.Names) == 0 {
			emb := strings.TrimPrefix(strings.TrimSpace(goExprString(fld.Type)), "*")
			if emb != "" {
				d.Embeds = appendUniqueStrings(d.Embeds, emb)
			}
			continue
		}
		ftype := goFieldJSONType(fld.Type)
		tagJSON := ""
		opt := false
		if fld.Tag != nil {
			if rawTag, err := strconv.Unquote(fld.Tag.Value); err == nil {
				if jv := reflect.StructTag(rawTag).Get("json"); jv != "" {
					parts := strings.Split(jv, ",")
					if parts[0] == "-" {
						continue
					}
					tagJSON = parts[0]
					for _, p := range parts[1:] {
						if p == "omitempty" {
							opt = true
						}
					}
				}
			}
		}
		for _, nm := range fld.Names {
			jname := tagJSON
			if jname == "" {
				jname = normalizeFieldHint(nm.Name)
			}
			if jname == "" {
				continue
			}
			facts.StructFields = append(facts.StructFields, StructField{
				Owner:     owner,
				CallerID:  callerID,
				File:      rel,
				Line:      fset.Position(nm.Pos()).Line,
				JSONName:  jname,
				FieldType: ftype,
				Optional:  opt || strings.HasPrefix(goExprString(fld.Type), "*"),
			})
		}
	}
}

func goFieldJSONType(expr ast.Expr) string {
	s := strings.TrimPrefix(strings.TrimSpace(goExprString(expr)), "*")
	switch {
	case s == "string":
		return "string"
	case s == "bool":
		return "bool"
	case strings.HasPrefix(s, "int") || strings.HasPrefix(s, "uint") || strings.HasPrefix(s, "float"):
		return "number"
	case strings.HasPrefix(s, "[]"):
		return "array"
	case strings.HasPrefix(s, "map["):
		return "object"
	default:
		return "string"
	}
}

func harvestGoCondLiterals(fset *token.FileSet, rel, fnID string, cond ast.Expr, facts *FileFacts) {
	if cond == nil {
		return
	}
	recordPresence := func(expr ast.Expr, pos token.Pos) {
		if fh := goFieldHint(expr); fh != "" {
			facts.StructFields = append(facts.StructFields, StructField{
				CallerID:  fnID,
				File:      rel,
				Line:      fset.Position(pos).Line,
				JSONName:  fh,
				FieldType: "string",
				Optional:  true,
			})
		}
	}
	ast.Inspect(cond, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok || (be.Op != token.EQL && be.Op != token.NEQ) {
			return true
		}
		if isGoEmptyStringOrNil(be.Y) {
			recordPresence(be.X, be.Pos())
			return true
		}
		if isGoEmptyStringOrNil(be.X) {
			recordPresence(be.Y, be.Pos())
			return true
		}
		if lit, ok := goStringLit(be.Y); ok {
			if fh := goFieldHint(be.X); fh != "" {
				facts.BranchLiterals = append(facts.BranchLiterals, BranchLiteral{
					CallerID:   fnID,
					File:       rel,
					Line:       fset.Position(be.Pos()).Line,
					FieldHint:  fh,
					Values:     []string{lit},
					ValueKind:  "string",
					SourceKind: "eq_guard",
				})
			}
		} else if lit, ok := goStringLit(be.X); ok {
			if fh := goFieldHint(be.Y); fh != "" {
				facts.BranchLiterals = append(facts.BranchLiterals, BranchLiteral{
					CallerID:   fnID,
					File:       rel,
					Line:       fset.Position(be.Pos()).Line,
					FieldHint:  fh,
					Values:     []string{lit},
					ValueKind:  "string",
					SourceKind: "eq_guard",
				})
			}
		}
		return true
	})
}

func isGoEmptyStringOrNil(expr ast.Expr) bool {
	if id, ok := expr.(*ast.Ident); ok && id.Name == "nil" {
		return true
	}
	if bl, ok := expr.(*ast.BasicLit); ok && bl.Kind == token.STRING && (bl.Value == `""` || bl.Value == "``") {
		return true
	}
	return false
}

func buildGoCallFact(
	fset *token.FileSet,
	rel, fnID, recvType, recvIdent string,
	importAlias map[string]string,
	fileHasKafkaImport bool,
	call *ast.CallExpr,
	orderIdx int,
	activeTxID string,
	asyncSpawn bool,
	facts *FileFacts,
) (CallFact, bool) {
	callee, recv := goCallNameAndRecv(call, recvType, recvIdent)
	if callee == "" {
		return CallFact{}, false
	}
	line := fset.Position(call.Pos()).Line
	var argLits []string
	for _, a := range call.Args {
		if lit, ok := goStringLit(a); ok && len(argLits) < 4 {
			argLits = append(argLits, lit)
		}
	}

	cf := CallFact{
		CallerID:   fnID,
		File:       rel,
		Line:       line,
		Callee:     callee,
		Receiver:   recv,
		Arity:      len(call.Args),
		OrderIdx:   orderIdx,
		InTx:       activeTxID != "",
		TxID:       activeTxID,
		AsyncSpawn: asyncSpawn,
		ArgLits:    argLits,
	}

	// HTTP route registrations
	if httpMethod, ok := goRouteMethods[callee]; ok && len(call.Args) >= 2 {
		if pattern, ok := goStringLit(call.Args[0]); ok && strings.HasPrefix(pattern, "/") {
			facts.Entrypoints = append(facts.Entrypoints, EntrypointFact{
				Kind:        "http",
				Method:      httpMethod,
				Path:        pattern,
				HandlerName: scanutil.HandlerArgName(call.Args, ""),
				HandlerID:   fnID,
				File:        rel,
				Line:        line,
			})
		}
	}

	// Go-specific effect classification (DB, Redis, Kafka, HTTP, Queue, Wall Clock)
	pkgPath := importAlias[recv]
	recvLower := strings.ToLower(recv)
	switch callee {
	case "Query", "QueryRow", "QueryContext", "QueryRowContext", "Find", "First", "Take", "Count", "Raw", "Select", "GetContext":
		cf.Effect = EffectDBRead
		cf.Gateway = "postgres"
	case "Exec", "ExecContext", "Create", "Save", "Update", "Updates", "Delete", "NamedExec", "NamedExecContext":
		cf.Effect = EffectDBWrite
		cf.Gateway = "postgres"
		facts.Sinks = append(facts.Sinks, SinkFact{Sink: "pg:exec", Title: "pg:exec", Plain: "SQL write statements", CallerID: fnID, File: rel, Line: line})
	case "Produce", "ProduceSync", "WriteMessages", "SendMessage":
		if fileHasKafkaImport || scanutil.ContainsAny(recvLower, "kafka", "kgo", "sarama") {
			cf.Effect = EffectKafkaProduce
			cf.Gateway = "kafka"
			facts.Sinks = append(facts.Sinks, SinkFact{Sink: "kafka:produce", Title: "kafka:produce", Plain: "Kafka producer output", CallerID: fnID, File: rel, Line: line})
		}
	case "PollFetches", "FetchMessage", "ConsumeClaim":
		if fileHasKafkaImport || scanutil.ContainsAny(recvLower, "kafka", "kgo", "sarama") {
			cf.Effect = EffectKafkaConsume
			cf.Gateway = "kafka"
		}
	case "CommitRecords", "CommitOffsets", "CommitUncommittedOffsets", "MarkCommitRecords", "CommitMessages":
		if fileHasKafkaImport || scanutil.ContainsAny(recvLower, "kafka", "kgo", "sarama") {
			cf.Effect = EffectKafkaCommit
			cf.Gateway = "kafka"
		}
	case "SetOffsets", "SetOffset", "Seek", "PauseFetchPartitions":
		if fileHasKafkaImport || scanutil.ContainsAny(recvLower, "kafka", "kgo", "sarama") {
			cf.Effect = EffectKafkaRewind
			cf.Gateway = "kafka"
		}
	case "InsertTx", "InsertManyTx", "Enqueue", "ExecuteWorkflow":
		cf.Effect = EffectQueueEnqueue
		cf.Gateway = "queue"
		facts.Sinks = append(facts.Sinks, SinkFact{Sink: "queue:enqueue", Title: "queue:enqueue", Plain: "Queue enqueue output", CallerID: fnID, File: rel, Line: line})
	case "Now":
		if pkgPath == "time" || recv == "time" {
			cf.Effect = EffectClockWall
			cf.Gateway = "clock"
		}
	}

	if cf.Effect == "" && (strings.Contains(recvLower, "redis") || strings.Contains(recvLower, "rdb") || strings.Contains(recvLower, "cache")) {
		switch callee {
		case "Get", "Set", "SetNX", "HGet", "HSet", "Del", "Incr", "IncrBy", "ZAdd", "SAdd", "Expire", "Pipeline", "TxPipeline", "Eval":
			cf.Effect = EffectRedis
			cf.Gateway = "redis"
		}
	}
	if cf.Effect == "" && (pkgPath == "net/http" || strings.Contains(recvLower, "http") || strings.Contains(recvLower, "stripe") || strings.Contains(recvLower, "client")) {
		switch callee {
		case "Do", "Post", "PostForm", "Put", "Patch", "Delete":
			cf.Effect = EffectHTTPOutbound
			cf.Gateway = "http"
		}
	}
	if cf.Effect == "" {
		classifyCommonCallEffect(&cf, facts)
	}
	return cf, true
}

var goRouteMethods = map[string]string{
	"HandleFunc": "ANY", "Handle": "ANY",
	"GET": "GET", "Get": "GET",
	"POST": "POST", "Post": "POST",
	"PUT": "PUT", "Put": "PUT",
	"DELETE": "DELETE", "Delete": "DELETE",
	"PATCH": "PATCH", "Patch": "PATCH",
}

func isGoTxBegin(callee string) bool {
	return callee == "Begin" || callee == "BeginTx" || callee == "BeginTxx" || callee == "Transaction"
}

func isGoTxCommit(callee string) bool {
	return callee == "Commit"
}

func goCallNameAndRecv(call *ast.CallExpr, recvType, recvIdent string) (callee, recv string) {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name, ""
	case *ast.SelectorExpr:
		callee = fn.Sel.Name
		if id, ok := fn.X.(*ast.Ident); ok {
			if recvIdent != "" && id.Name == recvIdent && recvType != "" {
				return callee, recvType
			}
			return callee, id.Name
		}
		return callee, goExprString(fn.X)
	}
	return "", ""
}

func goFieldHint(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.SelectorExpr:
		return normalizeFieldHint(x.Sel.Name)
	case *ast.Ident:
		return normalizeFieldHint(x.Name)
	case *ast.IndexExpr:
		if lit, ok := goStringLit(x.Index); ok {
			return normalizeFieldHint(lit)
		}
	}
	return ""
}

func goStringLit(expr ast.Expr) (string, bool) {
	bl, ok := expr.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	if err != nil || len(s) == 0 || len(s) > 64 {
		return "", false
	}
	return s, true
}

func goExprString(expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return goExprString(x.X) + "." + x.Sel.Name
	case *ast.StarExpr:
		return "*" + goExprString(x.X)
	case *ast.ArrayType:
		return "[]" + goExprString(x.Elt)
	case *ast.MapType:
		return "map[" + goExprString(x.Key) + "]" + goExprString(x.Value)
	}
	return ""
}

func goFieldListCount(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		if len(f.Names) == 0 {
			n++
		} else {
			n += len(f.Names)
		}
	}
	return n
}
