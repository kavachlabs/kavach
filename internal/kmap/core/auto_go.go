package core

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

var autoRouteMethods = map[string]string{
	"HandleFunc": "ANY", "Handle": "ANY",
	"GET": "GET", "Get": "GET",
	"POST": "POST", "Post": "POST",
	"PUT": "PUT", "Put": "PUT",
	"DELETE": "DELETE", "Delete": "DELETE",
	"PATCH": "PATCH", "Patch": "PATCH",
}

func scanAutoGoFilesFS(fsys fs.FS, files []string, sd *autoScanData) {
	if len(files) == 0 {
		return
	}
	if sd.language == "" {
		sd.language = "go"
	}

	routeSeen := map[string]bool{}
	consumeTopics := map[string]string{}
	produceTopics := map[string]string{}
	allTopics := map[string]string{}

	for _, rel := range files {
		src, err := fs.ReadFile(fsys, rel)
		if err != nil || scanutil.IsGeneratedGoBytes(src) {
			continue
		}
		fset := token.NewFileSet()
		f, parseErr := parser.ParseFile(fset, rel, src, 0)
		if parseErr != nil {
			continue
		}
		sd.files++
		rel = filepath.ToSlash(rel)

		imports, rawPaths := scanutil.ParseGoImports(f)
		var fileHasKafkaImport, fileHasRiverImport bool
		for _, p := range rawPaths {
			isK, isR := matchGoModuleGateway(sd, p, false)
			fileHasKafkaImport = fileHasKafkaImport || isK
			fileHasRiverImport = fileHasRiverImport || isR
		}

		type parsedGoFunc struct {
			h          autoHandler
			rawName    string
			isExported bool
			hasRecv    bool
			hasCtx     bool
			pureErr    bool
			directIO   bool
			callees    []string
		}
		var fileFuncs []parsedGoFunc

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil {
				continue
			}
			fnCode := fmt.Sprintf("%s:%d-%d", rel, fset.Position(fn.Pos()).Line, fset.Position(fn.End()).Line)
			fnName := scanutil.FormatFuncName(fn)
			recvType := scanutil.FuncReceiverType(fn)
			hasRecv := recvType != ""
			hasCtx := scanutil.FuncAcceptsContext(fn)
			pureErr := isPureErrorHelperFunc(fn)

			h := autoHandler{
				name: fnName,
				kind: classifyAutoHandler(fn, rel, fileHasKafkaImport || sd.gateways["gw_kafka"] != nil),
				file: rel,
				code: fnCode,
			}
			if !pureErr && hasRecv && hasCtx && (fileHasRiverImport || sd.gateways["gw_queue"] != nil) && isQueueWorkerEntryMethod(fn.Name.Name) {
				h.usesQueue = true
			}

			var callees []string
			if fn.Body != nil {
				recvIdent := scanutil.FuncReceiverIdent(fn)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CompositeLit:
						if sel, ok := x.Type.(*ast.SelectorExpr); ok {
							if id, ok := sel.X.(*ast.Ident); ok && strings.HasPrefix(imports[id.Name], "github.com/twmb/franz-go") && sel.Sel.Name == "Record" {
								if topic := scanutil.StructStringField(x, "Topic"); topic != "" {
									ref := fmt.Sprintf("%s:%d", rel, fset.Position(x.Pos()).Line)
									produceTopics[topic], allTopics[topic] = ref, ref
									h.usesKafkaP = true
									h.topics = append(h.topics, topic)
								}
							}
						}
					case *ast.CallExpr:
						sel, ok := x.Fun.(*ast.SelectorExpr)
						if !ok {
							if id, ok := x.Fun.(*ast.Ident); ok {
								callees = append(callees, id.Name)
							}
							return true
						}
						method := sel.Sel.Name
						ref := fmt.Sprintf("%s:%d", rel, fset.Position(x.Pos()).Line)
						if hasRecv && recvIdent != "" {
							if id, ok := sel.X.(*ast.Ident); ok && id.Name == recvIdent {
								callees = append(callees, recvType+"."+method)
							}
						}

						var pkgPath string
						if id, ok := sel.X.(*ast.Ident); ok {
							pkgPath = imports[id.Name]
							inspectAutoGoPkgCall(sd, pkgPath, method, x.Args, ref, &h, consumeTopics, produceTopics, allTopics)
						}

						if httpMethod, ok := autoRouteMethods[method]; ok && len(x.Args) >= 2 {
							if pattern, ok := scanutil.StringLit(x.Args[0]); ok && strings.HasPrefix(pattern, "/") {
								key := httpMethod + " " + pattern
								if !routeSeen[key] {
									routeSeen[key] = true
									sd.routes = append(sd.routes, autoRoute{
										method: httpMethod, path: pattern,
										handler: scanutil.HandlerArgName(x.Args, ""), code: ref,
									})
								}
								httpRespSinkDef.apply(sd, "")
							}
						}

						switch method {
						case "Query", "QueryRow", "QueryContext", "QueryRowContext", "Find", "First", "Take", "Count", "Raw", "Select", "GetContext":
							h.readsDB = true
							gwPostgresDef.apply(sd, ref)
						case "Exec", "ExecContext", "Create", "Save", "Update", "Updates", "Delete", "NamedExec", "NamedExecContext":
							h.writesDB = true
							gwPostgresDef.apply(sd, ref)
							addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
						}

						recvLower := strings.ToLower(scanutil.ExprTypeString(sel.X))
						if scanutil.ContainsAny(recvLower, "redis", "rdb", "cache") || method == "ZAdd" || method == "SetNX" || method == "HGetAll" {
							switch method {
							case "Get", "Set", "SetNX", "HGet", "HSet", "HGetAll", "Del", "Incr", "IncrBy", "SAdd", "SIsMember", "ZAdd", "ZRem", "ZRange", "Exists", "Expire", "Pipeline", "TxPipeline", "Eval":
								h.usesRedis = true
								gwRedisDef.apply(sd, ref)
							}
						}

						if fileHasKafkaImport || scanutil.ContainsAny(recvLower, "kafka", "kgo", "sarama") {
							switch method {
							case "Produce", "ProduceSync", "WriteMessages", "SendMessage":
								h.usesKafkaP = true
								gwKafkaDef.apply(sd, ref)
							case "PollFetches", "FetchMessage", "ConsumeClaim":
								gwKafkaDef.apply(sd, ref)
							}
						}

						if !pureErr && !isErrorHelperPkg(pkgPath, recvLower) && (fileHasRiverImport || sd.gateways["gw_queue"] != nil) {
							switch method {
							case "Insert", "InsertTx", "InsertMany", "InsertManyTx", "InsertManyFast", "InsertManyFastTx",
								"Enqueue", "ExecuteWorkflow", "SignalWorkflow",
								"JobInsertMany", "JobInsertFastMany", "JobInsertUniqueMany",
								"JobCompleteMany", "JobSetStateIfRunning", "JobSetStateIfRunningMany",
								"JobRescueMany", "JobCancel", "JobRetry", "JobDelete", "JobDeleteMany", "JobDeleteBefore", "JobUpdate":
								h.usesQueue = true
								addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Job / message queue enqueue", ref)
							}
						}

						if len(x.Args) >= 2 && (fileHasKafkaImport || sd.gateways["gw_kafka"] != nil) {
							if envKey, ok := scanutil.StringLit(x.Args[0]); ok && strings.Contains(strings.ToUpper(envKey), "TOPIC") {
								if defVal, ok := scanutil.StringLit(x.Args[1]); ok && scanutil.LooksLikeTopicName(defVal) {
									upperKey := strings.ToUpper(envKey)
									allTopics[defVal] = ref
									if scanutil.ContainsAny(upperKey, "CONSUME", "INPUT", "INCOMING") {
										consumeTopics[defVal] = ref
									} else {
										produceTopics[defVal] = ref
									}
								}
							}
						}
					}
					return true
				})
			}

			fileFuncs = append(fileFuncs, parsedGoFunc{
				h: h, rawName: fn.Name.Name, isExported: fn.Name.IsExported(),
				hasRecv: hasRecv, hasCtx: hasCtx, pureErr: pureErr,
				directIO: h.writesDB || h.readsDB || h.usesQueue || h.usesKafkaP || h.usesRedis,
				callees:  callees,
			})
		}

		// Propagate DB/queue/gateway effects across same-file call chains.
		funcByName := make(map[string]int, len(fileFuncs))
		for i := range fileFuncs {
			funcByName[fileFuncs[i].h.name] = i
		}
		for changed := true; changed; {
			changed = false
			for i := range fileFuncs {
				if fileFuncs[i].pureErr {
					continue
				}
				for _, cname := range fileFuncs[i].callees {
					if j, ok := funcByName[cname]; ok && j != i {
						if mergeHandlerEffects(&fileFuncs[i].h, &fileFuncs[j].h) {
							changed = true
						}
					}
				}
			}
		}

		// Track private helpers delegated from exported entrypoints (excluding Start/Stop).
		delegatedToExported := map[string]bool{}
		for i := range fileFuncs {
			if !fileFuncs[i].isExported || isLifecycleMethodName(fileFuncs[i].rawName) {
				continue
			}
			for _, cname := range fileFuncs[i].callees {
				if j, ok := funcByName[cname]; ok && !fileFuncs[j].isExported {
					delegatedToExported[cname] = true
				}
			}
		}
		for changed := true; changed; {
			changed = false
			for i := range fileFuncs {
				if !delegatedToExported[fileFuncs[i].h.name] {
					continue
				}
				for _, cname := range fileFuncs[i].callees {
					if j, ok := funcByName[cname]; ok && !fileFuncs[j].isExported && !delegatedToExported[cname] {
						delegatedToExported[cname] = true
						changed = true
					}
				}
			}
		}

		for i := range fileFuncs {
			pf := &fileFuncs[i]
			h := pf.h
			if h.kind != "" {
				sd.handlers = append(sd.handlers, h)
				continue
			}
			if pf.rawName == "main" || pf.rawName == "init" || pf.pureErr || scanutil.IsTestHelperPath(rel) ||
				(!h.writesDB && !h.readsDB && !h.usesQueue) || isLifecycleMethodName(pf.rawName) {
				continue
			}
			if !pf.isExported && (delegatedToExported[h.name] || !pf.hasRecv || !pf.hasCtx || !pf.directIO) {
				continue
			}
			fb := h
			fb.exported, fb.directIO = pf.isExported, pf.directIO
			if strings.HasSuffix(pf.rawName, "Tx") {
				if _, hasSibling := funcByName[strings.TrimSuffix(h.name, "Tx")]; hasSibling {
					fb.txOverload = true
				}
			}
			if fb.usesQueue {
				fb.kind = "queue"
			} else {
				fb.kind = "handler"
			}
			if !isNoiseAutoHandler(fb) {
				sd.fallbackHandlers = append(sd.fallbackHandlers, fb)
			}
		}
	}

	finalizeKafkaTopics(sd, nil, consumeTopics, produceTopics, allTopics, false)
}

func inspectAutoGoPkgCall(sd *autoScanData, pkgPath, method string, args []ast.Expr, ref string, h *autoHandler, consumeTopics, produceTopics, allTopics map[string]string) {
	switch {
	case (pkgPath == "database/sql" && (method == "Open" || method == "OpenDB")) ||
		(strings.HasPrefix(pkgPath, "github.com/jackc/pgx") && (method == "New" || method == "NewWithConfig" || method == "Connect")) ||
		(strings.HasPrefix(pkgPath, "gorm.io/") && (method == "Open" || method == "New")):
		gwPostgresDef.apply(sd, ref)
	case strings.HasPrefix(pkgPath, "github.com/redis/go-redis") && strings.HasPrefix(method, "New"):
		gwRedisDef.apply(sd, ref)
	case strings.HasPrefix(pkgPath, "github.com/twmb/franz-go") && (method == "ConsumeTopics" || method == "DefaultProduceTopic"):
		dst := consumeTopics
		if method == "DefaultProduceTopic" {
			dst = produceTopics
		}
		for _, arg := range args {
			if s, ok := scanutil.StringLit(arg); ok && s != "" {
				dst[s], allTopics[s] = ref, ref
			}
		}
	case pkgPath == "net/http" && (method == "Get" || method == "Post" || method == "Do"):
		gwHTTPDef.apply(sd, ref)
		h.usesHTTP = true
	}
}

func mergeHandlerEffects(dst, src *autoHandler) bool {
	changed := false
	for _, pair := range [][2]*bool{
		{&dst.readsDB, &src.readsDB},
		{&dst.writesDB, &src.writesDB},
		{&dst.usesRedis, &src.usesRedis},
		{&dst.usesQueue, &src.usesQueue},
		{&dst.usesKafkaP, &src.usesKafkaP},
		{&dst.usesHTTP, &src.usesHTTP},
	} {
		if *pair[1] && !*pair[0] {
			*pair[0] = true
			changed = true
		}
	}
	return changed
}

func finalizeKafkaTopics(sd *autoScanData, routeSeen map[string]bool, consumeTopics, produceTopics, allTopics map[string]string, excludeConsume bool) {
	if _, hasKafka := sd.gateways["gw_kafka"]; !hasKafka {
		return
	}
	if len(produceTopics) == 0 && len(allTopics) > 0 {
		for t, ref := range allTopics {
			if excludeConsume {
				if _, isConsume := consumeTopics[t]; isConsume {
					continue
				}
			}
			produceTopics[t] = ref
		}
	}
	for _, topic := range scanutil.SortedMapKeys(produceTopics) {
		sinkName := "kafka:" + topic
		addAutoSink(sd, sinkName, sinkName, "Kafka produce topic "+topic, produceTopics[topic])
	}
	if len(produceTopics) == 0 {
		addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", "")
	}
	for _, topic := range scanutil.SortedMapKeys(consumeTopics) {
		if routeSeen != nil {
			key := "KAFKA " + topic
			if routeSeen[key] {
				continue
			}
			routeSeen[key] = true
		}
		sd.routes = append(sd.routes, autoRoute{method: "KAFKA", path: topic, code: consumeTopics[topic]})
	}
}

func classifyAutoHandler(fn *ast.FuncDecl, relPath string, hasKafka bool) string {
	if fn.Name == nil || fn.Name.Name == "main" || fn.Name.Name == "init" {
		return ""
	}
	if fn.Type != nil && fn.Type.Params != nil {
		var hasW, hasR bool
		for _, field := range fn.Type.Params.List {
			ts := scanutil.ExprTypeString(field.Type)
			switch {
			case strings.HasSuffix(ts, "http.ResponseWriter"):
				hasW = true
			case strings.HasSuffix(ts, "http.Request"):
				hasR = true
			case strings.HasSuffix(ts, "gin.Context"), strings.HasSuffix(ts, "echo.Context"), strings.HasSuffix(ts, "fiber.Ctx"):
				return "http"
			case strings.HasSuffix(ts, "kgo.Record"), strings.HasSuffix(ts, "kafka.Message"), strings.HasSuffix(ts, "sarama.ConsumerMessage"):
				return "kafka"
			}
		}
		if hasW && hasR {
			return "http"
		}
	}
	lower := strings.ToLower(relPath)
	inPkg := scanutil.ContainsAny(lower, "handler", "processor", "consumer", "service", "api/")
	if inPkg && fn.Name.IsExported() && scanutil.HasAnyPrefix(fn.Name.Name, "Handle", "Process", "Consume", "StartProcessing", "Serve") {
		if hasKafka && scanutil.ContainsAny(strings.ToLower(fn.Name.Name), "event", "process") {
			return "kafka"
		}
		return "handler"
	}
	return ""
}

func isPureErrorHelperFunc(fn *ast.FuncDecl) bool {
	if (fn.Recv != nil && len(fn.Recv.List) > 0) || scanutil.FuncAcceptsContext(fn) || fn.Type == nil {
		return false
	}
	if fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			if ts := scanutil.ExprTypeString(field.Type); ts == "error" || strings.HasSuffix(ts, "Error") {
				return true
			}
		}
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) == 1 {
		if ts := scanutil.ExprTypeString(fn.Type.Results.List[0].Type); ts == "error" || strings.HasSuffix(ts, "Error") {
			return true
		}
	}
	return false
}

func isErrorHelperPkg(pkgPath, recvLower string) bool {
	return strings.HasSuffix(pkgPath, "/rivertype") || pkgPath == "errors" || pkgPath == "fmt" ||
		recvLower == "rivertype" || recvLower == "errors"
}

func isQueueWorkerEntryMethod(name string) bool {
	switch name {
	case "Insert", "InsertTx", "InsertMany", "InsertManyTx", "InsertManyFast", "InsertManyFastTx",
		"JobCancel", "JobCancelTx", "JobRetry", "JobRetryTx", "JobDelete", "JobDeleteTx",
		"JobDeleteMany", "JobDeleteManyTx", "JobSetStateIfRunning",
		"Execute", "Migrate", "MigrateTx", "Work":
		return true
	}
	return false
}

func isLifecycleMethodName(name string) bool {
	switch name {
	case "Start", "Stop", "StopAndCancel", "Stopped", "ResetSubscribeChan", "Close":
		return true
	}
	return false
}
