package filecategory

import (
	"path"
	"slices"
	"testing"
)

func matchAny(rules []string, name string) bool {
	for _, r := range rules {
		if ok, _ := path.Match(r, name); ok {
			return true
		}
	}
	return false
}

func TestIgnoreRulesMatchExtensionsCaseInsensitively(t *testing.T) {
	rules := IgnoreRules([]string{Video}, nil)
	for _, name := range []string{"a.mp4", "B.MP4", "c.Mkv", "d.rmvb"} {
		if !matchAny(rules, name) {
			t.Errorf("%q should match video rules", name)
		}
	}
	for _, name := range []string{"a.mp3", "mp4", "a.mp4.txt", "a.ts"} {
		if matchAny(rules, name) {
			t.Errorf("%q should not match video rules", name)
		}
	}
}

func TestIgnoreRulesIncludeCustomExtensions(t *testing.T) {
	custom, err := NormalizeCustomExtensions(map[string][]string{"video": {".TS", "*.mp4", "ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := custom[Video]; !slices.Equal(got, []string{"ts"}) {
		t.Fatalf("custom video extensions = %v, want [ts] (defaults and duplicates dropped)", got)
	}
	rules := IgnoreRules([]string{Video}, custom)
	if !matchAny(rules, "Recording.TS") {
		t.Fatalf("custom extension .ts not applied: %v", rules)
	}
	if matchAny(IgnoreRules([]string{Audio}, custom), "x.ts") {
		t.Fatalf("custom video extension leaked into audio")
	}
}

func TestExtensionRuleKeepsDigitsAndMultiPartExtensions(t *testing.T) {
	if got := ExtensionRule("tar.gz"); got != "*.[tT][aA][rR].[gG][zZ]" {
		t.Fatalf("ExtensionRule(tar.gz) = %q", got)
	}
	if got := ExtensionRule("7z"); got != "*.7[zZ]" {
		t.Fatalf("ExtensionRule(7z) = %q", got)
	}
}

func TestNormalizeExtensionRejectsUnsafeInput(t *testing.T) {
	for _, raw := range []string{"", ".", "a/b", `a\b`, "*.m*", "a?", "[ab]", "!x", "a b", "a..b", "a."} {
		if _, err := NormalizeExtension(raw); err == nil {
			t.Errorf("NormalizeExtension(%q) succeeded, want error", raw)
		}
	}
	if _, err := NormalizeCustomExtensions(map[string][]string{"bogus": {"x"}}); err == nil {
		t.Fatalf("unknown category accepted")
	}
}

func TestNormalizeCategoriesOrdersAndValidates(t *testing.T) {
	got, err := NormalizeCategories([]string{" Video ", "image", "video", ""})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{Image, Video}) {
		t.Fatalf("NormalizeCategories = %v", got)
	}
	if _, err := NormalizeCategories([]string{"music"}); err == nil {
		t.Fatalf("unknown category accepted")
	}
}

func TestSanitizeDropsInvalidEntries(t *testing.T) {
	got := SanitizeCustomExtensions(map[string][]string{"video": {"ts", "bad/x"}, "nope": {"x"}})
	if len(got) != 1 || !slices.Equal(got[Video], []string{"ts"}) {
		t.Fatalf("SanitizeCustomExtensions = %v", got)
	}
}

func TestChangedCategories(t *testing.T) {
	before := map[string][]string{Video: {"ts"}, Audio: {"dts"}}
	after := map[string][]string{Video: {"ts"}, Image: {"jxl"}}
	if got := ChangedCategories(before, after); !slices.Equal(got, []string{Image, Audio}) {
		t.Fatalf("ChangedCategories = %v", got)
	}
}

func TestEveryCategoryHasValidDefaults(t *testing.T) {
	for _, c := range Categories() {
		if len(c.DefaultExtensions) == 0 {
			t.Errorf("category %s has no extensions", c.ID)
		}
		for _, e := range c.DefaultExtensions {
			if n, err := NormalizeExtension(e); err != nil || n != e {
				t.Errorf("category %s default %q is not normalized (%q, %v)", c.ID, e, n, err)
			}
		}
	}
}
