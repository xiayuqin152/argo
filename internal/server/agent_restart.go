package server

// 「重启 Agent（接着当前会话）」 (FT13-02): the CLI hangs, or its config
// changed (~/.codex/config.toml, Claude settings/MCP) and needs a new process.
// POST /api/agents/{run}/restart ends the run's terminal and starts the same
// run again on its native session — same run id, profile, directory, context
// and pinned title — through the restore path (restore.Service.Reopen):
//
//	POST /api/agents/{run}/restart {profile?, force?, cols?, rows?, codexContext?}
//	  → {terminal: terminalView, old, resumed, profile, from?}
//
// profile starts it on another CLI of the same engine instead (「切换 CLI」,
// the status bar's account switch): the same session, so only a CLI whose
// session home is the run's own qualifies (providers.CheckSwitchProfile); it
// is refused before anything is ended. The manifest keeps the new profile
// from the new launch on, and `from` names the one it left.
//
// Nothing is ended unless the run can be resumed (a native session on disk)
// and is between turns: working or waiting answers 409 code "busy" (stop it
// with 「打断」 first, or force:true for a CLI that no longer reacts). The old
// launch ends as user_restart (UD-02), which 「全部续接」 never offers. The new
// launch starts only after the old wrapper is gone, so the session is not
// written by two CLIs and Codex has flushed it (measured, interrupt_agent
// report round 3). A restart whose launch failed leaves the run ended as
// user_restart without a terminal; the same call retries it. When the CLI
// already exited and the terminal returned to a shell, the shell is left open
// and the resumed Agent starts beside it; its earlier exit reason is kept.

import (
	"errors"
	"net/http"
	"sort"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

// restartWait bounds the wait for the old wrapper to exit after its terminal
// is killed (ptyd: SIGHUP, SIGKILL after 3 s; the wrapper stops its CLI 3 s
// after a hangup).
var restartWait = 10 * time.Second

type restartResult struct {
	Terminal terminalView `json:"terminal"`
	Old      string       `json:"old,omitempty"` // the terminal it replaces ("" on a retry)
	Resumed  bool         `json:"resumed"`
	Profile  string       `json:"profile"`        // the CLI profile it runs on now
	From     string       `json:"from,omitempty"` // the profile it left, when it was switched
}

func (s *Server) agentRestart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AwaitViewer  bool                     `json:"awaitViewer,omitempty"`
		Force        bool                     `json:"force"`
		Fresh        bool                     `json:"fresh,omitempty"`
		Profile      string                   `json:"profile"`
		Model        string                   `json:"model"`
		Target       *terminalAgentIdentity   `json:"target,omitempty"`
		Cols         int                      `json:"cols"`
		Rows         int                      `json:"rows"`
		CodexContext model.CodexContextUpdate `json:"codexContext,omitzero"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	res, err := s.restartAgentWithModelOptions(r.PathValue("run"), body.Force, body.Fresh, body.Cols, body.Rows, body.Profile, body.CodexContext, body.Model, body.Target, body.AwaitViewer)
	var busy errBusy
	switch {
	case errors.As(err, &busy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "busy"})
	case err != nil:
		queueFail(w, err)
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// errBusy refuses to restart a run in the middle of a turn.
type errBusy struct{ msg string }

func (e errBusy) Error() string { return e.msg }

// switchTarget is the profile a restart of m asks for: nil for the run's own
// (no profile named, or its own), else the checked one.
func switchTarget(m model.Manifest, name string, env []string) (*model.Profile, error) {
	p := m.Profile
	if name != "" {
		selected, err := findProfile(name)
		if err != nil {
			return nil, err
		}
		if selected.Name != m.Profile.Name {
			p = selected
		}
	}
	if err := providers.CheckSwitchProfile(m, p, env); err != nil {
		return nil, invalid("%s", err.Error())
	}
	if p.Name == m.Profile.Name {
		return nil, nil
	}
	return &p, nil
}

func (s *Server) restartAgent(run string, force bool, cols, rows int, profile string, update model.CodexContextUpdate, viewer ...bool) (restartResult, error) {
	return s.restartAgentWithModel(run, force, cols, rows, profile, update, "", nil, viewer...)
}

func (s *Server) restartAgentWithModel(run string, force bool, cols, rows int, profile string, update model.CodexContextUpdate, selected string, expected *terminalAgentIdentity, viewer ...bool) (restartResult, error) {
	return s.restartAgentWithModelOptions(run, force, false, cols, rows, profile, update, selected, expected, viewer...)
}

func (s *Server) restartAgentWithModelOptions(run string, force, fresh bool, cols, rows int, profile string, update model.CodexContextUpdate, selected string, expected *terminalAgentIdentity, viewer ...bool) (restartResult, error) {
	if s.ReopenAgent == nil || s.AgentResumable == nil {
		return restartResult{}, errors.New("这个 Argo 不支持重启 Agent")
	}
	if _, dup := s.restarting.LoadOrStore(run, ptyd.Info{}); dup {
		return restartResult{}, errHeld{"正在重启这个 Agent，稍候"}
	}
	defer s.restarting.Delete(run)
	m, err := store.Manifest(run)
	if err != nil {
		return restartResult{}, errNoAgent
	}
	if fresh {
		if selected == "" {
			return restartResult{}, invalid("fresh 仅用于 0 轮 Codex 模型切换")
		}
		if force {
			return restartResult{}, invalid("切换模型只能在空闲时进行，不支持强制重启")
		}
		if m.Profile.Engine != "codex" {
			return restartResult{}, invalid("仅 0 轮 Codex 新会话支持 fresh 模式切换模型")
		}
		if m.ForkSourceID != "" {
			return restartResult{}, errHeld{"这个 Codex 是分叉会话，带有父会话上下文，不能使用新建会话切换模型；请刷新后按续接方式切换"}
		}
		if s.AgentResumable(m) || providers.BindExplicit(m).SessionID != "" || providers.LiveCodexThread(m) != "" {
			return restartResult{}, errHeld{"这个 Codex 已有原生会话，不能使用新建会话切换模型；请刷新后按续接方式切换"}
		}
	} else if !s.AgentResumable(m) {
		return restartResult{}, errHeld{"这个 Agent 没有可以续接的原生会话（还没收到第一条消息，或不是 Claude Code / Codex），没有重启"}
	}
	var to *model.Profile
	if !fresh || profile != "" {
		env, _ := s.agentEnv(m.CWD)
		if to, err = switchTarget(m, profile, env); err != nil {
			return restartResult{}, err
		}
	} else if err := providers.CheckInPlaceResume(m); err != nil {
		return restartResult{}, invalid("%s", err)
	}
	// Even the current CLI may have disappeared since launch. Check it
	// before ending the old terminal, including on a fresh model switch.
	target := m.Profile
	if to != nil {
		target = *to
	}
	if _, err := profileExecutable(target); err != nil {
		return restartResult{}, invalid("%s 未安装或不在 PATH 中", target.Command)
	}
	var expectedSession restore.SessionKey
	if selected != "" {
		if force {
			return restartResult{}, invalid("切换模型只能在空闲时进行，不支持强制重启")
		}
		target, err = providers.WithModel(target, selected)
		if err != nil {
			return restartResult{}, invalid("%s", err)
		}
		to = &target
		if fresh {
			if s.ReopenAgentFreshModel == nil {
				return restartResult{}, errors.New("这个 Argo 不支持 0 轮 Codex 模型切换")
			}
		} else if s.ReopenAgentModel == nil {
			return restartResult{}, errors.New("这个 Argo 不支持保留会话身份的模型切换")
		}
		// Serialize the idle check and restart against Argo queue writes. No
		// pending message is reassigned a model or discarded by this operation.
		release, session, err := s.holdModelSwitchWith(m, expected, fresh)
		if err != nil {
			return restartResult{}, err
		}
		defer release()
		expectedSession = session
	}
	if update.Present {
		checked := m
		checked.Profile = target
		if err := update.Apply(&checked); err != nil {
			return restartResult{}, invalid("%s", err)
		}
		if s.ReopenAgentWithContext == nil {
			return restartResult{}, errors.New("这个 Argo 不支持修改 Codex LD 上下文选项")
		}
	}
	awaitViewer, err := s.viewerIntent(target.Engine, len(viewer) > 0 && viewer[0])
	if err != nil {
		return restartResult{}, err
	}
	if awaitViewer && !fresh && s.ReopenAgentWithContext == nil {
		return restartResult{}, errors.New("这个 Argo 不支持等待页面就绪的重启，没有结束旧终端")
	}
	info, err := s.agentViewTerminal(run)
	if err != nil {
		if !errors.Is(err, errNoAgent) {
			return restartResult{}, err
		}
		// Only a restart that ended the old launch and failed to start the
		// new one is retried here; anything else is reopened from 最近关闭.
		if !s.canRetryRestart(m) {
			return restartResult{}, errNoAgent
		}
		if s.StopAgentIDE != nil {
			s.StopAgentIDE(run)
		}
		return s.relaunchMode(m, to, "", "", "", cols, rows, update, expectedSession, fresh, awaitViewer)
	}
	released := endedAgentOf(info) != nil
	if !released && info.Alive && !force {
		v, err := s.agents.team(run, info.ID)
		if err != nil {
			return restartResult{}, err
		}
		switch v.State {
		case state.Working:
			return restartResult{}, errBusy{"Agent 正在运行这一轮：先「打断」再重启，或强制重启（这一轮还没写进会话的内容会丢）"}
		case state.Waiting:
			return restartResult{}, errBusy{"Agent 在等你回答：先在终端里回答或拒绝再重启，或强制重启"}
		}
	}
	// Until the new terminal exists, the Agent's detail reads still name
	// the old one (restartingTerminal), so open pages see no 404 gap.
	s.restarting.Store(run, info)
	title := ""
	if info.Pinned {
		title = info.Title
	}
	launch := m.LaunchID
	if released {
		// The old CLI is already gone. Its terminal is now the user's shell:
		// keep it open and start the resumed Agent beside it. No old terminal
		// is named, so the page opens a new tab instead of swapping the shell
		// out of its pane.
		if s.StopAgentIDE != nil {
			s.StopAgentIDE(run)
		}
		return s.relaunchMode(m, to, "", info.Context, title, cols, rows, update, expectedSession, fresh, awaitViewer)
	}
	if err := s.PTY.Kill(info.ID); err != nil {
		return restartResult{}, err
	}
	// The old launch's reason: pending now, written once its wrapper is gone
	// and before the relaunch gives the run a new launch id.
	s.ends.restarted(run, launch, time.Now())
	deadline := time.Now().Add(restartWait)
	for providers.RunProcessAlive(run) {
		if time.Now().After(deadline) {
			return restartResult{}, errors.New("旧的 Agent 进程还没退出，没有重新启动；稍后再点一次「重启」")
		}
		if !s.sleep(50 * time.Millisecond) {
			return restartResult{}, errors.New("Argo 正在退出")
		}
	}
	s.ends.settle(run)
	if s.StopAgentIDE != nil {
		s.StopAgentIDE(run)
	}
	return s.relaunchMode(m, to, info.ID, info.Context, title, cols, rows, update, expectedSession, fresh, awaitViewer)
}

// Shared by ordinary restarts and identity-constrained Chat model retries.
func (s *Server) canRetryRestart(m model.Manifest) bool {
	s.ends.settle(m.ID) // a timed-out restart's verdict may still wait
	var rt model.Runtime
	return store.Read(m.ID, "runtime.json", &rt) == nil && rt.LaunchID == m.LaunchID && rt.EndReason == model.EndUserRestart && !providers.RunProcessAlive(m.ID)
}

// restartingTerminal is the terminal a run had before its 「重启」 ended it,
// while the restart has not started the new one yet.
func (s *Server) restartingTerminal(run string) (ptyd.Info, bool) {
	v, ok := s.restarting.Load(run)
	if !ok {
		return ptyd.Info{}, false
	}
	info, _ := v.(ptyd.Info)
	return info, info.ID != ""
}

func (s *Server) relaunch(m model.Manifest, to *model.Profile, old, context, title string, cols, rows int, update model.CodexContextUpdate, expectedSession restore.SessionKey, viewer ...bool) (restartResult, error) {
	return s.relaunchMode(m, to, old, context, title, cols, rows, update, expectedSession, false, viewer...)
}

func (s *Server) relaunchMode(m model.Manifest, to *model.Profile, old, context, title string, cols, rows int, update model.CodexContextUpdate, expectedSession restore.SessionKey, fresh bool, viewer ...bool) (restartResult, error) {
	var info ptyd.Info
	var resumed bool
	var err error
	awaitViewer := len(viewer) > 0 && viewer[0]
	if fresh {
		info, resumed, err = s.ReopenAgentFreshModel(m.WorkspaceID, m.ID, context, title, cols, rows, to, update, awaitViewer)
	} else if expectedSession.ID != "" {
		info, resumed, err = s.ReopenAgentModel(m.WorkspaceID, m.ID, context, title, cols, rows, to, update, expectedSession, awaitViewer)
	} else if update.Present || awaitViewer {
		info, resumed, err = s.ReopenAgentWithContext(m.WorkspaceID, m.ID, context, title, cols, rows, to, update, awaitViewer)
	} else {
		info, resumed, err = s.ReopenAgent(m.WorkspaceID, m.ID, context, title, cols, rows, to)
	}
	if err != nil {
		if errors.Is(err, restore.ErrSessionChanged) {
			if expectedSession.ID != "" || fresh {
				return restartResult{}, errHeld{"原聊天会话已变化，请重新打开模型选择"}
			}
			return restartResult{}, errHeld{"原聊天会话已变化，请确认当前会话后重试"}
		}
		return restartResult{}, errors.New("旧终端已结束，但没能重新启动：" + err.Error() + "；可以再点一次「重启」")
	}
	res := restartResult{Terminal: s.terminalView(info), Old: old, Resumed: resumed, Profile: m.Profile.Name}
	if to != nil {
		res.Profile, res.From = to.Name, m.Profile.Name
	}
	return res, nil
}

// switchRow is one live Agent of GET /api/agents/profile-switch.
type switchRow struct {
	Run  string `json:"run"`
	From string `json:"from"`          // its profile now
	OK   bool   `json:"ok"`            // a restart on the target can continue its session
	Why  string `json:"why,omitempty"` // why not
}

// agentProfileSwitch is GET /api/agents/profile-switch?to=<profile>: the
// Agents with a current terminal or a released shell, on any workspace, that run another profile of
// the target's engine, and for each whether restarting it on the target
// (POST /api/agents/{run}/restart {profile}) can continue its session. It
// reads and decides with the same checks the restart makes, and changes
// nothing; whether a turn is running stays with the page's cards, which are
// fresher than any list.
//
//	→ {to, engine, agents: [{run, from, ok, why?}]}
func (s *Server) agentProfileSwitch(w http.ResponseWriter, r *http.Request) {
	if s.AgentResumable == nil {
		fail(w, errors.New("这个 Argo 不支持重启 Agent"))
		return
	}
	target, err := findProfile(r.URL.Query().Get("to"))
	if err != nil {
		fail(w, err)
		return
	}
	terms, err := s.agentCardTerminals()
	if err != nil {
		fail(w, err)
		return
	}
	rows := []switchRow{}
	login := s.loginEnvSnapshot()
	for run := range terms {
		m, err := store.Manifest(run)
		if err != nil || m.Profile.Engine != target.Engine || m.Profile.Name == target.Name {
			continue
		}
		row := switchRow{Run: run, From: m.Profile.Name, OK: true}
		if !s.AgentResumable(m) {
			row.OK, row.Why = false, "还没有可以续接的原生会话（还没收到第一条消息）"
		} else if err := providers.CheckSwitchProfile(m, target, login); err != nil {
			row.OK, row.Why = false, err.Error()
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Run > rows[j].Run })
	writeJSON(w, http.StatusOK, map[string]any{"to": target.Name, "engine": target.Engine, "agents": rows})
}
