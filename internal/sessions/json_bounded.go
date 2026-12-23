package sessions

import (
	"context"
	"encoding/json"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/redact"
)

// invalidUTF8JSONBytes matches the active Go toolchain's encoding/json byte
// length for an invalid UTF-8 byte (6 for � in Go <=1.25, 3 for U+FFFD in Go >=1.26).
var invalidUTF8JSONBytes = func() int {
	b, _ := json.Marshal("\xff")
	return len(b) - 2
}()

var doubleInvalidUTF8JSONBytes = func() int {
	inner, _ := json.Marshal("\xff")
	outer, _ := json.Marshal(string(inner[1 : len(inner)-1]))
	return len(outer) - 2
}()

func doubleJSONRuneBytes(r rune, size int) int {
	if r == utf8.RuneError && size == 1 {
		return doubleInvalidUTF8JSONBytes
	}
	switch r {
	case '"', '\\':
		return 4 // inner \" or \\ -> outer \\\" or \\\\
	case '\n', '\r', '\t':
		return 3 // inner \n -> outer \\n
	case '<', '>', '&', 0x2028, 0x2029:
		return 7 // inner \uXXXX -> outer \\uXXXX
	}
	if r < 0x20 {
		return 7 // inner \u00XX -> outer \\u00XX
	}
	return utf8.RuneLen(r)
}

// boundedUserNoticeJSON bounds a Codex user-notice tool call's JSON arguments
// to fit cap outer-JSON-encoded bytes while keeping valid {"message":"..."}
// JSON. Credentials across the whole message are masked before slicing.
// handled is false when raw is not a valid user-notice payload or cap cannot
// fit the wrapper, signaling the caller to fall back to boundedChatString.
func boundedUserNoticeJSON(ctx context.Context, name, raw string, cap int) (string, bool, bool) {
	if err := ctx.Err(); err != nil {
		return "", false, false
	}
	n, err := jsonStringBytes(ctx, raw)
	if err != nil {
		return "", false, false
	}
	if n <= cap {
		return raw, false, true
	}
	msg, ok := providers.UserNoticeMessage(name, raw)
	if !ok {
		return "", false, false
	}
	masked := redact.Text(model.Clean(msg))
	type userNoticeEnvelope struct {
		Message string `json:"message"`
	}
	const (
		emptyWrapperBytes    = 20 // jsonStringBytes(`{"message":""}`)
		ellipsisWrapperBytes = 23 // jsonStringBytes(`{"message":"…"}`)
	)
	if cap < ellipsisWrapperBytes {
		if cap >= emptyWrapperBytes && len(masked) <= cap-emptyWrapperBytes {
			if enc, err := json.Marshal(userNoticeEnvelope{Message: masked}); err == nil {
				encoded := string(enc)
				if b, err := jsonStringBytes(ctx, encoded); err == nil && b <= cap {
					return encoded, true, true
				}
			}
		}
		return "", false, false
	}
	used := emptyWrapperBytes
	cutBytes := 0
	cutOverflow := false
	truncated := false
	for i := 0; i < len(masked); {
		r, size := utf8.DecodeRuneInString(masked[i:])
		cost := doubleJSONRuneBytes(r, size)
		if !cutOverflow {
			if used+3+cost <= cap {
				cutBytes = i + size
			} else {
				cutOverflow = true
			}
		}
		used += cost
		i += size
		if used > cap {
			truncated = true
			break
		}
	}
	prefix := masked
	suffix := ""
	if truncated {
		prefix = masked[:cutBytes]
		suffix = "…"
	}
	for {
		enc, err := json.Marshal(userNoticeEnvelope{Message: prefix + suffix})
		if err != nil {
			return "", false, false
		}
		encoded := string(enc)
		b, err := jsonStringBytes(ctx, encoded)
		if err != nil {
			return "", false, false
		}
		if b <= cap {
			return encoded, true, true
		}
		if len(prefix) == 0 {
			return "", false, false
		}
		_, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
		suffix = "…"
	}
}

// BoundedJSONString returns a UTF-8 preview fitting an encoded JSON string
// budget (including HTML escaping). cap must be at least 8 bytes.
// Whole credentials are masked before cutting a prefix. Fitting strings stay
// unchanged, including their original masking and truncation semantics.
func BoundedJSONString(s string, cap int) (string, bool) {
	return boundedChatString(s, cap)
}

func boundedChatString(s string, cap int) (string, bool) {
	text, cut, _ := boundedChatStringWithSpans(s, cap, nil)
	return text, cut
}

func boundedChatStringWithSpans(s string, cap int, spans [][2]int) (string, bool, [][2]int) {
	p := BoundedJSONText{original: s, originalSpans: spans}
	text, cut, mapped, _ := p.bound(context.Background(), cap)
	return text, cut, mapped
}

// BoundedJSONText reuses one display string's complete masking and JSON size
// across response budget passes. Keep it local to one response; it is mutable
// and never mutates or replaces the original text.
type BoundedJSONText struct {
	original, masked           string
	originalBytes, maskedBytes int
	originalSpans, maskedSpans [][2]int
}

func NewBoundedJSONText(s string) *BoundedJSONText {
	return &BoundedJSONText{original: s}
}

// Bound has BoundedJSONString's semantics, with cancellation and reusable
// preparation. cap must be at least 8 bytes. A canceled call returns no text.
func (p *BoundedJSONText) Bound(ctx context.Context, cap int) (string, bool, error) {
	text, cut, _, err := p.bound(ctx, cap)
	return text, cut, err
}

func (p *BoundedJSONText) bound(ctx context.Context, cap int) (string, bool, [][2]int, error) {
	if err := ctx.Err(); err != nil {
		return "", false, nil, err
	}
	// JSON escaping cannot shorten the string. Leave its exact size unknown
	// until a cap large enough to hold the unescaped bytes needs it.
	if p.originalBytes == 0 && len(p.original)+2 <= cap {
		n, err := jsonStringBytes(ctx, p.original)
		if err != nil {
			return "", false, nil, err
		}
		p.originalBytes = n
	}
	if p.originalBytes != 0 && p.originalBytes <= cap {
		return p.original, false, p.originalSpans, nil
	}
	if p.maskedBytes == 0 && p.masked == "" {
		// Mask the whole credential before a prefix can make it unrecognizable.
		s, spans, err := redact.TextWithSpansContext(ctx, p.original, p.originalSpans)
		if err != nil {
			return "", false, nil, err
		}
		p.masked, p.maskedSpans = s, spans
	}
	if p.maskedBytes == 0 && len(p.masked)+2 <= cap {
		n, err := jsonStringBytes(ctx, p.masked)
		if err != nil {
			return "", false, nil, err
		}
		p.maskedBytes = n
	}
	if p.maskedBytes != 0 && p.maskedBytes <= cap {
		return p.masked, true, p.maskedSpans, nil
	}
	text, err := jsonStringPrefix(ctx, p.masked, cap)
	return text, true, p.maskedSpans, err
}

// These counts match encoding/json's default HTML escaping. Count bytes
// directly instead of allocating full JSON and repeatedly encoding prefixes.
func jsonRuneBytes(r rune) int {
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '<', '>', '&', '\u2028', '\u2029':
		return 6
	}
	if r < 0x20 {
		return 6
	}
	return utf8.RuneLen(r)
}

func jsonStringBytes(ctx context.Context, s string) (int, error) {
	n, check := 2, 0 // quotes
	for i := 0; i < len(s); {
		if i >= check {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			check = i + 4096
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += invalidUTF8JSONBytes
		} else {
			n += jsonRuneBytes(r)
		}
		i += size
	}
	return n, ctx.Err()
}

func jsonStringPrefix(ctx context.Context, s string, cap int) (string, error) {
	// Retain the existing candidate boundary, including invalid UTF-8 input.
	end := min(len(s), cap)
	for end < len(s) && end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	n, used, check, invalid := 0, 5, 0, false // quotes + ellipsis
	for n < end {
		if n >= check {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			check = n + 4096
		}
		r, size := utf8.DecodeRuneInString(s[n:end])
		cost := jsonRuneBytes(r)
		if used+cost > cap {
			break
		}
		used += cost
		n += size
		invalid = invalid || r == utf8.RuneError && size == 1
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	text := s[:n]
	if invalid {
		text = string([]rune(text)) // same normalization as the original prefix
	}
	return text + "…", nil
}
