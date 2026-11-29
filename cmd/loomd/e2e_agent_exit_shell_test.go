package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

// A managed CLI that exits by itself leaves an ordinary shell in the same
// terminal. Its run stays readable as an exited card, never as a write target.
func TestAgentExitReturnsShellAndRestoresAsShell(t *testing.T) {
	e := newE2E(t)
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		os.MkdirAll(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(e.base, "bin", "fake-cc"), "#!/bin/sh\nprintf 'fake-cli-ready cwd=%s run=%s\\n' \"$PWD\" \"$LOOM_RUN_ID\"\nprintf 'Resume this session with: fake-cc --resume 123\\n'\nread line\nexit 0\n", 0755)
	write(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake","engine":"other","command":"fake-cc"}]}`, 0600)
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
	if c := e.project("exit-shell", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var agent term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake"}, &agent); c != http.StatusOK || agent.Agent == nil {
		t.Fatalf("agent: %d %+v", c, agent)
	}
	run := agent.Agent.Run
	conn := e.attach(agent.ID)
	screenUntil(t, conn, "fake-cli-ready cwd="+proj+" run="+run)
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "\n"}, nil)
	screenUntil(t, conn, "Agent 已退出（代码 0）。已在此终端返回 shell")
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "echo after-exit-$((6*7)); printf 'shell-cwd=%s run=%s\\n' \"$PWD\" \"${LOOM_RUN_ID-unset}\"\n"}, nil)
	shellOut := screenUntil(t, conn, "shell-cwd="+proj+" run=unset")
	if !strings.Contains(shellOut, "after-exit-42") {
		t.Fatalf("shell command output: %q", shellOut)
	}
	conn.CloseNow()

	// Reattaching replays both the CLI and the subsequent shell output.
	conn = e.attach(agent.ID)
	replay := screenUntil(t, conn, "after-exit-42")
	if !strings.Contains(replay, "fake-cli-ready") {
		t.Fatalf("replay: %q", replay)
	}
	defer conn.CloseNow()
	var released struct {
		Alive    bool `json:"alive"`
		ExitCode *int `json:"exitCode"`
		Agent    any  `json:"agent"`
		Command  []string
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+agent.ID, nil, &released); c != http.StatusOK || !released.Alive || released.ExitCode != nil || released.Agent != nil {
		t.Fatalf("released terminal: %d %+v", c, released)
	}
	if len(released.Command) == 0 || strings.Contains(strings.Join(released.Command, " "), "_agent") {
		t.Fatalf("released command: %+v", released.Command)
	}
	var rt model.Runtime
	runtimeFile := filepath.Join(e.base, "state", "loom", "sessions", run, "runtime.json")
	b, err := os.ReadFile(runtimeFile)
	if err != nil || json.Unmarshal(b, &rt) != nil || rt.Exited == nil || rt.ExitCode == nil || *rt.ExitCode != 0 || rt.EndReason != model.EndExit {
		t.Fatalf("runtime: %s %v", b, err)
	}
	waitExitedCard := func(terminal string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			var cards []struct {
				Run       string `json:"run"`
				Terminal  string `json:"terminal"`
				ExitCode  *int   `json:"exitCode"`
				EndReason string `json:"endReason"`
			}
			e.api(http.MethodGet, "/api/agents?ws="+ws.ID, nil, &cards)
			for _, card := range cards {
				if card.Run == run && card.Terminal == terminal && card.ExitCode != nil && *card.ExitCode == 0 && card.EndReason == model.EndExit {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("exited card for %s: %+v", terminal, cards)
			}
		}
	}
	waitExitedCard(agent.ID)
	if c := e.api(http.MethodPost, "/api/agents/"+run+"/queue", map[string]any{"text": "shell-must-not-receive", "when": "now", "submit": true}, nil); c == http.StatusOK {
		t.Fatal("an exited Agent accepted a message for its shell")
	}
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "echo still-a-shell\n"}, nil)
	screenUntil(t, conn, "still-a-shell")

	// A serve restart does not resurrect the managed identity or drop the PTY.
	serve, ptydPID := e.servePID(), e.ptydPID()
	syscall.Kill(serve, syscall.SIGKILL)
	e.waitServe(10*time.Second, func(pid int) bool { return pid != serve })
	if got := e.ptydPID(); got != ptydPID {
		t.Fatalf("ptyd changed with serve: %d → %d", ptydPID, got)
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+agent.ID, nil, &released); c != http.StatusOK || !released.Alive || released.Agent != nil {
		t.Fatalf("terminal after serve restart: %d %+v", c, released)
	}
	waitExitedCard(agent.ID)

	// The release is durable before _agent execs the shell: a power cut offers
	// a shell restore, never a new CLI on the exited run.
	manifestPath := ptyd.PathsFor(e.socketPath(ptyd.SocketName)).Manifest
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var f struct {
			Terminals []ptyd.ManifestEntry `json:"terminals"`
		}
		b, _ := os.ReadFile(manifestPath)
		if json.Unmarshal(b, &f) == nil && len(f.Terminals) == 1 && f.Terminals[0].ID == agent.ID && len(f.Terminals[0].Agent) == 0 && len(f.Terminals[0].EndedAgent) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("released manifest: %s", b)
		}
	}
	serve, ptydPID = e.servePID(), e.ptydPID()
	supervisor := 0
	if b, err := os.ReadFile(filepath.Join(e.base, "state", "loom", "supervise", "supervisor.pid")); err == nil {
		supervisor, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	kids := e.terminalLeaderPIDs()
	e.killSimulatedPowerCut(t, supervisor, serve, ptydPID, kids)
	e.startDaemon()
	var offer struct {
		Count, Agents, Shells int
		Terminals             []struct {
			ID, Kind, Run string
		}
	}
	if c := e.api(http.MethodGet, "/api/restore?ws="+ws.ID, nil, &offer); c != http.StatusOK || offer.Count != 1 || offer.Agents != 0 || offer.Shells != 1 || len(offer.Terminals) != 1 || offer.Terminals[0].Kind != "shell" {
		t.Fatalf("restore offer: %d %+v", c, offer)
	}
	var restored struct {
		Restored []struct {
			From, ID, Kind string
		}
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws.ID}, &restored); c != http.StatusOK || len(restored.Restored) != 1 || restored.Restored[0].Kind != "shell" {
		t.Fatalf("restore: %d %+v", c, restored)
	}
	newID := restored.Restored[0].ID
	var restoredInfo struct {
		Alive bool
		Agent any `json:"agent"`
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+newID, nil, &restoredInfo); c != http.StatusOK || !restoredInfo.Alive || restoredInfo.Agent != nil {
		t.Fatalf("restored terminal: %d %+v", c, restoredInfo)
	}
	waitExitedCard(newID)
	restoredConn := e.attach(newID)
	defer restoredConn.CloseNow()
	restoredConn.Write(context.Background(), websocket.MessageBinary, []byte("echo restored-shell-$((20+3))\n"))
	screenUntil(t, restoredConn, "restored-shell-23")

	// Closing the now-ordinary terminal ends its shell but does not rewrite the
	// old CLI's exit as a user-close of a live Agent.
	restoredPIDs := e.terminalLeaderPIDs()
	if len(restoredPIDs) != 1 {
		t.Fatalf("restored shell processes: %v", restoredPIDs)
	}
	if c := e.api(http.MethodDelete, "/api/terminals/"+newID, nil, nil); c != http.StatusOK {
		t.Fatalf("close restored shell: %d", c)
	}
	waitGone(t, restoredPIDs[0])
	b, _ = os.ReadFile(runtimeFile)
	if json.Unmarshal(b, &rt) != nil || rt.EndReason != model.EndExit || rt.ExitCode == nil || *rt.ExitCode != 0 {
		t.Fatalf("runtime after shell close: %s", b)
	}
}

// Restarting an exited run starts its native session beside the released
// shell. It never kills or takes input from that ordinary terminal.
func TestAgentRestartAfterExitKeepsReleasedShell(t *testing.T) {
	e := newE2E(t)
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		os.MkdirAll(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(e.base, "bin", "fake-resume"), `#!/bin/sh
printf '%s\n' "$*" >> "$LOOM_RUN_DIR/args.log"
case " $* " in *" --resume "*) echo RESUMED; exec sleep 60;; esac
echo FAKE-EXIT-READY
read line
exit 0
`, 0755)
	write(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake A","engine":"claude","command":"fake-resume"},{"name":"Fake B","engine":"claude","command":"fake-resume"}]}`, 0600)
	t.Parallel()
	claudeHome := filepath.Join(e.base, "claude-home")
	os.MkdirAll(claudeHome, 0700)
	e.env = append(e.env, "CLAUDE_CONFIG_DIR="+claudeHome)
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
	if c := e.project("restart-shell", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var agent term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake A"}, &agent); c != http.StatusOK || agent.Agent == nil {
		t.Fatalf("agent: %d %+v", c, agent)
	}
	run := agent.Agent.Run
	conn := e.attach(agent.ID)
	screenUntil(t, conn, "FAKE-EXIT-READY")
	manifestBytes, err := os.ReadFile(filepath.Join(e.base, "state", "loom", "sessions", run, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest model.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	sid := providers.BindExplicit(manifest).SessionID
	if sid == "" {
		t.Fatalf("launch has no native session: %+v", manifest)
	}
	write(filepath.Join(claudeHome, "projects", providers.ClaudeProjectPath(proj), sid+".jsonl"), `{"type":"user","cwd":"`+proj+`"}`+"\n", 0600)
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "\n"}, nil)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var current term
		e.api(http.MethodGet, "/api/terminals/"+agent.ID, nil, &current)
		if current.Agent == nil && current.Alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminal did not return to shell: %+v", current)
		}
	}
	var switches struct {
		Agents []struct {
			Run string `json:"run"`
			OK  bool   `json:"ok"`
		} `json:"agents"`
	}
	if c := e.api(http.MethodGet, "/api/agents/profile-switch?to=Fake%20B", nil, &switches); c != http.StatusOK || len(switches.Agents) != 1 || switches.Agents[0].Run != run {
		t.Fatalf("profile switch after exit: %d %+v", c, switches)
	}
	var restarted struct {
		Terminal term   `json:"terminal"`
		Old      string `json:"old"`
		Resumed  bool   `json:"resumed"`
		Profile  string `json:"profile"`
		From     string `json:"from"`
	}
	if c := e.api(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{}, &restarted); c != http.StatusOK || restarted.Old != "" || restarted.Terminal.ID == agent.ID || restarted.Terminal.Agent == nil || !restarted.Resumed || restarted.Profile != "Fake A" || restarted.From != "" {
		t.Fatalf("restart after exit: %d %+v", c, restarted)
	}
	var old term
	if c := e.api(http.MethodGet, "/api/terminals/"+agent.ID, nil, &old); c != http.StatusOK || !old.Alive || old.Agent != nil {
		t.Fatalf("released shell after restart: %d %+v", c, old)
	}
	e.api(http.MethodPost, "/api/terminals/"+agent.ID+"/input", map[string]any{"data": "echo old-shell-after-restart\n"}, nil)
	screenUntil(t, conn, "old-shell-after-restart")
	waitForFileContains(t, filepath.Join(e.base, "state", "loom", "sessions", run, "args.log"), "--resume "+sid)
}

func waitForFileContains(t *testing.T, path, want string) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), want) {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never contained %q: %s", path, want, b)
		}
	}
}
