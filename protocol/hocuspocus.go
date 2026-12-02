package protocol

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Deln0r/ygo/internal/lib0"
	"github.com/Deln0r/ygo/internal/utf16"
)

// ErrInvalidKey is returned by WithRoutingKey for a key that is not valid
// UTF-8.
var ErrInvalidKey = errors.New("protocol: routing key is not valid UTF-8")

// WithRoutingKey puts a Hocuspocus routing key before a message of the
// envelope: every message about a document starts with its key, so one
// connection carries several documents. The key is the document name, or
// the name, a NUL and a session ID when a provider opens the same document
// more than once; answer with the key as it came (DocumentName gives the
// name). Ping and Pong belong to the connection and take no key.
//
// A key that is not valid UTF-8 is refused with ErrInvalidKey: lib0 throws
// on it, and a Hocuspocus peer closes the whole connection, every document
// on it, when a message does not parse. Replacing the bad bytes would name
// another document, so the key is not changed.
func WithRoutingKey(key string, msg []byte) ([]byte, error) {
	if !utf8.ValidString(key) {
		return nil, ErrInvalidKey
	}
	buf := lib0.WriteVarString(make([]byte, 0, len(key)+len(msg)+5), key)
	return append(buf, msg...), nil
}

// ReadRoutingKey reads the routing key at the start of a Hocuspocus
// message and returns the message after it, a sub-slice of b, for Read.
func ReadRoutingKey(b []byte) (key string, rest []byte, err error) {
	key, n, err := lib0.ReadVarString(b)
	if err != nil {
		return "", b, fmt.Errorf("%w: routing key: %v", ErrMalformed, err)
	}
	return key, b[n:], nil
}

// DocumentName is the document a routing key names: the key up to its
// first NUL, as Hocuspocus' parseRoutingKey.
func DocumentName(key string) string {
	if i := strings.IndexByte(key, 0); i >= 0 {
		return key[:i]
	}
	return key
}

// HocuspocusAuthType is the tag of a Hocuspocus auth message, a varuint
// compared whole. Hocuspocus' numbering is not y-protocols': its 0 is a
// token, where y-protocols' 0 is permission denied.
type HocuspocusAuthType uint64

const (
	// HocuspocusToken carries a provider's token; with no token, it is the
	// server asking the provider for one (HocuspocusAuth.Request).
	HocuspocusToken HocuspocusAuthType = 0
	// HocuspocusPermissionDenied carries the server's reason.
	HocuspocusPermissionDenied HocuspocusAuthType = 1
	// HocuspocusAuthenticated carries the scope the server granted:
	// "read-write" or "readonly".
	HocuspocusAuthenticated HocuspocusAuthType = 2
)

// HocuspocusAuth is one Hocuspocus auth message.
type HocuspocusAuth struct {
	Type HocuspocusAuthType
	// Value is the token, the reason or the scope.
	Value string
	// Request is set for a token message without a token: the server asks
	// the provider for its token (again, when it has to be renewed).
	Request bool
}

// EncodeHocuspocusToken writes a provider's token message, in the
// envelope (put the routing key before it). Hocuspocus providers 3 and 4
// add their version after the token; servers do not read it.
func EncodeHocuspocusToken(token string) []byte {
	return lib0.WriteVarString(hocuspocusAuth(HocuspocusToken), utf16.ValidString(token))
}

// EncodeHocuspocusTokenRequest writes a server's request for the
// provider's token, in the envelope.
func EncodeHocuspocusTokenRequest() []byte { return hocuspocusAuth(HocuspocusToken) }

// EncodeHocuspocusPermissionDenied writes a server's refusal, in the
// envelope.
func EncodeHocuspocusPermissionDenied(reason string) []byte {
	return lib0.WriteVarString(hocuspocusAuth(HocuspocusPermissionDenied), utf16.ValidString(reason))
}

// EncodeHocuspocusAuthenticated writes a server's acceptance with the
// scope granted, in the envelope.
func EncodeHocuspocusAuthenticated(scope string) []byte {
	return lib0.WriteVarString(hocuspocusAuth(HocuspocusAuthenticated), utf16.ValidString(scope))
}

func hocuspocusAuth(t HocuspocusAuthType) []byte {
	return lib0.WriteVarUint(lib0.WriteVarUint(nil, uint64(MessageAuth)), uint64(t))
}

// ReadHocuspocusAuth reads the payload of a MessageAuth in Hocuspocus'
// dialect. Bytes after the value (a provider's version) are not read.
func ReadHocuspocusAuth(payload []byte) (HocuspocusAuth, error) {
	t, n, err := lib0.ReadVarUint(payload)
	if err != nil {
		return HocuspocusAuth{}, fmt.Errorf("%w: auth type: %v", ErrMalformed, err)
	}
	a := HocuspocusAuth{Type: HocuspocusAuthType(t)}
	switch a.Type {
	case HocuspocusToken, HocuspocusPermissionDenied, HocuspocusAuthenticated:
	default:
		return HocuspocusAuth{}, fmt.Errorf("%w: Hocuspocus auth type %d", ErrMalformed, t)
	}
	if a.Type == HocuspocusToken && len(payload) == n {
		a.Request = true
		return a, nil
	}
	a.Value, _, err = lib0.ReadVarString(payload[n:])
	if err != nil {
		return HocuspocusAuth{}, fmt.Errorf("%w: auth value: %v", ErrMalformed, err)
	}
	return a, nil
}

// EncodeCloseRequest writes a provider's CLOSE, in the envelope: it asks
// the server to close the document, and carries nothing else.
func EncodeCloseRequest() []byte { return lib0.WriteVarUint(nil, uint64(MessageClose)) }

// EncodeClose writes a server's CLOSE, in the envelope: the document was
// closed, and why. The reason is always written, empty or not, since a
// provider reads it.
func EncodeClose(reason string) []byte {
	return lib0.WriteVarString(lib0.WriteVarUint(nil, uint64(MessageClose)), utf16.ValidString(reason))
}

// ReadClose reads the payload of a MessageClose: a server's carries a
// reason, a provider's none (reason "").
func ReadClose(payload []byte) (reason string, err error) {
	if len(payload) == 0 {
		return "", nil
	}
	reason, _, err = lib0.ReadVarString(payload)
	if err != nil {
		return "", fmt.Errorf("%w: close reason: %v", ErrMalformed, err)
	}
	return reason, nil
}

// EncodeSyncStatus writes a server's acknowledgement of one update from
// the provider, in the envelope: applied, or refused (a read-only
// connection's update, or one a hook rejected).
func EncodeSyncStatus(applied bool) []byte {
	v := uint64(0)
	if applied {
		v = 1
	}
	return lib0.WriteVarUint(lib0.WriteVarUint(nil, uint64(MessageSyncStatus)), v)
}

// ReadSyncStatus reads the payload of a MessageSyncStatus: whether the
// server applied the update it acknowledges. It reads the value as the
// provider does (a signed varint, applied when it is 1).
func ReadSyncStatus(payload []byte) (applied bool, err error) {
	v, _, err := lib0.ReadVarInt(payload)
	if err != nil {
		return false, fmt.Errorf("%w: sync status: %v", ErrMalformed, err)
	}
	return v == 1, nil
}

// EncodePing and EncodePong write Hocuspocus' keep-alive messages. They
// belong to the connection, not a document: send them without a routing
// key.
func EncodePing() []byte { return []byte{byte(MessagePing)} }

// EncodePong answers EncodePing.
func EncodePong() []byte { return []byte{byte(MessagePong)} }
