package channel

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/control"
)

func openADB(t *testing.T, e *testEnv, adb *fakeADB) Info {
	t.Helper()
	e.rev.set(ADBName, adb.addr)
	st, err := e.m.EnablePhone(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return st.Channel
}

// roundTrip sends one request on a fresh connection and returns the answer.
func roundTrip(t *testing.T, socket, req string) string {
	t.Helper()
	c := dialUnix(t, socket)
	defer c.Close()
	c.Write(encodeRequest(req))
	b, _ := io.ReadAll(c)
	return string(b)
}

func TestADBKillIsRefused(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 41)
	info := openADB(t, e, adb)
	for _, req := range []string{"host:kill", "host-usb:kill", "host-local:kill", "host-serial:127.0.0.1:5555:kill", "host-transport-id:3:kill"} {
		got := roundTrip(t, info.Socket, req)
		if !strings.HasPrefix(got, "FAIL") || !strings.Contains(got, "host:kill") {
			t.Fatalf("%s: got %q", req, got)
		}
	}
	for _, r := range adb.requests() {
		if strings.HasSuffix(r, "kill") {
			t.Fatalf("server saw %q", r)
		}
	}
}

func TestADBPassesOtherRequests(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 41)
	info := openADB(t, e, adb)
	if got := roundTrip(t, info.Socket, "host:version"); got != "OKAY00040029" {
		t.Fatalf("version %q", got)
	}
	if got := roundTrip(t, info.Socket, "host:killforward-all"); got != "OKAY" {
		t.Fatalf("killforward-all %q", got)
	}
	devices, err := Query(context.Background(), info.Socket, "host:devices-l")
	if err != nil || !strings.Contains(devices, "Pixel") {
		t.Fatalf("devices %q %v", devices, err)
	}
	// transport, then a device service whose raw stream is passed as is
	// (bytes that look like a kill request included).
	c := dialUnix(t, info.Socket)
	defer c.Close()
	br := bufio.NewReader(c)
	c.Write(encodeRequest("host:transport-any"))
	if err := readStatus(br); err != nil {
		t.Fatal(err)
	}
	c.Write(encodeRequest("shell:cat"))
	if err := readStatus(br); err != nil {
		t.Fatal(err)
	}
	payload := "0009host:kill raw bytes"
	c.Write([]byte(payload))
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil || string(got) != payload {
		t.Fatalf("raw stream %q %v", got, err)
	}
	// A kill after a transport switch is still a host request: refused.
	c2 := dialUnix(t, info.Socket)
	defer c2.Close()
	br2 := bufio.NewReader(c2)
	c2.Write(encodeRequest("host:transport-any"))
	if err := readStatus(br2); err != nil {
		t.Fatal(err)
	}
	c2.Write(encodeRequest("host:kill"))
	if err := readStatus(br2); err == nil || !strings.Contains(err.Error(), "host:kill") {
		t.Fatalf("kill after transport: %v", err)
	}
	for _, r := range adb.requests() {
		if r == "host:kill" {
			t.Fatal("server saw host:kill")
		}
	}
}

func TestADBWithoutMacAnswersFail(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 41)
	info := openADB(t, e, adb)
	e.rev.mu.Lock()
	delete(e.rev.targets, ADBName) // the Mac went away
	e.rev.mu.Unlock()
	got := roundTrip(t, info.Socket, "host:version")
	// The fake relay's "no Mac" error is not a refusal: the pane must keep its
	// automatic retries.
	if !strings.HasPrefix(got, "FAIL") || !strings.Contains(got, "Mac 打开手机通道失败") || strings.Contains(got, "Mac 拒绝打开手机通道") {
		t.Fatalf("got %q", got)
	}
	// Malformed length prefix.
	c := dialUnix(t, info.Socket)
	defer c.Close()
	c.Write([]byte("zzzzhost:version"))
	b, _ := io.ReadAll(c)
	if !strings.HasPrefix(string(b), "FAIL") {
		t.Fatalf("malformed: %q", b)
	}
}

func TestEnablePhoneChecksVersions(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 40)
	e.rev.set(ADBName, adb.addr)
	_, err := e.m.EnablePhone(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "版本不一致") {
		t.Fatalf("mismatch: %v", err)
	}
	if _, ok := e.m.Get(ADBName); ok {
		t.Fatal("channel left open after a version mismatch")
	}
	if e.m.TerminalEnv() != nil {
		t.Fatal("env set after a version mismatch")
	}
	adb.version.Store(41)
	st, err := e.m.EnablePhone(context.Background(), true)
	if err != nil || st.Local != 41 || st.Remote != 41 || st.Channel.TCP != e.m.opts.ADBTCP {
		t.Fatalf("%+v %v", st, err)
	}
	p := fmt.Sprint(e.m.opts.ADBTCP)
	if env := e.m.TerminalEnv(); len(env) != 3 || env[2] != "ANDROID_ADB_SERVER_HOST=127.0.0.1" || env[0] != "ADB_SERVER_SOCKET=tcp:127.0.0.1:"+p || env[1] != "ANDROID_ADB_SERVER_PORT="+p {
		t.Fatalf("tcp env %v", env)
	}
}

func TestEnablePhoneWorksWithoutADBClient(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.opts.ADBVersion = nil // no adb installed on the dev machine
	adb := newFakeADB(t, 41)
	e.rev.set(ADBName, adb.addr)
	st, err := e.m.EnablePhone(context.Background(), false)
	if err != nil {
		t.Fatalf("phone enable without adb: %v", err)
	}
	if st.Local != 0 || st.Remote != 41 || st.Channel.Socket == "" {
		t.Fatalf("status: %+v", st)
	}
	if _, ok := e.m.Get(ADBName); !ok {
		t.Fatal("channel not open")
	}
}

func TestPhoneForwardReachesPhonePort(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 41)
	openADB(t, e, adb)
	info, err := e.m.Open(context.Background(), Spec{Name: "phone-8100", Kind: Phone, Port: 8100, Serial: "R58M123"})
	if err != nil {
		t.Fatal(err)
	}
	c := dialUnix(t, info.Socket)
	defer c.Close()
	c.Write([]byte("hello phone"))
	got := make([]byte, 11)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "hello phone" {
		t.Fatalf("forward %q %v", got, err)
	}
	reqs := strings.Join(adb.requests(), ",")
	if !strings.Contains(reqs, "host:transport:R58M123,tcp:8100") {
		t.Fatalf("server saw %s", reqs)
	}
}

func TestIsKill(t *testing.T) {
	for req, want := range map[string]bool{
		"host:kill":                       true,
		"host-serial:emulator-5554:kill":  true,
		"host:killforward-all":            false,
		"host:version":                    false,
		"host-serial:x:killforward:tcp:1": false,
		"shell:kill":                      false,
	} {
		if isKill(req) != want {
			t.Errorf("isKill(%q) = %v", req, !want)
		}
	}
}

func TestProxyADBNamesTheOpenFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"no client", control.Disconnected("反向通道"), "Argo 客户端未连接"},
		{"mac refused", errors.New("打开通道 adb 失败：Mac 上没有打开通道 adb"), "Mac 拒绝打开手机通道"},
		{"adb server", errors.New("打开通道 adb 失败：连不上本地 127.0.0.1:5037：Connection refused"), "Mac 上的 adb server 不可用"},
		{"timeout", context.DeadlineExceeded, "连接 Mac 超时"},
		{"relay dropped", errors.New("网关已关闭"), "Mac 打开手机通道失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			go proxyADB(server, func() (io.ReadWriteCloser, error) { return nil, tc.err })
			client.SetDeadline(time.Now().Add(2 * time.Second))
			client.Write(encodeRequest("host:version"))
			b, _ := io.ReadAll(client)
			if !strings.HasPrefix(string(b), "FAIL") || !strings.Contains(string(b), tc.want) {
				t.Fatalf("got %q, want %q", b, tc.want)
			}
			// Only the Mac's own refusal may read as one.
			if refused := strings.Contains(string(b), "Mac 拒绝打开手机通道"); refused != (tc.name == "mac refused") {
				t.Fatalf("%s: refusal wording = %v in %q", tc.name, refused, b)
			}
		})
	}
}

// F-P2: the Agent/phone-tool path must not depend on the dev machine's adb.
func TestEnablePhoneForToolsSkipsLocalADBVersion(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.opts.ADBVersion = func() (int, error) { return 0, errors.New("adb: exec format error") }
	adb := newFakeADB(t, 41)
	e.rev.set(ADBName, adb.addr)
	st, err := e.m.EnablePhoneForTools(context.Background())
	if err != nil {
		t.Fatalf("tools path without a local adb: %v", err)
	}
	if st.Local != 0 || st.Remote != 41 || st.Channel.Socket == "" {
		t.Fatalf("status: %+v", st)
	}
}

func TestEnablePhoneStillNamesTheLocalADBFix(t *testing.T) {
	e := newTestEnv(t, 41)
	e.m.opts.ADBVersion = func() (int, error) { return 0, errors.New("adb: exec format error") }
	_, err := e.m.EnablePhone(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "adb version") || !strings.Contains(err.Error(), "移出 PATH") {
		t.Fatalf("CLI path must name the real next step: %v", err)
	}
	if !strings.Contains(err.Error(), "修复远程上的 adb") {
		t.Fatalf("CLI text: %v", err)
	}
}

func TestEnablePhoneForToolsIgnoresVersionMismatch(t *testing.T) {
	e := newTestEnv(t, 41)
	adb := newFakeADB(t, 40) // Mac server is older than the local client
	e.rev.set(ADBName, adb.addr)
	if _, err := e.m.EnablePhone(context.Background(), false); err == nil || !strings.Contains(err.Error(), "版本不一致") {
		t.Fatalf("CLI must still compare versions: %v", err)
	}
	st, err := e.m.EnablePhoneForTools(context.Background())
	if err != nil || st.Remote != 40 {
		t.Fatalf("tools path compared versions: %+v %v", st, err)
	}
}

// N7: adb's real missing-serial text and the three Mac open failures are
// translated and marked blocked.
func TestDeviceErrorNamesAMissingSerial(t *testing.T) {
	err := DeviceError(errors.New("error: device 'R1' not found"))
	if !strings.Contains(err.Error(), "没有找到这台手机") || !strings.Contains(err.Error(), "phone_devices") {
		t.Fatalf("missing serial: %v", err)
	}
	var ce *control.Error
	if !errors.As(err, &ce) || !ce.Blocked {
		t.Fatalf("missing serial not blocked: %v", err)
	}
}

func TestDeviceErrorBlocksMacOpenFailures(t *testing.T) {
	for _, msg := range []string{
		"Mac 上没有找到 adb：安装 platform-tools",
		"Mac 上的 adb server 不可用：连不上本地",
		"Mac 拒绝打开手机通道：off",
	} {
		var ce *control.Error
		if err := DeviceError(errors.New(msg)); !errors.As(err, &ce) || !ce.Blocked {
			t.Fatalf("%q not blocked: %v", msg, err)
		}
	}
}

// Q8: a relay that dropped is not a refusal, so the pane keeps retrying it.
func TestDeviceErrorKeepsATransientOpenFailureRetryable(t *testing.T) {
	err := DeviceError(errors.New("Mac 打开手机通道失败：网关已关闭"))
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Blocked {
		t.Fatalf("a transient open failure was blocked: %v", err)
	}
}

// closeFirstDeadline is a context whose deadline is reported only through
// Done/Err: the AfterFunc close always beats a read deadline, the order that
// happens at random when both fire at the same instant.
type closeFirstDeadline struct{ context.Context }

func (c closeFirstDeadline) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// silentADB accepts requests and never answers them.
func silentADB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "adb.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(io.Discard, c); c.Close() }()
		}
	}()
	return path
}

// A request the context ends keeps the context as its cause even when the
// connection close wins over the read deadline; otherwise a device-list
// timeout reaches the pane as "use of closed network connection".
func TestQueryAndDeviceStreamKeepTheContextCauseWhenTheCloseWins(t *testing.T) {
	socket := silentADB(t)
	for _, tc := range []struct {
		name string
		want error
		end  func(context.Context) (context.Context, func())
	}{
		{"cancel", context.Canceled, func(p context.Context) (context.Context, func()) { return context.WithCancel(p) }},
		{"deadline", context.DeadlineExceeded, func(p context.Context) (context.Context, func()) {
			ctx, cancel := context.WithCancel(p)
			return closeFirstDeadline{ctx}, cancel
		}},
	} {
		for _, call := range []struct {
			name string
			run  func(context.Context) error
		}{
			{"Query", func(ctx context.Context) error { _, err := Query(ctx, socket, "host:devices-l"); return err }},
			{"DeviceStream", func(ctx context.Context) error { _, err := DeviceStream(ctx, socket, "", "exec:true"); return err }},
		} {
			ctx, end := tc.end(context.Background())
			time.AfterFunc(50*time.Millisecond, end)
			err := call.run(ctx)
			end()
			if !errors.Is(err, tc.want) {
				t.Errorf("%s/%s: cause lost: %v", call.name, tc.name, err)
			}
		}
	}
}

// hangingTransportADB answers host:version (so EnablePhone succeeds) and then
// accepts host:transport* without replying until stopped, simulating a slow or
// hung Mac adb server / device adbd during phoneStream's handshake.
func hangingTransportADB(t *testing.T, version int) (addr string, entered <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	hit := make(chan struct{}, 8)
	t.Cleanup(func() {
		close(stop)
		ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := readRequest(br)
				if err != nil {
					return
				}
				if req == "host:version" {
					v := fmt.Sprintf("%04x", version)
					fmt.Fprintf(c, "OKAY%04x%s", len(v), v)
					return
				}
				if strings.HasPrefix(req, "host:transport") {
					select {
					case hit <- struct{}{}:
					default:
					}
					<-stop
				}
			}(c)
		}
	}()
	return ln.Addr().String(), hit
}

func TestPhoneStreamCancelUnblocksCloseDisableAndShutdown(t *testing.T) {
	for _, op := range []string{"close", "disable-phone", "shutdown"} {
		t.Run(op, func(t *testing.T) {
			// Create hangingTransportADB before newTestEnv so newTestEnv's
			// Shutdown cleanup runs while the fake ADB server is still hung.
			adbAddr, entered := hangingTransportADB(t, 41)
			e := newTestEnv(t, 41)
			e.rev.set(ADBName, adbAddr)
			if _, err := e.m.EnablePhone(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			info, err := e.m.Open(context.Background(), Spec{Name: "phone-8080", Kind: Phone, Port: 8080})
			if err != nil {
				t.Fatal(err)
			}
			client := dialUnix(t, info.Socket)
			defer client.Close()

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("phoneStream did not reach host:transport handshake")
			}

			done := make(chan error, 1)
			go func() {
				switch op {
				case "close":
					done <- e.m.Close(context.Background(), "phone-8080")
				case "disable-phone":
					done <- e.m.DisablePhone(context.Background())
				case "shutdown":
					e.m.Shutdown()
					done <- nil
				}
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s returned error: %v", op, err)
				}
			// Well below phoneStream's 30s requestWait handshake deadline (and
			// proxyADB's 5s half-close wait), while leaving headroom for
			// m.save()'s disk fsync under -p 8 -race load.
			case <-time.After(2 * time.Second):
				t.Fatalf("%s stalled waiting on phoneStream handshake", op)
			}
		})
	}
}

func TestPhoneStreamRespectsContextDeadlineAndCancel(t *testing.T) {
	adbAddr, entered := hangingTransportADB(t, 41)
	e := newTestEnv(t, 41)
	e.rev.set(ADBName, adbAddr)
	if _, err := e.m.EnablePhone(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Name: "phone-8080", Kind: Phone, Port: 8080}

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		stream, err := e.m.phoneStream(ctx, spec)
		if stream != nil {
			stream.Close()
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("phoneStream took %v, expected <=500ms", elapsed)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("phoneStream deadline err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		// Drain any pending signal from the deadline subtest.
		for len(entered) > 0 {
			<-entered
		}
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			stream, err := e.m.phoneStream(ctx, spec)
			if stream != nil {
				stream.Close()
			}
			errCh <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("phoneStream did not reach host:transport handshake")
		}
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("phoneStream cancel err = %v, want context.Canceled", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("phoneStream did not abort after ctx cancel")
		}
	})
}

type ctxInspectMac struct {
	mu           sync.Mutex
	onStart      func(context.Context) error
	closeCtxErrs []error
	closeCallers []control.Caller
	closeCount   int
}

func (f *ctxInspectMac) Request(ctx context.Context, op string, args any) error {
	if op == "phone.start" && f.onStart != nil {
		return f.onStart(ctx)
	}
	if op == "channel.close" {
		f.mu.Lock()
		f.closeCount++
		f.closeCtxErrs = append(f.closeCtxErrs, ctx.Err())
		f.closeCallers = append(f.closeCallers, control.CallerFromContext(ctx))
		f.mu.Unlock()
		return ctx.Err()
	}
	return ctx.Err()
}

func (f *ctxInspectMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), ctx.Err()
}

func TestEnableADBPreservesPreExistingBridgeAndUsesUncanceledRollback(t *testing.T) {
	t.Run("canceled-during-phone-start-rolls-back-with-live-ctx-and-caller", func(t *testing.T) {
		started := make(chan struct{})
		mac := &ctxInspectMac{}
		mac.onStart = func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		adb := newFakeADB(t, 41)
		rev := &fakeReverse{targets: map[string]string{ADBName: adb.addr}}
		m, err := New(Options{Dir: t.TempDir(), Mac: mac, Reverse: rev, ADBVersion: func() (int, error) { return 41, nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		caller := control.Caller{Run: "run-adb-1", Terminal: "term-adb-1"}
		ctx, cancel := context.WithCancel(control.WithCaller(context.Background(), caller))
		errCh := make(chan error, 1)
		go func() {
			_, err := m.enableADB(ctx, Spec{Name: ADBName, Kind: ADB, Target: ADBTarget}, true, true)
			errCh <- err
		}()
		<-started
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("enableADB err = %v, want context.Canceled", err)
		}
		if _, ok := m.Get(ADBName); ok {
			t.Fatal("freshly opened adb channel remained open after canceled phone.start")
		}
		mac.mu.Lock()
		defer mac.mu.Unlock()
		if mac.closeCount != 1 {
			t.Fatalf("channel.close count = %d, want 1", mac.closeCount)
		}
		if mac.closeCtxErrs[0] != nil {
			t.Fatalf("rollback channel.close received canceled ctx: %v", mac.closeCtxErrs[0])
		}
		if mac.closeCallers[0] != caller {
			t.Fatalf("rollback channel.close lost caller: got %+v, want %+v", mac.closeCallers[0], caller)
		}
	})

	t.Run("canceled-during-server-version-rolls-back-with-live-ctx", func(t *testing.T) {
		mac := &ctxInspectMac{}
		// Fake reverse points to a hanging TCP server that never answers host:version.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		versionHit := make(chan struct{}, 1)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					select {
					case versionHit <- struct{}{}:
					default:
					}
					_, _ = io.Copy(io.Discard, c)
				}(c)
			}
		}()
		rev := &fakeReverse{targets: map[string]string{ADBName: ln.Addr().String()}}
		m, err := New(Options{Dir: t.TempDir(), Mac: mac, Reverse: rev, ADBVersion: func() (int, error) { return 41, nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := m.EnablePhone(ctx, false)
			errCh <- err
		}()
		<-versionHit
		cancel()
		err = <-errCh
		if err == nil || !strings.Contains(err.Error(), "Mac 上的 adb server 没有响应") || !strings.Contains(err.Error(), "已关闭手机通道") {
			t.Fatalf("unexpected error for freshly rolled-back adb: %v", err)
		}
		if _, ok := m.Get(ADBName); ok {
			t.Fatal("freshly opened adb channel remained open after canceled ServerVersion")
		}
		mac.mu.Lock()
		defer mac.mu.Unlock()
		if mac.closeCount != 1 || mac.closeCtxErrs[0] != nil {
			t.Fatalf("rollback channel.close count=%d ctxErrs=%v, want 1 nil", mac.closeCount, mac.closeCtxErrs)
		}
	})

	t.Run("secondary-caller-failure-preserves-preexisting-live-bridge", func(t *testing.T) {
		mac := &ctxInspectMac{}
		adb := newFakeADB(t, 40) // Mac version 40 vs local 41
		rev := &fakeReverse{targets: map[string]string{ADBName: adb.addr}}
		m, err := New(Options{Dir: t.TempDir(), Mac: mac, Reverse: rev, ADBVersion: func() (int, error) { return 41, nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		// Pre-existing healthy adb bridge opened for phone tools (no local version check).
		st, err := m.EnablePhoneForTools(context.Background())
		if err != nil || st.Remote != 40 {
			t.Fatalf("EnablePhoneForTools: %+v %v", st, err)
		}

		// Secondary EnablePhone fails on version mismatch but must NOT close the live bridge.
		_, err = m.EnablePhone(context.Background(), false)
		if err == nil || !strings.Contains(err.Error(), "版本不一致") || !strings.Contains(err.Error(), "argo adb install") {
			t.Fatalf("expected version mismatch error, got: %v", err)
		}
		if strings.Contains(err.Error(), "已关闭手机通道") {
			t.Fatalf("error claimed channel was closed when pre-existing bridge stayed open: %v", err)
		}
		if _, ok := m.Get(ADBName); !ok {
			t.Fatal("pre-existing live adb bridge was destroyed by secondary version mismatch")
		}
		if got := roundTrip(t, st.Channel.Socket, "host:version"); got != "OKAY00040028" {
			t.Fatalf("pre-existing bridge stopped serving: %q", got)
		}

		// Secondary caller with canceled ctx failing ServerVersion must also preserve the live bridge.
		cctx, ccancel := context.WithCancel(context.Background())
		ccancel()
		_, err = m.EnablePhoneForTools(cctx)
		if err == nil || !strings.Contains(err.Error(), "Mac 上的 adb server 没有响应") {
			t.Fatalf("expected server-version error on canceled secondary caller, got: %v", err)
		}
		if strings.Contains(err.Error(), "已关闭手机通道") {
			t.Fatalf("error claimed channel was closed when pre-existing bridge stayed open: %v", err)
		}
		if _, ok := m.Get(ADBName); !ok {
			t.Fatal("pre-existing live adb bridge was destroyed by secondary canceled caller")
		}
		mac.mu.Lock()
		closes := mac.closeCount
		mac.mu.Unlock()
		if closes != 0 {
			t.Fatalf("unexpected channel.close RPCs for pre-existing bridge: %d", closes)
		}
	})

	t.Run("begin-shutdown-skips-rollback-rpc-and-preserves-state", func(t *testing.T) {
		started := make(chan struct{})
		mac := &ctxInspectMac{}
		mac.onStart = func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		adb := newFakeADB(t, 41)
		rev := &fakeReverse{targets: map[string]string{ADBName: adb.addr}}
		m, err := New(Options{Dir: t.TempDir(), Mac: mac, Reverse: rev, ADBVersion: func() (int, error) { return 41, nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := m.enableADB(ctx, Spec{Name: ADBName, Kind: ADB, Target: ADBTarget}, true, true)
			errCh <- err
		}()
		<-started
		m.BeginShutdown()
		cancel()
		<-errCh

		mac.mu.Lock()
		closes := mac.closeCount
		mac.mu.Unlock()
		if closes != 0 {
			t.Fatalf("enableADB sent %d rollback channel.close RPCs during BeginShutdown, want 0", closes)
		}
	})

	t.Run("concurrent-replacement-not-torn-down-by-stale-rollback", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		mac := &ctxInspectMac{}
		mac.onStart = func(ctx context.Context) error {
			close(started)
			<-release
			return errors.New("start failed")
		}
		adb := newFakeADB(t, 41)
		rev := &fakeReverse{targets: map[string]string{ADBName: adb.addr}}
		m, err := New(Options{Dir: t.TempDir(), Mac: mac, Reverse: rev, ADBVersion: func() (int, error) { return 41, nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Start(); err != nil {
			t.Fatal(err)
		}
		defer m.Shutdown()

		errCh := make(chan error, 1)
		go func() {
			_, err := m.enableADB(context.Background(), Spec{Name: ADBName, Kind: ADB, Target: ADBTarget}, true, true)
			errCh <- err
		}()
		<-started
		// Replace the adb channel while the first enableADB is blocked in phone.start.
		if err := m.Close(context.Background(), ADBName); err != nil {
			t.Fatal(err)
		}
		replacement, err := m.Open(context.Background(), Spec{Name: ADBName, Kind: ADB, Target: ADBTarget})
		if err != nil {
			t.Fatal(err)
		}
		mac.mu.Lock()
		closesBefore := mac.closeCount
		mac.mu.Unlock()

		close(release)
		if err := <-errCh; err == nil {
			t.Fatal("expected first enableADB to fail")
		}
		got, ok := m.Get(ADBName)
		if !ok || got.Socket != replacement.Socket {
			t.Fatalf("stale enableADB rollback tore down replacement bridge: ok=%v got=%+v", ok, got)
		}
		mac.mu.Lock()
		closesAfter := mac.closeCount
		mac.mu.Unlock()
		if closesAfter != closesBefore {
			t.Fatalf("stale rollback sent channel.close for replacement bridge (%d -> %d)", closesBefore, closesAfter)
		}
	})
}
