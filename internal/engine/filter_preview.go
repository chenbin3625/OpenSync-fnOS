package engine

import (
	"fmt"
	"strings"
)

type FilterPreview struct {
	Path        string `json:"path"`
	Excluded    bool   `json:"excluded"`
	Reason      string `json:"reason"`
	Rule        string `json:"rule,omitempty"`
	RuleSource  string `json:"rule_source,omitempty"`
	RuleOrder   int    `json:"rule_order,omitempty"`
	MatchedPath string `json:"matched_path,omitempty"`
}

// PreviewTaskFilter applies the same reserved names, matcher and byte bounds as a local scan.
func PreviewTaskFilter(rel string, isDir bool, size int64, sizes FileSizeFilter, nfc bool, categoryRules, userRules []string) FilterPreview {
	rel = NormalizeRelPathNFC(NormalizeRelPath(strings.ReplaceAll(rel, "\\", "/")), nfc)
	result := FilterPreview{Path: rel, Reason: "符合当前过滤条件"}
	for _, name := range strings.Split(rel, "/") {
		if isReservedLocalName(name) {
			result.Excluded, result.Reason = true, "OpenSync 保留路径，不能作为普通同步文件"
			return result
		}
	}
	rules := append(append([]string{}, categoryRules...), userRules...)
	rule, matchedPath := buildTaskIgnoreMatcher(rules).matchRule(rel, isDir)
	if rule != nil {
		result.Rule, result.RuleOrder, result.MatchedPath = rule.raw, rule.position, matchedPath
		defaults := len(DefaultIgnoreRules())
		switch {
		case rule.position <= defaults:
			result.RuleSource = "默认规则"
		case rule.position <= defaults+len(categoryRules):
			result.RuleSource = "文件类别"
		default:
			result.RuleSource = "自定义规则"
		}
		if !rule.negated {
			result.Excluded, result.Reason = true, "命中排除规则"
			return result
		}
		result.Reason = "否定规则重新包含此路径"
	}
	if !isDir && sizes.Excludes(size) {
		result.Excluded = true
		result.Reason = fmt.Sprintf("文件大小 %d 字节超出配置范围", size)
	}
	return result
}
