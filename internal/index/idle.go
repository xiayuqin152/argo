package index

import (
	"log"
	"time"
)

func (m *Manager) sweepIdle() {
	defer m.wg.Done()
	ticker := time.NewTicker(max(time.Nanosecond, min(time.Minute, m.idleAfter/2)))
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			m.releaseIdle(now)
		}
	}
}

func (m *Manager) releaseIdle(now time.Time) {
	before := now.Add(-m.idleAfter)
	m.mu.Lock()
	var roots []string
	for root, r := range m.roots {
		if !r.lastUsed.After(before) && r.retired == nil {
			roots = append(roots, root)
		}
	}
	m.mu.Unlock()
	for _, root := range roots {
		if err := m.release(root, before); err != nil {
			log.Printf("index release %s: %v", root, err)
		}
	}
}

// Retirement remains visible until the save completes. A simultaneous
// Ensure waits, so two generations never overwrite each other's cache.
func (m *Manager) release(root string, before time.Time) error {
	m.mu.Lock()
	r := m.roots[root]
	if r == nil || !before.IsZero() && r.lastUsed.After(before) {
		m.mu.Unlock()
		return nil
	}
	if r.retired != nil {
		done := r.retired
		m.mu.Unlock()
		<-done
		return r.releaseErr
	}
	r.retired = make(chan struct{})
	m.mu.Unlock()
	err := m.stop(r)
	m.mu.Lock()
	delete(m.roots, root)
	r.releaseErr = err
	close(r.retired)
	m.mu.Unlock()
	return err
}

// Invalidate refreshes a resident index after a background git event. It
// neither reloads an idle root nor counts the notification as user activity.
func (m *Manager) Invalidate(root string) error {
	r, err := m.runner(root, false)
	if err != nil || r == nil {
		return err
	}
	r.mu.Lock()
	r.refresh = true
	r.mu.Unlock()
	r.signal()
	return nil
}
