package channel

import (
	"context"
	"io"
	"log"
	"sync/atomic"
)

// RevokePending interrupts consent/open waits before taking the lifecycle lock.
func (m *Manager) RevokePending() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.open {
		if l.cancel != nil {
			l.cancel()
		}
	}
}

// Revoke consumes the authenticated Mac's revocation event. It removes dev
// listeners, active streams and saved intent, so restart cannot resurrect them.
func (m *Manager) Revoke(phoneOnly bool) {
	m.mu.Lock()
	if phoneOnly {
		m.phoneRevision++
	} else {
		m.revision++
	}
	var closed []*live
	for name, l := range m.open {
		if phoneOnly && !deviceSpec(l.info.Spec) {
			continue
		}
		delete(m.open, name)
		if l.cancel != nil {
			l.cancel()
		}
		l.stopOnce.Do(func() { close(l.stop) })
		closed = append(closed, l)
	}
	m.pendingUnbind = append(m.pendingUnbind, closed...)
	m.mu.Unlock()
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.drainPendingUnbind()
	for _, l := range closed {
		m.unbind(l)
	}
	if err := m.save(); err != nil {
		log.Printf("保存通道撤销失败：%v", err)
	}
}

type meteredStream struct {
	io.ReadWriteCloser
	in, out *atomic.Int64
}

func (s *meteredStream) Read(b []byte) (int, error) {
	n, e := s.ReadWriteCloser.Read(b)
	s.in.Add(int64(n))
	return n, e
}
func (s *meteredStream) Write(b []byte) (int, error) {
	n, e := s.ReadWriteCloser.Write(b)
	s.out.Add(int64(n))
	return n, e
}
func (s *meteredStream) CloseWrite() error {
	if c, ok := s.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return c.CloseWrite()
	}
	return s.Close()
}
func pipeContext(ctx context.Context, a, b io.ReadWriteCloser) {
	stop := context.AfterFunc(ctx, func() { a.Close(); b.Close() })
	defer stop()
	pipe(a, b)
}

type managedStream struct {
	io.ReadWriteCloser
	stop func() bool
}

func (s *managedStream) Close() error { s.stop(); return s.ReadWriteCloser.Close() }
func (s *managedStream) CloseWrite() error {
	if c, ok := s.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return c.CloseWrite()
	}
	return s.Close()
}

// Stats are authenticated Mac transport observations. Only to-mac traffic is
// counted there; all other byte counters are measured at the dev listener.
type Stats struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	Conns     int    `json:"conns"`
	BytesIn   int64  `json:"bytesIn"`
	BytesOut  int64  `json:"bytesOut"`
	LastError string `json:"lastError,omitempty"`
}

func (m *Manager) UpdateStats(stats []Stats) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var (
		hasEpoch bool
		curEpoch uint64
	)
	if em, ok := m.opts.Mac.(hostEpochMac); ok {
		var liveHost bool
		curEpoch, liveHost = em.CurrentHostEpoch()
		cbEpoch := em.ActiveCallbackEpoch()
		if !liveHost || (cbEpoch != 0 && curEpoch != cbEpoch) {
			return
		}
		hasEpoch = true
	}
	for _, s := range stats {
		l := m.open[s.Name]
		if l == nil || s.Conns < 0 || s.Conns > maxConns || s.BytesIn < 0 || s.BytesOut < 0 || (s.State != "ready" && s.State != "opening" && s.State != "error") {
			continue
		}
		if hasEpoch && l.stateEpoch > curEpoch {
			continue
		}
		l.info.State = s.State
		if hasEpoch {
			l.stateEpoch = curEpoch
		}
		if l.info.Kind == ToMac {
			l.info.LastError = s.LastError
			l.info.Conns = s.Conns
			l.bytesIn.Store(s.BytesIn)
			l.bytesOut.Store(s.BytesOut)
		} else if s.LastError != "" {
			l.info.LastError = s.LastError
		} else if s.State == "ready" {
			// The Mac restored this channel: an older reverse failure is no
			// longer the channel's current state (it stays in the log).
			l.info.LastError = ""
		}
	}
}

func (m *Manager) HostChanged(connected bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var (
		hasEpoch bool
		curEpoch uint64
	)
	if em, ok := m.opts.Mac.(hostEpochMac); ok {
		var liveHost bool
		curEpoch, liveHost = em.CurrentHostEpoch()
		cbEpoch := em.ActiveCallbackEpoch()
		if !connected {
			if liveHost {
				return
			}
		} else {
			if !liveHost {
				for _, l := range m.open {
					if l.opening {
						continue
					}
					l.stateEpoch = 0
					l.info.State = "disconnected"
				}
				return
			}
			if cbEpoch != 0 && curEpoch != cbEpoch {
				return
			}
		}
		hasEpoch = true
	}
	for _, l := range m.open {
		if l.opening {
			continue
		}
		if connected {
			if hasEpoch && l.stateEpoch >= curEpoch && (l.info.State == "ready" || l.info.State == "error") {
				continue
			}
			l.info.State = "restoring"
		} else {
			l.stateEpoch = 0
			l.info.State = "disconnected"
		}
	}
}

func deviceSpec(s Spec) bool {
	switch s.Kind {
	case ADB, Phone, HDC, USBMux:
		return true
	}
	if s.Kind == FromMac {
		port := targetPort(s.Target)
		return port == 5037 || port == 8710
	}
	return false
}
