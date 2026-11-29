package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// An Agent CLI that Argo did not start runs its Bash commands one `bash -c`
// each, every one a session of its own, and starts its MCP servers as plain
// children. The browser tab an external caller owns belongs to the Agent CLI,
// whichever of those it calls from; a command typed into an ordinary terminal
// keeps being keyed by that terminal's shell; a command that outlives its shell
// is not refused; and the tabs go when the CLI does.

// fakeMac is the Mac app's side of /api/browser/host, answering every command.
type fakeMac struct {
	mu       sync.Mutex
	commands []macCommand
}

type macCommand struct {
	Op, Owner, Tab string
}

func (m *fakeMac) seen(op string) []macCommand {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []macCommand
	for _, c := range m.commands {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

func startFakeMac(t *testing.T, e *e2e, ws string) *fakeMac {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/browser/host", e.port()), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	conn.SetReadLimit(64 << 20)
	var hello map[string]any
	if err := wsjson.Read(ctx, conn, &hello); err != nil || hello["type"] != "hello" {
		t.Fatalf("hello %v %v", hello, err)
	}
	epoch := hello["epoch"].(string)
	send := func(m map[string]any) {
		m["epoch"] = epoch
		if err := wsjson.Write(ctx, conn, m); err != nil && ctx.Err() == nil {
			t.Error(err)
		}
	}
	send(map[string]any{"type": "ready", "protocol": 1, "revision": hello["revision"]})
	mac := &fakeMac{}
	go func() {
		pages := 0
		for {
			var m map[string]any
			if err := wsjson.Read(ctx, conn, &m); err != nil {
				return
			}
			switch m["type"] {
			case "grantRequest":
				send(map[string]any{"type": "grant", "token": "g_session", "workspace": ws})
			case "command":
				args, _ := m["args"].(map[string]any)
				owner, _ := args["owner"].(string)
				tab, _ := m["tab"].(string)
				mac.mu.Lock()
				mac.commands = append(mac.commands, macCommand{Op: fmt.Sprint(m["op"]), Owner: owner, Tab: tab})
				mac.mu.Unlock()
				result := map[string]any{"snapshot": "- heading \"x\" [ref=e1]\n"}
				if m["op"] == "open" {
					pages++
					result = map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": pages}}
				}
				send(map[string]any{"type": "reply", "id": m["id"], "ok": true, "result": result})
			}
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var st struct{ Host struct{ Ready bool } }
		if e.api(http.MethodGet, "/api/browser/tabs?ws="+ws, nil, &st) == http.StatusOK && st.Host.Ready {
			return mac
		}
		if time.Now().After(deadline) {
			t.Fatal("host never ready")
		}
	}
}

// fakeAgentCLI is a process called claude that runs the lines it is given as
// Bash-tool commands, each in a session of its own, and can start the browser
// MCP server as its child, with FIFOs for the server's stdio.
type fakeAgentCLI struct {
	t      *testing.T
	e      *e2e
	ws     string
	dir    string
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	pid    int
	closed bool
}

const fakeAgentScript = `LOOMD="$1"; WS="$2"; D="$3"
while IFS= read -r line; do
	case "$line" in
	@mcp)
		"$LOOMD" browser --workspace "$WS" --grant-wait 20 mcp < "$D/mcp.in" > "$D/mcp.out" 2> "$D/mcp.err" &
		echo "--exit 0"
		continue;;
	esac
	setsid -w sh -c "$line" 2>&1
	echo "--exit $?"
done`

func startFakeAgentCLI(t *testing.T, e *e2e, ws, name string) *fakeAgentCLI {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := filepath.Join(e.base, "agents", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// The Agent CLI is recognised by its command name; a shell started through
	// a symlink called claude carries it.
	if err := os.Symlink(sh, filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	for _, fifo := range []string{"mcp.in", "mcp.out"} {
		if err := syscall.Mkfifo(filepath.Join(dir, fifo), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(filepath.Join(dir, "claude"), "-c", fakeAgentScript, "sh", e.bin, ws, dir)
	cmd.Dir = dir
	cmd.Env = e.env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	a := &fakeAgentCLI{t: t, e: e, ws: ws, dir: dir, cmd: cmd, in: in, out: bufio.NewReader(out), pid: cmd.Process.Pid}
	t.Cleanup(a.exit)
	return a
}

// key is the session key the daemon should derive for this CLI's callers.
func (a *fakeAgentCLI) key() string {
	a.t.Helper()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", a.pid))
	if err != nil {
		a.t.Fatal(err)
	}
	fields := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+2:]))
	return fmt.Sprintf("%d:%s", a.pid, fields[19])
}

// run runs one Bash-tool command and returns its output and exit status.
func (a *fakeAgentCLI) run(line string) (string, int) {
	a.t.Helper()
	if _, err := fmt.Fprintln(a.in, line); err != nil {
		a.t.Fatal(err)
	}
	var out strings.Builder
	for {
		text, err := a.out.ReadString('\n')
		if err != nil {
			a.t.Fatalf("agent CLI ended during %q: %v\n%s", line, err, out.String())
		}
		if code, ok := strings.CutPrefix(text, "--exit "); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(code))
			return out.String(), n
		}
		out.WriteString(text)
	}
}

// browser runs `argo browser <args>` as a Bash-tool command.
func (a *fakeAgentCLI) browser(args ...string) (string, int) {
	a.t.Helper()
	return a.run(externalBrowserLine(a.e, a.ws, args...))
}

func externalBrowserLine(e *e2e, ws string, args ...string) string {
	parts := []string{shellQuote(e.bin), "browser", "--workspace", ws, "--grant-wait", "20", "--json"}
	for _, arg := range args {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

// mcp starts the browser MCP server as a child of this CLI and speaks to it.
func (a *fakeAgentCLI) mcp() *stdioMCP {
	a.t.Helper()
	if out, code := a.run("@mcp"); code != 0 {
		a.t.Fatalf("@mcp: %d %s", code, out)
	}
	opened := make(chan error, 1)
	var in *os.File
	var out *os.File
	go func() {
		var err error
		if in, err = os.OpenFile(filepath.Join(a.dir, "mcp.in"), os.O_WRONLY, 0); err == nil {
			out, err = os.Open(filepath.Join(a.dir, "mcp.out"))
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		if err != nil {
			a.t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		a.t.Fatal("the MCP server never opened its pipes")
	}
	a.t.Cleanup(func() { in.Close(); out.Close() })
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 64<<20)
	m := &stdioMCP{t: a.t, in: in, out: sc}
	id := m.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "1"}})
	m.reply(id)
	m.notify("notifications/initialized")
	return m
}

func (a *fakeAgentCLI) exit() {
	if a.closed {
		return
	}
	a.closed = true
	a.in.Close()
	done := make(chan struct{})
	go func() { a.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		a.cmd.Process.Kill()
		<-done
	}
}

// orphanScript runs script as a session of its own whose parent has already exited, so
// that nothing the script starts has the test's ancestors as its own.
func orphanScript(t *testing.T, e *e2e, dir, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "setsid sh -c "+shellQuote(script)+" </dev/null >/dev/null 2>&1 &")
	cmd.Dir, cmd.Env = dir, e.env
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}

// waitForFile waits for the script that ends by creating name.
func waitForFile(t *testing.T, name string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(name); err == nil {
			return
		}
	}
	t.Fatalf("%s never appeared", name)
}

func browserSessionEnv(t *testing.T) (*e2e, string, *fakeMac) {
	t.Helper()
	e := newE2E(t)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	var ws struct{ ID string }
	root := filepath.Join(e.base, "home", "session-tabs")
	os.MkdirAll(root, 0755)
	if status := e.project("session-tabs", []string{root}, &ws); status != http.StatusOK {
		t.Fatalf("project: %d", status)
	}
	return e, ws.ID, startFakeMac(t, e, ws.ID)
}

func TestE2EBrowserExternalAgentKeepsItsTabsAcrossCommands(t *testing.T) {
	t.Parallel()
	e, ws, mac := browserSessionEnv(t)
	a := startFakeAgentCLI(t, e, ws, "a")

	// Command 1 opens a page, command 2 (another bash -c, another session) uses it.
	if out, code := a.browser("open", "https://a.example/"); code != 0 || !strings.Contains(out, `"id":"t1"`) {
		t.Fatalf("open: %d %s", code, out)
	}
	if out, code := a.browser("--tab", "t1", "snapshot"); code != 0 || !strings.Contains(out, "heading") {
		t.Fatalf("snapshot in the next command: %d %s", code, out)
	}
	if opens := mac.seen("open"); len(opens) != 1 || opens[0].Owner != "session:"+a.key() {
		t.Fatalf("the page is owned by %+v, want the CLI %q", opens, "session:"+a.key())
	}

	// The CLI's MCP server is the same caller: it uses the page the CLI opened.
	mcp := a.mcp()
	id := mcp.request("tools/call", map[string]any{"name": "browser_snapshot", "arguments": map[string]any{"tab": "t1"}})
	if text, isErr := toolText(t, mcp.reply(id)); isErr {
		t.Fatalf("MCP snapshot of the CLI's page: %s", text)
	}

	// Another CLI, started from the same shell, is another Agent: it cannot
	// operate that page, and its own page is its own.
	b := startFakeAgentCLI(t, e, ws, "b")
	if a.key() == b.key() {
		t.Fatal("two CLIs have one key")
	}
	out, code := b.browser("--tab", "t1", "snapshot")
	if code == 0 || !strings.Contains(out, "这个标签属于别的会话或用户") {
		t.Fatalf("another Agent operated the page: %d %s", code, out)
	}
	if out, code := b.browser("open", "https://b.example/"); code != 0 || !strings.Contains(out, `"id":"t2"`) {
		t.Fatalf("open by the other Agent: %d %s", code, out)
	}
	if opens := mac.seen("open"); len(opens) != 2 || opens[1].Owner != "session:"+b.key() {
		t.Fatalf("the second page is owned by %+v, want %q", opens, "session:"+b.key())
	}
	if out, code := b.browser("--tab", "t2", "snapshot"); code != 0 {
		t.Fatalf("the other Agent cannot use its own page: %d %s", code, out)
	}
	if out, code := a.browser("--tab", "t2", "snapshot"); code == 0 || !strings.Contains(out, "这个标签属于别的会话或用户") {
		t.Fatalf("the first Agent operated the other's page: %d %s", code, out)
	}
}

func TestE2EBrowserExternalMCPPageIsUsableFromCLI(t *testing.T) {
	t.Parallel()
	e, ws, mac := browserSessionEnv(t)
	a := startFakeAgentCLI(t, e, ws, "mcp-first")
	mcp := a.mcp()
	id := mcp.request("tools/call", map[string]any{"name": "browser_open", "arguments": map[string]any{"url": "https://mcp.example/"}})
	if text, isErr := toolText(t, mcp.reply(id)); isErr {
		t.Fatalf("MCP open: %s", text)
	}
	if opens := mac.seen("open"); len(opens) != 1 || opens[0].Owner != "session:"+a.key() {
		t.Fatalf("the MCP page is owned by %+v, want the CLI %q", opens, "session:"+a.key())
	}
	if out, code := a.browser("--tab", "t1", "snapshot"); code != 0 || !strings.Contains(out, "heading") {
		t.Fatalf("CLI use of the MCP's page: %d %s", code, out)
	}
}

// Nothing of an Agent CLI is above a command typed into an ordinary terminal:
// its key stays the terminal's shell, the same for every command typed into it.
// A command left running after its shell is gone has no such shell and used to
// be refused.
func TestE2EBrowserOrdinaryTerminalAndBackgroundCommands(t *testing.T) {
	t.Parallel()
	e, ws, mac := browserSessionEnv(t)
	dir := filepath.Join(e.base, "terminal")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cli := func(args ...string) string { return externalBrowserLine(e, ws, args...) }

	// The shell types two commands, one after the other.
	orphanScript(t, e, dir, `echo "$$:$(awk '{print $22}' /proc/$$/stat)" > shell-key
`+cli("open", "https://typed.example/")+` > open.out 2>&1
`+cli("--tab", "t1", "snapshot")+` > snapshot.out 2>&1; echo $? > snapshot.code
touch typed.done`)
	waitForFile(t, filepath.Join(dir, "typed.done"))
	shell := strings.TrimSpace(readTestFile(t, filepath.Join(dir, "shell-key")))
	if out := readTestFile(t, filepath.Join(dir, "open.out")); !strings.Contains(out, `"id":"t1"`) {
		t.Fatalf("typed open: %s", out)
	}
	if code := strings.TrimSpace(readTestFile(t, filepath.Join(dir, "snapshot.code"))); code != "0" {
		t.Fatalf("typed snapshot exit %s: %s", code, readTestFile(t, filepath.Join(dir, "snapshot.out")))
	}
	opens := mac.seen("open")
	if len(opens) != 1 || opens[0].Owner != "session:"+shell {
		t.Fatalf("a typed command is owned by %+v, want its shell %q", opens, "session:"+shell)
	}

	// A command left in the background outlives its shell: it is not refused.
	orphanScript(t, e, dir, cli("open", "https://later.example/")+" > bg.out 2>&1 &\nexit 0")
	for deadline := time.Now().Add(20 * time.Second); len(mac.seen("open")) < 2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("a background command was refused: %s", readTestFile(t, filepath.Join(dir, "bg.out")))
		}
	}
	opens = mac.seen("open")
	if !strings.HasPrefix(opens[1].Owner, "session:") || opens[1].Owner == opens[0].Owner {
		t.Fatalf("background command owner %q, typed command owner %q", opens[1].Owner, opens[0].Owner)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The tabs of an external Agent go when its CLI does, as an Agent's do when its
// terminal closes; the tabs of one still running stay.
func TestE2EBrowserExternalAgentTabsGoWithTheCLI(t *testing.T) {
	t.Parallel()
	e, ws, _ := browserSessionEnv(t)
	gone := startFakeAgentCLI(t, e, ws, "gone")
	stays := startFakeAgentCLI(t, e, ws, "stays")
	if out, code := gone.browser("open", "https://gone.example/"); code != 0 {
		t.Fatalf("open: %d %s", code, out)
	}
	if out, code := stays.browser("open", "https://stays.example/"); code != 0 {
		t.Fatalf("open: %d %s", code, out)
	}
	tabs := func() map[string]string {
		var st struct {
			Tabs []struct{ ID, Owner string }
		}
		if c := e.api(http.MethodGet, "/api/browser/tabs?ws="+ws, nil, &st); c != http.StatusOK {
			t.Fatalf("tabs: %d", c)
		}
		out := map[string]string{}
		for _, tab := range st.Tabs {
			out[tab.ID] = tab.Owner
		}
		return out
	}
	if got := tabs(); len(got) != 2 || got["t1"] != "session:"+gone.key() || got["t2"] != "session:"+stays.key() {
		t.Fatalf("tabs before: %v", got)
	}
	gone.exit()
	// The daemon looks every 20 seconds.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		got := tabs()
		if len(got) == 1 && got["t2"] == "session:"+stays.key() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tabs after the CLI exited: %v", got)
		}
	}
}
