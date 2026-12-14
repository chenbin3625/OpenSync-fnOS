package engine

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/rclone/rclone/backend/dropbox/dbhash"
)

const (
	maxPermissionDeniedSamples        = 20
	maxPersistedPermissionDeniedPaths = 10_000
	maxPersistedUnsupportedPaths      = 10_000
	trimACLRemediationHint            = "可能是 fnOS TrimACL 存在 <exclude inheritance permissions> 导致继承权限被截断，可在 SSH 执行 sudo /usr/trim/bin/trimacl -b <目标路径> 或在飞牛「文件管理」重新应用父目录权限"
)

type permissionDeniedPath struct {
	RawRelPath string `json:"raw_rel_path"`
	RelPath    string `json:"rel_path"`
	IsDir      bool   `json:"is_dir"`
}

type unsupportedPath struct {
	RawRelPath string `json:"raw_rel_path"`
	RelPath    string `json:"rel_path"`
}

// LocalScanReport summarizes non-fatal issues encountered during a local scan.
type LocalScanReport struct {
	PermissionDeniedCount int      `json:"permission_denied_count,omitempty"`
	PermissionDeniedPaths []string `json:"permission_denied_paths,omitempty"`
	seenDenied            map[string]struct{}
	denied                []permissionDeniedPath
	unsupported           []unsupportedPath
	unsupportedCount      int
	deniedOverflow        bool
	unsupportedOverflow   bool
}

func (r *LocalScanReport) recordPermissionDenied(rawRelPath, relPath string, isDir bool) {
	if r == nil {
		return
	}
	if r.seenDenied == nil {
		r.seenDenied = make(map[string]struct{})
	}
	if _, dup := r.seenDenied[relPath]; dup {
		return
	}
	r.seenDenied[relPath] = struct{}{}
	r.PermissionDeniedCount++
	if len(r.denied) < maxPersistedPermissionDeniedPaths {
		r.denied = append(r.denied, permissionDeniedPath{RawRelPath: rawRelPath, RelPath: relPath, IsDir: isDir})
	} else {
		r.deniedOverflow = true
	}
	if len(r.PermissionDeniedPaths) < maxPermissionDeniedSamples {
		r.PermissionDeniedPaths = append(r.PermissionDeniedPaths, relPath)
	}
}

func (r *LocalScanReport) recordUnsupported(rawRelPath, relPath string) {
	if r == nil {
		return
	}
	r.unsupportedCount++
	if len(r.unsupported) < maxPersistedUnsupportedPaths {
		r.unsupported = append(r.unsupported, unsupportedPath{RawRelPath: rawRelPath, RelPath: relPath})
	} else {
		r.unsupportedOverflow = true
	}
}

func (r LocalScanReport) clone() LocalScanReport {
	out := r
	if len(r.PermissionDeniedPaths) > 0 {
		out.PermissionDeniedPaths = append([]string(nil), r.PermissionDeniedPaths...)
	}
	if len(r.denied) > 0 {
		out.denied = append([]permissionDeniedPath(nil), r.denied...)
	}
	if len(r.unsupported) > 0 {
		out.unsupported = append([]unsupportedPath(nil), r.unsupported...)
	}
	if r.seenDenied != nil {
		out.seenDenied = maps.Clone(r.seenDenied)
	}
	return out
}

func isPermissionError(err error) bool {
	return err != nil && (errors.Is(err, os.ErrPermission) || os.IsPermission(err))
}

func wrapPermissionHint(op, relPath string, err error) error {
	if err == nil {
		return nil
	}
	if isPermissionError(err) {
		return fmt.Errorf("%s %q（%s）: %w", op, relPath, trimACLRemediationHint, err)
	}
	return fmt.Errorf("%s %q: %w", op, relPath, err)
}

func formatPermissionDeniedSummary(report LocalScanReport) string {
	if report.PermissionDeniedCount <= 0 {
		return ""
	}
	const maxSamples = 3
	samples := report.PermissionDeniedPaths
	if len(samples) > maxSamples {
		samples = samples[:maxSamples]
	}
	sampleText := strings.Join(samples, "、")
	if report.PermissionDeniedCount > len(samples) {
		sampleText += " 等"
	}
	if sampleText != "" {
		return fmt.Sprintf("跳过 %d 个无访问权限的本地路径（%s）：%s", report.PermissionDeniedCount, sampleText, trimACLRemediationHint)
	}
	return fmt.Sprintf("跳过 %d 个无访问权限的本地路径：%s", report.PermissionDeniedCount, trimACLRemediationHint)
}

func preserveSkippedBaselineEntries(entries map[string]LocalEntry, baseline map[string]BaselineEntry, relPath string, isDir bool) {
	if baseEntry, ok := baseline[relPath]; ok {
		entries[relPath] = LocalEntry{
			RelPath:   relPath,
			EntryType: baseEntry.EntryType,
			Size:      baseEntry.Size,
			ModTimeNs: baseEntry.LocalModTimeNs,
			Dev:       baseEntry.LocalDev,
			Ino:       baseEntry.LocalIno,
			HashAlgo:  baseEntry.LocalHashAlgo,
			Hash:      baseEntry.LocalHash,
			Skipped:   true,
		}
	} else if existing, ok := entries[relPath]; ok {
		existing.Skipped = true
		entries[relPath] = existing
	} else {
		et := EntryFile
		if isDir {
			et = EntryDir
		}
		entries[relPath] = LocalEntry{
			RelPath:   relPath,
			EntryType: et,
			Skipped:   true,
		}
	}
	if isDir && len(baseline) > 0 {
		prefix := relPath + "/"
		for k, baseEntry := range baseline {
			if strings.HasPrefix(k, prefix) {
				entries[k] = LocalEntry{
					RelPath:   k,
					EntryType: baseEntry.EntryType,
					Size:      baseEntry.Size,
					ModTimeNs: baseEntry.LocalModTimeNs,
					Dev:       baseEntry.LocalDev,
					Ino:       baseEntry.LocalIno,
					HashAlgo:  baseEntry.LocalHashAlgo,
					Hash:      baseEntry.LocalHash,
					Skipped:   true,
				}
			}
		}
	}
}

// ScanLocal walks rootDir and builds the current local tree snapshot.
// It skips ignored paths, reserved temporary files (.opensync.tmp.*), and
// the local trash directory (.opensync_trash).
//
// Level 1 Lazy Hashing: when a regular file exists in baseline with the exact
// same Size but drifted ModTimeNs (and preferredHash != provider.HashNone),
// ScanLocal lazily computes its content hash so ComputeDiff can avoid needless
// re-uploads when only timestamps changed.
func ScanLocal(
	ctx context.Context,
	rootDir string,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	preferredHash provider.HashAlgo,
	sizeFilters ...FileSizeFilter,
) (map[string]LocalEntry, error) {
	entries, _, err := ScanLocalWithReport(ctx, rootDir, ignore, baseline, preferredHash, sizeFilters...)
	return entries, err
}

// ScanLocalWithReport walks rootDir like ScanLocal and also returns a report of
// non-fatal single-entry permission denials (EACCES) that were gracefully skipped
// while preserving baseline entries with Skipped=true to prevent remote deletions.
func ScanLocalWithReport(
	ctx context.Context,
	rootDir string,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	preferredHash provider.HashAlgo,
	sizeFilters ...FileSizeFilter,
) (map[string]LocalEntry, LocalScanReport, error) {
	root, err := openLocalRoot(rootDir)
	if err != nil {
		return nil, LocalScanReport{}, err
	}
	defer root.Close()
	var sizeFilter FileSizeFilter
	if len(sizeFilters) > 0 {
		sizeFilter = sizeFilters[0]
	}
	return scanLocalRootWithReport(ctx, root, ignore, baseline, preferredHash, sizeFilter)
}

func openLocalRoot(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("local root %q must be an absolute path", dir)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, wrapPermissionHint("stat local root", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("local root %q is not a directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, wrapPermissionHint("open local root", dir, err)
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, fmt.Errorf("local root %q changed before it could be opened", dir)
	}
	return root, nil
}

func scanLocalRoot(ctx context.Context, root *os.Root, ignore *IgnoreMatcher, baseline map[string]BaselineEntry, preferredHash provider.HashAlgo, sizeFilter FileSizeFilter) (map[string]LocalEntry, error) {
	entries, _, err := scanLocalRootWithReport(ctx, root, ignore, baseline, preferredHash, sizeFilter)
	return entries, err
}

func scanLocalRootWithReport(ctx context.Context, root *os.Root, ignore *IgnoreMatcher, baseline map[string]BaselineEntry, preferredHash provider.HashAlgo, sizeFilter FileSizeFilter) (map[string]LocalEntry, LocalScanReport, error) {
	return scanLocalRootWithNFC(ctx, root, ignore, baseline, preferredHash, sizeFilter, false)
}

func scanLocalRootWithNFC(ctx context.Context, root *os.Root, ignore *IgnoreMatcher, baseline map[string]BaselineEntry, preferredHash provider.HashAlgo, sizeFilter FileSizeFilter, normalizeNFC bool) (map[string]LocalEntry, LocalScanReport, error) {
	return scanLocalRootWithExclusions(ctx, root, ignore, baseline, preferredHash, sizeFilter, normalizeNFC, false)
}

func scanLocalRootWithExclusions(ctx context.Context, root *os.Root, ignore *IgnoreMatcher, baseline map[string]BaselineEntry, preferredHash provider.HashAlgo, sizeFilter FileSizeFilter, normalizeNFC, keepExcluded bool) (map[string]LocalEntry, LocalScanReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, LocalScanReport{}, err
	}
	entries := make(map[string]LocalEntry)
	var report LocalScanReport

	if err := walkLocalSubtree(ctx, root, ".", ignore, baseline, nil, entries, &report, preferredHash, sizeFilter, normalizeNFC, keepExcluded); err != nil {
		return nil, report, err
	}
	if err := verifyOpenedLocalRoot(root); err != nil {
		return nil, report, err
	}
	return entries, report, nil
}

func walkLocalSubtree(
	ctx context.Context,
	root *os.Root,
	startRel string,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	cached map[string]LocalEntry,
	entries map[string]LocalEntry,
	report *LocalScanReport,
	preferredHash provider.HashAlgo,
	sizeFilter FileSizeFilter,
	normalizeNFC, keepExcluded bool,
) error {
	return fs.WalkDir(root.FS(), startRel, func(rawRelPath string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		relPath := NormalizeRelPathNFC(rawRelPath, normalizeNFC)
		if err != nil {
			if rawRelPath == "." {
				return wrapPermissionHint("scan local root", root.Name(), err)
			}
			// Skip vanished entries gracefully during concurrent local mutations.
			if d == nil && os.IsNotExist(err) {
				return nil
			}
			if isPermissionError(err) {
				isDir := d == nil || d.IsDir()
				base := path.Base(rawRelPath)
				if isReservedLocalName(base) || (ignore != nil && ignore.skipScan(relPath, isDir)) {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				report.recordPermissionDenied(rawRelPath, relPath, isDir)
				preserveSkippedBaselineEntries(entries, baseline, relPath, isDir)
				if entry, ok := entries[relPath]; ok && rawRelPath != relPath {
					entry.RawRelPath = rawRelPath
					entries[relPath] = entry
				}
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			return err
		}
		if rawRelPath == "." {
			return nil
		}
		base := d.Name()
		isDir := d.IsDir()
		if strings.HasPrefix(base, swapTempPrefix) {
			return fmt.Errorf("unresolved local swap at %q; recover it before syncing", relPath)
		}
		if keepExcluded && (isReservedLocalName(base) || ignore.skipScan(relPath, isDir)) {
			entryType := EntryFile
			if isDir {
				entryType = EntryDir
			}
			entries[relPath] = LocalEntry{RelPath: relPath, RawRelPath: rawPathIfDiff(rawRelPath, relPath), EntryType: entryType, Skipped: true}
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		// Always skip engine-internal temp files and trash directory.
		if isReservedLocalName(base) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip symlinks, sockets, pipes, and device nodes to prevent escaping authorized roots.
		modeType := d.Type()
		if modeType&os.ModeSymlink != 0 || (!isDir && !modeType.IsRegular()) {
			report.recordUnsupported(rawRelPath, relPath)
			if baseEntry, ok := baseline[relPath]; ok {
				entries[relPath] = LocalEntry{
					RelPath: relPath, RawRelPath: rawPathIfDiff(rawRelPath, relPath),
					EntryType: baseEntry.EntryType, Size: baseEntry.Size,
					ModTimeNs: baseEntry.LocalModTimeNs, Dev: baseEntry.LocalDev, Ino: baseEntry.LocalIno,
					HashAlgo: baseEntry.LocalHashAlgo, Hash: baseEntry.LocalHash,
					Skipped: true,
				}
			} else if keepExcluded {
				entries[relPath] = LocalEntry{RelPath: relPath, RawRelPath: rawPathIfDiff(rawRelPath, relPath), EntryType: EntryFile, Skipped: true}
			}
			return nil
		}

		if ignore != nil && ignore.skipScan(relPath, isDir) {
			if isDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !provider.ValidRelativePath(rawRelPath) || !provider.ValidRelativePath(relPath) {
			return fmt.Errorf("local path %q cannot be represented without changing its name", relPath)
		}
		if prev, exists := entries[relPath]; exists && prev.ActualPath() != rawRelPath {
			if _, statErr := root.Lstat(filepath.FromSlash(prev.ActualPath())); statErr == nil {
				return fmt.Errorf("NFC 文件名冲突: 本地存在 %q 与 %q（规范化后均为 %q）", prev.ActualPath(), rawRelPath, relPath)
			}
		}

		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			if isPermissionError(err) {
				report.recordPermissionDenied(rawRelPath, relPath, isDir)
				preserveSkippedBaselineEntries(entries, baseline, relPath, isDir)
				if entry, ok := entries[relPath]; ok && rawRelPath != relPath {
					entry.RawRelPath = rawRelPath
					entries[relPath] = entry
				}
				if isDir {
					return filepath.SkipDir
				}
				return nil
			}
			return err
		}

		entry, skip, buildErr := buildLocalEntryFromInfo(ctx, root, rawRelPath, relPath, info, baseline, cached, report, preferredHash, sizeFilter)
		if buildErr != nil {
			return buildErr
		}
		if !skip {
			if keepExcluded && entry.EntryType == EntryFile {
				entry.ChangeTimeNs = localChangeTimeNs(info)
			}
			entries[relPath] = entry
		}
		return nil
	})
}

func buildLocalEntryFromInfo(
	ctx context.Context,
	root *os.Root,
	rawRelPath string,
	relPath string,
	info os.FileInfo,
	baseline map[string]BaselineEntry,
	cached map[string]LocalEntry,
	report *LocalScanReport,
	preferredHash provider.HashAlgo,
	sizeFilter FileSizeFilter,
) (LocalEntry, bool /* skip */, error) {
	isDir := info.IsDir()
	dev, ino := extractDevIno(info)
	entry := LocalEntry{
		RelPath:    relPath,
		RawRelPath: rawPathIfDiff(rawRelPath, relPath),
		ModTimeNs:  info.ModTime().UnixNano(),
		Dev:        dev,
		Ino:        ino,
	}
	if isDir {
		entry.EntryType = EntryDir
		return entry, false, nil
	}

	entry.EntryType = EntryFile
	entry.Size = info.Size()
	if sizeFilter.Excludes(entry.Size) {
		entry.Skipped = true
		return entry, false, nil
	}

	// Reuse cached hash from persisted tree_local when file identity and metadata are unchanged.
	if cached != nil {
		if prev, ok := cached[relPath]; ok &&
			prev.EntryType == EntryFile &&
			prev.Size == entry.Size &&
			prev.ModTimeNs == entry.ModTimeNs &&
			prev.Dev == entry.Dev &&
			prev.Ino == entry.Ino &&
			prev.Hash != "" {
			entry.HashAlgo = prev.HashAlgo
			entry.Hash = prev.Hash
		}
	}

	// Level 1 Lazy Hashing: only compute hash if file is in baseline with
	// matching size but drifted mtime or inode.
	if baseline != nil {
		if baseEntry, ok := baseline[relPath]; ok && baseEntry.EntryType == EntryFile && baseEntry.Size == entry.Size {
			if entry.ModTimeNs != baseEntry.LocalModTimeNs || (baseEntry.LocalIno != 0 && ino != 0 && (dev != baseEntry.LocalDev || ino != baseEntry.LocalIno)) {
				algo := selectLocalHashAlgo(preferredHash, baseEntry.LocalHashAlgo)
				if algo != provider.HashNone && (entry.Hash == "" || !strings.EqualFold(entry.HashAlgo, string(algo))) {
					sum, matches, hashErr := computeVerifiedFileHash(ctx, root, filepath.FromSlash(rawRelPath), algo, entry.Size, entry.ModTimeNs)
					if hashErr != nil {
						if os.IsNotExist(hashErr) {
							return LocalEntry{}, true, nil
						}
						if isPermissionError(hashErr) {
							report.recordPermissionDenied(rawRelPath, relPath, false)
							preserveSkippedBaselineEntries(map[string]LocalEntry{}, baseline, relPath, false)
							if base, hasBase := baseline[relPath]; hasBase {
								return LocalEntry{
									RelPath:    relPath,
									RawRelPath: rawPathIfDiff(rawRelPath, relPath),
									EntryType:  base.EntryType,
									Size:       base.Size,
									ModTimeNs:  base.LocalModTimeNs,
									Dev:        base.LocalDev,
									Ino:        base.LocalIno,
									HashAlgo:   base.LocalHashAlgo,
									Hash:       base.LocalHash,
									Skipped:    true,
								}, false, nil
							}
							return LocalEntry{RelPath: relPath, RawRelPath: rawPathIfDiff(rawRelPath, relPath), EntryType: EntryFile, Skipped: true}, false, nil
						}
						return LocalEntry{}, true, hashErr
					}
					if matches {
						entry.HashAlgo = string(algo)
						entry.Hash = sum
					}
				}
			}
		}
	}
	return entry, false, nil
}

// materializeLocalSnapshot expands a shared raw scan into one task's local
// view. entries must be a private map returned by the snapshot cache; this
// function mutates it. Permission placeholders, cached hashes, and
// baseline-dependent lazy hashes are applied here, never to the shared snapshot.
func materializeLocalSnapshot(
	ctx context.Context,
	root *os.Root,
	entries map[string]LocalEntry,
	rawReport LocalScanReport,
	baseline map[string]BaselineEntry,
	existing map[string]LocalEntry,
	preferredHash provider.HashAlgo,
	snapshotID string,
) (map[string]LocalEntry, LocalScanReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, LocalScanReport{}, err
	}
	if entries == nil {
		entries = make(map[string]LocalEntry)
	}
	report := rawReport.clone()

	for _, denied := range rawReport.denied {
		preserveSkippedBaselineEntries(entries, baseline, denied.RelPath, denied.IsDir)
		if entry, ok := entries[denied.RelPath]; ok {
			if raw := rawPathIfDiff(denied.RawRelPath, denied.RelPath); raw != "" {
				entry.RawRelPath = raw
			}
			entries[denied.RelPath] = entry
		}
	}
	for _, unsupported := range rawReport.unsupported {
		baseEntry, ok := baseline[unsupported.RelPath]
		if !ok {
			continue
		}
		entries[unsupported.RelPath] = LocalEntry{
			RelPath:    unsupported.RelPath,
			RawRelPath: rawPathIfDiff(unsupported.RawRelPath, unsupported.RelPath),
			EntryType:  baseEntry.EntryType,
			Size:       baseEntry.Size,
			ModTimeNs:  baseEntry.LocalModTimeNs,
			Dev:        baseEntry.LocalDev,
			Ino:        baseEntry.LocalIno,
			HashAlgo:   baseEntry.LocalHashAlgo,
			Hash:       baseEntry.LocalHash,
			Skipped:    true,
		}
	}

	// Reuse hashes persisted by this task when the file identity and metadata
	// are unchanged. The shared raw snapshot deliberately carries no hashes.
	for rel, entry := range entries {
		if entry.EntryType != EntryFile || entry.Skipped {
			continue
		}
		prev, ok := existing[rel]
		if !ok || prev.EntryType != EntryFile || prev.Size != entry.Size ||
			prev.ModTimeNs != entry.ModTimeNs || prev.Dev != entry.Dev ||
			prev.Ino != entry.Ino || prev.Hash == "" {
			continue
		}
		entry.HashAlgo = prev.HashAlgo
		entry.Hash = prev.Hash
		entries[rel] = entry
	}

	candidates := make([]string, 0)
	for rel, entry := range entries {
		if entry.Skipped || entry.EntryType != EntryFile {
			continue
		}
		base, ok := baseline[rel]
		if !ok || base.EntryType != EntryFile || base.Size != entry.Size {
			continue
		}
		inodeChanged := base.LocalIno != 0 && entry.Ino != 0 &&
			(entry.Dev != base.LocalDev || entry.Ino != base.LocalIno)
		if entry.ModTimeNs == base.LocalModTimeNs && !inodeChanged {
			continue
		}
		algo := selectLocalHashAlgo(preferredHash, base.LocalHashAlgo)
		if algo == provider.HashNone || (entry.Hash != "" && strings.EqualFold(entry.HashAlgo, string(algo))) {
			continue
		}
		candidates = append(candidates, rel)
	}
	sort.Strings(candidates)

	for _, rel := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, report, err
		}
		entry, ok := entries[rel]
		if !ok {
			continue
		}
		base := baseline[rel]
		algo := selectLocalHashAlgo(preferredHash, base.LocalHashAlgo)
		if algo == provider.HashNone {
			continue
		}
		sum, matches, err := computeVerifiedFileHash(
			ctx, root, filepath.FromSlash(entry.ActualPath()), algo, entry.Size, entry.ModTimeNs,
		)
		if err != nil {
			if os.IsNotExist(err) {
				delete(entries, rel)
				continue
			}
			if isPermissionError(err) {
				report.recordPermissionDenied(entry.ActualPath(), rel, false)
				preserveSkippedBaselineEntries(entries, baseline, rel, false)
				if current, ok := entries[rel]; ok {
					if raw := rawPathIfDiff(entry.ActualPath(), rel); raw != "" {
						current.RawRelPath = raw
					}
					entries[rel] = current
				}
				continue
			}
			return nil, report, err
		}
		if !matches {
			continue
		}
		entry.HashAlgo = string(algo)
		entry.Hash = sum
		entries[rel] = entry
	}
	if snapshotID != "" {
		for rel, entry := range entries {
			entry.SnapshotID = snapshotID
			entries[rel] = entry
		}
	}
	if root != nil {
		if err := verifyOpenedLocalRoot(root); err != nil {
			return nil, report, err
		}
	}
	return entries, report, nil
}

// applyLocalSizeLimit normalizes Skipped flags on cached LocalEntry maps loaded
// from SQLite (which does not persist the transient Skipped flag).
func applyLocalSizeLimit(entries map[string]LocalEntry, sizeFilter FileSizeFilter) map[string]LocalEntry {
	out := maps.Clone(entries)
	if out == nil {
		return make(map[string]LocalEntry)
	}
	if sizeFilter.MinBytes <= 0 && sizeFilter.MaxBytes <= 0 {
		return out
	}
	for p, e := range out {
		if e.EntryType == EntryFile && sizeFilter.Excludes(e.Size) {
			e.Skipped = true
			out[p] = e
		}
	}
	return out
}

func pruneLocalEntrySubtree(entries map[string]LocalEntry, relPath string) {
	delete(entries, relPath)
	prefix := relPath + "/"
	for k := range entries {
		if strings.HasPrefix(k, prefix) {
			delete(entries, k)
		}
	}
}

func hasReservedAncestor(relPath string) bool {
	if isReservedLocalName(path.Base(relPath)) {
		return true
	}
	for _, anc := range AncestorDirs(relPath) {
		if isReservedLocalName(path.Base(anc)) {
			return true
		}
	}
	return false
}

func hasIgnoredAncestor(relPath string, ignore *IgnoreMatcher) bool {
	if ignore == nil {
		return false
	}
	for _, anc := range AncestorDirs(relPath) {
		if ignore.skipScan(anc, true) {
			return true
		}
	}
	return false
}

// scanLocalPartialPaths incrementally refreshes only the specified dirty relative
// paths (and subtrees for dirty directories) inside existing, avoiding a full
// local fs.WalkDir on watch/delta runs when inotify coverage is complete.
// Returns needFull=true if any dirty path targets the sync root itself.
func scanLocalPartialPaths(
	ctx context.Context,
	root *os.Root,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	existing map[string]LocalEntry,
	dirtyPaths []string,
	preferredHash provider.HashAlgo,
	sizeFilter FileSizeFilter,
) (map[string]LocalEntry, LocalScanReport, bool /* needFull */, error) {
	return scanLocalPartialPathsWithNFC(ctx, root, ignore, baseline, existing, dirtyPaths, preferredHash, sizeFilter, false)
}

func scanLocalPartialPathsWithNFC(
	ctx context.Context,
	root *os.Root,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	existing map[string]LocalEntry,
	dirtyPaths []string,
	preferredHash provider.HashAlgo,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
) (map[string]LocalEntry, LocalScanReport, bool /* needFull */, error) {
	if err := ctx.Err(); err != nil {
		return nil, LocalScanReport{}, false, err
	}

	unique := make([]string, 0, len(dirtyPaths))
	seen := make(map[string]bool, len(dirtyPaths))
	for _, raw := range dirtyPaths {
		rel := NormalizeRelPath(raw)
		if rel == "" {
			return nil, LocalScanReport{}, true, nil
		}
		if !seen[rel] {
			seen[rel] = true
			unique = append(unique, rel)
		}
	}
	sort.Strings(unique)

	out := applyLocalSizeLimit(existing, sizeFilter)
	var report LocalScanReport
	walkedDirs := make(map[string]bool)

	isCoveredByWalkedDir := func(rel string) bool {
		for _, anc := range AncestorDirs(rel) {
			if walkedDirs[anc] {
				return true
			}
		}
		return false
	}

	for _, rawRelPath := range unique {
		if err := ctx.Err(); err != nil {
			return nil, report, false, err
		}
		relPath := NormalizeRelPathNFC(rawRelPath, normalizeNFC)
		if isCoveredByWalkedDir(relPath) {
			continue
		}

		base := path.Base(rawRelPath)
		name := filepath.FromSlash(rawRelPath)
		info, statErr := root.Lstat(name)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				if prev, ok := out[relPath]; !ok || prev.ActualPath() == rawRelPath {
					pruneLocalEntrySubtree(out, relPath)
				} else if _, prevErr := root.Lstat(filepath.FromSlash(prev.ActualPath())); os.IsNotExist(prevErr) {
					pruneLocalEntrySubtree(out, relPath)
				}
				continue
			}
			if isPermissionError(statErr) {
				prev, hasPrev := out[relPath]
				baseEntry, hasBase := baseline[relPath]
				isDir := (hasPrev && prev.EntryType == EntryDir) || (hasBase && baseEntry.EntryType == EntryDir)
				if hasReservedAncestor(relPath) || hasIgnoredAncestor(relPath, ignore) || (ignore != nil && ignore.skipScan(relPath, isDir)) {
					pruneLocalEntrySubtree(out, relPath)
					continue
				}
				report.recordPermissionDenied(rawRelPath, relPath, isDir)
				preserveSkippedBaselineEntries(out, baseline, relPath, isDir)
				if entry, ok := out[relPath]; ok && rawRelPath != relPath {
					entry.RawRelPath = rawRelPath
					out[relPath] = entry
				}
				continue
			}
			return nil, report, false, statErr
		}

		if strings.HasPrefix(base, swapTempPrefix) {
			return nil, report, false, fmt.Errorf("unresolved local swap at %q; recover it before syncing", relPath)
		}
		isDir := info.IsDir()
		if hasReservedAncestor(relPath) || hasIgnoredAncestor(relPath, ignore) || (ignore != nil && ignore.skipScan(relPath, isDir)) {
			pruneLocalEntrySubtree(out, relPath)
			continue
		}
		if !provider.ValidRelativePath(rawRelPath) || !provider.ValidRelativePath(relPath) {
			return nil, report, false, fmt.Errorf("local path %q cannot be represented without changing its name", relPath)
		}
		if prev, exists := out[relPath]; exists && prev.ActualPath() != rawRelPath {
			if _, prevErr := root.Lstat(filepath.FromSlash(prev.ActualPath())); prevErr == nil {
				return nil, report, false, fmt.Errorf("NFC 文件名冲突: 本地存在 %q 与 %q（规范化后均为 %q）", prev.ActualPath(), rawRelPath, relPath)
			}
		}

		modeType := info.Mode().Type()
		if modeType&os.ModeSymlink != 0 || (!isDir && !modeType.IsRegular()) {
			pruneLocalEntrySubtree(out, relPath)
			if baseEntry, ok := baseline[relPath]; ok {
				out[relPath] = LocalEntry{
					RelPath: relPath, RawRelPath: rawPathIfDiff(rawRelPath, relPath),
					EntryType: baseEntry.EntryType, Size: baseEntry.Size,
					ModTimeNs: baseEntry.LocalModTimeNs, Dev: baseEntry.LocalDev, Ino: baseEntry.LocalIno,
					HashAlgo: baseEntry.LocalHashAlgo, Hash: baseEntry.LocalHash,
					Skipped: true,
				}
			}
			continue
		}

		// Ensure ancestor directory records exist in out for newly created nested paths.
		for _, rawAnc := range AncestorDirs(rawRelPath) {
			anc := NormalizeRelPathNFC(rawAnc, normalizeNFC)
			if _, ok := out[anc]; ok {
				continue
			}
			if ancInfo, aerr := root.Lstat(filepath.FromSlash(rawAnc)); aerr == nil && ancInfo.IsDir() {
				dev, ino := extractDevIno(ancInfo)
				out[anc] = LocalEntry{
					RelPath:    anc,
					RawRelPath: rawPathIfDiff(rawAnc, anc),
					EntryType:  EntryDir,
					ModTimeNs:  ancInfo.ModTime().UnixNano(),
					Dev:        dev,
					Ino:        ino,
				}
			}
		}

		if isDir {
			walkedDirs[relPath] = true
			pruneLocalEntrySubtree(out, relPath)
			if err := walkLocalSubtree(ctx, root, rawRelPath, ignore, baseline, existing, out, &report, preferredHash, sizeFilter, normalizeNFC, false); err != nil {
				return nil, report, false, err
			}
			continue
		}

		// Regular file: clear any stale descendants if a dir was replaced by a file.
		if prev, ok := out[relPath]; ok && prev.EntryType == EntryDir {
			pruneLocalEntrySubtree(out, relPath)
		}
		entry, skip, buildErr := buildLocalEntryFromInfo(ctx, root, rawRelPath, relPath, info, baseline, existing, &report, preferredHash, sizeFilter)
		if buildErr != nil {
			return nil, report, false, buildErr
		}
		if skip {
			delete(out, relPath)
		} else {
			out[relPath] = entry
		}
	}

	if err := verifyOpenedLocalRoot(root); err != nil {
		return nil, report, false, err
	}
	return out, report, false, nil
}

// scanLocalDirtyDirsWithNFC refreshes only the given directories inside existing.
// Recursive dirs are walked in full; the others have their direct children
// re-listed while untouched subdirectories keep their cached subtrees.
// Returns needFull=true if the sync root itself needs a recursive walk.
func scanLocalDirtyDirsWithNFC(
	ctx context.Context,
	root *os.Root,
	ignore *IgnoreMatcher,
	baseline map[string]BaselineEntry,
	existing map[string]LocalEntry,
	dirs []DirtyDir,
	preferredHash provider.HashAlgo,
	sizeFilter FileSizeFilter,
	normalizeNFC bool,
) (map[string]LocalEntry, LocalScanReport, bool /* needFull */, error) {
	recursive := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		rel := NormalizeRelPath(d.RelPath)
		if d.Recursive {
			if rel == "" {
				return nil, LocalScanReport{}, true, nil
			}
			recursive[rel] = true
		}
	}
	coveredByRecursive := func(rel string) bool {
		if recursive[rel] {
			return true
		}
		for _, anc := range AncestorDirs(rel) {
			if recursive[anc] {
				return true
			}
		}
		return false
	}

	// The per-path scanner walks recursive dirs and skips paths beneath them.
	paths := make([]string, 0, len(dirs))
	for rel := range recursive {
		paths = append(paths, rel)
	}

	// Direct children of non-recursive dirs that only need their own entry refreshed.
	type dirRefresh struct{ raw, rel string }
	var refreshDirs []dirRefresh
	children := make(map[string]map[string]LocalEntry)
	for rel, e := range existing {
		parent := ParentPath(rel)
		if children[parent] == nil {
			children[parent] = make(map[string]LocalEntry)
		}
		children[parent][rel] = e
	}
	seenDir := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, LocalScanReport{}, false, err
		}
		rawDir := NormalizeRelPath(d.RelPath)
		if d.Recursive || seenDir[rawDir] || (rawDir != "" && coveredByRecursive(rawDir)) {
			continue
		}
		seenDir[rawDir] = true
		dir := NormalizeRelPathNFC(rawDir, normalizeNFC)
		if rawDir != "" && (hasReservedAncestor(rawDir) || hasIgnoredAncestor(dir, ignore) || (ignore != nil && ignore.skipScan(dir, true))) {
			paths = append(paths, rawDir)
			continue
		}
		name := "."
		if rawDir != "" {
			name = rawDir
		}
		listed, err := fs.ReadDir(root.FS(), name)
		if err != nil {
			if rawDir == "" {
				// Leave root-level failures to the full scan and its error reporting.
				return nil, LocalScanReport{}, true, nil
			}
			// Vanished or unreadable: let the per-path scanner prune or preserve it.
			paths = append(paths, rawDir)
			continue
		}
		if rawDir != "" {
			if prev, ok := existing[dir]; ok && prev.EntryType == EntryDir {
				refreshDirs = append(refreshDirs, dirRefresh{raw: rawDir, rel: dir})
			} else {
				paths = append(paths, rawDir)
				continue
			}
		}
		onDisk := make(map[string]bool, len(listed))
		for _, de := range listed {
			rawChild := de.Name()
			if rawDir != "" {
				rawChild = rawDir + "/" + rawChild
			}
			child := NormalizeRelPathNFC(rawChild, normalizeNFC)
			onDisk[child] = true
			if de.IsDir() && de.Type()&os.ModeSymlink == 0 {
				if prev, ok := existing[child]; ok && prev.EntryType == EntryDir && prev.ActualPath() == rawChild {
					// Untouched subdirectory: refresh its own entry, keep the cached subtree.
					refreshDirs = append(refreshDirs, dirRefresh{raw: rawChild, rel: child})
					continue
				}
			}
			paths = append(paths, rawChild)
		}
		for child, prev := range children[dir] {
			if !onDisk[child] {
				paths = append(paths, prev.ActualPath())
			}
		}
	}

	out, report, needFull, err := scanLocalPartialPathsWithNFC(ctx, root, ignore, baseline, existing, paths, preferredHash, sizeFilter, normalizeNFC)
	if err != nil || needFull {
		return out, report, needFull, err
	}
	for _, d := range refreshDirs {
		if hasReservedAncestor(d.raw) || hasIgnoredAncestor(d.rel, ignore) || (ignore != nil && ignore.skipScan(d.rel, true)) {
			continue
		}
		info, statErr := root.Lstat(filepath.FromSlash(d.raw))
		if statErr != nil || !info.IsDir() {
			continue
		}
		entry, _, buildErr := buildLocalEntryFromInfo(ctx, root, d.raw, d.rel, info, baseline, existing, &report, preferredHash, sizeFilter)
		if buildErr != nil {
			return nil, report, false, buildErr
		}
		out[d.rel] = entry
	}
	return out, report, false, nil
}

func verifyOpenedLocalRoot(root *os.Root) error {
	opened, err := root.Stat(".")
	if err != nil {
		return err
	}
	current, err := os.Lstat(root.Name())
	if err != nil || !os.SameFile(opened, current) {
		return fmt.Errorf("local root %q changed during syncing", root.Name())
	}
	return nil
}

func isReservedLocalName(base string) bool {
	return base == TrashDir || strings.HasPrefix(base, TempPrefix)
}

func selectLocalHashAlgo(preferred provider.HashAlgo, baselineAlgo string) provider.HashAlgo {
	if b := provider.HashAlgo(strings.ToLower(strings.TrimSpace(baselineAlgo))); isSupportedHashAlgo(b) {
		return b
	}
	if isSupportedHashAlgo(preferred) {
		return preferred
	}
	return provider.HashNone
}

// populateCrossSideLocalHashes lazily computes local content hashes for regular
// files that exist on both local and remote with identical non-zero sizes when
// cross-side content verification can prevent false conflicts or redundant
// transfers (e.g., initial sync create_create, dual modify_modify, or baseline
// rows missing hashes). Unchanged baseline pairs and client-side encrypted tasks
// are skipped with zero disk I/O.
func populateCrossSideLocalHashes(
	ctx context.Context,
	root *os.Root,
	baseline map[string]BaselineEntry,
	loadPrevLocal func() map[string]LocalEntry,
	localSnap map[string]LocalEntry,
	remoteSnap map[string]RemoteEntry,
	caps ProviderCaps,
	report *LocalScanReport,
) error {
	if caps.CryptEnabled || caps.CompressionEnabled || root == nil || len(localSnap) == 0 || len(remoteSnap) == 0 {
		return nil
	}

	candidates := make([]string, 0)
	for p, loc := range localSnap {
		if loc.Skipped || loc.EntryType != EntryFile || loc.Size <= 0 {
			continue
		}
		rem, ok := remoteSnap[p]
		if !ok || rem.EntryType != EntryFile || rem.Size != loc.Size {
			continue
		}
		remAlgo := provider.HashAlgo(strings.ToLower(strings.TrimSpace(rem.HashAlgo)))
		if rem.Hash == "" || !isSupportedHashAlgo(remAlgo) {
			continue
		}
		if loc.Hash != "" && strings.EqualFold(loc.HashAlgo, string(remAlgo)) {
			continue
		}

		base, hasBase := baseline[p]
		ls, _ := classifyLocal(base, hasBase, loc, true, caps)
		rs, _ := classifyRemote(base, hasBase, rem, true, caps)
		if ls == sideUnchanged && rs == sideUnchanged {
			continue
		}
		// If local is unchanged relative to baseline and baseline already holds a
		// compatible local hash that differs from remote's hash, content cannot match.
		if ls == sideUnchanged && hasBase && base.LocalHash != "" &&
			hashAlgoCompatible(base.LocalHashAlgo, string(remAlgo)) &&
			!strings.EqualFold(base.LocalHash, rem.Hash) {
			continue
		}

		candidates = append(candidates, p)
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.Strings(candidates)

	var prevLocal map[string]LocalEntry
	if loadPrevLocal != nil {
		prevLocal = loadPrevLocal()
	}

	for _, p := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		loc, ok := localSnap[p]
		if !ok {
			continue
		}
		rem := remoteSnap[p]
		remAlgo := provider.HashAlgo(strings.ToLower(strings.TrimSpace(rem.HashAlgo)))

		// Reuse cached hash from tree_local when file identity and metadata match.
		if prevLocal != nil {
			if prev, ok := prevLocal[p]; ok &&
				prev.EntryType == EntryFile &&
				prev.Size == loc.Size &&
				prev.ModTimeNs == loc.ModTimeNs &&
				prev.Dev == loc.Dev &&
				prev.Ino == loc.Ino &&
				prev.Hash != "" &&
				strings.EqualFold(prev.HashAlgo, string(remAlgo)) {
				loc.HashAlgo = string(remAlgo)
				loc.Hash = prev.Hash
				localSnap[p] = loc
				continue
			}
		}

		sum, okMatch, err := computeVerifiedFileHash(ctx, root, filepath.FromSlash(loc.ActualPath()), remAlgo, loc.Size, loc.ModTimeNs)
		if err != nil {
			if os.IsNotExist(err) {
				delete(localSnap, p)
				continue
			}
			if isPermissionError(err) {
				report.recordPermissionDenied(loc.ActualPath(), p, false)
				preserveSkippedBaselineEntries(localSnap, baseline, p, false)
				continue
			}
			return err
		}
		if !okMatch {
			// File mutated concurrently while hashing; leave hash empty so we never
			// attach a mismatched hash to a stale snapshot.
			continue
		}
		loc.HashAlgo = string(remAlgo)
		loc.Hash = sum
		localSnap[p] = loc
	}
	return nil
}

func computeVerifiedFileHash(
	ctx context.Context,
	root *os.Root,
	name string,
	algo provider.HashAlgo,
	expectedSize int64,
	expectedModTimeNs int64,
) (string, bool, error) {
	h := newContentHasher(algo)
	if h == nil {
		return "", false, nil
	}
	f, err := root.Open(name)
	if err != nil {
		return "", false, err
	}
	defer f.Close()

	fi1, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if !fi1.Mode().IsRegular() || fi1.Size() != expectedSize || fi1.ModTime().UnixNano() != expectedModTimeNs {
		return "", false, nil
	}

	// Sibling upload_only tasks on the same local tree share one hash per file version,
	// and one read also fills the algorithms their remotes prefer.
	if cache := localHashCacheFrom(ctx); cache != nil {
		if key, ok := localHashKeyFromInfo(fi1, algo); ok {
			return cache.compute(ctx, key, func() (string, bool, error) {
				extras := cache.claimSiblings(fi1, algo, siblingHashAlgosFrom(ctx))
				hs := []hash.Hash{h}
				for _, e := range extras {
					hs = append(hs, newContentHasher(e.key.algo))
				}
				mh := &multiHasher{hs: hs}
				raw, matches, err := hashOpenedFile(ctx, f, mh, expectedSize, expectedModTimeNs)
				parts := []string(nil)
				if err == nil && matches {
					parts = mh.split(raw)
				}
				for i, e := range extras {
					sum := ""
					if parts != nil {
						sum = parts[i+1]
					}
					cache.finish(e.key, e.flight, sum, sum != "")
				}
				if parts == nil {
					return "", false, err
				}
				return parts[0], true, nil
			})
		}
	}
	raw, matches, err := hashOpenedFile(ctx, f, h, expectedSize, expectedModTimeNs)
	if err != nil || !matches {
		return "", false, err
	}
	return hex.EncodeToString(raw), true, nil
}

// hashOpenedFile streams f into h, verifies the file did not change while hashing, and
// returns the raw digest.
func hashOpenedFile(ctx context.Context, f *os.File, h hash.Hash, expectedSize, expectedModTimeNs int64) ([]byte, bool, error) {
	buf := make([]byte, 128*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			total += int64(n)
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, false, rerr
		}
	}
	if total != expectedSize {
		return nil, false, nil
	}

	fi2, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if fi2.Size() != expectedSize || fi2.ModTime().UnixNano() != expectedModTimeNs {
		return nil, false, nil
	}
	return h.Sum(nil), true, nil
}

func isSupportedHashAlgo(algo provider.HashAlgo) bool {
	switch algo {
	case provider.HashMD5, provider.HashSHA1, provider.HashSHA256, provider.HashQuickXor, provider.HashDropbox:
		return true
	default:
		return false
	}
}

func newContentHasher(algo provider.HashAlgo) hash.Hash {
	switch algo {
	case provider.HashMD5:
		return md5.New()
	case provider.HashSHA1:
		return sha1.New()
	case provider.HashSHA256:
		return sha256.New()
	case provider.HashQuickXor:
		return newQuickXorHash()
	case provider.HashDropbox:
		return dbhash.New()
	default:
		return nil
	}
}

func computeFileHash(ctx context.Context, root *os.Root, name string, algo provider.HashAlgo) (string, error) {
	h := newContentHasher(algo)
	if h == nil {
		return "", nil
	}
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()

	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// quickXorHash implements Microsoft's 160-bit QuickXorHash (shift = 11 bits)
// in pure Go without external dependencies, matching OneDrive and rclone output.
type quickXorHash struct {
	data       [20]byte
	size       uint64
	shiftSoFar int
}

const (
	quickXorWidthInBits = 160
	quickXorShift       = 11
	quickXorSize        = 20
)

func newQuickXorHash() hash.Hash {
	return &quickXorHash{}
}

func (q *quickXorHash) Reset() {
	q.data = [20]byte{}
	q.size = 0
	q.shiftSoFar = 0
}

func (q *quickXorHash) Size() int      { return quickXorSize }
func (q *quickXorHash) BlockSize() int { return 64 }

func (q *quickXorHash) Write(p []byte) (int, error) {
	shift := q.shiftSoFar
	for _, b := range p {
		byteIdx := shift / 8
		bitShift := uint(shift % 8)
		q.data[byteIdx] ^= b << bitShift
		if bitShift > 0 {
			nextIdx := byteIdx + 1
			if nextIdx == quickXorSize {
				nextIdx = 0
			}
			q.data[nextIdx] ^= b >> (8 - bitShift)
		}
		shift += quickXorShift
		if shift >= quickXorWidthInBits {
			shift -= quickXorWidthInBits
		}
	}
	q.shiftSoFar = shift
	q.size += uint64(len(p))
	return len(p), nil
}

func (q *quickXorHash) Sum(b []byte) []byte {
	out := q.data
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], q.size)
	for i := 0; i < 8; i++ {
		out[quickXorSize-8+i] ^= lenBuf[i]
	}
	return append(b, out[:]...)
}
