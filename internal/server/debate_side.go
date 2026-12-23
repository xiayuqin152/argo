package server

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/debate"
	"loom/internal/ptyd"
	"loom/internal/usagestats"
)

// The sides of an adversarial review are read and written the same way
// whether they are managed runs or Agent CLIs typed by hand in an Argo
// terminal: the conversation comes from the CLI's native transcript, a
// message goes through the queue (a run) or the guarded terminal write (a
// terminal). Nothing here decides anything about the debate itself.

// debateSource labels the messages the relay writes in a run's queue.
const debateSource = "debate"

// errDebateGone is a side whose terminal is closed or whose CLI has left the
// foreground.
var errDebateGone = errors.New("参与者的终端已关闭、CLI 已退出或原会话已切换")

// debateSnap is one side as the engine sees it now.
type debateSnap struct {
	// Ready: the native conversation is readable (a large transcript's first
	// read may still be running).
	Ready   bool
	State   state.State
	Lead    model.Agent
	Engine  string
	Session string
	Origin  terminalAgentIdentity
	CWD     string
	// Paths are the transcripts whose usage is the session's.
	Paths     []string
	Info      ptyd.Info
	Unmanaged *terminalUnmanaged
}

func (h *debateHub) snap(side debate.Side) (debateSnap, error) {
	if side.Run != "" {
		return h.snapRun(side)
	}
	return h.snapTerminal(side)
}

func (h *debateHub) snapRun(side debate.Side) (debateSnap, error) {
	s := h.s
	info, err := s.agentViewTerminal(side.Run)
	switch {
	case errors.Is(err, errNoAgent):
		return debateSnap{}, errDebateGone
	case err != nil:
		return debateSnap{}, err
	case !info.Alive || endedAgentOf(info) != nil:
		return debateSnap{}, errDebateGone
	}
	man, err := s.agents.manifest(side.Run)
	if err != nil {
		return debateSnap{}, err
	}
	rt, err := store.ReadWrapperProcess(side.Run)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return debateSnap{}, err
	}
	if rt.Exited != nil && (rt.LaunchID == "" || man.LaunchID == "" || rt.LaunchID == man.LaunchID) {
		return debateSnap{}, errDebateGone
	}
	current := managedOrigin(man)
	out := debateSnap{Info: info, Engine: man.Profile.Engine, CWD: man.CWD, Session: current.Session, Origin: current}
	if !side.Origin.Matches(current) && !side.BindPending {
		return debateSnap{}, errDebateGone
	}
	if out.Session != "" {
		out.Paths = usagestats.SessionTranscripts(out.Engine, providers.NativeHome(man), man.CWD, out.Session)
	}
	if !s.agents.ensureLoadedBy(side.Run, time.Now()) {
		return out, nil
	}
	v, err := s.agents.team(side.Run, info.ID)
	if err != nil {
		return out, err
	}
	e, err := s.agents.load(side.Run)
	if err != nil {
		return out, err
	}
	if len(e.snap.Agents) > 0 {
		out.Lead, out.Ready = e.snap.Agents[0], true
	}
	e.mu.Unlock()
	out.State, out.Engine, out.CWD = v.View.State, man.Profile.Engine, man.CWD
	current = managedOrigin(man)
	if !side.Origin.Matches(current) && !side.BindPending {
		return debateSnap{}, errDebateGone
	}
	out.Session, out.Origin = current.Session, current
	// A background rebuild may still expose the previous native snapshot.
	// Its marker cannot establish an identity for the newly bound session.
	observed := current
	observed.Session = out.Lead.ID
	if !current.Matches(observed) {
		out.Ready = false
	}
	if out.Session != "" {
		out.Paths = usagestats.SessionTranscripts(out.Engine, providers.NativeHome(man), man.CWD, out.Session)
	}
	return out, nil
}

func (h *debateHub) snapTerminal(side debate.Side) (debateSnap, error) {
	s := h.s
	info, err := s.PTY.Get(side.Terminal)
	switch {
	case ptyd.NotFound(err):
		return debateSnap{}, errDebateGone
	case err != nil:
		return debateSnap{}, err
	case !info.Alive || agentOf(info) != nil:
		return debateSnap{}, errDebateGone
	}
	u, native := s.unmanagedRead(info, providers.ForegroundProcesses(info.PID))
	if u == nil || !side.Origin.Matches(u.identity) {
		return debateSnap{}, errDebateGone
	}
	out := debateSnap{Info: info, Unmanaged: u, State: state.State(u.State), Engine: u.Engine, CWD: u.CWD}
	if native != nil {
		out.Session = native.Session.ID
		if native.Session.Transcript != "" {
			out.Paths = usagestats.WithSubagents(u.Engine, native.Session.Transcript)
		}
		if native.Snap != nil && len(native.Snap.Agents) > 0 {
			out.Lead, out.Ready = native.Snap.Agents[0], true
		}
	}
	return out, nil
}

// turnOf is the position of the user turn that carries marker, -1 when the
// CLI has not recorded it (yet).
func turnOf(lead model.Agent, marker string) int {
	for i := len(lead.UserTurns) - 1; i >= 0; i-- {
		if strings.Contains(lead.UserTurns[i].Text, marker) {
			return i
		}
	}
	return -1
}

// answerOfTurn is the last answer of user turn k and whether it is final (the
// CLI wrote nothing after it). A later turn (the user typed in between) is cut
// off with the same rule the answer API uses.
func answerOfTurn(ctx context.Context, engine string, lead model.Agent, k int) (string, bool, error) {
	if k < len(lead.UserTurns)-1 {
		cut, ok := cutBefore(lead, lead.UserTurns[k+1])
		if !ok {
			return "", false, errAnswerGone
		}
		lead = cut
	}
	_, _, answer, final := splitTurn(lead, true)
	if len(answer) == 0 {
		return "", false, nil
	}
	text, ok, err := providers.AnswerText(ctx, engine, lead.Source, answer, 0)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, errAnswerGone
	}
	text = strings.TrimSpace(text)
	if len(text) > maxAnswerBytes {
		return "", false, errAnswerLarge
	}
	return text, final, nil
}

// debateReply reads the reply to o: ready once the CLI recorded the turn that
// carries o's marker, wrote its final answer and is not working any more.
// hold says what the reply waits for, "" when nothing is wrong.
func (h *debateHub) reply(ctx context.Context, d debate.Debate, o debate.Out, now time.Time) (text string, ready bool, hold string, err error) {
	side := d.Side(o.To)
	snap, err := h.snap(side)
	if err != nil {
		return "", false, "", err
	}
	who := roleName(o.To)
	if !snap.Ready {
		return "", false, "正在读取" + who + "的会话记录", nil
	}
	k := turnOf(snap.Lead, d.Marker(o.Seq))
	if k < 0 {
		if !o.SentAt.IsZero() && now.Sub(o.SentAt) > debateUnseenAfter && snap.State != state.Working {
			return "", false, "没有看到消息进入" + who + "的会话；请到它的终端里确认", nil
		}
		return "", false, "等" + who + "收到消息", nil
	}
	if side.BindPending {
		if o.Kind != debate.OutReview || !snap.Origin.Valid() {
			return "", false, "等审阅方首条任务建立 native session", nil
		}
		if err := h.bindReviewer(d.ID, snap.Origin); err != nil {
			return "", false, "", err
		}
		side.Origin, side.BindPending = snap.Origin, false
	}
	text, final, err := answerOfTurn(ctx, snap.Engine, snap.Lead, k)
	if err != nil {
		return "", false, "", err
	}
	if side.Run != "" {
		man, err := h.s.agents.manifest(side.Run)
		if err != nil {
			return "", false, "", err
		}
		if !side.Origin.Matches(managedOrigin(man)) {
			return "", false, "", errDebateGone
		}
	}
	later := k < len(snap.Lead.UserTurns)-1
	switch {
	case text != "" && final && (later || snap.State != state.Working && snap.State != state.Error):
		return text, true, "", nil
	case snap.State == state.Error:
		return "", false, who + "出错了，请在它的终端里处理", nil
	case snap.State == state.Waiting:
		return "", false, who + "在等你回答（对话框或问题）", nil
	}
	return "", false, who + "正在回答", nil
}

// debateUnseenAfter is how long a sent message may stay out of the native
// transcript before the status bar says so.
const debateUnseenAfter = 3 * time.Minute

func roleName(role string) string {
	if role == debate.RoleAuthor {
		return "作者"
	}
	return "审阅方"
}

// deliver writes o into its side. sent means the CLI (or its queue) holds the
// message now; hold says why it waits otherwise.
func (h *debateHub) deliver(d debate.Debate, o debate.Out) (sent bool, hold string, err error) {
	side := d.Side(o.To)
	snap, err := h.snap(side)
	if err != nil {
		return false, "", err
	}
	if side.BindPending && (o.Kind != debate.OutReview || side.Role != debate.RoleReviewer) {
		return false, "", errDebateGone
	}
	if h.hasDraft(side.Terminal) {
		return false, roleName(o.To) + "的页面输入框里有草稿；发出或清空后再送达", nil
	}
	// A restart between the write and the save must not send it twice.
	if snap.Ready && turnOf(snap.Lead, d.Marker(o.Seq)) >= 0 {
		return true, "", nil
	}
	if side.Run != "" {
		return h.deliverRun(d, side, o)
	}
	return h.deliverTerminal(side, o, snap)
}

func (h *debateHub) deliverRun(d debate.Debate, side debate.Side, o debate.Out) (bool, string, error) {
	// Always through the queue: its loop is what waits for an idle Agent and an
	// empty input box (the user's draft is never sent together with a relay).
	_, err := h.s.Deliver(side.Run, o.Text, DeliverOptions{ID: debateQueueID(d.ID, o.Seq), Submit: true, When: "queue", Source: debateSource, Target: &side.Origin})
	switch {
	case err == nil:
		return true, "", nil
	case errors.Is(err, errNoAgent):
		return false, "", errDebateGone
	}
	var held errHeld
	if errors.As(err, &held) {
		return false, roleName(side.Role) + "：" + held.msg, nil
	}
	return false, roleName(side.Role) + "暂时收不到消息：" + err.Error(), nil
}

func debateQueueID(id string, seq int) string { return "debate-" + id + "-" + strconv.Itoa(seq) }

// Checked under the target queue lock, through selection and delivery.
func (h *debateHub) queueHold(t target, id string) string {
	parts := strings.Split(id, "-")
	if len(parts) != 3 || parts[0] != "debate" {
		return "对抗审阅消息缺少关联记录"
	}
	d, ok := h.store.Get(parts[1])
	if !ok {
		return "对抗审阅记录已不存在"
	}
	if d.Status == debate.StatusPaused {
		return "对抗审阅已暂停，继续后送达"
	}
	for _, out := range d.Outs {
		if debateQueueID(d.ID, out.Seq) != id {
			continue
		}
		if err := h.checkQueueIdentity(t.run, id); err != nil {
			return "参与者已切换会话，对抗审阅不再投递"
		}
		closingAllowed := out.Kind == debate.OutClosing && d.Status == debate.StatusStopped && d.Stop != nil && (d.Stop.Reason == debate.StopConclusion || d.Stop.Reason == debate.StopQuiet)
		if (out.Kind == debate.OutVerdict && d.Status == debate.StatusStopped) || closingAllowed ||
			d.Status == debate.StatusRunning && out.Kind != debate.OutBrief && out.Kind != debate.OutVerdict ||
			out.Kind == debate.OutBrief && d.Status == debate.StatusBriefing {
			if h.hasDraft(t.info.ID) {
				return "页面输入框里有你还没发出的草稿；发出或清空后再自动送达"
			}
			return ""
		}
		return "对抗审阅已停止转话"
	}
	return "对抗审阅消息已撤回"
}

// bindReviewer freezes the first native identity durably. The first task
// may be delivered before Codex has created a transcript; after its marker is
// observed, every read and every native/paste/Enter uses this same value.
func (h *debateHub) bindReviewer(id string, origin terminalAgentIdentity) error {
	_, err := h.store.Update(id, func(d *debate.Debate) error {
		if !d.Reviewer.BindPending {
			if !d.Reviewer.Origin.Matches(origin) {
				return errDebateGone
			}
			return nil
		}
		if !origin.Valid() || origin.Run != d.Reviewer.Run {
			return errDebateGone
		}
		d.Reviewer.Origin, d.Reviewer.Session, d.Reviewer.BindPending = origin, origin.Session, false
		return nil
	})
	return err
}

func (h *debateHub) queueIdentity(run, id string, capture bool) (terminalAgentIdentity, error) {
	parts := strings.Split(id, "-")
	if len(parts) != 3 {
		return terminalAgentIdentity{}, errWakeOrigin
	}
	d, ok := h.store.Get(parts[1])
	if !ok {
		return terminalAgentIdentity{}, errWakeOrigin
	}
	for _, out := range d.Outs {
		if debateQueueID(d.ID, out.Seq) != id {
			continue
		}
		side := d.Side(out.To)
		if side.Run != run {
			return terminalAgentIdentity{}, errWakeOrigin
		}
		man, err := h.s.agents.manifest(run)
		if err != nil {
			return terminalAgentIdentity{}, err
		}
		current := managedOrigin(man)
		if side.BindPending && out.Kind == debate.OutReview && side.Role == debate.RoleReviewer {
			// Only this newly launched reviewer's first task can bootstrap.
			if current.Valid() && capture {
				if err := h.bindReviewer(d.ID, current); err != nil {
					return terminalAgentIdentity{}, err
				}
				return current, nil
			}
			return current, nil
		}
		if !side.Origin.Matches(current) {
			return terminalAgentIdentity{}, errWakeOrigin
		}
		return side.Origin, nil
	}
	return terminalAgentIdentity{}, errWakeOrigin
}

func (h *debateHub) checkQueueIdentity(run, id string) error {
	_, err := h.queueIdentity(run, id, false)
	return err
}

// inactiveQueueIdentity checks a queued debate item whose debate is no longer
// active (StatusStopped, StatusInterrupted, or missing). Active debates remain
// owned by debateHub's DebateGrace/sideGone path; inactive debates are never
// stepped again, so items whose target session changed must be discarded by
// the queue loop instead of wedging queue.json.
func (h *debateHub) inactiveQueueIdentity(run, id string) error {
	parts := strings.Split(id, "-")
	if len(parts) != 3 || parts[0] != "debate" {
		return errWakeOrigin
	}
	d, ok := h.store.Get(parts[1])
	if !ok {
		return errWakeOrigin
	}
	if d.Active() {
		return nil
	}
	return h.checkQueueIdentity(run, id)
}

// Once pause replies, a queue write that selected before pause has finished;
// every following selection observes the persisted paused state.
func (h *debateHub) quiesceQueues(d debate.Debate) {
	for _, side := range []debate.Side{d.Author, d.Reviewer} {
		if side.Run == "" {
			continue
		}
		q, err := h.s.queue.get(side.Run)
		if err != nil {
			continue
		}
		q.mu.Lock()
		q.mu.Unlock()
		h.s.queue.release(side.Run, q)
	}
}

// deliverTerminal writes into a hand-started CLI. It never has a queue, so
// the engine itself waits until the CLI is idle and nothing of the user's is
// in its input box, then uses the guarded write every quick command uses.
func (h *debateHub) deliverTerminal(side debate.Side, o debate.Out, snap debateSnap) (bool, string, error) {
	s := h.s
	who := roleName(side.Role)
	switch {
	case !snap.Ready:
		return false, "正在读取" + who + "的会话记录", nil
	case snap.State == state.Working:
		return false, who + "正在工作，完成后送达", nil
	case snap.State != state.Done && snap.State != state.Waiting:
		return false, who + "的状态还不明确，等它回到输入框", nil
	case snap.Unmanaged != nil && snap.Unmanaged.Ask != nil && snap.Unmanaged.Ask.Kind == "permission":
		return false, who + "在等你批准权限，批准后送达", nil
	}
	// The user's own words in the input box are never sent together with a
	// message (CMP-Q): hold until they are sent or cleared.
	if screen, err := s.screen(snap.Info.ID); err == nil && providers.ComposerDraft(snap.Engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return false, who + "的输入框里有你还没发出的内容；发出或清空后再送达", nil
	}
	data, user := string(bracketedPaste(o.Text)), false
	err := s.writeTerminalInput(snap.Info.ID, terminalInput{Data: &data, User: &user, Submit: true, Guard: true, automatic: true, origin: side.Origin})
	var refused refusal
	var held errHeld
	switch {
	case err == nil:
		return true, "", nil
	case errors.As(err, &refused):
		return false, who + "：" + refused.Error(), nil
	case errors.As(err, &held):
		return false, who + "：" + held.msg, nil
	case errors.Is(err, errWakeClosed), errors.Is(err, errWakeOrigin):
		return false, "", errDebateGone
	case ptyd.NotFound(err):
		return false, "", errDebateGone
	}
	return false, who + "暂时收不到消息：" + err.Error(), nil
}

// tokensOf is the session's usage since base, in the budget's caliber (input,
// output and cache writes). ok is false while it cannot be measured.
func (h *debateHub) tokensOf(engine string, paths []string) (int64, bool) {
	if h.s.SessionUsage == nil || len(paths) == 0 {
		return 0, false
	}
	u, err := h.s.SessionUsage(engine, paths)
	if !u.Found {
		return 0, false
	}
	_ = err // a malformed line still counts the others
	return u.Input + u.Output + u.CacheWrite, true
}

// measure updates both sides' token use since the debate began.
func (h *debateHub) measure(d debate.Debate) (author, reviewer int64) {
	author, reviewer = d.Author.Tokens, d.Reviewer.Tokens
	for _, role := range []string{debate.RoleAuthor, debate.RoleReviewer} {
		side := d.Side(role)
		if side.Terminal == "" {
			continue
		}
		snap, err := h.snap(side)
		if err != nil {
			continue
		}
		total, ok := h.tokensOf(snap.Engine, snap.Paths)
		if !ok {
			continue
		}
		used := max(0, total-side.BaseTokens)
		if role == debate.RoleAuthor {
			author = used
		} else {
			reviewer = used
		}
	}
	return author, reviewer
}

// dropQueued withdraws the message carrying marker from a run's queue, when it
// is still waiting there: a debate that ends must not have its last relay
// typed into a CLI afterwards. A message the CLI already took is not touched.
func (h *debateHub) dropQueued(run, marker string) error {
	s := h.s
	q, err := s.queue.get(run)
	if err != nil {
		if errors.Is(err, errNoAgent) {
			return nil
		}
		return err
	}
	defer s.queue.release(run, q)
	q.mu.Lock()
	keep := slices.DeleteFunc(slices.Clone(q.doc.Items), func(it queueItem) bool {
		return it.Native == nil && it.DeliveryUnknown == "" && it.Source == debateSource && it.Pasted == nil && strings.Contains(it.Text, marker)
	})
	if len(keep) == len(q.doc.Items) {
		q.mu.Unlock()
		return nil
	}
	prev := q.doc.Items
	q.doc.Items = keep
	if err := q.save(run); err != nil {
		q.doc.Items = prev
		q.mu.Unlock()
		return err
	}
	q.mu.Unlock()
	if terms, err := s.agentTerminals(); err == nil {
		s.queue.changed(run, terms)
	}
	return nil
}
