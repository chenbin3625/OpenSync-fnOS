package engine

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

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
	UnreadableCount       int                 `json:"unreadable_count,omitempty"`
}

func precheckDriverName(driver provider.DriverType) string {
	switch driver {
	case provider.DriverWebDAV:
		return "WebDAV"
	case provider.DriverQuark:
		return "夸克网盘"
	case provider.DriverUC:
		return "UC网盘"
	case provider.DriverPan123:
		return "123云盘"
	case provider.DriverCloud189:
		return "天翼云盘"
	case provider.DriverCloud139:
		return "中国移动云盘"
	case provider.DriverWopan:
		return "联通云盘"
	case provider.DriverPan115:
		return "115网盘"
	case provider.DriverAliyunDrive:
		return "阿里云盘"
	case provider.DriverBaiduPan:
		return "百度网盘"
	case provider.DriverCtFile:
		return "城通网盘"
	case provider.DriverHuaweiDrive:
		return "华为云空间"
	case provider.DriverWPS:
		return "WPS云盘"
	case provider.DriverXunlei:
		return "迅雷云盘"
	case provider.DriverGuangYaPan:
		return "光鸭云盘"
	case provider.DriverPikPak:
		return "PikPak"
	case provider.DriverOneDrive:
		return "OneDrive"
	case provider.DriverGDrive:
		return "Google Drive"
	case provider.DriverDropbox:
		return "Dropbox"
	case provider.DriverMega:
		return "MEGA"
	case provider.DriverPCloud:
		return "pCloud"
	case provider.DriverICloudDrive:
		return "iCloud Drive"
	case provider.DriverSFTP:
		return "SFTP"
	case provider.DriverSMB:
		return "SMB"
	case provider.DriverS3:
		return "S3"
	case provider.DriverBox:
		return "Box"
	case provider.DriverAzureBlob:
		return "Azure Blob"
	case provider.DriverSeafile:
		return "Seafile"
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
	compCache := make(map[string]*provider.NamingViolation)
	rootPrefix := strings.Trim(remoteRoot, "/")
	for _, p := range unique {
		var violations []provider.NamingViolation
		cleanRel := strings.Trim(p, "/")
		if cleanRel != "" {
			start := 0
			for i := 0; i <= len(cleanRel); i++ {
				if i < len(cleanRel) && cleanRel[i] != '/' {
					continue
				}
				segment := cleanRel[start:i]
				start = i + 1
				if rules.ForbidPeriodOnlySegments && (segment == "." || segment == "..") {
					violations = append(violations, provider.NamingViolation{
						Kind:      "period_segment",
						Component: segment,
						Reason:    "路径包含 . 或 .. 目录段",
					})
					continue
				}
				v, cached := compCache[segment]
				if !cached {
					v = rules.ValidateComponent(segment)
					compCache[segment] = v
				}
				if v != nil {
					violations = append(violations, *v)
				}
			}
		}
		if rules.MaxPathRunes > 0 || rules.MaxPathBytes > 0 {
			full := strings.Trim(rootPrefix+"/"+cleanRel, "/")
			if rules.MaxPathRunes > 0 {
				if count := utf8.RuneCountInString(full); count > rules.MaxPathRunes {
					violations = append(violations, provider.NamingViolation{
						Kind:      "path_too_long",
						Component: full,
						Reason:    fmt.Sprintf("路径长度 %d 个字符，超过云盘上限 %d", count, rules.MaxPathRunes),
					})
				}
			}
			if rules.MaxPathBytes > 0 {
				if count := len(full); count > rules.MaxPathBytes {
					violations = append(violations, provider.NamingViolation{
						Kind:      "path_too_long",
						Component: full,
						Reason:    fmt.Sprintf("路径长度 %d 字节，超过云盘上限 %d 字节", count, rules.MaxPathBytes),
					})
				}
			}
		}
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
	if rules.CaseInsensitive {
		skippedSet := make(map[string]struct{})
		folded := make(map[string]string, len(unique))
		for _, p := range unique {
			fold := strings.ToLower(p)
			if winner, ok := folded[fold]; ok && winner != p {
				if _, blocked := skippedSet[p]; blocked || hasMatchingAncestor(p, func(anc string) bool {
					_, exists := skippedSet[anc]
					return exists
				}) {
					continue
				}
				skippedSet[p] = struct{}{}
				collisionReason := fmt.Sprintf("路径 %q 与 %q 在大小写不敏感的云盘上冲突", p, winner)
				if existing, hasExisting := ruleIssues[p]; hasExisting {
					existing.Reason = existing.Reason + "；" + collisionReason
					ruleIssues[p] = existing
				} else {
					ruleIssues[p] = PathPrecheckIssue{
						RelPath:   p,
						Component: path.Base(p),
						Kind:      "case_collision",
						Reason:    collisionReason,
					}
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
	issueSet := make(map[string]struct{}, len(report.Items))
	for _, issue := range report.Items {
		issueSet[issue.RelPath] = struct{}{}
	}
	isBlocked := func(p string) bool {
		if _, ok := issueSet[p]; ok {
			return true
		}
		return hasMatchingAncestor(p, func(anc string) bool {
			_, ok := issueSet[anc]
			return ok
		})
	}
	for p, entry := range localSnap {
		if entry.Skipped || !isBlocked(p) {
			continue
		}
		entry.Skipped = true
		localSnap[p] = entry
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
	sizeFilters ...FileSizeFilter,
) (PathPrecheckReport, error) {
	root, err := openLocalRoot(localRoot)
	if err != nil {
		return PathPrecheckReport{}, err
	}
	defer root.Close()
	var sizes FileSizeFilter
	if len(sizeFilters) > 0 {
		sizes = sizeFilters[0]
	}
	entries, scan, err := scanLocalRootWithNFC(ctx, root, buildTaskIgnoreMatcher(userIgnoreRules), nil, provider.HashNone, sizes, normalizeNFC)
	if err != nil {
		return PathPrecheckReport{}, err
	}
	paths := make([]string, 0, len(entries))
	for p, entry := range entries {
		if entry.Skipped {
			continue
		}
		paths = append(paths, p)
	}
	report := PrecheckPaths(driver, remoteRoot, paths)
	report.UnreadableCount = scan.PermissionDeniedCount
	return report, nil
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
