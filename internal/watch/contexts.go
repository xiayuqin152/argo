package watch

import (
	"slices"
	"sort"
)

// SubscribeContext watches an open context and retains the most recently
// used three closed contexts. Scopes with identical roots share one slot;
// roots shared by several contexts still own only one recursive watch.
func (h *Hub) SubscribeContext(roots []string) (*Sub, error) {
	return h.subscribe(roots, true, false, nil)
}

func sameScope(a, b *Sub) bool {
	if len(a.roots) != len(b.roots) {
		return false
	}
	for path := range a.roots {
		if b.roots[path] == nil {
			return false
		}
	}
	return true
}

func (h *Hub) dropSubLocked(s *Sub, toRemove *[]string) {
	for _, r := range s.roots {
		if s.files {
			r.fileSubs--
		}
		r.refs--
		if r.refs == 0 {
			h.releaseLocked(r, toRemove)
		}
	}
	s.roots = nil
	if s.released != nil {
		close(s.released)
	}
}

func (h *Hub) forgetRecentLocked(s *Sub, toRemove *[]string) {
	for i, old := range h.recent {
		if sameScope(s, old) {
			h.recent = slices.Delete(h.recent, i, i+1)
			h.dropSubLocked(old, toRemove)
			return
		}
	}
}

func (h *Hub) closeSubLocked(s *Sub, toRemove *[]string) {
	if !s.keep || h.closed {
		h.dropSubLocked(s, toRemove)
		return
	}
	for other := range h.subs {
		if other.keep && sameScope(s, other) {
			h.dropSubLocked(s, toRemove)
			return
		}
	}
	h.recent = append(h.recent, s)
	sort.Slice(h.recent, func(i, j int) bool { return h.recent[i].used > h.recent[j].used })
	if len(h.recent) > 3 {
		old := h.recent[3]
		h.recent = slices.Delete(h.recent, 3, len(h.recent))
		h.dropSubLocked(old, toRemove)
	}
}
