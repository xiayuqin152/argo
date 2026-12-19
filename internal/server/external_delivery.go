package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/procid"
	"loom/internal/sessions"
)

// hostedExpectation is a validation input, never an address or routing hint.
// Origin identifies the clicked process incarnation; Native identifies its
// observed record file without disclosing a home or accepting a path.
type hostedExpectation struct {
	Origin terminalAgentIdentity `json:"origin"`
	Native string                `json:"native"`
}

var errHostedIdentity = errHeld{"会话身份或原生来源已变化，请重新打开这个会话"}

func (e hostedExpectation) valid() bool {
	return e.Origin.Valid() && e.Origin.Run == "" && (e.Origin.Engine == "claude" || e.Origin.Engine == "codex") && e.Native != ""
}

func (e hostedExpectation) matches(origin terminalAgentIdentity, d deliveryDestination) bool {
	return e.Origin.Matches(origin) && e.Native != "" && e.Native == d.Native
}

// UI actions and automatic observations must bind the same observed native
// source, even when the index prefers a different copy of its session ID.
func hostedRowExpectation(row sessions.External) *hostedExpectation {
	if !row.Live {
		return nil
	}
	started, ok := procid.Started(row.ProcessStart)
	native := nativeSource(row.Transcript)
	if !ok || native == "" {
		return nil
	}
	return &hostedExpectation{Origin: terminalAgentIdentity{Engine: row.Engine, Session: row.ID, PID: row.PID, Start: row.ProcessStart, Started: started.UTC()}, Native: native}
}

func nativeSource(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

// Membership is established separately from liveness: lawful attempts whose
// target has just disappeared still belong in the existing delivery receipts.
func (s *Server) hostedRecord(wsID, engine, id string, selections ...sessions.Selection) (sessions.Session, deliveryDestination, error) {
	ws, err := s.workspaceOf(wsID)
	if err != nil {
		return sessions.Session{}, deliveryDestination{}, err
	}
	if engine != "claude" && engine != "codex" {
		return sessions.Session{}, deliveryDestination{}, invalid("engine 只能是 claude 或 codex")
	}
	s.addProfileHomes()
	sess, ok, err := s.sessions.Lookup(s.ctx, engine, id, selections...)
	if err != nil {
		return sess, deliveryDestination{}, err
	}
	if !ok || newSessionScope(ws).context(sess.CWD) == "" {
		return sess, deliveryDestination{}, errHeld{"会话不在这个工作区，无法发送"}
	}
	d := deliveryDestination{Kind: "unavailable", WS: wsID, SessionSource: sessions.SessionSource(sess), Native: nativeSource(sess.Transcript)}
	return sess, d, nil
}

// hostedSession rebinds a native conversation to its current same-user CLI.
// Display labels and the sidebar's cached process observation grant no writes.
func (s *Server) hostedSession(wsID, engine, id string, selections ...sessions.Selection) (sessions.Session, terminalAgentIdentity, deliveryDestination, error) {
	sess, d, err := s.hostedRecord(wsID, engine, id, selections...)
	if err != nil {
		return sess, terminalAgentIdentity{}, deliveryDestination{}, err
	}
	origin, d, err := s.resolveHostedSession(sess, d, nil)
	return sess, origin, d, err
}

// A hard link in a second home shares a device/inode, while replacing
// the selected file preserves its path. Both identities must agree.
func (d deliveryDestination) binds(ms providers.ManualSession) bool {
	return d.Native != "" && nativeSource(ms.Transcript) == d.Native && manualSessionSource(ms) == d.SessionSource
}

func (s *Server) resolveHostedSession(sess sessions.Session, d deliveryDestination, expected *hostedExpectation) (terminalAgentIdentity, deliveryDestination, error) {
	var origin terminalAgentIdentity
	var err error
	engine, id := sess.Engine, sess.ID
	// A native ID is scoped to its file/home. Another CLI may legitimately
	// run a copy of that ID in a different home; it must never receive this
	// workspace's input. Require a unique binding before selecting a pane.
	owner, _, ok := s.sessions.BoundSession(engine, func(ms providers.ManualSession) bool {
		return ms.ID == id && d.binds(ms)
	})
	if !ok || owner.Where == providers.OwnerArgo || owner.Where == providers.OwnerArgoTerminal {
		return origin, d, errWakeClosed
	}
	p, ok := procid.Stat(owner.PID)
	if !ok || p.Start != owner.Start || p.UID != uint32(os.Getuid()) || p.Zombie {
		return origin, d, errWakeClosed
	}
	started, ok := procid.Started(p.Start)
	if !ok {
		return origin, d, errWakeOrigin
	}
	origin = terminalAgentIdentity{Engine: engine, Session: id, PID: p.PID, Start: p.Start, Started: started.UTC()}
	// Do not attribute a refusal to a replacement process or its pane.
	if expected != nil && !expected.matches(origin, d) {
		return terminalAgentIdentity{}, d, errHostedIdentity
	}
	env, ok := procid.Env(p.PID, p.Start, "TMUX", "TMUX_PANE", "STY")
	if !ok {
		return origin, d, errWakeOrigin
	}
	if env["TMUX"] != "" {
		var pane deliveryDestination
		pane, err = tmuxDestination(env)
		if err == nil {
			d.Kind, d.Socket, d.Pane = pane.Kind, pane.Socket, pane.Pane
			var b []byte
			b, err = tmuxCommand(s.ctx, d.Socket, "display-message", "-p", "-t", d.Pane, "#{session_name}:#{window_index}.#{pane_index}")
			if err == nil {
				d.Host = "tmux:" + strings.TrimSpace(string(b))
			}
		}
	} else if env["STY"] != "" {
		d.Kind, d.Host = "screen", "screen:"+env["STY"]
		err = errHeld{"screen 暂时无法可靠读取当前输入框，请在原终端里发送"}
	} else {
		err = errHeld{"这个会话的终端暂不支持发送，请在原终端里回答"}
	}
	if err == nil && nativeSource(sess.Transcript) != d.Native {
		err = errWakeOrigin
	}
	return origin, d, err
}

// Final readiness uses fresh registry evidence for this exact PID/start,
// with the same native/registry reconciliation as display and auto-continue.
func (s *Server) hostedReady(sess sessions.Session, origin terminalAgentIdentity, body terminalInput) error {
	status, statusAt, err := sessions.CurrentStatus(sess, origin.PID, origin.Start)
	if err != nil {
		return errHeld{"无法核实会话当前登记状态：" + err.Error()}
	}
	if !body.automatic && !body.compact {
		if externalRegistryState(status) != "" {
			return errHeld{"会话正忙或在等你回答，没有发送消息"}
		}
		return nil
	}
	lead, err := s.external.turns.Snapshot(s.ctx, providers.ManualSession{Engine: sess.Engine, ID: sess.ID, Transcript: sess.Transcript})
	if err != nil {
		return err
	}
	st := externalTurnState(lead, status, statusAt, time.Now())
	if body.compact {
		if st.State != state.Done || st.Interrupted || lead.Wakeup != nil || endsAsking(lead) != "" || lead.Usage.Window > 0 && usage(lead.Usage).Level == 0 {
			return errHeld{"会话还没空闲或上下文用量不高，没有发送压缩命令"}
		}
		return nil
	}
	if !body.waitAfter.IsZero() && !st.At.After(body.waitAfter) {
		return errHeld{"上一条消息还在等待 Agent 接收，下一轮结束后送达"}
	}
	if !body.errorAt.IsZero() {
		settings, err := s.continues.settingsSnapshot()
		if err != nil {
			return err
		}
		if !settings.Errors {
			return errHeld{"已关闭出错后自动续跑"}
		}
		if st.State != state.Error || !terminalRetryable(&lead) || !lead.StatusAt.Equal(body.errorAt) {
			return errHeld{"原上游错误已不再等待续跑"}
		}
	} else if st.State != state.Done || st.Interrupted || lead.Wakeup != nil || endsAsking(lead) != "" {
		return errHeld{"Agent 正忙或在等你回答，定时消息继续等待"}
	}
	return nil
}

// Hosted locks share the existing submit table, but expire after their last
// waiter; they do not depend on the lifecycle of an Argo PTY id.
func (s *Server) lockHostedSubmit(key string) func() {
	s.submitMu.Lock()
	if s.submitLocks == nil {
		s.submitLocks = map[string]*submitLock{}
	}
	l := s.submitLocks[key]
	if l == nil {
		l = &submitLock{}
		s.submitLocks[key] = l
	}
	l.waiters++
	s.submitMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.submitMu.Lock()
		l.waiters--
		if l.waiters == 0 {
			delete(s.submitLocks, key)
		}
		s.submitMu.Unlock()
	}
}

// A self-wake caller is bound to the source observed on its own process.
// The native ID and workspace alone can be shared by another home.
func (s *Server) requestHostedRecord(r *http.Request) (sessions.Session, deliveryDestination, error) {
	q := r.URL.Query()
	source := q.Get("source")
	if caller := cliCallerFrom(r.Context()).External; caller != nil {
		if source != "" && source != caller.Source {
			return sessions.Session{}, deliveryDestination{}, errHeld{"调用进程不属于这个会话"}
		}
		source = caller.Source
	}
	return s.hostedRecord(q.Get("ws"), q.Get("engine"), r.PathValue("id"), sessions.Selection{Source: source})
}

func (s *Server) sendHostedSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text     string            `json:"text"`
		Source   string            `json:"source"`
		Expected hostedExpectation `json:"expected"`
	}
	if err := decode(r, queueMaxBody, &body); err != nil {
		fail(w, err)
		return
	}
	text, err := checkQueueText(body.Text)
	if err != nil {
		fail(w, err)
		return
	}
	if body.Source != "" && body.Source != "compact" {
		fail(w, invalid("不支持这个发送方式"))
		return
	}
	if body.Source == "compact" && text != "/compact" {
		fail(w, invalid("压缩命令只能是 /compact"))
		return
	}
	if !body.Expected.valid() {
		fail(w, invalid("缺少会话身份或原生来源，请重新打开这个会话"))
		return
	}
	sess, d, err := s.requestHostedRecord(r)
	if err != nil {
		hostedFail(w, err)
		return
	}
	// Even a discarded receipt contains the message. Check the selected
	// record before persisting anything, including when the CLI has exited.
	if body.Expected.Origin.Engine != sess.Engine || body.Expected.Origin.Session != sess.ID || body.Expected.Native != d.Native {
		hostedFail(w, errHostedIdentity)
		return
	}
	origin, d, admission := s.resolveHostedSession(sess, d, &body.Expected)
	if body.Source == "" {
		body.Source = "reply"
	}
	it, err := s.wakes.sendHosted(sess, d, origin, text, body.Source, admission)
	if err != nil {
		hostedFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

func hostedFail(w http.ResponseWriter, err error) {
	var held errHeld
	var refused refusal
	if errors.As(err, &held) || errors.As(err, &refused) || errors.Is(err, errWakeClosed) || errors.Is(err, errWakeOrigin) {
		writeError(w, http.StatusConflict, err)
	} else {
		fail(w, err)
	}
}

// Immediate sends use the same durable receipt as deferred ones. Save the
// intent before the external effect, then keep an uncertain/partial send
// terminal so a daemon restart never repeats a paste.
func (h *terminalWakes) sendHosted(sess sessions.Session, d deliveryDestination, origin terminalAgentIdentity, text, source string, admission error) (terminalWake, error) {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	items, err := h.snapshot()
	if err != nil {
		return terminalWake{}, err
	}
	now := time.Now().UTC()
	it := terminalWake{ID: queueID(), Terminal: externalRun(sess.Engine, sess.ID), Origin: origin, Destination: d,
		Text: text, Source: source, CreatedAt: now, Status: "discarded", FinishedAt: now, Reason: "发送已开始，请检查原终端确认结果"}
	items = append(items, it)
	if err := h.save(items, now); err != nil {
		return terminalWake{}, err
	}
	data := pasteStart + text + pasteEnd
	err = admission
	if err == nil {
		err = h.s.deliveryTarget(it).writeInput(terminalInput{Data: &data, Submit: true, Guard: true, origin: origin, compact: source == "compact"})
	}
	it.FinishedAt = time.Now().UTC()
	if err == nil {
		it.Status, it.Reason = "delivered", ""
	} else {
		it.Reason = err.Error()
	}
	items[len(items)-1] = it
	if saveErr := h.save(items, it.FinishedAt); saveErr != nil {
		return it, fmt.Errorf("发送记录保存失败，请检查原终端：%w", saveErr)
	}
	h.changed(it.Terminal)
	return it, err
}

func (s *Server) hostedWakes(w http.ResponseWriter, r *http.Request) {
	sess, d, err := s.requestHostedRecord(r)
	if err != nil {
		hostedFail(w, err)
		return
	}
	items := s.wakes.listAt(externalRun(sess.Engine, sess.ID), d)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) postHostedWake(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text      string            `json:"text"`
		NotBefore time.Time         `json:"notBefore"`
		Expected  hostedExpectation `json:"expected"`
	}
	if err := decode(r, queueMaxBody, &body); err != nil {
		fail(w, err)
		return
	}
	if err := checkNotBefore(body.NotBefore, time.Now()); err != nil {
		fail(w, err)
		return
	}
	if !body.Expected.valid() {
		fail(w, invalid("缺少会话身份或原生来源，请重新打开这个会话"))
		return
	}
	sess, d, err := s.requestHostedRecord(r)
	if err != nil {
		hostedFail(w, err)
		return
	}
	origin, d, err := s.resolveHostedSession(sess, d, &body.Expected)
	if err == nil {
		if peer := cliCallerFrom(r.Context()).Peer; peer > 0 {
			caller := s.externalPeer(peer)
			if caller == nil || caller.Engine != origin.Engine || caller.Session != origin.Session || caller.Workspace != d.WS || !caller.Expected.matches(origin, d) {
				err = errHeld{"调用进程不属于这个会话，无法设置定时消息"}
			}
		}
	}
	if err != nil {
		hostedFail(w, err)
		return
	}
	text, err := checkQueueText(body.Text)
	if err != nil {
		fail(w, err)
		return
	}
	it, err := s.wakes.addDestination(externalRun(origin.Engine, origin.Session), origin, "[Argo 定时] "+text, "wake", body.NotBefore, d)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

func (s *Server) cancelHostedWake(w http.ResponseWriter, r *http.Request) {
	// Cancellation must still work after the CLI exits; only native workspace
	// membership is needed here, not a live terminal destination.
	sess, d, err := s.requestHostedRecord(r)
	if err != nil {
		hostedFail(w, err)
		return
	}
	if err := s.wakes.cancelAt(externalRun(sess.Engine, sess.ID), r.PathValue("wake"), d); err != nil {
		if errors.Is(err, errNoItem) {
			writeError(w, http.StatusNotFound, err)
			return
		}
		queueFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// A context used only for same-machine self-wakes. No socket/pane is returned
// to the caller, and every write resolves the process/session again.
type hostedCaller struct {
	Engine    string            `json:"engine"`
	Session   string            `json:"session"`
	Workspace string            `json:"workspace"`
	Source    string            `json:"source"`
	Expected  hostedExpectation `json:"expected"`
}

func (s *Server) externalPeer(peer int) *hostedCaller {
	if s == nil || s.WS == nil || peer <= 0 {
		return nil
	}
	distances := processAncestorDistances(peer)
	ancestors := make([]int, 0, len(distances))
	for pid := range distances {
		ancestors = append(ancestors, pid)
	}
	sort.Slice(ancestors, func(i, j int) bool { return distances[ancestors[i]] < distances[ancestors[j]] })
	workspaces, err := s.WS.List()
	if err != nil {
		return nil
	}
	classify := providers.NewProcessClassifier()
	for _, pid := range ancestors {
		p, ok := procid.Stat(pid)
		if !ok || p.UID != uint32(os.Getuid()) {
			continue
		}
		p.Argv = procid.Args(pid)
		fg := []providers.ForegroundProcess{{PID: pid, PPID: p.PPID, Start: p.Start, Name: p.Name, Argv: p.Argv}}
		engine, _ := classify.Engine(fg[0])
		if engine == "" {
			continue
		}
		ms, ok := providers.BindManualSession(engine, fg)
		if ok && ms.Binding == "new-transcript" {
			s.addProfileHomes()
			_, ms, ok = s.sessions.BoundSession(engine, func(m providers.ManualSession) bool {
				return m.PID == pid && m.ProcessStart == p.Start
			})
		}
		if !ok {
			continue
		}
		selection := sessions.Selection{Source: manualSessionSource(ms)}
		for _, ws := range workspaces {
			if newSessionScope(ws).context(ms.CWD) == "" {
				continue
			}
			_, origin, d, err := s.hostedSession(ws.ID, ms.Engine, ms.ID, selection)
			if err == nil && d.Kind == "tmux" && origin.PID == pid && origin.Start == p.Start && d.binds(ms) {
				return &hostedCaller{Engine: ms.Engine, Session: ms.ID, Workspace: ws.ID, Source: d.SessionSource, Expected: hostedExpectation{Origin: origin, Native: d.Native}}
			}
		}
		return nil
	}
	return nil
}

// ExternalPeerWorkspace resolves a live external hosted Agent peer (e.g. a
// Claude Code or Codex CLI running in local tmux) to its verified workspace ID.
// Non-hosted peers return ("", false).
func (s *Server) ExternalPeerWorkspace(peer int) (string, bool) {
	ext := s.externalPeer(peer)
	if ext == nil {
		return "", false
	}
	return ext.Workspace, true
}
