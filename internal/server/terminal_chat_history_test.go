package server

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestReleasedChatBelongsToOneLaunch(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			s, _, id, m, _ := savedLaunchFixture(t, engine)
			s.agents = newAgentHub(s)
			t.Cleanup(s.agents.close)
			meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: engine})
			shell := ptyd.Info{ID: "shell", Alive: true, EndedAgent: meta}
			// The observed transcript can differ from the launch manifest.
			final := filepath.Join(t.TempDir(), strings.TrimPrefix(m.Transcript, m.NativeHome))
			write(t, final, "{}\n")
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: id, Transcript: final}); err != nil {
				t.Fatal(err)
			}
			exit := func(launch string, code int) {
				t.Helper()
				at := time.Now()
				if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: launch, Exited: &at, ExitCode: &code}); err != nil {
					t.Fatal(err)
				}
			}
			exit(m.LaunchID, 7)
			for _, launch := range []string{m.LaunchID, ""} {
				info := shell
				info.EndedAgent, _ = json.Marshal(agentMeta{Run: m.ID, Launch: launch, Engine: engine})
				origin, path, lc, run := s.previousChatSource(info, "")
				if run != m.ID || origin.Run != run || origin.Session != id || path != final ||
					!lc.Exited || !lc.Released || lc.ExitCode == nil || *lc.ExitCode != 7 {
					t.Fatalf("lost released history for launch %q: %+v %q %+v %q", launch, origin, path, lc, run)
				}
			}
			m.LaunchID = "next"
			if err := s.agents.withManifest(m.ID, func() error { return store.Write(m.ID, "manifest.json", m) }); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: id, Transcript: m.Transcript}); err != nil {
				t.Fatal(err)
			}
			for _, launch := range []string{m.LaunchID, ""} {
				exit(launch, 42)
				origin, path, lc, run := s.previousChatSource(shell, "")
				if origin.Valid() || path != "" || run != "" || lc.ExitCode != nil || !lc.Exited || !lc.Released {
					t.Fatalf("old shell used the replacement launch (runtime launch %q): %+v %q %+v %q", launch, origin, path, lc, run)
				}
			}
		})
	}
}

func TestManualChatAfterManagedRelease(t *testing.T) {
	s, _, id, m, _ := savedLaunchFixture(t, "codex")
	s.agents = newAgentHub(s)
	t.Cleanup(s.agents.close)
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: m.Profile.Engine})
	info := ptyd.Info{ID: "shell", Alive: true, EndedAgent: meta}
	end, code := time.Now(), 7
	if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &end, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/cat")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			in.Close()
			cmd.Wait()
		}
	})
	ms := providers.ManualSession{Engine: m.Profile.Engine, ID: id, PID: cmd.Process.Pid, ProcessStart: providers.ProcessStart(cmd.Process.Pid),
		Transcript: filepath.Join(t.TempDir(), "sessions", filepath.Base(m.Transcript))}
	write(t, ms.Transcript, "{}\n")
	s.terminalObservations.noteManualSession(info, ms.Engine, ms.PID, ms.ProcessStart, ms)
	s.terminalObservations.clearManualSession(info.ID, time.Now())
	if origin, path, lc, run := s.previousChatSource(info, ""); origin.Valid() || path != "" || !lc.Alive || lc.Exited || run != "" {
		t.Errorf("foreground gap revived the released run: %+v %q %+v %q", origin, path, lc, run)
	}
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	origin, path, lc, run := s.previousChatSource(info, "")
	if !origin.Matches(ms.Identity()) || path != ms.Transcript || lc.Alive || !lc.Exited || !lc.Released || lc.ExitCode != nil || run != "" {
		t.Fatalf("manual history inherited the managed release: %+v %q %+v %q", origin, path, lc, run)
	}
	// A newer release in the PTY metadata wins even if the attach notification
	// hasn't reached the observer yet.
	replacement := m
	replacement.ID, replacement.LaunchID = store.NewID(), "later"
	if err := store.Create(replacement); err != nil {
		t.Fatal(err)
	}
	later := info
	later.EndedAgent, _ = json.Marshal(agentMeta{Run: replacement.ID, Launch: replacement.LaunchID, Engine: ms.Engine})
	if _, path, _, run := s.previousChatSource(later, ""); run != replacement.ID || path != replacement.Transcript {
		t.Errorf("manual observation crossed a new release: %q %q", path, run)
	}
	plain := info
	plain.EndedAgent = nil
	s.terminalObservations.noteManualSession(plain, ms.Engine, ms.PID, ms.ProcessStart, ms)
	if _, path, _, run := s.previousChatSource(later, ""); run != replacement.ID || path != replacement.Transcript {
		t.Errorf("manual observation crossed the first managed release: %q %q", path, run)
	}
	// A new in-place attach retires even a probe that finishes late.
	before := time.Now()
	s.terminalObservations.startManagedSession(info.ID)
	s.terminalObservations.noteManualSessionAt(info, ms.Engine, ms.PID, ms.ProcessStart, ms, before)
	// A stale unmanaged answer request can still probe a managed PTY.
	managed := info
	managed.Agent, managed.EndedAgent = meta, nil
	s.terminalObservations.noteManualSession(managed, ms.Engine, ms.PID, ms.ProcessStart, ms)
	if _, path, lc, run := s.previousChatSource(info, ""); path != m.Transcript || run != m.ID || lc.ExitCode == nil || *lc.ExitCode != code {
		t.Fatalf("stale manual history after reattachment: %q %+v %q", path, lc, run)
	}
	// An exited PTY keeps the manual transcript and the shell's own status.
	s.terminalObservations.noteManualSession(info, ms.Engine, ms.PID, ms.ProcessStart, ms)
	info.Alive, info.ExitCode = false, new(int)
	s.terminalObservations.keep(map[string]bool{info.ID: false})
	if _, path, lc, run := s.previousChatSource(info, ""); path != ms.Transcript || run != "" || !lc.Exited || lc.ExitCode == nil || *lc.ExitCode != 0 {
		t.Fatalf("lost manual history after PTY exit: %q %+v %q", path, lc, run)
	}
}
