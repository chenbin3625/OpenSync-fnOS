package mega

import (
	"context"
	"net/http"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	mega "github.com/t3rm1n4l/go-mega"
)

func TestMegaFailedLoginDoesNotInsertPacerAndShutdownEvicts(t *testing.T) {
	// Reset global maps safely for this test.
	megaCacheMu.Lock()
	clear(megaCache)
	clear(megaPacers)
	clear(megaInflight)
	clear(megaRefs)
	clear(megaClients)
	megaCacheMu.Unlock()

	// Invalid master key fails before login completes and must not pollute megaPacers.
	m := configmap.Simple{
		"user":       "u@example.com",
		"session_id": "sid",
		"master_key": "!!!not-base64!!!",
	}
	if _, err := NewFs(context.Background(), "m", "", m); err == nil {
		t.Fatal("expected error for invalid master_key")
	}
	megaCacheMu.Lock()
	pacerCount := len(megaPacers)
	cacheCount := len(megaCache)
	megaCacheMu.Unlock()
	if pacerCount != 0 || cacheCount != 0 {
		t.Fatalf("failed NewFs polluted cache: pacers=%d cache=%d", pacerCount, cacheCount)
	}

	// Verify Shutdown decrements refcount and evicts cache/pacer entries cleanly on last close.
	key := megaCacheKey{user: "u@example.com", auth: "a"}
	srv := mega.New()
	p := fs.NewPacer(context.Background(), nil)
	hc := &http.Client{}
	megaCacheMu.Lock()
	megaCache[key] = srv
	megaPacers[key] = p
	megaClients[srv] = hc
	megaRefs[srv] = 2
	megaCacheMu.Unlock()

	f1 := &Fs{srv: srv, pacer: p}
	f2 := &Fs{srv: srv, pacer: p}
	if err := f1.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	megaCacheMu.Lock()
	stillPresent := megaCache[key] == srv && megaPacers[key] == p && megaRefs[srv] == 1
	megaCacheMu.Unlock()
	if !stillPresent {
		t.Fatal("first Shutdown evicted shared client while another Fs still held a reference")
	}
	if err := f2.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	megaCacheMu.Lock()
	evicted := len(megaCache) == 0 && len(megaPacers) == 0 && len(megaRefs) == 0 && len(megaClients) == 0
	megaCacheMu.Unlock()
	if !evicted {
		t.Fatal("final Shutdown did not evict cache entries")
	}
}
