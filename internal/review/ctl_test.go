package review

import (
	"path/filepath"
	"testing"

	"loom/internal/control"
	"loom/internal/workspace"
)

func TestControlOpenRelativeRepo(t *testing.T) {
	base := isolate(t)
	repo := newRepo(t, filepath.Join(base, "home/r"))
	s := &Service{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, ws, err := s.WS.CreateProject("project", repo)
	if err != nil {
		t.Fatal(err)
	}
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
	defer cancel()
	res, err := s.ctlOpen(t.Context(), control.Request{}, p)
	if err != nil {
		t.Fatal(err)
	}
	if res.WS != ws.ID || res.Repo != repo || len(other) != 0 {
		t.Fatalf("open result %+v, events in other workspace: %d", res, len(other))
	}
	select {
	case ev := <-events:
		if ev.Type != "open" || ev.WS != ws.ID || ev.Repo != repo || ev.Title != p.Title || ev.Spec == nil || ev.Spec.Kind != KindWorktree {
			t.Fatalf("open event %+v", ev)
		}
	default:
		t.Fatal("missing review open event")
	}
}
