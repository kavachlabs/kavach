package replay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

type field struct {
	key string
	val json.RawMessage
}

type fieldMutation struct {
	desc string
	data []byte
}

type pathSeg struct {
	isIndex bool
	key     string
	index   int
}

type jsonNodeKind int

const (
	nodePrimitive jsonNodeKind = iota
	nodeObject
	nodeArray
)

type jsonField struct {
	key string
	val *jsonNode
}

type jsonNode struct {
	kind   jsonNodeKind
	raw    json.RawMessage
	fields []jsonField
	elems  []*jsonNode
}

func (n *jsonNode) encode() []byte {
	var b bytes.Buffer
	n.writeTo(&b)
	return b.Bytes()
}

func (n *jsonNode) writeTo(b *bytes.Buffer) {
	switch n.kind {
	case nodePrimitive:
		b.Write(n.raw)
	case nodeObject:
		b.WriteByte('{')
		for i, f := range n.fields {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(marshalJSONNoEscape(f.key))
			b.WriteByte(':')
			f.val.writeTo(b)
		}
		b.WriteByte('}')
	case nodeArray:
		b.WriteByte('[')
		for i, e := range n.elems {
			if i > 0 {
				b.WriteByte(',')
			}
			e.writeTo(b)
		}
		b.WriteByte(']')
	}
}

func (n *jsonNode) shallowClone() *jsonNode {
	c := *n
	if n.fields != nil {
		c.fields = append([]jsonField(nil), n.fields...)
	}
	if n.elems != nil {
		c.elems = append([]*jsonNode(nil), n.elems...)
	}
	return &c
}

func rawNode(raw json.RawMessage) *jsonNode {
	return &jsonNode{kind: nodePrimitive, raw: raw}
}

func marshalJSONNoEscape(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func jsonStringValue(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func walkJSONStrings(n *jsonNode, fn func(string)) {
	switch n.kind {
	case nodeObject:
		for _, f := range n.fields {
			walkJSONStrings(f.val, fn)
		}
	case nodeArray:
		for _, e := range n.elems {
			walkJSONStrings(e, fn)
		}
	case nodePrimitive:
		if s, ok := jsonStringValue(n.raw); ok {
			fn(s)
		}
	}
}

func updateAtPath(root *jsonNode, segs []pathSeg, fn func(*jsonNode) *jsonNode) *jsonNode {
	if len(segs) == 0 {
		return fn(root)
	}
	c := root.shallowClone()
	seg := segs[0]
	if !seg.isIndex {
		for i, f := range c.fields {
			if f.key == seg.key {
				c.fields[i].val = updateAtPath(f.val, segs[1:], fn)
				break
			}
		}
	} else if seg.index >= 0 && seg.index < len(c.elems) {
		c.elems[seg.index] = updateAtPath(c.elems[seg.index], segs[1:], fn)
	}
	return c
}

func setAtPath(root *jsonNode, segs []pathSeg, val *jsonNode) *jsonNode {
	return updateAtPath(root, segs, func(*jsonNode) *jsonNode { return val })
}

func removeAtPath(root *jsonNode, parentSegs []pathSeg, key string) *jsonNode {
	return updateAtPath(root, parentSegs, func(n *jsonNode) *jsonNode {
		c := n.shallowClone()
		for i, f := range c.fields {
			if f.key == key {
				c.fields = append(c.fields[:i], c.fields[i+1:]...)
				break
			}
		}
		return c
	})
}

func addFieldAtPath(root *jsonNode, parentSegs []pathSeg, key string, val *jsonNode) *jsonNode {
	return updateAtPath(root, parentSegs, func(n *jsonNode) *jsonNode {
		c := n.shallowClone()
		c.fields = append(c.fields, jsonField{key: key, val: val})
		return c
	})
}

func parseJSONNode(b []byte) (*jsonNode, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	n, ok := decodeJSONNode(dec)
	if !ok {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return n, true
}

func parseRootObject(b []byte) (*jsonNode, bool) {
	root, ok := parseJSONNode(b)
	if !ok || root.kind != nodeObject || len(root.fields) == 0 {
		return nil, false
	}
	return root, true
}

func decodeJSONNode(dec *json.Decoder) (*jsonNode, bool) {
	t, err := dec.Token()
	if err != nil {
		return nil, false
	}
	switch v := t.(type) {
	case json.Delim:
		switch v {
		case '{':
			var fs []jsonField
			keys := map[string]bool{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, false
				}
				key, ok := kt.(string)
				if !ok || keys[key] {
					return nil, false
				}
				val, ok := decodeJSONNode(dec)
				if !ok {
					return nil, false
				}
				keys[key] = true
				fs = append(fs, jsonField{key: key, val: val})
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim('}') {
				return nil, false
			}
			return &jsonNode{kind: nodeObject, fields: fs}, true
		case '[':
			var es []*jsonNode
			for dec.More() {
				e, ok := decodeJSONNode(dec)
				if !ok {
					return nil, false
				}
				es = append(es, e)
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim(']') {
				return nil, false
			}
			return &jsonNode{kind: nodeArray, elems: es}, true
		default:
			return nil, false
		}
	case string:
		return rawNode(marshalJSONNoEscape(v)), true
	case json.Number:
		return rawNode(json.RawMessage(v)), true
	case bool:
		if v {
			return rawNode(json.RawMessage("true")), true
		}
		return rawNode(json.RawMessage("false")), true
	case nil:
		return rawNode(json.RawMessage("null")), true
	default:
		return nil, false
	}
}

func isContainerArray(n *jsonNode) bool {
	if n.kind != nodeArray || len(n.elems) == 0 {
		return false
	}
	for _, e := range n.elems {
		if (e.kind == nodeObject && len(e.fields) > 0) || (e.kind == nodeArray && len(e.elems) > 0) {
			return true
		}
	}
	return false
}

func joinFieldPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func appendSeg(segs []pathSeg, seg pathSeg) []pathSeg {
	out := make([]pathSeg, len(segs)+1)
	copy(out, segs)
	out[len(segs)] = seg
	return out
}

func containerHasSemanticLeaf(n *jsonNode, path string, depth int) bool {
	if IsMetadataKey(path) {
		return false
	}
	switch n.kind {
	case nodeObject:
		if depth >= maxMutationDepth || len(n.fields) == 0 {
			return true
		}
		for _, f := range n.fields {
			if containerHasSemanticLeaf(f.val, joinFieldPath(path, f.key), depth+1) {
				return true
			}
		}
		return false
	case nodeArray:
		if depth >= maxMutationDepth || !isContainerArray(n) {
			return true
		}
		for i, e := range n.elems {
			if containerHasSemanticLeaf(e, fmt.Sprintf("%s[%d]", path, i), depth+1) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func arrayElements(v json.RawMessage) ([]json.RawMessage, bool) {
	if len(v) == 0 || v[0] != '[' {
		return nil, false
	}
	var es []json.RawMessage
	if json.Unmarshal(v, &es) != nil || len(es) == 0 {
		return nil, false
	}
	return es, true
}

func encodeArray(es []json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('[')
	for i, e := range es {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(e)
	}
	b.WriteByte(']')
	return b.Bytes()
}

func containsRaw(vs []json.RawMessage, v json.RawMessage) bool {
	for _, x := range vs {
		if bytes.Equal(x, v) {
			return true
		}
	}
	return false
}

// objectFields splits a JSON object into its fields, in order, with compacted
// values. It reports false for anything else, including duplicate keys.
func objectFields(b []byte) ([]field, bool) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var fs []field
	keys := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := t.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil || keys[key] {
			return nil, false
		}
		var c bytes.Buffer
		if err := json.Compact(&c, raw); err != nil {
			return nil, false
		}
		keys[key] = true
		fs = append(fs, field{key, c.Bytes()})
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return fs, len(fs) > 0
}
