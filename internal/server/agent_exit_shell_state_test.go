package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestOtherAgentStateIgnoresShellAfterExit(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, reason string
		code         int
		exited       bool
		metadata     string
	}{
		{name: "released normal exit", exited: true, reason: model.EndExit, metadata: "ended"},
		{name: "released failed exit", exited: true, reason: model.EndExit, code: 7, metadata: "ended"},
		{name: "released signal exit", exited: true, reason: model.EndSignal(2), code: 130, metadata: "ended"},
		{name: "live current Agent", metadata: "matching"},
		{name: "live terminal belongs to another Agent", metadata: "other"},
		{name: "released metadata before runtime refresh", metadata: "ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: time.Hour})
			root, _ := e.repos()
			ws := e.workspace(root)
			m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, CWD: root, LaunchID: store.UUID(), Profile: model.Profile{Name: "Other fixture", Engine: "other", Command: "fake-cli"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			metaRun := m.ID
			if tc.metadata == "other" {
				metaRun = "another-run"
			}
			raw, _ := json.Marshal(agentMeta{Run: metaRun, Profile: m.Profile.Name, Engine: m.Profile.Engine})
			spec := ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/sh", "-c", "printf 'STATE-PTY-READY\\n'; exec /bin/sh"}, Cols: 80, Rows: 24}
			if tc.metadata == "ended" {
				spec.EndedAgent = raw
			} else {
				spec.Agent = raw
			}
			info, err := e.s.PTY.Create(spec)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { e.s.PTY.Kill(info.ID) })
			now := time.Now().UTC()
			rt := model.Runtime{LaunchID: m.LaunchID, PID: info.PID, ProcessStart: providers.ProcessStart(info.PID), Started: now.Add(-time.Minute)}
			if tc.exited {
				rt.Exited, rt.ExitCode, rt.EndReason = &now, &tc.code, tc.reason
			}
			if err := store.Write(m.ID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
			waitScreen(t, e, info.ID, "STATE-PTY-READY")
			snap := (&providers.Loader{}).Load(m)
			if snap.ProcessExited != tc.exited {
				t.Fatalf("fixture process-exit fact: got %v, want %v", snap.ProcessExited, tc.exited)
			}
			final := state.Of(snap, time.Time{}, time.Now())
			assertState := func(phase string, want state.State) {
				t.Helper()
				v, err := e.s.agents.team(m.ID, info.ID)
				if err != nil || v.State != want || v.processExited != tc.exited {
					t.Errorf("%s: state=%s processExited=%v, want state=%s processExited=%v; %v", phase, v.State, v.processExited, want, tc.exited, err)
				}
			}
			want := final.State
			if tc.metadata == "matching" {
				want = state.Working
			}
			assertState("new shell output", want)
			// Establish the ordinary terminal stream reader before emitting the
			// status. The old run must ignore the shell's strongest waiting signal.
			e.s.terminalSignals(info.ID, "", false)
			e.api(http.MethodPost, "/api/terminals/"+info.ID+"/input", map[string]any{"data": "printf '\\033]7501;state=blocked:app=fixture\\033\\\\'; printf 'STATE-OSC-SEEN\\n'\n"}, nil)
			waitScreen(t, e, info.ID, "STATE-OSC-SEEN")
			for deadline := time.Now().Add(3 * time.Second); ; {
				if seen := e.s.terminalSignals(info.ID, "", false); seen.status.State == "blocked" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("fixture OSC status was not observed")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if tc.metadata == "matching" {
				want = state.Waiting
			}
			assertState("shell blocked status", want)
		})
	}
}
