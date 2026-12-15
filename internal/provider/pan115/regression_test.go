package pan115

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// Item 1: Overwrite Put must never delete existing before upload completes, and
// must atomically swap via staging + backup with rollback on swap failure.
func TestPutOverwritePreservesExistingOnUploadFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("OSSPutFailure", func(t *testing.T) {
		srv := newMock115Server(t)
		dirID := srv.seedDir("0", "docs")
		orig := srv.seedFile(dirID, "note.txt", []byte("original-data"))

		var sawStagingInit atomic.Bool
		baseRT := srv.srv.Client().Transport
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathUploadInit {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						vals, _ := url.ParseQuery(string(body))
						if fn := vals.Get("file_name"); strings.HasPrefix(fn, ".opensync.tmp.") && strings.HasSuffix(fn, ".note.txt") {
							sawStagingInit.Store(true)
						}
					}
					if strings.HasPrefix(r.URL.Path, "/oss/") && r.Method == http.MethodPut {
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Header:     http.Header{"Content-Type": {"application/xml"}},
							Body:       io.NopCloser(strings.NewReader(`<Error><Code>InvalidDigest</Code><Message>injected OSS failure</Message></Error>`)),
						}, nil
					}
					return baseRT.RoundTrip(r)
				}),
			}
		})

		_, err := c.Put(ctx, "docs/note.txt", bytes.NewReader([]byte("replacement")), 11, time.Now())
		if err == nil {
			t.Fatal("expected Put to fail when OSS PUT fails")
		}
		if !sawStagingInit.Load() {
			t.Fatal("expected overwrite Put to initialize upload with a unique staging filename")
		}
		srv.mu.Lock()
		delCalls := srv.deleteCalls
		node := srv.nodes[orig.FID]
		srv.mu.Unlock()
		if delCalls != 0 {
			t.Fatalf("existing file must not be deleted before upload succeeds: deleteCalls=%d", delCalls)
		}
		if node == nil || node.Name != "note.txt" || string(node.Data) != "original-data" {
			t.Fatalf("original file was lost or altered: %+v", node)
		}
	})

	t.Run("UploadInitFailure", func(t *testing.T) {
		srv := newMock115Server(t)
		dirID := srv.seedDir("0", "docs")
		orig := srv.seedFile(dirID, "note.txt", []byte("original-data"))

		baseRT := srv.srv.Client().Transport
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathUploadInit {
						return makeJSONResponse(http.StatusOK, `{"state":false,"code":50099,"message":"injected init failure"}`), nil
					}
					return baseRT.RoundTrip(r)
				}),
			}
		})

		if _, err := c.Put(ctx, "docs/note.txt", bytes.NewReader([]byte("replacement")), 11, time.Now()); err == nil {
			t.Fatal("expected Put to fail on upload init error")
		}
		srv.mu.Lock()
		delCalls := srv.deleteCalls
		node := srv.nodes[orig.FID]
		srv.mu.Unlock()
		if delCalls != 0 {
			t.Fatalf("expected 0 deletes on init failure, got %d", delCalls)
		}
		if node == nil || node.Name != "note.txt" || string(node.Data) != "original-data" {
			t.Fatalf("original file corrupted after init failure: %+v", node)
		}
	})
}

func TestPutOverwriteSwapRollbackAndFastPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("RollbackWhenFinalStagingRenameFails", func(t *testing.T) {
		srv := newMock115Server(t)
		dirID := srv.seedDir("0", "docs")
		orig := srv.seedFile(dirID, "report.txt", []byte("v1-keep"))

		var (
			sawBackupRename atomic.Bool
			failedFinal     atomic.Bool
		)
		baseRT := srv.srv.Client().Transport
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathFileUpdate {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						vals, _ := url.ParseQuery(string(body))
						fid := vals.Get("file_id")
						newName := vals.Get("file_name")
						if fid == orig.FID && strings.HasPrefix(newName, ".opensync.tmp.swap.pan115.") {
							sawBackupRename.Store(true)
						}
						if fid != orig.FID && newName == "report.txt" && failedFinal.CompareAndSwap(false, true) {
							return makeJSONResponse(http.StatusOK, `{"state":false,"code":50011,"message":"injected final rename failure"}`), nil
						}
					}
					return baseRT.RoundTrip(r)
				}),
			}
		})

		if _, err := c.Put(ctx, "docs/report.txt", bytes.NewReader([]byte("v2-new")), 6, time.Now()); err == nil {
			t.Fatal("expected Put to fail when final staging rename fails")
		}
		if !sawBackupRename.Load() {
			t.Fatal("expected existing file to be renamed to .opensync.tmp.swap.pan115.* backup")
		}
		if !failedFinal.Load() {
			t.Fatal("expected injected final rename failure to trigger")
		}

		entries, err := c.List(provider.WithFreshMetadata(ctx), "docs")
		if err != nil {
			t.Fatalf("List docs after rollback: %v", err)
		}
		if len(entries) != 1 || entries[0].Name != "report.txt" || entries[0].RemoteID != orig.FID {
			t.Fatalf("expected rolled-back original file only, got %+v", entries)
		}
		rc, err := c.Open(ctx, "docs/report.txt", 0)
		if err != nil {
			t.Fatalf("Open rolled-back file: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "v1-keep" {
			t.Fatalf("rolled-back content = %q, want v1-keep", string(got))
		}
	})

	t.Run("RapidUploadOverwriteSwap", func(t *testing.T) {
		srv := newMock115Server(t)
		dirID := srv.seedDir("0", "docs")
		orig := srv.seedFile(dirID, "rapid.bin", []byte("old-rapid"))
		newPayload := []byte("new-rapid-content")
		sum := sha1.Sum(newPayload)
		srv.rapidCatalog[strings.ToUpper(hex.EncodeToString(sum[:]))] = newPayload

		c := srv.newClient(t)
		entry, err := c.Put(ctx, "docs/rapid.bin", bytes.NewReader(newPayload), int64(len(newPayload)), time.Now())
		if err != nil {
			t.Fatalf("rapid overwrite Put failed: %v", err)
		}
		if entry.RemoteID == orig.FID || entry.Size != int64(len(newPayload)) {
			t.Fatalf("unexpected rapid overwrite entry: %+v (old=%s)", entry, orig.FID)
		}
		entries, err := c.List(provider.WithFreshMetadata(ctx), "docs")
		if err != nil || len(entries) != 1 || entries[0].Name != "rapid.bin" || entries[0].RemoteID != entry.RemoteID {
			t.Fatalf("expected single swapped entry after rapid overwrite, got %+v err=%v", entries, err)
		}
	})

	t.Run("NonOverwriteFastPathHasNoSwapCalls", func(t *testing.T) {
		srv := newMock115Server(t)
		srv.seedDir("0", "fresh")
		c := srv.newClient(t)

		if _, err := c.Put(ctx, "fresh/new.txt", bytes.NewReader([]byte("hello")), 5, time.Now()); err != nil {
			t.Fatalf("non-overwrite Put failed: %v", err)
		}
		srv.mu.Lock()
		upd, del := srv.updateCalls, srv.deleteCalls
		srv.mu.Unlock()
		if upd != 0 || del != 0 {
			t.Fatalf("non-overwrite fast path should make 0 update/delete calls, got update=%d delete=%d", upd, del)
		}
	})
}

// Item 2: WithFreshMetadata must bypass cache for EVERY ancestor segment, not
// just the leaf.
func TestWithFreshMetadataBypassesAncestorCache(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)

	oldTeamID := srv.seedDir("0", "team")
	oldFile := srv.seedFile(oldTeamID, "report.txt", []byte("old-team-report"))

	c := srv.newClient(t)
	// Warm directory & ancestor cache.
	cachedEntry, err := c.Stat(ctx, "team/report.txt")
	if err != nil || cachedEntry.RemoteID != oldFile.FID {
		t.Fatalf("initial Stat failed: %+v err=%v", cachedEntry, err)
	}

	// Simulate remote rename of ancestor `team` -> `archive`, and creation of a
	// brand-new `team` directory with its own `report.txt`.
	srv.mu.Lock()
	srv.nodes[oldTeamID].Name = "archive"
	srv.mu.Unlock()
	newTeamID := srv.seedDir("0", "team")
	newFile := srv.seedFile(newTeamID, "report.txt", []byte("new-team-report-payload"))

	// Fresh Stat must resolve the NEW ancestor and return newFile, not oldFile.
	freshEntry, err := c.Stat(provider.WithFreshMetadata(ctx), "team/report.txt")
	if err != nil {
		t.Fatalf("fresh Stat failed: %v", err)
	}
	if freshEntry.RemoteID != newFile.FID || freshEntry.ParentID != newTeamID {
		t.Fatalf("fresh Stat resolved stale ancestor: got id=%s parent=%s, want id=%s parent=%s",
			freshEntry.RemoteID, freshEntry.ParentID, newFile.FID, newTeamID)
	}

	// DeleteIfUnchanged with the old entry must see the replacement and refuse
	// to delete either the archived file or the new file!
	if err := c.DeleteIfUnchanged(ctx, "team/report.txt", cachedEntry); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("DeleteIfUnchanged after ancestor replacement = %v, want ErrRemoteChanged", err)
	}
	srv.mu.Lock()
	_, oldStillThere := srv.nodes[oldFile.FID]
	_, newStillThere := srv.nodes[newFile.FID]
	srv.mu.Unlock()
	if !oldStillThere || !newStillThere {
		t.Fatalf("DeleteIfUnchanged deleted a file after ancestor replacement: old=%v new=%v", oldStillThere, newStillThere)
	}
}

// Item 3: Safe Move overwrite (backup-rename + rollback, safe cross-dir+rename
// staging) and MoveIfUnchanged (provider.VersionedMover).
func TestMoveOverwriteRollbackAndSafeCrossDirStaging(t *testing.T) {
	ctx := context.Background()

	t.Run("SameDirOverwriteRollsBackOnRenameFailure", func(t *testing.T) {
		srv := newMock115Server(t)
		dirID := srv.seedDir("0", "d")
		src := srv.seedFile(dirID, "src.txt", []byte("src-body"))
		dst := srv.seedFile(dirID, "dst.txt", []byte("dst-body"))

		var failedSrcRename atomic.Bool
		baseRT := srv.srv.Client().Transport
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathFileUpdate {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						vals, _ := url.ParseQuery(string(body))
						if vals.Get("file_id") == src.FID && vals.Get("file_name") == "dst.txt" && failedSrcRename.CompareAndSwap(false, true) {
							return makeJSONResponse(http.StatusOK, `{"state":false,"code":50020,"message":"rename src failed"}`), nil
						}
					}
					return baseRT.RoundTrip(r)
				}),
			}
		})

		if err := c.Move(ctx, "d/src.txt", "d/dst.txt"); err == nil {
			t.Fatal("expected same-dir overwrite Move to fail")
		}
		srv.mu.Lock()
		gotSrc := srv.nodes[src.FID]
		gotDst := srv.nodes[dst.FID]
		delCalls := srv.deleteCalls
		srv.mu.Unlock()
		if delCalls != 0 {
			t.Fatalf("destination must not be deleted before move succeeds: deleteCalls=%d", delCalls)
		}
		if gotSrc == nil || gotSrc.Name != "src.txt" || gotDst == nil || gotDst.Name != "dst.txt" {
			t.Fatalf("expected both src and dst restored: src=%+v dst=%+v", gotSrc, gotDst)
		}
	})

	t.Run("CrossDirSameNameOverwriteRollsBackOnMoveFailure", func(t *testing.T) {
		srv := newMock115Server(t)
		dirA := srv.seedDir("0", "dirA")
		dirB := srv.seedDir("0", "dirB")
		src := srv.seedFile(dirA, "item.txt", []byte("from-A"))
		dst := srv.seedFile(dirB, "item.txt", []byte("from-B"))

		baseRT := srv.srv.Client().Transport
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathFileMove {
						return makeJSONResponse(http.StatusOK, `{"state":false,"code":50021,"message":"move failed"}`), nil
					}
					return baseRT.RoundTrip(r)
				}),
			}
		})

		if err := c.Move(ctx, "dirA/item.txt", "dirB/item.txt"); err == nil {
			t.Fatal("expected cross-dir overwrite Move to fail")
		}
		srv.mu.Lock()
		gotSrc := srv.nodes[src.FID]
		gotDst := srv.nodes[dst.FID]
		delCalls := srv.deleteCalls
		srv.mu.Unlock()
		if delCalls != 0 {
			t.Fatalf("expected 0 deletes when move fails, got %d", delCalls)
		}
		if gotSrc == nil || gotSrc.ParentID != dirA || gotSrc.Name != "item.txt" {
			t.Fatalf("src altered on failure: %+v", gotSrc)
		}
		if gotDst == nil || gotDst.ParentID != dirB || gotDst.Name != "item.txt" {
			t.Fatalf("dst backup not rolled back on failure: %+v", gotDst)
		}
	})

	t.Run("CrossDirRenameStagesSafelyAndRollsBackOnFinalStepFailure", func(t *testing.T) {
		srv := newMock115Server(t)
		dirA := srv.seedDir("0", "dirA")
		dirB := srv.seedDir("0", "dirB")
		src := srv.seedFile(dirA, "a.txt", []byte("src-A"))
		unrelated := srv.seedFile(dirB, "a.txt", []byte("unrelated-in-B"))
		dst := srv.seedFile(dirB, "b.txt", []byte("dst-B"))

		var failFinal atomic.Bool
		failFinal.Store(true)
		baseRT := srv.srv.Client().Transport
		c := srv.newClient(t, func(o *provider.Pan115Options) {
			o.HTTPClient = &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == pathFileUpdate {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						vals, _ := url.ParseQuery(string(body))
						if vals.Get("file_id") == src.FID && vals.Get("file_name") == "b.txt" && failFinal.CompareAndSwap(true, false) {
							return makeJSONResponse(http.StatusOK, `{"state":false,"code":50022,"message":"final rename failed"}`), nil
						}
					}
					return baseRT.RoundTrip(r)
				}),
			}
		})

		// First attempt fails on the final rename and must roll back completely.
		if err := c.Move(ctx, "dirA/a.txt", "dirB/b.txt"); err == nil {
			t.Fatal("expected cross-dir move+rename to fail on injected final rename error")
		}
		srv.mu.Lock()
		gotSrc := *srv.nodes[src.FID]
		gotUnrelated := *srv.nodes[unrelated.FID]
		gotDst := *srv.nodes[dst.FID]
		delCalls := srv.deleteCalls
		srv.mu.Unlock()
		if delCalls != 0 {
			t.Fatalf("expected 0 deletes after rollback, got %d", delCalls)
		}
		if gotSrc.ParentID != dirA || gotSrc.Name != "a.txt" {
			t.Fatalf("src not rolled back cleanly: %+v", gotSrc)
		}
		if gotUnrelated.ParentID != dirB || gotUnrelated.Name != "a.txt" {
			t.Fatalf("unrelated dirB/a.txt was clobbered: %+v", gotUnrelated)
		}
		if gotDst.ParentID != dirB || gotDst.Name != "b.txt" {
			t.Fatalf("dst dirB/b.txt not rolled back cleanly: %+v", gotDst)
		}

		// Second attempt succeeds: replaces dirB/b.txt while leaving dirB/a.txt intact.
		if err := c.Move(ctx, "dirA/a.txt", "dirB/b.txt"); err != nil {
			t.Fatalf("cross-dir move+rename retry failed: %v", err)
		}
		srv.mu.Lock()
		_, dstStillExists := srv.nodes[dst.FID]
		finalSrc := srv.nodes[src.FID]
		finalUnrelated := srv.nodes[unrelated.FID]
		srv.mu.Unlock()
		if dstStillExists {
			t.Fatal("old destination backup should be deleted after successful overwrite")
		}
		if finalSrc == nil || finalSrc.ParentID != dirB || finalSrc.Name != "b.txt" {
			t.Fatalf("unexpected moved src: %+v", finalSrc)
		}
		if finalUnrelated == nil || finalUnrelated.ParentID != dirB || finalUnrelated.Name != "a.txt" {
			t.Fatalf("unrelated dirB/a.txt altered: %+v", finalUnrelated)
		}
	})
}

func TestMoveIfUnchanged(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)
	dirA := srv.seedDir("0", "dirA")
	dirB := srv.seedDir("0", "dirB")
	src := srv.seedFile(dirA, "file.txt", []byte("payload"))
	existingDst := srv.seedFile(dirB, "taken.txt", []byte("keep-me"))

	c := srv.newClient(t)
	var _ provider.VersionedMover = c

	observed, err := c.Stat(ctx, "dirA/file.txt")
	if err != nil {
		t.Fatalf("Stat src: %v", err)
	}

	// 1. Stale source version rejected with ErrRemoteChanged.
	stale := observed
	stale.Size++
	if err := c.MoveIfUnchanged(ctx, "dirA/file.txt", "dirB/free.txt", stale); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("stale MoveIfUnchanged = %v, want ErrRemoteChanged", err)
	}

	// 2. Existing destination rejected with ErrRemoteChanged (no overwrite).
	if err := c.MoveIfUnchanged(ctx, "dirA/file.txt", "dirB/taken.txt", observed); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("occupied destination MoveIfUnchanged = %v, want ErrRemoteChanged", err)
	}
	srv.mu.Lock()
	if srv.moveCalls != 0 || srv.updateCalls != 0 || srv.deleteCalls != 0 {
		t.Fatalf("rejected MoveIfUnchanged should perform 0 mutations: move=%d update=%d delete=%d",
			srv.moveCalls, srv.updateCalls, srv.deleteCalls)
	}
	if srv.nodes[existingDst.FID] == nil || srv.nodes[src.FID].ParentID != dirA {
		t.Fatal("rejected MoveIfUnchanged altered server state")
	}
	srv.mu.Unlock()

	// 3. Matching source + absent destination succeeds.
	if err := c.MoveIfUnchanged(ctx, "dirA/file.txt", "dirB/free.txt", observed); err != nil {
		t.Fatalf("valid MoveIfUnchanged failed: %v", err)
	}
	moved, err := c.Stat(provider.WithFreshMetadata(ctx), "dirB/free.txt")
	if err != nil || moved.RemoteID != src.FID || moved.ParentID != dirB {
		t.Fatalf("Stat after MoveIfUnchanged = %+v, err=%v", moved, err)
	}
}

// Item 4: Fresh metadata listing must not repopulate dirCache with stale data
// after a concurrent mutation invalidates the directory while in flight.
func TestFreshListDoesNotRepopulateStaleCacheAfterConcurrentInvalidation(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)
	dirID := srv.seedDir("0", "race")
	srv.seedFile(dirID, "a.txt", []byte("a"))

	inFlight := make(chan struct{})
	release := make(chan struct{})
	var blockOnce atomic.Bool
	blockOnce.Store(true)

	baseRT := srv.srv.Client().Transport
	c := srv.newClient(t, func(o *provider.Pan115Options) {
		o.HTTPClient = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := baseRT.RoundTrip(r)
				if err != nil {
					return nil, err
				}
				if r.URL.Path == pathFilesList && r.URL.Query().Get("cid") == dirID && blockOnce.CompareAndSwap(true, false) {
					close(inFlight)
					<-release
				}
				return resp, nil
			}),
		}
	})

	// Launch a fresh List that fetches `[a.txt]` and stalls before returning.
	var (
		freshEntries []provider.RemoteEntry
		freshErr     error
		wg           sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		freshEntries, freshErr = c.List(provider.WithFreshMetadata(ctx), "race")
	}()

	<-inFlight
	// While the fresh read is in flight, mutate the directory (adds b.txt and invalidates dirCache).
	if _, err := c.Put(ctx, "race/b.txt", bytes.NewReader([]byte("b")), 1, time.Now()); err != nil {
		close(release)
		t.Fatalf("concurrent Put failed: %v", err)
	}
	close(release)
	wg.Wait()

	if freshErr != nil || len(freshEntries) != 1 {
		t.Fatalf("in-flight fresh List = %+v, err=%v", freshEntries, freshErr)
	}

	// A subsequent cached List must NOT see stale `[a.txt]` written back by the fresh List.
	got, err := c.List(ctx, "race")
	if err != nil {
		t.Fatalf("post-mutation List failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("stale cache repopulated by fresh read: got %d entries (%+v), want 2", len(got), got)
	}
}

// Item 5: listDirRaw pagination integrity fails closed with ErrInconsistentListing
// on count drift, duplicate FID, and premature empty page.
func TestListDirRawPaginationIntegrity(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name  string
		pages map[string]map[string]any
	}{
		{
			name: "CountDrift",
			pages: map[string]map[string]any{
				"0": {
					"state": true, "code": 0, "count": 4, "offset": 0, "limit": 2,
					"data": []map[string]any{
						{"fid": "101", "pid": "0", "fc": "1", "fn": "a.txt", "fs": 1},
						{"fid": "102", "pid": "0", "fc": "1", "fn": "b.txt", "fs": 1},
					},
				},
				"2": {
					"state": true, "code": 0, "count": 3, "offset": 2, "limit": 2,
					"data": []map[string]any{
						{"fid": "103", "pid": "0", "fc": "1", "fn": "c.txt", "fs": 1},
					},
				},
			},
		},
		{
			name: "DuplicateFID",
			pages: map[string]map[string]any{
				"0": {
					"state": true, "code": 0, "count": 4, "offset": 0, "limit": 2,
					"data": []map[string]any{
						{"fid": "101", "pid": "0", "fc": "1", "fn": "a.txt", "fs": 1},
						{"fid": "102", "pid": "0", "fc": "1", "fn": "b.txt", "fs": 1},
					},
				},
				"2": {
					"state": true, "code": 0, "count": 4, "offset": 2, "limit": 2,
					"data": []map[string]any{
						{"fid": "102", "pid": "0", "fc": "1", "fn": "b.txt", "fs": 1},
						{"fid": "103", "pid": "0", "fc": "1", "fn": "c.txt", "fs": 1},
					},
				},
			},
		},
		{
			name: "PrematureEmptyPage",
			pages: map[string]map[string]any{
				"0": {
					"state": true, "code": 0, "count": 4, "offset": 0, "limit": 2,
					"data": []map[string]any{
						{"fid": "101", "pid": "0", "fc": "1", "fn": "a.txt", "fs": 1},
						{"fid": "102", "pid": "0", "fc": "1", "fn": "b.txt", "fs": 1},
					},
				},
				"2": {
					"state": true, "code": 0, "count": 4, "offset": 2, "limit": 2,
					"data": []map[string]any{},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != pathFilesList {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				offset := r.URL.Query().Get("offset")
				payload, ok := tc.pages[offset]
				if !ok {
					t.Errorf("unexpected offset %q", offset)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(payload)
			}))
			defer ts.Close()

			c, err := NewClient(provider.Pan115Options{
				AccessToken:     "tok",
				RefreshToken:    "ref",
				TokenExpiresAt:  time.Now().Add(time.Hour),
				PageSize:        2,
				RateLimitQPS:    1000,
				APIBaseURL:      ts.URL,
				PassportBaseURL: ts.URL,
			})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			defer c.Close()

			entries, err := c.List(ctx, "")
			if !errors.Is(err, ErrInconsistentListing) || len(entries) != 0 {
				t.Fatalf("List() = (%d entries, %v), want ErrInconsistentListing", len(entries), err)
			}
		})
	}
}

// Item 6 (pan115): BatchMoveIfUnchanged must reject non-batchable moves
// (same-dir rename, cross-dir move+rename) with ErrUnsupported and zero move API calls.
func TestBatchMoveIfUnchangedRejectsNonBatchableMoves(t *testing.T) {
	ctx := context.Background()
	srv := newMock115Server(t)

	dirA := srv.seedDir("0", "dirA")
	dirB := srv.seedDir("0", "dirB")
	a := srv.seedFile(dirA, "a.txt", []byte("aaa"))
	b := srv.seedFile(dirA, "b.txt", []byte("bbb"))
	cFile := srv.seedFile(dirA, "c.txt", []byte("ccc"))

	c := srv.newClient(t)
	entries, err := c.List(ctx, "dirA")
	if err != nil || len(entries) != 3 {
		t.Fatalf("List dirA: %+v err=%v", entries, err)
	}
	byName := make(map[string]provider.RemoteEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}

	// Purely non-batchable batch makes zero move API calls.
	srv.mu.Lock()
	srv.moveCalls = 0
	srv.updateCalls = 0
	srv.mu.Unlock()

	onlyNonBatchable := c.BatchMoveIfUnchanged(ctx, []provider.BatchMoveRequest{
		{Src: "dirA/a.txt", Dst: "dirA/a_renamed.txt", Expected: byName["a.txt"]},
		{Src: "dirA/b.txt", Dst: "dirB/b_renamed.txt", Expected: byName["b.txt"]},
	})
	for i, res := range onlyNonBatchable {
		if !errors.Is(res.Err, provider.ErrUnsupported) {
			t.Fatalf("non-batchable item %d err = %v, want ErrUnsupported", i, res.Err)
		}
	}
	srv.mu.Lock()
	if srv.moveCalls != 0 || srv.updateCalls != 0 {
		t.Fatalf("expected 0 move/update calls for non-batchable batch, got move=%d update=%d", srv.moveCalls, srv.updateCalls)
	}
	srv.mu.Unlock()

	// Mixed batch rejects non-batchable items and moves only the batchable one.
	mixed := c.BatchMoveIfUnchanged(ctx, []provider.BatchMoveRequest{
		{Src: "dirA/a.txt", Dst: "dirA/a_renamed.txt", Expected: byName["a.txt"]},
		{Src: "dirA/b.txt", Dst: "dirB/b_renamed.txt", Expected: byName["b.txt"]},
		{Src: "dirA/c.txt", Dst: "dirB/c.txt", Expected: byName["c.txt"]},
	})
	if !errors.Is(mixed[0].Err, provider.ErrUnsupported) || !errors.Is(mixed[1].Err, provider.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for non-batchable items, got [0]=%v [1]=%v", mixed[0].Err, mixed[1].Err)
	}
	if mixed[2].Err != nil || mixed[2].Entry.ParentID != dirB {
		t.Fatalf("expected batchable item to succeed, got %+v", mixed[2])
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.moveCalls != 1 || srv.updateCalls != 0 {
		t.Fatalf("expected move=1 update=0, got move=%d update=%d", srv.moveCalls, srv.updateCalls)
	}
	if srv.nodes[a.FID].ParentID != dirA || srv.nodes[a.FID].Name != "a.txt" {
		t.Fatalf("non-batchable a.txt was mutated: %+v", srv.nodes[a.FID])
	}
	if srv.nodes[b.FID].ParentID != dirA || srv.nodes[b.FID].Name != "b.txt" {
		t.Fatalf("non-batchable b.txt was mutated: %+v", srv.nodes[b.FID])
	}
	if srv.nodes[cFile.FID].ParentID != dirB || srv.nodes[cFile.FID].Name != "c.txt" {
		t.Fatalf("batchable c.txt was not moved: %+v", srv.nodes[cFile.FID])
	}
}
