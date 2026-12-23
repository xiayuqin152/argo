package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/ptyd"
)

// cliCaller is the socket-authenticated identity attached to the shared HTTP
// handler. Workspace is derived from the run/terminal or verified task team,
// never from request JSON.
type cliCaller struct {
	Run         string
	Terminal    string
	Task        string
	Workspace   string
	Autonomy    string
	Agent       bool
	Approved    bool
	Peer        int
	Creator     *ptyd.TerminalCreator
	External    *hostedCaller
	taskUnowned bool
}

var cliReadExternalPeerPatterns = []string{
	"GET /api/agents/{run}/queue",
	"GET /api/agents/{run}/queue/{id}",
	"GET /api/terminals/{id}/wakes",
	"GET /api/terminals/{id}/continue",
	"GET /api/sessions/{id}/wakes",
	"GET /api/agent-approvals/{id}",
	"GET /api/workspaces/{id}/simulator/devices",
	"GET /api/workspaces/{id}/simulator/status",
	"GET /api/workspaces/{id}/simulator/screenshot",
	"GET /api/agents/{run}/task-reports/{execution}/previous",
}

// cliRouteNeedsExternalPeer reports whether a CLI route needs externalPeer
// discovery when no Run/Terminal/Task is set. All non-Read capabilities fail
// closed (return true); Read routes need it only when they inspect cliCallerFrom.
func cliRouteNeedsExternalPeer(route argocli.Route) bool {
	if route.Capability != argocli.Read {
		return true
	}
	switch route.Pattern {
	case "GET /api/agents/{run}/queue",
		"GET /api/agents/{run}/queue/{id}",
		"GET /api/terminals/{id}/wakes",
		"GET /api/terminals/{id}/continue",
		"GET /api/sessions/{id}/wakes",
		"GET /api/agent-approvals/{id}",
		"GET /api/workspaces/{id}/simulator/devices",
		"GET /api/workspaces/{id}/simulator/status",
		"GET /api/workspaces/{id}/simulator/screenshot",
		"GET /api/agents/{run}/task-reports/{execution}/previous":
		return true
	default:
		return false
	}
}

type cliCallerKey struct{}

func cliCallerFrom(ctx context.Context) cliCaller {
	caller, _ := ctx.Value(cliCallerKey{}).(cliCaller)
	return caller
}

// IsCLIAgent reports whether ctx belongs to an Agent-originated argo-cli call.
func IsCLIAgent(ctx context.Context) bool {
	return cliCallerFrom(ctx).Agent
}

// RegisterCLIControl shares the web UI's handlers with the CLI. The socket's
// peer identity and ControlGate run first; cli.request is never admitted for
// restricted background tasks. The token stays inside the daemon.
func (s *Server) RegisterCLIControl(c *control.Server) {
	c.Handle("cli.request", func(ctx context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := decodeControl(req, &p); err != nil {
			return nil, err
		}
		s.Handler() // initialise the full API mux once, including fixed endpoints
		// clone is write-global, denied to Agent/task callers by default.
		ctx = context.WithValue(ctx, repoCloneCLIKey{}, req.Run == "" && req.Task == "" && !req.Agent)
		r, handler, route, err := s.prepareCLIRequest(ctx, s.apiMux, p)
		if err != nil {
			return nil, err
		}
		reportRead := route.Pattern == "GET /api/agents/{run}/task-reports/{execution}/previous"
		caller, err := s.resolveCLICallerWithOptions(ctx, req, reportRead, cliRouteNeedsExternalPeer(route))
		if err != nil {
			return nil, err
		}
		return s.cliRequestPrepared(r, handler, route, p, caller)
	})
	c.Handle("cli.context", func(ctx context.Context, req control.Request) (any, error) {
		out := map[string]any{"run": req.Run, "terminal": req.Terminal, "task": req.Task}
		if req.Run != "" || req.Terminal != "" || req.TaskRun != "" {
			ws, err := s.CallerWorkspace(ctx, control.Caller{Run: req.Run, Terminal: req.Terminal, TaskRun: req.TaskRun}, "")
			if err != nil {
				return nil, err
			}
			out["workspace"] = ws
		}
		if req.Run == "" && req.Terminal == "" && req.Task == "" {
			if external := s.externalPeer(req.Peer); external != nil {
				out["external"], out["workspace"] = external, external.Workspace
			}
		}
		return out, nil
	})
	c.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
		if req.Agent || req.Run != "" || req.Task != "" {
			return nil, &control.Error{Msg: "仅允许用户交互终端直接执行该操作", Code: control.CodeFailed}
		}
		return map[string]any{"operator": true}, nil
	})
}

func (s *Server) resolveCLICaller(ctx context.Context, req control.Request, reportRead bool) (cliCaller, error) {
	return s.resolveCLICallerWithOptions(ctx, req, reportRead, true)
}

func (s *Server) resolveCLICallerWithOptions(ctx context.Context, req control.Request, reportRead, needExternal bool) (cliCaller, error) {
	caller := cliCaller{
		Run:         req.Run,
		Terminal:    req.Terminal,
		Task:        req.Task,
		Agent:       req.Run != "" || req.Agent,
		Peer:        req.Peer,
		taskUnowned: req.TaskUnowned,
	}
	if req.Run != "" || req.Terminal != "" || req.TaskRun != "" {
		var ws string
		var err error
		if reportRead {
			ws, err = s.reportCallerWorkspace(req.Run, req.Terminal, req.TaskRun)
		} else {
			ws, err = s.CallerWorkspace(ctx, control.Caller{Run: req.Run, Terminal: req.Terminal, TaskRun: req.TaskRun}, "")
		}
		if err != nil {
			return cliCaller{}, err
		}
		caller.Workspace = ws
	}
	if caller.Run != "" {
		loadManifest := store.Manifest
		if reportRead {
			loadManifest = store.ManifestReadOnly
		}
		m, err := loadManifest(caller.Run)
		if err != nil {
			return cliCaller{}, err
		}
		caller.Autonomy = m.Autonomy
	} else if req.TaskRun != "" {
		loadManifest := store.Manifest
		if reportRead {
			loadManifest = store.ManifestReadOnly
		}
		m, err := loadManifest(req.TaskRun)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return cliCaller{}, err
			}
		} else {
			caller.Autonomy = m.Autonomy
		}
	}
	if needExternal && caller.Run == "" && caller.Terminal == "" && caller.Task == "" {
		caller.External = s.externalPeer(req.Peer)
		if caller.External != nil {
			caller.Workspace, caller.Agent = caller.External.Workspace, true
		}
	}
	return caller, nil
}

// callerRestrictedAutonomy reports a non-full autonomy level for an Agent
// caller (either pre-populated on caller or loaded from its run manifest).
// Corrupt/unreadable manifests fail closed; absent manifests (synthetic test
// callers) return "".
func callerRestrictedAutonomy(caller cliCaller) (string, error) {
	if !caller.Agent {
		return "", nil
	}
	level := caller.Autonomy
	if level == "" && caller.Run != "" {
		m, err := store.Manifest(caller.Run)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			return "", err
		}
		level = m.Autonomy
	}
	if level != "" && level != providers.AutonomyFull {
		return level, nil
	}
	return "", nil
}

type repoCloneCLIKey struct{}

const errRepoCloneAgentDenied = "仓库克隆属于 write-global，Agent 默认不能调用；请由用户在新建项目中克隆"

func (s *Server) prepareCLIRequest(ctx context.Context, mux *http.ServeMux, p argocli.Request) (*http.Request, http.Handler, argocli.Route, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, argocli.Route{}, err
	}
	bad := func(msg string) (*http.Request, http.Handler, argocli.Route, error) {
		return nil, nil, argocli.Route{}, &control.Error{Msg: msg, Code: control.CodeUsage}
	}
	switch p.Method {
	case "GET", "POST", "PUT", "DELETE", "PATCH":
	default:
		return bad("不支持的 HTTP 方法")
	}
	u, err := url.ParseRequestURI(p.Path)
	if err != nil || u.IsAbs() || u.Host != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/api/") || path.Clean(u.Path) != u.Path || strings.Contains(u.Path, "\\") {
		return bad("路径必须是 /api/ 下的 JSON 接口，不能包含重定向或路径跳转")
	}
	if len(p.Body) > 1<<20 {
		return bad("请求正文超过 1 MiB")
	}
	if len(p.Body) != 0 && !json.Valid(p.Body) {
		return bad("请求正文不是合法 JSON")
	}
	r, err := http.NewRequestWithContext(ctx, p.Method, "http://127.0.0.1"+u.RequestURI(), bytes.NewReader(p.Body))
	if err != nil {
		return nil, nil, argocli.Route{}, err
	}
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("Authorization", "Bearer "+s.Token)
	r.Header.Set("Content-Type", "application/json")
	if p.IfMatch != "" {
		r.Header.Set("If-Match", p.IfMatch)
	}
	handler, pattern := mux.Handler(r)
	if pattern == "POST /api/repositories/clone" && ctx.Value(repoCloneCLIKey{}) != true {
		return bad(errRepoCloneAgentDenied)
	}
	route, ok := argocli.LookupRoute(pattern)
	if !ok {
		return bad("这个接口不在 argo-cli 的 JSON 接口列表中；运行 argo-cli api --help 查看")
	}
	if route.Pattern == "POST /api/network/proxy/test" {
		// Outbound HTTP/proxy probing must require user approval for Agents,
		// matching POST /api/agents/ping and POST /api/notify/history/{id}/retry.
		route.Capability = argocli.WriteGlobal
	}
	return r, handler, route, nil
}

func (s *Server) cliRequest(ctx context.Context, mux *http.ServeMux, p argocli.Request, caller cliCaller) (argocli.Response, error) {
	r, handler, route, err := s.prepareCLIRequest(ctx, mux, p)
	if err != nil {
		return argocli.Response{}, err
	}
	return s.cliRequestPrepared(r, handler, route, p, caller)
}

func (s *Server) cliRequestPrepared(r *http.Request, handler http.Handler, route argocli.Route, p argocli.Request, caller cliCaller) (argocli.Response, error) {
	if (caller.Agent || caller.Task != "") && route.Pattern == "POST /api/repositories/clone" {
		return argocli.Response{}, &control.Error{Msg: errRepoCloneAgentDenied, Code: control.CodeUsage}
	}
	if caller.Agent && route.Capability != argocli.Read {
		level, err := callerRestrictedAutonomy(caller)
		if err != nil {
			return argocli.Response{}, err
		}
		if level != "" {
			body, marshalErr := json.Marshal(map[string]string{
				"error": fmt.Sprintf("Agent %s（自主级别 %s）不能通过 argo-cli 执行写操作 %s", firstNonEmpty(caller.Run, caller.Task), level, route.Pattern),
			})
			return argocli.Response{Status: http.StatusForbidden, Body: body}, marshalErr
		}
	}
	terminalCreate := route.Pattern == "POST /api/terminals"
	if terminalCreate {
		hasTask := caller.Task != ""
		if !hasTask && !caller.taskUnowned {
			// Without a gate result, use the same permission check as ControlGate.
			// Display-only creator lookup can omit unreadable task records.
			peer := providers.ResolveTaskPeer(caller.Peer, "", true)
			if err := cmp.Or(peer.CallerErr, peer.CapErr); err != nil {
				return argocli.Response{}, fmt.Errorf("确认终端创建任务失败，未创建终端：%w", err)
			}
			hasTask = peer.HasCaller
		}
		if hasTask {
			return argocli.Response{}, &control.Error{Msg: "后台任务不能新建可见终端标签。执行命令请用当前任务的原生 shell 工具；验收复用 task 的 --check（argo task check <id> 查看既有复核）；读取任务输出用 argo task read <id>。需要交互终端时由用户在页面新建", Code: control.CodeFailed}
		}
	}
	if terminalCreate && caller.Agent {
		ws, err := s.cliTargetWorkspace(r, p.Body, caller.Workspace)
		if err == nil && ws != caller.Workspace {
			err = fmt.Errorf("目标工作区 %s 不属于调用方工作区 %s", ws, caller.Workspace)
		}
		if err == nil {
			var input terminalRequest
			if err = json.Unmarshal(p.Body, &input); err == nil {
				err = s.prepareTerminalAction(r.Context(), &input)
			}
		}
		if err != nil {
			if canceled := r.Context().Err(); canceled != nil {
				return argocli.Response{}, canceled
			}
			body, marshalErr := json.Marshal(map[string]string{"error": err.Error()})
			return argocli.Response{Status: http.StatusForbidden, Body: body}, marshalErr
		}
	}
	needsApproval := caller.Agent && (terminalCreate || route.Capability == argocli.WriteGlobal || route.Capability == argocli.Destructive)
	if caller.Agent && route.Pattern == "POST /api/sessions/{id}/resume" {
		var body sessionAction
		if json.Unmarshal(p.Body, &body) == nil && body.NewTab {
			wsID, err := s.cliTargetWorkspace(r, p.Body, caller.Workspace)
			if err == nil && wsID != caller.Workspace {
				err = fmt.Errorf("目标工作区 %s 不属于调用方工作区 %s", wsID, caller.Workspace)
			}
			if err != nil {
				errBody, marshalErr := json.Marshal(map[string]string{"error": err.Error()})
				return argocli.Response{Status: http.StatusForbidden, Body: errBody}, marshalErr
			}
			if s.WS != nil && s.sessions != nil && body.WS != "" {
				if ws, err := s.workspaceOf(body.WS); err == nil {
					if sid := cliPathValue(route.Pattern, r, "id"); sid != "" {
						if sess, ok, err := s.lookupSession(r.Context(), body.Engine, sid, body.Profile, body.Source); err == nil && ok {
							if newSessionScope(ws).context(sess.CWD) == "" {
								needsApproval = true
							} else if hist, err := inspectSessionHistory(r.Context(), sess, body.WS); err == nil && hist.newestWorkspace != "" && hist.newestWorkspace != body.WS {
								needsApproval = true
							}
						}
					}
				}
			}
		}
	}
	if needsApproval {
		if err := r.Context().Err(); err != nil {
			return argocli.Response{}, err
		}
		if s.approvals == nil {
			return argocli.Response{}, errors.New("Agent 审批存储不可用")
		}
		approval, err := s.approvals.create(r.Context(), p, route, caller)
		if err != nil {
			return argocli.Response{}, err
		}
		statusURL := "/api/agent-approvals/" + approval.ID
		message := "已提交给用户确认，id=" + approval.ID
		if approval.FeedbackError != "" {
			message += "；" + approval.FeedbackError
			if caller.Run != "" || caller.Terminal != "" {
				message += "。用 argo-cli api GET " + statusURL + " 查询决定与执行结果"
			} else {
				message += "。当前调用方没有可用于查询审批的 run/终端身份，请由用户在 Argo 审批卡片中查看决定与执行结果"
			}
		}
		receipt := map[string]any{
			"pending": true, "id": approval.ID, "status": approval.Status,
			"message": message, "statusUrl": statusURL,
		}
		if approval.FeedbackError != "" {
			receipt["feedbackError"] = approval.FeedbackError
		}
		body, err := json.Marshal(receipt)
		return argocli.Response{Status: http.StatusAccepted, Body: body}, err
	}
	return s.dispatchCLIRequest(r, p, handler, route, caller)
}

// dispatchCLIRequest runs an admitted call, or the immutable stored request of
// an approval after the user accepted it. Only the latter bypasses create(),
// and only because the UI-only decision endpoint called this function directly.
func (s *Server) dispatchCLIRequest(r *http.Request, p argocli.Request, handler http.Handler, route argocli.Route, caller cliCaller) (argocli.Response, error) {
	w := &cliWriter{header: make(http.Header)}
	// Dispatch only the handler whose exact pattern was admitted. A single
	// route mux populates PathValue/Pattern without routing through the full
	// API again, where a fixed endpoint could shadow an allowed wildcard.
	mux := http.NewServeMux()
	mux.Handle(route.Pattern, http.HandlerFunc(func(w http.ResponseWriter, routed *http.Request) {
		// Pending text is private even within a workspace. A terminal without
		// a managed run owns only its terminal id; an empty run is never an owner.
		queue := strings.HasPrefix(route.Pattern, routed.Method+" /api/agents/{run}/queue")
		wakes := strings.HasPrefix(route.Pattern, routed.Method+" /api/terminals/{id}/wakes") || route.Pattern == "GET /api/terminals/{id}/continue"
		hostedWakes := strings.HasPrefix(route.Pattern, routed.Method+" /api/sessions/{id}/wakes")
		if caller.Agent && hostedWakes && (caller.External == nil || caller.External.Session != routed.PathValue("id") || caller.External.Engine != routed.URL.Query().Get("engine") || caller.External.Workspace != routed.URL.Query().Get("ws")) {
			writeError(w, http.StatusForbidden, errors.New("Agent 只能管理自己会话的定时消息"))
			return
		}
		ownWake := caller.Terminal != "" && routed.PathValue("id") == caller.Terminal && caller.Run == ""
		if wakes && caller.Run != "" {
			if info, err := s.PTY.Get(routed.PathValue("id")); err == nil {
				if meta := agentOf(info); meta != nil {
					ownWake = meta.Run == caller.Run
				}
			}
		}
		if caller.Agent && (queue && (caller.Run == "" || routed.PathValue("run") != caller.Run) || wakes && !ownWake) {
			writeError(w, http.StatusForbidden, errors.New("Agent 只能管理自己的 run / 终端的待发消息"))
			return
		}
		// tz is the page's zone report: the handler persists it as the user's
		// observed zone and re-cuts every day boundary. That is a write, so a
		// read route must not carry it (the summary then uses the user's zone).
		if (route.Pattern == "GET /api/usage/summary" || route.Pattern == "GET /api/usage/upstream") && routed.URL.Query().Has("tz") {
			writeError(w, http.StatusBadRequest, errors.New("tz 会改写 Argo 记录的用户时区，argo-cli 不能传；用量按用户当前时区切天"))
			return
		}
		if caller.Agent && route.Pattern == "PUT /api/agents/{run}/budget" && routed.PathValue("run") != caller.Run {
			writeError(w, http.StatusForbidden, errors.New("Agent 只能修改自己的预算，不能修改其他 Run"))
			return
		}
		if caller.Agent && route.Capability != argocli.Read {
			level, err := callerRestrictedAutonomy(caller)
			if err != nil {
				writeError(w, http.StatusForbidden, err)
				return
			}
			if level != "" {
				writeError(w, http.StatusForbidden, fmt.Errorf("Agent %s（自主级别 %s）不能通过 argo-cli 执行写操作 %s", firstNonEmpty(caller.Run, caller.Task), level, route.Pattern))
				return
			}
		}
		if caller.Agent && route.Capability == argocli.WriteOwnWS {
			ws, err := s.cliTargetWorkspace(routed, p.Body, caller.Workspace)
			if err == nil && ws != caller.Workspace {
				err = fmt.Errorf("目标工作区 %s 不属于调用方工作区 %s", ws, caller.Workspace)
			}
			if err != nil {
				writeError(w, http.StatusForbidden, err)
				return
			}
		}
		if routed.Context().Err() == nil {
			handler.ServeHTTP(w, routed)
		}
	}))
	ctx := context.WithValue(r.Context(), cliCallerKey{}, caller)
	auth.New(s.Token, s.BrowserSessions).Wrap(mux).ServeHTTP(w, r.WithContext(ctx))
	if w.err != nil {
		return argocli.Response{}, w.err
	}
	// A successful mutation has a receipt even if the caller canceled while
	// it was committing. Never turn an unwritten response into an implicit 200.
	if err := r.Context().Err(); err != nil && (route.Capability == argocli.Read || w.status/100 != 2) {
		return argocli.Response{}, err
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if len(bytes.TrimSpace(w.body.Bytes())) > 0 && !json.Valid(w.body.Bytes()) {
		return argocli.Response{}, fmt.Errorf("接口返回非 JSON 内容（HTTP %d）", w.status)
	}
	return argocli.Response{Status: w.status, Body: json.RawMessage(w.body.Bytes())}, nil
}

// cliPathValue extracts a named path segment using Go's ServeMux pattern matching
// without consuming r.Body or dispatching through the full API mux.
func cliPathValue(pattern string, r *http.Request, name string) string {
	var val string
	mux := http.NewServeMux()
	mux.HandleFunc(pattern, func(_ http.ResponseWriter, routed *http.Request) {
		val = routed.PathValue(name)
	})
	clone := r.Clone(r.Context())
	clone.Body = http.NoBody
	if _, pat := mux.Handler(clone); pat == pattern {
		mux.ServeHTTP(&cliWriter{header: make(http.Header)}, clone)
	}
	return val
}

// cliTargetWorkspace resolves the one resource scope used by both the guard
// and the handler. Path, query and body must agree: accepting the first value
// would let ?ws=A hide a write whose body actually targets B.
func (s *Server) cliTargetWorkspace(r *http.Request, body json.RawMessage, preferredWS string) (string, error) {
	candidates := []string{}
	add := func(ws string) {
		if ws == "" {
			return
		}
		for _, old := range candidates {
			if old == ws {
				return
			}
		}
		candidates = append(candidates, ws)
	}
	if id := r.PathValue("id"); id != "" && strings.HasPrefix(r.URL.Path, "/api/workspaces/") {
		add(id)
	}
	if run := r.PathValue("run"); run != "" && !strings.HasPrefix(r.URL.Path, "/api/workspaces/") {
		m, err := store.Manifest(run)
		if err != nil {
			return "", err
		}
		if m.WorkspaceID == "" {
			return "", errors.New("目标 Agent 没有工作区")
		}
		add(m.WorkspaceID)
	}
	for _, ws := range r.URL.Query()["ws"] {
		add(ws)
	}
	var input struct {
		WS        string `json:"ws"`
		Workspace string `json:"workspace"`
		Target    struct {
			WS string `json:"ws"`
		} `json:"target"`
	}
	if len(body) != 0 {
		if err := json.Unmarshal(body, &input); err != nil {
			return "", err
		}
	}
	add(input.WS)
	add(input.Workspace)
	add(input.Target.WS)
	if id := r.PathValue("id"); id != "" && strings.HasPrefix(r.URL.Path, "/api/terminals/") {
		if s.PTY == nil {
			return "", errors.New("终端元数据不可用")
		}
		term, err := s.PTY.Get(id)
		if err != nil {
			return "", err
		}
		termPreferred := preferredWS
		if termPreferred == "" && len(candidates) == 1 {
			termPreferred = candidates[0]
		}
		term = s.resolveExternalTerminal(term, termPreferred)
		if term.WS == "" {
			return "", errors.New("目标终端没有工作区")
		}
		add(term.WS)
	}
	if len(candidates) == 0 {
		return "", errors.New("无法确定目标工作区，拒绝 Agent 写入")
	}
	if len(candidates) != 1 {
		return "", fmt.Errorf("目标工作区不一致：%s", strings.Join(candidates, " 与 "))
	}
	return candidates[0], nil
}

// The control protocol has a 16 MiB line bound. Keep ample room for its
// envelope; never accumulate an unbounded HTTP response in memory.
type cliWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
	err    error
}

func (w *cliWriter) Header() http.Header { return w.header }
func (w *cliWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *cliWriter) Write(b []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.body.Len()+len(b) > control.MaxLine/2 {
		w.err = errors.New("接口结果超过 8 MiB，请缩小查询范围")
		return 0, w.err
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(b)
}
