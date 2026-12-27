package astfe

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"sort"
	"strings"
)

// ExtractVocabFromDir builds a domain vocabulary dictionary from a directory on disk.
func ExtractVocabFromDir(dir string, opts BuildOptions) (*VocabDict, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	return ExtractVocabFromFS(os.DirFS(dir), opts)
}

// ExtractVocabFromFS builds a domain vocabulary dictionary from an fs.FS.
func ExtractVocabFromFS(fsys fs.FS, opts BuildOptions) (*VocabDict, error) {
	g, err := BuildFS(fsys, opts)
	if err != nil {
		return nil, err
	}
	return g.Vocab, nil
}

// extractVocabFromGraph synthesizes per-field and per-entrypoint domain literals
// plus optional struct-field seed values from all extracted BranchLiterals & StructFields.
func extractVocabFromGraph(g *Graph) *VocabDict {
	out := &VocabDict{
		Version:        1,
		Fields:         map[string][]json.RawMessage{},
		OptionalFields: map[string]json.RawMessage{},
		FieldSiblings:  map[string][]string{},
		ByEntrypoint:   map[string]map[string][]json.RawMessage{},
	}
	if g == nil {
		return out
	}

	// Priority order: switch/match/enum/zod/proto/sql_check before eq_guard so
	// high-signal domain operations appear first when bounded by MaxCandidates.
	type rankedLit struct {
		prio int
		bl   BranchLiteral
	}
	var allLits []rankedLit
	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for _, bl := range ff.BranchLiterals {
			p := sourceKindPriority(bl.SourceKind)
			allLits = append(allLits, rankedLit{prio: p, bl: bl})
		}
	}
	sort.SliceStable(allLits, func(i, j int) bool {
		if allLits[i].prio != allLits[j].prio {
			return allLits[i].prio < allLits[j].prio
		}
		if allLits[i].bl.FieldHint != allLits[j].bl.FieldHint {
			return allLits[i].bl.FieldHint < allLits[j].bl.FieldHint
		}
		return allLits[i].bl.Line < allLits[j].bl.Line
	})

	// Build caller -> entrypoint reachability map if resolved edges exist.
	revEdges := map[string][]string{}
	for _, e := range g.Edges {
		if e.Relation == "calls" || e.Relation == "dispatches_to" {
			revEdges[e.To] = append(revEdges[e.To], e.From)
		}
	}
	epByHandler := map[string]string{}
	for _, ep := range g.Entrypoints {
		label := ep.Path
		if ep.Method != "" {
			label = ep.Method + " " + ep.Path
		}
		if ep.HandlerID != "" {
			epByHandler[ep.HandlerID] = label
		}
	}

	for _, rl := range allLits {
		field := normalizeFieldHint(rl.bl.FieldHint)
		if field == "" || isIgnoredVocabField(field) {
			continue
		}
		for _, val := range rl.bl.Values {
			raw, ok := encodeVocabValue(val, rl.bl.ValueKind)
			if !ok {
				continue
			}
			out.Fields[field] = appendUniqueRaw(out.Fields[field], raw, 12)
			// Attribute to enclosing caller & upstream entrypoints when known
			if rl.bl.CallerID != "" {
				epLabels := upstreamEntrypoints(rl.bl.CallerID, epByHandler, revEdges)
				if len(epLabels) == 0 {
					epLabels = []string{callerFuncName(rl.bl.CallerID)}
				}
				for _, ep := range epLabels {
					if out.ByEntrypoint[ep] == nil {
						out.ByEntrypoint[ep] = map[string][]json.RawMessage{}
					}
					out.ByEntrypoint[ep][field] = appendUniqueRaw(out.ByEntrypoint[ep][field], raw, 12)
				}
			}
		}
	}

	// Harvest optional/nullable struct fields (e.g., "coupon" in orders.Handle)
	// so fieldMutationsWith can test adding fields omitted from short recordings!
	fieldCheckedInBranch := map[string]bool{}
	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for _, bl := range ff.BranchLiterals {
			fieldCheckedInBranch[normalizeFieldHint(bl.FieldHint)] = true
		}
	}
	// Group struct fields by owner/caller so we can link present fields (like "items")
	// to their same-struct optional siblings (like "coupon").
	ownerFields := map[string][]string{}
	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for _, sf := range ff.StructFields {
			key := normalizeFieldHint(sf.JSONName)
			if key == "" || isIgnoredVocabField(key) {
				continue
			}
			scopeKey := sf.File + "::" + sf.Owner + "::" + sf.CallerID
			ownerFields[scopeKey] = appendUniqueStrings(ownerFields[scopeKey], key)
			// Prefer fields explicitly referenced in branch conditions (like ev.Coupon == "")
			// or marked optional/omitempty.
			if !sf.Optional && !fieldCheckedInBranch[key] {
				continue
			}
			if _, exists := out.OptionalFields[key]; exists {
				continue
			}
			// If we already discovered concrete literals for this field, use the first one!
			if vals := out.Fields[key]; len(vals) > 0 {
				out.OptionalFields[key] = vals[0]
				continue
			}
			out.OptionalFields[key] = defaultSeedForType(key, sf.FieldType)
		}
	}
	for _, fields := range ownerFields {
		var optInScope []string
		for _, k := range fields {
			if _, isOpt := out.OptionalFields[k]; isOpt {
				optInScope = append(optInScope, k)
			}
		}
		if len(optInScope) == 0 {
			continue
		}
		for _, k := range fields {
			for _, optK := range optInScope {
				if optK != k {
					out.FieldSiblings[k] = appendUniqueStrings(out.FieldSiblings[k], optK)
				}
			}
		}
	}

	return out
}

func sourceKindPriority(kind string) int {
	switch kind {
	case "switch", "match":
		return 1
	case "enum", "zod", "proto", "sql_check":
		return 2
	case "eq_guard":
		return 3
	default:
		return 4
	}
}

func isIgnoredVocabField(field string) bool {
	switch field {
	case "err", "error", "ok", "len", "cap", "nil", "true", "false", "id", "msg", "message", "path", "url", "host", "port":
		return true
	}
	return len(field) <= 1
}

func encodeVocabValue(val, kind string) (json.RawMessage, bool) {
	val = strings.TrimSpace(val)
	if val == "" || len(val) > 64 {
		return nil, false
	}
	switch kind {
	case "number":
		raw := json.RawMessage(val)
		if json.Valid(raw) {
			return raw, true
		}
	case "bool":
		if val == "true" || val == "false" {
			return json.RawMessage(val), true
		}
	}
	b, err := json.Marshal(val)
	if err != nil {
		return nil, false
	}
	return json.RawMessage(b), true
}

func defaultSeedForType(key, ftype string) json.RawMessage {
	switch ftype {
	case "number":
		return json.RawMessage("1")
	case "bool":
		return json.RawMessage("true")
	case "array":
		return json.RawMessage(`["item"]`)
	case "object":
		return json.RawMessage(`{}`)
	default:
		b, _ := json.Marshal(key + "-1")
		return json.RawMessage(b)
	}
}

func appendUniqueRaw(dst []json.RawMessage, val json.RawMessage, maxLen int) []json.RawMessage {
	if maxLen > 0 && len(dst) >= maxLen {
		return dst
	}
	for _, cur := range dst {
		if bytes.Equal(cur, val) {
			return dst
		}
	}
	return append(dst, val)
}

func upstreamEntrypoints(startID string, epByHandler map[string]string, rev map[string][]string) []string {
	visited := map[string]bool{startID: true}
	queue := []string{startID}
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if ep, ok := epByHandler[cur]; ok {
			out = appendUniqueStrings(out, ep)
		}
		for _, prev := range rev[cur] {
			if !visited[prev] {
				visited[prev] = true
				queue = append(queue, prev)
			}
		}
	}
	return out
}

// Stub hooks replaced in Wave 2 (resolve.go) and Wave 3 (seams.go) — kept cleanly
// in separate files so Wave 1 compiles and passes tests independently!
var (
	resolveGraphHook        func(g *Graph)
	extractFaultTargetsHook func(g *Graph) []FaultTarget
)

func resolveGraph(g *Graph) {
	if resolveGraphHook != nil {
		resolveGraphHook(g)
	}
}

func extractFaultTargetsFromGraph(g *Graph) []FaultTarget {
	if extractFaultTargetsHook != nil {
		return extractFaultTargetsHook(g)
	}
	return nil
}
