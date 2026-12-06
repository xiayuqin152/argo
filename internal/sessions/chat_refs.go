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
	offset := 0
	for line := range strings.Lines(text) {
		lineStart := offset
		offset += len(line)
		terminated := strings.HasSuffix(line, "\n")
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
					return
				}
			}
		}
	}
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
