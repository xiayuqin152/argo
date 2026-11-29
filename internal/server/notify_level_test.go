package server

import (
	"net/http"
	"os"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func attentionNotify(t *testing.T, e *env, run string) string {
	t.Helper()
	var snap struct {
		Agents []attentionAgent `json:"agents"`
	}
	e.api(http.MethodGet, "/api/attention", nil, &snap)
	for _, a := range snap.Agents {
		if a.Run == run {
			return a.Notify
		}
	}
	t.Fatalf("run %s missing from /api/attention", run)
	return ""
}

// FT18-01: the run's own level wins over its workspace's, and every channel
// (the shell's snapshot, the off-machine notifier) sees the same effective
// level; the card shows the run's own value.
func TestAgentNotifyLevelResolves(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	card := func() string {
		var cards []agentCard
		e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
		for _, c := range cards {
			if c.Run == m.ID {
				return c.Notify
			}
		}
		t.Fatalf("run %s missing from /api/agents", m.ID)
		return ""
	}
	check := func(step, own, effective string) {
		t.Helper()
		notice, _ := e.s.AgentNotice(m.ID)
		if got := card(); got != own {
			t.Fatalf("%s: card notify = %q, want %q", step, got, own)
		}
		if got := attentionNotify(t, e, m.ID); got != effective {
			t.Fatalf("%s: attention notify = %q, want %q", step, got, effective)
		}
		if notice.Notify != effective {
			t.Fatalf("%s: AgentNotice notify = %q, want %q", step, notice.Notify, effective)
		}
	}
	check("default", "", "")
	e.api(http.MethodPut, "/api/workspaces/"+ws+"/notify", map[string]string{"level": model.NotifyNeeds}, nil)
	check("workspace", "", model.NotifyNeeds)
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/notify", map[string]string{"level": model.NotifyAll}, nil)
	check("run", model.NotifyAll, model.NotifyAll)
	if got, _ := store.Manifest(m.ID); got.Notify != model.NotifyAll {
		t.Fatalf("manifest notify = %q", got.Notify)
	}
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/notify", map[string]string{"level": ""}, nil)
	check("run cleared", "", model.NotifyNeeds)

	for _, c := range []struct {
		path string
		body any
		code int
	}{
		{"/api/agents/" + m.ID + "/notify", map[string]string{"level": "mute"}, http.StatusBadRequest},
		{"/api/agents/" + m.ID + "/notify", map[string]any{}, http.StatusBadRequest},
		{"/api/agents/nope/notify", map[string]string{"level": ""}, http.StatusNotFound},
		{"/api/workspaces/nope/notify", map[string]string{"level": ""}, http.StatusNotFound},
	} {
		if w := e.do(http.MethodPut, c.path, c.body, bearer); w.Code != c.code {
			t.Fatalf("PUT %s %v: %d %s", c.path, c.body, w.Code, w.Body)
		}
	}
}

// A failed manifest write leaves the old level in the file and in the cached
// view, and the same request succeeds once the disk accepts it again.
func TestAgentNotifyWriteFailureKeepsOldLevel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	if w := e.do(http.MethodPut, "/api/agents/"+m.ID+"/notify", map[string]string{"level": model.NotifyNeeds}, bearer); w.Code == http.StatusOK {
		t.Fatalf("write into a read-only run directory succeeded: %s", w.Body)
	}
	if got, _ := store.Manifest(m.ID); got.Notify != "" {
		t.Fatalf("manifest after failed write = %q", got.Notify)
	}
	// Rebuild the cached view so it reads the in-memory manifest.
	entry, err := e.s.agents.entry(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	entry.mu.Lock()
	entry.viewRev = ""
	entry.mu.Unlock()
	if got := attentionNotify(t, e, m.ID); got != "" {
		t.Fatalf("in-memory level after failed write = %q", got)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/notify", map[string]string{"level": model.NotifyNeeds}, nil)
	if got := attentionNotify(t, e, m.ID); got != model.NotifyNeeds {
		t.Fatalf("level after retry = %q", got)
	}
}

// Resuming a session from history and forking it keep the newest run's
// level, like the manual title.
func TestSessionResumeAndForkKeepNotifyLevel(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-7777-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, id, "排查登录失败", "原生标题")
	var first terminalView
	e.api(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, &first)
	e.api(http.MethodPut, "/api/agents/"+first.Agent.Run+"/notify", map[string]string{"level": model.NotifyNeeds}, nil)
	e.api(http.MethodDelete, "/api/terminals/"+first.ID, nil, nil)
	for _, action := range []string{"resume", "fork"} {
		var next terminalView
		e.api(http.MethodPost, "/api/sessions/"+id+"/"+action, map[string]any{"ws": ws}, &next)
		if got, err := store.Manifest(next.Agent.Run); err != nil || got.Notify != model.NotifyNeeds {
			t.Fatalf("%s: manifest notify = %+v %v", action, got.Notify, err)
		}
		e.api(http.MethodDelete, "/api/terminals/"+next.ID, nil, nil)
	}
}
