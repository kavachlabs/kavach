// Package scanutil provides stdlib-only static-scanning primitives shared by
// internal/onboard/core and internal/kmap/core (comment strippers, manifest
// parsers, Go AST/import helpers, skip-dir/test filters, and block scanners).
package scanutil

import (
	"regexp"
	"sort"
	"strings"
)

// StripCStyleCommentsPreserveLines removes // and /* ... */ comments while
// keeping single-, double-, and backtick-quoted literals intact and preserving
// every newline for exact line numbers.
func StripCStyleCommentsPreserveLines(src string) string {
	return stripCommentsPreserveLines(src, '/', true, false)
}

// StripSQLCommentsPreserveLines removes -- and /* ... */ SQL comments while
// preserving single- and double-quoted SQL literals (including doubled-quote
// escapes) and preserving all newlines.
func StripSQLCommentsPreserveLines(src string) string {
	return stripCommentsPreserveLines(src, '-', false, true)
}

func stripCommentsPreserveLines(src string, lineCh byte, backtick, doubledQuote bool) string {
	var b strings.Builder
	b.Grow(len(src))
	n := len(src)
	var quote byte
	inLine, inBlock := false, false

	for i := 0; i < n; i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlock {
			if c == '\n' {
				b.WriteByte('\n')
			} else if c == '*' && i+1 < n && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if quote != 0 {
			b.WriteByte(c)
			if !doubledQuote && c == '\\' && i+1 < n {
				i++
				b.WriteByte(src[i])
			} else if c == quote {
				if doubledQuote && i+1 < n && src[i+1] == quote {
					b.WriteByte(src[i+1])
					i++
				} else {
					quote = 0
				}
			}
			continue
		}
		if c == '\'' || c == '"' || (backtick && c == '`') {
			quote = c
			b.WriteByte(c)
			continue
		}
		if i+1 < n {
			if c == lineCh && src[i+1] == lineCh {
				inLine = true
				i++
				continue
			}
			if c == '/' && src[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// HashCommentIndex returns the index of the first unquoted '#' in s, or -1.
func HashCommentIndex(s string) int { return findByteOutsideQuotes(s, '#') }

// StripHashComment returns s with any unquoted '#' comment removed.
func StripHashComment(s string) string {
	if idx := HashCommentIndex(s); idx >= 0 {
		return s[:idx]
	}
	return s
}

// FindClosingBracketOutsideQuotes returns the index of the first unquoted ']' in s, or -1.
func FindClosingBracketOutsideQuotes(s string) int { return findByteOutsideQuotes(s, ']') }

func findByteOutsideQuotes(s string, target byte) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == target {
			return i
		}
	}
	return -1
}

// ExtractQuotedStrings extracts all single- or double-quoted literal contents from s.
func ExtractQuotedStrings(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] == '"' || s[i] == '\'' {
			q := s[i]
			start := i + 1
			j := start
			for j < len(s) && s[j] != q {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				j++
			}
			if j < len(s) {
				out = append(out, s[start:j])
				i = j
			}
		}
	}
	return out
}

// ScanBalanced finds the closing delimiter matching s[openIdx] == openCh while
// skipping single-, double-, and backtick-quoted string literals.
func ScanBalanced(s string, openIdx int, openCh, closeCh byte) (int, bool) {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != openCh {
		return -1, false
	}
	depth := 0
	var quote byte
	for i := openIdx; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote = c
			continue
		}
		if c == openCh {
			depth++
		} else if c == closeCh {
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return -1, false
}

// FuncBlock describes a 0-based inclusive line span for a function or block.
type FuncBlock struct {
	Name      string
	StartLine int
	EndLine   int
}

// ExtractBraceBlocks finds brace-delimited function blocks whose header matches reHeader.
func ExtractBraceBlocks(lines []string, mask []bool, reHeader *regexp.Regexp) []FuncBlock {
	var blocks []FuncBlock
	for i := 0; i < len(lines); i++ {
		if mask != nil && (i >= len(mask) || !mask[i]) {
			continue
		}
		m := reHeader.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		name := "handler"
		for g := 1; g < len(m); g++ {
			if strings.TrimSpace(m[g]) != "" {
				name = strings.TrimSpace(m[g])
				break
			}
		}
		depth, opened, endIdx := 0, false, i
		for j := i; j < len(lines); j++ {
			if mask != nil && (j >= len(mask) || !mask[j]) {
				break
			}
			opens, closes := strings.Count(lines[j], "{"), strings.Count(lines[j], "}")
			if opens > 0 {
				opened = true
			}
			depth += opens - closes
			endIdx = j
			if opened && depth <= 0 {
				break
			}
		}
		if opened {
			blocks = append(blocks, FuncBlock{Name: name, StartLine: i, EndLine: endIdx})
		}
	}
	return blocks
}

// ExtractIndentBlocks finds indentation-delimited function blocks whose header
// matches reHeader with group 1 = leading whitespace and group 2 = name.
func ExtractIndentBlocks(lines []string, reHeader *regexp.Regexp) []FuncBlock {
	var blocks []FuncBlock
	for i := 0; i < len(lines); i++ {
		m := reHeader.FindStringSubmatch(lines[i])
		if len(m) < 3 {
			continue
		}
		baseIndent, endIdx := len(m[1]), i
		for j := i + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == "" {
				continue
			}
			if len(lines[j])-len(strings.TrimLeft(lines[j], " \t")) <= baseIndent {
				break
			}
			endIdx = j
		}
		blocks = append(blocks, FuncBlock{Name: m[2], StartLine: i, EndLine: endIdx})
	}
	return blocks
}

// HasBraceLoopMatching reports whether any brace-delimited loop starting with
// one of prefixes contains a line matching reHint.
func HasBraceLoopMatching(lines []string, mask []bool, prefixes []string, reHint *regexp.Regexp) bool {
	inLoop, loopDepth, depth := false, 0, 0
	for i, l := range lines {
		if mask != nil && (i >= len(mask) || !mask[i]) {
			continue
		}
		if !inLoop && HasAnyPrefix(strings.TrimSpace(l), prefixes...) {
			inLoop, loopDepth = true, depth
		}
		if inLoop && reHint.MatchString(l) {
			return true
		}
		depth += strings.Count(l, "{") - strings.Count(l, "}")
		if inLoop && depth <= loopDepth && strings.Contains(l, "}") {
			inLoop = false
		}
	}
	return false
}

// HasIndentLoopMatching reports whether any indentation-delimited loop starting
// with one of prefixes contains a line matching reHint.
func HasIndentLoopMatching(lines []string, prefixes []string, reHint *regexp.Regexp) bool {
	inLoop, loopIndent := false, -1
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " \t"))
		if inLoop && indent <= loopIndent {
			inLoop = false
		}
		if HasAnyPrefix(trimmed, prefixes...) {
			inLoop, loopIndent = true, indent
		}
		if inLoop && reHint.MatchString(l) {
			return true
		}
	}
	return false
}

// ComputeLineStarts returns the byte offset of each 1-based line in s.
func ComputeLineStarts(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// OffsetToLine converts a byte offset into a 1-based line number using lineStarts.
func OffsetToLine(lineStarts []int, offset int) int {
	if idx := sort.Search(len(lineStarts), func(i int) bool { return lineStarts[i] > offset }); idx > 0 {
		return idx
	}
	return 1
}

// SplitLines normalizes CRLF to LF and splits src into lines.
func SplitLines(src string) []string {
	if strings.Contains(src, "\r\n") {
		src = strings.ReplaceAll(src, "\r\n", "\n")
	}
	return strings.Split(src, "\n")
}

// LineAt returns the 1-based line from lines, or "" if out of bounds.
func LineAt(lines []string, line int) string {
	if line < 1 || line > len(lines) {
		return ""
	}
	return lines[line-1]
}
