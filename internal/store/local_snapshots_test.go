package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
)

func TestLocalSnapshotSaveLoadReplaceAndPrune(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)

	meta := LocalSnapshotRow{Key: "key-a", CreatedAt: 100, ReportJSON: `{"permission_denied_count":1}`}
	entries := []LocalSnapshotEntryRow{
		{RelPath: "a.txt", EntryType: "file", Size: 3, ModTimeNs: 10, Dev: 1, Ino: 2},
		{RelPath: "dir", EntryType: "dir", ModTimeNs: 11, Dev: 1, Ino: 3},
	}
	if err := st.SaveLocalSnapshot(ctx, meta, entries); err != nil {
		t.Fatal(err)
	}
	meta.EntryCount = len(entries)
	gotMeta, gotEntries, ok, err := st.LoadLocalSnapshot(ctx, meta.Key)
	if err != nil || !ok {
		t.Fatalf("LoadLocalSnapshot: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(gotMeta, meta) {
		t.Fatalf("meta = %+v, want %+v", gotMeta, meta)
	}
	if createdAt, ok, err := st.LoadLocalSnapshotMeta(ctx, meta.Key); err != nil || !ok || createdAt != meta.CreatedAt {
		t.Fatalf("LoadLocalSnapshotMeta = (%d, %v, %v), want (%d, true, nil)", createdAt, ok, err, meta.CreatedAt)
	}
	if !reflect.DeepEqual(gotEntries, entries) {
		t.Fatalf("entries = %+v, want %+v", gotEntries, entries)
	}

	replacement := []LocalSnapshotEntryRow{
		{RelPath: "b.txt", EntryType: "file", Size: 4, ModTimeNs: 20, Dev: 1, Ino: 4, Skipped: true},
	}
	meta.CreatedAt = 200
	meta.ReportJSON = `{}`
	meta.EntryCount = len(replacement)
	if err := st.SaveLocalSnapshot(ctx, meta, replacement); err != nil {
		t.Fatal(err)
	}
	gotMeta, gotEntries, ok, err = st.LoadLocalSnapshot(ctx, meta.Key)
	if err != nil || !ok {
		t.Fatalf("LoadLocalSnapshot after replace: ok=%v err=%v", ok, err)
	}
	if gotMeta.CreatedAt != 200 || gotMeta.EntryCount != 1 {
		t.Fatalf("replaced meta = %+v", gotMeta)
	}
	if !reflect.DeepEqual(gotEntries, replacement) {
		t.Fatalf("replaced entries = %+v, want %+v", gotEntries, replacement)
	}

	old := LocalSnapshotRow{Key: "key-old", CreatedAt: 50}
	if err := st.SaveLocalSnapshot(ctx, old, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneLocalSnapshots(ctx, 60, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := st.LoadLocalSnapshot(ctx, old.Key); err != nil || ok {
		t.Fatalf("expired snapshot survived: ok=%v err=%v", ok, err)
	}
	if _, _, ok, err := st.LoadLocalSnapshot(ctx, meta.Key); err != nil || !ok {
		t.Fatalf("fresh snapshot removed: ok=%v err=%v", ok, err)
	}

	newest := LocalSnapshotRow{Key: "key-newest", CreatedAt: 300}
	if err := st.SaveLocalSnapshot(ctx, newest, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneLocalSnapshots(ctx, 0, 1); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := st.LoadLocalSnapshot(ctx, meta.Key); err != nil || ok {
		t.Fatalf("older snapshot survived max trim: ok=%v err=%v", ok, err)
	}
	if _, _, ok, err := st.LoadLocalSnapshot(ctx, newest.Key); err != nil || !ok {
		t.Fatalf("newest snapshot removed: ok=%v err=%v", ok, err)
	}
}

func TestLocalSnapshotSaveLoadLargeEntrySet(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)
	entries := make([]LocalSnapshotEntryRow, 0, 250)
	for i := 0; i < 250; i++ {
		entries = append(entries, LocalSnapshotEntryRow{
			RelPath: fmt.Sprintf("dir/%03d.txt", i), EntryType: "file", Size: int64(i),
		})
	}
	meta := LocalSnapshotRow{Key: "large", CreatedAt: 100}
	if err := st.SaveLocalSnapshot(ctx, meta, entries); err != nil {
		t.Fatal(err)
	}
	_, got, ok, err := st.LoadLocalSnapshot(ctx, meta.Key)
	if err != nil || !ok {
		t.Fatalf("LoadLocalSnapshot: ok=%v err=%v", ok, err)
	}
	if len(got) != len(entries) {
		t.Fatalf("loaded %d entries, want %d", len(got), len(entries))
	}
	if got[249].RelPath != "dir/249.txt" {
		t.Fatalf("last entry = %+v", got[249])
	}
}
