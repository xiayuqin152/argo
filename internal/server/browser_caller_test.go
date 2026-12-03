package server

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/procid"
)

// callerTree runs shell scripts as processes of the shape the browser gate has
// to tell apart; every pid a script writes with `echo $! > <name>` is read back.
type callerTree struct {
	t   *testing.T
	dir string
}

func newCallerTree(t *testing.T) *callerTree {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	// An Agent CLI is recognised by its command name: a shell started through a
	// symlink called claude is one, as far as the process table can tell.
	if err := os.Symlink(sh, filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	return &callerTree{t: t, dir: dir}
}

// agent starts a `claude` process running script and returns its pid.
func (c *callerTree) agent(script string) int {
	c.t.Helper()
	cmd := exec.Command(filepath.Join(c.dir, "claude"), "-c", script)
	cmd.Dir = c.dir
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	c.t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd.Process.Pid
}

// orphan runs script in a session of its own whose parent has already exited,
// so that none of the test's own ancestors (a real Agent running the tests,
// say) are ancestors of anything the script starts.
func (c *callerTree) orphan(script string) {
	c.t.Helper()
	cmd := exec.Command("sh", "-c", "setsid sh -c "+shQuote(script)+" &")
	cmd.Dir = c.dir
	if err := cmd.Run(); err != nil {
		c.t.Fatal(err)
	}
}

// pid waits for the pid a script wrote to name; the process is killed at the
// end of the test.
func (c *callerTree) pid(name string) int {
	c.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(filepath.Join(c.dir, name))
		if err != nil || !strings.HasSuffix(string(b), "\n") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			c.t.Fatalf("pid file %s: %q", name, b)
		}
		if st, ok := procid.StatMeta(pid); ok && st.Name != "sleep" {
			continue // wait for forked shell child to complete execve("sleep")
		}
		c.t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
		return pid
	}
	c.t.Fatalf("no pid in %s", name)
	return 0
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func sessionKeyOf(t *testing.T, pid int) string {
	t.Helper()
	p, ok := procid.Stat(pid)
	if !ok {
		t.Fatalf("process %d is gone", pid)
	}
	return browserSessionOf(p)
}

func gateSession(t *testing.T, e *env, pid int) (string, error) {
	t.Helper()
	req := control.Request{Method: "browser"}
	err := e.s.ControlGate(pid, &req)
	return req.Session, err
}

// An Agent CLI's Bash tool runs every command in a session of its own, so the
// session's first process says which command it is, never which Agent. The
// external caller's key is the Agent CLI: the same for every command it runs,
// for the MCP servers it started and for a subagent's commands, different for
// another CLI, including one started later from the same shell.
func TestBrowserSessionKeyIsTheAgentCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := newCallerTree(t)
	// Two Bash-tool commands (each a session leader of its own), and an MCP
	// server that stays in the CLI's session, all started by one `claude`.
	script := `setsid -w sh -c 'sleep 60 & echo $! > a-cmd1; wait' &
setsid -w sh -c 'sleep 60 & echo $! > a-cmd2; wait' &
sleep 60 & echo $! > a-mcp
wait`
	a := c.agent(script)
	cmd1, cmd2, mcp := c.pid("a-cmd1"), c.pid("a-cmd2"), c.pid("a-mcp")
	if sessionOf(t, cmd1) == sessionOf(t, cmd2) || sessionOf(t, cmd1) == sessionOf(t, mcp) {
		t.Fatal("the fixture's commands do not lead sessions of their own")
	}
	want := sessionKeyOf(t, a)
	for name, pid := range map[string]int{"first command": cmd1, "second command": cmd2, "MCP server": mcp} {
		if got, err := gateSession(t, e, pid); err != nil || got != want {
			t.Errorf("%s: session %q (%v), want the CLI's %q", name, got, err, want)
		}
	}

	// Another CLI of the same engine, started by the same parent (so in the same
	// session, as a second `claude` typed into one shell is), is another Agent.
	b := c.agent(`setsid -w sh -c 'sleep 60 & echo $! > b-cmd; wait' &
sleep 60 & echo $! > b-mcp
wait`)
	bCmd, bMCP := c.pid("b-cmd"), c.pid("b-mcp")
	other := sessionKeyOf(t, b)
	if other == want {
		t.Fatal("two CLIs got one key")
	}
	for name, pid := range map[string]int{"command": bCmd, "MCP server": bMCP} {
		if got, err := gateSession(t, e, pid); err != nil || got != other {
			t.Errorf("second CLI's %s: session %q (%v), want %q", name, got, err, other)
		}
	}
	// And the first CLI's callers are still the first CLI's.
	if got, _ := gateSession(t, e, cmd1); got != want {
		t.Errorf("first CLI's command moved to %q after the second CLI started", got)
	}

	// A CLI started after the first one has exited is not the first one either.
	syscall.Kill(a, syscall.SIGKILL)
	next := c.agent(`setsid -w sh -c 'sleep 60 & echo $! > c-cmd; wait' &
wait`)
	nextCmd := c.pid("c-cmd")
	if got, err := gateSession(t, e, nextCmd); err != nil || got != sessionKeyOf(t, next) || got == want || got == other {
		t.Errorf("third CLI's command: session %q (%v), want its own %q, not %q or %q", got, err, sessionKeyOf(t, next), want, other)
	}
}

// Without an Agent ancestor (a command typed into an ordinary terminal) the key
// is the session's first process, as it was: the user's shell, the same for
// every command typed into it.
func TestBrowserSessionKeyOfAnOrdinaryTerminalIsItsShell(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := newCallerTree(t)
	c.orphan(`sh -c 'sleep 60 & echo $! > t-cmd1; wait' &
sh -c 'sleep 60 & echo $! > t-cmd2; wait' &
wait`)
	cmd1, cmd2 := c.pid("t-cmd1"), c.pid("t-cmd2")
	shell, ok := procid.Stat(sessionOf(t, cmd1))
	if !ok {
		t.Fatal("the fixture's shell is gone")
	}
	want := browserSessionOf(shell)
	for name, pid := range map[string]int{"first command": cmd1, "second command": cmd2} {
		if got, err := gateSession(t, e, pid); err != nil || got != want {
			t.Errorf("%s: session %q (%v), want the shell's %q", name, got, err, want)
		}
	}
}

// A command that outlives the shell that started it has no first process to
// name. It used to be refused; now its key is the outermost live process of its
// own session, else the process itself. Never the process that adopted it
// (init or a user service manager), which every orphan has in common.
func TestBrowserSessionKeyAfterTheFirstProcessExited(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := newCallerTree(t)
	// Commands of one live script, whose session leader has exited: two it runs
	// itself and two it runs through subshells, which come and go with each call;
	// and a lone command whose whole session is gone but itself.
	c.orphan(`sh -c 'sleep 60 & echo $! > g-cmd1; sleep 60 & echo $! > g-cmd2
(sleep 60 & echo $! > g-sub1; wait) &
(sleep 60 & echo $! > g-sub2; wait) &
wait' &
exit 0`)
	c.orphan(`sleep 60 & echo $! > lone
exit 0`)
	cmd1, cmd2, sub1, sub2, lone := c.pid("g-cmd1"), c.pid("g-cmd2"), c.pid("g-sub1"), c.pid("g-sub2"), c.pid("lone")
	// Each script exits right after it starts its commands, which is not
	// before the pid files exist: the leaders' exit is waited for, not assumed.
	for _, pid := range []int{cmd1, cmd2, sub1, sub2, lone} {
		leader := sessionOf(t, pid)
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, ok := procid.Stat(leader); !ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the fixture's session leader of %d is still there", pid)
			}
		}
	}
	script, ok := procid.Stat(cmd1)
	if !ok {
		t.Fatal("the fixture's script is gone")
	}
	scriptKey := browserSessionOf(mustStat(t, script.PPID))
	for name, pid := range map[string]int{"first command": cmd1, "second command": cmd2, "command in a subshell": sub1, "another one": sub2} {
		if got, err := gateSession(t, e, pid); err != nil || got != scriptKey {
			t.Errorf("%s: session %q (%v), want the script's %q", name, got, err, scriptKey)
		}
	}
	got, err := gateSession(t, e, lone)
	if err != nil || got != sessionKeyOf(t, lone) {
		t.Errorf("lone command: session %q (%v), want itself %q", got, err, sessionKeyOf(t, lone))
	}
	adopter := browserSessionOf(mustStat(t, mustStat(t, lone).PPID))
	if got == adopter || scriptKey == adopter {
		t.Errorf("an orphan was keyed by the process that adopted it: %q", adopter)
	}
	if got == scriptKey {
		t.Error("two unrelated orphans share a key")
	}
}

func sessionOf(t *testing.T, pid int) int { return mustStat(t, pid).Session }

func mustStat(t *testing.T, pid int) procid.Info {
	t.Helper()
	p, ok := procid.Stat(pid)
	if !ok {
		t.Fatalf("process %d is gone", pid)
	}
	return p
}

func TestBrowserSessionGone(t *testing.T) {
	if isolate(t) {
		return
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	key := sessionKeyOf(t, cmd.Process.Pid)
	if BrowserSessionGone(key) {
		t.Fatal("a live process is gone")
	}
	if !BrowserSessionGone(fmt.Sprintf("%d:%s", cmd.Process.Pid, "1")) {
		t.Error("a pid with another start is not gone")
	}
	cmd.Process.Kill()
	// Until it is reaped the process is a zombie: exited, though its pid is still taken.
	for deadline := time.Now().Add(10 * time.Second); !procid.Zombie(cmd.Process.Pid); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the killed process never exited")
		}
	}
	if !BrowserSessionGone(key) {
		t.Error("an exited process is not gone")
	}
	cmd.Wait()
	if !BrowserSessionGone(key) {
		t.Error("a reaped process is not gone")
	}
	for _, key := range []string{"", "x", "1:2", "0:5", "12:", "ab:cd"} {
		if BrowserSessionGone(key) {
			t.Errorf("%q is not a key this package made, and must be kept", key)
		}
	}
}
