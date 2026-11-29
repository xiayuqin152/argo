package macsim

import (
	"context"
	"sync"
	"time"
)

// pool keeps a few authenticated warm http streams open ahead of need, so a
// local connection can start its request on a stream that has already paid
// for the TCP handshake, the TLS handshake and the header exchange. It is the
// model for mac/Sources/LoomKit/WarmPool.swift: the same target size, the same
// bounded background opens (so the gateway's pre-auth limit is never the
// pool's doing), the same age limit, and the same rule for failures: after
// three in a row it stops trying until the control stream comes back or a
// direct open shows the path works.
type pool struct {
	t *Tunnel

	mu        sync.Mutex
	idle      []warmStream
	opening   int
	failures  int
	suspended bool
	live      bool // control is up and the gateway announced http-warm

	hits, misses, discarded int64
}

type warmStream struct {
	s    *Stream
	born time.Time
}

func newPool(t *Tunnel) *pool { return &pool{t: t} }

func (p *pool) start() {
	p.t.wg.Add(1)
	go func() {
		defer p.t.wg.Done()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				p.expire()
			case <-p.t.ctx.Done():
				return
			}
		}
	}()
}

// up is called when the control stream said hello. The gateway's capability
// list decides whether warm streams exist at all.
func (p *pool) up(capabilities []any) {
	warm := false
	for _, c := range capabilities {
		if c == "http-warm" {
			warm = true
		}
	}
	p.mu.Lock()
	p.live = warm
	p.suspended = false
	p.failures = 0
	p.mu.Unlock()
	p.refill()
}

// down is called when the control stream is gone: every idle stream belongs
// to a generation that is over.
func (p *pool) down() {
	p.mu.Lock()
	p.live = false
	idle := p.idle
	p.idle = nil
	p.discarded += int64(len(idle))
	p.mu.Unlock()
	for _, w := range idle {
		w.s.Close()
	}
}

func (p *pool) close() { p.down() }

// take hands out the freshest idle stream, or nil when there is none (the
// caller then opens its own, as it does without a pool).
func (p *pool) take(context.Context) (*Stream, error) {
	p.mu.Lock()
	var got *Stream
	for len(p.idle) > 0 {
		w := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if time.Since(w.born) > p.t.cfg.PoolMaxAge || !w.s.Alive() {
			p.discarded++
			go w.s.Close()
			continue
		}
		got = w.s
		break
	}
	if got != nil {
		p.hits++
	} else {
		p.misses++
	}
	p.mu.Unlock()
	p.refill()
	return got, nil
}

// directOK is told when a stream opened the ordinary way worked: the path is
// fine, so a suspended pool may try again.
func (p *pool) directOK() {
	p.mu.Lock()
	resume := p.suspended
	p.suspended, p.failures = false, 0
	p.mu.Unlock()
	if resume {
		p.refill()
	}
}

func (p *pool) refill() {
	for {
		p.mu.Lock()
		if !p.live || p.suspended || p.t.ctx.Err() != nil ||
			len(p.idle)+p.opening >= p.t.cfg.Pool || p.opening >= p.t.cfg.PoolParallel {
			p.mu.Unlock()
			return
		}
		p.opening++
		p.mu.Unlock()
		go p.openOne()
	}
}

func (p *pool) openOne() {
	s, err := p.t.open(p.t.ctx, map[string]any{"op": "http", "warm": true})
	p.mu.Lock()
	p.opening--
	if err != nil {
		p.failures++
		if p.failures >= 3 {
			p.suspended = true
		}
		retry := !p.suspended && p.live
		delay := p.t.cfg.PoolRetry << min(p.failures-1, 4)
		p.mu.Unlock()
		if retry {
			time.AfterFunc(delay, p.refill)
		}
		return
	}
	p.failures = 0
	if !p.live {
		p.mu.Unlock()
		s.Close()
		return
	}
	p.idle = append(p.idle, warmStream{s: s, born: time.Now()})
	p.mu.Unlock()
	p.refill()
}

// expire replaces idle streams that grew too old.
func (p *pool) expire() {
	p.mu.Lock()
	var old []*Stream
	kept := p.idle[:0]
	for _, w := range p.idle {
		if time.Since(w.born) > p.t.cfg.PoolMaxAge {
			old = append(old, w.s)
			p.discarded++
		} else {
			kept = append(kept, w)
		}
	}
	p.idle = kept
	p.mu.Unlock()
	for _, s := range old {
		s.Close()
	}
	if len(old) > 0 {
		p.refill()
	}
}

func (p *pool) counters() (hits, misses, discarded int64, idle int, suspended bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hits, p.misses, p.discarded, len(p.idle), p.suspended
}

func (p *pool) resetCounters() {
	p.mu.Lock()
	p.hits, p.misses, p.discarded = 0, 0, 0
	p.mu.Unlock()
}
