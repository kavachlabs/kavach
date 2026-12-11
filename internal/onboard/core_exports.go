// Package onboard provides repository detection, Go/TS AST static diagnostics
// (kavach doctor), rule scanning, and Day-0 scaffolding for Kavach onboarding.
package onboard

import "github.com/kavachlabs/kavach/internal/onboard/core"

// Supported language identifiers.
const (
	LangGo         = core.LangGo
	LangTypeScript = core.LangTypeScript
	LangRust       = core.LangRust
	LangPython     = core.LangPython
	LangRuby       = core.LangRuby
	LangUnknown    = core.LangUnknown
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

// Core detection, diagnostics, and rule-scanning type re-exports.
type (
	Driver            = core.Driver
	Detection         = core.Detection
	DiscoveredService = core.DiscoveredService
	CallSite          = core.CallSite
	HandlerSite       = core.HandlerSite
	DoctorReport      = core.DoctorReport
	RuleFinding       = core.RuleFinding
	RulesScanReport   = core.RulesScanReport
)

// Core detection, diagnostics, and rule-scanning function re-exports.
var (
	IsStatefulDriver      = core.IsStatefulDriver
	HasStatefulDrivers    = core.HasStatefulDrivers
	DetectRepo            = core.DetectRepo
	DetectRepoFS          = core.DetectRepoFS
	DiscoverServices      = core.DiscoverServices
	DiscoverServicesFS    = core.DiscoverServicesFS
	ScanRepo              = core.ScanRepo
	ScanRepoFS            = core.ScanRepoFS
	BuildSuggestedSnippet = core.BuildSuggestedSnippet
	ScanRules             = core.ScanRules
	ScanRulesFS           = core.ScanRulesFS
)
