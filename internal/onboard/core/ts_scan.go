package core

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

var (
	reTSImportFrom = regexp.MustCompile(`(?m)\b(?:import|export)\b[^;\n]*?\bfrom\s*['"]([^'"]+)['"]`)
	reTSRequire    = regexp.MustCompile(`\brequire\s*\(\s*['"]([^'"]+)['"]\s*\)`)

	// Express / Fastify / Hono route registration: app.post('/v1/orders', handler)
	reTSRouteReg = regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.(get|post|put|patch|delete|all|route)\s*\(\s*['"](/[^'"]*)['"](?:\s*,\s*([A-Za-z_$][\w$.]*))?`)

	// Next.js App Router & Pages Router handlers.
	reTSNextAppHandler  = regexp.MustCompile(`\bexport\s+(?:async\s+)?function\s+(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\b`)
	reTSNextAppConst    = regexp.MustCompile(`\bexport\s+const\s+(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s*=`)
	reTSNextPagesExport = regexp.MustCompile(`\bexport\s+default\s+(?:async\s+)?function(?:\s+([A-Za-z_$][\w$]*))?`)

	// KafkaJS subscribe/send/run handlers and topics.
	reTSKafkaRun       = regexp.MustCompile(`\b(?:eachMessage|eachBatch)\s*[:(]`)
	reTSKafkaTopicProp = regexp.MustCompile(`\btopic\s*:\s*['"]([A-Za-z0-9._-]+)['"]`)
	reTSKafkaTopicsArr = regexp.MustCompile(`\btopics\s*:\s*\[([^\]]+)\]`)
	reTSStringLiteral  = regexp.MustCompile(`['"]([A-Za-z0-9._-]+)['"]`)
	reTSEnvTopicDef    = regexp.MustCompile(`process\.env\.[A-Z0-9_]*TOPIC[A-Z0-9_]*\s*(?:\?\?|\|\|)\s*['"]([A-Za-z0-9._-]+)['"]`)

	// Function context tracking for reporting enclosing function names.
	reTSFuncDecl  = regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s+([A-Za-z_$][\w$]*)`)
	reTSArrowDecl = regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*(?:async\s+)?\(`)
	reTSMethodDec = regexp.MustCompile(`^\s*(?:public\s+|private\s+|protected\s+)?(?:async\s+)?([A-Za-z_$][\w$]*)\s*\([^)]*\)\s*(?::[^{]+)?\{`)
)

type tsInitSpec struct {
	importKey   string   // key in imported flags map
	fallbackSub string   // optional line substring that enables matching even without import
	fastSub     []string // optional quick line pre-filter substrings (any)
	re          *regexp.Regexp
	symbol      string
	category    string
	adapter     string
}

var tsInitSpecs = []tsInitSpec{
	{importKey: "pg", fallbackSub: "pg.Pool", re: regexp.MustCompile(`\b(?:new\s+(?:pg\.)?Pool|wrapPool|createReplayPool)\s*\(`), symbol: "new Pool", category: "pg", adapter: "@kavachlabs/pg"},
	{importKey: "pg", fallbackSub: "pg.Client", re: regexp.MustCompile(`\b(?:new\s+(?:pg\.)?Client|wrapClient)\s*\(`), symbol: "new Client", category: "pg", adapter: "@kavachlabs/pg"},
	{importKey: "prisma", fallbackSub: "PrismaClient", re: regexp.MustCompile(`\bnew\s+PrismaClient\s*\(`), symbol: "new PrismaClient", category: "prisma", adapter: "@kavachlabs/pg"},
	{importKey: "drizzle", fastSub: []string{"drizzle"}, re: regexp.MustCompile(`\bdrizzle\s*\(`), symbol: "drizzle", category: "drizzle-orm", adapter: "@kavachlabs/pg"},
	{importKey: "ioredis", fallbackSub: "IORedis", re: regexp.MustCompile(`\b(?:new\s+(?:Redis|IORedis|Cluster)|wrapRedis|createReplayRedis)\s*\(`), symbol: "new Redis", category: "ioredis", adapter: "@kavachlabs/ioredis"},
	{importKey: "redis", fastSub: []string{"createClient"}, re: regexp.MustCompile(`\bcreateClient\s*\(`), symbol: "redis.createClient", category: "redis", adapter: "@kavachlabs/ioredis"},
	{importKey: "kafkajs", fallbackSub: "new Kafka", re: regexp.MustCompile(`\b(?:new\s+Kafka|wrapKafka|createReplayKafka)\s*\(`), symbol: "new Kafka", category: "kafkajs", adapter: "@kavachlabs/kafkajs"},
	{importKey: "kafkajs", fastSub: []string{"producer"}, re: regexp.MustCompile(`\.[ \t]*producer\s*\(`), symbol: "kafka.producer", category: "kafkajs", adapter: "@kavachlabs/kafkajs"},
	{importKey: "kafkajs", fastSub: []string{"consumer"}, re: regexp.MustCompile(`\.[ \t]*consumer\s*\(`), symbol: "kafka.consumer", category: "kafkajs", adapter: "@kavachlabs/kafkajs"},
	{importKey: "express", fastSub: []string{"express"}, re: regexp.MustCompile(`\bexpress\s*\(\s*\)`), symbol: "express()", category: "express", adapter: "@kavachlabs/http"},
	{importKey: "fastify", fastSub: []string{"fastify", "Fastify"}, re: regexp.MustCompile(`\b[Ff]astify\s*\(`), symbol: "fastify()", category: "fastify", adapter: "@kavachlabs/http"},
	{importKey: "hono", fallbackSub: "new Hono", re: regexp.MustCompile(`\bnew\s+Hono\s*\(`), symbol: "new Hono()", category: "hono", adapter: "@kavachlabs/http"},
	{importKey: "http", fastSub: []string{"createServer", "wrapHandler"}, re: regexp.MustCompile(`\b(?:(?:http\.)?createServer|wrapHandler)\s*\(`), symbol: "http.createServer", category: "node:http", adapter: "@kavachlabs/http"},
}

type tsCallSpec struct {
	fastSub     string
	requireFlag string // optional flag in imported flags map
	fallbackSub string // optional substring bypassing requireFlag
	re          *regexp.Regexp
	symbol      string
	category    string
	detail      string
}

var tsClockSpecs = []tsCallSpec{
	{fastSub: "Date.now", re: regexp.MustCompile(`\bDate\.now\s*\(\s*\)`), symbol: "Date.now()", category: "clock", detail: "Replace with kv.now().getTime() for deterministic replay"},
	{fastSub: "Date", re: regexp.MustCompile(`\bnew\s+Date\s*\(\s*\)`), symbol: "new Date()", category: "clock", detail: "Replace with kv.now() for deterministic replay"},
	{fastSub: "performance.now", re: regexp.MustCompile(`\bperformance\.now\s*\(\s*\)`), symbol: "performance.now()", category: "clock", detail: "Replace with kv.now() for deterministic replay"},
}

var tsRandSpecs = []tsCallSpec{
	{fastSub: "Math.random", re: regexp.MustCompile(`\bMath\.random\s*\(\s*\)`), symbol: "Math.random()", category: "rand", detail: "Replace with kv.rand() for deterministic replay"},
	{fastSub: "randomUUID", re: regexp.MustCompile(`\b(?:crypto\.)?randomUUID\s*\(\s*\)`), symbol: "crypto.randomUUID()", category: "uuid", detail: "Generate via kv.rand() for deterministic replay"},
	{fastSub: "randomBytes", requireFlag: "crypto", fallbackSub: "crypto.randomBytes", re: regexp.MustCompile(`\b(?:crypto\.)?randomBytes\s*\(`), symbol: "crypto.randomBytes()", category: "rand", detail: "Replace with kv.rand() for deterministic replay"},
}

func scanTSFilesFS(
	fsys fs.FS,
	files []string,
	seenDrivers map[string]Driver,
	rep *DoctorReport,
	topicSet, routeSet map[string]bool,
	summaryOnly bool,
) error {
	if len(files) == 0 {
		return nil
	}
	if rep.Language == LangUnknown {
		rep.Language = LangTypeScript
	}
	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		rep.FilesScanned++
		scanTSFile(string(raw), rel, seenDrivers, rep, topicSet, routeSet, summaryOnly)
	}
	return nil
}

func scanTSFile(
	src, relPath string,
	seenDrivers map[string]Driver,
	rep *DoctorReport,
	topicSet, routeSet map[string]bool,
	summaryOnly bool,
) {
	cleaned := scanutil.StripCStyleCommentsPreserveLines(src)

	imported := map[string]bool{}
	if strings.Contains(cleaned, "from") {
		for _, m := range reTSImportFrom.FindAllStringSubmatch(cleaned, -1) {
			registerTSImport(m[1], imported, seenDrivers)
		}
	}
	if strings.Contains(cleaned, "require") {
		for _, m := range reTSRequire.FindAllStringSubmatch(cleaned, -1) {
			registerTSImport(m[1], imported, seenDrivers)
		}
	}

	flags := map[string]bool{
		"pg":      imported["pg"] || imported["@kavachlabs/pg"],
		"prisma":  imported["@prisma/client"] || imported["prisma"],
		"drizzle": hasPrefixKey(imported, "drizzle-orm"),
		"ioredis": imported["ioredis"] || imported["@kavachlabs/ioredis"],
		"redis":   imported["redis"],
		"kafkajs": imported["kafkajs"] || imported["@kavachlabs/kafkajs"],
		"express": imported["express"],
		"fastify": imported["fastify"],
		"hono":    imported["hono"],
		"http":    imported["http"] || imported["node:http"] || imported["@kavachlabs/http"],
		"crypto":  imported["crypto"] || imported["node:crypto"],
	}

	nextAppRoute, isNextApp := scanutil.NextAppRoutePath(relPath, true)
	nextPagesRoute, isNextPages := scanutil.NextPagesAPIRoutePath(relPath)

	if !summaryOnly {
		lintTSConcurrency(cleaned, relPath, imported, rep)
	}

	lines := strings.Split(cleaned, "\n")
	curFunc := ""

	for idx, line := range lines {
		lineNum := idx + 1
		if strings.TrimSpace(line) == "" {
			continue
		}

		if !summaryOnly {
			if fn := matchTSFuncName(line); fn != "" {
				curFunc = fn
			}
		}

		// 1. Driver init sites.
		if !summaryOnly && strings.Contains(line, "(") {
			for _, sp := range tsInitSpecs {
				if !flags[sp.importKey] && (sp.fallbackSub == "" || !strings.Contains(line, sp.fallbackSub)) {
					continue
				}
				if len(sp.fastSub) > 0 && !scanutil.ContainsAny(line, sp.fastSub...) {
					continue
				}
				if sp.re.MatchString(line) {
					rep.InitSites = append(rep.InitSites, CallSite{
						File: relPath, Line: lineNum, Func: curFunc,
						Symbol: sp.symbol, Category: sp.category, Adapter: sp.adapter,
					})
				}
			}
		}

		// 2. Routes & handler entrypoints.
		if strings.Contains(line, ".") && strings.Contains(line, "/") {
			if m := reTSRouteReg.FindStringSubmatch(line); m != nil {
				recv := strings.ToLower(m[1])
				if !scanutil.ContainsAny(recv, "redis", "cache", "map", "headers", "params") {
					method := strings.ToUpper(m[2])
					if method == "ALL" || method == "ROUTE" {
						method = "ANY"
					}
					routePath, hName := m[3], m[4]
					if hName == "" || isJSKeyword(hName) || hName == "async" {
						hName = method + " " + routePath
					}
					if appendHandler(rep, HandlerSite{
						File: relPath, Line: lineNum, Name: hName, Kind: "http", Route: routePath, Method: method,
					}) {
						routeSet[method+" "+routePath] = true
					}
				}
			}
		}

		if isNextApp && strings.Contains(line, "export") {
			if m := reTSNextAppHandler.FindStringSubmatch(line); m != nil {
				recordTSNextRoute(rep, routeSet, relPath, lineNum, m[1], nextAppRoute)
			} else if m := reTSNextAppConst.FindStringSubmatch(line); m != nil {
				recordTSNextRoute(rep, routeSet, relPath, lineNum, m[1], nextAppRoute)
			}
		}

		if isNextPages && strings.Contains(line, "export") {
			if m := reTSNextPagesExport.FindStringSubmatch(line); m != nil {
				name := m[1]
				if name == "" {
					name = "handler"
				}
				if appendHandler(rep, HandlerSite{
					File: relPath, Line: lineNum, Name: name, Kind: "http", Route: nextPagesRoute, Method: "ANY",
				}) {
					routeSet["ANY "+nextPagesRoute] = true
				}
			}
		}

		if (strings.Contains(line, "eachMessage") || strings.Contains(line, "eachBatch")) && reTSKafkaRun.MatchString(line) {
			name := "eachMessage"
			if strings.Contains(line, "eachBatch") {
				name = "eachBatch"
			}
			appendHandler(rep, HandlerSite{File: relPath, Line: lineNum, Name: name, Kind: "kafka"})
		}

		if summaryOnly {
			continue
		}

		// Extract Kafka topic literals & env defaults.
		if strings.Contains(line, "topic") {
			for _, m := range reTSKafkaTopicProp.FindAllStringSubmatch(line, -1) {
				if scanutil.LooksLikeTopicName(m[1]) {
					topicSet[m[1]] = true
				}
			}
		}
		if strings.Contains(line, "topics") {
			for _, m := range reTSKafkaTopicsArr.FindAllStringSubmatch(line, -1) {
				for _, sm := range reTSStringLiteral.FindAllStringSubmatch(m[1], -1) {
					if scanutil.LooksLikeTopicName(sm[1]) {
						topicSet[sm[1]] = true
					}
				}
			}
		}
		if strings.Contains(line, "TOPIC") {
			for _, m := range reTSEnvTopicDef.FindAllStringSubmatch(line, -1) {
				if scanutil.LooksLikeTopicName(m[1]) {
					topicSet[m[1]] = true
				}
			}
		}

		// 3 & 4. Bare clock and rand/UUID calls.
		matchTSCallSpecs(line, relPath, lineNum, curFunc, flags, tsClockSpecs, &rep.ClockCalls)
		matchTSCallSpecs(line, relPath, lineNum, curFunc, flags, tsRandSpecs, &rep.RandCalls)
	}
}

func recordTSNextRoute(rep *DoctorReport, routeSet map[string]bool, relPath string, lineNum int, method, route string) {
	if appendHandler(rep, HandlerSite{
		File: relPath, Line: lineNum, Name: method + " " + route, Kind: "http", Route: route, Method: method,
	}) {
		routeSet[method+" "+route] = true
	}
}

func matchTSCallSpecs(line, relPath string, lineNum int, curFunc string, flags map[string]bool, specs []tsCallSpec, dst *[]CallSite) {
	for _, sp := range specs {
		if !strings.Contains(line, sp.fastSub) {
			continue
		}
		if sp.requireFlag != "" && !flags[sp.requireFlag] && (sp.fallbackSub == "" || !strings.Contains(line, sp.fallbackSub)) {
			continue
		}
		if sp.re.MatchString(line) {
			*dst = append(*dst, CallSite{
				File: relPath, Line: lineNum, Func: curFunc,
				Symbol: sp.symbol, Category: sp.category, Detail: sp.detail,
			})
		}
	}
}

func matchTSFuncName(line string) string {
	if strings.Contains(line, "function") {
		if m := reTSFuncDecl.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	} else if strings.Contains(line, "=") && strings.Contains(line, "(") {
		if m := reTSArrowDecl.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	} else if strings.Contains(line, "{") && strings.Contains(line, "(") {
		if m := reTSMethodDec.FindStringSubmatch(line); m != nil && !isJSKeyword(m[1]) {
			return m[1]
		}
	}
	return ""
}

func registerTSImport(spec string, imported map[string]bool, seenDrivers map[string]Driver) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") {
		return
	}
	imported[spec] = true
	if d, ok := tsStdlibDrivers[spec]; ok {
		mergeDriver(seenDrivers, d)
		return
	}
	pkg := scanutil.NormalizeTSPackageName(spec)
	imported[pkg] = true
	if d, ok := tsManifestDrivers[pkg]; ok {
		d.Source = "ast"
		mergeDriver(seenDrivers, d)
	}
}

func hasPrefixKey(m map[string]bool, prefix string) bool {
	for k := range m {
		if k == prefix || strings.HasPrefix(k, prefix+"/") {
			return true
		}
	}
	return false
}

func isJSKeyword(s string) bool {
	switch s {
	case "if", "for", "while", "switch", "catch", "return", "new", "typeof", "delete", "void", "await", "function", "class":
		return true
	}
	return false
}

func buildTypeScriptSnippet(rep *DoctorReport) string {
	supportedTS := map[string]bool{
		"@kavachlabs/http": true, "@kavachlabs/pg": true, "@kavachlabs/ioredis": true, "@kavachlabs/kafkajs": true,
	}
	adapters := map[string]bool{}
	for _, d := range rep.Drivers {
		if d.Language == LangTypeScript && supportedTS[d.Adapter] {
			adapters[d.Adapter] = true
		}
	}

	if len(adapters) == 0 {
		return fmt.Sprintf(`import { init } from "@kavachlabs/core";

const kv = init({
  service: %q,
  pii: "standard",
});
// No supported TS drivers detected — run 'kavach init --mode scoped' or wire kv.serveOrReplay(runner).`, rep.Service)
	}

	imports := []string{`import { init } from "@kavachlabs/core";`}
	for _, imp := range [][2]string{
		{"@kavachlabs/http", `import { wrapHandler } from "@kavachlabs/http";`},
		{"@kavachlabs/pg", `import { wrapPool } from "@kavachlabs/pg";`},
		{"@kavachlabs/ioredis", `import { wrapRedis } from "@kavachlabs/ioredis";`},
		{"@kavachlabs/kafkajs", `import { wrapKafka } from "@kavachlabs/kafkajs";`},
	} {
		if adapters[imp[0]] {
			imports = append(imports, imp[1])
		}
	}

	var wraps []string
	for _, w := range [][2]string{
		{"@kavachlabs/pg", `const pool = wrapPool(kv, rawPool);`},
		{"@kavachlabs/ioredis", `const redis = wrapRedis(kv, rawRedis);`},
		{"@kavachlabs/kafkajs", `const kafka = wrapKafka(kv, rawKafka);`},
		{"@kavachlabs/http", `const app = wrapHandler(kv, expressApp);`},
	} {
		if adapters[w[0]] {
			wraps = append(wraps, w[1])
		}
	}

	serveTarget := "app"
	if !adapters["@kavachlabs/http"] && adapters["@kavachlabs/kafkajs"] {
		serveTarget = "consumer"
	}

	return fmt.Sprintf("%s\n\nconst kv = init({\n  service: %q,\n  ringPath: process.env.KAVACH_RING_PATH,\n  pii: \"standard\",\n});\n\n// 1-line driver wraps at client initialization — zero business-logic edits:\n%s\n\nawait kv.serveOrReplay(%s);",
		strings.Join(imports, "\n"), rep.Service, strings.Join(wraps, "\n"), serveTarget)
}
