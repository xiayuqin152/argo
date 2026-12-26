// Package events multiplexes the per-workspace event feeds of one browser
// window over a single WebSocket, GET /api/events.
//
// A window used to open one socket per feed (ui events, VS Code bridge, file
// watch, browser directory, background sessions) and reopen all of them on
// every workspace switch. Here the window keeps one socket for its lifetime
// and subscribes to feeds by name:
//
//	page → loomd  {"type":"subscribe","src":"watch","ws":"w1","sub":7,"roots":[…]}
//	              {"type":"unsubscribe","src":"watch"}
//	              {"src":"bridge","ws":"w1","data":{…}}      a message for a feed
//	loomd → page  {"src":"bridge","ws":"w1","sub":6,"data":{…}}  a feed's own message
//	              {"src":"watch","ws":"w1","sub":7,"type":"error","code":"forbidden","error":"…"}
//
// sub is the page's own number for one subscribe frame, a positive integer
// that grows with every subscribe the page sends. Every frame of a
// subscription and the error frame that refuses or ends it carry it back, so
// the page tells a new subscription from the one it replaced even when both
// name the same feed and workspace: frames the old one wrote before loomd
// read the new subscribe are still on the wire when the page has moved on.
//
// A window feed (Options.Window) spans every workspace: it is subscribed
// without ws, its frames carry no ws and each message names its own
// workspace (the Agent events).
//
// Each feed has at most one subscription per connection; subscribing again
// replaces it (the new one is opened before the old one is closed, so state
// shared by both, such as a watched root, is never torn down). The first
// messages of a subscription are the feed's current snapshot, the same state
// the feed's own socket used to send when it opened. Every message carries
// the feed, workspace and sub it belongs to, and a page → feed message is only
// delivered while the subscription still names that workspace, so a message
// written for workspace A can never be handled under workspace B.
//
// Each subscription owns a bounded queue and the single writer takes one
// message from each queue in turn, so a burst or one huge message on one feed
// delays the others by at most one write. A feed whose queue is full is ended
// with code "overflow" (the page subscribes again and gets a fresh snapshot);
// the connection and the other feeds are untouched.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Error codes of a refused or ended subscription. The first four are final
// for the request that caused them; the last three are transient and the page
// subscribes again (bounded, like any other reconnect).
const (
	CodeInvalid     = "invalid"     // malformed subscribe, missing ws or sub, bad parameters
	CodeNotFound    = "notfound"    // unknown workspace
	CodeForbidden   = "forbidden"   // the page may not watch this scope
	CodeUnavailable = "unavailable" // the host cannot provide this feed (inotify exhausted, no VS Code)
	CodeUnsupported = "unsupported" // no such feed on this loomd
	CodeStale       = "stale"       // a message for a workspace the subscription no longer names
	CodeOverflow    = "overflow"    // the page did not keep up
	CodeEnded       = "ended"       // the feed stopped on its own (shutdown)
	CodeInternal    = "internal"    // the feed failed to start for a server-side reason
)

var writeTimeout = 10 * time.Second

// pingInterval is how often the connection's writer sends a WebSocket ping
// on an otherwise idle socket. The regular traffic keeps cross-machine
// tunnels from classifying a quiet /api/events stream as suspect, and a
// missing pong reclaims a dead connection. Package variable so tests can
// shorten it.
var pingInterval = 20 * time.Second

const (
	// control bounds the error frames waiting for the writer; a page that
	// floods bad frames then waits for its own reads instead of growing memory.
	control = 32
	// frameSlack covers the envelope around a page → feed message.
	frameSlack = 4 << 10
	// maxSubscribe bounds a subscribe frame (a watch scope names every root).
	maxSubscribe = 64 << 10
	// maxRetainBuf bounds the reusable envelope buffer kept per connection so an
	// occasional multi-MB snapshot does not pin heap for the socket's lifetime.
	maxRetainBuf = 64 << 10
	// DefaultQueue and DefaultInbound apply when Options leaves them zero.
	DefaultQueue   = 64
	DefaultInbound = 4 << 10
)

// Error refuses a subscription. Open returns it to name the code the page sees.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// Errorf builds an Error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Request is one subscribe frame.
type Request struct {
	WS string
	// Params is the whole subscribe frame; a feed decodes its own parameters
	// (roots, profile …) from it.
	Params json.RawMessage
}

// Decode unmarshals the feed's parameters.
func (r Request) Decode(v any) error {
	if err := json.Unmarshal(r.Params, v); err != nil {
		return Errorf(CodeInvalid, "订阅参数不是合法的 JSON：%v", err)
	}
	return nil
}

// Sink is one subscription's outbound queue.
type Sink interface {
	// Send queues one JSON value for the page. It never blocks and may be
	// called with the feed's locks held. False means the page did not keep
	// up: the subscription is being ended with CodeOverflow and Send keeps
	// returning false.
	Send(data []byte) bool
	// End ends the subscription from the feed's side; the page gets an
	// error frame with code. It never blocks, may be called with the feed's
	// locks held, and is a no-op once the subscription is over. The mux
	// calls Subscription.Close afterwards.
	End(code, msg string)
}

// SnapshotSender is set up once in Open for a feed with one background
// sender. The returned function waits for the writer to take the frame,
// leaving the live queue available even for very large snapshots. Call it
// only on the sender goroutine (the writer cannot start until Open returns)
// and cancel ctx on Close.
func SnapshotSender(ctx context.Context, sink Sink) func([]byte) bool {
	s, ok := sink.(*sub)
	if !ok {
		return sink.Send
	}
	s.drained = make(chan struct{}, 1)
	return func(data []byte) bool {
		if ctx.Err() != nil || !s.Send(data) {
			return false
		}
		for len(s.q) != 0 {
			select {
			case <-s.drained:
			case <-ctx.Done():
				return false
			}
		}
		return true
	}
}

// Subscription is what a feed keeps for one page subscription.
// On successful replacement on the same connection and feed, the mux
// calls an optional ReplacedBy(Subscription) with the successor before Close.
type Subscription interface {
	// Close ends the subscription and releases what it holds. The mux calls
	// it exactly once, never with its own locks held, and a feed's Close may
	// block briefly on the feed's own locks. Messages queued by Send before
	// Close but not yet written are dropped.
	Close()
	// Inbound handles a page → feed message. It runs on the connection's
	// read loop: do the quick part and hand the rest to a goroutine.
	Inbound(data json.RawMessage)
}

// Source is one feed.
type Source interface {
	// Open validates the request exactly as the feed's own endpoint did
	// (workspace exists, scope allowed) and starts the subscription. The
	// feed's current snapshot is the subscription's first message and no live
	// message may overtake it: a feed with live senders queues it on sink
	// before it returns, under the same lock that makes the page visible to
	// those senders. A snapshot that needs slow work (background runs a CLI)
	// is instead the first Send of the subscription's only sender. Open must
	// return quickly: it runs on the connection's read loop, which every
	// feed's subscribe and message passes through. A returned *Error names the
	// code; any other error is CodeInternal.
	Open(req Request, sink Sink) (Subscription, error)
}

// Options tune one feed.
type Options struct {
	// Queue is how many messages may wait for the page; zero is DefaultQueue.
	Queue int
	// MaxInbound is the largest page → feed message in bytes; zero is
	// DefaultInbound.
	MaxInbound int
	// Window: the feed is one stream for every workspace and is subscribed
	// without ws; a subscribe frame that names a workspace is refused.
	Window bool
}

type feed struct {
	src  Source
	opts Options
}

// Mux serves GET /api/events.
type Mux struct {
	mu     sync.Mutex
	feeds  map[string]feed
	conns  map[*conn]struct{}
	closed bool
}

// New returns an empty mux; Add the feeds before it serves.
func New() *Mux {
	return &Mux{feeds: map[string]feed{}, conns: map[*conn]struct{}{}}
}

// Add registers a feed under name, the "src" of its frames.
func (m *Mux) Add(name string, s Source, o Options) {
	if o.Queue <= 0 {
		o.Queue = DefaultQueue
	}
	if o.MaxInbound <= 0 {
		o.MaxInbound = DefaultInbound
	}
	m.mu.Lock()
	m.feeds[name] = feed{src: s, opts: o}
	m.mu.Unlock()
}

// Register mounts the endpoint (server.Registrar); the auth guard wraps it.
func (m *Mux) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/events", m.serve)
}

// Close ends every connection and refuses new ones.
func (m *Mux) Close() {
	m.mu.Lock()
	m.closed = true
	all := make([]*conn, 0, len(m.conns))
	for c := range m.conns {
		all = append(all, c)
	}
	m.mu.Unlock()
	for _, c := range all {
		c.cancel() // cancelling the read closes the socket; the page reconnects
	}
}

func (m *Mux) readLimit() int64 {
	limit := maxSubscribe
	m.mu.Lock()
	for _, f := range m.feeds {
		limit = max(limit, f.opts.MaxInbound)
	}
	m.mu.Unlock()
	return int64(limit + frameSlack)
}

func (m *Mux) serve(w http.ResponseWriter, r *http.Request) {
	// The guard already requires the page's own origin on every upgrade; the
	// bridge it replaces checked again and so does this.
	if r.Header.Get("Origin") != "http://"+r.Host {
		http.Error(w, `{"error":"拒绝跨站请求"}`, http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(m.readLimit())
	ctx, cancel := context.WithCancel(r.Context())
	c := &conn{m: m, ws: ws, ctx: ctx, cancel: cancel, subs: map[string]*sub{}, wake: make(chan struct{}, 1), ctl: make(chan []byte, control), done: make(chan struct{}), pingDone: make(chan struct{})}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		ws.Close(websocket.StatusGoingAway, "Argo 正在停止")
		cancel()
		return
	}
	m.conns[c] = struct{}{}
	m.mu.Unlock()
	c.stopClose = context.AfterFunc(ctx, func() { ws.CloseNow() })
	go c.writeLoop()
	go c.pingLoop()
	c.readLoop()
	c.shutdown()
}

type conn struct {
	m          *Mux
	ws         *websocket.Conn
	ctx        context.Context
	cancel     context.CancelFunc
	stopClose  func() bool
	wake       chan struct{} // capacity 1: something is queued
	ctl        chan []byte   // error frames, written before feed messages
	done       chan struct{} // closed when the writer has returned
	pingDone   chan struct{} // closed when the ping loop has returned
	writeTimer *time.Timer   // owned exclusively by writeLoop
	writeArmed *atomic.Bool  // paired 1:1 with writeTimer; owned by writeLoop

	mu      sync.Mutex
	closed  bool
	subs    map[string]*sub        // by feed name
	list    atomic.Pointer[[]*sub] // copy-on-write snapshot of subs for lock-free writeLoop rounds
	closeWG sync.WaitGroup
}

// sub is one subscription and its Sink.
type sub struct {
	c       *conn
	src     string
	ws      string
	id      uint64 // the page's sub
	prefix  []byte // {"src":…,"ws":…,"sub":…,"data":
	q       chan []byte
	drained chan struct{} // optional wake-up for the snapshot sender
	inner   Subscription

	dead atomic.Bool               // replaced, unsubscribed or ended: write nothing more
	end  atomic.Pointer[endReason] // End was called; the writer finishes the subscription
}

type endReason struct{ code, msg string }

func (s *sub) Send(data []byte) bool {
	if s.dead.Load() || s.end.Load() != nil {
		return false
	}
	select {
	case s.q <- data:
		s.c.signal()
		return true
	default:
		s.End(CodeOverflow, "页面没有及时读取，请重新订阅")
		return false
	}
}

func (s *sub) next() ([]byte, bool) {
	select {
	case data := <-s.q:
		if s.drained != nil && len(s.q) == 0 {
			select {
			case s.drained <- struct{}{}:
			default:
			}
		}
		return data, true
	default:
		return nil, false
	}
}

func (s *sub) End(code, msg string) {
	if s.dead.Load() {
		return
	}
	if s.end.CompareAndSwap(nil, &endReason{code, msg}) {
		s.c.signal()
	}
}

func (c *conn) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *conn) readLoop() {
	for {
		typ, data, err := c.ws.Read(c.ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		c.handle(data)
	}
}

// frame is every field a page frame can carry.
type frame struct {
	Type string          `json:"type"`
	Src  string          `json:"src"`
	WS   string          `json:"ws"`
	ID   uint64          `json:"id"` // a page message's own id, echoed when it is refused
	Sub  json.RawMessage `json:"sub"`
	Data json.RawMessage `json:"data"`
}

func (c *conn) handle(data []byte) {
	var f frame
	if err := json.Unmarshal(data, &f); err != nil {
		c.fail("", "", 0, CodeInvalid, "消息不是合法的 JSON")
		return
	}
	c.m.mu.Lock()
	fd, ok := c.m.feeds[f.Src]
	c.m.mu.Unlock()
	switch {
	case f.Type == "subscribe":
		id, err := strconv.ParseUint(string(f.Sub), 10, 64)
		switch {
		case err != nil || id == 0:
			c.unsubscribe(f.Src) // the page no longer wants the old one either
			c.fail(f.Src, f.WS, 0, CodeInvalid, "缺少 sub 参数，或它不是正整数")
		case !ok:
			c.fail(f.Src, f.WS, id, CodeUnsupported, "没有这个事件源："+f.Src)
		case len(data) > maxSubscribe:
			c.fail(f.Src, f.WS, id, CodeInvalid, "订阅消息太大")
		default:
			c.subscribe(f.Src, f.WS, id, fd, data)
		}
	case f.Type == "unsubscribe":
		c.unsubscribe(f.Src)
	case f.Type == "" && f.Data != nil:
		if !ok {
			c.refuse(f, CodeUnsupported, "没有这个事件源："+f.Src)
		} else if len(f.Data) > fd.opts.MaxInbound {
			c.refuse(f, CodeInvalid, "消息太大")
		} else {
			c.inbound(f)
		}
	default:
		c.fail(f.Src, f.WS, 0, CodeInvalid, "未知的消息类型")
	}
}

func (c *conn) subscribe(src, ws string, id uint64, fd feed, raw []byte) {
	switch {
	case fd.opts.Window && ws != "":
		c.unsubscribe(src)
		c.fail(src, ws, id, CodeInvalid, "这个事件源不分工作区，订阅时不带 ws")
		return
	case !fd.opts.Window && ws == "":
		c.unsubscribe(src) // the page no longer wants the old one either
		c.fail(src, ws, id, CodeInvalid, "缺少 ws 参数")
		return
	}
	s := &sub{c: c, src: src, ws: ws, id: id, q: make(chan []byte, fd.opts.Queue)}
	if fd.opts.Window {
		s.prefix = fmt.Appendf(nil, `{"src":%q,"sub":%d,"data":`, src, id)
	} else {
		s.prefix = fmt.Appendf(nil, `{"src":%q,"ws":%q,"sub":%d,"data":`, src, ws, id)
	}
	inner, err := fd.src.Open(Request{WS: ws, Params: raw}, s)
	var old *sub
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		if err == nil {
			inner.Close()
		}
		return
	default:
		old = c.subs[src]
		if err == nil {
			s.inner = inner
			c.subs[src] = s
		} else {
			delete(c.subs, src)
		}
		c.rebuildLocked()
	}
	c.mu.Unlock()
	if old != nil && !old.dead.Swap(true) {
		if prev, ok := old.inner.(interface{ ReplacedBy(Subscription) }); ok && err == nil && old.end.Load() == nil {
			prev.ReplacedBy(inner)
		}
		old.inner.Close()
	}
	if err != nil {
		var e *Error
		if !errors.As(err, &e) {
			e = &Error{Code: CodeInternal, Msg: err.Error()}
		}
		c.fail(src, ws, id, e.Code, e.Msg)
		return
	}
	c.signal() // frames queued while Open ran
}

func (c *conn) unsubscribe(src string) {
	c.mu.Lock()
	old := c.subs[src]
	delete(c.subs, src)
	c.rebuildLocked()
	c.mu.Unlock()
	if old != nil && !old.dead.Swap(true) {
		old.inner.Close()
	}
}

func (c *conn) inbound(f frame) {
	c.mu.Lock()
	s := c.subs[f.Src]
	c.mu.Unlock()
	if s == nil || s.ws != f.WS || s.dead.Load() || s.end.Load() != nil {
		c.refuse(f, CodeStale, "订阅已变化，消息没有送达")
		return
	}
	s.inner.Inbound(f.Data)
}

func (c *conn) rebuildLocked() {
	if len(c.subs) == 0 {
		c.list.Store(nil)
		return
	}
	next := make([]*sub, 0, len(c.subs))
	for _, s := range c.subs {
		next = append(next, s)
	}
	c.list.Store(&next)
}

// fail queues an error frame for a subscribe. src, ws and sub are echoed when
// the page named them.
func (c *conn) fail(src, ws string, sub uint64, code, msg string) {
	c.failFrame(src, ws, sub, 0, code, msg)
}

// refuse answers one page → feed message that was not handed to its feed. The
// frame names the message by the page's id, not a sub: it is about that message
// only, not the subscription, and the page can give it back to the feed
// (BG139-01).
func (c *conn) refuse(f frame, code, msg string) { c.failFrame(f.Src, f.WS, 0, f.ID, code, msg) }

func (c *conn) failFrame(src, ws string, sub, id uint64, code, msg string) {
	b, _ := json.Marshal(struct {
		Src   string `json:"src,omitempty"`
		WS    string `json:"ws,omitempty"`
		Sub   uint64 `json:"sub,omitempty"`
		Type  string `json:"type"`
		Code  string `json:"code"`
		ID    uint64 `json:"id,omitempty"`
		Error string `json:"error"`
	}{src, ws, sub, "error", code, id, msg})
	select {
	case c.ctl <- b:
		c.signal()
	case <-c.ctx.Done():
	}
}

// armWriteTimer arms the per-connection write watchdog. Only writeLoop calls
// it, so writeTimer and writeArmed need no lock.
func (c *conn) armWriteTimer() {
	if c.writeTimer == nil {
		armed := new(atomic.Bool)
		armed.Store(true)
		c.writeArmed = armed
		c.writeTimer = time.AfterFunc(writeTimeout, func() {
			if armed.Load() {
				c.cancel()
			}
		})
	} else {
		c.writeArmed.Store(true)
		c.writeTimer.Reset(writeTimeout)
	}
}

func (c *conn) disarmWriteTimer() {
	c.writeArmed.Store(false)
	if !c.writeTimer.Stop() {
		// The timer already fired (or its callback is running); discard both
		// timer and flag so the stale callback can never cancel a future write.
		c.writeTimer = nil
		c.writeArmed = nil
	}
}

func (c *conn) write(b []byte) bool {
	select {
	case <-c.ctx.Done():
		return false
	default:
	}
	c.armWriteTimer()
	err := c.ws.Write(context.Background(), websocket.MessageText, b)
	c.disarmWriteTimer()
	if err != nil {
		c.cancel() // a stalled page is gone for every feed
		return false
	}
	return true
}

// pingLoop sends periodic WebSocket ping frames in its own goroutine so waiting
// for a peer's pong over a high-RTT tunnel never stalls writeLoop message
// delivery. coder/websocket serializes control-frame writes internally via
// writeFrameMu while waiting for the pong outside the frame lock.
func (c *conn) pingLoop() {
	defer close(c.pingDone)
	d := pingInterval
	if d <= 0 {
		return
	}
	ticker := time.NewTicker(d)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				c.cancel()
				return
			}
		}
	}
}

func assembleFrame(buf, prefix, data []byte) (retained, frame []byte) {
	need := len(prefix) + len(data) + 1
	if need > maxRetainBuf {
		frame = make([]byte, 0, need)
		retained = buf
	} else {
		if cap(buf) < need {
			newCap := min(max(cap(buf)*2, need), maxRetainBuf)
			buf = make([]byte, 0, newCap)
		}
		retained = buf
		frame = buf[:0]
	}
	frame = append(append(append(frame, prefix...), data...), '}')
	return retained, frame
}

// writeLoop is the connection's only writer. Each round it sends the waiting
// error frames, then at most one message from every subscription, so no feed
// can make another wait for more than one write.
func (c *conn) writeLoop() {
	defer func() {
		if c.writeTimer != nil {
			c.writeArmed.Store(false)
			c.writeTimer.Stop()
			c.writeTimer = nil
			c.writeArmed = nil
		}
		close(c.done)
	}()
	var buf []byte
	for {
		select {
		case <-c.wake:
		case <-c.ctx.Done():
			return
		}
		for progress := true; progress; {
			progress = false
		drain:
			for {
				select {
				case b := <-c.ctl:
					if !c.write(b) {
						return
					}
					progress = true
				default:
					break drain
				}
			}
			p := c.list.Load()
			if p == nil {
				continue
			}
			for _, s := range *p {
				if reason := s.end.Load(); reason != nil {
					c.finish(s, reason)
					progress = true
					continue
				}
				if data, ok := s.next(); ok {
					if s.dead.Load() {
						continue
					}
					var frame []byte
					buf, frame = assembleFrame(buf, s.prefix, data)
					if !c.write(frame) {
						return
					}
					progress = true
				}
			}
		}
	}
}

// finish ends a subscription its feed ended or that overflowed: the page gets
// the reason, the queued messages are dropped and the feed closes it.
func (c *conn) finish(s *sub, r *endReason) {
	c.mu.Lock()
	if c.subs[s.src] == s {
		delete(c.subs, s.src)
		c.rebuildLocked()
	}
	c.mu.Unlock()
	if s.dead.Swap(true) {
		return
	}
	b, _ := json.Marshal(struct {
		Src   string `json:"src"`
		WS    string `json:"ws,omitempty"`
		Sub   uint64 `json:"sub"`
		Type  string `json:"type"`
		Code  string `json:"code"`
		Error string `json:"error"`
	}{s.src, s.ws, s.id, "error", r.code, r.msg})
	c.write(b)
	c.closeWG.Add(1)
	go func() {
		defer c.closeWG.Done()
		s.inner.Close()
	}()
}

// shutdown runs once the read loop has ended: stop the writer, close every
// subscription and forget the connection.
func (c *conn) shutdown() {
	if c.stopClose != nil {
		c.stopClose()
	}
	c.cancel()
	c.ws.CloseNow()
	<-c.done
	<-c.pingDone
	c.mu.Lock()
	c.closed = true
	subs := make([]*sub, 0, len(c.subs))
	for _, s := range c.subs {
		subs = append(subs, s)
	}
	c.subs = map[string]*sub{}
	c.list.Store(nil)
	c.mu.Unlock()
	for _, s := range subs {
		if !s.dead.Swap(true) {
			s.inner.Close()
		}
	}
	c.closeWG.Wait()
	c.m.mu.Lock()
	delete(c.m.conns, c)
	c.m.mu.Unlock()
}
