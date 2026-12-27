package ptyd

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/herdrcore"
	"loom/internal/peercred"
	"loom/internal/procid"
	"loom/internal/procsig"
	"loom/internal/testisolate"
	"time"
)

// The daemon under test runs as a separate process (this test binary
// re-executed), like the real `loomd ptyd`, so clients can come and go.
func TestMain(m *testing.M) {
	IgnoreOuterScopeForTest()
	providers.IgnoreOuterTermScopeForTest()
	// In-process fixtures and the re-exec'd daemon both mirror loomd ptyd:
	// an inherited ignore must not reach any terminal children.
	procsig.Absorb(syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE)
	if socket := os.Getenv("LOOM_PTYD_TEST_SOCKET"); socket != "" {
		s := NewServer()
		if sh := os.Getenv("LOOM_PTYD_TEST_SHELL"); sh != "" {
			s.loginArgv = []string{sh, "-l"}
		}
		if err := s.Listen(socket); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(3)
		}
		s.Serve()
		os.Exit(0)
	}
	os.Exit(testisolate.Main(m.Run))
}

func shortTemp(t *testing.T) string {
	t.Helper()
	// Unix socket paths are limited to 108 bytes; t.TempDir can be longer.
	dir, err := os.MkdirTemp("/tmp", "loom-ptyd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func stopTestHCSocket(sock string) {
	owned := true
	cl, err := herdrcore.NewClient(herdrcore.ClientOptions{Socket: sock, Owned: &owned, AutoStart: false})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = cl.ServerStop(ctx)
}

// startDaemon runs a daemon process and returns a client and its process.
func startDaemon(t *testing.T, env ...string) (*Client, *exec.Cmd) {
	t.Helper()
	dir := shortTemp(t)
	socket := filepath.Join(dir, "state", SocketName)
	hcSocket := filepath.Join(dir, "state", "hc.sock")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), "LOOM_PTYD_TEST_SOCKET="+socket, "ARGO_HC_SOCKET="+hcSocket, "LOOM_RUN_ID=inherited-identity")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGKILL)
		cmd.Wait()
		stopTestHCSocket(hcSocket)
	})
	c := &Client{Socket: socket}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := c.Ping(); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
	}
	return c, cmd
}

// readUntil reads a stream until its output contains want.
func readUntil(t *testing.T, s *Stream, want string) (string, []Event) {
	t.Helper()
	var out bytes.Buffer
	var events []Event
	done := make(chan error, 1)
	go func() {
		for {
			data, ev, err := s.Next()
			if err != nil {
				done <- err
				return
			}
			if ev != nil {
				events = append(events, *ev)
				if want == "" && ev.Type == "exit" {
					done <- nil
					return
				}
				continue
			}
			out.Write(data)
			if want != "" && strings.Contains(out.String(), want) {
				done <- nil
				return
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream ended before %q: %v; output %q", want, err, out.String())
		}
	case <-time.After(5 * time.Second):
		s.Close()
		<-done
		t.Fatalf("timed out waiting for %q; output %q", want, out.String())
	}
	return out.String(), events
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestTerminalDropsInheritedNoColor(t *testing.T) {
	t.Parallel()
	// ptyd may be long-lived with NO_COLOR inherited from its own launcher;
	// a terminal it creates must not pass that marker to the native CLI.
	// Login exports are extras too: neither they nor NO_COLOR may replace the
	// physical xterm's own color declarations or unrelated caller variables.
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"empty overrides", []string{"NO_COLOR=1", "TERM=dumb", "COLORTERM="}},
		{"conflicting overrides", []string{"NO_COLOR=1", "TERM=vt100", "COLORTERM=0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := startDaemon(t, "NO_COLOR=1", "TERM=dumb", "COLORTERM=")
			cwd := shortTemp(t)
			info, err := c.Create(CreateSpec{WS: "ws1", CWD: cwd, Cols: 80, Rows: 24, Env: append([]string{"KEEP_ME=preserved"}, tc.env...),
				Command: []string{"/bin/sh", "-c", `printf 'no_color=%s term=%s colorterm=%s keep=%s\n' "${NO_COLOR-unset}" "$TERM" "$COLORTERM" "$KEEP_ME"`}})
			if err != nil {
				t.Fatal(err)
			}
			s, _, err := c.Attach(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			out, _ := readUntil(t, s, "no_color=unset term=xterm-256color colorterm=truecolor keep=preserved")
			if strings.Contains(out, "NO_COLOR=") {
				t.Fatalf("NO_COLOR reached the terminal: %q", out)
			}
		})
	}
}

func TestTerminalDropsTheLaunchingTerminal(t *testing.T) {
	t.Parallel()
	// Started from an Orca pane (OSC-1): that pane's hook coordinates and
	// terminal identity must not reach any terminal, whether or not the
	// client sends hostenv.Overrides.
	c, _ := startDaemon(t, "ORCA_PANE_KEY=pane", "ORCA_AGENT_HOOK_PORT=32509", "ORCA_AGENT_HOOK_TOKEN=secret",
		"ORCA_AGENT_PANE=pane", "ORCA_FUTURE_NAME=1", "TERM_PROGRAM=Orca", "TERM_PROGRAM_VERSION=1.4.240",
		"HISTFILE=/orca/terminal-history/pane/bash_history", "BROWSER=orca open-url --url %s", "KEEP_ME=1")
	cwd := shortTemp(t)
	show := []string{"/bin/sh", "-c", `env | grep -E '^(ORCA_|TERM_PROGRAM|HISTFILE=/orca|BROWSER=|KEEP_ME=)' | sort | tr '\n' ' '; echo END`}
	for _, viaClient := range []bool{false, true} {
		spec := CreateSpec{WS: "ws1", CWD: cwd, Cols: 200, Rows: 24, Command: show}
		var info Info
		if viaClient {
			var err error
			if info, err = c.Create(spec); err != nil {
				t.Fatal(err)
			}
		} else {
			resp, err := c.call(Request{Op: "create", Spec: &spec})
			if err != nil {
				t.Fatal(err)
			}
			info = *resp.Terminal
		}
		s, _, err := c.Attach(info.ID)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := readUntil(t, s, "END")
		s.Close()
		if got := strings.TrimSpace(out); got != "KEEP_ME=1 TERM_PROGRAM=Argo END" {
			t.Fatalf("client=%v: terminal environment %q", viaClient, got)
		}
	}
}

// FT64-01: a ptyd started from an Orca pane inherits that pane's HISTFILE;
// a new login bash must use its own (the rc's, else bash's default), never
// the Orca pane's history file, with or without loomd's overrides.
func TestLoginShellKeepsItsOwnHistfile(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	base := shortTemp(t)
	home, state := filepath.Join(base, "home"), filepath.Join(base, "state")
	os.MkdirAll(home, 0700)
	t.Setenv("HOME", home) // Client.Create's override reads it, as loomd's does
	c, _ := startDaemon(t, "HOME="+home, "XDG_STATE_HOME="+state, "LOOM_PTYD_TEST_SHELL=/bin/bash",
		"HISTFILE=/x/.config/orca/terminal-history/c470/bash_history")
	for _, tc := range []struct {
		name, rc, want string
	}{
		{"no rc", "PS1='$ '\n", filepath.Join(home, ".bash_history")},
		{"rc sets it", "PS1='$ '\nHISTFILE=~/mine\n", filepath.Join(home, "mine")},
	} {
		os.WriteFile(filepath.Join(home, ".bash_profile"), []byte(tc.rc), 0600)
		for _, viaClient := range []bool{false, true} {
			spec := CreateSpec{WS: "ws1", CWD: home, Cols: 200, Rows: 24}
			var info Info
			if viaClient {
				var err error
				if info, err = c.Create(spec); err != nil {
					t.Fatal(err)
				}
			} else {
				resp, err := c.call(Request{Op: "create", Spec: &spec})
				if err != nil {
					t.Fatal(err)
				}
				info = *resp.Terminal
			}
			s, _, err := c.Attach(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			s.Write([]byte("echo HF=[$HISTFILE]\n"))
			readUntil(t, s, "HF=["+tc.want+"]")
			s.Close()
			c.Kill(info.ID)
		}
	}
}

func TestTerminalSurvivesClientsAndReplays(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	info, err := c.Create(CreateSpec{WS: "ws1", CWD: cwd, Command: []string{"/bin/sh"}, Cols: 100, Rows: 30, Agent: []byte(`{"run":"r1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !info.Alive || info.WS != "ws1" || info.Cols != 100 || info.PID <= 0 || string(info.Agent) != `{"run":"r1"}` {
		t.Fatalf("created: %+v", info)
	}
	// The first "serve" attaches, types, sees the output, then goes away
	// without saying goodbye.
	s1, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Write([]byte("echo loom-$((40+2)) $TERM $COLORTERM ${LOOM_RUN_ID:-clean}\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, s1, "loom-42 xterm-256color truecolor clean")
	s1.Close()

	// A second client (a restarted serve) reattaches and gets the screen back.
	s2, again, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	out, _ := readUntil(t, s2, "loom-42 xterm-256color truecolor clean")
	if !strings.Contains(out, "echo loom-") {
		t.Fatalf("replay lacks the typed command: %q", out)
	}
	if !again.Alive || !alive(info.PID) {
		t.Fatalf("terminal died with its client: %+v", again)
	}
	// Two clients at once both see new output.
	s3, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	readUntil(t, s3, "loom-42")
	if err := c.Input(info.ID, []byte("echo both-$((1+1))\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, s2, "both-2")
	readUntil(t, s3, "both-2")
}

func TestKillVerifiedRejectsStaleIdentityAndAttachedOrphan(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	info, err := c.Create(CreateSpec{WS: "gone", CWD: shortTemp(t), Command: []string{"/bin/sh", "-c", "sleep 60"}})
	if err != nil {
		t.Fatal(err)
	}
	start := procid.Start(info.PID)
	if start == "" {
		t.Fatal("shell has no process start identity")
	}
	stream, attached, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if attached.Clients != 1 {
		t.Fatalf("attached clients = %d, want 1", attached.Clients)
	}
	if err := c.KillVerified(info.ID, info.PID, start, true); !IdentityChanged(err) {
		stream.Close()
		t.Fatalf("attached orphan was not protected: %v", err)
	}
	stream.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		current, err := c.Get(info.ID)
		if err == nil && current.Clients == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("client did not detach: %+v %v", current, err)
		}
	}
	if err := c.KillVerified(info.ID, info.PID, "stale-start", false); !IdentityChanged(err) {
		t.Fatalf("stale start was accepted: %v", err)
	}
	if current, err := c.Get(info.ID); err != nil || !current.Alive {
		t.Fatalf("refused kill ended terminal: %+v %v", current, err)
	}
	if err := c.KillVerified(info.ID, info.PID, start, true); err != nil {
		t.Fatal(err)
	}
}

func TestExitKeepsCodeAndScreenUntilKilled(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	events, err := c.Subscribe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh", "-c", "printf '\\033]0;my title\\007'; echo bye; exit 7"}})
	if err != nil {
		t.Fatal(err)
	}
	var sawCreated, sawTitle, sawExit bool
	for deadline := time.After(5 * time.Second); !sawExit; {
		select {
		case ev := <-events:
			switch {
			case ev.Type == "created" && ev.ID == info.ID:
				sawCreated = true
			case ev.Type == "title" && ev.ID == info.ID && ev.Title == "my title":
				sawTitle = true
			case ev.Type == "exit" && ev.ID == info.ID:
				sawExit = true
				if ev.Code == nil || *ev.Code != 7 {
					t.Fatalf("exit event: %+v", ev)
				}
			}
		case <-deadline:
			t.Fatal("no exit event")
		}
	}
	if !sawCreated || !sawTitle {
		t.Fatalf("events: created=%v title=%v", sawCreated, sawTitle)
	}
	got, err := c.Get(info.ID)
	if err != nil || got.Alive || got.ExitCode == nil || *got.ExitCode != 7 || got.Title != "my title" {
		t.Fatalf("after exit: %+v %v", got, err)
	}
	s, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, evs := readUntil(t, s, "")
	s.Close()
	if !strings.Contains(out, "bye") || len(evs) == 0 || evs[len(evs)-1].Type != "exit" {
		t.Fatalf("attach after exit: %q %+v", out, evs)
	}
	if err := c.Kill(info.ID); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := c.Get(info.ID); NotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("killed terminal is still listed")
		}
	}
}

func TestKillHangsUpThenKills(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	// The shell ignores SIGHUP, so only the SIGKILL 3 s later ends it.
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh", "-c", "trap '' HUP; echo ready; while :; do sleep 1; done"}})
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	readUntil(t, s, "ready")
	s.Close()
	start := time.Now()
	if err := c.Kill(info.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if !alive(info.PID) {
		t.Fatal("a process ignoring SIGHUP died before the grace period")
	}
	for alive(info.PID) {
		if time.Since(start) > 6*time.Second {
			t.Fatal("process survived SIGKILL")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if d := time.Since(start); d < 2500*time.Millisecond {
		t.Fatalf("killed after %v, before the 3 s grace", d)
	}
}

func TestRenamePinsTitleAndResize(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "sh" {
		t.Fatalf("default title %q", info.Title)
	}
	if err := c.Rename(info.ID, "build\x1b[31m"); err != nil {
		t.Fatal(err)
	}
	if err := c.Input(info.ID, []byte("printf '\\033]2;osc\\007'; stty size\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.Resize(info.ID, 132, 40); err != nil {
		t.Fatal(err)
	}
	if err := c.Input(info.ID, []byte("stty size\n")); err != nil {
		t.Fatal(err)
	}
	s, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	readUntil(t, s, "40 132")
	got, _ := c.Get(info.ID)
	if got.Title != "build[31m" || got.Cols != 132 || got.Rows != 40 {
		t.Fatalf("after rename/resize: %+v", got)
	}
	if err := c.Resize(info.ID, 0, 0); err == nil {
		t.Fatal("invalid size accepted")
	}
}

func TestAutoTitleStaysUnpinned(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	info, err := c.Create(CreateSpec{
		CWD:       shortTemp(t),
		Command:   []string{"/bin/sh", "-c", "printf '\\033]0;native title\\007'; sleep 30"},
		AutoTitle: "OpenCode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if info.Title != "OpenCode" || info.Pinned {
		t.Fatalf("initial automatic title: %+v", info)
	}
	var got Info
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got, err = c.Get(info.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Title == "native title" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("OSC did not replace the automatic title: %+v", got)
		}
	}
	if got.Pinned {
		t.Fatalf("OSC title became a user pin: %+v", got)
	}
	if err := c.Rename(info.ID, "argo"); err != nil {
		t.Fatal(err)
	}
	if got, err = c.Get(info.ID); err != nil || got.Title != "argo" || !got.Pinned {
		t.Fatalf("manual title: %+v %v", got, err)
	}
	if err := c.Rename(info.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got, err = c.Get(info.ID); err != nil || got.Title != "OpenCode" || got.Pinned {
		t.Fatalf("cleared manual title: %+v %v", got, err)
	}
}

func TestSecondDaemonRefusesAndVersionIsChecked(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	s := NewServer()
	if err := s.Listen(c.Socket); err != ErrRunning {
		t.Fatalf("second daemon: %v", err)
	}
	info, err := os.Stat(c.Socket)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket mode %v %v", info.Mode(), err)
	}
	dir, _ := os.Stat(filepath.Dir(c.Socket))
	if dir.Mode().Perm() != 0700 {
		t.Fatalf("socket dir mode %v", dir.Mode())
	}
	conn, err := (&Client{Socket: c.Socket}).dialRaw()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	WriteJSON(conn, Request{Op: "hello", Version: Version + 1})
	var resp Response
	if err := readJSON(conn, &resp); err != nil || resp.OK {
		t.Fatalf("wrong version accepted: %+v %v", resp, err)
	}
}

func TestPeerAllowedOnlySameUID(t *testing.T) {
	t.Parallel()
	uid := os.Getuid()
	if !peercred.SameUID(uint32(uid), uid) {
		t.Fatal("same uid refused")
	}
	if peercred.SameUID(uint32(uid+1), uid) {
		t.Fatal("other uid accepted")
	}
	if peercred.SameUID(0, uid) && uid != 0 {
		t.Fatal("root peer accepted for a normal user")
	}
	if peercred.Check(nil, uid) == nil {
		t.Fatal("missing credentials accepted")
	}
}

func TestRingKeepsTheLatestBytes(t *testing.T) {
	t.Parallel()
	r := newRing(8)
	r.Write([]byte("abc"))
	if string(r.Bytes()) != "abc" {
		t.Fatal(string(r.Bytes()))
	}
	r.Write([]byte("defghij"))
	if string(r.Bytes()) != "cdefghij" {
		t.Fatal(string(r.Bytes()))
	}
	r.Write([]byte("0123456789"))
	if string(r.Bytes()) != "23456789" {
		t.Fatal(string(r.Bytes()))
	}
	r.Write([]byte("x"))
	if string(r.Bytes()) != "3456789x" {
		t.Fatal(string(r.Bytes()))
	}
}

func TestTitleParserAcrossChunks(t *testing.T) {
	t.Parallel()
	p := newVT()
	feed := func(s string) (string, bool) {
		p.Feed([]byte(s))
		return p.title, p.hasTitle
	}
	if _, ok := feed("hello \x1b]0;par"); ok {
		t.Fatal("partial title reported")
	}
	if title, ok := feed("t one\x07 more"); !ok || title != "part one" {
		t.Fatalf("%q %v", title, ok)
	}
	if title, ok := feed("\x1b]2;second\x1b\\"); !ok || title != "second" {
		t.Fatalf("%q %v", title, ok)
	}
	if _, ok := feed("\x1b]8;;http://x\x07link\x1b]8;;\x07"); ok {
		t.Fatal("hyperlink OSC taken as a title")
	}
	if title, ok := feed("\x1b]0;a\x01b\x07"); !ok || title != "ab" {
		t.Fatalf("controls kept: %q", title)
	}
}

func (c *Client) dialRaw() (net.Conn, error) { return net.Dial("unix", c.Socket) }

func TestCwdNowFollowsTheForegroundProcessAndContextIsKept(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	dir := shortTemp(t)
	sub := filepath.Join(dir, "sub")
	other := filepath.Join(dir, "other")
	os.MkdirAll(sub, 0755)
	os.MkdirAll(other, 0755)
	info, err := c.Create(CreateSpec{WS: "w", CWD: dir, Command: []string{"/bin/sh"}, Context: "root:" + dir})
	if err != nil {
		t.Fatal(err)
	}
	if info.Context != "root:"+dir || info.CwdNow != dir {
		t.Fatalf("created: %+v", info)
	}
	s, _, err := c.Attach(info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitCwd := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			got, err := c.Get(info.ID)
			if err == nil && got.CwdNow == want {
				if got.CWD != dir || got.Context != "root:"+dir {
					t.Fatalf("start cwd or context changed: %+v", got)
				}
				return
			}
		}
		got, _ := c.Get(info.ID)
		t.Fatalf("cwdNow %q, want %q", got.CwdNow, want)
	}
	// The shell cd'ed: its own directory.
	s.Write([]byte("cd sub; echo cd-done\n"))
	readUntil(t, s, "cd-done")
	waitCwd(sub)
	// A foreground program started elsewhere: its directory, then the
	// shell's again once it ends.
	s.Write([]byte("(cd ../other && exec sleep 2)\n"))
	waitCwd(other)
	waitCwd(sub)
	list, err := c.List()
	if err != nil || len(list) != 1 || list[0].CwdNow != sub {
		t.Fatalf("list: %+v %v", list, err)
	}
	// After exit the start directory is reported.
	s.Write([]byte("exit 0\n"))
	readUntil(t, s, "")
	if got, _ := c.Get(info.ID); got.CwdNow != dir {
		t.Fatalf("exited: %+v", got)
	}
}

func TestScreenRebuildsTheVisibleRowsAndCursor(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	info, err := c.Create(CreateSpec{CWD: shortTemp(t), Command: []string{"/bin/sh", "-c", "printf 'hello\\n❯ draft'; sleep 5"}, Cols: 40, Rows: 6})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Kill(info.ID)
	deadline := time.Now().Add(5 * time.Second)
	for {
		sc, err := c.Screen(info.ID)
		if err == nil && len(sc.Lines) > 1 && strings.HasPrefix(sc.Lines[1], "❯ draft") {
			if sc.Lines[0] != "hello" || sc.CursorY != 1 || sc.CursorX != 7 {
				t.Fatalf("screen = %+v", sc)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("screen never showed the output: %+v %v", sc, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A job that ignores SIGHUP and outlives its shell (same process group) is
// hung up and then killed, not left behind when the terminal is closed.
func TestLeaderExitEndsTheRestOfTheProcessGroup(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("needs perl to start a job that ignores SIGHUP")
	}
	c, _ := startDaemon(t)
	cwd := shortTemp(t)
	pidFile := filepath.Join(cwd, "job.pid")
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh", "-c", `perl -e '$SIG{HUP}="IGNORE"; open F, ">job.pid"; print F $$; close F; exec "sleep", "600"' & while [ ! -s job.pid ]; do sleep 0.05; done; exit 0`}})
	if err != nil {
		t.Fatal(err)
	}
	var job int
	for deadline := time.Now().Add(5 * time.Second); job == 0; time.Sleep(50 * time.Millisecond) {
		b, _ := os.ReadFile(pidFile)
		job, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		if time.Now().After(deadline) {
			t.Fatal("job did not start")
		}
	}
	t.Cleanup(func() { syscall.Kill(job, syscall.SIGKILL) })
	_ = info
	start := time.Now()
	for alive(job) {
		if time.Since(start) > 8*time.Second {
			t.Fatal("a SIGHUP-ignoring job outlived its shell")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestListProbesTerminalsConcurrentlyAndSorts(t *testing.T) {
	t.Parallel()
	s := NewServer()
	s.backend = nil

	// Empty list preserves non-nil slice for JSON [].
	empty := s.request(Request{Op: "list"})
	if !empty.OK || empty.Terminals == nil || len(empty.Terminals) != 0 {
		t.Fatalf("empty list = %+v", empty)
	}

	const total = 12
	var cur, peak atomic.Int32
	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < total; i++ {
		id := "t" + strconv.Itoa(i)
		dir := "/work/" + id
		s.terms[id] = &terminal{
			meta: Info{
				ID:      id,
				CWD:     "/start",
				Alive:   true,
				Created: base.Add(time.Duration(total-i) * time.Second),
			},
			cwd: cwdLookup{
				proc: func(int) string {
					n := cur.Add(1)
					for {
						prev := peak.Load()
						if n <= prev || peak.CompareAndSwap(prev, n) {
							break
						}
					}
					time.Sleep(15 * time.Millisecond)
					cur.Add(-1)
					return dir
				},
			},
		}
	}
	// A removing terminal must be excluded by both list and lookup.
	s.terms["removing"] = &terminal{
		meta:     Info{ID: "removing", Alive: true, Created: base},
		removing: true,
	}

	if _, err := s.lookup("removing"); err == nil {
		t.Fatal("lookup returned removing terminal")
	}
	if _, err := s.lookup("missing"); err == nil {
		t.Fatal("lookup returned missing terminal")
	}
	if got, err := s.lookup("t0"); err != nil || got.meta.ID != "t0" {
		t.Fatalf("lookup(t0) = %v, %v", got, err)
	}

	resp := s.request(Request{Op: "list"})
	if !resp.OK || len(resp.Terminals) != total {
		t.Fatalf("list = ok:%v len:%d err:%q", resp.OK, len(resp.Terminals), resp.Error)
	}
	if p := peak.Load(); p < 2 || p > 8 {
		t.Fatalf("peak concurrent list probes = %d, want in [2, 8]", p)
	}
	for i, info := range resp.Terminals {
		wantID := "t" + strconv.Itoa(total-1-i)
		if info.ID != wantID || info.CwdNow != "/work/"+wantID {
			t.Fatalf("index %d: got id=%q cwd=%q, want id=%q cwd=%q", i, info.ID, info.CwdNow, wantID, "/work/"+wantID)
		}
	}
}
