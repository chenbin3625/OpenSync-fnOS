package engine

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
)

// quarantineRoots converts scan issues into the diff's quarantine map. The
// first issue for a root wins; its reason is informational only.
func quarantineRoots(issues []PathIssue) map[string]string {
	if len(issues) == 0 {
		return nil
	}
	roots := make(map[string]string, len(issues))
	for _, issue := range issues {
		if _, exists := roots[issue.RelPath]; exists {
			continue
		}
		roots[issue.RelPath] = issue.Reason
	}
	return roots
}

// pathIssueConflicts turns quarantined paths into conflict-list records. One
// record is emitted per affected raw remote path so NFC/NFD twins are both
// visible to the user, together with the reason and suggested fix.
func pathIssueConflicts(issues []PathIssue) []Conflict {
	if len(issues) == 0 {
		return nil
	}
	conflicts := make([]Conflict, 0, len(issues))
	seen := make(map[string]bool, len(issues))
	for _, issue := range issues {
		paths := issue.AffectedPaths
		if len(paths) == 0 && issue.RelPath != "" {
			paths = []string{issue.RelPath}
		}
		for _, p := range paths {
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			conflicts = append(conflicts, Conflict{
				RelPath:           p,
				ConflictType:      ConflictTypePathQuarantine,
				ResolutionApplied: "skipped",
				Reason:            issue.Reason,
				Suggestion:        issue.Suggestion,
			})
		}
	}
	return conflicts
}

func pathIssueDisplayPaths(issues []PathIssue) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(issues))
	for _, issue := range issues {
		paths := issue.AffectedPaths
		if len(paths) == 0 && issue.RelPath != "" {
			paths = []string{issue.RelPath}
		}
		for _, p := range paths {
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// formatPathIssueSummary produces the run's Chinese partial-status summary.
func formatPathIssueSummary(issues []PathIssue) string {
	paths := pathIssueDisplayPaths(issues)
	if len(paths) == 0 {
		return ""
	}
	sample := paths
	if len(sample) > 5 {
		sample = sample[:5]
	}
	suffix := ""
	if len(paths) > len(sample) {
		suffix = " 等"
	}
	return "远端 " + strconv.Itoa(len(paths)) + " 个路径因云端状态不明确已隔离本轮同步（" +
		strings.Join(sample, "、") + suffix + "），详见冲突列表；其余路径已继续同步"
}

func joinSummaryParts(parts ...string) string {
	nonEmpty := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "；")
}

// recordPathIssueConflicts persists quarantine records when no executor pass
// runs (for example when the mass-delete circuit opens). Normal executions let
// the executor record diffRes.Conflicts, which includes these records.
func (s *Scheduler) recordPathIssueConflicts(ctx context.Context, taskID, runID string, issues []PathIssue) {
	conflicts := pathIssueConflicts(issues)
	if len(conflicts) == 0 {
		return
	}
	if batchStore, ok := s.store.(ConflictBatchStore); ok {
		if _, _, err := batchStore.RecordConflicts(ctx, taskID, runID, conflicts); err != nil {
			slog.Warn("could not record quarantined remote paths", "task_id", taskID, "run_id", runID, "error", err)
		}
		return
	}
	for _, c := range conflicts {
		if err := s.store.RecordConflict(ctx, taskID, runID, c); err != nil {
			slog.Warn("could not record quarantined remote path", "task_id", taskID, "run_id", runID, "path", c.RelPath, "error", err)
		}
	}
}
