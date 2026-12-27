package server

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/ptyd"
	"loom/internal/review"
	"loom/internal/workspace"
)

func TestReviewSendWorkspace(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	ws := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	rv, err := review.New(ws, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Token: testToken, WS: ws, events: events.New(), extras: []Registrar{rv}}
	e := &env{t: t, home: base, host: "localhost", s: s}
	a, b := e.repos()
	_, source := createTestProject(t, ws, "a", a)
	_, other := createTestProject(t, ws, "b", b)
	n, err := rv.Notes.Create(a, review.NewNote{Path: "README.md", StartLine: 1, EndLine: 1, Body: "question"}, review.AuthorUser, "")
	if err != nil {
		t.Fatal(err)
	}
	terms := []ptyd.Info{
		{ID: "one", WS: source.ID, Agent: []byte(`{"run":"a"}`), Alive: true},
		{ID: "two", WS: other.ID, Agent: []byte(`{"run":"b"}`), Alive: true},
		{ID: "dead", WS: source.ID},
	}
	s.agents = &agentHub{list: func(context.Context) ([]ptyd.Info, int, error) { return terms, 1, nil }}
	const send = "/api/review/notes/send"
	req := review.SendRequest{WS: source.ID, IDs: []string{n.ID}, RequestID: "handoff"}
	for _, to := range []review.SentTo{{Run: "b"}, {Terminal: "two"}, {Terminal: "dead"}, {Run: "a", Terminal: "two"}, {Run: "b", Terminal: "one"}} {
		req.To = &to
		if w := e.do("POST", send, req, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("foreign or stale target %+v: got %d, want 403", to, w.Code)
		}
	}
	req.To = &review.SentTo{Run: "a", Terminal: "one"}
	e.api("POST", send, req, nil)
	receipt := map[string]string{"ws": other.ID, "requestId": req.RequestID}
	if w := e.do("POST", send+"/confirm", receipt, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("foreign receipt: %d", w.Code)
	}
	receipt["ws"] = source.ID
	e.api("POST", send+"/confirm", receipt, nil)
	if got, err := rv.Notes.Get(n.ID); err != nil || !got.SentToAgent || got.SentTo == nil || *got.SentTo != *req.To {
		t.Fatalf("confirmed target: %+v, %v", got.SentTo, err)
	}
	// A reconnected run now resolves to another workspace despite the old pane.
	terms = append(terms, ptyd.Info{ID: "new", WS: other.ID, Agent: terms[0].Agent, Alive: true, Created: time.Now()})
	req.RequestID = "reconnect"
	if w := e.do("POST", send, req, bearer); w.Code != http.StatusForbidden {
		t.Fatalf("stale selection: %d", w.Code)
	}
}
