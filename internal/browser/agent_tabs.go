package browser

import (
	"log"
	"slices"
	"strings"
	"time"
)

// AgentTerminalClosed closes the tabs a run owned when its terminal is closed
// or its CLI exited and returned the terminal to a shell (OR-025). A ptyd
// restart is not an end: its Agents may still be alive.
//
// A tab the user took over becomes an ordinary user tab and survives: U154
// forbids losing the user's page state. Every other tab is removed from the
// catalog, which makes the Mac drop its WKWebView and releases the memory.
func (h *Hub) AgentTerminalClosed(ws, run string) {
	if ws == "" || run == "" {
		return
	}
	h.closeSession(ws, ws+"/run/"+run, "agent:"+run)
}

// sessionOwner derives the tab owner string corresponding to a session key.
// It returns "" for unknown/empty keys so closeSession never falls back to
// matching user-owned tabs.
func sessionOwner(ws, session string) string {
	if run, ok := strings.CutPrefix(session, ws+"/run/"); ok && run != "" {
		return "agent:" + run
	}
	if terminal, ok := strings.CutPrefix(session, ws+"/terminal/"); ok && terminal != "" {
		return "terminal:" + terminal
	}
	if s, ok := strings.CutPrefix(session, ws+"/session/"); ok && s != "" {
		return "session:" + s
	}
	return ""
}

// TerminalClosed also covers Agents started manually in a normal terminal.
// When ws is empty (an adopted external terminal with no fixed workspace), it
// closes matching groups, tabs, and Current entries across every workspace.
func (h *Hub) TerminalClosed(ws, terminal string) {
	if terminal == "" {
		return
	}
	type target struct{ ws, key string }
	var targets []target
	seen := map[target]bool{}
	add := func(w, key string) {
		if w == "" || key == "" {
			return
		}
		t := target{ws: w, key: key}
		if !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	h.mu.Lock()
	if ws != "" {
		add(ws, ws+"/terminal/"+terminal)
		for _, g := range h.state.Groups {
			if g.WS == ws && g.Terminal == terminal && g.Session != "" {
				add(ws, g.Session)
			}
		}
	} else {
		owner := "terminal:" + terminal
		suffix := "/terminal/" + terminal
		for _, g := range h.state.Groups {
			if g.WS == "" || g.Session == "" {
				continue
			}
			if g.Terminal == terminal || g.Session == g.WS+suffix {
				add(g.WS, g.Session)
			}
		}
		for _, t := range h.state.Tabs {
			if t.WS != "" && t.Owner == owner {
				add(t.WS, t.WS+suffix)
			}
		}
		var curKeys []string
		for key := range h.state.Current {
			if w, ok := strings.CutSuffix(key, suffix); ok && w != "" && !strings.Contains(w, "/") {
				curKeys = append(curKeys, key)
			}
		}
		slices.Sort(curKeys)
		for _, key := range curKeys {
			w, _ := strings.CutSuffix(key, suffix)
			add(w, key)
		}
	}
	h.mu.Unlock()
	for _, t := range targets {
		h.closeSession(t.ws, t.key, sessionOwner(t.ws, t.key))
	}
}

// sessionReapEvery is how often external callers' sessions are checked.
const sessionReapEvery = 20 * time.Second

// scheduleReap arms the next reapSessions. Only a hub that can tell a gone
// session (Options.SessionGone) has one.
func (h *Hub) scheduleReap() {
	if h.opts.SessionGone == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.stopReap = h.after(sessionReapEvery, func() {
		h.reapSessions()
		h.scheduleReap()
	})
}

// reapSessions closes the tabs of every external caller session whose process
// is gone: an external Agent has no terminal or run whose end could say so.
// The rules are closeSession's: a tab the user took over becomes theirs, every
// other tab and the group are removed.
func (h *Hub) reapSessions() {
	type session struct{ ws, key string }
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	var all []session
	seen := map[string]bool{}
	for _, g := range h.state.Groups {
		if key, ok := strings.CutPrefix(g.Session, g.WS+"/session/"); ok && !seen[g.Session] {
			seen[g.Session] = true
			all = append(all, session{g.WS, key})
		}
	}
	h.mu.Unlock()
	for _, s := range all {
		if h.opts.SessionGone(s.key) {
			h.closeSession(s.ws, s.ws+"/session/"+s.key, "session:"+s.key)
		}
	}
}

func (h *Hub) closeSession(ws, session, owner string) {
	h.mu.Lock()
	groupIDs := map[string]bool{}
	for _, g := range h.state.Groups {
		if g.WS == ws && g.Session == session {
			groupIDs[g.ID] = true
		}
	}
	var removed []string
	changed := false
	for i := range h.state.Tabs {
		t := &h.state.Tabs[i]
		ownerMatch := owner != "" && t.Owner == owner
		if t.WS != ws || (!ownerMatch && !groupIDs[t.Group]) {
			continue
		}
		if t.Takeover {
			t.Owner = "user"
			setTakeover(t, false)
			changed = true
			continue
		}
		removed = append(removed, t.ID)
	}
	for _, id := range removed {
		if h.removeTabLocked(id) {
			changed = true
		}
	}
	for i := len(h.state.Groups) - 1; i >= 0; i-- {
		g := &h.state.Groups[i]
		if !groupIDs[g.ID] {
			continue
		}
		kept := false
		for _, t := range h.state.Tabs {
			if t.Group == g.ID {
				kept = true
				break
			}
		}
		if kept {
			g.Session, g.Terminal = "", ""
		} else {
			h.state.Groups = append(h.state.Groups[:i], h.state.Groups[i+1:]...)
		}
		changed = true
	}
	var revokedTabs []Tab
	run, hasRun := strings.CutPrefix(session, ws+"/run/")
	if hasRun && run != "" {
		for i := range h.state.Tabs {
			t := &h.state.Tabs[i]
			if t.WS != ws {
				continue
			}
			if len(h.revokeGrantsLocked(t, run)) > 0 {
				revokedTabs = append(revokedTabs, *t)
				changed = true
			}
		}
	}
	// The run's "current tab" no longer names anything of its own or granted to it.
	if _, ok := h.state.Current[session]; ok {
		delete(h.state.Current, session)
		changed = true
	}
	var err error
	if changed {
		h.state.Revision++
		err = h.saveLocked()
		if err == nil {
			for i := range revokedTabs {
				h.queueCatalogAuditLocked(Caller{WS: ws, Run: run}, &revokedTabs[i], "revoke")
			}
		}
	}
	h.mu.Unlock()
	if err != nil {
		log.Printf("浏览器标签清理失败（%s）：%v", session, err)
	}
	if !changed || err != nil {
		return
	}
	h.publishTabs(ws)
	h.broadcastCatalog()
}
