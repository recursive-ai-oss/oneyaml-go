package oneyaml

import (
	"io"
	"strings"
	"testing"
)

// panics reads itself and then panics.
type panics struct{}

func (*panics) UnmarshalYAML(Node) error { panic("hook") }

// A program that recovers a panic of its hook and goes on with the same Decoder
// keeps what was read before the panic, so the next documents count too.
func TestRecoveredHookPanicKeepsCounting(t *testing.T) {
	for _, aliases := range []int{20, 1} {
		doc := "---\nl:\n" + strings.ReplaceAll("  "+aliasDoc(aliases), "\n-", "\n  -") + "z: 1\n"
		dec := NewDecoder(strings.NewReader(strings.Repeat(doc, 2500)), Untrusted())
		var err error
		read := 0
		for ; err == nil; read++ {
			err = func() (err error) {
				defer func() { _ = recover() }()
				var v struct {
					L any
					Z panics
				}
				return dec.Decode(&v)
			}()
		}
		if err == io.EOF {
			t.Fatalf("%d aliases: all %d documents read", aliases, read-1)
		}
		wantFileLimit(t, err, LimitMaxAliasNodes)
		if limit := 100_000/(aliases*51) + 2; read > limit {
			t.Fatalf("%d aliases: %d documents before the refusal, want at most %d", aliases, read, limit)
		}
	}
}

// A kept Document that grows through edits gets the figures of its present size,
// however early it was first read, and keeps them when an edit shortens it.
func TestFileFiguresFollowTheDocument(t *testing.T) {
	t.Run("bytes", func(t *testing.T) {
		d, err := Parse([]byte("a: &a x\nb: *a\n---\nc: 1\n"), Untrusted())
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range []func() error{
			func() error { return d.Apply(PatchOp{Op: "copy", From: "/a", Path: "/c"}) },
			func() error { return d.Set("/big", strings.Repeat("x", 9<<20)) },
			func() error { return d.Apply(PatchOp{Op: "copy", From: "/big", Path: "/d"}) },
		} {
			if err := op(); err != nil {
				t.Fatal(err)
			}
		}
		given := d.s.file.Load().GivenBytes.Load()
		if given < 9<<20 {
			t.Fatalf("%d bytes given", given)
		}
		if err := d.Set("/big", ""); err != nil {
			t.Fatal(err)
		}
		if err := d.Set("/d", ""); err != nil {
			t.Fatal(err)
		}
		if err := d.Apply(PatchOp{Op: "copy", From: "/a", Path: "/e"}); err != nil {
			t.Fatal(err)
		}
		if got := d.s.file.Load().GivenBytes.Load(); got < given {
			t.Fatalf("%d bytes given, was %d", got, given)
		}
	})
	rows := make([][]int, 80)
	for i := range rows {
		rows[i] = make([]int, 1000)
	}
	row := "[" + strings.Repeat("0,", 999) + "0]"
	text := "[" + strings.Repeat(row+",", 79) + row + "]"
	// Every way for a program to write values of its own.
	for name, write := range map[string]func(d *Document) error{
		"set":   func(d *Document) error { return d.Set("/rows", rows) },
		"apply": func(d *Document) error { return d.Apply(PatchOp{Op: "replace", Path: "/rows", Value: rows}) },
		"patch": func(d *Document) error {
			return d.ApplyPatch([]byte(`[{"op":"add","path":"/rows","value":` + text + `}]`))
		},
		"merge": func(d *Document) error { return d.ApplyMergePatch([]byte(`{"rows":` + text + `}`)) },
	} {
		t.Run("nodes, "+name, func(t *testing.T) {
			item := "[" + strings.Repeat("1,", 99) + "1]"
			d, err := Parse([]byte("t: &t "+item+"\nrows: 0\nitems:\n- *t\n---\nx: 1\n"), Untrusted())
			if err != nil {
				t.Fatal(err)
			}
			var v any
			if err := d.Decode(&v); err != nil {
				t.Fatal(err)
			}
			if err := write(d); err != nil {
				t.Fatal(err)
			}
			// Eleven patches, each adding a hundred uses of a hundred nodes: past
			// 100,000, and under twice what the Document now holds.
			for range 11 {
				ops := make([]PatchOp, 100)
				for i := range ops {
					ops[i] = PatchOp{Op: "copy", From: "/items/0", Path: "/items/-"}
				}
				if err := d.Apply(ops...); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.Decode(&v); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("parsed size is the least", func(t *testing.T) {
		d, err := Parse([]byte("a: &a x\nb: *a\nbig: ["+strings.Repeat("1,", 1000)+"1]\n---\nc: 1\n"), Untrusted())
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Set("/big", 0); err != nil {
			t.Fatal(err)
		}
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		if got := d.s.file.Load().GivenNodes.Load(); got < 1000 {
			t.Fatalf("%d nodes given", got)
		}
	})
}

// The test steps of one patch each have the node bound, and keep nothing: they
// do not add up against the file.
func TestPatchTestStepsDoNotAddUp(t *testing.T) {
	item := "[" + strings.Repeat("1,", 99) + "1]"
	src := "t: &t " + item + "\nl: [" + strings.Repeat("*t,", 599) + "*t]\n---\nx: 1\n"
	d, err := Parse([]byte(src), Untrusted())
	if err != nil {
		t.Fatal(err)
	}
	want := make([]any, 600)
	for i := range want {
		one := make([]any, 100)
		for j := range one {
			one[j] = 1
		}
		want[i] = one
	}
	test := PatchOp{Op: "test", Path: "/l", Value: want}
	if err := d.Apply(test, test, test); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.s.file.Load().Totals(); got != 60_600 {
		t.Fatalf("%d nodes counted, want one step's 60600", got)
	}
}
