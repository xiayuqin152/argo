package mac

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sync/semaphore"

	"loom/internal/channel"
	"loom/internal/control"
)

type callbackKind int

const (
	cbBarrier callbackKind = iota
	cbHostConnected
	cbHostDisconnected
	cbChannelStats
	cbRevokeChannels
)

type hostCallback struct {
	kind      callbackKind
	hs        *host
	stats     []channel.Stats
	phoneOnly bool
	done      chan struct{}
}

// host is one connection of the Mac app.
type host struct {
	conn             *websocket.Conn
	wmu              *semaphore.Weighted
	sentPhoneControl bool                   // guarded by wmu
	sentActivity     map[int64]bool         // guarded by wmu
	pending          map[int64]*pendingCall // guarded by Hub.mu
	done             chan struct{}
	replaced         bool   // guarded by Hub.mu
	epoch            uint64 // guarded by Hub.mu
}

// hostRequest is loomd → host.
type hostRequest struct {
	ID     int64          `json:"id"`
	Op     string         `json:"op"`
	Args   map[string]any `json:"args"`
	Caller Caller         `json:"caller"`
}

// hostMessage is host → loomd: a reply (id set, no type) or an event.
type hostMessage struct {
	Type string `json:"type,omitempty"`
	hostReply
}

type pendingCall struct {
	replies  chan hostReply
	overflow chan struct{}
	once     sync.Once
	// A run can be waiting for the consumer or queued to send its ACK.
	cancelOutput context.CancelFunc
}

func (p *pendingCall) interruptOutput() {
	if p.cancelOutput != nil {
		p.cancelOutput()
	}
}

type hostReply struct {
	output     bool
	Stream     string          `json:"stream,omitempty"`
	Data       []byte          `json:"data,omitempty"`
	Seq        int64           `json:"seq,omitempty"`
	ID         int64           `json:"id,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
	Code       string          `json:"code,omitempty"` // "usage" | "off" | "denied" | "takeover" | ""
	Effect     string          `json:"effect,omitempty"`
	Escalation string          `json:"escalation,omitempty"`
}

// levelPattern bounds effect and escalation, which pages and agents show.
var levelPattern = regexp.MustCompile(`^[A-Za-z0-9:._-]{0,32}$`)

func (hs *host) send(ctx context.Context, v any) error {
	if err := hs.wmu.Acquire(ctx, 1); err != nil {
		return err
	}
	defer hs.wmu.Release(1)
	return hs.write(ctx, v)
}

// write is called with wmu held, including the initial channel snapshot.
func (hs *host) write(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// Once writing, finish the frame and cancel the request by ID.
	// Canceling coder/websocket's Write would close the shared connection.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return hs.conn.Write(ctx, websocket.MessageText, b)
}

// validBearer requires the token in the Authorization header: the guard
// also lets a page's cookie through, and a page must not become the host.
func (h *Hub) validBearer(r *http.Request) bool {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || h.opts.Token == nil {
		return false
	}
	token := h.opts.Token()
	v = strings.TrimSpace(v)
	return token != "" && subtle.ConstantTimeCompare([]byte(v), []byte(token)) == 1
}

func (h *Hub) serveHost(w http.ResponseWriter, r *http.Request) {
	if !h.validBearer(r) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "Mac 宿主连接需要 Authorization: Bearer <口令>"})
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxHostMessage)
	hs := &host{
		conn:         conn,
		wmu:          semaphore.NewWeighted(1),
		sentActivity: map[int64]bool{},
		pending:      map[int64]*pendingCall{},
		done:         make(chan struct{}),
	}

	// Reserve the first frame before publishing the host. Open/close requests
	// may now target it, but their writes follow this authoritative snapshot.
	_ = hs.wmu.Acquire(context.Background(), 1)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		hs.wmu.Release(1)
		conn.Close(websocket.StatusGoingAway, "argo stopping")
		return
	}
	old := h.host
	h.hostEpoch++
	hs.epoch = h.hostEpoch
	h.host = hs
	h.lastHost = hs
	if old != nil {
		old.replaced = true
	}
	h.publishLocked(hostEvent{Type: "host", Connected: true})
	// Device operations already running are counted by the new host too
	// (beginActivity/endActivity write behind this snapshot under wmu).
	var running []inflightActivity
	for _, a := range h.inflightLocked() {
		if a.host {
			running = append(running, a)
		}
	}
	phoneControl := h.phoneControl
	h.mu.Unlock()
	if h.opts.Channels != nil {
		err = hs.write(r.Context(), map[string]any{"type": "channels", "channels": h.opts.Channels()})
	}
	for _, a := range running {
		if err == nil {
			err = hs.write(r.Context(), hostActivity{Type: "activity", ID: a.ID, Op: a.Op})
			if err == nil {
				hs.sentActivity[a.ID] = true
			}
		}
	}
	if phoneControl && err == nil {
		err = hs.write(r.Context(), hostPhoneControl{Type: "phoneControl", Active: true})
		if err == nil {
			hs.sentPhoneControl = true
		}
	}
	hs.wmu.Release(1)
	if old != nil {
		go func() {
			old.send(context.Background(), map[string]string{"type": "replaced"})
			old.conn.Close(4000, "replaced")
		}()
	}
	if err == nil {
		h.notifyHostConnected(hs)
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go h.ping(ctx, hs)
	for err == nil {
		_, b, err := conn.Read(ctx)
		if err != nil {
			break
		}
		var m hostMessage
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		h.receive(hs, m, b)
	}

	h.mu.Lock()
	current := h.host == hs
	if current {
		h.host = nil
		h.publishLocked(hostEvent{Type: "host", Connected: false})
	}
	close(hs.done)
	for _, p := range hs.pending {
		p.interruptOutput()
	}
	h.mu.Unlock()
	if current {
		h.notifyHostDisconnected()
	}
	conn.Close(websocket.StatusNormalClosure, "")
}

func (h *Hub) enqueueCallback(cb hostCallback) {
	h.cbMu.Lock()
	if h.cbClosed {
		h.cbMu.Unlock()
		if cb.done != nil {
			close(cb.done)
		}
		return
	}
	switch cb.kind {
	case cbChannelStats:
		for i := len(h.cbQueue) - 1; i >= 0; i-- {
			cur := h.cbQueue[i]
			if cur.kind == cbBarrier || cur.kind == cbHostConnected || cur.kind == cbHostDisconnected || cur.hs != cb.hs {
				break
			}
			if cur.kind == cbChannelStats {
				copy(h.cbQueue[i:], h.cbQueue[i+1:])
				h.cbQueue[len(h.cbQueue)-1] = hostCallback{}
				h.cbQueue = h.cbQueue[:len(h.cbQueue)-1]
				break
			}
		}
		h.cbQueue = append(h.cbQueue, cb)
	case cbRevokeChannels:
		merged := false
		for i := len(h.cbQueue) - 1; i >= 0; i-- {
			cur := h.cbQueue[i]
			if cur.kind == cbBarrier || cur.kind == cbHostConnected || cur.kind == cbHostDisconnected || cur.hs != cb.hs {
				break
			}
			if cur.kind == cbRevokeChannels {
				h.cbQueue[i].phoneOnly = h.cbQueue[i].phoneOnly && cb.phoneOnly
				merged = true
				break
			}
		}
		if !merged {
			h.cbQueue = append(h.cbQueue, cb)
		}
	default:
		h.cbQueue = append(h.cbQueue, cb)
	}
	if !h.cbRunning {
		h.cbRunning = true
		h.cbDone = make(chan struct{})
		go h.drainCallbacks()
	}
	h.cbMu.Unlock()
}

func (h *Hub) waitCallbacks() {
	h.cbMu.Lock()
	if h.cbClosed || !h.cbRunning {
		h.cbMu.Unlock()
		return
	}
	done := make(chan struct{})
	h.cbQueue = append(h.cbQueue, hostCallback{kind: cbBarrier, done: done})
	h.cbMu.Unlock()
	<-done
}

func (h *Hub) drainCallbacks() {
	for {
		h.cbMu.Lock()
		if len(h.cbQueue) == 0 {
			h.cbRunning = false
			done := h.cbDone
			h.cbDone = nil
			h.cbMu.Unlock()
			close(done)
			return
		}
		cb := h.cbQueue[0]
		h.cbQueue[0] = hostCallback{}
		h.cbQueue = h.cbQueue[1:]
		if len(h.cbQueue) == 0 {
			h.cbQueue = nil
		}
		closed := h.cbClosed
		h.cbMu.Unlock()
		if !closed {
			h.runCallback(cb)
		}
		if cb.done != nil {
			close(cb.done)
		}
	}
}

func (h *Hub) runCallback(cb hostCallback) {
	switch cb.kind {
	case cbHostConnected:
		h.mu.Lock()
		mine := !h.closed && h.host == cb.hs
		epoch := cb.hs.epoch
		h.mu.Unlock()
		if mine && h.opts.HostChanged != nil {
			h.cbActiveEpoch.Store(epoch)
			defer h.cbActiveEpoch.Store(0)
			h.opts.HostChanged(true)
		}
	case cbHostDisconnected:
		h.mu.Lock()
		disconnected := !h.closed && h.host == nil
		h.mu.Unlock()
		if disconnected && h.opts.HostChanged != nil {
			h.cbActiveEpoch.Store(0)
			h.opts.HostChanged(false)
		}
	case cbChannelStats:
		h.mu.Lock()
		mine := !h.closed && h.host == cb.hs
		epoch := cb.hs.epoch
		h.mu.Unlock()
		if mine && h.opts.ChannelStats != nil {
			h.cbActiveEpoch.Store(epoch)
			defer h.cbActiveEpoch.Store(0)
			h.opts.ChannelStats(cb.stats)
		}
	case cbRevokeChannels:
		h.mu.Lock()
		valid := !h.closed && (h.host == cb.hs || (h.host == nil && h.lastHost == cb.hs))
		h.mu.Unlock()
		if valid && h.opts.RevokeChannels != nil {
			h.opts.RevokeChannels(cb.phoneOnly)
		}
	}
}

func (h *Hub) closeCallbacks() {
	h.cbMu.Lock()
	h.cbClosed = true
	dropped := h.cbQueue
	h.cbQueue = nil
	done := h.cbDone
	h.cbMu.Unlock()
	for _, cb := range dropped {
		if cb.done != nil {
			close(cb.done)
		}
	}
	if done != nil {
		<-done
	}
}

func (h *Hub) notifyHostConnected(hs *host) {
	if h.opts.HostChanged == nil {
		return
	}
	h.mu.Lock()
	mine := !h.closed && h.host == hs
	h.mu.Unlock()
	if !mine {
		return
	}
	h.enqueueCallback(hostCallback{kind: cbHostConnected, hs: hs})
}

func (h *Hub) notifyHostDisconnected() {
	if h.opts.HostChanged == nil {
		h.waitCallbacks()
		return
	}
	done := make(chan struct{})
	h.enqueueCallback(hostCallback{kind: cbHostDisconnected, done: done})
	<-done
}

func (h *Hub) notifyChannelStats(hs *host, stats []channel.Stats) {
	if h.opts.ChannelStats == nil {
		return
	}
	h.mu.Lock()
	mine := !h.closed && h.host == hs
	h.mu.Unlock()
	if !mine {
		return
	}
	h.enqueueCallback(hostCallback{kind: cbChannelStats, hs: hs, stats: stats})
}

func (h *Hub) notifyRevokeChannels(hs *host, phoneOnly bool) {
	if h.opts.RevokeChannels == nil {
		return
	}
	h.mu.Lock()
	mine := !h.closed && h.host == hs
	h.mu.Unlock()
	if !mine {
		return
	}
	h.enqueueCallback(hostCallback{kind: cbRevokeChannels, hs: hs, phoneOnly: phoneOnly})
}

// ping notices a host that went away without closing (a sleeping Mac).
func (h *Hub) ping(ctx context.Context, hs *host) {
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := hs.conn.Ping(pctx)
			cancel()
			if err != nil {
				hs.conn.Close(websocket.StatusGoingAway, "ping timeout")
				return
			}
		}
	}
}

// maxEvent bounds a host event relayed to the pages.
const maxEvent = 64 << 10

func (h *Hub) receive(hs *host, m hostMessage, raw []byte) {
	switch m.Type {
	case "", "run-output":
		h.mu.Lock()
		m.hostReply.output = m.Type == "run-output"
		pending := hs.pending[m.ID]
		if m.Type == "" {
			delete(hs.pending, m.ID)
		}
		h.mu.Unlock()
		if pending != nil {
			select {
			case pending.replies <- m.hostReply:
				if !m.output && (m.Error != "" || m.Code != "") {
					pending.interruptOutput()
				}
			default:
				pending.once.Do(func() { close(pending.overflow) })
				pending.interruptOutput()
			}
		}
	case "channel-stats":
		if len(raw) <= maxEvent && h.opts.ChannelStats != nil {
			var event struct{ Channels []channel.Stats }
			if json.Unmarshal(raw, &event) == nil && len(event.Channels) <= 32 {
				h.notifyChannelStats(hs, event.Channels)
			}
		}
	case "macActivity", "status", "channels-revoked":
		// The Mac's own state changes (switch on/off, a foreground takeover
		// starting or ending) go to the pages unchanged.
		if len(raw) > maxEvent {
			return
		}
		var revoke, phoneOnly bool
		if h.opts.RevokeChannels != nil && (m.Type == "channels-revoked" || m.Type == "status") {
			var event struct {
				Type  string
				Scope string
				State struct{ Enabled *bool }
			}
			if json.Unmarshal(raw, &event) == nil && (event.Type == "channels-revoked" || (event.Type == "status" && event.State.Enabled != nil && !*event.State.Enabled)) {
				revoke = true
				phoneOnly = event.Type == "channels-revoked" && event.Scope == "phone"
			}
		}
		if !h.sendFromHost(hs, raw) {
			return
		}
		if revoke {
			h.notifyRevokeChannels(hs, phoneOnly)
		}
	}
}

// call sends one request to the host and waits for its reply.
func (h *Hub) call(ctx context.Context, op string, args map[string]any, caller Caller, timeout time.Duration) (*Reply, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	h.mu.Lock()
	hs := h.host
	if hs == nil {
		h.mu.Unlock()
		return nil, disconnected()
	}
	h.nextID++
	id := h.nextID
	pending := &pendingCall{replies: make(chan hostReply, 4), overflow: make(chan struct{})}
	outputCtx := ctx
	if op == "run" {
		outputCtx, pending.cancelOutput = context.WithCancel(ctx)
	}
	hs.pending[id] = pending
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(hs.pending, id)
		h.mu.Unlock()
	}()

	if args == nil {
		args = map[string]any{}
	}
	cancelErr := func() error {
		err := ctx.Err()
		if err == context.DeadlineExceeded {
			return failed("Mac 命令 %s 超时（%s）", op, timeout)
		}
		return err
	}
	if err := hs.send(ctx, hostRequest{ID: id, Op: op, Args: args, Caller: caller}); err != nil {
		if err == ctx.Err() {
			return nil, cancelErr() // never sent, so no cancel frame
		}
		return nil, &control.Error{Msg: "Mac 连接已断开，发送失败：" + err.Error(), Code: control.CodeDisconnected}
	}
	lastSeq := int64(0)
	cancelHost := func() { go hs.send(context.Background(), map[string]any{"type": "cancel", "id": id}) }
	for {
		select {
		case <-pending.overflow:
			cancelHost()
			return nil, failed("Mac 工具输出超过接收窗口，已取消")
		case rep := <-pending.replies:
			if rep.output || rep.Stream != "" {
				// Discard queued chunks after interruption. Their sequence can
				// no longer advance and must not mask the terminal error.
				if outputCtx.Err() != nil {
					continue
				}
				if op != "run" || rep.Seq != lastSeq+1 || len(rep.Data) > 16<<10 || (rep.Stream != "stdout" && rep.Stream != "stderr") {
					cancelHost()
					return nil, failed("Mac 工具输出块或序号无效")
				}
				err := control.Emit(outputCtx, rep.Stream, rep.Data)
				if outputCtx.Err() != nil {
					// Read the queued host error, disconnect or cancellation
					// instead of replacing it with the interrupted ACK wait.
					continue
				}
				if err != nil {
					cancelHost()
					return nil, err
				}
				lastSeq = rep.Seq
				// As with Emit, an interrupted ACK leaves the terminal result
				// or cancellation for the next iteration.
				err = hs.send(outputCtx, map[string]any{"type": "run-ack", "id": id, "seq": lastSeq})
				if err != nil && err != outputCtx.Err() {
					return nil, disconnected()
				}
				continue
			}
			if !levelPattern.MatchString(rep.Effect) || !levelPattern.MatchString(rep.Escalation) {
				return nil, failed("Argo 客户端返回的 effect/escalation 无效")
			}
			if rep.Error != "" || rep.Code != "" {
				if rep.Error == "" {
					rep.Error = "Argo 客户端执行失败"
				}
				code := control.CodeFailed
				switch rep.Code {
				case "usage":
					code = control.CodeUsage
				case "off", "unavailable":
					code = control.CodeDisconnected
				}
				msg := rep.Error
				if rep.Escalation != "" {
					msg += "（需要 " + rep.Escalation + "）"
				}
				return &Reply{Effect: rep.Effect, Escalation: rep.Escalation}, &control.Error{Msg: msg, Code: code,
					Blocked: rep.Code == "off" || rep.Code == "denied"}
			}
			if len(rep.Result) == 0 || string(rep.Result) == "null" {
				rep.Result = json.RawMessage("{}")
			}
			return &Reply{Result: rep.Result, Effect: rep.Effect, Escalation: rep.Escalation, hostEpoch: hs.epoch}, nil
		case <-hs.done:
			h.mu.Lock()
			replaced := hs.replaced
			h.mu.Unlock()
			if replaced {
				return nil, &control.Error{Msg: "另一个 Argo 窗口接替了 Mac 能力，命令未完成，请重试", Code: control.CodeDisconnected}
			}
			return nil, &control.Error{Msg: "Mac 客户端在命令执行中断开了连接，请等待重连", Code: control.CodeDisconnected}
		case <-ctx.Done():
			// Tell the host to stop working on it (best effort).
			cancelHost()
			return nil, cancelErr()
		}
	}
}
