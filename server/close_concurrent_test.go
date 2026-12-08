package server_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Deln0r/ygo/internal/memstore"
	"github.com/Deln0r/ygo/server"
	"github.com/Deln0r/ygo/server/backplane"
)

// TestClose_Concurrent: Close calls that overlap, with every loop Close
// stops running (versioning, the awareness and idle sweeps) and a
// Backplane, all return without a panic (a stop channel closed twice),
// also beside CloseDocument; and a later Close still returns.
func TestClose_Concurrent(t *testing.T) {
	for round := 0; round < 20; round++ {
		store, err := memstore.Open(filepath.Join(t.TempDir(), "rooms.db"))
		if err != nil {
			t.Fatal(err)
		}
		hub := backplane.NewMemory()
		srv := server.New(server.Options{
			Store:            store,
			Backplane:        hub.Conn(),
			VersionInterval:  time.Hour,
			AwarenessTimeout: time.Hour,
			DocIdleTimeout:   time.Hour,
		})
		d, err := srv.OpenDocument(context.Background(), "doc")
		if err != nil {
			t.Fatal(err)
		}
		d.Close()
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = srv.Close(context.Background())
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = srv.CloseDocument(context.Background(), "doc", true)
		}()
		wg.Wait()
		if err := srv.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = hub.Close()
		_ = store.Close()
	}
}
