// Package uibus lets agents on the dev machine drive the Loom UI
// (docs/api.md v1.10 `loomd ui`). The `loomd ui` CLI calls the control
// methods ui.* on the running serve; the bus turns each call into a page
// event pushed over the window socket (/api/events, feed "ui"), and waits for
// the page's receipt on POST /api/ui/ack. Event formats are in EVENTS.md.
package uibus

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/events"
	"loom/internal/gitx"
	"loom/internal/ide"
	"loom/internal/workspace"
)

const (
	// AckTimeout is how long a call waits for the page's receipt.
	AckTimeout = 10 * time.Second
	// NotifyLimit notifications per NotifyWindow, across all callers.
	NotifyLimit  = 6
	NotifyWindow = time.Minute
	// URLLimit links per NotifyWindow per caller (terminal, else run).
	URLLimit = 6
	// pageQueue bounds the events waiting to be written to one page.
	pageQueue = 64
	// maxPresent bounds the page's only message, {"type":"present"}.
	maxPresent = 4 << 10
	maxAck     = 64 << 10
	maxTitle   = 200
	maxBody    = 2000
	maxKey     = 200
)

// Event is one page event (EVENTS.md).
type Event struct {
	Type           string      `json:"type"` // always "ui"
	ID             string      `json:"id"`
	Op             string      `json:"op"` // open | diff | editor.diff | changed | review.open | notify | terminal.new | url | review.replied (Post, one-way)
	WS             string      `json:"ws,omitempty"`
	Path           string      `json:"path,omitempty"`
	Line           int         `json:"line,omitempty"`
	Column         int         `json:"column,omitempty"`
	Repo           string      `json:"repo,omitempty"`
	Title          string      `json:"title,omitempty"`
	Body           string      `json:"body,omitempty"`
	Key            string      `json:"key,omitempty"`
	Cwd            string      `json:"cwd,omitempty"`
	Focus          bool        `json:"focus,omitempty"`
	Run            string      `json:"run,omitempty"`
	Terminal       string      `json:"terminal,omitempty"`
	TargetTerminal string      `json:"targetTerminal,omitempty"`
	Direction      string      `json:"direction,omitempty"`
	Review         *Comparison `json:"review,omitempty"`
	Note           string      `json:"note,omitempty"` // review.replied: the note id
	URL            string      `json:"url,omitempty"`  // url: an http(s) link to open
	// Claim is the one-time token of a link its identifiable caller expects a
	// tab for: the page puts it on the native open, the shell on its adopt
	// message, and only that adoption becomes the caller's (internal/browser).
	Claim string `json:"claim,omitempty"`
	// Reuse is the caller's own browser tab the hub moves to the link when Argo
	// opens it: a page that opens the link in Argo answers {"opened":"argo",
	// "reused":true} without opening a native tab, and the hub navigates that
	// tab. A page that does not know the field opens a native tab as always
	// (the claim then applies).
	Reuse string `json:"reuse,omitempty"`
	// Candidates are the workspaces containing the path of a call without a
	// caller workspace when no page shows any of them; WS is empty and the
	// page asks the user which one to use.
	Candidates []string `json:"candidates,omitempty"`
	*IDEOptions
}

// Ack is the page's receipt for one event.
type Ack struct {
	ID     string          `json:"id"`
	OK     bool            `json:"ok"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type pendingAck struct {
	reply chan Ack
	// Only IDE calls are tied to the original subscription and MCP request.
	editor   *page
	ctx      context.Context
	deadline time.Time
}

// Params of the control methods (what `loomd ui` sends). Paths are absolute.
type (
	OpenParams struct {
		Path   string `json:"path"`
		Line   int    `json:"line,omitempty"`
		Column int    `json:"column,omitempty"`
	}
	DiffParams struct {
		Path string `json:"path"`
	}
	ChangedParams struct {
		Repo string `json:"repo"`
	}
	NotifyParams struct {
		Title string `json:"title"`
		Body  string `json:"body,omitempty"`
		ID    string `json:"id,omitempty"`
	}
	TerminalParams struct {
		Cwd   string `json:"cwd"`
		Title string `json:"title,omitempty"`
		Focus bool   `json:"focus,omitempty"`
	}
	TerminalEditParams struct {
		ID        string `json:"id"`
		Direction string `json:"direction,omitempty"`
		Title     string `json:"title"`
	}
	URLParams struct {
		URL string `json:"url"`
		// New opens the link in a new tab (while the caller is under its tab
		// limit); by default it moves the caller's own current page.
		New bool `json:"new,omitempty"`
	}
)

// Result of every ui.* method but ui.status.
type Result struct {
	ID      string          `json:"id"`
	Op      string          `json:"op"`
	Path    string          `json:"path,omitempty"`
	Deduped bool            `json:"deduped,omitempty"`
	Page    json.RawMessage `json:"page,omitempty"` // the page's ack result
	// ui.url: the browser tab that shows the link, when the bus could tell
	// (Reused: the caller already had the page open and it was brought to the
	// front instead of opening a second copy).
	Tab    string `json:"tab,omitempty"`
	Reused bool   `json:"reused,omitempty"`
	// Reason says why no new tab was opened when Reused: same_url (the page
	// already shows it), current_page (the caller's page moved to it) or
	// tab_limit (`new` at the caller's tab limit: its least recently used page
	// moved). Navigation is the result of that move.
	Reason     string          `json:"reason,omitempty"`
	Navigation json.RawMessage `json:"navigation,omitempty"`
}

// URLTabs is what `ui url` needs from the browser hub (package browser
// implements it; serve wires it). Both are about the calling Agent's tabs.
type URLTabs interface {
	// Reuse brings the page the caller already has open at url to the front
	// and returns its tab id; ok is false when there is none.
	Reuse(c control.Request, ws, url string) (tab string, ok bool)
	// Expect says the native tab adopted for this link is this caller's: the
	// hub records the caller as its owner. claim is the one-time token the
	// page and the shell carry back ("" for a caller the hub cannot identify).
	// wait returns the tab id once it is adopted ("" after the duration),
	// cancel withdraws the claim.
	Expect(c control.Request, ws, url string) (claim string, wait func(context.Context, time.Duration) string, cancel func())
	// NavTarget is the caller's own page the link moves to instead of opening
	// a new tab, with why ("current_page", "tab_limit"); "" when a new tab is
	// right. fresh is `--new`.
	NavTarget(c control.Request, ws string, fresh bool) (tab, reason string)
	// NavigateURL moves that tab to url (after the page agreed Argo opens it)
	// and shows it; claim is the token of the window that asked. It returns the
	// navigation result.
	NavigateURL(ctx context.Context, c control.Request, ws, tab, url, claim, reason string) (any, error)
}

// URLTabWait is how long `ui url` waits for the native tab of an opened link
// to be adopted before answering without a tab id.
const URLTabWait = 3 * time.Second

// URLNavigateWait is how long a link that moves the caller's own page may take
// after the page's receipt (a page load, like a browser command).
const URLNavigateWait = 30 * time.Second

// Status is the result of ui.status.
type Status struct {
	Connected bool         `json:"connected"`
	Pages     []PageStatus `json:"pages"`
}

type PageStatus struct {
	WS    string    `json:"ws"`
	Since time.Time `json:"since"`
	// Present is the page's last presence report. Only fresh reports affect routing.
	Present time.Time `json:"present,omitzero"`
	// Theme is attached only for the caller's workspace while presence is
	// fresh. Nil means unknown: no active page/report, or another workspace.
	Theme *ThemeStatus `json:"theme,omitempty"`
}

type ThemeStatus struct {
	Appearance string    `json:"appearance"` // resolved dark/light, never "auto"
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	UpdatedAt  time.Time `json:"updatedAt"` // when this serve received the report
}

// Use the same away window for routing, diagnostics and theme visibility.
const presenceWindow = 2 * time.Minute

type page struct {
	ws      string
	since   time.Time
	seq     uint64    // connection order
	present time.Time // last presence report; zero = none yet
	theme   *ThemeStatus
	sink    events.Sink
	gone    chan struct{} // closed when the subscription ends
	next    *page         // same window's replacement, readable after gone closes
}

func (p *page) recentPresence(now time.Time) time.Time {
	if now.Sub(p.present) > presenceWindow {
		return time.Time{}
	}
	return p.present
}

// Bus connects the control methods to the pages.
type Bus struct {
	store *workspace.Store
	// Timeout overrides AckTimeout (tests).
	Timeout time.Duration
	// OnPresent receives the page's presence reports (v1.39). The page sends
	// {type:"present"} while it is visible, focused and recently used.
	OnPresent func()
	// OnLeave receives 「我先走了」 (FT23-01, {type:"leave"}): away now,
	// until the next presence report. Same ui subscription, so page order holds.
	OnLeave func()
	// OnSelection forwards native editor selections to Claude Code.
	OnSelection func(ide.Selection)
	// Snapshot, when set, is the frame after hello on every ui subscription:
	// the health warnings (FT16-01). Broadcast sends their changes.
	Snapshot func() []byte
	// TerminalWS returns the workspace of a terminal (the caller's
	// LOOM_TERMINAL_ID); nil when no terminal metadata is available.
	TerminalWS func(id string) (string, error)
	// TerminalWSFor returns the workspace of a terminal, breaking equal-depth
	// external terminal ties in favor of preferredWS when set. Falls back to
	// TerminalWS when nil.
	TerminalWSFor func(id, preferredWS string) (string, error)
	// TerminalApproval converts a verified Agent's new/split into the
	// server's existing terminal creation approval, before sending any event.
	TerminalApproval func(context.Context, control.Request, Event) (any, error)
	// ExternalWS resolves a live external hosted Agent peer (e.g. a Claude Code
	// or Codex CLI running in local tmux) to its verified workspace ID. Non-hosted
	// callers return ("", false).
	ExternalWS func(peer int) (ws string, ok bool)
	// Tabs, when set, attributes the browser tab a link opens to its caller
	// and reuses a page the caller already has open.
	Tabs URLTabs
	now  func() time.Time

	mu      sync.Mutex
	pages   map[*page]struct{}
	seq     uint64
	pending map[string]pendingAck
	notices []time.Time            // sent notifications inside the window
	keys    map[string]time.Time   // notification id → when it was sent
	urls    map[string][]time.Time // caller → links sent inside the window
}

func New(store *workspace.Store) *Bus {
	return &Bus{store: store, Timeout: AckTimeout, now: time.Now, pages: map[*page]struct{}{}, pending: map[string]pendingAck{}, keys: map[string]time.Time{}}
}

// Target is where path belongs for req's caller, by the rules of every ui
// command: the caller's workspace, or the candidate workspaces when the
// caller has none (one candidate is ws). The artifact service resolves
// `ui preview` without a terminal through it (BG40-01).
func (b *Bus) Target(req control.Request, path string) (ws string, candidates []string, err error) {
	t, _, err := b.resolve(req, path, false)
	return t.ws, t.candidates, err
}

// Preview delivers a file already authorized by the artifact service.
func (b *Bus) Preview(ctx context.Context, req control.Request, ws string, candidates []string, path string) (any, error) {
	return b.send(ctx, target{ws: ws, candidates: candidates}.event(Event{Op: "preview", Path: path}), req)
}

// Register adds the page's receipt route (server.Registrar); the auth guard
// wraps it. The page's events arrive over the window socket: see Feed.
func (b *Bus) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/ui/ack", b.ack)
	if b.OnSelection != nil {
		mux.HandleFunc("POST /api/ui/selection", b.selection)
	}
}

// Feed adds the "ui" feed to the window socket.
func (b *Bus) Feed(m *events.Mux) {
	m.Add("ui", b, events.Options{Queue: pageQueue, MaxInbound: maxPresent})
}

// RegisterControl adds the ui.* methods to the control socket.
func (b *Bus) RegisterControl(s *control.Server) {
	s.Handle("ui.open", b.open)
	s.Handle("ui.diff", b.diff)
	s.Handle("ui.changed", b.changed)
	s.Handle("ui.notify", b.notify)
	s.Handle("ui.terminal.new", b.terminalNew)
	for _, action := range []string{"split", "focus", "set-title"} {
		s.Handle("ui.terminal."+action, b.terminalEdit)
	}
	s.Handle("ui.url", b.url)
	s.Handle("ui.status", b.status)
	s.Handle("ui.terminal.diagnostics", b.terminalDiagnostics)
}

func usage(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
}

func failed(format string, args ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeFailed}
}

var errForbidden = &control.Error{Msg: "拒绝访问：路径不在任何工作区的根目录内", Code: control.CodeFailed}

func decode(req control.Request, v any) error {
	if len(req.Params) == 0 {
		return usage("缺少参数")
	}
	if err := json.Unmarshal(req.Params, v); err != nil {
		return usage("参数不是合法的 JSON：%v", err)
	}
	return nil
}

// target is where an event goes: the caller's workspace, or every workspace
// containing the path when the caller has none (in store order).
type target struct {
	ws         string
	candidates []string
}

// callerWorkspace uses a task's verified team, then the calling Agent's run
// manifest (LOOM_RUN_ID), else the terminal (LOOM_TERMINAL_ID).
// "" means a call from outside Loom, or a run started outside any workspace.
func (b *Bus) hasTerminalWS() bool {
	return b.TerminalWSFor != nil || b.TerminalWS != nil
}

func (b *Bus) terminalWS(id, preferredWS string) (string, error) {
	if b.TerminalWSFor != nil {
		return b.TerminalWSFor(id, preferredWS)
	}
	if b.TerminalWS != nil {
		return b.TerminalWS(id)
	}
	return "", failed("终端元数据不可用")
}

func (b *Bus) callerWorkspace(req control.Request) (string, error) {
	return b.callerWorkspaceFor(req, "")
}

func (b *Bus) callerWorkspaceFor(req control.Request, preferredWS string) (string, error) {
	if req.TaskRun != "" {
		m, err := store.ManifestReadOnly(req.TaskRun)
		if err != nil {
			return "", failed("读取后台任务所属团队（%s）失败：%v", req.TaskRun, err)
		}
		if m.WorkspaceID == "" {
			return "", failed("后台任务所属团队没有工作区绑定")
		}
		return m.WorkspaceID, nil
	}
	if req.Agent && req.Task != "" {
		return "", failed("后台任务没有可信的团队工作区绑定；执行命令请用原生 shell 工具，读取任务输出用 argo task read <id>")
	}
	if req.Run != "" {
		manifest := store.Manifest
		if req.Method == "ui."+terminalDiagnosticsOp {
			manifest = store.ManifestReadOnly
		}
		m, err := manifest(req.Run)
		if err != nil {
			return "", failed("读取调用方 Agent（%s）失败：%v", req.Run, err)
		}
		if m.WorkspaceID != "" {
			return m.WorkspaceID, nil
		}
	}
	if req.Terminal != "" && b.hasTerminalWS() {
		ws, err := b.terminalWS(req.Terminal, preferredWS)
		if err != nil {
			return "", failed("读取调用方终端（%s）失败：%v", req.Terminal, err)
		}
		return ws, nil
	}
	if req.Run == "" && req.Terminal == "" && req.TaskRun == "" {
		// Preserve ui.terminal.diagnostics's strictly read-only / zero-warning
		// invariant: diagnostics already fails closed on empty workspace.
		if req.Method != "ui."+terminalDiagnosticsOp && b.ExternalWS != nil && req.Peer > 0 {
			if ws, ok := b.ExternalWS(req.Peer); ok {
				if ws == "" {
					return "", failed("Agent 调用方没有可信的工作区绑定")
				}
				return ws, nil
			}
		}
		if req.Agent {
			return "", failed("Agent 调用方没有可信的工作区绑定")
		}
	}
	return "", nil
}

// resolve finds where path belongs (symlinks resolved). A caller with a
// workspace gets that workspace or an error, never another one that happens
// to contain the path too; otherwise every workspace containing it is a
// candidate. missingOK accepts a path that does not exist when its nearest
// existing ancestor is inside a root (a deleted file's diff).
func (b *Bus) resolve(req control.Request, path string, missingOK bool) (target, workspace.Resolved, error) {
	return b.resolvePath(context.Background(), req, "", path, missingOK)
}

// IDE sessions have a trusted workspace already. Control calls obtain it
// from their verified caller, never from command parameters.
func (b *Bus) resolvePath(ctx context.Context, req control.Request, bound, path string, missingOK bool) (target, workspace.Resolved, error) {
	if err := ctx.Err(); err != nil {
		return target{}, workspace.Resolved{}, err
	}
	if path == "" || !filepath.IsAbs(path) {
		return target{}, workspace.Resolved{}, usage("路径必须是绝对路径")
	}
	get := b.store.GetReadOnly
	var err error
	if bound == "" {
		get = b.store.Get
		bound, err = b.callerWorkspace(req)
		if err != nil {
			return target{}, workspace.Resolved{}, err
		}
	}
	var list []workspace.Workspace
	if bound != "" {
		w, err := get(bound)
		if err != nil {
			return target{}, workspace.Resolved{}, failed("调用方所在的工作区读取失败：%v", err)
		}
		list = []workspace.Workspace{w}
	} else if list, err = b.store.List(); err != nil {
		return target{}, workspace.Resolved{}, err
	}
	var t target
	var res workspace.Resolved
	notFound := false
	for _, w := range list {
		r, err := w.ResolveContext(ctx, path)
		if canceled := ctx.Err(); canceled != nil {
			return target{}, workspace.Resolved{}, canceled
		}
		if errors.Is(err, os.ErrNotExist) {
			notFound = true
			if !missingOK {
				continue
			}
			r, err = workspace.Resolved{Path: filepath.Clean(path)}, nil
		}
		if err != nil {
			continue
		}
		if len(t.candidates) == 0 {
			res = r
		}
		t.candidates = append(t.candidates, w.ID)
	}
	switch {
	case len(t.candidates) == 1:
		t.ws, t.candidates = t.candidates[0], nil
	case len(t.candidates) > 1:
	case notFound:
		return target{}, workspace.Resolved{}, failed("文件不存在：%s", path)
	case bound != "":
		return target{}, workspace.Resolved{}, &control.Error{Msg: fmt.Sprintf("拒绝访问：路径不在调用方所在工作区（%s）的根目录内", list[0].Name), Code: control.CodeFailed}
	default:
		return target{}, workspace.Resolved{}, errForbidden
	}
	return t, res, nil
}

func (b *Bus) open(ctx context.Context, req control.Request) (any, error) {
	var p OpenParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	return b.sendFile(ctx, req, Event{Op: "open", Path: p.Path, Line: p.Line, Column: p.Column})
}

func (b *Bus) diff(ctx context.Context, req control.Request) (any, error) {
	var p DiffParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	return b.sendFile(ctx, req, Event{Op: "diff", Path: p.Path})
}

func (b *Bus) sendFile(ctx context.Context, req control.Request, ev Event) (Result, error) {
	if ev.IDEOptions != nil && ev.WS == "" {
		return Result{}, failed("IDE 会话未绑定工作区")
	}
	if ev.Line < 0 || ev.Column < 0 || (ev.Column > 0 && ev.Line == 0) {
		return Result{}, usage("行号和列号必须是正整数（有列号时必须有行号）")
	}
	to, r, err := b.resolvePath(ctx, req, ev.WS, ev.Path, ev.Op != "open")
	if err != nil {
		return Result{}, err
	}
	if r.Real != "" {
		info, err := os.Stat(r.Real)
		if err != nil && ev.Op == "open" {
			return Result{}, failed("文件不存在：%s", ev.Path)
		}
		if err == nil && info.IsDir() {
			if ev.Op == "open" {
				return Result{}, usage("%s 是目录，open 只能打开文件", ev.Path)
			}
			return Result{}, usage("%s 是目录；看整个仓库的改动用 argo ui changed --repo", ev.Path)
		}
	}
	ev.Path = r.Path
	return b.send(ctx, to.event(ev), req)
}

// Comparison contains only the parameters of an already resolved review.
// The page does not need an MR's raw provider response or its credentials.
type Comparison struct {
	Mode        string `json:"mode"`
	Base        string `json:"base,omitempty"`
	Head        string `json:"head,omitempty"`
	CompareMode string `json:"compareMode,omitempty"`
	MR          string `json:"mr,omitempty"`
}

func (b *Bus) OpenReview(ctx context.Context, req control.Request, ws, repo, title string, comparison Comparison) error {
	_, err := b.send(ctx, Event{Op: "review.open", WS: ws, Repo: repo, Title: title, Review: &comparison}, req)
	return err
}

func (b *Bus) changed(ctx context.Context, req control.Request) (any, error) {
	var p ChangedParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	_, r, err := b.resolve(req, p.Repo, false)
	if err != nil {
		return nil, err
	}
	dir := r.Real
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	top := gitx.Toplevel(dir)
	if top == "" {
		return nil, failed("%s 不在 git 仓库里", p.Repo)
	}
	// The repository itself must be inside a root, not just the directory
	// the caller named (a root may sit inside a larger repository).
	to, rt, err := b.resolve(req, top, false)
	if err != nil {
		return nil, err
	}
	return b.send(ctx, to.event(Event{Op: "changed", Repo: rt.Path}), req)
}

func (b *Bus) notify(ctx context.Context, req control.Request) (any, error) {
	var p NotifyParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if p.Title == "" {
		return nil, usage("通知标题不能为空")
	}
	if len(p.Title) > maxTitle || len(p.Body) > maxBody || len(p.ID) > maxKey {
		return nil, usage("通知太长（标题 ≤%d 字节，正文 ≤%d 字节，--id ≤%d 字节）", maxTitle, maxBody, maxKey)
	}
	now := b.now()
	b.mu.Lock()
	b.prune(now)
	if p.ID != "" {
		if _, dup := b.keys[p.ID]; dup {
			b.mu.Unlock()
			return Result{Op: "notify", Deduped: true}, nil
		}
	}
	if len(b.notices) >= NotifyLimit {
		wait := b.notices[0].Add(NotifyWindow).Sub(now).Round(time.Second)
		b.mu.Unlock()
		return nil, failed("通知太频繁（每分钟最多 %d 条），%v 后再试", NotifyLimit, wait)
	}
	// Reserve the slot and the key; a failed delivery gives both back.
	b.notices = append(b.notices, now)
	if p.ID != "" {
		b.keys[p.ID] = now
	}
	b.mu.Unlock()
	res, err := b.send(ctx, Event{Op: "notify", Title: p.Title, Body: p.Body, Key: p.ID}, req)
	if err != nil {
		b.mu.Lock()
		for i, t := range b.notices {
			if t.Equal(now) {
				b.notices = append(b.notices[:i], b.notices[i+1:]...)
				break
			}
		}
		if p.ID != "" && b.keys[p.ID].Equal(now) {
			delete(b.keys, p.ID)
		}
		b.mu.Unlock()
	}
	return res, err
}

// prune drops notifications, ids and per-caller URL windows older than the window; b.mu is held.
func (b *Bus) prune(now time.Time) {
	cut := now.Add(-NotifyWindow)
	i := 0
	for i < len(b.notices) && !b.notices[i].After(cut) {
		i++
	}
	b.notices = b.notices[i:]
	for k, t := range b.keys {
		if !t.After(cut) {
			delete(b.keys, k)
		}
	}
	for caller, list := range b.urls {
		j := 0
		for j < len(list) && !list[j].After(cut) {
			j++
		}
		if j == len(list) {
			delete(b.urls, caller)
		} else if j > 0 {
			b.urls[caller] = list[j:]
		}
	}
}

func (b *Bus) terminalNew(ctx context.Context, req control.Request) (any, error) {
	var p TerminalParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if len(p.Title) > maxTitle {
		return nil, usage("标题太长（≤%d 字节）", maxTitle)
	}
	to, r, err := b.resolve(req, p.Cwd, false)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(r.Real); err != nil || !info.IsDir() {
		return nil, usage("%s 不是目录", p.Cwd)
	}
	ev := to.event(Event{Op: "terminal.new", Cwd: r.Path, Title: p.Title, Focus: p.Focus})
	if req.Agent {
		return b.approveTerminal(ctx, req, ev)
	}
	return b.send(ctx, ev, req)
}

func (b *Bus) approveTerminal(ctx context.Context, req control.Request, ev Event) (any, error) {
	if b.TerminalApproval == nil {
		return nil, failed("终端创建审批不可用")
	}
	return b.TerminalApproval(ctx, req, ev)
}

func (b *Bus) terminalEdit(ctx context.Context, req control.Request) (any, error) {
	var p TerminalEditParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	return b.editTerminal(ctx, req, p, "")
}

// SplitTerminal reuses the UI action after the HTTP creation route admitted
// a user call or replayed the exact user-approved Agent request.
func (b *Bus) SplitTerminal(ctx context.Context, caller control.Caller, ws, id, direction string) (any, error) {
	return b.editTerminal(ctx, control.Request{Method: "ui.terminal.split", Run: caller.Run, Terminal: caller.Terminal}, TerminalEditParams{ID: id, Direction: direction}, ws)
}

// NewTerminal sends the original new event after the HTTP creation handler
// validated its workspace/cwd and admitted a user or user-approved request.
func (b *Bus) NewTerminal(ctx context.Context, caller control.Caller, ws, cwd, title string, focus bool) (any, error) {
	if len(title) > maxTitle {
		return nil, usage("标题太长（≤%d 字节）", maxTitle)
	}
	return b.send(ctx, Event{Op: "terminal.new", WS: ws, Cwd: cwd, Title: title, Focus: focus}, control.Request{Run: caller.Run, Terminal: caller.Terminal})
}

func (b *Bus) editTerminal(ctx context.Context, req control.Request, p TerminalEditParams, preferredWS string) (any, error) {
	if p.ID == "" {
		return nil, usage("需要终端 ID")
	}
	if len(p.Title) > maxTitle {
		return nil, usage("标题太长（≤%d 字节）", maxTitle)
	}
	if req.Method == "ui.terminal.split" && p.Direction != "right" && p.Direction != "down" {
		return nil, usage("direction 必须是 right 或 down")
	}
	if !b.hasTerminalWS() {
		return nil, failed("终端元数据不可用")
	}
	bound, err := b.callerWorkspaceFor(req, preferredWS)
	if err != nil {
		return nil, err
	}
	if bound != "" && preferredWS != "" && bound != preferredWS {
		return nil, usage("目标终端不在调用方工作区")
	}
	targetPreferred := bound
	if targetPreferred == "" {
		targetPreferred = preferredWS
	}
	ws, err := b.terminalWS(p.ID, targetPreferred)
	if err != nil {
		return nil, err
	}
	if ws == "" {
		return nil, usage("终端未绑定工作区")
	}
	if bound != "" && bound != ws {
		return nil, usage("目标终端不在调用方工作区")
	}
	if preferredWS != "" && ws != preferredWS {
		return nil, usage("目标终端不在请求的工作区")
	}
	if _, err := b.store.Get(ws); err != nil {
		return nil, err
	}
	ev := Event{Op: strings.TrimPrefix(req.Method, "ui."), WS: ws, TargetTerminal: p.ID, Direction: p.Direction, Title: p.Title}
	if req.Agent && req.Method == "ui.terminal.split" {
		return b.approveTerminal(ctx, req, ev)
	}
	return b.send(ctx, ev, req)
}

// maxURL bounds a link from $BROWSER; browsers cut far longer ones anyway.
const maxURL = 8192

// url opens a link like a ⌘/Ctrl+click on a terminal link (FT64-02): it is
// what `loomd ui url`, the BROWSER of Argo's terminals and Agents, sends.
func (b *Bus) url(ctx context.Context, req control.Request) (any, error) {
	var p URLParams
	if err := decode(req, &p); err != nil {
		return nil, err
	}
	if err := checkURL(p.URL); err != nil {
		return nil, err
	}
	ws, err := b.callerWorkspace(req)
	if err != nil {
		return nil, err
	}
	// The caller's own tab already shows this page: bring it to the front.
	// Nothing is sent to a page, so nothing counts against the link limit.
	if b.Tabs != nil {
		if tab, ok := b.Tabs.Reuse(req, ws, p.URL); ok {
			return Result{ID: newID(), Op: "url", Tab: tab, Reused: true, Reason: "same_url"}, nil
		}
	}
	// A loop calling webbrowser.open must not flood the window (BG121-02).
	caller := firstNonEmpty(req.Terminal, req.Run, req.TaskRun, req.Session)
	if caller == "" && ws != "" && req.Peer > 0 {
		caller = fmt.Sprintf("peer:%d", req.Peer)
	}
	now := b.now()
	b.mu.Lock()
	if b.urls == nil {
		b.urls = map[string][]time.Time{}
	}
	b.prune(now)
	sent := b.urls[caller]
	if len(sent) >= URLLimit {
		wait := sent[0].Add(NotifyWindow).Sub(now).Round(time.Second)
		b.urls[caller] = sent
		b.mu.Unlock()
		return nil, failed("打开链接太频繁（每个终端每分钟最多 %d 个），%v 后再试", URLLimit, wait)
	}
	b.urls[caller] = append(sent, now)
	b.mu.Unlock()
	// A link goes to a page showing its caller's workspace.
	ev := Event{Op: "url", URL: p.URL, WS: ws}
	var wait func(context.Context, time.Duration) string
	cancel := func() {}
	reason := ""
	if b.Tabs != nil {
		ev.Claim, wait, cancel = b.Tabs.Expect(req, ws, p.URL)
		// A caller with a page of its own gets the link there, not in one more
		// tab; the page decides whether Argo opens it at all.
		ev.Reuse, reason = b.Tabs.NavTarget(req, ws, p.New)
	}
	res, err := b.send(ctx, ev, req)
	if err != nil { // a link that reached no page does not count
		cancel()
		b.mu.Lock()
		if s := b.urls[caller]; len(s) > 0 && s[len(s)-1].Equal(now) {
			s = s[:len(s)-1]
			if len(s) == 0 {
				delete(b.urls, caller)
			} else {
				b.urls[caller] = s
			}
		}
		b.mu.Unlock()
		return res, err
	}
	// Argo opened it in a native tab: say which, once the Mac has adopted it.
	var ack struct {
		Opened string `json:"opened"`
		Reused bool   `json:"reused"`
	}
	if wait != nil && json.Unmarshal(res.Page, &ack) == nil && ack.Opened == "argo" {
		if ack.Reused && ev.Reuse != "" {
			// The page left the link to us: no native tab is coming.
			cancel()
			nav, err := b.Tabs.NavigateURL(ctx, req, ws, ev.Reuse, p.URL, ev.Claim, reason)
			if err != nil {
				return nil, err
			}
			res.Tab, res.Reused, res.Reason = ev.Reuse, true, reason
			if raw, err := json.Marshal(nav); err == nil && string(raw) != "null" {
				res.Navigation = raw
			}
			return res, nil
		}
		res.Tab = wait(ctx, URLTabWait)
	}
	if res.Tab == "" {
		// The claim stays for the adoption that may still come; a link that
		// was only offered or went to the system browser never gets one.
		if ack.Opened != "argo" {
			cancel()
		}
	}
	return res, nil
}

// checkURL accepts an http(s) URL with a host, at most maxURL bytes, without
// spaces or control characters: the rule of the page's terminal links.
func checkURL(raw string) error {
	if raw == "" || len(raw) > maxURL || strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return usage("只能打开不含空白、不超过 %d 字节的 http(s) 链接", maxURL)
	}
	u, err := neturl.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return usage("只能打开 http(s) 链接：%s", raw)
	}
	return nil
}

func (b *Bus) status(ctx context.Context, req control.Request) (any, error) {
	bound, err := b.callerWorkspace(req)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	st := Status{Pages: []PageStatus{}}
	now := b.now()
	for p := range b.pages {
		var theme *ThemeStatus
		if bound != "" && p.ws == bound && !p.recentPresence(now).IsZero() {
			theme = p.theme
		}
		st.Pages = append(st.Pages, PageStatus{WS: p.ws, Since: p.since, Present: p.present.UTC(), Theme: theme})
	}
	st.Connected = len(st.Pages) > 0
	return st, nil
}

func newID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// Post pushes a one-way notice (no receipt is waited for, none is expected)
// to the pages; every page gets it, since the Agent it names may be shown
// in a workspace the page visits later. Unlike send (one page runs each
// event, BG3-02) a notice only marks a pane head, so every page shows it.
// false: no page took it.
func (b *Bus) Post(ev Event) bool {
	ev.Type, ev.ID = "ui", newID()
	msg, err := json.Marshal(ev)
	if err != nil {
		return false
	}
	return b.Broadcast(msg)
}

// Broadcast queues a frame that needs no receipt to every page and reports
// whether any page took it. A page that does not keep up has its
// subscription ended (overflow) and gets the current state again in the
// snapshot of the next one.
func (b *Bus) Broadcast(msg []byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	delivered := false
	for p := range b.pages {
		if p.sink.Send(msg) { // false: this page is not reading; skip it
			delivered = true
		}
	}
	return delivered
}

func (t target) event(ev Event) Event {
	ev.WS, ev.Candidates = t.ws, t.candidates
	return ev
}

// send pushes ev to one page, the one rankLocked puts first among those
// showing its workspace (any page when none does, so it can switch to it),
// and waits for its receipt. Several candidates become the one the
// first-ranked page among theirs shows; when no page shows any, the event
// keeps them all and the page asks the user.
func (b *Bus) send(ctx context.Context, ev Event, req control.Request) (Result, error) {
	ev.Type, ev.ID, ev.Run, ev.Terminal = "ui", newID(), req.Run, req.Terminal
	var msg []byte
	var err error
	if len(ev.Candidates) == 0 {
		// Encoding two editor snapshots must not block other pages' receipts.
		msg, err = json.Marshal(ev)
		b.mu.Lock()
	} else {
		// Choose the workspace and its page under the same lock.
		b.mu.Lock()
		if ws := b.shownLocked(ev.Candidates); ws != "" {
			ev.WS, ev.Candidates = ws, nil
		}
		msg, err = json.Marshal(ev)
	}
	if err != nil {
		b.mu.Unlock()
		return Result{}, err
	}
	reply := make(chan Ack, 1)
	// One page runs the event: every page used to, so a Mac window plus a
	// browser tab made two terminals and two notifications (BG3-02), and a
	// link opened twice (BG121-02). A page that is not reading is skipped
	// for the next one.
	var to *page
	for _, p := range b.rankLocked(ev.WS) {
		// IDE previews can carry file contents. Never deliver them to a
		// different workspace, even if no page shows the session's workspace.
		if ev.IDEOptions != nil && p.ws != ev.WS {
			continue
		}
		// A read never borrows another workspace's page or wakes an inactive
		// one. Normal UI actions retain their existing selection behavior.
		if ev.Op == terminalDiagnosticsOp && (p.ws != ev.WS || p.recentPresence(b.now()).IsZero()) {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if p.sink.Send(msg) {
			to = p
			break
		}
	}
	pending := pendingAck{reply: reply}
	if to != nil {
		if ev.IDEOptions != nil {
			pending.editor, pending.ctx = to, ctx
			pending.deadline = time.Now().Add(b.Timeout)
		}
		b.pending[ev.ID] = pending
	}
	b.mu.Unlock()
	if to == nil {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if ev.Op == terminalDiagnosticsOp {
			return Result{}, errDiagnosticsNoPage
		}
		return Result{}, control.Disconnected("界面操作")
	}
	defer func() {
		b.mu.Lock()
		delete(b.pending, ev.ID)
		b.mu.Unlock()
	}()
	wait := b.Timeout
	if ev.IDEOptions != nil {
		wait = time.Until(pending.deadline)
	}
	if ev.Op == terminalDiagnosticsOp && wait > AckTimeout {
		wait = AckTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
waitForAck:
	select {
	case a := <-reply:
		if ev.Op == terminalDiagnosticsOp {
			select {
			case <-to.gone:
				return Result{}, errDiagnosticsDisconnected
			default:
			}
		}
		return b.result(ev, a)
	case <-timer.C:
		if ev.Op == terminalDiagnosticsOp {
			return Result{}, errDiagnosticsTimeout
		}
		if ev.IDEOptions != nil {
			// A timely receipt can be queued before the timer wins select.
			// Only acceptAck can have removed the entry and published it.
			b.mu.Lock()
			_, waiting := b.pending[ev.ID]
			b.mu.Unlock()
			if !waiting {
				return b.result(ev, <-reply)
			}
		}
		return Result{}, failed("Argo 页面 %v 内没有回应", b.Timeout)
	case <-to.gone:
		// A page may switch to the requested workspace before it replies.
		// Follow that one handoff without resending or restarting the timer.
		if next := to.next; next != nil && to.ws != ev.WS && next.ws == ev.WS {
			to = next
			goto waitForAck
		}
		if ev.Op == terminalDiagnosticsOp {
			return Result{}, errDiagnosticsDisconnected
		}
		err = failed("Argo 页面在回执前断开，这个操作可能没有执行")
	case <-ctx.Done():
		err = ctx.Err()
		if ev.Op != "terminal.new" && ev.Op != "terminal.split" {
			return Result{}, err
		}
	}
	// The receipt may already have arrived when cancellation or disconnect
	// won the select. Do not lose a confirmed creation or wait for a new ACK.
	select {
	case a := <-reply:
		return b.result(ev, a)
	default:
		return Result{}, err
	}
}

func (b *Bus) result(ev Event, a Ack) (Result, error) {
	if !a.OK {
		if ev.Op == terminalDiagnosticsOp {
			return Result{}, errDiagnosticsRejected
		}
		msg := a.Error
		if msg == "" {
			msg = "页面拒绝了这个操作"
		}
		return Result{}, failed("%s", msg)
	}
	return Result{ID: ev.ID, Op: ev.Op, Path: firstNonEmpty(ev.Path, ev.Repo, ev.Cwd), Page: a.Result}, nil
}

// rankLocked orders the pages that may run an event on ws: those showing ws
// (every page when none does, or when ws is empty), the most recent fresh
// presence report first, then the newest connection, since a reload
// leaves the old page behind until its socket closes. b.mu is held.
func (b *Bus) rankLocked(ws string) []*page {
	var list []*page
	for p := range b.pages {
		if ws != "" && p.ws == ws {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		for p := range b.pages {
			list = append(list, p)
		}
	}
	now := b.now()
	slices.SortFunc(list, func(x, y *page) int {
		if c := y.recentPresence(now).Compare(x.recentPresence(now)); c != 0 {
			return c
		}
		return cmp.Compare(y.seq, x.seq)
	})
	return list
}

// shownLocked is the candidate shown by the page ranked first among those
// showing any of ids; "" when none does. b.mu is held.
func (b *Bus) shownLocked(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	for _, p := range b.rankLocked("") {
		if slices.Contains(ids, p.ws) {
			return p.ws
		}
	}
	return ""
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Open registers a page showing workspace req.WS (events.Source). Its
// snapshot is the hello the page's own socket used to start with.
func (b *Bus) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	if _, err := b.store.Get(req.WS); err != nil {
		if errors.Is(err, workspace.ErrNotFound) {
			return nil, events.Errorf(events.CodeNotFound, "%v", err)
		}
		return nil, err
	}
	p := &page{ws: req.WS, since: b.now().UTC(), sink: sink, gone: make(chan struct{})}
	hello, _ := json.Marshal(map[string]any{"type": "hello", "ackTimeoutMs": b.Timeout.Milliseconds()})
	b.mu.Lock()
	b.seq++
	p.seq = b.seq
	b.pages[p] = struct{}{}
	sink.Send(hello)
	b.mu.Unlock()
	// Taken after the page is registered and outside b.mu (it reads state
	// files): a change pushed meanwhile reaches this page too, possibly
	// before the snapshot, and carries a seq the page keeps over the
	// snapshot's (FT16-01).
	if b.Snapshot != nil {
		sink.Send(b.Snapshot())
	}
	return pageSub{b: b, p: p}, nil
}

type pageSub struct {
	b *Bus
	p *page
}

func (s pageSub) ReplacedBy(next events.Subscription) {
	if n, ok := next.(pageSub); ok && n.b == s.b {
		s.p.next = n.p
	}
}

func (s pageSub) Close() {
	s.b.mu.Lock()
	_, open := s.b.pages[s.p]
	delete(s.b.pages, s.p)
	s.b.mu.Unlock()
	if open {
		close(s.p.gone)
	}
}

type themeReport struct {
	Type       string `json:"type"`
	Known      bool   `json:"known"`
	Appearance string `json:"appearance"`
	ID         string `json:"id"`
	Name       string `json:"name"`
}

func validThemeID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// Inbound takes the page's presence reports and 「我先走了」 (FT23-01,
// {type:"leave"}); receipts still come by POST. Both arrive on the same
// subscription, so the page's order holds.
func (s pageSub) Inbound(data json.RawMessage) {
	var m themeReport
	if json.Unmarshal(data, &m) != nil {
		return
	}
	// A leave clears the page's presence, so a page the user just left is
	// not ranked first for the next event (BG3-02).
	s.b.mu.Lock()
	switch m.Type {
	case "present":
		s.p.present = s.b.now()
	case "leave":
		s.p.present = time.Time{}
	case "theme":
		name := strings.TrimSpace(m.Name)
		if !m.Known || (m.Appearance != "dark" && m.Appearance != "light") || !validThemeID(m.ID) || name == "" || len(name) > 160 {
			s.p.theme = nil
		} else {
			s.p.theme = &ThemeStatus{Appearance: m.Appearance, ID: m.ID, Name: name, UpdatedAt: s.b.now().UTC()}
		}
	}
	s.b.mu.Unlock()
	switch {
	case m.Type == "present" && s.b.OnPresent != nil:
		s.b.OnPresent()
	case m.Type == "leave" && s.b.OnLeave != nil:
		s.b.OnLeave()
	}
}

// ack takes the page's receipt {id, ok, error?, result?}.
func (b *Bus) ack(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAck+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "读取请求失败")
		return
	}
	if len(body) > maxAck {
		writeError(w, http.StatusRequestEntityTooLarge, "回执太大")
		return
	}
	var a Ack
	if err := json.Unmarshal(body, &a); err != nil || a.ID == "" {
		writeError(w, http.StatusBadRequest, "回执必须是 {id, ok, error?, result?}")
		return
	}
	if !b.acceptAck(a) {
		writeError(w, http.StatusNotFound, "没有等待这个回执的操作（可能已超时）")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (b *Bus) acceptAck(a Ack) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.pending[a.ID]
	if !ok {
		return false
	}
	// Close, cancellation or timeout can precede the sender's cleanup.
	if p.editor != nil {
		if _, open := b.pages[p.editor]; !open || p.ctx.Err() != nil || !time.Now().Before(p.deadline) {
			return false
		}
	}
	delete(b.pending, a.ID) // the first receipt wins
	p.reply <- a            // buffered: publish before Close can signal a disconnect
	return true
}
