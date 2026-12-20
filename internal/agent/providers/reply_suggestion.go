package providers

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	toml "github.com/pelletier/go-toml/v2"
	"golang.org/x/sync/singleflight"

	"loom/internal/agent/model"
)

const (
	replySuggestionDisableEnv        = "LOOM_DISABLE_REPLY_SUGGESTION"
	replySuggestionTimeout           = 5 * time.Second
	replySuggestionCacheCap          = 128
	replySuggestionCacheTTL          = 10 * time.Minute
	replySuggestionMaxResponseBytes  = 128 << 10
	replySuggestionMaxTokens         = 64
	replySuggestionTemperature       = 0.2
	replySuggestionMaxTurns          = 4
	replySuggestionAssistantHead     = 400
	replySuggestionAssistantTail     = 1200
	replySuggestionUserHead          = 600
	replySuggestionUserTail          = 400
	replySuggestionMinRunes          = 2
	replySuggestionMaxRunes          = 80
	defaultAnthropicSuggestionModel  = "claude-haiku-4-5"
	defaultOpenAISuggestionModel     = "gpt-4o-mini"
	officialAnthropicMessagesBaseURL = "https://api.anthropic.com"
	officialOpenAIBaseURL            = "https://api.openai.com/v1"
)

const replySuggestionSystemPrompt = `Predict one concise next message the user is most likely to type to the coding assistant after the final assistant reply.
Rules:
- Reply ONLY with the user's message text, matching the language of the conversation (Chinese or English).
- Maximum 80 characters, single line, plain text only (no quotes, no backticks, no markdown, no labels like "Suggestion:" or "User:").
- Write strictly in the user's voice (never the assistant's voice like "Let me..." or "我来...").
- If the assistant asked a question, offered choices, or proposed concrete next steps, predict the most useful concise user reply.
- If there is no clear next step or only pure pleasantries would fit, output exactly: NONE
- Never suggest destructive commands (such as rm -rf, git reset --hard, git push --force, or drop table).`

// SuggestionEndpoint describes a resolved local model API endpoint used for
// Tier 2 post-turn reply prediction.
type SuggestionEndpoint struct {
	Kind      string // "anthropic" or "openai"
	URL       string // full messages / chat completions endpoint URL
	Model     string
	APIKey    string // Anthropic x-api-key or OpenAI Authorization: Bearer key
	AuthToken string // Anthropic Authorization: Bearer token (from ANTHROPIC_AUTH_TOKEN)
}

// SuggestionTurn is one user or assistant message extracted from a native transcript.
type SuggestionTurn struct {
	Role string // "user" or "assistant"
	Text string
}

// SuggestionRequest is the input to Predictor.Suggest.
type SuggestionRequest struct {
	CacheKey    string
	Engine      string
	ProfileName string
	NativeHome  string
	Turns       []SuggestionTurn
}

// ReplySuggestionDisabled reports whether Tier 2 model-based reply suggestions
// are disabled via LOOM_DISABLE_REPLY_SUGGESTION=1.
func ReplySuggestionDisabled() bool {
	return os.Getenv(replySuggestionDisableEnv) == "1"
}

// ResolveSuggestionEndpoint inspects ONLY the user's already-configured local
// CLI settings, profile wrapper environment, and process environment to find an
// Anthropic Messages or OpenAI-compatible Chat Completions endpoint. When the
// requested engine has no usable API-key endpoint (for example, an OAuth-only
// Codex login), it falls back to the host's configured endpoint for the other
// engine. Returns ok=false cleanly when nothing is configured.
func ResolveSuggestionEndpoint(engine, profileName, nativeHome string) (SuggestionEndpoint, bool) {
	if ReplySuggestionDisabled() {
		return SuggestionEndpoint{}, false
	}
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "codex":
		if ep, ok := resolveOpenAISuggestionEndpoint(profileName, nativeHome); ok {
			return ep, true
		}
		return resolveAnthropicSuggestionEndpoint("", "")
	case "claude", "":
		if ep, ok := resolveAnthropicSuggestionEndpoint(profileName, nativeHome); ok {
			return ep, true
		}
		return resolveOpenAISuggestionEndpoint("", "")
	default:
		return SuggestionEndpoint{}, false
	}
}

func findSuggestionProfile(engine, profileName string) (model.Profile, bool) {
	profileName = strings.TrimSpace(profileName)
	if profileName == "" {
		return model.Profile{}, false
	}
	profiles, err := SnapshotProfiles()
	if err != nil || len(profiles) == 0 {
		return model.Profile{}, false
	}
	var fallback *model.Profile
	for i := range profiles {
		p := &profiles[i]
		if engine != "" && p.Engine != "" && p.Engine != engine {
			continue
		}
		if p.Name == profileName || ProfileID(*p) == profileName {
			return *p, true
		}
		if p.Command == profileName && fallback == nil {
			fallback = p
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return model.Profile{}, false
}

// wrapperEnvVars reads static environment assignments from a shell wrapper
// script using the same non-executing parser as GatewayHosts.
func wrapperEnvVars(path string) map[string]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > scriptMax {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(f, scriptMax+1))
	if err != nil || len(body) > scriptMax || !bytes.HasPrefix(body, []byte("#!")) {
		return nil
	}
	shebang, text, _ := bytes.Cut(body, []byte("\n"))
	if !shellOrNodeShebang(shebang) || nodeShebang(shebang) {
		return nil
	}
	vars := newScriptVars()
	cmdEnv := map[string]string{}
	for _, line := range shellLines(string(text)) {
		vars.assign(line)
		for _, t := range shellTokens(line) {
			if !assignmentWord(t) {
				break
			}
			if name, raw, ok := strings.Cut(t, "="); ok {
				if v, expanded := vars.expand(raw); expanded {
					cmdEnv[name] = v
				}
			}
		}
	}
	if len(vars.vals) == 0 && len(cmdEnv) == 0 {
		return nil
	}
	out := make(map[string]string, len(vars.vals)+len(cmdEnv))
	for k, v := range vars.vals {
		out[k] = v
	}
	for k, v := range cmdEnv {
		out[k] = v
	}
	return out
}

func appendUniqueHome(homes []string, raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return homes
	}
	if strings.HasPrefix(raw, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			raw = filepath.Join(home, raw[2:])
		}
	}
	if !filepath.IsAbs(raw) {
		return homes
	}
	clean := filepath.Clean(raw)
	for _, existing := range homes {
		if existing == clean {
			return homes
		}
	}
	return append(homes, clean)
}

func readClaudeSettingsForSuggestion(home string) (map[string]string, string) {
	b, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		return nil, ""
	}
	var raw struct {
		Model string         `json:"model"`
		Env   map[string]any `json:"env"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, ""
	}
	env := make(map[string]string, len(raw.Env))
	for k, v := range raw.Env {
		if s, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				env[k] = trimmed
			}
		}
	}
	return env, strings.TrimSpace(raw.Model)
}

func buildAnthropicMessagesURL(raw string) (string, bool) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	switch {
	case strings.HasSuffix(u.Path, "/v1/messages"):
		return raw, true
	case strings.HasSuffix(u.Path, "/v1"):
		return raw + "/messages", true
	default:
		return raw + "/v1/messages", true
	}
}

func buildAnthropicEndpoint(get func(string) string, topModel string) (SuggestionEndpoint, bool) {
	baseURL := strings.TrimSpace(get("ANTHROPIC_BASE_URL"))
	apiKey := strings.TrimSpace(get("ANTHROPIC_API_KEY"))
	authToken := strings.TrimSpace(get("ANTHROPIC_AUTH_TOKEN"))
	if apiKey == "" && authToken == "" {
		return SuggestionEndpoint{}, false
	}
	if baseURL == "" {
		// Only default to api.anthropic.com when ANTHROPIC_API_KEY is explicitly set.
		if apiKey == "" {
			return SuggestionEndpoint{}, false
		}
		baseURL = officialAnthropicMessagesBaseURL
	}
	endpointURL, ok := buildAnthropicMessagesURL(baseURL)
	if !ok {
		return SuggestionEndpoint{}, false
	}
	modelName := firstNonEmpty(
		strings.TrimSpace(get("ANTHROPIC_SMALL_FAST_MODEL")),
		strings.TrimSpace(get("ANTHROPIC_DEFAULT_HAIKU_MODEL")),
		strings.TrimSpace(get("ANTHROPIC_MODEL")),
		strings.TrimSpace(topModel),
		defaultAnthropicSuggestionModel,
	)
	return SuggestionEndpoint{
		Kind:      "anthropic",
		URL:       endpointURL,
		Model:     modelName,
		APIKey:    apiKey,
		AuthToken: authToken,
	}, true
}

func resolveAnthropicSuggestionEndpoint(profileName, nativeHome string) (SuggestionEndpoint, bool) {
	var wrapperEnv map[string]string
	var profileHome string
	if p, ok := findSuggestionProfile("claude", profileName); ok {
		profileHome = p.NativeHome
		if !p.Alias {
			if path, err := Executable(p); err == nil {
				wrapperEnv = wrapperEnvVars(path)
			}
		}
	}

	var homes []string
	homes = appendUniqueHome(homes, nativeHome)
	homes = appendUniqueHome(homes, profileHome)
	if wrapperEnv != nil {
		homes = appendUniqueHome(homes, wrapperEnv["CLAUDE_CONFIG_DIR"])
	}
	if defHome, _ := defaultNativeHome("claude", os.Getenv); defHome != "" {
		homes = appendUniqueHome(homes, defHome)
	}

	var firstTopModel string
	type homeSettings struct {
		env      map[string]string
		topModel string
	}
	loaded := make([]homeSettings, 0, len(homes))
	for _, h := range homes {
		env, top := readClaudeSettingsForSuggestion(h)
		if firstTopModel == "" && top != "" {
			firstTopModel = top
		}
		loaded = append(loaded, homeSettings{env: env, topModel: top})
	}

	// 1. Wrapper script environment (highest priority for wrapper-configured profiles).
	if len(wrapperEnv) > 0 {
		if ep, ok := buildAnthropicEndpoint(func(k string) string { return wrapperEnv[k] }, firstTopModel); ok {
			return ep, true
		}
		// Merge wrapper env over its matching settings.json when the wrapper
		// supplies part of the configuration (e.g. only base URL or only token),
		// unless the wrapper explicitly points to a different ANTHROPIC_BASE_URL.
		for _, hs := range loaded {
			if len(hs.env) == 0 {
				continue
			}
			wBase := strings.TrimSpace(wrapperEnv["ANTHROPIC_BASE_URL"])
			sBase := strings.TrimSpace(hs.env["ANTHROPIC_BASE_URL"])
			if wBase != "" && sBase != "" && strings.TrimRight(wBase, "/") != strings.TrimRight(sBase, "/") {
				continue
			}
			merged := func(k string) string {
				if v := strings.TrimSpace(wrapperEnv[k]); v != "" {
					return v
				}
				return strings.TrimSpace(hs.env[k])
			}
			if ep, ok := buildAnthropicEndpoint(merged, firstNonEmpty(hs.topModel, firstTopModel)); ok {
				return ep, true
			}
		}
		if wrapperEnv["ANTHROPIC_BASE_URL"] != "" {
			merged := func(k string) string {
				if v := strings.TrimSpace(wrapperEnv[k]); v != "" {
					return v
				}
				return strings.TrimSpace(os.Getenv(k))
			}
			if ep, ok := buildAnthropicEndpoint(merged, firstTopModel); ok {
				return ep, true
			}
		}
	}

	// 2. Candidate Claude homes' settings.json in priority order.
	for _, hs := range loaded {
		if len(hs.env) == 0 {
			continue
		}
		if ep, ok := buildAnthropicEndpoint(func(k string) string { return hs.env[k] }, hs.topModel); ok {
			return ep, true
		}
		// settings.json may declare ANTHROPIC_BASE_URL while relying on process env for credentials.
		if hs.env["ANTHROPIC_BASE_URL"] != "" {
			merged := func(k string) string {
				if v := strings.TrimSpace(hs.env[k]); v != "" {
					return v
				}
				return strings.TrimSpace(os.Getenv(k))
			}
			if ep, ok := buildAnthropicEndpoint(merged, hs.topModel); ok {
				return ep, true
			}
		}
	}

	// 3. Process environment.
	return buildAnthropicEndpoint(os.Getenv, firstTopModel)
}

type codexSuggestionProvider struct {
	BaseURL string `toml:"base_url"`
	EnvKey  string `toml:"env_key"`
}

type codexSuggestionConfig struct {
	Model          string                             `toml:"model"`
	ModelProvider  string                             `toml:"model_provider"`
	ModelProviders map[string]codexSuggestionProvider `toml:"model_providers"`
}

func readCodexConfigForSuggestion(home string) (codexSuggestionConfig, bool) {
	b, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return codexSuggestionConfig{}, false
	}
	var cfg codexSuggestionConfig
	if err := toml.Unmarshal(b, &cfg); err != nil {
		return codexSuggestionConfig{}, false
	}
	return cfg, true
}

func readCodexAuthForSuggestion(home string) map[string]string {
	b, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out[k] = trimmed
			}
		}
	}
	return out
}

func buildOpenAIChatURL(raw string) (string, bool) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	trimmedPath := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(trimmedPath, "/chat/completions"):
		return raw, true
	case trimmedPath == "":
		return raw + "/v1/chat/completions", true
	default:
		return raw + "/chat/completions", true
	}
}

func resolveOpenAIFromCodexHome(home string, wrapperEnv map[string]string) (SuggestionEndpoint, bool) {
	cfg, hasCfg := readCodexConfigForSuggestion(home)
	authVars := readCodexAuthForSuggestion(home)
	if !hasCfg && len(authVars) == 0 {
		return SuggestionEndpoint{}, false
	}
	lookup := func(key string) string {
		if wrapperEnv != nil {
			if v := strings.TrimSpace(wrapperEnv[key]); v != "" {
				return v
			}
		}
		if authVars != nil {
			if v := strings.TrimSpace(authVars[key]); v != "" {
				return v
			}
		}
		return strings.TrimSpace(os.Getenv(key))
	}

	var baseURL, apiKey string
	modelName := strings.TrimSpace(cfg.Model)
	providerID := strings.TrimSpace(cfg.ModelProvider)

	if providerID != "" {
		if prov, ok := cfg.ModelProviders[providerID]; ok {
			baseURL = strings.TrimSpace(prov.BaseURL)
			if envKey := strings.TrimSpace(prov.EnvKey); envKey != "" {
				apiKey = lookup(envKey)
			} else {
				apiKey = lookup("OPENAI_API_KEY")
			}
			if baseURL == "" && strings.EqualFold(providerID, "openai") && apiKey != "" {
				baseURL = officialOpenAIBaseURL
			}
		} else if strings.EqualFold(providerID, "openai") {
			baseURL = lookup("OPENAI_BASE_URL")
			apiKey = lookup("OPENAI_API_KEY")
			if baseURL == "" && apiKey != "" {
				baseURL = officialOpenAIBaseURL
			}
		} else {
			return SuggestionEndpoint{}, false
		}
	} else {
		baseURL = lookup("OPENAI_BASE_URL")
		apiKey = lookup("OPENAI_API_KEY")
		if baseURL == "" && apiKey != "" {
			baseURL = officialOpenAIBaseURL
		}
	}

	if apiKey == "" || baseURL == "" {
		return SuggestionEndpoint{}, false
	}
	endpointURL, ok := buildOpenAIChatURL(baseURL)
	if !ok {
		return SuggestionEndpoint{}, false
	}
	if modelName == "" {
		modelName = firstNonEmpty(lookup("OPENAI_MODEL"), defaultOpenAISuggestionModel)
	}
	return SuggestionEndpoint{
		Kind:   "openai",
		URL:    endpointURL,
		Model:  modelName,
		APIKey: apiKey,
	}, true
}

func resolveOpenAISuggestionEndpoint(profileName, nativeHome string) (SuggestionEndpoint, bool) {
	var wrapperEnv map[string]string
	var profileHome string
	if p, ok := findSuggestionProfile("codex", profileName); ok {
		profileHome = p.NativeHome
		if !p.Alias {
			if path, err := Executable(p); err == nil {
				wrapperEnv = wrapperEnvVars(path)
			}
		}
	}

	var homes []string
	homes = appendUniqueHome(homes, nativeHome)
	homes = appendUniqueHome(homes, profileHome)
	if wrapperEnv != nil {
		homes = appendUniqueHome(homes, wrapperEnv["CODEX_HOME"])
	}
	if defHome, _ := defaultNativeHome("codex", os.Getenv); defHome != "" {
		homes = appendUniqueHome(homes, defHome)
	}

	for _, h := range homes {
		if ep, ok := resolveOpenAIFromCodexHome(h, wrapperEnv); ok {
			return ep, true
		}
	}

	// Process / wrapper environment fallback when no Codex home files supply a gateway.
	lookup := func(key string) string {
		if wrapperEnv != nil {
			if v := strings.TrimSpace(wrapperEnv[key]); v != "" {
				return v
			}
		}
		return strings.TrimSpace(os.Getenv(key))
	}
	apiKey := lookup("OPENAI_API_KEY")
	if apiKey == "" {
		return SuggestionEndpoint{}, false
	}
	baseURL := lookup("OPENAI_BASE_URL")
	if baseURL == "" {
		baseURL = officialOpenAIBaseURL
	}
	endpointURL, ok := buildOpenAIChatURL(baseURL)
	if !ok {
		return SuggestionEndpoint{}, false
	}
	modelName := firstNonEmpty(lookup("OPENAI_MODEL"), defaultOpenAISuggestionModel)
	return SuggestionEndpoint{
		Kind:   "openai",
		URL:    endpointURL,
		Model:  modelName,
		APIKey: apiKey,
	}, true
}

var suggestionSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`),
	regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._-]{16,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
}

func redactSuggestionSecrets(s string) string {
	for _, re := range suggestionSecretPatterns {
		s = re.ReplaceAllString(s, "[REDACTED]")
	}
	return s
}

func containsSuggestionSecret(s string) bool {
	for _, re := range suggestionSecretPatterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func truncateHeadTail(s string, headRunes, tailRunes int) string {
	runes := []rune(s)
	if len(runes) <= headRunes+tailRunes {
		return s
	}
	return string(runes[:headRunes]) + "\n…\n" + string(runes[len(runes)-tailRunes:])
}

// BuildSuggestionExcerpt builds a bounded, secret-redacted prompt excerpt from
// the trailing conversation turns. Returns "" unless turns is non-empty and the
// final turn is a non-empty assistant reply.
func BuildSuggestionExcerpt(turns []SuggestionTurn) string {
	if len(turns) == 0 {
		return ""
	}
	last := turns[len(turns)-1]
	if last.Role != "assistant" || strings.TrimSpace(last.Text) == "" {
		return ""
	}
	filtered := make([]SuggestionTurn, 0, len(turns))
	for _, t := range turns {
		if t.Role != "user" && t.Role != "assistant" {
			continue
		}
		text := strings.TrimSpace(t.Text)
		if text == "" {
			continue
		}
		filtered = append(filtered, SuggestionTurn{Role: t.Role, Text: text})
	}
	if len(filtered) == 0 || filtered[len(filtered)-1].Role != "assistant" {
		return ""
	}
	if len(filtered) > replySuggestionMaxTurns {
		filtered = filtered[len(filtered)-replySuggestionMaxTurns:]
	}
	var b strings.Builder
	for i, t := range filtered {
		if i > 0 {
			b.WriteString("\n\n")
		}
		redacted := redactSuggestionSecrets(t.Text)
		var truncated string
		if t.Role == "assistant" {
			b.WriteString("Assistant:\n")
			truncated = truncateHeadTail(redacted, replySuggestionAssistantHead, replySuggestionAssistantTail)
		} else {
			b.WriteString("User:\n")
			truncated = truncateHeadTail(redacted, replySuggestionUserHead, replySuggestionUserTail)
		}
		b.WriteString(truncated)
	}
	return b.String()
}

var (
	suggestionMarkdownHeadingRe = regexp.MustCompile(`^#{1,6}\s`)
	suggestionMarkdownBulletRe  = regexp.MustCompile(`^(?:[-*+•]|\d+[.)])\s`)
	suggestionDangerousRe       = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\brm\s+-[a-z]*r[a-z]*f\b`),
		regexp.MustCompile(`(?i)\brm\s+-[a-z]*f[a-z]*r\b`),
		regexp.MustCompile(`(?i)\bgit\s+reset\s+--hard\b`),
		regexp.MustCompile(`(?i)\bgit\s+push\b[^\n]*\s--force\b`),
		regexp.MustCompile(`(?i)\bgit\s+push\b[^\n]*\s-f(?:\s|$)`),
		regexp.MustCompile(`(?i)\bdrop\s+table\b`),
	}
)

var suggestionAccidentalPrefixes = []string{
	"建议：",
	"建议:",
	"推荐回复：",
	"推荐回复:",
	"回复建议：",
	"回复建议:",
	"next reply:",
	"next reply：",
	"suggestion:",
	"suggestion：",
	"user:",
	"user：",
}

var suggestionWrapPairs = [][2]string{
	{`"`, `"`},
	{`'`, `'`},
	{"`", "`"},
	{"“", "”"},
	{"‘", "’"},
	{"「", "」"},
	{"『", "』"},
}

var suggestionRejectedSentinels = map[string]bool{
	"none":    true,
	"无":       true,
	"null":    true,
	"n/a":     true,
	"na":      true,
	"nil":     true,
	"nothing": true,
}

var suggestionPureFillers = map[string]bool{
	"谢谢":         true,
	"谢谢你":        true,
	"多谢":         true,
	"感谢":         true,
	"好的":         true,
	"好":          true,
	"好吧":         true,
	"收到":         true,
	"明白":         true,
	"知道了":        true,
	"thanks":     true,
	"thank you":  true,
	"looks good": true,
	"lgtm":       true,
	"ok":         true,
	"okay":       true,
	"got it":     true,
}

var suggestionAssistantVoicePrefixes = []string{
	"让我",
	"我来",
	"好的，我",
	"好的, 我",
	"好的,我",
	"我将",
	"i'll ",
	"i will ",
	"let me ",
	"here is ",
	"here's ",
	"sure, i",
}

func hasMarkdownStructure(s string) bool {
	if strings.Contains(s, "```") {
		return true
	}
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if suggestionMarkdownHeadingRe.MatchString(trimmed) || suggestionMarkdownBulletRe.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func stripSuggestionPrefix(s string) (string, bool) {
	lower := strings.ToLower(s)
	for _, p := range suggestionAccidentalPrefixes {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(s[len(p):]), true
		}
	}
	return s, false
}

func stripWrappingQuotes(s string) (string, bool) {
	for _, pair := range suggestionWrapPairs {
		if len(s) > len(pair[0])+len(pair[1]) && strings.HasPrefix(s, pair[0]) && strings.HasSuffix(s, pair[1]) {
			inner := strings.TrimSpace(s[len(pair[0]) : len(s)-len(pair[1])])
			return inner, true
		}
	}
	return s, false
}

func trimTrailingPunct(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '.' || r == '!' || r == '?' || r == ',' ||
			r == '。' || r == '！' || r == '？' || r == '，' || r == '~' || r == '～'
	})
}

// SanitizeReplySuggestion deterministically normalizes and validates model output,
// returning "" whenever the text is empty, sentinel, filler, assistant-voiced,
// markdown-formatted, out of length bounds, secret-bearing, or destructive.
func SanitizeReplySuggestion(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if containsSuggestionSecret(raw) {
		return ""
	}
	if hasMarkdownStructure(raw) {
		return ""
	}
	s := strings.Join(strings.Fields(raw), " ")
	for range 4 {
		changed := false
		if next, ok := stripSuggestionPrefix(s); ok {
			s = next
			changed = true
		}
		if next, ok := stripWrappingQuotes(s); ok {
			s = next
			changed = true
		}
		s = strings.TrimSpace(s)
		if !changed {
			break
		}
	}
	if s == "" || hasMarkdownStructure(s) || containsSuggestionSecret(s) {
		return ""
	}

	lower := strings.ToLower(s)
	bareLower := trimTrailingPunct(lower)
	if bareLower == "" || suggestionRejectedSentinels[bareLower] || suggestionPureFillers[bareLower] {
		return ""
	}
	for _, prefix := range suggestionAssistantVoicePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return ""
		}
	}
	for _, re := range suggestionDangerousRe {
		if re.MatchString(s) {
			return ""
		}
	}

	n := utf8.RuneCountInString(s)
	if n < replySuggestionMinRunes || n > replySuggestionMaxRunes {
		return ""
	}
	return s
}

type suggestionCacheEntry struct {
	key       string
	value     string
	expiresAt time.Time
}

type suggestionFlight struct {
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
}

// Predictor coalesces concurrent Tier 2 reply prediction requests with
// singleflight and caches results (including empty results) in a bounded LRU.
type Predictor struct {
	client   *http.Client
	timeout  time.Duration
	cacheCap int
	cacheTTL time.Duration
	now      func() time.Time
	resolve  func(engine, profileName, nativeHome string) (SuggestionEndpoint, bool)

	mu      sync.Mutex
	lru     *list.List
	entries map[string]*list.Element
	flights map[string]*suggestionFlight
	sf      singleflight.Group
}

// NewPredictor returns a Predictor backed by client (or a default 5s HTTP client
// when client is nil).
func NewPredictor(client *http.Client) *Predictor {
	if client == nil {
		client = &http.Client{Timeout: replySuggestionTimeout}
	}
	return &Predictor{
		client:   client,
		timeout:  replySuggestionTimeout,
		cacheCap: replySuggestionCacheCap,
		cacheTTL: replySuggestionCacheTTL,
		now:      time.Now,
		resolve:  ResolveSuggestionEndpoint,
		lru:      list.New(),
		entries:  make(map[string]*list.Element),
		flights:  make(map[string]*suggestionFlight),
	}
}

func (p *Predictor) cacheGetLocked(key string, now time.Time) (string, bool) {
	el, ok := p.entries[key]
	if !ok {
		return "", false
	}
	ent := el.Value.(*suggestionCacheEntry)
	if !now.Before(ent.expiresAt) {
		p.lru.Remove(el)
		delete(p.entries, key)
		return "", false
	}
	p.lru.MoveToFront(el)
	return ent.value, true
}

func (p *Predictor) cachePutLocked(key, value string, now time.Time) {
	if key == "" || p.cacheCap <= 0 {
		return
	}
	if el, ok := p.entries[key]; ok {
		ent := el.Value.(*suggestionCacheEntry)
		ent.value = value
		ent.expiresAt = now.Add(p.cacheTTL)
		p.lru.MoveToFront(el)
		return
	}
	if p.lru.Len() >= p.cacheCap {
		if back := p.lru.Back(); back != nil {
			ent := back.Value.(*suggestionCacheEntry)
			p.lru.Remove(back)
			delete(p.entries, ent.key)
		}
	}
	el := p.lru.PushFront(&suggestionCacheEntry{
		key:       key,
		value:     value,
		expiresAt: now.Add(p.cacheTTL),
	})
	p.entries[key] = el
}

// Suggest returns a sanitized next-reply suggestion for req, or "" if disabled,
// ineligible, unconfigured, canceled, or rejected by the sanitizer.
func (p *Predictor) Suggest(ctx context.Context, req SuggestionRequest) string {
	if p == nil || ReplySuggestionDisabled() || ctx.Err() != nil {
		return ""
	}
	excerpt := BuildSuggestionExcerpt(req.Turns)
	if excerpt == "" {
		return ""
	}
	key := req.CacheKey
	if key == "" {
		val, _ := p.execute(ctx, req, excerpt)
		return val
	}

	now := p.now()
	p.mu.Lock()
	if cached, ok := p.cacheGetLocked(key, now); ok {
		p.mu.Unlock()
		return cached
	}
	fc := p.flights[key]
	if fc == nil {
		callCtx, cancel := context.WithTimeout(context.Background(), p.timeout)
		fc = &suggestionFlight{ctx: callCtx, cancel: cancel}
		p.flights[key] = fc
	}
	fc.waiters++
	ch := p.sf.DoChan(key, func() (any, error) {
		val, cacheable := p.execute(fc.ctx, req, excerpt)
		p.mu.Lock()
		if p.flights[key] == fc {
			delete(p.flights, key)
		}
		if cacheable {
			p.cachePutLocked(key, val, p.now())
		}
		p.mu.Unlock()
		fc.cancel()
		return val, nil
	})
	p.mu.Unlock()

	select {
	case res := <-ch:
		p.mu.Lock()
		fc.waiters--
		p.mu.Unlock()
		if s, ok := res.Val.(string); ok {
			return s
		}
		return ""
	case <-ctx.Done():
		p.mu.Lock()
		fc.waiters--
		if fc.waiters <= 0 && p.flights[key] == fc {
			delete(p.flights, key)
			p.sf.Forget(key)
			fc.cancel()
		}
		p.mu.Unlock()
		return ""
	}
}

func (p *Predictor) execute(ctx context.Context, req SuggestionRequest, excerpt string) (val string, cacheable bool) {
	ep, ok := p.resolve(req.Engine, req.ProfileName, req.NativeHome)
	if !ok {
		return "", true
	}
	callCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	raw, err := p.callEndpoint(callCtx, ep, excerpt)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return "", false
		}
		return "", true
	}
	return SanitizeReplySuggestion(raw), true
}

func (p *Predictor) callEndpoint(ctx context.Context, ep SuggestionEndpoint, excerpt string) (string, error) {
	var payload []byte
	var err error
	switch ep.Kind {
	case "anthropic":
		body := struct {
			Model       string  `json:"model"`
			MaxTokens   int     `json:"max_tokens"`
			Temperature float64 `json:"temperature"`
			System      string  `json:"system"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}{
			Model:       ep.Model,
			MaxTokens:   replySuggestionMaxTokens,
			Temperature: replySuggestionTemperature,
			System:      replySuggestionSystemPrompt,
			Messages: []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}{
				{Role: "user", Content: excerpt},
			},
		}
		payload, err = json.Marshal(body)
	case "openai":
		body := struct {
			Model       string  `json:"model"`
			MaxTokens   int     `json:"max_tokens"`
			Temperature float64 `json:"temperature"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}{
			Model:       ep.Model,
			MaxTokens:   replySuggestionMaxTokens,
			Temperature: replySuggestionTemperature,
			Messages: []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}{
				{Role: "system", Content: replySuggestionSystemPrompt},
				{Role: "user", Content: excerpt},
			},
		}
		payload, err = json.Marshal(body)
	default:
		return "", errors.New("unsupported suggestion endpoint kind")
	}
	if err != nil {
		return "", err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	switch ep.Kind {
	case "anthropic":
		httpReq.Header.Set("anthropic-version", "2023-06-01")
		if ep.APIKey != "" {
			httpReq.Header.Set("x-api-key", ep.APIKey)
		}
		if ep.AuthToken != "" {
			httpReq.Header.Set("Authorization", "Bearer "+ep.AuthToken)
		}
	case "openai":
		if ep.APIKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+ep.APIKey)
		}
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, replySuggestionMaxResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errors.New("suggestion upstream non-2xx status")
	}

	switch ep.Kind {
	case "anthropic":
		var parsed struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return "", err
		}
		var out strings.Builder
		for _, blk := range parsed.Content {
			if blk.Type == "text" && blk.Text != "" {
				out.WriteString(blk.Text)
			}
		}
		return out.String(), nil
	case "openai":
		var parsed struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return "", err
		}
		if len(parsed.Choices) == 0 {
			return "", nil
		}
		return parsed.Choices[0].Message.Content, nil
	default:
		return "", nil
	}
}
