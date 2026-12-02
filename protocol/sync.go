package protocol

import (
	"fmt"

	"github.com/Deln0r/ygo"
)

// StartSync is the step 1 a peer opens a sync with: d's state vector, the
// sync message alone (EncodeSyncMessage puts it in the y-websocket
// envelope).
func StartSync(d *ygo.Doc) []byte { return EncodeSyncStep1(ygo.EncodeStateVector(d)) }

// HandleSync answers or applies one sync message on d, as y-protocols'
// readSyncMessage:
//
//   - a step 1 is answered with a step 2 (the reply, to send back) holding
//     what the sender lacks, including the updates d holds pending, as
//     Y.encodeStateAsUpdate;
//   - a step 2 or an update is applied with origin (Doc.OnUpdate observers
//     see it); there is no reply.
//
// A step 1 without a state vector, or with one that does not decode, is
// refused with ErrMalformed (y-protocols throws on it). An update that does
// not apply is returned as ErrApply wrapping the apply error; y-protocols
// logs those and goes on, and a caller that wants to do the same checks
// errors.Is(err, ErrApply). A panic in an observer is the observer's, not
// an error here.
//
// Access control is the caller's: a read-only peer answers step 1 and does
// not call HandleSync for a step 2 or an update.
func HandleSync(d *ygo.Doc, m SyncMessage, origin any) (reply []byte, err error) {
	switch m.Type {
	case SyncStep1:
		if len(m.Payload) == 0 {
			return nil, fmt.Errorf("%w: step 1 without a state vector", ErrMalformed)
		}
		diff, err := ygo.EncodeDiff(d, m.Payload)
		if err != nil {
			return nil, fmt.Errorf("%w: step 1 state vector: %v", ErrMalformed, err)
		}
		return EncodeSyncStep2(diff), nil
	case SyncStep2, SyncUpdate:
		if err := ygo.ApplyUpdateWithOrigin(d, m.Payload, origin); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrApply, err)
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: unknown sync type %d", ErrMalformed, m.Type)
	}
}
