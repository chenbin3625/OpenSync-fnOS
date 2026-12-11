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
	for _, c := range categories {
		if c.ID == id {
			return c, true
		}
	}
	return Category{}, false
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
	out := make(map[string][]string, len(in))
	for rawID, exts := range in {
		id := strings.ToLower(strings.TrimSpace(rawID))
		cat, ok := lookup(id)
		if !ok {
			return nil, fmt.Errorf("未知的文件类别 %q", rawID)
		}
		set := make(map[string]bool, len(exts))
		for _, e := range out[id] {
			set[e] = true
		}
		for _, raw := range exts {
			ext, err := NormalizeExtension(raw)
			if err != nil {
				return nil, err
			}
			if slices.Contains(cat.DefaultExtensions, ext) {
				continue
			}
			set[ext] = true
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
// settings: invalid categories and extensions are dropped instead of failing.
func SanitizeCustomExtensions(in map[string][]string) map[string][]string {
	clean := make(map[string][]string, len(in))
	for id, exts := range in {
		if !IsValid(strings.ToLower(strings.TrimSpace(id))) {
			continue
		}
		valid := make([]string, 0, len(exts))
		for _, raw := range exts {
			if _, err := NormalizeExtension(raw); err == nil {
				valid = append(valid, raw)
			}
		}
		clean[id] = valid
	}
	out, err := NormalizeCustomExtensions(clean)
	if err != nil {
		return map[string][]string{}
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
	cat, ok := lookup(id)
	if !ok {
		return nil
	}
	out := slices.Clone(cat.DefaultExtensions)
	for _, e := range custom[id] {
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// IgnoreRules compiles the excluded categories into gitignore-style rules that
// match the extension case-insensitively, e.g. "mp4" -> "*.[mM][pP]4".
// Unknown categories and invalid custom extensions are skipped.
func IgnoreRules(excluded []string, custom map[string][]string) []string {
	want := make(map[string]bool, len(excluded))
	for _, id := range excluded {
		want[strings.ToLower(strings.TrimSpace(id))] = true
	}
	seen := make(map[string]bool)
	var rules []string
	for _, c := range categories {
		if !want[c.ID] {
			continue
		}
		for _, raw := range Extensions(c.ID, custom) {
			ext, err := NormalizeExtension(raw)
			if err != nil || seen[ext] {
				continue
			}
			seen[ext] = true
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
