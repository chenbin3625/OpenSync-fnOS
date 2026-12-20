package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func bytesToMB(b uint64) float64 {
	return float64(b) / (1024 * 1024)
}

func subSaturating(a, b uint64) uint64 {
	if a <= b {
		return 0
	}
	return a - b
}

func readMemStatsGC() runtime.MemStats {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms
}

func readMemStatsNow() runtime.MemStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms
}

// TestScale100KSQLiteTrees benchmarks and validates SQLite tree batch writes,
// pre-allocated loads, incremental scan pruning, and DB file footprint.
// Runs 5,000 rows by default for fast `go test`, and 100,000 rows when OPENSYNC_PERF_100K=1.
func TestScale100KSQLiteTrees(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping perf test in short mode")
	}
	ctx := context.Background()

	rowCount := 5000
	if os.Getenv("OPENSYNC_PERF_100K") == "1" {
		rowCount = 100000
	}
	const (
		dirCount    = 1000
		changedCnt  = 500
		prunedCnt   = 100
		baseModTime = int64(1730000000) * int64(time.Second)
	)

	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-perf", "task-perf")

	// Pre-build realistic file rows across 1,000 directories.
	dirNames := make([]string, dirCount)
	for d := 0; d < dirCount; d++ {
		dirNames[d] = fmt.Sprintf("dir_%04d", d)
	}

	localRows := make([]TreeLocalRow, rowCount)
	for i := 0; i < rowCount; i++ {
		dir := dirNames[i%dirCount]
		localRows[i] = TreeLocalRow{
			RelPath:    fmt.Sprintf("%s/file_%06d.dat", dir, i),
			ParentPath: dir,
			EntryType:  "file",
			Size:       int64(4096 + (i%1024)*64),
			ModTimeNs:  baseModTime + int64(i)*int64(time.Millisecond),
			Dev:        1,
			Ino:        uint64(i + 1),
			HashAlgo:   "sha1",
			Hash:       fmt.Sprintf("%040x", i+1),
			Dirty:      false,
		}
	}

	var peakHeap uint64
	recordPeak := func(heap uint64) {
		if heap > peakHeap {
			peakHeap = heap
		}
	}

	// 1. ReplaceLocalTree(N)
	gen1, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen1: %v", err)
	}
	before := readMemStatsGC()
	t0 := time.Now()
	if err := st.ReplaceLocalTree(ctx, task.ID, gen1, localRows); err != nil {
		t.Fatalf("ReplaceLocalTree(%d): %v", rowCount, err)
	}
	durReplaceLocal := time.Since(t0)
	after := readMemStatsNow()
	recordPeak(after.HeapAlloc)
	t.Logf("[scale=%d] ReplaceLocalTree: elapsed=%s HeapAlloc=%.2f MB (delta TotalAlloc=%.2f MB)",
		rowCount, durReplaceLocal.Round(time.Millisecond), bytesToMB(after.HeapAlloc), bytesToMB(after.TotalAlloc-before.TotalAlloc))

	// 2. LoadLocalTree(N)
	before = readMemStatsGC()
	t0 = time.Now()
	loadedLocal, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil {
		t.Fatalf("LoadLocalTree(%d): %v", rowCount, err)
	}
	durLoadLocal := time.Since(t0)
	after = readMemStatsNow()
	recordPeak(after.HeapAlloc)
	live := readMemStatsGC()
	runtime.KeepAlive(loadedLocal)
	if len(loadedLocal) != rowCount {
		t.Fatalf("LoadLocalTree row count: got %d, want %d", len(loadedLocal), rowCount)
	}
	for _, idx := range []int{0, rowCount / 2, rowCount - 1} {
		want := localRows[idx]
		got, ok := loadedLocal[want.RelPath]
		if !ok {
			t.Fatalf("LoadLocalTree missing row %q", want.RelPath)
		}
		if got.TaskID != task.ID || got.ParentPath != want.ParentPath || got.Size != want.Size ||
			got.ModTimeNs != want.ModTimeNs || got.Dev != want.Dev || got.Ino != want.Ino ||
			got.HashAlgo != want.HashAlgo || got.Hash != want.Hash || got.ScanGen != gen1 {
			t.Fatalf("LoadLocalTree mismatch at %q: got=%+v want=%+v (gen=%d)", want.RelPath, got, want, gen1)
		}
	}
	t.Logf("[scale=%d] LoadLocalTree: elapsed=%s HeapAlloc=%.2f MB (before=%.2f MB, retained=%.2f MB, net=+%.2f MB, delta TotalAlloc=%.2f MB)",
		rowCount, durLoadLocal.Round(time.Millisecond),
		bytesToMB(after.HeapAlloc), bytesToMB(before.HeapAlloc), bytesToMB(live.HeapAlloc),
		bytesToMB(subSaturating(live.HeapAlloc, before.HeapAlloc)),
		bytesToMB(after.TotalAlloc-before.TotalAlloc))
	loadedLocal = nil

	// 3. BatchUpdateBaseline(N)
	baseRows := make([]TreeBaselineRow, rowCount)
	syncedAt := time.Now().Unix()
	for i := 0; i < rowCount; i++ {
		lr := &localRows[i]
		baseRows[i] = TreeBaselineRow{
			RelPath:         lr.RelPath,
			ParentPath:      lr.ParentPath,
			EntryType:       lr.EntryType,
			Size:            lr.Size,
			LocalModTimeNs:  lr.ModTimeNs,
			LocalDev:        lr.Dev,
			LocalIno:        lr.Ino,
			LocalHashAlgo:   lr.HashAlgo,
			LocalHash:       lr.Hash,
			RemoteID:        fmt.Sprintf("rid-%06d", i+1),
			RemoteSize:      lr.Size,
			RemoteModTimeNs: lr.ModTimeNs,
			RemoteHashAlgo:  lr.HashAlgo,
			RemoteHash:      lr.Hash,
			RemoteETag:      fmt.Sprintf("etag-%06d", i+1),
			SyncedAt:        syncedAt,
		}
	}

	before = readMemStatsGC()
	t0 = time.Now()
	if err := st.BatchUpdateBaseline(ctx, task.ID, baseRows, nil); err != nil {
		t.Fatalf("BatchUpdateBaseline(%d): %v", rowCount, err)
	}
	durBatchBase := time.Since(t0)
	after = readMemStatsNow()
	recordPeak(after.HeapAlloc)
	t.Logf("[scale=%d] BatchUpdateBaseline: elapsed=%s HeapAlloc=%.2f MB (delta TotalAlloc=%.2f MB)",
		rowCount, durBatchBase.Round(time.Millisecond), bytesToMB(after.HeapAlloc), bytesToMB(after.TotalAlloc-before.TotalAlloc))

	// Capture sample rows for verification then drop baseRows slice before LoadBaseline.
	sampleBaseIndices := []int{0, rowCount / 2, rowCount - 1}
	sampleBaseRows := make([]TreeBaselineRow, len(sampleBaseIndices))
	for k, idx := range sampleBaseIndices {
		sampleBaseRows[k] = baseRows[idx]
	}
	baseRows = nil

	// 4. LoadBaseline(N)
	before = readMemStatsGC()
	t0 = time.Now()
	loadedBase, err := st.LoadBaseline(ctx, task.ID)
	if err != nil {
		t.Fatalf("LoadBaseline(%d): %v", rowCount, err)
	}
	durLoadBase := time.Since(t0)
	after = readMemStatsNow()
	recordPeak(after.HeapAlloc)
	live = readMemStatsGC()
	runtime.KeepAlive(loadedBase)
	if len(loadedBase) != rowCount {
		t.Fatalf("LoadBaseline row count: got %d, want %d", len(loadedBase), rowCount)
	}
	for _, want := range sampleBaseRows {
		got, ok := loadedBase[want.RelPath]
		if !ok {
			t.Fatalf("LoadBaseline missing row %q", want.RelPath)
		}
		if got.TaskID != task.ID || got.ParentPath != want.ParentPath || got.Size != want.Size ||
			got.LocalDev != want.LocalDev || got.LocalIno != want.LocalIno || got.LocalHash != want.LocalHash ||
			got.RemoteID != want.RemoteID || got.RemoteETag != want.RemoteETag || got.SyncedAt != want.SyncedAt {
			t.Fatalf("LoadBaseline mismatch at %q: got=%+v want=%+v", want.RelPath, got, want)
		}
	}
	t.Logf("[scale=%d] LoadBaseline: elapsed=%s HeapAlloc=%.2f MB (before=%.2f MB, retained=%.2f MB, net=+%.2f MB, delta TotalAlloc=%.2f MB)",
		rowCount, durLoadBase.Round(time.Millisecond),
		bytesToMB(after.HeapAlloc), bytesToMB(before.HeapAlloc), bytesToMB(live.HeapAlloc),
		bytesToMB(subSaturating(live.HeapAlloc, before.HeapAlloc)),
		bytesToMB(after.TotalAlloc-before.TotalAlloc))
	loadedBase = nil

	// 5. Incremental update: ReplaceLocalTree where 500 rows changed + 100 rows pruned.
	prunedPaths := make([]string, prunedCnt)
	for i := 0; i < prunedCnt; i++ {
		prunedPaths[i] = localRows[rowCount-prunedCnt+i].RelPath
	}
	for i := 0; i < changedCnt; i++ {
		localRows[i].Size += 512
		localRows[i].ModTimeNs += int64(60 * time.Second)
		localRows[i].Hash = fmt.Sprintf("ff%038x", i+1)
	}
	nextRows := localRows[:rowCount-prunedCnt]

	gen2, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen2: %v", err)
	}
	before = readMemStatsGC()
	t0 = time.Now()
	if err := st.ReplaceLocalTree(ctx, task.ID, gen2, nextRows); err != nil {
		t.Fatalf("ReplaceLocalTree incremental(%d): %v", len(nextRows), err)
	}
	durIncremental := time.Since(t0)
	after = readMemStatsNow()
	recordPeak(after.HeapAlloc)

	// Measure WAL size right after chunked incremental write (before manual checkpoint).
	var preCkptDBSize, preCkptWALSize int64
	if fi, err := os.Stat(st.dbPath); err == nil {
		preCkptDBSize = fi.Size()
	}
	if fi, err := os.Stat(st.dbPath + "-wal"); err == nil {
		preCkptWALSize = fi.Size()
	}

	// Verify exact row count, changed entries, and pruned entries.
	loadedAfter, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil {
		t.Fatalf("LoadLocalTree after incremental: %v", err)
	}
	wantAfterCnt := rowCount - prunedCnt
	if len(loadedAfter) != wantAfterCnt {
		t.Fatalf("LoadLocalTree after incremental: got %d rows, want %d", len(loadedAfter), wantAfterCnt)
	}
	for i := 0; i < changedCnt; i++ {
		want := nextRows[i]
		got, ok := loadedAfter[want.RelPath]
		if !ok {
			t.Fatalf("changed row %q missing after incremental replace", want.RelPath)
		}
		if got.Size != want.Size || got.ModTimeNs != want.ModTimeNs || got.Hash != want.Hash || got.ScanGen != gen2 {
			t.Fatalf("changed row %q mismatch: got=%+v want=%+v (gen=%d)", want.RelPath, got, want, gen2)
		}
	}
	for _, p := range prunedPaths {
		if _, exists := loadedAfter[p]; exists {
			t.Fatalf("pruned row %q still present after incremental replace", p)
		}
	}
	if unchanged := loadedAfter[nextRows[changedCnt].RelPath]; unchanged.ScanGen != gen2 || unchanged.Size != nextRows[changedCnt].Size {
		t.Fatalf("unchanged row mismatch: %+v", unchanged)
	}
	loadedAfter = nil

	// Checkpoint WAL so final DB file size reflects full persisted pages on disk.
	var busy, logPages, ckptPages int
	if err := st.writeDB.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);").Scan(&busy, &logPages, &ckptPages); err != nil {
		t.Fatalf("wal_checkpoint(TRUNCATE): %v", err)
	}
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	var postCkptWALSize int64
	if fi, err := os.Stat(st.dbPath + "-wal"); err == nil {
		postCkptWALSize = fi.Size()
	}

	t.Logf("[scale=%d] Incremental ReplaceLocalTree (%d changed, %d pruned -> %d rows): elapsed=%s HeapAlloc=%.2f MB (delta TotalAlloc=%.2f MB)",
		rowCount, changedCnt, prunedCnt, wantAfterCnt,
		durIncremental.Round(time.Millisecond), bytesToMB(after.HeapAlloc), bytesToMB(after.TotalAlloc-before.TotalAlloc))
	t.Logf("[scale=%d] Final DB size: checkpointed=%.2f MB (%.0f bytes/pair), pre-ckpt db=%.2f MB + wal=%.2f MB, post-ckpt wal=%.2f MB, peak HeapAlloc=%.2f MB",
		rowCount,
		bytesToMB(uint64(stats.FileSizeBytes)),
		float64(stats.FileSizeBytes)/float64(rowCount),
		bytesToMB(uint64(preCkptDBSize)),
		bytesToMB(uint64(preCkptWALSize)),
		bytesToMB(uint64(postCkptWALSize)),
		bytesToMB(peakHeap),
	)

	if stats.FileSizeBytes <= 0 {
		t.Fatalf("expected positive DB file size, got %d", stats.FileSizeBytes)
	}
	const (
		maxWriteDur = 60 * time.Second
		maxReadDur  = 30 * time.Second
	)
	if durReplaceLocal > maxWriteDur || durBatchBase > maxWriteDur || durIncremental > maxWriteDur {
		t.Fatalf("write duration exceeded bound (%s): replace=%s baseline=%s incremental=%s",
			maxWriteDur, durReplaceLocal, durBatchBase, durIncremental)
	}
	if durLoadLocal > maxReadDur || durLoadBase > maxReadDur {
		t.Fatalf("read duration exceeded bound (%s): loadLocal=%s loadBase=%s",
			maxReadDur, durLoadLocal, durLoadBase)
	}
}

// TestChunkedTreeWritesAndInterruptSafety exercises multi-chunk (> 5,000 row) writes
// across ReplaceLocalTree, ReplaceRemoteTree, BatchUpdateBaseline, and ApplyRemoteDelta,
// verifies concurrent readers succeed without stalling or races, and proves that a
// mid-batch failure never prematurely prunes prior-generation rows.
func TestChunkedTreeWritesAndInterruptSafety(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping perf test in short mode")
	}
	ctx := context.Background()
	st, cipher := openTestStore(t)
	_, task := seedRemoteAndTask(t, st, cipher, "rem-chunk", "task-chunk")

	const totalRows = 11234 // spans 3 chunks (5000 + 5000 + 1234)

	// 1. Multi-chunk ReplaceLocalTree with concurrent reader goroutines.
	localRows := make([]TreeLocalRow, totalRows)
	for i := 0; i < totalRows; i++ {
		localRows[i] = TreeLocalRow{
			RelPath:    fmt.Sprintf("d%03d/f_%05d.bin", i%200, i),
			ParentPath: fmt.Sprintf("d%03d", i%200),
			EntryType:  "file",
			Size:       int64(100 + i),
			ModTimeNs:  int64(1700000000 + i),
			Dev:        2,
			Ino:        uint64(1000 + i),
			HashAlgo:   "sha1",
			Hash:       fmt.Sprintf("%040x", i+1),
		}
	}
	// Append an extra duplicate RelPath inside chunk 1 to verify multi-row UPSERT
	// overwrites duplicate keys deterministically just like single-row upserts.
	dupRow := localRows[17]
	dupRow.Size = 999999
	localWithDup := append(append([]TreeLocalRow(nil), localRows...), dupRow)

	gen1, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen: %v", err)
	}

	var stopReaders atomic.Bool
	var readerWg sync.WaitGroup
	var readOps atomic.Int64
	for r := 0; r < 2; r++ {
		readerWg.Add(1)
		go func() {
			defer readerWg.Done()
			for !stopReaders.Load() {
				if _, err := st.LoadLocalTree(ctx, task.ID); err != nil {
					t.Errorf("concurrent LoadLocalTree failed: %v", err)
					return
				}
				readOps.Add(1)
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	if err := st.ReplaceLocalTree(ctx, task.ID, gen1, localWithDup); err != nil {
		stopReaders.Store(true)
		readerWg.Wait()
		t.Fatalf("ReplaceLocalTree(%d): %v", len(localWithDup), err)
	}
	stopReaders.Store(true)
	readerWg.Wait()

	loc, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil {
		t.Fatalf("LoadLocalTree: %v", err)
	}
	if len(loc) != totalRows {
		t.Fatalf("LoadLocalTree count: got %d, want %d", len(loc), totalRows)
	}
	if got := loc[dupRow.RelPath].Size; got != 999999 {
		t.Fatalf("duplicate rel_path upsert mismatch: got size %d, want 999999", got)
	}

	// 2. Interruption safety: force an error in chunk #2 via a SQLite TEMP trigger
	// and verify that prior-generation rows NOT in the aborted scan are NOT pruned!
	if _, err := st.writeDB.ExecContext(ctx, `
		CREATE TEMP TRIGGER fail_local_chunk2
		BEFORE INSERT ON tree_local
		WHEN NEW.rel_path = '__abort_chunk2__'
		BEGIN
			SELECT RAISE(ABORT, 'simulated mid-batch interruption');
		END;
	`); err != nil {
		t.Fatalf("create temp trigger: %v", err)
	}

	gen2, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen2: %v", err)
	}
	abortedRows := make([]TreeLocalRow, 6000)
	copy(abortedRows, localRows[:6000])
	abortedRows[5500].RelPath = "__abort_chunk2__" // fails inside chunk #2 (5000..5999)

	if err := st.ReplaceLocalTree(ctx, task.ID, gen2, abortedRows); err == nil {
		t.Fatalf("expected error from simulated mid-batch interruption, got nil")
	}

	// Row at index totalRows-1 was NOT in abortedRows and still has scan_gen == gen1.
	// Because pruning only runs in the final transaction after all chunks commit,
	// it MUST still be present in tree_local!
	locAfterAbort, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil {
		t.Fatalf("LoadLocalTree after abort: %v", err)
	}
	if len(locAfterAbort) != totalRows {
		t.Fatalf("interrupted ReplaceLocalTree pruned rows prematurely: got %d rows, want %d", len(locAfterAbort), totalRows)
	}
	staleSentinel := localRows[totalRows-1].RelPath
	if row, ok := locAfterAbort[staleSentinel]; !ok || row.ScanGen != gen1 {
		t.Fatalf("expected untouched row %q preserved at gen=%d, got ok=%v row=%+v", staleSentinel, gen1, ok, row)
	}

	// Drop trigger and complete gen3 cleanly with only first 6,000 rows -> stale rows pruned!
	if _, err := st.writeDB.ExecContext(ctx, "DROP TRIGGER temp.fail_local_chunk2;"); err != nil {
		t.Fatalf("drop temp trigger: %v", err)
	}
	gen3, err := st.NextLocalScanGen(ctx, task.ID)
	if err != nil {
		t.Fatalf("NextLocalScanGen gen3: %v", err)
	}
	if err := st.ReplaceLocalTree(ctx, task.ID, gen3, localRows[:6000]); err != nil {
		t.Fatalf("ReplaceLocalTree gen3: %v", err)
	}
	locGen3, err := st.LoadLocalTree(ctx, task.ID)
	if err != nil || len(locGen3) != 6000 {
		t.Fatalf("LoadLocalTree gen3: len=%d err=%v", len(locGen3), err)
	}

	// 3. Multi-chunk ReplaceRemoteTree + ApplyRemoteDelta.
	remoteRows := make([]TreeRemoteRow, totalRows)
	for i := 0; i < totalRows; i++ {
		remoteRows[i] = TreeRemoteRow{
			RelPath:        fmt.Sprintf("d%03d/r_%05d.bin", i%200, i),
			ParentPath:     fmt.Sprintf("d%03d", i%200),
			EntryType:      "file",
			RemoteID:       fmt.Sprintf("rid-%05d", i),
			RemoteParentID: fmt.Sprintf("pid-%03d", i%200),
			Size:           int64(200 + i),
			ModTimeNs:      int64(1700001000 + i),
			HashAlgo:       "md5",
			Hash:           fmt.Sprintf("%032x", i+1),
			ETag:           fmt.Sprintf("e-%05d", i),
		}
	}
	rGen1, _ := st.NextRemoteScanGen(ctx, task.ID)
	if err := st.ReplaceRemoteTree(ctx, task.ID, rGen1, remoteRows); err != nil {
		t.Fatalf("ReplaceRemoteTree(%d): %v", totalRows, err)
	}
	rem, err := st.LoadRemoteTree(ctx, task.ID)
	if err != nil || len(rem) != totalRows {
		t.Fatalf("LoadRemoteTree: len=%d err=%v", len(rem), err)
	}

	// Large ApplyRemoteDelta (> 5,000 ops): delete 5,500 rows and upsert 200 new rows.
	remDeletes := make([]string, 5500)
	for i := 0; i < 5500; i++ {
		remDeletes[i] = remoteRows[i].RelPath
	}
	remUpserts := make([]TreeRemoteRow, 200)
	for i := 0; i < 200; i++ {
		remUpserts[i] = TreeRemoteRow{
			RelPath:        fmt.Sprintf("delta/new_%04d.bin", i),
			EntryType:      "file",
			RemoteID:       fmt.Sprintf("rid-new-%04d", i),
			RemoteParentID: "pid-delta",
			Size:           int64(500 + i),
		}
	}
	rGen2, _ := st.NextRemoteScanGen(ctx, task.ID)
	if err := st.ApplyRemoteDelta(ctx, task.ID, rGen2, remUpserts, remDeletes); err != nil {
		t.Fatalf("ApplyRemoteDelta large: %v", err)
	}
	remAfterDelta, err := st.LoadRemoteTree(ctx, task.ID)
	wantRemCnt := totalRows - 5500 + 200
	if err != nil || len(remAfterDelta) != wantRemCnt {
		t.Fatalf("LoadRemoteTree after large delta: got %d, want %d (err=%v)", len(remAfterDelta), wantRemCnt, err)
	}

	// 4. Multi-chunk BatchUpdateBaseline upserts + deletes (> 5,000 rows).
	baseUpserts := make([]TreeBaselineRow, totalRows)
	for i := 0; i < totalRows; i++ {
		baseUpserts[i] = TreeBaselineRow{
			RelPath:        localRows[i].RelPath,
			ParentPath:     localRows[i].ParentPath,
			EntryType:      "file",
			Size:           localRows[i].Size,
			LocalModTimeNs: localRows[i].ModTimeNs,
			LocalDev:       localRows[i].Dev,
			LocalIno:       localRows[i].Ino,
			RemoteID:       fmt.Sprintf("b-rid-%05d", i),
		}
	}
	if err := st.BatchUpdateBaseline(ctx, task.ID, baseUpserts, nil); err != nil {
		t.Fatalf("BatchUpdateBaseline(%d): %v", totalRows, err)
	}
	baseDeletes := make([]string, 5500)
	for i := 0; i < 5500; i++ {
		baseDeletes[i] = localRows[i].RelPath
	}
	// Also re-upsert the first 50 deleted paths in the same call to ensure delete-before-upsert ordering holds.
	reUpserts := make([]TreeBaselineRow, 50)
	for i := 0; i < 50; i++ {
		reUpserts[i] = baseUpserts[i]
		reUpserts[i].Size = 777777
	}
	if err := st.BatchUpdateBaseline(ctx, task.ID, reUpserts, baseDeletes); err != nil {
		t.Fatalf("BatchUpdateBaseline chunked delete+upsert: %v", err)
	}
	baseAfter, err := st.LoadBaseline(ctx, task.ID)
	wantBaseCnt := totalRows - 5500 + 50
	if err != nil || len(baseAfter) != wantBaseCnt {
		t.Fatalf("LoadBaseline after chunked delete+upsert: got %d, want %d (err=%v)", len(baseAfter), wantBaseCnt, err)
	}
	if baseAfter[reUpserts[0].RelPath].Size != 777777 {
		t.Fatalf("expected re-upserted row size 777777, got %+v", baseAfter[reUpserts[0].RelPath])
	}

	_ = filepath.Base(st.dbPath)
	t.Logf("chunked writes passed (concurrent reads during ReplaceLocalTree: %d)", readOps.Load())
}
