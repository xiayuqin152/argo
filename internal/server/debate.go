package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"loom/internal/agent/state"
	"loom/internal/debate"
	"loom/internal/events"
	"loom/internal/workspace"
)

// The adversarial review (对抗审阅). An author Agent and a read-only reviewer
// Agent argue over the author's changes in two real terminals side by side;
// loomd only relays: when one side's turn ends it reads that side's last
// answer from the native transcript, and writes it, prefixed, to the other.
// The records, marks and stop conditions are internal/debate; this file is the
// engine that drives them, debate_side.go reads and writes the sides and
// debate_api.go is the HTTP surface.

// debateEvery is how often the engine looks at the active debates.
const debateEvery = 1500 * time.Millisecond

type debateHub struct {
	s     *Server
	store *debate.Store

	mu      sync.Mutex
	locks   keyedLocks           // one step or user action per debate at a time
	held    map[string]string    // debate → why the relay waits now (memory only)
	gone    map[string]time.Time // debate+role → first time the side was missing
	tokens  map[string]time.Time // debate → last measurement
	subs    map[*debateSub]bool
	ctx     context.Context
	cancel  context.CancelFunc
	stop    chan struct{}
	started bool
	closed  bool
	wg      sync.WaitGroup
}

func newDebateHub(s *Server) (*debateHub, error) {
	ctx, cancel := context.WithCancel(s.ctx)
	h := &debateHub{
		s: s, held: map[string]string{},
		gone: map[string]time.Time{}, tokens: map[string]time.Time{},
		subs: map[*debateSub]bool{}, ctx: ctx, cancel: cancel, stop: make(chan struct{}),
	}
	store, err := debate.Open(h.publish)
	if err != nil {
		cancel()
		return nil, err
	}
	h.store = store
	return h, nil
}

func (h *debateHub) close() {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.stop)
		h.cancel()
	}
	h.mu.Unlock()
	h.wg.Wait()
	h.store.Close()
}

// lock serialises everything that changes one debate: an engine step and a
// user's action never interleave their reads and writes.
func (h *debateHub) lock(id string) func() {
	return h.locks.lock(id)
}

func (h *debateHub) tryLock(id string) (func(), bool) {
	return h.locks.tryLock(id)
}

func (h *debateHub) setHeld(id, why string) {
	h.mu.Lock()
	changed := h.held[id] != why
	if why == "" {
		delete(h.held, id)
	} else {
		h.held[id] = why
	}
	h.mu.Unlock()
	if changed {
		if d, ok := h.store.Get(id); ok {
			h.publish(d)
		}
	}
}

func (h *debateHub) heldOf(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held[id]
}

func (s *Server) debate() *debateHub {
	s.debatesMu.RLock()
	h := s.debates
	s.debatesMu.RUnlock()
	return h
}

func (s *Server) setDebates(h *debateHub) {
	s.debatesMu.Lock()
	s.debates = h
	s.debatesMu.Unlock()
}

// StartDebates runs the engine. Like the other engines it is started by the
// daemon's wiring, so plain HTTP tests do not poll in the background.
func (s *Server) StartDebates() {
	h := s.debate()
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed || h.started {
		h.mu.Unlock()
		return
	}
	h.started = true
	h.wg.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.wg.Done()
		tick := time.NewTicker(s.timing.DebateEvery)
		defer tick.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-h.ctx.Done():
				return
			case <-tick.C:
				h.tick()
			}
		}
	}()
}

// tick is one look at every debate that moves.
func (h *debateHub) tick() {
	for _, id := range h.store.BusyIDs() {
		if h.ctx.Err() != nil {
			return
		}
		h.stepMode(id, true)
	}
}

// step advances one debate by at most one action.
func (h *debateHub) step(id string) {
	h.stepMode(id, false)
}

func (h *debateHub) stepMode(id string, nonBlocking bool) {
	if h.ctx.Err() != nil {
		return
	}
	var unlock func()
	if nonBlocking {
		var ok bool
		unlock, ok = h.tryLock(id)
		if !ok {
			return
		}
	} else {
		unlock = h.lock(id)
	}
	defer unlock()
	if h.ctx.Err() != nil {
		return
	}
	d, ok := h.store.Get(id)
	if !ok || !d.Busy() {
		return
	}
	ctx, cancel := context.WithTimeout(h.ctx, 20*time.Second)
	defer cancel()
	now := time.Now()
	err := h.advance(ctx, d, now)
	var gone goneError
	switch {
	case err == nil:
		h.clearGone(d.ID)
	case errors.As(err, &gone):
		h.sideGone(d, gone.role, now)
	default:
		h.setHeld(d.ID, "读取失败："+err.Error())
	}
}

type goneError struct{ role string }

func (goneError) Error() string { return errDebateGone.Error() }

func (h *debateHub) clearGone(id string) {
	h.mu.Lock()
	delete(h.gone, id+"/author")
	delete(h.gone, id+"/reviewer")
	h.mu.Unlock()
}

// sideGone marks the debate interrupted once a side stayed missing past the
// grace; until then the status bar says it waits.
func (h *debateHub) sideGone(d debate.Debate, role string, now time.Time) {
	key := d.ID + "/" + role
	h.mu.Lock()
	first, ok := h.gone[key]
	if !ok {
		h.gone[key], first = now, now
	}
	h.mu.Unlock()
	if now.Sub(first) < h.s.timing.DebateGrace {
		h.setHeld(d.ID, roleName(role)+"的终端暂时读不到，正在等它恢复")
		return
	}
	var dropErr error
	if d.Status != debate.StatusStopped {
		if out := d.Awaiting(); out != nil && d.Side(out.To).Run != "" {
			dropErr = h.dropQueued(d.Side(out.To).Run, d.Marker(out.Seq))
		}
	}
	if _, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		if x.Status == debate.StatusStopped {
			// Only an undelivered ruling is dropped; the debate is over.
			for i := range x.Outs {
				if !x.Outs[i].Sent && x.Outs[i].To == role {
					x.Outs[i].Sent, x.Outs[i].Done, x.Outs[i].Text = true, true, ""
				}
			}
			return nil
		}
		x.Status = debate.StatusInterrupted
		x.Notice = roleName(role) + "的终端已关闭、CLI 已退出或原会话已切换，对抗审阅中断；已有的争议清单保留"
		if dropErr != nil {
			x.Notice += "（撤回排队消息失败：" + dropErr.Error() + "）"
			x.Say(now, "中断：%s不在了（撤回排队消息失败：%v）", roleName(role), dropErr)
		} else {
			x.Say(now, "中断：%s不在了", roleName(role))
		}
		return nil
	}); err != nil {
		h.setHeld(d.ID, "保存失败："+err.Error())
		return
	}
	h.clearGone(d.ID)
	h.setHeld(d.ID, "")
}

func (h *debateHub) advance(ctx context.Context, d debate.Debate, now time.Time) error {
	if d.Status == debate.StatusPaused {
		h.setHeld(d.ID, "")
		return nil
	}
	if d.Status == debate.StatusRunning {
		// A message that starts a round is checked against the budget with a
		// fresh measurement: the budget is what stops a debate before the
		// next round is paid for.
		h.watchTokens(d, now, d.Config.TokenBudget > 0 && d.Pending() != nil)
		if cur, ok := h.store.Get(d.ID); ok && cur.OverBudget() {
			return h.finish(cur, debate.StopTokenBudget, "", now)
		}
	}
	if o := d.Pending(); o != nil {
		return h.send(d, *o, now)
	}
	if d.Status == debate.StatusStopped {
		return nil
	}
	if o := d.Awaiting(); o != nil {
		return h.collect(ctx, d, *o, now)
	}
	if d.Closing != "" {
		return h.finish(d, d.Closing, "", now)
	}
	h.setHeld(d.ID, "")
	return nil
}

// watchTokens measures both sides now and then; the numbers feed the budget
// and the status bar without writing the record.
func (h *debateHub) watchTokens(d debate.Debate, now time.Time, force bool) {
	h.mu.Lock()
	last := h.tokens[d.ID]
	due := force || now.Sub(last) >= h.s.timing.DebateTokens
	if due {
		h.tokens[d.ID] = now
	}
	h.mu.Unlock()
	if !due {
		return
	}
	a, r := h.measure(d)
	h.store.SetTokens(d.ID, a, r)
}

// send writes the first unsent message.
func (h *debateHub) send(d debate.Debate, o debate.Out, now time.Time) error {
	sent, hold, err := h.deliver(d, o)
	if err != nil {
		if errors.Is(err, errDebateGone) {
			return goneError{role: o.To}
		}
		return err
	}
	if !sent {
		h.setHeld(d.ID, hold)
		return nil
	}
	h.clearGone(d.ID)
	h.setHeld(d.ID, "")
	_, err = h.store.Update(d.ID, func(x *debate.Debate) error {
		for i := range x.Outs {
			if x.Outs[i].Seq == o.Seq {
				x.Outs[i].Sent, x.Outs[i].SentAt, x.Outs[i].Text = true, now, ""
				if !x.Outs[i].Expect {
					x.Outs[i].Done = true
				}
			}
		}
		return nil
	})
	return err
}

// collect reads the reply a sent message is waiting for and, once it is
// complete, acts on it.
func (h *debateHub) collect(ctx context.Context, d debate.Debate, o debate.Out, now time.Time) error {
	text, ready, hold, err := h.reply(ctx, d, o, now)
	if err != nil {
		if errors.Is(err, errDebateGone) {
			return goneError{role: o.To}
		}
		if errors.Is(err, errAnswerGone) || errors.Is(err, errAnswerLarge) {
			// The answer cannot be read back: keep waiting visibly instead of
			// guessing; the user reads it in the terminal and may stop.
			h.setHeld(d.ID, roleName(o.To)+"的回复读不出来（"+err.Error()+"）")
			return nil
		}
		return err
	}
	h.clearGone(d.ID)
	if !ready {
		h.setHeld(d.ID, hold)
		return nil
	}
	h.setHeld(d.ID, "")
	return h.process(d, o, text, now)
}

// process folds a completed reply into the debate and decides what is next.
func (h *debateHub) process(d debate.Debate, o debate.Out, text string, now time.Time) error {
	h.watchTokens(d, now, true)
	_, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		for i := range x.Outs {
			if x.Outs[i].Seq == o.Seq {
				x.Outs[i].Done = true
			}
		}
		if o.Kind == debate.OutBrief {
			x.Brief, x.BriefBy, x.Status = text, "author", debate.StatusBriefReady
			x.Say(now, "作者交出了决策简报，等你确认")
			return nil
		}
		x.StepReply(o.To, text, now)
		return nil
	})
	return err
}

// finish ends the debate; whatever is still unsent is dropped (a ruling's
// messages are queued after the stop).
func (h *debateHub) finish(d debate.Debate, reason, detail string, now time.Time) error {
	h.watchTokens(d, now, true)
	// The relay still waiting in a managed side's queue goes with it.
	// If withdrawing fails (e.g. corrupt queue.json), still transition to
	// StatusStopped: queueHold blocks delivery once stopped is persisted.
	var dropErr error
	if o := d.Awaiting(); o != nil {
		if side := d.Side(o.To); side.Run != "" {
			dropErr = h.dropQueued(side.Run, d.Marker(o.Seq))
		}
	}
	if reason != debate.StopConclusion && reason != debate.StopQuiet && d.Author.Run != "" {
		for i := len(d.Outs) - 1; i >= 0; i-- {
			if o := d.Outs[i]; o.Kind == debate.OutClosing && o.Sent {
				dropErr = errors.Join(dropErr, h.dropQueued(d.Author.Run, d.Marker(o.Seq)))
				break
			}
		}
	}
	_, err := h.store.Update(d.ID, func(x *debate.Debate) error {
		if x.Status == debate.StatusStopped {
			return nil
		}
		x.Finish(now, reason, detail)
		x.Closing = ""
		for i := range x.Outs {
			if !x.Outs[i].Sent {
				x.Outs[i].Sent, x.Outs[i].Done, x.Outs[i].Text = true, true, ""
			}
		}
		if dropErr != nil {
			msg := "撤回排队消息失败：" + dropErr.Error()
			if x.Notice == "" {
				x.Notice = msg
			} else {
				x.Notice += "（" + msg + "）"
			}
			x.Say(now, "撤回排队消息失败：%v", dropErr)
		}
		return nil
	})
	if err == nil {
		h.clearGone(d.ID)
		h.setHeld(d.ID, "")
	}
	return err
}

// ---------- the window feed ----------

type debateSub struct {
	hub    *debateHub
	sink   events.Sink
	drafts map[string]bool // only IDs, never the user's draft text
}

func (s *debateSub) Close() { s.hub.mu.Lock(); delete(s.hub.subs, s); s.hub.mu.Unlock() }
func (s *debateSub) Inbound(raw json.RawMessage) {
	var body struct {
		Drafts []string `json:"drafts"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Drafts) > 256 {
		return
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.drafts = make(map[string]bool, len(body.Drafts))
	for _, id := range body.Drafts {
		s.drafts[id] = true
	}
}

func (h *debateHub) hasDraft(terminal string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if sub.drafts[terminal] {
			return true
		}
	}
	return false
}

// pageDraftHold is shared by automatic terminal input and the managed queue.
// Presence comes from every open page; it contains no draft text.
func (s *Server) pageDraftHold(terminal string) string {
	if d := s.debate(); d != nil && d.hasDraft(terminal) {
		return "页面输入框里有你还没发出的草稿；发出或清空后再自动送达"
	}
	return ""
}

type debateFeed struct{ hub *debateHub }

func (f debateFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	sub := &debateSub{hub: f.hub, sink: sink}
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	if f.hub.closed {
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	for _, d := range f.hub.store.List("") {
		b, _ := json.Marshal(f.hub.viewLocked(d))
		sink.Send(b)
	}
	f.hub.subs[sub] = true
	return sub, nil
}

// publish tells every window about a changed debate.
func (h *debateHub) publish(d debate.Debate) {
	if d.Status == debate.StatusStopped && h.s != nil && h.s.agents != nil {
		// The Mac's attention snapshot lists rulings still owed.
		h.s.agents.publish(agentEvent{External: true})
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !d.Active() {
		delete(h.tokens, d.ID)
	}
	if len(h.subs) == 0 {
		return
	}
	b, _ := json.Marshal(h.viewLocked(d))
	for s := range h.subs {
		s.sink.Send(b)
	}
}

// debateView is a debate as the page and the CLI read it.
type debateView struct {
	debate.Debate
	Summary debate.Summary `json:"summary"`
	// Turn is who the relay waits for: the side a message is about to be
	// written to, or whose reply is awaited. Empty when nothing is.
	Turn string `json:"turn,omitempty"`
	// Held says why the relay waits now (the user's draft, a dialog, an
	// error); empty when it simply waits for the answer.
	Held string `json:"held,omitempty"`
	// Tokens is both sides together.
	TokensTotal int64 `json:"tokensTotal"`
	// ReasonText is the sentence for the stop reason.
	ReasonText string `json:"reasonText,omitempty"`
}

func (h *debateHub) view(d debate.Debate) debateView {
	return viewWithHeld(d, h.heldOf(d.ID))
}

func (h *debateHub) viewLocked(d debate.Debate) debateView {
	return viewWithHeld(d, h.held[d.ID])
}

func viewWithHeld(d debate.Debate, held string) debateView {
	v := debateView{Debate: d, Summary: d.Summarize(), Held: held, TokensTotal: d.Tokens()}
	outs := make([]debate.Out, len(d.Outs))
	copy(outs, d.Outs)
	for i := range outs {
		outs[i].Text = "" // the page never needs the relayed text
	}
	v.Outs = outs
	if o := d.Pending(); o != nil {
		v.Turn = o.To
	} else if o := d.Awaiting(); o != nil {
		v.Turn = o.To
	}
	if d.Stop != nil {
		v.ReasonText = debate.ReasonText(d.Stop.Reason)
	}
	return v
}

// debateAttention is what the Mac shell is told about finished debates that
// still wait for the user's ruling: one waiting entry and one question per
// debate, through the path of an Agent that waits. The question's id carries
// the stop time, so the shell notifies once; it is gone when the user has
// ruled on every disputed item.
func (s *Server) debateAttention() ([]attentionAgent, []attentionQuestion) {
	return s.debateAttentionWith(nil)
}

func (s *Server) debateAttentionWith(wsMap map[string]workspace.Workspace) ([]attentionAgent, []attentionQuestion) {
	var agents []attentionAgent
	var questions []attentionQuestion
	dh := s.debate()
	if dh == nil {
		return nil, nil
	}
	for _, d := range dh.store.List("") {
		if d.Status != debate.StatusStopped || d.Stop == nil {
			continue
		}
		disputed := d.Summarize().Disputed
		if len(disputed) == 0 {
			continue
		}
		wsName, notify := s.attentionWSLookup(wsMap, d.WS, "")
		run := "debate:" + d.ID
		text := fmt.Sprintf("对抗审阅结束（%s），%d 条争议待你裁决", debate.ReasonText(d.Stop.Reason), len(disputed))
		agents = append(agents, attentionAgent{Run: run, Terminal: d.Author.Terminal, WS: d.WS, Workspace: wsName,
			Title: "对抗审阅", Label: "对抗审阅", Profile: d.Author.Name, State: state.Waiting, StateText: "待你裁决",
			StateStartedAt: d.Stop.At, Created: d.Created, Notify: notify, NotifyNewWaiting: true, Unread: true})
		questions = append(questions, attentionQuestion{Unread: true, Run: run, Terminal: d.Author.Terminal, WS: d.WS, Workspace: wsName,
			Title: "对抗审阅", QuestionID: fmt.Sprintf("%s:%d", run, d.Stop.At.UnixNano()), At: d.Stop.At,
			Kind: "question", Question: text, Options: []string{}, TerminalOnly: "请在 Argo 页面的对抗审阅标签里裁决"})
	}
	return agents, questions
}
