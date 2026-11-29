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
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

// childrenOf lists the direct same-user children of pid using the existing
// platform Tree/Stat helpers (no separate /proc walker).
func childrenOf(pid int) []int {
	var out []int
	for _, n := range procid.Tree(pid) {
		if n == pid {
			continue
		}
		if st, ok := procid.Stat(n); ok && st.PPID == pid {
			out = append(out, n)
		}
	}
	return out
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process %d is still there", pid)
}

// v1.22 #8 end to end: the dev machine restarts (serve, ptyd and every
// terminal process die with SIGKILL); the next serve offers the terminals
// and agents, and one POST reopens them: agents resume their native
// session, shells open where they were.
func TestRestoreAfterMachineRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newE2E(t)
	// The test writes one run manifest of its own: keep it in this test's
	// state directory, never the user's.
	t.Setenv("XDG_STATE_HOME", filepath.Join(e.base, "state"))
	kept := e.env[:0]
	for _, kv := range e.env {
		if !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") && !strings.HasPrefix(kv, "CODEX_HOME=") {
			kept = append(kept, kv)
		}
	}
	e.env = kept
	home := filepath.Join(e.base, "home")
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		os.MkdirAll(filepath.Dir(path), 0755)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	// Fake agent CLIs: they print their arguments and wait.
	fake := "#!/bin/sh\necho \"args: $*\"\nexec sleep 600\n"
	write(filepath.Join(e.base, "bin", "fakecc"), fake, 0755)
	write(filepath.Join(e.base, "bin", "fakecx"), fake, 0755)
	write(filepath.Join(e.base, "config", "loom", "config.json"), `{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"FakeClaude","engine":"claude","command":"fakecc"},{"name":"FakeCodex","engine":"codex","command":"fakecx"}]}`, 0600)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(home, "proj")
	os.MkdirAll(filepath.Join(proj, "sub"), 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var sh1, sh2, cc, cx term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "context": "ctx-a"}, &sh1); c != http.StatusOK {
		t.Fatalf("shell: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "context": "ctx-a"}, &sh2); c != http.StatusOK {
		t.Fatalf("shell: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "FakeClaude", "context": "ctx-a"}, &cc); c != http.StatusOK || cc.Agent == nil {
		t.Fatalf("claude agent: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "FakeCodex"}, &cx); c != http.StatusOK || cx.Agent == nil {
		t.Fatalf("codex agent: %d", c)
	}
	// The native sessions as the CLIs would have left them: Claude's
	// transcript under the project path, Codex's binding from discovery.
	sessions := filepath.Join(e.base, "state", "loom", "sessions")
	var ccm model.Manifest
	b, _ := os.ReadFile(filepath.Join(sessions, cc.Agent.Run, "manifest.json"))
	if json.Unmarshal(b, &ccm) != nil || ccm.RootSessionID == "" {
		t.Fatalf("claude manifest: %s", b)
	}
	write(filepath.Join(home, ".claude", "projects", providers.ClaudeProjectPath(proj), ccm.RootSessionID+".jsonl"), `{"type":"user"}`+"\n", 0600)
	write(filepath.Join(sessions, cx.Agent.Run, "binding.json"), `{"session_id":"codex-sess-1","transcript_path":"/nonexistent/rollout.jsonl"}`, 0600)

	conn := e.attach(sh1.ID)
	conn.Write(context.Background(), websocket.MessageBinary, []byte("cd sub; echo moved-$((2*3))\n"))
	screenUntil(t, conn, "moved-6")
	conn.CloseNow()
	manifest := filepath.Join(filepath.Dir(e.socketPath("ptyd-v1.sock")), "ptyd-v1-terminals.json")
	var live struct {
		Terminals []struct {
			ID     string `json:"id"`
			CwdNow string `json:"cwdNow"`
		} `json:"terminals"`
	}
	for i := 0; ; i++ {
		b, _ := os.ReadFile(manifest)
		if json.Unmarshal(b, &live) == nil && len(live.Terminals) == 4 && sameCanonicalPath(t, live.Terminals[0].CwdNow, filepath.Join(proj, "sub")) {
			break
		}
		if i > 100 {
			t.Fatalf("terminal list: %s", b)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Power cut.
	ptydPID, servePID := e.ptydPID(), e.servePID()
	if ptydPID <= 0 || servePID <= 0 {
		t.Fatalf("pids: ptyd %d serve %d", ptydPID, servePID)
	}
	kids := e.terminalLeaderPIDs()
	if len(kids) != 4 {
		t.Fatalf("terminal leader PIDs: %v", kids)
	}
	// A power cut takes the serve supervisor (v1.22 #9) and isolated herdr-core down too.
	supPID := 0
	if b, err := os.ReadFile(filepath.Join(e.base, "state", "loom", "supervise", "supervisor.pid")); err == nil {
		supPID, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	e.killSimulatedPowerCut(t, supPID, servePID, ptydPID, kids)

	e.startDaemon()
	recorded := filepath.Join(e.base, "recorded-command-ran")
	if err := os.Symlink(e.base, filepath.Join(proj, "escape")); err != nil {
		t.Fatal(err)
	}
	// The same cwd and native session under another run (a re-offered entry)
	// is listed twice by a crash: one session must be resumed once.
	clone := ccm
	clone.ID = store.NewID()
	clone.LaunchID = store.UUID()
	if err := store.Create(clone); err != nil {
		t.Fatal(err)
	}
	cloneMeta, _ := json.Marshal(map[string]string{"run": clone.ID, "profile": clone.Profile.Name, "engine": clone.Profile.Engine})
	rp := ptyd.PathsFor(e.socketPath(ptyd.SocketName))
	if err := ptyd.UpdateRestorable(rp, func(list []ptyd.ManifestEntry) []ptyd.ManifestEntry {
		now := time.Now().UTC()
		return append(list, ptyd.ManifestEntry{ID: "dup-" + cc.ID, WS: ws.ID, CWD: proj, Context: "ctx-a", Agent: cloneMeta, Title: clone.Profile.Name, Created: now},
			// A list entry is not trusted either: a recorded command is
			// never run again, and a directory outside the workspace (here
			// through a symlink in it) is refused.
			ptyd.ManifestEntry{ID: "recorded-cmd", WS: ws.ID, CWD: proj, Command: []string{"sh", "-c", "touch " + recorded}, Created: now},
			ptyd.ManifestEntry{ID: "outside", WS: ws.ID, CWD: filepath.Join(proj, "escape"), Created: now})
	}); err != nil {
		t.Fatal(err)
	}
	var list []term
	if c := e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &list); c != http.StatusOK || len(list) != 0 {
		t.Fatalf("terminals after restart: %d %+v", c, list)
	}
	var offer struct {
		Count, Agents, Shells int
		Terminals             []struct {
			ID, Kind, CWD, Context, Session, Run string
		}
	}
	if c := e.api(http.MethodGet, "/api/restore?ws="+ws.ID, nil, &offer); c != http.StatusOK || offer.Count != 7 || offer.Agents != 3 || offer.Shells != 4 {
		t.Fatalf("offer: %d %+v", c, offer)
	}
	find := func(id string) (kind, cwd, ctx, session, run string) {
		for _, o := range offer.Terminals {
			if o.ID == id {
				return o.Kind, o.CWD, o.Context, o.Session, o.Run
			}
		}
		t.Fatalf("terminal %s is not offered: %+v", id, offer.Terminals)
		return
	}
	if kind, cwd, ctx, _, _ := find(sh1.ID); kind != "shell" || !sameCanonicalPath(t, cwd, filepath.Join(proj, "sub")) || ctx != "ctx-a" {
		t.Fatalf("shell offer: %s %s %s", kind, cwd, ctx)
	}
	if _, _, _, session, run := find(cc.ID); run != cc.Agent.Run || session != ccm.RootSessionID {
		t.Fatalf("claude offer: %s %s", run, session)
	}
	if _, _, _, session, run := find(cx.ID); run != cx.Agent.Run || session != "codex-sess-1" {
		t.Fatalf("codex offer: %s %s", run, session)
	}
	// The API is behind the same guard as the rest.
	saved := e.token
	e.token = "wrong"
	if c := e.api(http.MethodGet, "/api/restore?ws="+ws.ID, nil, nil); c != http.StatusUnauthorized {
		t.Fatalf("without the token: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws.ID}, nil); c != http.StatusUnauthorized {
		t.Fatalf("POST without the token: %d", c)
	}
	e.token = saved

	// Only entries of this workspace that are still offered can be restored.
	var ws2 struct {
		ID string `json:"id"`
	}
	if c := e.project("other", []string{proj}, &ws2); c != http.StatusOK {
		t.Fatalf("second workspace: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws.ID, "ids": []string{"not-offered"}}, nil); c != http.StatusNotFound {
		t.Fatalf("restore of an id nobody offered: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws2.ID, "ids": []string{sh1.ID}}, nil); c != http.StatusNotFound {
		t.Fatalf("restore of another workspace's terminal: %d", c)
	}

	var res struct {
		Restored []struct {
			From, ID, Kind string
			Resumed        bool
		}
		Skipped []struct{ From, Reason, Of string }
		Failed  []struct{ From, Error string }
	}
	// cwd and command in the request are not part of the contract: the
	// terminals open where the list says, with the launch the run recorded.
	injected := filepath.Join(e.base, "injected-by-restore")
	start := time.Now()
	body := map[string]any{"ws": ws.ID, "cols": 120, "rows": 30, "cwd": "/etc", "command": []string{"sh", "-c", "touch " + injected}}
	if c := e.api(http.MethodPost, "/api/restore", body, &res); c != http.StatusOK || len(res.Restored) != 5 || len(res.Failed) != 1 || res.Failed[0].From != "outside" || !strings.Contains(res.Failed[0].Error, "工作区") {
		t.Fatalf("restore: %d %+v", c, res)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != "duplicate" || res.Skipped[0].From != "dup-"+cc.ID || res.Skipped[0].Of != cc.ID {
		t.Fatalf("the duplicate session was not skipped: %+v", res.Skipped)
	}
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Fatalf("five launches took %v, want ≥ 4 × 100 ms apart", d)
	}
	byFrom := map[string]string{}
	for _, r := range res.Restored {
		byFrom[r.From] = r.ID
		if (r.Kind == "agent") != r.Resumed {
			t.Fatalf("restored %+v", r)
		}
	}
	var one struct {
		CWD     string `json:"cwd"`
		Context string `json:"context"`
		Command []string
		Agent   *struct{ Run string }
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+byFrom[sh1.ID], nil, &one); c != http.StatusOK || !sameCanonicalPath(t, one.CWD, filepath.Join(proj, "sub")) || one.Context != "ctx-a" || one.Agent != nil {
		t.Fatalf("restored shell: %d %+v", c, one)
	}
	if cmd := strings.Join(one.Command, " "); strings.Contains(cmd, "touch") || strings.Contains(cmd, "/etc") {
		t.Fatalf("the request injected a command: %+v", one)
	}
	if _, err := os.Stat(injected); err == nil {
		t.Fatal("a command from the request was executed")
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+byFrom["recorded-cmd"], nil, &one); c != http.StatusOK || strings.Contains(strings.Join(one.Command, " "), "touch") {
		t.Fatalf("the recorded command was run again: %d %+v", c, one)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(recorded); err == nil {
		t.Fatal("a command from the restore list was executed")
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+byFrom[sh2.ID], nil, &one); c != http.StatusOK || !sameCanonicalPath(t, one.CWD, proj) {
		t.Fatalf("second shell in the same directory: %d %+v", c, one)
	}
	ac := e.attach(byFrom[cc.ID])
	screen := screenUntil(t, ac, "--plugin-dir")
	ac.CloseNow()
	if !strings.Contains(screen, "--resume "+ccm.RootSessionID) || strings.Contains(screen, "--session-id") || !strings.Contains(screen, "--plugin-dir") {
		t.Fatalf("claude was not resumed in its session: %q", screen)
	}
	if c := e.api(http.MethodGet, "/api/terminals/"+byFrom[cc.ID], nil, &one); c != http.StatusOK || one.Agent == nil || one.Agent.Run != cc.Agent.Run || one.Context != "ctx-a" {
		t.Fatalf("restored claude terminal: %+v", one)
	}
	xc := e.attach(byFrom[cx.ID])
	screenUntil(t, xc, "resume codex-sess-1")
	xc.CloseNow()
	var after model.Manifest
	b, _ = os.ReadFile(filepath.Join(sessions, cc.Agent.Run, "manifest.json"))
	if json.Unmarshal(b, &after) != nil || after.LaunchID == ccm.LaunchID || after.RootSessionID != ccm.RootSessionID {
		t.Fatalf("manifest after resume: %s", b)
	}

	// Done: only the failed entry is left, until it is dismissed; a second
	// click restores nothing.
	if c := e.api(http.MethodGet, "/api/restore?ws="+ws.ID, nil, &offer); c != http.StatusOK || offer.Count != 1 || offer.Terminals[0].ID != "outside" {
		t.Fatalf("offer after restore: %+v", offer)
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws.ID, "ids": []string{"outside"}, "dismiss": true}, nil); c != http.StatusOK {
		t.Fatalf("dismiss: %d", c)
	}
	if c := e.api(http.MethodGet, "/api/restore?ws="+ws.ID, nil, &offer); c != http.StatusOK || offer.Count != 0 {
		t.Fatalf("offer after dismiss: %+v", offer)
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws.ID}, &res); c != http.StatusOK || len(res.Restored) != 0 {
		t.Fatalf("second restore: %d %+v", c, res)
	}
	if c := e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &list); c != http.StatusOK || len(list) != 5 {
		t.Fatalf("terminals after restore: %d %+v", c, list)
	}
}

// ptyd gets SIGTERM (no restart): the shells die with the PTYs, but the
// run's `loomd _agent` wrapper and its CLI live on. Restore must not start
// a second agent on the same native session: the entry is offered as
// running and skipped.
func TestRestoreSkipsAgentsThatOutlivedPtyd(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newE2E(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(e.base, "state"))
	// The CLI ignores the hangup, as a real agent CLI can.
	os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte("#!/bin/sh\ntrap '' HUP\necho \"args: $*\"\nwhile :; do sleep 1; done\n"), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"FakeClaude","engine":"claude","command":"fakecc"}]}`), 0600)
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
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var sh, cc term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj}, &sh); c != http.StatusOK {
		t.Fatalf("shell: %d", c)
	}
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "FakeClaude"}, &cc); c != http.StatusOK || cc.Agent == nil {
		t.Fatalf("agent: %d", c)
	}
	ac := e.attach(cc.ID)
	screenUntil(t, ac, "args:")
	ac.CloseNow()
	var rt model.Runtime
	if err := store.Read(cc.Agent.Run, "runtime.json", &rt); err != nil || rt.PID <= 0 {
		t.Fatalf("runtime: %+v %v", rt, err)
	}
	ptydPID := e.ptydPID()
	if ptydPID <= 0 {
		t.Fatal("no ptyd pid")
	}
	// the list ptyd keeps on disk (written at most 200 ms after a change)
	manifest := filepath.Join(filepath.Dir(e.socketPath("ptyd-v1.sock")), "ptyd-v1-terminals.json")
	for i := 0; ; i++ {
		if b, err := os.ReadFile(manifest); err == nil && strings.Contains(string(b), cc.ID) {
			break
		}
		if i > 100 {
			t.Fatal("ptyd did not write its terminal list")
		}
		time.Sleep(50 * time.Millisecond)
	}
	syscall.Kill(ptydPID, syscall.SIGTERM)
	waitGone(t, ptydPID)
	// ptyd's end hangs the wrapper up; it forwards the hangup and kills its
	// CLI hangupGrace (3 s) later, which the steps below overrun on a loaded
	// machine. A stopped wrapper never fires that timer, and is still the
	// live wrapper whose record restore must honour.
	if syscall.Kill(rt.PID, syscall.SIGSTOP) != nil {
		t.Skip("the _agent wrapper did not outlive ptyd here; nothing to check")
	}
	t.Cleanup(func() { syscall.Kill(rt.PID, syscall.SIGKILL); syscall.Kill(-rt.PID, syscall.SIGKILL) })
	// The user brings Loom back: serve restarts and starts the next ptyd,
	// which finds the frozen list.
	if out, err := e.loomd("stop"); err != nil {
		t.Fatalf("stop: %v %s", err, out)
	}
	e.startDaemon()

	var offer struct {
		Terminals []struct {
			ID, Kind, Run string
			Running       bool
		}
	}
	var running *struct {
		ID, Kind, Run string
		Running       bool
	}
	for i := 0; i < 100 && running == nil; i++ {
		e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, nil) // starts the next ptyd
		e.api(http.MethodGet, "/api/restore?ws="+ws.ID, nil, &offer)
		for j := range offer.Terminals {
			if offer.Terminals[j].ID == cc.ID {
				running = &offer.Terminals[j]
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if running == nil || running.Kind != "agent" || !running.Running {
		t.Fatalf("offer: %+v", offer)
	}
	var res struct {
		Restored []struct{ From, ID, Kind string }
		Skipped  []struct{ From, Reason string }
	}
	if c := e.api(http.MethodPost, "/api/restore", map[string]any{"ws": ws.ID}, &res); c != http.StatusOK {
		t.Fatalf("restore: %d", c)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].From != cc.ID || res.Skipped[0].Reason != "running" {
		t.Fatalf("the live agent was not skipped: %+v", res)
	}
	for _, r := range res.Restored {
		if r.Kind == "agent" {
			t.Fatalf("a second agent was started: %+v", res)
		}
	}
	if syscall.Kill(rt.PID, 0) != nil {
		t.Fatal("restore ended the live agent")
	}
}
