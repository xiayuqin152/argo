package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/debate"
	"loom/internal/gitx"
	"loom/internal/review"
)

// The HTTP surface of the adversarial review. Starting, reading and stopping
// are admitted to argo-cli (an author may only start and stop its own);
// the brief's confirmation, pause, resume and the ruling are the user's, from
// the page only.

var errDebateConflict = errors.New("对抗审阅状态不允许这个操作")

const maxBriefBytes = 64 << 10

func debateFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, debate.ErrNotFound):
		writeError(w, http.StatusNotFound, err)
	case errors.Is(err, errDebateConflict):
		writeError(w, http.StatusConflict, err)
	default:
		fail(w, err)
	}
}

func debateConflict(format string, args ...any) error {
	return fmt.Errorf("%w：%s", errDebateConflict, fmt.Sprintf(format, args...))
}

type debateAuthorRef struct {
	Run      string `json:"run"`
	Terminal string `json:"terminal"`
}

// debateOwn reports that an Agent caller is the debate's author (or that the
// call is not an Agent's). An Agent may start and stop only its own debate.
func debateOwn(c cliCaller, run, terminal string) bool {
	if !c.Agent {
		return true
	}
	if c.Run != "" {
		return run == c.Run
	}
	return terminal != "" && terminal == c.Terminal
}

// debateAuthor resolves the author: a managed run, or an Agent CLI typed by
// hand in an Argo terminal. Both must answer from a native transcript.
func (s *Server) debateAuthor(ws string, ref debateAuthorRef, peer int) (debate.Side, error) {
	if ref.Run == "" && ref.Terminal != "" {
		info, err := s.PTY.Get(ref.Terminal)
		if err != nil {
			return debate.Side{}, err
		}
		if m := agentOf(info); m != nil {
			ref = debateAuthorRef{Run: m.Run}
		}
	}
	switch {
	case ref.Run != "":
		info, err := s.agentTerminal(ref.Run)
		if err != nil {
			return debate.Side{}, err
		}
		man, err := s.agents.manifest(ref.Run)
		if err != nil {
			return debate.Side{}, err
		}
		if info.WS != ws {
			return debate.Side{}, invalid("这个 Agent 不在这个工作区")
		}
		if man.Profile.Engine != "claude" && man.Profile.Engine != "codex" {
			return debate.Side{}, invalid("对抗审阅需要读 Agent 的原生回答，只支持 Claude 与 Codex 系的 CLI")
		}
		origin := managedOrigin(man)
		if !origin.Valid() {
			return debate.Side{}, invalid("没识别出 CLI 的 native session 身份；请先在作者会话发一条消息后重试")
		}
		return debate.Side{Role: debate.RoleAuthor, Origin: origin, Run: ref.Run, Terminal: info.ID, Engine: man.Profile.Engine, Name: man.Profile.Name, Profile: man.Profile.Name, CWD: man.CWD, Session: origin.Session}, nil
	case ref.Terminal != "":
		info, err := s.PTY.Get(ref.Terminal)
		if err != nil {
			return debate.Side{}, err
		}
		if !info.Alive || info.WS != ws {
			return debate.Side{}, invalid("这个终端不在这个工作区，或已退出")
		}
		origin, err := s.captureTerminalOrigin(info.ID, peer)
		if err != nil {
			return debate.Side{}, err
		}
		u, native := s.unmanagedRead(info, providers.ForegroundProcesses(info.PID))
		switch {
		case u == nil || !origin.Matches(u.identity):
			return debate.Side{}, invalid("原 Agent 会话在创建期间已变化，请重新发起：%s", errWakeOrigin)
		case u.Engine != "claude" && u.Engine != "codex":
			return debate.Side{}, invalid("对抗审阅需要读 Agent 的原生回答，只支持 Claude 与 Codex 系的 CLI")
		case native == nil:
			return debate.Side{}, debateConflict("还没确认这个终端里 CLI 的会话；先在里面发一条消息，等它有了回复再发起")
		}
		cwd := u.CWD
		if cwd == "" {
			cwd = info.CwdNow
		}
		name := u.Name
		if name == "" {
			name = u.Engine
		}
		return debate.Side{Role: debate.RoleAuthor, Terminal: info.ID, Engine: u.Engine, Name: name, Profile: name, CWD: cwd, Origin: origin}, nil
	}
	return debate.Side{}, invalid("缺少作者：author.run 或 author.terminal")
}

// debateBase is the comparison base: the author worktree's default base
// (where it branched from), or the ref the user gave, as a merge-base commit.
func debateBase(ctx context.Context, cwd, ref string) (debate.Base, error) {
	repo, err := gitx.TopLevel(ctx, cwd)
	if err != nil {
		if ref != "" {
			return debate.Base{}, err
		}
		return debate.Base{}, nil // not a Git checkout: the reviewer reads what is there
	}
	label := ref
	if ref == "" {
		info, err := review.DefaultBaseOf(ctx, repo)
		if err != nil {
			return debate.Base{}, err
		}
		ref, label = info.Ref, info.Label
	}
	c, err := review.Resolve(ctx, repo, review.Spec{Kind: review.KindBranch, Base: ref})
	if err != nil {
		return debate.Base{}, err
	}
	if label == "" {
		label = ref
	}
	return debate.Base{Ref: ref, Commit: c.Base, Label: label}, nil
}

// busyWith finds an active debate that already has run or terminal as a side.
func (h *debateHub) busyWith(side debate.Side) (debate.Debate, bool) {
	for _, d := range h.store.List("") {
		if !d.Active() {
			continue
		}
		for _, x := range []debate.Side{d.Author, d.Reviewer} {
			if x.Terminal != "" && x.Terminal == side.Terminal || x.Run != "" && x.Run == side.Run {
				return d, true
			}
		}
	}
	return debate.Debate{}, false
}

type debateStart struct {
	Author           debateAuthorRef `json:"author"`
	Reviewer         string          `json:"reviewer"`
	Base             string          `json:"base"`
	MaxRounds        *int            `json:"maxRounds"`
	QuietRounds      *int            `json:"quietRounds"`
	ArgueSuggestions *bool           `json:"argueSuggestions"`
	TokenBudget      *int64          `json:"tokenBudget"`
	Brief            string          `json:"brief"`
}

// createDebate is POST /api/workspaces/{id}/review-debates.
func (s *Server) createDebate(w http.ResponseWriter, r *http.Request) {
	ws := r.PathValue("id")
	var body debateStart
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	if _, err := s.workspaceOf(ws); err != nil {
		fail(w, err)
		return
	}
	if !debateOwn(cliCallerFrom(r.Context()), body.Author.Run, body.Author.Terminal) {
		writeError(w, http.StatusForbidden, errors.New("Agent 只能对自己发起对抗审阅"))
		return
	}
	h := s.debates
	author, err := s.debateAuthor(ws, body.Author, cliCallerFrom(r.Context()).Peer)
	if err != nil {
		debateFail(w, err)
		return
	}
	if !debateOwn(cliCallerFrom(r.Context()), author.Run, author.Terminal) {
		writeError(w, http.StatusForbidden, errors.New("Agent 只能对自己发起对抗审阅"))
		return
	}
	defer h.lock("author:" + author.Terminal)()
	if other, busy := h.busyWith(author); busy {
		debateFail(w, debateConflict("这个 Agent 已在对抗审阅 %s 里", other.ID))
		return
	}
	p, err := findProfile(body.Reviewer)
	if err != nil {
		fail(w, err)
		return
	}
	if p.Engine != "claude" && p.Engine != "codex" {
		fail(w, invalid("审阅方需要读原生回答，只支持 Claude 与 Codex 系的 CLI 配置"))
		return
	}
	if _, err := profileExecutable(p); err != nil {
		fail(w, invalid("%s 未安装或不在 PATH 中", p.Command))
		return
	}
	cfg := h.store.Settings()
	if body.MaxRounds != nil {
		cfg.MaxRounds = *body.MaxRounds
	}
	if body.QuietRounds != nil {
		cfg.QuietRounds = *body.QuietRounds
	}
	if body.ArgueSuggestions != nil {
		cfg.ArgueSuggestions = *body.ArgueSuggestions
	}
	if body.TokenBudget != nil {
		cfg.TokenBudget = *body.TokenBudget
	}
	if err := cfg.Validate(); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	if len(body.Brief) > maxBriefBytes {
		fail(w, invalid("简报超过 64 KiB"))
		return
	}
	base, err := debateBase(r.Context(), author.CWD, body.Base)
	if err != nil {
		fail(w, invalid("对比基线无效：%s", err.Error()))
		return
	}
	// Locate usage from the native binding even while its answer snapshot is
	// loading. Unknown usage is never saved as a zero starting count.
	snap, err := h.snap(author)
	if err != nil {
		debateFail(w, err)
		return
	}
	var measured bool
	author.BaseTokens, measured = h.tokensOf(snap.Engine, snap.Paths)
	if !measured {
		debateFail(w, debateConflict("暂时读不到作者的 token 用量，稍后重试"))
		return
	}
	d := debate.Debate{WS: ws, Status: debate.StatusBriefing, Author: author, Base: base, Config: cfg,
		Reviewer: debate.Side{Role: debate.RoleReviewer, Profile: p.Name, Name: p.Name, Engine: p.Engine}}
	d.ID = debate.NewID()
	now := time.Now()
	if brief := trimBrief(body.Brief); brief != "" {
		d.Status, d.Brief, d.BriefBy = debate.StatusBriefReady, brief, "user"
		d.Say(now, "已粘贴简报，等你确认")
	} else {
		o := d.Enqueue(debate.RoleAuthor, debate.OutBrief, "", true)
		o.Text = debate.BriefRequest(d.Marker(o.Seq))
		d.Say(now, "请作者写决策简报")
	}
	created, err := h.store.Create(d)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": h.view(created)})
}

func trimBrief(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\n' || s[0] == '\t' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\n' || s[len(s)-1] == '\t' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

func (s *Server) debateOf(w http.ResponseWriter, r *http.Request) (debate.Debate, bool) {
	d, ok := s.debates.store.Get(r.PathValue("debate"))
	if !ok || d.WS != r.PathValue("id") {
		debateFail(w, debate.ErrNotFound)
		return debate.Debate{}, false
	}
	return d, true
}

// listDebates is GET /api/workspaces/{id}/review-debates → {items}.
func (s *Server) listDebates(w http.ResponseWriter, r *http.Request) {
	if _, err := s.workspaceOf(r.PathValue("id")); err != nil {
		fail(w, err)
		return
	}
	items := []debateView{}
	for _, d := range s.debates.store.List(r.PathValue("id")) {
		items = append(items, s.debates.view(d))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// getDebate is GET /api/workspaces/{id}/review-debates/{debate} → {item}.
func (s *Server) getDebate(w http.ResponseWriter, r *http.Request) {
	if d, ok := s.debateOf(w, r); ok {
		writeJSON(w, http.StatusOK, map[string]any{"item": s.debates.view(d)})
	}
}

func (s *Server) debateReply(w http.ResponseWriter, d debate.Debate) {
	if cur, ok := s.debates.store.Get(d.ID); ok {
		d = cur
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": s.debates.view(d)})
}

// putDebateBrief is PUT …/{debate}/brief {brief}: the user edits the author's
// brief, or pastes their own instead of waiting for it.
func (s *Server) putDebateBrief(w http.ResponseWriter, r *http.Request) {
	d, ok := s.debateOf(w, r)
	if !ok {
		return
	}
	var body struct {
		Brief string `json:"brief"`
	}
	if err := decodeStrict(r, maxBriefBytes+4096, &body); err != nil {
		fail(w, err)
		return
	}
	brief := trimBrief(body.Brief)
	if brief == "" {
		fail(w, invalid("简报不能为空"))
		return
	}
	if len(brief) > maxBriefBytes {
		fail(w, invalid("简报超过 64 KiB"))
		return
	}
	defer s.debates.lock(d.ID)()
	d, ok = s.debates.store.Get(d.ID)
	if !ok {
		debateFail(w, debate.ErrNotFound)
		return
	}
	if d.Status != debate.StatusBriefing && d.Status != debate.StatusBriefReady {
		debateFail(w, debateConflict("简报只能在审阅方启动前修改"))
		return
	}
	if d.Status == debate.StatusBriefing && d.Author.Run != "" {
		if out := d.Awaiting(); out != nil && out.Kind == debate.OutBrief {
			if err := s.debates.dropQueued(d.Author.Run, d.Marker(out.Seq)); err != nil {
				debateFail(w, err)
				return
			}
		}
	}
	now := time.Now()
	out, err := s.debates.store.Update(d.ID, func(x *debate.Debate) error {
		if x.Status != debate.StatusBriefing && x.Status != debate.StatusBriefReady {
			return debateConflict("简报只能在审阅方启动前修改")
		}
		if x.Status == debate.StatusBriefing {
			// The user's own brief replaces the one still being written.
			for i := range x.Outs {
				if x.Outs[i].Kind == debate.OutBrief && !x.Outs[i].Done {
					x.Outs[i].Sent, x.Outs[i].Done, x.Outs[i].Text = true, true, ""
				}
			}
			x.Say(now, "你直接给了简报，不再等作者")
		}
		x.Brief, x.BriefBy, x.Status = brief, "user", debate.StatusBriefReady
		return nil
	})
	if err != nil {
		debateFail(w, err)
		return
	}
	s.debateReply(w, out)
}

// confirmDebate is POST …/{debate}/confirm: the user
// confirmed the brief; the reviewer starts and gets its first message.
func (s *Server) confirmDebate(w http.ResponseWriter, r *http.Request) {
	d, ok := s.debateOf(w, r)
	if !ok {
		return
	}
	var body struct {
		Brief *string `json:"brief"`
	}
	if err := decodeStrict(r, maxBriefBytes+4096, &body); err != nil {
		fail(w, err)
		return
	}
	defer s.debates.lock(d.ID)()
	d, ok = s.debates.store.Get(d.ID)
	if !ok || d.Status != debate.StatusBriefReady {
		debateFail(w, debateConflict("现在不是等你确认简报的状态"))
		return
	}
	brief := d.Brief
	if body.Brief != nil {
		brief = trimBrief(*body.Brief)
	}
	if brief == "" || len(brief) > maxBriefBytes {
		fail(w, invalid("简报不能为空，也不能超过 64 KiB"))
		return
	}
	side, err := s.startReviewer(r.Context(), d)
	if err != nil {
		debateFail(w, err)
		return
	}
	now := time.Now()
	out, err := s.debates.store.Update(d.ID, func(x *debate.Debate) error {
		x.Brief, x.BriefBy = brief, firstNonEmpty(x.BriefBy, "user")
		if body.Brief != nil {
			x.BriefBy = "user"
		}
		x.Reviewer, x.Status, x.Round = side, debate.StatusRunning, 1
		o := x.Enqueue(debate.RoleReviewer, debate.OutReview, "", true)
		o.Text = debate.ReviewRequest(x.Marker(o.Seq), x.Config, x.Base, brief)
		x.Say(now, "已启动审阅方 %s，开始第 1 轮", side.Name)
		return nil
	})
	if err != nil {
		debateFail(w, err)
		return
	}
	s.debateReply(w, out)
}

// startReviewer launches the reviewer in the author directory at the read-only
// level. A profile that cannot enforce this level cannot participate.
func (s *Server) startReviewer(ctx context.Context, d debate.Debate) (debate.Side, error) {
	author := d.Author
	if _, err := s.debates.snap(author); err != nil {
		return debate.Side{}, debateConflict("作者的原会话已退出或切换，请重新发起")
	}
	info, err := s.PTY.Get(author.Terminal)
	if err != nil {
		return debate.Side{}, err
	}
	cwd, err := s.terminalCWD(d.WS, author.CWD)
	if err != nil {
		return debate.Side{}, err
	}
	p, err := findProfile(d.Reviewer.Profile)
	if err != nil {
		return debate.Side{}, err
	}
	if _, err := s.launchAutonomy(p, cwd, providers.AutonomyReadonly); err != nil {
		return debate.Side{}, debateConflict("%s 无法限制为只读，不能作为审阅方：%s。请使用支持只读档的 CLI 配置", p.Name, err)
	}
	req := agentRequest{WS: d.WS, CWD: cwd, Profile: p.Name, Context: info.Context, Cols: info.Cols, Rows: info.Rows, Autonomy: providers.AutonomyReadonly}
	p, cli, err := s.resolveAgent(&req)
	if err != nil {
		return debate.Side{}, err
	}
	env, _ := s.agentEnv(cwd)
	permission := providers.LaunchPermission(model.Manifest{Profile: p, CWD: cwd, Autonomy: req.Autonomy}, env)
	if permission.Level != providers.PermissionReadonly {
		return debate.Side{}, debateConflict("%s 的有效权限不是只读（项目或 CLI 配置含可写工具）；请使用严格只读的 CLI 配置", p.Name)
	}
	started, err := s.startAgent(store.NewID(), false, req, p, cli)
	if err != nil {
		return debate.Side{}, err
	}
	m := agentOf(started)
	if m == nil {
		return debate.Side{}, errors.New("审阅方启动后没有 Agent 记录")
	}
	man, err := s.agents.manifest(m.Run)
	if err != nil {
		return debate.Side{}, err
	}
	origin := managedOrigin(man)
	return debate.Side{Role: debate.RoleReviewer, Origin: origin, BindPending: !origin.Valid(), Session: origin.Session, Run: m.Run, Terminal: started.ID, Engine: p.Engine, Name: p.Name, Profile: p.Name, CWD: cwd, ReadOnly: true}, nil
}

// setDebateStatus is pause and resume.
func (s *Server) setDebateStatus(from, to, say string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d, ok := s.debateOf(w, r)
		if !ok {
			return
		}
		defer s.debates.lock(d.ID)()
		out, err := s.debates.store.Update(d.ID, func(x *debate.Debate) error {
			if x.Status != from {
				return debateConflict("现在不能%s", say)
			}
			x.Status = to
			x.Say(time.Now(), "你%s了", say)
			return nil
		})
		if err != nil {
			debateFail(w, err)
			return
		}
		if to == debate.StatusPaused {
			s.debates.quiesceQueues(out)
		}
		s.debateReply(w, out)
	}
}

// stopDebate is POST …/{debate}/stop: 「结束并汇总」. An author Agent may stop
// only its own; the reviewer has no say.
func (s *Server) stopDebate(w http.ResponseWriter, r *http.Request) {
	d, ok := s.debateOf(w, r)
	if !ok {
		return
	}
	if !debateOwn(cliCallerFrom(r.Context()), d.Author.Run, d.Author.Terminal) {
		writeError(w, http.StatusForbidden, errors.New("Agent 只能结束自己发起的对抗审阅"))
		return
	}
	defer s.debates.lock(d.ID)()
	d, ok = s.debates.store.Get(d.ID)
	if !ok {
		debateFail(w, debate.ErrNotFound)
		return
	}
	if d.Status != debate.StatusStopped {
		if err := s.debates.finish(d, debate.StopUser, "", time.Now()); err != nil {
			debateFail(w, err)
			return
		}
	}
	s.debateReply(w, d)
}

// debateVerdict is POST …/{debate}/verdict {rules:[{id, verdict}]}: the user
// rules on disputed items; both sides are told once.
func (s *Server) debateVerdict(w http.ResponseWriter, r *http.Request) {
	d, ok := s.debateOf(w, r)
	if !ok {
		return
	}
	var body struct {
		Rules []debate.Rule `json:"rules"`
	}
	if err := decodeStrict(r, 64<<10, &body); err != nil {
		fail(w, err)
		return
	}
	defer s.debates.lock(d.ID)()
	now := time.Now()
	out, err := s.debates.store.Update(d.ID, func(x *debate.Debate) error {
		if x.Status != debate.StatusStopped && x.Status != debate.StatusInterrupted {
			return debateConflict("对抗审阅结束后才能裁决")
		}
		if err := x.ApplyVerdict(body.Rules, now); err != nil {
			return fmt.Errorf("%w：%s", errInvalid, err.Error())
		}
		if x.Status == debate.StatusInterrupted {
			return nil // a side is gone: the ruling is recorded, nobody is told
		}
		a := x.Enqueue(debate.RoleAuthor, debate.OutVerdict, "", false)
		a.Text = debate.VerdictToAuthor(x.Marker(a.Seq), x, body.Rules)
		v := x.Enqueue(debate.RoleReviewer, debate.OutVerdict, "", false)
		v.Text = debate.VerdictToReviewer(x.Marker(v.Seq), x, body.Rules)
		return nil
	})
	if err != nil {
		debateFail(w, err)
		return
	}
	s.debateReply(w, out)
}

// getDebateSettings and putDebateSettings are the global defaults of the
// stop conditions: the values every new debate starts from.
func (s *Server) getDebateSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.debates.store.Settings())
}

func (s *Server) putDebateSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MaxRounds        *int   `json:"maxRounds"`
		QuietRounds      *int   `json:"quietRounds"`
		ArgueSuggestions *bool  `json:"argueSuggestions"`
		TokenBudget      *int64 `json:"tokenBudget"`
	}
	if err := decodeStrict(r, 4096, &body); err != nil {
		fail(w, err)
		return
	}
	cfg := s.debates.store.Settings()
	if body.MaxRounds != nil {
		cfg.MaxRounds = *body.MaxRounds
	}
	if body.QuietRounds != nil {
		cfg.QuietRounds = *body.QuietRounds
	}
	if body.ArgueSuggestions != nil {
		cfg.ArgueSuggestions = *body.ArgueSuggestions
	}
	if body.TokenBudget != nil {
		cfg.TokenBudget = *body.TokenBudget
	}
	if err := cfg.Validate(); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	if err := s.debates.store.SetSettings(cfg); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) registerDebates(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/review-debates/settings", s.getDebateSettings)
	mux.HandleFunc("PUT /api/review-debates/settings", s.putDebateSettings)
	mux.HandleFunc("GET /api/workspaces/{id}/review-debates", s.listDebates)
	mux.HandleFunc("POST /api/workspaces/{id}/review-debates", s.createDebate)
	mux.HandleFunc("GET /api/workspaces/{id}/review-debates/{debate}", s.getDebate)
	mux.HandleFunc("PUT /api/workspaces/{id}/review-debates/{debate}/brief", s.putDebateBrief)
	mux.HandleFunc("POST /api/workspaces/{id}/review-debates/{debate}/confirm", s.confirmDebate)
	mux.HandleFunc("POST /api/workspaces/{id}/review-debates/{debate}/pause", s.setDebateStatus(debate.StatusRunning, debate.StatusPaused, "暂停"))
	mux.HandleFunc("POST /api/workspaces/{id}/review-debates/{debate}/resume", s.setDebateStatus(debate.StatusPaused, debate.StatusRunning, "继续"))
	mux.HandleFunc("POST /api/workspaces/{id}/review-debates/{debate}/stop", s.stopDebate)
	mux.HandleFunc("POST /api/workspaces/{id}/review-debates/{debate}/verdict", s.debateVerdict)
}
