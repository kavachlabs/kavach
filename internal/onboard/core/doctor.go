package core

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

// CallSite records a source code location flagged or discovered by the AST doctor.
type CallSite struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Func     string `json:"func,omitempty"`
	Symbol   string `json:"symbol"`
	Category string `json:"category,omitempty"`
	Adapter  string `json:"adapter,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// HandlerSite records an HTTP/Kafka/gRPC handler or processor entrypoint.
type HandlerSite struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line,omitempty"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // http, kafka, grpc, handler
	Route   string `json:"route,omitempty"`
	Method  string `json:"method,omitempty"`
	Topic   string `json:"topic,omitempty"`
}

// DoctorReport is the output of ScanRepo / ScanRepoFS, used by `kavach doctor` and `kavach init`.
type DoctorReport struct {
	Dir                string        `json:"dir"`
	Service            string        `json:"service"`
	Language           string        `json:"language"`
	Module             string        `json:"module,omitempty"`
	Manifests          []string      `json:"manifests,omitempty"`
	FilesScanned       int           `json:"files_scanned"`
	DurationMS         float64       `json:"duration_ms"`
	RecommendedMode    string        `json:"recommended_mode"` // "driver" or "scoped"
	Drivers            []Driver      `json:"drivers"`
	InitSites          []CallSite    `json:"init_sites"`
	ClockCalls         []CallSite    `json:"clock_calls"`
	RandCalls          []CallSite    `json:"rand_calls"`
	DetachedContexts   []CallSite    `json:"detached_contexts"`
	ConcurrencyHazards []CallSite    `json:"concurrency_hazards"`
	Handlers           []HandlerSite `json:"handlers"`
	Topics             []string      `json:"topics,omitempty"`
	Routes             []string      `json:"routes,omitempty"`
	SuggestedSnippet   string        `json:"suggested_snippet"`
	Warnings           []string      `json:"warnings,omitempty"`
}

type driverInitMatcher struct {
	pkgPrefixes []string
	funcs       map[string]bool
	driver      string
	adapter     string
}

var goDriverInitMatchers = []driverInitMatcher{
	{[]string{"github.com/jackc/pgx/v5/pgxpool", "github.com/jackc/pgx/v5/stdlib", "github.com/jackc/pgx/v5", "github.com/jackc/pgx"}, map[string]bool{"New": true, "NewWithConfig": true, "Connect": true, "ConnectConfig": true, "OpenDBFromPool": true, "OpenDB": true}, "pgx/v5", "kavachpgx"},
	{[]string{"database/sql"}, map[string]bool{"Open": true, "OpenDB": true}, "database/sql", "kavachpgx"},
	{[]string{"gorm.io/gorm", "gorm.io/driver/postgres"}, map[string]bool{"Open": true, "New": true}, "gorm", "kavachpgx"},
	{[]string{"github.com/redis/go-redis/v9", "github.com/redis/go-redis", "github.com/go-redis/redis"}, map[string]bool{"NewClient": true, "NewUniversalClient": true, "NewClusterClient": true, "NewFailoverClient": true, "NewRing": true, "ParseURL": true}, "go-redis/v9", "kavachredis"},
	{[]string{"github.com/twmb/franz-go/pkg/kgo"}, map[string]bool{"NewClient": true}, "franz-go", "kavachkgo"},
	{[]string{"github.com/segmentio/kafka-go"}, map[string]bool{"NewReader": true, "NewWriter": true, "DialLeader": true}, "kafka-go", "kavachkgo"},
	{[]string{"github.com/IBM/sarama", "github.com/Shopify/sarama"}, map[string]bool{"NewSyncProducer": true, "NewAsyncProducer": true, "NewConsumerGroup": true, "NewClient": true}, "sarama", "kavachkgo"},
	{[]string{"net/http"}, map[string]bool{"ListenAndServe": true, "ListenAndServeTLS": true, "NewServeMux": true, "HandleFunc": true, "Handle": true}, "net/http", "kavachhttp"},
	{[]string{"github.com/gin-gonic/gin"}, map[string]bool{"Default": true, "New": true}, "gin", "kavachhttp"},
	{[]string{"github.com/go-chi/chi"}, map[string]bool{"NewRouter": true, "NewMux": true}, "chi", "kavachhttp"},
	{[]string{"github.com/labstack/echo"}, map[string]bool{"New": true}, "echo", "kavachhttp"},
	{[]string{"google.golang.org/grpc"}, map[string]bool{"NewServer": true, "NewClient": true, "Dial": true, "DialContext": true}, "grpc", "kavachgrpc"},
}

var (
	bareTimeFuncs   = map[string]bool{"Now": true, "Since": true, "Until": true}
	mathRandFuncs   = map[string]bool{"Int": true, "Intn": true, "IntN": true, "Int31": true, "Int31n": true, "Int63": true, "Int63n": true, "Uint32": true, "Uint64": true, "Float32": true, "Float64": true, "NormFloat64": true, "ExpFloat64": true, "Read": true, "Perm": true, "Shuffle": true, "New": true, "NewSource": true}
	cryptoRandFuncs = map[string]bool{"Read": true, "Int": true, "Prime": true}
	uuidRandFuncs   = map[string]bool{"New": true, "NewString": true, "NewRandom": true, "NewV4": true, "NewV7": true, "NewV1": true, "NewUUID": true}
)

var routeRegisterMethods = map[string]string{
	"HandleFunc": "ANY", "Handle": "ANY",
	"GET": "GET", "Get": "GET",
	"POST": "POST", "Post": "POST",
	"PUT": "PUT", "Put": "PUT",
	"DELETE": "DELETE", "Delete": "DELETE",
	"PATCH": "PATCH", "Patch": "PATCH",
}

// ScanRepo performs manifest detection and fast Go/TS AST static analysis on dir.
func ScanRepo(dir string) (*DoctorReport, error) {
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return ScanRepoFS(os.DirFS(absDir), absDir)
}

type scanRepoOptions struct {
	summaryOnly bool
	skipGo      bool
	skipTS      bool
}

// ScanRepoFS performs manifest detection and fast Go/TS AST static analysis
// over fsys, tagging the resulting report Dir with rootLabel.
func ScanRepoFS(fsys fs.FS, rootLabel string) (*DoctorReport, error) {
	return scanRepoFS(fsys, rootLabel, nil, scanRepoOptions{})
}

func scanRepoFS(fsys fs.FS, rootLabel string, det *Detection, opts scanRepoOptions) (*DoctorReport, error) {
	start := time.Now()
	if det == nil {
		var err error
		det, err = DetectRepoFS(fsys, rootLabel)
		if err != nil {
			return nil, err
		}
	}

	rep := &DoctorReport{
		Dir:                det.Dir,
		Service:            det.Service,
		Language:           det.Language,
		Module:             det.Module,
		Manifests:          det.Manifests,
		Drivers:            []Driver{},
		InitSites:          []CallSite{},
		ClockCalls:         []CallSite{},
		RandCalls:          []CallSite{},
		DetachedContexts:   []CallSite{},
		ConcurrencyHazards: []CallSite{},
		Handlers:           []HandlerSite{},
	}

	seenDrivers := map[string]Driver{}
	for _, d := range det.Drivers {
		mergeDriver(seenDrivers, d)
	}

	topicSet := map[string]bool{}
	routeSet := map[string]bool{}
	var goFiles, tsFiles []string

	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == "." {
				return walkErr
			}
			return nil
		}
		if d.IsDir() {
			if p != "." && scanutil.ShouldSkipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !opts.skipGo && strings.HasSuffix(name, ".go") && !scanutil.IsGoTestHelperFile(name) {
			goFiles = append(goFiles, p)
		} else if !opts.skipTS && scanutil.IsTSSourceFile(name) {
			tsFiles = append(tsFiles, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(goFiles)
	sort.Strings(tsFiles)

	if len(goFiles) > 0 && rep.Language == LangUnknown {
		rep.Language = LangGo
	}

	// Group .go files by package directory so AST memory is released per package.
	byPkg := make(map[string][]string)
	for _, rel := range goFiles {
		pkgDir := path.Dir(rel)
		byPkg[pkgDir] = append(byPkg[pkgDir], rel)
	}
	seenHazards := make(map[string]bool)
	for _, pkgDir := range scanutil.SortedMapKeys(byPkg) {
		scanAndLintGoPackage(fsys, byPkg[pkgDir], seenDrivers, rep, topicSet, routeSet, seenHazards, opts.summaryOnly)
	}

	if err := scanTSFilesFS(fsys, tsFiles, seenDrivers, rep, topicSet, routeSet, opts.summaryOnly); err != nil {
		return nil, err
	}

	rep.Drivers = sortedDrivers(seenDrivers)
	rep.Topics = scanutil.SortedMapKeys(topicSet)
	rep.Routes = scanutil.SortedMapKeys(routeSet)
	if !opts.summaryOnly {
		sortCallSites(rep.InitSites)
		sortCallSites(rep.ClockCalls)
		sortCallSites(rep.RandCalls)
		sortCallSites(rep.DetachedContexts)
		sortCallSites(rep.ConcurrencyHazards)
	}
	sort.Slice(rep.Handlers, func(i, j int) bool {
		if rep.Handlers[i].File != rep.Handlers[j].File {
			return rep.Handlers[i].File < rep.Handlers[j].File
		}
		return rep.Handlers[i].Line < rep.Handlers[j].Line
	})

	if len(rep.Drivers) > 0 {
		rep.RecommendedMode = "driver"
	} else {
		rep.RecommendedMode = "scoped"
	}
	if !opts.summaryOnly {
		rep.SuggestedSnippet = BuildSuggestedSnippet(rep)
	}
	rep.DurationMS = float64(time.Since(start).Microseconds()) / 1000.0
	return rep, nil
}

func scanAndLintGoPackage(
	fsys fs.FS,
	pkgFiles []string,
	seenDrivers map[string]Driver,
	rep *DoctorReport,
	topicSet, routeSet, seenHazards map[string]bool,
	summaryOnly bool,
) {
	fset := token.NewFileSet()
	var parsedPkg []parsedGoFile
	if !summaryOnly {
		parsedPkg = make([]parsedGoFile, 0, len(pkgFiles))
	}
	for _, rel := range pkgFiles {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped unreadable Go file %s: %v", rel, err))
			continue
		}
		if scanutil.IsGeneratedGoBytes(raw) {
			continue
		}
		file, parseErr := parser.ParseFile(fset, rel, raw, 0)
		if parseErr != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped unparseable Go file %s: %v", rel, parseErr))
			continue
		}
		rep.FilesScanned++
		scanGoFile(fset, file, rel, seenDrivers, rep, topicSet, routeSet, summaryOnly)
		if !summaryOnly {
			parsedPkg = append(parsedPkg, parsedGoFile{fset: fset, file: file, relPath: rel})
		}
	}
	if !summaryOnly {
		lintGoPackageConcurrency(parsedPkg, rep, seenHazards)
	}
}

func scanGoFile(
	fset *token.FileSet,
	file *ast.File,
	relPath string,
	seenDrivers map[string]Driver,
	rep *DoctorReport,
	topicSet, routeSet map[string]bool,
	summaryOnly bool,
) {
	imports, rawPaths := scanutil.ParseGoImports(file)
	for _, pkgPath := range rawPaths {
		if d, ok := goStdlibDrivers[pkgPath]; ok {
			mergeDriver(seenDrivers, d)
		} else if d, ok := matchGoDriver(pkgPath, "", "ast"); ok {
			mergeDriver(seenDrivers, d)
		}
	}

	fileInHandlerPkg := pathLooksLikeHandler(relPath)
	hasStateful := hasStatefulDriverMap(seenDrivers)

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		fnName := scanutil.FormatFuncName(fn)
		fnLine := fset.Position(fn.Pos()).Line
		fnEnd := fset.Position(fn.End()).Line

		kind := classifyHandlerFunc(fn, imports, fileInHandlerPkg)
		if kind == "" {
			kind = classifyContextQueueOrDBHandler(fn, relPath, hasStateful)
		}
		if kind != "" {
			appendHandler(rep, HandlerSite{
				File: relPath, Line: fnLine, EndLine: fnEnd, Name: fnName, Kind: kind,
			})
		}

		if fn.Body == nil {
			continue
		}
		if summaryOnly {
			walkFuncBodySummary(fn.Body, relPath, imports, rep, fset, routeSet)
			continue
		}
		isHandlerContext := fn.Name.Name != "main" && fn.Name.Name != "init" && !isTestHandlerSymbol(fnName) &&
			(scanutil.FuncAcceptsContext(fn) || classifyHandlerFunc(fn, imports, fileInHandlerPkg) != "" || fileInHandlerPkg)
		walkFuncBody(fset, fn.Body, fnName, relPath, imports, isHandlerContext, 0, rep, topicSet, routeSet)
	}
}

func recordRouteAndGRPCRegister(
	sel *ast.SelectorExpr,
	call *ast.CallExpr,
	line int,
	relPath string,
	imports map[string]string,
	rep *DoctorReport,
	routeSet map[string]bool,
) {
	method := sel.Sel.Name
	if id, ok := sel.X.(*ast.Ident); ok && imports[id.Name] == "net/http" && (method == "HandleFunc" || method == "Handle") && len(call.Args) >= 1 {
		if pattern, ok := scanutil.StringLit(call.Args[0]); ok && strings.HasPrefix(pattern, "/") {
			if appendHandler(rep, HandlerSite{
				File: relPath, Line: line, Name: scanutil.HandlerArgName(call.Args, pattern),
				Kind: "http", Route: pattern, Method: "ANY",
			}) {
				routeSet["ANY "+pattern] = true
			}
			return
		}
	}
	if httpMethod, ok := routeRegisterMethods[method]; ok && len(call.Args) >= 2 {
		if id, isIdent := sel.X.(*ast.Ident); isIdent && id.Name == "http" {
			return
		}
		if pattern, ok := scanutil.StringLit(call.Args[0]); ok && strings.HasPrefix(pattern, "/") {
			if appendHandler(rep, HandlerSite{
				File: relPath, Line: line, Name: scanutil.HandlerArgName(call.Args, pattern),
				Kind: "http", Route: pattern, Method: httpMethod,
			}) {
				routeSet[httpMethod+" "+pattern] = true
			}
		}
	}
	if strings.HasPrefix(method, "Register") && strings.HasSuffix(method, "Server") && len(call.Args) >= 2 {
		appendHandler(rep, HandlerSite{File: relPath, Line: line, Name: method, Kind: "grpc"})
	}
}

func walkFuncBodySummary(
	node ast.Node,
	relPath string,
	imports map[string]string,
	rep *DoctorReport,
	fset *token.FileSet,
	routeSet map[string]bool,
) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				recordRouteAndGRPCRegister(sel, call, fset.Position(call.Pos()).Line, relPath, imports, rep, routeSet)
			}
		}
		return true
	})
}

func walkFuncBody(
	fset *token.FileSet,
	node ast.Node,
	fnName, relPath string,
	imports map[string]string,
	isHandlerContext bool,
	goroutineDepth int,
	rep *DoctorReport,
	topicSet, routeSet map[string]bool,
) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.GoStmt:
			walkFuncBody(fset, x.Call, fnName, relPath, imports, isHandlerContext, goroutineDepth+1, rep, topicSet, routeSet)
			return false

		case *ast.CompositeLit:
			if sel, ok := x.Type.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok {
					pkg := imports[id.Name]
					if pkg == "net/http" && sel.Sel.Name == "Server" {
						rep.InitSites = append(rep.InitSites, CallSite{
							File: relPath, Line: fset.Position(x.Pos()).Line, Func: fnName,
							Symbol: "http.Server", Category: "net/http", Adapter: "kavachhttp",
							Detail: "Wrap Handler with kavachhttp.Wrap(kv, handler)",
						})
					} else if strings.HasPrefix(pkg, "github.com/twmb/franz-go") && sel.Sel.Name == "Record" {
						if topic := scanutil.StructStringField(x, "Topic"); topic != "" {
							topicSet[topic] = true
						}
					}
				}
			}

		case *ast.CallExpr:
			line := fset.Position(x.Pos()).Line
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				method := sel.Sel.Name
				if id, ok := sel.X.(*ast.Ident); ok {
					if pkgPath := imports[id.Name]; pkgPath != "" {
						inspectPkgCall(pkgPath, id.Name, method, x, line, fnName, relPath, isHandlerContext, goroutineDepth, rep, topicSet)
					}
				}
				recordRouteAndGRPCRegister(sel, x, line, relPath, imports, rep, routeSet)
				if len(x.Args) >= 2 {
					if key, ok := scanutil.StringLit(x.Args[0]); ok && strings.Contains(strings.ToUpper(key), "TOPIC") {
						if def, ok := scanutil.StringLit(x.Args[1]); ok && scanutil.LooksLikeTopicName(def) {
							topicSet[def] = true
						}
					}
				}
			}
		}
		return true
	})
}

func inspectPkgCall(
	pkgPath, pkgAlias, method string,
	call *ast.CallExpr,
	line int,
	fnName, relPath string,
	isHandlerContext bool,
	goroutineDepth int,
	rep *DoctorReport,
	topicSet map[string]bool,
) {
	// 1. Driver initialization sites.
	for _, m := range goDriverInitMatchers {
		if m.funcs[method] && scanutil.MatchAnyPrefix(pkgPath, m.pkgPrefixes) {
			rep.InitSites = append(rep.InitSites, CallSite{
				File: relPath, Line: line, Func: fnName,
				Symbol: pkgAlias + "." + method, Category: m.driver, Adapter: m.adapter,
			})
			break
		}
	}

	// 2. Bare clock reads.
	if pkgPath == "time" && bareTimeFuncs[method] {
		rep.ClockCalls = append(rep.ClockCalls, CallSite{
			File: relPath, Line: line, Func: fnName, Symbol: "time." + method, Category: "clock",
			Detail: "Replace with kv.Now(ctx) or run with clock interposer",
		})
	}

	// 3. Bare random / UUID generation.
	switch {
	case (pkgPath == "math/rand" || pkgPath == "math/rand/v2") && mathRandFuncs[method]:
		rep.RandCalls = append(rep.RandCalls, CallSite{
			File: relPath, Line: line, Func: fnName, Symbol: pkgPath + "." + method, Category: "rand",
			Detail: "Use kv.Rand(ctx) for deterministic replay",
		})
	case pkgPath == "crypto/rand" && cryptoRandFuncs[method]:
		rep.RandCalls = append(rep.RandCalls, CallSite{
			File: relPath, Line: line, Func: fnName, Symbol: "crypto/rand." + method, Category: "rand",
			Detail: "Use kv.Rand(ctx) for deterministic replay",
		})
	case (strings.HasPrefix(pkgPath, "github.com/google/uuid") || strings.HasPrefix(pkgPath, "github.com/gofrs/uuid")) && uuidRandFuncs[method]:
		rep.RandCalls = append(rep.RandCalls, CallSite{
			File: relPath, Line: line, Func: fnName, Symbol: "uuid." + method, Category: "uuid",
			Detail: "Seed or generate via kv.Rand(ctx) for deterministic replay",
		})
	}

	// 4. Detached context.Background() / context.TODO() inside handlers or goroutines.
	if pkgPath == "context" && (method == "Background" || method == "TODO") && (goroutineDepth > 0 || isHandlerContext) {
		reason := "inside handler/processor"
		if goroutineDepth > 0 {
			reason = "inside goroutine"
		}
		rep.DetachedContexts = append(rep.DetachedContexts, CallSite{
			File: relPath, Line: line, Func: fnName, Symbol: "context." + method, Category: "context",
			Detail: "Detached context " + reason + " drops Kavach step propagation; pass caller ctx",
		})
	}

	// 5. Kafka topic option literals (franz-go).
	if strings.HasPrefix(pkgPath, "github.com/twmb/franz-go/pkg/kgo") && (method == "ConsumeTopics" || method == "DefaultProduceTopic") {
		for _, arg := range call.Args {
			if s, ok := scanutil.StringLit(arg); ok && s != "" {
				topicSet[s] = true
			}
		}
	}
}

func isTestHandlerSymbol(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower != "" && scanutil.ContainsAny(lower, "testhandler", "mockhandler", "fakehandler", "slogtest")
}

func appendHandler(rep *DoctorReport, h HandlerSite) bool {
	if isTestHandlerSymbol(h.Name) || isTestHandlerSymbol(h.Route) ||
		scanutil.IsGoTestHelperFile(path.Base(h.File)) || scanutil.PathHasTestHelperDir(h.File) {
		return false
	}
	rep.Handlers = append(rep.Handlers, h)
	return true
}

func hasGoKafkaImport(imports map[string]string) bool {
	for _, p := range imports {
		if scanutil.IsGoKafkaImportPath(p) {
			return true
		}
	}
	return false
}

func hasStatefulDriverMap(seen map[string]Driver) bool {
	for _, d := range seen {
		if IsStatefulDriver(d) {
			return true
		}
	}
	return false
}

func isErrorHelperFile(relPath string) bool {
	base := strings.ToLower(path.Base(relPath))
	return base == "error.go" || base == "errors.go"
}

func isReadOnlyOrLifecycleHelperName(name string) bool {
	if name == "String" {
		return true
	}
	return scanutil.HasAnyPrefix(name,
		"Get", "List", "Find", "Fetch", "Read", "Load", "Lookup", "Existing",
		"Check", "Validate", "Verify", "Is", "Has", "Can", "Should",
		"Stop", "Close", "Shutdown", "Wait", "Subscribe", "Unsubscribe", "Watch",
		"Register", "New", "With", "Set", "Remove", "Logger", "Config", "Stats", "Request",
	)
}

func isQueueOrDBHandlerName(name string) bool {
	switch name {
	case "Work", "Execute", "Migrate", "MigrateTx",
		"Insert", "InsertTx", "InsertMany", "InsertManyTx", "InsertManyFast", "InsertManyFastTx",
		"JobCancel", "JobCancelTx", "JobDelete", "JobDeleteTx", "JobDeleteMany", "JobDeleteManyTx",
		"JobRetry", "JobRetryTx", "JobUpdate", "JobUpdateTx",
		"JobSetStateIfRunning", "JobSetStateIfRunningMany", "JobRescueMany", "JobInsertFastMany", "JobCompleteMany":
		return true
	}
	return scanutil.HasAnyPrefix(name, "Handle", "Process", "Consume", "Enqueue", "Dispatch", "Complete", "Rescue")
}

func hasCallInFuncBody(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.CallExpr); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

func funcBodyTouchesQueueOrDB(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "Exec", "ExecContext", "Query", "QueryContext", "QueryRow", "QueryRowContext",
			"Begin", "BeginTx", "Commit", "Create", "Save", "Update", "Updates", "Delete",
			"Insert", "InsertTx", "InsertMany", "InsertManyTx", "Enqueue", "Publish", "Produce", "ProduceSync",
			"JobSetStateIfRunning", "JobSetStateIfRunningMany", "JobInsertFastMany", "JobRescueMany",
			"JobCancel", "JobRetry", "JobDelete", "JobUpdate", "Migrate", "Execute", "Work",
			"insertMany", "insertManyFast", "jobCancel", "jobDelete", "jobDeleteMany", "jobRetry", "jobUpdate",
			"migrateUp", "migrateDown", "rescueMany", "handleBatch", "execute":
			found = true
			return false
		}
		return true
	})
	return found
}

func classifyContextQueueOrDBHandler(fn *ast.FuncDecl, relPath string, hasStateful bool) string {
	if fn.Name == nil || !fn.Name.IsExported() || fn.Name.Name == "main" || fn.Name.Name == "init" || fn.Body == nil {
		return ""
	}
	if isErrorHelperFile(relPath) || isTestHandlerSymbol(scanutil.FormatFuncName(fn)) ||
		!scanutil.FuncAcceptsContext(fn) || isReadOnlyOrLifecycleHelperName(fn.Name.Name) {
		return ""
	}
	hasRecv := fn.Recv != nil && len(fn.Recv.List) > 0
	if !hasRecv && !isQueueOrDBHandlerName(fn.Name.Name) {
		return ""
	}
	if !hasCallInFuncBody(fn.Body) {
		return ""
	}
	if isQueueOrDBHandlerName(fn.Name.Name) || (hasStateful && hasRecv && funcBodyTouchesQueueOrDB(fn.Body)) {
		return "handler"
	}
	return ""
}

func classifyHandlerFunc(fn *ast.FuncDecl, imports map[string]string, inHandlerPkg bool) string {
	if fn.Name == nil || fn.Name.Name == "main" || fn.Name.Name == "init" || isTestHandlerSymbol(scanutil.FormatFuncName(fn)) {
		return ""
	}
	if fn.Type != nil && fn.Type.Params != nil {
		var hasRespWriter, hasHTTPReq bool
		for _, field := range fn.Type.Params.List {
			ts := scanutil.ExprTypeString(field.Type)
			switch {
			case strings.HasSuffix(ts, "http.ResponseWriter"):
				hasRespWriter = true
			case strings.HasSuffix(ts, "http.Request"):
				hasHTTPReq = true
			case strings.HasSuffix(ts, "gin.Context"), strings.HasSuffix(ts, "echo.Context"):
				return "http"
			case strings.HasSuffix(ts, "kgo.Record"), strings.HasSuffix(ts, "kafka.Message"), strings.HasSuffix(ts, "sarama.ConsumerMessage"):
				return "kafka"
			}
		}
		if hasRespWriter && hasHTTPReq {
			return "http"
		}
	}
	name := fn.Name.Name
	if inHandlerPkg && fn.Name.IsExported() && scanutil.HasAnyPrefix(name, "Handle", "Process", "Consume", "StartProcessing", "Serve") {
		if hasGoKafkaImport(imports) && scanutil.ContainsAny(strings.ToLower(name), "event", "consume", "process") {
			return "kafka"
		}
		return "handler"
	}
	return ""
}

func pathLooksLikeHandler(relPath string) bool {
	return scanutil.ContainsAny(strings.ToLower(relPath),
		"handler", "processor", "consumer", "worker", "api/", "http/", "service", "controller", "server")
}

func sortCallSites(sites []CallSite) {
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].File != sites[j].File {
			return sites[i].File < sites[j].File
		}
		if sites[i].Line != sites[j].Line {
			return sites[i].Line < sites[j].Line
		}
		return sites[i].Symbol < sites[j].Symbol
	})
}

// BuildSuggestedSnippet renders a starter 6-line SDK wrap snippet for rep.
func BuildSuggestedSnippet(rep *DoctorReport) string {
	switch rep.Language {
	case LangTypeScript:
		return buildTypeScriptSnippet(rep)
	case LangRust:
		return fmt.Sprintf("// Rust adapter pack (Phase 4) or scoped host protocol:\n// See https://github.com/kavachlabs/kavach/blob/main/sdk/rust/README.md\n// Service: %s", rep.Service)
	case LangPython:
		return fmt.Sprintf("# Python scoped host protocol:\n# See https://github.com/kavachlabs/kavach/blob/main/INTEGRATING.md\n# Service: %s", rep.Service)
	case LangRuby:
		return fmt.Sprintf("# Ruby scoped host protocol:\n# See https://github.com/kavachlabs/kavach/blob/main/INTEGRATING.md\n# Service: %s", rep.Service)
	}

	supportedGo := map[string]bool{
		"kavachhttp": true, "kavachkgo": true, "kavachpgx": true, "kavachredis": true, "kavachgrpc": true,
	}
	adapters := map[string]bool{}
	for _, d := range rep.Drivers {
		if d.Language == LangGo && supportedGo[d.Adapter] {
			adapters[d.Adapter] = true
		}
	}

	if len(adapters) == 0 {
		return fmt.Sprintf(`kv := kavach.Init(kavach.Config{
    Service: %q,
    PII:     kavach.ScrubStandard,
})
defer kv.Close()
// No supported I/O drivers detected — run 'kavach init --mode scoped' or wrap your handler with kv.ServeOrReplay(runner).`, rep.Service)
	}

	imports := []string{`    "github.com/kavachlabs/kavach-go"`}
	for _, a := range []string{"kavachhttp", "kavachkgo", "kavachpgx", "kavachredis", "kavachgrpc"} {
		if adapters[a] {
			imports = append(imports, fmt.Sprintf(`    "github.com/kavachlabs/kavach-go/adapters/%s"`, a))
		}
	}

	var wraps []string
	if adapters["kavachpgx"] {
		switch {
		case hasDriver(rep.Drivers, "gorm"):
			wraps = append(wraps, `sqlDB := kavachpgx.OpenDB(kv, "pgx", dsn) // pass to gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}))`)
		case hasDriver(rep.Drivers, "database/sql") && !hasDriver(rep.Drivers, "pgx/v5"):
			wraps = append(wraps, `sqlDB := kavachpgx.OpenDB(kv, "postgres", dsn)`)
		default:
			wraps = append(wraps, `pool := kavachpgx.Wrap(kv, rawPgxPool)`)
		}
	}
	for _, w := range [][2]string{
		{"kavachredis", `rdb := kavachredis.Wrap(kv, rawRedisClient)`},
		{"kavachkgo", `kafka := kavachkgo.Wrap(kv, rawKafkaClient)`},
		{"kavachhttp", `mux := kavachhttp.Wrap(kv, appRouter)`},
		{"kavachgrpc", `grpcSrv := grpc.NewServer(grpc.UnaryInterceptor(kavachgrpc.UnaryServerInterceptor(kv)))`},
	} {
		if adapters[w[0]] {
			wraps = append(wraps, w[1])
		}
	}

	serveTarget := "handler"
	if adapters["kavachhttp"] {
		serveTarget = "mux"
	} else if adapters["kavachkgo"] {
		serveTarget = "kafka"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "import (\n%s\n)\n\n", strings.Join(imports, "\n"))
	fmt.Fprintf(&b, "kv := kavach.Init(kavach.Config{\n    Service: %q,\n    PII:     kavach.ScrubStandard,\n})\ndefer kv.Close()\n\n", rep.Service)
	fmt.Fprintf(&b, "// 1-line driver wraps at client initialization — zero business-logic edits:\n%s\n\nkv.ServeOrReplay(%s)", strings.Join(wraps, "\n"), serveTarget)
	return b.String()
}

func hasDriver(drivers []Driver, name string) bool {
	for _, d := range drivers {
		if d.Name == name {
			return true
		}
	}
	return false
}
