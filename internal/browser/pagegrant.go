package browser

import (
	"net/http"

	"loom/internal/auth"
)

// grantPage records the user's explicit hand-off of one browser page to one
// Agent run: the user quoted the page or picked an element into that Agent's
// composer. The grant lives on the tab (and in tabs.json) across same-origin
// and cross-origin navigation, lets only that run drive the page like its own,
// and never lets it close the page. Only the user's page session may call this;
// a bearer-token API client is refused.
func (h *Hub) grantPage(w http.ResponseWriter, r *http.Request) {
	if !auth.BrowserSession(r) {
		writeFault(w, fault(403, "forbidden", "只有网页里的用户可以把页面交给 Agent"))
		return
	}
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	var p struct {
		Tab string `json:"tab"`
		Run string `json:"run"`
	}
	if err := body(r, &p); err != nil {
		writeFault(w, err)
		return
	}
	id, ok := NormalizeTab(p.Tab)
	if !ok {
		writeFault(w, usage("标签 id 应形如 t1"))
		return
	}
	if !runID.MatchString(p.Run) {
		writeFault(w, usage("run 不合法"))
		return
	}
	changed := false
	h.mu.Lock()
	t := h.findLocked(id)
	if t == nil || t.WS != ws {
		h.mu.Unlock()
		writeFault(w, faultFor("tab_not_found", "找不到本 workspace 的标签"))
		return
	}
	if !t.grantedTo(p.Run) {
		// Copy-on-write: a catalog message may still be marshaling the old
		// slice after h.mu is released.
		t.GrantedRuns = append(append([]string(nil), t.GrantedRuns...), p.Run)
		h.state.Revision++
		changed = true
		if err := h.saveLocked(); err != nil {
			h.mu.Unlock()
			writeFault(w, err)
			return
		}
		h.queueCatalogAuditLocked(Caller{WS: ws, Run: p.Run}, t, "grant")
	}
	h.mu.Unlock()
	if changed {
		h.publishTabs(ws)
		h.broadcastCatalog()
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true})
}

// revokePage is the user's withdrawal of a page hand-off: one run's grant
// (run), or every grant on the tab (no run). The Agent loses the page at once:
// its next command is refused like any other session's page. Only the user's
// page session may call this.
func (h *Hub) revokePage(w http.ResponseWriter, r *http.Request) {
	if !auth.BrowserSession(r) {
		writeFault(w, fault(403, "forbidden", "只有网页里的用户可以收回交给 Agent 的页面"))
		return
	}
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	id, ok := NormalizeTab(r.URL.Query().Get("tab"))
	if !ok {
		writeFault(w, usage("标签 id 应形如 t1"))
		return
	}
	run := r.URL.Query().Get("run")
	if run != "" && !runID.MatchString(run) {
		writeFault(w, usage("run 不合法"))
		return
	}
	h.mu.Lock()
	t := h.findLocked(id)
	if t == nil || t.WS != ws {
		h.mu.Unlock()
		writeFault(w, faultFor("tab_not_found", "找不到本 workspace 的标签"))
		return
	}
	revoked := h.revokeGrantsLocked(t, run)
	if len(revoked) > 0 {
		if err := h.saveLocked(); err != nil {
			h.mu.Unlock()
			writeFault(w, err)
			return
		}
		for _, run := range revoked {
			h.queueCatalogAuditLocked(Caller{WS: ws, Run: run}, t, "revoke")
		}
	}
	h.mu.Unlock()
	if len(revoked) > 0 {
		h.publishTabs(ws)
		h.broadcastCatalog()
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": true, "revoked": revoked})
}

// revokeGrantsLocked removes run's grant on t (every grant when run is ""),
// returning the runs that lost the page. Copy-on-write like grantPage: a
// catalog message may still be marshaling the old slice. h.mu is held; the
// caller saves and publishes.
func (h *Hub) revokeGrantsLocked(t *Tab, run string) []string {
	var kept, revoked []string
	for _, granted := range t.GrantedRuns {
		if run == "" || granted == run {
			revoked = append(revoked, granted)
		} else {
			kept = append(kept, granted)
		}
	}
	if len(revoked) == 0 {
		return nil
	}
	t.GrantedRuns = kept
	h.state.Revision++
	return revoked
}
