package astfe

// Interface/trait dispatch resolvers inspired by Graphify v8's
// resolver_registry.py, interface_dispatch.py, go_dispatch.py, and java_dispatch.py.
//
// Each language dispatcher is gated by language presence in the corpus and only
// emits INFERRED `dispatches_to` edges when the mapping passes strict safety guards
// (never guessing when too many unrelated types match).

const maxImplicitGoImplementers = 10

type languageDispatcher struct {
	name      string
	languages map[string]bool
	run       func(g *Graph, addEdge func(Edge))
}

var dispatchRegistry = []languageDispatcher{
	{
		name:      "go_structural_interface",
		languages: map[string]bool{"go": true},
		run:       resolveGoInterfaceDispatch,
	},
	{
		name:      "oop_explicit_implements",
		languages: map[string]bool{"typescript": true, "java": true, "kotlin": true, "csharp": true, "php": true, "rust": true},
		run:       resolveExplicitImplementsDispatch,
	},
}

func runLanguageDispatchers(g *Graph, addEdge func(Edge)) {
	present := map[string]bool{}
	for _, ff := range g.Files {
		if ff != nil && ff.SkippedReason == "" && ff.Language != "" {
			present[ff.Language] = true
		}
	}
	for _, disp := range dispatchRegistry {
		active := false
		for lang := range disp.languages {
			if present[lang] {
				active = true
				break
			}
		}
		if active {
			disp.run(g, addEdge)
		}
	}
}

// resolveGoInterfaceDispatch implements Graphify v8's exact Go structural
// interface dispatch rules (go_dispatch.py):
//   - Skip empty interfaces (`any`/`interface{}`).
//   - Skip interfaces embedding external-to-corpus interfaces (e.g. io.Reader).
//   - Unexported required methods restrict matching types to the same package.
//   - Skip interfaces satisfied by > 10 types (avoids Close/String noise).
func resolveGoInterfaceDispatch(g *Graph, addEdge func(Edge)) {
	// Index interfaces, structs, and their owned methods.
	ifaces := map[string]*Decl{}      // ifaceID -> Decl
	ifaceByName := map[string]*Decl{} // bare name -> Decl (when unique in corpus)
	ifaceNameCount := map[string]int{}
	methodsByOwner := map[string]map[string]*Decl{} // ownerName -> methodBare -> Decl
	ownerPkg := map[string]string{}

	for _, d := range g.DeclsByID {
		if d.Language != "go" {
			continue
		}
		switch d.Kind {
		case DeclInterface:
			ifaces[d.ID] = d
			ifaceNameCount[d.BareName]++
			ifaceByName[d.BareName] = d
			ownerPkg[d.BareName] = d.Package
		case DeclStruct:
			ownerPkg[d.BareName] = d.Package
		case DeclMethod:
			if d.Owner != "" {
				if methodsByOwner[d.Owner] == nil {
					methodsByOwner[d.Owner] = map[string]*Decl{}
				}
				methodsByOwner[d.Owner][d.BareName] = d
				if ownerPkg[d.Owner] == "" {
					ownerPkg[d.Owner] = d.Package
				}
			}
		}
	}

	// Compute complete required method set for each Go interface (including embedded corpus interfaces).
	var requiredMethods func(iface *Decl, visiting map[string]bool) (map[string]*Decl, bool)
	requiredMethods = func(iface *Decl, visiting map[string]bool) (map[string]*Decl, bool) {
		if visiting[iface.ID] {
			return nil, false
		}
		visiting[iface.ID] = true
		req := map[string]*Decl{}
		for name, md := range methodsByOwner[iface.BareName] {
			req[name] = md
		}
		for _, emb := range iface.Embeds {
			if ifaceNameCount[emb] != 1 {
				return nil, false // external or ambiguous embedded interface -> skip
			}
			sub, ok := requiredMethods(ifaceByName[emb], visiting)
			if !ok {
				return nil, false
			}
			for k, v := range sub {
				req[k] = v
			}
		}
		return req, len(req) > 0
	}

	for _, iface := range ifaces {
		req, ok := requiredMethods(iface, map[string]bool{})
		if !ok {
			continue
		}
		hasUnexported := false
		for _, md := range req {
			if !md.Exported {
				hasUnexported = true
				break
			}
		}

		// Find all concrete Go types owning every required method name.
		var implOwners []string
		for owner, mset := range methodsByOwner {
			if owner == iface.BareName {
				continue
			}
			// Skip other interfaces
			if candIf, isIf := ifaceByName[owner]; isIf && candIf != nil && ifaceNameCount[owner] == 1 {
				continue
			}
			if hasUnexported && ownerPkg[owner] != iface.Package {
				continue
			}
			satisfies := true
			for reqName := range req {
				if mset[reqName] == nil {
					satisfies = false
					break
				}
			}
			if satisfies {
				implOwners = append(implOwners, owner)
			}
		}

		if len(implOwners) == 0 || len(implOwners) > maxImplicitGoImplementers {
			continue
		}
		conf := dispatchConfidence(len(implOwners))
		for _, implOwner := range implOwners {
			for reqName, ifaceMethod := range req {
				if implMethod := methodsByOwner[implOwner][reqName]; implMethod != nil {
					addEdge(Edge{
						From:       ifaceMethod.ID,
						To:         implMethod.ID,
						Relation:   "dispatches_to",
						Provenance: ProvenanceInferred,
						Confidence: conf,
						File:       ifaceMethod.File,
						Line:       ifaceMethod.StartLine,
					})
				}
			}
		}
	}
}

// resolveExplicitImplementsDispatch connects interface/trait methods to concrete
// implementing methods across TypeScript, Java, Kotlin, C#, PHP, and Rust.
// Uses arity matching for overloaded OOP languages (Java, Kotlin, C#).
func resolveExplicitImplementsDispatch(g *Graph, addEdge func(Edge)) {
	// Map interface/trait ID -> set of implementing class/struct IDs from `implements` edges.
	implsByIface := map[string][]*Decl{}
	for _, e := range g.Edges {
		if e.Relation != "implements" {
			continue
		}
		src := g.DeclsByID[e.From]
		tgt := g.DeclsByID[e.To]
		if src == nil || tgt == nil || src.Language != tgt.Language {
			continue
		}
		implsByIface[tgt.ID] = append(implsByIface[tgt.ID], src)
	}
	if len(implsByIface) == 0 {
		return
	}

	// Index methods by (language, ownerBareName) -> []*Decl
	methodsByLangOwner := map[string]map[string][]*Decl{}
	for _, d := range g.DeclsByID {
		if d.Kind != DeclMethod || d.Owner == "" {
			continue
		}
		if methodsByLangOwner[d.Language] == nil {
			methodsByLangOwner[d.Language] = map[string][]*Decl{}
		}
		methodsByLangOwner[d.Language][d.Owner] = append(methodsByLangOwner[d.Language][d.Owner], d)
	}

	for ifaceID, impls := range implsByIface {
		iface := g.DeclsByID[ifaceID]
		if iface == nil || len(impls) == 0 || len(impls) > maxImplicitGoImplementers {
			continue
		}
		ifaceMethods := methodsByLangOwner[iface.Language][iface.BareName]
		if len(ifaceMethods) == 0 {
			continue
		}
		matchArity := iface.Language == "java" || iface.Language == "kotlin" || iface.Language == "csharp"
		conf := dispatchConfidence(len(impls))

		for _, im := range ifaceMethods {
			for _, implType := range impls {
				var matches []*Decl
				for _, cm := range methodsByLangOwner[implType.Language][implType.BareName] {
					if cm.BareName != im.BareName {
						continue
					}
					if matchArity && im.Arity >= 0 && cm.Arity >= 0 && im.Arity != cm.Arity {
						continue
					}
					matches = append(matches, cm)
				}
				if len(matches) == 1 {
					addEdge(Edge{
						From:       im.ID,
						To:         matches[0].ID,
						Relation:   "dispatches_to",
						Provenance: ProvenanceInferred,
						Confidence: conf,
						File:       im.File,
						Line:       im.StartLine,
					})
				}
			}
		}
	}
}

func dispatchConfidence(implCount int) float64 {
	switch {
	case implCount <= 1:
		return 0.85
	case implCount <= 3:
		return 0.75
	default:
		return 0.65
	}
}
