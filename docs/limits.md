# Limits

How to bound the time and memory that YAML input can cost you, and which bound does what.

By default, nesting depth, alias expansion, the digits of a number and the work of a patch are bounded. `Untrusted()` tightens those and also bounds input size, scalar length and documents per stream; use it, sized for your data, for any input you do not control.

| Option | Effect |
|---|---|
| none | `DefaultLimits()`: bounds that real documents do not reach but that stop alias bombs and runaway nesting |
| `Untrusted()` | `UntrustedLimits()`: tighter bounds, plus caps on input, scalar and stream size |
| `Limits(LimitSet)` | changes only the fields you set; `NoBound` (any negative value) lifts one bound |
| `NoLimits()` | no bound at all. Only for input you trust |

Options apply in order, so `Untrusted(), Limits(LimitSet{MaxDepth: 50})` keeps every untrusted bound and tightens depth. The presets, where 0 means no bound:

<!-- example: ExampleDefaultLimits -->
```go
fmt.Printf("%+v\n", oneyaml.DefaultLimits())
fmt.Printf("%+v\n", oneyaml.UntrustedLimits())
// Output:
// {MaxDepth:10000 MaxAliasNodes:1000000 MaxAliasBytes:67108864 MaxInputBytes:0 MaxScalarBytes:0 MaxDocuments:0 MaxNumberDigits:100000 MaxPatchWorkRatio:256 perFile:false}
// {MaxDepth:1000 MaxAliasNodes:100000 MaxAliasBytes:8388608 MaxInputBytes:67108864 MaxScalarBytes:16777216 MaxDocuments:10000 MaxNumberDigits:4300 MaxPatchWorkRatio:32 perFile:true}
```

## Untrusted input

<!-- example: ExampleUntrusted -->
```go
deep := strings.Repeat("[", 2000) + strings.Repeat("]", 2000)
var v any

// The default depth limit lets this through; Untrusted does not.
fmt.Println(oneyaml.Unmarshal([]byte(deep), &v))
err := oneyaml.Unmarshal([]byte(deep), &v, oneyaml.Untrusted())
var le *oneyaml.LimitError
if errors.As(err, &le) {
	fmt.Println(le.Limit, le.Max, le.Option)
}
// Output:
// <nil>
// MaxDepth 1000 Limits (MaxDepth)
```

## Each limit

| `LimitSet` field | What it bounds |
|---|---|
| `MaxDepth` | nesting of collections, in input and when writing |
| `MaxAliasNodes` | nodes produced by expanding aliases; with `MergeKeys()`, also the keys a lookup reads in `<<` merge sources |
| `MaxAliasBytes` | the values, anchor names and long tags that aliases bring in again, the written-out tags of a `%TAG` handle, and the bytes a patch copies |
| `MaxInputBytes` | the size of the input, and of the document after an edit or patch, in the document's own encoding |
| `MaxScalarBytes` | the length of one scalar |
| `MaxDocuments` | documents in one stream |
| `MaxNumberDigits` | digits of a scalar converted to a number, including plain number keys in parts the target ignores |
| `MaxPatchWorkRatio` | text one patch's edits may read again, as a multiple of the document plus the patch ([Bounds](patches.md#bounds)) |

An alias bound left at its default grows with the document: it is never less than ten times the document's own nodes or bytes (two times with `Untrusted()`), so a large document that reuses its anchors is not refused. A bound you set applies exactly.

### Per document, or for the whole file

Under the default limits each document has the alias bounds, `MaxAliasNodes` and `MaxAliasBytes`, to itself. One thing is counted for the whole file under any limits: the written-out `%TAG` tags that `Parse` checks.

The alias bounds of `Untrusted()` cover all documents of one file or stream together: what each of them expands adds up in one count, for nodes and for bytes, and the written-out tags of `%TAG` handles are part of the bytes. A copy of `UntrustedLimits()` with a field changed keeps this, and so do bounds set with `Limits` after `Untrusted()`. Bounds built from `DefaultLimits()`, or set with `Limits` without `Untrusted()`, stay per document.

- **The figure.** It is the larger of the bound of `UntrustedLimits()` and twice the nodes, or bytes, that the file has given: what a `Decoder` has read so far, or what `Parse` was given. To the latter comes what your program writes into the `Document` (values you set or add, and the values of patches), as far as the document has grown by it. What edits and patches copy from the file never raises the figure, aliases written out and indentation included, and an edit that shortens the document does not lower it. A bound you set with `Limits` applies exactly as given to the whole file. Each document is also still held to the figure it would have on its own, which follows its present size.
- **A higher bound for one read.** It lets that read count more, and what it counts stays in the total for later reads under the lower bound. If a file needs more, give the bound to `Parse` or `NewDecoder`.
- **What adds up.** The total is the sum, over the documents of the file, of the most that one single read, patch or copy of each document has counted. Reading or patching a document again adds nothing unless it counts more than any before it, so a program that reads a document part by part, one `Get` or `Node.Decode` at a time, adds only the largest of those parts. The documents are those a `Decoder` reads, with the Nodes your hooks keep from them, or those a `Document` and its `Doc` views hold. A patch `copy` counts the nodes it copies as well as their text. A patch that is refused leaves nothing counted; a read that is refused may leave what it had counted.
- **When it is checked.** A read adds to the total every 64 nodes or 4 KiB that aliases bring in, and when it ends, so it can go less than that far past the bound on the file before it is refused. The bounds of one document are checked at every alias.
- **One document.** `Unmarshal` reads one document, and a `Document` that holds one has nothing to share.
- **Nodes kept from a `Decoder`.** Their shared count is that of the `Decoder`. Nodes kept from one opened without `Untrusted()` have none, also when you decode them with `Untrusted()`: give the option to `NewDecoder`.
- **The error** is a `*LimitError` whose `What` starts with `whole-file`. Raise `MaxAliasNodes` or `MaxAliasBytes`, as `Limit` and `Option` say: `Untrusted(), Limits(LimitSet{MaxAliasNodes: 1_000_000})`.

`MaxAliasBytes` bounds the text that aliases, tags and patches add to what is in the document. It is counted before the text is made:

- **An alias brings a node in again.** Every node reached through an alias counts its value, its anchor name and its tag: the longer of the tag as written and its written-out length, if that is more than 32 bytes. It is counted when reading, when an edit or patch copies or writes aliases out, in a patch `test`, and in both compat packages. JSON made from such a value (by `compat/k8syaml`, or for an `UnmarshalJSON` method) counts as it is escaped. An `UnmarshalYAML` method given a node through an alias also counts the node's source text and comments.
- **A tag is written out longer than it stands.** In a document that declares `%TAG`, every tag that uses a declared handle counts its written-out length (the prefix plus the suffix) as it is read. `Parse` counts the tags of the whole stream; `Unmarshal` and a `Decoder` count each document. An edit that writes tags under a prefix the document declares is refused when they and the tags already in the document come to more than the bound; the tags of a value it replaces still count. A patch `copy` counts the tags it writes again.
- **A patch writes a value deeper.** The indentation that a patch or merge patch adds to what it writes counts, as do the keys its operations read again through merge keys.

Nodes are bounded with the bytes, by `MaxAliasNodes`, and over all the operations of one patch. When a tag read from the text goes over, the error's `What` gives its line and column.

Two things are not counted:

- `Node.Target` (and in `compat/yamlv3` the `Alias` field of a `Node`) hands your program the node an alias names, and calls such as `Value`, `Anchor`, `TagAsWritten` and `ExplicitTag` cannot return an error. Following aliases yourself can repeat text without limit: one call returns at most one node's text, so count what you keep when the input is not yours.
- Indentation of deeply nested data that your program writes itself, with `Marshal`, `Set` or `compat/k8syaml`'s `JSONToYAML`, can make the output much longer than what you gave.

- **Memory held by a `Document`.** It keeps the text and an index of it, an order of magnitude more than the text for dense input. Set `MaxInputBytes` for outside input.
- **Documents of 2 GiB or more**, which `Parse` refuses and no option allows.
- **`Marshal` output.** A value shared in several places is written once per place, as `encoding/json` does, so the output can be far larger than the value in memory.
- **All the documents of a file, under the default limits.** The alias bounds start again with each document, so a program that keeps what it read from every document can hold up to those bounds once for each. `Untrusted()` bounds them together ([above](#per-document-or-for-the-whole-file)).
- **The compat packages.** `compat/yamlv3` and `compat/k8syaml` always run with the default limits, so their alias bounds are per document, and no option changes that. For input from outside, read with the `oneyaml` package and `Untrusted()`.
- **Your own hooks.** A hook's `Node.Decode` shares the caller's bounds and can only tighten them, but the code you write in a hook is not limited.

<!-- example: ExampleLimitError -->
```go
deep := strings.Repeat("[", 100) + strings.Repeat("]", 100)
err := oneyaml.Unmarshal([]byte(deep), new(any), oneyaml.Limits(oneyaml.LimitSet{MaxDepth: 50}))

fmt.Println(errors.Is(err, oneyaml.ErrLimit), errors.Is(err, oneyaml.ErrMaxDepth), errors.Is(err, oneyaml.ErrMaxInputBytes))
var le *oneyaml.LimitError
if errors.As(err, &le) {
	switch le.Limit {
	case oneyaml.LimitMaxDepth:
		fmt.Println("too deep:", le.Max, le.Option)
	}
}
// Output:
// true true false
// too deep: 50 Limits (MaxDepth)
```

## Which options apply where

An option that does not concern a call is ignored. Patches take no options of their own: they use those given to `Parse`, as `Set`, `Rename` and the comment setters do. A limit given to `Get`, `Decode` or `Node.Decode` applies to that read only ([Reading values back](editing.md#reading-values-back)).

| Option | `Unmarshal`, `Decoder` | `Parse` | `Get`, `Decode`, `Node.Decode` | Patches | `Marshal`, `Encoder` |
|---|---|---|---|---|---|
| `KnownFields` | applies | kept for later reads | applies | no effect | ignored |
| `MergeKeys` | applies | kept for reads, pointers and edits | applies | `test` and `copy` `from` read merged keys | ignored |
| `YAML11Strings` | ignored | kept for edits | ignored | quotes new strings | ignored (`Marshal` always quotes) |
| `Indent` | ignored | ignored (edits follow the file) | ignored | ignored | applies |
| `MaxDepth` | applies | applies, and kept | applies | patch text and values | applies |
| `MaxAliasNodes` | applies | kept | applies | copies and written-out aliases | ignored |
| `MaxAliasBytes` | applies | applies to `%TAG` tags, and kept | applies | patch text, copies and written-out aliases | ignored |
| `MaxInputBytes` | applies; a `Decoder` counts the whole stream | applies, and kept for edits | no effect | patch text and result | ignored |
| `MaxScalarBytes` | applies | applies, and kept | applies | not checked on written values | ignored |
| `MaxDocuments` | `Decoder` only | applies | no effect | no effect | ignored |
| `MaxNumberDigits` | applies | kept | applies | not checked on written values | numbers from `MarshalJSON` |
| `MaxPatchWorkRatio` | ignored | kept for patches | ignored | applies | ignored |

## Loading a configuration file strictly

Combine `KnownFields()`, so a misspelt key is an error, with `Untrusted()` and a `MaxInputBytes` sized for your files. `TypeError.All` lists every problem with its position:

<!-- example: Example_strictConfig -->
```go
type Config struct {
	Name     string `yaml:"name"`
	Replicas int    `yaml:"replicas"`
}
src := []byte("name: api\nreplica: 3\nreplicas: two\n")

// Decode into a fresh value and use it only when there is no error: a read
// that reports mismatches has still filled the fields it could.
var cfg Config
err := oneyaml.Unmarshal(src, &cfg,
	oneyaml.KnownFields(), // a misspelt key is an error, not skipped
	oneyaml.Untrusted(),   // bounds on size, depth, aliases and numbers
	oneyaml.Limits(oneyaml.LimitSet{MaxInputBytes: 1 << 20}), // sized for a config file
)
var te *oneyaml.TypeError
switch {
case errors.As(err, &te):
	for _, e := range te.All() {
		fmt.Printf("line %d, column %d: %s\n", e.Line, e.Column, e.Msg)
	}
	fmt.Println("unknown field:", errors.Is(err, oneyaml.ErrUnknownField))
case err != nil:
	// A *SyntaxError has a position too, and a *LimitError names the bound.
	log.Fatal(err)
default:
	fmt.Println(cfg.Name, cfg.Replicas)
}
// Output:
// line 2, column 1: field "replica" not found in type oneyaml_test.Config
// line 3, column 11: cannot unmarshal !!str `two` into int
// unknown field: true
```

`Unmarshal` reads the first document and leaves the value unchanged for empty input. To require exactly one document, read with `NewDecoder` and check that a second `Decode` returns `io.EOF`.

The compat packages take no options and always run with the default limits. Bound their input yourself; read one byte past the bound, because a reader cut off at the bound can leave a shorter document that is still valid YAML:

<!-- example: Example_compatBoundedInput -->
```go
const maxBytes = 1 << 20
r := strings.NewReader("replicas: 3\n") // a file or a request body

data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
if err != nil {
	log.Fatal(err)
}
if len(data) > maxBytes {
	log.Fatal("input is larger than 1 MiB")
}
var cfg struct {
	Replicas int `json:"replicas"`
}
if err := yaml.Unmarshal(data, &cfg); err != nil {
	log.Fatal(err)
}
fmt.Println(cfg.Replicas)
// Output: 3
```

Here `yaml` is `oneyaml.dev/go/compat/k8syaml`.

## What limits do not cover

<<<<<<< ours
- **Memory held by a `Document`.** It keeps the text and an index of it, an order of magnitude more than the text for dense input. Set `MaxInputBytes` for outside input.
- **Documents of 2 GiB or more**, which `Parse` refuses and no option allows.
- **`Marshal` output.** A value shared in several places is written once per place, as `encoding/json` does, so the output can be far larger than the value in memory.
- **Your own hooks.** A hook's `Node.Decode` shares the caller's bounds and can only tighten them, but the code you write in a hook is not limited.
=======
- **Memory held by a `Document`.** A `Document` keeps the text and an index of it. For ordinary files that is a few times the text; for dense input, such as long lists of tiny scalars, it is an order of magnitude more. Without `MaxInputBytes` nothing caps it, so set it (or use `Untrusted()`) for outside input.
- **Documents of 2 GiB or more.** A `Document` addresses its text with 32-bit offsets, so `Parse` refuses input of 2 GiB or more, and an edit or patch that would grow the text past that is refused. Both report `LimitMaxInputBytes` with an empty `Option`, because no option lifts this bound. Keep documents far below that.
- **`Marshal` output.** `Marshal` writes a value that is shared in several places once per place, as `encoding/json` does, so the output can be far larger than the value in memory. A value that contains itself is an error. When writing, `MaxDepth` bounds nesting and `MaxNumberDigits` bounds the numbers a `MarshalJSON` method returns; no other limit applies.
- **All the documents of a file, under the default limits.** The alias bounds start again with each document, so a program that keeps what it read from every document of a file or stream can hold up to those bounds once for each of them. `Untrusted()` bounds them together ([above](#per-document-or-for-the-whole-file)).
- **The compat packages.** `compat/yamlv3` and `compat/k8syaml` always run with the default limits and have no `Untrusted()` mode or other option to change them. Their alias bounds are therefore per document. For input from outside, read with the `oneyaml` package and `Untrusted()`.
- **Your own hooks.** An `Unmarshaler` that calls `Node.Decode`, or a func-style `UnmarshalYAML` that calls the function it is given, shares the alias budget of the call that invoked it and keeps its options, such as `KnownFields()` or a bound given to a `Document` read. Options a hook passes to `Node.Decode` can only tighten those bounds: for each one the stricter of the caller's and the hook's applies, so `NoLimits()` inside a hook does not lift them. The code you write in a hook, including `UnmarshalText` and `UnmarshalJSON`, is not limited.
>>>>>>> theirs

[SECURITY.md](../SECURITY.md) has the safety promises and how to report a problem.
