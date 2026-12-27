package core

import (
	"fmt"
	"sort"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

func addEdgeWithProv(spec *Spec, nodeSet, edgeSet map[string]bool, from, to, kind, label, prov string) {
	if from == "" || to == "" || !nodeSet[from] || !nodeSet[to] || from == to {
		return
	}
	key := from + "\x00" + to + "\x00" + kind
	if edgeSet[key] {
		return
	}
	edgeSet[key] = true
	spec.Edges = append(spec.Edges, Edge{From: from, To: to, Kind: kind, Label: label, Auto: true, Provenance: prov})
}

func buildAutoSpec(sd *autoScanData, opts AutoOptions) *Spec {
	title := opts.Title
	if title == "" {
		title = sd.service + " topology"
	}

	spec := &Spec{
		Version: 1,
		Title:   title,
		Summary: fmt.Sprintf("Auto-generated Day-0 topology for %s (%s, %d source files scanned)", sd.service, orUnknown(sd.language), sd.files),
		Service: sd.service,
		Groups: []Group{
			{ID: "entries", Title: "Inputs & Entrypoints", Plain: "HTTP routes, Kafka topics, and service entrypoints", CodeBase: opts.CodeBase},
			{ID: "handlers", Title: "Handlers & Processors", Plain: "Domain request handlers and event processors", CodeBase: opts.CodeBase},
			{ID: "gateways", Title: "Data Stores & Dependencies", Plain: "External databases, caches, and RPC gateways intercepted on replay", CodeBase: opts.CodeBase},
			{ID: "sinks", Title: "Outputs & Sinks", Plain: "Durable side effects captured and asserted on every step", CodeBase: opts.CodeBase},
		},
	}

	nodeSet := map[string]bool{}
	addNode := func(n Node) string {
		if nodeSet[n.ID] {
			return n.ID
		}
		nodeSet[n.ID] = true
		spec.Nodes = append(spec.Nodes, n)
		return n.ID
	}

	edgeSet := map[string]bool{}
	addEdge := func(from, to, kind, label string) {
		addEdgeWithProv(spec, nodeSet, edgeSet, from, to, kind, label, "EXTRACTED")
	}
	addEdgeProv := func(from, to, kind, label, prov string) {
		addEdgeWithProv(spec, nodeSet, edgeSet, from, to, kind, label, prov)
	}

	// 1. Entrypoint nodes (cap at 12 for crisp canvas readability).
	var entryIDs []string
	entryHandlerTarget := map[string]string{}
	sort.Slice(sd.routes, func(i, j int) bool {
		if sd.routes[i].method != sd.routes[j].method {
			return sd.routes[i].method < sd.routes[j].method
		}
		return sd.routes[i].path < sd.routes[j].path
	})
	for i, r := range sd.routes {
		if i >= 12 {
			break
		}
		id := makeAutoID("in", r.method+"_"+r.path)
		var code []string
		if r.code != "" {
			code = []string{r.code}
		}
		if r.method == "KAFKA" {
			source := "kafka:" + r.path
			addNode(Node{
				ID: id, Group: "entries", Kind: "entry", Title: source,
				Plain: "Inbound Kafka topic " + r.path, Code: code,
				Match: []Rule{{On: "input", Source: source}}, Auto: true,
			})
		} else {
			label := r.method + " " + r.path
			source := "http:" + label
			addNode(Node{
				ID: id, Group: "entries", Kind: "entry", Title: label,
				Plain: "Inbound HTTP route " + label, Code: code,
				Match: []Rule{{On: "input", Source: source}}, Auto: true,
			})
			if r.handler != "" {
				entryHandlerTarget[id] = r.handler
			}
		}
		entryIDs = append(entryIDs, id)
	}
	if len(entryIDs) == 0 {
		source, plain := primaryAutoEntrypoint(sd)
		id := addNode(Node{
			ID: "in_primary", Group: "entries", Kind: "entry", Title: source,
			Plain: plain, Match: []Rule{{On: "input", Source: source}}, Auto: true,
		})
		entryIDs = append(entryIDs, id)
	}

	// Ensure sinks referenced by explicit invariants exist before ranking/building.
	for _, inv := range sd.invariants {
		if inv.Sink != "" {
			addAutoSink(sd, inv.Sink, inv.Sink, "Output sink guarded by "+inv.Name, "")
		}
		for _, s := range inv.Sinks {
			if s != "" {
				addAutoSink(sd, s, s, "Output sink guarded by "+inv.Name, "")
			}
		}
	}

	synthesizedInvs, totalInvs := extractVisualInvariants(sd, opts)

	// 2. Filter noise and rank domain handlers.
	domainHandlers := filterDomainHandlers(sd.handlers)
	if len(domainHandlers) == 0 {
		domainHandlers = filterDomainHandlers(sd.fallbackHandlers)
	}

	routeTargetNames := map[string]bool{}
	for _, tgt := range entryHandlerTarget {
		routeTargetNames[tgt] = true
		if dot := strings.LastIndexByte(tgt, '.'); dot >= 0 {
			routeTargetNames[tgt[dot+1:]] = true
		}
	}
	scores := make([]int, len(domainHandlers))
	orderIdx := make([]int, len(domainHandlers))
	for i, h := range domainHandlers {
		orderIdx[i] = i
		sc := handlerScore(h)
		for _, inv := range synthesizedInvs {
			if handlerMatchesInvariant(h, inv) {
				sc += 5
			}
		}
		if routeTargetNames[h.name] {
			sc += 2
		} else if dot := strings.LastIndexByte(h.name, '.'); dot >= 0 && routeTargetNames[h.name[dot+1:]] {
			sc += 2
		}
		scores[i] = sc
	}
	sort.SliceStable(orderIdx, func(i, j int) bool {
		a, b := orderIdx[i], orderIdx[j]
		if scores[a] != scores[b] {
			return scores[a] > scores[b]
		}
		return domainHandlers[a].name < domainHandlers[b].name
	})

	maxHandlers := opts.MaxHandlers
	if maxHandlers <= 0 {
		maxHandlers = 18
	}

	var keptHandlers []autoHandler
	var handlerIDs []string
	handlerByName := map[string]string{}
	for _, idx := range orderIdx {
		if len(handlerIDs) >= maxHandlers {
			break
		}
		h := domainHandlers[idx]
		id := makeAutoID("fn", h.name)
		if nodeSet[id] {
			continue
		}
		h.id = id
		addNode(Node{
			ID: id, Group: "handlers", Kind: "function", Title: h.name,
			Plain: fmt.Sprintf("%s handler (%s)", strings.ToUpper(h.kind), h.code),
			Code:  []string{h.code}, Auto: true,
		})
		keptHandlers = append(keptHandlers, h)
		handlerIDs = append(handlerIDs, id)
		handlerByName[h.name] = id
		if dot := strings.LastIndexByte(h.name, '.'); dot >= 0 {
			handlerByName[h.name[dot+1:]] = id
		}
	}
	if len(domainHandlers) > len(keptHandlers) {
		spec.Groups[1].Plain = fmt.Sprintf("Top %d domain handlers by invariant & sink connectivity (%d lower-signal handlers omitted)", len(keptHandlers), len(domainHandlers)-len(keptHandlers))
	}
	if len(handlerIDs) == 0 {
		id := addNode(Node{
			ID: "fn_handler", Group: "handlers", Kind: "function",
			Title: sd.service + ".Handle", Plain: "Primary service request/event handler", Auto: true,
		})
		handlerIDs = append(handlerIDs, id)
	}

	// 3. Gateway / data store nodes.
	var gwIDs []string
	for _, k := range scanutil.SortedMapKeys(sd.gateways) {
		gw := sd.gateways[k]
		addNode(Node{
			ID: gw.id, Group: "gateways", Kind: gw.kind, Title: gw.title,
			Plain: gw.plain, Code: scanutil.LimitStrings(gw.codeRefs, 5), Auto: true,
		})
		gwIDs = append(gwIDs, gw.id)
	}

	// 4. Sink nodes.
	var sinkIDs []string
	sinkIDByName := map[string]string{}
	for _, k := range scanutil.SortedMapKeys(sd.sinks) {
		sk := sd.sinks[k]
		addNode(Node{
			ID: sk.id, Group: "sinks", Kind: "sink", Title: sk.title, Plain: sk.plain,
			Code: scanutil.LimitStrings(sk.codeRefs, 5), Match: []Rule{{On: "output", Sink: sk.sink}}, Auto: true,
		})
		sinkIDs = append(sinkIDs, sk.id)
		sinkIDByName[sk.sink] = sk.id
	}
	if len(sinkIDs) == 0 {
		id := addNode(Node{
			ID: "sink_output", Group: "sinks", Kind: "sink", Title: "service:output",
			Plain: "Emitted service output", Match: []Rule{{On: "output", Sink: "service:output"}}, Auto: true,
		})
		sinkIDs = append(sinkIDs, id)
		sinkIDByName["service:output"] = id
	}

	// 5. Wire Entry -> Handler edges.
	wiredHandler := map[string]bool{}
	for _, eid := range entryIDs {
		hid := ""
		if targetName := entryHandlerTarget[eid]; targetName != "" {
			hid = handlerByName[targetName]
			if hid == "" {
				if dot := strings.LastIndexByte(targetName, '.'); dot >= 0 {
					hid = handlerByName[targetName[dot+1:]]
				}
			}
		}
		if hid == "" {
			hid = handlerIDs[0]
		}
		addEdge(eid, hid, "calls", "")
		wiredHandler[hid] = true
	}
	if len(entryIDs) == 1 {
		for _, hid := range handlerIDs {
			if !wiredHandler[hid] {
				addEdge(entryIDs[0], hid, "calls", "")
				wiredHandler[hid] = true
			}
		}
	}

	// 6. Wire Handler -> Gateway & Handler -> Sink edges.
	gwConnected := map[string]bool{}
	sinkConnected := map[string]bool{}
	connectSink := func(from, name string) {
		if sid := sinkIDByName[name]; sid != "" {
			addEdge(from, sid, "emits", "")
			sinkConnected[sid] = true
		}
	}
	for _, h := range keptHandlers {
		if h.id == "" {
			continue
		}
		prov := "EXTRACTED"
		if h.viaInferred {
			prov = "INFERRED"
		}
		if h.readsDB {
			addEdgeProv(h.id, "gw_postgres", "reads", "SQL", prov)
			gwConnected["gw_postgres"] = true
		}
		if h.writesDB {
			addEdgeProv(h.id, "gw_postgres", "writes", "SQL", prov)
			gwConnected["gw_postgres"] = true
			connectSink(h.id, "pg:exec")
		}
		if h.usesRedis {
			addEdgeProv(h.id, "gw_redis", "reads", "Redis", prov)
			gwConnected["gw_redis"] = true
		}
		if h.usesHTTP {
			addEdgeProv(h.id, "gw_http", "calls", "HTTP", prov)
			gwConnected["gw_http"] = true
		}
		if h.usesKafkaP {
			addEdgeProv(h.id, "gw_kafka", "writes", "Kafka", prov)
			gwConnected["gw_kafka"] = true
			for _, t := range h.topics {
				connectSink(h.id, "kafka:"+t)
			}
		}
		if h.usesQueue {
			for _, gwid := range []string{"gw_queue", "gw_nats", "gw_rabbitmq"} {
				if nodeSet[gwid] {
					addEdgeProv(h.id, gwid, "writes", "Queue", prov)
					gwConnected[gwid] = true
				}
			}
			connectSink(h.id, "queue:enqueue")
		}
		if h.kind == "http" {
			connectSink(h.id, "http:response")
		}
	}
	for _, gwid := range gwIDs {
		if !gwConnected[gwid] {
			addEdge(handlerIDs[0], gwid, "reads", "")
		}
	}
	for _, sid := range sinkIDs {
		if !sinkConnected[sid] {
			addEdge(handlerIDs[0], sid, "emits", "")
		}
	}

	// 7. Column 5: Visual Invariant nodes and checks/exposed edges.
	var invIDs []string
	if len(synthesizedInvs) > 0 {
		invPlain := "System invariants extracted from schema, state machines, domain guards, transport, and clock boundaries"
		if totalInvs > len(synthesizedInvs) {
			invPlain = fmt.Sprintf("Top %d of %d extracted system invariants", len(synthesizedInvs), totalInvs)
		}
		spec.Groups = append(spec.Groups, Group{
			ID: "invariants", Title: "Invariants", Plain: invPlain, CodeBase: opts.CodeBase,
		})
		for _, inv := range synthesizedInvs {
			addNode(Node{
				ID: inv.id, Group: "invariants", Kind: "invariant",
				Title: inv.title, Plain: inv.plain, Detail: inv.detail,
				Code: inv.codeRefs, Invariant: inv.invariantName, Auto: true,
				ProofState: inv.proofState, Category: inv.category, RuleKind: inv.ruleKind,
				FaultHypothesis: inv.faultHypothesis, YAMLRule: inv.yamlRule, DefaultSelected: inv.defaultSelected,
			})
			invIDs = append(invIDs, inv.id)

			edgeKind := inv.edgeKind
			if edgeKind == "" {
				edgeKind = "checks"
			}
			edgeLabel := inv.ruleKind
			if edgeKind == "exposed" {
				edgeLabel = inv.ruleKind + " (exposed)"
			}
			wired := false

			for _, skName := range inv.sinkTargets {
				if sid := sinkIDByName[skName]; sid != "" {
					addEdge(sid, inv.id, edgeKind, edgeLabel)
					wired = true
				}
			}
			if !inv.explicit {
				for _, h := range keptHandlers {
					if handlerMatchesInvariant(h, inv) {
						addEdge(h.id, inv.id, edgeKind, edgeLabel)
						wired = true
					}
				}
			}
			if inv.preferGateway {
				if inv.category == "schema" && nodeSet["gw_postgres"] {
					addEdge("gw_postgres", inv.id, edgeKind, edgeLabel)
					wired = true
				} else if inv.ruleKind == "offset_safety" && nodeSet["gw_kafka"] {
					addEdge("gw_kafka", inv.id, edgeKind, edgeLabel)
					wired = true
				}
			}
			if !wired {
				switch {
				case inv.explicit:
					for _, sid := range sinkIDs {
						addEdge(sid, inv.id, edgeKind, edgeLabel)
					}
				case len(keptHandlers) > 0:
					addEdge(keptHandlers[0].id, inv.id, edgeKind, edgeLabel)
				case len(gwIDs) > 0:
					addEdge(gwIDs[0], inv.id, edgeKind, edgeLabel)
				case len(sinkIDs) > 0:
					addEdge(sinkIDs[0], inv.id, edgeKind, edgeLabel)
				}
			}
		}
	}

	spec.Flows = buildAutoFlows(spec, invIDs, entryIDs, handlerIDs, gwIDs, sinkIDs)
	_ = spec.NormalizeAndValidate()
	return spec
}

func filterDomainHandlers(in []autoHandler) []autoHandler {
	out := make([]autoHandler, 0, len(in))
	for _, h := range in {
		if !isNoiseAutoHandler(h) {
			out = append(out, h)
		}
	}
	return out
}

func buildAutoFlows(spec *Spec, invIDs, entryIDs, handlerIDs, gwIDs, sinkIDs []string) []Flow {
	if len(invIDs) == 0 {
		steps := []FlowStep{
			{Node: entryIDs[0], Text: "Inbound event or request enters the wrapped entrypoint boundary."},
			{Node: handlerIDs[0], Text: "Business logic executes unchanged inside the step context."},
		}
		if len(gwIDs) > 0 {
			steps = append(steps, FlowStep{Node: gwIDs[0], Text: "Gateway reads are recorded once and replayed deterministically offline (with fault injection on retry)."})
		}
		if len(sinkIDs) > 0 {
			steps = append(steps, FlowStep{Node: sinkIDs[0], Text: "Durable outputs are captured in memory and compared against baseline + invariants."})
		}
		return []Flow{{
			ID: "day0-flow", Title: "Primary service flow",
			Plain: "Auto-synthesized end-to-end path from entrypoint through gateways and sinks to invariants.",
			Steps: steps,
		}}
	}

	nodeByID := make(map[string]Node, len(spec.Nodes))
	for _, n := range spec.Nodes {
		nodeByID[n.ID] = n
	}
	inEdges := map[string][]Edge{}
	outEdges := map[string][]Edge{}
	for _, e := range spec.Edges {
		inEdges[e.To] = append(inEdges[e.To], e)
		outEdges[e.From] = append(outEdges[e.From], e)
	}

	maxFlows := len(invIDs)
	if maxFlows > 8 {
		maxFlows = 8
	}
	flows := make([]Flow, 0, maxFlows)
	for i := 0; i < maxFlows; i++ {
		invID := invIDs[i]
		invNode := nodeByID[invID]

		var chosenEntry, chosenHandler, chosenGW, chosenSink string
		for _, e := range inEdges[invID] {
			src := nodeByID[e.From]
			switch src.Group {
			case "sinks":
				if chosenSink == "" {
					chosenSink = src.ID
				}
			case "gateways":
				if chosenGW == "" {
					chosenGW = src.ID
				}
			case "handlers":
				if chosenHandler == "" {
					chosenHandler = src.ID
				}
			}
		}
		for _, target := range []string{chosenSink, chosenGW} {
			if chosenHandler != "" || target == "" {
				continue
			}
			for _, e := range inEdges[target] {
				if nodeByID[e.From].Group == "handlers" {
					chosenHandler = e.From
					break
				}
			}
		}
		if chosenHandler == "" && len(handlerIDs) > 0 {
			chosenHandler = handlerIDs[0]
		}
		if chosenHandler != "" {
			for _, e := range outEdges[chosenHandler] {
				dst := nodeByID[e.To]
				if chosenGW == "" && dst.Group == "gateways" {
					chosenGW = dst.ID
				}
				if chosenSink == "" && dst.Group == "sinks" {
					chosenSink = dst.ID
				}
			}
			for _, e := range inEdges[chosenHandler] {
				if nodeByID[e.From].Group == "entries" {
					chosenEntry = e.From
					break
				}
			}
		}
		if chosenEntry == "" && len(entryIDs) > 0 {
			chosenEntry = entryIDs[0]
		}

		var steps []FlowStep
		addStep := func(id, prefix string) {
			if id != "" {
				n := nodeByID[id]
				steps = append(steps, FlowStep{Node: id, Text: fmt.Sprintf("%s %s%s", prefix, n.Title, formatCodeSuffix(n.Code))})
			}
		}
		addStep(chosenEntry, "Input enters via")
		if chosenHandler != "" {
			hn := nodeByID[chosenHandler]
			steps = append(steps, FlowStep{Node: chosenHandler, Text: fmt.Sprintf("Handler %s executes%s", hn.Title, formatCodeSuffix(hn.Code))})
		}
		addStep(chosenGW, "Reads/writes")
		addStep(chosenSink, "Emits side effect to")

		invText := invNode.Plain
		if invNode.ProofState == "implied" && invNode.FaultHypothesis != "" {
			invText = invNode.FaultHypothesis
		}
		invText += formatCodeSuffix(invNode.Code)
		steps = append(steps, FlowStep{Node: invID, Text: invText})

		flowPlain := invNode.Plain
		if invNode.FaultHypothesis != "" {
			flowPlain = invNode.FaultHypothesis
		}
		flows = append(flows, Flow{
			ID: makeAutoID("flow", invID), Title: invNode.Title, Plain: flowPlain, Steps: steps,
		})
	}
	return flows
}

func formatCodeSuffix(refs []string) string {
	if len(refs) == 0 || refs[0] == "" {
		return ""
	}
	return " (" + refs[0] + ")"
}

func handlerMatchesInvariant(h autoHandler, inv synthesizedInvariant) bool {
	for _, hint := range inv.handlerHints {
		if hint != "" && (h.name == hint || strings.HasSuffix(h.name, "."+hint)) {
			return true
		}
	}
	return h.file != "" && scanutil.ContainsString(inv.files, h.file)
}

func isNoiseAutoHandler(h autoHandler) bool {
	if scanutil.IsTestHelperPath(h.file) {
		return true
	}
	lowerName := strings.ToLower(h.name)
	shortName, recvName := lowerName, ""
	if dot := strings.LastIndexByte(lowerName, '.'); dot >= 0 {
		recvName, shortName = lowerName[:dot], lowerName[dot+1:]
	}
	normName := strings.ReplaceAll(lowerName, "_", "")
	lowerFile := strings.ToLower(h.file)

	if scanutil.ContainsAny(normName, "testhandler", "mockhandler", "fakehandler", "slogtest") ||
		scanutil.ContainsAny(lowerName, "middlewaredefaults", "middlewarefunc", "datadog", "otel", "prometheus", "telemetry", "jaeger", "statsd") ||
		strings.HasPrefix(lowerName, "hook") ||
		scanutil.ContainsAny(lowerFile, "hook_defaults", "middleware_defaults") {
		return true
	}
	if scanutil.HasAnySuffix(shortName, "hook", "tracer", "metrics", "logger", "middleware") ||
		scanutil.HasAnySuffix(lowerName, "hook", "tracer", "metrics", "logger", "middleware") ||
		scanutil.HasAnyPrefix(shortName, "onfetchrecord", "onproducerecord", "onbroker", "onbatch", "onpartitions", "withlogging", "withmetrics", "withtracing", "newrootcmd") {
		return true
	}
	if !h.writesDB && !h.usesKafkaP && !h.usesRedis {
		if strings.Contains(recvName, "middleware") || scanutil.ContainsAny(lowerFile, "telemetry", "metrics", "tracing", "middleware") {
			return true
		}
	}
	switch shortName {
	case "healthz", "readyz", "livez", "healthcheck", "ping", "metricshandler", "recoverer":
		return !h.writesDB && !h.usesKafkaP
	}
	return false
}

func hasNonKafkaQueueGateway(sd *autoScanData) bool {
	if sd == nil {
		return false
	}
	for _, id := range []string{"gw_queue", "gw_nats", "gw_rabbitmq"} {
		if _, ok := sd.gateways[id]; ok {
			return true
		}
	}
	return false
}

func primaryAutoEntrypoint(sd *autoScanData) (source, plain string) {
	switch {
	case sd.gateways["gw_kafka"] != nil:
		return "kafka:events", "Inbound Kafka event stream"
	case hasNonKafkaQueueGateway(sd):
		return "queue:jobs", "Inbound queue jobs & messages"
	case sd.sinks["http:response"] != nil:
		return "http:request", "Inbound HTTP request"
	case sd.gateways["gw_grpc"] != nil:
		return "rpc:service", "Inbound RPC service calls"
	case sd.gateways["gw_postgres"] != nil || sd.gateways["gw_redis"] != nil:
		return "db:operations", "Database & stateful operations"
	default:
		return "service:entrypoint", "Service entrypoint for " + sd.service
	}
}

func handlerScore(h autoHandler) int {
	score := 0
	for _, b := range []struct {
		cond bool
		pts  int
	}{
		{h.readsDB, 2}, {h.writesDB, 3}, {h.usesRedis, 2}, {h.usesKafkaP, 4},
		{h.usesQueue, 2}, {h.usesHTTP, 1}, {h.exported, 2}, {h.directIO, 1},
		{h.txOverload, -2}, {h.kind == "kafka" || h.kind == "http", 1},
	} {
		if b.cond {
			score += b.pts
		}
	}
	return score
}

func makeAutoID(prefix, raw string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('_')
	prevUS := true
	for _, r := range strings.ToLower(raw) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevUS = false
		} else if !prevUS {
			b.WriteByte('_')
			prevUS = true
		}
	}
	s := strings.TrimRight(b.String(), "_")
	if s == prefix {
		return prefix + "_node"
	}
	return s
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
