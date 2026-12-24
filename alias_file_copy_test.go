package oneyaml

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func ones(n int) string { return "[" + strings.Repeat("1,", n-1) + "1]" }

// What patches copy makes the file larger, but never raises the limits on the
// whole file: reading it afterwards is held to the file as it was parsed.
func TestPatchCopiesDoNotRaiseTheFileBound(t *testing.T) {
	// Each document reads 60,060 nodes through its aliases.
	doc := "---\na: &a " + ones(1000) + "\nu: [" + strings.Repeat("*a,", 59) + "*a]\n"
	d, err := Parse([]byte(strings.Repeat(doc, 2)), Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	nodes, size := len(d.s.tree.Nodes), len(d.s.src)
	for i := range d.Len() {
		// A hundred thousand copied nodes, and an alias copied with them.
		for j := range 100 {
			err := d.Doc(i).Apply(PatchOp{Op: "copy", From: "/a", Path: fmt.Sprintf("/c%d", j)}, PatchOp{Op: "copy", From: "/u/0", Path: "/d"})
			if err != nil {
				if !errors.Is(err, ErrMaxAliasNodes) {
					t.Fatal(err)
				}
				break
			}
		}
	}
	if 2*len(d.s.tree.Nodes) < 400_000 {
		t.Fatalf("the copies made only %d nodes", len(d.s.tree.Nodes))
	}
	for i := 0; err == nil && i < d.Len(); i++ {
		var v any
		err = d.Doc(i).Decode(&v)
	}
	wantFileLimit(t, err, LimitMaxAliasNodes)
	var le *LimitError
	if errors.As(err, &le); le.Max != max(100_000, 2*nodes) {
		t.Fatalf("bound %d, want the figure of the file as parsed", le.Max)
	}
	f := d.s.file.Load()
	if f.GivenNodes.Load() != int64(nodes) || f.GivenBytes.Load() != int64(size) {
		t.Fatalf("given %d nodes and %d bytes, parsed %d and %d", f.GivenNodes.Load(), f.GivenBytes.Load(), nodes, size)
	}
}

// A copy counts its nodes against the file, not only its text.
func TestPatchCopiedNodesCount(t *testing.T) {
	src := []byte(strings.Repeat("---\na: "+ones(1000)+"\n", 2))
	d, err := Parse(src, Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := d.Doc(i).Apply(PatchOp{Op: "copy", From: "/a", Path: "/b"}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := d.s.file.Load().Totals(); got != 2002 {
		t.Fatalf("%d nodes counted, want 2002", got)
	}
}

// A patch refused at a late step is undone, and so is what it had counted and
// what it had added to the figures.
func TestRefusedPatchLeavesNothingCounted(t *testing.T) {
	src := []byte(strings.Repeat("---\na: &a "+ones(1000)+"\nb: *a\nm: &m {k: 1}\nn: *m\n", 2))
	fail := PatchOp{Op: "test", Path: "/b/0", Value: 2}
	copyIt := PatchOp{Op: "copy", From: "/a", Path: "/c"}
	add := PatchOp{Op: "add", Path: "/w", Value: strings.Repeat("x", 1<<20)}
	for name, patch := range map[string]func(d *Document) error{
		"apply": func(d *Document) error { return d.Apply(add, copyIt, fail) },
		"node value": func(d *Document) error {
			var n Node
			if err := d.Get("/a", &n); err != nil {
				return err
			}
			return d.Apply(PatchOp{Op: "add", Path: "/w", Value: n}, fail)
		},
		"text": func(d *Document) error {
			return d.ApplyPatch([]byte(`[{"op":"add","path":"/w","value":1},{"op":"copy","from":"/a","path":"/c"},{"op":"test","path":"/b/0","value":2}]`))
		},
		"merge": func(d *Document) error {
			return d.ApplyMergePatch([]byte(`{"w":"` + strings.Repeat("x", 1<<20) + `","n":{"x":1}}`))
		},
	} {
		for _, counted := range []bool{false, true} {
			d, err := Parse(src, Untrusted())
			if err != nil {
				t.Fatal(err)
			}
			if counted {
				if err := d.Apply(PatchOp{Op: "test", Path: "/b/0", Value: 1}); err != nil {
					t.Fatal(err)
				}
			}
			var nodes, size, givenNodes, givenBytes int64
			givenNodes, givenBytes = int64(len(d.s.tree.Nodes)), int64(len(d.s.src))
			if f := d.s.file.Load(); f != nil {
				nodes, size = f.Totals()
			}
			if err := patch(d); err == nil {
				t.Fatalf("%s: the patch was applied", name)
			}
			if d.s.writtenNodes != 0 || d.s.writtenBytes != 0 {
				t.Fatalf("%s: %d nodes and %d bytes kept as written", name, d.s.writtenNodes, d.s.writtenBytes)
			}
			f := d.s.file.Load()
			if f == nil {
				continue
			}
			if n, b := f.Totals(); n != nodes || b != size || f.GivenNodes.Load() != givenNodes || f.GivenBytes.Load() != givenBytes {
				t.Fatalf("%s: counted %d, %d given %d, %d; want %d, %d given %d, %d", name, n, b, f.GivenNodes.Load(), f.GivenBytes.Load(), nodes, size, givenNodes, givenBytes)
			}
		}
	}
}

// A Node of the same file that is written back is a copy from the file, not
// something the program has written.
func TestOwnNodesAreNotWritten(t *testing.T) {
	d, err := Parse([]byte("a: "+ones(1000)+"\n---\nb: 1\n"), Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	var n Node
	if err := d.Get("/a", &n); err != nil {
		t.Fatal(err)
	}
	if err := d.Set("/b", n); err != nil {
		t.Fatal(err)
	}
	if err := d.Get("/a", &n); err != nil {
		t.Fatal(err)
	}
	if err := d.Apply(PatchOp{Op: "add", Path: "/c", Value: &n}); err != nil {
		t.Fatal(err)
	}
	if d.s.writtenNodes != 0 || d.s.writtenBytes != 0 {
		t.Fatalf("%d nodes and %d bytes counted as written", d.s.writtenNodes, d.s.writtenBytes)
	}
}
