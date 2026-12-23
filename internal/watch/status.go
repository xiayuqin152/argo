package watch

// ReasonQuota and ReasonGap distinguish watch quota exhaustion (MaxWatches or
// kernel watch/fd/memory limits) from coverage gaps (unreadable directories,
// EvalSymlinks failures, non-quota watcher errors, or event overflows).
const (
	ReasonQuota = "quota"
	ReasonGap   = "gap"
)

// Status describes the recursive and git metadata watches covering a root.
// Truncated reports watch quota limits or coverage gaps (classified by Reason).
// GitError reports invalid own .git metadata when the root fell back to
// plain-folder watching without truncating directory coverage.
type Status struct {
	Watched   int    `json:"watched"`
	Limit     int    `json:"limit"`
	Truncated bool   `json:"truncated"`
	Reason    string `json:"reason,omitempty"`
	Error     string `json:"error,omitempty"`
	GitError  string `json:"gitError,omitempty"`
}

func (h *Hub) Status(path string) Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := Status{Limit: MaxWatches}
	r := h.roots[path]
	if r == nil {
		return st
	}
	st.Truncated, st.Error, st.GitError = r.truncated, r.watchErr, r.gitErr
	if r.truncated {
		if r.quotaExhausted {
			st.Reason = ReasonQuota
		} else {
			st.Reason = ReasonGap
		}
	}
	st.Watched = len(r.dirs)
	for dir := range r.gitDirs {
		if _, dup := r.dirs[dir]; !dup {
			st.Watched++
		}
	}
	return st
}

// Ownership maps can overlap. Only count shared paths near the limit.
func (h *Hub) atLimitLocked() bool {
	return len(h.dirs)+len(h.gitDirs)+len(h.wtDirs)+len(h.fileWatched) >= MaxWatches && h.watchedLocked() >= MaxWatches
}

func (h *Hub) watchedLocked() int {
	n := len(h.dirs)
	for dir := range h.gitDirs {
		if h.dirs[dir] == nil {
			n++
		}
	}
	for dir := range h.fileWatched {
		if h.fileWatchLiveLocked(dir) && h.dirs[dir] == nil && h.gitDirs[dir] == nil {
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

func (h *Hub) truncateQuotaLocked(r *root, message string) {
	changed := !r.truncated || !r.quotaExhausted || r.watchErr != message
	r.truncated = true
	r.quotaExhausted = true
	r.watchErr = message
	if changed {
		h.broadcastLocked(r, "watch")
	}
}

func (h *Hub) truncateGapLocked(r *root, message string) {
	changed := !r.truncated
	r.truncated = true
	if !r.quotaExhausted {
		if r.watchErr != message {
			changed = true
		}
		r.watchErr = message
	}
	if changed {
		h.broadcastLocked(r, "watch")
	}
}

func (h *Hub) setGitErrLocked(r *root, message string) {
	changed := r.gitErr != message
	r.gitErr = message
	if changed {
		h.broadcastLocked(r, "watch")
	}
}

func (h *Hub) failRoot(r *root, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.activeLocked(r) {
		if isWatchQuotaErr(err) {
			h.truncateQuotaLocked(r, err.Error())
		} else {
			h.truncateGapLocked(r, err.Error())
		}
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
			s.sendLocked(Event{Type: kind, Root: r.path})
		}
	}
}

func (s *Sub) sendLocked(ev Event) {
	if s.pending != nil {
		s.pending[ev] = struct{}{}
		return
	}
	select {
	case s.c <- ev:
	default:
		s.pending = make(map[Event]struct{})
		s.stop = make(chan struct{})
		s.hub.goLocked(func() { s.drain(ev) })
	}
}

// Until pending is nil again, this is the only sender and owns closing c.
// A path-only subscription may never read c, so Close must unblock it.
func (s *Sub) drain(ev Event) {
	for {
		select {
		case <-s.stop:
			close(s.c)
			return
		case s.c <- ev:
		}
		s.hub.mu.Lock()
		if s.closed || len(s.pending) == 0 {
			if s.closed {
				close(s.c)
			}
			s.pending = nil
			s.hub.mu.Unlock()
			return
		}
		for ev = range s.pending {
			delete(s.pending, ev)
			break
		}
		s.hub.mu.Unlock()
	}
}

func (s *Sub) closeLocked() {
	s.closed = true
	if s.pending != nil {
		close(s.stop)
		s.pending = nil
	} else {
		close(s.c)
	}
}
