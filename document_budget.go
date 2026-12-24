package oneyaml

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	"oneyaml.dev/go/internal/bind"
	"oneyaml.dev/go/internal/cst"
	"oneyaml.dev/go/internal/edit"
	"oneyaml.dev/go/internal/parse"
	"oneyaml.dev/go/internal/patch"
	"oneyaml.dev/go/internal/scan"
)

// ErrUndefinedAlias means a value to be written holds an alias whose anchor is not
// in the document it was read from, so there is nothing to write in its place.
var ErrUndefinedAlias = errors.New("oneyaml: alias has no anchor in its document")

// aliasBounds returns the bounds on the nodes and scalar bytes that writing
// aliases out may produce for a document of ownNodes nodes and ownBytes bytes: the
// limits, raised to the configured multiple of the document's own size, as the
// decoder does. A zero bound is none; the node bound then falls back to a fixed
// cap inside the patch package, so a self-referencing anchor cannot loop forever.
func (c *config) aliasBounds(ownNodes, ownBytes int) (nodes, bytes int) {
	nodes, bytes = c.limits.MaxAliasNodes, c.limits.MaxAliasBytes
	if r := int(c.aliasRatio); r > 0 {
		if nodes > 0 && !c.exactNodes && r*ownNodes > nodes {
			nodes = r * ownNodes
		}
		if bytes > 0 && !c.exactBytes && r*ownBytes > bytes {
			bytes = r * ownBytes
		}
	}
	return nodes, bytes
}

// docCount returns the record of document doc in the alias counts of the
// stream, making the counts on first use. The stream has given what Parse read
// and, once it is that much larger, what the program wrote into it. Copies that
// patches and edits make never raise the figures, and a shorter stream takes
// nothing back. It returns nil for a file of one document, where there is
// nothing to share. The stream behind the Node of a hook has the record the read
// that made the Node gave it, if any.
func (s *docStream) docCount(doc int) *bind.Doc {
	if !s.parsed {
		return s.dec.count
	}
	if len(s.tree.Docs) < 2 {
		return nil
	}
	f := s.file.Load()
	if f == nil {
		f = bind.NewShared(len(s.tree.Docs))
		f.GivenNodes.Store(int64(s.parsedNodes))
		f.GivenBytes.Store(int64(s.parsedBytes))
		s.file.CompareAndSwap(nil, f)
		f = s.file.Load()
	}
	// No more than the stream holds now, so that values written over one another
	// do not add up.
	f.Grow(min(len(s.tree.Nodes), addSat(int(s.parsedNodes), int(s.writtenNodes))),
		min(len(s.src), addSat(int(s.parsedBytes), int(s.writtenBytes))))
	if doc < 0 || doc >= len(f.Docs) {
		return nil
	}
	return &f.Docs[doc]
}

// chargeFile holds what one patch or copy of document doc has counted so far,
// all told, against the bounds cfg puts on the whole file. what names the bytes.
func (s *docStream) chargeFile(doc int, cfg *config, nodes, n int, what, path string) *LimitError {
	if !cfg.limits.perFile {
		return nil
	}
	d := s.docCount(doc)
	if d == nil {
		return nil
	}
	l := bind.FileLimits{Nodes: cfg.limits.MaxAliasNodes, Bytes: cfg.limits.MaxAliasBytes, Ratio: int(cfg.aliasRatio),
		ExactNodes: cfg.exactNodes, ExactBytes: cfg.exactBytes}
	field, max := d.Charge(nodes, n, l, int(d.File().GivenNodes.Load()))
	switch field {
	case "":
		return nil
	case "MaxAliasNodes":
		what = "alias expansion nodes"
	}
	return limitErr(Limit(field), bind.WholeFile+what, max, path)
}

// ownNode reports whether v is a Node of this stream: writing it copies from the
// file, so it is not something the program has written.
func (s *docStream) ownNode(v any) bool {
	switch x := v.(type) {
	case Node:
		return x.s == s
	case *Node:
		return x != nil && x.s == s
	}
	return false
}

// wrote adds a value the program has written into the stream to what the
// limits on the whole file are raised from: its nodes and the text of its
// scalars and tags.
func (s *docStream) wrote(v *edit.Value) {
	var buf [8]*edit.Value
	nodes, n := int(s.writtenNodes), int(s.writtenBytes)
	for stack := append(buf[:0], v); len(stack) > 0; {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		nodes = addSat(nodes, 1)
		n = addSat(n, len(x.Text)+len(x.Tag))
		for i := range x.Items {
			stack = append(stack, &x.Items[i])
		}
	}
	s.writtenNodes, s.writtenBytes = int32(min(nodes, math.MaxInt32)), int32(min(n, math.MaxInt32))
}

// countState is what the limits on the whole file had recorded before a patch of
// one document, to go back to when the patch is refused.
type countState struct {
	at                         bind.DocState
	writtenNodes, writtenBytes int32
}

func (s *docStream) saveCount(doc int) countState {
	st := countState{at: bind.DocState{GivenNodes: int64(s.parsedNodes), GivenBytes: int64(s.parsedBytes)},
		writtenNodes: s.writtenNodes, writtenBytes: s.writtenBytes}
	if f := s.file.Load(); f != nil && doc >= 0 && doc < len(f.Docs) {
		st.at = f.Docs[doc].State()
	}
	return st
}

func (s *docStream) restoreCount(doc int, st countState) {
	s.writtenNodes, s.writtenBytes = st.writtenNodes, st.writtenBytes
	if f := s.file.Load(); f != nil && doc >= 0 && doc < len(f.Docs) {
		f.Docs[doc].Restore(st.at)
	}
}

// tagTextBound names the bound on written-out tags under c.
func (c *config) tagTextBound(what string) string {
	if c.limits.perFile {
		return bind.WholeFile + what
	}
	return what
}

// checkTagText holds the written-out tags of a whole text to the alias byte
// bound, before any of them is built: a Document hands them out on request, so
// there is no later point at which to refuse.
func (c *config) checkTagText(tagText int, t *cst.Tree, src []byte, maxDepth int) error {
	_, max := c.aliasBounds(len(t.Nodes), len(src))
	if max <= 0 || tagText <= max {
		return nil
	}
	// Read again, only now, to name the tag that went over.
	p := parse.New(src, maxDepth)
	sum := 0
	for {
		ev, err := p.Next()
		if err != nil {
			return limitErr(LimitMaxAliasBytes, c.tagTextBound(tagTextWhat), max, "")
		}
		if n := p.TagLen(ev.TagStart, ev.TagEnd, 0); n > max-sum {
			return limitErr(LimitMaxAliasBytes, c.tagTextBound(tagTextAt(src, ev.TagStart, 0)), max, "")
		} else {
			sum += n
		}
	}
}

const tagTextWhat = "written-out tag bytes"

// checkAddedTags holds the tags an edit is about to write to the alias byte
// bound, so that the edited document can be read back under the same options.
// The tags a value keeps are all "!!name", so only a document that declares its
// own prefix for "!!" writes them out longer than they are.
func (s *docStream) checkAddedTags(doc int, ptr string, v *edit.Value) *LimitError {
	tags, names := v.SecondaryTags()
	if tags == 0 || doc < 0 || doc >= len(s.tree.Docs) {
		return nil
	}
	s.tree.Settle()
	prefix := edit.SecondaryPrefix(&s.tree, s.src, s.tree.Docs[doc].Root)
	_, max := s.cfg.aliasBounds(len(s.tree.Nodes), len(s.src))
	if prefix == nil || max <= 0 {
		return nil
	}
	add := addSat(mulSat(tags, len(prefix)), names) - s.tagLeaving
	// tagText is at least what the stream holds: a removal does not lower it. It
	// is counted again from the text only when the bound seems to be reached.
	if s.tagText == 0 || add > max-s.tagText {
		s.tagText = writtenTags(s.src)
		if s.ed != nil {
			s.ed.work.bytes += len(s.src)
		}
	}
	if add > 0 && add > max-s.tagText {
		return limitErr(LimitMaxAliasBytes, s.cfg.tagTextBound(tagTextWhat), max, ptr)
	}
	s.tagText += add
	return nil
}

// writtenTags is the written-out length of the tags under declared %TAG handles
// in src.
func writtenTags(src []byte) int {
	p := parse.New(src, -1)
	for {
		if _, err := p.Next(); err != nil {
			return p.Written()
		}
	}
}

// declaredTagText is the written-out length of the tags under declared handles on
// node n of document doc and on the nodes below it.
func (s *docStream) declaredTagText(c *edit.Ctx, doc int, n int32) int {
	s.tree.Settle()
	if edit.SecondaryPrefix(&s.tree, s.src, s.tree.Docs[doc].Root) == nil {
		return 0
	}
	p, from, err := s.tagParser(doc)
	if err != nil {
		return 0
	}
	total := 0
	for i, last := n, c.LastDescendant(n); i <= last; i++ {
		if pr := s.tree.PropOf(i); pr != nil && pr.HasTag() {
			total += p.TagLen(int(pr.TagStart)-from, int(pr.TagEnd)-from, 0)
		}
	}
	return total
}

// tagTextAt names the bound and the position of the tag at src[off:] that went
// over it. lineBase is the number of lines that came before src.
func tagTextAt(src []byte, off, lineBase int) string {
	e := scan.NewError(src, off, scan.Syntax, "")
	return tagTextWhat + " (line " + strconv.Itoa(e.Line+lineBase) + ", column " + strconv.Itoa(e.Column) + ")"
}

// copier returns the settings for writing out values read from the stream s, at
// the bounds cfg gives for a document of s's size.
func (s *docStream) copier(cfg *config) patch.Copy {
	n, b := cfg.aliasBounds(len(s.tree.Nodes), len(s.src))
	return patch.Copy{MaxNodes: n, MaxBytes: b}
}

// aliasError turns the errors of writing a value out into the public ones; other
// errors pass through. path names where the value was read.
func aliasError(err error, path string) error {
	if err == nil {
		return nil
	}
	var be *patch.BudgetError
	if errors.As(err, &be) {
		l := LimitMaxAliasNodes
		if be.What == "bytes" {
			l = LimitMaxAliasBytes
		}
		return limitErr(l, "alias expansion "+be.What, be.Max, path)
	}
	var ua *patch.UndefinedAliasError
	if errors.As(err, &ua) {
		return fmt.Errorf("%w: *%s", ErrUndefinedAlias, ua.Name)
	}
	return err
}

// patchWork guards the time one patch may spend: the text its edits parse again.
// Edits that touch a small region read little; an edit that re-reads the whole
// document costs its size, and a patch of many of them costs the square of it.
type patchWork struct {
	s     *docStream
	start editWork
	max   int // 0: unbounded
}

// newPatchWork starts counting for a patch whose text is patchLen bytes.
func (s *docStream) newPatchWork(patchLen int) patchWork {
	w := patchWork{s: s, start: s.es().work}
	w.max = workBound(s.cfg.limits.MaxPatchWorkRatio, len(s.src), patchLen)
	return w
}

// workBound returns the work a patch may cost: ratio times the size of the
// document and the patch, and 16 MiB more. It is 0 (no bound) when the ratio is
// off. A bound that does not fit in an int is held at the largest int, which the
// saturating cost can still reach.
func workBound(ratio, srcLen, patchLen int) int {
	return int(workBoundIn(uint64(math.MaxInt), ratio, srcLen, patchLen))
}

// workBoundIn is workBound for an int that holds at most maxInt, so that the
// arithmetic of a 32-bit build can be tested on any host.
func workBoundIn(maxInt uint64, ratio, srcLen, patchLen int) uint64 {
	if ratio <= 0 {
		return 0
	}
	const floor = 16 << 20
	size := uint64(srcLen) + uint64(patchLen)
	if size > maxInt/uint64(ratio) || uint64(ratio)*size > maxInt-floor {
		return maxInt
	}
	return uint64(ratio)*size + floor
}

// addSat adds non-negative a and b, stopping at the largest int.
func addSat(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// mulSat multiplies non-negative a and b, stopping at the largest int.
func mulSat(a, b int) int {
	if a != 0 && b > math.MaxInt/a {
		return math.MaxInt
	}
	return a * b
}

// check fails once the edits so far have cost more than the bound allows. The
// cost is the text parsed, with a node counting for eight bytes, and for each edit
// made through a region what it moves: a unit per node after the edited run and
// an eighth of a unit per byte of text after it, since closing the gap an edit
// leaves moves both. An append at the end of a collection moves none.
func (w *patchWork) check(path string) error {
	if w.max == 0 {
		return nil
	}
	if cost := w.cost(); cost >= w.max {
		return limitErr(LimitMaxPatchWorkRatio, "patch work", w.max, path)
	}
	return nil
}

// cost is the work done since the patch began; it stops at the largest int
// instead of wrapping.
func (w *patchWork) cost() int {
	cur := w.s.es().work
	c := cur.bytes - w.start.bytes
	c = addSat(c, mulSat(cur.nodes-w.start.nodes, 8))
	c = addSat(c, cur.shifted-w.start.shifted)
	return addSat(c, (cur.moved-w.start.moved)/8)
}

// patchTextShare is the part of MaxInputBytes that the text of one patch may use.
// A patch is read into a list of operations, and in practice that costs some 30
// times its text, where a document costs at most 8 times; an eighth keeps a patch
// no heavier than a document of the largest size the limit allows.
const patchTextShare = 8

// patchTextFloor is the patch text that is always allowed, up to the limit
// itself, so that a small MaxInputBytes does not leave room for no patch at all.
const patchTextFloor = 64 << 10

// patchTextMax returns the longest patch text that an input limit of m allows.
func patchTextMax(m int) int {
	return min(m, max(m/patchTextShare, patchTextFloor))
}

// checkPatchSize refuses a patch text longer than its share of the input limit.
func (s *docStream) checkPatchSize(n int) error {
	if m := s.cfg.limits.MaxInputBytes; m > 0 && n > patchTextMax(m) {
		return limitErr(LimitMaxInputBytes, "patch size", patchTextMax(m), "")
	}
	return nil
}

// maxStreamBytes is the longest text a Document holds: node offsets are 32-bit,
// and Parse refuses more.
const maxStreamBytes = math.MaxInt32 - 1

// checkEditSize refuses an edit whose replacements would leave the text longer
// than MaxInputBytes, measured in the bytes the Document writes, or longer than
// maxStreamBytes. It is not applied inside a patch, which holds every step to the
// same bounds itself.
func (s *docStream) checkEditSize(repls []edit.Repl) error {
	if s.batch {
		return nil
	}
	// int64: on a 32-bit build the sum of many replacements could wrap an int.
	var g64 int64
	for _, r := range repls {
		g64 += int64(len(r.Text) - (r.End - r.Start))
	}
	g64 = max(min(g64, math.MaxInt32), -math.MaxInt32)
	grow := int(g64)
	if err := fixedSizeErr(len(s.src), grow); err != nil {
		return err
	}
	max := s.cfg.limits.MaxInputBytes
	if max <= 0 {
		return nil
	}
	de, ok := s.docEncoding()
	if !ok {
		if grow > 0 && addSat(len(s.src), grow) > max {
			return limitErr(LimitMaxInputBytes, "edit output size", max, "")
		}
		return nil
	}
	if addSat(mulSat(de.factor(), len(s.src)+grow), de.markLen()) <= max {
		return nil
	}
	// Near the limit: count what is written, exactly. The count of the text now is
	// kept from edit to edit, so this costs the size of the edit, not of the text.
	cur := s.writtenSrc(de) + de.markLen()
	n := cur
	for _, r := range repls {
		n += de.writtenLen(r.Text) - de.writtenLen(s.src[r.Start:r.End])
	}
	if n > max && n > cur {
		return limitErr(LimitMaxInputBytes, "edit output size", max, "")
	}
	return nil
}

// fixedSizeErr refuses a change of grow bytes to a text of cur bytes that would
// pass maxStreamBytes. An edit that does not grow the text is never refused.
func fixedSizeErr(cur, grow int) error {
	if grow > 0 && cur > maxStreamBytes-grow {
		return fixedLimitErr(LimitMaxInputBytes, "input size", maxStreamBytes)
	}
	return nil
}

// overInput reports whether the Document, with extra more UTF-8 bytes of text,
// would be written longer than max. For text still to be added it counts at least
// what the bytes cost in the encoding, so a refusal is never wrong; the exact
// check follows once the text is in.
func (s *docStream) overInput(extra, max int) bool {
	de, ok := s.docEncoding()
	if !ok {
		return addSat(len(s.src), extra) > max
	}
	if addSat(mulSat(de.factor(), addSat(len(s.src), extra)), de.markLen()) <= max {
		return false
	}
	return addSat(addSat(s.writtenSrc(de), de.markLen()), de.minLen(extra)) > max
}

// outputErr refuses out, the whole text an edit would leave, if it is longer than
// the text now and longer than MaxInputBytes in the bytes the Document writes, or
// than maxStreamBytes.
func (s *docStream) outputErr(out []byte) error {
	if err := fixedSizeErr(len(s.src), len(out)-len(s.src)); err != nil {
		return err
	}
	max := s.cfg.limits.MaxInputBytes
	if max <= 0 {
		return nil
	}
	de, ok := s.docEncoding()
	if !ok {
		if len(out) > max && len(out) > len(s.src) {
			return limitErr(LimitMaxInputBytes, "edit output size", max, "")
		}
		return nil
	}
	if addSat(mulSat(de.factor(), len(out)), de.markLen()) <= max {
		return nil
	}
	n, cur := de.writtenLen(out)+de.markLen(), s.writtenSrc(de)+de.markLen()
	if n > max && n > cur {
		return limitErr(LimitMaxInputBytes, "edit output size", max, "")
	}
	return nil
}

// writtenSrc is the size of the text now, written in the Document's encoding and
// without a mark. It is counted once and then kept up to date by the changes that
// replace part of the text, so a size check after each step of a patch costs the
// step and not the document. Any change that is not tracked forgets the count and
// the next check counts again.
func (s *docStream) writtenSrc(de docEncoding) int {
	e := s.es()
	if !e.wlOK {
		e.wl, e.wlOK = de.writtenLen(s.src), true
		e.wlScans++
	}
	return e.wl
}

// forgetWritten drops the kept count of writtenSrc.
func (s *docStream) forgetWritten() {
	if s.ed != nil {
		s.ed.wlOK = false
	}
}

// replacedWritten updates the kept count for old, a range of the text, being
// replaced by text.
func (s *docStream) replacedWritten(old, text []byte) {
	if s.ed == nil || !s.ed.wlOK {
		return
	}
	if de, ok := s.docEncoding(); ok {
		s.ed.wl += de.writtenLen(text) - de.writtenLen(old)
	}
}
