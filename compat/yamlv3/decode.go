package yaml

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

	oneyaml "oneyaml.dev/go"
	"oneyaml.dev/go/internal/bind"
	"oneyaml.dev/go/internal/compatopt"
	"oneyaml.dev/go/internal/parse"
	"oneyaml.dev/go/internal/scan"
)

// Decode decodes the node and stores its data into the value pointed to by v.
//
// See the documentation for Unmarshal for details about the conversion of YAML
// into a Go value.
func (n *Node) Decode(v interface{}) error {
	t, err := target(v)
	if err != nil {
		return err
	}
	l := oneyaml.DefaultLimits()
	cfg := bind.Config{
		Dialect: bind.DialectV3, MergeKeys: true, MaxDepth: l.MaxDepth,
		MaxAliasNodes: l.MaxAliasNodes, MaxAliasBytes: l.MaxAliasBytes, AliasRatio: 10,
		MaxNumberDigits: l.MaxNumberDigits,
	}
	if m := compatopt.TestMaxAliasNodes; m > 0 {
		cfg.MaxAliasNodes, cfg.ExactNodes = m, true
	}
	if m := compatopt.TestMaxAliasBytes; m > 0 {
		cfg.MaxAliasBytes, cfg.ExactBytes = m, true
	}
	if n != nil && n.hook != nil {
		// The node was handed to a type that reads its own node, which now decodes
		// it (or a part of it): what that costs counts against the call it is in.
		// After that call has returned a kept node starts a budget of its own.
		if sp := n.hook.scope.Spend(); sp != nil {
			cfg.Spend, cfg.InputBytes = sp, n.hook.cfg.InputBytes
		}
	}
	return n.decode(t, cfg)
}

// hookCall is a running call to a type that reads its own node. Its nodes point
// back to it, so a Node.Decode made from inside the method is charged to the
// alias budget of the call it is in.
type hookCall struct {
	cfg   bind.Config
	scope *bind.Scope
}

// decode reads n into out, which is a pointer, with the binder configured by cfg.
func (n *Node) decode(out interface{}, cfg bind.Config) error {
	t, err := target(out)
	if err != nil {
		return err
	}
	if n == nil {
		return errors.New("yaml: cannot decode a nil node")
	}
	in, err := newNodeInput(n, cfg.MaxDepth, cfg.MaxAliasNodes)
	if err != nil {
		return err
	}
	cfg.Dialect, cfg.MergeKeys = bind.DialectV3, true
	if cfg.Spend == nil {
		// A decode started from a hook keeps the size of the document it came from,
		// which the alias budget is measured against.
		cfg.InputBytes = textSize(n)
	}
	b := bind.New(cfg)
	b.Reset(in, cfg)
	ok, err := b.NextDocument()
	if err == nil && ok {
		err = b.Decode(reflect.ValueOf(t).Elem())
	}
	if err != nil {
		return in.convert(err)
	}
	if c := b.Collected(); len(c) > 0 {
		te := &TypeError{}
		for _, e := range c {
			te.Errors = append(te.Errors, in.message(e))
		}
		return te
	}
	return nil
}

// message renders a collected type error with the line of the node it came from.
func (in *nodeInput) message(e *bind.Error) string {
	if e.Category == "verbatim" {
		return e.Msg
	}
	return "line " + strconv.Itoa(in.line(e.Offset)) + ": " + e.Msg
}

func (in *nodeInput) convert(err error) error {
	var be *bind.Error
	if !errors.As(err, &be) {
		return err
	}
	switch be.Kind {
	case bind.KindLimit:
		return &oneyaml.LimitError{Limit: oneyaml.Limit(be.Limit), What: be.What, Max: be.Max, Path: be.FullPath()}
	case bind.KindSyntax:
		if be.Category == "duplicate-key" {
			return &TypeError{Errors: []string{in.message(be)}}
		}
		return errors.New("yaml: " + be.Msg)
	}
	if be.Err != nil {
		return be.Err
	}
	return errors.New("yaml: " + be.Msg)
}

// nodeInput feeds the events of a Node tree to the binder, so a Node is decoded
// by the same code as text is. Every event takes one byte of a synthetic source
// (so that offsets are unique and identify the node an event came from); the
// text of an anchor, alias or tag follows its event's byte. Values are not
// copied there, and events are made as they are asked for: a type that reads its
// own node is given the Node itself, and what is below it is never walked.
type nodeInput struct {
	src    []byte
	byOff  map[int]*Node // the node of the event at an offset
	events []parse.Event // made and not yet read, from pos on
	pos    int

	root, doc *Node // the node to read, and the document node around it, if any
	begun     bool  // the root's first event has been made
	done      bool
	stack     []genFrame

	ids     map[*Node]int
	byID    []*Node
	defined map[*Node]bool
	open    map[*Node]bool
	// deps collects, while the events of an anchored node are made, the alias
	// targets that have to be defined before them.
	deps []*Node
	// owner is the node whose definition is being made: it always carries an
	// anchor.
	owner *Node

	// maxDepth bounds the nesting of the tree, maxExtra the nodes written again
	// because a node appears under more than one parent.
	maxDepth, maxExtra int
	extra              int
	seen               map[*Node]bool
}

// hardNodeDepth is the deepest tree that is decoded when no depth limit is set.
const hardNodeDepth = 100_000

func newNodeInput(root *Node, maxDepth, maxExtra int) (*nodeInput, error) {
	if maxDepth <= 0 || maxDepth > hardNodeDepth {
		maxDepth = hardNodeDepth
	}
	in := &nodeInput{byOff: map[int]*Node{}, ids: map[*Node]int{}, defined: map[*Node]bool{}, open: map[*Node]bool{},
		seen: map[*Node]bool{}, maxDepth: maxDepth, maxExtra: maxExtra, root: root}
	in.put(parse.Event{Kind: parse.StreamStart}, nil)
	in.put(parse.Event{Kind: parse.DocumentStart}, nil)
	if root.Kind == DocumentNode {
		if len(root.Content) != 1 {
			// A document with no single root has nothing to decode.
			in.events = in.events[:1]
			in.put(parse.Event{Kind: parse.StreamEnd}, nil)
			in.done = true
			return in, nil
		}
		in.doc, in.root = root, root.Content[0]
		if in.root == nil {
			return nil, errors.New("yaml: cannot decode a nil node")
		}
	}
	return in, nil
}

// textSize is the text the tree below n holds, the measure the alias budget of a
// decode of a program's own Node grows with. Aliases are not followed.
func textSize(n *Node) int {
	if n == nil {
		return 0
	}
	size, seen := 0, map[*Node]bool{n: true}
	for stack := []*Node{n}; len(stack) > 0; {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		size += 1 + len(x.Value) + len(x.Anchor) + len(x.Tag)
		for _, c := range x.Content {
			if c != nil && !seen[c] {
				seen[c] = true
				stack = append(stack, c)
			}
		}
	}
	return size
}

func (in *nodeInput) id(n *Node) int {
	if id, ok := in.ids[n]; ok {
		return id
	}
	in.byID = append(in.byID, n)
	id := len(in.byID)
	in.ids[n] = id
	return id
}

// put adds an event and returns it. The event takes one byte of the synthetic
// source, or the text given.
func (in *nodeInput) put(ev parse.Event, n *Node, text ...string) *parse.Event {
	ev.Start = len(in.src)
	if len(text) == 1 && text[0] != "" {
		in.src = append(in.src, text[0]...)
	} else {
		in.src = append(in.src, '\n')
	}
	if n != nil {
		in.byOff[ev.Start] = n
	}
	ev.End = len(in.src)
	in.events = append(in.events, ev)
	return &in.events[len(in.events)-1]
}

// text appends s to the synthetic source and returns its span.
func (in *nodeInput) text(s string) (int, int) {
	start := len(in.src)
	in.src = append(in.src, s...)
	return start, len(in.src)
}

func (in *nodeInput) line(off int) int {
	if in.byOff[off] != nil {
		return in.byOff[off].Line
	}
	return 0
}

type genFrame struct {
	n *Node
	i int
}

func errCycle() error { return errors.New("yaml: cannot decode a node that contains itself") }

// emit makes the first event of c, and opens it if it is a collection.
func (in *nodeInput) emit(c *Node) error {
	if c == nil {
		return errors.New("yaml: cannot decode a nil node")
	}
	switch c.Kind {
	case ScalarNode, AliasNode:
		if _, err := in.leaf(c); err != nil {
			return err
		}
		if c.Kind == ScalarNode && c.Anchor != "" {
			in.defined[c] = true
		}
	case SequenceNode, MappingNode:
		if in.open[c] {
			return errCycle()
		}
		if len(in.stack) >= in.maxDepth {
			return &oneyaml.LimitError{Limit: oneyaml.LimitMaxDepth, What: "depth", Max: in.maxDepth}
		}
		if in.seen[c] {
			// The same node under a second parent is written out again.
			in.extra += 1 + len(c.Content)
			if in.maxExtra > 0 && in.extra > in.maxExtra {
				return &oneyaml.LimitError{Limit: oneyaml.LimitMaxAliasNodes, What: "alias expansion nodes", Max: in.maxExtra}
			}
		}
		in.seen[c] = true
		k := parse.SequenceStart
		if c.Kind == MappingNode {
			k = parse.MappingStart
		}
		ev := in.put(parse.Event{Kind: k, Flow: c.Style&FlowStyle != 0, VersionMajor: 1}, c)
		if c.Anchor != "" || c == in.owner {
			ev.AnchorStart, ev.AnchorEnd = in.text(strconv.Itoa(in.id(c)))
		}
		in.open[c] = true
		in.stack = append(in.stack, genFrame{n: c})
	default:
		return fmt.Errorf("yaml: cannot decode node with unknown kind %d", c.Kind)
	}
	return nil
}

// step makes the next event below the innermost open collection, or its end.
func (in *nodeInput) step() error {
	f := &in.stack[len(in.stack)-1]
	if f.i < len(f.n.Content) {
		c := f.n.Content[f.i]
		f.i++
		return in.emit(c)
	}
	k := parse.SequenceEnd
	if f.n.Kind == MappingNode {
		k = parse.MappingEnd
	}
	in.put(parse.Event{Kind: k}, f.n)
	delete(in.open, f.n)
	if f.n.Anchor != "" {
		in.defined[f.n] = true
	}
	in.stack = in.stack[:len(in.stack)-1]
	return nil
}

// SkipNode leaves out what is below the collection just started.
func (in *nodeInput) SkipNode() {
	if len(in.stack) > 0 {
		f := &in.stack[len(in.stack)-1]
		f.i = len(f.n.Content)
	}
}

// Anchored makes the events of the anchored node of this name, after those of the
// anchored nodes it needs that have does not report.
func (in *nodeInput) Anchored(name []byte, have func([]byte) bool) ([][]parse.Event, error) {
	id, err := strconv.Atoi(string(name))
	if err != nil || id < 1 || id > len(in.byID) {
		return nil, nil // the binder reports the alias
	}
	saved, stack, open, defined, owner, pos := in.events, in.stack, in.open, in.defined, in.owner, in.pos
	defer func() {
		in.events, in.stack, in.open, in.defined, in.owner, in.pos = saved, stack, open, defined, owner, pos
	}()
	type task struct {
		n      *Node
		events []parse.Event
	}
	var out [][]parse.Event
	// Depth first without recursion: a node is made, then what it needs, and it
	// is put out when those have been.
	making := map[*Node]bool{}
	made := map[*Node]bool{}
	work := []task{{n: in.byID[id-1]}}
	for len(work) > 0 {
		t := &work[len(work)-1]
		switch {
		case t.events != nil:
			out = append(out, t.events)
			made[t.n] = true
			delete(making, t.n)
			work = work[:len(work)-1]
			continue
		case made[t.n]:
			work = work[:len(work)-1]
			continue
		case open[t.n] || making[t.n]:
			return nil, errCycle()
		}
		making[t.n] = true
		in.events, in.pos, in.stack, in.deps = nil, 0, nil, nil
		in.open, in.defined, in.owner = map[*Node]bool{}, map[*Node]bool{}, t.n
		if err := in.emit(t.n); err != nil {
			return nil, err
		}
		for len(in.stack) > 0 {
			if err := in.step(); err != nil {
				return nil, err
			}
		}
		t.events = in.events
		for _, d := range in.deps {
			if !made[d] && !have(strconv.AppendInt(nil, int64(in.id(d)), 10)) {
				work = append(work, task{n: d})
			}
		}
	}
	return out, nil
}

// leaf adds the event of a scalar or an alias.
func (in *nodeInput) leaf(c *Node) (*parse.Event, error) {
	if c.Kind == AliasNode {
		t := c.Alias
		if t == nil {
			return nil, fmt.Errorf("yaml: unknown anchor '%s' referenced", c.Value)
		}
		// The event's span is "*name", which the binder reads the name from.
		start, end := in.text("*" + strconv.Itoa(in.id(t)))
		in.byOff[start] = c
		if !in.defined[t] && !in.open[t] {
			in.deps = append(in.deps, t)
		}
		in.events = append(in.events, parse.Event{Kind: parse.Alias, Start: start, End: end})
		return &in.events[len(in.events)-1], nil
	}
	var ev *parse.Event
	if len(c.Value) <= 2 && c.Style&(DoubleQuotedStyle|SingleQuotedStyle|LiteralStyle|FoldedStyle) == 0 && !strings.ContainsAny(c.Value, "\r\n") {
		// The binder reads a merge key from the source.
		ev = in.put(parse.Event{Kind: parse.Scalar, VersionMajor: 1}, c, c.Value)
	} else {
		ev = in.put(parse.Event{Kind: parse.Scalar, VersionMajor: 1}, c)
	}
	switch {
	case c.Style&DoubleQuotedStyle != 0:
		ev.Style = scan.DoubleQuoted
	case c.Style&SingleQuotedStyle != 0:
		ev.Style = scan.SingleQuoted
	case c.Style&LiteralStyle != 0:
		ev.Style = scan.Literal
	case c.Style&FoldedStyle != 0:
		ev.Style = scan.Folded
	default:
		ev.Style = scan.Plain
	}
	if c.Tag != "" && c.Tag != "!" && c.Tag != mergeTag {
		ev.TagStart, ev.TagEnd = in.text(longTag(c.Tag))
	}
	if c.Anchor != "" || c == in.owner {
		ev.AnchorStart, ev.AnchorEnd = in.text(strconv.Itoa(in.id(c)))
	}
	return ev, nil
}

// Next implements bind.Input.
func (in *nodeInput) Next() (parse.Event, error) {
	if in.pos >= len(in.events) && !in.done {
		in.events, in.pos = in.events[:0], 0
		var err error
		switch {
		case !in.begun:
			in.begun = true
			err = in.emit(in.root)
		case len(in.stack) > 0:
			err = in.step()
		default:
			in.done = true
			in.put(parse.Event{Kind: parse.DocumentEnd}, nil)
			in.put(parse.Event{Kind: parse.StreamEnd}, nil)
		}
		if err != nil {
			return parse.Event{}, err
		}
	}
	if in.pos >= len(in.events) {
		return parse.Event{}, io.EOF
	}
	ev := in.events[in.pos]
	in.pos++
	return ev, nil
}

// Source implements bind.Input.
func (in *nodeInput) Source() []byte { return in.src }

// NodeRef implements bind.NodeSource: a type that reads its own node is given
// the Node that is being read, as yaml.v3 does.
func (in *nodeInput) NodeRef(ev *parse.Event) (bind.NodeRef, bool) {
	n := in.byOff[ev.Start]
	if n == nil {
		return bind.NodeRef{}, false
	}
	if n.Kind == AliasNode {
		n = n.Alias
	}
	ref := bind.NodeRef{Given: n}
	if n == in.root && in.doc != nil {
		ref.GivenDoc = in.doc
	}
	return ref, true
}

// Cost implements bind.Input: the text of a Node is in its fields.
func (in *nodeInput) Cost(ev *parse.Event) int {
	if ev.Kind == parse.Alias {
		return parse.NodeCost(ev.End-ev.Start-1, 0, 0, 0)
	}
	n := in.byOff[ev.Start]
	if n == nil {
		return 0
	}
	value := 0
	if ev.Kind == parse.Scalar {
		value = len(n.Value)
	}
	tag := max(len(n.Tag), ev.TagEnd-ev.TagStart)
	return parse.NodeCost(value, len(n.Anchor), tag, tag)
}

// AppendScalar implements bind.Input.
func (in *nodeInput) AppendScalar(dst []byte, ev *parse.Event) ([]byte, error) {
	if in.byOff[ev.Start] != nil {
		return append(dst, in.byOff[ev.Start].Value...), nil
	}
	return dst, nil
}

// TagLen implements bind.Input: a Node holds its tag written out already.
func (in *nodeInput) TagLen(int, int, int) int { return 0 }

// AppendTag implements bind.Input.
func (in *nodeInput) AppendTag(dst []byte, ev *parse.Event) ([]byte, error) {
	return append(dst, in.src[ev.TagStart:ev.TagEnd]...), nil
}
