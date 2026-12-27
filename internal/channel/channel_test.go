package channel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"loom/internal/peercred"
	"loom/internal/testisolate"
	"time"

	"loom/internal/control"
)

// fakeMac records announcements; deny refuses opens; onClose runs inside a
// Close (opMu held) when the Mac is told.
type fakeMac struct {
	mu      sync.Mutex
	ops     []string
	deny    error
	onClose func(name string)
}

func (f *fakeMac) Request(ctx context.Context, op string, args any) error {
	b, _ := json.Marshal(args)
	f.mu.Lock()
	f.ops = append(f.ops, op+" "+string(b))
	deny, onClose := f.deny, f.onClose
	f.mu.Unlock()
	if op == "channel.open" && deny != nil {
		return deny
	}
	if op == "channel.close" && onClose != nil {
		onClose(args.(map[string]string)["name"])
	}
	return nil
}

func (f *fakeMac) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ops...)
}

func (f *fakeMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), f.Request(ctx, op, args)
}

// fakeReverse dials a local address per channel name (the Mac's target).
type fakeReverse struct {
	mu      sync.Mutex
	targets map[string]string
	opened  []string
}

func (f *fakeReverse) OpenReverse(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	addr, ok := f.targets[name]
	f.opened = append(f.opened, name)
	f.mu.Unlock()
	if !ok {
		return nil, errors.New("Mac 没有连接")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (f *fakeReverse) set(name, addr string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets[name] = addr
}

type testEnv struct {
	m   *Manager
	mac *fakeMac
	rev *fakeReverse
	dir string
}

func newTestEnv(t *testing.T, version int) *testEnv {
	t.Helper()
	dir, err := os.MkdirTemp("", "lch")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	e := &testEnv{mac: &fakeMac{}, rev: &fakeReverse{targets: map[string]string{}}, dir: filepath.Join(dir, "channels")}
	e.m, err = New(Options{Dir: e.dir, Mac: e.mac, Reverse: e.rev, ADBVersion: func() (int, error) { return version, nil }, ADBTCP: freePort(t)})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.m.Shutdown)
	return e
}

// echoServer echoes every connection.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, _ := testisolate.Listener(t, nil)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// fakeADB is a minimal adb server: host:version, host:devices-l,
// host:transport*, tcp:<port> (an echo), shell: (an echo), and it records
// every request it got.
type fakeADB struct {
	addr    string
	version atomic.Int32
	mu      sync.Mutex
	got     []string
}

func (f *fakeADB) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.got...)
}

func newFakeADB(t *testing.T, version int) *fakeADB {
	t.Helper()
	ln, _ := testisolate.Listener(t, nil)
	t.Cleanup(func() { ln.Close() })
	f := &fakeADB{addr: ln.Addr().String()}
	f.version.Store(int32(version))
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeADB) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		req, err := readRequest(br)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.got = append(f.got, req)
		f.mu.Unlock()
		switch {
		case req == "host:version":
			v := fmt.Sprintf("%04x", f.version.Load())
			fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
			return
		case req == "host:devices-l":
			s := "R58M123 device usb:1-1 product:x model:Pixel\n"
			fmt.Fprintf(c, "OKAY%04x%s", len(s), s)
			return
		case req == "host:kill":
			c.Write([]byte("OKAY"))
			return
		case strings.HasPrefix(req, "host:transport"):
			c.Write([]byte("OKAY"))
		case strings.HasPrefix(req, "host"):
			c.Write([]byte("OKAY"))
			return
		default: // a device service: echo the raw stream
			c.Write([]byte("OKAY"))
			io.Copy(c, br)
			return
		}
	}
}

func mustSocketPath(t *testing.T, m *Manager, name string) string {
	t.Helper()
	p, err := m.SocketPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func dialUnix(t *testing.T, path string) net.Conn {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

func TestFromMacChannelForwards(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("mac-3000", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "mac-3000", Kind: FromMac, Target: "127.0.0.1:3000"})
	if err != nil {
		t.Fatal(err)
	}
	if got := e.mac.seen(); len(got) != 1 || !strings.HasPrefix(got[0], `channel.open {"name":"mac-3000","kind":"from-mac","target":"127.0.0.1:3000"}`) {
		t.Fatalf("announced %v", got)
	}
	c := dialUnix(t, info.Socket)
	defer c.Close()
	c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo %q %v", buf, err)
	}
	// Same spec again is the open channel; a different one is a conflict.
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-3000", Kind: FromMac, Target: "127.0.0.1:3000"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-3000", Kind: FromMac, Target: "127.0.0.1:3001"}); err == nil {
		t.Fatal("conflicting open accepted")
	}
}

func TestSocketPermissions(t *testing.T) {
	e := newTestEnv(t, 41)
	info, err := e.m.Open(context.Background(), Spec{Name: "mac-1", Kind: FromMac, Target: "localhost:1"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(info.Socket)
	if err != nil || st.Mode().Perm() != 0600 || st.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket %v %v", st.Mode(), err)
	}
	dir, err := os.Stat(e.dir)
	if err != nil || dir.Mode().Perm() != 0700 {
		t.Fatalf("dir %v %v", dir.Mode(), err)
	}
	b, err := os.Stat(filepath.Join(e.dir, "channels.json"))
	if err != nil || b.Mode().Perm() != 0600 {
		t.Fatalf("state file %v %v", b, err)
	}
}

func TestPeerAllowedOnlySameUID(t *testing.T) {
	uid := os.Getuid()
	if !peercred.SameUID(uint32(uid), uid) {
		t.Fatal("same uid refused")
	}
	if peercred.SameUID(uint32(uid+1), uid) {
		t.Fatal("other uid allowed")
	}
	if peercred.Check(nil, uid) == nil {
		t.Fatal("missing credentials allowed")
	}
}

// TestOtherUIDIsRefused runs the accept path as if loomd ran under another
// uid: every unix connection must be closed before reaching the Mac.
func TestOtherUIDIsRefused(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.uid = os.Getuid() + 1
	e.rev.set("mac-2", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "mac-2", Kind: FromMac, Target: "127.0.0.1:2"})
	if err != nil {
		t.Fatal(err)
	}
	c := dialUnix(t, info.Socket)
	defer c.Close()
	c.Write([]byte("x"))
	if n, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatalf("connection of another uid served (%d bytes)", n)
	}
	e.rev.mu.Lock()
	opened := len(e.rev.opened)
	e.rev.mu.Unlock()
	if opened != 0 {
		t.Fatal("another uid reached the reverse stream")
	}
}

// TestOtherUIDIsRefusedOnTCP is security audit M1: the 127.0.0.1 TCP
// listener used to serve any local user. A real loopback connection is
// checked as if loomd ran under another uid; it must be closed before it
// reaches the Mac, and the channel records why.
// Mutation: drop the *net.TCPConn case of checkPeer (accept TCP as before) → red.
func TestOtherUIDIsRefusedOnTCP(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.uid = os.Getuid() + 1
	e.rev.set("mac-3", echoServer(t))
	port := freePort(t)
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-3", Kind: FromMac, Target: "127.0.0.1:3", TCP: port}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write([]byte("x"))
	if n, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatalf("TCP connection of another uid served (%d bytes)", n)
	}
	e.rev.mu.Lock()
	opened := len(e.rev.opened)
	e.rev.mu.Unlock()
	if opened != 0 {
		t.Fatal("another uid reached the reverse stream over TCP")
	}
	if info, _ := e.m.Get("mac-3"); !strings.Contains(info.LastError, "不是本用户") {
		t.Fatalf("refusal not recorded: %+v", info)
	}
}

// BG90-02: a refused connection of another user stays on record, and in
// the log, after the channel serves its own user again: a later successful
// reverse stream clears LastError, not Refused. The log names the channel
// and the peer, once per minute however many arrive.
func TestRefusalOutlivesALaterConnection(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	e := newTestEnv(t, 41)
	e.m.uid = os.Getuid() + 1
	e.rev.set("mac-4", echoServer(t))
	port := freePort(t)
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-4", Kind: FromMac, Target: "127.0.0.1:4", TCP: port}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		c.Read(make([]byte, 1)) // returns once the refusal closed it
		c.Close()
	}
	up, err := e.m.reverse(context.Background(), "mac-4") // the user's own next connection
	if err != nil {
		t.Fatal(err)
	}
	up.Close()
	info, _ := e.m.Get("mac-4")
	if info.LastError != "" {
		t.Fatalf("a success leaves LastError %q", info.LastError)
	}
	if r := info.Refused; r == nil || r.Count != 2 || !strings.Contains(r.Reason, "不是本用户") || !strings.HasPrefix(r.Peer, "127.0.0.1:") || time.Since(r.Last) > time.Minute {
		t.Fatalf("refusal record after a success: %+v", info.Refused)
	}
	if lines := strings.Count(logged.String(), `channel "mac-4": refused`); lines != 1 || !strings.Contains(logged.String(), "from 127.0.0.1:") {
		t.Fatalf("log (%d refusal lines): %q", lines, logged.String())
	}
}

// A failed check is refused like a foreign peer, but says why (BG10 note).
func TestRefusalSaysWhy(t *testing.T) {
	if got := refusal(peercred.ErrForeign); !strings.Contains(got, "不是本用户") {
		t.Fatalf("foreign: %q", got)
	}
	if got := refusal(errors.New("peercred: sock_diag: protocol not supported")); !strings.Contains(got, "无法确认") || !strings.Contains(got, "sock_diag") {
		t.Fatalf("lookup error: %q", got)
	}
}

func TestMacRefusalLeavesNothing(t *testing.T) {
	e := newTestEnv(t, 41)
	e.mac.deny = &control.Error{Msg: "用户拒绝了 TCP 端口", Code: control.CodeFailed}
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-9", Kind: FromMac, Target: "127.0.0.1:9", TCP: freePort(t)}); err == nil {
		t.Fatal("refused open succeeded")
	}
	if _, err := os.Stat(mustSocketPath(t, e.m, "mac-9")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket left behind: %v", err)
	}
	if len(e.m.List()) != 0 {
		t.Fatal("refused channel listed")
	}
}

// freePort comes from the process's disjoint test chunk and stays reserved
// for this test until it ends. net.Listen(":0") used to hand the same ephemeral
// port to another test between this probe and EnablePhone's bind, which
// surfaced as "address already in use" under concurrent suites.
func freePort(t *testing.T) int {
	t.Helper()
	return testisolate.Port(t, nil)
}

func TestTCPListenerAndClose(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("web", echoServer(t))
	port := freePort(t)
	info, err := e.m.Open(context.Background(), Spec{Name: "web", Kind: FromMac, Target: "127.0.0.1:8080", TCP: port})
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write([]byte("tcp!"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "tcp!" {
		t.Fatalf("tcp echo %q %v", buf, err)
	}
	if err := e.m.Close(context.Background(), "web"); err != nil {
		t.Fatal(err)
	}
	// Live connections end with the channel, and the socket is gone.
	if _, err := c.Read(buf); err == nil {
		t.Fatal("connection survived close")
	}
	if _, err := os.Stat(info.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket after close: %v", err)
	}
	if _, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
		t.Fatal("tcp port still listening")
	}
	if got := e.mac.seen(); got[len(got)-1] != `channel.close {"name":"web"}` {
		t.Fatalf("close not announced: %v", got)
	}
}

func TestSpecChecks(t *testing.T) {
	bad := []Spec{
		{Name: "Bad_Name", Kind: FromMac, Target: "127.0.0.1:1"},
		{Name: "x", Kind: FromMac, Target: "192.0.2.5:22"}, // not the Mac's loopback
		{Name: "x", Kind: FromMac, Target: "127.0.0.1:0"},
		{Name: "x", Kind: FromMac, Target: "127.0.0.1:1", TCP: 80}, // privileged
		{Name: "adb", Kind: FromMac, Target: "127.0.0.1:1"},
		{Name: "x", Kind: ADB, Target: ADBTarget},
		{Name: "x", Kind: ToMac, Port: 70000},
		{Name: "x", Kind: ToMac, Port: 80, TCP: 2000},
		{Name: "x", Kind: Phone, Port: 1, Serial: "a b"},
		{Name: "x", Kind: "ssh"},
	}
	for _, s := range bad {
		if err := CheckSpec(s); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
	if _, err := SpecFor(OpenParams{FromMac: "127.0.0.1:1", ToMac: 2}); err == nil {
		t.Error("two directions accepted")
	}
	s, err := SpecFor(OpenParams{FromMac: "[::1]:3000"})
	if err != nil || s.Name != "mac-3000" {
		t.Errorf("default name %+v %v", s, err)
	}
}

func TestToMacOnlyAnnounces(t *testing.T) {
	e := newTestEnv(t, 41)
	info, err := e.m.Open(context.Background(), Spec{Name: "to-mac-8080", Kind: ToMac, Port: 8080})
	if err != nil || info.Socket != "" {
		t.Fatalf("%+v %v", info, err)
	}
	if got := e.mac.seen(); !strings.Contains(got[0], `"kind":"to-mac","port":8080`) {
		t.Fatalf("announced %v", got)
	}
}

func TestRestoreAfterRestart(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("mac-5", echoServer(t))
	if _, err := e.m.Open(context.Background(), Spec{Name: "mac-5", Kind: FromMac, Target: "127.0.0.1:5"}); err != nil {
		t.Fatal(err)
	}
	e.m.Shutdown()
	m2, err := New(Options{Dir: e.dir, Mac: e.mac, Reverse: e.rev})
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Start(); err != nil {
		t.Fatal(err)
	}
	defer m2.Shutdown()
	if l := m2.List(); len(l) != 1 || l[0].Name != "mac-5" || l[0].Error != "" {
		t.Fatalf("restored %+v", l)
	}
	c := dialUnix(t, mustSocketPath(t, m2, "mac-5"))
	defer c.Close()
	c.Write([]byte("back"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "back" {
		t.Fatalf("restored echo %q %v", buf, err)
	}
}

func TestTerminalEnv(t *testing.T) {
	e := newTestEnv(t, 41)
	if env := e.m.TerminalEnv(); env != nil {
		t.Fatalf("env without adb channel: %v", env)
	}
	adb := newFakeADB(t, 41)
	e.rev.set(ADBName, adb.addr)
	if _, err := e.m.EnablePhone(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if env := e.m.TerminalEnv(); len(env) != 1 || env[0] != "ADB_SERVER_SOCKET=localfilesystem:"+mustSocketPath(t, e.m, ADBName) {
		t.Fatalf("env %v", env)
	}
}

func TestManagersWithSameNameDifferentRoots(t *testing.T) {
	// Root1 must be genuinely short on Darwin too; root2 forces the alias.
	root1, err := os.MkdirTemp("/tmp", "loom-ch-short-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root1) })
	root2 := filepath.Join(t.TempDir(), strings.Repeat("long-channel-root-", 10))
	if err := os.MkdirAll(root2, 0700); err != nil {
		t.Fatal(err)
	}
	m1, err := New(Options{Dir: root1})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := New(Options{Dir: root2})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := m1.SocketPath("same")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root1, "same.sock"); p1 != want {
		t.Fatalf("short root path = %q, want unchanged %q", p1, want)
	}
	p2, err := m2.SocketPath("same")
	if err != nil {
		t.Fatal(err)
	}
	if p1 == p2 {
		t.Fatalf("two roots resolved to the same socket %q", p1)
	}
	ln1, err := net.Listen("unix", p1)
	if err != nil {
		t.Fatalf("listen root1 %s: %v", p1, err)
	}
	defer ln1.Close()
	ln2, err := net.Listen("unix", p2)
	if err != nil {
		t.Fatalf("listen root2 %s: %v", p2, err)
	}
	defer ln2.Close()
	for _, tc := range []struct {
		name string
		ln   net.Listener
		path string
	}{
		{"root1", ln1, p1},
		{"root2", ln2, p2},
	} {
		done := make(chan error, 1)
		go func() {
			c, err := tc.ln.Accept()
			if err == nil {
				_, err = c.Write([]byte(tc.name))
				c.Close()
			}
			done <- err
		}()
		c, err := net.Dial("unix", tc.path)
		if err != nil {
			t.Fatalf("dial %s: %v", tc.name, err)
		}
		buf := make([]byte, len(tc.name))
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != tc.name {
			t.Fatalf("read %s: %q %v", tc.name, buf, err)
		}
		c.Close()
		if err := <-done; err != nil {
			t.Fatalf("accept %s: %v", tc.name, err)
		}
	}
}

type emfileListener struct {
	net.Listener
	left atomic.Int32
}

func (l *emfileListener) Accept() (net.Conn, error) {
	if l.left.Add(-1) >= 0 {
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

// 审计 #2：accept 遇到 EMFILE 后通道监听不能永久停止。
func TestAcceptSurvivesEMFILE(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("mac-9", echoServer(t))
	path := filepath.Join(e.dir, "emfile.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	w := &emfileListener{Listener: ln}
	w.left.Store(5)
	l := &live{info: Info{Spec: Spec{Name: "mac-9", Kind: FromMac}}, conns: map[net.Conn]struct{}{}, stop: make(chan struct{})}
	l.ln = []net.Listener{w}
	l.wg.Add(1)
	go func() { defer l.wg.Done(); e.m.accept(l, w) }()
	defer e.m.unbind(l)
	c := dialUnix(t, path)
	defer c.Close()
	c.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo after EMFILE: %q %v", buf, err)
	}
}

type shutdownUpdateMac struct {
	mu           sync.Mutex
	denyTarget   string
	blockTargets map[string]bool
	openEntered  chan string
	openTargets  []string
	closeCount   atomic.Int32
	blockClose   bool
}

func (f *shutdownUpdateMac) Request(ctx context.Context, op string, args any) error {
	if op == "channel.close" {
		f.mu.Lock()
		block := f.blockClose
		f.mu.Unlock()
		if block {
			f.closeCount.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return nil
}

func (f *shutdownUpdateMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	if op == "channel.open" {
		if s, ok := args.(Spec); ok {
			f.mu.Lock()
			f.openTargets = append(f.openTargets, s.Target)
			deny := f.denyTarget == s.Target
			block := f.blockTargets[s.Target]
			if block {
				f.blockClose = true
			}
			f.mu.Unlock()
			if deny {
				return nil, errors.New("Mac 拒绝新转发")
			}
			if block {
				select {
				case f.openEntered <- s.Target:
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}
	}
	return json.RawMessage(`{}`), nil
}

func (f *shutdownUpdateMac) targets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.openTargets...)
}

func TestShutdownDuringUpdateAbortsRollbackAndPreservesSavedSpec(t *testing.T) {
	verifyPreserved := func(t *testing.T, dir, name, wantTarget string) {
		t.Helper()
		m2, err := New(Options{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		if err := m2.Start(); err != nil {
			t.Fatal(err)
		}
		defer m2.Shutdown()
		info, ok := m2.Get(name)
		if !ok || info.Target != wantTarget {
			t.Fatalf("restored channel %q = %+v (ok=%v), want target %q", name, info, ok, wantTarget)
		}
	}

	t.Run("Shutdown racing Update blocked in new open", func(t *testing.T) {
		e := newTestEnv(t, 41)
		orig := Spec{Name: "editing", Kind: FromMac, Target: "localhost:3000"}
		if _, err := e.m.Open(context.Background(), orig); err != nil {
			t.Fatal(err)
		}
		peer := &shutdownUpdateMac{
			blockTargets: map[string]bool{
				"localhost:3100": true,
				"localhost:3000": true, // if rollback fires, it would block for announceWait (2m)
			},
			openEntered: make(chan string, 4),
		}
		e.m.opts.Mac = peer

		updDone := make(chan error, 1)
		go func() {
			_, err := e.m.Update(context.Background(), orig.Name, Spec{Name: orig.Name, Kind: FromMac, Target: "localhost:3100"})
			updDone <- err
		}()
		select {
		case got := <-peer.openEntered:
			if got != "localhost:3100" {
				t.Fatalf("entered target = %q, want localhost:3100", got)
			}
		case <-time.After(time.Second):
			t.Fatal("Update did not reach channel.open")
		}

		shutDone := make(chan struct{})
		go func() {
			e.m.Shutdown()
			close(shutDone)
		}()

		select {
		case err := <-updDone:
			if err == nil {
				t.Fatal("Update succeeded during Shutdown")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Update stalled during Shutdown (rollback or close RPC hung)")
		}
		select {
		case <-shutDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Shutdown stalled waiting for Update")
		}

		if targets := peer.targets(); len(targets) != 1 || targets[0] != "localhost:3100" {
			t.Fatalf("unexpected channel.open calls during Shutdown: %v", targets)
		}
		if closes := peer.closeCount.Load(); closes != 0 {
			t.Fatalf("openLocked sent %d rollback channel.close RPCs during Shutdown, want 0", closes)
		}
		verifyPreserved(t, e.dir, orig.Name, orig.Target)
	})

	t.Run("BeginShutdown before control ctx cancel avoids rollback", func(t *testing.T) {
		e := newTestEnv(t, 41)
		orig := Spec{Name: "editing", Kind: FromMac, Target: "localhost:3000"}
		if _, err := e.m.Open(context.Background(), orig); err != nil {
			t.Fatal(err)
		}
		peer := &shutdownUpdateMac{
			blockTargets: map[string]bool{
				"localhost:3100": true,
				"localhost:3000": true,
			},
			openEntered: make(chan string, 4),
		}
		e.m.opts.Mac = peer

		editCtx, editCancel := context.WithCancel(context.Background())
		defer editCancel()
		updDone := make(chan error, 1)
		go func() {
			_, err := e.m.Update(editCtx, orig.Name, Spec{Name: orig.Name, Kind: FromMac, Target: "localhost:3100"})
			updDone <- err
		}()
		select {
		case <-peer.openEntered:
		case <-time.After(time.Second):
			t.Fatal("Update did not reach channel.open")
		}

		// Mirrors wire.go: f.channels.BeginShutdown(); f.control.Close()
		e.m.BeginShutdown()
		editCancel()

		select {
		case err := <-updDone:
			if err == nil {
				t.Fatal("Update succeeded after BeginShutdown")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Update stalled after BeginShutdown + ctx cancel")
		}
		e.m.Shutdown()

		if targets := peer.targets(); len(targets) != 1 || targets[0] != "localhost:3100" {
			t.Fatalf("unexpected channel.open calls after BeginShutdown: %v", targets)
		}
		if closes := peer.closeCount.Load(); closes != 0 {
			t.Fatalf("openLocked sent %d rollback channel.close RPCs after BeginShutdown, want 0", closes)
		}
		verifyPreserved(t, e.dir, orig.Name, orig.Target)
	})

	t.Run("Shutdown during rollback open skips fallback bind and save", func(t *testing.T) {
		e := newTestEnv(t, 41)
		orig := Spec{Name: "editing", Kind: FromMac, Target: "localhost:3000"}
		if _, err := e.m.Open(context.Background(), orig); err != nil {
			t.Fatal(err)
		}
		peer := &shutdownUpdateMac{
			denyTarget:   "localhost:3100",
			blockTargets: map[string]bool{"localhost:3000": true},
			openEntered:  make(chan string, 4),
		}
		e.m.opts.Mac = peer

		updDone := make(chan error, 1)
		go func() {
			_, err := e.m.Update(context.Background(), orig.Name, Spec{Name: orig.Name, Kind: FromMac, Target: "localhost:3100"})
			updDone <- err
		}()
		select {
		case got := <-peer.openEntered:
			if got != "localhost:3000" {
				t.Fatalf("entered rollback target = %q, want localhost:3000", got)
			}
		case <-time.After(time.Second):
			t.Fatal("Update did not reach rollback channel.open")
		}

		shutDone := make(chan struct{})
		go func() {
			e.m.Shutdown()
			close(shutDone)
		}()

		select {
		case err := <-updDone:
			if err == nil {
				t.Fatal("Update succeeded during Shutdown in rollback")
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Update stalled during Shutdown in rollback")
		}
		select {
		case <-shutDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Shutdown stalled waiting for rollback Update")
		}

		if closes := peer.closeCount.Load(); closes != 0 {
			t.Fatalf("rollback openLocked sent %d channel.close RPCs during Shutdown, want 0", closes)
		}
		if _, err := os.Stat(mustSocketPath(t, e.m, orig.Name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fallback listener socket leaked after Shutdown: %v", err)
		}
		verifyPreserved(t, e.dir, orig.Name, orig.Target)
	})
}
