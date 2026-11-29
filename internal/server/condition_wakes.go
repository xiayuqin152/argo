package server

// Durable waits observe existing Argo terminals. They never execute a command.
import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

const conditionSource = "condition"

// Condition is a value: wake snapshots and receipt comparisons stay immutable.
// Source identity is terminalWake.Origin; this is the observed target only.
type wakeCondition struct {
	Terminal   string                `json:"terminal"`
	Workspace  string                `json:"workspace"`
	Created    time.Time             `json:"created"`
	PID        int                   `json:"pid"`
	Start      string                `json:"start,omitempty"`
	Agent      terminalAgentIdentity `json:"agent,omitzero"`
	Kind       string                `json:"kind"`
	Deadline   time.Time             `json:"deadline"`
	ResolvedAt time.Time             `json:"resolvedAt,omitzero"`
	Outcome    string                `json:"outcome,omitempty"`
	Pattern    string                `json:"pattern,omitempty"`
	Since      int64                 `json:"since,omitempty"` // registration boundary, never caller supplied
	Offset     int64                 `json:"offset,omitempty"`
	Context    string                `json:"context,omitempty"` // masked whole lines, at most waitContext
	PendingEnd int64                 `json:"pendingEnd,omitempty"`
	PendingAt  time.Time             `json:"pendingAt,omitzero"`
	Content    [32]byte              `json:"content"`
}

type conditionRequest struct {
	Terminal  string `json:"terminal"`
	Kind      string `json:"kind"`
	MaxWaitMS int64  `json:"maxWaitMs"`
	Pattern   string `json:"pattern,omitempty"`
}

func (s *Server) conditionIdentity(info ptyd.Info) terminalAgentIdentity {
	if m := agentOf(info); m != nil {
		if man, err := s.agents.manifest(m.Run); err == nil {
			return managedOrigin(man)
		}
	} else if u := s.unmanagedOf(info); u != nil {
		return u.identity
	}
	return terminalAgentIdentity{}
}

func (s *Server) postConditionWake(w http.ResponseWriter, r *http.Request, text string, p conditionRequest) {
	if p.MaxWaitMS < 1000 || p.MaxWaitMS > int64(laterMax/time.Millisecond) {
		fail(w, invalid("--max 必填，范围 1s–7d"))
		return
	}
	if p.Kind != "exit" && p.Kind != "idle" && p.Kind != "text" {
		fail(w, invalid("条件只支持 exit / idle / text:<RE2>"))
		return
	}
	if err := validateConditionPattern(p.Kind, p.Pattern); err != nil {
		fail(w, err)
		return
	}
	source, err := s.PTY.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	source = s.resolveExternalTerminal(source, "")
	target, err := s.PTY.Get(p.Terminal)
	if err == nil {
		target = s.resolveExternalTerminal(target, source.WS)
	}
	if err != nil || target.WS != source.WS || source.WS == "" {
		writeError(w, http.StatusForbidden, errors.New("条件目标必须是本主机同工作区的终端"))
		return
	}
	var origin terminalAgentIdentity
	if m := agentOf(source); m != nil {
		origin, err = s.captureManagedOrigin(m.Run)
	} else {
		origin, err = s.captureTerminalOrigin(source.ID, cliCallerFrom(r.Context()).Peer)
	}
	if err != nil {
		fail(w, err)
		return
	}
	observed := s.conditionIdentity(target)
	if p.Kind == "idle" && !observed.Valid() {
		fail(w, invalid("idle 条件需要已绑定原生会话的 Agent 终端"))
		return
	}
	now := time.Now().UTC()
	c := wakeCondition{Terminal: target.ID, Workspace: source.WS, Created: target.Created.UTC(), PID: target.PID, Start: providers.ProcessStart(target.PID), Agent: observed, Kind: p.Kind, Deadline: now.Add(time.Duration(p.MaxWaitMS) * time.Millisecond)}
	if p.Kind == "text" {
		c.Pattern = p.Pattern
		if err := s.startConditionText(&c, now); err != nil {
			fail(w, err)
			return
		}
	}
	it, err := s.wakes.addCondition(source.ID, origin, text, c, now)
	if err != nil {
		queueFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

func conditionPending(it terminalWake) bool {
	return it.Status == "observing" || it.Status == "pending" || it.Status == "dispatching"
}

// Lock order: wake.writeMu -> run queue.mu. Ordinary queue additions only
// read wake.mu, so concurrent timed/conditional additions share one budget.
func (h *terminalWakes) addCondition(id string, origin terminalAgentIdentity, text string, c wakeCondition, now time.Time) (terminalWake, error) {
	text, err := checkQueueText(text)
	if err != nil {
		return terminalWake{}, err
	}
	if !origin.Valid() {
		return terminalWake{}, errWakeOrigin
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	var q *runQueue
	if origin.Run != "" {
		q, err = h.s.queue.get(origin.Run)
		if err != nil {
			return terminalWake{}, err
		}
		defer h.s.queue.release(origin.Run, q)
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.laterErr != "" {
			return terminalWake{}, invalid("%s", q.laterErr)
		}
	}
	items, err := h.snapshot()
	if err != nil {
		return terminalWake{}, err
	}
	n := 0
	for _, it := range items {
		if it.Terminal == id && conditionPending(it) && (it.Source == "wake" || it.Source == conditionSource) {
			n++
		}
	}
	if q != nil {
		n += len(q.doc.Items) + len(q.later)
	}
	if n >= agentPendingMax {
		return terminalWake{}, invalid("Agent 待发消息最多 %d 条", agentPendingMax)
	}
	it := terminalWake{ID: "cw-" + queueID(), Terminal: id, Origin: origin, Text: text, Source: conditionSource, CreatedAt: now, Status: "observing", Condition: c}
	it.Condition.Content = conditionContent(it)
	if err := h.save(append(items, it), now); err != nil {
		return terminalWake{}, err
	}
	h.changed(id)
	return it, nil
}

func (h *terminalWakes) conditionCount(run string) int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, it := range h.items {
		if it.Origin.Run == run && it.Source == conditionSource && conditionPending(it) {
			n++
		}
	}
	return n
}

// Source can be busy, but its terminal/workspace/native identity must remain
// the one that created the wait. Target replacement ends observation too.
func (s *Server) conditionSource(it terminalWake, ready bool) error {
	if it.Condition.Content != conditionContent(it) {
		return errConditionContent
	}
	info, err := s.PTY.Get(it.Terminal)
	if err != nil || !info.Alive {
		return errWakeClosed
	}
	info = s.resolveExternalTerminal(info, it.Condition.Workspace)
	if info.WS != it.Condition.Workspace || !it.Origin.Matches(s.conditionIdentity(info)) {
		return errWakeOrigin
	}
	if !ready {
		return nil
	}
	if m := agentOf(info); m != nil {
		v, err := s.agents.team(m.Run, info.ID)
		if err != nil {
			return err
		}
		if v.State != state.Done || len(v.Asks) > 0 {
			return errHeld{"源 Agent 正忙或在等你，条件结果继续等待"}
		}
		q, t, _, err := s.queueOf(m.Run)
		if err != nil {
			return err
		}
		defer s.queue.release(m.Run, q)
		q.mu.Lock()
		why := userFirst(q, t, time.Now())
		held := q.heldNow()
		q.mu.Unlock()
		if held || why != "" {
			return errHeld{"先处理源 Agent 已有的消息或打断，条件结果继续等待"}
		}
	} else if u := s.unmanagedOf(info); u == nil || u.State != "done" || u.Ask != nil {
		return errHeld{"源 Agent 正忙或在等你，条件结果继续等待"}
	}
	if !s.composerIdle(info.ID, model.Profile{Engine: it.Origin.Engine}) {
		return errHeld{"源 Agent 输入框有内容或对话框，条件结果继续等待"}
	}
	return nil
}

func conditionResolved(it *terminalWake, outcome string, now time.Time) {
	it.Condition.Outcome, it.Condition.ResolvedAt = outcome, now.UTC()
	it.Status, it.NotBefore, it.Reason = "pending", now.UTC(), ""
}

func (h *terminalWakes) advanceConditions(now time.Time) {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return
	}
	// One target read/state reconstruction per pass, shared by all its waits.
	type observed struct {
		info     ptyd.Info
		identity terminalAgentIdentity
		start    string
		idle     bool
		err      error
		text     *conditionReplay
		textErr  error
	}
	targets := map[string]observed{}
	textFrom := map[string]int64{}
	for _, it := range items {
		c := it.Condition
		if it.Source == conditionSource && it.Status == "observing" && c.Kind == "text" {
			if from, ok := textFrom[c.Terminal]; !ok || c.Offset < from {
				textFrom[c.Terminal] = c.Offset
			}
		}
	}
	changed := map[string]bool{}
	for i := range items {
		it := &items[i]
		if it.Source != conditionSource || !conditionPending(*it) {
			continue
		}
		before := *it
		switch {
		case it.Status == "dispatching":
			it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), "上次投递被中断，未自动重发；请查看原终端"
		case !it.Condition.ResolvedAt.IsZero() && !now.Before(it.Condition.ResolvedAt.Add(terminalWakeHistoryTTL)):
			it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), "条件结果等待源 Agent 已满 7 天，已停止投递"
		case it.Condition.Content != conditionContent(*it):
			it.Status, it.FinishedAt, it.Reason = "cancelled", now.UTC(), errConditionContent.Error()
			it.Condition.Context = ""
		case h.s.conditionSource(*it, false) != nil:
			it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), errWakeOrigin.Error()
		case it.Status != "observing":
		case !now.Before(it.Condition.Deadline):
			conditionResolved(it, "timeout", now)
		default:
			c := it.Condition
			o, ok := targets[c.Terminal]
			if !ok {
				o.info, o.err = h.s.PTY.Get(c.Terminal)
				if o.err == nil {
					o.info = h.s.resolveExternalTerminal(o.info, c.Workspace)
					if o.info.Alive {
						o.identity = h.s.conditionIdentity(o.info)
						o.start = providers.ProcessStart(o.info.PID)
					}
					if o.info.Alive && o.identity.Valid() {
						v := h.s.terminalView(o.info)
						st, idle, _ := terminalIdle(v)
						o.idle = idle && st != "waiting" && st != "error" && (v.Agent == nil || v.Agent.Ask == nil && v.Agent.View.State == state.Done) && (v.Unmanaged == nil || v.Unmanaged.Ask == nil)
					}
				}
				targets[c.Terminal] = o
			}
			switch {
			case o.err != nil:
				if ptyd.NotFound(o.err) {
					conditionResolved(it, "removed", now)
				} // transient reads remain bounded by deadline
			case o.info.WS != c.Workspace || !o.info.Created.Equal(c.Created) || (o.info.Alive && (o.info.PID != c.PID || c.Start != "" && o.start != "" && o.start != c.Start)) || o.info.Alive && c.Agent.Valid() && !c.Agent.Matches(o.identity):
				conditionResolved(it, "replaced", now)
			case c.Kind == "text":
				if o.text == nil {
					r, err := h.s.readConditionReplay(c.Terminal, textFrom[c.Terminal], readMaxBytes)
					o.text, o.textErr = &r, err
					targets[c.Terminal] = o
				}
				if errors.Is(o.textErr, errConditionGap) {
					conditionResolved(it, "gap", now)
				} else if o.textErr == nil {
					if outcome := scanConditionText(&it.Condition, *o.text, now); outcome != "" {
						conditionResolved(it, outcome, now)
					} else if !o.info.Alive && !o.text.more {
						conditionResolved(it, "exited", now)
					}
				}
			case !o.info.Alive:
				if c.Kind == "exit" {
					conditionResolved(it, "met", now)
				} else {
					conditionResolved(it, "exited", now)
				}
			case c.Kind == "idle" && o.idle:
				conditionResolved(it, "met", now)
			}
		}
		if it.Status == "observing" {
			it.Condition.Content = conditionContent(*it)
		}
		if *it != before {
			changed[it.Terminal] = true
		}
	}
	if len(changed) == 0 {
		return
	}
	if err := h.save(items, now); err != nil {
		log.Printf("condition wakes: %v", err)
		return
	}
	for id := range changed {
		h.changed(id)
	}
}

func conditionMessage(it terminalWake) string {
	status := map[string]string{"met": "条件已满足", "timeout": "等待超时", "exited": "目标已退出，条件未满足", "removed": "目标终端已关闭", "replaced": "目标终端或会话已更换", "gap": "输出不连续或超过安全缓冲，已停止观察", "invalid": "条件正则不可用，已停止观察"}[it.Condition.Outcome]
	return fmt.Sprintf("[Argo 条件] %s（terminal:%s %s）：%s", status, it.Condition.Terminal, it.Condition.Kind, it.Text)
}

// One host-wide subscription while observing, plus one bounded fallback for
// unmanaged idle/deadlines. No per-wake goroutine and no shell execution.
type conditionHub struct {
	s      *Server
	kickCh chan struct{}
}

func newConditionHub(s *Server) *conditionHub {
	return &conditionHub{s: s, kickCh: make(chan struct{}, 1)}
}
func (c *conditionHub) kick() {
	select {
	case c.kickCh <- struct{}{}:
	default:
	}
}
func (c *conditionHub) loop() {
	streams := map[string]*conditionOutput{}
	var events <-chan ptyd.Event
	var stopPTY context.CancelFunc
	var stopAgents func()
	var subRetryAfter time.Time
	defer func() {
		for _, out := range streams {
			out.stream.Close()
		}
		if stopPTY != nil {
			stopPTY()
		}
		if stopAgents != nil {
			stopAgents()
		}
	}()
	for {
		c.s.wakes.advanceConditions(time.Now())
		items, _ := c.s.wakes.snapshot()
		c.syncText(items, streams)
		observing := false
		var next time.Time
		for _, it := range items {
			if it.Source != conditionSource || !conditionPending(it) {
				continue
			}
			at := it.Condition.ResolvedAt.Add(terminalWakeHistoryTTL)
			if it.Status == "observing" {
				observing = true
				at = it.Condition.Deadline
			}
			if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		wantPTY := observing || (c.s.PTY != nil && c.s.PTY.SupportsDocEvents())
		if wantPTY && stopPTY == nil {
			now := time.Now()
			if !subRetryAfter.IsZero() && now.Before(subRetryAfter) {
				if next.IsZero() || subRetryAfter.Before(next) {
					next = subRetryAfter
				}
			} else {
				ctx, cancel := context.WithCancel(c.s.ctx)
				ch, err := c.s.PTY.Subscribe(ctx)
				if err != nil {
					cancel()
					if observing {
						log.Printf("condition subscription: %v", err)
					}
					subRetryAfter = time.Now().Add(time.Second)
					if next.IsZero() || subRetryAfter.Before(next) {
						next = subRetryAfter
					}
				} else {
					events, stopPTY = ch, cancel
					subRetryAfter = time.Time{}
				}
			}
		} else if !wantPTY && stopPTY != nil {
			stopPTY()
			stopPTY = nil
			events = nil
		}
		if observing && stopAgents == nil {
			stopAgents = c.s.OnAgentState(func(_, _, _ string, _ time.Time) { c.kick() })
		} else if !observing && stopAgents != nil {
			stopAgents()
			stopAgents = nil
		}
		var timer *time.Timer
		var alarm <-chan time.Time
		if !next.IsZero() {
			d := max(time.Until(next), time.Millisecond)
			if observing {
				d = min(d, time.Second)
			}
			timer = time.NewTimer(d)
			alarm = timer.C
		}
		select {
		case <-c.s.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-c.kickCh:
		case ev, ok := <-events:
			if !ok {
				if stopPTY != nil {
					stopPTY()
				}
				stopPTY = nil
				events = nil
				subRetryAfter = time.Now().Add(250 * time.Millisecond)
			} else if ev.Type == "title" && ev.Source == "herdr-app" {
				c.s.applyHerdrAppTitleEvent(ev)
			}
		case <-alarm:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
