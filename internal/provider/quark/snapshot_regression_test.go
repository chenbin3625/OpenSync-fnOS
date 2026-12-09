package quark

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

func TestFreshUploadsReuseScannedDirectory(t *testing.T) {
	server := newTestQuarkServer(t)
	directory := server.addDir(RootFID, "docs")
	for index := range 12 {
		server.addFile(directory, fmt.Sprintf("old-%02d.txt", index), []byte("old"), 0)
	}
	client := server.newClient()
	client.pageSize = 3
	ctx := provider.WithDirectorySnapshot(provider.WithFreshMetadata(t.Context()))
	if _, err := client.List(t.Context(), "docs"); err != nil {
		t.Fatal(err)
	}
	scanned := server.sortCalls.Load()
	for index := range 3 {
		name := fmt.Sprintf("docs/new-%02d.txt", index)
		if err := provider.CheckRemoteVersion(ctx, client, name, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Put(ctx, name, bytes.NewReader([]byte("new")), 3, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := client.List(t.Context(), "docs")
	if err != nil || len(entries) != 15 {
		t.Fatalf("updated snapshot = %d entries, %v", len(entries), err)
	}
	if got := server.sortCalls.Load() - scanned; got != 0 {
		t.Fatalf("uploading 3 files re-enumerated the directory: %d page requests", got)
	}
}

func TestFreshStatDetectsExternalReplacement(t *testing.T) {
	server := newTestQuarkServer(t)
	directory := server.addDir(RootFID, "docs")
	elsewhere := server.addDir(RootFID, "other")
	oldFID := server.addFile(directory, "report.txt", []byte("original"), 0)
	client := server.newClient()
	observed, err := client.Stat(t.Context(), "docs/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	server.files[oldFID].ParentFID = elsewhere
	server.mu.Unlock()
	newFID := server.addFile(directory, "report.txt", []byte("replacement"), 0)
	current, err := client.Stat(provider.WithDirectorySnapshot(provider.WithFreshMetadata(t.Context())), "docs/report.txt")
	if err != nil || current.RemoteID != newFID {
		t.Fatalf("fresh metadata = %+v, %v", current, err)
	}
	if err := provider.CheckRemoteVersion(t.Context(), client, "docs/report.txt", &observed); !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("external replacement was not protected: %v", err)
	}
}

func TestKnownMutationsUpdateScannedDirectories(t *testing.T) {
	server := newTestQuarkServer(t)
	directory := server.addDir(RootFID, "docs")
	other := server.addDir(RootFID, "other")
	fid := server.addFile(directory, "report.txt", []byte("original"), 0)
	client := server.newClient()
	for _, name := range []string{"", "docs", "other"} {
		if _, err := client.List(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	scanned := server.sortCalls.Load()
	if err := client.Rename(t.Context(), fid, "renamed.txt"); err != nil {
		t.Fatal(err)
	}
	entries, err := client.List(t.Context(), "docs")
	if err != nil || len(entries) != 1 || entries[0].Name != "renamed.txt" {
		t.Fatalf("rename snapshot = %+v, %v", entries, err)
	}
	if err := client.MoveFIDs(t.Context(), []string{fid}, other); err != nil {
		t.Fatal(err)
	}
	entries, err = client.List(t.Context(), "other")
	if err != nil || len(entries) != 1 || entries[0].RemoteID != fid {
		t.Fatalf("move snapshot = %+v, %v", entries, err)
	}
	if err := client.DeleteFIDs(t.Context(), []string{fid}); err != nil {
		t.Fatal(err)
	}
	entries, err = client.List(t.Context(), "other")
	if err != nil || len(entries) != 0 {
		t.Fatalf("delete snapshot = %+v, %v", entries, err)
	}
	if _, err := client.Mkdir(t.Context(), "docs/nested"); err != nil {
		t.Fatal(err)
	}
	entries, err = client.List(t.Context(), "docs")
	if err != nil || len(entries) != 1 || entries[0].Name != "nested" {
		t.Fatalf("mkdir snapshot = %+v, %v", entries, err)
	}
	if server.sortCalls.Load() != scanned {
		t.Fatalf("known mutations invalidated complete snapshots: %d extra requests", server.sortCalls.Load()-scanned)
	}
}

func TestSnapshotUploadDoesNotOverwriteFileCreatedAfterScan(t *testing.T) {
	server := newTestQuarkServer(t)
	directory := server.addDir(RootFID, "docs")
	client := server.newClient()
	if _, err := client.List(t.Context(), "docs"); err != nil {
		t.Fatal(err)
	}
	external := server.addFile(directory, "new.txt", []byte("external"), 0)
	ctx := provider.WithDirectorySnapshot(provider.WithFreshMetadata(t.Context()))
	_, err := client.Put(ctx, "docs/new.txt", bytes.NewReader([]byte("ours")), 4, time.Now())
	if !errors.Is(err, provider.ErrRemoteChanged) {
		t.Fatalf("publish over externally created file = %v, want ErrRemoteChanged", err)
	}
	server.mu.Lock()
	contents := append([]byte(nil), server.contents[external]...)
	server.mu.Unlock()
	if string(contents) != "external" {
		t.Fatalf("external file was overwritten: %q", contents)
	}
}

func TestFreshStatRejectsUntrustedFileInfo(t *testing.T) {
	bodies := map[string]string{
		"wrong fid":   `{"code":0,"data":{"fid":"other","pdir_fid":"dir-1","file_name":"report.txt","size":5,"file":true,"updated_at":123}}`,
		"wrong name":  `{"code":0,"data":{"fid":"file-1","pdir_fid":"dir-1","file_name":"other.txt","size":5,"file":true,"updated_at":123}}`,
		"wrong pdir":  `{"code":0,"data":{"fid":"file-1","pdir_fid":"dir-9","file_name":"report.txt","size":5,"file":true,"updated_at":123}}`,
		"no size":     `{"code":0,"data":{"fid":"file-1","pdir_fid":"dir-1","file_name":"report.txt","file":true,"updated_at":123}}`,
		"no type":     `{"code":0,"data":{"fid":"file-1","pdir_fid":"dir-1","file_name":"report.txt","size":5,"updated_at":123}}`,
		"missing ver": `{"code":0,"data":{"fid":"file-1","pdir_fid":"dir-1","file_name":"report.txt","size":5,"file":true}}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/1/clouddrive/file/info/path_list":
					_, _ = io.WriteString(w, `{"code":0,"data":[{"file_path":"/docs","fid":"dir-1","pdir_fid":"0","file_name":"docs","size":0,"dir":true,"file":false,"updated_at":123}]}`)
				case "/1/clouddrive/file/info":
					_, _ = io.WriteString(w, body)
				default:
					_, _ = io.WriteString(w, `{"code":0,"data":{"list":[{"fid":"file-1","file_name":"report.txt","pdir_fid":"dir-1","size":5,"file":true,"updated_at":123}]},"metadata":{"_total":1}}`)
				}
			}))
			defer server.Close()
			client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			ctx := provider.WithDirectorySnapshot(provider.WithFreshMetadata(t.Context()))
			if _, err := client.Stat(ctx, "docs/report.txt"); err == nil || errors.Is(err, provider.ErrNotFound) {
				t.Fatalf("untrusted lookup accepted as a valid entry or absence: %v", err)
			}
		})
	}
}
