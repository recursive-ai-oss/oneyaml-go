package oneyaml

import (
	"errors"
	"io"
	"reflect"
	"sort"
	"sync/atomic"

	"oneyaml.dev/go/internal/bind"
	"oneyaml.dev/go/internal/cst"
	"oneyaml.dev/go/internal/parse"
)

// Unmarshaler is implemented by types that read their own YAML. Unmarshal,
// Decoder.Decode, Document.Decode and Node.Decode call UnmarshalYAML with a view
// of the node that holds the value, instead of decoding into the type's fields.
//
// The Node is read-only. Node.Decode on it decodes the subtree into any target,
// with the same rules as Unmarshal. When the value comes from Unmarshal or a
// Decoder there is no Document, so the Node covers only that subtree; aliases
// inside it still resolve. A null value leaves a pointer target nil without
// calling the method. An error the method returns comes back from the decode as
// a *TypeError whose Unwrap gives it.
//
// A Node the method keeps past its return may be used later, one goroutine at a
// time, and then decodes under the settings it was given. From Unmarshal or a
// Decoder it goes on reading its own subtree whatever is read next; one from
// Unmarshal reads the slice that was passed in, so leave that slice unchanged
// while the Node is kept. One from Document.Decode or Node.Decode reads the
// Document and becomes stale when the Document is edited. A kept Node must not
// be used at the moment the method returns, from another goroutine: the read
// that made the call reuses its state for the next one, and a use at that
// instant may see it.
type Unmarshaler interface {
	UnmarshalYAML(node Node) error
}

// handedOutText is what a call on the node of ref can hand out beyond what the
// events below it count: Source and String give the node's whole text, and
// HeadComment and LineComment its comments.
func handedOutText(ref bind.NodeRef) int {
	n := nodeFromRef(ref)
	if n.nd() == nil {
		return 0
	}
	start, end := n.Span()
	c := n.ctx()
	hs, he := c.HeadCommentSpan(n.i)
	ls, le := c.LineCommentSpan(n.i)
	return end - start + he - hs + le - ls
}

func init() {
	bind.SetHandedOut(handedOutText)
	bind.SetHookErrorProbe(hookErrorProbe)
	bind.SetNodeHook(reflect.TypeFor[Unmarshaler](), func(inst any, ref bind.NodeRef) error {
		return inst.(Unmarshaler).UnmarshalYAML(nodeFromRef(ref))
	})
}

// hookErrorProbe says what the read around a hook needs to know about the error
// the hook returned: its message without a second "oneyaml: " in front, whether
// it is the error of a decode made from the hook's own Node, and where in the
// hook's value that decode started.
func hookErrorProbe(err error, ref bind.NodeRef) (msg, rel string, own bool) {
	switch e := err.(type) {
	case *TypeError:
		if e.sc != nil && e.sc == ref.Scope {
			// The message is not used: the errors inside are reported instead.
			if e.from != ref.Node {
				rel, _ = nodeFromRef(ref).pathBelow(e.from)
			}
			return e.Msg, rel, true
		}
		return unprefix(e.Error()), "", false
	case *LimitError:
		return unprefix(err.Error()), limitRel(e, ref), false
	case *SyntaxError:
		return unprefix(err.Error()), "", false
	}
	// A hook that wraps the error of its decode (fmt.Errorf with %w) still hands
	// back a limit error that needs its path made whole.
	var le *LimitError
	if errors.As(err, &le) {
		return err.Error(), limitRel(le, ref), false
	}
	return err.Error(), "", false
}

// limitRel is the path from the hook's node to where the limit error e was hit,
// when e is the error of a decode made from that node in this call.
func limitRel(e *LimitError, ref bind.NodeRef) string {
	if e.rel && e.sc != nil && e.sc == ref.Scope && e.from != ref.Node {
		rel, _ := nodeFromRef(ref).pathBelow(e.from)
		return rel
	}
	return ""
}

// decodeState is the part of a docStream that decoding needs beyond the tree.
type decodeState struct {
	// propTags holds resolved tags by property index, for a stream built from
	// recorded events by the decoder; such a stream has no directives to consult.
	propTags []string
	// outer is what the stream's one document refers to outside itself.
	outer *bind.Outer
	// count is, for such a stream, the record of its document in the alias counts
	// of the file it came from.
	count *bind.Doc

	// tp resolves tags against the %TAG directives of document tpDoc, as of tpGen.
	tp atomic.Pointer[tagState]

	anchors atomic.Pointer[anchorIndex] // see anchorNames

	// cur remembers the last child found by Node.Item and Node.Entry.
	cur childCursor
}

type childCursor struct {
	parent int32
	gen    uint32
	pos    int
	node   int32
}

func nodeFromRef(ref bind.NodeRef) Node {
	if s, ok := ref.Stream.(*docStream); ok {
		return Node{s: s, i: ref.Node, doc: int32(ref.Doc), gen: s.epoch(), sc: ref.Scope}
	}
	s := &docStream{src: ref.Src, tree: *ref.Tree, cfg: configFromBind(ref.Cfg)}
	s.dec.propTags, s.dec.outer = ref.Tags, ref.Outer
	s.dec.count = ref.Cfg.File
	return Node{s: s, i: ref.Node, sc: ref.Scope}
}

// inherit takes the settings that shape a read from o, the configuration of the
// read around a hook; settings of the Document that do not concern reading stay.
func (c *config) inherit(o config) {
	c.knownFields, c.mergeKeys, c.aliasRatio = o.knownFields, o.mergeKeys, o.aliasRatio
	c.limits.perFile = o.limits.perFile
	c.exactNodes, c.exactBytes = o.exactNodes, o.exactBytes
	c.limits.MaxDepth, c.limits.MaxAliasNodes, c.limits.MaxAliasBytes = o.limits.MaxDepth, o.limits.MaxAliasNodes, o.limits.MaxAliasBytes
	c.limits.MaxScalarBytes, c.limits.MaxNumberDigits = o.limits.MaxScalarBytes, o.limits.MaxNumberDigits
}

// tighter returns the stricter of two bounds, where zero is no bound.
func tighter(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	return min(a, b)
}

// aliasBound is the bound that limit, raised to ratio times own unless exact,
// puts on alias expansion; zero is none.
func aliasBound(limit, ratio int, exact bool, own int) int {
	if limit <= 0 {
		return 0
	}
	if ratio > 0 && !exact {
		return max(limit, mulSat(ratio, own))
	}
	return limit
}

// tighten holds c, the configuration of a read made inside a hook with options of
// its own, to the limits of outer, the read the hook was called from: each bound
// is the stricter of the two, so a hook cannot lift what its caller was given.
// The alias bounds are compared as they stand for this read (raised to a multiple
// of the document's size) and then held fixed. ownNodes is the node count of the
// document the outer read started from and ownBytes the size of the text c reads.
func (c *config) tighten(outer *bind.Config, ownNodes, ownBytes int) {
	n := tighter(aliasBound(outer.MaxAliasNodes, outer.AliasRatio, outer.ExactNodes, ownNodes),
		aliasBound(c.limits.MaxAliasNodes, int(c.aliasRatio), c.exactNodes, ownNodes))
	b := tighter(aliasBound(outer.MaxAliasBytes, outer.AliasRatio, outer.ExactBytes, outer.InputBytes),
		aliasBound(c.limits.MaxAliasBytes, int(c.aliasRatio), c.exactBytes, ownBytes))
	c.limits.MaxAliasNodes, c.limits.MaxAliasBytes = n, b
	c.aliasRatio = 0
	c.limits.MaxDepth = tighter(outer.MaxDepth, c.limits.MaxDepth)
	c.limits.MaxScalarBytes = tighter(outer.MaxScalarBytes, c.limits.MaxScalarBytes)
	c.limits.MaxNumberDigits = tighter(outer.MaxNumberDigits, c.limits.MaxNumberDigits)
}

func configFromBind(c bind.Config) config {
	return config{
		knownFields: c.KnownFields, mergeKeys: c.MergeKeys, aliasRatio: int8(c.AliasRatio), exactNodes: c.ExactNodes, exactBytes: c.ExactBytes,
		limits: LimitSet{MaxDepth: c.MaxDepth, MaxAliasNodes: c.MaxAliasNodes, MaxAliasBytes: c.MaxAliasBytes,
			MaxScalarBytes: c.MaxScalarBytes, MaxNumberDigits: c.MaxNumberDigits, perFile: c.PerFile},
	}
}

// Decode reads the document into the value v points to, with the rules and
// errors of Unmarshal: the same binder reads the stored tree that Unmarshal
// reads from the parser, so the two always agree. Aliases are expanded within the
// alias and depth limits the Document was parsed with, or those the options of
// the call set. A Document with no
// documents leaves v unchanged. If the view addresses a document that does not
// exist, the error is an *EditError matching ErrNotFound.
//
// Options given to Decode apply to this read only, on top of those the Document
// was parsed with: Decode(&cfg, KnownFields()) reads strictly from a Document
// that was parsed without the option. Options that do not concern reading are
// ignored; see Option.
func (d *Document) Decode(v any, opts ...Option) error {
	if d.isNil() {
		return &EditError{Op: "decode", Kind: ErrNilDocument}
	}
	if len(d.s.tree.Docs) == 0 && d.idx == 0 {
		return checkTarget(v)
	}
	if !d.valid() {
		return &EditError{Op: "decode", Kind: ErrNotFound}
	}
	return d.s.decode(d.idx, d.s.tree.Docs[d.idx].Root, v, nil, opts)
}

// Decode reads the node and everything below it into the value v points to, as
// Document.Decode does for a whole document. A *TypeError's Path is relative to
// the node. An alias inside the subtree is expanded even when its anchor lies
// outside it. A Node made stale by an edit reports an *EditError matching
// ErrStaleNode; the zero Node reports one matching ErrNotFound. Options apply to
// this read only, as for Document.Decode.
//
// Inside an UnmarshalYAML hook, the read that called the hook is already held to
// its limits, and options given here may only tighten them: for each bound the
// stricter of the caller's and the option's applies, so NoLimits, or a larger
// bound, does not lift what the caller was given. KnownFields and MergeKeys apply
// as given. A Node used outside a hook, or kept past the call, is a read of its
// own and takes its options in both directions, as Document.Decode does.
func (n Node) Decode(v any, opts ...Option) error {
	if n.nd() == nil {
		return n.errInvalid("decode")
	}
	return n.s.decode(int(n.doc), n.i, v, n.sc, opts)
}

func checkTarget(v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return &TypeError{GoType: reflect.TypeOf(v), Msg: "Decode needs a non-nil pointer, got " + goTypeName(v)}
	}
	return nil
}

// readConfig returns the Document's options with opts applied on top, for one
// read. It is a separate function so that the common call, with no options,
// does not move a config to the heap.
func (s *docStream) readConfig(base config, opts []Option) config {
	c := base
	for _, o := range opts {
		if o != nil {
			o(&c)
		}
	}
	return c
}

func (s *docStream) decode(doc int, root int32, v any, sc *bind.Scope, opts []Option) error {
	if err := checkTarget(v); err != nil {
		return err
	}
	s.tree.Settle()
	// A count and not a flag, so that reads that overlap do not undo one another.
	s.decoding.Add(1)
	defer s.decoding.Add(-1)
	in := &treeInput{s: s, doc: int32(doc)}
	in.w.reset(&s.tree, root)
	sess := sessionPool.Get().(*session)
	cfg := s.cfg
	// The bounds on the whole file inside a hook are the caller's, whatever the
	// hook asks for its own decode.
	var fileBounds *bind.FileLimits
	if outerCfg := sc.Config(); outerCfg != nil && sc.Spend() != nil {
		sp := sc.Spend()
		// Inside a hook: the read around it may have been given options of its
		// own, and a decode made from the hook's Node keeps them. Options the hook
		// gives may tighten the limits of that read, never loosen them.
		outer := configFromBind(*outerCfg)
		cfg.inherit(outer)
		if len(opts) > 0 {
			cfg = s.readConfig(cfg, opts)
			cfg.tighten(outerCfg, sp.Own, len(s.src))
			if outerCfg.PerFile {
				l := outerCfg.FileLimits()
				fileBounds = &l
			}
			cfg.limits.perFile = outerCfg.PerFile
		}
	} else if len(opts) > 0 {
		cfg = s.readConfig(cfg, opts)
	}
	cfg.spend = sc.Spend()
	bc := bindConfig(&cfg, len(s.src))
	if bc.PerFile {
		bc.FileBounds = fileBounds
		bc.Owner = in
	}
	sess.b.Reset(in, bc)
	_, err := sess.b.NextDocument()
	if err == nil {
		err = s.prelude(sess.b, doc, root)
	}
	if err == nil {
		err = decodeCounted(sess.b, v, reflect.ValueOf(v))
	}
	if err != nil {
		err = convertError(err, s.src, &cfg, 0, 0)
		if le, ok := err.(*LimitError); ok && sc.Spend() != nil {
			// Its path is relative to this node until the read around the hook
			// puts the hook's path in front.
			le.rel, le.sc, le.from = true, sc, root
		}
		if te, ok := err.(*TypeError); ok && sc.Spend() != nil {
			// Inside a hook: mark the errors with the call and the node, so that the
			// read around the hook can tell them from the errors of another text
			// and say where they are in the hook's value.
			te.sc, te.from = sc, root
			markLimit(te.Err, sc, root)
			for _, m := range te.More {
				m.sc, m.from = sc, root
				markLimit(m.Err, sc, root)
			}
		}
	}
	in.release()
	sess.b.Release()
	sessionPool.Put(sess)
	return err
}

// treeInput replays a stored tree as parse events, for the binder.
type treeInput struct {
	s     *docStream
	doc   int32 // beside state, to keep one in the 64-byte class
	state uint8
	w     walker
	// tp is the tag parser this decode has taken for itself, so that decodes that
	// overlap do not share one; release hands it back.
	tp *tagState
}

func (in *treeInput) Next() (parse.Event, error) {
	switch in.state {
	case 0:
		in.state = 1
		return parse.Event{Kind: parse.StreamStart}, nil
	case 1:
		in.state = 2
		return parse.Event{Kind: parse.DocumentStart}, nil
	case 2:
		if ev, ok := in.w.next(); ok {
			return ev, nil
		}
		in.state = 3
		return parse.Event{Kind: parse.DocumentEnd}, nil
	case 3:
		in.state = 4
		return parse.Event{Kind: parse.StreamEnd}, nil
	}
	return parse.Event{}, io.EOF
}

func (in *treeInput) Source() []byte { return in.s.src }

func (in *treeInput) AppendScalar(dst []byte, ev *parse.Event) ([]byte, error) {
	return parse.AppendScalar(dst, in.s.src, ev)
}

func (in *treeInput) AppendTag(dst []byte, ev *parse.Event) ([]byte, error) {
	if in.s.dec.propTags != nil {
		if n := ev.VersionMajor; n > 0 && n < len(in.s.tree.Nodes) {
			if p := in.s.tree.Nodes[n].Prop; int(p) < len(in.s.dec.propTags) {
				return append(dst, in.s.dec.propTags[p]...), nil
			}
		}
		return dst, nil
	}
	t, err := in.tags()
	if err != nil {
		return dst, err
	}
	return t.p.AppendTag(dst, &parse.Event{TagStart: ev.TagStart - t.from, TagEnd: ev.TagEnd - t.from})
}

// NodeRef implements bind.NodeSource: an event carries the number of its node.
func (in *treeInput) NodeRef(ev *parse.Event) (bind.NodeRef, bool) {
	if ev.VersionMajor <= 0 {
		return bind.NodeRef{}, false
	}
	return bind.NodeRef{Tree: &in.s.tree, Src: in.s.src, Node: int32(ev.VersionMajor), Stream: in.s, Doc: int(in.doc)}, true
}

// Cost implements bind.Input.
func (in *treeInput) Cost(ev *parse.Event) int {
	value := 0
	switch ev.Kind {
	case parse.Alias:
		return parse.NodeCost(ev.End-ev.Start-1, 0, 0, 0)
	case parse.Scalar:
		value = ev.End - ev.Start
	}
	written := 0
	if ev.TagEnd > ev.TagStart {
		written = in.TagLen(ev.TagStart, ev.TagEnd, ev.VersionMajor)
	}
	return parse.NodeCost(value, ev.AnchorEnd-ev.AnchorStart, written, ev.TagEnd-ev.TagStart)
}

// TagLen implements bind.Input. A stream built from recorded events holds its
// tags written out, and the decoder that recorded them has counted each once;
// what is left to count is a replay, which builds the tag again.
func (in *treeInput) TagLen(start, end, node int) int {
	if end <= start {
		return 0
	}
	if tags := in.s.dec.propTags; tags != nil && node > 0 {
		if node < len(in.s.tree.Nodes) {
			if p := int(in.s.tree.Nodes[node].Prop); p < len(tags) {
				return len(tags[p])
			}
		}
		return 0
	}
	t, err := in.tags()
	if err != nil {
		return 0
	}
	return t.p.TagLen(start-t.from, end-t.from, 0)
}

// appendTag appends the resolved form of the tag written at src[ts:te] in
// document doc. Resolution uses the parser's own directive handling on the text
// from the end of the previous document, so a %TAG directive applies to its
// document only, as when the text is parsed.
func (s *docStream) appendTag(dst []byte, doc, ts, te int) ([]byte, error) {
	p, from, err := s.tagParser(doc)
	if err != nil {
		return dst, err
	}
	ev := parse.Event{TagStart: ts - from, TagEnd: te - from}
	return p.AppendTag(dst, &ev)
}

// tagState is a parser holding the %TAG directives of one document of one
// generation of the tree. from is the offset in the stream of the text it reads.
type tagState struct {
	p    *parse.Parser
	doc  int
	gen  uint32
	from int
}

// tagParser returns a parser holding the %TAG directives of document doc, and
// the offset in the stream of the text it reads.
func (s *docStream) tagParser(doc int) (*parse.Parser, int, error) {
	t, err := s.tagStateFor(s.dec.tp.Load(), doc)
	if err != nil {
		return nil, 0, err
	}
	s.dec.tp.Store(t)
	return t.p, t.from, nil
}

// tagStateFor returns t if it serves document doc as the tree is now, else reads
// the directives again, with the parser of t if there is one.
func (s *docStream) tagStateFor(t *tagState, doc int) (*tagState, error) {
	if t != nil && t.doc == doc && t.gen == s.gen {
		return t, nil
	}
	if t == nil {
		t = &tagState{p: parse.New(nil, -1)}
	}
	from := s.docTextFrom(doc)
	t.p.Reset(s.src[from:], -1)
	for {
		ev, err := t.p.Next()
		if err != nil {
			// The parser may still be the cached one: it serves no document now.
			t.p.Reset(nil, -1)
			t.doc = -1
			return nil, err
		}
		if ev.Kind == parse.DocumentStart {
			break
		}
	}
	t.doc, t.gen, t.from = doc, s.gen, from
	return t, nil
}

// DocCount makes treeInput the owner of the record of the document it reads.
func (in *treeInput) DocCount() *bind.Doc { return in.s.docCount(int(in.doc)) }

// tags returns the tag parser of this decode, taking the one the stream keeps if
// no other decode holds it.
func (in *treeInput) tags() (*tagState, error) {
	if in.tp == nil {
		in.tp = in.s.dec.tp.Swap(nil)
	}
	t, err := in.s.tagStateFor(in.tp, int(in.doc))
	in.tp = t
	return t, err
}

// release hands the tag parser back to the stream.
func (in *treeInput) release() {
	if in.tp != nil {
		in.s.dec.tp.Store(in.tp)
		in.tp = nil
	}
}

// prelude defines the anchors a subtree's aliases need from outside it.
func (s *docStream) prelude(b *bind.Binder, doc int, root int32) error {
	if s.dec.outer != nil {
		b.Borrow(s.dec.outer)
		return nil
	}
	if root == s.tree.Docs[doc].Root {
		return nil
	}
	var w walker
	for _, n := range s.externalAnchors(doc, root) {
		w.reset(&s.tree, n)
		for {
			ev, ok := w.next()
			if !ok {
				break
			}
			if err := b.Define(&ev); err != nil {
				return err
			}
		}
	}
	return nil
}

type anchorWork struct {
	name   string
	before int32
}

// anchorNames returns the anchored nodes of the stream by name, in order. It is
// built once for a tree: a hook that decodes asks for it at every call.
func (s *docStream) anchorNames() map[string][]int32 {
	if x := s.dec.anchors.Load(); x != nil && x.gen == s.gen {
		return x.byName
	}
	// Filled before it is stored, so that a read that overlaps sees all of it.
	x := &anchorIndex{gen: s.gen, byName: map[string][]int32{}}
	t := &s.tree
	for j := 1; j < len(t.Nodes); j++ {
		if p := t.PropOf(int32(j)); p != nil && p.HasAnchor() {
			name := string(s.src[p.AnchorStart:p.AnchorEnd])
			x.byName[name] = append(x.byName[name], int32(j))
		}
	}
	s.dec.anchors.Store(x)
	return x.byName
}

// anchorIndex is the anchored nodes of the tree of generation gen, by name.
type anchorIndex struct {
	gen    uint32
	byName map[string][]int32
}

// externalAnchors returns, in document order, the anchored nodes before root that
// aliases in the subtree of root refer to, directly or through aliases inside
// those nodes.
func (s *docStream) externalAnchors(doc int, root int32) []int32 {
	t := &s.tree
	// An alias never reaches into an earlier document. The nodes of a document
	// are stored together, starting with its root.
	first := t.Docs[doc].Root
	var around map[int32]bool // the nodes root is inside
	// needs lists the alias names in the subtree of n that are not defined earlier
	// inside it.
	needs := func(n int32) []string {
		var w walker
		w.reset(t, n)
		defined := map[string]bool{}
		var out []string
		for {
			ev, ok := w.next()
			if !ok {
				return out
			}
			if ev.HasAnchor() {
				defined[string(s.src[ev.AnchorStart:ev.AnchorEnd])] = true
			}
			if ev.Kind == parse.Alias {
				if name := string(s.src[ev.Start+1 : ev.End]); !defined[name] {
					out = append(out, name)
				}
			}
		}
	}
	var found []int32
	seen := map[int32]bool{}
	var work []anchorWork
	push := func(n int32) {
		for _, name := range needs(n) {
			work = append(work, anchorWork{name, n})
		}
	}
	push(root)
	for len(work) > 0 {
		it := work[len(work)-1]
		work = work[:len(work)-1]
		if around == nil {
			around = map[int32]bool{}
			for a := t.Nodes[root].Parent; a != 0; a = t.Nodes[a].Parent {
				around[a] = true
			}
		}
		cands := s.anchorNames()[it.name]
		before := min(it.before, root)
		k := sort.Search(len(cands), func(i int) bool { return cands[i] >= before })
		for k > 0 && around[cands[k-1]] {
			k--
		}
		if k == 0 || cands[k-1] < first {
			continue
		}
		j := cands[k-1]
		if seen[j] {
			continue
		}
		seen[j] = true
		found = append(found, j)
		push(j)
	}
	sort.Slice(found, func(i, j int) bool { return found[i] < found[j] })
	return found
}

// walker produces the events of a subtree of a Tree, in order, on an explicit
// stack. Each node event carries its node number in VersionMajor, which no event
// below a document start uses otherwise.
type walker struct {
	t       *cst.Tree
	root    int32
	started bool
	stack   []wframe
}

type wframe struct{ node, cur int32 }

func (w *walker) reset(t *cst.Tree, root int32) {
	w.t, w.root, w.started, w.stack = t, root, false, w.stack[:0]
}

func (w *walker) next() (parse.Event, bool) {
	if !w.started {
		w.started = true
		return w.open(w.root), true
	}
	if len(w.stack) == 0 {
		return parse.Event{}, false
	}
	f := &w.stack[len(w.stack)-1]
	if f.cur == 0 {
		nd := &w.t.Nodes[f.node]
		kind := parse.SequenceEnd
		if nd.Kind == cst.Mapping {
			kind = parse.MappingEnd
		}
		ev := parse.Event{Kind: kind, Start: int(nd.End), End: int(nd.End), VersionMajor: int(f.node)}
		w.stack = w.stack[:len(w.stack)-1]
		return ev, true
	}
	c := f.cur
	f.cur = w.t.Nodes[c].Next
	return w.open(c), true
}

func (w *walker) open(n int32) parse.Event {
	t := w.t
	nd := &t.Nodes[n]
	ev := parse.Event{Start: int(nd.Start), End: int(nd.End), VersionMajor: int(n)}
	if p := t.PropOf(n); p != nil {
		ev.AnchorStart, ev.AnchorEnd = int(p.AnchorStart), int(p.AnchorEnd)
		ev.TagStart, ev.TagEnd = int(p.TagStart), int(p.TagEnd)
	}
	switch nd.Kind {
	case cst.Scalar:
		ev.Kind, ev.Style, ev.Indent = parse.Scalar, nd.Style, int(nd.Indent)
	case cst.Alias:
		ev.Kind = parse.Alias
	default:
		ev.Kind, ev.Flow, ev.Pair = parse.SequenceStart, nd.Flow, nd.Pair
		if nd.Kind == cst.Mapping {
			ev.Kind = parse.MappingStart
		}
		w.stack = append(w.stack, wframe{node: n, cur: w.t.First(n)})
	}
	return ev
}
