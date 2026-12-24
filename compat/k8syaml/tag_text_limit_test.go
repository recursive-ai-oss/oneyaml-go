package yaml_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	oneyaml "oneyaml.dev/go"
	yaml "oneyaml.dev/go/compat/k8syaml"
)

// Written-out tags count against the alias byte limit: those under a declared
// handle, and any tag that an alias writes out again.
func TestWrittenOutTagsCountAgainstAliasBytes(t *testing.T) {
	long := strings.Repeat("a", 200_000)
	var b strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&b, "- !e!t%d v\n", i)
	}
	aliases := strings.Repeat("- *a\n", 4000)
	for name, in := range map[string]string{
		"handle":      "%TAG !e! tag:x," + long + "\n---\n" + b.String(),
		"aliased":     "- &a !<tag:x," + long + "> v\n" + aliases,
		"aliased key": "- &a {!<tag:x," + long + "> k: v}\n" + aliases,
		"merged key":  "- &a {!<tag:x," + long + "> k: v}\n" + strings.Repeat("- {<<: *a}\n", 4000),
	} {
		t.Run(name, func(t *testing.T) {
			var m0, m1 runtime.MemStats
			runtime.ReadMemStats(&m0)
			_, err := yaml.YAMLToJSON([]byte(in))
			runtime.ReadMemStats(&m1)
			if got := (m1.TotalAlloc - m0.TotalAlloc) >> 20; got > 400 {
				t.Errorf("allocated %d MiB", got)
			}
			if !errors.Is(err, oneyaml.ErrMaxAliasBytes) {
				t.Errorf("got %.200v, want a MaxAliasBytes limit error", err)
			}
		})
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
	var v []map[string]string
	if err := yaml.Unmarshal([]byte(b.String()), &v); err != nil || len(v) != 10_000 {
		t.Fatal(len(v), err)
	}
}
