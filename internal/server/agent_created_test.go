package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// OR-006: every managed source the sidebar builds a row from carries the run
// manifest's creation time. The terminal listing's own created time is not the
// order key: it can arrive later and differs from the manifest.
func TestAgentCreationTimeIsExposedInEveryManagedSource(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	created := time.Date(2026, 11, 4, 3, 2, 1, 0, time.UTC)
	m := model.Manifest{
		Version: 1, ID: store.NewID(), Created: created, CWD: filepath.Join(e.home, "repo"),
		Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	team := buildTeam(m, "term-"+m.ID, model.Snapshot{}, time.Now(), "")
	if team.Created.IsZero() || !team.Created.Equal(created) {
		t.Fatalf("teamView.Created = %v, want %v", team.Created, created)
	}
	card := summarize(team)
	if card.Created.IsZero() || !card.Created.Equal(created) {
		t.Fatalf("agentCard.Created = %v, want %v", card.Created, created)
	}
	raw, err := json.Marshal(card)
	if err != nil || !json.Valid(raw) {
		t.Fatalf("agentCard JSON: %s %v", raw, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var wire time.Time
	if err := json.Unmarshal(fields["created"], &wire); err != nil || !wire.Equal(created) {
		t.Fatalf("card JSON created = %s (%v), want %v", fields["created"], err, created)
	}
	// The embedded agent state is used before the summary socket connects;
	// its created value comes from the manifest even when the terminal record
	// says something else.
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: m.Profile.Name, Engine: m.Profile.Engine})
	view := e.s.terminalView(ptyd.Info{ID: "term-" + m.ID, Created: created.Add(-time.Minute), CWD: m.CWD, Agent: meta})
	if view.Agent == nil || view.Agent.Created.IsZero() || !view.Agent.Created.Equal(created) {
		t.Fatalf("terminalAgent.Created = %+v, want %v", view.Agent, created)
	}
}

// OR-006 fallback: a run whose manifest cannot be read still has an order key,
// the terminal's own creation time, in both the terminal view and the
// unreadable run's card.
func TestAgentCreatedFallsBackToTheTerminalWhenTheManifestIsUnreadable(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	run := "20260101-000000-deadbeef"
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: run, Profile: "Codex", Engine: "codex"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: a, Command: []string{"/bin/cat"}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	if term.Created.IsZero() {
		t.Fatal("the terminal has no creation time")
	}

	var view terminalView
	e.api(http.MethodGet, "/api/terminals/"+term.ID, nil, &view)
	if view.Agent == nil || !view.Agent.Created.Equal(term.Created) {
		t.Fatalf("terminal view agent = %+v, want created %v", view.Agent, term.Created)
	}
	var cards []agentCard
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, &cards)
	if len(cards) != 1 || cards[0].Run != run || !cards[0].Created.Equal(term.Created) {
		t.Fatalf("cards = %+v, want the unreadable run created %v", cards, term.Created)
	}
}
