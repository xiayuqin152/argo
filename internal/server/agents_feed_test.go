package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/events"
)

// OR-014: the page reads the Agent events of every workspace as one "agents"
// subscription of its window socket: an Agent started before the page
// subscribed and Agents of other workspaces started after it all arrive on
// that subscription, and each event names its own workspace.
func TestAgentsFeedCarriesEveryWorkspaceOnOneSubscription(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	a, b := e.repos()
	c := filepath.Join(e.home, "repos", "c")
	write(t, filepath.Join(c, "README.md"), "# c\n")
	git(t, c, "init", "-q")
	git(t, c, "add", "-A")
	git(t, c, "commit", "-qm", "init")
	ws := []string{e.workspace(a), e.workspace(b), e.workspace(c)}
	roots := []string{a, b, c}
	launch := func(i int) string {
		var term terminalView
		e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws[i], "cwd": roots[i], "profile": "Fake CC"}, &term)
		if term.Agent == nil {
			t.Fatalf("agent terminal %d: %+v", i, term)
		}
		return term.Agent.Run
	}
	first := launch(0)

	win := e.window(t)
	// A window feed names no workspace; asking for one is refused.
	win.Subscribe("agents", ws[0], nil)
	if f := win.NextError("agents", 5*time.Second); f.Code != events.CodeInvalid {
		t.Fatalf("subscribe with ws: %+v", f)
	}
	win.Subscribe("agents", "", nil)
	want := map[string]string{first: ws[0]}
	got := map[string]string{}
	next := func() {
		t.Helper()
		f := win.NextData("agents", "", 10*time.Second)
		if f.WS != "" {
			t.Fatalf("window feed frame carries ws %q", f.WS)
		}
		var ev agentEvent
		if err := json.Unmarshal(f.Data, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Run != "" && ev.Revision != "" {
			got[ev.Run] = ev.WS
		}
	}
	for deadline := time.Now().Add(10 * time.Second); got[first] == ""; {
		if time.Now().After(deadline) {
			t.Fatalf("no snapshot event for %s: %v", first, got)
		}
		next()
	}
	want[launch(1)] = ws[1]
	want[launch(2)] = ws[2]
	for deadline := time.Now().Add(15 * time.Second); len(got) < len(want); {
		if time.Now().After(deadline) {
			t.Fatalf("events %v, want %v", got, want)
		}
		next()
	}
	for run, w := range want {
		if got[run] != w {
			t.Fatalf("run %s: ws %q, want %q (all %v)", run, got[run], w, got)
		}
	}
}
