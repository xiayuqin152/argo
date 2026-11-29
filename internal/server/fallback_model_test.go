package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// FT150-01 user entry: 设置 → Agent CLI → 备用模型 saves through POST
// /api/agents/profiles, and the next launch of that CLI carries the flag.
func TestFallbackModelSettingReachesTheLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	id := e.workspace(a)
	if w := e.do(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "fallback", "command": "fakecc", "fallbackModels": []string{"--model"}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("flag-like name: %d %s", w.Code, w.Body)
	}
	var profiles []profileView
	e.api(http.MethodPost, "/api/agents/profiles", map[string]any{"action": "fallback", "command": "fakecc", "fallbackModels": []string{"sonnet", "haiku"}}, &profiles)
	i := slices.IndexFunc(profiles, func(p profileView) bool { return p.Command == "fakecc" })
	if i < 0 || !slices.Equal(profiles[i].FallbackModels, []string{"sonnet", "haiku"}) {
		t.Fatalf("profiles: %+v", profiles)
	}
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Fake CC"}, &term)
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io?t="+testToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	screen, _ := readScreen(t, conn, "fake-agent run="+term.Agent.Run+" args=")
	if !strings.Contains(screen, "--fallback-model sonnet,haiku") {
		t.Fatalf("launch lacks --fallback-model: %q", screen)
	}
}

// The session info's fallback line reads the lead's model_fallback record.
func TestTeamViewShowsModelFallback(t *testing.T) {
	e := newEnv(t)
	m, _ := e.nativeRun(t, "备用模型",
		`{"type":"user","timestamp":"2026-11-06T01:11:04Z","message":{"role":"user","content":"say hi"}}`,
		`{"type":"system","subtype":"model_fallback","timestamp":"2026-11-06T01:11:06Z","trigger":"server_error","originalModel":"primary-opus","fallbackModel":"backup-a"}`)
	v, err := e.s.agents.team(m.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if v.Fallback == nil || v.Fallback.From != "primary-opus" || v.Fallback.To != "backup-a" || v.Fallback.Trigger != "server_error" {
		t.Fatalf("fallback: %+v", v.Fallback)
	}
}
