package redis

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	ygo "github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/client"
	"github.com/Deln0r/ygo/internal/memstore"
	"github.com/Deln0r/ygo/server"
)

// TestE2E_ServersConverge: two ygo servers, each with its own backplane on
// one Redis and a shared Store, a client on each: an edit and a presence
// state on one reach the other, for each transport.
func TestE2E_ServersConverge(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			ra, _ := newClient(t, m)
			rb, _ := newClient(t, m)
			bpA, err := tr.mk(ra)
			if err != nil {
				t.Fatal(err)
			}
			bpB, err := tr.mk(rb)
			if err != nil {
				t.Fatal(err)
			}
			store := memstore.New()
			srvA := server.New(server.Options{OriginPatterns: []string{"*"}, Backplane: bpA, Store: store})
			srvB := server.New(server.Options{OriginPatterns: []string{"*"}, Backplane: bpB, Store: store})
			httpA := httptest.NewServer(srvA.Handler())
			httpB := httptest.NewServer(srvB.Handler())
			t.Cleanup(func() { httpA.Close(); _ = srvA.Close(context.Background()) })
			t.Cleanup(func() { httpB.Close(); _ = srvB.Close(context.Background()) })

			docA, docB := ygo.NewDoc(), ygo.NewDoc()
			c1, err := client.New(client.Options{URL: "ws" + strings.TrimPrefix(httpA.URL, "http"), DocName: "shared", Doc: docA})
			if err != nil {
				t.Fatal(err)
			}
			c2, err := client.New(client.Options{URL: "ws" + strings.TrimPrefix(httpB.URL, "http"), DocName: "shared", Doc: docB})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := c1.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			defer c1.Close()
			if err := c2.Connect(ctx); err != nil {
				t.Fatal(err)
			}
			defer c2.Close()
			waitUntil(t, "both synced", func() bool { return c1.Synced() && c2.Synced() })

			txn := docA.WriteTxn()
			ygo.MapIn(txn, "m").Set(txn, "k", "v")
			txn.Commit()
			c1.SetAwarenessState([]byte(`{"name":"one"}`))

			waitUntil(t, "the edit on the other server's client", func() bool {
				tx := docB.WriteTxn()
				defer tx.Commit()
				return ygo.MapIn(tx, "m").Get("k") == "v"
			})
			id := docA.ClientID()
			waitUntil(t, "the presence on the other server's client", func() bool {
				return string(c2.Awareness().States()[id]) == `{"name":"one"}`
			})
		})
	}
}
