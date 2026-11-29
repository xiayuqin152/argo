package server

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/debate"
)

// Each helper is a new reader process with its own procid clock state. It only
// observes the fixture CLI started by the parent, never executes an agent.
func TestTerminalIdentityReader(t *testing.T) {
	file := os.Getenv("LOOM_IDENTITY_RECEIPT")
	if file == "" {
		t.Skip("subprocess reader")
	}
	shell, err := strconv.Atoi(os.Getenv("LOOM_IDENTITY_SHELL"))
	if err != nil {
		t.Fatal(err)
	}
	s, ok := providers.DetectManualSession(os.Getenv("LOOM_IDENTITY_ENGINE"), providers.ForegroundProcesses(shell))
	if !ok {
		t.Fatal("fixture CLI has no native session")
	}
	b, err := json.Marshal(s.Identity())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalOriginSurvivesReaderRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnvWith(t, Timing{QueueEvery: time.Hour})
			root, _ := e.repos()
			term, _ := wakeTerminal(t, e, e.workspace(root), root, engine)
			origin := wakeOrigin(t, e, term.ID)
			info, err := e.s.PTY.Get(term.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.wakes.add(term.ID, origin, "after restart", "wake", time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(e.home, "review-debates.json")
			store, err := debate.OpenAt(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			d, err := store.Create(debate.Debate{WS: term.WS, Status: debate.StatusRunning, Config: debate.DefaultConfig(), Author: debate.Side{Terminal: term.ID, Origin: origin}})
			store.Close()
			if err != nil {
				t.Fatal(err)
			}
			for reader := 0; reader < 3; reader++ {
				file := filepath.Join(t.TempDir(), "identity.json")
				cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalIdentityReader$", "-test.count=1")
				cmd.Env = append(os.Environ(), "LOOM_IDENTITY_RECEIPT="+file, "LOOM_IDENTITY_ENGINE="+engine, "LOOM_IDENTITY_SHELL="+strconv.Itoa(info.PID))
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("reader %d: %v\n%s", reader, err, out)
				}
				b, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var current terminalAgentIdentity
				if err := json.Unmarshal(b, &current); err != nil {
					t.Fatal(err)
				}
				t.Logf("reader %d: %s", reader, b)
				if !origin.Matches(current) {
					t.Errorf("same live CLI changed identity: stored=%+v current=%+v", origin, current)
				}
				wakes, err := openTerminalWakes(e.s)
				if err != nil {
					t.Fatal(err)
				}
				items := wakes.list(term.ID)
				wakes.untext()
				if len(items) != 1 {
					t.Fatalf("persisted wake count: %d", len(items))
				}
				if !items[0].Origin.Matches(current) {
					t.Errorf("persisted wake lost its live origin: %+v", items)
				}
				reopened, err := debate.OpenAt(path, nil)
				if err != nil {
					t.Fatal(err)
				}
				got, ok := reopened.Get(d.ID)
				reopened.Close()
				if !ok || !got.Author.Origin.Matches(current) {
					t.Errorf("persisted debate lost its live origin: %+v", got.Author.Origin)
				}
				for _, change := range []struct {
					name string
					edit func(*terminalAgentIdentity)
				}{
					{"pid", func(i *terminalAgentIdentity) { i.PID++ }},
					{"pid-reuse", func(i *terminalAgentIdentity) { i.Start += "1" }},
					{"reboot", func(i *terminalAgentIdentity) { i.Started = i.Started.Add(time.Hour) }},
					{"session", func(i *terminalAgentIdentity) { i.Session = "replacement" }},
				} {
					other := current
					change.edit(&other)
					if origin.Matches(other) || items[0].Origin.Matches(other) || got.Author.Origin.Matches(other) {
						t.Errorf("%s changed identity was accepted", change.name)
					}
				}
			}
		})
	}
}
