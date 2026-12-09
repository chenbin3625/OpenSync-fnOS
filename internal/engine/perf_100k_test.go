package engine

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"
)

func engineBytesToMB(b uint64) float64 {
	return float64(b) / (1024 * 1024)
}

// TestScale100KComputeDiff benchmarks and validates Three-Tree ComputeDiff on large trees.
// Runs 5,000 files across 1,000 directories by default for fast `go test`,
// and 100,000 files across 1,000 directories when OPENSYNC_PERF_100K=1.
func TestScale100KComputeDiff(t *testing.T) {
	fileCount := 5000
	if os.Getenv("OPENSYNC_PERF_100K") == "1" {
		fileCount = 100000
	}
	const (
		dirCount        = 1000
		localEditCnt    = 500
		remoteCreateCnt = 200
		localDeleteCnt  = 100
		localRenameCnt  = 50
		conflictCnt     = 20
		baseModTimeNs   = int64(1730000000) * int64(time.Second)
	)

	totalCapacity := fileCount + dirCount + remoteCreateCnt
	baseline := make(map[string]BaselineEntry, totalCapacity)
	local := make(map[string]LocalEntry, totalCapacity)
	remote := make(map[string]RemoteEntry, totalCapacity)

	dirNames := make([]string, dirCount)
	for d := 0; d < dirCount; d++ {
		dir := fmt.Sprintf("dir_%04d", d)
		dirNames[d] = dir
		baseline[dir] = BaselineEntry{
			RelPath:   dir,
			EntryType: EntryDir,
			RemoteID:  fmt.Sprintf("dir-rid-%04d", d),
		}
		local[dir] = LocalEntry{
			RelPath:   dir,
			EntryType: EntryDir,
		}
		remote[dir] = RemoteEntry{
			RelPath:   dir,
			EntryType: EntryDir,
			RemoteID:  fmt.Sprintf("dir-rid-%04d", d),
		}
	}

	filePaths := make([]string, fileCount)
	for i := 0; i < fileCount; i++ {
		p := fmt.Sprintf("%s/file_%06d.dat", dirNames[i%dirCount], i)
		filePaths[i] = p
		sz := int64(4096 + (i%1024)*64)
		mt := baseModTimeNs + int64(i)*int64(time.Millisecond)
		ino := uint64(i + 1)
		hash := fmt.Sprintf("%040x", i+1)
		rid := fmt.Sprintf("rid-%06d", i+1)
		etag := fmt.Sprintf("etag-%06d", i+1)

		baseline[p] = BaselineEntry{
			RelPath:         p,
			EntryType:       EntryFile,
			Size:            sz,
			LocalModTimeNs:  mt,
			LocalDev:        1,
			LocalIno:        ino,
			LocalHashAlgo:   "sha1",
			LocalHash:       hash,
			RemoteID:        rid,
			RemoteSize:      sz,
			RemoteModTimeNs: mt,
			RemoteHashAlgo:  "sha1",
			RemoteHash:      hash,
			RemoteETag:      etag,
		}
		local[p] = LocalEntry{
			RelPath:   p,
			EntryType: EntryFile,
			Size:      sz,
			ModTimeNs: mt,
			Dev:       1,
			Ino:       ino,
			HashAlgo:  "sha1",
			Hash:      hash,
		}
		remote[p] = RemoteEntry{
			RelPath:   p,
			EntryType: EntryFile,
			RemoteID:  rid,
			Size:      sz,
			ModTimeNs: mt,
			HashAlgo:  "sha1",
			Hash:      hash,
			ETag:      etag,
		}
	}

	opts := DiffOptions{
		Mode:           ModeBidirectional,
		ConflictPolicy: ConflictKeepBothRenameLocal,
		DeletePolicy:   DeletePropagate,
		Caps: ProviderCaps{
			HasFileID:          true,
			SupportsServerMove: true,
			SupportsSetModTime: true,
			ModTimeWindowSec:   1,
			CaseInsensitive:    false,
			CryptEnabled:       false,
		},
		Now: time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
	}

	// Subtest 1: Steady-state unchanged files -> 0 actions, 0 conflicts.
	t.Run("steady_state_unchanged", func(t *testing.T) {
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		t0 := time.Now()
		res := ComputeDiff(baseline, local, remote, opts)
		elapsed := time.Since(t0)

		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(res)

		if len(res.Actions) != 0 {
			t.Fatalf("expected 0 actions on steady-state tree, got %d (first=%+v)", len(res.Actions), res.Actions[0])
		}
		if len(res.Conflicts) != 0 {
			t.Fatalf("expected 0 conflicts on steady-state tree, got %d", len(res.Conflicts))
		}
		if len(res.BaselineUpdates) != 0 || len(res.BaselineDeletes) != 0 {
			t.Fatalf("expected 0 baseline updates/deletes, got updates=%d deletes=%d", len(res.BaselineUpdates), len(res.BaselineDeletes))
		}
		if res.CircuitOpen {
			t.Fatalf("unexpected CircuitOpen: %s", res.CircuitReason)
		}
		if res.BaselineFileCount != fileCount {
			t.Fatalf("BaselineFileCount: got %d, want %d", res.BaselineFileCount, fileCount)
		}

		t.Logf("[scale=%d files / %d dirs] steady_state_unchanged: elapsed=%s HeapAlloc=%.2f MB (before=%.2f MB, delta TotalAlloc=%.2f MB) actions=0",
			fileCount, dirCount, elapsed.Round(time.Millisecond),
			engineBytesToMB(after.HeapAlloc), engineBytesToMB(before.HeapAlloc),
			engineBytesToMB(after.TotalAlloc-before.TotalAlloc))
	})

	// Subtest 2: Incremental churn with strictly disjoint mutation ranges:
	//   - 500 local edits             (indices 0..499)     -> 500 ActionUpload
	//   - 200 remote creates          (new remote paths)   -> 200 ActionDownload
	//   - 100 local deletes           (indices 500..599)   -> 100 ActionDeleteRemote
	//   - 50 local renames via dev+ino(indices 600..649)   -> 50 ActionMoveRemote
	//   - 20 bidirectional conflicts  (indices 650..669)   -> 20 ActionConflictKeepBoth + 20 Conflicts
	t.Run("incremental_churn", func(t *testing.T) {
		// 1. 500 local edits.
		for i := 0; i < localEditCnt; i++ {
			p := filePaths[i]
			e := local[p]
			e.Size += 256
			e.ModTimeNs += int64(10 * time.Second)
			e.Hash = fmt.Sprintf("aa%038x", i+1)
			local[p] = e
		}

		// 2. 200 remote creates in existing directories.
		for j := 0; j < remoteCreateCnt; j++ {
			dir := dirNames[j%dirCount]
			p := fmt.Sprintf("%s/remote_new_%06d.dat", dir, j)
			remote[p] = RemoteEntry{
				RelPath:   p,
				EntryType: EntryFile,
				RemoteID:  fmt.Sprintf("rid-new-%06d", j+1),
				Size:      int64(8192 + j*16),
				ModTimeNs: baseModTimeNs + int64(30*time.Second),
				HashAlgo:  "sha1",
				Hash:      fmt.Sprintf("bb%038x", j+1),
				ETag:      fmt.Sprintf("etag-new-%06d", j+1),
			}
		}

		// 3. 100 local deletes.
		delStart := localEditCnt
		for i := delStart; i < delStart+localDeleteCnt; i++ {
			delete(local, filePaths[i])
		}

		// 4. 50 local renames via dev+ino (content & metadata unchanged).
		renStart := delStart + localDeleteCnt
		for i := renStart; i < renStart+localRenameCnt; i++ {
			oldPath := filePaths[i]
			e := local[oldPath]
			delete(local, oldPath)
			newPath := fmt.Sprintf("%s/renamed_%06d.dat", dirNames[i%dirCount], i)
			e.RelPath = newPath
			local[newPath] = e
		}

		// 5. 20 bidirectional modify-modify conflicts (different content on both sides).
		confStart := renStart + localRenameCnt
		for i := confStart; i < confStart+conflictCnt; i++ {
			p := filePaths[i]
			le := local[p]
			le.Size += 128
			le.ModTimeNs += int64(20 * time.Second)
			le.Hash = fmt.Sprintf("cc%038x", i+1)
			local[p] = le

			re := remote[p]
			re.Size += 384
			re.ModTimeNs += int64(25 * time.Second)
			re.Hash = fmt.Sprintf("dd%038x", i+1)
			re.ETag = fmt.Sprintf("etag-conf-%06d", i+1)
			remote[p] = re
		}

		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		t0 := time.Now()
		res := ComputeDiff(baseline, local, remote, opts)
		elapsed := time.Since(t0)

		var after runtime.MemStats
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(res)

		if res.CircuitOpen {
			t.Fatalf("unexpected CircuitOpen: %s", res.CircuitReason)
		}
		if res.BaselineFileCount != fileCount {
			t.Fatalf("BaselineFileCount: got %d, want %d", res.BaselineFileCount, fileCount)
		}

		counts := make(map[ActionType]int)
		var prevPhase ActionPhase
		for idx, a := range res.Actions {
			if idx > 0 && a.Phase < prevPhase {
				t.Fatalf("actions out of phase order at idx=%d: prev=%d cur=%d (%+v)", idx, prevPhase, a.Phase, a)
			}
			prevPhase = a.Phase
			counts[a.Type]++
		}

		const wantTotalActions = localEditCnt + remoteCreateCnt + localDeleteCnt + localRenameCnt + conflictCnt
		if len(res.Actions) != wantTotalActions {
			t.Fatalf("total actions: got %d, want %d (breakdown=%v)", len(res.Actions), wantTotalActions, counts)
		}
		if counts[ActionUpload] != localEditCnt {
			t.Fatalf("ActionUpload: got %d, want %d", counts[ActionUpload], localEditCnt)
		}
		if counts[ActionDownload] != remoteCreateCnt {
			t.Fatalf("ActionDownload: got %d, want %d", counts[ActionDownload], remoteCreateCnt)
		}
		if counts[ActionDeleteRemote] != localDeleteCnt {
			t.Fatalf("ActionDeleteRemote: got %d, want %d", counts[ActionDeleteRemote], localDeleteCnt)
		}
		if counts[ActionMoveRemote] != localRenameCnt {
			t.Fatalf("ActionMoveRemote: got %d, want %d", counts[ActionMoveRemote], localRenameCnt)
		}
		if counts[ActionConflictKeepBoth] != conflictCnt {
			t.Fatalf("ActionConflictKeepBoth: got %d, want %d", counts[ActionConflictKeepBoth], conflictCnt)
		}
		if len(res.Conflicts) != conflictCnt {
			t.Fatalf("Conflicts: got %d, want %d", len(res.Conflicts), conflictCnt)
		}
		for _, c := range res.Conflicts {
			if c.ConflictType != ConflictTypeModifyModify || c.ResolutionApplied != "keep_both_rename_local" {
				t.Fatalf("unexpected conflict entry: %+v", c)
			}
		}
		if res.RemoteDeleteCount != localDeleteCnt || res.LocalDeleteCount != 0 {
			t.Fatalf("delete counts: remote=%d local=%d, want remote=%d local=0", res.RemoteDeleteCount, res.LocalDeleteCount, localDeleteCnt)
		}

		t.Logf("[scale=%d files / %d dirs] incremental_churn: elapsed=%s HeapAlloc=%.2f MB (before=%.2f MB, delta TotalAlloc=%.2f MB) actions=%d (upload=%d download=%d del_remote=%d move_remote=%d conflict_keep_both=%d) conflicts=%d",
			fileCount, dirCount, elapsed.Round(time.Millisecond),
			engineBytesToMB(after.HeapAlloc), engineBytesToMB(before.HeapAlloc),
			engineBytesToMB(after.TotalAlloc-before.TotalAlloc),
			len(res.Actions), counts[ActionUpload], counts[ActionDownload],
			counts[ActionDeleteRemote], counts[ActionMoveRemote], counts[ActionConflictKeepBoth],
			len(res.Conflicts))
	})
}
