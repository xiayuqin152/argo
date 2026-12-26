package providers

import (
	"path/filepath"
	"testing"
	"time"
)

func TestClassifyUpstreamErrorReusesUserErrorAndQuotaRules(t *testing.T) {
	at := time.Date(2026, 11, 5, 4, 24, 5, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		engine     string
		kind       string
		text       string
		structured bool
		want       string
		ok         bool
	}{
		// Real Claude Code 2.1.289 samples from apierror_test.go.
		{"bad request naming upstream", "claude", "unknown", "API Error: 400 Upstream request failed: This Go model requires Global regions. Select Global in your workspace's Privacy settings to use it.", false, "", false},
		{"bad request", "claude", "unknown", "API Error: 400 Request contains an invalid argument.", false, "", false},
		{"quota with clock", "claude", "rate_limit", "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 05:03 UTC (in 39m)", false, UpstreamQuota, true},
		{"quota without time", "claude", "rate_limit", "API Error: Request rejected (429) · upstream account quota usage limit has been reached; wait for quota to reset or use an account with available quota", false, UpstreamQuota, true},
		{"rate limited", "claude", "rate_limit", "API Error: Request rejected (429) · all eligible upstream accounts are rate limited", false, UpstreamRateLimit, true},
		{"no eligible account", "claude", "server_error", "API Error: 503 no eligible upstream account is currently available. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (127.0.0.1:18478).", false, UpstreamNoEligible, true},
		{"no account until a date", "claude", "server_error", "API Error: 503 no eligible upstream account is currently available; the earliest account is expected to be available at 2026-12-01T00:02:00Z. This is a server-side issue, usually temporary — try again in a moment.", false, UpstreamQuota, true},
		{"connection lost", "claude", "server_error", "API Error: Connection lost mid-response. The response above may be incomplete.", false, UpstreamDisconnected, true},
		{"selected model", "claude", "model_not_found", "There's an issue with the selected model (gemini-4-argon-high). It may not exist or you may not have access to it. Run --model to pick a different model.", false, "", false},
		{"safeguards", "claude", "invalid_request", "API Error: Sonnet 5.5's safeguards flagged this message (https://www.anthropic.com/legal/aup).", false, "", false},
		{"overloaded", "claude", "", "API Error: 529 overloaded", false, UpstreamOther, true},
		// Real Codex task_complete.error samples.
		{"codex 429", "codex", "", "exceeded retry limit, last status: 429 Too Many Requests", false, UpstreamRateLimit, true},
		{"codex out of credits", "codex", "", "Your workspace is out of credits. Add credits to continue.", false, UpstreamQuota, true},
		{"codex stream disconnected", "codex", "", "stream disconnected before completion: websocket closed by server before response.completed", false, UpstreamDisconnected, true},
		{"codex model unavailable", "codex", "", "requested model is not available", false, "", false},
		{"codex structured quota", "codex", "", "account exhausted", true, UpstreamQuota, true},
		{"ordinary text", "codex", "", "ordinary assistant output", false, "", false},
	} {
		got, ok := ClassifyUpstreamError(tc.engine, tc.kind, tc.text, at, tc.structured)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: %q %v, want %q %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestUsageScannerReadsClaudeUpstreamErrorWithoutUsage(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, object{
		"type": "assistant", "timestamp": "2026-11-02T10:00:00Z", "cwd": "/work/a", "uuid": "u-error", "isApiErrorMessage": true,
		"message": object{"id": "msg-error", "model": "vendor/model-a", "role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 503 no eligible upstream account"}}},
	})
	scanner := NewUsageScanner("claude", path, 0, "", "")
	tokens, err := scanner.Read()
	if err != nil || len(tokens) != 0 {
		t.Fatalf("tokens: %+v %v", tokens, err)
	}
	errors := scanner.UpstreamErrors()
	if len(errors) != 1 || errors[0].Kind != UpstreamNoEligible || errors[0].Model != "vendor/model-a" || errors[0].CWD != "/work/a" || errors[0].Key != "claude\x00msg-error" {
		t.Fatalf("upstream errors: %+v", errors)
	}
}

func TestUsageScannerSkipsClaudeUserErrors(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path,
		claudeRec("assistant", "2026-11-05T04:24:05Z",
			object{"id": "msg-400", "model": "vendor/model-a", "role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 400 Upstream request failed: This Go model requires Global regions. Select Global in your workspace's Privacy settings to use it."}}},
			object{"isApiErrorMessage": true, "error": "unknown"}),
		claudeRec("assistant", "2026-11-05T04:24:06Z",
			object{"id": "msg-model", "model": "vendor/model-a", "role": "assistant", "content": []any{object{"type": "text", "text": "There's an issue with the selected model (vendor/model-a). It may not exist or you may not have access to it."}}},
			object{"isApiErrorMessage": true, "error": "model_not_found"}),
	)
	scanner := NewUsageScanner("claude", path, 0, "", "")
	if _, err := scanner.Read(); err != nil {
		t.Fatal(err)
	}
	if errors := scanner.UpstreamErrors(); len(errors) != 0 {
		t.Fatalf("user errors counted as upstream: %+v", errors)
	}
}

func TestUsageScannerClassifiesClaudeQuotaAsQuota(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, claudeRec("assistant", "2026-11-05T04:24:05Z",
		object{"id": "msg-quota", "model": "vendor/model-a", "role": "assistant", "content": []any{object{"type": "text", "text": "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 05:03 UTC (in 39m)"}}},
		object{"isApiErrorMessage": true, "error": "rate_limit"}))
	scanner := NewUsageScanner("claude", path, 0, "", "")
	if _, err := scanner.Read(); err != nil {
		t.Fatal(err)
	}
	errors := scanner.UpstreamErrors()
	if len(errors) != 1 || errors[0].Kind != UpstreamQuota {
		t.Fatalf("quota: %+v", errors)
	}
}

func TestUsageScannerIgnoresOrdinaryAssistantText(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, path, claudeRec("assistant", "2026-11-05T04:24:05Z",
		object{"id": "msg-normal", "model": "vendor/model-a", "role": "assistant", "usage": object{"input_tokens": 3, "output_tokens": 1}, "content": []any{object{"type": "text", "text": "API Error: 503 no eligible upstream account"}}}, nil))
	scanner := NewUsageScanner("claude", path, 0, "", "")
	if _, err := scanner.Read(); err != nil {
		t.Fatal(err)
	}
	if errors := scanner.UpstreamErrors(); len(errors) != 0 {
		t.Fatalf("ordinary assistant text counted as upstream: %+v", errors)
	}
}

func TestUsageScannerReadsCodexTaskCompleteUpstreamError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		native("turn_context", object{"cwd": "/work/b", "model": "vendor/model-b"}, 0),
		native("event_msg", object{"type": "task_complete", "turn_id": "turn-error", "error": object{"message": "exceeded retry limit, last status: 429 Too Many Requests"}}, 1),
	)
	scanner := NewUsageScanner("codex", path, 0, "", "")
	tokens, err := scanner.Read()
	if err != nil || len(tokens) != 0 {
		t.Fatalf("tokens: %+v %v", tokens, err)
	}
	errors := scanner.UpstreamErrors()
	if len(errors) != 1 || errors[0].Kind != UpstreamRateLimit || errors[0].Model != "vendor/model-b" || errors[0].CWD != "/work/b" || errors[0].Key != "codex\x00turn-error" {
		t.Fatalf("upstream errors: %+v", errors)
	}
}

func TestUsageScannerReadsCodexStructuredQuota(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		native("turn_context", object{"cwd": "/work/b", "model": "vendor/model-b"}, 0),
		native("event_msg", object{"type": "task_complete", "turn_id": "turn-quota", "error": object{"message": "account exhausted", "codex_error_info": "usage_limit_exceeded"}}, 1),
	)
	scanner := NewUsageScanner("codex", path, 0, "", "")
	if _, err := scanner.Read(); err != nil {
		t.Fatal(err)
	}
	errors := scanner.UpstreamErrors()
	if len(errors) != 1 || errors[0].Kind != UpstreamQuota {
		t.Fatalf("structured quota: %+v", errors)
	}
}

func TestUsageScannerSharesCodexStructuredErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		info       any
		want       string
	}{
		{"capacity", "try again", "server_overloaded", UpstreamOther},
		{"session budget", "budget exhausted", "session_budget_exceeded", UpstreamQuota},
		{"http rate limit", "429 Too Many Requests", object{"http_connection_failed": object{"http_status_code": 429}}, UpstreamRateLimit},
		{"invalid prompt wins over upstream text", "upstream request failed 503", "invalid_prompt", ""},
		{"http bad request wins over upstream text", "upstream request failed", object{"http_connection_failed": object{"http_status_code": 400}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			writeLines(t, path, native("event_msg", object{
				"type": "task_complete", "turn_id": "structured-turn",
				"error": object{"message": tc.text, "codex_error_info": tc.info},
			}, 1))
			scanner := NewUsageScanner("codex", path, 0, "", "")
			if _, err := scanner.Read(); err != nil {
				t.Fatal(err)
			}
			errors := scanner.UpstreamErrors()
			if tc.want == "" {
				if len(errors) != 0 {
					t.Fatalf("user error counted as upstream: %+v", errors)
				}
			} else if len(errors) != 1 || errors[0].Kind != tc.want {
				t.Fatalf("upstream errors: %+v, want %s", errors, tc.want)
			}
		})
	}
}

func TestUsageScannerClaudeSyntheticModelDoesNotPoison(t *testing.T) {
	t.Parallel()

	t.Run("synthetic api error inherits prior real model and is not billed", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "s.jsonl")
		writeLines(t, path,
			claudeRec("assistant", "2026-11-05T04:24:00Z", object{
				"id": "msg-real", "model": "vendor/model-a", "role": "assistant",
				"usage": object{"input_tokens": 10, "output_tokens": 5},
			}, object{"cwd": "/work/a"}),
			claudeRec("assistant", "2026-11-05T04:24:05Z", object{
				"id": "msg-err", "model": "<synthetic>", "role": "assistant",
				"usage":   object{"input_tokens": 99, "output_tokens": 88},
				"content": []any{object{"type": "text", "text": "API Error: 503 no eligible upstream account"}},
			}, object{"cwd": "/work/a", "isApiErrorMessage": true, "error": "server_error"}),
		)
		scanner := NewUsageScanner("claude", path, 0, "", "")
		tokens, err := scanner.Read()
		if err != nil {
			t.Fatal(err)
		}
		if len(tokens) != 1 || tokens[0].Model != "vendor/model-a" || tokens[0].Input != 10 || tokens[0].Output != 5 {
			t.Fatalf("tokens = %+v, want 1 real record for vendor/model-a", tokens)
		}
		if got := scanner.Model(); got != "vendor/model-a" {
			t.Fatalf("scanner.Model() = %q, want %q", got, "vendor/model-a")
		}
		errs := scanner.UpstreamErrors()
		if len(errs) != 1 || errs[0].Model != "vendor/model-a" || errs[0].Kind != UpstreamNoEligible {
			t.Fatalf("upstream errors = %+v, want model=vendor/model-a kind=%s", errs, UpstreamNoEligible)
		}
	})

	t.Run("synthetic api error as first record leaves model empty", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "first.jsonl")
		writeLines(t, path, claudeRec("assistant", "2026-11-05T04:24:05Z", object{
			"id": "msg-err-first", "model": "<synthetic>", "role": "assistant",
			"content": []any{object{"type": "text", "text": "API Error: 503 no eligible upstream account"}},
		}, object{"cwd": "/work/a", "isApiErrorMessage": true, "error": "server_error"}))
		scanner := NewUsageScanner("claude", path, 0, "", "")
		tokens, err := scanner.Read()
		if err != nil || len(tokens) != 0 {
			t.Fatalf("tokens=%+v err=%v", tokens, err)
		}
		if got := scanner.Model(); got != "" {
			t.Fatalf("scanner.Model() = %q, want empty", got)
		}
		errs := scanner.UpstreamErrors()
		if len(errs) != 1 || errs[0].Model != "" || errs[0].Kind != UpstreamNoEligible {
			t.Fatalf("upstream errors = %+v, want empty model", errs)
		}
	})

	t.Run("synthetic non-error usage is skipped and stale synthetic cursor is cleared", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "synth-usage.jsonl")
		writeLines(t, path,
			claudeRec("assistant", "2026-11-05T04:24:05Z", object{
				"id": "msg-synth", "model": "<synthetic>", "role": "assistant",
				"usage":   object{"input_tokens": 123, "output_tokens": 45},
				"content": []any{object{"type": "text", "text": "Local notice"}},
			}, object{"cwd": "/work/a"}),
			claudeRec("assistant", "2026-11-05T04:24:06Z", object{
				"id": "msg-err", "model": "<synthetic>", "role": "assistant",
				"content": []any{object{"type": "text", "text": "API Error: 529 overloaded"}},
			}, object{"cwd": "/work/a", "isApiErrorMessage": true}),
		)
		scanner := NewUsageScanner("claude", path, 0, "<synthetic>", "/work/a")
		if got := scanner.Model(); got != "" {
			t.Fatalf("stale synthetic cursor not cleared: %q", got)
		}
		tokens, err := scanner.Read()
		if err != nil || len(tokens) != 0 {
			t.Fatalf("synthetic record billed: tokens=%+v err=%v", tokens, err)
		}
		errs := scanner.UpstreamErrors()
		if len(errs) != 1 || errs[0].Model != "" || errs[0].Kind != UpstreamOther {
			t.Fatalf("upstream errors = %+v, want empty model", errs)
		}
	})
}
