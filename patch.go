package oneyaml

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"oneyaml.dev/go/internal/cst"
	"oneyaml.dev/go/internal/edit"
	"oneyaml.dev/go/internal/patch"
	"oneyaml.dev/go/internal/pointer"
	"oneyaml.dev/go/internal/scan"
)

// ErrInvalidPatch means a patch is not well formed: it is not valid JSON, it is not
// an array of operations, an operation is unknown or lacks a member it needs, or
// the operation cannot be done at all (moving a value into itself).
var ErrInvalidPatch = errors.New("oneyaml: invalid patch")

// A PatchOp is one RFC 6902 operation for Apply.
type PatchOp struct {
	// Op is "add", "remove", "replace", "move", "copy" or "test".
	Op string
	// Path is the RFC 6901 pointer the operation works on.
	Path string
	// From is the source pointer of "move" and "copy".
	From string
	// Value is the operand of "add", "replace" and "test": anything Marshal
	// accepts, with nil meaning null.
	Value any
}

// PatchAdd returns an "add" operation.
func PatchAdd(path string, v any) PatchOp { return PatchOp{Op: "add", Path: path, Value: v} }

// PatchRemove returns a "remove" operation.
func PatchRemove(path string) PatchOp { return PatchOp{Op: "remove", Path: path} }

// PatchReplace returns a "replace" operation.
func PatchReplace(path string, v any) PatchOp { return PatchOp{Op: "replace", Path: path, Value: v} }

// PatchMove returns a "move" operation.
func PatchMove(from, path string) PatchOp { return PatchOp{Op: "move", Path: path, From: from} }

// PatchCopy returns a "copy" operation.
func PatchCopy(from, path string) PatchOp { return PatchOp{Op: "copy", Path: path, From: from} }

// PatchTest returns a "test" operation.
func PatchTest(path string, v any) PatchOp { return PatchOp{Op: "test", Path: path, Value: v} }

// ApplyPatch applies JSON Patch operations (RFC 6902) with YAML equality for
// "test", given as JSON text or as a YAML block list of operations, to the
// document. The patch is atomic: if any operation fails, including a "test"
// that does not match, the document is left exactly as it was, byte for byte,
// and the error is an *EditError that names the operation.
//
// The operations follow the RFC, with these points where YAML needs a decision:
//   - Pointers address mapping keys by their scalar text, and a key that occurs
//     twice is ambiguous (ErrAmbiguousKey).
//   - Reads follow aliases, including "from" of copy and the paths of "test".
//     Writing below an alias is refused (ErrAliasWrite); replacing the alias node
//     itself is allowed.
//   - "test" compares by the YAML data model under the Core schema: 1 differs
//     from 1.0, 0x1F equals 31, a quoted "1" is a string, an explicit core tag such
//     as !!float decides the type of its scalar, and mappings are equal whatever
//     the order of their keys.
//   - "copy" writes the value without its anchor, so no anchor is defined twice.
//     An alias inside the copied value stays an alias while its anchor is still
//     defined once, before the destination; otherwise it is written out.
//   - "move" refuses an anchored value that aliases still use (ErrAnchorInUse),
//     and a destination inside the value being moved (ErrInvalidPatch).
//   - What a patch may write is bounded. The text copies add up to at most the alias
//     bytes limit (ten times the document, never less than 64 MiB by default), and
//     with a MaxInputBytes limit no step may leave a document larger than it; a
//     patch past either bound fails with a *LimitError and changes nothing.
//     The text its edits have to parse again is bounded too (MaxPatchWorkRatio),
//     and with a MaxInputBytes limit the patch text itself may not be longer than
//     an eighth of it (never less than 64 KiB, and never more than the limit).
//     NoLimits removes the bounds.
//   - With MergeKeys, "test" reads a key that a "<<" merge brings in, as Get
//     does, and so does the "from" of "copy" (the source stays unchanged).
//     "remove", "replace" and "move" of a key that only a merge source has,
//     and writes below it, are refused (ErrAliasWrite), because they would
//     change the source; "add" of such a key adds a key of the mapping's own.
//   - New members go at the end of their mapping, in the style of their
//     siblings; comments outside the edited values stay.
//
// Text whose first significant byte is "[" or "{" is read as JSON only, with
// JSON errors; so is a flow-style YAML patch such as [{op: add, ...}]. Other text
// is read as YAML: one document holding a block list of operations with the
// same members, as a patch kept in a YAML file is written, gives the same
// result as the JSON form. The non-specific tag "!" is allowed and makes a
// scalar a string. A YAML patch is refused with ErrInvalidPatch when it uses
// aliases, a tag outside the core schema, a collection as a key, or keys that
// repeat by value as the Core schema reads them (1 and 0x1, null and ~); when
// it holds more than one document; or when it has a scalar the decoder cannot
// read (a bad escape). A YAML syntax error is reported with its line and
// column. Text that is neither JSON nor a YAML list fails with the JSON error,
// and a YAML patch nested past the depth limit fails with a *LimitError.
//
// A patch applies to the first document, or to the document a view from Doc
// selects.
func (d *Document) ApplyPatch(rfc6902 []byte) error {
	if d.isNil() {
		return &EditError{Op: "patch", Kind: ErrNilDocument}
	}
	if err := d.s.checkPatchSize(len(rfc6902)); err != nil {
		return &EditError{Op: "patch", Kind: err}
	}
	ops, bad, err := patch.ParseOps(rfc6902, d.s.cfg.limits.MaxDepth)
	if err != nil && bad < 0 && errors.Is(err, patch.ErrSyntax) && !looksLikeJSON(rfc6902) {
		// Not JSON. A patch kept as a YAML file (a block list of operations) reads
		// the same way. Text that starts like JSON never gets here: it keeps the
		// JSON errors, and YAML's looser rules do not make it a valid patch.
		if yops, ybad, yerr, ok := d.s.yamlPatchOps(rfc6902); ok {
			ops, bad, err = yops, ybad, yerr
		}
	}
	if err != nil {
		ee := &EditError{Op: "patch", Index: max(bad, 0), Patch: bad >= 0, Kind: kindOf(err, d.s.cfg.limits.MaxDepth)}
		if bad >= 0 && bad < len(ops) {
			// Name the operation and path as far as they were read.
			ee.Op, ee.Pointer = ops[bad].Name, ops[bad].Path
			if ee.Op == "" {
				ee.Op = "patch"
			}
		}
		return ee
	}
	pops := make([]patchStep, len(ops))
	for i := range ops {
		pops[i] = patchStep{op: ops[i].Name, path: ops[i].Path, from: ops[i].From, val: ops[i].Value}
	}
	return d.s.applySteps(d.idx, pops, len(rfc6902))
}

// looksLikeJSON reports whether the first significant byte of text, after white
// space and an optional byte order mark, opens a JSON array or object.
func looksLikeJSON(text []byte) bool {
	i := 0
	skip := func() {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
			i++
		}
	}
	skip()
	if len(text)-i >= 3 && text[i] == 0xEF && text[i+1] == 0xBB && text[i+2] == 0xBF {
		i += 3
		skip()
	}
	return i < len(text) && (text[i] == '[' || text[i] == '{')
}

// yamlPatchOps reads text that is not JSON as a patch written in YAML. ok is false
// when the text is not a YAML sequence either, and the caller then reports the JSON
// error. A YAML patch may not use aliases or hold the same key twice in a mapping,
// which JSON cannot either, and must be a single document.
func (s *docStream) yamlPatchOps(text []byte) (ops []patch.Op, bad int, err error, ok bool) {
	v, err, ok := s.yamlPatchValue(text, true)
	if err != nil || !ok {
		return nil, -1, err, ok
	}
	ops, bad, err = patch.OpsFromValue(v)
	return ops, bad, err, true
}

// yamlPatchValue reads text that is not JSON as one patch value written in YAML.
// With seqOnly the root must be a sequence (a 6902 patch); a merge patch may be
// anything. ok is false when the text has no such value, and the caller then
// reports the JSON error; otherwise err says why the value is refused, if it is.
func (s *docStream) yamlPatchValue(text []byte, seqOnly bool) (v edit.Value, err error, ok bool) {
	var t cst.Tree
	tagText, berr := cst.BuildCounted(&t, text, s.depth())
	if berr != nil {
		derr := docSyntaxError(berr, s.cfg.limits)
		if le, isLimit := derr.(*LimitError); isLimit {
			if le.Limit == LimitMaxDepth && le.Max >= edit.MaxValueDepth {
				// A patch value is never read deeper than this, whatever MaxDepth says.
				return v, fixedLimitErr(LimitMaxDepth, "depth", edit.MaxValueDepth), true
			}
			return v, le, true
		}
		// The text is not JSON and not YAML either; the YAML error says where.
		return v, fmt.Errorf("%w: %s", patch.ErrSyntax, derr), true
	}
	if terr := s.cfg.checkTagText(tagText, &t, text, s.depth()); terr != nil {
		return v, terr, true
	}
	if len(t.Docs) != 1 {
		return v, nil, false
	}
	root := t.Docs[0].Root
	if root == 0 || (seqOnly && t.Nodes[root].Kind != cst.Sequence) {
		return v, nil, false
	}
	if perr := edit.CheckPatchTree(&t, text); perr != nil {
		return v, fmt.Errorf("%w: %s", patch.ErrSyntax, perr), true
	}
	if !seqOnly {
		if perr := stringKeysOnly(&t, text); perr != nil {
			return v, fmt.Errorf("%w: %s", patch.ErrSyntax, perr), true
		}
	}
	v, verr := edit.FromTree(&t, text, root)
	if verr != nil {
		return v, fixedLimitErr(LimitMaxDepth, "depth", edit.MaxValueDepth), true
	}
	if msg := yamlPatchProblem(&v); msg != "" {
		return v, fmt.Errorf("%w: %s", patch.ErrSyntax, msg), true
	}
	// The decoder's own rules decide which keys repeat (1 and 0x1, null and ~),
	// so a patch value never writes a mapping the document could not be read from.
	var probe any
	if derr := Unmarshal(text, &probe, s.sameLimits()); derr != nil {
		var le *LimitError
		if errors.As(derr, &le) {
			return v, le, true
		}
		return v, fmt.Errorf("%w: %s", patch.ErrSyntax, derr), true
	}
	return v, nil, true
}

// stringKeysOnly refuses a mapping key that is not a string. A merge patch is a
// JSON object, whose member names are strings, so `1: 5` or `true: 5` would
// otherwise be turned into the names "1" and "true" (and could collide with a
// real "1"). The rule holds in every mapping of the patch, including values that
// are set whole, so that the same text means the same thing at any depth. Write
// such a name quoted. Collections and aliases as keys are refused elsewhere.
func stringKeysOnly(t *cst.Tree, src []byte) error {
	var tags edit.Tags
	var kids []int32
	for i := 1; i < len(t.Nodes); i++ {
		if t.Nodes[i].Kind != cst.Mapping {
			continue
		}
		kids = t.Children(kids[:0], int32(i))
		for j := 0; j < len(kids); j += 2 {
			k := kids[j]
			if t.Nodes[k].Kind != cst.Scalar {
				continue
			}
			kv, err := tags.FromTree(t, src, k)
			if err == nil && kv.Kind != edit.String {
				return scan.NewError(src, int(t.Nodes[k].Start), scan.Syntax, "a merge patch member name must be a string; quote it: "+strconv.Quote(string(src[t.Nodes[k].Start:t.Nodes[k].End])))
			}
		}
	}
	return nil
}

// yamlPatchProblem names what in a patch value written in YAML has no JSON
// counterpart and is refused: an alias, or a mapping that names a key twice.
func yamlPatchProblem(root *edit.Value) string {
	stack := []*edit.Value{root}
	for len(stack) > 0 {
		v := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch v.Kind {
		case edit.Alias:
			return "a patch may not use aliases"
		case edit.Map:
			seen := make(map[string]struct{}, len(v.Items)/2)
			for i := 0; i+1 < len(v.Items); i += 2 {
				k := &v.Items[i]
				if k.Kind == edit.Map || k.Kind == edit.Seq || k.Kind == edit.Alias {
					return "a patch may not use a collection as a key"
				}
				id := string(rune('0'+k.Kind)) + k.Text
				if _, dup := seen[id]; dup {
					return "a mapping names the key " + fmt.Sprintf("%q", k.Text) + " twice"
				}
				seen[id] = struct{}{}
			}
		}
		for i := range v.Items {
			if it := &v.Items[i]; !it.IsScalar() || it.Kind == edit.Alias {
				stack = append(stack, it)
			}
		}
	}
	return ""
}

// Apply applies RFC 6902 operations to the document in order, all or nothing, as
// ApplyPatch does.
func (d *Document) Apply(ops ...PatchOp) (failed error) {
	if d.isNil() {
		return &EditError{Op: "patch", Kind: ErrNilDocument}
	}
	// Reading the Node values counts too, before the steps run.
	before := d.s.saveCount(d.idx)
	defer func() {
		if failed != nil {
			d.s.restoreCount(d.idx, before)
		}
	}()
	steps := make([]patchStep, len(ops))
	size := 0
	for i, o := range ops {
		st := patchStep{op: o.Op, path: o.Path, from: o.From}
		switch o.Op {
		case "add", "replace", "test":
			v, err := valueOf(o.Value, &d.s.cfg)
			if err != nil {
				return &EditError{Op: o.Op, Pointer: o.Path, Index: i, Patch: true, Kind: err}
			}
			st.val, st.fromFile = v, d.s.ownNode(o.Value)
		case "remove", "move", "copy":
		default:
			return &EditError{Op: o.Op, Pointer: o.Path, Index: i, Patch: true, Kind: fmt.Errorf("%w: unknown operation %q", ErrInvalidPatch, o.Op)}
		}
		steps[i] = st
		size += len(o.Op) + len(o.Path) + len(o.From) + 32
	}
	return d.s.applySteps(d.idx, steps, size)
}

// kindOf maps a patch-package error to the public kinds.
func kindOf(err error, maxDepth int) error {
	if errors.Is(err, patch.ErrDepth) {
		// With no limit, or one above it, the parser still stops at its own cap,
		// which no option lifts; report that one.
		if maxDepth <= 0 || maxDepth >= edit.MaxValueDepth {
			return fixedLimitErr(LimitMaxDepth, "depth", edit.MaxValueDepth)
		}
		return limitErr(LimitMaxDepth, "depth", maxDepth, "")
	}
	if errors.Is(err, patch.ErrSyntax) {
		return fmt.Errorf("%w: %s", ErrInvalidPatch, trimKind(err.Error()))
	}
	return err
}

type patchStep struct {
	op, path, from string
	val            edit.Value
	// fromFile marks a value that is a Node of the patched stream.
	fromFile bool
}

// aliasBudget is the bound on the nodes visited below aliases by a comparison.
func (s *docStream) aliasBudget() int {
	n, _ := s.cfg.aliasBounds(len(s.tree.Nodes), len(s.src))
	return n
}

// applySteps runs the steps on document doc and leaves the stream as it was if
// one fails.
func (s *docStream) applySteps(doc int, steps []patchStep, patchLen int) (failed error) {
	// A patch that is refused, at whatever step, leaves nothing counted.
	before := s.saveCount(doc)
	defer func() {
		if failed != nil {
			s.restoreCount(doc, before)
		}
	}()
	defer s.beginBatch()()
	writes := 0
	for i := range steps {
		switch steps[i].op {
		case "test":
		case "move", "copy":
			writes += 2 // two edits inside one step
		default:
			writes++
		}
	}
	var snap docSnapshot
	var budget patchBudget
	s.initBudget(&budget)
	b := &budget
	// With an output bound a step can succeed and then be refused for its size, so
	// the stream must be restorable.
	snapped := writes > 1 || (writes == 1 && len(steps) > 1) || (writes > 0 && b.maxDoc > 0)
	work := s.newPatchWork(patchLen)
	if snapped {
		// A single edit already leaves the stream unchanged when it fails.
		snap = s.snapshot()
	}
	declined := 0
	for i := 0; i < len(steps); i++ {
		err := error(nil)
		if i > 0 {
			// Before each step, so the step that crosses the bound is the last to run.
			err = work.check(steps[i].path)
		}
		if err == nil {
			if i >= declined {
				n, end := s.removeRun(doc, steps[i:])
				if n > 0 {
					i += n - 1
					continue
				}
				// A run the pass declined is not offered again until it ends.
				declined = i + end
			}
			err = s.applyStep(doc, &steps[i], b)
		}
		if err != nil {
			if snapped {
				if rerr := s.rollback(snap); rerr != nil {
					// The text is back as it was, but the tree could not be: report
					// that, not the failure that led here.
					return &EditError{Op: steps[i].op, Pointer: steps[i].path, Patch: true, Index: i, Kind: rerr}
				}
			}
			var ee *EditError
			if !errors.As(err, &ee) {
				ee = &EditError{Op: steps[i].op, Pointer: steps[i].path, Kind: err}
			}
			ee.Patch, ee.Index = true, i
			if ee.Kind == ErrInvalidPointer {
				ee.Kind = errPatchPointer
			}
			return ee
		}
	}
	return nil
}

// removeRun removes a run of "remove" steps that take entries out of one mapping,
// in one pass. It returns how many steps it made, or 0 when the steps are not such
// a run or the pass does not apply; the first step is then made as usual. The
// second result is the length of the run it found (0 if there is none), which the
// caller skips over instead of asking again at every step of it. An entry that is
// not there fails the patch at its step, which the one-by-one path reports, so the
// pass only takes runs whose keys all exist.
func (s *docStream) removeRun(doc int, steps []patchStep) (made, run int) {
	if len(steps) < batchMin || steps[0].op != "remove" {
		return 0, 0
	}
	first, err := pointer.Parse(steps[0].path)
	if err != nil || len(first) == 0 {
		return 0, 0
	}
	parent := first[:len(first)-1]
	keys := []string{first[len(first)-1]}
	// The other steps are checked on their text: the same parent path and one more
	// token. A token with an escape is parsed, so that a bad escape ends the run.
	prefix := steps[0].path[:strings.LastIndexByte(steps[0].path, '/')+1]
	for _, st := range steps[1:] {
		if st.op != "remove" || !strings.HasPrefix(st.path, prefix) {
			break
		}
		tok := st.path[len(prefix):]
		if strings.IndexByte(tok, '/') >= 0 {
			break
		}
		if strings.IndexByte(tok, '~') >= 0 {
			toks, err := pointer.Parse(st.path)
			if err != nil || len(toks) != len(first) {
				break
			}
			tok = toks[len(toks)-1]
		}
		keys = append(keys, tok)
	}
	if len(keys) < batchMin {
		return 0, len(keys)
	}
	if !s.removeKeys(doc, parent, keys, true) {
		return 0, len(keys)
	}
	return len(keys), len(keys)
}

func (s *docStream) applyStep(doc int, st *patchStep, b *patchBudget) error {
	switch st.op {
	case "add":
		return b.afterWrite(s, st, s.writeGiven(b, doc, opAdd, st))
	case "replace":
		return b.afterWrite(s, st, s.writeGiven(b, doc, opReplace, st))
	case "remove":
		return s.edit(doc, opRemove, st.path, nil)
	case "test":
		return s.testStep(doc, st, b)
	case "copy", "move":
		return s.relocate(doc, st, b)
	}
	return &EditError{Op: st.op, Pointer: st.path, Kind: fmt.Errorf("%w: unknown operation %q", ErrInvalidPatch, st.op)}
}

// errPatchPointer is what a malformed pointer in a patch reports: the patch is
// invalid, and the pointer is the reason.
var errPatchPointer = fmt.Errorf("%w: %w", ErrInvalidPatch, ErrInvalidPointer)

// sameLimits gives a read the bounds of this stream as they stand. Limits would
// not: there a zero field keeps the default, where here it is no bound.
func (s *docStream) sameLimits() Option {
	return func(c *config) {
		c.limits, c.aliasRatio = s.cfg.limits, s.cfg.aliasRatio
		c.exactNodes, c.exactBytes = s.cfg.exactNodes, s.cfg.exactBytes
	}
}

func (s *docStream) fail(st *patchStep, kind error) error {
	return &EditError{Op: st.op, Pointer: st.path, From: st.from, Kind: kind}
}

func (s *docStream) ctx(doc int) *edit.Ctx {
	c := edit.NewCtx(&s.tree, s.src, doc)
	c.MaxAliasHops = s.cfg.limits.MaxAliasNodes
	c.YAML11 = s.cfg.yaml11
	s.attach(c)
	return c
}

// attach gives c the stream's cache, valid for the current version of the tree. It
// keeps the indexes that steps and nodes read the same version of the document
// share, and the key indexes of large mappings that a batch of edits works on.
func (s *docStream) attach(c *edit.Ctx) {
	ca := &s.es().cache
	ca.Gen = s.gen
	c.Cache = ca
}

func (s *docStream) testStep(doc int, st *patchStep, b *patchBudget) error {
	toks, err := pointer.Parse(st.path)
	if err != nil {
		return s.fail(st, ErrInvalidPointer)
	}
	if doc < 0 || doc >= len(s.tree.Docs) {
		return s.fail(st, ErrNotFound)
	}
	c := s.ctx(doc)
	c.Merge = s.cfg.mergeKeys
	read := s.mergeText()
	loc, err := c.Resolve(toks, false)
	if err != nil {
		return s.fail(st, editKind(err))
	}
	if err := b.chargeText(s, doc, st, s.mergeText()-read); err != nil {
		return err
	}
	if loc.Node == 0 {
		return s.fail(st, fmt.Errorf("%w: nothing at %s", ErrNotFound, st.path))
	}
	// What the test reads through aliases counts with the patch's copies.
	before, below := b.copied, 0
	ok, err := patch.Equal(c, loc.Node, &st.val, s.aliasBudget(), b.maxCopy, &b.copied, &below)
	if err != nil {
		var be *patch.BudgetError
		if errors.As(err, &be) {
			return s.fail(st, limitErr(LimitMaxAliasBytes, "alias expansion bytes", be.Max, st.path))
		}
		return s.fail(st, limitErr(LimitMaxAliasNodes, "alias expansion nodes", s.aliasBudget(), st.path))
	}
	more := max(below-b.testNodes, 0)
	b.testNodes = max(b.testNodes, below)
	if le := b.spendFile(s, doc, more, b.copied-before, "alias expansion bytes", st.path); le != nil {
		return s.fail(st, le)
	}
	if !ok {
		return s.fail(st, ErrTestFailed)
	}
	return nil
}

// relocate does "copy" and "move".
func (s *docStream) relocate(doc int, st *patchStep, b *patchBudget) error {
	move := st.op == "move"
	fromToks, err := pointer.Parse(st.from)
	if err != nil {
		return s.fail(st, ErrInvalidPointer)
	}
	toToks, err := pointer.Parse(st.path)
	if err != nil {
		return s.fail(st, ErrInvalidPointer)
	}
	if doc < 0 || doc >= len(s.tree.Docs) {
		return s.fail(st, ErrNotFound)
	}
	if move && len(toToks) > len(fromToks) && equalToks(fromToks, toToks[:len(fromToks)]) {
		return s.fail(st, fmt.Errorf("%w: cannot move %s into itself", ErrInvalidPatch, st.from))
	}
	// A move reads below no alias, since it removes what it reads.
	c := s.ctx(doc)
	// With MergeKeys the source is read as test and Get read it: a copy takes the
	// merged value, and a move tells a key that only a merge brings in (a write
	// into the merge source, refused) from a missing one.
	c.Merge = s.cfg.mergeKeys
	read := s.mergeText()
	loc, err := c.Resolve(fromToks, move)
	c.Merge = false
	if err != nil {
		return s.fail(st, editKind(err))
	}
	if loc.Merged {
		return s.fail(st, editKind(edit.MergedKeyError(loc.Tok)))
	}
	if err := b.chargeText(s, doc, st, s.mergeText()-read); err != nil {
		return err
	}
	if loc.Node == 0 {
		return s.fail(st, fmt.Errorf("%w: nothing at %s", ErrNotFound, st.from))
	}
	if st.from == st.path && (move || loc.Parent == 0 || s.tree.Nodes[loc.Parent].Kind != cst.Sequence) {
		// Moving a value onto itself, or copying it onto its own mapping key, changes
		// nothing. A copy onto its own sequence index is an add (RFC 6902, section
		// 4.5): the sequence gets a second copy of the value there.
		return nil
	}
	if !move {
		// A copy adds the text of the value to the document; charge it before the
		// value is built, so a few copies of the whole document cannot double it
		// until memory is gone.
		nd := &s.tree.Nodes[loc.Node]
		nodes := 0
		if s.cfg.limits.perFile {
			nodes = int(c.LastDescendant(loc.Node)-loc.Node) + 1
		}
		if err := b.chargeCopy(s, doc, st, nodes, int(nd.End-nd.Start)); err != nil {
			return err
		}
	}
	cp := s.copier(&s.cfg)
	cp.Old, cp.New = c, c
	if s.cfg.limits.perFile {
		cp.Reserve = func(nodes, n int) error {
			if le := b.spendFile(s, doc, nodes, n, patchCopyBytes, st.path); le != nil {
				return le
			}
			return nil
		}
	}
	if move {
		cp.Moved = loc.Node
	}
	// Where the value will start, to decide which aliases can stay.
	cp.Dest = len(s.src)
	addFirst := false
	if dl, err := c.Resolve(toToks, true); err == nil {
		switch {
		case dl.Node != 0:
			cp.Dest, cp.DestNode = int(s.tree.Nodes[dl.Node].Start), dl.Node
		case dl.Parent != 0:
			cp.Dest, cp.DestNode = int(s.tree.Nodes[dl.Parent].End), dl.Parent
		}
		// When both the source and the destination sit in mappings, writing the
		// destination first changes no index the source or the destination needs,
		// and it never empties a mapping in the middle of the move (which would turn
		// a block mapping into "{}").
		pk := s.tree.Nodes[dl.Parent].Kind
		fk := s.tree.Nodes[loc.Parent].Kind
		addFirst = move && dl.Parent != 0 && loc.Parent != 0 && pk == cst.Mapping && fk == cst.Mapping &&
			!(len(toToks) <= len(fromToks) && equalToks(toToks, fromToks[:len(toToks)]))
	}
	var snap docSnapshot
	switch {
	case move && addFirst:
		snap = s.snapshot()
	case move:
		snap = s.snapshotTree() // the old tree is read after the removal
	}
	fail := func(err error) error {
		if move {
			if rerr := s.rollback(snap); rerr != nil {
				return s.fail(st, rerr)
			}
		}
		var be *patch.BudgetError
		if errors.As(err, &be) && be.What == "written" {
			return s.fail(st, limitErr(LimitMaxAliasBytes, patchCopyBytes, b.maxCopy, st.path))
		}
		if errors.Is(err, patch.ErrBudget) {
			return s.fail(st, aliasError(err, st.from))
		}
		return unwrapEdit(st, aliasError(err, st.from))
	}
	if move && !addFirst {
		// Remove first, as the RFC says. The old tree stays readable: edits build
		// new trees.
		cp.Old = edit.NewCtx(snap.tree, snap.src, doc)
		cp.Old.MaxAliasHops = s.cfg.limits.MaxAliasNodes
		if err := s.edit(doc, opRemove, st.from, nil); err != nil {
			return unwrapEdit(st, err)
		}
		cp.New = s.ctx(doc)
		cp.Dest = len(s.src)
		// The destination named a node of the old tree; none of those numbers is
		// good in the new one.
		cp.DestNode = 0
		if dl, err := cp.New.Resolve(toToks, true); err == nil {
			switch {
			case dl.Node != 0:
				cp.Dest, cp.DestNode = int(s.tree.Nodes[dl.Node].Start), dl.Node
			case dl.Parent != 0:
				cp.Dest, cp.DestNode = int(s.tree.Nodes[dl.Parent].End), dl.Parent
			}
		}
	}
	// What writing aliases out adds to the value counts against the same patch-wide
	// bound as the copied text, whose size the aliases themselves do not show.
	if b.maxCopy > 0 {
		cp.MaxWritten = max(b.maxCopy-b.copied, 1)
	}
	if cp.MaxNodes > 0 {
		cp.MaxNodes = max(cp.MaxNodes-b.nodes, 1)
	}
	v, err := cp.Value(loc.Node)
	if err == nil {
		b.copied += cp.Written
		// Nodes add up over the steps as bytes do: an empty one costs no bytes.
		b.nodes += cp.Produced
	}
	if err == nil {
		if addFirst {
			// The source is still there while the value is added. Its tags leave
			// with it, so they are not counted twice.
			s.tagLeaving = s.declaredTagText(c, doc, loc.Node)
		}
		err = s.write(b, doc, opAdd, st.path, &v)
		s.tagLeaving = 0
	}
	if err == nil && addFirst {
		err = s.edit(doc, opRemove, st.from, nil)
	}
	if err != nil {
		return fail(err)
	}
	return b.afterWrite(s, st, nil)
}

const patchCopyBytes = "patch copy bytes"

// patchBudget bounds what one patch may write. A patch of a few bytes can name the
// whole document as the source of every copy, which doubles it each time.
type patchBudget struct {
	maxDoc  int // the largest document a step may leave (the input limit), or 0
	maxCopy int // the most text copies may add up to, or 0
	copied  int
	nodes   int // made by writing aliases out
	// What this patch has counted for the bounds on the whole file, all told.
	fileNodes, fileBytes int
	// testNodes is the most nodes one test step has read through aliases. A test
	// keeps nothing, and its bound is per step, so the steps do not add up.
	testNodes int
}

func (s *docStream) initBudget(b *patchBudget) {
	b.maxDoc = s.cfg.limits.MaxInputBytes
	// The same bound as for alias expansion: the document's own size times the
	// configured multiple, but never below the limit.
	_, b.maxCopy = s.cfg.aliasBounds(len(s.tree.Nodes), len(s.src))
}

// spendFile adds nodes and bytes to what this patch of document doc counts and
// holds the total against the bounds on the whole file.
func (b *patchBudget) spendFile(s *docStream, doc, nodes, n int, what, path string) *LimitError {
	b.fileNodes += min(nodes, math.MaxInt-b.fileNodes)
	b.fileBytes += min(n, math.MaxInt-b.fileBytes)
	return s.chargeFile(doc, &s.cfg, b.fileNodes, b.fileBytes, what, path)
}

// writeGiven writes the value of an add or replace step, which the program gave
// unless it is a Node of this stream.
func (s *docStream) writeGiven(b *patchBudget, doc int, op editKindOp, st *patchStep) error {
	err := s.write(b, doc, op, st.path, &st.val)
	if err == nil && !st.fromFile {
		s.wrote(&st.val)
	}
	return err
}

// write is s.edit for a value that a patch writes: its indentation is counted
// first.
func (s *docStream) write(b *patchBudget, doc int, op editKindOp, ptr string, v *edit.Value) error {
	if le := s.chargeIndent(b, doc, ptr, v); le != nil {
		return &EditError{Op: op.name(), Pointer: ptr, Kind: le}
	}
	return s.edit(doc, op, ptr, v)
}

// chargeIndent counts the indentation that writing v at ptr adds, before it is
// written: a value with many short lines put at a deep place grows with the
// product of the two.
func (s *docStream) chargeIndent(b *patchBudget, doc int, ptr string, v *edit.Value) *LimitError {
	if b.maxCopy <= 0 || doc < 0 || doc >= len(s.tree.Docs) || v.IsScalar() && !strings.Contains(v.Text, "\n") {
		return nil
	}
	toks, err := pointer.Parse(ptr)
	if err != nil {
		return nil // the edit reports it
	}
	s.tree.Settle()
	c := s.ctx(doc)
	loc, err := c.Resolve(toks, true)
	if err != nil || loc.Parent != 0 && s.tree.Nodes[loc.Parent].Flow {
		return nil // flow text is not indented
	}
	col := 0
	if loc.Parent != 0 {
		start := int(s.tree.Nodes[loc.Parent].Start)
		col = start - 1 - bytes.LastIndexByte(s.src[:start], '\n')
	}
	// The step is the one the writer will take from the document.
	step := c.WriteStep(loc.Parent)
	n := v.Indented(col+step, step)
	b.copied += min(n, math.MaxInt-b.copied)
	if b.copied > b.maxCopy {
		return limitErr(LimitMaxAliasBytes, "indented patch text", b.maxCopy, ptr)
	}
	return b.spendFile(s, doc, 0, n, "indented patch text", ptr)
}

// mergeText is the count of key text that merge searches of the stream have
// decoded; see edit.Cache.MergeText.
func (s *docStream) mergeText() int { return int(s.es().cache.MergeText) }

// chargeText counts text that a patch made from the document again: what a test
// or a lookup read from the sources of merge keys.
func (b *patchBudget) chargeText(s *docStream, doc int, st *patchStep, n int) error {
	b.copied += min(n, math.MaxInt-b.copied)
	if b.maxCopy > 0 && b.copied > b.maxCopy {
		return s.fail(st, limitErr(LimitMaxAliasBytes, patchCopyBytes, b.maxCopy, st.path))
	}
	if le := b.spendFile(s, doc, 0, n, patchCopyBytes, st.path); le != nil {
		return s.fail(st, le)
	}
	return nil
}

// chargeCopy accounts for n bytes about to be copied.
func (b *patchBudget) chargeCopy(s *docStream, doc int, st *patchStep, nodes, n int) error {
	if b.maxCopy > 0 {
		b.copied += n
		if b.copied > b.maxCopy {
			return s.fail(st, limitErr(LimitMaxAliasBytes, patchCopyBytes, b.maxCopy, st.path))
		}
	}
	if le := b.spendFile(s, doc, nodes, n, patchCopyBytes, st.path); le != nil {
		return s.fail(st, le)
	}
	if n > maxStreamBytes-len(s.src) {
		return s.fail(st, fixedLimitErr(LimitMaxInputBytes, "input size", maxStreamBytes))
	}
	if b.maxDoc > 0 && s.overInput(n, b.maxDoc) {
		return s.fail(st, limitErr(LimitMaxInputBytes, "patch output size", b.maxDoc, st.path))
	}
	return nil
}

// afterWrite checks the size of the document a step left, and passes err on.
func (b *patchBudget) afterWrite(s *docStream, st *patchStep, err error) error {
	if err == nil && len(s.src) > maxStreamBytes {
		return s.fail(st, fixedLimitErr(LimitMaxInputBytes, "input size", maxStreamBytes))
	}
	if err == nil && b.maxDoc > 0 && s.overInput(0, b.maxDoc) {
		return s.fail(st, limitErr(LimitMaxInputBytes, "patch output size", b.maxDoc, st.path))
	}
	return err
}

// unwrapEdit gives an error from the single-edit path the fields of the patch step.
func unwrapEdit(st *patchStep, err error) error {
	var ee *EditError
	if errors.As(err, &ee) {
		return &EditError{Op: st.op, Pointer: st.path, From: st.from, Kind: ee.Kind}
	}
	return &EditError{Op: st.op, Pointer: st.path, From: st.from, Kind: err}
}

func equalToks(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
