package browser

import (
	"context"
	"fmt"
	"time"
)

// AgentLabel is one waiting caller as the Mac prompt shows it.
type AgentLabel struct {
	Run   string `json:"run,omitempty"`
	Label string `json:"label"`
}

// grantRequest is one Mac authorization prompt (api.md 2026-11-02). Callers
// waiting for the same workspace share it; it ends when the native user
// grants that workspace (allowed), denies it, or the host goes away. The
// server never grants anything itself.
type grantRequest struct {
	id         string
	ws         string
	wsName     string
	host       *host
	agents     []AgentLabel
	keys       map[string]bool
	waiters    int
	sentAgents int
	done       chan struct{}
	err        error // nil: the workspace was granted
}

func (h *Hub) describe(c Caller) AgentLabel {
	label := ""
	if h.opts.Describe != nil {
		label = h.opts.Describe(c)
	}
	if label == "" {
		switch {
		case c.Run != "":
			label = "Agent " + c.Run
		case c.Terminal != "":
			label = "终端 " + c.Terminal
		default:
			label = "本地命令行"
		}
	}
	return AgentLabel{Run: c.Run, Label: truncateText(label, 300)}
}

// batchNeedsGrant: a batch of only tabs/use/downloads never asks the Mac.
func batchNeedsGrant(cmds []Params) bool {
	for _, c := range cmds {
		if c.Op != "tabs" && c.Op != "use" && c.Op != "downloads" {
			return true
		}
	}
	return false
}

// awaitGrant asks the user of the connected, ready Mac to allow this
// workspace when the current connection has not, and waits up to wait. Any
// other state (granted, no client, not ready, expired) returns at once as
// before. Allowing is the native user's ordinary grant for this connection.
func (h *Hub) awaitGrant(ctx context.Context, c Caller, wait time.Duration) error {
	label := h.describe(c)
	name := c.WS
	if h.opts.WorkspaceName != nil {
		if n := h.opts.WorkspaceName(c.WS); n != "" {
			name = n
		}
	}
	h.mu.Lock()
	if _, _, err := h.requireGrantLocked(c.WS); err == nil || faultCode(err) != "control_required" {
		h.mu.Unlock()
		return err
	}
	if ctx.Err() != nil {
		h.mu.Unlock()
		return fault(409, "cancelled", "等待浏览器授权时调用方已取消")
	}
	hs := h.host
	req := h.grantReqs[c.WS]
	if req == nil {
		h.reqSeq++
		req = &grantRequest{id: fmt.Sprintf("q%d", h.reqSeq), ws: c.WS, wsName: name, host: hs, keys: map[string]bool{}, done: make(chan struct{})}
		h.grantReqs[c.WS] = req
	}
	req.waiters++
	if !req.keys[c.key()] {
		req.keys[c.key()] = true
		req.agents = append(req.agents, label)
	}
	needSend := req.sentAgents < len(req.agents)
	h.mu.Unlock()
	if needSend {
		if err := h.sendGrantPrompt(ctx, hs, req); err != nil {
			h.leaveGrantRequest(req, "cancelled")
			if ctx.Err() != nil {
				return fault(409, "cancelled", "等待浏览器授权时调用方已取消")
			}
			return fault(503, "client_unavailable", "发送浏览器授权请求失败："+err.Error())
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-req.done:
		h.mu.Lock()
		req.waiters--
		err := req.err
		if err == nil {
			_, _, err = h.requireGrantLocked(c.WS)
		}
		h.mu.Unlock()
		return err
	case <-timer.C:
		h.leaveGrantRequest(req, "timeout")
		return fault(403, "control_required", fmt.Sprintf("等待 Mac 上的用户允许浏览器操作超时（%s）；请在 Argo 窗口里点「允许」后重试", waitText(wait)))
	case <-ctx.Done():
		h.leaveGrantRequest(req, "cancelled")
		return fault(409, "cancelled", "等待浏览器授权时调用方已取消")
	}
}

// sendGrantPrompt serializes grantRequest frames on hs.outMu so prompts are
// sent with the live merged agents list and never reopen an already-ended one.
// Lock order: hs.outMu -> h.mu.
func (h *Hub) sendGrantPrompt(ctx context.Context, hs *host, req *grantRequest) error {
	if err := hs.outMu.LockContext(ctx); err != nil {
		return err
	}
	defer hs.outMu.Unlock()

	h.mu.Lock()
	if h.host != hs || h.grantReqs[req.ws] != req || hs.granting.covers(req.ws) || req.sentAgents >= len(req.agents) {
		h.mu.Unlock()
		return nil
	}
	agents := append([]AgentLabel(nil), req.agents...)
	current := ""
	if hs.grant != nil {
		current = hs.grant.workspace
	}
	msg := map[string]any{
		"type":          "grantRequest",
		"epoch":         hs.epoch,
		"id":            req.id,
		"workspace":     req.ws,
		"workspaceName": req.wsName,
		"agents":        agents,
		"current":       current,
	}
	h.mu.Unlock()

	if err := hs.send(ctx, msg); err != nil {
		return err
	}

	h.mu.Lock()
	if len(agents) > req.sentAgents {
		req.sentAgents = len(agents)
	}
	h.mu.Unlock()
	return nil
}

// leaveGrantRequest: the last waiter gone closes the prompt on the Mac.
func (h *Hub) leaveGrantRequest(req *grantRequest, reason string) {
	h.mu.Lock()
	req.waiters--
	last := req.waiters <= 0 && h.grantReqs[req.ws] == req
	if last {
		delete(h.grantReqs, req.ws)
	}
	h.mu.Unlock()
	if last {
		h.cancelGrantPrompt(req, reason)
	}
}

func (h *Hub) cancelGrantPrompt(req *grantRequest, reason string) {
	hs := req.host
	if hs == nil {
		return
	}
	hs.outMu.Lock()
	defer hs.outMu.Unlock()
	h.mu.Lock()
	shouldSend := h.host == hs && req.sentAgents > 0
	h.mu.Unlock()
	if !shouldSend {
		return
	}
	_ = hs.send(context.Background(), map[string]any{"type": "grantRequestCancel", "epoch": hs.epoch, "id": req.id, "reason": reason})
}

// endGrantRequestsLocked ends every matching prompt with err (nil: allowed)
// and returns them; the caller holds h.mu.
func (h *Hub) endGrantRequestsLocked(match func(*grantRequest) bool, err error) []*grantRequest {
	var ended []*grantRequest
	for ws, req := range h.grantReqs {
		if match(req) {
			req.err = err
			close(req.done)
			delete(h.grantReqs, ws)
			ended = append(ended, req)
		}
	}
	return ended
}

// grantRequestResult: the native user denied or dismissed a prompt (allowing
// arrives as an ordinary grant message).
func (h *Hub) grantRequestResult(hs *host, m hostMessage) {
	id := stringID(m.ID)
	if id == "" || m.Allowed {
		return
	}
	reason := map[string]string{
		"denied": "Mac 上的用户拒绝了 Agent 操作这个 workspace 的网页",
		"sleep":  "Mac 已休眠，浏览器授权请求已取消",
		"lock":   "Mac 已锁屏，浏览器授权请求已取消",
		"quit":   "Argo 客户端已退出，浏览器授权请求已取消",
	}[m.Reason]
	if reason == "" {
		reason = "浏览器授权请求已在 Mac 上关闭"
	}
	h.mu.Lock()
	h.endGrantRequestsLocked(func(r *grantRequest) bool { return r.host == hs && r.id == id }, fault(403, "control_required", reason))
	h.mu.Unlock()
}

func waitText(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d 毫秒", d.Milliseconds())
	}
	return fmt.Sprintf("%d 秒", int(d.Round(time.Second).Seconds()))
}
