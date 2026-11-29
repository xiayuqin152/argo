package model

import (
	"math/rand"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCleanReturnsTextAsIsOnlyWhenNothingWouldBeStripped(t *testing.T) {
	parts := []string{"a", "正常", " ", "\n", "\t", "\r", "\x00", "\x7f", "\x1b", "\x1b[31m", "\x1b]52;c;x\a", "\x1bPp\x1b\\", "\u0085", "\u00ad", "\u200d", "\u202e", "\ufeff", "\ufffd", "\xff", "\xe6\xad"}
	random := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for n := random.Intn(6); n >= 0; n-- {
			b.WriteString(parts[random.Intn(len(parts))])
		}
		if s := b.String(); Clean(s) != strip(s) {
			t.Fatalf("Clean(%q) = %q, want %q", s, Clean(s), strip(s))
		}
	}
	for _, s := range []string{"", "plain text", "第一行\n\t第二行 ✓"} {
		if Clean(s) != s {
			t.Fatalf("clean text changed: %q", s)
		}
	}
}

func TestClipCountsRunes(t *testing.T) {
	for _, c := range []struct {
		s    string
		max  int
		want string
	}{{"正常文本", 4, "正常文本"}, {"正常文本", 3, "正常…"}, {"ab\xffc", 4, "ab\xffc"}, {"ab\xffcd", 4, "ab\ufffd…"}, {"abc", 0, ""}} {
		if got := Clip(c.s, c.max); got != c.want {
			t.Fatalf("Clip(%q, %d) = %q, want %q", c.s, c.max, got, c.want)
		}
	}
}

func TestCleanNativeHistoryCannotControlTerminal(t *testing.T) {
	s := "正常\n\x1b[2J\x1b]52;c;secret\a\x1b[31mred\x1b[0m\x1bPpayload\x1b\\\u202eevil\x00"
	got := Clean(s)
	if got != "正常\nredevil" || strings.ContainsRune(got, '\x1b') {
		t.Fatalf("terminal controls reached display: %q", got)
	}
}

func TestAddUserTurnDeduplicatesByNativeID(t *testing.T) {
	long := strings.Repeat("x", maxEntryText+50)
	turns := AddUserTurn(nil, Entry{NativeID: "n1", Text: long})
	turns = AddUserTurn(turns, Entry{NativeID: "n1", Text: long})
	if len(turns) != 1 {
		t.Fatalf("same native id produced %d turns", len(turns))
	}
	if got := len([]rune(turns[0].Text)); got != maxEntryText {
		t.Fatalf("long prompt was not clipped: %d runes, want %d", got, maxEntryText)
	}
	turns = AddUserTurn(turns, Entry{NativeID: "n2", Text: long})
	if len(turns) != 2 || turns[1].NativeID != "n2" {
		t.Fatal("identical text with a new native id was not a new turn")
	}
	if len(AddUserTurn(turns, Entry{Text: long})) != 2 {
		t.Fatal("a turn without a stable native id was indexed")
	}
}

// BG450-01: a record-layer cut that lands inside a token must not leave a
// prefix too short for redact.Text to recognise later.
func TestRecordClipMasksBeforeCutting(t *testing.T) {
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	at := time.Unix(100, 0)
	fields := []struct {
		name string
		max  int
		got  func(s string) string
	}{
		{"Act", 160, func(s string) string { var a Agent; a.Act(s, at); return a.Activity + "|" + a.Steps[0].Text }},
		{"OpenTool", 160, func(s string) string {
			var a Agent
			a.OpenTool(ToolCall{ID: "t", Activity: s})
			return a.Open[0].Activity
		}},
		{"Result.Text", 160, func(s string) string { var a Agent; a.Result(ToolResult{Text: s}); return a.Results[0].Text }},
		{"Result.Error", 200, func(s string) string {
			var a Agent
			a.Result(ToolResult{Text: "x", Error: s})
			return a.Results[0].Error
		}},
		{"AddEntry", maxEntryText, func(s string) string { return AddEntry(nil, Entry{Role: "assistant", Text: s})[0].Text }},
		{"AddUserTurn", maxEntryText, func(s string) string { return AddUserTurn(nil, Entry{NativeID: "u", Text: s})[0].Text }},
		{"NoteSearch", 160, func(s string) string {
			var a Agent
			a.Act(s, at)
			a.NoteSearch("w", s, at, at, false)
			if !strings.HasSuffix(a.Activity, Unsearched) {
				t.Fatalf("NoteSearch lost the step: %q", a.Activity)
			}
			return a.Activity
		}},
	}
	for _, f := range fields {
		cut := strings.Repeat("ab ", f.max/3-3)           // the cut falls 9 runes into the token
		multi := token + " " + strings.Repeat("中", f.max) // the cut falls on a 3-byte rune
		for _, s := range []string{cut + token + " origin main", multi} {
			for _, got := range strings.Split(f.got(s), "|") {
				if strings.Contains(got, "ghp_") || !utf8.ValidString(got) || utf8.RuneCountInString(strings.TrimSuffix(got, Unsearched)) > f.max {
					t.Fatalf("%s(%.20q…) = %q, want the token masked and a clean cut", f.name, s, got)
				}
			}
		}
		// Text that needs no cut is kept as recorded: masking is the
		// outgoing paths' job, and the local page shows what was run.
		if short := "git push " + token; !strings.Contains(f.got(short), token) {
			t.Fatalf("%s changed uncut text: %q", f.name, f.got(short))
		}
	}
}
