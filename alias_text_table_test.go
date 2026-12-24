package oneyaml_test

import (
	"bytes"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	oneyaml "oneyaml.dev/go"
	k8syaml "oneyaml.dev/go/compat/k8syaml"
	yamlv3 "oneyaml.dev/go/compat/yamlv3"
	"oneyaml.dev/go/internal/compatopt"
)

// Text outgrows the input when a tag is written out longer than it stands, when
// an alias brings a node in again, or when a patch writes a value deeper. This table crosses every call that hands out
// document text with every way to make that text long or numerous and every way
// to repeat it: whether refused or not, each combination allocates no more than
// a small multiple of the bounds.

const (
	longText = 40_000 // the length of the one long thing
	repeats  = 1000   // how often it is brought in: 40 MB of text in all
	fewTimes = 20     // where each repeat is written in the input, too
	tiny     = 1000   // the empty nodes of the many-nodes case

	// The bounds every cell runs under.
	byteBound = 1 << 20
	nodeBound = 20_000
	// A cell may allocate this much for what the bounds allow, and this many
	// times its input for reading it.
	boundMultiple = 16
	nodeBytes     = 2 << 10 // what a node the bound allows may take
	inputMultiple = 40
	// Each operation of a patch also rewrites the document.
	patchMultiple = 96
)

// longCase is one way to make text long or numerous. node is written where a
// value stands; block is set when it takes more than one line.
type longCase struct {
	name, head, node string
	block            bool
}

var (
	long      = strings.Repeat("q", longText)
	longCases = []longCase{
		{name: "value", node: long},
		{name: "quoted value", node: `"` + long + `"`},
		{name: "block value", node: "|\n" + long, block: true},
		{name: "value longer in JSON", node: "x" + strings.Repeat("<", longText)},
		{name: "anchor"}, // the node carries the long anchor name itself
		{name: "prefix", head: "%TAG !e! tag:x," + long + "\n---\n", node: "!e!t v"},
		{name: "handle", head: "%TAG !" + long + "! t:\n---\n", node: "!" + long + "!x v"},
		{name: "verbatim tag", node: "!<t:" + long + "> v"},
		{name: "comment", node: "# " + long + "\nv", block: true},
		{name: "many nodes", node: "[" + strings.Repeat("[],", tiny) + "[]]"},
		{name: "many aliases", node: "[&x y" + strings.Repeat(", *x ", tiny) + "]"},
		// A document indented very widely, which is the step an edit takes.
		{name: "wide indentation", node: "w:\n" + strings.Repeat(" ", 2000) + "k: v", block: true},
	}
)

// repetition is a way to bring a node in many times.
type repetition struct {
	name  string
	typed func() any // a target the document decodes into
}

var repetitions = []repetition{
	{"many tags", func() any { return new([]any) }},
	{"alias", func() any { return new([]any) }},
	{"nested", func() any { return new([][]any) }},
	{"key", func() any { return new([]map[string]int) }},
	{"merged", func() any { return new([]map[string]any) }},
	{"inside a value", func() any { return new([]map[string]any) }},
	{"anchors inside one another", func() any { return new([]any) }},
	{"a list of anchors", func() any { return new([]any) }},
}

// build returns the document for one column of the table and how many entries
// follow the first.
func build(c longCase, how string) ([]byte, int) {
	n := repeats
	// indent puts the node at the given column.
	indent := func(node string, col int) string {
		return strings.ReplaceAll(node, "\n", "\n"+strings.Repeat(" ", col))
	}
	name, node := "a", c.node
	if c.name == "anchor" {
		node = "v"
		switch how {
		case "many tags", "alias", "inside a value":
			// Every alias spells the name, so the input grows with them.
			name, n = long, fewTimes
		case "key":
			name, n = long, fewTimes
		default:
			// The name sits below the node the aliases bring in.
			node = "&" + long + " v"
		}
	}
	var first, next string
	switch how {
	case "anchors inside one another":
		// One entry names every one of them.
		const levels = 500
		var open, names strings.Builder
		for i := range levels {
			open.WriteString("&l" + strconv.Itoa(i) + " [")
			names.WriteString("k" + strconv.Itoa(i) + ": *l" + strconv.Itoa(i) + " , ")
		}
		if c.block {
			node = "v"
		}
		return []byte(c.head + "- " + open.String() + node + strings.Repeat("]", levels) + "\n- {" + names.String() + "}\n"), 1
	case "a list of anchors":
		// Many entries name one list that names many anchors.
		const anchors = 3000
		var defs, list strings.Builder
		for i := range anchors {
			defs.WriteString(", &l" + strconv.Itoa(i) + " x")
			list.WriteString("*l" + strconv.Itoa(i) + " , ")
		}
		if c.block {
			node = "v"
		}
		return []byte(c.head + "- [" + node + defs.String() + "]\n- &t [" + list.String() + "]\n" +
			strings.Repeat("- {k: *t }\n", repeats)), repeats + 1
	case "many tags":
		first, next = "- &"+name+" "+indent(node, 2), "- "+indent(node, 2)
		if c.block {
			first, next = "- &"+name+"\n  "+indent(node, 2), "-\n  "+indent(node, 2)
		}
		if c.name != "prefix" {
			n = fewTimes
		}
		if c.name == "anchor" {
			next = "- &" + long + " v"
		}
	case "alias":
		first, next = "- &"+name+" "+node, "- *"+name
		if c.block {
			first = "- &" + name + "\n  " + indent(node, 2)
		}
	case "nested":
		first, next = "- &c\n  - "+indent(node, 4), "- *c"
		if c.block {
			first = "- &c\n  -\n    " + indent(node, 4)
		}
	case "key":
		first, next = "- ? &"+name+" "+node+"\n  : 1", "- ? *"+name+"\n  : 1"
		if c.block {
			first = "- ? &" + name + "\n    " + indent(node, 4) + "\n  : 1"
		}
	case "merged":
		first, next = "- &m\n  k: "+indent(node, 4), "- <<: *m"
		if c.block {
			first = "- &m\n  k:\n    " + indent(node, 4)
		}
	case "inside a value":
		first, next = "- &"+name+" "+node, "- {k: *"+name+"}"
		if c.block {
			first = "- &" + name + "\n  " + indent(node, 2)
		}
	}
	return []byte(c.head + first + "\n" + strings.Repeat(next+"\n", n)), n
}

// hook types that keep one kind of text their node hands out.
type (
	idleHook     struct{}
	sourceHook   struct{ s string }
	stringHook   struct{ s string }
	headHook     struct{ s string }
	lineHook     struct{ s string }
	decodeHook   struct{ v any }
	targetsHook  struct{ v any }
	funcHook     struct{ v any }
	jsonHook     struct{ b []byte }
	keeper       struct{ kept []string }
	nodeKeeper   struct{ n yamlv3.Node }
	v3DecodeHook struct{ v any }
	v3OldHook    struct{ v any }
)

func (h *idleHook) UnmarshalYAML(oneyaml.Node) error     { return nil }
func (h *sourceHook) UnmarshalYAML(n oneyaml.Node) error { h.s = n.Source(); return nil }
func (h *stringHook) UnmarshalYAML(n oneyaml.Node) error { h.s = n.String(); return nil }
func (h *headHook) UnmarshalYAML(n oneyaml.Node) error   { h.s = n.HeadComment(); return nil }
func (h *lineHook) UnmarshalYAML(n oneyaml.Node) error   { h.s = n.LineComment(); return nil }
func (h *decodeHook) UnmarshalYAML(n oneyaml.Node) error { return n.Decode(&h.v) }

// targetsHook decodes its node into hooks, so that what an alias inside the
// node names is handed to one.
func (h *targetsHook) UnmarshalYAML(n oneyaml.Node) error {
	if n.Kind() == oneyaml.MappingNode {
		var m map[string]sourceHook
		h.v = &m
		return n.Decode(&m)
	}
	return nil
}
func (h *funcHook) UnmarshalYAML(f func(any) error) error { return f(&h.v) }
func (h *jsonHook) UnmarshalJSON(b []byte) error {
	h.b = append([]byte(nil), b...)
	return nil
}

// keeper keeps every piece of text its node offers, following no alias itself.
func (k *keeper) UnmarshalYAML(n oneyaml.Node) error {
	k.keep(n)
	return nil
}

func (k *keeper) keep(n oneyaml.Node) {
	if n.Kind() == oneyaml.AliasNode {
		k.kept = append(k.kept, n.AliasName())
		return
	}
	tag, _ := n.ExplicitTag()
	k.kept = append(k.kept, n.TagAsWritten(), tag, n.Tag(), n.Anchor(), n.Value())
	for c := range n.Items() {
		k.keep(c)
	}
	for key, v := range n.Entries() {
		k.keep(key)
		k.keep(v)
	}
}

func (k *nodeKeeper) UnmarshalYAML(n *yamlv3.Node) error {
	k.n = *n
	return nil
}
func (h *v3DecodeHook) UnmarshalYAML(n *yamlv3.Node) error         { return n.Decode(&h.v) }
func (h *v3OldHook) UnmarshalYAML(f func(interface{}) error) error { return f(&h.v) }

// textCall is one row of the table.
type textCall struct {
	name string
	// patch marks a row whose operations each rewrite the document.
	patch bool
	// exempt marks a call that cannot be bounded and says why.
	exempt string
	// call returns what the program keeps, so that it stays allocated.
	call func(in []byte, n int, r repetition) (any, error)
}

func textCalls() []textCall {
	opts := []oneyaml.Option{oneyaml.Untrusted(), oneyaml.MergeKeys(),
		oneyaml.Limits(oneyaml.LimitSet{MaxAliasBytes: byteBound, MaxAliasNodes: nodeBound})}
	decode := func(target func(repetition) any) func([]byte, int, repetition) (any, error) {
		return func(in []byte, _ int, r repetition) (any, error) {
			v := target(r)
			return v, oneyaml.Unmarshal(in, v, opts...)
		}
	}
	parsed := func(f func(d *oneyaml.Document, n int) (any, error)) func([]byte, int, repetition) (any, error) {
		return func(in []byte, n int, _ repetition) (any, error) {
			d, err := oneyaml.Parse(in, opts...)
			if err != nil {
				return nil, err
			}
			return f(d, n)
		}
	}
	docDecode := func(target func() any) func([]byte, int, repetition) (any, error) {
		return parsed(func(d *oneyaml.Document, _ int) (any, error) {
			v := target()
			return v, d.Decode(v)
		})
	}
	accessor := func(get func(oneyaml.Node) string) func([]byte, int, repetition) (any, error) {
		return parsed(func(d *oneyaml.Document, _ int) (any, error) {
			var kept []string
			stack := []oneyaml.Node{d.Root()}
			for len(stack) > 0 {
				n := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if get != nil {
					kept = append(kept, get(n))
				}
				for c := range n.Items() {
					stack = append(stack, c)
				}
				for k, v := range n.Entries() {
					stack = append(stack, k, v)
				}
			}
			return kept, nil
		})
	}
	// The containers' own text holds their children's: asking every node for it is
	// the program repeating text, so these rows ask the entries of the root.
	entries := func(get func(oneyaml.Node) string) func([]byte, int, repetition) (any, error) {
		return parsed(func(d *oneyaml.Document, _ int) (any, error) {
			var kept []string
			for c := range d.Root().Items() {
				kept = append(kept, get(c))
			}
			return kept, nil
		})
	}
	// ops repeats one operation that takes the last entry, an alias, to the front.
	ops := func(op string) func([]byte, int, repetition) (any, error) {
		return parsed(func(d *oneyaml.Document, n int) (any, error) {
			one := `{"op":"` + op + `","from":"/` + strconv.Itoa(n) + `","path":"/0"}`
			if op == "copy" {
				n = min(n, 100)
			} else {
				n = min(n/2, 100)
			}
			return d, d.ApplyPatch([]byte("[" + strings.Repeat(one+",", max(n-1, 0)) + one + "]"))
		})
	}
	v3 := func(target func(repetition) any) func([]byte, int, repetition) (any, error) {
		return func(in []byte, _ int, r repetition) (any, error) {
			v := target(r)
			return v, yamlv3.Unmarshal(in, v)
		}
	}
	fresh := func(v func() any) func(repetition) any { return func(repetition) any { return v() } }
	anything := fresh(func() any { return new(any) })
	typed := func(r repetition) any { return r.typed() }
	return []textCall{
		{name: "Unmarshal any", call: decode(anything)},
		{name: "Unmarshal typed", call: decode(typed)},
		{name: "hook that does nothing", call: decode(fresh(func() any { return new([]idleHook) }))},
		{name: "hook keeping all it can", call: decode(fresh(func() any { return new([]keeper) }))},
		{name: "hook keeping Source", call: decode(fresh(func() any { return new([]sourceHook) }))},
		{name: "hook keeping String", call: decode(fresh(func() any { return new([]stringHook) }))},
		{name: "hook keeping HeadComment", call: decode(fresh(func() any { return new([]headHook) }))},
		{name: "hook keeping LineComment", call: decode(fresh(func() any { return new([]lineHook) }))},
		{name: "hook that decodes", call: decode(fresh(func() any { return new([]decodeHook) }))},
		{name: "hook that decodes into hooks", call: decode(fresh(func() any { return new([]targetsHook) }))},
		{name: "func hook", call: decode(fresh(func() any { return new([]funcHook) }))},
		{name: "UnmarshalJSON", call: decode(fresh(func() any { return new([]jsonHook) }))},
		{name: "Decoder", call: func(in []byte, _ int, _ repetition) (any, error) {
			var v any
			return &v, oneyaml.NewDecoder(bytes.NewReader(in), opts...).Decode(&v)
		}},
		{name: "Document.Decode", call: docDecode(func() any { return new(any) })},
		{name: "Document.Decode with a hook", call: docDecode(func() any { return new([]keeper) })},
		{name: "Document.Decode with a hook that decodes", call: docDecode(func() any { return new([]decodeHook) })},
		{name: "Document.Decode with a hook keeping Source", call: docDecode(func() any { return new([]sourceHook) })},
		{name: "Document.Get", call: parsed(func(d *oneyaml.Document, _ int) (any, error) {
			var v any
			return &v, d.Get("", &v)
		})},
		{name: "Node.Decode of each entry", call: parsed(func(d *oneyaml.Document, _ int) (any, error) {
			// One call for each entry: the program repeats no more than its input.
			var v any
			return &v, d.Root().Item(0).Decode(&v)
		})},
		{name: "Value of all nodes", call: accessor(oneyaml.Node.Value)},
		{name: "ExplicitTag of all nodes", call: accessor(func(n oneyaml.Node) string { s, _ := n.ExplicitTag(); return s })},
		{name: "Tag of all nodes", call: accessor(oneyaml.Node.Tag)},
		{name: "TagAsWritten of all nodes", call: accessor(oneyaml.Node.TagAsWritten)},
		{name: "Anchor of all nodes", call: accessor(oneyaml.Node.Anchor)},
		{name: "AliasName of all nodes", call: accessor(oneyaml.Node.AliasName)},
		{name: "Source of the entries", call: entries(oneyaml.Node.Source)},
		{name: "String of the entries", call: entries(oneyaml.Node.String)},
		{name: "HeadComment of the entries", call: entries(oneyaml.Node.HeadComment)},
		{name: "LineComment of the entries", call: entries(oneyaml.Node.LineComment)},
		{name: "Set with a Node", patch: true, call: parsed(func(d *oneyaml.Document, _ int) (any, error) {
			// One call: the whole document, every alias in it written out.
			return d, d.Set("/0", d.Root())
		})},
		{name: "patch copy", patch: true, call: ops("copy")},
		{name: "patch move", patch: true, call: ops("move")},
		{name: "patch test", call: parsed(func(d *oneyaml.Document, n int) (any, error) {
			// The value matches as far as the entries are short, so that all
			// are compared.
			var item string
			switch first := d.Root().Item(0); first.Kind() {
			case oneyaml.SequenceNode:
				item = `["v"]`
			case oneyaml.MappingNode:
				item = `{"v":1}`
				if k, _, ok := firstEntry(first); ok && k.Value() == "k" {
					item = `{"k":"v"}`
				}
			default:
				item = `"v"`
			}
			err := d.ApplyPatch([]byte(`[{"op":"test","path":"","value":[` + strings.Repeat(item+",", n) + item + `]}]`))
			if errors.Is(err, oneyaml.ErrTestFailed) {
				err = nil // a long value, or merge keys, which test does not read
			}
			return d, err
		})},
		{name: "compat/yamlv3 any", call: v3(anything)},
		{name: "compat/yamlv3 typed", call: v3(typed)},
		{name: "compat/yamlv3 Node", call: v3(fresh(func() any { return new([]yamlv3.Node) }))},
		{name: "compat/yamlv3 Node.Decode", call: func(in []byte, _ int, _ repetition) (any, error) {
			var n yamlv3.Node
			if err := yamlv3.Unmarshal(in, &n); err != nil {
				return nil, err
			}
			var v any
			return &v, n.Decode(&v)
		}},
		{name: "compat/yamlv3 Node.Decode into hooks that read entry by entry", call: func(in []byte, _ int, _ repetition) (any, error) {
			var n yamlv3.Node
			if err := yamlv3.Unmarshal(in, &n); err != nil {
				return nil, err
			}
			var v []entryByEntry
			return &v, n.Decode(&v)
		}},
		{name: "patch add of a deep value", patch: true, call: parsed(func(d *oneyaml.Document, _ int) (any, error) {
			value := strings.Repeat(`{"x":`, 20) + "[" + strings.Repeat("1,", 999) + "1]" + strings.Repeat("}", 20)
			return d, d.ApplyPatch([]byte(`[{"op":"add","path":"/-","value":` + value + `}]`))
		})},
		{name: "compat/yamlv3 hook keeping its Node", call: v3(fresh(func() any { return new([]nodeKeeper) }))},
		{name: "compat/yamlv3 hook that decodes", call: v3(fresh(func() any { return new([]v3DecodeHook) }))},
		{name: "compat/yamlv3 func hook", call: v3(fresh(func() any { return new([]v3OldHook) }))},
		{name: "compat/k8syaml Unmarshal", call: func(in []byte, _ int, _ repetition) (any, error) {
			var v any
			return &v, k8syaml.Unmarshal(in, &v)
		}},
		{name: "compat/k8syaml YAMLToJSON", call: func(in []byte, _ int, _ repetition) (any, error) {
			return k8syaml.YAMLToJSON(in)
		}},
		{name: "Node.Target of every alias",
			exempt: "documented: a call that cannot return an error returns one node's text, and a program that follows aliases itself counts what it keeps"},
	}
}

func firstEntry(m oneyaml.Node) (k, v oneyaml.Node, ok bool) {
	for k, v := range m.Entries() {
		return k, v, true
	}
	return
}

// Every method of the two Node types is named by the row that covers the text it
// hands out, or says why none is needed: a new one fails here until it does.
func TestTextTableNamesEveryNodeMethod(t *testing.T) {
	const none = "-" // hands out no document text
	for typ, rows := range map[reflect.Type]map[string]string{
		reflect.TypeFor[oneyaml.Node](): {
			"AliasName": "AliasName of all nodes", "Anchor": "Anchor of all nodes", "Decode": "hook that decodes",
			"Entries": none, "Entry": none, "Err": none, "ExplicitTag": "ExplicitTag of all nodes", "Find": none,
			"HeadComment": "HeadComment of the entries", "IsValid": none, "Item": none, "Items": none, "Kind": none,
			"Len": none, "LineComment": "LineComment of the entries", "Lookup": none,
			"Pointer":  none, // the keys on the way, each of them in the input once
			"Position": none, "Source": "Source of the entries", "Span": none, "Stale": none,
			"String": "String of the entries", "Style": none, "Tag": "Tag of all nodes",
			"TagAsWritten": "TagAsWritten of all nodes", "Target": "Node.Target of every alias", "Value": "Value of all nodes",
		},
		reflect.TypeFor[*yamlv3.Node](): {
			"Decode": "compat/yamlv3 Node.Decode",
			"Encode": none, // writes a value of the program's
			"IsZero": none, "SetString": none,
			"LongTag": "compat/yamlv3 Node", "ShortTag": "compat/yamlv3 Node", // of a tag the Node holds
		},
	} {
		names := map[string]bool{}
		for _, c := range textCalls() {
			names[c.name] = true
		}
		for i := range typ.NumMethod() {
			m := typ.Method(i).Name
			if row, ok := rows[m]; !ok {
				t.Errorf("%v.%s: the text table has no row for it", typ, m)
			} else if row != none && !names[row] {
				t.Errorf("%v.%s: the table has no row %q", typ, m, row)
			}
		}
	}
}

func TestTextAliasesBringInIsBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("some 3000 reads")
	}
	if raceEnabled {
		t.Skip("one goroutine, and too slow to run again under the race detector")
	}
	compatopt.TestMaxAliasNodes, compatopt.TestMaxAliasBytes = nodeBound, byteBound
	defer func() { compatopt.TestMaxAliasNodes, compatopt.TestMaxAliasBytes = 0, 0 }()
	for _, c := range longCases {
		for _, r := range repetitions {
			in, n := build(c, r.name)
			for _, tc := range textCalls() {
				t.Run(c.name+"/"+r.name+"/"+tc.name, func(t *testing.T) {
					if tc.exempt != "" {
						t.Skip(tc.exempt)
					}
					var kept any
					var err error
					got := allocatedBy(func() { kept, err = tc.call(in, n, r) })
					_ = kept
					multiple := boundMultiple
					if tc.patch {
						multiple = patchMultiple
					}
					if allowed := uint64(multiple*byteBound + nodeBytes*nodeBound + inputMultiple*len(in)); got > allowed {
						t.Errorf("allocated %d MiB, more than %d MiB (%v)", got>>20, allowed>>20, err)
					}
					// A value that does not fit the target is not what is tested here.
					if err != nil && !errors.Is(err, oneyaml.ErrLimit) && !expected(err) {
						t.Errorf("%.300v", err)
					}
				})
			}
		}
	}
}

// expected reports an error that comes of a cell's shape not fitting its call.
func expected(err error) bool {
	var te *oneyaml.TypeError
	var ve *yamlv3.TypeError
	if errors.As(err, &te) || errors.As(err, &ve) {
		return true
	}
	s := err.Error()
	for _, m := range []string{"cannot unmarshal", "invalid map key", "unsupported map key", "a non-string key", "cannot be the key", "must be scalars", "anchor in use", "not a string", "map merge requires", "cannot use"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}
