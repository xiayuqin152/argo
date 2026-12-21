package browser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"time"
)

// AgentAsk is one pending ask-user as the Agent views see it (B-01): run Run
// waits for the user in tab Tab until Deadline. loomd shows the run as
// waiting with this question, so the sidebar count, the Mac shell's
// notification rules and the menu bar treat it like any other question.
type AgentAsk struct {
	// ID is the question identity. It changes once, when the reminder before
	// the deadline starts, so the shell withdraws the first notice and posts
	// the reminder under the same rules.
	ID       string
	Tab      string
	Message  string
	Started  time.Time
	Deadline time.Time
	Reminder bool
}

// askRemindBefore is how long before its deadline an ask-user is announced
// again. A wait shorter than twice this gets no reminder.
const askRemindBefore = time.Minute

type agentAsk struct {
	id, run, tab, message string
	started, deadline     time.Time
}

func (a agentAsk) remindAt() (time.Time, bool) {
	if a.deadline.Sub(a.started) < 2*askRemindBefore {
		return time.Time{}, false
	}
	return a.deadline.Add(-askRemindBefore), true
}

// AgentAsks lists run's pending ask-user requests, oldest first. It takes only
// askMu: the Agent views call it while holding their own run lock.
func (h *Hub) AgentAsks(run string) []AgentAsk {
	if run == "" {
		return nil
	}
	now := h.now()
	h.askMu.Lock()
	defer h.askMu.Unlock()
	var out []AgentAsk
	for _, a := range h.agentAsks {
		if a.run != run {
			continue
		}
		v := AgentAsk{ID: a.id, Tab: a.tab, Message: a.message, Started: a.started, Deadline: a.deadline}
		if at, ok := a.remindAt(); ok && !now.Before(at) {
			v.Reminder = true
			v.ID += ".remind"
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Started.Equal(out[j].Started) {
			return out[i].Started.Before(out[j].Started)
		}
		return out[i].Tab < out[j].Tab
	})
	return out
}

// OnAsk registers fn, called (without any Hub lock) whenever an Agent's
// pending ask-user starts, reaches its reminder or ends.
func (h *Hub) OnAsk(fn func()) {
	h.askMu.Lock()
	h.askListener = fn
	h.askMu.Unlock()
}

func (h *Hub) askChanged() {
	h.askMu.Lock()
	fn := h.askListener
	h.askMu.Unlock()
	if fn != nil {
		fn()
	}
}

func newAskID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "browser-" + hex.EncodeToString(b[:])
}

// Reserve before dispatch so concurrent callers cannot open a second prompt
// during the round trip to the native host. No page input passes through here.
func (h *Hub) askUser(ctx context.Context, c Caller, tab string, args map[string]any, timeoutMS int64) (any, error) {
	h.mu.Lock()
	if h.asks[tab] {
		h.mu.Unlock()
		return nil, failed("这个标签已有等待中的用户协助请求")
	}
	if _, _, err := h.requireGrantLocked(c.WS); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	// Only the current page owner or grantee may interrupt pending writes.
	if _, err := h.commandPageLocked(c, tab, "ask-user"); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	if h.asks == nil {
		h.asks = map[string]bool{}
	}
	h.asks[tab] = true
	h.cancelInvalidCallsLocked()
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.asks, tab); h.mu.Unlock() }()
	duration := time.Duration(args["timeout"].(float64)) * time.Second
	if timeoutMS > 0 {
		duration = time.Duration(timeoutMS) * time.Millisecond
	}
	if c.Run != "" {
		message, _ := args["message"].(string)
		now := h.now()
		a := agentAsk{id: newAskID(), run: c.Run, tab: tab, message: message, started: now, deadline: now.Add(duration)}
		h.askMu.Lock()
		if h.agentAsks == nil {
			h.agentAsks = map[string]agentAsk{}
		}
		h.agentAsks[tab] = a
		h.askMu.Unlock()
		stop := func() {}
		if at, ok := a.remindAt(); ok {
			stop = h.after(at.Sub(now), h.askChanged)
		}
		defer func() {
			stop()
			h.askMu.Lock()
			if h.agentAsks[tab].id == a.id {
				delete(h.agentAsks, tab)
			}
			h.askMu.Unlock()
			h.askChanged()
		}()
		h.askChanged()
	}
	h.activity(c, tab, "ask-user")
	out, _, _, _, err := h.command(ctx, c, tab, "ask-user", args, duration)
	if err != nil {
		var f *Fault
		if errors.As(err, &f) && (f.Code == "timeout" || f.Code == "tab_not_found" || f.Code == "cancelled") {
			return nil, faultFor("client_unavailable", "浏览器当前不可用：用户协助未完成（"+f.Message+"）")
		}
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	// A client that predates `point` ignores it and says nothing: do not leave
	// the Agent believing the user was shown the control.
	if _, asked := args["point"]; asked {
		if _, said := out["pointed"]; !said {
			out["pointed"], out["pointNote"] = false, "本地 Argo 客户端不认识 point（版本较旧），没有描边"
		}
	}
	return out, nil
}
