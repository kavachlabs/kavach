package scanutil

import (
	"bytes"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// IsGeneratedGoBytes reports whether a Go source buffer carries a standard
// "Code generated ... DO NOT EDIT" header within the first 1024 bytes.
func IsGeneratedGoBytes(src []byte) bool {
	head := src
	if len(head) > 1024 {
		head = head[:1024]
	}
	return bytes.Contains(head, []byte("Code generated")) && bytes.Contains(head, []byte("DO NOT EDIT"))
}

// IsGeneratedGoSource reports whether a Go source string carries a standard
// "Code generated ... DO NOT EDIT" header within the first 1024 bytes.
func IsGeneratedGoSource(src string) bool {
	head := src
	if len(head) > 1024 {
		head = head[:1024]
	}
	return strings.Contains(head, "Code generated") && strings.Contains(head, "DO NOT EDIT")
}

// IsTestSuiteDirName reports whether name is a pure test-suite directory
// ("test", "tests", "__tests__").
func IsTestSuiteDirName(name string) bool {
	switch strings.ToLower(name) {
	case "test", "tests", "__tests__":
		return true
	}
	return false
}

// IsTestHelperDirName reports whether name is a test, test-helper, mock, fake,
// or fixture directory.
func IsTestHelperDirName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || lower == "." {
		return false
	}
	switch lower {
	case "backtest", "latest", "attest", "contest", "protest":
		return false
	case "test", "tests", "testing", "testdata", "test_data", "coverage",
		"__tests__", "__mocks__", "__fakes__", "__snapshots__",
		"testutil", "testutils", "test_util", "test_utils", "test-util", "test-utils",
		"testhelper", "testhelpers", "test_helper", "test_helpers", "test-helper", "test-helpers",
		"testfactory", "test_factory", "test-factory", "testfactories",
		"testfixtures", "testfixture", "test_fixtures", "test_fixture", "test-fixtures",
		"testkit", "testharness", "test_harness",
		"slogtest", "httptest", "mocks", "mock", "fakes", "fake",
		"fixtures", "fixture", "e2e":
		return true
	}
	return HasAnyPrefix(lower, "testutil", "testhelper", "testfactory", "testfixture") ||
		HasAnySuffix(lower, "test", "tests", "testing", "mocks", "fixtures")
}

// ShouldSkipDir reports whether a directory should be skipped during general
// source scanning (dot-dirs, vendor/build caches, and test-helper dirs).
func ShouldSkipDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "vendor", "node_modules", "target", "dist", "build", "third_party", "coverage", "__pycache__", "venv":
		return true
	}
	return IsTestHelperDirName(name)
}

// ShouldSkipAutoDir reports whether a directory should be skipped during static
// topology map synthesis.
func ShouldSkipAutoDir(name string) bool {
	if ShouldSkipDir(name) {
		return true
	}
	return strings.ToLower(name) == "benches"
}

// ShouldSkipDiscoveryDir reports whether a directory should be skipped during
// monorepo service discovery.
func ShouldSkipDiscoveryDir(name string) bool {
	if ShouldSkipDir(name) {
		return true
	}
	switch strings.ToLower(name) {
	case "examples", "example", "bench", "benchmarks", "benches", "docs", "doc", "__snapshots__":
		return true
	}
	return false
}

// ShouldSkipRulesDir reports whether a directory should be skipped during rule
// scanning. Pure test-suite directories ("test", "tests", "__tests__") remain
// walkable so negative-test rules can be harvested when requested.
func ShouldSkipRulesDir(name string) bool {
	switch strings.ToLower(name) {
	case ".git", "node_modules", "vendor", "dist", "build", "target", ".kavach",
		".next", ".nuxt", "__pycache__", ".venv", "venv", ".mypy_cache", ".pytest_cache",
		"testdata", "coverage", "__mocks__", "__snapshots__":
		return true
	}
	return IsTestHelperDirName(name) && !IsTestSuiteDirName(name)
}

// IsGoTestHelperFile reports whether a Go filename is a test, mock, or fake file.
func IsGoTestHelperFile(name string) bool {
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, ".go") {
		return false
	}
	return HasAnySuffix(lower, "_test.go", "_mock.go", "_fake.go") ||
		HasAnyPrefix(lower, "test_", "mock_", "fake_")
}

// IsTestHelperFileName reports whether a multi-language source filename is a
// test, spec, mock, or fake file.
func IsTestHelperFileName(base string) bool {
	lower := strings.ToLower(strings.TrimSpace(base))
	if lower == "" {
		return false
	}
	if IsGoTestHelperFile(lower) ||
		strings.Contains(lower, ".test.") ||
		strings.Contains(lower, ".spec.") ||
		strings.HasSuffix(lower, "_test.rs") ||
		(strings.HasPrefix(lower, "test_") && strings.HasSuffix(lower, ".py")) ||
		strings.HasSuffix(lower, "_test.py") ||
		strings.HasSuffix(lower, "_spec.rb") ||
		strings.HasSuffix(lower, "_test.rb") {
		return true
	}
	norm := strings.ReplaceAll(lower, "_", "")
	return ContainsAny(norm, "testhandler", "mockhandler", "fakehandler", "slogtest")
}

func pathHasDirMatching(relPath string, match func(string) bool) bool {
	dir := path.Dir(path.Clean(strings.ReplaceAll(relPath, "\\", "/")))
	if dir == "." || dir == "" {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		if match(seg) {
			return true
		}
	}
	return false
}

// PathHasTestHelperDir reports whether any parent directory segment of relPath
// is a test-helper directory.
func PathHasTestHelperDir(relPath string) bool {
	return pathHasDirMatching(relPath, IsTestHelperDirName)
}

// PathHasTestSuiteDir reports whether any parent directory segment of relPath
// is a pure test-suite directory ("test", "tests", "__tests__").
func PathHasTestSuiteDir(relPath string) bool { return pathHasDirMatching(relPath, IsTestSuiteDirName) }

// IsTestHelperPath reports whether relPath lives under a test-helper directory
// or has a test/mock/fake filename.
func IsTestHelperPath(relPath string) bool {
	if strings.TrimSpace(relPath) == "" {
		return false
	}
	clean := path.Clean(strings.ReplaceAll(relPath, "\\", "/"))
	parts := strings.Split(clean, "/")
	for i := 0; i < len(parts)-1; i++ {
		if IsTestHelperDirName(parts[i]) {
			return true
		}
	}
	return IsTestHelperFileName(parts[len(parts)-1])
}

// IsTSSourceFile reports whether name is a non-test, non-config TypeScript or
// JavaScript source file suitable for AST/topology scanning.
func IsTSSourceFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".d.ts") ||
		ContainsAny(lower, ".test.", ".spec.", ".mock.", ".fake.") ||
		HasAnyPrefix(lower, "test_", "mock_", "fake_") ||
		HasAnySuffix(lower, ".config.ts", ".config.js", ".config.mjs") ||
		IsTestHelperFileName(lower) {
		return false
	}
	for _, ext := range []string{".ts", ".tsx", ".mts", ".js", ".mjs"} {
		if strings.HasSuffix(lower, ext) {
			stem := strings.TrimSuffix(lower, ext)
			return !HasAnySuffix(stem, "_test", "_mock", "_fake")
		}
	}
	return false
}

// IsTSRuleFile reports whether a lowercased filename is a TS/JS file eligible
// for rule scanning (including test files, excluding .d.ts and minified files).
func IsTSRuleFile(lowerName string) bool {
	if HasAnySuffix(lowerName, ".d.ts", ".min.js", ".min.mjs") {
		return false
	}
	return HasAnySuffix(lowerName, ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs")
}

// NextAppRoutePath extracts the HTTP route path from a Next.js App Router
// `route.*` file path. When stripRouteGroups is true, parenthesized route group
// segments such as "(marketing)" are omitted.
func NextAppRoutePath(relPath string, stripRouteGroups bool) (string, bool) {
	p := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "./")
	if !strings.HasPrefix(path.Base(p), "route.") {
		return "", false
	}
	for _, marker := range []string{"src/app/", "app/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			sub := strings.TrimPrefix(p[idx+len(marker):], "/")
			dir := path.Dir(sub)
			if dir == "." || dir == "" {
				return "/", true
			}
			if !stripRouteGroups {
				return "/" + dir, true
			}
			var kept []string
			for _, seg := range strings.Split(dir, "/") {
				if strings.HasPrefix(seg, "(") && strings.HasSuffix(seg, ")") {
					continue
				}
				kept = append(kept, seg)
			}
			if len(kept) == 0 {
				return "/", true
			}
			return "/" + strings.Join(kept, "/"), true
		}
	}
	return "", false
}

// NextPagesAPIRoutePath extracts the HTTP route path from a Next.js Pages API
// route file under `pages/api/` or `src/pages/api/`.
func NextPagesAPIRoutePath(relPath string) (string, bool) {
	p := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "./")
	for _, marker := range []string{"src/pages/api/", "pages/api/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			sub := p[idx+len(marker):]
			sub = strings.TrimSuffix(sub, path.Ext(sub))
			sub = strings.TrimSuffix(sub, "/index")
			if sub == "" || sub == "index" {
				return "/api", true
			}
			return "/api/" + sub, true
		}
	}
	return "", false
}

// ChildServiceDirs computes relative paths of descendant service directories
// under parent so parent scans can mask out nested subservices.
func ChildServiceDirs(parent string, allDirs []string) map[string]bool {
	var excluded map[string]bool
	for _, other := range allDirs {
		if other == parent {
			continue
		}
		var rel string
		if parent == "." {
			rel = other
		} else if strings.HasPrefix(other, parent+"/") {
			rel = strings.TrimPrefix(other, parent+"/")
		} else {
			continue
		}
		if rel != "" && rel != "." {
			if excluded == nil {
				excluded = make(map[string]bool)
			}
			excluded[rel] = true
		}
	}
	return excluded
}

// MaskedFS wraps a base fs.FS and hides all paths matching skipDirs.
type MaskedFS struct {
	base     fs.FS
	skipDirs map[string]bool
}

// NewMaskedFS returns an fs.FS that hides any path inside skipDirs.
func NewMaskedFS(base fs.FS, skipDirs map[string]bool) fs.FS {
	if len(skipDirs) == 0 {
		return base
	}
	return &MaskedFS{base: base, skipDirs: skipDirs}
}

func (m *MaskedFS) isExcluded(name string) bool {
	name = path.Clean(strings.TrimPrefix(name, "./"))
	for d := range m.skipDirs {
		if name == d || strings.HasPrefix(name, d+"/") {
			return true
		}
	}
	return false
}

// Open implements fs.FS.
func (m *MaskedFS) Open(name string) (fs.File, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return m.base.Open(name)
}

// Stat implements fs.StatFS.
func (m *MaskedFS) Stat(name string) (fs.FileInfo, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return fs.Stat(m.base, name)
}

// ReadDir implements fs.ReadDirFS.
func (m *MaskedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries, err := fs.ReadDir(m.base, name)
	if err != nil {
		return nil, err
	}
	out := make([]fs.DirEntry, 0, len(entries))
	cleanDir := path.Clean(strings.TrimPrefix(name, "./"))
	for _, e := range entries {
		child := e.Name()
		if cleanDir != "." && cleanDir != "" {
			child = cleanDir + "/" + e.Name()
		}
		if m.isExcluded(child) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// ContainsFoldASCII performs a zero-allocation ASCII case-insensitive substring
// check. sub may contain any ASCII case.
func ContainsFoldASCII(s, sub string) bool {
	n := len(sub)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerASCII(sub[0])
	for i := 0; i <= len(s)-n; i++ {
		if lowerASCII(s[i]) != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if lowerASCII(s[i+j]) != lowerASCII(sub[j]) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// ContainsAny reports whether s contains at least one of needles.
func ContainsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// ContainsAnyFoldASCII reports whether s contains at least one of needles
// case-insensitively (ASCII).
func ContainsAnyFoldASCII(s string, needles ...string) bool {
	for _, n := range needles {
		if ContainsFoldASCII(s, n) {
			return true
		}
	}
	return false
}

// HasAnyPrefix reports whether s has any of prefixes.
func HasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// HasAnySuffix reports whether s has any of suffixes.
func HasAnySuffix(s string, suffixes ...string) bool {
	for _, sfx := range suffixes {
		if strings.HasSuffix(s, sfx) {
			return true
		}
	}
	return false
}

// LooksLikeTopicName reports whether s resembles a valid Kafka/broker topic name.
func LooksLikeTopicName(s string) bool {
	if len(s) < 2 || len(s) > 128 || strings.ContainsAny(s, " \t\n/\\:") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// IsAllDigits reports whether s is a non-empty ASCII decimal digit string.
func IsAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// SanitizeServiceName converts a package/module/directory name into a clean
// lowercase service slug.
func SanitizeServiceName(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.TrimPrefix(s, "@")
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '.':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}

// ServiceNameFromModule derives a service slug from a Go module path, skipping
// trailing major version segments like v2 or v3.
func ServiceNameFromModule(mod string) string {
	mod = strings.TrimSuffix(strings.TrimSpace(mod), "/")
	parts := strings.Split(mod, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		p := parts[i]
		if len(p) >= 2 && p[0] == 'v' && IsAllDigits(p[1:]) {
			continue
		}
		if s := SanitizeServiceName(p); s != "" {
			return s
		}
	}
	return ""
}

// SortedMapKeys returns the keys of m sorted lexicographically. Returns nil if m is empty.
func SortedMapKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// DedupStrings returns non-empty unique strings from in preserving first-seen order.
func DedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// LimitStrings caps slice to at most max elements.
func LimitStrings(slice []string, max int) []string {
	if len(slice) <= max {
		return slice
	}
	return slice[:max]
}

// ContainsString reports whether want is an element of slice.
func ContainsString(slice []string, want string) bool {
	for _, s := range slice {
		if s == want {
			return true
		}
	}
	return false
}
