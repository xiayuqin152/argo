package browser

import "context"

// A broker-rejected write never reaches BrowserAutomation. Notify the native
// memory book using only its command name/ref, never the attempted value.
func (h *Hub) historyRejected(c Caller, tab, op string, args map[string]any, reason string) {
	if c.User {
		return
	}
	h.mu.Lock()
	hs, token, err := h.requireGrantLocked(c.WS)
	h.mu.Unlock()
	if err != nil {
		return
	}
	ref, _ := args["ref"].(string)
	// A slow host must not delay the caller's immediate rejection.
	go func() {
		_ = hs.send(context.Background(), map[string]any{"type": "historyRejected", "epoch": hs.epoch, "token": token, "ws": c.WS, "tab": tab, "op": op, "ref": ref, "error": reason})
	}()
}
