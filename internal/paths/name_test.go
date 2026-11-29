package paths

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFileName(t *testing.T) {
	long := strings.Repeat("长", 100) + ".md" // 300 bytes of stem
	for raw, want := range map[string]string{
		"report final.pdf":        "report final.pdf",
		"../../etc/passwd":        "passwd",
		`..\..\Windows\evil.bat`:  "evil.bat",
		"/abs/path/x.txt":         "x.txt",
		"a\x00b\x1b[31mc\x7f.txt": "ab[31mc.txt",
		"\u202egnp.exe":           "gnp.exe",
		"zero\u200bwidth.txt":     "zerowidth.txt",
		"line\nbreak\r.txt":       "linebreak.txt",
		"bad\xffutf8.txt":         "bad_utf8.txt",
		"..":                      "file",
		".":                       "file",
		"../":                     "file",
		"   ":                     "file",
		"":                        "file",
		".env":                    ".env",
		"dir/..":                  "file",
	} {
		if got := FileName(raw); got != want {
			t.Errorf("FileName(%q) = %q, want %q", raw, got, want)
		}
	}
	got := FileName(long)
	if len(got) > FileNameMax || !strings.HasSuffix(got, ".md") || !utf8.ValidString(got) || !strings.HasPrefix(got, "长") {
		t.Errorf("long name: %q (%d bytes)", got, len(got))
	}
}
