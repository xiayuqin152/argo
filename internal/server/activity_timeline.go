package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"loom/internal/browser"
	"loom/internal/notify"
	"loom/internal/usagestats"
)

// 跨 Agent 全局活动时间线（feat/activity-timeline）：按需把每个运行中
// Agent 的现有记录与有界浏览器审计拼成一条按时间排列的事件流。
// 会话事件来自 team() 的缓存团队视图（与侧栏列表、agents feed 同源），
// 浏览器和审批事件来自各自的落盘审计；境外通知的外发记录来自
// notify-outbox.json（feat/notify-outbox），同样按需读取，不额外解析
// transcript 或调用 git。
//
// 浏览器审计来自当前 Mac 通道确认的授权与页面操作。防睡眠只存在于 Mac
// 壳内存，没有可按需回看的 loomd 数据源，首版不造采集，缺口在响应
// sources 和报告里写明。Agent 审批卡片本就落盘审计，作为 approval 事件接入。

// activity 事件类型。
const (
	activityMessage  = "message"  // 用户消息（teamView.UserTurns）
	activityTool     = "tool"     // 工具调用（teamView.Process 的 steps 块）
	activityChange   = "change"   // 文件改动（teamView.Changes）
	activityGit      = "git"      // 提交/切分支/重置等（teamView.Checkout）
	activityAsk      = "ask"      // 提问或权限请求（teamView.Asks）
	activityEffect   = "effect"   // 外部/不可逆命令（teamView.Effects）
	activityApproval = "approval" // Agent 审批卡片（agentApprovals 落盘审计记录）
	activityBrowser  = "browser"  // Mac 浏览器通道确认的操作（脱敏落盘审计）
	activityUpstream = "upstream" // 被动上游健康的 hold / recovery / open 转换
	activityNotify   = "notify"   // 通知外发的持久投递记录（notify-outbox.json）
)

var activityTypes = map[string]bool{
	activityMessage: true, activityTool: true, activityChange: true,
	activityGit: true, activityAsk: true, activityEffect: true, activityApproval: true, activityBrowser: true, activityUpstream: true,
	activityNotify: true,
}

const (
	activityDefaultWindow = 2 * time.Hour
	activityMaxWindow     = 31 * 24 * time.Hour
	activityDefaultLimit  = 200
	activityMaxLimit      = 500
	activityClipText      = 200
)

// activityTarget 是一条事件点回 Argo 的位置：一个会话终端，或一个文件。
type activityTarget struct {
	Kind     string `json:"kind"` // "session" | "file" | "history"
	WS       string `json:"ws"`
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	// History targets point at a managed native session without exposing
	// filesystem paths: Source is the opaque session-list token.
	Engine  string `json:"engine,omitempty"`
	Session string `json:"session,omitempty"`
	Source  string `json:"source,omitempty"`
	Offset  *int64 `json:"offset,omitempty"`
}

// activityEvent 是时间线上的一条事件。
type activityEvent struct {
	ID       string         `json:"id"`
	At       time.Time      `json:"at"`
	Type     string         `json:"type"`
	WS       string         `json:"ws"`
	Run      string         `json:"run"`
	Terminal string         `json:"terminal,omitempty"`
	Agent    string         `json:"agent"`
	Text     string         `json:"text"`
	Path     string         `json:"path,omitempty"`
	Kind     string         `json:"kind,omitempty"`
	Failed   bool           `json:"failed,omitempty"`
	Target   activityTarget `json:"target"`
	HostID   string         `json:"hostID,omitempty"`
	Epoch    string         `json:"epoch,omitempty"`
	Tab      string         `json:"tab,omitempty"`
	Origin   string         `json:"origin,omitempty"`

	// msgNativeID is the native prompt id for deduplicating live card
	// messages with history-supplemented messages; never serialized.
	msgNativeID string
}

// activityCursor 是分页的不透明游标：本页最早一条事件的时间与稳定 ID，
// 下一页取严格早于它的事件。
type activityCursor struct {
	At int64  `json:"at"` // UnixNano
	ID string `json:"id"`
}

func encodeActivityCursor(c activityCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeActivityCursor(s string) (activityCursor, bool) {
	if s == "" {
		return activityCursor{}, true
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return activityCursor{}, false
	}
	var c activityCursor
	if err := json.Unmarshal(b, &c); err != nil || c.ID == "" {
		return activityCursor{}, false
	}
	return c, true
}

// activityFilter 是纯函数层的过滤与分页入参，便于单测。
type activityFilter struct {
	From, To  time.Time
	WS        string
	Run       string
	Types     map[string]bool
	Query     string
	Limit     int
	Cursor    activityCursor
	HasCursor bool
	History   bool
}

// clipActivityText 把长文本压成一行摘要，避免一条事件撑爆页面。
func clipActivityText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := 0
	for i := range s {
		if runes == activityClipText {
			return s[:i] + "…"
		}
		runes++
	}
	return s
}

// stableKey 把一条记录的自身稳定字段（时间 + 类型区分要素 + 文本/路径）
// 哈希成短指纹。它不依赖记录在有界窗口里的位置，因此窗口滑动、新事件
// 追加都不会改变同一条记录的 key。同毫秒同内容的多条记录由调用方按
// 指纹分组再加出现序号区分。
func stableKey(parts ...string) string {
	h := sha256.New()
	var sep [1]byte
	for i, part := range parts {
		if i > 0 {
			_, _ = h.Write(sep[:])
		}
		if len(part) > 0 {
			_, _ = h.Write([]byte(part))
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	var hexBuf [16]byte
	hex.Encode(hexBuf[:], sum[:8])
	return string(hexBuf[:])
}

// keySeq 给同一稳定指纹的第 n 次出现（n 从 0 开始）分配后缀。首次出现
// 不带序号，保持 id 简洁；重复出现才带 -1、-2……。计数只在单次收集内按
// 指纹进行，与数组下标解耦，所以窗口前移不影响编号。
func keySeq(seen map[string]int, key string) string {
	n := seen[key]
	seen[key] = n + 1
	if n == 0 {
		return key
	}
	return key + "-" + strconv.Itoa(n)
}

var (
	activityBrowserLabels = map[string]string{
		"grant": "授权", "revoke": "撤销授权", "open": "打开页面", "navigate": "导航",
		"hard_reload":  "硬刷新（忽略缓存）",
		"current_page": "复用当前页", "tab_limit": "标签达上限，复用最久未用页", "same_url": "复用同一页面",
		"use":      "切换标签",
		"takeover": "用户接管", "release": "交还控制", "download_start": "开始下载",
		"download_complete": "下载完成", "download_failed": "下载失败", "download_cancel": "取消下载",
	}
	activityHostedStatusLabels = map[string]string{
		"delivered": "已发送", "pending": "等待发送", "discarded": "已停止发送", "cancelled": "已取消",
	}
	activityNotifyStatuses = map[string]string{
		"pending": "待投递", "sent": "已送达", "failed": "发送失败", "expired": "已过期",
	}
)

func (f activityFilter) wantsType(typ string) bool {
	return len(f.Types) == 0 || f.Types[typ]
}

// inTimeWindow reports whether at could survive filterActivityEvents's [From, To]
// and cursor timestamp checks. Equal-timestamp cursor matches stay included so
// keySeq assigns identical suffixes before ID tie-breaking.
func (f activityFilter) inTimeWindow(at time.Time) bool {
	if at.IsZero() {
		return false
	}
	if !f.From.IsZero() && at.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && at.After(f.To) {
		return false
	}
	if f.HasCursor && at.UnixNano() > f.Cursor.At {
		return false
	}
	return true
}

// collectRunEvents 把一个团队视图里的现有记录展开成时间线事件。
//
// 事件身份（ID）只由记录自身的稳定字段决定，不用记录在有界窗口里的下标：
// 工具步骤/文件改动/副作用的来源都是有界滑动窗口（model.MaxSteps、
// MaxChanges、teamEffectLimit），窗口前移会让数组下标整体平移，按下标
// 编号会导致同一事件两次读取 id 不同、分页合并重复或丢失。这里改用
// 「时间 + 内容」的内容指纹，并对同指纹重复按出现序号去重，序号按指纹
// 分组而非按位置，因此新事件追加、旧事件滑出都不改写留存事件的 id。
func collectRunEvents(v teamView) []activityEvent {
	return collectRunEventsFiltered(v, activityFilter{})
}

func collectRunEventsFiltered(v teamView, f activityFilter) []activityEvent {
	if f.WS != "" && v.WS != f.WS {
		return nil
	}
	if f.Run != "" && v.Run != f.Run {
		return nil
	}
	out := make([]activityEvent, 0, len(v.UserTurns)+len(v.Changes)+len(v.Checkout)+len(v.Asks)+len(v.Effects))
	sessionTarget := activityTarget{Kind: "session", WS: v.WS, Run: v.Run, Terminal: v.Terminal}
	seen := map[string]int{} // 稳定指纹 → 已出现次数，与数组下标解耦
	// eventID 生成 run/type 命名空间下的稳定 id。
	eventID := func(typ string, keyParts ...string) string {
		return v.Run + "/" + typ + "/" + keySeq(seen, stableKey(append([]string{typ}, keyParts...)...))
	}
	push := func(id string, at time.Time, typ, text string) {
		if !f.inTimeWindow(at) {
			return
		}
		out = append(out, activityEvent{
			ID: id, At: at, Type: typ, WS: v.WS, Run: v.Run,
			Terminal: v.Terminal, Agent: v.Title, Text: clipActivityText(text), Target: sessionTarget,
		})
	}
	// 用户消息：优先用原生记录 id（Claude uuid / Codex item id）；缺失时
	// 退回时间+文本指纹，而不是数组下标。
	if f.wantsType(activityMessage) {
		for _, t := range v.UserTurns {
			if (f.History && t.By == "argo") || !f.inTimeWindow(t.At) {
				continue
			}
			id := t.NativeID
			if id == "" {
				id = keySeq(seen, stableKey("message", t.At.UTC().Format(time.RFC3339Nano), t.Text))
			}
			out = append(out, activityEvent{
				ID: v.Run + "/m/" + id, At: t.At, Type: activityMessage, WS: v.WS, Run: v.Run,
				Terminal: v.Terminal, Agent: v.Title, Text: clipActivityText(t.Text), Target: sessionTarget,
				msgNativeID: t.NativeID,
			})
		}
	}
	// 工具调用：Process 的 steps 块保留每个原生动作的时间与成败；消息块
	// 已由 UserTurns 承载，这里只取步骤，避免重复。id 由时间+文本指纹决定。
	if f.wantsType(activityTool) {
		for _, item := range v.Process {
			if item.Type != "steps" {
				continue
			}
			for _, st := range item.Steps {
				if !f.inTimeWindow(st.Time) {
					continue
				}
				id := eventID("t", st.Time.UTC().Format(time.RFC3339Nano), st.Text)
				out = append(out, activityEvent{
					ID: id, At: st.Time, Type: activityTool, WS: v.WS,
					Run: v.Run, Terminal: v.Terminal, Agent: v.Title, Text: clipActivityText(st.Text),
					Failed: st.Failed, Target: sessionTarget,
				})
			}
		}
	}
	// 文件改动：每条带绝对路径，点回直接打开文件。id 由时间+路径+改动类型
	// 指纹决定，同一文件多次编辑因时间不同而各自稳定。
	if f.wantsType(activityChange) {
		for _, c := range v.Changes {
			if c.Path == "" || !f.inTimeWindow(c.At) {
				continue
			}
			id := eventID("c", c.At.UTC().Format(time.RFC3339Nano), c.Path, c.Kind)
			out = append(out, activityEvent{
				ID: id, At: c.At, Type: activityChange, WS: v.WS, Run: v.Run,
				Terminal: v.Terminal, Agent: v.Title, Text: clipActivityText(c.Path), Path: c.Path, Kind: c.Kind,
				Target: activityTarget{Kind: "file", WS: v.WS, Path: c.Path},
			})
		}
	}
	// 提交、切分支、重置等 checkout 通知（review 的 reflog 观察，内存留存）。
	if f.wantsType(activityGit) {
		for _, n := range v.Checkout {
			if !f.inTimeWindow(n.At) {
				continue
			}
			text := n.Repo
			if n.Commit != "" {
				text = strings.TrimSpace(n.Commit + " " + text)
			}
			push(v.Run+"/g/"+n.ID, n.At, activityGit, text)
		}
	}
	// 提问与权限请求。
	if f.wantsType(activityAsk) {
		for _, a := range v.Asks {
			push(v.Run+"/a/"+a.QuestionID, a.At, activityAsk, a.Text)
		}
	}
	// 外部或不可逆命令：id 由时间+文本+类型指纹决定，不随 Effects 窗口滑动改号。
	if f.wantsType(activityEffect) {
		for _, e := range v.Effects {
			if !f.inTimeWindow(e.At) {
				continue
			}
			id := eventID("e", e.At.UTC().Format(time.RFC3339Nano), e.Text, e.Kind)
			out = append(out, activityEvent{
				ID: id, At: e.At, Type: activityEffect, WS: v.WS, Run: v.Run,
				Terminal: v.Terminal, Agent: v.Title, Text: clipActivityText(e.Text), Kind: e.Kind,
				Failed: e.Failed, Target: sessionTarget,
			})
		}
	}
	return out
}

// collectApprovalEvents 把落盘的 Agent 审批审计记录（含待批、批准、拒绝、
// 已执行、失败）展开成时间线事件。审批是跨工作区的全局写/破坏性操作把关，
// 数据本就持久化在 statefile，按需读取即可，不新增采集。
func collectApprovalEvents(approvals []agentApprovalView) []activityEvent {
	out := make([]activityEvent, 0, len(approvals))
	for _, a := range approvals {
		if a.CreatedAt.IsZero() {
			continue
		}
		text := clipActivityText(a.Summary)
		if text == "" {
			text = a.Method + " " + a.Path
		}
		if a.FeedbackError != "" {
			text = clipActivityText(a.FeedbackError + "\n" + text)
		}
		out = append(out, activityEvent{
			ID: "approval/" + a.ID, At: a.CreatedAt, Type: activityApproval, WS: a.Workspace, Run: a.Run,
			Terminal: a.Terminal, Agent: a.Run, Text: text, Kind: a.Status,
			Target: activityTarget{Kind: "session", WS: a.Workspace, Run: a.Run, Terminal: a.Terminal},
		})
	}
	return out
}

func collectBrowserEvents(records []browser.AuditEvent) []activityEvent {
	out := make([]activityEvent, 0, len(records))
	for _, e := range records {
		text := strings.TrimSpace(activityBrowserLabels[e.Action] + " " + e.Tab + " " + e.Origin)
		agent := e.Run
		if agent == "" {
			agent = "浏览器用户"
		}
		out = append(out, activityEvent{
			ID: "browser/" + e.ID, At: e.At, Type: activityBrowser, WS: e.WS, Run: e.Run, Terminal: e.Terminal,
			Agent: agent, Text: text, Kind: e.Action, HostID: e.HostID, Epoch: e.Epoch, Tab: e.Tab, Origin: e.Origin,
			Failed: e.Action == "download_failed",
			Target: activityTarget{Kind: "session", WS: e.WS, Run: e.Run, Terminal: e.Terminal},
		})
	}
	return out
}

// Hosted deliveries reuse their durable terminal-wakes receipts.
func collectHostedDeliveryEvents(items []terminalWake) []activityEvent {
	var out []activityEvent
	for _, it := range items {
		if it.Destination.Kind == "" {
			continue
		}
		at := it.FinishedAt
		if at.IsZero() {
			at = it.CreatedAt
		}
		verb := activityHostedStatusLabels[it.Status]
		host := it.Destination.Host
		if host == "" {
			host = "外部会话"
		}
		text := host + " · " + verb + " · " + it.Text
		if it.Reason != "" {
			text += "；" + it.Reason
		}
		out = append(out, activityEvent{ID: "delivery/" + it.ID, At: at, Type: activityEffect, WS: it.Destination.WS,
			Run: it.Terminal, Terminal: it.Terminal, Agent: host, Text: clipActivityText(notify.Summary(text, activityClipText)), Failed: it.Status == "discarded",
			Target: activityTarget{Kind: "session", WS: it.Destination.WS, Run: it.Terminal, Terminal: it.Terminal}})
	}
	return out
}

// collectNotifyEvents turns the persisted off-machine notification records
// into timeline events. One record is one decision (target + event); its
// At is the decision time and its Kind is the current delivery status.
// The body is not shown: the title already names the workspace and Agent,
// and the history page is where the sent content is inspected.
func collectNotifyEvents(window notify.HistoryWindow) []activityEvent {
	out := make([]activityEvent, 0, len(window.Records))
	for _, r := range window.Records {
		text := "通知外发 · " + r.TargetName + "：" + r.Payload.Title
		if label := activityNotifyStatuses[r.Status]; label != "" && r.Status != "sent" {
			text += "（" + label + "）"
		}
		agent := r.TargetName
		if agent == "" {
			agent = "通知外发"
		}
		out = append(out, activityEvent{
			ID: "notify/" + r.ID, At: r.Created, Type: activityNotify, WS: r.Payload.WS, Run: r.Payload.Run,
			Terminal: r.Payload.Terminal, Agent: agent, Text: clipActivityText(text), Kind: r.Status,
			Failed: r.Status == "failed", HostID: window.HostID,
			Target: activityTarget{Kind: "session", WS: r.Payload.WS, Run: r.Payload.Run, Terminal: r.Payload.Terminal},
		})
	}
	return out
}

// sortActivityEvents 按时间升序归并；同一时间用 ID 定序，保证分页与多次
// 读取的顺序完全确定。
func sortActivityEvents(events []activityEvent) {
	slices.SortFunc(events, func(a, b activityEvent) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// activityEventMatches shares time, query and cursor semantics with the history reader.
func activityEventMatches(ev activityEvent, f activityFilter, q string) bool {
	if !f.From.IsZero() && ev.At.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && ev.At.After(f.To) {
		return false
	}
	if f.WS != "" && ev.WS != f.WS {
		return false
	}
	if f.Run != "" && ev.Run != f.Run {
		return false
	}
	if len(f.Types) > 0 && !f.Types[ev.Type] {
		return false
	}
	if q != "" {
		hay := strings.ToLower(ev.Text + "\n" + ev.Path + "\n" + ev.Agent)
		if !strings.Contains(hay, q) {
			return false
		}
	}
	if f.HasCursor {
		if c := ev.At.UnixNano(); c > f.Cursor.At || c == f.Cursor.At && ev.ID >= f.Cursor.ID {
			return false
		}
	}
	return true
}

// filterActivityEvents 应用工作区/运行/类型/关键字/时间窗与游标条件。
// 关键字匹配摘要、路径与会话标题（小写包含）。
func filterActivityEvents(events []activityEvent, f activityFilter) []activityEvent {
	q := strings.ToLower(strings.TrimSpace(f.Query))
	out := events[:0:0]
	for _, ev := range events {
		if !activityEventMatches(ev, f, q) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// pageActivityEvents 在已升序排序的事件上取最新 limit 条（仍按升序返回），
// 并给出往更早时间翻页的游标。
func pageActivityEvents(events []activityEvent, limit int) (page []activityEvent, nextCursor string) {
	if limit <= 0 {
		limit = activityDefaultLimit
	}
	if len(events) > limit {
		page = events[len(events)-limit:]
		first := page[0]
		nextCursor = encodeActivityCursor(activityCursor{At: first.At.UnixNano(), ID: first.ID})
	} else {
		page = events
	}
	return page, nextCursor
}

func collectUpstreamEvents(records []usagestats.UpstreamGateEvent) []activityEvent {
	out := make([]activityEvent, 0, len(records))
	for _, e := range records {
		out = append(out, activityEvent{
			ID: "upstream/" + stableKey(e.At.UTC().Format(time.RFC3339Nano), e.Mode, e.Kind, e.Text),
			At: e.At, Type: activityUpstream, Agent: "上游健康", Text: clipActivityText(e.Text), Kind: e.Mode,
			Target: activityTarget{Kind: "upstream"},
		})
	}
	return out
}

// activitySources 说明本版每类事件的实际来源与未覆盖范围，前端据此展示
// 数据口径，缺口不靠猜。
func activitySources() map[string]any {
	return map[string]any{
		"message":  "teamView.UserTurns：provider 解析的真实用户提问；只覆盖当前活动卡片和每个 Agent 最近 100 条，已关闭终端与更早历史用 history=1 从托管原生记录补齐",
		"tool":     "teamView.Process 的 steps 块：原生 transcript 的最近工具动作",
		"change":   "teamView.Changes：每个 Agent 记录的文件改动（每 Agent 最多 400 条）",
		"git":      "teamView.Checkout：reflog 观察到的提交/切分支/重置等（内存，最近 8 条/1 小时）",
		"ask":      "teamView.Asks：等待用户的提问与权限请求",
		"effect":   "teamView.Effects：外部或不可逆命令（每 Agent 最多 50 条）；terminal-wakes：tmux 投递、停止与取消的落盘回执（近 7 天最近 1000 条，待发与必要冷却回执额外保留）",
		"approval": "agentApprovals 落盘审计：全局写/破坏性操作的提交、批准、拒绝与执行结果",
		"browser":  "当前 Mac 浏览器通道确认的授权/撤销、打开/导航、标签复用、接管/交还和下载；browser/audit.json 最多保留 2000 条，只含 origin、动作、关联 ID 与时间",
		"upstream": "usagestats 原生错误事件与内存 gate 状态机：hold、recovery、open 转换（daemon 重启后只保留新转换）",
		"notify":   "notify-outbox.json 的持久投递记录（每个目标最近 100 条、总计 500 条）：一条记录是某个事件对某个目标的一次外发决定，时间取决定时刻，状态取当前投递状态（待投递/已送达/发送失败/已过期）；不包含目标地址与密钥，也不含每次重试的单独时间",
		"missing": []string{
			"浏览器审计从支持 hostID 与目录回执的 Mac 连接开始采集；断连期间、旧连接迟到事件、未获 Mac 确认的目录变更和历史操作不补录；原生地址栏手动导航与逐跳重定向未采集；下载按标签所属会话关联，共享交办页的具体发起 run 未采集；不记录页面正文、DOM、Cookie、表单值、URL 路径或查询串",
			"防睡眠的开始/结束由 Mac 壳按页面实时事件驱动（window.loomNative.keepAwake），argo 无持久或查询接口，无法按需回看",
			"通知投递记录只覆盖已决定外发的事件（含 Argo 外部手敲启动的会话）；从未配置过通知目标、或事件发生时没有任何目标订阅的时间段没有记录；超过 TTL 或条数上限被淘汰的记录不再出现在时间线",
		},
	}
}

// activityTimeline 是 GET /api/activity 的处理器（read 级，见
// argocli.JSONRoutes）。
func (s *Server) activityTimeline(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := time.Now()
	to := now
	if v := q.Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, invalid("to 需要 RFC3339 时间"))
			return
		}
		to = t
	}
	from := to.Add(-activityDefaultWindow)
	if v := q.Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, invalid("from 需要 RFC3339 时间"))
			return
		}
		from = t
	}
	if to.Before(from) {
		writeError(w, http.StatusBadRequest, invalid("from 不能晚于 to"))
		return
	}
	if to.Sub(from) > activityMaxWindow {
		writeError(w, http.StatusBadRequest, invalid("时间窗最长 31 天"))
		return
	}
	limit := activityDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > activityMaxLimit {
			writeError(w, http.StatusBadRequest, invalid("limit 需要 1..500 的整数"))
			return
		}
		limit = n
	}
	cursor, ok := decodeActivityCursor(q.Get("cursor"))
	if !ok {
		writeError(w, http.StatusBadRequest, invalid("cursor 无法解析"))
		return
	}
	types := map[string]bool{}
	for _, t := range strings.Split(q.Get("type"), ",") {
		if t = strings.TrimSpace(t); t == "" {
			continue
		}
		if !activityTypes[t] {
			writeError(w, http.StatusBadRequest, invalid("未知事件类型：%s", t))
			return
		}
		types[t] = true
	}
	filter := activityFilter{
		From: from, To: to, WS: q.Get("ws"), Run: q.Get("run"), Types: types,
		Query: q.Get("q"), Limit: limit, Cursor: cursor, HasCursor: q.Get("cursor") != "", History: q.Get("history") == "1",
	}
	activeRuns := map[string]bool{}

	wantRun := filter.wantsType(activityMessage) || filter.wantsType(activityTool) || filter.wantsType(activityChange) ||
		filter.wantsType(activityGit) || filter.wantsType(activityAsk) || filter.wantsType(activityEffect)
	wantTool := filter.wantsType(activityTool)

	var events []activityEvent
	if filter.wantsType(activityEffect) && s.wakes != nil {
		items, err := s.wakes.snapshot()
		if err != nil {
			fail(w, err)
			return
		}
		events = append(events, collectHostedDeliveryEvents(items)...)
	}
	if wantRun {
		terms, pid, err := s.agentCardTerminalsWithPID(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		for run := range terms {
			activeRuns[run] = true
		}
		wait := time.Now().Add(firstLoadWait)
		for run, info := range terms {
			if filter.WS != "" && info.WS != filter.WS {
				continue
			}
			if filter.Run != "" && run != filter.Run {
				continue
			}
			if !s.agents.ensureLoadedBy(run, wait) {
				continue // a cold transcript load runs in the background
			}
			v, _, err := s.agents.teamWithInfo(run, info.ID, &info, pid, wantTool)
			if err != nil {
				if errors.Is(err, errNoAgent) {
					continue
				}
				continue // 一个读不出的运行不能挡住其他运行的时间线
			}
			events = append(events, collectRunEventsFiltered(v, filter)...)
		}
	}
	// Agent 审批卡片：来自落盘审计，独立于存活终端（已结束 run 的审批仍在）。
	// run/ws 过滤复用同一套纯函数，这里只按时间窗取数。
	if filter.wantsType(activityApproval) && s.approvals != nil {
		events = append(events, collectApprovalEvents(s.approvals.inWindow(from, to))...)
	}
	if filter.wantsType(activityBrowser) && s.BrowserAudit != nil {
		records, err := s.BrowserAudit(from, to)
		if err != nil {
			fail(w, err)
			return
		}
		events = append(events, collectBrowserEvents(records)...)
	}
	if filter.wantsType(activityUpstream) && s.UpstreamAudit != nil {
		records, err := s.UpstreamAudit(from, to)
		if err != nil {
			fail(w, err)
			return
		}
		events = append(events, collectUpstreamEvents(records)...)
	}
	if filter.wantsType(activityNotify) && s.NotifyHistory != nil {
		events = append(events, collectNotifyEvents(s.NotifyHistory(from, to))...)
	}
	var historyView *activityHistoryView
	if filter.History {
		if filter.wantsType(activityMessage) {
			historyEvents, view := collectActivityHistory(r.Context(), filter, activeRuns, limit)
			if r.Context().Err() != nil {
				return
			}
			events = append(events, historyEvents...)
			historyView = &view
		} else {
			historyView = &activityHistoryView{}
		}
	}
	events = filterActivityEvents(events, filter)
	if filter.History {
		events = dedupeActivityHistory(events)
	}
	sortActivityEvents(events)
	page, next := pageActivityEvents(events, limit)
	if page == nil {
		page = []activityEvent{}
	}
	resp := map[string]any{
		"items":      page,
		"nextCursor": next,
		"hasMore":    next != "",
		"window":     map[string]string{"from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339)},
		"sources":    activitySources(),
	}
	if historyView != nil {
		resp["history"] = historyView
	}
	writeJSON(w, http.StatusOK, resp)
}
