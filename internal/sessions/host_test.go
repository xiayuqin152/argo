package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
)

func TestExternalHostLabelsAreOptionalAndCached(t *testing.T) {
	ix, home, _ := newIndex(t)
	fixture := t.TempDir()
	argsFile := filepath.Join(fixture, "tmux-args")
	writeFile(t, filepath.Join(fixture, "tmux"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+argsFile+"'\nprintf 'review.2.1\\n'\n")
	if err := os.Chmod(filepath.Join(fixture, "tmux"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fixture)
	oldEnv := processEnv
	defer func() { processEnv = oldEnv }()
	envs := map[int]map[string]string{
		101: {"ORCA_TERMINAL_HANDLE": "private-handle"},
		102: {"TMUX": "/private/socket,123,4", "TMUX_PANE": "%9", "ORCA_TERMINAL_HANDLE": "inherited"},
		103: {"STY": "123.review"},
		104: {"ORCA_TERMINAL_HANDLE": "inherited"},
		105: {"TERM_PROGRAM": "unknown-terminal"},
		107: {"ZELLIJ": "0"},
	}
	reads := map[int]int{}
	processEnv = func(pid int, start string, keys ...string) (map[string]string, bool) {
		if start != fmt.Sprintf("s%d", pid) {
			t.Fatalf("identity missing: %d %s", pid, start)
		}
		if slices.Contains(keys, "PATH") {
			t.Fatal("unneeded environment key")
		}
		reads[pid]++
		return envs[pid], true
	}
	procs := []procid.Info{
		{PID: 90, PPID: 1, Name: "tmux: server", Start: "s90"},
		{PID: 91, PPID: 1, Name: "screen", Start: "s91"},
		{PID: 92, PPID: 1, Name: "zellij", Start: "s92"},
		{PID: 94, PPID: 90, Name: "bash", Argv: []string{"-bash"}, Start: "s94"},
		{PID: 93, PPID: 1, Name: "bash", Argv: []string{"bash", "-c", "claude -p work"}, Start: "s93"},
	}
	want := map[int]string{101: "Orca 终端", 102: "tmux:review.2.1", 103: "screen:123.review", 104: "脚本", 105: "其他终端", 106: "tmux", 107: "其他终端复用器", 108: "screen", 109: "其他终端复用器", 110: "脚本"}
	for pid := 101; pid <= 110; pid++ {
		parent := 1
		switch pid {
		case 106:
			parent = 94
		case 108:
			parent = 91
		case 109:
			parent = 92
		case 110:
			parent = 93
		}
		argv := []string{"claude"}
		if pid == 104 {
			argv = append(argv, "-p", "work")
		}
		procs = append(procs, procid.Info{PID: pid, PPID: parent, Name: "claude", Argv: argv, Start: fmt.Sprintf("s%d", pid)})
		register(t, filepath.Join(home, ".claude"), pid, map[string]any{"sessionId": fmt.Sprintf("host-%d", pid), "procStart": fmt.Sprintf("s%d", pid)})
	}
	table := fakeProcesses(t, procs...)
	src := NewLive(ix)
	for i := 0; i < 3; i++ {
		rep, err := src.External(context.Background(), nil, time.Now())
		if err != nil || len(rep.Sessions) != len(want) {
			t.Fatal(rep, err)
		}
		for _, row := range rep.Sessions {
			if row.Host != want[row.PID] {
				t.Errorf("pid %d: host %q want %q", row.PID, row.Host, want[row.PID])
			}
		}
	}
	for pid, n := range reads {
		if n != 1 {
			t.Errorf("quiet process %d reread environment %d times", pid, n)
		}
	}
	args, err := os.ReadFile(argsFile)
	if err != nil || string(args) != "-S\n/private/socket\ndisplay-message\n-p\n-t\n%9\n#{session_name}:#{window_index}.#{pane_index}\n" {
		t.Fatalf("not a read-only tmux query: %q %v", args, err)
	}
	// A new incarnation cannot inherit the cached label.
	p := table[101]
	p.Start = "reused"
	table[101] = p
	register(t, filepath.Join(home, ".claude"), 101, map[string]any{"sessionId": "host-101-new", "procStart": "reused"})
	processEnv = func(int, string, ...string) (map[string]string, bool) { return nil, false }
	for i := 0; i < procRotation; i++ {
		rep, err := src.External(context.Background(), nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if r := byID(rep)["host-101-new"]; r.Live && r.Host == "其他终端" {
			return
		}
	}
	t.Fatal("reused pid retained host identity")
}

func TestExternalUnboundCountsOnlyInteractiveInvocations(t *testing.T) {
	ix, _, _ := newIndex(t)
	old := bindSession
	bindSession = func(string, []providers.ForegroundProcess) (providers.ManualSession, bool) {
		return providers.ManualSession{}, false
	}
	defer func() { bindSession = old }()
	var procs []procid.Info
	modes := [][]string{
		{"--managed-daemon", "--listen", "127.0.0.1:0"}, {"--listen=stdio"}, {"exec", "work"}, {"app-server"}, {"mcp"}, {"mcp-server"},
		{"-c", "model=fixture", "exec", "work"}, {"--print=work"}, {"--version"}, {"--help"},
	}
	for i, args := range modes {
		procs = append(procs, procid.Info{PID: 100 + i, PPID: 1, Name: "codex", Argv: append([]string{"codex"}, args...), TPGID: 100 + i, Start: fmt.Sprint(i)})
	}
	procs = append(procs,
		procid.Info{PID: 180, PPID: 1, Name: "node", Argv: []string{"node", "/fixture/codex.js", "exec", "work"}, TPGID: 180, Start: "180"},
		procid.Info{PID: 181, PPID: 1, Name: "bash", Argv: []string{"bash", "/fixture/claude", "--print", "work"}, TPGID: 181, Start: "181"},
		procid.Info{PID: 183, PPID: 1, Name: "claude", Argv: []string{"claude", "-c", "--print", "work"}, TPGID: 183, Start: "183"},
		procid.Info{PID: 182, PPID: 1, Name: "node", Argv: []string{"node", "--require", "/fixture/codex.js", "/fixture/codex.js", "mcp-server"}, TPGID: 182, Start: "182"},
	)
	procs = append(procs,
		procid.Info{PID: 200, PPID: 1, Name: "codex", Argv: []string{"codex", "-c", "model=fixture"}, TPGID: 200, Start: "200"},
		procid.Info{PID: 203, PPID: 1, Name: "codex", Argv: []string{"codex", "-p", "fixture"}, TPGID: 203, Start: "203"},
		procid.Info{PID: 204, PPID: 1, Name: "codex", Argv: []string{"codex", "--", "exec"}, TPGID: 204, Start: "204"},
		procid.Info{PID: 201, PPID: 1, Name: "codex", Argv: []string{"codex"}, Start: "201"}, // no terminal: script/service
		procid.Info{PID: 202, PPID: 1, Name: "claude", Argv: []string{"claude", "--model", "exec", "please review mcp"}, TPGID: 202, Start: "202"},
	)
	fakeProcesses(t, procs...)
	rep, err := NewLive(ix).External(context.Background(), nil, time.Now())
	if err != nil || len(rep.Sessions) != 0 || rep.Unbound["codex"] != 3 || rep.Unbound["claude"] != 1 {
		t.Fatal(rep, err)
	}
}

func TestHostWithoutTmuxExecutableKeepsNumericIdentity(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if got := tmuxHost(context.Background(), "/private/socket,9,4", "%12"); got != "tmux:4.%12" {
		t.Fatal(got)
	}
	if got := hostText("review\n\x1b[0m"); strings.ContainsAny(got, "\n\x1b") {
		t.Fatal(got)
	}
}

func TestExternalTmuxOwnerStopsAtPane(t *testing.T) {
	ix, home, _ := newIndex(t)
	// Both servers use pane %0. Neither CLI belongs to the outer job.
	t.Setenv("PATH", t.TempDir())
	old := processEnv
	t.Cleanup(func() { processEnv = old })
	processEnv = func(pid int, _ string, _ ...string) (map[string]string, bool) {
		return map[string]string{"TMUX": fmt.Sprintf("/fixture/%d,1,0", pid), "TMUX_PANE": "%0"}, true
	}
	procs := fakeProcesses(t,
		procid.Info{PID: 10, PPID: 1, Name: "argo", Argv: []string{"argo", "ptyd"}},
		procid.Info{PID: 11, PPID: 10, Name: "bash", Session: 11},
		procid.Info{PID: 12, PPID: 11, Name: "tmux: server"},
		procid.Info{PID: 13, PPID: 12, Name: "claude", Session: 13, PGID: 13, TPGID: 13, Start: "s13"},
		procid.Info{PID: 21, PPID: 1, Name: "argo", Argv: []string{"argo", "_agent"}},
		procid.Info{PID: 22, PPID: 21, Name: "tmux: server"},
		procid.Info{PID: 23, PPID: 22, Name: "claude", Session: 23, PGID: 23, TPGID: 23, Start: "s23"},
	)
	config := filepath.Join(home, ".claude")
	register(t, config, 13, map[string]any{"sessionId": sidBusy, "procStart": "s13"})
	register(t, config, 23, map[string]any{"sessionId": sidIdle, "procStart": "s23", "status": "idle"})
	src := NewLive(ix)
	defer src.Close()
	rep, err := src.External(t.Context(), nil, time.Now())
	rows := byID(rep)
	if err != nil || rows[sidBusy].Status != "busy" || rows[sidIdle].Status != "idle" {
		t.Errorf("lost independent pane states: %+v, %v", rows, err)
	}
	for id, pid := range map[string]int{sidBusy: 13, sidIdle: 23} {
		if owner, ok := ix.SessionOwner("claude", id, nil); !ok || owner.PID != pid || owner.Where != providers.OwnerExternal || owner.Shell != 0 {
			t.Errorf("pane %d inherited outer owner: %+v", pid, owner)
		}
	}
	delete(procs, 13)
	rep, err = src.External(t.Context(), nil, time.Now())
	rows = byID(rep)
	if err != nil || rows[sidBusy].EndedAt.IsZero() || !rows[sidIdle].Live || rows[sidBusy].Host != "tmux:0.%0" || rows[sidBusy].Host != rows[sidIdle].Host {
		t.Errorf("exit crossed pane identities: %+v, %v", rows, err)
	}
	if _, ok := ix.SessionOwner("claude", sidBusy, nil); ok {
		t.Error("exited pane still owns its session")
	}
}
