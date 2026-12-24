package oneyaml

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

// aliasDoc is a document whose aliases expand to n*51 nodes: a sequence of 50
// integers and n aliases of it.
func aliasDoc(n int) string {
	var b strings.Builder
	b.WriteString("- &a [")
	for i := range 50 {
		fmt.Fprintf(&b, "%d,", i)
	}
	b.WriteString("]\n")
	for range n {
		b.WriteString("- *a\n")
	}
	return b.String()
}

func aliasFile(docs, aliases int) []byte {
	return []byte(strings.Repeat("---\n"+aliasDoc(aliases), docs))
}

// readers are the ways to read every document of a file. Each returns how many
// documents it read and the first error.
var readers = map[string]func(src []byte, opts ...Option) (int, error){
	"decoder": func(src []byte, opts ...Option) (int, error) {
		dec := NewDecoder(strings.NewReader(string(src)), opts...)
		for n := 0; ; n++ {
			var v any
			if err := dec.Decode(&v); err == io.EOF {
				return n, nil
			} else if err != nil {
				return n, err
			}
		}
	},
	"document": func(src []byte, opts ...Option) (int, error) {
		return readDocument(src, opts, func(d *Document) error { var v any; return d.Decode(&v) })
	},
	"document typed, last first": func(src []byte, opts ...Option) (int, error) {
		d, err := Parse(src, opts...)
		if err != nil {
			return 0, err
		}
		for i := d.Len() - 1; i >= 0; i-- {
			var v [][]int
			if err := d.Doc(i).Decode(&v); err != nil {
				return d.Len() - 1 - i, err
			}
		}
		return d.Len(), nil
	},
	"get": func(src []byte, opts ...Option) (int, error) {
		return readDocument(src, opts, func(d *Document) error { var v any; return d.Get("", &v) })
	},
	"node": func(src []byte, opts ...Option) (int, error) {
		return readDocument(src, opts, func(d *Document) error {
			var n Node
			if err := d.Get("", &n); err != nil {
				return err
			}
			var v any
			return n.Decode(&v)
		})
	},
	"decoder into hooks": func(src []byte, opts ...Option) (int, error) {
		dec := NewDecoder(strings.NewReader(string(src)), opts...)
		for n := 0; ; n++ {
			var v ownReader
			if err := dec.Decode(&v); err == io.EOF {
				return n, nil
			} else if err != nil {
				return n, err
			}
		}
	},
	"decoder, nodes kept and read later": func(src []byte, opts ...Option) (int, error) {
		dec := NewDecoder(strings.NewReader(string(src)), opts...)
		var kept []lateReader
		for {
			var k lateReader
			if err := dec.Decode(&k); err == io.EOF {
				break
			} else if err != nil {
				return 0, err
			}
			kept = append(kept, k)
		}
		for n, k := range kept {
			var v any
			if err := k.n.Decode(&v); err != nil {
				return n, err
			}
		}
		return len(kept), nil
	},
}

func readDocument(src []byte, opts []Option, read func(*Document) error) (int, error) {
	d, err := Parse(src, opts...)
	if err != nil {
		return 0, err
	}
	for i := range d.Len() {
		if err := read(d.Doc(i)); err != nil {
			return i, err
		}
	}
	return d.Len(), nil
}

// ownReader reads itself through the Node it is given.
type ownReader struct{ v any }

func (o *ownReader) UnmarshalYAML(n Node) error { return n.Decode(&o.v) }

// lateReader keeps its Node.
type lateReader struct{ n Node }

func (k *lateReader) UnmarshalYAML(n Node) error { k.n = n; return nil }

func wantFileLimit(t *testing.T, err error, limit Limit) {
	t.Helper()
	var le *LimitError
	if !errors.As(err, &le) {
		t.Fatalf("error = %v, want a *LimitError", err)
	}
	if le.Limit != limit || !strings.Contains(err.Error(), "whole-file") || le.Option != "Limits ("+string(limit)+")" {
		t.Fatalf("error = %v (limit %s), want the whole-file %s", err, le.Limit, limit)
	}
}

// Each document expands 1,020 nodes, a hundredth of the untrusted bound; 120 of
// them go past it together.
func TestUntrustedAliasBoundCoversTheFile(t *testing.T) {
	src := aliasFile(120, 20)
	derived := UntrustedLimits()
	derived.MaxDepth = 50
	defaults := DefaultLimits()
	defaults.MaxAliasNodes = 100_000
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			for _, opts := range [][]Option{
				{Untrusted()},
				{Limits(derived)},
				{Untrusted(), Limits(LimitSet{MaxDepth: 50})},
				{Untrusted(), Limits(DefaultLimits()), Limits(LimitSet{MaxAliasNodes: 100_000})},
			} {
				n, err := read(src, opts...)
				wantFileLimit(t, err, LimitMaxAliasNodes)
				if n >= 100 {
					t.Fatalf("read %d documents before the refusal", n)
				}
			}
			for _, opts := range [][]Option{
				nil,
				{Limits(defaults)},
				{Limits(LimitSet{MaxAliasNodes: 100_000})},
				{Untrusted(), Limits(LimitSet{MaxAliasNodes: 500_000})},
				{Untrusted(), NoLimits(), Limits(LimitSet{MaxAliasNodes: 100_000})},
			} {
				if n, err := read(src, opts...); err != nil || n != 120 {
					t.Fatalf("read %d documents, %v", n, err)
				}
			}
			// A few small aliases in every one of many documents.
			if n, err := read(aliasFile(120, 2), Untrusted()); err != nil || n != 120 {
				t.Fatalf("small aliases: read %d documents, %v", n, err)
			}
			// One document just under the bound.
			if n, err := read(aliasFile(1, 1900), Untrusted()); err != nil || n != 1 {
				t.Fatalf("one document: read %d, %v", n, err)
			}
		})
	}
}

// The bytes are shared as the nodes are: scalars here, written-out tags below.
func TestUntrustedAliasByteBoundCoversTheFile(t *testing.T) {
	scalars := []byte(strings.Repeat("---\n- &a "+strings.Repeat("x", 10_000)+"\n"+strings.Repeat("- *a\n", 10), 200))
	tags := []byte(strings.Repeat("%TAG !e! tag:example.com,2000:"+strings.Repeat("x", 1000)+"/\n---\n"+strings.Repeat("- !e!a v\n", 100)+"...\n", 100))
	for name, src := range map[string][]byte{"scalars": scalars, "tags": tags} {
		for how, read := range readers {
			if how == "document typed, last first" {
				continue
			}
			t.Run(name+"/"+how, func(t *testing.T) {
				_, err := read(src, Untrusted())
				wantFileLimit(t, err, LimitMaxAliasBytes)
				if _, err := read(src); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// The bound follows what the file has given: twice its nodes, not twice those of
// one document.
func TestUntrustedFileBoundGrowsWithTheFile(t *testing.T) {
	plain := "---\n[" + strings.Repeat("1,", 1000) + "]\n"
	src := []byte(strings.Repeat(plain, 200) + string(aliasFile(150, 20)))
	for name, read := range readers {
		if name == "document typed, last first" {
			continue
		}
		if n, err := read(src, Untrusted()); err != nil || n != 350 {
			t.Errorf("%s: read %d documents, %v", name, n, err)
		}
	}
}

// A file of one document has nothing to share.
func TestOneDocumentCanBeReadAgain(t *testing.T) {
	d, err := Parse([]byte(aliasDoc(1200)), Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUntrustedOnAReadOfADefaultDocument(t *testing.T) {
	_, err := readDocument(aliasFile(120, 20), nil, func(d *Document) error { var v any; return d.Decode(&v, Untrusted()) })
	wantFileLimit(t, err, LimitMaxAliasNodes)
}

// optioned decodes itself with an option of its own.
type optioned struct{ v any }

func (o *optioned) UnmarshalYAML(n Node) error { return n.Decode(&o.v, KnownFields()) }

// Options given inside a hook bound that decode; they do not turn the caller's
// bound on the file into a bound of one document.
func TestHookOptionsKeepTheFileBound(t *testing.T) {
	plain := "---\n[" + strings.Repeat("1,", 1000) + "]\n"
	src := strings.Repeat(plain, 200) + string(aliasFile(150, 20))
	dec := NewDecoder(strings.NewReader(src), Untrusted())
	for {
		var v optioned
		if err := dec.Decode(&v); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPatchesAndCopiesShareTheFileBound(t *testing.T) {
	// Ten documents, each with a value that is 100 aliases: 5,100 nodes to write
	// out or to compare.
	src := []byte(strings.Repeat("---\nb: &a ["+strings.Repeat("1,", 50)+"]\nl: ["+strings.Repeat("*a,", 100)+"]\n", 40))
	want := make([]any, 100)
	for i := range want {
		item := make([]any, 50)
		for j := range item {
			item[j] = 1
		}
		want[i] = item
	}
	ops := map[string]func(d *Document, i int) error{
		"test": func(d *Document, i int) error { return d.Doc(i).Apply(PatchOp{Op: "test", Path: "/l", Value: want}) },
		"set a node": func(d *Document, i int) error {
			var n Node
			if err := d.Doc(i).Get("/l", &n); err != nil {
				return err
			}
			out, err := Parse([]byte("x: 0\n"))
			if err != nil {
				return err
			}
			return out.Set("/x", n)
		},
	}
	for name, op := range ops {
		for _, untrusted := range []bool{true, false} {
			var opts []Option
			if untrusted {
				opts = append(opts, Untrusted())
			}
			d, err := Parse(src, opts...)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; err == nil && i < d.Len(); i++ {
				err = op(d, i)
			}
			if !untrusted {
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				continue
			}
			wantFileLimit(t, err, LimitMaxAliasNodes)
		}
	}
}

func TestPatchCopiedBytesShareTheFileBound(t *testing.T) {
	// Every document copies 1 MiB, well under the bound of one patch.
	src := []byte(strings.Repeat("---\na: "+strings.Repeat("x", 1<<10)+"\n", 20))
	opts := []Option{Untrusted(), Limits(LimitSet{MaxAliasBytes: 8 << 10})}
	d, err := Parse(src, opts...)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; err == nil && i < d.Len(); i++ {
		err = d.Doc(i).Apply(PatchOp{Op: "copy", From: "/a", Path: "/b"})
	}
	wantFileLimit(t, err, LimitMaxAliasBytes)
}

// Callers are not promised concurrent reads, but the counts stay exact if they
// happen: no charge is lost and the total never passes the bound. Run with -race.
func TestConcurrentDecodesShareTheFileBound(t *testing.T) {
	const workers = 8
	// Tags under a declared handle make each decode use a tag parser.
	one := "%TAG !e! tag:example.com,2000:\n---\n" + aliasDoc(20) + "- !e!x y\n...\n"
	src := []byte(strings.Repeat(one, 200))
	for _, tc := range []struct {
		opts        []Option
		min, max    int
		maxNodes    int64
		exactCounts bool
	}{
		// 98 documents of 1,020 nodes fit; each worker may hold a part of one
		// more when the bound is reached.
		{opts: []Option{Untrusted()}, min: 98 - workers, max: 98, maxNodes: 100_000},
		{opts: []Option{Untrusted(), Limits(LimitSet{MaxAliasNodes: 1_000_000})}, min: 200, max: 200, maxNodes: 204_000, exactCounts: true},
	} {
		d, err := Parse(src, tc.opts...)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		read := 0
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := w; i < d.Len(); i += workers {
					var v any
					err := d.Doc(i).Decode(&v)
					if err != nil && !errors.Is(err, ErrMaxAliasNodes) {
						t.Error(err)
					}
					if err == nil {
						mu.Lock()
						read++
						mu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		if read < tc.min || read > tc.max {
			t.Errorf("read %d documents, want %d to %d", read, tc.min, tc.max)
		}
		if got, _ := d.s.file.Load().Totals(); got > tc.maxNodes || tc.exactCounts && got != tc.maxNodes {
			t.Errorf("counted %d nodes, bound %d", got, tc.maxNodes)
		}
	}
}

// repeats is an honest file of three documents, each with one value used twice.
func repeats() []byte {
	return []byte(strings.Repeat("---\na: &a ["+strings.Repeat("1,", 99)+"1]\nb: *a\n", 3))
}

// What a program repeats itself does not add up: nothing in the file changes.
func TestReadingADocumentAgainAddsNothing(t *testing.T) {
	d, err := Parse(repeats(), Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		var v any
		if err := d.Doc(i % 3).Decode(&v); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if err := d.Doc(i%3).Get("/b", &v); err != nil {
			t.Fatalf("get %d: %v", i, err)
		}
	}
}

func TestPatchingADocumentAgainAddsNothing(t *testing.T) {
	d, err := Parse(repeats(), Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	other, err := Parse([]byte("x: 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := make([]any, 100)
	for i := range want {
		want[i] = 1
	}
	for i := range 1000 {
		doc := d.Doc(i % 3)
		// A test through an alias, a copy of an aliased value and a removal of
		// it, so that the document stays as it was.
		err := doc.Apply(PatchOp{Op: "test", Path: "/b", Value: want}, PatchOp{Op: "copy", From: "/b", Path: "/c"}, PatchOp{Op: "remove", Path: "/c"})
		if err != nil {
			t.Fatalf("patch %d: %v", i, err)
		}
		var n Node
		if err := doc.Get("/b", &n); err != nil {
			t.Fatal(err)
		}
		if err := other.Set("/x", n); err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}
}

// The total is the sum of the largest single read of each document, whatever the
// order and however often they are read, on one goroutine or many.
func TestFileTotalIsTheLargestReadOfEachDocument(t *testing.T) {
	src := []byte("---\n" + aliasDoc(10) + "---\n" + aliasDoc(30) + "---\n" + aliasDoc(20))
	var want int64
	for i, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 1, 0, 2, 1, 0}} {
		d, err := Parse(src, Untrusted())
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range order {
			var v any
			// A part first: the whole then adds only what it goes beyond that.
			if err := d.Doc(doc).Get("/1", &v); err != nil {
				t.Fatal(err)
			}
			if err := d.Doc(doc).Decode(&v); err != nil {
				t.Fatal(err)
			}
		}
		got, _ := d.s.file.Load().Totals()
		if i == 0 {
			want = got
			if want != 60*51 {
				t.Fatalf("counted %d nodes, want %d", want, 60*51)
			}
		}
		if got != want {
			t.Fatalf("order %v counted %d nodes, want %d", order, got, want)
		}
	}

	d, err := Parse(src, Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 60 {
				var v any
				if err := d.Doc((w + i) % 3).Decode(&v); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if got, _ := d.s.file.Load().Totals(); got != want {
		t.Fatalf("concurrent reads counted %d nodes, want %d", got, want)
	}
}

// Methods that decode a value whose anchor is outside it use the stream's index
// of anchors, which overlapping reads must not build into each other. Run with
// -race.
func TestOverlappingReadsShareTheAnchorIndex(t *testing.T) {
	src := []byte(strings.Repeat("---\na: &a [1]\nl: [*a]\n", 8))
	// The index is built by the first read that needs it, so each Document gives
	// one chance for two reads to meet there.
	for range 200 {
		d, err := Parse(src)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				var v struct{ L ownReader }
				if err := d.Doc(w).Decode(&v); err != nil {
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
}
