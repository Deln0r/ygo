package attribution

import (
	"errors"
	"fmt"
	"slices"

	"github.com/Deln0r/ygo/internal/encoding"
	"github.com/Deln0r/ygo/internal/lib0"
)

// ErrMalformed is returned (wrapped) for bytes that do not decode as the
// format asked for.
var ErrMalformed = errors.New("attribution: malformed encoding")

// ErrEmptyRange is returned by the V2 encoders for a range of length zero,
// which the V2 format cannot write (yjs throws there). Only an IdSet
// decoded from V1 bytes can hold one, until it is read.
var ErrEmptyRange = errors.New("attribution: a zero-length range cannot be written in V2")

// dsWriter is yjs's IdSetEncoderV1 (v2 false) or IdSetEncoderV2.
type dsWriter struct {
	buf []byte
	v2  bool
	cur uint64
}

func (w *dsWriter) reset()        { w.cur = 0 }
func (w *dsWriter) uint(v uint64) { w.buf = lib0.WriteVarUint(w.buf, v) }
func (w *dsWriter) clock(clock uint64) {
	if !w.v2 {
		w.uint(clock)
		return
	}
	if clock < w.cur {
		// Ranges held unsorted (InsertIntoIdSet's copy) give a negative
		// difference: lib0's writeVarUint writes one byte, BITS7 & num.
		w.buf = append(w.buf, byte((clock-w.cur)&0x7f))
	} else {
		w.uint(clock - w.cur)
	}
	w.cur = clock
}

func (w *dsWriter) length(l uint64) error {
	if !w.v2 {
		w.uint(l)
		return nil
	}
	if l == 0 {
		return ErrEmptyRange
	}
	w.uint(l - 1)
	w.cur += l
	return nil
}

// dsReader is yjs's DSDecoderV1 or DSDecoderV2 over a byte slice.
type dsReader struct {
	buf []byte
	v2  bool
	cur uint64
}

func (r *dsReader) reset() { r.cur = 0 }

// yjs holds clients, clocks and lengths as JavaScript numbers, exact up to
// 2^53. As ygo's update decoder does, the decoders take a clock, a length
// and the (exclusive) end of a range up to clockSpace = 2^53, and a client
// up to maxSafe = 2^53-1 (Number.MAX_SAFE_INTEGER), and refuse more.
const (
	clockSpace = 1 << 53
	maxSafe    = clockSpace - 1
)

func (r *dsReader) uint() (uint64, error) {
	v, n, err := lib0.ReadVarUint(r.buf)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	if v > clockSpace {
		return 0, fmt.Errorf("%w: %d is past 2^53", ErrMalformed, v)
	}
	r.buf = r.buf[n:]
	return v, nil
}

// client checks a client read.
func client(c uint64) error {
	if c > maxSafe {
		return fmt.Errorf("%w: client %d is past 2^53-1", ErrMalformed, c)
	}
	return nil
}

// span checks that a range read ends within 2^53.
func span(clock, length uint64) error {
	if clock > clockSpace || length > clockSpace-clock {
		return fmt.Errorf("%w: range [%d, +%d) ends past 2^53", ErrMalformed, clock, length)
	}
	return nil
}

// count reads a count of elements that each take at least one byte.
func (r *dsReader) count(what string) (uint64, error) {
	n, err := r.uint()
	if err != nil {
		return 0, err
	}
	if n > uint64(len(r.buf)) {
		return 0, fmt.Errorf("%w: %s count %d with %d bytes left", ErrMalformed, what, n, len(r.buf))
	}
	return n, nil
}

func (r *dsReader) clock() (uint64, error) {
	v, err := r.uint()
	if err != nil || !r.v2 {
		return v, err
	}
	if v > clockSpace-r.cur {
		return 0, fmt.Errorf("%w: clock past 2^53", ErrMalformed)
	}
	r.cur += v
	return r.cur, nil
}

func (r *dsReader) length() (uint64, error) {
	v, err := r.uint()
	if err != nil || !r.v2 {
		return v, err
	}
	if v+1 > clockSpace-r.cur {
		return 0, fmt.Errorf("%w: range ends past 2^53", ErrMalformed)
	}
	r.cur += v + 1
	return v + 1, nil
}

func (r *dsReader) str() (string, error) {
	s, n, err := lib0.ReadVarString(r.buf)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	r.buf = r.buf[n:]
	return s, nil
}

// writeIdSet is yjs 14's writeIdSet: the client count, then clients in
// descending order, each as its ID, its range count and its ranges.
func writeIdSet(w *dsWriter, s *IdSet) error {
	clients := s.Clients()
	slices.SortFunc(clients, func(a, b uint64) int {
		switch {
		case a > b:
			return -1
		case a < b:
			return 1
		}
		return 0
	})
	w.uint(uint64(len(clients)))
	for _, c := range clients {
		ranges := s.clients[c].get()
		w.reset()
		w.uint(c)
		w.uint(uint64(len(ranges)))
		for _, r := range ranges {
			w.clock(r.Clock)
			if err := w.length(r.Len); err != nil {
				return err
			}
		}
	}
	return nil
}

// readIdSet is yjs 14's readIdSet: a client read again replaces its
// ranges, and a client read with no range is left out.
func readIdSet(r *dsReader) (*IdSet, error) {
	s := NewIdSet()
	n, err := r.count("client")
	if err != nil {
		return nil, err
	}
	for i := uint64(0); i < n; i++ {
		r.reset()
		c, err := r.uint()
		if err != nil {
			return nil, err
		}
		if err := client(c); err != nil {
			return nil, err
		}
		k, err := r.count("range")
		if err != nil {
			return nil, err
		}
		if k == 0 {
			continue
		}
		ranges := make([]Range, k)
		for j := range ranges {
			clock, err := r.clock()
			if err != nil {
				return nil, err
			}
			l, err := r.length()
			if err != nil {
				return nil, err
			}
			if err := span(clock, l); err != nil {
				return nil, err
			}
			ranges[j] = Range{clock, l}
		}
		s.set(c, &idRanges{ids: ranges})
	}
	return s, nil
}

// EncodeV1 writes the set as yjs 14's writeIdSet with IdSetEncoderV1 (the
// delete set of a V1 update).
func (s *IdSet) EncodeV1() []byte {
	w := &dsWriter{}
	_ = writeIdSet(w, s) // V1 writes every length
	return w.buf
}

// EncodeV2 writes the set as yjs 14's writeIdSet with IdSetEncoderV2: each
// clock as the difference from where the previous range ended, each length
// less one, counted from zero again for each client.
func (s *IdSet) EncodeV2() ([]byte, error) {
	w := &dsWriter{v2: true}
	if err := writeIdSet(w, s); err != nil {
		return nil, err
	}
	return w.buf, nil
}

// DecodeIdSetV1 reads a set EncodeV1 (or yjs's writeIdSet with
// IdSetEncoderV1) wrote. Bytes after it are ignored, as in yjs.
func DecodeIdSetV1(data []byte) (*IdSet, error) { return readIdSet(&dsReader{buf: data}) }

// DecodeIdSetV2 reads a set EncodeV2 wrote. Bytes after it are ignored.
func DecodeIdSetV2(data []byte) (*IdSet, error) { return readIdSet(&dsReader{buf: data, v2: true}) }

// writeIdMap is yjs 14's writeIdMap: clients in ascending order, each as
// the difference from the previous one; an attribute the first time it is
// met as a new ID, its name (by ID once written), and its value, later
// only by its ID.
func writeIdMap(w *dsWriter, m *IdMap) {
	clients := m.Clients()
	slices.Sort(clients)
	w.uint(uint64(len(clients)))
	attrIDs := map[*Attribute]uint64{}
	nameIDs := map[string]uint64{}
	var last uint64
	for _, c := range clients {
		ranges := m.clients[c].get()
		w.reset()
		w.uint(c - last)
		last = c
		w.uint(uint64(len(ranges)))
		for _, r := range ranges {
			w.clock(r.Clock)
			_ = w.length(r.Len) // an IdMap range is never empty
			w.uint(uint64(len(r.Attrs)))
			for _, a := range r.Attrs {
				if id, ok := attrIDs[a]; ok {
					w.uint(id)
					continue
				}
				id := uint64(len(attrIDs))
				attrIDs[a] = id
				w.uint(id)
				if nid, ok := nameIDs[a.Name]; ok {
					w.uint(nid)
				} else {
					nid := uint64(len(nameIDs))
					w.uint(nid)
					w.buf = lib0.WriteVarString(w.buf, a.Name)
					nameIDs[a.Name] = nid
				}
				w.buf = a.appendValue(w.buf)
			}
		}
	}
}

// readIdMap is yjs 14's readIdMap. An attribute or name ID that is neither
// one read before nor the next one is an error (yjs would put an undefined
// entry in the list); a client read again replaces its ranges, and a
// client read with no range stays, with none. Each attribute read is a
// separate one, also when it repeats one read before; the map hands out
// the last of equal ones.
func readIdMap(r *dsReader) (*IdMap, error) {
	m := NewIdMap()
	n, err := r.count("client")
	if err != nil {
		return nil, err
	}
	var attrs []*Attribute
	var names []string
	// The fingerprint state after each name, fed once per name: a name
	// referred to by many attributes is not hashed again for each.
	var nameStates []rabinState
	var last uint64
	for i := uint64(0); i < n; i++ {
		r.reset()
		d, err := r.uint()
		if err != nil {
			return nil, err
		}
		if d > maxSafe-last {
			return nil, fmt.Errorf("%w: client past 2^53-1", ErrMalformed)
		}
		c := last + d
		last = c
		k, err := r.count("range")
		if err != nil {
			return nil, err
		}
		ranges := make([]AttrRange, 0, k)
		for j := uint64(0); j < k; j++ {
			clock, err := r.clock()
			if err != nil {
				return nil, err
			}
			l, err := r.length()
			if err != nil {
				return nil, err
			}
			if err := span(clock, l); err != nil {
				return nil, err
			}
			na, err := r.count("attribute")
			if err != nil {
				return nil, err
			}
			list := make([]*Attribute, 0, na)
			for x := uint64(0); x < na; x++ {
				id, err := r.uint()
				if err != nil {
					return nil, err
				}
				if id > uint64(len(attrs)) {
					return nil, fmt.Errorf("%w: attribute %d read before attribute %d", ErrMalformed, id, len(attrs))
				}
				if id == uint64(len(attrs)) {
					nid, err := r.uint()
					if err != nil {
						return nil, err
					}
					if nid > uint64(len(names)) {
						return nil, fmt.Errorf("%w: name %d read before name %d", ErrMalformed, nid, len(names))
					}
					if nid == uint64(len(names)) {
						s, err := r.str()
						if err != nil {
							return nil, err
						}
						names = append(names, s)
						var st rabinState
						st.write(lib0.WriteVarString(nil, s))
						nameStates = append(nameStates, st)
					}
					v, order, rest, err := encoding.DecodeAnyKeepOrder(r.buf)
					if err != nil {
						return nil, fmt.Errorf("%w: attribute value: %w", ErrMalformed, err)
					}
					r.buf = rest
					a := &Attribute{Name: names[nid], Value: encoding.JSNumbers(v), order: order}
					a.fingerprintFrom(nameStates[nid])
					attrs = append(attrs, a)
				}
				list = append(list, attrs[id])
			}
			ranges = append(ranges, AttrRange{clock, l, list})
		}
		m.set(c, &attrRanges{ids: ranges})
	}
	for _, a := range attrs {
		m.reg.hold(a)
		m.reg.byFP[a.Fingerprint()] = a
	}
	return m, nil
}

// EncodeIdMap writes m as yjs 14's encodeIdMap (writeIdMap with
// IdSetEncoderV2).
func EncodeIdMap(m *IdMap) []byte {
	w := &dsWriter{v2: true}
	writeIdMap(w, m)
	return w.buf
}

// DecodeIdMap reads a map EncodeIdMap or yjs 14's encodeIdMap wrote, as
// yjs's decodeIdMap does. Bytes after it are ignored.
func DecodeIdMap(data []byte) (*IdMap, error) {
	return readIdMap(&dsReader{buf: data, v2: true})
}

// ContentIds is the IDs an update or a document inserts and deletes, as
// yjs's main branch pairs them (ContentIds); no published yjs has it yet.
//
// Experimental: follows yjs main's composition (see the package
// documentation).
type ContentIds struct {
	Inserts, Deletes *IdSet
}

// ContentMap is the inserts and deletes of ContentIds with their
// attributes (yjs main's ContentMap).
//
// Experimental: follows yjs main's composition.
type ContentMap struct {
	Inserts, Deletes *IdMap
}

// EncodeContentIds writes the inserts and then the deletes, each as
// IdSet.EncodeV2.
func EncodeContentIds(c ContentIds) ([]byte, error) {
	w := &dsWriter{v2: true}
	if err := writeIdSet(w, orEmptySet(c.Inserts)); err != nil {
		return nil, err
	}
	w.reset()
	if err := writeIdSet(w, orEmptySet(c.Deletes)); err != nil {
		return nil, err
	}
	return w.buf, nil
}

// DecodeContentIds reads what EncodeContentIds wrote.
func DecodeContentIds(data []byte) (ContentIds, error) {
	r := &dsReader{buf: data, v2: true}
	ins, err := readIdSet(r)
	if err != nil {
		return ContentIds{}, err
	}
	r.reset()
	del, err := readIdSet(r)
	if err != nil {
		return ContentIds{}, err
	}
	return ContentIds{ins, del}, nil
}

// EncodeContentMap writes the inserts and then the deletes, each as
// EncodeIdMap with its own attribute and name tables.
func EncodeContentMap(c ContentMap) []byte {
	return append(EncodeIdMap(orEmptyMap(c.Inserts)), EncodeIdMap(orEmptyMap(c.Deletes))...)
}

// DecodeContentMap reads what EncodeContentMap wrote.
func DecodeContentMap(data []byte) (ContentMap, error) {
	r := &dsReader{buf: data, v2: true}
	ins, err := readIdMap(r)
	if err != nil {
		return ContentMap{}, err
	}
	r.reset()
	del, err := readIdMap(r)
	if err != nil {
		return ContentMap{}, err
	}
	return ContentMap{ins, del}, nil
}

func orEmptySet(s *IdSet) *IdSet {
	if s == nil {
		return NewIdSet()
	}
	return s
}

func orEmptyMap(m *IdMap) *IdMap {
	if m == nil {
		return NewIdMap()
	}
	return m
}
