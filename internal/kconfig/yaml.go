package kconfig

import (
	"fmt"
	"strconv"
	"strings"
)

// YAMLKind identifies the kind of a parsed YAMLNode.
type YAMLKind int

const (
	YAMLScalar YAMLKind = iota
	YAMLMap
	YAMLSeq
)

// YAMLNode represents a node in a parsed YAML document tree.
type YAMLNode struct {
	Kind   YAMLKind
	Scalar string
	Quoted bool
	Line   int
	Keys   []string
	Fields map[string]*YAMLNode
	Items  []*YAMLNode
}

type yamlLine struct {
	num    int
	indent int
	text   string
}

type yamlQuoteState struct {
	inSingle bool
	inDouble bool
	escaped  bool
}

// step consumes s[i] if inside a quoted string or opening a quote, returning
// handled=true and the last index consumed (which may be i+1 for ” escapes).
func (q *yamlQuoteState) step(s string, i int) (bool, int) {
	c := s[i]
	if q.escaped {
		q.escaped = false
		return true, i
	}
	if q.inDouble {
		if c == '\\' {
			q.escaped = true
		} else if c == '"' {
			q.inDouble = false
		}
		return true, i
	}
	if q.inSingle {
		if c == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				return true, i + 1
			}
			q.inSingle = false
		}
		return true, i
	}
	switch c {
	case '"':
		q.inDouble = true
		return true, i
	case '\'':
		q.inSingle = true
		return true, i
	}
	return false, i
}

// ParseYAML parses YAML bytes with zero external dependencies, supporting
// block/flow mappings and sequences (including multi-line flow collections),
// anchors (&name), aliases (*name), merge keys (<<), and block scalars (|, >).
func ParseYAML(data []byte) (*YAMLNode, error) {
	lines, err := preprocessYAML(string(data))
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return &YAMLNode{Kind: YAMLMap, Fields: map[string]*YAMLNode{}}, nil
	}
	anchors := map[string]*YAMLNode{}
	node, next, err := parseBlock(lines, 0, lines[0].indent, anchors)
	if err != nil {
		return nil, err
	}
	if next < len(lines) {
		return nil, fmt.Errorf("line %d: unexpected content %q", lines[next].num, lines[next].text)
	}
	return node, nil
}

func preprocessYAML(src string) ([]yamlLine, error) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	rawLines := strings.Split(src, "\n")
	var out []yamlLine
	for i, raw := range rawLines {
		lineNum := i + 1
		indent := 0
		for indent < len(raw) {
			if raw[indent] == ' ' {
				indent++
			} else if raw[indent] == '\t' {
				return nil, fmt.Errorf("line %d: tabs are not allowed for YAML indentation", lineNum)
			} else {
				break
			}
		}
		trimmed := strings.TrimRight(stripInlineComment(raw[indent:]), " \t")
		if trimmed == "" || trimmed == "---" || trimmed == "..." {
			continue
		}
		out = append(out, yamlLine{num: lineNum, indent: indent, text: trimmed})
	}
	return out, nil
}

// stripInlineComment removes a trailing YAML comment (# preceded by whitespace
// or at index 0) while preserving # inside single or double quotes.
func stripInlineComment(s string) string {
	var q yamlQuoteState
	for i := 0; i < len(s); i++ {
		if handled, end := q.step(s, i); handled {
			i = end
			continue
		}
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}
	return s
}

func cloneYAMLNode(n *YAMLNode) *YAMLNode {
	if n == nil {
		return nil
	}
	cp := *n
	if len(n.Keys) > 0 {
		cp.Keys = append([]string(nil), n.Keys...)
	}
	if n.Fields != nil {
		cp.Fields = make(map[string]*YAMLNode, len(n.Fields))
		for k, v := range n.Fields {
			cp.Fields[k] = cloneYAMLNode(v)
		}
	}
	if len(n.Items) > 0 {
		cp.Items = make([]*YAMLNode, len(n.Items))
		for i, it := range n.Items {
			cp.Items[i] = cloneYAMLNode(it)
		}
	}
	return &cp
}

func extractYAMLAnchor(s string) (anchor, rest string) {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "&") {
		return "", t
	}
	i := 1
	for i < len(t) && t[i] != ' ' && t[i] != '\t' && t[i] != '[' && t[i] != '{' {
		i++
	}
	if i == 1 {
		return "", t
	}
	return t[1:i], strings.TrimSpace(t[i:])
}

func isYAMLAliasToken(t string) (string, bool) {
	if len(t) > 1 && t[0] == '*' && !strings.ContainsAny(t[1:], " \t*/[]{},\"'") {
		return t[1:], true
	}
	return "", false
}

func collectYAMLFlow(lines []yamlLine, pos int, initial string) (string, int, error) {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(initial))
	var q yamlQuoteState
	depth := 0
	scan := func(seg string) {
		for i := 0; i < len(seg); i++ {
			if handled, end := q.step(seg, i); handled {
				i = end
				continue
			}
			switch seg[i] {
			case '[', '{':
				depth++
			case ']', '}':
				if depth > 0 {
					depth--
				}
			}
		}
	}
	scan(b.String())
	for depth > 0 {
		pos++
		if pos >= len(lines) {
			return "", pos, fmt.Errorf("line %d: unterminated YAML flow collection", lines[pos-1].num)
		}
		seg := strings.TrimSpace(lines[pos].text)
		b.WriteByte(' ')
		b.WriteString(seg)
		scan(seg)
	}
	return b.String(), pos + 1, nil
}

func parseFlowValue(lines []yamlLine, pos int, initial string, lineNum int, anchors map[string]*YAMLNode) (*YAMLNode, int, error) {
	flowText, nextPos, err := collectYAMLFlow(lines, pos, initial)
	if err != nil {
		return nil, pos, err
	}
	node, err := parseInlineValue(flowText, lineNum, anchors)
	if err != nil {
		return nil, pos, err
	}
	return node, nextPos, nil
}

func parseBlock(lines []yamlLine, pos, baseIndent int, anchors map[string]*YAMLNode) (*YAMLNode, int, error) {
	if pos >= len(lines) {
		return &YAMLNode{Kind: YAMLScalar}, pos, nil
	}
	t := lines[pos].text
	if strings.HasPrefix(t, "[") || strings.HasPrefix(t, "{") {
		return parseFlowValue(lines, pos, t, lines[pos].num, anchors)
	}
	if isSeqItem(t) {
		return parseSeq(lines, pos, baseIndent, anchors)
	}
	return parseMap(lines, pos, baseIndent, anchors)
}

func isSeqItem(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

func parseSeq(lines []yamlLine, pos, baseIndent int, anchors map[string]*YAMLNode) (*YAMLNode, int, error) {
	seq := &YAMLNode{Kind: YAMLSeq, Line: lines[pos].num}
	for pos < len(lines) {
		ln := lines[pos]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, pos, fmt.Errorf("line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, baseIndent)
		}
		if !isSeqItem(ln.text) {
			break
		}
		rest := ""
		itemIndent := ln.indent + 2
		if len(ln.text) > 1 {
			rest = strings.TrimLeft(ln.text[1:], " ")
			if spaces := len(ln.text) - 1 - len(rest); spaces > 0 {
				itemIndent = ln.indent + 1 + spaces
			}
		}

		itemAnchor, rem := extractYAMLAnchor(rest)
		appendItem := func(n *YAMLNode) {
			if itemAnchor != "" {
				anchors[itemAnchor] = n
			}
			seq.Items = append(seq.Items, n)
		}

		if rem == "" {
			pos++
			if pos >= len(lines) || lines[pos].indent <= baseIndent {
				appendItem(&YAMLNode{Kind: YAMLScalar, Line: ln.num})
				continue
			}
			child, next, err := parseBlock(lines, pos, lines[pos].indent, anchors)
			if err != nil {
				return nil, next, err
			}
			appendItem(child)
			pos = next
			continue
		}

		if k, v, ok := splitKeyValue(rem); ok {
			m := &YAMLNode{Kind: YAMLMap, Line: ln.num, Fields: map[string]*YAMLNode{}}
			valNode, next, err := parseValue(lines, pos, itemIndent, v, ln.num, anchors)
			if err != nil {
				return nil, next, err
			}
			var merges []*YAMLNode
			m.setFieldOrMerge(k, valNode, &merges)
			pos = next
			if pos < len(lines) && lines[pos].indent >= itemIndent && !isSeqItem(lines[pos].text) {
				if lines[pos].indent != itemIndent {
					return nil, pos, fmt.Errorf("line %d: mapping indentation %d does not match %d", lines[pos].num, lines[pos].indent, itemIndent)
				}
				pos, err = parseMapInto(m, lines, pos, itemIndent, anchors, &merges)
				if err != nil {
					return nil, pos, err
				}
			}
			if len(merges) > 0 {
				if err := applyYAMLMerges(m, merges); err != nil {
					return nil, pos, err
				}
			}
			appendItem(m)
			continue
		}

		if strings.HasPrefix(rem, "[") || strings.HasPrefix(rem, "{") {
			val, nextPos, err := parseFlowValue(lines, pos, rem, ln.num, anchors)
			if err != nil {
				return nil, pos, err
			}
			appendItem(val)
			pos = nextPos
			continue
		}

		val, err := parseInlineValue(rem, ln.num, anchors)
		if err != nil {
			return nil, pos, err
		}
		appendItem(val)
		pos++
	}
	return seq, pos, nil
}

func parseMap(lines []yamlLine, pos, baseIndent int, anchors map[string]*YAMLNode) (*YAMLNode, int, error) {
	m := &YAMLNode{Kind: YAMLMap, Line: lines[pos].num, Fields: map[string]*YAMLNode{}}
	var merges []*YAMLNode
	next, err := parseMapInto(m, lines, pos, baseIndent, anchors, &merges)
	if err != nil {
		return nil, next, err
	}
	if len(merges) > 0 {
		if err := applyYAMLMerges(m, merges); err != nil {
			return nil, next, err
		}
	}
	return m, next, nil
}

func parseMapInto(m *YAMLNode, lines []yamlLine, pos, baseIndent int, anchors map[string]*YAMLNode, merges *[]*YAMLNode) (int, error) {
	for pos < len(lines) {
		ln := lines[pos]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return pos, fmt.Errorf("line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, baseIndent)
		}
		if isSeqItem(ln.text) {
			break
		}
		k, v, ok := splitKeyValue(ln.text)
		if !ok {
			return pos, fmt.Errorf("line %d: expected key: value, got %q", ln.num, ln.text)
		}
		valNode, next, err := parseValue(lines, pos, baseIndent, v, ln.num, anchors)
		if err != nil {
			return next, err
		}
		m.setFieldOrMerge(k, valNode, merges)
		pos = next
	}
	return pos, nil
}

func parseValue(lines []yamlLine, pos, parentIndent int, rawVal string, lineNum int, anchors map[string]*YAMLNode) (*YAMLNode, int, error) {
	anchor, rem := extractYAMLAnchor(rawVal)
	store := func(n *YAMLNode) *YAMLNode {
		if anchor != "" {
			anchors[anchor] = n
		}
		return n
	}

	if rem == "|" || rem == ">" || rem == "|-" || rem == ">-" || rem == "|+" || rem == ">+" {
		pos++
		var parts []string
		blockIndent := -1
		for pos < len(lines) && lines[pos].indent > parentIndent {
			if blockIndent < 0 {
				blockIndent = lines[pos].indent
			}
			pad := ""
			if lines[pos].indent > blockIndent {
				pad = strings.Repeat(" ", lines[pos].indent-blockIndent)
			}
			parts = append(parts, pad+lines[pos].text)
			pos++
		}
		sep := "\n"
		if strings.HasPrefix(rem, ">") {
			sep = " "
		}
		return store(&YAMLNode{Kind: YAMLScalar, Scalar: strings.Join(parts, sep), Line: lineNum}), pos, nil
	}

	if rem != "" {
		if strings.HasPrefix(rem, "[") || strings.HasPrefix(rem, "{") {
			val, nextPos, err := parseFlowValue(lines, pos, rem, lineNum, anchors)
			if err != nil {
				return nil, pos, err
			}
			return store(val), nextPos, nil
		}
		val, err := parseInlineValue(rem, lineNum, anchors)
		if err != nil {
			return nil, pos, err
		}
		return store(val), pos + 1, nil
	}

	// Empty inline value: check if the next line begins a nested block or a
	// sequence at the same indentation (YAML allows seq items at parentIndent).
	pos++
	if pos >= len(lines) {
		return store(&YAMLNode{Kind: YAMLScalar, Line: lineNum}), pos, nil
	}
	next := lines[pos]
	if next.indent > parentIndent || (next.indent == parentIndent && isSeqItem(next.text)) {
		node, nextPos, err := parseBlock(lines, pos, next.indent, anchors)
		if err != nil {
			return nil, nextPos, err
		}
		return store(node), nextPos, nil
	}
	return store(&YAMLNode{Kind: YAMLScalar, Line: lineNum}), pos, nil
}

func (n *YAMLNode) addField(k string, v *YAMLNode) {
	if _, exists := n.Fields[k]; !exists {
		n.Keys = append(n.Keys, k)
	}
	n.Fields[k] = v
}

func (n *YAMLNode) setFieldOrMerge(k string, val *YAMLNode, merges *[]*YAMLNode) {
	if k == "<<" {
		if val.Kind == YAMLSeq {
			*merges = append(*merges, val.Items...)
		} else {
			*merges = append(*merges, val)
		}
		return
	}
	n.addField(k, val)
}

func applyYAMLMerges(m *YAMLNode, merges []*YAMLNode) error {
	for _, src := range merges {
		if src == nil || src.Kind != YAMLMap {
			line := 0
			if src != nil {
				line = src.Line
			}
			return fmt.Errorf("line %d: merge key << expects mapping or sequence of mappings", line)
		}
		for _, mk := range src.Keys {
			if _, exists := m.Fields[mk]; !exists {
				m.Keys = append(m.Keys, mk)
				m.Fields[mk] = cloneYAMLNode(src.Fields[mk])
			}
		}
	}
	return nil
}

// splitKeyValue splits "key: value" or "key:" into (key, value, true).
// A colon only separates key from value if it is at the end of the line or
// followed by whitespace (or immediately follows a quoted key), so keys and
// values containing internal colons like "kafka:events_enriched" remain intact.
func splitKeyValue(s string) (key, val string, ok bool) {
	if len(s) == 0 || s[0] == '{' || s[0] == '[' {
		return "", "", false
	}
	if s[0] == '"' || s[0] == '\'' {
		end := scanQuotedEnd(s)
		if end < 0 {
			return "", "", false
		}
		j := end + 1
		for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
			j++
		}
		if j >= len(s) || s[j] != ':' {
			return "", "", false
		}
		k, _, err := parseScalar(s[:end+1])
		if err != nil {
			return "", "", false
		}
		return k, strings.TrimSpace(s[j+1:]), true
	}
	var q yamlQuoteState
	for i := 0; i < len(s); i++ {
		if handled, end := q.step(s, i); handled {
			i = end
			continue
		}
		if s[i] == ':' && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
			rawKey := strings.TrimSpace(s[:i])
			if rawKey == "" {
				return "", "", false
			}
			k, _, err := parseScalar(rawKey)
			if err != nil {
				return "", "", false
			}
			return k, strings.TrimSpace(s[i+1:]), true
		}
	}
	return "", "", false
}

// scanQuotedEnd returns the index of the closing quote matching s[0] ('"' or
// '\”), or -1 if unterminated.
func scanQuotedEnd(s string) int {
	if len(s) < 2 || (s[0] != '"' && s[0] != '\'') {
		return -1
	}
	var q yamlQuoteState
	_, _ = q.step(s, 0)
	for i := 1; i < len(s); i++ {
		_, end := q.step(s, i)
		if !q.inSingle && !q.inDouble {
			return end
		}
		i = end
	}
	return -1
}

func parseInlineValue(s string, lineNum int, anchors map[string]*YAMLNode) (*YAMLNode, error) {
	anchor, s := extractYAMLAnchor(s)
	wrap := func(n *YAMLNode) *YAMLNode {
		if anchor != "" && anchors != nil {
			anchors[anchor] = n
		}
		return n
	}

	if name, ok := isYAMLAliasToken(s); ok {
		target, exists := anchors[name]
		if !exists {
			return nil, fmt.Errorf("line %d: undefined YAML alias *%s", lineNum, name)
		}
		return wrap(cloneYAMLNode(target)), nil
	}

	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return nil, fmt.Errorf("line %d: unterminated flow sequence %q", lineNum, s)
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		seq := &YAMLNode{Kind: YAMLSeq, Line: lineNum}
		if inner == "" {
			return wrap(seq), nil
		}
		parts, err := splitFlowItems(inner, lineNum)
		if err != nil {
			return nil, err
		}
		for _, p := range parts {
			if p == "" {
				continue
			}
			item, err := parseInlineValue(p, lineNum, anchors)
			if err != nil {
				return nil, err
			}
			seq.Items = append(seq.Items, item)
		}
		return wrap(seq), nil
	}

	if strings.HasPrefix(s, "{") {
		if !strings.HasSuffix(s, "}") {
			return nil, fmt.Errorf("line %d: unterminated flow mapping %q", lineNum, s)
		}
		inner := strings.TrimSpace(s[1 : len(s)-1])
		m := &YAMLNode{Kind: YAMLMap, Line: lineNum, Fields: map[string]*YAMLNode{}}
		if inner == "" {
			return wrap(m), nil
		}
		parts, err := splitFlowItems(inner, lineNum)
		if err != nil {
			return nil, err
		}
		var merges []*YAMLNode
		for _, p := range parts {
			if p == "" {
				continue
			}
			k, v, ok := splitKeyValue(p)
			if !ok {
				return nil, fmt.Errorf("line %d: expected key: value in flow mapping, got %q", lineNum, p)
			}
			var valNode *YAMLNode
			if v == "" {
				valNode = &YAMLNode{Kind: YAMLScalar, Line: lineNum}
			} else {
				valNode, err = parseInlineValue(v, lineNum, anchors)
				if err != nil {
					return nil, err
				}
			}
			m.setFieldOrMerge(k, valNode, &merges)
		}
		if len(merges) > 0 {
			if err := applyYAMLMerges(m, merges); err != nil {
				return nil, err
			}
		}
		return wrap(m), nil
	}

	val, quoted, err := parseScalar(s)
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", lineNum, err)
	}
	return wrap(&YAMLNode{Kind: YAMLScalar, Scalar: val, Quoted: quoted, Line: lineNum}), nil
}

func splitFlowItems(s string, lineNum int) ([]string, error) {
	var parts []string
	var q yamlQuoteState
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		if handled, end := q.step(s, i); handled {
			i = end
			continue
		}
		switch s[i] {
		case '[', '{':
			depth++
		case ']', '}':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("line %d: unexpected %q in flow collection", lineNum, s[i])
			}
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if q.inSingle || q.inDouble || depth != 0 {
		return nil, fmt.Errorf("line %d: unterminated string or bracket in flow collection", lineNum)
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts, nil
}

func parseScalar(s string) (val string, quoted bool, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false, nil
	}
	if s[0] == '"' {
		if len(s) < 2 || s[len(s)-1] != '"' {
			return "", true, fmt.Errorf("unterminated double-quoted string %q", s)
		}
		u, err := strconv.Unquote(s)
		if err != nil {
			return "", true, fmt.Errorf("invalid double-quoted string %q: %w", s, err)
		}
		return u, true, nil
	}
	if s[0] == '\'' {
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return "", true, fmt.Errorf("unterminated single-quoted string %q", s)
		}
		inner := s[1 : len(s)-1]
		var b strings.Builder
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return "", true, fmt.Errorf("unescaped single quote in %q", s)
			}
			b.WriteByte(inner[i])
		}
		return b.String(), true, nil
	}
	return s, false, nil
}

// Field returns the child node for key on a mapping node, or nil if n is nil,
// not a mapping, or key is absent.
func (n *YAMLNode) Field(key string) *YAMLNode {
	if n == nil || n.Kind != YAMLMap {
		return nil
	}
	return n.Fields[key]
}

// IsNull reports whether n is nil or an unquoted empty/null/~ scalar.
func (n *YAMLNode) IsNull() bool {
	if n == nil {
		return true
	}
	if n.Kind != YAMLScalar || n.Quoted {
		return false
	}
	s := strings.ToLower(n.Scalar)
	return s == "" || s == "null" || s == "~"
}

// StringValue returns the scalar text of n, or "" if n is nil, non-scalar, or null.
func (n *YAMLNode) StringValue() string {
	if n == nil || n.Kind != YAMLScalar || n.IsNull() {
		return ""
	}
	return n.Scalar
}

// AsString decodes a scalar node as a string (returning "" for null).
func (n *YAMLNode) AsString() (string, error) {
	if n == nil {
		return "", nil
	}
	if n.Kind != YAMLScalar {
		return "", fmt.Errorf("line %d: expected scalar string", n.Line)
	}
	if n.IsNull() {
		return "", nil
	}
	return n.Scalar, nil
}

func parseScalarNum[T any](n *YAMLNode, kindName string, parse func(string) (T, error)) (T, error) {
	var zero T
	if n == nil || n.IsNull() {
		return zero, nil
	}
	if n.Kind != YAMLScalar {
		return zero, fmt.Errorf("line %d: expected %s", n.Line, kindName)
	}
	v, err := parse(n.Scalar)
	if err != nil {
		return zero, fmt.Errorf("line %d: invalid %s %q", n.Line, kindName, n.Scalar)
	}
	return v, nil
}

// AsInt decodes a scalar node as an int.
func (n *YAMLNode) AsInt() (int, error) {
	return parseScalarNum(n, "integer", strconv.Atoi)
}

// AsInt64 decodes a scalar node as an int64.
func (n *YAMLNode) AsInt64() (int64, error) {
	return parseScalarNum(n, "integer", func(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) })
}

// AsBool decodes a scalar node as a boolean.
func (n *YAMLNode) AsBool() (bool, error) {
	if n == nil || n.IsNull() {
		return false, nil
	}
	if n.Kind != YAMLScalar {
		return false, fmt.Errorf("line %d: expected boolean", n.Line)
	}
	switch strings.ToLower(strings.TrimSpace(n.Scalar)) {
	case "true", "yes", "on", "1":
		return true, nil
	case "false", "no", "off", "0":
		return false, nil
	default:
		return false, fmt.Errorf("line %d: invalid boolean %q", n.Line, n.Scalar)
	}
}

// AsBoolPtr decodes a scalar node as *bool (returning nil for null).
func (n *YAMLNode) AsBoolPtr() (*bool, error) {
	if n == nil || n.IsNull() {
		return nil, nil
	}
	v, err := n.AsBool()
	if err != nil {
		return nil, err
	}
	return BoolPtr(v), nil
}

// AsFloat64 decodes a scalar node as a float64.
func (n *YAMLNode) AsFloat64() (float64, error) {
	return parseScalarNum(n, "number", func(s string) (float64, error) { return strconv.ParseFloat(s, 64) })
}

// AsStringSlice decodes a sequence node as []string.
func (n *YAMLNode) AsStringSlice() ([]string, error) {
	if n == nil || n.IsNull() {
		return nil, nil
	}
	if n.Kind != YAMLSeq {
		return nil, fmt.Errorf("line %d: expected list", n.Line)
	}
	out := make([]string, 0, len(n.Items))
	for _, item := range n.Items {
		s, err := item.AsString()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// FormatYAMLScalar formats a Go string as a clean YAML scalar, quoting only
// when necessary so values like "kafka:events_charged_in_advance" and
// "$.transaction_id" remain unquoted and human-readable.
func FormatYAMLScalar(s string) string {
	if s == "" {
		return `""`
	}
	if needsYAMLQuotes(s) {
		return strconv.Quote(s)
	}
	return s
}

func needsYAMLQuotes(s string) bool {
	if strings.TrimSpace(s) != s {
		return true
	}
	switch strings.ToLower(s) {
	case "true", "false", "null", "~", "yes", "no", "on", "off":
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	switch s[0] {
	case '-', '?', ':', '[', ']', '{', '}', '#', '&', '*', '!', '|', '>', '\'', '"', '%', '@', '`', ',':
		return true
	}
	if strings.HasSuffix(s, ":") {
		return true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\'' || c == '\n' || c == '\r' || c == '\t' ||
			c == '[' || c == ']' || c == '{' || c == '}' || c == ',' || c == '#' {
			return true
		}
		if c == ':' && i+1 < len(s) && (s[i+1] == ' ' || s[i+1] == '\t') {
			return true
		}
	}
	return false
}

// FormatYAMLInlineList formats items as a YAML flow sequence "[a, b]".
func FormatYAMLInlineList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = FormatYAMLScalar(it)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// YAMLWriter builds clean, deterministic YAML documents.
type YAMLWriter struct {
	strings.Builder
}

// Line writes a literal YAML line followed by a newline.
func (w *YAMLWriter) Line(s string) {
	w.WriteString(s)
	w.WriteByte('\n')
}

// Raw writes an indented "key: rawVal" line.
func (w *YAMLWriter) Raw(indent int, key, rawVal string) {
	w.WriteString(strings.Repeat(" ", indent))
	w.WriteString(key)
	w.WriteString(": ")
	w.WriteString(rawVal)
	w.WriteByte('\n')
}

// KVAlways writes an indented "key: scalar" line, quoting val if needed.
func (w *YAMLWriter) KVAlways(indent int, key, val string) {
	w.Raw(indent, key, FormatYAMLScalar(val))
}

// KV writes an indented "key: scalar" line only when val is non-empty.
func (w *YAMLWriter) KV(indent int, key, val string) {
	if val != "" {
		w.KVAlways(indent, key, val)
	}
}

// List writes an indented inline list line only when vals is non-empty.
func (w *YAMLWriter) List(indent int, key string, vals []string) {
	if len(vals) > 0 {
		w.Raw(indent, key, FormatYAMLInlineList(vals))
	}
}

// Int writes an indented integer line only when val > 0.
func (w *YAMLWriter) Int(indent int, key string, val int) {
	if val > 0 {
		w.Raw(indent, key, strconv.Itoa(val))
	}
}

// IntPtr writes an indented integer line only when val != nil.
func (w *YAMLWriter) IntPtr(indent int, key string, val *int) {
	if val != nil {
		w.Raw(indent, key, strconv.Itoa(*val))
	}
}

// Bool writes an indented "key: true" line only when val is true.
func (w *YAMLWriter) Bool(indent int, key string, val bool) {
	if val {
		w.Raw(indent, key, "true")
	}
}

// BoolAlways writes an indented "key: true|false" line.
func (w *YAMLWriter) BoolAlways(indent int, key string, val bool) {
	w.Raw(indent, key, strconv.FormatBool(val))
}

// BoolPtr writes an indented boolean line only when val != nil.
func (w *YAMLWriter) BoolPtr(indent int, key string, val *bool) {
	if val != nil {
		w.BoolAlways(indent, key, *val)
	}
}

// Bytes returns the accumulated YAML output.
func (w *YAMLWriter) Bytes() []byte {
	return []byte(w.String())
}
