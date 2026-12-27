//go:build race

package astfe

// Under Go's -race detector, pure-Go Tree-sitter GLR table lookups run ~10x slower;
// scale the default per-file parse ceiling so CI race runs never spuriously time out.
const parseTimeoutScale uint64 = 10
