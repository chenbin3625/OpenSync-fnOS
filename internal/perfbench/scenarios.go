//go:build e2e_bench

package perfbench

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

const corpusChunk = 1 << 20

type scenarioDef struct {
	Name    string
	Title   string
	Dataset func(Dataset) Dataset
	Prepare func(context.Context, *benchEnv, Dataset) error
	Measure func(context.Context, *benchEnv, Dataset) error
}

var scenarioDefs = []scenarioDef{
	{
		Name:    "first_sync",
		Title:   "首次同步",
		Dataset: func(ds Dataset) Dataset { return ds },
		Prepare: prepareFirstSync,
		Measure: measureFirstSync,
	},
	{
		Name:    "partial_modify",
		Title:   "局部修改",
		Dataset: datasetMediumAndSmall,
		Prepare: preparePartialModify,
		Measure: measurePartialModify,
	},
	{
		Name:    "batch_add",
		Title:   "批量新增",
		Dataset: datasetSmallOnly,
		Prepare: prepareBatchAdd,
		Measure: measureBatchAdd,
	},
	{
		Name:    "batch_delete",
		Title:   "批量删除",
		Dataset: datasetSmallOnly,
		Prepare: prepareBatchDelete,
		Measure: measureBatchDelete,
	},
	{
		Name:    "dir_rename",
		Title:   "目录改名",
		Dataset: datasetSmallOnly,
		Prepare: prepareDirRename,
		Measure: measureDirRename,
	},
	{
		Name:    "conflict_both",
		Title:   "双向冲突",
		Dataset: datasetSmallOnly,
		Prepare: prepareConflictBoth,
		Measure: measureConflictBoth,
	},
	{
		Name:    "restart_recovery",
		Title:   "进程重启恢复",
		Dataset: datasetRestart,
		Prepare: prepareRestartRecovery,
		Measure: measureRestartRecovery,
	},
}

// ScenarioNames returns the stable scenario identifiers in execution order.
func ScenarioNames() []string {
	out := make([]string, len(scenarioDefs))
	for i, def := range scenarioDefs {
		out[i] = def.Name
	}
	return out
}

func datasetSmallOnly(ds Dataset) Dataset {
	return Dataset{SmallCount: ds.SmallCount, SmallBytes: ds.SmallBytes}
}

func datasetMediumAndSmall(ds Dataset) Dataset {
	return Dataset{MediumBytes: ds.MediumBytes, SmallCount: ds.SmallCount, SmallBytes: ds.SmallBytes}
}

func datasetRestart(ds Dataset) Dataset {
	smallCount := min(ds.SmallCount, 200)
	return Dataset{LargeBytes: ds.LargeBytes, SmallCount: smallCount, SmallBytes: ds.SmallBytes}
}

// --- Corpus generation ---

func smallRel(prefix string, i int) string {
	name := path.Join(fmt.Sprintf("dir_%03d", i/100), fmt.Sprintf("file_%05d.bin", i))
	if prefix == "" {
		return name
	}
	return path.Join(prefix, name)
}

func writeSmallFiles(root, prefix string, count int, size int64) error {
	var buf []byte
	if size > 0 {
		buf = make([]byte, int(min(size, corpusChunk)))
	}
	for i := 0; i < count; i++ {
		if err := writePatternFileWithBuf(filepath.Join(root, filepath.FromSlash(smallRel(prefix, i))), size, byte(i), buf); err != nil {
			return err
		}
	}
	return nil
}

func writePatternFile(dst string, size int64, seed byte) error {
	return writePatternFileWithBuf(dst, size, seed, nil)
}

func writePatternFileWithBuf(dst string, size int64, seed byte, buf []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create parent of %s: %w", dst, err)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if size <= 0 {
		return f.Close()
	}
	bufLen := int(min(size, corpusChunk))
	if cap(buf) < bufLen {
		buf = make([]byte, bufLen)
	} else {
		buf = buf[:bufLen]
	}
	for i := range buf {
		buf[i] = byte(i*131+int(seed)) ^ seed
	}
	for remaining := size; remaining > 0; {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if _, err := f.Write(buf[:n]); err != nil {
			_ = f.Close()
			return err
		}
		remaining -= n
	}
	return f.Close()
}

func appendPatternFile(dst string, size int64, seed byte) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if size <= 0 {
		return f.Close()
	}
	buf := make([]byte, int(min(size, corpusChunk)))
	for i := range buf {
		buf[i] = byte(i*61+int(seed)) ^ (seed << 1)
	}
	for remaining := size; remaining > 0; {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if _, err := f.Write(buf[:n]); err != nil {
			_ = f.Close()
			return err
		}
		remaining -= n
	}
	return f.Close()
}

func makePatternBytes(size int64, seed byte) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(i*97+int(seed)) ^ seed
	}
	return out
}

func addFileCount(n int) int {
	c := n / 10
	if c < 1 {
		c = 1
	}
	return c
}

func conflictFileCount(n int) int {
	if n <= 0 {
		return 1
	}
	c := max(5, n/10)
	if c > 50 {
		c = 50
	}
	if c > n {
		c = n
	}
	return c
}

// partialModifyCounts splits the small corpus into files edited locally and
// files edited remotely, keeping the measured phase long enough that scheduler
// jitter does not dominate the timing.
func partialModifyCounts(n int) (local, remote int) {
	if n <= 0 {
		return 0, 0
	}
	local = max(5, n/10)
	if local > n {
		local = n
	}
	remote = local
	if remote > n-local {
		remote = n - local
	}
	return local, remote
}

func requireSmallFiles(ds Dataset, scenario string) error {
	if ds.SmallCount < 1 || ds.SmallBytes <= 0 {
		return fmt.Errorf("%s 需要至少 1 个小文件（当前 small-count=%d small-bytes=%d）",
			scenario, ds.SmallCount, ds.SmallBytes)
	}
	return nil
}

func initialSync(ctx context.Context, e *benchEnv) error {
	if _, err := e.runOnce(ctx); err != nil {
		return fmt.Errorf("初始同步失败: %w", err)
	}
	return nil
}

// --- 1. First sync ---

func prepareFirstSync(_ context.Context, e *benchEnv, ds Dataset) error {
	if ds.LargeBytes > 0 {
		if err := writePatternFile(e.localPath("large/large_000.bin"), ds.LargeBytes, 1); err != nil {
			return err
		}
	}
	if ds.MediumBytes > 0 {
		if err := writePatternFile(e.localPath("medium/medium_000.bin"), ds.MediumBytes, 2); err != nil {
			return err
		}
	}
	return writeSmallFiles(e.localRoot, "", ds.SmallCount, ds.SmallBytes)
}

func measureFirstSync(ctx context.Context, e *benchEnv, ds Dataset) error {
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	wantFiles := int64(ds.SmallCount)
	if ds.MediumBytes > 0 {
		wantFiles++
	}
	if ds.LargeBytes > 0 {
		wantFiles++
	}
	if int64(run.UploadedCnt) != wantFiles {
		return fmt.Errorf("首次同步上传文件数=%d，期望 %d", run.UploadedCnt, wantFiles)
	}
	if run.DownloadedCnt != 0 || run.FailedCnt != 0 {
		return fmt.Errorf("首次同步出现意外计数: %+v", run)
	}
	if run.BytesUp != ds.TotalBytes() {
		return fmt.Errorf("首次同步上传字节=%d，期望 %d", run.BytesUp, ds.TotalBytes())
	}
	if ds.LargeBytes > 0 {
		size, err := e.remoteFileSize("large/large_000.bin")
		if err != nil {
			return fmt.Errorf("远端大文件缺失: %w", err)
		}
		if size != ds.LargeBytes {
			return fmt.Errorf("远端大文件大小=%d，期望 %d", size, ds.LargeBytes)
		}
	}
	return nil
}

// --- 2. Partial modify ---

func preparePartialModify(ctx context.Context, e *benchEnv, ds Dataset) error {
	if err := writePatternFile(e.localPath("medium/medium_000.bin"), ds.MediumBytes, 2); err != nil {
		return err
	}
	if err := writeSmallFiles(e.localRoot, "", ds.SmallCount, ds.SmallBytes); err != nil {
		return err
	}
	if err := initialSync(ctx, e); err != nil {
		return err
	}
	if err := appendPatternFile(e.localPath("medium/medium_000.bin"), 4096, 3); err != nil {
		return fmt.Errorf("修改本地中文件: %w", err)
	}

	localCount, remoteCount := partialModifyCounts(ds.SmallCount)
	for i := 0; i < localCount; i++ {
		if err := writePatternFile(e.localPath(smallRel("", i)), ds.SmallBytes+17, byte(i+31)); err != nil {
			return fmt.Errorf("修改本地小文件: %w", err)
		}
	}
	for i := 0; i < remoteCount; i++ {
		rel := smallRel("", localCount+i)
		if err := e.putRemote(ctx, rel, makePatternBytes(ds.SmallBytes+123, byte(i+61))); err != nil {
			return fmt.Errorf("修改远端小文件: %w", err)
		}
	}
	return nil
}

func measurePartialModify(ctx context.Context, e *benchEnv, ds Dataset) error {
	localCount, remoteCount := partialModifyCounts(ds.SmallCount)
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	wantUploaded := 1 + localCount
	if run.UploadedCnt != wantUploaded {
		return fmt.Errorf("局部修改上传文件数=%d，期望 %d", run.UploadedCnt, wantUploaded)
	}
	if run.DownloadedCnt != remoteCount {
		return fmt.Errorf("局部修改下载文件数=%d，期望 %d", run.DownloadedCnt, remoteCount)
	}
	wantUp := ds.MediumBytes + 4096 + int64(localCount)*(ds.SmallBytes+17)
	if run.BytesUp != wantUp {
		return fmt.Errorf("上传字节=%d，期望 %d", run.BytesUp, wantUp)
	}
	wantDown := int64(remoteCount) * (ds.SmallBytes + 123)
	if run.BytesDown != wantDown {
		return fmt.Errorf("下载字节=%d，期望 %d", run.BytesDown, wantDown)
	}
	return nil
}

// --- 3. Batch add ---

func prepareBatchAdd(ctx context.Context, e *benchEnv, ds Dataset) error {
	if err := requireSmallFiles(ds, "批量新增"); err != nil {
		return err
	}
	if err := writeSmallFiles(e.localRoot, "", ds.SmallCount, ds.SmallBytes); err != nil {
		return err
	}
	if err := initialSync(ctx, e); err != nil {
		return err
	}
	for i := 0; i < addFileCount(ds.SmallCount); i++ {
		rel := path.Join("added", fmt.Sprintf("file_%05d.bin", i))
		if err := writePatternFile(e.localPath(rel), ds.SmallBytes, byte(i+11)); err != nil {
			return err
		}
	}
	return nil
}

func measureBatchAdd(ctx context.Context, e *benchEnv, ds Dataset) error {
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	want := int64(addFileCount(ds.SmallCount))
	if int64(run.UploadedCnt) != want {
		return fmt.Errorf("批量新增上传文件数=%d，期望 %d", run.UploadedCnt, want)
	}
	if run.BytesUp != want*ds.SmallBytes {
		return fmt.Errorf("批量新增上传字节=%d，期望 %d", run.BytesUp, want*ds.SmallBytes)
	}
	return nil
}

// --- 4. Batch delete ---

// deleteStride deletes every fifth small file, i.e. about 20% of the corpus.
const deleteStride = 5

func prepareBatchDelete(ctx context.Context, e *benchEnv, ds Dataset) error {
	if err := requireSmallFiles(ds, "批量删除"); err != nil {
		return err
	}
	if err := writeSmallFiles(e.localRoot, "", ds.SmallCount, ds.SmallBytes); err != nil {
		return err
	}
	if err := initialSync(ctx, e); err != nil {
		return err
	}
	for i := 0; i < ds.SmallCount; i += deleteStride {
		if err := os.Remove(e.localPath(smallRel("", i))); err != nil {
			return err
		}
	}
	return nil
}

func measureBatchDelete(ctx context.Context, e *benchEnv, ds Dataset) error {
	var deleted int64
	if ds.SmallCount > 0 {
		deleted = int64((ds.SmallCount-1)/deleteStride + 1)
	}
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	if int64(run.DeletedCnt) != deleted {
		return fmt.Errorf("批量删除删除数=%d，期望 %d", run.DeletedCnt, deleted)
	}
	if run.BytesUp != 0 || run.BytesDown != 0 {
		return fmt.Errorf("批量删除不应传输数据: up=%d down=%d", run.BytesUp, run.BytesDown)
	}
	return nil
}

// --- 5. Directory rename ---

func prepareDirRename(ctx context.Context, e *benchEnv, ds Dataset) error {
	if err := requireSmallFiles(ds, "目录改名"); err != nil {
		return err
	}
	if err := writeSmallFiles(e.localRoot, "rename_src", ds.SmallCount, ds.SmallBytes); err != nil {
		return err
	}
	return initialSync(ctx, e)
}

func measureDirRename(ctx context.Context, e *benchEnv, ds Dataset) error {
	if err := os.Rename(e.localPath("rename_src"), e.localPath("rename_dst")); err != nil {
		return fmt.Errorf("本地目录改名: %w", err)
	}
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	if run.MovedCnt < 1 {
		return fmt.Errorf("目录改名未产生服务端移动，MovedCnt=%d", run.MovedCnt)
	}
	if !e.remoteDirExists("rename_dst") {
		return fmt.Errorf("远端缺少改名后的目录 rename_dst")
	}
	if e.remoteDirExists("rename_src") {
		return fmt.Errorf("远端旧目录 rename_src 仍存在")
	}
	return nil
}

// --- 6. Bidirectional conflict ---

func prepareConflictBoth(ctx context.Context, e *benchEnv, ds Dataset) error {
	if err := requireSmallFiles(ds, "双向冲突"); err != nil {
		return err
	}
	// Keep the regular corpus in place so the measured scan work matches the
	// other incremental scenarios instead of being dominated by fixed overhead.
	if err := writeSmallFiles(e.localRoot, "", ds.SmallCount, ds.SmallBytes); err != nil {
		return err
	}
	count := conflictFileCount(ds.SmallCount)
	for i := 0; i < count; i++ {
		if err := writePatternFile(e.localPath(conflictRel(i)), ds.SmallBytes, byte(i)); err != nil {
			return err
		}
	}
	if err := initialSync(ctx, e); err != nil {
		return err
	}
	for i := 0; i < count; i++ {
		if err := writePatternFile(e.localPath(conflictRel(i)), ds.SmallBytes+17, byte(i+31)); err != nil {
			return err
		}
		if err := e.putRemote(ctx, conflictRel(i), makePatternBytes(ds.SmallBytes+31, byte(i+61))); err != nil {
			return err
		}
	}
	return nil
}

func conflictRel(i int) string {
	return path.Join("conflict", fmt.Sprintf("file_%03d.bin", i))
}

func measureConflictBoth(ctx context.Context, e *benchEnv, ds Dataset) error {
	count := int64(conflictFileCount(ds.SmallCount))
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	if int64(run.ConflictCnt) != count {
		return fmt.Errorf("冲突数=%d，期望 %d", run.ConflictCnt, count)
	}
	if int64(run.DownloadedCnt) != count {
		return fmt.Errorf("冲突下载数=%d，期望 %d", run.DownloadedCnt, count)
	}
	copies, err := filepath.Glob(filepath.Join(e.localPath("conflict"), "file_*.conflict-*"))
	if err != nil {
		return err
	}
	if int64(len(copies)) != count {
		return fmt.Errorf("本地冲突副本数=%d，期望 %d", len(copies), count)
	}
	return nil
}

// --- 7. Restart recovery ---

func prepareRestartRecovery(ctx context.Context, e *benchEnv, ds Dataset) error {
	if ds.LargeBytes == 0 && ds.SmallCount == 0 {
		return fmt.Errorf("进程重启恢复场景需要至少一个大文件或一个小文件")
	}
	if ds.LargeBytes > 0 {
		if err := writePatternFile(e.localPath("large/large_000.bin"), ds.LargeBytes, 1); err != nil {
			return err
		}
	}
	if err := writeSmallFiles(e.localRoot, "", ds.SmallCount, ds.SmallBytes); err != nil {
		return err
	}
	if err := initialSync(ctx, e); err != nil {
		return err
	}

	// Simulate the bookkeeping a hard process exit leaves behind: a sync run
	// still marked running and a task status that was never finalized.
	if err := e.store.CreateSyncRun(ctx, store.SyncRun{
		ID:          fmt.Sprintf("perf-interrupted-%d", time.Now().UnixNano()),
		TaskID:      benchTaskID,
		TriggerType: engine.TriggerManual,
		Status:      "running",
		StartedAt:   time.Now().Unix(),
	}); err != nil {
		return fmt.Errorf("写入中断批次: %w", err)
	}
	if err := e.store.UpdateTaskStatus(ctx, benchTaskID, "running", ""); err != nil {
		return fmt.Errorf("写入中断任务状态: %w", err)
	}

	recovered, err := e.restart(ctx)
	if err != nil {
		return err
	}
	if recovered < 1 {
		return fmt.Errorf("重启后应恢复至少 1 个中断批次，实际 %d", recovered)
	}
	return nil
}

func measureRestartRecovery(ctx context.Context, e *benchEnv, ds Dataset) error {
	// First run after restart must be idempotent: the baseline survived and
	// nothing needs to be transferred again.
	run, err := e.runOnce(ctx)
	if err != nil {
		return err
	}
	if run.UploadedCnt != 0 || run.DownloadedCnt != 0 || run.MovedCnt != 0 ||
		run.DeletedCnt != 0 || run.ConflictCnt != 0 {
		return fmt.Errorf("重启后的首次同步应完全幂等，实际 %+v", run)
	}

	// Then local edits must sync normally.
	var wantUploaded int
	if ds.SmallCount > 0 {
		wantUploaded = min(max(5, ds.SmallCount/10), ds.SmallCount)
		for i := 0; i < wantUploaded; i++ {
			if err := appendPatternFile(e.localPath(smallRel("", i)), 4096, byte(i+5)); err != nil {
				return err
			}
		}
	} else if ds.LargeBytes > 0 {
		if err := appendPatternFile(e.localPath("large/large_000.bin"), 4096, 5); err != nil {
			return err
		}
		wantUploaded = 1
	}
	run, err = e.runOnce(ctx)
	if err != nil {
		return err
	}
	if run.UploadedCnt != wantUploaded || run.BytesUp < int64(wantUploaded)*4096 {
		return fmt.Errorf("重启后增量同步未完成: %+v（期望上传 %d 个文件）", run, wantUploaded)
	}
	return nil
}
