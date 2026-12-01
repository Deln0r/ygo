# Redis backplane for ygo

Redis-backed `backplane.Backplane`s, so several ygo servers behind a load
balancer converge on the same document. It is a **separate Go module**
(`github.com/Deln0r/ygo/server/backplane/redis`) so the ygo core stays
dependency-free; import it only if you want Redis clustering.

```go
import (
    "github.com/redis/go-redis/v9"
    "github.com/Deln0r/ygo/server"
    redisbp "github.com/Deln0r/ygo/server/backplane/redis"
)

rdb := redis.NewClient(&redis.Options{Addr: "redis.internal:6379"})
defer rdb.Close() // you own the client

bp, err := redisbp.NewStreams(rdb) // or redisbp.New(rdb) for Pub/Sub
if err != nil { /* ... */ }

srv := server.New(server.Options{
    Store:     sharedStore, // REQUIRED for multi-instance
    Backplane: bp,
})
// srv.Close closes bp, not rdb.
```

Every instance builds its own backplane (each gets its own identity, so it
never receives its own updates back) with the same prefix. Any
`redis.UniversalClient` works: a single node, Sentinel (`redis.NewFailoverClient`)
or Cluster (`redis.NewClusterClient`).

## Pick a transport

| | `New` (Pub/Sub) | `NewStreams` (Streams) |
|---|---|---|
| Delivery | at-most-once | at-least-once for what is still among a stream's last `WithMaxLen` entries (default 4,096) |
| Redis cost | nothing stored | one stream per document (and one for presence), expiring `WithKeyTTL` (default 10 min) after its last write |
| A lost connection | updates published meanwhile are lost (`Stats().Reconnects`, once per outage) | the reader resumes where it was; failed appends are retried until they succeed |
| A newly loaded document | gets updates from now on | also gets every retained update (its own instance's too), so a copy loaded while the Store missed an update still has it |

With Pub/Sub, a missed document update parks every later update from the
same client on that instance until the document is next loaded from the
Store; for a document that always has a client, that can be long. Use
Streams when that matters. Presence is best-effort either way (a missed
update heals on the client's next heartbeat, a missed removal when the
client times out).

## Delivery

- Each subscription has its own lane: a goroutine calls the handler one
  update at a time, so a slow document never holds another, and reading
  from Redis never waits for a handler.
- A lane that falls behind merges its queued document updates into one
  (`WithLaneCap`, default 256; V1 updates merge without loss, counted in
  `Coalesced`) and its queued presence updates per client, each client's
  latest state kept (`AwarenessMerged`). Both are routine on a busy
  document. `HardDrops` counts payloads that are not V1 updates and updates
  dropped because they could not be merged: alert on it.
- `Publish` queues the update (`WithPublishQueue`, default 8,192) and returns;
  a goroutine sends queued updates in batches of up to 256 a round trip.
  When the queue is full (Redis down or slow for that many updates)
  `Publish` returns `ErrQueueFull` at once (`PublishDrops`): the server
  publishes from its write path, which must not wait on Redis.
- A send Redis refuses (an error reply such as WRONGTYPE) is counted
  (`PublishErrors`), logged and dropped; the updates after it go on. A send
  that fails on the network or on a transient reply (LOADING, READONLY during
  a failover...) is dropped by Pub/Sub and retried by Streams, in order, until
  it succeeds or the backplane closes.
- Pub/Sub reads its connection without a deadline (one that falls inside a
  message would leave half of it on the connection), pings it when idle,
  and replaces a connection that has delivered nothing for 35 seconds (a
  half-open TCP connection never errors). A replacement is used only once
  Redis has confirmed every subscription on it; a `Subscribe` while the
  connection is failing waits for the replacement.
- Updates of one kind arrive in publish order. Streams keeps document updates
  and presence in separate streams, so their relative order may differ.
- Streams reads each instance's documents with `WithReaders` goroutines
  (default 4), each holding a connection while it waits up to `WithReadBlock`
  (default and maximum 250 ms). One read names up to 512 stream keys (256
  documents); a reader with more reads the others without waiting, so
  updates to them can take up to `WithReadBlock` to arrive. Add readers for
  many documents per instance.
- Presence entries older than 30 seconds by Redis's clock (the instance's
  clock is measured against Redis's) are skipped, so a reconnect does not
  bring back users who have left.
- Each instance numbers its entries per stream when `Publish` takes them. A
  reader that finds numbers missing (refused on a full queue, trimmed or
  expired before it read them) counts them in `Gaps` and logs it, when a
  later entry of that instance arrives. The updates are in the shared Store;
  the document gets them back when it is next loaded.
- An entry is appended by a script that also renews the key's expiry, only
  when the append succeeded, so a key that holds something else keeps its
  own expiry.

## Moving between transports

`NewBoth` publishes and subscribes on both. Move every instance to `NewBoth`,
then every instance to the target; an instance on Pub/Sub only and one on
Streams only do not see each other. Use the same `WithPrefix` on all three
(it is the channel prefix of Pub/Sub and the hash tag of Streams).

## Keys and Cluster

- Pub/Sub channels: `<prefix><doc>` (default prefix `ygo:bp:`), the document
  name base64url-encoded.
- Streams keys: `{<prefix>}d:<doc>` for document updates and
  `{<prefix>}a:<doc>` for presence (default prefix `ygo:bps`). The braces make
  the prefix every key's hash tag: on a Redis Cluster all of them are on one
  shard, which lets one read name many streams.
- A Cluster client must read from primaries: one with `ReadOnly`,
  `RouteByLatency` or `RouteRandomly` is refused, since replicas return stale
  streams. A Ring client works for Streams, not for Pub/Sub (it subscribes
  on one shard and publishes on another).
- Writes Redis acknowledged can be lost in a failover, as with any Redis
  replication; Streams then behaves as after a gap.

## Options

`WithPrefix`, `WithLogger` (default `slog.Default()`), `WithLaneCap`,
`WithPublishQueue`, `WithSubscribeTimeout` (default 5 s; the server
subscribes while it holds its document registry, so a slow Redis delays
opening other documents for up to this long); Streams: `WithMaxLen`,
`WithAwarenessMaxLen` (default 64), `WithKeyTTL`, `WithReaders`,
`WithReadBlock`. `Stats()` returns the counters.

## Testing

`go test ./...` runs against an in-process Redis (miniredis). With
`YGO_REDIS_ADDR` set to a real Redis 7 it also runs the tests that need one:
connections killed by `CLIENT KILL` while updates flow, WRONGTYPE keys, gaps.
Single-node Redis only: Sentinel and Cluster are not tested beyond refusing
replica reads.
