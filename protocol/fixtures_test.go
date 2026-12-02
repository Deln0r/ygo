package protocol_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/protocol"
)

type fixture struct {
	Kind        string `json:"kind"`
	Description string `json:"description"`

	Func           string `json:"func"`
	StateVectorHex string `json:"state_vector_hex"`
	UpdateHex      string `json:"update_hex"`
	SyncHex        string `json:"sync_hex"`
	EnvelopeHex    string `json:"envelope_hex"`
	Reason         string `json:"reason"`
	Key            string `json:"key"`

	DocHex             string `json:"doc_hex"`
	PendingHex         string `json:"pending_hex"`
	MessageHex         string `json:"message_hex"`
	Throws             bool   `json:"throws"`
	ErrorHandlerCalled bool   `json:"error_handler_called"`
	ReplyHex           string `json:"reply_hex"`
	StateAfterHex      string `json:"state_after_hex"`
}

func loadFixtures(t *testing.T) []fixture {
	t.Helper()
	raw, err := os.ReadFile("../testdata/protocol-fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Scenarios []fixture `json:"scenarios"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	return f.Scenarios
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestFixtures_EncodeAsYProtocols: every message y-protocols 1.0.7 wrote,
// written by this package byte for byte, and read back.
func TestFixtures_EncodeAsYProtocols(t *testing.T) {
	n := 0
	for _, f := range loadFixtures(t) {
		if f.Kind != "encode" {
			continue
		}
		n++
		t.Run(f.Description, func(t *testing.T) {
			check := func(what string, got []byte, wantHex string) {
				t.Helper()
				if wantHex == "" {
					return
				}
				if want := unhex(t, wantHex); !bytes.Equal(got, want) {
					t.Errorf("%s: % x\nwant % x", what, got, want)
				}
			}
			switch f.Func {
			case "step1":
				sync := protocol.EncodeSyncStep1(unhex(t, f.StateVectorHex))
				check("sync", sync, f.SyncHex)
				check("envelope", protocol.EncodeSyncMessage(sync), f.EnvelopeHex)
				m, rest, err := protocol.Read(unhex(t, f.EnvelopeHex))
				if err != nil || m.Type != protocol.MessageSync || m.Sync.Type != protocol.SyncStep1 || !bytes.Equal(m.Sync.Payload, unhex(t, f.StateVectorHex)) || len(rest) != 0 {
					t.Errorf("read back: %+v, rest % x, %v", m, rest, err)
				}
			case "step2":
				check("sync", protocol.EncodeSyncStep2(unhex(t, f.UpdateHex)), f.SyncHex)
			case "update":
				sync := protocol.EncodeUpdate(unhex(t, f.UpdateHex))
				check("sync", sync, f.SyncHex)
				check("envelope", protocol.EncodeSyncMessage(sync), f.EnvelopeHex)
				s, rest, err := protocol.ReadSync(sync)
				if err != nil || s.Type != protocol.SyncUpdate || !bytes.Equal(s.Payload, unhex(t, f.UpdateHex)) || len(rest) != 0 {
					t.Errorf("read back: %+v, rest % x, %v", s, rest, err)
				}
			case "awareness":
				env := protocol.EncodeAwareness(unhex(t, f.UpdateHex))
				check("envelope", env, f.EnvelopeHex)
				m, _, err := protocol.Read(env)
				if err != nil || m.Type != protocol.MessageAwareness || !bytes.Equal(m.Payload, unhex(t, f.UpdateHex)) {
					t.Errorf("read back: %+v, %v", m, err)
				}
				aw := ygo.NewAwareness(99)
				if _, err := aw.Apply(m.Payload, nil); err != nil || len(aw.States()) != 1 {
					t.Errorf("awareness applies: %v, %d states", err, len(aw.States()))
				}
			case "query-awareness":
				check("envelope", protocol.EncodeQueryAwareness(), f.EnvelopeHex)
			case "permission-denied":
				env := protocol.EncodePermissionDenied(f.Reason)
				check("envelope", env, f.EnvelopeHex)
				m, _, err := protocol.Read(env)
				if err != nil || m.Type != protocol.MessageAuth {
					t.Fatalf("read back: %+v, %v", m, err)
				}
				if reason, err := protocol.ReadPermissionDenied(m.Payload); err != nil || reason != f.Reason {
					t.Errorf("reason %q, %v; want %q", reason, err, f.Reason)
				}
			case "routing-key":
				env, err := protocol.WithRoutingKey(f.Key, protocol.EncodeQueryAwareness())
				if err != nil {
					t.Fatal(err)
				}
				check("envelope", env, f.EnvelopeHex)
				key, rest, err := protocol.ReadRoutingKey(unhex(t, f.EnvelopeHex))
				if err != nil || key != f.Key || protocol.DocumentName(key) != strings.SplitN(f.Key, "\x00", 2)[0] || !bytes.Equal(rest, protocol.EncodeQueryAwareness()) {
					t.Errorf("read back: %q, rest % x, %v", key, rest, err)
				}
			default:
				t.Fatalf("unknown func %q", f.Func)
			}
		})
	}
	if n < 10 {
		t.Fatalf("%d encode scenarios", n)
	}
}

// TestFixtures_HandleAsReadSyncMessage: HandleSync on the responder
// y-protocols' readSyncMessage ran on. Where y-protocols throws, the
// message is refused (ErrMalformed, from ReadSync or HandleSync) and
// nothing changes; where it calls the error handler, HandleSync returns
// ErrApply; otherwise neither. The reply and the responder's state after
// are y-protocols' byte for byte.
func TestFixtures_HandleAsReadSyncMessage(t *testing.T) {
	n := 0
	for _, f := range loadFixtures(t) {
		if f.Kind != "handle" {
			continue
		}
		n++
		t.Run(f.Description, func(t *testing.T) {
			d := ygo.NewDocWithOptions(ygo.Options{ClientID: 50})
			if err := ygo.ApplyUpdate(d, unhex(t, f.DocHex)); err != nil {
				t.Fatal(err)
			}
			if f.PendingHex != "" {
				if err := ygo.ApplyUpdate(d, unhex(t, f.PendingHex)); err != nil {
					t.Fatal(err)
				}
			}
			var reply []byte
			m, _, err := protocol.ReadSync(unhex(t, f.MessageHex))
			if err == nil {
				reply, err = protocol.HandleSync(d, m, "remote")
			}
			switch {
			case f.Throws:
				if !errors.Is(err, protocol.ErrMalformed) {
					t.Errorf("y-protocols throws; got %v, want ErrMalformed", err)
				}
			case f.ErrorHandlerCalled:
				if !errors.Is(err, protocol.ErrApply) {
					t.Errorf("y-protocols calls its error handler; got %v, want ErrApply", err)
				}
			default:
				if err != nil {
					t.Errorf("y-protocols takes it; got %v", err)
				}
				if want := unhex(t, f.ReplyHex); !bytes.Equal(reply, want) && !(len(reply) == 0 && len(want) == 0) {
					t.Errorf("reply % x\nwant  % x", reply, want)
				}
			}
			if got, want := ygo.EncodeStateAsUpdate(d), unhex(t, f.StateAfterHex); !bytes.Equal(got, want) {
				t.Errorf("state after % x\nwant        % x", got, want)
			}
		})
	}
	if n < 15 {
		t.Fatalf("%d handle scenarios", n)
	}
}
