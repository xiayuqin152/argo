package server

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/notify"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

func TestExternalWaitingBySource(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.WS = workspace.OpenAt(filepath.Join(t.TempDir(), "workspaces.json"))
	root, now := t.TempDir(), time.Now()
	if _, _, err := s.WS.CreateProject("project", root); err != nil {
		t.Fatal(err)
	}
	a := sessions.External{Engine: "claude", ID: "shared", CWD: root, Home: t.TempDir(), Live: true, Status: "waiting", StatusAt: now}
	b := a
	b.Home = t.TempDir()
	rep := sessions.ExternalReport{Sessions: []sessions.External{a, b}}
	s.external = &externalWatch{ready: true, report: rep, observe: func(context.Context) (sessions.ExternalReport, error) { return rep, nil }}
	_, q, err := s.externalAttention()
	if err != nil || len(q) != 2 || q[0].QuestionID == q[1].QuestionID || q[0].Run != q[1].Run {
		t.Errorf("expected distinct questions with the same deep link, got %d, err=%v", len(q), err)
	}
	first := make(chan struct{})
	n, err := notify.New(notify.Options{
		ConfigFile: filepath.Join(t.TempDir(), "notify.json"), Now: func() time.Time { return now },
		Client:           &http.Client{Transport: agentNotificationTransport{}},
		Tasks:            func() ([]providers.TaskMeta, error) { return nil, nil },
		ExternalInterval: time.Hour,
		External: func(ctx context.Context) ([]notify.ExternalSession, error) {
			select {
			case <-first:
				return s.ObserveExternalSessions(ctx)
			default:
				close(first)
				return nil, nil
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	if _, err := n.SetTargets(nil, []notify.TargetRequest{{Name: "test", Kind: notify.KindJSON, URL: "https://notify.invalid/", Events: []string{notify.EventAgentQuestion}}}); err != nil {
		t.Fatal(err)
	}
	receiveCompletion(t, first)
	for range 2 {
		n.PollExternalOnce()
		if total := n.History("", "", 0, time.Time{}).Total; total != 2 {
			t.Fatalf("got %d waiting notifications, want one per source", total)
		}
	}
}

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
