package server

// FT81-01: an agent CLI typed by hand into a plain terminal, whose native
// session is bound, is taken over in place. Argo types the CLI's own exit
// command only while it sits at its empty prompt, waits for the process to
// exit (never kills it), and resumes the same session through the session
// library's 「恢复」 path as a managed Agent. The page then puts the new
// terminal where the old one was.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

// adoptExitWait is how long Argo waits for the CLI to exit after its exit
// command (Codex 0.163 takes ~6 s to flush, Claude Code 2.1.289 0.2 s).
var adoptExitWait = 10 * time.Second

// exitCommand is the CLI's own command that ends it, typed at its prompt.
var exitCommand = map[string]string{"claude": "/exit", "codex": "/quit"}

func adoptRefuse(w http.ResponseWriter, code, msg string) {
	writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": code})
}

func (s *Server) adoptTerminal(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AwaitViewer bool   `json:"awaitViewer,omitempty"`
		Context     string `json:"context"`
		Cols        int    `json:"cols"`
		Rows        int    `json:"rows"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	id := r.PathValue("id")
	info, err := s.PTY.GetContext(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	info = s.resolveExternalTerminal(info, "")
	if agentOf(info) != nil {
		adoptRefuse(w, "managed", "它已经是 Argo 托管的 Agent")
		return
	}
	original, bound := s.takeoverAgent(r.Context(), info, false)
	if original.agent == nil || exitCommand[bound.Engine] == "" {
		adoptRefuse(w, "no_session", "没认出它的会话，无法转托管")
		return
	}
	context := body.Context
	if context == "" {
		context = info.Context
	}
	cols, rows := body.Cols, body.Rows
	if cols <= 0 || rows <= 0 {
		cols, rows = info.Cols, info.Rows
	}
	// Everything the resume needs is checked before the CLI gets a key: a
	// refusal after its exit would leave the user with nothing (BG133-01).
	action := sessionAction{AwaitViewer: body.AwaitViewer, WS: info.WS, Context: context, Cols: cols, Rows: rows}
	if info.Pinned {
		if t := strings.TrimSpace(info.Title); t != "" {
			action.Title = &t
		}
	}
	plan, refused := s.prepareAdoptSession(r.Context(), action, info.LastCommand, bound)
	if refused != nil {
		refused.write(w)
		return
	}
	if running, err := s.heldByArgo(plan.sess); err != nil {
		if errors.Is(err, providers.ErrTaskSessionBusy) {
			writeSessionBusy(w, err, running)
			return
		}
		fail(w, err)
		return
	}
	// A CLI elsewhere (an Orca pane, another terminal) runs the session too:
	// everyone but this terminal's own processes is asked now, not after the
	// exit (BG186-01).
	own := map[int]bool{}
	for _, p := range procid.Tree(info.PID) {
		own[p] = true
	}
	if err := providers.CheckExternalSessionExcept(plan.sess.Engine, plan.sess.Home, plan.sess.ID, func(pid int) bool { return own[pid] }); err != nil {
		writeSessionBusy(w, err, s.terminalOfHolder(err))
		return
	}
	cmd := exitCommand[bound.Engine]
	if !s.submitTakeover(w, r, info, original, cmd, s.readTakeoverForeground, s.writeOriginInput) {
		return
	}
	defer s.setAdopting(id, false)
	deadline := time.Now().Add(adoptExitWait)
	for procid.Start(bound.PID) == bound.ProcessStart {
		if time.Now().After(deadline) || !s.sleep(100*time.Millisecond) {
			adoptRefuse(w, "timeout", "发出 "+cmd+" 后它没有退出，已放弃；没有强制结束它，请在终端里看一下")
			return
		}
	}
	// From here on the request's context is not followed: the CLI has exited,
	// its session is resumed even if the client went away.
	view, refused := s.launchPlan(plan)
	if refused != nil {
		refused.write(w)
		return
	}
	writeJSON(w, http.StatusOK, adoptView{terminalView: s.terminalView(view), OldTerminalFree: !info.External && s.shellAlone(info)})
}

func (s *Server) prepareAdoptSession(ctx context.Context, action sessionAction, command string, bound providers.ManualSession) (*sessionPlan, *sessionRefusal) {
	action.Engine = bound.Engine
	action.Source = manualSessionSource(bound)
	if action.Source == "" {
		return nil, &sessionRefusal{err: sessions.ErrSourceChanged}
	}
	inputs := s.sessionLaunchInputs()
	if word := bound.StartupCommand(command); word != "" {
		profiles, err := inputs.profiles()
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
		profile, err := typedProfile(word, bound, profiles, inputs.env)
		if err != nil {
			return nil, &sessionRefusal{err: err}
		}
		if profile != nil {
			// Keep the exact match through resume. A second lookup by name
			// alone could select a different CLI with a case-folded name.
			action.Profile = profile.Name
			profiles = []model.Profile{*profile}
		}
		inputs.profiles = func() ([]model.Profile, error) { return profiles, nil }
	}
	return s.prepareSessionWith(ctx, action, bound.ID, false, inputs)
}

// adoptView is the taken-over Agent's terminal. OldTerminalFree: the old
// terminal's foreground is its shell alone, so the page may end it; a
// wrapper script still running after the CLI keeps it (BG133-02).
type adoptView struct {
	terminalView
	OldTerminalFree bool `json:"oldTerminalFree"`
}

// A learned wrapper can own the foreground while its child owns the native
// session. Check both identities, and wait for the innermost CLI to exit.
type takeoverForeground struct {
	agent   *terminalUnmanaged
	file    string // device/inode, independent of the indexed source path
	pid     int
	start   string
	wrapper providers.ForegroundProcess
}

// Neither the original plan nor a later write may use a cached binding. Under
// the submit lock skip display enrichment and waiting for signal replay.
func (s *Server) takeoverAgent(ctx context.Context, info ptyd.Info, locked bool) (takeoverForeground, providers.ManualSession) {
	if !info.Alive || info.PID <= 0 {
		return takeoverForeground{}, providers.ManualSession{}
	}
	procs := providers.ForegroundProcesses(info.PID)
	u, native := s.unmanagedReadWithCache(ctx, info, procs, unmanagedReadOpts{pollOnly: locked, requireLiveBinding: true}, nil)
	if native == nil || !u.identity.Valid() {
		return takeoverForeground{}, providers.ManualSession{}
	}
	fg := takeoverForeground{agent: u, file: nativeSource(native.Session.Transcript)}
	if fg.file == "" {
		return takeoverForeground{}, providers.ManualSession{}
	}
	if locked {
		fg.pid, fg.start = cliProcess(info, u.Engine, procs)
		fg.wrapper = sessionWrapper(info, procs, u.Engine, fg.pid, u.Session.Source)
		// Session and wrapper probes can block. Confirm the CLI still has
		// the foreground without walking the process tree again.
		if p, ok := procid.StatMeta(fg.pid); !ok || p.Start != fg.start || p.Zombie || p.PGID != p.TPGID {
			return takeoverForeground{}, providers.ManualSession{}
		}
	}
	return fg, native.Session
}

func (s *Server) readTakeoverForeground(ctx context.Context, original ptyd.Info) (takeoverForeground, error) {
	info, err := s.PTY.GetContext(ctx, original.ID)
	if err != nil || info.PID != original.PID || agentOf(info) != nil {
		return takeoverForeground{}, err
	}
	fg, _ := s.takeoverAgent(ctx, info, true)
	return fg, nil
}

// Hold the submit lock through both writes and recheck the original CLI,
// wrapper and record after each potentially blocking observation.
func (s *Server) submitTakeover(w http.ResponseWriter, r *http.Request, info ptyd.Info, before takeoverForeground, cmd string,
	read func(context.Context, ptyd.Info) (takeoverForeground, error), write func(context.Context, string, []byte, bool) error) (ok bool) {
	ctx, id := r.Context(), info.ID
	unlock, err := s.lockSubmitContext(ctx, id)
	if err != nil {
		fail(w, err)
		return false
	}
	defer unlock()
	if s.isAdopting(id) {
		adoptRefuse(w, "busy", "它正在转为托管")
		return false
	}
	// Screen IO can itself outlast the CLI. Check the live binding after it.
	// Only the first write needs an empty prompt: Enter submits our own text.
	screen, screenErr := s.screenContext(ctx, id)
	original := before.agent
	origin := original.identity
	for i, key := range []string{cmd, "\r"} {
		if i == 1 {
			if err := s.sleepContext(ctx, s.timing.enterDelay(origin.Engine)); err != nil {
				fail(w, err)
				return false
			}
		}
		fg, err := read(ctx, info)
		if err != nil {
			fail(w, err)
			return false
		}
		// Discovery may just have identified the parent as a CLI. When it
		// also names the session it will still hold it after its child exits.
		if wrapper := fg.wrapper; wrapper.PID != 0 {
			adoptRefuse(w, "wrapper", fmt.Sprintf("它由 %s（进程 %d）启动，%s 的参数里也带着这个会话；CLI 退出后会话仍被它占着，无法转托管。请在终端里退出 %s 后，从会话库「恢复」", wrapper.Name, wrapper.PID, wrapper.Name, wrapper.Name))
			return false
		}
		u := fg.agent
		if u == nil || !origin.Matches(u.identity) || before.file != fg.file || original.Session.Source != u.Session.Source ||
			original.ownerPID != u.ownerPID || original.ownerStart != u.ownerStart {
			adoptRefuse(w, "no_session", "原终端的前台进程或会话已变化，已停止转托管")
			return false
		}
		if fg.pid != origin.PID || fg.start != origin.Start {
			adoptRefuse(w, "no_session", "找不到原会话的前台进程，已停止转托管")
			return false
		}
		if err := ctx.Err(); err != nil {
			fail(w, err)
			return false
		}
		if i == 0 {
			if busy := adoptBusy(u, screen, screenErr); busy != "" {
				adoptRefuse(w, "busy", busy)
				return false
			}
			s.setAdopting(id, true)
			defer func() {
				if !ok {
					s.setAdopting(id, false)
				}
			}()
		}
		if err := write(ctx, id, []byte(key), false); err != nil {
			fail(w, err)
			return false
		}
	}
	return true
}

// shellAlone reports that terminal info's foreground is its shell alone
// again, waiting up to a second for the shell to take it back after the CLI
// exited.
func (s *Server) shellAlone(info ptyd.Info) bool {
	deadline := time.Now().Add(time.Second)
	for {
		procs := providers.ForegroundProcesses(info.PID)
		if len(procs) == 1 && procs[0].PID == info.PID {
			return true
		}
		if time.Now().After(deadline) || !s.sleep(50*time.Millisecond) {
			return false
		}
	}
}

// adoptBusy is why the CLI may not get its exit command now: a turn runs or
// waits on the user (its own records), or its prompt is not empty on screen
// (a draft, a dialog). "" at an empty prompt.
func adoptBusy(u *terminalUnmanaged, screen ptyd.Screen, err error) string {
	switch state.State(u.State) {
	case state.Working, state.Waiting:
		return "它正在工作或等你回答，没有发送任何按键；等它停下后再转"
	}
	if err != nil || !providers.ComposerIdle(u.Session.Engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return "它的输入框里有内容或停在对话框上，没有发送任何按键；等它停在空输入框时再转"
	}
	return ""
}

// cliProcess is the foreground process of terminal info that is the engine's
// CLI, with its start identity; 0 when there is none. A wrapper the user
// typed reads as the engine too (LearnStartupCommand), so the innermost
// match is the CLI: the wrapper outlives it and runs its own next steps.
func cliProcess(info ptyd.Info, engine string, procs []providers.ForegroundProcess) (int, string) {
	pid, start, depth := 0, "", -1
	classifier := providers.NewProcessClassifier()
	for _, p := range procs {
		if e, _ := classifier.Engine(p); e != engine {
			continue
		}
		if d := depthUnder(p.PID, info.PID); d > depth {
			pid, start, depth = p.PID, p.Start, d
		}
	}
	return pid, start
}

// sessionWrapper is a foreground process of terminal info other than the
// CLI pid that carries the same record (a wrapper typed with the session's
// arguments): it still holds the session once the CLI exited, so the resume
// would be refused (BG133-01).
func sessionWrapper(info ptyd.Info, procs []providers.ForegroundProcess, engine string, pid int, source string) providers.ForegroundProcess {
	for _, p := range procs {
		if p.PID == pid || p.PID == info.PID {
			continue
		}
		if ms, ok := providers.BindManualSession(engine, []providers.ForegroundProcess{p}); ok && manualSessionSource(ms) == source {
			return p
		}
	}
	return providers.ForegroundProcess{}
}

// depthUnder is how many parents lie between pid and its ancestor root
// (bounded; a process not under root counts as 0).
func depthUnder(pid, root int) int {
	for d := 0; d < 64; d++ {
		st, ok := procid.StatMeta(pid)
		if !ok || st.PPID <= 1 {
			return 0
		}
		if st.PPID == root {
			return d + 1
		}
		pid = st.PPID
	}
	return 0
}

// Prefer the typed path, then an alias of that file, then a unique command
// basename in the bound home. Only an unknown command defers to resume defaults.
func typedProfile(word string, bound providers.ManualSession, profiles []model.Profile, env []string) (*model.Profile, error) {
	const (
		byName = iota + 1
		byFile
		byPath
	)
	base, full := filepath.Base(word), filepath.IsAbs(word)
	home := providers.TranscriptHome(bound.Engine, bound.Transcript)
	var selected, otherHome *model.Profile
	var best int
	var ambiguous bool
	for i := range profiles {
		p := &profiles[i]
		if p.Engine != bound.Engine {
			continue
		}
		var match int
		switch {
		case full && !p.Alias && (p.Command == word || p.Path == word):
			match = byPath
		case full && !p.Alias && best < byPath && sameFile(word, p.Path):
			match = byFile
		case !full && filepath.Base(p.Command) == base:
			match = byName
		default:
			continue
		}
		if match < best {
			continue
		}
		if match > best {
			best, selected, otherHome, ambiguous = match, nil, nil, false
		}
		if providers.CheckNativeHome(home, *p, env) != nil {
			otherHome = p
			continue
		}
		ambiguous = selected != nil
		selected = p
	}
	if ambiguous {
		return nil, invalid("多个 CLI 配置匹配启动命令，请选择用哪个 CLI 恢复")
	}
	if selected == nil {
		return otherHome, nil // shared preparation reports the home mismatch
	}
	return selected, nil
}
