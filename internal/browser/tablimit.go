package browser

import (
	"context"

	"loom/internal/control"
)

// Page discipline for Agents: an Agent that is asked to show or open another
// address moves the page it already has instead of opening one more, and keeps
// at most TabLimit pages of its own. Only pages the Agent opened itself in its
// own browser tab count and can be taken over by this rule; a page the user
// took over, one waiting for the user, one the user handed to the Agent and
// any other session's page are never moved. A user caller is not limited.

// DefaultTabLimit is how many pages of its own an Agent may have open before a
// request for one more reuses the one it used longest ago (Settings › 浏览器).
const DefaultTabLimit = 3

// MaxTabLimit caps the setting.
const MaxTabLimit = 20

// Why a page request moved an existing page instead of opening a new one; the
// `reason` of the reply.
const (
	reasonSameURL     = "same_url"     // the page already shows the address
	reasonCurrentPage = "current_page" // the default: the Agent's current page navigates
	reasonTabLimit    = "tab_limit"    // `--new` at the limit: the least recently used page navigates
)

// tabLimit is the saved limit (Settings › 浏览器), DefaultTabLimit when none
// is saved; at least 1.
func (h *Hub) tabLimit() int {
	n := h.layout.AgentTabLimit()
	if h.opts.TabLimit != nil {
		n = h.opts.TabLimit()
	}
	if n < 1 {
		return DefaultTabLimit
	}
	return min(n, MaxTabLimit)
}

// ownPagesLocked are the pages the caller opened itself in its own group that
// the user has not taken over and is not waiting in. h.mu is held.
func (h *Hub) ownPagesLocked(c Caller) []*Tab {
	if c.User || c.owner() == "user" {
		return nil
	}
	g := h.callerGroupLocked(c)
	if g == nil {
		return nil
	}
	var pages []*Tab
	for i := range h.state.Tabs {
		t := &h.state.Tabs[i]
		if t.WS == c.WS && t.Group == g.ID && t.Owner == c.owner() && !t.Takeover && !h.asks[t.ID] {
			pages = append(pages, t)
		}
	}
	return pages
}

// lastUsedBefore orders pages by when the Agent last used them (any command,
// use or open: activity), the older creation first on a tie.
func (h *Hub) lastUsedBefore(a, b *Tab) bool {
	ua, ub := h.used[a.ID], h.used[b.ID]
	if !ua.Equal(ub) {
		return ua.Before(ub)
	}
	return a.Order < b.Order
}

func (h *Hub) leastRecentLocked(pages []*Tab) *Tab {
	var least *Tab
	for _, t := range pages {
		if least == nil || h.lastUsedBefore(t, least) {
			least = t
		}
	}
	return least
}

func (h *Hub) mostRecentLocked(pages []*Tab) *Tab {
	var most *Tab
	for _, t := range pages {
		if most == nil || h.lastUsedBefore(most, t) {
			most = t
		}
	}
	return most
}

// navTargetLocked is the page a request to show another address moves instead
// of opening a new one, with the reason, or nil when a new page is right.
// Without fresh it is the caller's current page (else its most recently used
// one); with fresh (`--new`) a new page is opened until the caller has
// TabLimit pages, then the least recently used one is moved. h.mu is held.
func (h *Hub) navTargetLocked(c Caller, fresh bool) (*Tab, string) {
	own := h.ownPagesLocked(c)
	if len(own) == 0 {
		return nil, ""
	}
	if fresh {
		if len(own) < h.tabLimit() {
			return nil, ""
		}
		return h.leastRecentLocked(own), reasonTabLimit
	}
	if g := h.callerGroupLocked(c); g != nil {
		for _, t := range own {
			if t.ID == g.Current {
				return t, reasonCurrentPage
			}
		}
	}
	return h.mostRecentLocked(own), reasonCurrentPage
}

// NavTarget is the page `loomd ui url` moves to the link instead of opening a
// native tab for it ("" when a new tab is right, or when the Mac has not
// allowed the Agent to drive pages, which navigating needs).
func (h *Hub) NavTarget(req control.Request, ws string, fresh bool) (tab, reason string) {
	c := urlCaller(req, ws)
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, _, err := h.requireGrantLocked(ws); err != nil {
		return "", ""
	}
	if t, why := h.navTargetLocked(c, fresh); t != nil {
		return t.ID, why
	}
	return "", ""
}

// NavigateURL moves the caller's page tab to rawURL for `ui url`, once the
// page has agreed that Argo opens the link: the same ownership check and
// navigation as `open --tab`, then the page is brought to the front and the
// window that asked shows it (claim is the token it holds). It returns the
// navigation result.
func (h *Hub) NavigateURL(ctx context.Context, req control.Request, ws, tab, rawURL, claim, reason string) (any, error) {
	c := urlCaller(req, ws)
	c.auditAction = reason
	out, err := h.open(ctx, c, Params{Op: "open", Tab: tab}, map[string]any{"url": rawURL})
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	changed := false
	if t := h.findLocked(tab); t != nil {
		changed = h.activateLocked(c, t)
		err = h.saveLocked()
	}
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if changed {
		h.publishTabs(ws)
		h.broadcastCatalog()
	}
	h.activityClaim(c, tab, "open", claim)
	reply, _ := out.(map[string]any)
	return reply["navigation"], nil
}
