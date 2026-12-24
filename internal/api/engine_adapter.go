package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/chenbin3625/OpenSync-fnOS/internal/config"
	"github.com/chenbin3625/OpenSync-fnOS/internal/engine"
	"github.com/chenbin3625/OpenSync-fnOS/internal/filecategory"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/pan123"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/quark"
	"github.com/chenbin3625/OpenSync-fnOS/internal/provider/s3"
	"github.com/chenbin3625/OpenSync-fnOS/internal/store"
)

// NewQuarkOpener returns a provider.QuarkOpener backed by the clean-room Quark/UC Pan client.
func NewQuarkOpener() provider.QuarkOpener {
	return func(_ context.Context, opts provider.QuarkOptions) (provider.Backend, error) {
		httpClient := opts.HTTPClient
		if httpClient == nil {
			var err error
			httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
		}
		return quark.NewClient(quark.Config{
			Provider:       opts.Provider,
			BaseURL:        opts.BaseURL,
			RootFolderID:   opts.RootFolderID,
			Cookie:         opts.Cookie,
			UserAgent:      opts.UserAgent,
			HTTPClient:     httpClient,
			RateLimitQPS:   opts.RateLimitQPS,
			Pacer:          opts.Pacer,
			OnCookieUpdate: opts.OnCookieUpdate,
		})
	}
}

// NewPan123Opener returns a provider.Pan123Opener backed by the dual-protocol 123Pan client.
func NewPan123Opener() provider.Pan123Opener {
	return func(_ context.Context, opts provider.Pan123Options) (provider.Backend, error) {
		httpClient := opts.HTTPClient
		if httpClient == nil {
			var err error
			httpClient, err = provider.NewHTTPClient(opts.ProxyURL, opts.InsecureSkipVerify, 60*time.Second)
			if err != nil {
				return nil, err
			}
		}
		return pan123.NewClient(pan123.Options{
			Protocol:           opts.Protocol,
			ClientID:           opts.ClientID,
			ClientSecret:       opts.ClientSecret,
			AccessToken:        opts.AccessToken,
			TokenExpiresAt:     opts.TokenExpiresAt,
			UseDirectLink:      opts.UseDirectLink,
			DirectLinkKey:      opts.DirectLinkKey,
			DirectLinkTTL:      opts.DirectLinkTTL,
			Username:           opts.Username,
			Password:           opts.Password,
			Platform:           opts.Platform,
			RootFolderID:       opts.RootFolderID,
			UserAgent:          opts.UserAgent,
			HTTPClient:         httpClient,
			ProxyURL:           opts.ProxyURL,
			InsecureSkipVerify: opts.InsecureSkipVerify,
			TPSLimit:           opts.RateLimitQPS,
			Pacer:              opts.Pacer,
			UploadConcurrency:  opts.UploadConcurrency,
			OnTokenUpdate:      opts.OnTokenUpdate,
			OpenAPIBaseURL:     opts.OpenAPIBaseURL,
			WebLoginURL:        opts.WebLoginURL,
			WebAPIURL:          opts.WebAPIURL,
			WebOrigin:          opts.WebOrigin,
		})
	}
}

// NewS3Opener returns a provider.S3Opener backed by the pure-Go S3-compatible client.
func NewS3Opener() provider.S3Opener {
	return func(_ context.Context, opts provider.S3Options) (provider.Backend, error) {
		httpClient := opts.HTTPClient
		if httpClient == nil {
			var err error
			httpClient, err = provider.NewHTTPClientWithOptions(provider.HTTPClientOptions{
				ProxyURL:           opts.ProxyURL,
				InsecureSkipVerify: opts.InsecureSkipVerify,
				DisableHTTP2:       opts.DisableHTTP2,
			})
			if err != nil {
				return nil, err
			}
		}
		return s3.NewClient(s3.Options{
			Provider:             opts.Provider,
			Endpoint:             opts.Endpoint,
			Region:               opts.Region,
			Bucket:               opts.Bucket,
			AccessKeyID:          opts.AccessKeyID,
			SecretAccessKey:      opts.SecretAccessKey,
			SessionToken:         opts.SessionToken,
			UserAgentSuffix:      opts.UserAgentSuffix,
			ForcePathStyle:       opts.ForcePathStyle,
			DisableHTTP2:         opts.DisableHTTP2,
			ListVersion:          opts.ListVersion,
			ETagMD5Mode:          opts.ETagMD5Mode,
			ACL:                  opts.ACL,
			StorageClass:         opts.StorageClass,
			ServerSideEncryption: opts.ServerSideEncryption,
			ChunkSize:            opts.ChunkSize,
			UploadConcurrency:    opts.UploadConcurrency,
			DirectoryMarkers:     opts.DirectoryMarkers,
			HTTPClient:           httpClient,
			ProxyURL:             opts.ProxyURL,
			InsecureSkipVerify:   opts.InsecureSkipVerify,
			RateLimitQPS:         opts.RateLimitQPS,
			Pacer:                opts.Pacer,
		})
	}
}

type cachedSettingsEntry struct {
	mu       sync.RWMutex
	loaded   bool
	settings config.AppSettings
}

var storeSettingsCaches sync.Map // map[*store.Store]*cachedSettingsEntry

func settingsCacheFor(st *store.Store) *cachedSettingsEntry {
	if st == nil {
		return nil
	}
	if v, ok := storeSettingsCaches.Load(st); ok {
		return v.(*cachedSettingsEntry)
	}
	entry := &cachedSettingsEntry{}
	actual, _ := storeSettingsCaches.LoadOrStore(st, entry)
	return actual.(*cachedSettingsEntry)
}

func cloneAppSettings(s config.AppSettings) config.AppSettings {
	if len(s.CategoryExtensions) > 0 {
		cloned := make(map[string][]string, len(s.CategoryExtensions))
		for k, v := range s.CategoryExtensions {
			cloned[k] = slices.Clone(v)
		}
		s.CategoryExtensions = cloned
	} else if s.CategoryExtensions != nil {
		s.CategoryExtensions = maps.Clone(s.CategoryExtensions)
	}
	return s
}

func invalidateSettingsCache(st *store.Store) {
	if st == nil {
		return
	}
	if v, ok := storeSettingsCaches.Load(st); ok {
		entry := v.(*cachedSettingsEntry)
		entry.mu.Lock()
		entry.loaded = false
		entry.settings = config.AppSettings{}
		entry.mu.Unlock()
	}
}

func evictSettingsCache(st *store.Store) {
	if st == nil {
		return
	}
	storeSettingsCaches.Delete(st)
}

// StoreEngineAdapter bridges *store.Store and *provider.Factory to engine.StateStore,
// engine.ActionQueueStore, and engine.BackendOpener without introducing import cycles.
type StoreEngineAdapter struct {
	store   *store.Store
	cipher  *config.Cipher
	factory *provider.Factory
}

var (
	_ engine.StateStore              = (*StoreEngineAdapter)(nil)
	_ engine.ActionQueueStore        = (*StoreEngineAdapter)(nil)
	_ engine.ActionProgressStore     = (*StoreEngineAdapter)(nil)
	_ engine.ActionCommitStore       = (*StoreEngineAdapter)(nil)
	_ engine.LocalTreeLoader         = (*StoreEngineAdapter)(nil)
	_ engine.LocalSnapshotStore      = (*StoreEngineAdapter)(nil)
	_ engine.LocalSnapshotMetaStore  = (*StoreEngineAdapter)(nil)
	_ engine.TreeDeltaStore          = (*StoreEngineAdapter)(nil)
	_ engine.FullRescanStore         = (*StoreEngineAdapter)(nil)
	_ engine.SyncFolderLimitStore    = (*StoreEngineAdapter)(nil)
	_ engine.WatchThresholdStore     = (*StoreEngineAdapter)(nil)
	_ engine.RestorePendingStore     = (*StoreEngineAdapter)(nil)
	_ engine.MirrorPendingStore      = (*StoreEngineAdapter)(nil)
	_ engine.RemoteBatchSizeProvider = (*StoreEngineAdapter)(nil)
	_ engine.ConflictBatchStore      = (*StoreEngineAdapter)(nil)
	_ engine.AuditStore              = (*StoreEngineAdapter)(nil)
	_ engine.BackendOpener           = (*StoreEngineAdapter)(nil)
	_ engine.TaskBackendOpener       = (*StoreEngineAdapter)(nil)
	_ engine.PathPrecheckLogStore    = (*StoreEngineAdapter)(nil)
	_ engine.LocalRootStore          = (*StoreEngineAdapter)(nil)
	_ engine.LocalRootRebindStore    = (*StoreEngineAdapter)(nil)
)

// InvalidateSettingsCache clears the cached global AppSettings for this adapter's store.
func (a *StoreEngineAdapter) InvalidateSettingsCache() {
	invalidateSettingsCache(a.store)
}

func (a *StoreEngineAdapter) getSettings(ctx context.Context) (config.AppSettings, error) {
	entry := settingsCacheFor(a.store)
	if entry == nil {
		return config.AppSettings{}, errors.New("store is nil")
	}
	entry.mu.RLock()
	if entry.loaded {
		s := cloneAppSettings(entry.settings)
		entry.mu.RUnlock()
		return s, nil
	}
	entry.mu.RUnlock()

	s, err := a.store.GetSettings(ctx)
	if err != nil {
		return config.AppSettings{}, err
	}
	entry.mu.Lock()
	entry.settings = cloneAppSettings(s)
	entry.loaded = true
	entry.mu.Unlock()
	return s, nil
}

// NewStoreEngineAdapter creates a combined StateStore and BackendOpener adapter.
func NewStoreEngineAdapter(st *store.Store, cipher *config.Cipher, factory *provider.Factory) *StoreEngineAdapter {
	return &StoreEngineAdapter{
		store:   st,
		cipher:  cipher,
		factory: factory,
	}
}

func (a *StoreEngineAdapter) OpenBackend(ctx context.Context, remoteID, remotePath string) (provider.Backend, bool, error) {
	return a.OpenTaskBackend(ctx, remoteID, remotePath, false, "", 0)
}

// OpenTaskBackend opens a backend with the task's client-side compression
// settings so the rclone section chain matches the engine's metadata model.
func (a *StoreEngineAdapter) OpenTaskBackend(
	ctx context.Context,
	remoteID, remotePath string,
	compressionEnabled bool,
	compressionMode string,
	compressionLevel int,
) (provider.Backend, bool, error) {
	return a.openTaskBackend(ctx, remoteID, remotePath, compressionEnabled, compressionMode, compressionLevel, false)
}

func (a *StoreEngineAdapter) OpenPreviewBackend(ctx context.Context, spec engine.TaskSpec) (provider.Backend, bool, error) {
	return a.openTaskBackend(provider.WithoutWopanRefresh(ctx), spec.RemoteID, spec.RemotePath,
		spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel, true)
}

func (a *StoreEngineAdapter) openTaskBackend(ctx context.Context, remoteID, remotePath string,
	compressionEnabled bool, compressionMode string, compressionLevel int, skipCredentialRefresh bool,
) (provider.Backend, bool, error) {
	rem, err := a.store.GetRemote(ctx, a.cipher, remoteID)
	if err != nil {
		return nil, false, err
	}
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		return nil, false, err
	}
	b, err := a.factory.Open(ctx, provider.RemoteSpec{
		ID:                    rem.ID,
		Revision:              rem.Revision,
		Driver:                driver,
		Config:                rem.Config,
		ProxyURL:              rem.ProxyURL,
		CryptEnabled:          rem.CryptEnabled,
		CryptConfig:           rem.CryptConfig,
		CompressionEnabled:    compressionEnabled,
		CompressionMode:       compressionMode,
		CompressionLevel:      compressionLevel,
		RateLimitQPS:          rem.RateLimitQPS,
		RemoteRoot:            remotePath,
		SkipCredentialRefresh: skipCredentialRefresh,
	})
	if err != nil {
		return nil, rem.CryptEnabled, err
	}
	return b, rem.CryptEnabled, nil
}

func (a *StoreEngineAdapter) ListEnabledTasks(ctx context.Context) ([]engine.TaskSpec, error) {
	tasks, err := a.store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	remotes, err := a.store.ListRemoteMetadata(ctx)
	if err != nil {
		return nil, err
	}
	remotesByID := make(map[string]store.Remote, len(remotes))
	for _, r := range remotes {
		remotesByID[r.ID] = r
	}
	settings, serr := a.getSettings(ctx)

	out := make([]engine.TaskSpec, 0, len(tasks))
	for _, t := range tasks {
		if !t.Enabled {
			continue
		}
		rt, err := a.store.GetTaskRuntime(ctx, t.ID)
		if err != nil {
			return nil, fmt.Errorf("load enabled task %s: %w", t.ID, err)
		}
		rem, ok := remotesByID[rt.Task.RemoteID]
		if !ok {
			return nil, fmt.Errorf("load remote %s for task %s: %w", rt.Task.RemoteID, t.ID, store.ErrNotFound)
		}
		spec, err := a.buildTaskSpec(ctx, rt, rem, settings, serr)
		if err != nil {
			var overlap *store.RemotePathConflictError
			if errors.As(err, &overlap) {
				continue
			}
			return nil, fmt.Errorf("load enabled task %s: %w", t.ID, err)
		}
		out = append(out, spec)
	}
	return out, nil
}

func (a *StoreEngineAdapter) GetTaskSpec(ctx context.Context, taskID string) (engine.TaskSpec, error) {
	rt, err := a.store.GetTaskRuntime(ctx, taskID)
	if err != nil {
		return engine.TaskSpec{}, err
	}
	rem, rerr := a.store.GetRemoteMetadata(ctx, rt.Task.RemoteID)
	if rerr != nil {
		return engine.TaskSpec{}, fmt.Errorf("load remote %s for task %s: %w", rt.Task.RemoteID, taskID, rerr)
	}
	settings, serr := a.getSettings(ctx)
	return a.buildTaskSpec(ctx, rt, rem, settings, serr)
}

func (a *StoreEngineAdapter) buildTaskSpec(ctx context.Context, rt store.TaskRuntimeState, rem store.Remote, settings config.AppSettings, serr error) (engine.TaskSpec, error) {
	t := rt.Task
	var (
		cryptEnabled    bool
		remoteRevision  int64
		scheduleEnabled bool
		scheduleGrid    [][]bool
		bwUp            = t.BandwidthUpKBps
		bwDown          = t.BandwidthDownKBps
	)
	if t.Mode == string(engine.ModeMirrorUpload) {
		issues, err := a.store.TaskRemotePathIssues(ctx, rem.Driver, t)
		if err != nil {
			return engine.TaskSpec{}, err
		}
		for i := range issues {
			if issues[i].Severity == "blocked" {
				return engine.TaskSpec{}, &issues[i]
			}
		}
	}
	var (
		remoteDriver  string
		preferredHash provider.HashAlgo
		supportsDelta bool
		hashAvailable bool
	)
	if driver, derr := provider.ParseDriverType(rem.Driver); derr == nil {
		caps := provider.DefaultCapabilities(driver)
		remoteDriver = string(driver)
		preferredHash = caps.PreferredHash
		supportsDelta = !t.CompressionEnabled && !rem.CryptEnabled && caps.SupportsDelta
		hashAvailable = caps.HasContentHash()
	}
	if rem.ID != "" {
		cryptEnabled = rem.CryptEnabled
		remoteRevision = rem.Revision
		scheduleEnabled = rem.ScheduleEnabled
		scheduleGrid = rem.ScheduleGrid
		if bwUp == 0 && rem.BandwidthUpKBps > 0 {
			bwUp = rem.BandwidthUpKBps
		}
		if bwDown == 0 && rem.BandwidthDownKBps > 0 {
			bwDown = rem.BandwidthDownKBps
		}
	}
	scanInterval, deltaInterval := effectiveTaskIntervals(t.ScanIntervalSec, t.DeltaIntervalSec, rem.PollingIntervalSec)
	strictHashVerification := false
	ignoreRules := t.IgnoreRules
	if serr == nil {
		strictHashVerification = settings.StrictHashVerification
	}
	if len(t.ExcludedCategories) > 0 {
		// Compiling without the custom extensions would silently re-include files
		// the cached trees never recorded, so fail the spec instead.
		if serr != nil {
			return engine.TaskSpec{}, fmt.Errorf("load settings for task %s categories: %w", t.ID, serr)
		}
		ignoreRules = filecategory.MergeIgnoreRules(
			filecategory.IgnoreRules(t.ExcludedCategories, settings.CategoryExtensions), t.IgnoreRules)
	}
	return engine.TaskSpec{
		ID:                     t.ID,
		RemoteID:               t.RemoteID,
		RemoteRevision:         remoteRevision,
		RemoteDriver:           remoteDriver,
		LocalPath:              t.LocalPath,
		LocalRootDev:           rt.LocalRootDev,
		LocalRootIno:           rt.LocalRootIno,
		LocalRootFsid:          rt.LocalRootFsid,
		RemotePath:             t.RemotePath,
		Mode:                   engine.SyncMode(t.Mode),
		Priority:               t.Priority,
		SortOrder:              t.SortOrder,
		ConflictPolicy:         engine.ConflictPolicy(t.ConflictPolicy),
		DeletePolicy:           engine.DeletePolicy(t.DeletePolicy),
		IgnoreRules:            ignoreRules,
		WatchEnabled:           t.WatchEnabled,
		ScanIntervalSec:        scanInterval,
		DeltaIntervalSec:       deltaInterval,
		FullScanIntervalSec:    t.FullScanIntervalSec,
		Concurrency:            t.Concurrency,
		BandwidthUpKBps:        bwUp,
		BandwidthDownKBps:      bwDown,
		ScheduleEnabled:        scheduleEnabled,
		ScheduleGrid:           scheduleGrid,
		MinFileSizeBytes:       t.MinFileSizeBytes,
		MaxFileSizeBytes:       t.MaxFileSizeBytes,
		MassDeleteThreshold:    t.MassDeleteThreshold,
		MassDeleteMinCount:     t.MassDeleteMinCount,
		DirDeleteMinCount:      t.DirDeleteMinCount,
		DeleteGuardDisabled:    t.DeleteGuardDisabled,
		Enabled:                t.Enabled,
		Status:                 t.Status,
		CryptEnabled:           cryptEnabled,
		CompressionEnabled:     t.CompressionEnabled,
		CompressionMode:        t.CompressionMode,
		CompressionLevel:       t.CompressionLevel,
		NormalizeNFC:           t.NormalizeNFC,
		RestorePending:         t.RestorePending,
		MirrorPending:          t.MirrorPending,
		SupportsDelta:          supportsDelta,
		RemoteHashAvailable:    hashAvailable,
		PreferredHash:          preferredHash,
		RemoteCursor:           rt.RemoteCursor,
		LastFullScanAt:         rt.LastFullScanAt,
		LastSyncAt:             t.LastSyncAt,
		StrictHashVerification: strictHashVerification,
	}, nil
}

// remoteDeltaCapability seeds the scheduler with the provider's baseline delta
// support before the first run opens the backend. The runtime is corrected from
// the actual backend capabilities when that run starts.
func remoteDeltaCapability(rem store.Remote) bool {
	if rem.CryptEnabled {
		return false
	}
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		return false
	}
	return provider.DefaultCapabilities(driver).SupportsDelta
}

// remoteHashAvailable reports whether the connection's driver exposes content
// hashes. Unknown drivers are treated as hashless so the UI and scheduled
// sampling audits stay on the safe side.
func remoteHashAvailable(rem store.Remote) bool {
	driver, err := provider.ParseDriverType(rem.Driver)
	if err != nil {
		return false
	}
	return provider.DefaultCapabilities(driver).HasContentHash()
}

// effectiveTaskIntervals uses the connection processing period as the default
// remote change detection cadence. Task-level values are optional overrides
// exposed in advanced settings; zero means inherit the connection period.
func effectiveTaskIntervals(scan, delta, connectionPolling int) (int, int) {
	if connectionPolling <= 0 {
		connectionPolling = config.DefaultPollingIntervalSec
	}
	if scan <= 0 {
		scan = connectionPolling
	}
	if delta <= 0 {
		delta = connectionPolling
	}
	return scan, delta
}

func (a *StoreEngineAdapter) UpdateTaskStatus(ctx context.Context, taskID, status, lastError string) error {
	return a.store.UpdateTaskStatus(ctx, taskID, status, lastError)
}

// AppendTransferLog persists one transfer-log row. The engine uses it for
// path-precheck skip records so they appear in the file operation history.
func (a *StoreEngineAdapter) AppendTransferLog(ctx context.Context, entry engine.TransferLogEntry) error {
	return a.store.InsertTransferLog(ctx, store.TransferLog{
		TaskID:     entry.TaskID,
		RunID:      entry.RunID,
		ActionType: entry.ActionType,
		RelPath:    entry.RelPath,
		TargetPath: entry.TargetPath,
		Bytes:      entry.Bytes,
		DurationMs: entry.DurationMs,
		Status:     entry.Status,
		ErrorMsg:   entry.ErrorMsg,
		CreatedAt:  entry.CreatedAt,
	})
}

func (a *StoreEngineAdapter) UpdateTaskCursor(ctx context.Context, taskID, cursor string) error {
	return a.store.UpdateTaskCursor(ctx, taskID, cursor)
}

func (a *StoreEngineAdapter) BindTaskLocalRoot(ctx context.Context, taskID string, dev, ino, fsid uint64) error {
	return a.store.BindTaskLocalRoot(ctx, taskID, dev, ino, fsid)
}

func (a *StoreEngineAdapter) RebindTaskLocalRoot(ctx context.Context, taskID string, rootIno, oldRootDev, newRootDev, rootFsid uint64, devMap map[uint64]uint64) error {
	return a.store.RebindTaskLocalRoot(ctx, taskID, rootIno, oldRootDev, newRootDev, rootFsid, devMap)
}

func (a *StoreEngineAdapter) ResetTaskSyncState(ctx context.Context, taskID string) error {
	return a.store.ResetTaskSyncState(ctx, taskID)
}

func (a *StoreEngineAdapter) MarkRemoteAuthExpired(ctx context.Context, remoteID, errMsg string) error {
	return a.store.UpdateRemoteStatus(ctx, remoteID, "auth_expired", errMsg)
}

func (a *StoreEngineAdapter) LoadBaseline(ctx context.Context, taskID string) (map[string]engine.BaselineEntry, error) {
	rows, err := a.store.LoadBaseline(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]engine.BaselineEntry, len(rows))
	for k, r := range rows {
		out[k] = engine.BaselineEntry{
			RelPath:         r.RelPath,
			EntryType:       engine.EntryType(r.EntryType),
			Size:            r.Size,
			LocalModTimeNs:  r.LocalModTimeNs,
			LocalDev:        r.LocalDev,
			LocalIno:        r.LocalIno,
			LocalHashAlgo:   r.LocalHashAlgo,
			LocalHash:       r.LocalHash,
			RemoteID:        r.RemoteID,
			RemoteSize:      r.RemoteSize,
			RemoteModTimeNs: r.RemoteModTimeNs,
			RemoteHashAlgo:  r.RemoteHashAlgo,
			RemoteHash:      r.RemoteHash,
			RemoteETag:      r.RemoteETag,
			SyncedAt:        r.SyncedAt,
		}
	}
	return out, nil
}

func (a *StoreEngineAdapter) BatchUpdateBaseline(ctx context.Context, taskID string, upserts []engine.BaselineEntry, deletes []string) error {
	rows := make([]store.TreeBaselineRow, 0, len(upserts))
	convergedPaths := make([]string, 0, len(upserts))
	for _, b := range upserts {
		rows = append(rows, toStoreBaselineRow(taskID, b))
		convergedPaths = append(convergedPaths, b.RelPath)
	}
	if err := a.store.BatchUpdateBaseline(ctx, taskID, rows, deletes); err != nil {
		return err
	}
	if len(convergedPaths) > 0 {
		_, _ = a.store.ResolveOpenSkippedConflicts(ctx, taskID, convergedPaths)
	}
	return nil
}

func (a *StoreEngineAdapter) LoadLocalTree(ctx context.Context, taskID string) (map[string]engine.LocalEntry, error) {
	rows, err := a.store.LoadLocalTree(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]engine.LocalEntry, len(rows))
	for k, r := range rows {
		out[k] = engine.LocalEntry{
			RelPath:    r.RelPath,
			RawRelPath: r.RawRelPath,
			EntryType:  engine.EntryType(r.EntryType),
			Size:       r.Size,
			ModTimeNs:  r.ModTimeNs,
			Dev:        r.Dev,
			Ino:        r.Ino,
			HashAlgo:   r.HashAlgo,
			Hash:       r.Hash,
			SnapshotID: r.SnapshotID,
			Skipped:    r.Skipped,
		}
	}
	return out, nil
}

func (a *StoreEngineAdapter) SaveLocalSnapshot(ctx context.Context, record engine.LocalSnapshotRecord) error {
	rows := make([]store.LocalSnapshotEntryRow, 0, len(record.Entries))
	for _, entry := range record.Entries {
		rows = append(rows, store.LocalSnapshotEntryRow{
			RelPath:    entry.RelPath,
			RawRelPath: entry.RawRelPath,
			EntryType:  string(entry.EntryType),
			Size:       entry.Size,
			ModTimeNs:  entry.ModTimeNs,
			Dev:        entry.Dev,
			Ino:        entry.Ino,
			Skipped:    entry.Skipped,
		})
	}
	return a.store.SaveLocalSnapshot(ctx, store.LocalSnapshotRow{
		Key:        record.Key,
		CreatedAt:  record.CreatedAt,
		EntryCount: len(rows),
		ReportJSON: string(record.ReportJSON),
	}, rows)
}

func (a *StoreEngineAdapter) LoadLocalSnapshot(ctx context.Context, key string) (engine.LocalSnapshotRecord, bool, error) {
	meta, rows, ok, err := a.store.LoadLocalSnapshot(ctx, key)
	if err != nil || !ok {
		return engine.LocalSnapshotRecord{}, ok, err
	}
	entries := make([]engine.LocalEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, engine.LocalEntry{
			RelPath:    row.RelPath,
			RawRelPath: row.RawRelPath,
			EntryType:  engine.EntryType(row.EntryType),
			Size:       row.Size,
			ModTimeNs:  row.ModTimeNs,
			Dev:        row.Dev,
			Ino:        row.Ino,
			Skipped:    row.Skipped,
		})
	}
	return engine.LocalSnapshotRecord{
		Key:        meta.Key,
		CreatedAt:  meta.CreatedAt,
		Entries:    entries,
		ReportJSON: []byte(meta.ReportJSON),
	}, true, nil
}

func (a *StoreEngineAdapter) LoadLocalSnapshotMeta(ctx context.Context, key string) (int64, bool, error) {
	return a.store.LoadLocalSnapshotMeta(ctx, key)
}

func (a *StoreEngineAdapter) PruneLocalSnapshots(ctx context.Context, before int64, maxSnapshots int) error {
	return a.store.PruneLocalSnapshots(ctx, before, maxSnapshots)
}

func localTreeRow(taskID string, gen int64, e engine.LocalEntry) store.TreeLocalRow {
	return store.TreeLocalRow{
		TaskID:     taskID,
		RelPath:    e.RelPath,
		RawRelPath: e.RawRelPath,
		ParentPath: engine.ParentPath(e.RelPath),
		EntryType:  string(e.EntryType),
		Size:       e.Size,
		ModTimeNs:  e.ModTimeNs,
		Dev:        e.Dev,
		Ino:        e.Ino,
		HashAlgo:   e.HashAlgo,
		Hash:       e.Hash,
		SnapshotID: e.SnapshotID,
		ScanGen:    gen,
		Skipped:    e.Skipped,
	}
}

func (a *StoreEngineAdapter) ReplaceLocalTree(ctx context.Context, taskID string, entries map[string]engine.LocalEntry) error {
	gen, err := a.store.NextLocalScanGen(ctx, taskID)
	if err != nil {
		return err
	}
	rows := make([]store.TreeLocalRow, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, localTreeRow(taskID, gen, e))
	}
	return a.store.ReplaceLocalTree(ctx, taskID, gen, rows)
}

func (a *StoreEngineAdapter) ApplyLocalTreeDelta(ctx context.Context, taskID string, upserts []engine.LocalEntry, deletes []string) error {
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	gen, err := a.store.NextLocalScanGen(ctx, taskID)
	if err != nil {
		return err
	}
	rows := make([]store.TreeLocalRow, 0, len(upserts))
	for _, e := range upserts {
		rows = append(rows, localTreeRow(taskID, gen, e))
	}
	return a.store.ApplyLocalDelta(ctx, taskID, gen, rows, deletes)
}

func (a *StoreEngineAdapter) LoadRemoteTree(ctx context.Context, taskID string) (map[string]engine.RemoteEntry, error) {
	rows, err := a.store.LoadRemoteTree(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]engine.RemoteEntry, len(rows))
	for k, r := range rows {
		out[k] = engine.RemoteEntry{
			RelPath:        r.RelPath,
			RawRelPath:     r.RawRelPath,
			EntryType:      engine.EntryType(r.EntryType),
			RemoteID:       r.RemoteID,
			RemoteParentID: r.RemoteParentID,
			Size:           r.Size,
			ModTimeNs:      r.ModTimeNs,
			HashAlgo:       r.HashAlgo,
			Hash:           r.Hash,
			ETag:           r.ETag,
			Skipped:        r.Skipped,
		}
	}
	return out, nil
}

func remoteTreeRow(taskID string, gen int64, e engine.RemoteEntry) store.TreeRemoteRow {
	return store.TreeRemoteRow{
		TaskID:         taskID,
		RelPath:        e.RelPath,
		RawRelPath:     e.RawRelPath,
		ParentPath:     engine.ParentPath(e.RelPath),
		EntryType:      string(e.EntryType),
		RemoteID:       e.RemoteID,
		RemoteParentID: e.RemoteParentID,
		Size:           e.Size,
		ModTimeNs:      e.ModTimeNs,
		HashAlgo:       e.HashAlgo,
		Hash:           e.Hash,
		ETag:           e.ETag,
		ScanGen:        gen,
		Skipped:        e.Skipped,
	}
}

func (a *StoreEngineAdapter) ReplaceRemoteTree(ctx context.Context, taskID string, entries map[string]engine.RemoteEntry) error {
	gen, err := a.store.NextRemoteScanGen(ctx, taskID)
	if err != nil {
		return err
	}
	rows := make([]store.TreeRemoteRow, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, remoteTreeRow(taskID, gen, e))
	}
	return a.store.ReplaceRemoteTree(ctx, taskID, gen, rows)
}

func (a *StoreEngineAdapter) ApplyRemoteTreeDelta(ctx context.Context, taskID string, upserts []engine.RemoteEntry, deletes []string) error {
	if len(upserts) == 0 && len(deletes) == 0 {
		return nil
	}
	gen, err := a.store.NextRemoteScanGen(ctx, taskID)
	if err != nil {
		return err
	}
	rows := make([]store.TreeRemoteRow, 0, len(upserts))
	for _, e := range upserts {
		rows = append(rows, remoteTreeRow(taskID, gen, e))
	}
	return a.store.ApplyRemoteDelta(ctx, taskID, gen, rows, deletes)
}

func (a *StoreEngineAdapter) GlobalFullRescanInterval(ctx context.Context) time.Duration {
	settings, err := a.getSettings(ctx)
	if err != nil {
		return config.DefaultAppSettings().EffectiveFullRescanInterval()
	}
	return settings.EffectiveFullRescanInterval()
}

func (a *StoreEngineAdapter) GlobalSyncFoldersPerRemote(ctx context.Context) (int, error) {
	settings, err := a.getSettings(ctx)
	return settings.SyncFoldersPerRemote, err
}

func (a *StoreEngineAdapter) GlobalWatchThresholds(ctx context.Context) (engine.WatchThresholds, error) {
	settings, err := a.getSettings(ctx)
	return WatchThresholdsFromSettings(settings), err
}

// WatchThresholdsFromSettings maps persisted settings to engine watch thresholds.
func WatchThresholdsFromSettings(settings config.AppSettings) engine.WatchThresholds {
	return engine.WatchThresholds{
		DirtyPathLimit: settings.WatchDirtyPathLimit,
		DirtyDirLimit:  settings.WatchDirtyDirLimit,
		QuotaPercent:   settings.WatchQuotaPercent,
	}
}

func (a *StoreEngineAdapter) ClearTaskRestorePending(ctx context.Context, taskID string) error {
	return a.store.ClearTaskRestorePending(ctx, taskID)
}

func (a *StoreEngineAdapter) ClearTaskMirrorPending(ctx context.Context, taskID string) error {
	return a.store.ClearTaskMirrorPending(ctx, taskID)
}

func (a *StoreEngineAdapter) UpdateTaskLastFullScanAt(ctx context.Context, taskID string, ts int64) error {
	return a.store.UpdateTaskLastFullScanAt(ctx, taskID, ts)
}

func (a *StoreEngineAdapter) CreateAuditRun(ctx context.Context, run engine.AuditRun) error {
	return a.store.CreateAuditRun(ctx, store.AuditRun(run))
}

func (a *StoreEngineAdapter) UpdateAuditRunProgress(ctx context.Context, runID string, total, processed, matched, mismatch, unverifiable, skipped, failed int) error {
	return a.store.UpdateAuditRunProgress(ctx, runID, total, processed, matched, mismatch, unverifiable, skipped, failed)
}

func (a *StoreEngineAdapter) FinalizeAuditRun(ctx context.Context, run engine.AuditRun) error {
	return a.store.FinalizeAuditRun(ctx, store.AuditRun(run))
}

func (a *StoreEngineAdapter) AppendAuditItems(ctx context.Context, items []engine.AuditItem) error {
	rows := make([]store.AuditItem, 0, len(items))
	for _, item := range items {
		rows = append(rows, store.AuditItem(item))
	}
	return a.store.AppendAuditItems(ctx, rows)
}

func (a *StoreEngineAdapter) UpdateAuditReadProgress(ctx context.Context, run engine.AuditRun) error {
	return a.store.UpdateAuditReadProgress(ctx, store.AuditRun(run))
}

func (a *StoreEngineAdapter) ListAuditRuns(ctx context.Context, taskID string, limit int) ([]engine.AuditRun, error) {
	rows, err := a.store.ListAuditRuns(ctx, taskID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]engine.AuditRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, engine.AuditRun(row))
	}
	return out, nil
}

func (a *StoreEngineAdapter) LatestAuditRun(ctx context.Context, taskID string) (engine.AuditRun, bool, error) {
	row, found, err := a.store.LatestAuditRun(ctx, taskID)
	if err != nil || !found {
		return engine.AuditRun{}, found, err
	}
	return engine.AuditRun(row), true, nil
}

func (a *StoreEngineAdapter) LatestAuditRunByMode(ctx context.Context, taskID, mode string) (engine.AuditRun, bool, error) {
	row, found, err := a.store.LatestAuditRunByMode(ctx, taskID, mode)
	if err != nil || !found {
		return engine.AuditRun{}, found, err
	}
	return engine.AuditRun(row), true, nil
}

func (a *StoreEngineAdapter) GlobalAuditInterval(ctx context.Context) (time.Duration, error) {
	settings, err := a.getSettings(ctx)
	if err != nil {
		return 0, err
	}
	return settings.EffectiveAuditInterval(), nil
}

func (a *StoreEngineAdapter) GlobalHashlessAuditConfig(ctx context.Context) (time.Duration, int, error) {
	settings, err := a.getSettings(ctx)
	if err != nil {
		return 0, config.DefaultHashlessAuditSamplePercent, err
	}
	interval, percent := settings.EffectiveHashlessAudit()
	return interval, percent, nil
}

func (a *StoreEngineAdapter) CreateRun(ctx context.Context, run engine.RunRecord) error {
	return a.store.CreateSyncRun(ctx, toStoreRun(run))
}

func (a *StoreEngineAdapter) FinalizeRun(ctx context.Context, run engine.RunRecord, taskStatus, taskError string, nextSyncAt int64) (bool, error) {
	return a.store.FinalizeSyncRun(ctx, toStoreRun(run), taskStatus, taskError, nextSyncAt)
}

func (a *StoreEngineAdapter) RecordConflict(ctx context.Context, taskID, runID string, c engine.Conflict) error {
	localJSON, _ := json.Marshal(c.LocalMeta)
	remoteJSON, _ := json.Marshal(c.RemoteMeta)
	now := time.Now().Unix()
	status, resolvedAt := conflictInitialState(c.ResolutionApplied, now)
	_, err := a.store.RecordConflict(ctx, store.ConflictRecord{
		ID:                ulid.Make().String(),
		TaskID:            taskID,
		RunID:             runID,
		RelPath:           c.RelPath,
		ConflictType:      string(c.ConflictType),
		ResolutionApplied: c.ResolutionApplied,
		ConflictCopyPath:  c.ConflictCopyPath,
		LocalMetaJSON:     string(localJSON),
		RemoteMetaJSON:    string(remoteJSON),
		Status:            status,
		CreatedAt:         now,
		ResolvedAt:        resolvedAt,
		Reason:            c.Reason,
		Suggestion:        c.Suggestion,
	})
	return err
}

// conflictInitialState closes conflicts whose policy already applied a winner:
// local_wins overwrites the remote side in the same run, so leaving the record
// open would keep the conflict center permanently populated. Skipped conflicts
// still need attention and keep their open state.
func conflictInitialState(resolution string, now int64) (status string, resolvedAt int64) {
	if resolution == string(engine.ConflictLocalWins) {
		return "acknowledged", now
	}
	return "open", 0
}

func (a *StoreEngineAdapter) RecordConflicts(ctx context.Context, taskID, runID string, conflicts []engine.Conflict) (int, int, error) {
	if len(conflicts) == 0 {
		return 0, -1, nil
	}
	now := time.Now().Unix()
	records := make([]store.ConflictRecord, len(conflicts))
	for i, c := range conflicts {
		localJSON, _ := json.Marshal(c.LocalMeta)
		remoteJSON, _ := json.Marshal(c.RemoteMeta)
		status, resolvedAt := conflictInitialState(c.ResolutionApplied, now)
		records[i] = store.ConflictRecord{
			ID:                ulid.Make().String(),
			TaskID:            taskID,
			RunID:             runID,
			RelPath:           c.RelPath,
			ConflictType:      string(c.ConflictType),
			ResolutionApplied: c.ResolutionApplied,
			ConflictCopyPath:  c.ConflictCopyPath,
			LocalMetaJSON:     string(localJSON),
			RemoteMetaJSON:    string(remoteJSON),
			Status:            status,
			CreatedAt:         now,
			ResolvedAt:        resolvedAt,
			Reason:            c.Reason,
			Suggestion:        c.Suggestion,
		}
	}
	return a.store.RecordConflicts(ctx, records)
}

func (a *StoreEngineAdapter) CommitFileBaseline(ctx context.Context, taskID string, upsert *engine.BaselineEntry, deletePath string, log engine.TransferLogEntry) error {
	var (
		row    store.TreeBaselineRow
		rowPtr *store.TreeBaselineRow
	)
	if upsert != nil {
		row = toStoreBaselineRow(taskID, *upsert)
		rowPtr = &row
	}
	storeLog := store.TransferLog{
		TaskID: log.TaskID, RunID: log.RunID, ActionType: log.ActionType,
		RelPath: log.RelPath, TargetPath: log.TargetPath, Bytes: log.Bytes,
		DurationMs: log.DurationMs, Status: log.Status, ErrorMsg: log.ErrorMsg, CreatedAt: log.CreatedAt,
	}
	if err := a.store.CommitFileBaselineAndLog(ctx, taskID, rowPtr, deletePath, storeLog); err != nil {
		return fmt.Errorf("commit baseline and transfer log: %w", err)
	}
	if upsert != nil {
		_, _ = a.store.ResolveOpenSkippedConflicts(ctx, taskID, []string{upsert.RelPath})
	}
	return nil
}

// CommitActionResult atomically commits action completion, baseline update, and transfer log.
func (a *StoreEngineAdapter) CommitActionResult(ctx context.Context, taskID string, actionID int64, baselineUpsert *engine.BaselineEntry, baselineDelete string, log engine.TransferLogEntry) error {
	var (
		row    store.TreeBaselineRow
		rowPtr *store.TreeBaselineRow
	)
	if baselineUpsert != nil {
		row = toStoreBaselineRow(taskID, *baselineUpsert)
		rowPtr = &row
	}
	storeLog := store.TransferLog{
		TaskID: log.TaskID, RunID: log.RunID, ActionType: log.ActionType,
		RelPath: log.RelPath, TargetPath: log.TargetPath, Bytes: log.Bytes,
		DurationMs: log.DurationMs, Status: log.Status, ErrorMsg: log.ErrorMsg, CreatedAt: log.CreatedAt,
	}
	return a.store.CommitActionResult(ctx, taskID, actionID, rowPtr, baselineDelete, storeLog)
}

// DeferPendingSyncActions marks remaining pending sync actions for a run as deferred.
func (a *StoreEngineAdapter) DeferPendingSyncActions(ctx context.Context, runID, reason string) error {
	return a.store.DeferPendingSyncActions(ctx, runID, reason)
}

func (a *StoreEngineAdapter) GlobalBandwidthLimits(ctx context.Context) (int, int) {
	settings, err := a.getSettings(ctx)
	if err != nil {
		return 0, 0
	}
	return settings.EffectiveBandwidthLimits(time.Now())
}

func (a *StoreEngineAdapter) GlobalTransferSpace(ctx context.Context) (int64, int64) {
	settings, _ := a.getSettings(ctx)
	return int64(settings.LocalSpaceReserveMiB) << 20, int64(settings.CloudSpaceReserveMiB) << 20
}

func (a *StoreEngineAdapter) GlobalAuditReadBudget(ctx context.Context) int64 {
	settings, _ := a.getSettings(ctx)
	return int64(settings.AuditReadBudgetMiB) << 20
}

// RemoteBatchSize implements engine.RemoteBatchSizeProvider.
func (a *StoreEngineAdapter) RemoteBatchSize(ctx context.Context) int {
	settings, err := a.getSettings(ctx)
	if err != nil {
		return config.DefaultRemoteBatchSize
	}
	return settings.EffectiveRemoteBatchSize()
}

func (a *StoreEngineAdapter) InsertSyncActions(ctx context.Context, runID, taskID string, actions []engine.ActionRecord) ([]int64, error) {
	rows := make([]store.SyncActionRow, 0, len(actions))
	for _, act := range actions {
		rows = append(rows, store.SyncActionRow{
			RunID:        runID,
			TaskID:       taskID,
			Phase:        act.Phase,
			ActionType:   act.ActionType,
			RelPath:      act.RelPath,
			TargetPath:   act.TargetPath,
			EntryType:    act.EntryType,
			Size:         act.Size,
			State:        act.State,
			RetryCount:   act.RetryCount,
			ErrorMsg:     act.ErrorMsg,
			ProgressJSON: act.ProgressJSON,
		})
	}
	return a.store.InsertSyncActions(ctx, runID, taskID, rows)
}

func (a *StoreEngineAdapter) UpdateSyncActionState(ctx context.Context, actionID int64, state, errMsg string) error {
	return a.store.UpdateSyncActionState(ctx, actionID, state, errMsg)
}

func (a *StoreEngineAdapter) CheckpointActionProgress(ctx context.Context, actionID int64, progressJSON string) error {
	return a.store.CheckpointSyncActionProgress(ctx, actionID, progressJSON)
}

func (a *StoreEngineAdapter) ListResumableActions(ctx context.Context, taskID string) ([]engine.ResumableAction, error) {
	rows, err := a.store.ListResumableSyncActions(ctx, taskID)
	if err != nil {
		return nil, err
	}
	out := make([]engine.ResumableAction, 0, len(rows))
	for _, row := range rows {
		out = append(out, engine.ResumableAction{
			ID:           row.ID,
			RunID:        row.RunID,
			Phase:        row.Phase,
			ActionType:   row.ActionType,
			RelPath:      row.RelPath,
			TargetPath:   row.TargetPath,
			ProgressJSON: row.ProgressJSON,
		})
	}
	return out, nil
}

func (a *StoreEngineAdapter) ListCompletedMoveTargets(ctx context.Context, runID string) ([]engine.CompletedMoveTarget, error) {
	rows, err := a.store.ListCompletedMoveTargets(ctx, runID)
	if err != nil {
		return nil, err
	}
	out := make([]engine.CompletedMoveTarget, 0, len(rows))
	for _, row := range rows {
		out = append(out, engine.CompletedMoveTarget{
			ActionType: row.ActionType,
			TargetPath: row.TargetPath,
		})
	}
	return out, nil
}

func (a *StoreEngineAdapter) HasResumableActions(ctx context.Context, taskID string) (bool, error) {
	return a.store.HasResumableSyncActions(ctx, taskID)
}

func toStoreBaselineRow(taskID string, b engine.BaselineEntry) store.TreeBaselineRow {
	synced := b.SyncedAt
	if synced == 0 {
		synced = time.Now().Unix()
	}
	return store.TreeBaselineRow{
		TaskID:          taskID,
		RelPath:         b.RelPath,
		ParentPath:      engine.ParentPath(b.RelPath),
		EntryType:       string(b.EntryType),
		Size:            b.Size,
		LocalModTimeNs:  b.LocalModTimeNs,
		LocalDev:        b.LocalDev,
		LocalIno:        b.LocalIno,
		LocalHashAlgo:   b.LocalHashAlgo,
		LocalHash:       b.LocalHash,
		RemoteID:        b.RemoteID,
		RemoteSize:      b.RemoteSize,
		RemoteModTimeNs: b.RemoteModTimeNs,
		RemoteHashAlgo:  b.RemoteHashAlgo,
		RemoteHash:      b.RemoteHash,
		RemoteETag:      b.RemoteETag,
		SyncedAt:        synced,
	}
}

func toStoreRun(r engine.RunRecord) store.SyncRun {
	return store.SyncRun{
		ID:            r.ID,
		TaskID:        r.TaskID,
		TriggerType:   r.TriggerType,
		Status:        r.Status,
		FilesScanned:  r.FilesScanned,
		UploadedCnt:   r.UploadedCnt,
		DownloadedCnt: r.DownloadedCnt,
		MovedCnt:      r.MovedCnt,
		DeletedCnt:    r.DeletedCnt,
		ConflictCnt:   r.ConflictCnt,
		FailedCnt:     r.FailedCnt,
		BytesUp:       r.BytesUp,
		BytesDown:     r.BytesDown,
		ErrorSummary:  r.ErrorSummary,
		StartedAt:     r.StartedAt,
		FinishedAt:    r.FinishedAt,

		LocalScanType:   r.LocalScanType,
		LocalScanReason: r.LocalScanReason,
	}
}

// isNotFound checks store.ErrNotFound cleanly.
func isNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}
