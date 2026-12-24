package oneyaml_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	oneyaml "oneyaml.dev/go"
	k8syaml "oneyaml.dev/go/compat/k8syaml"
	yamlv3 "oneyaml.dev/go/compat/yamlv3"
	"oneyaml.dev/go/internal/compatopt"
)

// A value with many short lines put at a deep place grows with the product of
// the two, which a patch counts before the text is written.
func TestPatchCountsIndentation(t *testing.T) {
	lit := "src: |\n" + strings.Repeat(" a\n", 20_000)
	deep := "dst:\n " + strings.Repeat("- ", 500) + "k: v\n"
	ptr := "/dst" + strings.Repeat("/0", 500) + "/n"
	value := `"` + strings.Repeat(`a\n`, 20_000) + `"`
	bound := oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 1 << 20})
	for name, c := range map[string]struct {
		doc, patch string
		merge      bool
	}{
		"copy":    {doc: lit + deep, patch: `[{"op":"copy","from":"/src","path":"` + ptr + `"}]`},
		"move":    {doc: lit + deep, patch: `[{"op":"move","from":"/src","path":"` + ptr + `"}]`},
		"add":     {doc: deep, patch: `[{"op":"add","path":"` + ptr + `","value":` + value + `}]`},
		"replace": {doc: deep, patch: `[{"op":"replace","path":"` + strings.TrimSuffix(ptr, "n") + `k","value":` + value + `}]`},
		"merge": {doc: "a:\n" + indented(200) + "k: v\n", merge: true,
			patch: nested(200, `"n":`+value)},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := oneyaml.Parse([]byte(c.doc), bound)
			if err != nil {
				t.Fatal(err)
			}
			got := allocatedBy(func() {
				if c.merge {
					err = doc.ApplyMergePatch([]byte(c.patch))
				} else {
					err = doc.ApplyPatch([]byte(c.patch))
				}
			})
			if !errors.Is(err, oneyaml.ErrMaxAliasBytes) || string(doc.Bytes()) != c.doc {
				t.Fatalf("%.200v", err)
			}
			if got>>20 > 16 {
				t.Errorf("allocated %d MiB", got>>20)
			}
		})
	}
}

// indented is n mappings inside one another, in block style.
func indented(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(strings.Repeat(" ", i+1) + "a:\n")
	}
	b.WriteString(strings.Repeat(" ", n+1))
	return b.String()
}

// nested is a merge patch that reaches into those mappings.
func nested(n int, member string) string {
	return strings.Repeat(`{"a":`, n+1) + "{" + member + "}" + strings.Repeat("}", n+1)
}

// What a patch looks up through merge keys it reads again at every step.
func TestPatchCountsKeysReadThroughMergeKeys(t *testing.T) {
	// A key that has to be decoded, in the source of a merge.
	src := "d: &d {\"\\x6b" + strings.Repeat("k", 100_000) + "\": 1, t: 2}\nm: {<<: *d}\n"
	doc, err := oneyaml.Parse([]byte(src), oneyaml.MergeKeys(), oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 1 << 20}))
	if err != nil {
		t.Fatal(err)
	}
	op := `{"op":"test","path":"/m/t","value":2}`
	err = doc.ApplyPatch([]byte("[" + strings.Repeat(op+",", 40) + op + "]"))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("test: %.200v", err)
	}
	op = `{"op":"copy","from":"/m/t","path":"/c"}`
	err = doc.ApplyPatch([]byte("[" + strings.Repeat(op+",", 40) + op + "]"))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("copy: %.200v", err)
	}
}

// The nodes a patch writes out add up over its operations: empty ones cost no
// bytes.
func TestPatchCountsNodesOverItsSteps(t *testing.T) {
	src := "a: &a [" + strings.Repeat("[],", 1000) + "[]]\nb: *a\nz: &a 1\nc: {}\n"
	doc, err := oneyaml.Parse([]byte(src), oneyaml.Limits(oneyaml.LimitSet{MaxAliasNodes: 5000}))
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for i := range 8 {
		ops = append(ops, `{"op":"copy","from":"/b","path":"/c/`+strings.Repeat("x", i+1)+`"}`)
	}
	err = doc.ApplyPatch([]byte("[" + strings.Join(ops, ",") + "]"))
	if !errors.Is(err, oneyaml.ErrMaxAliasNodes) || string(doc.Bytes()) != src {
		t.Fatalf("%.200v", err)
	}
	if err := doc.ApplyPatch([]byte("[" + ops[0] + "]")); err != nil {
		t.Fatal(err)
	}
}

type v3Tree struct {
	K *v3Tree
	V string
}

func (h *v3Tree) UnmarshalYAML(n *yamlv3.Node) error {
	type plain v3Tree
	return n.Decode((*plain)(h))
}

// A type that decodes its own children is given the nodes there are: the text
// below it is not copied again at every level.
func TestNestedYAMLv3HooksShareTheirNodes(t *testing.T) {
	long := strings.Repeat("q", 1<<20)
	in := []byte(strings.Repeat("{k: ", 200) + "{v: " + long + "}" + strings.Repeat("}", 200))
	var v v3Tree
	var err error
	if got := allocatedBy(func() { err = yamlv3.Unmarshal(in, &v) }) >> 20; got > 16 {
		t.Errorf("allocated %d MiB", got)
	}
	p := &v
	for p.K != nil {
		p = p.K
	}
	if err != nil || p.V != long {
		t.Fatal(err, len(p.V))
	}
}

// As in yaml.v3, a child's method is given the very Node its parent holds, and
// what it changes is there for the next read.
type marks struct {
	first, again string
}

type mark struct{ saw string }

func (m *mark) UnmarshalYAML(n *yamlv3.Node) error {
	m.saw = n.Value
	n.Value += "!"
	return nil
}

func (m *marks) UnmarshalYAML(n *yamlv3.Node) error {
	var a, b []mark
	if err := n.Decode(&a); err != nil {
		return err
	}
	if err := n.Decode(&b); err != nil {
		return err
	}
	m.first, m.again = a[0].saw, b[0].saw
	return nil
}

func TestYAMLv3ChildHookSeesTheSameNode(t *testing.T) {
	var v marks
	if err := yamlv3.Unmarshal([]byte("[x]\n"), &v); err != nil || v.first != "x" || v.again != "x!" {
		t.Fatalf("%+v %v", v, err)
	}
	// A Node the program built is read the same way.
	var n yamlv3.Node
	if err := yamlv3.Unmarshal([]byte("[x]\n"), &n); err != nil {
		t.Fatal(err)
	}
	// Decoding a Node into a Node copies it, with no document around it.
	var inner yamlv3.Node
	if err := n.Content[0].Decode(&inner); err != nil || inner.Kind != yamlv3.SequenceNode {
		t.Fatal(inner.Kind, err)
	}
	v = marks{}
	if err := n.Decode(&v); err != nil || v.first != "x" || v.again != "x!" {
		t.Fatalf("%+v %v", v, err)
	}
}

type pick struct {
	Other int `yaml:"other"`
	K     any `yaml:"k"`
}

type picker struct{ p pick }

func (h *picker) UnmarshalYAML(n *yamlv3.Node) error { return n.Decode(&h.p) }

// An alias to a node that was handed to a type and never walked still reads.
func TestYAMLv3AliasToANodeAHookWasGiven(t *testing.T) {
	type target struct {
		A picker `yaml:"a"`
		B any    `yaml:"b"`
		C any    `yaml:"c"`
	}
	type wrap struct{ t target }
	src := "a: &a {other: 1, k: &k [&s x, *s]}\nb: *k\nc: *a\n"
	var n yamlv3.Node
	if err := yamlv3.Unmarshal([]byte(src), &n); err != nil {
		t.Fatal(err)
	}
	var w wrap
	if err := n.Decode(&w.t); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(w.t.A.p.K, w.t.B, w.t.C); got != "[x x] [x x] map[k:[x x] other:1]" {
		t.Fatal(got)
	}
}

// Each alias brought into k8syaml's JSON counts what is written, escapes and all.
func TestK8sCountsTheJSONItWrites(t *testing.T) {
	for name, in := range map[string]string{
		"value": "- &a x" + strings.Repeat("<", 100_000) + "\n" + strings.Repeat("- *a\n", 660),
		"key":   "- &a x" + strings.Repeat("<", 100_000) + "\n" + strings.Repeat("- {*a : 1}\n", 660),
	} {
		var err error
		if got := allocatedBy(func() { _, err = k8syaml.YAMLToJSON([]byte(in)) }) >> 20; got > 600 {
			t.Errorf("%s: allocated %d MiB", name, got)
		}
		if !errors.Is(err, oneyaml.ErrLimit) {
			t.Errorf("%s: %.200v", name, err)
		}
	}
}

// Each way a patch test reads through an alias counts what it reads. In every
// case here one of them is about half of the total, which the bound falls below.
func TestPatchTestCountsEveryReadThroughAnAlias(t *testing.T) {
	name, value := strings.Repeat("n", 1000), strings.Repeat("v", 2000)
	times := func(s string) string { return "[" + strings.Repeat(s+",", 99) + s + "]" }
	for what, c := range map[string]struct{ doc, want string }{
		"the target":                   {"a: &v " + value + "\nb: " + times("*v") + "\n", times(`"` + value + `"`)},
		"an alias below an alias":      {"a: &" + name + " 1\nc: &c " + times("*"+name) + "\nb: *c\n", times("1")},
		"an alias key below an alias":  {"a: &" + name + " k\nc: &c {*" + name + " : 1}\nb: " + times("*c") + "\n", times(`{"k":1}`)},
		"what an alias key stands for": {"a: &v " + value + "\nb: " + times("{*v : 1}") + "\n", times(`{"` + value + `":1}`)},
	} {
		doc, err := oneyaml.Parse([]byte(c.doc), oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 150_000}))
		if err != nil {
			t.Fatal(what, err)
		}
		patch := []byte(`[{"op":"test","path":"/b","value":` + c.want + `}]`)
		if err := doc.ApplyPatch(patch); !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
			t.Errorf("%s: %.200v", what, err)
		}
		doc, _ = oneyaml.Parse([]byte(c.doc))
		if err := doc.ApplyPatch(patch); err != nil {
			t.Errorf("%s: the test should pass: %.200v", what, err)
		}
	}
}

// An alias inside an aliased node brings its own name in again.
func TestAliasNamesBelowAnAliasCount(t *testing.T) {
	name := strings.Repeat("n", 1000)
	src := []byte("a: &" + name + " 1\nc: &c [" + strings.Repeat("*"+name+",", 99) + "*" + name + "]\nb: *c\n")
	var v any
	err := oneyaml.Unmarshal(src, &v, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 250_000}))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("%.200v", err)
	}
}

type jsonSink struct{}

func (*jsonSink) UnmarshalJSON([]byte) error { return nil }

// The JSON made for an UnmarshalJSON method is counted as it is written, when an
// alias brought the value: DEL is one byte in YAML and six in JSON.
func TestJSONForAHookCountsItsEscapes(t *testing.T) {
	src := []byte("- &a \"" + strings.Repeat("\x7f", 10_000) + "\"\n" + strings.Repeat("- *a\n", 100))
	var v []jsonSink
	err := oneyaml.Unmarshal(src, &v, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 2 << 20}))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("%.200v", err)
	}
}

// k8syaml follows aliases itself. In each of these documents one of its charges is
// about half of the total, which the bound falls below; a bound this small takes
// the tests' own setting.
func TestK8sCountsEveryWayThroughAnAlias(t *testing.T) {
	name := strings.Repeat("n", 1000)
	times := func(s string, n int) string { return "[" + strings.Repeat(s+",", n-1) + s + "]" }
	for what, c := range map[string]struct {
		doc   string
		bound int
	}{
		"a merge below an alias": {"a: &" + name + " {k: 1}\nc: &c {<<: *" + name + "}\nb: " + times("*c", 100) + "\n", 150_000},
		"a key below an alias":   {"a: &" + name + " k\nc: &c {*" + name + " : 1}\nb: " + times("*c", 100) + "\n", 150_000},
		// 700 KB of tags written out, and as much again brought in by aliases.
		"tags and aliases together": {"%TAG !e! tag:x," + name + "\n---\na: " + times("!e!t v", 700) +
			"\nb: &v " + name + "\nc: " + times("*v", 700) + "\n", 1 << 20},
	} {
		func() {
			compatopt.TestMaxAliasBytes = c.bound
			defer func() { compatopt.TestMaxAliasBytes = 0 }()
			if _, err := k8syaml.YAMLToJSON([]byte(c.doc)); !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
				t.Errorf("%s: %.200v", what, err)
			}
		}()
		if _, err := k8syaml.YAMLToJSON([]byte(c.doc)); err != nil {
			t.Errorf("%s: should convert: %.200v", what, err)
		}
	}
}

type v3Words struct{ Name, Single, Block, Folded string }

func (w *v3Words) UnmarshalYAML(n *yamlv3.Node) error {
	type plain v3Words
	return n.Decode((*plain)(w))
}

type v3Outer struct{ In v3Words }

func (w *v3Outer) UnmarshalYAML(n *yamlv3.Node) error {
	type plain v3Outer
	return n.Decode((*plain)(w))
}

// Quoted and block strings reach a type that reads its own node from inside
// another such type, and from a Node the program holds.
func TestYAMLv3StringsReachNestedHooks(t *testing.T) {
	src := []byte("in:\n  name: \"web\"\n  single: 'one'\n  block: |\n    two\n    lines\n  folded: >\n    three\n    words\n")
	want := v3Words{"web", "one", "two\nlines\n", "three words\n"}
	var v v3Outer
	if err := yamlv3.Unmarshal(src, &v); err != nil || v.In != want {
		t.Errorf("a type in a type: %q %v", v.In, err)
	}
	var n yamlv3.Node
	if err := yamlv3.Unmarshal(src, &n); err != nil {
		t.Fatal(err)
	}
	v = v3Outer{}
	if err := n.Decode(&v); err != nil || v.In != want {
		t.Errorf("through a Node: %q %v", v.In, err)
	}
	var m map[string]v3Words
	if err := n.Decode(&m); err != nil || m["in"] != want {
		t.Errorf("a type under a Node: %q %v", m["in"], err)
	}
}

// What a patch copies is counted by the copy itself, whatever else would stop
// it: here one plain line, no alias, no tag, nothing indented.
func TestPatchCopyCountsWhatItCopies(t *testing.T) {
	src := "a: " + strings.Repeat("q", 100_000) + "\n"
	doc, err := oneyaml.Parse([]byte(src), oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 1 << 20}))
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for i := range 20 {
		ops = append(ops, `{"op":"copy","from":"/a","path":"/b`+strings.Repeat("x", i)+`"}`)
	}
	err = doc.ApplyPatch([]byte("[" + strings.Join(ops, ",") + "]"))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) || string(doc.Bytes()) != src {
		t.Fatalf("%.200v", err)
	}
}

type keptNode struct{ n oneyaml.Node }

func (k *keptNode) UnmarshalYAML(n oneyaml.Node) error {
	k.n = n
	return nil
}

// A Node kept from one document of a stream reads the same after the next one
// has been read, anchors outside it included.
func TestNodeKeptAcrossADecoder(t *testing.T) {
	dec := oneyaml.NewDecoder(strings.NewReader("a: &x [one, two]\nk: {v: *x}\n---\na: &x [three, four]\nk: {v: *x}\n"))
	var first, second struct{ K keptNode }
	if err := dec.Decode(&first); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&second); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		n    oneyaml.Node
		want string
	}{{first.K.n, "map[v:[one two]]"}, {second.K.n, "map[v:[three four]]"}} {
		var v any
		if err := c.n.Decode(&v); err != nil || fmt.Sprint(v) != c.want {
			t.Errorf("document %d: %v %v", i+1, v, err)
		}
	}
}

type entryByEntry struct{ v []string }

func (h *entryByEntry) UnmarshalYAML(n *yamlv3.Node) error {
	for i := 1; i < len(n.Content); i += 2 {
		var s string
		if err := n.Content[i].Decode(&s); err != nil {
			return err
		}
		h.v = append(h.v, s)
	}
	return nil
}

type rewrites struct{}

func (r *rewrites) UnmarshalYAML(n *yamlv3.Node) error {
	n.HeadComment = "# seen"
	n.Content[1].Value = "deep"
	var s string
	// What it changed further down is there for the rest of the call.
	if err := n.Content[1].Decode(&s); err != nil || s != "deep" {
		return errors.New("not seen: " + s)
	}
	n.Content = append(n.Content, n.Content[0], n.Content[1])
	return nil
}

// A method called for a Node the program holds works on a copy. What it changes
// on the node it is given is written back; a change further down is not.
func TestYAMLv3MethodUnderAProgramsNode(t *testing.T) {
	var n yamlv3.Node
	if err := yamlv3.Unmarshal([]byte("- {k: v}\n"), &n); err != nil {
		t.Fatal(err)
	}
	mapping := n.Content[0].Content[0]
	key, value := mapping.Content[0], mapping.Content[1]
	var v []rewrites
	if err := n.Decode(&v); err != nil {
		t.Fatal(err)
	}
	if mapping.HeadComment != "# seen" || len(mapping.Content) != 4 || value.Value != "v" {
		t.Errorf("%q %d %q", mapping.HeadComment, len(mapping.Content), value.Value)
	}
	if mapping.Content[0] != key || mapping.Content[1] != value || mapping.Content[2] != key {
		t.Error("the nodes left in place are not the program's own")
	}
}

// Every decode a method makes, of its node or of any node below it, counts
// against the one budget of the call: here through a Node the program holds.
func TestYAMLv3EntriesShareTheCallsBudget(t *testing.T) {
	in := []byte("a: &a " + strings.Repeat("q", 100_000) + "\ni:\n" + strings.Repeat("- {k: *a }\n", 2000))
	var n yamlv3.Node
	if err := yamlv3.Unmarshal(in, &n); err != nil {
		t.Fatal(err)
	}
	var v struct{ I []entryByEntry }
	var err error
	if got := allocatedBy(func() { err = n.Decode(&v) }) >> 20; !errors.Is(err, oneyaml.ErrLimit) || got > 200 {
		t.Errorf("allocated %d MiB, %.200v", got, err)
	}
}

type v3Map struct{ v map[string]any }

func (h *v3Map) UnmarshalYAML(n *yamlv3.Node) error { return n.Decode(&h.v) }

// An alias below an aliased node is a node, however short its name.
func TestAliasesBelowAnAliasCountAsNodes(t *testing.T) {
	in := []byte("x: &x y\nt: &t [" + strings.Repeat("*x ,", 1000) + "]\ni: [" + strings.Repeat("*t ,", 100) + "]\n")
	var v any
	err := oneyaml.Unmarshal(in, &v, oneyaml.Limits(oneyaml.LimitSet{MaxAliasNodes: 150_000}))
	if !errors.Is(err, oneyaml.ErrMaxAliasNodes) {
		t.Fatalf("%.200v", err)
	}
}

// Of anchors inside one another, only the outermost is counted as it is defined:
// each alias to one inside brings it in again.
func TestAnchorsInsideOneAnotherAreEachCounted(t *testing.T) {
	var open, names strings.Builder
	for i := range 500 {
		fmt.Fprintf(&open, "&a%d [", i)
		fmt.Fprintf(&names, "k%d: *a%d ,", i, i)
	}
	in := "a: " + open.String() + strings.Repeat("q", 200_000) + strings.Repeat("]", 500) + "\ni:\n- {" + names.String() + "}\n"
	var n yamlv3.Node
	if err := yamlv3.Unmarshal([]byte(in), &n); err != nil {
		t.Fatal(err)
	}
	var v struct{ I []v3Map }
	var err error
	if got := allocatedBy(func() { err = n.Decode(&v) }) >> 20; !errors.Is(err, oneyaml.ErrLimit) || got > 150 {
		t.Errorf("allocated %d MiB, %.200v", got, err)
	}
}

type idle struct{}

func (*idle) UnmarshalYAML(oneyaml.Node) error { return nil }

// Nothing is looked up for a method until it decodes: one that does nothing
// costs what its own node does, whatever its aliases lead to.
func TestAMethodThatDecodesNothingFollowsNoAlias(t *testing.T) {
	var defs, list strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&defs, "- &a%d x\n", i)
		fmt.Fprintf(&list, "*a%d ,", i)
	}
	in := []byte("a:\n" + defs.String() + "t: &t [" + list.String() + "]\ni:\n" + strings.Repeat("- {k: *t }\n", 1000))
	var v struct{ I []idle }
	var err error
	if got := allocatedBy(func() { err = oneyaml.Unmarshal(in, &v, oneyaml.Untrusted()) }) >> 20; err != nil || got > 50 {
		t.Errorf("allocated %d MiB, %.200v", got, err)
	}
}

// Indentation is counted at the step the document is written with.
func TestPatchCountsTheDocumentsOwnStep(t *testing.T) {
	src := "r:\n" + strings.Repeat(" ", 2000) + "a:\n" + strings.Repeat(" ", 4000) + "b: 1\n"
	value := strings.Repeat(`{"x":`, 20) + "[" + strings.Repeat("1,", 999) + "1]" + strings.Repeat("}", 20)
	for name, p := range map[string]string{
		"patch": `[{"op":"add","path":"/r/n","value":` + value + `}]`,
		"merge": `{"r":{"n":` + value + `}}`,
		"root":  `[{"op":"replace","path":"","value":` + value + `}]`,
	} {
		doc, err := oneyaml.Parse([]byte(src), oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 1 << 20}))
		if err != nil {
			t.Fatal(err)
		}
		if got := allocatedBy(func() {
			if name == "merge" {
				err = doc.ApplyMergePatch([]byte(p))
			} else {
				err = doc.ApplyPatch([]byte(p))
			}
		}) >> 20; got > 16 {
			t.Errorf("%s: allocated %d MiB", name, got)
		}
		if !errors.Is(err, oneyaml.ErrMaxAliasBytes) || string(doc.Bytes()) != src {
			t.Errorf("%s: %.200v, document %d bytes", name, err, len(doc.Bytes()))
		}
	}
}

type sourceKeeper struct{ s string }

func (h *sourceKeeper) UnmarshalYAML(n oneyaml.Node) error { h.s = n.Source(); return nil }

// A method given an aliased node can ask for its whole text, comments included,
// which the events of the node do not hold.
func TestAliasedSourceTextCounts(t *testing.T) {
	in := []byte("- &a\n  j: 1\n  # " + strings.Repeat("c", 40_000) + "\n  k: v\n" + strings.Repeat("- *a\n", 100))
	var v []sourceKeeper
	err := oneyaml.Unmarshal(in, &v, oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: 1 << 20}))
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Fatalf("%.200v", err)
	}
}

type idleItem struct{ v map[string]any }

func (h *idleItem) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&h.v) }

type idleList struct{ v []idleItem }

func (h *idleList) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&h.v) }

// Items read by their own method, in a list read by one, where each names the
// same shared defaults: a decode of an item does not cost what the list does.
func TestHookedItemsUnderAHookWithSharedDefaults(t *testing.T) {
	in := []byte("limits: &l {cpu: 500m}\nitems:\n" + strings.Repeat("- name: svc\n  limits: *l\n", 5000))
	var v struct{ Items idleList }
	var err error
	if got := allocatedBy(func() { err = oneyaml.Unmarshal(in, &v) }) >> 20; err != nil || got > 100 || len(v.Items.v) != 5000 {
		t.Errorf("allocated %d MiB, %d items, %.200v", got, len(v.Items.v), err)
	}
}

type ownItem struct{ m map[string]any }

func (h *ownItem) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&h.m) }

type ownItems struct{ Items []ownItem }

func (h *ownItems) UnmarshalYAML(n oneyaml.Node) error {
	type plain ownItems
	return n.Decode((*plain)(h))
}

type funcItem struct{ m map[string]any }

func (h *funcItem) UnmarshalYAML(f func(any) error) error { return f(&h.m) }

type funcItems struct{ Items []funcItem }

func (h *funcItems) UnmarshalYAML(f func(any) error) error {
	type plain funcItems
	return f((*plain)(h))
}

// Items read by their own method, in a list read by one, where each names an
// anchor of its own: a decode of an item looks up what the item names and not
// what the list does.
func TestHookedItemsUnderAHookWithTheirOwnAnchors(t *testing.T) {
	const n = 2000
	var b strings.Builder
	b.WriteString("defs:\n")
	for i := range n {
		fmt.Fprintf(&b, "- &a%d {v: %s}\n", i, strings.Repeat("x", 100))
	}
	b.WriteString("cfg:\n  items:\n")
	for i := range n {
		fmt.Fprintf(&b, "  - {k: *a%d }\n", i)
	}
	in := []byte(b.String())
	for name, opts := range map[string][]oneyaml.Option{"default": nil, "untrusted": {oneyaml.Untrusted()}} {
		var v struct{ Cfg ownItems }
		var f struct{ Cfg funcItems }
		for form, c := range map[string]struct {
			into any
			last func() map[string]any
		}{
			"Node": {&v, func() map[string]any { return v.Cfg.Items[n-1].m }},
			"func": {&f, func() map[string]any { return f.Cfg.Items[n-1].m }},
		} {
			var err error
			got := allocatedBy(func() { err = oneyaml.Unmarshal(in, c.into, opts...) }) >> 20
			if err != nil {
				t.Errorf("%s, %s: %.200v", name, form, err)
				continue
			}
			if got > 40 {
				t.Errorf("%s, %s: allocated %d MiB", name, form, got)
			}
			if k, _ := c.last()["k"].(map[string]any); len(fmt.Sprint(k["v"])) != 100 {
				t.Errorf("%s, %s: the last item reads %v", name, form, c.last())
			}
		}
	}
}

type readsTwice struct{ first, second any }

func (h *readsTwice) UnmarshalYAML(n oneyaml.Node) error {
	if err := n.Decode(&h.first); err != nil {
		return err
	}
	return n.Decode(&h.second)
}

type readsInner struct{ v readsTwice }

func (h *readsInner) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&h.v) }

// An alias looked up from a method finds the definition it was written after,
// through methods inside one another, anchors inside one another and a name
// defined again further on.
func TestAliasesLookedUpFromAMethod(t *testing.T) {
	src := "a: &x one\nin: &in [&y two, *x]\nt: &t [*x, *in, &x three, *x]\nb: &x four\nc: [*t, *x, *y]\nd: *t\n"
	var plain struct{ C, D any }
	if err := oneyaml.Unmarshal([]byte(src), &plain); err != nil {
		t.Fatal(err)
	}
	var hooked struct{ C, D readsInner }
	if err := oneyaml.Unmarshal([]byte(src), &hooked); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct{ got, want any }{
		{hooked.C.v.first, plain.C}, {hooked.C.v.second, plain.C},
		{hooked.D.v.first, plain.D}, {hooked.D.v.second, plain.D},
	} {
		if fmt.Sprint(c.got) != fmt.Sprint(c.want) {
			t.Errorf("%d: %v, want %v", i, c.got, c.want)
		}
	}
	// An anchor inside a method's node is found from a method further down,
	// also when the node has an alias that leads out of it.
	var inner struct{ B struct{ Items itemsOnly } }
	err := oneyaml.Unmarshal([]byte("a: &y out\nz: &x far\nb: {items: {w: *x, d: &x in, l: {k: *x, j: *y}}}\n"), &inner)
	if err != nil || inner.B.Items.got != "map[j:out k:in] <nil>" {
		t.Errorf("%q %v", inner.B.Items.got, err)
	}
	// The method's read holds scalars to its own bound, borrowed ones too.
	var tight tightens
	err = oneyaml.Unmarshal([]byte("a: &x "+strings.Repeat("q", 100)+"\nb: [*x]\n"), &struct{ B *tightens }{&tight})
	if err != nil || !errors.Is(tight.err, oneyaml.ErrMaxScalarBytes) {
		t.Errorf("%v %v", err, tight.err)
	}
}

type leaf struct{ v any }

func (h *leaf) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&h.v) }

type itemsOnly struct{ got string }

func (h *itemsOnly) UnmarshalYAML(n oneyaml.Node) error {
	var s struct{ L leaf }
	err := n.Decode(&s)
	h.got = fmt.Sprint(s.L.v, " ", err)
	return nil
}

type tightens struct{ err error }

func (h *tightens) UnmarshalYAML(n oneyaml.Node) error {
	var v any
	h.err = n.Decode(&v, oneyaml.Limits(oneyaml.LimitSet{MaxScalarBytes: 10}))
	return nil
}
