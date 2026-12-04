package onboard

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type parsedGoFile struct {
	fset    *token.FileSet
	file    *ast.File
	relPath string
}

type pkgTypeIndex struct {
	namedMapTypes     map[string]bool
	structMapFields   map[string]map[string]bool
	structFieldTypes  map[string]map[string]string
	funcMapReturns    map[string]bool
	funcStructReturns map[string]string
	pkgMapVars        map[string]bool
	pkgVarTypes       map[string]string
}

type funcScopeTypes struct {
	pkg      *pkgTypeIndex
	imports  map[string]string
	mapVars  map[string]bool
	varTypes map[string]string
	funcLits map[string]*ast.FuncLit
}

func lintGoRepoConcurrency(files []parsedGoFile, rep *DoctorReport) {
	if len(files) == 0 {
		return
	}
	byPkg := make(map[string][]parsedGoFile)
	var dirs []string
	for _, f := range files {
		dir := filepath.Dir(f.relPath)
		if _, exists := byPkg[dir]; !exists {
			dirs = append(dirs, dir)
		}
		byPkg[dir] = append(byPkg[dir], f)
	}
	sort.Strings(dirs)

	seen := make(map[string]bool)
	for _, dir := range dirs {
		pkgFiles := byPkg[dir]
		idx := buildPkgTypeIndex(pkgFiles)
		for _, pf := range pkgFiles {
			lintGoFileConcurrency(pf, idx, rep, seen)
		}
	}
}

func buildPkgTypeIndex(files []parsedGoFile) *pkgTypeIndex {
	idx := &pkgTypeIndex{
		namedMapTypes:     make(map[string]bool),
		structMapFields:   make(map[string]map[string]bool),
		structFieldTypes:  make(map[string]map[string]string),
		funcMapReturns:    make(map[string]bool),
		funcStructReturns: make(map[string]string),
		pkgMapVars:        make(map[string]bool),
		pkgVarTypes:       make(map[string]string),
	}

	// Pass 1: collect named map types and struct definitions.
	type aliasEdge struct{ name, target string }
	var aliases []aliasEdge
	var structEmbeds []struct {
		parent string
		embed  string
	}

	for _, pf := range files {
		for _, decl := range pf.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				switch t := ts.Type.(type) {
				case *ast.MapType:
					idx.namedMapTypes[ts.Name.Name] = true
				case *ast.Ident:
					aliases = append(aliases, aliasEdge{ts.Name.Name, t.Name})
				case *ast.StructType:
					if t.Fields == nil {
						continue
					}
					mf := make(map[string]bool)
					ft := make(map[string]string)
					for _, field := range t.Fields.List {
						if len(field.Names) == 0 {
							if emb := baseTypeName(field.Type); emb != "" {
								structEmbeds = append(structEmbeds, struct {
									parent string
									embed  string
								}{parent: ts.Name.Name, embed: emb})
							}
							continue
						}
						isMap := isMapASTType(field.Type, idx.namedMapTypes)
						stName := baseTypeName(field.Type)
						for _, nm := range field.Names {
							if isMap {
								mf[nm.Name] = true
							} else if stName != "" {
								ft[nm.Name] = stName
							}
						}
					}
					idx.structMapFields[ts.Name.Name] = mf
					idx.structFieldTypes[ts.Name.Name] = ft
				}
			}
		}
	}

	// Transitive named map type aliases (`type MyMap2 MyMap`).
	changed := true
	for changed {
		changed = false
		for _, e := range aliases {
			if idx.namedMapTypes[e.target] && !idx.namedMapTypes[e.name] {
				idx.namedMapTypes[e.name] = true
				changed = true
			}
		}
	}

	// Re-check struct fields that referenced aliases resolved above, plus embedded structs.
	for _, pf := range files {
		for _, decl := range pf.file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				mf := idx.structMapFields[ts.Name.Name]
				for _, field := range st.Fields.List {
					if isMapASTType(field.Type, idx.namedMapTypes) {
						for _, nm := range field.Names {
							mf[nm.Name] = true
						}
					}
				}
			}
		}
	}
	for _, emb := range structEmbeds {
		if mf, ok := idx.structMapFields[emb.embed]; ok {
			dst := idx.structMapFields[emb.parent]
			if dst == nil {
				dst = make(map[string]bool)
				idx.structMapFields[emb.parent] = dst
			}
			for k, v := range mf {
				if v {
					dst[k] = true
				}
			}
		}
		if ft, ok := idx.structFieldTypes[emb.embed]; ok {
			dst := idx.structFieldTypes[emb.parent]
			if dst == nil {
				dst = make(map[string]string)
				idx.structFieldTypes[emb.parent] = dst
			}
			for k, v := range ft {
				if _, exists := dst[k]; !exists {
					dst[k] = v
				}
			}
		}
	}

	// Pass 2: package-level functions/methods return types & package-level vars.
	for _, pf := range files {
		for _, decl := range pf.file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Name == nil || d.Type == nil || d.Type.Results == nil || len(d.Type.Results.List) == 0 {
					continue
				}
				retType := d.Type.Results.List[0].Type
				key := d.Name.Name
				if d.Recv != nil && len(d.Recv.List) > 0 {
					if recv := baseTypeName(d.Recv.List[0].Type); recv != "" {
						key = recv + "." + d.Name.Name
					}
				}
				if isMapASTType(retType, idx.namedMapTypes) {
					idx.funcMapReturns[key] = true
				} else if st := baseTypeName(retType); st != "" {
					idx.funcStructReturns[key] = st
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, nm := range vs.Names {
						if nm.Name == "_" {
							continue
						}
						if vs.Type != nil {
							if isMapASTType(vs.Type, idx.namedMapTypes) {
								idx.pkgMapVars[nm.Name] = true
							} else if st := baseTypeName(vs.Type); st != "" {
								idx.pkgVarTypes[nm.Name] = st
							}
						}
						if i < len(vs.Values) {
							if isDirectMapInit(vs.Values[i], idx.namedMapTypes) {
								idx.pkgMapVars[nm.Name] = true
							} else if st := directStructInit(vs.Values[i]); st != "" {
								idx.pkgVarTypes[nm.Name] = st
							}
						}
					}
				}
			}
		}
	}

	return idx
}

func lintGoFileConcurrency(pf parsedGoFile, idx *pkgTypeIndex, rep *DoctorReport, seen map[string]bool) {
	imports := map[string]string{}
	for _, imp := range pf.file.Imports {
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

	for _, decl := range pf.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		fnName := formatFuncName(fn)
		scope := newFuncScopeTypes(idx, imports, fn)
		collectLocalTypes(fn.Body, scope)

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.RangeStmt:
				if scope.isMapExpr(x.X) {
					ios := collectGoIOSites(x.Body, imports, scope)
					if len(ios) > 0 {
						line := pf.fset.Position(x.Pos()).Line
						addConcurrencyHazard(rep, seen, CallSite{
							File:     pf.relPath,
							Line:     line,
							Func:     fnName,
							Symbol:   "for range " + goExprSnippet(x.X) + " (" + summarizeIOSites(ios) + ")",
							Category: "map_range",
							Detail:   "Randomized Go map iteration encloses gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder",
						})
					}
				}

			case *ast.CallExpr:
				if recv, body, ok := matchErrgroupGoCall(x, imports, scope); ok {
					ios := collectGoIOSites(body, imports, scope)
					if len(ios) > 0 {
						line := pf.fset.Position(x.Pos()).Line
						addConcurrencyHazard(rep, seen, CallSite{
							File:     pf.relPath,
							Line:     line,
							Func:     fnName,
							Symbol:   recv + ".Go (" + summarizeIOSites(ios) + ")",
							Category: "errgroup",
							Detail:   "Concurrent errgroup.Group.Go executes gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder",
						})
					}
				}

			case *ast.GoStmt:
				if x.Call != nil {
					ios := collectGoIOSites(x.Call, imports, scope)
					if len(ios) > 0 {
						line := pf.fset.Position(x.Pos()).Line
						sym := "go func() (" + summarizeIOSites(ios) + ")"
						if _, isLit := x.Call.Fun.(*ast.FuncLit); !isLit {
							sym = "go " + summarizeIOSites(ios)
						}
						addConcurrencyHazard(rep, seen, CallSite{
							File:     pf.relPath,
							Line:     line,
							Func:     fnName,
							Symbol:   sym,
							Category: "goroutine",
							Detail:   "Concurrent goroutine executes gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder",
						})
					}
				}
			}
			return true
		})
	}
}

func newFuncScopeTypes(idx *pkgTypeIndex, imports map[string]string, fn *ast.FuncDecl) *funcScopeTypes {
	s := &funcScopeTypes{
		pkg:      idx,
		imports:  imports,
		mapVars:  make(map[string]bool),
		varTypes: make(map[string]string),
		funcLits: make(map[string]*ast.FuncLit),
	}
	if fn.Recv != nil {
		for _, field := range fn.Recv.List {
			isMap := isMapASTType(field.Type, idx.namedMapTypes)
			st := baseTypeName(field.Type)
			for _, nm := range field.Names {
				if isMap {
					s.mapVars[nm.Name] = true
				} else if st != "" {
					s.varTypes[nm.Name] = st
				}
			}
		}
	}
	if fn.Type != nil && fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			isMap := isMapASTType(field.Type, idx.namedMapTypes)
			st := baseTypeName(field.Type)
			for _, nm := range field.Names {
				if isMap {
					s.mapVars[nm.Name] = true
				} else if st != "" {
					s.varTypes[nm.Name] = st
				}
			}
		}
	}
	return s
}

func collectLocalTypes(node ast.Node, s *funcScopeTypes) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ValueSpec:
			for i, nm := range x.Names {
				if nm.Name == "_" {
					continue
				}
				if x.Type != nil {
					if isMapASTType(x.Type, s.pkg.namedMapTypes) {
						s.mapVars[nm.Name] = true
					} else if st := baseTypeName(x.Type); st != "" {
						s.varTypes[nm.Name] = st
					}
				}
				if i < len(x.Values) {
					if s.isMapExpr(x.Values[i]) {
						s.mapVars[nm.Name] = true
					} else if st := s.exprStructType(x.Values[i]); st != "" {
						s.varTypes[nm.Name] = st
					}
					if fl, ok := x.Values[i].(*ast.FuncLit); ok {
						s.funcLits[nm.Name] = fl
					}
				}
			}
		case *ast.AssignStmt:
			if len(x.Lhs) == len(x.Rhs) {
				for i := range x.Lhs {
					id, ok := x.Lhs[i].(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					if s.isMapExpr(x.Rhs[i]) {
						s.mapVars[id.Name] = true
					} else if st := s.exprStructType(x.Rhs[i]); st != "" {
						s.varTypes[id.Name] = st
					}
					if fl, ok := x.Rhs[i].(*ast.FuncLit); ok {
						s.funcLits[id.Name] = fl
					}
				}
			} else if len(x.Rhs) == 1 && len(x.Lhs) >= 1 {
				if id, ok := x.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
					if s.isMapExpr(x.Rhs[0]) {
						s.mapVars[id.Name] = true
					} else if st := s.exprStructType(x.Rhs[0]); st != "" {
						s.varTypes[id.Name] = st
					}
				}
			}
		case *ast.FuncLit:
			if x.Type != nil && x.Type.Params != nil {
				for _, field := range x.Type.Params.List {
					isMap := isMapASTType(field.Type, s.pkg.namedMapTypes)
					st := baseTypeName(field.Type)
					for _, nm := range field.Names {
						if isMap {
							s.mapVars[nm.Name] = true
						} else if st != "" {
							s.varTypes[nm.Name] = st
						}
					}
				}
			}
		}
		return true
	})
}

func (s *funcScopeTypes) isMapExpr(e ast.Expr) bool {
	if e == nil {
		return false
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return s.isMapExpr(x.X)
	case *ast.UnaryExpr:
		return s.isMapExpr(x.X)
	case *ast.CompositeLit:
		return isMapASTType(x.Type, s.pkg.namedMapTypes)
	case *ast.TypeAssertExpr:
		return isMapASTType(x.Type, s.pkg.namedMapTypes)
	case *ast.Ident:
		return s.mapVars[x.Name] || s.pkg.pkgMapVars[x.Name]
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok {
			if id.Name == "make" && len(x.Args) >= 1 {
				return isMapASTType(x.Args[0], s.pkg.namedMapTypes)
			}
			return s.pkg.funcMapReturns[id.Name]
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			if st := s.exprStructType(sel.X); st != "" {
				return s.pkg.funcMapReturns[st+"."+sel.Sel.Name]
			}
		}
	case *ast.SelectorExpr:
		if st := s.exprStructType(x.X); st != "" {
			if mf := s.pkg.structMapFields[st]; mf != nil && mf[x.Sel.Name] {
				return true
			}
		}
	}
	return false
}

func (s *funcScopeTypes) exprStructType(e ast.Expr) string {
	if e == nil {
		return ""
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return s.exprStructType(x.X)
	case *ast.UnaryExpr:
		return s.exprStructType(x.X)
	case *ast.StarExpr:
		return s.exprStructType(x.X)
	case *ast.CompositeLit:
		return baseTypeName(x.Type)
	case *ast.TypeAssertExpr:
		return baseTypeName(x.Type)
	case *ast.Ident:
		if st := s.varTypes[x.Name]; st != "" {
			return st
		}
		return s.pkg.pkgVarTypes[x.Name]
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			if pkgPath := s.imports[id.Name]; pkgPath != "" {
				return id.Name + "." + x.Sel.Name
			}
		}
		if base := s.exprStructType(x.X); base != "" {
			if ft := s.pkg.structFieldTypes[base]; ft != nil {
				return ft[x.Sel.Name]
			}
		}
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok {
			return s.pkg.funcStructReturns[id.Name]
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			if st := s.exprStructType(sel.X); st != "" {
				return s.pkg.funcStructReturns[st+"."+sel.Sel.Name]
			}
		}
	}
	return ""
}

func isMapASTType(e ast.Expr, namedMaps map[string]bool) bool {
	switch x := e.(type) {
	case *ast.MapType:
		return true
	case *ast.Ident:
		return namedMaps[x.Name]
	case *ast.ParenExpr:
		return isMapASTType(x.X, namedMaps)
	}
	return false
}

func isDirectMapInit(e ast.Expr, namedMaps map[string]bool) bool {
	switch x := e.(type) {
	case *ast.CompositeLit:
		return isMapASTType(x.Type, namedMaps)
	case *ast.CallExpr:
		if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "make" && len(x.Args) >= 1 {
			return isMapASTType(x.Args[0], namedMaps)
		}
	case *ast.TypeAssertExpr:
		return isMapASTType(x.Type, namedMaps)
	}
	return false
}

func directStructInit(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.UnaryExpr:
		return directStructInit(x.X)
	case *ast.CompositeLit:
		return baseTypeName(x.Type)
	}
	return ""
}

func baseTypeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return baseTypeName(x.X)
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id.Name + "." + x.Sel.Name
		}
	}
	return ""
}

func matchErrgroupGoCall(call *ast.CallExpr, imports map[string]string, scope *funcScopeTypes) (string, ast.Node, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Go" || len(call.Args) != 1 {
		return "", nil, false
	}
	hasErrgroupImp := false
	for _, p := range imports {
		if strings.Contains(p, "errgroup") {
			hasErrgroupImp = true
			break
		}
	}
	recv := goExprSnippet(sel.X)
	recvLower := strings.ToLower(recv)
	recvType := strings.ToLower(scope.exprStructType(sel.X))
	looksLikeErrgroup := hasErrgroupImp ||
		strings.Contains(recvType, "errgroup") ||
		recvLower == "eg" || recvLower == "g" || recvLower == "grp" ||
		strings.Contains(recvLower, "errgroup") || strings.Contains(recvLower, "group")
	if !looksLikeErrgroup {
		return "", nil, false
	}
	switch fnArg := call.Args[0].(type) {
	case *ast.FuncLit:
		return recv, fnArg.Body, true
	case *ast.Ident:
		if fl, ok := scope.funcLits[fnArg.Name]; ok && fl != nil {
			return recv, fl.Body, true
		}
	}
	return "", nil, false
}

var (
	goStdlibIgnorePkgs = map[string]bool{
		"fmt": true, "errors": true, "strings": true, "bytes": true,
		"strconv": true, "encoding/json": true, "encoding/hex": true, "encoding/base64": true,
		"time": true, "math": true, "math/rand": true, "math/rand/v2": true, "crypto/rand": true,
		"sort": true, "slices": true, "maps": true, "os": true, "path/filepath": true,
		"io": true, "bufio": true, "reflect": true, "sync": true, "sync/atomic": true,
		"context": true, "log": true, "log/slog": true, "net/url": true, "testing": true,
	}
	goNonIOMethods = map[string]bool{
		"Close": true, "Flush": true, "Wait": true, "End": true, "Cancel": true,
		"Stop": true, "Unlock": true, "Lock": true, "RLock": true, "RUnlock": true,
		"Done": true, "String": true, "Error": true, "Err": true, "Result": true,
		"RowsAffected": true, "LastInsertId": true, "Next": true, "Scan": true,
		"WithContext": true, "Background": true, "TODO": true, "Value": true,
	}
	goKavachIOMethods = map[string]bool{
		"Query": true, "Emit": true, "ReplayGateway": true, "DoGateway": true,
		"RecordGateway": true, "RecordOutput": true,
	}
	goDBStrongMethods = map[string]bool{
		"Query": true, "QueryRow": true, "QueryContext": true, "QueryRowContext": true,
		"ExecContext": true, "SendBatch": true, "CopyFrom": true, "PrepareContext": true,
	}
	goDBMethods = map[string]bool{
		"Exec": true, "Begin": true, "BeginTx": true, "Prepare": true,
		"Find": true, "First": true, "Last": true, "Take": true,
		"Create": true, "Save": true, "Update": true, "Updates": true, "Delete": true, "Raw": true,
	}
	goRedisStrongMethods = map[string]bool{
		"MGet": true, "SetNX": true, "SetEx": true, "PSetEX": true,
		"HGet": true, "HGetAll": true, "HMGet": true, "HSet": true, "HDel": true,
		"LPush": true, "RPush": true, "LRange": true, "SAdd": true, "SRem": true,
		"SMembers": true, "SIsMember": true, "ZAdd": true, "ZRem": true,
		"ZRange": true, "ZScore": true, "PTTL": true, "EvalSha": true,
		"Pipeline": true, "TxPipeline": true, "IncrBy": true, "DecrBy": true,
	}
	goRedisCommonMethods = map[string]bool{
		"Get": true, "Set": true, "Del": true, "Unlink": true,
		"Incr": true, "Decr": true, "Exists": true, "Expire": true,
		"TTL": true, "Eval": true, "Publish": true, "Do": true,
	}
	goKafkaSinkMethods = map[string]bool{
		"Produce": true, "ProduceSync": true, "WriteMessages": true,
		"SendMessage": true, "SendMessages": true, "CommitRecords": true,
		"CommitOffsets": true, "CommitUncommittedOffsets": true, "Publish": true, "Emit": true,
	}
	goHTTPPkgMethods = map[string]bool{
		"Get": true, "Post": true, "PostForm": true, "Head": true,
	}
	goHTTPClientMethods = map[string]bool{
		"Do": true, "Get": true, "Post": true, "PostForm": true, "Head": true,
	}
)

func collectGoIOSites(root ast.Node, imports map[string]string, scope *funcScopeTypes) []string {
	if root == nil {
		return nil
	}
	var calls []string
	seen := make(map[string]bool)

	hasDBImp := hasImportMatching(imports, "database/sql", "pgx", "gorm", "sqlx", "kavachpgx")
	hasRedisImp := hasImportMatching(imports, "go-redis", "redigo", "kavachredis")
	hasHTTPImp := hasImportMatching(imports, "net/http", "kavachhttp", "resty")
	hasKafkaImp := hasImportMatching(imports, "franz-go", "kafka-go", "sarama", "confluent-kafka-go", "kavachkgo", "nats", "pubsub", "sqs", "sns")

	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		method := sel.Sel.Name
		if goNonIOMethods[method] {
			return true
		}

		recv := goExprSnippet(sel.X)
		recvLower := strings.ToLower(recv)
		recvType := strings.ToLower(scope.exprStructType(sel.X))

		if id, ok := sel.X.(*ast.Ident); ok {
			if pkgPath := imports[id.Name]; pkgPath != "" {
				if pkgPath == "net/http" && goHTTPPkgMethods[method] {
					addUniqueSite(&calls, seen, recv+"."+method)
					return true
				}
				if goStdlibIgnorePkgs[pkgPath] {
					return true
				}
			}
		}

		if strings.Contains(recvLower, "log") || strings.Contains(recvLower, "slog") ||
			strings.Contains(recvLower, "zap") || strings.Contains(recvLower, "metric") ||
			strings.Contains(recvLower, "tracer") || strings.Contains(recvLower, "span") {
			return true
		}

		// Kavach gateway/sink hooks.
		if goKavachIOMethods[method] && (recvLower == "env" || recvLower == "kv" || recvLower == "sc" ||
			strings.Contains(recvLower, "kavach") || strings.Contains(recvType, "kavach") ||
			strings.Contains(recvType, "step")) {
			addUniqueSite(&calls, seen, recv+"."+method)
			return true
		}

		isNonIOReceiver := strings.Contains(recvLower, "header") || recvLower == "hdr" ||
			strings.Contains(recvLower, "url") || strings.Contains(recvLower, "query") ||
			strings.Contains(recvLower, "param") || strings.Contains(recvLower, "form") ||
			strings.Contains(recvLower, "cookie") || recvLower == "ctx" || recvLower == "req" ||
			recvLower == "resp" || recvLower == "w"

		looksDB := strings.Contains(recvLower, "db") || strings.Contains(recvLower, "pool") ||
			strings.Contains(recvLower, "pg") || strings.Contains(recvLower, "sql") ||
			strings.Contains(recvLower, "tx") || strings.Contains(recvLower, "conn") ||
			strings.Contains(recvLower, "gorm") || strings.Contains(recvLower, "store") ||
			strings.Contains(recvLower, "repo") ||
			strings.Contains(recvType, "pool") || strings.Contains(recvType, "db") ||
			strings.Contains(recvType, "tx") || strings.Contains(recvType, "conn")

		looksRedis := strings.Contains(recvLower, "redis") || strings.Contains(recvLower, "rdb") ||
			strings.Contains(recvLower, "cache") || strings.Contains(recvLower, "pipe") ||
			strings.Contains(recvType, "redis") || strings.Contains(recvType, "clusterclient")

		looksHTTP := strings.Contains(recvLower, "http") || strings.Contains(recvLower, "client") ||
			strings.Contains(recvLower, "hc") || strings.Contains(recvLower, "resty") ||
			strings.Contains(recvType, "http.client") || strings.Contains(recvType, "client")

		looksKafka := strings.Contains(recvLower, "kafka") || strings.Contains(recvLower, "kgo") ||
			strings.Contains(recvLower, "producer") || strings.Contains(recvLower, "writer") ||
			strings.Contains(recvLower, "broker") || strings.Contains(recvLower, "nats") ||
			strings.Contains(recvLower, "sqs") || strings.Contains(recvLower, "sns") ||
			strings.Contains(recvLower, "pubsub") || strings.Contains(recvLower, "emitter") ||
			recvLower == "env" || recvLower == "kv" ||
			strings.Contains(recvType, "kgo") || strings.Contains(recvType, "producer") ||
			strings.Contains(recvType, "writer")

		switch {
		case goDBStrongMethods[method] && !isNonIOReceiver:
			addUniqueSite(&calls, seen, recv+"."+method)
		case goDBMethods[method] && (looksDB || hasDBImp) && !isNonIOReceiver:
			addUniqueSite(&calls, seen, recv+"."+method)
		case goRedisStrongMethods[method] && !isNonIOReceiver:
			addUniqueSite(&calls, seen, recv+"."+method)
		case goRedisCommonMethods[method] && (looksRedis || (hasRedisImp && !isNonIOReceiver && !looksHTTP)):
			addUniqueSite(&calls, seen, recv+"."+method)
		case goHTTPClientMethods[method] && (looksHTTP || (hasHTTPImp && !isNonIOReceiver && !looksRedis)):
			addUniqueSite(&calls, seen, recv+"."+method)
		case goKafkaSinkMethods[method] && (looksKafka || hasKafkaImp):
			addUniqueSite(&calls, seen, recv+"."+method)
		}
		return true
	})

	return calls
}

func hasImportMatching(imports map[string]string, needles ...string) bool {
	for _, pkg := range imports {
		lower := strings.ToLower(pkg)
		for _, n := range needles {
			if strings.Contains(lower, n) {
				return true
			}
		}
	}
	return false
}

func addUniqueSite(dst *[]string, seen map[string]bool, val string) {
	if !seen[val] {
		seen[val] = true
		*dst = append(*dst, val)
	}
}

func addConcurrencyHazard(rep *DoctorReport, seen map[string]bool, site CallSite) {
	key := site.File + ":" + strconv.Itoa(site.Line) + ":" + site.Category
	if seen[key] {
		return
	}
	seen[key] = true
	rep.ConcurrencyHazards = append(rep.ConcurrencyHazards, site)
}

func summarizeIOSites(calls []string) string {
	if len(calls) <= 3 {
		return strings.Join(calls, ", ")
	}
	return strings.Join(calls[:3], ", ") + ", ..."
}

func goExprSnippet(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		left := goExprSnippet(x.X)
		if left != "" {
			return left + "." + x.Sel.Name
		}
		return x.Sel.Name
	case *ast.StarExpr:
		return "*" + goExprSnippet(x.X)
	case *ast.ParenExpr:
		return goExprSnippet(x.X)
	case *ast.CallExpr:
		return goExprSnippet(x.Fun) + "()"
	case *ast.CompositeLit:
		if t := exprTypeString(x.Type); t != "" {
			return t + "{...}"
		}
		return "map{...}"
	case *ast.TypeAssertExpr:
		return goExprSnippet(x.X) + ".(...)"
	default:
		return exprTypeString(e)
	}
}

// ---- TypeScript Concurrency Linter ----

var (
	reTSPromiseAll       = regexp.MustCompile(`\bPromise\s*\.\s*(all|allSettled)\s*\(`)
	reTSForObjectLoop    = regexp.MustCompile(`\bfor\s*(?:await\s*)?\(\s*(?:const|let|var)?[^;{}]*\bObject\s*\.\s*(keys|entries)\s*\(`)
	reTSObjectIterMethod = regexp.MustCompile(`\bObject\s*\.\s*(keys|entries)\s*\(`)
	reTSIterChain        = regexp.MustCompile(`^\s*\.\s*(forEach|map|flatMap|reduce)\s*\(`)

	reTSFetchCall    = regexp.MustCompile(`\b(?:globalThis\.)?fetch\s*\(`)
	reTSAxiosCall    = regexp.MustCompile(`\baxios(?:\.(get|post|put|patch|delete|head|options|request))?\s*\(`)
	reTSNodeHTTPCall = regexp.MustCompile(`\b(https?)\.(request|get)\s*\(`)
	reTSMethodIOCall = regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\s*\.\s*([A-Za-z_$][\w$]*)\s*\(`)
)

func lintTSConcurrency(cleaned, relPath string, imported map[string]bool, rep *DoctorReport) {
	lineStarts := computeLineStarts(cleaned)
	funcAtLine := computeTSFuncByLine(cleaned)
	seen := make(map[string]bool)

	// 1. Promise.all(...) / Promise.allSettled(...)
	for _, m := range reTSPromiseAll.FindAllStringSubmatchIndex(cleaned, -1) {
		method := cleaned[m[2]:m[3]]
		openParen := strings.LastIndexByte(cleaned[m[0]:m[1]], '(') + m[0]
		endParen, ok := scanBalancedTS(cleaned, openParen, '(', ')')
		if !ok {
			continue
		}
		body := cleaned[openParen : endParen+1]
		ios := findTSIOCalls(body, imported)
		if len(ios) == 0 {
			continue
		}
		line := offsetToLine(lineStarts, m[0])
		addConcurrencyHazard(rep, seen, CallSite{
			File:     relPath,
			Line:     line,
			Func:     funcAtLine[line],
			Symbol:   "Promise." + method + " (" + summarizeIOSites(ios) + ")",
			Category: "promise_all",
			Detail:   "Concurrent Promise." + method + " executes gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder",
		})
	}

	// 2. for (... of Object.keys(...)) / for (... of Object.entries(...))
	for _, m := range reTSForObjectLoop.FindAllStringSubmatchIndex(cleaned, -1) {
		method := cleaned[m[2]:m[3]]
		openParen := strings.IndexByte(cleaned[m[0]:m[1]], '(') + m[0]
		endParen, ok := scanBalancedTS(cleaned, openParen, '(', ')')
		if !ok {
			continue
		}
		bodyStart, bodyEnd := scanTSLoopBody(cleaned, endParen+1)
		if bodyEnd <= bodyStart {
			continue
		}
		ios := findTSIOCalls(cleaned[bodyStart:bodyEnd], imported)
		if len(ios) == 0 {
			continue
		}
		line := offsetToLine(lineStarts, m[0])
		addConcurrencyHazard(rep, seen, CallSite{
			File:     relPath,
			Line:     line,
			Func:     funcAtLine[line],
			Symbol:   "for Object." + method + " (" + summarizeIOSites(ios) + ")",
			Category: "object_loop",
			Detail:   "Object." + method + " iteration encloses gateway/sink calls; read-only calls commute within a read span",
		})
	}

	// 3. Object.keys(...).forEach(...) / Object.entries(...).map(...)
	for _, m := range reTSObjectIterMethod.FindAllStringSubmatchIndex(cleaned, -1) {
		method := cleaned[m[2]:m[3]]
		openParen := strings.LastIndexByte(cleaned[m[0]:m[1]], '(') + m[0]
		endParen, ok := scanBalancedTS(cleaned, openParen, '(', ')')
		if !ok {
			continue
		}
		rest := cleaned[endParen+1:]
		chain := reTSIterChain.FindStringSubmatchIndex(rest)
		if chain == nil {
			continue
		}
		iterMethod := rest[chain[2]:chain[3]]
		cbOpen := endParen + 1 + chain[1] - 1
		cbEnd, ok := scanBalancedTS(cleaned, cbOpen, '(', ')')
		if !ok {
			continue
		}
		ios := findTSIOCalls(cleaned[cbOpen:cbEnd+1], imported)
		if len(ios) == 0 {
			continue
		}
		line := offsetToLine(lineStarts, m[0])
		addConcurrencyHazard(rep, seen, CallSite{
			File:     relPath,
			Line:     line,
			Func:     funcAtLine[line],
			Symbol:   "Object." + method + "." + iterMethod + " (" + summarizeIOSites(ios) + ")",
			Category: "object_loop",
			Detail:   "Object." + method + "." + iterMethod + " encloses gateway/sink calls; read-only calls commute within a read span",
		})
	}
}

func findTSIOCalls(span string, imported map[string]bool) []string {
	var calls []string
	seen := make(map[string]bool)

	if reTSFetchCall.MatchString(span) {
		addUniqueSite(&calls, seen, "fetch()")
	}
	for _, m := range reTSAxiosCall.FindAllStringSubmatch(span, -1) {
		if m[1] != "" {
			addUniqueSite(&calls, seen, "axios."+m[1])
		} else {
			addUniqueSite(&calls, seen, "axios()")
		}
	}
	for _, m := range reTSNodeHTTPCall.FindAllStringSubmatch(span, -1) {
		addUniqueSite(&calls, seen, m[1]+"."+m[2])
	}

	hasPG := imported["pg"] || imported["@kavachlabs/pg"] || imported["@prisma/client"] || imported["prisma"] || hasPrefixKey(imported, "drizzle-orm")
	hasRedis := imported["ioredis"] || imported["@kavachlabs/ioredis"] || imported["redis"]
	hasKafka := imported["kafkajs"] || imported["@kavachlabs/kafkajs"]

	for _, m := range reTSMethodIOCall.FindAllStringSubmatch(span, -1) {
		recv, method := m[1], m[2]
		if isJSKeyword(recv) {
			continue
		}
		recvLower := strings.ToLower(recv)
		methodLower := strings.ToLower(method)

		if recvLower == "promise" || recvLower == "object" || recvLower == "array" ||
			recvLower == "console" || recvLower == "logger" || recvLower == "log" ||
			recvLower == "math" || recvLower == "json" || recvLower == "date" ||
			strings.HasSuffix(recvLower, "headers") || strings.Contains(recvLower, "searchparams") ||
			strings.HasSuffix(recvLower, "params") || strings.HasSuffix(recvLower, "cookies") ||
			recvLower == "url" || recvLower == "map" || strings.HasSuffix(recvLower, "map") ||
			recvLower == "set" || recvLower == "weakset" ||
			recvLower == "weakmap" || recvLower == "reflect" || recvLower == "buffer" {
			continue
		}

		// Kavach TS SDK hooks.
		if (recvLower == "kv" || recvLower == "step") &&
			(method == "doGateway" || method == "replayGateway" || method == "recordGateway" || method == "recordOutput") {
			addUniqueSite(&calls, seen, recv+"."+method)
			continue
		}

		// KafkaJS.
		if (hasKafka || strings.Contains(recvLower, "producer") || strings.Contains(recvLower, "kafka")) &&
			(method == "send" || method == "sendBatch") {
			addUniqueSite(&calls, seen, recv+"."+method)
			continue
		}

		// SQL / PG / Prisma / Drizzle.
		looksDB := strings.Contains(recvLower, "pool") || strings.Contains(recvLower, "pg") ||
			strings.Contains(recvLower, "db") || strings.Contains(recvLower, "prisma") ||
			strings.Contains(recvLower, "sql") || strings.Contains(recvLower, "tx") ||
			strings.Contains(recvLower, "client") || strings.Contains(recvLower, "repo") ||
			strings.Contains(recvLower, "store")
		switch method {
		case "query", "execute", "findFirst", "findMany", "findUnique", "findUniqueOrThrow", "findFirstOrThrow":
			if looksDB || hasPG || method == "query" || method == "execute" {
				addUniqueSite(&calls, seen, recv+"."+method)
				continue
			}
		case "create", "createMany", "update", "updateMany", "upsert", "delete", "deleteMany", "select", "insert":
			if looksDB || hasPG {
				addUniqueSite(&calls, seen, recv+"."+method)
				continue
			}
		}

		// Redis.
		looksRedis := strings.Contains(recvLower, "redis") || strings.Contains(recvLower, "rdb") ||
			strings.Contains(recvLower, "cache") || strings.Contains(recvLower, "ioredis")
		switch methodLower {
		case "mget", "setnx", "setex", "hget", "hgetall", "hmget", "hset", "hdel",
			"lpush", "rpush", "lrange", "sadd", "srem", "smembers", "sismember",
			"zadd", "zrem", "zrange", "zscore", "pttl", "evalsha", "incrby", "decrby":
			addUniqueSite(&calls, seen, recv+"."+method)
			continue
		case "get", "set", "del", "unlink", "incr", "decr", "exists", "expire", "ttl", "eval", "publish":
			if looksRedis || (hasRedis && !looksDB) {
				addUniqueSite(&calls, seen, recv+"."+method)
				continue
			}
		}

		// HTTP clients (axios/got/ky/superagent/http).
		looksHTTP := strings.Contains(recvLower, "http") || strings.Contains(recvLower, "client") ||
			strings.Contains(recvLower, "api") || strings.Contains(recvLower, "axios")
		if looksHTTP && (methodLower == "get" || methodLower == "post" || methodLower == "put" ||
			methodLower == "patch" || methodLower == "delete" || methodLower == "head" || methodLower == "request") {
			addUniqueSite(&calls, seen, recv+"."+method)
		}
	}

	return calls
}

func scanBalancedTS(s string, openIdx int, openCh, closeCh byte) (int, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != openCh {
		return -1, false
	}
	depth := 0
	var quote byte
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote = c
			continue
		}
		if c == openCh {
			depth++
		} else if c == closeCh {
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}

func scanTSLoopBody(s string, start int) (int, int) {
	i := start
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	if i >= len(s) {
		return 0, 0
	}
	if s[i] == '{' {
		if end, ok := scanBalancedTS(s, i, '{', '}'); ok {
			return i, end + 1
		}
		return i, len(s)
	}
	j := i
	for j < len(s) && s[j] != ';' && s[j] != '\n' {
		j++
	}
	return i, j
}

func computeLineStarts(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func offsetToLine(lineStarts []int, offset int) int {
	idx := sort.Search(len(lineStarts), func(i int) bool {
		return lineStarts[i] > offset
	})
	if idx <= 0 {
		return 1
	}
	return idx
}

func computeTSFuncByLine(cleaned string) map[int]string {
	lines := strings.Split(cleaned, "\n")
	out := make(map[int]string, len(lines))
	curFunc := ""
	for i, line := range lines {
		if m := reTSFuncDecl.FindStringSubmatch(line); m != nil {
			curFunc = m[1]
		} else if m := reTSArrowDecl.FindStringSubmatch(line); m != nil {
			curFunc = m[1]
		} else if m := reTSMethodDec.FindStringSubmatch(line); m != nil && !isJSKeyword(m[1]) {
			curFunc = m[1]
		}
		out[i+1] = curFunc
	}
	return out
}
