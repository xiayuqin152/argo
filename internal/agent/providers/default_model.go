package providers

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/paths"
	"loom/internal/redact"
)

// DefaultModel is the model a new session of a profile starts with when the
// user has not selected one explicitly. Source is a non-path tag naming the
// configuration layer that supplied it (profile, wrapper, settings,
// project_settings, codex_profile, codex_config).
type DefaultModel struct {
	Model  string `json:"model"`
	Source string `json:"source,omitempty"`
}

const (
	DefaultModelSourceProfile         = "profile"
	DefaultModelSourceWrapper         = "wrapper"
	DefaultModelSourceSettings        = "settings"
	DefaultModelSourceProjectSettings = "project_settings"
	DefaultModelSourceCodexProfile    = "codex_profile"
	DefaultModelSourceCodexConfig     = "codex_config"
)

// defaultModelCache keeps only parsed, sanitized model results keyed by path
// and file size/mtime. Raw settings or wrapper bytes are never retained,
// because those files commonly contain credentials. The map is bounded and
// rebuilt once it reaches maxDefaultModelCacheEntries.
const maxDefaultModelCacheEntries = 256

type defaultModelFileStamp struct {
	size    int64
	modTime int64
}

type defaultModelCacheEntry[T any] struct {
	stamp defaultModelFileStamp
	value T
}

type defaultModelCache[T any] struct {
	mu      sync.Mutex
	entries map[string]defaultModelCacheEntry[T]
}

func (c *defaultModelCache[T]) get(path string, stamp defaultModelFileStamp) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok || entry.stamp != stamp {
		var zero T
		return zero, false
	}
	return entry.value, true
}

func (c *defaultModelCache[T]) put(path string, stamp defaultModelFileStamp, value T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]defaultModelCacheEntry[T])
	}
	if _, exists := c.entries[path]; !exists && len(c.entries) >= maxDefaultModelCacheEntries {
		c.entries = make(map[string]defaultModelCacheEntry[T])
	}
	c.entries[path] = defaultModelCacheEntry[T]{stamp: stamp, value: value}
}

var (
	claudeSettingsModelCache defaultModelCache[string]
	codexConfigModelCache    defaultModelCache[codexDefaultConfig]
	wrapperDefaultModelCache defaultModelCache[wrapperDefaultModelInfo]
)

// openDefaultModelFile opens path with O_NOFOLLOW|O_NONBLOCK and requires a
// regular file within limit. The returned file is positioned at the start.
func openDefaultModelFile(path string, limit int64) (*os.File, string, defaultModelFileStamp, bool) {
	if path == "" || len(path) > 4096 || !filepath.IsAbs(path) || !utf8.ValidString(path) {
		return nil, "", defaultModelFileStamp{}, false
	}
	clean := filepath.Clean(path)
	f, err := paths.OpenRegular(clean, os.O_RDONLY, 0)
	if err != nil {
		return nil, "", defaultModelFileStamp{}, false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		f.Close()
		return nil, "", defaultModelFileStamp{}, false
	}
	return f, clean, defaultModelFileStamp{size: info.Size(), modTime: info.ModTime().UnixNano()}, true
}

func readOpenedDefaultModelFile(f *os.File, limit int64) ([]byte, bool) {
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, false
	}
	return data, true
}

func validDefaultModel(raw string) (string, bool) {
	id, ok := validDiscoveredModel(raw)
	if !ok || looksLikeLocalPathToken(id) || redact.Text(id) != id {
		return "", false
	}
	return id, true
}

// ValidDefaultModel validates and returns a model ID for wire output. Invalid
// values (paths, URLs, wildcards, control characters, secret-looking strings)
// are rejected.
func ValidDefaultModel(raw string) (string, bool) {
	return validDefaultModel(raw)
}

func lastValidDefaultModel(values []string) (string, bool) {
	for i := len(values) - 1; i >= 0; i-- {
		if id, ok := validDefaultModel(values[i]); ok {
			return id, true
		}
	}
	return "", false
}

func sanitizeDefaultModelList(values []string) []string {
	var out []string
	for _, v := range values {
		if id, ok := validDefaultModel(v); ok {
			out = append(out, id)
		}
	}
	return out
}

// ResolveDefaultModel statically resolves the default model of profile p for
// a session launched in cwd. An explicit profile model (--model/-m/-c model=)
// wins; otherwise Claude settings/wrapper files and Codex config.toml are
// inspected in priority order.
func ResolveDefaultModel(p model.Profile, cwd string) DefaultModel {
	if p.Engine != "claude" && p.Engine != "codex" {
		return DefaultModel{}
	}
	execPath := defaultModelExecutable(p)
	return ResolveDefaultModelAt(p, cwd, execPath)
}

// ResolveDefaultModelAt is ResolveDefaultModel with an already-resolved CLI
// executable path. Callers holding internal locks use it to avoid repeated
// PATH lookups.
func ResolveDefaultModelAt(p model.Profile, cwd, execPath string) DefaultModel {
	if p.Engine != "claude" && p.Engine != "codex" {
		return DefaultModel{}
	}
	if id, ok := validDefaultModel(ProfileModel(p)); ok {
		return DefaultModel{Model: id, Source: DefaultModelSourceProfile}
	}
	home, _ := os.UserHomeDir()
	nativeHome, _ := NativeHomePath(p)
	if p.Engine == "claude" {
		return resolveClaudeDefaultModel(p, cwd, home, execPath, nativeHome)
	}
	return resolveCodexDefaultModel(p, cwd, execPath, nativeHome)
}

func defaultModelExecutable(p model.Profile) string {
	if p.Path != "" {
		return p.Path
	}
	if p.Alias || p.Command == "" {
		return ""
	}
	if resolved, err := Executable(p); err == nil {
		return resolved
	}
	return ""
}

func claudeDefaultModelFile(path string) string {
	f, clean, stamp, ok := openDefaultModelFile(path, maxModelDiscoveryBytes)
	if !ok {
		return ""
	}
	if cached, ok := claudeSettingsModelCache.get(clean, stamp); ok {
		f.Close()
		return cached
	}
	data, ok := readOpenedDefaultModelFile(f, maxModelDiscoveryBytes)
	f.Close()
	if !ok {
		return ""
	}
	settings, ok := parseClaudeModelSettings(data)
	model := ""
	if ok {
		if id, valid := validDefaultModel(settings.Model); valid {
			model = id
		} else if id, valid := validDefaultModel(settings.DefaultEnvModel); valid {
			model = id
		}
	}
	claudeSettingsModelCache.put(clean, stamp, model)
	return model
}

func resolveClaudeDefaultModel(p model.Profile, cwd, home, execPath, nativeHome string) DefaultModel {
	info := loadWrapperDefaultModelInfo(execPath, cwd, home, "claude")
	if id, ok := lastValidDefaultModel(info.flags); ok {
		return DefaultModel{Model: id, Source: DefaultModelSourceWrapper}
	}
	profileSettings := ExtractSettingsPathsFromArgs(p.Args, cwd, home)
	for i := len(profileSettings) - 1; i >= 0; i-- {
		if id := claudeDefaultModelFile(profileSettings[i]); id != "" {
			return DefaultModel{Model: id, Source: DefaultModelSourceSettings}
		}
	}
	for _, path := range info.directSettings {
		if id := claudeDefaultModelFile(path); id != "" {
			return DefaultModel{Model: id, Source: DefaultModelSourceWrapper}
		}
	}
	for _, path := range info.templates {
		if id := claudeDefaultModelFile(path); id != "" {
			return DefaultModel{Model: id, Source: DefaultModelSourceWrapper}
		}
	}
	if id, ok := lastValidDefaultModel(info.envs); ok {
		return DefaultModel{Model: id, Source: DefaultModelSourceWrapper}
	}
	if cwd != "" {
		for _, name := range []string{"settings.local.json", "settings.json"} {
			if id := claudeDefaultModelFile(filepath.Join(cwd, ".claude", name)); id != "" {
				return DefaultModel{Model: id, Source: DefaultModelSourceProjectSettings}
			}
		}
	}
	if nativeHome != "" {
		for _, name := range []string{"settings.local.json", "settings.json"} {
			if id := claudeDefaultModelFile(filepath.Join(nativeHome, name)); id != "" {
				return DefaultModel{Model: id, Source: DefaultModelSourceSettings}
			}
		}
	}
	return DefaultModel{}
}

func resolveCodexDefaultModel(p model.Profile, cwd, execPath, nativeHome string) DefaultModel {
	info := loadWrapperDefaultModelInfo(execPath, cwd, "", "codex")
	if id, ok := lastValidDefaultModel(info.flags); ok {
		return DefaultModel{Model: id, Source: DefaultModelSourceWrapper}
	}

	var paths []string
	addPath := func(path string) {
		if path == "" {
			return
		}
		clean := filepath.Clean(path)
		for _, existing := range paths {
			if existing == clean {
				return
			}
		}
		paths = append(paths, clean)
	}
	if cwd != "" {
		addPath(filepath.Join(cwd, ".codex", "config.toml"))
	}
	if nativeHome != "" {
		addPath(filepath.Join(nativeHome, "config.toml"))
	}
	var configs []codexDefaultConfig
	for _, path := range paths {
		if cfg, ok := codexDefaultConfigFile(path); ok {
			configs = append(configs, cfg)
		}
	}
	profileName := codexProfileArg(p.Args)
	if profileName == "" {
		for _, cfg := range configs {
			if cfg.profile != "" {
				profileName = cfg.profile
				break
			}
		}
	}
	if profileName != "" {
		for _, cfg := range configs {
			if id, ok := cfg.profiles[profileName]; ok {
				return DefaultModel{Model: id, Source: DefaultModelSourceCodexProfile}
			}
		}
	}
	for _, cfg := range configs {
		if cfg.top != "" {
			return DefaultModel{Model: cfg.top, Source: DefaultModelSourceCodexConfig}
		}
	}
	if id, ok := lastValidDefaultModel(info.envs); ok {
		return DefaultModel{Model: id, Source: DefaultModelSourceWrapper}
	}
	return DefaultModel{}
}

type codexDefaultConfig struct {
	top      string
	profile  string
	profiles map[string]string
}

func codexDefaultConfigFile(path string) (codexDefaultConfig, bool) {
	f, clean, stamp, ok := openDefaultModelFile(path, maxModelDiscoveryBytes)
	if !ok {
		return codexDefaultConfig{}, false
	}
	if cached, ok := codexConfigModelCache.get(clean, stamp); ok {
		f.Close()
		return cached, true
	}
	data, ok := readOpenedDefaultModelFile(f, maxModelDiscoveryBytes)
	f.Close()
	if !ok {
		return codexDefaultConfig{}, false
	}
	cfg := parseCodexDefaultConfig(data)
	codexConfigModelCache.put(clean, stamp, cfg)
	return cfg, true
}

type wrapperDefaultModelInfo struct {
	flags          []string
	envs           []string
	directSettings []string
	templates      []string
}

func loadWrapperDefaultModelInfo(execPath, cwd, home, engine string) wrapperDefaultModelInfo {
	f, clean, stamp, ok := openDefaultModelFile(execPath, maxModelDiscoveryBytes)
	if !ok {
		return wrapperDefaultModelInfo{}
	}
	key := clean + "\x00" + engine + "\x00" + cwd + "\x00" + home
	if cached, ok := wrapperDefaultModelCache.get(key, stamp); ok {
		f.Close()
		return cached
	}
	body, ok := readOpenedDefaultModelFile(f, maxModelDiscoveryBytes)
	f.Close()
	if !ok {
		return wrapperDefaultModelInfo{}
	}
	info := parseWrapperDefaultModelInfo(body, clean, cwd, home, engine)
	wrapperDefaultModelCache.put(key, stamp, info)
	return info
}

func parseWrapperDefaultModelInfo(body []byte, path, cwd, home, engine string) wrapperDefaultModelInfo {
	if len(body) < 2 || body[0] != '#' || body[1] != '!' {
		return wrapperDefaultModelInfo{}
	}
	shebang, _, _ := bytes.Cut(body, []byte("\n"))
	if !shellOrNodeShebang(shebang) || nodeShebang(shebang) {
		return wrapperDefaultModelInfo{}
	}
	flags, envs := wrapperStaticModelSignals(body, engine)
	info := wrapperDefaultModelInfo{
		flags: sanitizeDefaultModelList(flags),
		envs:  sanitizeDefaultModelList(envs),
	}
	if engine == "claude" {
		info.directSettings, info.templates = wrapperStaticClaudeSettingsBytes(path, body, cwd, home)
	}
	return info
}

// wrapperStaticModelSignals statically extracts model names an invocation
// passes (--model/-m/-c model=) and the engine's main-session model
// environment assignments from a shell wrapper script. Command flags and
// environment values are kept separate so callers can rank them.
func wrapperStaticModelSignals(body []byte, engine string) (flags, envs []string) {
	text := body
	if i := bytes.IndexByte(body, '\n'); i >= 0 {
		text = body[i+1:]
	}
	vars := newScriptVars()
	recordEnv := func(t string) {
		name, raw, ok := strings.Cut(t, "=")
		if !ok || !isDefaultModelEnv(engine, name) {
			return
		}
		if v, expanded := vars.expand(raw); expanded && v != "" {
			envs = append(envs, v)
		}
	}
	for _, line := range shellLines(string(text)) {
		toks := shellTokens(line)
		assignToks := toks
		if len(assignToks) > 0 {
			switch assignToks[0] {
			case "export", "readonly", "declare", "typeset", "local":
				assignToks = assignToks[1:]
				for len(assignToks) > 0 && strings.HasPrefix(assignToks[0], "-") {
					assignToks = assignToks[1:]
				}
			}
		}
		if len(assignToks) > 0 && allAssignmentWords(assignToks) {
			for _, t := range assignToks {
				recordEnv(t)
			}
		}
		vars.assign(line)
		for _, inv := range lineCommands(line) {
			for _, envAssign := range inv.env {
				recordEnv(envAssign)
			}
			if inv.word == "" || !isWrapperModelCommand(inv.word) {
				continue
			}
			inv = vars.invocation(inv)
			if _, name := splitModelArgs(inv.args, engine); name != "" {
				flags = append(flags, name)
			}
		}
	}
	return flags, envs
}

// isDefaultModelEnv matches only the environment variables that set the main
// session's default model. Subagent, haiku, and per-alias defaults are not the
// main-session model.
func isDefaultModelEnv(engine, name string) bool {
	switch engine {
	case "claude":
		return name == "ANTHROPIC_MODEL"
	case "codex":
		return name == "CODEX_MODEL" || name == "OPENAI_MODEL"
	}
	return false
}

// parseCodexDefaultConfig returns the top-level model/profile (before the
// first table header) and every single-level [profiles.<name>] model from
// config.toml, ignoring comments and unrelated/nested tables. Only validated
// model IDs and safe profile names are retained.
func parseCodexDefaultConfig(data []byte) codexDefaultConfig {
	cfg := codexDefaultConfig{profiles: map[string]string{}}
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") {
				section = "[]"
				continue
			}
			if header, ok := parseTOMLTableHeader(line); ok {
				section = header
			} else {
				section = "\x00"
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || section == "[]" {
			continue
		}
		key = strings.TrimSpace(key)
		if section == "" {
			switch key {
			case "model":
				if s, ok := parseTOMLStringValue(strings.TrimSpace(val)); ok {
					if id, valid := validDefaultModel(s); valid {
						cfg.top = id
					}
				}
			case "profile":
				if s, ok := parseTOMLStringValue(strings.TrimSpace(val)); ok {
					if name, valid := validDefaultModel(s); valid {
						cfg.profile = name
					}
				}
			}
			continue
		}
		if key != "model" {
			continue
		}
		name, ok := codexProfileSectionName(section)
		if !ok {
			continue
		}
		if _, valid := validDefaultModel(name); !valid {
			continue
		}
		if s, ok := parseTOMLStringValue(strings.TrimSpace(val)); ok {
			if id, valid := validDefaultModel(s); valid {
				cfg.profiles[name] = id
			}
		}
	}
	return cfg
}

func codexProfileSectionName(section string) (string, bool) {
	rest, ok := strings.CutPrefix(section, "profiles.")
	if !ok {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	if rest[0] == '"' || rest[0] == '\'' {
		name, ok := parseTOMLStringValue(rest)
		if !ok || name == "" {
			return "", false
		}
		return name, true
	}
	if strings.ContainsAny(rest, ". \t\"'") {
		return "", false
	}
	return rest, true
}

func codexProfileArg(args []string) string {
	name := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "-p" || a == "--profile":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				name = args[i]
			}
		case strings.HasPrefix(a, "--profile="):
			name = strings.TrimPrefix(a, "--profile=")
		case strings.HasPrefix(a, "-p="):
			name = strings.TrimPrefix(a, "-p=")
		case strings.HasPrefix(a, "-p") && !strings.HasPrefix(a, "--") && len(a) > 2:
			name = strings.TrimPrefix(a[2:], "=")
		default:
			var v string
			switch {
			case a == "-c" || a == "--config":
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
					i++
					v = args[i]
				}
			case strings.HasPrefix(a, "--config="):
				v = strings.TrimPrefix(a, "--config=")
			case strings.HasPrefix(a, "-c="):
				v = strings.TrimPrefix(a, "-c=")
			case strings.HasPrefix(a, "-c") && !strings.HasPrefix(a, "--") && len(a) > 2:
				v = strings.TrimPrefix(a[2:], "=")
			}
			if v != "" {
				if key, value, ok := strings.Cut(v, "="); ok && strings.TrimSpace(key) == "profile" {
					name = strings.Trim(strings.TrimSpace(value), "\"'")
				}
			}
		}
	}
	return strings.TrimSpace(name)
}
