package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"

	"loom/internal/redact"
)

// FT124-03: while 「演示中」 the page covers credentials in terminal text.
// It asks for the ranges instead of carrying its own copy of the rules
// (RE2 inline flags and the code checks do not translate to JavaScript), so
// what is covered on screen is exactly what redact.Text masks. Read only.
const (
	redactSpansMaxLines = 2000
	redactSpansMaxBody  = 1 << 20
)

func (s *Server) redactSpans(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, redactSpansMaxBody)
	var req struct {
		Lines []string `json:"lines"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, errors.New("文本过长"))
			return
		}
		fail(w, invalid("请求不是有效的 JSON：%v", err))
		return
	}
	if len(req.Lines) > redactSpansMaxLines {
		fail(w, invalid("一次最多 %d 行", redactSpansMaxLines))
		return
	}
	out := make([][][2]int, len(req.Lines))
	for i, line := range req.Lines {
		for _, sp := range redact.Spans(line) {
			out[i] = append(out[i], [2]int{utf16Index(line, sp[0]), utf16Index(line, sp[1])})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"spans": out})
}

// utf16Index is the JavaScript string index of byte offset b of s.
func utf16Index(s string, b int) int {
	n := 0
	for _, r := range s[:b] {
		if r >= 0x10000 && r != utf8.RuneError {
			n += 2
		} else {
			n++
		}
	}
	return n
}
