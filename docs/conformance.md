# Conformance

How oneyaml-go scores against the [yaml-test-suite](https://github.com/yaml/yaml-test-suite) and the oneyaml family's own cases, and every case it does not pass.

The cases come from our conformance suite, which drives the library through `Parse`, `Unmarshal`, `Marshal`, `ApplyPatch` and `ApplyMergePatch`. The suite is not published; the maintainers run it for each release and paste its report below.

## Results

<!-- suite-report:conformance -->
Method: our internal conformance suite (corpus digest `bbc28c6814e6`, harness revision `1c79660fdd21`), every case including the slow ones, run 2026-10-17, library revision `455a59c153b3`, yaml-test-suite `data-2022-01-17` (revision `6e6c296a`) plus 609 internal cases. Generated from the suite's result file; do not edit.

## oneyaml-go 455a59c153b3

Language: go. Run date: 2026-10-17. 1290 cases in 20.443 s (full mode).

| Group | Cases | Loose | Strict | Strict, corrected | Unsupported | Strict only | Emulated |
|---|---:|---:|---:|---:|---:|---:|---:|
| yaml-test-suite · events · invalid input | 94 | 94/94 | 0/94 | 0/94 | 0 | 94 | 0 |
| yaml-test-suite · events · valid input | 308 | 308/308 | 308/308 | – | 0 | 0 | 0 |
| yaml-test-suite · values (in.json) · valid input | 279 | 278/279 | 278/279 | 279/279 | 0 | 0 | 0 |
| internal cases · diagnostics · events | 47 | 47/47 | 47/47 | – | 0 | 0 | 0 |
| internal cases · diagnostics · values | 2 | 2/2 | 2/2 | – | 0 | 0 | 0 |
| internal cases · edit · edits by patch | 324 | 324/324 | 324/324 | – | 0 | 0 | 0 |
| internal cases · emit · values written | 33 | 33/33 | 33/33 | – | 0 | 0 | 0 |
| internal cases · parse · events | 34 | 34/34 | 34/34 | – | 0 | 0 | 0 |
| internal cases · parse · values | 19 | 19/19 | 19/19 | – | 0 | 0 | 0 |
| internal cases · roundtrip · edits by patch | 30 | 30/30 | 30/30 | – | 0 | 0 | 0 |
| internal cases · safety · edits by patch | 11 | 11/11 | 11/11 | – | 0 | 0 | 0 |
| internal cases · safety · events | 33 | 33/33 | 33/33 | – | 0 | 0 | 0 |
| internal cases · safety · values | 18 | 18/18 | 18/18 | – | 0 | 0 | 0 |
| internal cases · schema · edits by patch | 3 | 3/3 | 3/3 | – | 0 | 0 | 0 |
| internal cases · schema · values | 55 | 49/55 | 49/55 | – | 0 | 0 | 0 |
| **yaml-test-suite · events · all 402** | 402 | 402/402 | 308/402 | 308/402 | 0 | 94 | 0 |

Cases whose expected bytes rest on a convention of our conformance suite (the specification does not decide them; see the edit conventions of our conformance suite). They are counted in the table above too.

| Group | Cases | Loose pass | Loose fail | Strict pass | Strict fail | Unsupported |
|---|---:|---:|---:|---:|---:|---:|
| internal cases · diagnostics · events | 2 | 2 | 0 | 2 | 0 | 0 |
| internal cases · edit · edits by patch | 90 | 90 | 0 | 90 | 0 | 0 |
| internal cases · parse · values | 1 | 1 | 0 | 1 | 0 | 0 |
| internal cases · safety · edits by patch | 4 | 4 | 0 | 4 | 0 | 0 |
| internal cases · schema · edits by patch | 3 | 3 | 0 | 3 | 0 | 0 |
| internal cases · schema · values | 8 | 8 | 0 | 8 | 0 | 0 |
| **all** | 108 | 108 | 0 | 108 | 0 | 0 |

Cases where the strict verdict adds the family's writing convention to the specification (loose is the specification). They are counted in the table above too.

| Group | Cases | Loose pass | Strict pass | Fail only strict | Unsupported |
|---|---:|---:|---:|---:|---:|
| internal cases · emit · values written | 12 | 12 | 12 | 0 | 0 |

Known deviations listed: 14. Unlisted failures: 0. Stale entries: 0.

| Case | Expectation | Mode | Verdict | Reason |
|---|---|---|---|---|
| `own:schema/code-constructing-tags-are-kept-or-refused` | primary | loose | fail | accepted with a wrong result: $[0]: expected {'$tagged': {'tag': 'tag:yaml.org,2002:python/object/appl..., got ['echo hi'] |
| `own:schema/code-constructing-tags-are-kept-or-refused` | primary | strict | fail | accepted with a wrong result: $[0]: expected {'$tagged': {'tag': 'tag:yaml.org,2002:python/object/appl..., got ['echo hi'] |
| `own:schema/global-tag-uri-is-kept` | primary | loose | fail | Value differs at $[0]: expected {'$tagged': {'tag': 'tag:example.com,2000:shape', 'value'..., got [1, 2] |
| `own:schema/global-tag-uri-is-kept` | primary | strict | fail | Value differs at $[0]: expected {'$tagged': {'tag': 'tag:example.com,2000:shape', 'value'..., got [1, 2] |
| `own:schema/local-tag-on-a-collection-is-kept` | primary | loose | fail | Value differs at $[0]: expected {'$tagged': {'tag': '!shape', 'value': {'kind': 'circle',..., got {'kind': 'circle', 'r': 2} |
| `own:schema/local-tag-on-a-collection-is-kept` | primary | strict | fail | Value differs at $[0]: expected {'$tagged': {'tag': '!shape', 'value': {'kind': 'circle',..., got {'kind': 'circle', 'r': 2} |
| `own:schema/mapping-as-a-mapping-key` | primary | loose | fail | Rejects valid input: 'oneyaml: line 1, column 3: a collection cannot be the key of a generic mapping (Go map keys must be comparable)' |
| `own:schema/mapping-as-a-mapping-key` | primary | strict | fail | Rejects valid input: 'oneyaml: line 1, column 3: a collection cannot be the key of a generic mapping (Go map keys must be comparable)' |
| `own:schema/sequence-as-a-mapping-key` | primary | loose | fail | Rejects valid input: 'oneyaml: line 1, column 3: a collection cannot be the key of a generic mapping (Go map keys must be comparable)' |
| `own:schema/sequence-as-a-mapping-key` | primary | strict | fail | Rejects valid input: 'oneyaml: line 1, column 3: a collection cannot be the key of a generic mapping (Go map keys must be comparable)' |
| `own:schema/unresolved-tag-is-kept` | primary | loose | fail | Value differs at $[0]: expected {'$tagged': {'tag': '!color', 'value': 'red'}}, got 'red' |
| `own:schema/unresolved-tag-is-kept` | primary | strict | fail | Value differs at $[0]: expected {'$tagged': {'tag': '!color', 'value': 'red'}}, got 'red' |
| `yts:UGM3@value` | primary | loose | fail | Value differs at $[0].product[0].price: expected 450, got 450.0 |
| `yts:UGM3@value` | primary | strict | fail | Value differs at $[0].product[0].price: expected 450, got 450.0 |
<!-- end suite-report:conformance -->

- **Loose** counts the outcome: the expected events, value or bytes for valid input, an error for invalid input.
- **Strict** also checks the error category and position and the events before an error. `Parse` returns no partial document, so strict cannot pass the invalid-input row of the suite; the suite's diagnostics cases check category and position instead.
- **Strict, corrected** uses the suite's corrected expectation where the upstream one is wrong.

## Known deviations

Each is a difference in the Go value that `Unmarshal` into `any` produces. The `Document` and `Node` API keep the information.

| Case | What happens | Where to get the full information |
|---|---|---|
| `yts:UGM3@value` | The suite records `450` for `450.00`; the Core schema reads the float `450.0`, as the suite's corrected expectation does. | none needed |
| `own:schema/unresolved-tag-is-kept` | A local tag the schema does not know, such as `!color red`, is dropped; the value is the string `red`. | `Node.ExplicitTag`, `Node.TagAsWritten` |
| `own:schema/local-tag-on-a-collection-is-kept` | A local tag on a mapping or sequence is dropped. | `Node.ExplicitTag` |
| `own:schema/global-tag-uri-is-kept` | A global tag such as `tag:example.com,2000:shape` is dropped. | `Node.ExplicitTag` |
| `own:schema/code-constructing-tags-are-kept-or-refused` | A tag such as `!!python/object/apply:os.system` is dropped and the value read as plain data. Nothing is constructed or run. | `Node.ExplicitTag` |
| `own:schema/mapping-as-a-mapping-key` | A mapping used as a key is refused, because a Go map cannot hold it. | `Parse`, `Node.Entry` |
| `own:schema/sequence-as-a-mapping-key` | The same for a sequence used as a key. | `Parse`, `Node.Entry` |

The suite fails the run if a case not on this list fails, or if a listed case starts to pass.
