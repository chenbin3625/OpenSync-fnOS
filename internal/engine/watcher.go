package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/fnos"
)

var errWatchQuota = errors.New("inotify watch quota reached")

const (
	defaultDebounceWindow  = 3 * time.Second
	defaultStabilityWindow = 1 * time.Second
	defaultMaxWatchRatio   = 0.80
	maxStabilityRetries    = 30

	// Auto dirty thresholds scale with the number of watched directories of a task.
	minAutoDirtyPathLimit = 256
	maxAutoDirtyPathLimit = 8192
	minAutoDirtyDirLimit  = 16
	maxAutoDirtyDirLimit  = 512
	// Stability probing stats every tracked file twice; keep that bounded.
	maxTrackedStabilityFiles = 1024
)

// WatchThresholds are the runtime-tunable dirty tracking and inotify quota limits.
// Zero values select the defaults: dirty limits scale with the task's watched
// directory count and the quota threshold falls back to WatcherConfig.MaxWatchRatio.
type WatchThresholds struct {
	DirtyPathLimit int // changed paths tracked one by one before merging them by directory
	DirtyDirLimit  int // merged directories before falling back to a full local scan
	QuotaPercent   int // share of max_user_watches the watcher may use
}

// AutoDirtyPathLimit returns the default per-path tracking limit for a tree with dirs watched directories.
func AutoDirtyPathLimit(dirs int) int {
	return min(max(dirs*8, minAutoDirtyPathLimit), maxAutoDirtyPathLimit)
}

// AutoDirtyDirLimit returns the default merged-directory limit for a tree with dirs watched directories.
func AutoDirtyDirLimit(dirs int) int {
	return min(max(dirs/4, minAutoDirtyDirLimit), maxAutoDirtyDirLimit)
}

// DirtyDir is a directory to rescan after per-path tracking overflowed.
// Recursive dirs had a directory event and are walked in full; the others
// only need their direct children refreshed.
type DirtyDir struct {
	RelPath   string
	Recursive bool
}

// DirtySnapshot is the drained watch state of one task.
type DirtySnapshot struct {
	Paths     []string   // exact changed paths (raw on-disk relative paths)
	Dirs      []DirtyDir // directories to rescan once Paths overflowed
	Overflow  bool       // too many changes even per directory: scan the whole tree
	Reason    string     // why Dirs or Overflow were used
	PathLimit int
	DirLimit  int

	registration *watchedTask
	pathTypes    map[string]bool
	mergedPaths  int
}

// Empty reports whether no local change was recorded.
func (d DirtySnapshot) Empty() bool {
	return !d.Overflow && len(d.Paths) == 0 && len(d.Dirs) == 0
}

// WatcherConfig tunes LocalWatcher debounce, stability probing, and inotify quota limits.
type WatcherConfig struct {
	DebounceWindow  time.Duration // default 3s
	StabilityWindow time.Duration // default 1s (auto-scaled when DebounceWindow < 1s and unset)
	MaxWatchRatio   float64       // default 0.80
	MaxUserWatches  int           // 0 reads /proc/sys/fs/inotify/max_user_watches on Linux
}

type watchedTask struct {
	taskID          string
	rootDir         string
	evalRoot        string
	rootInfo        os.FileInfo
	ignore          *IgnoreMatcher
	dirs            map[string]struct{}
	timer           *time.Timer
	dirtyPaths      map[string]struct{}
	dirtyRelPaths   map[string]bool // value: the event was for a directory
	dirtyDirs       map[string]bool // value: walk the directory recursively
	dirtyMerged     int             // changed paths folded into dirtyDirs
	dirtyOverflow   bool
	overflowReason  string
	watchIncomplete bool
	watchError      bool
	networkFS       bool
	watchEpoch      uint64
	gen             uint64
	retryCount      int
}

type fileStatSnap struct {
	size    int64
	mtimeNs int64
}

// LocalWatcher wraps fsnotify to watch enabled sync task trees recursively with
// inotify quota protection, echo suppression, debouncing, and write-stability verification.
type LocalWatcher struct {
	fsw     *fsnotify.Watcher
	onDirty func(taskID string)
	events  EventSink

	debounceWindow  time.Duration
	stabilityWindow time.Duration
	maxWatchRatio   float64
	maxUserWatches  int

	dirOpMu           sync.Mutex // serializes fsw.Add / fsw.Remove against dirRefCount updates; acquire before mu
	mu                sync.Mutex
	thresholds        WatchThresholds
	tasks             map[string]*watchedTask
	dirRefCount       map[string]int
	rootSeqs          map[string]uint64
	rootWatchStart    map[string]uint64
	rootGenerations   map[string]uint64
	suppressed        map[string]echoSuppression
	lastSuppressPrune time.Time
	nextWatchEpoch    uint64
	quotaAlerted      bool
	started           bool
	closed            bool
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
}

// NewLocalWatcher constructs a LocalWatcher. Call Start(ctx) to begin processing events
// and Close() to release fsnotify handles and background goroutines cleanly.
func NewLocalWatcher(onDirty func(taskID string), events EventSink, cfgs ...WatcherConfig) (*LocalWatcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create fsnotify watcher: %w", err)
	}

	var cfg WatcherConfig
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}

	debounce := cfg.DebounceWindow
	if debounce <= 0 {
		debounce = defaultDebounceWindow
	}
	stability := cfg.StabilityWindow
	if stability <= 0 {
		if debounce < defaultStabilityWindow {
			stability = debounce / 4
			if stability < 15*time.Millisecond {
				stability = 15 * time.Millisecond
			}
		} else {
			stability = defaultStabilityWindow
		}
	}
	ratio := cfg.MaxWatchRatio
	if ratio <= 0 || ratio > 1 {
		ratio = defaultMaxWatchRatio
	}
	maxWatches := cfg.MaxUserWatches
	if maxWatches <= 0 {
		if info := fnos.ReadInotifyInfo(); info.Supported && info.MaxUserWatches > 0 {
			maxWatches = info.MaxUserWatches
		}
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &LocalWatcher{
		fsw:             fsw,
		onDirty:         onDirty,
		events:          events,
		debounceWindow:  debounce,
		stabilityWindow: stability,
		maxWatchRatio:   ratio,
		maxUserWatches:  maxWatches,
		tasks:           make(map[string]*watchedTask),
		dirRefCount:     make(map[string]int),
		rootSeqs:        make(map[string]uint64),
		rootWatchStart:  make(map[string]uint64),
		rootGenerations: make(map[string]uint64),
		suppressed:      make(map[string]echoSuppression),
		ctx:             ctx,
		cancel:          cancel,
	}, nil
}

// Start launches the fsnotify event loop goroutine. Safe to call once.
func (w *LocalWatcher) Start(ctx context.Context) {
	w.mu.Lock()
	if w.started || w.closed {
		w.mu.Unlock()
		return
	}
	w.started = true
	if ctx != nil {
		prevCancel := w.cancel
		w.ctx, w.cancel = context.WithCancel(ctx)
		if prevCancel != nil {
			prevCancel()
		}
	}
	w.wg.Add(1)
	w.mu.Unlock()

	go w.eventLoop()
}

// Close stops all timers, closes fsnotify, and waits for all background probes to finish.
func (w *LocalWatcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	cancel := w.cancel
	for _, t := range w.tasks {
		if t.timer != nil {
			t.timer.Stop()
			t.timer = nil
		}
	}
	w.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	err := w.fsw.Close()
	w.wg.Wait()
	return err
}

// echoSuppression is an active echo-suppression entry. Once the engine has
// finished writing the path, written holds the state it left behind; events
// are then only echoes while the path still has exactly that state.
type echoSuppression struct {
	expires time.Time
	written *localPathState
}

// localPathState is the observable state of a local path after an engine write.
type localPathState struct {
	exists       bool
	isDir        bool
	size         int64
	modTimeNs    int64
	changeTimeNs int64
	dev, ino     uint64
}

func statLocalPathState(absPath string) localPathState {
	fi, err := os.Lstat(absPath)
	if err != nil {
		return localPathState{}
	}
	st := localPathState{exists: true, isDir: fi.IsDir()}
	st.dev, st.ino = extractDevIno(fi)
	if !st.isDir {
		// A directory's mtime also changes with engine writes to its children.
		st.size = fi.Size()
		st.modTimeNs = fi.ModTime().UnixNano()
		st.changeTimeNs = localChangeTimeNs(fi)
	}
	return st
}

// Suppress adds absPath (and its symlink-resolved counterpart if any) to the echo
// suppression set for ttl so self-initiated engine writes do not re-trigger syncs.
// It forgets any state recorded by ConfirmSuppressed, since a new write is pending.
func (w *LocalWatcher) Suppress(absPath string, ttl time.Duration) {
	if w == nil || absPath == "" || ttl <= 0 {
		return
	}
	clean := filepath.Clean(absPath)
	entry := echoSuppression{expires: time.Now().Add(ttl)}

	w.mu.Lock()
	w.suppressed[clean] = entry
	if alt := resolveCanonicalPath(clean); alt != "" && alt != clean {
		w.suppressed[alt] = entry
	}
	w.mu.Unlock()
}

// ConfirmSuppressed records the state the engine left absPath in after
// finishing its write. Until the suppression expires, events on absPath are
// still treated as echoes only while the path keeps this state, so a user edit
// made right after a download is not swallowed.
func (w *LocalWatcher) ConfirmSuppressed(absPath string) {
	if w == nil || absPath == "" {
		return
	}
	clean := filepath.Clean(absPath)
	alt := resolveCanonicalPath(clean)
	state := statLocalPathState(clean)

	w.mu.Lock()
	defer w.mu.Unlock()
	for _, key := range []string{clean, alt} {
		if key == "" {
			continue
		}
		if entry, ok := w.suppressed[key]; ok {
			entry.written = &state
			w.suppressed[key] = entry
		}
	}
}

// isEcho reports whether an event on absPath is an echo of an engine write:
// the path is suppressed and, if the engine recorded the state it wrote, the
// path still has that state.
func (w *LocalWatcher) isEcho(absPath string) bool {
	suppressed, written := w.suppression(absPath)
	if !suppressed {
		return false
	}
	return written == nil || statLocalPathState(filepath.Clean(absPath)) == *written
}

func (w *LocalWatcher) suppression(absPath string) (bool, *localPathState) {
	if w == nil || absPath == "" {
		return false, nil
	}
	clean := filepath.Clean(absPath)
	now := time.Now()

	w.mu.Lock()
	if len(w.suppressed) == 0 {
		w.mu.Unlock()
		return false, nil
	}
	// Rate-limit lazy map pruning so large bursts do not repeatedly scan the whole map.
	if len(w.suppressed) > 256 && now.Sub(w.lastSuppressPrune) >= time.Second {
		w.lastSuppressPrune = now
		for k, entry := range w.suppressed {
			if !now.Before(entry.expires) {
				delete(w.suppressed, k)
			}
		}
	}
	if entry, ok := w.suppressed[clean]; ok {
		if now.Before(entry.expires) {
			w.mu.Unlock()
			return true, entry.written
		}
		delete(w.suppressed, clean)
	}
	hasMore := len(w.suppressed) > 0
	w.mu.Unlock()

	if !hasMore {
		return false, nil
	}
	alt := resolveCanonicalPath(clean)
	if alt == "" || alt == clean {
		return false, nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if entry, ok := w.suppressed[alt]; ok {
		if now.Before(entry.expires) {
			return true, entry.written
		}
		delete(w.suppressed, alt)
	}
	return false, nil
}

// WatchStats returns the current number of watched directories and the detected
// inotify max_user_watches limit (0 if unavailable on non-Linux hosts).
func (w *LocalWatcher) WatchStats() (watched int, limit int) {
	if w == nil {
		return 0, 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.dirRefCount), w.maxUserWatches
}

func (w *LocalWatcher) activeRootWatches() map[string]bool {
	w.mu.Lock()
	tasks := make([]*watchedTask, 0, len(w.tasks))
	want := make(map[string]struct{}, len(w.tasks))
	for _, task := range w.tasks {
		if _, registered := task.dirs[task.rootDir]; registered {
			tasks = append(tasks, task)
			want[task.rootDir] = struct{}{}
		}
	}
	w.mu.Unlock()
	if len(want) == 0 {
		return nil
	}
	active := make(map[string]bool, len(want))
	for _, dir := range w.fsw.WatchList() {
		if _, isRoot := want[dir]; isRoot {
			active[dir] = true
		}
	}
	roots := make(map[string]bool, len(tasks))
	var toRemove []string
	for _, task := range tasks {
		current, err := os.Stat(task.rootDir)
		if active[task.rootDir] && err == nil && os.SameFile(task.rootInfo, current) {
			roots[task.taskID] = true
			continue
		}
		w.mu.Lock()
		if w.tasks[task.taskID] == task {
			toRemove = append(toRemove, w.dropWatchesUnderLocked(task.rootDir)...)
		}
		w.mu.Unlock()
	}
	w.removeUnreferencedWatches(toRemove)
	return roots
}

func (w *LocalWatcher) removeUnreferencedWatches(dirs []string) {
	if len(dirs) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(dirs))
	w.dirOpMu.Lock()
	defer w.dirOpMu.Unlock()
	for _, dir := range dirs {
		if _, dup := seen[dir]; dup {
			continue
		}
		seen[dir] = struct{}{}
		w.mu.Lock()
		stillUnused := w.dirRefCount[dir] == 0
		w.mu.Unlock()
		if stillUnused {
			_ = w.fsw.Remove(dir)
		}
	}
}

func (w *LocalWatcher) dropWatchesUnderLocked(root string) []string {
	prefix := root + string(filepath.Separator)
	var toRemove []string
	for _, task := range w.tasks {
		droppedRoot := false
		droppedAny := false
		for dir := range task.dirs {
			if dir != root && !strings.HasPrefix(dir, prefix) {
				continue
			}
			droppedAny = true
			if dir == task.rootDir {
				droppedRoot = true
			}
			delete(task.dirs, dir)
			if w.dirRefCount[dir] <= 1 {
				delete(w.dirRefCount, dir)
				toRemove = append(toRemove, dir)
			} else {
				w.dirRefCount[dir]--
			}
		}
		if droppedAny {
			w.bumpRootSeqLocked(watchRootKey(task))
		}
		if droppedRoot {
			task.watchIncomplete = true
			w.nextWatchEpoch++
			task.watchEpoch = w.nextWatchEpoch
		}
	}
	return toRemove
}

func watchRootKey(task *watchedTask) string {
	if task == nil {
		return ""
	}
	if task.evalRoot != "" {
		return task.evalRoot
	}
	return filepath.Clean(task.rootDir)
}

func (w *LocalWatcher) bumpRootSeqLocked(root string) {
	if root == "" {
		return
	}
	if w.rootSeqs == nil {
		w.rootSeqs = make(map[string]uint64)
	}
	w.rootSeqs[root]++
}

func (w *LocalWatcher) bumpAllRootSeqsLocked() {
	for root := range w.rootSeqs {
		w.rootSeqs[root]++
	}
}

// RootQuietSinceWatch reports whether rootDir has had no filesystem events or
// watch loss since the current watch registration began.
func (w *LocalWatcher) RootQuietSinceWatch(rootDir string) bool {
	if w == nil {
		return false
	}
	clean := filepath.Clean(rootDir)
	canonical := resolveCanonicalPath(clean)
	if canonical == "" {
		canonical = clean
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	start, ok := w.rootWatchStart[canonical]
	return ok && w.rootGenerations[canonical] == 1 && w.rootSeqs[canonical] == start
}

// RootSequence returns the change sequence for rootDir's canonical watch root.
// It advances on any filesystem event, watch loss, or watch re-registration so
// a completed local scan snapshot can only be reused while the tree is quiet.
func (w *LocalWatcher) RootSequence(rootDir string) (uint64, bool) {
	if w == nil {
		return 0, false
	}
	clean := filepath.Clean(rootDir)
	canonical := resolveCanonicalPath(clean)
	if canonical == "" {
		canonical = clean
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	seq, ok := w.rootSeqs[canonical]
	return seq, ok
}

// TaskWatchState reports whether taskID has complete recursive inotify coverage
// without quota exhaustion or watch errors, along with its watch generation epoch.
func (w *LocalWatcher) TaskWatchState(taskID string) (complete bool, epoch uint64) {
	if w == nil {
		return false, 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false, 0
	}
	wt, ok := w.tasks[taskID]
	if !ok || wt == nil || wt.watchIncomplete {
		return false, 0
	}
	if _, rootWatched := wt.dirs[wt.rootDir]; !rootWatched {
		return false, 0
	}
	return true, wt.watchEpoch
}

// HasDirty reports whether taskID currently has unconsumed dirty watch paths or overflow.
func (w *LocalWatcher) HasDirty(taskID string) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	wt, ok := w.tasks[taskID]
	if !ok || wt == nil {
		return false
	}
	return wt.dirtyOverflow || len(wt.dirtyRelPaths) > 0 || len(wt.dirtyDirs) > 0 || len(wt.dirtyPaths) > 0
}

// SetThresholds replaces the dirty tracking and quota limits. New limits apply to
// the next recorded change; already merged state is kept.
func (w *LocalWatcher) SetThresholds(t WatchThresholds) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if t.QuotaPercent != w.thresholds.QuotaPercent {
		w.quotaAlerted = false
	}
	w.thresholds = t
}

// Thresholds returns the configured (not auto-resolved) limits.
func (w *LocalWatcher) Thresholds() WatchThresholds {
	if w == nil {
		return WatchThresholds{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.thresholds
}

func (w *LocalWatcher) watchRatioLocked() float64 {
	if p := w.thresholds.QuotaPercent; p > 0 {
		return float64(min(p, config.MaxWatchQuotaPercent)) / 100
	}
	return w.maxWatchRatio
}

func (w *LocalWatcher) dirtyLimitsLocked(wt *watchedTask) (pathLimit, dirLimit int) {
	dirs := len(wt.dirs)
	pathLimit = w.thresholds.DirtyPathLimit
	if pathLimit <= 0 {
		pathLimit = AutoDirtyPathLimit(dirs)
	}
	dirLimit = w.thresholds.DirtyDirLimit
	if dirLimit <= 0 {
		dirLimit = AutoDirtyDirLimit(dirs)
	}
	return pathLimit, dirLimit
}

// CompleteTasks returns the set of task IDs that currently have complete recursive
// inotify watch coverage without quota exhaustion or watch errors.
func (w *LocalWatcher) CompleteTasks() map[string]bool {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || len(w.tasks) == 0 {
		return nil
	}
	out := make(map[string]bool, len(w.tasks))
	for id, wt := range w.tasks {
		if wt != nil && !wt.watchIncomplete {
			if _, ok := wt.dirs[wt.rootDir]; ok {
				out[id] = true
			}
		}
	}
	return out
}

// AddTask registers a task root and recursively watches all non-ignored subdirectories
// up to the configured inotify quota ratio.
func (w *LocalWatcher) AddTask(taskID, rootDir string, ignore *IgnoreMatcher) error {
	cleanRoot := filepath.Clean(rootDir)
	info, err := os.Stat(cleanRoot)
	if err != nil {
		return fmt.Errorf("stat watch root %q: %w", cleanRoot, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("watch root %q is not a directory", cleanRoot)
	}

	// Replace existing task watch cleanly if already registered.
	w.RemoveTask(taskID)

	evalRoot := resolveCanonicalPath(cleanRoot)
	netFS := isRemoteFilesystem(cleanRoot)
	wt := &watchedTask{
		taskID:          taskID,
		rootDir:         cleanRoot,
		evalRoot:        evalRoot,
		rootInfo:        info,
		ignore:          ignore,
		dirs:            make(map[string]struct{}),
		dirtyPaths:      make(map[string]struct{}),
		dirtyRelPaths:   make(map[string]bool),
		dirtyDirs:       make(map[string]bool),
		networkFS:       netFS,
		watchIncomplete: netFS,
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.nextWatchEpoch++
	wt.watchEpoch = w.nextWatchEpoch
	w.tasks[taskID] = wt
	if !w.hasOtherTaskForRootLocked(taskID, watchRootKey(wt)) {
		root := watchRootKey(wt)
		w.bumpRootSeqLocked(root)
		w.rootGenerations[root]++
		w.rootWatchStart[root] = w.rootSeqs[root]
	}
	w.mu.Unlock()

	if err := w.watchSubtree(taskID, cleanRoot); err != nil {
		w.RemoveTask(taskID)
		return err
	}
	w.mu.Lock()
	wt, exists := w.tasks[taskID]
	rootWatched := false
	if exists && wt != nil {
		_, rootWatched = wt.dirs[cleanRoot]
	}
	w.mu.Unlock()
	if !rootWatched {
		w.RemoveTask(taskID)
		return fmt.Errorf("watch root %q could not be registered", cleanRoot)
	}
	return nil
}

// WatchDir adds recursive watches for a newly created directory belonging to taskID.
func (w *LocalWatcher) WatchDir(taskID, absDir string) {
	if w == nil || absDir == "" {
		return
	}
	_ = w.watchSubtree(taskID, filepath.Clean(absDir))
}

// RemoveTask unregisters taskID, cancels pending timers, and drops exclusive watches.
func (w *LocalWatcher) RemoveTask(taskID string) {
	w.mu.Lock()
	wt, ok := w.tasks[taskID]
	if !ok {
		w.mu.Unlock()
		return
	}
	root := watchRootKey(wt)
	delete(w.tasks, taskID)
	if wt.timer != nil {
		wt.timer.Stop()
		wt.timer = nil
	}
	wt.gen++

	var toRemove []string
	for dir := range wt.dirs {
		if cnt := w.dirRefCount[dir]; cnt <= 1 {
			delete(w.dirRefCount, dir)
			toRemove = append(toRemove, dir)
		} else {
			w.dirRefCount[dir] = cnt - 1
		}
	}
	if !w.hasOtherTaskForRootLocked(taskID, root) {
		w.bumpRootSeqLocked(root)
		delete(w.rootWatchStart, root)
	}
	w.mu.Unlock()

	w.removeUnreferencedWatches(toRemove)
}

func (w *LocalWatcher) hasOtherTaskForRootLocked(taskID, root string) bool {
	for id, task := range w.tasks {
		if id != taskID && watchRootKey(task) == root {
			return true
		}
	}
	return false
}

func (w *LocalWatcher) watchSubtree(taskID, startDir string) error {
	w.mu.Lock()
	wt, ok := w.tasks[taskID]
	if !ok || w.closed {
		w.mu.Unlock()
		return nil
	}
	rootDir := wt.rootDir
	ignore := wt.ignore
	w.mu.Unlock()

	return filepath.WalkDir(startDir, func(absPath string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			w.markTaskWatchIncomplete(taskID)
			if isPermissionError(err) && d != nil && d.IsDir() && absPath != rootDir {
				return filepath.SkipDir
			}
			if absPath == rootDir {
				return err
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if absPath != rootDir {
			if isReservedLocalName(d.Name()) {
				return filepath.SkipDir
			}
			if d.Type()&os.ModeSymlink != 0 {
				return filepath.SkipDir
			}
			relOS, relErr := filepath.Rel(rootDir, absPath)
			if relErr != nil {
				return filepath.SkipDir
			}
			rel := NormalizeRelPath(filepath.ToSlash(relOS))
			if rel != "" && ignore != nil && ignore.skipScan(rel, true) {
				return filepath.SkipDir
			}
		}

		ok, watchErr := w.addDirWatch(taskID, filepath.Clean(absPath))
		if watchErr != nil {
			if errors.Is(watchErr, errWatchQuota) || errors.Is(watchErr, syscall.ENOSPC) {
				w.markTaskWatchIncomplete(taskID)
				return fs.SkipAll
			}
			if os.IsNotExist(watchErr) {
				return nil
			}
			if isPermissionError(watchErr) && absPath != rootDir {
				w.markTaskWatchIncomplete(taskID)
				return filepath.SkipDir
			}
			w.markTaskWatchIncomplete(taskID)
			return watchErr
		}
		if !ok {
			w.markTaskWatchIncomplete(taskID)
			return fs.SkipAll
		}
		return nil
	})
}

func (w *LocalWatcher) markTaskWatchIncomplete(taskID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if wt, ok := w.tasks[taskID]; ok && wt != nil {
		wt.watchIncomplete = true
		w.nextWatchEpoch++
		wt.watchEpoch = w.nextWatchEpoch
		w.bumpRootSeqLocked(watchRootKey(wt))
	}
}

// ClearWatchError allows a watcher whose incomplete state came only from a
// transient fsnotify error to become complete again after a clean full scan.
func (w *LocalWatcher) ClearWatchError(taskID string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if wt, ok := w.tasks[taskID]; ok && wt != nil && wt.watchError && !wt.networkFS {
		if _, rootWatched := wt.dirs[wt.rootDir]; rootWatched {
			wt.watchError = false
			wt.watchIncomplete = false
			w.nextWatchEpoch++
			wt.watchEpoch = w.nextWatchEpoch
		}
	}
}

func (w *LocalWatcher) addDirWatch(taskID, cleanDir string) (bool, error) {
	w.dirOpMu.Lock()
	defer w.dirOpMu.Unlock()

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false, nil
	}
	wt, ok := w.tasks[taskID]
	if !ok {
		w.mu.Unlock()
		return false, nil
	}
	if _, already := wt.dirs[cleanDir]; already {
		w.mu.Unlock()
		return true, nil
	}

	needOSWatch := w.dirRefCount[cleanDir] == 0
	if needOSWatch && w.maxUserWatches > 0 {
		ratio := w.watchRatioLocked()
		capLimit := int(float64(w.maxUserWatches) * ratio)
		if capLimit < 1 {
			capLimit = 1
		}
		if len(w.dirRefCount) >= capLimit {
			shouldAlert := !w.quotaAlerted
			w.quotaAlerted = true
			watched := len(w.dirRefCount)
			limit := w.maxUserWatches
			w.mu.Unlock()

			if shouldAlert && w.events != nil {
				w.events.Broadcast("system.alert", map[string]any{
					"level":   "warning",
					"code":    "INOTIFY_QUOTA_NEAR_LIMIT",
					"message": fmt.Sprintf("inotify watches reached %d/%d (%.0f%%); remaining directories will fall back to scheduled scans", watched, limit, ratio*100),
					"watched": watched,
					"limit":   limit,
				})
			}
			return false, errWatchQuota
		}
	}
	w.mu.Unlock()

	if needOSWatch {
		if err := w.fsw.Add(cleanDir); err != nil {
			return false, err
		}
	}

	w.mu.Lock()
	if wt, ok := w.tasks[taskID]; ok && !w.closed {
		if _, already := wt.dirs[cleanDir]; !already {
			wt.dirs[cleanDir] = struct{}{}
			w.dirRefCount[cleanDir]++
		}
		w.mu.Unlock()
		return true, nil
	}
	shouldRemove := needOSWatch && w.dirRefCount[cleanDir] == 0
	w.mu.Unlock()
	if shouldRemove {
		_ = w.fsw.Remove(cleanDir)
	}
	return false, nil
}

func (w *LocalWatcher) eventLoop() {
	defer w.wg.Done()
	for {
		select {
		case <-w.ctx.Done():
			return
		case ev, ok := <-w.fsw.Events:
			if !ok {
				return
			}
			w.handleEvent(ev)
		case err, ok := <-w.fsw.Errors:
			if !ok {
				return
			}
			slog.Warn("fsnotify watcher error", "error", err)
			w.mu.Lock()
			for id, wt := range w.tasks {
				if wt == nil {
					continue
				}
				if !wt.watchIncomplete {
					wt.watchError = true
				}
				wt.watchIncomplete = true
				wt.setDirtyOverflow("本地监听事件队列溢出或出错")
				w.nextWatchEpoch++
				wt.watchEpoch = w.nextWatchEpoch
				w.scheduleDebounceLocked(id, wt)
			}
			w.bumpAllRootSeqsLocked()
			w.mu.Unlock()
		}
	}
}

func (w *LocalWatcher) handleEvent(ev fsnotify.Event) {
	if ev.Op == 0 || ev.Name == "" {
		return
	}
	cleanPath := filepath.Clean(ev.Name)
	base := filepath.Base(cleanPath)
	if isReservedLocalName(base) {
		return
	}

	fi, statErr := os.Lstat(cleanPath)
	isDir := statErr == nil && fi.IsDir()

	// Snapshot matching tasks without holding lock during filesystem walks.
	type taskMatch struct {
		taskID  string
		relPath string
		ignore  *IgnoreMatcher
		rootKey string
	}
	var matches []taskMatch
	var toRemove []string

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	lostWatch := w.dirRefCount[cleanPath] != 0 && (ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename))
	if lostWatch {
		toRemove = w.dropWatchesUnderLocked(cleanPath)
	}
	for _, wt := range w.tasks {
		rel, inside := relativeToTaskRoot(cleanPath, wt.rootDir, wt.evalRoot)
		if !inside {
			continue
		}
		matches = append(matches, taskMatch{
			taskID:  wt.taskID,
			relPath: rel,
			ignore:  wt.ignore,
			rootKey: watchRootKey(wt),
		})
	}
	for _, match := range matches {
		w.bumpRootSeqLocked(match.rootKey)
	}
	w.mu.Unlock()

	w.removeUnreferencedWatches(toRemove)

	if len(matches) == 0 {
		return
	}

	suppressed := w.isEcho(cleanPath)

	for _, m := range matches {
		if m.relPath != "" {
			if isReservedRemotePath(m.relPath) {
				continue
			}
			if m.ignore != nil && m.ignore.skipScan(m.relPath, isDir) {
				continue
			}
		}

		// Always watch newly created subdirectories even if suppressed for dirty trigger,
		// so subsequent user writes inside engine-created folders are observed.
		if isDir && (ev.Has(fsnotify.Create) || lostWatch) {
			_ = w.watchSubtree(m.taskID, cleanPath)
		}

		if suppressed {
			continue
		}
		// Ignore bare Chmod metadata touches on directories.
		if isDir && ev.Op == fsnotify.Chmod {
			continue
		}

		w.markDirty(m.taskID, cleanPath, m.relPath, isDir, !isDir)
	}
}

// TakeDirty drains and returns the accumulated local changes of taskID.
func (w *LocalWatcher) TakeDirty(taskID string) DirtySnapshot {
	if w == nil {
		return DirtySnapshot{Overflow: true, Reason: "本地实时监听未启动"}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	wt, ok := w.tasks[taskID]
	if !ok {
		return DirtySnapshot{Overflow: true, Reason: "任务未注册本地实时监听"}
	}
	snap := DirtySnapshot{Overflow: wt.dirtyOverflow, registration: wt}
	snap.PathLimit, snap.DirLimit = w.dirtyLimitsLocked(wt)
	switch {
	case wt.dirtyOverflow:
		snap.Reason = wt.overflowReason
	case len(wt.dirtyDirs) > 0:
		snap.Dirs = make([]DirtyDir, 0, len(wt.dirtyDirs))
		for p, recursive := range wt.dirtyDirs {
			snap.Dirs = append(snap.Dirs, DirtyDir{RelPath: p, Recursive: recursive})
		}
		slices.SortFunc(snap.Dirs, func(a, b DirtyDir) int { return strings.Compare(a.RelPath, b.RelPath) })
		snap.mergedPaths = wt.dirtyMerged
		snap.Reason = fmt.Sprintf("本地变更 %d 个路径超过逐个跟踪上限 %d，合并为 %d 个目录扫描", wt.dirtyMerged, snap.PathLimit, len(snap.Dirs))
	case len(wt.dirtyRelPaths) > 0:
		snap.Paths = make([]string, 0, len(wt.dirtyRelPaths))
		for p := range wt.dirtyRelPaths {
			snap.Paths = append(snap.Paths, p)
		}
		sort.Strings(snap.Paths)
		snap.pathTypes = wt.dirtyRelPaths
		wt.dirtyRelPaths = make(map[string]bool)
	}
	wt.resetDirty()
	return snap
}

// restoreDirty puts back changes from an unfinished scan and keeps any events
// recorded since the drain. A replaced watch has its own dirty state.
func (w *LocalWatcher) restoreDirty(taskID string, snap DirtySnapshot) {
	if snap.registration == nil || snap.Empty() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	wt := w.tasks[taskID]
	if w.closed || wt != snap.registration || wt.dirtyOverflow {
		return
	}
	if snap.Overflow {
		wt.setDirtyOverflow(snap.Reason)
		return
	}
	pathLimit, dirLimit := w.dirtyLimitsLocked(wt)
	if len(snap.Dirs) == 0 {
		for path, isDir := range snap.pathTypes {
			wt.recordDirtyLocked(path, isDir, pathLimit, dirLimit)
		}
		return
	}
	for _, dir := range snap.Dirs {
		if !wt.addDirtyDirLocked(dir.RelPath, dir.Recursive, dirLimit) {
			return
		}
	}
	wt.dirtyMerged += snap.mergedPaths - len(snap.Dirs)
	for path, isDir := range wt.dirtyRelPaths {
		if !wt.mergeDirtyDirLocked(path, isDir, dirLimit) {
			return
		}
	}
	clear(wt.dirtyRelPaths)
}

func (wt *watchedTask) resetDirty() {
	clear(wt.dirtyPaths)
	clear(wt.dirtyRelPaths)
	clear(wt.dirtyDirs)
	if wt.timer != nil {
		wt.timer.Stop()
		wt.timer = nil
	}
	wt.gen++
	wt.retryCount = 0
	wt.dirtyMerged = 0
	wt.dirtyOverflow = false
	wt.overflowReason = ""
}

func (wt *watchedTask) setDirtyOverflow(reason string) {
	if wt.dirtyOverflow {
		return
	}
	clear(wt.dirtyRelPaths)
	clear(wt.dirtyDirs)
	wt.dirtyOverflow = true
	wt.overflowReason = reason
}

// recordDirtyLocked keeps exact paths up to pathLimit, then folds every change
// into its directory, and only gives up (full scan) beyond dirLimit directories.
func (wt *watchedTask) recordDirtyLocked(relPath string, isDir bool, pathLimit, dirLimit int) {
	if wt.dirtyOverflow {
		return
	}
	if len(wt.dirtyDirs) == 0 {
		if prev, seen := wt.dirtyRelPaths[relPath]; seen || len(wt.dirtyRelPaths) < pathLimit {
			wt.dirtyRelPaths[relPath] = prev || isDir
			return
		}
		for p, d := range wt.dirtyRelPaths {
			if !wt.mergeDirtyDirLocked(p, d, dirLimit) {
				return
			}
		}
		clear(wt.dirtyRelPaths)
	}
	wt.mergeDirtyDirLocked(relPath, isDir, dirLimit)
}

func (wt *watchedTask) mergeDirtyDirLocked(relPath string, isDir bool, dirLimit int) bool {
	dir, recursive := ParentPath(relPath), false
	if isDir {
		if relPath == "" {
			wt.setDirtyOverflow("同步根目录本身发生变化")
			return false
		}
		dir, recursive = relPath, true
	}
	return wt.addDirtyDirLocked(dir, recursive, dirLimit)
}

func (wt *watchedTask) addDirtyDirLocked(dir string, recursive bool, dirLimit int) bool {
	wt.dirtyMerged++
	if prev, ok := wt.dirtyDirs[dir]; ok {
		wt.dirtyDirs[dir] = prev || recursive
		return true
	}
	if len(wt.dirtyDirs) >= dirLimit {
		wt.setDirtyOverflow(fmt.Sprintf("本地变更涉及的目录超过合并扫描上限 %d", dirLimit))
		return false
	}
	wt.dirtyDirs[dir] = recursive
	return true
}

// markTaskDirty records a file change; trackForStability also probes it for in-progress writes.
func (w *LocalWatcher) markTaskDirty(taskID, absPath, relPath string, trackForStability bool) {
	w.markDirty(taskID, absPath, relPath, false, trackForStability)
}

func (w *LocalWatcher) scheduleDebounceLocked(taskID string, wt *watchedTask) {
	wt.gen++
	wt.retryCount = 0
	gen := wt.gen
	if wt.timer != nil {
		wt.timer.Stop()
	}
	wt.timer = time.AfterFunc(w.debounceWindow, func() {
		w.onDebounceFired(taskID, gen)
	})
}

func (w *LocalWatcher) markDirty(taskID, absPath, relPath string, isDir, trackForStability bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return
	}
	wt, ok := w.tasks[taskID]
	if !ok {
		return
	}

	pathLimit, dirLimit := w.dirtyLimitsLocked(wt)
	if trackForStability && len(wt.dirtyPaths) < min(pathLimit, maxTrackedStabilityFiles) {
		wt.dirtyPaths[absPath] = struct{}{}
	}
	wt.recordDirtyLocked(relPath, isDir, pathLimit, dirLimit)
	w.scheduleDebounceLocked(taskID, wt)
}

func (w *LocalWatcher) onDebounceFired(taskID string, firedGen uint64) {
	w.mu.Lock()
	if w.closed || w.ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	wt, ok := w.tasks[taskID]
	if !ok || wt.gen != firedGen {
		w.mu.Unlock()
		return
	}
	paths := make([]string, 0, len(wt.dirtyPaths))
	for p := range wt.dirtyPaths {
		paths = append(paths, p)
	}
	wt.dirtyPaths = make(map[string]struct{})
	retryCount := wt.retryCount
	w.wg.Add(1)
	w.mu.Unlock()

	go func() {
		defer w.wg.Done()
		w.verifyStabilityAndNotify(taskID, firedGen, paths, retryCount)
	}()
}

func (w *LocalWatcher) verifyStabilityAndNotify(taskID string, firedGen uint64, paths []string, retryCount int) {
	// Capture baseline (size, mtime) for tracked regular files.
	snaps := make(map[string]fileStatSnap, len(paths))
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil || fi.IsDir() || !fi.Mode().IsRegular() {
			continue
		}
		snaps[p] = fileStatSnap{
			size:    fi.Size(),
			mtimeNs: fi.ModTime().UnixNano(),
		}
	}

	// Probe file stability across StabilityWindow when regular files were touched.
	if len(snaps) > 0 && w.stabilityWindow > 0 {
		timer := time.NewTimer(w.stabilityWindow)
		select {
		case <-w.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		unstable := make([]string, 0)
		for p, prev := range snaps {
			fi, err := os.Lstat(p)
			if err != nil {
				// Deleted mid-probe: treat as stable deletion.
				continue
			}
			if fi.Size() != prev.size || fi.ModTime().UnixNano() != prev.mtimeNs {
				unstable = append(unstable, p)
			}
		}

		if len(unstable) > 0 && retryCount < maxStabilityRetries {
			w.mu.Lock()
			if !w.closed && w.ctx.Err() == nil {
				if wt, ok := w.tasks[taskID]; ok && wt.gen == firedGen {
					pathLimit, _ := w.dirtyLimitsLocked(wt)
					for _, p := range unstable {
						if len(wt.dirtyPaths) < min(pathLimit, maxTrackedStabilityFiles) {
							wt.dirtyPaths[p] = struct{}{}
						}
					}
					wt.retryCount = retryCount + 1
					wt.gen++
					nextGen := wt.gen
					if wt.timer != nil {
						wt.timer.Stop()
					}
					wt.timer = time.AfterFunc(w.debounceWindow, func() {
						w.onDebounceFired(taskID, nextGen)
					})
				}
			}
			w.mu.Unlock()
			return
		}
	}

	// Ensure no newer event superseded this debounce cycle and watcher is still live.
	w.mu.Lock()
	if w.closed || w.ctx.Err() != nil {
		w.mu.Unlock()
		return
	}
	wt, ok := w.tasks[taskID]
	if !ok || wt.gen != firedGen {
		w.mu.Unlock()
		return
	}
	cb := w.onDirty
	w.mu.Unlock()

	if cb != nil {
		cb(taskID)
	}
}

func relativeToTaskRoot(cleanPath, rootDir, evalRoot string) (string, bool) {
	if rel, ok := relInside(cleanPath, rootDir); ok {
		return rel, true
	}
	if evalRoot != "" && evalRoot != rootDir {
		if rel, ok := relInside(cleanPath, evalRoot); ok {
			return rel, true
		}
	}
	return "", false
}

func relInside(cleanPath, root string) (string, bool) {
	if cleanPath == root {
		return "", true
	}
	prefix := root + string(filepath.Separator)
	if !strings.HasPrefix(cleanPath, prefix) {
		return "", false
	}
	relOS := strings.TrimPrefix(cleanPath, prefix)
	return NormalizeRelPath(filepath.ToSlash(relOS)), true
}

func resolveCanonicalPath(cleanPath string) string {
	if resolved, err := filepath.EvalSymlinks(cleanPath); err == nil {
		return filepath.Clean(resolved)
	}
	// If the leaf doesn't exist yet (e.g. before creating/renaming), resolve its parent dir.
	dir := filepath.Dir(cleanPath)
	base := filepath.Base(cleanPath)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(filepath.Join(resolvedDir, base))
	}
	return ""
}
