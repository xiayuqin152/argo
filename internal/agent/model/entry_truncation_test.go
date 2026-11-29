package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEntryPreservesActualTextTruncation(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		cut  bool
	}{
		{"short ellipsis", "记录原文…", false},
		{"exact ellipsis", strings.Repeat("界", maxEntryText-1) + "…", false},
		{"long CJK", strings.Repeat("界", maxEntryText+1), true},
		{"long emoji", strings.Repeat("😀", maxEntryText+1), true},
		{"clean before counting", strings.Repeat("\x1b[31m界", maxEntryText), false},
		{"mask makes text fit", strings.Repeat("界", maxEntryText-20) + " ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := Entry{Role: "user", NativeID: "synthetic", Text: tc.text}
			for _, entry := range []Entry{AddEntry(nil, input)[0], AddUserTurn(nil, input)[0]} {
				if entry.Truncated != tc.cut || !utf8.ValidString(entry.Text) || utf8.RuneCountInString(entry.Text) > maxEntryText {
					t.Fatalf("truncated=%v want=%v; output=%d runes", entry.Truncated, tc.cut, utf8.RuneCountInString(entry.Text))
				}
				if strings.Contains(entry.Text, "ghp_") {
					t.Fatal("credential fragment survived clipping")
				}
				if tc.cut && !strings.HasSuffix(entry.Text, "…") {
					t.Fatal("clipped text lost its visible marker")
				}
				if again := AddEntry(nil, entry)[0]; again.Text != entry.Text || again.Truncated != entry.Truncated {
					t.Fatal("an existing truncation marker was lost on replay")
				}
			}
		})
	}
}
