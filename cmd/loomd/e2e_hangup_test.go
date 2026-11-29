package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// When ptyd dies hard (kill -9, OOM) the kernel hangs up the PTY's session
// leader, the `_agent` wrapper. It must pass that on: an agent that never exits
// by itself has to end with its terminal, and its exit is recorded.
func TestAgentEndsWhenItsPTYDDies(t *testing.T) {
	e := newE2E(t)
	pidFile := filepath.Join(e.base, "home", "cli.pid")
	os.MkdirAll(filepath.Join(e.base, "bin"), 0755)
	os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte("#!/bin/sh\necho $$ > "+pidFile+"\nexec sleep 600\n"), 0755)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("hup", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	os.MkdirAll(filepath.Join(e.base, "config", "loom"), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake","engine":"claude","command":"fakecc"}]}`), 0600)
	var agent term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake"}, &agent); c != http.StatusOK || agent.Agent == nil {
		t.Fatalf("agent: %d %+v", c, agent)
	}
	runtimeFile := filepath.Join(e.base, "state", "loom", "sessions", agent.Agent.Run, "runtime.json")
	var wrapper, cli int
	for deadline := time.Now().Add(10 * time.Second); wrapper == 0 || cli == 0; time.Sleep(50 * time.Millisecond) {
		var rt model.Runtime
		if b, err := os.ReadFile(runtimeFile); err == nil && json.Unmarshal(b, &rt) == nil {
			wrapper = rt.PID
		}
		if b, err := os.ReadFile(pidFile); err == nil {
			cli, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent did not start: wrapper %d cli %d", wrapper, cli)
		}
	}
	t.Cleanup(func() { syscall.Kill(cli, syscall.SIGKILL); syscall.Kill(wrapper, syscall.SIGKILL) })

	ptyd := e.ptydPID()
	if ptyd <= 0 {
		t.Fatal("no ptyd")
	}
	corePID, holderPIDs := e.hcDaemonPIDs()
	syscall.Kill(ptyd, syscall.SIGKILL)
	if corePID > 0 {
		syscall.Kill(corePID, syscall.SIGKILL)
	}
	for _, hp := range holderPIDs {
		syscall.Kill(hp, syscall.SIGKILL)
	}
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(wrapper, 0) == nil || syscall.Kill(cli, 0) == nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after ptyd died: wrapper %d alive=%v, agent %d alive=%v", wrapper, syscall.Kill(wrapper, 0) == nil, cli, syscall.Kill(cli, 0) == nil)
		}
	}
	var rt model.Runtime
	if b, err := os.ReadFile(runtimeFile); err != nil || json.Unmarshal(b, &rt) != nil || rt.Exited == nil || rt.ExitCode == nil {
		t.Fatalf("exit not recorded: %s %v", b, err)
	}
	if *rt.ExitCode != 128+int(syscall.SIGHUP) {
		t.Fatalf("exit code %d, want %d (killed by SIGHUP)", *rt.ExitCode, 128+int(syscall.SIGHUP))
	}
	// UD-02: the wrapper saw its PTY master close, so ptyd went away.
	if rt.EndReason != model.EndPTYDRestart {
		t.Fatalf("end_reason %q, want ptyd_restart", rt.EndReason)
	}
}

// UD-02: each way an Agent ends is recorded in runtime.json and shown on its
// card: the CLI's own exit code, a crash signal, and the user closing it.
func TestAgentEndReasons(t *testing.T) {
	e := newE2E(t)
	os.MkdirAll(filepath.Join(e.base, "bin"), 0755)
	for name, script := range map[string]string{"exitcc": "exit 3", "segvcc": "kill -SEGV $$", "sleepcc": "exec sleep 600"} {
		os.WriteFile(filepath.Join(e.base, "bin", name), []byte("#!/bin/sh\n"+script+"\n"), 0755)
	}
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("ends", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	os.MkdirAll(filepath.Join(e.base, "config", "loom"), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[`+
		`{"name":"Exit","engine":"claude","command":"exitcc"},{"name":"Segv","engine":"claude","command":"segvcc"},{"name":"Sleep","engine":"claude","command":"sleepcc"}]}`), 0600)
	start := func(profile string) term {
		t.Helper()
		var agent term
		if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": profile}, &agent); c != http.StatusOK || agent.Agent == nil {
			t.Fatalf("agent %s: %d %+v", profile, c, agent)
		}
		return agent
	}
	runtimeOf := func(run string) (model.Runtime, bool) {
		var rt model.Runtime
		b, err := os.ReadFile(filepath.Join(e.base, "state", "loom", "sessions", run, "runtime.json"))
		return rt, err == nil && json.Unmarshal(b, &rt) == nil
	}
	waitReason := func(run, want string) model.Runtime {
		t.Helper()
		var rt model.Runtime
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if got, ok := runtimeOf(run); ok {
				rt = got
				if rt.EndReason == want {
					return rt
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: end_reason %q (runtime %+v), want %q", run, rt.EndReason, rt, want)
			}
		}
	}
	exit, segv, sleep := start("Exit"), start("Segv"), start("Sleep")
	if rt := waitReason(exit.Agent.Run, model.EndExit); rt.ExitCode == nil || *rt.ExitCode != 3 {
		t.Fatalf("exit code %+v", rt.ExitCode)
	}
	if rt := waitReason(segv.Agent.Run, "signal:11"); rt.ExitCode == nil || *rt.ExitCode != 128+11 {
		t.Fatalf("segv exit code %+v", rt.ExitCode)
	}
	// The exited Agents' cards say why (their tabs are still open).
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var cards []struct {
			Run       string `json:"run"`
			EndReason string `json:"endReason"`
			ExitCode  *int   `json:"exitCode"`
		}
		e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &cards)
		got := map[string]string{}
		for _, c := range cards {
			if c.ExitCode != nil {
				got[c.Run] = c.EndReason + "/" + strconv.Itoa(*c.ExitCode)
			}
		}
		if got[exit.Agent.Run] == "exit/3" && got[segv.Agent.Run] == "signal:11/139" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cards: %+v", cards)
		}
	}
	// The live one is closed by the user.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if rt, ok := runtimeOf(sleep.Agent.Run); ok && rt.PID > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sleep agent did not start")
		}
	}
	if c := e.api(http.MethodDelete, "/api/terminals/"+sleep.ID, nil, nil); c != http.StatusOK {
		t.Fatalf("close: %d", c)
	}
	waitReason(sleep.Agent.Run, model.EndUserClose)
}
