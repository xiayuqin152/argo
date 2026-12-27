package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	agentusage "loom/internal/agent/usage"
	"loom/internal/control"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

// autoManageSettingsView is GET/PUT /api/agents/auto-manage/settings.
type autoManageSettingsView struct {
	Enabled  bool `json:"enabled"`
	Defaults struct {
		Enabled bool `json:"enabled"`
	} `json:"defaults"`
}

func autoManageSettingsAnswer() (autoManageSettingsView, error) {
	on, err := providers.AutoManageEnabled()
	if err != nil {
		return autoManageSettingsView{}, err
	}
	v := autoManageSettingsView{Enabled: on}
	v.Defaults.Enabled = providers.DefaultAutoManageEnabled()
	return v, nil
}

// autoManageSettings serves GET /api/agents/auto-manage/settings.
func (s *Server) autoManageSettings(w http.ResponseWriter, r *http.Request) {
	v, err := autoManageSettingsAnswer()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// updateAutoManageSettings serves PUT /api/agents/auto-manage/settings {enabled}.
func (s *Server) updateAutoManageSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeStrict(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if body.Enabled == nil {
		fail(w, invalid("需要 enabled"))
		return
	}
	if err := providers.SetAutoManageEnabled(*body.Enabled); err != nil {
		fail(w, err)
		return
	}
	s.StartAutoAliases()
	v, err := autoManageSettingsAnswer()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// StartAutoAliases keeps startup and settings responses independent of slow
// probes. Only a complete catalog can apply hide-only shell overrides.
func (s *Server) StartAutoAliases() {
	s.goBG(func() {
		// An older startup scan must not overwrite a later profile edit.
		s.aliasRefreshMu.Lock()
		defer s.aliasRefreshMu.Unlock()
		profiles, err := s.launchProfiles(s.launchContext())
		if err == nil {
			err = ptyd.RefreshAutoAliases(profiles)
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("auto-manage: refresh shell aliases: %v", err)
		}
	})
}

type promoteRequest struct {
	Command  string            `json:"command"`
	Args     []string          `json:"args,omitempty"`
	CWD      string            `json:"cwd,omitempty"`
	EnvHints map[string]string `json:"envHints,omitempty"`
	Alias    bool              `json:"alias,omitempty"`
}

type promoteResponse struct {
	Promote  bool     `json:"promote"`
	Reason   string   `json:"reason,omitempty"`
	Run      string   `json:"run,omitempty"`
	Launch   string   `json:"launch,omitempty"`
	ExecPath string   `json:"execPath,omitempty"`
	Argv     []string `json:"argv,omitempty"`
	ExtraEnv []string `json:"extraEnv,omitempty"`
}

type promoteEvaluation struct {
	term         ptyd.Info
	profile      model.Profile
	cli          string
	plan         providers.InvocationPlan
	shellCWD     string
	effectiveCWD string
	nativeHome   string
	peerStart    string
}

// promoteCallerVerifier validates peer ancestry, controlling TTY, and
// foreground PGRP; replaceable only by white-box tests.
var promoteCallerVerifier = defaultVerifyPromoteCaller

// pendingPromoteTTL bounds how long an unactivated promotion waits for
// `argo _agent` to call terminal.promote.attach before removing the unused run.
var pendingPromoteTTL = 10 * time.Second

type pendingPromoteKey struct {
	srv    *Server
	run    string
	launch string
}

type pendingPromoteEntry struct {
	manifest     model.Manifest
	termID       string
	ws           string
	peerPID      int
	peerStart    string
	meta         json.RawMessage
	autoTitle    string
	effectiveCWD string
	timer        *time.Timer
	stopCtx      func() bool
}

var (
	pendingPromotesMu sync.Mutex
	pendingPromotes   = map[pendingPromoteKey]*pendingPromoteEntry{}
	inFlightPromotes  = map[*Server]int{}
)

func registerPendingPromote(s *Server, entry *pendingPromoteEntry) {
	key := pendingPromoteKey{srv: s, run: entry.manifest.ID, launch: entry.manifest.LaunchID}
	pendingPromotesMu.Lock()
	pendingPromotes[key] = entry
	entry.timer = time.AfterFunc(pendingPromoteTTL, func() {
		expirePendingPromote(key, entry)
	})
	if s.ctx != nil {
		entry.stopCtx = context.AfterFunc(s.ctx, func() {
			expirePendingPromote(key, entry)
		})
	}
	pendingPromotesMu.Unlock()
}

func expirePendingPromote(key pendingPromoteKey, entry *pendingPromoteEntry) {
	pendingPromotesMu.Lock()
	if pendingPromotes[key] != entry {
		pendingPromotesMu.Unlock()
		return
	}
	delete(pendingPromotes, key)
	t := entry.timer
	entry.timer = nil
	stop := entry.stopCtx
	entry.stopCtx = nil
	pendingPromotesMu.Unlock()
	if t != nil {
		t.Stop()
	}
	if stop != nil {
		stop()
	}
	// Only remove the run directory if `argo _agent` never started (no runtime.json).
	if _, rerr := store.ReadLaunchRuntime(entry.manifest); errors.Is(rerr, os.ErrNotExist) {
		if dir, err := store.Dir(entry.manifest.ID); err == nil {
			_ = os.RemoveAll(dir)
		}
		if key.srv != nil && key.srv.StopAgentIDE != nil {
			key.srv.StopAgentIDE(entry.manifest.ID)
		}
		if key.srv != nil && key.srv.OnAgentTerminalClosed != nil {
			key.srv.OnAgentTerminalClosed(entry.ws, entry.manifest.ID)
		}
	}
}

func (s *Server) HasPendingPromotes() bool {
	if s == nil {
		return false
	}
	pendingPromotesMu.Lock()
	defer pendingPromotesMu.Unlock()
	if inFlightPromotes[s] > 0 {
		return true
	}
	for key := range pendingPromotes {
		if key.srv == s {
			return true
		}
	}
	return false
}

func consumePendingPromote(s *Server, run, launch, termID string, peer int) (*pendingPromoteEntry, func(), string) {
	key := pendingPromoteKey{srv: s, run: run, launch: launch}
	pendingPromotesMu.Lock()
	entry, ok := pendingPromotes[key]
	if !ok {
		pendingPromotesMu.Unlock()
		return nil, nil, "no_pending_promotion"
	}
	if termID != entry.termID || peer != entry.peerPID || entry.peerStart == "" || procid.Start(peer) != entry.peerStart {
		pendingPromotesMu.Unlock()
		return nil, nil, "promote_attach_mismatch"
	}
	delete(pendingPromotes, key)
	if s != nil {
		inFlightPromotes[s]++
	}
	t := entry.timer
	entry.timer = nil
	stop := entry.stopCtx
	entry.stopCtx = nil
	pendingPromotesMu.Unlock()
	if t != nil {
		t.Stop()
	}
	if stop != nil {
		stop()
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if s == nil {
				return
			}
			pendingPromotesMu.Lock()
			if inFlightPromotes[s] <= 1 {
				delete(inFlightPromotes, s)
			} else {
				inFlightPromotes[s]--
			}
			pendingPromotesMu.Unlock()
		})
	}
	return entry, release, ""
}

type promoteAttachRequest struct {
	Run    string `json:"run"`
	Launch string `json:"launch"`
}

// RegisterAutoManageControl registers terminal.promote.check,
// terminal.promote, and terminal.promote.attach on the control socket.
func (s *Server) RegisterAutoManageControl(srv *control.Server) {
	if srv == nil {
		return
	}
	srv.Handle("terminal.promote.check", s.handlePromoteCheck)
	srv.Handle("terminal.promote", s.handlePromote)
	srv.Handle("terminal.promote.attach", s.handlePromoteAttach)
}

func (s *Server) handlePromoteCheck(ctx context.Context, req control.Request) (any, error) {
	var p promoteRequest
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return promoteResponse{Promote: false, Reason: "bad_params"}, nil
		}
	}
	_, decline := s.evaluatePromote(ctx, req, p)
	if decline != nil {
		return *decline, nil
	}
	return promoteResponse{Promote: true}, nil
}

func isSafeClaudeSessionID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") {
		return false
	}
	return !strings.ContainsAny(id, "/\\*?[]\x00\r\n\t ")
}

func (s *Server) handlePromote(ctx context.Context, req control.Request) (any, error) {
	var p promoteRequest
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return promoteResponse{Promote: false, Reason: "bad_params"}, nil
		}
	}
	eval, decline := s.evaluatePromote(ctx, req, p)
	if decline != nil {
		return *decline, nil
	}
	if ctx.Err() != nil {
		return promoteResponse{Promote: false, Reason: "canceled"}, nil
	}

	now := time.Now().UTC()
	rootSID := ""
	if eval.profile.Engine == "claude" {
		profilePlan := providers.ClassifyInvocation("claude", eval.profile.Args)
		switch {
		case !eval.plan.HasSessionFlag && !profilePlan.HasSessionFlag:
			rootSID = store.UUID()
		case isSafeClaudeSessionID(eval.plan.ExplicitSessionID):
			rootSID = eval.plan.ExplicitSessionID
		case !eval.plan.HasSessionFlag && isSafeClaudeSessionID(profilePlan.ExplicitSessionID):
			rootSID = profilePlan.ExplicitSessionID
		}
	}
	hintEnv := buildPromoteHintEnv(p.EnvHints, eval.shellCWD)
	m := model.Manifest{
		Version:       1,
		ID:            store.NewID(),
		Created:       now,
		CWD:           eval.effectiveCWD,
		Profile:       eval.profile,
		WorkspaceID:   eval.term.WS,
		LaunchID:      store.UUID(),
		NativeHome:    eval.nativeHome,
		RootSessionID: rootSID,
		InPlace:       true,
	}
	autonomy, perm, kit := providers.ClassifyInPlacePermission(m, p.Args, hintEnv)
	m.Autonomy = autonomy

	if ctx.Err() != nil {
		return promoteResponse{Promote: false, Reason: "canceled"}, nil
	}
	if err := store.Create(m); err != nil {
		return promoteResponse{Promote: false, Reason: "store_create_failed"}, nil
	}
	cleanupRun := func() {
		if dir, err := store.Dir(m.ID); err == nil {
			_ = os.RemoveAll(dir)
		}
		if s.StopAgentIDE != nil {
			s.StopAgentIDE(m.ID)
		}
		if s.OnAgentTerminalClosed != nil {
			s.OnAgentTerminalClosed(eval.term.WS, m.ID)
		}
	}

	exe := s.Exe
	if exe == "" {
		if self, err := paths.Executable(); err == nil {
			exe = self
		}
	}
	exe = install.StablePath(exe)
	if exe == "" {
		cleanupRun()
		return promoteResponse{Promote: false, Reason: "no_executable"}, nil
	}

	mergedArgs, err := providers.LaunchArgsInPlaceWithPermission(m, exe, p.Args, kit, hintEnv)
	if err != nil {
		cleanupRun()
		return promoteResponse{Promote: false, Reason: "launch_args_failed"}, nil
	}
	providers.CacheLaunchPermission(m, perm)

	if ctx.Err() != nil {
		cleanupRun()
		return promoteResponse{Promote: false, Reason: "canceled"}, nil
	}

	runDir, err := store.Dir(m.ID)
	if err != nil {
		cleanupRun()
		return promoteResponse{Promote: false, Reason: "store_dir_failed"}, nil
	}
	deltaEnv := []string{
		"LOOM_RUN_ID=" + m.ID,
		"LOOM_RUN_DIR=" + runDir,
		"LOOM_LAUNCH_ID=" + m.LaunchID,
	}
	if memEnv, err := providers.ToolMemoryEnv(eval.profile.Engine); err == nil {
		deltaEnv = append(deltaEnv, memEnv...)
	}
	if eval.profile.Engine == "claude" {
		deltaEnv = append(deltaEnv, "CLAUDE_CODE_TASK_LIST_ID="+m.ID)
		if path, err := agentusage.SettingsPath(m.ID); err == nil {
			deltaEnv = append(deltaEnv, agentusage.SettingsEnv+"="+path)
		}
		if s.AgentIDE != nil {
			ideEnv, err := s.AgentIDE(m.ID, eval.profile.Engine, eval.term.WS, eval.term.Context, eval.effectiveCWD)
			if err != nil {
				log.Printf("auto-manage %s: IDE integration: %v", m.ID, err)
			} else {
				deltaEnv = append(deltaEnv, ideEnv...)
			}
		}
	}
	if s.AgentEnv != nil {
		agentEnv, err := s.AgentEnv(m)
		if err != nil {
			cleanupRun()
			return promoteResponse{Promote: false, Reason: "agent_env_failed"}, nil
		}
		deltaEnv = append(deltaEnv, agentEnv...)
	}

	var command []string
	if eval.profile.Alias {
		inner := providers.LoginShellCommandIn(eval.effectiveCWD, append([]string{eval.profile.Command}, mergedArgs...), providers.AgentHomeEnvironment(nil, m)...)
		command = append([]string{exe, "_agent", m.ID, "--"}, inner...)
	} else {
		command = append([]string{exe, "_agent", m.ID, "--", eval.cli}, mergedArgs...)
	}

	meta, err := json.Marshal(agentMeta{
		Run:     m.ID,
		Launch:  m.LaunchID,
		Profile: eval.profile.Name,
		Engine:  eval.profile.Engine,
	})
	if err != nil {
		cleanupRun()
		return promoteResponse{Promote: false, Reason: "meta_marshal_failed"}, nil
	}

	if ctx.Err() != nil {
		cleanupRun()
		return promoteResponse{Promote: false, Reason: "canceled"}, nil
	}

	registerPendingPromote(s, &pendingPromoteEntry{
		manifest:     m,
		termID:       eval.term.ID,
		ws:           eval.term.WS,
		peerPID:      req.Peer,
		peerStart:    eval.peerStart,
		meta:         meta,
		autoTitle:    eval.profile.Name,
		effectiveCWD: eval.effectiveCWD,
	})

	return promoteResponse{
		Promote:  true,
		Run:      m.ID,
		Launch:   m.LaunchID,
		ExecPath: exe,
		Argv:     command,
		ExtraEnv: deltaEnv,
	}, nil
}

func (s *Server) handlePromoteAttach(ctx context.Context, req control.Request) (any, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var p promoteAttachRequest
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &control.Error{Msg: "参数无效：" + err.Error(), Code: control.CodeUsage}
		}
	}
	if p.Run == "" || p.Launch == "" || req.Run != p.Run || req.Terminal == "" || req.Peer <= 1 {
		return nil, &control.Error{Msg: "原位托管绑定缺少必要身份信息", Code: control.CodeUsage}
	}
	if s.PTY == nil {
		return nil, &control.Error{Msg: "终端服务不可用", Code: control.CodeFailed}
	}
	entry, releasePromote, reason := consumePendingPromote(s, p.Run, p.Launch, req.Terminal, req.Peer)
	if reason != "" {
		return nil, &control.Error{Msg: "原位托管绑定已失效或身份不匹配（" + reason + "）", Code: control.CodeFailed}
	}
	defer releasePromote()

	defer s.ends.lockRun(entry.manifest.ID)()
	spec := ptyd.AttachAgentSpec{
		Agent:     entry.meta,
		Run:       entry.manifest.ID,
		Launch:    entry.manifest.LaunchID,
		PID:       entry.peerPID,
		Start:     entry.peerStart,
		AutoTitle: entry.autoTitle,
	}
	_, err := s.PTY.AttachAgentContext(ctx, entry.termID, spec)
	if err != nil && (errors.Is(err, ptyd.ErrUnavailable) || errors.Is(err, ptyd.ErrNoAnswer)) {
		waited := s.PTY.WaitHandoff(ctx, 1500*time.Millisecond)
		delays := []time.Duration{150 * time.Millisecond, 200 * time.Millisecond, 250 * time.Millisecond}
		if waited {
			delays = append([]time.Duration{0}, delays...)
		}
		for _, delay := range delays {
			if delay > 0 {
				if s.sleepContext(ctx, delay) != nil {
					break
				}
			} else if ctx.Err() != nil || (s.ctx != nil && s.ctx.Err() != nil) {
				break
			}
			if _, err = s.PTY.AttachAgentContext(ctx, entry.termID, spec); err == nil || (!errors.Is(err, ptyd.ErrUnavailable) && !errors.Is(err, ptyd.ErrNoAnswer)) {
				break
			}
		}
	}
	if err != nil {
		if s.StopAgentIDE != nil {
			s.StopAgentIDE(entry.manifest.ID)
		}
		return nil, &control.Error{Msg: "原位托管绑定失败：" + err.Error(), Code: control.CodeFailed}
	}
	s.terminalObservations.startManagedSession(entry.termID)

	if s.OnAgentLaunch != nil {
		run := entry.manifest.ID
		cwd := entry.effectiveCWD
		s.goBG(func() { s.OnAgentLaunch(run, cwd) })
	}
	if s.agents != nil {
		s.agents.publish(agentEvent{WS: entry.ws, Terminal: entry.termID, TerminalState: true})
		s.agents.wakeSoon()
	}
	return map[string]any{"attached": true, "run": entry.manifest.ID, "terminal": entry.termID}, nil
}

func (s *Server) evaluatePromote(ctx context.Context, req control.Request, p promoteRequest) (*promoteEvaluation, *promoteResponse) {
	if ctx.Err() != nil {
		return nil, &promoteResponse{Promote: false, Reason: "canceled"}
	}
	enabled, err := providers.AutoManageEnabled()
	if err != nil || !enabled {
		return nil, &promoteResponse{Promote: false, Reason: "disabled"}
	}
	if s.PTY == nil || req.Terminal == "" || req.Peer <= 1 {
		return nil, &promoteResponse{Promote: false, Reason: "terminal_ineligible"}
	}
	term, err := s.PTY.GetContext(ctx, req.Terminal)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &promoteResponse{Promote: false, Reason: "canceled"}
		}
		return nil, &promoteResponse{Promote: false, Reason: "terminal_ineligible"}
	}
	if !term.Alive || term.External || len(term.Agent) != 0 {
		return nil, &promoteResponse{Promote: false, Reason: "terminal_ineligible"}
	}
	peerStart, reason := promoteCallerVerifier(req.Peer, term)
	if reason != "" {
		return nil, &promoteResponse{Promote: false, Reason: reason}
	}

	shellCWD := strings.TrimSpace(p.CWD)
	if shellCWD == "" {
		shellCWD = firstNonEmpty(term.CwdNow, term.CWD)
	}
	if shellCWD == "" || !filepath.IsAbs(shellCWD) || strings.IndexByte(shellCWD, 0) >= 0 {
		return nil, &promoteResponse{Promote: false, Reason: "invalid_cwd"}
	}
	shellCWD = filepath.Clean(shellCWD)
	if !isDirPath(shellCWD) {
		return nil, &promoteResponse{Promote: false, Reason: "invalid_cwd"}
	}

	var userPath string
	var hasPath bool
	if p.EnvHints != nil {
		userPath, hasPath = p.EnvHints["PATH"]
	}
	prof, cli, reason := resolveAutoManageProfile(p.Command, userPath, hasPath, shellCWD, p.Alias)
	if reason != "" {
		return nil, &promoteResponse{Promote: false, Reason: reason}
	}
	plan := providers.ClassifyInvocation(prof.Engine, p.Args)
	if !plan.Interactive {
		return nil, &promoteResponse{Promote: false, Reason: plan.Reason}
	}

	effectiveCWD := shellCWD
	if prof.Engine == "codex" && plan.CodexCD != "" && strings.IndexByte(plan.CodexCD, 0) < 0 {
		cand := plan.CodexCD
		if !filepath.IsAbs(cand) {
			cand = filepath.Join(shellCWD, cand)
		}
		cand = filepath.Clean(cand)
		if isDirPath(cand) {
			effectiveCWD = cand
		}
	}

	nativeHome := resolveAutoManageHome(prof, p.EnvHints)
	if nativeHome == "" {
		return nil, &promoteResponse{Promote: false, Reason: "no_native_home"}
	}

	return &promoteEvaluation{
		term:         term,
		profile:      prof,
		cli:          cli,
		plan:         plan,
		shellCWD:     shellCWD,
		effectiveCWD: effectiveCWD,
		nativeHome:   nativeHome,
		peerStart:    peerStart,
	}, nil
}

// defaultVerifyPromoteCaller verifies that peer is a live foreground descendant
// of term.PID on the exact same controlling TTY with only plain interactive
// bash/zsh shells strictly between peer and term.PID.
func defaultVerifyPromoteCaller(peer int, term ptyd.Info) (peerStart string, reason string) {
	if peer <= 1 || term.PID <= 1 || peer == term.PID {
		return "", "ancestry_rejected"
	}
	peerInfo, ok := procid.StatMeta(peer)
	if !ok || peerInfo.Zombie || peerInfo.Start == "" {
		return "", "peer_unavailable"
	}
	shellInfo, ok := procid.StatMeta(term.PID)
	if !ok || shellInfo.Zombie || shellInfo.Start == "" {
		return "", "shell_unavailable"
	}
	if peerInfo.TTY == 0 || shellInfo.TTY == 0 || peerInfo.TTY != shellInfo.TTY {
		return "", "tty_mismatch"
	}
	if peerInfo.PGID <= 0 || peerInfo.TPGID <= 0 || peerInfo.PGID != peerInfo.TPGID || shellInfo.TPGID != peerInfo.PGID {
		return "", "not_foreground"
	}

	seen := map[int]bool{peer: true}
	cur := peerInfo.PPID
	reachedShell := false
	for hop := 0; hop < maxGateAncestors && cur > 1; hop++ {
		if seen[cur] {
			return "", "ancestry_rejected"
		}
		seen[cur] = true
		if cur == term.PID {
			st, ok := procid.StatMeta(cur)
			if !ok || st.Zombie || st.Start != shellInfo.Start {
				return "", "shell_unavailable"
			}
			reachedShell = true
			break
		}
		st, ok := procid.Stat(cur)
		if !ok || st.Zombie || !isPlainInteractiveShell(st) {
			return "", "ancestry_rejected"
		}
		if st.PPID == cur {
			return "", "ancestry_rejected"
		}
		cur = st.PPID
	}
	if !reachedShell {
		return "", "ancestry_rejected"
	}
	if procid.Start(peer) != peerInfo.Start {
		return "", "peer_unavailable"
	}
	return peerInfo.Start, ""
}

func isPlainInteractiveShell(st procid.Info) bool {
	name := strings.TrimPrefix(filepath.Base(st.Name), "-")
	if name != "bash" && name != "zsh" {
		return false
	}
	if len(st.Argv) == 0 {
		return false
	}
	arg0 := strings.TrimPrefix(filepath.Base(st.Argv[0]), "-")
	if arg0 != "bash" && arg0 != "zsh" {
		return false
	}
	for i := 1; i < len(st.Argv); i++ {
		a := st.Argv[i]
		if a == "--" || a == "-" {
			return i+1 == len(st.Argv)
		}
		if a == "--init-file" || a == "--rcfile" || a == "-o" || a == "+o" || a == "-O" || a == "+O" {
			if i+1 >= len(st.Argv) {
				return false
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		if len(a) >= 2 && a[0] == '-' {
			if strings.ContainsAny(a[1:], "cs") {
				return false
			}
			continue
		}
		if len(a) >= 2 && a[0] == '+' {
			continue
		}
		return false
	}
	return true
}

func resolveAutoManageProfile(cmd, userPath string, hasPath bool, shellCWD string, isAlias bool) (model.Profile, string, string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || strings.ContainsRune(cmd, filepath.Separator) || strings.IndexByte(cmd, 0) >= 0 || strings.ContainsAny(cmd, " \t\r\n") {
		return model.Profile{}, "", "invalid_command"
	}
	userCLI := ""
	if !isAlias {
		userCLI = providers.ExecutableInPath(cmd, userPath, shellCWD)
	}
	catalog, err := providers.CachedCatalog()
	if err == nil {
		for _, info := range catalog {
			if info.Alias != isAlias {
				continue
			}
			match := info.Command == cmd
			if !match && !info.Alias && (filepath.Base(info.Command) == cmd || slices.Contains(info.Links, cmd)) {
				match = sameFile(userCLI, info.Path)
			}
			if !match {
				continue
			}
			if info.Hidden {
				return model.Profile{}, "", "hidden_profile"
			}
			if info.Engine != "claude" && info.Engine != "codex" {
				return model.Profile{}, "", "unsupported_engine"
			}
			prof := info.Profile
			if isAlias {
				return prof, prof.Command, ""
			}
			cli := userCLI
			if cli == "" && !hasPath && userPath == "" {
				if resolved, err := profileExecutable(prof); err == nil {
					cli = resolved
				}
			}
			if cli == "" {
				return model.Profile{}, "", "executable_not_found"
			}
			prof.Path = cli
			return prof, cli, ""
		}
	}

	if isAlias {
		return model.Profile{}, "", "unknown_command"
	}
	// Fallback for built-in claude/codex when activated in the user's live
	// shell PATH (e.g. nvm/direnv) after daemon boot.
	var name, engine string
	switch cmd {
	case "claude":
		name, engine = "Claude Code", "claude"
	case "codex":
		name, engine = "Codex", "codex"
	default:
		return model.Profile{}, "", "unknown_command"
	}
	cli := userCLI
	if cli == "" && !hasPath && userPath == "" {
		if resolved, err := providers.Executable(model.Profile{Command: cmd, Engine: engine}); err == nil {
			cli = resolved
		}
	}
	if cli == "" {
		return model.Profile{}, "", "executable_not_found"
	}
	return model.Profile{
		Name:    name,
		Engine:  engine,
		Command: cmd,
		Path:    cli,
	}, cli, ""
}

func resolveAutoManageHome(p model.Profile, envHints map[string]string) string {
	home, _ := providers.EffectiveHome(p, promoteHomeEnv(envHints))
	return home
}

func buildPromoteHintEnv(envHints map[string]string, shellCWD string) []string {
	var env []string
	if shellCWD != "" {
		env = append(env, "PWD="+shellCWD)
	}
	if pathVal, ok := envHints["PATH"]; ok {
		env = append(env, "PATH="+pathVal)
	} else {
		env = hostenv.ToolPathEnv(env)
	}
	return append(env, promoteHomeEnv(envHints)...)
}

func promoteHomeEnv(envHints map[string]string) []string {
	var env []string
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if v := envHints[key]; v != "" && filepath.IsAbs(v) && strings.IndexByte(v, 0) < 0 {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func isDirPath(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
