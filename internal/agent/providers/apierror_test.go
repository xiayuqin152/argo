package providers

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
)

// Real Claude Code 2.1.289 API-error records from 14 days of this machine's
// transcripts (FT100-01..03): the record's `error` kind and its text. IDs and
// the internal gateway address are replaced; the msg_gateway_ prefix and
// the wording are kept, they are what the rules must tell apart.
var apiErrorSamples = []struct {
	name, kind, text string
	upstream, quota  bool
	resets           string // RFC3339, "" for none
	label            string // state label
}{
	{"quota with clock", "rate_limit", "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 05:03 UTC (in 39m)",
		true, true, "2026-11-05T05:03:00Z", "额度用尽"},
	{"quota without time", "rate_limit", "API Error: Request rejected (429) · upstream account quota usage limit has been reached; wait for quota to reset or use an account with available quota",
		true, true, "", "额度用尽"},
	{"rate limited", "rate_limit", "API Error: Request rejected (429) · all eligible upstream accounts are rate limited",
		true, false, "", "上游出错"},
	{"no eligible account", "server_error", "API Error: 503 no eligible upstream account is currently available. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (127.0.0.1:18478).",
		true, false, "", "上游出错"},
	{"no account until a date", "server_error", "API Error: 503 no eligible upstream account is currently available; the earliest account is expected to be available at 2026-12-01T00:02:00Z. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (192.0.2.1:9001).",
		true, true, "2026-12-01T00:02:00Z", "额度用尽"},
	{"connection lost", "server_error", "API Error: Connection lost mid-response. The response above may be incomplete.",
		true, false, "", "上游出错"},
	{"selected model", "model_not_found", "There's an issue with the selected model (gemini-4-argon-high). It may not exist or you may not have access to it. Run --model to pick a different model.",
		false, false, "", "模型不可用"},
	{"safeguards via 模型网关", "invalid_request", "API Error: Sonnet 5.5's safeguards flagged this message (https://www.anthropic.com/legal/aup). This sometimes happens with safe, normal conversations. Claude Code can't respond to this message with Sonnet 5.5.\n\nTry rephrasing the request in a new session or change your model.\n\nLearn more: https://support.claude.com/en/articles/8106465\n\nRequest ID: req_0000\n\nMessage ID: msg_gateway_0000",
		false, false, "", "被安全策略拦下"},
	{"bad request", "unknown", "API Error: 400 Request contains an invalid argument.",
		false, false, "", "出错"},
	{"bad request naming upstream", "unknown", "API Error: 400 Upstream request failed: This Go model requires Global regions. Select Global in your workspace's Privacy settings to use it.",
		false, false, "", "出错"},
}

// FT100-02/03 on the transcript path: the record's kind and text decide
// whether the failure is the model service's, a quota, or the user's to fix.
func TestClaudeAPIErrorRecordsAreClassified(t *testing.T) {
	t.Parallel()
	for _, c := range apiErrorSamples {
		for _, withKind := range []bool{true, false} { // a record from an older CLI has no kind
			extra := object{"isApiErrorMessage": true}
			if withKind {
				extra["error"] = c.kind
			}
			a, r := claudeStateOf(t,
				claudePrompt("2026-11-05T04:24:00Z", "do it"),
				claudeRec("assistant", "2026-11-05T04:24:05Z", object{"role": "assistant", "content": []any{object{"type": "text", "text": c.text}}}, extra))
			if r.State != state.Error || r.Upstream != c.upstream || r.Quota != c.quota || state.Text(r) != c.label || resetsText(a) != c.resets {
				t.Errorf("%s (kind %v): upstream %v quota %v label %q resets %q", c.name, withKind, r.Upstream, r.Quota, state.Text(r), resetsText(a))
			}
		}
	}
}

func resetsText(a model.Agent) string {
	if a.QuotaResetsAt.IsZero() {
		return ""
	}
	return a.QuotaResetsAt.UTC().Format(time.RFC3339)
}

// The StopFailure hook path, with the payloads Claude Code 2.1.289 sent to a
// StopFailure hook for the same API answers (stopfailure_probe.py against a
// loopback mock): kind in "error", the text in "last_assistant_message".
// It must agree with the transcript path.
func TestClaudeStopFailureHookIsClassified(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, c := range []struct{ kind, text string }{
		{"model_not_found", "There's an issue with the selected model (claude-sonnet-5-5). It may not exist or you may not have access to it. Run --model to pick a different model."},
		{"rate_limit", "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 05:03 UTC (in 39m)"},
		{"rate_limit", "API Error: Request rejected (429) · all eligible upstream accounts are rate limited"},
		{"server_error", "API Error: 503 no eligible upstream account is currently available; the earliest account is expected to be available at 2026-12-01T00:02:00Z. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (127.0.0.1:60329)."},
		{"unknown", "API Error: 400 Request contains an invalid argument."},
		{"invalid_request", "API Error: Sonnet 5.5's safeguards flagged this message (https://www.anthropic.com/legal/aup). This sometimes happens with safe, normal conversations. Claude Code can't respond to this message with Sonnet 5.5.\n\nTry rephrasing the request in a new session or change your model.\n\nLearn more: https://support.claude.com/en/articles/8106465\n\nRequest ID: req_probe0001\n\nMessage ID: msg_gateway_0123456789abcdef0123456789abcdef"},
	} {
		m := hookRun(t, "stopfailure-"+c.kind)
		hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root", "prompt": "hello"})
		hook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": "root", "error": c.kind, "last_assistant_message": c.text})
		hooked := state.Of(team(m), time.Time{}, time.Now())
		ta, transcript := claudeStateOf(t, claudePrompt("2026-11-05T04:24:00Z", "hello"),
			claudeRec("assistant", "2026-11-05T04:24:05Z", object{"role": "assistant", "content": []any{object{"type": "text", "text": c.text}}}, object{"isApiErrorMessage": true, "error": c.kind}))
		if hooked.State != state.Error || hooked.Upstream != transcript.Upstream || hooked.Quota != transcript.Quota || state.Text(hooked) != state.Text(transcript) || hooked.FailNote != transcript.FailNote {
			t.Errorf("%s: hook %+v (%s), transcript %+v (%s)", c.kind, hooked, state.Text(hooked), transcript, state.Text(transcript))
		}
		// The error text is Claude's own on both paths (the 续跑 sentence
		// quotes its first line), not a label in front of the kind; the hook
		// keeps it on one line.
		if got, want := lastErrorText(team(m).Agents[0]), strings.SplitN(lastErrorText(ta), "\n", 2)[0]; !strings.HasPrefix(got, want) {
			t.Errorf("%s: hook error text %q, transcript %q", c.kind, got, want)
		}
	}
}

// A clock time is the next one after the error, across midnight; an hour
// that is not one is no time at all.
func TestResetsAtClock(t *testing.T) {
	at := time.Date(2026, 11, 5, 23, 50, 0, 0, time.UTC)
	for text, want := range map[string]string{
		"becomes available again at 00:20 UTC (in 30m)":         "2026-11-06T00:20:00Z",
		"becomes available again at 23:50 UTC (in 0m)":          "2026-11-05T23:50:00Z",
		"becomes available again at 23:49 UTC":                  "2026-11-05T23:49:00Z", // the error's clock may run a little ahead
		"becomes available again at 23:48 UTC":                  "2026-11-06T23:48:00Z",
		"becomes available again at 25:00 UTC":                  "",
		"expected to be available at 2026-12-01T08:02:00+08:00": "2026-12-01T00:02:00Z",
		"no time here": "",
	} {
		got := resetsAt(text, at)
		if s := ""; !got.IsZero() {
			s = got.Format(time.RFC3339)
			if s != want {
				t.Errorf("%q → %s, want %s", text, s, want)
			}
		} else if want != "" {
			t.Errorf("%q → none, want %s", text, want)
		}
	}
}

// Codex 优先使用 codex_error_info，other、未知值或字段缺失才使用共用
// 文案规则。字符串 usage_limit_exceeded/other 已由本机真实 rollout 只读
// 核实；对象形态按上游 serde 定义构造。容量文案与枚举名来自
// openai/codex 0.163.0 和 main 的 protocol/error.rs、protocol.rs，不包含
// 本机会话内容。
func TestCodexErrorsAreClassified(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name            string
		message         string
		info            any
		upstream, quota bool
		label, kind     string
	}{
		{name: "模型不可用文案", message: `{"error":{"code":"model_not_found","message":"requested model is not available","param":"model","type":"invalid_request_error"}}`, info: "other", label: "模型不可用", kind: "model"},
		{name: "模型无权限文案", message: "The model `gpt-test` does not exist or you do not have access to it.", label: "模型不可用", kind: "model"},
		{name: "结构化模型不可用优先", message: "turn failed", info: "model_not_found", label: "模型不可用", kind: "model"},
		{name: "结构化服务器过载", message: "Selected model is at capacity. Please try a different model.", info: "server_overloaded", upstream: true, label: "上游出错"},
		{name: "服务器过载文案", message: "Selected model is at capacity. Please try a different model.", info: "other", upstream: true, label: "上游出错"},
		{name: "结构化策略容量", message: "Policy-restricted capacity is unavailable. Please try again later.", info: "policy_capacity_unavailable", upstream: true, label: "上游出错"},
		{name: "策略容量文案", message: "Policy-restricted capacity is unavailable. Please try again later.", upstream: true, label: "上游出错"},
		{name: "结构化弹性容量", message: "Flex capacity unavailable.", info: "flex_unavailable", upstream: true, label: "上游出错"},
		{name: "结构化高需求", message: "We’re currently experiencing high demand, which may cause temporary errors.", info: "internal_server_error", upstream: true, label: "上游出错"},
		{name: "高需求文案", message: "The model is temporarily unavailable due to high demand.", upstream: true, label: "上游出错"},
		{name: "对象HTTP 503", message: "unexpected status 503 Service Unavailable: no eligible upstream account is currently available, url: http://192.0.2.1:9001/v1/responses", info: object{"http_connection_failed": object{"http_status_code": 503}}, upstream: true, label: "上游出错"},
		{name: "对象HTTP 401不是上游", message: "unexpected status 401 Unauthorized", info: object{"http_connection_failed": object{"http_status_code": 401}}, label: "出错"},
		{name: "对象HTTP 400保持请求错误", message: "unexpected status 400 Bad Request", info: object{"http_connection_failed": object{"http_status_code": 400}}, label: "出错", kind: "invalid"},
		{name: "对象流断开", message: "stream disconnected", info: object{"response_stream_disconnected": object{"http_status_code": nil}}, upstream: true, label: "上游出错"},
		{name: "对象重试耗尽429", message: "exceeded retry limit", info: object{"response_too_many_failed_attempts": object{"http_status_code": 429}}, upstream: true, label: "上游出错"},
		{name: "结构化限流", message: "turn failed", info: "rate_limit_exceeded", upstream: true, label: "上游出错"},
		{name: "结构化额度", message: "Your workspace is out of credits. Add credits to continue.", info: "usage_limit_exceeded", upstream: true, quota: true, label: "额度用尽"},
		{name: "结构化额度优先于容量文案", message: "Selected model is at capacity. Please try a different model.", info: "usage_limit_exceeded", upstream: true, quota: true, label: "额度用尽"},
		{name: "结构化认证错误", message: "unexpected status 401 Unauthorized", info: "unauthorized", label: "出错"},
		{name: "结构化请求错误", message: "bad request", info: "bad_request", label: "出错", kind: "invalid"},
		{name: "结构化安全策略保留文案分类", message: "safeguards flagged this message (https://www.anthropic.com/legal/aup)", info: "cyber_policy", label: "被安全策略拦下", kind: "policy"},
		{name: "未知结构回退文案", message: "Selected model is at capacity. Please try a different model.", info: "future_error", upstream: true, label: "上游出错"},
		{name: "流断开文案", message: "stream disconnected before completion: websocket closed by server before response.completed", info: "other", upstream: true, label: "上游出错"},
		{name: "容量文案不覆盖400", message: "API Error: 400 selected model is at capacity", info: "other", label: "出错", kind: "invalid"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			errInfo := object{"message": c.message}
			if c.info != nil {
				errInfo["codex_error_info"] = c.info
			}
			writeLines(t, path, codexMeta("root", "", ""),
				native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
				native("event_msg", object{"type": "task_complete", "turn_id": "t1", "error": errInfo}, 2))
			col := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
			if err := col.parse(path, "root"); err != nil {
				t.Fatal(err)
			}
			a := col.agents["root"]
			r := state.Of(model.Snapshot{Agents: []model.Agent{*a}}, time.Time{}, time.Now())
			if r.State != state.Error || r.Upstream != c.upstream || r.Quota != c.quota || state.Text(r) != c.label || a.FailKind != c.kind {
				t.Errorf("upstream=%v quota=%v label=%q kind=%q", r.Upstream, r.Quota, state.Text(r), a.FailKind)
			}
		})
	}
}

func lastErrorText(a model.Agent) string {
	for i := len(a.Entries) - 1; i >= 0; i-- {
		if a.Entries[i].Role == "error" {
			return a.Entries[i].Text
		}
	}
	return ""
}
