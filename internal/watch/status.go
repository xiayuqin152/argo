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
			select {
			case s.c <- Event{Type: kind, Root: r.path}:
			default:
			}
		}
	}
}
