package protocol_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Deln0r/ygo"
	syncpkg "github.com/Deln0r/ygo/internal/sync"
	"github.com/Deln0r/ygo/protocol"
)

// TestRead_WideTags: tags are varuints compared whole. An outer type of
// 256 or 258 is unknown, with the rest as its payload; a sync type of 256
// is refused.
func TestRead_WideTags(t *testing.T) {
	for _, tc := range []struct {
		wire []byte
		want protocol.MessageType
	}{
		{[]byte{0x80, 0x02, 0x00, 0x01, 0x00}, 256},
		{[]byte{0x82, 0x02, 0x00, 0x01, 0x00}, 258},
		{[]byte{0xff, 0xff, 0xff, 0xff, 0x0f, 0x00}, 1<<32 - 1},
	} {
		m, rest, err := protocol.Read(tc.wire)
		if err != nil || m.Type != tc.want {
			t.Fatalf("% x: type %d, %v; want %d", tc.wire, m.Type, err, tc.want)
		}
		if rest != nil || len(m.Payload) == 0 {
			t.Errorf("% x: payload % x, rest % x", tc.wire, m.Payload, rest)
		}
	}
	for _, wire := range [][]byte{{0x80, 0x02, 0x01, 0x00}, {0x03, 0x01, 0x00}} {
		if _, _, err := protocol.ReadSync(wire); !errors.Is(err, protocol.ErrMalformed) {
			t.Errorf("sync % x: %v, want ErrMalformed", wire, err)
		}
		if _, _, err := protocol.Read(append([]byte{0}, wire...)); !errors.Is(err, protocol.ErrMalformed) {
			t.Errorf("message 00 % x: %v, want ErrMalformed", wire, err)
		}
	}
}

// TestRead_Truncated: a length past the end, a missing payload, no bytes.
func TestRead_Truncated(t *testing.T) {
	for _, wire := range [][]byte{
		{},
		{0x80},
		{0x00},
		{0x00, 0x00},
		{0x00, 0x00, 0x05, 0x01},
		{0x00, 0x02, 0xff, 0xff, 0xff, 0xff, 0x0f},
		{0x01},
		{0x01, 0x03, 0x00},
	} {
		if _, _, err := protocol.Read(wire); !errors.Is(err, protocol.ErrMalformed) {
			t.Errorf("% x: %v, want ErrMalformed", wire, err)
		}
	}
}

// TestRead_OwnershipAndRest: payloads are copies, so the caller's buffer
// can be reused; the rest is what follows, a sub-slice of the input.
func TestRead_OwnershipAndRest(t *testing.T) {
	buf := append(protocol.EncodeSyncMessage(protocol.EncodeUpdate([]byte{0, 0})), 0xaa, 0xbb)
	m, rest, err := protocol.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rest, []byte{0xaa, 0xbb}) || &rest[0] != &buf[len(buf)-2] {
		t.Errorf("rest % x is not the input's tail", rest)
	}
	for i := range buf {
		buf[i] = 0xee
	}
	if !bytes.Equal(m.Sync.Payload, []byte{0, 0}) {
		t.Errorf("payload changed with the input: % x", m.Sync.Payload)
	}

	aw := append(protocol.EncodeAwareness([]byte{1, 2, 3}), 9)
	m, rest, err = protocol.Read(aw)
	if err != nil || !bytes.Equal(rest, []byte{9}) {
		t.Fatalf("awareness: rest % x, %v", rest, err)
	}
	aw[2] = 0xee
	if !bytes.Equal(m.Payload, []byte{1, 2, 3}) {
		t.Errorf("awareness payload changed with the input: % x", m.Payload)
	}

	ext := []byte{0x64, 0x01, 0x02}
	m, rest, err = protocol.Read(ext)
	if err != nil || m.Type != 100 || !bytes.Equal(m.Payload, []byte{1, 2}) || rest != nil {
		t.Fatalf("extension: %+v, rest % x, %v", m, rest, err)
	}
	ext[1] = 0xee
	if m.Payload[0] != 1 {
		t.Error("extension payload changed with the input")
	}
}

// TestEncode_SingleWrapping: the sync encoders write the sync message
// alone, EncodeSyncMessage adds the envelope once, and the result is what
// the server writes (internal/sync, proven against y-websocket and
// Hocuspocus clients).
func TestEncode_SingleWrapping(t *testing.T) {
	sv := []byte{1, 5, 3}
	upd := []byte{0, 0}
	for _, tc := range []struct{ got, want []byte }{
		{protocol.EncodeSyncMessage(protocol.EncodeSyncStep1(sv)), syncpkg.EncodeSyncStep1(sv)},
		{protocol.EncodeSyncMessage(protocol.EncodeSyncStep2(upd)), syncpkg.EncodeSyncStep2(upd)},
		{protocol.EncodeSyncMessage(protocol.EncodeUpdate(upd)), syncpkg.EncodeSyncUpdate(upd)},
		{protocol.EncodeAwareness([]byte{7}), syncpkg.EncodeAwareness([]byte{7})},
		{protocol.EncodeQueryAwareness(), syncpkg.EncodeQueryAwareness()},
		{protocol.EncodeSyncStep1(sv), []byte{0, 3, 1, 5, 3}},
	} {
		if !bytes.Equal(tc.got, tc.want) {
			t.Errorf("% x, want % x", tc.got, tc.want)
		}
	}
}

// TestHocuspocus_AsTheServer: the Hocuspocus encoders write what the
// server and client packages write (internal/sync, run against Hocuspocus
// providers 2-4 and servers 2-3 in CI), and read back.
func TestHocuspocus_AsTheServer(t *testing.T) {
	bad := "a\xffb" // not UTF-8: written as JavaScript would read it
	for _, tc := range []struct {
		name      string
		got, want []byte
	}{
		{"token", protocol.EncodeHocuspocusToken("tok"), syncpkg.EncodeAuthToken("tok")},
		{"token, invalid UTF-8", protocol.EncodeHocuspocusToken(bad), syncpkg.EncodeAuthToken(bad)},
		{"denied", protocol.EncodeHocuspocusPermissionDenied("no"), syncpkg.EncodeAuthPermissionDenied("no")},
		{"authenticated", protocol.EncodeHocuspocusAuthenticated("readonly"), syncpkg.EncodeAuthAuthenticated(syncpkg.ScopeReadOnly)},
		{"close", protocol.EncodeClose("bye"), syncpkg.EncodeClose("bye")},
		{"close, empty reason", protocol.EncodeClose(""), syncpkg.EncodeClose("")},
		{"close request", protocol.EncodeCloseRequest(), []byte{7}},
		{"token request", protocol.EncodeHocuspocusTokenRequest(), []byte{2, 0}},
		{"applied", protocol.EncodeSyncStatus(true), syncpkg.EncodeSyncStatus(true)},
		{"refused", protocol.EncodeSyncStatus(false), syncpkg.EncodeSyncStatus(false)},
		{"routed", must(protocol.WithRoutingKey("doc\x00s1", []byte{3})), append(syncpkg.EncodeRoute("doc\x00s1"), 3)},
		{"ping", protocol.EncodePing(), []byte{9}},
		{"pong", protocol.EncodePong(), []byte{10}},
	} {
		if !bytes.Equal(tc.got, tc.want) {
			t.Errorf("%s: % x, want % x", tc.name, tc.got, tc.want)
		}
	}

	auth := func(b []byte) protocol.HocuspocusAuth {
		t.Helper()
		m, _, err := protocol.Read(b)
		if err != nil || m.Type != protocol.MessageAuth {
			t.Fatalf("% x: %+v, %v", b, m, err)
		}
		a, err := protocol.ReadHocuspocusAuth(m.Payload)
		if err != nil {
			t.Fatalf("% x: %v", b, err)
		}
		return a
	}
	if a := auth(protocol.EncodeHocuspocusTokenRequest()); a.Type != protocol.HocuspocusToken || !a.Request {
		t.Errorf("token request: %+v", a)
	}
	// Providers 3 and 4 add their version after the token.
	withVersion := append(protocol.EncodeHocuspocusToken("tok"), 5, '3', '.', '4', '.', '4')
	if a := auth(withVersion); a.Type != protocol.HocuspocusToken || a.Request || a.Value != "tok" {
		t.Errorf("token: %+v", a)
	}
	if a := auth(protocol.EncodeHocuspocusAuthenticated("read-write")); a.Type != protocol.HocuspocusAuthenticated || a.Value != "read-write" {
		t.Errorf("authenticated: %+v", a)
	}
	if _, err := protocol.ReadHocuspocusAuth([]byte{3, 0}); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("auth type 3: %v", err)
	}
	if _, err := protocol.ReadHocuspocusAuth([]byte{0x80, 0x02, 0}); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("auth type 256: %v", err)
	}

	m, _, _ := protocol.Read(protocol.EncodeCloseRequest())
	if reason, err := protocol.ReadClose(m.Payload); m.Type != protocol.MessageClose || err != nil || reason != "" {
		t.Errorf("close request: %+v %q %v", m, reason, err)
	}
	m, _, _ = protocol.Read(protocol.EncodeClose("gone"))
	if reason, err := protocol.ReadClose(m.Payload); err != nil || reason != "gone" {
		t.Errorf("close: %q %v", reason, err)
	}
	for _, applied := range []bool{true, false} {
		m, _, _ = protocol.Read(protocol.EncodeSyncStatus(applied))
		if got, err := protocol.ReadSyncStatus(m.Payload); err != nil || got != applied {
			t.Errorf("sync status %v: %v %v", applied, got, err)
		}
	}
	if _, err := protocol.ReadSyncStatus(nil); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("empty sync status: %v", err)
	}

	if b, err := protocol.WithRoutingKey("a\xffb", []byte{3}); !errors.Is(err, protocol.ErrInvalidKey) || b != nil {
		t.Errorf("a key that is not UTF-8: % x, %v", b, err)
	}
	key, rest, err := protocol.ReadRoutingKey(must(protocol.WithRoutingKey("notes\x00abc", protocol.EncodeQueryAwareness())))
	if err != nil || key != "notes\x00abc" || protocol.DocumentName(key) != "notes" || !bytes.Equal(rest, []byte{3}) {
		t.Errorf("routing key %q, rest % x, %v", key, rest, err)
	}
	if protocol.DocumentName("plain") != "plain" {
		t.Error("a key without a session is the name")
	}
	if _, _, err := protocol.ReadRoutingKey([]byte{5, 'a'}); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("cut key: %v", err)
	}
}

// TestAuth_TheBytesDoNotTellTheDialect: y-protocols' permission denied is
// a Hocuspocus token by its bytes, and Hocuspocus' permission denied an
// unknown y-protocols type; each dialect's reader reads its own.
func TestAuth_TheBytesDoNotTellTheDialect(t *testing.T) {
	m, _, _ := protocol.Read(protocol.EncodePermissionDenied("nope"))
	if reason, err := protocol.ReadPermissionDenied(m.Payload); err != nil || reason != "nope" {
		t.Fatalf("y-protocols: %q %v", reason, err)
	}
	if a, err := protocol.ReadHocuspocusAuth(m.Payload); err != nil || a.Type != protocol.HocuspocusToken || a.Value != "nope" {
		t.Errorf("y-protocols' denial read as Hocuspocus: %+v %v", a, err)
	}
	m, _, _ = protocol.Read(protocol.EncodeHocuspocusPermissionDenied("nope"))
	if _, err := protocol.ReadPermissionDenied(m.Payload); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("Hocuspocus' denial read as y-protocols: %v", err)
	}
}

// TestHandleSync_OriginAndRefusals: a step 2 or an update is applied with
// the caller's origin; a hand-built message of an unknown type, a step 1
// without a state vector and an update that does not apply change nothing.
func TestHandleSync_OriginAndRefusals(t *testing.T) {
	src := ygo.NewDocWithOptions(ygo.Options{ClientID: 1})
	txt := ygo.NewText(src, "t")
	txn := src.WriteTxn()
	_ = txt.Insert(txn, 0, "hi")
	txn.Commit()

	d := ygo.NewDocWithOptions(ygo.Options{ClientID: 2})
	var origins []any
	unsub := d.OnUpdate(func(_ []byte, origin any) { origins = append(origins, origin) })
	defer unsub()
	type peer struct{ name string }
	from := peer{"src"}
	for _, typ := range []protocol.SyncType{protocol.SyncStep2, protocol.SyncUpdate} {
		reply, err := protocol.HandleSync(d, protocol.SyncMessage{Type: typ, Payload: ygo.EncodeStateAsUpdate(src)}, from)
		if err != nil || reply != nil {
			t.Fatalf("type %d: reply % x, %v", typ, reply, err)
		}
	}
	if len(origins) != 1 || origins[0] != from {
		t.Errorf("origins %v, want one %v (the second apply changes nothing)", origins, from)
	}

	before := ygo.EncodeStateAsUpdate(d)
	for _, tc := range []struct {
		m    protocol.SyncMessage
		want error
	}{
		{protocol.SyncMessage{Type: 3, Payload: []byte{0}}, protocol.ErrMalformed},
		{protocol.SyncMessage{Type: 1 << 40}, protocol.ErrMalformed},
		{protocol.SyncMessage{Type: protocol.SyncStep1}, protocol.ErrMalformed},
		{protocol.SyncMessage{Type: protocol.SyncStep1, Payload: []byte{2, 1}}, protocol.ErrMalformed},
		{protocol.SyncMessage{Type: protocol.SyncUpdate, Payload: []byte{9, 9, 9}}, protocol.ErrApply},
		{protocol.SyncMessage{Type: protocol.SyncStep2}, protocol.ErrApply},
	} {
		reply, err := protocol.HandleSync(d, tc.m, from)
		if !errors.Is(err, tc.want) || reply != nil {
			t.Errorf("%+v: reply % x, %v; want %v", tc.m, reply, err, tc.want)
		}
		if errors.Is(err, protocol.ErrApply) {
			if w, ok := err.(interface{ Unwrap() []error }); !ok || len(w.Unwrap()) != 2 {
				t.Errorf("%+v: the apply error is not wrapped with ErrApply", tc.m)
			}
		}
	}
	if !bytes.Equal(ygo.EncodeStateAsUpdate(d), before) || len(origins) != 1 {
		t.Error("a refused message changed the document or fired an update")
	}
}

// TestRecord: records round-trip over a stream read a byte at a time or
// many records at once; a record past the limit is refused before it is
// read; the stream's end is io.EOF between records and
// io.ErrUnexpectedEOF inside one.
func TestRecord(t *testing.T) {
	msgs := [][]byte{{}, {1}, bytes.Repeat([]byte{7}, 300), protocol.EncodeSyncMessage(protocol.EncodeUpdate([]byte{0, 0}))}
	var stream bytes.Buffer
	for _, m := range msgs {
		if err := protocol.WriteRecord(&stream, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []io.Reader{bytes.NewReader(stream.Bytes()), iotest.OneByteReader(bytes.NewReader(stream.Bytes())), iotest.HalfReader(bytes.NewReader(stream.Bytes()))} {
		br := bufio.NewReaderSize(r, 16)
		for i, want := range msgs {
			got, err := protocol.ReadRecord(br, 1<<10)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("record %d: % x, %v", i, got, err)
			}
		}
		if _, err := protocol.ReadRecord(br, 1<<10); err != io.EOF {
			t.Errorf("after the last record: %v, want io.EOF", err)
		}
	}

	big := bufio.NewReader(bytes.NewReader(append([]byte{0xac, 0x02}, make([]byte, 300)...)))
	if _, err := protocol.ReadRecord(big, 299); !errors.Is(err, protocol.ErrTooLarge) {
		t.Errorf("past the limit: %v", err)
	}
	huge := bufio.NewReader(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}))
	if _, err := protocol.ReadRecord(huge, 1<<20); !errors.Is(err, protocol.ErrTooLarge) {
		t.Errorf("2^64-1 bytes: %v", err)
	}
	over := bufio.NewReader(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02}))
	if _, err := protocol.ReadRecord(over, 1<<20); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("a length past 64 bits: %v", err)
	}
	for _, cut := range [][]byte{{0x80}, {0x03, 1, 2}} {
		if _, err := protocol.ReadRecord(bufio.NewReader(bytes.NewReader(cut)), 10); err != io.ErrUnexpectedEOF {
			t.Errorf("% x: %v, want io.ErrUnexpectedEOF", cut, err)
		}
	}
	if err := protocol.WriteRecord(failWriter{}, []byte{1}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("write error: %v", err)
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("boom") }

// FuzzRead: no input panics; what comes back as the rest is the input's
// tail; a payload never shares the input's memory.
func FuzzRead(f *testing.F) {
	for _, s := range [][]byte{
		protocol.EncodeSyncMessage(protocol.EncodeSyncStep1([]byte{0})),
		protocol.EncodeAwareness([]byte{1, 2}),
		protocol.EncodeHocuspocusToken("t"),
		{0x80, 0x02, 0x00},
		{0x00, 0x02, 0x03, 0x00, 0x00, 0x00, 0xff},
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		in := bytes.Clone(b)
		m, rest, err := protocol.Read(b)
		if err != nil {
			return
		}
		if len(rest) > 0 && !bytes.HasSuffix(in, rest) {
			t.Fatalf("rest % x is not a tail of % x", rest, in)
		}
		for i := range b {
			b[i] ^= 0xff
		}
		for _, p := range [][]byte{m.Payload, m.Sync.Payload} {
			if len(p) > 0 && !bytes.Contains(in, p) {
				t.Fatalf("payload % x changed with the input % x", p, in)
			}
		}
	})
}

// TestRead_LengthPastInt: a state vector declared 2^32+1 bytes long with one
// byte after it is cut short, on every target (on a 32-bit one the length
// was taken as 1 and the step 1 answered with the whole document).
func TestRead_LengthPastInt(t *testing.T) {
	for _, wire := range [][]byte{
		{0x00, 0x81, 0x80, 0x80, 0x80, 0x10, 0x00},
		{0x00, 0x00, 0x81, 0x80, 0x80, 0x80, 0x10, 0x00},
		{0x01, 0x81, 0x80, 0x80, 0x80, 0x10, 0x00},
	} {
		if m, _, err := protocol.Read(wire); !errors.Is(err, protocol.ErrMalformed) {
			t.Errorf("% x: %+v, %v; want ErrMalformed", wire, m, err)
		}
	}
	if _, _, err := protocol.ReadRoutingKey([]byte{0x81, 0x80, 0x80, 0x80, 0x10, 'a', 0x03}); !errors.Is(err, protocol.ErrMalformed) {
		t.Errorf("routing key 2^32+1 bytes long: %v", err)
	}
}
