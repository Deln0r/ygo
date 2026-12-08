package webhook

import (
	"encoding/json"
	"fmt"
	"sort"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/jsview"
)

// ProseMirrorJSON is the document Hocuspocus's webhook sends by default
// (TiptapTransformer.fromYdoc): an object with, for each root of d,
// y-prosemirror's yDocToProsemirrorJSON of that root, as JSON.stringify
// writes it. Each root is read as an XmlFragment, as getXmlFragment
// reads a root no one typed: elements become {type, attrs, content},
// texts become text nodes with marks. Where y-prosemirror throws, it
// returns an error: a root that holds anything but XML elements and
// texts (Text or Array content), an XmlHook, a value JSON.stringify
// refuses (a BigInt), or a root typed as Text or XmlText by server code
// (getXmlFragment throws on a root of another type; a root typed as Map
// or Array is not told from one no one typed, and reads as a fragment).
//
// The roots are written in name order (Hocuspocus: the order the
// document first saw them), array-index names first as JavaScript does.
func ProseMirrorJSON(d *ygo.Doc) (json.RawMessage, error) {
	t := d.ReadTxn()
	defer t.Close()
	return proseMirror(t)
}

// proseMirror is ProseMirrorJSON under a read transaction already open.
func proseMirror(t *doc.Transaction) (json.RawMessage, error) {
	roots := t.RootBranches()
	names := make([]string, 0, len(roots))
	for name := range roots {
		names = append(names, name)
	}
	sort.Strings(names)
	names = anyval.JSOrder(names)
	b := []byte{'{'}
	for _, name := range names {
		r := roots[name]
		switch r.TypeRef {
		case block.TypeRefMap, block.TypeRefText, block.TypeRefXmlText, block.TypeRefXmlHook, block.TypeRefXmlElement:
			return nil, fmt.Errorf(`webhook: getXmlFragment throws "Type with the name %s has already been defined with a different constructor"`, name)
		}
		if name == "__proto__" {
			// data[field] = ... sets the object's prototype: the root is
			// converted (y-prosemirror can throw) but not written, so
			// JSON.stringify never sees it.
			if _, err := fragmentValue(r); err != nil {
				return nil, fmt.Errorf("webhook: %w", err)
			}
			continue
		}
		one, err := appendFragment(nil, r)
		if err != nil {
			return nil, fmt.Errorf("webhook: %w", err)
		}
		if len(b) > 1 {
			b = append(b, ',')
		}
		b = anyval.AppendStringify(b, name)
		b = append(b, ':')
		b = append(b, one...)
	}
	return append(b, '}'), nil
}

// appendFragment writes yXmlFragmentToProsemirrorJSON of f.
func appendFragment(b []byte, f *block.Branch) ([]byte, error) {
	v, err := fragmentValue(f)
	if err != nil {
		return b, err
	}
	return jsview.AppendJSON(b, v)
}

// fragmentValue is yXmlFragmentToProsemirrorJSON of f, before
// JSON.stringify.
func fragmentValue(f *block.Branch) (jsview.Value, error) {
	children, err := jsview.ListValues(f)
	if err != nil {
		return nil, err
	}
	content := make([]jsview.Value, 0, len(children))
	for _, c := range children {
		v, err := serialize(c)
		if err != nil {
			return nil, err
		}
		content = append(content, v) // not flattened at the top
	}
	return jsview.NewObject([]string{"type", "content"}, map[string]jsview.Value{"type": "doc", "content": content}), nil
}

// serialize is y-prosemirror's serialize: an XmlText as its text nodes
// (an array), an XmlElement as a node, anything else an error.
func serialize(v jsview.Value) (jsview.Value, error) {
	br, ok := v.(*block.Branch)
	if !ok {
		return nil, jsview.ErrUnexpected
	}
	switch br.TypeRef {
	case block.TypeRefXmlText:
		ops, err := jsview.ToDelta(br)
		if err != nil {
			return nil, err
		}
		nodes := make([]jsview.Value, 0, len(ops))
		for _, op := range ops {
			keys := []string{"type", "text"}
			vals := map[string]jsview.Value{"type": "text", "text": op.Insert}
			if op.Attrs != nil {
				marks := make([]jsview.Value, 0, len(op.Attrs.Keys))
				for _, k := range op.Attrs.Keys {
					if jsview.IsUndefined(op.Attrs.Vals[k]) {
						// Object.Keys(undefined) in y-prosemirror.
						return nil, jsview.ErrNotObject
					}
					marks = append(marks, jsview.NewObject([]string{"type", "attrs"}, map[string]jsview.Value{
						"type":  markName(k),
						"attrs": op.Attrs.Vals[k],
					}))
				}
				keys = append(keys, "marks")
				vals["marks"] = marks
			}
			nodes = append(nodes, jsview.NewObject(keys, vals))
		}
		return nodes, nil
	case block.TypeRefXmlElement:
		keys := []string{"type"}
		vals := map[string]jsview.Value{"type": br.Name}
		attrs := jsview.Attributes(br)
		if len(attrs.Keys) > 0 {
			keys = append(keys, "attrs")
			vals["attrs"] = attrs
		}
		children, err := jsview.ListValues(br)
		if err != nil {
			return nil, err
		}
		if len(children) > 0 {
			content := make([]jsview.Value, 0, len(children))
			for _, c := range children {
				s, err := serialize(c)
				if err != nil {
					return nil, err
				}
				if nodes, ok := s.([]jsview.Value); ok { // .flat()
					content = append(content, nodes...)
				} else {
					content = append(content, s)
				}
			}
			keys = append(keys, "content")
			vals["content"] = content
		}
		return jsview.NewObject(keys, vals), nil
	}
	return nil, jsview.ErrUnexpected
}

// markName is y-prosemirror's yattr2markname: the name of a mark stored
// under a hashed key (name--XXXXXXXX, for marks that may overlap).
func markName(key string) string {
	const suffix = 10 // "--" and 8 characters
	if len(key) < suffix || key[len(key)-suffix:len(key)-suffix+2] != "--" {
		return key
	}
	for i := len(key) - 8; i < len(key); i++ {
		c := key[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '+' && c != '/' && c != '=' {
			return key
		}
	}
	return key[:len(key)-suffix]
}
