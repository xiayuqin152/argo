package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRevokeRemovesSocketStreamsAndSavedIntent(t *testing.T) {
	e := newTestEnv(t, 41)
	e.rev.set("web", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "web", Kind: FromMac, Target: "127.0.0.1:3000"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("unix", info.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = c.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 2)
	if _, err = io.ReadFull(c, b); err != nil {
		t.Fatal(err)
	}
	// The peer may read the echo before the proxy's Write returns and records
	// its byte count. Wait for accounting, independently of network delivery.
	for deadline := time.Now().Add(5 * time.Second); ; {
		got := e.m.List()[0]
		if got.BytesIn == 2 && got.BytesOut == 2 && got.State == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats did not settle: %+v", got)
		}
		time.Sleep(time.Millisecond)
	}
	e.m.Revoke(false)
	if len(e.m.List()) != 0 {
		t.Fatal("still open")
	}
	if _, err = os.Stat(info.Socket); !os.IsNotExist(err) {
		t.Fatalf("socket survives: %v", err)
	}
	if _, err = c.Read(b); err == nil {
		t.Fatal("active stream survives")
	}
	if saved, err := e.m.loadSaved(); err != nil || len(saved) != 0 {
		t.Fatalf("saved %+v %v", saved, err)
	}

	t.Run("environment replacements", func(t *testing.T) {
		before, err := os.ReadFile(e.m.EnvironmentFile())
		if err != nil {
			t.Fatal(err)
		}
		// A stale fixed-name temporary file must never prevent future updates.
		// A directory makes this collision deterministic on every filesystem.
		if err := os.Mkdir(e.m.EnvironmentFile()+".tmp", 0700); err != nil {
			t.Fatal(err)
		}
		errs := make(chan error, 16)
		for i := 0; i < cap(errs); i++ {
			go func() {
				errs <- e.m.writeEnvironment()
			}()
		}
		for i := 0; i < cap(errs); i++ {
			if err := <-errs; err != nil {
				t.Errorf("replace environment: %v", err)
			}
		}
		after, err := os.ReadFile(e.m.EnvironmentFile())
		if err != nil || string(after) != string(before) {
			t.Fatalf("environment changed or partially written: %q %v", after, err)
		}
		st, err := os.Stat(e.m.EnvironmentFile())
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatalf("environment permissions: %v %v", st, err)
		}
		// Real lifecycle updates remain serialized by opMu as channels open
		// and close concurrently; the last update must reflect revoked intent.
		for i := 0; i < cap(errs); i++ {
			go func(i int) {
				name := fmt.Sprintf("env-%d", i)
				_, err := e.m.Open(context.Background(), Spec{Name: name, Kind: ToMac, Port: 18100 + i})
				if err == nil {
					err = e.m.Close(context.Background(), name)
				}
				errs <- err
			}(i)
		}
		for i := 0; i < cap(errs); i++ {
			if err := <-errs; err != nil {
				t.Errorf("channel lifecycle: %v", err)
			}
		}
		if len(e.m.List()) != 0 {
			t.Fatal("concurrent channels remain open")
		}
		after, err = os.ReadFile(e.m.EnvironmentFile())
		if err != nil || string(after) != string(before) {
			t.Fatalf("final environment does not reflect closed channels: %q %v", after, err)
		}
		entries, err := filepath.Glob(e.m.EnvironmentFile() + ".tmp-*")
		if err != nil || len(entries) != 0 {
			t.Fatalf("temporary files survive: %v %v", entries, err)
		}
		// A failed rename must clean its unique temporary file as well.
		if err := os.Remove(e.m.EnvironmentFile()); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(e.m.EnvironmentFile(), 0700); err != nil {
			t.Fatal(err)
		}
		if err := e.m.writeEnvironment(); err == nil {
			t.Fatal("replacement of a directory succeeded")
		}
		entries, err = filepath.Glob(e.m.EnvironmentFile() + ".tmp-*")
		if err != nil || len(entries) != 0 {
			t.Fatalf("failed replacement left temporary files: %v %v", entries, err)
		}
	})
}

func TestManagedShellEnvironmentUpdatesOnEnableAndDisable(t *testing.T) {
	e := newTestEnv(t, 41)
	before, err := os.ReadFile(e.m.EnvironmentFile())
	if err != nil || strings.Contains(string(before), "export ADB_SERVER_SOCKET=") {
		t.Fatalf("initial env %s %v", before, err)
	}
	adb := newFakeADB(t, 41)
	e.rev.set(ADBName, adb.addr)
	if _, err := e.m.EnablePhone(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	active, err := os.ReadFile(e.m.EnvironmentFile())
	if err != nil || !strings.Contains(string(active), "export ADB_SERVER_SOCKET='localfilesystem:") {
		t.Fatalf("active env %s %v", active, err)
	}
	if err = e.m.disableBridge(context.Background(), ADB); err != nil {
		t.Fatal(err)
	}
	ended, err := os.ReadFile(e.m.EnvironmentFile())
	if err != nil || strings.Contains(string(ended), "export ADB_SERVER_SOCKET=") || !strings.Contains(string(ended), "unset ADB_SERVER_SOCKET") {
		t.Fatalf("ended env %s %v", ended, err)
	}
}

func TestManagedShellEnvironmentPreservesUserValues(t *testing.T) {
	e := newTestEnv(t, 41)
	inactive := string(mustReadEnvironment(t, e.m))
	if _, err := e.m.Open(context.Background(), Spec{Name: USBMux, Kind: USBMux, Target: "/var/run/usbmuxd"}); err != nil {
		t.Fatal(err)
	}
	active := string(mustReadEnvironment(t, e.m))
	// Execute the generated hook repeatedly as real prompts would. A user value
	// set before enable, and an override of an Argo-owned value, must both survive.
	script := "export ANDROID_ADB_SERVER_PORT=5038 ANDROID_ADB_SERVER_HOST= ADB_SERVER_SOCKET=user-adb\n" + inactive + active + `
[ "$ANDROID_ADB_SERVER_PORT" = 5038 ] || exit 11
case "$USBMUXD_SOCKET_ADDRESS" in UNIX:*) ;; *) exit 12;; esac
` + active + `
export USBMUXD_SOCKET_ADDRESS='UNIX:/user/device.sock'
` + active + inactive + `
[ "$USBMUXD_SOCKET_ADDRESS" = 'UNIX:/user/device.sock' ] || exit 13
[ "$ANDROID_ADB_SERVER_PORT" = 5038 ] || exit 14
[ "${ANDROID_ADB_SERVER_HOST+x}" = x ] && [ "$ANDROID_ADB_SERVER_HOST" = '' ] || exit 16
[ "$ADB_SERVER_SOCKET" = user-adb ] || exit 17
unset USBMUXD_SOCKET_ADDRESS
` + active + inactive + `
[ "${USBMUXD_SOCKET_ADDRESS+x}" != x ] || exit 15
`
	// Values placed in a new shell's process environment must also be revoked.
	inherited := exec.Command("/bin/bash", "-c", active+inactive+`[ "${USBMUXD_SOCKET_ADDRESS+x}" != x ]`)
	inherited.Env = append([]string{"PATH=" + os.Getenv("PATH")}, e.m.ManagedTerminalEnv()...)
	if out, err := inherited.CombinedOutput(); err != nil {
		t.Fatalf("inherited bridge survived disable: %v %s", err, out)
	}
	for _, shell := range []string{"bash", "zsh"} {
		t.Run(shell, func(t *testing.T) {
			bin, err := exec.LookPath(shell)
			if err != nil {
				t.Skip(err)
			}
			cmd := exec.Command(bin, "-c", script)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generated hook: %v %s", err, out)
			}
		})
	}
}

func mustReadEnvironment(t *testing.T, m *Manager) []byte {
	t.Helper()
	b, err := os.ReadFile(m.EnvironmentFile())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMacStatsObserveRestorationAndToMacBytes(t *testing.T) {
	e := newTestEnv(t, 41)
	if _, err := e.m.Open(context.Background(), Spec{Name: "wda", Kind: ToMac, Port: 18100}); err != nil {
		t.Fatal(err)
	}
	e.m.HostChanged(false)
	if c := e.m.List()[0]; c.State != "disconnected" {
		t.Fatalf("%+v", c)
	}
	e.m.HostChanged(true)
	if c := e.m.List()[0]; c.State != "restoring" {
		t.Fatalf("%+v", c)
	}
	e.m.UpdateStats([]Stats{{Name: "wda", State: "ready", Conns: 2, BytesIn: 300 << 20, BytesOut: 4096}})
	if c := e.m.List()[0]; c.State != "ready" || c.Conns != 2 || c.BytesIn != 300<<20 || c.BytesOut != 4096 {
		t.Fatalf("%+v", c)
	}
	e.m.UpdateStats([]Stats{{Name: "wda", State: "ready", Conns: 2, BytesIn: -1, BytesOut: 0}})
	if c := e.m.List()[0]; c.BytesOut != 4096 {
		t.Fatalf("invalid counters applied: %+v", c)
	}
	e.m.HostChanged(false)
	if c := e.m.List()[0]; c.State != "disconnected" || c.Conns != 0 || c.BytesIn != 300<<20 {
		t.Fatalf("disconnect kept stale connections: %+v", c)
	}
	e.m.HostChanged(true)
	if c := e.m.List()[0]; c.State != "restoring" || c.Conns != 0 {
		t.Fatalf("reconnect resurrected stale connections: %+v", c)
	}
	e.m.UpdateStats([]Stats{{Name: "wda", State: "ready", Conns: 1, BytesIn: 300 << 20, BytesOut: 4096}})
	if c := e.m.List()[0]; c.State != "ready" || c.Conns != 1 {
		t.Fatalf("fresh Mac stats not applied: %+v", c)
	}

	e.rev.set("web", echoServer(t))
	info, err := e.m.Open(context.Background(), Spec{Name: "web", Kind: FromMac, Target: "127.0.0.1:3000"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", info.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	if _, err = conn.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	var payload [2]byte
	if _, err = io.ReadFull(conn, payload[:]); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.m.Get("web"); c.Conns != 1 {
		t.Fatalf("local live connection not counted: %+v", c)
	}
	e.m.HostChanged(false)
	for _, c := range e.m.List() {
		if c.Conns != 0 {
			t.Fatalf("disconnected channel kept connections: %+v", c)
		}
	}
	e.m.HostChanged(true)
	for _, c := range e.m.List() {
		if c.Conns != 0 {
			t.Fatalf("restoring channel kept connections: %+v", c)
		}
	}
}

type waitingMac struct{ entered chan struct{} }

func (w *waitingMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), w.Request(ctx, op, args)
}

func (w *waitingMac) Request(ctx context.Context, op string, args any) error {
	if op != "channel.open" {
		return nil
	}
	close(w.entered)
	<-ctx.Done()
	return ctx.Err()
}
func TestCloseCancelsPendingMacConsentWithoutWaitingForTimeout(t *testing.T) {
	e := newTestEnv(t, 41)
	waiting := &waitingMac{entered: make(chan struct{})}
	e.m.opts.Mac = waiting
	opened := make(chan error, 1)
	go func() {
		_, err := e.m.Open(context.Background(), Spec{Name: "waiting", Kind: FromMac, Target: "127.0.0.1:3000"})
		opened <- err
	}()
	select {
	case <-waiting.entered:
	case <-time.After(time.Second):
		t.Fatal("not awaiting Mac")
	}
	closed := make(chan error, 1)
	go func() { closed <- e.m.Close(context.Background(), "waiting") }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("close blocked behind consent")
	}
	if err := <-opened; err == nil {
		t.Fatal("open unexpectedly succeeded")
	}
	if len(e.m.List()) != 0 {
		t.Fatal("pending channel survived")
	}
}

func TestPhoneRevocationAlsoClosesGenericDevicePorts(t *testing.T) {
	e := newTestEnv(t, 41)
	for name, target := range map[string]string{"generic-adb": "127.0.0.1:5037", "generic-hdc": "[::1]:8710", "web": "127.0.0.1:3000"} {
		if _, err := e.m.Open(context.Background(), Spec{Name: name, Kind: FromMac, Target: target}); err != nil {
			t.Fatal(err)
		}
	}
	e.m.Revoke(true)
	list := e.m.List()
	if len(list) != 1 || list[0].Name != "web" {
		t.Fatalf("revocation scope: %+v", list)
	}
}

func TestFailedEnvironmentPublishRollsBackSavedChannel(t *testing.T) {
	e := newTestEnv(t, 41)
	if err := os.Remove(e.m.EnvironmentFile()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(e.m.EnvironmentFile(), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := e.m.Open(context.Background(), Spec{Name: "rejected", Kind: FromMac, Target: "127.0.0.1:3000"})
	if err == nil {
		t.Fatal("environment publish failure returned success")
	}
	state, err := e.m.loadSaved()
	if err != nil {
		t.Fatal(err)
	}
	if len(state) != 0 {
		t.Fatalf("failed open survived in durable intent: %+v", state)
	}
	if len(e.m.List()) != 0 {
		t.Fatal("failed open survived")
	}
}

// D68: a bad record never stops loomd. An unreadable file is set aside
// whole; a bad entry is set aside on its own and the others are restored.
func TestCorruptChannelStateIsIsolated(t *testing.T) {
	for name, tc := range map[string]struct {
		body, infix string
		kept        int
	}{
		"json":      {`{"not":"an array"}`, ".invalid-2", 0},
		"spec":      {`[{"name":"BAD NAME","kind":"from-mac","target":"127.0.0.1:3000"},{"name":"dev","kind":"to-mac","port":3000}]`, ".invalid-items-", 1},
		"duplicate": {`[{"name":"dev","kind":"to-mac","port":3000},{"name":"dev","kind":"to-mac","port":3001}]`, ".invalid-items-", 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 41)
			p := filepath.Join(e.m.opts.Dir, "channels.json")
			if err := os.WriteFile(p, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			m2, err := New(Options{Dir: e.m.opts.Dir, Mac: e.mac, Reverse: e.rev})
			if err != nil {
				t.Fatal(err)
			}
			if err := m2.Start(); err != nil {
				t.Fatalf("Start error = %v", err)
			}
			defer m2.Shutdown()
			if got := len(m2.List()); got != tc.kept {
				t.Fatalf("restored %d, want %d", got, tc.kept)
			}
			if q, _ := filepath.Glob(p + tc.infix + "*"); len(q) != 1 {
				t.Fatalf("not set aside (%s): %v", tc.infix, q)
			}
		})
	}
}

func TestMacStatsClearAStaleReverseFailureOnReconnect(t *testing.T) {
	e := newTestEnv(t, 41)
	if _, err := e.m.Open(context.Background(), Spec{Name: "web", Kind: FromMac, Target: "127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	info, _ := e.m.Get("web")
	c, err := net.Dial("unix", info.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// No reverse target configured: this connection records a failure.
	c.SetDeadline(time.Now().Add(time.Second))
	_, _ = c.Write([]byte("x"))
	waitForChannelState(t, e, "web", func(i Info) bool { return i.State == "error" && i.LastError != "" })
	e.rev.set("web", echoServer(t))
	e.m.HostChanged(false)
	e.m.HostChanged(true)
	e.m.UpdateStats([]Stats{{Name: "web", State: "ready"}})
	waitForChannelState(t, e, "web", func(i Info) bool { return i.State == "ready" && i.LastError == "" })
}

func waitForChannelState(t *testing.T, e *testEnv, name string, ok func(Info) bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if i, found := e.m.Get(name); found && ok(i) {
			return
		}
	}
	i, _ := e.m.Get(name)
	t.Fatalf("channel %s state = %+v", name, i)
}

// BG72-03: Settings' 「关闭手机通道」 closes every phone channel (the Mac menu's
// set), keeps other channels, and a failed state write is healed by a retry.
func TestDisableDevicesClosesEveryPhoneChannel(t *testing.T) {
	e := newTestEnv(t, 41)
	ctx := context.Background()
	for _, name := range []string{HDC, USBMux} {
		spec, err := bridgeSpec(name, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.Open(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	e.rev.set("mac-3000", echoServer(t))
	if _, err := e.m.Open(ctx, Spec{Name: "mac-3000", Kind: FromMac, Target: "127.0.0.1:3000"}); err != nil {
		t.Fatal(err)
	}
	restore := failStateWrites(t, e.m)
	if err := e.m.DisableDevices(ctx); err == nil {
		t.Fatal("a failed state write was not reported")
	}
	names := func() (out []string) {
		for _, c := range e.m.List() {
			out = append(out, c.Name)
		}
		return
	}
	if got := names(); len(got) != 1 || got[0] != "mac-3000" {
		t.Fatalf("still open after a failed write: %v", got)
	}
	for _, name := range []string{HDC, USBMux} {
		if !strings.Contains(strings.Join(e.mac.seen(), "\n"), `channel.close {"name":"`+name+`"}`) {
			t.Fatalf("the Mac was not told to close %s: %v", name, e.mac.seen())
		}
	}
	restore()
	if err := e.m.DisableDevices(ctx); err != nil {
		t.Fatalf("retry: %v", err)
	}
	saved, err := os.ReadFile(e.m.stateFile())
	if err != nil || strings.Contains(string(saved), HDC) || strings.Contains(string(saved), USBMux) || !strings.Contains(string(saved), "mac-3000") {
		t.Fatalf("saved after the retry: %s %v", saved, err)
	}
}

// BG124-01: a sweep over a List snapshot meets a channel another close got to
// first (the Mac menu at the same time, a second click, a phone-* forward
// ending on its own). It is closed, not a failure, for every sweep; other
// errors still are.
func TestDisableSweepsTreatAGoneChannelAsClosed(t *testing.T) {
	for name, disable := range map[string]func(*Manager, context.Context) error{
		"devices": (*Manager).DisableDevices,
		"phone":   (*Manager).DisablePhone,
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 41)
			openADB(t, e, newFakeADB(t, 41))
			for _, port := range []int{8100, 8101} {
				if _, err := e.m.Open(context.Background(), Spec{Name: fmt.Sprintf("phone-%d", port), Kind: Phone, Port: port, Serial: "R58M123"}); err != nil {
					t.Fatal(err)
				}
			}
			// While the first one closes, the other forward goes away on its own.
			var once sync.Once
			e.mac.mu.Lock()
			e.mac.onClose = func(closing string) {
				once.Do(func() {
					other := "phone-8101"
					if closing == other {
						other = "phone-8100"
					}
					e.m.mu.Lock()
					l := e.m.open[other]
					delete(e.m.open, other)
					e.m.mu.Unlock()
					e.m.unbind(l)
				})
			}
			e.mac.mu.Unlock()
			// A real failure (the state write) is still reported, alone.
			defer failStateWrites(t, e.m)()
			if err := disable(e.m, context.Background()); err == nil || strings.Contains(err.Error(), "没有这条通道") {
				t.Fatalf("want only the write failure: %v", err)
			}
			if got := e.m.List(); len(got) != 0 {
				t.Fatalf("still open: %+v", got)
			}
			// A single close of a name that is not open still says so.
			if err := e.m.Close(context.Background(), "phone-8100"); err == nil || !strings.Contains(err.Error(), "没有这条通道") {
				t.Fatalf("close of a missing channel: %v", err)
			}
		})
	}
}

// failStateWrites makes every state write fail (a directory where the state
// file goes, which the write reads first) until the returned func runs.
func failStateWrites(t *testing.T, m *Manager) func() {
	t.Helper()
	if err := os.Remove(m.stateFile()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(m.stateFile(), 0700); err != nil {
		t.Fatal(err)
	}
	return func() { os.Remove(m.stateFile()) }
}

type gatedReverse struct {
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	retConn io.ReadWriteCloser
	retErr  error
}

func (g *gatedReverse) OpenReverse(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.release
	g.mu.Lock()
	c, err := g.retConn, g.retErr
	g.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c, nil
}

type epochFakeMac struct {
	mu        sync.Mutex
	epoch     uint64
	connected bool
	cbEpoch   uint64
}

func (f *epochFakeMac) Request(ctx context.Context, op string, args any) error { return nil }
func (f *epochFakeMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (f *epochFakeMac) RequestEpoch(ctx context.Context, op string, args any) (json.RawMessage, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return json.RawMessage(`{}`), f.epoch, nil
}
func (f *epochFakeMac) CurrentHostEpoch() (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.epoch, f.connected
}
func (f *epochFakeMac) ActiveCallbackEpoch() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cbEpoch
}
func (f *epochFakeMac) set(epoch uint64, connected bool) {
	f.mu.Lock()
	f.epoch, f.connected = epoch, connected
	f.mu.Unlock()
}

type closeTrackStream struct {
	io.ReadWriteCloser
	closed chan struct{}
	once   sync.Once
}

func (s *closeTrackStream) Close() error {
	s.once.Do(func() { close(s.closed) })
	return s.ReadWriteCloser.Close()
}

func TestReverseStaleLiveDoesNotClobberReplacementOrHostEpoch(t *testing.T) {
	t.Run("revoke-and-reopen-does-not-clobber-replacement-on-error-or-success", func(t *testing.T) {
		for _, succeedStale := range []bool{false, true} {
			name := "error"
			if succeedStale {
				name = "success"
			}
			t.Run(name, func(t *testing.T) {
				rev := &gatedReverse{entered: make(chan struct{}, 1), release: make(chan struct{})}
				mac := &fakeMac{}
				m, err := New(Options{Dir: t.TempDir(), Mac: mac, Reverse: rev})
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Start(); err != nil {
					t.Fatal(err)
				}
				defer m.Shutdown()

				info1, err := m.Open(context.Background(), Spec{Name: "mac-8080", Kind: FromMac, Target: "127.0.0.1:8080"})
				if err != nil {
					t.Fatal(err)
				}
				conn1, err := net.Dial("unix", info1.Socket)
				if err != nil {
					t.Fatal(err)
				}
				defer conn1.Close()

				select {
				case <-rev.entered:
				case <-time.After(2 * time.Second):
					t.Fatal("OpenReverse was not entered")
				}

				var staleClosed chan struct{}
				if succeedStale {
					a, b := net.Pipe()
					defer b.Close()
					staleClosed = make(chan struct{})
					rev.mu.Lock()
					rev.retConn = &closeTrackStream{ReadWriteCloser: a, closed: staleClosed}
					rev.mu.Unlock()
				} else {
					rev.mu.Lock()
					rev.retErr = context.Canceled
					rev.mu.Unlock()
				}

				// Revoke deletes m.open["mac-8080"] and closes l1.stop before waiting on l1.wg inside unbind.
				revokeDone := make(chan struct{})
				go func() {
					m.Revoke(false)
					close(revokeDone)
				}()
				// Wait until Revoke has removed l1 from m.open.
				for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
					if _, ok := m.Get("mac-8080"); !ok {
						break
					}
				}

				// Install replacement l2 under the same name (ToMac avoids socket path removal by l1's unbind).
				l2 := &live{info: Info{Spec: Spec{Name: "mac-8080", Kind: ToMac, Port: 8080}, State: "ready"}, conns: map[net.Conn]struct{}{}, stop: make(chan struct{})}
				m.mu.Lock()
				m.open["mac-8080"] = l2
				m.mu.Unlock()

				// Release l1's stale OpenReverse and wait for Revoke to finish unbinding l1.
				close(rev.release)
				select {
				case <-revokeDone:
				case <-time.After(2 * time.Second):
					t.Fatal("Revoke did not finish")
				}

				got, ok := m.Get("mac-8080")
				if !ok || got.State != "ready" || got.LastError != "" || got.BytesIn != 0 || got.BytesOut != 0 {
					t.Fatalf("stale reverse clobbered replacement live: ok=%v got=%+v", ok, got)
				}
				if succeedStale {
					select {
					case <-staleClosed:
					case <-time.After(2 * time.Second):
						t.Fatal("stale OpenReverse stream was not closed immediately")
					}
				}
			})
		}
	})

	t.Run("host-epoch-guards-disconnect-reconnect-and-same-epoch-ready", func(t *testing.T) {
		em := &epochFakeMac{epoch: 1, connected: true}
		rev := &gatedReverse{entered: make(chan struct{}, 2), release: make(chan struct{})}
		m, err := New(Options{Dir: t.TempDir(), Mac: em, Reverse: rev})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		if _, err := m.Open(context.Background(), Spec{Name: "web", Kind: FromMac, Target: "127.0.0.1:8080"}); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		orig := m.open["web"]
		m.mu.Unlock()

		// 1. Disconnect while epoch-1 OpenReverse is in flight: stale failure must not clobber "disconnected".
		rev.retErr = fmt.Errorf("epoch1-dial-failed")
		done := make(chan error, 1)
		go func() {
			_, err := m.reverseLive(context.Background(), orig, "web")
			done <- err
		}()
		<-rev.entered
		em.set(1, false)
		m.HostChanged(false)
		close(rev.release)
		<-done
		if info, _ := m.Get("web"); info.State != "disconnected" || info.LastError != "" {
			t.Fatalf("stale epoch-1 error clobbered disconnected state: %+v", info)
		}

		// 2. Reconnect to epoch 2 while epoch-1 OpenReverse was in flight: stale failure must not clobber epoch-2 state.
		em.set(1, true)
		m.HostChanged(true)
		rev.release = make(chan struct{})
		rev.retErr = fmt.Errorf("epoch1-stale-error")
		go func() {
			_, err := m.reverseLive(context.Background(), orig, "web")
			done <- err
		}()
		<-rev.entered
		em.set(2, true)
		m.HostChanged(true)
		m.UpdateStats([]Stats{{Name: "web", State: "ready"}})
		close(rev.release)
		<-done
		if info, _ := m.Get("web"); info.State != "ready" || info.LastError != "" {
			t.Fatalf("stale epoch-1 error clobbered epoch-2 ready state: %+v", info)
		}

		// 3. Same-epoch OpenReverse success records stateEpoch so a queued HostChanged(true) for epoch 2 does not demote to "restoring".
		a, b := net.Pipe()
		defer b.Close()
		rev.release = make(chan struct{})
		rev.retConn, rev.retErr = a, nil
		m.mu.Lock()
		orig.info.State = "restoring"
		orig.stateEpoch = 1
		m.mu.Unlock()
		close(rev.release)
		up, err := m.reverseLive(context.Background(), orig, "web")
		if err != nil {
			t.Fatalf("same-epoch reverseLive failed: %v", err)
		}
		<-rev.entered
		up.Close()
		m.HostChanged(true)
		if info, _ := m.Get("web"); info.State != "ready" {
			t.Fatalf("queued HostChanged(true) demoted same-epoch ready state: %+v", info)
		}

		// 4. Cross-epoch OpenReverse success on still-open orig returns stream without clobbering state.
		c1, c2 := net.Pipe()
		defer c2.Close()
		rev.release = make(chan struct{})
		rev.retConn, rev.retErr = c1, nil
		streamCh := make(chan io.ReadWriteCloser, 1)
		go func() {
			s, err := m.reverseLive(context.Background(), orig, "web")
			if err != nil {
				t.Errorf("cross-epoch reverseLive failed: %v", err)
			}
			streamCh <- s
		}()
		<-rev.entered
		em.set(3, true)
		m.HostChanged(true)
		close(rev.release)
		s := <-streamCh
		if s == nil {
			t.Fatal("cross-epoch reverseLive aborted valid stream")
		}
		s.Close()
		if info, _ := m.Get("web"); info.State != "restoring" {
			t.Fatalf("cross-epoch reverseLive mutated newer epoch state: %+v", info)
		}
	})

	t.Run("local-caller-cancel-does-not-mark-channel-error", func(t *testing.T) {
		rev := &gatedReverse{entered: make(chan struct{}, 1), release: make(chan struct{}), retErr: context.Canceled}
		m, err := New(Options{Dir: t.TempDir(), Mac: &fakeMac{}, Reverse: rev})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		if _, err := m.Open(context.Background(), Spec{Name: "web", Kind: FromMac, Target: "127.0.0.1:8080"}); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		orig := m.open["web"]
		m.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := m.reverseLive(ctx, orig, "web")
			done <- err
		}()
		<-rev.entered
		cancel()
		close(rev.release)
		<-done
		if info, _ := m.Get("web"); info.State != "ready" || info.LastError != "" {
			t.Fatalf("local caller cancel clobbered healthy channel: %+v", info)
		}
	})
}
