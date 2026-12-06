package onboard

import (
	"io/fs"

	"github.com/kavachlabs/kavach/internal/onboard/core"
)

// CallSite records a source code location flagged or discovered by the AST doctor.
type CallSite = core.CallSite

// HandlerSite records an HTTP/Kafka/gRPC handler or processor entrypoint.
type HandlerSite = core.HandlerSite

// DoctorReport is the output of ScanRepo / ScanRepoFS, used by `kavach doctor` and `kavach init`.
type DoctorReport = core.DoctorReport

// ScanRepo performs manifest detection and fast Go/TS AST static analysis on dir.
func ScanRepo(dir string) (*DoctorReport, error) {
	return core.ScanRepo(dir)
}

// ScanRepoFS performs manifest detection and fast Go/TS AST static analysis over fsys.
func ScanRepoFS(fsys fs.FS, rootLabel string) (*DoctorReport, error) {
	return core.ScanRepoFS(fsys, rootLabel)
}

// BuildSuggestedSnippet renders a starter 6-line SDK wrap snippet for rep.
func BuildSuggestedSnippet(rep *DoctorReport) string {
	return core.BuildSuggestedSnippet(rep)
}
