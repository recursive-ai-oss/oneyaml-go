package edit

import (
	"bytes"
	"sort"

	"oneyaml.dev/go/internal/cst"
	"oneyaml.dev/go/internal/parse"
)

const coreTagPrefix = "tag:yaml.org,2002:"

// Tags resolves the tags of a tree. It reads the %TAG directives of a document
// once, so that the work does not grow with tags times directives. The zero
// value is ready to use, for one source at a time.
type Tags struct {
	dirs     []byte // the directive text that prefixes holds
	prefixes map[string][]byte
	scanned  int // directive bytes read, for the work guard
}

var (
	corePrefix = []byte(coreTagPrefix)
	shorthand  = []byte("!!")
	bang       = []byte("!")
)

// prefix returns the prefix that the last %TAG directive in dirs gives the
// handle, or nil.
func (h *Tags) prefix(dirs, handle []byte) []byte {
	if len(dirs) == 0 {
		return nil
	}
	if len(h.dirs) != len(dirs) || &h.dirs[0] != &dirs[0] {
		h.read(dirs)
	}
	return h.prefixes[string(handle)]
}

func (h *Tags) read(dirs []byte) {
	h.dirs, h.prefixes = dirs, map[string][]byte{}
	h.scanned += len(dirs)
	for i := 0; i < len(dirs); {
		end := i
		for end < len(dirs) && dirs[end] != '\n' && dirs[end] != '\r' {
			end++
		}
		if line := dirs[i:end]; bytes.HasPrefix(line, []byte("%TAG")) {
			// "%TAG", the handle, the prefix.
			line = bytes.TrimLeft(line[4:], " \t")
			if k := bytes.IndexAny(line, " \t"); k > 0 {
				rest := bytes.TrimLeft(line[k:], " \t")
				if e := bytes.IndexAny(rest, " \t"); e >= 0 {
					rest = rest[:e]
				}
				if len(rest) > 0 {
					h.prefixes[string(line[:k])] = rest
				}
			}
		}
		i = end + 1
	}
}

// handle returns the length of the handle of the tag, which is "!!", "!name!"
// or "!", and 0 for a verbatim tag and for the non-specific tag "!".
func handleLen(tag []byte) int {
	if len(tag) < 2 || tag[1] == '<' && tag[len(tag)-1] == '>' {
		return 0
	}
	if i := bytes.IndexByte(tag[1:], '!'); i >= 0 {
		return i + 2
	}
	return 1
}

// resolve returns the full name of the tag of node n as two parts to be read one
// after the other, so that looking at a tag under a long prefix builds nothing.
func (h *Tags) resolve(t *cst.Tree, src []byte, n int32) (a, b []byte) {
	p := t.PropOf(n)
	tag := src[p.TagStart:p.TagEnd]
	k := handleLen(tag)
	if k == 0 {
		if len(tag) >= 3 && tag[1] == '<' && tag[len(tag)-1] == '>' {
			return tag[2 : len(tag)-1], nil
		}
		return bang, nil
	}
	if a = h.prefix(directives(t, src, n), tag[:k]); a == nil {
		switch {
		case k == 2 && tag[1] == '!':
			a = corePrefix
		case k == 1:
			a = bang
		default:
			return tag, nil // undeclared handle: keep the text
		}
	}
	return a, tag[k:]
}

// hasPrefix2 reports whether a followed by b is longer than p and starts with it.
func hasPrefix2(a, b, p []byte) bool {
	if len(a)+len(b) <= len(p) {
		return false
	}
	n := min(len(a), len(p))
	return bytes.Equal(a[:n], p[:n]) && bytes.Equal(b[:len(p)-n], p[n:])
}

// is2 reports whether a followed by b is s.
func is2(a, b []byte, s string) bool {
	return len(a)+len(b) == len(s) && string(a) == s[:len(a)] && string(b) == s[len(a):]
}

// secondary returns the name after "!!" of a tag in the core namespace, however
// it is written, in two parts.
func secondary(a, b []byte) (x, y []byte, ok bool) {
	for _, p := range [2][]byte{corePrefix, shorthand} {
		if hasPrefix2(a, b, p) {
			if len(a) >= len(p) {
				return a[len(p):], b, true
			}
			return nil, b[len(p)-len(a):], true
		}
	}
	return a, b, false
}

// coreTags are the schema's own tags; returning these strings keeps the common
// case from allocating.
var coreTags = [...]string{"!!str", "!!int", "!!float", "!!bool", "!!null", "!!map", "!!seq", "!!binary", "!!timestamp"}

// Canon returns the tag of node n in the form the rest of the planner compares:
// a tag in the core namespace, however it is written ("!!str",
// "!<tag:yaml.org,2002:str>", or through a %TAG handle), is "!!name"; any other
// tag is its full name, which for a local tag such as "!foo" is the text as
// written. n must carry a tag.
func (h *Tags) Canon(t *cst.Tree, src []byte, n int32) string {
	a, b := h.resolve(t, src, n)
	x, y, core := secondary(a, b)
	if !core {
		return string(a) + string(b)
	}
	for _, c := range coreTags {
		if is2(x, y, c[2:]) {
			return c
		}
	}
	return "!!" + string(x) + string(y)
}

// CanonTag is Canon for a caller that asks about one node.
func CanonTag(t *cst.Tree, src []byte, n int32) string {
	var h Tags
	return h.Canon(t, src, n)
}

// NodeCost is parse.NodeCost of node n: what bringing it in again counts.
func (h *Tags) NodeCost(t *cst.Tree, src []byte, n int32) int {
	t.SettleTo(n)
	nd := &t.Nodes[n]
	value := 0
	switch nd.Kind {
	case cst.Scalar:
		value = int(nd.End - nd.Start)
	case cst.Alias:
		value = int(nd.End-nd.Start) - 1
	}
	anchor := 0
	if p := t.PropOf(n); p != nil && p.HasAnchor() {
		anchor = int(p.AnchorEnd - p.AnchorStart)
	}
	written, asWritten := h.tagLens(t, src, n)
	return parse.NodeCost(value, anchor, written, asWritten)
}

// TagCost is the part of NodeCost that the tag of node n makes up.
func (h *Tags) TagCost(t *cst.Tree, src []byte, n int32) int {
	written, asWritten := h.tagLens(t, src, n)
	return parse.NodeCost(0, 0, written, asWritten)
}

// tagLens returns the two lengths of the tag of node n that NodeCost takes.
func (h *Tags) tagLens(t *cst.Tree, src []byte, n int32) (written, asWritten int) {
	p := t.PropOf(n)
	if p == nil || !p.HasTag() {
		return 0, 0
	}
	tag := src[p.TagStart:p.TagEnd]
	if k := handleLen(tag); k > 0 {
		if prefix := h.prefix(directives(t, src, n), tag[:k]); prefix != nil {
			written = len(prefix) + len(tag) - k
		}
	}
	return written, len(tag)
}

// SecondaryPrefix returns the prefix a %TAG directive of the document with the
// given root declares for "!!", or nil when it declares none.
func SecondaryPrefix(t *cst.Tree, src []byte, root int32) []byte {
	var h Tags
	return h.prefix(directives(t, src, root), shorthand)
}

// directives returns the text where node n's document can have %TAG directives:
// between the end of the previous document and the start marker. A document with
// no start marker has none, so the common case costs a binary search.
func directives(t *cst.Tree, src []byte, n int32) []byte {
	d := sort.Search(len(t.Docs), func(i int) bool { return t.Docs[i].Root > n }) - 1
	if d < 0 || !t.Docs[d].ExplicitStart {
		return nil
	}
	lo := 0
	if d > 0 {
		prev := &t.Docs[d-1]
		if prev.ExplicitEnd {
			lo = int(prev.EndMarker[1])
		} else if prev.Root > 0 {
			lo = int(t.Nodes[prev.Root].End)
		}
	}
	hi := int(t.Docs[d].StartMarker[0])
	if lo < 0 || hi > len(src) || lo >= hi {
		return nil
	}
	return src[lo:hi]
}
