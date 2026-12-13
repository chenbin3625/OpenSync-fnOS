package engine

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
)

var ErrDeletePlanChanged = errors.New("删除计划已失效，请重新检查任务后确认")

type deletePlan struct {
	id     string
	digest string
	mirror *MirrorPlanPreview
}

func (s *Scheduler) DeletePlanID(taskID string) string {
	id, _ := s.DeletePlanPreview(taskID)
	return id
}

func (s *Scheduler) DeletePlanPreview(taskID string) (string, *MirrorPlanPreview) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr := s.tasks[taskID]; tr != nil && tr.circuitOpen && tr.deletePlan != nil {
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
		LogicalSHA256 string `json:"logical_sha256,omitempty"`
	}
	var entries []deletion
	for _, action := range actions {
		switch action.Type {
		case ActionDeleteLocal, ActionTrashLocal, ActionDeleteRemote:
		default:
			if !spec.Mode.IsMirror() {
				continue
			}
		}
		entry := local[action.RelPath]
		entry.SnapshotID = ""
		observed := remote[action.RelPath]
		entries = append(entries, deletion{action, entry, observed, observed.LogicalSHA256})
	}
	slices.SortFunc(entries, func(a, b deletion) int {
		if order := cmp.Compare(a.Action.RelPath, b.Action.RelPath); order != 0 {
			return order
		}
		return cmp.Compare(a.Action.Type, b.Action.Type)
	})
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
	if spec.Mode.IsMirror() {
		_ = encoder.Encode(struct {
			IgnoreRules        []string
			MinBytes, MaxBytes int64
			NormalizeNFC       bool
			CompressionEnabled bool
			CompressionMode    string
			CompressionLevel   int
		}{spec.IgnoreRules, spec.MinFileSizeBytes, spec.MaxFileSizeBytes, spec.NormalizeNFC,
			spec.CompressionEnabled, spec.CompressionMode, spec.CompressionLevel})
	}
	_ = encoder.Encode(entries)
	return hex.EncodeToString(hash.Sum(nil))
}
