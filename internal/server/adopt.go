package server

// FT81-01: an agent CLI typed by hand into a plain terminal, whose native
// session is bound, is taken over in place. Argo types the CLI's own exit
// command only while it sits at its empty prompt, waits for the process to
// exit (never kills it), and resumes the same session through the session
// library's 「恢复」 path as a managed Agent. The page then puts the new
// terminal where the old one was.

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/procid"
	"loom/internal/ptyd"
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
	info, err := s.PTY.Get(id)
	if err != nil {
		fail(w, err)
		return
	}
	info = s.resolveExternalTerminal(info, "")
	if agentOf(info) != nil {
		adoptRefuse(w, "managed", "它已经是 Argo 托管的 Agent")
		return
	}
	u := s.unmanagedOf(info)
	if u == nil || u.Session == nil || exitCommand[u.Session.Engine] == "" {
		adoptRefuse(w, "no_session", "没认出它的会话，无法转托管")
		return
	}
	engine := u.Session.Engine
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
	action := sessionAction{AwaitViewer: body.AwaitViewer, WS: info.WS, Engine: engine, Profile: typedProfile(info.LastCommand, engine), Context: context, Cols: cols, Rows: rows}
	if info.Pinned {
		if t := strings.TrimSpace(info.Title); t != "" {
			action.Title = &t
		}
	}
	plan, refused := s.prepareSession(r.Context(), action, u.Session.ID, false)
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
	cmd := exitCommand[engine]
	pid, start, ok := s.exitForTakeover(w, r, info, u, cmd)
	if !ok {
		return
	}
	defer s.setAdopting(id, false)
	deadline := time.Now().Add(adoptExitWait)
	for procid.Start(pid) == start {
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

// adoptView is the taken-over Agent's terminal. OldTerminalFree: the old
// terminal's foreground is its shell alone, so the page may end it; a
// wrapper script still running after the CLI keeps it (BG133-02).
type adoptView struct {
	terminalView
	OldTerminalFree bool `json:"oldTerminalFree"`
}

// exitForTakeover types cmd, the CLI's exit command, and its Enter into
// terminal info, holding its submit lock from the look to the Enter, and
// marks the terminal as being taken over (the caller clears the mark). It
// sends no key while the CLI works, asks or shows a draft, nor once the
// request is gone (it may have waited for the lock). It returns the CLI's
// process and start identity as they were before the keys; ok false:
// refused, the response written.
func (s *Server) exitForTakeover(w http.ResponseWriter, r *http.Request, info ptyd.Info, u *terminalUnmanaged, cmd string) (pid int, start string, ok bool) {
	id, engine := info.ID, u.Session.Engine
	defer s.lockSubmit(id)()
	if s.isAdopting(id) {
		adoptRefuse(w, "busy", "它正在转为托管")
		return 0, "", false
	}
	if busy := s.adoptBusy(info, u); busy != "" {
		adoptRefuse(w, "busy", busy)
		return 0, "", false
	}
	if pid, start = cliProcess(info, engine); pid == 0 || start == "" {
		adoptRefuse(w, "no_session", "找不到它的进程，无法转托管")
		return 0, "", false
	}
	if wrapper, ok := sessionWrapper(info, engine, pid, u.Session.ID); ok {
		adoptRefuse(w, "wrapper", fmt.Sprintf("它由 %s（进程 %d）启动，%s 的参数里也带着这个会话；CLI 退出后会话仍被它占着，无法转托管。请在终端里退出 %s 后，从会话库「恢复」", wrapper.Name, wrapper.PID, wrapper.Name, wrapper.Name))
		return 0, "", false
	}
	if err := r.Context().Err(); err != nil {
		fail(w, err)
		return 0, "", false
	}
	s.setAdopting(id, true)
	if err := s.PTY.InputOrigin(id, []byte(cmd), false); err != nil {
		s.setAdopting(id, false)
		fail(w, err)
		return 0, "", false
	}
	if !s.sleep(s.timing.enterDelay(engine)) {
		s.setAdopting(id, false)
		fail(w, errors.New("Argo 正在退出"))
		return 0, "", false
	}
	if err := s.PTY.InputOrigin(id, []byte("\r"), false); err != nil {
		s.setAdopting(id, false)
		fail(w, err)
		return 0, "", false
	}
	return pid, start, true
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
func (s *Server) adoptBusy(info ptyd.Info, u *terminalUnmanaged) string {
	switch state.State(u.State) {
	case state.Working, state.Waiting:
		return "它正在工作或等你回答，没有发送任何按键；等它停下后再转"
	}
	screen, err := resumeScreen(s, info.ID)
	if err != nil || !providers.ComposerIdle(u.Session.Engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return "它的输入框里有内容或停在对话框上，没有发送任何按键；等它停在空输入框时再转"
	}
	return ""
}

// cliProcess is the foreground process of terminal info that is the engine's
// CLI, with its start identity; 0 when there is none. A wrapper the user
// typed reads as the engine too (LearnStartupCommand), so the innermost
// match is the CLI: the wrapper outlives it and runs its own next steps.
func cliProcess(info ptyd.Info, engine string) (int, string) {
	pid, start, depth := 0, "", -1
	for _, p := range providers.ForegroundProcesses(info.PID) {
		if e, _ := providers.UnmanagedProcessEngine([]providers.ForegroundProcess{p}); e != engine {
			continue
		}
		if d := depthUnder(p.PID, info.PID); d > depth {
			pid, start, depth = p.PID, p.Start, d
		}
	}
	if pid != 0 && start == "" {
		start = procid.Start(pid)
	}
	return pid, start
}

// sessionWrapper is a foreground process of terminal info other than the
// CLI pid that carries session id too (a wrapper typed with the session's
// arguments): it still holds the session once the CLI exited, so the resume
// would be refused (BG133-01).
func sessionWrapper(info ptyd.Info, engine string, pid int, id string) (providers.ForegroundProcess, bool) {
	for _, p := range providers.ForegroundProcesses(info.PID) {
		if p.PID == pid || p.PID == info.PID {
			continue
		}
		if ms, ok := providers.BindManualSession(engine, []providers.ForegroundProcess{p}); ok && ms.ID == id {
			return p, true
		}
	}
	return providers.ForegroundProcess{}, false
}

// depthUnder is how many parents lie between pid and its ancestor root
// (bounded; a process not under root counts as 0).
func depthUnder(pid, root int) int {
	for d := 0; d < 64; d++ {
		st, ok := procid.Stat(pid)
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

// typedProfile is the profile whose command the user typed (the shell's
// recorded command line: the wrapper resumes with the same wrapper), "" for
// the engine's default.
func typedProfile(line, engine string) string {
	for _, word := range strings.Fields(line) {
		if strings.Contains(word, "=") && !strings.HasPrefix(word, "/") {
			continue // VAR=value
		}
		profiles, err := providers.Profiles()
		if err != nil {
			return ""
		}
		for _, p := range profiles {
			if p.Engine == engine && filepath.Base(p.Command) == filepath.Base(word) {
				return p.Name
			}
		}
		return ""
	}
	return ""
}
