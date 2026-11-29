package paths

import (
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FileNameMax bounds FileName, in bytes; well under NAME_MAX (255).
const FileNameMax = 200

// FileName turns a client-supplied file name into one safe path
// element: the last element of any / or \ path, no control or invisible
// format characters (bidi overrides could disguise the name in a terminal),
// valid UTF-8, at most FileNameMax bytes with the extension kept, and never
// empty, "." or "..".
func FileName(raw string) string {
	if i := strings.LastIndexAny(raw, `/\`); i >= 0 {
		raw = raw[i+1:]
	}
	raw = strings.ToValidUTF8(raw, "_")
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			continue
		}
		b.WriteRune(r)
	}
	name := strings.TrimSpace(b.String())
	if len(name) > FileNameMax {
		ext := filepath.Ext(name)
		if len(ext) > 16 {
			ext = ""
		}
		stem := name[:len(name)-len(ext)]
		cut := FileNameMax - len(ext)
		for cut > 0 && !utf8.RuneStart(stem[cut]) {
			cut--
		}
		name = strings.TrimSpace(stem[:cut]) + ext
	}
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}
