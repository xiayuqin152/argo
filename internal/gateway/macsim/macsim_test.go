package macsim

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/gateway"
)

// Some development hosts probe every new TCP listener. Keep the two
// measured inputs private so only the test spends simulated round trips
// or takes pooled streams. The link still reaches the gateway over TCP.
func fixtureListener(t *testing.T) net.Listener {
	t.Helper()
	// The full test name in t.TempDir can exceed the Unix socket path limit.
	dir, err := os.MkdirTemp("", "macsim-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "in"))
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func dialFixture(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", addr)
}

// rig is a real gateway in front of a fake loomd API, reached through a Link.
type rig struct {
	t     *testing.T
	gw    *gateway.Gateway
	link  *Link
	ep    Endpoint
	creds Creds
	api   string
	dir   string
	opts  gateway.Options
}

const apiToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newRig(t *testing.T, rtt, jitter time.Duration, opt func(*gateway.Options)) *rig {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"ok":true}`) })
	mux.HandleFunc("GET /api/slow", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, "slow")
	})
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go api.Serve(apiLn)
	t.Cleanup(func() { api.Close() })
	o := gateway.Options{
		Listen: "127.0.0.1:0", Dir: t.TempDir(), API: apiLn.Addr().String(), Token: apiToken,
		Version: "1.0.0", Commit: "abc", PTYD: 1,
	}
	if opt != nil {
		opt(&o)
	}
	dir, opts := o.Dir, o
	gw, err := gateway.New(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := gw.Start(); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, gw: gw, api: apiLn.Addr().String(), dir: dir, opts: opts}
	t.Cleanup(func() { r.gw.Close() })
	info, err := gw.NewPairing("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	code, err := gateway.ParseCode(info.Code)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := Pair(context.Background(), code, "macsim")
	if err != nil {
		t.Fatal(err)
	}
	link := newLink(fixtureListener(t), gw.Addr().String(), rtt, jitter, 1)
	t.Cleanup(link.Close)
	r.link, r.ep, r.creds = link, Endpoint{Addr: link.Addr(), Fingerprint: code.Fingerprint}, creds
	return r
}

// restart replaces the gateway with a new one on the same address: the same
// certificate and devices (a restart), or a new certificate and no devices (a
// different machine behind the same address).
func (r *rig) restart(freshCert bool) {
	r.t.Helper()
	addr := r.gw.Addr().String()
	r.gw.Close()
	o := r.opts
	o.Listen = addr
	if freshCert {
		o.Dir = r.t.TempDir()
	}
	var err error
	for i := 0; i < 50; i++ { // the port may need a moment to be free again
		var gw *gateway.Gateway
		if gw, err = gateway.New(o); err != nil {
			r.t.Fatal(err)
		}
		if err = gw.Start(); err == nil {
			r.gw = gw
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.t.Fatal(err)
}

func (r *rig) tunnel(cfg Config) *Tunnel {
	r.t.Helper()
	cfg.Endpoint, cfg.Creds = r.ep, r.creds
	cfg.Dial = dialFixture
	tn := New(cfg)
	tn.start(fixtureListener(r.t))
	r.t.Cleanup(tn.Close)
	return tn
}

// What a path costs is checked against two things that load treats differently.
//
// The charge is what the link says it charged: the delay along the chain of
// cause and effect, counted by the link itself (Link.Charged), which does not
// depend on the clock and so must be exact.
//
// The clock can never be faster than the charge, so its lower bound is exact
// too; scheduling delay under load only ever adds to it, so there is no upper
// bound to measure against: runawayGuard only catches a link that sleeps on its
// own account, a hang or a delay many times what it charged.
const runawayGuard = time.Second

func checkElapsed(t *testing.T, what string, elapsed, charged time.Duration) {
	t.Helper()
	if elapsed < charged {
		t.Errorf("%s took %v, less than the %v the link charges for it", what, elapsed.Round(time.Millisecond), charged)
	}
	if elapsed > charged+runawayGuard {
		t.Errorf("%s took %v, charged %v: the link is sleeping on its own account", what, elapsed.Round(time.Millisecond), charged)
	}
}

// chargedSince is what the link charged since before was taken (Link.Charged),
// to each connection that was charged anything, smallest first.
func chargedSince(l *Link, before []time.Duration) []time.Duration {
	var out []time.Duration
	for i, c := range l.Charged() {
		if i < len(before) {
			c -= before[i]
		}
		if c != 0 {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

func checkCharged(t *testing.T, what string, got []time.Duration, want ...time.Duration) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: the link charged %v, want %v", what, got, want)
	}
}

// get is one request over a kept-alive local connection, as a browser makes
// it. The connection stays open, so what the link charges for closing it is
// not part of the request.
func get(t *testing.T, addr, path string) time.Duration {
	t.Helper()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialFixture(ctx, addr)
	}}
	t.Cleanup(tr.CloseIdleConnections)
	start := time.Now()
	resp, err := (&http.Client{Transport: tr}).Get("http://fixture" + path)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", path, resp.Status)
	}
	return time.Since(start)
}

// The link must charge what a real path does, or every number built on it is
// wrong: one RTT for the TCP handshake, then half an RTT each way.
func TestLinkChargesHandshakeAndOneWayDelay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go io.Copy(c, c)
		}
	}()
	const rtt = 100 * time.Millisecond
	l := newLink(fixtureListener(t), ln.Addr().String(), rtt, 0, 1)
	defer l.Close()
	start := time.Now()
	c, err := net.Dial("unix", l.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("x"))
	buf := make([]byte, 1)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	// SYN/ACK round trip + the byte's round trip.
	checkElapsed(t, "first echo", time.Since(start), 2*rtt)
	checkCharged(t, "first echo", chargedSince(l, nil), 2*rtt)
	before := l.Charged()
	second := time.Now()
	c.Write([]byte("y"))
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatal(err)
	}
	checkElapsed(t, "second echo", time.Since(second), rtt)
	checkCharged(t, "second echo", chargedSince(l, before), rtt)
}

// The cost this whole experiment is about: one authenticated stream is the
// TCP handshake, the TLS 1.3 handshake and the header, three round trips,
// before a byte of the request can be sent.
func TestOpeningOneStreamCostsThreeRoundTrips(t *testing.T) {
	const rtt = 100 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	s, err := Open(context.Background(), r.ep, r.creds, map[string]any{"op": "http"}, OpenTimeout, nil, dialFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkCharged(t, "opening a stream", chargedSince(r.link, nil), 3*rtt)
	checkElapsed(t, "open", s.Timing.Total, 3*rtt)
	// The Link answers the dial at once and charges its handshake on the first
	// byte: a dial that took a round trip would have been charged it.
	if s.Timing.TCP >= rtt || s.Timing.TLS < 2*rtt {
		t.Errorf("the handshake round trip is charged to the dial: TCP %v, TLS %v", s.Timing.TCP, s.Timing.TLS)
	}
}

func TestARequestThroughTheTunnelCostsFourRoundTrips(t *testing.T) {
	const rtt = 100 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.tunnel(Config{})
	if _, err := tn.WaitHello(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := r.link.Charged()
	d := get(t, tn.Addr(), "/api/health")
	checkElapsed(t, "GET through a new stream", d, 4*rtt)
	checkCharged(t, "GET through a new stream", chargedSince(r.link, before), 4*rtt)
	st := tn.Stats()
	if got := Summarize(st.Opens, "http"); got.N != 1 || got.Failed != 0 {
		t.Fatalf("http opens: %+v", got)
	}
}

// The gateway lets one address have 16 connections that are not yet
// authenticated (MaxHandshakesPerIP) and closes the rest at once. A burst of
// local connections turns into a burst of those, and the Mac never learns why.
func TestABurstBeyondThePreAuthLimitIsClosedByTheGateway(t *testing.T) {
	r := newRig(t, 250*time.Millisecond, 0, nil)
	tn := r.tunnel(Config{})
	if _, err := tn.WaitHello(context.Background()); err != nil {
		t.Fatal(err)
	}
	tn.Reset()
	const n = 40
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("unix", tn.Addr())
			if err != nil {
				return
			}
			defer c.Close()
			fmt.Fprint(c, "GET /api/health HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
			c.SetReadDeadline(time.Now().Add(15 * time.Second))
			io.Copy(io.Discard, c)
		}()
	}
	wg.Wait()
	sum := Summarize(tn.Stats().Opens, "http")
	t.Logf("40 simultaneous local connections at 250 ms RTT: %d opened, %d failed, peak %d in flight", sum.N-sum.Failed, sum.Failed, sum.PeakConcurrent)
	if sum.Failed == 0 {
		t.Fatal("expected the gateway to refuse part of the burst")
	}
	for _, o := range tn.Stats().Opens {
		if o.Err != "" && !strings.Contains(o.Phase, "tls") && o.Phase != "header" && o.Phase != "reply" {
			t.Errorf("unexpected failure phase %q: %s", o.Phase, o.Err)
		}
	}
}

// ---------------------------------------------------------------- warm pool

func waitFor(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", within, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *rig) warmTunnel(rtt time.Duration, pool int, cfg Config) *Tunnel {
	cfg.Pool = pool
	if cfg.Backoff == nil {
		cfg.Backoff = []time.Duration{50 * time.Millisecond}
	}
	tn := r.tunnel(cfg)
	if _, err := tn.WaitHello(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	waitFor(r.t, "the pool to fill", 10*time.Second, func() bool { return tn.Stats().Idle >= pool })
	return tn
}

// getOnce is one request on its own local connection, as a browser makes.
func getOnce(addr, path string) (time.Duration, string, error) {
	start := time.Now()
	c, err := net.Dial("unix", addr)
	if err != nil {
		return 0, "", err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", path)
	body, err := io.ReadAll(c)
	if err != nil {
		return time.Since(start), string(body), err
	}
	if !strings.HasPrefix(string(body), "HTTP/1.1 200") {
		return time.Since(start), string(body), fmt.Errorf("unexpected reply %.60q", body)
	}
	return time.Since(start), string(body), nil
}

// The point of the pool: the three round trips of opening a stream are paid
// before the page asks, so a request costs its own round trip and no more.
func TestAWarmStreamTakesTheRequestDownFromFourRoundTripsToOne(t *testing.T) {
	const rtt = 100 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.warmTunnel(rtt, 4, Config{})
	tn.Reset()
	before := r.link.Charged()
	d := get(t, tn.Addr(), "/api/health")
	checkElapsed(t, "GET on a pooled stream", d, rtt)
	if st := tn.Stats(); st.PoolHits != 1 || st.PoolMisses != 0 {
		t.Fatalf("pool hits %d misses %d", st.PoolHits, st.PoolMisses)
	}
	// The pool is topped up in the background, so the next request is fast too.
	waitFor(t, "the pool to refill", 5*time.Second, func() bool { return tn.Stats().Idle == 4 })
	// The request cost its own round trip on a stream that was already open; the
	// three round trips of the stream that replaces it were paid off its path.
	checkCharged(t, "GET on a pooled stream", chargedSince(r.link, before), rtt, 3*rtt)
}

// More connections at once than idle streams: the surplus opens its own
// streams (nothing waits for the pool), and the pool refills afterwards.
func TestAnExhaustedPoolFallsBackToDirectOpensAndRefills(t *testing.T) {
	const rtt = 60 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.warmTunnel(rtt, 2, Config{})
	tn.Reset()
	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := getOnce(tn.Addr(), "/api/health"); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	st := tn.Stats()
	if st.PoolHits != 2 || st.PoolMisses != n-2 {
		t.Fatalf("hits %d misses %d, want 2 and %d", st.PoolHits, st.PoolMisses, n-2)
	}
	waitFor(t, "the pool to refill after the burst", 5*time.Second, func() bool { return tn.Stats().Idle == 2 })
}

// A restarted gateway ends every idle stream. The control stream sees it at
// once, the pool is dropped with that generation, and it fills again when the
// control stream is back; no request fails on a stream from before.
func TestThePoolIsDroppedAndRebuiltWhenTheGatewayRestarts(t *testing.T) {
	const rtt = 40 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	// The new gateway needs a moment to listen again, and the tunnel's first
	// retries can land before that: it has to outlast them, as the Mac's
	// 1 s / 2 s backoff does on the real path (the default three failures at 50 ms
	// are over in 150 ms).
	tn := r.warmTunnel(rtt, 3, Config{MaxFailures: 50})
	ups := tn.Stats().ControlUps
	r.restart(false)
	waitFor(t, "the control stream to come back", 15*time.Second, func() bool { return tn.Stats().ControlUps > ups })
	waitFor(t, "the pool to fill again", 15*time.Second, func() bool { return tn.Stats().Idle == 3 })
	st := tn.Stats()
	if st.PoolDiscarded < 3 {
		t.Fatalf("discarded %d idle streams of the old gateway, want 3", st.PoolDiscarded)
	}
	tn.Reset()
	if _, _, err := getOnce(tn.Addr(), "/api/health"); err != nil {
		t.Fatalf("request after the restart: %v", err)
	}
	if st := tn.Stats(); st.PoolHits != 1 {
		t.Fatalf("the request did not use a stream of the new gateway: hits %d misses %d", st.PoolHits, st.PoolMisses)
	}
}

// A different certificate at the same address is not something retrying fixes:
// the Mac halts, the pool is emptied and does not keep dialing.
func TestAChangedCertificateHaltsTheTunnelAndEmptiesThePool(t *testing.T) {
	const rtt = 30 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.warmTunnel(rtt, 3, Config{MaxFailures: 50}) // outlasts the restart, see the test above
	r.restart(true)
	waitFor(t, "the tunnel to halt", 15*time.Second, func() bool { return tn.Stats().Halted })
	// Opens records completions. Count starts, including attempts still in
	// flight, so a late failure cannot look like another dial (or vice versa).
	attempts := func() int {
		tn.mu.Lock()
		defer tn.mu.Unlock()
		return len(tn.opens) + tn.opening
	}
	before := attempts()
	st := tn.Stats()
	// Retries that land before the new gateway listens fail as transport errors;
	// the certificate is rejected once, and that is the last control stream tried.
	var controls []OpenRecord
	for _, o := range st.Opens {
		if o.Op == "control" {
			controls = append(controls, o)
		}
	}
	pins := 0
	for _, o := range controls {
		if o.Phase == "pin" {
			pins++
		}
	}
	if pins != 1 || controls[len(controls)-1].Phase != "pin" {
		t.Fatalf("the certificate was rejected %d times (last control phase %q), want once and then a halt", pins, controls[len(controls)-1].Phase)
	}
	if st.Idle != 0 {
		t.Fatalf("%d idle streams left to a gateway that is no longer trusted", st.Idle)
	}
	var oe *OpenError
	if _, err := tn.Token(context.Background()); !errors.As(err, &oe) || oe.Phase != "pin" {
		t.Fatalf("token request after the halt: got %v, want the pin error", err)
	}
	time.Sleep(600 * time.Millisecond)
	if after := attempts(); after != before {
		t.Fatalf("%d more streams opened after the halt", after-before)
	}
	for _, o := range tn.Stats().Opens[len(st.Opens):] {
		if o.Err == "" {
			t.Fatalf("in-flight stream succeeded after the halt: %+v", o)
		}
	}
}

// A stream the gateway closed while it sat idle (its idle limit, a revoke
// that raced, a middlebox) must not be handed to a request.
func TestAStreamTheServerClosedWhileIdleIsNotHandedOut(t *testing.T) {
	const rtt = 30 * time.Millisecond
	r := newRig(t, rtt, 0, func(o *gateway.Options) { o.WarmIdle = 300 * time.Millisecond })
	tn := r.warmTunnel(rtt, 2, Config{PoolMaxAge: time.Hour})
	time.Sleep(700 * time.Millisecond) // the gateway has closed both by now
	tn.Reset()
	if _, _, err := getOnce(tn.Addr(), "/api/health"); err != nil {
		t.Fatalf("the request was given a dead stream: %v", err)
	}
	st := tn.Stats()
	if st.PoolHits != 0 || st.PoolMisses != 1 || st.PoolDiscarded < 2 {
		t.Fatalf("hits %d misses %d discarded %d, want 0, 1 and at least 2", st.PoolHits, st.PoolMisses, st.PoolDiscarded)
	}
}

// The Mac replaces idle streams long before the gateway's own limit.
func TestAnOldIdleStreamIsReplacedBeforeTheGatewayGivesUp(t *testing.T) {
	const rtt = 20 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.warmTunnel(rtt, 2, Config{PoolMaxAge: 400 * time.Millisecond})
	waitFor(t, "the old streams to be replaced", 10*time.Second, func() bool {
		st := tn.Stats()
		return st.PoolDiscarded >= 2 && st.Idle == 2
	})
}

// Three failed background opens in a row stop the pool; a request that gets
// through on its own stream shows the path works and starts it again.
func TestThreeFailedOpensSuspendThePoolUntilADirectOpenWorks(t *testing.T) {
	const rtt = 20 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.warmTunnel(rtt, 1, Config{PoolRetry: 20 * time.Millisecond})
	r.link.RefuseNew(true)
	// Using the idle stream makes the pool want a new one, which now fails.
	if _, _, err := getOnce(tn.Addr(), "/api/health"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pool to give up", 10*time.Second, func() bool { return tn.Stats().PoolSuspended })
	n := len(tn.Stats().Opens)
	time.Sleep(300 * time.Millisecond)
	if after := len(tn.Stats().Opens); after != n {
		t.Fatalf("a suspended pool opened %d more streams", after-n)
	}
	r.link.RefuseNew(false)
	if _, _, err := getOnce(tn.Addr(), "/api/health"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pool to resume after a direct open worked", 10*time.Second, func() bool {
		st := tn.Stats()
		return !st.PoolSuspended && st.Idle == 1
	})
}

// An old gateway never says http-warm: the tunnel keeps working the way it
// did, one stream per connection.
func TestAGatewayWithoutWarmStreamsIsNotAskedForThem(t *testing.T) {
	tn := New(Config{Pool: 3, Endpoint: Endpoint{Addr: "127.0.0.1:1"}}) // never started; any open would be recorded
	tn.pool.up([]any{"transfer", "cancel"})
	time.Sleep(100 * time.Millisecond)
	if st := tn.Stats(); len(st.Opens) != 0 || st.Idle != 0 || st.PoolSuspended {
		t.Fatalf("opens %d idle %d suspended %v", len(st.Opens), st.Idle, st.PoolSuspended)
	}
}

// TCP Fast Open, as the model charges it: the ClientHello rides the SYN, so a
// stream costs two round trips instead of three. This is all option (c) can buy.
// The same open without it, on the same link, is the control.
func TestFastOpenTakesOneRoundTripOffAStreamOpen(t *testing.T) {
	const rtt = 100 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	open := func() *Stream {
		t.Helper()
		s, err := Open(context.Background(), r.ep, r.creds, map[string]any{"op": "http"}, OpenTimeout, nil, dialFixture)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	without := open()
	r.link.SetFastOpen(true)
	with := open()
	got := r.link.Charged()
	if len(got) != 2 {
		t.Fatalf("the link served %d connections, want 2", len(got))
	}
	if got[0]-got[1] != rtt {
		t.Errorf("the link charged %v for the open without fast open and then with it: want exactly one round trip (%v) less", got, rtt)
	}
	checkCharged(t, "open without fast open", got[:1], 3*rtt)
	checkElapsed(t, "open without fast open", without.Timing.Total, 3*rtt)
	checkElapsed(t, "open with fast open", with.Timing.Total, 2*rtt)
}

// The pattern of the 15:52 report: the control stream is up (the gateway saw
// "control connected"), the health check polls for 20 s and never gets an
// answer, and nothing in the tunnel's state says anything is wrong, because
// only new connections fail. Every failed open is on record with its phase.
func TestOnlyNewConnectionsFailingLooksLikeAHealthCheckThatNeverAnswers(t *testing.T) {
	const rtt = 40 * time.Millisecond
	r := newRig(t, rtt, 0, nil)
	tn := r.tunnel(Config{})
	if _, err := tn.WaitHello(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.link.RefuseNew(true)
	tn.Reset()
	deadline := time.Now().Add(2 * time.Second)
	attempts := 0
	for time.Now().Before(deadline) {
		attempts++
		if _, _, err := getOnce(tn.Addr(), "/api/health"); err == nil {
			t.Fatal("a request got through a link that refuses new connections")
		}
		time.Sleep(100 * time.Millisecond)
	}
	st := tn.Stats()
	if st.ControlDowns != 0 || st.Exhausted {
		t.Fatalf("the control stream should not notice: downs %d exhausted %v", st.ControlDowns, st.Exhausted)
	}
	sum := Summarize(st.Opens, "http")
	if sum.N < attempts || sum.Failed != sum.N {
		t.Fatalf("%d attempts, %d opens recorded, %d failed", attempts, sum.N, sum.Failed)
	}
	for _, o := range st.Opens {
		if o.Err == "" || o.Phase == "" {
			t.Fatalf("a failed open without its reason: %+v", o)
		}
	}
	t.Logf("%d health probes in 2 s, all failed, control down %d times; first failure: %s", attempts, st.ControlDowns, st.Opens[0].Err)
}

func testTLSPair(t *testing.T) (*tls.Conn, *tls.Conn) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	c1, c2 := net.Pipe()
	srv := tls.Server(c1, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	cli := tls.Client(c2, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Handshake() }()
	if err := cli.Handshake(); err != nil {
		srv.Close()
		cli.Close()
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		srv.Close()
		cli.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Close()
		cli.Close()
	})
	return cli, srv
}

func hasRunControlReaderGoroutine() bool {
	buf := make([]byte, 64<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return bytes.Contains(buf[:n], []byte("(*Tunnel).runControl.func"))
		}
		buf = make([]byte, len(buf)*2)
	}
}

type repeatingLineReader struct {
	line []byte
	pos  int
}

func (r *repeatingLineReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.line) {
		r.pos = 0
	}
	n := copy(p, r.line[r.pos:])
	r.pos += n
	return n, nil
}

func TestRunControlDoesNotLeakReaderGoroutine(t *testing.T) {
	t.Run("cancel with buffered frame", func(t *testing.T) {
		for i := 0; i < 8; i++ {
			cli, srv := testTLSPair(t)
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				_, _ = io.Copy(io.Discard, srv)
			}()

			tn := New(Config{})
			tn.cancel()
			// Ready newline-terminated frames in s.R guarantee the reader goroutine
			// attempts to send on lines even after s.Close() and t.ctx cancellation.
			s := &Stream{Conn: cli, R: bufio.NewReader(&repeatingLineReader{line: []byte("{\"type\":\"pong\"}\n")})}

			done := make(chan error, 1)
			go func() { done <- tn.runControl(s) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("runControl err = %v, want context.Canceled", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("runControl deadlocked on canceled context")
			}
			srv.Close()
			<-srvDone
			if hasRunControlReaderGoroutine() {
				t.Fatal("runControl reader goroutine leaked after context cancellation")
			}
		}
	})

	t.Run("heartbeat timeout while blocked in read", func(t *testing.T) {
		cli, srv := testTLSPair(t)
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			_, _ = io.Copy(io.Discard, srv)
		}()

		tn := New(Config{Heartbeat: 10 * time.Millisecond, DeadAfter: 25 * time.Millisecond})
		defer tn.cancel()
		s := &Stream{Conn: cli, R: bufio.NewReader(cli)}

		done := make(chan error, 1)
		go func() { done <- tn.runControl(s) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "heartbeat timeout") {
				t.Fatalf("runControl err = %v, want heartbeat timeout", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("runControl deadlocked closing stream on heartbeat timeout")
		}
		srv.Close()
		<-srvDone
		if hasRunControlReaderGoroutine() {
			t.Fatal("runControl reader goroutine leaked after heartbeat timeout")
		}
	})
}
