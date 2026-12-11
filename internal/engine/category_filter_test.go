package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// Excluding a category after files were synced must stop syncing them without
// treating the newly hidden paths as deletions on either side.
func TestCategoryExclusionStopsSyncWithoutPropagatingDeletes(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{
		HasFileID:          true,
		SupportsServerMove: true,
		SupportsSetModTime: true,
		PreferredHash:      provider.HashMD5,
		DefaultConcurrency: 2,
	})

	writeLocalFile(t, localRoot, "movies/a.mp4", "video-a")
	writeLocalFile(t, localRoot, "movies/B.MKV", "video-b")
	writeLocalFile(t, localRoot, "notes.txt", "notes")
	backend.seedFile("remote/c.Mp4", []byte("video-c"), time.Now().UTC().Add(-time.Hour).Truncate(time.Second))

	spec := TaskSpec{
		ID:                  "task-cat",
		RemoteID:            "rem-1",
		LocalPath:           localRoot,
		RemotePath:          "/sync",
		Mode:                ModeBidirectional,
		ConflictPolicy:      ConflictKeepBothRenameLocal,
		DeletePolicy:        DeletePropagate,
		Concurrency:         2,
		MassDeleteThreshold: 1,
		Enabled:             true,
	}
	store.addTask(spec)
	sched := NewScheduler(store, backend, &mockEventSink{})
	defer sched.Stop()

	runAndWait(t, sched, spec.ID)
	for _, p := range []string{"movies/a.mp4", "movies/B.MKV", "notes.txt"} {
		if _, ok := backend.readFile(p); !ok {
			t.Fatalf("initial sync did not upload %q", p)
		}
	}
	if _, err := os.Stat(filepath.Join(localRoot, "remote", "c.Mp4")); err != nil {
		t.Fatalf("initial sync did not download remote/c.Mp4: %v", err)
	}

	// Exclude videos, then remove the copies on one side each. Neither removal
	// may reach the other side, and new videos must not be transferred.
	spec.IgnoreRules = filecategory.MergeIgnoreRules(filecategory.IgnoreRules([]string{filecategory.Video}, nil), nil)
	store.addTask(spec)
	runAndWait(t, sched, spec.ID)
	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DeletedCnt != 0 {
		t.Fatalf("run after excluding videos = %+v, want success without deletions", run)
	}

	if err := os.Remove(filepath.Join(localRoot, "movies", "a.mp4")); err != nil {
		t.Fatal(err)
	}
	backend.deleteDirect("movies/B.MKV")
	writeLocalFile(t, localRoot, "movies/new.MOV", "video-new")
	writeLocalFile(t, localRoot, "notes2.txt", "more notes")
	runAndWait(t, sched, spec.ID)

	if run := store.lastRun(); run.Status != RunStatusSuccess || run.DeletedCnt != 0 {
		t.Fatalf("run after removing excluded files = %+v, want success without deletions", run)
	}
	if _, ok := backend.readFile("movies/a.mp4"); !ok {
		t.Fatalf("remote movies/a.mp4 was deleted after the category was excluded")
	}
	if _, err := os.Stat(filepath.Join(localRoot, "movies", "B.MKV")); err != nil {
		t.Fatalf("local movies/B.MKV was deleted after the category was excluded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "remote", "c.Mp4")); err != nil {
		t.Fatalf("local remote/c.Mp4 was deleted after the category was excluded: %v", err)
	}
	if _, ok := backend.readFile("movies/new.MOV"); ok {
		t.Fatalf("excluded video movies/new.MOV was uploaded")
	}
	if _, ok := backend.readFile("notes2.txt"); !ok {
		t.Fatalf("non-video notes2.txt was not uploaded")
	}
}

// Category rules and the task's own rules apply together; a custom negation
// placed after the category rules re-includes a single file.
func TestCategoryRulesCombineWithCustomRules(t *testing.T) {
	localRoot := t.TempDir()
	store := newMockStateStore()
	backend := newMockBackend(provider.Capabilities{HasFileID: true, PreferredHash: provider.HashMD5, DefaultConcurrency: 2})

	writeLocalFile(t, localRoot, "clip.mp4", "v")
	writeLocalFile(t, localRoot, "keep.MP4", "v")
	writeLocalFile(t, localRoot, "song.FLAC", "a")
	writeLocalFile(t, localRoot, "recording.ts", "custom video ext")
	writeLocalFile(t, localRoot, "cache/data.bin", "c")
	writeLocalFile(t, localRoot, "debug.log", "l")
	writeLocalFile(t, localRoot, "readme.md", "r")
	writeLocalFile(t, localRoot, "photo.jpg", "p")

	custom := map[string][]string{filecategory.Video: {"ts"}}
	rules := filecategory.MergeIgnoreRules(
		filecategory.IgnoreRules([]string{filecategory.Video, filecategory.Audio}, custom),
		[]string{"cache/", "*.log", "!keep.MP4"},
	)
	store.addTask(TaskSpec{
		ID: "task-mix", RemoteID: "rem-1", LocalPath: localRoot, RemotePath: "/sync",
		Mode: ModeUploadOnly, ConflictPolicy: ConflictLocalWins, DeletePolicy: DeletePropagate,
		IgnoreRules: rules, Concurrency: 2, MassDeleteThreshold: 0.5, Enabled: true,
	})
	sched := NewScheduler(store, backend, &mockEventSink{})
	defer sched.Stop()
	runAndWait(t, sched, "task-mix")

	for _, p := range []string{"clip.mp4", "song.FLAC", "recording.ts", "cache/data.bin", "debug.log"} {
		if _, ok := backend.readFile(p); ok {
			t.Errorf("%q should be ignored but was uploaded", p)
		}
	}
	for _, p := range []string{"keep.MP4", "readme.md", "photo.jpg"} {
		if _, ok := backend.readFile(p); !ok {
			t.Errorf("%q should be uploaded", p)
		}
	}
}
