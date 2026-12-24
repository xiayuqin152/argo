package server

// Generic agent state from terminal signals (docs/api.md v1.21 revision).
// Agents without native hooks (engine "other" and manually started CLIs) get a
// basic working / waiting / done state from what their terminal emits:
//
//   - the CLI's own OSC 7501 status, when it reports one, wins (UX-C01,
//     program_status.go);
//   - OSC 9/99/777 notify and BEL are attention/completion signals (OSC 9;4
//     is progress, not a notification);
//   - OSC 0/2 title changes are activity;
//   - output within a few seconds is activity;
//   - silence for a while means idle.
//
// This never touches claude/codex managed runs: their native hooks are exact.
// A manual claude/codex with a bound transcript is decided by its records
// first (manualTerminalState below).

import (
	"context"
	"fmt"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

const (
	genericActive       = 3 * time.Second  // output this recent is still "working"
	genericTitle        = 5 * time.Second  // a title change this recent is activity
	genericSignalFor    = 30 * time.Minute // a notify/bell remains actionable
	manualWorkflowStale = 10 * time.Minute // idle live session with stale workflow settles after 10m
)

// terminalState is the generic state shown for an unmanaged terminal.
type terminalState struct {
	State     state.State `json:"state,omitempty"`
	StateText string      `json:"stateText,omitempty"`
	StateAt   time.Time   `json:"stateAt,omitzero"`
	Attention int         `json:"attention,omitempty"`
}

func freshSecondary(at, now time.Time, maxAge time.Duration) bool {
	return at.IsZero() || now.Sub(at) < maxAge
}

// genericTerminalState derives a state from ptyd's read-only signals and
// what loomd read from the terminal's output (seen; ignored unless seen.ok).
func genericTerminalState(info ptyd.Info, seen termSignals, now time.Time) terminalState {
	if seen.ok {
		if st, ok := programState(seen.status); ok {
			if st.State == state.Waiting {
				return st
			}
			if at, ok := seen.secondaryBlocked(); ok && freshSecondary(at, now, genericSignalFor) {
				if at.IsZero() {
					at = st.StateAt
					if at.IsZero() {
						at = info.OutputAt
					}
				}
				return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: at, Attention: 5}
			}
			if st.State == state.Done {
				if at, ok := seen.secondaryWorking(); ok && freshSecondary(at, now, genericSignalFor) {
					if at.IsZero() {
						at = st.StateAt
					}
					return terminalState{State: state.Working, StateText: "运行中", StateAt: at, Attention: 1}
				}
			}
			return st
		}
		if at, ok := seen.secondaryBlocked(); ok && freshSecondary(at, now, genericSignalFor) {
			if at.IsZero() {
				at = info.OutputAt
			}
			return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: at, Attention: 5}
		}
		if at, ok := seen.secondaryWorking(); ok && freshSecondary(at, now, genericSignalFor) {
			if at.IsZero() {
				at = info.OutputAt
			}
			return terminalState{State: state.Working, StateText: "运行中", StateAt: at, Attention: 1}
		}
		// An older ptyd also records OSC 9;4 progress as notifyAt.
		info.NotifyAt = seen.notifyAt
	}
	lastInput := info.InputAt
	lastActive := later(info.OutputAt, info.TitleAt)
	if info.NotifyAt.After(lastInput) && !info.NotifyAt.Before(info.BellAt) && now.Sub(info.NotifyAt) < genericSignalFor {
		return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: info.NotifyAt, Attention: 5}
	}
	recentOutputAfterBell := !info.OutputAt.IsZero() && now.Sub(info.OutputAt) < genericActive && info.OutputAt.After(info.BellAt)
	if !recentOutputAfterBell && info.BellAt.After(lastInput) && info.BellAt.After(info.NotifyAt) && now.Sub(info.BellAt) < genericSignalFor {
		return terminalState{State: state.Done, StateText: "已完成", StateAt: info.BellAt, Attention: 0}
	}
	if !lastActive.IsZero() && (now.Sub(info.OutputAt) < genericActive || now.Sub(info.TitleAt) < genericTitle) {
		return terminalState{State: state.Working, StateText: "运行中", StateAt: lastActive, Attention: 1}
	}
	if !lastActive.IsZero() {
		return terminalState{State: state.Done, StateText: "空闲", StateAt: lastActive, Attention: 0}
	}
	return terminalState{}
}

// programState maps an OSC 7501 report. Text and attention match the
// generic signals so the sidebar and the shell's notifications read the same.
func programState(p termStatus) (terminalState, bool) {
	switch p.State {
	case "working":
		return terminalState{State: state.Working, StateText: "运行中", StateAt: p.At, Attention: 1}, true
	case "blocked":
		return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: p.At, Attention: 5}, true
	case "done":
		return terminalState{State: state.Done, StateText: "已完成", StateAt: p.At}, true
	case "idle":
		return terminalState{State: state.Done, StateText: "空闲", StateAt: p.At}, true
	}
	return terminalState{}, false
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// manualWorkflowCheck supplies live terminal and process evidence before
// settling a WorkflowRunning entry on a live manual CLI session.
type manualWorkflowCheck struct {
	// ScreenChecked reports that the terminal screen was successfully read.
	// Settling a live manual workflow requires positive screen confirmation
	// that no workflow/running banner is displayed.
	ScreenChecked bool
	// ScreenBanner reports that the screen displays an explicit workflow or
	// running banner (ComposerWorkflowBanner or ComposerRunning).
	ScreenBanner bool
	// ScreenIdle reports that the screen sits at an empty idle composer prompt
	// (ComposerIdle), confirming idleness when ProcessStatus is empty.
	ScreenIdle bool
	// HasLiveChild reports that a live child process started since the
	// workflow began is still running under the CLI/terminal process tree.
	HasLiveChild bool
}

func manualWorkflowLastActivity(snap model.Snapshot, w model.Workflow) time.Time {
	last := later(w.Started, w.Updated)
	for _, a := range snap.Agents[1:] {
		if a.Workflow != w.ID {
			continue
		}
		last = later(last, later(later(a.StatusAt, a.Seen), later(a.ActivityAt, a.HookAt)))
	}
	return last
}

// settleStaleManualWorkflows guards an orphaned or crashed workflow on a live
// unmanaged session without prematurely stopping legitimately running long
// workflows (which can run silently for minutes). Settling requires:
//   - lead has completed a post-launch turn (Done/Complete after session.Started);
//   - process is not busy: either ProcessStatus == "idle", or ProcessStatus == ""
//     with positive empty-idle prompt evidence (check.ScreenIdle);
//   - terminal screen was read and shows no workflow/running banner;
//   - no live child process started since the workflow began;
//   - workflow and its members have been quiet longer than manualWorkflowStale.
func settleStaleManualWorkflows(snap model.Snapshot, session providers.ManualSession, check manualWorkflowCheck, now time.Time) model.Snapshot {
	if len(snap.Agents) == 0 || len(snap.Workflows) == 0 {
		return snap
	}
	if !check.ScreenChecked || check.ScreenBanner || check.HasLiveChild {
		return snap
	}
	switch session.ProcessStatus {
	case "idle":
	case "":
		if !check.ScreenIdle {
			return snap
		}
	default:
		return snap
	}
	lead := snap.Agents[0]
	if (lead.Status != model.Done && lead.Status != model.Complete) || lead.StatusAt.IsZero() {
		return snap
	}
	if !session.Started.IsZero() && lead.StatusAt.Before(session.Started) {
		return snap
	}
	var staleIDs map[string]bool
	var workflows []model.Workflow
	for i, w := range snap.Workflows {
		if w.Status != model.WorkflowRunning {
			continue
		}
		last := manualWorkflowLastActivity(snap, w)
		if last.IsZero() || now.Sub(last) <= manualWorkflowStale {
			continue
		}
		if workflows == nil {
			workflows = slices.Clone(snap.Workflows)
			staleIDs = map[string]bool{}
		}
		workflows[i].Status = model.WorkflowStopped
		staleIDs[w.ID] = true
	}
	if len(staleIDs) == 0 {
		return snap
	}
	snap.Workflows = workflows
	var agents []model.Agent
	for i := 1; i < len(snap.Agents); i++ {
		a := snap.Agents[i]
		if !staleIDs[a.Workflow] || a.Status != model.Active {
			continue
		}
		if agents == nil {
			agents = slices.Clone(snap.Agents)
		}
		agents[i].Status = model.Stopped
	}
	if agents != nil {
		snap.Agents = agents
	}
	return snap
}

// settleManualWorkflows gathers live screen and child-process evidence only
// when snap actually contains a candidate stale WorkflowRunning workflow, then
// delegates to settleStaleManualWorkflows.
func (s *Server) settleManualWorkflows(ctx context.Context, snap model.Snapshot, session providers.ManualSession, info ptyd.Info, seen termSignals, now time.Time) model.Snapshot {
	if s == nil || len(snap.Agents) == 0 || len(snap.Workflows) == 0 {
		return snap
	}
	if session.ProcessStatus != "idle" && session.ProcessStatus != "" {
		return snap
	}
	lead := snap.Agents[0]
	if (lead.Status != model.Done && lead.Status != model.Complete) || lead.StatusAt.IsZero() {
		return snap
	}
	if !session.Started.IsZero() && lead.StatusAt.Before(session.Started) {
		return snap
	}
	if seen.ok {
		if at, working := seen.secondaryWorking(); working && freshSecondary(at, now, manualWorkflowStale) {
			return snap
		}
		if at, blocked := seen.secondaryBlocked(); blocked && freshSecondary(at, now, manualWorkflowStale) {
			return snap
		}
		if st, ok := programState(seen.status); ok && (st.State == state.Working || st.State == state.Waiting) && seen.status.At.After(lead.StatusAt) {
			return snap
		}
	}
	var earliestStarted time.Time
	hasCandidate := false
	for _, w := range snap.Workflows {
		if w.Status != model.WorkflowRunning {
			continue
		}
		last := manualWorkflowLastActivity(snap, w)
		if last.IsZero() || now.Sub(last) <= manualWorkflowStale {
			continue
		}
		hasCandidate = true
		since := w.Started
		if since.IsZero() {
			since = last
		}
		if !session.Started.IsZero() && since.Before(session.Started) {
			since = session.Started
		}
		if earliestStarted.IsZero() || since.Before(earliestStarted) {
			earliestStarted = since
		}
	}
	if !hasCandidate {
		return snap
	}
	screen, err := s.manualScreenContext(ctx, info)
	if err != nil {
		return snap
	}
	engine := session.Engine
	check := manualWorkflowCheck{
		ScreenChecked: true,
		ScreenBanner:  providers.ComposerWorkflowBanner(engine, screen.Lines, screen.CursorY) || providers.ComposerRunning(engine, screen.Lines, screen.CursorY),
		ScreenIdle:    providers.ComposerIdle(engine, screen.Lines, screen.CursorX, screen.CursorY),
	}
	if check.ScreenBanner || (session.ProcessStatus == "" && !check.ScreenIdle) {
		return snap
	}
	pid := session.PID
	if pid <= 0 {
		pid = info.PID
	}
	if pid > 0 && !earliestStarted.IsZero() && providers.HasChildStartedAfter(pid, earliestStarted) {
		check.HasLiveChild = true
	}
	return settleStaleManualWorkflows(snap, session, check, now)
}

// manualTerminalState is the state of a hand-started claude/codex whose
// transcript is bound (cli_more 缺口 3): the native records decide, as for a
// managed run, and the terminal signals only add what the records cannot
// show. A permission prompt writes nothing to the transcript, so a
// notification or BEL after the latest record of a turn that is still running
// (and after the user's last input) is that prompt: 「等你回答」, never
// 「已完成」. A BEL after a finished turn (Claude's idle reminder) keeps the
// turn's own state. Records that prove nothing yet (a CLI before its first
// prompt) leave the generic state.
func manualTerminalState(snap model.Snapshot, session providers.ManualSession, info ptyd.Info, seen termSignals, generic terminalState, now time.Time) (terminalState, *unmanagedAsk) {
	if len(snap.Agents) == 0 {
		return generic, nil
	}
	lead := snap.Agents[0]
	native := state.Of(snap, time.Time{}, now)
	secMaxAge := genericSignalFor
	if session.ProcessStatus == "idle" {
		secMaxAge = manualWorkflowStale
	}
	switch native.State {
	case state.Waiting:
		var ask *unmanagedAsk
		for _, a := range snap.Agents {
			if a.Ask != nil && !a.Status.Ended() {
				ask = &unmanagedAsk{Kind: a.Ask.Kind, Text: a.Ask.Text, Options: a.Ask.Options, OptionPreviews: a.Ask.OptionPreviews}
				break
			}
		}
		return terminalState{State: state.Waiting, StateText: state.Text(native), StateAt: native.At, Attention: 5}, ask
	case state.Working:
		leadLast := later(later(lead.StatusAt, lead.ActivityAt), lead.Seen)
		if seen.ok {
			st, hasProgram := programState(seen.status)
			if hasProgram && st.State == state.Waiting && seen.status.At.After(leadLast) {
				return st, nil // the CLI itself reports that it is blocked on the user
			}
			if at, ok := seen.secondaryBlocked(); ok && freshSecondary(at, now, secMaxAge) {
				if at.IsZero() {
					at = later(info.OutputAt, native.At)
				}
				return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: at, Attention: 5}, nil
			}
			if hasProgram && st.State != state.Waiting {
				return terminalState{State: state.Working, StateText: state.Text(native), StateAt: native.At, Attention: 1}, nil
			}
		}
		if lead.Status == model.Active {
			last := leadLast
			for _, a := range snap.Agents[1:] {
				if a.Status != model.Active || a.OwnsRunner() {
					continue
				}
				subLast := later(later(a.StatusAt, a.Seen), later(a.ActivityAt, a.HookAt))
				if !subLast.IsZero() && now.Sub(subLast) < state.ChildTTL {
					last = later(last, subLast)
				}
			}
			for _, w := range snap.Workflows {
				if w.Status != model.WorkflowRunning {
					continue
				}
				last = later(last, manualWorkflowLastActivity(snap, w))
			}
			notify := info.NotifyAt
			if seen.ok {
				notify = seen.notifyAt
			}
			signal := later(notify, info.BellAt)
			if signal.After(last) && signal.After(info.InputAt) && now.Sub(signal) < genericSignalFor {
				return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: signal, Attention: 5}, nil
			}
		}
		return terminalState{State: state.Working, StateText: state.Text(native), StateAt: native.At, Attention: 1}, nil
	case state.Error:
		return terminalState{State: state.Error, StateText: state.Text(native), StateAt: native.At, Attention: state.Attention(state.Error, false, native.At, now)}, nil
	}
	if native.At.IsZero() {
		return generic, nil // no turn recorded yet
	}
	if seen.ok {
		st, hasProgram := programState(seen.status)
		if hasProgram && st.State == state.Waiting && seen.status.At.After(native.At) {
			return st, nil
		}
		if at, ok := seen.secondaryBlocked(); ok && freshSecondary(at, now, secMaxAge) {
			if at.IsZero() {
				at = later(info.OutputAt, native.At)
			}
			return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: at, Attention: 5}, nil
		}
		if hasProgram && st.State == state.Working && seen.status.At.After(native.At) {
			return st, nil
		}
		if at, ok := seen.secondaryWorking(); ok && freshSecondary(at, now, secMaxAge) {
			if at.IsZero() {
				at = later(info.OutputAt, native.At)
			}
			return terminalState{State: state.Working, StateText: "运行中", StateAt: at, Attention: 1}, nil
		}
	}
	if session.ProcessStatus == "busy" && (session.ProcessStatusAt.After(native.At) || (!info.OutputAt.IsZero() && !info.OutputAt.Before(native.At))) {
		at := later(session.ProcessStatusAt, info.OutputAt)
		if at.IsZero() {
			at = native.At
		}
		return terminalState{State: state.Working, StateText: "运行中", StateAt: at, Attention: 1}, nil
	}
	if !native.Interrupted {
		if question := endsAsking(lead); question != "" {
			return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: native.At, Attention: 5}, &unmanagedAsk{Kind: "question", Text: question, PlainText: true}
		}
	}
	return terminalState{State: state.Done, StateText: state.Text(native), StateAt: native.At}, nil
}

// manualLoop is a hand-started CLI's 「疑似原地打转」 and 「巡视」 at now, from
// the tool results its native transcript recorded. Of the stuck suspicions
// only a loop applies: without hooks, a silent CLI or a call open for long is
// the user's own waiting, not evidence.
func manualLoop(lead model.Agent, now time.Time) (*stuckView, *patrolView) {
	var stuck *stuckView
	if s := state.Stuckness(lead, now); s.Suspected && s.Reason == "loop" {
		stuck = newStuckView(s, "")
	}
	return stuck, newPatrolView(lead, now)
}

// manualInputState reconciles a stale native/OSC state with the CLI after
// user input. CLIs can draw Working before flushing the next transcript
// record, and an OSC blocked/done report stays in the stream reader until
// replaced. Input alone is not an answer: navigating or pasting into a
// permission dialog must keep waiting. Use the same read-only screen and
// prompt recognisers as delivery, at the shared source of every manual view.
func (s *Server) manualInputState(ctx context.Context, engine string, info ptyd.Info, current terminalState, ask *unmanagedAsk, recorded bool) (terminalState, *unmanagedAsk) {
	if engine != "claude" && engine != "codex" {
		return current, ask
	}
	if ask != nil && !info.InputAt.After(current.StateAt) {
		return current, ask // a recorded question has not received any input
	}
	// A fresh native working/error state without newer user input stands as is.
	// For Done, inspect the cached screen so live post-turn output or explicit
	// workflow/background banners are not masked, while guarding fresh Done
	// against lingering "esc to interrupt" flicker during turn-end redraw.
	if current.State != state.Waiting && current.State != state.Done && !info.InputAt.After(current.StateAt) {
		return current, ask
	}
	screen, err := s.manualScreenContext(ctx, info)
	if err != nil {
		return current, ask
	}
	if providers.DialogShown(engine, screen.Lines) || engine == "claude" && providers.ClaudePermissionShown(screen.Lines) {
		if current.State != state.Done || !recorded || info.InputAt.After(current.StateAt) || info.OutputAt.After(current.StateAt) {
			return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: current.StateAt, Attention: 5}, ask
		}
	}
	if providers.ComposerRunning(engine, screen.Lines, screen.CursorY) {
		freshNativeDone := recorded && current.State == state.Done && !info.InputAt.After(current.StateAt) && !info.OutputAt.After(current.StateAt)
		if !freshNativeDone || providers.ComposerWorkflowBanner(engine, screen.Lines, screen.CursorY) {
			// A stream replay dates its old OSC report by OutputAt, which may
			// already include this turn's spinner. The current screen wins even
			// when that reconstructed timestamp is newer than the user's input.
			at := info.InputAt
			if at.IsZero() || (current.State == state.Done && !info.InputAt.After(current.StateAt) && !info.OutputAt.IsZero()) {
				at = info.OutputAt
			}
			if at.IsZero() {
				at = current.StateAt
			}
			return terminalState{State: state.Working, StateText: "运行中", StateAt: at, Attention: 1}, nil
		}
	}
	// A notification-only CLI may finish without writing a native record or
	// clearing its old OSC status. An empty, idle input box ends that wait.
	// A recorded question stays pending until a running turn or new records
	// prove the answer was submitted (merely editing its draft is not enough).
	if current.State == state.Waiting && info.InputAt.After(current.StateAt) && ask == nil && providers.ComposerIdle(engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return terminalState{State: state.Done, StateText: "空闲", StateAt: info.OutputAt}, nil
	}
	return current, ask
}

// silentOther refines a managed CLI without hooks whose terminal went quiet
// (BG14-01). Quiet is not proof of an idle CLI: an approval dialog waits
// silently too. A CLI whose screen Loom recognises (Gemini CLI) is 「等你回答」
// while its dialog is up; one it cannot recognise is 「状态未知」, never
// 「空闲」. A screen that cannot be read changes nothing.
func (s *Server) silentOther(info ptyd.Info, p model.Profile, gs terminalState) terminalState {
	if gs.State != state.Done || !info.Alive {
		return gs
	}
	kind := providers.ComposerKind(p)
	if kind == "" {
		if gs.StateText == "空闲" {
			gs.StateText = "状态未知"
		}
		return gs
	}
	screen, err := s.manualScreen(info)
	if err != nil {
		return gs
	}
	return silentOtherFromScreen(kind, gs, screen)
}

func silentOtherFromScreen(kind string, gs terminalState, screen ptyd.Screen) terminalState {
	if providers.ComposerBlocked(kind, screen.Lines) {
		return terminalState{State: state.Waiting, StateText: "等你回答", StateAt: gs.StateAt, Attention: 5}
	}
	return gs
}

// noHookWait is why Loom may not type a message into the CLI without hooks
// in terminal id now ("" at its empty input box): every delivery into such a
// CLI asks this right before its paste (BG14-01 queue, BG32-01 terminal
// input). kind is providers.ComposerKind, name the CLI's display name.
//
// settle, for the look right before a write, waits up to noHookDraftWait for
// the box to empty: the CLI clears it only when it has drawn the previous
// message's Enter, which may lag the write (two sends in a row). A dialog
// refuses at once.
func (s *Server) noHookWait(ctx context.Context, kind, name, id string, settle, allowDraft bool) string {
	_, wait := s.noHookPrompt(ctx, kind, name, id, settle, allowDraft)
	return wait
}

func (s *Server) noHookPrompt(ctx context.Context, kind, name, id string, settle, allowDraft bool) (ptyd.KeyboardState, string) {
	if kind == "" {
		return ptyd.KeyboardState{}, fmt.Sprintf("Argo 认不出 %s 的输入框，不替它输入（它没有 hook，可能停在审批框上）；请在终端里直接输入", name)
	}
	deadline := time.Now().Add(noHookDraftWait)
	for {
		screen, err := s.screenContext(ctx, id)
		if err != nil {
			return ptyd.KeyboardState{}, "读不到终端屏幕，没有写入"
		}
		s.terminalObservations.noteLiveScreen(id, screen)
		if allowDraft {
			if !providers.ComposerBlocked(kind, screen.Lines) && providers.ComposerInputOpen(kind, screen.Lines, screen.CursorY) {
				return screen.Keyboard, ""
			}
		} else if providers.ComposerIdle(kind, screen.Lines, screen.CursorX, screen.CursorY) {
			return screen.Keyboard, ""
		}
		if !settle || providers.ComposerBlocked(kind, screen.Lines) || time.Now().After(deadline) || s.sleepContext(ctx, 50*time.Millisecond) != nil {
			if allowDraft {
				return ptyd.KeyboardState{}, fmt.Sprintf("%s 没停在输入框上（可能在等你批准），回到输入框后再送达", name)
			}
			return ptyd.KeyboardState{}, fmt.Sprintf("%s 没停在空输入框上（可能在等你批准），回到输入框后再送达", name)
		}
	}
}

// noHookDraftWait bounds how long the Enter check waits for a pasted draft
// to show in the CLI's input box: the CLI renders the paste after it reads
// it, which under load may take longer than the paste-to-Enter delay.
const noHookDraftWait = time.Second

// noHookEnterWait is why the Enter after draft may not go to the CLI
// without hooks in terminal id ("" once draft shows in its input box). A
// dialog on screen refuses at once; a draft that does not show within
// noHookDraftWait refuses too.
func (s *Server) noHookEnterWait(ctx context.Context, kind, name, id, draft string, keys ptyd.KeyboardState) string {
	refused := fmt.Sprintf("已粘贴到 %s，但它的输入框不在了（可能弹出了审批框），没有按回车", name)
	deadline := time.Now().Add(noHookDraftWait)
	for {
		screen, err := s.screenContext(ctx, id)
		if err != nil || providers.ComposerBlocked(kind, screen.Lines) {
			return refused
		}
		if screen.Keyboard != keys {
			return errKeyboardChanged.msg
		}
		if providers.ComposerOpen(kind, screen.Lines, screen.CursorY, draft) {
			return ""
		}
		if time.Now().After(deadline) || s.sleepContext(ctx, 50*time.Millisecond) != nil {
			return refused
		}
	}
}
