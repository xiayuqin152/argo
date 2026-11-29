package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/gateway"
	"loom/internal/testisolate"
)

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

	bin, err := os.ReadFile(e.bin)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bin)
	hexSum := hex.EncodeToString(sum[:])
	conn, _, reply, err = m.open(map[string]any{"op": "upgrade", "sha256": hexSum, "size": len(bin)}, bin)
	if err != nil || reply["ok"] != true {
		t.Fatalf("upgrade: %v %v", reply, err)
	}
	conn.Close()
	installed := filepath.Join(data, "loom", "bin", "dev-"+hexSum[:8], "argo")
	if reply["path"] != installed {
		t.Fatalf("installed at %v, want %s", reply["path"], installed)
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
