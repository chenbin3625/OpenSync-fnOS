package engine

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

var ErrDeletePlanChanged = errors.New("删除计划已失效，请重新检查任务后确认")

type deletePlan struct {
	id         string
	digest     string
	diffAt     time.Time
	expiresAt  time.Time
	mirror     *MirrorPlanPreview
	details    DeletePlanDetails
	file       *os.File
	expiration *time.Timer
	readers    int
	closed     bool
}

const planTTL = 30 * time.Minute

func (s *Scheduler) DeletePlanID(taskID string) string {
	id, _ := s.DeletePlanPreview(taskID)
	return id
}

func (s *Scheduler) DeletePlanPreview(taskID string) (string, *MirrorPlanPreview) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr := s.tasks[taskID]; tr != nil && tr.circuitOpen && tr.deletePlan.valid() {
		return tr.deletePlan.id, tr.deletePlan.mirror
	}
	return "", nil
}

type MirrorPlanPreview struct {
	AddedFiles       int              `json:"added_files"`
	OverwrittenFiles int              `json:"overwritten_files"`
	DeletedFiles     int              `json:"deleted_files"`
	DeletedDirs      int              `json:"deleted_dirs"`
	DeletedBytes     int64            `json:"deleted_bytes"`
	Deletions        []MirrorDeletion `json:"deletions"`
}

type MirrorDeletion struct {
	Path        string `json:"path"`
	IsDirectory bool   `json:"is_directory"`
}

// DeletePlanItem is one operation in a pending approval plan. SizeKnown keeps
// zero-byte files distinct from directory or provider-unknown sizes.
type DeletePlanItem struct {
	Operation   string    `json:"operation"`
	Direction   string    `json:"direction"`
	Path        string    `json:"path"`
	TargetPath  string    `json:"target_path,omitempty"`
	EntryType   EntryType `json:"entry_type"`
	Size        int64     `json:"size"`
	SizeKnown   bool      `json:"size_known"`
	Overwrite   bool      `json:"overwrite,omitempty"`
	Destination string    `json:"destination,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

type DeletePlanSummary struct {
	TotalOperations  int   `json:"total_operations"`
	DeleteFiles      int   `json:"delete_files"`
	DeleteDirs       int   `json:"delete_dirs"`
	TransferFiles    int   `json:"transfer_files"`
	OverwriteFiles   int   `json:"overwrite_files"`
	TransferBytes    int64 `json:"transfer_bytes"`
	UnknownTransfers int   `json:"unknown_transfers"`
	CleanupBytes     int64 `json:"cleanup_bytes"`
	UnknownCleanup   int   `json:"unknown_cleanup"`
}

type DeletePlanDetails struct {
	ID          string            `json:"id"`
	CreatedAt   int64             `json:"created_at"`
	Summary     DeletePlanSummary `json:"summary"`
	Items       []DeletePlanItem  `json:"items"`
	Total       int               `json:"total"`
	Offset      int               `json:"offset"`
	Limit       int               `json:"limit"`
	HasMore     bool              `json:"has_more"`
	NextOffset  int               `json:"next_offset,omitempty"`
	Directories []PlanDirectory   `json:"directories,omitempty"`
}

type PlanDirectory struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
}

func (p *deletePlan) valid() bool {
	return p != nil && !p.closed && time.Now().Before(p.expiresAt)
}

func (p *deletePlan) close() {
	if p != nil {
		if p.expiration != nil {
			p.expiration.Stop()
		}
		p.closed = true
		if p.readers == 0 && p.file != nil {
			_ = p.file.Close()
			p.file = nil
		}
	}
}

func (s *Scheduler) DiscardPlan(taskID, planID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if plan := s.previewPlans[taskID]; plan != nil && plan.id == planID {
		plan.close()
		delete(s.previewPlans, taskID)
	}
	if tr := s.tasks[taskID]; tr != nil && !tr.running && tr.deletePlan != nil && tr.deletePlan.id == planID {
		tr.clearDeletePlan()
	}
}

func (tr *taskRuntime) clearDeletePlan() {
	tr.deletePlan.close()
	tr.deletePlan = nil
}

// expirePlan is called while s.mu is held, after installing a plan.
func (s *Scheduler) expirePlan(taskID string, plan *deletePlan, preview bool) {
	plan.expiration = time.AfterFunc(planTTL, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if preview {
			if s.previewPlans[taskID] == plan {
				delete(s.previewPlans, taskID)
				plan.close()
			}
		} else if tr := s.tasks[taskID]; tr != nil && tr.deletePlan == plan {
			tr.clearDeletePlan()
		}
	})
}

func (s *Scheduler) planLocked(taskID, planID string) *deletePlan {
	if tr := s.tasks[taskID]; tr != nil && tr.circuitOpen && tr.deletePlan.valid() && tr.deletePlan.id == planID {
		return tr.deletePlan
	}
	if plan := s.previewPlans[taskID]; plan.valid() && plan.id == planID {
		return plan
	}
	return nil
}

// ReadPlan decodes one item at a time from the temporary plan file.
func (s *Scheduler) ReadPlan(ctx context.Context, taskID, planID, operation, direction, query, directory string, offset, limit int, export func(DeletePlanItem) error) (DeletePlanDetails, error) {
	s.mu.Lock()
	plan := s.planLocked(taskID, planID)
	if plan != nil {
		plan.readers++
	}
	s.mu.Unlock()
	if plan == nil {
		return DeletePlanDetails{}, ErrDeletePlanChanged
	}
	defer func() {
		s.mu.Lock()
		plan.readers--
		if plan.closed && plan.readers == 0 && plan.file != nil {
			_ = plan.file.Close()
			plan.file = nil
		}
		s.mu.Unlock()
	}()
	page := plan.details
	page.Offset, page.Limit = max(0, offset), min(limit, 500)
	if page.Limit <= 0 {
		page.Limit = 100
	}
	hasFilter := operation != "" || direction != "" || query != "" || directory != ""
	var directories map[string]int
	if export == nil {
		page.Items = make([]DeletePlanItem, 0, page.Limit)
		if hasFilter {
			page.Total = 0
			page.Directories = nil
			directories = make(map[string]int)
		}
	} else {
		page.Items = nil
	}
	query = strings.ToLower(query)
	skipped := 0
	decoder := json.NewDecoder(bufio.NewReader(io.NewSectionReader(plan.file, 0, 1<<63-1)))
	for {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		var item DeletePlanItem
		err := decoder.Decode(&item)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return page, err
		}
		if operation != "" && item.Operation != operation {
			continue
		}
		if direction != "" && item.Direction != direction {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(item.Path), query) && !strings.Contains(strings.ToLower(item.TargetPath), query) {
			continue
		}
		if directory == "." && path.Dir(item.Path) != "." || directory != "" && directory != "." && item.Path != directory && !strings.HasPrefix(item.Path, directory+"/") {
			continue
		}
		if export != nil {
			if err := export(item); err != nil {
				return page, err
			}
			continue
		}
		if !hasFilter {
			if skipped < page.Offset {
				skipped++
				continue
			}
			page.Items = append(page.Items, item)
			if len(page.Items) >= page.Limit {
				break
			}
			continue
		}
		dir := path.Dir(item.Path)
		if len(directories) < 100 || directories[dir] > 0 {
			directories[dir]++
		}
		if page.Total >= page.Offset && len(page.Items) < page.Limit {
			page.Items = append(page.Items, item)
		}
		page.Total++
	}
	if export != nil {
		return page, nil
	}
	page.HasMore = page.Offset < page.Total && len(page.Items) < page.Total-page.Offset
	if page.HasMore {
		page.NextOffset = page.Offset + len(page.Items)
	}
	if hasFilter {
		for dir, count := range directories {
			page.Directories = append(page.Directories, PlanDirectory{Path: dir, Count: count})
		}
		slices.SortFunc(page.Directories, func(a, b PlanDirectory) int { return cmp.Compare(a.Path, b.Path) })
	}
	return page, nil
}

func (s *Scheduler) DeletePlanSummary(taskID string) (string, *DeletePlanSummary, *MirrorPlanPreview) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr := s.tasks[taskID]
	if tr == nil || !tr.circuitOpen || !tr.deletePlan.valid() {
		return "", nil, nil
	}
	summary := tr.deletePlan.details.Summary
	var mirror *MirrorPlanPreview
	if tr.deletePlan.mirror != nil {
		copy := *tr.deletePlan.mirror
		copy.Deletions = []MirrorDeletion{}
		mirror = &copy
	}
	return tr.deletePlan.id, &summary, mirror
}

func buildDeletePlan(ctx context.Context, planID string, actions []Action, local map[string]LocalEntry, remote map[string]RemoteEntry, extra []DeletePlanItem) (*deletePlan, error) {
	file, err := os.CreateTemp("", "opensync-plan-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil {
		_ = file.Close()
		return nil, err
	}
	now := time.Now()
	plan := &deletePlan{id: planID, file: file, expiresAt: now.Add(planTTL), details: DeletePlanDetails{ID: planID, CreatedAt: now.Unix()}}
	writer := bufio.NewWriter(file)
	encoder := json.NewEncoder(writer)
	summary := &plan.details.Summary
	directories := make(map[string]int)
	recordDir := func(p string) {
		dir := path.Dir(p)
		if len(directories) < 100 || directories[dir] > 0 {
			directories[dir]++
		}
	}
	for _, action := range actions {
		if err := ctx.Err(); err != nil {
			plan.close()
			return nil, err
		}
		item := DeletePlanItem{Operation: string(action.Type), Path: action.RelPath, TargetPath: action.TargetPath, EntryType: action.EntryType, Size: action.Size, Overwrite: action.Overwrite}
		switch action.Type {
		case ActionUpload, ActionMkdirRemote, ActionMoveRemote:
			item.Direction = "to_remote"
		case ActionDownload, ActionMkdirLocal, ActionMoveLocal:
			item.Direction = "to_local"
		case ActionDeleteLocal:
			item.Direction, item.Destination = "local", "permanent_local"
		case ActionTrashLocal:
			item.Direction, item.Destination = "local", "local_trash"
		case ActionDeleteRemote:
			item.Direction, item.Destination = "remote", "provider_delete"
		default:
			item.Direction = "both"
		}
		if action.Type == ActionUpload && remote[action.RelPath].EntryType == EntryFile || action.Type == ActionDownload && local[action.RelPath].EntryType == EntryFile {
			item.Overwrite = true
		}
		item.SizeKnown = action.EntryType == EntryFile && action.Size >= 0
		summary.TotalOperations++
		if action.Type == ActionDeleteLocal || action.Type == ActionTrashLocal || action.Type == ActionDeleteRemote {
			if action.EntryType == EntryDir {
				summary.DeleteDirs++
			} else {
				summary.DeleteFiles++
				if item.SizeKnown {
					summary.CleanupBytes += item.Size
				} else {
					summary.UnknownCleanup++
				}
			}
		}
		if action.Type == ActionUpload || action.Type == ActionDownload || action.Type == ActionConflictKeepBoth {
			summary.TransferFiles++
			if item.Overwrite {
				summary.OverwriteFiles++
			}
			if action.Type == ActionConflictKeepBoth {
				item.SizeKnown = false
			}
			if item.SizeKnown {
				summary.TransferBytes += item.Size
			} else {
				summary.UnknownTransfers++
			}
		}
		if err := encoder.Encode(item); err != nil {
			plan.close()
			return nil, err
		}
		recordDir(item.Path)
		plan.details.Total++
	}
	for _, item := range extra {
		if err := ctx.Err(); err != nil {
			plan.close()
			return nil, err
		}
		if err := encoder.Encode(item); err != nil {
			plan.close()
			return nil, err
		}
		recordDir(item.Path)
		plan.details.Total++
	}
	for dir, count := range directories {
		plan.details.Directories = append(plan.details.Directories, PlanDirectory{Path: dir, Count: count})
	}
	slices.SortFunc(plan.details.Directories, func(a, b PlanDirectory) int { return cmp.Compare(a.Path, b.Path) })
	if err := writer.Flush(); err != nil {
		plan.close()
		return nil, err
	}
	return plan, nil
}

func summarizeMirrorPlan(actions []Action) *MirrorPlanPreview {
	const maxDeletionSamples = 50
	preview := &MirrorPlanPreview{Deletions: []MirrorDeletion{}}
	for _, action := range actions {
		switch action.Type {
		case ActionUpload, ActionDownload:
			if action.Overwrite {
				preview.OverwrittenFiles++
			} else {
				preview.AddedFiles++
			}
		case ActionDeleteLocal, ActionTrashLocal, ActionDeleteRemote:
			isDir := action.EntryType == EntryDir
			if isDir {
				preview.DeletedDirs++
			} else {
				preview.DeletedFiles++
				preview.DeletedBytes += action.Size
			}
			if len(preview.Deletions) < maxDeletionSamples {
				preview.Deletions = append(preview.Deletions, MirrorDeletion{Path: action.RelPath, IsDirectory: isDir})
			}
		}
	}
	return preview
}

func deletionPlanDigest(spec TaskSpec, dev, ino uint64, actions []Action, local map[string]LocalEntry, remote map[string]RemoteEntry) string {
	type deletion struct {
		Action        Action
		Local         LocalEntry
		Remote        RemoteEntry
		TargetLocal   LocalEntry
		TargetRemote  RemoteEntry
		LogicalSHA256 string `json:"logical_sha256,omitempty"`
	}
	execScope := struct {
		TaskID, RemoteID, LocalPath, RemotePath string
		RemoteRevision                          int64
		Mode                                    SyncMode
		ConflictPolicy                          ConflictPolicy
		DeletePolicy                            DeletePolicy
		Crypt                                   bool
		Dev, Ino                                uint64
	}{spec.ID, spec.RemoteID, spec.LocalPath, spec.RemotePath, spec.RemoteRevision,
		spec.Mode, spec.ConflictPolicy, spec.DeletePolicy, spec.CryptEnabled, dev, ino}
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	_ = encoder.Encode(execScope)
	_ = encoder.Encode(struct {
		IgnoreRules        []string
		MinBytes, MaxBytes int64
		NormalizeNFC       bool
		CompressionEnabled bool
		CompressionMode    string
		CompressionLevel   int
		StrictHashes       bool
	}{spec.IgnoreRules, spec.MinFileSizeBytes, spec.MaxFileSizeBytes, spec.NormalizeNFC,
		spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel, spec.StrictHashVerification})
	for _, action := range actions {
		entry := local[action.RelPath]
		entry.SnapshotID = ""
		observed := remote[action.RelPath]
		var targetLocal LocalEntry
		var targetRemote RemoteEntry
		if action.TargetPath != "" {
			targetLocal = local[action.TargetPath]
			targetLocal.SnapshotID = ""
			targetRemote = remote[action.TargetPath]
		}
		_ = encoder.Encode(deletion{action, entry, observed, targetLocal, targetRemote, observed.LogicalSHA256})
	}
	return hex.EncodeToString(hash.Sum(nil))
}
