package main

// Regression tests for the Orca / herdr problems Loom must never show
// (docs/api.md v1.15, TESTPLAN 第 12 节). Each test names its OR number;
// the mutation that turns it red is listed next to it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// regressDaemon starts serve in a private HOME and returns it with a
// workspace whose single root is $HOME/proj. Agent CLI homes of the outer
// environment never leak in: CLAUDE_CONFIG_DIR and CODEX_HOME are empty.
func regressDaemon(t *testing.T) (*e2e, string, string) {
	t.Helper()
	e := newE2E(t)
	ws, proj := startRegressDaemon(t, e)
	return e, ws, proj
}

// Call after t.Parallel when a test prepares executable fixtures first.
func startRegressDaemon(t *testing.T, e *e2e) (string, string) {
	t.Helper()
	e.env = append(e.env, "CLAUDE_CONFIG_DIR=", "CODEX_HOME=", "LOOM_RUN_ID=", "LOOM_LAUNCH_ID=", "LOOM_RUN_DIR=")
	// Runs before newE2E's cleanup: also ends a ptyd that no longer owns
	// the socket (a failing OR-11 run leaves two).
	t.Cleanup(func() {
		for _, pid := range ptydProcesses(e.bin) {
			syscall.Kill(pid, syscall.SIGCONT)
			syscall.Kill(pid, syscall.SIGTERM)
			for i := 0; i < 20 && syscall.Kill(pid, 0) == nil; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if syscall.Kill(pid, 0) == nil {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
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
	if c := e.project("regress", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	return ws.ID, proj
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// treeHash hashes persistent configuration. Claude's ide directory contains
// session-scoped runtime locks (v1.22), covered by internal/ide lifecycle tests.
func treeHash(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			lines = append(lines, p+" error "+err.Error())
			return nil
		}
		if filepath.Base(dir) == ".claude" && p == filepath.Join(dir, "ide") && d.IsDir() {
			return filepath.SkipDir
		}
		info, _ := d.Info()
		line := p + " " + info.Mode().String()
		if d.Type().IsRegular() {
			b, _ := os.ReadFile(p)
			sum := sha256.Sum256(b)
			line += " " + hex.EncodeToString(sum[:])
		}
		lines = append(lines, line)
		return nil
	})
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// fakeClaude behaves like Claude Code towards Loom's observer: it reports
// SessionStart, starts and stops n subagents through `loomd hook` (the
// command the session plugin registers), then waits for a line and stops.
func fakeClaude(n int) string {
	return `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook || echo "HOOK-FAILED $1"; }
hook "{\"hook_event_name\":\"SessionStart\",\"source\":\"startup\",\"session_id\":\"$sid\"}"
i=1; while [ $i -le ` + strconv.Itoa(n) + ` ]; do
  hook "{\"hook_event_name\":\"SubagentStart\",\"session_id\":\"$sid\",\"agent_id\":\"sub$i\",\"agent_type\":\"worker\"}"
  hook "{\"hook_event_name\":\"SubagentStop\",\"session_id\":\"$sid\",\"agent_id\":\"sub$i\",\"agent_type\":\"worker\"}"
  i=$((i+1))
done
echo "FAKE-CLAUDE-READY"
read line
hook "{\"hook_event_name\":\"Stop\",\"session_id\":\"$sid\"}"
echo "FAKE-CLAUDE-BYE"
`
}

const fakeCodex = "#!/bin/sh\necho \"FAKE-CODEX-READY $#\"\nread line\necho FAKE-CODEX-BYE\n"

type teamMembers struct {
	Status  string `json:"status"`
	Members []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"members"`
}

// OR-2 (server side) and OR-3: launching, running and ending Claude- and
// Codex-engine agents never writes the user's global CLI configuration, and
// 20 SubagentStart/SubagentStop pairs neither create nor touch terminals:
// the members only appear in the run's team.
//
// Mutations: point the observer plugin directory at $HOME/.claude in
// providers.LaunchArgs (OR-3 red); drop the SubagentStart case in
// providers.readHooks (OR-2 members red).
func TestRegressOR2OR3AgentsNeverTouchGlobalConfigOrTabs(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user-hook"}]}]},"model":"opus"}`+"\n", 0600)
	writeFile(t, filepath.Join(home, ".claude.json"), `{"numStartups":3}`+"\n", 0600)
	writeFile(t, filepath.Join(home, ".codex", "config.toml"), "model = \"gpt-5\"\n[mcp_servers.x]\ncommand = \"x\"\n", 0600)
	writeFile(t, filepath.Join(e.base, "bin", "fakeclaude"), e.fakeCLI(fakeClaude(20)), 0755)
	writeFile(t, filepath.Join(e.base, "bin", "fakecodex"), fakeCodex, 0755)
	writeFile(t, filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"FakeClaude","engine":"claude","command":"fakeclaude"},{"name":"FakeCodex","engine":"codex","command":"fakecodex"}]}`, 0600)
	t.Parallel()
	ws, proj := startRegressDaemon(t, e)
	hashes := func() [3]string {
		return [3]string{treeHash(t, filepath.Join(home, ".claude")), treeHash(t, filepath.Join(home, ".claude.json")), treeHash(t, filepath.Join(home, ".codex"))}
	}
	before := hashes()

	var shell term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": proj, "command": []string{"/bin/sh"}}, &shell); c != http.StatusOK {
		t.Fatalf("shell: %d", c)
	}
	var claude, codex term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": proj, "profile": "FakeClaude"}, &claude); c != http.StatusOK || claude.Agent == nil {
		t.Fatalf("claude agent: %d", c)
	}
	cc := e.attach(claude.ID)
	defer cc.CloseNow()
	screen := screenUntil(t, cc, "FAKE-CLAUDE-READY")
	if strings.Contains(screen, "HOOK-FAILED") {
		t.Fatalf("hook failed: %q", screen)
	}
	// 40 subagent events later: still the same two terminals.
	var list []term
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	if len(list) != 2 {
		t.Fatalf("subagent events changed the terminals: %+v", list)
	}
	var team teamMembers
	deadline := time.Now().Add(10 * time.Second)
	for {
		team = teamMembers{}
		e.api(http.MethodGet, "/api/agents/"+claude.Agent.Run, nil, &team)
		if len(team.Members) >= 20 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	subs := 0
	for _, m := range team.Members {
		if strings.HasPrefix(m.ID, "sub") {
			subs++
		}
	}
	if subs != 20 {
		t.Fatalf("team members: want 20 subagents, got %d: %+v", subs, team.Members)
	}

	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": proj, "profile": "FakeCodex"}, &codex); c != http.StatusOK || codex.Agent == nil {
		t.Fatalf("codex agent: %d", c)
	}
	xc := e.attach(codex.ID)
	defer xc.CloseNow()
	screenUntil(t, xc, "FAKE-CODEX-READY")
	// End both agents.
	e.api(http.MethodPost, "/api/terminals/"+claude.ID+"/input", map[string]any{"data": "\n"}, nil)
	screenUntil(t, cc, "Agent 已退出")
	e.api(http.MethodPost, "/api/terminals/"+codex.ID+"/input", map[string]any{"data": "\n"}, nil)
	screenUntil(t, xc, "Agent 已退出")
	// Let the team poller read the records once more.
	time.Sleep(1500 * time.Millisecond)
	e.api(http.MethodGet, "/api/agents?ws="+ws, nil, nil)
	if after := hashes(); after != before {
		t.Fatalf("user configuration changed:\n before %v\n after  %v", before, after)
	}
	for _, p := range []string{filepath.Join(home, ".claude", "settings.json"), filepath.Join(home, ".codex", "config.toml")} {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "loom") {
			t.Fatalf("%s mentions loom: %s", p, b)
		}
	}
}

// OR-6: five live terminals (one of them an agent) survive a loomd upgrade:
// the binary is replaced by rename, the old serve stops, the new one starts.
// ptyd keeps running, every terminal is alive, attaches, replays its marker
// and takes input.
//
// Mutation: make `loomd stop` also end ptyd (SIGTERM to its pid) → red.
func TestRegressOR6UpgradeKeepsTerminals(t *testing.T) {
	e := newE2E(t)
	writeFile(t, filepath.Join(e.base, "bin", "fakeclaude"), e.fakeCLI(fakeClaude(1)), 0755)
	writeFile(t, filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"FakeClaude","engine":"claude","command":"fakeclaude"}]}`, 0600)
	t.Parallel()
	ws, proj := startRegressDaemon(t, e)
	var ids []string
	for i := 1; i <= 4; i++ {
		var tm term
		if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
			t.Fatalf("terminal %d: %d", i, c)
		}
		conn := e.attach(tm.ID)
		conn.Write(context.Background(), websocket.MessageBinary, []byte(fmt.Sprintf("echo up-%d-$((%d*7))\n", i, i)))
		screenUntil(t, conn, fmt.Sprintf("up-%d-%d", i, i*7))
		conn.CloseNow()
		ids = append(ids, tm.ID)
	}
	var agent term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": proj, "profile": "FakeClaude"}, &agent); c != http.StatusOK {
		t.Fatalf("agent: %d", c)
	}
	ac := e.attach(agent.ID)
	screenUntil(t, ac, "FAKE-CLAUDE-READY")
	ac.CloseNow()
	ids = append(ids, agent.ID)
	ptydBefore := e.ptydPID()

	// The upgrade: a new build replaces the binary by rename (v1.10 version
	// directories + symlink switch are renames too), then stop + start.
	next := e.bin + ".next"
	build := exec.Command(goTool(t), "build", "-tags=argo_test_bin", "-ldflags", "-X loom/internal/server.Version=regress-next", "-o", next, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	if err := os.Rename(next, e.bin); err != nil {
		t.Fatal(err)
	}
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	e.startDaemon()
	var health struct {
		Version string `json:"version"`
	}
	if c := e.api(http.MethodGet, "/api/health", nil, &health); c != http.StatusOK || health.Version != "regress-next" {
		t.Fatalf("new serve: %d %+v", c, health)
	}
	if got := e.ptydPID(); got != ptydBefore || got <= 0 {
		t.Fatalf("ptyd pid %d → %d", ptydBefore, got)
	}
	var list []term
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	alive := map[string]bool{}
	for _, tm := range list {
		alive[tm.ID] = tm.Alive
	}
	for _, id := range ids {
		if !alive[id] {
			t.Fatalf("terminal %s not alive after upgrade: %+v", id, list)
		}
	}
	for i, id := range ids[:4] {
		conn := e.attach(id)
		screenUntil(t, conn, fmt.Sprintf("up-%d-%d", i+1, (i+1)*7)) // replay
		conn.Write(context.Background(), websocket.MessageBinary, []byte(fmt.Sprintf("echo after-%d-$((%d+100))\n", i+1, i+1)))
		screenUntil(t, conn, fmt.Sprintf("after-%d-%d", i+1, i+101))
		conn.CloseNow()
	}
	ac = e.attach(agent.ID)
	defer ac.CloseNow()
	screenUntil(t, ac, "FAKE-CLAUDE-READY")
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "\n"}, nil)
	screenUntil(t, ac, "FAKE-CLAUDE-BYE")
}

// ptydProcesses lists the pids running `<bin> ptyd`.
func ptydProcesses(bin string) []int {
	var pids []int
	entries, _ := os.ReadDir("/proc")
	for _, d := range entries {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
		if len(args) == 2 && args[1] == "ptyd" && (args[0] == bin || strings.HasPrefix(args[0], bin+" ")) {
			if st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil && strings.Contains(string(st), ") Z ") {
				continue // zombie
			}
			pids = append(pids, pid)
		}
	}
	return pids
}

// OR-11: ptyd stalls for 10 seconds (SIGSTOP) while the API keeps asking for
// terminals. Requests fail or wait, but nothing is ended, no second ptyd
// takes over the socket, and after the stall the same ptyd serves the same
// living terminals.
//
// Mutation: drop the flock in ptyd.Server.Listen → red (the spawned second
// ptyd replaces the socket and the terminals vanish from the list).
func TestRegressOR11StalledPtydIsNeverReplaced(t *testing.T) {
	t.Parallel()
	e, ws, proj := regressDaemon(t)
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	conn := e.attach(tm.ID)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo $$ > stall.pid; echo before-$((2*21))\n"))
	screenUntil(t, conn, "before-42")
	conn.CloseNow()
	b, _ := os.ReadFile(filepath.Join(proj, "stall.pid"))
	shell, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	pid := e.ptydPID()
	if pid <= 0 || shell <= 0 {
		t.Fatalf("ptyd %d shell %d", pid, shell)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	stopped := true
	defer func() {
		if stopped {
			syscall.Kill(pid, syscall.SIGCONT)
		}
	}()
	// The page keeps asking while ptyd does not answer.
	var wg sync.WaitGroup
	stall := time.Now()
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 2 * time.Second)
			e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, nil)
		}(i)
	}
	maxProcs := 0
	for time.Since(stall) < 10*time.Second {
		maxProcs = max(maxProcs, len(ptydProcesses(e.bin)))
		time.Sleep(100 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGCONT)
	stopped = false
	wg.Wait()
	time.Sleep(500 * time.Millisecond)
	if procs := ptydProcesses(e.bin); len(procs) != 1 || procs[0] != pid {
		t.Fatalf("after the stall ptyd processes are %v, want only %d (max during the stall %d)", procs, pid, maxProcs)
	}
	if got := e.ptydPID(); got != pid {
		t.Fatalf("the socket is served by %d, not the original ptyd %d", got, pid)
	}
	if syscall.Kill(shell, 0) != nil {
		t.Fatal("the shell died during the stall")
	}
	var list []term
	e.api(http.MethodGet, "/api/terminals?ws="+ws, nil, &list)
	if len(list) != 1 || list[0].ID != tm.ID || !list[0].Alive {
		t.Fatalf("after the stall: %+v", list)
	}
	conn = e.attach(tm.ID)
	defer conn.CloseNow()
	screenUntil(t, conn, "before-42")
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo after-$((3*3))\n"))
	screenUntil(t, conn, "after-9")
	t.Logf("ptyd processes during the stall: at most %d", maxProcs)
}
