package quark

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

func TestUCFreshMetadataEnumeratesFromConfiguredRoot(t *testing.T) {
	srv := newTestQuarkServer(t)
	root := srv.addDir(RootFID, "uc-root")
	oldBranch := srv.addDir(root, "branch")
	oldDir := srv.addDir(oldBranch, "docs")
	oldFile := srv.addFile(oldDir, "report.txt", []byte("old"), 0)
	oldMoveFile := srv.addFile(oldDir, "move.txt", []byte("old"), 0)
	oldPutFile := srv.addFile(oldDir, "overwrite.txt", []byte("old"), 0)
	const target = "branch/docs/report.txt"
	client := srv.newClient(func(cfg *Config) {
		cfg.Provider = ProviderUC
		cfg.RootFolderID = root
	})
	observed, err := client.Stat(t.Context(), target)
	if err != nil || observed.RemoteID != oldFile {
		t.Fatalf("cache original UC entry = %+v, %v", observed, err)
	}

	srv.mu.Lock()
	srv.files[oldBranch].Name = "archived"
	srv.mu.Unlock()
	newBranch := srv.addDir(root, "branch")
	newDir := srv.addDir(newBranch, "docs")
	newFile := srv.addFile(newDir, "report.txt", []byte("new"), 0)
	newMoveFile := srv.addFile(newDir, "move.txt", []byte("new"), 0)
	newPutFile := srv.addFile(newDir, "overwrite.txt", []byte("new"), 0)
	fresh := provider.WithDirectorySnapshot(provider.WithFreshMetadata(t.Context()))
	entry, err := client.Stat(fresh, target)
	if err != nil || entry.ParentID != newDir || entry.RemoteID != newFile {
		t.Errorf("fresh UC entry = %+v, %v, want %s under %s", entry, err, newFile, newDir)
	}
	if err := client.DeleteIfUnchanged(fresh, target, observed); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Errorf("conditional delete after UC parent replacement = %v", err)
	}
	if srv.pathInfoCalls.Load() != 0 || srv.deleteCalls.Load() != 0 {
		t.Errorf("UC performed %d path lookups or %d deletes", srv.pathInfoCalls.Load(), srv.deleteCalls.Load())
	}
	if err := client.Move(fresh, "branch/docs/move.txt", "branch/docs/renamed.txt"); err != nil {
		t.Errorf("move current UC file = %v", err)
	}
	content := []byte("replacement")
	put, err := client.Put(fresh, "branch/docs/overwrite.txt", bytes.NewReader(content), int64(len(content)), time.Now())
	if err != nil || put.ParentID != newDir || put.RemoteID == "" || put.RemoteID == newPutFile {
		t.Errorf("overwrite current UC file = %+v, %v, want a replacement under %s", put, err, newDir)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	for fid, name := range map[string]string{oldFile: "report.txt", oldMoveFile: "move.txt", oldPutFile: "overwrite.txt"} {
		if node := srv.files[fid]; node == nil || node.Name != name || node.ParentFID != oldDir {
			t.Errorf("archived UC entry %s changed: %+v", name, node)
		}
	}
	if node := srv.files[newMoveFile]; node == nil || node.Name != "renamed.txt" || node.ParentFID != newDir {
		t.Errorf("current UC entry was not renamed: %+v", node)
	}
	if srv.files[newPutFile] != nil || !bytes.Equal(srv.contents[put.RemoteID], content) {
		t.Error("current UC entry was not replaced")
	}
}

func TestUCListPreservesRetryAfterAndRecordsOneLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP", http.StatusTooManyRequests, "slow down"},
		{"business", http.StatusOK, `{"status":200,"code":31023,"message":"请求过于频繁"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/1/clouddrive/file/sort" || r.URL.Query().Get("pr") != "UCBrowser" {
					t.Errorf("unexpected UC listing request: %s", r.URL)
				}
				w.Header().Set("Retry-After", "37")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			pacer := provider.NewAdaptivePacer(8, 4)
			client, err := NewClient(Config{
				Provider: ProviderUC, BaseURL: srv.URL, Cookie: "__puus=test", Pacer: pacer,
				Backoff: &BackoffConfig{MaxRetries: 0},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err = client.List(ctx, "")
			var limited *provider.RateLimitError
			if !errors.As(err, &limited) || limited.RetryAfter < 37*time.Second {
				t.Errorf("UC listing = %v, want at least 37-second Retry-After", err)
			}
			if pacer.CurrentQPS() != 4 || pacer.ConsecutiveRateLimits() != 1 {
				t.Errorf("pacer QPS=%v, limits=%d, want 4 and 1", pacer.CurrentQPS(), pacer.ConsecutiveRateLimits())
			}
		})
	}
}

func TestUCRateLimitReturnsLongRetryAfterWithoutBlocking(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "60")
		_, _ = io.WriteString(w, `{"status":200,"code":31023,"message":"请求过于频繁"}`)
	}))
	defer srv.Close()

	pacer := provider.NewAdaptivePacer(8, 4)
	client, err := NewClient(Config{
		Provider: ProviderUC, BaseURL: srv.URL, Cookie: "__puus=test", Pacer: pacer,
		Backoff: &BackoffConfig{Initial: time.Second, Max: time.Minute, MaxRetries: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	start := time.Now()
	_, err = client.List(t.Context(), "")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("UC rate limit blocked for %v instead of returning the hint", elapsed)
	}
	var limited *provider.RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter < 60*time.Second {
		t.Fatalf("UC listing = %v, want the 60-second Retry-After", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("UC sent %d requests, want 1", got)
	}
}
