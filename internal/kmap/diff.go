package kmap

import "github.com/kavachlabs/kavach/internal/kmap/core"

// DiffSummary summarizes a `kavach diff --json` report for a fixture.
type DiffSummary = core.DiffSummary

// Tally counts total and passing variants in one bucket.
type Tally = core.Tally

// InvTally counts invariant violations on old vs new builds in a diff report.
type InvTally = core.InvTally

// DiffCheck is one failing variant or regression check kept in DiffSummary.Failures.
type DiffCheck = core.DiffCheck

// LoadDiff reads a `kavach diff --json` report tolerantly and returns its summary
// along with the fixture field from the report (for basename matching).
var LoadDiff = core.LoadDiff
