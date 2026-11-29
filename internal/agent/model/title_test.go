package model

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

var titleTestLoc = time.FixedZone("CST", 8*3600)

func clusterCount(s string) int {
	n := 0
	for it := graphemes.FromString(s); it.Next(); {
		n++
	}
	return n
}

// themeOf returns the theme of a formatted title. A title without an explicit
// type is all theme.
func themeOf(t *testing.T, title string) string {
	t.Helper()
	parts := strings.SplitN(title, " | ", 2)
	if len(parts) != 2 {
		return title
	}
	return parts[1]
}

func TestFormatAutoTitleTypes(t *testing.T) {
	created := time.Date(2026, 11, 1, 10, 30, 0, 0, titleTestLoc)
	for _, typ := range titleTypes {
		want := typ + " | 登录失败"
		if got := FormatAutoTitle(typ+" | 登录失败", created, "", titleTestLoc); got != want {
			t.Fatalf("type %q: got %q want %q", typ, got, want)
		}
	}
	// No explicit category: the theme alone, never a keyword guess and never a
	// meaningless default 「探索 |」 on every row (OR-005/D52).
	if got := FormatAutoTitle("登录失败排查", created, "", titleTestLoc); got != "登录失败排查" {
		t.Fatalf("no type: %q", got)
	}
	if got := FormatAutoTitle("修复登录失败", created, "", titleTestLoc); got != "修复登录失败" {
		t.Fatalf("a theme that starts with a type but is not separated must not be classified: %q", got)
	}
	// A lone type word is a theme, not an empty typed title.
	if got := FormatAutoTitle("修复", created, "", titleTestLoc); got != "修复" {
		t.Fatalf("lone type word: %q", got)
	}
	// Whitespace is normalized to one line without gluing words together.
	if got := FormatAutoTitle("修复\t登录\n失败", created, "", titleTestLoc); got != "修复 | 登录 失败" {
		t.Fatalf("whitespace: %q", got)
	}
	// 未命名 is only a legacy date marker as a whole field, not a prefix of a theme.
	if got := FormatAutoTitle("未命名项目修复", created, "", titleTestLoc); got != "未命名项目修复" {
		t.Fatalf("undated marker prefix: %q", got)
	}
	// Bidi formatting controls are removed; grapheme joiners are not.
	if got := FormatAutoTitle("修复 | 登录‮失败", created, "", titleTestLoc); got != "修复 | 登录失败" {
		t.Fatalf("bidi control: %q", got)
	}
}

func TestFormatAutoTitleExistingFormsAreIdempotent(t *testing.T) {
	created := time.Date(2026, 10, 31, 10, 0, 0, 0, titleTestLoc)
	for _, raw := range []string{
		"1031 | 修复 | 登录失败",
		"1031|修复|登录失败",
		"修复 | 登录失败",
		"修复：登录失败",
		"修复: 登录失败",
		"修复 登录失败",
	} {
		first := FormatAutoTitle(raw, created, "", titleTestLoc)
		if first != "修复 | 登录失败" {
			t.Fatalf("normalize %q: %q", raw, first)
		}
		if second := FormatAutoTitle(first, created, "", titleTestLoc); second != first {
			t.Fatalf("not idempotent: %q -> %q -> %q", raw, first, second)
		}
	}
	// A legacy date prefix is removed, not normalized to creation.
	if got := FormatAutoTitle("1031 | 修复 | 登录失败", time.Date(2026, 11, 2, 10, 0, 0, 0, titleTestLoc), "", titleTestLoc); got != "修复 | 登录失败" {
		t.Fatalf("date was not removed: %q", got)
	}
	// A non-date theme stays a theme.
	if got := FormatAutoTitle("1332 | 修复 | 登录失败", created, "", titleTestLoc); got != "1332 修复 登录失败" {
		t.Fatalf("invalid date was taken as a date: %q", got)
	}
	// Bracket decoration is not an additional title protocol, but a normal
	// theme token keeps its brackets and other punctuation.
	if got := FormatAutoTitle("【修复】登录失败", created, "", titleTestLoc); got != "【修复】登录失败" {
		t.Fatalf("bracket theme must be preserved: %q", got)
	}
	for _, theme := range []string{"--help", "foo(bar)", "/usr/local/bin", "登录/失败"} {
		if got := FormatAutoTitle(theme, created, "", titleTestLoc); got != theme {
			t.Fatalf("theme punctuation %q: %q", theme, got)
		}
	}
}

func TestWithoutAutoTitleDate(t *testing.T) {
	for raw, want := range map[string]string{
		"1031 | 修复 | 登录失败":    "修复 | 登录失败",
		"未命名 | 探索 | 新会话":      "探索 | 新会话",
		"1031|修复|登录失败":        "修复 | 登录失败",
		"修复 | 登录失败":           "修复 | 登录失败",
		"1031 | 用户自己的标题":      "1031 | 用户自己的标题",
		"我的手动标题":              "我的手动标题",
		"api | 修复 | 用户自己的旧标题": "api | 修复 | 用户自己的旧标题",
	} {
		if got := WithoutAutoTitleDate(raw); got != want {
			t.Fatalf("WithoutAutoTitleDate(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestFormatAutoTitleMissingCreationIsExplicit(t *testing.T) {
	if got := FormatAutoTitle("修复 | 登录失败", time.Time{}, "", titleTestLoc); got != "修复 | 登录失败" {
		t.Fatalf("without creation time: %q", got)
	}
	first := FormatAutoTitle("修复 | 登录失败", time.Time{}, "", titleTestLoc)
	if second := FormatAutoTitle(first, time.Time{}, "", titleTestLoc); second != first {
		t.Fatalf("undated idempotency: %q -> %q", first, second)
	}
	if got := FormatAutoTitle("1031 | 修复 | 登录失败", time.Time{}, "", titleTestLoc); got != "修复 | 登录失败" {
		t.Fatalf("existing legacy date removed: %q", got)
	}
	if got := FormatAutoTitle("", time.Time{}, "", titleTestLoc); got != "新会话" {
		t.Fatalf("empty everything: %q", got)
	}
	// Unthemed sessions carry their start time (HH:MM in the display zone) so
	// several of them are distinguishable; formatting again changes nothing and
	// the theme budget still holds (#9).
	at := time.Date(2026, 11, 2, 17, 42, 0, 0, titleTestLoc)
	got := FormatAutoTitle("", at, "", titleTestLoc)
	if got != "新会话 17:42" {
		t.Fatalf("unthemed with time: %q", got)
	}
	if again := FormatAutoTitle(got, at, "", titleTestLoc); again != got {
		t.Fatalf("not idempotent: %q -> %q", got, again)
	}
	if n := len([]rune(themeOf(t, got))); n > titleThemeMax {
		t.Fatalf("theme over budget: %q", got)
	}
}

func TestFormatAutoTitleThemeBudgetUsesGraphemes(t *testing.T) {
	created := time.Date(2026, 11, 1, 10, 0, 0, 0, titleTestLoc)
	check := func(name, unit string) {
		t.Helper()
		full := FormatAutoTitle(strings.Repeat(unit, titleThemeMax), created, "", titleTestLoc)
		if got := themeOf(t, full); got != strings.Repeat(unit, titleThemeMax) {
			t.Fatalf("%s: 14 clusters must fit unchanged: %q", name, got)
		}
		clipped := FormatAutoTitle(strings.Repeat(unit, titleThemeMax+1), created, "", titleTestLoc)
		theme := themeOf(t, clipped)
		want := strings.Repeat(unit, titleThemeMax-1) + "…"
		if theme != want {
			t.Fatalf("%s: got %q want %q", name, theme, want)
		}
		if n := clusterCount(theme); n != titleThemeMax {
			t.Fatalf("%s: %d clusters, want %d", name, n, titleThemeMax)
		}
	}
	check("Chinese", "测")
	check("NFD Hangul", "각")     // 각 decomposed into Jamo
	check("Indic conjunct", "क्ष") // क्ष, GB9c
	check("ZWJ family", "👨‍👩‍👧‍👦")
	check("combining mark", "é")
	check("regional flag", "\U0001F1E8\U0001F1F3")
	check("England tag flag", "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F")

	// The England flag tag sequence must survive intact, not become a black
	// flag (the tag characters are format characters, not noise).
	england := "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"
	theme := themeOf(t, FormatAutoTitle(strings.Repeat(england, 2), created, "", titleTestLoc))
	if theme != england+england || !utf8.ValidString(theme) {
		t.Fatalf("England flag tags were damaged: %q", theme)
	}
}

func TestFormatAutoTitleRemovesExplicitProjectTokens(t *testing.T) {
	created := time.Date(2026, 11, 1, 10, 0, 0, 0, titleTestLoc)
	cases := []struct{ raw, project, want string }{
		{"Argo | 登录失败", "Argo", "登录失败"},
		{"Argo: 登录失败", "Argo", "登录失败"},
		{"登录 Argo 失败", "Argo", "登录 失败"},
		{"Argo 登录 Argo 失败", "Argo", "登录 失败"},
		{"Looming 登录失败", "Argo", "Looming 登录失败"},
		{"Loom2 登录失败", "Argo", "Loom2 登录失败"},
		{"api.v1：登录失败", "api.v1", "登录失败"},
		{"api.v1x 登录失败", "api.v1", "api.v1x 登录失败"},
		{"Acme 平台：登录失败", "Acme 平台", "登录失败"},
		{"登录|失败", "", "登录 失败"},
		{"Argo", "Argo", "新会话 10:00"},
		{"Argo --help", "Argo", "--help"},
		{"Argo /tmp/file", "Argo", "/tmp/file"},
		{"Argo: --help", "Argo", "--help"},
		{"Argo: /tmp/file", "Argo", "/tmp/file"},
		{"Argo --flag /t", "Argo", "--flag /t"},
		{"/Argo/config", "Argo", "/Argo/config"},
		{"主题/Argo/config", "Argo", "主题/Argo/config"},
		{"Argo/foo", "Argo", "Argo/foo"},
		{"foo/Argo", "Argo", "foo/Argo"},
		{"Argo-fix", "Argo", "Argo-fix"},
	}
	for _, tc := range cases {
		got := FormatAutoTitle(tc.raw, created, tc.project, titleTestLoc)
		want := tc.want
		if got != want {
			t.Fatalf("raw=%q project=%q: got %q want %q", tc.raw, tc.project, got, want)
		}
	}
	// A project prefix before an explicit type field does not hide the type.
	for _, raw := range []string{"api | 修复 | 登录失败", "api 修复 登录失败"} {
		if got := FormatAutoTitle(raw, created, "api", titleTestLoc); got != "修复 | 登录失败" {
			t.Fatalf("project before type %q: %q", raw, got)
		}
	}
}
