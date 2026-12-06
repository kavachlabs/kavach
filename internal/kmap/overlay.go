package kmap

import "github.com/kavachlabs/kavach/internal/kmap/core"

// Overlay adds a mode tab of stage-chain lanes to a map.
type Overlay = core.Overlay

// Lane is one horizontal chain of stages inside an overlay mode.
type Lane = core.Lane

// Stage is one card in a lane.
type Stage = core.Stage

// Item is a detailed line inside a stage.
type Item = core.Item

// LoadOverlay reads, decodes, normalizes, and validates an overlay JSON file.
var LoadOverlay = core.LoadOverlay
