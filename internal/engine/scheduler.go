package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/fn-cloudsync/fn-cloudsync/internal/provider"
)

const (
	defaultTickInterval     = 15 * time.Second
	defaultScanIntervalSec  = 1800
	defaultDeltaIntervalSec = 120
)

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
	spec          TaskSpec
	running       bool
	triggerType   string
	paused        bool
	circuitOpen   bool
	deletePlan    *deletePlan
	authExpired   bool
	pendingWatch  bool
	cancel        context.CancelFunc
	doneCh        chan struct{}
	lastFullAt    time.Time
	lastDeltaAt   time.Time
	supportsDelta bool
	watchedRoot   string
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

	mu      sync.Mutex
	tasks   map[string]*taskRuntime
	started bool
	stopped bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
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

	s := &Scheduler{
		store:             store,
		opener:            opener,
		events:            events,
		opts:              cfg,
		progress:          progress,
		globalUpLimiter:   gUp,
		globalDownLimiter: gDown,
		tasks:             make(map[string]*taskRuntime),
		ctx:               ctx,
		cancel:            cancel,
	}
	s.executor = NewExecutor(store, events, nil, progress, gUp, gDown, ExecutorConfig{UploadResumeDir: cfg.uploadResumeDir})
	return s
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
		return fmt.Errorf("init local watcher: %w", err)
	}
	watcher.Start(s.ctx)

	s.mu.Lock()
	s.watcher = watcher
	s.executor = NewExecutor(s.store, s.events, watcher, s.progress, s.globalUpLimiter, s.globalDownLimiter, ExecutorConfig{UploadResumeDir: s.opts.uploadResumeDir})
	s.mu.Unlock()

	if err := s.ReloadTasks(s.ctx); err != nil {
		return err
	}

	// Only partial downloads are disposable. Interrupted swap legs may be the sole copy.
	s.sweepStartupTempFiles()

	s.wg.Add(1)
	go s.tickLoop()
	return nil
}

func (s *Scheduler) sweepStartupTempFiles() {
	s.mu.Lock()
	roots := make([]string, 0, len(s.tasks))
	for _, tr := range s.tasks {
		if tr.spec.LocalPath != "" {
			roots = append(roots, tr.spec.LocalPath)
		}
	}
	s.mu.Unlock()

	for _, root := range roots {
		if s.checkLocalPath(root) != nil {
			continue
		}
		localRoot, err := openLocalRoot(root)
		if err != nil {
			continue
		}
		_ = fs.WalkDir(localRoot.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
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
	cancel := s.cancel
	for _, tr := range s.tasks {
		if tr.cancel != nil {
			tr.cancel()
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
	s.progress.Close()
}

// ReloadTasks synchronizes enabled task registrations and fsnotify watches with StateStore.
func (s *Scheduler) ReloadTasks(ctx context.Context) error {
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
	for _, spec := range specs {
		activeIDs[spec.ID] = struct{}{}
		tr, exists := s.tasks[spec.ID]
		ignoreChanged := false
		if !exists {
			tr = &taskRuntime{
				spec:        spec,
				paused:      spec.Status == StatusPaused,
				circuitOpen: spec.Status == StatusCircuitOpen,
				authExpired: spec.Status == StatusAuthExpired,
				lastFullAt:  now,
				lastDeltaAt: now,
			}
			s.tasks[spec.ID] = tr
		} else {
			ignoreChanged = !slices.Equal(tr.spec.IgnoreRules, spec.IgnoreRules)
			tr.spec = spec
		}

		if watcher != nil {
			if spec.Enabled && spec.WatchEnabled {
				if tr.watchedRoot != spec.LocalPath || ignoreChanged {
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
			if !tr.running {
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
			if s.checkLocalPath(wa.root) != nil {
				watcher.RemoveTask(wa.taskID)
				s.mu.Lock()
				if tr := s.tasks[wa.taskID]; tr != nil && tr.watchedRoot == wa.root {
					tr.watchedRoot = ""
				}
				s.mu.Unlock()
				continue
			}
			_ = watcher.AddTask(wa.taskID, wa.root, wa.ignore)
		} else {
			watcher.RemoveTask(wa.taskID)
		}
	}

	return nil
}

// UpdateTaskConfig persists a task edit while preventing a run from using its old snapshot.
func (s *Scheduler) UpdateTaskConfig(taskID string, update func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr := s.tasks[taskID]; tr != nil && tr.running {
		return ErrTaskAlreadyRunning
	}
	return update()
}

// UpdateRemoteSettings prevents settings and baselines from changing under an active run.
func (s *Scheduler) UpdateRemoteSettings(remoteID string, update func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, task := range s.tasks {
		if task.spec.RemoteID == remoteID && task.running {
			return ErrTaskAlreadyRunning
		}
	}
	if err := update(); err != nil {
		return err
	}
	for id, task := range s.tasks {
		if task.spec.RemoteID != remoteID {
			continue
		}
		spec, err := s.store.GetTaskSpec(s.ctx, id)
		if err == nil {
			revChanged := task.spec.RemoteRevision != spec.RemoteRevision
			task.spec = spec
			if revChanged {
				task.authExpired = spec.Status == StatusAuthExpired
				task.deletePlan = nil
			}
		}
	}
	return nil
}

// RunNow launches an asynchronous sync pass for taskID. Returns ErrTaskAlreadyRunning
// if taskID already has an active run in flight.
func (s *Scheduler) RunNow(ctx context.Context, taskID, triggerType string) error {
	return s.runNow(ctx, taskID, triggerType, "")
}

func (s *Scheduler) runNow(ctx context.Context, taskID, triggerType, planID string) error {
	if triggerType == "" {
		triggerType = TriggerManual
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return context.Canceled
	}
	spec, err := s.store.GetTaskSpec(ctx, taskID)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("load task %q: %w", taskID, err)
	}
	tr, ok := s.tasks[taskID]
	if !ok {
		now := time.Now()
		tr = &taskRuntime{
			spec:        spec,
			paused:      spec.Status == StatusPaused,
			circuitOpen: spec.Status == StatusCircuitOpen,
			authExpired: spec.Status == StatusAuthExpired,
			lastFullAt:  now,
			lastDeltaAt: now,
		}
		s.tasks[taskID] = tr
	} else {
		tr.spec = spec
	}

	if tr.running {
		if triggerType == TriggerWatch {
			tr.pendingWatch = true
		}
		s.mu.Unlock()
		return ErrTaskAlreadyRunning
	}

	var approved *deletePlan
	if planID != "" {
		if !tr.circuitOpen || tr.deletePlan == nil || tr.deletePlan.id != planID || tr.paused {
			s.mu.Unlock()
			return ErrDeletePlanChanged
		}
		approved = tr.deletePlan
	}
	checkingCircuit := tr.circuitOpen
	if triggerType == TriggerManual {
		tr.paused = false
		tr.authExpired = false
	} else if tr.paused {
		s.mu.Unlock()
		return ErrTaskPaused
	} else if !spec.Enabled || tr.circuitOpen || tr.authExpired {
		s.mu.Unlock()
		return nil
	} else if !IsScheduleAllowed(spec.ScheduleEnabled, spec.ScheduleGrid, time.Now()) {
		s.mu.Unlock()
		return nil
	}

	baseCtx := s.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	runCtx, runCancel := context.WithCancel(baseCtx)
	doneCh := make(chan struct{})
	tr.running = true
	tr.triggerType = triggerType
	tr.pendingWatch = false
	tr.cancel = runCancel
	tr.doneCh = doneCh

	executor := s.executor
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		s.executeTaskRun(runCtx, tr, spec, triggerType, approved, checkingCircuit, executor, doneCh)
	}()

	return nil
}

// Pause cancels any active run for taskID and marks the task paused.
func (s *Scheduler) Pause(taskID string) error {
	s.mu.Lock()
	tr, ok := s.tasks[taskID]
	if !ok {
		tr = &taskRuntime{}
		s.tasks[taskID] = tr
	}
	tr.paused = true
	tr.pendingWatch = false
	cancel := tr.cancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	bgCtx, bgCancel := context.WithTimeout(context.Background(), baselineCommitTimeout)
	defer bgCancel()
	if err := s.store.UpdateTaskStatus(bgCtx, taskID, StatusPaused, ""); err != nil {
		return err
	}
	s.broadcastTaskState(taskID, StatusPaused, "", nil)
	return nil
}

// Resume unpauses taskID, resets its status to idle, and triggers an immediate sync run.
func (s *Scheduler) Resume(ctx context.Context, taskID string) error {
	s.mu.Lock()
	tr, ok := s.tasks[taskID]
	var waitCh chan struct{}
	if ok {
		tr.paused = false
		if tr.running && tr.doneCh != nil {
			waitCh = tr.doneCh
		}
	}
	s.mu.Unlock()

	// Wait briefly if a just-paused run is still unwinding before launching resumed run.
	if waitCh != nil {
		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if err := s.store.UpdateTaskStatus(ctx, taskID, StatusIdle, ""); err != nil {
		return err
	}
	s.broadcastTaskState(taskID, StatusIdle, "", nil)
	return s.RunNow(ctx, taskID, TriggerManual)
}

// Rescan clears persisted sync state (baseline/cursor/cached trees) via StateStore
// and launches a fresh full sync run for taskID.
func (s *Scheduler) Rescan(ctx context.Context, taskID string) error {
	if err := s.UpdateTaskConfig(taskID, func() error {
		return s.store.ResetTaskSyncState(ctx, taskID)
	}); err != nil {
		return fmt.Errorf("reset task sync state %q: %w", taskID, err)
	}
	return s.RunNow(ctx, taskID, TriggerManual)
}

// ApproveCircuit rechecks the approved plan before allowing execution.
func (s *Scheduler) ApproveCircuit(ctx context.Context, taskID, planID string) error {
	if planID == "" {
		return ErrDeletePlanChanged
	}
	return s.runNow(ctx, taskID, TriggerManual, planID)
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

// WaitTaskIdle blocks until taskID has no active run in flight or ctx expires.
func (s *Scheduler) WaitTaskIdle(ctx context.Context, taskID string) error {
	for {
		s.mu.Lock()
		tr, ok := s.tasks[taskID]
		var ch chan struct{}
		if ok && tr.running {
			ch = tr.doneCh
		}
		s.mu.Unlock()

		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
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
	if ok && !IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, time.Now()) {
		s.mu.Unlock()
		return
	}
	if ok && tr.running {
		tr.pendingWatch = true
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
		}
	}
}

func (s *Scheduler) triggerDueTasks(now time.Time) {
	type dueJob struct {
		taskID  string
		trigger string
	}
	var jobs []dueJob
	var toCancel []context.CancelFunc

	s.mu.Lock()
	for id, tr := range s.tasks {
		if tr.running {
			if tr.triggerType != TriggerManual && !IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now) && tr.cancel != nil {
				toCancel = append(toCancel, tr.cancel)
			}
			continue
		}
		if !tr.spec.Enabled || tr.paused || tr.circuitOpen || tr.authExpired {
			continue
		}
		if !IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, now) {
			continue
		}
		scanSec := tr.spec.ScanIntervalSec
		if scanSec <= 0 {
			scanSec = defaultScanIntervalSec
		}
		deltaSec := tr.spec.DeltaIntervalSec
		if deltaSec <= 0 {
			deltaSec = defaultDeltaIntervalSec
		}

		if now.Sub(tr.lastFullAt) >= time.Duration(scanSec)*time.Second {
			jobs = append(jobs, dueJob{taskID: id, trigger: TriggerSchedule})
		} else if tr.supportsDelta && now.Sub(tr.lastDeltaAt) >= time.Duration(deltaSec)*time.Second {
			jobs = append(jobs, dueJob{taskID: id, trigger: TriggerDelta})
		}
	}
	ctx := s.ctx
	s.mu.Unlock()

	for _, cancel := range toCancel {
		cancel()
	}

	for _, job := range jobs {
		_ = s.RunNow(ctx, job.taskID, job.trigger)
	}
}

func (s *Scheduler) executeTaskRun(
	runCtx context.Context,
	tr *taskRuntime,
	spec TaskSpec,
	triggerType string,
	approved *deletePlan,
	checkingCircuit bool,
	executor *Executor,
	doneCh chan struct{},
) {
	var rerunWatch bool

	defer func() {
		s.mu.Lock()
		tr.running = false
		tr.triggerType = ""
		tr.cancel = nil
		tr.doneCh = nil
		if tr.pendingWatch && !tr.paused && !tr.circuitOpen && !tr.authExpired && !s.stopped && tr.spec.Enabled &&
			IsScheduleAllowed(tr.spec.ScheduleEnabled, tr.spec.ScheduleGrid, time.Now()) {
			tr.pendingWatch = false
			rerunWatch = true
		}
		s.mu.Unlock()

		close(doneCh)

		if rerunWatch {
			_ = s.RunNow(s.ctx, spec.ID, TriggerWatch)
		}
	}()

	bgCtx := context.Background()
	now := time.Now()
	run := RunRecord{
		ID:          ulid.Make().String(),
		TaskID:      spec.ID,
		TriggerType: triggerType,
		Status:      RunStatusRunning,
		StartedAt:   now.Unix(),
	}
	_ = s.store.CreateRun(bgCtx, run)

	setStatus := func(status, lastErr string) {
		if checkingCircuit && (status == StatusScanning || status == StatusDiffing) {
			return
		}
		_ = s.store.UpdateTaskStatus(bgCtx, spec.ID, status, lastErr)
		s.broadcastTaskState(spec.ID, status, lastErr, &run)
	}

	finishRun := func(runStatus, taskStatus, errMsg string) {
		if checkingCircuit && (taskStatus == StatusError || taskStatus == StatusIdle) {
			s.mu.Lock()
			if tr.circuitOpen {
				taskStatus = StatusCircuitOpen
			}
			s.mu.Unlock()
		}
		finished := time.Now()
		run.Status = runStatus
		if errMsg != "" && run.ErrorSummary == "" {
			run.ErrorSummary = errMsg
		}
		run.FinishedAt = finished.Unix()
		_ = s.store.UpdateRun(bgCtx, run)

		scanSec := spec.ScanIntervalSec
		if scanSec <= 0 {
			scanSec = defaultScanIntervalSec
		}
		nextSync := finished.Unix() + int64(scanSec)
		_ = s.store.UpdateTaskSyncTimes(bgCtx, spec.ID, finished.Unix(), nextSync)

		s.mu.Lock()
		if triggerType != TriggerDelta {
			tr.lastFullAt = finished
		}
		tr.lastDeltaAt = finished
		s.mu.Unlock()

		setStatus(taskStatus, errMsg)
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
	setStatus(StatusScanning, "")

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

	backend, cryptEnabled, err := s.opener.OpenBackend(runCtx, spec.RemoteID, spec.RemotePath)
	if err != nil {
		if errors.Is(err, provider.ErrAuthExpired) {
			s.markAuthExpired(bgCtx, tr, spec, err)
			finishRun(RunStatusFailed, StatusAuthExpired, err.Error())
			return
		}
		if finishIfCanceled() {
			return
		}
		finishRun(RunStatusFailed, StatusError, err.Error())
		return
	}
	defer backend.Close()

	spec.CryptEnabled = spec.CryptEnabled || cryptEnabled
	caps := backend.Capabilities()

	s.mu.Lock()
	tr.supportsDelta = caps.SupportsDelta
	s.mu.Unlock()

	ignore := buildTaskIgnoreMatcher(spec.IgnoreRules)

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

	// Scheduled full verification runs clear the cursor to force a full BFS cross-check.
	cursor := spec.RemoteCursor
	if triggerType == TriggerSchedule || checkingCircuit {
		cursor = ""
	}

	var maxFileSizeBytes int64
	if spec.MaxFileSizeMB > 0 {
		maxFileSizeBytes = int64(spec.MaxFileSizeMB) * 1024 * 1024
	}

	// Scan local and remote trees concurrently.
	var (
		localSnap  map[string]LocalEntry
		localErr   error
		remoteSnap map[string]RemoteEntry
		nextCursor string
		remoteErr  error
		scanWG     sync.WaitGroup
	)
	scanWG.Add(2)
	go func() {
		defer scanWG.Done()
		localSnap, localErr = scanLocalRoot(runCtx, localRoot, ignore, baseline, caps.PreferredHash, maxFileSizeBytes)
	}()
	go func() {
		defer scanWG.Done()
		allowMissingRoot := len(baseline) == 0 && len(existingRemote) == 0 && cursor == "" && spec.Mode != ModeDownloadOnly
		remoteSnap, nextCursor, remoteErr = ScanRemote(runCtx, backend, ignore, existingRemote, cursor, allowMissingRoot, maxFileSizeBytes)
	}()
	scanWG.Wait()

	if remoteErr != nil && errors.Is(remoteErr, provider.ErrAuthExpired) {
		s.markAuthExpired(bgCtx, tr, spec, remoteErr)
		finishRun(RunStatusFailed, StatusAuthExpired, remoteErr.Error())
		return
	}
	if finishIfCanceled() {
		return
	}
	if localErr != nil {
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("local scan: %v", localErr))
		return
	}
	if remoteErr != nil {
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("remote scan: %v", remoteErr))
		return
	}

	diffCaps := ProviderCapsFromBackend(caps, spec.CryptEnabled)
	if !spec.CryptEnabled {
		var loadPrevLocal func() map[string]LocalEntry
		if loader, ok := s.store.(LocalTreeLoader); ok {
			loadPrevLocal = func() map[string]LocalEntry {
				loaded, lerr := loader.LoadLocalTree(runCtx, spec.ID)
				if lerr != nil {
					return nil
				}
				return loaded
			}
		}
		if hashErr := populateCrossSideLocalHashes(runCtx, localRoot, baseline, loadPrevLocal, localSnap, remoteSnap, diffCaps); hashErr != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("local content hash: %v", hashErr))
			return
		}
	}

	setStatus(StatusDiffing, "")
	diffOpts := DiffOptions{
		Mode: spec.Mode, ConflictPolicy: spec.ConflictPolicy, DeletePolicy: spec.DeletePolicy,
		Caps: diffCaps, Ignore: ignore, MassDeleteMinCount: 50,
		MassDeleteThreshold: spec.MassDeleteThreshold, Now: time.Now().UTC(),
	}
	diffRes := ComputeDiff(baseline, localSnap, remoteSnap, diffOpts)
	if diffRes.CircuitOpen && cursor != "" {
		remoteSnap, nextCursor, remoteErr = ScanRemote(runCtx, backend, ignore, existingRemote, "", false, maxFileSizeBytes)
		if remoteErr != nil {
			if finishIfCanceled() {
				return
			}
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("verify remote deletion plan: %v", remoteErr))
			return
		}
		diffRes = ComputeDiff(baseline, localSnap, remoteSnap, diffOpts)
	}
	run.FilesScanned = len(localSnap) + len(remoteSnap)

	if err := s.store.ReplaceLocalTree(runCtx, spec.ID, localSnap); err != nil {
		if finishIfCanceled() {
			return
		}
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("persist local tree: %v", err))
		return
	}
	if err := s.store.ReplaceRemoteTree(runCtx, spec.ID, remoteSnap); err != nil {
		if finishIfCanceled() {
			return
		}
		finishRun(RunStatusFailed, StatusError, fmt.Sprintf("persist remote tree: %v", err))
		return
	}
	var digest string
	if diffRes.CircuitOpen || approved != nil {
		rootInfo, err := localRoot.Stat(".")
		if err != nil {
			finishRun(RunStatusFailed, StatusError, fmt.Sprintf("stat local deletion root: %v", err))
			return
		}
		dev, ino := extractDevIno(rootInfo)
		digest = deletionPlanDigest(spec, dev, ino, diffRes.Actions, localSnap, remoteSnap)
	}
	if (approved != nil && approved.digest != digest) || (approved == nil && diffRes.CircuitOpen) {
		plan := &deletePlan{id: ulid.Make().String(), digest: digest}
		if approved != nil {
			diffRes.CircuitReason = fmt.Sprintf("删除计划已变化，请重新确认（本地 %d 个文件，远端 %d 个文件）", diffRes.LocalDeleteCount, diffRes.RemoteDeleteCount)
		}
		s.mu.Lock()
		tr.circuitOpen = true
		tr.deletePlan = plan
		s.mu.Unlock()

		if s.events != nil {
			s.events.Broadcast("system.alert", map[string]any{
				"level":               "error",
				"code":                "MASS_DELETE_CIRCUIT_OPEN",
				"task_id":             spec.ID,
				"task_name":           spec.Name,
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
	// A scan predates our remote writes. Require a fresh listing on the next run
	// even if the provider has not yet emitted those writes in its delta feed.
	for _, a := range diffRes.Actions {
		switch a.Type {
		case ActionMkdirRemote, ActionMoveRemote, ActionUpload, ActionDeleteRemote, ActionConflictKeepBoth:
			nextCursor = ""
		}
	}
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
	s.mu.Lock()
	tr.circuitOpen = false
	tr.deletePlan = nil
	s.mu.Unlock()
	diffRes.CircuitOpen = false
	setStatus(StatusRunning, "")

	authExpired, execErr := executor.execute(runCtx, spec, localRoot, &run, backend, diffRes, localSnap, remoteSnap, baseline)
	if authExpired {
		s.mu.Lock()
		tr.authExpired = true
		s.mu.Unlock()
		msg := "provider authentication expired"
		if execErr != nil {
			msg = execErr.Error()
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

	if execErr != nil || run.FailedCnt > 0 {
		errSummary := run.ErrorSummary
		if errSummary == "" && execErr != nil {
			errSummary = execErr.Error()
		}
		succeeded := run.UploadedCnt + run.DownloadedCnt + run.MovedCnt + run.DeletedCnt
		if succeeded > 0 {
			finishRun(RunStatusPartial, StatusIdle, errSummary)
		} else {
			finishRun(RunStatusFailed, StatusError, errSummary)
		}
		return
	}

	finishRun(RunStatusSuccess, StatusIdle, "")
}

func (s *Scheduler) isTaskPaused(tr *taskRuntime) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return tr.paused
}

func (s *Scheduler) markAuthExpired(ctx context.Context, tr *taskRuntime, spec TaskSpec, err error) {
	s.mu.Lock()
	tr.authExpired = true
	s.mu.Unlock()

	_ = s.store.MarkRemoteAuthExpired(ctx, spec.RemoteID, err.Error())
	if s.events != nil {
		s.events.Broadcast("remote.alert", map[string]any{
			"remote_id": spec.RemoteID,
			"task_id":   spec.ID,
			"status":    StatusAuthExpired,
			"error":     err.Error(),
		})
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
