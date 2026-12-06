// Package onboard provides repository detection, Go/TS AST static diagnostics
// (kavach doctor), rule scanning, and Day-0 scaffolding for Kavach onboarding.
package onboard

import (
	"io/fs"

	"github.com/kavachlabs/kavach/internal/onboard/core"
)

// Supported language identifiers.
const (
	LangGo         = core.LangGo
	LangTypeScript = core.LangTypeScript
	LangRust       = core.LangRust
	LangPython     = core.LangPython
	LangRuby       = core.LangRuby
	LangUnknown    = core.LangUnknown
)

// Driver describes a detected I/O framework or client library.
type Driver = core.Driver

// Detection summarizes the language, service name, manifests, and drivers
// discovered in a repository.
type Detection = core.Detection

// DiscoveredService describes a candidate service root found during monorepo discovery.
type DiscoveredService = core.DiscoveredService

// IsStatefulDriver reports whether d represents a stateful infrastructure driver
// (database, cache, or queue) rather than a standalone HTTP or RPC framework.
func IsStatefulDriver(d Driver) bool {
	return core.IsStatefulDriver(d)
}

// HasStatefulDrivers reports whether drivers contains at least one stateful
// infrastructure driver (database, cache, or queue).
func HasStatefulDrivers(drivers []Driver) bool {
	return core.HasStatefulDrivers(drivers)
}

// DetectRepo inspects manifests under dir to detect the repository's primary
// language, service name, and I/O drivers.
func DetectRepo(dir string) (*Detection, error) {
	return core.DetectRepo(dir)
}

// DetectRepoFS inspects manifests in fsys to detect the repository's primary
// language, service name, and I/O drivers.
func DetectRepoFS(fsys fs.FS, rootLabel string) (*Detection, error) {
	return core.DetectRepoFS(fsys, rootLabel)
}

// DiscoverServices walks dir up to depth 3 to discover monorepo subservices
// ranked by (StatefulDriversCount desc, HandlersCount desc).
func DiscoverServices(dir string) ([]DiscoveredService, error) {
	return core.DiscoverServices(dir)
}

// DiscoverServicesFS walks fsys up to depth 3 across go.mod, package.json,
// Cargo.toml, pyproject.toml, and Gemfile, returning candidate services ranked
// by (StatefulDriversCount desc, HandlersCount desc).
func DiscoverServicesFS(fsys fs.FS) ([]DiscoveredService, error) {
	return core.DiscoverServicesFS(fsys)
}
