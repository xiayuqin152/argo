package ptyd

import "strings"

// Titles come from OSC 0 and OSC 2 (see vt). Agent CLIs animate a spinner
// in their title many times a second; a title is announced only when its
// signature, the text without spinner glyphs, changes. ptyd never writes a
// title into the terminal's byte stream: titles travel as events only.

const maxTitle = 4096

// cleanTitle drops control characters and clips a title.
func cleanTitle(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			continue
		}
		out = append(out, r)
		if len(out) == 200 {
			break
		}
	}
	return string(out)
}

// isSpinner reports glyphs used as title spinners: braille patterns
// (⠋⠙⠹…), quarter circles and squares (◐◓◑◒ ◴◷◶◵ ◰◳◲◱), and the
// asterisk-like frames of Claude Code (· ✢ ✳ ✶ ✻ ✽ …).
func isSpinner(r rune) bool {
	switch {
	case r >= 0x2800 && r <= 0x28ff:
		return true
	case r >= 0x25d0 && r <= 0x25d3, r >= 0x25f0 && r <= 0x25f7:
		return true
	case r >= 0x2722 && r <= 0x273d:
		return true
	}
	return r == 0x00b7
}

// titleSignature is a title without spinner glyphs and extra spaces.
func titleSignature(title string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if isSpinner(r) {
			return -1
		}
		return r
	}, title)), " ")
}
