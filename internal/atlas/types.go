package atlas

// Bundle schema & analyzer versions from §5.5.
const (
	SchemaVersion   = "2.0"
	AnalyzerVersion = "atlas-ast-2026.12.3"
)

// ProofTier values for BundleV2.ProofTier.
const (
	ProofTierASTMapped    = "ast_mapped"
	ProofTierCIVerified   = "ci_verified"
	ProofTierGoldShowcase = "gold_showcase"
)

// BundleV2 is the AtlasBundleV2 JSON payload defined in §5.5.
type BundleV2 struct {
	SchemaVersion         string        `json:"schema_version"`
	AnalyzerVersion       string        `json:"analyzer_version"`
	GeneratedAt           string        `json:"generated_at"`
	ScanDurationMS        float64       `json:"scan_duration_ms"`
	Truncated             bool          `json:"truncated,omitempty"`
	Repo                  RepoMeta      `json:"repo"`
	SelectedSubpath       string        `json:"selected_subpath"`
	Services              []ServiceInfo `json:"services"`
	StatefulSupported     bool          `json:"stateful_supported"`
	ProofTier             string        `json:"proof_tier"`
	Summary               BundleSummary `json:"summary"`
	MapModel              any           `json:"map_model"`
	SuggestedSnippet      string        `json:"suggested_snippet"`
	StarterInvariantsYAML string        `json:"starter_invariants_yaml"`
	AgentSetupPrompt      string        `json:"agent_setup_prompt"`
}

// RepoMeta describes the analyzed repository metadata.
type RepoMeta struct {
	Owner         string `json:"owner"`
	Name          string `json:"name"`
	DefaultBranch string `json:"default_branch"`
	HeadSHA       string `json:"head_sha"`
	Stars         int    `json:"stars"`
	Description   string `json:"description"`
	License       string `json:"license,omitempty"`
}

// ServiceInfo describes one discovered service root in a repository or monorepo.
type ServiceInfo struct {
	Subpath              string `json:"subpath"`
	Service              string `json:"service"`
	Language             string `json:"language"`
	StatefulDriversCount int    `json:"stateful_drivers_count"`
	HandlersCount        int    `json:"handlers_count"`
	InvariantsCount      int    `json:"invariants_count"`
}

// BundleSummary aggregates scanned file counts, detected drivers, and invariant breakdowns.
type BundleSummary struct {
	FilesScanned           int                   `json:"files_scanned"`
	Drivers                []DriverSummary       `json:"drivers"`
	InvariantsByProofState ProofStateCounts      `json:"invariants_by_proof_state"`
	InvariantsByCategory   map[string]int        `json:"invariants_by_category"`
}

// DriverSummary is a detected I/O driver entry in BundleSummary.
type DriverSummary struct {
	Name     string `json:"name"`
	Language string `json:"language"`
	Category string `json:"category"` // database | cache | queue | http | rpc
	Adapter  string `json:"adapter"`
	Version  string `json:"version,omitempty"`
}

// ProofStateCounts breaks down extracted invariants by proof state.
type ProofStateCounts struct {
	Verified int `json:"verified"`
	Implied  int `json:"implied"`
	Enforced int `json:"enforced"`
}

// AnalyzeOptions configures AnalyzeFS / AnalyzeDir.
type AnalyzeOptions struct {
	Repo          string // optional "owner/name"
	Owner         string
	Name          string
	DefaultBranch string
	HeadSHA       string
	Stars         int
	Description   string
	License       string
	Subpath       string // optional monorepo subpath
	Truncated     bool   // propagated from tarball reader if truncated
	Version       string // generator version string
}
