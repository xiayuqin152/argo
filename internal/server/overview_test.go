package server

import (
	"net/http"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// GET /api/agents without ws lists every workspace (docs/api.md v1.22 #14);
// each card carries ws/context so the overview can jump to its terminal.
func TestAgentsAcrossWorkspaces(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
	fakeAgent(t, e)
	a, b := e.repos()
	wsA, wsB := e.workspace(a), e.workspace(b)

	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": wsA, "cwd": a, "profile": "Fake CC", "context": "root:" + a}, &term)
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": wsB, "cwd": b, "profile": "Fake CC", "context": "root:" + b}, &term)

	var all []agentCard
	e.api(http.MethodGet, "/api/agents", nil, &all)
	if len(all) != 2 {
		t.Fatalf("all workspaces: %+v", all)
	}
	want := map[string]string{wsA: "root:" + a, wsB: "root:" + b}
	for _, c := range all {
		if c.Status == "" || c.Run == "" || c.Terminal == "" {
			t.Fatalf("card is missing the fields the overview needs: %+v", c)
		}
		if want[c.WS] != c.Context {
			t.Fatalf("card ws/context = %q/%q, want %q", c.WS, c.Context, want[c.WS])
		}
		if c.WS != wsA && c.WS != wsB {
			t.Fatalf("unexpected workspace: %+v", c)
		}
		delete(want, c.WS)
	}
	if len(want) != 0 {
		t.Fatalf("workspaces without a card: %v", want)
	}

	var onlyA []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+wsA, nil, &onlyA)
	if len(onlyA) != 1 || onlyA[0].WS != wsA {
		t.Fatalf("ws filter: %+v", onlyA)
	}

	// The raw statuses are the same ones the attention counts use.
	for _, c := range all {
		switch c.Status {
		case model.Active, model.Waiting, model.Failed, model.Done, model.Complete, model.Stopped, model.Pending, model.Unknown:
		default:
			t.Fatalf("unexpected status %q", c.Status)
		}
	}
}
