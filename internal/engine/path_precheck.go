package engine

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/chenbin3625/OpenSync-fnOS/internal/provider"
)

// PathPrecheckIssue is one path that cannot be pushed to the remote under the
// configured driver's naming rules.
type PathPrecheckIssue struct {
	RelPath   string `json:"rel_path"`
	Component string `json:"component,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Reason    string `json:"reason"`
}

// PathPrecheckReport is the per-round (and per-task-creation) path
// compatibility report for the remote driver.
type PathPrecheckReport struct {
	Applicable            bool                `json:"applicable"`
	Driver                string              `json:"driver"`
	DriverName            string              `json:"driver_name"`
	RulesSource           string              `json:"rules_source"`
	DriverCaseInsensitive bool                `json:"driver_case_insensitive"`
	CheckedPaths          int                 `json:"checked_paths"`
	IncompatibleCount     int                 `json:"incompatible_count"`
	Items                 []PathPrecheckIssue `json:"items"`
}

// PathPrecheckSource returns the official-reference note for driver.
func PathPrecheckSource(driver provider.DriverType) string {
	return provider.NamingRulesFor(driver).Source
}

func precheckDriverName(driver provider.DriverType) string {
	switch driver {
	case provider.DriverOneDrive:
		return "OneDrive"
	case provider.DriverGDrive:
		return "Google Drive"
	case provider.DriverWebDAV:
		return "WebDAV"
	case provider.DriverS3:
		return "S3"
	case provider.DriverPan123:
		return "123云盘"
	case provider.DriverQuark:
		return "夸克网盘"
	case provider.DriverUC:
		return "UC网盘"
	case provider.DriverSMB:
		return "SMB"
	case provider.DriverSFTP:
		return "SFTP"
	case provider.DriverDropbox:
		return "Dropbox"
	case provider.DriverMega:
		return "MEGA"
	case provider.DriverPCloud:
		return "pCloud"
	case provider.DriverICloudDrive:
		return "iCloud Drive"
	default:
		return string(driver)
	}
}

// NewPathPrecheckReport returns a report skeleton carrying driver metadata
// with Applicable=false. Callers set Applicable when checking actually runs
// (upload-only/bidirectional tasks).
func NewPathPrecheckReport(driver provider.DriverType) PathPrecheckReport {
	rules := provider.NamingRulesFor(driver)
	return PathPrecheckReport{
		Driver:                string(driver),
		DriverName:            precheckDriverName(driver),
		RulesSource:           rules.Source,
		DriverCaseInsensitive: rules.CaseInsensitive,
		Items:                 []PathPrecheckIssue{},
	}
}

// PrecheckPaths validates a set of remote-relative paths against driver's
// naming rules and reports both rule violations and case-insensitive
// collisions. The result is deterministic (sorted by rel_path).
func PrecheckPaths(driver provider.DriverType, remoteRoot string, relPaths []string) PathPrecheckReport {
	rules := provider.NamingRulesFor(driver)
	unique := make([]string, 0, len(relPaths))
	seen := make(map[string]struct{}, len(relPaths))
	for _, raw := range relPaths {
		p := NormalizeRelPath(raw)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	sort.Strings(unique)

	report := NewPathPrecheckReport(driver)
	report.Applicable = true
	report.CheckedPaths = len(unique)

	// ruleIssues maps a path to its combined reasons. Duplicate paths are
	// collapsed into one report item so IncompatibleCount is a path count.
	ruleIssues := make(map[string]PathPrecheckIssue)
	for _, p := range unique {
		violations := rules.ValidatePath(remoteRoot, p)
		if len(violations) == 0 {
			continue
		}
		reasons := make([]string, 0, len(violations))
		seenReasons := make(map[string]struct{}, len(violations))
		for _, v := range violations {
			if _, ok := seenReasons[v.Reason]; ok {
				continue
			}
			seenReasons[v.Reason] = struct{}{}
			reasons = append(reasons, v.Reason)
		}
		ruleIssues[p] = PathPrecheckIssue{
			RelPath:   p,
			Component: violations[0].Component,
			Kind:      violations[0].Kind,
			Reason:    strings.Join(reasons, "；"),
		}
	}

	// Case-insensitive collision detection: two distinct local paths whose
	// case-folded forms are equal cannot coexist on OneDrive/SMB/etc. Keep the
	// lexicographically first path and skip the rest (and their subtrees).
	skippedPrefixes := make([]string, 0)
	if rules.CaseInsensitive {
		folded := make(map[string]string, len(unique))
		for _, p := range unique {
			fold := strings.ToLower(p)
			if winner, ok := folded[fold]; ok && winner != p {
				if hasSkippedPrefix(p, skippedPrefixes) {
					continue
				}
				skippedPrefixes = append(skippedPrefixes, p)
				ruleIssues[p] = PathPrecheckIssue{
					RelPath:   p,
					Component: filepath.Base(p),
					Kind:      "case_collision",
					Reason:    fmt.Sprintf("路径 %q 与 %q 在大小写不敏感的云盘上冲突", p, winner),
				}
				continue
			}
			folded[fold] = p
		}
	}

	for _, p := range unique {
		if issue, ok := ruleIssues[p]; ok {
			report.Items = append(report.Items, issue)
		}
	}
	report.IncompatibleCount = len(report.Items)
	return report
}

func hasSkippedPrefix(p string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

// applyPathPrecheck validates the local snapshot before ComputeDiff and marks
// every incompatible path (and its descendants) as Skipped. ComputeDiff
// already treats Skipped entries as deferred: it emits no upload/mkdir/move
// for them and preserves their baseline, so a skipped path is never mistaken
// for a deletion that should be propagated to the other side.
func applyPathPrecheck(driver provider.DriverType, remoteRoot string, localSnap map[string]LocalEntry) PathPrecheckReport {
	paths := make([]string, 0, len(localSnap))
	for p, entry := range localSnap {
		if entry.Skipped {
			continue
		}
		paths = append(paths, p)
	}
	report := PrecheckPaths(driver, remoteRoot, paths)
	if report.IncompatibleCount == 0 {
		return report
	}
	for _, issue := range report.Items {
		prefix := issue.RelPath + "/"
		for p, entry := range localSnap {
			if p != issue.RelPath && !strings.HasPrefix(p, prefix) {
				continue
			}
			if entry.Skipped {
				continue
			}
			entry.Skipped = true
			localSnap[p] = entry
		}
	}
	return report
}

// PrecheckLocalDirectory scans only file/folder names under localRoot (no
// content hashes) and reports paths that the driver cannot store. It is used
// by the task-creation wizard before a task exists. Ignored and engine-reserved
// entries are excluded exactly as the normal scanner excludes them.
func PrecheckLocalDirectory(
	ctx context.Context,
	localRoot string,
	driver provider.DriverType,
	remoteRoot string,
	userIgnoreRules []string,
	normalizeNFC bool,
) (PathPrecheckReport, error) {
	root, err := openLocalRoot(localRoot)
	if err != nil {
		return PathPrecheckReport{}, err
	}
	defer root.Close()
	ignore := buildTaskIgnoreMatcher(userIgnoreRules)

	paths := make([]string, 0)
	walkErr := fs.WalkDir(root.FS(), ".", func(rawRelPath string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if rawRelPath == "." {
				return walkErr
			}
			// Unreadable entries are reported by the normal scan; the name
			// precheck simply cannot see them.
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if rawRelPath == "." {
			return nil
		}
		relPath := NormalizeRelPathNFC(NormalizeRelPath(rawRelPath), normalizeNFC)
		if relPath == "" {
			return nil
		}
		if isReservedLocalName(filepath.Base(relPath)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if ignore.Match(relPath, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		paths = append(paths, relPath)
		return nil
	})
	if walkErr != nil {
		return PathPrecheckReport{}, walkErr
	}
	return PrecheckPaths(driver, remoteRoot, paths), nil
}

// FormatPathPrecheckSummary renders the run-summary line shown in sync run
// history when a round skipped incompatible paths.
func FormatPathPrecheckSummary(report PathPrecheckReport) string {
	if report.IncompatibleCount == 0 {
		return ""
	}
	first := report.Items[0]
	sample := first.RelPath
	if first.Reason != "" {
		sample = fmt.Sprintf("%s（%s）", first.RelPath, first.Reason)
	}
	return fmt.Sprintf(
		"跳过 %d 个与%s命名规则不兼容的路径，示例：%s",
		report.IncompatibleCount, report.DriverName, sample,
	)
}
