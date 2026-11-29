package phone

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"loom/internal/channel"
	"loom/internal/control"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPhoneHTTPActionValidation(t *testing.T) {
	s := &Service{} // no Channels: rejected ops must not reach do()
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	post := func(body string) int {
		res, err := http.Post(srv.URL+"/api/phone/action", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}
	for _, body := range []string{
		`{"op":"shell","command":"id"}`,
		`{"op":"install","path":"/tmp/app.apk"}`,
		`{"op":"devices"}`,
		`{"op":"tap"}`,
		`{"op":"text","text":"` + strings.Repeat("a", 4097) + `"}`,
		`{"op":`,
	} {
		if code := post(body); code != http.StatusBadRequest {
			t.Fatalf("%s → %d, want 400", body[:min(len(body), 40)], code)
		}
	}
}

func TestExplainDoesNotPatternMatchDeviceOutput(t *testing.T) {
	out := &channel.DeviceOutputError{
		Summary: "截图失败",
		Hint:    "解锁并点亮屏幕后重试。",
		Output:  "未授权；设备离线",
	}
	got := explain(out).Error()
	if !strings.Contains(got, "解锁并点亮屏幕后重试") || !strings.Contains(got, "设备输出：") {
		t.Fatalf("设备输出没有单独成段：%q", got)
	}
	if strings.Contains(got, "允许 USB 调试") {
		t.Fatalf("设备输出里的「未授权」触发了通道提示：%q", got)
	}
	if phoneErrorBlocked(out) {
		t.Fatal("设备输出被当成需要用户处理")
	}
}

func TestOpErrorClassifiesWrappedHandshakeTimeout(t *testing.T) {
	inner := fmt.Errorf("read handshake: %w", context.DeadlineExceeded)
	err := opError(channel.DeviceError(inner), 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "手机操作超时（30 秒）") {
		t.Fatalf("wrapped handshake timeout: %v", err)
	}
}

func TestExplainKeepsCleanupText(t *testing.T) {
	de := &channel.DeviceOutputError{Summary: "安装失败", Output: "INSTALL_FAILED_INVALID_APK", Cleanup: "Permission denied"}
	got := explain(de).Error()
	for _, want := range []string{"安装失败", "INSTALL_FAILED_INVALID_APK", "清理手机上的临时 APK 失败", "Permission denied"} {
		if !strings.Contains(got, want) {
			t.Fatalf("explain dropped %q: %q", want, got)
		}
	}
}

func TestOpErrorTimeoutIsRetryable(t *testing.T) {
	err := opError(context.DeadlineExceeded, 30*time.Second)
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Blocked {
		t.Fatalf("timeout should be retryable: %T %v", err, ce)
	}
}

func TestExplainNamesTheNextStepForMacTimeoutsAndRelayFailures(t *testing.T) {
	for _, tc := range []struct{ msg, want string }{
		{"Mac 命令 channel.open 超时（2m0s）", "检查 Mac 上的 Argo 是否在线"},
		{"连接 Mac 超时，手机不可用：context deadline exceeded", "检查 Mac 上的 Argo 是否在线"},
		{"手机通道不可用：Mac 打开手机通道失败：网关已关闭", "稍后再试"},
	} {
		err := explain(&control.Error{Msg: tc.msg, Code: control.CodeFailed})
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: no next step %q in %q", tc.msg, tc.want, err)
		}
		if phoneErrorBlocked(err) {
			t.Errorf("%q must stay retryable", tc.msg)
		}
	}
}

func TestActionCancelsWhenTheClientAborts(t *testing.T) {
	adb := newFakeADB(t)
	adb.mu.Lock()
	adb.holdInput = true
	adb.mu.Unlock()
	s := newPhoneService(t, adb)
	mux := http.NewServeMux()
	s.Register(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/phone/action", strings.NewReader(`{"op":"tap","x":1,"y":2}`))
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	waitFor(t, 5*time.Second, "the tap reaches the phone", func() bool { return adb.hasRequest("shell,v2,raw:input tap 1 2") })
	abort()
	waitFor(t, 5*time.Second, "the phone-side service is cancelled with the request", func() bool {
		adb.mu.Lock()
		defer adb.mu.Unlock()
		return adb.inputEnds == 1
	})
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("client error %v", err)
	}
}

func TestActionWaitingForTheMacTimesOutInChinese(t *testing.T) {
	adb := newFakeADB(t)
	mac := newGateMac()
	s := newColdService(t, adb, mac)
	ctx, cancel := context.WithTimeout(context.Background(), 1100*time.Millisecond)
	defer cancel()
	_, err := s.do(ctx, Request{Op: "key", Key: "BACK"})
	if err == nil {
		t.Fatal("the Mac never answered, yet the input succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "连接 Mac 超时（1 秒）") || strings.Contains(msg, "context deadline exceeded") {
		t.Fatalf("error %q", msg)
	}
	if !strings.Contains(msg, "检查 Mac 上的 Argo 是否在线") {
		t.Fatalf("no next step: %q", msg)
	}
	var ce *control.Error
	if !errors.As(err, &ce) || ce.Blocked {
		t.Fatalf("the Mac not answering is retryable: %T", err)
	}
}

func TestWaitText(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{2 * time.Minute, "2 分钟"},
		{2*time.Minute + 3*time.Millisecond, "2 分钟"},
		{30 * time.Second, "30 秒"},
		{90 * time.Second, "90 秒"},
		{time.Minute, "1 分钟"},
		{200 * time.Millisecond, "0 秒"},
	} {
		if got := waitText(c.d); got != c.want {
			t.Errorf("waitText(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func phoneReadRequestForTest(r *bufio.Reader) (string, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return "", err
	}
	var n uint64
	if _, err := fmt.Sscanf(string(head[:]), "%04x", &n); err != nil {
		return "", err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("等不到：%s", what)
}

func newGateMac() *gateMac {
	return &gateMac{entered: make(chan struct{}), release: make(chan struct{})}
}

func (m *gateMac) Request(ctx context.Context, op string, args any) error {
	if op != "channel.open" {
		return nil
	}
	m.mu.Lock()
	m.opens++
	m.mu.Unlock()
	m.once.Do(func() { close(m.entered) })
	select {
	case <-m.release:
		return m.err
	case <-ctx.Done():
		m.mu.Lock()
		m.cancels++
		m.mu.Unlock()
		return ctx.Err()
	}
}

// RequestResult: phone channels never ask the Mac to allocate a port.
func (m *gateMac) RequestResult(ctx context.Context, op string, args any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), m.Request(ctx, op, args)
}

func (m *gateMac) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.opens
}

func (m *gateMac) cancelled() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancels
}

func newColdService(t *testing.T, adb *fakeADB, mac channel.Mac) *Service {
	t.Helper()
	m, err := channel.New(channel.Options{Dir: t.TempDir(), Reverse: phoneReverse{adb.addr()}, Mac: mac,
		ADBVersion: func() (int, error) { return 41, nil }, Connected: func() bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return &Service{Channels: m}
}

type gateMac struct {
	mu      sync.Mutex
	opens   int
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	err     error // the answer once released; nil allows
	cancels int   // requests that ended because their context was cancelled
}

type phoneReverse struct{ addr string }

func (f phoneReverse) OpenReverse(ctx context.Context, name string) (io.ReadWriteCloser, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", f.addr)
}

func newPhoneService(t *testing.T, adb *fakeADB) *Service {
	t.Helper()
	m, err := channel.New(channel.Options{Dir: t.TempDir(), Reverse: phoneReverse{adb.addr()}, Mac: &fakeChannelMac{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := m.Open(ctx, channel.Spec{Name: channel.ADBName, Kind: channel.ADB, Target: channel.ADBTarget}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return &Service{Channels: m}
}

func phoneErrorBlocked(err error) bool {
	var ce *control.Error
	return errors.As(err, &ce) && ce.Blocked
}

type fakeADB struct {
	ln        net.Listener
	mu        sync.Mutex
	devs      string
	inputOut  string // what `input` prints on stdout
	inputErr  string // what `input` prints on stderr (shell v2 phones only)
	inputExit int    // the exit code of `input` (shell v2 phones only)
	legacy    bool   // a phone without shell_v2: exec:, no exit code
	// shell answers every other shell v2 command; nil is an empty success.
	shell     func(command string) (stdout, stderr string, exit byte)
	holdInput bool
	inputEnds int
	requests  []string
}

// phoneV2Reply is a finished shell v2 command as the phone sends it.
func phoneV2Reply(stdout, stderr string, exit byte) []byte {
	var b []byte
	for _, p := range []struct {
		id   byte
		data string
	}{{1, stdout}, {2, stderr}, {3, string([]byte{exit})}} {
		if p.data == "" {
			continue
		}
		h := []byte{p.id, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(h[1:], uint32(len(p.data)))
		b = append(append(b, h...), p.data...)
	}
	return b
}

func newFakeADB(t *testing.T) *fakeADB {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "adb.sock"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeADB{ln: ln, devs: "R58M123 device usb:1-1 product:x model:Pixel_9\n"}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	return f
}
func (f *fakeADB) addr() string                  { return f.ln.Addr().String() }
func (f *fakeADB) setDevices(v string)           { f.mu.Lock(); defer f.mu.Unlock(); f.devs = v }
func (f *fakeADB) hasRequest(prefix string) bool { return f.requestCount(prefix) > 0 }
func (f *fakeADB) requestCount(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}
func (f *fakeADB) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		req, err := phoneReadRequestForTest(br)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		devs, out, hold := f.devs, f.inputOut, f.holdInput
		stderr, exit, legacy := f.inputErr, f.inputExit, f.legacy
		f.mu.Unlock()
		switch {
		case req == "host:features" || (strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features")):
			list := "cmd,shell_v2"
			if legacy {
				list = "cmd"
			}
			fmt.Fprintf(c, "OKAY%04x%s", len(list), list)
			return
		case strings.HasPrefix(req, "host:transport"):
			fmt.Fprint(c, "OKAY")
		case req == "host:devices-l":
			fmt.Fprintf(c, "OKAY%04x%s", len(devs), devs)
			return
		case req == "host:version":
			fmt.Fprint(c, "OKAY00040029")
			return
		case strings.HasPrefix(req, "exec:input "), strings.HasPrefix(req, "shell,v2,raw:input "):
			fmt.Fprint(c, "OKAY")
			if hold {
				// Stay until the client ends the stream (cancel closes it).
				io.Copy(io.Discard, br)
				f.mu.Lock()
				f.inputEnds++
				f.mu.Unlock()
				return
			}
			if strings.HasPrefix(req, "exec:") {
				fmt.Fprint(c, out+stderr)
			} else {
				c.Write(phoneV2Reply(out, stderr, byte(exit)))
			}
			return
		case strings.HasPrefix(req, "exec:getprop"):
			fmt.Fprint(c, "OKAYPixel 9\n14\n")
			return
		case strings.HasPrefix(req, "shell,v2,raw:getprop"):
			fmt.Fprint(c, "OKAY")
			c.Write(phoneV2Reply("Pixel 9\n14\n", "", 0))
			return
		case strings.HasPrefix(req, "shell,v2,raw:"):
			fmt.Fprint(c, "OKAY")
			var stdout, stderr string
			var code byte
			if f.shell != nil {
				stdout, stderr, code = f.shell(strings.TrimPrefix(req, "shell,v2,raw:"))
			}
			c.Write(phoneV2Reply(stdout, stderr, code))
			return
		default:
			fmt.Fprint(c, "OKAY")
			return
		}
	}
}

func TestPhoneActivityWithoutVideo(t *testing.T) {
	var started, ended int
	s := &Service{Activity: func(c control.Caller, a Activity) func(bool) {
		if c.Run != "agent" || a.Op != "phone.tap" {
			t.Fatalf("activity: %+v %+v", c, a)
		}
		started++
		return func(ok bool) {
			if !ok {
				t.Fatal("activity failed")
			}
			ended++
		}
	}}
	end := s.activity(control.Caller{Run: "agent"}, Activity{Run: "agent", Op: "phone.tap"})
	end(true)
	if started != 1 || ended != 1 {
		t.Fatalf("activity callbacks %d/%d", started, ended)
	}
	mux := http.NewServeMux()
	s.Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/phone/live", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("live route still registered: %d", w.Code)
	}
}
