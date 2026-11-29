package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// FT124-03: the page asks which parts of terminal lines to cover while
// presenting; the answer is internal/redact's own spans in UTF-16 units
// (JavaScript string indices), per line, in order.
func TestRedactSpansAreUTF16PerLine(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	lines := []string{
		"export ARK_API_KEY=abcd1234",
		"中文 Authorization: Bearer x.y-z",
		"😀 token=tok3n done",
		"plain text",
		"中文 9fQ2xZ7mK4pL8sT1vB6nR3cW5yH0jD2gA4uE7iOq 结束", // BG355-01: no prefix, no keyword
		"curl -u admin:hunter2。", // BG415-01: the masked value ends in a multi-byte character
	}
	w := e.do(http.MethodPost, "/api/redact/spans", map[string]any{"lines": lines}, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("spans: %d %s", w.Code, w.Body)
	}
	var got struct{ Spans [][][2]int }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// UTF-16: 中文 is 2 units, the emoji 2 (a surrogate pair).
	want := [][][2]int{{{19, 27}}, {{25, 30}}, {{9, 14}}, nil, {{3, 43}}, {{14, 21}}}
	if len(got.Spans) != len(want) {
		t.Fatalf("spans %v", got.Spans)
	}
	for i := range want {
		if len(got.Spans[i]) != len(want[i]) || (len(want[i]) > 0 && got.Spans[i][0] != want[i][0]) {
			t.Errorf("line %d %q: %v, want %v", i, lines[i], got.Spans[i], want[i])
		}
	}
	// Bounds: too many lines or too much text is refused, not truncated.
	many := make([]string, 2001)
	if w := e.do(http.MethodPost, "/api/redact/spans", map[string]any{"lines": many}, bearer); w.Code != http.StatusBadRequest {
		t.Errorf("2001 lines: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/redact/spans", map[string]any{"lines": []string{strings.Repeat("x", 2<<20)}}, bearer); w.Code != http.StatusRequestEntityTooLarge && w.Code != http.StatusBadRequest {
		t.Errorf("2 MiB: %d", w.Code)
	}
	if w := e.do(http.MethodPost, "/api/redact/spans", map[string]any{"lines": lines}); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", w.Code)
	}
}
