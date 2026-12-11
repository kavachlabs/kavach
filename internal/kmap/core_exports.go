// Package kmap builds and renders interactive data-flow, call-flow, and
// invariant maps from a kavach map spec, recorded/replayed fixtures, diff
// reports, and generic stage overlays.
package kmap

import "github.com/kavachlabs/kavach/internal/kmap/core"

// Limits on what source and patch evidence may add to a Model.
const (
	ExcerptContext  = core.ExcerptContext
	ExcerptMaxLines = core.ExcerptMaxLines
	ExcerptMaxBytes = core.ExcerptMaxBytes
	HunkMaxLines    = core.HunkMaxLines
)

// Core spec, model, auto-map, diff, overlay, and evidence type re-exports.
type (
	Spec             = core.Spec
	Money            = core.Money
	Group            = core.Group
	Node             = core.Node
	CodeLink         = core.CodeLink
	Edge             = core.Edge
	Flow             = core.Flow
	FlowStep         = core.FlowStep
	Rule             = core.Rule
	StaticInput      = core.StaticInput
	Model            = core.Model
	Fixture          = core.Fixture
	Failure          = core.Failure
	Run              = core.Run
	Step             = core.Step
	Out              = core.Out
	Hit              = core.Hit
	NodeStats        = core.NodeStats
	StatRef          = core.StatRef
	AutoOptions      = core.AutoOptions
	AutoInvariant    = core.AutoInvariant
	ExtractedFinding = core.ExtractedFinding
	ExtractedDriver  = core.ExtractedDriver
	DiffSummary      = core.DiffSummary
	Tally            = core.Tally
	InvTally         = core.InvTally
	DiffCheck        = core.DiffCheck
	SourceRoot       = core.SourceRoot
	Excerpt          = core.Excerpt
	Hunk             = core.Hunk
	NodeEvidence     = core.NodeEvidence
	Overlay          = core.Overlay
	Lane             = core.Lane
	Stage            = core.Stage
	Item             = core.Item
)

// Core function re-exports.
var (
	LoadSpec         = core.LoadSpec
	LoadSpecFromFS   = core.LoadSpecFromFS
	FixtureKey       = core.FixtureKey
	BuildStatic      = core.BuildStatic
	AutoSpecFromDir  = core.AutoSpecFromDir
	AutoSpecFromFS   = core.AutoSpecFromFS
	WriteSpecFile    = core.WriteSpecFile
	LoadDiff         = core.LoadDiff
	LoadOverlay      = core.LoadOverlay
	ParseSourceRoots = core.ParseSourceRoots
	ParsePatch       = core.ParsePatch
	AttachEvidence   = core.AttachEvidence

	attachEvidence = core.AttachEvidence
	cleanRelPath   = core.CleanRelPath
	cloneSpec      = core.CloneSpec
)
