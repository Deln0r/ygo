# Shared types

The shared types are the data a document holds: `Map`, `Array`, `Text`
and the XML types, as in Yjs. Each is either a **root**, named in the
document (`ygo.NewMap(d, "settings")`), or **nested** inside another
shared type. Changes go through a write transaction; reads do not need
one unless another goroutine writes ([Getting started](getting-started.md#documents-shared-types-and-transactions)).

## Map

A `Map` holds values under string keys. When two replicas set the same
key concurrently, one value wins, the same one on every replica.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	m := ygo.NewMap(d, "profile")

	txn := d.WriteTxn()
	m.Set(txn, "name", "Ada")
	m.Set(txn, "age", int64(36))
	tags := m.SetArray(txn, "tags") // a nested Array
	tags.Push(txn, "math", "engines")
	txn.Commit()

	txn = d.WriteTxn()
	m.Delete(txn, "age")
	txn.Commit()

	fmt.Println(m.Len(), m.Has("age"), m.Get("name"))
	fmt.Println(tags.ToSlice())
}
```

```text
Output:
2 false Ada
[math engines]
```

`Range` visits the entries, `GetDoc` / `SetSubdoc` hold
[subdocuments](subdocuments.md), and `SetMap`, `SetArray` and `SetText`
create nested types under a key.

## Array

An `Array` is an ordered list. Concurrent inserts at the same index all
survive, in the same order on every replica.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	a := ygo.NewArray(d, "list")

	txn := d.WriteTxn()
	a.Push(txn, "b", "d")
	a.Insert(txn, 0, "a")
	a.InsertRange(txn, 2, []any{"c1", "c2"})
	a.Delete(txn, 3, 1) // "c2"
	txn.Commit()

	fmt.Println(a.Len(), a.ToSlice())
}
```

```text
Output:
4 [a b c1 d]
```

`Push` appends after the last item of the list, deleted or not, as yjs
`push` does; `Insert` at `Len()` goes right after the last live element.
The two differ only when deleted items at the end come back (undo) or
meet a concurrent insert.

## Text

A `Text` is a string edited by index. **Indexes and lengths count UTF-16
code units**, as JavaScript strings do, so the positions a JavaScript
peer sends mean the same characters here: a character outside the Basic
Multilingual Plane (most emoji) counts 2.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	t := ygo.NewText(d, "note")

	txn := d.WriteTxn()
	t.Insert(txn, 0, "hi 😀 there")
	t.Delete(txn, 0, 3) // "hi "
	txn.Commit()

	fmt.Println(t.String(), t.Length(), len(t.String()))
}
```

```text
Output:
😀 there 8 10
```

### Formatting and deltas

Text carries formatting as attributes on ranges, the model of rich-text
editors such as Quill, ProseMirror and Tiptap. `InsertWithAttributes`
inserts formatted text, `Format` sets attributes on a range (a `nil`
value removes one), `InsertEmbed` inserts a non-text value (an image, a
mention), and `ToDelta` reads the content back as a **delta**: a list
of operations in the Quill format, each a run of text or an embed with
its attributes. `ApplyDelta` applies a delta with `Retain`, `Delete`
and `Insert` operations, as `ytext.applyDelta` does.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	t := ygo.NewText(d, "body")

	txn := d.WriteTxn()
	t.Insert(txn, 0, "Hello world")
	t.Format(txn, 6, 5, ygo.Attrs{"bold": true})
	t.InsertEmbed(txn, 11, map[string]any{"image": "cat.png"})
	txn.Commit()

	txn = d.WriteTxn()
	t.ApplyDelta(txn, []ygo.DeltaOp{
		{Retain: 5},
		{Insert: ",", Attributes: ygo.Attrs{"italic": true}},
	})
	txn.Commit()

	for _, op := range t.ToDelta() {
		if op.Embed != nil {
			fmt.Println("embed", op.Embed)
			continue
		}
		fmt.Printf("%q %v\n", op.Insert, op.Attributes)
	}
}
```

```text
Output:
"Hello" map[]
"," map[italic:true]
" " map[]
"world" map[bold:true]
embed map[image:cat.png]
```

`Text.Observe` delivers the same delta shape for each change
([Events](events.md)). `SetAttribute` / `GetAttribute` set attributes on
the Text itself, not on a range.

## XML

`XmlFragment`, `XmlElement` and `XmlText` are the tree types of Yjs that
editor bindings such as y-prosemirror and Tiptap use. An element has a
node name, attributes and children; an `XmlText` is a `Text` (formatting
included) inside the tree.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	frag := ygo.NewXmlFragment(d, "prosemirror")

	txn := d.WriteTxn()
	p := frag.InsertXmlElement(txn, 0, "paragraph")
	p.SetAttribute(txn, "align", "left")
	p.InsertXmlText(txn, 0).Insert(txn, 0, "hello")
	txn.Commit()

	fmt.Println(frag.ToString())
}
```

```text
Output:
<paragraph align="left">hello</paragraph>
```

`SetAttributeAny` / `GetAttributeAny` hold attribute values of any value
kind (below), as yjs stores them; `SetAttribute` / `GetAttribute` are the
string forms.

## Nested types

`Map.SetMap`, `Map.SetArray`, `Map.SetText`, `Array.InsertMap`,
`Array.InsertArray` and `Array.InsertText` create a shared type inside
another; it syncs and is observed like a root (`ObserveDeep` on a parent
reports changes inside its children with their path). Deleting the key
or the array element deletes the nested type with its content.

## Positions that move with the text

An index into a Text or an Array goes stale when someone inserts before
it. A **relative position** anchors to an item instead, so a cursor or a
comment stays where it was; it encodes to the bytes of yjs's
`Y.encodeRelativePosition`, and resolves to an index against the
document's current state.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	d := ygo.NewDoc()
	t := ygo.NewText(d, "t")
	txn := d.WriteTxn()
	t.Insert(txn, 0, "world")
	txn.Commit()

	cursor, err := ygo.CreateRelativePositionFromTypeIndex(t, 0, 0) // before "w"
	if err != nil {
		panic(err)
	}
	txn = d.WriteTxn()
	t.Insert(txn, 0, "hello ")
	txn.Commit()

	abs, ok := ygo.CreateAbsolutePositionFromRelativePosition(d, cursor)
	fmt.Println(ok, abs.Index)
}
```

```text
Output:
true 6
```

`CreateAbsolutePositionFromRelativePosition` takes the document's locks
itself: do not call it inside an open transaction on the same document.

## Values

### What a value may be

`Map.Set`, the `Array` inserts and `XmlElement.SetAttributeAny` take the
values the lib0 Any encoding writes: `nil`, `ygo.Undefined{}`,
`ygo.BigInt`, `bool`, `string`, `int`, `int32`, `int64`, `float32`,
`float64`, `[]byte`, and `[]any` / `map[string]any` of those. Any other
value (a `[]string`, a `uint64`, a struct) panics with an error wrapping
`ygo.ErrUnsupportedValue` before the document changes, as yjs throws
(since 1.64.0; before, such a value was stored and broke every later
encoding of the document). A `[]byte` is stored as binary content, a
`Uint8Array` in yjs.

A value passed to the API belongs to the document from then on: do not
change it after the call, nor a value a read returns.

Embeds (`Text.InsertEmbed`) and format values (`Format`,
`InsertWithAttributes`) are JSON in yjs's V1 format: a value there that
is not one of the plain kinds above (a struct, a `json.RawMessage`) is
marshaled once, at the call, and stored as that JSON.

### Strings

lib0 rejects strings that are not valid UTF-8, so ygo makes every string
it is given valid at the call, before it becomes part of an item: each
byte that does not start a valid UTF-8 sequence becomes U+FFFD, so UTF-16
indexes into the string you passed still point at the same places
(values nested deeper than 1000 levels are not checked below that
depth). Updates arriving with invalid UTF-8 are rejected
(`ygo.ErrInvalidUTF8`); bytes an older release stored load as they
were.

### JavaScript values without a Go twin

JavaScript's `undefined`, `BigInt` and `-0` keep their identity: they
read as `ygo.Undefined{}`, `ygo.BigInt` and a `float64` negative zero,
and are written as lib0 writes them, checked byte for byte against yjs in
both directions. A BigInt set from Go reaches JavaScript as a BigInt,
except in a V1 format attribute or embed: those are JSON, where a BigInt
is a Number and loses digits beyond 2^53. V1, which is JSON, cannot carry
an `undefined` either (yjs cannot write such a document in V1 at all):
ygo writes null there, so a V1 reader, including the Go client's local
log, gets null; `json.Marshal` of a delta writes null for
`ygo.Undefined{}`.

A format attribute whose value is `undefined` itself is a marker of its
own and does what it does in yjs: an insert inheriting it clears it, a
format request with it writes the marker but leaves the run's markers
alone, and the attributes in effect and `ToDelta` keep the key.
`Text.InsertEmbed` refuses an undefined embed (`ygo.ErrUndefinedEmbed`,
where yjs throws); one a peer sent stays.

Where ygo renders a value as JSON (the mobile SDK, `ygo.JSONValue`), an
undefined object entry is left out and an undefined array entry is null,
as `JSON.stringify` does; a top-level undefined is null, -0 is 0, and a
BigInt, where `JSON.stringify` throws, is a number.

A NaN is written with its bits, as lib0 writes a NaN it read: Go's
`math.NaN()` has other bits (`7ff8000000000001`) than JavaScript's NaN
(`7ff8000000000000`), so pass `math.Float64frombits(0x7ff8000000000000)`
where the bytes should be those of a JavaScript writer.

### Objects and key order

V1 embeds and format values are written as `JSON.stringify` writes them.
An object read from a peer keeps its key order: when ygo writes the
document again (the state a late joiner gets, a compaction, a V1/V2
conversion, a merge, a restored format value, undo), its keys go out in
the order JavaScript holds them, array-index keys first. A Go map has no
order, so an object built in Go, or read and set again (`Get` then
`Set`, `ToDelta` into `ApplyDelta`), goes out with its array-index keys
first, ascending, and the others sorted. A `__proto__` key read from a
lib0 Any object stays a key, where yjs reading the same bytes sets the
object's prototype instead (and keeps a second `__proto__` as a key once
the first set the prototype to null). Updates holding arrays and objects
nested deeper than 10000 levels are refused (`ygo.ErrNestedTooDeep`); yjs
cannot read them either.

### Where the bytes differ from yjs

A whole-number `float64` set from Go as a Map or Array value is written
as a float64, where lib0 writes the same number as a varint. That is on
purpose: a Go peer reads a varint back as an `int64`, so `float64(3)`
would come back as `int64(3)`, while JavaScript peers read the number 3
either way. Embeds and format values follow lib0, and a Go peer still
reads their numbers as `float64`.

```go
package main

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

func main() {
	src := ygo.NewDoc()
	m := ygo.NewMap(src, "m")
	txn := src.WriteTxn()
	m.Set(txn, "i", int64(3))
	m.Set(txn, "f", float64(3))
	m.Set(txn, "b", []byte{1, 2})
	txn.Commit()

	dst := ygo.NewDoc()
	if err := ygo.ApplyUpdate(dst, ygo.EncodeStateAsUpdate(src)); err != nil {
		panic(err)
	}
	dm := ygo.NewMap(dst, "m")
	fmt.Printf("%T %T %T\n", dm.Get("i"), dm.Get("f"), dm.Get("b"))
}
```

```text
Output:
int64 float64 []uint8
```

A lone surrogate escaped in the JSON of a V1 embed or format value
(`"\ud800"`) reads as U+FFFD and is written back as that, where yjs keeps
the escape; two keys that differ only in such a surrogate become one.
Every known difference from yjs is listed in
[Compatibility](compatibility.md#known-differences).
