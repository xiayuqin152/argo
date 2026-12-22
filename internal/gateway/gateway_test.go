package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"loom/internal/apiproto"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/auth"
	"loom/internal/control"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Logf(format string, args ...any) {
	l.mu.Lock()
	fmt.Fprintf(&l.b, format+"\n", args...)
	l.mu.Unlock()
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type env struct {
	t        testing.TB
	g        *Gateway
	dir      string
	apiToken string
	apiDials atomic.Int64
	clock    *clock
	log      *logBuf
	addr     string
}

const testAPIToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// newEnv starts a gateway on a random loopback port in front of a fake
// loomd API that uses the real auth guard (Host and Origin checks).
func newEnv(t testing.TB, opt func(*Options)) *env {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"version":"test","host":%q}`, r.Host)
	})
	mux.HandleFunc("POST /api/echo", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(w, r.Body)
	})
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := &http.Server{Handler: auth.New(testAPIToken, auth.MemorySessions(testAPIToken)).Wrap(mux)}
	go api.Serve(apiLn)
	t.Cleanup(func() { api.Close() })

	e := &env{t: t, dir: t.TempDir(), apiToken: testAPIToken, clock: &clock{now: time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)}, log: &logBuf{}}
	o := Options{
		Listen: "127.0.0.1:0", Dir: e.dir, API: apiLn.Addr().String(), Token: testAPIToken,
		Version: "1.0.0", Commit: "abc", PTYD: 1, Logf: e.log.Logf, Now: e.clock.Now,
	}
	if opt != nil {
		opt(&o)
	}
	g, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	// DialContext reports this gateway's attempts through g.ctx. Counting
	// accepts on the API listener would include unrelated loopback probes.
	g.ctx = httptrace.WithClientTrace(g.ctx, &httptrace.ClientTrace{
		ConnectStart: func(_, addr string) {
			if addr == o.API {
				e.apiDials.Add(1)
			}
		},
	})
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	e.g = g
	e.addr = g.Addr().String()
	return e
}

// awaitPendingHandshakes waits until exactly n connections hold a
// pre-authentication slot.
func (e *env) awaitPendingHandshakes(n int) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.g.gate.mu.Lock()
		total := e.g.gate.total
		e.g.gate.mu.Unlock()
		if total == n {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("pending handshakes: %d, want %d", total, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// client is a fake Mac: TLS 1.3 with the certificate pinned by fingerprint.
type client struct {
	t      testing.TB
	addr   string
	fp     string
	device string
	token  string
	from   string // source address; any loopback address when empty
}

func (c *client) dial() (*tls.Conn, error) {
	conf := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // self-signed; pinned below like the Mac does
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 || Fingerprint(raw[0]) != c.fp {
				return errors.New("fingerprint mismatch")
			}
			return nil
		},
	}
	d := &net.Dialer{Timeout: 3 * time.Second}
	if c.from != "" {
		d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(c.from)}
	}
	return tls.DialWithDialer(d, "tcp", c.addr, conf)
}

type opened struct {
	conn  *tls.Conn
	r     *bufio.Reader
	reply map[string]any
}

func (o *opened) Read(p []byte) (int, error)  { return o.r.Read(p) }
func (o *opened) Write(p []byte) (int, error) { return o.conn.Write(p) }

// open sends a header (device and token filled in unless set) and reads
// the reply line.
func (c *client) open(h map[string]any) (*opened, error) {
	conn, err := c.dial()
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, ok := h["v"]; !ok {
		h["v"] = 1
	}
	if _, ok := h["device"]; !ok && h["op"] != "pair" {
		h["device"] = c.device
	}
	if _, ok := h["token"]; !ok && h["op"] != "pair" {
		h["token"] = c.token
	}
	b, _ := json.Marshal(h)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		conn.Close()
		return nil, err
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadBytes('\n')
	if err != nil {
		conn.Close()
		return nil, err
	}
	var reply map[string]any
	if err := json.Unmarshal(line, &reply); err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return &opened{conn: conn, r: r, reply: reply}, nil
}

func (c *client) mustOpen(h map[string]any) *opened {
	c.t.Helper()
	o, err := c.open(h)
	if err != nil {
		c.t.Fatalf("open %v: %v", h["op"], err)
	}
	if o.reply["ok"] != true {
		o.conn.Close()
		c.t.Fatalf("open %v: %v", h["op"], o.reply)
	}
	c.t.Cleanup(func() { o.conn.Close() })
	return o
}

// pair takes a new code from the gateway and pairs a client with it.
func (e *env) pair() *client {
	e.t.Helper()
	return e.pairFrom("")
}

// pairFrom pairs a client that dials from the loopback address from.
func (e *env) pairFrom(from string) *client {
	e.t.Helper()
	info, err := e.g.NewPairing("127.0.0.1")
	if err != nil {
		e.t.Fatal(err)
	}
	code, err := ParseCode(info.Code)
	if err != nil {
		e.t.Fatal(err)
	}
	c := &client{t: e.t, addr: net.JoinHostPort(code.Host, fmt.Sprint(code.Port)), fp: code.Fingerprint, from: from}
	o, err := c.open(map[string]any{"op": "pair", "secret": code.Secret, "name": "Test Mac"})
	if err != nil {
		e.t.Fatal(err)
	}
	o.conn.Close()
	if o.reply["ok"] != true {
		e.t.Fatalf("pair: %v", o.reply)
	}
	c.device, c.token = o.reply["device"].(string), o.reply["token"].(string)
	return c
}

func TestPairThenHTTPKeepsLoomdHostAndOriginChecks(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	if !strings.HasPrefix(c.device, "d") || len(c.token) != 43 {
		t.Fatalf("credentials: %q %q", c.device, c.token)
	}

	tok := c.mustOpen(map[string]any{"op": "token"})
	if tok.reply["token"] != testAPIToken {
		t.Fatalf("token op: %v", tok.reply)
	}

	// The Mac's local listener is 127.0.0.1:54321; requests keep that Host.
	h := c.mustOpen(map[string]any{"op": "http"})
	fmt.Fprintf(h, "GET /api/health HTTP/1.1\r\nHost: 127.0.0.1:54321\r\nAuthorization: Bearer %s\r\n\r\n", testAPIToken)
	resp, err := http.ReadResponse(h.r, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, resp.ContentLength))
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"host":"127.0.0.1:54321"`) {
		t.Fatalf("health: %d %s", resp.StatusCode, body)
	}
	// Keep-alive: a second request on the same stream, a POST with the
	// page's own Origin, passes loomd's Origin check.
	fmt.Fprintf(h, "POST /api/echo HTTP/1.1\r\nHost: 127.0.0.1:54321\r\nOrigin: http://127.0.0.1:54321\r\nAuthorization: Bearer %s\r\nContent-Length: 5\r\n\r\nhello", testAPIToken)
	resp, err = http.ReadResponse(h.r, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(io.LimitReader(resp.Body, resp.ContentLength))
	if resp.StatusCode != 200 || string(body) != "hello" {
		t.Fatalf("echo: %d %s", resp.StatusCode, body)
	}
	// The gateway does not add credentials: loomd still wants its token.
	h2 := c.mustOpen(map[string]any{"op": "http"})
	fmt.Fprintf(h2, "GET /api/health HTTP/1.1\r\nHost: 127.0.0.1:54321\r\n\r\n")
	resp, err = http.ReadResponse(h2.r, nil)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no argo token: %v %v", resp, err)
	}
}

func TestOnlyTLS13(t *testing.T) {
	e := newEnv(t, nil)
	conn, err := tls.Dial("tcp", e.addr, &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12})
	if err == nil {
		conn.Close()
		t.Fatal("TLS 1.2 handshake succeeded")
	}
	conn, err = tls.Dial("tcp", e.addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if v := conn.ConnectionState().Version; v != tls.VersionTLS13 {
		t.Fatalf("version %x", v)
	}
	conn.Close()
}

func TestFingerprintPinRejectsOtherCertificate(t *testing.T) {
	e := newEnv(t, nil)
	other := newEnv(t, nil)
	c := e.pair()
	c.addr = other.addr // same credentials, a different gateway (or a MITM)
	if _, err := c.dial(); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("dial with wrong pin: %v", err)
	}
}

func TestCertificateAndDevicesPersistPrivately(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	for name, want := range map[string]os.FileMode{"key.pem": 0600, "devices.json": 0600} {
		info, err := os.Stat(filepath.Join(e.dir, name))
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", name, info, err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(e.dir, "devices.json"))
	sum := sha256.Sum256([]byte(c.token))
	if bytes.Contains(b, []byte(c.token)) || !bytes.Contains(b, []byte(hex.EncodeToString(sum[:]))) {
		t.Fatalf("devices.json must store only the token hash: %s", b)
	}
	// The same certificate after a restart: the pin holds.
	fp := e.g.Fingerprint()
	g2, err := New(Options{Dir: e.dir, API: "127.0.0.1:1", Listen: "127.0.0.1:0"})
	if err != nil || g2.Fingerprint() != fp {
		t.Fatalf("reload: %v %s %s", err, g2.Fingerprint(), fp)
	}
	// A readable key is refused.
	os.Chmod(filepath.Join(e.dir, "key.pem"), 0644)
	if _, err := New(Options{Dir: e.dir, API: "127.0.0.1:1"}); err == nil {
		t.Fatal("group-readable key accepted")
	}
}

func TestPairingCodeIsOneTimeExpiresAndAnAddressStopsAfterFiveFailures(t *testing.T) {
	e := newEnv(t, nil)
	pairWith := func(c *client, secret string) map[string]any {
		o, err := c.open(map[string]any{"op": "pair", "secret": secret})
		if err != nil {
			t.Fatal(err)
		}
		o.conn.Close()
		return o.reply
	}
	newCode := func() (*client, Code) {
		info, _ := e.g.NewPairing("127.0.0.1")
		code, _ := ParseCode(info.Code)
		return &client{t: t, addr: e.addr, fp: code.Fingerprint}, code
	}

	c, code := newCode()
	if r := pairWith(c, code.Secret); r["ok"] != true {
		t.Fatalf("first use: %v", r)
	}
	if r := pairWith(c, code.Secret); r["ok"] == true || r["code"] != CodePair {
		t.Fatalf("replay: %v", r)
	}

	c, code = newCode()
	e.clock.Add(PairTTL)
	if r := pairWith(c, code.Secret); r["ok"] == true {
		t.Fatalf("expired: %v", r)
	}

	c, code = newCode()
	wrong := strings.Repeat("A", 22)
	for i := 0; i < PairMaxFailures; i++ {
		if r := pairWith(c, wrong); r["ok"] == true {
			t.Fatal("wrong secret paired")
		}
	}
	if r := pairWith(c, code.Secret); r["ok"] == true {
		t.Fatalf("code survived %d failures: %v", PairMaxFailures, r)
	}

	// Four failures leave it usable.
	c, code = newCode()
	for i := 0; i < PairMaxFailures-1; i++ {
		pairWith(c, wrong)
	}
	if r := pairWith(c, code.Secret); r["ok"] != true {
		t.Fatalf("after %d failures: %v", PairMaxFailures-1, r)
	}
}

func TestBadCredentialsAndRevocation(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	other := e.pair()
	for name, h := range map[string]map[string]any{
		"wrong token":     {"op": "token", "token": other.token},
		"unknown device":  {"op": "token", "device": "dffffffffffff"},
		"empty token":     {"op": "token", "token": ""},
		"no credentials":  {"op": "http", "device": "", "token": ""},
		"truncated token": {"op": "token", "token": c.token[:42]},
	} {
		o, err := c.open(h)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		o.conn.Close()
		if o.reply["ok"] == true || o.reply["code"] != CodeAuth {
			t.Fatalf("%s: %v", name, o.reply)
		}
	}
	ctl := c.mustOpen(map[string]any{"op": "control"})
	if err := e.g.Revoke(c.device); err != nil {
		t.Fatal(err)
	}
	ctl.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.Copy(io.Discard, ctl); err != nil && !isClosed(err) {
		t.Fatalf("control after revoke: %v", err)
	}
	if o, err := c.open(map[string]any{"op": "token"}); err != nil || o.reply["code"] != CodeAuth {
		t.Fatalf("revoked device: %v %v", o, err)
	}
	if o := other.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("other device lost access")
	}
}

func TestUnreadableDeviceTableIsNotAuthFailure(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	path := filepath.Join(e.dir, "devices.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A device table copied or edited by hand often ends up 0644; the gateway
	// refuses to trust it, but that is not the Mac's credential being revoked.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= FailLimit; i++ {
		o, err := c.open(map[string]any{"op": "token"})
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		o.conn.Close()
		if o.reply["ok"] == true || o.reply["code"] != CodeFailed {
			t.Fatalf("attempt %d: %v", i, o.reply)
		}
	}
	// CodeAuth would stop the Mac for good; a server-side read error is not
	// this address's failure, so it must not even count towards a ban.
	if e.g.limit.banned("127.0.0.1", e.clock.Now()) {
		t.Fatalf("unreadable device table banned the Mac: %s", e.log.String())
	}
	if !strings.Contains(e.log.String(), "device table") {
		t.Fatalf("real error not logged: %s", e.log.String())
	}
	// A damaged table is the same class of failure.
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if o, err := c.open(map[string]any{"op": "token"}); err != nil || o.reply["code"] != CodeFailed {
		t.Fatalf("damaged table: %v %v", o, err)
	}
	// Repairing it restores service without re-pairing.
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if o := c.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("device lost access after the table was repaired")
	}
}

func TestDeviceTableReadErrorWhileTaggingIsNotAuth(t *testing.T) {
	var once sync.Once
	e := newEnv(t, func(o *Options) {
		// Runs between the first Verify and the re-check under g.mu; make the
		// second read fail without touching the client's credentials.
		o.afterVerify = func() {
			once.Do(func() { _ = os.Chmod(filepath.Join(o.Dir, "devices.json"), 0644) })
		}
	})
	c := e.pair()
	o, err := c.open(map[string]any{"op": "token"})
	if err != nil {
		t.Fatal(err)
	}
	o.conn.Close()
	if o.reply["ok"] == true || o.reply["code"] != CodeFailed {
		t.Fatalf("re-check read error = %v", o.reply)
	}
	// The connection answers first and logs the real error right after, so
	// the log is waited for, not read the moment the reply arrives.
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(e.log.String(), "re-reading the device table") {
		if time.Now().After(deadline) {
			t.Fatalf("real error not logged: %s", e.log.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func isClosed(err error) bool {
	var ne net.Error
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || (errors.As(err, &ne) && !ne.Timeout()) || strings.Contains(err.Error(), "reset")
}

func TestUnsupportedVersionAndOp(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	if o, _ := c.open(map[string]any{"op": "token", "v": 2}); o == nil || o.reply["code"] != CodeVersion {
		t.Fatalf("v2: %v", o)
	}
	if o, _ := c.open(map[string]any{"op": "nope"}); o == nil || o.reply["code"] != CodeBadRequest {
		t.Fatalf("unknown op: %v", o)
	}
}

func TestRepeatedFailuresBanTheSourceAddress(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	// A second device on the same address keeps it known after c is revoked
	// (GW-2 drops the addresses only a revoked device used).
	e.pair()
	// A reply arrives before failure accounting and the deferred release of
	// the handshake slot. Keep these sequential attempts sequential on the
	// server too, including on a busy host.
	waitFailure := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; {
			e.g.gate.mu.Lock()
			pending := e.g.gate.perIP["127.0.0.1"]
			e.g.gate.mu.Unlock()
			if pending == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("failure handlers did not finish: %d; %s", pending, e.log.String())
			}
			time.Sleep(time.Millisecond)
		}
	}
	for i := 0; i <= FailLimit; i++ {
		o, err := c.open(map[string]any{"op": "token", "token": "bad"})
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		if o.reply["code"] != CodeAuth {
			o.conn.Close()
			t.Fatalf("attempt %d: %v", i, o.reply)
		}
		o.conn.Close()
		waitFailure()
	}
	// Receiving CodeAuth does not wait for the handler to record the
	// failure. Wait for the ban before accepting a new anonymous connection:
	// serve snapshots the limiter at accept time, before the TLS handshake.
	for deadline := time.Now().Add(5 * time.Second); !e.g.limit.banned("127.0.0.1", e.clock.Now()); {
		if time.Now().After(deadline) {
			t.Fatalf("failures were not recorded: %s", e.log.String())
		}
		time.Sleep(time.Millisecond)
	}
	// Banned: pairing is refused with CodeBanned...
	o, err := c.open(map[string]any{"op": "pair", "secret": "x"})
	if err != nil || o.reply["code"] != CodeBanned {
		t.Fatalf("banned address may pair: %v %v", o, err)
	}
	o.conn.Close()
	// ...but a paired device with good credentials is still served (审计 #7).
	if o := c.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("ban locked out a valid device")
	}
	// A revoked device gets the definite auth code, not EOF or "banned".
	if err := e.g.Revoke(c.device); err != nil {
		t.Fatal(err)
	}
	o, err = c.open(map[string]any{"op": "token"})
	if err != nil || o.reply["code"] != CodeAuth {
		t.Fatalf("revoked device on a banned address: %v %v", o, err)
	}
	o.conn.Close()
	waitFailure()
	e.clock.Add(BanTime)
	c2 := e.pair()
	if o := c2.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("ban did not lift")
	}
}

func TestTwentyFailuresDoNotBan(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	for i := 0; i < FailLimit; i++ {
		o, _ := c.open(map[string]any{"op": "token", "token": "bad"})
		o.conn.Close()
	}
	c.mustOpen(map[string]any{"op": "token"})
	// Failures older than the window do not count.
	e.clock.Add(FailWindow + time.Second)
	for i := 0; i < FailLimit; i++ {
		o, _ := c.open(map[string]any{"op": "token", "token": "bad"})
		o.conn.Close()
	}
	c.mustOpen(map[string]any{"op": "token"})
}

func TestLogsNeverContainSecrets(t *testing.T) {
	e := newEnv(t, nil)
	info, _ := e.g.NewPairing("127.0.0.1")
	code, _ := ParseCode(info.Code)
	c := e.pair()
	c.open(map[string]any{"op": "token", "token": c.token + "x"})
	c.open(map[string]any{"op": "pair", "secret": code.Secret}) // a voided code, logged as failure
	c.mustOpen(map[string]any{"op": "control"})
	time.Sleep(50 * time.Millisecond)
	logs := e.log.String()
	for _, secret := range []string{c.token, code.Secret, testAPIToken} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log contains a secret:\n%s", logs)
		}
	}
	if !strings.Contains(logs, "paired device") {
		t.Fatalf("expected pairing log:\n%s", logs)
	}
}

func TestConnectForwardsBothWays(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		conn, err := echo.Accept()
		if err != nil {
			return
		}
		io.Copy(conn, conn) // echoes until the client half-closes
		conn.Close()
	}()
	port := echo.Addr().(*net.TCPAddr).Port
	o := c.mustOpen(map[string]any{"op": "connect", "host": "127.0.0.1", "port": port})
	o.Write([]byte("ping over connect"))
	o.conn.CloseWrite()
	got, err := io.ReadAll(o)
	if err != nil || string(got) != "ping over connect" {
		t.Fatalf("echo: %q %v", got, err)
	}
	if r, _ := c.open(map[string]any{"op": "connect", "host": "127.0.0.1", "port": 0}); r.reply["code"] != CodeBadRequest {
		t.Fatalf("port 0: %v", r.reply)
	}
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := closed.Addr().(*net.TCPAddr).Port
	closed.Close()
	if r, _ := c.open(map[string]any{"op": "connect", "host": "127.0.0.1", "port": dead}); r.reply["code"] != CodeUnreachable {
		t.Fatalf("refused target: %v", r.reply)
	}
}

func readMsg(t *testing.T, o *opened) map[string]any {
	t.Helper()
	o.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := o.r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("control read: %v", err)
	}
	var m map[string]any
	json.Unmarshal(line, &m)
	return m
}

func sendMsg(o *opened, m map[string]any) {
	b, _ := json.Marshal(m)
	o.Write(append(b, '\n'))
}

func TestControlHelloAndReverseChannel(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Capabilities = []string{"mac"}; o.Build = 1264 })
	c := e.pair()

	if _, err := e.g.OpenReverse(context.Background(), "adb"); control.ExitCode(err) != control.CodeDisconnected {
		t.Fatalf("no Mac: %v", err)
	}
	ctl := c.mustOpen(map[string]any{"op": "control"})
	hello := readMsg(t, ctl)
	if hello["type"] != "hello" || hello["version"] != "1.0.0" || hello["proto"] != float64(1) || hello["api"] != float64(apiproto.Version) || hello["heartbeat"] != float64(15) {
		t.Fatalf("hello: %v", hello)
	}
	// The Mac compares its bundled loomd's build with this before pushing, so
	// an old Mac app does not have to upload 30 MB just to be refused.
	if hello["build"] != float64(1264) {
		t.Fatalf("hello build: %v", hello["build"])
	}
	if caps := fmt.Sprint(hello["capabilities"]); !strings.Contains(caps, "attach") || !strings.Contains(caps, "mac") {
		t.Fatalf("capabilities: %v", caps)
	}
	sendMsg(ctl, map[string]any{"type": "hello", "version": "mac-2.0", "capabilities": []string{"files"}})
	sendMsg(ctl, map[string]any{"type": "ping", "t": 7})
	if pong := readMsg(t, ctl); pong["type"] != "pong" || pong["t"] != float64(7) {
		t.Fatalf("pong: %v", pong)
	}
	if info, ok := e.g.Connected(); !ok || info.Version != "mac-2.0" || info.Device != c.device {
		t.Fatalf("connected: %v %v", info, ok)
	}

	type result struct {
		conn net.Conn
		err  error
	}
	res := make(chan result, 1)
	go func() {
		conn, err := e.g.OpenReverse(context.Background(), "adb")
		res <- result{conn, err}
	}()
	open := readMsg(t, ctl)
	if open["type"] != "open" || open["channel"] != "adb" || open["stream"] == "" {
		t.Fatalf("open: %v", open)
	}
	stream := open["stream"].(string)
	// Another paired device cannot take the stream.
	intruder := e.pair()
	if o, _ := intruder.open(map[string]any{"op": "attach", "stream": stream}); o == nil || o.reply["code"] != CodeUnknown {
		t.Fatalf("foreign attach: %v", o)
	}
	at := c.mustOpen(map[string]any{"op": "attach", "stream": stream})
	r := <-res
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.conn.Close()
	r.conn.Write([]byte("host:version"))
	buf := make([]byte, 12)
	if _, err := io.ReadFull(at, buf); err != nil || string(buf) != "host:version" {
		t.Fatalf("dev→Mac: %q %v", buf, err)
	}
	at.Write([]byte("OKAY"))
	buf = make([]byte, 4)
	if _, err := io.ReadFull(r.conn, buf); err != nil || string(buf) != "OKAY" {
		t.Fatalf("Mac→dev: %q %v", buf, err)
	}
	// A used stream id cannot be attached twice.
	if o, _ := c.open(map[string]any{"op": "attach", "stream": stream}); o == nil || o.reply["code"] != CodeUnknown {
		t.Fatalf("second attach: %v", o)
	}

	// The Mac can refuse an open.
	go func() {
		_, err := e.g.OpenReverse(context.Background(), "phone")
		res <- result{nil, err}
	}()
	open = readMsg(t, ctl)
	sendMsg(ctl, map[string]any{"type": "open-failed", "stream": open["stream"], "error": "目标端口未监听"})
	if r := <-res; r.err == nil || !strings.Contains(r.err.Error(), "目标端口未监听") {
		t.Fatalf("open-failed: %v", r.err)
	}

	// A caller that gives up does not leak the pending stream.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := e.g.OpenReverse(ctx, "slow"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	readMsg(t, ctl)
	e.g.mu.Lock()
	n := len(e.g.pending)
	e.g.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d pending streams left", n)
	}

	// Closing control fails waiting opens with Disconnected.
	go func() {
		_, err := e.g.OpenReverse(context.Background(), "late")
		res <- result{nil, err}
	}()
	readMsg(t, ctl)
	ctl.conn.Close()
	if r := <-res; control.ExitCode(r.err) != control.CodeDisconnected {
		t.Fatalf("after control closed: %v", r.err)
	}
	r.conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := r.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("attached stream survived control disconnect")
	}
}

func TestControlHeartbeat(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Heartbeat = 100 * time.Millisecond })
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	readMsg(t, ctl) // hello
	if m := readMsg(t, ctl); m["type"] != "ping" {
		t.Fatalf("expected ping: %v", m)
	}
	// Answering keeps it alive past three heartbeats.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		m := readMsg(t, ctl)
		sendMsg(ctl, map[string]any{"type": "pong", "t": m["t"]})
	}
	if _, ok := e.g.Connected(); !ok {
		t.Fatal("answered control dropped")
	}
	// Silence ends it.
	start := time.Now()
	ctl.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	io.Copy(io.Discard, ctl)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("silent control lived %v", d)
	}
	time.Sleep(20 * time.Millisecond)
	if _, ok := e.g.Connected(); ok {
		t.Fatal("silent control still registered")
	}
}

func TestControlMethodsOverSocket(t *testing.T) {
	e := newEnv(t, nil)
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	srv := control.NewServer()
	e.g.Register(srv)
	path, _ := control.SocketPath()
	if err := srv.Listen(path); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	var info PairInfo
	if err := control.Call(ctx, "gateway.pair", map[string]string{"host": "devbox.example"}, &info); err != nil {
		t.Fatal(err)
	}
	code, err := ParseCode(info.Code)
	if err != nil || code.Host != "devbox.example" || code.Fingerprint != e.g.Fingerprint() {
		t.Fatalf("code %q: %+v %v", info.Code, code, err)
	}
	c := e.pair()
	c.mustOpen(map[string]any{"op": "control"})
	time.Sleep(50 * time.Millisecond)
	var list []DeviceView
	if err := control.Call(ctx, "gateway.devices", nil, &list); err != nil || len(list) != 1 || !list[0].Connected || list[0].Hash != "" {
		t.Fatalf("devices: %+v %v", list, err)
	}
	if err := control.Call(ctx, "gateway.revoke", map[string]string{"id": c.device}, nil); err != nil {
		t.Fatal(err)
	}
	if err := control.Call(ctx, "gateway.revoke", map[string]string{"id": c.device}, nil); err == nil {
		t.Fatal("revoking twice succeeded")
	}
}

func TestAdvertisedHostPreservesIPv6Zone(t *testing.T) {
	addr := &net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 6779, Zone: "en0"}
	if got := advertisedHost(addr); got != "fe80::1%en0" {
		t.Fatalf("advertised host lost its link-local zone: %q", got)
	}
}

func TestNormalizePairingHost(t *testing.T) {
	for _, tt := range []struct{ host, want string }{
		{"DevBox.Example", "DevBox.Example"},
		{"XN--FA-HIA.DE", "XN--FA-HIA.DE"},
		{"[FE80::1%en0]", "FE80::1%en0"},
		{"fe80::1%EN0", "fe80::1%EN0"},
		{"fe80::1%25en0", "fe80::1%25en0"},
		{"fe80::1%25", "fe80::1%25"},
		{"fe80::1%2525en0", "fe80::1%2525en0"},
		{"例子.测试", "xn--fsqu00a.xn--0zwm56d"},
		{"FAẞ.de", "xn--fa-hia.de"},
		{"faß.de", "xn--fa-hia.de"},
		{"ＦＡẞ.de", "xn--fa-hia.de"},
		{"fass.de", "fass.de"},
		{"βόλος.com", "xn--nxasmm1c.com"},
		{"ΒΌΛΟΣ.com", "xn--nxasmq6b.com"},
		{"βόλοσ.com", "xn--nxasmq6b.com"},
		{"İ.example", "xn--i-9bb.example"},
		{"ÉXAMPLE.org", "xn--xample-9ua.org"},
		{"e\u0301xample.org", "xn--xample-9ua.org"},
	} {
		t.Run(tt.host, func(t *testing.T) {
			got, err := normalizePairingHost(tt.host)
			if err != nil || got != tt.want {
				t.Fatalf("normalize(%q) = %q, %v; want %q", tt.host, got, err, tt.want)
			}
			again, err := normalizePairingHost(got)
			if err != nil || again != got {
				t.Fatalf("normalization not idempotent: %q -> %q, %v", got, again, err)
			}
		})
	}
	for _, host := range []string{"a\u200db.com", "a\u200cb.com"} {
		if _, err := normalizePairingHost(host); err == nil {
			t.Fatalf("accepted invalid joiner in %q", host)
		}
	}
}

func TestNewPairingCanonicalizesHostForClients(t *testing.T) {
	e := newEnv(t, nil)
	for _, tt := range []struct {
		name string
		host string
		want string
	}{
		{name: "bracketed link local", host: "[fe80::1%en0]", want: "fe80::1%en0"},
		{name: "internationalized DNS", host: "例子.测试", want: "xn--fsqu00a.xn--0zwm56d"},
		{name: "ordinary DNS unchanged", host: "DevBox.Example", want: "DevBox.Example"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info, err := e.g.NewPairing(tt.host)
			if err != nil {
				t.Fatal(err)
			}
			code, err := ParseCode(info.Code)
			if err != nil {
				t.Fatalf("generated code %q does not parse: %v", info.Code, err)
			}
			if info.Host != tt.want || code.Host != tt.want {
				t.Fatalf("host = %q, parsed host = %q, want %q; code %q", info.Host, code.Host, tt.want, info.Code)
			}
		})
	}
}

func TestParseCode(t *testing.T) {
	fp := strings.Repeat("A", 43)
	secret := strings.Repeat("b", 22)
	for _, c := range []Code{
		{Host: "192.0.2.3", Port: 6779, Fingerprint: fp, Secret: secret},
		{Host: "fd00::1", Port: 1, Fingerprint: fp, Secret: secret},
		{Host: "fe80::1%en0", Port: 6779, Fingerprint: fp, Secret: secret},
		{Host: "devbox.example.org", Port: 65535, Fingerprint: fp, Secret: secret},
	} {
		got, err := ParseCode(c.String())
		if err != nil || got != c {
			t.Fatalf("%s: %+v %v", c, got, err)
		}
	}
	for _, bad := range []string{
		"loom2:h:1:" + fp + ":" + secret,
		"argo1:h:0:" + fp + ":" + secret,
		"argo1:h:1:" + fp[:40] + ":" + secret,
		"argo1:h:1:" + fp + ":" + secret[:20],
		"argo1::1:" + fp + ":" + secret,
		"argo1:" + fp + ":" + secret,
	} {
		if _, err := ParseCode(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// A remote that still runs Argo 1.0.9 prints loom1: codes; the Mac and
// `argo pair` accept them in ParseCode, and everything new is argo1:.
func TestParseCodeAcceptsThePrefixOfArgo109(t *testing.T) {
	fp := strings.Repeat("A", 43)
	secret := strings.Repeat("b", 22)
	want := Code{Host: "192.0.2.3", Port: 6779, Fingerprint: fp, Secret: secret}
	if !strings.HasPrefix(want.String(), "argo1:") {
		t.Fatalf("a new code starts with argo1:, got %q", want.String())
	}
	got, err := ParseCode("loom1:192.0.2.3:6779:" + fp + ":" + secret)
	if err != nil || got != want {
		t.Fatalf("old code: %+v %v", got, err)
	}
	if got.String() == "loom1:192.0.2.3:6779:"+fp+":"+secret {
		t.Fatal("a parsed old code must be written back with the new prefix")
	}
}

func TestIPKeyGroupsIPv6By64(t *testing.T) {
	if a, b := ipKey("2001:db8:1:2::1"), ipKey("2001:db8:1:2:ffff::9"); a != b {
		t.Fatalf("same /64 must share a key: %s %s", a, b)
	}
	if ipKey("2001:db8:1:3::1") == ipKey("2001:db8:1:2::1") {
		t.Fatal("different /64s must differ")
	}
	if ipKey("192.0.2.7") != "192.0.2.7" || ipKey("::ffff:192.0.2.7") != "192.0.2.7" {
		t.Fatal("IPv4 (also mapped) is its own key")
	}
}

func TestIPv6RotationWithinA64DoesNotEscapeTheBan(t *testing.T) {
	l := newLimiter()
	now := time.Now()
	for i := 0; i <= FailLimit; i++ {
		l.fail(fmt.Sprintf("2001:db8:1:2::%x", i+1), now)
	}
	if !l.banned("2001:db8:1:2:aaaa::1", now) {
		t.Fatal("rotating inside a /64 escaped the ban")
	}
}

// 审计 #6：陌生地址的错误尝试不能作废用户手里的配对码。
func TestStrangerCannotVoidThePairingCode(t *testing.T) {
	var p pairing
	now := time.Now()
	secret, _, _ := p.issue(now)
	for i := 0; i < 3*PairMaxFailures; i++ {
		if err := p.consume("wrong", "203.0.113.9", now); err == nil {
			t.Fatal("wrong secret accepted")
		}
	}
	// The stranger is stopped even with the right secret...
	if err := p.consume(secret, "203.0.113.9", now); err == nil {
		t.Fatal("a stopped address was served")
	}
	// ...and the user's address still pairs.
	if err := p.consume(secret, "198.51.100.1", now); err != nil {
		t.Fatalf("user blocked by a stranger: %v", err)
	}
}

func TestManyAddressesVoidTheCodeAfterPairMaxTotal(t *testing.T) {
	var p pairing
	now := time.Now()
	secret, _, _ := p.issue(now)
	for i := 0; i < PairMaxTotal; i++ {
		p.consume("wrong", fmt.Sprintf("203.0.113.%d", i+1), now)
	}
	if err := p.consume(secret, "198.51.100.1", now); err == nil {
		t.Fatal("code survived the global failure cap")
	}
	// A fresh code starts clean.
	secret, _, _ = p.issue(now)
	if err := p.consume(secret, "203.0.113.1", now); err != nil {
		t.Fatalf("new code: %v", err)
	}
}

func TestHandshakeGateLimitsGlobalAndPerIP(t *testing.T) {
	g := newHandshakeGate()
	var rel []func()
	for i := 0; i < MaxHandshakesPerIP; i++ {
		r, ok := g.acquire("192.0.2.1", false)
		if !ok {
			t.Fatalf("slot %d refused", i)
		}
		rel = append(rel, r)
	}
	if _, ok := g.acquire("192.0.2.1", false); ok {
		t.Fatal("per-address limit not enforced")
	}
	if _, ok := g.acquire("192.0.2.1", true); ok {
		t.Fatal("per-address limit not enforced for a known address")
	}
	rel[0]()
	rel[0]() // idempotent
	if r, ok := g.acquire("192.0.2.1", false); !ok {
		t.Fatal("released slot not reusable")
	} else {
		r()
	}
	// Strangers stop at the shared part; the reserve stays for known
	// device addresses.
	held := MaxHandshakesPerIP - 1
	for i := 0; ; i++ {
		_, ok := g.acquire(fmt.Sprintf("198.51.%d.%d", i/200, i%200+1), false)
		if !ok {
			if held != MaxHandshakes-ReservedHandshakes {
				t.Fatalf("strangers stopped at %d slots, want %d", held, MaxHandshakes-ReservedHandshakes)
			}
			break
		}
		held++
		if i > 2*MaxHandshakes {
			t.Fatal("stranger limit not enforced")
		}
	}
	for i := 0; ; i++ {
		_, ok := g.acquire(fmt.Sprintf("203.0.113.%d", i/MaxHandshakesPerIP+1), true)
		if !ok {
			if held != MaxHandshakes {
				t.Fatalf("known addresses stopped at %d slots in all, want %d", held, MaxHandshakes)
			}
			break
		}
		held++
		if i > 2*MaxHandshakes {
			t.Fatal("global limit not enforced")
		}
	}
}

// 审计 #8：握手前的连接有并发上限，超出的立即被关闭；释放后恢复。
func TestPreAuthConnectionsAreBounded(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	// The pairing handler releases its slot when it returns, after the client
	// already has the reply; flooding before that leaves one held connection
	// refused and lets the extra one take the slot freed a moment later.
	e.awaitPendingHandshakes(0)
	var held []net.Conn
	for i := 0; i < MaxHandshakesPerIP; i++ {
		conn, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	defer func() {
		for _, h := range held {
			h.Close()
		}
	}()
	e.awaitPendingHandshakes(MaxHandshakesPerIP) // every held connection owns a slot
	extra, err := net.Dial("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("extra pre-auth connection was kept open: %v", err)
	}
	for _, h := range held {
		h.Close()
	}
	held = nil
	deadline := time.Now().Add(3 * time.Second)
	for {
		o, err := c.open(map[string]any{"op": "token"})
		if err == nil && o.reply["ok"] == true {
			o.conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not recover after the flood: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 审计 #11：Verify 通过后、连接被标记设备之前发生 Revoke，这条连接必须被拒绝，
// 而不是作为已撤销设备的存活连接继续服务。
func TestRevokeBetweenVerifyAndTaggingDoesNotLeaveALiveStream(t *testing.T) {
	verified, revoked := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e := newEnv(t, func(o *Options) {
		o.afterVerify = func() {
			first := false
			once.Do(func() { first = true })
			if first {
				close(verified)
				<-revoked
			}
		}
	})
	c := e.pair()
	type result struct {
		o   *opened
		err error
	}
	done := make(chan result, 1)
	// pair() above never reaches Verify, so the first Verify is this one.
	go func() {
		o, err := c.open(map[string]any{"op": "control"})
		done <- result{o, err}
	}()
	<-verified
	if err := e.g.Revoke(c.device); err != nil {
		t.Fatal(err)
	}
	close(revoked)
	select {
	case r := <-done:
		if r.err == nil {
			defer r.o.conn.Close()
			if r.o.reply["ok"] == true || r.o.reply["code"] != CodeAuth {
				t.Fatalf("revoked device was served: %v", r.o.reply)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer")
	}
}

// 审计 #12：attach 已认领 pending 条目、但 OpenReverse 的调用方此时放弃，
// 迟到的 attach 流必须被关闭，不能留在无人读取的缓冲里泄漏。
func TestLateAttachAfterOpenerGaveUpIsClosed(t *testing.T) {
	claimed, release := make(chan struct{}), make(chan struct{})
	e := newEnv(t, func(o *Options) {
		o.afterClaim = func() {
			close(claimed)
			<-release
		}
	})
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	readMsg(t, ctl) // hello
	sendMsg(ctl, map[string]any{"type": "ping", "t": 1})
	readMsg(t, ctl) // pong: the control session is registered

	ctx, cancel := context.WithCancel(context.Background())
	openErr := make(chan error, 1)
	go func() {
		_, err := e.g.OpenReverse(ctx, "adb")
		openErr <- err
	}()
	stream := readMsg(t, ctl)["stream"].(string)
	attached := make(chan *opened, 1)
	go func() {
		o, _ := c.open(map[string]any{"op": "attach", "stream": stream})
		attached <- o
	}()
	<-claimed
	cancel()
	if err := <-openErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenReverse: %v", err)
	}
	close(release)
	o := <-attached
	if o == nil {
		t.Fatal("attach failed to connect")
	}
	defer o.conn.Close()
	o.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.Copy(io.Discard, o); err != nil && !isClosed(err) {
		t.Fatalf("late attach stream was left open: %v", err)
	}
}

// A client may open a reverse channel as soon as it reads the control ack
// (loomd channel open + a local connection arrives immediately). The control
// session must already be registered in that instant; registering it after
// the reply/hello left a window where OpenReverse answered "disconnected" and
// the channel's unix peer was reset.
func TestControlIsRegisteredBeforeItsAck(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	for i := 0; i < 30; i++ {
		ctl := c.mustOpen(map[string]any{"op": "control"})
		type result struct {
			conn net.Conn
			err  error
		}
		res := make(chan result, 1)
		go func() {
			conn, err := e.g.OpenReverse(context.Background(), "early")
			res <- result{conn, err}
		}()
		var stream string
		for stream == "" {
			m := readMsg(t, ctl)
			if m["type"] == "open" {
				stream, _ = m["stream"].(string)
			}
		}
		at := c.mustOpen(map[string]any{"op": "attach", "stream": stream})
		r := <-res
		if r.err != nil {
			t.Fatalf("iteration %d: OpenReverse right after the control ack: %v", i, r.err)
		}
		at.conn.Close()
		r.conn.Close()
		ctl.conn.Close()
	}
}

// Regression: OpenReverse racing with handleControl after registration must
// see the control session immediately while its "open" frame is strictly
// serialized after both {"ok":true} and "hello" on the wire.
func TestControlOpenReverseOrderedAfterAckAndHello(t *testing.T) {
	type openRes struct {
		conn net.Conn
		err  error
	}
	openCh := make(chan openRes, 1)
	var g *Gateway
	e := newEnv(t, func(o *Options) {
		o.beforeControlAck = func() {
			go func() {
				conn, err := g.OpenReverse(context.Background(), "early-race")
				openCh <- openRes{conn, err}
			}()
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				g.mu.Lock()
				n := len(g.pending)
				g.mu.Unlock()
				if n == 1 {
					break
				}
				time.Sleep(time.Millisecond)
			}
			// Hold ss.wmu briefly while OpenReverse is already queued in ss.send.
			time.Sleep(15 * time.Millisecond)
		}
	})
	g = e.g
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	defer ctl.conn.Close()

	first := readMsg(t, ctl)
	if first["type"] != "hello" {
		t.Fatalf("first control message after ok = %v, want hello", first)
	}
	second := readMsg(t, ctl)
	if second["type"] != "open" || second["channel"] != "early-race" {
		t.Fatalf("second control message = %v, want open for early-race", second)
	}
	streamID, _ := second["stream"].(string)
	if streamID == "" {
		t.Fatalf("missing stream id in open message: %v", second)
	}
	at := c.mustOpen(map[string]any{"op": "attach", "stream": streamID})
	defer at.conn.Close()
	res := <-openCh
	if res.err != nil {
		t.Fatalf("OpenReverse failed: %v", res.err)
	}
	defer res.conn.Close()
}

// Regression: if writing {"ok":true} or hello fails during handleControl,
// ss.wmu must still unlock cleanly so a concurrent OpenReverse unblocks and
// sees Disconnected instead of deadlocking.
func TestControlHandshakeWriteErrorUnlocksCleanly(t *testing.T) {
	log := &logBuf{}
	conn, peer := net.Pipe()
	peer.Close()

	openErr := make(chan error, 1)
	var g *Gateway
	g = &Gateway{
		ctx:     context.Background(),
		o:       Options{Heartbeat: time.Second, Logf: log.Logf, Now: time.Now},
		drops:   loadDisconnects(t.TempDir(), log.Logf),
		streams: map[*stream]struct{}{},
		pending: map[string]*pendingStream{},
	}
	g.o.beforeControlAck = func() {
		go func() {
			_, err := g.OpenReverse(context.Background(), "fail-race")
			openErr <- err
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			g.mu.Lock()
			n := len(g.pending)
			g.mu.Unlock()
			if n == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}

	s := &stream{Conn: conn, r: bufio.NewReader(conn), g: g}
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.handleControl(s, Device{ID: "dev-1", Name: "Test Mac"})
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handleControl did not return after handshake write failure")
	}
	select {
	case err := <-openErr:
		if err == nil {
			t.Fatal("expected OpenReverse error on closed handshake")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OpenReverse deadlocked on ss.wmu after handshake write failure")
	}
	g.mu.Lock()
	remainingControls := len(g.controls)
	remainingPending := len(g.pending)
	g.mu.Unlock()
	if remainingControls != 0 || remainingPending != 0 {
		t.Fatalf("leaked state after failed handshake: controls=%d pending=%d", remainingControls, remainingPending)
	}
	if !strings.Contains(log.String(), "reason=write_error") {
		t.Fatalf("expected write_error log, got: %s", log.String())
	}
}
