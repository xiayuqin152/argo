package notify

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// PreviewRequest is POST /api/notify/preview: the editor's unsaved choices
// and the event to show. Nothing is sent and nothing is saved.
type PreviewRequest struct {
	Kind        string `json:"kind"`
	IncludeBody bool   `json:"includeBody"`
	// Signed says the target has (or will have) a signing secret; the
	// preview names the fields without computing a signature.
	Signed bool   `json:"signed"`
	Event  string `json:"event"`
}

// PreviewView is what the target would receive for a sample Agent event:
// the request body, and Text, the same content as the recipient reads it (a
// Lark message or card as text, a generic webhook as its JSON).
type PreviewView struct {
	Event   string `json:"event"`
	Text    string `json:"text"`
	Payload any    `json:"payload"`
}

// The sample Agent carries a fake credential in its summary so the preview
// also shows the masking.
var sampleAgent = AgentInfo{WS: "ws-example", WSName: "示例工作区", Run: "run-example", Title: "修复登录页报错", Terminal: "term-example"}

// sampleMessage builds the event with the constructors the live events use.
func (s *Service) sampleMessage(event string) (Message, error) {
	at := s.now().UTC()
	switch event {
	case EventAgentQuestion:
		return s.agentMessage(event, sampleAgent, "等你回答", "要用 https://sso.example.com/login?token=abc123 重新登录吗？", at), nil
	case EventAgentError:
		return s.agentMessage(event, sampleAgent, "出错", "接口返回 401：Authorization: Bearer abc123def456 已过期", at), nil
	case EventAgentContinue:
		return s.agentMessage(event, sampleAgent, "自动续跑已停止", "已连续自动续跑 3 次仍失败，已停止", at), nil
	case EventAgentStuck:
		return s.agentMessage(event, sampleAgent, "疑似卡住", "疑似原地打转 · go test ./login 失败 8 次", at), nil
	case EventAgentBudget:
		return s.agentMessage(event, sampleAgent, "超出预算", "估算花费 $6.20，超过 $5.00 预算", at), nil
	case EventAgentDone:
		return s.agentMessage(event, sampleAgent, "做完了", "登录页报错已修复，token=abc123 换成了读取环境变量", at), nil
	case EventTaskDone:
		return taskMessage(event, sampleAgent.Title, "完成了", "单测已通过，提交了 2 个改动", sampleAgent, "task-example", at), nil
	case EventTaskFailed:
		return taskMessage(event, sampleAgent.Title, "失败", "编译失败：undefined: loginToken", sampleAgent, "task-example", at), nil
	case EventTaskQuestion:
		return taskMessage(event, sampleAgent.Title, "在等你回答", "要用 https://sso.example.com/login?token=abc123 重新登录吗？（argo task answer task-example）", AgentInfo{}, "task-example", at), nil
	case EventScheduleResult:
		return Message{Event: event, Title: "定时任务「每日巡检」完成", Short: "Argo · 定时任务结果", Body: summary("巡检完成，没有异常"), At: at}, nil
	case EventSCMResult:
		return scmMessage(event, BuildRecord{
			ID:      "scm-example",
			WS:      sampleAgent.WS,
			Repo:    "example/app",
			Branch:  "fix-login",
			Version: "1.0.0.1",
			State:   "failed",
			Error:   "拉取 https://scm.example.com?token=abc123 失败",
		}, "编译失败", at), nil
	case EventSCMPassed:
		return scmMessage(event, BuildRecord{
			ID:      "scm-example",
			WS:      sampleAgent.WS,
			Repo:    "example/app",
			Branch:  "fix-login",
			Version: "1.0.0.1",
			State:   "ok",
		}, "编译通过", at), nil
	case EventDigest:
		day := at.Add(-24 * time.Hour)
		return digestMessage(DigestMessage{
			Title:    "Argo 每日回顾 · " + day.Format("2006-01-02 15:04") + " – " + at.Format("2006-01-02 15:04"),
			Markdown: "# Argo 每日回顾\n\n## 示例工作区\n\n### 已完成（1）\n- **修复登录页报错** · Claude Code · 用时 25 分钟 · 改动 3 文件 / 1 提交\n",
			Plain:    "完成 1",
		}, at), nil
	}
	return Message{}, badRequest{fmt.Errorf("未知事件 %q", event)}
}

// Preview renders what a target with these choices would receive.
func (s *Service) Preview(req PreviewRequest) (PreviewView, error) {
	if req.Kind != KindLark && req.Kind != KindJSON {
		return PreviewView{}, badRequest{fmt.Errorf("类型 %q 无效", req.Kind)}
	}
	m, err := s.sampleMessage(req.Event)
	if err != nil {
		return PreviewView{}, err
	}
	p := payload(Target{Kind: req.Kind, IncludeBody: req.IncludeBody}, m)
	text := ""
	if lark, ok := p.(map[string]any); ok {
		text = larkText(lark)
		if req.Signed {
			lark["timestamp"] = "（发送时的秒级时间戳）"
			lark["sign"] = "（发送时按签名密钥计算）"
		}
	} else {
		b, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return PreviewView{}, err
		}
		text = string(b)
	}
	return PreviewView{Event: req.Event, Text: text, Payload: p}, nil
}

// larkText is a Lark message as the chat shows it: the text, or a card's
// title above its Markdown.
func larkText(p map[string]any) string {
	if c, ok := p["content"].(map[string]string); ok {
		return c["text"]
	}
	card, _ := p["card"].(map[string]any)
	header, _ := card["header"].(map[string]any)
	title, _ := header["title"].(map[string]string)
	out := title["content"]
	if els, _ := card["elements"].([]any); len(els) > 0 {
		div, _ := els[0].(map[string]any)
		if text, _ := div["text"].(map[string]string); text != nil {
			out += "\n\n" + text["content"]
		}
	}
	return out
}

func (s *Service) handlePreview(w http.ResponseWriter, r *http.Request) {
	var req PreviewRequest
	if err := decodeBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	v, err := s.Preview(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v)
}
