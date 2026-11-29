package model

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

// Automatic conversation titles use one display form:
//
//	类型 | 主题
//
// The type field exists only when the source already carries an explicit type
// (a 类型 prefix or field). When the type cannot be determined, only the theme
// is shown: the product never guesses a type from keywords, and a row-wide
// 「探索 |」 on every ordinary session would carry no information (OR-005/D52).
// The theme is one line of at most titleThemeMax Unicode grapheme clusters. A
// theme with no usable source is shown as 新会话 (followed by the start time
// HH:MM when known, so several unthemed sessions stay distinguishable) instead
// of the project or directory name. The old MMDD (or 未命名) date field is still
// recognized so stored and CLI-native titles lose it on display, but it is
// never emitted again.
const (
	titleThemeMax = 14
	titleUndated  = "未命名" // legacy date field only; never generated
	titleEmpty    = "新会话"
)

var titleTypes = []string{"功能", "设计", "修复", "优化", "发布", "探索", "文档", "研究", "评审"}

// FormatAutoTitle normalizes one automatic title to 类型 | 主题 when the
// source has an explicit type, and to the theme alone otherwise. raw is the
// existing automatic source (a native title or the first user prompt, possibly
// already carrying a legacy date/type prefix); project is the explicit project
// name, or "" when the run has no project. loc is the display timezone (nil
// means time.Local) and only places the HH:MM of an unthemed session. No model
// or CLI is called: this is a pure transformation. A legacy leading date field
// (MMDD or 未命名) is removed here.
func FormatAutoTitle(raw string, created time.Time, project string, loc *time.Location) string {
	raw = TitleLine(raw)
	if project = strings.TrimSpace(TitleLine(project)); project != "" {
		// Remove the project before parsing, so "api | 修复 | …" still finds
		// the explicit type field rather than treating the project as theme.
		raw = strings.TrimSpace(removeProjectTitle(raw, project))
	}
	_, typ, theme := parseAutoTitle(raw)
	if loc == nil {
		loc = time.Local
	}
	theme = cleanTitleTheme(theme)
	if theme == "" {
		theme = titleEmpty
		if !created.IsZero() {
			// Sessions without a theme all look alike: the start time tells them apart.
			theme += " " + created.In(loc).Format("15:04")
		}
	}
	if typ == "" {
		return theme
	}
	return typ + " | " + theme
}

// WithoutAutoTitleDate removes the legacy MMDD/未命名 field from a stored or
// CLI-native automatic title for display. It matches only the documented
// three-field form, so a manual name (even one containing " | ") is returned
// unchanged.
func WithoutAutoTitleDate(raw string) string {
	fields := splitTitleFields(TitleLine(raw))
	if len(fields) >= 3 && (validTitleDate(fields[0]) || fields[0] == titleUndated) && legalTitleType(fields[1]) {
		return fields[1] + " | " + strings.Join(fields[2:], " ")
	}
	return raw
}

// parseAutoTitle recognizes only the documented forms: an optional leading
// MMDD field, then either an exact 类型 field or a clearly separated 类型
// prefix. It is not a general-purpose title protocol parser.
func parseAutoTitle(raw string) (date, typ, theme string) {
	fields := splitTitleFields(raw)
	if len(fields) >= 2 && (validTitleDate(fields[0]) || fields[0] == titleUndated) {
		date, fields = fields[0], fields[1:]
	}
	if typ == "" && len(fields) >= 2 && legalTitleType(fields[0]) {
		typ, fields = fields[0], fields[1:]
	}
	s := strings.Join(fields, " ")
	if typ == "" {
		typ, s = takeTypePrefix(s)
	}
	return date, typ, s
}

func splitTitleFields(s string) []string {
	var out []string
	for _, field := range strings.Split(s, "|") {
		if field = strings.TrimSpace(field); field != "" {
			out = append(out, field)
		}
	}
	return out
}

func validTitleDate(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := time.Parse("0102", s)
	return err == nil
}

// takeTypePrefix accepts "修复：…", "修复: …" and "修复 …". A theme that
// merely starts with the same characters (修复登录失败) is not classified.
func takeTypePrefix(s string) (typ, rest string) {
	for _, t := range titleTypes {
		if !strings.HasPrefix(s, t) {
			continue
		}
		after := s[len(t):]
		if after == "" {
			continue
		}
		r, _ := utf8.DecodeRuneInString(after)
		if !unicode.IsSpace(r) && r != ':' && r != '：' {
			continue
		}
		after = strings.TrimSpace(strings.TrimLeft(after, " :："))
		if after != "" {
			return t, after
		}
	}
	return "", s
}

func legalTitleType(s string) bool {
	for _, t := range titleTypes {
		if s == t {
			return true
		}
	}
	return false
}

// TitleLine is OneLine for display titles. It drops terminal controls and
// other invisible format characters, but keeps the grapheme joiners (ZWJ,
// ZWNJ) and emoji tag characters, which are part of valid graphemes.
func TitleLine(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(raw, "�") {
		if r == '\t' || r == '\n' || r == '\r' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		if unicode.Is(unicode.Cf, r) && r != 0x200C && r != 0x200D && !(r >= 0xE0020 && r <= 0xE007F) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// cleanTitleTheme normalizes the already project-stripped theme: one line,
// separator-only tokens dropped, then clipped to the visible cluster budget.
// Punctuation that belongs to a real theme token (brackets, --help, foo(bar),
// paths) is preserved; only a token made entirely of separators is removed.
func cleanTitleTheme(raw string) string {
	var out []string
	for _, field := range strings.Fields(TitleLine(raw)) {
		if strings.TrimFunc(field, isTitleSeparator) == "" {
			continue
		}
		out = append(out, field)
	}
	return clipGraphemes(strings.Join(out, " "), titleThemeMax)
}

func removeProjectTitle(s, name string) string {
	var b strings.Builder
	pos := 0
	for {
		rel := strings.Index(s[pos:], name)
		if rel < 0 {
			b.WriteString(s[pos:])
			break
		}
		at := pos + rel
		end := at + len(name)
		if projectFieldBefore(s[:at]) {
			// An explicit "name:" / "name：" prefix removes only that one
			// format separator; the theme's own "--help", "/path", "-" etc.
			// are left untouched.
			if r, size := utf8.DecodeRuneInString(s[end:]); size > 0 && (r == ':' || r == '：') {
				b.WriteString(s[pos:at])
				b.WriteByte(' ')
				pos = end + size
				continue
			}
			// A standalone project field/word, never a path component such as
			// /Argo/config or foo/Argo.
			if projectFieldAfter(s[end:]) {
				b.WriteString(s[pos:at])
				b.WriteByte(' ')
				pos = end
				continue
			}
		}
		// Advance by one rune after the unmatched occurrence, so a later
		// bounded occurrence is still found without deleting the word.
		_, size := utf8.DecodeRuneInString(s[at:])
		b.WriteString(s[pos : at+size])
		pos = at + size
	}
	return b.String()
}

func projectFieldBefore(s string) bool {
	if s == "" {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return isProjectFieldBoundary(r)
}

func projectFieldAfter(s string) bool {
	if s == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s)
	return isProjectFieldBoundary(r)
}

// isProjectFieldBoundary is the narrow boundary of an explicit project field
// or standalone repeated word. Punctuation such as "-", "/" and "_" does not
// create a project boundary, so path components and hyphenated words survive.
func isProjectFieldBoundary(r rune) bool { return unicode.IsSpace(r) || r == '|' }

// isTitleSeparator lists punctuation treated as token boundaries and used to
// recognize a separator-only token. Punctuation inside a theme token is kept.
func isTitleSeparator(r rune) bool {
	switch r {
	case '|', ':', '：', ',', '，', '、', ';', '；', '-', '—', '–', '_', '·', '/', '\\',
		'(', ')', '（', '）', '[', ']', '【', '】', '「', '」':
		return true
	}
	return false
}

// clipGraphemes limits s to max Unicode grapheme clusters (UAX #29). A
// truncation keeps max-1 clusters and the ellipsis, so Hangul jamo sequences,
// Indic conjuncts, ZWJ emoji, tag flags and combining marks are never split.
func clipGraphemes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	var ends []int
	it := graphemes.FromString(s)
	for it.Next() {
		ends = append(ends, it.End())
		if len(ends) == max && it.End() < len(s) {
			if max == 1 {
				return "…"
			}
			return s[:ends[max-2]] + "…"
		}
	}
	return s
}
