package astfe

import (
	"fmt"
	"sort"
)

func init() {
	extractFaultTargetsHook = detectCrossHopSeams
}

// detectCrossHopSeams analyzes transaction scopes (BeginTx...Commit, $transaction,
// @Transactional, with session.begin()) across resolved call hops to pinpoint
// non-atomic multi-effect seams for targeted Schrödinger / gateway fault injection.
func detectCrossHopSeams(g *Graph) []FaultTarget {
	if g == nil {
		return nil
	}

	// Build caller -> calls index and reverse caller -> entrypoint lookup.
	callsByCaller := map[string][]CallFact{}
	txScopesByCaller := map[string][]TxScope{}
	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for _, cf := range ff.Calls {
			callsByCaller[cf.CallerID] = append(callsByCaller[cf.CallerID], cf)
		}
		for _, ts := range ff.TxScopes {
			txScopesByCaller[ts.CallerID] = append(txScopesByCaller[ts.CallerID], ts)
		}
	}

	adj := map[string][]Edge{}
	rev := map[string][]string{}
	for _, e := range g.Edges {
		if e.Relation == "calls" || e.Relation == "dispatches_to" {
			adj[e.From] = append(adj[e.From], e)
			rev[e.To] = append(rev[e.To], e.From)
		}
	}
	epByHandler := map[string]string{}
	for _, ep := range g.Entrypoints {
		if ep.HandlerID != "" {
			lbl := ep.Path
			if ep.Method != "" {
				lbl = ep.Method + " " + ep.Path
			}
			epByHandler[ep.HandlerID] = lbl
		}
	}

	var targets []FaultTarget
	seenKey := map[string]bool{}
	addTarget := func(ft FaultTarget) {
		key := fmt.Sprintf("%s:%d:%s:%s", ft.File, ft.Line, ft.Gateway, ft.SeamKind)
		if seenKey[key] {
			return
		}
		seenKey[key] = true
		ft.ID = fmt.Sprintf("seam-%02d", len(targets)+1)
		targets = append(targets, ft)
	}

	// Helper: check if a call executes inside any TxScope of its caller (lexical or begin..commit).
	isInsideCallerTx := func(cf CallFact) bool {
		if cf.InTx {
			return true
		}
		for _, ts := range txScopesByCaller[cf.CallerID] {
			if ts.Kind == "decorator" {
				return true
			}
			if cf.Line >= ts.BeginLine && (ts.CommitLine == 0 || cf.Line <= ts.CommitLine) {
				return true
			}
		}
		return false
	}

	// Traverse from every callable declaration (including multi-hop callees called while inside a tx).
	for callerID, calls := range callsByCaller {
		d := g.DeclsByID[callerID]
		callerName := callerFuncName(callerID)
		if d != nil && d.Name != "" {
			callerName = d.Name
		}
		epLabel := ""
		if eps := upstreamEntrypoints(callerID, epByHandler, rev); len(eps) > 0 {
			epLabel = eps[0]
		}

		// Track gateway op indices sequentially within this caller.
		gwOpIdx := 0
		var hasDBWriteInCaller bool
		var externalOutsideTx []struct {
			cf    CallFact
			opIdx int
		}
		var asyncEmit *struct {
			cf    CallFact
			opIdx int
		}
		var fallibleAfterAsync bool

		for _, cf := range calls {
			if cf.Gateway != "" && cf.Gateway != "clock" {
				gwOpIdx++
			}
			inTx := isInsideCallerTx(cf)
			if cf.Effect == EffectDBWrite {
				hasDBWriteInCaller = true
			}

			// Seam 1: Non-DB external side effect executing INSIDE an active DB transaction
			// (e.g. Stripe POST / Kafka emit / Redis write before tx.Commit()).
			if inTx && isNonTransactionalEffect(cf.Effect) {
				addTarget(FaultTarget{
					Entrypoint:      epLabel,
					CallerID:        callerID,
					CallerName:      callerName,
					File:            cf.File,
					Line:            cf.Line,
					Gateway:         cf.Gateway,
					GatewayOpIndex:  gwOpIdx,
					Effect:          cf.Effect,
					SeamKind:        "outbound_before_tx_commit",
					Summary:         fmt.Sprintf("Non-transactional %s call (%s) executes inside DB transaction in %s (%s:%d)", cf.Gateway, cf.Callee, callerName, cf.File, cf.Line),
					FaultHypothesis: fmt.Sprintf("Inject schrodinger_post_commit drop on %s #%d (%s:%d) or roll back DB tx after emit + retry", cf.Gateway, gwOpIdx, cf.File, cf.Line),
					Provenance:      ProvenanceExtracted,
				})
			}

			// Track external side effects outside tx for Seam 2
			if !inTx && isNonTransactionalEffect(cf.Effect) {
				externalOutsideTx = append(externalOutsideTx, struct {
					cf    CallFact
					opIdx int
				}{cf: cf, opIdx: gwOpIdx})
			}

			// Seam 3: Async spawn emit preceding a fallible DB/Redis/HTTP call
			if cf.AsyncSpawn && (cf.Effect == EffectKafkaProduce || cf.Effect == EffectHTTPOutbound || cf.Effect == EffectQueueEnqueue) {
				cp := cf
				asyncEmit = &struct {
					cf    CallFact
					opIdx int
				}{cf: cp, opIdx: gwOpIdx}
			} else if asyncEmit != nil && (cf.Effect == EffectDBWrite || cf.Effect == EffectDBRead || cf.Effect == EffectRedis || cf.Effect == EffectHTTPOutbound) {
				fallibleAfterAsync = true
			}
		}

		// Also check transitive DB writes (multi-hop!) so Controller -> Service(Tx) -> Repo(DBWrite) + Kafka emit is caught!
		he := g.HandlerEffects[callerID]
		hasTransitiveDBWrite := hasDBWriteInCaller || (he != nil && he.WritesDB)
		prov := ProvenanceExtracted
		if he != nil && he.ViaInferred {
			prov = ProvenanceInferred
		}

		// Seam 2: Multi-sink non-atomic seam (DB write + external Kafka/Redis/HTTP/Queue write outside single tx).
		if hasTransitiveDBWrite && len(externalOutsideTx) > 0 {
			for _, ext := range externalOutsideTx {
				addTarget(FaultTarget{
					Entrypoint:      epLabel,
					CallerID:        callerID,
					CallerName:      callerName,
					File:            ext.cf.File,
					Line:            ext.cf.Line,
					Gateway:         ext.cf.Gateway,
					GatewayOpIndex:  ext.opIdx,
					Effect:          ext.cf.Effect,
					SeamKind:        "multi_sink_outside_tx",
					Summary:         fmt.Sprintf("Multi-sink seam: %s call (%s) executes outside DB transaction alongside SQL write in %s", ext.cf.Gateway, ext.cf.Callee, callerName),
					FaultHypothesis: fmt.Sprintf("Inject post-commit timeout/drop on %s #%d (%s:%d) and redeliver input to test duplicate/ghost effects", ext.cf.Gateway, ext.opIdx, ext.cf.File, ext.cf.Line),
					Provenance:      prov,
				})
			}
		}

		// Seam 3: Async emit before fallible call
		if asyncEmit != nil && fallibleAfterAsync {
			addTarget(FaultTarget{
				Entrypoint:      epLabel,
				CallerID:        callerID,
				CallerName:      callerName,
				File:            asyncEmit.cf.File,
				Line:            asyncEmit.cf.Line,
				Gateway:         asyncEmit.cf.Gateway,
				GatewayOpIndex:  asyncEmit.opIdx,
				Effect:          asyncEmit.cf.Effect,
				SeamKind:        "async_emit_before_fallible",
				Summary:         fmt.Sprintf("Async %s emit (%s) precedes fallible downstream call in %s", asyncEmit.cf.Gateway, asyncEmit.cf.Callee, callerName),
				FaultHypothesis: fmt.Sprintf("Fail downstream call after async %s emit (%s:%d) and redeliver input", asyncEmit.cf.Gateway, asyncEmit.cf.File, asyncEmit.cf.Line),
				Provenance:      ProvenanceExtracted,
			})
		}

		// Cross-hop tx leak: if THIS caller is inside an active tx and calls a helper
		// in another file that performs an outbound HTTP/Kafka/Redis call!
		for _, e := range adj[callerID] {
			if e.Relation != "calls" {
				continue
			}
			// Check if call site line was inside caller's tx
			callInTx := false
			for _, ts := range txScopesByCaller[callerID] {
				if ts.Kind == "decorator" || (e.Line >= ts.BeginLine && (ts.CommitLine == 0 || e.Line <= ts.CommitLine)) {
					callInTx = true
					break
				}
			}
			if !callInTx {
				continue
			}
			if calleeHe := g.HandlerEffects[e.To]; calleeHe != nil && (calleeHe.UsesHTTP || calleeHe.UsesKafkaP || calleeHe.UsesRedis) {
				gw := "http"
				eff := EffectHTTPOutbound
				if calleeHe.UsesKafkaP {
					gw, eff = "kafka", EffectKafkaProduce
				} else if calleeHe.UsesRedis {
					gw, eff = "redis", EffectRedis
				}
				seamProv := e.Provenance
				if calleeHe.ViaInferred {
					seamProv = ProvenanceInferred
				}
				addTarget(FaultTarget{
					Entrypoint:      epLabel,
					CallerID:        callerID,
					CallerName:      callerName,
					File:            e.File,
					Line:            e.Line,
					Gateway:         gw,
					GatewayOpIndex:  1,
					Effect:          eff,
					SeamKind:        "outbound_before_tx_commit",
					Summary:         fmt.Sprintf("Cross-hop tx seam: %s invokes %s (%s I/O) inside active DB transaction", callerName, calleeHe.Name, gw),
					FaultHypothesis: fmt.Sprintf("Inject schrodinger_post_commit drop on %s inside %s (%s:%d) and retry", gw, calleeHe.Name, e.File, e.Line),
					Provenance:      seamProv,
				})
			}
		}
	}

	sort.SliceStable(targets, func(i, j int) bool {
		if targets[i].File != targets[j].File {
			return targets[i].File < targets[j].File
		}
		return targets[i].Line < targets[j].Line
	})
	for i := range targets {
		targets[i].ID = fmt.Sprintf("seam-%02d", i+1)
	}
	return targets
}

func isNonTransactionalEffect(e EffectKind) bool {
	return e == EffectHTTPOutbound || e == EffectRPCOutbound || e == EffectKafkaProduce || e == EffectRedis || e == EffectQueueEnqueue
}
