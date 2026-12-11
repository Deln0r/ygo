package gomobile

import (
	"encoding/json"
	"strconv"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
)

// PresenceListener receives the room's presence (awareness) snapshot
// whenever any peer's ephemeral state changes — a cursor moves, a user
// joins, or a user leaves. statesJSON is a JSON object mapping each
// online peer's clientID (as a decimal string) to that peer's raw
// state JSON:
//
//	{"42":{"name":"ian","cursor":"BASE64..."},"77":{"name":"sam"}}
//
// Render every collaborator's cursor and identity from it. Your own
// entry is included; filter it with Client.ClientID64() (Go:
// ClientID) if you only want peers. Called from a background goroutine; dispatch to the main
// thread before touching UI and do not call back into the client
// synchronously.
type PresenceListener interface {
	OnPresenceChange(statesJSON []byte)
}

// ObservePresence registers a listener fired whenever the room's
// presence changes — a peer's cursor or identity updates, or a peer
// joins or leaves. It delivers the full current snapshot each time,
// ready to render. Replaces any previously registered presence
// listener. May be called before or after Connect; pass nil to stop
// observing.
//
// Publish your own presence with SetAwarenessState, typically a small
// JSON object carrying your name and an encoded cursor:
//
//	cur, _ := text.EncodeCursor(index, 0)
//	state, _ := json.Marshal(map[string]any{
//	    "name":   "ian",
//	    "cursor": base64.StdEncoding.EncodeToString(cur),
//	})
//	client.SetAwarenessState(state)
//
// A peer reading that entry decodes the cursor bytes and calls
// text.ResolveCursor to map it to its own local index.
func (c *Client) ObservePresence(l PresenceListener) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelPresence != nil {
		c.cancelPresence()
		c.cancelPresence = nil
	}
	c.presence = l
	if l != nil && c.inner != nil {
		c.cancelPresence = c.startPresence(c.inner, l)
	}
}

// PresenceStates returns the current presence snapshot — the same JSON
// shape ObservePresence delivers — or "{}" when not connected. Use it
// for the initial render before the first change arrives.
func (c *Client) PresenceStates() []byte {
	c.mu.Lock()
	inner := c.inner
	c.mu.Unlock()
	if inner == nil {
		return []byte("{}")
	}
	return presenceSnapshot(inner.Awareness())
}

// ClientID returns the key of this client's own entry in the presence
// snapshot, the ID its presence was created with. Use it to skip
// yourself when rendering peer cursors. It differs from Doc.ClientID
// once the document has taken a new ID (Doc.ClientID); before Connect
// it is the document's. Swift and Kotlin call ClientID64.
func (c *Client) ClientID() uint64 {
	c.mu.Lock()
	inner := c.inner
	c.mu.Unlock()
	if inner != nil {
		return inner.Awareness().ClientID()
	}
	return c.d.inner.ClientID()
}

// ClientID64 is ClientID for Swift and Kotlin: the same ID as an int64,
// or -1 for an ID above 2^63-1 (only a document made by the Go-only
// NewDocWithClientID has one). The client's own key in the presence
// snapshot is this ID in decimal; for -1 it is ClientID in decimal.
func (c *Client) ClientID64() int64 { return clientID64(c.ClientID()) }

// startPresence subscribes pl to inner's awareness change feed and
// returns the unsubscribe func. The caller holds c.mu.
func (c *Client) startPresence(inner *client.Client, pl PresenceListener) func() {
	aw := inner.Awareness()
	return aw.OnChange(func(ygo.AwarenessSummary, any) {
		pl.OnPresenceChange(presenceSnapshot(aw))
	})
}

// presenceSnapshot renders the awareness state map as a JSON object
// keyed by clientID string, each value the peer's raw state JSON.
// Only online peers appear (a removed peer drops out, so the listener
// sees it leave).
func presenceSnapshot(aw *ygo.Awareness) []byte {
	states := aw.States()
	out := make(map[string]json.RawMessage, len(states))
	for id, st := range states {
		out[strconv.FormatUint(id, 10)] = json.RawMessage(st)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return []byte("{}")
	}
	return b
}
