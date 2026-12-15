package engine

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 27, 15, 4, 5, 0, time.UTC)

func baseFile(p string, size int64, mtimeSec int64, hash string, ino uint64, rid string) BaselineEntry {
	ns := mtimeSec * int64(time.Second)
	return BaselineEntry{
		RelPath:         p,
		EntryType:       EntryFile,
		Size:            size,
		LocalModTimeNs:  ns,
		LocalDev:        1,
		LocalIno:        ino,
		LocalHashAlgo:   "md5",
		LocalHash:       hash,
		RemoteID:        rid,
		RemoteSize:      size,
		RemoteModTimeNs: ns,
		RemoteHashAlgo:  "md5",
		RemoteHash:      hash,
		RemoteETag:      "etag-" + hash,
	}
}

func locFile(p string, size int64, mtimeSec int64, hash string, ino uint64) LocalEntry {
	return LocalEntry{
		RelPath:   p,
		EntryType: EntryFile,
		Size:      size,
		ModTimeNs: mtimeSec * int64(time.Second),
		Dev:       1,
		Ino:       ino,
		HashAlgo:  "md5",
		Hash:      hash,
	}
}

func remFile(p string, size int64, mtimeSec int64, hash string, rid string) RemoteEntry {
	return RemoteEntry{
		RelPath:   p,
		EntryType: EntryFile,
		RemoteID:  rid,
		Size:      size,
		ModTimeNs: mtimeSec * int64(time.Second),
		HashAlgo:  "md5",
		Hash:      hash,
		ETag:      "etag-" + hash,
	}
}

func defaultTestOpts() DiffOptions {
	return DiffOptions{
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal,
		DeletePolicy:   DeletePropagate,
		Caps: ProviderCaps{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: true,
			ModTimeWindowSec:   1,
		},
		Now: fixedNow,
	}
}

func TestComputeDiffPreFilteredSnapshotsMatchCopyPath(t *testing.T) {
	base := map[string]BaselineEntry{
		"keep.txt":         baseFile("keep.txt", 4, 100, "aaaa", 1, "r1"),
		"local-change.txt": baseFile("local-change.txt", 4, 100, "bbbb", 2, "r2"),
		"remote-change.txt": baseFile(
			"remote-change.txt", 4, 100, "cccc", 3, "r3",
		),
		"deleted-local.txt": baseFile("deleted-local.txt", 4, 100, "dddd", 4, "r4"),
	}
	local := map[string]LocalEntry{
		"keep.txt":          locFile("keep.txt", 4, 100, "aaaa", 1),
		"local-change.txt":  locFile("local-change.txt", 4, 101, "eeee", 2),
		"remote-change.txt": locFile("remote-change.txt", 4, 100, "cccc", 3),
	}
	remote := map[string]RemoteEntry{
		"keep.txt":          remFile("keep.txt", 4, 100, "aaaa", "r1"),
		"local-change.txt":  remFile("local-change.txt", 4, 100, "bbbb", "r2"),
		"remote-change.txt": remFile("remote-change.txt", 4, 101, "ffff", "r3"),
		"deleted-local.txt": remFile("deleted-local.txt", 4, 100, "dddd", "r4"),
	}

	opts := defaultTestOpts()
	opts.Ignore = NewIgnoreMatcher(DefaultIgnoreRules())
	copied := ComputeDiff(base, local, remote, opts)
	opts.SnapshotsPreFiltered = true
	reused := ComputeDiff(base, local, remote, opts)
	if !reflect.DeepEqual(copied, reused) {
		t.Fatalf("pre-filtered snapshots produced a different diff:\ncopied=%+v\nreused=%+v", copied, reused)
	}
}

func TestIgnoreMatcher(t *testing.T) {
	m := NewIgnoreMatcher(append(DefaultIgnoreRules(),
		"# comment line should be ignored",
		"*.log",
		"docs/drafts",
		"/root-only.txt",
		"build/",
		"**/cache/*.bin",
		"!important.log",
	))

	tests := []struct {
		path  string
		isDir bool
		want  bool
	}{
		// Default NAS & engine rules
		{".DS_Store", false, true},
		{"photos/2026/.DS_Store", false, true},
		{"@eaDir", true, true},
		{"photos/@eaDir", true, true},
		{"photos/@eaDir/SYNOPHOTO_THUMB.jpg", false, true},
		{"#recycle", true, true},
		{"#recycle/deleted.pdf", false, true},
		{"share/#recycle/sub/a.txt", false, true},
		{".opensync.tmp.01JXYZ", false, true},
		{"docs/.opensync.tmp.swap.1", false, true},
		{".opensync_trash", true, true},
		{".opensync_trash/old/doc.txt", false, true},
		{".opensync_trash", false, false}, // dir-only rule does not match regular file

		// Custom rules
		{"app.log", false, true},
		{"sub/debug.log", false, true},
		{"important.log", false, false}, // negated
		{"docs/drafts", true, true},
		{"docs/drafts/v1.md", false, true},
		{"other/docs/drafts/v1.md", false, false}, // anchored because it contains "/"
		{"root-only.txt", false, true},
		{"sub/root-only.txt", false, false}, // anchored by leading "/"
		{"build", true, true},
		{"build/out.o", false, true},
		{"sub/build", true, true},
		{"build", false, false}, // trailing "/" means dir-only
		{"cache/a.bin", false, true},
		{"x/y/cache/z.bin", false, true},
		{"x/y/cache/z.txt", false, false},
		{"normal/file.txt", false, false},
	}

	for _, tc := range tests {
		got := m.Match(tc.path, tc.isDir)
		if got != tc.want {
			t.Errorf("Match(%q, isDir=%v) = %v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}

	// Verify ComputeDiff filters ignored entries from all three trees.
	res := ComputeDiff(
		nil,
		map[string]LocalEntry{
			".DS_Store":                  locFile(".DS_Store", 10, 100, "h1", 1),
			"photos/@eaDir/thumb.jpg":    locFile("photos/@eaDir/thumb.jpg", 20, 100, "h2", 2),
			".opensync.tmp.swap.9":       locFile(".opensync.tmp.swap.9", 30, 100, "h3", 3),
			".opensync_trash/backup.txt": locFile(".opensync_trash/backup.txt", 40, 100, "h4", 4),
			"#recycle/old.txt":           locFile("#recycle/old.txt", 50, 100, "h5", 5),
			"keep.txt":                   locFile("keep.txt", 60, 100, "h6", 6),
		},
		nil,
		defaultTestOpts(),
	)
	if len(res.Actions) != 1 || res.Actions[0].RelPath != "keep.txt" || res.Actions[0].Type != ActionUpload {
		t.Fatalf("expected only keep.txt upload, got %+v", res.Actions)
	}
}

func TestLevel0AndLevel1ChangeDetection(t *testing.T) {
	t.Run("same_size_local_change_inside_remote_mtime_window", func(t *testing.T) {
		base := map[string]BaselineEntry{
			"a.txt": baseFile("a.txt", 100, 1000, "h1", 10, "r1"),
		}
		loc := map[string]LocalEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 100, ModTimeNs: int64(1000*time.Second + 10*time.Millisecond), Dev: 1, Ino: 10},
		}
		rem := map[string]RemoteEntry{
			"a.txt": remFile("a.txt", 100, 1000, "h1", "r1"),
		}
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionUpload {
			t.Fatalf("expected the local rewrite to upload, got %+v", res.Actions)
		}
	})

	t.Run("level1_mtime_drifted_but_hash_matches_skips_transfer", func(t *testing.T) {
		base := map[string]BaselineEntry{
			"a.txt": baseFile("a.txt", 100, 1000, "samehash", 10, "r1"),
		}
		// Mtime jumped by +3600s, but size & hash still match baseline -> Unchanged + BaselineUpdate!
		loc := map[string]LocalEntry{
			"a.txt": locFile("a.txt", 100, 4600, "samehash", 10),
		}
		rem := map[string]RemoteEntry{
			"a.txt": remFile("a.txt", 100, 1000, "samehash", "r1"),
		}
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if len(res.Actions) != 0 {
			t.Fatalf("expected 0 actions when Level 1 hash matches, got %+v", res.Actions)
		}
		if len(res.BaselineUpdates) != 1 || res.BaselineUpdates[0].LocalModTimeNs != 4600*int64(time.Second) {
			t.Fatalf("expected BaselineUpdate refreshing LocalModTimeNs, got %+v", res.BaselineUpdates)
		}
	})

	t.Run("level1_same_size_and_mtime_but_hash_differs_detects_mod", func(t *testing.T) {
		base := map[string]BaselineEntry{
			"a.txt": baseFile("a.txt", 100, 1000, "oldhash", 10, "r1"),
		}
		loc := map[string]LocalEntry{
			"a.txt": locFile("a.txt", 100, 1000, "newhash", 10),
		}
		rem := map[string]RemoteEntry{
			"a.txt": remFile("a.txt", 100, 1000, "oldhash", "r1"),
		}
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionUpload {
			t.Fatalf("expected Upload when hash differs, got %+v", res.Actions)
		}
	})

	t.Run("webdav_etag_change_detects_remote_mod_without_hash", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Caps = ProviderCaps{HasFileID: false, SupportsServerMove: true, SupportsSetModTime: false, ModTimeWindowSec: 1}
		base := map[string]BaselineEntry{
			"a.txt": {
				RelPath: "a.txt", EntryType: EntryFile,
				Size: 50, LocalModTimeNs: 1000 * int64(time.Second), LocalDev: 1, LocalIno: 10,
				RemoteSize: 50, RemoteModTimeNs: 2000 * int64(time.Second), RemoteETag: `"v1"`,
			},
		}
		loc := map[string]LocalEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 50, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 10},
		}
		rem := map[string]RemoteEntry{
			"a.txt": {RelPath: "a.txt", EntryType: EntryFile, Size: 50, ModTimeNs: 2000 * int64(time.Second), ETag: `"v2"`},
		}
		res := ComputeDiff(base, loc, rem, opts)
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionDownload {
			t.Fatalf("expected Download on ETag change, got %+v", res.Actions)
		}
	})
}

func TestCryptModeIndependentTracking(t *testing.T) {
	opts := defaultTestOpts()
	opts.Caps.CryptEnabled = true

	// Plaintext is 100 bytes ("plain-h1"), ciphertext is 148 bytes ("cipher-h1").
	base := map[string]BaselineEntry{
		"secret.bin": {
			RelPath:         "secret.bin",
			EntryType:       EntryFile,
			Size:            100,
			LocalModTimeNs:  1000 * int64(time.Second),
			LocalDev:        1,
			LocalIno:        42,
			LocalHashAlgo:   "sha256",
			LocalHash:       "plain-h1",
			RemoteID:        "rid-1",
			RemoteSize:      148, // 32B header + 100B + 16B MAC
			RemoteModTimeNs: 1000 * int64(time.Second),
			RemoteHashAlgo:  "sha256",
			RemoteHash:      "cipher-h1",
			RemoteETag:      "ce-1",
		},
	}

	t.Run("unchanged_crypt_emits_zero_actions", func(t *testing.T) {
		loc := map[string]LocalEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, Size: 100, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 42, HashAlgo: "sha256", Hash: "plain-h1"},
		}
		rem := map[string]RemoteEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, RemoteID: "rid-1", Size: 148, ModTimeNs: 1000 * int64(time.Second), HashAlgo: "sha256", Hash: "cipher-h1", ETag: "ce-1"},
		}
		res := ComputeDiff(base, loc, rem, opts)
		if len(res.Actions) != 0 {
			t.Fatalf("expected 0 actions for unchanged crypt entry, got %+v", res.Actions)
		}
	})

	t.Run("local_modified_to_match_remote_ciphertext_size_still_detected", func(t *testing.T) {
		// Local plaintext grew from 100 -> 148 (happens to match base.RemoteSize!).
		loc := map[string]LocalEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, Size: 148, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 42, HashAlgo: "sha256", Hash: "plain-h2"},
		}
		rem := map[string]RemoteEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, RemoteID: "rid-1", Size: 148, ModTimeNs: 1000 * int64(time.Second), HashAlgo: "sha256", Hash: "cipher-h1", ETag: "ce-1"},
		}
		res := ComputeDiff(base, loc, rem, opts)
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionUpload {
			t.Fatalf("expected Upload when local plaintext changed, got %+v", res.Actions)
		}
	})

	t.Run("remote_ciphertext_reencrypted_detected", func(t *testing.T) {
		loc := map[string]LocalEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, Size: 100, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 42, HashAlgo: "sha256", Hash: "plain-h1"},
		}
		rem := map[string]RemoteEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, RemoteID: "rid-1", Size: 148, ModTimeNs: 1000 * int64(time.Second), HashAlgo: "sha256", Hash: "cipher-h2", ETag: "ce-2"},
		}
		res := ComputeDiff(base, loc, rem, opts)
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionDownload {
			t.Fatalf("expected Download when remote ciphertext hash changed, got %+v", res.Actions)
		}
	})

	t.Run("create_create_under_crypt_never_cross_compares_and_triggers_conflict", func(t *testing.T) {
		// Even if sizes & hashes artificially looked identical, CryptEnabled MUST NOT cross-compare!
		loc := map[string]LocalEntry{
			"both.bin": {RelPath: "both.bin", EntryType: EntryFile, Size: 32, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 9, HashAlgo: "sha256", Hash: "abc"},
		}
		rem := map[string]RemoteEntry{
			"both.bin": {RelPath: "both.bin", EntryType: EntryFile, RemoteID: "r9", Size: 32, ModTimeNs: 1000 * int64(time.Second), HashAlgo: "sha256", Hash: "abc"},
		}
		res := ComputeDiff(nil, loc, rem, opts)
		if len(res.Conflicts) != 1 || len(res.Actions) != 1 || res.Actions[0].Type != ActionConflictKeepBoth {
			t.Fatalf("expected conflict_keep_both under crypt C vs C, got actions=%+v conflicts=%+v", res.Actions, res.Conflicts)
		}
	})
}

func TestBidirectionalMatrix(t *testing.T) {
	tests := []struct {
		name            string
		conflictPolicy  ConflictPolicy
		deletePolicy    DeletePolicy
		base            map[string]BaselineEntry
		local           map[string]LocalEntry
		remote          map[string]RemoteEntry
		wantActionTypes []ActionType
		wantConflicts   int
		wantConflictTyp ConflictType
		wantBaseDel     int
		wantBaseUpd     int
	}{
		{
			name:   "U_vs_U_noop",
			base:   map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			local:  map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "h1", 1)},
			remote: map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")},
		},
		{
			name:            "C_vs_None_upload",
			local:           map[string]LocalEntry{"new.txt": locFile("new.txt", 10, 100, "h1", 1)},
			wantActionTypes: []ActionType{ActionUpload},
		},
		{
			name:            "M_vs_U_upload",
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 20, 200, "h2", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")},
			wantActionTypes: []ActionType{ActionUpload},
		},
		{
			name:            "None_vs_C_download",
			remote:          map[string]RemoteEntry{"new.txt": remFile("new.txt", 10, 100, "h1", "r1")},
			wantActionTypes: []ActionType{ActionDownload},
		},
		{
			name:            "U_vs_M_download",
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "h1", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 30, 200, "h2", "r1")},
			wantActionTypes: []ActionType{ActionDownload},
		},
		{
			name:            "D_vs_U_propagate_deletes_remote",
			deletePolicy:    DeletePropagate,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")},
			wantActionTypes: []ActionType{ActionDeleteRemote},
		},
		{
			name:            "D_vs_U_trash_local_still_deletes_remote",
			deletePolicy:    DeleteTrashLocal,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")},
			wantActionTypes: []ActionType{ActionDeleteRemote},
		},
		{
			name:         "D_vs_U_ignore_delete",
			deletePolicy: DeleteIgnore,
			base:         map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			remote:       map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")},
		},
		{
			name:            "U_vs_D_propagate_deletes_local",
			deletePolicy:    DeletePropagate,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "h1", 1)},
			wantActionTypes: []ActionType{ActionDeleteLocal},
		},
		{
			name:            "U_vs_D_trash_local_moves_to_trash",
			deletePolicy:    DeleteTrashLocal,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "h1", 1)},
			wantActionTypes: []ActionType{ActionTrashLocal},
		},
		{
			name:         "U_vs_D_ignore_delete",
			deletePolicy: DeleteIgnore,
			base:         map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			local:        map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "h1", 1)},
		},
		{
			name:        "D_vs_D_cleans_baseline",
			base:        map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 1, "r1")},
			wantBaseDel: 1,
		},
		{
			name:        "C_vs_C_identical_content_merges_baseline",
			local:       map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "same", 1)},
			remote:      map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 105, "same", "r1")},
			wantBaseUpd: 1,
		},
		{
			name:            "C_vs_C_different_keep_both",
			conflictPolicy:  ConflictKeepBothRenameLocal,
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "hL", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 12, 105, "hR", "r1")},
			wantActionTypes: []ActionType{ActionConflictKeepBoth},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeCreateCreate,
		},
		{
			name:            "M_vs_M_different_keep_both",
			conflictPolicy:  ConflictKeepBothRenameLocal,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 11, 200, "hL", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 12, 205, "hR", "r1")},
			wantActionTypes: []ActionType{ActionConflictKeepBoth},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyModify,
		},
		{
			name:            "M_vs_M_local_wins",
			conflictPolicy:  ConflictLocalWins,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 11, 200, "hL", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 12, 205, "hR", "r1")},
			wantActionTypes: []ActionType{ActionUpload},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyModify,
		},
		{
			name:            "M_vs_M_remote_wins",
			conflictPolicy:  ConflictRemoteWins,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 11, 200, "hL", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 12, 205, "hR", "r1")},
			wantActionTypes: []ActionType{ActionDownload},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyModify,
		},
		{
			name:            "M_vs_M_skip",
			conflictPolicy:  ConflictSkip,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 11, 200, "hL", 1)},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 12, 205, "hR", "r1")},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyModify,
		},
		{
			name:            "M_vs_D_default_preserves_modified_local",
			conflictPolicy:  ConflictKeepBothRenameLocal,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 15, 200, "hL", 1)},
			wantActionTypes: []ActionType{ActionUpload},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyDelete,
		},
		{
			name:            "M_vs_D_remote_wins_deletes_local",
			conflictPolicy:  ConflictRemoteWins,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 15, 200, "hL", 1)},
			wantActionTypes: []ActionType{ActionDeleteLocal},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyDelete,
		},
		{
			name:            "D_vs_M_default_preserves_modified_remote",
			conflictPolicy:  ConflictKeepBothRenameLocal,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 15, 200, "hR", "r1")},
			wantActionTypes: []ActionType{ActionDownload},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyDelete,
		},
		{
			name:            "M_vs_D_remote_wins_respects_ignore_delete",
			conflictPolicy:  ConflictRemoteWins,
			deletePolicy:    DeleteIgnore,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			local:           map[string]LocalEntry{"a.txt": locFile("a.txt", 15, 200, "hL", 1)},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyDelete,
		},
		{
			name:            "D_vs_M_local_wins_respects_ignore_delete",
			conflictPolicy:  ConflictLocalWins,
			deletePolicy:    DeleteIgnore,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 15, 200, "hR", "r1")},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyDelete,
		},
		{
			name:            "D_vs_M_local_wins_deletes_remote",
			conflictPolicy:  ConflictLocalWins,
			base:            map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h0", 1, "r1")},
			remote:          map[string]RemoteEntry{"a.txt": remFile("a.txt", 15, 200, "hR", "r1")},
			wantActionTypes: []ActionType{ActionDeleteRemote},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeModifyDelete,
		},
		{
			name:           "TypeMismatch_file_vs_dir_keep_both",
			conflictPolicy: ConflictKeepBothRenameLocal,
			local:          map[string]LocalEntry{"item": locFile("item", 10, 100, "hL", 1)},
			remote: map[string]RemoteEntry{
				"item":       {RelPath: "item", EntryType: EntryDir, RemoteID: "rd1"},
				"item/x.txt": remFile("item/x.txt", 5, 100, "hx", "r2"),
			},
			wantActionTypes: []ActionType{ActionConflictKeepBoth},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeTypeMismatch,
		},
		{
			name:           "TypeMismatch_dir_vs_file_keep_both",
			conflictPolicy: ConflictKeepBothRenameLocal,
			local: map[string]LocalEntry{
				"item":       {RelPath: "item", EntryType: EntryDir, Dev: 1, Ino: 10},
				"item/x.txt": locFile("item/x.txt", 5, 100, "hx", 11),
			},
			remote:          map[string]RemoteEntry{"item": remFile("item", 10, 100, "hR", "r1")},
			wantActionTypes: []ActionType{ActionConflictKeepBoth},
			wantConflicts:   1,
			wantConflictTyp: ConflictTypeTypeMismatch,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := defaultTestOpts()
			if tc.conflictPolicy != "" {
				opts.ConflictPolicy = tc.conflictPolicy
			}
			if tc.deletePolicy != "" {
				opts.DeletePolicy = tc.deletePolicy
			}
			res := ComputeDiff(tc.base, tc.local, tc.remote, opts)
			if len(res.Actions) != len(tc.wantActionTypes) {
				t.Fatalf("got %d actions %+v, want %v", len(res.Actions), res.Actions, tc.wantActionTypes)
			}
			for i, wt := range tc.wantActionTypes {
				if res.Actions[i].Type != wt {
					t.Errorf("action[%d].Type = %q, want %q", i, res.Actions[i].Type, wt)
				}
			}
			if len(res.Conflicts) != tc.wantConflicts {
				t.Fatalf("got %d conflicts %+v, want %d", len(res.Conflicts), res.Conflicts, tc.wantConflicts)
			}
			if tc.wantConflicts > 0 && res.Conflicts[0].ConflictType != tc.wantConflictTyp {
				t.Errorf("conflict type = %q, want %q", res.Conflicts[0].ConflictType, tc.wantConflictTyp)
			}
			if len(res.BaselineDeletes) != tc.wantBaseDel {
				t.Errorf("got %d baseline deletes, want %d", len(res.BaselineDeletes), tc.wantBaseDel)
			}
			if len(res.BaselineUpdates) != tc.wantBaseUpd {
				t.Errorf("got %d baseline updates, want %d", len(res.BaselineUpdates), tc.wantBaseUpd)
			}
		})
	}
}

func TestSingleDirectionModes(t *testing.T) {
	t.Run("upload_only_never_mutates_local", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Mode = ModeUploadOnly
		opts.ConflictPolicy = ConflictSkip

		base := map[string]BaselineEntry{
			"del_local.txt":  baseFile("del_local.txt", 10, 100, "h1", 1, "r1"),
			"del_remote.txt": baseFile("del_remote.txt", 10, 100, "h2", 2, "r2"),
			"mod_remote.txt": baseFile("mod_remote.txt", 10, 100, "h3", 3, "r3"),
			"mod_local.txt":  baseFile("mod_local.txt", 10, 100, "h4", 4, "r4"),
			"moved_src.txt":  baseFile("moved_src.txt", 10, 100, "h5", 5, "r5"),
		}
		local := map[string]LocalEntry{
			"created_local.txt": locFile("created_local.txt", 10, 100, "h0", 10),
			"del_remote.txt":    locFile("del_remote.txt", 10, 100, "h2", 2),
			"mod_remote.txt":    locFile("mod_remote.txt", 10, 100, "h3", 3),
			"mod_local.txt":     locFile("mod_local.txt", 25, 200, "h4b", 4),
			"moved_dst.txt":     locFile("moved_dst.txt", 10, 100, "h5", 5),
		}
		remote := map[string]RemoteEntry{
			"created_remote.txt": remFile("created_remote.txt", 10, 100, "hr", "rr"),
			"del_local.txt":      remFile("del_local.txt", 10, 100, "h1", "r1"),
			"mod_remote.txt":     remFile("mod_remote.txt", 99, 200, "h3b", "r3"),
			"mod_local.txt":      remFile("mod_local.txt", 10, 100, "h4", "r4"),
			"moved_src.txt":      remFile("moved_src.txt", 10, 100, "h5", "r5"),
		}

		res := ComputeDiff(base, local, remote, opts)
		for _, a := range res.Actions {
			if a.Type == ActionDownload || a.Type == ActionMkdirLocal || a.Type == ActionMoveLocal ||
				a.Type == ActionDeleteLocal || a.Type == ActionTrashLocal || a.Type == ActionConflictKeepBoth {
				t.Fatalf("upload_only emitted forbidden local action: %+v", a)
			}
		}
		// Expect: MoveRemote(moved_src->moved_dst), Upload(created_local), Upload(mod_local), DeleteRemote(del_local)
		// And conflict skipped on mod_remote.txt.
		if len(res.Actions) != 4 {
			t.Fatalf("expected 4 actions, got %+v", res.Actions)
		}
		if len(res.Conflicts) != 1 || res.Conflicts[0].RelPath != "mod_remote.txt" || res.Conflicts[0].ResolutionApplied != "skipped" {
			t.Fatalf("expected skipped conflict on mod_remote.txt, got %+v", res.Conflicts)
		}

		// With ConflictLocalWins, mod_remote.txt should be overwritten by Upload.
		opts.ConflictPolicy = ConflictLocalWins
		res2 := ComputeDiff(base, local, remote, opts)
		foundModRemoteUpload := false
		for _, a := range res2.Actions {
			if a.RelPath == "mod_remote.txt" && a.Type == ActionUpload {
				foundModRemoteUpload = true
			}
		}
		if !foundModRemoteUpload {
			t.Fatalf("expected Upload for mod_remote.txt under upload_only+local_wins, got %+v", res2.Actions)
		}
	})

	t.Run("download_only_never_mutates_remote", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Mode = ModeDownloadOnly
		opts.ConflictPolicy = ConflictSkip
		opts.DeletePolicy = DeleteTrashLocal

		base := map[string]BaselineEntry{
			"del_remote.txt": baseFile("del_remote.txt", 10, 100, "h1", 1, "r1"),
			"del_local.txt":  baseFile("del_local.txt", 10, 100, "h2", 2, "r2"),
			"mod_local.txt":  baseFile("mod_local.txt", 10, 100, "h3", 3, "r3"),
			"mod_remote.txt": baseFile("mod_remote.txt", 10, 100, "h4", 4, "r4"),
			"rmove_src.txt":  baseFile("rmove_src.txt", 10, 100, "h5", 5, "r5"),
		}
		local := map[string]LocalEntry{
			"created_local.txt": locFile("created_local.txt", 10, 100, "hl", 10),
			"del_remote.txt":    locFile("del_remote.txt", 10, 100, "h1", 1),
			"mod_local.txt":     locFile("mod_local.txt", 99, 200, "h3b", 3),
			"mod_remote.txt":    locFile("mod_remote.txt", 10, 100, "h4", 4),
			"rmove_src.txt":     locFile("rmove_src.txt", 10, 100, "h5", 5),
		}
		remote := map[string]RemoteEntry{
			"created_remote.txt": remFile("created_remote.txt", 10, 100, "hr", "rr"),
			"del_local.txt":      remFile("del_local.txt", 10, 100, "h2", "r2"),
			"mod_local.txt":      remFile("mod_local.txt", 10, 100, "h3", "r3"),
			"mod_remote.txt":     remFile("mod_remote.txt", 25, 200, "h4b", "r4"),
			"rmove_dst.txt":      remFile("rmove_dst.txt", 10, 100, "h5", "r5"),
		}

		res := ComputeDiff(base, local, remote, opts)
		for _, a := range res.Actions {
			if a.Type == ActionUpload || a.Type == ActionMkdirRemote || a.Type == ActionMoveRemote ||
				a.Type == ActionDeleteRemote || a.Type == ActionConflictKeepBoth {
				t.Fatalf("download_only emitted forbidden remote action: %+v", a)
			}
		}
		// Expect: MoveLocal(rmove_src->rmove_dst), Download(created_remote), Download(mod_remote), TrashLocal(del_remote)
		if len(res.Actions) != 4 {
			t.Fatalf("expected 4 actions, got %+v", res.Actions)
		}
		if res.Actions[3].Type != ActionTrashLocal || res.Actions[3].TargetPath != ".opensync_trash/del_remote.txt" {
			t.Fatalf("expected TrashLocal for del_remote.txt, got %+v", res.Actions[3])
		}
	})
}

func TestMoveCoalescingAndCycleBreaking(t *testing.T) {
	t.Run("local_rename_by_dev_ino", func(t *testing.T) {
		base := map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 42, "r1")}
		local := map[string]LocalEntry{"b.txt": locFile("b.txt", 10, 100, "h1", 42)}
		remote := map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")}

		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionMoveRemote || res.Actions[0].RelPath != "a.txt" || res.Actions[0].TargetPath != "b.txt" {
			t.Fatalf("expected MoveRemote a.txt->b.txt, got %+v", res.Actions)
		}

		// When backend does NOT support server move -> fallback Upload(b.txt) + DeleteRemote(a.txt).
		optsNoMove := defaultTestOpts()
		optsNoMove.Caps.SupportsServerMove = false
		res2 := ComputeDiff(base, local, remote, optsNoMove)
		if len(res2.Actions) != 2 || res2.Actions[0].Type != ActionUpload || res2.Actions[1].Type != ActionDeleteRemote {
			t.Fatalf("expected Upload+DeleteRemote fallback, got %+v", res2.Actions)
		}
	})

	t.Run("local_rename_with_edit_falls_back_to_upload_and_delete", func(t *testing.T) {
		base := map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 42, "r1")}
		local := map[string]LocalEntry{"b.txt": locFile("b.txt", 99, 200, "h2", 42)}
		remote := map[string]RemoteEntry{"a.txt": remFile("a.txt", 10, 100, "h1", "r1")}

		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Actions) != 2 || res.Actions[0].Type != ActionUpload || res.Actions[0].RelPath != "b.txt" || res.Actions[1].Type != ActionDeleteRemote || res.Actions[1].RelPath != "a.txt" {
			t.Fatalf("expected Upload(b.txt)+DeleteRemote(a.txt) for move+edit, got %+v", res.Actions)
		}
	})

	t.Run("remote_rename_by_file_id", func(t *testing.T) {
		base := map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 42, "rid-99")}
		local := map[string]LocalEntry{"a.txt": locFile("a.txt", 10, 100, "h1", 42)}
		remote := map[string]RemoteEntry{"dir/b.txt": remFile("dir/b.txt", 10, 100, "h1", "rid-99")}

		res := ComputeDiff(base, local, remote, defaultTestOpts())
		// Phase 10 MkdirLocal("dir"), Phase 20 MoveLocal("a.txt" -> "dir/b.txt")
		if len(res.Actions) != 2 || res.Actions[0].Type != ActionMkdirLocal || res.Actions[0].RelPath != "dir" ||
			res.Actions[1].Type != ActionMoveLocal || res.Actions[1].RelPath != "a.txt" || res.Actions[1].TargetPath != "dir/b.txt" {
			t.Fatalf("expected MkdirLocal+MoveLocal, got %+v", res.Actions)
		}
	})

	t.Run("local_move_with_concurrent_remote_edit_preserves_both", func(t *testing.T) {
		base := map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 42, "r1")}
		local := map[string]LocalEntry{"b.txt": locFile("b.txt", 10, 100, "h1", 42)}
		remote := map[string]RemoteEntry{"a.txt": remFile("a.txt", 55, 200, "h-rem-edit", "r1")}

		res := ComputeDiff(base, local, remote, defaultTestOpts())
		// Must NOT move away remote's edited a.txt; must Download(a.txt) + Upload(b.txt)!
		if len(res.Actions) != 2 ||
			res.Actions[0].Type != ActionDownload || res.Actions[0].RelPath != "a.txt" ||
			res.Actions[1].Type != ActionUpload || res.Actions[1].RelPath != "b.txt" {
			t.Fatalf("expected Download(a.txt)+Upload(b.txt), got %+v", res.Actions)
		}
	})

	t.Run("both_sides_same_move_converges_without_transfer", func(t *testing.T) {
		base := map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 42, "r1")}
		local := map[string]LocalEntry{"b.txt": locFile("b.txt", 10, 100, "h1", 42)}
		remote := map[string]RemoteEntry{"b.txt": remFile("b.txt", 10, 100, "h1", "r1")}

		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Actions) != 0 {
			t.Fatalf("expected 0 actions for identical dual move, got %+v", res.Actions)
		}
		if len(res.BaselineDeletes) != 1 || res.BaselineDeletes[0] != "a.txt" ||
			len(res.BaselineUpdates) != 1 || res.BaselineUpdates[0].RelPath != "b.txt" {
			t.Fatalf("unexpected baseline adjustments: del=%v upd=%+v", res.BaselineDeletes, res.BaselineUpdates)
		}
	})

	t.Run("both_sides_divergent_move_keeps_both", func(t *testing.T) {
		base := map[string]BaselineEntry{"a.txt": baseFile("a.txt", 10, 100, "h1", 42, "r1")}
		local := map[string]LocalEntry{"b.txt": locFile("b.txt", 10, 100, "h1", 42)}
		remote := map[string]RemoteEntry{"c.txt": remFile("c.txt", 10, 100, "h1", "r1")}

		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Conflicts) != 1 || res.Conflicts[0].ConflictType != ConflictTypeMoveMove {
			t.Fatalf("expected move_move conflict, got %+v", res.Conflicts)
		}
		if len(res.Actions) != 2 ||
			res.Actions[0].Type != ActionUpload || res.Actions[0].RelPath != "b.txt" ||
			res.Actions[1].Type != ActionDownload || res.Actions[1].RelPath != "c.txt" {
			t.Fatalf("expected Upload(b.txt)+Download(c.txt), got %+v", res.Actions)
		}
	})

	t.Run("move_chain_executes_in_reverse_order", func(t *testing.T) {
		base := map[string]BaselineEntry{
			"a.txt": baseFile("a.txt", 10, 100, "ha", 1, "ra"),
			"b.txt": baseFile("b.txt", 20, 100, "hb", 2, "rb"),
		}
		// Local did: b->c, then a->b.
		local := map[string]LocalEntry{
			"b.txt": locFile("b.txt", 10, 100, "ha", 1),
			"c.txt": locFile("c.txt", 20, 100, "hb", 2),
		}
		remote := map[string]RemoteEntry{
			"a.txt": remFile("a.txt", 10, 100, "ha", "ra"),
			"b.txt": remFile("b.txt", 20, 100, "hb", "rb"),
		}
		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Actions) != 2 {
			t.Fatalf("expected 2 moves, got %+v", res.Actions)
		}
		if res.Actions[0].RelPath != "b.txt" || res.Actions[0].TargetPath != "c.txt" ||
			res.Actions[1].RelPath != "a.txt" || res.Actions[1].TargetPath != "b.txt" {
			t.Fatalf("expected reverse chain order (b->c then a->b), got %+v", res.Actions)
		}
	})

	t.Run("swap_cycle_2way_broken_with_temp_path", func(t *testing.T) {
		base := map[string]BaselineEntry{
			"a.txt": baseFile("a.txt", 10, 100, "ha", 1, "ra"),
			"b.txt": baseFile("b.txt", 20, 100, "hb", 2, "rb"),
		}
		local := map[string]LocalEntry{
			"a.txt": locFile("a.txt", 20, 100, "hb", 2),
			"b.txt": locFile("b.txt", 10, 100, "ha", 1),
		}
		remote := map[string]RemoteEntry{
			"a.txt": remFile("a.txt", 10, 100, "ha", "ra"),
			"b.txt": remFile("b.txt", 20, 100, "hb", "rb"),
		}
		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Actions) != 3 {
			t.Fatalf("expected 3 temp-broken swap moves, got %+v", res.Actions)
		}
		a0, a1, a2 := res.Actions[0], res.Actions[1], res.Actions[2]
		if !a0.IsTempMove || a0.RelPath != "a.txt" || !strings.HasPrefix(a0.TargetPath, TempPrefix+"swap.") {
			t.Fatalf("unexpected swap leg 0: %+v", a0)
		}
		if a1.RelPath != "b.txt" || a1.TargetPath != "a.txt" {
			t.Fatalf("unexpected swap leg 1: %+v", a1)
		}
		if !a2.FromTempMove || a2.RelPath != a0.TargetPath || a2.TargetPath != "b.txt" || a2.OriginalSource != "a.txt" {
			t.Fatalf("unexpected swap leg 2: %+v", a2)
		}
	})

	t.Run("swap_cycle_3way_broken_with_temp_path", func(t *testing.T) {
		base := map[string]BaselineEntry{
			"a.txt": baseFile("a.txt", 10, 100, "ha", 1, "ra"),
			"b.txt": baseFile("b.txt", 20, 100, "hb", 2, "rb"),
			"c.txt": baseFile("c.txt", 30, 100, "hc", 3, "rc"),
		}
		// Remote rotated: a->b, b->c, c->a.
		local := map[string]LocalEntry{
			"a.txt": locFile("a.txt", 10, 100, "ha", 1),
			"b.txt": locFile("b.txt", 20, 100, "hb", 2),
			"c.txt": locFile("c.txt", 30, 100, "hc", 3),
		}
		remote := map[string]RemoteEntry{
			"b.txt": remFile("b.txt", 10, 100, "ha", "ra"),
			"c.txt": remFile("c.txt", 20, 100, "hb", "rb"),
			"a.txt": remFile("a.txt", 30, 100, "hc", "rc"),
		}
		res := ComputeDiff(base, local, remote, defaultTestOpts())
		if len(res.Actions) != 4 {
			t.Fatalf("expected 4 moves for 3-way cycle, got %+v", res.Actions)
		}
		// Must be: a->tmp, c->a, b->c, tmp->b.
		tmp := res.Actions[0].TargetPath
		want := [][2]string{{"a.txt", tmp}, {"c.txt", "a.txt"}, {"b.txt", "c.txt"}, {tmp, "b.txt"}}
		for i, w := range want {
			if res.Actions[i].Type != ActionMoveLocal || res.Actions[i].RelPath != w[0] || res.Actions[i].TargetPath != w[1] {
				t.Fatalf("leg[%d] = (%s -> %s), want (%s -> %s)", i, res.Actions[i].RelPath, res.Actions[i].TargetPath, w[0], w[1])
			}
		}
	})

	t.Run("case_only_rename_on_case_insensitive_remote_uses_2step_temp", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Caps.CaseInsensitive = true
		base := map[string]BaselineEntry{
			"pics":           {RelPath: "pics", EntryType: EntryDir, RemoteID: "rdir"},
			"pics/Photo.JPG": baseFile("pics/Photo.JPG", 100, 100, "hp", 7, "r7"),
		}
		local := map[string]LocalEntry{
			"pics":           {RelPath: "pics", EntryType: EntryDir, Dev: 1, Ino: 6},
			"pics/photo.jpg": locFile("pics/photo.jpg", 100, 100, "hp", 7),
		}
		remote := map[string]RemoteEntry{
			"pics":           {RelPath: "pics", EntryType: EntryDir, RemoteID: "rdir"},
			"pics/Photo.JPG": remFile("pics/Photo.JPG", 100, 100, "hp", "r7"),
		}

		res := ComputeDiff(base, local, remote, opts)
		if len(res.Actions) != 2 {
			t.Fatalf("expected 2-step temp move for case-only rename, got %+v", res.Actions)
		}
		if res.Actions[0].Type != ActionMoveRemote || !res.Actions[0].IsTempMove || res.Actions[0].RelPath != "pics/Photo.JPG" ||
			!strings.HasPrefix(res.Actions[0].TargetPath, "pics/"+TempPrefix+"swap.") {
			t.Fatalf("unexpected leg 0: %+v", res.Actions[0])
		}
		if res.Actions[1].Type != ActionMoveRemote || !res.Actions[1].FromTempMove ||
			res.Actions[1].RelPath != res.Actions[0].TargetPath || res.Actions[1].TargetPath != "pics/photo.jpg" {
			t.Fatalf("unexpected leg 1: %+v", res.Actions[1])
		}
	})

	t.Run("case_only_rename_with_edit_on_case_insensitive_remote_defers_upload_past_delete", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Caps.CaseInsensitive = true
		base := map[string]BaselineEntry{"Photo.JPG": baseFile("Photo.JPG", 100, 100, "hp1", 7, "r7")}
		local := map[string]LocalEntry{"photo.jpg": locFile("photo.jpg", 200, 200, "hp2", 7)}
		remote := map[string]RemoteEntry{"Photo.JPG": remFile("Photo.JPG", 100, 100, "hp1", "r7")}

		res := ComputeDiff(base, local, remote, opts)
		// Pass 1 MUST only delete Photo.JPG and defer Upload(photo.jpg) so Phase 40 cannot delete the new upload!
		if len(res.Actions) != 1 || res.Actions[0].Type != ActionDeleteRemote || res.Actions[0].RelPath != "Photo.JPG" {
			t.Fatalf("expected only DeleteRemote(Photo.JPG) in Pass 1, got %+v", res.Actions)
		}
	})

	t.Run("case_insensitive_cross_side_collision_renames_local_copy", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Caps.CaseInsensitive = true
		local := map[string]LocalEntry{
			"Report.txt": locFile("Report.txt", 10, 100, "hl", 1),
		}
		remote := map[string]RemoteEntry{
			"report.txt": remFile("report.txt", 20, 100, "hr", "rr"),
		}
		res := ComputeDiff(nil, local, remote, opts)
		if len(res.Conflicts) != 1 || res.Conflicts[0].ResolutionApplied != "keep_both_rename_local" {
			t.Fatalf("expected keep_both_rename_local conflict, got %+v", res.Conflicts)
		}
		// Expect MoveLocal(Report.txt -> Report.conflict-....txt), Upload(copy), Download(report.txt).
		if len(res.Actions) != 3 || res.Actions[0].Type != ActionMoveLocal || res.Actions[1].Type != ActionUpload || res.Actions[2].Type != ActionDownload {
			t.Fatalf("expected MoveLocal+Upload+Download, got %+v", res.Actions)
		}
	})

	t.Run("mkdir_blocked_by_phase20_move_source_is_deferred", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Caps.CaseInsensitive = true
		base := map[string]BaselineEntry{
			"archive": baseFile("archive", 10, 100, "ha", 5, "ra"),
		}
		local := map[string]LocalEntry{
			"work":           {RelPath: "work", EntryType: EntryDir, Dev: 1, Ino: 20},
			"work/moved":     locFile("work/moved", 10, 100, "ha", 5),
			"Archive":        {RelPath: "Archive", EntryType: EntryDir, Dev: 1, Ino: 21},
			"Archive/in.txt": locFile("Archive/in.txt", 5, 200, "hi", 22),
		}
		remote := map[string]RemoteEntry{
			"archive": remFile("archive", 10, 100, "ha", "ra"),
		}
		res := ComputeDiff(base, local, remote, opts)
		for _, a := range res.Actions {
			if a.RelPath == "Archive" || a.RelPath == "Archive/in.txt" {
				t.Fatalf("expected Archive and its child to be deferred until archive moves away, got %+v", res.Actions)
			}
		}
	})
}

func TestFivePhaseTopologicalOrderAndDirSafety(t *testing.T) {
	base := map[string]BaselineEntry{
		"old":           {RelPath: "old", EntryType: EntryDir},
		"old/sub":       {RelPath: "old/sub", EntryType: EntryDir},
		"old/sub/f.txt": baseFile("old/sub/f.txt", 10, 100, "hf", 1, "rf"),
		"mv_src.txt":    baseFile("mv_src.txt", 20, 100, "hm", 2, "rm"),
		"keepdir":       {RelPath: "keepdir", EntryType: EntryDir},
	}
	local := map[string]LocalEntry{
		"a":              {RelPath: "a", EntryType: EntryDir, Dev: 1, Ino: 10},
		"a/b":            {RelPath: "a/b", EntryType: EntryDir, Dev: 1, Ino: 11},
		"a/b/c":          {RelPath: "a/b/c", EntryType: EntryDir, Dev: 1, Ino: 12},
		"a/b/c/file.txt": locFile("a/b/c/file.txt", 30, 200, "hnew", 13),
		"mv_dst.txt":     locFile("mv_dst.txt", 20, 100, "hm", 2),
		// Notice local deleted "old", "old/sub", "old/sub/f.txt", AND deleted "keepdir"
	}
	remote := map[string]RemoteEntry{
		"old":             {RelPath: "old", EntryType: EntryDir, RemoteID: "ro"},
		"old/sub":         {RelPath: "old/sub", EntryType: EntryDir, RemoteID: "ros"},
		"old/sub/f.txt":   remFile("old/sub/f.txt", 10, 100, "hf", "rf"),
		"mv_src.txt":      remFile("mv_src.txt", 20, 100, "hm", "rm"),
		"keepdir":         {RelPath: "keepdir", EntryType: EntryDir, RemoteID: "rk"},
		"keepdir/new.txt": remFile("keepdir/new.txt", 15, 200, "hkn", "rkn"),
	}

	res := ComputeDiff(base, local, remote, defaultTestOpts())

	// Verify strict monotonic phase order 10 <= 20 <= 30 <= 40 <= 50.
	prevPhase := ActionPhase(0)
	for i, a := range res.Actions {
		if a.Phase < prevPhase {
			t.Fatalf("phase order violated at index %d: %+v after phase %d", i, a, prevPhase)
		}
		prevPhase = a.Phase
	}

	// Verify mkdir shallowest-first (a, a/b, a/b/c; plus keepdir local).
	var mkdirRem []string
	var rmdirRem []string
	for _, a := range res.Actions {
		if a.Phase == PhaseMkdir && a.Type == ActionMkdirRemote {
			mkdirRem = append(mkdirRem, a.RelPath)
		}
		if a.Phase == PhaseRmdir && a.Type == ActionDeleteRemote {
			rmdirRem = append(rmdirRem, a.RelPath)
		}
		if a.RelPath == "keepdir" && a.Type == ActionDeleteRemote {
			t.Fatalf("must NOT rmdir keepdir while keepdir/new.txt survives on remote!")
		}
	}
	if strings.Join(mkdirRem, ",") != "a,a/b,a/b/c" {
		t.Fatalf("expected shallowest-first mkdir remote a,a/b,a/b/c, got %v", mkdirRem)
	}
	if strings.Join(rmdirRem, ",") != "old/sub,old" {
		t.Fatalf("expected deepest-first rmdir remote old/sub,old, got %v", rmdirRem)
	}
}

func TestCaseInsensitiveEmptyDirectoryLocalWinsConverges(t *testing.T) {
	opts := defaultTestOpts()
	opts.Caps.CaseInsensitive = true
	opts.ConflictPolicy = ConflictLocalWins
	local := map[string]LocalEntry{
		"Docs": {RelPath: "Docs", EntryType: EntryDir, Dev: 1, Ino: 10},
	}
	remote := map[string]RemoteEntry{
		"docs": {RelPath: "docs", EntryType: EntryDir, RemoteID: "docs-id"},
	}

	first := ComputeDiff(nil, local, remote, opts)
	if len(first.Conflicts) != 1 || first.Conflicts[0].ResolutionApplied != "local_wins" {
		t.Fatalf("expected one applied local_wins conflict, got %+v", first.Conflicts)
	}
	if len(first.Actions) != 2 || first.Actions[0].Type != ActionMoveRemote || !first.Actions[0].IsTempMove ||
		first.Actions[1].Type != ActionMoveRemote || !first.Actions[1].FromTempMove || first.Actions[1].TargetPath != "Docs" {
		t.Fatalf("expected remote docs -> temp -> Docs, got %+v", first.Actions)
	}
	if len(first.BaselineUpdates) != 0 || len(first.BaselineDeletes) != 0 {
		t.Fatalf("move convergence should be committed by the move action, got baseline updates=%+v deletes=%v", first.BaselineUpdates, first.BaselineDeletes)
	}

	// Model the executor's completed move and baseline commit before the next scan.
	movedRemote := map[string]RemoteEntry{
		"Docs": {RelPath: "Docs", EntryType: EntryDir, RemoteID: "docs-id"},
	}
	baseline := map[string]BaselineEntry{
		"Docs": mergeBaseline("Docs", BaselineEntry{}, false, local["Docs"], movedRemote["Docs"], opts.Now),
	}
	second := ComputeDiff(baseline, local, movedRemote, opts)
	if len(second.Actions) != 0 || len(second.Conflicts) != 0 || len(second.BaselineUpdates) != 0 || len(second.BaselineDeletes) != 0 {
		t.Fatalf("expected second pass to converge after the move, got actions=%+v conflicts=%+v updates=%+v deletes=%v",
			second.Actions, second.Conflicts, second.BaselineUpdates, second.BaselineDeletes)
	}
}

func TestCaseInsensitiveNonEmptyDirectoryLocalWinsRemainsPending(t *testing.T) {
	opts := defaultTestOpts()
	opts.Caps.CaseInsensitive = true
	opts.ConflictPolicy = ConflictLocalWins
	local := map[string]LocalEntry{
		"Docs":   {RelPath: "Docs", EntryType: EntryDir, Dev: 1, Ino: 10},
		"Docs/a": locFile("Docs/a", 1, 100, "ha", 11),
	}
	remote := map[string]RemoteEntry{
		"docs":   {RelPath: "docs", EntryType: EntryDir, RemoteID: "docs-id"},
		"docs/b": remFile("docs/b", 1, 100, "hb", "b-id"),
	}

	res := ComputeDiff(nil, local, remote, opts)
	if len(res.Actions) != 0 {
		t.Fatalf("non-empty directory collision must remain pending without unsafe actions, got %+v", res.Actions)
	}
	if len(res.Conflicts) != 1 || res.Conflicts[0].ResolutionApplied != "skipped" {
		t.Fatalf("expected one explicit skipped conflict, got %+v", res.Conflicts)
	}
}

func TestCaseInsensitiveDirectoryLocalWinsRemainsPending(t *testing.T) {
	for _, name := range []string{"empty_without_server_move", "non_empty_with_baseline"} {
		t.Run(name, func(t *testing.T) {
			opts := defaultTestOpts()
			opts.Caps.CaseInsensitive = true
			opts.ConflictPolicy = ConflictLocalWins
			local := map[string]LocalEntry{"Docs": {RelPath: "Docs", EntryType: EntryDir}}
			remote := map[string]RemoteEntry{"docs": {RelPath: "docs", EntryType: EntryDir}}
			var baseline map[string]BaselineEntry
			conflictType := ConflictTypeCreateCreate
			if name == "empty_without_server_move" {
				opts.Caps.SupportsServerMove = false
			} else {
				baseline = map[string]BaselineEntry{
					"docs":     {RelPath: "docs", EntryType: EntryDir},
					"docs/old": baseFile("docs/old", 1, 100, "old", 1, "old-id"),
				}
				local["Docs/a"] = locFile("Docs/a", 1, 100, "ha", 11)
				remote["docs/b"] = remFile("docs/b", 1, 100, "hb", "b-id")
				remote["docs/old"] = remFile("docs/old", 1, 100, "old", "old-id")
				conflictType = ConflictTypeModifyModify
			}
			for pass := 1; pass <= 2; pass++ {
				res := ComputeDiff(baseline, local, remote, opts)
				if len(res.Actions) != 0 || len(res.BaselineUpdates) != 0 || len(res.BaselineDeletes) != 0 {
					t.Fatalf("pass %d: expected the pending conflict to preserve both subtrees and baseline, got %+v", pass, res)
				}
				if len(res.Conflicts) != 1 || res.Conflicts[0].RelPath != "Docs" ||
					res.Conflicts[0].ConflictType != conflictType || res.Conflicts[0].ResolutionApplied != "skipped" {
					t.Fatalf("pass %d: expected one skipped %s conflict on Docs, got %+v", pass, conflictType, res.Conflicts)
				}
			}
		})
	}
}

func TestCaseInsensitiveLocalWinsDeletesConflictingRemoteFile(t *testing.T) {
	opts := defaultTestOpts()
	opts.Caps.CaseInsensitive = true
	opts.ConflictPolicy = ConflictLocalWins
	local := map[string]LocalEntry{"Report.txt": locFile("Report.txt", 1, 100, "hl", 1)}
	remote := map[string]RemoteEntry{"report.txt": remFile("report.txt", 2, 100, "hr", "r")}
	res := ComputeDiff(nil, local, remote, opts)
	if len(res.Conflicts) != 1 || res.Conflicts[0].ResolutionApplied != "local_wins" {
		t.Fatalf("expected one local_wins conflict, got %+v", res.Conflicts)
	}
	if len(res.Actions) != 1 || res.Actions[0].Type != ActionDeleteRemote || res.Actions[0].RelPath != "report.txt" {
		t.Fatalf("expected only the conflicting remote file to be deleted, got %+v", res.Actions)
	}
}

func TestReconcileDirectoriesPreservesSparseDescendant(t *testing.T) {
	remote := map[string]RemoteEntry{
		"a":            {RelPath: "a", EntryType: EntryDir},
		"a/b/file.txt": remFile("a/b/file.txt", 1, 100, "h", "r"),
	}
	rmdirs := []Action{
		{Phase: PhaseRmdir, Type: ActionDeleteRemote, RelPath: "a", EntryType: EntryDir},
		{Phase: PhaseRmdir, Type: ActionDeleteRemote, RelPath: "a/b", EntryType: EntryDir},
		{Phase: PhaseRmdir, Type: ActionDeleteRemote, RelPath: "a/missing", EntryType: EntryDir},
	}
	_, kept := reconcileDirectories(nil, remote, nil, nil, nil, nil, rmdirs, func(string) bool { return false })
	if len(kept) != 1 || kept[0].RelPath != "a/missing" {
		t.Fatalf("sparse surviving descendant must protect both ancestor rmdirs after planning an absent sibling deletion, got %+v", kept)
	}
}

func TestConflictCopyPathNaming(t *testing.T) {
	tests := []struct {
		rel   string
		isDir bool
		want  string
	}{
		{"report.pdf", false, "report.conflict-20261127-150405.pdf"},
		{"docs/sub/archive.tar.gz", false, "docs/sub/archive.tar.conflict-20261127-150405.gz"},
		{"Makefile", false, "Makefile.conflict-20261127-150405"},
		{".env", false, ".env.conflict-20261127-150405"},
		{"folder.v1", true, "folder.v1.conflict-20261127-150405"},
	}
	for _, tc := range tests {
		got := FormatConflictCopyPath(tc.rel, fixedNow, tc.isDir)
		if got != tc.want {
			t.Errorf("FormatConflictCopyPath(%q, dir=%v) = %q, want %q", tc.rel, tc.isDir, got, tc.want)
		}
	}

	// Collision avoidance appends -1, -2.
	occ := map[string]bool{"report.conflict-20261127-150405.pdf": true}
	c1 := allocateConflictCopyPath("report.pdf", false, fixedNow, occ, false)
	c2 := allocateConflictCopyPath("report.pdf", false, fixedNow, occ, false)
	if c1 != "report.conflict-20261127-150405-1.pdf" || c2 != "report.conflict-20261127-150405-2.pdf" {
		t.Fatalf("unexpected collision suffixing: c1=%q c2=%q", c1, c2)
	}
}

func TestMassDeleteGuard(t *testing.T) {
	buildTrees := func(total, deletedOnLocal int) (map[string]BaselineEntry, map[string]LocalEntry, map[string]RemoteEntry) {
		base := make(map[string]BaselineEntry, total)
		local := make(map[string]LocalEntry, total-deletedOnLocal)
		remote := make(map[string]RemoteEntry, total)
		for i := 0; i < total; i++ {
			p := fmt.Sprintf("f%03d.txt", i)
			h := fmt.Sprintf("h%03d", i)
			rid := fmt.Sprintf("r%03d", i)
			base[p] = baseFile(p, 10, 100, h, uint64(i+1), rid)
			remote[p] = remFile(p, 10, 100, h, rid)
			if i >= deletedOnLocal {
				local[p] = locFile(p, 10, 100, h, uint64(i+1))
			}
		}
		return base, local, remote
	}

	t.Run("below_min_count_does_not_trip", func(t *testing.T) {
		base, loc, rem := buildTrees(50, 49) // 98% ratio, but 49 < 50
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if res.CircuitOpen {
			t.Fatalf("expected circuit closed for 49/50 deletes, got reason: %s", res.CircuitReason)
		}
	})

	t.Run("below_ratio_does_not_trip", func(t *testing.T) {
		base, loc, rem := buildTrees(200, 50) // 50 >= 50, but 25% < 50%
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if res.CircuitOpen {
			t.Fatalf("expected circuit closed for 50/200 deletes, got reason: %s", res.CircuitReason)
		}
	})

	t.Run("meets_both_thresholds_trips_circuit", func(t *testing.T) {
		base, loc, rem := buildTrees(100, 50) // 50 >= 50 AND 50% >= 50%
		res := ComputeDiff(base, loc, rem, defaultTestOpts())
		if !res.CircuitOpen {
			t.Fatalf("expected CircuitOpen=true for 50/100 deletes")
		}
		if res.RemoteDeleteCount != 50 || res.BaselineFileCount != 100 || res.CircuitReason == "" {
			t.Fatalf("unexpected circuit metadata: %+v", res)
		}
	})

	t.Run("bypass_allows_admin_override", func(t *testing.T) {
		base, loc, rem := buildTrees(100, 100)
		opts := defaultTestOpts()
		opts.BypassMassDeleteGuard = true
		res := ComputeDiff(base, loc, rem, opts)
		if res.CircuitOpen {
			t.Fatalf("expected CircuitOpen=false when BypassMassDeleteGuard=true")
		}
	})

	t.Run("empty_baseline_type_replacement_trips_in_each_sync_direction", func(t *testing.T) {
		buildTypeReplacement := func(localDir bool, fileCount int) (map[string]LocalEntry, map[string]RemoteEntry) {
			local := make(map[string]LocalEntry, fileCount+1)
			remote := make(map[string]RemoteEntry, fileCount+1)
			if localDir {
				local["item"] = LocalEntry{RelPath: "item", EntryType: EntryDir}
				remote["item"] = remFile("item", 10, 100, "remote-file", "remote-item")
				for i := 0; i < fileCount; i++ {
					p := fmt.Sprintf("item/f%03d.txt", i)
					local[p] = locFile(p, 10, 100, fmt.Sprintf("local-%03d", i), uint64(i+1))
				}
				return local, remote
			}
			local["item"] = locFile("item", 10, 100, "local-file", 1)
			remote["item"] = RemoteEntry{RelPath: "item", EntryType: EntryDir, RemoteID: "remote-item"}
			for i := 0; i < fileCount; i++ {
				p := fmt.Sprintf("item/f%03d.txt", i)
				remote[p] = remFile(p, 10, 100, fmt.Sprintf("remote-%03d", i), fmt.Sprintf("remote-%03d", i))
			}
			return local, remote
		}

		tests := []struct {
			name      string
			mode      SyncMode
			policy    ConflictPolicy
			localDir  bool
			wantLocal int
			wantRem   int
		}{
			{name: "bidirectional_local_wins", mode: ModeBidirectional, policy: ConflictLocalWins, wantRem: 50},
			{name: "upload_only_local_wins", mode: ModeUploadOnly, policy: ConflictLocalWins, wantRem: 50},
			{name: "download_only_remote_wins", mode: ModeDownloadOnly, policy: ConflictRemoteWins, localDir: true, wantLocal: 50},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				local, remote := buildTypeReplacement(tc.localDir, 50)
				opts := defaultTestOpts()
				opts.Mode = tc.mode
				opts.ConflictPolicy = tc.policy
				res := ComputeDiff(nil, local, remote, opts)
				if !res.CircuitOpen {
					t.Fatalf("expected empty-baseline delete guard to trip, actions=%+v", res.Actions)
				}
				if res.BaselineFileCount != 0 || res.LocalDeleteCount != tc.wantLocal || res.RemoteDeleteCount != tc.wantRem {
					t.Fatalf("unexpected delete metadata: %+v", res)
				}
			})
		}
	})

	t.Run("empty_baseline_type_replacement_uses_directory_threshold", func(t *testing.T) {
		local := map[string]LocalEntry{
			"item": locFile("item", 10, 100, "local-file", 1),
		}
		remote := map[string]RemoteEntry{
			"item": {RelPath: "item", EntryType: EntryDir, RemoteID: "remote-item"},
		}
		for i := 0; i < 10; i++ {
			p := fmt.Sprintf("item/f%03d.txt", i)
			remote[p] = remFile(p, 10, 100, fmt.Sprintf("remote-%03d", i), fmt.Sprintf("remote-%03d", i))
		}
		opts := defaultTestOpts()
		opts.ConflictPolicy = ConflictLocalWins
		res := ComputeDiff(nil, local, remote, opts)
		if !res.CircuitOpen || !strings.Contains(res.CircuitReason, "整目录删除保护") {
			t.Fatalf("expected empty-baseline whole-directory guard, got open=%v reason=%q", res.CircuitOpen, res.CircuitReason)
		}
		if res.RemoteDeleteCount != 10 {
			t.Fatalf("remote delete count = %d, want 10", res.RemoteDeleteCount)
		}
	})
}

func TestMassDeleteGuardWithoutBaseline(t *testing.T) {
	const dirFiles = 50
	for _, tc := range []struct {
		name       string
		mode       SyncMode
		otherFiles int
		skipExtra  bool
		wantOpen   bool
	}{
		{"bidirectional", ModeBidirectional, 50, false, true},
		{"upload_only_skips_remote_extra", ModeUploadOnly, 50, true, true},
		{"download_only_skips_local_extra", ModeDownloadOnly, 50, true, true},
		{"below_ratio", ModeUploadOnly, 51, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, local, remote := buildDirTrees(dirFiles, tc.otherFiles, 0)
			opts := defaultTestOpts()
			opts.Mode = tc.mode
			opts.DirDeleteMinCount = dirFiles + 1 // Isolate the ratio guard.
			opts.ConflictPolicy = ConflictLocalWins
			wantLocal, wantRemote := 0, dirFiles
			if tc.mode == ModeDownloadOnly {
				remote = map[string]RemoteEntry{"photos": remFile("photos", 10, 100, "replacement", "replacement")}
				opts.ConflictPolicy = ConflictRemoteWins
				wantLocal, wantRemote = dirFiles, 0
				if tc.skipExtra {
					local["skipped"] = LocalEntry{RelPath: "skipped", EntryType: EntryFile, Skipped: true}
				}
			} else {
				local = map[string]LocalEntry{"photos": locFile("photos", 10, 100, "replacement", 1)}
				if tc.skipExtra {
					remote["skipped"] = RemoteEntry{RelPath: "skipped", EntryType: EntryFile, Skipped: true}
				}
			}
			res := ComputeDiff(nil, local, remote, opts)
			if res.BaselineFileCount != 0 || res.LocalDeleteCount != wantLocal || res.RemoteDeleteCount != wantRemote {
				t.Fatalf("baseline=%d local deletes=%d remote deletes=%d, want 0/%d/%d",
					res.BaselineFileCount, res.LocalDeleteCount, res.RemoteDeleteCount, wantLocal, wantRemote)
			}
			if res.CircuitOpen != tc.wantOpen || (tc.wantOpen && !strings.Contains(res.CircuitReason, "50/100")) {
				t.Fatalf("circuit open=%v reason=%q, want open=%v", res.CircuitOpen, res.CircuitReason, tc.wantOpen)
			}
		})
	}
}

func TestIdenticalFilesAutoSkip(t *testing.T) {
	t.Run("create_create_hash_match_skips_across_all_modes", func(t *testing.T) {
		loc := map[string]LocalEntry{
			"app.apk": locFile("app.apk", 188774411, 1000, "f00052341dab11f3c6b", 11),
		}
		// Remote has a different mtime (e.g., Quark/123Pan) but exact same MD5.
		rem := map[string]RemoteEntry{
			"app.apk": remFile("app.apk", 188774411, 2000, "f00052341dab11f3c6b", "rid-1"),
		}
		for _, mode := range []SyncMode{ModeBidirectional, ModeUploadOnly, ModeDownloadOnly} {
			opts := defaultTestOpts()
			opts.Mode = mode
			opts.ConflictPolicy = ConflictSkip
			res := ComputeDiff(nil, loc, rem, opts)
			if len(res.Actions) != 0 || len(res.Conflicts) != 0 || len(res.BaselineUpdates) != 1 {
				t.Fatalf("mode=%s: want 0 actions, 0 conflicts, 1 baseline update; got actions=%+v conflicts=%+v updates=%+v",
					mode, res.Actions, res.Conflicts, res.BaselineUpdates)
			}
			if res.BaselineUpdates[0].LocalHash != "f00052341dab11f3c6b" || res.BaselineUpdates[0].RemoteHash != "f00052341dab11f3c6b" {
				t.Fatalf("mode=%s: expected baseline hashes persisted, got %+v", mode, res.BaselineUpdates[0])
			}
		}
	})

	t.Run("create_create_hashless_size_and_mtime_match_skips", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Mode = ModeUploadOnly
		opts.ConflictPolicy = ConflictSkip
		opts.Caps = ProviderCaps{SupportsServerMove: true, SupportsSetModTime: true, ModTimeWindowSec: 1}
		loc := map[string]LocalEntry{
			"photo.jpg": {RelPath: "photo.jpg", EntryType: EntryFile, Size: 5000, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 7},
		}
		rem := map[string]RemoteEntry{
			"photo.jpg": {RelPath: "photo.jpg", EntryType: EntryFile, Size: 5000, ModTimeNs: 1001 * int64(time.Second)},
		}
		res := ComputeDiff(nil, loc, rem, opts)
		if len(res.Actions) != 0 || len(res.Conflicts) != 0 || len(res.BaselineUpdates) != 1 {
			t.Fatalf("expected hashless C vs C with matching size+mtime to skip and converge, got actions=%+v conflicts=%+v updates=%+v",
				res.Actions, res.Conflicts, res.BaselineUpdates)
		}
	})

	t.Run("create_create_hashless_different_mtime_conflicts", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ConflictPolicy = ConflictSkip
		opts.Caps = ProviderCaps{SupportsServerMove: true, ModTimeWindowSec: 1}
		loc := map[string]LocalEntry{
			"photo.jpg": {RelPath: "photo.jpg", EntryType: EntryFile, Size: 5000, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 7},
		}
		rem := map[string]RemoteEntry{
			"photo.jpg": {RelPath: "photo.jpg", EntryType: EntryFile, Size: 5000, ModTimeNs: 5000 * int64(time.Second)},
		}
		res := ComputeDiff(nil, loc, rem, opts)
		if len(res.Conflicts) != 1 || res.Conflicts[0].ConflictType != ConflictTypeCreateCreate {
			t.Fatalf("expected create_create conflict when hashless mtime differs, got %+v", res.Conflicts)
		}
	})

	t.Run("create_create_hash_mismatch_same_size_and_mtime_conflicts", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ConflictPolicy = ConflictSkip
		loc := map[string]LocalEntry{
			"doc.bin": locFile("doc.bin", 5000, 1000, "aaaa", 7),
		}
		rem := map[string]RemoteEntry{
			"doc.bin": remFile("doc.bin", 5000, 1000, "bbbb", "rid-7"),
		}
		res := ComputeDiff(nil, loc, rem, opts)
		if len(res.Conflicts) != 1 || res.Conflicts[0].ConflictType != ConflictTypeCreateCreate {
			t.Fatalf("expected create_create conflict on hash mismatch despite identical size/mtime, got %+v", res.Conflicts)
		}
	})

	t.Run("create_create_crypt_hashless_same_size_and_mtime_never_skips", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.Caps.CryptEnabled = true
		opts.ConflictPolicy = ConflictSkip
		loc := map[string]LocalEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, Size: 100, ModTimeNs: 1000 * int64(time.Second), Dev: 1, Ino: 3},
		}
		rem := map[string]RemoteEntry{
			"secret.bin": {RelPath: "secret.bin", EntryType: EntryFile, Size: 100, ModTimeNs: 1000 * int64(time.Second), RemoteID: "r3"},
		}
		res := ComputeDiff(nil, loc, rem, opts)
		if len(res.Conflicts) != 1 || len(res.BaselineUpdates) != 0 {
			t.Fatalf("crypt mode must never cross-compare size/mtime, got conflicts=%+v updates=%+v", res.Conflicts, res.BaselineUpdates)
		}
	})

	t.Run("modify_modify_hashless_same_size_and_mtime_still_conflicts", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ConflictPolicy = ConflictSkip
		opts.Caps = ProviderCaps{SupportsServerMove: true, ModTimeWindowSec: 1}
		base := map[string]BaselineEntry{
			"doc.txt": {
				RelPath: "doc.txt", EntryType: EntryFile,
				Size: 10, LocalModTimeNs: 100 * int64(time.Second), LocalDev: 1, LocalIno: 1,
				RemoteSize: 10, RemoteModTimeNs: 100 * int64(time.Second), RemoteETag: `"e1"`,
			},
		}
		loc := map[string]LocalEntry{
			"doc.txt": {RelPath: "doc.txt", EntryType: EntryFile, Size: 20, ModTimeNs: 200 * int64(time.Second), Dev: 1, Ino: 1},
		}
		rem := map[string]RemoteEntry{
			"doc.txt": {RelPath: "doc.txt", EntryType: EntryFile, Size: 20, ModTimeNs: 200 * int64(time.Second), ETag: `"e2"`},
		}
		res := ComputeDiff(base, loc, rem, opts)
		if len(res.Conflicts) != 1 || res.Conflicts[0].ConflictType != ConflictTypeModifyModify {
			t.Fatalf("expected modify_modify conflict on hashless tracked file, got %+v", res.Conflicts)
		}
	})

	t.Run("one_sided_metadata_drift_with_identical_hash_converges", func(t *testing.T) {
		baseNoHash := map[string]BaselineEntry{
			"a.bin": {
				RelPath: "a.bin", EntryType: EntryFile,
				Size: 100, LocalModTimeNs: 1000 * int64(time.Second), LocalDev: 1, LocalIno: 5,
				RemoteID: "r-old", RemoteSize: 100, RemoteModTimeNs: 1000 * int64(time.Second),
			},
		}
		// Remote re-uploaded with new RemoteID/mtime but identical MD5; local unchanged.
		locUnchanged := map[string]LocalEntry{
			"a.bin": locFile("a.bin", 100, 1000, "same-md5", 5),
		}
		remReuploaded := map[string]RemoteEntry{
			"a.bin": remFile("a.bin", 100, 2000, "same-md5", "r-new"),
		}
		for _, mode := range []SyncMode{ModeUploadOnly, ModeBidirectional, ModeDownloadOnly} {
			opts := defaultTestOpts()
			opts.Mode = mode
			opts.ConflictPolicy = ConflictSkip
			res := ComputeDiff(baseNoHash, locUnchanged, remReuploaded, opts)
			if len(res.Actions) != 0 || len(res.Conflicts) != 0 || len(res.BaselineUpdates) != 1 {
				t.Fatalf("U vs M (same hash) mode=%s: got actions=%+v conflicts=%+v updates=%+v",
					mode, res.Actions, res.Conflicts, res.BaselineUpdates)
			}
		}

		// Local mtime drifted without baseline hash; remote unchanged with same MD5.
		locTouched := map[string]LocalEntry{
			"a.bin": locFile("a.bin", 100, 3000, "same-md5", 5),
		}
		remUnchanged := map[string]RemoteEntry{
			"a.bin": remFile("a.bin", 100, 1000, "same-md5", "r-old"),
		}
		for _, mode := range []SyncMode{ModeUploadOnly, ModeBidirectional, ModeDownloadOnly} {
			opts := defaultTestOpts()
			opts.Mode = mode
			opts.ConflictPolicy = ConflictSkip
			res := ComputeDiff(baseNoHash, locTouched, remUnchanged, opts)
			if len(res.Actions) != 0 || len(res.Conflicts) != 0 || len(res.BaselineUpdates) != 1 {
				t.Fatalf("M vs U (same hash) mode=%s: got actions=%+v conflicts=%+v updates=%+v",
					mode, res.Actions, res.Conflicts, res.BaselineUpdates)
			}
		}
	})

	t.Run("create_create_hashless_oneway_needs_more_than_size", func(t *testing.T) {
		loc := map[string]LocalEntry{
			"MobileBackup/IMG_001.JPG": {
				RelPath: "MobileBackup/IMG_001.JPG", EntryType: EntryFile,
				Size: 3456789, ModTimeNs: 1633421834 * int64(time.Second), Dev: 1, Ino: 101,
			},
		}
		// Like Quark/UC file/sort: no hash returned and remote mtime is upload time.
		remSameSize := map[string]RemoteEntry{
			"MobileBackup/IMG_001.JPG": {
				RelPath: "MobileBackup/IMG_001.JPG", EntryType: EntryFile,
				RemoteID: "fid-1", Size: 3456789, ModTimeNs: 1795795000 * int64(time.Second),
			},
		}
		for _, mode := range []SyncMode{ModeUploadOnly, ModeDownloadOnly} {
			opts := defaultTestOpts()
			opts.Mode = mode
			opts.ConflictPolicy = ConflictKeepBothRenameLocal
			opts.Caps = ProviderCaps{
				HasFileID:          true,
				SupportsServerMove: true,
				SupportsSetModTime: false,
				ModTimeWindowSec:   1,
			}
			res := ComputeDiff(nil, loc, remSameSize, opts)
			if len(res.Actions) != 0 || len(res.Conflicts) != 1 || res.Conflicts[0].ResolutionApplied != "skipped" || len(res.BaselineUpdates) != 0 {
				t.Fatalf("mode=%s: expected an unresolved conflict for same size alone, got actions=%+v conflicts=%+v updates=%+v",
					mode, res.Actions, res.Conflicts, res.BaselineUpdates)
			}

			// Different size MUST still conflict (and skip transfer under non-overwrite policy).
			remDiffSize := map[string]RemoteEntry{
				"MobileBackup/IMG_001.JPG": {
					RelPath: "MobileBackup/IMG_001.JPG", EntryType: EntryFile,
					RemoteID: "fid-1", Size: 999999, ModTimeNs: 1795795000 * int64(time.Second),
				},
			}
			resDiff := ComputeDiff(nil, loc, remDiffSize, opts)
			if len(resDiff.Conflicts) != 1 || resDiff.Conflicts[0].ResolutionApplied != "skipped" {
				t.Fatalf("mode=%s: expected different size to stay skipped conflict, got %+v", mode, resDiff.Conflicts)
			}

			// Crypt mode MUST NEVER fall back to size-only comparison.
			optsCrypt := opts
			optsCrypt.Caps.CryptEnabled = true
			resCrypt := ComputeDiff(nil, loc, remSameSize, optsCrypt)
			if len(resCrypt.Conflicts) != 1 || len(resCrypt.BaselineUpdates) != 0 {
				t.Fatalf("mode=%s crypt: expected no size-only skip, got conflicts=%+v updates=%+v", mode, resCrypt.Conflicts, resCrypt.BaselineUpdates)
			}

			// Providers with SupportsSetModTime=true still require mtime match when hashless.
			optsSetMtime := opts
			optsSetMtime.Caps.SupportsSetModTime = true
			resMtime := ComputeDiff(nil, loc, remSameSize, optsSetMtime)
			if len(resMtime.Conflicts) != 1 || len(resMtime.BaselineUpdates) != 0 {
				t.Fatalf("mode=%s SupportsSetModTime=true: expected mtime mismatch conflict, got conflicts=%+v updates=%+v", mode, resMtime.Conflicts, resMtime.BaselineUpdates)
			}
		}
	})
}
