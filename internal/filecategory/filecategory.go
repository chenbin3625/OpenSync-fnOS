// Package filecategory maps built-in file categories (images, videos, ...) to
// file extensions and compiles them into case-insensitive ignore rules.
package filecategory

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Category IDs accepted by tasks and global settings.
const (
	Image     = "image"
	Video     = "video"
	Audio     = "audio"
	Document  = "document"
	Archive   = "archive"
	OnlineDoc = "online_doc"
)

// MaxExtensionLen bounds a single custom extension.
const MaxExtensionLen = 32

// MaxCustomExtensionsPerCategory bounds the custom extensions of one category.
const MaxCustomExtensionsPerCategory = 200

// Category describes one built-in file category.
type Category struct {
	ID                string   `json:"id"`
	Label             string   `json:"label"`
	DefaultExtensions []string `json:"default_extensions"`
}

// Extensions are stored lowercase without the leading dot. ".ts" is left out of
// videos on purpose because it collides with TypeScript sources.
var categories = []Category{
	{ID: Image, Label: "图片", DefaultExtensions: []string{
		"jpg", "jpeg", "jpe", "png", "gif", "bmp", "tif", "tiff", "webp", "heic", "heif", "avif",
		"svg", "ico", "psd", "raw", "dng", "cr2", "cr3", "nef", "arw", "orf", "rw2", "raf", "srw", "pef",
	}},
	{ID: Video, Label: "视频", DefaultExtensions: []string{
		"mp4", "m4v", "mkv", "mov", "avi", "wmv", "flv", "f4v", "webm", "mpg", "mpeg", "m2ts", "mts",
		"vob", "rm", "rmvb", "3gp", "3g2", "ogv", "asf", "divx",
	}},
	{ID: Audio, Label: "音频", DefaultExtensions: []string{
		"mp3", "flac", "wav", "aac", "m4a", "ogg", "oga", "opus", "wma", "ape", "alac", "aif", "aiff",
		"amr", "mid", "midi", "dsf", "dff", "wv",
	}},
	{ID: Document, Label: "文档", DefaultExtensions: []string{
		"doc", "docx", "docm", "dot", "dotx", "xls", "xlsx", "xlsm", "xlsb", "csv", "ppt", "pptx", "pptm",
		"pps", "ppsx", "pdf", "txt", "rtf", "odt", "ods", "odp", "pages", "numbers", "wps", "et", "dps",
		"epub", "mobi", "azw3",
	}},
	{ID: Archive, Label: "压缩包", DefaultExtensions: []string{
		"zip", "rar", "7z", "tar", "gz", "tgz", "bz2", "tbz", "tbz2", "xz", "txz", "zst", "lz", "lz4",
		"lzma", "z", "cab", "arj",
	}},
	{ID: OnlineDoc, Label: "云端在线文档", DefaultExtensions: []string{
		"gdoc", "gsheet", "gslides", "gdraw", "gform", "gmap", "gsite", "gtable", "gjam", "gscript",
		"odoc", "osheet", "oslides", "otl", "ksheet",
	}},
}

var (
	categoryIndex   map[string]int
	defaultExtSets  map[string]map[string]struct{}
	defaultExtRules map[string][]string
)

func init() {
	categoryIndex = make(map[string]int, len(categories))
	defaultExtSets = make(map[string]map[string]struct{}, len(categories))
	defaultExtRules = make(map[string][]string, len(categories))
	for i, c := range categories {
		categoryIndex[c.ID] = i
		set := make(map[string]struct{}, len(c.DefaultExtensions))
		rules := make([]string, len(c.DefaultExtensions))
		for j, ext := range c.DefaultExtensions {
			set[ext] = struct{}{}
			rules[j] = ExtensionRule(ext)
		}
		defaultExtSets[c.ID] = set
		defaultExtRules[c.ID] = rules
	}
}

// Categories returns the built-in categories in display order.
func Categories() []Category {
	out := make([]Category, len(categories))
	for i, c := range categories {
		c.DefaultExtensions = slices.Clone(c.DefaultExtensions)
		out[i] = c
	}
	return out
}

func lookup(id string) (Category, bool) {
	idx, ok := categoryIndex[id]
	if !ok {
		return Category{}, false
	}
	return categories[idx], true
}

// IsValid reports whether id names a built-in category.
func IsValid(id string) bool {
	_, ok := lookup(id)
	return ok
}

// NormalizeCategories trims, deduplicates and validates category IDs, keeping
// the built-in display order. A nil or empty input yields an empty slice.
func NormalizeCategories(ids []string) ([]string, error) {
	seen := make(map[string]bool, len(ids))
	for _, raw := range ids {
		id := strings.ToLower(strings.TrimSpace(raw))
		if id == "" {
			continue
		}
		if !IsValid(id) {
			return nil, fmt.Errorf("未知的文件类别 %q", raw)
		}
		seen[id] = true
	}
	out := make([]string, 0, len(seen))
	for _, c := range categories {
		if seen[c.ID] {
			out = append(out, c.ID)
		}
	}
	return out, nil
}

// NormalizeExtension lowercases ext and strips a leading "*." or ".".
// It rejects path separators, glob metacharacters and whitespace so the
// generated rule can only ever match a filename suffix.
func NormalizeExtension(raw string) (string, error) {
	ext := strings.TrimSpace(raw)
	ext = strings.TrimPrefix(ext, "*")
	ext = strings.TrimLeft(ext, ".")
	ext = strings.ToLower(ext)
	if ext == "" {
		return "", fmt.Errorf("扩展名 %q 为空", raw)
	}
	if utf8.RuneCountInString(ext) > MaxExtensionLen {
		return "", fmt.Errorf("扩展名 %q 超过 %d 个字符", raw, MaxExtensionLen)
	}
	if strings.HasSuffix(ext, ".") || strings.Contains(ext, "..") {
		return "", fmt.Errorf("扩展名 %q 格式无效", raw)
	}
	for _, r := range ext {
		if unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`/\*?[]!#`, r) {
			return "", fmt.Errorf("扩展名 %q 包含不支持的字符 %q", raw, r)
		}
	}
	return ext, nil
}

// NormalizeCustomExtensions validates a category -> extra extensions map.
// Extensions already covered by the category defaults are dropped, the rest
// are deduplicated and sorted. Categories left without extras are removed.
func NormalizeCustomExtensions(in map[string][]string) (map[string][]string, error) {
	if len(in) == 0 {
		return map[string][]string{}, nil
	}
	out := make(map[string][]string, len(in))
	for rawID, exts := range in {
		id := strings.ToLower(strings.TrimSpace(rawID))
		cat, ok := lookup(id)
		if !ok {
			return nil, fmt.Errorf("未知的文件类别 %q", rawID)
		}
		defaults := defaultExtSets[id]
		set := make(map[string]struct{}, len(exts)+len(out[id]))
		for _, e := range out[id] {
			set[e] = struct{}{}
		}
		for _, raw := range exts {
			ext, err := NormalizeExtension(raw)
			if err != nil {
				return nil, err
			}
			if _, isDefault := defaults[ext]; isDefault {
				continue
			}
			set[ext] = struct{}{}
		}
		if len(set) > MaxCustomExtensionsPerCategory {
			return nil, fmt.Errorf("文件类别「%s」的自定义扩展名不能超过 %d 个", cat.Label, MaxCustomExtensionsPerCategory)
		}
		if len(set) == 0 {
			continue
		}
		list := make([]string, 0, len(set))
		for e := range set {
			list = append(list, e)
		}
		slices.Sort(list)
		out[id] = list
	}
	return out, nil
}

// SanitizeCustomExtensions is the lenient variant used when reading persisted
// settings: invalid categories and extensions are dropped and per-category
// overflow is truncated instead of wiping all categories.
func SanitizeCustomExtensions(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return map[string][]string{}
	}
	sets := make(map[string]map[string]struct{}, len(in))
	for rawID, exts := range in {
		id := strings.ToLower(strings.TrimSpace(rawID))
		defaults, ok := defaultExtSets[id]
		if !ok {
			continue
		}
		set := sets[id]
		for _, raw := range exts {
			ext, err := NormalizeExtension(raw)
			if err != nil {
				continue
			}
			if _, isDefault := defaults[ext]; isDefault {
				continue
			}
			if set == nil {
				set = make(map[string]struct{}, len(exts))
				sets[id] = set
			}
			set[ext] = struct{}{}
		}
	}
	out := make(map[string][]string, len(sets))
	for id, set := range sets {
		if len(set) == 0 {
			continue
		}
		list := make([]string, 0, len(set))
		for e := range set {
			list = append(list, e)
		}
		slices.Sort(list)
		if len(list) > MaxCustomExtensionsPerCategory {
			list = list[:MaxCustomExtensionsPerCategory]
		}
		out[id] = list
	}
	return out
}

// ChangedCategories returns the category IDs whose custom extensions differ
// between before and after. Both maps must already be normalized.
func ChangedCategories(before, after map[string][]string) []string {
	var out []string
	for _, c := range categories {
		if !slices.Equal(before[c.ID], after[c.ID]) {
			out = append(out, c.ID)
		}
	}
	return out
}

// Extensions returns the default plus custom extensions of category id.
func Extensions(id string, custom map[string][]string) []string {
	normID := strings.ToLower(strings.TrimSpace(id))
	cat, ok := lookup(normID)
	if !ok {
		return nil
	}
	out := slices.Clone(cat.DefaultExtensions)
	if len(custom) == 0 {
		return out
	}
	defaults := defaultExtSets[normID]
	var extras []string
	if direct, exists := custom[normID]; exists && len(custom) == 1 {
		extras = direct
	} else {
		for rawID, exts := range custom {
			if strings.ToLower(strings.TrimSpace(rawID)) == normID {
				extras = append(extras, exts...)
			}
		}
	}
	if len(extras) == 0 {
		return out
	}
	seen := make(map[string]struct{}, len(extras))
	for _, raw := range extras {
		ext, err := NormalizeExtension(raw)
		if err != nil {
			continue
		}
		if _, isDefault := defaults[ext]; isDefault {
			continue
		}
		if _, dup := seen[ext]; dup {
			continue
		}
		seen[ext] = struct{}{}
		out = append(out, ext)
	}
	return out
}

// IgnoreRules compiles the excluded categories into gitignore-style rules that
// match the extension case-insensitively, e.g. "mp4" -> "*.[mM][pP]4".
// Unknown categories and invalid custom extensions are skipped.
func IgnoreRules(excluded []string, custom map[string][]string) []string {
	if len(excluded) == 0 {
		return nil
	}
	want := make(map[string]bool, len(excluded))
	for _, id := range excluded {
		want[strings.ToLower(strings.TrimSpace(id))] = true
	}
	var customByID map[string][]string
	if len(custom) > 0 {
		customByID = make(map[string][]string, len(custom))
		for rawID, exts := range custom {
			id := strings.ToLower(strings.TrimSpace(rawID))
			if want[id] {
				customByID[id] = append(customByID[id], exts...)
			}
		}
	}
	seen := make(map[string]struct{})
	var rules []string
	for _, c := range categories {
		if !want[c.ID] {
			continue
		}
		defRules := defaultExtRules[c.ID]
		for i, ext := range c.DefaultExtensions {
			if _, dup := seen[ext]; dup {
				continue
			}
			seen[ext] = struct{}{}
			rules = append(rules, defRules[i])
		}
		for _, raw := range customByID[c.ID] {
			ext, err := NormalizeExtension(raw)
			if err != nil {
				continue
			}
			if _, dup := seen[ext]; dup {
				continue
			}
			seen[ext] = struct{}{}
			rules = append(rules, ExtensionRule(ext))
		}
	}
	return rules
}

// ExtensionRule builds a case-insensitive basename glob for a normalized
// extension. Letters become two-rune character classes; everything else is
// literal because NormalizeExtension already rejected glob metacharacters.
func ExtensionRule(ext string) string {
	var b strings.Builder
	b.Grow(2 + 4*len(ext))
	b.WriteString("*.")
	for _, r := range ext {
		lower, upper := unicode.ToLower(r), unicode.ToUpper(r)
		if lower == upper {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('[')
		b.WriteRune(lower)
		b.WriteRune(upper)
		b.WriteByte(']')
	}
	return b.String()
}

// MergeIgnoreRules puts category rules ahead of the task's own rules so a
// custom negation such as "!keep.mp4" can re-include a categorized file.
func MergeIgnoreRules(categoryRules, userRules []string) []string {
	out := make([]string, 0, len(categoryRules)+len(userRules))
	out = append(out, categoryRules...)
	out = append(out, userRules...)
	return out
}
