package kmap

import "github.com/kavachlabs/kavach/internal/kmap/core"

// Limits on what source and patch evidence may add to a Model.
const (
	ExcerptContext  = core.ExcerptContext
	ExcerptMaxLines = core.ExcerptMaxLines
	ExcerptMaxBytes = core.ExcerptMaxBytes
	HunkMaxLines    = core.HunkMaxLines
)

// SourceRoot is a local checkout or fs.FS that node code refs resolve against.
type SourceRoot = core.SourceRoot

// Excerpt is the source text around one code ref.
type Excerpt = core.Excerpt

// Hunk is one hunk of a unified diff.
type Hunk = core.Hunk

// NodeEvidence is the source and patch evidence attached to one node.
type NodeEvidence = core.NodeEvidence

// ParseSourceRoots turns --source values into roots.
var ParseSourceRoots = core.ParseSourceRoots

// ParsePatch parses a unified diff into hunks.
var ParsePatch = core.ParsePatch

// AttachEvidence reads excerpts and matches patch hunks for every node with line refs.
var AttachEvidence = core.AttachEvidence

var (
	attachEvidence = core.AttachEvidence
	cleanRelPath   = core.CleanRelPath
)
