package core

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/kavachlabs/kavach/internal/astfe"
	"github.com/kavachlabs/kavach/internal/scanutil"
)

// mergeASTFEIntoAutoScan enriches autoScanData with multi-hop cross-file &
// interface-resolved handler effects, routes, and Tier 2 language coverage
// (Java, Kotlin, C#, PHP, Elixir, C/C++) from internal/astfe.
func mergeASTFEIntoAutoScan(fsys fs.FS, sd *autoScanData, prebuilt *astfe.Graph) {
	g := prebuilt
	if g == nil {
		built, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
		if err != nil || built == nil {
			return
		}
		g = built
	}

	// Track dominant language if existing scanners haven't set one (e.g. Java/Kotlin/C#/PHP/Elixir/C++)
	if sd.language == "" && len(g.Stats.ByLanguage) > 0 {
		bestLang, bestCnt := "", 0
		for lang, cnt := range g.Stats.ByLanguage {
			if lang == "sql" || lang == "proto" {
				continue
			}
			if cnt > bestCnt || (cnt == bestCnt && lang < bestLang) {
				bestLang, bestCnt = lang, cnt
			}
		}
		if bestLang != "" {
			sd.language = bestLang
		}
	}
	if sd.files == 0 && g.Stats.FilesScanned > 0 {
		sd.files = g.Stats.FilesScanned
	}

	// 1. Merge routes/entrypoints discovered across all AST languages (including Tier 2).
	routeSeen := existingRouteSet(sd)
	for _, ep := range g.Entrypoints {
		if ep.Path == "" {
			continue
		}
		ref := fmt.Sprintf("%s:%d", ep.File, ep.Line)
		switch ep.Kind {
		case "http":
			method := ep.Method
			if method == "" {
				method = "ANY"
			}
			recordAutoHTTPRoute(sd, routeSeen, method, ep.Path, ep.HandlerName, ref)
		case "grpc":
			key := "GRPC " + ep.Path
			if !routeSeen[key] {
				routeSeen[key] = true
				sd.routes = append(sd.routes, autoRoute{method: "GRPC", path: ep.Path, handler: ep.HandlerName, code: ref})
				gwGRPCDef.apply(sd, ref)
			}
		}
	}

	// 2. Index existing handlers & fallbackHandlers by name so we enrich them
	// with multi-hop cross-file effects rather than duplicating or shadowing them.
	existingByName := map[string]*autoHandler{}
	for i := range sd.handlers {
		existingByName[sd.handlers[i].name] = &sd.handlers[i]
		if dot := strings.LastIndexByte(sd.handlers[i].name, '.'); dot >= 0 {
			existingByName[sd.handlers[i].name[dot+1:]] = &sd.handlers[i]
		}
	}
	for i := range sd.fallbackHandlers {
		if _, ok := existingByName[sd.fallbackHandlers[i].name]; !ok {
			existingByName[sd.fallbackHandlers[i].name] = &sd.fallbackHandlers[i]
		}
		if dot := strings.LastIndexByte(sd.fallbackHandlers[i].name, '.'); dot >= 0 {
			if _, ok := existingByName[sd.fallbackHandlers[i].name[dot+1:]]; !ok {
				existingByName[sd.fallbackHandlers[i].name[dot+1:]] = &sd.fallbackHandlers[i]
			}
		}
	}

	for _, he := range g.HandlerEffects {
		if he == nil || he.Name == "" {
			continue
		}
		hasAnyEffect := he.ReadsDB || he.WritesDB || he.UsesRedis || he.UsesKafkaP || he.UsesKafkaC || he.UsesQueue || he.UsesHTTP || he.UsesRPC
		if !hasAnyEffect {
			continue
		}
		if scanutil.IsTestHelperPath(he.File) {
			continue
		}
		ref := fmt.Sprintf("%s:%d", he.File, he.StartLine)
		if he.ReadsDB || he.WritesDB {
			gwPostgresDef.apply(sd, ref)
		}
		if he.WritesDB {
			addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
		}
		if he.UsesRedis {
			gwRedisDef.apply(sd, ref)
		}
		if he.UsesKafkaP || he.UsesKafkaC {
			gwKafkaDef.apply(sd, ref)
		}
		if he.UsesKafkaP {
			addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", ref)
		}
		if he.UsesHTTP {
			gwHTTPDef.apply(sd, ref)
		}
		if he.UsesRPC {
			gwGRPCDef.apply(sd, ref)
		}
		if he.UsesQueue {
			addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Job / message queue enqueue", ref)
		}

		// Enrich existing handler (or fallbackHandler) with transitive multi-hop effects!
		if h, ok := existingByName[he.Name]; ok && h != nil {
			h.readsDB = h.readsDB || he.ReadsDB
			h.writesDB = h.writesDB || he.WritesDB
			h.usesRedis = h.usesRedis || he.UsesRedis
			h.usesKafkaP = h.usesKafkaP || he.UsesKafkaP
			h.usesQueue = h.usesQueue || he.UsesQueue
			h.usesHTTP = h.usesHTTP || he.UsesHTTP
			h.viaInferred = h.viaInferred || he.ViaInferred
			if he.MaxHopDepth > h.maxHopDepth {
				h.maxHopDepth = he.MaxHopDepth
			}
			continue
		}

		// For Go, let auto_go.go's careful domain-vs-helper classification stay in charge
		// unless this function gained effects purely via cross-file multi-hop resolution.
		if he.Language == "go" && he.MaxHopDepth == 0 {
			continue
		}

		kind := "handler"
		if he.UsesKafkaC {
			kind = "kafka"
		}
		codeRef := fmt.Sprintf("%s:%d-%d", he.File, he.StartLine, he.EndLine)
		nh := autoHandler{
			name:        he.Name,
			kind:        kind,
			file:        he.File,
			code:        codeRef,
			readsDB:     he.ReadsDB,
			writesDB:    he.WritesDB,
			usesRedis:   he.UsesRedis,
			usesKafkaP:  he.UsesKafkaP,
			usesQueue:   he.UsesQueue,
			usesHTTP:    he.UsesHTTP,
			exported:    true,
			directIO:    he.MaxHopDepth == 0,
			maxHopDepth: he.MaxHopDepth,
			viaInferred: he.ViaInferred,
		}
		if he.Language == "go" {
			sd.fallbackHandlers = append(sd.fallbackHandlers, nh)
			existingByName[nh.name] = &sd.fallbackHandlers[len(sd.fallbackHandlers)-1]
		} else {
			sd.handlers = append(sd.handlers, nh)
			existingByName[nh.name] = &sd.handlers[len(sd.handlers)-1]
		}
	}
}
