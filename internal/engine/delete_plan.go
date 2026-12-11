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
}

func (s *Scheduler) DeletePlanID(taskID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr := s.tasks[taskID]; tr != nil && tr.circuitOpen && tr.deletePlan != nil {
		return tr.deletePlan.id
	}
	return ""
}

func deletionPlanDigest(spec TaskSpec, dev, ino uint64, actions []Action, local map[string]LocalEntry, remote map[string]RemoteEntry) string {
	type deletion struct {
		Action Action
		Local  LocalEntry
		Remote RemoteEntry
	}
	var entries []deletion
	for _, action := range actions {
		switch action.Type {
		case ActionDeleteLocal, ActionTrashLocal, ActionDeleteRemote:
			entry := local[action.RelPath]
			// Provenance IDs change on every fresh scan and must not invalidate
			// an otherwise identical deletion plan.
			entry.SnapshotID = ""
			entries = append(entries, deletion{action, entry, remote[action.RelPath]})
		}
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
	_ = encoder.Encode(entries)
	return hex.EncodeToString(hash.Sum(nil))
}
