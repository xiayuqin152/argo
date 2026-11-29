package watch

// Status describes the recursive and git metadata watches covering a root.
// Truncated also reports kernel limits, permission errors and overflows.
type Status struct {
	Watched   int    `json:"watched"`
	Limit     int    `json:"limit"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

func (h *Hub) Status(path string) Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := Status{Limit: MaxWatches}
	r := h.roots[path]
	if r == nil {
		return st
	}
	st.Truncated, st.Error = r.truncated, r.watchErr
	for _, owners := range h.dirs {
		if owners[r] {
			st.Watched++
		}
	}
	for dir, owners := range h.gitDirs {
		if owners[r] && !h.dirs[dir][r] {
			st.Watched++
		}
	}
	return st
}

func (h *Hub) watchedLocked() int {
	n := len(h.dirs)
	for dir := range h.gitDirs {
		if h.dirs[dir] == nil {
			n++
		}
	}
	for dir := range h.wtDirs {
		if !h.sharedLocked(dir) {
			n++
		}
	}
	return n
}

func (h *Hub) truncateLocked(r *root, message string) {
	changed := !r.truncated || r.watchErr != message
	r.truncated, r.watchErr = true, message
	if changed {
		h.broadcastLocked(r, "watch")
	}
}

func (h *Hub) failRoot(r *root, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.activeLocked(r) {
		h.truncateLocked(r, err.Error())
	}
}

func (h *Hub) notify(r *root) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.activeLocked(r) {
		h.broadcastLocked(r, "watch")
	}
}

func (h *Hub) broadcastLocked(r *root, kind string) {
	for s := range h.subs {
		if kind == "watch" && !s.keep || kind == "files" && !s.files {
			continue
		}
		if s.roots[r.path] == r {
			select {
			case s.c <- Event{Type: kind, Root: r.path}:
			default:
			}
		}
	}
}
