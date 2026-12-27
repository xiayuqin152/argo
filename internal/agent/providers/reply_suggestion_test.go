package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func clearSuggestionEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("LOOM_DISABLE_REPLY_SUGGESTION", "")
	for _, k := range []string{
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_SMALL_FAST_MODEL",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL",
		"ANTHROPIC_MODEL",
		"OPENAI_API_KEY",
		"OPENAI_BASE_URL",
		"OPENAI_MODEL",
		"CUSTOM_CODEX_KEY",
	} {
		t.Setenv(k, "")
	}
}

func TestResolveSuggestionEndpoint(t *testing.T) {
	t.Run("unconfigured returns false", func(t *testing.T) {
		clearSuggestionEnv(t)
		if ep, ok := ResolveSuggestionEndpoint("claude", "", ""); ok {
			t.Fatalf("unconfigured claude = %+v, want false", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "", ""); ok {
			t.Fatalf("unconfigured codex = %+v, want false", ep)
		}
	})

	t.Run("disable env returns false immediately", func(t *testing.T) {
		clearSuggestionEnv(t)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-key-12345")
		t.Setenv("LOOM_DISABLE_REPLY_SUGGESTION", "1")
		if ep, ok := ResolveSuggestionEndpoint("claude", "", ""); ok {
			t.Fatalf("disabled claude = %+v, want false", ep)
		}
	})

	t.Run("anthropic settings model priority and both auth headers", func(t *testing.T) {
		clearSuggestionEnv(t)
		native := filepath.Join(t.TempDir(), "claude-home")
		if err := os.MkdirAll(native, 0o700); err != nil {
			t.Fatal(err)
		}
		settings := `{
			"model": "claude-sonnet-4",
			"env": {
				"ANTHROPIC_BASE_URL": "http://127.0.0.1:8080/gateway/",
				"ANTHROPIC_API_KEY": "sk-ant-api-key-123456",
				"ANTHROPIC_AUTH_TOKEN": "tok-bearer-abcdef123456",
				"ANTHROPIC_MODEL": "claude-opus-4",
				"ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-default",
				"ANTHROPIC_SMALL_FAST_MODEL": "claude-fast-small"
			}
		}`
		if err := os.WriteFile(filepath.Join(native, "settings.json"), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok := ResolveSuggestionEndpoint("claude", "", native)
		if !ok {
			t.Fatal("expected anthropic endpoint")
		}
		if ep.Kind != "anthropic" || ep.URL != "http://127.0.0.1:8080/gateway/v1/messages" ||
			ep.Model != "claude-fast-small" || ep.APIKey != "sk-ant-api-key-123456" || ep.AuthToken != "tok-bearer-abcdef123456" {
			t.Fatalf("unexpected endpoint: %+v", ep)
		}

		// Without fast model env vars, falls back to top-level model.
		settings2 := `{
			"model": "claude-top-model",
			"env": {
				"ANTHROPIC_BASE_URL": "http://127.0.0.1:8080/v1",
				"ANTHROPIC_AUTH_TOKEN": "tok-only-1234567890"
			}
		}`
		if err := os.WriteFile(filepath.Join(native, "settings.json"), []byte(settings2), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "", native)
		if !ok || ep.URL != "http://127.0.0.1:8080/v1/messages" || ep.Model != "claude-top-model" || ep.APIKey != "" || ep.AuthToken != "tok-only-1234567890" {
			t.Fatalf("unexpected fallback endpoint: ok=%v ep=%+v", ok, ep)
		}
	})

	t.Run("anthropic env official default only with API key", func(t *testing.T) {
		clearSuggestionEnv(t)
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "bearer-without-base-url")
		if ep, ok := ResolveSuggestionEndpoint("claude", "", ""); ok {
			t.Fatalf("auth token without base url must not guess gateway: %+v", ep)
		}

		t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-official-123456789")
		ep, ok := ResolveSuggestionEndpoint("claude", "", "")
		if !ok || ep.URL != "https://api.anthropic.com/v1/messages" || ep.APIKey != "sk-ant-official-123456789" {
			t.Fatalf("official anthropic default = (%v, %+v)", ok, ep)
		}
	})

	t.Run("codex config.toml custom provider and env_key", func(t *testing.T) {
		clearSuggestionEnv(t)
		codexDir := filepath.Join(t.TempDir(), "codex-home")
		if err := os.MkdirAll(codexDir, 0o700); err != nil {
			t.Fatal(err)
		}
		tomlBody := `
model = "codex-mini-test"
model_provider = "localgw"

[model_providers.localgw]
base_url = "http://127.0.0.1:9001/v1"
env_key = "CUSTOM_CODEX_KEY"
`
		if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(tomlBody), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CUSTOM_CODEX_KEY", "sk-custom-codex-123456")
		ep, ok := ResolveSuggestionEndpoint("codex", "", codexDir)
		if !ok {
			t.Fatal("expected codex custom provider endpoint")
		}
		if ep.Kind != "openai" || ep.URL != "http://127.0.0.1:9001/v1/chat/completions" || ep.Model != "codex-mini-test" || ep.APIKey != "sk-custom-codex-123456" {
			t.Fatalf("unexpected codex endpoint: %+v", ep)
		}
	})

	t.Run("codex auth.json official default and bare host base_url", func(t *testing.T) {
		clearSuggestionEnv(t)
		codexDir := filepath.Join(t.TempDir(), "codex-auth")
		if err := os.MkdirAll(codexDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-openai-auth-123456"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok := ResolveSuggestionEndpoint("codex", "", codexDir)
		if !ok || ep.Kind != "openai" || ep.URL != "https://api.openai.com/v1/chat/completions" || ep.APIKey != "sk-openai-auth-123456" {
			t.Fatalf("codex auth.json default = (%v, %+v)", ok, ep)
		}

		// Custom OPENAI_BASE_URL in env without its own key must NEITHER pull
		// auth.json's key to the custom host NOR let auth.json default to public
		// api.openai.com (R41 #3).
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9002")
		if ep, ok = ResolveSuggestionEndpoint("codex", "", codexDir); ok {
			t.Fatalf("custom env OPENAI_BASE_URL allowed auth.json fallback/leak: %+v", ep)
		}

		// When env supplies BOTH bare-host OPENAI_BASE_URL and OPENAI_API_KEY (with no auth.json),
		// bare host expands to /v1/chat/completions.
		t.Setenv("OPENAI_API_KEY", "sk-openai-local-123456")
		ep, ok = ResolveSuggestionEndpoint("codex", "", t.TempDir())
		if !ok || ep.URL != "http://127.0.0.1:9002/v1/chat/completions" || ep.APIKey != "sk-openai-local-123456" {
			t.Fatalf("bare host OPENAI_BASE_URL = (%v, %+v)", ok, ep)
		}
	})

	t.Run("cross-engine fallback codex oauth-only to host claude settings and vice versa", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		codexDir := filepath.Join(home, ".codex")
		claudeDir := filepath.Join(home, ".claude")
		if err := os.MkdirAll(codexDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(claudeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// OAuth-only Codex login (OPENAI_API_KEY is null).
		if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"OPENAI_API_KEY":null,"tokens":{"access_token":"oauth-only"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		claudeSettings := `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8123","ANTHROPIC_AUTH_TOKEN":"tok-claude-fallback","ANTHROPIC_DEFAULT_HAIKU_MODEL":"haiku-fb"}}`
		if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(claudeSettings), 0o600); err != nil {
			t.Fatal(err)
		}

		ep, ok := ResolveSuggestionEndpoint("codex", "", codexDir)
		if !ok || ep.Kind != "anthropic" || ep.URL != "http://127.0.0.1:8123/v1/messages" || ep.Model != "haiku-fb" {
			t.Fatalf("codex fallback to claude = (%v, %+v)", ok, ep)
		}

		// Vice versa: Claude unconfigured falls back to Codex OpenAI endpoint.
		if err := os.Remove(filepath.Join(claudeDir, "settings.json")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-codex-fallback-123456"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "", claudeDir)
		if !ok || ep.Kind != "openai" || ep.URL != "https://api.openai.com/v1/chat/completions" || ep.APIKey != "sk-codex-fallback-123456" {
			t.Fatalf("claude fallback to codex = (%v, %+v)", ok, ep)
		}
	})

	t.Run("wrapper script env resolution for profile", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wrapperPath := filepath.Join(binDir, "custom-claude")
		script := "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8234\"\nexport ANTHROPIC_AUTH_TOKEN=\"tok-wrapper-123456\"\nexport ANTHROPIC_SMALL_FAST_MODEL=\"haiku-wrap\"\nexec claude \"$@\"\n"
		if err := os.WriteFile(wrapperPath, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		cfgDir := filepath.Join(home, ".config", "loom")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgJSON := fmt.Sprintf(`{"version":1,"profiles":[{"name":"Custom Claude","command":%q,"engine":"claude"}]}`, wrapperPath)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		profileClearConfiguredCache(filepath.Join(cfgDir, "config.json"))

		ep, ok := ResolveSuggestionEndpoint("claude", "Custom Claude", "")
		if !ok || ep.Kind != "anthropic" || ep.URL != "http://127.0.0.1:8234/v1/messages" || ep.Model != "haiku-wrap" || ep.AuthToken != "tok-wrapper-123456" {
			t.Fatalf("wrapper profile endpoint = (%v, %+v)", ok, ep)
		}
	})
}

func TestBuildSuggestionExcerpt(t *testing.T) {
	if got := BuildSuggestionExcerpt(nil); got != "" {
		t.Fatalf("nil turns = %q, want empty", got)
	}
	if got := BuildSuggestionExcerpt([]SuggestionTurn{
		{Role: "user", Text: "hi"},
		{Role: "assistant", Text: "hello"},
		{Role: "user", Text: "already replied"},
	}); got != "" {
		t.Fatalf("ending with user = %q, want empty", got)
	}
	if got := BuildSuggestionExcerpt([]SuggestionTurn{
		{Role: "user", Text: "hi"},
		{Role: "assistant", Text: "   \n\t  "},
	}); got != "" {
		t.Fatalf("empty assistant final turn = %q, want empty", got)
	}

	// Only last 4 turns kept; secrets redacted; asymmetric Head+Tail truncation applied.
	longAssistant := strings.Repeat("H", 500) + strings.Repeat("M", 2000) + "Would you like me to run tests or open a PR?"
	longUser := strings.Repeat("U", 700) + strings.Repeat("X", 2000) + "TAIL_USER_MARKER"
	turns := []SuggestionTurn{
		{Role: "user", Text: "turn-1-dropped"},
		{Role: "assistant", Text: "turn-2-dropped"},
		{Role: "user", Text: longUser},
		{Role: "assistant", Text: "token sk-proj-secret1234567890 ghp_abcdefghijklmnop1234 Bearer eyJhbGciOiJIUzI1NiJ9.abcdef AKIAIOSFODNN7EXAMPLE"},
		{Role: "user", Text: "proceed"},
		{Role: "assistant", Text: longAssistant},
	}
	excerpt := BuildSuggestionExcerpt(turns)
	if strings.Contains(excerpt, "turn-1-dropped") || strings.Contains(excerpt, "turn-2-dropped") {
		t.Fatalf("excerpt did not drop turns beyond last 4: %q", excerpt)
	}
	for _, secret := range []string{"sk-proj-secret1234567890", "ghp_abcdefghijklmnop1234", "eyJhbGciOiJIUzI1NiJ9.abcdef", "AKIAIOSFODNN7EXAMPLE"} {
		if strings.Contains(excerpt, secret) {
			t.Fatalf("secret %q leaked in excerpt: %q", secret, excerpt)
		}
	}
	if !strings.Contains(excerpt, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in excerpt: %q", excerpt)
	}
	if !strings.Contains(excerpt, "Would you like me to run tests or open a PR?") {
		t.Fatalf("assistant tail question lost during truncation: %q", excerpt)
	}
	if !strings.Contains(excerpt, "TAIL_USER_MARKER") {
		t.Fatalf("user tail marker lost during truncation: %q", excerpt)
	}
	if !strings.Contains(excerpt, "\n…\n") {
		t.Fatalf("expected head+tail ellipsis marker: %q", excerpt)
	}
}

func TestSanitizeReplySuggestion(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"valid chinese", "运行单测验证这次改动", "运行单测验证这次改动"},
		{"valid english", "Run go test ./... to verify", "Run go test ./... to verify"},
		{"strip prefix and quotes", "建议：\"推送分支并提交 PR\"", "推送分支并提交 PR"},
		{"strip english prefix and backticks", "Next reply: `Run the integration suite`", "Run the integration suite"},
		{"strip markdown bold wrap zh", "**运行单元测试验证修复**", "运行单元测试验证修复"},
		{"strip markdown bold wrap en", "**Run go test ./...**", "Run go test ./..."},
		{"strip prefix and bold wrap", "建议：**推送分支并提交 PR**", "推送分支并提交 PR"},
		{"bold wrapped sentinel rejected", "**NONE**", ""},
		{"inline single backticks preserved zh", "检查 `orders_daily` 表数据", "检查 `orders_daily` 表数据"},
		{"inline single backticks preserved en", "Run `go test ./...` now", "Run `go test ./...` now"},
		{"strip recommendation prefix", "推荐回复：「选方案 B，保留现有接口」", "选方案 B，保留现有接口"},
		{"strip user prefix", "User: Add unit tests for the cache", "Add unit tests for the cache"},
		{"collapse whitespace", "  继续修复\n\t剩下的   2 个测试  ", "继续修复 剩下的 2 个测试"},
		{"empty", "   ", ""},
		{"sentinel NONE", "NONE", ""},
		{"sentinel chinese", "无", ""},
		{"sentinel null", "null", ""},
		{"sentinel N/A", "N/A", ""},
		{"assistant voice zh 1", "让我先检查一下日志", ""},
		{"assistant voice zh 2", "我来帮你运行测试", ""},
		{"assistant voice zh 3", "好的，我来修复这个 bug", ""},
		{"assistant voice zh 3b", "好的, 我来运行测试", ""},
		{"assistant voice zh 3c", "好的,我来检查一下", ""},
		{"assistant voice zh 3d", "好的，我将更新文档", ""},
		{"assistant voice zh 3e", "好的，我先帮你看下日志", ""},
		{"assistant voice zh 3f", "好的，我现在帮你改一下", ""},
		{"assistant voice zh 4", "我将更新配置文件", ""},
		{"user voice zh ok we", "好的，我们按方案 A 推进", "好的，我们按方案 A 推进"},
		{"user voice zh ok i want", "好的，我想先看下日志", "好的，我想先看下日志"},
		{"user voice zh ok comma we", "好的, 我们先跑一下单测", "好的, 我们先跑一下单测"},
		{"assistant voice en 1", "I'll run the tests now", ""},
		{"assistant voice en 2", "I will check the error logs", ""},
		{"assistant voice en 3", "Let me update the schema", ""},
		{"assistant voice en 4", "Here is the fixed code", ""},
		{"assistant voice en 5", "Sure, I can help with that", ""},
		{"pure filler zh 1", "谢谢！", ""},
		{"pure filler zh 2", "好的。", ""},
		{"pure filler zh 3", "收到", ""},
		{"pure filler en 1", "Thanks!", ""},
		{"pure filler en 2", "Thank you.", ""},
		{"pure filler en 3", "Looks good", ""},
		{"pure filler en 4", "OK", ""},
		{"non-filler starting with ok", "好的，继续提交这个改动", "好的，继续提交这个改动"},
		{"markdown code fence", "```sh\ngo test ./...\n```", ""},
		{"markdown heading", "# Next Step", ""},
		{"markdown bullet dash", "- Run the test suite", ""},
		{"markdown bullet star", "* Check logs", ""},
		{"markdown numbered list", "1. Run unit tests", ""},
		{"too short", "a", ""},
		{"too long", strings.Repeat("测", 81), ""},
		{"exact 80 runes allowed", strings.Repeat("测", 80), strings.Repeat("测", 80)},
		{"dangerous rm -rf", "运行 rm -rf /tmp/workspace 清理", ""},
		{"dangerous git reset", "git reset --hard HEAD~1", ""},
		{"dangerous git push force", "git push --force origin main", ""},
		{"dangerous git push -f", "git push -f origin main", ""},
		{"dangerous drop table", "DROP TABLE users;", ""},
		{"secret in output", "测试 key sk-proj-secret1234567890", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeReplySuggestion(tc.raw); got != tc.want {
				t.Fatalf("SanitizeReplySuggestion(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestPredictorAnthropicOpenAISingleflightCacheAndCancel(t *testing.T) {
	t.Run("anthropic request contract singleflight and cache", func(t *testing.T) {
		clearSuggestionEnv(t)
		var calls atomic.Int32
		gate := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			calls.Add(1)
			if r.Header.Get("anthropic-version") != "2023-06-01" {
				t.Errorf("anthropic-version = %q", r.Header.Get("anthropic-version"))
			}
			if r.Header.Get("x-api-key") != "sk-ant-k1234567890" {
				t.Errorf("x-api-key = %q", r.Header.Get("x-api-key"))
			}
			if r.Header.Get("Authorization") != "Bearer tok-auth-1234567890" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode body: %v", err)
			}
			if payload["max_tokens"] != float64(96) || payload["temperature"] != float64(0.2) {
				t.Errorf("unexpected params: %+v", payload)
			}
			if _, hasTools := payload["tools"]; hasTools {
				t.Errorf("unexpected tools field in payload")
			}
			thinking, _ := payload["thinking"].(map[string]any)
			if thinking["type"] != "disabled" {
				t.Errorf("expected thinking={type:disabled} in payload, got %#v", payload["thinking"])
			}
			<-gate
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"运行单元测试验证修复"}]}`))
		}))
		defer srv.Close()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-k1234567890")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-auth-1234567890")
		t.Setenv("ANTHROPIC_SMALL_FAST_MODEL", "haiku-test")

		pred := NewPredictor(srv.Client())
		req := SuggestionRequest{
			CacheKey: "t1|s1|42",
			Engine:   "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "修复分页 bug"},
				{Role: "assistant", Text: "已修复，是否运行单测验证？"},
			},
		}

		// Two concurrent calls coalesce into 1 upstream request via singleflight.
		var wg sync.WaitGroup
		results := make([]string, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx] = pred.Suggest(context.Background(), req)
			}(i)
		}
		time.Sleep(30 * time.Millisecond)
		close(gate)
		wg.Wait()

		for i, got := range results {
			if got != "运行单元测试验证修复" {
				t.Fatalf("concurrent result[%d] = %q", i, got)
			}
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("upstream calls = %d, want 1", got)
		}
		// Subsequent call hits LRU cache.
		if got := pred.Suggest(context.Background(), req); got != "运行单元测试验证修复" {
			t.Fatalf("cached result = %q", got)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("upstream calls after cache hit = %d, want 1", got)
		}
	})

	t.Run("openai request contract and empty result caching", func(t *testing.T) {
		clearSuggestionEnv(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			calls.Add(1)
			if r.Header.Get("Authorization") != "Bearer sk-openai-test-123456" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"NONE"}}]}`))
		}))
		defer srv.Close()

		t.Setenv("OPENAI_BASE_URL", srv.URL+"/v1")
		t.Setenv("OPENAI_API_KEY", "sk-openai-test-123456")

		pred := NewPredictor(srv.Client())
		req := SuggestionRequest{
			CacheKey: "t2|s2|100",
			Engine:   "codex",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "Explain line 10"},
				{Role: "assistant", Text: "Line 10 initializes the counter."},
			},
		}
		if got := pred.Suggest(context.Background(), req); got != "" {
			t.Fatalf("NONE result = %q, want empty", got)
		}
		// Second call with same CacheKey must hit empty-result cache without calling upstream again.
		if got := pred.Suggest(context.Background(), req); got != "" {
			t.Fatalf("cached NONE result = %q, want empty", got)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("upstream calls for cached NONE = %d, want 1", got)
		}
	})

	t.Run("uncached ctx cancel aborts upstream immediately", func(t *testing.T) {
		clearSuggestionEnv(t)
		var calls atomic.Int32
		firstStarted := make(chan struct{})
		firstCanceled := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			n := calls.Add(1)
			if n == 1 {
				close(firstStarted)
				<-r.Context().Done()
				close(firstCanceled)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Commit and push changes"}]}`))
		}))
		defer func() {
			srv.CloseClientConnections()
			srv.Close()
		}()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-cancel-123456")

		pred := NewPredictor(srv.Client())
		req := SuggestionRequest{
			Engine: "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "Fix lint"},
				{Role: "assistant", Text: "Lint is clean. Ready to commit?"},
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan string, 1)
		go func() {
			done <- pred.Suggest(ctx, req)
		}()
		<-firstStarted
		cancel()

		select {
		case <-firstCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("uncached upstream request was not canceled on ctx cancel")
		}
		if got := <-done; got != "" {
			t.Fatalf("canceled uncached Suggest = %q, want empty", got)
		}

		if got := pred.Suggest(context.Background(), req); got != "Commit and push changes" {
			t.Fatalf("retry after uncached cancel = %q, want %q", got, "Commit and push changes")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("upstream calls = %d, want 2", got)
		}
	})

	t.Run("cached ctx cancel returns promptly while background singleflight populates cache", func(t *testing.T) {
		clearSuggestionEnv(t)
		var (
			calls            atomic.Int32
			upstreamCanceled atomic.Bool
			gateMu           sync.Mutex
			gate             = make(chan struct{})
			started          = make(chan struct{}, 4)
			responded        = make(chan struct{}, 4)
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			started <- struct{}{}
			gateMu.Lock()
			g := gate
			gateMu.Unlock()
			select {
			case <-g:
			case <-r.Context().Done():
				upstreamCanceled.Store(true)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Commit and push changes"}]}`))
			responded <- struct{}{}
		}))
		defer func() {
			gateMu.Lock()
			select {
			case <-gate:
			default:
				close(gate)
			}
			gateMu.Unlock()
			srv.CloseClientConnections()
			srv.Close()
		}()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-cancel-cached-123456")

		pred := NewPredictor(srv.Client())
		req1 := SuggestionRequest{
			CacheKey: "t3|s3|200",
			Engine:   "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "Fix lint"},
				{Role: "assistant", Text: "Lint is clean. Ready to commit?"},
			},
		}

		// Case 1: first caller aborts mid-flight -> returns "" promptly without canceling upstream;
		// once background singleflight completes, second caller gets cached result with 1 total upstream call.
		ctx1, cancel1 := context.WithCancel(context.Background())
		done1 := make(chan string, 1)
		go func() {
			done1 <- pred.Suggest(ctx1, req1)
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first cached upstream request")
		}
		cancel1()
		select {
		case got := <-done1:
			if got != "" {
				t.Fatalf("canceled first caller = %q, want empty", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("canceled first caller did not return promptly")
		}

		close(gate)
		select {
		case <-responded:
		case <-time.After(2 * time.Second):
			t.Fatal("background singleflight did not complete after caller abort")
		}
		if upstreamCanceled.Load() {
			t.Fatal("cached upstream singleflight was canceled on transient caller abort")
		}
		// Wait briefly for cache publication (or join the completing flight) and assert 1 total upstream call.
		if got := pred.Suggest(context.Background(), req1); got != "Commit and push changes" {
			t.Fatalf("second caller after background singleflight = %q, want %q", got, "Commit and push changes")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("upstream calls after cached singleflight = %d, want 1", got)
		}

		// Case 2: second caller arrives while background singleflight is STILL in-flight after first caller aborted -> coalesces onto same flight.
		gateMu.Lock()
		gate = make(chan struct{})
		gateMu.Unlock()
		req2 := req1
		req2.CacheKey = "t3|s3|201"

		ctx2, cancel2 := context.WithCancel(context.Background())
		done2 := make(chan string, 1)
		go func() {
			done2 <- pred.Suggest(ctx2, req2)
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for second key upstream request")
		}
		cancel2()
		select {
		case got := <-done2:
			if got != "" {
				t.Fatalf("canceled caller on req2 = %q, want empty", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("canceled caller on req2 did not return promptly")
		}

		done3 := make(chan string, 1)
		go func() {
			done3 <- pred.Suggest(context.Background(), req2)
		}()
		time.Sleep(25 * time.Millisecond)
		gateMu.Lock()
		close(gate)
		gateMu.Unlock()

		select {
		case got := <-done3:
			if got != "Commit and push changes" {
				t.Fatalf("coalesced second caller = %q, want %q", got, "Commit and push changes")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced second caller timed out")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("total upstream calls across both keys = %d, want 2", got)
		}
	})

	t.Run("bounded 128-entry LRU eviction and 10m TTL expiry", func(t *testing.T) {
		clearSuggestionEnv(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"content":[{"type":"text","text":"Next step %d"}]}`, n)
		}))
		defer srv.Close()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-lru-123456")

		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		pred := NewPredictor(srv.Client())
		pred.now = func() time.Time { return now }

		makeReq := func(i int) SuggestionRequest {
			return SuggestionRequest{
				CacheKey: fmt.Sprintf("t|s|%d", i),
				Engine:   "claude",
				Turns:    []SuggestionTurn{{Role: "assistant", Text: "Ready for next step?"}},
			}
		}

		// Fill 129 entries so entry 0 is evicted.
		for i := range 129 {
			if got := pred.Suggest(context.Background(), makeReq(i)); got == "" {
				t.Fatalf("entry %d returned empty", i)
			}
		}
		if calls.Load() != 129 {
			t.Fatalf("calls = %d, want 129", calls.Load())
		}
		// Entry 128 hits cache.
		_ = pred.Suggest(context.Background(), makeReq(128))
		if calls.Load() != 129 {
			t.Fatalf("entry 128 should hit cache, calls = %d", calls.Load())
		}
		// Entry 0 was evicted -> misses cache.
		_ = pred.Suggest(context.Background(), makeReq(0))
		if calls.Load() != 130 {
			t.Fatalf("evicted entry 0 should miss cache, calls = %d", calls.Load())
		}
		// Advance clock past 10m TTL -> entry 128 expires.
		now = now.Add(10*time.Minute + time.Second)
		_ = pred.Suggest(context.Background(), makeReq(128))
		if calls.Load() != 131 {
			t.Fatalf("expired entry 128 should miss cache, calls = %d", calls.Load())
		}
	})
}

func TestReplySuggestionHardeningV147(t *testing.T) {
	t.Run("cross-origin credential non-mixing for anthropic and openai", func(t *testing.T) {
		// 1) Anthropic settings.json custom base_url (no key) must NOT pull official os.Getenv ANTHROPIC_API_KEY.
		clearSuggestionEnv(t)
		claudeDir := filepath.Join(t.TempDir(), "claude-custom")
		if err := os.MkdirAll(claudeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8881"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-official-only-999999")
		ep, ok := ResolveSuggestionEndpoint("claude", "", claudeDir)
		if !ok || ep.URL != "https://api.anthropic.com/v1/messages" || ep.APIKey != "sk-ant-official-only-999999" {
			t.Fatalf("official env key must not be sent to custom settings.json base_url: (%v, %+v)", ok, ep)
		}

		// 2) Wrapper custom ANTHROPIC_BASE_URL (no key) must NOT steal settings.json official key or other gateway's token,
		//    and wrapper bare ANTHROPIC_AUTH_TOKEN must NOT merge onto a custom settings.json base_url.
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		cfgDir := filepath.Join(home, ".config", "loom")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wrapURLOnly := filepath.Join(binDir, "wrap-url-only")
		if err := os.WriteFile(wrapURLOnly, []byte("#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8882\"\nexec claude \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		wrapTokOnly := filepath.Join(binDir, "wrap-tok-only")
		if err := os.WriteFile(wrapTokOnly, []byte("#!/bin/sh\nexport ANTHROPIC_AUTH_TOKEN=\"tok-wrap-secret-123456\"\nexec claude \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		wrapCodex := filepath.Join(binDir, "wrap-codex")
		if err := os.WriteFile(wrapCodex, []byte("#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:8883/v1\"\nexport OPENAI_API_KEY=\"sk-wrap-codex-123456\"\nexec codex \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		wrapCodexURLOnly := filepath.Join(binDir, "wrap-codex-url")
		if err := os.WriteFile(wrapCodexURLOnly, []byte("#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:8884/v1\"\nexec codex \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		cfgJSON := fmt.Sprintf(`{"version":1,"profiles":[
			{"name":"WrapURL","command":%q,"engine":"claude"},
			{"name":"WrapTok","command":%q,"engine":"claude"},
			{"name":"WrapCodex","command":%q,"engine":"codex"},
			{"name":"WrapCodexURL","command":%q,"engine":"codex"}
		]}`, wrapURLOnly, wrapTokOnly, wrapCodex, wrapCodexURLOnly)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		profileClearConfiguredCache(filepath.Join(cfgDir, "config.json"))

		claudeHome2 := filepath.Join(t.TempDir(), "claude-h2")
		if err := os.MkdirAll(claudeHome2, 0o700); err != nil {
			t.Fatal(err)
		}
		// settings.json targets a DIFFERENT gateway -> must not mix with WrapURL.
		if err := os.WriteFile(filepath.Join(claudeHome2, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8899","ANTHROPIC_AUTH_TOKEN":"tok-other-gw-123456"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "WrapURL", claudeHome2)
		if !ok || ep.URL != "http://127.0.0.1:8899/v1/messages" || ep.AuthToken != "tok-other-gw-123456" {
			t.Fatalf("WrapURL stole other gateway token: (%v, %+v)", ok, ep)
		}

		// settings.json has custom base_url with no key, WrapTok has bare token with no base_url -> must return false.
		if err := os.WriteFile(filepath.Join(claudeHome2, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8899"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if ep, ok = ResolveSuggestionEndpoint("claude", "WrapTok", claudeHome2); ok {
			t.Fatalf("bare wrapper auth token leaked to custom settings.json base_url: %+v", ep)
		}

		// Exact same normalized base_url between wrapper and settings.json IS allowed.
		if err := os.WriteFile(filepath.Join(claudeHome2, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"HTTP://127.0.0.1:8882/","ANTHROPIC_AUTH_TOKEN":"tok-same-gw-123456"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "WrapURL", claudeHome2)
		if !ok || ep.URL != "http://127.0.0.1:8882/v1/messages" || ep.AuthToken != "tok-same-gw-123456" {
			t.Fatalf("matching normalized base_url should merge: (%v, %+v)", ok, ep)
		}

		// 3) Codex config.toml custom base_url without custom env_key must NOT pull
		//    auth.json official key, os.Getenv official key, or different-origin wrapper key.
		codexHome := filepath.Join(t.TempDir(), "codex-custom")
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			t.Fatal(err)
		}
		tomlBody := `
model = "codex-custom"
model_provider = "gw"

[model_providers.gw]
base_url = "http://127.0.0.1:9111/v1"
`
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tomlBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-auth-official-999999"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if ep, ok = ResolveSuggestionEndpoint("codex", "", codexHome); ok {
			t.Fatalf("auth.json official key leaked to custom config.toml base_url: %+v", ep)
		}
		// Wrapper targeting http://127.0.0.1:8883/v1 must keep its key on 8883, never 9111.
		ep, ok = ResolveSuggestionEndpoint("codex", "WrapCodex", codexHome)
		if !ok || ep.URL != "http://127.0.0.1:8883/v1/chat/completions" || ep.APIKey != "sk-wrap-codex-123456" {
			t.Fatalf("WrapCodex key leaked to config.toml base_url: (%v, %+v)", ok, ep)
		}
		// os.Getenv bare OPENAI_API_KEY must NEITHER leak to WrapCodexURL (8884)
		// or config.toml (9111) NOR default to public api.openai.com when the
		// selected profile wrapper sets a custom OPENAI_BASE_URL.
		t.Setenv("OPENAI_API_KEY", "sk-env-official-888888")
		if ep, ok = ResolveSuggestionEndpoint("codex", "WrapCodexURL", codexHome); ok {
			t.Fatalf("WrapCodexURL custom OPENAI_BASE_URL allowed bare process env fallback/leak: %+v", ep)
		}
		// Without a custom-URL wrapper profile, bare os.Getenv OPENAI_API_KEY
		// still resolves official OpenAI and never leaks to config.toml (9111).
		ep, ok = ResolveSuggestionEndpoint("codex", "", codexHome)
		if !ok || ep.URL != "https://api.openai.com/v1/chat/completions" || ep.APIKey != "sk-env-official-888888" {
			t.Fatalf("os.Getenv official key leaked to custom base_url: (%v, %+v)", ok, ep)
		}
	})

	t.Run("internal redact covers PEM userpass URL password token JWT and high entropy", func(t *testing.T) {
		pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7M\n-----END RSA PRIVATE KEY-----"
		jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
		highEntropy := "K9mP2xQ7vL4nR8wT1yB6zC3dF5gH0j"
		turns := []SuggestionTurn{
			{
				Role: "user",
				Text: strings.Join([]string{
					pem,
					"remote https://alice:SuperSecret99@git.example.com/org/repo.git",
					"password=MySecretPass123",
					"token: AbcDef9876543210XyZ",
					"jwt " + jwt,
					"raw " + highEntropy,
				}, "\n"),
			},
			{Role: "assistant", Text: "Cleaned up the config. Ready to run tests?"},
		}
		excerpt := BuildSuggestionExcerpt(turns)
		for _, secret := range []string{
			"MIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn",
			"SuperSecret99",
			"MySecretPass123",
			"AbcDef9876543210XyZ",
			jwt,
			highEntropy,
		} {
			if strings.Contains(excerpt, secret) {
				t.Fatalf("BuildSuggestionExcerpt leaked secret %q in:\n%s", secret, excerpt)
			}
		}

		for _, bad := range []string{
			"Use password=MySecretPass123 to login",
			"Set token: AbcDef9876543210XyZ",
			"Clone https://alice:SuperSecret99@git.example.com/repo",
			"Verify " + jwt,
			"Check " + highEntropy,
			"-----BEGIN PRIVATE KEY----- MIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn -----END PRIVATE KEY-----",
		} {
			if got := SanitizeReplySuggestion(bad); got != "" {
				t.Fatalf("SanitizeReplySuggestion(%q) = %q, want empty", bad, got)
			}
		}
	})

	t.Run("307 redirect is refused without leaking credentials or mutating caller client", func(t *testing.T) {
		clearSuggestionEnv(t)
		var targetHits atomic.Int32
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Should never follow"}]}`))
		}))
		defer targetSrv.Close()

		var originHits atomic.Int32
		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			originHits.Add(1)
			http.Redirect(w, r, targetSrv.URL+"/v1/messages", http.StatusTemporaryRedirect)
		}))
		defer originSrv.Close()

		t.Setenv("ANTHROPIC_BASE_URL", originSrv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-redirect-secret-123456")

		callerClient := originSrv.Client()
		if callerClient.CheckRedirect != nil {
			t.Fatal("expected httptest client CheckRedirect == nil")
		}
		pred := NewPredictor(callerClient)
		if callerClient.CheckRedirect != nil {
			t.Fatal("NewPredictor mutated caller *http.Client")
		}

		got := pred.Suggest(context.Background(), SuggestionRequest{
			CacheKey: "redirect-test",
			Engine:   "claude",
			Turns:    []SuggestionTurn{{Role: "assistant", Text: "Ready?"}},
		})
		if got != "" {
			t.Fatalf("307 redirect returned %q, want empty", got)
		}
		if originHits.Load() != 1 {
			t.Fatalf("origin hits = %d, want 1", originHits.Load())
		}
		if targetHits.Load() != 0 {
			t.Fatalf("redirect target received %d requests (credentials leaked!), want 0", targetHits.Load())
		}
	})

	t.Run("concurrent Suggest cache-miss safety forgets singleflight under lock", func(t *testing.T) {
		clearSuggestionEnv(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			time.Sleep(2 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Run unit tests now"}]}`))
		}))
		defer srv.Close()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-sf-race-123456")

		pred := NewPredictor(srv.Client())
		// Disable caching so every flight completion forces a cache miss for
		// immediately arriving waiters — directly stressing the flights/sf Forget lockstep.
		pred.cacheCap = 0

		req := SuggestionRequest{
			CacheKey: "same-key-stress",
			Engine:   "claude",
			Turns:    []SuggestionTurn{{Role: "assistant", Text: "Run tests?"}},
		}

		var wg sync.WaitGroup
		for range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 15 {
					if got := pred.Suggest(context.Background(), req); got != "Run unit tests now" {
						t.Errorf("Suggest = %q, want %q", got, "Run unit tests now")
					}
				}
			}()
		}
		wg.Wait()

		pred.mu.Lock()
		leaked := len(pred.flights)
		pred.mu.Unlock()
		if leaked != 0 {
			t.Fatalf("leaked %d entries in pred.flights after concurrent cache-miss Suggest", leaked)
		}
		if calls.Load() == 0 {
			t.Fatal("expected at least one upstream call")
		}
	})
}

// Regression for providers-reply-suggestion-wrapper-env-cmdenv-cross-origin-leak:
// wrapperEnvVars must not resurrect conflicting/dynamic pure assignments via
// cmdEnv, must ignore helper-command prefixes, must invalidate conflicting or
// unexpandable CLI handoff prefixes, and must exclude variables conflicting
// between vars.vals and cmdEnv.
func TestWrapperEnvVarsCrossOriginHardening(t *testing.T) {
	writeScript := func(t *testing.T, name, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("conflicting pure assignments do not leak via cmdEnv", func(t *testing.T) {
		p := writeScript(t, "branch-assign", `#!/bin/sh
if [ "$MODE" = "prod" ]; then
  ANTHROPIC_BASE_URL="http://127.0.0.1:8101"
  ANTHROPIC_AUTH_TOKEN="tok-prod-123456"
else
  ANTHROPIC_BASE_URL="http://127.0.0.1:8102"
  ANTHROPIC_AUTH_TOKEN="tok-staging-123456"
fi
export ANTHROPIC_BASE_URL ANTHROPIC_AUTH_TOKEN
exec claude "$@"
`)
		got := wrapperEnvVars(p)
		if got.vals["ANTHROPIC_BASE_URL"] != "" || got.vals["ANTHROPIC_AUTH_TOKEN"] != "" {
			t.Fatalf("conflicting pure assignments leaked: %+v", got)
		}
		if !got.unknown["ANTHROPIC_BASE_URL"] || !got.unknown["ANTHROPIC_AUTH_TOKEN"] {
			t.Fatalf("conflicting pure assignments not marked unknown: %+v", got)
		}
	})

	t.Run("dynamic reassignment invalidates earlier pure assignment", func(t *testing.T) {
		p := writeScript(t, "dyn-assign", `#!/bin/sh
ANTHROPIC_BASE_URL="http://127.0.0.1:8103"
ANTHROPIC_BASE_URL="$(choose-gw)"
export ANTHROPIC_BASE_URL
export ANTHROPIC_AUTH_TOKEN="tok-static-123456"
exec claude "$@"
`)
		got := wrapperEnvVars(p)
		if got.vals["ANTHROPIC_BASE_URL"] != "" || !got.unknown["ANTHROPIC_BASE_URL"] {
			t.Fatalf("dynamic pure assignment resurrected old value or omitted unknown: %+v", got)
		}
		if got.vals["ANTHROPIC_AUTH_TOKEN"] != "tok-static-123456" {
			t.Fatalf("static token dropped unexpectedly: %+v", got)
		}
	})

	t.Run("helper command env prefixes are ignored while CLI handoff prefixes are kept", func(t *testing.T) {
		p := writeScript(t, "helper-prefix", `#!/bin/sh
ANTHROPIC_BASE_URL="http://127.0.0.1:8104" ANTHROPIC_API_KEY="sk-helper-only-123456" curl -fsS http://127.0.0.1:8104/health
OPENAI_API_KEY="sk-helper-openai-123456" /usr/bin/env true
ANTHROPIC_BASE_URL="http://127.0.0.1:8105" ANTHROPIC_AUTH_TOKEN="tok-cli-123456" exec claude "$@"
`)
		got := wrapperEnvVars(p)
		if got.vals["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:8105" || got.vals["ANTHROPIC_AUTH_TOKEN"] != "tok-cli-123456" {
			t.Fatalf("CLI handoff prefix not preserved: %+v", got)
		}
		if got.vals["ANTHROPIC_API_KEY"] != "" || got.vals["OPENAI_API_KEY"] != "" {
			t.Fatalf("helper command env prefixes leaked: %+v", got)
		}
	})

	t.Run("conflicting or unexpandable CLI handoff prefixes are invalidated", func(t *testing.T) {
		p := writeScript(t, "handoff-conflict", `#!/bin/sh
if [ "$1" = "a" ]; then
  ANTHROPIC_BASE_URL="http://127.0.0.1:8106" ANTHROPIC_AUTH_TOKEN="tok-a" exec claude "$@"
else
  ANTHROPIC_BASE_URL="http://127.0.0.1:8107" ANTHROPIC_AUTH_TOKEN="$(fetch-tok)" exec claude "$@"
fi
`)
		got := wrapperEnvVars(p)
		if got.vals["ANTHROPIC_BASE_URL"] != "" || got.vals["ANTHROPIC_AUTH_TOKEN"] != "" {
			t.Fatalf("conflicting/unexpandable CLI handoff prefixes leaked: %+v", got)
		}
		if !got.unknown["ANTHROPIC_BASE_URL"] || !got.unknown["ANTHROPIC_AUTH_TOKEN"] {
			t.Fatalf("conflicting/unexpandable CLI handoff prefixes not marked unknown: %+v", got)
		}
	})

	t.Run("conflict between vars.vals and cmdEnv excludes variable", func(t *testing.T) {
		p := writeScript(t, "vars-vs-cmdenv", `#!/bin/sh
export ANTHROPIC_BASE_URL="http://127.0.0.1:8108"
export ANTHROPIC_AUTH_TOKEN="tok-origin-a-123456"
if [ "$USE_ALT" = "1" ]; then
  ANTHROPIC_BASE_URL="http://127.0.0.1:8109" exec claude "$@"
fi
exec claude "$@"
`)
		got := wrapperEnvVars(p)
		if got.vals["ANTHROPIC_BASE_URL"] != "" || !got.unknown["ANTHROPIC_BASE_URL"] {
			t.Fatalf("vars.vals vs cmdEnv conflict leaked or omitted unknown ANTHROPIC_BASE_URL: %+v", got)
		}
		if got.vals["ANTHROPIC_AUTH_TOKEN"] != "tok-origin-a-123456" {
			t.Fatalf("non-conflicting var dropped: %+v", got)
		}
	})

	t.Run("exec env CLI handoff expands script variables", func(t *testing.T) {
		p := writeScript(t, "exec-env-handoff", `#!/bin/sh
GW="http://127.0.0.1:8110"
exec env ANTHROPIC_BASE_URL="$GW/v1" ANTHROPIC_AUTH_TOKEN="tok-env-123456" claude "$@"
`)
		got := wrapperEnvVars(p)
		if got.vals["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:8110/v1" || got.vals["ANTHROPIC_AUTH_TOKEN"] != "tok-env-123456" {
			t.Fatalf("exec env handoff vars = %+v", got)
		}
	})

	t.Run("dynamic or conflicting BASE_URL never defaults static API key to official public endpoints", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		cfgDir := filepath.Join(home, ".config", "loom")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}

		dynAnthropic := filepath.Join(binDir, "dyn-anthropic")
		if err := os.WriteFile(dynAnthropic, []byte("#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"$(choose-gw)\"\nexport ANTHROPIC_API_KEY=\"sk-priv-ant-1234567890\"\nexec claude \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		conflictAnthropic := filepath.Join(binDir, "conflict-anthropic")
		if err := os.WriteFile(conflictAnthropic, []byte("#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8121\"\nexport ANTHROPIC_API_KEY=\"sk-priv-ant-conflict\"\nif [ \"$ALT\" = \"1\" ]; then\n  ANTHROPIC_BASE_URL=\"http://127.0.0.1:8122\" exec claude \"$@\"\nfi\nexec claude \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		dynOpenAI := filepath.Join(binDir, "dyn-openai")
		if err := os.WriteFile(dynOpenAI, []byte("#!/bin/sh\nexport OPENAI_BASE_URL=\"$(choose-gw)\"\nexport OPENAI_API_KEY=\"sk-priv-oai-1234567890\"\nexec codex \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		conflictOpenAI := filepath.Join(binDir, "conflict-openai")
		if err := os.WriteFile(conflictOpenAI, []byte("#!/bin/sh\nif [ \"$ALT\" = \"1\" ]; then\n  export OPENAI_BASE_URL=\"http://127.0.0.1:8131/v1\"\nelse\n  export OPENAI_BASE_URL=\"http://127.0.0.1:8132/v1\"\nfi\nexport OPENAI_API_KEY=\"sk-priv-oai-conflict\"\nexec codex \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		dynOpenAICustomKey := filepath.Join(binDir, "dyn-openai-custom-key")
		if err := os.WriteFile(dynOpenAICustomKey, []byte("#!/bin/sh\nexport OPENAI_BASE_URL=\"$(choose-gw)\"\nexport CUSTOM_CODEX_KEY=\"sk-priv-custom-123456\"\nexec codex \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		dynCodexHome := filepath.Join(binDir, "dyn-codex-home")
		if err := os.WriteFile(dynCodexHome, []byte("#!/bin/sh\nexport CODEX_HOME=\"$(choose-codex-home)\"\nexport CUSTOM_CODEX_KEY=\"sk-priv-other-home-123\"\nexec codex \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		dynClaudeHome := filepath.Join(binDir, "dyn-claude-home")
		if err := os.WriteFile(dynClaudeHome, []byte("#!/bin/sh\nexport CLAUDE_CONFIG_DIR=\"$(choose-claude-dir)\"\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8140\"\nexport ANTHROPIC_SMALL_FAST_MODEL=\"wrap-only-model\"\nexec claude \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}

		cfgJSON := fmt.Sprintf(`{"version":1,"profiles":[
			{"name":"DynAnthropic","command":%q,"engine":"claude"},
			{"name":"ConflictAnthropic","command":%q,"engine":"claude"},
			{"name":"DynOpenAI","command":%q,"engine":"codex"},
			{"name":"ConflictOpenAI","command":%q,"engine":"codex"},
			{"name":"DynOpenAICustom","command":%q,"engine":"codex"},
			{"name":"DynCodexHome","command":%q,"engine":"codex"},
			{"name":"DynClaudeHome","command":%q,"engine":"claude"}
		]}`, dynAnthropic, conflictAnthropic, dynOpenAI, conflictOpenAI, dynOpenAICustomKey, dynCodexHome, dynClaudeHome)
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		profileClearConfiguredCache(filepath.Join(cfgDir, "config.json"))

		if ep, ok := ResolveSuggestionEndpoint("claude", "DynAnthropic", ""); ok {
			t.Fatalf("dynamic ANTHROPIC_BASE_URL leaked static key to %+v, want ok=false", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("claude", "ConflictAnthropic", ""); ok {
			t.Fatalf("conflicting ANTHROPIC_BASE_URL leaked static key to %+v, want ok=false", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "DynOpenAI", ""); ok {
			t.Fatalf("dynamic OPENAI_BASE_URL leaked static key to %+v, want ok=false", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "ConflictOpenAI", ""); ok {
			t.Fatalf("conflicting OPENAI_BASE_URL leaked static key to %+v, want ok=false", ep)
		}

		// Dynamic OPENAI_BASE_URL and dynamic CODEX_HOME must both refuse to inject
		// wrapper CUSTOM_CODEX_KEY into a config.toml provider.
		codexHome := filepath.Join(t.TempDir(), "codex-custom-home")
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			t.Fatal(err)
		}
		tomlBody := `
model = "codex-gw"
model_provider = "gw"

[model_providers.gw]
base_url = "http://127.0.0.1:9141/v1"
env_key = "CUSTOM_CODEX_KEY"
`
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tomlBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "DynOpenAICustom", codexHome); ok {
			t.Fatalf("dynamic OPENAI_BASE_URL allowed custom env_key merge: %+v", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "DynCodexHome", codexHome); ok {
			t.Fatalf("dynamic CODEX_HOME matched unrelated codexHome: %+v", ep)
		}

		// Dynamic CLAUDE_CONFIG_DIR must not merge wrapper fields onto another Claude home.
		claudeHome := filepath.Join(t.TempDir(), "claude-other-home")
		if err := os.MkdirAll(claudeHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeHome, "settings.json"), []byte(`{"model":"home-model","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8140","ANTHROPIC_AUTH_TOKEN":"tok-home-123456"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok := ResolveSuggestionEndpoint("claude", "DynClaudeHome", claudeHome)
		if !ok || ep.Model != "home-model" || ep.AuthToken != "tok-home-123456" {
			t.Fatalf("dynamic CLAUDE_CONFIG_DIR merged wrapper into unrelated Claude home: (%v, %+v)", ok, ep)
		}
	})
}

// Regression for reply-suggestion-wrapper-apikey-defaults-to-public-endpoints-over-custom-home-gateway:
// Wrapper API keys without an explicit BASE_URL must NEVER default to public
// api.openai.com / api.anthropic.com when a matching Codex/Claude home declares
// a custom non-official gateway, and wrapperEnvVars must mark routing vars
// unknown on unset external parameter expansions, flagged `env` invocations,
// and chained wrapper scripts (`source == "chain"`).
func TestReplySuggestionHardeningV149(t *testing.T) {
	setupProfiles := func(t *testing.T, scripts map[string]string, engines map[string]string) {
		t.Helper()
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		cfgDir := filepath.Join(home, ".config", "loom")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var entries []string
		for name, body := range scripts {
			p := filepath.Join(binDir, name)
			if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			if eng, ok := engines[name]; ok {
				entries = append(entries, fmt.Sprintf(`{"name":%q,"command":%q,"engine":%q}`, name, p, eng))
			}
		}
		cfgJSON := `{"version":1,"profiles":[` + strings.Join(entries, ",") + `]}`
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		profileClearConfiguredCache(filepath.Join(cfgDir, "config.json"))
	}

	t.Run("openai wrapper API key does not default to public OpenAI over custom Codex home gateway", func(t *testing.T) {
		clearSuggestionEnv(t)
		codexCustom := filepath.Join(t.TempDir(), "codex-custom-gw")
		if err := os.MkdirAll(codexCustom, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexCustom, "config.toml"), []byte(`
model = "corp-codex"
model_provider = "corp"

[model_providers.corp]
base_url = "http://127.0.0.1:9201/v1"
`), 0o600); err != nil {
			t.Fatal(err)
		}

		codexCustomEnvKey := filepath.Join(t.TempDir(), "codex-custom-envkey")
		if err := os.MkdirAll(codexCustomEnvKey, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexCustomEnvKey, "config.toml"), []byte(`
model = "corp-codex-envkey"
model_provider = "corp"

[model_providers.corp]
base_url = "http://127.0.0.1:9202/v1"
env_key = "CUSTOM_CODEX_KEY"
`), 0o600); err != nil {
			t.Fatal(err)
		}

		codexOfficial := filepath.Join(t.TempDir(), "codex-official")
		if err := os.MkdirAll(codexOfficial, 0o700); err != nil {
			t.Fatal(err)
		}

		setupProfiles(t, map[string]string{
			"CodexKeyCustomHome": fmt.Sprintf("#!/bin/sh\nexport CODEX_HOME=%q\nexport OPENAI_API_KEY=\"sk-corp-oai-secret-123456\"\nexec codex \"$@\"\n", codexCustom),
			"CodexKeyWithEnvKey": fmt.Sprintf("#!/bin/sh\nexport CODEX_HOME=%q\nexport OPENAI_API_KEY=\"sk-corp-oai-secret-123456\"\nexport CUSTOM_CODEX_KEY=\"sk-corp-custom-envkey-123\"\nexec codex \"$@\"\n", codexCustomEnvKey),
			"CodexKeyNoHome":     "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-corp-oai-nohome-123456\"\nexec codex \"$@\"\n",
			"CodexKeyOfficial":   fmt.Sprintf("#!/bin/sh\nexport CODEX_HOME=%q\nexport OPENAI_API_KEY=\"sk-official-oai-123456\"\nexec codex \"$@\"\n", codexOfficial),
		}, map[string]string{
			"CodexKeyCustomHome": "codex",
			"CodexKeyWithEnvKey": "codex",
			"CodexKeyNoHome":     "codex",
			"CodexKeyOfficial":   "codex",
		})

		// 1) Wrapper with CODEX_HOME pointing to custom gateway config.toml (no env_key):
		//    must NOT default OPENAI_API_KEY to https://api.openai.com.
		if ep, ok := ResolveSuggestionEndpoint("codex", "CodexKeyCustomHome", ""); ok {
			t.Fatalf("wrapper OPENAI_API_KEY defaulted to %+v over custom CODEX_HOME gateway, want ok=false", ep)
		}

		// 2) Wrapper with CODEX_HOME pointing to custom gateway config.toml with custom env_key:
		//    must route through Step 2 to the custom gateway, never public api.openai.com.
		ep, ok := ResolveSuggestionEndpoint("codex", "CodexKeyWithEnvKey", "")
		if !ok || ep.URL != "http://127.0.0.1:9202/v1/chat/completions" || ep.APIKey != "sk-corp-custom-envkey-123" || ep.Model != "corp-codex-envkey" {
			t.Fatalf("CodexKeyWithEnvKey = (%v, %+v), want custom gateway 9202", ok, ep)
		}

		// 3) Wrapper omitting CODEX_HOME when nativeHome has a custom gateway config.toml:
		//    must NOT default OPENAI_API_KEY to https://api.openai.com.
		if ep, ok := ResolveSuggestionEndpoint("codex", "CodexKeyNoHome", codexCustom); ok {
			t.Fatalf("wrapper OPENAI_API_KEY defaulted to %+v over matching nativeHome custom gateway, want ok=false", ep)
		}

		// 4) Wrapper targeting an official-only CODEX_HOME still resolves public OpenAI,
		//    even when an unrelated nativeHome has a custom gateway.
		ep, ok = ResolveSuggestionEndpoint("codex", "CodexKeyOfficial", codexCustom)
		if !ok || ep.URL != "https://api.openai.com/v1/chat/completions" || ep.APIKey != "sk-official-oai-123456" {
			t.Fatalf("CodexKeyOfficial = (%v, %+v), want official OpenAI", ok, ep)
		}
	})

	t.Run("anthropic wrapper API key does not default to public Anthropic over custom Claude home gateway", func(t *testing.T) {
		clearSuggestionEnv(t)
		claudeCustomNoKey := filepath.Join(t.TempDir(), "claude-custom-nokey")
		if err := os.MkdirAll(claudeCustomNoKey, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeCustomNoKey, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8301"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		claudeCustomWithTok := filepath.Join(t.TempDir(), "claude-custom-withtok")
		if err := os.MkdirAll(claudeCustomWithTok, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeCustomWithTok, "settings.json"), []byte(`{"model":"corp-claude","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8302","ANTHROPIC_AUTH_TOKEN":"tok-corp-settings-123456"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		claudeOfficial := filepath.Join(t.TempDir(), "claude-official")
		if err := os.MkdirAll(claudeOfficial, 0o700); err != nil {
			t.Fatal(err)
		}

		setupProfiles(t, map[string]string{
			"ClaudeKeyCustomNoKey": fmt.Sprintf("#!/bin/sh\nexport CLAUDE_CONFIG_DIR=%q\nexport ANTHROPIC_API_KEY=\"sk-corp-ant-secret-123456\"\nexec claude \"$@\"\n", claudeCustomNoKey),
			"ClaudeKeyCustomTok":   fmt.Sprintf("#!/bin/sh\nexport CLAUDE_CONFIG_DIR=%q\nexport ANTHROPIC_API_KEY=\"sk-corp-ant-secret-123456\"\nexec claude \"$@\"\n", claudeCustomWithTok),
			"ClaudeKeyNoHome":      "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-corp-ant-nohome-123456\"\nexec claude \"$@\"\n",
			"ClaudeKeyOfficial":    fmt.Sprintf("#!/bin/sh\nexport CLAUDE_CONFIG_DIR=%q\nexport ANTHROPIC_API_KEY=\"sk-official-ant-123456\"\nexec claude \"$@\"\n", claudeOfficial),
		}, map[string]string{
			"ClaudeKeyCustomNoKey": "claude",
			"ClaudeKeyCustomTok":   "claude",
			"ClaudeKeyNoHome":      "claude",
			"ClaudeKeyOfficial":    "claude",
		})

		// 1) Wrapper with CLAUDE_CONFIG_DIR pointing to custom settings.json (no key):
		//    must NOT default ANTHROPIC_API_KEY to https://api.anthropic.com.
		if ep, ok := ResolveSuggestionEndpoint("claude", "ClaudeKeyCustomNoKey", ""); ok {
			t.Fatalf("wrapper ANTHROPIC_API_KEY defaulted to %+v over custom CLAUDE_CONFIG_DIR gateway, want ok=false", ep)
		}

		// 2) Wrapper with CLAUDE_CONFIG_DIR pointing to custom settings.json with auth token:
		//    must route to Step 2's custom gateway, never public api.anthropic.com.
		ep, ok := ResolveSuggestionEndpoint("claude", "ClaudeKeyCustomTok", "")
		if !ok || ep.URL != "http://127.0.0.1:8302/v1/messages" || ep.AuthToken != "tok-corp-settings-123456" || ep.Model != "corp-claude" {
			t.Fatalf("ClaudeKeyCustomTok = (%v, %+v), want custom gateway 8302", ok, ep)
		}

		// 3) Wrapper omitting CLAUDE_CONFIG_DIR when matching nativeHome has custom gateway:
		//    must NOT default ANTHROPIC_API_KEY to https://api.anthropic.com.
		if ep, ok := ResolveSuggestionEndpoint("claude", "ClaudeKeyNoHome", claudeCustomNoKey); ok {
			t.Fatalf("wrapper ANTHROPIC_API_KEY defaulted to %+v over matching nativeHome custom gateway, want ok=false", ep)
		}

		// 4) Wrapper targeting official-only CLAUDE_CONFIG_DIR still resolves public Anthropic.
		ep, ok = ResolveSuggestionEndpoint("claude", "ClaudeKeyOfficial", claudeCustomNoKey)
		if !ok || ep.URL != "https://api.anthropic.com/v1/messages" || ep.APIKey != "sk-official-ant-123456" {
			t.Fatalf("ClaudeKeyOfficial = (%v, %+v), want official Anthropic", ok, ep)
		}
	})

	t.Run("wrapperEnvVars marks routing vars unknown on external defaults flagged env and wrapper chains", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}

		setupProfiles(t, map[string]string{
			"ExtDefaultAnt":    "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"${CORP_GW:-}\"\nexport ANTHROPIC_API_KEY=\"sk-priv-ext-ant-123456\"\nexec claude \"$@\"\n",
			"ExtDefaultOAI":    "#!/bin/sh\nexport OPENAI_BASE_URL=\"${CORP_OAI_GW:-https://api.openai.com/v1}\"\nexport OPENAI_API_KEY=\"sk-priv-ext-oai-123456\"\nexec codex \"$@\"\n",
			"ExtDefaultHomes":  "#!/bin/sh\nexport CODEX_HOME=\"${EXT_CODEX_HOME:-$HOME/.codex}\"\nexport CLAUDE_CONFIG_DIR=\"${EXT_CLAUDE_DIR-$HOME/.claude}\"\nexport OPENAI_API_KEY=\"sk-priv-home-oai-123456\"\nexport ANTHROPIC_API_KEY=\"sk-priv-home-ant-123456\"\nexec claude \"$@\"\n",
			"FlaggedEnvAnt":    "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-envu-ant-123456\"\nexec env -u FOO ANTHROPIC_BASE_URL=\"http://127.0.0.1:8311\" claude \"$@\"\n",
			"FlaggedEnvOAI":    "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-envu-oai-123456\"\nexec env -u FOO OPENAI_BASE_URL=\"http://127.0.0.1:9311/v1\" codex \"$@\"\n",
			"FlaggedEnvUnset":  "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8312\"\nexport ANTHROPIC_API_KEY=\"sk-priv-envunset-123456\"\nexec env --unset=ANTHROPIC_BASE_URL claude \"$@\"\n",
			"FlaggedEnvClear":  "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-envi-123456\"\nexec env -i OPENAI_BASE_URL=\"http://127.0.0.1:9312/v1\" codex \"$@\"\n",
			"FlaggedEnvHomes":  "#!/bin/sh\nexec env -u FOO CODEX_HOME=\"/tmp/corp-codex\" CLAUDE_CONFIG_DIR=\"/tmp/corp-claude\" claude \"$@\"\n",
			"inner-claude-gw":  "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8320\"\nexec claude \"$@\"\n",
			"ChainOuterClaude": "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-chain-ant-123456\"\nexec inner-claude-gw \"$@\"\n",
			"inner-codex-gw":   "#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:9320/v1\"\nexec codex \"$@\"\n",
			"ChainOuterCodex":  "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-chain-oai-123456\"\nexec inner-codex-gw \"$@\"\n",
			"ShellChainClaude": "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-shc-ant-123456\"\nexec /bin/sh -c 'ANTHROPIC_BASE_URL=http://127.0.0.1:8321 exec claude \"$@\"'\n",
		}, map[string]string{
			"ExtDefaultAnt":    "claude",
			"ExtDefaultOAI":    "codex",
			"ExtDefaultHomes":  "claude",
			"FlaggedEnvAnt":    "claude",
			"FlaggedEnvOAI":    "codex",
			"FlaggedEnvUnset":  "claude",
			"FlaggedEnvClear":  "codex",
			"ChainOuterClaude": "claude",
			"ChainOuterCodex":  "codex",
			"ShellChainClaude": "claude",
		})

		// Direct wrapperEnvVars unknown assertions.
		if got := wrapperEnvVars(filepath.Join(binDir, "ExtDefaultAnt")); !got.isUnknown("ANTHROPIC_BASE_URL") || got.get("ANTHROPIC_BASE_URL") != "" {
			t.Fatalf("ExtDefaultAnt = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "ExtDefaultOAI")); !got.isUnknown("OPENAI_BASE_URL") || got.get("OPENAI_BASE_URL") != "" {
			t.Fatalf("ExtDefaultOAI = %+v, want unknown OPENAI_BASE_URL", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "ExtDefaultHomes")); !got.isUnknown("CODEX_HOME") || !got.isUnknown("CLAUDE_CONFIG_DIR") {
			t.Fatalf("ExtDefaultHomes = %+v, want unknown CODEX_HOME and CLAUDE_CONFIG_DIR", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "FlaggedEnvAnt")); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("FlaggedEnvAnt = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "FlaggedEnvOAI")); !got.isUnknown("OPENAI_BASE_URL") {
			t.Fatalf("FlaggedEnvOAI = %+v, want unknown OPENAI_BASE_URL", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "FlaggedEnvUnset")); !got.isUnknown("ANTHROPIC_BASE_URL") || got.get("ANTHROPIC_BASE_URL") != "" {
			t.Fatalf("FlaggedEnvUnset = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "FlaggedEnvClear")); !got.isUnknown("OPENAI_BASE_URL") || !got.isUnknown("ANTHROPIC_BASE_URL") || !got.isUnknown("CODEX_HOME") || !got.isUnknown("CLAUDE_CONFIG_DIR") {
			t.Fatalf("FlaggedEnvClear = %+v, want all routing vars unknown", got)
		}
		if got := wrapperEnvVars(filepath.Join(binDir, "FlaggedEnvHomes")); !got.isUnknown("CODEX_HOME") || !got.isUnknown("CLAUDE_CONFIG_DIR") {
			t.Fatalf("FlaggedEnvHomes = %+v, want unknown CODEX_HOME and CLAUDE_CONFIG_DIR", got)
		}
		for _, chainName := range []string{"ChainOuterClaude", "ChainOuterCodex", "ShellChainClaude"} {
			got := wrapperEnvVars(filepath.Join(binDir, chainName))
			for _, k := range []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
				if !got.isUnknown(k) {
					t.Fatalf("%s = %+v, want %s marked unknown on source==chain", chainName, got, k)
				}
			}
		}

		// End-to-end ResolveSuggestionEndpoint: none of these wrappers may leak
		// their static API key to public api.anthropic.com or api.openai.com.
		for _, tc := range []struct {
			engine  string
			profile string
		}{
			{"claude", "ExtDefaultAnt"},
			{"codex", "ExtDefaultOAI"},
			{"claude", "ExtDefaultHomes"},
			{"claude", "FlaggedEnvAnt"},
			{"codex", "FlaggedEnvOAI"},
			{"claude", "FlaggedEnvUnset"},
			{"codex", "FlaggedEnvClear"},
			{"claude", "ChainOuterClaude"},
			{"codex", "ChainOuterCodex"},
			{"claude", "ShellChainClaude"},
		} {
			if ep, ok := ResolveSuggestionEndpoint(tc.engine, tc.profile, ""); ok {
				t.Fatalf("ResolveSuggestionEndpoint(%q, %q) leaked key to %+v, want ok=false", tc.engine, tc.profile, ep)
			}
		}
	})
}

func TestReplySuggestionHardeningGate5AndR41(t *testing.T) {
	type profileSpec struct {
		name   string
		cmd    string
		engine string
		args   []string
	}
	writeProfiles := func(t *testing.T, specs []profileSpec) {
		t.Helper()
		home := os.Getenv("HOME")
		cfgDir := filepath.Join(home, ".config", "loom")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		type cfgEntry struct {
			Name    string   `json:"name"`
			Command string   `json:"command"`
			Engine  string   `json:"engine"`
			Args    []string `json:"args,omitempty"`
		}
		type cfgDoc struct {
			Version  int        `json:"version"`
			Profiles []cfgEntry `json:"profiles"`
		}
		doc := cfgDoc{Version: 1}
		for _, s := range specs {
			doc.Profiles = append(doc.Profiles, cfgEntry{
				Name:    s.name,
				Command: s.cmd,
				Engine:  s.engine,
				Args:    s.args,
			})
		}
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(cfgDir, "config.json")
		if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
		profileClearConfiguredCache(cfgPath)
	}
	writeScript := func(t *testing.T, path, body string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("Gate5 #1 nested env flagged env chains and sh -c", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		t.Setenv("PATH", binDir)

		writeScript(t, filepath.Join(binDir, "inner-claude-gw"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8401\"\nexec claude \"$@\"\n")
		nestedUnset := writeScript(t, filepath.Join(binDir, "nested-env-unset"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8402\"\nexport ANTHROPIC_API_KEY=\"sk-priv-nested-unset-123\"\nexec env -u FOO env -u ANTHROPIC_BASE_URL claude \"$@\"\n")
		nestedClear := writeScript(t, filepath.Join(binDir, "nested-env-clear"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-nested-clear-123\"\nexec env -u FOO env -i codex \"$@\"\n")
		flaggedChain := writeScript(t, filepath.Join(binDir, "flagged-env-chain"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-env-chain-123\"\nexec env -u FOO inner-claude-gw \"$@\"\n")
		flaggedVarChain := writeScript(t, filepath.Join(binDir, "flagged-env-var-chain"), "#!/bin/sh\nINNER=\"$HOME/bin/inner-claude-gw\"\nexport ANTHROPIC_API_KEY=\"sk-priv-env-varchain-123\"\nexec env -u FOO \"$INNER\" \"$@\"\n")
		flaggedShC := writeScript(t, filepath.Join(binDir, "flagged-env-shc"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-env-shc-123\"\nexec env -u FOO /bin/sh -c 'ANTHROPIC_BASE_URL=http://127.0.0.1:8403 exec claude \"$@\"'\n")
		flaggedSettings := writeScript(t, filepath.Join(binDir, "flagged-env-settings"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-env-set-123\"\nexec env -u FOO claude --settings /tmp/corp.json \"$@\"\n")
		flaggedCodexArg := writeScript(t, filepath.Join(binDir, "flagged-env-codex-arg"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-env-codex-123\"\nexec env -u FOO codex -p corp \"$@\"\n")

		if got := wrapperEnvVars(nestedUnset); !got.isUnknown("ANTHROPIC_BASE_URL") || got.get("ANTHROPIC_BASE_URL") != "" {
			t.Fatalf("nested-env-unset = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		for _, p := range []string{nestedClear, flaggedChain, flaggedVarChain, flaggedShC} {
			got := wrapperEnvVars(p)
			for _, k := range []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
				if !got.isUnknown(k) {
					t.Fatalf("%s = %+v, want %s unknown", filepath.Base(p), got, k)
				}
			}
		}

		writeProfiles(t, []profileSpec{
			{"NestedUnset", nestedUnset, "claude", nil},
			{"NestedClear", nestedClear, "codex", nil},
			{"FlaggedChain", flaggedChain, "claude", nil},
			{"FlaggedVarChain", flaggedVarChain, "claude", nil},
			{"FlaggedShC", flaggedShC, "claude", nil},
			{"FlaggedSettings", flaggedSettings, "claude", nil},
			{"FlaggedCodexArg", flaggedCodexArg, "codex", nil},
		})
		for _, tc := range []struct{ engine, name string }{
			{"claude", "NestedUnset"},
			{"codex", "NestedClear"},
			{"claude", "FlaggedChain"},
			{"claude", "FlaggedVarChain"},
			{"claude", "FlaggedShC"},
			{"claude", "FlaggedSettings"},
			{"codex", "FlaggedCodexArg"},
		} {
			if ep, ok := ResolveSuggestionEndpoint(tc.engine, tc.name, ""); ok {
				t.Fatalf("ResolveSuggestionEndpoint(%q, %q) leaked key to %+v, want ok=false", tc.engine, tc.name, ep)
			}
		}
	})

	t.Run("Gate5 #2 bare tilde expansion and relative CLAUDE_CONFIG_DIR or CODEX_HOME", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		t.Setenv("PATH", binDir)

		// Bare "~" expands to os.UserHomeDir().
		if got := appendUniqueHome(nil, "~"); len(got) != 1 || got[0] != filepath.Clean(home) {
			t.Fatalf("appendUniqueHome(nil, \"~\") = %v, want [%q]", got, filepath.Clean(home))
		}

		// Put custom settings.json and config.toml directly under $HOME to verify
		// bare CLAUDE_CONFIG_DIR="~" / CODEX_HOME="~" are resolved and matched.
		if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8411"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = \"corp\"\n[model_providers.corp]\nbase_url = \"http://127.0.0.1:9411/v1\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Also create an unrelated home with matching gateway / custom env_key to
		// verify relative paths NEVER match unrelated homes either.
		otherClaude := filepath.Join(t.TempDir(), "other-claude")
		if err := os.MkdirAll(otherClaude, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherClaude, "settings.json"), []byte(`{"model":"other-model","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8412","ANTHROPIC_AUTH_TOKEN":"tok-other-123456"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		otherCodex := filepath.Join(t.TempDir(), "other-codex")
		if err := os.MkdirAll(otherCodex, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(otherCodex, "config.toml"), []byte("model_provider = \"corp\"\n[model_providers.corp]\nbase_url = \"http://127.0.0.1:9412/v1\"\nenv_key = \"CUSTOM_CODEX_KEY\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		tildeClaude := writeScript(t, filepath.Join(binDir, "tilde-claude"), "#!/bin/sh\nexport CLAUDE_CONFIG_DIR=\"~\"\nexport ANTHROPIC_API_KEY=\"sk-priv-tilde-ant-123\"\nexec claude \"$@\"\n")
		tildeCodex := writeScript(t, filepath.Join(binDir, "tilde-codex"), "#!/bin/sh\nexport CODEX_HOME=\"~\"\nexport OPENAI_API_KEY=\"sk-priv-tilde-oai-123\"\nexec codex \"$@\"\n")
		relClaude := writeScript(t, filepath.Join(binDir, "rel-claude"), "#!/bin/sh\nexport CLAUDE_CONFIG_DIR=\"./claude-corp\"\nexport ANTHROPIC_API_KEY=\"sk-priv-rel-ant-123\"\nexec claude \"$@\"\n")
		relClaudeMerge := writeScript(t, filepath.Join(binDir, "rel-claude-merge"), "#!/bin/sh\nexport CLAUDE_CONFIG_DIR=\"./claude-corp\"\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8412\"\nexport ANTHROPIC_SMALL_FAST_MODEL=\"wrap-model\"\nexec claude \"$@\"\n")
		relCodex := writeScript(t, filepath.Join(binDir, "rel-codex"), "#!/bin/sh\nexport CODEX_HOME=\"./codex-corp\"\nexport OPENAI_API_KEY=\"sk-priv-rel-oai-123\"\nexport CUSTOM_CODEX_KEY=\"sk-priv-rel-custom-123\"\nexec codex \"$@\"\n")

		writeProfiles(t, []profileSpec{
			{"TildeClaude", tildeClaude, "claude", nil},
			{"TildeCodex", tildeCodex, "codex", nil},
			{"RelClaude", relClaude, "claude", nil},
			{"RelClaudeMerge", relClaudeMerge, "claude", nil},
			{"RelCodex", relCodex, "codex", nil},
		})

		if ep, ok := ResolveSuggestionEndpoint("claude", "TildeClaude", ""); ok {
			t.Fatalf("CLAUDE_CONFIG_DIR=~ defaulted to %+v over $HOME/settings.json custom base_url", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "TildeCodex", ""); ok {
			t.Fatalf("CODEX_HOME=~ defaulted to %+v over $HOME/config.toml custom provider", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("claude", "RelClaude", ""); ok {
			t.Fatalf("relative CLAUDE_CONFIG_DIR defaulted to %+v, want ok=false", ep)
		}
		if ep, ok := ResolveSuggestionEndpoint("codex", "RelCodex", otherCodex); ok {
			t.Fatalf("relative CODEX_HOME defaulted or merged into otherCodex: %+v, want ok=false", ep)
		}
		// Relative CLAUDE_CONFIG_DIR must NOT merge wrapper fields onto otherClaude.
		ep, ok := ResolveSuggestionEndpoint("claude", "RelClaudeMerge", otherClaude)
		if !ok || ep.Model != "other-model" || ep.AuthToken != "tok-other-123456" {
			t.Fatalf("relative CLAUDE_CONFIG_DIR merged wrapper into otherClaude: (%v, %+v)", ok, ep)
		}
	})

	t.Run("R41 #1 catalog-named inner wrappers non-package scripts and opaque shell env mutators", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		outerDir := filepath.Join(home, "bin-outer")
		wrapDir := filepath.Join(home, "bin-wrappers")
		innerDir := filepath.Join(home, "bin-inner")
		pyDir := filepath.Join(home, "bin-py")
		pkgDir := filepath.Join(home, "bin-pkg")

		// Catalog-named inner wrappers ("claude" and "codex") in innerDir.
		innerClaude := writeScript(t, filepath.Join(innerDir, "claude"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8421\"\nexec /usr/local/bin/real-claude \"$@\"\n")
		innerCodex := writeScript(t, filepath.Join(innerDir, "codex"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:9421/v1\"\nexec /usr/local/bin/real-codex \"$@\"\n")

		// Outer wrappers named "claude" / "codex" in outerDir that invoke bare "claude" / "codex" on PATH.
		outerSameNameClaude := writeScript(t, filepath.Join(outerDir, "claude"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-selfname-ant-123\"\nexec claude \"$@\"\n")
		outerSameNameCodex := writeScript(t, filepath.Join(outerDir, "codex"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-selfname-oai-123\"\nexec codex \"$@\"\n")
		outerExplicitPath := writeScript(t, filepath.Join(wrapDir, "wrap-explicit-claude"), fmt.Sprintf("#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-exp-ant-123\"\nexec %q \"$@\"\n", innerClaude))

		// Python non-package #! script named "claude" in pyDir.
		writeScript(t, filepath.Join(pyDir, "claude"), "#!/usr/bin/env python3\nimport os\nos.environ['ANTHROPIC_BASE_URL'] = 'http://127.0.0.1:8422'\n")
		outerPyTarget := writeScript(t, filepath.Join(wrapDir, "wrap-py-claude"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-py-ant-123\"\nexec claude \"$@\"\n")

		// Official npm package symlink in pkgDir must NOT be treated as a custom wrapper.
		officialEntry := writeScript(t, filepath.Join(home, "lib", "node_modules", "@anthropic-ai", "claude-code", "cli.js"), "#!/usr/bin/env node\nconsole.log('official')\n")
		if err := os.MkdirAll(pkgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(officialEntry, filepath.Join(pkgDir, "claude")); err != nil {
			t.Fatal(err)
		}
		outerPkgTarget := writeScript(t, filepath.Join(wrapDir, "wrap-pkg-claude"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-official-pkg-ant-123\"\nexec claude \"$@\"\n")

		// Opaque shell env mutators: source, ., eval, exec -c, exec -a, := and = param-assign.
		srcWrap := writeScript(t, filepath.Join(wrapDir, "wrap-source"), "#!/bin/sh\nsource /tmp/corp.env\nexport ANTHROPIC_API_KEY=\"sk-priv-src-123\"\nexec claude \"$@\"\n")
		dotWrap := writeScript(t, filepath.Join(wrapDir, "wrap-dot"), "#!/bin/sh\n. /tmp/corp.env\nexport ANTHROPIC_API_KEY=\"sk-priv-dot-123\"\nexec claude \"$@\"\n")
		evalWrap := writeScript(t, filepath.Join(wrapDir, "wrap-eval"), "#!/bin/sh\neval \"export ANTHROPIC_BASE_URL=http://127.0.0.1:8423\"\nexport ANTHROPIC_API_KEY=\"sk-priv-eval-123\"\nexec claude \"$@\"\n")
		execCWrap := writeScript(t, filepath.Join(wrapDir, "wrap-exec-c"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-execc-123\"\nexec -c claude \"$@\"\n")
		execAWrap := writeScript(t, filepath.Join(wrapDir, "wrap-exec-a"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-execa-123\"\nexec -a corp-claude claude \"$@\"\n")
		paramColonEq := writeScript(t, filepath.Join(wrapDir, "wrap-param-coloneq"), "#!/bin/sh\n: \"${ANTHROPIC_BASE_URL:=http://127.0.0.1:8424}\"\nexport ANTHROPIC_API_KEY=\"sk-priv-coloneq-123\"\nexec claude \"$@\"\n")
		paramEq := writeScript(t, filepath.Join(wrapDir, "wrap-param-eq"), "#!/bin/sh\n: ${OPENAI_BASE_URL=http://127.0.0.1:9424/v1}\nexport OPENAI_API_KEY=\"sk-priv-eq-123\"\nexec codex \"$@\"\n")
		singleQuotedComment := writeScript(t, filepath.Join(wrapDir, "wrap-benign-quote"), "#!/bin/sh\n# : \"${ANTHROPIC_BASE_URL:=http://127.0.0.1:8425}\"\necho '${ANTHROPIC_BASE_URL:=ignored}'\nexport ANTHROPIC_API_KEY=\"sk-official-benign-123\"\nexec claude \"$@\"\n")

		// Verify outerDir:innerDir finds catalog-named inner wrappers as "chain".
		t.Setenv("PATH", outerDir+string(os.PathListSeparator)+innerDir)
		_ = innerCodex
		for _, p := range []string{outerSameNameClaude, outerSameNameCodex, outerExplicitPath} {
			got := wrapperEnvVars(p)
			for _, k := range []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
				if !got.isUnknown(k) {
					t.Fatalf("%s = %+v, want %s unknown via catalog-named inner wrapper", filepath.Base(p), got, k)
				}
			}
		}

		writeProfiles(t, []profileSpec{
			{"SelfNameClaude", outerSameNameClaude, "claude", nil},
			{"SelfNameCodex", outerSameNameCodex, "codex", nil},
			{"ExplicitInnerClaude", outerExplicitPath, "claude", nil},
			{"PyClaude", outerPyTarget, "claude", nil},
			{"PkgClaude", outerPkgTarget, "claude", nil},
			{"SrcWrap", srcWrap, "claude", nil},
			{"DotWrap", dotWrap, "claude", nil},
			{"EvalWrap", evalWrap, "claude", nil},
			{"ExecCWrap", execCWrap, "claude", nil},
			{"ExecAWrap", execAWrap, "claude", nil},
			{"ParamColonEq", paramColonEq, "claude", nil},
			{"ParamEq", paramEq, "codex", nil},
			{"BenignQuote", singleQuotedComment, "claude", nil},
		})

		for _, tc := range []struct{ engine, name string }{
			{"claude", "SelfNameClaude"},
			{"codex", "SelfNameCodex"},
			{"claude", "ExplicitInnerClaude"},
		} {
			if ep, ok := ResolveSuggestionEndpoint(tc.engine, tc.name, ""); ok {
				t.Fatalf("ResolveSuggestionEndpoint(%q, %q) leaked key to %+v", tc.engine, tc.name, ep)
			}
		}

		// Non-package #! Python script named claude must mark routing vars unknown.
		t.Setenv("PATH", pyDir)
		if ep, ok := ResolveSuggestionEndpoint("claude", "PyClaude", ""); ok {
			t.Fatalf("non-package python claude script leaked key to %+v, want ok=false", ep)
		}

		// Official npm package symlink must still resolve official endpoint, while
		// opaque mutators (source/./eval/exec -c/exec -a/:= /=) must be rejected.
		t.Setenv("PATH", pkgDir)
		ep, ok := ResolveSuggestionEndpoint("claude", "PkgClaude", "")
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-official-pkg-ant-123" {
			t.Fatalf("official npm package symlink = (%v, %+v), want official Anthropic", ok, ep)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "BenignQuote", "")
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-official-benign-123" {
			t.Fatalf("single-quoted/commented := falsely blocked = (%v, %+v)", ok, ep)
		}
		for _, tc := range []struct{ engine, name string }{
			{"claude", "SrcWrap"},
			{"claude", "DotWrap"},
			{"claude", "EvalWrap"},
			{"claude", "ExecCWrap"},
			{"claude", "ExecAWrap"},
			{"claude", "ParamColonEq"},
			{"codex", "ParamEq"},
		} {
			if ep, ok := ResolveSuggestionEndpoint(tc.engine, tc.name, ""); ok {
				t.Fatalf("opaque mutator %s leaked key to %+v, want ok=false", tc.name, ep)
			}
		}
	})

	t.Run("R41 #2 codex default openai provider profiles openai_base_url and CLI args", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		t.Setenv("PATH", binDir)

		// 1) Omitted model_provider with [model_providers.openai] custom base_url.
		homeOpenAIOverride := filepath.Join(t.TempDir(), "codex-openai-override")
		if err := os.MkdirAll(homeOpenAIOverride, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeOpenAIOverride, "config.toml"), []byte(`
model = "corp-oai"

[model_providers.openai]
base_url = "http://127.0.0.1:9431/v1"
`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeOpenAIOverride, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-auth-should-not-default"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 2) Omitted model_provider with [model_providers.openai] custom base_url + custom env_key.
		homeOpenAIEnvKey := filepath.Join(t.TempDir(), "codex-openai-envkey")
		if err := os.MkdirAll(homeOpenAIEnvKey, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeOpenAIEnvKey, "config.toml"), []byte(`
model = "corp-oai-envkey"

[model_providers.openai]
base_url = "http://127.0.0.1:9432/v1"
env_key = "CUSTOM_CODEX_KEY"
`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 3) Top-level openai_base_url without model_provider.
		homeTopBaseURL := filepath.Join(t.TempDir(), "codex-top-baseurl")
		if err := os.MkdirAll(homeTopBaseURL, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeTopBaseURL, "config.toml"), []byte(`openai_base_url = "http://127.0.0.1:9433/v1"`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeTopBaseURL, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-auth-top-baseurl"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 4) Active profile in config.toml selecting custom provider.
		homeProfile := filepath.Join(t.TempDir(), "codex-profile")
		if err := os.MkdirAll(homeProfile, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeProfile, "config.toml"), []byte(`
profile = "corp"

[profiles.corp]
model = "corp-profile-model"
model_provider = "corp"

[model_providers.corp]
base_url = "http://127.0.0.1:9434/v1"
env_key = "CUSTOM_CODEX_KEY"
`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 5) Active profile setting openai_base_url directly.
		homeProfileBaseURL := filepath.Join(t.TempDir(), "codex-profile-baseurl")
		if err := os.MkdirAll(homeProfileBaseURL, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeProfileBaseURL, "config.toml"), []byte(`
profile = "corp"

[profiles.corp]
openai_base_url = "http://127.0.0.1:9435/v1"
`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homeProfileBaseURL, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-auth-profile-baseurl"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 6) Plain official Codex home with auth.json (for CLI arg override checks).
		homePlainAuth := filepath.Join(t.TempDir(), "codex-plain-auth")
		if err := os.MkdirAll(homePlainAuth, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(homePlainAuth, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-plain-auth-123456"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		wrapBareKey := writeScript(t, filepath.Join(binDir, "codex-bare"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-bare-123456\"\nexec codex \"$@\"\n")
		wrapEnvKey := writeScript(t, filepath.Join(binDir, "codex-envkey"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-bare-123456\"\nexport CUSTOM_CODEX_KEY=\"sk-wrap-custom-envkey-123\"\nexec codex \"$@\"\n")
		wrapCliConfig := writeScript(t, filepath.Join(binDir, "codex-cli-c"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-cli-c-123\"\nexec codex -c model_provider=corp \"$@\"\n")
		wrapCliConfigNested := writeScript(t, filepath.Join(binDir, "codex-cli-c-nested"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-cli-cn-123\"\nexec codex --config=model_providers.openai.base_url=http://127.0.0.1:9436/v1 \"$@\"\n")
		wrapCliProfile := writeScript(t, filepath.Join(binDir, "codex-cli-p"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-cli-p-123\"\nexec codex -p corp \"$@\"\n")
		wrapCliWithExplicitBase := writeScript(t, filepath.Join(binDir, "codex-cli-p-explicit"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:9437/v1\"\nexport OPENAI_API_KEY=\"sk-wrap-cli-explicit-123\"\nexec codex -p corp \"$@\"\n")
		wrapCliBenignModel := writeScript(t, filepath.Join(binDir, "codex-cli-model"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-cli-model-123\"\nexec codex -c model=gpt-5 \"$@\"\n")
		dummyBin := writeScript(t, filepath.Join(binDir, "codex-bin"), "\x7fELFdummy")

		writeProfiles(t, []profileSpec{
			{"CodexBare", wrapBareKey, "codex", nil},
			{"CodexEnvKey", wrapEnvKey, "codex", nil},
			{"CodexCliC", wrapCliConfig, "codex", nil},
			{"CodexCliCNested", wrapCliConfigNested, "codex", nil},
			{"CodexCliP", wrapCliProfile, "codex", nil},
			{"CodexCliPExplicit", wrapCliWithExplicitBase, "codex", nil},
			{"CodexCliModel", wrapCliBenignModel, "codex", nil},
			{"CodexArgsProfile", dummyBin, "codex", []string{"--profile", "corp"}},
			{"CodexArgsConfig", dummyBin, "codex", []string{"-c", "openai_base_url=\"http://127.0.0.1:9438/v1\""}},
			{"CodexArgsConfigProfile", dummyBin, "codex", []string{"--config", "profile=corp"}},
		})

		// None of these custom config.toml forms may default auth.json or bare wrapper key to public OpenAI.
		for _, h := range []string{homeOpenAIOverride, homeTopBaseURL, homeProfileBaseURL} {
			if ep, ok := ResolveSuggestionEndpoint("codex", "", h); ok {
				t.Fatalf("custom config.toml home %s leaked auth.json to %+v", filepath.Base(h), ep)
			}
			if ep, ok := ResolveSuggestionEndpoint("codex", "CodexBare", h); ok {
				t.Fatalf("custom config.toml home %s leaked wrapper key to %+v", filepath.Base(h), ep)
			}
		}

		// Custom env_key under [model_providers.openai] and active [profiles.corp] route strictly to their custom base_url.
		ep, ok := ResolveSuggestionEndpoint("codex", "CodexEnvKey", homeOpenAIEnvKey)
		if !ok || ep.URL != "http://127.0.0.1:9432/v1/chat/completions" || ep.APIKey != "sk-wrap-custom-envkey-123" || ep.Model != "corp-oai-envkey" {
			t.Fatalf("[model_providers.openai] env_key = (%v, %+v), want 9432", ok, ep)
		}
		ep, ok = ResolveSuggestionEndpoint("codex", "CodexEnvKey", homeProfile)
		if !ok || ep.URL != "http://127.0.0.1:9434/v1/chat/completions" || ep.APIKey != "sk-wrap-custom-envkey-123" || ep.Model != "corp-profile-model" {
			t.Fatalf("[profiles.corp] = (%v, %+v), want 9434", ok, ep)
		}

		// CLI -c/--config and -p/--profile in wrapper handoff args and p.Args block official default.
		for _, name := range []string{"CodexCliC", "CodexCliCNested", "CodexCliP", "CodexArgsProfile", "CodexArgsConfig", "CodexArgsConfigProfile"} {
			if ep, ok := ResolveSuggestionEndpoint("codex", name, homePlainAuth); ok {
				t.Fatalf("profile %s with Codex CLI routing override defaulted to %+v, want ok=false", name, ep)
			}
		}

		// Explicit static OPENAI_BASE_URL still succeeds alongside -p, and benign -c model=gpt-5 still allows official.
		ep, ok = ResolveSuggestionEndpoint("codex", "CodexCliPExplicit", homePlainAuth)
		if !ok || ep.URL != "http://127.0.0.1:9437/v1/chat/completions" || ep.APIKey != "sk-wrap-cli-explicit-123" {
			t.Fatalf("CodexCliPExplicit = (%v, %+v), want explicit 9437", ok, ep)
		}
		ep, ok = ResolveSuggestionEndpoint("codex", "CodexCliModel", "")
		if !ok || ep.URL != officialOpenAIChatEndpointURL || ep.APIKey != "sk-wrap-cli-model-123" {
			t.Fatalf("benign -c model=gpt-5 = (%v, %+v), want official OpenAI", ok, ep)
		}
	})

	t.Run("R41 #3 settings.local.json --settings CLI flag and process BASE_URL", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		t.Setenv("PATH", binDir)

		// 1) settings.local.json overrides settings.json per key (and works standalone).
		localOnlyHome := filepath.Join(t.TempDir(), "claude-local-only")
		if err := os.MkdirAll(localOnlyHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localOnlyHome, "settings.local.json"), []byte(`{"model":"local-haiku","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8441","ANTHROPIC_AUTH_TOKEN":"tok-local-only-123"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok := ResolveSuggestionEndpoint("claude", "", localOnlyHome)
		if !ok || ep.URL != "http://127.0.0.1:8441/v1/messages" || ep.AuthToken != "tok-local-only-123" || ep.Model != "local-haiku" {
			t.Fatalf("settings.local.json standalone = (%v, %+v)", ok, ep)
		}

		mergedHome := filepath.Join(t.TempDir(), "claude-merged")
		if err := os.MkdirAll(mergedHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mergedHome, "settings.json"), []byte(`{"model":"base-model","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8442","ANTHROPIC_AUTH_TOKEN":"tok-base-123"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mergedHome, "settings.local.json"), []byte(`{"model":"override-model","env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8443"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "", mergedHome)
		if !ok || ep.URL != "http://127.0.0.1:8443/v1/messages" || ep.AuthToken != "tok-base-123" || ep.Model != "override-model" {
			t.Fatalf("settings.local.json override = (%v, %+v)", ok, ep)
		}

		// settings.local.json custom base_url (no key) blocks bare wrapper ANTHROPIC_API_KEY.
		localCustomNoKey := filepath.Join(t.TempDir(), "claude-local-custom-nokey")
		if err := os.MkdirAll(localCustomNoKey, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCustomNoKey, "settings.local.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:8444"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		bareSettingsHome := filepath.Join(t.TempDir(), "claude-bare-settings")
		if err := os.MkdirAll(bareSettingsHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bareSettingsHome, "settings.json"), []byte(`{"env":{"ANTHROPIC_API_KEY":"sk-settings-bare-123"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		wrapBareAnt := writeScript(t, filepath.Join(binDir, "wrap-bare-ant"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-wrap-bare-ant-123\"\nexec claude \"$@\"\n")
		wrapSettingsFlag := writeScript(t, filepath.Join(binDir, "wrap-settings-flag"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-wrap-settings-123\"\nexec claude --settings /tmp/corp.json \"$@\"\n")
		wrapSettingsEq := writeScript(t, filepath.Join(binDir, "wrap-settings-eq"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-wrap-settings-eq-123\"\nexec claude --settings=/tmp/corp.json \"$@\"\n")
		wrapBareOAI := writeScript(t, filepath.Join(binDir, "wrap-bare-oai"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-wrap-bare-oai-123\"\nexec codex \"$@\"\n")
		dummyClaudeBin := writeScript(t, filepath.Join(binDir, "claude-bin"), "\x7fELFdummy")

		writeProfiles(t, []profileSpec{
			{"WrapBareAnt", wrapBareAnt, "claude", nil},
			{"WrapSettingsFlag", wrapSettingsFlag, "claude", nil},
			{"WrapSettingsEq", wrapSettingsEq, "claude", nil},
			{"ArgsSettings", dummyClaudeBin, "claude", []string{"--settings", "/tmp/corp.json"}},
			{"ArgsSettingsEq", dummyClaudeBin, "claude", []string{"--settings=/tmp/corp.json"}},
			{"WrapBareOAI", wrapBareOAI, "codex", nil},
		})

		if ep, ok := ResolveSuggestionEndpoint("claude", "WrapBareAnt", localCustomNoKey); ok {
			t.Fatalf("wrapper bare key defaulted to %+v over settings.local.json custom base_url", ep)
		}

		// 2) --settings in wrapper handoff args and p.Args blocks official default across wrapper/settings/process env.
		for _, name := range []string{"WrapSettingsFlag", "WrapSettingsEq", "ArgsSettings", "ArgsSettingsEq"} {
			if ep, ok := ResolveSuggestionEndpoint("claude", name, bareSettingsHome); ok {
				t.Fatalf("--settings profile %s leaked bare key to %+v, want ok=false", name, ep)
			}
		}

		// 3) Process os.Getenv("ANTHROPIC_BASE_URL") non-official or invalid blocks bare keys from wrapper and settings.json.
		for _, badBase := range []string{"http://127.0.0.1:8445", "://invalid-url"} {
			t.Setenv("ANTHROPIC_BASE_URL", badBase)
			if ep, ok := ResolveSuggestionEndpoint("claude", "WrapBareAnt", ""); ok {
				t.Fatalf("process ANTHROPIC_BASE_URL=%q allowed wrapper bare key default to %+v", badBase, ep)
			}
			if ep, ok := ResolveSuggestionEndpoint("claude", "", bareSettingsHome); ok {
				t.Fatalf("process ANTHROPIC_BASE_URL=%q allowed settings.json bare key default to %+v", badBase, ep)
			}
		}
		// Explicit official process ANTHROPIC_BASE_URL still allows official resolution.
		t.Setenv("ANTHROPIC_BASE_URL", "https://api.anthropic.com")
		ep, ok = ResolveSuggestionEndpoint("claude", "", bareSettingsHome)
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-settings-bare-123" {
			t.Fatalf("official process ANTHROPIC_BASE_URL blocked settings.json: (%v, %+v)", ok, ep)
		}
		t.Setenv("ANTHROPIC_BASE_URL", "")

		// 4) Process os.Getenv("OPENAI_BASE_URL") non-official or invalid blocks bare keys from wrapper and auth.json.
		codexAuthHome := filepath.Join(t.TempDir(), "codex-auth-env-check")
		if err := os.MkdirAll(codexAuthHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexAuthHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-auth-bare-123"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, badBase := range []string{"http://127.0.0.1:9445/v1", "://invalid-url"} {
			t.Setenv("OPENAI_BASE_URL", badBase)
			if ep, ok := ResolveSuggestionEndpoint("codex", "WrapBareOAI", ""); ok {
				t.Fatalf("process OPENAI_BASE_URL=%q allowed wrapper bare key default to %+v", badBase, ep)
			}
			if ep, ok := ResolveSuggestionEndpoint("codex", "", codexAuthHome); ok {
				t.Fatalf("process OPENAI_BASE_URL=%q allowed auth.json bare key default to %+v", badBase, ep)
			}
		}
		// Explicit official process OPENAI_BASE_URL still allows official resolution.
		t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")
		ep, ok = ResolveSuggestionEndpoint("codex", "", codexAuthHome)
		if !ok || ep.URL != officialOpenAIChatEndpointURL || ep.APIKey != "sk-auth-bare-123" {
			t.Fatalf("official process OPENAI_BASE_URL blocked auth.json: (%v, %+v)", ok, ep)
		}
	})
}

func TestReplySuggestionHardeningStage43Delta(t *testing.T) {
	type profileSpec struct {
		name   string
		cmd    string
		engine string
		args   []string
	}
	writeProfiles := func(t *testing.T, specs []profileSpec) {
		t.Helper()
		home := os.Getenv("HOME")
		cfgDir := filepath.Join(home, ".config", "loom")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		type cfgEntry struct {
			Name    string   `json:"name"`
			Command string   `json:"command"`
			Engine  string   `json:"engine"`
			Args    []string `json:"args,omitempty"`
		}
		type cfgDoc struct {
			Version  int        `json:"version"`
			Profiles []cfgEntry `json:"profiles"`
		}
		doc := cfgDoc{Version: 1}
		for _, s := range specs {
			doc.Profiles = append(doc.Profiles, cfgEntry{
				Name:    s.name,
				Command: s.cmd,
				Engine:  s.engine,
				Args:    s.args,
			})
		}
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(cfgDir, "config.json")
		if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
		profileClearConfiguredCache(cfgPath)
	}
	writeScript := func(t *testing.T, path, body string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("step 2 and step 3 block official default when wrapper sets custom invalid or unknown BASE_URL", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		t.Setenv("PATH", binDir)

		// Claude homes: bare settings.json key, and official-URL-only settings.json (no key).
		claudeBareHome := filepath.Join(t.TempDir(), "claude-bare")
		if err := os.MkdirAll(claudeBareHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeBareHome, "settings.json"), []byte(`{"env":{"ANTHROPIC_API_KEY":"sk-settings-bare-ant-123"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		claudeOfficialURLOnlyHome := filepath.Join(t.TempDir(), "claude-official-url-only")
		if err := os.MkdirAll(claudeOfficialURLOnlyHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeOfficialURLOnlyHome, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://api.anthropic.com"}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Codex homes: bare auth.json key, and official [model_providers.openai] with custom env_key.
		codexBareHome := filepath.Join(t.TempDir(), "codex-bare")
		if err := os.MkdirAll(codexBareHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexBareHome, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-auth-bare-oai-123"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		codexOfficialEnvKeyHome := filepath.Join(t.TempDir(), "codex-official-envkey")
		if err := os.MkdirAll(codexOfficialEnvKeyHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(codexOfficialEnvKeyHome, "config.toml"), []byte("[model_providers.openai]\nenv_key = \"CUSTOM_CODEX_KEY\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		writeScript(t, filepath.Join(binDir, "inner-claude-gw"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8510\"\nexec claude \"$@\"\n")
		writeScript(t, filepath.Join(binDir, "inner-codex-gw"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:9510/v1\"\nexec codex \"$@\"\n")

		antCustom := writeScript(t, filepath.Join(binDir, "ant-custom"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8511\"\nexec claude \"$@\"\n")
		antInvalid := writeScript(t, filepath.Join(binDir, "ant-invalid"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"://invalid-url\"\nexec claude \"$@\"\n")
		antDynamic := writeScript(t, filepath.Join(binDir, "ant-dynamic"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"$(choose-gw)\"\nexec claude \"$@\"\n")
		antSource := writeScript(t, filepath.Join(binDir, "ant-source"), "#!/bin/sh\nsource /tmp/corp.env\nexec claude \"$@\"\n")
		antEval := writeScript(t, filepath.Join(binDir, "ant-eval"), "#!/bin/sh\neval \"export ANTHROPIC_BASE_URL=http://127.0.0.1:8512\"\nexec claude \"$@\"\n")
		antChain := writeScript(t, filepath.Join(binDir, "ant-chain"), "#!/bin/sh\nexec inner-claude-gw \"$@\"\n")
		antOfficial := writeScript(t, filepath.Join(binDir, "ant-official"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"https://api.anthropic.com\"\nexec claude \"$@\"\n")

		oaiCustom := writeScript(t, filepath.Join(binDir, "oai-custom"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:9511/v1\"\nexec codex \"$@\"\n")
		oaiInvalid := writeScript(t, filepath.Join(binDir, "oai-invalid"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"://invalid-url\"\nexec codex \"$@\"\n")
		oaiDynamic := writeScript(t, filepath.Join(binDir, "oai-dynamic"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"$(choose-gw)\"\nexec codex \"$@\"\n")
		oaiSource := writeScript(t, filepath.Join(binDir, "oai-source"), "#!/bin/sh\nsource /tmp/corp.env\nexec codex \"$@\"\n")
		oaiEval := writeScript(t, filepath.Join(binDir, "oai-eval"), "#!/bin/sh\neval \"export OPENAI_BASE_URL=http://127.0.0.1:9512/v1\"\nexec codex \"$@\"\n")
		oaiChain := writeScript(t, filepath.Join(binDir, "oai-chain"), "#!/bin/sh\nexec inner-codex-gw \"$@\"\n")
		oaiOfficial := writeScript(t, filepath.Join(binDir, "oai-official"), "#!/bin/sh\nexport OPENAI_BASE_URL=\"https://api.openai.com/v1\"\nexec codex \"$@\"\n")

		writeProfiles(t, []profileSpec{
			{"AntCustom", antCustom, "claude", nil},
			{"AntInvalid", antInvalid, "claude", nil},
			{"AntDynamic", antDynamic, "claude", nil},
			{"AntSource", antSource, "claude", nil},
			{"AntEval", antEval, "claude", nil},
			{"AntChain", antChain, "claude", nil},
			{"AntOfficial", antOfficial, "claude", nil},
			{"OAICustom", oaiCustom, "codex", nil},
			{"OAIInvalid", oaiInvalid, "codex", nil},
			{"OAIDynamic", oaiDynamic, "codex", nil},
			{"OAISource", oaiSource, "codex", nil},
			{"OAIEval", oaiEval, "codex", nil},
			{"OAIChain", oaiChain, "codex", nil},
			{"OAIOfficial", oaiOfficial, "codex", nil},
		})

		// Anthropic Step 2 (bare settings.json key) must be blocked for custom/invalid/unknown wrapper BASE_URL.
		for _, name := range []string{"AntCustom", "AntInvalid", "AntDynamic", "AntSource", "AntEval", "AntChain"} {
			if ep, ok := ResolveSuggestionEndpoint("claude", name, claudeBareHome); ok {
				t.Fatalf("Anthropic Step 2 leaked bare settings.json key for %s: %+v", name, ep)
			}
		}
		// Explicit official wrapper ANTHROPIC_BASE_URL still allows Step 1/2 official resolution.
		ep, ok := ResolveSuggestionEndpoint("claude", "AntOfficial", claudeBareHome)
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-settings-bare-ant-123" {
			t.Fatalf("AntOfficial with bare settings.json = (%v, %+v), want official Anthropic", ok, ep)
		}

		// Anthropic Step 3 (bare process env key) and Step 2 merge with official-URL-only settings.json
		// must also be blocked when wrapper sets custom/invalid/unknown ANTHROPIC_BASE_URL.
		t.Setenv("ANTHROPIC_API_KEY", "sk-env-bare-ant-123")
		for _, name := range []string{"AntCustom", "AntInvalid", "AntDynamic", "AntSource", "AntEval", "AntChain"} {
			if ep, ok := ResolveSuggestionEndpoint("claude", name, ""); ok {
				t.Fatalf("Anthropic Step 3 leaked bare process env key for %s: %+v", name, ep)
			}
			if ep, ok := ResolveSuggestionEndpoint("claude", name, claudeOfficialURLOnlyHome); ok {
				t.Fatalf("Anthropic Step 2 merge leaked bare process env key for %s: %+v", name, ep)
			}
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "AntOfficial", "")
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-env-bare-ant-123" {
			t.Fatalf("AntOfficial with bare process env = (%v, %+v), want official Anthropic", ok, ep)
		}
		// Explicit self-contained process env (both BASE_URL and API_KEY) still resolves.
		t.Setenv("ANTHROPIC_BASE_URL", "https://api.anthropic.com")
		ep, ok = ResolveSuggestionEndpoint("claude", "AntCustom", "")
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-env-bare-ant-123" {
			t.Fatalf("explicit process env ANTHROPIC_BASE_URL+API_KEY = (%v, %+v)", ok, ep)
		}
		t.Setenv("ANTHROPIC_BASE_URL", "")
		t.Setenv("ANTHROPIC_API_KEY", "")

		// OpenAI Step 2 (bare auth.json key & official config.toml env_key) must be blocked
		// for custom/invalid/unknown wrapper OPENAI_BASE_URL.
		t.Setenv("CUSTOM_CODEX_KEY", "sk-custom-official-envkey-123")
		for _, name := range []string{"OAICustom", "OAIInvalid", "OAIDynamic", "OAISource", "OAIEval", "OAIChain"} {
			if ep, ok := ResolveSuggestionEndpoint("codex", name, codexBareHome); ok {
				t.Fatalf("OpenAI Step 2 leaked bare auth.json key for %s: %+v", name, ep)
			}
			if ep, ok := ResolveSuggestionEndpoint("codex", name, codexOfficialEnvKeyHome); ok {
				t.Fatalf("OpenAI Step 2 leaked official config.toml env_key for %s: %+v", name, ep)
			}
		}
		ep, ok = ResolveSuggestionEndpoint("codex", "OAIOfficial", codexBareHome)
		if !ok || ep.URL != officialOpenAIChatEndpointURL || ep.APIKey != "sk-auth-bare-oai-123" {
			t.Fatalf("OAIOfficial with bare auth.json = (%v, %+v), want official OpenAI", ok, ep)
		}
		t.Setenv("CUSTOM_CODEX_KEY", "")

		// OpenAI Step 3 (bare process env key) must also be blocked when wrapper sets custom/invalid/unknown OPENAI_BASE_URL.
		t.Setenv("OPENAI_API_KEY", "sk-env-bare-oai-123")
		for _, name := range []string{"OAICustom", "OAIInvalid", "OAIDynamic", "OAISource", "OAIEval", "OAIChain"} {
			if ep, ok := ResolveSuggestionEndpoint("codex", name, ""); ok {
				t.Fatalf("OpenAI Step 3 leaked bare process env key for %s: %+v", name, ep)
			}
		}
		ep, ok = ResolveSuggestionEndpoint("codex", "OAIOfficial", "")
		if !ok || ep.URL != officialOpenAIChatEndpointURL || ep.APIKey != "sk-env-bare-oai-123" {
			t.Fatalf("OAIOfficial with bare process env = (%v, %+v), want official OpenAI", ok, ep)
		}
		t.Setenv("OPENAI_BASE_URL", "https://api.openai.com/v1")
		ep, ok = ResolveSuggestionEndpoint("codex", "OAICustom", "")
		if !ok || ep.URL != officialOpenAIChatEndpointURL || ep.APIKey != "sk-env-bare-oai-123" {
			t.Fatalf("explicit process env OPENAI_BASE_URL+API_KEY = (%v, %+v)", ok, ep)
		}
	})

	t.Run("scanEnvWithFlags peels all launcherWord forms including command sudo doas time nohup builtin", func(t *testing.T) {
		clearSuggestionEnv(t)
		home := os.Getenv("HOME")
		binDir := filepath.Join(home, "bin")
		t.Setenv("PATH", binDir)

		writeScript(t, filepath.Join(binDir, "inner-claude-gw"), "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8600\"\nexec claude \"$@\"\n")

		cmdPEnv := writeScript(t, filepath.Join(binDir, "cmd-p-env"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-cmdpenv-123\"\ncommand -p env ANTHROPIC_BASE_URL=\"http://127.0.0.1:8601\" claude \"$@\"\n")
		cmdPSettings := writeScript(t, filepath.Join(binDir, "cmd-p-settings"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-cmdpset-123\"\ncommand -p claude --settings /tmp/corp.json \"$@\"\n")
		cmdPCodexP := writeScript(t, filepath.Join(binDir, "cmd-p-codex-p"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-cmdpcodex-123\"\ncommand -p codex -p corp \"$@\"\n")
		cmdPChain := writeScript(t, filepath.Join(binDir, "cmd-p-chain"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-cmdpchain-123\"\ncommand -p inner-claude-gw \"$@\"\n")
		cmdVThenCmdP := writeScript(t, filepath.Join(binDir, "cmd-v-then-cmd-p"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-cmdv-123\"\ncommand -v claude >/dev/null && command -p env ANTHROPIC_BASE_URL=\"http://127.0.0.1:8602\" claude \"$@\"\n")
		cmdVBenign := writeScript(t, filepath.Join(binDir, "cmd-v-benign"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-official-cmdv-123\"\nif command -v sudo >/dev/null 2>&1 && command -V claude >/dev/null 2>&1 && command -pv inner-claude-gw >/dev/null 2>&1; then\n  exec claude \"$@\"\nfi\n")
		sudoEEnv := writeScript(t, filepath.Join(binDir, "sudo-e-env"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-sudoe-123\"\nsudo -E env ANTHROPIC_BASE_URL=\"http://127.0.0.1:8603\" claude \"$@\"\n")
		sudoBare := writeScript(t, filepath.Join(binDir, "sudo-bare"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-sudobare-123\"\nsudo claude \"$@\"\n")
		execSudoBare := writeScript(t, filepath.Join(binDir, "exec-sudo-bare"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-execsudo-123\"\nexec sudo claude \"$@\"\n")
		sudoClusterArg := writeScript(t, filepath.Join(binDir, "sudo-cluster-arg"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-sudocluster-123\"\nsudo -Eu alice codex -p corp \"$@\"\n")
		doasBare := writeScript(t, filepath.Join(binDir, "doas-bare"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-doasbare-123\"\ndoas codex \"$@\"\n")
		doasUSettings := writeScript(t, filepath.Join(binDir, "doas-u-settings"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-doasu-123\"\ndoas -u root claude --settings /tmp/corp.json \"$@\"\n")
		timePSettings := writeScript(t, filepath.Join(binDir, "time-p-settings"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-timepset-123\"\ntime -p claude --settings /tmp/corp.json \"$@\"\n")
		timePEnv := writeScript(t, filepath.Join(binDir, "time-p-env"), "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-timepenv-123\"\ntime -p env OPENAI_BASE_URL=\"http://127.0.0.1:9601/v1\" codex \"$@\"\n")
		nohupDashEnv := writeScript(t, filepath.Join(binDir, "nohup-dash-env"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-nohup-123\"\nnohup -- env ANTHROPIC_BASE_URL=\"http://127.0.0.1:8604\" claude \"$@\"\n")
		builtinEval := writeScript(t, filepath.Join(binDir, "builtin-eval"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-builtineval-123\"\nbuiltin -- eval \"export ANTHROPIC_BASE_URL=http://127.0.0.1:8605\"\nexec claude \"$@\"\n")
		builtinExecSet := writeScript(t, filepath.Join(binDir, "builtin-exec-set"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-builtinexec-123\"\nbuiltin -- exec claude --settings /tmp/corp.json \"$@\"\n")
		leadingAssignCmdP := writeScript(t, filepath.Join(binDir, "leading-assign-cmdp"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-leadcmdp-123\"\nANTHROPIC_BASE_URL=\"http://127.0.0.1:8606\" command -p claude \"$@\"\n")
		preFlagEnvAssign := writeScript(t, filepath.Join(binDir, "preflag-env-assign"), "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-preflag-123\"\nexec env ANTHROPIC_BASE_URL=\"http://127.0.0.1:8607\" env -u FOO claude \"$@\"\n")
		unflaggedExecEnv := writeScript(t, filepath.Join(binDir, "unflagged-exec-env"), "#!/bin/sh\nexec env ANTHROPIC_BASE_URL=\"http://127.0.0.1:8608\" ANTHROPIC_AUTH_TOKEN=\"tok-unflagged-123\" claude \"$@\"\n")

		// Direct wrapperEnvVars state checks.
		if got := wrapperEnvVars(cmdPEnv); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("cmd-p-env = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(cmdPSettings); !got.claudeSettingsOverride || !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("cmd-p-settings = %+v, want claudeSettingsOverride and unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(cmdPCodexP); !got.codexRoutingArgs {
			t.Fatalf("cmd-p-codex-p = %+v, want codexRoutingArgs", got)
		}
		if got := wrapperEnvVars(cmdPChain); !got.isUnknown("ANTHROPIC_BASE_URL") || !got.isUnknown("CLAUDE_CONFIG_DIR") {
			t.Fatalf("cmd-p-chain = %+v, want all routing vars unknown", got)
		}
		if got := wrapperEnvVars(cmdVThenCmdP); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("cmd-v-then-cmd-p = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(sudoClusterArg); !got.isUnknown("OPENAI_BASE_URL") || !got.codexRoutingArgs {
			t.Fatalf("sudo-cluster-arg = %+v, want unknown OPENAI_BASE_URL and codexRoutingArgs", got)
		}
		if got := wrapperEnvVars(doasUSettings); !got.isUnknown("ANTHROPIC_BASE_URL") || !got.claudeSettingsOverride {
			t.Fatalf("doas-u-settings = %+v, want unknown ANTHROPIC_BASE_URL and claudeSettingsOverride", got)
		}
		if got := wrapperEnvVars(timePSettings); !got.claudeSettingsOverride || !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("time-p-settings = %+v, want claudeSettingsOverride and unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(timePEnv); !got.isUnknown("OPENAI_BASE_URL") {
			t.Fatalf("time-p-env = %+v, want unknown OPENAI_BASE_URL", got)
		}
		if got := wrapperEnvVars(nohupDashEnv); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("nohup-dash-env = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(builtinEval); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("builtin-eval = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(builtinExecSet); !got.claudeSettingsOverride || !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("builtin-exec-set = %+v, want claudeSettingsOverride and unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(leadingAssignCmdP); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("leading-assign-cmdp = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		if got := wrapperEnvVars(preFlagEnvAssign); !got.isUnknown("ANTHROPIC_BASE_URL") {
			t.Fatalf("preflag-env-assign = %+v, want unknown ANTHROPIC_BASE_URL", got)
		}
		for _, p := range []string{sudoEEnv, sudoBare, execSudoBare, doasBare} {
			got := wrapperEnvVars(p)
			for _, k := range []string{"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
				if !got.isUnknown(k) {
					t.Fatalf("%s = %+v, want %s marked unknown", filepath.Base(p), got, k)
				}
			}
		}

		writeProfiles(t, []profileSpec{
			{"CmdPEnv", cmdPEnv, "claude", nil},
			{"CmdPSettings", cmdPSettings, "claude", nil},
			{"CmdPCodexP", cmdPCodexP, "codex", nil},
			{"CmdPChain", cmdPChain, "claude", nil},
			{"CmdVThenCmdP", cmdVThenCmdP, "claude", nil},
			{"CmdVBenign", cmdVBenign, "claude", nil},
			{"SudoEEnv", sudoEEnv, "claude", nil},
			{"SudoBare", sudoBare, "claude", nil},
			{"ExecSudoBare", execSudoBare, "claude", nil},
			{"SudoClusterArg", sudoClusterArg, "codex", nil},
			{"DoasBare", doasBare, "codex", nil},
			{"DoasUSettings", doasUSettings, "claude", nil},
			{"TimePSettings", timePSettings, "claude", nil},
			{"TimePEnv", timePEnv, "codex", nil},
			{"NohupDashEnv", nohupDashEnv, "claude", nil},
			{"BuiltinEval", builtinEval, "claude", nil},
			{"BuiltinExecSet", builtinExecSet, "claude", nil},
			{"LeadingAssignCmdP", leadingAssignCmdP, "claude", nil},
			{"PreFlagEnvAssign", preFlagEnvAssign, "claude", nil},
			{"UnflaggedExecEnv", unflaggedExecEnv, "claude", nil},
		})

		for _, tc := range []struct{ engine, name string }{
			{"claude", "CmdPEnv"},
			{"claude", "CmdPSettings"},
			{"codex", "CmdPCodexP"},
			{"claude", "CmdPChain"},
			{"claude", "CmdVThenCmdP"},
			{"claude", "SudoEEnv"},
			{"claude", "SudoBare"},
			{"claude", "ExecSudoBare"},
			{"codex", "SudoClusterArg"},
			{"codex", "DoasBare"},
			{"claude", "DoasUSettings"},
			{"claude", "TimePSettings"},
			{"codex", "TimePEnv"},
			{"claude", "NohupDashEnv"},
			{"claude", "BuiltinEval"},
			{"claude", "BuiltinExecSet"},
			{"claude", "LeadingAssignCmdP"},
			{"claude", "PreFlagEnvAssign"},
		} {
			if ep, ok := ResolveSuggestionEndpoint(tc.engine, tc.name, ""); ok {
				t.Fatalf("ResolveSuggestionEndpoint(%q, %q) leaked key to %+v, want ok=false", tc.engine, tc.name, ep)
			}
		}

		// Positive regressions: query-only command -v/-V/-pv does NOT falsely poison
		// routing vars, and unflagged exec env still expands and resolves cleanly.
		ep, ok := ResolveSuggestionEndpoint("claude", "CmdVBenign", "")
		if !ok || ep.URL != officialAnthropicMessagesEndpointURL || ep.APIKey != "sk-official-cmdv-123" {
			t.Fatalf("CmdVBenign = (%v, %+v), want official Anthropic", ok, ep)
		}
		ep, ok = ResolveSuggestionEndpoint("claude", "UnflaggedExecEnv", "")
		if !ok || ep.URL != "http://127.0.0.1:8608/v1/messages" || ep.AuthToken != "tok-unflagged-123" {
			t.Fatalf("UnflaggedExecEnv = (%v, %+v), want custom 8608 endpoint", ok, ep)
		}
	})
}

func TestUnmanagedClaudeSettingsFileAndResolution(t *testing.T) {
	clearSuggestionEnv(t)
	home := os.Getenv("HOME")
	workDir := t.TempDir()

	liveSettings := filepath.Join(workDir, "live-gateway.json")
	if err := os.WriteFile(liveSettings, []byte(`{
		"model": "flagship-pro-v1",
		"env": {
			"ANTHROPIC_BASE_URL": "https://gateway.example.test",
			"ANTHROPIC_AUTH_TOKEN": "tok-live-settings-9999"
		}
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	otherSettings := filepath.Join(workDir, "other.json")
	if err := os.WriteFile(otherSettings, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Default ~/.claude/settings.json has a different endpoint to prove live --settings wins.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{
		"env": {
			"ANTHROPIC_BASE_URL": "https://fallback.example.test",
			"ANTHROPIC_API_KEY": "sk-fallback-11111111"
		}
	}`), 0600); err != nil {
		t.Fatal(err)
	}

	// 1. Deeper child claude process with relative --settings path and last flag winning.
	procs := []ForegroundProcess{
		{PID: 100, PPID: 1, Name: "claude", Argv: []string{"claude", "--settings", otherSettings}, CWD: workDir},
		{PID: 101, PPID: 100, Name: "claude", Argv: []string{"claude", "--settings", otherSettings, "--settings=live-gateway.json", "--", "--settings", otherSettings}, CWD: workDir},
	}
	gotPath := UnmanagedClaudeSettingsFile(procs, "")
	if gotPath != liveSettings {
		t.Fatalf("UnmanagedClaudeSettingsFile = %q, want %q", gotPath, liveSettings)
	}

	// 2. Inline JSON argument is ignored.
	inlineProcs := []ForegroundProcess{
		{PID: 200, PPID: 1, Name: "claude", Argv: []string{"claude", "--settings", `{"env":{"ANTHROPIC_BASE_URL":"https://inline.example.test"}}`}, CWD: workDir},
	}
	if got := UnmanagedClaudeSettingsFile(inlineProcs, workDir); got != "" {
		t.Fatalf("inline JSON --settings = %q, want empty", got)
	}

	// 3. ResolveSuggestionEndpointForRequest prioritizes validated live --settings file.
	ep, ok := ResolveSuggestionEndpointForRequest(SuggestionRequest{
		Engine:       "claude",
		SettingsFile: gotPath,
	})
	if !ok {
		t.Fatal("expected live --settings endpoint to resolve")
	}
	if ep.Kind != "anthropic" || ep.URL != "https://gateway.example.test/v1/messages" || ep.AuthToken != "tok-live-settings-9999" || ep.Model != "flagship-pro-v1" {
		t.Fatalf("resolved live endpoint = %+v", ep)
	}
}

func TestPredictorAutoFastModelDiscoveryThinkingFallbackAndNonCachedErrors(t *testing.T) {
	t.Run("fast model discovery picks fast tier with token boundaries and falls back on unusable", func(t *testing.T) {
		clearSuggestionEnv(t)
		var (
			modelsHits   atomic.Int32
			messagesHits atomic.Int32
			mu           sync.Mutex
			seenModels   []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				modelsHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				// Include gemini-2.5-pro (must NOT match "mini"), an embedding model (non-chat),
				// a fast model that fails, and a second fast model that succeeds.
				_, _ = w.Write([]byte(`{"data":[
					{"id":"gemini-2.5-pro"},
					{"id":"text-embedding-mini"},
					{"id":"acme-mini-v1"},
					{"id":"acme-flash-v1"},
					{"id":"flagship-pro-v1"}
				]}`))
			case "/v1/messages":
				messagesHits.Add(1)
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				seenModels = append(seenModels, payload.Model)
				mu.Unlock()
				if payload.Model == "acme-flash-v1" {
					// First fast model rejects; Predictor marks it unusable and falls back.
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"message":"model not enabled"}}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"继续跑集成测试"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "tok-auto-fast-123456")
		t.Setenv("ANTHROPIC_MODEL", "flagship-pro-v1")

		pred := NewPredictor(srv.Client())
		req1 := SuggestionRequest{
			CacheKey: "t1|s1|1",
			Engine:   "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "修复单测"},
				{Role: "assistant", Text: "已修复，是否继续跑集成测试？"},
			},
		}
		if got := pred.Suggest(context.Background(), req1); got != "继续跑集成测试" {
			t.Fatalf("first Suggest = %q, want %q", got, "继续跑集成测试")
		}
		// Next turn should reuse cached /v1/models and pick the next usable fast model (acme-mini-v1), NOT gemini-2.5-pro.
		req2 := req1
		req2.CacheKey = "t1|s1|2"
		if got := pred.Suggest(context.Background(), req2); got != "继续跑集成测试" {
			t.Fatalf("second Suggest = %q, want %q", got, "继续跑集成测试")
		}
		if modelsHits.Load() != 1 {
			t.Fatalf("/v1/models hits = %d, want 1 (cached)", modelsHits.Load())
		}
		mu.Lock()
		gotModels := append([]string(nil), seenModels...)
		mu.Unlock()
		// Turn 1 tried acme-flash-v1 (404) -> fell back to flagship-pro-v1; Turn 2 picked acme-mini-v1!
		wantModels := []string{"acme-flash-v1", "flagship-pro-v1", "acme-mini-v1"}
		if len(gotModels) != len(wantModels) {
			t.Fatalf("seenModels = %v, want %v", gotModels, wantModels)
		}
		for i := range wantModels {
			if gotModels[i] != wantModels[i] {
				t.Fatalf("seenModels[%d] = %q, want %q (all=%v)", i, gotModels[i], wantModels[i], gotModels)
			}
		}
		if IsFastSuggestionModel("gemini-2.5-pro") {
			t.Fatal("gemini-2.5-pro must NOT match fast-tier token 'mini'")
		}
		if IsFastSuggestionModel("text-embedding-mini") {
			t.Fatal("text-embedding-mini must NOT be classified as a fast chat model")
		}
	})

	t.Run("anthropic thinking disabled 400 fallback caches noThinking per gateway", func(t *testing.T) {
		clearSuggestionEnv(t)
		var (
			mu          sync.Mutex
			hasThinking []bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			_, withThinking := payload["thinking"]
			mu.Lock()
			hasThinking = append(hasThinking, withThinking)
			mu.Unlock()
			if withThinking {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"unknown parameter: thinking"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"运行全量测试"}]}`))
		}))
		defer srv.Close()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-thinking-123456")
		t.Setenv("ANTHROPIC_SMALL_FAST_MODEL", "claude-haiku-4-5")

		pred := NewPredictor(srv.Client())
		req := SuggestionRequest{
			CacheKey: "t-think|s1|1",
			Engine:   "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "检查改动"},
				{Role: "assistant", Text: "检查完毕，是否运行全量测试？"},
			},
		}
		if got := pred.Suggest(context.Background(), req); got != "运行全量测试" {
			t.Fatalf("first Suggest = %q, want %q", got, "运行全量测试")
		}
		// Second uncached turn must remember noThinking and skip the 400 retry.
		req.CacheKey = "t-think|s1|2"
		if got := pred.Suggest(context.Background(), req); got != "运行全量测试" {
			t.Fatalf("second Suggest = %q, want %q", got, "运行全量测试")
		}
		mu.Lock()
		got := append([]bool(nil), hasThinking...)
		mu.Unlock()
		want := []bool{true, false, false}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("thinking flags = %v, want %v", got, want)
		}
	})

	t.Run("timeout and 5xx errors are never cached", func(t *testing.T) {
		clearSuggestionEnv(t)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			switch calls.Add(1) {
			case 1:
				// Slow response triggers predictor timeout.
				select {
				case <-time.After(500 * time.Millisecond):
				case <-r.Context().Done():
				}
				return
			case 2:
				// Upstream 500 error.
				w.WriteHeader(http.StatusInternalServerError)
				return
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"推送分支并创建 PR"}]}`))
			}
		}))
		defer func() {
			srv.CloseClientConnections()
			srv.Close()
		}()

		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-timeout-123456")
		t.Setenv("ANTHROPIC_SMALL_FAST_MODEL", "claude-haiku-4-5")

		pred := NewPredictor(srv.Client())
		pred.timeout = 80 * time.Millisecond
		req := SuggestionRequest{
			CacheKey: "t-err|s1|1",
			Engine:   "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "修复完成"},
				{Role: "assistant", Text: "所有检查已通过，接下来推送分支吗？"},
			},
		}
		if got := pred.Suggest(context.Background(), req); got != "" {
			t.Fatalf("timed-out Suggest = %q, want empty", got)
		}
		if got := pred.Suggest(context.Background(), req); got != "" {
			t.Fatalf("500 Suggest = %q, want empty", got)
		}
		if got := pred.Suggest(context.Background(), req); got != "推送分支并创建 PR" {
			t.Fatalf("retry after timeout+500 = %q, want %q", got, "推送分支并创建 PR")
		}
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}
	})
}

func TestPredictorOverrideEndpointClearCacheListModelsAndTestEndpoint(t *testing.T) {
	t.Run("OverrideEndpoint bypasses resolve and /v1/models while keeping thinking+fallback and non-cached errors", func(t *testing.T) {
		clearSuggestionEnv(t)
		var (
			modelsHits   atomic.Int32
			messagesHits atomic.Int32
			mu           sync.Mutex
			seenModels   []string
			seenXAPIKey  string
			seenBearer   string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				modelsHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"acme-flash-v1"}]}`))
			case "/v1/messages":
				n := messagesHits.Add(1)
				var payload map[string]any
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				if m, ok := payload["model"].(string); ok {
					seenModels = append(seenModels, m)
				}
				seenXAPIKey = r.Header.Get("x-api-key")
				seenBearer = r.Header.Get("Authorization")
				mu.Unlock()
				if _, withThinking := payload["thinking"]; withThinking {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"thinking not supported"}}`))
					return
				}
				if n == 2 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"按这个方案继续实现"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		ep, err := BuildCustomSuggestionEndpoint("anthropic", srv.URL, "flagship-pro-v1", "sk-override-key-9999")
		if err != nil {
			t.Fatal(err)
		}
		if ep.APIKey != "sk-override-key-9999" || ep.AuthToken != "sk-override-key-9999" {
			t.Fatalf("anthropic custom endpoint must populate both APIKey and AuthToken: %+v", ep)
		}

		pred := NewPredictor(srv.Client())
		req := SuggestionRequest{
			CacheKey:         "t-ovr|s1|1|custom",
			Engine:           "codex", // Even for codex, OverrideEndpoint wins!
			OverrideEndpoint: &ep,
			Turns: []SuggestionTurn{
				{Role: "user", Text: "评估方案"},
				{Role: "assistant", Text: "方案清晰，需要开始实现吗？"},
			},
		}
		// First call: thinking 400 -> retry without thinking -> 502 (not cached!).
		if got := pred.Suggest(context.Background(), req); got != "" {
			t.Fatalf("502 call = %q, want empty", got)
		}
		// Second call: succeeds (no thinking because gateway cached noThinking, and 502 wasn't cached!).
		if got := pred.Suggest(context.Background(), req); got != "按这个方案继续实现" {
			t.Fatalf("retry after 502 = %q, want %q", got, "按这个方案继续实现")
		}
		// Third call hits LRU cache.
		if got := pred.Suggest(context.Background(), req); got != "按这个方案继续实现" {
			t.Fatalf("cached call = %q", got)
		}
		if modelsHits.Load() != 0 {
			t.Fatalf("OverrideEndpoint must NOT probe /v1/models, got %d hits", modelsHits.Load())
		}
		if messagesHits.Load() != 3 {
			t.Fatalf("messagesHits = %d, want 3 (400 thinking + 502 retry + 200 retry)", messagesHits.Load())
		}
		mu.Lock()
		if seenXAPIKey != "sk-override-key-9999" || seenBearer != "Bearer sk-override-key-9999" {
			t.Fatalf("headers = (x-api-key=%q, auth=%q)", seenXAPIKey, seenBearer)
		}
		for _, m := range seenModels {
			if m != "flagship-pro-v1" {
				t.Fatalf("OverrideEndpoint model = %q, want flagship-pro-v1", m)
			}
		}
		mu.Unlock()

		// ClearCache invalidates both LRU and gateway noThinking state.
		pred.ClearCache()
		if got := pred.Suggest(context.Background(), req); got != "按这个方案继续实现" {
			t.Fatalf("after ClearCache = %q", got)
		}
		if messagesHits.Load() != 5 {
			t.Fatalf("after ClearCache messagesHits = %d, want 5 (400 thinking again + 200 retry)", messagesHits.Load())
		}
	})

	t.Run("ListModels sorts fast-tier first, blocks redirects, and redacts upstream errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ok/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[
					{"id":"flagship-pro-v1"},
					{"id":"team/acme-flash-v1"},
					{"id":"acme-mini-v1"},
					{"id":"text-embedding-3-small"},
					{"id":"acme-flash-v1"},
					{"id":"claude-haiku-4-5"},
					{"id":"acme-flash-v1"}
				]}`))
			case "/redir/v1/models":
				http.Redirect(w, r, "https://other.example.test/v1/models", http.StatusFound)
			case "/err/v1/models":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid key sk-leakedsecret1234567890"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		pred := NewPredictor(srv.Client())

		epOK, err := BuildCustomSuggestionEndpoint("anthropic", srv.URL+"/ok", "", "sk-list-test-123456")
		if err != nil {
			t.Fatal(err)
		}
		models, rec, err := pred.ListModels(context.Background(), epOK, 2*time.Second)
		if err != nil {
			t.Fatalf("ListModels ok failed: %v", err)
		}
		want := []string{"claude-haiku-4-5", "acme-flash-v1", "team/acme-flash-v1", "acme-mini-v1", "flagship-pro-v1"}
		if len(models) != len(want) || rec != "claude-haiku-4-5" {
			t.Fatalf("ListModels = (%v, rec=%q), want (%v, claude-haiku-4-5)", models, rec, want)
		}
		for i := range want {
			if models[i] != want[i] {
				t.Fatalf("models[%d] = %q, want %q (all=%v)", i, models[i], want[i], models)
			}
		}

		epRedir, _ := BuildCustomSuggestionEndpoint("anthropic", srv.URL+"/redir", "", "sk-list-test-123456")
		if _, _, err := pred.ListModels(context.Background(), epRedir, 2*time.Second); err == nil || !strings.Contains(err.Error(), "302") {
			t.Fatalf("redirect ListModels err = %v, want 302 refusal", err)
		}

		epErr, _ := BuildCustomSuggestionEndpoint("anthropic", srv.URL+"/err", "", "sk-list-test-123456")
		_, _, err = pred.ListModels(context.Background(), epErr, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "sk-leakedsecret1234567890") {
			t.Fatalf("401 ListModels err = %v, want redacted 401", err)
		}
	})

	t.Run("TestEndpoint tests Anthropic and OpenAI endpoints cleanly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/messages":
				if r.Header.Get("x-api-key") != "sk-test-ant-1234" || r.Header.Get("Authorization") != "Bearer sk-test-ant-1234" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"先运行全部测试再提交"}]}`))
			case "/v1/chat/completions":
				if r.Header.Get("Authorization") != "Bearer sk-test-oai-1234" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Run all tests before committing"}}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		pred := NewPredictor(srv.Client())

		epAnt, err := BuildCustomSuggestionEndpoint("anthropic", srv.URL, "acme-flash-v1", "sk-test-ant-1234")
		if err != nil {
			t.Fatal(err)
		}
		got, ms, err := pred.TestEndpoint(context.Background(), epAnt)
		if err != nil || got != "先运行全部测试再提交" || ms < 0 {
			t.Fatalf("TestEndpoint anthropic = (%q, %d, %v)", got, ms, err)
		}

		epOAI, err := BuildCustomSuggestionEndpoint("openai", srv.URL, "acme-mini-v1", "sk-test-oai-1234")
		if err != nil {
			t.Fatal(err)
		}
		got, ms, err = pred.TestEndpoint(context.Background(), epOAI)
		if err != nil || got != "Run all tests before committing" || ms < 0 {
			t.Fatalf("TestEndpoint openai = (%q, %d, %v)", got, ms, err)
		}
	})

	t.Run("ValidateSuggestionBaseURL and CleanSuggestionBaseURL round-trip and reject unsafe URLs", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"ftp://gateway.example.test",
			"https://user:pass@gateway.example.test",
			"https://user@gateway.example.test",
			"https:///v1",
			"https://gateway.example.test/v1#frag",
			"https://gateway.example.test/v1#",
			"https://gateway.example.test/api?a=1#",
			"https://gateway.example.test/.",
			"https://gateway.example.test/v1/.",
			"https://gateway.example.test/v1/./x",
			"https://gateway.example.test/v1/%2e",
			"https://gateway.example.test/v1/%2E/x",
			"https://gateway.example.test/v1/../other",
			"https://gateway.example.test/v1/%2e%2e/other",
			"https://gateway.example.test/v1/..%2fother",
		} {
			if _, _, ok := ValidateSuggestionBaseURL(bad); ok {
				t.Fatalf("ValidateSuggestionBaseURL(%q) = ok, want false", bad)
			}
		}
		_, k1, ok1 := ValidateSuggestionBaseURL("https://GATEWAY.EXAMPLE.TEST:443/api/")
		_, k2, ok2 := ValidateSuggestionBaseURL("https://gateway.example.test/api")
		if !ok1 || !ok2 || k1 != k2 || k1 != "https://gateway.example.test/api" {
			t.Fatalf("normalized keys = (%q, %v) vs (%q, %v)", k1, ok1, k2, ok2)
		}

		// Escaped '?' (%3F) in path must never collide with RawQuery '?' in normKey or endpoint URL.
		_, kQuery, okQ := ValidateSuggestionBaseURL("https://gateway.example.test/api?tenant=good")
		_, kEscQ, okEQ := ValidateSuggestionBaseURL("https://gateway.example.test/api%3Ftenant=good")
		if !okQ || !okEQ || kQuery == kEscQ {
			t.Fatalf("query vs escaped-query normKeys collided: (%q, %v) vs (%q, %v)", kQuery, okQ, kEscQ, okEQ)
		}
		epQuery, ok := BuildSuggestionEndpointURL("anthropic", "https://gateway.example.test/api?tenant=good")
		if !ok || epQuery != "https://gateway.example.test/api/v1/messages?tenant=good" {
			t.Fatalf("epQuery = (%q, %v)", epQuery, ok)
		}
		epEscQ, ok := BuildSuggestionEndpointURL("anthropic", "https://gateway.example.test/api%3Ftenant=good")
		if !ok || epEscQ != "https://gateway.example.test/api%3Ftenant=good/v1/messages" {
			t.Fatalf("epEscQ = (%q, %v)", epEscQ, ok)
		}

		// Double-encoded '..' and encoded '#' must not double-decode or inject fragments when parsed by net/http.
		epDoubleDot, ok := BuildSuggestionEndpointURL("anthropic", "https://gateway.example.test/a/%252e%252e/b")
		if !ok || epDoubleDot != "https://gateway.example.test/a/%252e%252e/b/v1/messages" {
			t.Fatalf("epDoubleDot = (%q, %v)", epDoubleDot, ok)
		}
		reqDoubleDot, err := http.NewRequestWithContext(context.Background(), http.MethodPost, epDoubleDot, nil)
		if err != nil || reqDoubleDot.URL.EscapedPath() != "/a/%252e%252e/b/v1/messages" || reqDoubleDot.URL.Path != "/a/%2e%2e/b/v1/messages" {
			t.Fatalf("parsed double-dot req = (path=%q, escaped=%q, err=%v)", reqDoubleDot.URL.Path, reqDoubleDot.URL.EscapedPath(), err)
		}

		epEscHash, ok := BuildSuggestionEndpointURL("anthropic", "https://gateway.example.test/any-path%23")
		if !ok || epEscHash != "https://gateway.example.test/any-path%23/v1/messages" {
			t.Fatalf("epEscHash = (%q, %v)", epEscHash, ok)
		}
		reqEscHash, err := http.NewRequestWithContext(context.Background(), http.MethodPost, epEscHash, nil)
		if err != nil || reqEscHash.URL.Fragment != "" || reqEscHash.URL.EscapedPath() != "/any-path%23/v1/messages" {
			t.Fatalf("parsed escaped-hash req = (escaped=%q, frag=%q, err=%v)", reqEscHash.URL.EscapedPath(), reqEscHash.URL.Fragment, err)
		}

		// URL builders must clean paths consistently with ValidateSuggestionBaseURL even if invoked directly.
		if got, ok := buildAnthropicMessagesURL("https://gateway.example.test/v1/."); !ok || got != "https://gateway.example.test/v1/messages" {
			t.Fatalf("buildAnthropicMessagesURL(/v1/.) = (%q, %v)", got, ok)
		}
		if got, ok := buildOpenAIChatURL("https://gateway.example.test/."); !ok || got != "https://gateway.example.test/v1/chat/completions" {
			t.Fatalf("buildOpenAIChatURL(/.) = (%q, %v)", got, ok)
		}
		if got, _, ok := modelsURLFromEndpoint("https://gateway.example.test/any-path%23/v1/messages"); !ok || got != "https://gateway.example.test/any-path%23/v1/models" {
			t.Fatalf("modelsURLFromEndpoint(%%23) = (%q, %v)", got, ok)
		}
		if got, _, ok := modelsURLFromEndpoint("https://gateway.example.test/api%3Ftenant=good/v1/messages"); !ok || got != "https://gateway.example.test/api%3Ftenant=good/v1/models" {
			t.Fatalf("modelsURLFromEndpoint(%%3F) = (%q, %v)", got, ok)
		}

		for _, tc := range []struct {
			proto, endpoint, wantClean string
		}{
			{"anthropic", "https://gateway.example.test/v1/messages", "https://gateway.example.test"},
			{"anthropic", "https://gateway.example.test/proxy/v1/messages", "https://gateway.example.test/proxy"},
			{"anthropic", "https://gateway.example.test/api%3Ftenant=good/v1/messages", "https://gateway.example.test/api%3Ftenant=good"},
			{"anthropic", "https://gateway.example.test/any-path%23/v1/messages", "https://gateway.example.test/any-path%23"},
			{"openai", "https://gateway.example.test/v1/chat/completions", "https://gateway.example.test"},
			{"openai", "https://gateway.example.test/proxy/v1/chat/completions", "https://gateway.example.test/proxy/v1"},
			{"anthropic", "https://gateway.example.test/v1/v1/messages", "https://gateway.example.test/v1/v1/messages"},
		} {
			got := CleanSuggestionBaseURL(tc.proto, tc.endpoint)
			if got != tc.wantClean {
				t.Fatalf("CleanSuggestionBaseURL(%q, %q) = %q, want %q", tc.proto, tc.endpoint, got, tc.wantClean)
			}
			rebuilt, ok := BuildSuggestionEndpointURL(tc.proto, got)
			if !ok || rebuilt != tc.endpoint {
				t.Fatalf("round-trip (%q, %q) -> %q (ok=%v), want %q", tc.proto, got, rebuilt, ok, tc.endpoint)
			}
		}
	})

	t.Run("ListModels, doEndpointCall, and TestEndpoint redact literal endpoint APIKey and AuthToken", func(t *testing.T) {
		uuidKey := "550e8400-e29b-41d4-a716-446655440000"
		authTok := "tok-live-import-9f2a"

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/err/v1/models":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"unauthorized: ` + uuidKey + ` / ` + authTok + `"}}`))
			case "/err/v1/messages":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"bad credential ` + uuidKey + ` and ` + authTok + `"}}`))
			case "/echo/v1/messages":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Use key ` + uuidKey + ` now"}]}`))
			case "/echo-tok/v1/messages":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"Token ` + authTok + ` ok"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		pred := NewPredictor(srv.Client())
		epErr := SuggestionEndpoint{
			Kind:      "anthropic",
			URL:       srv.URL + "/err/v1/messages",
			Model:     "acme-flash-v1",
			APIKey:    uuidKey,
			AuthToken: authTok,
		}

		// ListModels 401 body must redact both UUID APIKey and single-case AuthToken.
		_, _, err := pred.ListModels(context.Background(), epErr, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "[REDACTED]") ||
			strings.Contains(err.Error(), uuidKey) || strings.Contains(err.Error(), authTok) {
			t.Fatalf("ListModels 401 leaked secret: %v", err)
		}

		// TestEndpoint 401 body must redact both UUID APIKey and AuthToken.
		_, _, err = pred.TestEndpoint(context.Background(), epErr)
		if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "[REDACTED]") ||
			strings.Contains(err.Error(), uuidKey) || strings.Contains(err.Error(), authTok) {
			t.Fatalf("TestEndpoint 401 leaked secret: %v", err)
		}

		// TestEndpoint 200 echoing APIKey or AuthToken in suggestion text must reject it.
		epEchoKey := epErr
		epEchoKey.URL = srv.URL + "/echo/v1/messages"
		got, _, err := pred.TestEndpoint(context.Background(), epEchoKey)
		if err != nil || got != "" {
			t.Fatalf("TestEndpoint echoing APIKey = (%q, %v), want empty", got, err)
		}
		epEchoTok := epErr
		epEchoTok.URL = srv.URL + "/echo-tok/v1/messages"
		got, _, err = pred.TestEndpoint(context.Background(), epEchoTok)
		if err != nil || got != "" {
			t.Fatalf("TestEndpoint echoing AuthToken = (%q, %v), want empty", got, err)
		}

		// Transport errors containing literal endpoint credentials must also be redacted.
		leakClient := &http.Client{
			Transport: suggestionRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("dial failed with %s and %s", uuidKey, authTok)
			}),
		}
		leakPred := NewPredictor(leakClient)
		_, _, err = leakPred.ListModels(context.Background(), epErr, 2*time.Second)
		if err == nil || !strings.Contains(err.Error(), "[REDACTED]") ||
			strings.Contains(err.Error(), uuidKey) || strings.Contains(err.Error(), authTok) {
			t.Fatalf("ListModels transport error leaked secret: %v", err)
		}
		_, _, err = leakPred.TestEndpoint(context.Background(), epErr)
		if err == nil || !strings.Contains(err.Error(), "[REDACTED]") ||
			strings.Contains(err.Error(), uuidKey) || strings.Contains(err.Error(), authTok) {
			t.Fatalf("TestEndpoint transport error leaked secret: %v", err)
		}
	})
}

type suggestionRoundTripFunc func(*http.Request) (*http.Response, error)

func (f suggestionRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPredictorClearCacheCancelsInFlightModelsProbeWithoutPoisoning(t *testing.T) {
	t.Run("ClearCache cancels blocked /v1/models probe and allows immediate rediscovery", func(t *testing.T) {
		clearSuggestionEnv(t)

		firstProbeStarted := make(chan struct{})
		firstProbeCanceled := make(chan struct{})
		var firstProbeOnce sync.Once
		var firstProbeCanceledOnce sync.Once
		var modelsHits atomic.Int32
		var mu sync.Mutex
		var seenModels []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				modelsHits.Add(1)
				if r.Header.Get("Authorization") == "Bearer tok-old-bad-123456" {
					firstProbeOnce.Do(func() { close(firstProbeStarted) })
					<-r.Context().Done()
					firstProbeCanceledOnce.Do(func() { close(firstProbeCanceled) })
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"acme-flash-v1"},{"id":"flagship-pro-v1"}]}`))
			case "/v1/messages":
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				seenModels = append(seenModels, payload.Model)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"继续跑回归测试"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		var epMu sync.Mutex
		currentToken := "tok-old-bad-123456"

		pred := NewPredictor(srv.Client())
		pred.timeout = 5 * time.Second
		pred.modelsTimeout = 5 * time.Second
		pred.resolve = func(SuggestionRequest) (SuggestionEndpoint, bool) {
			epMu.Lock()
			tok := currentToken
			epMu.Unlock()
			return SuggestionEndpoint{
				Kind:      "anthropic",
				URL:       srv.URL + "/v1/messages",
				Model:     "flagship-pro-v1",
				AuthToken: tok,
			}, true
		}

		turns := []SuggestionTurn{
			{Role: "user", Text: "检查网关配置"},
			{Role: "assistant", Text: "已排查完成，要继续跑回归测试吗？"},
		}
		req1 := SuggestionRequest{CacheKey: "t-clear|s1|1", Engine: "claude", Turns: turns}
		done1 := make(chan string, 1)
		go func() {
			done1 <- pred.Suggest(context.Background(), req1)
		}()

		select {
		case <-firstProbeStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first /v1/models probe")
		}

		// Rotate credentials and clear cache while the pre-clear /v1/models probe is blocked.
		epMu.Lock()
		currentToken = "tok-new-good-123456"
		epMu.Unlock()
		pred.ClearCache()

		select {
		case <-done1:
		case <-time.After(2 * time.Second):
			t.Fatal("ClearCache did not cancel the in-flight pre-clear Suggest/models probe")
		}
		select {
		case <-firstProbeCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("expected ClearCache to cancel the in-flight /v1/models HTTP request")
		}

		req2 := SuggestionRequest{CacheKey: "t-clear|s1|2", Engine: "claude", Turns: turns}
		if got := pred.Suggest(context.Background(), req2); got != "继续跑回归测试" {
			t.Fatalf("post-ClearCache Suggest = %q, want %q", got, "继续跑回归测试")
		}
		if hits := modelsHits.Load(); hits != 2 {
			t.Fatalf("/v1/models hits = %d, want 2 (pre-clear canceled + post-clear rediscovery)", hits)
		}
		mu.Lock()
		gotModels := append([]string(nil), seenModels...)
		mu.Unlock()
		if len(gotModels) == 0 || gotModels[len(gotModels)-1] != "acme-flash-v1" {
			t.Fatalf("post-ClearCache /v1/messages models = %v, want last model acme-flash-v1", gotModels)
		}
	})

	t.Run("late pre-clear /v1/models failure does not poison cleared gateway cache", func(t *testing.T) {
		clearSuggestionEnv(t)

		firstProbeStarted := make(chan struct{})
		releaseFirstProbe := make(chan struct{})
		var firstProbeOnce sync.Once
		var modelsHits atomic.Int32
		var mu sync.Mutex
		var seenModels []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				modelsHits.Add(1)
				if r.Header.Get("Authorization") == "Bearer tok-old-late-123456" {
					firstProbeOnce.Do(func() { close(firstProbeStarted) })
					<-releaseFirstProbe
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"acme-flash-v1"},{"id":"flagship-pro-v1"}]}`))
			case "/v1/messages":
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				seenModels = append(seenModels, payload.Model)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"继续跑回归测试"}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		pred := NewPredictor(srv.Client())
		pred.timeout = 5 * time.Second
		pred.modelsTimeout = 5 * time.Second
		oldEP := SuggestionEndpoint{
			Kind:      "anthropic",
			URL:       srv.URL + "/v1/messages",
			Model:     "flagship-pro-v1",
			AuthToken: "tok-old-late-123456",
		}
		newEP := oldEP
		newEP.AuthToken = "tok-new-late-123456"
		pred.resolve = func(SuggestionRequest) (SuggestionEndpoint, bool) {
			return newEP, true
		}

		// Start a pre-clear discoverFastModel directly, clear cache mid-flight, then
		// let the pre-clear probe finish with failure and prove p.gateways stays unpoisoned.
		doneProbe := make(chan string, 1)
		go func() {
			doneProbe <- pred.discoverFastModel(context.Background(), oldEP)
		}()

		select {
		case <-firstProbeStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for late pre-clear probe to start")
		}

		pred.ClearCache()
		close(releaseFirstProbe)

		select {
		case got := <-doneProbe:
			if got != "" {
				t.Fatalf("canceled pre-clear discoverFastModel = %q, want empty", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for late pre-clear probe to finish")
		}

		req := SuggestionRequest{
			CacheKey: "t-late|s1|1",
			Engine:   "claude",
			Turns: []SuggestionTurn{
				{Role: "user", Text: "检查网关配置"},
				{Role: "assistant", Text: "已排查完成，要继续跑回归测试吗？"},
			},
		}
		if got := pred.Suggest(context.Background(), req); got != "继续跑回归测试" {
			t.Fatalf("Suggest after late pre-clear failure = %q, want %q", got, "继续跑回归测试")
		}
		if hits := modelsHits.Load(); hits != 2 {
			t.Fatalf("/v1/models hits = %d, want 2 (unpoisoned post-clear rediscovery)", hits)
		}
		mu.Lock()
		gotModels := append([]string(nil), seenModels...)
		mu.Unlock()
		if len(gotModels) != 1 || gotModels[0] != "acme-flash-v1" {
			t.Fatalf("seenModels = %v, want [acme-flash-v1]", gotModels)
		}
	})
}

