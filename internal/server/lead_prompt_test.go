package server

import (
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

// FT77-02: GET/PUT/DELETE /api/agents/lead-prompt. A save or reset names the
// revision it was shown; a change on disk in between is a 409 and nothing is
// written. A reset keeps a backup.
func TestLeadPromptEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var v providers.LeadPromptInfo
	e.api(http.MethodGet, "/api/agents/lead-prompt", nil, &v)
	if v.Source != providers.LeadBuiltin || v.Revision != "" || strings.Contains(v.Text, "{{loom}}") || v.Chars == 0 {
		t.Fatalf("builtin %s rev=%q chars=%d", v.Source, v.Revision, v.Chars)
	}
	e.api(http.MethodPut, "/api/agents/lead-prompt", map[string]any{"text": "小任务自己做", "revision": ""}, &v)
	if v.Source != providers.LeadCustom || v.Text != "小任务自己做" || v.Chars != 6 {
		t.Fatalf("custom %+v", v)
	}
	shown := v.Revision
	if err := os.WriteFile(v.Path, []byte("别处改过"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPut, "/api/agents/lead-prompt", map[string]any{"text": "覆盖", "revision": shown}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale save: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodDelete, "/api/agents/lead-prompt?revision="+url.QueryEscape(shown), nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale reset: %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(v.Path); string(b) != "别处改过" {
		t.Fatalf("refused request wrote lead.md: %q", b)
	}
	e.api(http.MethodGet, "/api/agents/lead-prompt", nil, &v)
	var reset struct {
		providers.LeadPromptInfo
		Backup string `json:"backup"`
	}
	e.api(http.MethodDelete, "/api/agents/lead-prompt?revision="+url.QueryEscape(v.Revision), nil, &reset)
	if reset.Source != providers.LeadBuiltin || reset.Backup == "" {
		t.Fatalf("reset %+v", reset)
	}
	if b, _ := os.ReadFile(reset.Backup); string(b) != "别处改过" {
		t.Fatalf("backup %q", b)
	}
	if w := e.do(http.MethodPut, "/api/agents/lead-prompt", map[string]any{"text": strings.Repeat("x", 70<<10), "revision": ""}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("oversized: %d", w.Code)
	}
}
