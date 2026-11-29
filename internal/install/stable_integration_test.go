package install_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/install"
)

// The reported failure: an Agent's observer hook names a versioned loomd. An
// upgrade installs v2 and v3 and prunes v1; the Agent is long-lived and keeps
// running, but its hook command must still work and record events.jsonl.
//
// The Agent itself never executes loomd, so pruning has no reason to keep v1:
// the observer plugin has to name the install link instead.
func TestAgentHookSurvivesUpgradeAndPrune(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	l, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	v1, err := l.Install(self, "v1")
	if err != nil {
		t.Fatal(err)
	}
	// The fake CLI is the long-lived Agent process: it runs next to the
	// observer plugin and holds nothing of the version directory.
	cli := filepath.Join(t.TempDir(), "fake-cli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexec sleep 30\n"), 0755); err != nil {
		t.Fatal(err)
	}
	agent := exec.Command(cli)
	if err := agent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agent.Process.Kill(); _ = agent.Wait() })

	m := model.Manifest{
		ID: "hook-agent", CWD: t.TempDir(), RootSessionID: "11111111-2222-3333-4444-555555555555",
		LaunchID: store.UUID(), Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	runDir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(v1, "argo")
	if _, err := providers.LaunchArgs(m, exe); err != nil {
		t.Fatal(err)
	}
	var plugin struct {
		Hooks map[string]any `json:"hooks"`
	}
	b, err := os.ReadFile(filepath.Join(runDir, "observer", "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &plugin); err != nil {
		t.Fatal(err)
	}
	command := plugin.Hooks["Stop"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"].(string)
	if want := "'" + l.Link + "' hook"; command != want {
		t.Fatalf("observer hook command %q, want %q", command, want)
	}
	events := filepath.Join(runDir, "events.jsonl")
	env := append(os.Environ(), "LOOM_RUN_ID="+m.ID, "LOOM_TEST_HOOK_DEST="+events)
	fire := func() {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"Stop","session_id":"11111111-2222-3333-4444-555555555555"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("agent hook after upgrade: %v\n%s", err, out)
		}
	}
	fire()
	if _, err := l.Install(self, "v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Install(self, "v3"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v1); !os.IsNotExist(err) {
		t.Fatalf("v1 was not pruned: %v", err)
	}
	fire()
	got, err := os.ReadFile(events)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(strings.TrimSpace(string(got)), "\n") + 1; lines != 2 {
		t.Fatalf("events.jsonl has %d events after the upgrade, want 2:\n%s", lines, got)
	}
}
