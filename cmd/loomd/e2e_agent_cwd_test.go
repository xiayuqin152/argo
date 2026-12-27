package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// TestAgentCwdChangedDrivesSummaryAndDetails checks the full path of v1.26 #9
// against a real daemon: a fake Claude CLI in context A receives a
// CwdChanged hook for a directory in context B, and the card, team and member
// views report B while the terminal keeps its own identity and context.
func TestAgentCwdChangedDrivesSummaryAndDetails(t *testing.T) {
	e := newE2E(t)
	put := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	hookIn := filepath.Join(e.base, "hook.in")
	hookOut := filepath.Join(e.base, "hook.out")
	hookDone := filepath.Join(e.base, "hook.done")
	put(filepath.Join(e.base, "bin", "fakecc"), e.fakeCLI(`#!/bin/sh
echo "fake run=$LOOM_RUN_ID"
while [ ! -f `+shellQuote(hookIn)+` ]; do
  sleep 0.05
done
"$LOOMD" hook < `+shellQuote(hookIn)+` > `+shellQuote(hookOut)+` 2>&1
rc=$?
printf '%d\n' "$rc" > `+shellQuote(hookDone+".tmp")+` && mv `+shellQuote(hookDone+".tmp")+` `+shellQuote(hookDone)+`
exec sleep 60
`), 0755)
	put(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake","engine":"claude","command":"fakecc"}]}`, 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)

	a := filepath.Join(e.base, "home", "a")
	b := filepath.Join(e.base, "home", "b")
	for _, p := range []string{a, b} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("cwd", []string{a, b}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": a, "profile": "Fake", "context": "root:" + a}, &tm); c != http.StatusOK || tm.Agent == nil {
		t.Fatalf("agent: %d %+v", c, tm)
	}
	run := tm.Agent.Run
	manifestFile := filepath.Join(e.base, "state", "loom", "sessions", run, "manifest.json")
	runtimeFile := filepath.Join(e.base, "state", "loom", "sessions", run, "runtime.json")
	var m model.Manifest
	deadline := time.Now().Add(10 * time.Second)
	for {
		bts, err := os.ReadFile(manifestFile)
		_, rtErr := os.Stat(runtimeFile)
		if err == nil && json.Unmarshal(bts, &m) == nil && m.RootSessionID != "" && m.LaunchID != "" && rtErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manifest/runtime: %s %v (rtErr=%v)", bts, err, rtErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if m.CWD != a {
		t.Fatalf("manifest cwd = %q", m.CWD)
	}

	moved := filepath.Join(b, "sub")
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "CwdChanged", "session_id": m.RootSessionID, "old_cwd": a, "new_cwd": moved})
	// Calling `argo hook` from outside the live `_agent` wrapper tree must be rejected.
	spoofCmd := exec.Command(e.bin, "hook")
	spoofCmd.Env = append(append([]string(nil), e.env...), "LOOM_RUN_ID="+run, "LOOM_LAUNCH_ID="+m.LaunchID)
	spoofCmd.Stdin = strings.NewReader(string(payload))
	if out, err := spoofCmd.CombinedOutput(); err == nil {
		t.Fatalf("external non-_agent hook caller succeeded unexpectedly: %s", out)
	}
	// Trigger fakecc (inside `_agent`) to emit the real CwdChanged hook.
	if err := os.WriteFile(hookIn+".tmp", payload, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(hookIn+".tmp", hookIn); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		if rcBytes, err := os.ReadFile(hookDone); err == nil {
			if strings.TrimSpace(string(rcBytes)) != "0" {
				outBytes, _ := os.ReadFile(hookOut)
				t.Fatalf("in-tree hook failed rc=%s: %s", strings.TrimSpace(string(rcBytes)), outBytes)
			}
			break
		}
		if time.Now().After(deadline) {
			outBytes, _ := os.ReadFile(hookOut)
			t.Fatalf("timed out waiting for fakecc hook execution: %s", outBytes)
		}
		time.Sleep(50 * time.Millisecond)
	}

	type card struct {
		Run   string `json:"run"`
		CWD   string `json:"cwd"`
		Agent string `json:"terminal"`
	}
	var got card
	deadline = time.Now().Add(10 * time.Second)
	for {
		var list []card
		e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &list)
		for _, c := range list {
			if c.Run == run {
				got = c
			}
		}
		if got.CWD == moved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("card never followed cwd: %+v", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got.Agent != tm.ID {
		t.Fatalf("summary terminal = %q, want %q", got.Agent, tm.ID)
	}
	var team struct {
		CWD     string `json:"cwd"`
		Members []struct {
			ID  string `json:"id"`
			CWD string `json:"cwd"`
		} `json:"members"`
	}
	if c := e.api(http.MethodGet, "/api/agents/"+run, nil, &team); c != http.StatusOK || team.CWD != moved {
		t.Fatalf("team: %d %+v", c, team)
	}
	var member struct {
		CWD string `json:"cwd"`
	}
	if c := e.api(http.MethodGet, "/api/agents/"+run+"/members/"+m.RootSessionID, nil, &member); c != http.StatusOK || member.CWD != moved {
		t.Fatalf("member: %d %+v", c, member)
	}
	// The terminal itself keeps its launch cwd and context; only the agent's
	// effective cwd follows the hook.
	var info struct {
		CWD     string `json:"cwd"`
		Context string `json:"context"`
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+tm.ID, nil, &info); c != http.StatusOK || info.CWD != a || info.Context != "root:"+a {
		t.Fatalf("terminal identity changed: %d %+v", c, info)
	}
}
