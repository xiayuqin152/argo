package mac

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
)

// activity is {type:"macActivity"} for the pages: one when an agent's call
// starts and one (done:true) when it ends, both with the same id. The Mac's
// own echo of a call carries no id; pages count only the paired events.
type activity struct {
	Type       string `json:"type"`
	ID         int64  `json:"id,omitempty"`
	Run        string `json:"run,omitempty"`
	Terminal   string `json:"terminal,omitempty"`
	Op         string `json:"op"`
	Target     string `json:"target,omitempty"`
	At         string `json:"at"`
	Done       bool   `json:"done,omitempty"`
	OK         bool   `json:"ok,omitempty"`
	Effect     string `json:"effect,omitempty"`
	Escalation string `json:"escalation,omitempty"`
	// Device coordinates of a phone tap/swipe, in device pixels. They let an
	// open phone pane show where the Agent acted; other ops leave them nil.
	X  *int `json:"x,omitempty"`
	Y  *int `json:"y,omitempty"`
	X1 *int `json:"x1,omitempty"`
	Y1 *int `json:"y1,omitempty"`
	X2 *int `json:"x2,omitempty"`
	Y2 *int `json:"y2,omitempty"`
}

// hostEvent is {type:"host", connected}: sent first to every page and
// whenever the Mac host connects or goes away.
type hostEvent struct {
	Type      string `json:"type"`
	Connected bool   `json:"connected"`
}

// phoneControlEvent is the aggregate user takeover/control session state.
// Unlike macActivity it has no run: the user, not an Agent, owns this hold.
type phoneControlEvent struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
}

// sub is one page on /api/mac/events. A page that falls behind is dropped
// (it reconnects and gets the host state again).
type sub struct {
	ch    chan []byte
	once  sync.Once
	gone  chan struct{}
	owner string
}

func (s *sub) stop() { s.once.Do(func() { close(s.gone) }) }

func pageControlOwner(r *http.Request) string {
	cookie, err := r.Cookie(auth.CookieName(r.Host))
	if err != nil {
		return ""
	}
	return cookie.Value
}

func (h *Hub) serveEvents(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	ctx := conn.CloseRead(r.Context())
	s := &sub{ch: make(chan []byte, 64), gone: make(chan struct{}), owner: pageControlOwner(r)}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.subs[s] = struct{}{}
	controlHost, controlChanged := h.syncPhoneControlLocked(s.owner, s)
	first, _ := json.Marshal(hostEvent{Type: "host", Connected: h.host != nil})
	// Calls already running come right after: taken under the same lock that
	// makes this page visible to begin/end, so none is missed or doubled.
	running := h.inflightLocked()
	phoneControl := h.phoneControlByOwner[s.owner]
	h.mu.Unlock()
	if controlChanged && controlHost != nil {
		h.syncPhoneControlHost(controlHost)
	}
	defer func() {
		h.mu.Lock()
		delete(h.subs, s)
		controlHost, controlChanged := h.syncPhoneControlLocked(s.owner, nil)
		h.mu.Unlock()
		if controlChanged && controlHost != nil {
			h.syncPhoneControlHost(controlHost)
		}
	}()
	if write(ctx, conn, first) != nil {
		return
	}
	for _, a := range running {
		b, _ := json.Marshal(a.activity)
		if write(ctx, conn, b) != nil {
			return
		}
	}
	if phoneControl {
		b, _ := json.Marshal(phoneControlEvent{Type: "phoneControl", Active: true})
		if write(ctx, conn, b) != nil {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.gone:
			return
		case b := <-s.ch:
			if write(ctx, conn, b) != nil {
				return
			}
		}
	}
}

func write(ctx context.Context, conn *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

// publishLocked sends v to all current subscribers; h.mu is held.
func (h *Hub) publishLocked(v any) {
	b, err := json.Marshal(v)
	if err == nil {
		h.sendLocked(b)
	}
}

// ActivityCoords carries the device coordinates of a phone operation.
type ActivityCoords struct {
	X, Y   *int
	X1, Y1 *int
	X2, Y2 *int
}

// inflightActivity is a started call; host says whether the Mac host is told
// about it (calls the Mac does not run itself, so its menu bar shows them).
type inflightActivity struct {
	activity
	host bool
}

// hostActivity is loomd → host {type:"activity", id, op, done?}: an Agent
// operation the Mac does not execute itself (phone tools go through the adb
// channel's bytes), so the Mac counts it for its 「正在操作」 menu bar state.
type hostActivity struct {
	Type string `json:"type"`
	ID   int64  `json:"id"`
	Op   string `json:"op"`
	Done bool   `json:"done,omitempty"`
}

type hostPhoneControl struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
}

// BeginActivity publishes the start of an Agent operation that loomd runs on
// the user's devices itself (phone tools) and returns its end. Pages see the
// same {type:"macActivity"} pair as for Mac ops; the Mac host is told too.
func (h *Hub) BeginActivity(run, terminal, op, target string, coords ActivityCoords) (end func(ok bool)) {
	start := h.beginActivity(activity{Type: "macActivity", Run: run, Terminal: terminal, Op: op, Target: target,
		X: coords.X, Y: coords.Y, X1: coords.X1, Y1: coords.Y1, X2: coords.X2, Y2: coords.Y2}, true)
	return func(ok bool) {
		done := start
		done.OK = ok
		h.endActivity(done)
	}
}

// SetPhoneControl records one page/session owner's takeover state. A hold is
// effective only while that owner has a live page; other pages and owners are
// independent. The takeover itself still blocks Agent input after page loss.
func (h *Hub) SetPhoneControl(owner string, active bool) {
	h.mu.Lock()
	if h.phoneControlDesired == nil {
		h.phoneControlDesired = map[string]bool{}
	}
	if active {
		h.phoneControlDesired[owner] = true
	} else {
		delete(h.phoneControlDesired, owner)
	}
	hs, changed := h.syncPhoneControlLocked(owner, nil)
	h.mu.Unlock()
	if changed && hs != nil {
		h.syncPhoneControlHost(hs)
	}
}

// syncPhoneControlLocked publishes one owner's effective transition only to
// that owner's pages (except the new subscriber getting an initial snapshot).
// The returned host transition is the deduplicated union of every owner.
func (h *Hub) syncPhoneControlLocked(owner string, except *sub) (*host, bool) {
	if h.phoneControlByOwner == nil {
		h.phoneControlByOwner = map[string]bool{}
	}
	active := false
	if h.phoneControlDesired[owner] {
		for s := range h.subs {
			if s.owner == owner {
				active = true
				break
			}
		}
	}
	beforeOwner := h.phoneControlByOwner[owner]
	beforeGlobal := h.phoneControl
	if active {
		h.phoneControlByOwner[owner] = true
	} else {
		delete(h.phoneControlByOwner, owner)
	}
	global := false
	for _, held := range h.phoneControlByOwner {
		if held {
			global = true
			break
		}
	}
	h.phoneControl = global
	if beforeOwner != active {
		b, _ := json.Marshal(phoneControlEvent{Type: "phoneControl", Active: active})
		for s := range h.subs {
			if s == except || s.owner != owner {
				continue
			}
			select {
			case s.ch <- b:
			default:
				delete(h.subs, s)
				s.stop()
			}
		}
	}
	return h.host, beforeGlobal != global
}

func (h *Hub) syncPhoneControlHost(hs *host) {
	if hs == nil {
		return
	}
	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		return
	}
	defer hs.wmu.Release(1)
	h.mu.Lock()
	active := h.host == hs
	want := h.phoneControl
	h.mu.Unlock()
	if !active || want == hs.sentPhoneControl {
		return
	}
	if err := hs.write(context.Background(), hostPhoneControl{Type: "phoneControl", Active: want}); err == nil {
		hs.sentPhoneControl = want
	}
}

func (h *Hub) sendHostActivityStart(hs *host, a hostActivity) {
	if hs == nil {
		return
	}
	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		return
	}
	defer hs.wmu.Release(1)
	h.mu.Lock()
	active := h.host == hs
	_, stillInflight := h.inflight[a.ID]
	h.mu.Unlock()
	if !active || !stillInflight || hs.sentActivity[a.ID] {
		return
	}
	if err := hs.write(context.Background(), a); err == nil {
		hs.sentActivity[a.ID] = true
	}
}

func (h *Hub) sendHostActivityDone(hs *host, done ...hostActivity) {
	if hs == nil || len(done) == 0 {
		return
	}
	if err := hs.wmu.Acquire(context.Background(), 1); err != nil {
		return
	}
	defer hs.wmu.Release(1)
	h.mu.Lock()
	active := h.host == hs
	h.mu.Unlock()
	if !active {
		return
	}
	for _, a := range done {
		if !hs.sentActivity[a.ID] {
			continue
		}
		if err := hs.write(context.Background(), a); err != nil {
			break
		}
		delete(hs.sentActivity, a.ID)
	}
}

// EndRunActivity pairs every still-open operation of an Agent run with its
// terminal-close event. The operation's own later completion is then a no-op.
func (h *Hub) EndRunActivity(run string) {
	if run == "" {
		return
	}
	h.mu.Lock()
	at := now()
	var hostDone []hostActivity
	for id, started := range h.inflight {
		if started.Run != run {
			continue
		}
		done := started.activity
		done.At, done.Done = at, true
		delete(h.inflight, id)
		b, _ := json.Marshal(done)
		h.sendLocked(b)
		if started.host {
			hostDone = append(hostDone, hostActivity{Type: "activity", ID: id, Op: done.Op, Done: true})
		}
	}
	hs := h.host
	h.mu.Unlock()
	h.sendHostActivityDone(hs, hostDone...)
}

func (h *Hub) beginActivity(a activity, toHost bool) activity {
	a.At = now()
	h.mu.Lock()
	h.actID++
	a.ID = h.actID
	h.inflight[a.ID] = inflightActivity{activity: a, host: toHost}
	b, _ := json.Marshal(a)
	h.sendLocked(b)
	hs := h.host
	h.mu.Unlock()
	if toHost && hs != nil {
		// A host that connects later gets it from serveHost's snapshot instead.
		h.sendHostActivityStart(hs, hostActivity{Type: "activity", ID: a.ID, Op: a.Op})
	}
	return a
}

func (h *Hub) endActivity(a activity) {
	a.At, a.Done = now(), true
	h.mu.Lock()
	started, ok := h.inflight[a.ID]
	if !ok {
		h.mu.Unlock()
		return // EndRunActivity already paired it with the run's terminal close.
	}
	delete(h.inflight, a.ID)
	b, _ := json.Marshal(a)
	h.sendLocked(b)
	hs := h.host
	h.mu.Unlock()
	if ok && started.host && hs != nil {
		h.sendHostActivityDone(hs, hostActivity{Type: "activity", ID: a.ID, Op: a.Op, Done: true})
	}
}

// inflightLocked lists the running calls in start order; h.mu is held.
func (h *Hub) inflightLocked() []inflightActivity {
	list := make([]inflightActivity, 0, len(h.inflight))
	for _, a := range h.inflight {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	return list
}

// sendFromHost broadcasts raw to page subscribers only while hs is still the
// active host, atomically under h.mu with serveHost's host replacement.
func (h *Hub) sendFromHost(hs *host, raw []byte) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.host != hs {
		return false
	}
	h.sendLocked(append([]byte(nil), raw...))
	return true
}

func (h *Hub) sendLocked(b []byte) {
	for s := range h.subs {
		select {
		case s.ch <- b:
		default:
			delete(h.subs, s)
			s.stop()
		}
	}
}
