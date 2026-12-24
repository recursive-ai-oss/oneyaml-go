package oneyaml

import (
	"oneyaml.dev/go/internal/bind"
	"oneyaml.dev/go/internal/compatopt"
	"oneyaml.dev/go/internal/cst"
	"oneyaml.dev/go/internal/parse"
	"oneyaml.dev/go/internal/scan"
)

// The compat packages select their dialect through internal hooks, so the public
// API gains no options of its own.
func init() {
	compatopt.V3 = func() any {
		return Option(func(c *config) {
			c.dialect = bind.DialectV3
			if n := compatopt.TestMaxAliasNodes; n > 0 {
				c.limits.MaxAliasNodes, c.exactNodes = n, true
			}
			if n := compatopt.TestMaxAliasBytes; n > 0 {
				c.limits.MaxAliasBytes, c.exactBytes = n, true
			}
		})
	}
	compatopt.V3Compact = func() any { return Option(func(c *config) { c.compactSeq = true }) }
	compatopt.NodeCost = nodeCost
	compatopt.ParsedTagText = func(d *Document) int { return d.s.tagText }
}

// nodeCost is parse.NodeCost of a node of a Document, its value taken as written.
func nodeCost(n Node) int {
	nd := n.nd()
	if nd == nil {
		return 0
	}
	value, anchor, written, asWritten := 0, 0, 0, 0
	switch nd.Kind {
	case cst.Scalar:
		value = int(nd.End - nd.Start)
	case cst.Alias:
		value = int(nd.End-nd.Start) - 1
	}
	if p := n.s.tree.PropOf(n.i); p != nil {
		if p.HasAnchor() {
			anchor = int(p.AnchorEnd - p.AnchorStart)
		}
		if p.HasTag() {
			asWritten = int(p.TagEnd - p.TagStart)
			if tp, from, err := n.s.tagParser(int(n.doc)); err == nil {
				written = tp.TagLen(int(p.TagStart)-from, int(p.TagEnd)-from, 0)
			}
		}
	}
	return parse.NodeCost(value, anchor, written, asWritten)
}

// collectedErr returns the type errors a binder collected for the document it
// just read, or nil. lineBase is the number of lines before src in the stream.
func collectedErr(b *bind.Binder, src []byte, lineBase int) error {
	c := b.Collected()
	if len(c) == 0 {
		return nil
	}
	out := &compatopt.Collected{Items: make([]compatopt.Item, len(c))}
	for i, e := range c {
		pos := scan.NewError(src, e.Offset, scan.Syntax, "")
		out.Items[i] = compatopt.Item{Line: pos.Line + lineBase, Column: pos.Column, Msg: e.Msg, Verbatim: e.Category == "verbatim"}
	}
	return out
}
