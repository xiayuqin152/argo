package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"loom/internal/agent/providers"
	"loom/internal/events/eventstest"
	"loom/internal/testisolate"
	"loom/internal/uibus"
	"os/exec"
)

// launcherEnv is what the live supervisor and ptyd were started with
// (OSC-1, C1, C4, TE-1; values made up): an Orca pane, the Claude Code tool
// call that ran the command in it, a Codex tool call's runtime and Orca's
// AppImage runtime.
var launcherEnv = []string{
	"ORCA_PANE_KEY=e2e-pane", "ORCA_AGENT_PANE=e2e-pane", "ORCA_AGENT_HOOK_PORT=1", "ORCA_AGENT_HOOK_TOKEN=e2e-token",
	"ORCA_AGENT_HOOK_ENDPOINT=/nonexistent/endpoint.env", "ORCA_TAB_ID=tab", "ORCA_TERMINAL_HANDLE=handle", "ORCA_FUTURE_NAME=1",
	"TERM_PROGRAM=Orca", "TERM_PROGRAM_VERSION=1.4.240", "HISTFILE=/nonexistent/orca/terminal-history/pane/bash_history",
	"BROWSER=orca open-url --url %s",
	"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=e2e-parent", "CLAUDE_CODE_CHILD_SESSION=1", "CLAUDE_PID=1",
	"CLAUDE_CODE_MESSAGING_SOCKET=/nonexistent/cc.sock", "CLAUDE_CODE_MESSAGING_TOKEN=e2e-token",
	"CODEX_CI=1", "PAGER=cat", "GIT_PAGER=cat", "LD_LIBRARY_PATH=/nonexistent/orca/releases/v1/squashfs-root/usr/lib", "ELECTRON_DISABLE_SANDBOX=1",
}

// leaked lists the entries of launcherEnv found in a NUL- or
// newline-separated environment, and any TERM_PROGRAM other than Argo.
func leaked(env []byte) []string {
	var found []string
	for _, e := range bytes.FieldsFunc(env, func(r rune) bool { return r == 0 || r == '\n' }) {
		s := string(e)
		if slices.Contains(launcherEnv, s) || strings.HasPrefix(s, "TERM_PROGRAM=") && s != "TERM_PROGRAM=Argo" {
			found = append(found, s)
		}
	}
	return found
}

// daemonPIDs finds this test's supervisor, serve and ptyd by command line.
func (e *e2e) daemonPIDs() map[string]int {
	found := map[string]int{}
	entries, _ := os.ReadDir("/proc")
	for _, ent := range entries {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		b, _ := os.ReadFile(filepath.Join("/proc", ent.Name(), "cmdline"))
		args := strings.Split(string(b), "\x00")
		if len(args) > 1 && args[0] == e.bin {
			found[args[1]] = pid
		}
	}
	return found
}

// A loomd started from an Orca pane by a Claude tool call (supervisor →
// serve → ptyd, all with that environment) gives none of it to its own
// processes or to a new shell or command terminal, and names the terminal
// Argo. vscode serverEnv, _agent and the task worker have their own tests.
func TestE2ETerminalEnvironmentLeavesTheLaunchingTerminal(t *testing.T) {
	e := newE2E(t)
	e.env = append(e.env, launcherEnv...)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	e.waitServe(10*time.Second, func(int) bool { return true })
	pids := e.daemonPIDs()
	for _, name := range []string{"_supervise", "serve", "ptyd"} {
		pid := pids[name]
		if pid == 0 {
			t.Fatalf("no %s process: %v", name, pids)
		}
		env, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
		if err != nil {
			t.Fatal(err)
		}
		if leaked := leaked(env); len(leaked) > 0 {
			t.Fatalf("%s %d kept the launching terminal: %q", name, pid, leaked)
		}
	}

	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	// A command terminal, then the user's login shell running a command
	// typed into it, as a manually started claude/codex would be.
	var cmdTerm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj,
		"command": []string{"/bin/sh", "-c", "env > command.env; sleep 30"}}, &cmdTerm); c != http.StatusOK {
		t.Fatalf("command terminal: %d", c)
	}
	var shell term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj}, &shell); c != http.StatusOK {
		t.Fatalf("shell terminal: %d", c)
	}
	conn := e.attach(shell.ID)
	defer conn.CloseNow()
	conn.Write(context.Background(), websocket.MessageBinary, []byte("env > shell.env; echo env-$((6*7))\n"))
	screenUntil(t, conn, "env-42")
	for _, name := range []string{"command.env", "shell.env"} {
		var env []byte
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			env, err = os.ReadFile(filepath.Join(proj, name))
			if err == nil && bytes.Contains(env, []byte("TERM_PROGRAM=")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v %q", name, err, env)
			}
		}
		if leaked := leaked(env); len(leaked) > 0 {
			t.Fatalf("%s: the launching terminal reached the terminal: %q", name, leaked)
		}
		if !bytes.Contains(env, []byte("\nTERM_PROGRAM=Argo\n")) && !bytes.HasPrefix(env, []byte("TERM_PROGRAM=Argo\n")) {
			t.Fatalf("%s: TERM_PROGRAM is not Argo:\n%s", name, env)
		}
		if want := "BROWSER=" + filepath.Join(e.state, "loom", "bin", "argo-browser") + "\n"; !bytes.Contains(env, []byte("\n"+want)) {
			t.Fatalf("%s: BROWSER is not Argo's (%s)", name, want)
		}
	}
}

// FT64-02 with a real $BROWSER consumer: Python's webbrowser in a new Argo
// terminal (the launcher's BROWSER is Orca's) reaches the window as a url
// event, and the page's receipt is what the program sees.
func TestE2EBrowserInATerminalOpensInArgo(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	e := newE2E(t)
	e.env = append(e.env, "BROWSER=orca open-url --url %s")
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	e.waitServe(10*time.Second, func(int) bool { return true })
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	// The page is a window socket with its ui feed subscribed.
	host := fmt.Sprintf("127.0.0.1:%d", e.port())
	page := eventstest.Dial(t, host, eventstest.Header(host, e.token), client)
	page.Subscribe("ui", ws.ID, nil)
	page.NextData("ui", "hello", 15*time.Second)
	link := "https://example.test/login?code=1&x=%E4%B8%AD"
	script := `python3 -c 'import sys, webbrowser; sys.exit(0 if webbrowser.open(sys.argv[1]) else 1)' '` + link + `'; echo "py=$?" > py.out`
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh", "-c", script + "; sleep 30"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	var ev uibus.Event
	for ev.Op != "url" {
		json.Unmarshal(page.NextData("ui", "ui", 20*time.Second).Data, &ev)
	}
	if ev.URL != link || ev.Terminal != tm.ID {
		t.Fatalf("url event %+v", ev)
	}
	if c := e.api(http.MethodPost, "/api/ui/ack", uibus.Ack{ID: ev.ID, OK: true, Result: json.RawMessage(`{"opened":"argo"}`)}, nil); c != http.StatusOK {
		t.Fatalf("ack: %d", c)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if b, _ := os.ReadFile(filepath.Join(proj, "py.out")); strings.TrimSpace(string(b)) == "py=0" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("webbrowser.open did not succeed: %q", b)
		}
	}
}

// FT64-03: an export added to ~/.profile after serve and ptyd started
// reaches the next Agent (its login-shell snapshot), not only new shells.
func TestE2ENewAgentSeesTheCurrentRc(t *testing.T) {
	e := newE2E(t)
	fake := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fake; exit 0; fi\n" +
		"printf 'FT64_VAR=%s\\n' \"${FT64_VAR-unset}\" > \"$HOME/env-$LOOM_RUN_ID.txt\"\nexec sleep 60\n"
	os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte(fake), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake Claude","engine":"claude","command":"fakecc"}]}`), 0600)
	home := filepath.Join(e.base, "home")
	profile := filepath.Join(home, ".profile")
	os.WriteFile(profile, []byte("export FT64_VAR=one\n"), 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(home, "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var lastRun string
	launch := func() string {
		t.Helper()
		var tm term
		if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake Claude", "context": "root:" + proj}, &tm); c != http.StatusOK || tm.Agent == nil {
			t.Fatalf("agent: %d %+v", c, tm)
		}
		lastRun = tm.Agent.Run
		file := filepath.Join(home, "env-"+tm.Agent.Run+".txt")
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if b, err := os.ReadFile(file); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
			if time.Now().After(deadline) {
				t.Fatal("fake CLI did not record its environment")
			}
		}
	}
	if got := launch(); got != "FT64_VAR=one" {
		t.Fatalf("first Agent: %s", got)
	}
	os.WriteFile(profile, []byte("export FT64_VAR=two\n"), 0600)
	if got := launch(); got != "FT64_VAR=two" {
		t.Fatalf("Agent after editing ~/.profile: %s", got)
	}
	// FT64-04: a real Agent environment against the snapshot it started
	// from shows nothing (no noise from ptyd's or Argo's own variables)…
	var before struct {
		Env any `json:"env"`
	}
	if c := e.api(http.MethodGet, "/api/agents/"+lastRun, nil, &before); c != http.StatusOK || before.Env != nil {
		t.Fatalf("env before any change: %d %+v", c, before.Env)
	}
	// …and once ~/.profile changes again, that Agent's session info says
	// its FT64_VAR is not the login shell's any more (values never shown).
	os.WriteFile(profile, []byte("export FT64_VAR=three\n"), 0600)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var d struct {
			Env *struct {
				Summary string `json:"summary"`
			} `json:"env"`
		}
		if c := e.api(http.MethodGet, "/api/agents/"+lastRun, nil, &d); c == http.StatusOK && d.Env != nil {
			if d.Env.Summary != "不同：FT64_VAR" {
				t.Fatalf("env line %q", d.Env.Summary)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no environment difference in the session info")
		}
	}
}

// FT158: with the custom proxy and 「新开的终端和 Agent 也用这个代理」 on, a
// new terminal gets it, an Agent keeps the proxy its ~/.profile exports;
// 「跟随开发机环境」 reports the login shell's proxy, not serve's empty one.
func TestE2EProxyForTerminalsAndTheShellSource(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		e.env = append(e.env, k+"=")
	}
	// BG236-01: model gateways from serve's environment and from the rc.
	e.env = append(e.env, "ANTHROPIC_BASE_URL=https://gw.example.test/v1")
	os.WriteFile(filepath.Join(home, ".profile"), []byte("export https_proxy=http://mine.proxy:2\nexport HTTPS_PROXY=http://mine.proxy:2\nexport OPENAI_BASE_URL=http://shell-gw.test:8080\n"), 0600)
	// BG294-01: the profile's wrapper exports its own gateway.
	fake := "#!/bin/sh\nexport ANTHROPIC_BASE_URL=https://wrapper-gw.test/v1\nif [ \"$1\" = \"--version\" ]; then echo fake; exit 0; fi\nprintf 'https=%s all=%s\\n' \"$https_proxy\" \"$ALL_PROXY\" > \"$HOME/proxy-$LOOM_RUN_ID.txt\"\nexec sleep 60\n"
	os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte(fake), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake Claude","engine":"claude","command":"fakecc"}],
		"network":{"mode":"custom","proxy":"http://argo.proxy:7890","terminals":true}}`), 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(home, "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	wait := func(file string) string {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if b, err := os.ReadFile(file); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s not written", file)
			}
		}
	}
	var cmdTerm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj,
		"command": []string{"/bin/sh", "-c", `printf 'https=%s all=%s no=%s\n' "$HTTPS_PROXY" "$ALL_PROXY" "$NO_PROXY" > term.txt; sleep 30`}}, &cmdTerm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	// serve's own gateway always; the rc's one too once the snapshot exists.
	if got := wait(filepath.Join(proj, "term.txt")); !strings.HasPrefix(got, "https=http://argo.proxy:7890 all=http://argo.proxy:7890 no=localhost,127.0.0.1,::1,gw.example.test") {
		t.Fatalf("terminal: %s", got)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake Claude", "context": "root:" + proj}, &tm); c != http.StatusOK || tm.Agent == nil {
		t.Fatalf("agent: %d", c)
	}
	if got := wait(filepath.Join(home, "proxy-"+tm.Agent.Run+".txt")); got != "https=http://mine.proxy:2 all=http://argo.proxy:7890" {
		t.Fatalf("agent: %s", got)
	}
	// The page lists what goes direct, the rc's gateway included once the
	// login shell has been read (the Agent launch above read it).
	var direct struct {
		TerminalDirect []string `json:"terminalDirect"`
	}
	if c := e.api(http.MethodGet, "/api/network/proxy", nil, &direct); c != http.StatusOK || !slices.Equal(direct.TerminalDirect, []string{"localhost", "127.0.0.1", "::1", "gw.example.test", "shell-gw.test", "wrapper-gw.test"}) {
		t.Fatalf("terminalDirect: %d %q", c, direct.TerminalDirect)
	}
	// 「跟随开发机环境」: the login shell's HTTPS_PROXY, said so.
	mode := "env"
	if c := e.api(http.MethodPut, "/api/network/proxy", map[string]any{"mode": mode}, nil); c != http.StatusOK {
		t.Fatalf("put: %d", c)
	}
	var v struct {
		EffectiveProxy string `json:"effectiveProxy"`
		EnvSource      string `json:"envSource"`
	}
	if c := e.api(http.MethodGet, "/api/network/proxy", nil, &v); c != http.StatusOK || v.EffectiveProxy != "http://mine.proxy:2" || v.EnvSource != "shell" {
		t.Fatalf("env mode view: %d %+v", c, v)
	}
}

// FT150-03: the limit saved in 设置 → Agent 自动化 reaches the next Claude
// Agent (the user's own value otherwise), never a Codex one.
func TestE2EToolMemoryLimitForClaudeAgents(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	e.env = append(e.env, "CLAUDE_CODE_TOOL_MEMORY_LIMIT=4G")
	fake := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fake; exit 0; fi\nprintf '%s' \"${CLAUDE_CODE_TOOL_MEMORY_LIMIT-unset}\" > \"$HOME/mem-$LOOM_RUN_ID.txt\"\nexec sleep 60\n"
	for _, name := range []string{"fakecc", "fakecx"} {
		os.WriteFile(filepath.Join(e.base, "bin", name), []byte(fake), 0755)
	}
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[
		{"name":"Fake Claude","engine":"claude","command":"fakecc"},{"name":"Fake Codex","engine":"codex","command":"fakecx"}]}`), 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(home, "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	seen := func(profile string) string {
		t.Helper()
		var tm term
		if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": profile, "context": "root:" + proj}, &tm); c != http.StatusOK || tm.Agent == nil {
			t.Fatalf("%s: %d", profile, c)
		}
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if b, err := os.ReadFile(filepath.Join(home, "mem-"+tm.Agent.Run+".txt")); err == nil && len(b) > 0 {
				return string(b)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not record its environment", profile)
			}
		}
	}
	if got := seen("Fake Claude"); got != "4G" {
		t.Fatalf("no setting: %s", got)
	}
	if c := e.api(http.MethodPut, "/api/automation/settings", map[string]any{"toolMemoryLimit": "8G"}, nil); c != http.StatusOK {
		t.Fatalf("put: %d", c)
	}
	if got := seen("Fake Claude"); got != "8G" {
		t.Fatalf("Claude: %s", got)
	}
	if got := seen("Fake Codex"); got != "4G" {
		t.Fatalf("Codex: %s", got)
	}
}

// FT64-05: a loomd started like cron's @reboot (no LANG, LC_ALL or LC_CTYPE)
// gives its shell terminals and Agents (login-shell snapshot path) a UTF-8
// locale the machine has: bash counts and quotes Chinese names as characters.
func TestE2ELocaleWhenStartedWithoutOne(t *testing.T) {
	e := newE2E(t)
	e.env = slices.DeleteFunc(e.env, func(s string) bool {
		k, _, _ := strings.Cut(s, "=")
		return k == "LANG" || k == "LANGUAGE" || strings.HasPrefix(k, "LC_")
	})
	home := filepath.Join(e.base, "home")
	fake := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fake; exit 0; fi\nprintf '%s' \"${LANG-unset}\" > \"$HOME/lang-$LOOM_RUN_ID.txt\"\nexec sleep 60\n"
	os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte(fake), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake Claude","engine":"claude","command":"fakecc"}]}`), 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(home, "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var shell term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj}, &shell); c != http.StatusOK {
		t.Fatalf("shell terminal: %d", c)
	}
	conn := e.attach(shell.ID)
	defer conn.CloseNow()
	conn.Write(context.Background(), websocket.MessageBinary, []byte(`v=文件; echo "lang=$LANG n=${#v} q=$(printf %q 文件.txt) end"`+"\n"))
	// The UTF-8 locale this machine lists (BG246-02), C.utf8 on glibc ≥ 2.35.
	lang := providers.UTF8LocaleName()
	if lang == "" {
		t.Skip("this machine has no UTF-8 locale")
	}
	screenUntil(t, conn, "lang="+lang+" n=2 q=文件.txt end")
	var tm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake Claude", "context": "root:" + proj}, &tm); c != http.StatusOK || tm.Agent == nil {
		t.Fatalf("agent: %d", c)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		b, err := os.ReadFile(filepath.Join(home, "lang-"+tm.Agent.Run+".txt"))
		if err == nil && len(b) > 0 {
			if string(b) != lang {
				t.Fatalf("Agent LANG %q", b)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake CLI did not record its environment")
		}
	}
}

// U175: a loomd started like systemd (PATH=/usr/bin:/bin) still lets a
// command terminal, a login shell terminal (whose /etc/profile sets PATH
// afresh) and an Agent run what the user put in ~/.local/bin by name, and
// loomd doctor finds it there.
func TestE2EUserToolsWithAMinimalPath(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "extcli"), []byte("#!/bin/sh\necho extcli-ran\n"), 0700)
	e.env = append(e.env, "PATH="+testisolate.Path(filepath.Join(e.base, "bin")))
	fake := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fake; exit 0; fi\nextcli > \"$HOME/agent-$LOOM_RUN_ID.txt\" 2>&1\nexec sleep 60\n"
	os.WriteFile(filepath.Join(local, "fakecc"), []byte(fake), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake Claude","engine":"claude","command":"fakecc"}]}`), 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	// serve's own PATH (what its children start from) reaches the tool
	// directories; the command terminal below records the PATH it was given.
	e.waitServe(10*time.Second, func(int) bool { return true })
	proj := filepath.Join(home, "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	wait := func(file string) string {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if b, err := os.ReadFile(file); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s not written", file)
			}
		}
	}
	var cmdTerm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh", "-c", "extcli > cmd.txt 2>&1; printf '%s' \"$PATH\" > cmd-path.txt; sleep 30"}}, &cmdTerm); c != http.StatusOK {
		t.Fatalf("command terminal: %d", c)
	}
	if got := wait(filepath.Join(proj, "cmd.txt")); got != "extcli-ran" {
		t.Fatalf("command terminal: %s", got)
	}
	// The shell writes its PATH after extcli has finished, a moment after
	// cmd.txt has its content.
	if termPath := wait(filepath.Join(proj, "cmd-path.txt")); !slices.Contains(filepath.SplitList(termPath), local) {
		t.Fatalf("command terminal PATH %q", termPath)
	}
	var shell term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj}, &shell); c != http.StatusOK {
		t.Fatalf("shell terminal: %d", c)
	}
	conn := e.attach(shell.ID)
	defer conn.CloseNow()
	conn.Write(context.Background(), websocket.MessageBinary, []byte("echo \"[$(extcli)]-$((40+2))\"\n"))
	screenUntil(t, conn, "[extcli-ran]-42")
	var tm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake Claude", "context": "root:" + proj}, &tm); c != http.StatusOK || tm.Agent == nil {
		t.Fatalf("agent: %d", c)
	}
	if got := wait(filepath.Join(home, "agent-"+tm.Agent.Run+".txt")); got != "extcli-ran" {
		t.Fatalf("Agent: %s", got)
	}
	doc, _ := e.loomd("doctor")
	if !strings.Contains(doc, "fakecc（~/.local/bin/fakecc）") {
		t.Fatalf("doctor:\n%s", doc)
	}
}

// BG495-01: a loomd started from Orca (its AppImage libraries in
// LD_LIBRARY_PATH) gives a new Agent the LD_LIBRARY_PATH the user's
// ~/.profile exports, not Orca's and not nothing.
func TestE2EAgentKeepsTheRcLibraryPath(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	e.env = append(e.env, "LD_LIBRARY_PATH=/nonexistent/orca/releases/v1/squashfs-root/usr/lib")
	os.WriteFile(filepath.Join(home, ".profile"), []byte("export LD_LIBRARY_PATH=/opt/cuda/lib64:/opt/gcc-12/lib64\n"), 0600)
	fake := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo fake; exit 0; fi\nprintf '%s' \"${LD_LIBRARY_PATH-unset}\" > \"$HOME/ld-$LOOM_RUN_ID.txt\"\nexec sleep 60\n"
	os.WriteFile(filepath.Join(e.base, "bin", "fakecc"), []byte(fake), 0755)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"Fake Claude","engine":"claude","command":"fakecc"}]}`), 0600)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	proj := filepath.Join(home, "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("e2e", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws.ID, "cwd": proj, "profile": "Fake Claude", "context": "root:" + proj}, &tm); c != http.StatusOK || tm.Agent == nil {
		t.Fatalf("agent: %d", c)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(home, "ld-"+tm.Agent.Run+".txt")); err == nil && len(b) > 0 {
			if string(b) != "/opt/cuda/lib64:/opt/gcc-12/lib64" {
				t.Fatalf("Agent LD_LIBRARY_PATH %q", b)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("fake CLI did not record its environment")
		}
	}
}
