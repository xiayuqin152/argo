package gateway

import (
	"sync"
	"time"
)

// Warm http streams (api.md v1.14, capability "http-warm"). Opening a stream
// costs a TCP handshake, a TLS handshake and the header exchange: three round
// trips before the first byte of a request can leave the Mac. A page that
// opens a dozen sockets at once, one after another, pays that dozen times.
// With {"op":"http","warm":true} the Mac opens streams ahead of time and
// keeps a few idle: the gateway authenticates and answers {"ok":true} at once
// and dials loomd only when the first byte of the request arrives, so an idle
// stream holds no connection to loomd and loomd's own header timeout never
// sees it. After that first byte it is an ordinary http stream.
const (
	// DefaultWarmIdle is how long an unused warm stream may wait for its first
	// byte. The Mac replaces its idle streams long before that; this only
	// bounds one it forgot (a crashed Mac, a path that went quiet).
	DefaultWarmIdle = 3 * time.Minute
	// MaxWarmPerDevice bounds the warm streams one device holds open; the next
	// is refused with CodeBusy. They are idle, so this protects descriptors,
	// not CPU.
	MaxWarmPerDevice = 32
)

// warmGate counts the warm streams each device holds.
type warmGate struct {
	mu  sync.Mutex
	per map[string]int
}

func newWarmGate() *warmGate { return &warmGate{per: map[string]int{}} }

func (w *warmGate) acquire(device string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.per[device] >= MaxWarmPerDevice {
		return false
	}
	w.per[device]++
	return true
}

func (w *warmGate) release(device string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.per[device]--; w.per[device] <= 0 {
		delete(w.per, device)
	}
}

// count is the slots the device holds; 0 when the key is gone.
func (w *warmGate) count(device string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.per[device]
}

// pipeWarm serves an authenticated warm http stream: reply now, wait for the
// request, dial loomd, then pipe. If loomd cannot be reached when the request
// comes, the stream is closed without a reply: the Mac's browser sees a reset
// on its first request, as it would if loomd had just stopped.
func (g *Gateway) pipeWarm(s *stream) {
	defer s.Close()
	if !g.warm.acquire(s.device) {
		s.fail(CodeBusy, "空闲的预热通道太多")
		return
	}
	released := false
	releaseWarm := func() {
		if !released {
			released = true
			g.warm.release(s.device)
		}
	}
	defer releaseWarm()
	if err := s.replyOK(); err != nil {
		return
	}
	s.rmu.Lock()
	hasBuffered := s.r != nil && s.r.Buffered() > 0
	if !hasBuffered {
		s.releaseReaderLocked()
	}
	s.rmu.Unlock()
	if !hasBuffered {
		s.Conn.SetReadDeadline(time.Now().Add(g.o.WarmIdle))
		var b [4096]byte
		for {
			n, err := s.Conn.Read(b[:])
			if n > 0 {
				s.rmu.Lock()
				s.firstBuf = append(s.firstBuf[:0], b[:n]...)
				s.directRead.Store(false)
				s.rmu.Unlock()
				break
			}
			if err != nil {
				return // unused for too long, or the Mac let it go
			}
		}
		s.Conn.SetReadDeadline(time.Time{})
	}
	up, err := g.dialUpstream(g.o.API, "http")
	if err != nil {
		return
	}
	defer up.Close()
	// Promoted into an active HTTP/WebSocket pipe: release the idle warm slot
	// so long-lived connections do not saturate MaxWarmPerDevice.
	releaseWarm()
	Pipe(g.ctx, s, up)
}
