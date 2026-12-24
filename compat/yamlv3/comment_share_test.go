package yaml_test

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"

	yaml "oneyaml.dev/go/compat/yamlv3"
)

type commented struct{ head, line, foot string }

type commentHook struct{ seen []commented }

func (h *commentHook) UnmarshalYAML(n *yaml.Node) error {
	for _, x := range append([]*yaml.Node{n}, n.Content...) {
		h.seen = append(h.seen, commented{x.HeadComment, x.LineComment, x.FootComment})
		// Writing to the Node must not reach the next call.
		x.HeadComment, x.LineComment, x.FootComment = "mine", "mine", "mine"
	}
	return nil
}

// Hook calls that aliases make for one node share the text of its comments.
func TestAliasedNodeCommentsAreReadOnce(t *testing.T) {
	in := "- &a\n  # " + strings.Repeat("c", 1000) + "\n  k: v # line\n  # foot\n" + strings.Repeat("- *a\n", 5)
	var v []commentHook
	if err := yaml.Unmarshal([]byte(in), &v); err != nil {
		t.Fatal(err)
	}
	if len(v) != 6 {
		t.Fatal(len(v))
	}
	// The first call is for the node itself, the rest for aliases to it.
	want := v[1].seen
	for i, call := range v[1:] {
		if len(call.seen) != len(want) {
			t.Fatal(i, call.seen)
		}
		for j, c := range call.seen {
			if c != want[j] || c != v[0].seen[j] {
				t.Errorf("call %d node %d: %q, want %q", i+1, j, c, v[0].seen[j])
			}
			if c.head != "" && unsafe.StringData(c.head) != unsafe.StringData(want[j].head) {
				t.Errorf("call %d node %d holds a copy of the comment", i+1, j)
			}
		}
	}
}

// The comment is read once, not once for each alias: 200 MB of text is not made.
func TestAliasedCommentIsNotMadeAgain(t *testing.T) {
	in := "- &a\n  # " + strings.Repeat("c", 100_000) + "\n  k: v\n" + strings.Repeat("- *a\n", 2000)
	var v []commentHook
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := yaml.Unmarshal([]byte(in), &v)
	runtime.ReadMemStats(&after)
	if err != nil || len(v) != 2001 {
		t.Fatal(len(v), err)
	}
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 20 {
		t.Errorf("allocated %d MiB", got)
	}
}
