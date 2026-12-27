package astfe

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// Untrusted-repository parsing safety limits (critical for --tarball - streaming).
const (
	DefaultMaxFileBytes   = 256 * 1024        // 256 KiB per source file
	DefaultMaxFiles       = 4000              // cap files parsed per repository
	DefaultMaxLineLen     = 4096              // minified single-line bundle threshold
	DefaultParseTimeoutUS = uint64(1_000_000) // 1s per-file parse ceiling (scaled under -race)
	DefaultParserMemBytes = int64(32 << 20)   // 32 MiB per-parse arena budget
	DefaultMaxWalkNodes   = 80_000            // prevent pathological AST walk blowup
	DefaultMaxCallDepth   = 8                 // transitive hop ceiling
)

// BuildOptions configures astfe.BuildFS / BuildDir.
type BuildOptions struct {
	MaxFileBytes   int
	MaxFiles       int
	ParseTimeoutUS uint64
	IncludeTests   bool
	// Cache optionally caches FileFacts by (version, path, sha256) for local runs.
	Cache FileCache
}

// FileCache allows callers (local CLI) to skip re-parsing unchanged files.
type FileCache interface {
	Get(path, sha256Hex string) (*FileFacts, bool)
	Put(path, sha256Hex string, facts *FileFacts)
}

func (o BuildOptions) maxFileBytes() int {
	if o.MaxFileBytes > 0 {
		return o.MaxFileBytes
	}
	return DefaultMaxFileBytes
}

func (o BuildOptions) maxFiles() int {
	if o.MaxFiles > 0 {
		return o.MaxFiles
	}
	return DefaultMaxFiles
}

func (o BuildOptions) timeoutUS() uint64 {
	if o.ParseTimeoutUS > 0 {
		return o.ParseTimeoutUS
	}
	return DefaultParseTimeoutUS * parseTimeoutScale
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// checkSourceSafety rejects oversized, binary, generated, or minified files
// before handing them to a Tree-sitter parser.
func checkSourceSafety(rel string, src []byte, maxBytes int) string {
	if len(src) == 0 {
		return "empty"
	}
	if len(src) > maxBytes {
		return "exceeds_max_file_bytes"
	}
	// Reject binary files containing NUL bytes in prefix.
	probe := src
	if len(probe) > 1024 {
		probe = probe[:1024]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return "binary"
	}
	// Reject minified JS/TS/CSS bundles (very long single lines in first 4 KiB).
	if isMinifiedSource(src) {
		return "minified"
	}
	lower := strings.ToLower(rel)
	if strings.HasSuffix(lower, ".min.js") || strings.HasSuffix(lower, ".min.mjs") || strings.HasSuffix(lower, ".bundle.js") {
		return "minified_filename"
	}
	return ""
}

func isMinifiedSource(src []byte) bool {
	head := src
	if len(head) > 8192 {
		head = head[:8192]
	}
	lines := bytes.Split(head, []byte{'\n'})
	for _, ln := range lines {
		if len(ln) > DefaultMaxLineLen {
			return true
		}
	}
	return false
}

// parseBounded parses src using a bounded pure-Go gotreesitter Parser, calls fn
// with the root node, and immediately releases the syntax tree arena before returning.
func parseBounded(lang *gotreesitter.Language, src []byte, timeoutUS uint64, fn func(root *gotreesitter.Node)) error {
	if lang == nil {
		return gotreesitter.ErrNoLanguage
	}
	p := gotreesitter.NewParser(lang)
	p.SetTimeoutMicros(timeoutUS)
	p.SetMemoryBudgetBytes(DefaultParserMemBytes)
	tree, err := p.Parse(src)
	if err != nil {
		return err
	}
	if tree == nil {
		return nil
	}
	defer tree.Release()
	root := tree.RootNode()
	if root == nil {
		return nil
	}
	fn(root)
	return nil
}
