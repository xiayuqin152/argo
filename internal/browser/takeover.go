package browser

// setTakeover is the only place Tab.Takeover changes. A tab that is handed
// back no longer has an Agent waiting for it.
func setTakeover(t *Tab, on bool) {
	t.Takeover = on
	if !on {
		t.AgentWaiting = false
	}
}

// handleTakeoverIdle records the host's report that the user has given a tab
// they took over no input for 5 minutes, or has used it again (UD-04). It is
// connection state: a new host reports again.
func (h *Hub) handleTakeoverIdle(hs *host, m hostMessage) {
	id := messageTabID(m.Tab)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.host != hs || !hs.ready {
		return
	}
	if t := h.findLocked(id); t == nil || !t.Takeover || !m.Idle {
		delete(hs.idle, id)
		return
	}
	hs.idle[id] = true
}

// releaseIdleTakeover hands a tab back to the Agent that asks for it when the
// host has reported it idle. The catalog goes out before the caller's command
// on the same socket, so the host has applied the release when it runs it.
// A tab another write already took back is free (UD04-4).
func (h *Hub) releaseIdleTakeover(ws, tab string) bool {
	h.mu.Lock()
	hs, _, err := h.requireGrantLocked(ws)
	t := h.findLocked(tab)
	if err != nil || t == nil || t.WS != ws || h.asks[tab] {
		h.mu.Unlock()
		return false
	}
	if !t.Takeover {
		h.mu.Unlock()
		return true
	}
	if !hs.idle[tab] {
		h.mu.Unlock()
		return false
	}
	setTakeover(t, false)
	delete(hs.idle, tab)
	if err := h.saveLocked(); err != nil {
		setTakeover(t, true)
		h.mu.Unlock()
		h.publishEvent(ws, map[string]any{"type": "notice", "tab": tab, "code": "persistence_failed", "message": err.Error()})
		return false
	}
	h.auditTakeoverLocked(hs, t, false)
	h.mu.Unlock()
	h.flushAudit()
	h.publishEvent(ws, map[string]any{"type": "takeover", "tab": tab, "active": false})
	h.publishTabs(ws)
	h.broadcastCatalog()
	return true
}

// markAgentWaiting records that an Agent write was refused on a tab the user
// still holds, so the tab header can say so and offer the hand-back.
func (h *Hub) markAgentWaiting(ws, tab string) {
	h.mu.Lock()
	t := h.findLocked(tab)
	if t == nil || t.WS != ws || !t.Takeover || t.AgentWaiting {
		h.mu.Unlock()
		return
	}
	// Like takeover, this is live state: loadCatalog clears it, so it is not
	// written on its own.
	t.AgentWaiting = true
	h.mu.Unlock()
	h.publishTabs(ws)
	h.broadcastCatalog()
}
