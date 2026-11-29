package server

import (
	"net/http"
	"strings"
	"testing"
)

// FT17-01: the page's 复制摘要 reaches redaction through the mounted,
// authenticated route, not only the handler.
func TestRedactRouteServesTheSummary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var v struct {
		Text   string `json:"text"`
		Masked bool   `json:"masked"`
	}
	e.api(http.MethodPost, "/api/redact", map[string]string{"text": "# 摘要\n> key sk-abcdefghijklmnopqrstu"}, &v)
	if !v.Masked || strings.Contains(v.Text, "sk-abcdefghijklmnopqrstu") || !strings.HasPrefix(v.Text, "# 摘要\n> key ") {
		t.Fatalf("%+v", v)
	}
	if w := e.do(http.MethodPost, "/api/redact", map[string]string{"text": "x"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("without the token: %d", w.Code)
	}
}
