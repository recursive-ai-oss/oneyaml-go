package parse

import "math"

// ShortTag is the longest tag that NodeCost leaves out: the node bound holds what
// such tags add up to. It is longer than every schema tag, which some inputs put
// on each node they hand over.
const ShortTag = 32

// NodeCost is the most text any call can hand out for one node, the figure the
// alias byte bound counts wherever a node is brought in again: its value as
// written (for an alias, the name), its anchor name, and its tag at the longer of
// its written-out length (0 when it uses no declared %TAG handle) and its length
// as written, handle included. A collection's own cost leaves out the nodes below
// it, which are counted one by one.
func NodeCost(value, anchor, tagWritten, tagAsWritten int) int {
	tag := max(tagWritten, tagAsWritten)
	if tag <= ShortTag {
		tag = 0
	}
	n := value + anchor // both are spans of the input, so they cannot wrap
	return n + min(tag, math.MaxInt-n)
}

// Cost is NodeCost of the node that ev starts, stated by the source of its text.
// The value of a scalar counts as it is written.
func (p *Parser) Cost(ev *Event) int {
	value := 0
	switch ev.Kind {
	case Alias:
		// Only the name: a recorded alias holds other things in its anchor offsets.
		return NodeCost(ev.End-ev.Start-1, 0, 0, 0)
	case Scalar:
		value = ev.End - ev.Start
	}
	return NodeCost(value, ev.AnchorEnd-ev.AnchorStart, p.TagLen(ev.TagStart, ev.TagEnd, 0), ev.TagEnd-ev.TagStart)
}
