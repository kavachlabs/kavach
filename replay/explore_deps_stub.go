package replay

import (
	"errors"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
)

// Temporary stubs matching the exact exported APIs from workers `coverage` and
// `causality` so `swarm/explore` compiles and passes A-D before Phase E merge.
// Removed when merging `swarm/coverage` and `swarm/causality`.

type CoverageMode string

const (
	CoverageModeGo   CoverageMode = "go"
	CoverageModeNode CoverageMode = "node"
	CoverageModeAuto CoverageMode = "auto"
)

type CoverageProfile struct {
	Mode   CoverageMode
	Blocks map[string]uint32
}

type UncoveredFunc struct {
	File   string `json:"file"`
	Func   string `json:"func"`
	Line   int    `json:"line"`
	Blocks int    `json:"uncovered_blocks"`
}

type CoverageSummary struct {
	Mode          CoverageMode `json:"mode"`
	BlocksTotal   int          `json:"blocks_total"`
	BlocksCovered int          `json:"blocks_covered"`
	Pct           float64      `json:"pct"`
}

type CoverageCollector struct {
	mode CoverageMode
}

func NewCoverageCollector(mode CoverageMode, workDir string) (*CoverageCollector, error) {
	return nil, errors.New("kavach: coverage collector requires swarm/coverage integration")
}

func (c *CoverageCollector) ReplayFunc(command string, opts Options) ReplayFunc {
	return func(j *journal.Journal) (*Result, error) {
		return nil, errors.New("kavach: coverage collector requires swarm/coverage integration")
	}
}

func (c *CoverageCollector) Novelty(p *CoverageProfile) int { return 0 }

func (c *CoverageCollector) Uncovered(limit int) []UncoveredFunc { return nil }

func (c *CoverageCollector) Summary() CoverageSummary {
	if c == nil {
		return CoverageSummary{}
	}
	return CoverageSummary{Mode: c.mode}
}

func (c *CoverageCollector) Warnings() []string { return nil }

type CausalityOptions struct {
	Points         int
	Branches       int
	Seed           int64
	ExcludeKinds   []string
	InvariantsPath string
	Invariants     []kconfig.InvariantRule
	TargetFailure  string
}

type CausalPoint struct {
	Prefix    int     `json:"prefix"`
	Seq       uint64  `json:"seq"`
	Rate      float64 `json:"rate"`
	Runs      int     `json:"runs"`
	Failures  int     `json:"failures"`
	Discarded int     `json:"discarded"`
}

type CausalJump struct {
	Seq    uint64  `json:"seq"`
	Prefix int     `json:"prefix"`
	Before float64 `json:"rate_before"`
	After  float64 `json:"rate_after"`
}

type CausalityResult struct {
	Failure string        `json:"failure"`
	Points  []CausalPoint `json:"points"`
	Jump    *CausalJump   `json:"jump,omitempty"`
	Replays int           `json:"replays"`
}

func AnalyzeCausality(j *journal.Journal, replayFn ReplayFunc, opts CausalityOptions) (*CausalityResult, error) {
	return nil, errors.New("kavach: causality analysis requires swarm/causality integration")
}
