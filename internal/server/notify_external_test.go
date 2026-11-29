package server

import (
	"context"
	"testing"
	"time"

	"loom/internal/sessions"
)

// feat/notify-outbox: the notifier's external-session source reuses the
// page's scanner and maps a session's cwd to the workspace whose root
// contains it. Unmapped and non-live sessions are not returned (there is no
// workspace to link back to, and a finished conversation is not an event).
func TestObserveExternalSessionsMapsWorkspaceForNotify(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "notify-external")
	ws := e.workspace(root)
	stored, err := e.s.WS.Get(ws)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute)
	e.s.external.observe = func(context.Context) (sessions.ExternalReport, error) {
		return sessions.ExternalReport{Supported: true, Sessions: []sessions.External{
			{Engine: "claude", ID: "s1", CLI: "fake-cc", Title: "登录排查", CWD: root, Live: true,
				Status: "waiting", WaitingFor: "permission prompt", StatusAt: at},
			{Engine: "codex", ID: "s2", Title: "外部目录", CWD: e.home, Live: true, Status: "waiting"},
			{Engine: "claude", ID: "s3", CWD: root, Live: false, Status: "waiting"},
		}}, nil
	}
	list, err := e.s.ObserveExternalSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("sessions = %+v", list)
	}
	got := list[0]
	if got.Engine != "claude" || got.ID != "s1" || got.CLI != "fake-cc" || got.Title != "登录排查" ||
		got.Status != "waiting" || got.WaitingFor != "permission prompt" || !got.StatusAt.Equal(at) || !got.Live {
		t.Fatalf("session fields: %+v", got)
	}
	if got.WS != ws || got.WSName != stored.Name || got.Level != stored.Notify {
		t.Fatalf("workspace mapping: %+v, want ws=%s name=%s level=%q", got, ws, stored.Name, stored.Notify)
	}
}
