package onboard

import (
	"io/fs"

	"github.com/kavachlabs/kavach/internal/onboard/core"
)

// Supported rule-scan finding kinds.
const (
	RuleKindSchema    = core.RuleKindSchema
	RuleKindState     = core.RuleKindState
	RuleKindAPI       = core.RuleKindAPI
	RuleKindWrites    = core.RuleKindWrites
	RuleKindDocs      = core.RuleKindDocs
	RuleKindTests     = core.RuleKindTests
	RuleKindClock     = core.RuleKindClock
	RuleKindTransport = core.RuleKindTransport
	RuleKindAll       = core.RuleKindAll
)

// Stable rule IDs for targeted static hazard rules.
const (
	RuleIDCommitWithoutCursorRewind   = core.RuleIDCommitWithoutCursorRewind
	RuleIDAsyncEmitBeforeFallibleCall = core.RuleIDAsyncEmitBeforeFallibleCall
	RuleIDWallClockExpiryCondition    = core.RuleIDWallClockExpiryCondition
	RuleIDBatchFramingEquivalence     = core.RuleIDBatchFramingEquivalence
)

// Finding confidence levels.
const (
	ConfidenceHigh   = core.ConfidenceHigh
	ConfidenceMedium = core.ConfidenceMedium
	ConfidenceLow    = core.ConfidenceLow
)

// RuleFinding describes a single static promise, schema/state rule, write route,
// conflict/test signal, wall-clock hazard, or transport consumer hazard
// discovered in a repository.
type RuleFinding = core.RuleFinding

// RulesScanReport is the output of ScanRules / ScanRulesFS.
type RulesScanReport = core.RulesScanReport

// ScanRules scans dir for static invariants, promises, write routes, state
// machines, schema constraints, negative tests, and wall-clock hazards.
func ScanRules(dir string, kinds []string) (*RulesScanReport, error) {
	return core.ScanRules(dir, kinds)
}

// ScanRulesFS scans fsys for static invariants, promises, write routes, state
// machines, schema constraints, negative tests, and wall-clock hazards.
func ScanRulesFS(fsys fs.FS, kinds []string) (*RulesScanReport, error) {
	return core.ScanRulesFS(fsys, kinds)
}
