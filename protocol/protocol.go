package protocol

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Deln0r/ygo/internal/lib0"
	"github.com/Deln0r/ygo/internal/utf16"
)

// MessageType is the tag before each message of the y-websocket envelope.
// It is a varuint on the wire and compared whole: a type past 255 is not
// its low byte.
type MessageType uint64

const (
	// MessageSync carries a sync message (step 1, step 2 or update).
	MessageSync MessageType = 0
	// MessageAwareness carries an awareness update (ygo.Awareness).
	MessageAwareness MessageType = 1
	// MessageAuth carries an auth message, in y-protocols' dialect
	// (ReadPermissionDenied) or Hocuspocus' (ReadHocuspocusAuth),
	// depending on the server.
	MessageAuth MessageType = 2
	// MessageQueryAwareness asks for every known awareness state; it has
	// no payload.
	MessageQueryAwareness MessageType = 3

	// The types below are Hocuspocus'.

	// MessageSyncReply is a sync message Hocuspocus servers send each
	// other (extension-redis); a server reads it as MessageSync, and
	// answers its step 1 without a step 1 of its own. Providers do not
	// read it: send them MessageSync.
	MessageSyncReply MessageType = 4
	// MessageStateless carries an application string between a provider
	// and the server, either way.
	MessageStateless MessageType = 5
	// MessageBroadcastStateless carries an application string between
	// Hocuspocus servers (extension-redis), for every connection to the
	// document. A server refuses it from a client: clients send
	// MessageStateless, and the server decides whether to broadcast.
	MessageBroadcastStateless MessageType = 6
	// MessageClose closes one document of a multiplexed connection
	// (ReadClose).
	MessageClose MessageType = 7
	// MessageSyncStatus acknowledges one update: applied or refused
	// (ReadSyncStatus).
	MessageSyncStatus MessageType = 8
	// MessagePing and MessagePong keep a Hocuspocus connection alive; they
	// belong to the connection, so they have no routing key.
	MessagePing MessageType = 9
	MessagePong MessageType = 10
)

// SyncType is the tag of a sync message, a varuint compared whole.
type SyncType uint64

const (
	// SyncStep1 carries the sender's state vector: what it has.
	SyncStep1 SyncType = 0
	// SyncStep2 carries the updates the other side lacked, in answer to a
	// step 1.
	SyncStep2 SyncType = 1
	// SyncUpdate carries one live change.
	SyncUpdate SyncType = 2
)

var (
	// ErrMalformed is returned for bytes that are not a message this
	// package reads: truncated, an unknown sync type, a step 1 without a
	// state vector.
	ErrMalformed = errors.New("protocol: malformed message")
	// ErrApply is returned by HandleSync when a well-formed step 2 or
	// update could not be applied; the apply error is wrapped too.
	ErrApply = errors.New("protocol: update not applied")
)

// SyncMessage is one sync message.
type SyncMessage struct {
	Type SyncType
	// Payload is the state vector of a step 1, the update of a step 2 or
	// an update.
	Payload []byte
}

// EncodeSyncStep1 writes a step 1 carrying a V1 state vector
// (ygo.EncodeStateVector), as y-protocols' writeSyncStep1. It is the sync
// message alone: EncodeSyncMessage puts it in the y-websocket envelope.
func EncodeSyncStep1(stateVector []byte) []byte { return encodeSync(SyncStep1, stateVector) }

// EncodeSyncStep2 writes a step 2 carrying one V1 update, as y-protocols'
// writeSyncStep2.
func EncodeSyncStep2(update []byte) []byte { return encodeSync(SyncStep2, update) }

// EncodeUpdate writes an update message carrying one V1 update, as
// y-protocols' writeUpdate.
func EncodeUpdate(update []byte) []byte { return encodeSync(SyncUpdate, update) }

func encodeSync(t SyncType, payload []byte) []byte {
	buf := make([]byte, 0, len(payload)+11)
	buf = lib0.WriteVarUint(buf, uint64(t))
	return lib0.WriteVarUint8Array(buf, payload)
}

// ReadSync reads one sync message from the start of b and returns what
// follows it.
func ReadSync(b []byte) (SyncMessage, []byte, error) {
	t, n, err := lib0.ReadVarUint(b)
	if err != nil {
		return SyncMessage{}, b, fmt.Errorf("%w: sync type: %v", ErrMalformed, err)
	}
	switch SyncType(t) {
	case SyncStep1, SyncStep2, SyncUpdate:
	default:
		return SyncMessage{}, b, fmt.Errorf("%w: unknown sync type %d", ErrMalformed, t)
	}
	payload, m, err := lib0.ReadVarUint8Array(b[n:])
	if err != nil {
		return SyncMessage{}, b, fmt.Errorf("%w: sync payload: %v", ErrMalformed, err)
	}
	return SyncMessage{Type: SyncType(t), Payload: bytes.Clone(payload)}, b[n+m:], nil
}

// Message is one message of the y-websocket envelope.
type Message struct {
	Type MessageType
	// Sync is the sync message of a MessageSync or MessageSyncReply.
	Sync SyncMessage
	// Payload is the awareness update of a MessageAwareness; for every
	// other type but the sync ones, the bytes after the type, unread
	// (an auth, close or sync-status message is read from it with this
	// package's readers).
	Payload []byte
}

// EncodeSyncMessage puts a sync message in the y-websocket envelope.
func EncodeSyncMessage(sync []byte) []byte {
	return append(lib0.WriteVarUint(make([]byte, 0, len(sync)+1), uint64(MessageSync)), sync...)
}

// EncodeAwareness puts an awareness update (ygo.Awareness's Encode or
// EncodeLive) in the y-websocket envelope.
func EncodeAwareness(update []byte) []byte {
	buf := lib0.WriteVarUint(make([]byte, 0, len(update)+6), uint64(MessageAwareness))
	return lib0.WriteVarUint8Array(buf, update)
}

// EncodeQueryAwareness writes a request for every known awareness state.
func EncodeQueryAwareness() []byte { return []byte{byte(MessageQueryAwareness)} }

// Read reads one message of the y-websocket envelope from b, one transport
// message. It returns what follows a sync or awareness message, which
// y-websocket ignores; for any other type the rest is the payload, and
// nothing follows.
func Read(b []byte) (Message, []byte, error) {
	t, n, err := lib0.ReadVarUint(b)
	if err != nil {
		return Message{}, b, fmt.Errorf("%w: message type: %v", ErrMalformed, err)
	}
	m := Message{Type: MessageType(t)}
	body := b[n:]
	switch m.Type {
	case MessageSync, MessageSyncReply:
		s, rest, err := ReadSync(body)
		if err != nil {
			return Message{}, b, err
		}
		m.Sync = s
		return m, rest, nil
	case MessageAwareness:
		update, k, err := lib0.ReadVarUint8Array(body)
		if err != nil {
			return Message{}, b, fmt.Errorf("%w: awareness payload: %v", ErrMalformed, err)
		}
		m.Payload = bytes.Clone(update)
		return m, body[k:], nil
	default:
		m.Payload = append([]byte{}, body...)
		return m, nil, nil
	}
}

// y-protocols/auth.js has one message, permission denied, under type 0.
const yAuthPermissionDenied = 0

// EncodePermissionDenied writes y-protocols' auth message (the dialect of
// y-websocket servers), in the envelope.
func EncodePermissionDenied(reason string) []byte {
	buf := lib0.WriteVarUint(nil, uint64(MessageAuth))
	buf = lib0.WriteVarUint(buf, yAuthPermissionDenied)
	return lib0.WriteVarString(buf, utf16.ValidString(reason))
}

// ReadPermissionDenied reads the payload of a MessageAuth in y-protocols'
// dialect. The bytes do not say which dialect they are in: y-protocols'
// permission denied reads as a Hocuspocus token, and Hocuspocus' as an
// unknown y-protocols type. Read with the dialect of the server at the
// other end (ReadHocuspocusAuth for Hocuspocus).
func ReadPermissionDenied(payload []byte) (reason string, err error) {
	t, n, err := lib0.ReadVarUint(payload)
	if err != nil {
		return "", fmt.Errorf("%w: auth type: %v", ErrMalformed, err)
	}
	if t != yAuthPermissionDenied {
		return "", fmt.Errorf("%w: y-protocols auth type %d", ErrMalformed, t)
	}
	reason, _, err = lib0.ReadVarString(payload[n:])
	if err != nil {
		return "", fmt.Errorf("%w: permission denied reason: %v", ErrMalformed, err)
	}
	return reason, nil
}
