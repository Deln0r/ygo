// Package protocol reads and writes the y-protocols messages Yjs peers
// exchange, for applications that carry them over a transport of their
// own: a WebRTC data channel, a message bus, a TCP socket, a test pipe. The
// server and client packages speak the same bytes over WebSocket.
//
// There are three layers, each a function of bytes:
//
//   - Sync messages (y-protocols/sync): step 1 carries a state vector,
//     step 2 the updates the other side lacks, update one live change.
//     EncodeSyncStep1, EncodeSyncStep2, EncodeUpdate, ReadSync; and on a
//     document, StartSync and HandleSync, which answer a step 1 and apply a
//     step 2 or an update as y-protocols' readSyncMessage does.
//   - The y-websocket envelope: a message type before each message, so
//     sync, awareness and auth share one connection. EncodeSyncMessage,
//     EncodeAwareness, EncodeQueryAwareness, Read; y-protocols' auth
//     dialect with EncodePermissionDenied and ReadPermissionDenied.
//   - Hocuspocus: a routing key (the document name, maybe followed by a NUL
//     and a session ID) before each document message, its own auth dialect,
//     CLOSE, and the acknowledgement of each update (SyncStatus).
//
// A two-peer handshake over any message transport:
//
//	// A asks: here is what I have.
//	send(protocol.EncodeSyncMessage(protocol.StartSync(a)))
//
//	// B, for each message it receives from A:
//	m, _, err := protocol.Read(msg)
//	if err != nil {
//		return err // not a message: drop the connection
//	}
//	if m.Type == protocol.MessageSync {
//		reply, err := protocol.HandleSync(b, m.Sync, peerA)
//		if errors.Is(err, protocol.ErrApply) {
//			log.Print(err) // y-protocols logs these and goes on
//		} else if err != nil {
//			return err
//		}
//		if reply != nil {
//			send(protocol.EncodeSyncMessage(reply)) // B's step 2, to A
//		}
//	}
//
// Example has this loop as a function that runs.
//
// Both sides send a step 1, so each ends up with what the other has; after
// that, Doc.OnUpdate gives each local change to send as EncodeUpdate.
// OnUpdate runs with the document's write lock held: stage the bytes there
// and send them from another goroutine (examples/peer-sync shows how), or a
// peer that applies to the same document from its callback deadlocks.
//
// # One message at a time
//
// Read decodes one transport message: a WebSocket message, an HTTP body, a
// data-channel message. y-websocket and Hocuspocus give every message its
// own frame, and a type this package does not know (an application's own
// extension) keeps the rest of the bytes as its payload; nothing is read
// past it. Over a byte stream, which has no message boundaries, frame each
// message with WriteRecord and read it back with ReadRecord.
//
// # Updates are V1
//
// Sync messages carry one V1 update (y-protocols applies them with
// Y.applyUpdate). Nothing checks that bytes handed to EncodeUpdate or
// EncodeSyncStep2 are one; ygo.ValidateUpdate does, for a caller that
// wants to.
//
// # Ownership
//
// Payloads returned by Read, ReadSync and the readers here are copies; the
// rest returned with them is a sub-slice of the input.
package protocol
