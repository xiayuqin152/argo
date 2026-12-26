package sessions

import (
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxChatFileReferences = 20

// ChatFileReference describes an explicit path in visible native message text.
// It neither checks the filesystem nor grants access or attests to a tool read.
type ChatFileReference struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Origin string `json:"origin"`
}

var chatMarkdownLink = regexp.MustCompile(`\[(?:\\.|[^\]\\])*\]\([ \t]*`)

// ChatFileReferences returns explicit local file references found in text
// using the same parser as bounded chat pages.
func ChatFileReferences(text string) []ChatFileReference {
	return chatFileReferences(text, false)
}

// AllChatFileReferencePaths returns every unique explicit local file reference
// path in text without the bounded display cap, for single-record verification.
func AllChatFileReferencePaths(text string) []string {
	var paths []string
	seen := map[string]bool{}
	walkChatFileReferences(text, false, func(value string, _ [2]int) bool {
		if !seen[value] {
			seen[value] = true
			paths = append(paths, value)
		}
		return true
	})
	return paths
}

func chatFileReferences(text string, cut bool) []ChatFileReference {
	return chatFileReferencesChecked(text, cut, nil)
}

func chatFileReferencesChecked(text string, cut bool, accept func(string, [2]int) bool) []ChatFileReference {
	var refs []ChatFileReference
	seen := map[string]bool{}
	walkChatFileReferences(text, cut, func(value string, span [2]int) bool {
		if !seen[value] && (accept == nil || accept(value, span)) {
			seen[value] = true
			refs = append(refs, ChatFileReference{Path: value, Name: path.Base(value), Origin: "text-reference"})
		}
		return len(refs) < maxChatFileReferences
	})
	return refs
}

// Both source admission and final visibility use this parser. Spans include
// the explicit line or Markdown destination and closer, before any ellipsis.
func walkChatFileReferences(text string, cut bool, yield func(string, [2]int) bool) {
	if cut {
		text = strings.TrimSuffix(text, "…")
	}
	add := func(value string, span [2]int) bool {
		return !chatReferencePath(value) || yield(value, span)
	}
	inAttached := false
	offset := 0
	for line := range strings.Lines(text) {
		lineStart := offset
		offset += len(line)
		terminated := strings.HasSuffix(line, "\n")
		if inAttached {
			if !walkAttachedLine(line, lineStart, text[offset:], cut, terminated, &inAttached, add) {
				return
			}
			continue
		}
		value := strings.TrimSpace(line)
		start := lineStart + strings.Index(line, value)
		span := [2]int{start, start + len(value)}
		explicit := false
		// These are the exact prefixes emitted by web/js/agent-chat.js.
		for _, prefix := range []string{"文件引用：", "请用 Read查看图片：", "请用图片查看工具查看图片："} {
			if !strings.HasPrefix(value, prefix) {
				continue
			}
			explicit = true
			value = strings.TrimPrefix(value, prefix)
			mention := strings.HasPrefix(value, "@")
			if mention {
				value = value[1:]
			}
			if strings.HasPrefix(value, `"`) {
				var decoded string
				if json.Unmarshal([]byte(value), &decoded) == nil && !add(decoded, span) {
					return
				}
			} else if mention && (!cut || terminated) && !strings.ContainsRune(value, '"') && strings.IndexFunc(value, unicode.IsSpace) < 0 {
				if !add(value, span) {
					return
				}
			}
			break
		}
		if !explicit {
			if !walkAttachedLine(line, lineStart, text[offset:], cut, terminated, &inAttached, add) {
				return
			}
		}
	}
}

func walkAttachedLine(seg string, segStart int, restText string, cut, terminated bool, inAttached *bool, add func(string, [2]int) bool) bool {
	const (
		attachedOpen  = "<attached_images>"
		attachedClose = "</attached_images>"
	)
	pos := 0
	for pos < len(seg) {
		if *inAttached {
			closeIdx := indexASCIICase(seg[pos:], attachedClose)
			if closeIdx < 0 {
				if trimmed := strings.TrimSpace(seg[pos:]); trimmed != "" {
					if p, ok := parseAttachedImageValue(trimmed, cut, terminated); ok {
						s := segStart + pos + strings.Index(seg[pos:], trimmed)
						if !add(p, [2]int{s, s + len(trimmed)}) {
							return false
						}
					}
				}
				return true
			}
			inner := seg[pos : pos+closeIdx]
			if trimmed := strings.TrimSpace(inner); trimmed != "" {
				if p, ok := parseAttachedImageValue(trimmed, cut, true); ok {
					s := segStart + pos + strings.Index(inner, trimmed)
					if !add(p, [2]int{s, s + len(trimmed)}) {
						return false
					}
				}
			}
			*inAttached = false
			pos += closeIdx + len(attachedClose)
			continue
		}
		mdStart := pos
		searchPos := pos
		opened := false
		for searchPos < len(seg) {
			relOpen := indexASCIICase(seg[searchPos:], attachedOpen)
			if relOpen < 0 {
				break
			}
			openAt := searchPos + relOpen
			afterOpen := openAt + len(attachedOpen)
			closeRel := indexASCIICase(seg[afterOpen:], attachedClose)
			nextOpenRel := indexASCIICase(seg[afterOpen:], attachedOpen)
			if nextOpenRel >= 0 && (closeRel < 0 || nextOpenRel < closeRel) {
				searchPos = afterOpen
				continue
			}
			if closeRel < 0 {
				beforeTrim := strings.TrimSpace(seg[mdStart:openAt])
				afterTrim := strings.TrimSpace(seg[afterOpen:])
				nextClose := indexASCIICase(restText, attachedClose)
				nextOpen := indexASCIICase(restText, attachedOpen)
				closedAhead := nextClose >= 0 && (nextOpen < 0 || nextOpen > nextClose)
				clippedAhead := cut && nextClose < 0 && nextOpen < 0
				if (beforeTrim != "" && afterTrim != "") || (!closedAhead && !clippedAhead) {
					searchPos = afterOpen
					continue
				}
			}
			if openAt > mdStart {
				if !scanMarkdownLinks(seg[mdStart:openAt], segStart+mdStart, add) {
					return false
				}
			}
			*inAttached = true
			pos = afterOpen
			opened = true
			break
		}
		if !opened {
			return scanMarkdownLinks(seg[mdStart:], segStart+mdStart, add)
		}
	}
	return true
}

func scanMarkdownLinks(line string, lineStart int, add func(string, [2]int) bool) bool {
	// Ordinary chat lines need no regexp scratch. Every Markdown link
	// matched below contains the literal destination opener.
	if !strings.Contains(line, "](") {
		return true
	}
	for next := 0; next < len(line); {
		match := chatMarkdownLink.FindStringIndex(line[next:])
		if match == nil {
			break
		}
		match[0] += next
		match[1] += next
		next = match[1]
		// An escaped '[' is literal text, not a Markdown link.
		slashes := 0
		for i := match[0] - 1; i >= 0 && line[i] == '\\'; i-- {
			slashes++
		}
		if slashes%2 != 0 {
			continue
		}
		dest, end, ok := chatMarkdownDestination(line[match[1]:])
		next = match[1] + end
		if ok && !add(chatLocalDestination(dest), [2]int{lineStart + match[1], lineStart + next}) {
			return false
		}
	}
	return true
}

func parseAttachedImageValue(value string, cut, complete bool) (string, bool) {
	v := strings.TrimSpace(value)
	if v == "" {
		return "", false
	}
	if len(v) >= 5 && strings.EqualFold(v[:5], "path:") {
		v = strings.TrimSpace(v[5:])
	}
	if strings.HasPrefix(v, "@") {
		v = v[1:]
	}
	if v == "" {
		return "", false
	}
	if strings.HasPrefix(v, `"`) {
		var decoded string
		if json.Unmarshal([]byte(v), &decoded) != nil || strings.HasPrefix(decoded, "//") {
			return "", false
		}
		return decoded, true
	}
	if strings.HasPrefix(v, "'") {
		if len(v) < 2 || !strings.HasSuffix(v, "'") {
			return "", false
		}
		inner := v[1 : len(v)-1]
		if strings.ContainsRune(inner, '\'') || strings.HasPrefix(inner, "//") {
			return "", false
		}
		return inner, true
	}
	if (cut && !complete) || strings.ContainsRune(v, '"') || strings.HasPrefix(v, "//") {
		return "", false
	}
	return v, true
}

func indexASCIICase(s, lowerNeedle string) int {
	n := len(lowerNeedle)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	for i := 0; i <= len(s)-n; i++ {
		if s[i] != first && s[i] != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// Source spans are transient and never enter the page DTO. A valid path in a
// different (possibly hidden) occurrence cannot approve a cleaned candidate.
type chatReferenceSources struct {
	paths []string
	spans [][2]int
}

func chatFileReferenceSources(text string) *chatReferenceSources {
	text = strings.ToValidUTF8(text, "�")
	source := &chatReferenceSources{}
	walkChatFileReferences(text, false, func(value string, span [2]int) bool {
		source.paths = append(source.paths, value)
		source.spans = append(source.spans, span)
		return true
	})
	return source
}

func (s *chatReferenceSources) visible(text string, cut bool) []ChatFileReference {
	if s == nil || len(s.spans) == 0 {
		return nil
	}
	allowed := make(map[[2]int]string, len(s.spans))
	for i, span := range s.spans {
		if span[0] >= 0 && span[1] <= len(text) {
			allowed[span] = s.paths[i]
		}
	}
	return chatFileReferencesChecked(text, cut, func(value string, span [2]int) bool {
		return allowed[span] == value
	})
}

func chatReferencePath(value string) bool {
	// U+FFFD also rejects paths repaired by native JSON decoding / text
	// cleaning after malformed UTF-8 or an unpaired JSON surrogate.
	return path.IsAbs(value) && len(value) <= 4096 && utf8.ValidString(value) &&
		!strings.ContainsRune(value, utf8.RuneError) && strings.IndexFunc(value, unicode.IsControl) < 0
}

// This is the small inline-link destination syntax used by the web Markdown
// renderer: balanced parentheses, angle-delimited spaces and punctuation
// escapes. A missing closer (including a display cut) produces no reference.
func chatMarkdownDestination(s string) (string, int, bool) {
	var dest strings.Builder
	angle := strings.HasPrefix(s, "<")
	i, depth := 0, 0
	if angle {
		i++
	}
	closed := !angle
	for ; i < len(s); i++ {
		c := s[i]
		if c == '\n' || c == '\r' {
			return "", i + 1, false
		}
		if c == '\\' && i+1 < len(s) && strings.ContainsRune(" !\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", rune(s[i+1])) {
			i++
			dest.WriteByte(s[i])
			continue
		}
		if angle && c == '>' {
			i++
			closed = true
			break
		}
		if !angle {
			if c == '(' {
				depth++
			} else if c == ')' {
				if depth == 0 {
					break
				}
				depth--
			} else if c == ' ' || c == '\t' {
				break
			}
		}
		dest.WriteByte(c)
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return dest.String(), i + 1, closed && depth == 0 && i < len(s) && s[i] == ')'
}

func chatLocalDestination(dest string) string {
	// A remote authority, userinfo, query or fragment is not a local file
	// reference. Percent escapes are decoded once, never as another URL.
	if strings.ContainsAny(dest, "?#") || strings.HasPrefix(dest, "//") {
		return ""
	}
	if strings.HasPrefix(dest, "/") {
		value, err := url.PathUnescape(dest)
		if err == nil && !strings.HasPrefix(value, "//") {
			return value
		}
		return ""
	}
	u, err := url.Parse(dest)
	if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Opaque != "" || u.User != nil ||
		u.Host != "" && !strings.EqualFold(u.Host, "localhost") || strings.HasPrefix(u.Path, "//") {
		return ""
	}
	return u.Path
}
