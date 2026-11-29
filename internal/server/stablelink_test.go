package server

import (
	"net/http"
	"path/filepath"
	"testing"

	"loom/internal/install"
)

// The `_agent` wrapper outlives this serve. A managed install's version
// directory is pruned on upgrade, so the wrapper must be started from the
// install link; a development build keeps its own path (fakeAgent's case).
func TestManagedAgentWrapperUsesTheInstallLink(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := l.Install(e.s.Exe, "v1")
	if err != nil {
		t.Fatal(err)
	}
	e.s.Exe = filepath.Join(dir, "argo")
	a, _ := e.repos()
	id := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Fake CC"}, &term)
	if len(term.Command) == 0 || term.Command[0] != l.Link {
		t.Fatalf("agent wrapper command %q, want the install link %q", term.Command, l.Link)
	}
}
