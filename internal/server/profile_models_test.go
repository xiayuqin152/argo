package server

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// POST action=models is the usage page's write endpoint. It returns the
// refreshed profile, reports ownership conflicts as 409, and never treats a
// shared model-name prefix as ownership of another exact model.
func TestAgentProfileModelsEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	write(t, filepath.Join(bin, "othercc"), "#!/bin/sh\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(bin, "othercc"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[`+
		`{"name":"Fake CC","engine":"claude","command":"fakecc"},`+
		`{"name":"Other CC","engine":"claude","command":"othercc"}]}`)
	reloads := 0
	e.s.UsageProfilesChanged = func() { reloads++ }

	var profiles []profileView
	e.api(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "fakecc", "models": []string{"ark/kimi-k3.1-pro"}}, &profiles)
	i := slices.IndexFunc(profiles, func(p profileView) bool { return p.Command == "fakecc" })
	if i < 0 || !slices.Equal(profiles[i].Models, []string{"ark/kimi-k3.1-pro"}) {
		t.Fatalf("saved profiles: %+v", profiles)
	}
	if reloads != 1 {
		t.Fatalf("successful save refreshed usage %d times", reloads)
	}
	if w := e.do(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "othercc", "models": []string{"ark/kimi-k3.1-pro"}}, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "模型归属冲突") || !strings.Contains(w.Body.String(), "Fake CC") {
		t.Fatalf("conflict: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "othercc", "models": []string{"ark/*"}}, bearer); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "完整模型名") {
		t.Fatalf("wildcard: %d %s", w.Code, w.Body)
	}
	if reloads != 1 {
		t.Fatalf("refused saves refreshed usage: %d", reloads)
	}
	e.api(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "models", "command": "othercc", "models": []string{"ark/kimi-k3.1-pro-preview"}}, &profiles)
	i = slices.IndexFunc(profiles, func(p profileView) bool { return p.Command == "othercc" })
	if i < 0 || !slices.Equal(profiles[i].Models, []string{"ark/kimi-k3.1-pro-preview"}) {
		t.Fatalf("prefix-distinct model: %+v", profiles)
	}
	if reloads != 2 {
		t.Fatalf("second successful save refreshed usage %d times", reloads)
	}
}
