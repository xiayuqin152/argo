package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/phone"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

// restartAgent starts a fake Claude (one args.log line per launch) wired to
// the real restore path, the way cmd/loomd wires it. stubborn makes the CLI
// ignore SIGHUP, so it lives until ptyd's SIGKILL 3 s later.
type restartAgent struct {
	e           *env
	ws          string
	run         string
	term        terminalView
	hook        func(string)
	reopen      func(ws, run, context, title string, cols, rows int, to *model.Profile) (ptyd.Info, bool, error)
	reopenModel func(ws, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession restore.SessionKey, viewer ...bool) (ptyd.Info, bool, error)
}

func startRestartAgent(t *testing.T, stubborn bool) *restartAgent {
	t.Helper()
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	trap := ""
	if stubborn {
		trap = "trap '' HUP\n"
	}
	write(t, filepath.Join(bin, "fakeresume"), "#!/bin/sh\n"+trap+"echo \"$*\" >> \"$LOOM_RUN_DIR/args.log\"\nexec sleep 60\n")
	os.Chmod(filepath.Join(bin, "fakeresume"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake Resume","engine":"claude","command":"fakeresume"}]}`)
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, Launch: e.s.LaunchAgent, WithManifest: e.s.WithManifest})
	a := &restartAgent{e: e}
	a.reopen = rs.Reopen
	e.s.ReopenAgent = func(ws, run, context, title string, cols, rows int, to *model.Profile) (ptyd.Info, bool, error) {
		return a.reopen(ws, run, context, title, cols, rows, to)
	}
	a.reopenModel = rs.ReopenWithContextSession
	e.s.ReopenAgentModel = func(ws, run, context, title string, cols, rows int, to *model.Profile, update model.CodexContextUpdate, expectedSession restore.SessionKey, viewer ...bool) (ptyd.Info, bool, error) {
		return a.reopenModel(ws, run, context, title, cols, rows, to, update, expectedSession, viewer...)
	}
	e.s.AgentResumable = restore.Resumable
	dir, _ := e.repos()
	a.ws = e.workspace(dir)
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": a.ws, "cwd": dir, "profile": "Fake Resume", "context": "root:" + dir}, &a.term)
	a.run = a.term.Agent.Run
	a.launched(t, 1)
	m, _ := store.Manifest(a.run)
	t.Setenv("LOOM_RUN_ID", a.run)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	a.hook = func(name string) { sendHook(t, map[string]any{"hook_event_name": name, "session_id": m.RootSessionID}) }
	return a
}

// launched waits for the n-th launch, then stands in for its _agent wrapper:
// runtime.json names the CLI process, so RunProcessAlive follows it.
func (a *restartAgent) launched(t *testing.T, n int) []string {
	t.Helper()
	dir, _ := store.Dir(a.run)
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(dir, "args.log"))
		if raw := string(b); strings.HasSuffix(raw, "\n") {
			if lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n"); len(lines) >= n {
				terms, err := a.e.s.agentTerminals()
				if err != nil {
					t.Fatal(err)
				}
				info := terms[a.run]
				m, _ := store.Manifest(a.run)
				if err := store.Write(a.run, "runtime.json", model.Runtime{LaunchID: m.LaunchID, PID: info.PID, ProcessStart: providers.ProcessStart(info.PID), Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
				return lines
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("launch %d never started: %q", n, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// resumable writes the first transcript line Claude would have.
func (a *restartAgent) resumable(t *testing.T) string {
	t.Helper()
	m, _ := store.Manifest(a.run)
	sid := providers.BindExplicit(m).SessionID
	write(t, providers.ClaudeTranscriptPath(providers.NativeHome(m), m.CWD, sid), `{"type":"user","cwd":"`+m.CWD+`"}`+"\n")
	return sid
}

func (a *restartAgent) restart(t *testing.T, body map[string]any) (int, restartResult, string) {
	t.Helper()
	w := a.e.do(http.MethodPost, "/api/agents/"+a.run+"/restart", body, bearer)
	var res restartResult
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, res, w.Body.String()
}

func (a *restartAgent) alive(id string) bool {
	info, err := a.e.s.PTY.Get(id)
	return err == nil && info.Alive
}

// Same run, same session, same context and pinned title, in a new terminal
// that replaces the old one.
func TestRestartResumesTheRunInPlace(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	sid := a.resumable(t)
	a.e.api(http.MethodPut, "/api/terminals/"+a.term.ID, map[string]any{"title": "我的 Agent"}, &a.term)
	code, res, body := a.restart(t, nil)
	if code != http.StatusOK || res.Old != a.term.ID || res.Terminal.ID == a.term.ID || res.Terminal.Agent == nil || res.Terminal.Agent.Run != a.run || !res.Resumed {
		t.Fatalf("restart: %d %s", code, body)
	}
	if res.Terminal.Context != a.term.Context || res.Terminal.Title != "我的 Agent" || !res.Terminal.Pinned {
		t.Fatalf("restart lost the place: %+v (was %+v)", res.Terminal, a.term)
	}
	if args := a.launched(t, 2); !strings.Contains(args[1], "--resume "+sid) {
		t.Fatalf("relaunch args: %q", args)
	}
	if _, err := a.e.s.PTY.Get(a.term.ID); err == nil {
		t.Fatal("the old terminal is still there")
	}
}

// Nothing is ended for a run that cannot be resumed or is mid-turn — the
// card said idle when the user clicked, the turn started since — unless
// forced.
func TestRestartRefusesWithoutEndingAnything(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	if code, _, body := a.restart(t, nil); code != http.StatusConflict || !strings.Contains(body, "没有可以续接的原生会话") {
		t.Fatalf("no session: %d %s", code, body)
	}
	a.resumable(t)
	a.hook("UserPromptSubmit")
	waitCard(t, a.e, a.ws, a.run, func(c agentCard) bool { return c.State == state.Working })
	if code, _, body := a.restart(t, nil); code != http.StatusConflict || !strings.Contains(body, `"code":"busy"`) {
		t.Fatalf("working: %d %s", code, body)
	}
	if !a.alive(a.term.ID) {
		t.Fatal("a refused restart ended the terminal")
	}
	if code, res, body := a.restart(t, map[string]any{"force": true}); code != http.StatusOK || res.Old != a.term.ID {
		t.Fatalf("forced: %d %s", code, body)
	}
}

func TestRestartRefusesMissingSavedCLI(t *testing.T) {
	f := newResumeOriginFixture(t, "codex")
	f.old.Profile.Command = filepath.Join(t.TempDir(), "missing-cli")
	if err := store.Write(f.old.ID, "manifest.json", f.old); err != nil {
		t.Fatal(err)
	}
	// A missing executable must be rejected before contacting ptyd.
	s := f.server
	s.PTY = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "offline.sock")}
	s.AgentResumable = func(model.Manifest) bool { return true }
	s.ReopenAgent = restore.New(restore.Options{WS: s.WS}).Reopen
	_, err := s.restartAgent(f.old.ID, true, 80, 24, "", model.CodexContextUpdate{})
	if !errors.Is(err, errInvalid) || !strings.Contains(err.Error(), "missing-cli") {
		t.Fatalf("restart should reject the missing CLI before ending the terminal: %v", err)
	}
}

// A relaunch that fails leaves the run ended as user_restart (「全部续接」
// does not offer it) and the same call starts it; a terminal the user closed
// is not reopened by 「重启」.
func TestRestartRetriesAFailedRelaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	// A CLI that outlives the hangup (until ptyd's SIGKILL), and no
	// background retries: the restart itself writes user_restart once
	// the wrapper is gone.
	every := endApplyEvery
	endApplyEvery = time.Hour
	t.Cleanup(func() { endApplyEvery = every })
	a := startRestartAgent(t, true)
	a.resumable(t)
	real := a.reopen
	a.reopen = func(string, string, string, string, int, int, *model.Profile) (ptyd.Info, bool, error) {
		return ptyd.Info{}, false, errors.New("claude 未安装")
	}
	if code, _, body := a.restart(t, nil); code != http.StatusInternalServerError || !strings.Contains(body, "再点一次") {
		t.Fatalf("failed relaunch: %d %s", code, body)
	}
	var rt model.Runtime
	if err := store.Read(a.run, "runtime.json", &rt); err != nil || rt.EndReason != model.EndUserRestart {
		t.Fatalf("end reason after a failed relaunch: %+v %v", rt, err)
	}
	a.reopen = real
	code, res, body := a.restart(t, nil)
	if code != http.StatusOK || res.Old != "" {
		t.Fatalf("retry: %d %s", code, body)
	}
	a.launched(t, 2)
	a.e.do(http.MethodDelete, "/api/terminals/"+res.Terminal.ID, nil, bearer)
	for providers.RunProcessAlive(a.run) {
		time.Sleep(50 * time.Millisecond)
	}
	if code, _, body := a.restart(t, nil); code != http.StatusNotFound {
		t.Fatalf("restart after the user closed it: %d %s", code, body)
	}
}

// The relaunch waits for the old wrapper; one that outlives the wait is not
// joined by a second CLI on the session, and the click is retried later. A
// second click while one runs is refused.
func TestRestartWaitsForTheOldWrapper(t *testing.T) {
	if isolate(t) {
		return
	}
	old, every := restartWait, endApplyEvery
	// Background retries are disabled here: the retry must write the
	// timed-out restart's user_restart itself.
	// Below ptyd's SIGKILL (3 s), long enough for the reads in the gap below
	// on a loaded machine.
	restartWait, endApplyEvery = 2*time.Second, time.Hour
	t.Cleanup(func() { restartWait, endApplyEvery = old, every })
	a := startRestartAgent(t, true)
	a.resumable(t)
	done := make(chan string, 1)
	go func() { code, _, body := a.restart(t, nil); done <- body + " " + http.StatusText(code) }()
	time.Sleep(100 * time.Millisecond)
	if code, _, body := a.restart(t, nil); code != http.StatusConflict || !strings.Contains(body, "正在重启") {
		t.Fatalf("second click: %d %s", code, body)
	}
	// Pages keep reading and marking the Agent while its old terminal is
	// gone and the new one not started: no 404 for that gap.
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "", nil}, {http.MethodPost, "/seen", nil}, {http.MethodPost, "/reset", nil},
		{http.MethodGet, "/commands", nil}, {http.MethodPut, "/follow", map[string]any{"on": true}},
	} {
		if w := a.e.do(c.method, "/api/agents/"+a.run+c.path, c.body, bearer); w.Code != http.StatusOK {
			t.Fatalf("%s %s during the restart: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	if got := <-done; !strings.Contains(got, "还没退出") {
		t.Fatalf("stubborn wrapper: %s", got)
	}
	if dir, _ := store.Dir(a.run); strings.Count(readFile(t, filepath.Join(dir, "args.log")), "\n") != 1 {
		t.Fatal("a second CLI started beside the old one")
	}
	for providers.RunProcessAlive(a.run) { // ptyd's SIGKILL after 3 s
		time.Sleep(50 * time.Millisecond)
	}
	if code, _, body := a.restart(t, nil); code != http.StatusOK {
		t.Fatalf("retry after the wrapper exited: %d %s", code, body)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func toolDriftOf(t *testing.T, e *env) toolDrift {
	t.Helper()
	var d toolDrift
	e.api(http.MethodGet, "/api/agents/tool-drift", nil, &d)
	return d
}

// FT52-02: after a tool switch changes, the running Agents started under the
// old setting are listed from their launch record; one that starts a turn
// after the list was shown is refused by 「重启并接原会话」 without ending
// anything, and a restart between turns starts it under the new setting.
func TestToolDriftListsAgentsStartedUnderTheOldSwitch(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	sid := a.resumable(t)
	if d := toolDriftOf(t, a.e); len(d.Agents) != 0 || !d.Switches[phone.MCPServerName] {
		t.Fatalf("before the change: %+v", d)
	}
	pl, _ := phone.DefaultLayout()
	if err := pl.SaveSettings(phone.Settings{AgentTools: false}); err != nil {
		t.Fatal(err)
	}
	d := toolDriftOf(t, a.e)
	if len(d.Agents) != 1 || d.Agents[0].Run != a.run || d.Agents[0].Terminal != a.term.ID || d.Switches[phone.MCPServerName] ||
		len(d.Agents[0].Tools) != 1 || d.Agents[0].Tools[0] != (driftedTool{Name: phone.MCPServerName, Registered: true}) {
		t.Fatalf("after switching the phone off: %+v", d)
	}
	// Listed between turns; the turn starts before the click.
	a.hook("UserPromptSubmit")
	waitCard(t, a.e, a.ws, a.run, func(c agentCard) bool { return c.State == state.Working })
	if d := toolDriftOf(t, a.e); len(d.Agents) != 1 || d.Agents[0].State != state.Working {
		t.Fatalf("working: %+v", d)
	}
	if code, _, body := a.restart(t, nil); code != http.StatusConflict || !strings.Contains(body, `"code":"busy"`) || !a.alive(a.term.ID) {
		t.Fatalf("restart mid-turn: %d %s", code, body)
	}
	a.hook("Stop")
	waitCard(t, a.e, a.ws, a.run, func(c agentCard) bool { return c.State != state.Working })
	if code, res, body := a.restart(t, nil); code != http.StatusOK || !res.Resumed {
		t.Fatalf("restart: %d %s", code, body)
	}
	if args := a.launched(t, 2); !strings.Contains(args[1], "--resume "+sid) || strings.Contains(args[1], phone.MCPServerName) {
		t.Fatalf("relaunch args: %q", args)
	}
	if d := toolDriftOf(t, a.e); len(d.Agents) != 0 {
		t.Fatalf("after the restart: %+v", d)
	}
	// A launch with no record (older loomd) is listed as unknown, an
	// unreadable one with its error.
	dir, _ := store.Dir(a.run)
	os.Remove(filepath.Join(dir, "kit.json"))
	if d := toolDriftOf(t, a.e); len(d.Agents) != 1 || !d.Agents[0].NoRecord {
		t.Fatalf("no record: %+v", d)
	}
	write(t, filepath.Join(dir, "kit.json"), "{bad")
	if d := toolDriftOf(t, a.e); len(d.Agents) != 1 || d.Agents[0].Error == "" {
		t.Fatalf("unreadable record: %+v", d)
	}
}

// useProfiles replaces the test's config with the run's own profile plus the
// ones a switch is tried on: "Fake B" declares the run's session home, "Fake
// Far" another one, "Fake Default" uses the engine default, "Fake Codex" is another engine. Every
// CLI is one script that logs a "B " line per launch.
func (a *restartAgent) useProfiles(t *testing.T) {
	t.Helper()
	m, _ := store.Manifest(a.run)
	home := providers.NativeHome(m)
	write(t, filepath.Join(filepath.Dir(a.e.s.Exe), "fakeresume-b"), "#!/bin/sh\necho \"B $*\" >> \"$LOOM_RUN_DIR/args.log\"\nexec sleep 60\n")
	os.Chmod(filepath.Join(filepath.Dir(a.e.s.Exe), "fakeresume-b"), 0755)
	cfg, _ := json.Marshal(map[string]any{"profiles": []map[string]any{
		{"name": "Fake Resume", "engine": "claude", "command": "fakeresume"},
		{"name": "Fake B", "engine": "claude", "command": "fakeresume-b", "native_home": home},
		{"name": "Fake Far", "engine": "claude", "command": "fakeresume-b", "native_home": t.TempDir()},
		{"name": "Fake Default", "engine": "claude", "command": "fakeresume-b"},
		{"name": "Fake Codex", "engine": "codex", "command": "fakeresume-b", "native_home": home},
		{"name": "Fake Plan", "engine": "claude", "command": "fakeresume-b", "native_home": home, "args": []string{"--permission-mode", "plan"}},
	}})
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(cfg))
}

// 「切换 CLI」: the restart starts the same session on the other profile of
// its engine, records it, and the Agent stays on it afterwards.
func TestRestartOnAnotherProfile(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	sid := a.resumable(t)
	a.useProfiles(t)
	code, res, body := a.restart(t, map[string]any{"profile": "Fake B"})
	if code != http.StatusOK || res.Profile != "Fake B" || res.From != "Fake Resume" || res.Terminal.Agent == nil || res.Terminal.Agent.Profile != "Fake B" {
		t.Fatalf("switch: %d %s", code, body)
	}
	if args := a.launched(t, 2); !strings.HasPrefix(args[1], "B ") || !strings.Contains(args[1], "--resume "+sid) {
		t.Fatalf("the new launch: %q", args)
	}
	if m, _ := store.Manifest(a.run); m.Profile.Name != "Fake B" || m.Profile.Command != "fakeresume-b" {
		t.Fatalf("manifest profile after the switch: %+v", m.Profile)
	}
	// Later restarts, and the card, keep the new profile.
	card := waitCard(t, a.e, a.ws, a.run, func(c agentCard) bool { return c.Profile == "Fake B" })
	if card.Profile != "Fake B" {
		t.Fatalf("card: %+v", card)
	}
	code, res, body = a.restart(t, nil)
	if code != http.StatusOK || res.Profile != "Fake B" || res.From != "" {
		t.Fatalf("plain restart after the switch: %d %s", code, body)
	}
	if args := a.launched(t, 3); !strings.HasPrefix(args[2], "B ") {
		t.Fatalf("third launch: %q", args)
	}
	// Naming the profile it already runs is a plain restart too.
	if code, res, body := a.restart(t, map[string]any{"profile": "Fake B"}); code != http.StatusOK || res.From != "" {
		t.Fatalf("restart on its own profile: %d %s", code, body)
	}
}

func TestRestartOnDefaultHomeWrapper(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	sid := a.resumable(t)
	a.useProfiles(t)
	code, res, body := a.restart(t, map[string]any{"profile": "Fake Default"})
	if code != http.StatusOK || res.Profile != "Fake Default" || res.From != "Fake Resume" {
		t.Fatalf("switch to default-home wrapper: %d %s", code, body)
	}
	if args := a.launched(t, 2); !strings.Contains(args[1], "--resume "+sid) {
		t.Fatalf("default wrapper did not resume the session: %q", args)
	}
}

// A switch that cannot continue the session is refused before anything ends:
// another session home, another engine, an unknown name.
func TestRestartOnAnotherProfileIsRefusedBeforeAnythingEnds(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	a.resumable(t)
	a.useProfiles(t)
	for _, tc := range []struct{ profile, want string }{
		{"Fake Far", "不同"},
		{"Fake Codex", "同一引擎"},
		{"No Such CLI", "没有名为"},
	} {
		code, _, body := a.restart(t, map[string]any{"profile": tc.profile})
		if code != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Fatalf("%s: %d %s, want 400 with %q", tc.profile, code, body, tc.want)
		}
		if !a.alive(a.term.ID) {
			t.Fatalf("a refused switch to %s ended the terminal", tc.profile)
		}
	}
	if m, _ := store.Manifest(a.run); m.Profile.Name != "Fake Resume" {
		t.Fatalf("a refused switch changed the profile: %+v", m.Profile)
	}
	if dir, _ := store.Dir(a.run); strings.Count(readFile(t, filepath.Join(dir, "args.log")), "\n") != 1 {
		t.Fatal("a refused switch started a CLI")
	}
}

// An Agent on a plain CLI (Argo's full permission) is not switched to a CLI
// that carries its own restriction: the page's list and the restart's 400 say
// the same thing, and nothing is ended.
func TestRestartOnAnotherProfileRefusesAPermissionChange(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	a.resumable(t)
	a.useProfiles(t)
	const want = "权限会从「完全自主」变成「profile 自带 --permission-mode plan」"
	code, _, body := a.restart(t, map[string]any{"profile": "Fake Plan"})
	if code != http.StatusBadRequest || !strings.Contains(body, want) {
		t.Fatalf("restart on a restricted CLI: %d %s, want 400 with %q", code, body, want)
	}
	if !a.alive(a.term.ID) {
		t.Fatal("a refused switch ended the terminal")
	}
	w := a.e.do(http.MethodGet, "/api/agents/profile-switch?to="+url.QueryEscape("Fake Plan"), nil, bearer)
	var out struct {
		Agents []switchRow `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK || len(out.Agents) != 1 ||
		out.Agents[0].OK || !strings.Contains(out.Agents[0].Why, want) {
		t.Fatalf("profile-switch list: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	if dir, _ := store.Dir(a.run); strings.Count(readFile(t, filepath.Join(dir, "args.log")), "\n") != 1 {
		t.Fatal("a refused switch started a CLI")
	}
}

// A busy Agent is still refused with 409 busy when it is switched, and a
// forced switch goes through (the page asks for that after its confirmation).
func TestRestartOnAnotherProfileKeepsTheBusyGuard(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	a.resumable(t)
	a.useProfiles(t)
	a.hook("UserPromptSubmit")
	waitCard(t, a.e, a.ws, a.run, func(c agentCard) bool { return c.State == state.Working })
	if code, _, body := a.restart(t, map[string]any{"profile": "Fake B"}); code != http.StatusConflict || !strings.Contains(body, `"code":"busy"`) {
		t.Fatalf("working: %d %s", code, body)
	}
	if m, _ := store.Manifest(a.run); m.Profile.Name != "Fake Resume" {
		t.Fatalf("a busy refusal changed the profile: %+v", m.Profile)
	}
	if code, res, body := a.restart(t, map[string]any{"profile": "Fake B", "force": true}); code != http.StatusOK || res.From != "Fake Resume" {
		t.Fatalf("forced switch: %d %s", code, body)
	}
}

// GET /api/agents/profile-switch says per live Agent whether a restart on the
// target continues its session, with the reason when it does not, and leaves
// the Agents already on the target out.
func TestProfileSwitchListsWhatTheRestartWouldDo(t *testing.T) {
	if isolate(t) {
		return
	}
	a := startRestartAgent(t, false)
	a.useProfiles(t)
	type listed struct {
		To     string      `json:"to"`
		Engine string      `json:"engine"`
		Agents []switchRow `json:"agents"`
	}
	get := func(to string) (int, listed) {
		w := a.e.do(http.MethodGet, "/api/agents/profile-switch?to="+url.QueryEscape(to), nil, bearer)
		var out listed
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code, out
	}
	// No transcript yet: nothing to continue.
	if code, out := get("Fake B"); code != http.StatusOK || out.To != "Fake B" || out.Engine != "claude" || len(out.Agents) != 1 ||
		out.Agents[0].Run != a.run || out.Agents[0].From != "Fake Resume" || out.Agents[0].OK || !strings.Contains(out.Agents[0].Why, "原生会话") {
		t.Fatalf("before the first message: %d %+v", code, out)
	}
	a.resumable(t)
	for to, want := range map[string]string{"Fake B": "", "Fake Far": "不同", "Fake Default": ""} {
		code, out := get(to)
		if code != http.StatusOK || len(out.Agents) != 1 || out.Agents[0].OK != (want == "") || !strings.Contains(out.Agents[0].Why, want) {
			t.Fatalf("to %s: %d %+v", to, code, out)
		}
	}
	// The Agent already on the target, and Agents of another engine, are not listed.
	if _, out := get("Fake Resume"); len(out.Agents) != 0 {
		t.Fatalf("on its own profile: %+v", out)
	}
	if _, out := get("Fake Codex"); len(out.Agents) != 0 || out.Engine != "codex" {
		t.Fatalf("another engine: %+v", out)
	}
	if code, _ := get("No Such CLI"); code != http.StatusBadRequest {
		t.Fatalf("unknown profile: %d", code)
	}
}
