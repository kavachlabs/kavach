package atlas

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/astfe"
	kmapcore "github.com/kavachlabs/kavach/internal/kmap/core"
	onboardcore "github.com/kavachlabs/kavach/internal/onboard/core"
)

// AnalyzeDir scans a local repository directory on disk in a single pass and
// produces an AtlasBundleV2 payload.
func AnalyzeDir(dir string, opts AnalyzeOptions) (*BundleV2, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(absDir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", absDir)
	}
	if opts.Name == "" && opts.Repo == "" {
		opts.Name = filepath.Base(absDir)
	}
	return AnalyzeFS(os.DirFS(absDir), opts)
}

// AnalyzeFS scans an in-memory or disk fs.FS repository in a single pass and
// produces an AtlasBundleV2 payload matching §5.5.
func AnalyzeFS(fsys fs.FS, opts AnalyzeOptions) (*BundleV2, error) {
	if fsys == nil {
		return nil, errors.New("fsys must not be nil")
	}
	start := time.Now()

	cleanSub, err := CleanSubpath(opts.Subpath)
	if err != nil {
		return nil, err
	}

	owner := strings.TrimSpace(opts.Owner)
	name := strings.TrimSpace(opts.Name)
	if opts.Repo != "" {
		o, n, ok := ParseRepoSlug(opts.Repo)
		if !ok {
			return nil, fmt.Errorf("invalid repo slug %q (expected owner/repo)", opts.Repo)
		}
		if owner == "" {
			owner = o
		}
		if name == "" {
			name = n
		}
	}

	discovered, err := onboardcore.DiscoverServicesFS(fsys)
	if err != nil {
		return nil, fmt.Errorf("discover services: %w", err)
	}

	selectedSubpath := cleanSub
	if selectedSubpath == "" && len(discovered) > 0 {
		selectedSubpath = discovered[0].Subpath
	}

	if selectedSubpath != "" {
		st, statErr := fs.Stat(fsys, selectedSubpath)
		if statErr != nil || !st.IsDir() {
			return nil, fmt.Errorf("subpath %q not found in repository", selectedSubpath)
		}
	}

	serviceFS := fsys
	if selectedSubpath != "" {
		sub, subErr := fs.Sub(fsys, selectedSubpath)
		if subErr != nil {
			return nil, fmt.Errorf("open subpath %q: %w", selectedSubpath, subErr)
		}
		serviceFS = sub
	}

	// If the selected subpath is a discovered service root, mask any nested
	// child service directories so subservices don't bleed into the parent scan.
	discoveredDirs := make([]string, 0, len(discovered))
	selectedIsDiscovered := false
	targetDirKey := selectedSubpath
	if targetDirKey == "" {
		targetDirKey = "."
	}
	for _, svc := range discovered {
		d := svc.Subpath
		if d == "" {
			d = "."
		}
		discoveredDirs = append(discoveredDirs, d)
		if d == targetDirKey {
			selectedIsDiscovered = true
		}
	}
	if selectedIsDiscovered {
		if excluded := childServiceDirs(targetDirKey, discoveredDirs); len(excluded) > 0 {
			serviceFS = &maskedFS{base: serviceFS, skipDirs: excluded}
		}
	}

	rootLabel := selectedSubpath
	if rootLabel == "" {
		rootLabel = name
	}
	if rootLabel == "" {
		rootLabel = "service"
	}

	astGraph, _ := astfe.BuildFS(serviceFS, astfe.BuildOptions{})

	docRep, err := onboardcore.ScanRepoFS(serviceFS, rootLabel)
	if err != nil {
		return nil, fmt.Errorf("scan repo: %w", err)
	}
	atlasRuleKinds := []string{
		onboardcore.RuleKindSchema,
		onboardcore.RuleKindState,
		onboardcore.RuleKindWrites,
		onboardcore.RuleKindTransport,
		onboardcore.RuleKindClock,
		onboardcore.RuleKindTests,
	}
	rulesRep, err := onboardcore.ScanRulesFS(serviceFS, atlasRuleKinds)
	if err != nil {
		return nil, fmt.Errorf("scan rules: %w", err)
	}

	serviceName := docRep.Service
	if serviceName == "" {
		serviceName = name
	}
	if serviceName == "" {
		serviceName = "service"
	}
	if name == "" {
		name = serviceName
	}

	title := serviceName
	if owner != "" && name != "" {
		title = owner + "/" + name
		if selectedSubpath != "" {
			title += " (" + selectedSubpath + ")"
		}
	}

	extDrivers := make([]kmapcore.ExtractedDriver, 0, len(docRep.Drivers))
	driversOut := make([]DriverSummary, 0, len(docRep.Drivers))
	for _, d := range docRep.Drivers {
		extDrivers = append(extDrivers, kmapcore.ExtractedDriver{
			Name:     d.Name,
			Language: d.Language,
			Category: d.Category,
			Adapter:  d.Adapter,
		})
		driversOut = append(driversOut, DriverSummary{
			Name:     d.Name,
			Language: d.Language,
			Category: d.Category,
			Adapter:  d.Adapter,
			Version:  d.Version,
		})
	}

	hasSchemaFinding := false
	hasBackendFinding := false
	extFindings := make([]kmapcore.ExtractedFinding, 0, len(rulesRep.Findings))
	for _, f := range rulesRep.Findings {
		if f.Kind == onboardcore.RuleKindSchema {
			hasSchemaFinding = true
		} else if f.Kind == onboardcore.RuleKindWrites || f.Kind == onboardcore.RuleKindTransport {
			hasBackendFinding = true
		}
		extFindings = append(extFindings, kmapcore.ExtractedFinding{
			Kind:          f.Kind,
			RuleID:        f.RuleID,
			File:          f.File,
			Line:          f.Line,
			Confidence:    f.Confidence,
			Summary:       f.Summary,
			Quote:         f.Quote,
			SuggestedRule: f.SuggestedRule,
		})
	}

	hasExplicitInv := false
	if rawInv, err := fs.ReadFile(serviceFS, ".kavach/invariants.yaml"); err == nil && strings.Contains(string(rawInv), "name:") {
		hasExplicitInv = true
	}

	hasStatefulAST := false
	if astGraph != nil {
		for _, he := range astGraph.HandlerEffects {
			if he != nil && (he.ReadsDB || he.WritesDB || he.UsesRedis || he.UsesKafkaP || he.UsesKafkaC || he.UsesQueue) {
				hasStatefulAST = true
				break
			}
		}
	}

	hasStatefulDrv := onboardcore.HasStatefulDrivers(docRep.Drivers)
	isNextOrHTTPOnly := hasHTTPOrNextOnly(docRep.Drivers) && !hasStatefulDrv && !hasStatefulAST
	statefulSupported := hasStatefulDrv || hasExplicitInv || hasSchemaFinding || hasStatefulAST ||
		(!isNextOrHTTPOnly && docRep.Language != onboardcore.LangTypeScript && docRep.Language != onboardcore.LangUnknown && hasBackendFinding)

	genVersion := opts.Version
	if genVersion == "" {
		genVersion = AnalyzerVersion
	}

	var model *kmapcore.Model
	var invNodes []kmapcore.Node
	var selectedInvNodes []kmapcore.Node
	var invNames []string
	var proofCounts ProofStateCounts
	catCounts := map[string]int{}

	if !statefulSupported {
		model = &kmapcore.Model{
			Version:   1,
			Generator: "kavach " + genVersion,
			Title:     title,
			Summary:   fmt.Sprintf("No stateful backend drivers or schema invariants detected in %s (%s)", serviceName, docRep.Language),
			Groups:    []kmapcore.Group{},
			Nodes:     []kmapcore.Node{},
			Edges:     []kmapcore.Edge{},
			Stats:     map[string]*kmapcore.NodeStats{},
		}
	} else {
		codeBase := BuildCodeBaseURL(owner, name, opts.HeadSHA, selectedSubpath)
		spec, err := kmapcore.AutoSpecFromFS(serviceFS, kmapcore.AutoOptions{
			Service:  serviceName,
			Title:    title,
			CodeBase: codeBase,
			Findings: extFindings,
			Drivers:  extDrivers,
			ASTGraph: astGraph,
		})
		if err != nil {
			return nil, fmt.Errorf("auto spec: %w", err)
		}

		model, err = kmapcore.BuildStatic(kmapcore.StaticInput{
			Spec:    spec,
			Version: genVersion,
			Title:   title,
			Sources: []kmapcore.SourceRoot{{FS: serviceFS}},
		})
		if err != nil {
			return nil, fmt.Errorf("build static model: %w", err)
		}

		for _, n := range model.Nodes {
			if n.Kind != "invariant" {
				continue
			}
			invNodes = append(invNodes, n)
			invName := n.Invariant
			if invName == "" {
				invName = n.Title
			}
			invNames = append(invNames, invName)
			switch n.ProofState {
			case "verified":
				proofCounts.Verified++
			case "implied":
				proofCounts.Implied++
			default:
				proofCounts.Enforced++
			}
			cat := n.Category
			if cat == "" {
				cat = "transport"
			}
			catCounts[cat]++
			if n.DefaultSelected {
				selectedInvNodes = append(selectedInvNodes, n)
			}
		}

		if len(selectedInvNodes) == 0 && len(invNodes) > 0 {
			limit := len(invNodes)
			if limit > 5 {
				limit = 5
			}
			selectedInvNodes = invNodes[:limit]
		}
	}

	starterYAML := ""
	if statefulSupported && len(selectedInvNodes) > 0 {
		starterYAML = BuildInvariantsYAML(serviceName, selectedInvNodes)
	}

	servicesOut := make([]ServiceInfo, 0, len(discovered))
	for _, svc := range discovered {
		invCount := 0
		if svc.Subpath == selectedSubpath {
			invCount = len(invNodes)
		}
		servicesOut = append(servicesOut, ServiceInfo{
			Subpath:              svc.Subpath,
			Service:              svc.Service,
			Language:             svc.Language,
			StatefulDriversCount: svc.StatefulDriversCount,
			HandlersCount:        svc.HandlersCount,
			InvariantsCount:      invCount,
		})
	}

	defaultBranch := strings.TrimSpace(opts.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	filesScanned := docRep.FilesScanned
	if rulesRep.FilesScanned > filesScanned {
		filesScanned = rulesRep.FilesScanned
	}

	durationMS := float64(time.Since(start).Microseconds()) / 1000.0

	return &BundleV2{
		SchemaVersion:   SchemaVersion,
		AnalyzerVersion: AnalyzerVersion,
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		ScanDurationMS:  durationMS,
		Truncated:       opts.Truncated,
		Repo: RepoMeta{
			Owner:         owner,
			Name:          name,
			DefaultBranch: defaultBranch,
			HeadSHA:       strings.TrimSpace(opts.HeadSHA),
			Stars:         opts.Stars,
			Description:   strings.TrimSpace(opts.Description),
			License:       strings.TrimSpace(opts.License),
		},
		SelectedSubpath:   selectedSubpath,
		Services:          servicesOut,
		StatefulSupported: statefulSupported,
		ProofTier:         ProofTierASTMapped,
		Summary: BundleSummary{
			FilesScanned:           filesScanned,
			Drivers:                driversOut,
			InvariantsByProofState: proofCounts,
			InvariantsByCategory:   catCounts,
		},
		MapModel:              model,
		SuggestedSnippet:      docRep.SuggestedSnippet,
		StarterInvariantsYAML: starterYAML,
		AgentSetupPrompt:      BuildAgentSetupPrompt(owner, name, serviceName, docRep.Language, selectedSubpath, invNames),
	}, nil
}

func hasHTTPOrNextOnly(drivers []onboardcore.Driver) bool {
	if len(drivers) == 0 {
		return false
	}
	hasHTTP := false
	for _, d := range drivers {
		if onboardcore.IsStatefulDriver(d) {
			return false
		}
		if d.Name == "next" || d.Category == "http" {
			hasHTTP = true
		}
	}
	return hasHTTP
}

// BuildInvariantsYAML compiles a `.kavach/invariants.yaml` file from a slice of
// Column-5 invariant nodes.
func BuildInvariantsYAML(service string, nodes []kmapcore.Node) string {
	if strings.TrimSpace(service) == "" {
		service = "service"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "service: %s\ninvariants:", service)
	if len(nodes) == 0 {
		b.WriteString(" []\n")
		return b.String()
	}
	b.WriteByte('\n')
	for _, n := range nodes {
		rule := strings.Trim(n.YAMLRule, "\r\n")
		if rule != "" {
			lines := strings.Split(rule, "\n")
			needsIndent := !strings.HasPrefix(lines[0], "  ")
			for _, ln := range lines {
				if strings.TrimSpace(ln) == "" {
					continue
				}
				if needsIndent {
					b.WriteString("  ")
				}
				b.WriteString(strings.TrimRight(ln, "\r"))
				b.WriteByte('\n')
			}
			continue
		}
		name := n.Invariant
		if name == "" {
			name = n.Title
		}
		kind := n.RuleKind
		if kind == "" {
			kind = "non_negative"
		}
		fmt.Fprintf(&b, "  - name: %s\n    kind: %s\n", name, kind)
	}
	return b.String()
}

// InvariantSummary is one entry returned by ListInvariants / atlas_list_invariants.
type InvariantSummary struct {
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Title           string              `json:"title"`
	Plain           string              `json:"plain,omitempty"`
	ProofState      string              `json:"proof_state"`
	Category        string              `json:"category"`
	RuleKind        string              `json:"rule_kind,omitempty"`
	FaultHypothesis string              `json:"fault_hypothesis,omitempty"`
	CodeLinks       []kmapcore.CodeLink `json:"code_links,omitempty"`
	DefaultSelected bool                `json:"default_selected,omitempty"`
}

// TraceResult holds the causal subgraph, flows, and bounded source excerpts for
// a single invariant node (used by atlas_trace_invariant).
type TraceResult struct {
	Invariant InvariantSummary                  `json:"invariant"`
	Nodes     []kmapcore.Node                   `json:"nodes"`
	Edges     []kmapcore.Edge                   `json:"edges"`
	Flows     []kmapcore.Flow                   `json:"flows"`
	Evidence  map[string]*kmapcore.NodeEvidence `json:"evidence"`
}

// ListInvariants extracts compact invariant summaries from a kmap Model.
func ListInvariants(model *kmapcore.Model) []InvariantSummary {
	if model == nil {
		return []InvariantSummary{}
	}
	out := []InvariantSummary{}
	for _, n := range model.Nodes {
		if n.Kind != "invariant" {
			continue
		}
		out = append(out, toInvariantSummary(n))
	}
	return out
}

func toInvariantSummary(n kmapcore.Node) InvariantSummary {
	name := n.Invariant
	if name == "" {
		name = n.Title
	}
	proof := n.ProofState
	if proof == "" {
		proof = "enforced"
	}
	cat := n.Category
	if cat == "" {
		cat = "transport"
	}
	links := n.Links
	if len(links) == 0 && len(n.Code) > 0 {
		links = make([]kmapcore.CodeLink, 0, len(n.Code))
		for _, c := range n.Code {
			links = append(links, kmapcore.CodeLink{Text: c})
		}
	}
	return InvariantSummary{
		ID:              n.ID,
		Name:            name,
		Title:           n.Title,
		Plain:           n.Plain,
		ProofState:      proof,
		Category:        cat,
		RuleKind:        n.RuleKind,
		FaultHypothesis: n.FaultHypothesis,
		CodeLinks:       links,
		DefaultSelected: n.DefaultSelected,
	}
}

// FindInvariantNode locates an invariant node by ID, invariant name, or title.
func FindInvariantNode(model *kmapcore.Model, query string) (kmapcore.Node, bool) {
	if model == nil {
		return kmapcore.Node{}, false
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return kmapcore.Node{}, false
	}
	var invs []kmapcore.Node
	for _, n := range model.Nodes {
		if n.Kind == "invariant" {
			invs = append(invs, n)
		}
	}
	for _, n := range invs {
		if n.ID == q {
			return n, true
		}
	}
	for _, n := range invs {
		if n.Invariant == q || n.Title == q {
			return n, true
		}
	}
	ql := strings.ToLower(q)
	for _, n := range invs {
		if strings.ToLower(n.ID) == ql || strings.ToLower(n.Invariant) == ql || strings.ToLower(n.Title) == ql {
			return n, true
		}
	}
	return kmapcore.Node{}, false
}

// TraceInvariantSubgraph traces the causal subgraph backwards from an invariant
// node (Entries -> Handlers -> State/Gateways -> Sinks -> Invariant) and returns
// matching flows and bounded Evidence excerpts.
func TraceInvariantSubgraph(model *kmapcore.Model, invariantID string) (*TraceResult, error) {
	target, ok := FindInvariantNode(model, invariantID)
	if !ok {
		var avail []string
		if model != nil {
			for _, n := range model.Nodes {
				if n.Kind == "invariant" {
					avail = append(avail, n.ID)
				}
			}
		}
		sort.Strings(avail)
		return nil, fmt.Errorf("invariant %q not found (available: %s)", invariantID, strings.Join(avail, ", "))
	}

	nodeMap := make(map[string]kmapcore.Node, len(model.Nodes))
	for _, n := range model.Nodes {
		nodeMap[n.ID] = n
	}
	incoming := map[string][]kmapcore.Edge{}
	outgoing := map[string][]kmapcore.Edge{}
	for _, e := range model.Edges {
		incoming[e.To] = append(incoming[e.To], e)
		outgoing[e.From] = append(outgoing[e.From], e)
	}

	visited := map[string]bool{target.ID: true}
	queue := []string{target.ID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range incoming[cur] {
			if !visited[e.From] {
				if _, exists := nodeMap[e.From]; exists {
					visited[e.From] = true
					queue = append(queue, e.From)
				}
			}
		}
	}

	// Also attach direct state/external/sink nodes touched by visited handlers.
	var snap []string
	for id := range visited {
		snap = append(snap, id)
	}
	for _, id := range snap {
		n := nodeMap[id]
		if n.Kind != "function" {
			continue
		}
		for _, e := range outgoing[id] {
			if visited[e.To] {
				continue
			}
			if dst, exists := nodeMap[e.To]; exists {
				if dst.Kind == "state" || dst.Kind == "external" || dst.Kind == "sink" {
					visited[e.To] = true
				}
			}
		}
	}

	subNodes := make([]kmapcore.Node, 0)
	for _, n := range model.Nodes {
		if visited[n.ID] {
			subNodes = append(subNodes, n)
		}
	}
	subEdges := make([]kmapcore.Edge, 0)
	for _, e := range model.Edges {
		if visited[e.From] && visited[e.To] {
			subEdges = append(subEdges, e)
		}
	}
	flows := make([]kmapcore.Flow, 0)
	for _, f := range model.Flows {
		matched := false
		for _, st := range f.Steps {
			if st.Node == target.ID || visited[st.Node] {
				matched = true
				break
			}
		}
		if matched {
			flows = append(flows, f)
		}
	}
	evidence := map[string]*kmapcore.NodeEvidence{}
	for id := range visited {
		if ev, exists := model.Evidence[id]; exists && ev != nil {
			evidence[id] = ev
		}
	}

	return &TraceResult{
		Invariant: toInvariantSummary(target),
		Nodes:     subNodes,
		Edges:     subEdges,
		Flows:     flows,
		Evidence:  evidence,
	}, nil
}

// ExportContract builds `.kavach/invariants.yaml` for the requested invariant
// IDs/names (or all default-selected/extracted invariants when ids is empty).
func ExportContract(bundle *BundleV2, invariantIDs []string) (yamlText string, count int, err error) {
	if bundle == nil {
		return "", 0, errors.New("bundle must not be nil")
	}
	model, _ := bundle.MapModel.(*kmapcore.Model)
	if model == nil {
		return "", 0, errors.New("bundle map_model missing")
	}

	var invNodes []kmapcore.Node
	for _, n := range model.Nodes {
		if n.Kind == "invariant" {
			invNodes = append(invNodes, n)
		}
	}

	selected := invNodes
	if len(invariantIDs) > 0 {
		wanted := map[string]bool{}
		for _, id := range invariantIDs {
			if trimmed := strings.ToLower(strings.TrimSpace(id)); trimmed != "" {
				wanted[trimmed] = true
			}
		}
		selected = nil
		for _, n := range invNodes {
			if wanted[strings.ToLower(n.ID)] || wanted[strings.ToLower(n.Invariant)] || wanted[strings.ToLower(n.Title)] {
				selected = append(selected, n)
			}
		}
	}

	serviceName := bundle.Repo.Name
	for _, svc := range bundle.Services {
		if svc.Subpath == bundle.SelectedSubpath && svc.Service != "" {
			serviceName = svc.Service
			break
		}
	}
	if len(invariantIDs) == 0 && bundle.StarterInvariantsYAML != "" {
		return bundle.StarterInvariantsYAML, len(selected), nil
	}
	return BuildInvariantsYAML(serviceName, selected), len(selected), nil
}

func childServiceDirs(parent string, allDirs []string) map[string]bool {
	var excluded map[string]bool
	for _, other := range allDirs {
		if other == parent {
			continue
		}
		var rel string
		if parent == "." {
			rel = other
		} else if strings.HasPrefix(other, parent+"/") {
			rel = strings.TrimPrefix(other, parent+"/")
		} else {
			continue
		}
		if rel != "" && rel != "." {
			if excluded == nil {
				excluded = make(map[string]bool)
			}
			excluded[rel] = true
		}
	}
	return excluded
}

type maskedFS struct {
	base     fs.FS
	skipDirs map[string]bool
}

func (m *maskedFS) isExcluded(name string) bool {
	name = path.Clean(strings.TrimPrefix(name, "./"))
	for d := range m.skipDirs {
		if name == d || strings.HasPrefix(name, d+"/") {
			return true
		}
	}
	return false
}

func (m *maskedFS) Open(name string) (fs.File, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return m.base.Open(name)
}

func (m *maskedFS) Stat(name string) (fs.FileInfo, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return fs.Stat(m.base, name)
}

func (m *maskedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries, err := fs.ReadDir(m.base, name)
	if err != nil {
		return nil, err
	}
	out := make([]fs.DirEntry, 0, len(entries))
	cleanDir := path.Clean(strings.TrimPrefix(name, "./"))
	for _, e := range entries {
		child := e.Name()
		if cleanDir != "." && cleanDir != "" {
			child = cleanDir + "/" + e.Name()
		}
		if m.isExcluded(child) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}
