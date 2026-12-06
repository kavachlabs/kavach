// Package kmap builds and renders interactive data-flow, call-flow, and
// invariant maps from a kavach map spec, recorded/replayed fixtures, diff
// reports, and generic stage overlays.
package kmap

import "github.com/kavachlabs/kavach/internal/kmap/core"

// Spec is a decoded map.json specification.
type Spec = core.Spec

// Money describes which payload fields are money and how to show them.
type Money = core.Money

// Group is a visual column / layer of cards on the map.
type Group = core.Group

// Node is one card on the map (entry op, function, state, sink, invariant, bug, etc.).
type Node = core.Node

// CodeLink is a formatted source reference with an optional clickable URL.
type CodeLink = core.CodeLink

// Edge is a directed connection between two nodes.
type Edge = core.Edge

// Flow is a guided step-by-step walkthrough across a sequence of nodes.
type Flow = core.Flow

// FlowStep is one step in a guided flow.
type FlowStep = core.FlowStep

// Rule matches a node against a step's input, output, or failure.
type Rule = core.Rule

// LoadSpec reads, decodes (strictly), normalizes, and validates a map spec JSON file.
var LoadSpec = core.LoadSpec

// LoadSpecFromFS reads, decodes (strictly), normalizes, and validates a map spec from fs.FS.
var LoadSpecFromFS = core.LoadSpecFromFS

// FixtureKey is the name a fixture is known by in step_names and flows.
var FixtureKey = core.FixtureKey

var cloneSpec = core.CloneSpec
