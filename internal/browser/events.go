package browser

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"loom/internal/events"
)

// subscription is one page's "browser" subscription on the window socket.
type subscription struct {
	h    *Hub
	ws   string
	sink events.Sink
}

// Feed adds the "browser" feed to the window socket.
func (h *Hub) Feed(m *events.Mux) {
	m.Add("browser", h, events.Options{Queue: 64})
}

// Open subscribes a page to the browser directory of workspace req.WS
// (events.Source). Its snapshot is the directory the page's own socket used
// to start with; every later event is a full directory, a host change, or an
// Agent/takeover/download/notice event of that workspace.
func (h *Hub) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	if err := h.scope(req.WS); err != nil {
		code := events.CodeInternal
		var f *Fault
		if errors.As(err, &f) {
			switch f.Status {
			case http.StatusBadRequest:
				code = events.CodeInvalid
			case http.StatusForbidden:
				code = events.CodeForbidden
			case http.StatusNotFound:
				code = events.CodeNotFound
			}
		}
		return nil, &events.Error{Code: code, Msg: err.Error()}
	}
	s := &subscription{h: h, ws: req.WS, sink: sink}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	h.subs[s] = struct{}{}
	h.sendLocked(s, h.tabsSnapshotEventLocked(req.WS))
	return s, nil
}

func (s *subscription) Close() {
	s.h.mu.Lock()
	delete(s.h.subs, s)
	s.h.mu.Unlock()
}

// Inbound: the page sends nothing on this feed.
func (s *subscription) Inbound(json.RawMessage) {}

func (h *Hub) hostStateLocked(ws string) map[string]any {
	hs := h.host
	connected := hs != nil
	ready := connected && hs.ready
	var workspace string
	var expires any
	reason := "disconnected"
	if hs != nil {
		reason = hs.reason
		if g := hs.grant; g != nil && h.now().Before(g.expiresAt) {
			workspace = g.workspace
			expires = g.expiresAt.UTC().Format(time.RFC3339Nano)
		}
	}
	active := ready && expires != nil
	return map[string]any{
		"connected":      connected,
		"ready":          ready,
		"stale":          !connected,
		"available":      active && hs.grant.covers(ws),
		"leaseActive":    active,
		"leaseWorkspace": workspace,
		"leaseExpiresAt": expires,
		"reason":         reason,
	}
}

func (h *Hub) tabsStateLocked(ws string) map[string]any {
	tabs := h.tabsForWSLocked(ws)
	current := h.state.Current[ws+"/user"]
	if current == "" {
		current = h.state.Active[ws]
	}
	return map[string]any{
		"revision": h.state.Revision,
		"tabs":     tabs,
		"groups":   h.groupsForWSLocked(ws),
		"active":   nullable(h.state.Active[ws]),
		"current":  nullable(current),
		"host":     h.hostStateLocked(ws),
		"warning":  h.warning,
	}
}

// agentTab is one page in the Agent-facing tabs view: the Tab plus whether the
// user handed it to this Agent (quote / element pick) instead of it being in
// the Agent's own browser tab.
type agentTab struct {
	Tab
	Granted bool `json:"granted,omitempty"`
}

// callerTabsStateLocked is the Agent-facing tabs view: it lists the pages in
// the caller's own browser tab and the pages the user explicitly granted it.
// Other pages are user data even inside one workspace — their ids, URLs, titles
// and the user's group names/UI selection must not leak to an Agent that cannot
// operate them. The web UI keeps the full workspace view through
// tabsStateLocked. A stale or persisted current that points outside the
// caller's pages is reported as no selection, so a following command fails the
// ownership check instead of driving that page.
func (h *Hub) callerTabsStateLocked(c Caller) map[string]any {
	cur := h.state.Current[c.key()]
	if cur != "" {
		if t := h.findLocked(cur); t == nil || !h.canOperateLocked(c, t) {
			cur = ""
		}
	}
	if c.User {
		v := h.tabsStateLocked(c.WS)
		v["current"] = nullable(cur)
		return v
	}
	g := h.callerGroupLocked(c)
	tabs := []agentTab{}
	groups := []Group{}
	if g != nil {
		groups = append(groups, *g)
	}
	for _, t := range h.tabsForWSLocked(c.WS) {
		own := g != nil && t.Group == g.ID
		granted := !own && t.grantedTo(c.Run)
		if own || granted {
			// The per-caller view carries only this caller's boolean; which
			// other runs were granted a page is not its business.
			t.GrantedRuns = nil
			tabs = append(tabs, agentTab{Tab: t, Granted: granted})
		}
	}
	return map[string]any{
		"revision": h.state.Revision,
		"tabs":     tabs,
		"groups":   groups,
		"active":   nil,
		"current":  nullable(cur),
		"host":     h.hostStateLocked(c.WS),
		"warning":  h.warning,
	}
}

func (h *Hub) tabsEventLocked(ws string) []byte {
	v := h.tabsStateLocked(ws)
	v["type"] = "tabs"
	return eventBytes(ws, v)
}

// tabsSnapshotEventLocked is a page subscription's first frame: the directory
// plus this workspace's download records, so the download bar shows what
// outlived a restart before the next download arrives. Live tab frames do not
// carry it.
func (h *Hub) tabsSnapshotEventLocked(ws string) []byte {
	v := h.tabsStateLocked(ws)
	v["type"] = "tabs"
	v["downloads"] = h.downloadPageRowsLocked(ws)
	return eventBytes(ws, v)
}

func eventBytes(ws string, v map[string]any) []byte {
	v["ws"] = ws
	b, _ := json.Marshal(v)
	return b
}

func (h *Hub) publishTabs(ws string) {
	h.mu.Lock()
	h.publishWSLocked(ws, func() []byte { return h.tabsEventLocked(ws) })
	h.mu.Unlock()
}

func (h *Hub) publishHost() {
	h.mu.Lock()
	msgs := map[string][]byte{}
	for s := range h.subs {
		b := msgs[s.ws]
		if b == nil {
			b = eventBytes(s.ws, map[string]any{"type": "host", "host": h.hostStateLocked(s.ws)})
			msgs[s.ws] = b
		}
		h.sendLocked(s, b)
	}
	h.mu.Unlock()
}

func (h *Hub) publishEvent(ws string, v map[string]any) {
	h.mu.Lock()
	h.publishWSLocked(ws, func() []byte { return eventBytes(ws, v) })
	h.mu.Unlock()
}

// Build once under the snapshot lock, and only for a workspace on screen.
func (h *Hub) publishWSLocked(ws string, build func() []byte) {
	var b []byte
	for s := range h.subs {
		if s.ws != ws {
			continue
		}
		if b == nil {
			b = build()
			if b == nil {
				return
			}
		}
		h.sendLocked(s, b)
	}
}

// sendLocked queues b for one page. A page that fell behind loses the
// subscription (the mux ends it with "overflow" and the page subscribes again
// for a fresh directory).
func (h *Hub) sendLocked(s *subscription, b []byte) {
	if !s.sink.Send(b) {
		delete(h.subs, s)
	}
}
