package browser

import (
	"net/http"
	"strings"
	"sync"
)

// Group is one top-level browser tab, containing several page Tabs. Session
// binds an Agent run (or an unmanaged terminal) independently of UI selection.
// Name is user data; page titles never write it. IDs share the page allocator.
type Group struct {
	ID       string `json:"id"`
	WS       string `json:"ws"`
	Session  string `json:"session,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Name     string `json:"name,omitempty"`
	Current  string `json:"current,omitempty"`
}

type sessionOpen struct {
	sync.Mutex
	refs int
}

// Only opens from the same session wait on each other. In particular, two
// first opens cannot both observe an unbound session and create two groups.
func (h *Hub) lockOpen(c Caller) func() {
	key := c.key()
	h.mu.Lock()
	if h.openLocks == nil {
		h.openLocks = map[string]*sessionOpen{}
	}
	l := h.openLocks[key]
	if l == nil {
		l = &sessionOpen{}
		h.openLocks[key] = l
	}
	l.refs++
	h.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		h.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(h.openLocks, key)
		}
		h.mu.Unlock()
	}
}

func (c Caller) owner() string {
	if c.Run != "" {
		return "agent:" + c.Run
	}
	if c.Terminal != "" {
		return "terminal:" + c.Terminal
	}
	if c.Session != "" {
		return "session:" + c.Session
	}
	return "user"
}

func (h *Hub) groupLocked(id string) *Group {
	for i := range h.state.Groups {
		if h.state.Groups[i].ID == id {
			return &h.state.Groups[i]
		}
	}
	return nil
}

func (h *Hub) callerGroupLocked(c Caller) *Group {
	for i := range h.state.Groups {
		g := &h.state.Groups[i]
		if g.WS == c.WS && g.Session == c.key() {
			return g
		}
	}
	return nil
}

// canOperateLocked is the one ownership predicate for page commands: the user
// drives every page in the workspace; an Agent, terminal or external session
// drives the pages in its own browser tab (group) and the pages the user
// explicitly handed to it (a quote or an element pick). A caller without a
// group owns nothing, so a user page or another Agent's page is never
// claimable through --tab, use or an already persisted current selection.
func (h *Hub) canOperateLocked(c Caller, t *Tab) bool {
	if c.User {
		return true
	}
	if g := h.callerGroupLocked(c); g != nil && t.Group == g.ID {
		return true
	}
	return t.grantedTo(c.Run)
}

// grantedTo reports whether the user handed this page to the Agent run.
func (t *Tab) grantedTo(run string) bool {
	if run == "" {
		return false
	}
	for _, granted := range t.GrantedRuns {
		if granted == run {
			return true
		}
	}
	return false
}

// foreignPageFault tells the Agent why it cannot use the page and what to do
// instead; the tab id may belong to another Agent, the user, or to no page of
// the caller at all.
func foreignPageFault() error {
	return faultFor("forbidden", "这个标签属于别的会话或用户，不能操作；请用 browser_open（argo-cli browser open）在你自己的浏览器 tab 里打开页面")
}

func (h *Hub) groupOwnerLocked(g *Group) string {
	if run, ok := strings.CutPrefix(g.Session, g.WS+"/run/"); ok {
		return "agent:" + run
	}
	if terminal, ok := strings.CutPrefix(g.Session, g.WS+"/terminal/"); ok {
		return "terminal:" + terminal
	}
	if session, ok := strings.CutPrefix(g.Session, g.WS+"/session/"); ok {
		return "session:" + session
	}
	return "user"
}

func (h *Hub) groupHasTabsLocked(id string) bool {
	for _, t := range h.state.Tabs {
		if t.Group == id {
			return true
		}
	}
	return false
}

func (h *Hub) groupsForWSLocked(ws string) []Group {
	out := []Group{}
	for _, g := range h.state.Groups {
		if g.WS == ws {
			out = append(out, g)
		}
	}
	return out
}

func (h *Hub) selectTabLocked(c Caller, t *Tab) {
	h.state.Current[c.key()] = t.ID
	if g := h.groupLocked(t.Group); g != nil {
		g.Current = t.ID
		if g.Session == c.key() && g.Terminal == "" {
			g.Terminal = c.Terminal
		}
	}
}

func (h *Hub) removeGroupLocked(id string) bool {
	for i, g := range h.state.Groups {
		if g.ID != id {
			continue
		}
		var pages []string
		for _, t := range h.state.Tabs {
			if t.Group == id {
				pages = append(pages, t.ID)
			}
		}
		for _, page := range pages {
			h.removeTabLocked(page)
		}
		delete(h.state.Current, g.Session)
		h.state.Groups = append(h.state.Groups[:i], h.state.Groups[i+1:]...)
		h.state.Revision++
		return true
	}
	return false
}

// These endpoints edit top-level browser metadata. Page navigation and Agent
// commands still require the native host and its live grant.
func (h *Hub) createGroup(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	h.mu.Lock()
	id, err := h.allocateTabLocked()
	g := Group{ID: "b" + strings.TrimPrefix(id, "t"), WS: ws}
	if err == nil {
		h.state.Groups = append(h.state.Groups, g)
		h.state.Revision++
		err = h.saveLocked()
	}
	h.mu.Unlock()
	if err != nil {
		writeFault(w, err)
		return
	}
	h.publishTabs(ws)
	h.broadcastCatalog()
	jsonResponse(w, http.StatusOK, g)
}

func (h *Hub) editGroup(w http.ResponseWriter, r *http.Request) {
	ws, ok := h.requestScope(w, r)
	if !ok {
		return
	}
	var p struct {
		Name string `json:"name"`
	}
	if r.Method == "PATCH" {
		if err := body(r, &p); err != nil {
			writeFault(w, err)
			return
		}
		if len(p.Name) > 4096 {
			writeFault(w, usage("标题过长"))
			return
		}
	}
	h.mu.Lock()
	g := h.groupLocked(r.PathValue("id"))
	if g == nil || g.WS != ws {
		h.mu.Unlock()
		writeFault(w, faultFor("tab_not_found", "找不到本 workspace 的浏览器 tab"))
		return
	}
	result := map[string]any{"ok": true}
	if r.Method == "DELETE" {
		// The native host may not have seen every member of this group yet.
		// Capture exactly the instances removed by this commit, under the same
		// lock as hello snapshots. A connection epoch alone is not tab identity.
		tabs := make([]map[string]string, 0)
		for _, tab := range h.state.Tabs {
			if tab.Group == g.ID {
				tabs = append(tabs, map[string]string{"id": tab.ID, "created": tab.Created})
			}
		}
		epoch := ""
		if h.host != nil {
			epoch = h.host.epoch
		}
		h.removeGroupLocked(g.ID)
		// Full post-commit membership distinguishes an already-deleted native
		// instance from one that moved to another group/workspace. The native
		// request snapshot supplies the identities that predate this DELETE.
		live := make([]map[string]string, 0, len(h.state.Tabs))
		for _, tab := range h.state.Tabs {
			live = append(live, map[string]string{"id": tab.ID, "created": tab.Created})
		}
		result["closure"] = map[string]any{"tabs": tabs, "live": live, "revision": h.state.Revision, "epoch": epoch}
	} else {
		g.Name = strings.TrimSpace(p.Name)
		h.state.Revision++
	}
	err := h.saveLocked()
	h.mu.Unlock()
	if err != nil {
		writeFault(w, err)
		return
	}
	h.publishTabs(ws)
	h.broadcastCatalog()
	jsonResponse(w, http.StatusOK, result)
}
