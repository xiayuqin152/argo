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

		// Custom OPENAI_BASE_URL in env without its own key must NOT pull
		// auth.json's official key to the custom host.
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9002")
		ep, ok = ResolveSuggestionEndpoint("codex", "", codexDir)
		if !ok || ep.URL != "https://api.openai.com/v1/chat/completions" || ep.APIKey != "sk-openai-auth-123456" {
			t.Fatalf("auth.json official key leaked to env OPENAI_BASE_URL: (%v, %+v)", ok, ep)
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
		{"assistant voice zh 3", "好的，我接下来修复这个 bug", ""},
		{"assistant voice zh 4", "我将更新配置文件", ""},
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
			if payload["max_tokens"] != float64(64) || payload["temperature"] != float64(0.2) {
				t.Errorf("unexpected params: %+v", payload)
			}
			if _, hasTools := payload["tools"]; hasTools {
				t.Errorf("unexpected tools field in payload")
			}
			if _, hasThinking := payload["thinking"]; hasThinking {
				t.Errorf("unexpected thinking field in payload")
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

	t.Run("ctx cancel aborts upstream immediately and does not poison cache", func(t *testing.T) {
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
			CacheKey: "t3|s3|200",
			Engine:   "claude",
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
			t.Fatal("upstream request was not canceled on ctx cancel")
		}
		if got := <-done; got != "" {
			t.Fatalf("canceled Suggest = %q, want empty", got)
		}

		// Retry with same cacheKey must NOT have cached empty from ctx.Canceled.
		if got := pred.Suggest(context.Background(), req); got != "Commit and push changes" {
			t.Fatalf("retry after cancel = %q, want %q", got, "Commit and push changes")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("upstream calls = %d, want 2", got)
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
		// os.Getenv official OPENAI_API_KEY must NOT leak to WrapCodexURL (8884) or config.toml (9111).
		t.Setenv("OPENAI_API_KEY", "sk-env-official-888888")
		ep, ok = ResolveSuggestionEndpoint("codex", "WrapCodexURL", codexHome)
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
			"ExtDefaultAnt":     "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"${CORP_GW:-}\"\nexport ANTHROPIC_API_KEY=\"sk-priv-ext-ant-123456\"\nexec claude \"$@\"\n",
			"ExtDefaultOAI":     "#!/bin/sh\nexport OPENAI_BASE_URL=\"${CORP_OAI_GW:-https://api.openai.com/v1}\"\nexport OPENAI_API_KEY=\"sk-priv-ext-oai-123456\"\nexec codex \"$@\"\n",
			"ExtDefaultHomes":   "#!/bin/sh\nexport CODEX_HOME=\"${EXT_CODEX_HOME:-$HOME/.codex}\"\nexport CLAUDE_CONFIG_DIR=\"${EXT_CLAUDE_DIR-$HOME/.claude}\"\nexport OPENAI_API_KEY=\"sk-priv-home-oai-123456\"\nexport ANTHROPIC_API_KEY=\"sk-priv-home-ant-123456\"\nexec claude \"$@\"\n",
			"FlaggedEnvAnt":     "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-envu-ant-123456\"\nexec env -u FOO ANTHROPIC_BASE_URL=\"http://127.0.0.1:8311\" claude \"$@\"\n",
			"FlaggedEnvOAI":     "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-envu-oai-123456\"\nexec env -u FOO OPENAI_BASE_URL=\"http://127.0.0.1:9311/v1\" codex \"$@\"\n",
			"FlaggedEnvUnset":   "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8312\"\nexport ANTHROPIC_API_KEY=\"sk-priv-envunset-123456\"\nexec env --unset=ANTHROPIC_BASE_URL claude \"$@\"\n",
			"FlaggedEnvClear":   "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-envi-123456\"\nexec env -i OPENAI_BASE_URL=\"http://127.0.0.1:9312/v1\" codex \"$@\"\n",
			"FlaggedEnvHomes":   "#!/bin/sh\nexec env -u FOO CODEX_HOME=\"/tmp/corp-codex\" CLAUDE_CONFIG_DIR=\"/tmp/corp-claude\" claude \"$@\"\n",
			"inner-claude-gw":   "#!/bin/sh\nexport ANTHROPIC_BASE_URL=\"http://127.0.0.1:8320\"\nexec claude \"$@\"\n",
			"ChainOuterClaude":  "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-chain-ant-123456\"\nexec inner-claude-gw \"$@\"\n",
			"inner-codex-gw":    "#!/bin/sh\nexport OPENAI_BASE_URL=\"http://127.0.0.1:9320/v1\"\nexec codex \"$@\"\n",
			"ChainOuterCodex":   "#!/bin/sh\nexport OPENAI_API_KEY=\"sk-priv-chain-oai-123456\"\nexec inner-codex-gw \"$@\"\n",
			"ShellChainClaude":  "#!/bin/sh\nexport ANTHROPIC_API_KEY=\"sk-priv-shc-ant-123456\"\nexec /bin/sh -c 'ANTHROPIC_BASE_URL=http://127.0.0.1:8321 exec claude \"$@\"'\n",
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
