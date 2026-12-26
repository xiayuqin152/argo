package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/events"
	"loom/internal/notify"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

// The external source is independent of the Agent hub. Only expanded page
// groups subscribe; attention reads its last observation without starting it.
// All viewers share one Live (incremental /proc, registry and record caches).
type externalWatch struct {
	s       *Server
	close   func()
	observe func(context.Context) (sessions.ExternalReport, error)
	started time.Time
	turns   providers.NativeTurns
	every   time.Duration
	mu      sync.Mutex
	subs    map[chan struct{}]string
	cancel  context.CancelFunc
	report  sessions.ExternalReport
	ready   bool
	err     string
	// Published observations are immutable. Cache only their notification
	// projection; workspace edits and viewer changes remain live inputs.
	attentionMu sync.Mutex
	attention   externalAttentionCache
}

type externalAttentionCache struct {
	since      time.Time
	report     sessions.ExternalReport
	workspaces []workspace.Workspace
	viewerWS   string
	agents     []attentionAgent
	questions  []attentionQuestion
}

func newExternalWatch(s *Server) *externalWatch {
	live := sessions.NewLive(s.sessions)
	type hcRoundSnap struct {
		matcher externalWorkspaceMatcher
		ptyDone bool
		ptyList []ptyd.Info
	}
	var hcMu sync.Mutex
	var hcRound *hcRoundSnap
	live.SetArgoHCTerminal(func(hcID, cwd string, shellPID int) bool {
		hcMu.Lock()
		round := hcRound
		hcMu.Unlock()
		var matcher externalWorkspaceMatcher
		if round != nil {
			matcher = round.matcher
		} else {
			matcher = s.newExternalWorkspaceMatcher()
		}
		if cwd != "" {
			if wsID, _ := matcher.matchDir(cwd, ""); wsID != "" {
				return true
			}
		}
		if s.PTY != nil {
			var list []ptyd.Info
			var ok bool
			if round != nil {
				hcMu.Lock()
				if !round.ptyDone {
					if l, err := s.PTY.List(); err == nil {
						round.ptyList = l
					}
					round.ptyDone = true
				}
				list, ok = round.ptyList, round.ptyList != nil
				hcMu.Unlock()
			} else if l, err := s.PTY.List(); err == nil {
				list, ok = l, true
			}
			if ok {
				for _, t := range list {
					if !t.Alive {
						continue
					}
					t = matcher.resolve(t, "")
					if t.WS == "" {
						continue
					}
					if (hcID != "" && (t.HCAddr == hcID || t.ID == "hc-"+hcID)) || (shellPID > 0 && t.PID == shellPID) {
						return true
					}
				}
			}
		}
		return false
	})
	b := &externalWatch{s: s, close: live.Close, started: time.Now(), every: s.timing.ExternalEvery, subs: map[chan struct{}]string{}}
	project := func(rep sessions.ExternalReport) sessions.ExternalReport {
		now := time.Now()
		// Idle CLIs need neither a heartbeat nor transcript writes to stay
		// visible. Only ended conversations age out of this list.
		rep.Sessions = slices.DeleteFunc(rep.Sessions, func(r sessions.External) bool {
			if r.Live {
				return false
			}
			if !r.EndedAt.IsZero() {
				return now.Sub(r.EndedAt) > sessions.RecentlyEnded
			}
			return !r.Updated.IsZero() && now.Sub(r.Updated) > sessions.RecentlyEnded
		})
		return rep
	}
	b.observe = func(ctx context.Context) (sessions.ExternalReport, error) {
		s.addProfileHomes()
		owned, err := providers.ArgoSessions()
		if err != nil {
			return sessions.ExternalReport{}, err
		}
		// Pre-snapshot workspace matcher once per observation round (outside
		// live.mu) so SetArgoHCTerminal avoids N×WS.List and N×PTY.List RPCs.
		round := &hcRoundSnap{matcher: s.newExternalWorkspaceMatcher()}
		hcMu.Lock()
		hcRound = round
		hcMu.Unlock()
		defer func() {
			hcMu.Lock()
			if hcRound == round {
				hcRound = nil
			}
			hcMu.Unlock()
		}()
		now := time.Now()
		var prior sessions.ExternalReport
		rep, err := live.External(ctx, owned, now, func(rep sessions.ExternalReport) {
			if ctx.Err() == nil {
				prior = b.publishLive(project(rep))
			}
		})
		if err == nil {
			for i := range rep.Sessions {
				b.readReply(ctx, &rep.Sessions[i], prior)
			}
		}
		return project(rep), err
	}
	return b
}

func (b *externalWatch) subscribe(ws string) (<-chan struct{}, func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan struct{}, 1)
	b.subs[ch] = ws
	if b.cancel == nil {
		b.started = time.Now()
		ctx, cancel := context.WithCancel(b.s.ctx)
		b.cancel = cancel
		if !b.s.goBG(func() { b.loop(ctx) }) {
			cancel()
			b.cancel = nil
			delete(b.subs, ch)
			return nil, nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
		}
	}
	if b.ready {
		ch <- struct{}{}
	}
	return ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.subs, ch)
		if len(b.subs) == 0 {
			b.cancel()
			b.cancel = nil
			b.ready = false
			// Withdraw pending questions through the same native notification
			// channel. This event never causes another external observation.
			b.s.agents.publish(agentEvent{External: true})
		}
	}, nil
}

func (b *externalWatch) snapshot() (sessions.ExternalReport, bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.report, b.ready, b.err
}

// publishLive publishes a lock-free Live observation only while a viewer is
// subscribed. Keep the previous observation for failed native reads, since
// the fast publication omits replies when the cache is cold.
func (b *externalWatch) publishLive(rep sessions.ExternalReport) sessions.ExternalReport {
	b.mu.Lock()
	defer b.mu.Unlock()
	prior := b.report
	if len(b.subs) == 0 {
		return prior
	}
	rep = rep.EnrichFrom(b.report)
	for i := range rep.Sessions {
		row := &rep.Sessions[i]
		for _, known := range b.report.Sessions {
			if row.Transcript == "" || row.Transcript != known.Transcript || !row.SameProcessSource(known) {
				continue
			}
			if lead, ready := b.turns.Cached(providers.ManualSession{Engine: row.Engine, ID: row.ID, Transcript: row.Transcript}); ready {
				b.projectReply(row, lead)
			}
			break
		}
	}
	b.publishLocked(rep, "")
	return prior
}

// A cold observer can finish after a newer round. Keep the newest
// process evidence and take only matching metadata from the other one.
func (b *externalWatch) mergeLocked(rep sessions.ExternalReport) sessions.ExternalReport {
	if rep.Observation < b.report.Observation {
		return b.report.EnrichFrom(rep)
	}
	return rep.EnrichFrom(b.report)
}

// publishLocked publishes one immutable observation. The caller holds b.mu.
func (b *externalWatch) publishLocked(rep sessions.ExternalReport, message string) {
	if rep.Observation < b.report.Observation {
		message = b.err
	}
	rep = b.mergeLocked(rep)
	// Missing status timestamps keep the waiting episode's first observed
	// time, even if the transcript's mtime moves while it waits.
	for i := range rep.Sessions {
		r := &rep.Sessions[i]
		if r.Status != "waiting" || !r.StatusAt.IsZero() {
			continue
		}
		r.StatusAt = time.Now()
		for _, old := range b.report.Sessions {
			if r.SameProcessSource(old) && old.Status == "waiting" && old.WaitingFor == r.WaitingFor && !old.StatusAt.IsZero() {
				r.StatusAt = old.StatusAt
				break
			}
		}
	}
	changed := !b.ready || message != b.err || !sameExternalReport(rep, b.report)
	b.report, b.ready, b.err = rep, true, message
	if changed {
		for ch := range b.subs {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		b.s.agents.publish(agentEvent{External: true})
	}
}

// Internal observation/metadata clocks must not create unchanged feed frames.
func sameExternalReport(a, b sessions.ExternalReport) bool {
	if a.Supported != b.Supported || a.Unrecognized != b.Unrecognized || !maps.Equal(a.Unbound, b.Unbound) || len(a.Sessions) != len(b.Sessions) {
		return false
	}
	for i := range a.Sessions {
		sa, sb := a.Sessions[i], b.Sessions[i]
		sa.MetadataVersion, sb.MetadataVersion = 0, 0
		if sa != sb {
			return false
		}
	}
	return true
}

func sameExternalReportExact(a, b sessions.ExternalReport) bool {
	return a.Observation == b.Observation &&
		a.Supported == b.Supported &&
		a.Unrecognized == b.Unrecognized &&
		maps.Equal(a.Unbound, b.Unbound) &&
		slices.Equal(a.Sessions, b.Sessions)
}

func sameAttentionWorkspace(a, b workspace.Workspace) bool {
	return a.ID == b.ID &&
		a.ProjectID == b.ProjectID &&
		a.Name == b.Name &&
		a.Updated.Equal(b.Updated) &&
		a.Notify == b.Notify &&
		a.Path == b.Path &&
		slices.Equal(a.Focus, b.Focus) &&
		slices.Equal(a.Roots, b.Roots)
}

func (b *externalWatch) loop(ctx context.Context) {
	tick := time.NewTicker(b.every)
	defer tick.Stop()
	for ctx.Err() == nil {
		rep, err := b.observe(ctx)
		b.mu.Lock()
		if ctx.Err() != nil {
			b.mu.Unlock()
			return
		}
		message := ""
		if err != nil {
			message = err.Error()
			// Preserve known rows, but keep the failing observation's identity:
			// an older cold failure must not replace a newer successful report.
			failed := b.report.EnrichFrom(rep)
			if rep.Observation != 0 {
				failed.Observation = rep.Observation
			}
			rep = failed
		}
		b.publishLocked(rep, message)
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type externalSessionView struct {
	sessions.External
	Source         string                `json:"source,omitempty"`
	Context        string                `json:"context"`
	Delivery       string                `json:"delivery,omitempty"`
	DeliveryReason string                `json:"deliveryReason,omitempty"`
	Usage          *usageView            `json:"usage,omitempty"`
	Scheduled      *wakeSummary          `json:"scheduled,omitempty"`
	Continue       *terminalContinueView `json:"continue,omitempty"`
	Expected       *hostedExpectation    `json:"expected,omitempty"`
}

type externalList struct {
	sessions.ExternalReport
	Sessions []externalSessionView `json:"sessions"`
	Error    string                `json:"error,omitempty"`
}

func (s *Server) externalView(rep sessions.ExternalReport, ws workspace.Workspace, message string) externalList {
	out := externalList{ExternalReport: rep, Sessions: []externalSessionView{}, Error: message}
	scope := newSessionScope(ws)
	for _, row := range rep.Sessions {
		context := scope.context(row.CWD)
		if context == "" && row.CWD != "" {
			// Outside the selected workspace the list gives only a directory
			// hint. Full cwd is returned when the user opens its transcript.
			row.CWD = filepath.Join(filepath.Base(filepath.Dir(row.CWD)), filepath.Base(row.CWD))
		}
		v := externalSessionView{External: row, Context: context, Expected: hostedRowExpectation(row)}
		if record, bound := row.RecordCandidate(); bound {
			v.Source = sessions.SessionSource(record)
		}
		key := externalRun(row.Engine, row.ID)
		dest := deliveryDestination{Kind: "tmux", WS: ws.ID, SessionSource: v.Source}
		if v.Expected != nil {
			dest.Native = v.Expected.Native
		}
		var latest *terminalWake
		items := s.wakes.list(key)
		for i := range items {
			it := &items[i]
			if it.Destination.SessionSource == "" && dest.Native == "" {
				dest.Native = nativeSource(row.Transcript)
			}
			if !it.Destination.sameReceiptScope(dest) {
				continue
			}
			current := v.Expected != nil && v.Expected.matches(it.Origin, it.Destination)
			if it.Source == "wake" && conditionPending(*it) && (!row.Live || current) {
				if v.Scheduled == nil {
					v.Scheduled = &wakeSummary{}
				}
				v.Scheduled.add(it.NotBefore)
			}
			if it.Source == terminalContinueSource && current {
				latest = it
			}
		}
		v.Continue = retryView(latest)
		if row.Live && strings.HasPrefix(row.Host, "tmux:") {
			if context != "" {
				v.Delivery = "tmux"
			} else {
				v.DeliveryReason = "不在此工作区，请切换到会话所在的工作区后发送"
			}
		} else if row.Live && row.Host == "tmux" {
			v.DeliveryReason = "没读到这个 tmux 会话的窗格位置，请在原终端里发送"
		} else if row.Live && (row.Host == "screen" || strings.HasPrefix(row.Host, "screen:")) {
			v.DeliveryReason = "screen 暂时无法可靠读取当前输入框，请在原终端里发送"
		}
		if row.ContextTokens > 0 {
			u := usage(model.Usage{Context: row.ContextTokens, Window: row.ContextWindow, Source: row.UsageSource})
			v.Usage = &u
		}
		out.Sessions = append(out.Sessions, v)
	}
	return out
}

func (s *Server) externalSessions(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	rep, err := s.external.observe(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	// A one-shot list also gives transcript requests a published source. It
	// does not start a feed or expose rows to attention without a subscriber.
	b := s.external
	b.mu.Lock()
	if len(b.subs) != 0 {
		b.publishLocked(rep, "")
	} else {
		b.report = b.mergeLocked(rep)
	}
	rep = b.report
	b.mu.Unlock()
	writeJSON(w, http.StatusOK, s.externalView(rep, ws, ""))
}

// ObserveExternalSessions runs one observation of the sessions running
// outside Argo for the notification service (feat/notify-outbox). It uses
// the same incremental Live scanner as the page's external feed, so a
// daemon with notification targets and no open page still notices a hand
// started CLI waiting for an answer. Only sessions whose directory belongs
// to a workspace are returned: a notification without a workspace has no
// place to link back to. The scanner orders snapshots before cold enrichment.
func (s *Server) ObserveExternalSessions(ctx context.Context) ([]notify.ExternalSession, error) {
	rep, err := s.external.observe(ctx)
	if err != nil {
		return nil, err
	}
	workspaces, err := s.WS.List()
	if err != nil {
		return nil, err
	}
	scopes := make([]sessionScope, len(workspaces))
	for i, ws := range workspaces {
		scopes[i] = newSessionScope(ws)
	}
	out := make([]notify.ExternalSession, 0, len(rep.Sessions))
	for _, r := range rep.Sessions {
		if !r.Live {
			continue
		}
		var ws workspace.Workspace
		for i := range workspaces {
			if scopes[i].context(r.CWD) != "" {
				ws = workspaces[i]
				break
			}
		}
		if ws.ID == "" {
			continue
		}
		out = append(out, notify.ExternalSession{
			Engine: r.Engine, ID: r.ID, Source: externalNoticeSource(r), CLI: r.CLI, Title: r.Title, CWD: r.CWD,
			Status: r.Status, WaitingFor: r.WaitingFor, StatusAt: r.StatusAt, Live: r.Live,
			WS: ws.ID, WSName: ws.Name, Level: ws.Notify,
		})
	}
	return out, nil
}

type externalFeed struct{ s *Server }

func (f externalFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	if _, err := f.s.workspaceOf(req.WS); err != nil {
		return nil, feedError(err)
	}
	ch, stop, err := f.s.external.subscribe(req.WS)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(f.s.ctx)
	if !f.s.goBG(func() {
		defer stop()
		var last string
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				ws, err := f.s.workspaceOf(req.WS)
				if err != nil {
					sink.End(events.CodeNotFound, err.Error())
					return
				}
				rep, ready, message := f.s.external.snapshot()
				if !ready {
					continue
				}
				data, err := json.Marshal(f.s.externalView(rep, ws, message))
				if err != nil {
					sink.End(events.CodeInternal, err.Error())
					return
				}
				if string(data) != last {
					if !sink.Send(data) {
						return
					}
					last = string(data)
				}
			}
		}
	}) {
		cancel()
		stop()
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	return backgroundSub{cancel}, nil
}

func externalRun(engine, id string) string {
	b, _ := json.Marshal([]string{engine, id})
	return "external:" + string(b)
}

// RecordCandidate already carries the expected path during cold loading.
func externalNoticeSource(r sessions.External) string {
	record, _ := r.RecordCandidate()
	return sessions.SessionSource(record)
}

// The notifier suppresses a run's first sight, so live rows must be present
// before they start waiting. Non-waiting rows carry "unknown" in this
// notification-only projection: their actual status belongs to the external
// feed, never /api/agents or any working/keep-awake count.
func (s *Server) externalAttention() ([]attentionAgent, []attentionQuestion, error) {
	return s.externalAttentionWith(nil, false)
}

func (s *Server) externalAttentionWith(workspaces []workspace.Workspace, haveWS bool) ([]attentionAgent, []attentionQuestion, error) {
	b := s.external
	b.mu.Lock()
	rep, ready := b.report, b.ready
	notifySince := b.started
	viewerWS := ""
	for _, ws := range b.subs {
		if viewerWS == "" || ws < viewerWS {
			viewerWS = ws
		}
	}
	b.mu.Unlock()
	if !ready {
		return nil, nil, nil
	}
	if !haveWS {
		var err error
		workspaces, err = s.WS.List()
		if err != nil {
			return nil, nil, err
		}
	}
	b.attentionMu.Lock()
	defer b.attentionMu.Unlock()
	if b.attention.since.Equal(notifySince) &&
		b.attention.viewerWS == viewerWS &&
		sameExternalReportExact(b.attention.report, rep) &&
		slices.EqualFunc(b.attention.workspaces, workspaces, sameAttentionWorkspace) {
		return b.attention.agents, b.attention.questions, nil
	}
	scopes := make([]sessionScope, len(workspaces))
	for i, ws := range workspaces {
		scopes[i] = newSessionScope(ws)
	}
	var agents []attentionAgent
	var questions []attentionQuestion
	for _, r := range rep.Sessions {
		if !r.Live && r.EndedError == "" && r.ReplyAt.IsZero() {
			continue
		}
		var ws workspace.Workspace
		context := ""
		for i, candidate := range workspaces {
			if c := scopes[i].context(r.CWD); c != "" {
				ws, context = candidate, c
				break
			}
		}
		// An unassigned session can still be inspected in an open viewer's
		// workspace. It cannot be resumed there (the existing scope guard).
		if ws.ID == "" {
			for _, candidate := range workspaces {
				if candidate.ID == viewerWS {
					ws = candidate
					break
				}
			}
			if ws.ID == "" {
				continue
			}
		}
		run := externalRun(r.Engine, r.ID)
		noticeState, noticeText := state.State("unknown"), "状态未知"
		if r.TurnState == "done" && r.Status != "busy" && r.Status != "shell" {
			noticeState, noticeText = state.Done, "已完成"
		}
		if r.Status == "waiting" || r.TurnState == "waiting" || r.EndedError != "" {
			noticeState, noticeText = state.Waiting, "等你回答"
		}
		agents = append(agents, attentionAgent{Run: run, Terminal: run, WS: ws.ID, Workspace: ws.Name,
			Title: r.Title, Label: agentLabel(r.CLI), Profile: r.CLI, State: noticeState, StateText: noticeText,
			StateStartedAt: r.StatusAt, Context: context, Created: r.Created, Notify: ws.Notify, LastReply: r.Reply, Interrupted: r.Interrupted, Unread: noticeState == state.Waiting,
			CacheExpiresAt: r.CacheExpiresAt, CacheTokens: r.CacheTokens, CacheTTLSeconds: r.CacheTTLSeconds})
		if noticeState == state.Done {
			agents[len(agents)-1].StateStartedAt = r.TurnAt
		}
		if r.EndedError != "" {
			agents[len(agents)-1].StateText = r.EndedError
			agents[len(agents)-1].NotifyNewWaiting = r.EndedAt.After(notifySince)
			agents[len(agents)-1].StateStartedAt = r.EndedAt
		} else if noticeState == state.Waiting && r.Status != "waiting" {
			agents[len(agents)-1].StateStartedAt = r.TurnAt
		}
		if noticeState != state.Waiting {
			continue
		}
		questionAt := agents[len(agents)-1].StateStartedAt
		text := r.WaitingFor
		if r.EndedError != "" {
			text = r.EndedError + "；打开会话可复制续接命令或在 Argo 里续接"
		}
		if text == "" {
			text = "问题内容见会话"
		}
		kind, where := "question", "其他会话，请在启动它的终端里回答"
		if r.EndedError != "" {
			kind, where = "ended-error", "进程已退出，请查看会话并续接"
		}
		questions = append(questions, attentionQuestion{Unread: true, Run: run, Terminal: run, WS: ws.ID, Workspace: ws.Name, Title: r.Title,
			QuestionID: fmt.Sprintf("%s:%s:%d", externalNoticeSource(r), kind, questionAt.UnixNano()), At: questionAt, Kind: kind, Question: text,
			Options: []string{}, TerminalOnly: where})
	}
	b.attention = externalAttentionCache{since: notifySince, report: rep, workspaces: workspaces, viewerWS: viewerWS, agents: agents, questions: questions}
	return agents, questions, nil
}
