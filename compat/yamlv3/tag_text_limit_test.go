package yaml_test

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	oneyaml "oneyaml.dev/go"
	yaml "oneyaml.dev/go/compat/yamlv3"
)

// Tags written with a declared handle count, written out, against the alias byte
// limit, and are refused before they are built.
func TestWrittenOutTagsCountAgainstAliasBytes(t *testing.T) {
	var b strings.Builder
	b.WriteString("%TAG !e! tag:x," + strings.Repeat("a", 200_000) + "\n---\n")
	for i := range 4000 {
		fmt.Fprintf(&b, "- !e!t%d v\n", i)
	}
	in := []byte(b.String())
	for name, v := range map[string]any{"node": new(yaml.Node), "any": new(any)} {
		for route, read := range map[string]func() error{
			"unmarshal": func() error { return yaml.Unmarshal(in, v) },
			"decoder":   func() error { return yaml.NewDecoder(bytes.NewReader(in)).Decode(v) },
		} {
			t.Run(name+"/"+route, func(t *testing.T) { wantRefused(t, read) })
		}
	}
}

// An alias writes the tag of what it repeats out again, also for a node that is
// decoded from a Node.
func TestAliasedTagsCountAgainstAliasBytes(t *testing.T) {
	in := []byte("- &a !<tag:x," + strings.Repeat("a", 100_000) + "> v\n" + strings.Repeat("- *a\n", 8000))
	t.Run("unmarshal", func(t *testing.T) {
		wantRefused(t, func() error { var v []yaml.Node; return yaml.Unmarshal(in, &v) })
	})
	t.Run("node decode", func(t *testing.T) {
		var n yaml.Node
		if err := yaml.Unmarshal(in, &n); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, func() error { var v any; return n.Decode(&v) })
	})
}

// A Node holds the nodes its aliases refer to, so the long anchor names and
// tags inside them count each time they are built again.
func TestRebuiltAnchorTextCountsAgainstAliasBytes(t *testing.T) {
	long := strings.Repeat("a", 100_000)
	for name, head := range map[string]string{
		"anchor name": "- &a [&" + long + " x]\n",
		"tag":         "- &a [!<tag:x," + long + "> x]\n",
	} {
		t.Run(name, func(t *testing.T) {
			in := []byte(head + strings.Repeat("- [*a]\n", 8000))
			wantRefused(t, func() error { var v []yaml.Node; return yaml.Unmarshal(in, &v) })
		})
	}
	// Ordinary names, used often, are not counted.
	in := []byte("- &a [&inner x]\n" + strings.Repeat("- [*a]\n", 1000))
	var v []yaml.Node
	if err := yaml.Unmarshal(in, &v); err != nil || len(v) != 1001 {
		t.Fatal(len(v), err)
	}
}

func wantRefused(t *testing.T, read func() error) {
	t.Helper()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	err := read()
	runtime.ReadMemStats(&m1)
	if got := (m1.TotalAlloc - m0.TotalAlloc) >> 20; got > 400 {
		t.Errorf("allocated %d MiB", got)
	}
	if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
		t.Errorf("got %.200v, want a MaxAliasBytes limit error", err)
	}
}

// Long tags used thousands of times are ordinary input.
func TestManyLongTagsLoad(t *testing.T) {
	const prefix = "https://schemas.example.com/organisations/platform-engineering/inventory/resources/v2024-06-01/"
	var b strings.Builder
	b.WriteString("%TAG !r! " + prefix + "\n---\n")
	for i := range 10_000 {
		fmt.Fprintf(&b, "- !r!VirtualMachineScaleSet\n  name: node-%d\n", i)
	}
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(b.String()), &n); err != nil {
		t.Fatal(err)
	}
	if got := n.Content[0].Content[9999].Tag; got != prefix+"VirtualMachineScaleSet" {
		t.Fatal(got)
	}
	var v []map[string]string
	if err := n.Decode(&v); err != nil || len(v) != 10_000 {
		t.Fatal(len(v), err)
	}
	if err := yaml.Unmarshal([]byte(b.String()), &v); err != nil || len(v) != 10_000 {
		t.Fatal(len(v), err)
	}
}
