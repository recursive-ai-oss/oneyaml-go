// Package bind decodes a stream of parse events into Go values.
//
// A Binder pulls events from an Input and writes them into the target value,
// with no intermediate tree. Anchored nodes are the one exception: their
// events are recorded while they are read, so that an alias can be decoded by
// replaying them (the alias budget is charged for every replayed node).
//
// The Input is an interface so that the same binder serves a parser reading
// source text and a document replaying its lossless tree.
package bind

import (
	"errors"
	"io"
	"math"
	"reflect"
	"strconv"
	"sync/atomic"

	"oneyaml.dev/go/internal/parse"
	"oneyaml.dev/go/internal/resolve"
	"oneyaml.dev/go/internal/scan"
)

// Input is the event source of a Binder.
//
// Event spans index Source. AppendScalar and AppendTag decode a scalar's value
// and an event's resolved tag; AppendTag is only called while the document that
// holds the event is current.
type Input interface {
	Next() (parse.Event, error)
	Source() []byte
	AppendScalar(dst []byte, ev *parse.Event) ([]byte, error)
	AppendTag(dst []byte, ev *parse.Event) ([]byte, error)
	// TagLen is the length AppendTag would give a tag written with a declared
	// %TAG handle, and 0 for every other tag (see parse.Parser.TagLen). node is
	// the number the input gave an event that is being replayed, and 0 for an
	// event read for the first time. Percent escapes count as written, so the
	// count may be above the length of the text built.
	TagLen(start, end, node int) int
	// Cost is the most text any call can hand out for the node that ev starts
	// (see parse.NodeCost). The source states it, because only the source knows
	// what it makes of its text: the binder never works it out from offsets.
	Cost(ev *parse.Event) int
}

// skipper is an Input that can leave out what is below the node it has just
// started: the next event is the end of that node.
type skipper interface{ SkipNode() }

// anchorSource is an Input that can leave nodes out and still give the events
// of an anchored node when an alias asks for it: the node and whatever it needs
// that have does not report, each complete, in the order to define them. Its
// Source grows as events are made.
type anchorSource interface {
	Anchored(name []byte, have func(name []byte) bool) ([][]parse.Event, error)
}

// Config holds the options a Binder reads.
type Config struct {
	// Dialect selects the scalar resolution and binding rules; the zero value is
	// the YAML 1.2 Core rules of the primary API.
	Dialect Dialect
	// KnownFields makes an unknown struct key an error.
	KnownFields bool
	// MergeKeys turns on "<<" merge keys.
	MergeKeys bool
	// MaxDepth bounds nesting, counting nesting that aliases expand to.
	// Zero means no bound (the typed path still keeps an absolute ceiling).
	MaxDepth int
	// MaxAliasNodes and MaxAliasBytes bound alias expansion; zero means none.
	MaxAliasNodes, MaxAliasBytes int
	// AliasRatio, when positive, raises each alias bound to at least AliasRatio
	// times the document's own size: nodes counted so far, and InputBytes.
	AliasRatio int
	// ExactNodes and ExactBytes keep AliasRatio from raising that bound.
	ExactNodes, ExactBytes bool
	// InputBytes is the size of the input, for AliasRatio.
	InputBytes int
	// MaxScalarBytes bounds the source length of one scalar; zero means none.
	MaxScalarBytes int
	// MaxNumberDigits bounds the digits of a number converted from a scalar; zero means none.
	MaxNumberDigits int
	// Spend, when set, is the alias expansion already paid for by the call this
	// binder is nested in: a type that reads its own node may start another
	// binder, and the budget must not start again with each one.
	Spend *AliasSpend

	// PerFile makes the alias bounds cover all documents of a file. What this
	// call counts is recorded in File, the part of the document it reads, or in
	// what Owner gives when File is nil; with neither the call is all there is to
	// count and needs no record.
	PerFile bool
	File    *Doc
	Owner   FileOwner
	// Counting says that the documents this binder reads are what the file
	// gives, after the nodes of the documents before (see Count).
	Counting bool
	// FileBounds, when set, bounds the file in place of the bounds above, which
	// then hold for this call alone: a hook may tighten its own decode, and what
	// it asks for does not apply to the documents read before.
	FileBounds *FileLimits
}

// FileLimits are the bounds on the file under this configuration.
func (c *Config) FileLimits() FileLimits {
	if c.FileBounds != nil {
		return *c.FileBounds
	}
	return FileLimits{c.MaxAliasNodes, c.MaxAliasBytes, c.AliasRatio, c.ExactNodes, c.ExactBytes}
}

// AliasSpend counts alias expansion across the binders of one top-level call.
type AliasSpend struct {
	Nodes, Bytes int
	// Own is the number of nodes the top-level document holds, for AliasRatio.
	Own int
	// path is what remains of the path text that the errors of decodes made inside
	// hooks may take, shared by all of them, and pathSet says it has been started.
	path    int
	pathSet bool
}

// PathBudget returns what remains of the shared path text budget. The first
// call starts it with initial.
func (s *AliasSpend) PathBudget(initial int) *int {
	if !s.pathSet {
		s.path, s.pathSet = initial, true
	}
	return &s.path
}

// Scope ties the Nodes handed to one call of a type that reads its own node to
// the alias budget of the call they were made in. While the call runs, a decode
// made from one of its Nodes spends that budget. Once the call has returned the
// scope is closed, so a Node the type kept and decodes later starts a budget of
// its own instead of carrying the old one (or keeping it alive).
//
// The scope names the binder of the call and reads the budget and the
// configuration from it, so that a call costs one pointer and no copy of the
// configuration. They are read only while the call runs, and a Node used on
// another goroutine as the call returns may still see the next read's state: the
// public documentation tells callers not to do that. Copying the configuration
// into every scope would cost an allocation of its size on each hook call.
type Scope struct {
	b      *Binder
	closed atomic.Bool
}

// Spend returns the budget to charge, or nil once the call has returned.
func (s *Scope) Spend() *AliasSpend {
	if s == nil || s.closed.Load() {
		return nil
	}
	if s.b.cfg.Spend != nil {
		return s.b.cfg.Spend
	}
	return s.b.spendp
}

// Config returns the configuration of the read the call was made in, with the
// options the caller gave it: a decode made from a Node during the call starts
// from it. It is nil once the call has returned.
func (s *Scope) Config() *Config {
	if s == nil || s.closed.Load() {
		return nil
	}
	return &s.b.cfg
}

// Close ends the scope.
func (s *Scope) Close() { s.closed.Store(true) }

// Dialect names a set of binding rules.
type Dialect uint8

const (
	// DialectCore is the primary API: Core schema, first type error stops.
	DialectCore Dialect = iota
	// DialectV3 follows yaml.v3: its scalar resolution, its leniencies for typed
	// targets, and type errors collected while decoding goes on.
	DialectV3
)

// hardDepth is the deepest typed (reflect) recursion allowed even when no depth
// limit is configured. Each level costs a few hundred bytes of Go stack, so this
// stays far below the runtime's stack ceiling. Generic values do not recurse.
const hardDepth = 100_000

// Kind says how an Error is to be reported.
type Kind uint8

// Error kinds.
const (
	// KindType: the value does not fit its target.
	KindType Kind = iota + 1
	// KindSyntax: the document is not valid (duplicate key, undefined alias).
	KindSyntax
	// KindLimit: a limit was exceeded.
	KindLimit
)

// Error is a binding failure. Offset indexes the input's Source.
type Error struct {
	Kind   Kind
	Offset int
	// Path is the part of the RFC 6901 pointer found inside generic values; the
	// segments added by the enclosing typed collections are in segs. Read the
	// whole with FullPath or Flatten.
	Path   string
	GoType reflect.Type
	Msg    string
	// Err is the error a user hook returned.
	Err error
	// Limit, What and Max describe a KindLimit error: Limit is the name of the
	// LimitSet field that was exceeded, What says in words what it bounds.
	Limit string
	What  string
	Max   int
	// Category names a KindSyntax error.
	Category string
	// Resume marks a type error after which the document can still be read:
	// the value it is about has been consumed whole. A mapping or sequence that
	// receives one keeps the error, goes on with its next entry and reports the
	// errors together when it ends.
	Resume bool
	// Multi holds the errors of an aggregate, in input order. The other fields
	// of an aggregate are not used.
	Multi []*Error
	n     int      // mismatches under an aggregate
	segs  []string // path segments added while unwinding, innermost first
	// Direct marks a mismatch between the value and its own target, as opposed
	// to one found deeper inside it.
	Direct bool
	// First is the offset of the earlier key of a "float-key" error.
	First int
	// Unknown marks a key that no field of the target struct has.
	Unknown bool
	// Own marks the error of a hook that returned the error of a decode it made
	// from its own Node. Rel is the path from the hook's node to the node it
	// decoded, empty when it decoded the hook's node itself.
	Own bool
	Rel string
	// Scope is the scope of the hook call that returned the error, so that the
	// read around it can tell the limit errors of that call's own decodes from
	// an error the hook kept from another read.
	Scope *Scope
	// Fixed marks a KindLimit error whose bound no option changes.
	Fixed bool
}

func (e *Error) Error() string { return e.Msg }

// Unwrap returns the hook error, if any.
func (e *Error) Unwrap() error { return e.Err }

// prepend adds the path segment of an enclosing collection. Segments are kept
// innermost first and joined once, when the path is read: joining as the error
// unwinds would copy the whole path at every level. An aggregate keeps one list
// for all the errors under it, so a level costs the same however many there are.
func (e *Error) prepend(seg string) { e.segs = append(e.segs, seg) }

// appendSeg appends one escaped path segment, with its leading slash.
func appendSeg(dst []byte, seg string) []byte {
	dst = append(dst, '/')
	for i := 0; i < len(seg); i++ {
		switch seg[i] {
		case '~':
			dst = append(dst, '~', '0')
		case '/':
			dst = append(dst, '~', '1')
		default:
			dst = append(dst, seg[i])
		}
	}
	return dst
}

// joinPath joins segments, outermost first, into an RFC 6901 pointer.
func joinPath(segs []string) string {
	var b []byte
	for _, s := range segs {
		b = appendSeg(b, s)
	}
	return string(b)
}

// FullPath is the RFC 6901 pointer of a single error's value.
func (e *Error) FullPath() string {
	var b []byte
	for i := len(e.segs) - 1; i >= 0; i-- {
		b = appendSeg(b, e.segs[i])
	}
	return string(b) + e.Path
}

// Located is one mismatch of an aggregate with its complete path.
type Located struct {
	Err  *Error
	Path string
}

// segsLen is the length of the escaped segments an error has gathered.
func (e *Error) segsLen() int {
	n := 0
	for _, s := range e.segs {
		n++
		for i := 0; i < len(s); i++ {
			n++
			if s[i] == '~' || s[i] == '/' {
				n++
			}
		}
	}
	return n
}

// Flatten returns the mismatches of e in input order, each with its complete
// path. For an error that is not an aggregate it returns e alone. The paths are
// built only while their total length stays within budget: the first mismatch
// is always returned whole, and the ones after it that would pass the budget are
// left out. Their length is added up without building them, so a long path costs
// nothing unless it is kept.
func (e *Error) Flatten(budget int) []Located {
	var out []Located
	var chain []*Error
	total := 0
	stop := false
	var walk func(n *Error, plen int)
	walk = func(n *Error, plen int) {
		plen += n.segsLen()
		chain = append(chain, n)
		defer func() { chain = chain[:len(chain)-1] }()
		if n.Multi != nil {
			for _, c := range n.Multi {
				if walk(c, plen); stop {
					return
				}
			}
			return
		}
		plen += len(n.Path)
		if len(out) > 0 && total+plen > budget {
			stop = true
			return
		}
		b := make([]byte, 0, plen)
		for _, a := range chain {
			for i := len(a.segs) - 1; i >= 0; i-- {
				b = appendSeg(b, a.segs[i])
			}
		}
		b = append(b, n.Path...)
		total += plen
		out = append(out, Located{Err: n, Path: string(b)})
	}
	walk(e, 0)
	return out
}

// withSeg adds a path segment to a binding error as it unwinds; other errors
// pass through.
func withSeg(err error, seg string) error {
	var be *Error
	if errors.As(err, &be) {
		be.prepend(seg)
	}
	return err
}

func withIdx(err error, i int) error {
	if err == nil {
		return nil
	}
	var be *Error
	if errors.As(err, &be) {
		be.prepend(strconv.Itoa(i))
	}
	return err
}

// maxCollected bounds the type errors kept from one document, so that input
// made of nothing but mismatches cannot grow the error without limit.
const maxCollected = 100

// resumable reports whether err is a type error after which decoding can go on.
func resumable(err error) bool {
	be, ok := err.(*Error)
	return ok && be.Resume
}

// leaves is the number of mismatches in e.
func (e *Error) leaves() int {
	if e.Multi == nil {
		return 1
	}
	return e.n
}

// trim returns e cut to its first k mismatches. e is not changed.
func (e *Error) trim(k int) *Error {
	if e.leaves() <= k {
		return e
	}
	c := *e
	c.Multi, c.n = nil, 0
	for _, m := range e.Multi {
		if k == 0 {
			break
		}
		t := m.trim(k)
		k -= t.leaves()
		c.n += t.leaves()
		c.Multi = append(c.Multi, t)
	}
	return &c
}

// collected gathers the mismatches one collection met. The elements are leaves
// or aggregates, kept as a tree so that nothing is copied when it is passed up.
type collected struct {
	errs []*Error
	n    int
}

// add keeps the resumable error err. It reports true when the bound is reached,
// which ends the read.
func (c *collected) add(err error) bool {
	be := err.(*Error).trim(maxCollected - c.n)
	c.errs = append(c.errs, be)
	c.n += be.leaves()
	return c.n >= maxCollected
}

// result is the error a collection returns when it ends. At the bound it is no
// longer resumable, so decoding stops.
func (c *collected) result() error {
	if c.n == 0 {
		return nil
	}
	if len(c.errs) == 1 && c.n < maxCollected {
		return c.errs[0]
	}
	f := c.errs[0]
	return &Error{Kind: KindType, Offset: f.Offset, GoType: f.GoType, Msg: f.Msg, Resume: c.n < maxCollected, Multi: c.errs, n: c.n}
}

type logRange struct{ start, end int }

type openAnchor struct {
	name  string
	start int
	depth int
	seq   int // order in which the anchor was written
}

// anchorDef is a finished anchored node. seq orders definitions by where the
// anchor is written: an alias names the latest one written before it, and a
// node that contains a redefinition finishes after it.
type anchorDef struct {
	logRange
	seq int
}

type replay struct {
	from     *Outer // whose log, or nil for the binder's own
	pos, end int
	counted  bool // the target was counted when it was defined
}

// Binder decodes documents. It is reused between documents and calls; it is not
// safe for concurrent use.
type Binder struct {
	in  Input
	src []byte
	cfg Config

	buf []byte // scalar scratch

	// Anchor recording; see track.
	lazy anchorSource // in, when it is one
	// logShared says that hooks hold parts of the log, inner caches the aliases in
	// a range of it, and paid marks the ranges counted as they were defined.
	logShared bool
	inner     map[logRange][]logRange
	paid      map[int]bool
	// outer is what aliases may refer to beyond this document, ext the targets
	// found there, and extAt their places in it.
	outer *Outer
	ext   []extern
	extAt map[extern]int
	// aliasState says that inner, paid, outer, ext or extAt holds something.
	aliasState bool
	log        []parse.Event
	anchors    map[string]anchorDef
	open       []openAnchor
	seq        int // anchors written in this document
	depth      int
	replays    []replay
	own        int // nodes read from the input in this document
	// spend counts the nodes and scalar bytes produced by alias expansion. sp is
	// the cfg.Spend of a nested binder, else &spend.
	spend AliasSpend
	// spendp is the heap copy of spend that nested binders charge; it is made when
	// the first hook runs and dropped with the document. The budget of a call must
	// not live in this binder, which is pooled and reused by later calls.
	spendp *AliasSpend
	// priorNodes is the nodes of the documents before this one, while Counting.
	priorNodes int
	// fileNodes and fileBytes are the counts of the call at which they are next
	// held against the bounds on the whole file.
	fileNodes, fileBytes int
	// hookCache is the Cache of the NodeRefs handed out in this document.
	hookCache any
	// jsonBuf is scratch for the JSON text handed to a json.Unmarshaler.
	jsonBuf []byte
	// jsonNums makes the generic form keep the text of plain JSON numbers (see
	// jsonNum) while a value is read for a json.Unmarshaler.
	jsonNums bool
	// hooks counts the nodes handed to hooks over the life of the Binder.
	hooks int

	started bool
	inDoc   bool

	// sets are keySets given back by finished struct mappings; skipFrames and
	// idbuf are scratch for skipChecked.
	sets       []*keySet
	kev        parse.Event
	skipFrames []skipFrame
	skipArena  []byte // keys of the open mappings of skipFrames, back to back
	skipEnds   []int  // end of each key in skipArena
	idbuf      []byte

	// keyAlias is the offset of the alias nextKey followed to reach the key it
	// returned, or -1 when the key was written out.
	keyAlias int

	// DialectV3: type errors collected so far in this document, and whether the
	// document root has been handed out yet (a node hook needs to know).
	terrs    []*Error
	rootSeen bool
	docStart parse.Event
	tdepth   int // typed recursion depth

	// Generic-value scratch.
	vals   []any
	pairs  []pair
	frames []anyFrame
	intern map[string]string
}

// New returns a Binder with configuration cfg.
func New(cfg Config) *Binder { return &Binder{cfg: cfg} }

// Reset points b at a new input and clears all per-stream state, keeping
// buffers.
func (b *Binder) Reset(in Input, cfg Config) {
	b.lazy, _ = in.(anchorSource)
	b.in, b.src, b.cfg = in, in.Source(), cfg
	b.started, b.inDoc = false, false
	if b.aliasState {
		b.resetAliasState()
	}
	b.resetDoc()
}

// Count makes the documents read from here part of the file owner: they come
// after prior nodes of earlier documents.
func (b *Binder) Count(owner FileOwner, prior int) {
	b.cfg.File, b.cfg.Owner, b.cfg.Counting, b.priorNodes = nil, owner, true, prior
	b.fileNodes, b.fileBytes = 0, 0
}

// OwnNodes is the number of nodes the current document has held so far.
func (b *Binder) OwnNodes() int { return b.own }

// fileDoc returns the record of the document being read in the counts of its
// file, or nil when this call is all there is to count.
func (b *Binder) fileDoc() *Doc {
	if b.cfg.File == nil && b.cfg.Owner != nil {
		b.cfg.File = b.cfg.Owner.DocCount()
	}
	return b.cfg.File
}

// The bounds on the whole file are shared, and taking them costs a lock, so a
// call holds its counts against them only every so many nodes or bytes, and once
// more when it ends (see Flush). Each document's own bounds are checked at every
// charge. A read can therefore go past the bound on the file by less than one
// block before it is refused.
const (
	fileBlockNodes = 64
	fileBlockBytes = 4 << 10
)

// fileDue reports whether the counts of the call have reached a block's end.
func (b *Binder) fileDue(sp *AliasSpend) bool {
	return b.cfg.PerFile && (sp.Nodes >= b.fileNodes || sp.Bytes >= b.fileBytes)
}

// chargeFile holds what this call has counted so far against the bounds on the
// whole file. what names the bytes in the error.
func (b *Binder) chargeFile(off int, what string) error {
	d := b.fileDoc()
	if d == nil {
		// There is no file to count for; do not ask again.
		b.fileNodes, b.fileBytes = math.MaxInt, math.MaxInt
		return nil
	}
	var given int
	if b.cfg.Counting {
		given = b.priorNodes + b.own
	} else {
		given = int(d.File().GivenNodes.Load())
	}
	sp := b.spender()
	field, max := d.Read(sp.Nodes, sp.Bytes, b.cfg.FileLimits(), given)
	switch field {
	case "":
		b.fileNodes = sp.Nodes + min(fileBlockNodes, math.MaxInt-sp.Nodes)
		b.fileBytes = sp.Bytes + min(fileBlockBytes, math.MaxInt-sp.Bytes)
		return nil
	case "MaxAliasNodes":
		what = "alias expansion nodes"
	}
	return b.limit(field, WholeFile+what, max, off)
}

// Flush holds what the call has counted since the last block against the bounds
// on the whole file. Call it when a read ends, however it ends.
func (b *Binder) Flush() error {
	if !b.cfg.PerFile {
		return nil
	}
	if sp := b.spender(); sp.Nodes == 0 && sp.Bytes == 0 {
		return nil
	}
	return b.chargeFile(b.docStart.Start, aliasBytes)
}

// WholeFile starts the name of a bound that covers all documents of a file.
const WholeFile = "whole-file "

// Hooks returns how many nodes have been handed to node hooks. A caller that
// reuses the source bytes compares it before and after a decode: a hook may have
// kept a node that points into them.
func (b *Binder) Hooks() int { return b.hooks }

// Release drops the input so a pooled Binder does not keep the source alive.
func (b *Binder) Release() {
	b.in, b.src = nil, nil
	b.cfg.File, b.cfg.Owner, b.cfg.FileBounds = nil, nil, nil
	clear(b.vals[:cap(b.vals)])
	b.vals = b.vals[:0]
	clear(b.pairs[:cap(b.pairs)])
	b.pairs = b.pairs[:0]
	for i := range b.frames[:cap(b.frames)] {
		b.frames[:cap(b.frames)][i] = anyFrame{}
	}
	b.frames = b.frames[:0]
	// The JSON text of a value may be large or private; a pooled binder keeps
	// neither a big buffer nor the old bytes.
	if b.jsonBuf != nil {
		b.releaseJSON()
	}
	// The key sets hold keys of the document just read.
	clear(b.sets)
	b.sets = b.sets[:0]
	if cap(b.skipFrames) > 0 {
		clear(b.skipFrames[:cap(b.skipFrames)])
		b.skipFrames = b.skipFrames[:0]
	}
	b.skipArena, b.skipEnds = b.skipArena[:0], b.skipEnds[:0]
	if cap(b.skipArena) > 64<<10 || cap(b.skipEnds) > 4<<10 {
		b.skipArena, b.skipEnds = nil, nil
	}
	if len(b.intern) > 1024 {
		clear(b.intern)
	}
}

func (b *Binder) resetDoc() {
	b.log = b.log[:0]
	clear(b.anchors)
	b.open = b.open[:0]
	b.depth = 0
	b.seq = 0
	b.replays = b.replays[:0]
	b.own = 0
	b.hookCache = nil
	b.spend = AliasSpend{}
	b.fileNodes, b.fileBytes = 0, 0
	b.spendp = nil
	b.tdepth = 0
	b.terrs, b.rootSeen = b.terrs[:0], false
}

// Collected returns the type errors that DialectV3 collected while decoding the
// current document. The slice is valid until the next document.
func (b *Binder) Collected() []*Error { return b.terrs }

func (b *Binder) limit(field, what string, max int, off int) error {
	return &Error{Kind: KindLimit, Offset: off, Limit: field, What: what, Max: max, Msg: what + " limit of " + strconv.Itoa(max) + " exceeded"}
}

// numLimit refuses to convert a scalar to a number when it has more digits than
// the limit allows. Only conversions that cost more than a few operations per
// digit are checked: an integer too wide for 64 bits (it is rebuilt as a
// big.Int) and a float. A scalar read as a string never comes here.
func (b *Binder) numLimit(r *resolve.Result, text []byte, off int) error {
	max := b.cfg.MaxNumberDigits
	if max <= 0 || len(text) <= max {
		return nil
	}
	switch r.Kind {
	case resolve.Int:
		if r.W != resolve.Wide || len(r.Digits) <= max {
			return nil
		}
	case resolve.Float:
	default:
		return nil
	}
	return b.limit("MaxNumberDigits", "number digits", max, off)
}

func (b *Binder) syntax(off int, cat, msg string) error {
	return &Error{Kind: KindSyntax, Offset: off, Category: cat, Msg: msg}
}

// NextDocument advances to the next document. It reports false at the end of the
// stream. After it returns true, call Decode to read the document.
func (b *Binder) NextDocument() (bool, error) {
	if b.inDoc {
		if err := b.finishDocument(); err != nil {
			return false, err
		}
	}
	if !b.started {
		ev, err := b.in.Next()
		if err != nil {
			return false, err
		}
		if ev.Kind != parse.StreamStart {
			return false, b.syntax(ev.Start, "syntax", "stream does not start")
		}
		b.started = true
	}
	ev, err := b.in.Next()
	if err != nil {
		if err == io.EOF {
			return false, nil
		}
		return false, err
	}
	switch ev.Kind {
	case parse.StreamEnd:
		return false, nil
	case parse.DocumentStart:
		if b.aliasState {
			b.resetAliasState()
		}
		b.resetDoc()
		b.inDoc = true
		b.docStart = ev
		return true, nil
	}
	return false, b.syntax(ev.Start, "syntax", "unexpected "+ev.Kind.String())
}

// finishDocument consumes events up to the end of the current document. It is
// used when a caller abandons a document early.
func (b *Binder) finishDocument() error {
	for {
		ev, err := b.in.Next()
		if err != nil {
			return err
		}
		if ev.Kind == parse.DocumentEnd {
			b.inDoc = false
			return nil
		}
	}
}

// Decode reads the root node of the current document into v, which must be
// settable (the element of a non-nil pointer).
func (b *Binder) Decode(v reflect.Value) error {
	ev, err := b.next()
	if err != nil {
		return err
	}
	if err := b.value(v, &ev); err != nil {
		b.inDoc = false
		if resumable(err) {
			// The value was read whole, so the rest of the document can still be
			// checked. A syntax or limit error after it is the one to report: the
			// document is not valid, whatever the target is.
			if eerr := b.endDocument(); eerr != nil {
				return eerr
			}
		}
		return err
	}
	return b.endDocument()
}

// DecodeAny reads the root node of the current document as a generic value.
func (b *Binder) DecodeAny() (any, error) {
	ev, err := b.next()
	if err != nil {
		return nil, err
	}
	v, err := b.generic(&ev)
	if err != nil {
		b.inDoc = false
		return nil, err
	}
	return v, b.endDocument()
}

func (b *Binder) endDocument() error {
	ev, err := b.next()
	if err != nil {
		b.inDoc = false
		return err
	}
	if ev.Kind != parse.DocumentEnd {
		b.inDoc = false
		return b.syntax(ev.Start, "syntax", "unexpected "+ev.Kind.String()+" after the document root")
	}
	b.inDoc = false
	return nil
}

// checkScalar holds a scalar to the bound on its size.
func (b *Binder) checkScalar(ev *parse.Event) error {
	if max := b.cfg.MaxScalarBytes; max > 0 && ev.Kind == parse.Scalar && ev.End-ev.Start > max {
		return b.limit("MaxScalarBytes", "scalar size", max, ev.Start)
	}
	return nil
}

// next returns the next event: from the innermost alias replay if one is
// running, else from the input.
func (b *Binder) next() (parse.Event, error) {
	// Replaying is kept out of this function: it is on the path of every event,
	// and most documents have no alias.
	for len(b.replays) > 0 {
		if r := &b.replays[len(b.replays)-1]; r.pos < r.end {
			return b.nextReplayed(r)
		}
		b.replays = b.replays[:len(b.replays)-1]
	}
	ev, err := b.in.Next()
	if err != nil {
		return ev, err
	}
	if b.lazy != nil {
		b.src = b.in.Source()
	}
	if err := b.track(&ev); err != nil {
		return ev, err
	}
	// A binder nested in a hook reads again what the read around it has counted,
	// so only what it replays for an alias adds to the count.
	if ev.TagEnd > ev.TagStart && b.cfg.Spend == nil {
		if err := b.chargeTag(ev.TagStart, ev.TagEnd); err != nil {
			return ev, err
		}
	}
	return ev, nil
}

// nextReplayed returns the next event of the replay r, which has one.
func (b *Binder) nextReplayed(r *replay) (parse.Event, error) {
	r.pos++
	if r.from != nil {
		return b.borrowed(r.from, r.pos-1)
	}
	return b.replayed(r.pos-1, r.counted)
}

// chargeTag counts a tag under a declared handle against the alias byte bound,
// with what aliases use, before the tag is built.
func (b *Binder) chargeTag(start, end int) error {
	n := b.in.TagLen(start, end, 0)
	if n == 0 {
		return nil
	}
	sp := b.spender()
	sp.Bytes += min(n, math.MaxInt-sp.Bytes)
	if b.fileDue(sp) {
		if err := b.chargeFile(start, tagBytes); err != nil {
			err.(*Error).Category = TagText
			return err
		}
	}
	if max := b.maxAliasBytes(); max > 0 && sp.Bytes > max {
		err := b.limit("MaxAliasBytes", tagBytes, max, start)
		err.(*Error).Category = TagText
		return err
	}
	return nil
}

const tagBytes = "written-out tag bytes"

// TagText is the Category of the limit error for a tag that went over the alias
// byte bound; its Offset is that of the tag.
const TagText = "tag-text"

// charge counts one node and n scalar bytes against the alias budget.
func (b *Binder) charge(n, off int) error {
	sp := b.spender()
	sp.Nodes++
	sp.Bytes += min(n, math.MaxInt-sp.Bytes)
	// The file first: for a single document both bounds are the same, and the
	// error should say that the bound covers the file.
	if b.fileDue(sp) {
		if err := b.chargeFile(off, aliasBytes); err != nil {
			return err
		}
	}
	own := b.own
	if b.cfg.Spend != nil {
		own = sp.Own
	}
	if max := b.cfg.MaxAliasNodes; max > 0 {
		if r := b.cfg.AliasRatio; r > 0 && !b.cfg.ExactNodes && r*own > max {
			max = r * own
		}
		if sp.Nodes > max {
			return b.limit("MaxAliasNodes", "alias expansion nodes", max, off)
		}
	}
	return b.overBytes(off)
}

// chargeBytes counts n bytes, and no node, against the alias budget.
func (b *Binder) chargeBytes(n, off int) error {
	sp := b.spender()
	sp.Bytes += min(n, math.MaxInt-sp.Bytes)
	if b.fileDue(sp) {
		if err := b.chargeFile(off, aliasBytes); err != nil {
			return err
		}
	}
	return b.overBytes(off)
}

const aliasBytes = "alias expansion bytes"

func (b *Binder) overBytes(off int) error {
	if max := b.maxAliasBytes(); max > 0 && b.spender().Bytes > max {
		return b.limit("MaxAliasBytes", aliasBytes, max, off)
	}
	return nil
}

// maxAliasBytes is the alias byte bound for this input; zero means none.
func (b *Binder) maxAliasBytes() int {
	max := b.cfg.MaxAliasBytes
	if r := b.cfg.AliasRatio; max > 0 && r > 0 && !b.cfg.ExactBytes && r*b.cfg.InputBytes > max {
		max = r * b.cfg.InputBytes
	}
	return max
}

// track watches a live event: it counts nodes, applies the scalar-size limit and
// records the events of anchored nodes. Events outside every anchored node are
// not recorded, so a document without anchors pays only the counters.
//
// A recorded Alias event is resolved when it is read: AnchorStart and AnchorEnd
// then hold the recorded range of its target instead of a source span (an
// alias never has an anchor of its own), so a later redefinition of the name
// cannot change what a replay means.
func (b *Binder) track(ev *parse.Event) error {
	switch ev.Kind {
	case parse.Scalar:
		b.own++
		// checkScalar, written out: as a call it does not inline, and this runs for
		// every scalar.
		if max := b.cfg.MaxScalarBytes; max > 0 && ev.End-ev.Start > max {
			return b.limit("MaxScalarBytes", "scalar size", max, ev.Start)
		}
		if ev.AnchorEnd > ev.AnchorStart {
			start := b.recorded()
			b.record(ev)
			b.seq++
			b.setAnchor(string(b.src[ev.AnchorStart:ev.AnchorEnd]), start, start+1, b.seq)
		} else if len(b.open) > 0 {
			b.record(ev)
		}
	case parse.SequenceStart, parse.MappingStart:
		b.own++
		if ev.AnchorEnd > ev.AnchorStart {
			b.open = append(b.open, openAnchor{string(b.src[ev.AnchorStart:ev.AnchorEnd]), b.recorded(), b.depth, b.seq + 1})
			b.seq++
		}
		if len(b.open) > 0 {
			b.record(ev)
		}
		b.depth++
	case parse.SequenceEnd, parse.MappingEnd:
		b.depth--
		if n := len(b.open); n > 0 {
			b.record(ev)
			if top := b.open[n-1]; top.depth == b.depth {
				b.setAnchor(top.name, top.start, b.recorded(), top.seq)
				b.open = b.open[:n-1]
			}
		}
	case parse.Alias:
		b.own++
		name := b.src[ev.Start+1 : ev.End]
		r, ok := b.anchors[string(name)]
		if !ok && b.outer != nil {
			if t, found := b.outer.lookup(name, b.src, ev.Start); found {
				r, ok = anchorDef{logRange: b.refer(t)}, true
			}
		}
		if !ok && b.lazy != nil {
			if err := b.fetch(name); err != nil {
				return err
			}
			name = b.src[ev.Start+1 : ev.End]
			r, ok = b.anchors[string(name)]
		}
		// The alias names the latest definition written before it. That is a node
		// that contains the alias when an open anchor of the name is newer than
		// every finished one.
		for i := len(b.open) - 1; i >= 0; i-- {
			if b.open[i].name == string(name) {
				if !ok || b.open[i].seq > r.seq {
					return b.syntax(ev.Start, "syntax", "alias *"+string(name)+" refers to a node that contains it")
				}
				break
			}
		}
		if !ok {
			return b.syntax(ev.Start, "syntax", "undefined alias *"+string(name))
		}
		ev.AnchorStart, ev.AnchorEnd = r.start, r.end
		if len(b.open) > 0 {
			b.record(ev)
		}
	}
	return nil
}

// fetch defines the node that the alias of this name refers to, which a lazy
// input left out when it was passed by.
func (b *Binder) fetch(name []byte) error {
	evs, err := b.lazy.Anchored(name, func(n []byte) bool {
		_, ok := b.anchors[string(n)]
		return ok
	})
	if err != nil {
		return err
	}
	b.src = b.in.Source()
	// What is still being recorded would take the fetched events for its own, so
	// it is given up: the input gives it again if an alias asks for it.
	b.open = b.open[:0]
	for _, e := range evs {
		if err := b.Predefine(e); err != nil {
			return err
		}
	}
	return nil
}

// skipGiven passes by the node that starts with ev, which a hook has been given
// as it is. A lazy input does not make its events at all.
func (b *Binder) skipGiven(ev *parse.Event) error {
	if s, ok := b.in.(skipper); ok && len(b.replays) == 0 && (ev.Kind == parse.SequenceStart || ev.Kind == parse.MappingStart) {
		s.SkipNode()
		// A recording that this node is part of is not complete any more.
		b.open = b.open[:0]
	}
	return b.skip(ev)
}

func (b *Binder) setAnchor(name string, start, end, seq int) {
	if b.anchors == nil {
		b.anchors = map[string]anchorDef{}
	}
	if old, ok := b.anchors[name]; ok && old.seq > seq {
		return // an anchor written inside this node redefined the name
	}
	b.anchors[name] = anchorDef{logRange{start, end}, seq}
}

// skip consumes the rest of the node that starts with ev. Aliases are not
// expanded.
func (b *Binder) skip(ev *parse.Event) error {
	if ev.Kind != parse.SequenceStart && ev.Kind != parse.MappingStart {
		return nil
	}
	for depth := 1; depth > 0; {
		e, err := b.next()
		if err != nil {
			return err
		}
		switch e.Kind {
		case parse.SequenceStart, parse.MappingStart:
			depth++
		case parse.SequenceEnd, parse.MappingEnd:
			depth--
		}
	}
	return nil
}

func (b *Binder) checkDepth(d, off int) error {
	if max := b.cfg.MaxDepth; max > 0 && d > max {
		return b.limit("MaxDepth", "depth", max, off)
	}
	return nil
}

// scalar returns the value bytes of a scalar event. The result may point into
// the source or into b's scratch buffer: it is valid until the next call.
func (b *Binder) scalar(ev *parse.Event) ([]byte, error) {
	s := b.src[ev.Start:ev.End]
	switch ev.Style {
	case scan.Plain:
		if noBreak(s) {
			return s, nil
		}
	case scan.SingleQuoted:
		if len(s) >= 2 && noBreakQuote(s[1:len(s)-1], '\'') {
			return s[1 : len(s)-1], nil
		}
	case scan.DoubleQuoted:
		if len(s) >= 2 && noBreakQuote(s[1:len(s)-1], '\\') {
			return s[1 : len(s)-1], nil
		}
	}
	var err error
	b.buf, err = b.in.AppendScalar(b.buf[:0], ev)
	if err != nil {
		return nil, err
	}
	return b.buf, nil
}

func noBreak(s []byte) bool {
	for _, c := range s {
		if c == '\n' || c == '\r' {
			return false
		}
	}
	return true
}

// noBreakQuote reports that s has no line break and no byte c, so a quoted
// scalar's body is its value as written.
func noBreakQuote(s []byte, c byte) bool {
	for _, x := range s {
		if x == '\n' || x == '\r' || x == c {
			return false
		}
	}
	return true
}

// Tag classes of an explicit tag.
type tagClass uint8

const (
	tagNone tagClass = iota
	tagStr
	tagInt
	tagFloat
	tagBool
	tagNull
	tagBinary
	tagMap
	tagSeq
	tagSet
	tagOmap
	tagTimestamp
	tagNonSpecific // "!"
	tagOther       // not resolved by the schema: kept as the untagged value
)

const yamlPrefix = "tag:yaml.org,2002:"

func (b *Binder) tagOf(ev *parse.Event) (tagClass, error) {
	if !ev.HasTag() {
		return tagNone, nil
	}
	tb, err := b.in.AppendTag(nil, ev)
	if err != nil {
		return tagNone, err
	}
	t := string(tb)
	switch t {
	case "!":
		return tagNonSpecific, nil
	case yamlPrefix + "str":
		return tagStr, nil
	case yamlPrefix + "int":
		return tagInt, nil
	case yamlPrefix + "float":
		return tagFloat, nil
	case yamlPrefix + "bool":
		return tagBool, nil
	case yamlPrefix + "null":
		return tagNull, nil
	case yamlPrefix + "binary":
		return tagBinary, nil
	case yamlPrefix + "map":
		return tagMap, nil
	case yamlPrefix + "seq":
		return tagSeq, nil
	case yamlPrefix + "set":
		return tagSet, nil
	case yamlPrefix + "omap":
		return tagOmap, nil
	case yamlPrefix + "timestamp":
		return tagTimestamp, nil
	}
	return tagOther, nil
}

// classify resolves the text of a scalar for a given tag class. ok is false when
// a tag demands a form the text does not have.
func classify(text []byte, style scan.Style, tag tagClass) (r resolve.Result, ok bool) {
	switch tag {
	case tagNone, tagNonSpecific, tagOther, tagTimestamp:
		if style == scan.Plain && tag != tagNonSpecific {
			return resolve.Core(text), true
		}
		return resolve.Result{Kind: resolve.String}, true
	case tagStr, tagBinary:
		return resolve.Result{Kind: resolve.String}, true
	case tagNull:
		r = resolve.Core(text)
		return r, r.Kind == resolve.Null
	case tagBool:
		r = resolve.Core(text)
		return r, r.Kind == resolve.Bool
	case tagInt:
		r = resolve.Core(text)
		return r, r.Kind == resolve.Int
	case tagFloat:
		r = resolve.Core(text)
		return r, r.Kind == resolve.Float || r.Kind == resolve.Int
	}
	return resolve.Result{Kind: resolve.String}, true
}

// spender returns the counters alias expansion is charged to: the binder's own,
// or those of the call it is nested in.
func (b *Binder) spender() *AliasSpend {
	if b.cfg.Spend != nil {
		return b.cfg.Spend
	}
	if b.spendp != nil {
		return b.spendp
	}
	return &b.spend
}

// nestedConfig returns the configuration for a binder that a hook starts: the
// same rules, charging the same alias budget as b.
func (b *Binder) nestedConfig() Config {
	cfg := b.cfg
	if cfg.Spend == nil {
		if b.spendp == nil {
			sp := b.spend
			sp.Own = b.own
			b.spendp = &sp
		}
		cfg.Spend = b.spendp
	}
	if cfg.PerFile {
		// What the hook keeps or decodes belongs to the same file, which by now
		// has given this document's nodes too.
		if d := b.fileDoc(); d != nil && cfg.Counting {
			d.File().GivenNodes.Store(int64(b.priorNodes + b.own))
		}
		cfg.File, cfg.Owner, cfg.Counting = b.cfg.File, nil, false
	}
	return cfg
}

// releaseJSON drops the JSON scratch buffer if it is big, else wipes it.
func (b *Binder) releaseJSON() {
	if cap(b.jsonBuf) > 64<<10 {
		b.jsonBuf = nil
		return
	}
	clear(b.jsonBuf[:cap(b.jsonBuf)])
	b.jsonBuf = b.jsonBuf[:0]
}

var (
	anyType    = reflect.TypeFor[any]()
	anyMapType = reflect.TypeFor[map[any]any]()
)
