package parse

import (
	"io"
	"strconv"
	"strings"
	"testing"
)

// Looking up a %TAG handle does not take work that grows with the number of
// directives: a few comparisons for each tag and each directive.
func TestTagHandleLookupWork(t *testing.T) {
	const n = 5000
	var b strings.Builder
	for i := range n {
		b.WriteString("%TAG !h" + strconv.Itoa(i) + "! tag:x," + strconv.Itoa(i) + ":\n")
	}
	b.WriteString("---\n" + strings.Repeat("- !h0!x v\n", n))
	p := New([]byte(b.String()), -1)
	for {
		if _, err := p.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if p.compared > 8*n {
		t.Errorf("%d handle comparisons for %d directives and %d tags", p.compared, n, n)
	}
}

// The map that takes over at many directives answers as the comparisons do.
func TestManyTagDirectives(t *testing.T) {
	for _, n := range []int{1, fewDirectives, fewDirectives + 1, fewDirectives + 2, 40} {
		var head, body strings.Builder
		for i := range n {
			head.WriteString("%TAG !h" + strconv.Itoa(i) + "! p" + strconv.Itoa(i) + ":\n")
			body.WriteString("- !h" + strconv.Itoa(i) + "!x v\n")
		}
		p := New([]byte(head.String()+"---\n"+body.String()), -1)
		var got []string
		for {
			ev, err := p.Next()
			if err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if ev.HasTag() {
				tag, err := p.AppendTag(nil, &ev)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, string(tag))
			}
		}
		if len(got) != n {
			t.Fatal(n, len(got))
		}
		for i, tag := range got {
			if want := "p" + strconv.Itoa(i) + ":x"; tag != want {
				t.Errorf("%d directives: tag %d is %q, want %q", n, i, tag, want)
			}
		}
		dup := head.String() + "%TAG !h0! q:\n---\n"
		if _, err := drain(New([]byte(dup), -1)); err == nil {
			t.Errorf("%d directives: a duplicate was accepted", n)
		}
	}
}

func drain(p *Parser) (n int, err error) {
	for {
		if _, err := p.Next(); err == io.EOF {
			return n, nil
		} else if err != nil {
			return n, err
		}
		n++
	}
}
