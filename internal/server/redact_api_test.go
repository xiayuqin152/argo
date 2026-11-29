package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// FT119-01: the page's text for an Agent goes through the same redact.Text
// as every outbound text (D79), in one piece, before anything shortens it.
func TestRedactAPIMasksWithTheSharedRules(t *testing.T) {
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		(&Server{}).redactText(w, httptest.NewRequest(http.MethodPost, "/api/redact", strings.NewReader(body)))
		return w
	}
	text := "Uncaught TypeError: x\n  at f (https://a.test/app.js?token=abc123:1:2)\nAuthorization: Bearer sk-abcdefghijklmnopqrstu\n普通一行"
	raw, _ := json.Marshal(map[string]string{"text": text})
	w := post(string(raw))
	var v struct {
		Text   string `json:"text"`
		Masked bool   `json:"masked"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); w.Code != 200 || err != nil {
		t.Fatalf("POST = %d %s", w.Code, w.Body)
	}
	for _, leak := range []string{"abc123", "sk-abcdefghijklmnopqrstu"} {
		if strings.Contains(v.Text, leak) {
			t.Fatalf("leaked %q: %s", leak, v.Text)
		}
	}
	if !v.Masked || !strings.HasSuffix(v.Text, "\n普通一行") || strings.Count(v.Text, "\n") != 3 {
		t.Fatalf("lines must stay: %+v", v)
	}
	raw, _ = json.Marshal(map[string]string{"text": "没有密钥"})
	if w := post(string(raw)); !strings.Contains(w.Body.String(), `"masked":false`) {
		t.Fatalf("plain text: %s", w.Body)
	}
	for _, bad := range []string{"{", `{"text":1}`, `{"text":"` + strings.Repeat("a", maxRedactBytes+1) + `"}`} {
		if w := post(bad); w.Code != http.StatusBadRequest && w.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%.20q = %d", bad, w.Code)
		}
	}
}
