package attribution

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/attribution/delta"
	"github.com/Deln0r/ygo/internal/anyval"
	"github.com/Deln0r/ygo/internal/block"
	"github.com/Deln0r/ygo/internal/doc"
	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/store"
	"github.com/Deln0r/ygo/internal/utf16"
)

func init() {
	delta.SetUndefined(func(v any) bool { _, ok := v.(block.Undefined); return ok })
}

// piece is a read-only part of an item's content, yjs's AbstractContent as
// the renderers split it (copy and splice), without touching the item.
type piece struct {
	kind   block.ContentKind
	str    string // KindString, UTF-8
	anys   []any  // KindAny, KindEmbed (one), KindFormat (the value)
	bytes  []byte
	branch *block.Branch
	n      uint64 // KindDeleted
	key    string // KindFormat
	guid   string // KindDoc
	// owner is the document a KindDoc piece's GUID is registered with:
	// nil for the rendered document, prev for content StaticDiff read
	// back from it.
	owner *ygo.Doc
	// sub is a KindDoc piece's own handle: references with one GUID each
	// have theirs, as in yjs.
	sub *ygo.Doc
}

func pieceOf(c block.Content) piece {
	sub, _ := c.DocHandle.(*ygo.Doc)
	return piece{kind: c.Kind, str: c.Str, anys: c.Anys, bytes: c.Bytes, branch: c.Branch, n: c.DeletedLen, key: c.FormatKey, guid: c.DocGuid, sub: sub}
}

// length is the content's getLength: UTF-16 units of a string, values of
// an Any list, the length of a deletion, one for anything else.
func (p piece) length() uint64 {
	switch p.kind {
	case block.KindString:
		return utf16.Length(p.str)
	case block.KindAny:
		return uint64(len(p.anys))
	case block.KindDeleted:
		return p.n
	}
	return 1
}

// splice is the content's splice(offset): p keeps the first offset
// units and the rest is returned; a string cut inside a surrogate pair
// gets U+FFFD on both sides, as yjs's ContentString.splice.
func (p piece) splice(offset uint64) (left, right piece) {
	left, right = p, p
	switch p.kind {
	case block.KindString:
		left.str, right.str = utf16.SplitAt(p.str, offset)
	case block.KindAny:
		left.anys, right.anys = p.anys[:offset:offset], p.anys[offset:]
	case block.KindDeleted:
		left.n, right.n = offset, p.n-offset
	}
	return left, right
}

// renderer renders one call's types: the document whose lock is held
// and the manager for this call.
type renderer struct {
	doc *ygo.Doc
	am  Manager
	// docs are the subdocuments met, read once the document's lock is
	// released (fillDocs): holding a parent's lock while taking a child's
	// can deadlock against a child transaction that updates the parent.
	docs []*docCell
}

// docCell is a subdocument's JSON, filled after the render.
type docCell struct {
	owner *ygo.Doc
	guid  string
	sub   *ygo.Doc
	json  any
}

func (c *docCell) ToJSON() any { return c.json }

// fillDocs reads each subdocument met, under its own lock and no other,
// and the subdocuments those hold in turn.
func (r *renderer) fillDocs() {
	seen := map[*ygo.Doc]bool{r.doc: true}
	for i := 0; i < len(r.docs); i++ {
		c := r.docs[i]
		out := map[string]any{}
		c.json = out
		sub, ok := c.sub, c.sub != nil
		if !ok {
			sub, ok = c.owner.LookupSubdoc(c.guid)
		}
		if !ok || seen[sub] {
			continue
		}
		seen[sub] = true
		txn := sub.ReadTxn()
		sr := &renderer{doc: sub, am: r.am}
		for name, b := range txn.RootBranches() {
			if v, ok := sr.rootJSON(b); ok {
				out[name] = v
			}
		}
		txn.Close()
		r.docs = append(r.docs, sr.docs...)
	}
}

// rootJSON is a subdocument root's toJSON. ygo does not record which kind
// of type an application asked a root to be (yjs renders a root nobody
// asked for as nothing), so the kind comes from the content: a text's
// string when it holds strings, a map's entries when it holds keys only,
// an array otherwise; an empty root is left out.
func (r *renderer) rootJSON(b *block.Branch) (any, bool) {
	switch b.TypeRef {
	case block.TypeRefText, block.TypeRefXmlText, block.TypeRefXmlElement, block.TypeRefXmlFragment, block.TypeRefXmlHook:
		return r.typeJSON(b), true
	}
	if b.Start == nil && len(b.MapKeys()) == 0 {
		return nil, false
	}
	if b.Start == nil {
		m := *b
		m.TypeRef = block.TypeRefMap
		return r.typeJSON(&m), true
	}
	for it := b.Start; it != nil; it = it.Right {
		if it.Content.Kind == block.KindString {
			return textString(b), true
		}
	}
	return r.typeJSON(b), true
}

// values is the content's getContent. A shared type or a subdocument is
// given with its JSON computed now, while the document is locked.
func (r *renderer) values(p piece) []any {
	switch p.kind {
	case block.KindAny:
		return p.anys
	case block.KindEmbed:
		if len(p.anys) == 0 {
			return []any{nil}
		}
		return []any{p.anys[0]}
	case block.KindBinary:
		return []any{p.bytes}
	case block.KindType:
		if p.branch == nil {
			return []any{nil}
		}
		return []any{typeValue{p.branch, r.typeJSON(p.branch)}}
	case block.KindDoc:
		owner := p.owner
		if owner == nil {
			owner = r.doc
		}
		c := &docCell{owner: owner, guid: p.guid, sub: p.sub}
		r.docs = append(r.docs, c)
		return []any{typeValue{nil, c}}
	case block.KindString:
		// yjs splits by UTF-16 units; a Go string cannot hold half of a
		// surrogate pair, so a character outside the BMP stays whole
		// (docs/tech-debt.md).
		out := make([]any, 0, len(p.str))
		for _, c := range p.str {
			out = append(out, string(c))
		}
		return out
	}
	return nil
}

// last is array.last(content.getContent()), false where that is
// undefined (no content).
func (r *renderer) last(p piece) (any, bool) {
	vs := r.values(p)
	if len(vs) == 0 {
		return nil, false
	}
	return vs[len(vs)-1], true
}

// typeValue is a shared type (or a subdocument) given by value: its JSON
// is the type's toJSON, computed when it was read; b is kept for deep
// rendering.
type typeValue struct {
	b    *block.Branch
	json any
}

func (t typeValue) ToJSON() any { return t.json }

// typeJSON is yjs 14's toJSON of a shared type, read without changing
// anything: a text's string, an array of its values, a map's (or an XML
// hook's) live entries, an XML node's string.
func (r *renderer) typeJSON(b *block.Branch) any {
	switch b.TypeRef {
	case block.TypeRefText, block.TypeRefXmlText:
		return textString(b)
	case block.TypeRefXmlElement, block.TypeRefXmlFragment:
		return r.xmlString(b)
	case block.TypeRefMap, block.TypeRefXmlHook:
		out := map[string]any{}
		for _, k := range b.MapKeys() {
			it := b.Map[k]
			if it == nil || it.IsDeleted() {
				continue
			}
			if v, ok := r.last(pieceOf(it.Content)); ok {
				out[k] = jsonOf(v)
			}
		}
		return out
	}
	out := []any{}
	for it := b.Start; it != nil; it = it.Right {
		if it.IsDeleted() || !it.Content.IsCountable() {
			continue
		}
		for _, v := range r.values(pieceOf(it.Content)) {
			out = append(out, jsonOf(v))
		}
	}
	return out
}

// textString is yjs 14's YText.toString (an XmlText's too): the strings,
// formatting left out.
func textString(b *block.Branch) string {
	var sb strings.Builder
	for it := b.Start; it != nil; it = it.Right {
		if !it.IsDeleted() && it.Content.IsCountable() && it.Content.Kind == block.KindString {
			sb.WriteString(it.Content.Str)
		}
	}
	return sb.String()
}

// xmlString is yjs 14's toString of an XML element (its node name in
// lower case, every attribute by sorted name as JavaScript turns its value
// into a string, its children) or fragment (its children).
func (r *renderer) xmlString(b *block.Branch) string {
	var sb strings.Builder
	children := func() {
		for it := b.Start; it != nil; it = it.Right {
			if it.IsDeleted() || !it.Content.IsCountable() {
				continue
			}
			for _, v := range r.values(pieceOf(it.Content)) {
				sb.WriteString(valueString(v))
			}
		}
	}
	if b.TypeRef != block.TypeRefXmlElement {
		children()
		return sb.String()
	}
	name := strings.ToLower(b.Name)
	sb.WriteString("<" + name)
	keys := []string{}
	for _, k := range b.MapKeys() {
		if it := b.Map[k]; it != nil && !it.IsDeleted() {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		v, _ := r.last(pieceOf(b.Map[k].Content))
		sb.WriteString(" " + k + `="` + valueString(v) + `"`)
	}
	sb.WriteString(">")
	children()
	sb.WriteString("</" + name + ">")
	return sb.String()
}

// valueString is a template literal's String(v) of a value read from a
// document: a text or an XML node by its toString (computed already, as
// its JSON), any other shared type or subdocument "[object Object]" (yjs
// gives them no toString), a plain value by jsString.
func valueString(v any) string {
	if tv, ok := v.(typeValue); ok {
		if tv.b != nil {
			switch tv.b.TypeRef {
			case block.TypeRefText, block.TypeRefXmlText, block.TypeRefXmlElement, block.TypeRefXmlFragment:
				if str, ok := tv.json.(string); ok {
					return str
				}
			}
		}
		return "[object Object]"
	}
	return jsString(v)
}

// jsString is String(v) in JavaScript for a plain value.
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case block.Undefined:
		return "undefined"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case block.BigInt:
		return strconv.FormatInt(int64(x), 10)
	case []byte:
		parts := make([]string, len(x))
		for i, c := range x {
			parts[i] = strconv.Itoa(int(c))
		}
		return strings.Join(parts, ",")
	case []any:
		parts := make([]string, len(x))
		for i, el := range x {
			if !isNullish(el) {
				parts[i] = jsString(el)
			}
		}
		return strings.Join(parts, ",")
	case map[string]any:
		return "[object Object]"
	}
	if f, ok := number(v); ok {
		switch {
		case math.IsNaN(f):
			return "NaN"
		case math.IsInf(f, 1):
			return "Infinity"
		case math.IsInf(f, -1):
			return "-Infinity"
		}
		return string(anyval.AppendStringify(nil, f))
	}
	return fmt.Sprint(v)
}

func jsonOf(v any) any {
	if t, ok := v.(typeValue); ok {
		return t.json
	}
	return v
}

// attributed is yjs 14's AttributedContent.
type attributed struct {
	content piece
	clock   uint64
	deleted bool
	attrs   []*Attribute // nil: no attribution
	render  bool
}

func newAttributed(c piece, clock uint64, deleted bool, attrs []*Attribute, mode int) attributed {
	render := false
	switch mode {
	case 1:
		render = !deleted || attrs != nil
	case 2:
		render = true
	}
	return attributed{c, clock, deleted, attrs, render}
}

// Manager is an attribution manager (yjs 14's AbstractAttributionManager):
// it splits an item's content into attributed pieces for the renderer.
//
// Experimental: follows yjs 14.0.0-16.
type Manager interface {
	// readContent is yjs's readContent; mode is shouldRender: 0 render
	// as a retain if undeleted or attributed, 1 render only if undeleted
	// or attributed, 2 render as an insert (or as a delete if
	// unattributed and deleted).
	readContent(out []attributed, client, clock uint64, deleted bool, c piece, mode int) ([]attributed, error)
}

type noAttributions struct{}

// NoAttributions is yjs's noAttributionsManager: content as it is.
func NoAttributions() Manager { return noAttributions{} }

func (noAttributions) readContent(out []attributed, _ uint64, clock uint64, deleted bool, c piece, mode int) ([]attributed, error) {
	if !deleted || mode != 0 {
		out = append(out, newAttributed(c, clock, deleted, nil, mode))
	}
	return out, nil
}

type twoset struct{ inserts, deletes *IdMap }

// Twoset is yjs's TwosetAttributionManager: inserted content attributed
// by inserts, deleted content by deletes.
//
// It sorts the maps' ranges now (a read sorts them lazily), so that it
// can then render from several goroutines at once; do not change the
// maps while it is in use.
func Twoset(inserts, deletes *IdMap) Manager {
	m := twoset{orEmptyMap(inserts), orEmptyMap(deletes)}
	m.inserts.freeze()
	m.deletes.freeze()
	return m
}

func (m twoset) readContent(out []attributed, client, clock uint64, deleted bool, c piece, mode int) ([]attributed, error) {
	src := m.inserts
	if deleted {
		src = m.deletes
	}
	for _, s := range src.Slice(client, clock, c.length()) {
		cur := c
		if s.Len < cur.length() {
			cur, c = cur.splice(s.Len)
		}
		if !deleted || s.Attrs != nil || mode != 0 {
			out = append(out, newAttributed(cur, s.Clock, deleted, s.Attrs, mode))
		}
	}
	return out, nil
}

// staticDiff is yjs's DiffAttributionManager without its observers: the
// inserts and deletes of next that prev does not have, computed once,
// deleted content read back from prev.
type staticDiff struct {
	inserts, deletes *IdMap
	prev             *ygo.Doc
	prevStore        *store.BlockStore // set on a render's own copy, under prev's read lock
}

// StaticDiff attributes what next has and prev does not: the IDs next
// inserted and deleted since prev, each with an empty attribute list, as
// yjs's DiffAttributionManager computes them. It is computed once: both
// documents must not change while it is used (yjs's manager follows
// them through observers, and adds suggestion support, which this does
// not). Deleted content is read back from prev, so prev must still hold
// it (garbage collection off, or not yet collected); rendering returns an
// error for a deleted range prev cannot give back.
func StaticDiff(prev, next *ygo.Doc) Manager {
	ins := DiffIdSet(InsertSet(next, false), InsertSet(prev, false))
	del := DiffIdSet(DeleteSet(next), DeleteSet(prev))
	m := &staticDiff{inserts: IdMapFromIdSet(ins, nil), deletes: IdMapFromIdSet(del, nil), prev: prev}
	m.inserts.freeze()
	m.deletes.freeze()
	return m
}

func (m *staticDiff) readContent(out []attributed, client, clock uint64, deleted bool, c piece, mode int) ([]attributed, error) {
	src := m.inserts
	if deleted {
		src = m.deletes
	}
	slice := src.Slice(client, clock, c.length())
	content, have := c, true
	for i := 0; i < len(slice); i++ {
		s := slice[i]
		if !have || content.kind == block.KindDeleted {
			if (mode == 0 && s.Attrs == nil) || m.inserts.Has(client, s.Clock) {
				continue
			}
			got, err := m.prevContent(client, s.Clock)
			if err != nil {
				return out, err
			}
			content, have = got, true
		}
		clen := content.length()
		if clen < s.Len {
			slice = slices.Insert(slice, i+1, AttrRange{s.Clock + clen, s.Len - clen, s.Attrs})
			s.Len = clen
		}
		cur := content
		if s.Len < clen {
			cur, content = cur.splice(s.Len)
		} else {
			have = false
		}
		if mode != 0 || !deleted || s.Attrs != nil {
			out = append(out, newAttributed(cur, s.Clock, deleted, s.Attrs, mode))
		}
	}
	return out, nil
}

// prevContent is the content prev holds from (client, clock) to the end
// of its item (yjs's getItem on the previous store, trimmed).
func (m *staticDiff) prevContent(client, clock uint64) (piece, error) {
	l := m.prevStore.GetClient(client)
	if l == nil {
		return piece{}, fmt.Errorf("attribution: the previous document has no content for (%d, %d)", client, clock)
	}
	i, ok := l.FindPivot(clock)
	if !ok {
		return piece{}, fmt.Errorf("attribution: the previous document has no content for (%d, %d)", client, clock)
	}
	cell, _ := l.Get(i)
	if cell.Kind != store.CellKindItem || cell.Item.Content.Kind == block.KindDeleted {
		return piece{}, fmt.Errorf("attribution: the previous document no longer holds the deleted content at (%d, %d) (garbage collected)", client, clock)
	}
	p := pieceOf(cell.Item.Content)
	p.owner = m.prev
	if d := clock - cell.Item.ID.Clock; d > 0 {
		_, p = p.splice(d)
	}
	return p, nil
}

// Options are yjs's getContent options.
type Options struct {
	// ItemsToRender, when set, renders only these IDs as changes; the
	// rest is retained.
	ItemsToRender *IdSet
	// RetainInserts and RetainDeletes render attributed inserts and
	// deletes as retains carrying their attribution.
	RetainInserts, RetainDeletes bool
	// DeletedItems is used to find a map entry's previous value.
	DeletedItems *IdSet
	// Deep renders nested types as deltas instead of their JSON.
	Deep bool

	modified map[*block.Branch]*keySet
}

// keySet is a Set<string|null> in insertion order (nil for the list).
type keySet struct {
	keys []*string
}

func (s *keySet) has(k *string) bool {
	for _, x := range s.keys {
		if (x == nil) == (k == nil) && (x == nil || *x == *k) {
			return true
		}
	}
	return false
}

func (s *keySet) add(k *string) { s.keys = append(s.keys, k) }

// Shared is a shared type of package ygo (Text, Array, Map, the XML types).
type Shared interface{ Branch() *block.Branch }

// Render is yjs 14's getContent(am, opts) of a shared type of d: its
// content as a delta, with each insert and delete marked by its
// attribution.
//
// Its ItemsToRender and DeletedItems are sorted first (a read of a set
// sorts it lazily): a set must not be used by another goroutine meanwhile.
// The delta holds values, not references into the document.
func Render(d *ygo.Doc, t Shared, am Manager, opts Options) (*delta.Delta, error) {
	opts.ItemsToRender.freeze()
	opts.DeletedItems.freeze()
	var r *renderer
	out, err := func() (*delta.Delta, error) {
		txn := d.ReadTxn()
		defer txn.Close()
		m, release := forRender(am, d, txn)
		defer release()
		r = &renderer{doc: d, am: m}
		return r.renderBranch(t.Branch(), opts)
	}()
	if err != nil {
		return nil, err
	}
	r.fillDocs()
	return out, nil
}

// forRender gives a StaticDiff a copy of its own for this call, holding
// the previous document's store under its read lock (or next's, already
// held, when they are one document).
func forRender(am Manager, next *ygo.Doc, nextTxn *doc.Transaction) (Manager, func()) {
	m, ok := am.(*staticDiff)
	if !ok {
		return am, func() {}
	}
	c := *m
	if m.prev == next {
		c.prevStore = nextTxn.Store()
		return &c, func() {}
	}
	txn := m.prev.ReadTxn()
	c.prevStore = txn.Store()
	return &c, txn.Close
}

func (r *renderer) renderBranch(b *block.Branch, opts Options) (*delta.Delta, error) {
	var name *string
	if b.TypeRef == block.TypeRefXmlElement && b.Name != "" {
		n := b.Name
		name = &n
	}
	d := delta.New(name)
	var renderAttrs *keySet
	renderChildren := opts.modified == nil
	if opts.modified != nil {
		if ks := opts.modified[b]; ks != nil {
			renderAttrs = ks
			renderChildren = ks.has(nil)
		}
	}
	optsAll := opts
	if opts.modified != nil {
		optsAll.modified = nil
	}
	if err := r.renderMap(d, b, renderAttrs, opts, optsAll); err != nil {
		return nil, err
	}
	if renderChildren {
		if err := r.renderList(d, b, opts, optsAll); err != nil {
			return nil, err
		}
	}
	return d.Done(), nil
}

// renderMap is yjs 14's typeMapGetDelta.
func (r *renderer) renderMap(d *delta.Delta, b *block.Branch, keys *keySet, opts, optsAll Options) error {
	one := func(it *block.Item, key string) error {
		cs, err := r.am.readContent(nil, it.ID.Client, it.ID.Clock, it.IsDeleted(), pieceOf(it.Content), 1)
		if err != nil {
			return err
		}
		if len(cs) == 0 {
			return nil
		}
		last := cs[len(cs)-1]
		attribution := Attribution(last.attrs, last.deleted)
		c, hasC := r.last(last.content)
		if last.deleted {
			if opts.ItemsToRender == nil || opts.ItemsToRender.Has(it.LastID().Client, it.LastID().Clock) {
				d.UnsetAttr(key, attribution, c, hasC)
			}
			return nil
		}
		if tv, ok := c.(typeValue); ok && tv.b != nil && opts.Deep && opts.modified != nil && opts.modified[tv.b] != nil {
			sub, err := r.renderBranch(tv.b, opts)
			if err != nil {
				return err
			}
			d.UpdateAttr(key, sub)
			return nil
		}
		prevItem := it
		for prevItem.Left != nil && opts.DeletedItems != nil && opts.DeletedItems.Has(prevItem.Left.LastID().Client, prevItem.Left.LastID().Clock) {
			prevItem = prevItem.Left
		}
		var prev any
		hasPrev := false
		if prevItem != it && opts.ItemsToRender != nil && opts.ItemsToRender.Has(prevItem.LastID().Client, prevItem.LastID().Clock) {
			prev, hasPrev = r.last(pieceOf(prevItem.Content))
		}
		if tv, ok := c.(typeValue); ok && tv.b != nil && opts.Deep {
			sub, err := r.renderBranch(tv.b, optsAll)
			if err != nil {
				return err
			}
			c = sub
		}
		d.SetAttr(key, c, attribution, prev, hasPrev)
		return nil
	}
	if keys == nil {
		for _, k := range b.MapKeys() {
			if it := b.Map[k]; it != nil {
				if err := one(it, k); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, k := range keys.keys {
		if k == nil {
			continue
		}
		if it := b.Map[*k]; it != nil {
			if err := one(it, *k); err != nil {
				return err
			}
		}
	}
	return nil
}

// renderList is the list part of yjs 14's getContent.
func (r *renderer) renderList(d *delta.Delta, b *block.Branch, opts, optsAll Options) error {
	currentAttributes := map[string]any{}
	usingCurrent := false
	changedAttributes := map[string]any{}
	usingChanged := false
	previousUnattributed := map[string]any{}
	previousAttributes := map[string]any{}
	var cs []attributed
	for it := b.Start; it != nil; it = it.Right {
		cs = cs[:0]
		var err error
		if opts.ItemsToRender != nil {
			rslice := opts.ItemsToRender.Slice(it.ID.Client, it.ID.Clock, it.Len)
			content := pieceOf(it.Content)
			for ir, rg := range rslice {
				cur := content
				if ir != len(rslice)-1 {
					cur, content = cur.splice(rg.Len)
				}
				mode := 0
				if rg.Exists {
					mode = 2
				}
				if cs, err = r.am.readContent(cs, it.ID.Client, rg.Clock, it.IsDeleted(), cur, mode); err != nil {
					return err
				}
			}
		} else if cs, err = r.am.readContent(cs, it.ID.Client, it.ID.Clock, it.IsDeleted(), pieceOf(it.Content), 1); err != nil {
			return err
		}
		for _, c := range cs {
			renderContent := c.render && (!c.deleted || c.attrs != nil)
			renderDelete := c.render && c.deleted
			retainContent := !c.render && (!c.deleted || c.attrs != nil)
			var attribution map[string]any
			if renderContent || c.content.kind == block.KindFormat {
				attribution = Attribution(c.attrs, c.deleted)
			}
			switch c.content.kind {
			case block.KindDeleted:
				if renderDelete {
					d.DeleteChildren(c.content.length())
				}
			case block.KindString:
				switch {
				case renderContent:
					d.UsedAttributes = currentAttributes
					usingCurrent = true
					if (c.deleted && opts.RetainDeletes) || (!c.deleted && opts.RetainInserts) {
						d.RetainChildren(c.content.length(), nil, orEmpty(attribution))
					} else {
						d.InsertText(c.content.str, nil, attribution)
					}
				case renderDelete:
					d.DeleteChildren(c.content.length())
				case retainContent:
					d.UsedAttributes = changedAttributes
					usingChanged = true
					d.RetainChildren(c.content.length(), nil, nil)
				}
			case block.KindEmbed, block.KindAny, block.KindJSON, block.KindType, block.KindBinary:
				switch {
				case renderContent:
					d.UsedAttributes = currentAttributes
					usingCurrent = true
					if (c.deleted && opts.RetainDeletes) || (!c.deleted && opts.RetainInserts) {
						d.RetainChildren(c.content.length(), nil, orEmpty(attribution))
					} else if opts.Deep && c.content.kind == block.KindType {
						sub, err := r.renderBranch(c.content.branch, optsAll)
						if err != nil {
							return err
						}
						d.InsertValues([]any{sub}, nil, attribution)
					} else {
						d.InsertValues(r.values(c.content), nil, attribution)
					}
				case renderDelete:
					d.DeleteChildren(1)
				case retainContent:
					if c.content.kind == block.KindType && opts.modified != nil && opts.modified[c.content.branch] != nil {
						sub, err := r.renderBranch(c.content.branch, opts)
						if err != nil {
							return err
						}
						d.ModifyChild(sub, nil, nil)
					} else {
						d.UsedAttributes = changedAttributes
						usingChanged = true
						d.RetainChildren(1, nil, nil)
					}
				}
			case block.KindFormat:
				key := c.content.key
				var value any
				if len(c.content.anys) > 0 {
					value = c.content.anys[0]
				}
				currAttrVal := currentAttributes[key] // nil when absent (?? null)
				if attribution != nil {
					if _, has := previousUnattributed[key]; c.deleted || !has {
						if c.deleted {
							previousUnattributed[key] = value
						} else {
							previousUnattributed[key] = currAttrVal
						}
					}
				}
				if renderContent || renderDelete {
					if usingCurrent {
						currentAttributes = cloneAttrs(currentAttributes)
						usingCurrent = false
					}
					if usingChanged {
						usingChanged = false
						changedAttributes = cloneAttrs(changedAttributes)
					}
				}
				if renderContent || renderDelete {
					if c.deleted {
						if !equalAttrs(value, currAttrVal) {
							if prevVal, ok := previousAttributes[key]; equalAttrs(currAttrVal, nullIfMissing(prevVal, ok)) && hasDefined(changedAttributes, key) {
								delete(changedAttributes, key)
							} else {
								changedAttributes[key] = currAttrVal
							}
							previousAttributes[key] = value
						}
					} else {
						prevVal, ok := previousAttributes[key]
						switch {
						case equalAttrs(value, currAttrVal):
						case equalAttrs(value, nullIfMissing(prevVal, ok)):
							delete(changedAttributes, key)
						default:
							changedAttributes[key] = value
						}
						if isNullish(value) {
							delete(currentAttributes, key)
						} else {
							currentAttributes[key] = value
						}
					}
				} else if retainContent && !c.deleted {
					if usingCurrent {
						currentAttributes = cloneAttrs(currentAttributes)
						usingCurrent = false
					}
					if usingChanged && hasDefined(changedAttributes, key) {
						usingChanged = false
						changedAttributes = cloneAttrs(changedAttributes)
					}
					if isNullish(value) {
						delete(currentAttributes, key)
					} else {
						currentAttributes[key] = value
					}
					delete(changedAttributes, key)
					previousAttributes[key] = value
				}
				// Update attributions.
				if _, has := previousUnattributed[key]; attribution != nil || has {
					formatting := cloneAttrs(d.UsedAttribution)
					var changedAttributed map[string]any
					if f, ok := formatting["format"].(map[string]any); ok {
						changedAttributed = cloneAttrs(f)
					} else {
						changedAttributed = map[string]any{}
					}
					formatting["format"] = changedAttributed
					prevUnattr, hasPrevUnattr := previousUnattributed[key]
					if attribution == nil || equalAttrs(undefinedIfMissing(prevUnattr, hasPrevUnattr), currentAttributes[key]) {
						delete(changedAttributed, key)
						delete(previousUnattributed, key)
					} else {
						var by []any
						if old, ok := changedAttributed[key].([]any); ok {
							by = slices.Clone(old)
						} else {
							by = []any{}
						}
						who, at := "insert", "insertedAt"
						if c.deleted {
							who, at = "delete", "deletedAt"
						}
						if list, ok := attribution[who].([]any); ok {
							by = append(by, list...)
						}
						changedAttributed[key] = by
						if v, ok := attribution[at]; ok && jsTruthy(v) {
							formatting["formatAt"] = v
						}
					}
					if len(changedAttributed) == 0 {
						d.UsedAttribution = nil
					} else if attribution != nil {
						at := "insertedAt"
						if c.deleted {
							at = "deletedAt"
						}
						if v, ok := attribution[at]; ok && !isNullish(v) {
							formatting["formatAt"] = v
						}
						d.UsedAttribution = formatting
					}
				}
			}
		}
	}
	return nil
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func cloneAttrs(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// undefinedValue stands for JavaScript's undefined where a missing key
// and a null value must differ (equalAttrs(undefined, null) is false).
type undefinedValue struct{}

func undefinedIfMissing(v any, ok bool) any {
	if !ok {
		return undefinedValue{}
	}
	return v
}

// nullIfMissing is `x ?? null`.
func nullIfMissing(v any, ok bool) any {
	if !ok || isNullish(v) {
		return nil
	}
	return v
}

// hasDefined is `m[key] !== undefined`.
func hasDefined(m map[string]any, key string) bool {
	v, ok := m[key]
	if !ok {
		return false
	}
	_, undef := v.(block.Undefined)
	return !undef
}

func isNullish(v any) bool {
	switch v.(type) {
	case nil, block.Undefined, undefinedValue:
		return true
	}
	return false
}

// equalAttrs is yjs 14's equalAttrs: a === b, or both non-null objects
// with the same keys holding === values (lib0's equalFlat).
func equalAttrs(a, b any) bool {
	if strictEqual(a, b) {
		return true
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok && am != nil && bm != nil {
		if len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			w, ok := bm[k]
			if !ok || !strictEqual(v, w) {
				return false
			}
		}
		return true
	}
	as, aok := a.([]any)
	bs, bok := b.([]any)
	if aok && bok && as != nil && bs != nil {
		if len(as) != len(bs) {
			return false
		}
		for i := range as {
			if !strictEqual(as[i], bs[i]) {
				return false
			}
		}
		return true
	}
	return false
}

// strictEqual is JavaScript's ===: numbers by value (NaN unequal),
// objects and arrays by identity.
func strictEqual(a, b any) bool {
	if fa, ok := number(a); ok {
		fb, ok := number(b)
		return ok && fa == fb
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case undefinedValue:
		_, ok := b.(undefinedValue)
		return ok
	case block.Undefined:
		_, ok := b.(block.Undefined)
		return ok
	case string, bool, block.BigInt:
		return a == b
	case map[string]any, []any, []byte:
		if reflect.TypeOf(a) != reflect.TypeOf(b) {
			return false
		}
		va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
		return va.Pointer() == vb.Pointer() && va.Len() == vb.Len()
	default:
		_ = x
		return a == b
	}
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// jsTruthy is JavaScript's truthiness.
func jsTruthy(v any) bool {
	if f, ok := number(v); ok {
		return f != 0 && !math.IsNaN(f)
	}
	switch x := v.(type) {
	case nil, block.Undefined, undefinedValue:
		return false
	case bool:
		return x
	case string:
		return x != ""
	}
	return true
}

// DiffDocsToDelta is yjs 14's diffDocsToDelta: what changed from prev to
// next, rendered with attributions. For each root type of next that holds
// a change, a deep delta of the changed types, retained deletes included,
// keyed by the root's name. A nil am renders with StaticDiff(prev, next).
func DiffDocsToDelta(prev, next *ygo.Doc, am Manager) (*delta.Delta, error) {
	if am == nil {
		am = StaticDiff(prev, next)
	}
	insertDiff := DiffIdSet(InsertSet(next, false), InsertSet(prev, false))
	deleteDiff := DiffIdSet(DeleteSet(next), DeleteSet(prev))
	insertsOnly := DiffIdSet(insertDiff, deleteDiff)
	deletesOnly := DiffIdSet(deleteDiff, insertDiff)
	itemsToRender := MergeIdSets(insertsOnly, deleteDiff)

	itemsToRender.freeze()
	deletesOnly.freeze()
	var r *renderer
	out, err := func() (*delta.Delta, error) {
		txn := next.ReadTxn()
		defer txn.Close()
		m, release := forRender(am, next, txn)
		defer release()
		r = &renderer{doc: next, am: m}
		return r.diff(txn, itemsToRender, deletesOnly)
	}()
	if err != nil {
		return nil, err
	}
	r.fillDocs()
	return out, nil
}

// diff is DiffDocsToDelta's work under next's read lock.
func (r *renderer) diff(txn *doc.Transaction, itemsToRender, deletesOnly *IdSet) (*delta.Delta, error) {

	changed := map[*block.Branch]*keySet{}
	forEachItem(txn, itemsToRender, func(it *block.Item) {
		for it != nil {
			if !it.Parent.IsResolved() {
				return
			}
			parent := it.Parent.Branch
			ks := changed[parent]
			if ks == nil {
				ks = &keySet{}
				changed[parent] = ks
			}
			if ks.has(it.ParentSub) {
				return
			}
			ks.add(it.ParentSub)
			it = parent.Item
		}
	})
	d := delta.New(nil)
	roots := txn.RootBranches()
	names := make([]string, 0, len(roots))
	for n := range roots {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		b := roots[n]
		if changed[b] == nil {
			continue
		}
		sub, err := r.renderBranch(b, Options{ItemsToRender: itemsToRender, RetainDeletes: true, DeletedItems: deletesOnly, Deep: true, modified: changed})
		if err != nil {
			return nil, err
		}
		d.UpdateAttr(n, sub)
	}
	return d.Done(), nil
}

// forEachItem is yjs's iterateStructsByIdSet over items (GC structs are
// not items and are skipped).
func forEachItem(txn *doc.Transaction, s *IdSet, fn func(*block.Item)) {
	bs := txn.Store()
	s.ForEach(func(client uint64, r Range) {
		l := bs.GetClient(client)
		if l == nil {
			return
		}
		i, ok := l.FindPivot(r.Clock)
		if !ok {
			return
		}
		for ; i < l.Len(); i++ {
			cell, _ := l.Get(i)
			if cell.ClockStart() >= r.Clock+r.Len {
				break
			}
			if cell.Kind == store.CellKindItem {
				fn(cell.Item)
			}
		}
	})
}

// snapshotManager is yjs 14's SnapshotAttributionManager.
type snapshotManager struct {
	nextSV map[uint64]uint64
	nextDS *IdSet
	attrs  *IdMap
}

// SnapshotDiff is yjs's createAttributionManagerFromSnapshots(prev, next):
// content in next and not in prev is rendered as inserted, content
// deleted between them as deleted (with an empty attribution), content
// past next not at all. The document rendered must keep deleted content
// (garbage collection off), as snapshots require. Whether an item is
// deleted comes from next's delete set, not from the item.
func SnapshotDiff(prev, next ygo.Snapshot) Manager {
	prevDS, nextDS := snapshotSet(prev), snapshotSet(next)
	change := func() []*Attribute { return []*Attribute{{Name: "change", Value: ""}} }
	inserts := NewIdMap()
	deletes := IdMapFromIdSet(DiffIdSet(nextDS, prevDS), change())
	clients := make([]uint64, 0, len(next.SV))
	for c := range next.SV {
		clients = append(clients, c)
	}
	slices.Sort(clients)
	for _, c := range clients {
		clock, prevClock := next.SV[c], prev.SV[c]
		inserts.Add(c, 0, prevClock, []*Attribute{})
		if clock > prevClock {
			inserts.Add(c, prevClock, clock-prevClock, change())
		}
	}
	sv := map[uint64]uint64{}
	for c, k := range next.SV {
		sv[c] = k
	}
	m := &snapshotManager{nextSV: sv, nextDS: nextDS, attrs: MergeIdMaps(DiffIdMap(inserts, prevDS), deletes)}
	m.nextDS.freeze()
	m.attrs.freeze()
	return m
}

// snapshotSet is a snapshot's delete set as an IdSet.
func snapshotSet(s ygo.Snapshot) *IdSet {
	out := NewIdSet()
	if s.DS != nil {
		s.DS.Iterate(func(client uint64, ranges []encoding.Range) {
			for _, r := range ranges {
				out.Add(client, r.Start, r.Length)
			}
		})
	}
	return out
}

func (m *snapshotManager) readContent(out []attributed, client, clock uint64, _ bool, c piece, mode int) ([]attributed, error) {
	if m.nextSV[client] <= clock {
		return out, nil
	}
	for _, s := range m.attrs.Slice(client, clock, c.length()) {
		deleted := m.nextDS.Has(client, s.Clock)
		future := m.nextSV[client] <= s.Clock
		cur := c
		if s.Len < cur.length() {
			cur, c = cur.splice(s.Len)
		}
		if future {
			continue
		}
		if mode != 0 || !deleted || len(s.Attrs) > 0 {
			var kept []*Attribute
			if s.Attrs != nil {
				kept = []*Attribute{}
				for _, a := range s.Attrs {
					if a.Name != "change" {
						kept = append(kept, a)
					}
				}
				if len(s.Attrs) == 0 {
					kept = nil
				}
			}
			out = append(out, newAttributed(cur, s.Clock, deleted, kept, mode))
		}
	}
	return out, nil
}
