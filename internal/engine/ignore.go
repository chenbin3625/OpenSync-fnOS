package engine

import (
	"path"
	"strings"
)

// DefaultIgnoreRules returns the standard NAS and engine-internal exclusion rules.
func DefaultIgnoreRules() []string {
	return []string{
		".DS_Store",
		"@eaDir",
		"#recycle",
		".@#local/",
		".xdl-tmp/",
		".opensync.tmp.*",
		".opensync_trash/",
	}
}

type ignoreRule struct {
	raw      string
	position int
	pattern  string
	negated  bool
	dirOnly  bool
	anchored bool
}

// IgnoreMatcher evaluates gitignore-style glob patterns against POSIX relative paths.
type IgnoreMatcher struct {
	rules []ignoreRule
}

// NewIgnoreMatcher compiles a slice of gitignore-style pattern strings.
// Patterns may be:
//   - exact basenames (e.g. ".DS_Store", "@eaDir", "#recycle")
//   - basename globs (e.g. "*.tmp", ".opensync.tmp.*")
//   - path prefixes / anchored paths (e.g. "docs/drafts", "/root.log", "build/*.o")
//   - directory-only rules ending in "/" (e.g. ".opensync_trash/", "node_modules/")
//   - double-star recursive globs (e.g. "**/cache/*.bin")
//   - negated rules prefixed with "!" (e.g. "!important.log")
func NewIgnoreMatcher(patterns []string) *IgnoreMatcher {
	rules := make([]ignoreRule, 0, len(patterns))
	for index, raw := range patterns {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		// Only treat "# " (hash followed by space) or bare "#" as comments so
		// literal NAS folder names like "#recycle" remain active rules.
		if line == "#" || strings.HasPrefix(line, "# ") {
			continue
		}

		r := ignoreRule{raw: raw, position: index + 1}
		if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
			line = line[1:]
		} else if strings.HasPrefix(line, "!") {
			r.negated = true
			line = line[1:]
		}

		line = strings.ReplaceAll(line, "\\", "/")
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			r.anchored = true
			line = strings.TrimLeft(line, "/")
		} else if strings.Contains(line, "/") {
			r.anchored = true
		}

		r.pattern = line
		rules = append(rules, r)
	}
	return &IgnoreMatcher{rules: rules}
}

// Empty reports whether the matcher has no active rules.
func (m *IgnoreMatcher) Empty() bool {
	return m == nil || len(m.rules) == 0
}

// skipScan keeps excluded folders traversable when a later rule explicitly
// includes a descendant. Match still excludes the folder itself.
func (m *IgnoreMatcher) skipScan(rel string, isDir bool) bool {
	matched, _ := m.matchRule(rel, isDir)
	if matched == nil || matched.negated {
		return false
	}
	if !isDir {
		return true
	}
	prefix := NormalizeRelPath(rel) + "/"
	for _, rule := range m.rules {
		if !rule.negated || rule.position <= matched.position || !rule.anchored {
			continue
		}
		literal := rule.pattern
		if i := strings.IndexAny(literal, "*?["); i >= 0 {
			literal = literal[:i]
			if strings.HasPrefix(prefix, literal) {
				return false
			}
		}
		if strings.HasPrefix(literal, prefix) {
			return false
		}
	}
	return true
}

// Match uses the last matching rule across the path and its parent folders.
func (m *IgnoreMatcher) Match(relPath string, isDir bool) bool {
	rule, _ := m.matchRule(relPath, isDir)
	return rule != nil && !rule.negated
}

func (m *IgnoreMatcher) matchRule(relPath string, isDir bool) (*ignoreRule, string) {
	if m.Empty() {
		return nil, ""
	}
	p := NormalizeRelPath(relPath)
	if p == "" {
		return nil, ""
	}

	var matched *ignoreRule
	matchedPath := p
	// Apply ancestor rules before the path's own rules. A later negated rule
	// can therefore re-include a file below an ignored directory.
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			if rule := m.matchSingle(p[:i], true, matched); rule != nil && (matched == nil || rule.position > matched.position) {
				matched = rule
				matchedPath = p[:i]
			}
		}
	}
	if rule := m.matchSingle(p, isDir, matched); rule != nil && (matched == nil || rule.position > matched.position) {
		matched = rule
		matchedPath = p
	}
	return matched, matchedPath
}

func (m *IgnoreMatcher) matchSingle(p string, isDir bool, parent *ignoreRule) *ignoreRule {
	base := path.Base(p)

	for i := len(m.rules) - 1; i >= 0; i-- {
		r := &m.rules[i]
		// Only explicit paths reopen excluded directories during a scan.
		if r.negated && !r.anchored && parent != nil && !parent.negated {
			continue
		}
		if r.dirOnly && !isDir {
			continue
		}
		var matched bool
		if r.anchored {
			if !strings.ContainsAny(r.pattern, "*?[") {
				matched = r.pattern == p
			} else {
				matched = matchGlobPath(r.pattern, p)
			}
		} else if !strings.ContainsAny(r.pattern, "*?[") {
			matched = r.pattern == base
		} else {
			matched = matchGlobSegment(r.pattern, base)
		}
		if matched {
			return r
		}
	}
	return nil
}

// matchGlobSegment matches a single path segment against a glob pattern (*, ?, [...]).
func matchGlobSegment(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	if err != nil {
		return pattern == name
	}
	return ok
}

// matchGlobPath matches a full POSIX relative path against a pattern that may
// contain "**" wildcards spanning zero or more path segments.
func matchGlobPath(pattern, relPath string) bool {
	if !strings.Contains(pattern, "**") {
		// Exact match or prefix match for anchored directory-like patterns?
		// Check glob match against full path.
		ok, err := path.Match(pattern, relPath)
		if err != nil {
			return pattern == relPath
		}
		return ok
	}

	patSegs := strings.Split(pattern, "/")
	pathSegs := strings.Split(relPath, "/")
	return matchSegsRecursive(patSegs, pathSegs)
}

func matchSegsRecursive(patSegs, pathSegs []string) bool {
	for len(patSegs) > 0 {
		if patSegs[0] == "**" {
			// Collapse consecutive "**" segments.
			for len(patSegs) > 1 && patSegs[1] == "**" {
				patSegs = patSegs[1:]
			}
			// Trailing "**" matches everything remaining.
			if len(patSegs) == 1 {
				return true
			}
			// Try matching zero or more path segments with "**".
			for i := 0; i <= len(pathSegs); i++ {
				if matchSegsRecursive(patSegs[1:], pathSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(pathSegs) == 0 {
			return false
		}
		if !matchGlobSegment(patSegs[0], pathSegs[0]) {
			return false
		}
		patSegs = patSegs[1:]
		pathSegs = pathSegs[1:]
	}
	return len(pathSegs) == 0
}
