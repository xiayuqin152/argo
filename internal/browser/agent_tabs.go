package browser

import (
	"log"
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

// TerminalClosed also covers Agents started manually in a normal terminal.
func (h *Hub) TerminalClosed(ws, terminal string) {
	if ws == "" || terminal == "" {
		return
	}
	h.mu.Lock()
	keys := []string{ws + "/terminal/" + terminal}
	for _, g := range h.state.Groups {
		if g.WS == ws && g.Terminal == terminal && g.Session != "" && g.Session != keys[0] {
			keys = append(keys, g.Session)
		}
	}
	h.mu.Unlock()
	for _, key := range keys {
		h.closeSession(ws, key, "terminal:"+terminal)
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
		if t.WS != ws || (t.Owner != owner && !groupIDs[t.Group]) {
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
	// The run's "current tab" no longer names anything of its own.
	var err error
	if changed {
		delete(h.state.Current, session)
		h.state.Revision++
		err = h.saveLocked()
	}
	h.mu.Unlock()
	if err != nil {
		log.Printf("浏览器标签清理失败（%s）：%v", session, err)
	}
	if !changed {
		return
	}
	h.publishTabs(ws)
	h.broadcastCatalog()
}
