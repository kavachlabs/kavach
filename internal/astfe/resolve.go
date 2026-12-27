package astfe

import (
	"path"
	"strings"
)

func init() {
	resolveGraphHook = runTwoPassResolution
}

// runTwoPassResolution executes Graphify-style deterministic Pass 2 cross-file
// symbol resolution, suffix-gated interface/trait dispatch, and multi-hop effect
// propagation into g.HandlerEffects.
func runTwoPassResolution(g *Graph) {
	if g == nil {
		return
	}

	// Pass 1: Index files, declarations, and flattened barrel exports.
	filesByPath := map[string]*FileFacts{}
	declsByFile := map[string][]*Decl{}
	declsByFileBare := map[string]map[string][]*Decl{}
	declsByPkgBare := map[string]map[string][]*Decl{}
	declsByOwnerBare := map[string]map[string][]*Decl{}
	declsByBareGlobal := map[string][]*Decl{}

	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		filesByPath[ff.Path] = ff
		for i := range ff.Decls {
			d := &ff.Decls[i]
			declsByFile[ff.Path] = append(declsByFile[ff.Path], d)
			if declsByFileBare[ff.Path] == nil {
				declsByFileBare[ff.Path] = map[string][]*Decl{}
			}
			declsByFileBare[ff.Path][d.BareName] = append(declsByFileBare[ff.Path][d.BareName], d)
			if declsByPkgBare[d.Package] == nil {
				declsByPkgBare[d.Package] = map[string][]*Decl{}
			}
			declsByPkgBare[d.Package][d.BareName] = append(declsByPkgBare[d.Package][d.BareName], d)
			if d.Owner != "" {
				if declsByOwnerBare[d.Owner] == nil {
					declsByOwnerBare[d.Owner] = map[string][]*Decl{}
				}
				declsByOwnerBare[d.Owner][d.BareName] = append(declsByOwnerBare[d.Owner][d.BareName], d)
			}
			declsByBareGlobal[d.BareName] = append(declsByBareGlobal[d.BareName], d)
		}
	}

	// Resolve JS/TS/Rust barrel exports (`export * from './x'`, `export { A as B } from './y'`).
	fileExports := buildBarrelExports(g, filesByPath, declsByFileBare)

	edgeSeen := map[string]bool{}
	addEdge := func(e Edge) {
		if e.From == "" || e.To == "" || e.From == e.To {
			return
		}
		key := e.From + "\x00" + e.To + "\x00" + e.Relation
		if edgeSeen[key] {
			return
		}
		edgeSeen[key] = true
		g.Edges = append(g.Edges, e)
		switch e.Provenance {
		case ProvenanceExtracted:
			g.Stats.EdgesExtracted++
		case ProvenanceInferred:
			g.Stats.EdgesInferred++
		case ProvenanceAmbiguous:
			g.Stats.EdgesAmbiguous++
		}
	}

	// Emit explicit implements/embeds edges from declarations.
	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for i := range ff.Decls {
			d := &ff.Decls[i]
			for _, implName := range d.Implements {
				if tgt := findSingleTypeDecl(implName, ff.Language, declsByBareGlobal); tgt != nil {
					addEdge(Edge{
						From: d.ID, To: tgt.ID, Relation: "implements",
						Provenance: ProvenanceExtracted, Confidence: 1.0, File: d.File, Line: d.StartLine,
					})
				}
			}
			for _, embName := range d.Embeds {
				base := embName
				if dot := strings.LastIndexByte(base, '.'); dot >= 0 {
					base = base[dot+1:]
				}
				if tgt := findSingleTypeDecl(base, ff.Language, declsByBareGlobal); tgt != nil {
					addEdge(Edge{
						From: d.ID, To: tgt.ID, Relation: "embeds",
						Provenance: ProvenanceExtracted, Confidence: 1.0, File: d.File, Line: d.StartLine,
					})
				}
			}
		}
	}

	// Pass 2: Resolve calls per file using explicit imports, receiver hints, and package scope.
	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		// Build local import bindings for this file
		importedTargetFiles := map[string]string{} // localName -> resolved file path
		importedSymbolName := map[string]string{}  // localName -> original exported name
		importedPkgDirs := map[string]string{}     // localPkgAlias -> repo-relative dir
		for _, imp := range ff.Imports {
			if imp.TypeOnly {
				continue
			}
			if tgtFile := resolveImportFile(ff.Path, ff.Language, imp.RawPath, filesByPath); tgtFile != "" {
				addEdge(Edge{
					From: fileScopeID(ff.Path), To: fileScopeID(tgtFile), Relation: "imports",
					Provenance: ProvenanceExtracted, Confidence: 1.0, File: ff.Path, Line: imp.Line,
				})
				if imp.LocalName != "" {
					importedTargetFiles[imp.LocalName] = tgtFile
					if imp.ImportedName != "" {
						importedSymbolName[imp.LocalName] = imp.ImportedName
					} else {
						importedSymbolName[imp.LocalName] = imp.LocalName
					}
				}
			} else if tgtDir := resolveImportDir(ff.Path, ff.Language, imp.RawPath, declsByPkgBare); tgtDir != "" && imp.LocalName != "" {
				importedPkgDirs[imp.LocalName] = tgtDir
			}
		}

		// Map receiver identifiers inside this file to likely owner types
		// (e.g. `this` -> enclosing class, `s.repo` -> Repo type if unique)
		for _, cf := range ff.Calls {
			if cf.Callee == "" {
				continue
			}
			callerDecl := g.DeclsByID[cf.CallerID]
			callerOwner := ""
			if callerDecl != nil {
				callerOwner = callerDecl.Owner
			}

			target, prov, conf := resolveCallTarget(
				ff, cf, callerOwner,
				importedTargetFiles, importedSymbolName, importedPkgDirs,
				fileExports, declsByFileBare, declsByPkgBare, declsByOwnerBare, declsByBareGlobal,
			)
			if target != nil {
				addEdge(Edge{
					From: cf.CallerID, To: target.ID, Relation: "calls",
					Provenance: prov, Confidence: conf, File: cf.File, Line: cf.Line,
				})
			} else if prov == ProvenanceAmbiguous {
				g.Stats.EdgesAmbiguous++
			}
		}
	}

	// Pass 2b: Run suffix-gated language interface/trait dispatch resolvers!
	runLanguageDispatchers(g, addEdge)

	// Pass 2c: Link Entrypoints to their resolved handler declarations when HandlerName is known.
	for i := range g.Entrypoints {
		ep := &g.Entrypoints[i]
		if ep.HandlerName != "" {
			bare := ep.HandlerName
			if dot := strings.LastIndexByte(bare, '.'); dot >= 0 {
				bare = bare[dot+1:]
			}
			if cands := declsByFileBare[ep.File][bare]; len(cands) == 1 {
				ep.HandlerID = cands[0].ID
			} else if cands := declsByBareGlobal[bare]; len(cands) == 1 {
				ep.HandlerID = cands[0].ID
			}
		}
	}

	// Pass 3: Propagate multi-hop I/O effects across calls & dispatches_to edges.
	propagateMultiHopEffects(g)
}

func resolveCallTarget(
	ff *FileFacts,
	cf CallFact,
	callerOwner string,
	importedTargetFiles map[string]string,
	importedSymbolName map[string]string,
	importedPkgDirs map[string]string,
	fileExports map[string]map[string]*Decl,
	declsByFileBare map[string]map[string][]*Decl,
	declsByPkgBare map[string]map[string][]*Decl,
	declsByOwnerBare map[string]map[string][]*Decl,
	declsByBareGlobal map[string][]*Decl,
) (*Decl, Provenance, float64) {
	// 1. Self/this method call inside same owner class/struct (`this.foo()`, `self.foo()`, `s.foo()`).
	if cf.Receiver != "" && (cf.Receiver == "this" || cf.Receiver == "self" || cf.Receiver == callerOwner) && callerOwner != "" {
		if m := pickCallable(declsByOwnerBare[callerOwner][cf.Callee], cf.Arity, ff.Language); m != nil {
			return m, ProvenanceExtracted, 1.0
		}
	}

	// 2. Imported package/namespace qualified call: `svc.CreateOrder()` or `repo.Save()`
	if cf.Receiver != "" {
		recvBase := lastReceiverSegment(cf.Receiver)
		if tgtDir, ok := importedPkgDirs[recvBase]; ok {
			if m := pickCallable(declsByPkgBare[tgtDir][cf.Callee], cf.Arity, ff.Language); m != nil {
				return m, ProvenanceExtracted, 0.98
			}
		}
		if tgtFile, ok := importedTargetFiles[recvBase]; ok {
			if exp := fileExports[tgtFile][cf.Callee]; exp != nil {
				return exp, ProvenanceExtracted, 0.98
			}
			if m := pickCallable(declsByFileBare[tgtFile][cf.Callee], cf.Arity, ff.Language); m != nil {
				return m, ProvenanceExtracted, 0.98
			}
		}
		// Match receiver name to an explicit class/interface/struct owner (e.g., `this.store.Save()` -> `Store.Save`)
		if ownerMatches := matchOwnerByReceiver(recvBase, cf.Callee, cf.Arity, ff.Language, declsByOwnerBare); len(ownerMatches) == 1 {
			return ownerMatches[0], ProvenanceInferred, 0.88
		} else if len(ownerMatches) > 1 {
			return nil, ProvenanceAmbiguous, 0
		}
	}

	// 3. Direct bare call: check explicit symbol import first (handles barrel re-exports too!).
	if cf.Receiver == "" {
		if tgtFile, ok := importedTargetFiles[cf.Callee]; ok {
			orig := importedSymbolName[cf.Callee]
			if exp := fileExports[tgtFile][orig]; exp != nil {
				return exp, ProvenanceExtracted, 0.98
			}
			if m := pickCallable(declsByFileBare[tgtFile][orig], cf.Arity, ff.Language); m != nil {
				return m, ProvenanceExtracted, 0.98
			}
		}
		// Same-file function call (Guardrail #6298: for JS/TS never bind bare call to a class method!)
		if cands := declsByFileBare[ff.Path][cf.Callee]; len(cands) > 0 {
			var filtered []*Decl
			for _, d := range cands {
				if isJSOrTS(ff.Language) && d.Kind == DeclMethod && d.Owner != "" {
					continue
				}
				if isCallableDecl(d) {
					filtered = append(filtered, d)
				}
			}
			if m := pickCallable(filtered, cf.Arity, ff.Language); m != nil {
				return m, ProvenanceExtracted, 1.0
			}
		}
		// Same-package Go/Rust/Java/Kotlin/C# function call
		if cands := declsByPkgBare[ff.Package][cf.Callee]; len(cands) > 0 {
			var filtered []*Decl
			for _, d := range cands {
				if d.Language != ff.Language || !isCallableDecl(d) {
					continue
				}
				if d.Owner != "" && (isJSOrTS(ff.Language) || ff.Language == "go" || ff.Language == "python" || ff.Language == "ruby") {
					continue
				}
				filtered = append(filtered, d)
			}
			if len(filtered) == 1 {
				return filtered[0], ProvenanceExtracted, 0.96
			}
		}
	}

	// 4. Conservative receiver-qualified fallback when unique method exists in same language
	if cf.Receiver != "" {
		var sameLang []*Decl
		for _, d := range declsByBareGlobal[cf.Callee] {
			if d.Language == ff.Language && d.Kind == DeclMethod && d.Owner != "" {
				sameLang = append(sameLang, d)
			}
		}
		if len(sameLang) == 1 {
			return sameLang[0], ProvenanceInferred, 0.80
		}
	}
	return nil, "", 0
}

func buildBarrelExports(g *Graph, filesByPath map[string]*FileFacts, declsByFileBare map[string]map[string][]*Decl) map[string]map[string]*Decl {
	out := map[string]map[string]*Decl{}
	for p, byBare := range declsByFileBare {
		out[p] = map[string]*Decl{}
		for bare, list := range byBare {
			if len(list) > 0 {
				out[p][bare] = list[0]
			}
		}
	}
	// Fixed-point barrel propagation (`export * from './x'` and `export { A as B } from './y'`, up to 4 hops)
	for pass := 0; pass < 4; pass++ {
		changed := false
		for _, ff := range g.Files {
			if ff == nil || len(ff.Exports) == 0 {
				continue
			}
			if out[ff.Path] == nil {
				out[ff.Path] = map[string]*Decl{}
			}
			for _, ex := range ff.Exports {
				if ex.TypeOnly {
					continue
				}
				if ex.TargetPath == "" {
					if ex.LocalName != "" && ex.ExportedName != "" {
						if d := out[ff.Path][ex.LocalName]; d != nil && out[ff.Path][ex.ExportedName] == nil {
							out[ff.Path][ex.ExportedName] = d
							changed = true
						}
					}
					continue
				}
				tgt := resolveImportFile(ff.Path, ff.Language, ex.TargetPath, filesByPath)
				if tgt == "" {
					continue
				}
				if ex.IsStar {
					for k, d := range out[tgt] {
						if out[ff.Path][k] == nil {
							out[ff.Path][k] = d
							changed = true
						}
					}
				} else if ex.TargetName != "" && ex.ExportedName != "" {
					if d := out[tgt][ex.TargetName]; d != nil && out[ff.Path][ex.ExportedName] == nil {
						out[ff.Path][ex.ExportedName] = d
						changed = true
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	return out
}

func resolveImportFile(fromFile, lang, raw string, files map[string]*FileFacts) string {
	if raw == "" {
		return ""
	}
	dir := path.Dir(fromFile)
	// Relative JS/TS/Ruby/C imports
	if strings.HasPrefix(raw, ".") {
		joined := path.Clean(path.Join(dir, raw))
		// Strip .js -> try .ts/.tsx as TS ESM imports often write './foo.js'
		baseNoJS := strings.TrimSuffix(joined, ".js")
		candidates := []string{
			joined,
			joined + ".ts", joined + ".tsx", joined + ".js", joined + ".jsx", joined + ".mjs",
			baseNoJS + ".ts", baseNoJS + ".tsx",
			path.Join(joined, "index.ts"), path.Join(joined, "index.tsx"), path.Join(joined, "index.js"),
			joined + ".rb", joined + ".py", joined + ".h", joined + ".hpp",
		}
		for _, c := range candidates {
			if _, ok := files[c]; ok {
				return c
			}
		}
	}
	// Python dotted module: `services.orders` -> `services/orders.py`
	if lang == "python" {
		rel := strings.ReplaceAll(strings.TrimLeft(raw, "."), ".", "/")
		for _, c := range []string{rel + ".py", path.Join(rel, "__init__.py"), path.Join(dir, rel+".py")} {
			c = path.Clean(c)
			if _, ok := files[c]; ok {
				return c
			}
		}
	}
	// Rust crate::foo::bar -> src/foo/bar.rs or foo/bar.rs
	if lang == "rust" {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(raw, "crate::"), "self::")
		parts := strings.Split(trimmed, "::")
		for trim := 0; trim <= 1 && len(parts)-trim > 0; trim++ {
			rel := path.Join(parts[:len(parts)-trim]...)
			for _, c := range []string{rel + ".rs", path.Join("src", rel+".rs"), path.Join(rel, "mod.rs"), path.Join("src", rel, "mod.rs")} {
				c = path.Clean(c)
				if _, ok := files[c]; ok {
					return c
				}
			}
		}
	}
	// Direct header / alias / repo-relative match (`@/repo/store` -> `src/repo/store.ts`)
	if strings.HasPrefix(raw, "@/") || strings.HasPrefix(raw, "~/") {
		sub := raw[2:]
		for _, pfx := range []string{"", "src/"} {
			for _, ext := range []string{"", ".ts", ".tsx", ".js", "/index.ts"} {
				c := path.Clean(pfx + sub + ext)
				if _, ok := files[c]; ok {
					return c
				}
			}
		}
	}
	return ""
}

func resolveImportDir(fromFile, lang, raw string, declsByPkg map[string]map[string][]*Decl) string {
	if lang != "go" || raw == "" {
		return ""
	}
	// Match repo-local Go import path suffix against known package directories in corpus.
	// e.g. "github.com/acme/shop/internal/repo" matches pkg "internal/repo" or "repo".
	parts := strings.Split(strings.Trim(raw, "/"), "/")
	for i := 0; i < len(parts); i++ {
		cand := path.Join(parts[i:]...)
		if _, ok := declsByPkg[cand]; ok {
			return cand
		}
	}
	return ""
}

func matchOwnerByReceiver(recv, callee string, arity int, lang string, byOwner map[string]map[string][]*Decl) []*Decl {
	rlow := strings.ToLower(recv)
	if len(rlow) < 2 {
		return nil
	}
	var exact, suffix []*Decl
	for owner, methods := range byOwner {
		cands := methods[callee]
		if len(cands) == 0 {
			continue
		}
		olow := strings.ToLower(owner)
		var matched *Decl
		for _, d := range cands {
			if d.Language != lang {
				continue
			}
			if arity >= 0 && d.Arity >= 0 && (lang == "java" || lang == "kotlin" || lang == "csharp") && d.Arity != arity {
				continue
			}
			matched = d
			break
		}
		if matched == nil {
			continue
		}
		if olow == rlow || olow == "i"+rlow {
			exact = append(exact, matched)
		} else if strings.HasSuffix(olow, rlow) || strings.HasSuffix(rlow, olow) {
			suffix = append(suffix, matched)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return suffix
}

func findSingleTypeDecl(name, lang string, byBare map[string][]*Decl) *Decl {
	var hits []*Decl
	for _, d := range byBare[name] {
		if d.Language == lang && (d.Kind == DeclClass || d.Kind == DeclStruct || d.Kind == DeclInterface || d.Kind == DeclTrait) {
			hits = append(hits, d)
		}
	}
	if len(hits) == 1 {
		return hits[0]
	}
	return nil
}

func pickCallable(cands []*Decl, arity int, lang string) *Decl {
	var callables []*Decl
	for _, d := range cands {
		if isCallableDecl(d) {
			callables = append(callables, d)
		}
	}
	if len(callables) == 1 {
		return callables[0]
	}
	if len(callables) > 1 && arity >= 0 {
		var arityMatch []*Decl
		for _, d := range callables {
			if d.Arity == arity {
				arityMatch = append(arityMatch, d)
			}
		}
		if len(arityMatch) == 1 {
			return arityMatch[0]
		}
	}
	return nil
}

func isCallableDecl(d *Decl) bool {
	return d != nil && (d.Kind == DeclFunction || d.Kind == DeclMethod)
}

func isJSOrTS(lang string) bool {
	return lang == "typescript" || lang == "javascript"
}

func lastReceiverSegment(recv string) string {
	recv = strings.TrimSpace(recv)
	if i := strings.LastIndexAny(recv, ".:->"); i >= 0 {
		recv = recv[i+1:]
	}
	return strings.Trim(recv, "()*& ")
}

// propagateMultiHopEffects traverses resolved `calls` and `dispatches_to` edges
// across file and interface boundaries (up to DefaultMaxCallDepth hops) so
// handlers inherit all downstream DB/Redis/Kafka/HTTP/Queue/Tx effects.
func propagateMultiHopEffects(g *Graph) {
	// 1. Seed direct effects per declaration
	direct := map[string]*HandlerEffects{}
	ensure := func(id string) *HandlerEffects {
		if h, ok := direct[id]; ok {
			return h
		}
		h := &HandlerEffects{DeclID: id}
		if d := g.DeclsByID[id]; d != nil {
			h.Name = d.Name
			h.File = d.File
			h.StartLine = d.StartLine
			h.EndLine = d.EndLine
			h.Language = d.Language
			h.HasTx = d.HasTxAttr
		}
		direct[id] = h
		return h
	}

	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for i := range ff.Decls {
			d := &ff.Decls[i]
			if isCallableDecl(d) {
				ensure(d.ID)
			}
		}
		for _, ts := range ff.TxScopes {
			ensure(ts.CallerID).HasTx = true
		}
		for _, cf := range ff.Calls {
			h := ensure(cf.CallerID)
			if cf.InTx {
				h.HasTx = true
			}
			switch cf.Effect {
			case EffectDBRead:
				h.ReadsDB = true
			case EffectDBWrite:
				h.WritesDB = true
			case EffectRedis:
				h.UsesRedis = true
			case EffectKafkaProduce:
				h.UsesKafkaP = true
			case EffectKafkaConsume:
				h.UsesKafkaC = true
			case EffectQueueEnqueue:
				h.UsesQueue = true
			case EffectHTTPOutbound:
				h.UsesHTTP = true
			case EffectRPCOutbound:
				h.UsesRPC = true
			case EffectClockWall:
				h.UsesWallClk = true
			}
		}
	}

	// Build adjacency list of resolved call/dispatch edges.
	adj := map[string][]Edge{}
	for _, e := range g.Edges {
		if e.Relation == "calls" || e.Relation == "dispatches_to" {
			adj[e.From] = append(adj[e.From], e)
		}
	}

	// BFS from each callable declaration up to DefaultMaxCallDepth hops.
	for id, base := range direct {
		agg := *base
		visited := map[string]bool{id: true}
		type qItem struct {
			id       string
			depth    int
			inferred bool
		}
		queue := []qItem{{id: id, depth: 0}}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if cur.depth >= DefaultMaxCallDepth {
				continue
			}
			for _, e := range adj[cur.id] {
				if visited[e.To] {
					continue
				}
				visited[e.To] = true
				nextDepth := cur.depth + 1
				inf := cur.inferred || e.Provenance == ProvenanceInferred
				if sub, ok := direct[e.To]; ok {
					mergeEffects(&agg, sub, nextDepth, inf)
				}
				queue = append(queue, qItem{id: e.To, depth: nextDepth, inferred: inf})
			}
		}
		g.HandlerEffects[id] = &agg
	}
}

func mergeEffects(dst, src *HandlerEffects, depth int, viaInferred bool) {
	changed := false
	if src.ReadsDB && !dst.ReadsDB {
		dst.ReadsDB = true
		changed = true
	}
	if src.WritesDB && !dst.WritesDB {
		dst.WritesDB = true
		changed = true
	}
	if src.UsesRedis && !dst.UsesRedis {
		dst.UsesRedis = true
		changed = true
	}
	if src.UsesKafkaP && !dst.UsesKafkaP {
		dst.UsesKafkaP = true
		changed = true
	}
	if src.UsesKafkaC && !dst.UsesKafkaC {
		dst.UsesKafkaC = true
		changed = true
	}
	if src.UsesQueue && !dst.UsesQueue {
		dst.UsesQueue = true
		changed = true
	}
	if src.UsesHTTP && !dst.UsesHTTP {
		dst.UsesHTTP = true
		changed = true
	}
	if src.UsesRPC && !dst.UsesRPC {
		dst.UsesRPC = true
		changed = true
	}
	if src.UsesWallClk && !dst.UsesWallClk {
		dst.UsesWallClk = true
		changed = true
	}
	if src.HasTx && !dst.HasTx {
		dst.HasTx = true
		changed = true
	}
	if changed {
		if depth > dst.MaxHopDepth {
			dst.MaxHopDepth = depth
		}
		if viaInferred {
			dst.ViaInferred = true
		}
		if src.Name != "" {
			dst.CalleeChain = appendUniqueStrings(dst.CalleeChain, src.Name)
		}
	}
}
