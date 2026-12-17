package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/tailtransport"
	"loom/internal/testisolate"
)

func lockPairTestServe(t *testing.T) *os.File {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lock, err := lockPID(defaultPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	return lock
}

func pairTestDialError(msg string, cause syscall.Errno) error {
	return &control.Error{Msg: msg, Code: control.CodeFailed, Err: &net.OpError{Op: "dial", Net: "unix", Err: cause}}
}

func TestServeLockErrorPreventsOfflineRevoke(t *testing.T) {
	lock := lockPairTestServe(t)
	dir, err := gateway.Dir()
	if err != nil {
		t.Fatal(err)
	}
	devices := gateway.OpenDevices(dir)
	dev, _, err := devices.Add("fixture", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// The extra link makes this exclusively held PID file unsafe to open.
	if err := os.Link(lock.Name(), lock.Name()+".extra"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"list"}, {"revoke", dev.ID}} {
		if err := devicesCommand(args); err == nil || !strings.Contains(err.Error(), lock.Name()) {
			t.Errorf("devices %v ignored lock error: %v", args, err)
		}
	}
	if _, err := planUninstall(); err == nil || !strings.Contains(err.Error(), lock.Name()) {
		t.Errorf("uninstall ignored lock error: %v", err)
	}
	if list, err := devices.List(); err != nil || len(list) != 1 || list[0].ID != dev.ID {
		t.Fatalf("device changed on lock error: %v, %v", list, err)
	}
}

func TestPairReportsLockErrorDuringStartup(t *testing.T) {
	lock := lockPairTestServe(t)
	err := pairWithControl(nil, func(context.Context, string, any, any) error {
		if err := os.Link(lock.Name(), lock.Name()+".extra"); err != nil {
			t.Fatal(err)
		}
		return pairTestDialError("control socket missing", syscall.ENOENT)
	})
	if err == nil || !strings.Contains(err.Error(), lock.Name()) {
		t.Fatalf("pair ignored lock error: %v", err)
	}
	// A fresh attempt must fail before initializing a new daemon.
	if err := ensureServe(); err == nil || !strings.Contains(err.Error(), lock.Name()) {
		t.Fatalf("startup ignored lock error: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(lock.Name()), "token")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock error reached token initialization: %v", err)
	}
}

func TestPairWaitsForStartingServe(t *testing.T) {
	first, second := lockPairTestServe(t), lockPairTestServe(t)
	alias := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(filepath.Dir(filepath.Dir(first.Name())), alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(filepath.Dir(second.Name())), alias+".next"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", alias)
	var calls int
	err := pairWithControl([]string{"--no-qr", "--host", "fixture.example"}, func(_ context.Context, method string, params, out any) error {
		if method != "gateway.pair" || params.(map[string]string)["host"] != "fixture.example" {
			t.Fatalf("pair request: %q %+v", method, params)
		}
		calls++
		socket, err := control.SocketPath()
		if err != nil || !sameFile(filepath.Dir(socket), filepath.Dir(first.Name())) {
			t.Fatalf("pair changed state on call %d: %s, %v", calls, socket, err)
		}
		switch calls {
		case 1:
			if err := os.Rename(alias+".next", alias); err != nil {
				t.Fatal(err)
			}
			return pairTestDialError("control socket missing", syscall.ENOENT)
		case 2:
			return pairTestDialError("control socket refused", syscall.ECONNREFUSED)
		case 3:
			*out.(*gateway.PairInfo) = gateway.PairInfo{Host: "fixture.example", Port: 6779, Code: "fixture-code"}
			return nil
		default:
			t.Fatal("pair RPC retried after it succeeded")
			return nil
		}
	})
	if err != nil || calls != 3 {
		t.Fatalf("pair with starting serve: calls=%d, err=%v", calls, err)
	}
}

func TestPairWaitsBeforeEnablingTailcat(t *testing.T) {
	lockPairTestServe(t)
	var calls int
	want := errors.New("tailcat enable failed")
	err := pairWithControl([]string{"--transport", "tailcat"}, func(_ context.Context, method string, params, out any) error {
		if method != "gateway.tailcat" || params.(map[string]string)["action"] != "enable" || out != nil {
			t.Fatalf("tailcat enable request: %q %+v %v", method, params, out)
		}
		calls++
		if calls == 1 {
			return pairTestDialError("control socket missing", syscall.ENOENT)
		}
		if calls > 2 {
			t.Fatal("tailcat handler error was retried")
		}
		return want
	})
	if err != want || calls != 2 {
		t.Fatalf("tailcat enable with starting serve: calls=%d, err=%v", calls, err)
	}
}

func TestPairTailcatEnablesOnceAndKeepsPairingAddress(t *testing.T) {
	lockPairTestServe(t)
	want := tailtransport.Code{Address: "fixture-relay", Host: "::1", Port: 4321, Fingerprint: "fixture-pin", Pair: "fixture-code"}
	var calls []string
	var err error
	output := captureStdout(t, func() {
		err = pairWithControl([]string{"--transport", "tailcat", "--no-qr", "--host", "::1"}, func(_ context.Context, method string, params, out any) error {
			values := params.(map[string]string)
			if method == "gateway.pair" {
				calls = append(calls, method)
				if values["host"] != want.Host {
					return fmt.Errorf("requested pairing host %q", values["host"])
				}
				*out.(*gateway.PairInfo) = gateway.PairInfo{Host: want.Host, Port: want.Port, Fingerprint: want.Fingerprint, Code: want.Pair}
				return nil
			}
			if method != "gateway.tailcat" {
				return fmt.Errorf("unexpected method %q", method)
			}
			action := values["action"]
			calls = append(calls, action)
			switch action {
			case "enable":
				if len(calls) == 1 {
					return pairTestDialError("control socket missing", syscall.ENOENT)
				}
				return nil
			case "address":
				return json.Unmarshal([]byte(`{"address":"fixture-relay"}`), out)
			default:
				return fmt.Errorf("unexpected Tailcat action %q", action)
			}
		})
	})
	if err != nil || !slices.Equal(calls, []string{"enable", "enable", "gateway.pair", "address"}) {
		t.Fatalf("pairing RPCs: %v, %v", calls, err)
	}
	for _, line := range strings.Split(output, "\n") {
		if raw, ok := strings.CutPrefix(line, "argotc1:"); ok {
			data, err := base64.RawURLEncoding.DecodeString(raw)
			if err != nil {
				t.Fatal(err)
			}
			var got tailtransport.Code
			if err := json.Unmarshal(data, &got); err != nil || got != want {
				t.Fatalf("pairing code: %+v, %v", got, err)
			}
			return
		}
	}
	t.Fatal("Tailcat pairing code was not printed")
}

func TestPairReturnsPermanentControlErrorsImmediately(t *testing.T) {
	lockPairTestServe(t)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"permission", pairTestDialError("control permission denied", syscall.EACCES)},
		{"lost reply", io.ErrUnexpectedEOF},
		{"RPC error", &control.Error{Msg: "invalid pairing host", Code: control.CodeUsage}},
		{"local serve", &control.Error{Msg: `未知方法 "gateway.pair"（Argo 版本可能不匹配）`, Code: control.CodeUsage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			err := pairWithControl(nil, func(context.Context, string, any, any) error {
				calls++
				if calls > 1 {
					t.Fatal("permanent error was retried")
				}
				return tc.err
			})
			if err != tc.err || calls != 1 {
				t.Fatalf("pair with permanent error: calls=%d, err=%v", calls, err)
			}
		})
	}
}

func TestPairWaitEndsOnCancellation(t *testing.T) {
	lockPairTestServe(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	err := waitForPairControl(ctx, func(context.Context, string, any, any) error {
		calls++
		if calls > 1 {
			t.Fatal("control retried after cancellation")
		}
		cancel()
		return pairTestDialError("control socket missing", syscall.ENOENT)
	}, "gateway.pair", nil, nil)
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled pair: calls=%d, err=%v", calls, err)
	}
}

func TestPairWaitEndsWhenServeExits(t *testing.T) {
	lock := lockPairTestServe(t)
	var calls int
	want := pairTestDialError("control socket missing", syscall.ENOENT)
	err := pairWithControl(nil, func(context.Context, string, any, any) error {
		calls++
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		return want
	})
	if err != want || calls != 1 {
		t.Fatalf("pair after serve exited: calls=%d, err=%v", calls, err)
	}
}

// macClient is a fake Mac for the real binary's gateway.
type macClient struct {
	t      *testing.T
	addr   string
	fp     string
	device string
	token  string
}

func (m *macClient) open(h map[string]any, body []byte) (*tls.Conn, *bufio.Reader, map[string]any, error) {
	conf := &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || gateway.Fingerprint(raw[0]) != m.fp {
				return errors.New("fingerprint mismatch")
			}
			return nil
		}}
	// The timeout also covers the TLS handshake, which a starved CPU can
	// stretch far past a loopback connect; it only bounds a hang.
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 20 * time.Second}, "tcp", m.addr, conf)
	if err != nil {
		return nil, nil, nil, err
	}
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	h["v"] = 1
	if h["op"] != "pair" {
		h["device"], h["token"] = m.device, m.token
	}
	b, _ := json.Marshal(h)
	conn.Write(append(b, '\n'))
	if body != nil {
		conn.Write(body)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		conn.Close()
		return nil, nil, nil, err
	}
	var reply map[string]any
	json.Unmarshal(line, &reply)
	return conn, r, reply, nil
}

func (m *macClient) health() (int, error) {
	conn, r, reply, err := m.open(map[string]any{"op": "http"}, nil)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if reply["ok"] != true {
		return 0, fmt.Errorf("http op: %v", reply)
	}
	// The Mac's local listener port, as WKWebView would send it.
	fmt.Fprintf(conn, "GET /api/health HTTP/1.1\r\nHost: 127.0.0.1:61234\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n", m.tokenForAPI())
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// tokenForAPI fetches loomd's HTTP token through the token op.
func (m *macClient) tokenForAPI() string {
	conn, _, reply, err := m.open(map[string]any{"op": "token"}, nil)
	if err != nil {
		m.t.Fatal(err)
	}
	conn.Close()
	tok, _ := reply["token"].(string)
	return tok
}

// freePort retains a testisolate lease until test cleanup, so participating
// tests cannot take the port between the probe and a gateway's later bind.
func freePort(t *testing.T) int {
	t.Helper()
	return testPort(t, 0)
}

// TestGatewayPairHTTPUpgradeRevoke drives the real binary: loomd pair, a
// TLS pairing, an http stream to /api/health, an upgrade after which the
// supervisor runs the new serve while ptyd and a terminal keep running, and
// revocation.
func TestGatewayPairHTTPUpgradeRevoke(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	data := filepath.Join(e.base, "home", "custom-data")
	e.env = append(e.env, "XDG_DATA_HOME="+data)
	gwPort := freePort(t) // fixed, so the re-executed serve listens on the same port
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:%d"}}`, gwPort)), 0600)
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)

	out, err = e.loomd("pair", "--host", "127.0.0.1")
	if err != nil {
		t.Fatalf("pair: %v %s", err, out)
	}
	if !strings.Contains(out, "▀") && !strings.Contains(out, "█") {
		t.Fatalf("no QR code in:\n%s", out)
	}
	var codeLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "argo1:") {
			codeLine = line
		}
	}
	code, err := gateway.ParseCode(codeLine)
	if err != nil || code.Port != gwPort {
		t.Fatalf("code %q: %+v %v", codeLine, code, err)
	}
	if info, err := os.Stat(filepath.Join(e.base, "config", "loom", "gateway", "key.pem")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("key.pem: %v %v", info, err)
	}

	m := &macClient{t: t, addr: fmt.Sprintf("127.0.0.1:%d", code.Port), fp: code.Fingerprint}
	conn, _, reply, err := m.open(map[string]any{"op": "pair", "secret": code.Secret, "name": "e2e Mac"}, nil)
	if err != nil || reply["ok"] != true {
		t.Fatalf("pair: %v %v", reply, err)
	}
	conn.Close()
	m.device, m.token = reply["device"].(string), reply["token"].(string)

	if tok := m.tokenForAPI(); tok != e.token {
		t.Fatalf("token op: %q", tok)
	}
	if code, err := m.health(); err != nil || code != http.StatusOK {
		t.Fatalf("health through gateway: %d %v", code, err)
	}
	if out, _ := e.loomd("devices", "list"); !strings.Contains(out, m.device) || !strings.Contains(out, "e2e Mac") {
		t.Fatalf("devices list: %s", out)
	}
	if out, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", "loomd.log")); strings.Contains(string(out), m.token) || strings.Contains(string(out), code.Secret) {
		t.Fatal("loomd.log contains a secret")
	}

	// A terminal that must survive the upgrade.
	proj := filepath.Join(e.base, "home", "proj")
	os.MkdirAll(proj, 0755)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("gw", []string{proj}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}
	var tm term
	if c := e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws.ID, "cwd": proj, "command": []string{"/bin/sh"}}, &tm); c != http.StatusOK {
		t.Fatalf("terminal: %d", c)
	}
	servePID, ptydPID := e.servePID(), e.ptydPID()

	installed := e.update()
	if !strings.HasPrefix(installed, filepath.Join(data, "loom", "bin")+"/") {
		t.Fatalf("installed outside custom data directory: %s", installed)
	}
	if target, err := os.Readlink(filepath.Join(e.base, "home", ".local", "bin", "argo")); err != nil || target != installed {
		t.Fatalf("~/.local/bin/argo → %s %v", target, err)
	}
	// The supervisor runs the new binary (a new serve process), gateway back up.
	// The wait ends on that state; the deadline only bounds a hang, and covers
	// the old serve's exit and the new one's boot on a starved CPU.
	deadline := time.Now().Add(60 * time.Second)
	for {
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", e.servePID()))
		if c, err := m.health(); err == nil && c == http.StatusOK && exe == installed {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(e.base, "state", "loom", "loomd.log"))
			t.Fatalf("serve did not come back on the new binary (exe %s):\n%s", exe, log)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if e.servePID() == servePID {
		t.Fatalf("serve pid %d unchanged; want a new serve from the supervisor", servePID)
	}
	if e.ptydPID() != ptydPID {
		t.Fatalf("ptyd restarted: %d → %d", ptydPID, e.ptydPID())
	}
	var list []term
	e.api(http.MethodGet, "/api/terminals?ws="+ws.ID, nil, &list)
	if len(list) != 1 || list[0].ID != tm.ID || !list[0].Alive {
		t.Fatalf("terminals after upgrade: %+v", list)
	}

	if out, err := e.loomd("devices", "revoke", m.device); err != nil {
		t.Fatalf("revoke: %v %s", err, out)
	}
	conn, _, reply, err = m.open(map[string]any{"op": "token"}, nil)
	if err != nil || reply["code"] != gateway.CodeAuth {
		t.Fatalf("revoked device: %v %v", reply, err)
	}
	conn.Close()
}

func TestGatewayPortInUseFailsServe(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	busy, _ := testListener(t, e.port())
	defer busy.Close()
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(fmt.Sprintf(`{"gateway":{"listen":%q}}`, busy.Addr().String())), 0600)
	out, err := e.loomd("serve", "--daemon", "--port", fmt.Sprint(e.port()))
	if err == nil || !strings.Contains(out, "已被占用") {
		t.Fatalf("serve with the gateway port taken: %v %s", err, out)
	}
}

// fakeTools puts systemctl, loginctl and crontab stand-ins on PATH that log
// their calls and keep the crontab in a file, so the user's real ones are
// never touched.
func fakeTools(t *testing.T, systemd, linger bool) (dir string) {
	dir = t.TempDir()
	home := filepath.Join(dir, "home")
	os.MkdirAll(home, 0700)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(bin, 0755)
	write := func(name, script string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	calls := filepath.Join(dir, "calls")
	tab := filepath.Join(dir, "crontab")
	if systemd {
		write("systemctl", fmt.Sprintf("echo systemctl \"$@\" >> %s\n", calls))
	}
	lingerValue := "no"
	if linger {
		lingerValue = "yes"
	}
	write("loginctl", fmt.Sprintf("echo %s\n", lingerValue))
	write("crontab", fmt.Sprintf(`echo crontab "$@" >> %[1]s
if [ "$1" = "-l" ]; then
  if [ -f %[2]s ]; then cat %[2]s; else echo "no crontab for user" >&2; exit 1; fi
elif [ "$1" = "-" ]; then cat > %[2]s
fi
`, calls, tab))
	t.Setenv("PATH", testisolate.Path(bin))
	return dir
}

func TestAutostartSystemdWhenLingering(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := fakeTools(t, true, true)
	if err := autostartCommand([]string{"enable"}); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(filepath.Join(dir, "config", "systemd", "user", "argo.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Type=oneshot", "KillMode=process", " serve --daemon", "WantedBy=default.target"} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("unit lacks %q:\n%s", want, unit)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "systemctl --user enable argo.service") {
		t.Fatalf("calls: %s", calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "crontab")); err == nil {
		t.Fatal("crontab written although systemd is usable")
	}
	if err := autostartCommand([]string{"disable"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config", "systemd", "user", "argo.service")); err == nil {
		t.Fatal("unit kept after disable")
	}
	calls, _ = os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "systemctl --user disable argo.service") {
		t.Fatalf("calls: %s", calls)
	}
}

func TestAutostartCrontabKeepsOtherEntries(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := fakeTools(t, true, false) // systemd without lingering: would not start at boot
	os.WriteFile(filepath.Join(dir, "crontab"), []byte("0 3 * * * backup\n"), 0600)
	for i := 0; i < 2; i++ { // idempotent
		if err := autostartCommand([]string{"enable"}); err != nil {
			t.Fatal(err)
		}
	}
	tab, _ := os.ReadFile(filepath.Join(dir, "crontab"))
	if strings.Count(string(tab), cronMarker) != 1 || !strings.Contains(string(tab), "0 3 * * * backup\n") || !strings.Contains(string(tab), "@reboot ") {
		t.Fatalf("crontab:\n%s", tab)
	}
	if err := autostartCommand([]string{"disable"}); err != nil {
		t.Fatal(err)
	}
	tab, _ = os.ReadFile(filepath.Join(dir, "crontab"))
	if string(tab) != "0 3 * * * backup\n" {
		t.Fatalf("crontab after disable: %q", tab)
	}
}

func TestAutostartCrontabFromEmpty(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := fakeTools(t, false, false)
	if err := autostartCommand([]string{"enable"}); err != nil {
		t.Fatal(err)
	}
	tab, _ := os.ReadFile(filepath.Join(dir, "crontab"))
	if !strings.HasPrefix(string(tab), "@reboot ") {
		t.Fatalf("crontab: %q", tab)
	}
	if err := autostartCommand([]string{"bogus"}); err == nil {
		t.Fatal("bad argument accepted")
	}
}

func installAutostartExe(t *testing.T, home string) string {
	t.Helper()
	t.Setenv("HOME", home)
	exe := filepath.Join(home, ".local", "bin", "argo")
	if err := os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestAutostartRejectsUnsafeExecutable(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := fakeTools(t, true, true)
	t.Chdir(dir)
	for _, home := range []string{"relative", dir + "/用户%h", dir + "/$HOME", dir + "/字\"符", dir + "/换\n行"} {
		installAutostartExe(t, home)
		if err := autostartEnable(io.Discard); err == nil {
			t.Errorf("accepted HOME %q", home)
		}
	}
	if exists(filepath.Join(dir, "calls")) {
		t.Fatal("unsafe paths reached the autostart tools")
	}
}

func TestAutostartQuotesExecutableWithSpaces(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, backend := range []string{"systemd", "crontab"} {
		t.Run(backend, func(t *testing.T) {
			dir := fakeTools(t, backend == "systemd", true)
			exe := installAutostartExe(t, filepath.Join(dir, "临时 Home\u3000👩\u200d💻"))
			if err := autostartCommand([]string{"enable"}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "crontab")
			command := `"` + exe + `" serve --daemon`
			want := "@reboot " + command + " >/dev/null 2>&1 " + cronMarker + "\n"
			if backend == "systemd" {
				path = filepath.Join(dir, "config", "systemd", "user", unitName)
				want = "ExecStart=" + command + "\n"
			}
			data, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(data), want) {
				t.Fatalf("want %q in %s: %v\n%s", want, path, err, data)
			}
		})
	}
}

func TestAutostartDaemonReloadFailureCleansUnitAndAllowsCrontabFallback(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := fakeTools(t, true, true)
	callsPath := filepath.Join(dir, "calls")
	unitPath := filepath.Join(dir, "config", "systemd", "user", unitName)
	systemctlPath := filepath.Join(dir, "bin", "systemctl")
	script := fmt.Sprintf(`#!/bin/sh
echo systemctl "$@" >> %q
case "$*" in
  "--user daemon-reload")
    echo "daemon-reload failed" >&2
    exit 11
    ;;
  "--user disable %s")
    echo "disable failed" >&2
    exit 12
    ;;
esac
`, callsPath, unitName)
	if err := os.WriteFile(systemctlPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	err := autostartCommand([]string{"enable"})
	if err == nil {
		t.Fatal("expected autostart enable to fail when daemon-reload fails")
	}
	if !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("expected daemon-reload error, got: %v", err)
	}
	if strings.Contains(err.Error(), "disable") {
		t.Fatalf("rollback before enable must not invoke systemctl disable: %v", err)
	}
	if _, statErr := os.Stat(unitPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be removed on daemon-reload failure, stat err: %v", unitPath, statErr)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "systemctl --user daemon-reload") {
		t.Fatalf("expected daemon-reload call, got:\n%s", calls)
	}
	if strings.Contains(string(calls), "systemctl --user enable "+unitName) || strings.Contains(string(calls), "systemctl --user disable "+unitName) {
		t.Fatalf("unexpected enable/disable calls:\n%s", calls)
	}

	// With lingering disabled, a subsequent enable must fall back cleanly to crontab.
	if err := os.WriteFile(filepath.Join(dir, "bin", "loginctl"), []byte("#!/bin/sh\necho no\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := autostartCommand([]string{"enable"}); err != nil {
		t.Fatalf("subsequent enable with lingering disabled failed: %v", err)
	}
	tab, err := os.ReadFile(filepath.Join(dir, "crontab"))
	if err != nil {
		t.Fatalf("expected crontab fallback after cleanup: %v", err)
	}
	if !strings.Contains(string(tab), "@reboot ") || !strings.Contains(string(tab), cronMarker) {
		t.Fatalf("unexpected crontab content:\n%s", tab)
	}
	if _, statErr := os.Stat(unitPath); !os.IsNotExist(statErr) {
		t.Fatalf("unit file unexpectedly recreated on crontab fallback: %v", statErr)
	}
}

func TestSwitchUnitRollbackBehavior(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("enable failure invokes disable and removes unit when disable succeeds", func(t *testing.T) {
		dir := fakeTools(t, true, true)
		callsPath := filepath.Join(dir, "calls")
		unitPath := filepath.Join(dir, "config", "systemd", "user", unitName)
		script := fmt.Sprintf(`#!/bin/sh
echo systemctl "$@" >> %q
case "$*" in
  "--user enable %s")
    echo "enable failed" >&2
    exit 13
    ;;
esac
`, callsPath, unitName)
		if err := os.WriteFile(filepath.Join(dir, "bin", "systemctl"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		err := switchUnit(unitPath, autostartUnit("/usr/local/bin/argo"), false, false)
		if err == nil || !strings.Contains(err.Error(), "exit status 13") {
			t.Fatalf("expected enable failure, got: %v", err)
		}
		if _, statErr := os.Stat(unitPath); !os.IsNotExist(statErr) {
			t.Fatalf("expected unit removed after successful disable rollback: %v", statErr)
		}
		calls, _ := os.ReadFile(callsPath)
		if !strings.Contains(string(calls), "systemctl --user disable "+unitName) {
			t.Fatalf("expected rollback to run systemctl disable:\n%s", calls)
		}
	})

	t.Run("enable failure preserves unit and reports both errors when disable fails", func(t *testing.T) {
		dir := fakeTools(t, true, true)
		callsPath := filepath.Join(dir, "calls")
		unitPath := filepath.Join(dir, "config", "systemd", "user", unitName)
		script := fmt.Sprintf(`#!/bin/sh
echo systemctl "$@" >> %q
case "$*" in
  "--user enable %s")
    echo "enable failed" >&2
    exit 13
    ;;
  "--user disable %s")
    echo "disable failed" >&2
    exit 14
    ;;
esac
`, callsPath, unitName, unitName)
		if err := os.WriteFile(filepath.Join(dir, "bin", "systemctl"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		err := switchUnit(unitPath, autostartUnit("/usr/local/bin/argo"), false, false)
		if err == nil || !strings.Contains(err.Error(), "exit status 13") || !strings.Contains(err.Error(), "exit status 14") {
			t.Fatalf("expected both enable and disable errors, got: %v", err)
		}
		if _, statErr := os.Stat(unitPath); statErr != nil {
			t.Fatalf("expected unit preserved when disable fails: %v", statErr)
		}
	})

	t.Run("existing unit preserved when daemon-reload fails", func(t *testing.T) {
		dir := fakeTools(t, true, true)
		unitPath := filepath.Join(dir, "config", "systemd", "user", unitName)
		if err := os.MkdirAll(filepath.Dir(unitPath), 0755); err != nil {
			t.Fatal(err)
		}
		content := autostartUnit("/usr/local/bin/argo")
		if err := os.WriteFile(unitPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
case "$*" in
  "--user daemon-reload") exit 15;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "bin", "systemctl"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		err := switchUnit(unitPath, content, true, false)
		if err == nil || !strings.Contains(err.Error(), "exit status 15") {
			t.Fatalf("expected daemon-reload failure, got: %v", err)
		}
		got, readErr := os.ReadFile(unitPath)
		if readErr != nil || string(got) != content {
			t.Fatalf("expected existing unit preserved, got %q (%v)", got, readErr)
		}
	})
}
