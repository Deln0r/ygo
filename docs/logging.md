# Server and client logging

The server writes its log lines to `server.Options.Logger`, a `*slog.Logger`. The client writes to `client.Options.Logger` the errors it would hand to `OnError` when `OnError` is nil. A nil Logger uses `slog.Default()`, read when each line is written, so a `slog.SetDefault` after `server.New` applies (except to the one line `New` itself may write, about versioning). With an untouched default, slog writes through the standard `log` package with a level prefix (`2026/12/01 10:00:00 WARN backplane publish failed doc=notes kind=0 err=...`).

The messages and attribute keys below are stable: alert on them.

## Attributes

| Key | Value |
|---|---|
| `doc` | The document name. A name longer than 256 bytes is cut on a character boundary and ends with `... (<n> bytes)`. |
| `conn` | The connection id the server gives `OnConnect` and `OnDisconnect` (`ws-<n>`); a Hocuspocus socket's own lines use its id (`hp-<n>`). |
| `socket` | On a Hocuspocus document's lines, the id of the socket it shares (`hp-<n>`). |
| `transport` | `ws` (y-websocket), `hocuspocus`, or `http` (`HTTPSyncHandler`). |
| `cause` | Why a connection was closed or refused. |
| `err` | The error text, cut to 1,024 bytes; a document name in it is cut as `doc` is. |
| `kind` | The backplane payload kind: 0 document, 1 presence. |
| `suppressed` | On a limited line: how many lines of that event were skipped since the previous one. |

## Never logged

Server lines: tokens, request headers, query strings, Origin values, update and presence bytes, and the text of authentication and `OnConnect` refusals (it may echo a token). The text of Store, `OnLoadDocument` and Backplane errors is logged as returned, bounded as above.

Client lines: the client's URLs appear without user information and query (`?(query removed)`). The text of errors from the application's own token function is logged as returned.

A malformed `OriginPatterns` entry never matches. The server says so once, at `New` (`OriginPatterns entry is malformed and never matches`, Warn, with `pattern`); coder/websocket also writes a line through the standard `log` package at every handshake it checks against that entry, which `Options.Logger` does not receive.

## Limited lines

A line a client or an outage can repeat once per update or per request is written at most once a second per event (per event, not per document: document names are chosen by clients). The next line after a quiet second carries `suppressed`. Lines skipped after the last failure are not reported. Events are limited separately.

## Server lines

| Message | Level | Attributes | When |
|---|---|---|---|
| `update not stored` | Error, limited | doc, err | `Store.StoreUpdate` failed. The update is applied and sent to peers. |
| `document not stored whole` | Error, limited | doc, err | After a failed `StoreUpdate` the Store lacks something the document holds; the next server write, and a connection's update once a second, store the whole document. That store failed too. |
| `auto-flush failed` | Error, limited | doc, err | The `FlushEvery` compaction failed; it backs off. |
| `flush failed` | Warn, limited | doc, err, `when` (`idle`, `unload`, `close`) | A flush when a document goes idle, is unloaded, or the server closes. The update log is intact. An incomplete log (an update whose dependency is not stored yet) is not a failure. Since 1.68.0 a Store whose `Flush` panics there is logged here too (`Store.Flush panicked: ...`), and the goroutine that flushed goes on; `Shutdown` reports these failures as `ErrFlushFailed`. |
| `document load failed` | Error, limited | doc, transport, err | The Backplane subscription, the Store load or `OnLoadDocument` failed, a timeout inside them included (HTTP answers 503 "the document load timed out"). Not logged for a refusal at a limit, a document or server closing, or a request that ended. |
| `seed failed` | Warn, limited | doc, err | `OnSeed` returned an error or panicked, or one of its seeds did not decode or apply (the others still apply). The document goes on unseeded. |
| `panic applying a seed` | Error, limited | doc, panic | `OnServerWrite`, `OnChange`, the Store or the Backplane panicked during a seed's server write, or the Store's `Flush` did when the seeds let the document go (its last hold once its clients left). The seed runs on a goroutine of its own, so the panic is logged instead of ending the process; what the write committed stays, and the next seed goes on. |
| `auto-version failed` | Error, one line per sweep | doc (the first), `failed` (count), err (the first) | `persist.SaveVersion` failed. An incomplete log (a dependency not stored yet) is retried without a line. |
| `version prune failed` | Warn, one line per sweep | doc, `failed`, err | |
| `VersionInterval set but the Store keeps no versions (persist.VersionedStore); auto-versioning disabled` | Warn | | At `New`. |
| `backplane publish failed` | Warn, limited | doc, kind, err | `Backplane.Publish` failed. |
| `panic sending on an own change` | Error, limited | doc, panic | The Store, the Backplane, `OnChange` or `OnChangeFrom` panicked for a change this instance made itself after a Backplane message (a format cleanup). It runs on a goroutine of the document's own, so the panic is logged instead of ending the process. |
| `own changes dropped` | Warn, limited | doc, `dropped` (count) | More than 1,024 such changes waited for the Store, the Backplane or a hook; those past it were not stored, published or reported. |
| `backplane update not applied` | Warn, limited | doc, err | A document update from another instance did not apply. |
| `backplane presence not applied` | Warn, limited | doc, err | |
| `backplane message of unknown kind` | Warn, limited | doc, kind | Instances of different versions. |
| `connection closed: too slow` | Warn, limited per cause | doc, conn, transport, cause (`send queue full`, `send queue stalled`) | The client fell behind its send queue (`MaxSendQueue`, `MaxSendQueueBytes`, `WriteTimeout`). On a Hocuspocus socket, no doc. |
| `refused at a limit` | Warn, limited per cause | transport, cause (`server-conns`, `server-docs`, `doc-conns`), doc when known | `MaxConns`, `MaxDocs`, `MaxConnsPerDoc`. |
| `connection opened` | Debug | doc, conn, transport, socket on Hocuspocus | `OnConnect` accepted (or there is none). Per document on a Hocuspocus socket. |
| `connection closed` | Debug | doc, conn, transport, socket on Hocuspocus, cause, `duration` | The end of a connection `connection opened` logged. |
| `connection closed` | Debug | conn, transport, cause | The server closed a Hocuspocus socket (an invalid frame, a timeout, a pending limit, a failed admission, `CloseDocument`); its documents' lines then say `closed by the server`. |
| `connection closed: write failed` | Debug | doc, conn, transport, err | A write to the client failed or timed out; any abrupt disconnect causes it. The connection's `connection closed` then says `write failed` too, whichever side noticed first. |
| `connection closed: frame not handled` | Debug | doc, conn, transport, err | A y-websocket frame that did not decode or apply. |
| `connection closed: Hocuspocus client on the y-websocket endpoint` | Debug | doc, conn, transport | |
| `document reset: frame not handled` | Debug | doc, conn, transport, err | A Hocuspocus document's frame failed; that document is reset, the socket stays. |
| `update not applied` | Debug | doc, conn, transport, err | A Hocuspocus update that failed to apply; it is acknowledged, as Hocuspocus does. |
| `refused: not authorized` | Debug | doc, transport, conn when one exists, socket on Hocuspocus | `OnConnect`, `OnAuthenticate`, `OnAuthenticateRequest`, `OnHTTPRequest` or `ReadOnly` (for an HTTP write) refused. |
| `refused at the handshake` | Debug | transport, cause (`not a WebSocket handshake`, `origin`, `handshake failed`, `request body`) | From the request, not the error's text: no `Connection: upgrade` and `Upgrade: websocket`, then an Origin that fails the server's own check (the host, or `OriginPatterns`), then anything else (version, key). |
| `OriginPatterns entry is malformed and never matches` | Warn | `pattern`, err | At `New`, once per entry. |

No line is written while the server holds its document registry: a Handler may call back into the server (`Stats`, say).

A panic in an adopter's hook reaches net/http, which logs it to `http.Server.ErrorLog`; set `ErrorLog: slog.NewLogLogger(handler, slog.LevelError)` to route it to the same handler.

## Client lines

Without `OnError`, `client.Options.Logger` gets `client error` with doc and err: at Warn for a local persistence error (loading or storing), a refused update (`ErrUpdateRefused`) and a failed token refresh the server asked for; at Debug for whatever ends a connection attempt or a session, which repeats on every retry: dial errors, a refused token or a failed token function at connect, a dropped connection, a sync frame that does not apply. `err` is cut to 1,024 bytes. The user information and query of the configured URL are removed from it, whole and piece by piece (a parse error can quote a password as a port), and every URL in it is written without user information or query (one that does not parse, as `<scheme>://(url)`). Text the server chose (a permission-denied reason) is logged as received.

## Webhook lines

Package `server/webhook` writes to `webhook.Config.Logger` (nil: `slog.Default()`), each line at most once a second with `suppressed`.

| Message | Level | Attributes | When |
|---|---|---|---|
| `webhook request failed` | Warn | event, doc, attempts, status or err | A request failed and will not be sent again: an answer other than 2xx, 429 or 5xx, the retries spent, or `Close` before a retry. Since 1.67.0 err names the kind of failure only (`request timed out`, `request cancelled`, `connection refused`, `connection closed`, `host not found`, `name resolution failed`, `TLS handshake failed`, `too many redirects`, `reading the answer failed`, `request failed`), never the error's own text, which can quote the receiver URL with its credentials. An answer that is not JSON is reported as such, without the decoder's text, which quotes the answer. Errors of the application's own callbacks (`Transformer`, `ToYdoc`) and of converting a create answer (`webhook create answer not seeded`) are logged as they are: their text is the application's or the answer's. |
| `webhook request not written` | Error | event, doc, err | The body could not be written: the document's conversion failed (a root that is not XML, a BigInt) or the `Transformer` returned an error. |
| `webhook context not written` | Warn | event, doc | A connection's context does not marshal to JSON; `{}` is sent. |
| `webhook refused a connection` | Info | event, doc, err | The connect request failed or was answered other than 2xx, or its JSON answer did not parse. |
| `webhook create answer not seeded` | Warn | event, doc, field, err | A field of the create answer did not convert (ProseMirror JSON the schema refuses, or `ToYdoc`'s error); it and the fields after it are not seeded, the ones before it are. A failed create request is `webhook request failed`. |
