package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"loom/internal/agent/providers"
	"loom/internal/configfile"
)

const (
	replySuggestionConfigKey        = "replySuggestion"
	replySuggestionLegacyEnabledKey = "replySuggestionEnabled"
	replySuggestionImportModelsWait = 2 * time.Second
	replySuggestionListModelsWait   = 5 * time.Second
)

type replySuggestionConfig struct {
	Enabled  bool   `json:"enabled"`
	Mode     string `json:"mode"`     // "auto" or "custom"
	Protocol string `json:"protocol"` // "anthropic" or "openai"
	BaseURL  string `json:"baseURL"`
	APIKey   string `json:"apiKey"`
	Model    string `json:"model"`
}

type replySuggestionView struct {
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode"`
	Protocol   string `json:"protocol"`
	BaseURL    string `json:"baseURL"`
	Model      string `json:"model"`
	HasAPIKey  bool   `json:"hasAPIKey"`
	APIKeyHint string `json:"apiKeyHint"`
}

type replySuggestionRequest struct {
	Enabled     *bool  `json:"enabled"`
	Mode        string `json:"mode"`
	Protocol    string `json:"protocol"`
	BaseURL     string `json:"baseURL"`
	Model       string `json:"model"`
	APIKey      string `json:"apiKey"`
	KeepAPIKey  bool   `json:"keepAPIKey"`
	ClearAPIKey bool   `json:"clearAPIKey"`
}

// registerReplySuggestionSettings mounts UI-only endpoints for configuring
// global reply suggestions. None of these routes are admitted to argocli's
// Agent CLI allowlist.
func (s *Server) registerReplySuggestionSettings(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/settings/reply-suggestion", s.getReplySuggestionSettings)
	mux.HandleFunc("PUT /api/settings/reply-suggestion", s.putReplySuggestionSettings)
	mux.HandleFunc("POST /api/settings/reply-suggestion/import-local", s.importLocalReplySuggestionSettings)
	mux.HandleFunc("POST /api/settings/reply-suggestion/models", s.listReplySuggestionModels)
	mux.HandleFunc("POST /api/settings/reply-suggestion/test", s.testReplySuggestionSettings)
}

func defaultReplySuggestionConfig() replySuggestionConfig {
	return replySuggestionConfig{
		Enabled:  true,
		Mode:     "auto",
		Protocol: "anthropic",
	}
}

func legacyReplySuggestionEnabled(cfg map[string]json.RawMessage) bool {
	if cfg == nil {
		return true
	}
	raw, exists := cfg[replySuggestionLegacyEnabledKey]
	if !exists || len(raw) == 0 || string(raw) == "null" {
		return true
	}
	var enabled bool
	if err := json.Unmarshal(raw, &enabled); err != nil {
		return true
	}
	return enabled
}

func parseReplySuggestionConfigFromMap(cfg map[string]json.RawMessage) (replySuggestionConfig, error) {
	out := defaultReplySuggestionConfig()
	out.Enabled = legacyReplySuggestionEnabled(cfg)
	if cfg == nil {
		return out, nil
	}
	raw, exists := cfg[replySuggestionConfigKey]
	if !exists || len(raw) == 0 || string(raw) == "null" {
		return out, nil
	}
	var wire struct {
		Enabled  *bool  `json:"enabled"`
		Mode     string `json:"mode"`
		Protocol string `json:"protocol"`
		BaseURL  string `json:"baseURL"`
		APIKey   string `json:"apiKey"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return out, fmt.Errorf("replySuggestion 配置无效：%w", err)
	}
	if wire.Enabled != nil {
		out.Enabled = *wire.Enabled
	}
	if strings.EqualFold(strings.TrimSpace(wire.Mode), "custom") {
		out.Mode = "custom"
	} else {
		out.Mode = "auto"
	}
	if strings.EqualFold(strings.TrimSpace(wire.Protocol), "openai") {
		out.Protocol = "openai"
	} else {
		out.Protocol = "anthropic"
	}
	out.BaseURL = strings.TrimSpace(wire.BaseURL)
	out.APIKey = strings.TrimSpace(wire.APIKey)
	out.Model = strings.TrimSpace(wire.Model)
	return out, nil
}

func loadReplySuggestionConfig() (replySuggestionConfig, error) {
	cfg, ok, err := configfile.Read()
	if err != nil {
		return defaultReplySuggestionConfig(), err
	}
	if !ok {
		return defaultReplySuggestionConfig(), nil
	}
	return parseReplySuggestionConfigFromMap(cfg)
}

func readReplySuggestionConfigBestEffort() replySuggestionConfig {
	cfg, ok, err := configfile.Read()
	if err != nil || !ok {
		return defaultReplySuggestionConfig()
	}
	parsed, perr := parseReplySuggestionConfigFromMap(cfg)
	if perr != nil {
		out := defaultReplySuggestionConfig()
		out.Enabled = legacyReplySuggestionEnabled(cfg)
		return out
	}
	return parsed
}

func writeReplySuggestionConfigToMap(cfg map[string]json.RawMessage, next replySuggestionConfig) error {
	rawCfg, err := json.Marshal(next)
	if err != nil {
		return err
	}
	rawEnabled, err := json.Marshal(next.Enabled)
	if err != nil {
		return err
	}
	if next.APIKey != "" {
		if p, err := configfile.Path(); err == nil {
			_ = os.Chmod(p, 0600)
		}
	}
	cfg[replySuggestionConfigKey] = rawCfg
	cfg[replySuggestionLegacyEnabledKey] = rawEnabled
	return nil
}

func maskReplySuggestionAPIKey(key string) string {
	runes := []rune(strings.TrimSpace(key))
	switch {
	case len(runes) == 0:
		return ""
	case len(runes) >= 8:
		return "••••" + string(runes[len(runes)-4:])
	default:
		return "••••••••"
	}
}

func (c replySuggestionConfig) view() replySuggestionView {
	key := strings.TrimSpace(c.APIKey)
	return replySuggestionView{
		Enabled:    c.Enabled,
		Mode:       c.Mode,
		Protocol:   c.Protocol,
		BaseURL:    c.BaseURL,
		Model:      c.Model,
		HasAPIKey:  key != "",
		APIKeyHint: maskReplySuggestionAPIKey(key),
	}
}

func normalizeSuggestionProtocol(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return "anthropic", nil
	}
	if p != "anthropic" && p != "openai" {
		return "", &fieldError{"接口协议必须为 anthropic 或 openai"}
	}
	return p, nil
}

func validateSuggestionModelName(raw string, required bool) (string, error) {
	m := strings.TrimSpace(raw)
	if m == "" {
		if required {
			return "", &fieldError{"请填写推荐回复使用的模型名称"}
		}
		return "", nil
	}
	if len(m) > 200 || strings.IndexFunc(m, unicode.IsControl) >= 0 {
		return "", &fieldError{"模型名称无效（需为单行且不超过 200 个字符）"}
	}
	return m, nil
}

// resolveRequestSuggestionKey resolves the effective credential for a PUT,
// /models, or /test request. Reusing the saved key via keepAPIKey is allowed
// ONLY when protocol and normalized origin+path(+query) match the saved
// config, preventing SSRF credential exfiltration to another endpoint.
func resolveRequestSuggestionKey(cur replySuggestionConfig, protocol, baseURL, typedKey string, keepAPIKey, clearAPIKey bool) (string, error) {
	if clearAPIKey {
		return "", nil
	}
	typedKey = strings.TrimSpace(typedKey)
	if typedKey != "" {
		if strings.IndexFunc(typedKey, unicode.IsControl) >= 0 {
			return "", &fieldError{"密钥不能包含换行或控制字符"}
		}
		return typedKey, nil
	}
	if !keepAPIKey {
		return "", nil
	}
	if cur.APIKey == "" {
		return "", &fieldError{"当前未保存密钥，请填写该接口地址对应的密钥（API Key / Token）"}
	}
	if cur.Protocol != protocol {
		return "", &fieldError{"更改接口协议后需重新填写对应的密钥（API Key / Token）"}
	}
	_, reqNorm, reqOK := providers.ValidateSuggestionBaseURL(baseURL)
	_, curNorm, curOK := providers.ValidateSuggestionBaseURL(cur.BaseURL)
	if !reqOK || !curOK || reqNorm != curNorm {
		return "", &fieldError{"更改接口地址后需重新填写对应的密钥（API Key / Token）"}
	}
	reqEndpoint, reqEndpointOK := providers.BuildSuggestionEndpointURL(protocol, baseURL)
	curEndpoint, curEndpointOK := providers.BuildSuggestionEndpointURL(cur.Protocol, cur.BaseURL)
	if !reqEndpointOK || !curEndpointOK || reqEndpoint != curEndpoint {
		return "", &fieldError{"更改接口地址后需重新填写对应的密钥（API Key / Token）"}
	}
	return cur.APIKey, nil
}

func (s *Server) getReplySuggestionSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := loadReplySuggestionConfig()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg.view())
}

func (s *Server) putReplySuggestionSettings(w http.ResponseWriter, r *http.Request) {
	var req replySuggestionRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}

	var saved replySuggestionConfig
	err := configfile.Update(func(cfg map[string]json.RawMessage) error {
		cur, err := parseReplySuggestionConfigFromMap(cfg)
		if err != nil {
			return err
		}
		enabled := cur.Enabled
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		mode := strings.ToLower(strings.TrimSpace(req.Mode))
		if mode != "auto" && mode != "custom" {
			return &fieldError{"推荐回复模式必须为 auto 或 custom"}
		}
		protocol, err := normalizeSuggestionProtocol(req.Protocol)
		if err != nil {
			return err
		}
		baseURL := strings.TrimSpace(req.BaseURL)
		if baseURL != "" {
			cleanURL, _, ok := providers.ValidateSuggestionBaseURL(baseURL)
			if !ok {
				return &fieldError{"接口地址（Base URL）无效：仅支持 http/https 且不能包含用户名或密码"}
			}
			baseURL = cleanURL
		}
		modelName, err := validateSuggestionModelName(req.Model, mode == "custom")
		if err != nil {
			return err
		}
		finalKey, err := resolveRequestSuggestionKey(cur, protocol, baseURL, req.APIKey, req.KeepAPIKey, req.ClearAPIKey)
		if err != nil {
			return err
		}
		if mode == "custom" {
			if baseURL == "" {
				return &fieldError{"自定义模式需要填写接口地址（Base URL）"}
			}
			if finalKey == "" {
				return &fieldError{"自定义模式需要填写密钥（API Key / Token）"}
			}
			if _, err := providers.BuildCustomSuggestionEndpoint(protocol, baseURL, modelName, finalKey); err != nil {
				return &fieldError{err.Error()}
			}
		}
		next := replySuggestionConfig{
			Enabled:  enabled,
			Mode:     mode,
			Protocol: protocol,
			BaseURL:  baseURL,
			APIKey:   finalKey,
			Model:    modelName,
		}
		if err := writeReplySuggestionConfigToMap(cfg, next); err != nil {
			return err
		}
		if err := r.Context().Err(); err != nil {
			return err
		}
		saved = next
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	s.replySuggestionPredictor().ClearCache()
	writeJSON(w, http.StatusOK, saved.view())
}

func (s *Server) listReplySuggestionModels(w http.ResponseWriter, r *http.Request) {
	var req replySuggestionRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	protocol, err := normalizeSuggestionProtocol(req.Protocol)
	if err != nil {
		fail(w, err)
		return
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		fail(w, &fieldError{"请填写接口地址（Base URL）"})
		return
	}
	cleanURL, _, ok := providers.ValidateSuggestionBaseURL(baseURL)
	if !ok {
		fail(w, &fieldError{"接口地址（Base URL）无效：仅支持 http/https 且不能包含用户名或密码"})
		return
	}
	var cur replySuggestionConfig
	if req.KeepAPIKey && strings.TrimSpace(req.APIKey) == "" {
		cur, err = loadReplySuggestionConfig()
		if err != nil {
			fail(w, err)
			return
		}
	}
	key, err := resolveRequestSuggestionKey(cur, protocol, cleanURL, req.APIKey, req.KeepAPIKey, false)
	if err != nil {
		fail(w, err)
		return
	}
	if key == "" {
		fail(w, &fieldError{"请填写密钥（API Key / Token）"})
		return
	}
	ep, err := providers.BuildCustomSuggestionEndpoint(protocol, cleanURL, "", key)
	if err != nil {
		fail(w, &fieldError{err.Error()})
		return
	}
	models, recommended, err := s.replySuggestionPredictor().ListModels(r.Context(), ep, replySuggestionListModelsWait)
	if err != nil {
		if r.Context().Err() != nil {
			fail(w, r.Context().Err())
			return
		}
		writeError(w, http.StatusBadGateway, err)
		return
	}
	if models == nil {
		models = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models":      models,
		"recommended": recommended,
	})
}

func (s *Server) testReplySuggestionSettings(w http.ResponseWriter, r *http.Request) {
	var req replySuggestionRequest
	if err := decodeStrict(r, 1<<20, &req); err != nil {
		fail(w, err)
		return
	}
	protocol, err := normalizeSuggestionProtocol(req.Protocol)
	if err != nil {
		fail(w, err)
		return
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		fail(w, &fieldError{"请填写接口地址（Base URL）"})
		return
	}
	cleanURL, _, ok := providers.ValidateSuggestionBaseURL(baseURL)
	if !ok {
		fail(w, &fieldError{"接口地址（Base URL）无效：仅支持 http/https 且不能包含用户名或密码"})
		return
	}
	modelName, err := validateSuggestionModelName(req.Model, true)
	if err != nil {
		fail(w, err)
		return
	}
	var cur replySuggestionConfig
	if req.KeepAPIKey && strings.TrimSpace(req.APIKey) == "" {
		cur, err = loadReplySuggestionConfig()
		if err != nil {
			fail(w, err)
			return
		}
	}
	key, err := resolveRequestSuggestionKey(cur, protocol, cleanURL, req.APIKey, req.KeepAPIKey, false)
	if err != nil {
		fail(w, err)
		return
	}
	if key == "" {
		fail(w, &fieldError{"请填写密钥（API Key / Token）"})
		return
	}
	ep, err := providers.BuildCustomSuggestionEndpoint(protocol, cleanURL, modelName, key)
	if err != nil {
		fail(w, &fieldError{err.Error()})
		return
	}
	suggestion, latencyMs, err := s.replySuggestionPredictor().TestEndpoint(r.Context(), ep)
	if err != nil {
		if r.Context().Err() != nil {
			fail(w, r.Context().Err())
			return
		}
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"latencyMs":  latencyMs,
		"model":      ep.Model,
		"suggestion": suggestion,
	})
}

func endpointHasCredential(ep providers.SuggestionEndpoint) bool {
	return strings.TrimSpace(ep.APIKey) != "" || strings.TrimSpace(ep.AuthToken) != ""
}

func (s *Server) discoverLocalSuggestionEndpoint(ctx context.Context) (providers.SuggestionEndpoint, bool) {
	type termCand struct {
		engine       string
		profileName  string
		nativeHome   string
		settingsFile string
	}
	var cands []termCand
	if s.PTY != nil {
		if list, err := s.PTY.ListContext(ctx); err == nil {
			for _, info := range list {
				if !info.Alive {
					continue
				}
				engine := ""
				profileName := ""
				nativeHome := ""
				fallbackCWD := firstNonEmpty(info.CwdNow, info.CWD)
				if m := agentOf(info); m != nil {
					engine = m.Engine
					if m.Run != "" && s.agents != nil {
						if manifest, merr := s.agents.manifest(m.Run); merr == nil {
							profileName = firstNonEmpty(manifest.Profile.Name, manifest.Profile.Command)
							nativeHome = firstNonEmpty(manifest.NativeHome, manifest.Profile.NativeHome)
							fallbackCWD = firstNonEmpty(fallbackCWD, manifest.CWD)
						}
					}
				}
				var fgProcs []providers.ForegroundProcess
				if info.PID > 0 {
					fgProcs = s.terminalObservations.foreground(info, chatForegroundProcesses)
					if engine == "" {
						engine, _ = providers.UnmanagedProcessEngine(fgProcs)
					}
				}
				settingsFile := ""
				if engine == "claude" || engine == "" {
					settingsFile = providers.UnmanagedClaudeSettingsFile(fgProcs, fallbackCWD)
					if settingsFile != "" && engine == "" {
						engine = "claude"
					}
				}
				if engine == "claude" || engine == "codex" {
					cands = append(cands, termCand{
						engine:       engine,
						profileName:  profileName,
						nativeHome:   nativeHome,
						settingsFile: settingsFile,
					})
				}
			}
		}
	}

	// Pass 1: foreground Claude --settings <file> (highest priority).
	for _, c := range cands {
		if c.settingsFile == "" {
			continue
		}
		if ep, ok := providers.ResolveSuggestionEndpointForRequest(providers.SuggestionRequest{
			Engine:       "claude",
			ProfileName:  c.profileName,
			NativeHome:   c.nativeHome,
			SettingsFile: c.settingsFile,
		}); ok && ep.Kind == "anthropic" && endpointHasCredential(ep) {
			return ep, true
		}
	}

	// Pass 2: active Claude terminals (profile wrapper / native home).
	for _, c := range cands {
		if c.engine != "claude" {
			continue
		}
		if ep, ok := providers.ResolveSuggestionEndpoint("claude", c.profileName, c.nativeHome); ok && ep.Kind == "anthropic" && endpointHasCredential(ep) {
			return ep, true
		}
	}

	// Pass 3: host-level Claude settings / env.
	if ep, ok := providers.ResolveSuggestionEndpoint("claude", "", ""); ok && ep.Kind == "anthropic" && endpointHasCredential(ep) {
		return ep, true
	}

	// Pass 4: active Codex terminals (profile wrapper / native home).
	for _, c := range cands {
		if c.engine != "codex" {
			continue
		}
		if ep, ok := providers.ResolveSuggestionEndpoint("codex", c.profileName, c.nativeHome); ok && ep.Kind == "openai" && endpointHasCredential(ep) {
			return ep, true
		}
	}

	// Pass 5: host-level Codex settings / env (including cross-engine fallback).
	if ep, ok := providers.ResolveSuggestionEndpoint("codex", "", ""); ok && endpointHasCredential(ep) {
		return ep, true
	}

	// Pass 6: configured Claude / Codex CLI profiles on the host when no active terminal matched.
	if profiles, err := providers.SnapshotProfiles(); err == nil {
		for _, wantEngine := range []string{"claude", "codex"} {
			for _, p := range profiles {
				if p.Engine != wantEngine {
					continue
				}
				name := firstNonEmpty(p.Name, p.Command)
				if ep, ok := providers.ResolveSuggestionEndpoint(wantEngine, name, p.NativeHome); ok && endpointHasCredential(ep) {
					return ep, true
				}
			}
		}
	}

	return providers.SuggestionEndpoint{}, false
}

func defaultModelForSuggestionProtocol(protocol string) string {
	if protocol == "openai" {
		return "gpt-4o-mini"
	}
	return "claude-haiku-4-5"
}

func (s *Server) importLocalReplySuggestionSettings(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(r, 1<<16)
	if err != nil {
		fail(w, err)
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		var empty struct{}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&empty); err != nil {
			fail(w, invalid("JSON 格式错误：%v", err))
			return
		}
	}

	ep, ok := s.discoverLocalSuggestionEndpoint(r.Context())
	if !ok {
		fail(w, &fieldError{"未在当前主机找到已配置网关与密钥的本地 CLI"})
		return
	}
	protocol, err := normalizeSuggestionProtocol(ep.Kind)
	if err != nil {
		fail(w, &fieldError{"未在当前主机找到已配置网关与密钥的本地 CLI"})
		return
	}
	key := firstNonEmpty(strings.TrimSpace(ep.APIKey), strings.TrimSpace(ep.AuthToken))
	if key == "" {
		fail(w, &fieldError{"未在当前主机找到已配置网关与密钥的本地 CLI"})
		return
	}
	baseURL := providers.CleanSuggestionBaseURL(protocol, ep.URL)
	cleanURL, _, validURL := providers.ValidateSuggestionBaseURL(baseURL)
	if !validURL {
		fail(w, &fieldError{"未在当前主机找到已配置网关与密钥的本地 CLI"})
		return
	}

	probeEP, err := providers.BuildCustomSuggestionEndpoint(protocol, cleanURL, "", key)
	if err != nil {
		fail(w, &fieldError{err.Error()})
		return
	}

	// Best-effort GET .../models probe (2s timeout, no redirects, <= 256 KiB).
	models, _, listErr := s.replySuggestionPredictor().ListModels(r.Context(), probeEP, replySuggestionImportModelsWait)
	if r.Context().Err() != nil {
		fail(w, r.Context().Err())
		return
	}
	if listErr != nil || models == nil {
		models = []string{}
	}

	recommended := ""
	if len(models) > 0 && providers.IsFastSuggestionModel(models[0]) {
		recommended = models[0]
	} else if validModel, merr := validateSuggestionModelName(ep.Model, false); merr == nil && validModel != "" {
		recommended = validModel
	}
	if recommended == "" && len(models) > 0 {
		recommended = models[0]
	}
	if recommended == "" {
		recommended = defaultModelForSuggestionProtocol(protocol)
	}

	var saved replySuggestionConfig
	err = configfile.Update(func(cfg map[string]json.RawMessage) error {
		next := replySuggestionConfig{
			Enabled:  true,
			Mode:     "custom",
			Protocol: protocol,
			BaseURL:  cleanURL,
			APIKey:   key,
			Model:    recommended,
		}
		if err := writeReplySuggestionConfigToMap(cfg, next); err != nil {
			return err
		}
		if err := r.Context().Err(); err != nil {
			return err
		}
		saved = next
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	s.replySuggestionPredictor().ClearCache()
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":    saved.view(),
		"models":      models,
		"recommended": recommended,
	})
}
