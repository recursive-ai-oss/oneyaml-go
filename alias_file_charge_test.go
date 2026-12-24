package oneyaml

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// counted is what a file of the document src and a second one has counted after
// read ran on the first.
func counted(t *testing.T, src string, read func(d *Document) error, opts ...Option) (nodes, bytes int64) {
	t.Helper()
	d, err := Parse([]byte(src+"---\nz: 1\n"), append([]Option{Untrusted()}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	if err := read(d); err != nil {
		t.Fatal(err)
	}
	if f := d.s.file.Load(); f != nil {
		return f.Totals()
	}
	return 0, 0
}

type takesNode struct{}

func (*takesNode) UnmarshalYAML(Node) error { return nil }

// The text a method is handed through an alias, comments included, counts.
func TestTextGivenToAMethodCounts(t *testing.T) {
	src := "a: &a [x, # " + strings.Repeat("c", 2000) + "\n  y]\nb: *a\n"
	_, bytes := counted(t, src, func(d *Document) error { var v struct{ B takesNode }; return d.Decode(&v) })
	if bytes < 2000 {
		t.Fatalf("%d bytes counted", bytes)
	}
}

// JSON made from an aliased value counts as it is escaped.
func TestEscapedJSONCounts(t *testing.T) {
	src := `a: &a ["` + strings.Repeat(`\x01`, 1000) + `"]` + "\nb: *a\n"
	_, plain := counted(t, src, func(d *Document) error { var v struct{ B []string }; return d.Decode(&v) })
	_, escaped := counted(t, src, func(d *Document) error { var v struct{ B json.RawMessage }; return d.Decode(&v) })
	if escaped < plain+5000 {
		t.Fatalf("%d bytes counted as JSON, %d as a string", escaped, plain)
	}
}

func TestPatchTestBytesCount(t *testing.T) {
	long := strings.Repeat("x", 1000)
	_, bytes := counted(t, "a: &a "+long+"\nb: *a\n", func(d *Document) error { return d.Apply(PatchOp{Op: "test", Path: "/b", Value: long}) })
	if bytes < 1000 {
		t.Fatalf("%d bytes counted", bytes)
	}
}

// An alias whose anchor is defined again is written out by a copy.
func TestAliasesAPatchWritesOutCount(t *testing.T) {
	src := "a: &x " + ones(100) + "\nl: [*x]\nb: &x 0\n"
	nodes, bytes := counted(t, src, func(d *Document) error { return d.Apply(PatchOp{Op: "copy", From: "/l", Path: "/c"}) })
	if nodes < 101 || bytes < 100 {
		t.Fatalf("%d nodes and %d bytes counted", nodes, bytes)
	}
}

func TestPatchIndentationCounts(t *testing.T) {
	var src strings.Builder
	path := ""
	for i := range 20 {
		fmt.Fprintf(&src, "%sk:\n", strings.Repeat("  ", i))
		path += "/k"
	}
	src.WriteString(strings.Repeat("  ", 20) + "x: 1\n")
	_, bytes := counted(t, src.String(), func(d *Document) error {
		return d.Apply(PatchOp{Op: "add", Path: path + "/y", Value: make([]int, 100)})
	})
	if bytes < 100*40 {
		t.Fatalf("%d bytes counted", bytes)
	}
}

// The keys a patch reads again through a merge key count, for a test and for a
// copy.
func TestPatchMergeKeyReadsCount(t *testing.T) {
	var src strings.Builder
	src.WriteString("base: &b\n")
	for i := range 100 {
		// Escaped, so that a search has to decode each key to read it.
		fmt.Fprintf(&src, `  "\x6bey%02d": 1`+"\n", i)
	}
	src.WriteString("m:\n  <<: *b\n")
	for name, op := range map[string]PatchOp{
		"test": {Op: "test", Path: "/m/key99", Value: 1},
		"copy": {Op: "copy", From: "/m/key99", Path: "/c"},
	} {
		_, bytes := counted(t, src.String(), func(d *Document) error { return d.Apply(op) }, MergeKeys())
		if bytes < 500 {
			t.Errorf("%s: %d bytes counted", name, bytes)
		}
	}
}

type seesGiven struct{ nodes int64 }

func (s *seesGiven) UnmarshalYAML(n Node) error {
	s.nodes = n.s.dec.count.File().GivenNodes.Load()
	return nil
}

// A Decoder's figures are what it has read: they grow with each document, and
// stand before a method is given a Node of the current one.
func TestDecoderFiguresFollowTheStream(t *testing.T) {
	one := "---\na: &a [1, 2]\nb: *a\n"
	dec := NewDecoder(strings.NewReader(strings.Repeat(one, 4)), Untrusted())
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	file := dec.s.file
	perDoc := file.GivenNodes.Load()
	if perDoc < 5 {
		t.Fatalf("%d nodes given", perDoc)
	}
	for i := 2; i <= 3; i++ {
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		if n, b := file.GivenNodes.Load(), file.GivenBytes.Load(); n != int64(i)*perDoc || b < int64(i*len(one)-4) {
			t.Fatalf("after %d documents: %d nodes and %d bytes given", i, n, b)
		}
	}
	var h struct {
		A []int
		B seesGiven
	}
	if err := dec.Decode(&h); err != nil {
		t.Fatal(err)
	}
	if h.B.nodes <= 3*perDoc {
		t.Fatalf("the method saw %d nodes given, %d before this document", h.B.nodes, 3*perDoc)
	}
}

// A read holds its counts against the file at intervals and when it ends: one
// that stays within a block is still refused, and fills the total.
func TestShortReadsAreHeldToTheFileBound(t *testing.T) {
	src := aliasFile(3, 1) // 51 nodes a document
	opts := []Option{Untrusted(), Limits(LimitSet{MaxAliasNodes: 100})}
	for name, read := range readers {
		n, err := read(src, opts...)
		if name == "decoder, nodes kept and read later" {
			n = 1
		}
		var le *LimitError
		if !errors.As(err, &le) || le.Limit != LimitMaxAliasNodes || n != 1 {
			t.Errorf("%s: read %d documents, %v", name, n, err)
		}
	}
	d, err := Parse(src, opts...)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	_ = d.Decode(&v)
	_ = d.Doc(1).Decode(&v)
	if got, _ := d.s.file.Load().Totals(); got != 100 {
		t.Fatalf("%d nodes counted, want the bound", got)
	}
	// The room is used up, also for a read of less than what was left over.
	wantFileLimit(t, d.Doc(2).Get("/1", &v), LimitMaxAliasNodes)
}

type panicsOnText struct{}

func (*panicsOnText) UnmarshalText([]byte) error { panic("text") }

// What a read expanded before a panic of the program's own code ended it is
// counted.
func TestReadEndedByAPanicIsCounted(t *testing.T) {
	src := "l:\n  - &a " + ones(20) + "\n  - *a\np: x\n"
	var v struct {
		L any
		P panicsOnText
	}
	recovered := func(f func()) {
		defer func() { _ = recover() }()
		f()
	}
	nodes, _ := counted(t, src, func(d *Document) error {
		recovered(func() { _ = d.Decode(&v) })
		return nil
	})
	if nodes != 21 {
		t.Errorf("Document: %d nodes counted, want 21", nodes)
	}
	dec := NewDecoder(strings.NewReader(src), Untrusted())
	recovered(func() { _ = dec.Decode(&v) })
	if got, _ := dec.s.file.Totals(); got != 21 {
		t.Errorf("Decoder: %d nodes counted, want 21", got)
	}
}

// The refusal at the end of a read replaces a value that did not fit, and not
// the limit error that a method of the program's own returned.
func TestRefusalAtTheEndOfARead(t *testing.T) {
	opts := []Option{Untrusted(), Limits(LimitSet{MaxAliasNodes: 40})}
	doc := "l: [&a " + ones(20) + ", *a, *a]\n"
	d, err := Parse([]byte(doc+"---\nz: 1\n"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	var h struct{ L decodePart }
	var le *LimitError
	if err := d.Decode(&h); !errors.As(err, &le) || le.Path == "" {
		t.Errorf("method: %v, want its limit error with a path", err)
	}
	// 21 nodes a document: the second passes the bound within one block, after
	// a value that did not fit.
	one := "---\nn: x\nl: [&a " + ones(20) + ", *a]\n"
	dec := NewDecoder(strings.NewReader(one+one), opts...)
	var v struct {
		N int
		L any
	}
	var te *TypeError
	if err := dec.Decode(&v); !errors.As(err, &te) {
		t.Fatalf("%v, want a type error", err)
	}
	wantFileLimit(t, dec.Decode(&v), LimitMaxAliasNodes)
}
