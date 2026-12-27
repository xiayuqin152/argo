package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Strangers in these tests dial from other loopback addresses (127.0.0.0/8
// is all loopback on Linux); the paired Mac dials from 127.0.0.1.

func (e *env) stranger(from string) *client {
	return &client{t: e.t, addr: e.addr, fp: e.g.fp, from: from}
}

func dialFrom(t testing.TB, from, addr string) net.Conn {
	t.Helper()
	d := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// awaitIdle waits until no connection from ip holds a pre-auth slot: its
// handlers have recorded their failures.
func (e *env) awaitIdle(ip string) {
	e.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		e.g.gate.mu.Lock()
		n := e.g.gate.perIP[ipKey(ip)]
		e.g.gate.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s still holds %d pre-auth slots; %s", ip, n, e.log.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// sendLine opens a TLS stream as c and sends one raw header line; it
// returns the reply line (empty when the gateway sent none).
func (c *client) sendLine(line string) string {
	c.t.Helper()
	conn, err := c.dial()
	if err != nil {
		c.t.Fatalf("dial from %s: %v", c.from, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(line)); err != nil {
		c.t.Fatal(err)
	}
	if !strings.HasSuffix(line, "\n") {
		conn.CloseWrite()
	}
	reply, _ := bufio.NewReader(conn).ReadString('\n')
	return reply
}

// ban makes the stranger at from fail FailLimit+1 times with bad
// credentials, the way the scanner of the audit did with bad headers.
func (e *env) ban(from string) {
	e.t.Helper()
	s := e.stranger(from)
	for i := 0; i <= FailLimit; i++ {
		if r := s.sendLine(`{"v":1,"op":"token","device":"dffffffffffff","token":"bad"}` + "\n"); !strings.Contains(r, CodeAuth) {
			e.t.Fatalf("attempt %d: %q", i, r)
		}
		e.awaitIdle(from)
	}
	for deadline := time.Now().Add(5 * time.Second); !e.g.limit.banned(from, e.clock.Now()); {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s was not banned: %s", from, e.log.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// expectClosedNow reports whether the gateway closes conn without waiting
// for it to speak: a read ends in EOF or a reset, not in the deadline.
func expectClosedNow(t *testing.T, conn net.Conn, what string) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err := conn.Read(make([]byte, 1))
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: the gateway kept the connection open (%v)", what, err)
	}
}

// G1: a banned address used to get a full TLS handshake and a header read
// on every connection; now it is closed at accept, costs no pre-auth slot,
// and the paired Mac on another address is unaffected.
func TestBannedStrangerIsClosedAtAccept(t *testing.T) {
	e := newEnv(t, nil)
	mac := e.pair()
	// With the clock fixed, this unrelated refusal sorts before the scanner's.
	e.brokenHandshakes("127.0.0.1", 1)
	const scanner = "127.0.0.2"
	e.ban(scanner)

	// A plain TCP connection that never says anything: before G1 the
	// gateway waited for its ClientHello (headerTimeout).
	conn := dialFrom(t, scanner, e.addr)
	defer conn.Close()
	expectClosedNow(t, conn, "banned stranger")
	if _, err := e.stranger(scanner).dial(); err == nil {
		t.Fatal("a banned stranger completed a TLS handshake")
	}
	e.awaitPendingHandshakes(0)
	if !strings.Contains(e.log.String(), scanner+" refused: banned, closed before the TLS handshake") {
		t.Fatalf("closing a banned stranger was not logged:\n%s", e.log.String())
	}
	sources := e.g.Refusals().Sources
	if !slices.ContainsFunc(sources, func(s RefusalSource) bool {
		return s.Address == scanner && s.Counts[RefusalBanned] >= 2 && s.Banned
	}) {
		t.Fatalf("refusal record for %s: %+v", scanner, sources)
	}

	if o := mac.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("the paired Mac lost access while a stranger is banned")
	}

	// Unban: the stranger is served (and refused on its merits) again.
	if err := e.g.Unban(scanner); err != nil {
		t.Fatal(err)
	}
	if r := e.stranger(scanner).sendLine(`{"v":1,"op":"token","device":"dffffffffffff","token":"bad"}` + "\n"); !strings.Contains(r, CodeAuth) {
		t.Fatalf("after unban: %q", r)
	}
	if err := e.g.Unban(scanner); !errors.Is(err, ErrNotBanned) {
		t.Fatalf("second unban: %v", err)
	}
}

// A ban on an address a paired device authenticated from keeps the old
// rule: credentials are checked, only pairing is refused (审计 #7). The
// address is known from devices.json after a restart, before the Mac has
// authenticated again, so an upgrade does not lock it out.
func TestKnownDeviceAddressSurvivesARestartAndABan(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	readMsg(t, ctl) // hello: Touch follows it
	for deadline := time.Now().Add(5 * time.Second); ; {
		list, _ := e.g.devices.List()
		if len(list) == 1 && len(list[0].Addrs) == 1 && list[0].Addrs[0].Addr == "127.0.0.1" && !list[0].Addrs[0].Last.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("control stream did not record the address: %+v", list)
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctl.conn.Close()
	e.g.Close()

	e2 := newEnv(t, func(o *Options) { o.Dir = e.dir })
	if !e2.g.known.has("127.0.0.1", e2.clock.Now()) || e2.g.known.has("127.0.0.2", e2.clock.Now()) {
		t.Fatal("known addresses after restart are not the devices' last addresses")
	}
	c.addr = e2.addr
	for i := 0; i <= FailLimit; i++ {
		o, err := c.open(map[string]any{"op": "token", "token": "bad"})
		if err != nil || o.reply["code"] != CodeAuth {
			t.Fatalf("attempt %d: %v %v", i, o, err)
		}
		o.conn.Close()
		e2.awaitIdle("127.0.0.1")
	}
	if !e2.g.limit.banned("127.0.0.1", e2.clock.Now()) {
		t.Fatal("not banned")
	}
	if o := c.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("ban locked the paired Mac out after a restart")
	}
	if o, err := c.open(map[string]any{"op": "pair", "secret": "x"}); err != nil || o.reply["code"] != CodeBanned {
		t.Fatalf("banned known address may pair: %v %v", o, err)
	}
}

// devices.json written by a gateway before G1 has no addr: the device keeps
// working without pairing again, and its next control stream records it.
func TestDeviceTableWithoutAddressesStillAuthenticates(t *testing.T) {
	dir := t.TempDir()
	const token = "oldtoken-oldtoken-oldtoken-oldtoken-0123456"
	old := fmt.Sprintf(`{"devices":[{"id":"d0123456789ab","name":"Mac","hash":%q,"created":"2026-10-01T00:00:00Z","lastSeen":"2026-11-04T00:00:00Z"}]}`, hashToken(token))
	if err := os.WriteFile(filepath.Join(dir, "devices.json"), []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, func(o *Options) { o.Dir = dir })
	c := &client{t: t, addr: e.addr, fp: e.g.fp, device: "d0123456789ab", token: token}
	if o := c.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("old device table: device rejected")
	}
	ctl := c.mustOpen(map[string]any{"op": "control"})
	readMsg(t, ctl)
	for deadline := time.Now().Add(5 * time.Second); ; {
		b, _ := os.ReadFile(filepath.Join(dir, "devices.json"))
		if strings.Contains(string(b), `"addr": "127.0.0.1"`) && strings.Contains(string(b), hashToken(token)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("address not recorded: %s", b)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// G1: sixteen strangers holding sixteen silent connections each used to
// take all 256 pre-auth slots, so the paired Mac's next stream closed in its
// TLS handshake. Strangers now share 192; the rest is for known addresses.
func TestStrangerFloodFromManyAddressesLeavesThePairedMacASlot(t *testing.T) {
	e := newEnv(t, nil)
	mac := e.pair()
	e.awaitPendingHandshakes(0)
	const sources = MaxHandshakes / MaxHandshakesPerIP
	var held []net.Conn
	defer func() {
		for _, h := range held {
			h.Close()
		}
	}()
	for i := 0; i < sources; i++ {
		from := fmt.Sprintf("127.0.0.%d", i+2)
		for j := 0; j < MaxHandshakesPerIP; j++ {
			held = append(held, dialFrom(t, from, e.addr))
		}
	}
	// Every flood connection either holds a slot or was refused as busy.
	busy := func() int {
		n := 0
		for _, s := range e.g.Refusals().Sources {
			n += s.Counts[RefusalBusy]
		}
		return n
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		e.g.gate.mu.Lock()
		total := e.g.gate.total
		e.g.gate.mu.Unlock()
		if total+busy() == len(held) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("flood not settled: %d held + %d refused of %d", total, busy(), len(held))
		}
		time.Sleep(5 * time.Millisecond)
	}
	o, err := mac.open(map[string]any{"op": "token"})
	if err != nil || o.reply["token"] != testAPIToken {
		t.Fatalf("the paired Mac could not connect during a flood from %d addresses: %v %v", sources, o, err)
	}
	o.conn.Close()
	ctl := mac.mustOpen(map[string]any{"op": "control"})
	if hello := readMsg(t, ctl); hello["type"] != "hello" {
		t.Fatalf("control during the flood: %v", hello)
	}
	e.g.gate.mu.Lock()
	strangers := e.g.gate.strangers
	e.g.gate.mu.Unlock()
	if strangers != MaxHandshakes-ReservedHandshakes {
		t.Fatalf("strangers hold %d slots, want %d", strangers, MaxHandshakes-ReservedHandshakes)
	}
	// The reserve is not for strangers: a new address is refused.
	late := dialFrom(t, "127.0.0.200", e.addr)
	defer late.Close()
	expectClosedNow(t, late, "stranger beyond the shared slots")
}

// G2: the scanner of the audit wrote one log line per refusal. One source
// now gets the first line of each reason and one summary per window.
func TestRefusalsOfOneSourceAreMergedPerWindow(t *testing.T) {
	e := newEnv(t, nil)
	const scanner = "127.0.0.3"
	s := e.stranger(scanner)
	for i := 0; i < 4; i++ {
		if r := s.sendLine("GET / HTTP/1.1\n"); !strings.Contains(r, CodeBadRequest) {
			t.Fatalf("malformed %d: %q", i, r)
		}
		e.awaitIdle(scanner)
	}
	for i := 0; i < 3; i++ {
		s.sendLine("")
		e.awaitIdle(scanner)
	}
	log := e.log.String()
	if n := strings.Count(log, scanner+" refused: malformed header"); n != 1 {
		t.Fatalf("malformed header logged %d times, want the first only:\n%s", n, log)
	}
	if n := strings.Count(log, scanner+" refused: no header"); n != 1 {
		t.Fatalf("no header logged %d times, want the first only:\n%s", n, log)
	}
	e.g.flushRefusals(e.clock.Now(), false)
	if strings.Contains(e.log.String(), "times since") {
		t.Fatalf("summary before the window ended:\n%s", e.log.String())
	}
	e.clock.Add(RefusalLogWindow)
	e.g.flushRefusals(e.clock.Now(), false)
	want := scanner + " refused 7 times since 12:00:00 (the first of each reason is logged above): no header 3, malformed header 4"
	if !strings.Contains(e.log.String(), want) {
		t.Fatalf("missing summary %q:\n%s", want, e.log.String())
	}
	// A new window logs its first refusal again.
	s.sendLine("GET / HTTP/1.1\n")
	e.awaitIdle(scanner)
	if n := strings.Count(e.log.String(), scanner+" refused: malformed header"); n != 2 {
		t.Fatalf("first refusal of a new window logged %d times in all, want 2:\n%s", n, e.log.String())
	}
	// A window with nothing suppressed has no summary; Close flushes the
	// one still open.
	s.sendLine("GET / HTTP/1.1\n")
	e.awaitIdle(scanner)
	e.g.Close()
	if n := strings.Count(e.log.String(), "times since"); n != 2 {
		t.Fatalf("summaries: %d, want 2 (one per window with merged lines):\n%s", n, e.log.String())
	}
	src := e.g.Refusals().Sources
	if len(src) != 1 || src[0].Total != 9 || src[0].Counts[RefusalMalformed] != 6 || src[0].Counts[RefusalNoHeader] != 3 || src[0].Banned {
		t.Fatalf("refusal record: %+v", src)
	}
}

func noneBanned(string) bool { return false }

func TestRefusalLogKeepsDistinctSourcesApart(t *testing.T) {
	r := newRefusals()
	now := time.Date(2026, 11, 5, 11, 47, 17, 0, time.UTC)
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.1"} {
		r.add(ip, RefusalTLS, now, noneBanned)
	}
	lines := r.flush(now.Add(RefusalLogWindow), false)
	if len(lines) != 1 || !strings.Contains(lines[0], "192.0.2.1 refused 2 times since 11:47:17") {
		t.Fatalf("summaries: %q", lines)
	}
}

func TestRefusalTableIsBoundedAndPruned(t *testing.T) {
	r := newRefusals()
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	for i := 0; i < MaxRefusalSources+10; i++ {
		r.add(fmt.Sprintf("198.51.%d.%d", i/200, i%200+1), RefusalTLS, now.Add(time.Duration(i)*time.Second), noneBanned)
	}
	list := r.list()
	if len(list) != MaxRefusalSources || list[len(list)-1].Address != "198.51.0.11" {
		t.Fatalf("table not bounded by evicting the oldest: %d, last %s", len(list), list[len(list)-1].Address)
	}
	later := now.Add(RefusalKeep + time.Hour)
	r.flush(later, false)
	r.prune(later, func(key string) bool { return key == "198.51.1.1" })
	if list := r.list(); len(list) != 1 || list[0].Address != "198.51.1.1" {
		t.Fatalf("prune kept %+v", list)
	}
}

func TestRefusalsAndUnbanOverHTTP(t *testing.T) {
	var current *Gateway
	mux := http.NewServeMux()
	RegisterHTTP(mux, func() *Gateway { return current })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func() map[string]any {
		t.Helper()
		res, err := http.Get(srv.URL + "/api/gateway/refusals")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var v map[string]any
		if err := json.NewDecoder(res.Body).Decode(&v); err != nil || res.StatusCode != 200 {
			t.Fatalf("GET: %d %v", res.StatusCode, err)
		}
		return v
	}
	unban := func(body string) int {
		t.Helper()
		res, err := http.Post(srv.URL+"/api/gateway/unban", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if v := get(); v["enabled"] != false {
		t.Fatalf("no gateway: %v", v)
	}
	if code := unban(`{"address":"127.0.0.2"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("unban without a gateway: %d", code)
	}
	e := newEnv(t, nil)
	current = e.g
	e.ban("127.0.0.2")
	v := get()
	src, _ := v["sources"].([]any)
	if v["enabled"] != true || v["listen"] != e.addr || v["banSeconds"] != float64(BanTime/time.Second) || v["tlsFailLimit"] != float64(TLSFailLimit) || len(src) != 1 {
		t.Fatalf("report: %v", v)
	}
	if s := src[0].(map[string]any); s["address"] != "127.0.0.2" || s["banned"] != true || s["bannedUntil"] == nil || s["counts"].(map[string]any)[RefusalAuth] != float64(FailLimit+1) {
		t.Fatalf("source: %v", s)
	}
	if code := unban(`{}`); code != http.StatusBadRequest {
		t.Fatalf("unban without address: %d", code)
	}
	if code := unban(`{"address":"127.0.0.2"}`); code != http.StatusOK {
		t.Fatalf("unban: %d", code)
	}
	if code := unban(`{"address":"127.0.0.2"}`); code != http.StatusNotFound {
		t.Fatalf("unban twice: %d", code)
	}
	if s := get()["sources"].([]any)[0].(map[string]any); s["banned"] != false {
		t.Fatalf("still banned after unban: %v", s)
	}
}
