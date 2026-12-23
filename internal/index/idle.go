package index

import (
	"log"
	"maps"
	"path/filepath"
	"slices"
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

// Invalidate rechecks changed paths in a resident index, or the whole root
// for a git event without paths. Background notifications neither reload an
// idle root nor count as user activity.
func (m *Manager) Invalidate(root string, paths ...string) error {
	if err := checkRoot(root); err != nil {
		return err
	}
	// A retiring runner has stopped consuming events. Its replacement
	// will list the whole tree, so never hold a watcher up on a disk save.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errClosed
	}
	r := m.roots[root]
	if r == nil || r.retired != nil {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	r.enqueue(paths)
	return nil
}

// InvalidateFile queues a saved file in every resident root containing it.
// Another workspace may have indexed a nested directory or a symlink alias.
// Resolve outside the manager lock and let Invalidate skip retired roots.
func (m *Manager) InvalidateFile(real string) {
	m.mu.Lock()
	roots := slices.Collect(maps.Keys(m.roots))
	m.mu.Unlock()
	for _, root := range roots {
		dir, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(dir, real); err == nil && filepath.IsLocal(rel) {
			m.Invalidate(root, rel)
		}
	}
}
