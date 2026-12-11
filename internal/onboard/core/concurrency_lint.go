package core

import (
	"go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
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

func lintGoPackageConcurrency(pkgFiles []parsedGoFile, rep *DoctorReport, seen map[string]bool) {
	if len(pkgFiles) == 0 {
		return
	}
	idx := buildPkgTypeIndex(pkgFiles)
	for _, pf := range pkgFiles {
		lintGoFileConcurrency(pf, idx, rep, seen)
	}
}

func recordFieldListTypes(fields *ast.FieldList, namedMaps, dstMaps map[string]bool, dstTypes map[string]string) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		isMap := isMapASTType(field.Type, namedMaps)
		st := baseTypeName(field.Type)
		for _, nm := range field.Names {
			if isMap {
				dstMaps[nm.Name] = true
			} else if st != "" {
				dstTypes[nm.Name] = st
			}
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

	type aliasEdge struct{ name, target string }
	type structEmbed struct{ parent, embed string }
	var aliases []aliasEdge
	var structEmbeds []structEmbed
	var structTypes []*ast.TypeSpec

	// Pass 1: collect named map types and struct definitions.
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
					structTypes = append(structTypes, ts)
					mf := make(map[string]bool)
					ft := make(map[string]string)
					for _, field := range t.Fields.List {
						if len(field.Names) == 0 {
							if emb := baseTypeName(field.Type); emb != "" {
								structEmbeds = append(structEmbeds, structEmbed{parent: ts.Name.Name, embed: emb})
							}
						}
					}
					recordFieldListTypes(t.Fields, idx.namedMapTypes, mf, ft)
					idx.structMapFields[ts.Name.Name] = mf
					idx.structFieldTypes[ts.Name.Name] = ft
				}
			}
		}
	}

	// Transitive named map type aliases (`type MyMap2 MyMap`).
	for changed := true; changed; {
		changed = false
		for _, e := range aliases {
			if idx.namedMapTypes[e.target] && !idx.namedMapTypes[e.name] {
				idx.namedMapTypes[e.name] = true
				changed = true
			}
		}
	}

	// Re-check struct fields that referenced aliases resolved above, plus embedded structs.
	for _, ts := range structTypes {
		st := ts.Type.(*ast.StructType)
		mf := idx.structMapFields[ts.Name.Name]
		for _, field := range st.Fields.List {
			if isMapASTType(field.Type, idx.namedMapTypes) {
				for _, nm := range field.Names {
					mf[nm.Name] = true
				}
			}
		}
	}
	for _, emb := range structEmbeds {
		if mf := idx.structMapFields[emb.embed]; len(mf) > 0 {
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
		if ft := idx.structFieldTypes[emb.embed]; len(ft) > 0 {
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
	imports, _ := scanutil.ParseGoImports(pf.file)

	for _, decl := range pf.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		fnName := scanutil.FormatFuncName(fn)
		scope := newFuncScopeTypes(idx, imports, fn)
		collectLocalTypes(fn.Body, scope)

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.RangeStmt:
				if scope.isMapExpr(x.X) {
					if ios := collectGoIOSites(x.Body, imports, scope); len(ios) > 0 {
						addConcurrencyHazard(rep, seen, CallSite{
							File: pf.relPath, Line: pf.fset.Position(x.Pos()).Line, Func: fnName,
							Symbol:   "for range " + goExprSnippet(x.X) + " (" + summarizeIOSites(ios) + ")",
							Category: "map_range",
							Detail:   "Randomized Go map iteration encloses gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder",
						})
					}
				}

			case *ast.CallExpr:
				if recv, body, ok := matchErrgroupGoCall(x, imports, scope); ok {
					if ios := collectGoIOSites(body, imports, scope); len(ios) > 0 {
						addConcurrencyHazard(rep, seen, CallSite{
							File: pf.relPath, Line: pf.fset.Position(x.Pos()).Line, Func: fnName,
							Symbol:   recv + ".Go (" + summarizeIOSites(ios) + ")",
							Category: "errgroup",
							Detail:   "Concurrent errgroup.Group.Go executes gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder",
						})
					}
				}

			case *ast.GoStmt:
				if x.Call != nil {
					if ios := collectGoIOSites(x.Call, imports, scope); len(ios) > 0 {
						sym := "go func() (" + summarizeIOSites(ios) + ")"
						if _, isLit := x.Call.Fun.(*ast.FuncLit); !isLit {
							sym = "go " + summarizeIOSites(ios)
						}
						addConcurrencyHazard(rep, seen, CallSite{
							File: pf.relPath, Line: pf.fset.Position(x.Pos()).Line, Func: fnName,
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
	recordFieldListTypes(fn.Recv, idx.namedMapTypes, s.mapVars, s.varTypes)
	if fn.Type != nil {
		recordFieldListTypes(fn.Type.Params, idx.namedMapTypes, s.mapVars, s.varTypes)
	}
	return s
}

func (s *funcScopeTypes) bindExpr(name string, expr ast.Expr, trackFuncLit bool) {
	if name == "_" {
		return
	}
	if s.isMapExpr(expr) {
		s.mapVars[name] = true
	} else if st := s.exprStructType(expr); st != "" {
		s.varTypes[name] = st
	}
	if trackFuncLit {
		if fl, ok := expr.(*ast.FuncLit); ok {
			s.funcLits[name] = fl
		}
	}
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
					s.bindExpr(nm.Name, x.Values[i], true)
				}
			}
		case *ast.AssignStmt:
			if len(x.Lhs) == len(x.Rhs) {
				for i := range x.Lhs {
					if id, ok := x.Lhs[i].(*ast.Ident); ok {
						s.bindExpr(id.Name, x.Rhs[i], true)
					}
				}
			} else if len(x.Rhs) == 1 && len(x.Lhs) >= 1 {
				if id, ok := x.Lhs[0].(*ast.Ident); ok {
					s.bindExpr(id.Name, x.Rhs[0], false)
				}
			}
		case *ast.FuncLit:
			if x.Type != nil {
				recordFieldListTypes(x.Type.Params, s.pkg.namedMapTypes, s.mapVars, s.varTypes)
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
			return s.pkg.structMapFields[st][x.Sel.Name]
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
		if id, ok := x.X.(*ast.Ident); ok && s.imports[id.Name] != "" {
			return id.Name + "." + x.Sel.Name
		}
		if base := s.exprStructType(x.X); base != "" {
			return s.pkg.structFieldTypes[base][x.Sel.Name]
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
	recv := goExprSnippet(sel.X)
	recvLower := strings.ToLower(recv)
	recvType := strings.ToLower(scope.exprStructType(sel.X))
	looksLikeErrgroup := hasImportMatching(imports, "errgroup") ||
		strings.Contains(recvType, "errgroup") ||
		recvLower == "eg" || recvLower == "g" || recvLower == "grp" ||
		scanutil.ContainsAny(recvLower, "errgroup", "group")
	if !looksLikeErrgroup {
		return "", nil, false
	}
	switch fnArg := call.Args[0].(type) {
	case *ast.FuncLit:
		return recv, fnArg.Body, true
	case *ast.Ident:
		if fl := scope.funcLits[fnArg.Name]; fl != nil {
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
	goHTTPPkgMethods    = map[string]bool{"Get": true, "Post": true, "PostForm": true, "Head": true}
	goHTTPClientMethods = map[string]bool{"Do": true, "Get": true, "Post": true, "PostForm": true, "Head": true}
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

		if scanutil.ContainsAny(recvLower, "log", "slog", "zap", "metric", "tracer", "span") {
			return true
		}

		if goKavachIOMethods[method] && (recvLower == "env" || recvLower == "kv" || recvLower == "sc" ||
			strings.Contains(recvLower, "kavach") || scanutil.ContainsAny(recvType, "kavach", "step")) {
			addUniqueSite(&calls, seen, recv+"."+method)
			return true
		}

		isNonIOReceiver := scanutil.ContainsAny(recvLower, "header", "url", "query", "param", "form", "cookie") ||
			recvLower == "hdr" || recvLower == "ctx" || recvLower == "req" || recvLower == "resp" || recvLower == "w"

		looksDB := scanutil.ContainsAny(recvLower, "db", "pool", "pg", "sql", "tx", "conn", "gorm", "store", "repo") ||
			scanutil.ContainsAny(recvType, "pool", "db", "tx", "conn")
		looksRedis := scanutil.ContainsAny(recvLower, "redis", "rdb", "cache", "pipe") ||
			scanutil.ContainsAny(recvType, "redis", "clusterclient")
		looksHTTP := scanutil.ContainsAny(recvLower, "http", "client", "hc", "resty") ||
			scanutil.ContainsAny(recvType, "http.client", "client")
		looksKafka := scanutil.ContainsAny(recvLower, "kafka", "kgo", "producer", "writer", "broker", "nats", "sqs", "sns", "pubsub", "emitter") ||
			recvLower == "env" || recvLower == "kv" ||
			scanutil.ContainsAny(recvType, "kgo", "producer", "writer")

		switch {
		case goDBStrongMethods[method] && !isNonIOReceiver,
			goDBMethods[method] && (looksDB || hasDBImp) && !isNonIOReceiver,
			goRedisStrongMethods[method] && !isNonIOReceiver,
			goRedisCommonMethods[method] && (looksRedis || (hasRedisImp && !isNonIOReceiver && !looksHTTP)),
			goHTTPClientMethods[method] && (looksHTTP || (hasHTTPImp && !isNonIOReceiver && !looksRedis)),
			goKafkaSinkMethods[method] && (looksKafka || hasKafkaImp):
			addUniqueSite(&calls, seen, recv+"."+method)
		}
		return true
	})

	return calls
}

func hasImportMatching(imports map[string]string, needles ...string) bool {
	for _, pkg := range imports {
		if scanutil.ContainsAny(strings.ToLower(pkg), needles...) {
			return true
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
		if left := goExprSnippet(x.X); left != "" {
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
		if t := scanutil.ExprTypeString(x.Type); t != "" {
			return t + "{...}"
		}
		return "map{...}"
	case *ast.TypeAssertExpr:
		return goExprSnippet(x.X) + ".(...)"
	default:
		return scanutil.ExprTypeString(e)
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
	lineStarts := scanutil.ComputeLineStarts(cleaned)
	funcAtLine := computeTSFuncByLine(cleaned)
	seen := make(map[string]bool)

	recordTSHazard := func(offset int, symbol, category, detail string) {
		line := scanutil.OffsetToLine(lineStarts, offset)
		addConcurrencyHazard(rep, seen, CallSite{
			File: relPath, Line: line, Func: funcAtLine[line],
			Symbol: symbol, Category: category, Detail: detail,
		})
	}

	// 1. Promise.all(...) / Promise.allSettled(...)
	for _, m := range reTSPromiseAll.FindAllStringSubmatchIndex(cleaned, -1) {
		method := cleaned[m[2]:m[3]]
		openParen := strings.LastIndexByte(cleaned[m[0]:m[1]], '(') + m[0]
		endParen, ok := scanutil.ScanBalanced(cleaned, openParen, '(', ')')
		if !ok {
			continue
		}
		if ios := findTSIOCalls(cleaned[openParen:endParen+1], imported); len(ios) > 0 {
			recordTSHazard(m[0], "Promise."+method+" ("+summarizeIOSites(ios)+")", "promise_all",
				"Concurrent Promise."+method+" executes gateway/sink calls; read-only calls commute within a read span, writes/emits may reorder")
		}
	}

	// 2. for (... of Object.keys(...)) / for (... of Object.entries(...))
	for _, m := range reTSForObjectLoop.FindAllStringSubmatchIndex(cleaned, -1) {
		method := cleaned[m[2]:m[3]]
		openParen := strings.IndexByte(cleaned[m[0]:m[1]], '(') + m[0]
		endParen, ok := scanutil.ScanBalanced(cleaned, openParen, '(', ')')
		if !ok {
			continue
		}
		bodyStart, bodyEnd := scanTSLoopBody(cleaned, endParen+1)
		if bodyEnd <= bodyStart {
			continue
		}
		if ios := findTSIOCalls(cleaned[bodyStart:bodyEnd], imported); len(ios) > 0 {
			recordTSHazard(m[0], "for Object."+method+" ("+summarizeIOSites(ios)+")", "object_loop",
				"Object."+method+" iteration encloses gateway/sink calls; read-only calls commute within a read span")
		}
	}

	// 3. Object.keys(...).forEach(...) / Object.entries(...).map(...)
	for _, m := range reTSObjectIterMethod.FindAllStringSubmatchIndex(cleaned, -1) {
		method := cleaned[m[2]:m[3]]
		openParen := strings.LastIndexByte(cleaned[m[0]:m[1]], '(') + m[0]
		endParen, ok := scanutil.ScanBalanced(cleaned, openParen, '(', ')')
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
		cbEnd, ok := scanutil.ScanBalanced(cleaned, cbOpen, '(', ')')
		if !ok {
			continue
		}
		if ios := findTSIOCalls(cleaned[cbOpen:cbEnd+1], imported); len(ios) > 0 {
			recordTSHazard(m[0], "Object."+method+"."+iterMethod+" ("+summarizeIOSites(ios)+")", "object_loop",
				"Object."+method+"."+iterMethod+" encloses gateway/sink calls; read-only calls commute within a read span")
		}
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
		recvLower, methodLower := strings.ToLower(recv), strings.ToLower(method)

		if isTSNonIOReceiver(recvLower) {
			continue
		}

		// Kavach TS SDK hooks.
		if (recvLower == "kv" || recvLower == "step") &&
			(method == "doGateway" || method == "replayGateway" || method == "recordGateway" || method == "recordOutput") {
			addUniqueSite(&calls, seen, recv+"."+method)
			continue
		}

		// KafkaJS.
		if (hasKafka || scanutil.ContainsAny(recvLower, "producer", "kafka")) && (method == "send" || method == "sendBatch") {
			addUniqueSite(&calls, seen, recv+"."+method)
			continue
		}

		// SQL / PG / Prisma / Drizzle.
		looksDB := scanutil.ContainsAny(recvLower, "pool", "pg", "db", "prisma", "sql", "tx", "client", "repo", "store")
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
		looksRedis := scanutil.ContainsAny(recvLower, "redis", "rdb", "cache", "ioredis")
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

		// HTTP clients.
		if scanutil.ContainsAny(recvLower, "http", "client", "api", "axios") &&
			(methodLower == "get" || methodLower == "post" || methodLower == "put" ||
				methodLower == "patch" || methodLower == "delete" || methodLower == "head" || methodLower == "request") {
			addUniqueSite(&calls, seen, recv+"."+method)
		}
	}

	return calls
}

func isTSNonIOReceiver(recvLower string) bool {
	switch recvLower {
	case "promise", "object", "array", "console", "logger", "log", "math", "json", "date",
		"url", "map", "set", "weakset", "weakmap", "reflect", "buffer":
		return true
	}
	return scanutil.HasAnySuffix(recvLower, "headers", "params", "cookies", "map") ||
		strings.Contains(recvLower, "searchparams")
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
		if end, ok := scanutil.ScanBalanced(s, i, '{', '}'); ok {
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

func computeTSFuncByLine(cleaned string) map[int]string {
	lines := strings.Split(cleaned, "\n")
	out := make(map[int]string, len(lines))
	curFunc := ""
	for i, line := range lines {
		if fn := matchTSFuncName(line); fn != "" {
			curFunc = fn
		}
		out[i+1] = curFunc
	}
	return out
}
