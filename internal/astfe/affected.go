package astfe

import (
	"bufio"
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DiffHunk identifies an edited line range in one repository-relative source file.
type DiffHunk struct {
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// AffectedSymbol is a symbol transitively impacted by one or more PR diff hunks.
type AffectedSymbol struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	File       string     `json:"file"`
	StartLine  int        `json:"start_line"`
	EndLine    int        `json:"end_line"`
	Depth      int        `json:"depth"`
	Via        string     `json:"via"`
	Provenance Provenance `json:"provenance"`
}

// AffectedEntrypoint is an upstream service entrypoint (HTTP route, Kafka topic,
// gRPC method, handler) reachable from edited symbols via reverse BFS.
type AffectedEntrypoint struct {
	Kind        string `json:"kind"`
	Method      string `json:"method,omitempty"`
	Path        string `json:"path"`
	Source      string `json:"source"` // e.g. "http:POST /v1/orders" or "kafka:events_raw"
	HandlerName string `json:"handler_name,omitempty"`
	File        string `json:"file"`
	Line        int    `json:"line"`
	Depth       int    `json:"depth"`
}

// AffectedReport is the output of ComputeAffected / `kavach affected --json`.
type AffectedReport struct {
	Hunks               []DiffHunk           `json:"hunks"`
	DirectlyEdited      []AffectedSymbol     `json:"directly_edited"`
	AffectedSymbols     []AffectedSymbol     `json:"affected_symbols"`
	AffectedEntrypoints []AffectedEntrypoint `json:"affected_entrypoints"`
	EditedBranches      []BranchBlock        `json:"edited_branches"`
	FaultTargets        []FaultTarget        `json:"fault_targets,omitempty"`
}

var reUnifiedHunk = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ParseUnifiedDiff parses standard `git diff` / `git diff -U0` output into DiffHunks.
func ParseUnifiedDiff(diffBytes []byte) []DiffHunk {
	var hunks []DiffHunk
	curFile := ""
	sc := bufio.NewScanner(bytes.NewReader(diffBytes))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "+++ b/") {
			curFile = filepath.ToSlash(strings.TrimPrefix(line, "+++ b/"))
			continue
		}
		if strings.HasPrefix(line, "+++ ") && !strings.HasPrefix(line, "+++ /dev/null") {
			curFile = filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(line, "+++ "), "b/"))
			continue
		}
		if curFile == "" {
			continue
		}
		if m := reUnifiedHunk.FindStringSubmatch(line); len(m) >= 2 {
			start, err := strconv.Atoi(m[1])
			if err != nil || start <= 0 {
				continue
			}
			count := 1
			if len(m) >= 3 && m[2] != "" {
				if c, err := strconv.Atoi(m[2]); err == nil {
					count = c
				}
			}
			if count == 0 {
				count = 1 // pure deletion anchor line
			}
			hunks = append(hunks, DiffHunk{
				File:      curFile,
				StartLine: start,
				EndLine:   start + count - 1,
			})
		}
	}
	return hunks
}

// ParseHunkSpec parses "path/to/file.go:10-25" or "path/to/file.go:10" into a DiffHunk.
func ParseHunkSpec(spec string) (DiffHunk, error) {
	spec = strings.TrimSpace(spec)
	colon := strings.LastIndexByte(spec, ':')
	if colon <= 0 || colon == len(spec)-1 {
		return DiffHunk{}, fmt.Errorf("invalid hunk %q (want file:line or file:start-end)", spec)
	}
	file := filepath.ToSlash(strings.TrimPrefix(spec[:colon], "./"))
	span := spec[colon+1:]
	if dash := strings.IndexByte(span, '-'); dash > 0 {
		s, err1 := strconv.Atoi(span[:dash])
		e, err2 := strconv.Atoi(span[dash+1:])
		if err1 != nil || err2 != nil || s <= 0 || e < s {
			return DiffHunk{}, fmt.Errorf("invalid line range in hunk %q", spec)
		}
		return DiffHunk{File: file, StartLine: s, EndLine: e}, nil
	}
	ln, err := strconv.Atoi(span)
	if err != nil || ln <= 0 {
		return DiffHunk{}, fmt.Errorf("invalid line number in hunk %q", spec)
	}
	return DiffHunk{File: file, StartLine: ln, EndLine: ln}, nil
}

// ComputeAffected walks reverse `calls`, `dispatches_to`, `implements`, and `imports`
// edges via BFS from every declaration overlapping `hunks` to identify:
//  1. Every upstream affected symbol (with depth & provenance)
//  2. Every upstream affected entrypoint (for filtering 7-day .kar vault replays in --simulate-pr)
//  3. Every edited AST branch block overlapping the diff (for uncovered_patch_branch gating)
func ComputeAffected(g *Graph, hunks []DiffHunk) *AffectedReport {
	rep := &AffectedReport{
		Hunks:               append([]DiffHunk(nil), hunks...),
		DirectlyEdited:      []AffectedSymbol{},
		AffectedSymbols:     []AffectedSymbol{},
		AffectedEntrypoints: []AffectedEntrypoint{},
		EditedBranches:      []BranchBlock{},
	}
	if g == nil || len(hunks) == 0 {
		return rep
	}

	// Normalize hunks
	normHunks := make([]DiffHunk, len(hunks))
	for i, h := range hunks {
		h.File = filepath.ToSlash(strings.TrimPrefix(h.File, "./"))
		if h.EndLine < h.StartLine {
			h.EndLine = h.StartLine
		}
		normHunks[i] = h
	}
	rep.Hunks = normHunks

	exactFilePresent := map[string]bool{}
	for _, ff := range g.Files {
		if ff == nil {
			continue
		}
		exactFilePresent[filepath.ToSlash(strings.TrimPrefix(ff.Path, "./"))] = true
	}

	overlapsHunk := func(file string, start, end int) bool {
		nf := filepath.ToSlash(strings.TrimPrefix(file, "./"))
		for _, h := range normHunks {
			matched := nf == h.File
			if !matched && !exactFilePresent[h.File] {
				matched = strings.HasSuffix(nf, "/"+h.File) || strings.HasSuffix(h.File, "/"+nf)
			}
			if matched && end >= h.StartLine && start <= h.EndLine {
				return true
			}
		}
		return false
	}

	// 1. Seed directly edited declarations & edited AST branch blocks.
	type bfsItem struct {
		id         string
		depth      int
		via        string
		provenance Provenance
	}
	visited := map[string]int{} // declID -> min depth
	var queue []bfsItem

	for _, ff := range g.Files {
		if ff == nil || ff.SkippedReason != "" {
			continue
		}
		for i := range ff.Decls {
			d := &ff.Decls[i]
			if !isCallableDecl(d) {
				continue
			}
			if overlapsHunk(d.File, d.StartLine, d.EndLine) {
				if _, seen := visited[d.ID]; !seen {
					visited[d.ID] = 0
					sym := AffectedSymbol{
						ID:         d.ID,
						Name:       d.Name,
						File:       d.File,
						StartLine:  d.StartLine,
						EndLine:    d.EndLine,
						Depth:      0,
						Via:        "direct_edit",
						Provenance: ProvenanceExtracted,
					}
					rep.DirectlyEdited = append(rep.DirectlyEdited, sym)
					rep.AffectedSymbols = append(rep.AffectedSymbols, sym)
					queue = append(queue, bfsItem{id: d.ID, depth: 0, via: "direct_edit", provenance: ProvenanceExtracted})
				}
			}
		}
		for _, br := range ff.Branches {
			if overlapsHunk(br.File, br.StartLine, br.EndLine) {
				rep.EditedBranches = append(rep.EditedBranches, br)
			}
		}
	}

	// Build reverse adjacency across calls, dispatches_to, implements, embeds.
	revAdj := map[string][]Edge{}
	for _, e := range g.Edges {
		switch e.Relation {
		case "calls", "dispatches_to", "implements", "embeds":
			revAdj[e.To] = append(revAdj[e.To], e)
		}
	}

	// 2. Reverse BFS from directly edited symbols up to DefaultMaxCallDepth hops.
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= DefaultMaxCallDepth {
			continue
		}
		for _, e := range revAdj[cur.id] {
			nextDepth := cur.depth + 1
			if prevDepth, ok := visited[e.From]; ok && prevDepth <= nextDepth {
				continue
			}
			visited[e.From] = nextDepth
			prov := e.Provenance
			if cur.provenance == ProvenanceInferred {
				prov = ProvenanceInferred
			}
			if d := g.DeclsByID[e.From]; d != nil {
				rep.AffectedSymbols = append(rep.AffectedSymbols, AffectedSymbol{
					ID:         d.ID,
					Name:       d.Name,
					File:       d.File,
					StartLine:  d.StartLine,
					EndLine:    d.EndLine,
					Depth:      nextDepth,
					Via:        e.Relation,
					Provenance: prov,
				})
			}
			queue = append(queue, bfsItem{id: e.From, depth: nextDepth, via: e.Relation, provenance: prov})
		}
	}

	// 3. Map affected symbols to upstream Entrypoints!
	seenEP := map[string]bool{}
	for _, ep := range g.Entrypoints {
		depth, hit := visited[ep.HandlerID]
		if !hit && ep.HandlerName != "" {
			// Match by handler bare name if HandlerID wasn't bound
			for id, d := range visited {
				if decl := g.DeclsByID[id]; decl != nil && (decl.Name == ep.HandlerName || decl.BareName == ep.HandlerName) {
					depth, hit = d, true
					break
				}
			}
		}
		if !hit {
			continue
		}
		src := formatEntrypointSource(ep)
		if seenEP[src] {
			continue
		}
		seenEP[src] = true
		rep.AffectedEntrypoints = append(rep.AffectedEntrypoints, AffectedEntrypoint{
			Kind:        ep.Kind,
			Method:      ep.Method,
			Path:        ep.Path,
			Source:      src,
			HandlerName: ep.HandlerName,
			File:        ep.File,
			Line:        ep.Line,
			Depth:       depth,
		})
	}

	// Also surface affected FaultTargets overlapping any impacted symbol!
	for _, ft := range g.FaultTargets {
		if _, ok := visited[ft.CallerID]; ok {
			rep.FaultTargets = append(rep.FaultTargets, ft)
		}
	}

	sort.SliceStable(rep.AffectedSymbols, func(i, j int) bool {
		if rep.AffectedSymbols[i].Depth != rep.AffectedSymbols[j].Depth {
			return rep.AffectedSymbols[i].Depth < rep.AffectedSymbols[j].Depth
		}
		return rep.AffectedSymbols[i].ID < rep.AffectedSymbols[j].ID
	})
	sort.SliceStable(rep.AffectedEntrypoints, func(i, j int) bool {
		if rep.AffectedEntrypoints[i].Depth != rep.AffectedEntrypoints[j].Depth {
			return rep.AffectedEntrypoints[i].Depth < rep.AffectedEntrypoints[j].Depth
		}
		return rep.AffectedEntrypoints[i].Source < rep.AffectedEntrypoints[j].Source
	})
	return rep
}

func formatEntrypointSource(ep EntrypointFact) string {
	switch ep.Kind {
	case "kafka":
		if strings.HasPrefix(ep.Path, "kafka:") {
			return ep.Path
		}
		return "kafka:" + ep.Path
	case "grpc":
		return "grpc:" + ep.Path
	case "http":
		if ep.Method != "" {
			return "http:" + ep.Method + " " + ep.Path
		}
		return "http:" + ep.Path
	default:
		if ep.Kind != "" {
			return ep.Kind + ":" + ep.Path
		}
		return ep.Path
	}
}
