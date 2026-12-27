// Package macsim is a Linux stand-in for the Mac app's path to a dev machine
// (mac/Sources/LoomKit/Tunnel.swift): the same pinned TLS 1.3 streams and
// header, the same one-stream-per-local-connection forwarding, a control
// stream with heartbeat and generation-bound recovery, and a user-space link
// model that puts a round-trip time, jitter and faults between the Mac side
// and a real gateway. It exists so the cost of that path can be measured
// without a Mac; it is test tooling, not part of loomd.
package macsim

import (
	"io"
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Link is a TCP proxy that behaves like a network with a fixed round-trip
// time: it delays every byte by half the RTT in each direction (plus jitter
// that never reorders bytes, as TCP would not), charges one extra RTT before
// the first byte of a connection reaches the server (the TCP handshake), and
// dials the server only when that first byte is due, so the server sees the
// connection when a real one would (this is what its pre-auth connection
// limit counts).
type Link struct {
	ln     net.Listener
	target string

	rtt    atomic.Int64 // ns
	jitter atomic.Int64 // ns
	rngMu  sync.Mutex
	rng    *rand.Rand

	mu      sync.Mutex
	pipes   map[*pipe]struct{}
	closed  bool
	refuse  bool
	stalled bool
	// fastOpen models TCP Fast Open: the first bytes ride the SYN, so the
	// handshake round trip is not charged before them.
	fastOpen atomic.Bool

	accepted atomic.Int64
	dialed   atomic.Int64
	peak     atomic.Int64

	// clocks holds the model time of every connection that was served, in the
	// order they were accepted (see Charged).
	clocks []*clock
}

// NewLink listens on listen and forwards to target.
func NewLink(listen, target string, rtt, jitter time.Duration, seed int64) (*Link, error) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	return newLink(ln, target, rtt, jitter, seed), nil
}

func newLink(ln net.Listener, target string, rtt, jitter time.Duration, seed int64) *Link {
	l := &Link{ln: ln, target: target, pipes: map[*pipe]struct{}{}, rng: rand.New(rand.NewSource(seed))}
	l.rtt.Store(int64(rtt))
	l.jitter.Store(int64(jitter))
	go l.serve()
	return l
}

// Addr is where the Mac side dials.
func (l *Link) Addr() string { return l.ln.Addr().String() }

// SetRTT changes the round-trip time for bytes sent from now on.
func (l *Link) SetRTT(d time.Duration) { l.rtt.Store(int64(d)) }

// RTT is the current round-trip time.
func (l *Link) RTT() time.Duration { return time.Duration(l.rtt.Load()) }

// Accepted is the number of TCP connections the Mac side made.
func (l *Link) Accepted() int64 { return l.accepted.Load() }

// Dialed is the number of those that reached the server.
func (l *Link) Dialed() int64 { return l.dialed.Load() }

// Active is the number of live connections.
func (l *Link) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.pipes)
}

// PeakActive is the highest number of simultaneous connections seen.
func (l *Link) PeakActive() int64 { return l.peak.Load() }

// Charged is what the link has charged each connection it served (not the
// refused ones), in the order they were accepted: the model time at which the
// Mac side last received bytes. It counts the delay along the longest chain of
// cause and effect, the way the Mac pays it, so opening a stream is three
// round trips however long the machine took to schedule the goroutines in
// between; it never includes time spent in Stall. The wall clock, which load
// only ever lengthens, can be no shorter than this and has no other relation
// to it. With jitter the figure includes the jitter that was drawn.
func (l *Link) Charged() []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]time.Duration, len(l.clocks))
	for i, c := range l.clocks {
		out[i] = c.at(sideMac)
	}
	return out
}

// KillAll resets every live connection, as a dropped Wi-Fi or a NAT that
// forgot its table would.
func (l *Link) KillAll() int {
	l.mu.Lock()
	var all []*pipe
	for p := range l.pipes {
		all = append(all, p)
	}
	l.mu.Unlock()
	for _, p := range all {
		p.reset()
	}
	return len(all)
}

// SetFastOpen turns the TCP handshake round trip before the first byte off
// (TCP Fast Open with a cookie already in hand) or back on.
func (l *Link) SetFastOpen(on bool) { l.fastOpen.Store(on) }

func (l *Link) handshake() time.Duration {
	if l.fastOpen.Load() {
		return 0
	}
	return l.RTT()
}

// RefuseNew makes new connections fail at once (a closed port) until cleared.
func (l *Link) RefuseNew(on bool) {
	l.mu.Lock()
	l.refuse = on
	l.mu.Unlock()
}

// Stall holds all bytes in flight and queued (a black hole: the path is up
// but nothing arrives) until cleared.
func (l *Link) Stall(on bool) {
	l.mu.Lock()
	l.stalled = on
	l.mu.Unlock()
}

func (l *Link) isStalled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stalled
}

// Close stops listening and resets every connection.
func (l *Link) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.ln.Close()
	l.KillAll()
}

// oneWay is half the RTT with jitter spread over the round trip.
func (l *Link) oneWay() time.Duration {
	d := time.Duration(l.rtt.Load()) / 2
	if j := time.Duration(l.jitter.Load()); j > 0 {
		l.rngMu.Lock()
		d += time.Duration(l.rng.Int63n(int64(j)+1)) - j/2
		l.rngMu.Unlock()
	}
	if d < 0 {
		d = 0
	}
	return d
}

func (l *Link) serve() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return
		}
		l.accepted.Add(1)
		l.mu.Lock()
		refuse := l.refuse || l.closed
		l.mu.Unlock()
		if refuse {
			setLinger0(c)
			c.Close()
			continue
		}
		p := &pipe{l: l, c: c, done: make(chan struct{}), clock: &clock{}}
		l.mu.Lock()
		l.pipes[p] = struct{}{}
		l.clocks = append(l.clocks, p.clock)
		n := int64(len(l.pipes))
		l.mu.Unlock()
		for {
			old := l.peak.Load()
			if n <= old || l.peak.CompareAndSwap(old, n) {
				break
			}
		}
		go p.run()
	}
}

func setLinger0(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetLinger(0)
	}
}

type chunk struct {
	data  []byte
	at    time.Time
	eof   bool
	model time.Duration // the sender's model time plus the delay charged to this chunk
}

// The two ends of a connection.
const (
	sideMac = iota
	sideServer
)

// clock is the model time of one connection, per side: the delay charged along
// the longest chain of cause and effect that ended with bytes reaching that
// side. A chunk read from a side is stamped with that side's time plus its own
// delay; when it reaches the other side, that side's time becomes the later of
// the two. A side's time is advanced before the bytes are written to it, so
// whatever it sends in answer is stamped after them.
type clock struct {
	mu sync.Mutex
	t  [2]time.Duration
}

func (c *clock) at(side int) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t[side]
}

func (c *clock) reach(side int, t time.Duration) {
	c.mu.Lock()
	if t > c.t[side] {
		c.t[side] = t
	}
	c.mu.Unlock()
}

// queue is an unbounded FIFO of delayed chunks.
type queue struct {
	mu   sync.Mutex
	cond *sync.Cond
	q    []chunk
	last time.Time
	dead bool
}

func newQueue() *queue {
	q := &queue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *queue) push(c chunk) {
	q.mu.Lock()
	if c.at.Before(q.last) {
		c.at = q.last // never overtake: TCP delivers in order
	}
	q.last = c.at
	q.q = append(q.q, c)
	q.mu.Unlock()
	q.cond.Signal()
}

func (q *queue) pop() (chunk, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.q) == 0 && !q.dead {
		q.cond.Wait()
	}
	if len(q.q) == 0 {
		return chunk{}, false
	}
	c := q.q[0]
	q.q = q.q[1:]
	return c, true
}

func (q *queue) kill() {
	q.mu.Lock()
	q.dead = true
	q.mu.Unlock()
	q.cond.Broadcast()
}

type pipe struct {
	l    *Link
	c    net.Conn // Mac side
	sMu  sync.Mutex
	s    net.Conn // server side, dialed when the first byte is due
	once sync.Once
	done chan struct{}
	qs   [2]*queue // by the side the bytes come from
	// clock is shared with the link, which reports it.
	clock *clock
	// halves counts directions that ended with a FIN; guarded by sMu.
	halves int
}

func (p *pipe) server() net.Conn {
	p.sMu.Lock()
	defer p.sMu.Unlock()
	return p.s
}

func (p *pipe) reset() {
	p.once.Do(func() {
		close(p.done)
		setLinger0(p.c)
		p.c.Close()
		if s := p.server(); s != nil {
			setLinger0(s)
			s.Close()
		}
		for _, q := range p.qs {
			if q != nil {
				q.kill()
			}
		}
		p.l.mu.Lock()
		delete(p.l.pipes, p)
		p.l.mu.Unlock()
	})
}

func (p *pipe) run() {
	p.qs[sideMac], p.qs[sideServer] = newQueue(), newQueue()
	go p.read(sideMac, p.c, p.l.handshake())
	go p.write(sideMac, func() (net.Conn, error) {
		p.sMu.Lock()
		defer p.sMu.Unlock()
		if p.s != nil {
			return p.s, nil
		}
		s, err := net.Dial("tcp", p.l.target)
		if err != nil {
			return nil, err
		}
		p.s = s
		p.l.dialed.Add(1)
		go p.read(sideServer, s, 0)
		go p.write(sideServer, func() (net.Conn, error) { return p.c, nil })
		return s, nil
	})
}

// read moves what src, the connection of side from, sends into that side's
// queue, stamped with when the far end would receive it. extra is added once,
// before the first byte (the handshake).
func (p *pipe) read(from int, src net.Conn, extra time.Duration) {
	q := p.qs[from]
	buf := make([]byte, 32<<10)
	first := true
	for {
		n, err := src.Read(buf)
		if n > 0 {
			d := p.l.oneWay()
			if first {
				d += extra
				first = false
			}
			q.push(chunk{data: append([]byte(nil), buf[:n]...), at: time.Now().Add(d), model: p.clock.at(from) + d})
		}
		if err != nil {
			if err != io.EOF {
				p.reset()
				return
			}
			d := p.l.oneWay()
			if first {
				d += extra
			}
			q.push(chunk{eof: true, at: time.Now().Add(d), model: p.clock.at(from) + d})
			return
		}
	}
}

// write delivers the queue of side from to the other side when each chunk is due.
func (p *pipe) write(from int, dst func() (net.Conn, error)) {
	q := p.qs[from]
	var out net.Conn
	for {
		c, ok := q.pop()
		if !ok {
			return
		}
		for {
			if wait := time.Until(c.at); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-p.done:
					t.Stop()
					return
				}
			}
			if !p.l.isStalled() {
				break
			}
			select {
			case <-time.After(10 * time.Millisecond):
			case <-p.done:
				return
			}
		}
		p.clock.reach(1-from, c.model)
		if out == nil {
			var err error
			if out, err = dst(); err != nil {
				p.reset()
				return
			}
		}
		if c.eof {
			if tc, ok := out.(interface{ CloseWrite() error }); ok {
				tc.CloseWrite()
			} else {
				out.Close()
			}
			p.finishHalf()
			return
		}
		if _, err := out.Write(c.data); err != nil {
			p.reset()
			return
		}
	}
}

// finishHalf resets nothing: a connection ends when both directions did.
func (p *pipe) finishHalf() {
	p.sMu.Lock()
	defer p.sMu.Unlock()
	p.halves++
	if p.halves == 2 {
		go p.reset()
	}
}
