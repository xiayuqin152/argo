package browser

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/statefile"
)

const Method = "browser"

const (
	MaxScreenshot  = 8 << 20
	MaxPDF         = 8 << 20
	DefaultTimeout = 30 * time.Second
	CaptureTimeout = 2 * time.Minute
	MaxTimeout     = 10 * time.Minute
	// Navigation leaves 15 seconds for page feedback and the host reply.
	MaxNavigationTimeout = MaxTimeout - 15*time.Second
	maxBatch             = 50
	maxMessage           = 16 << 20
	grantTTL             = 15 * time.Second
)

type Params struct {
	Op        string          `json:"op"`
	Tab       string          `json:"tab,omitempty"`
	WS        string          `json:"ws,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	TimeoutMS int64           `json:"timeoutMs,omitempty"`
	Commands  []Params        `json:"commands,omitempty"`
	Bail      bool            `json:"bail,omitempty"`
	// GrantWaitMS > 0: when the connected Mac has not allowed this workspace,
	// ask its user and wait up to this long instead of failing at once.
	GrantWaitMS int64 `json:"grantWaitMs,omitempty"`
}

type StepResult struct {
	Op     string          `json:"op"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Code   int             `json:"code,omitempty"`
}

type Options struct {
	Layout    Layout
	Workspace func(string) error
	Resolve   func(context.Context, control.Caller, string) (string, error)
	// ExternalWS resolves a live external hosted Agent peer (e.g. a Claude Code
	// or Codex CLI running in local tmux) to its verified workspace ID. Non-hosted
	// callers return ("", false).
	ExternalWS func(peer int) (ws string, ok bool)
	// Copy puts a successfully captured screenshot on the native Mac
	// clipboard through the existing Mac capability grant/audit path.
	Copy func(context.Context, []byte) error
	// Token is the loomd token the host must present as a Bearer header.
	Token func() string
	// Upload checks `upload` paths for the caller: each must be a regular
	// file inside the workspace or the calling Agent's cwd, within the size
	// limits. The Mac then downloads them through /api/download.
	Upload func(ctx context.Context, c Caller, paths []string) ([]UploadFile, error)
	// CheckScreenshotSavePath validates a screenshot savePath up front before
	// asking the Mac to capture, returning the canonical target path if allowed.
	CheckScreenshotSavePath func(ctx context.Context, c Caller, path string) (string, error)
	// SaveScreenshot writes a validated PNG to path inside the caller's allowed
	// roots atomically without following symlinks, returning the canonical path.
	SaveScreenshot func(ctx context.Context, c Caller, path string, png []byte) (string, error)
	// Describe names a caller in the Mac authorization prompt; WorkspaceName
	// gives the workspace's display name.
	Describe      func(c Caller) string
	WorkspaceName func(ws string) string
	// TabLimit overrides the saved Agent page limit (Settings › 浏览器), for
	// tests; nil reads the setting, a value below 1 is DefaultTabLimit.
	TabLimit func() int
	// SessionGone reports that the process behind an external caller's session
	// key (the part after "<ws>/session/") no longer exists. The hub then closes
	// that session's tabs as it does when an Agent's terminal closes; nil keeps
	// them.
	SessionGone func(key string) bool
	// Now/AfterFunc make grant and heartbeat expiry deterministic in tests.
	Now       func() time.Time
	AfterFunc func(time.Duration, func()) func()
}

// UploadFile is one checked `upload` file as the host receives it.
type UploadFile struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Terminal string `json:"terminal,omitempty"`
}

const (
	MaxUploadFiles      = 10
	MaxUploadFileBytes  = 50 << 20
	MaxUploadTotalBytes = 100 << 20
	uploadTimeout       = 5 * time.Minute
)

type Caller struct {
	WS, Run, Terminal string
	Session           string
	User              bool
	// Set only by open's server-owned page selection, never decoded from args.
	auditAction string
}

func (c Caller) key() string {
	if c.Run != "" {
		return c.WS + "/run/" + c.Run
	}
	if c.Terminal != "" {
		return c.WS + "/terminal/" + c.Terminal
	}
	if c.Session != "" {
		return c.WS + "/session/" + c.Session
	}
	return c.WS + "/user"
}

type Fault struct {
	Message string `json:"message"`
	Code    string `json:"code"`
	Status  int    `json:"-"`
	Exit    int    `json:"-"`
}

func (f *Fault) Error() string { return f.Message }

func canonicalFault(code string) (status, exit int, ok bool) {
	switch code {
	case "usage":
		return 400, 2, true
	case "client_unavailable", "host_not_ready":
		return 503, 3, true
	case "control_required":
		return 403, 3, true
	case "control_revoked":
		return 409, 3, true
	case "workspace_not_found", "tab_not_found":
		return 404, 1, true
	case "scope_mismatch", "forbidden", "blocked_egress":
		return 403, 1, true
	case "takeover", "cancelled", "catalog_stale":
		return 409, 1, true
	case "unsupported", "too_large":
		return 400, 1, true
	case "timeout":
		return 504, 1, true
	case "load_failed":
		// The page the caller asked for did not load (OR-016): a bad gateway
		// is the closest HTTP meaning, and the Chinese reason travels in Msg.
		return 502, 1, true
	case "failed":
		return 500, 1, true
	}
	return status, 1, false
}

func fault(status int, code, message string) error {
	exit := 1
	if s, e, ok := canonicalFault(code); ok {
		status, exit = s, e
	}
	return &Fault{Message: message, Code: code, Status: status, Exit: exit}
}

func faultFor(code, message string) error {
	status, exit, ok := canonicalFault(code)
	if !ok {
		code, status, exit = "failed", 500, 1
	}
	return &Fault{Message: message, Code: code, Status: status, Exit: exit}
}

func exitCode(err error) int {
	var f *Fault
	if errors.As(err, &f) {
		return f.Exit
	}
	return control.ExitCode(err)
}

type Hub struct {
	opts   Options
	layout Layout
	now    func() time.Time
	after  func(time.Duration, func()) func()

	mu        sync.Mutex
	openLocks map[string]*sessionOpen
	state     catalog
	saved     []byte
	// Async coalesced tabs.json persistence for non-structural URL/title churn.
	stateDirtySeq  uint64
	stateSavedSeq  uint64
	stateCommitGen uint64
	stateFlushStop func()
	stateFlushing  *stateFlush
	subs           map[*subscription]struct{}
	host           *host
	nextID         int64
	closed         bool
	asks           map[string]bool
	// askMu guards the Agent-facing view of pending ask-user requests (B-01),
	// by tab. It is never held with mu, so Agent views can read it under
	// their own locks.
	askMu       sync.Mutex
	agentAsks   map[string]agentAsk
	askListener func()
	// grantReqs are the authorization prompts waiting on the Mac, one per
	// workspace however many callers wait on it.
	grantReqs map[string]*grantRequest
	reqSeq    int64
	// claims are `ui url` links waiting for the native tab they open
	// (activate.go); guarded by mu.
	claims []*urlClaim
	// used is when each page was last used by a caller (activity), for the
	// Agent page limit (tablimit.go); guarded by mu, not persisted.
	used map[string]time.Time
	// pageSeen is the page (URL and title) a write's reply last described,
	// by tab; guarded by mu, not persisted (after a restart the first reply
	// describes the page again).
	pageSeen map[string]pageSeen
	dl       downloadBook
	// dlSaveMu serializes downloads.json persistence outside mu.
	// Lock order is strictly dlSaveMu -> mu.
	dlSaveMu   sync.Mutex
	dlSavedSeq uint64 // guarded by dlSaveMu
	warning    *statefile.Warning
	// unhookGuides stops writing demo.md again after the purge (Close).
	unhookGuides func()
	// stopReap cancels the pending reapSessions timer (agent_tabs.go).
	stopReap        func()
	audit           []AuditEvent
	auditErr        error
	auditWarning    *statefile.Warning
	auditDirtySeq   uint64
	auditFlushedSeq uint64
	// auditSaveMu serializes audit.json persistence outside mu.
	// Lock order is strictly auditSaveMu -> mu.
	auditSaveMu sync.Mutex
}

func New(opts Options) (*Hub, error) {
	l := opts.Layout
	var err error
	if l.State == "" {
		l, err = DefaultLayout()
		if err != nil {
			return nil, err
		}
	}
	if err = l.Prepare(); err != nil {
		return nil, err
	}
	path := filepath.Join(l.State, "tabs.json")
	c, doc, err := loadCatalogDoc(path)
	// A file the framework already set aside is reset like a rejected one.
	warning, reset := doc.Warning, doc.Data == nil && doc.Warning != nil && !doc.ReadOnly
	if err != nil {
		var invalid *invalidCatalog
		if !errors.As(err, &invalid) {
			return nil, err
		}
		if warning, err = tabsKind.Reject(path, doc, err); err != nil {
			return nil, err
		}
		c, reset = newCatalog(), !doc.ReadOnly
	}
	h := &Hub{opts: opts, layout: l, state: c, warning: warning, subs: map[*subscription]struct{}{}, grantReqs: map[string]*grantRequest{}, used: map[string]time.Time{}}
	if err := h.loadAudit(); err != nil {
		return nil, err
	}
	h.now = opts.Now
	if h.now == nil {
		h.now = time.Now
	}
	h.after = opts.AfterFunc
	if h.after == nil {
		h.after = func(d time.Duration, f func()) func() {
			t := time.AfterFunc(d, f)
			return func() { t.Stop() }
		}
	}
	h.saved, _ = json.Marshal(c)
	if reset {
		if err := h.saveLocked(); err != nil {
			return nil, err
		}
	}
	h.dl = newDownloadBook()
	h.loadDownloadsLocked()
	h.flushDownloads()
	h.unhookGuides = statefile.OnTextRewritten(func() { syncDemoGuides(l) })
	h.scheduleReap()
	return h, nil
}

// StartupWarning reports a recovery without granting callers mutable state.
func (h *Hub) StartupWarning() *statefile.Warning {
	if h.warning == nil {
		return nil
	}
	w := *h.warning
	return &w
}

func (h *Hub) scope(ws string) error {
	if ws == "" {
		return usage("缺少 ws / --workspace")
	}
	if h.opts.Workspace == nil {
		return fault(503, "client_unavailable", "workspace resolver 未就绪")
	}
	if err := h.opts.Workspace(ws); err != nil {
		return fault(404, "workspace_not_found", err.Error())
	}
	return nil
}

func (h *Hub) RegisterControl(s *control.Server) {
	s.Handle(Method, func(ctx context.Context, r control.Request) (any, error) {
		var p Params
		if err := decode(r.Params, &p); err != nil {
			return nil, usage("参数不是合法的 browser JSON：%v", err)
		}
		if r.Run != "" && !runID.MatchString(r.Run) {
			return nil, usage("LOOM_RUN_ID 不合法")
		}
		if h.opts.Resolve == nil {
			return nil, usage("workspace resolver 未就绪")
		}
		var ws string
		var err error
		if r.Run == "" && r.Terminal == "" && r.TaskRun == "" {
			if r.Task == "" && h.opts.ExternalWS != nil && r.Peer > 0 {
				if extWS, ok := h.opts.ExternalWS(r.Peer); ok {
					if extWS == "" {
						return nil, fault(403, "scope_mismatch", "后台任务或受管 Agent 没有可信的工作区绑定")
					}
					if p.WS != "" && p.WS != extWS {
						return nil, fault(403, "scope_mismatch", "workspace 与可信 caller 元数据不一致")
					}
					ws, err = h.opts.Resolve(ctx, control.Caller{}, extWS)
					if err != nil {
						return nil, resolveFault(err)
					}
				}
			}
			if ws == "" && r.Agent {
				return nil, fault(403, "scope_mismatch", "后台任务或受管 Agent 没有可信的工作区绑定")
			}
		}
		if ws == "" {
			ws, err = h.opts.Resolve(ctx, control.Caller{Run: r.Run, Terminal: r.Terminal, TaskRun: r.TaskRun}, p.WS)
			if err != nil {
				return nil, resolveFault(err)
			}
		}
		v, err := h.Do(ctx, Caller{WS: ws, Run: r.Run, Terminal: r.Terminal, Session: r.Session}, p)
		if err != nil {
			return nil, &control.Error{Msg: err.Error(), Code: exitCode(err)}
		}
		return v, nil
	})
}

func (h *Hub) Do(ctx context.Context, c Caller, p Params) (any, error) {
	if err := h.scope(c.WS); err != nil {
		return nil, err
	}
	maxTimeout := MaxTimeout
	if p.Op == "ask-user" {
		maxTimeout = time.Hour
	}
	if p.TimeoutMS < 0 || p.TimeoutMS > maxTimeout.Milliseconds() {
		return nil, usage("timeoutMs 必须在 0..%d", maxTimeout.Milliseconds())
	}
	if p.GrantWaitMS < 0 || p.GrantWaitMS > MaxTimeout.Milliseconds() {
		return nil, usage("grantWaitMs 必须在 0..600000")
	}
	if p.Op == "use" && p.Tab == "" {
		return nil, usage("use 需要标签 id")
	}
	if p.WS != "" && p.WS != c.WS {
		return nil, fault(403, "scope_mismatch", "workspace 与可信 caller 不一致")
	}
	if p.Op == "replay" {
		return h.replay(ctx, c, p)
	}
	if p.Op == "batch" {
		if len(p.Commands) < 1 || len(p.Commands) > maxBatch {
			return nil, usage("batch 需要 1..50 条命令")
		}
		if p.GrantWaitMS > 0 && batchNeedsGrant(p.Commands) {
			if err := h.awaitGrant(ctx, c, time.Duration(p.GrantWaitMS)*time.Millisecond); err != nil {
				return nil, err
			}
		}
		out := []StepResult{}
		for _, cmd := range p.Commands {
			if cmd.Op == "batch" || cmd.WS != "" && cmd.WS != c.WS {
				return nil, usage("batch 不允许嵌套或改变 workspace")
			}
			v, err := h.Do(ctx, c, cmd)
			s := StepResult{Op: cmd.Op, OK: err == nil}
			if err != nil {
				s.Error = err.Error()
				s.Code = exitCode(err)
			} else {
				s.Result, _ = json.Marshal(v)
			}
			out = append(out, s)
			if err != nil && (p.Bail || fatalBatch(err)) || ctx.Err() != nil {
				break
			}
		}
		return map[string]any{"results": out}, nil
	}
	spec, ok := ops[p.Op]
	if !ok {
		return nil, usage("未知的浏览器命令：%s", p.Op)
	}
	a, err := checkArgs(p.Op, spec, p.Args)
	if err != nil {
		return nil, err
	}
	spec.readOnly = commandReadOnly(p.Op, a)
	if p.Op == "tabs" {
		h.mu.Lock()
		v := h.callerTabsStateLocked(c)
		h.mu.Unlock()
		return v, nil
	}
	if p.Op == "downloads" {
		tab := ""
		if p.Tab != "" {
			var ok bool
			if tab, ok = NormalizeTab(p.Tab); !ok {
				return nil, usage("标签 id 应形如 t1")
			}
			// A tab filter must not reveal another session's or the user's
			// downloads; without a tab the workspace-wide list is unchanged.
			h.mu.Lock()
			_, err := h.commandPageLocked(c, tab, p.Op)
			h.mu.Unlock()
			if err != nil {
				return nil, err
			}
		}
		return h.listDownloads(ctx, c.WS, tab, a)
	}
	if p.Op == "use" {
		id, ok := NormalizeTab(p.Tab)
		if !ok {
			return nil, usage("标签 id 应形如 t1")
		}
		h.mu.Lock()
		t, err := h.commandPageLocked(c, id, p.Op)
		if err != nil {
			h.mu.Unlock()
			return nil, err
		}
		changed := h.activateLocked(c, t)
		err = h.saveLocked()
		tab := *t
		h.mu.Unlock()
		if err != nil {
			return nil, err
		}
		h.announceActivation(c, c.WS, tab.ID, changed)
		return map[string]any{"tab": tab}, nil
	}
	// Resolve an explicit --tab before asking the Mac's user for browser
	// control: a page that exists in this workspace but belongs to another
	// session (or was not handed over) is refused at once instead of after a
	// pointless authorization prompt. A missing tab keeps the old order.
	if p.Tab != "" && !c.User {
		id, valid := NormalizeTab(p.Tab)
		if !valid {
			return nil, usage("标签 id 应形如 t1")
		}
		h.mu.Lock()
		t := h.findLocked(id)
		foreign := t != nil && t.WS == c.WS && !h.canOperateLocked(c, t)
		h.mu.Unlock()
		if foreign {
			return nil, foreignPageFault()
		}
	}
	savePath := ""
	if p.Op == "screenshot" {
		if sp, ok := a["savePath"].(string); ok {
			savePath = sp
			delete(a, "savePath")
			if h.opts.CheckScreenshotSavePath == nil || h.opts.SaveScreenshot == nil {
				return nil, faultFor("unsupported", "截图保存能力不可用")
			}
			if _, err := h.opts.CheckScreenshotSavePath(ctx, c, savePath); err != nil {
				return nil, err
			}
		}
	}
	if p.GrantWaitMS > 0 {
		if err := h.awaitGrant(ctx, c, time.Duration(p.GrantWaitMS)*time.Millisecond); err != nil {
			return nil, err
		}
	}
	if p.Op == "open" {
		return h.open(ctx, c, p, a)
	}
	if p.Op == "upload" {
		if h.opts.Upload == nil {
			return nil, faultFor("unsupported", "文件上传不可用")
		}
		paths := []string{}
		for _, v := range a["paths"].([]any) {
			paths = append(paths, v.(string))
		}
		files, err := h.opts.Upload(ctx, c, paths)
		if err != nil {
			return nil, err
		}
		delete(a, "paths")
		a["files"] = files
	}
	id := p.Tab
	h.mu.Lock()
	if id == "" {
		if c.User {
			id = h.state.Active[c.WS]
		} else {
			id = h.state.Current[c.key()]
		}
	}
	if id != "" {
		var valid bool
		id, valid = NormalizeTab(id)
		if !valid {
			h.mu.Unlock()
			return nil, usage("标签 id 应形如 t1")
		}
	}
	t, err := h.commandPageLocked(c, id, p.Op)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	if p.Op == "ask-user" && h.asks[id] {
		h.mu.Unlock()
		h.historyRejected(c, id, p.Op, a, "这个标签已有等待中的用户协助请求")
		return nil, failed("这个标签已有等待中的用户协助请求")
	}
	asking := h.asks[id]
	taken := t.Takeover || asking
	h.mu.Unlock()
	if !c.User && taken && !spec.readOnly {
		// UD-04: a user who left the tab 5 minutes ago gets it handed back
		// here; one still using it sees that the Agent is waiting.
		if !h.releaseIdleTakeover(c.WS, id) {
			if !asking {
				h.markAgentWaiting(c.WS, id)
			}
			msg := takeoverMessage(id, p.Op)
			h.historyRejected(c, id, p.Op, a, msg)
			return nil, fault(409, "takeover", msg)
		}
	}
	if p.Op == "ask-user" {
		return h.askUser(ctx, c, id, a, p.TimeoutMS)
	}
	h.activity(c, id, p.Op)
	mark := h.downloadMark(c.WS)
	obj, hs, token, _, err := h.command(ctx, c, id, p.Op, a, commandTimeout(p, a))
	if err != nil {
		return nil, err
	}
	if p.Op == "close" {
		h.mu.Lock()
		if !h.grantStillValidLocked(hs, token, c.WS) {
			h.mu.Unlock()
			return nil, fault(409, "control_revoked", "授权在关闭标签期间被撤销")
		}
		if h.removeTabLocked(id) {
			err = h.saveLocked()
		}
		h.mu.Unlock()
		if err != nil {
			return nil, err
		}
		h.publishTabs(c.WS)
		h.broadcastCatalog()
		return map[string]any{}, nil
	}
	if obj == nil {
		obj = map[string]any{}
	}
	if p.Op == "screenshot" {
		raw, _ := obj["png"].(string)
		png, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || !IsPNG(png) {
			return nil, failed("截图结果不是有效 PNG")
		}
		if len(png) > MaxScreenshot {
			return nil, fault(400, "too_large", "截图超过 8 MiB")
		}
		if savePath != "" {
			canonicalPath, err := h.opts.SaveScreenshot(ctx, c, savePath, png)
			if err != nil {
				return nil, err
			}
			obj["savedPath"] = canonicalPath
			obj["bytes"] = len(png)
		}
		if copy, _ := a["copy"].(bool); copy {
			if h.opts.Copy == nil {
				return nil, faultFor("unsupported", "Mac 剪贴板能力不可用")
			}
			if err := h.opts.Copy(ctx, png); err != nil {
				return nil, err
			}
			obj["copied"] = true
		}
	}
	if p.Op == "pdf" {
		raw, _ := obj["pdf"].(string)
		body, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || !IsPDF(body) {
			return nil, failed("PDF 结果不是有效 PDF")
		}
		if len(body) > MaxPDF {
			return nil, fault(400, "too_large", "PDF 超过 8 MiB")
		}
	}
	// A write that made the page download names the files (v1.42).
	if !spec.readOnly {
		if started := h.downloadsAfter(c.WS, id, mark); len(started) > 0 {
			obj["downloads"] = started
		}
	}
	// A navigation says how it ended (loaded / timeout / failed, and why).
	requested, _ := a["url"].(string)
	addNavigation(p.Op, requested, obj)
	if !spec.readOnly {
		h.notePage(c, id, obj)
	}
	return obj, nil
}

// tabMissingMessage says the tab does not exist or was closed. Empty id means
// the caller had no current or explicit tab at all.
func tabMissingMessage(id string) string {
	if id == "" {
		return "标签不存在或已关闭；可用 tabs 查看当前 workspace 可用标签，或用 open --new 新开"
	}
	return fmt.Sprintf("标签 %s 不存在或已关闭；可用 tabs 查看当前 workspace 可用标签，或用 open --new 新开", id)
}

// tabForeignMessage says the tab belongs to another workspace without naming
// that workspace or exposing any of its page data. The legacy substring
// "找不到本 workspace 的标签" stays for existing callers that recognize it.
func tabForeignMessage(id string) string {
	return fmt.Sprintf("标签 %s 属于其他工作区，不能跨工作区操作（找不到本 workspace 的标签）；请切到对应工作区或在当前工作区用 open --new 新开", id)
}

// tabLookupFault distinguishes a missing/closed tab from a tab that exists in
// another workspace; both keep the tab_not_found fault code.
func tabLookupFault(id, ws string, t *Tab) error {
	if t == nil {
		return faultFor("tab_not_found", tabMissingMessage(id))
	}
	if t.WS != ws {
		return faultFor("tab_not_found", tabForeignMessage(id))
	}
	return nil
}

// A page hand-off allows operation but not closing another owner's page.
func (h *Hub) commandPageLocked(c Caller, id, op string) (*Tab, error) {
	t := h.findLocked(id)
	if err := tabLookupFault(id, c.WS, t); err != nil {
		return nil, err
	}
	if !h.canOperateLocked(c, t) {
		return nil, foreignPageFault()
	}
	if op == "close" && !c.User {
		if owner := c.owner(); owner != "user" && t.Owner != owner {
			return nil, faultFor("forbidden", "只能关闭你自己打开的标签")
		}
	}
	return t, nil
}

// Apply the same takeover rules before and during dispatch.
func commandReadOnly(op string, args map[string]any) bool {
	return ops[op].readOnly && !(op == "find" && args["scroll"] == true) &&
		!(op == "screenshot" && screenshotMutates(args))
}

// commandTimeout covers the operation's own wait and the work before its reply.
// TimeoutMS remains an explicit overall deadline override, including when it is
// shorter than args.timeout; no non-ask command may exceed MaxTimeout.
func commandTimeout(p Params, a map[string]any) time.Duration {
	dur := DefaultTimeout
	if p.Op == "screenshot" || p.Op == "pdf" {
		dur = CaptureTimeout
	}
	if p.Op == "upload" {
		dur = uploadTimeout
	}
	if p.Op == "wait" {
		if n, _ := a["timeout"].(float64); n > 0 {
			dur = time.Duration(n)*time.Millisecond + 5*time.Second
		}
		if n, _ := a["ms"].(float64); n > 0 {
			dur = max(dur, time.Duration(n)*time.Millisecond+5*time.Second)
		}
	} else if n, _ := a["timeout"].(float64); n > 0 {
		// Actionability or navigation wait, followed by settle and feedback.
		dur = max(dur, time.Duration(n)*time.Millisecond+15*time.Second)
	}
	if p.TimeoutMS > 0 {
		dur = time.Duration(p.TimeoutMS) * time.Millisecond
	}
	return min(dur, MaxTimeout)
}

func (h *Hub) open(ctx context.Context, c Caller, p Params, a map[string]any) (any, error) {
	tab, url := p.Tab, a["url"].(string)
	fresh := a["new"] == true || a["newTab"] == true
	unlock := h.lockOpen(c)
	defer unlock()
	h.mu.Lock()
	hs, token, err := h.requireGrantLocked(c.WS)
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	g := h.callerGroupLocked(c)
	explicitTab := tab != ""
	if tab != "" {
		id, valid := NormalizeTab(tab)
		if !valid {
			h.mu.Unlock()
			return nil, faultFor("tab_not_found", tabMissingMessage(tab))
		}
		t := h.findLocked(id)
		if err := tabLookupFault(id, c.WS, t); err != nil {
			h.mu.Unlock()
			return nil, err
		}
		if !h.canOperateLocked(c, t) {
			h.mu.Unlock()
			return nil, faultFor("tab_not_found", "找不到你自己的浏览器 tab 内的页面")
		}
		tab = id
	} else if !fresh {
		// The page is already open in the Agent's own group: show it instead
		// of navigating (or opening) a second copy. `open --new` and an
		// explicit --tab still do what they say.
		if t := h.reusablePageLocked(c, url); t != nil {
			changed := h.activateLocked(c, t)
			err := h.saveLocked()
			out := *t
			h.mu.Unlock()
			if err != nil {
				return nil, err
			}
			c.auditAction = reasonSameURL
			h.announceActivation(c, c.WS, out.ID, changed)
			return map[string]any{"tab": out, "reused": true, "reason": reasonSameURL}, nil
		}
	}
	// An Agent's page budget (tablimit.go): `--new` at the limit moves the page
	// used longest ago, and a group whose current page is gone moves its most
	// recently used one, instead of opening more pages.
	reason := ""
	if !c.User {
		if fresh {
			if t, why := h.navTargetLocked(c, true); t != nil {
				tab, fresh, explicitTab, reason = t.ID, false, false, why
			}
		} else if tab == "" && g != nil && h.findLocked(g.Current) == nil {
			if t := h.mostRecentLocked(h.ownPagesLocked(c)); t != nil {
				tab = t.ID
			}
		}
	}
	if tab == "" && g != nil {
		tab = g.Current
	}
	if !fresh && h.findLocked(tab) != nil {
		if reason == "" && !explicitTab {
			reason = reasonCurrentPage
		}
		if reason != "" {
			c.auditAction = reason
		}
		h.mu.Unlock()
		navArgs := map[string]any{"url": url}
		if timeout, ok := a["timeout"]; ok {
			navArgs["timeout"] = timeout
		}
		raw, _ := json.Marshal(navArgs)
		went, err := h.Do(ctx, c, Params{Op: "goto", Tab: tab, Args: raw, TimeoutMS: p.TimeoutMS})
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		t := h.findLocked(tab)
		if t == nil || t.WS != c.WS {
			h.mu.Unlock()
			return nil, faultFor("tab_not_found", "浏览器 tab 已关闭；请重试 open")
		}
		if g := h.groupLocked(t.Group); g == nil || g.WS != c.WS {
			h.mu.Unlock()
			return nil, faultFor("tab_not_found", "浏览器 tab 已关闭；请重试 open")
		}
		if !h.canOperateLocked(c, t) {
			h.mu.Unlock()
			if explicitTab {
				return nil, foreignPageFault()
			}
			return nil, faultFor("tab_not_found", "浏览器 tab 已关闭；请重试 open")
		}
		h.selectTabLocked(c, t)
		out := *t
		err = h.saveLocked()
		h.mu.Unlock()
		if err != nil {
			return nil, err
		}
		reply := map[string]any{"tab": out}
		if m, ok := went.(map[string]any); ok && m["navigation"] != nil {
			reply["navigation"] = m["navigation"]
		}
		if reason == reasonTabLimit {
			// Why no new page was opened, so the Agent knows which page moved.
			reply["reused"], reply["reason"], reply["limit"] = true, reason, h.tabLimit()
		}
		return reply, nil
	}
	var group Group
	if g != nil {
		group = *g
	}
	id, err := h.allocateTabLocked()
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}
	rev := h.state.Revision
	h.mu.Unlock()

	owner := c.owner()
	if group.ID == "" {
		group = Group{ID: "b" + strings.TrimPrefix(id, "t"), WS: c.WS, Session: c.key(), Terminal: c.Terminal}
	}
	h.mu.Lock()
	pending := Tab{ID: id, WS: c.WS, Group: group.ID, Order: len(h.state.Tabs), URL: url, Owner: owner, Loading: true, Created: h.now().UTC().Format(time.RFC3339Nano)}
	h.mu.Unlock()
	openArgs := map[string]any{"url": url, "owner": owner}
	if timeout, ok := a["timeout"]; ok {
		openArgs["timeout"] = timeout
	}
	res, commandID, err := h.callHost(ctx, c, hs, token, id, "open", openArgs, commandTimeout(p, a), rev, &pending)
	if err != nil {
		h.rollbackOpen(hs, commandID, id, "revoked")
		return nil, err
	}
	var opened struct {
		TabState *struct {
			URL          string `json:"url"`
			Title        string `json:"title"`
			Loading      bool   `json:"loading"`
			CanGoBack    bool   `json:"canGoBack"`
			CanGoForward bool   `json:"canGoForward"`
			Takeover     bool   `json:"takeover"`
			Seq          uint64 `json:"seq"`
		} `json:"tabState"`
	}
	if err := json.Unmarshal(res.raw, &opened); err != nil || opened.TabState == nil {
		h.rollbackOpen(hs, commandID, id, "failed")
		return nil, faultFor("failed", "本地浏览器 open 没有返回初始 tabState")
	}
	st := opened.TabState
	if st.Seq == 0 || CheckURL(st.URL) != nil || len(st.Title) > 4096 {
		h.rollbackOpen(hs, commandID, id, "failed")
		return nil, faultFor("failed", "本地浏览器 open 的 tabState 无效")
	}
	h.mu.Lock()
	if !h.grantStillValidLocked(hs, token, c.WS) {
		h.mu.Unlock()
		h.rollbackOpen(hs, commandID, id, "revoked")
		return nil, fault(409, "control_revoked", "授权在打开标签期间被撤销")
	}
	// A group explicitly closed while a new page was loading stays closed.
	if g != nil && h.groupLocked(group.ID) == nil {
		h.mu.Unlock()
		h.rollbackOpen(hs, commandID, id, "closed")
		return nil, faultFor("tab_not_found", "浏览器 tab 已关闭；请重试 open")
	}
	t := pending
	if h.groupLocked(group.ID) == nil {
		if existing := h.callerGroupLocked(c); existing != nil {
			group = *existing
			t.Group = group.ID
		} else {
			h.state.Groups = append(h.state.Groups, group)
		}
	}
	t.Order = len(h.state.Tabs)
	t.URL = st.URL
	t.Title = truncateText(st.Title, 4096)
	t.Loading = st.Loading
	t.CanGoBack = st.CanGoBack
	t.CanGoForward = st.CanGoForward
	t.Takeover = st.Takeover
	h.state.Tabs = append(h.state.Tabs, t)
	h.selectTabLocked(c, &t)
	h.state.Revision++
	err = h.saveLocked()
	if err == nil {
		hs.seq[id] = st.Seq
		h.auditLocked(hs, c, id, "open", st.URL)
	}
	h.mu.Unlock()
	if err != nil {
		h.rollbackOpen(hs, commandID, id, "save_failed")
		return nil, err
	}
	h.flushAudit()
	h.activity(c, id, "open")
	h.publishTabs(c.WS)
	h.broadcastCatalog()
	// The Mac answers open only for a page that loaded (a failure or timeout
	// is an error), so the document is committed.
	reply := map[string]any{"tab": t}
	reply["navigation"] = navigationOf(url, map[string]any{"url": t.URL, "title": t.Title, "committed": true, "loading": t.Loading})
	return reply, nil
}

func resolveFault(err error) error {
	var f *Fault
	if errors.As(err, &f) {
		return err
	}
	var ce *control.Error
	if errors.As(err, &ce) {
		return err
	}
	return fault(403, "scope_mismatch", err.Error())
}

func (h *Hub) activity(c Caller, tab, op string) { h.activityClaim(c, tab, op, "") }

// activityClaim is activity for a tab adopted for a `ui url` claim: the event
// carries the claim token the page that opened the link holds.
func (h *Hub) activityClaim(c Caller, tab, op, claim string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	group := ""
	if t := h.findLocked(tab); t != nil {
		group = t.Group
		h.used[tab] = now
	}
	h.publishWSLocked(c.WS, func() []byte {
		ev := map[string]any{"type": "browserActivity", "run": c.Run, "terminal": c.Terminal, "session": c.key(), "group": group, "tab": tab, "op": op, "at": now.UTC().Format(time.RFC3339Nano)}
		if claim != "" {
			ev["claim"] = claim
		}
		return eventBytes(c.WS, ev)
	})
}

func (h *Hub) command(ctx context.Context, c Caller, tab, op string, args map[string]any, dur time.Duration) (map[string]any, *host, string, int64, error) {
	h.mu.Lock()
	hs, token, err := h.requireGrantLocked(c.WS)
	if err != nil {
		h.mu.Unlock()
		return nil, nil, "", 0, err
	}
	rev := h.state.Revision
	h.mu.Unlock()
	res, id, err := h.callHost(ctx, c, hs, token, tab, op, args, dur, rev, nil)
	return res.obj, hs, token, id, err
}

func (h *Hub) requireGrantLocked(ws string) (*host, string, error) {
	if h.closed {
		return nil, "", fault(503, "client_unavailable", "浏览器服务已停止")
	}
	hs := h.host
	if hs == nil {
		return nil, "", fault(503, "client_unavailable", "本地 Argo 客户端未连接；网页操作需要客户端在线")
	}
	if !hs.ready {
		return nil, "", fault(503, "host_not_ready", "本地浏览器尚未就绪")
	}
	if hs.grant == nil {
		return nil, "", fault(403, "control_required", "需要本地用户在 Mac 上允许 Agent 操作此 workspace")
	}
	if !hs.grant.covers(ws) {
		return nil, "", fault(403, "control_required", "当前连接只授权了 workspace "+hs.grant.workspace)
	}
	if !h.now().Before(hs.grant.expiresAt) {
		return nil, "", fault(409, "control_revoked", "浏览器操作授权已过期")
	}
	return hs, hs.grant.token, nil
}

func fatalBatch(err error) bool {
	var f *Fault
	if !errors.As(err, &f) {
		return false
	}
	switch f.Code {
	case "client_unavailable", "host_not_ready", "control_required", "control_revoked", "timeout":
		return true
	}
	return false
}

func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	if h.unhookGuides != nil {
		h.unhookGuides()
	}
	if h.stopReap != nil {
		h.stopReap()
	}
	if h.stateFlushStop != nil {
		h.stateFlushStop()
		h.stateFlushStop = nil
	}
	var dead *host
	if hs := h.host; hs != nil {
		h.detachLocked(hs, "server_stopped", "client_unavailable")
		h.host = nil
		dead = hs
	}
	for s := range h.subs {
		s.sink.End(events.CodeEnded, "Argo 正在停止")
	}
	h.subs = map[*subscription]struct{}{}
	h.mu.Unlock()
	h.flushState()
	h.flushDownloads()
	h.flushAudit()
	if dead != nil {
		_ = dead.conn.Close(websocket.StatusGoingAway, "argo stopping")
	}
}

func opaque() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func decode(b []byte, v any) error {
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("只接受一个 JSON 对象")
	}
	return nil
}

// Token is the loomd bearer token; the host WebSocket requires this header and
// an exact same-origin Origin, never a page cookie.
func (o *Options) hostToken() string {
	if o.Token == nil {
		return ""
	}
	return o.Token()
}
