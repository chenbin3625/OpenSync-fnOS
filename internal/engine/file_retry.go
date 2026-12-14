package engine

import (
	"context"
	"strings"
)

func (s *Scheduler) RetryFailedPaths(ctx context.Context, taskID string, paths map[string]ActionType) error {
	selection := make(map[string]ActionType, len(paths))
	for rel, action := range paths {
		if !isCleanRelPath(rel) || action != ActionUpload && action != ActionDownload {
			return ErrFileRetryBlocked
		}
		selection[rel] = action
	}
	if len(selection) == 0 {
		return ErrFileRetryBlocked
	}
	interval := s.effectiveFullRescanInterval(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, err := s.enqueueRunLocked(ctx, taskID, TriggerFileRetry, "", true, interval, selection)
	if err == nil && queue != nil {
		s.dispatchRemoteRunsLocked(queue)
	}
	return err
}

// selectFileRetries uses the current diff. It can create necessary parent
// directories, but it cannot move, delete or resolve a conflicting entry.
func selectFileRetries(diff DiffResult, paths map[string]ActionType, caseInsensitive bool) DiffResult {
	blocked := make(map[string]bool)
	for _, conflict := range diff.Conflicts {
		blocked[conflict.RelPath] = true
	}
	for _, action := range diff.Actions {
		switch action.Type {
		case ActionDeleteLocal, ActionDeleteRemote, ActionTrashLocal, ActionMoveLocal, ActionMoveRemote, ActionConflictKeepBoth:
			blocked[action.RelPath] = true
			if action.TargetPath != "" {
				blocked[action.TargetPath] = true
			}
		}
	}
	if caseInsensitive {
		for rel := range blocked {
			blocked[strings.ToLower(rel)] = true
		}
	}
	parents := make(map[string]ActionType)
	selected := make(map[string]bool)
	for _, action := range diff.Actions {
		if paths[action.RelPath] != action.Type || action.EntryType != EntryFile {
			continue
		}
		rel := action.RelPath
		if caseInsensitive {
			rel = strings.ToLower(rel)
		}
		conflict := false
		for ancestor := rel; ancestor != ""; ancestor = ParentPath(ancestor) {
			if blocked[ancestor] {
				conflict = true
				break
			}
		}
		if conflict {
			continue
		}
		selected[action.RelPath] = true
		mkdir := ActionMkdirRemote
		if action.Type == ActionDownload {
			mkdir = ActionMkdirLocal
		}
		for dir := ParentPath(action.RelPath); dir != ""; dir = ParentPath(dir) {
			parents[string(mkdir)+"\x00"+dir] = mkdir
		}
	}
	var result DiffResult
	for _, action := range diff.Actions {
		if selected[action.RelPath] && paths[action.RelPath] == action.Type || parents[string(action.Type)+"\x00"+action.RelPath] != "" {
			result.Actions = append(result.Actions, action)
		}
	}
	return result
}
