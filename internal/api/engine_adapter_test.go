package api

import (
	"context"
	"testing"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

func TestRemoteDeltaCapability(t *testing.T) {
	cases := []struct {
		name string
		rem  store.Remote
		want bool
	}{
		{name: "gdrive", rem: store.Remote{Driver: "gdrive"}, want: true},
		{name: "onedrive", rem: store.Remote{Driver: "onedrive"}, want: true},
		{name: "gdrive_crypt", rem: store.Remote{Driver: "gdrive", CryptEnabled: true}, want: false},
		{name: "quark", rem: store.Remote{Driver: "quark"}, want: false},
		{name: "webdav", rem: store.Remote{Driver: "webdav"}, want: false},
		{name: "invalid", rem: store.Remote{Driver: "unknown"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteDeltaCapability(tc.rem); got != tc.want {
				t.Fatalf("remoteDeltaCapability(%q, crypt=%t) = %t, want %t", tc.rem.Driver, tc.rem.CryptEnabled, got, tc.want)
			}
		})
	}
}

func TestEffectiveTaskIntervalsInheritConnectionPeriod(t *testing.T) {
	cases := []struct {
		name      string
		scan      int
		delta     int
		polling   int
		wantScan  int
		wantDelta int
	}{
		{name: "zero task values inherit connection", scan: 0, delta: 0, polling: 180, wantScan: 180, wantDelta: 180},
		{name: "task overrides win", scan: 900, delta: 60, polling: 180, wantScan: 900, wantDelta: 60},
		{name: "missing connection falls back to 24 hours", scan: 0, delta: 0, polling: 0, wantScan: 86400, wantDelta: 86400},
		{name: "only unset task value inherits", scan: 1800, delta: 0, polling: 120, wantScan: 1800, wantDelta: 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotScan, gotDelta := effectiveTaskIntervals(tc.scan, tc.delta, tc.polling)
			if gotScan != tc.wantScan || gotDelta != tc.wantDelta {
				t.Fatalf("effectiveTaskIntervals(%d, %d, %d) = (%d, %d), want (%d, %d)",
					tc.scan, tc.delta, tc.polling, gotScan, gotDelta, tc.wantScan, tc.wantDelta)
			}
		})
	}
}

func TestLocalWinsConflictsAreAcknowledgedOnInsert(t *testing.T) {
	srv, localPath := setupTestServer(t, true)
	ctx := context.Background()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "Test", Driver: "quark"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{
		ID: "task", RemoteID: "remote", LocalPath: localPath,
		Mode: string(engine.ModeUploadOnly), Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)
	localWins := string(engine.ConflictLocalWins)
	if err := adapter.RecordConflict(ctx, "task", "run-1", engine.Conflict{
		RelPath: "single.txt", ConflictType: engine.ConflictTypeModifyModify, ResolutionApplied: localWins,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := adapter.RecordConflicts(ctx, "task", "run-2", []engine.Conflict{
		{RelPath: "batch.txt", ConflictType: engine.ConflictTypeModifyModify, ResolutionApplied: localWins},
		{RelPath: "skipped.txt", ConflictType: engine.ConflictTypeModifyModify, ResolutionApplied: "skipped"},
	}); err != nil {
		t.Fatal(err)
	}

	records, err := srv.store.ListConflicts(ctx, "", "task", 50)
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]store.ConflictRecord, len(records))
	for _, record := range records {
		byPath[record.RelPath] = record
	}
	for _, relPath := range []string{"single.txt", "batch.txt"} {
		record, ok := byPath[relPath]
		if !ok {
			t.Fatalf("missing conflict %q", relPath)
		}
		if record.Status != "acknowledged" || record.ResolvedAt == 0 {
			t.Fatalf("local_wins conflict %q = status %q resolved_at %d, want acknowledged with timestamp",
				relPath, record.Status, record.ResolvedAt)
		}
	}
	record, ok := byPath["skipped.txt"]
	if !ok {
		t.Fatal("missing skipped conflict")
	}
	if record.Status != "open" || record.ResolvedAt != 0 {
		t.Fatalf("skipped conflict = status %q resolved_at %d, want open", record.Status, record.ResolvedAt)
	}
}

func TestStoreEngineAdapterTreeSkippedRoundTrip(t *testing.T) {
	srv, localPath := setupTestServer(t, true)
	ctx := context.Background()
	if err := srv.store.CreateRemote(ctx, srv.cipher, store.Remote{ID: "remote", Name: "Test", Driver: "quark"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateTask(ctx, store.SyncTask{
		ID: "task", RemoteID: "remote", LocalPath: localPath, RemotePath: "/mirror",
		Mode: string(engine.ModeMirrorUpload), Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	adapter := NewStoreEngineAdapter(srv.store, srv.cipher, nil)

	if err := adapter.ReplaceLocalTree(ctx, "task", map[string]engine.LocalEntry{
		"normal.txt":  {RelPath: "normal.txt", EntryType: engine.EntryFile, Size: 3},
		"symlink.txt": {RelPath: "symlink.txt", EntryType: engine.EntryFile, Skipped: true},
	}); err != nil {
		t.Fatalf("ReplaceLocalTree: %v", err)
	}
	if err := adapter.ApplyLocalTreeDelta(ctx, "task", []engine.LocalEntry{
		{RelPath: "fifo", EntryType: engine.EntryFile, Skipped: true},
	}, nil); err != nil {
		t.Fatalf("ApplyLocalTreeDelta: %v", err)
	}
	loc, err := adapter.LoadLocalTree(ctx, "task")
	if err != nil {
		t.Fatalf("LoadLocalTree: %v", err)
	}
	if !loc["symlink.txt"].Skipped || !loc["fifo"].Skipped {
		t.Fatalf("local Skipped flags lost through adapter: %+v", loc)
	}
	if loc["normal.txt"].Skipped {
		t.Fatalf("local normal entry marked Skipped: %+v", loc["normal.txt"])
	}

	if err := adapter.ReplaceRemoteTree(ctx, "task", map[string]engine.RemoteEntry{
		"keep.txt":     {RelPath: "keep.txt", EntryType: engine.EntryFile, RemoteID: "r1", Size: 5},
		"virtual.gdoc": {RelPath: "virtual.gdoc", EntryType: engine.EntryFile, RemoteID: "r2", Skipped: true},
	}); err != nil {
		t.Fatalf("ReplaceRemoteTree: %v", err)
	}
	if err := adapter.ApplyRemoteTreeDelta(ctx, "task", []engine.RemoteEntry{
		{RelPath: "keep.tmp", EntryType: engine.EntryFile, RemoteID: "r3", Skipped: true},
	}, nil); err != nil {
		t.Fatalf("ApplyRemoteTreeDelta: %v", err)
	}
	rem, err := adapter.LoadRemoteTree(ctx, "task")
	if err != nil {
		t.Fatalf("LoadRemoteTree: %v", err)
	}
	if !rem["virtual.gdoc"].Skipped || !rem["keep.tmp"].Skipped {
		t.Fatalf("remote Skipped flags lost through adapter: %+v", rem)
	}
	if rem["keep.txt"].Skipped {
		t.Fatalf("remote normal entry marked Skipped: %+v", rem["keep.txt"])
	}
}
