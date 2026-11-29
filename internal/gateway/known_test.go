package gateway

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"
)

// Review GW-1..GW-3 (review_batch3): the paired Mac must reach the gateway
// after changing exits, behind an exit someone else got banned, and after
// its own network dropped TLS handshakes; a revoked device's addresses stop
// being known; a banned source stays listed for unbanning.

func (e *env) awaitAddrs(device string, want ...string) {
	e.t.Helper()
	var got []string
	for deadline := time.Now().Add(5 * time.Second); ; {
		got = nil
		list, _ := e.g.devices.List()
		for _, d := range list {
			if d.ID == device {
				for _, a := range d.Addrs {
					if a.Last.IsZero() {
						e.t.Fatalf("address %s has no time", a.Addr)
					}
					got = append(got, a.Addr)
				}
			}
		}
		if slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("addresses of %s: %v, want %v", device, got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// GW-1 a: the Mac used the office exit, went home, and comes back through
// the office exit after loomd restarted, while another client behind that
// exit got it banned. Before, only the last address was kept.
func TestMacKeepsRecentExitsAcrossARestartWhileANeighbourIsBanned(t *testing.T) {
	e := newEnv(t, nil)
	const office, home, tether = "127.0.0.4", "127.0.0.5", "127.0.0.6"
	mac := e.pairFrom(office)
	ctl := mac.mustOpen(map[string]any{"op": "control"})
	readMsg(t, ctl)
	ctl.conn.Close()
	mac.from = home
	mac.mustOpen(map[string]any{"op": "token"}).conn.Close()
	mac.from = tether
	mac.mustOpen(map[string]any{"op": "token"}).conn.Close()
	e.awaitAddrs(mac.device, tether, home, office)
	e.g.Close()

	e2 := newEnv(t, func(o *Options) { o.Dir = e.dir })
	for _, a := range []string{office, home, tether} {
		if !e2.g.known.has(a, e2.clock.Now()) {
			t.Fatalf("%s is not known after a restart", a)
		}
	}
	e2.ban(office) // the neighbour behind the office exit
	mac.addr, mac.from = e2.addr, office
	if o := mac.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
		t.Fatal("the Mac lost access behind a banned office exit")
	}
	if hello := readMsg(t, mac.mustOpen(map[string]any{"op": "control"})); hello["type"] != "hello" {
		t.Fatalf("control: %v", hello)
	}
	e2.awaitAddrs(mac.device, office, tether, home)
}

// brokenHandshakes sends n broken ClientHellos from from, one at a time.
func (e *env) brokenHandshakes(from string, n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		conn := dialFrom(e.t, from, e.addr)
		conn.Write([]byte("\x16\x03\x01\x00\x05junk!"))
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, err := io.Copy(io.Discard, conn)
		conn.Close()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			e.t.Fatal("the gateway kept a broken handshake open")
		}
		e.awaitIdle(from)
	}
}

// closedAtAccept reports whether a silent connection from from is closed
// without the gateway waiting for its ClientHello: from is a banned stranger.
func (e *env) closedAtAccept(from string) bool {
	e.t.Helper()
	conn := dialFrom(e.t, from, e.addr)
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, err := conn.Read(make([]byte, 1))
	return !errors.Is(err, os.ErrDeadlineExceeded)
}

// GW-1 b / BG1-23: failed TLS handshakes never count on an address a paired
// device uses (its own flaky network), and count against strangers only
// above a limit three times the general one.
func TestTLSFailuresBanOnlyStrangersAboveTheirLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		known  bool
		fails  int
		banned bool
	}{
		{"paired Mac on its own address", true, 3 * TLSFailLimit, false},
		{"stranger above the general limit", false, FailLimit + 1, false},
		{"stranger at the limit", false, TLSFailLimit, false},
		{"stranger above the limit", false, TLSFailLimit + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			const from = "127.0.0.9"
			mac := e.pair()
			if tc.known {
				mac = e.pairFrom(from)
			}
			e.brokenHandshakes(from, tc.fails)
			if got := e.g.limit.banned(from, e.clock.Now()); got != tc.banned {
				t.Fatalf("banned = %v after %d failed handshakes, want %v", got, tc.fails, tc.banned)
			}
			if src := e.g.Refusals().Sources; len(src) != 1 || src[0].Counts[RefusalTLS] != tc.fails {
				t.Fatalf("refusal record: %+v", src)
			}
			if tc.known {
				if o := mac.mustOpen(map[string]any{"op": "token"}); o.reply["token"] != testAPIToken {
					t.Fatal("the Mac could not connect after its handshakes failed")
				}
			}
		})
	}
}

// BG1-23: twelve strangers holding silent connections took all 192 stranger
// slots for good, so a new Mac could not pair. Their failed handshakes now
// ban them and they are closed at accept.
func TestStrangersHoldingSlotsCannotBlockANewPairing(t *testing.T) {
	e := newEnv(t, nil)
	const sources = (MaxHandshakes - ReservedHandshakes) / MaxHandshakesPerIP
	var held []net.Conn
	defer func() {
		for _, h := range held {
			h.Close()
		}
	}()
	for i := 0; i < sources; i++ {
		from := fmt.Sprintf("127.0.1.%d", i+1)
		e.brokenHandshakes(from, TLSFailLimit+1)
		for j := 0; j < MaxHandshakesPerIP; j++ {
			held = append(held, dialFrom(t, from, e.addr))
		}
	}
	e.pairFrom("127.0.1.100")
}

// BG1-22: an address stops being known 30 days after a device last used it,
// both from devices.json at start and while the gateway runs.
func TestKnownAddressesExpireThirtyDaysAfterLastUse(t *testing.T) {
	e := newEnv(t, nil)
	const recent, old, live = "127.0.0.20", "127.0.0.21", "127.0.0.22"
	mac := e.pairFrom(live)
	now := e.clock.Now()
	if err := e.g.devices.update(func(df *deviceFile) error {
		df.Devices[0].Addrs = append(df.Devices[0].Addrs,
			DeviceAddr{Addr: recent, Last: now.Add(-KnownAddrTTL + time.Hour)},
			DeviceAddr{Addr: old, Last: now.Add(-KnownAddrTTL)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.g.Close()
	e = newEnv(t, func(o *Options) { o.Dir = e.dir })
	for _, a := range []string{recent, old, live} {
		e.ban(a)
	}
	for addr, want := range map[string]bool{recent: false, old: true, live: false} {
		if got := e.closedAtAccept(addr); got != want {
			t.Fatalf("after restart, %s closed at accept = %v, want %v", addr, got, want)
		}
	}
	// While running: every authentication renews the address, it expires 30
	// days after the last one and is known again once the Mac authenticates.
	mac.addr, mac.from = e.addr, live
	e.g.Unban(live)
	e.clock.Add(KnownAddrTTL / 2)
	mac.mustOpen(map[string]any{"op": "token"}).conn.Close()
	e.clock.Add(KnownAddrTTL/2 + time.Hour)
	e.ban(live)
	if e.closedAtAccept(live) {
		t.Fatal("an address used 15 days ago is no longer known")
	}
	e.g.Unban(live)
	e.clock.Add(KnownAddrTTL)
	e.ban(live)
	if !e.closedAtAccept(live) {
		t.Fatal("an address unused for 30 days is still known")
	}
	e.g.Unban(live)
	mac.mustOpen(map[string]any{"op": "token"}).conn.Close()
	e.ban(live)
	if e.closedAtAccept(live) {
		t.Fatal("authenticating again did not make the address known")
	}
}

// GW-2: revoking a device drops the addresses only it used; an address a
// remaining device uses stays known.
func TestRevokedDeviceAddressesAreNoLongerKnown(t *testing.T) {
	e := newEnv(t, nil)
	const lost, shared = "127.0.0.10", "127.0.0.11"
	gone := e.pairFrom(lost)
	gone.from = shared
	gone.mustOpen(map[string]any{"op": "token"}).conn.Close()
	kept := e.pairFrom(shared)
	if !e.g.known.has(lost, e.clock.Now()) || !e.g.known.has(shared, e.clock.Now()) {
		t.Fatal("addresses not known before revoke")
	}
	if err := e.g.Revoke(gone.device); err != nil {
		t.Fatal(err)
	}
	if e.g.known.has(lost, e.clock.Now()) {
		t.Fatal("the revoked device's own address is still known")
	}
	if !e.g.known.has(shared, e.clock.Now()) {
		t.Fatal("an address another device uses was dropped")
	}
	e.ban(lost)
	conn := dialFrom(t, lost, e.addr)
	defer conn.Close()
	expectClosedNow(t, conn, "banned address of a revoked device")
	// After a restart only the remaining device's addresses are known.
	e.g.Close()
	e2 := newEnv(t, func(o *Options) { o.Dir = e.dir })
	if e2.g.known.has(lost, e2.clock.Now()) || !e2.g.known.has(shared, e2.clock.Now()) {
		t.Fatal("known addresses after restart include the revoked device")
	}
	kept.addr = e2.addr
	kept.mustOpen(map[string]any{"op": "token"})
}

func TestDeviceKeepsItsMostRecentAddresses(t *testing.T) {
	var d Device
	t0 := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	for i := 0; i < MaxDeviceAddrs+2; i++ {
		d.noteAddr(fmt.Sprintf("192.0.2.%d", i), t0.Add(time.Duration(i)*time.Minute))
	}
	d.noteAddr("192.0.2.5", t0.Add(time.Hour))
	d.noteAddr("2001:db8:1:2::1", t0.Add(2*time.Hour))
	d.noteAddr("2001:db8:1:2::99", t0.Add(3*time.Hour)) // same /64
	var got []string
	for _, a := range d.Addrs {
		got = append(got, a.Addr)
	}
	want := []string{"2001:db8:1:2::/64", "192.0.2.5", "192.0.2.9", "192.0.2.8", "192.0.2.7", "192.0.2.6", "192.0.2.4", "192.0.2.3"}
	if !slices.Equal(got, want) {
		t.Fatalf("addresses %v, want %v", got, want)
	}
	if !d.Addrs[0].Last.Equal(t0.Add(3 * time.Hour)) {
		t.Fatalf("time not refreshed: %v", d.Addrs[0].Last)
	}
}

// GW-3: a scan from many addresses fills the table; the banned source (it
// may be the Mac's exit) stays listed so the settings page can unban it.
func TestFullRefusalTableKeepsBannedSources(t *testing.T) {
	r := newRefusals()
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	const exit = "192.0.2.200"
	isBanned := func(key string) bool { return key == exit }
	r.add(exit, RefusalAuth, now, isBanned)
	for i := 0; i < 2*MaxRefusalSources; i++ {
		r.add(fmt.Sprintf("198.51.%d.%d", i/200, i%200+1), RefusalTLS, now.Add(time.Duration(i+1)*time.Second), isBanned)
	}
	list := r.list()
	if len(list) != MaxRefusalSources || !slices.ContainsFunc(list, func(s RefusalSource) bool { return s.Address == exit }) {
		t.Fatalf("banned source evicted (%d sources)", len(list))
	}
	// All banned: the oldest goes.
	all := newRefusals()
	for i := 0; i <= MaxRefusalSources; i++ {
		all.add(fmt.Sprintf("203.0.%d.%d", i/200, i%200+1), RefusalAuth, now.Add(time.Duration(i)*time.Second), func(string) bool { return true })
	}
	if list := all.list(); len(list) != MaxRefusalSources || slices.ContainsFunc(list, func(s RefusalSource) bool { return s.Address == "203.0.0.1" }) {
		t.Fatalf("with every source banned the oldest should go: %d", len(list))
	}
}
