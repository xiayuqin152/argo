package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	agentusage "loom/internal/agent/usage"
	"loom/internal/fetch"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/loginenv"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/worktreesetup"
)

// profileView is one agent CLI of GET /api/agents/profiles (api.md v1.21).
type profileView struct {
	Name      string `json:"name"`
	Engine    string `json:"engine"` // claude, codex or other
	SkillCLI  string `json:"skillCLI,omitempty"`
	Command   string `json:"command"`
	Path      string `json:"path"`
	Version   string `json:"version"`
	Available bool   `json:"available"`
	// Source: path, wrapper, alias, usage or config.
	Source     string   `json:"source"`
	Hidden     bool     `json:"hidden"`
	Args       []string `json:"args,omitempty"`
	NativeHome string   `json:"native_home,omitempty"`
	// SessionHome is the directory used by resume/fork/switch and skill
	// visibility; SessionHomeSource is default, declared, or empty for an
	// engine without a default home.
	SessionHome       string               `json:"sessionHome"`
	SessionHomeSource providers.HomeSource `json:"sessionHomeSource"`
	Models            []string             `json:"models,omitempty"`
	// Alias entries are launched through the login shell.
	Alias bool `json:"alias,omitempty"`
	// WebSearch is the profile's recent WebSearch record (FT101-01); absent
	// when Argo saw none.
	WebSearch *webSearchView `json:"webSearch,omitempty"`
	// FallbackModels: --fallback-model of a Claude-engine CLI (FT150-01).
	FallbackModels []string `json:"fallbackModels,omitempty"`
	// DefaultModel is the model a new session starts with: the profile's
	// explicit launch model, else the statically resolved CLI default.
	DefaultModel string `json:"defaultModel,omitempty"`
	// FixedPermission says why a lower permission level cannot be chosen for
	// this CLI (FT8-03); empty when it can, or for engines without levels.
	FixedPermission string `json:"fixedPermission,omitempty"`
}

func (s *Server) agentProfiles(w http.ResponseWriter, r *http.Request) {
	// ?rescan=1 (「重新检测」, FT8-02) waits for a detection pass that starts
	// now; otherwise the last pass answers and a stale one refreshes behind.
	if r.URL.Query().Get("rescan") == "1" {
		if err := s.waitForLoginPath(r.Context()); err != nil {
			fail(w, err)
			return
		}
		if err := providers.RescanCLIsContext(r.Context()); err != nil {
			fail(w, err)
			return
		}
		s.StartAutoAliases()
	}
	profiles, err := providers.Catalog()
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]profileView, 0, len(profiles))
	now := time.Now()
	login := s.loginEnvSnapshot()
	for _, p := range profiles {
		v := profileView{Name: p.Name, Engine: p.Engine, SkillCLI: providers.SkillCLI(p.Profile), Command: p.Command, Path: p.Path, Version: p.Version, Available: p.Available, Source: p.Source, Hidden: p.Hidden, Alias: p.Alias, FallbackModels: p.FallbackModels}
		v.Args, v.NativeHome, v.Models = p.Args, p.NativeHome, p.Models
		v.SessionHome, v.SessionHomeSource = providers.EffectiveHome(p.Profile, login)
		if p.Engine == "claude" || p.Engine == "codex" {
			v.DefaultModel = providers.ResolveDefaultModel(p.Profile, "").Model
		}
		if p.Available && !p.Hidden && (p.Engine == "claude" || p.Engine == "codex") {
			if _, err := providers.LaunchAutonomy(p.Profile, "", providers.AutonomyWorkspace); err != nil {
				v.FixedPermission = err.Error()
			}
		}
		v.WebSearch = s.agents.searches.view(p.Name, now)
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// editAgentProfile is POST /api/agents/profiles: hide, show or manually add a
// profile in ~/.config/loom/config.json (the existing profile mechanism), set
// a Claude-engine CLI's fallback models (action "fallback", FT150-01), or set
// the model attribution shared with usage statistics (action "models").
// It returns the refreshed catalog so the caller renders one consistent list.
func (s *Server) editAgentProfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action  string `json:"action"`
		Command string `json:"command"`
		providers.ProfileEdit
		// FallbackModels of action "fallback"; empty removes them.
		FallbackModels []string `json:"fallbackModels"`
		// Models of action "models"; empty removes the attribution rules.
		Models []string `json:"models"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	switch body.Action {
	case "hide", "show", "set", "models", "fallback":
		if err := s.waitForLoginPath(r.Context()); err != nil {
			fail(w, err)
			return
		}
	}
	var err error
	switch body.Action {
	case "fallback":
		err = providers.SetFallbackModelsContext(r.Context(), body.Command, body.FallbackModels)
	case "models":
		err = providers.SetModelsContext(r.Context(), body.Command, body.Models)
	default:
		err = providers.EditProfileContext(r.Context(), body.Action, body.Command, body.ProfileEdit)
	}
	if err != nil {
		fail(w, err)
		return
	}
	if body.Action == "models" && s.UsageProfilesChanged != nil {
		s.UsageProfilesChanged()
	}
	s.StartAutoAliases()
	s.agentProfiles(w, r)
}

func findProfile(name string) (model.Profile, error) {
	profiles, err := providers.Profiles()
	if err != nil {
		return model.Profile{}, err
	}
	return findProfileIn(profiles, name)
}

func (s *Server) launchContext() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// Only explicit selection, rescan and alias registration need a login PATH.
// Ordinary catalog and snapshot readers never wait for the login shell.
func (s *Server) waitForLoginPath(ctx context.Context) error {
	if s.LoginPathReady != nil {
		select {
		case <-s.LoginPathReady:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

func (s *Server) launchProfiles(ctx context.Context) ([]model.Profile, error) {
	if err := s.waitForLoginPath(ctx); err != nil {
		return nil, err
	}
	return providers.LaunchProfiles(ctx)
}

func findProfileIn(profiles []model.Profile, name string) (model.Profile, error) {
	if p, ok := providers.MatchProfile(name, profiles); ok {
		return p, nil
	}
	return model.Profile{}, invalid("没有名为 %q 的 Agent 配置", name)
}

// agentRequest is one Agent launch of POST /api/agents. A launch that waits
// for its worktree's initialisation keeps it in its pending record (FT72-02).
type agentRequest struct {
	AwaitViewer bool          `json:"awaitViewer,omitempty"` // explicit page launch intent; pending setup keeps it
	WS          string        `json:"ws"`
	CWD         string        `json:"cwd"`
	Profile     string        `json:"profile"`
	Cols        int           `json:"cols,omitempty"`
	Rows        int           `json:"rows,omitempty"`
	Context     string        `json:"context"`
	Display     *ptyd.Display `json:"display,omitempty"`
	// Leader starts the team-orchestration mode. Ordinary agents are the
	// default; the choice is stored on the run and kept by resume/fork.
	Leader       bool                     `json:"leader,omitempty"`
	CodexContext model.CodexContextUpdate `json:"codexContext,omitzero"`
	// Autonomy is a lower permission level for this launch (FT8-03:
	// workspace-shell, workspace, readonly); empty or full keeps the
	// ordinary full-permission default. A pending launch keeps it too.
	Autonomy string `json:"autonomy,omitempty"`
	// Prompt and Images form one optional opening message, queued before
	// the terminal is visible and delivered once the CLI is ready.
	Prompt string   `json:"prompt,omitempty"`
	Images []string `json:"images,omitempty"`
	// Model is an optional explicit launch model for a new session; it is
	// injected into the launch profile as the model selection.
	Model string `json:"model,omitempty"`
	// Budget sets the run's soft guardrail at launch (BG budget). Zero or an
	// absent budget starts with no guardrail; the card menu can add one
	// later.
	Budget *budgetRequest `json:"budget,omitempty"`
}

func (r agentRequest) openingMessage() queueItem {
	return queueItem{Text: r.Prompt, Images: r.Images, Submit: true, Source: "quick-command"}
}

// checkLaunchModel validates an optional explicit model for a new session.
// Empty is valid (the CLI default). The rules match the model switch and model
// tier validation so no unsafe value reaches the CLI argv.
func checkLaunchModel(raw string) error {
	if raw == "" {
		return nil
	}
	if err := providers.ValidTaskModel(raw); err != nil {
		return err
	}
	if id, ok := providers.ValidDefaultModel(raw); !ok || id != raw {
		return errors.New("模型名需为完整名称，不含空白、控制字符、通配符或本地路径")
	}
	return nil
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		agentRequest
		// SkipSetup starts the Agent despite a failed worktree initialisation.
		// A setup still running is never skipped (v1.43).
		SkipSetup bool `json:"skipSetup"`
		// AfterSetup: when the worktree's initialisation has not succeeded,
		// record the launch and start it once it does (FT72-02) instead of
		// refusing with 409.
		AfterSetup bool `json:"afterSetup"`
	}
	// The body also carries a stored launch preset's prompt (≤64 KiB before
	// JSON escaping), so the limit is larger than the other launch fields.
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	req := body.agentRequest
	if err := checkLaunchModel(req.Model); err != nil {
		fail(w, invalid("模型名不合法：%s", err))
		return
	}
	launch, err := s.resolveAgent(r.Context(), &req)
	if err != nil {
		fail(w, err)
		return
	}
	if req.Budget != nil {
		if err := model.ValidBudget(req.Budget.budget()); err != nil {
			fail(w, invalid("%s", err.Error()))
			return
		}
	}
	// An Agent in an Argo worktree waits for its initialisation; a failure is
	// explicit and the caller may retry, or skip once.
	st, err := launch.currentSetup(req.CWD)
	if err != nil {
		fail(w, err)
		return
	}
	if msg := setupBlock(st, body.SkipSetup); msg != "" {
		if body.AfterSetup {
			s.wsDeleteMu.RLock()
			defer s.wsDeleteMu.RUnlock()
			if _, err := s.terminalLaunchCWD(req.WS, req.CWD, req.Context); err != nil {
				fail(w, err)
				return
			}
			s.launches.add(w, req, launch, st)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "setup": st})
		return
	}
	launch.setupStarted, launch.skipSetup = st.Started, body.SkipSetup
	info, err := s.startAgent(r.Context(), store.NewID(), false, req, launch)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.terminalView(info))
}

// Reviewers require a specific conflict response when a CLI cannot be
// restricted. Keep that reason separate from path and selection errors.
type launchPermissionError struct{ error }

// Environment values belong to a single attempt. A pending launch stores
// just its request and selects a fresh command and environment on retry.
type resolvedAgent struct {
	profile      model.Profile
	cli          string
	env          []string
	note         string
	gitDir       string
	checkoutID   string
	setupStarted time.Time
	skipSetup    bool
}

var errLaunchChanged = fmt.Errorf("%w：启动期间工作树、启动目录或初始化状态已变化", worktreesetup.ErrConflict)

// A launch in a subdirectory also belongs to that particular directory.
func launchCheckout(cwd string) (worktreesetup.Checkout, string, error) {
	c, err := worktreesetup.Resolve(cwd)
	if errors.Is(err, worktreesetup.ErrNotRepository) {
		return c, "", nil
	}
	if err != nil || !c.Worktree || cwd == c.Path {
		return c, c.ID, err
	}
	dir, err := paths.StatID(cwd)
	if err != nil {
		return c, "", err
	}
	return c, c.ID + "/" + dir.String(), nil
}

func (launch resolvedAgent) currentSetup(cwd string) (worktreesetup.Status, error) {
	c, id, err := launchCheckout(cwd)
	if err != nil || id != launch.checkoutID || launch.gitDir != "" && c.GitDir != launch.gitDir {
		return worktreesetup.Status{}, errLaunchChanged
	}
	if !c.Worktree {
		return worktreesetup.Status{State: worktreesetup.StateNone}, nil
	}
	return c.Status(), nil
}

// resolveAgent checks and resolves everything a launch needs except the
// worktree initialisation: a launch that waits for it fails now, not minutes
// later. The working directory and opening message are checked again on retry.
func (s *Server) resolveAgent(ctx context.Context, req *agentRequest) (resolvedAgent, error) {
	if err := checkLaunchModel(req.Model); err != nil {
		return resolvedAgent{}, invalid("模型名不合法：%s", err)
	}
	if req.openingMessage().hasContent() {
		images, err := checkQueueImages(req.Images)
		if err != nil {
			return resolvedAgent{}, err
		}
		prompt, err := checkQueueTextFor(req.Prompt, len(images) > 0)
		if err != nil {
			return resolvedAgent{}, err
		}
		req.Prompt, req.Images = prompt, images
	}
	if err := checkContext(req.Context); err != nil {
		return resolvedAgent{}, err
	}
	cwd, err := s.terminalLaunchCWD(req.WS, req.CWD, req.Context)
	if err != nil {
		return resolvedAgent{}, err
	}
	req.CWD = cwd
	checkout, checkoutID, err := launchCheckout(cwd)
	if err != nil {
		return resolvedAgent{}, err
	}
	if err := s.waitForLoginPath(ctx); err != nil {
		return resolvedAgent{}, err
	}
	// Reading the login snapshot can change PATH, even after the initial
	// scan. Resolve the CLI after that change and start it with this snapshot.
	env, note := s.agentBaseEnv()
	env = append(env, checkout.Env()...)
	profiles, err := providers.LaunchProfiles(ctx)
	if err != nil {
		return resolvedAgent{}, err
	}
	p, err := findProfileIn(profiles, req.Profile)
	if err != nil {
		return resolvedAgent{}, err
	}
	if req.Model != "" {
		if p, err = providers.WithModel(p, req.Model); err != nil {
			return resolvedAgent{}, invalid("%s", err)
		}
	}
	if req.Leader && p.Engine != "claude" && p.Engine != "codex" {
		return resolvedAgent{}, invalid("%s 不支持团队 Leader（仅 Claude Code 与 Codex）", p.Name)
	}
	if err := req.CodexContext.Apply(&model.Manifest{Profile: p, Leader: req.Leader}); err != nil {
		return resolvedAgent{}, invalid("%s", err)
	}
	if req.Autonomy, err = providers.LaunchAutonomy(p, cwd, req.Autonomy, env); err != nil {
		return resolvedAgent{}, fmt.Errorf("%w：%w", errInvalid, &launchPermissionError{err})
	}
	// A Leader dispatches its team with Bash and roles of their own level;
	// a lower level would either block that or hand out more than it has.
	if req.Leader && req.Autonomy != "" {
		return resolvedAgent{}, invalid("团队 Leader 只能以「完全自主」启动")
	}
	// Resolved here: ptyd may have been started with another PATH. An alias or
	// function has no file; it is launched through the login shell below.
	cli, err := profileExecutable(p)
	if err != nil {
		return resolvedAgent{}, invalid("%s 未安装或不在 PATH 中", p.Command)
	}
	return resolvedAgent{profile: p, cli: cli, env: env, note: note, gitDir: checkout.GitDir, checkoutID: checkoutID}, ctx.Err()
}

// startAgent creates run id and starts its CLI. pending: the run directory
// already exists (a pending launch's record, CreatePending).
func (s *Server) startAgent(ctx context.Context, id string, pending bool, req agentRequest, launch resolvedAgent) (ptyd.Info, error) {
	p := launch.profile
	awaitViewer, err := s.viewerIntent(p.Engine, req.AwaitViewer)
	if err != nil {
		return ptyd.Info{}, err
	}
	now := time.Now().UTC()
	m := model.Manifest{Version: 1, ID: id, Created: now, CWD: req.CWD, Profile: p, WorkspaceID: req.WS, LaunchID: store.UUID(), Leader: req.Leader, Autonomy: req.Autonomy}
	if err := req.CodexContext.Apply(&m); err != nil {
		return ptyd.Info{}, invalid("%s", err)
	}
	if req.Budget != nil {
		b := req.Budget.budget()
		if !b.Empty() {
			b.Since = now
			m.Budget = &b
		}
	}
	if err := providers.CaptureLeadPrompt(&m); err != nil {
		return ptyd.Info{}, err
	}
	// Pick the home and check inherited grants against the same environment
	// that starts the CLI, before creating a run or promoting a pending one.
	env := launch.env
	m.NativeHome, _ = providers.EffectiveHome(p, env)
	if (p.Engine == "claude" || p.Engine == "codex") && m.NativeHome == "" {
		return ptyd.Info{}, providers.EffectiveHomeError(p, env)
	}
	if err := providers.CheckReadonlyLaunch(m, env); err != nil {
		return ptyd.Info{}, fmt.Errorf("%w：%w", errInvalid, err)
	}
	if p.Engine == "claude" {
		m.RootSessionID = store.UUID()
	}
	// Every CLI runs as an Agent with a manifest (cli_more 缺口 6); a pending
	// launch's run directory already exists (CreatePending).
	create := store.Create
	if pending {
		create = store.Promote
	}
	// Login and the viewer check may outlive the checkout. Hold both
	// removal paths until the new terminal is visible.
	if launch.checkoutID != "" {
		unlock, err := providers.HoldWorktree(ctx, req.CWD)
		if err != nil {
			return ptyd.Info{}, err
		}
		defer unlock()
	}
	if req.WS != "" {
		s.wsDeleteMu.RLock()
		defer s.wsDeleteMu.RUnlock()
		if _, err := s.terminalLaunchCWD(req.WS, req.CWD, req.Context); err != nil {
			return ptyd.Info{}, err
		}
	}
	if launch.checkoutID != "" {
		st, err := launch.currentSetup(req.CWD)
		if err != nil {
			return ptyd.Info{}, err
		}
		skip := launch.skipSetup && st.Started.Equal(launch.setupStarted)
		if pending && st.State == worktreesetup.StateNone || st.Started.Before(launch.setupStarted) || setupBlock(st, skip) != "" {
			return ptyd.Info{}, errLaunchChanged
		}
	}
	if err := ctx.Err(); err != nil {
		return ptyd.Info{}, err
	}
	if err := create(m); err != nil {
		return ptyd.Info{}, err
	}
	return s.launchAgent(m, launch.cli, req.WS, req.CWD, req.Context, req.Cols, req.Rows, req.openingMessage(), env, launch.note, awaitViewer, req.Display)
}

// profileExecutable resolves the file to start for a profile. An alias or
// shell function has no file; its command is handed to the login shell by
// launchAgent, so the command name itself is the answer here.
func profileExecutable(p model.Profile) (string, error) {
	if p.Alias {
		return p.Command, nil
	}
	return providers.Executable(p)
}

// LaunchAgent starts the CLI at path cli for manifest m in a new terminal of
// workspace ws: the one launch path of createAgent, sessions and fork. Claude
// gets observer hooks (Codex registers none: its state comes from its rollout
// and process, providers/codex.go); the lead prompt only in an explicit Leader
// launch. A CLI of another engine runs with its own arguments only, as an
// Agent run with the generic terminal state (cli_more 缺口 6): drawer, Agent
// review, fork source and restore work as for the other runs.
func (s *Server) LaunchAgent(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
	env, note := s.agentEnv(cwd)
	return s.launchAgent(m, cli, ws, cwd, context, cols, rows, queueItem{}, env, note, len(viewer) > 0 && viewer[0], nil)
}

func (s *Server) launchAgent(m model.Manifest, cli, ws, cwd, context string, cols, rows int, opening queueItem, env []string, envNote string, viewer bool, display *ptyd.Display) (info ptyd.Info, err error) {
	awaitViewer := viewer && m.Profile.Engine == "codex"
	hasOpening := opening.hasContent()
	if hasOpening || awaitViewer {
		q, queueErr := s.queue.get(m.ID)
		if queueErr != nil {
			return ptyd.Info{}, queueErr
		}
		// Keep the same queue pinned until ptyd publishes the terminal.
		defer s.queue.release(m.ID, q)
		gen, beginErr := q.beginStartLaunch(m.ID, m.LaunchID, opening)
		if beginErr != nil {
			return ptyd.Info{}, beginErr
		}
		defer func() {
			if err != nil {
				q.finishStartGen(gen, false)
				return
			}
			s.watchQueueStartGen(info.ID, m, q, hasOpening, gen)
		}()
	} else {
		// Supersede any lingering startup watcher from an earlier launch of
		// this run without creating or loading a queue when none is cached.
		s.queue.cancelStartIfPresent(m.ID)
	}
	p := m.Profile
	if m.Resume && (p.NativeHome != "" || !providers.IsNativeCommand(p)) {
		// Restores may inherit a different login environment. An
		// undeclared wrapper still needs to find the original session.
		if err := providers.CheckNativeHome(m.NativeHome, p, env); err != nil {
			return ptyd.Info{}, err
		}
	}
	// The wrapper and the Agent outlive this serve and its version directory;
	// pruning after an upgrade must not delete the binary they call back into.
	exe := install.StablePath(s.Exe)
	args := append([]string(nil), p.Args...)
	indexHome, _ := providers.NativeHomePath(p, env)
	if p.Engine == "claude" || p.Engine == "codex" {
		env = providers.AgentHomeEnvironment(env, m)
		var err error
		if args, err = providers.LaunchArgs(m, exe, env); err != nil {
			return ptyd.Info{}, err
		}
		// Record the pane's permission against the environment of this launch.
		providers.LaunchPermission(m, env)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		return ptyd.Info{}, err
	}
	if memEnv, err := providers.ToolMemoryEnv(p.Engine); err != nil {
		envNote = strings.TrimPrefix(envNote+"；单条命令内存上限这次没有设置（"+model.OneLine(err.Error())+"）", "；")
	} else {
		env = append(env, memEnv...)
	}
	// Missing notes and those from a previous launch already read as empty.
	if envNote != "" {
		if err := store.WriteCache(m.ID, launchEnvFile, launchEnvNote{Launch: m.LaunchID, Note: envNote}); err != nil {
			log.Printf("agent %s: launch environment note: %v", m.ID, err)
		}
	}
	env = append(env, "LOOM_RUN_ID="+m.ID, "LOOM_RUN_DIR="+dir, "LOOM_LAUNCH_ID="+m.LaunchID)
	if p.Engine == "claude" {
		env = append(env, "CLAUDE_CODE_TASK_LIST_ID="+m.ID)
		// A wrapper that renders its own --settings merges Loom's statusLine
		// from this file (docs/api.md 「包装器的 statusLine 约定」).
		if path, err := agentusage.SettingsPath(m.ID); err == nil {
			env = append(env, agentusage.SettingsEnv+"="+path)
		}
		ideStarted := false
		if s.AgentIDE != nil {
			ideEnv, err := s.AgentIDE(m.ID, p.Engine, ws, context, cwd)
			if err != nil {
				log.Printf("agent %s: IDE integration: %v", m.ID, err)
			} else {
				ideStarted = true
				env = append(env, ideEnv...)
			}
		}
		if ideStarted && s.StopAgentIDE != nil {
			defer func() {
				if err != nil {
					s.StopAgentIDE(m.ID)
				}
			}()
		}
	}
	if s.AgentEnv != nil {
		agentEnv, err := s.AgentEnv(m)
		if err != nil {
			return ptyd.Info{}, err
		}
		env = append(env, agentEnv...)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Profile: p.Name, Engine: p.Engine, Fork: m.ForkRunID, Leader: m.Leader})
	command := append([]string{exe, "_agent", m.ID, "--", cli}, args...)
	if p.Alias {
		// The alias/function must expand inside the user's login shell; the
		// shell becomes the process _agent supervises.
		inner := providers.LoginShellCommandIn(cwd, append([]string{p.Command}, args...), providers.AgentHomeEnvironment(nil, m)...)
		command = append([]string{exe, "_agent", m.ID, "--"}, inner...)
	}
	// Older wrappers reject this argument before starting any child. The
	// stable callback link can point at another installed version.
	if awaitViewer {
		command = append([]string{exe, "_agent", m.ID, "--await-viewer"}, command[3:]...)
	}
	var trust *ptyd.TrustSpec
	var watch *trustWatch
	if p.Engine == "claude" {
		trust = claudeStartupTrust(m)
		if trust != nil {
			// Before the CLI starts: the trust entries it may write are compared
			// with these (FT50-03).
			watch = prepareTrustWatch(m, ws)
		}
	}
	if s.OnAgentLaunch != nil {
		// Before the CLI starts: the snapshot is taken while it boots.
		run := m.ID
		s.goBG(func() { s.OnAgentLaunch(run, cwd) })
	}
	// A pending end reason of the run's previous launch is written under the
	// same lock, never onto this launch's record (end_reason.go).
	defer s.ends.lockRun(m.ID)()
	// 终端 Title 是 ptyd 的用户固定名。AutoTitle 标识被包装的真实 CLI，
	// 不阻止 OSC 回写；managed 名称仍使用 Agent 的 resolved title。
	info, err = s.PTY.CreateContext(s.launchContext(), ptyd.CreateSpec{
		AwaitViewer: awaitViewer, WS: ws, WSName: s.workspaceName(ws), CWD: cwd, Command: command, Env: env,
		ShellEnv: s.terminalEnvFor(cwd), Cols: cols, Rows: rows, Display: display,
		AutoTitle: p.Name, Agent: meta, Context: context, Trust: trust,
	})
	if err == nil && s.sessions != nil {
		// A saved native launch may pin a different home after login changes.
		if !providers.SameSessionDir(indexHome, m.NativeHome) {
			indexHome = m.NativeHome
		}
		s.sessions.AddHome(p.Engine, indexHome)
	}
	if err == nil && watch != nil {
		s.goBG(func() { s.watchTrust(watch, info.ID) })
	}
	return info, err
}

// launchEnvFile records, per launch, why a run did not get the login shell's
// environment; the session info shows it (FT64-03).
const launchEnvFile = "launch-env.json"

type launchEnvNote struct {
	Launch string `json:"launch"`
	Note   string `json:"note,omitempty"`
}

// envNote is the session-info line of run's current launch, "" when the
// launch had the login shell's environment.
func envNote(m model.Manifest) string {
	var le launchEnvNote
	if store.Read(m.ID, launchEnvFile, &le) != nil || le.Launch != m.LaunchID {
		return ""
	}
	return le.Note
}

type envView struct {
	Summary string `json:"summary"`
	loginenv.Diff
}

func (s *Server) loginEnvDigest(login []string) loginenv.Digest {
	s.loginDigest.mu.Lock()
	defer s.loginDigest.mu.Unlock()
	if s.loginDigest.valid && slices.Equal(s.loginDigest.env, login) {
		return s.loginDigest.digest
	}
	d := loginenv.DigestOf(login)
	s.loginDigest.env = slices.Clone(login)
	s.loginDigest.digest = d
	s.loginDigest.valid = true
	return d
}

// envDiff compares what run's current launch gave its CLI (`_agent`'s
// record) with the latest login-shell snapshot; nil when they match or
// either is missing. It never runs the shell itself.
func (s *Server) envDiff(m model.Manifest) *envView {
	if s.LoginEnvLast == nil {
		return nil
	}
	var rec loginenv.AgentRecord
	if store.Read(m.ID, loginenv.AgentFile, &rec) != nil || rec.Launch != m.LaunchID {
		return nil
	}
	login, ok := s.LoginEnvLast()
	if !ok {
		return nil
	}
	d := loginenv.Compare(rec.Digest, s.loginEnvDigest(login))
	if d.Empty() {
		return nil
	}
	return &envView{Summary: d.Summary(), Diff: d}
}

// agentEnv is what a new Agent gets on top of ptyd's environment: a fresh
// login shell's exports (FT64-03), so a changed ~/.bashrc applies without a
// ptyd restart, then the daemon-wide terminal entries, which win; the adb
// directory stays in front of the login shell's PATH. note is the reason
// the login shell was not used, "" when it was.
func (s *Server) agentEnv(cwd string) (env []string, note string) {
	env, note = s.agentBaseEnv()
	return append(env, worktreesetup.EnvForDir(cwd)...), note
}

// Session selection needs the launch home before the session's cwd is known.
// Worktree-specific entries add ARGO_* values only, once the cwd is resolved.
func (s *Server) agentBaseEnv() (env []string, note string) {
	env, note = s.agentEnvFrom(slices.Clone(s.terminalEnv()))
	// U175: whatever PATH the Agent gets keeps the user's tool directories.
	return hostenv.ToolPathEnv(env), note
}

func (s *Server) loginEnvSnapshot() []string {
	if s.LoginEnvPeek != nil {
		if env, ok := s.LoginEnvPeek(); ok {
			return env
		}
	}
	return nil
}

func (s *Server) agentEnvFrom(term []string) (env []string, note string) {
	if s.LoginEnv == nil {
		return term, ""
	}
	login, err := s.LoginEnv()
	if err != nil {
		return term, "没有读到登录 shell 的环境（" + model.OneLine(err.Error()) + "），这次用的是终端守护进程启动时的环境，rc 文件里的改动没有带上"
	}
	env = append([]string(nil), login...)
	path, hasPath := "", false
	for _, e := range login {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path, hasPath = v, true
		}
	}
	for _, e := range term {
		key, _, _ := strings.Cut(e, "=")
		// The rc's own proxy wins over Argo's (FT158-01), as it does in a
		// shell, where the rc runs after these entries.
		if key == "PATH" && hasPath || fetch.IsProxyKey(key) && hasKeyFold(login, key) {
			continue
		}
		env = append(env, e)
	}
	if prefix := s.pathPrefix(); hasPath && prefix != "" {
		env = append(env, "PATH="+prefix+":"+path)
	}
	return env, ""
}

// hasKeyFold reports whether env sets key in either case (https_proxy and
// HTTPS_PROXY are one setting to the tools).
func hasKeyFold(env []string, key string) bool {
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func (s *Server) pathPrefix() string {
	if s.PathPrefix == nil {
		return ""
	}
	return s.PathPrefix()
}

// claudeStartupTrust scopes the daemon's native trust observer to this launch
// and selected cwd. Home and / are deliberately left to the native UI.
func claudeStartupTrust(m model.Manifest) *ptyd.TrustSpec {
	clean := filepath.Clean(m.CWD)
	if clean == "/" {
		return nil
	}
	realClean, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return nil
	}
	realClean = filepath.Clean(realClean)
	if realClean == "/" {
		return nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		realHome := ""
		if rh, err := filepath.EvalSymlinks(cleanHome); err == nil {
			realHome = filepath.Clean(rh)
		}
		if clean == cleanHome || realClean == cleanHome || (realHome != "" && (clean == realHome || realClean == realHome)) {
			return nil
		}
	}
	return &ptyd.TrustSpec{Kind: "claude-trust", Run: m.ID, Engine: "claude", Path: clean}
}
