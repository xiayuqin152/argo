package browser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"strings"
	"time"

	"loom/internal/control"
)

// Activation and reuse of pages an Agent already has open.
//
// `use` and a repeated `open` of the same page used to leave the Agent's
// page behind the user's: `use` only moved the Agent's own "current" pointer.
// Both now also make the page the workspace's UI-active tab and send the
// browserActivity event every Agent command sends, which panes showing the
// group answer by selecting the page.

// claimTTL is how long a `ui url` link waits for the native tab it opens to
// be adopted before the tab stays the user's.
const claimTTL = 20 * time.Second

// sameDocumentURL reports whether two page URLs name the same document for
// reuse: scheme, host, port, path and query match, the fragment is ignored.
// Anything that does not parse as an absolute URL compares as the raw text.
func sameDocumentURL(a, b string) bool {
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Hostname(), ub.Hostname()) &&
		effectivePort(ua) == effectivePort(ub) && pathOrRoot(ua) == pathOrRoot(ub) && ua.RawQuery == ub.RawQuery
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func pathOrRoot(u *url.URL) string {
	if p := u.EscapedPath(); p != "" {
		return p
	}
	return "/"
}

// reusablePageLocked is the page already showing rawURL that the caller may
// drive (canOperateLocked): one in its own group (its current page when that
// matches, else the first), else one the user handed to it. Another session's
// or the user's page is never found, so reuse cannot hand it over: no match
// means the caller opens a new page. h.mu is held.
func (h *Hub) reusablePageLocked(c Caller, rawURL string) *Tab {
	if c.User {
		return nil
	}
	own := h.callerGroupLocked(c)
	var first, granted *Tab
	for i := range h.state.Tabs {
		t := &h.state.Tabs[i]
		if t.WS != c.WS || !sameDocumentURL(t.URL, rawURL) || !h.canOperateLocked(c, t) {
			continue
		}
		switch {
		case own == nil || t.Group != own.ID:
			if granted == nil {
				granted = t
			}
		case t.ID == own.Current:
			return t
		case first == nil:
			first = t
		}
	}
	if first != nil {
		return first
	}
	return granted
}

// activateLocked makes t the caller's current page and the page the user's UI
// shows for its workspace. It reports whether the catalog revision moved.
// h.mu is held; the caller saves and then calls announceActivation.
func (h *Hub) activateLocked(c Caller, t *Tab) bool {
	changed := h.state.Active[t.WS] != t.ID
	h.state.Active[t.WS] = t.ID
	h.selectTabLocked(c, t)
	if changed {
		h.state.Revision++
	}
	return changed
}

// announceActivation tells the pages and the Mac that t is now the active
// page, with the same activity event every Agent command sends.
func (h *Hub) announceActivation(c Caller, ws, id string, changed bool) {
	h.mu.Lock()
	if t := h.findLocked(id); t != nil && t.WS == c.WS && h.canOperateLocked(c, t) {
		action := c.auditAction
		if action == "" {
			action = "use"
		}
		h.queueCatalogAuditLocked(c, t, action)
	}
	h.mu.Unlock()
	if changed {
		h.publishTabs(ws)
	}
	h.broadcastCatalog()
	h.activity(c, id, "use")
}

// ReuseURL activates the page the caller's group already shows at rawURL
// (`ui url` opens no second copy). Activation is catalog metadata: it needs
// no browser control grant.
func (h *Hub) ReuseURL(c Caller, rawURL string) (string, bool) {
	unlock := h.lockOpen(c)
	defer unlock()
	h.mu.Lock()
	t := h.reusablePageLocked(c, rawURL)
	if t == nil {
		h.mu.Unlock()
		return "", false
	}
	changed := h.activateLocked(c, t)
	id := t.ID
	err := h.saveLocked()
	h.mu.Unlock()
	if err != nil {
		return "", false
	}
	c.auditAction = reasonSameURL
	h.announceActivation(c, c.WS, id, changed)
	return id, true
}

// urlClaim is a `ui url` link waiting for its native tab.
type urlClaim struct {
	caller  Caller
	url     string
	token   string // one-time; "" for a caller Argo cannot identify
	expires time.Time
	tab     chan string
}

func newClaimToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "c" + hex.EncodeToString(b[:])
}

// ExpectURL registers that the native tab adopted for this caller's `ui url`
// is its own: handleAdopt then records the caller as owner, so the Agent can
// close it and it goes away with the Agent's terminal. The token is what the
// page puts on the native open and the shell on its adopt message: only the
// adoption that carries it is claimed, so a page the user opens by hand for
// the same URL in the meantime stays the user's. A shell that predates tokens
// (no `claims` on its ready message) falls back to matching the next tab
// adopted for rawURL in the caller's workspace (or any when it has none). A
// caller Argo cannot identify gets no token and only learns the tab id by
// that URL match. wait blocks until the tab is adopted (its id), the duration
// passes or ctx ends (""), cancel withdraws the claim.
func (h *Hub) ExpectURL(c Caller, rawURL string) (token string, wait func(context.Context, time.Duration) string, cancel func()) {
	cl := &urlClaim{caller: c, url: rawURL, expires: h.now().Add(claimTTL), tab: make(chan string, 1)}
	if c.owner() != "user" {
		cl.token = newClaimToken()
	}
	h.mu.Lock()
	h.pruneClaimsLocked()
	h.claims = append(h.claims, cl)
	h.mu.Unlock()
	wait = func(ctx context.Context, d time.Duration) string {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case id := <-cl.tab:
			return id
		case <-t.C:
		case <-ctx.Done():
		}
		return ""
	}
	cancel = func() {
		h.mu.Lock()
		for i, x := range h.claims {
			if x == cl {
				h.claims = append(h.claims[:i], h.claims[i+1:]...)
				break
			}
		}
		h.mu.Unlock()
	}
	return cl.token, wait, cancel
}

func (h *Hub) pruneClaimsLocked() {
	now := h.now()
	kept := h.claims[:0]
	for _, cl := range h.claims {
		if cl.expires.After(now) {
			kept = append(kept, cl)
		}
	}
	h.claims = kept
}

// takeClaimLocked removes and returns the claim for a tab adopted in ws.
// A tab that carries a token takes the claim with that token and no other.
// Without one, only a caller that has no token (it cannot be identified) is
// matched by URL, and so is any caller when the shell predates tokens
// (legacy): a shell that sends them proves the adoption did not come from the
// link, so an owned claim is never given to it. h.mu is held.
func (h *Hub) takeClaimLocked(ws, rawURL, token string, legacy bool) *urlClaim {
	h.pruneClaimsLocked()
	for i, cl := range h.claims {
		if cl.caller.WS != "" && cl.caller.WS != ws {
			continue
		}
		switch {
		case token != "":
			if cl.token != token {
				continue
			}
		case cl.token != "" && !legacy:
			continue
		default:
			if !sameDocumentURL(cl.url, rawURL) {
				continue
			}
		}
		h.claims = append(h.claims[:i], h.claims[i+1:]...)
		return cl
	}
	return nil
}

// claimGroupLocked is the group a tab adopted for a claim joins: the caller's
// own, so use, --tab, snapshot and every other page command work on it at once
// (canOperateLocked) and the Agent's terminal cleans it up. pane is the group
// the page asked for ("" when it made none). A caller that has a group keeps
// it and the tab joins it; one without takes the pane's group over when that
// holds no page and belongs to nobody (the pane made it for this very link).
// Any other pane group is the user's or someone else's and is never taken over:
// "" tells handleAdopt to open a new group for the caller. The pane's own empty
// group stays; the pane holds its id and closes it with itself. h.mu is held.
func (h *Hub) claimGroupLocked(c Caller, pane string) string {
	if own := h.callerGroupLocked(c); own != nil {
		return own.ID
	}
	if g := h.groupLocked(pane); g != nil && g.Session == "" && !h.groupHasTabsLocked(g.ID) {
		g.Session, g.Terminal = c.key(), c.Terminal
		return g.ID
	}
	return ""
}

// Reuse and Expect let `loomd ui url` use the two above (uibus.URLTabs).
func (h *Hub) Reuse(req control.Request, ws, rawURL string) (string, bool) {
	return h.ReuseURL(urlCaller(req, ws), rawURL)
}

func (h *Hub) Expect(req control.Request, ws, rawURL string) (string, func(context.Context, time.Duration) string, func()) {
	return h.ExpectURL(urlCaller(req, ws), rawURL)
}

func urlCaller(req control.Request, ws string) Caller {
	return Caller{WS: ws, Run: req.Run, Terminal: req.Terminal, Session: req.Session}
}
