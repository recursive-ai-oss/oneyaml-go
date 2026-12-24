package oneyaml

import (
	"errors"
	"testing"
)

// decodePart reads itself through its Node, and through the function form.
type decodePart struct{ v any }

func (p *decodePart) UnmarshalYAML(n Node) error { return n.Decode(&p.v) }

type decodePartFunc struct{ v any }

func (p *decodePartFunc) UnmarshalYAML(f func(any) error) error { return f(&p.v) }

// An alias refers to an anchor of its own document, however much of the document
// is read.
func TestPartialReadKeepsToItsDocument(t *testing.T) {
	for name, src := range map[string]string{
		"plain":          "a: &n one\n---\nb: [*n ]\n",
		"tagged":         "a: &n !t 1\n---\nb: [*n ]\n",
		"tagged root":    "&n !t 1\n---\nb: [*n ]\n",
		"through anchor": "- &n !t 1\n---\nm: &m [*n ]\nb: [*m ]\n",
	} {
		t.Run(name, func(t *testing.T) {
			d, err := Parse([]byte(src))
			if err != nil {
				t.Fatal(err)
			}
			doc := d.Doc(1)
			var v any
			whole := doc.Decode(&v)
			var se *SyntaxError
			if !errors.As(whole, &se) {
				t.Fatalf("whole document: %v, want an undefined alias", whole)
			}
			check := func(how string, err error) {
				t.Helper()
				var got *SyntaxError
				if !errors.As(err, &got) || got.Msg != se.Msg || got.Line != se.Line || got.Column != se.Column {
					t.Errorf("%s: %v, want %v", how, err, whole)
				}
			}
			check("Get", doc.Get("/b", &v))
			check("Get item", doc.Get("/b/0", &v))
			var n Node
			if err := doc.Get("/b", &n); err != nil {
				t.Fatal(err)
			}
			check("Node.Decode", n.Decode(&v))
			_, err = Marshal(n)
			if err == nil {
				t.Error("Marshal of the Node: no error")
			}
			var h struct{ B decodePart }
			var f struct{ B decodePartFunc }
			for how, err := range map[string]error{"hook": doc.Decode(&h), "func hook": doc.Decode(&f), "hook under Get": doc.Get("/b", &h.B)} {
				if err == nil {
					t.Errorf("%s: read %v %v", how, h.B.v, f.B.v)
				}
			}
		})
	}
}

// An anchor of the same document before the part is still found, also when an
// earlier document has one of the same name.
func TestPartialReadFindsItsOwnAnchor(t *testing.T) {
	d, err := Parse([]byte("a: &n !t 1\n---\na: &n two\nb: [*n ]\n"))
	if err != nil {
		t.Fatal(err)
	}
	var v []string
	if err := d.Doc(1).Get("/b", &v); err != nil || len(v) != 1 || v[0] != "two" {
		t.Fatalf("%q, %v", v, err)
	}
}
