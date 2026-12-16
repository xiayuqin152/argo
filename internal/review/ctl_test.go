package review

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"loom/internal/control"
	"loom/internal/workspace"
)

func newControlOpenService(t *testing.T) (*Service, workspace.Workspace, string) {
	t.Helper()
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/r"))
	s := &Service{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, ws, err := s.WS.CreateProject("project", repo)
	if err != nil {
		t.Fatal(err)
	}
	return s, ws, repo
}

func TestControlOpenRelativeRepo(t *testing.T) {
	s, ws, repo := newControlOpenService(t)
	for _, bad := range []OpenParams{{Repo: "r"}, {CWD: repo, Repo: ".."}} {
		if _, err := s.ctlOpen(t.Context(), control.Request{}, bad); control.ExitCode(err) != control.CodeUsage {
			t.Fatalf("invalid repo %+v: %v", bad, err)
		}
	}
	p := OpenParams{CWD: filepath.Dir(repo), Repo: "r", Title: "review"}
	other, stop := s.hub.subscribe("other")
	defer stop()
	if _, err := s.ctlOpen(t.Context(), control.Request{}, p); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("no listener in the target workspace: %v", err)
	}

	events, cancel := s.hub.subscribe(ws.ID)
	res, err := s.ctlOpen(t.Context(), control.Request{}, p)
	if err != nil {
		t.Fatal(err)
	}
	if res.WS != ws.ID || res.Repo != repo || len(events) != 1 || len(other) != 0 {
		t.Fatalf("open result %+v, events in target=%d, other=%d", res, len(events), len(other))
	}
	ev := <-events
	if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo || ev.Title != p.Title || ev.Spec == nil || ev.Spec.Kind != KindWorktree {
		t.Fatalf("open event %+v", ev)
	}
	cancel()
	if _, err := s.ctlOpen(t.Context(), control.Request{}, p); control.ExitCode(err) != control.CodeDisconnected || len(events) != 0 {
		t.Fatalf("after unsubscribe: err=%v, events=%d", err, len(events))
	}
}

func TestControlOpenCallbackWithSSEListener(t *testing.T) {
	s, ws, repo := newControlOpenService(t)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"success", nil},
		{"failed", errors.New("open failed")},
		{"disconnected", control.Disconnected("审阅视图")},
		{"timeout after dispatch", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, cancel := s.hub.subscribe(ws.ID)
			defer cancel()
			calls := 0
			s.Open = func(_ context.Context, _ control.Request, ev Event) error {
				calls++
				if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo {
					t.Errorf("open event %+v", ev)
				}
				return tc.err
			}
			res, err := s.ctlOpen(t.Context(), control.Request{}, OpenParams{CWD: repo})
			if control.ExitCode(tc.err) == control.CodeDisconnected {
				if err != nil || res.WS != ws.ID || res.Repo != repo || len(events) != 1 {
					t.Fatalf("independent listener: %+v, err=%v, events=%d", res, err, len(events))
				}
				ev := <-events
				if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo || calls != 1 {
					t.Fatalf("fallback: %+v, calls=%d", ev, calls)
				}
				return
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("open error = %v, want %v", err, tc.err)
			}
			if tc.err == nil && (res.WS != ws.ID || res.Repo != repo) {
				t.Errorf("open result %+v", res)
			}
			if tc.err != nil && res != (OpenResult{}) {
				t.Errorf("result on error: %+v", res)
			}
			if calls != 1 || len(events) != 0 {
				t.Fatalf("callback calls=%d, SSE events=%d, want 1 and 0", calls, len(events))
			}
		})
	}
}
