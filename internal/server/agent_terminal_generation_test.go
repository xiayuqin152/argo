package server

import (
	"encoding/json"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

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
