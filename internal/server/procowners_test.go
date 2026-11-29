package server

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/hostres"
	"loom/internal/ptyd"
)

func TestTerminalOrphanRequiresNoWorkspaceWindowOrAgentOwner(t *testing.T) {
	live := map[string]bool{"ws": true}
	for name, c := range map[string]struct {
		term ptyd.Info
		want bool
	}{
		"live workspace":        {ptyd.Info{WS: "ws", Alive: true}, false},
		"attached window":       {ptyd.Info{WS: "gone", Alive: true, Clients: 1}, false},
		"managed Agent":         {ptyd.Info{WS: "gone", Alive: true, Agent: []byte(`{"run":"r1"}`)}, false},
		"dead terminal":         {ptyd.Info{WS: "gone", Alive: false}, false},
		"unreferenced orphan":   {ptyd.Info{WS: "gone", Alive: true}, true},
		"workspace-less orphan": {ptyd.Info{Alive: true}, true},
	} {
		if got := terminalOrphan(c.term, live); got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}

func TestWorkspaceOfPathPicksTheDeepestRoot(t *testing.T) {
	list := []hostres.OwnerWorkspace{
		{ID: "repo", Roots: []string{"/work/repo"}},
		{ID: "wt", Roots: []string{"/tmp/x", "/work/repo/worktrees/a"}},
	}
	for dir, want := range map[string]string{
		"/work/repo/src":             "repo",
		"/work/repo/worktrees/a/b":   "wt",
		"/work/repo/worktrees/a":     "wt",
		"/work/repository":           "", // a name prefix is not a parent directory
		"/work/repo/../other":        "",
		"":                           "",
		"/work/repo/worktrees/a/../": "repo",
	} {
		if got := workspaceOfPath(list, dir); got != want {
			t.Errorf("%q: got %q, want %q", dir, got, want)
		}
	}
}

func TestWorkspaceOfPathThroughSymlinksAndGlobCharacters(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real", "a[1]*?")
	if err := os.MkdirAll(filepath.Join(real, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "real"), link); err != nil {
		t.Fatal(err)
	}
	// The workspace was added through the link; the task reports the real path
	// (and the other way round), the way macOS /tmp and /private/tmp differ.
	viaLink := []hostres.OwnerWorkspace{{ID: "ws", Roots: []string{filepath.Join(link, "a[1]*?")}}}
	viaReal := []hostres.OwnerWorkspace{{ID: "ws", Roots: []string{real}}}
	for name, c := range map[string]struct {
		list []hostres.OwnerWorkspace
		dir  string
		want string
	}{
		"root via link, dir real":     {viaLink, filepath.Join(real, "src"), "ws"},
		"root real, dir via link":     {viaReal, filepath.Join(link, "a[1]*?", "src"), "ws"},
		"glob characters are literal": {viaReal, filepath.Join(base, "real", "a1", "src"), ""},
	} {
		if got := workspaceOfPath(c.list, c.dir); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
