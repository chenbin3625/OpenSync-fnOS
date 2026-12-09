package quark

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// cancelAfterRenameTransport cancels the request context once the second rename
// response has been fully received, simulating a shutdown right after publication.
type cancelAfterRenameTransport struct {
	base    http.RoundTripper
	cancel  context.CancelFunc
	mu      sync.Mutex
	renames int
}

func (t *cancelAfterRenameTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil && req.URL.Path == "/1/clouddrive/file/rename" {
		t.mu.Lock()
		t.renames++
		shouldCancel := t.renames == 2
		t.mu.Unlock()
		if shouldCancel {
			t.cancel()
		}
	}
	return resp, err
}

func TestFinalizeOverwriteSwapDeletesStagedOriginalAfterCancel(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/1/clouddrive/file/rename":
			_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{}}`))
		case "/1/clouddrive/file/delete":
			deleted.Store(true)
			_, _ = w.Write([]byte(`{"status":200,"code":0,"data":{"finish":true}}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := NewClient(Config{
		Provider: ProviderQuark,
		BaseURL:  server.URL,
		Cookie:   "k=v",
		HTTPClient: &http.Client{Transport: &cancelAfterRenameTransport{
			base:   http.DefaultTransport,
			cancel: cancel,
		}},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := client.finalizeOverwriteSwap(ctx, "parent-fid", "dir/target.jpg", "target.jpg", "upload-temp", "old-fid", "new-fid", true); err != nil {
		t.Fatalf("finalizeOverwriteSwap after cancel: %v", err)
	}
	if !deleted.Load() {
		t.Fatal("staged original was not deleted after the run context was cancelled")
	}
}
