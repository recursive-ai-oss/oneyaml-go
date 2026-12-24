package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"

	"oneyaml.dev/go/internal/bind"
	"oneyaml.dev/go/internal/cst"
	"oneyaml.dev/go/internal/emit"
	"oneyaml.dev/go/internal/parse"
	"oneyaml.dev/go/internal/scan"
)

var (
	nodeType            = reflect.TypeFor[Node]()
	unmarshalerType     = reflect.TypeFor[Unmarshaler]()
	obsoleteUnmarshType = reflect.TypeFor[obsoleteUnmarshaler]()
)

func init() {
	emit.SetV3Node(
		func(t reflect.Type) bool { return t == nodeType || t == reflect.PointerTo(nodeType) },
		func(v reflect.Value, step int, compact bool) ([]byte, error) {
			n, ok := nodeOf(v.Interface())
			if !ok {
				return []byte("null\n"), nil
			}
			return renderNode(n, step, compact)
		})
	bind.SetV3Hook(
		func(pt reflect.Type) bool {
			return pt.Implements(unmarshalerType) || pt.Implements(obsoleteUnmarshType) || pt == reflect.PointerTo(nodeType) || foreignHook(pt)
		},
		func(t reflect.Type) bool { return t == nodeType },
		callHook,
	)
}

// callGiven is callHook for a node the program already has, the one a Node.Decode
// is reading: it is handed on as it is, so that nothing is built again at every
// level of a type that reads its own children, and what the method changes is
// seen by what reads the node next, as in yaml.v3.
func callGiven(inst any, n, doc *Node, ref bind.NodeRef) error {
	switch x := inst.(type) {
	case *Node:
		if doc != nil {
			n = doc
		}
		*x = *n
		return nil
	case Unmarshaler:
		// A decode the method makes from the node is charged to the call the node
		// belongs to. A node of this call says so already, and is not written to.
		if n.hook != nil && n.hook.scope.Spend() == ref.Scope.Spend() {
			return softened(x.UnmarshalYAML(n))
		}
		// A tree the program holds enters its first method: the method is given a
		// copy of the subtree whose nodes all belong to this call, so that reading
		// a tree the program shares between goroutines writes nothing to it, and
		// every decode the method makes from any of them is charged here. What the
		// method changes on the node it is given is written back.
		c, copies := markedCopy(n, &hookCall{cfg: ref.Cfg, scope: ref.Scope})
		before := *c
		before.Content = slices.Clone(c.Content)
		err := x.UnmarshalYAML(c)
		if !sameFields(c, &before) {
			writeBack(n, c, &before, copies)
		}
		return softened(err)
	case obsoleteUnmarshaler:
		return softened(x.UnmarshalYAML(obsoleteDecode(n, ref)))
	}
	return fmt.Errorf("yaml: internal: %T cannot take a node", inst)
}

// markedCopy copies the tree below n, each node marked as part of the call hook,
// and returns the copy of each node. A node an alias names is copied only
// when it is part of the tree: following an alias out of it is the program's own
// doing.
func markedCopy(n *Node, hook *hookCall) (*Node, map[*Node]*Node) {
	copies := map[*Node]*Node{}
	var work []*Node // copies whose Content still holds originals
	dup := func(x *Node) *Node {
		if x == nil {
			return nil
		}
		c, ok := copies[x]
		if !ok {
			c = new(Node)
			*c = *x
			c.hook = hook
			copies[x] = c
			if x.Content != nil {
				c.Content = slices.Clone(x.Content)
				work = append(work, c)
			}
		}
		return c
	}
	root := dup(n)
	for len(work) > 0 {
		c := work[len(work)-1]
		work = work[:len(work)-1]
		for i, x := range c.Content {
			c.Content[i] = dup(x)
		}
	}
	for _, c := range copies {
		if t, ok := copies[c.Alias]; ok {
			c.Alias = t
		}
	}
	return root, copies
}

// writeBack gives n what a method changed on its copy c, which held before when
// the method was called. Copies still in place go back to their originals.
func writeBack(n, c, before *Node, copies map[*Node]*Node) {
	back := make(map[*Node]*Node, len(copies))
	for o, x := range copies {
		back[x] = o
	}
	original := func(x *Node) *Node {
		if o, ok := back[x]; ok {
			return o
		}
		return x
	}
	v := *c
	v.hook, v.Alias = n.hook, original(c.Alias)
	if slices.Equal(c.Content, before.Content) {
		v.Content = n.Content
	} else {
		v.Content = slices.Clone(c.Content)
		for i, x := range v.Content {
			v.Content[i] = original(x)
		}
	}
	*n = v
}

// sameFields reports whether two Nodes hold the same, their hook calls aside.
func sameFields(a, b *Node) bool {
	return a.Kind == b.Kind && a.Style == b.Style && a.Tag == b.Tag && a.Value == b.Value && a.Anchor == b.Anchor &&
		a.Alias == b.Alias && slices.Equal(a.Content, b.Content) &&
		a.HeadComment == b.HeadComment && a.LineComment == b.LineComment && a.FootComment == b.FootComment &&
		a.Line == b.Line && a.Column == b.Column
}

// obsoleteDecode is the function a type of the older style decodes n with.
func obsoleteDecode(n *Node, ref bind.NodeRef) func(interface{}) error {
	return func(v interface{}) error {
		cfg := ref.Cfg
		if ref.Scope.Spend() == nil {
			// The method kept this function past its call: a later decode starts its
			// own budget.
			cfg.Spend = nil
		}
		return n.decode(v, cfg)
	}
}

// callHook hands the node of a value to the type that reads its own node: a
// *Node takes it whole, an Unmarshaler is passed it, and the older function
// style gets a function that decodes it into whatever it is given.
func callHook(inst any, ref bind.NodeRef) error {
	if n, ok := ref.Given.(*Node); ok {
		doc, _ := ref.GivenDoc.(*Node)
		return callGiven(inst, n, doc, ref)
	}
	switch x := inst.(type) {
	case *Node:
		n, err := buildNode(ref, ref.Root, nil)
		if err != nil {
			return err
		}
		*x = *n
		return nil
	case Unmarshaler:
		// Every node handed to the method remembers the call it belongs to, so a
		// Node.Decode inside the method is charged to that call's alias budget.
		n, err := buildNode(ref, false, &hookCall{cfg: ref.Cfg, scope: ref.Scope})
		if err != nil {
			return err
		}
		return softened(x.UnmarshalYAML(n))
	case obsoleteUnmarshaler:
		n, err := buildNode(ref, false, nil)
		if err != nil {
			return err
		}
		return softened(x.UnmarshalYAML(obsoleteDecode(n, ref)))
	}
	return foreignHookError(inst)
}

// foreignHook reports whether pt has an UnmarshalYAML method that the adapter
// cannot call: typically one that takes the Node of another YAML package, such
// as gopkg.in/yaml.v3, which is a different type from this package's Node. The
// answer is cached with the type's decoding plan, so the lookup runs once.
func foreignHook(pt reflect.Type) bool {
	_, ok := pt.MethodByName("UnmarshalYAML")
	return ok
}

// foreignHookError names the type and the method that cannot be called. yaml.v3
// itself skips a method it does not recognise and fills the value by its
// fields; the adapter refuses instead, because the skipped method usually
// validates or converts the value and a silent skip would drop that.
func foreignHookError(inst any) error {
	t := reflect.TypeOf(inst)
	m, ok := t.MethodByName("UnmarshalYAML")
	if !ok {
		return errors.New("yaml: unexpected unmarshaler")
	}
	name := t.Elem().String()
	var ins []string
	for i := 1; i < m.Type.NumIn(); i++ {
		ins = append(ins, m.Type.In(i).String())
	}
	sig := "UnmarshalYAML(" + strings.Join(ins, ", ") + ")"
	why := "the signature is neither UnmarshalYAML(*yaml.Node) error nor UnmarshalYAML(func(interface{}) error) error with this package's Node"
	if m.Type.NumIn() == 2 {
		if p := m.Type.In(1); p.Kind() == reflect.Pointer && p.Elem().Name() == "Node" && p.Elem().PkgPath() != nodeType.PkgPath() {
			why = "the parameter is " + p.Elem().PkgPath() + ".Node, a different type from this package's Node"
		}
	}
	return fmt.Errorf("yaml: cannot decode into %s: its method %s is not one this package can call (%s); the adapter can't call a hook written for another YAML package, and does not fill the value field by field behind its back (yaml.v3 would skip the method silently). Give the type a hook with this package's signature, or read it through a wrapper type of your own", name, sig, why)
}

// softened marks a *TypeError from a user's hook so the decoder collects its
// messages instead of stopping.
func softened(err error) error {
	if te, ok := err.(*TypeError); ok {
		return softTypeError{te}
	}
	return err
}

// lineCursor maps byte offsets to line and column by walking the text. Offsets
// are mostly asked for in increasing order, so it keeps its place instead of an
// index of every line start, which is what costs memory on a large document;
// asking for an earlier offset starts the walk again from the top.
type lineCursor struct {
	src            []byte
	off, line, col int
	// marks remember the line and column at every markStride-th offset the cursor
	// has passed, once a question about an earlier offset has shown they are
	// needed: the next such question then walks from the nearest mark, not from
	// the top, so a hook called many times for one document stays linear.
	marks *markSet
}

type markSet struct{ m []cursorMark }

type cursorMark struct {
	ok             bool
	off, line, col int
}

const markStride = 4096

// stepCount, when set (by tests), receives the number of bytes the cursors walk
// and the bytes searched for comments, which makes cost visible without timing.
var stepCount *atomic.Int64

func newLineCursor(src []byte) *lineCursor {
	c := &lineCursor{src: src}
	c.reset()
	return c
}

func (c *lineCursor) reset() {
	c.off, c.line, c.col = 0, 1, 1
	if len(c.src) >= 3 && c.src[0] == 0xEF && c.src[1] == 0xBB && c.src[2] == 0xBF {
		// A byte order mark is not a column.
		c.off = 3
	}
}

// pos returns the 1-based line and column (in characters) of offset off.
func (c *lineCursor) pos(off int) (line, col int) {
	if off > len(c.src) {
		off = len(c.src)
	}
	if off < c.off {
		c.rewind(off)
	}
	if stepCount != nil {
		stepCount.Add(int64(off - c.off))
	}
	if c.marks == nil && off > c.off {
		if seg := c.src[c.off:off]; bytes.IndexByte(seg, '\r') < 0 {
			// No carriage return in the stretch: count line breaks and the
			// characters after the last one with byte-search primitives, which
			// beat a per-byte switch on the long runs between two nodes.
			if n := bytes.Count(seg, []byte{'\n'}); n > 0 {
				c.line += n
				c.col = 1
				seg = seg[bytes.LastIndexByte(seg, '\n')+1:]
			}
			for _, b := range seg {
				if b&0xC0 != 0x80 {
					c.col++
				}
			}
			c.off = off
			return c.line, c.col
		}
	}
	for c.off < off {
		if c.marks != nil && c.off%markStride == 0 {
			c.mark()
		}
		b := c.src[c.off]
		c.off++
		switch {
		case b == '\n':
			c.line++
			c.col = 1
		case b == '\r':
			if c.off < len(c.src) && c.src[c.off] == '\n' && c.off < off {
				c.off++
			}
			c.line++
			c.col = 1
		case b&0xC0 != 0x80:
			c.col++
		}
	}
	return c.line, c.col
}

// rewind moves the cursor to a place at or before off.
func (c *lineCursor) rewind(off int) {
	if c.marks == nil {
		// A single build asks for earlier places rarely and in a short text: start
		// again from the top.
		c.reset()
		return
	}
	for k := min(off/markStride, len(c.marks.m)-1); k >= 0; k-- {
		if m := c.marks.m[k]; m.ok && m.off <= off {
			c.off, c.line, c.col = m.off, m.line, m.col
			return
		}
	}
	c.reset()
}

// mark records the state at the current offset, a multiple of markStride.
func (c *lineCursor) mark() {
	k := c.off / markStride
	for len(c.marks.m) <= k {
		c.marks.m = append(c.marks.m, cursorMark{})
	}
	c.marks.m[k] = cursorMark{true, c.off, c.line, c.col}
}

// buildShared is what the builders of one document share: the cursors that map
// offsets to positions and the facts about the text that every call would
// otherwise find out again, which is what made a type that reads its own node
// cost time in proportion to the size of the whole document for each call.
type buildShared struct {
	li        lineCursor
	ahead     *lineCursor
	hashKnown bool
	hasHash   bool
	// spans are the multi-line scalars seen so far, in text order unless a call
	// went back to an earlier part of the document (unsorted).
	unsorted bool
	spans    [][2]int32
	// kept holds the comments of the subtrees that aliases have brought in, so
	// that each is read once however often it is built, and texts gives equal
	// comments one string. Only strings are shared: a hook may write to its Nodes.
	kept  map[keptAt][]nodeComments
	texts map[string]string
	read  *commentMemo
	lines lineSpans // see builder.lineOf
	text  []byte    // reused by gapComments
}

// keptAt names a source node.
type keptAt struct {
	start, end int
	kind       cst.Kind
}

type nodeComments struct{ head, line, foot string }

// preorder calls f for n and every node of its Content, in order.
func preorder(n *Node, f func(*Node)) {
	for stack := []*Node{n}; len(stack) > 0; {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		f(x)
		for i := len(x.Content) - 1; i >= 0; i-- {
			stack = append(stack, x.Content[i])
		}
	}
}

func (sh *buildShared) keep(at keptAt, root *Node) {
	if sh.kept == nil {
		sh.kept, sh.texts = map[keptAt][]nodeComments{}, map[string]string{}
	}
	shared := func(s string) string {
		if s == "" {
			return ""
		}
		if t, ok := sh.texts[s]; ok {
			return t
		}
		sh.texts[s] = s
		return s
	}
	var all []nodeComments
	preorder(root, func(n *Node) {
		n.HeadComment, n.LineComment, n.FootComment = shared(n.HeadComment), shared(n.LineComment), shared(n.FootComment)
		all = append(all, nodeComments{n.HeadComment, n.LineComment, n.FootComment})
	})
	sh.kept[at] = all
}

func sharedFor(ref bind.NodeRef) *buildShared {
	if ref.Cache != nil {
		if sh, ok := (*ref.Cache).(*buildShared); ok && len(sh.li.src) == len(ref.Src) && (len(ref.Src) == 0 || &sh.li.src[0] == &ref.Src[0]) {
			return sh
		}
	}
	sh := &buildShared{li: lineCursor{src: ref.Src}}
	sh.li.reset()
	if !ref.Root {
		// A type that reads its own node is called again and again for one text, so
		// its cursors keep marks to come back to.
		sh.li.marks = &markSet{}
	}
	if ref.Cache != nil {
		*ref.Cache = sh
	}
	return sh
}

type builder struct {
	// foots holds the comments found before closing brackets while one tree is built.
	foots []string
	ref   bind.NodeRef
	sh    *buildShared
	li    *lineCursor
	slab  []Node
	// hook, when set, is recorded on every node built.
	hook *hookCall
	// kids is one allocation for the Content of every collection: each node but
	// the root is the child of exactly one collection.
	kids    []*Node
	scratch []byte
	anchors map[string]*Node
	cs      commentState
}

// buildNode converts the subtree a hook was given into Nodes. With doc set the
// result is a document node holding the root.
func buildNode(ref bind.NodeRef, doc bool, hook *hookCall) (*Node, error) {
	sh := sharedFor(ref)
	b := &builder{ref: ref, sh: sh, li: &sh.li, hook: hook}
	var at keptAt
	var kept []nodeComments
	if ref.Replayed {
		nd := &ref.Tree.Nodes[ref.Node]
		at = keptAt{int(ref.Tree.FullStart(ref.Node)), int(nd.End), nd.Kind}
		kept = sh.kept[at]
	}
	if kept == nil {
		b.initComments()
	}
	if err := b.predefine(); err != nil {
		return nil, err
	}
	b.slab = make([]Node, 0, len(ref.Tree.Nodes)-1)
	b.kids = make([]*Node, 0, len(ref.Tree.Nodes)-1)
	root, err := b.build(ref.Tree, ref.Node, ref.Tags)
	if err != nil {
		return nil, err
	}
	switch {
	case kept != nil:
		i := 0
		preorder(root, func(n *Node) {
			n.HeadComment, n.LineComment, n.FootComment = kept[i].head, kept[i].line, kept[i].foot
			i++
		})
	case ref.Replayed && b.cs.on:
		sh.keep(at, root)
	}
	if !doc {
		return root, nil
	}
	d := &Node{Kind: DocumentNode, Content: []*Node{root}}
	d.Line, d.Column = b.li.pos(directivesStart(ref.Src, ref.DocStart))
	b.documentComments(d)
	return d, nil
}

// predefine builds the anchored nodes outside the subtree that its aliases point
// to, so the aliases can refer to them.
func (b *builder) predefine() error {
	for _, evs := range b.ref.Predefs {
		var tree cst.Tree
		var cb cst.Builder
		cb.Reset(&tree, b.ref.Src)
		cb.Event(&parse.Event{Kind: parse.DocumentStart})
		for i := range evs {
			e := evs[i]
			cb.Event(&e)
		}
		cb.Event(&parse.Event{Kind: parse.DocumentEnd})
		if len(tree.Docs) == 0 || tree.Docs[0].Root == 0 {
			continue
		}
		if _, err := b.build(&tree, tree.Docs[0].Root, nil); err != nil {
			return err
		}
	}
	return nil
}

// aheadCursor returns the cursor that places empty nodes; most texts have none.
func (b *builder) aheadCursor() *lineCursor {
	sh := b.sh
	if sh.ahead == nil {
		sh.ahead = newLineCursor(sh.li.src)
		if sh.li.marks != nil {
			sh.ahead.marks = &markSet{}
		}
	}
	return sh.ahead
}

func (b *builder) pos(t *cst.Tree, c int32) (int, int) {
	return b.li.pos(int(t.FullStart(c)))
}

type buildFrame struct {
	c      int32
	parent *Node
	// prev is the preceding sibling in a mapping, to place an empty value.
	prev int32
	// foot is 1 + the index in builder.foots of a comment that stood before the
	// closing bracket of a flow collection: it belongs to this node, the last
	// key or item. An index keeps the frame the size it was.
	foot int32
}

// build converts the tree below c, in document order so that an alias finds the
// node it names. Resolved tags are tags[Prop] when tags is set, else the tag as
// written.
func (b *builder) build(t *cst.Tree, c int32, tags []string) (*Node, error) {
	var root *Node
	b.foots = b.foots[:0]
	// The first levels of nesting fit in this array, which stays on the stack.
	var frames [24]buildFrame
	stack := append(frames[:0], buildFrame{c: c})
	var kidsArr [32]int32
	kids := kidsArr[:0]
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		n, err := b.one(t, f.c, tags)
		if err != nil {
			return nil, err
		}
		if f.prev != 0 {
			b.placeEmpty(t, f.c, f.prev, n)
		}
		r := roleRoot
		if f.parent == nil {
			root = n
		} else {
			switch {
			case f.parent.Kind == SequenceNode:
				r = roleItem
			case len(f.parent.Content)%2 == 0:
				r = roleKey
			default:
				r = roleValue
			}
			f.parent.Content = append(f.parent.Content, n)
		}
		if t == ref0(b) {
			b.commentsFor(t, f.c, n, r)
		}
		if f.foot != 0 && !t.Nodes[f.c].Pair && n.FootComment == "" {
			n.FootComment = b.foots[f.foot-1]
		}
		nd := &t.Nodes[f.c]
		var foot int32
		if nd.Pair {
			foot = f.foot
		} else if t == ref0(b) && nd.Flow {
			if text := b.flowFoot(t, nd); text != "" {
				b.foots = append(b.foots, text)
				foot = int32(len(b.foots))
			}
		}
		if nd.Kind == cst.Mapping || nd.Kind == cst.Sequence {
			kids = t.Children(kids[:0], f.c)
			for i := len(kids) - 1; i >= 0; i-- {
				fr := buildFrame{c: kids[i], parent: n}
				if nd.Kind == cst.Mapping && i%2 == 1 {
					fr.prev = kids[i-1]
				}
				// The foot goes to the last item, or in a mapping to the last key.
				if foot != 0 && i == len(kids)-1-b2i(nd.Kind == cst.Mapping) {
					fr.foot = foot
				}
				stack = append(stack, fr)
			}
		}
	}
	return root, nil
}

// one converts a single tree node, leaving its children to the caller.
func (b *builder) one(t *cst.Tree, c int32, tags []string) (*Node, error) {
	nd := &t.Nodes[c]
	var n *Node
	if len(b.slab) < cap(b.slab) {
		b.slab = b.slab[:len(b.slab)+1]
		n = &b.slab[len(b.slab)-1]
	} else {
		n = &Node{}
	}
	n.hook = b.hook
	n.Line, n.Column = b.pos(t, c)
	var tag string
	if p := t.PropOf(c); p != nil {
		if p.HasAnchor() {
			n.Anchor = string(b.ref.Src[p.AnchorStart:p.AnchorEnd])
		}
		if p.HasTag() {
			if tags != nil && int(nd.Prop) < len(tags) && tags[nd.Prop] != "" {
				tag = tags[nd.Prop]
			} else {
				tag = string(b.ref.Src[p.TagStart:p.TagEnd])
			}
		}
	}
	var defaultTag string
	switch nd.Kind {
	case cst.Alias:
		n.Kind = AliasNode
		n.Value = string(b.ref.Src[nd.Start+1 : nd.End])
		n.Alias = b.anchors[n.Value]
		if n.Alias == nil {
			return nil, fmt.Errorf("yaml: unknown anchor '%s' referenced", n.Value)
		}
		return n, nil
	case cst.Scalar:
		n.Kind = ScalarNode
		if raw := b.ref.Src[nd.Start:nd.End]; nd.Style == scan.Plain && bytes.IndexByte(raw, '\n') < 0 && bytes.IndexByte(raw, '\r') < 0 {
			n.Value = string(raw)
		} else {
			ev := parse.Event{Kind: parse.Scalar, Style: nd.Style, Start: int(nd.Start), End: int(nd.End), Indent: int(nd.Indent)}
			out, err := parse.AppendScalar(b.scratch[:0], b.ref.Src, &ev)
			if err != nil {
				return nil, err
			}
			b.scratch = out
			n.Value = string(out)
		}
		switch nd.Style {
		case scan.SingleQuoted:
			n.Style = SingleQuotedStyle
		case scan.DoubleQuoted:
			n.Style = DoubleQuotedStyle
		case scan.Literal:
			n.Style = LiteralStyle
		case scan.Folded:
			n.Style = FoldedStyle
		}
		if n.Style == 0 {
			if n.Value == "<<" {
				defaultTag = mergeTag
			}
		} else {
			defaultTag = strTag
		}
	case cst.Sequence:
		n.Kind, defaultTag = SequenceNode, seqTag
		n.Content = b.content(t.Count(c))
		if nd.Flow || nd.Pair {
			n.Style |= FlowStyle
		}
	case cst.Mapping:
		n.Kind, defaultTag = MappingNode, mapTag
		n.Content = b.content(t.Count(c))
		if nd.Flow || nd.Pair {
			n.Style |= FlowStyle
		}
	}
	switch {
	case tag != "" && tag != "!":
		n.Tag = shortTag(tag)
		n.Style |= TaggedStyle
	case defaultTag != "":
		n.Tag = defaultTag
	case n.Kind == ScalarNode:
		n.Tag = resolveTag(n.Value)
	}
	if n.Anchor != "" {
		if b.anchors == nil {
			b.anchors = map[string]*Node{}
		}
		b.anchors[n.Anchor] = n
	}
	return n, nil
}

// content returns an empty Content slice with room for n nodes, cut from the
// shared block when it has room. The capacity is clipped, so a caller that
// appends to the slice later copies it instead of writing into a neighbour.
func (b *builder) content(n int) []*Node {
	if n == 0 {
		return []*Node{}
	}
	if len(b.kids)+n <= cap(b.kids) {
		l := len(b.kids)
		b.kids = b.kids[:l+n]
		return b.kids[l : l : l+n]
	}
	return make([]*Node, 0, n)
}

// directivesStart returns where a document that starts at off really begins: at
// its first directive, if it has any. The parser reports the "---" marker.
func directivesStart(src []byte, off int) int {
	first := off
	end := off
	for end > 0 {
		// The line before the one that starts at end.
		start := end - 1
		for start > 0 && src[start-1] != '\n' {
			start--
		}
		line := src[start : end-1]
		switch {
		case len(line) > 0 && line[0] == '%':
			first = start
		case len(bytes.TrimSpace(line)) == 0 || bytes.HasPrefix(bytes.TrimLeft(line, " \t"), []byte("#")):
		default:
			return first
		}
		end = start
	}
	return first
}

// placeEmpty gives an empty mapping value the position libyaml gives it. After a
// colon that is the colon's end, which the tree already says. A key with no
// colon at all ("? key") gets the start of whatever token comes next.
func (b *builder) placeEmpty(t *cst.Tree, c, key int32, n *Node) {
	nd := &t.Nodes[c]
	if nd.Kind != cst.Scalar || nd.Start != nd.End || nd.Prop != 0 {
		return
	}
	i := cst.SkipTrivia(b.ref.Src, int(t.Nodes[key].End))
	if i < len(b.ref.Src) && b.ref.Src[i] == ':' {
		if !t.Nodes[t.Nodes[c].Parent].Flow {
			return
		}
		// In a flow mapping an empty value sits at the next token.
		i = cst.SkipTrivia(b.ref.Src, i+1)
	}
	n.Line, n.Column = b.aheadCursor().pos(i)
	if src := b.ref.Src; i >= len(src) && len(src) > 0 && src[len(src)-1] != '\n' && src[len(src)-1] != '\r' {
		// libyaml reads a text that does not end in a line break as if it did, so
		// a token at the very end sits at the start of the following line.
		n.Line, n.Column = n.Line+1, 1
	}
}

// ref0 returns the main tree of the builder (the predefined trees are built
// without comments).
func ref0(b *builder) *cst.Tree { return b.ref.Tree }

func b2i(v bool) int {
	if v {
		return 1
	}
	return 0
}
