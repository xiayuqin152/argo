package ptyd

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Titles come from OSC 0 and OSC 2 (see vt). Agent CLIs animate a spinner
// in their title many times a second; a title is announced only when its
// signature, the text without spinner glyphs, changes. ptyd never writes a
// title into the terminal's byte stream: titles travel as events only.

const maxTitle = 4096

// cleanTitle drops control characters and clips a title.
func cleanTitle(s string) string {
	var buf [200 * utf8.UTFMax]byte
	n := 0
	runes := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			continue
		}
		n += utf8.EncodeRune(buf[n:], r)
		runes++
		if runes == 200 {
			break
		}
	}
	return string(buf[:n])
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

func writeTitleSignatureBuf(dst []byte, title string) ([]byte, bool) {
	n := 0
	needSpace := false
	wroteWord := false
	for _, r := range title {
		if isSpinner(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if wroteWord {
				needSpace = true
			}
			continue
		}
		if needSpace {
			if n+1 > len(dst) {
				return nil, false
			}
			dst[n] = ' '
			n++
			needSpace = false
		}
		w := utf8.RuneLen(r)
		if w < 0 {
			r = utf8.RuneError
			w = utf8.RuneLen(r)
		}
		if n+w > len(dst) {
			return nil, false
		}
		n += utf8.EncodeRune(dst[n:], r)
		wroteWord = true
	}
	return dst[:n], true
}

// sameTitleSignature compares titleSignature(title) == prevSig with zero heap
// allocations when the title fits within cleanTitle's 200-rune cap.
func sameTitleSignature(title, prevSig string) (sig string, changed bool) {
	var buf [200 * utf8.UTFMax]byte
	if b, ok := writeTitleSignatureBuf(buf[:], title); ok {
		if string(b) == prevSig {
			return prevSig, false
		}
		return string(b), true
	}
	s := titleSignature(title)
	return s, s != prevSig
}

// titleSignature is a title without spinner glyphs and extra spaces.
func titleSignature(title string) string {
	var buf [200 * utf8.UTFMax]byte
	if b, ok := writeTitleSignatureBuf(buf[:], title); ok {
		return string(b)
	}
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if isSpinner(r) {
			return -1
		}
		return r
	}, title)), " ")
}
