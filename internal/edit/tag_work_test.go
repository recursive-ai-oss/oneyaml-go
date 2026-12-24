package edit

import (
	"strconv"
	"strings"
	"testing"

	"oneyaml.dev/go/internal/cst"
)

// A Tags reads the %TAG directives of a document once, however many tags of it
// are resolved.
func TestTagsReadDirectivesOnce(t *testing.T) {
	const n = 1000
	var b strings.Builder
	for i := range n {
		b.WriteString("%TAG !h" + strconv.Itoa(i) + "! tag:x," + strconv.Itoa(i) + ":\n")
	}
	dirs := b.Len()
	b.WriteString("---\n" + strings.Repeat("- !h7!x v\n", n))
	src := []byte(b.String())
	var tree cst.Tree
	if err := cst.Build(&tree, src, -1); err != nil {
		t.Fatal(err)
	}
	var h Tags
	root := tree.Docs[0].Root
	seen := 0
	for i := tree.First(root); i != 0; i = tree.Nodes[i].Next {
		if got := h.Canon(&tree, src, i); got != "tag:x,7:x" {
			t.Fatal(got)
		}
		h.NodeCost(&tree, src, i)
		if _, err := h.FromTree(&tree, src, i); err != nil {
			t.Fatal(err)
		}
		seen++
	}
	if seen != n || h.scanned > dirs+len("---\n") {
		t.Errorf("read %d directive bytes for %d tags; the directives are %d", h.scanned, seen, dirs)
	}
}
