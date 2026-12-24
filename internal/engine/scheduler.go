package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/membudget"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

const (
	defaultTickInterval       = 15 * time.Second
	defaultScanIntervalSec    = 1800
	defaultDeltaIntervalSec   = 120
	defaultFullRescanInterval = 30 * 24 * time.Hour
	maxPartialWatchDirs       = 16
	defaultFailureBackoffBase = time.Minute
	defaultFailureBackoffMax  = 30 * time.Minute
	defaultPartialRetryBase   = 30 * time.Second
	defaultPartialRetryMax    = 15 * time.Minute
)

var ErrTaskResolvingConflict = errors.New("sync task is resolving a conflict")

// SchedulerOption configures optional Scheduler runtime parameters.
type SchedulerOption func(*schedulerOptions)

type schedulerOptions struct {
	tickInterval      time.Duration
	watcherCfg        WatcherConfig
	progressInterval  time.Duration
	validateLocalPath func(string) (string, error)
	uploadResumeDir   string
}

// WithTickInterval overrides the periodic schedule check tick duration.
func WithTickInterval(d time.Duration) SchedulerOption {
	return func(o *schedulerOptions) {
		if d > 0 {
			o.tickInterval = d
		}
	}
}

// WithWatcherConfig overrides LocalWatcher debounce, stability, and quota settings.
func WithWatcherConfig(cfg WatcherConfig) SchedulerOption {
	return func(o *schedulerOptions) {
		o.watcherCfg = cfg
	}
}

// WithProgressInterval overrides the transfer.snapshot broadcast throttle interval.
func WithProgressInterval(d time.Duration) SchedulerOption {
	return func(o *schedulerOptions) {
		if d > 0 {
			o.progressInterval = d
		}
	}
}

// WithLocalPathValidator rechecks the system's directory authorization before using a task root.
func WithLocalPathValidator(validate func(string) (string, error)) SchedulerOption {
	return func(o *schedulerOptions) { o.validateLocalPath = validate }
}

// WithUploadResumeDir configures the directory where resumable multipart upload
// state files are persisted across restarts (for non-crypt tasks).
func WithUploadResumeDir(dir string) SchedulerOption {
	return func(o *schedulerOptions) { o.uploadResumeDir = strings.TrimSpace(dir) }
}

type taskRuntime struct {
	// Serialize task status writes and their events, including pause and finalization.
	statusMu            sync.Mutex
	initialized         bool
	mutating            bool
	spec                TaskSpec
	running             bool // Includes runs waiting for a slot on their remote.
	waitingForSlot      chan struct{}
	resolvingConflict   bool
	conflictScanPending bool
	finalization        *runFinalization
	triggerType         string
	paused              bool
	pendingResume       bool // A resumed sync still needs to start during an allowed hour.
	circuitOpen         bool
	deletePlan          *deletePlan
	authExpired         bool
	pendingWatch        bool
	pendingWatchSeq     uint64
	cancel              context.CancelFunc
	idleCh              chan struct{}
	lastFullAt          time.Time
	hasCompletedFull    bool
	lastFullAttemptAt   time.Time
	lastPollAt          time.Time
	lastPollAttemptAt   time.Time
	lastLocalPollAt     time.Time // Upload-only polling can refresh just the affected paths.
	lastDeltaAt         time.Time
	lastAuditAt         time.Time
	lastHashlessAuditAt time.Time
	localWatchSynced    bool
	localWatchEpoch     uint64
	consecutiveFailures int
	retryAfter          time.Time
	partialRetryPending bool
	// scopeRescanPending forces full local and remote scans after a scan-scope edit
	// (ignore rules, size filters, roots, NFC) until one run completes both.
	scopeRescanPending  bool
	resumePending       bool
	verificationPending bool
	supportsDelta       bool
	watchedRoot         string
	watchRepairAfter    time.Time
	watchRepairFailures int
	watchAlerted        bool
	auditRunning        bool
	auditCancel         context.CancelFunc
	auditIdleCh         chan struct{}
	// uploadHashAlgo is the hash the task's remote preferred on its last run; sibling
	// upload_only tasks on the same local tree compute it while uploading.
	uploadHashAlgo provider.HashAlgo
}

func (tr *taskRuntime) busy() bool {
	return tr.running || tr.finalization != nil || tr.resolvingConflict || tr.auditRunning || tr.mutating
}

func (tr *taskRuntime) markPendingWatch() {
	tr.pendingWatch = true
	tr.pendingWatchSeq++
}

type runPendingFlags struct {
	watchSeq         uint64
	hadPendingResume bool
	hadPartialRetry  bool
	hadConflictScan  bool
	hadResume        bool
	hadVerification  bool
}

type preparedTask struct {
	spec              TaskSpec
	fullAudit         time.Time
	hashlessAudit     time.Time
	hasResumable      bool
	hasResumableKnown bool
}

// effectiveFullScanInterval resolves the task-level full verification period,
// falling back to the global full rescan interval when the task does not set one.
func (tr *taskRuntime) effectiveFullScanInterval(global time.Duration) time.Duration {
	if tr.spec.FullScanIntervalSec > 0 {
		return time.Duration(tr.spec.FullScanIntervalSec) * time.Second
	}
	if global <= 0 {
		return defaultFullRescanInterval
	}
	return global
}

func (tr *taskRuntime) fullScanDue(now time.Time, fullInterval time.Duration) bool {
	if !tr.retryAfter.IsZero() && now.Before(tr.retryAfter) {
		return false
	}
	if fullInterval <= 0 {
		fullInterval = defaultFullRescanInterval
	}
	attemptCooldown := min(fullInterval, defaultFailureBackoffBase)
	if tr.consecutiveFailures > 0 {
		shift := min(tr.consecutiveFailures-1, 5)
		attemptCooldown = min(fullInterval, min(defaultFailureBackoffBase<<shift, defaultFailureBackoffMax))
	}
	return now.Sub(tr.lastFullAt) >= fullInterval &&
		now.Sub(tr.lastFullAttemptAt) >= attemptCooldown
}

func (tr *taskRuntime) lastPollTime() time.Time {
	if tr.spec.Mode == ModeUploadOnly && tr.lastLocalPollAt.After(tr.lastPollAt) {
		return tr.lastLocalPollAt
	}
	if tr.lastPollAt.IsZero() {
		return tr.lastFullAt
	}
	return tr.lastPollAt
}

func (tr *taskRuntime) pollDue(now time.Time) bool {
	if !tr.retryAfter.IsZero() && now.Before(tr.retryAfter) {
		return false
	}
	scanSec := tr.spec.ScanIntervalSec
	if scanSec <= 0 {
		scanSec = defaultScanIntervalSec
	}
	interval := time.Duration(scanSec) * time.Second
	attemptCooldown := min(interval, defaultFailureBackoffBase)
	if tr.consecutiveFailures > 0 {
		shift := min(tr.consecutiveFailures-1, 5)
		attemptCooldown = min(interval, min(defaultFailureBackoffBase<<shift, defaultFailureBackoffMax))
	}
	return now.Sub(tr.lastPollTime()) >= interval &&
		now.Sub(tr.lastPollAttemptAt) >= attemptCooldown
}

type runFinalization struct {
	run        RunRecord
	taskStatus string
	taskError  string
	finishedAt time.Time
	nextSyncAt int64
}

type remoteRunQueue struct {
	active  int
	waiting []*taskRuntime
}

// IsScheduleAllowed reports whether automatic sync is permitted at time now
// under a 7x24 schedule grid (Mon=0..Sun=6, hour 0..23).
// When enabled is false or the grid is missing/malformed, it returns true.
func IsScheduleAllowed(enabled bool, grid [][]bool, now time.Time) bool {
	if !enabled || len(grid) != 7 {
		return true
	}
	dayIdx := (int(now.Weekday()) + 6) % 7
	row := grid[dayIdx]
	hour := now.Hour()
	if len(row) != 24 || hour < 0 || hour >= 24 {
		return true
	}
	return row[hour]
}

// Scheduler coordinates all enabled sync tasks with per-task concurrency isolation,
// periodic full/delta polling, fsnotify watch triggers, pause/resume, rescan, and
// mass-delete circuit breaker approval.
type Scheduler struct {
	store             StateStore
	opener            BackendOpener
	events            EventSink
	opts              schedulerOptions
	progress          *ProgressTracker
	globalUpLimiter   *BandwidthLimiter
	globalDownLimiter *BandwidthLimiter
	watcher           *LocalWatcher
	executor          *Executor
	// hashCache shares local content hashes between tasks backing up the same
	// local tree to different remotes.
	hashCache      *LocalHashCache
	localSnapshots *localSnapshotCache
	globalRunSem   chan struct{}

	reloadMu             sync.Mutex
	mu                   sync.Mutex
	tasks                map[string]*taskRuntime
	previewPlans         map[string]*deletePlan
	previewRunning       map[string]bool
	remoteRuns           map[string]*remoteRunQueue
	syncFoldersPerRemote int
	started              bool
	stopped              bool
	ctx                  context.Context
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
}

// NewScheduler constructs a Scheduler wired to store, opener, and optional event sink.
func NewScheduler(store StateStore, opener BackendOpener, events EventSink, opts ...SchedulerOption) *Scheduler {
	cfg := schedulerOptions{
		tickInterval:     defaultTickInterval,
		progressInterval: defaultProgressBroadcastInterval,
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}

	progress := NewProgressTracker(events, cfg.progressInterval)
	gUp := NewBandwidthLimiter(0)
	gDown := NewBandwidthLimiter(0)
	ctx, cancel := context.WithCancel(context.Background())
	limit := config.DefaultSyncFoldersPerRemote
	if settings, ok := store.(SyncFolderLimitStore); ok {
		if saved, err := settings.GlobalSyncFoldersPerRemote(ctx); err == nil {
			limit = min(max(1, saved), config.MaxSyncFoldersPerRemote)
		}
	}

	s := &Scheduler{
		store:                store,
		opener:               opener,
		events:               events,
		opts:                 cfg,
		progress:             progress,
		globalUpLimiter:      gUp,
		globalDownLimiter:    gDown,
		tasks:                make(map[string]*taskRuntime),
		remoteRuns:           make(map[string]*remoteRunQueue),
		previewPlans:         make(map[string]*deletePlan),
		previewRunning:       make(map[string]bool),
		syncFoldersPerRemote: limit,
		hashCache:            NewLocalHashCache(0),
		localSnapshots:       newLocalSnapshotCache(),
		ctx:                  ctx,
		cancel:               cancel,
	}
	if snapshots, ok := store.(LocalSnapshotStore); ok {
		s.localSnapshots.persist = snapshots
	}
	runLimit := defaultGlobalRunConcurrency()
	if runLimit > 0 {
		s.globalRunSem = make(chan struct{}, runLimit)
	}
	s.executor = NewExecutor(store, events, nil, progress, gUp, gDown, ExecutorConfig{
		UploadResumeDir: cfg.uploadResumeDir,
	})
	return s
}

// defaultGlobalRunConcurrency bounds simultaneous sync runs on memory-constrained
// devices. Each 100K-file run can hold roughly 200 MB of tree/diff state, so
// allowing every remote to run independently can exceed the process memory
// budget. Larger hosts keep the previous unlimited behavior.
func defaultGlobalRunConcurrency() int {
	return globalRunConcurrencyForMemory(membudget.SystemMemoryBytes())
}

func globalRunConcurrencyForMemory(total int64) int {
	switch {
	case total <= 0:
		return 2
	case total <= 2<<30:
		return 1
	case total <= 4<<30:
		return 2
	case total <= 8<<30:
		return 3
	default:
		return 0
	}
}

// Start initializes the LocalWatcher, loads enabled tasks, and starts the periodic
// scheduling loop. Call Stop() during graceful shutdown.
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prevCancel := s.cancel
	s.ctx, s.cancel = context.WithCancel(ctx)
	if prevCancel != nil {
		prevCancel()
	}
	s.started = true
	s.stopped = false
	s.mu.Unlock()

	watcher, err := NewLocalWatcher(s.handleWatchDirty, s.events, s.opts.watcherCfg)
	if err != nil {
		s.mu.Lock()
		s.started = false
		cancel := s.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return fmt.Errorf("init local watcher: %w", err)
	}
	if ts, ok := s.store.(WatchThresholdStore); ok {
		if saved, err := ts.GlobalWatchThresholds(s.ctx); err == nil {
			watcher.SetThresholds(saved)
		} else {
			slog.Warn("could not load local watch thresholds; using defaults", "error", err)
		}
	}

	s.mu.Lock()
	if s.stopped {
		s.started = false
		s.mu.Unlock()
		_ = watcher.Close()
		return context.Canceled
	}
	s.watcher = watcher
	s.executor = NewExecutor(s.store, s.events, watcher, s.progress, s.globalUpLimiter, s.globalDownLimiter, ExecutorConfig{
		UploadResumeDir: s.opts.uploadResumeDir,
	})
	executor, bandwidthCtx := s.executor, s.ctx
	s.mu.Unlock()
	watcher.Start(bandwidthCtx)

	if err := s.ReloadTasks(bandwidthCtx); err != nil {
		_ = watcher.Close()
		s.mu.Lock()
		s.watcher = nil
		s.started = false
		cancel := s.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return err
	}

	s.mu.Lock()
	if s.stopped {
		s.watcher = nil
		s.started = false
		cancel := s.cancel
		s.mu.Unlock()
		_ = watcher.Close()
		if cancel != nil {
			cancel()
		}
		return context.Canceled
	}
	s.wg.Add(3)
	s.mu.Unlock()

	// Only partial downloads are disposable. Interrupted swap legs may be the sole copy.
	go func() {
		defer s.wg.Done()
		s.sweepStartupTempFiles(bandwidthCtx)
	}()
	go s.tickLoop()
	go func() {
		defer s.wg.Done()
		executor.followBandwidth(bandwidthCtx)
	}()
	return nil
}

func (s *Scheduler) sweepStartupTempFiles(ctx context.Context) {
	s.mu.Lock()
	rawRoots := make([]string, 0, len(s.tasks))
	var readOnlyRoots []string
	for _, tr := range s.tasks {
		if tr.spec.LocalPath == "" {
			continue
		}
		cleaned := filepath.Clean(tr.spec.LocalPath)
		if tr.spec.Mode == ModeMirrorUpload || tr.spec.Mode == ModeUploadOnly {
			readOnlyRoots = append(readOnlyRoots, cleaned)
		} else {
			rawRoots = append(rawRoots, cleaned)
		}
	}
	s.mu.Unlock()

	// Deduplicate identical and nested roots by keeping the shortest non-overlapping roots.
	slices.SortFunc(rawRoots, func(a, b string) int {
		if d := cmp.Compare(len(a), len(b)); d != 0 {
			return d
		}
		return cmp.Compare(a, b)
	})
	roots := make([]string, 0, len(rawRoots))
	for _, root := range rawRoots {
		if slices.ContainsFunc(readOnlyRoots, func(source string) bool { return localTreesOverlap(source, root) }) {
			continue
		}
		nested := slices.ContainsFunc(roots, func(parent string) bool {
			rel, err := filepath.Rel(parent, root)
			return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		})
		if nested {
			continue
		}
		roots = append(roots, root)
	}

	for _, root := range roots {
		if ctx.Err() != nil {
			return
		}
		if s.checkLocalPath(root) != nil {
			continue
		}
		localRoot, err := openLocalRoot(root)
		if err != nil {
			continue
		}
		if err := s.checkLocalPath(root); err != nil {
			_ = localRoot.Close()
			continue
		}
		_ = fs.WalkDir(localRoot.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return nil
			}
			if rel != "." && d.IsDir() && d.Name() == TrashDir {
				return fs.SkipDir
			}
			if d.Type().IsRegular() && strings.HasPrefix(d.Name(), downloadTempPrefix) {
				_ = localRoot.Remove(filepath.FromSlash(rel))
			}
			return nil
		})
		_ = localRoot.Close()
	}
}

func (s *Scheduler) checkLocalPath(path string) error {
	if s.opts.validateLocalPath == nil {
		return nil
	}
	resolved, err := s.opts.validateLocalPath(path)
	if err != nil {
		return err
	}
	if resolved != path {
		return fmt.Errorf("local path %q no longer points to the configured folder", path)
	}
	return nil
}

// Stop cancels all active task runs, shuts down fsnotify watching and progress broadcasting,
// and waits for all background goroutines to exit cleanly.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	for id, plan := range s.previewPlans {
		plan.close()
		delete(s.previewPlans, id)
	}
	cancel := s.cancel
	for _, tr := range s.tasks {
		tr.clearDeletePlan()
		if tr.cancel != nil {
			tr.cancel()
		}
		if tr.auditCancel != nil {
			tr.auditCancel()
		}
	}
	watcher := s.watcher
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if watcher != nil {
		_ = watcher.Close()
	}
	s.wg.Wait()
	if s.localSnapshots != nil {
		s.localSnapshots.Close()
	}
	s.progress.Close()
}

// ReloadTasks synchronizes enabled task registrations and fsnotify watches with StateStore.
func (s *Scheduler) ReloadTasks(ctx context.Context) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	specs, err := s.store.ListEnabledTasks(ctx)
	if err != nil {
		return fmt.Errorf("list enabled tasks: %w", err)
	}

	activeIDs := make(map[string]struct{}, len(specs))
	now := time.Now()

	type watchAction struct {
		add    bool
		taskID string
		root   string
		ignore *IgnoreMatcher
	}
	var watchActions []watchAction

	s.mu.Lock()
	watcher := s.watcher
	needAudit := make(map[string]bool, len(specs))
	needResumable := make(map[string]bool, len(specs))
	for _, spec := range specs {
		tr := s.tasks[spec.ID]
		if tr == nil || !tr.initialized {
			needAudit[spec.ID] = true
		}
		if !spec.Mode.IsMirror() && (tr == nil || !tr.initialized || !tr.running) {
			needResumable[spec.ID] = true
		}
	}
	s.mu.Unlock()

	fullAudits := make(map[string]time.Time, len(needAudit))
	hashlessAudits := make(map[string]time.Time, len(needAudit))
	resumables := make(map[string]bool, len(needResumable))
	for _, spec := range specs {
		if needAudit[spec.ID] {
			fullAudits[spec.ID] = s.latestAuditTime(ctx, spec.ID, AuditModeFull)
			hashlessAudits[spec.ID] = s.latestAuditTime(ctx, spec.ID, AuditModeHashlessSample)
		}
		if needResumable[spec.ID] {
			if pending, known := inspectResumableActions(ctx, s.store, spec.ID); known {
				resumables[spec.ID] = pending
			}
		}
	}

	var activeWatches map[string]bool
	if watcher != nil {
		activeWatches = watcher.activeRootWatches()
	}
	s.mu.Lock()
	for _, spec := range specs {
		activeIDs[spec.ID] = struct{}{}
		resumable, resumableKnown := resumables[spec.ID]
		tr, ignoreChanged := s.upsertTaskRuntimeLocked(spec, now, fullAudits[spec.ID], hashlessAudits[spec.ID], resumable, resumableKnown)

		if watcher != nil {
			if spec.Enabled && spec.WatchEnabled {
				if (tr.watchedRoot != spec.LocalPath || ignoreChanged || !activeWatches[spec.ID]) &&
					(tr.watchRepairAfter.IsZero() || !now.Before(tr.watchRepairAfter)) {
					tr.watchedRoot = spec.LocalPath
					watchActions = append(watchActions, watchAction{
						add:    true,
						taskID: spec.ID,
						root:   spec.LocalPath,
						ignore: buildTaskIgnoreMatcher(spec.IgnoreRules),
					})
				}
			} else if tr.watchedRoot != "" {
				tr.watchedRoot = ""
				tr.watchRepairAfter = time.Time{}
				tr.watchRepairFailures = 0
				tr.watchAlerted = false
				watchActions = append(watchActions, watchAction{
					add:    false,
					taskID: spec.ID,
				})
			}
		}
	}

	for id, tr := range s.tasks {
		if _, keep := activeIDs[id]; !keep {
			if tr.watchedRoot != "" && watcher != nil {
				watchActions = append(watchActions, watchAction{
					add:    false,
					taskID: id,
				})
			}
			if !tr.busy() {
				tr.clearDeletePlan()
				delete(s.tasks, id)
			} else {
				tr.spec.Enabled = false
				tr.watchedRoot = ""
			}
		}
	}
	s.mu.Unlock()

	for _, wa := range watchActions {
		if wa.add {
			if err := s.checkLocalPath(wa.root); err != nil {
				watcher.RemoveTask(wa.taskID)
				s.recordWatchFailure(wa.taskID, wa.root, err)
				continue
			}
			if err := watcher.AddTask(wa.taskID, wa.root, wa.ignore); err != nil {
				s.recordWatchFailure(wa.taskID, wa.root, err)
				continue
			}
			s.mu.Lock()
			if tr := s.tasks[wa.taskID]; tr != nil && tr.watchedRoot == wa.root {
				tr.watchRepairAfter = time.Time{}
				tr.watchRepairFailures = 0
				tr.watchAlerted = false
			}
			s.mu.Unlock()
		} else {
			watcher.RemoveTask(wa.taskID)
		}
	}

	return nil
}

func (s *Scheduler) recordWatchFailure(taskID, root string, err error) {
	shouldAlert := false
	s.mu.Lock()
	if tr := s.tasks[taskID]; tr != nil {
		if tr.watchedRoot == root {
			tr.watchedRoot = ""
		}
		tr.watchRepairFailures++
		shift := min(tr.watchRepairFailures-1, 5)
		delay := min(defaultFailureBackoffBase<<shift, defaultFailureBackoffMax)
		tr.watchRepairAfter = time.Now().Add(delay)
		if !tr.watchAlerted {
			tr.watchAlerted = true
			shouldAlert = true
		}
	}
	s.mu.Unlock()
	if shouldAlert && s.events != nil {
		s.events.Broadcast("system.alert", map[string]any{
			"level": "warning", "code": "INOTIFY_WATCH_FAILED", "task_id": taskID, "error": err.Error(),
		})
	}
}

func (s *Scheduler) upsertTaskRuntimeLocked(spec TaskSpec, now time.Time, fullAudit, hashlessAudit time.Time, hasResumable, hasResumableKnown bool) (*taskRuntime, bool) {
	tr := s.tasks[spec.ID]
	if tr == nil || !tr.initialized {
		if tr == nil {
			tr = &taskRuntime{}
			s.tasks[spec.ID] = tr
		}
		lastFull := now
		if spec.LastFullScanAt > 0 {
			lastFull = time.Unix(spec.LastFullScanAt, 0)
		}
		tr.initialized = true
		tr.spec = spec
		tr.paused = spec.Status == StatusPaused
		tr.circuitOpen = spec.Status == StatusCircuitOpen
		tr.authExpired = spec.Status == StatusAuthExpired
		tr.lastFullAt = lastFull
		tr.hasCompletedFull = spec.LastFullScanAt > 0
		tr.lastPollAt = now
		tr.lastDeltaAt = now
		tr.lastAuditAt = fullAudit
		tr.lastHashlessAuditAt = hashlessAudit
		tr.supportsDelta = spec.SupportsDelta
		tr.resumePending = !spec.Mode.IsMirror() && hasResumable
		tr.uploadHashAlgo = spec.PreferredHash
		return tr, false
	}

	ignoreChanged := !slices.Equal(tr.spec.IgnoreRules, spec.IgnoreRules)
	if tr.initialized && tr.spec.LocalPath != spec.LocalPath {
		tr.watchRepairAfter = time.Time{}
		tr.watchRepairFailures = 0
		tr.watchAlerted = false
	}
	if scanScopeChanged(tr.spec, spec) {
		tr.markScanScopeChanged()
	}
	if !tr.running && tr.finalization == nil && tr.circuitOpen && spec.Status != "" && spec.Status != StatusCircuitOpen {
		tr.circuitOpen = false
		tr.clearDeletePlan()
	}
	if !tr.running {
		if hasResumableKnown || spec.Mode.IsMirror() {
			tr.resumePending = !spec.Mode.IsMirror() && hasResumable
		}
		if spec.Mode != tr.spec.Mode {
			tr.supportsDelta = spec.SupportsDelta
			if spec.Mode.IsMirror() || tr.spec.Mode.IsMirror() {
				tr.clearDeletePlan()
			}
		}
	}
	tr.spec = spec
	return tr, ignoreChanged
}

func (s *Scheduler) prepareTaskSpec(ctx context.Context, taskID string) (TaskSpec, time.Time, time.Time, bool, bool, error) {
	spec, err := s.store.GetTaskSpec(ctx, taskID)
	if err != nil {
		return TaskSpec{}, time.Time{}, time.Time{}, false, false, fmt.Errorf("load task %q: %w", taskID, err)
	}
	s.mu.Lock()
	tr := s.tasks[taskID]
	needAudit := tr == nil || !tr.initialized
	needResumable := !spec.Mode.IsMirror() && (tr == nil || !tr.initialized || !tr.running)
	s.mu.Unlock()

	var fullAudit, hashlessAudit time.Time
	if needAudit {
		fullAudit = s.latestAuditTime(ctx, spec.ID, AuditModeFull)
		hashlessAudit = s.latestAuditTime(ctx, spec.ID, AuditModeHashlessSample)
	}
	var hasResumable, hasResumableKnown bool
	if needResumable {
		hasResumable, hasResumableKnown = inspectResumableActions(ctx, s.store, spec.ID)
	}
	return spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, nil
}

// LocalHashPasses reports how many times local file content was read for hashing
// through the shared hash cache (sibling targets of one local tree share this work).
func (s *Scheduler) LocalHashPasses() int64 {
	return s.hashCache.Passes()
}

// siblingUploadHashAlgosLocked returns the hash algorithms preferred by other enabled
// upload_only tasks whose local tree overlaps spec's, excluding own. Caller holds s.mu.
func (s *Scheduler) siblingUploadHashAlgosLocked(spec TaskSpec, own provider.HashAlgo) []provider.HashAlgo {
	if spec.Mode != ModeUploadOnly {
		return nil
	}
	var out []provider.HashAlgo
	for id, other := range s.tasks {
		if id == spec.ID || !other.spec.Enabled || other.spec.Mode != ModeUploadOnly {
			continue
		}
		algo := other.uploadHashAlgo
		if !isSupportedHashAlgo(algo) || algo == own || slices.Contains(out, algo) {
			continue
		}
		if !localTreesOverlap(spec.LocalPath, other.spec.LocalPath) {
			continue
		}
		out = append(out, algo)
	}
	slices.Sort(out)
	return out
}

// localTreesOverlap reports whether two task roots are the same directory or nested.
func localTreesOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	inside := func(child, parent string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return inside(a, b) || inside(b, a)
}

// UpdateTaskConfig persists a task edit while preventing a run from using its old snapshot.
func (s *Scheduler) UpdateTaskConfig(taskID string, update func() error) error {
	s.mu.Lock()
	tr := s.tasks[taskID]
	if tr == nil {
		tr = &taskRuntime{}
		s.tasks[taskID] = tr
	}
	if tr.busy() {
		s.mu.Unlock()
		return ErrTaskAlreadyRunning
	}
	tr.mutating = true
	s.mu.Unlock()

	err := update()

	s.mu.Lock()
	tr.mutating = false
	if err == nil {
		tr.clearDeletePlan()
		s.previewPlans[taskID].close()
		delete(s.previewPlans, taskID)
	}
	s.mu.Unlock()
	return err
}

// UpdateTaskOrder saves the connection's task order and reprioritizes waiting runs.
func (s *Scheduler) UpdateTaskOrder(remoteID string, taskIDs []string, save func() error) error {
	// ReloadTasks must finish applying its snapshot before the new order is saved.
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	if err := save(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, id := range taskIDs {
		if tr := s.tasks[id]; tr != nil {
			tr.spec.SortOrder = i + 1
		}
	}
	if queue := s.remoteRuns[remoteID]; queue != nil {
		slices.SortStableFunc(queue.waiting, compareTaskRunOrder)
	}
	return nil
}

// UpdateRemoteSettings prevents settings and baselines from changing under an active run.
func (s *Scheduler) UpdateRemoteSettings(remoteID string, update func() error) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.mu.Lock()
	var locked []*taskRuntime
	var ids []string
	for id, task := range s.tasks {
		if task.spec.RemoteID != remoteID {
			continue
		}
		if task.busy() {
			s.mu.Unlock()
			return ErrTaskAlreadyRunning
		}
		locked = append(locked, task)
		ids = append(ids, id)
	}
	for _, task := range locked {
		task.mutating = true
	}
	ctx := s.ctx
	s.mu.Unlock()

	err := update()

	refreshed := make(map[string]TaskSpec, len(ids))
	if err == nil {
		for _, id := range ids {
			if spec, getErr := s.store.GetTaskSpec(ctx, id); getErr == nil {
				refreshed[id] = spec
			}
		}
	}

	s.mu.Lock()
	for _, task := range locked {
		task.mutating = false
	}
	if err == nil {
		for id, spec := range refreshed {
			task := s.tasks[id]
			if task == nil {
				continue
			}
			revChanged := task.spec.RemoteRevision != spec.RemoteRevision
			task.spec = spec
			if revChanged {
				task.authExpired = spec.Status == StatusAuthExpired
				task.clearDeletePlan()
				s.previewPlans[id].close()
				delete(s.previewPlans, id)
				task.hasCompletedFull = spec.LastFullScanAt > 0
				task.localWatchSynced = false
			}
		}
	}
	s.mu.Unlock()
	return err
}

// UpdateSyncFolderLimit saves the setting and applies it to queued runs.
func (s *Scheduler) UpdateSyncFolderLimit(limit int, save func() error) error {
	return s.UpdateGlobalSettings(limit, nil, save)
}

// UpdateGlobalSettings saves global settings without holding s.mu across SQLite I/O.
// When the save also rewrites the scan state of taskIDs (their effective ignore rules
// changed), it refuses while any of them is busy so a run cannot persist trees
// built with the old rules after the reset.
func (s *Scheduler) UpdateGlobalSettings(limit int, taskIDs []string, save func() error) error {
	s.mu.Lock()
	locked := make([]*taskRuntime, 0, len(taskIDs))
	for _, id := range taskIDs {
		tr := s.tasks[id]
		if tr == nil {
			tr = &taskRuntime{}
			s.tasks[id] = tr
		}
		if tr.busy() {
			s.mu.Unlock()
			return ErrTaskAlreadyRunning
		}
		locked = append(locked, tr)
	}
	for _, tr := range locked {
		tr.mutating = true
	}
	s.mu.Unlock()

	err := save()

	s.mu.Lock()
	for _, tr := range locked {
		tr.mutating = false
	}
	if err == nil {
		for _, id := range taskIDs {
			if tr := s.tasks[id]; tr != nil {
				tr.clearDeletePlan()
				s.previewPlans[id].close()
				delete(s.previewPlans, id)
				tr.markScanScopeChanged()
			}
		}
		s.syncFoldersPerRemote = min(max(1, limit), config.MaxSyncFoldersPerRemote)
		for _, queue := range s.remoteRuns {
			s.dispatchRemoteRunsLocked(queue)
		}
	}
	s.mu.Unlock()
	return err
}

// UpdateWatchThresholds applies new local watch thresholds without a restart.
// Dirty limits take effect on the next recorded change. When the inotify quota
// changes, tasks with incomplete watch coverage are re-registered so a raised
// quota can cover them.
func (s *Scheduler) UpdateWatchThresholds(t WatchThresholds) {
	s.mu.Lock()
	w := s.watcher
	ctx := s.ctx
	s.mu.Unlock()
	if w == nil {
		return
	}
	quotaChanged := w.Thresholds().QuotaPercent != t.QuotaPercent
	w.SetThresholds(t)
	if !quotaChanged || ctx == nil || ctx.Err() != nil {
		return
	}
	complete := w.CompleteTasks()
	s.mu.Lock()
	rewatch := false
	for id, tr := range s.tasks {
		if tr.watchedRoot != "" && !complete[id] {
			tr.watchedRoot = ""
			rewatch = true
		}
	}
	s.mu.Unlock()
	if rewatch {
		if err := s.ReloadTasks(ctx); err != nil {
			slog.Warn("could not re-register local watches after quota change", "error", err)
		}
	}
}

// TaskQueued reports whether a task is waiting for its storage connection's next slot.
func (s *Scheduler) TaskQueued(taskID string) bool {
	return s.TaskRunStatus(taskID) == StatusQueued
}

// TaskRunStatus reports the scheduler's current sync execution status for taskID.
func (s *Scheduler) TaskRunStatus(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.tasks[taskID]
	if tr == nil {
		return StatusIdle
	}
	if tr.paused {
		return StatusPaused
	}
	if tr.waitingForSlot != nil {
		return StatusQueued
	}
	if tr.running {
		return StatusRunning
	}
	return StatusIdle
}

type batchRunRequest struct {
	taskID      string
	triggerType string
	forceFull   bool
}

// RunNow submits an asynchronous sync pass for taskID. Returns ErrTaskAlreadyRunning
// if a queued run, active run or conflict resolution still holds the task.
func (s *Scheduler) RunNow(ctx context.Context, taskID, triggerType string) error {
	return s.runNow(ctx, taskID, triggerType, "", triggerType == TriggerSchedule)
}

// RunNowBatch submits asynchronous sync passes for taskIDs together so all
// eligible tasks are inserted into each storage connection's priority queue
// before any run slot is dispatched. Returns the number of newly queued runs.
func (s *Scheduler) RunNowBatch(ctx context.Context, taskIDs []string, triggerType string) int {
	if len(taskIDs) == 0 {
		return 0
	}
	forceFull := triggerType == TriggerSchedule
	reqs := make([]batchRunRequest, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		reqs = append(reqs, batchRunRequest{
			taskID:      taskID,
			triggerType: triggerType,
			forceFull:   forceFull,
		})
	}
	return s.runBatch(ctx, reqs)
}

func (s *Scheduler) runBatch(ctx context.Context, reqs []batchRunRequest) int {
	if len(reqs) == 0 {
		return 0
	}
	fullInterval := s.effectiveFullRescanInterval(ctx)
	preloaded := make(map[string]preparedTask, len(reqs))
	for _, req := range reqs {
		if _, done := preloaded[req.taskID]; done {
			continue
		}
		spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, err := s.prepareTaskSpec(ctx, req.taskID)
		if err != nil {
			continue
		}
		preloaded[req.taskID] = preparedTask{
			spec:              spec,
			fullAudit:         fullAudit,
			hashlessAudit:     hashlessAudit,
			hasResumable:      hasResumable,
			hasResumableKnown: hasResumableKnown,
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	triggered := 0
	touched := make([]*remoteRunQueue, 0, len(reqs))
	seen := make(map[*remoteRunQueue]struct{}, len(reqs))
	for _, req := range reqs {
		prep, ok := preloaded[req.taskID]
		if !ok {
			continue
		}
		if tr := s.tasks[req.taskID]; req.triggerType == TriggerManual && tr != nil && tr.paused {
			continue
		}
		queue, err := s.enqueueRunPreloadedLocked(prep, req.triggerType, "", req.forceFull, fullInterval, nil)
		if err != nil || queue == nil {
			continue
		}
		triggered++
		if _, ok := seen[queue]; !ok {
			seen[queue] = struct{}{}
			touched = append(touched, queue)
		}
	}
	for _, queue := range touched {
		s.dispatchRemoteRunsLocked(queue)
	}
	return triggered
}

func (s *Scheduler) runNow(ctx context.Context, taskID, triggerType, planID string, forceFull bool) error {
	fullInterval := s.effectiveFullRescanInterval(ctx)
	spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, err := s.prepareTaskSpec(ctx, taskID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, err := s.enqueueRunPreloadedLocked(preparedTask{
		spec:              spec,
		fullAudit:         fullAudit,
		hashlessAudit:     hashlessAudit,
		hasResumable:      hasResumable,
		hasResumableKnown: hasResumableKnown,
	}, triggerType, planID, forceFull, fullInterval, nil)
	if err != nil || queue == nil {
		return err
	}
	s.dispatchRemoteRunsLocked(queue)
	return nil
}

func (s *Scheduler) effectiveFullRescanInterval(ctx context.Context) time.Duration {
	if fr, ok := s.store.(FullRescanStore); ok {
		if ctx == nil {
			ctx = context.Background()
		}
		if d := fr.GlobalFullRescanInterval(ctx); d > 0 {
			return d
		}
	}
	return defaultFullRescanInterval
}

func (s *Scheduler) enqueueRunPreloadedLocked(prep preparedTask, triggerType, planID string, forceFull bool, fullInterval time.Duration, retry map[string]ActionType) (*remoteRunQueue, error) {
	if triggerType == "" {
		triggerType = TriggerManual
	}
	if s.stopped || s.ctx.Err() != nil {
		return nil, context.Canceled
	}
	if existing := s.tasks[prep.spec.ID]; existing != nil && existing.initialized && existing.spec.RemoteRevision > prep.spec.RemoteRevision {
		prep.spec = existing.spec
	}
	tr, _ := s.upsertTaskRuntimeLocked(prep.spec, time.Now(), prep.fullAudit, prep.hashlessAudit, prep.hasResumable, prep.hasResumableKnown)
	spec := tr.spec

	if tr.busy() {
		if triggerType == TriggerWatch {
			tr.markPendingWatch()
		}
		return nil, ErrTaskAlreadyRunning
	}

	var approved *deletePlan
	if retry != nil && (tr.circuitOpen || tr.authExpired || tr.paused || !spec.Enabled || tr.resumePending || tr.conflictScanPending || (!spec.DeleteGuardDisabled && (spec.RestorePending || spec.MirrorPending))) {
		return nil, ErrFileRetryBlocked
	}
	if planID != "" {
		if !tr.circuitOpen || !tr.deletePlan.valid() || tr.deletePlan.id != planID || tr.paused {
			return nil, ErrDeletePlanChanged
		}
		approved = tr.deletePlan
	}
	checkingCircuit := tr.circuitOpen
	manual := triggerType == TriggerManual || triggerType == TriggerFileRetry
	resuming := triggerType == TriggerResume
	if !manual {
		if tr.paused {
			return nil, ErrTaskPaused
		}
		if !spec.Enabled {
			return nil, nil
		}
	}
	if triggerType == TriggerManual || resuming {
		tr.paused = false
		tr.authExpired = false
		tr.retryAfter = time.Time{}
		tr.consecutiveFailures = 0
	} else if tr.circuitOpen || tr.authExpired {
		return nil, nil
	} else if retry == nil && !tr.retryAfter.IsZero() && time.Now().Before(tr.retryAfter) {
		if triggerType == TriggerWatch {
			tr.markPendingWatch()
		}
		return nil, nil
	}
	if resuming {
		tr.pendingResume = true
	}
	if !manual && !IsScheduleAllowed(spec.ScheduleEnabled, spec.ScheduleGrid, time.Now()) {
		if triggerType == TriggerWatch {
			tr.markPendingWatch()
		}
		return nil, nil
	}

	baseCtx := s.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx, runCancel := context.WithCancel(baseCtx)
	tr.running = true
	tr.triggerType = triggerType
	if triggerType == TriggerWatch {
		tr.markPendingWatch()
	}
	tr.cancel = runCancel
	tr.idleCh = make(chan struct{})

	slotReady := make(chan struct{})
	tr.waitingForSlot = slotReady
	queue := s.remoteRuns[spec.RemoteID]
	if queue == nil {
		queue = &remoteRunQueue{}
		s.remoteRuns[spec.RemoteID] = queue
	}
	enqueueRemoteRunLocked(queue, tr)

	executor := s.executor
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer runCancel()
		defer s.finishTaskRun(runCtx, tr, spec)
		select {
		case <-runCtx.Done():
			return
		case <-slotReady:
		}

		s.mu.Lock()
		spec = tr.spec
		now := time.Now()
		autoBlocked := !manual && (!tr.spec.Enabled || (tr.circuitOpen && !resuming) || tr.authExpired ||
			!IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now))
		if runCtx.Err() != nil || tr.paused || tr.resolvingConflict || autoBlocked {
			s.mu.Unlock()
			return
		}
		fullInterval := tr.effectiveFullScanInterval(fullInterval)
		var fullScanReason string
		switch {
		case retry != nil:
			fullScanReason = "重试选定文件前全量复核"
		case tr.conflictScanPending:
			fullScanReason = "冲突处理后需要全量核对"
		case checkingCircuit:
			fullScanReason = "复核防误删熔断的删除计划"
		case forceFull && triggerType == TriggerManual:
			fullScanReason = "手动全量重扫"
		case tr.spec.RestorePending:
			fullScanReason = "从配置备份导入后首次全量核对"
		case tr.scopeRescanPending:
			fullScanReason = scanScopeRescanReason
		case tr.resumePending:
			// Reconcile checkpoints with the existing cursor before periodic verification.
		case tr.verificationPending:
			fullScanReason = persistedLocalSnapshotCheckReason
		case tr.fullScanDue(now, fullInterval):
			fullScanReason = "已到目录树全量重扫周期"
		case forceFull:
			fullScanReason = "定时全量校验"
		}
		forceFullScan := fullScanReason != ""
		if retry == nil {
			if forceFullScan {
				tr.lastFullAttemptAt = now
			}
			if forceFullScan || (triggerType != TriggerWatch && spec.RemoteCursor == "") {
				tr.lastPollAttemptAt = now
			}
		}
		flags := runPendingFlags{
			watchSeq:         tr.pendingWatchSeq,
			hadPendingResume: tr.pendingResume,
			hadPartialRetry:  tr.partialRetryPending,
			hadConflictScan:  tr.conflictScanPending,
			hadResume:        tr.resumePending,
			hadVerification:  tr.verificationPending,
		}
		s.mu.Unlock()

		s.executeTaskRun(runCtx, tr, spec, triggerType, approved, checkingCircuit, fullScanReason, fullInterval, executor, retry, flags)
	}()

	return queue, nil
}

const scanScopeRescanReason = "扫描范围配置已变更，需要全量重扫"

// scanScopeChanged reports whether an edit changes which paths a scan reports;
// the store discards both cached trees and the cursor on such edits.
func scanScopeChanged(old, next TaskSpec) bool {
	return !slices.Equal(old.IgnoreRules, next.IgnoreRules) ||
		old.MinFileSizeBytes != next.MinFileSizeBytes ||
		old.MaxFileSizeBytes != next.MaxFileSizeBytes ||
		old.LocalPath != next.LocalPath ||
		old.RemotePath != next.RemotePath ||
		old.NormalizeNFC != next.NormalizeNFC
}

// markScanScopeChanged drops trust in cached trees so no partial scan can read
// paths missing from the reset caches as deletions. Caller holds s.mu.
func (tr *taskRuntime) markScanScopeChanged() {
	tr.localWatchSynced = false
	tr.hasCompletedFull = false
	tr.scopeRescanPending = true
}

func taskPriorityRank(priority string) int {
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case "high":
		return 0
	case "low":
		return 2
	default:
		return 1
	}
}

func compareTaskRunOrder(a, b *taskRuntime) int {
	switch {
	case a.spec.SortOrder > 0 && b.spec.SortOrder > 0:
		return cmp.Compare(a.spec.SortOrder, b.spec.SortOrder)
	case a.spec.SortOrder > 0:
		return -1
	case b.spec.SortOrder > 0:
		return 1
	default:
		return cmp.Compare(taskPriorityRank(a.spec.Priority), taskPriorityRank(b.spec.Priority))
	}
}

func enqueueRemoteRunLocked(queue *remoteRunQueue, tr *taskRuntime) {
	index := len(queue.waiting)
	for index > 0 && compareTaskRunOrder(queue.waiting[index-1], tr) > 0 {
		index--
	}
	queue.waiting = append(queue.waiting, nil)
	copy(queue.waiting[index+1:], queue.waiting[index:])
	queue.waiting[index] = tr
}

func (s *Scheduler) dispatchRemoteRunsLocked(queue *remoteRunQueue) {
	if s.stopped || s.ctx.Err() != nil {
		return
	}
	for queue.active < s.syncFoldersPerRemote && len(queue.waiting) > 0 {
		tr := queue.waiting[0]
		queue.waiting[0] = nil
		queue.waiting = queue.waiting[1:]
		queue.active++
		close(tr.waitingForSlot)
		tr.waitingForSlot = nil
	}
}

func (s *Scheduler) finishTaskRun(runCtx context.Context, tr *taskRuntime, spec TaskSpec) {
	s.mu.Lock()
	queue := s.remoteRuns[spec.RemoteID]
	if tr.waitingForSlot != nil {
		index := slices.Index(queue.waiting, tr)
		queue.waiting = slices.Delete(queue.waiting, index, index+1)
		tr.waitingForSlot = nil
	} else {
		queue.active--
	}
	s.dispatchRemoteRunsLocked(queue)
	if queue.active == 0 && len(queue.waiting) == 0 {
		delete(s.remoteRuns, spec.RemoteID)
	}

	tr.running = false
	tr.triggerType = ""
	tr.cancel = nil
	if tr.finalization == nil {
		close(tr.idleCh)
		tr.idleCh = nil
	}
	now := time.Now()
	rerunWatch := tr.pendingWatch && tr.finalization == nil && !tr.paused && !tr.circuitOpen && !tr.authExpired && !tr.resolvingConflict && !s.stopped && tr.spec.Enabled &&
		runCtx.Err() == nil && (tr.retryAfter.IsZero() || !now.Before(tr.retryAfter)) &&
		IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now)
	ctx := s.ctx
	s.mu.Unlock()

	if rerunWatch {
		_ = s.RunNow(ctx, spec.ID, TriggerWatch)
	}
}

// loadTaskLocked refreshes the task snapshot while s.mu prevents configuration edits.
// Retained for internal callers/tests that hold s.mu.
func (s *Scheduler) loadTaskLocked(ctx context.Context, taskID string) (*taskRuntime, error) {
	spec, err := s.store.GetTaskSpec(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("load task %q: %w", taskID, err)
	}
	var fullAudit, hashlessAudit time.Time
	if tr := s.tasks[taskID]; tr == nil || !tr.initialized {
		fullAudit = s.latestAuditTime(ctx, spec.ID, AuditModeFull)
		hashlessAudit = s.latestAuditTime(ctx, spec.ID, AuditModeHashlessSample)
	}
	var hasResumable, hasResumableKnown bool
	if !spec.Mode.IsMirror() {
		hasResumable, hasResumableKnown = inspectResumableActions(ctx, s.store, spec.ID)
	}
	tr, _ := s.upsertTaskRuntimeLocked(spec, time.Now(), fullAudit, hashlessAudit, hasResumable, hasResumableKnown)
	return tr, nil
}

// inspectResumableActions reports whether taskID has checkpointed actions from an
// interrupted run and whether the underlying store supports action recovery.
func inspectResumableActions(ctx context.Context, store StateStore, taskID string) (bool, bool) {
	recovery, ok := store.(ActionProgressStore)
	if !ok {
		return false, false
	}
	pending, err := recovery.HasResumableActions(ctx, taskID)
	if err != nil {
		slog.Warn("could not inspect resumable sync actions", "task_id", taskID, "error", err)
		return false, false
	}
	return pending, true
}

// AcquireTaskForConflict reserves the task, cancels an active run, and waits for its
// finalization. The caller releases the reservation after all conflict writes and
// indicates whether a resolved directory needs a full scan.
func (s *Scheduler) AcquireTaskForConflict(ctx context.Context, taskID string, waitTimeout time.Duration) (context.Context, func(bool), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, err := s.prepareTaskSpec(ctx, taskID)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	if s.stopped || s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, nil, context.Canceled
	}
	tr, _ := s.upsertTaskRuntimeLocked(spec, time.Now(), fullAudit, hashlessAudit, hasResumable, hasResumableKnown)
	if tr.resolvingConflict {
		s.mu.Unlock()
		return nil, nil, ErrTaskResolvingConflict
	}
	tr.resolvingConflict = true
	stopRun := tr.cancel
	schedulerCtx := s.ctx
	opCtx, cancelOp := context.WithCancel(ctx)
	stopOnShutdown := context.AfterFunc(schedulerCtx, cancelOp)
	s.wg.Add(1)
	s.mu.Unlock()

	release := func(fullScan bool) {
		stopOnShutdown()
		cancelOp()
		var fullInterval time.Duration
		var prep preparedTask
		var havePrep bool
		if fullScan {
			fullInterval = s.effectiveFullRescanInterval(schedulerCtx)
			if sSpec, fA, hA, hR, hRK, prepErr := s.prepareTaskSpec(schedulerCtx, taskID); prepErr == nil {
				prep = preparedTask{spec: sSpec, fullAudit: fA, hashlessAudit: hA, hasResumable: hR, hasResumableKnown: hRK}
				havePrep = true
			}
		}
		s.mu.Lock()
		tr.resolvingConflict = false
		tr.localWatchSynced = false
		if fullScan {
			tr.conflictScanPending = true
			if !havePrep {
				prep = preparedTask{spec: tr.spec}
			}
			if queue, qErr := s.enqueueRunPreloadedLocked(prep, TriggerSchedule, "", true, fullInterval, nil); qErr == nil && queue != nil {
				s.dispatchRemoteRunsLocked(queue)
			}
		}
		s.mu.Unlock()
		s.wg.Done()
	}
	if stopRun != nil {
		stopRun()
	}
	waitCtx, cancelWait := context.WithTimeout(opCtx, waitTimeout)
	err = s.WaitTaskIdle(waitCtx, taskID)
	cancelWait()
	if err == nil {
		err = opCtx.Err()
	}
	if err == nil {
		err = schedulerCtx.Err()
	}
	if err != nil {
		release(false)
		return nil, nil, err
	}
	return opCtx, release, nil
}

// CancelRunsForRemoval stops runs without changing the user's persisted pause state.
func (s *Scheduler) CancelRunsForRemoval(taskIDs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range taskIDs {
		if tr := s.tasks[id]; tr != nil && tr.resolvingConflict {
			return ErrTaskResolvingConflict
		}
	}
	for _, id := range taskIDs {
		if tr := s.tasks[id]; tr != nil {
			tr.pendingWatch = false
			if tr.cancel != nil {
				tr.cancel()
			}
			if tr.auditCancel != nil {
				tr.auditCancel()
			}
		}
	}
	return nil
}

// Pause cancels any queued or active run for taskID and marks the task paused.
func (s *Scheduler) Pause(taskID string) error {
	tr := s.taskForControl(taskID)
	tr.statusMu.Lock()
	defer tr.statusMu.Unlock()

	s.mu.Lock()
	tr.paused = true
	tr.pendingResume = false
	tr.pendingWatch = false
	tr.pendingWatchSeq++
	tr.clearDeletePlan()
	cancel := tr.cancel
	auditCancel := tr.auditCancel
	var queuedIdle <-chan struct{}
	var auditIdle <-chan struct{}
	if tr.waitingForSlot != nil {
		queuedIdle = tr.idleCh
	}
	if tr.auditRunning {
		auditIdle = tr.auditIdleCh
	}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if auditCancel != nil {
		auditCancel()
	}
	if queuedIdle != nil {
		<-queuedIdle
	}
	if auditIdle != nil {
		<-auditIdle
	}

	bgCtx, bgCancel := context.WithTimeout(context.Background(), baselineCommitTimeout)
	defer bgCancel()
	if err := s.store.UpdateTaskStatus(bgCtx, taskID, StatusPaused, ""); err != nil {
		return err
	}
	s.broadcastTaskState(taskID, StatusPaused, "", nil)
	return nil
}

// Resume unpauses taskID and schedules a sync within its allowed hours.
func (s *Scheduler) Resume(ctx context.Context, taskID string) error {
	return s.unpause(ctx, taskID, true)
}

// Unpause clears a task's paused flag without launching a new run.
func (s *Scheduler) Unpause(ctx context.Context, taskID string) error {
	return s.unpause(ctx, taskID, false)
}

func (s *Scheduler) taskForControl(taskID string) *taskRuntime {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.tasks[taskID]
	if tr == nil {
		tr = &taskRuntime{}
		s.tasks[taskID] = tr
	}
	return tr
}

func (s *Scheduler) unpause(ctx context.Context, taskID string, runNow bool) error {
	if err := s.WaitTaskIdle(ctx, taskID); err != nil {
		return err
	}
	tr := s.taskForControl(taskID)
	tr.statusMu.Lock()
	defer tr.statusMu.Unlock()

	s.mu.Lock()
	if current := s.tasks[taskID]; current != nil && current.resolvingConflict {
		s.mu.Unlock()
		return ErrTaskResolvingConflict
	}
	if tr.busy() || s.tasks[taskID] != tr {
		s.mu.Unlock()
		return ErrTaskAlreadyRunning
	}
	tr.mutating = true
	s.mu.Unlock()

	cleared := false
	defer func() {
		if !cleared {
			s.mu.Lock()
			tr.mutating = false
			s.mu.Unlock()
		}
	}()

	spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, err := s.prepareTaskSpec(ctx, taskID)
	if err != nil {
		return err
	}
	if err := s.store.UpdateTaskStatus(ctx, taskID, StatusIdle, ""); err != nil {
		return err
	}
	spec.Status = StatusIdle
	var fullInterval time.Duration
	if runNow {
		fullInterval = s.effectiveFullRescanInterval(ctx)
	}
	s.mu.Lock()
	tr.mutating = false
	cleared = true
	tr.paused = false
	if runNow {
		if queue, qErr := s.enqueueRunPreloadedLocked(preparedTask{
			spec:              spec,
			fullAudit:         fullAudit,
			hashlessAudit:     hashlessAudit,
			hasResumable:      hasResumable,
			hasResumableKnown: hasResumableKnown,
		}, TriggerResume, "", false, fullInterval, nil); qErr != nil {
			err = qErr
		} else if queue != nil {
			s.dispatchRemoteRunsLocked(queue)
		}
	}
	s.mu.Unlock()
	s.broadcastTaskState(taskID, StatusIdle, "", nil)
	return err
}

// Rescan clears the cursor and cached scans, then submits a full sync for taskID.
func (s *Scheduler) Rescan(ctx context.Context, taskID string) error {
	fullInterval := s.effectiveFullRescanInterval(ctx)
	s.mu.Lock()
	if s.stopped || s.ctx.Err() != nil {
		s.mu.Unlock()
		return context.Canceled
	}
	tr := s.tasks[taskID]
	if tr == nil {
		tr = &taskRuntime{}
		s.tasks[taskID] = tr
	}
	if tr.busy() {
		s.mu.Unlock()
		return ErrTaskAlreadyRunning
	}
	tr.mutating = true
	s.mu.Unlock()

	cleared := false
	defer func() {
		if !cleared {
			s.mu.Lock()
			tr.mutating = false
			s.mu.Unlock()
		}
	}()

	spec, fullAudit, hashlessAudit, hasResumable, hasResumableKnown, err := s.prepareTaskSpec(ctx, taskID)
	if err != nil {
		return err
	}
	if err := s.store.ResetTaskSyncState(ctx, taskID); err != nil {
		return fmt.Errorf("reset task sync state %q: %w", taskID, err)
	}
	spec.RemoteCursor = ""
	spec.LastFullScanAt = 0

	s.mu.Lock()
	tr.mutating = false
	cleared = true
	tr.hasCompletedFull = false
	tr.localWatchSynced = false
	queue, qErr := s.enqueueRunPreloadedLocked(preparedTask{
		spec:              spec,
		fullAudit:         fullAudit,
		hashlessAudit:     hashlessAudit,
		hasResumable:      hasResumable,
		hasResumableKnown: hasResumableKnown,
	}, TriggerManual, "", true, fullInterval, nil)
	if qErr == nil && queue != nil {
		s.dispatchRemoteRunsLocked(queue)
	}
	s.mu.Unlock()
	return qErr
}

// ApproveCircuit rechecks the approved plan before allowing execution.
func (s *Scheduler) ApproveCircuit(ctx context.Context, taskID, planID string) error {
	if planID == "" {
		return ErrDeletePlanChanged
	}
	return s.runNow(ctx, taskID, TriggerManual, planID, false)
}

// ActiveTransfers returns the live transfer progress snapshot across all tasks.
func (s *Scheduler) ActiveTransfers() TransferSnapshot {
	return s.progress.Snapshot()
}

// WatchStats returns active inotify watch count and host max_user_watches limit.
func (s *Scheduler) WatchStats() (watched int, limit int) {
	s.mu.Lock()
	w := s.watcher
	s.mu.Unlock()
	return w.WatchStats()
}

// TaskWatchCoverage returns the live coverage of tasks configured for watching.
func (s *Scheduler) TaskWatchCoverage() map[string]bool {
	s.mu.Lock()
	w := s.watcher
	var watchedIDs []string
	for id, task := range s.tasks {
		if task.spec.WatchEnabled {
			watchedIDs = append(watchedIDs, id)
		}
	}
	s.mu.Unlock()

	complete := w.CompleteTasks()
	coverage := make(map[string]bool, len(watchedIDs))
	for _, id := range watchedIDs {
		coverage[id] = complete[id]
	}
	return coverage
}

// WaitTaskIdle waits for both execution and finalization to complete.
func (s *Scheduler) WaitTaskIdle(ctx context.Context, taskID string) error {
	for {
		s.mu.Lock()
		var idleCh chan struct{}
		var auditIdleCh chan struct{}
		if tr := s.tasks[taskID]; tr != nil {
			idleCh = tr.idleCh
			auditIdleCh = tr.auditIdleCh
		}
		schedulerCtx := s.ctx
		s.mu.Unlock()

		if idleCh == nil && auditIdleCh == nil {
			return nil
		}
		select {
		case <-idleCh:
		case <-auditIdleCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-schedulerCtx.Done():
			return schedulerCtx.Err()
		}
	}
}

func (s *Scheduler) handleWatchDirty(taskID string) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	tr, ok := s.tasks[taskID]
	if ok && (tr.paused || tr.circuitOpen || tr.authExpired || !tr.spec.Enabled) {
		s.mu.Unlock()
		return
	}
	if ok && (tr.busy() ||
		!IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, time.Now())) {
		tr.markPendingWatch()
		s.mu.Unlock()
		return
	}
	ctx := s.ctx
	s.mu.Unlock()

	_ = s.RunNow(ctx, taskID, TriggerWatch)
}

func (s *Scheduler) tickLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.opts.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-ticker.C:
			s.triggerDueTasks(now)
			s.repairRootWatchesDue(now)
		}
	}
}

func (s *Scheduler) repairRootWatches() {
	s.mu.Lock()
	watcher := s.watcher
	ctx := s.ctx
	s.mu.Unlock()
	if watcher == nil || ctx.Err() != nil {
		return
	}
	active := watcher.activeRootWatches()
	s.mu.Lock()
	repair := false
	for id, tr := range s.tasks {
		if tr.spec.Enabled && tr.spec.WatchEnabled && !active[id] {
			tr.watchRepairAfter = time.Time{}
			repair = true
		}
	}
	s.mu.Unlock()
	if repair {
		_ = s.ReloadTasks(ctx)
	}
}

func (s *Scheduler) repairRootWatchesDue(now time.Time) {
	s.mu.Lock()
	watcher := s.watcher
	ctx := s.ctx
	s.mu.Unlock()
	if watcher == nil || ctx.Err() != nil {
		return
	}
	active := watcher.activeRootWatches()
	s.mu.Lock()
	repair := false
	for id, tr := range s.tasks {
		if tr.spec.Enabled && tr.spec.WatchEnabled && !active[id] &&
			(tr.watchRepairAfter.IsZero() || !now.Before(tr.watchRepairAfter)) {
			repair = true
			break
		}
	}
	s.mu.Unlock()
	if repair {
		_ = s.ReloadTasks(ctx)
	}
}

func (s *Scheduler) triggerDueTasks(now time.Time) {
	type dueJob struct {
		tr        *taskRuntime
		taskID    string
		trigger   string
		forceFull bool
	}
	type dueAudit struct {
		tr     *taskRuntime
		taskID string
	}
	type dueSamplingAudit struct {
		tr            *taskRuntime
		taskID        string
		samplePercent int
	}
	var jobs []dueJob
	var toCancel []context.CancelFunc
	var toFinalize []*taskRuntime

	s.mu.Lock()
	ctx := s.ctx
	w := s.watcher
	s.mu.Unlock()

	fullInterval := s.effectiveFullRescanInterval(ctx)
	auditInterval := s.effectiveAuditInterval(ctx)
	hashlessInterval, hashlessPercent := s.effectiveHashlessAudit(ctx)
	completeWatches := w.CompleteTasks()

	s.mu.Lock()
	for id, tr := range s.tasks {
		if tr.running {
			if tr.triggerType != TriggerManual && tr.triggerType != TriggerFileRetry && !IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now) && tr.cancel != nil {
				if !tr.paused {
					switch tr.triggerType {
					case TriggerResume:
						tr.pendingResume = true
					case TriggerWatch:
						tr.markPendingWatch()
					}
				}
				toCancel = append(toCancel, tr.cancel)
			}
			continue
		}
		if tr.finalization != nil {
			toFinalize = append(toFinalize, tr)
			continue
		}
		if !tr.spec.Enabled || tr.paused || tr.resolvingConflict || tr.mutating {
			continue
		}
		if !IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now) {
			continue
		}
		if !tr.retryAfter.IsZero() && now.Before(tr.retryAfter) {
			continue
		}
		if tr.pendingResume {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerResume})
			continue
		}
		if tr.circuitOpen || tr.authExpired {
			continue
		}
		if tr.resumePending {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerSchedule, forceFull: false})
			continue
		}
		if tr.verificationPending {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerSchedule, forceFull: true})
			continue
		}
		if tr.conflictScanPending || tr.fullScanDue(now, tr.effectiveFullScanInterval(fullInterval)) {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerSchedule, forceFull: true})
			continue
		}
		if tr.partialRetryPending {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerWatch})
			continue
		}
		if tr.pendingWatch {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerWatch})
			continue
		}
		deltaSec := tr.spec.DeltaIntervalSec
		if deltaSec <= 0 {
			deltaSec = defaultDeltaIntervalSec
		}

		if tr.supportsDelta {
			if now.Sub(tr.lastDeltaAt) >= time.Duration(deltaSec)*time.Second {
				jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerDelta})
			}
			continue
		}

		// Non-delta providers only need periodic polling when discovering remote changes
		// (download_only / bidirectional) or when local watch coverage is disabled/incomplete.
		watchComplete := tr.spec.WatchEnabled && completeWatches[id]
		// A complete watch sees only changes after registration. Seed existing files once.
		if tr.spec.Mode == ModeUploadOnly && watchComplete && !tr.hasCompletedFull && now.Sub(tr.lastFullAttemptAt) >= defaultFailureBackoffBase {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerSchedule, forceFull: true})
			continue
		}
		if (tr.spec.Mode != ModeUploadOnly || !watchComplete) && tr.pollDue(now) {
			jobs = append(jobs, dueJob{tr: tr, taskID: id, trigger: TriggerSchedule, forceFull: false})
		}
	}
	var dueAudits []dueAudit
	var dueSamplingAudits []dueSamplingAudit
	if auditInterval > 0 || hashlessInterval > 0 {
		scheduledSync := make(map[string]bool, len(jobs))
		for _, job := range jobs {
			scheduledSync[job.taskID] = true
		}
		for id, tr := range s.tasks {
			if scheduledSync[id] || tr.busy() {
				continue
			}
			if !tr.spec.Enabled || tr.paused || tr.circuitOpen || tr.authExpired {
				continue
			}
			if !IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now) {
				continue
			}
			if !tr.retryAfter.IsZero() && now.Before(tr.retryAfter) {
				continue
			}
			if auditInterval > 0 && (tr.lastAuditAt.IsZero() || now.Sub(tr.lastAuditAt) >= auditInterval) {
				dueAudits = append(dueAudits, dueAudit{tr: tr, taskID: id})
				continue
			}
			if hashlessInterval > 0 && !tr.spec.RemoteHashAvailable &&
				(tr.lastHashlessAuditAt.IsZero() || now.Sub(tr.lastHashlessAuditAt) >= hashlessInterval) {
				dueSamplingAudits = append(dueSamplingAudits, dueSamplingAudit{
					tr: tr, taskID: id, samplePercent: hashlessPercent,
				})
			}
		}
	}
	if len(jobs) > 0 {
		slices.SortFunc(jobs, func(a, b dueJob) int {
			if d := compareTaskRunOrder(a.tr, b.tr); d != 0 {
				return d
			}
			return cmp.Compare(a.taskID, b.taskID)
		})
	}
	if len(dueAudits) > 0 {
		slices.SortFunc(dueAudits, func(a, b dueAudit) int {
			if d := compareTaskRunOrder(a.tr, b.tr); d != 0 {
				return d
			}
			return cmp.Compare(a.taskID, b.taskID)
		})
	}
	if len(dueSamplingAudits) > 0 {
		slices.SortFunc(dueSamplingAudits, func(a, b dueSamplingAudit) int {
			if d := compareTaskRunOrder(a.tr, b.tr); d != 0 {
				return d
			}
			return cmp.Compare(a.taskID, b.taskID)
		})
	}
	s.mu.Unlock()

	for _, cancel := range toCancel {
		cancel()
	}

	if len(jobs) > 0 {
		reqs := make([]batchRunRequest, 0, len(jobs))
		for _, job := range jobs {
			reqs = append(reqs, batchRunRequest{
				taskID:      job.taskID,
				triggerType: job.trigger,
				forceFull:   job.forceFull,
			})
		}
		s.runBatch(ctx, reqs)
	}
	if len(dueAudits) > 0 {
		for _, audit := range dueAudits {
			if _, err := s.StartAudit(ctx, audit.taskID, TriggerSchedule); err != nil && !errors.Is(err, ErrTaskAlreadyRunning) {
				slog.Warn("could not start scheduled hash audit", "task_id", audit.taskID, "error", err)
			}
		}
	}
	if len(dueSamplingAudits) > 0 {
		for _, audit := range dueSamplingAudits {
			if _, err := s.StartSamplingAudit(ctx, audit.taskID, TriggerSchedule, audit.samplePercent); err != nil && !errors.Is(err, ErrTaskAlreadyRunning) {
				slog.Warn("could not start scheduled hashless sampling audit", "task_id", audit.taskID, "error", err)
			}
		}
	}
	if len(toFinalize) != 0 {
		commitCtx, cancel := context.WithTimeout(ctx, baselineCommitTimeout)
		defer cancel()
		for _, tr := range toFinalize {
			if commitCtx.Err() != nil {
				break
			}
			_ = s.persistRunFinalization(commitCtx, tr)
		}
	}
}

func (s *Scheduler) executeTaskRun(
	runCtx context.Context,
	tr *taskRuntime,
	spec TaskSpec,
	triggerType string,
	approved *deletePlan,
	checkingCircuit bool,
	fullScanReason string,
	fullInterval time.Duration,
	executor *Executor,
	retry map[string]ActionType,
	flags runPendingFlags,
) {
	releaseSlot, err := s.acquireGlobalRunSlot(runCtx)
	if err != nil {
		return
	}
	defer releaseSlot()

	forceFullScan := fullScanReason != ""
	now := time.Now()
	run := RunRecord{
		ID:          ulid.Make().String(),
		TaskID:      spec.ID,
		TriggerType: triggerType,
		Status:      RunStatusRunning,
		StartedAt:   now.Unix(),
	}
	if err := s.store.CreateRun(runCtx, run); err != nil {
		if runCtx.Err() != nil {
			return
		}
		msg := fmt.Sprintf("create sync run: %v", err)
		statusCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		defer cancel()
		if err := s.persistActiveStatus(statusCtx, tr, spec.ID, StatusError, msg, nil); err != nil {
			slog.Warn("could not record sync run start failure", "task_id", spec.ID, "error", err)
		}
		return
	}
	setStatus := func(status string) error {
		if checkingCircuit && (status == StatusScanning || status == StatusDiffing) {
			return nil
		}
		statusCtx, cancel := context.WithTimeout(runCtx, baselineCommitTimeout)
		defer cancel()
		return s.persistActiveStatus(statusCtx, tr, spec.ID, status, "", &run)
	}

	recordBackoff := func(isPartial, isRateLimited bool, hint time.Duration) int64 {
		now := time.Now()
		s.mu.Lock()
		tr.consecutiveFailures++
		failures := tr.consecutiveFailures
		if isPartial {
			tr.partialRetryPending = true
		}
		s.mu.Unlock()

		var delay time.Duration
		if isPartial {
			shift := min(failures-1, 5)
			delay = min(defaultPartialRetryBase<<shift, defaultPartialRetryMax)
		} else {
			shift := min(failures-1, 5)
			delay = min(defaultFailureBackoffBase<<shift, defaultFailureBackoffMax)
		}
		if isRateLimited && hint > delay {
			delay = hint
		}
		delay = provider.JitterDuration(delay)
		nextAt := now.Add(delay)
		s.mu.Lock()
		tr.retryAfter = nextAt
		s.mu.Unlock()
		return nextAt.Unix()
	}

	s.mu.Lock()
	w := s.watcher
	s.mu.Unlock()
	var dirty DirtySnapshot
	finishRunWithNext := func(runStatus, taskStatus, errMsg string, customNextSyncAt int64) {
		if !dirty.Empty() {
			w.restoreDirty(spec.ID, dirty)
		}
		if taskStatus == StatusError && spec.WatchEnabled && w.HasDirty(spec.ID) {
			s.mu.Lock()
			retryWatch := runCtx.Err() == nil && !tr.paused && tr.spec.Enabled && tr.spec.WatchEnabled
			if retryWatch {
				tr.markPendingWatch()
			}
			s.mu.Unlock()
			if retryWatch && customNextSyncAt <= 0 {
				customNextSyncAt = recordBackoff(false, false, 0)
			}
		}
		if runStatus == RunStatusSuccess || runStatus == RunStatusPartial || runStatus == RunStatusCircuitOpen || taskStatus == StatusAuthExpired {
			s.mu.Lock()
			if flags.hadPendingResume && (runStatus != RunStatusFailed || taskStatus == StatusAuthExpired) {
				tr.pendingResume = false
			}
			if retry == nil && tr.pendingWatchSeq == flags.watchSeq {
				tr.pendingWatch = false
			}
			if retry == nil && (runStatus == RunStatusSuccess || runStatus == RunStatusCircuitOpen) {
				tr.partialRetryPending = false
			}
			s.mu.Unlock()
		} else if flags.hadPartialRetry && retry == nil && runStatus == RunStatusFailed {
			s.mu.Lock()
			tr.partialRetryPending = true
			s.mu.Unlock()
		}
		finished := time.Now()
		run.Status = runStatus
		if errMsg != "" && run.ErrorSummary == "" {
			run.ErrorSummary = errMsg
		}
		run.FinishedAt = finished.Unix()
		nextSyncAt := customNextSyncAt
		if nextSyncAt <= 0 {
			s.mu.Lock()
			supDelta := tr.supportsDelta
			lastFull := tr.lastFullAt
			lastPoll := tr.lastPollTime()
			s.mu.Unlock()

			fullDueAt := finished.Add(fullInterval)
			if !lastFull.IsZero() {
				candidate := lastFull.Add(fullInterval)
				if candidate.After(finished) {
					fullDueAt = candidate
				}
			}
			watchComplete := false
			if spec.WatchEnabled && w != nil {
				watchComplete, _ = w.TaskWatchState(spec.ID)
			}
			switch {
			case supDelta:
				deltaSec := spec.DeltaIntervalSec
				if deltaSec <= 0 {
					deltaSec = defaultDeltaIntervalSec
				}
				nextAt := finished.Add(time.Duration(deltaSec) * time.Second)
				if fullDueAt.Before(nextAt) {
					nextAt = fullDueAt
				}
				nextSyncAt = nextAt.Unix()
			case spec.Mode == ModeUploadOnly && watchComplete:
				nextSyncAt = fullDueAt.Unix()
			default:
				scanSec := spec.ScanIntervalSec
				if scanSec <= 0 {
					scanSec = defaultScanIntervalSec
				}
				nextAt := lastPoll.Add(time.Duration(scanSec) * time.Second)
				if nextAt.Before(finished) {
					nextAt = finished
				}
				if fullDueAt.Before(nextAt) {
					nextAt = fullDueAt
				}
				nextSyncAt = nextAt.Unix()
			}
		}
		s.mu.Lock()
		if tr.circuitOpen && runStatus != RunStatusCircuitOpen {
			tr.clearDeletePlan()
			if checkingCircuit && (taskStatus == StatusIdle || taskStatus == StatusError) {
				taskStatus = StatusCircuitOpen
			}
		}
		tr.finalization = &runFinalization{
			run: run, taskStatus: taskStatus, taskError: errMsg,
			finishedAt: finished, nextSyncAt: nextSyncAt,
		}
		s.mu.Unlock()

		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		defer cancel()
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				timer := time.NewTimer(time.Duration(attempt) * 100 * time.Millisecond)
				select {
				case <-commitCtx.Done():
					timer.Stop()
				case <-timer.C:
				}
			}
			if commitCtx.Err() != nil {
				err = commitCtx.Err()
				break
			}
			err = s.persistRunFinalization(commitCtx, tr)
			if err == nil {
				return
			}
		}
		slog.Warn("sync run finalization deferred", "task_id", spec.ID, "run_id", run.ID, "error", err)
		if s.events != nil {
			s.events.Broadcast("system.alert", map[string]any{
				"level": "warning", "code": "SYNC_RUN_FINALIZATION_DEFERRED", "task_id": spec.ID,
				"run_id": run.ID, "message": "同步批次的结果尚未写入，调度器将自动重试",
			})
		}
	}
	finishRun := func(runStatus, taskStatus, errMsg string) {
		finishRunWithNext(runStatus, taskStatus, errMsg, 0)
	}

	finishIfCanceled := func() bool {
		if s.isTaskPaused(tr) {
			finishRun(RunStatusCancelled, StatusPaused, "")
			return true
		}
		if runCtx.Err() != nil {
			finishRun(RunStatusCancelled, StatusIdle, "")
			return true
		}
		return false
	}

	// Stage 1: Scanning
	if err := setStatus(StatusScanning); err != nil {
		if !finishIfCanceled() {
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("record scanning status: %v", err))
		}
		return
	}
	defer s.progress.ClearScanProgress(spec.ID)
	s.progress.SetScanProgress(TaskScanProgress{
		TaskID:  spec.ID,
		Phase:   "scanning",
		Message: "正在扫描本地与云端目录…",
	})
	attachScanProgress := func(base context.Context) context.Context {
		return provider.WithScanProgress(base, func(p provider.ScanProgress) {
			s.progress.SetScanProgress(TaskScanProgress{
				TaskID:  spec.ID,
				Phase:   p.Stage,
				Message: formatScanProgressMessage(p),
				Pages:   p.Pages,
				Dirs:    p.Dirs,
				Items:   p.Items,
			})
		})
	}

	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("validate local path: %v", err))
		return
	}
	localRoot, err := openLocalRoot(spec.LocalPath)
	if err != nil {
		finishRun(RunStatusFailed, StatusError, err.Error())
		return
	}
	defer localRoot.Close()
	if err := s.checkLocalPath(spec.LocalPath); err != nil {
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("validate local path after open: %v", err))
		return
	}
	rootID, err := ReconcileLocalRoot(runCtx, s.store, spec.ID, spec.localRootBinding(), localRoot)
	if err != nil {
		if finishIfCanceled() {
			return
		}
		// Back off so a replaced or unmounted root does not log a failed run every tick.
		finishRunWithNext(RunStatusFailed, StatusError, err.Error(), recordBackoff(false, false, 0))
		return
	}
	rootDev, rootIno := rootID.Dev, rootID.Ino
	spec.LocalRootDev = rootDev

	var (
		backend      provider.Backend
		cryptEnabled bool
	)
	if taskOpener, ok := s.opener.(TaskBackendOpener); ok {
		backend, cryptEnabled, err = taskOpener.OpenTaskBackend(
			runCtx, spec.RemoteID, spec.RemotePath,
			spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel,
		)
	} else {
		backend, cryptEnabled, err = s.opener.OpenBackend(runCtx, spec.RemoteID, spec.RemotePath)
	}
	if err != nil {
		if errors.Is(err, provider.ErrAuthExpired) {
			s.markAuthExpired(runCtx, tr, spec, err)
			finishRun(RunStatusFailed, StatusAuthExpired, err.Error())
			return
		}
		if finishIfCanceled() {
			return
		}
		isRL := errors.Is(err, provider.ErrRateLimited)
		nextAt := recordBackoff(false, isRL, provider.RateLimitRetryAfter(err))
		finishRunWithNext(RunStatusFailed, StatusError, err.Error(), nextAt)
		return
	}
	defer backend.Close()
	runCtx = provider.WithDirectorySnapshot(runCtx)

	spec.CryptEnabled = spec.CryptEnabled || cryptEnabled
	caps := backend.Capabilities()
	compressionEnabled := spec.CompressionEnabled || caps.CompressionEnabled
	spec.CompressionEnabled = compressionEnabled
	mirror := spec.Mode.IsMirror()

	s.mu.Lock()
	// Mirror tasks also use provider delta cursors for routine incremental passes;
	// periodic full verification and manual rescan still do a full BFS.
	tr.supportsDelta = caps.SupportsDelta
	// Continuous watch runs can occupy every scheduler tick. Let the watch run
	// cover the whole remote tree when the periodic remote poll is due for
	// non-delta modes that detect remote changes (bidirectional, download_only,
	// mirror_upload, mirror_download). upload_only keeps its separate local-poll
	// semantics.
	pollRemote := triggerType == TriggerWatch && !tr.supportsDelta &&
		(spec.Mode == ModeBidirectional || spec.Mode == ModeDownloadOnly || spec.Mode.IsMirror()) &&
		tr.pollDue(time.Now())
	tr.uploadHashAlgo = caps.PreferredHash
	siblingAlgos := s.siblingUploadHashAlgosLocked(spec, caps.PreferredHash)
	s.mu.Unlock()
	if spec.Mode == ModeUploadOnly {
		runCtx = withSiblingHashAlgos(withLocalHashCache(runCtx, s.hashCache), siblingAlgos)
	} else if mirror {
		runCtx = withLocalHashCache(runCtx, s.hashCache)
	}

	ignore := buildTaskIgnoreMatcher(spec.IgnoreRules)
	sizeFilter := FileSizeFilter{MinBytes: spec.MinFileSizeBytes, MaxBytes: spec.MaxFileSizeBytes}
	needsLogicalSizes := (spec.CryptEnabled || compressionEnabled) && (sizeFilter.MinBytes > 0 || sizeFilter.MaxBytes > 0)

	s.mu.Lock()
	hasCompletedFull := tr.hasCompletedFull
	watchSynced := tr.localWatchSynced
	watchSyncedEpoch := tr.localWatchEpoch
	s.mu.Unlock()
	watchComplete, watchEpoch := false, uint64(0)
	if spec.WatchEnabled && w != nil {
		watchComplete, watchEpoch = w.TaskWatchState(spec.ID)
	}

	// Zero-change fast path for delta triggers: probe DeltaList(cursor) before
	// loading baseline/local/remote trees from SQLite when the local watch is clean.
	type prefetchedDeltaState struct {
		available     bool
		changes       []provider.DeltaChange
		nextCursor    string
		resetRequired bool
		err           error
	}
	var prefetchedDelta prefetchedDeltaState
	canDeltaFastPath := triggerType == TriggerDelta && !forceFullScan &&
		retry == nil && !checkingCircuit && spec.RemoteCursor != "" && caps.SupportsDelta &&
		!spec.RestorePending && !spec.MirrorPending &&
		!flags.hadResume && !flags.hadConflictScan && !flags.hadVerification && !flags.hadPartialRetry &&
		!needsLogicalSizes && hasCompletedFull && watchComplete && watchSynced &&
		watchEpoch == watchSyncedEpoch && w != nil && !w.HasDirty(spec.ID)
	if canDeltaFastPath {
		var (
			changes       []provider.DeltaChange
			deltaNext     string
			resetRequired bool
		)
		deltaErr := scanRemoteRetry(runCtx, backend, func() error {
			var derr error
			changes, deltaNext, resetRequired, derr = backend.DeltaList(attachScanProgress(runCtx), spec.RemoteCursor)
			return derr
		})
		if deltaErr != nil && !errors.Is(deltaErr, provider.ErrCursorExpired) {
			if errors.Is(deltaErr, provider.ErrAuthExpired) {
				s.markAuthExpired(runCtx, tr, spec, deltaErr)
				finishRun(RunStatusFailed, StatusAuthExpired, deltaErr.Error())
				return
			}
			if finishIfCanceled() {
				return
			}
			isRL := errors.Is(deltaErr, provider.ErrRateLimited)
			var pacer *provider.AdaptivePacer
			if pp, ok := backend.(provider.PacerProvider); ok {
				pacer = pp.Pacer()
			}
			nextAt := recordBackoff(false, isRL, rateLimitDelay(pacer, deltaErr))
			finishRunWithNext(RunStatusFailed, StatusError, fmt.Sprintf("remote delta: %v", deltaErr), nextAt)
			return
		}
		if deltaErr == nil && !resetRequired && len(changes) == 0 {
			if deltaNext != "" && deltaNext != spec.RemoteCursor {
				if err := s.store.UpdateTaskCursor(runCtx, spec.ID, deltaNext); err != nil {
					if finishIfCanceled() {
						return
					}
					finishRun(RunStatusFailed, StatusError, fmt.Sprintf("persist remote cursor: %v", err))
					return
				}
				s.mu.Lock()
				tr.spec.RemoteCursor = deltaNext
				s.mu.Unlock()
			}
			s.mu.Lock()
			tr.consecutiveFailures = 0
			tr.retryAfter = time.Time{}
			tr.partialRetryPending = false
			s.mu.Unlock()
			run.LocalScanType = LocalScanIncremental
			run.LocalScanReason = "远端增量与本地监听均无变更，快速跳过"
			finishRun(RunStatusSuccess, StatusIdle, "")
			return
		}
		prefetchedDelta = prefetchedDeltaState{
			available:     true,
			changes:       changes,
			nextCursor:    deltaNext,
			resetRequired: resetRequired,
			err:           deltaErr,
		}
	}

	baseline, err := s.store.LoadBaseline(runCtx, spec.ID)
	if err != nil {
		if finishIfCanceled() {
			return
		}
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("load baseline: %v", err))
		return
	}
	existingRemote, err := s.store.LoadRemoteTree(runCtx, spec.ID)
	if err != nil {
		if finishIfCanceled() {
			return
		}
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("load remote tree: %v", err))
		return
	}
	var (
		existingLocal    map[string]LocalEntry
		hasLocalTreeLoad bool
	)
	if loader, ok := s.store.(LocalTreeLoader); ok {
		loaded, lerr := loader.LoadLocalTree(runCtx, spec.ID)
		if lerr != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("load local tree: %v", lerr))
			return
		}
		existingLocal = loaded
		hasLocalTreeLoad = true
	}
	// Scheduled full verification runs clear the cursor to force a full BFS cross-check.
	cursor := spec.RemoteCursor
	if forceFullScan {
		cursor = ""
	}

	// Action-level recovery: validate checkpointed multi-step actions left by an
	// interrupted run and finish only their remaining steps. A failed validation
	// falls back to the legacy cursor reset and full rescan.
	resumeLocalMutated := false
	var resumeRes ResumeResult
	if !mirror && retry == nil && !checkingCircuit {
		resumeRes = executor.ResumeInterruptedActions(runCtx, spec, localRoot, &run, backend, baseline, existingLocal, existingRemote)
	}
	if resumeRes.Found > 0 {
		if resumeRes.Canceled {
			persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
			if resumeRes.LocalMutated && hasLocalTreeLoad {
				if err := s.persistLocalTreeDirty(persistCtx, spec.ID, existingLocal, resumeRes.LocalDirtyPaths); err != nil {
					slog.Warn("could not persist resumed local tree before cancel", "task_id", spec.ID, "error", err)
					s.mu.Lock()
					tr.localWatchSynced = false
					s.mu.Unlock()
				}
			}
			if resumeRes.RemoteMutated {
				if err := s.persistRemoteTreeDirty(persistCtx, spec.ID, existingRemote, resumeRes.RemoteDirtyPaths); err != nil {
					slog.Warn("could not persist resumed remote tree before cancel", "task_id", spec.ID, "error", err)
				}
			}
			cancelPersist()
			if !finishIfCanceled() {
				finishRun(RunStatusCancelled, StatusIdle, "")
			}
			return
		}
		if resumeRes.Fallback {
			slog.Warn("action checkpoint recovery failed; falling back to a full rescan",
				"task_id", spec.ID, "run_id", run.ID, "error", resumeRes.Err)
			if err := s.store.ResetTaskSyncState(runCtx, spec.ID); err != nil {
				finishRun(RunStatusFailed, StatusError, fmt.Sprintf("reset task state after checkpoint fallback: %v", err))
				return
			}
			existingLocal = nil
			hasLocalTreeLoad = false
			existingRemote = nil
			s.mu.Lock()
			tr.spec.RemoteCursor = ""
			tr.resumePending = false
			tr.scopeRescanPending = true
			s.mu.Unlock()
			spec.RemoteCursor = ""
			cursor = ""
			forceFullScan = true
			fullScanReason = "动作恢复校验失败，需要全量重扫"
			prefetchedDelta = prefetchedDeltaState{}
		} else {
			resumeLocalMutated = resumeRes.LocalMutated
			persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
			if resumeRes.LocalMutated && hasLocalTreeLoad {
				if err := s.persistLocalTreeDirty(persistCtx, spec.ID, existingLocal, resumeRes.LocalDirtyPaths); err != nil {
					slog.Warn("could not persist resumed local tree", "task_id", spec.ID, "error", err)
					s.mu.Lock()
					tr.localWatchSynced = false
					s.mu.Unlock()
				}
			}
			if resumeRes.RemoteMutated {
				if err := s.persistRemoteTreeDirty(persistCtx, spec.ID, existingRemote, resumeRes.RemoteDirtyPaths); err != nil {
					slog.Warn("could not persist resumed remote tree", "task_id", spec.ID, "error", err)
				}
			}
			cancelPersist()
			s.mu.Lock()
			tr.resumePending = false
			s.mu.Unlock()
			prefetchedDelta = prefetchedDeltaState{}
		}
	} else if !mirror && retry == nil && !checkingCircuit && !resumeRes.Canceled && !resumeRes.Fallback {
		s.mu.Lock()
		tr.resumePending = false
		s.mu.Unlock()
	}

	canUseCachedLocal := !forceFullScan && !resumeLocalMutated && hasLocalTreeLoad && watchComplete && watchSynced &&
		watchEpoch == watchSyncedEpoch && (hasCompletedFull || len(existingLocal) > 0)

	// Decide how much of the local tree must be re-read and record why.
	localFullReason := ""
	if triggerType == TriggerWatch || canUseCachedLocal {
		if w != nil && (triggerType == TriggerWatch || w.HasDirty(spec.ID)) {
			dirty = w.TakeDirty(spec.ID)
		}
	}
	switch {
	case forceFullScan:
		localFullReason = fullScanReason
	case triggerType == TriggerManual && !mirror:
		localFullReason = "手动同步执行完整本地扫描"
	case triggerType == TriggerResume:
		localFullReason = "任务恢复后需要检查暂停期间的本地变更"
	case resumeLocalMutated:
		localFullReason = "恢复同步动作后需要核对本地变更"
	case !hasLocalTreeLoad || (!hasCompletedFull && len(existingLocal) == 0):
		localFullReason = "尚无本地目录树缓存"
	case !spec.WatchEnabled || w == nil:
		localFullReason = "未开启本地实时监听"
	case !watchComplete:
		localFullReason = "本地实时监听覆盖不完整（inotify 配额不足或监听出错）"
	case !watchSynced || watchEpoch != watchSyncedEpoch:
		localFullReason = "本地监听已重建，需要重新建立目录树基准"
	case dirty.Overflow:
		localFullReason = dirty.Reason
		if localFullReason == "" {
			localFullReason = "本地变更过多"
		}
	}
	dirtyPaths := dirty.Paths
	// Routine mirror passes refresh only locally changed paths from the cached
	// tree. Only periodic/manual full verification or untrusted watch/cache state
	// walks the whole local tree.
	mirrorLocalFull := mirror && (forceFullScan ||
		!hasLocalTreeLoad || (!hasCompletedFull && len(existingLocal) == 0) ||
		!spec.WatchEnabled || w == nil || !watchComplete ||
		!watchSynced || watchEpoch != watchSyncedEpoch || dirty.Overflow || resumeLocalMutated)
	if mirror && !mirrorLocalFull {
		localFullReason = ""
	}
	// Remote refresh may only rely on the dirty set when it describes every local
	// change: a missing/disabled/partial watch, overflow, or a cache that needs a
	// full rebuild all invalidate the tracked dirty set.
	dirtyKnown := localFullReason == ""
	if !dirtyKnown {
		dirtyPaths = nil
	}

	// The persisted remote tree only records stored bytes.
	if needsLogicalSizes {
		cursor = ""
	}
	hasCachedRemote := !needsLogicalSizes && (len(existingRemote) > 0 || hasCompletedFull)
	recoverSwaps := !spec.Mode.IsDownload() && retry == nil && !checkingCircuit
	// Periodic non-delta upload_only polls (when local watch is disabled or incomplete)
	// scan local first and refresh only the locally changed parent directories on remote
	// instead of performing a full remote BFS on every poll interval.
	deferUploadOnlyRemoteScan := !forceFullScan && !caps.SupportsDelta &&
		spec.Mode == ModeUploadOnly && hasCachedRemote &&
		triggerType == TriggerSchedule && hasLocalTreeLoad

	// Scan local and remote trees concurrently. Cancel the peer scan as soon as
	// either side fails so a fast local error (e.g. permission denied) does not
	// leave a full remote BFS hammering the cloud API for minutes, and vice versa.
	scanCtx, cancelScan := context.WithCancel(runCtx)
	defer cancelScan()
	var (
		localSnap             map[string]LocalEntry
		localReport           LocalScanReport
		localErr              error
		localFull             bool
		localFiltered         bool
		localReusedUnchanged  bool
		remoteSnap            map[string]RemoteEntry
		nextCursor            string
		remoteErr             error
		remoteFull            bool
		remoteFiltered        bool
		remoteReusedUnchanged bool
		remoteIssues          []PathIssue
		scanWG                sync.WaitGroup

		committedSnapshotKey   localSnapshotKey
		committedSnapshotSeq   uint64
		committedSnapshotValid func(uint64) bool
		committedFromPersisted bool
	)
	runLocalScan := func() {
		if mirrorLocalFull {
			run.LocalScanType, run.LocalScanReason = LocalScanFull, "镜像完整核对本地目录"
			localSnap, localReport, localErr = scanLocalRootWithExclusions(scanCtx, localRoot, ignore, nil, provider.HashNone, sizeFilter, spec.NormalizeNFC, true)
			localFull = localErr == nil
			if localErr != nil {
				cancelScan()
			}
			return
		}
		if fullScanReason == persistedLocalSnapshotCheckReason && s.localSnapshots != nil {
			// Do not leave a snapshot that still needs verification in memory
			// if this run fails before reaching the successful-verification path.
			s.localSnapshots.removeKey(localSnapshotKeyForTask(spec, localRoot.Name(), rootDev, rootIno, sizeFilter))
		}
		if localFullReason == "" {
			var (
				partialSnap   map[string]LocalEntry
				partialReport LocalScanReport
				needFull      bool
				partialErr    error
			)
			switch {
			case len(dirty.Dirs) > 0:
				partialSnap, partialReport, needFull, partialErr = scanLocalDirtyDirsWithNFC(
					scanCtx, localRoot, ignore, baseline, existingLocal, dirty.Dirs, caps.PreferredHash, sizeFilter, spec.NormalizeNFC,
				)
				run.LocalScanType, run.LocalScanReason = LocalScanPartial, dirty.Reason
			case len(dirtyPaths) > 0:
				partialSnap, partialReport, needFull, partialErr = scanLocalPartialPathsWithNFC(
					scanCtx, localRoot, ignore, baseline, existingLocal, dirtyPaths, caps.PreferredHash, sizeFilter, spec.NormalizeNFC,
				)
				run.LocalScanType = LocalScanIncremental
				run.LocalScanReason = fmt.Sprintf("实时监听记录 %d 个变更路径，逐个刷新", len(dirtyPaths))
			default:
				if mirror {
					localSnap = applyLocalSizeLimit(existingLocal, sizeFilter)
				} else {
					localSnap = filterLocalIgnored(applyLocalSizeLimit(existingLocal, sizeFilter), ignore)
				}
				localFull = false
				localFiltered = true
				localReusedUnchanged = true
				run.LocalScanType, run.LocalScanReason = LocalScanIncremental, "本地无变更，复用目录树缓存"
				return
			}
			if partialErr != nil {
				localReport = partialReport
				localErr = partialErr
				cancelScan()
				return
			}
			if !needFull {
				localSnap = partialSnap
				localReport = partialReport
				localFull = false
				return
			}
			localFullReason = "同步根目录本身发生变化"
		}
		run.LocalScanType, run.LocalScanReason = LocalScanFull, localFullReason
		scan := func() (map[string]LocalEntry, LocalScanReport, error) {
			return scanLocalRootWithNFC(scanCtx, localRoot, ignore, baseline, caps.PreferredHash, sizeFilter, spec.NormalizeNFC)
		}
		rawScan := func() (map[string]LocalEntry, LocalScanReport, error) {
			return scanLocalRootWithNFC(scanCtx, localRoot, ignore, nil, provider.HashNone, sizeFilter, spec.NormalizeNFC)
		}
		if !forceFullScan && triggerType != TriggerWatch && triggerType != TriggerManual && triggerType != TriggerResume &&
			!resumeLocalMutated && rootIno != 0 && watchComplete && !w.HasDirty(spec.ID) {
			rootSeq, rootWatched := w.RootSequence(localRoot.Name())
			if rootWatched && s.localSnapshots != nil {
				key := localSnapshotKeyForTask(spec, localRoot.Name(), rootDev, rootIno, sizeFilter)
				valid := func(seq uint64) bool {
					current, ok := w.RootSequence(localRoot.Name())
					if !ok || current != seq {
						return false
					}
					complete, epoch := w.TaskWatchState(spec.ID)
					return complete && epoch == watchEpoch && !w.HasDirty(spec.ID) && verifyOpenedLocalRoot(localRoot) == nil
				}
				committedSnapshotKey = key
				committedSnapshotSeq = rootSeq
				committedSnapshotValid = valid
				usedPersisted := false
				if spec.Mode == ModeUploadOnly && !s.localSnapshots.has(key) && w.RootQuietSinceWatch(localRoot.Name()) {
					persisted, ok, loadErr := s.localSnapshots.loadPersisted(scanCtx, key)
					if loadErr != nil {
						slog.Warn("could not load persisted local snapshot", "task_id", spec.ID, "error", loadErr)
					} else if ok && persistedLocalSnapshotUsable(persisted, baseline, ignore, time.Now(), spec.LastSyncAt) {
						usedPersisted = s.localSnapshots.seed(key, persisted, rootSeq)
					}
				}
				var reused bool
				var unverified bool
				var rawSnap map[string]LocalEntry
				var rawReport LocalScanReport
				rawSnap, rawReport, reused, unverified, localErr = s.localSnapshots.acquireWithPolicy(
					scanCtx, key, rootSeq, valid, spec.Mode == ModeUploadOnly,
					func(snap *localSnapshot) bool {
						return persistedLocalSnapshotUsable(
							snap, baseline, ignore, time.Now(), spec.LastSyncAt,
						)
					},
					rawScan,
				)
				if localErr == nil {
					if rawReport.deniedOverflow || rawReport.unsupportedOverflow {
						s.localSnapshots.removeKey(key)
						committedSnapshotValid = nil
						committedFromPersisted = false
						reused = false
						usedPersisted = false
						unverified = false
						localSnap, localReport, localErr = scan()
						run.LocalScanReason = "共享扫描包含过多异常路径，改为执行任务级完整扫描"
					} else {
						localSnap, localReport, localErr = materializeLocalSnapshot(
							scanCtx, localRoot, rawSnap, rawReport, baseline, existingLocal, caps.PreferredHash, key.storeKey(),
						)
					}
				}
				if reused {
					reason := localSnapshotReuseReason
					if usedPersisted || unverified {
						committedFromPersisted = true
						reason = persistedLocalSnapshotReuseReason
						s.mu.Lock()
						tr.verificationPending = true
						s.mu.Unlock()
					}
					run.LocalScanType, run.LocalScanReason = LocalScanFull, reason
				}
			} else {
				localSnap, localReport, localErr = scan()
			}
		} else {
			localSnap, localReport, localErr = scan()
		}
		localFull = true
		if localErr != nil {
			cancelScan()
		}
	}

	remoteScanCtx := attachScanProgress(scanCtx)

	if deferUploadOnlyRemoteScan {
		runLocalScan()
		if localErr == nil {
			changedDirs := diffLocalChangedParentDirs(existingLocal, localSnap, baseline)
			switch {
			case len(changedDirs) == 0:
				remoteSnap = filterRemoteIgnored(applyRemoteSizeLimit(existingRemote, sizeFilter), ignore)
				remoteFull = false
				remoteFiltered = true
				remoteReusedUnchanged = true
			case len(changedDirs) <= maxPartialWatchDirs:
				var partialIssues []PathIssue
				remoteSnap, partialIssues, remoteErr = scanRemotePartialDirsWithIssues(remoteScanCtx, backend, caps, ignore, existingRemote, changedDirs, baseline, sizeFilter, spec.NormalizeNFC, recoverSwaps)
				remoteIssues = append(remoteIssues, partialIssues...)
				remoteFull = false
			case spec.ConflictPolicy == ConflictLocalWins:
				remoteSnap = filterRemoteIgnored(applyRemoteSizeLimit(existingRemote, sizeFilter), ignore)
				remoteFull = false
				remoteFiltered = true
				remoteReusedUnchanged = true
			default:
				allowMissingRoot := len(baseline) == 0 && len(existingRemote) == 0 && cursor == "" && !spec.Mode.IsDownload()
				var scanIssues []PathIssue
				remoteSnap, nextCursor, remoteFull, scanIssues, remoteErr = scanRemoteWithNFCAndIssues(remoteScanCtx, backend, ignore, existingRemote, cursor, allowMissingRoot, baseline, sizeFilter, spec.NormalizeNFC, !forceFullScan && !needsLogicalSizes, recoverSwaps)
				remoteIssues = append(remoteIssues, scanIssues...)
			}
		}
	} else {
		scanWG.Add(2)
		go func() {
			defer scanWG.Done()
			runLocalScan()
		}()
		go func() {
			defer scanWG.Done()
			if mirror {
				recoverTargetSwaps := retry == nil && spec.Mode == ModeMirrorUpload && !spec.MirrorPending && !spec.RestorePending && !checkingCircuit
				// 非 Delta 网盘的镜像增量：本地监听已知变更时只刷新受影响的远端脏目录
				// （无脏路径则复用缓存）；周期/手动/恢复触发、全量重扫或监听不可靠时仍走全量 BFS 兜底。
				if triggerType == TriggerWatch && !forceFullScan && !caps.SupportsDelta && hasCachedRemote && !pollRemote &&
					dirtyKnown {
					dirtyDirs := collectDirtyRemoteDirs(dirty.Dirs, dirtyPaths, spec.NormalizeNFC)
					switch {
					case len(dirtyDirs) == 0:
						remoteSnap = applyRemoteSizeLimit(existingRemote, sizeFilter)
						remoteFull = false
						remoteReusedUnchanged = true
						return
					case len(dirtyDirs) <= max(maxPartialWatchDirs, dirty.DirLimit):
						var partialIssues []PathIssue
						remoteSnap, partialIssues, remoteErr = scanRemotePartialDirsWithOptions(
							remoteScanCtx, backend, caps, ignore, existingRemote, dirtyDirs, baseline,
							sizeFilter, spec.NormalizeNFC, recoverTargetSwaps, true, spec.Mode == ModeMirrorUpload,
						)
						remoteIssues = append(remoteIssues, partialIssues...)
						remoteFull = false
						if remoteErr != nil {
							cancelScan()
						}
						return
					}
					// 脏目录超过局部刷新上限时落到后续全量 BFS。
				}
				if prefetchedDelta.available {
					if prefetchedDelta.err == nil && !prefetchedDelta.resetRequired {
						merged, needFull := mergeMirrorRemoteDelta(existingRemote, prefetchedDelta.changes, ignore, sizeFilter, spec.NormalizeNFC)
						if !needFull {
							remoteSnap = merged
							nextCursor = prefetchedDelta.nextCursor
							if nextCursor == "" {
								nextCursor = cursor
							}
							remoteFull = false
							return
						}
					}
					// 预取游标过期、重置或需要全量时丢弃旧游标，避免重复请求并重新初始化。
					cursor = ""
				}
				if !forceFullScan && caps.SupportsDelta && cursor != "" {
					remoteSnap, nextCursor, remoteFull, remoteIssues, remoteErr = scanMirrorRemoteDeltaWithIssues(remoteScanCtx, backend, ignore, existingRemote, cursor, baseline, sizeFilter, spec.NormalizeNFC, recoverTargetSwaps, spec.Mode == ModeMirrorUpload)
				} else {
					// 在 BFS 之前初始化游标，保证列举期间发生的远端变更仍能在下一轮回放。
					if caps.SupportsDelta {
						var (
							initCursor    string
							resetRequired bool
						)
						deltaErr := scanRemoteRetry(remoteScanCtx, backend, func() error {
							var derr error
							if initer, ok := backend.(provider.DeltaCursorInitializer); ok {
								initCursor, derr = initer.InitDeltaCursor(remoteScanCtx)
								resetRequired = false
								return derr
							}
							_, initCursor, resetRequired, derr = backend.DeltaList(remoteScanCtx, "")
							return derr
						})
						if deltaErr != nil {
							if errors.Is(deltaErr, provider.ErrAuthExpired) {
								remoteErr = deltaErr
								cancelScan()
								return
							}
							// 非鉴权游标初始化失败降级为无游标，下次运行重新全量。
						} else if !resetRequired {
							nextCursor = initCursor
						}
					}
					remoteSnap, remoteIssues, remoteErr = scanRemoteFullBFS(provider.WithFreshMetadata(remoteScanCtx), backend, caps, ignore, spec.Mode == ModeMirrorUpload,
						baseline, sizeFilter, spec.NormalizeNFC, nil, false, true, recoverTargetSwaps)
					remoteFull = remoteErr == nil
				}
				if remoteErr != nil {
					cancelScan()
				}
				return
			}
			// For watch-triggered upload_only, bidirectional, and download_only runs on
			// non-delta providers, avoid a full remote BFS on every local save by
			// refreshing only the touched parent directories (or reusing the cached
			// remote tree under upload_only+local_wins). pollRemote keeps a due
			// periodic full poll from being shadowed by this partial refresh.
			if triggerType == TriggerWatch && !forceFullScan && !pollRemote && !caps.SupportsDelta &&
				(spec.Mode == ModeUploadOnly || spec.Mode == ModeBidirectional || spec.Mode == ModeDownloadOnly) && hasCachedRemote {
				dirtyDirs := collectDirtyRemoteDirs(dirty.Dirs, dirtyPaths, spec.NormalizeNFC)
				if dirtyKnown && len(dirtyDirs) > 0 && len(dirtyDirs) <= max(maxPartialWatchDirs, dirty.DirLimit) {
					var partialIssues []PathIssue
					remoteSnap, partialIssues, remoteErr = scanRemotePartialDirsWithIssues(remoteScanCtx, backend, caps, ignore, existingRemote, dirtyDirs, baseline, sizeFilter, spec.NormalizeNFC, recoverSwaps)
					remoteIssues = append(remoteIssues, partialIssues...)
					remoteFull = false
					if remoteErr != nil {
						cancelScan()
					}
					return
				}
				if spec.Mode == ModeUploadOnly && spec.ConflictPolicy == ConflictLocalWins {
					remoteSnap = filterRemoteIgnored(applyRemoteSizeLimit(existingRemote, sizeFilter), ignore)
					remoteFull = false
					remoteFiltered = true
					remoteReusedUnchanged = true
					return
				}
			}
			allowMissingRoot := len(baseline) == 0 && len(existingRemote) == 0 && cursor == "" && !spec.Mode.IsDownload()
			var scanIssues []PathIssue
			if prefetchedDelta.available && prefetchedDelta.err == nil && !prefetchedDelta.resetRequired {
				merged, needFull := applyDeltaChanges(existingRemote, prefetchedDelta.changes, ignore, sizeFilter, spec.NormalizeNFC)
				if !needFull {
					remoteSnap = merged
					nextCursor = prefetchedDelta.nextCursor
					if nextCursor == "" {
						nextCursor = cursor
					}
					remoteFull = false
					return
				}
				cursor = ""
			} else if prefetchedDelta.available {
				cursor = ""
			}
			if retry != nil || checkingCircuit {
				remoteSnap, scanIssues, remoteErr = scanRemoteFullBFS(provider.WithFreshMetadata(remoteScanCtx), backend, caps, ignore, allowMissingRoot, baseline, sizeFilter, spec.NormalizeNFC, nil, false, false, false)
				remoteFull = remoteErr == nil
			} else {
				remoteSnap, nextCursor, remoteFull, scanIssues, remoteErr = scanRemoteWithNFCAndIssues(remoteScanCtx, backend, ignore, existingRemote, cursor, allowMissingRoot, baseline, sizeFilter, spec.NormalizeNFC, !forceFullScan && !needsLogicalSizes, recoverSwaps)
			}
			remoteIssues = append(remoteIssues, scanIssues...)
			if remoteErr != nil {
				cancelScan()
			}
		}()
		scanWG.Wait()
	}

	if remoteErr != nil && errors.Is(remoteErr, provider.ErrAuthExpired) {
		s.markAuthExpired(runCtx, tr, spec, remoteErr)
		finishRun(RunStatusFailed, StatusAuthExpired, remoteErr.Error())
		return
	}
	if finishIfCanceled() {
		return
	}
	if localErr != nil && (!errors.Is(localErr, context.Canceled) || remoteErr == nil || errors.Is(remoteErr, context.Canceled)) {
		nextAt := recordBackoff(false, false, 0)
		finishRunWithNext(RunStatusFailed, StatusError, fmt.Sprintf("local scan: %v", localErr), nextAt)
		return
	}
	if remoteErr != nil {
		isRL := errors.Is(remoteErr, provider.ErrRateLimited)
		var pacer *provider.AdaptivePacer
		if pp, ok := backend.(provider.PacerProvider); ok {
			pacer = pp.Pacer()
		}
		nextAt := recordBackoff(false, isRL, rateLimitDelay(pacer, remoteErr))
		finishRunWithNext(RunStatusFailed, StatusError, fmt.Sprintf("remote scan: %v", remoteErr), nextAt)
		return
	}

	// Full scans that bypass the shared snapshot cache still need provenance
	// for tree_local rows. Give all rows from this local scan one stable ID;
	// entries materialized from the cache already carry their snapshot key.
	if !mirror || localFull {
		stampLocalSnapshotIDs(localSnap)
	}

	diffCaps := ProviderCapsFromBackend(caps, spec.CryptEnabled)
	diffCaps.CompressionEnabled = compressionEnabled
	if spec.RemoteDriver == string(provider.DriverBaiduPan) {
		diffCaps.RemoteHashUnreliable = true
	}
	if !mirror && !spec.CryptEnabled && !compressionEnabled {
		var loadPrevLocal func() map[string]LocalEntry
		if hasLocalTreeLoad {
			loadPrevLocal = func() map[string]LocalEntry {
				return existingLocal
			}
		}
		if hashErr := populateCrossSideLocalHashes(runCtx, localRoot, baseline, loadPrevLocal, localSnap, remoteSnap, diffCaps, &localReport); hashErr != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("local content hash: %v", hashErr))
			return
		}
	}

	if err := setStatus(StatusDiffing); err != nil {
		if !finishIfCanceled() {
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("record diffing status: %v", err))
		}
		return
	}
	s.progress.SetScanProgress(TaskScanProgress{
		TaskID:  spec.ID,
		Phase:   "diffing",
		Message: fmt.Sprintf("正在比对变更（本地 %d 项，云端 %d 项）", len(localSnap), len(remoteSnap)),
		Items:   len(localSnap) + len(remoteSnap),
	})

	// Path compatibility precheck: validate every path that this round may
	// write to the remote before computing actions. Incompatible entries are
	// marked Skipped, which ComputeDiff treats as deferred (no upload/mkdir/
	// move and, critically, no baseline deletion propagation).
	precheckDriver := provider.DriverType(spec.RemoteDriver)
	precheckEnabled := precheckDriver.Valid() && !spec.Mode.IsDownload()
	pathPrecheckReport := PathPrecheckReport{Applicable: false, Items: []PathPrecheckIssue{}}
	if precheckDriver.Valid() {
		pathPrecheckReport = NewPathPrecheckReport(precheckDriver)
	}
	if precheckEnabled {
		pathPrecheckReport = applyPathPrecheck(precheckDriver, spec.RemotePath, localSnap)
		if pathPrecheckReport.IncompatibleCount > 0 {
			s.recordPathPrecheckIssues(runCtx, spec, run.ID, pathPrecheckReport)
		}
	}

	diffOpts := DiffOptions{
		Mode: spec.Mode, ConflictPolicy: spec.ConflictPolicy, DeletePolicy: spec.DeletePolicy,
		Caps: diffCaps, MassDeleteMinCount: spec.MassDeleteMinCount,
		DirDeleteMinCount:      spec.DirDeleteMinCount,
		StrictHashVerification: spec.StrictHashVerification,
		MassDeleteThreshold:    spec.MassDeleteThreshold, Now: time.Now().UTC(),
		DisableDeleteGuards:  spec.DeleteGuardDisabled,
		Quarantine:           quarantineRoots(remoteIssues),
		SnapshotsPreFiltered: true,
		BaselinePreFiltered:  true,
	}
	if approved != nil {
		diffOpts.Now = approved.diffAt
	}
	var diffRes DiffResult
	// Cached remote subtrees and partial scans can reintroduce paths that the
	// current rules ignore. Filter the final snapshots unconditionally before
	// asking ComputeDiff to reuse them without its own filtering copies.
	if mirror {
		if localReport.PermissionDeniedCount > 0 || len(remoteIssues) > 0 || (!localFull && dirty.Overflow) {
			s.recordPathIssueConflicts(runCtx, spec.ID, run.ID, remoteIssues)
			summary := joinSummaryParts(formatPermissionDeniedSummary(localReport), formatPathIssueSummary(remoteIssues))
			finishRun(RunStatusFailed, StatusError, joinSummaryParts("镜像同步需要完整、可读的两端目录", summary))
			return
		}
		diffOpts.Ignore = ignore
		diffOpts.MirrorPending = spec.MirrorPending || spec.RestorePending || checkingCircuit
		executor.refreshBandwidth(runCtx)
		taskDown := NewBandwidthLimiter(spec.BandwidthDownKBps)
		var skipUnchanged func(string, LocalEntry, RemoteEntry) bool
		if !localFull || !remoteFull {
			skipUnchanged = func(rel string, loc LocalEntry, rem RemoteEntry) bool {
				base, hasBase := baseline[rel]
				return mirrorPairUnchangedSinceBaseline(base, hasBase, loc, rem, diffCaps)
			}
		}
		diffOpts.MirrorVerifiedFiles, err = verifyMirrorFilesScoped(runCtx, localRoot, backend, baseline, localSnap, remoteSnap, diffCaps,
			taskDown, executor.globalDownLimiter, skipUnchanged)
		if err == nil {
			diffRes = ComputeDiff(baseline, localSnap, remoteSnap, diffOpts)
			if diffRes.CircuitOpen || approved != nil {
				err = fingerprintMirrorPlan(runCtx, backend, diffRes.Actions, remoteSnap, taskDown, executor.globalDownLimiter)
			}
		}
		if err != nil {
			if errors.Is(err, provider.ErrAuthExpired) {
				s.markAuthExpired(runCtx, tr, spec, err)
				finishRun(RunStatusFailed, StatusAuthExpired, err.Error())
			} else if !finishIfCanceled() {
				isRL := errors.Is(err, provider.ErrRateLimited)
				nextAt := recordBackoff(false, isRL, provider.RateLimitRetryAfter(err))
				finishRunWithNext(RunStatusFailed, StatusError, err.Error(), nextAt)
			}
			return
		}
	} else {
		if !localFiltered {
			localSnap = filterLocalIgnored(localSnap, ignore)
		}
		if !remoteFiltered {
			remoteSnap = filterRemoteIgnored(remoteSnap, ignore)
		}
		filterBaselineIgnored(baseline, ignore)
		diffRes = ComputeDiff(baseline, localSnap, remoteSnap, diffOpts)
	}
	if diffRes.CircuitOpen && (!remoteFull || !localFull) {
		localRescanned := !localFull
		if !localFull {
			run.LocalScanType, run.LocalScanReason = LocalScanFull, "删除计划触发防误删保护，需要全量复核"
			localSnap, localReport, localErr = scanLocalRootWithNFC(runCtx, localRoot, ignore, baseline, caps.PreferredHash, sizeFilter, spec.NormalizeNFC)
			if localErr != nil {
				if finishIfCanceled() {
					return
				}
				finishRun(RunStatusFailed, StatusError, fmt.Sprintf("verify local deletion plan: %v", localErr))
				return
			}
			stampLocalSnapshotIDs(localSnap)
			localFull = true
			localReusedUnchanged = false
		}
		if !remoteFull {
			var scanIssues []PathIssue
			remoteSnap, nextCursor, remoteFull, scanIssues, remoteErr = scanRemoteWithNFCAndIssues(provider.WithFreshMetadata(attachScanProgress(runCtx)), backend, ignore, existingRemote, "", false, baseline, sizeFilter, spec.NormalizeNFC, false, false)
			remoteIssues = scanIssues
			if remoteErr != nil {
				if finishIfCanceled() {
					return
				}
				finishRun(RunStatusFailed, StatusError, fmt.Sprintf("verify remote deletion plan: %v", remoteErr))
				return
			}
			remoteReusedUnchanged = false
		}
		if !mirror && !spec.CryptEnabled && !compressionEnabled {
			var loadPrevLocal func() map[string]LocalEntry
			if hasLocalTreeLoad {
				loadPrevLocal = func() map[string]LocalEntry {
					return existingLocal
				}
			}
			if hashErr := populateCrossSideLocalHashes(runCtx, localRoot, baseline, loadPrevLocal, localSnap, remoteSnap, diffCaps, &localReport); hashErr != nil {
				if finishIfCanceled() {
					return
				}
				finishRun(RunStatusFailed, StatusError, fmt.Sprintf("local content hash: %v", hashErr))
				return
			}
		}
		// The circuit-verification rescan may replace localSnap; re-apply the
		// precheck so skipped paths stay deferred and never look like deletions.
		if precheckEnabled && localRescanned {
			pathPrecheckReport = applyPathPrecheck(precheckDriver, spec.RemotePath, localSnap)
			if pathPrecheckReport.IncompatibleCount > 0 {
				s.recordPathPrecheckIssues(runCtx, spec, run.ID, pathPrecheckReport)
			}
		}
		diffOpts.Quarantine = quarantineRoots(remoteIssues)
		if mirror {
			// Circuit verification must re-check every candidate file, not reuse
			// the partial pass's hash-skip map.
			taskDown := NewBandwidthLimiter(spec.BandwidthDownKBps)
			executor.refreshBandwidth(runCtx)
			diffOpts.MirrorVerifiedFiles, err = verifyMirrorFiles(runCtx, localRoot, backend, baseline, localSnap, remoteSnap, diffCaps, taskDown, executor.globalDownLimiter)
			if err != nil {
				if !finishIfCanceled() {
					finishRun(RunStatusFailed, StatusError, fmt.Sprintf("verify mirror files: %v", err))
				}
				return
			}
		}
		diffRes = ComputeDiff(baseline, localSnap, remoteSnap, diffOpts)
	}
	if !spec.DeleteGuardDisabled && spec.LocalRootIno == 0 && len(localSnap) == 0 && diffRes.RemoteDeleteCount > 0 {
		diffRes.CircuitOpen = true
		diffRes.CircuitReason = "当前本地目录为空，尚未验证它是原同步目录，请确认远端删除计划"
	}
	diffRes.Conflicts = append(diffRes.Conflicts, pathIssueConflicts(remoteIssues)...)
	// Until the first clean full sync, require confirmation for any deletion on imported tasks.
	if !spec.DeleteGuardDisabled && spec.RestorePending && !diffRes.CircuitOpen {
		if n := countDeleteActions(diffRes.Actions); n > 0 {
			diffRes.CircuitOpen = true
			diffRes.CircuitReason = fmt.Sprintf("该任务从配置备份导入，首次全量扫描计划删除 %d 个条目，请确认删除计划后再执行", n)
		}
	}
	if !spec.DeleteGuardDisabled && checkingCircuit && !diffRes.CircuitOpen && countDeleteActions(diffRes.Actions) > 0 {
		diffRes.CircuitOpen = true
		diffRes.CircuitReason = "复核后的计划仍包含删除，请核对并重新批准"
	}
	run.FilesScanned = len(localSnap) + len(remoteSnap)
	if retry != nil {
		if diffRes.CircuitOpen || len(remoteIssues) > 0 || localReport.PermissionDeniedCount > 0 {
			finishRun(RunStatusFailed, StatusError, joinSummaryParts("当前扫描有待确认的操作或不完整，请检查后再重试", diffRes.CircuitReason))
			return
		}
		diffRes = selectFileRetries(diffRes, retry, diffCaps.CaseInsensitive)
		if len(diffRes.Actions) == 0 {
			finishRun(RunStatusFailed, StatusError, "所选文件已同步、已变化、已排除或涉及冲突，请查询文件状态")
			return
		}
		if err := setStatus(StatusRunning); err != nil {
			if !finishIfCanceled() {
				finishRun(RunStatusFailed, StatusError, err.Error())
			}
			return
		}
		s.progress.ClearScanProgress(spec.ID)
		if err := verifyOpenedLocalRoot(localRoot); err != nil {
			finishRun(RunStatusFailed, StatusError, err.Error())
			return
		}
		// The next scheduled run can refresh local metadata without reusing
		// watch state from before this targeted transfer.
		s.mu.Lock()
		tr.localWatchSynced = false
		s.mu.Unlock()
		out := executor.executeWithOutcome(runCtx, spec, localRoot, &run, backend, diffRes, localSnap, remoteSnap, baseline)
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		if out.localMutated {
			if err := s.persistLocalTreeDirty(persistCtx, spec.ID, localSnap, out.localDirtyPaths); err != nil {
				slog.Warn("could not persist retried local paths", "task_id", spec.ID, "error", err)
			}
		}
		if out.remoteMutated {
			if err := s.persistRemoteTreeDirty(persistCtx, spec.ID, remoteSnap, out.remoteDirtyPaths); err != nil {
				slog.Warn("could not persist retried remote paths", "task_id", spec.ID, "error", err)
			}
		}
		cancelPersist()
		if finishIfCanceled() {
			return
		}
		if out.authExpired {
			s.mu.Lock()
			tr.authExpired = true
			s.mu.Unlock()
			msg := run.ErrorSummary
			if msg == "" {
				msg = "provider authentication expired"
				if out.err != nil {
					msg = out.err.Error()
				}
			}
			finishRun(RunStatusFailed, StatusAuthExpired, msg)
			return
		}
		if out.err != nil || run.FailedCnt > 0 {
			if out.err != nil && run.ErrorSummary == "" {
				run.ErrorSummary = out.err.Error()
			}
			status := RunStatusFailed
			if run.UploadedCnt+run.DownloadedCnt > 0 {
				status = RunStatusPartial
			}
			finishRun(status, StatusError, run.ErrorSummary)
			return
		}
		if run.UploadedCnt+run.DownloadedCnt < len(retry) {
			finishRun(RunStatusPartial, StatusIdle, "部分选定文件已同步、已变化、已排除或涉及冲突")
		} else {
			finishRun(RunStatusSuccess, StatusIdle, "")
		}
		return
	}

	skipPersistLocal := hasPrevLocalForSkip(hasLocalTreeLoad, localReusedUnchanged, remoteReusedUnchanged, mirror || spec.CryptEnabled || compressionEnabled, existingLocal, localSnap)
	if !skipPersistLocal {
		if err := s.persistLocalTreeDiff(runCtx, spec.ID, existingLocal, localSnap, hasLocalTreeLoad); err != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("persist local tree: %v", err))
			return
		}
	}
	skipPersistRemote := remoteReusedUnchanged && len(remoteSnap) == len(existingRemote)
	if !skipPersistRemote {
		if err := s.persistRemoteTreeDiff(runCtx, spec.ID, existingRemote, remoteSnap); err != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("persist remote tree: %v", err))
			return
		}
	}
	// The persisted trees now include the changes from this drain.
	dirtyOverflow := dirty.Overflow
	dirty = DirtySnapshot{}
	// The previous snapshots are no longer needed once the new trees are
	// persisted. Release them before the executor starts so their maps can be
	// collected while transfers run.
	existingLocal = nil
	existingRemote = nil
	if localFull || (mirror && hasLocalTreeLoad) {
		stillComplete, epochNow := false, uint64(0)
		if watchComplete && w != nil {
			stillComplete, epochNow = w.TaskWatchState(spec.ID)
		}
		s.mu.Lock()
		if watchComplete && stillComplete && epochNow == watchEpoch && (localFull || (!dirtyOverflow && tr.localWatchEpoch == watchEpoch && tr.localWatchSynced)) {
			tr.localWatchSynced = true
			tr.localWatchEpoch = watchEpoch
		} else {
			tr.localWatchSynced = false
		}
		s.mu.Unlock()
	}
	cleanFullScan := localFull && remoteFull && localReport.PermissionDeniedCount == 0 && len(remoteIssues) == 0
	if remoteFull || deferUploadOnlyRemoteScan {
		scanFinished := time.Now()
		s.mu.Lock()
		tr.lastPollAttemptAt = time.Time{}
		if remoteFull {
			tr.lastPollAt = scanFinished
			tr.hasCompletedFull = true
		} else {
			tr.lastLocalPollAt = scanFinished
		}
		s.mu.Unlock()
	}
	var digest string
	if diffRes.CircuitOpen || approved != nil {
		digest = deletionPlanDigest(spec, rootDev, rootIno, diffRes.Actions, localSnap, remoteSnap)
	}
	if (approved != nil && (approved.digest != digest || !approved.valid())) || (approved == nil && diffRes.CircuitOpen) {
		plan, planErr := buildDeletePlan(runCtx, ulid.Make().String(), diffRes.Actions, localSnap, remoteSnap, nil)
		if planErr != nil {
			s.mu.Lock()
			tr.circuitOpen = true
			tr.clearDeletePlan()
			s.mu.Unlock()
			finishRun(RunStatusCircuitOpen, StatusCircuitOpen, fmt.Sprintf("生成审批清单失败，请重新检查：%v", planErr))
			return
		}
		plan.digest = digest
		plan.diffAt = diffOpts.Now
		if approved != nil {
			diffRes.CircuitReason = fmt.Sprintf("删除计划已变化，请重新确认（本地 %d 个文件，远端 %d 个文件）", diffRes.LocalDeleteCount, diffRes.RemoteDeleteCount)
		}
		if mirror {
			plan.mirror = summarizeMirrorPlan(diffRes.Actions)
			if approved != nil {
				diffRes.CircuitReason = "镜像执行计划已变化，请核对并重新确认"
			}
		}
		s.mu.Lock()
		tr.circuitOpen = true
		tr.clearDeletePlan()
		if !s.stopped {
			tr.deletePlan = plan
			s.expirePlan(spec.ID, plan, false)
		} else {
			plan.close()
		}
		s.mu.Unlock()
		s.recordPathIssueConflicts(runCtx, spec.ID, run.ID, remoteIssues)

		if s.events != nil {
			s.events.Broadcast("system.alert", map[string]any{
				"level":               "error",
				"code":                "MASS_DELETE_CIRCUIT_OPEN",
				"task_id":             spec.ID,
				"local_path":          spec.LocalPath,
				"reason":              diffRes.CircuitReason,
				"local_delete_count":  diffRes.LocalDeleteCount,
				"remote_delete_count": diffRes.RemoteDeleteCount,
				"baseline_file_count": diffRes.BaselineFileCount,
				"plan_id":             plan.id,
			})
		}
		finishRun(RunStatusCircuitOpen, StatusCircuitOpen, diffRes.CircuitReason)
		return
	}
	if err := verifyOpenedLocalRoot(localRoot); err != nil {
		finishRun(RunStatusFailed, StatusError, err.Error())
		return
	}
	if roots, ok := s.store.(LocalRootStore); ok && rootIno != 0 && (spec.LocalRootIno == 0 || (spec.LocalRootFsid == 0 && rootID.Fsid != 0)) {
		if err := roots.BindTaskLocalRoot(runCtx, spec.ID, rootDev, rootIno, rootID.Fsid); err != nil {
			if !finishIfCanceled() {
				finishRun(RunStatusFailed, StatusError, fmt.Sprintf("bind local sync root: %v", err))
			}
			return
		}
	}
	// Preserve the incremental delta cursor across our own remote writes: we apply
	// committed remote mutations directly back into tree_remote after execution so
	// OneDrive/GDrive stay on incremental Delta instead of falling back to full BFS.
	if nextCursor != spec.RemoteCursor {
		if err := s.store.UpdateTaskCursor(runCtx, spec.ID, nextCursor); err != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("persist remote cursor: %v", err))
			return
		}
		s.mu.Lock()
		tr.spec.RemoteCursor = nextCursor
		s.mu.Unlock()
	}

	// Stage 3: Executing 5-phase actions
	if err := setStatus(StatusRunning); err != nil {
		if !finishIfCanceled() {
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("record running status: %v", err))
		}
		return
	}
	s.progress.ClearScanProgress(spec.ID)
	s.mu.Lock()
	tr.circuitOpen = false
	tr.clearDeletePlan()
	s.mu.Unlock()
	diffRes.CircuitOpen = false

	execRes := executor.executeWithOutcome(runCtx, spec, localRoot, &run, backend, diffRes, localSnap, remoteSnap, baseline)
	if execRes.localMutated {
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		if err := s.persistLocalTreeDirty(persistCtx, spec.ID, localSnap, execRes.localDirtyPaths); err != nil {
			slog.Warn("could not persist post-execution local tree", "task_id", spec.ID, "error", err)
			s.mu.Lock()
			tr.localWatchSynced = false
			s.mu.Unlock()
		}
		cancelPersist()
	}
	if execRes.remoteMutated {
		persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(runCtx), baselineCommitTimeout)
		if err := s.persistRemoteTreeDirty(persistCtx, spec.ID, remoteSnap, execRes.remoteDirtyPaths); err != nil {
			slog.Warn("could not persist post-execution remote tree", "task_id", spec.ID, "error", err)
			// Fall back to full rescan next pass if cached remote tree could not be updated.
			if nextCursor != "" {
				_ = s.store.UpdateTaskCursor(persistCtx, spec.ID, "")
				s.mu.Lock()
				tr.spec.RemoteCursor = ""
				s.mu.Unlock()
			}
		}
		cancelPersist()
	}
	baseline = nil
	localSnap = nil
	remoteSnap = nil
	mirrorConflicts := mirror && len(diffRes.Conflicts) > 0
	diffRes = DiffResult{}
	if execRes.authExpired {
		s.mu.Lock()
		tr.authExpired = true
		s.mu.Unlock()
		msg := "provider authentication expired"
		if execRes.err != nil {
			msg = execRes.err.Error()
		}
		finishRun(RunStatusFailed, StatusAuthExpired, msg)
		return
	}
	if s.isTaskPaused(tr) {
		finishRun(RunStatusCancelled, StatusPaused, "")
		return
	}
	if runCtx.Err() != nil {
		finishRun(RunStatusCancelled, StatusIdle, "")
		return
	}

	permSummary := formatPermissionDeniedSummary(localReport)
	precheckSummary := FormatPathPrecheckSummary(pathPrecheckReport)
	if localReport.PermissionDeniedCount > 0 {
		slog.Warn("local scan skipped permission-denied paths",
			"task_id", spec.ID,
			"run_id", run.ID,
			"count", localReport.PermissionDeniedCount,
			"samples", localReport.PermissionDeniedPaths,
		)
	}
	issueSummary := formatPathIssueSummary(remoteIssues)
	if len(remoteIssues) > 0 {
		slog.Warn("remote scan quarantined ambiguous paths",
			"task_id", spec.ID,
			"run_id", run.ID,
			"count", len(remoteIssues),
			"paths", pathIssueDisplayPaths(remoteIssues),
		)
	}
	if pathPrecheckReport.IncompatibleCount > 0 {
		slog.Warn("path precheck skipped remote-incompatible paths",
			"task_id", spec.ID,
			"run_id", run.ID,
			"driver", pathPrecheckReport.Driver,
			"count", pathPrecheckReport.IncompatibleCount,
		)
	}

	if execRes.err != nil || run.FailedCnt > 0 {
		errSummary := run.ErrorSummary
		if errSummary == "" && execRes.err != nil {
			errSummary = execRes.err.Error()
		}
		errSummary = joinSummaryParts(errSummary, permSummary, issueSummary, precheckSummary)
		if errSummary != "" {
			run.ErrorSummary = errSummary
		}
		succeeded := run.UploadedCnt + run.DownloadedCnt + run.MovedCnt + run.DeletedCnt
		if succeeded > 0 {
			nextAt := recordBackoff(true, execRes.rateLimited, execRes.retryAfter)
			taskStatus := StatusIdle
			if IsInsufficientSpace(execRes.err) {
				taskStatus = StatusError
			}
			finishRunWithNext(RunStatusPartial, taskStatus, errSummary, nextAt)
		} else {
			nextAt := recordBackoff(false, execRes.rateLimited, execRes.retryAfter)
			// The persisted trees already absorbed this run's dirty paths, so nothing
			// else (e.g. a complete upload_only watch) would replay the failed actions.
			s.mu.Lock()
			tr.partialRetryPending = true
			s.mu.Unlock()
			finishRunWithNext(RunStatusFailed, StatusError, errSummary, nextAt)
		}
		return
	}

	s.mu.Lock()
	tr.consecutiveFailures = 0
	tr.retryAfter = time.Time{}
	if retry == nil {
		tr.partialRetryPending = false
	}
	if cleanFullScan && retry == nil {
		completedAt := time.Now()
		tr.lastFullAt = completedAt
		tr.lastFullAttemptAt = time.Time{}
		tr.scopeRescanPending = false
		if flags.hadConflictScan {
			tr.conflictScanPending = false
		}
		if flags.hadVerification {
			tr.verificationPending = false
		}
		s.mu.Unlock()
		if fr, ok := s.store.(FullRescanStore); ok {
			if err := fr.UpdateTaskLastFullScanAt(runCtx, spec.ID, completedAt.Unix()); err != nil {
				slog.Warn("could not persist task last_full_scan_at", "task_id", spec.ID, "error", err)
			}
		}
	} else {
		s.mu.Unlock()
	}
	if localReport.PermissionDeniedCount > 0 || len(remoteIssues) > 0 || pathPrecheckReport.IncompatibleCount > 0 {
		summary := joinSummaryParts(permSummary, issueSummary, precheckSummary)
		run.ErrorSummary = summary
		finishRun(RunStatusPartial, StatusIdle, summary)
		return
	}
	if mirrorConflicts {
		finishRun(RunStatusPartial, StatusIdle, "部分镜像路径存在同名冲突，已保留这些路径")
		return
	}
	if mirror && spec.MirrorPending {
		if ms, ok := s.store.(MirrorPendingStore); ok {
			if err := ms.ClearTaskMirrorPending(runCtx, spec.ID); err != nil {
				slog.Warn("could not clear task mirror_pending", "task_id", spec.ID, "error", err)
			}
		}
	}
	if spec.RestorePending && localFull && remoteFull {
		if rs, ok := s.store.(RestorePendingStore); ok {
			if err := rs.ClearTaskRestorePending(runCtx, spec.ID); err != nil {
				slog.Warn("could not clear task restore_pending", "task_id", spec.ID, "error", err)
			}
		}
	}
	snapshotReady := committedSnapshotValid != nil && !committedFromPersisted &&
		committedSnapshotValid(committedSnapshotSeq)
	finishRun(RunStatusSuccess, StatusIdle, "")
	if snapshotReady && s.localSnapshots != nil {
		rootPath := localRoot.Name()
		validRootSequence := func(seq uint64) bool {
			current, ok := w.RootSequence(rootPath)
			return ok && current == seq
		}
		s.localSnapshots.persistSnapshotByKey(runCtx, committedSnapshotKey, time.Now(), validRootSequence)
	}
}

// acquireGlobalRunSlot waits for one of the process-wide sync run slots. The
// slot is held for the whole run because the executor still references the
// local/remote/baseline trees while applying actions.
func (s *Scheduler) acquireGlobalRunSlot(ctx context.Context) (func(), error) {
	if s.globalRunSem == nil {
		return func() {}, nil
	}
	select {
	case s.globalRunSem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-s.globalRunSem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) recordPathPrecheckIssues(ctx context.Context, spec TaskSpec, runID string, report PathPrecheckReport) {
	if report.IncompatibleCount == 0 {
		return
	}
	createdAt := time.Now().Unix()
	logStore, hasLogStore := s.store.(PathPrecheckLogStore)
	failures := 0
	for _, issue := range report.Items {
		entry := TransferLogEntry{
			TaskID:     spec.ID,
			RunID:      runID,
			ActionType: "path_precheck",
			RelPath:    issue.RelPath,
			Status:     "skipped",
			ErrorMsg:   issue.Reason,
			CreatedAt:  createdAt,
		}
		var err error
		if hasLogStore {
			err = logStore.AppendTransferLog(ctx, entry)
		} else {
			err = s.store.CommitFileBaseline(ctx, spec.ID, nil, "", entry)
		}
		if err != nil {
			failures++
		}
	}
	if failures > 0 {
		slog.Warn("could not persist all path precheck skip records",
			"task_id", spec.ID, "run_id", runID, "failed", failures, "total", report.IncompatibleCount)
	}
	if s.events != nil {
		items := report.Items
		const maxBroadcastItems = 50
		if len(items) > maxBroadcastItems {
			items = items[:maxBroadcastItems]
		}
		s.events.Broadcast("path.precheck", map[string]any{
			"task_id":            spec.ID,
			"run_id":             runID,
			"driver":             report.Driver,
			"driver_name":        report.DriverName,
			"incompatible_count": report.IncompatibleCount,
			"items":              items,
		})
	}
}

// countDeleteActions returns how many planned actions remove a local or remote entry.
func countDeleteActions(actions []Action) int {
	n := 0
	for _, a := range actions {
		switch a.Type {
		case ActionDeleteLocal, ActionTrashLocal, ActionDeleteRemote:
			n++
		}
	}
	return n
}

func (s *Scheduler) persistActiveStatus(ctx context.Context, tr *taskRuntime, taskID, status, lastErr string, run *RunRecord) error {
	tr.statusMu.Lock()
	defer tr.statusMu.Unlock()
	if s.isTaskPaused(tr) {
		return context.Canceled
	}
	if err := s.store.UpdateTaskStatus(ctx, taskID, status, lastErr); err != nil {
		return err
	}
	s.broadcastTaskState(taskID, status, lastErr, run)
	return nil
}

func (s *Scheduler) persistRunFinalization(ctx context.Context, tr *taskRuntime) error {
	tr.statusMu.Lock()
	defer tr.statusMu.Unlock()

	s.mu.Lock()
	pending := tr.finalization
	if pending == nil {
		s.mu.Unlock()
		return nil
	}
	status, lastErr := pending.taskStatus, pending.taskError
	if tr.paused {
		status, lastErr = StatusPaused, ""
	} else if tr.circuitOpen && (status == StatusIdle || status == StatusError) {
		status = StatusCircuitOpen
	}
	s.mu.Unlock()

	updated, err := s.store.FinalizeRun(ctx, pending.run, status, lastErr, pending.nextSyncAt)
	if err != nil {
		return err
	}
	if updated {
		s.broadcastTaskState(pending.run.TaskID, status, lastErr, &pending.run)
	}
	s.mu.Lock()
	tr.lastDeltaAt = pending.finishedAt
	tr.finalization = nil
	if !tr.running {
		close(tr.idleCh)
		tr.idleCh = nil
	}
	s.mu.Unlock()
	return nil
}

func (s *Scheduler) isTaskPaused(tr *taskRuntime) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return tr.paused
}

func (s *Scheduler) markAuthExpired(ctx context.Context, tr *taskRuntime, spec TaskSpec, err error) bool {
	s.mu.Lock()
	tr.authExpired = true
	s.mu.Unlock()

	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), baselineCommitTimeout)
	defer cancel()
	if writeErr := s.store.MarkRemoteAuthExpired(statusCtx, spec.RemoteID, err.Error()); writeErr != nil {
		slog.Warn("could not save remote auth status", "remote_id", spec.RemoteID, "error", writeErr)
		return false
	}
	if s.events != nil {
		s.events.Broadcast("remote.alert", map[string]any{
			"remote_id": spec.RemoteID,
			"task_id":   spec.ID,
			"status":    StatusAuthExpired,
			"error":     err.Error(),
		})
	}
	return true
}

func formatScanProgressMessage(p provider.ScanProgress) string {
	switch p.Stage {
	case "delta_init":
		if p.Pages > 0 {
			return fmt.Sprintf("正在初始化云端增量游标（第 %d 页，已扫描 %d 项）", p.Pages, p.Items)
		}
		return "正在初始化云端增量游标…"
	case "delta_sync":
		if p.Pages > 0 {
			return fmt.Sprintf("正在拉取云端增量变更（第 %d 页，已扫描 %d 项）", p.Pages, p.Items)
		}
		return "正在拉取云端增量变更…"
	case "remote_bfs":
		if p.Dirs > 0 || p.Items > 0 {
			return fmt.Sprintf("正在扫描云端目录（已扫描 %d 个目录，%d 项）", p.Dirs, p.Items)
		}
		return "正在扫描云端目录…"
	default:
		return "正在扫描本地与云端目录…"
	}
}

func (s *Scheduler) broadcastTaskState(taskID, status, lastErr string, run *RunRecord) {
	if s.events == nil {
		return
	}
	payload := map[string]any{
		"task_id":    taskID,
		"status":     status,
		"last_error": lastErr,
	}
	if run != nil {
		payload["run_id"] = run.ID
		payload["files_scanned"] = run.FilesScanned
		payload["uploaded_cnt"] = run.UploadedCnt
		payload["downloaded_cnt"] = run.DownloadedCnt
		payload["moved_cnt"] = run.MovedCnt
		payload["deleted_cnt"] = run.DeletedCnt
		payload["conflict_cnt"] = run.ConflictCnt
		payload["failed_cnt"] = run.FailedCnt
		payload["bytes_up"] = run.BytesUp
		payload["bytes_down"] = run.BytesDown
		if run.LocalScanType != "" {
			payload["local_scan_type"] = run.LocalScanType
			payload["local_scan_reason"] = run.LocalScanReason
		}
	}
	s.events.Broadcast("task.state", payload)
}

func buildTaskIgnoreMatcher(userRules []string) *IgnoreMatcher {
	defaults := DefaultIgnoreRules()
	combined := make([]string, 0, len(defaults)+len(userRules))
	combined = append(combined, defaults...)
	combined = append(combined, userRules...)
	return NewIgnoreMatcher(combined)
}

// filterLocalIgnored removes paths that are no longer covered by the task's
// current ignore rules. It mutates and returns the map, which is always a
// private clone produced by applyLocalSizeLimit.
func filterLocalIgnored(entries map[string]LocalEntry, ignore *IgnoreMatcher) map[string]LocalEntry {
	if ignore.Empty() {
		return entries
	}
	for p, e := range entries {
		if ignore.Match(p, e.EntryType == EntryDir) {
			delete(entries, p)
		}
	}
	return entries
}

// filterRemoteIgnored is the remote-side counterpart of filterLocalIgnored.
func filterRemoteIgnored(entries map[string]RemoteEntry, ignore *IgnoreMatcher) map[string]RemoteEntry {
	if ignore.Empty() {
		return entries
	}
	for p, e := range entries {
		if ignore.Match(p, e.EntryType == EntryDir) {
			delete(entries, p)
		}
	}
	return entries
}

// filterBaselineIgnored removes entries that the current task rules ignore.
// The baseline map is loaded per run and is not shared with other tasks.
func filterBaselineIgnored(entries map[string]BaselineEntry, ignore *IgnoreMatcher) {
	if ignore.Empty() {
		return
	}
	for p, e := range entries {
		if ignore.Match(p, e.EntryType == EntryDir) {
			delete(entries, p)
		}
	}
}

func stampLocalSnapshotIDs(entries map[string]LocalEntry) {
	if len(entries) == 0 {
		return
	}
	scanID := ""
	for rel, entry := range entries {
		if entry.SnapshotID != "" {
			continue
		}
		if scanID == "" {
			scanID = ulid.Make().String()
		}
		entry.SnapshotID = scanID
		entries[rel] = entry
	}
}

// collectDirtyRemoteDirs lists the remote directories whose direct children may
// differ after the given local changes: parents of changed paths, merged dirty
// dirs, and the parents of recursively changed dirs.
func collectDirtyRemoteDirs(dirs []DirtyDir, dirtyPaths []string, normalizeNFC bool) []string {
	if len(dirs) == 0 {
		return collectDirtyParentDirs(dirtyPaths, normalizeNFC)
	}
	seen := make(map[string]struct{}, len(dirs)*2)
	out := make([]string, 0, len(dirs)*2)
	add := func(p string) {
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, d := range dirs {
		norm := NormalizeRelPathNFC(NormalizeRelPath(d.RelPath), normalizeNFC)
		if d.Recursive {
			add(ParentPath(norm))
		}
		add(norm)
	}
	return out
}

func collectDirtyParentDirs(dirtyPaths []string, normalizeNFC bool) []string {
	if len(dirtyPaths) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(dirtyPaths))
	dirs := make([]string, 0, len(dirtyPaths))
	for _, p := range dirtyPaths {
		norm := NormalizeRelPathNFC(NormalizeRelPath(p), normalizeNFC)
		parent := ParentPath(norm)
		if _, ok := seen[parent]; !ok {
			seen[parent] = struct{}{}
			dirs = append(dirs, parent)
		}
	}
	return dirs
}

func localPersistedEqual(a, b LocalEntry) bool {
	return a.RawRelPath == b.RawRelPath &&
		a.EntryType == b.EntryType &&
		a.Size == b.Size &&
		a.ModTimeNs == b.ModTimeNs &&
		a.Dev == b.Dev &&
		a.Ino == b.Ino &&
		a.HashAlgo == b.HashAlgo &&
		a.Hash == b.Hash &&
		a.Skipped == b.Skipped
	// SnapshotID is provenance for the last persisted scan, not file content.
	// Treating an ID-only change as a row update would rewrite the whole tree
	// after every full scan.
}

func remotePersistedEqual(a, b RemoteEntry) bool {
	return a.RawRelPath == b.RawRelPath &&
		a.EntryType == b.EntryType &&
		a.RemoteID == b.RemoteID &&
		a.RemoteParentID == b.RemoteParentID &&
		a.Size == b.Size &&
		a.ModTimeNs == b.ModTimeNs &&
		a.HashAlgo == b.HashAlgo &&
		a.Hash == b.Hash &&
		a.ETag == b.ETag &&
		a.Skipped == b.Skipped
}

func diffLocalChangedParentDirs(prev, next map[string]LocalEntry, baseline map[string]BaselineEntry) []string {
	seen := make(map[string]struct{})
	dirs := make([]string, 0)
	addParent := func(rel string) {
		parent := ParentPath(NormalizeRelPath(rel))
		if _, ok := seen[parent]; !ok {
			seen[parent] = struct{}{}
			dirs = append(dirs, parent)
		}
	}
	for p, ne := range next {
		pe, ok := prev[p]
		if !ok || !localPersistedEqual(pe, ne) {
			addParent(p)
			continue
		}
		if baseline != nil {
			if _, hasBase := baseline[p]; !hasBase && !ne.Skipped {
				addParent(p)
			}
		}
	}
	for p := range prev {
		if _, ok := next[p]; !ok {
			addParent(p)
		}
	}
	return dirs
}

func hasPrevLocalForSkip(hasLocalTreeLoad, localReusedUnchanged, remoteReusedUnchanged, skipCrossSide bool, prev, next map[string]LocalEntry) bool {
	if !hasLocalTreeLoad || !localReusedUnchanged || len(prev) != len(next) {
		return false
	}
	return remoteReusedUnchanged || skipCrossSide
}

func (s *Scheduler) persistLocalTreeDiff(ctx context.Context, taskID string, prev, next map[string]LocalEntry, hasPrev bool) error {
	if hasPrev {
		if deltaStore, ok := s.store.(TreeDeltaStore); ok {
			upserts := make([]LocalEntry, 0)
			deletes := make([]string, 0)
			for p, ne := range next {
				if pe, existed := prev[p]; !existed || !localPersistedEqual(pe, ne) {
					upserts = append(upserts, ne)
				}
			}
			for p := range prev {
				if _, exists := next[p]; !exists {
					deletes = append(deletes, p)
				}
			}
			if len(upserts) == 0 && len(deletes) == 0 {
				return nil
			}
			return deltaStore.ApplyLocalTreeDelta(ctx, taskID, upserts, deletes)
		}
	}
	return s.store.ReplaceLocalTree(ctx, taskID, next)
}

func (s *Scheduler) persistRemoteTreeDiff(ctx context.Context, taskID string, prev, next map[string]RemoteEntry) error {
	if deltaStore, ok := s.store.(TreeDeltaStore); ok {
		upserts := make([]RemoteEntry, 0)
		deletes := make([]string, 0)
		for p, ne := range next {
			if pe, existed := prev[p]; !existed || !remotePersistedEqual(pe, ne) {
				upserts = append(upserts, ne)
			}
		}
		for p := range prev {
			if _, exists := next[p]; !exists {
				deletes = append(deletes, p)
			}
		}
		if len(upserts) == 0 && len(deletes) == 0 {
			return nil
		}
		return deltaStore.ApplyRemoteTreeDelta(ctx, taskID, upserts, deletes)
	}
	return s.store.ReplaceRemoteTree(ctx, taskID, next)
}

func (s *Scheduler) persistLocalTreeDirty(ctx context.Context, taskID string, snap map[string]LocalEntry, dirtyPaths []string) error {
	if deltaStore, ok := s.store.(TreeDeltaStore); ok && len(dirtyPaths) > 0 {
		upserts := make([]LocalEntry, 0, len(dirtyPaths))
		deletes := make([]string, 0)
		for _, p := range dirtyPaths {
			if e, ok := snap[p]; ok {
				upserts = append(upserts, e)
			} else {
				deletes = append(deletes, p)
			}
		}
		return deltaStore.ApplyLocalTreeDelta(ctx, taskID, upserts, deletes)
	}
	return s.store.ReplaceLocalTree(ctx, taskID, snap)
}

func (s *Scheduler) persistRemoteTreeDirty(ctx context.Context, taskID string, snap map[string]RemoteEntry, dirtyPaths []string) error {
	if deltaStore, ok := s.store.(TreeDeltaStore); ok && len(dirtyPaths) > 0 {
		upserts := make([]RemoteEntry, 0, len(dirtyPaths))
		deletes := make([]string, 0)
		for _, p := range dirtyPaths {
			if e, ok := snap[p]; ok {
				upserts = append(upserts, e)
			} else {
				deletes = append(deletes, p)
			}
		}
		return deltaStore.ApplyRemoteTreeDelta(ctx, taskID, upserts, deletes)
	}
	return s.store.ReplaceRemoteTree(ctx, taskID, snap)
}
