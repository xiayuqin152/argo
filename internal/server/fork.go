package server

// Forking a working agent (docs/api.md v1.20): POST /api/agents/{run}/fork
// and the control method agent.fork (`loomd agent fork`) start another agent
// with the source's context. On the same engine the native CLI forks the
// session (claude --resume <sid> --fork-session, codex fork <sid>); onto
// another CLI, or on the same one with mode "handoff" (FT36-02: a new session
// that carries a summary, not the whole context), the first message is a
// handoff text (internal/agent/handoff). The user's instruction is typed in
// once the new CLI is ready. The source terminal may have exited (FT34-01) or
// returned to a shell: the text comes from the run's records and the replay
// ptyd kept.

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
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/ptyd"
)

// Readiness of the new CLI, overridable by tests.
var (
	// forkReadyTimeout bounds the initial wait for the new CLI.
	forkReadyTimeout = 90 * time.Second
	// forkQuiet is how long the output must rest after the ready signal
	// (Claude's SessionStart hook, Codex's prompt) before typing.
	forkQuiet = 500 * time.Millisecond
	// forkIdle is the fallback signal: output then this long without any.
	forkIdle = 3 * time.Second
	// forkHookGrace is how long a Claude fork waits for its SessionStart
	// hook before the fallback signal counts too.
	forkHookGrace = 20 * time.Second
)

// codexPrompt is the glyph of Codex's composer prompt.
const codexPrompt = "›"

type forkRef struct {
	Run   string `json:"run"`
	Title string `json:"title"`
}

type forkRequest struct {
	AwaitViewer bool   `json:"awaitViewer,omitempty"`
	Prompt      string `json:"prompt"`
	CLI         string `json:"cli"`
	Placement   string `json:"placement"`
	Readonly    bool   `json:"readonly"`
	Mode        string `json:"mode"` // "" (native on the same engine), native or handoff
	// Handoff is what the user chose in the preview (FT34-03); loomd builds
	// the text again from the source's records, never from the page.
	Handoff handoff.Options `json:"handoff"`
	// HandOff marks the source as handed to this fork (FT34-04): only a
	// writable handoff fork does.
	HandOff bool `json:"handOff"`
	Cols    int  `json:"cols"`
	Rows    int  `json:"rows"`
}

type forkInfo struct {
	Source         string `json:"source"`         // the source run
	SourceTerminal string `json:"sourceTerminal"` // its terminal, for the split
	Mode           string `json:"mode"`           // native | handoff
	Placement      string `json:"placement"`      // right | down | tab
	Message        bool   `json:"message"`        // a first message is typed in once ready
	HandedOff      bool   `json:"handedOff"`      // the source is marked as handed to it
	HandOffError   string `json:"handOffError,omitempty"`
}

// forkView is the new agent terminal plus how it was made.
type forkView struct {
	terminalView
	Fork forkInfo `json:"fork"`
}

const maxForkPrompt = 64 << 10

func (s *Server) forkAgent(w http.ResponseWriter, r *http.Request) {
	var body forkRequest
	if err := decode(r, maxForkPrompt+4096, &body); err != nil {
		fail(w, err)
		return
	}
	v, err := s.fork(r.PathValue("run"), body)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// RegisterForkControl adds agent.fork to the control socket: the caller's
// LOOM_RUN_ID is the source.
func (s *Server) RegisterForkControl(c *control.Server) {
	c.Handle("agent.fork", func(ctx context.Context, req control.Request) (any, error) {
		if req.Run == "" {
			return nil, &control.Error{Msg: "只能在 Argo 启动的 Agent 里分叉（缺少 LOOM_RUN_ID）", Code: control.CodeUsage}
		}
		var p forkRequest
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return nil, &control.Error{Msg: "参数无效：" + err.Error(), Code: control.CodeUsage}
			}
		}
		v, err := s.fork(req.Run, p)
		if err != nil {
			code := control.CodeFailed
			if errors.Is(err, errInvalid) {
				code = control.CodeUsage
			}
			return nil, &control.Error{Msg: err.Error(), Code: code}
		}
		return map[string]any{"run": v.Agent.Run, "terminal": v.ID, "profile": v.Agent.Profile, "mode": v.Fork.Mode, "cwd": v.CWD}, nil
	})
}

func (s *Server) fork(run string, req forkRequest) (forkView, error) {
	if len(req.Prompt) > maxForkPrompt {
		return forkView{}, invalid("指令太长（≤%d 字节）", maxForkPrompt)
	}
	switch req.Placement {
	case "":
		req.Placement = "right"
	case "right", "down", "tab":
	default:
		return forkView{}, invalid("placement 只能是 right、down 或 tab")
	}
	if err := checkForkMode(req.Mode); err != nil {
		return forkView{}, err
	}
	if err := req.Handoff.Check(); err != nil {
		return forkView{}, invalid("%s", err.Error())
	}
	src, source, cwd, err := s.forkSource(run)
	if err != nil {
		return forkView{}, err
	}
	target := source.Profile
	if req.CLI != "" {
		if target, err = findProfile(req.CLI); err != nil {
			return forkView{}, err
		}
	}
	// A fork on the same CLI keeps the source session's explicit model (for
	// example the model picked for that launch); the catalog profile alone does
	// not carry it. Another CLI or engine keeps its own settings.
	if target.Engine == source.Profile.Engine && target.Name == source.Profile.Name && (target.Engine == "claude" || target.Engine == "codex") {
		if modelName := providers.ProfileModel(source.Profile); modelName != "" && providers.ProfileModel(target) != modelName {
			if target, err = providers.WithModel(target, modelName); err != nil {
				return forkView{}, invalid("%s", err.Error())
			}
		}
	}
	// Resolved here: ptyd may have been started with another PATH. The
	// detected path first (api.md v1.21), else the command looked up.
	cli, err := profileExecutable(target)
	if err != nil {
		return forkView{}, invalid("%s 未安装或不在 PATH 中", target.Command)
	}
	cols, rows := req.Cols, req.Rows
	if cols <= 0 || rows <= 0 {
		cols, rows = src.Cols, src.Rows
	}
	native := target.Engine == source.Profile.Engine && (target.Engine == "claude" || target.Engine == "codex")
	if req.Mode == "native" && !native {
		return forkView{}, invalid("%s 不能原生分叉这个 Agent，只能带交接文本", target.Name)
	}
	native = native && req.Mode != "handoff"
	if native && target.Engine == "claude" {
		// claude --resume finds the session under the project of its cwd.
		cwd = source.CWD
	}
	env, note := s.agentEnv(cwd)
	var m model.Manifest
	var text string
	if native {
		if target.Engine == "codex" {
			// Compare and launch with the same home, including when an
			// older run recorded it only in a rollout path.
			source.NativeHome = providers.CodexHome(source)
			if req.CLI == "" && target.NativeHome == "" {
				target.NativeHome = source.NativeHome
			}
		}
		if err := providers.CheckForkHome(source, target, env); err != nil {
			return forkView{}, invalid("%s", err.Error())
		}
		// A live terminal can precede its wrapper's runtime record on restart.
		// Do not treat the previous launch's binding as an ended source.
		if meta := agentOf(src); target.Engine == "codex" && !source.Demo && src.Alive && meta != nil {
			if _, err := store.ReadLaunchRuntime(source); err != nil || meta.Launch != source.LaunchID {
				return forkView{}, invalid("暂时无法确认源 Codex 进程，请稍后重试分叉")
			}
		}
		if m, err = s.nativeForkManifest(source); err != nil {
			return forkView{}, invalid("%s", err.Error())
		}
		m.Profile = target
		m.CWD = cwd
	} else {
		ws := source.WorkspaceID
		if ws == "" {
			ws = src.WS
		}
		if m, err = handoffManifest(target, cwd, ws, source.Leader, env); err != nil {
			return forkView{}, err
		}
		m.ForkRunID, m.Notify = run, source.Notify
		context := s.handoffSource(run, src, cwd)
		if err := req.Handoff.CheckSource(context); err != nil {
			return forkView{}, invalid("%s", err.Error())
		}
		text = handoff.BuildWith(context, req.Handoff)
	}
	// A fork keeps the source's lower permission level (FT8-03); a target
	// that cannot apply it is refused before anything is recorded.
	if source.Autonomy != "" {
		if m.Autonomy, err = providers.LaunchAutonomy(m.Profile, m.CWD, source.Autonomy, env); err != nil {
			return forkView{}, invalid("%s", err.Error())
		}
	}
	if err := providers.CheckResumePermission(source, m, env); err != nil {
		return forkView{}, invalid("%s", err)
	}
	awaitViewer, err := s.viewerIntent(m.Profile.Engine, req.AwaitViewer)
	if err != nil {
		return forkView{}, err
	}
	m.LaunchID = store.UUID()
	opening, err := forkOpening(text, req.Prompt, req.Readonly)
	if err != nil {
		return forkView{}, err
	}
	if err := store.Create(m); err != nil {
		return forkView{}, err
	}
	info, err := s.launchAgent(m, cli, src.WS, cwd, src.Context, cols, rows, opening, env, note, awaitViewer, nil)
	if err != nil {
		return forkView{}, err
	}
	mode := "handoff"
	if native {
		mode = "native"
	}
	fi := forkInfo{Source: run, SourceTerminal: src.ID, Mode: mode, Placement: req.Placement, Message: opening.Text != ""}
	// The fork runs either way; a mark that cannot be written is reported
	// and the source stays as it was (the user may mark it again).
	if req.HandOff && !native && !req.Readonly {
		if err := s.agents.handOff(run, &model.HandOff{Run: m.ID, Name: target.Name, At: time.Now().UTC()}); err != nil {
			log.Printf("fork %s: hand-off mark: %v", run, err)
			fi.HandOffError = "未能标为已交接：" + err.Error()
		} else {
			fi.HandedOff = true
		}
	}
	return forkView{terminalView: s.terminalView(info), Fork: fi}, nil
}

// Select the source under the same lock as the clear command. Checking a
// second observation could retire the fence for a replacement rollout while
// leaving the old thread in the already prepared fork.
func (s *Server) nativeForkManifest(source model.Manifest) (model.Manifest, error) {
	if source.Profile.Engine != "codex" || source.Demo {
		return providers.ForkManifest(source)
	}
	q, err := s.queue.get(source.ID)
	if err != nil {
		return model.Manifest{}, err
	}
	defer s.queue.release(source.ID, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	m, err := providers.ForkManifest(source)
	if err != nil {
		return model.Manifest{}, err
	}
	clearing, err := q.codexClearingIn(source, m.ForkSourceID, m.NativeHome)
	if err != nil {
		return model.Manifest{}, err
	}
	if clearing {
		return model.Manifest{}, errors.New("Codex 正在切换会话，请在新会话保存后重试分叉")
	}
	return m, nil
}

// handedView: a run handed to a fork (FT34-04) has no finished turn waiting
// for the user; anything else it shows (a question, an error) still counts.
func handedView(v state.View, to *model.HandOff) state.View {
	if to == nil || v.State != state.Done {
		return v
	}
	// Suppress only the finished turn covered by the hand-off mark. A newer turn
	// the user continued in the source run keeps its done-unread mark.
	if to.At.IsZero() || !v.StateStartedAt.After(to.At) {
		v.Attention, v.Unread = 0, false
	}
	return v
}

// forkSource is the source run's terminal, manifest and the directory a
// fork starts in: where the source terminal is now (v1.3).
func (s *Server) forkSource(run string) (ptyd.Info, model.Manifest, string, error) {
	// A fork reads the original run; it never types into its released shell.
	src, err := s.agentViewTerminal(run)
	if err != nil {
		return ptyd.Info{}, model.Manifest{}, "", err
	}
	e, err := s.agents.entry(run)
	if err != nil {
		return ptyd.Info{}, model.Manifest{}, "", err
	}
	e.mu.Lock()
	source := e.manifest
	e.mu.Unlock()
	cwd := src.CwdNow
	if cwd == "" || !isDir(cwd) {
		cwd = src.CWD
	}
	if checked, err := s.terminalCWD(src.WS, cwd); err == nil {
		cwd = checked
	} else {
		cwd = source.CWD
	}
	return src, source, cwd, nil
}

// handoffPreview is GET /api/agents/{run}/handoff and
// /api/sessions/{id}/handoff (FT34-03): the text a handoff fork would send
// now with the options of the query (omit=a,b&from=k), every section with its
// length (the left-out ones too, so the dialog can offer them back) and the
// conversation's user turns.
type handoffPreview struct {
	// Source identifies the selected physical history record even when its
	// path in Text is masked. Agent previews have no history source token.
	Source        string               `json:"source,omitempty"`
	Text          string               `json:"text"`
	Chars         int                  `json:"chars"`
	Sections      []handoffSectionView `json:"sections"`
	Turns         []string             `json:"turns"`
	HasTranscript bool                 `json:"hasTranscript"`
	// Message is the first message for an Agent taking the session over
	// (FT89-02), present when the request names a prompt: the text and that
	// instruction, composed as a handoff fork's (handoff.Compose).
	Message string `json:"message,omitempty"`
}

type handoffSectionView struct {
	Key      string `json:"key"`
	Title    string `json:"title"`
	Chars    int    `json:"chars"`
	Optional bool   `json:"optional"`
}

func previewOptions(r *http.Request) (handoff.Options, error) {
	var o handoff.Options
	q := r.URL.Query()
	o.Context = q.Get("context")
	if v := q.Get("omit"); v != "" {
		o.Omit = strings.Split(v, ",")
	}
	if v := q.Get("from"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return o, invalid("from 必须是数字")
		}
		o.From = n
	}
	if err := o.Check(); err != nil {
		return o, invalid("%s", err.Error())
	}
	return o, nil
}

func previewOf(src handoff.Source, o handoff.Options) handoffPreview {
	text := handoff.BuildWith(src, o)
	v := handoffPreview{Text: text, Chars: utf8.RuneCountInString(text), Sections: []handoffSectionView{}, Turns: handoff.Turns(src.Messages), HasTranscript: src.Transcript != ""}
	if v.Turns == nil {
		v.Turns = []string{}
	}
	for _, sec := range handoff.Sections(src, handoff.Options{From: o.From, Context: o.Context}) {
		v.Sections = append(v.Sections, handoffSectionView{Key: sec.Key, Title: sec.Title, Chars: utf8.RuneCountInString(sec.Body), Optional: slices.Contains(handoff.Optional, sec.Key)})
	}
	return v
}

func (s *Server) agentHandoff(w http.ResponseWriter, r *http.Request) {
	o, err := previewOptions(r)
	if err != nil {
		fail(w, err)
		return
	}
	run := r.PathValue("run")
	src, _, cwd, err := s.forkSource(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	context := s.handoffSource(run, src, cwd)
	if err := o.CheckSource(context); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, previewOf(context, o))
}

// markHandOff is PUT /api/agents/{run}/handed {run}: mark the run as handed
// to one of its handoff forks again (the mark at the fork failed).
func (s *Server) markHandOff(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Run string `json:"run"`
	}
	if err := decode(r, 4096, &body); err != nil {
		fail(w, err)
		return
	}
	run := r.PathValue("run")
	to, err := store.Manifest(body.Run)
	if err != nil || to.ForkRunID != run || to.ForkSourceID != "" {
		fail(w, invalid("%s 不是这个 Agent 带交接文本分叉出的 Agent", body.Run))
		return
	}
	if err := s.agents.handOff(run, &model.HandOff{Run: to.ID, Name: to.Profile.Name, At: time.Now().UTC()}); err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"run": run, "handedTo": to.ID})
}

// clearHandOff is DELETE /api/agents/{run}/handed: the user takes the run
// back (they confirmed sending it a message).
func (s *Server) clearHandOff(w http.ResponseWriter, r *http.Request) {
	if err := s.agents.handOff(r.PathValue("run"), nil); err != nil {
		agentFail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func checkForkMode(mode string) error {
	switch mode {
	case "", "native", "handoff":
		return nil
	}
	return invalid("mode 只能是 native 或 handoff")
}

// handoffManifest is the run of a handoff fork: a new native session of
// target. A Leader's fork stays a Leader only where the team prompt exists;
// an engine without it is not given a prompt it cannot use.
func handoffManifest(target model.Profile, cwd, ws string, leader bool, environ ...[]string) (model.Manifest, error) {
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: cwd, Profile: target, WorkspaceID: ws}
	m.NativeHome, _ = providers.EffectiveHome(target, environ...)
	if (target.Engine == "claude" || target.Engine == "codex") && m.NativeHome == "" {
		return model.Manifest{}, providers.EffectiveHomeError(target, environ...)
	}
	switch target.Engine {
	case "claude":
		m.Leader = leader
		m.RootSessionID = store.UUID()
	case "codex":
		m.Leader = leader
	}
	if err := providers.CaptureLeadPrompt(&m); err != nil {
		return model.Manifest{}, err
	}
	return m, nil
}

type cachedForkTitle struct {
	title string
	stamp string
}

func forkSourceStamp(m model.Manifest) string {
	var b strings.Builder
	if dir, err := store.Dir(m.ID); err == nil {
		for _, name := range []string{"manifest.json", "binding.json"} {
			if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
				fmt.Fprintf(&b, "%s:%d/%d;", name, info.Size(), info.ModTime().UnixNano())
			}
		}
	}
	transcript := providers.RunTranscript(m)
	if transcript == "" {
		transcript = m.Transcript
	}
	if transcript != "" {
		if info, err := os.Stat(transcript); err == nil {
			fmt.Fprintf(&b, "t:%s:%d/%d;", transcript, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

// forkTitle names the source of a fork: its title as the sidebar shows it,
// else its profile.
func (h *agentHub) forkTitle(f *forkRef) {
	h.forkTitleFor(f, "")
}

func (h *agentHub) forkTitleFor(f *forkRef, selfRun string) {
	h.forkTitleForContext(context.Background(), f, selfRun)
}

func (h *agentHub) forkTitleForContext(ctx context.Context, f *forkRef, selfRun string) {
	if f == nil || f.Title != "" {
		return
	}
	if f.Run == "" {
		f.Title = "已结束的 Agent"
		return
	}
	m, err := store.Manifest(f.Run)
	if err != nil {
		f.Title = "已结束的 Agent"
		return
	}
	// FT130-04: manual rename wins immediately without reading any transcript.
	if title := model.OneLine(m.Title); title != "" {
		f.Title = title
		return
	}
	if f.Run != selfRun {
		h.mu.Lock()
		e := h.runs[f.Run]
		live := e != nil && !e.closed.Load()
		h.mu.Unlock()
		if live {
			if e, lerr := h.loadContext(ctx, f.Run); lerr == nil {
				lead := model.Agent{}
				if len(e.snap.Agents) > 0 {
					lead = e.snap.Agents[0]
				}
				wsID := e.manifest.WorkspaceID
				profName := e.manifest.Profile.Name
				snap := e.snap
				man := e.manifest
				e.mu.Unlock()
				f.Title = agentTitle(man, snap, lead, h.s.projectName(wsID))
				if f.Title == "" {
					f.Title = profName
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
		}
	}
	// Closed source run (not in h.runs): resolve and cache by manifest +
	// transcript stamp without inserting into h.runs where forget(keep) would
	// evict and re-parse its entire transcript on every poll tick.
	stamp := forkSourceStamp(m)
	h.forkTitleMu.Lock()
	if cached, ok := h.forkTitles[f.Run]; ok && cached.stamp == stamp && cached.title != "" {
		f.Title = cached.title
		h.forkTitleMu.Unlock()
		return
	}
	h.forkTitleMu.Unlock()

	var loader providers.Loader
	snap := (*wholeLoad.Load())(&loader, m)
	lead := model.Agent{}
	if len(snap.Agents) > 0 {
		lead = snap.Agents[0]
	}
	title := agentTitle(m, snap, lead, h.s.projectName(m.WorkspaceID))
	if title == "" {
		title = m.Profile.Name
	}
	if title == "" {
		title = "已结束的 Agent"
	}
	h.forkTitleMu.Lock()
	if h.forkTitles == nil {
		h.forkTitles = map[string]cachedForkTitle{}
	}
	if len(h.forkTitles) >= 512 {
		clear(h.forkTitles)
	}
	h.forkTitles[f.Run] = cachedForkTitle{title: title, stamp: stamp}
	h.forkTitleMu.Unlock()
	f.Title = title
}

// handoffSource gathers what the handoff text says about the source agent.
// An exited CLI's replay remains available after its terminal returned to a shell.
func (s *Server) handoffSource(run string, src ptyd.Info, cwd string) handoff.Source {
	out := handoff.Source{CWD: cwd, Closed: !src.Alive || endedAgentOf(src) != nil, Workspace: handoffWorkspace(cwd)}
	if v, err := s.agents.team(run, src.ID); err == nil {
		handoffTeam(&out, v)
	}
	e, err := s.agents.load(run)
	if err == nil {
		if len(e.snap.Agents) > 0 {
			handoffConversation(&out, e.snap.Agents[0])
		}
		e.mu.Unlock()
	}
	if out.Transcript == "" {
		out.Terminal = s.terminalTail(src.ID)
	}
	return out
}

// handoffTeam takes the source's name, title, plan, open questions and
// changed files.
func handoffTeam(out *handoff.Source, v teamView) {
	out.Agent = v.Profile
	out.Title = v.Title
	if v.Plan != nil {
		out.PlanTotal = v.Plan.Total
		for _, it := range v.Plan.Items {
			out.Plan = append(out.Plan, handoff.Step{Text: it.Text, Status: it.Status})
		}
	}
	for _, a := range v.Asks {
		if a.Kind == "question" {
			out.Questions = append(out.Questions, handoff.Question{Text: a.Text, Options: a.Options})
		}
	}
	for _, c := range v.Changes {
		path := c.Rel
		if path == "" {
			path = c.Path
		}
		out.Files = append(out.Files, path)
	}
}

// handoffWorkspace is the state of the checkout dir is in; nil when it is no
// git checkout (or git does not answer in time).
func handoffWorkspace(dir string) *handoff.Workspace {
	st, more, err := gitx.ReadStatusLimit(context.Background(), dir, gitx.StatusLimit)
	if err != nil {
		return nil
	}
	return &handoff.Workspace{Branch: st.Branch, Upstream: st.Upstream, Ahead: st.Ahead, Behind: st.Behind, Changed: len(st.Files), ChangedMore: more}
}

// handoffConversation takes the lead's conversation and its task: the first
// thing the user said, else the recorded task.
func handoffConversation(out *handoff.Source, lead model.Agent) {
	if filepath.IsAbs(lead.Source) {
		if st, err := os.Stat(lead.Source); err == nil && st.Mode().IsRegular() {
			out.SessionID, out.Transcript = lead.ID, lead.Source
		}
	}
	userTurns := make(map[string]string, len(lead.UserTurns))
	for _, turn := range lead.UserTurns {
		userTurns[turn.NativeID] = turn.Text
	}
	for _, entry := range lead.Entries {
		if (entry.Role != "user" && entry.Role != "assistant") || injected(entry.Text) {
			continue
		}
		if entry.Role == "user" && len(lead.UserTurns) > 0 {
			text, ok := userTurns[entry.NativeID]
			if !ok {
				continue
			}
			entry.Text = text
			delete(userTurns, entry.NativeID) // one prompt may have several native text blocks
		}
		out.Messages = append(out.Messages, handoff.Message{Role: entry.Role, Text: entry.Text})
		if out.Task == "" && entry.Role == "user" {
			out.Task = entry.Text
		}
	}
	if out.Task == "" {
		out.Task = lead.Task
	}
}

// injected reports user-role records the CLI writes itself (environment,
// instructions, slash command output), not something the user said.
func injected(text string) bool {
	t := strings.TrimSpace(text)
	for _, p := range []string{"<environment_context>", "<user_instructions>", "<permissions instructions>", "# AGENTS.md instructions", "<command-", "<local-command-", "<system-reminder>", "<task-notification>"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	return false
}

// terminalTail is the last lines of a terminal's screen, from ptyd's replay.
func (s *Server) terminalTail(id string) string {
	r, _, err := s.readReplay(context.Background(), id, nil, false)
	if err != nil {
		return ""
	}
	return handoff.TerminalTail(r.raw, handoff.TerminalLines)
}

// Both fork entry points queue the complete instruction. A native fork with
// only the read-only prefix leaves it in the composer without pressing Enter.
func forkOpening(handoffText, prompt string, readonly bool) (queueItem, error) {
	text, submit := handoff.Compose(handoffText, prompt, readonly)
	if text == "" {
		return queueItem{}, nil
	}
	text, err := checkQueueText(text)
	return queueItem{Text: text, Submit: submit, Source: "fork"}, err
}

// waitReady waits for the new CLI to take input: a Claude CLI reports
// SessionStart through its observer hook, Codex shows its prompt; then the
// output must rest for forkQuiet. The established idle fallback also watches
// forkHookGrace for Claude; a queued opening prompt needs a stronger signal.
func (s *Server) waitReady(ctx context.Context, term string, m model.Manifest, opening bool) (result error) {
	stream, info, err := s.PTY.AttachWithContext(ctx, term, ptyd.AttachOptions{})
	if err != nil {
		return err
	}
	defer stream.Close()
	clock := newCLIReadyClock(info, time.Now())
	defer func() {
		if result != nil && clock.protected {
			result = fmt.Errorf("%w: %v", errViewerStart, result)
		}
	}()
	var startedAt atomic.Int64
	var lastOut atomic.Int64 // unix nanoseconds of the latest output
	var prompt, ended atomic.Bool
	go func() {
		var tail string
		var boundaryTail string
		nativeOutput := !clock.protected
		boundary := ptyd.ViewerStartBoundary(m.LaunchID)
		for {
			data, ev, err := stream.Next()
			if err != nil {
				ended.Store(true)
				return
			}
			if ev != nil {
				if ev.Type == "snapshot" && clock.protected {
					// A fresh snapshot may replay the wrapper notice again. Only
					// the current launch's boundary can admit native bytes.
					tail, boundaryTail, nativeOutput = "", "", false
					prompt.Store(false)
					lastOut.Store(0)
				}
				if ev.Type == "viewer-started" && !ev.At.IsZero() {
					startedAt.Store(ev.At.UnixNano())
				}
				if ev.Type == "exit" {
					ended.Store(true)
					return
				}
				continue
			}
			chunk := string(data)
			if !nativeOutput {
				boundaryTail += chunk
				i := strings.Index(boundaryTail, boundary)
				if i < 0 {
					// Retain only a possible split marker, not waiting output.
					if len(boundaryTail) >= len(boundary) {
						boundaryTail = boundaryTail[len(boundaryTail)-len(boundary)+1:]
					}
					continue
				}
				chunk, boundaryTail, nativeOutput = boundaryTail[i+len(boundary):], "", true
			}
			if clock.protected && chunk == "" {
				continue // the boundary itself is not CLI output
			}
			tail += chunk
			if len(tail) > 8192 {
				tail = tail[len(tail)-8192:]
			}
			if strings.Contains(tail, codexPrompt) {
				prompt.Store(true)
			}
			lastOut.Store(time.Now().UnixNano())
		}
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return errors.New("新 CLI 未就绪（超时）")
		case <-tick.C:
		}
		if at := startedAt.Load(); at != 0 {
			clock.started(time.Unix(0, at))
		}
		if ended.Load() {
			return errors.New("新 CLI 已退出")
		}
		if !time.Now().Before(clock.deadline) {
			return errors.New("新 CLI 未就绪（超时）")
		}
		if clock.start.IsZero() {
			continue
		}
		last := lastOut.Load()
		if last == 0 {
			continue
		}
		rest := time.Since(time.Unix(0, last))
		engine := m.Profile.Engine
		switch engine {
		case "claude":
			if sessionStarted(m.ID) && rest >= forkQuiet {
				return nil
			}
			if time.Since(clock.start) <= forkHookGrace {
				continue
			}
		case "codex":
			if prompt.Load() && rest >= forkQuiet {
				return nil
			}
		}
		if rest >= forkIdle {
			if opening && !clock.protected && !noHooks(engine) {
				// Quiet startup output can be a banner or a login screen.
				// The queue can recover once the live composer appears.
				return errors.New("新 CLI 尚未显示输入框")
			}
			return nil
		}
	}
}

// sessionStarted reports a SessionStart hook in the run's events.
func sessionStarted(run string) bool {
	dir, err := store.Dir(run)
	if err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	return err == nil && strings.Contains(string(b), `"hook_event_name":"SessionStart"`)
}
