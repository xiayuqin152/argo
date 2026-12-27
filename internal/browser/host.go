package browser

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type grant struct {
	token     string
	workspace string // AllWorkspaces for the global grant (D66 修订)
	expiresAt time.Time
}

// AllWorkspaces is the workspace of a grant that covers every workspace of
// this loomd: the Mac user allowed Agents on all hosts once (D66 修订). It is
// still a live, heartbeat-bound grant of one host connection.
const AllWorkspaces = "*"

func (g *grant) covers(ws string) bool {
	return g != nil && (g.workspace == AllWorkspaces || g.workspace == ws)
}

type pendingCall struct {
	id         int64
	epoch      string
	tab, op    string
	token      string
	ch         chan hostReply
	caller     Caller
	cancel     context.CancelCauseFunc
	agentWrite bool
	// phase tracks how far the command got on the wire (timeoutPhase* values)
	// so a deadline diagnostic reports the state at the moment the caller leaves.
	phase *atomic.Int32
}

func (h *Hub) checkCallPageLocked(p *pendingCall) error {
	if p.op == "open" {
		return nil // The reserved tab joins the catalog after the reply.
	}
	t, err := h.commandPageLocked(p.caller, p.tab, p.op)
	if err != nil {
		return err
	}
	if p.agentWrite && (t.Takeover || h.asks[p.tab]) {
		return faultFor("takeover", takeoverMessage(p.tab, p.op))
	}
	return nil
}

// Only committed page changes and ask-user reservations affect pending work.
func (h *Hub) cancelInvalidCallsLocked() {
	if h.host == nil {
		return
	}
	for id, p := range h.host.pending {
		if err := h.checkCallPageLocked(p); err != nil {
			delete(h.host.pending, id)
			p.cancel(err)
		}
	}
}

// hostMutex is a zero-value outbound lock. Callers can leave the queue before
// a shared socket write starts, without a waiter goroutine or polling.
type hostMutex struct {
	once sync.Once
	gate chan struct{}
}

func (m *hostMutex) Lock() { _ = m.LockContext(context.Background()) }

func (m *hostMutex) LockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.once.Do(func() { m.gate = make(chan struct{}, 1) })
	select {
	case m.gate <- struct{}{}:
		// Cancellation and release can become ready together. Do not let the
		// select's choice dispatch a request whose caller has already left.
		if err := ctx.Err(); err != nil {
			m.Unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *hostMutex) Unlock() { <-m.gate }

type host struct {
	conn         *websocket.Conn
	wmu          hostMutex
	outMu        hostMutex
	sentRevision uint64
	epoch        string
	ready        bool
	readyOnce    bool
	revision     uint64
	grant        *grant
	granting     *grant // incoming approval waiting for the outbound queue (under Hub.mu)
	grantSeq     uint64
	expiry       func()
	pending      map[int64]*pendingCall
	done         chan struct{}
	replaced     bool
	reason       string
	readyStop    func()
	seq          map[string]uint64
	// idle: taken-over tabs this host reported without user input for 5
	// minutes (UD-04).
	idle map[string]bool
	// claims: the shell puts the `claim` token of a `ui url` open on its adopt
	// message (its ready message said so); one that does not is matched by URL.
	claims         bool
	hostID         string
	auditSeq       uint64
	catalogAudit   []catalogAudit
	auditDownloads []auditDownload
}

type hostReply struct {
	OK          bool
	Code, Error string
	result      hostResult
}

type hostResult struct {
	raw json.RawMessage
	obj map[string]any
}

type hostMessage struct {
	Type            string          `json:"type"`
	Protocol        int             `json:"protocol,omitempty"`
	Epoch           string          `json:"epoch,omitempty"`
	HostID          string          `json:"hostID,omitempty"`
	Revision        uint64          `json:"revision,omitempty"`
	Catalog         map[string]any  `json:"catalog,omitempty"`
	Token           string          `json:"token,omitempty"`
	Workspace       string          `json:"workspace,omitempty"`
	WS              string          `json:"ws,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	ID              json.RawMessage `json:"id,omitempty"`
	OK              bool            `json:"ok,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           string          `json:"error,omitempty"`
	Code            string          `json:"code,omitempty"`
	Tab             any             `json:"tab,omitempty"`
	Op              string          `json:"op,omitempty"`
	Args            map[string]any  `json:"args,omitempty"`
	TabMeta         *Tab            `json:"tabMeta,omitempty"`
	Caller          map[string]any  `json:"caller,omitempty"`
	CatalogRevision uint64          `json:"catalogRevision,omitempty"`
	DeadlineMS      int64           `json:"deadlineMs,omitempty"`
	Seq             uint64          `json:"seq,omitempty"`
	Fields          map[string]any  `json:"fields,omitempty"`
	RequestID       string          `json:"requestId,omitempty"`
	Provisional     string          `json:"provisional,omitempty"`
	Opener          string          `json:"opener,omitempty"`
	Group           string          `json:"group,omitempty"`
	Claim           string          `json:"claim,omitempty"`
	Claims          bool            `json:"claims,omitempty"`
	URL             string          `json:"url,omitempty"`
	User            bool            `json:"user,omitempty"`
	Action          string          `json:"action,omitempty"`
	Title           string          `json:"title,omitempty"`
	Name            string          `json:"name,omitempty"`
	Active          bool            `json:"active,omitempty"`
	Tabs            []string        `json:"tabs,omitempty"`
	Kind            string          `json:"kind,omitempty"`
	Message         string          `json:"message,omitempty"`
	Default         string          `json:"defaultPrompt,omitempty"`
	AutoHandled     bool            `json:"autoHandled,omitempty"`
	Accepted        bool            `json:"accepted,omitempty"`
	State           string          `json:"state,omitempty"`
	Received        int64           `json:"receivedBytes,omitempty"`
	Total           int64           `json:"totalBytes,omitempty"`
	Allowed         bool            `json:"allowed,omitempty"`
	Agent           bool            `json:"agent,omitempty"`
	Idle            bool            `json:"idle,omitempty"`
}

func (hs *host) send(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := hs.wmu.LockContext(ctx); err != nil {
		return err
	}
	defer hs.wmu.Unlock()
	// The connection is shared by every caller of this workspace. A caller
	// that gives up is told through the protocol (cancel frames), not by
	// cancelling the write: coder/websocket closes the whole connection when
	// a Write context ends, which would drop every other Agent's browser.
	wc, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return hs.conn.Write(wc, websocket.MessageText, b)
}

func (h *Hub) validHostRequest(r *http.Request) bool {
	if r.URL.Query().Get("t") != "" {
		return false
	}
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	token := h.opts.hostToken()
	v = strings.TrimSpace(v)
	if token == "" || subtle.ConstantTimeCompare([]byte(v), []byte(token)) != 1 {
		return false
	}
	origin := r.Header.Get("Origin")
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Host, r.Host) {
		return false
	}
	return true
}

func (h *Hub) serveHost(w http.ResponseWriter, r *http.Request) {
	if !h.validHostRequest(r) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "浏览器宿主连接需要 Bearer token 和同源 Origin"})
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxMessage)
	hs := &host{conn: conn, epoch: "e_" + opaque(), pending: map[int64]*pendingCall{}, done: make(chan struct{}), reason: "denied", seq: map[string]uint64{}, idle: map[string]bool{}}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		conn.Close(websocket.StatusGoingAway, "argo stopping")
		return
	}
	old := h.host
	dlDirty := false
	if old != nil {
		old.replaced = true
		dlDirty = h.detachLocked(old, "replaced", "client_unavailable")
	}
	h.host = hs
	hello := h.helloLocked(hs)
	h.mu.Unlock()
	if dlDirty {
		h.flushDownloads()
	}
	if old != nil {
		h.flushAudit()
		go func(prev *host) {
			_ = prev.send(context.Background(), map[string]string{"type": "replaced", "reason": "replaced"})
			prev.conn.Close(4000, "replaced")
		}(old)
	}
	if err := hs.send(context.Background(), hello); err != nil {
		h.detachHost(hs, "send_hello")
		_ = conn.Close(websocket.StatusGoingAway, "hello failed")
		return
	}
	hs.outMu.Lock()
	hs.sentRevision = hello["revision"].(uint64)
	hs.outMu.Unlock()
	h.mu.Lock()
	if h.host == hs && !hs.ready {
		hs.readyStop = h.after(10*time.Second, func() { h.readyTimeout(hs) })
	}
	h.mu.Unlock()
	go h.pingHost(ctx, hs)
	h.publishHost()

	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var m hostMessage
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		h.handleHost(hs, m)
	}
	h.detachHost(hs, "disconnect")
	conn.Close(websocket.StatusNormalClosure, "")
}

func (h *Hub) helloLocked(hs *host) map[string]any {
	return map[string]any{
		"type":      "hello",
		"protocol":  1,
		"connected": true,
		"epoch":     hs.epoch,
		"revision":  h.state.Revision,
		"catalog":   h.catalogLocked(),
		"limits": map[string]int{
			"messageBytes":    maxMessage,
			"screenshotBytes": 8 << 20,
			"pdfBytes":        8 << 20,
		},
		// grantScopes: this loomd takes the global grant (workspace "*").
		"grantScopes": []string{"workspace", "all"},
		"deadlines": map[string]int64{
			"readyMs":     10000,
			"heartbeatMs": 5000,
			"grantTtlMs":  15000,
			"commandMs":   30000,
			"captureMs":   120000,
			"maxMs":       600000,
		},
	}
}

func (h *Hub) catalogLocked() map[string]any {
	tabs := make([]Tab, 0, len(h.state.Tabs))
	for _, t := range h.state.Tabs {
		// Page grants are server-side authority for Agents; the Mac never
		// decides them and must not receive or keep a copy.
		t.GrantedRuns = nil
		tabs = append(tabs, t)
	}
	active := map[string]string{}
	seen := map[string]bool{}
	for k, v := range h.state.Active {
		active[k] = v
		seen[k] = true
	}
	current := map[string]string{}
	for k, v := range h.state.Current {
		current[k] = v
		if i := strings.IndexByte(k, '/'); i > 0 {
			seen[k[:i]] = true
		}
	}
	for _, t := range tabs {
		seen[t.WS] = true
	}
	groups := append([]Group{}, h.state.Groups...)
	for _, g := range groups {
		seen[g.WS] = true
	}
	workspaces := make([]string, 0, len(seen))
	for ws := range seen {
		workspaces = append(workspaces, ws)
	}
	sort.Strings(workspaces)
	return map[string]any{"revision": h.state.Revision, "workspaces": workspaces, "tabs": tabs, "groups": groups, "active": active, "current": current, "warning": h.warning}
}

func (h *Hub) sendCatalog(hs *host) {
	hs.outMu.Lock()
	defer hs.outMu.Unlock()
	h.mu.Lock()
	if h.host != hs {
		h.mu.Unlock()
		return
	}
	rev := h.state.Revision
	msg := map[string]any{"type": "catalog", "epoch": hs.epoch, "revision": rev, "catalog": h.catalogLocked()}
	h.mu.Unlock()
	if err := hs.send(context.Background(), msg); err == nil {
		hs.sentRevision = rev
	}
}

// broadcastCatalog sends the full server catalog after every structural commit.
// Native applies this before subsequent commands; a missing/stale revision is
// recoverable with resync and does not clear readiness.
func (h *Hub) broadcastCatalog() {
	h.mu.Lock()
	hs := h.host
	if hs == nil || !hs.ready {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	hs.outMu.Lock()
	defer hs.outMu.Unlock()
	h.mu.Lock()
	if h.host != hs || !hs.ready {
		h.mu.Unlock()
		return
	}
	rev := h.state.Revision
	msg := map[string]any{"type": "catalog", "epoch": hs.epoch, "revision": rev, "catalog": h.catalogLocked()}
	h.mu.Unlock()
	if err := hs.send(context.Background(), msg); err == nil {
		hs.sentRevision = rev
	}
}

func (h *Hub) detachHost(hs *host, reason string) {
	h.mu.Lock()
	current := h.host == hs
	dlDirty := false
	if current {
		dlDirty = h.detachLocked(hs, reason, "client_unavailable")
		h.host = nil
	}
	h.mu.Unlock()
	if dlDirty {
		h.flushDownloads()
	}
	if current {
		h.flushAudit()
		h.publishHost()
	}
}

func (h *Hub) sendGrantState(hs *host, seq uint64, msg map[string]any) {
	hs.outMu.Lock()
	defer hs.outMu.Unlock()
	_ = h.writeGrantState(hs, seq, msg)
}

// writeGrantState requires hs.outMu, which also orders command writes.
func (h *Hub) writeGrantState(hs *host, seq uint64, msg map[string]any) error {
	h.mu.Lock()
	current := h.host == hs && hs.grantSeq == seq
	h.mu.Unlock()
	if !current {
		return nil
	}
	return hs.send(context.Background(), msg)
}

// detachLocked clears the host grant and fails every owned request. The caller
// holds h.mu; it does not send on the dead socket. Returns true if downloads.json
// needs flushing outside h.mu.
func (h *Hub) detachLocked(hs *host, reason, code string) bool {
	dlDirty := h.grantEndingLocked(hs)
	hs.grantSeq++
	if hs.grant != nil {
		hs.grant = nil
		if hs.expiry != nil {
			hs.expiry()
			hs.expiry = nil
		}
	}
	if hs.readyStop != nil {
		hs.readyStop()
		hs.readyStop = nil
	}
	failPendingLocked(hs, code, "本地浏览器连接已结束："+reason)
	h.endGrantRequestsLocked(func(r *grantRequest) bool { return r.host == hs },
		fault(503, "client_unavailable", "本地浏览器连接已结束，浏览器授权请求已取消"))
	hs.reason = reason
	hs.ready = false
	select {
	case <-hs.done:
	default:
		close(hs.done)
	}
	return dlDirty
}

func failPendingLocked(hs *host, code, msg string) {
	for id, p := range hs.pending {
		delete(hs.pending, id)
		p.cancel(faultFor(code, msg))
	}
}

func (h *Hub) readyTimeout(hs *host) {
	h.mu.Lock()
	if h.host != hs || hs.ready {
		h.mu.Unlock()
		return
	}
	dlDirty := h.detachLocked(hs, "ready_timeout", "host_not_ready")
	h.host = nil
	h.mu.Unlock()
	if dlDirty {
		h.flushDownloads()
	}
	h.flushAudit()
	h.publishHost()
	_ = hs.conn.Close(websocket.StatusPolicyViolation, "ready timeout")
}

func (h *Hub) pingHost(ctx context.Context, hs *host) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hs.done:
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := hs.conn.Ping(pctx)
			cancel()
			if err != nil {
				_ = hs.conn.Close(websocket.StatusGoingAway, "ping timeout")
				return
			}
		}
	}
}

func (h *Hub) handleHost(hs *host, m hostMessage) {
	if m.Type == "" || m.Epoch != hs.epoch {
		return
	}
	switch m.Type {
	case "ready":
		h.mu.Lock()
		if h.host != hs {
			h.mu.Unlock()
			return
		}
		if hs.hostID == "" && auditHostID.MatchString(m.HostID) {
			hs.hostID = m.HostID
		}
		hs.revision = m.Revision
		hs.claims = m.Claims
		if hs.readyOnce {
			// After the initial handshake, catalog revisions keep the host ready;
			// an odd stale ready only triggers a resync.
			hs.ready = true
		} else {
			hs.ready = m.Revision == h.state.Revision
			if hs.ready {
				hs.readyOnce = true
			}
		}
		if hs.ready && hs.readyStop != nil {
			hs.readyStop()
			hs.readyStop = nil
		}
		needCatalog := m.Revision != h.state.Revision
		h.mu.Unlock()
		if needCatalog {
			h.sendCatalog(hs)
		}
		h.publishHost()
	case "resync":
		h.sendCatalog(hs)
	case "catalogApplied":
		h.handleCatalogApplied(hs, m)
	case "grant":
		if !grantTokenOK(m.Token) || !validWorkspaceID(m.Workspace) {
			h.mu.Lock()
			seq := hs.grantSeq
			currentHost := h.host == hs
			hasGrant := hs.grant != nil
			h.mu.Unlock()
			if !currentHost {
				return
			}
			tok := grantTokenValue(m.Token)
			if tok == nil && hasGrant {
				return
			}
			h.sendGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": tok, "workspace": "", "expiresAt": nil, "reason": "usage"})
			return
		}
		if m.Workspace != AllWorkspaces && (h.opts.Workspace == nil || h.opts.Workspace(m.Workspace) != nil) {
			h.mu.Lock()
			seq := hs.grantSeq
			currentHost := h.host == hs
			h.mu.Unlock()
			if currentHost {
				h.sendGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": grantTokenValue(m.Token), "workspace": "", "expiresAt": nil, "reason": "workspace_not_found"})
			}
			return
		}
		// Suppress unsent prompts as soon as the host answers, including
		// senders ahead of us in the outbound queue. The host has one reader.
		g := &grant{token: m.Token, workspace: m.Workspace}
		h.mu.Lock()
		hs.granting = g
		h.mu.Unlock()

		// Make the grant visible to commands only once we own the write order.
		hs.outMu.Lock()
		h.mu.Lock()
		hs.granting = nil
		if h.host != hs || !hs.ready {
			seq := hs.grantSeq
			currentHost := h.host == hs
			h.mu.Unlock()
			if currentHost {
				_ = h.writeGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": grantTokenValue(m.Token), "workspace": "", "expiresAt": nil, "reason": "host_not_ready"})
			}
			hs.outMu.Unlock()
			return
		}
		dlDirty := false
		if hs.grant != nil {
			if hs.grant.workspace != m.Workspace {
				dlDirty = h.grantEndingLocked(hs)
			}
			failPendingLocked(hs, "control_revoked", "浏览器操作授权已切换")
			if hs.expiry != nil {
				hs.expiry()
			}
		}
		expires := h.now().Add(grantTTL)
		g.expiresAt = expires
		hs.grant = g
		hs.grantSeq++
		seq := hs.grantSeq
		h.auditLocked(hs, Caller{WS: m.Workspace}, "", "grant", "")
		hs.reason = ""
		token := m.Token
		hs.expiry = h.after(grantTTL, func() { h.expireGrant(hs, token) })
		h.mu.Unlock()
		if dlDirty {
			h.flushDownloads()
		}
		h.flushAudit()
		if err := h.writeGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": true, "token": m.Token, "workspace": m.Workspace, "expiresAt": expires.UTC().Format(time.RFC3339Nano), "reason": ""}); err != nil {
			h.detachHost(hs, "disconnect")
			hs.outMu.Unlock()
			_ = hs.conn.CloseNow()
			return
		}
		// Keep the prompts owned by this connection until the grant is on the wire.
		h.mu.Lock()
		var grantErr error
		if hs.grant != g {
			grantErr = fault(409, "control_revoked", "浏览器操作授权已撤销或过期")
		}
		allowed := h.endGrantRequestsLocked(func(r *grantRequest) bool { return r.host == hs && g.covers(r.ws) }, grantErr)
		h.mu.Unlock()
		hs.outMu.Unlock()
		for _, r := range allowed {
			h.cancelGrantPrompt(r, "granted")
		}
		h.publishHost()
	case "heartbeat":
		h.mu.Lock()
		if h.host != hs || hs.grant == nil || hs.grant.token != m.Token || hs.grant.workspace != m.Workspace {
			seq := hs.grantSeq
			currentHost := h.host == hs
			hasGrant := hs.grant != nil
			h.mu.Unlock()
			if !currentHost {
				return
			}
			tok := grantTokenValue(m.Token)
			if tok == nil && hasGrant {
				return
			}
			h.sendGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": tok, "workspace": "", "expiresAt": nil, "reason": "expired"})
			return
		}
		if !h.now().Before(hs.grant.expiresAt) {
			endedToken := hs.grant.token
			dlDirty := h.grantEndingLocked(hs)
			clearGrantLocked(hs, "control_revoked")
			hs.grantSeq++
			seq := hs.grantSeq
			hs.reason = "expired"
			h.mu.Unlock()
			if dlDirty {
				h.flushDownloads()
			}
			h.flushAudit()
			h.sendGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": endedToken, "workspace": "", "expiresAt": nil, "reason": "expired"})
			h.publishHost()
			return
		}
		expires := h.now().Add(grantTTL)
		hs.grant.expiresAt = expires
		token := m.Token
		if hs.expiry != nil {
			hs.expiry()
		}
		hs.expiry = h.after(grantTTL, func() { h.expireGrant(hs, token) })
		h.mu.Unlock()
		_ = hs.send(context.Background(), map[string]any{"type": "heartbeatAck", "epoch": hs.epoch, "token": m.Token, "expiresAt": expires.UTC().Format(time.RFC3339Nano)})
	case "revoke":
		h.mu.Lock()
		if h.host != hs || hs.grant == nil || hs.grant.token != m.Token {
			h.mu.Unlock()
			return
		}
		endedToken := hs.grant.token
		dlDirty := h.grantEndingLocked(hs)
		clearGrantLocked(hs, "control_revoked")
		hs.grantSeq++
		seq := hs.grantSeq
		hs.reason = m.Reason
		h.mu.Unlock()
		if dlDirty {
			h.flushDownloads()
		}
		h.flushAudit()
		h.sendGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": endedToken, "workspace": "", "expiresAt": nil, "reason": m.Reason})
		h.publishHost()
	case "state":
		h.handleState(hs, m)
	case "closed":
		h.handleClosed(hs, m)
	case "adopt":
		h.handleAdopt(hs, m)
	case "ui":
		h.handleUI(hs, m)
	case "dialog", "dialogClosed", "download", "notice":
		h.handleEvent(hs, m)
	case "grantRequestResult":
		h.grantRequestResult(hs, m)
	case "reply":
		h.handleReply(hs, m)
	case "takeoverIdle":
		h.handleTakeoverIdle(hs, m)
	}
}

func (h *Hub) expireGrant(hs *host, token string) {
	h.mu.Lock()
	if h.host != hs || hs.grant == nil || hs.grant.token != token {
		h.mu.Unlock()
		return
	}
	remaining := hs.grant.expiresAt.Sub(h.now())
	if remaining > 0 {
		hs.expiry = h.after(remaining, func() { h.expireGrant(hs, token) })
		h.mu.Unlock()
		return
	}
	endedToken := hs.grant.token
	dlDirty := h.grantEndingLocked(hs)
	clearGrantLocked(hs, "control_revoked")
	hs.grantSeq++
	seq := hs.grantSeq
	hs.reason = "expired"
	h.mu.Unlock()
	if dlDirty {
		h.flushDownloads()
	}
	h.flushAudit()
	h.sendGrantState(hs, seq, map[string]any{"type": "grantState", "epoch": hs.epoch, "active": false, "token": endedToken, "workspace": "", "expiresAt": nil, "reason": "expired"})
	h.publishHost()
}

func clearGrantLocked(hs *host, code string) {
	hs.grant = nil
	if hs.expiry != nil {
		hs.expiry()
		hs.expiry = nil
	}
	failPendingLocked(hs, code, "浏览器操作授权已撤销")
}

func (h *Hub) handleState(hs *host, m hostMessage) {
	id := messageTabID(m.Tab)
	h.mu.Lock()
	if h.host != hs || !hs.ready {
		h.mu.Unlock()
		return
	}
	t := h.findLocked(id)
	if t == nil {
		h.mu.Unlock()
		return
	}
	if m.Seq <= hs.seq[id] {
		h.mu.Unlock()
		return
	}
	oldURL := t.URL
	oldTitle := t.Title
	oldLoading := t.Loading
	oldBack := t.CanGoBack
	oldForward := t.CanGoForward
	oldTakeover := t.Takeover
	oldWaiting := t.AgentWaiting
	if v, ok := m.Fields["url"].(string); ok && len(v) <= 8192 && (strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || v == "about:blank") {
		t.URL = v
	}
	if v, ok := m.Fields["title"].(string); ok {
		t.Title = truncateText(v, 4096)
	}
	if v, ok := m.Fields["loading"].(bool); ok {
		t.Loading = v
	}
	if v, ok := m.Fields["canGoBack"].(bool); ok {
		t.CanGoBack = v
	}
	if v, ok := m.Fields["canGoForward"].(bool); ok {
		t.CanGoForward = v
	}
	if v, ok := m.Fields["takeover"].(bool); ok {
		setTakeover(t, v)
	}
	ws := t.WS
	takeover := t.Takeover
	changedTakeover := oldTakeover != takeover
	urlOrTitleChanged := t.URL != oldURL || t.Title != oldTitle
	anyChanged := changedTakeover || urlOrTitleChanged || t.Loading != oldLoading || t.CanGoBack != oldBack || t.CanGoForward != oldForward || t.AgentWaiting != oldWaiting
	if changedTakeover {
		if err := h.saveLocked(); err != nil {
			h.mu.Unlock()
			h.publishEvent(ws, map[string]any{"type": "notice", "tab": id, "code": "persistence_failed", "message": err.Error()})
			h.broadcastCatalog()
			return
		}
	} else if urlOrTitleChanged {
		h.markStateDirtyLocked()
	}
	hs.seq[id] = m.Seq
	if changedTakeover {
		delete(hs.idle, id)
		h.auditTakeoverLocked(hs, t, takeover)
	}
	h.mu.Unlock()
	if changedTakeover {
		h.flushAudit()
		h.publishEvent(ws, map[string]any{"type": "takeover", "tab": id, "active": takeover})
	}
	if anyChanged {
		h.publishTabs(ws)
	}
}

func (h *Hub) handleClosed(hs *host, m hostMessage) {
	id := messageTabID(m.Tab)
	h.mu.Lock()
	if h.host != hs {
		h.mu.Unlock()
		return
	}
	if !hs.ready {
		h.mu.Unlock()
		_ = hs.send(context.Background(), map[string]any{"type": "closedAck", "epoch": hs.epoch, "tab": id, "ok": false, "code": "client_unavailable", "error": "本地浏览器尚未就绪", "revision": 0})
		return
	}
	if m.Reason != "user_close" && m.Reason != "web_close" {
		h.mu.Unlock()
		_ = hs.send(context.Background(), map[string]any{"type": "closedAck", "epoch": hs.epoch, "tab": id, "ok": false, "code": "usage", "error": "closed 只接受 user_close/web_close", "revision": 0})
		return
	}
	t := h.findLocked(id)
	if t == nil {
		rev := h.state.Revision
		h.mu.Unlock()
		// Duplicate successful close is idempotent; a window/other reason is
		// rejected above and never reaches this path.
		_ = hs.send(context.Background(), map[string]any{"type": "closedAck", "epoch": hs.epoch, "tab": id, "ok": true, "revision": rev})
		return
	}
	ws := t.WS
	removed := h.removeTabLocked(id)
	err := h.saveLocked()
	rev := h.state.Revision
	h.mu.Unlock()
	if !removed {
		_ = hs.send(context.Background(), map[string]any{"type": "closedAck", "epoch": hs.epoch, "tab": id, "ok": true, "revision": rev})
		return
	}
	if err != nil {
		_ = hs.send(context.Background(), map[string]any{"type": "closedAck", "epoch": hs.epoch, "tab": id, "ok": false, "code": "failed", "error": err.Error(), "revision": rev})
		h.publishTabs(ws)
		h.broadcastCatalog()
		return
	}
	_ = hs.send(context.Background(), map[string]any{"type": "closedAck", "epoch": hs.epoch, "tab": id, "ok": true, "revision": rev})
	h.publishTabs(ws)
	h.broadcastCatalog()
}

func (h *Hub) handleAdopt(hs *host, m hostMessage) {
	reply := func(v map[string]any) { _ = hs.send(context.Background(), v) }
	if m.RequestID == "" || len(m.RequestID) > 128 || m.Provisional == "" || len(m.Provisional) > 128 {
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "usage", "error": "adopt 需要 requestId/provisional"})
		return
	}
	if err := CheckURL(m.URL); err != nil {
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "usage", "error": err.Error()})
		return
	}
	ws := m.WS
	owner := "user"
	contextValue := ""
	group := m.Group
	if m.Opener != "" {
		h.mu.Lock()
		opener := h.findLocked(m.Opener)
		if opener == nil {
			h.mu.Unlock()
			reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "tab_not_found", "error": "opener 不存在"})
			return
		}
		ws, owner, contextValue = opener.WS, opener.Owner, opener.Context
		group = opener.Group
		h.mu.Unlock()
	} else if !m.User || ws == "" {
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "usage", "error": "没有 opener 的新标签必须是 native user tab"})
		return
	}
	if err := h.scope(ws); err != nil {
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "workspace_not_found", "error": err.Error()})
		return
	}
	h.mu.Lock()
	if h.host != hs || !hs.ready {
		h.mu.Unlock()
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "client_unavailable", "error": "本地浏览器尚未就绪"})
		return
	}
	// A tab the user's Argo opens for an Agent's `ui url` link belongs to that
	// Agent (ExpectURL): without this it was always the user's, which an Agent
	// can neither close nor have cleaned up with its terminal.
	var claim *urlClaim
	if m.Opener == "" {
		claim = h.takeClaimLocked(ws, m.URL, m.Claim, !hs.claims)
		if claim != nil && claim.caller.WS == "" {
			// The caller's workspace was unknown when it asked: the page it
			// got is in this one, and its group key must say so.
			claim.caller.WS = ws
		}
	}
	// A caller Argo cannot identify keeps the tab as the user's; it only
	// learns the tab id.
	owned := claim != nil && claim.caller.owner() != "user"
	if group != "" {
		g := h.groupLocked(group)
		if g == nil || g.WS != ws {
			h.mu.Unlock()
			reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "tab_not_found", "error": "浏览器 tab 已关闭"})
			return
		}
		if m.Opener == "" && g.Session != "" {
			owner = h.groupOwnerLocked(g)
		}
	}
	id, err := h.allocateTabLocked()
	if err != nil {
		h.mu.Unlock()
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "failed", "error": err.Error()})
		return
	}
	if owned {
		owner = claim.caller.owner()
		group = h.claimGroupLocked(claim.caller, group)
	}
	if group == "" {
		group = "b" + strings.TrimPrefix(id, "t")
		g := Group{ID: group, WS: ws}
		if owned {
			g.Session, g.Terminal = claim.caller.key(), claim.caller.Terminal
		}
		h.state.Groups = append(h.state.Groups, g)
	}
	tab := Tab{ID: id, WS: ws, Group: group, Order: len(h.state.Tabs), URL: m.URL, Owner: owner, Context: contextValue, Created: h.now().UTC().Format(time.RFC3339Nano)}
	h.state.Tabs = append(h.state.Tabs, tab)
	if g := h.groupLocked(group); g != nil {
		g.Current = id
		if g.Session != "" {
			h.state.Current[g.Session] = id
		}
	}
	if m.User {
		h.state.Active[ws] = id
		h.state.Current[ws+"/user"] = id
	}
	h.state.Revision++
	err = h.saveLocked()
	if err == nil {
		h.auditLocked(hs, h.tabAuditCallerLocked(&tab), id, "open", tab.URL)
	}
	h.mu.Unlock()
	if err != nil {
		reply(map[string]any{"type": "adoptError", "requestId": m.RequestID, "provisional": m.Provisional, "epoch": hs.epoch, "code": "failed", "error": err.Error()})
		return
	}
	h.flushAudit()
	reply(map[string]any{"type": "adopted", "requestId": m.RequestID, "epoch": hs.epoch, "provisional": m.Provisional, "tab": tab})
	h.publishTabs(ws)
	h.broadcastCatalog()
	if claim != nil {
		claim.tab <- id
		if owned {
			// The page that opened the link shows the tab (browserActivity
			// with the claim it holds); other windows ignore the claim.
			h.activityClaim(claim.caller, id, "open", claim.token)
		}
	}
}

func (h *Hub) handleUI(hs *host, m hostMessage) {
	reply := func(ok bool, rev uint64, code, msg string) {
		_ = hs.send(context.Background(), map[string]any{"type": "uiResult", "requestId": m.RequestID, "epoch": hs.epoch, "ok": ok, "revision": rev, "code": code, "error": msg})
	}
	if m.RequestID == "" || len(m.RequestID) > 128 {
		reply(false, 0, "usage", "ui 需要 requestId")
		return
	}
	h.mu.Lock()
	if h.host != hs || !hs.ready {
		h.mu.Unlock()
		reply(false, 0, "client_unavailable", "本地浏览器尚未就绪")
		return
	}
	ws := m.WS
	var err error
	switch m.Action {
	case "activate":
		if t := h.findLocked(messageTabID(m.Tab)); t == nil || t.WS != ws {
			err = fault(404, "tab_not_found", "标签不存在或不属于此 workspace")
		} else {
			h.state.Active[ws] = messageTabID(m.Tab)
			if g := h.groupLocked(t.Group); g != nil {
				g.Current = t.ID
				if g.Session != "" {
					h.state.Current[g.Session] = t.ID
				}
			}
			h.state.Revision++
			err = h.saveLocked()
		}
	case "reorder":
		byID := map[string]Tab{}
		for _, t := range h.state.Tabs {
			if t.WS == ws {
				byID[t.ID] = t
			}
		}
		if len(m.Tabs) != len(byID) {
			err = fault(400, "usage", "reorder 必须列出此 workspace 的全部标签")
			break
		}
		ordered := make([]Tab, 0, len(m.Tabs))
		seen := map[string]bool{}
		for _, id := range m.Tabs {
			t, ok := byID[id]
			if !ok || seen[id] {
				err = fault(400, "usage", "reorder 包含重复或跨 workspace 标签")
				break
			}
			seen[id] = true
			ordered = append(ordered, t)
		}
		if err == nil {
			other := []Tab{}
			for _, t := range h.state.Tabs {
				if t.WS != ws {
					other = append(other, t)
				}
			}
			h.state.Tabs = append(other, ordered...)
			h.reindexLocked()
			h.state.Revision++
			err = h.saveLocked()
		}
	case "takeover":
		if t := h.findLocked(messageTabID(m.Tab)); t == nil || t.WS != ws {
			err = fault(404, "tab_not_found", "标签不存在或不属于此 workspace")
		} else {
			changed := t.Takeover != m.Active
			setTakeover(t, m.Active)
			delete(hs.idle, t.ID)
			err = h.saveLocked()
			if err == nil && changed {
				h.auditTakeoverLocked(hs, t, m.Active)
			}
		}
	case "rename":
		if len(m.Name) > 4096 {
			err = fault(400, "usage", "标题过长")
			break
		}
		if t := h.findLocked(messageTabID(m.Tab)); t == nil || t.WS != ws {
			err = fault(404, "tab_not_found", "标签不存在或不属于此 workspace")
		} else {
			t.Name = truncateText(m.Name, 4096)
			h.state.Revision++
			err = h.saveLocked()
		}
	default:
		err = fault(400, "usage", "未知的 ui action")
	}
	rev := h.state.Revision
	auditDirty := h.auditDirtySeq > h.auditFlushedSeq
	h.mu.Unlock()
	if auditDirty {
		h.flushAudit()
	}
	if err != nil {
		reply(false, rev, faultCode(err), err.Error())
		h.publishTabs(ws)
		h.broadcastCatalog()
		return
	}
	reply(true, rev, "", "")
	h.publishTabs(ws)
	h.broadcastCatalog()
	if m.Action == "takeover" {
		h.publishEvent(ws, map[string]any{"type": "takeover", "tab": messageTabID(m.Tab), "active": m.Active})
	}
}

func (h *Hub) handleEvent(hs *host, m hostMessage) {
	id := messageTabID(m.Tab)
	h.mu.Lock()
	if h.host != hs || !hs.ready {
		h.mu.Unlock()
		return
	}
	var ws string
	dlDirty := false
	t := h.findLocked(id)
	if t == nil || t.WS == "" {
		if m.Type == "download" && m.Agent && (m.State == "failed" || m.State == "canceled") {
			if d := h.dl.byKey[hs.epoch+"/"+stringID(m.ID)]; d != nil && d.ws != "" && (id == "" || d.Tab == id) && d.State == "downloading" {
				if id == "" {
					id = d.Tab
				}
				ws = d.ws
				dlDirty = h.downloadEventLocked(hs, ws, id, nil, m)
			}
		}
		if ws == "" {
			h.mu.Unlock()
			return
		}
	} else {
		ws = t.WS
		if m.Type == "download" {
			h.auditDownloadLocked(hs, t, m)
		}
		if m.Type == "download" && m.Agent {
			dlDirty = h.downloadEventLocked(hs, ws, id, t, m)
		}
	}
	auditDirty := h.auditDirtySeq > h.auditFlushedSeq
	h.mu.Unlock()
	if dlDirty {
		h.flushDownloads()
	}
	if auditDirty {
		h.flushAudit()
	}
	out := map[string]any{"type": m.Type, "tab": id}
	switch m.Type {
	case "dialog":
		if len(m.Message) > 64<<10 || len(m.Default) > 64<<10 {
			return
		}
		out["id"], out["kind"], out["message"], out["defaultPrompt"], out["autoHandled"] = stringID(m.ID), m.Kind, m.Message, m.Default, m.AutoHandled
	case "dialogClosed":
		out["id"], out["accepted"] = stringID(m.ID), m.Accepted
	case "download":
		if len(m.Name) > 4096 {
			return
		}
		out["id"], out["name"], out["state"], out["receivedBytes"], out["totalBytes"] = stringID(m.ID), m.Name, m.State, m.Received, m.Total
		if m.Agent {
			out["agent"] = true
			if m.Error != "" {
				out["error"] = truncateText(m.Error, 500)
			}
		}
	case "notice":
		if len(m.Message) > 64<<10 {
			return
		}
		out["code"], out["message"] = m.Code, m.Message
	}
	h.publishEvent(ws, out)
}

func decodeHostReply(op string, m *hostMessage) hostReply {
	if !m.OK {
		return hostReply{Code: m.Code, Error: m.Error}
	}
	// Success requires a result and no contradictory error fields.
	if m.Error != "" || m.Code != "" || len(m.Result) == 0 || string(m.Result) == "null" {
		msg := m.Error
		if msg == "" {
			msg = "本地浏览器 reply 缺少有效 result 或包含矛盾错误字段"
		}
		return hostReply{Code: m.Code, Error: msg}
	}
	var result hostResult
	if op == "open" {
		result.raw = m.Result // open decodes directly into its typed tabState.
	} else if json.Unmarshal(m.Result, &result.obj) != nil || result.obj == nil {
		return hostReply{Code: "failed", Error: "本地浏览器 reply result 不是 JSON 对象"}
	}
	return hostReply{OK: true, result: result}
}

func (h *Hub) handleReply(hs *host, m hostMessage) {
	id, err := intID(m.ID)
	if err != nil {
		return
	}
	// A late capture can be several MiB. Drop it before decoding, then
	// recheck the request because it can end while we decode without mu.
	h.mu.Lock()
	p := hs.pending[id]
	h.mu.Unlock()
	if p == nil {
		return
	}
	rep := decodeHostReply(p.op, &m)
	h.mu.Lock()
	if h.host != hs || hs.pending[id] != p {
		h.mu.Unlock()
		return
	}
	// A success is valid only for the exact grant/scope/epoch that issued the
	// command. A revoke/regrant between send and reply must not deliver a
	// success or allow its caller to commit catalog state.
	if m.OK && (p.epoch != hs.epoch || !h.grantStillValidLocked(hs, p.token, p.caller.WS)) {
		rep = hostReply{Code: "control_revoked", Error: "浏览器操作授权已撤销或过期"}
	}
	if page, ok := rep.result.obj["page"].(map[string]any); ok {
		t := h.findLocked(p.tab)
		urlStr, _ := page["url"].(string)
		navigated, _ := page["navigated"].(bool)
		if urlStr != "" && (navigates(p.op) || navigated) &&
			t != nil && t.WS == p.caller.WS && h.canOperateLocked(p.caller, t) {
			action := p.caller.auditAction
			if action == "" {
				action = "navigate"
			}
			h.auditLocked(hs, p.caller, p.tab, action, urlStr)
		}
	}
	if h.auditDirtySeq > h.auditFlushedSeq {
		h.mu.Unlock()
		h.flushAudit()
		h.mu.Lock()
		if hs.pending[id] != p {
			h.mu.Unlock()
			return
		}
	}
	delete(hs.pending, id)
	p.ch <- rep // buffered, exactly one reply per pending ID
	h.mu.Unlock()
}

const (
	timeoutPhaseQueued  int32 = iota // waiting for the outbound queue
	timeoutPhaseSending              // acquired the queue, writing to the WebSocket
	timeoutPhaseSent                 // written; waiting for the Mac's reply
)

func timeoutPhaseName(phase int32) string {
	switch phase {
	case timeoutPhaseSending:
		return "正在发往 Mac"
	case timeoutPhaseSent:
		return "已发往 Mac 等待页面或脚本响应"
	default:
		return "排队未发出"
	}
}

// timeoutHint returns the valid CLI timeout advice for op, or a generic next
// step when the operation does not accept --timeout at all.
func timeoutHint(op string) string {
	switch {
	case op == "ask-user":
		return "可传 --timeout <秒>（1..3600）调大等待时间，请勿原样盲目重试"
	case op == "open" || navigates(op):
		return "若页面加载较慢，可传 --timeout <毫秒>（最高 585000）调大，请勿原样盲目重试"
	case slices.Contains(ops[op].keys, "timeout"):
		return "若页面加载或异步脚本耗时较长，可传 --timeout <毫秒>（最高 600000）调大，请勿原样盲目重试"
	default:
		return "请检查本地客户端页面状态，请勿原样盲目重试"
	}
}

// timeoutDiagnostic explains a browser command that ran out of budget: what
// was attempted, which tab, how long it waited and whether the command ever
// reached the Mac. The "浏览器命令超时" prefix stays for existing callers.
func timeoutDiagnostic(op, tab string, budget time.Duration, phase int32) string {
	if tab == "" {
		tab = "当前"
	}
	return fmt.Sprintf("浏览器命令超时：操作 %s（标签 %s，预算 %gs，阶段：%s）；%s", op, tab, budget.Seconds(), timeoutPhaseName(phase), timeoutHint(op))
}

// takeBufferedReply returns a Mac reply that already arrived when the caller's
// deadline fired, so a concrete error wins over the generic timeout.
func takeBufferedReply(p *pendingCall) (hostReply, bool) {
	select {
	case rep := <-p.ch:
		return rep, true
	default:
		return hostReply{}, false
	}
}

func (h *Hub) callHost(ctx context.Context, c Caller, hs *host, token, tab, op string, args map[string]any, timeout time.Duration, rev uint64, tabMeta *Tab) (hostResult, int64, error) {
	if ctx.Err() != nil {
		return hostResult{}, 0, fault(409, "cancelled", "浏览器命令已取消")
	}
	// One deadline covers both outbound queues, the write and the reply.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var phase atomic.Int32
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		timedOut.Store(true)
		cancel(faultFor("timeout", "浏览器命令超时"))
	})
	defer timer.Stop()
	h.mu.Lock()
	if h.host != hs || h.closed {
		h.mu.Unlock()
		return hostResult{}, 0, fault(503, "client_unavailable", "本地浏览器连接已结束")
	}
	if !hs.ready {
		h.mu.Unlock()
		return hostResult{}, 0, fault(503, "host_not_ready", "本地浏览器尚未就绪")
	}
	if !h.grantStillValidLocked(hs, token, c.WS) {
		h.mu.Unlock()
		return hostResult{}, 0, fault(409, "control_revoked", "浏览器操作授权已撤销或过期")
	}
	grantSeq := hs.grantSeq
	h.nextID++
	id := h.nextID
	if op == "reload" && args["hard"] == true {
		c.auditAction = "hard_reload"
	}
	p := &pendingCall{id: id, epoch: hs.epoch, tab: tab, op: op, token: token, ch: make(chan hostReply, 1), caller: c, cancel: cancel, phase: &phase}
	// ask-user itself reserves the page for the user.
	p.agentWrite = !c.User && op != "ask-user" && !commandReadOnly(op, args)
	if err := h.checkCallPageLocked(p); err != nil {
		h.mu.Unlock()
		return hostResult{}, 0, err
	}
	hs.pending[id] = p
	h.mu.Unlock()

	msg := map[string]any{"type": "command", "id": id, "epoch": p.epoch, "grant": token, "workspace": c.WS, "tab": tab, "op": op, "args": args, "caller": map[string]any{"run": c.Run, "terminal": c.Terminal, "user": c.User}, "catalogRevision": rev, "deadlineMs": timeout.Milliseconds()}
	if tabMeta != nil {
		msg["tabMeta"] = tabMeta
	}
	// An in-flight socket write must finish even when its caller leaves.
	// Only a command that made it onto the wire needs a cancel.
	sent := make(chan bool, 1)
	go func() {
		err := h.sendCommand(ctx, hs, p, grantSeq, rev, msg)
		sent <- err == nil
		if err != nil && ctx.Err() == nil {
			if _, ok := err.(*Fault); !ok {
				err = faultFor("client_unavailable", "发送浏览器命令失败："+err.Error())
			}
			cancel(err)
		}
	}()
	// A concrete Mac reply (page error, script exception, ...) beats a generic
	// timeout when the deadline and the reply become ready together, while a
	// non-timeout cancellation (user takeover, revoke, caller cancel) wins.
	useReply := func(rep hostReply) (hostResult, int64, error, bool) {
		if ctx.Err() != nil && !(timedOut.Load() && faultCode(context.Cause(ctx)) == "timeout") {
			return hostResult{}, id, nil, false
		}
		if !rep.OK {
			return hostResult{}, id, hostError(rep), true
		}
		return rep.result, id, nil, true
	}
	select {
	case rep := <-p.ch:
		if res, cid, rerr, ok := useReply(rep); ok {
			return res, cid, rerr
		}
	case <-ctx.Done():
		if rep, ok := takeBufferedReply(p); ok {
			if res, cid, rerr, ok := useReply(rep); ok {
				return res, cid, rerr
			}
		}
	}
	err := context.Cause(ctx)
	if timedOut.Load() && faultCode(err) == "timeout" {
		// Read the latest phase here instead of freezing it when the timer
		// fired: the command may have reached the wire during the race.
		err = faultFor("timeout", timeoutDiagnostic(op, tab, timeout, phase.Load()))
	} else if _, ok := err.(*Fault); !ok {
		err = faultFor("cancelled", "浏览器命令已取消")
	}
	h.cancelPending(hs, p, sent, err)
	if op == "open" {
		return hostResult{}, 0, err // cancelPending owns rollback, after cancel.
	}
	return hostResult{}, id, err
}

// A command carrying an unseen revision must follow its catalog on the wire.
func (h *Hub) sendCommand(ctx context.Context, hs *host, p *pendingCall, grantSeq, rev uint64, msg map[string]any) error {
	if err := hs.outMu.LockContext(ctx); err != nil {
		return err
	}
	defer hs.outMu.Unlock()
	h.mu.Lock()
	if h.host != hs {
		h.mu.Unlock()
		return faultFor("client_unavailable", "本地浏览器连接已结束")
	}
	if hs.grantSeq != grantSeq || !h.grantStillValidLocked(hs, p.token, p.caller.WS) {
		h.mu.Unlock()
		return faultFor("control_revoked", "浏览器操作授权已撤销或过期")
	}
	latest := h.state.Revision
	var catalogMsg map[string]any
	if hs.sentRevision < rev {
		catalogMsg = map[string]any{"type": "catalog", "epoch": hs.epoch, "revision": latest, "catalog": h.catalogLocked()}
	}
	h.mu.Unlock()
	if p.phase != nil {
		p.phase.Store(timeoutPhaseSending)
	}
	if catalogMsg != nil {
		if err := hs.send(ctx, catalogMsg); err != nil {
			return err
		}
		hs.sentRevision = latest
	}
	if err := hs.send(ctx, msg); err != nil {
		return err
	}
	if p.phase != nil {
		p.phase.Store(timeoutPhaseSent)
	}
	return nil
}

func (h *Hub) rollbackOpen(hs *host, id int64, tab, reason string) {
	if hs == nil || id == 0 {
		return
	}
	_ = hs.send(context.Background(), map[string]any{"type": "rollback", "id": id, "epoch": hs.epoch, "tab": tab, "reason": reason})
}

func (h *Hub) cancelPending(hs *host, p *pendingCall, sent <-chan bool, err error) {
	h.mu.Lock()
	delete(hs.pending, p.id)
	h.mu.Unlock()
	reason := "timeout"
	switch faultCode(err) {
	case "control_revoked", "forbidden", "takeover":
		reason = "revoked"
	case "tab_not_found":
		reason = "closed"
	case "client_unavailable":
		return
	}
	// Don't hold the caller (or its ask-user reservation) behind a slow host.
	go func() {
		if !<-sent {
			return
		}
		_ = hs.send(context.Background(), map[string]any{"type": "cancel", "id": p.id, "epoch": p.epoch, "reason": reason, "message": err.Error()})
		if p.op == "open" {
			h.rollbackOpen(hs, p.id, p.tab, "revoked")
		}
	}()
}

func hostError(rep hostReply) error {
	code := rep.Code
	if code == "" {
		code = "failed"
	}
	status, exit, ok := canonicalFault(code)
	if !ok {
		code, status, exit = "failed", 500, 1
	}
	if rep.Error == "" {
		rep.Error = "本地浏览器命令失败"
	}
	return &Fault{Message: rep.Error, Code: code, Status: status, Exit: exit}
}

func (h *Hub) grantStillValidLocked(hs *host, token, ws string) bool {
	return h.host == hs && hs.ready && hs.grant != nil && hs.grant.token == token &&
		hs.grant.covers(ws) && h.now().Before(hs.grant.expiresAt)
}

func grantTokenOK(s string) bool {
	return s != "" && len(s) <= 256 && !strings.ContainsAny(s, "\r\n\x00")
}

func grantTokenValue(s string) any {
	if grantTokenOK(s) {
		return s
	}
	return nil
}

func validWorkspaceID(s string) bool {
	return s != "" && len(s) <= 200 && !strings.ContainsAny(s, "\r\n\x00")
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func faultCode(err error) string {
	var f *Fault
	if errors.As(err, &f) {
		return f.Code
	}
	return "failed"
}

func messageTabID(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		s, _ := x["id"].(string)
		return s
	}
	return ""
}

func intID(raw json.RawMessage) (int64, error) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	return strconv.ParseInt(n.String(), 10, 64)
}

func stringID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}
