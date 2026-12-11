package core

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

type fileIOState struct {
	readsDB    bool
	writesDB   bool
	usesRedis  bool
	usesKafkaP bool
	usesHTTP   bool
	topics     []string
}

func (f *fileIOState) recordPGWrite(sd *autoScanData, ref string) {
	f.writesDB = true
	gwPostgresDef.apply(sd, ref)
	addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
}

func (f *fileIOState) recordPGRead(sd *autoScanData, ref string) {
	f.readsDB = true
	gwPostgresDef.apply(sd, ref)
}

func (f *fileIOState) recordRedis(sd *autoScanData, ref string) {
	f.usesRedis = true
	gwRedisDef.apply(sd, ref)
}

func (f *fileIOState) recordKafkaProduce(sd *autoScanData, ref string, addSink bool) {
	f.usesKafkaP = true
	gwKafkaDef.apply(sd, ref)
	if addSink {
		addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", ref)
	}
}

func (f *fileIOState) recordHTTP(sd *autoScanData, ref string) {
	f.usesHTTP = true
	gwHTTPDef.apply(sd, ref)
}

func (f *fileIOState) flushHandlers(sd *autoScanData, handlers []autoHandler) {
	for i := range handlers {
		handlers[i].readsDB = f.readsDB
		handlers[i].writesDB = f.writesDB
		handlers[i].usesRedis = f.usesRedis
		handlers[i].usesKafkaP = f.usesKafkaP
		handlers[i].usesHTTP = f.usesHTTP
		if len(f.topics) > 0 {
			handlers[i].topics = f.topics
		}
		sd.handlers = append(sd.handlers, handlers[i])
	}
}

func existingRouteSet(sd *autoScanData) map[string]bool {
	seen := make(map[string]bool, len(sd.routes))
	for _, r := range sd.routes {
		seen[r.method+" "+r.path] = true
	}
	return seen
}

func recordAutoHTTPRoute(sd *autoScanData, routeSeen map[string]bool, method, routePath, handler, ref string) {
	key := method + " " + routePath
	if !routeSeen[key] {
		routeSeen[key] = true
		sd.routes = append(sd.routes, autoRoute{method: method, path: routePath, handler: handler, code: ref})
	}
	httpRespSinkDef.apply(sd, "")
}

// --- TypeScript / JavaScript scanner ---

var (
	reAutoTSRoute        = regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.(get|post|put|patch|delete|all)\s*\(\s*['"](/[^'"]*)['"](?:\s*,\s*([A-Za-z_$][\w$.]*))?`)
	reAutoTSNextApp      = regexp.MustCompile(`\bexport\s+(?:async\s+)?(?:function|const)\s+(GET|POST|PUT|PATCH|DELETE)\b`)
	reAutoTSNextPages    = regexp.MustCompile(`\bexport\s+default\s+(?:async\s+)?function(?:\s+([A-Za-z_$][\w$]*))?`)
	reAutoTSKafkaSub     = regexp.MustCompile(`\.subscribe\s*\(`)
	reAutoTSKafkaSend    = regexp.MustCompile(`\.send\s*\(`)
	reAutoTSKafkaTopic   = regexp.MustCompile(`\btopic\s*:\s*['"]([A-Za-z0-9._-]+)['"]`)
	reAutoTSKafkaTopics  = regexp.MustCompile(`\btopics\s*:\s*\[([^\]]+)\]`)
	reAutoTSStringLit    = regexp.MustCompile(`['"]([A-Za-z0-9._-]+)['"]`)
	reAutoTSKafkaRun     = regexp.MustCompile(`\b(eachMessage|eachBatch)\s*[:(]`)
	reAutoTSSQLWrite     = regexp.MustCompile(`(?i)\b(?:INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	reAutoTSSQLRead      = regexp.MustCompile(`(?i)\bSELECT\b`)
	reAutoTSPGQuery      = regexp.MustCompile(`(?:\.query|\.execute)\s*\(`)
	reAutoTSPrismaRead   = regexp.MustCompile(`\.find(?:Many|First|Unique|FirstOrThrow|UniqueOrThrow)\s*\(`)
	reAutoTSPrismaWrite  = regexp.MustCompile(`\.(?:create|createMany|update|updateMany|upsert|delete|deleteMany)\s*\(`)
	reAutoTSDrizzleRd    = regexp.MustCompile(`\.select\s*\(`)
	reAutoTSDrizzleWr    = regexp.MustCompile(`\.(?:insert|update|delete)\s*\(`)
	reAutoTSRedisOp      = regexp.MustCompile(`\b[A-Za-z0-9_$]*(?:redis|rdb|cache)[A-Za-z0-9_$]*\.(get|set|setnx|hget|hset|hgetall|del|incr|incrby|sadd|sismember|zadd|zrem|zrange|exists|expire|pipeline|multi|ping)\s*\(`)
	reAutoTSFetch        = regexp.MustCompile(`\bfetch\s*\(`)
	reAutoTSPGInit       = regexp.MustCompile(`\b(?:new\s+(?:pg\.)?(?:Pool|Client)|wrapPool|createReplayPool|new\s+PrismaClient|drizzle)\s*\(`)
	reAutoTSRedisInit    = regexp.MustCompile(`\b(?:new\s+(?:Redis|IORedis)|wrapRedis|createReplayRedis|createClient)\s*\(`)
	reAutoTSKafkaInit    = regexp.MustCompile(`\b(?:new\s+Kafka|wrapKafka|createReplayKafka)\s*\(`)
	reAutoTSNonKafkaSend = regexp.MustCompile(`\b(?:res|reply|response|ws|socket|ctx)\s*\.send\s*\(`)
	reAutoTSBullMQ       = regexp.MustCompile(`\b(?:new\s+(?:Queue|Worker)|from\s+['"]bullmq['"]|require\s*\(\s*['"]bullmq['"]\s*\))`)
)

func scanAutoTSFilesFS(fsys fs.FS, files []string, sd *autoScanData) {
	if len(files) == 0 {
		return
	}
	if sd.language == "" {
		sd.language = "typescript"
	}

	routeSeen := existingRouteSet(sd)
	consumeTopics := map[string]string{}
	produceTopics := map[string]string{}
	allTopics := map[string]string{}

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rel = filepath.ToSlash(rel)

		cleaned := scanutil.StripCStyleCommentsPreserveLines(string(raw))
		lines := strings.Split(cleaned, "\n")

		fileHasKafka := scanutil.ContainsAnyFoldASCII(cleaned, "kafkajs", "rdkafka", `"kafka`, `'kafka`) ||
			reAutoTSKafkaInit.MatchString(cleaned) || reAutoTSKafkaRun.MatchString(cleaned)
		fileHasBullMQ := scanutil.ContainsFoldASCII(cleaned, "bullmq")

		var io fileIOState
		var fileHandlers []autoHandler
		nextAppPath, isNextApp := scanutil.NextAppRoutePath(rel, false)
		nextPagesPath, isNextPages := scanutil.NextPagesAPIRoutePath(rel)
		inSubscribeWindow, inSendWindow := 0, 0

		for idx, line := range lines {
			if inSubscribeWindow > 0 {
				inSubscribeWindow--
			}
			if inSendWindow > 0 {
				inSendWindow--
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			lowerLine := strings.ToLower(line)

			if strings.Contains(line, "(") {
				if scanutil.ContainsAny(line, "Pool", "Client", "drizzle", "wrapPool") && reAutoTSPGInit.MatchString(line) {
					gwPostgresDef.apply(sd, ref)
				}
				if scanutil.ContainsAny(line, "Redis", "createClient") && reAutoTSRedisInit.MatchString(line) {
					gwRedisDef.apply(sd, ref)
				}
				if strings.Contains(line, "Kafka") && reAutoTSKafkaInit.MatchString(line) {
					fileHasKafka = true
					gwKafkaDef.apply(sd, ref)
				}
				if fileHasBullMQ && reAutoTSBullMQ.MatchString(line) {
					gwBullMQDef.apply(sd, ref)
				}
			}

			if strings.Contains(line, "/") && strings.Contains(line, ".") &&
				scanutil.ContainsAny(lowerLine, ".get(", ".post(", ".put(", ".patch(", ".delete(", ".all(") {
				if m := reAutoTSRoute.FindStringSubmatch(line); m != nil {
					if !scanutil.ContainsAny(strings.ToLower(m[1]), "redis", "cache", "map", "headers") {
						method := strings.ToUpper(m[2])
						if method == "ALL" {
							method = "ANY"
						}
						routePath, hName := m[3], m[4]
						if hName == "" || hName == "async" || hName == "function" {
							hName = method + " " + routePath
						}
						recordAutoHTTPRoute(sd, routeSeen, method, routePath, hName, ref)
						fileHandlers = append(fileHandlers, autoHandler{name: hName, kind: "http", file: rel, code: ref})
					}
				}
			}
			if isNextApp {
				if m := reAutoTSNextApp.FindStringSubmatch(line); m != nil {
					key := m[1] + " " + nextAppPath
					recordAutoHTTPRoute(sd, routeSeen, m[1], nextAppPath, key, ref)
					fileHandlers = append(fileHandlers, autoHandler{name: key, kind: "http", file: rel, code: ref})
				}
			}
			if isNextPages {
				if m := reAutoTSNextPages.FindStringSubmatch(line); m != nil {
					hName := m[1]
					if hName == "" {
						hName = "handler"
					}
					recordAutoHTTPRoute(sd, routeSeen, "ANY", nextPagesPath, hName, ref)
					fileHandlers = append(fileHandlers, autoHandler{name: hName, kind: "http", file: rel, code: ref})
				}
			}

			if fileHasKafka && strings.Contains(line, ".subscribe(") && reAutoTSKafkaSub.MatchString(line) {
				inSubscribeWindow = 4
				gwKafkaDef.apply(sd, ref)
			}
			if fileHasKafka && strings.Contains(line, ".send(") && reAutoTSKafkaSend.MatchString(line) && !reAutoTSNonKafkaSend.MatchString(lowerLine) {
				inSendWindow = 4
				io.recordKafkaProduce(sd, ref, false)
			}
			if scanutil.ContainsAny(line, "eachMessage", "eachBatch") {
				if m := reAutoTSKafkaRun.FindStringSubmatch(line); m != nil {
					fileHandlers = append(fileHandlers, autoHandler{name: m[1], kind: "kafka", file: rel, code: ref})
					gwKafkaDef.apply(sd, ref)
				}
			}
			if fileHasKafka && strings.Contains(line, "topic") {
				for _, m := range reAutoTSKafkaTopic.FindAllStringSubmatch(line, -1) {
					if t := m[1]; scanutil.LooksLikeTopicName(t) {
						allTopics[t] = ref
						if inSubscribeWindow > 0 {
							consumeTopics[t] = ref
						} else if inSendWindow > 0 {
							produceTopics[t] = ref
							io.usesKafkaP = true
							io.topics = append(io.topics, t)
						}
					}
				}
				for _, m := range reAutoTSKafkaTopics.FindAllStringSubmatch(line, -1) {
					for _, sm := range reAutoTSStringLit.FindAllStringSubmatch(m[1], -1) {
						if t := sm[1]; scanutil.LooksLikeTopicName(t) {
							allTopics[t] = ref
							if inSubscribeWindow > 0 {
								consumeTopics[t] = ref
							}
						}
					}
				}
			}

			if scanutil.ContainsAny(line, ".query", ".execute") && reAutoTSPGQuery.MatchString(line) {
				if reAutoTSSQLWrite.MatchString(line) {
					io.recordPGWrite(sd, ref)
				} else {
					io.recordPGRead(sd, ref)
				}
			} else if scanutil.ContainsAny(lowerLine, "pool", "client", "sql") &&
				scanutil.ContainsAnyFoldASCII(line, "insert into", "update ", "delete from") && reAutoTSSQLWrite.MatchString(line) {
				io.recordPGWrite(sd, ref)
			} else if scanutil.ContainsAny(lowerLine, "from ", "where ") && scanutil.ContainsFoldASCII(line, "select") && reAutoTSSQLRead.MatchString(line) {
				io.recordPGRead(sd, ref)
			}

			if (strings.Contains(line, ".find") && reAutoTSPrismaRead.MatchString(line)) ||
				(strings.Contains(lowerLine, "db.") && strings.Contains(line, ".select(") && reAutoTSDrizzleRd.MatchString(line)) {
				io.recordPGRead(sd, ref)
			}
			if (strings.Contains(lowerLine, "prisma.") && reAutoTSPrismaWrite.MatchString(line)) ||
				(strings.Contains(lowerLine, "db.") && reAutoTSDrizzleWr.MatchString(line)) {
				io.recordPGWrite(sd, ref)
			}
			if scanutil.ContainsAny(lowerLine, "redis", "rdb", "cache") && reAutoTSRedisOp.MatchString(lowerLine) {
				io.recordRedis(sd, ref)
			}
			if strings.Contains(line, "fetch(") && reAutoTSFetch.MatchString(line) {
				io.recordHTTP(sd, ref)
			}
		}

		io.flushHandlers(sd, fileHandlers)
	}

	finalizeKafkaTopics(sd, routeSeen, consumeTopics, produceTopics, allTopics, true)
}

// --- Rust / Python / Ruby scanners ---

var (
	reAutoRustActixAttr = regexp.MustCompile(`#\[(get|post|put|delete|patch)\s*\(\s*"(/[^"]*)"`)
	reAutoRustAxumRoute = regexp.MustCompile(`\.route\s*\(\s*"(/[^"]*)"\s*,\s*(?:axum::routing::)?(get|post|put|delete|patch)\s*\(\s*([A-Za-z0-9_:]+)`)
	reAutoRustFn        = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*\(`)
	reAutoRustSQLRead   = regexp.MustCompile(`sqlx::query|diesel::|fetch_one|fetch_all|fetch_optional|\.select\(`)
	reAutoRustSQLWrite  = regexp.MustCompile(`diesel::(?:insert_into|update|delete)|\.execute\(|(?i)\b(?:INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	reAutoRustRedis     = regexp.MustCompile(`redis::cmd|deadpool_redis|redis_conn|\.set_nx\(|\.get\(`)
	reAutoRustKafka     = regexp.MustCompile(`FutureProducer|StreamConsumer|rdkafka|\.send\(|FutureRecord::to`)
	reAutoRustHTTP      = regexp.MustCompile(`reqwest::Client|reqwest::get`)

	reAutoPyRoute      = regexp.MustCompile(`@(?:[A-Za-z_]\w*)\.(get|post|put|delete|patch|route)\s*\(\s*['"](/[^'"]*)['"]`)
	reAutoPyCeleryTask = regexp.MustCompile(`@(?:[A-Za-z_]\w*)\.(?:task|shared_task)`)
	reAutoPyDef        = regexp.MustCompile(`^\s*(?:async\s+)?def\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*\(`)
	reAutoPySQLWrite   = regexp.MustCompile(`session\.(?:add|delete|commit)|\.objects\.(?:create|update|get_or_create)|(?i)\b(?:INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	reAutoPySQLRead    = regexp.MustCompile(`session\.(?:execute|query)|\.objects\.(?:filter|get)|(?i)\bSELECT\b`)
	reAutoPyRedis      = regexp.MustCompile(`\b(?:redis|aioredis|rdb|cache)\.(?:get|set|setnx|hset|zadd|incr)\b`)
	reAutoPyKafka      = regexp.MustCompile(`AIOKafkaConsumer|AIOKafkaProducer|KafkaConsumer|KafkaProducer|\.send\(`)
	reAutoPyHTTP       = regexp.MustCompile(`\b(?:httpx|requests|aiohttp)\.(?:get|post|put|request|ClientSession)\b`)

	reAutoRbRoute    = regexp.MustCompile(`^\s*(get|post|put|patch|delete)\s+['"](/[^'"]*)['"]`)
	reAutoRbClass    = regexp.MustCompile(`class\s+([A-Za-z0-9_:]+)\s*<`)
	reAutoRbDef      = regexp.MustCompile(`^\s*def\s+([a-zA-Z_][a-zA-Z0-9_!?]*)\b`)
	reAutoRbSQLWrite = regexp.MustCompile(`ActiveRecord::Base\.transaction|\.create!|\.update!|\.save!|\.destroy!`)
	reAutoRbSQLRead  = regexp.MustCompile(`\.find_by|\.where\(|\.pluck\(|PG::Connection`)
	reAutoRbRedis    = regexp.MustCompile(`Redis\.current|\$redis|redis\.(?:get|set|setnx|hset)`)
	reAutoRbKafka    = regexp.MustCompile(`Karafka|produce_sync|Rdkafka`)
	reAutoRbHTTP     = regexp.MustCompile(`Net::HTTP|Faraday\.|HTTParty\.`)
)

func scanAutoRustFilesFS(fsys fs.FS, files []string, sd *autoScanData) {
	if len(files) == 0 {
		return
	}
	if sd.language == "" {
		sd.language = "rust"
	}
	routeSeen := existingRouteSet(sd)

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rawStr := string(raw)
		fileHasKafka := scanutil.ContainsAny(rawStr, "rdkafka", "FutureProducer", "StreamConsumer", "FutureRecord")
		var io fileIOState
		var fileHandlers []autoHandler
		pendingRoute := false

		for idx, line := range strings.Split(rawStr, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "//") {
				continue
			}
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			if strings.HasPrefix(trimmed, "#[") {
				if m := reAutoRustActixAttr.FindStringSubmatch(line); m != nil {
					pendingRoute = true
					recordAutoHTTPRoute(sd, routeSeen, strings.ToUpper(m[1]), m[2], "", ref)
				}
			}
			if strings.Contains(line, ".route(") {
				if m := reAutoRustAxumRoute.FindStringSubmatch(line); m != nil {
					recordAutoHTTPRoute(sd, routeSeen, strings.ToUpper(m[2]), m[1], m[3], ref)
					fileHandlers = append(fileHandlers, autoHandler{name: m[3], kind: "http", file: rel, code: ref})
				}
			}
			if strings.Contains(line, "fn ") {
				if m := reAutoRustFn.FindStringSubmatch(line); m != nil {
					fnName := m[1]
					if pendingRoute {
						if len(sd.routes) > 0 && sd.routes[len(sd.routes)-1].handler == "" {
							sd.routes[len(sd.routes)-1].handler = fnName
						}
						fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: "http", file: rel, code: ref})
						pendingRoute = false
					} else if looksLikeDomainHandlerName(fnName) {
						fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: "handler", file: rel, code: ref})
					}
				}
			}
			if (scanutil.ContainsAny(line, "diesel::", ".execute(") || scanutil.ContainsAnyFoldASCII(line, "insert into", "update ", "delete from")) && reAutoRustSQLWrite.MatchString(line) {
				io.recordPGWrite(sd, ref)
			} else if scanutil.ContainsAny(line, "sqlx::", "diesel::", "fetch_", ".select(") && reAutoRustSQLRead.MatchString(line) {
				io.recordPGRead(sd, ref)
			}
			if scanutil.ContainsAny(line, "redis", ".set_nx(", ".get(") && reAutoRustRedis.MatchString(line) {
				io.recordRedis(sd, ref)
			}
			if (fileHasKafka || scanutil.ContainsAny(line, "rdkafka", "FutureProducer", "StreamConsumer", "FutureRecord")) && reAutoRustKafka.MatchString(line) {
				if scanutil.ContainsAny(line, "rdkafka", "FutureProducer", "StreamConsumer", "FutureRecord") ||
					scanutil.ContainsAny(strings.ToLower(line), "producer", "kafka") {
					io.recordKafkaProduce(sd, ref, true)
				}
			}
			if strings.Contains(line, "reqwest::") && reAutoRustHTTP.MatchString(line) {
				io.recordHTTP(sd, ref)
			}
		}
		io.flushHandlers(sd, fileHandlers)
	}
}

func scanAutoPythonFilesFS(fsys fs.FS, files []string, sd *autoScanData) {
	if len(files) == 0 {
		return
	}
	if sd.language == "" {
		sd.language = "python"
	}
	routeSeen := existingRouteSet(sd)

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rawStr := string(raw)
		fileHasKafka := scanutil.ContainsAny(rawStr, "aiokafka", "AIOKafka", "KafkaConsumer", "KafkaProducer", "confluent_kafka")
		fileHasCelery := strings.Contains(rawStr, "celery")
		var io fileIOState
		var fileHandlers []autoHandler
		pendingKind := ""

		for idx, line := range strings.Split(rawStr, "\n") {
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			if m := reAutoPyRoute.FindStringSubmatch(line); m != nil {
				method := strings.ToUpper(m[1])
				if method == "ROUTE" {
					method = "ANY"
				}
				recordAutoHTTPRoute(sd, routeSeen, method, m[2], "", ref)
				pendingKind = "http"
			} else if reAutoPyCeleryTask.MatchString(line) {
				pendingKind = "queue"
				if fileHasCelery {
					gwCeleryDef.apply(sd, ref)
				}
			}
			if m := reAutoPyDef.FindStringSubmatch(line); m != nil {
				fnName := m[1]
				if pendingKind != "" {
					if pendingKind == "http" && len(sd.routes) > 0 && sd.routes[len(sd.routes)-1].handler == "" {
						sd.routes[len(sd.routes)-1].handler = fnName
					}
					fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: pendingKind, file: rel, code: ref})
					pendingKind = ""
				} else if looksLikeDomainHandlerName(fnName) {
					fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: "handler", file: rel, code: ref})
				}
			}
			if reAutoPySQLWrite.MatchString(line) {
				io.recordPGWrite(sd, ref)
			} else if reAutoPySQLRead.MatchString(line) {
				io.recordPGRead(sd, ref)
			}
			if reAutoPyRedis.MatchString(line) {
				io.recordRedis(sd, ref)
			}
			if (fileHasKafka || scanutil.ContainsAny(line, "AIOKafka", "KafkaConsumer", "KafkaProducer")) && reAutoPyKafka.MatchString(line) {
				io.recordKafkaProduce(sd, ref, true)
			}
			if reAutoPyHTTP.MatchString(line) {
				io.recordHTTP(sd, ref)
			}
		}
		io.flushHandlers(sd, fileHandlers)
	}
}

func scanAutoRubyFilesFS(fsys fs.FS, files []string, sd *autoScanData) {
	if len(files) == 0 {
		return
	}
	if sd.language == "" {
		sd.language = "ruby"
	}
	routeSeen := existingRouteSet(sd)

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rawStr := string(raw)
		fileHasKafka := scanutil.ContainsAny(rawStr, "Karafka", "Rdkafka", "produce_sync")
		var io fileIOState
		var fileHandlers []autoHandler
		curClass := ""

		for idx, line := range strings.Split(rawStr, "\n") {
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			if m := reAutoRbClass.FindStringSubmatch(line); m != nil {
				curClass = m[1]
			}
			if m := reAutoRbRoute.FindStringSubmatch(line); m != nil {
				recordAutoHTTPRoute(sd, routeSeen, strings.ToUpper(m[1]), m[2], "", ref)
			}
			if m := reAutoRbDef.FindStringSubmatch(line); m != nil {
				fnName := m[1]
				if curClass != "" {
					fnName = curClass + "." + fnName
				}
				if looksLikeDomainHandlerName(m[1]) || m[1] == "perform" || m[1] == "consume" {
					kind := "handler"
					if m[1] == "consume" && (fileHasKafka || sd.gateways["gw_kafka"] != nil) {
						kind = "kafka"
					} else if m[1] == "perform" {
						kind = "queue"
					}
					fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: kind, file: rel, code: ref})
				}
			}
			if reAutoRbSQLWrite.MatchString(line) {
				io.recordPGWrite(sd, ref)
			} else if reAutoRbSQLRead.MatchString(line) {
				io.recordPGRead(sd, ref)
			}
			if reAutoRbRedis.MatchString(line) {
				io.recordRedis(sd, ref)
			}
			if (fileHasKafka || scanutil.ContainsAny(line, "Karafka", "Rdkafka")) && reAutoRbKafka.MatchString(line) {
				io.recordKafkaProduce(sd, ref, true)
			}
			if reAutoRbHTTP.MatchString(line) {
				io.recordHTTP(sd, ref)
			}
		}
		io.flushHandlers(sd, fileHandlers)
	}
}

func looksLikeDomainHandlerName(fn string) bool {
	return scanutil.HasAnyPrefix(strings.ToLower(fn),
		"handle", "process", "consume", "create", "update", "charge", "refund",
		"transfer", "apply", "execute", "dispatch", "ingest", "reconcile", "settle")
}
