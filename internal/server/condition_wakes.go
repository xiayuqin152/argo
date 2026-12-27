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
	PendingEnd int64     `json:"pendingEnd,omitempty"`
	PendingAt  time.Time `json:"pendingAt,omitzero"`
	// statefile:discard-safe terminal-wakes: 旧版丢弃流纪元后在下次 ptyd 热交接时回退按偏移量扫描，不丢失定时任务或授权。
	StreamEpoch string   `json:"streamEpoch,omitempty"`
	Content     [32]byte `json:"content"`
}

type conditionRequest struct {
	Terminal  string `json:"terminal"`
	Kind      string `json:"kind"`
	MaxWaitMS int64  `json:"maxWaitMs"`
	Pattern   string `json:"pattern,omitempty"`
}

func (s *Server) conditionIdentity(info ptyd.Info) terminalAgentIdentity {
	if m := agentOf(info); m != nil {
		if man, err := s.agents.manifest(m.Run); err == nil && m.matchesLaunch(info.WS, man) {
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
	target, err := s.PTY.Get(p.Terminal)
	if err != nil {
		writeError(w, http.StatusForbidden, errors.New("条件目标必须是本主机同工作区的终端"))
		return
	}
	preferredWS := target.WS
	if preferredWS == "" {
		preferredWS = source.WS
	}
	if preferredWS == "" {
		preferredWS = cliCallerFrom(r.Context()).Workspace
	}
	source = s.resolveExternalTerminal(source, preferredWS)
	target = s.resolveExternalTerminal(target, source.WS)
	if target.WS != source.WS || source.WS == "" {
		writeError(w, http.StatusForbidden, errors.New("条件目标必须是本主机同工作区的终端"))
		return
	}
	var origin terminalAgentIdentity
	var destination deliveryDestination
	if m := agentOf(source); m != nil {
		origin, err = s.captureManagedTerminalOrigin(source, m)
	} else {
		var u *terminalUnmanaged
		u, destination, err = s.captureTerminalUnmanaged(source.ID, cliCallerFrom(r.Context()).Peer)
		if err == nil {
			origin = u.identity
		}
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
	it, err := s.wakes.addCondition(source.ID, origin, destination, text, c, now)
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
func (h *terminalWakes) addCondition(id string, origin terminalAgentIdentity, destination deliveryDestination, text string, c wakeCondition, now time.Time) (terminalWake, error) {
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
		n += pendingCount(q.doc.Items) + len(q.later)
	}
	if n >= agentPendingMax {
		return terminalWake{}, invalid("Agent 待发消息最多 %d 条", agentPendingMax)
	}
	it := terminalWake{ID: "cw-" + queueID(), Terminal: id, Origin: origin, Destination: destination, Text: text, Source: conditionSource, CreatedAt: now, Status: "observing", Condition: c}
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
func (s *Server) conditionSource(it *terminalWake) error {
	if it.Condition.Content != conditionContent(*it) {
		return errConditionContent
	}
	info, err := s.PTY.Get(it.Terminal)
	if err != nil {
		if ptyd.NotFound(err) {
			return errWakeClosed
		}
		return errHeld{"终端服务暂时不可用，条件结果继续等待"}
	}
	if !info.Alive {
		return errWakeClosed
	}
	info = s.resolveExternalTerminal(info, it.Condition.Workspace)
	if info.WS != it.Condition.Workspace {
		return errWakeOrigin
	}
	if m := agentOf(info); m != nil {
		if !it.Origin.Matches(s.conditionIdentity(info)) {
			return errWakeOrigin
		}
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
	} else {
		u, native := s.readUnmanagedTerminal(context.Background(), info)
		body := terminalInput{origin: it.Origin, destination: &it.Destination}
		if !body.matchesUnmanaged(u, native) {
			return errWakeOrigin
		}
		if u.State != string(state.Done) || u.Ask != nil {
			return errHeld{"源 Agent 正忙或在等你，条件结果继续等待"}
		}
	}
	if !s.composerIdle(info.ID, model.Profile{Engine: it.Origin.Engine}) {
		return errHeld{"源 Agent 输入框有内容或对话框，条件结果继续等待"}
	}
	return nil
}

func conditionResolved(it *terminalWake, outcome string, now time.Time) {
	it.Condition.Outcome, it.Condition.ResolvedAt = outcome, now.UTC()
	it.Condition.Context = ""
	it.Condition.Content = conditionContent(*it)
	it.Status, it.NotBefore, it.Reason = "pending", now.UTC(), ""
}

func conditionTargetReplaced(c wakeCondition, info ptyd.Info, start string, identity terminalAgentIdentity) bool {
	return info.WS != c.Workspace || !info.Created.Equal(c.Created) ||
		(info.Alive && (info.PID != c.PID || c.Start != "" && start != "" && start != c.Start)) ||
		(info.Alive && c.Agent.Valid() && !c.Agent.Matches(identity))
}

func (h *terminalWakes) advanceConditions(now time.Time) []terminalWake {
	h.mu.Lock()
	idle := h.loadErr != nil || len(h.items) == 0 || !h.hasPendingCondition
	h.mu.Unlock()
	if idle {
		return nil
	}

	h.advanceMu.Lock()
	defer h.advanceMu.Unlock()

	snap, err := h.snapshot()
	if err != nil {
		return nil
	}

	// Phase 1 (under advanceMu only, zero writeMu hold): deduplicate source and
	// target probes across all pending condition wakes in snap.
	type termWSKey struct {
		terminal  string
		workspace string
	}
	type sourceProbe struct {
		alive    bool
		ws       string
		identity terminalAgentIdentity
		err      error
	}
	type observedTarget struct {
		info           ptyd.Info
		identity       terminalAgentIdentity
		start          string
		idle           bool
		idleProbed     bool
		identityProbed bool
		err            error
		text           *conditionReplay
		textErr        error
		textFrom       int64
	}

	var sources map[termWSKey]sourceProbe
	hasPendingCond := false
	for i := range snap {
		it := &snap[i]
		if it.Source != conditionSource || !conditionPending(*it) {
			continue
		}
		hasPendingCond = true
		// Never evaluate "dispatching" outside writeMu; only check TTL and
		// immutable content digest here to avoid unnecessary probes.
		if !it.Condition.ResolvedAt.IsZero() && !now.Before(it.Condition.ResolvedAt.Add(terminalWakeHistoryTTL)) {
			continue
		}
		if it.Condition.Content != conditionContent(*it) {
			continue
		}
		sk := termWSKey{terminal: it.Terminal, workspace: it.Condition.Workspace}
		if sources == nil {
			sources = map[termWSKey]sourceProbe{}
		}
		if _, ok := sources[sk]; !ok {
			var sp sourceProbe
			if info, err := h.s.PTY.Get(sk.terminal); err != nil {
				sp.err = err
			} else if info.Alive {
				info = h.s.resolveExternalTerminal(info, sk.workspace)
				sp = sourceProbe{
					alive:    true,
					ws:       info.WS,
					identity: h.s.conditionIdentity(info),
				}
			}
			sources[sk] = sp
		}
	}
	if !hasPendingCond {
		return snap
	}

	sourceValid := func(sp sourceProbe, it terminalWake) bool {
		return sp.alive && sp.ws == it.Condition.Workspace && it.Origin.Matches(sp.identity)
	}

	var (
		needTarget   map[termWSKey]bool
		needIdle     map[termWSKey]bool
		needIdentity map[termWSKey]bool
		textFrom     map[termWSKey]int64
		textConds    map[termWSKey][]wakeCondition
	)
	for i := range snap {
		it := &snap[i]
		if it.Source != conditionSource || it.Status != "observing" {
			continue
		}
		if !it.Condition.ResolvedAt.IsZero() && !now.Before(it.Condition.ResolvedAt.Add(terminalWakeHistoryTTL)) {
			continue
		}
		if it.Condition.Content != conditionContent(*it) {
			continue
		}
		sk := termWSKey{terminal: it.Terminal, workspace: it.Condition.Workspace}
		if !sourceValid(sources[sk], *it) {
			continue
		}
		if !now.Before(it.Condition.Deadline) {
			continue
		}
		c := it.Condition
		tk := termWSKey{terminal: c.Terminal, workspace: c.Workspace}
		if needTarget == nil {
			needTarget = map[termWSKey]bool{}
		}
		needTarget[tk] = true
		if c.Kind == "idle" {
			if needIdle == nil {
				needIdle = map[termWSKey]bool{}
			}
			needIdle[tk] = true
		}
		if c.Kind == "idle" || c.Agent.Valid() {
			if needIdentity == nil {
				needIdentity = map[termWSKey]bool{}
			}
			needIdentity[tk] = true
		}
		if c.Kind == "text" {
			if textFrom == nil {
				textFrom = map[termWSKey]int64{}
				textConds = map[termWSKey][]wakeCondition{}
			}
			if from, ok := textFrom[tk]; !ok || c.Offset < from {
				textFrom[tk] = c.Offset
			}
			textConds[tk] = append(textConds[tk], c)
		}
	}

	var targets map[termWSKey]observedTarget
	if len(needTarget) > 0 {
		targets = make(map[termWSKey]observedTarget, len(needTarget))
		for tk := range needTarget {
			o := observedTarget{
				idleProbed:     needIdle[tk],
				identityProbed: needIdentity[tk],
			}
			o.info, o.err = h.s.PTY.Get(tk.terminal)
			if o.err == nil {
				o.info = h.s.resolveExternalTerminal(o.info, tk.workspace)
				if o.info.Alive {
					o.start = providers.ProcessStart(o.info.PID)
					if o.identityProbed {
						o.identity = h.s.conditionIdentity(o.info)
					}
					if o.idleProbed && o.identity.Valid() {
						v := h.s.terminalView(o.info)
						st, idle, _ := terminalIdle(v)
						o.idle = idle && st != "waiting" && st != "error" && (v.Agent == nil || v.Agent.Ask == nil && v.Agent.View.State == state.Done) && (v.Unmanaged == nil || v.Unmanaged.Ask == nil)
					}
				}
				if from, ok := textFrom[tk]; ok {
					needReplay := false
					for _, c := range textConds[tk] {
						if !conditionTargetReplaced(c, o.info, o.start, o.identity) {
							needReplay = true
							break
						}
					}
					if needReplay {
						r, rerr := h.s.readConditionReplay(tk.terminal, from, readMaxBytes)
						o.text, o.textErr, o.textFrom = &r, rerr, from
					}
				}
			}
			targets[tk] = o
		}
	}

	// Phase 2 (under writeMu only, zero blocking IPC/OS calls): apply probed
	// results against the latest committed snapshot.
	h.writeMu.Lock()
	items, err := h.snapshot()
	if err != nil {
		h.writeMu.Unlock()
		return nil
	}
	var changed map[string]bool
	skippedUnprobed := false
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
		default:
			sk := termWSKey{terminal: it.Terminal, workspace: it.Condition.Workspace}
			sp, ok := sources[sk]
			if !ok {
				skippedUnprobed = true
				continue
			}
			switch {
			case sp.err != nil && !ptyd.NotFound(sp.err):
				if it.Status == "observing" && !now.Before(it.Condition.Deadline) {
					conditionResolved(it, "timeout", now)
				}
			case !sourceValid(sp, *it):
				it.Status, it.FinishedAt, it.Reason = "discarded", now.UTC(), errWakeOrigin.Error()
			case it.Status != "observing":
			case !now.Before(it.Condition.Deadline):
				conditionResolved(it, "timeout", now)
			default:
				c := it.Condition
				tk := termWSKey{terminal: c.Terminal, workspace: c.Workspace}
				o, ok := targets[tk]
				if !ok || (c.Kind == "idle" && !o.idleProbed) || ((c.Kind == "idle" || c.Agent.Valid()) && !o.identityProbed) {
					skippedUnprobed = true
					continue
				}
				switch {
				case o.err != nil:
					if ptyd.NotFound(o.err) {
						conditionResolved(it, "removed", now)
					} // transient reads remain bounded by deadline
				case conditionTargetReplaced(c, o.info, o.start, o.identity):
					conditionResolved(it, "replaced", now)
				case c.Kind == "text":
					if o.text == nil || c.Offset < o.textFrom {
						skippedUnprobed = true
						continue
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
		}
		if *it != before {
			if it.Status == "observing" {
				it.Condition.Content = conditionContent(*it)
			}
			if changed == nil {
				changed = map[string]bool{}
			}
			changed[it.Terminal] = true
		}
	}
	var out []terminalWake
	if len(changed) > 0 {
		if err := h.save(items, now); err != nil {
			log.Printf("condition wakes: %v", err)
			changed = nil
		}
		out, _ = h.snapshot()
	} else {
		out = items
	}
	h.writeMu.Unlock()

	for id := range changed {
		h.changed(id)
	}
	if skippedUnprobed && h.s != nil && h.s.conditions != nil {
		h.s.conditions.kick()
	}
	return out
}

func conditionMessage(it terminalWake) string {
	status := map[string]string{"met": "条件已满足", "timeout": "等待超时", "exited": "目标已退出，条件未满足", "removed": "目标终端已关闭", "replaced": "目标终端或会话已更换", "gap": "输出不连续或超过安全缓冲，已停止观察", "invalid": "条件正则不可用，已停止观察"}[it.Condition.Outcome]
	return fmt.Sprintf("[Argo 条件] %s（terminal:%s %s）：%s", status, it.Condition.Terminal, it.Condition.Kind, it.Text)
}

// One host-wide subscription while observing, plus one bounded fallback for
// unmanaged idle/deadlines. No per-wake goroutine and no shell execution.
type conditionHub struct {
	s      *Server
	pty    *ptyd.Client
	kickCh chan struct{}
}

func newConditionHub(s *Server) *conditionHub {
	return &conditionHub{s: s, pty: s.PTY, kickCh: make(chan struct{}, 1)}
}
func (c *conditionHub) kick() {
	select {
	case c.kickCh <- struct{}{}:
	default:
	}
}
func (c *conditionHub) loop() {
	streams := map[string]*conditionOutput{}
	watched := map[string]struct{}{}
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
		items := c.s.wakes.advanceConditions(time.Now())
		c.syncText(items, streams)
		hasPending, observing := false, false
		clear(watched)
		var next time.Time
		for _, it := range items {
			if it.Source != conditionSource || !conditionPending(it) {
				continue
			}
			hasPending = true
			watched[it.Terminal] = struct{}{}
			at := it.Condition.ResolvedAt.Add(terminalWakeHistoryTTL)
			if it.Status == "observing" {
				observing = true
				watched[it.Condition.Terminal] = struct{}{}
				at = it.Condition.Deadline
			}
			if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		wantPTY := c.pty != nil && (observing || c.pty.SupportsDocEvents())
		if wantPTY && stopPTY == nil {
			now := time.Now()
			if !subRetryAfter.IsZero() && now.Before(subRetryAfter) {
				if next.IsZero() || subRetryAfter.Before(next) {
					next = subRetryAfter
				}
			} else {
				ctx, cancel := context.WithCancel(c.s.ctx)
				ch, err := c.pty.Subscribe(ctx)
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
	wait:
		for {
			select {
			case <-c.s.ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				return
			case <-c.kickCh:
				break wait
			case ev, ok := <-events:
				if !ok {
					if stopPTY != nil {
						stopPTY()
					}
					stopPTY = nil
					events = nil
					subRetryAfter = time.Now().Add(250 * time.Millisecond)
					break wait
				}
				if ev.Type == "title" && ev.Source == "herdr-app" {
					c.s.applyHerdrAppTitleEvent(ev)
					continue
				}
				if ev.Type == "removed" && ev.ID != "" {
					c.s.onTerminalRemoved(ev.ID)
				}
				if (ev.Type == "agent-released" || ev.Type == "agent-attached") && c.s.agents != nil {
					c.s.agents.wakeSoon()
				}
				if !hasPending {
					continue
				}
				if ev.ID != "" {
					if _, ok := watched[ev.ID]; !ok {
						continue
					}
				}
				break wait
			case <-alarm:
				break wait
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}
