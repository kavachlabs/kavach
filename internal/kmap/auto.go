package kmap

import "github.com/kavachlabs/kavach/internal/kmap/core"

// AutoOptions configures static AST map synthesis via AutoSpecFromDir or AutoSpecFromFS.
type AutoOptions = core.AutoOptions

// AutoInvariant describes a declarative invariant rule to include as a map node.
type AutoInvariant = core.AutoInvariant

// ExtractedFinding mirrors a static finding (e.g. from onboard.ScanRulesFS).
type ExtractedFinding = core.ExtractedFinding

// ExtractedDriver mirrors a detected dependency driver (e.g. from onboard.DetectRepoFS).
type ExtractedDriver = core.ExtractedDriver

// AutoSpecFromDir statically scans a directory checkout to synthesize a valid kmap.Spec on Day 0.
var AutoSpecFromDir = core.AutoSpecFromDir

// AutoSpecFromFS statically scans an fs.FS repository to synthesize a connected 5-column kmap.Spec.
var AutoSpecFromFS = core.AutoSpecFromFS

// WriteSpecFile serializes a Spec as clean formatted map.json.
var WriteSpecFile = core.WriteSpecFile
