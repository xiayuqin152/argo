package server

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestAgentExitTracksLaunch(t *testing.T) {
	s, m, term := managedInputFixture(t)
	term.Alive = false
	observe := func(info ptyd.Info, current bool) {
		t.Helper()
		_, listed := s.activeAgentsFromTerminals(t.Context(), []ptyd.Info{info})[m.ID]
		if listed != current {
			t.Errorf("exit %s listed=%v, want %v", info.ID, listed, current)
		}
	}
	old := term
	observe(term, true)
	m.LaunchID = store.NewID()
	if err := s.WithManifest(m.ID, func() error { return store.Write(m.ID, "manifest.json", m) }); err != nil {
		t.Fatal(err)
	}
	observe(old, false)
	history, _ := json.Marshal(agentMeta{Run: m.ID})
	observe(ptyd.Info{ID: "shell", Alive: true, WS: term.WS, EndedAgent: history}, false)
	term.Agent, _ = json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID})
	observe(term, true)
	s.agents.forget(nil)
	observe(term, true)
	b, err := os.ReadFile(runFile(m.ID, "events.jsonl"))
	if err != nil || bytes.Count(b, []byte(`"loom:interrupted"`)) != 2 {
		t.Fatalf("want one interruption per launch, got %s, %v", b, err)
	}
}

func TestAgentObservationsRejectStaleLaunch(t *testing.T) {
	s, term, _ := orderedCardFixture(t)
	e := s.agents.runs["r"]
	e.manifest.LaunchID = "L2"
	term.Agent = []byte(`{"run":"r","launch":"L1"}`)
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) { return []ptyd.Info{term}, 1, nil }
	if views, err := s.AgentSnapshots(t.Context()); err != nil || len(views) != 0 {
		t.Errorf("stale listing exposed replacement snapshot, views=%d err=%v", len(views), err)
	}
	if _, _, err := s.agents.teamWithInfo("r", term.ID, &term, 1, false); err != errNoAgent {
		t.Errorf("stale listing exposed replacement card, err=%v", err)
	}
	if notice, ok := s.AgentNotice("r"); !ok || notice.Terminal != "" || notice.WS != "ws" {
		t.Error("notice used the previous terminal for a replacement launch")
	}
	if _, _, _, _, ok := s.AgentSummary("r"); ok {
		t.Error("checkpoint summarized a replacement through the previous terminal")
	}
	term.Agent = []byte(`{"run":"r","launch":"L2"}`)
	if notice, ok := s.AgentNotice("r"); !ok || notice.Terminal != term.ID {
		t.Error("notice lost the current terminal")
	}
}

func TestAgentLegacyExitHistory(t *testing.T) {
	s, term, _ := orderedCardFixture(t)
	e := s.agents.runs["r"]
	e.manifest.LaunchID = "current"
	e.marks.ExitMarked = true // old marks and terminal metadata predate launch IDs
	term.Alive = false
	if _, ok := s.activeAgentsFromTerminals(t.Context(), []ptyd.Info{term})["r"]; !ok || e.marks.ExitLaunch != "" {
		t.Error("legacy exit should remain readable without marking a new launch")
	}
}

func TestAgentTargetsUseTheLatestTerminalBeforeRecordingExit(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, released := range []bool{false, true} {
		name := "restarted-agent"
		if released {
			name = "latest-launch-released-to-shell"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnvWith(t, Timing{PollEvery: time.Hour, QueueEvery: time.Hour})
			m := model.Manifest{ID: store.NewID(), LaunchID: "current", Profile: model.Profile{Engine: "other"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			oldMeta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: "previous", Engine: "other"})
			old, err := e.s.PTY.Create(ptyd.CreateSpec{CWD: e.home, Command: []string{"/bin/true"}, Agent: oldMeta})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "previous terminal exit", func() bool {
				info, err := e.s.PTY.Get(old.ID)
				return err == nil && !info.Alive
			})
			newMeta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: "other"})
			spec := ptyd.CreateSpec{CWD: e.home, Command: []string{"/bin/cat"}, Agent: newMeta}
			if released {
				spec.Agent, spec.EndedAgent = nil, newMeta
			}
			current, err := e.s.PTY.Create(spec)
			if err != nil {
				t.Fatal(err)
			}
			targets, err := e.s.agentTerminals()
			if err != nil {
				t.Fatal(err)
			}
			if target, exists := targets[m.ID]; released && exists || !released && (!exists || target.ID != current.ID) {
				t.Errorf("latest terminal target = %+v, exists=%v, released=%v", target, exists, released)
			}
			entry, err := e.s.agents.entry(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			entry.mu.Lock()
			marked := entry.marks.ExitMarked
			entry.mu.Unlock()
			if marked {
				t.Fatal("the previous terminal's exit marked the current launch interrupted")
			}
		})
	}
}
