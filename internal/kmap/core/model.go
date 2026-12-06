package core

import "fmt"

// Model is the unified data/call/invariant/overlay JSON structure embedded in
// the generated HTML, printed by `kavach map --json`, or returned in AtlasBundleV2.
type Model struct {
	Version   int                   `json:"kavach_map_model"`
	Generator string                `json:"generator"`
	Title     string                `json:"title"`
	Summary   string                `json:"summary,omitempty"`
	Groups    []Group               `json:"groups"`
	Nodes     []Node                `json:"nodes"`
	Edges     []Edge                `json:"edges"`
	Flows     []Flow                `json:"flows,omitempty"`
	Fixtures  []Fixture             `json:"fixtures,omitempty"`
	Overlays  []Overlay             `json:"overlays,omitempty"`
	Stats     map[string]*NodeStats `json:"stats"`
	Warnings  []string              `json:"warnings,omitempty"`

	Money     *Money                       `json:"money,omitempty"`
	StepNames map[string]map[string]string `json:"step_names,omitempty"`
	// Evidence is source excerpts and patch hunks per node id.
	Evidence map[string]*NodeEvidence `json:"evidence,omitempty"`
	Hunks    []Hunk                   `json:"hunks,omitempty"`
}

// Fixture is one recorded .kavach incident or baseline journal plus its runs and diff.
type Fixture struct {
	ID       string       `json:"id"`
	Label    string       `json:"label"`
	Path     string       `json:"path"`
	Service  string       `json:"service,omitempty"`
	Origin   string       `json:"origin"` // "arg" | "overlay"
	Recorded *Failure     `json:"recorded,omitempty"`
	Runs     []Run        `json:"runs"`
	Diff     *DiffSummary `json:"diff,omitempty"`
}

// Failure summarizes the failure marker recorded in a fixture.
type Failure struct {
	Seq     uint64 `json:"seq"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// Run is one execution trace (recorded or replayed) over a fixture.
type Run struct {
	ID         string   `json:"id"`
	Mode       string   `json:"mode"`            // "recorded" | "replay"
	Build      string   `json:"build,omitempty"` // "" | "old" | "new"
	Bin        string   `json:"bin,omitempty"`
	Verdict    string   `json:"verdict"`
	Status     string   `json:"status"`
	Detail     string   `json:"detail,omitempty"`
	Seq        *uint64  `json:"seq,omitempty"`
	Invariants []string `json:"invariants,omitempty"`
	Declared   []string `json:"declared,omitempty"`
	Steps      []Step   `json:"steps"`
	Divergence any      `json:"divergence,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// Step is one input step in a run.
type Step struct {
	Seq            uint64            `json:"seq"`
	Source         string            `json:"source"`
	Position       string            `json:"position"`
	Input          string            `json:"input"`
	InputTruncated bool              `json:"input_truncated,omitempty"`
	Omitted        bool              `json:"omitted,omitempty"`
	Outputs        []Out             `json:"outputs,omitempty"`
	Reads          map[string]int    `json:"reads,omitempty"`
	Outcome        string            `json:"outcome"`
	Message        string            `json:"message,omitempty"`
	Hits           []Hit             `json:"hits,omitempty"`
	Invariants     map[string]string `json:"invariants,omitempty"`
	Detected       []string          `json:"detected,omitempty"`
}

// Out is one emitted output in a step.
type Out struct {
	Sink      string `json:"sink"`
	Data      string `json:"data"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Hit links a step (or specific output) to a map node.
type Hit struct {
	Node   string `json:"node"`
	Role   string `json:"role"`   // "input" | "output" | "failure"
	Output int    `json:"output"` // >=0 for output, -1 otherwise
}

// NodeStats aggregates hits and invariant violations per node.
type NodeStats struct {
	Hits        []StatRef `json:"hits,omitempty"`
	Violations  []StatRef `json:"violations,omitempty"`
	VariantsOld int       `json:"variants_old,omitempty"`
	VariantsNew int       `json:"variants_new,omitempty"`
}

// StatRef identifies a step inside a fixture run.
type StatRef struct {
	Fixture string `json:"fixture"`
	Run     string `json:"run"`
	Seq     uint64 `json:"seq"`
}

// StaticInput configures BuildStatic for building a replay-free Model from a Spec
// and optional fs.FS or disk SourceRoots.
type StaticInput struct {
	Spec    *Spec
	Version string
	Title   string
	Sources []SourceRoot
	Patches []string
}

// BuildStatic constructs a static Model (kavach_map_model: 1) from a Spec and
// optional SourceRoots/Patches without importing or invoking replay.
func BuildStatic(in StaticInput) (*Model, error) {
	m := &Model{
		Version:   1,
		Generator: "kavach",
		Stats:     map[string]*NodeStats{},
	}
	if in.Version != "" {
		m.Generator = "kavach " + in.Version
	}
	if in.Spec != nil {
		cp := CloneSpec(in.Spec)
		if err := cp.NormalizeAndValidate(); err != nil {
			return nil, err
		}
		m.Groups = append(m.Groups, cp.Groups...)
		m.Nodes = append(m.Nodes, cp.Nodes...)
		m.Edges = append(m.Edges, cp.Edges...)
		m.Flows = append(m.Flows, cp.Flows...)
		m.Title = cp.Title
		m.Summary = cp.Summary
		m.Money = cp.Money
		m.StepNames = cp.StepNames
		ev, hunks, warns, err := AttachEvidence(cp.Nodes, in.Sources, in.Patches)
		if err != nil {
			return nil, err
		}
		m.Evidence, m.Hunks = ev, hunks
		m.Warnings = append(m.Warnings, warns...)
	} else if len(in.Sources) > 0 || len(in.Patches) > 0 {
		m.Warnings = append(m.Warnings, "--source and --patch need a map spec; ignored")
	}

	for _, n := range m.Nodes {
		m.Stats[n.ID] = &NodeStats{}
	}
	if in.Title != "" {
		m.Title = in.Title
	}
	if m.Title == "" {
		if in.Spec != nil && in.Spec.Service != "" {
			m.Title = in.Spec.Service + " map"
		} else {
			m.Title = "Kavach Map"
		}
	}
	if m.Summary == "" && len(m.Nodes) > 0 {
		m.Summary = fmt.Sprintf("%d node(s) · %d edge(s)", len(m.Nodes), len(m.Edges))
	}
	return m, nil
}
