package oneyaml_test

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	oneyaml "oneyaml.dev/go"
)

// handleDoc is a document that declares a %TAG prefix of prefix bytes and uses
// its handle on n entries, so the written-out tags come to about prefix*n bytes.
func handleDoc(prefix, n int, item string) []byte {
	var b bytes.Buffer
	b.WriteString("%TAG !e! tag:x," + strings.Repeat("a", prefix) + "\n---\n")
	for i := range n {
		fmt.Fprintf(&b, item, i)
	}
	return b.Bytes()
}

type ownNode struct{ tags []string }

func (o *ownNode) UnmarshalYAML(n oneyaml.Node) error {
	for c := range n.Items() {
		t, _ := c.ExplicitTag()
		o.tags = append(o.tags, t)
	}
	return nil
}

func wantTagLimit(t *testing.T, err error, where string) {
	t.Helper()
	var le *oneyaml.LimitError
	if !errors.As(err, &le) || le.Limit != oneyaml.LimitMaxAliasBytes || !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("got %.200v, want a MaxAliasBytes limit error", err)
	}
	if !strings.Contains(le.What, where) {
		t.Errorf("What = %q, want it to hold %q", le.What, where)
	}
}

// Tags written with a declared handle count, written out, against the alias byte
// limit on every way of reading, and are refused before they are built.
func TestWrittenOutTagsCountAgainstAliasBytes(t *testing.T) {
	// Far more written-out tag text than the bound allows.
	full := handleDoc(200_000, 4000, "- !e!t%d v\n")
	decode := func(in []byte, v any, opts ...oneyaml.Option) error {
		return oneyaml.NewDecoder(bytes.NewReader(in), opts...).Decode(v)
	}
	routes := map[string]func(...oneyaml.Option) error{
		"any": func(o ...oneyaml.Option) error { var v any; return oneyaml.Unmarshal(full, &v, o...) },
		"typed": func(o ...oneyaml.Option) error {
			var v []string
			return oneyaml.Unmarshal(full, &v, o...)
		},
		"decoder": func(o ...oneyaml.Option) error { var v any; return decode(full, &v, o...) },
		"hook":    func(o ...oneyaml.Option) error { var v ownNode; return oneyaml.Unmarshal(full, &v, o...) },
		"parse":   func(o ...oneyaml.Option) error { _, err := oneyaml.Parse(full, o...); return err },
		"parse with a document bound": func(o ...oneyaml.Option) error {
			_, err := oneyaml.Parse(full, append(o, oneyaml.Limits(oneyaml.LimitSet{MaxDocuments: 5}))...)
			return err
		},
	}
	for name, read := range routes {
		for preset, opts := range map[string][]oneyaml.Option{"default": nil, "untrusted": {oneyaml.Untrusted()}} {
			t.Run(name+"/"+preset, func(t *testing.T) {
				var err error
				if got := allocatedBy(func() { err = read(opts...) }) >> 20; got > 200 {
					t.Errorf("allocated %d MiB", got)
				}
				wantTagLimit(t, err, "written-out tag bytes (line ")
			})
		}
	}
}

// The bound is the alias byte bound: it is raised, removed and shared with what
// aliases use in the same way.
func TestWrittenOutTagsShareTheAliasBytes(t *testing.T) {
	limit := func(n int) oneyaml.Option { return oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: n}) }
	// Ten tags of 1006+2 bytes: 10,080 bytes written out.
	in := handleDoc(1000, 10, "- !e!t%d v\n")
	var v any
	for _, o := range []oneyaml.Option{oneyaml.NoLimits(), limit(oneyaml.NoBound), limit(11_000)} {
		if err := oneyaml.Unmarshal(in, &v, o); err != nil {
			t.Fatal(err)
		}
		if _, err := oneyaml.Parse(in, o); err != nil {
			t.Fatal(err)
		}
	}
	// The tag that goes over is the tenth, on line 12.
	exact := []oneyaml.Option{limit(10_000), oneyaml.Limits(oneyaml.LimitSet{MaxAliasNodes: 100})}
	wantTagLimit(t, oneyaml.Unmarshal(in, &v, exact...), "(line 12, column 3)")
	_, err := oneyaml.Parse(in, exact...)
	wantTagLimit(t, err, "(line 12, column 3)")

	// A later document of a stream is named by its line in the stream.
	dec := oneyaml.NewDecoder(bytes.NewReader(append([]byte("a: 1\n...\n"), in...)), exact...)
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	wantTagLimit(t, dec.Decode(&v), "(line 14, column 3)")

	// Options of one read apply to a Document parsed without them.
	doc, err := oneyaml.Parse(in)
	if err != nil {
		t.Fatal(err)
	}
	wantTagLimit(t, doc.Decode(&v, exact...), "written-out tag bytes")
	var o ownNode
	wantTagLimit(t, doc.Decode(&o, exact...), "written-out tag bytes")

	// Tags and aliases add up: 5,040 bytes of tags and 6,000 of aliases.
	mixed := append(handleDoc(1000, 5, "- !e!t%d v\n"), "- &s "+strings.Repeat("s", 1000)+"\n"+strings.Repeat("- *s\n", 6)...)
	if err := oneyaml.Unmarshal(mixed, &v, limit(12_000)); err != nil {
		t.Fatal(err)
	}
	wantTagLimit(t, oneyaml.Unmarshal(mixed, &v, limit(10_000)), "alias expansion bytes")
}

// An alias writes the tag of what it repeats out again, however the tag is
// spelled.
func TestAliasedTagsCountAgainstAliasBytes(t *testing.T) {
	long := strings.Repeat("a", 100_000)
	for name, head := range map[string]string{
		"handle":        "%TAG !e! tag:x," + long + "\n---\n- &a !e!t v\n",
		"verbatim":      "- &a !<tag:x," + long + "> v\n",
		"shorthand":     "- &a !" + long + " v\n",
		"on a sequence": "- &a !<tag:x," + long + "> []\n",
	} {
		t.Run(name, func(t *testing.T) {
			in := []byte(head + strings.Repeat("- *a\n", 8000))
			for route, v := range map[string]any{"any": new(any), "nodes": new([]ownNode)} {
				var err error
				if got := allocatedBy(func() { err = oneyaml.Unmarshal(in, v) }) >> 20; got > 400 {
					t.Errorf("%s: allocated %d MiB", route, got)
				}
				if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
					t.Errorf("%s: got %.200v", route, err)
				}
			}
		})
	}
}

// Short tags that an alias repeats add nothing to the alias bytes.
func TestAliasedShortTagsDoNotCount(t *testing.T) {
	in := []byte("- &a !!str v\n" + strings.Repeat("- *a\n", 100))
	var v []string
	// 100 aliases, each a value and an anchor name of one byte.
	if err := oneyaml.Unmarshal(in, &v, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 200})); err != nil {
		t.Fatal(err)
	}
}

// Patches meet the same bound: patch text is held to it, and so are the tags a
// copy writes out.
func TestPatchedTagsCountAgainstAliasBytes(t *testing.T) {
	core := "%TAG !e! tag:yaml.org,2002:" + strings.Repeat("a", 200_000) + "\n---\n"
	doc, err := oneyaml.Parse([]byte("a: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	text := core + "- op: add\n  path: /b\n  value: [" + strings.Repeat("!e!t v, ", 4000) + "]\n"
	if got := allocatedBy(func() { err = doc.ApplyPatch([]byte(text)) }) >> 20; got > 200 {
		t.Errorf("allocated %d MiB", got)
	}
	wantTagLimit(t, err, "written-out tag bytes")

	// Ten tags of 200 KB written out: the document is within the bound, and
	// each copy adds 2 MB of tag text.
	src := []byte(core + "s: [" + strings.Repeat("!e!t v, ", 10) + "]\n")
	if doc, err = oneyaml.Parse(src, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 5 << 20})); err != nil {
		t.Fatal(err)
	}
	var ops []string
	for i := range 40 {
		ops = append(ops, fmt.Sprintf(`{"op":"copy","from":"/s","path":"/c%d"}`, i))
	}
	err = doc.ApplyPatch([]byte("[" + strings.Join(ops, ",") + "]"))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("copy: got %.200v", err)
	}
	if !bytes.Equal(doc.Bytes(), src) {
		t.Error("a refused patch changed the document")
	}
	if err := doc.ApplyPatch([]byte("[" + ops[0] + "]")); err != nil {
		t.Fatalf("one copy: %.200v", err)
	}
}

// The tag of a copied value is copied text, however the tag is spelled.
func TestCopiedTagsCountAgainstAliasBytes(t *testing.T) {
	src := []byte("s: !!" + strings.Repeat("a", 200_000) + " v\n")
	doc, err := oneyaml.Parse(src, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 3 << 20}))
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for i := range 40 {
		ops = append(ops, fmt.Sprintf(`{"op":"copy","from":"/s","path":"/c%d"}`, i))
	}
	err = doc.ApplyPatch([]byte("[" + strings.Join(ops, ",") + "]"))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) || !bytes.Equal(doc.Bytes(), src) {
		t.Fatalf("got %.200v", err)
	}
}

// Parse returns the whole stream, so the whole stream has one bound: documents
// that are each within it are refused once their sum goes over.
func TestParseCountsTagTextOverTheStream(t *testing.T) {
	// Eight documents, about 390 KB, each writing out 64 MB of tags.
	one := append(handleDoc(23_000, 2800, "- !e!t%d v\n"), "...\n"...)
	in := bytes.Repeat(one, 8)
	for _, opts := range [][]oneyaml.Option{nil, {oneyaml.Untrusted()}} {
		var err error
		if got := allocatedBy(func() { _, err = oneyaml.Parse(in, opts...) }) >> 20; got > 100 {
			t.Errorf("allocated %d MiB", got)
		}
		wantTagLimit(t, err, "written-out tag bytes (line ")
	}
	// Reading one document at a time counts each on its own.
	if _, err := oneyaml.Parse(one); err != nil {
		t.Fatal(err)
	}
	dec := oneyaml.NewDecoder(bytes.NewReader(in))
	for i := range 2 {
		var v []string
		if err := dec.Decode(&v); err != nil {
			t.Fatal(i, err)
		}
	}
}

// A long stream of documents that each declare %TAG is ordinary input.
func TestManyTaggedDocumentsLoad(t *testing.T) {
	const prefix = "https://schemas.example.com/organisations/platform-engineering/inventory/resources/v2024-06-01/"
	const docs = 2000
	var b strings.Builder
	for i := range docs {
		fmt.Fprintf(&b, "%%TAG !r! %s\n--- !r!Deployment\nname: app-%d\nparts:\n- !r!Service a\n- !r!ConfigMap b\n...\n", prefix, i)
	}
	in := []byte(b.String())
	for _, opts := range [][]oneyaml.Option{nil, {oneyaml.Untrusted()}} {
		doc, err := oneyaml.Parse(in, opts...)
		if err != nil || doc.Len() != docs {
			t.Fatal(err)
		}
		if tag, _ := doc.Doc(docs - 1).Root().ExplicitTag(); tag != prefix+"Deployment" {
			t.Fatal(tag)
		}
		dec := oneyaml.NewDecoder(bytes.NewReader(in), opts...)
		for i := range docs {
			var v map[string]any
			if err := dec.Decode(&v); err != nil {
				t.Fatal(i, err)
			}
		}
	}
}

// Writing aliases out repeats the tags they stand for, and is refused before
// any of that text is built.
func TestWritingAliasesOutCountsTags(t *testing.T) {
	long := "!!" + strings.Repeat("a", 100_000)
	handled := "%TAG !e! tag:yaml.org,2002:" + strings.Repeat("a", 100_000) + "\n---\n"
	for name, src := range map[string]string{
		"literal": "s:\n- &a " + long + " v\n" + strings.Repeat("- *a\n", 4000),
		"handle":  handled + "s:\n- &a !e!t v\n" + strings.Repeat("- *a\n", 4000),
	} {
		// A second definition of the anchor makes a copy write the aliases out.
		src += "z: &a 1\n"
		for op, do := range map[string]func(d *oneyaml.Document) error{
			"set": func(d *oneyaml.Document) error { n, _ := d.Root().Find("s"); return d.Set("/t", n) },
			"add": func(d *oneyaml.Document) error {
				n, _ := d.Root().Find("s")
				return d.Apply(oneyaml.PatchAdd("/t", n))
			},
			"copy": func(d *oneyaml.Document) error {
				return d.ApplyPatch([]byte(`[{"op":"copy","from":"/s","path":"/t"}]`))
			},
			"move": func(d *oneyaml.Document) error {
				return d.ApplyPatch([]byte(`[{"op":"move","from":"/s","path":"/t"}]`))
			},
		} {
			t.Run(name+"/"+op, func(t *testing.T) {
				d, err := oneyaml.Parse([]byte(src), oneyaml.Untrusted())
				if err != nil {
					t.Fatal(err)
				}
				if got := allocatedBy(func() { err = do(d) }) >> 20; got > 100 {
					t.Errorf("allocated %d MiB", got)
				}
				if !errors.Is(err, oneyaml.ErrMaxAliasBytes) || string(d.Bytes()) != src {
					t.Errorf("got %.200v, document %d bytes", err, len(d.Bytes()))
				}
			})
		}
	}
}

type inventory struct{ items []inventoryItem }
type inventoryItem struct{ kind string }

func (l *inventory) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&l.items) }
func (i *inventoryItem) UnmarshalYAML(n oneyaml.Node) error {
	i.kind, _ = n.ExplicitTag()
	var f map[string]string
	return n.Decode(&f)
}

// A tag is counted once however many hooks read the node that carries it.
func TestNestedHooksCountTagsOnce(t *testing.T) {
	in := handleDoc(100, 1000, "- !e!Item%d\n  name: x\n")
	// About 115 KB written out.
	bound := oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 150_000})
	var v inventory
	if err := oneyaml.Unmarshal(in, &v, bound); err != nil || len(v.items) != 1000 {
		t.Fatal(len(v.items), err)
	}
	d, err := oneyaml.Parse(in, bound)
	if err != nil {
		t.Fatal(err)
	}
	v = inventory{}
	if err := d.Decode(&v); err != nil || len(v.items) != 1000 {
		t.Fatal(len(v.items), err)
	}
}

// An edit cannot add tags under a prefix the document declares past the bound:
// the result must read back under the same options.
func TestEditsCountAddedTags(t *testing.T) {
	src := []byte("%TAG !! tag:yaml.org,2002:" + strings.Repeat("a", 20_000) + "\n---\na: 1\n")
	opt := oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 1 << 20})
	for name, do := range map[string]func(d *oneyaml.Document) error{
		"patch": func(d *oneyaml.Document) error {
			return d.ApplyPatch([]byte("- op: add\n  path: /b\n  value: [" + strings.Repeat("!!t v, ", 4000) + "]\n"))
		},
		"set": func(d *oneyaml.Document) error { return d.Set("/b", bytes.Fields([]byte(strings.Repeat("x ", 4000)))) },
		"one at a time": func(d *oneyaml.Document) error {
			for i := range 4000 {
				if err := d.Set(fmt.Sprintf("/b%d", i), []byte("x")); err != nil {
					if _, perr := oneyaml.Parse(d.Bytes(), opt); perr != nil {
						return perr
					}
					if i < 40 {
						return fmt.Errorf("refused after only %d: %w", i, err)
					}
					return err
				}
			}
			return nil
		},
	} {
		d, err := oneyaml.Parse(src, opt)
		if err != nil {
			t.Fatal(err)
		}
		if err := do(d); !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
			t.Errorf("%s: got %.200v", name, err)
		}
		if _, err := oneyaml.Parse(d.Bytes(), opt); err != nil {
			t.Errorf("%s: the edited document does not read back: %.200v", name, err)
		}
	}
	// A move adds nothing, and removing makes room again. The bound is what the
	// 101 tags of the document come to.
	full := []byte("%TAG !! tag:yaml.org,2002:\n---\nm:\n  s: !!binary eA==\n  t:\n" + strings.Repeat("  - !!binary eA==\n", 100))
	d, err := oneyaml.Parse(full, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 101 * len("tag:yaml.org,2002:binary")}))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := d.ApplyPatch([]byte(`[{"op":"move","from":"/m/t","path":"/m/u"},{"op":"move","from":"/m/u","path":"/m/t"}]`)); err != nil {
			t.Fatal(i, err)
		}
		if err := d.Set("/b", []byte("x")); !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
			t.Fatal(i, err)
		}
	}
	if err := d.ApplyPatch([]byte(`[{"op":"remove","path":"/m/s"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := d.Set("/b", []byte("x")); err != nil {
		t.Fatal(err)
	}
}

// A document parsed without bounds takes a YAML patch without bounds.
func TestUnboundedDocumentTakesUnboundedYAMLPatch(t *testing.T) {
	patch := []byte("%TAG !e! tag:yaml.org,2002:" + strings.Repeat("a", 70_000) + "\n---\n- op: add\n  path: /b\n  value: [" + strings.Repeat("!e!t v, ", 1000) + "]\n")
	for _, o := range []oneyaml.Option{oneyaml.NoLimits(), oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: oneyaml.NoBound})} {
		d, err := oneyaml.Parse([]byte("a: 1\n"), o)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.ApplyPatch(patch); err != nil {
			t.Fatalf("%.200v", err)
		}
	}
}

// A move adds nothing to a document whose tags it leaves as they are.
func TestMoveIsNotChargedAsGrowth(t *testing.T) {
	src := []byte("%TAG !e! tag:x,2000:\n---\ns:\n" + strings.Repeat("- !!binary eA==\n", 200))
	d, err := oneyaml.Parse(src, oneyaml.Limits(oneyaml.LimitSet{MaxInputBytes: len(src) + 1000}))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyPatch([]byte(`[{"op":"move","from":"/s","path":"/t"}]`)); err != nil {
		t.Fatal(err)
	}
}

// Long tags used thousands of times are ordinary input, well within the limits.
func TestManyLongTagsLoad(t *testing.T) {
	const prefix = "https://schemas.example.com/organisations/platform-engineering/inventory/resources/v2024-06-01/"
	const n = 10_000
	var b strings.Builder
	b.WriteString("%TAG !r! " + prefix + "\n---\n")
	for i := range n {
		fmt.Fprintf(&b, "- !r!VirtualMachineScaleSet\n  name: node-%d\n", i)
	}
	in := []byte(b.String())
	want := prefix + "VirtualMachineScaleSet"
	written := n * len(want)
	t.Logf("input %d bytes, written-out tags %d bytes: %.1f%% of the default bound, %.1f%% of the untrusted one",
		len(in), written, 100*float64(written)/float64(oneyaml.DefaultLimits().MaxAliasBytes),
		100*float64(written)/float64(oneyaml.UntrustedLimits().MaxAliasBytes))
	for _, opts := range [][]oneyaml.Option{nil, {oneyaml.Untrusted()}} {
		var v []map[string]string
		if err := oneyaml.Unmarshal(in, &v, opts...); err != nil || len(v) != n {
			t.Fatal(len(v), err)
		}
		if err := oneyaml.NewDecoder(bytes.NewReader(in), opts...).Decode(&v); err != nil {
			t.Fatal(err)
		}
		var o ownNode
		if err := oneyaml.Unmarshal(in, &o, opts...); err != nil || len(o.tags) != n || o.tags[n-1] != want {
			t.Fatal(len(o.tags), err)
		}
		doc, err := oneyaml.Parse(in, opts...)
		if err != nil {
			t.Fatal(err)
		}
		kept := 0
		for c := range doc.Root().Items() {
			if tag, _ := c.ExplicitTag(); tag == want {
				kept++
			}
		}
		if err := doc.Decode(&v); err != nil || kept != n {
			t.Fatal(kept, err)
		}
	}
}

func allocatedBy(f func()) uint64 {
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	f()
	runtime.ReadMemStats(&m1)
	return m1.TotalAlloc - m0.TotalAlloc
}

type redecode struct{ v []any }

func (r *redecode) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&r.v) }

// A decode made from a Node inside a hook meets the same bound when it follows
// aliases to a tag under a handle.
func TestHookDecodeCountsAliasedTags(t *testing.T) {
	in := []byte("%TAG !e! tag:x," + strings.Repeat("a", 100_000) + "\n---\n- &a !e!t v\n" + strings.Repeat("- *a\n", 8000))
	for preset, opts := range map[string][]oneyaml.Option{"default": nil, "untrusted": {oneyaml.Untrusted()}} {
		var r redecode
		var err error
		if got := allocatedBy(func() { err = oneyaml.Unmarshal(in, &r, opts...) }) >> 20; got > 400 {
			t.Errorf("%s: allocated %d MiB", preset, got)
		}
		if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
			t.Errorf("%s: got %.200v", preset, err)
		}
	}
}

// A failed patch that had lowered the count of written-out tags puts it back, so
// a later edit is still held to the bound.
func TestFailedPatchRestoresTagCount(t *testing.T) {
	src := []byte("%TAG !! tag:yaml.org,2002:\n---\nl: [" + strings.TrimSuffix(strings.Repeat("!!binary eA==, ", 10), ", ") + "]\n")
	d, err := oneyaml.Parse(src, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 245}))
	if err != nil {
		t.Fatal(err)
	}
	err = d.ApplyPatch([]byte("- {op: remove, path: /l}\n- {op: add, path: /z, value: !!binary eA==}\n- {op: add, path: /y, value: !!binary eA==}\n- {op: test, path: /z, value: 9}\n"))
	if err == nil || !bytes.Equal(d.Bytes(), src) {
		t.Fatalf("patch: err %v, document %q; want an error and no change", err, d.Bytes())
	}
	wantTagLimit(t, d.Set("/n", []byte("x")), "written-out tag bytes")
}

type tagOf struct{ tag string }

func (o *tagOf) UnmarshalYAML(n oneyaml.Node) error {
	o.tag, _ = n.ExplicitTag()
	return nil
}

// Each document of a stream resolves its tags with its own prefixes, also when
// two documents declare the same handles in another order.
func TestTagPrefixesAreReadPerDocument(t *testing.T) {
	in := "%TAG !e! tag:aa,\n%TAG !f! tag:bbbb,\n--- !e!t v\n...\n%TAG !f! tag:bbbb,\n%TAG !e! tag:aa,\n--- !e!t v\n...\n"
	dec := oneyaml.NewDecoder(strings.NewReader(in))
	for i := range 2 {
		var v tagOf
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		if v.tag != "tag:aa,t" {
			t.Errorf("document %d: tag %q, want %q", i+1, v.tag, "tag:aa,t")
		}
	}
}
