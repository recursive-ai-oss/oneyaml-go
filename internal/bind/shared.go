package bind

import (
	"math"
	"sync"
	"sync/atomic"
)

// Shared is the alias expansion of one file, for limits that cover the whole
// file. The file's total is the sum, over its documents, of the most that one
// single read, patch or copy of that document has counted: reading a document
// again adds nothing. The counts stay exact if reads overlap; a Document is
// still documented for one goroutine at a time.
type Shared struct {
	// mu guards the totals and every Doc's maxima, so that no charge is lost or
	// added twice and a total never passes its limit.
	mu           sync.Mutex
	nodes, bytes int64
	// GivenNodes and GivenBytes are the size of what the file has given so far,
	// which raises the limits as a document's own size does.
	GivenNodes, GivenBytes atomic.Int64
	// Docs holds the documents of a file that is parsed whole; a stream makes
	// them one at a time with NewDoc.
	Docs []Doc
}

// Grow raises what the file has given to nodes and bytes, where they are more.
func (f *Shared) Grow(nodes, bytes int) {
	grow(&f.GivenNodes, int64(nodes))
	grow(&f.GivenBytes, int64(bytes))
}

func grow(v *atomic.Int64, n int64) {
	for old := v.Load(); n > old && !v.CompareAndSwap(old, n); old = v.Load() {
	}
}

// Doc is the part of one document in the total of its file.
type Doc struct {
	file *Shared
	// The most one operation has counted. Written under file.mu; read without it
	// too, since they only grow while the Doc is shared.
	nodes, bytes atomic.Int64
}

// NewShared returns the counts of a file of docs documents.
func NewShared(docs int) *Shared {
	f := &Shared{Docs: make([]Doc, docs)}
	for i := range f.Docs {
		f.Docs[i].file = f
	}
	return f
}

// NewStream returns the counts of a stream and of its first document to need
// them, made together.
func NewStream() (*Shared, *Doc) {
	p := new(struct {
		f Shared
		d Doc
	})
	p.d.file = &p.f
	return &p.f, &p.d
}

// NewDoc returns the counts of another document of f.
func (f *Shared) NewDoc() *Doc { return &Doc{file: f} }

// File is the file d belongs to.
func (d *Doc) File() *Shared { return d.file }

// Reuse makes d stand for the next document of a stream. Only for a Doc that
// nothing else holds.
func (d *Doc) Reuse() {
	d.nodes.Store(0)
	d.bytes.Store(0)
}

// FileOwner makes counts when they are first needed, so that a read that
// expands nothing pays nothing. It returns nil when there is nothing to share.
type FileOwner interface{ DocCount() *Doc }

// FileLimits are the alias bounds on a whole file; see the fields of Config that
// bear the same names.
type FileLimits struct {
	Nodes, Bytes, Ratio    int
	ExactNodes, ExactBytes bool
}

// Charge says that one operation on the document has now counted nodes and
// bytes, all told. What goes past the most an earlier one counted is added to
// the file's total. It returns the name of the limit that refused and its value,
// or "" when both fit. An amount that does not fit is not added.
func (d *Doc) Charge(nodes, bytes int, l FileLimits, givenNodes int) (field string, limit int) {
	return d.charge(nodes, bytes, l, givenNodes, false)
}

// Read is Charge for a read, whose nodes and text exist by the time they are
// counted: when they do not fit, the total is filled up to the bound, so that
// reads after this one do not get the room again.
func (d *Doc) Read(nodes, bytes int, l FileLimits, givenNodes int) (field string, limit int) {
	return d.charge(nodes, bytes, l, givenNodes, true)
}

func (d *Doc) charge(nodes, bytes int, l FileLimits, givenNodes int, made bool) (field string, limit int) {
	if int64(nodes) <= d.nodes.Load() && int64(bytes) <= d.bytes.Load() {
		return "", 0
	}
	f := d.file
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit = raised(l.Nodes, l.Ratio, l.ExactNodes, int64(givenNodes)); !raise(&f.nodes, &d.nodes, int64(nodes), limit, made) {
		return "MaxAliasNodes", limit
	}
	if limit = raised(l.Bytes, l.Ratio, l.ExactBytes, f.GivenBytes.Load()); !raise(&f.bytes, &d.bytes, int64(bytes), limit, made) {
		return "MaxAliasBytes", limit
	}
	return "", 0
}

// DocState is a document's record and what its file had given, at one moment.
type DocState struct {
	nodes, bytes           int64
	GivenNodes, GivenBytes int64
}

// State returns the record of d as it stands.
func (d *Doc) State() DocState {
	return DocState{d.nodes.Load(), d.bytes.Load(), d.file.GivenNodes.Load(), d.file.GivenBytes.Load()}
}

// Restore takes back what was counted for d since s, for a change that was
// refused and undone. No read may run at the same time.
func (d *Doc) Restore(s DocState) {
	f := d.file
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes -= d.nodes.Load() - s.nodes
	f.bytes -= d.bytes.Load() - s.bytes
	d.nodes.Store(s.nodes)
	d.bytes.Store(s.bytes)
	f.GivenNodes.Store(s.GivenNodes)
	f.GivenBytes.Store(s.GivenBytes)
}

// Totals are the nodes and bytes counted so far.
func (f *Shared) Totals() (nodes, bytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nodes, f.bytes
}

// raised is limit, raised to ratio times given unless exact; zero is none.
func raised(limit, ratio int, exact bool, given int64) int {
	if limit <= 0 || ratio <= 0 || exact {
		return limit
	}
	if given > int64(math.MaxInt/ratio) {
		return math.MaxInt
	}
	return max(limit, ratio*int(given))
}

// raise moves a document's maximum to n and adds the difference to total, unless
// that would take total past limit. With made, what does not fit fills total up
// to limit.
func raise(total *int64, most *atomic.Int64, n int64, limit int, made bool) bool {
	more := n - most.Load()
	if more <= 0 {
		return true
	}
	if limit > 0 && more > int64(limit)-*total {
		if room := int64(limit) - *total; made && room > 0 {
			*total += room
			most.Add(room)
		}
		return false
	}
	if more > math.MaxInt64-*total {
		*total = math.MaxInt64
	} else {
		*total += more
	}
	most.Store(n)
	return true
}
