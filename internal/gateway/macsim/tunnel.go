package macsim

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Config is a simulated Mac tunnel: its gateway, device and local port.
type Config struct {
	Endpoint Endpoint
	Creds    Creds
	// Listen is the local loopback address pages connect to; default 127.0.0.1:0.
	Listen string
	// Dial reaches the gateway (through a Link in the tests); default net.Dial.
	Dial func(ctx context.Context, addr string) (net.Conn, error)
	// OpenTimeout bounds one stream open; OpenTimeout (10 s) when zero.
	OpenTimeout time.Duration
	// Heartbeat and DeadAfter are Tunnel.heartbeat / Tunnel.deadAfter (15 s, 35 s).
	Heartbeat, DeadAfter time.Duration
	// Backoff is the automatic control reconnect delay per consecutive failure
	// (1 s, 2 s); MaxFailures failures stop the cycle (3).
	Backoff     []time.Duration
	MaxFailures int
	// Pool is how many idle authenticated streams to keep ready; 0 opens a
	// stream per local connection, as the Mac does today.
	Pool int
	// PoolParallel bounds the pool's concurrent background opens (4).
	PoolParallel int
	// PoolMaxAge discards an idle pooled stream older than this (60 s).
	PoolMaxAge time.Duration
	// PoolRetry is the delay before the pool retries a failed open, doubled per
	// consecutive failure (1 s).
	PoolRetry time.Duration
	Logf      func(format string, args ...any)
}

func (c *Config) defaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:0"
	}
	if c.OpenTimeout == 0 {
		c.OpenTimeout = OpenTimeout
	}
	if c.Heartbeat == 0 {
		c.Heartbeat = 15 * time.Second
	}
	if c.DeadAfter == 0 {
		c.DeadAfter = 35 * time.Second
	}
	if len(c.Backoff) == 0 {
		c.Backoff = []time.Duration{time.Second, 2 * time.Second}
	}
	if c.MaxFailures == 0 {
		c.MaxFailures = 3
	}
	if c.PoolParallel == 0 {
		c.PoolParallel = 4
	}
	if c.PoolMaxAge == 0 {
		c.PoolMaxAge = 60 * time.Second
	}
	if c.PoolRetry == 0 {
		c.PoolRetry = time.Second
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
}

// OpenRecord is one stream open, as the Mac saw it.
type OpenRecord struct {
	Op string `json:"op"`
	// AtMS is when the open started, in ms since the tunnel started.
	AtMS float64 `json:"atMs"`
	// Open is what the open took: the Mac's wait for a connection it can use.
	OpenMS  float64 `json:"openMs"`
	TCPMS   float64 `json:"tcpMs"`
	TLSMS   float64 `json:"tlsMs"`
	ReplyMS float64 `json:"replyMs"`
	// Warm marks a stream opened ahead of need for the pool.
	Warm  bool   `json:"warm,omitempty"`
	Err   string `json:"err,omitempty"`
	Phase string `json:"phase,omitempty"`
	Code  string `json:"code,omitempty"`
	// Concurrent is how many opens were in flight when this one started.
	Concurrent int `json:"concurrent"`
}

func (r *OpenRecord) fail(err error) {
	r.Err = err.Error()
	var oe *OpenError
	if errors.As(err, &oe) {
		r.Phase, r.Code = oe.Phase, oe.Code
	}
}

// ServeRecord is one local connection and how long it waited for a stream.
type ServeRecord struct {
	AtMS   float64 `json:"atMs"`
	WaitMS float64 `json:"waitMs"`
	// Pooled means the stream was already open when the connection came.
	Pooled bool   `json:"pooled,omitempty"`
	Err    string `json:"err,omitempty"`
}

// Event is something the tunnel's own recovery did, in ms since Reset.
type Event struct {
	AtMS float64 `json:"atMs"`
	Kind string  `json:"kind"`
	Note string  `json:"note,omitempty"`
}

// Stats is a snapshot of what the tunnel did.
type Stats struct {
	Opens           []OpenRecord  `json:"opens"`
	Events          []Event       `json:"events"`
	Serves          []ServeRecord `json:"serves"`
	LocalAccepted   int64         `json:"localAccepted"`
	PeakOpening     int           `json:"peakOpening"`
	ControlUps      int           `json:"controlUps"`
	ControlDowns    int           `json:"controlDowns"`
	ControlFailures int           `json:"controlFailures"`
	Exhausted       bool          `json:"exhausted"`
	Halted          bool          `json:"halted"` // stopped for a fatal error (pin, auth), not for running out of retries
	PoolHits        int64         `json:"poolHits"`
	PoolMisses      int64         `json:"poolMisses"`
	PoolDiscarded   int64         `json:"poolDiscarded"`
	PoolSuspended   bool          `json:"poolSuspended"`
	Idle            int           `json:"idle"`
	Generation      int64         `json:"generation"`
}

// Tunnel forwards every connection to its local port over one gateway
// stream, keeps a control stream, and recovers it with the Mac's U049 rules.
type Tunnel struct {
	cfg   Config
	cache tls.ClientSessionCache
	t0    time.Time

	ln     net.Listener
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	gen atomic.Int64 // bumped whenever the control stream goes away or is rebuilt

	mu       sync.Mutex
	opens    []OpenRecord
	events   []Event
	serves   []ServeRecord
	opening  int
	peak     int
	accepted int64
	ups      int
	downs    int
	fails    int
	exhaust  bool
	haltErr  error // fatal control error, returned to all subsequent opens
	hello    chan struct{}
	helloMsg map[string]any
	control  *Stream

	pool *pool
}

// New creates a tunnel; Start brings it up.
func New(cfg Config) *Tunnel {
	cfg.defaults()
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tunnel{cfg: cfg, cache: tls.NewLRUClientSessionCache(64), t0: time.Now(), ctx: ctx, cancel: cancel,
		hello: make(chan struct{}, 1)}
	if cfg.Pool > 0 {
		t.pool = newPool(t)
	}
	return t
}

// Start listens on the local port and brings the control stream up.
func (t *Tunnel) Start() error {
	ln, err := net.Listen("tcp", t.cfg.Listen)
	if err != nil {
		return err
	}
	t.start(ln)
	return nil
}

func (t *Tunnel) start(ln net.Listener) {
	t.ln = ln
	t.wg.Add(2)
	go func() { defer t.wg.Done(); t.accept() }()
	go func() { defer t.wg.Done(); t.controlLoop() }()
	if t.pool != nil {
		t.pool.start()
	}
}

// Addr is the local port pages connect to.
func (t *Tunnel) Addr() string { return t.ln.Addr().String() }

// Close ends everything.
func (t *Tunnel) Close() {
	t.cancel()
	if t.ln != nil {
		t.ln.Close()
	}
	t.mu.Lock()
	if t.control != nil {
		t.control.Close()
	}
	t.mu.Unlock()
	if t.pool != nil {
		t.pool.close()
	}
	t.wg.Wait()
}

// WaitHello blocks until the control stream said hello.
func (t *Tunnel) WaitHello(ctx context.Context) (map[string]any, error) {
	for {
		t.mu.Lock()
		h := t.helloMsg
		t.mu.Unlock()
		if h != nil {
			return h, nil
		}
		select {
		case <-t.hello:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.ctx.Done():
			return nil, t.ctx.Err()
		}
	}
}

// Token is loomd's HTTP token (the `token` op).
func (t *Tunnel) Token(ctx context.Context) (string, error) {
	s, err := t.open(ctx, map[string]any{"op": "token"})
	if err != nil {
		return "", err
	}
	defer s.Close()
	tok, _ := s.Reply["token"].(string)
	if tok == "" {
		return "", errors.New("token reply without token")
	}
	return tok, nil
}

// Stats snapshots the counters.
func (t *Tunnel) Stats() Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := Stats{
		Opens: append([]OpenRecord(nil), t.opens...), Events: append([]Event(nil), t.events...), Serves: append([]ServeRecord(nil), t.serves...), LocalAccepted: t.accepted, PeakOpening: t.peak,
		ControlUps: t.ups, ControlDowns: t.downs, ControlFailures: t.fails, Exhausted: t.exhaust, Halted: t.haltErr != nil,
		Generation: t.gen.Load(),
	}
	if t.pool != nil {
		st.PoolHits, st.PoolMisses, st.PoolDiscarded, st.Idle, st.PoolSuspended = t.pool.counters()
	}
	return st
}

// Reset clears the per-stream records (not the connection state).
func (t *Tunnel) Reset() {
	t.mu.Lock()
	t.opens, t.events, t.serves, t.peak, t.accepted = nil, nil, nil, t.opening, 0
	t.t0 = time.Now()
	t.mu.Unlock()
	if t.pool != nil {
		t.pool.resetCounters()
	}
}

// open opens one gateway stream and records it. A stream whose generation
// changed meanwhile (the control stream dropped or was rebuilt) is closed
// and fails, exactly like Tunnel.openStream's `g == generation` check.
func (t *Tunnel) open(ctx context.Context, header map[string]any) (*Stream, error) {
	g := t.gen.Load()
	rec := OpenRecord{Op: header["op"].(string)}
	rec.Warm, _ = header["warm"].(bool)
	t.mu.Lock()
	if err := t.haltErr; err != nil {
		t.mu.Unlock()
		return nil, err
	}
	rec.AtMS = ms(time.Since(t.t0))
	t.opening++
	rec.Concurrent = t.opening
	if t.opening > t.peak {
		t.peak = t.opening
	}
	t.mu.Unlock()
	start := time.Now()
	s, err := Open(ctx, t.cfg.Endpoint, t.cfg.Creds, header, t.cfg.OpenTimeout, t.cache, t.cfg.Dial)
	rec.OpenMS = ms(time.Since(start))
	if err != nil {
		rec.fail(err)
	}
	// A halt can overtake an open even after the last generation change.
	// Check it under the same lock that publishes the completed open.
	t.mu.Lock()
	if err == nil && rec.Op != "control" && (t.haltErr != nil || t.gen.Load() != g) {
		defer s.Close()
		s = nil
		err = t.haltErr
		if err == nil {
			err = &OpenError{Phase: "generation", Err: errors.New("已断开")}
		}
		rec.fail(err)
	}
	if s != nil {
		rec.TCPMS, rec.TLSMS, rec.ReplyMS = ms(s.Timing.TCP), ms(s.Timing.TLS), ms(s.Timing.Reply)
	}
	t.opening--
	t.opens = append(t.opens, rec)
	t.mu.Unlock()
	return s, err
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (t *Tunnel) event(kind, note string) {
	t.mu.Lock()
	t.events = append(t.events, Event{AtMS: ms(time.Since(t.t0)), Kind: kind, Note: note})
	t.mu.Unlock()
}

func (t *Tunnel) accept() {
	for {
		c, err := t.ln.Accept()
		if err != nil {
			return
		}
		t.mu.Lock()
		t.accepted++
		t.mu.Unlock()
		go t.serve(c)
	}
}

// serve is Tunnel.serveHTTP: one local connection, one stream, a splice.
func (t *Tunnel) serve(local net.Conn) {
	start := time.Now()
	rec := ServeRecord{}
	t.mu.Lock()
	rec.AtMS = ms(time.Since(t.t0))
	t.mu.Unlock()
	var s *Stream
	var err error
	if t.pool != nil {
		s, _ = t.pool.take(t.ctx)
		rec.Pooled = s != nil
	}
	if s == nil {
		s, err = t.open(t.ctx, map[string]any{"op": "http"})
		if err == nil && t.pool != nil {
			t.pool.directOK()
		}
	}
	rec.WaitMS = ms(time.Since(start))
	if err != nil {
		rec.Err = err.Error()
	}
	t.mu.Lock()
	t.serves = append(t.serves, rec)
	t.mu.Unlock()
	if err != nil {
		local.Close()
		return
	}
	splice(local, s)
}

// splice copies both ways and half-closes like the gateway's Pipe.
func splice(local net.Conn, s *Stream) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		io.Copy(s.Conn, local)
		s.CloseWrite()
	}()
	go func() {
		defer wg.Done()
		io.Copy(local, s)
		if tc, ok := local.(interface{ CloseWrite() error }); ok {
			tc.CloseWrite()
		} else {
			local.Close()
		}
	}()
	wg.Wait()
	local.Close()
	s.Close()
}

// controlLoop keeps the control stream up: hello, heartbeat, dead-peer
// detection, rebuild with Backoff, stop after MaxFailures consecutive
// failures unless the link stayed up for 30 s.
func (t *Tunnel) controlLoop() {
	failures := 0
	for t.ctx.Err() == nil {
		t.gen.Add(1)
		s, err := t.open(t.ctx, map[string]any{"op": "control"})
		var upAt time.Time
		if err == nil {
			upAt = time.Now()
			err = t.runControl(s)
		}
		t.gen.Add(1)
		if t.pool != nil {
			t.pool.down()
		}
		if t.ctx.Err() != nil {
			return
		}
		t.mu.Lock()
		t.downs++
		t.helloMsg = nil
		t.control = nil
		t.mu.Unlock()
		if !upAt.IsZero() && time.Since(upAt) > 30*time.Second {
			failures = 0
		}
		failures++
		t.mu.Lock()
		t.fails++
		t.mu.Unlock()
		t.cfg.Logf("control down (%d/%d): %v", failures, t.cfg.MaxFailures, err)
		t.event("control-down", fmt.Sprint(err))
		// GatewayError.isFatal: a changed certificate or a revoked device is not
		// something retrying fixes; the Mac halts and asks to pair again.
		var oe *OpenError
		fatal := errors.As(err, &oe) && oe.Fatal()
		if fatal || failures >= t.cfg.MaxFailures {
			t.mu.Lock()
			t.exhaust = true
			if fatal {
				t.haltErr = err
			}
			t.mu.Unlock()
			return
		}
		delay := t.cfg.Backoff[min(failures-1, len(t.cfg.Backoff)-1)]
		select {
		case <-time.After(delay):
		case <-t.ctx.Done():
			return
		}
	}
}

func (t *Tunnel) runControl(s *Stream) error {
	defer s.Close()
	t.mu.Lock()
	t.control = s
	t.mu.Unlock()
	cli, _ := json.Marshal(map[string]any{"type": "hello", "version": "macsim", "capabilities": []string{}})
	s.Write(append(cli, '\n'))
	lines := make(chan []byte)
	errc := make(chan error, 1)
	done := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		r := bufio.NewReaderSize(s, 64<<10)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				errc <- err
				return
			}
			select {
			case lines <- line:
			case <-done:
				return
			}
		}
	}()
	defer func() {
		close(done)
		s.Close()
		<-readerDone
	}()
	last := time.Now()
	helloBy := time.NewTimer(10 * time.Second)
	defer helloBy.Stop()
	beat := time.NewTicker(t.cfg.Heartbeat)
	defer beat.Stop()
	var gotHello bool
	var nextPing int64
	for {
		select {
		case line := <-lines:
			last = time.Now()
			var m map[string]any
			if json.Unmarshal(line, &m) != nil {
				continue
			}
			switch m["type"] {
			case "hello":
				gotHello = true
				t.mu.Lock()
				t.helloMsg = m
				t.ups++
				t.mu.Unlock()
				t.event("control-up", "")
				if t.pool != nil {
					caps, _ := m["capabilities"].([]any)
					t.pool.up(caps)
				}
				select {
				case t.hello <- struct{}{}:
				default:
				}
			case "ping":
				pong, _ := json.Marshal(map[string]any{"type": "pong", "t": m["t"]})
				s.Write(append(pong, '\n'))
			}
		case err := <-errc:
			return err
		case <-helloBy.C:
			if !gotHello {
				return errors.New("no hello within 10 s")
			}
		case <-beat.C:
			if time.Since(last) > t.cfg.DeadAfter {
				return errors.New("heartbeat timeout")
			}
			nextPing++
			ping, _ := json.Marshal(map[string]any{"type": "ping", "t": nextPing})
			s.Write(append(ping, '\n'))
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	}
}

// Summary groups the open records of one op.
type Summary struct {
	N, Failed        int
	P50, P95, Max    float64
	PeakConcurrent   int
	FirstAt, LastEnd float64
}

// Summarize reports the opens of op (all ops when empty).
func Summarize(opens []OpenRecord, op string) Summary {
	var s Summary
	var d []float64
	for _, o := range opens {
		if op != "" && o.Op != op {
			continue
		}
		s.N++
		if o.Err != "" {
			s.Failed++
			continue
		}
		d = append(d, o.OpenMS)
		if o.Concurrent > s.PeakConcurrent {
			s.PeakConcurrent = o.Concurrent
		}
		if s.FirstAt == 0 || o.AtMS < s.FirstAt {
			s.FirstAt = o.AtMS
		}
		if end := o.AtMS + o.OpenMS; end > s.LastEnd {
			s.LastEnd = end
		}
	}
	sort.Float64s(d)
	if len(d) > 0 {
		s.P50, s.P95, s.Max = d[len(d)/2], d[min(len(d)-1, len(d)*95/100)], d[len(d)-1]
	}
	return s
}
