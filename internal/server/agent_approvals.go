package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/redact"
	"loom/internal/statefile"
)

const (
	approvalPending  = "pending"
	approvalApproved = "approved"
	approvalRejected = "rejected"
	approvalExecuted = "executed"
	approvalFailed   = "failed"
	approvalExpired  = "expired"

	approvalTTL = 30 * time.Minute
)

type approvalDetailsCache struct {
	ready bool      // when true, val is immutable and safe to read without once
	once  sync.Once // synchronizes lazy one-time computation when ready == false
	val   string
}

// agentApproval is both the pending request and its audit trail. Body is kept
// private in the state file; API views never return the request body.
type agentApproval struct {
	ID       string                `json:"id"`
	Run      string                `json:"run"`
	Terminal string                `json:"terminal,omitempty"`
	Origin   terminalAgentIdentity `json:"origin,omitzero"`
	// statefile:discard-safe agent-approvals: 旧版丢弃 creator 仅少显示创建任务，不改变审批决定、调用方身份、权限或终端清理。
	Creator       *ptyd.TerminalCreator `json:"creator,omitempty"`
	FeedbackError string                `json:"feedbackError,omitempty"`
	Workspace     string                `json:"workspace"`
	Method        string                `json:"method"`
	Path          string                `json:"path"`
	Pattern       string                `json:"pattern"`
	Capability    argocli.Capability    `json:"capability"`
	Summary       string                `json:"summary"`
	Status        string                `json:"status"`
	Body          json.RawMessage       `json:"body,omitempty"`
	IfMatch       string                `json:"ifMatch,omitempty"`
	CreatedAt     time.Time             `json:"createdAt"`
	// statefile:discard-safe agent-approvals: 旧版丢弃 expiresAt 后，新版读取时按 createdAt+approvalTTL 自动补算过期时间，不影响已有审批审计或安全边界。
	ExpiresAt    time.Time       `json:"expiresAt,omitzero"`
	DecidedAt    time.Time       `json:"decidedAt,omitzero"`
	FinishedAt   time.Time       `json:"finishedAt,omitzero"`
	HTTPStatus   int             `json:"httpStatus,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Error        string          `json:"error,omitempty"`
	detailsCache *approvalDetailsCache
}

func (a agentApproval) cachedDetails() string {
	if c := a.detailsCache; c != nil {
		if c.ready {
			return c.val
		}
		c.once.Do(func() {
			c.val = approvalDetails(a)
		})
		return c.val
	}
	return approvalDetails(a)
}

type agentApprovalView struct {
	ID            string             `json:"id"`
	Run           string             `json:"run"`
	Terminal      string             `json:"terminal,omitempty"`
	Workspace     string             `json:"workspace"`
	Method        string             `json:"method"`
	Path          string             `json:"path"`
	Pattern       string             `json:"pattern"`
	Capability    argocli.Capability `json:"capability"`
	Summary       string             `json:"summary"`
	Details       string             `json:"details"`
	Status        string             `json:"status"`
	CreatedAt     time.Time          `json:"createdAt"`
	ExpiresAt     time.Time          `json:"expiresAt,omitzero"`
	DecidedAt     time.Time          `json:"decidedAt,omitzero"`
	FinishedAt    time.Time          `json:"finishedAt,omitzero"`
	HTTPStatus    int                `json:"httpStatus,omitempty"`
	Result        json.RawMessage    `json:"result,omitempty"`
	Error         string             `json:"error,omitempty"`
	FeedbackError string             `json:"feedbackError,omitempty"`
}

func (a agentApproval) effectiveExpiresAt() time.Time {
	if !a.ExpiresAt.IsZero() {
		return a.ExpiresAt
	}
	if !a.CreatedAt.IsZero() {
		return a.CreatedAt.Add(approvalTTL)
	}
	return time.Time{}
}

func approvalView(a agentApproval) agentApprovalView {
	return agentApprovalView{ID: a.ID, Run: a.Run, Terminal: a.Terminal, Workspace: a.Workspace, Method: a.Method, Path: a.Path, Pattern: a.Pattern, Capability: a.Capability, Summary: a.Summary, Details: a.cachedDetails(), Status: a.Status, CreatedAt: a.CreatedAt, ExpiresAt: a.effectiveExpiresAt(), DecidedAt: a.DecidedAt, FinishedAt: a.FinishedAt, HTTPStatus: a.HTTPStatus, Result: a.Result, Error: a.Error, FeedbackError: a.FeedbackError}
}

const approvalDetailsLimit = 1200

// approvalDetails is the user-facing, redacted form of the exact stored
// request. It works for every route: only the separate friendly Summary is
// route-specific. Mask before clipping so a shortened credential cannot slip
// through the redaction rules.
func approvalDetails(a agentApproval) string {
	u, err := url.Parse(a.Path)
	if err != nil || u == nil {
		return model.Clip(redact.Text(a.Method+" "+a.Path), approvalDetailsLimit)
	}
	var out strings.Builder
	out.WriteString(a.Method)
	out.WriteByte(' ')
	out.WriteString(u.Path)
	if u.RawQuery != "" {
		q := u.Query()
		for key, values := range q {
			for i, value := range values {
				values[i] = model.Clip(redact.Text(value), 160)
			}
			if len(values) > 4 {
				values = append(values[:4], "…")
			}
			q[key] = values
		}
		out.WriteString("\nquery: ")
		out.WriteString(q.Encode())
	}
	if len(bytes.TrimSpace(a.Body)) != 0 {
		out.WriteString("\nbody: ")
		out.Write(boundedApprovalBody(a.Body))
	}
	return model.Clip(redact.Text(out.String()), approvalDetailsLimit)
}

// boundedApprovalBody preserves top-level fields while bounding every string,
// array and nested object. A long prompt or command cannot push the other
// parameters out of the user's view.
func boundedApprovalBody(body []byte) []byte {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return body
	}
	out, err := json.MarshalIndent(boundedApprovalValue(value, 0), "", "  ")
	if err != nil {
		return body
	}
	return out
}

func boundedApprovalValue(value any, depth int) any {
	switch value := value.(type) {
	case string:
		return model.Clip(redact.Text(value), 160)
	case map[string]any:
		if depth >= 4 {
			return model.Clip(redact.Text(fmt.Sprint(value)), 160)
		}
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		out := map[string]any{}
		for i, key := range keys {
			if i == 32 {
				out["…"] = fmt.Sprintf("另有 %d 个字段", len(keys)-i)
				break
			}
			out[key] = boundedApprovalValue(value[key], depth+1)
		}
		return out
	case []any:
		out := make([]any, 0, min(len(value), 16)+1)
		for i, item := range value {
			if i == 16 {
				out = append(out, fmt.Sprintf("另有 %d 项", len(value)-i))
				break
			}
			out = append(out, boundedApprovalValue(item, depth+1))
		}
		return out
	default:
		return value
	}
}

type approvalFile struct {
	Version int              `json:"version"`
	Items   []*agentApproval `json:"items"`
}

var approvalState = statefile.Register(statefile.Kind{
	Text: statefile.UserText, Name: "agent-approvals", Class: "agent-approvals", Label: "Agent 操作审批与审计",
	Root: statefile.StateRoot, Glob: "agent-approvals.json", Current: 2,
	Steps: []statefile.Step{{From: 1, Up: upgradeAgentApprovals}},
})

func upgradeAgentApprovals(b []byte) ([]byte, error) {
	var f approvalFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	for _, item := range f.Items {
		if item != nil {
			item.FeedbackError = "旧版审批缺少原 Agent 会话身份，结果不自动回传；审批审计保留"
		}
	}
	return json.Marshal(f)
}

type agentApprovals struct {
	server *Server
	path   string
	now    func() time.Time

	mu           sync.RWMutex
	items        []*agentApproval
	byID         map[string]*agentApproval
	pendingItems []*agentApproval
	subs         map[*approvalSubscription]bool
	loadErr      error
	untext       func()
}

func openAgentApprovals(server *Server) (*agentApprovals, error) {
	path, err := paths.State("agent-approvals.json")
	if err != nil {
		return nil, err
	}
	a := &agentApprovals{server: server, path: path, now: time.Now, subs: map[*approvalSubscription]bool{}}
	a.mu.Lock()
	err = a.reloadLocked()
	a.mu.Unlock()
	var ro *statefile.ReadOnlyError
	if err != nil && !errors.As(err, &ro) {
		return nil, err
	}
	if err == nil {
		a.reapExpired(a.reapContext())
	}
	a.untext = statefile.OnTextRewritten(a.reload)
	return a, nil
}

func (a *agentApprovals) currentTime() time.Time {
	if a != nil && a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *agentApprovals) reapContext() context.Context {
	if a != nil && a.server != nil {
		return a.server.launchContext()
	}
	return context.Background()
}

func (a *agentApprovals) reload() {
	a.mu.Lock()
	err := a.reloadLocked()
	a.mu.Unlock()
	if err == nil {
		a.reapExpired(a.reapContext())
	}
}

func (a *agentApprovals) rebuildIndexesLocked() {
	if len(a.items) == 0 {
		a.byID = nil
		a.pendingItems = nil
		return
	}
	a.byID = make(map[string]*agentApproval, len(a.items))
	var pending []*agentApproval
	for _, item := range a.items {
		if item == nil {
			continue
		}
		if item.detailsCache == nil {
			if item.Status == approvalPending {
				item.detailsCache = &approvalDetailsCache{ready: true, val: approvalDetails(*item)}
			} else {
				item.detailsCache = &approvalDetailsCache{}
			}
		}
		if _, exists := a.byID[item.ID]; !exists {
			a.byID[item.ID] = item
		}
		if item.Status == approvalPending {
			pending = append(pending, item)
		}
	}
	a.pendingItems = pending
}

func (a *agentApprovals) removePendingLocked(target *agentApproval) {
	for i, item := range a.pendingItems {
		if item == target {
			copy(a.pendingItems[i:], a.pendingItems[i+1:])
			a.pendingItems[len(a.pendingItems)-1] = nil
			a.pendingItems = a.pendingItems[:len(a.pendingItems)-1]
			return
		}
	}
}

func (a *agentApprovals) reloadLocked() error {
	doc, err := approvalState.Load(a.path)
	var items []*agentApproval
	if err == nil && doc.ReadOnly {
		err = &statefile.ReadOnlyError{Kind: approvalState, Path: a.path, Version: doc.From}
	}
	if err == nil && doc.Data != nil {
		var f approvalFile
		if uerr := json.Unmarshal(doc.Data, &f); uerr != nil {
			if _, qerr := approvalState.Reject(a.path, doc, uerr); qerr != nil {
				err = qerr
			}
		} else {
			items = f.Items
		}
	}
	a.loadErr = err
	a.items = items
	a.rebuildIndexesLocked()
	return err
}

func (a *agentApprovals) close() {
	if a.untext != nil {
		a.untext()
	}
}

func newApprovalID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (a *agentApprovals) saveLocked() error {
	if a.loadErr != nil {
		return a.loadErr
	}
	return approvalState.Write(a.path, approvalFile{Version: approvalState.Current, Items: a.items})
}

func (a *agentApprovals) create(ctx context.Context, p argocli.Request, route argocli.Route, caller cliCaller) (agentApproval, error) {
	var origin terminalAgentIdentity
	feedbackError := ""
	var bindErr error
	if caller.Run != "" {
		origin, bindErr = a.server.captureManagedOrigin(caller.Run)
	} else {
		origin, bindErr = a.server.captureTerminalOrigin(caller.Terminal, caller.Peer)
	}
	if bindErr != nil {
		// Approval of the operation does not require a deliverable reply.
		feedbackError = "无法确认原会话，结果不自动回传：" + bindErr.Error()
	}
	id, err := newApprovalID()
	if err != nil {
		return agentApproval{}, err
	}
	body := append(json.RawMessage(nil), p.Body...)
	summary := a.server.approvalSummary(p, route)
	details := approvalDetails(agentApproval{Method: p.Method, Path: p.Path, Body: body})
	a.mu.Lock()
	defer a.mu.Unlock()
	createdAt := a.currentTime().UTC()
	item := &agentApproval{ID: id, Run: caller.Run, Terminal: caller.Terminal, Origin: origin, Creator: caller.Creator, FeedbackError: feedbackError, Workspace: caller.Workspace, Method: p.Method, Path: p.Path, Pattern: route.Pattern, Capability: route.Capability, Summary: summary, Status: approvalPending, Body: body, IfMatch: p.IfMatch, CreatedAt: createdAt, ExpiresAt: createdAt.Add(approvalTTL), detailsCache: &approvalDetailsCache{ready: true, val: details}}
	if err := ctx.Err(); err != nil {
		return agentApproval{}, err
	}
	a.items = append(a.items, item)
	if err := a.saveLocked(); err != nil {
		a.items = a.items[:len(a.items)-1]
		return agentApproval{}, err
	}
	if a.byID == nil {
		a.byID = make(map[string]*agentApproval)
	}
	if _, exists := a.byID[item.ID]; !exists {
		a.byID[item.ID] = item
	}
	a.pendingItems = append(a.pendingItems, item)
	out := *item
	a.publishLocked(out)
	return out, nil
}

func (s *Server) approvalSummary(p argocli.Request, route argocli.Route) string {
	switch route.Pattern {
	case "POST /api/terminals":
		var body terminalRequest
		_ = json.Unmarshal(p.Body, &body)
		if body.SplitDirection != "" {
			return "拆分并新建终端：" + model.OneLine(body.SourceTerminal) + " → " + model.OneLine(body.SplitDirection)
		}
		return "打开可见终端标签：" + model.Clip(model.OneLine(firstText(body.Title, body.CWD)), 160)
	case "POST /api/skills/install":
		var body struct {
			Review  string
			Reviews []string
		}
		_ = json.Unmarshal(p.Body, &body)
		if len(body.Reviews) != 0 {
			roots := []string{}
			if store, err := skillStore(); err == nil {
				for _, id := range body.Reviews {
					if review, err := store.ReadReview(id); err == nil {
						roots = append(roots, review.Target.Root)
					}
				}
			}
			return fmt.Sprintf("批量安装技能「argo-cli」到 %d 个 CLI 技能目录：%s", len(body.Reviews), model.Clip(strings.Join(roots, "、"), 500))
		}
		if store, err := skillStore(); err == nil {
			if review, err := store.ReadReview(body.Review); err == nil {
				action := "安装"
				if review.Action == "rollback" {
					action = "回滚"
				}
				return fmt.Sprintf("%s技能「%s」到 %s", action, review.Package.Name, review.Target.Root)
			}
		}
		return "安装或回滚技能（预览 " + body.Review + "）"
	case "POST /api/skills/uninstall":
		var req skillUninstallRequest
		_ = json.Unmarshal(p.Body, &req)
		target, _, _, err := s.skillTarget(req.Target)
		if err == nil {
			return fmt.Sprintf("卸载技能「%s」：删除 %s、该技能的版本备份和未应用预览", req.Name, filepath.Join(target.Root, req.Name))
		}
		return "卸载技能「" + req.Name + "」及其版本备份和未应用预览"
	case "POST /api/skills/rollback":
		return "准备技能回滚预览：" + p.Path
	case "PUT /api/worktree-setup":
		var body struct {
			Repo            string   `json:"repo"`
			SharedConfirmed []string `json:"sharedConfirmed"`
		}
		_ = json.Unmarshal(p.Body, &body)
		if len(body.SharedConfirmed) != 0 {
			return "确认工作树 " + body.Repo + " 的共享路径：" + model.Clip(strings.Join(body.SharedConfirmed, "、"), 500)
		}
		return "修改工作树初始化路径复制/共享配置：" + body.Repo
	case "POST /api/doctor/cli-env/fix":
		var body struct {
			File string `json:"file"`
		}
		_ = json.Unmarshal(p.Body, &body)
		// The check fixes the user's Claude settings.json or Codex config.toml.
		key, backup := "env.PATH", "settings.json.bak"
		if filepath.Base(body.File) == "config.toml" {
			key, backup = "shell_environment_policy.set.PATH", "config.toml.bak"
		}
		return "修改 " + body.File + " 的 " + key + "：把其中的 $PATH 等写法换成登录 shell 的实际值（只改这一个键，先备份为 " + backup + "）"

	case "POST /api/runtime/herdr-core/update":
		var body struct {
			Version string `json:"version"`
			Force   bool   `json:"force"`
		}
		_ = json.Unmarshal(p.Body, &body)
		target := strings.TrimSpace(body.Version)
		if target == "" {
			target = "最新版本"
		}
		if body.Force {
			return "强制更新并热重启终端运行时 herdr-core 至 " + model.Clip(model.OneLine(target), 64)
		}
		return "更新并热重启终端运行时 herdr-core 至 " + model.Clip(model.OneLine(target), 64)
	case "POST /api/agents/ping":
		var body struct {
			CLI string `json:"cli"`
		}
		_ = json.Unmarshal(p.Body, &body)
		return "测试 CLI「" + model.Clip(model.OneLine(body.CLI), 80) + "」能否联通：向它的模型发一条 pong 请求，会消耗一次额度"
	case "POST /api/sessions/{id}/resume":
		var body sessionAction
		_ = json.Unmarshal(p.Body, &body)
		sid := ""
		if u, err := url.Parse(p.Path); err == nil && u != nil {
			sid = strings.TrimSuffix(strings.TrimPrefix(u.Path, "/api/sessions/"), "/resume")
		}
		if sid == "" {
			sid = p.Path
		}
		summary := "跨工作区恢复会话到新标签：" + model.Clip(model.OneLine(sid), 120)
		if body.WS != "" {
			summary += "（目标工作区 " + model.Clip(model.OneLine(body.WS), 80) + "）"
		}
		return summary
	case "DELETE /api/sessions/{id}":
		return "删除本地会话 " + strings.TrimPrefix(p.Path, "/api/sessions/") + "（确认后移入 Argo 回收站，保留 7 天）"
	case "POST /api/sessions/cleanup-plans/{plan}/execute":
		var body struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(p.Body, &body)
		return fmt.Sprintf("批量清理 %d 个历史会话（确认后移入 Argo 回收站，保留 7 天）", len(body.Items))
	default:
		return p.Method + " " + p.Path
	}
}

func (a *agentApprovals) itemExpired(ctx context.Context, item agentApproval, now time.Time) bool {
	if exp := item.effectiveExpiresAt(); !exp.IsZero() && !now.Before(exp) {
		return true
	}
	if a.server == nil || !item.Origin.Valid() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	if !a.server.approvalOriginCurrent(ctx, item) {
		return ctx.Err() == nil
	}
	return false
}

func (a *agentApprovals) markExpiredLocked(targets []*agentApproval, now time.Time, reason string) []agentApproval {
	if reason == "" {
		reason = "审批已过期"
	}
	var changed []*agentApproval
	var before []agentApproval
	for _, item := range targets {
		if item == nil || item.Status != approvalPending {
			continue
		}
		before = append(before, *item)
		changed = append(changed, item)
		item.Status = approvalExpired
		item.FinishedAt = now
		if item.Error == "" {
			item.Error = reason
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if a.loadErr == nil && a.path != "" {
		if err := a.saveLocked(); err != nil {
			for i, item := range changed {
				*item = before[i]
			}
			log.Printf("approvals: save expired: %v", err)
			return nil
		}
	}
	transitioned := make([]agentApproval, len(changed))
	for i, item := range changed {
		a.removePendingLocked(item)
		transitioned[i] = *item
		a.publishLocked(transitioned[i])
	}
	return transitioned
}

// reapExpired checks every pending approval against its TTL and originating
// session/terminal liveness outside a.mu, then transitions expired items under
// the write lock so stale prompts never reappear across restarts or reopens.
func (a *agentApprovals) reapExpired(ctx context.Context) int {
	if a == nil {
		return 0
	}
	a.mu.RLock()
	if len(a.pendingItems) == 0 {
		a.mu.RUnlock()
		return 0
	}
	candidates := make([]agentApproval, 0, len(a.pendingItems))
	for _, item := range a.pendingItems {
		if item != nil && item.Status == approvalPending {
			candidates = append(candidates, *item)
		}
	}
	a.mu.RUnlock()
	if len(candidates) == 0 {
		return 0
	}
	now := a.currentTime().UTC()
	var expiredIDs []string
	for _, item := range candidates {
		if a.itemExpired(ctx, item, now) {
			expiredIDs = append(expiredIDs, item.ID)
		}
	}
	if len(expiredIDs) == 0 {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	targets := make([]*agentApproval, 0, len(expiredIDs))
	for _, id := range expiredIDs {
		if item := a.byID[id]; item != nil && item.Status == approvalPending {
			targets = append(targets, item)
		}
	}
	return len(a.markExpiredLocked(targets, now, "审批已过期"))
}

func (a *agentApprovals) reapExpiredID(ctx context.Context, id string) {
	if a == nil || id == "" {
		return
	}
	a.mu.RLock()
	item := a.byID[id]
	if item == nil || item.Status != approvalPending {
		a.mu.RUnlock()
		return
	}
	cand := *item
	a.mu.RUnlock()
	now := a.currentTime().UTC()
	if !a.itemExpired(ctx, cand, now) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if current := a.byID[id]; current != nil && current.Status == approvalPending {
		a.markExpiredLocked([]*agentApproval{current}, now, "审批已过期")
	}
}

// expireForTerminal immediately expires pending approvals owned by a closed or
// ended Agent run or terminal and notifies all open subscribers.
func (a *agentApprovals) expireForTerminal(run, terminalID, reason string) int {
	if a == nil || (run == "" && terminalID == "") {
		return 0
	}
	if reason == "" {
		reason = "审批已过期"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.pendingItems) == 0 {
		return 0
	}
	var targets []*agentApproval
	for _, item := range a.pendingItems {
		if item == nil || item.Status != approvalPending {
			continue
		}
		if (run != "" && item.Run == run) || (terminalID != "" && item.Terminal == terminalID) {
			targets = append(targets, item)
		}
	}
	if len(targets) == 0 {
		return 0
	}
	return len(a.markExpiredLocked(targets, a.currentTime().UTC(), reason))
}

func (a *agentApprovals) get(id string) (agentApproval, error) {
	a.reapExpiredID(a.reapContext(), id)
	a.mu.RLock()
	defer a.mu.RUnlock()
	item := a.byID[id]
	if item == nil {
		return agentApproval{}, os.ErrNotExist
	}
	return *item, nil
}

func (a *agentApprovals) pending() []agentApprovalView {
	a.reapExpired(a.reapContext())
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]agentApprovalView, 0, len(a.pendingItems))
	for _, item := range a.pendingItems {
		out = append(out, approvalView(*item))
	}
	return out
}

// inWindow returns every approval (pending and decided) created inside the
// half-open window [from, to). The approval store is an on-disk audit trail,
// so this is an on-demand read of existing records, not new collection. It
// powers the cross-Agent activity timeline (feat/activity-timeline).
func (a *agentApprovals) inWindow(from, to time.Time) []agentApprovalView {
	a.reapExpired(a.reapContext())
	a.mu.RLock()
	var matched []agentApproval
	for _, item := range a.items {
		if item == nil {
			continue
		}
		if !from.IsZero() && item.CreatedAt.Before(from) {
			continue
		}
		if !to.IsZero() && !item.CreatedAt.Before(to) {
			continue
		}
		matched = append(matched, *item)
	}
	a.mu.RUnlock()
	if len(matched) == 0 {
		return []agentApprovalView{}
	}
	out := make([]agentApprovalView, len(matched))
	for i, item := range matched {
		out[i] = approvalView(item)
	}
	return out
}

func (a *agentApprovals) decide(id string, approve bool) (agentApproval, error) {
	a.reapExpiredID(a.reapContext(), id)
	a.mu.Lock()
	item := a.byID[id]
	if item == nil {
		a.mu.Unlock()
		return agentApproval{}, os.ErrNotExist
	}
	now := a.currentTime().UTC()
	if item.Status == approvalPending {
		if exp := item.effectiveExpiresAt(); !exp.IsZero() && !now.Before(exp) {
			a.markExpiredLocked([]*agentApproval{item}, now, "审批已过期")
			a.mu.Unlock()
			return agentApproval{}, invalid("审批 %s 已过期", id)
		}
	}
	if item.Status == approvalExpired {
		a.mu.Unlock()
		return agentApproval{}, invalid("审批 %s 已过期", id)
	}
	if item.Status != approvalPending {
		status := item.Status
		a.mu.Unlock()
		return agentApproval{}, invalid("审批 %s 已是 %s 状态", id, status)
	}
	before := *item
	item.DecidedAt = now
	if approve {
		item.Status = approvalApproved
	} else {
		item.Status = approvalRejected
		item.FinishedAt = item.DecidedAt
		item.Error = "用户已拒绝"
	}
	if err := a.saveLocked(); err != nil {
		*item = before
		a.mu.Unlock()
		return agentApproval{}, err
	}
	a.removePendingLocked(item)
	out := *item
	a.publishLocked(out)
	a.mu.Unlock()
	a.server.approvalFeedback(out)
	return out, nil
}

func (a *agentApprovals) finish(item agentApproval, response argocli.Response, executeErr error) (agentApproval, error) {
	a.mu.Lock()
	stored := a.byID[item.ID]
	if stored == nil {
		a.mu.Unlock()
		return agentApproval{}, os.ErrNotExist
	}
	before := *stored
	stored.FinishedAt = a.currentTime().UTC()
	stored.HTTPStatus = response.Status
	stored.Result = append(json.RawMessage(nil), response.Body...)
	stored.Status = approvalExecuted
	if executeErr != nil || response.Status < 200 || response.Status >= 300 {
		stored.Status = approvalFailed
	}
	if executeErr != nil {
		stored.Error = executeErr.Error()
	} else if stored.Status == approvalFailed {
		stored.Error = "操作执行失败（HTTP " + fmt.Sprint(response.Status) + "）"
	}
	if err := a.saveLocked(); err != nil {
		*stored = before
		a.mu.Unlock()
		return agentApproval{}, fmt.Errorf("操作已执行，保存审批结果失败：%w", err)
	}
	if before.Status == approvalPending && stored.Status != approvalPending {
		a.removePendingLocked(stored)
	}
	out := *stored
	a.publishLocked(out)
	a.mu.Unlock()
	a.server.approvalFeedback(out)
	return out, nil
}

// stopFeedback keeps the disposition in the same audit as the decision. Queued
// feedback calls it too: the binding can change long after the user decided.
func (a *agentApprovals) stopFeedback(id string, reason error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	it := a.byID[id]
	if it == nil || it.FeedbackError != "" {
		return
	}
	before := *it
	it.FeedbackError = "结果不自动回传：" + reason.Error()
	if err := a.saveLocked(); err != nil {
		*it = before
		log.Printf("approval %s: save feedback disposition: %v", id, err)
		return
	}
	a.publishLocked(*it)
}

// approvalFeedback uses only the server-generated summary and a fixed status.
// Body, Result and raw errors never become instructions to the requesting Agent.
func (s *Server) approvalFeedback(item agentApproval) {
	word := map[string]string{approvalApproved: "已批准", approvalRejected: "已拒绝", approvalExecuted: "已执行", approvalFailed: "执行失败"}[item.Status]
	if word == "" {
		return
	}
	if !item.Origin.Valid() || item.FeedbackError != "" || !s.approvalOriginCurrent(s.launchContext(), item) {
		if item.FeedbackError == "" {
			s.approvals.stopFeedback(item.ID, errWakeOrigin)
		}
		log.Printf("approval %s feedback discarded: originating session unavailable (%s); approval audit retained", item.ID, item.FeedbackError)
		return
	}
	summary := model.Clip(strings.Join(strings.Fields(redact.Text(item.Summary)), " "), 200)
	text := "审批 " + item.ID + " " + word + "：" + summary
	if _, err := s.deliverOrigin(item.Run, item.Terminal, item.Origin, text, "approval", time.Time{}, &QueueOrigin{Kind: "approval", Ref: item.ID}); err != nil {
		s.approvals.stopFeedback(item.ID, err)
	}
}

func (s *Server) listAgentApprovals(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"items": s.approvals.pending()})
}

// Polling must follow the same conversation as automatic feedback. Approvals
// created without a native binding still offer the originating caller a poll.
func (s *Server) canReadApproval(ctx context.Context, c cliCaller, item agentApproval) bool {
	if !c.Agent {
		return c.Run == "" && c.Terminal == "" && c.Task == "" // user audit
	}
	if c.Workspace != item.Workspace || c.Run != item.Run {
		return false
	}
	if item.Run == "" && (c.Terminal == "" || c.Terminal != item.Terminal) {
		return false
	}
	if !item.Origin.Valid() {
		return true
	}
	if item.Run == "" && c.Peer != 0 && !processAncestors(c.Peer)[item.Origin.PID] {
		return false
	}
	return s.approvalOriginCurrent(ctx, item)
}

func (s *Server) approvalOriginCurrent(ctx context.Context, item agentApproval) bool {
	if item.Run != "" {
		m, err := store.ManifestReadOnly(item.Run)
		if err != nil || m.WorkspaceID != item.Workspace {
			return false
		}
		origin, _, err := inputBinding(m)
		if err != nil || !item.Origin.Matches(origin) {
			return false
		}
		if rt, err := store.ReadLaunchRuntime(m); err == nil && rt.Exited != nil {
			return false
		}
		if s.PTY != nil {
			if item.Terminal != "" {
				info, err := s.PTY.GetContext(ctx, item.Terminal)
				if ptyd.NotFound(err) {
					return false
				}
				if err == nil {
					meta := agentOf(info)
					if !info.Alive || meta == nil || !meta.matchesLaunch(item.Workspace, m) {
						return false
					}
				}
			} else if list, err := s.PTY.ListContext(ctx); err == nil {
				alive := false
				for _, info := range list {
					if info.Alive && agentOf(info).matchesLaunch(item.Workspace, m) {
						alive = true
						break
					}
				}
				if !alive {
					return false
				}
			}
		}
		return true
	}
	if s.PTY == nil {
		return false
	}
	info, err := s.PTY.GetContext(ctx, item.Terminal)
	if ptyd.NotFound(err) {
		return false
	}
	if err != nil {
		// A transient ptyd probe error is not evidence that the originating
		// terminal is gone; keep the approval pending for a later probe.
		return true
	}
	if !info.Alive {
		return false
	}
	if ctx.Err() != nil {
		return true
	}
	info = s.resolveExternalTerminalReadOnly(info, item.Workspace)
	if info.WS != item.Workspace {
		return false
	}
	if _, err = s.manualInputSession(ctx, info, item.Origin); err != nil {
		return ctx.Err() != nil
	}
	return true
}

func (s *Server) readAgentApproval(w http.ResponseWriter, r *http.Request) {
	item, err := s.approvals.get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if !s.canReadApproval(r.Context(), cliCallerFrom(r.Context()), item) {
		writeError(w, http.StatusForbidden, errors.New("只能查询自己提交的审批"))
		return
	}
	writeJSON(w, http.StatusOK, approvalView(item))
}

func (s *Server) rejectAgentApproval(w http.ResponseWriter, r *http.Request) {
	if !auth.BrowserSession(r) {
		writeError(w, http.StatusForbidden, errors.New("只有网页里的用户可以拒绝 Agent 请求"))
		return
	}
	item, err := s.approvals.decide(r.PathValue("id"), false)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, approvalView(item))
}

func (s *Server) approveAgentApproval(w http.ResponseWriter, r *http.Request) {
	if !auth.BrowserSession(r) {
		writeError(w, http.StatusForbidden, errors.New("只有网页里的用户可以批准 Agent 请求"))
		return
	}
	item, err := s.approvals.decide(r.PathValue("id"), true)
	if err != nil {
		fail(w, err)
		return
	}
	response, executeErr := s.executeApproval(r.Context(), item)
	item, finishErr := s.approvals.finish(item, response, executeErr)
	if finishErr != nil {
		fail(w, finishErr)
		return
	}
	// The approved operation's non-2xx result is data for both the page and the
	// polling Agent; the approval transition itself succeeded and is audited.
	writeJSON(w, http.StatusOK, approvalView(item))
}

func (s *Server) executeApproval(ctx context.Context, item agentApproval) (argocli.Response, error) {
	request := argocli.Request{Method: item.Method, Path: item.Path, Body: item.Body, IfMatch: item.IfMatch}
	r, handler, route, err := s.prepareCLIRequest(ctx, s.apiMux, request)
	if err != nil {
		return argocli.Response{}, err
	}
	if route.Pattern != item.Pattern || route.Capability != item.Capability {
		return argocli.Response{}, errors.New("审批对应的路由能力已变化，拒绝执行")
	}
	caller := cliCaller{Run: item.Run, Terminal: item.Terminal, Workspace: item.Workspace, Agent: true, Approved: true, Creator: item.Creator}
	return s.dispatchCLIRequest(r, request, handler, route, caller)
}

type approvalSubscription struct {
	owner *agentApprovals
	sink  events.Sink
}

func (s *approvalSubscription) Close() {
	s.owner.mu.Lock()
	delete(s.owner.subs, s)
	s.owner.mu.Unlock()
}
func (s *approvalSubscription) Inbound(json.RawMessage) {}

type approvalFeed struct{ owner *agentApprovals }

func (f approvalFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	f.owner.reapExpired(f.owner.reapContext())
	sub := &approvalSubscription{owner: f.owner, sink: sink}
	f.owner.mu.Lock()
	f.owner.subs[sub] = true
	for _, item := range f.owner.pendingItems {
		b, _ := json.Marshal(approvalView(*item))
		sink.Send(b)
	}
	f.owner.mu.Unlock()
	return sub, nil
}

func (a *agentApprovals) publishLocked(item agentApproval) {
	if len(a.subs) == 0 {
		return
	}
	b, _ := json.Marshal(approvalView(item))
	for sub := range a.subs {
		sub.sink.Send(b)
	}
}
