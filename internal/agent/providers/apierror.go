package providers

import (
	"regexp"
	"strconv"
	"time"

	"loom/internal/agent/model"
)

// apiFailure is how a CLI's failed model call is shown and whether an
// automatic 「继续」 can help (FT100-02/03). Claude's transcript record and
// its StopFailure hook carry the same kind (rate_limit, server_error,
// model_not_found, invalid_request, unknown, …; measured on 2.1.289). Codex
// carries codex_error_info, translated by classifyCodexError; text decides
// what the structured kind cannot.
type apiFailure struct {
	Upstream  bool      // the model service's; 「上游出错」
	Quota     bool      // it will not clear before ResetsAt: no automatic 「继续」
	TaskRetry bool      // 限流、过载和容量类错误可先由后台任务重试
	ResetsAt  time.Time // when the text says an account is back
	Kind      string    // model, policy, invalid or "" (model.Agent.FailKind)
	Note      string    // the card's sentence for Kind
}

var (
	// The model does not exist or the account may not use it: Claude's
	// 「There's an issue with the selected model (x)」, OpenAI's 「The model
	// `x` does not exist or you do not have access to it」.
	// Codex: 「requested model is not available」 (code model_not_found).
	// 「Selected model is at capacity」是暂时过载，不属于这里。
	modelUnavailable = regexp.MustCompile(`(?i)issue with the selected model|model_not_found|requested model is not available|not exist or you (?:may|do) not have access`)
	modelName        = regexp.MustCompile("(?i)(?:selected model \\(([^)]+)\\)|the model `([^`]+)`)")
	// The model's safety policy refused the message; the same message is
	// refused again. A trailing relay Message ID line is only the relay that
	// carried it.
	policyRefused = regexp.MustCompile(`(?i)safeguards flagged|/legal/aup`)
	// A 400 is the request's fault, even when its text names an upstream.
	badRequest = regexp.MustCompile(`(?i)\b(?:api error|status):? 400\b|"status":\s*400\b`)
	// Gateway exhausted quota and the CLIs' own usage limits.
	quotaReached = regexp.MustCompile(`(?i)quota usage limit has been reached|usage limit|out of credits`)
	// 后台任务原有的 429/529、过载重试，加上同属暂时故障的容量说法。
	// 普通 500、网络错误和额度耗尽不进入这条快速重试路径。
	taskRetryError = regexp.MustCompile(`(?i)(^|[^0-9])(429|529)([^0-9]|$)|too many requests|rate limit|overloaded|at capacity|capacity unavailable|capacity is unavailable|high demand`)
	// When an account is back: 「becomes available again at 05:03 UTC (in
	// 39m)」 (a clock time, the next one after the error) and 「expected to
	// be available at 2026-12-01T00:02:00Z」.
	availableAgain = regexp.MustCompile(`(?i)available again at (\d{1,2}):(\d{2}) UTC`)
	expectedBack   = regexp.MustCompile(`(?i)expected to be available at (\d{4}-\d{2}-\d{2}T[0-9:.]+(?:Z|[+-]\d{2}:\d{2}))`)
)

// policyRefusal is a message the model's safety policy refused, by the
// gateway's text or Claude's own stop_reason "refusal" (BG143-02).
var policyRefusal = apiFailure{Kind: "policy", Note: "被模型安全策略拦下，原样继续通常还会被拦；可以改写上一句或换模型"}

// classifyAPIError decides an API error from its kind ("" when the CLI
// gives none) and text, at the time it happened. upstream is the answer
// when neither says: a Claude API-error record is the model service's
// (connection lost, overloaded), a Codex text fallback only by its words.
func classifyAPIError(kind, text string, at time.Time, upstream bool) apiFailure {
	switch {
	case kind == "model_not_found" || modelUnavailable.MatchString(text):
		note := "模型不可用"
		if m := modelName.FindStringSubmatch(text); m != nil {
			note += "：" + m[1] + m[2]
		}
		return apiFailure{Kind: "model", Note: note}
	case policyRefused.MatchString(text):
		return policyRefusal
	case badRequest.MatchString(text):
		return apiFailure{Kind: "invalid"}
	case kind != "" && !upstreamFailureKind(kind):
		return apiFailure{} // authentication, billing, request: the user's
	}
	resets := resetsAt(text, at)
	if quotaReached.MatchString(text) || !resets.IsZero() {
		// Retrying before the stated time cannot help.
		return apiFailure{Upstream: true, Quota: true, ResetsAt: resets}
	}
	return apiFailure{Upstream: kind != "" || upstream || upstreamError(text), TaskRetry: taskRetryError.MatchString(text)}
}

// classifyCodexError 优先使用 Codex 的结构化错误；other 和未知值没有
// 分类信息，才回退到与其他 CLI 共用的文案规则。无载荷枚举是字符串，
// 带 HTTP 状态的枚举是单键对象。
func classifyCodexError(info any, text string, at time.Time) apiFailure {
	kind, status := codexErrorInfo(info)
	switch kind {
	case "server_overloaded", "policy_capacity_unavailable", "flex_unavailable", "rate_limit_exceeded":
		return apiFailure{Upstream: true, TaskRetry: true}
	case "internal_server_error":
		return apiFailure{Upstream: true, TaskRetry: taskRetryError.MatchString(text)}
	case "usage_limit_exceeded", "session_budget_exceeded":
		return apiFailure{Upstream: true, Quota: true, ResetsAt: resetsAt(text, at)}
	case "model_not_found":
		return classifyAPIError(kind, text, at, false)
	case "bad_request", "invalid_prompt":
		if policyRefused.MatchString(text) {
			return policyRefusal
		}
		return apiFailure{Kind: "invalid"}
	case "http_connection_failed", "response_stream_connection_failed", "response_stream_disconnected", "response_too_many_failed_attempts":
		switch {
		case status == 0 || status == 429 || status >= 500 && status <= 599:
			return apiFailure{Upstream: true, TaskRetry: status == 429 || status == 529 || taskRetryError.MatchString(text)}
		case status == 400 || status == 422:
			if policyRefused.MatchString(text) {
				return policyRefusal
			}
			return apiFailure{Kind: "invalid"}
		default:
			return apiFailure{}
		}
	case "cyber_policy", "bio_policy", "misalignment_policy_violation", "too_many_denials":
		if policyRefused.MatchString(text) {
			return policyRefusal
		}
		return apiFailure{}
	case "unauthorized", "context_window_exceeded", "inference_hook_denied", "sandbox_error", "active_turn_not_steerable", "thread_rollback_failed":
		return apiFailure{}
	default:
		return classifyAPIError("", text, at, false)
	}
}

// codexErrorInfo 解开 Codex rollout 的字符串或单键对象形态。
func codexErrorInfo(info any) (string, int) {
	if kind := str(info); kind != "" {
		return kind, 0
	}
	fields := obj(info)
	if len(fields) != 1 {
		return "", 0
	}
	for kind, payload := range fields {
		code, _ := obj(payload)["http_status_code"].(float64)
		return kind, int(code)
	}
	return "", 0
}

// retryableAPIError 是后台任务重试和托管续跑补充判断共用的分类结果。
func retryableAPIError(text string) bool {
	f := classifyAPIError("", text, time.Time{}, false)
	return f.Upstream && f.TaskRetry && !f.Quota
}

// resetsAt is the time the text says an account is available again; a
// clock time is the first one not before the error (a minute's slack for
// the error's own clock).
func resetsAt(text string, at time.Time) time.Time {
	if m := expectedBack.FindStringSubmatch(text); m != nil {
		if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return t.UTC()
		}
	}
	if m := availableAgain.FindStringSubmatch(text); m != nil && !at.IsZero() {
		h, _ := strconv.Atoi(m[1])
		min, _ := strconv.Atoi(m[2])
		if h > 23 || min > 59 {
			return time.Time{}
		}
		u := at.UTC()
		t := time.Date(u.Year(), u.Month(), u.Day(), h, min, 0, 0, time.UTC)
		if t.Before(u.Add(-time.Minute)) {
			t = t.AddDate(0, 0, 1)
		}
		return t
	}
	return time.Time{}
}

// applyFailure records f on an agent whose Failed status started at its
// StatusAt (callers check that the failure is the current status).
func applyFailure(a *model.Agent, f apiFailure) {
	a.Upstream, a.Quota, a.QuotaResetsAt, a.FailKind, a.FailNote = f.Upstream, f.Quota, f.ResetsAt, f.Kind, f.Note
}
