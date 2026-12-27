package providers

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"loom/internal/redact"
)

const (
	maxModelDiscoveryBytes = 256 << 10
	maxModelLabelRunes     = 80
)

// ModelDiscoveryOptions configures read-only local model candidate discovery
// for one CLI engine. No network calls or subprocesses are executed, and no
// secret values or local filesystem paths are included in the result.
type ModelDiscoveryOptions struct {
	Engine                string
	NativeHome            string
	HomeDir               string
	CWD                   string
	ExecutablePath        string
	OverrideSettingsPaths []string
	ProfileArgs           []string
	ProfileModels         []string
	FallbackModels        []string
	Observed              string
	Selection             string
	Tiers                 []ModelTier
}

// DiscoveredModel is one validated local model candidate and the non-path
// source tags where it was observed or configured.
type DiscoveredModel struct {
	ID      string   `json:"id"`
	Label   string   `json:"label,omitempty"`
	Sources []string `json:"sources"`
}

// DiscoverLocalModelsResult holds validated local model candidates together
// with whether a Claude settings file strictly restricted the available set
// via enforceAvailableModels or modelPicker.replaceBuiltInOptions.
type DiscoverLocalModelsResult struct {
	Models     []DiscoveredModel
	Restricted bool
}

var claudeModelEnvKeys = []string{
	"ANTHROPIC_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"CLAUDE_CODE_SUBAGENT_MODEL",
}

var codexModelEnvKeys = []string{
	"CODEX_MODEL",
	"OPENAI_MODEL",
}

// DiscoverLocalModels collects static, validated model IDs for opts.Engine from
// observed/launch state, profile metadata, configured tiers, local engine
// settings/config files, and shell wrapper scripts. It performs strictly
// bounded local file reads (<= 256 KiB), never runs commands or network calls,
// never reads secret keys, and never returns local filesystem paths.
func DiscoverLocalModels(opts ModelDiscoveryOptions) []DiscoveredModel {
	return DiscoverLocalModelsDetailed(opts).Models
}

// DiscoverLocalModelsDetailed performs DiscoverLocalModels and also reports
// whether a Claude settings layer enforced a restricted model set.
func DiscoverLocalModelsDetailed(opts ModelDiscoveryOptions) DiscoverLocalModelsResult {
	if opts.Engine != "claude" && opts.Engine != "codex" {
		return DiscoverLocalModelsResult{Models: []DiscoveredModel{}}
	}
	out := []DiscoveredModel{}
	index := map[string]int{}
	add := func(raw, source, label string) {
		id, ok := validDiscoveredModel(raw)
		if !ok {
			return
		}
		if i, seen := index[id]; seen {
			if !slices.Contains(out[i].Sources, source) {
				out[i].Sources = append(out[i].Sources, source)
			}
			if out[i].Label == "" && label != "" {
				out[i].Label = label
			}
			return
		}
		index[id] = len(out)
		out = append(out, DiscoveredModel{ID: id, Label: label, Sources: []string{source}})
	}

	if opts.Engine == "claude" {
		home := opts.HomeDir
		if home == "" {
			home, _ = os.UserHomeDir()
		}

		type claudeSettingsLayer struct {
			path     string
			source   string
			override bool
			data     claudeSettingsData
		}
		seenFiles := map[string]bool{}
		var layers []claudeSettingsLayer
		addLayer := func(rawPath, source string, override bool) bool {
			if rawPath == "" {
				return false
			}
			clean, ok := resolveSettingsPath(rawPath, opts.CWD, home)
			if !ok || seenFiles[clean] {
				return false
			}
			seenFiles[clean] = true
			data, ok := readClaudeModelSettings(clean)
			if !ok {
				return false
			}
			layers = append(layers, claudeSettingsLayer{
				path:     clean,
				source:   source,
				override: override,
				data:     data,
			})
			return true
		}

		// Inspect settings in highest-to-lowest priority order:
		// 1. Explicit --settings override paths
		// 2. Wrapper-discovered direct --settings paths (and template JSON fallback
		//    only when no explicit/direct --settings file was readable)
		// 3. Project .claude/settings.local.json and settings.json
		// 4. User NativeHome/settings.local.json and settings.json
		loadedOverride := false
		for _, p := range opts.OverrideSettingsPaths {
			if addLayer(p, "settings", true) {
				loadedOverride = true
			}
		}
		if opts.ExecutablePath != "" {
			directPaths, templatePaths := wrapperStaticClaudeSettings(opts.ExecutablePath, opts.CWD, home)
			for _, p := range directPaths {
				if addLayer(p, "wrapper", true) {
					loadedOverride = true
				}
			}
			if !loadedOverride {
				for _, p := range templatePaths {
					addLayer(p, "wrapper", true)
				}
			}
		}
		if opts.CWD != "" {
			addLayer(filepath.Join(opts.CWD, ".claude", "settings.local.json"), "project_settings", false)
			addLayer(filepath.Join(opts.CWD, ".claude", "settings.json"), "project_settings", false)
		}
		if opts.NativeHome != "" {
			addLayer(filepath.Join(opts.NativeHome, "settings.local.json"), "settings", false)
			addLayer(filepath.Join(opts.NativeHome, "settings.json"), "settings", false)
		}

		// Merge effective Claude settings top-down so higher-priority layers win
		// per field (including explicit empty lists and false overrides).
		labels := map[string]string{}
		var (
			effectiveEnforce      *bool
			effectiveReplace      *bool
			effectiveAvail        []claudeModelEntry
			effectiveAvailSource  string
			hasEffectiveAvail     bool
			effectivePicker       []claudeModelEntry
			effectivePickerSource string
			hasEffectivePicker    bool
		)
		for _, layer := range layers {
			for id, lbl := range layer.data.Labels {
				if lbl != "" && labels[id] == "" {
					labels[id] = lbl
				}
			}
			if effectiveEnforce == nil && layer.data.EnforceAvailableModels != nil {
				effectiveEnforce = layer.data.EnforceAvailableModels
			}
			if effectiveReplace == nil && layer.data.ReplaceBuiltInOptions != nil {
				effectiveReplace = layer.data.ReplaceBuiltInOptions
			}
			if !hasEffectiveAvail && layer.data.HasAvailableModels {
				hasEffectiveAvail = true
				effectiveAvail = layer.data.AvailableModels
				effectiveAvailSource = layer.source
			}
			if !hasEffectivePicker && layer.data.HasPickerOptions {
				hasEffectivePicker = true
				effectivePicker = layer.data.PickerOptions
				effectivePickerSource = layer.source
			}
		}

		labelFor := func(raw string) string {
			id, ok := validDiscoveredModel(raw)
			if !ok {
				return ""
			}
			return labels[id]
		}

		// Check whether merged settings declare an authoritative restricted set.
		enforceActive := effectiveEnforce != nil && *effectiveEnforce && len(effectiveAvail) > 0
		replaceActive := effectiveReplace != nil && *effectiveReplace && len(effectivePicker) > 0
		if enforceActive || replaceActive {
			type declaredEntry struct {
				id     string
				label  string
				source string
			}
			var declared []declaredEntry
			seenDeclared := map[string]bool{}
			appendDeclared := func(entries []claudeModelEntry, source string, allow map[string]bool) {
				for _, e := range entries {
					if seenDeclared[e.ID] || (allow != nil && !allow[e.ID]) {
						continue
					}
					seenDeclared[e.ID] = true
					lbl := labels[e.ID]
					if lbl == "" {
						lbl = e.Label
					}
					declared = append(declared, declaredEntry{id: e.ID, label: lbl, source: source})
				}
			}
			switch {
			case enforceActive && replaceActive:
				allowed := make(map[string]bool, len(effectiveAvail))
				for _, e := range effectiveAvail {
					allowed[e.ID] = true
				}
				appendDeclared(effectivePicker, effectivePickerSource, allowed)
				if len(declared) == 0 {
					appendDeclared(effectiveAvail, effectiveAvailSource, nil)
				}
			case replaceActive:
				appendDeclared(effectivePicker, effectivePickerSource, nil)
			case enforceActive:
				appendDeclared(effectiveAvail, effectiveAvailSource, nil)
			}
			if len(declared) > 0 {
				add(opts.Observed, "observed", labelFor(opts.Observed))
				add(opts.Selection, "launch", labelFor(opts.Selection))
				for _, entry := range declared {
					add(entry.id, entry.source, entry.label)
				}
				return DiscoverLocalModelsResult{Models: out, Restricted: true}
			}
		}

		// Non-restricted Claude discovery: merge all local sources in standard order.
		addLabeled := func(raw, source string) {
			id, ok := validDiscoveredModel(raw)
			if !ok {
				return
			}
			add(id, source, labels[id])
		}

		addLabeled(opts.Observed, "observed")
		addLabeled(opts.Selection, "launch")
		if _, pinned := splitModelArgs(opts.ProfileArgs, opts.Engine); pinned != "" {
			addLabeled(pinned, "profile")
		}
		for _, m := range opts.ProfileModels {
			addLabeled(m, "profile")
		}
		for _, m := range opts.FallbackModels {
			addLabeled(m, "profile")
		}
		for _, t := range opts.Tiers {
			addLabeled(t.Model, "tier")
		}

		for _, layer := range layers {
			if !layer.override {
				continue
			}
			for _, id := range layer.data.allModelIDs() {
				addLabeled(id, layer.source)
			}
		}
		// Preserve historical settings -> project_settings ordering when unrestricted.
		emitNonOverride := func(source string) {
			for i := len(layers) - 1; i >= 0; i-- {
				layer := layers[i]
				if layer.override || layer.source != source {
					continue
				}
				for _, id := range layer.data.allModelIDs() {
					addLabeled(id, layer.source)
				}
			}
		}
		emitNonOverride("settings")
		emitNonOverride("project_settings")

		if opts.ExecutablePath != "" {
			for _, id := range wrapperStaticModels(opts.ExecutablePath, opts.Engine) {
				addLabeled(id, "wrapper")
			}
		}
		return DiscoverLocalModelsResult{Models: out, Restricted: false}
	}

	// Codex discovery (unrestricted).
	add(opts.Observed, "observed", "")
	add(opts.Selection, "launch", "")

	if _, pinned := splitModelArgs(opts.ProfileArgs, opts.Engine); pinned != "" {
		add(pinned, "profile", "")
	}
	for _, m := range opts.ProfileModels {
		add(m, "profile", "")
	}
	for _, m := range opts.FallbackModels {
		add(m, "profile", "")
	}
	for _, t := range opts.Tiers {
		add(t.Model, "tier", "")
	}

	readFiles := map[string]bool{}
	readCodex := func(path string) {
		if path == "" {
			return
		}
		clean := filepath.Clean(path)
		if readFiles[clean] {
			return
		}
		readFiles[clean] = true
		for _, id := range codexConfigModels(clean) {
			add(id, "codex_config", "")
		}
	}
	if opts.NativeHome != "" {
		readCodex(filepath.Join(opts.NativeHome, "config.toml"))
	}
	if opts.CWD != "" {
		readCodex(filepath.Join(opts.CWD, ".codex", "config.toml"))
	}

	if opts.ExecutablePath != "" {
		for _, id := range wrapperStaticModels(opts.ExecutablePath, opts.Engine) {
			add(id, "wrapper", "")
		}
	}

	return DiscoverLocalModelsResult{Models: out, Restricted: false}
}

// ExtractSettingsPathsFromArgs extracts local file paths passed to Claude's
// --settings <path> or --settings=<path> flags, safely resolving ~/ and
// relative paths against home and cwd. Inline JSON values, URLs, unexpanded
// shell expressions, and unresolvable relative paths are ignored.
func ExtractSettingsPathsFromArgs(args []string, cwd, home string) []string {
	var out []string
	addPath := func(raw string) {
		p, ok := resolveSettingsPath(raw, cwd, home)
		if ok && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--settings" {
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				addPath(args[i])
			}
			continue
		}
		if val, ok := strings.CutPrefix(a, "--settings="); ok {
			addPath(val)
		}
	}
	return out
}

func resolveSettingsPath(raw, cwd, home string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" || len(p) > 4096 || !utf8.ValidString(p) {
		return "", false
	}
	var ok bool
	if p, ok = unquoteSettingsPath(p); !ok || strings.TrimSpace(p) == "" {
		return "", false
	}
	if strings.HasPrefix(p, "{") || strings.HasPrefix(p, "[") {
		return "", false
	}
	if strings.ContainsAny(p, "$`\x00\r\n") || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return "", false
	}
	if strings.Contains(p, "://") {
		return "", false
	}
	if strings.HasPrefix(p, "~/") {
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home == "" || !filepath.IsAbs(home) {
			return "", false
		}
		p = filepath.Join(home, p[2:])
	} else if strings.HasPrefix(p, "~") {
		return "", false
	} else if !filepath.IsAbs(p) {
		if cwd == "" || !filepath.IsAbs(cwd) {
			return "", false
		}
		p = filepath.Join(cwd, p)
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) || len(clean) > 4096 {
		return "", false
	}
	return clean, true
}

func unquoteSettingsPath(p string) (string, bool) {
	if len(p) == 0 {
		return "", false
	}
	switch p[0] {
	case '\'':
		if len(p) < 2 || p[len(p)-1] != '\'' {
			return "", false
		}
		inner := p[1 : len(p)-1]
		if strings.ContainsRune(inner, '\'') {
			return "", false
		}
		return inner, inner != ""
	case '"':
		if len(p) < 2 || p[len(p)-1] != '"' {
			return "", false
		}
		var b strings.Builder
		escaped := false
		for i := 1; i < len(p)-1; i++ {
			c := p[i]
			if escaped {
				if c == '"' || c == '\\' {
					b.WriteByte(c)
				} else {
					b.WriteByte('\\')
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				return "", false
			}
			b.WriteByte(c)
		}
		if escaped {
			return "", false
		}
		inner := b.String()
		return inner, inner != ""
	}
	return p, true
}

func isJSONFilePath(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".json")
}

func validDiscoveredModel(raw string) (string, bool) {
	id := strings.TrimSpace(raw)
	if id == "" || id == "<synthetic>" || !utf8.ValidString(id) || strings.ContainsRune(id, utf8.RuneError) || validTaskModel(id) != nil {
		return "", false
	}
	// Reject unexpanded shell syntax, quotes, URLs, or local filesystem path forms.
	if strings.ContainsAny(id, "$`\"';\\") || strings.Contains(id, "://") {
		return "", false
	}
	if strings.HasPrefix(id, "/") || strings.HasPrefix(id, "./") || strings.HasPrefix(id, "../") || strings.HasPrefix(id, "~/") {
		return "", false
	}
	return id, true
}

func looksLikeLocalPathToken(tok string) bool {
	if strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") || strings.HasPrefix(tok, "~/") ||
		(len(tok) > 1 && strings.HasPrefix(tok, "/")) {
		return true
	}
	if len(tok) >= 3 && ((tok[0] >= 'a' && tok[0] <= 'z') || (tok[0] >= 'A' && tok[0] <= 'Z')) && tok[1] == ':' && tok[2] == '/' {
		return true
	}
	return false
}

func cleanModelLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !utf8.ValidString(s) || strings.ContainsRune(s, utf8.RuneError) || strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return ""
	}
	if strings.ContainsAny(s, "$`\\;") || strings.Contains(s, "://") || strings.HasPrefix(s, "/") {
		return ""
	}
	for _, field := range strings.Fields(s) {
		tok := strings.Trim(field, "([{\"'`)]},")
		if looksLikeLocalPathToken(tok) {
			return ""
		}
		if idx := strings.IndexAny(tok, "=:"); idx >= 0 {
			val := strings.Trim(tok[idx+1:], "([{\"'`)]},")
			if looksLikeLocalPathToken(val) {
				return ""
			}
		}
	}
	// Check for secrets before any length bounding so truncated tokens cannot slip past.
	if redact.Text(s) != s {
		return ""
	}
	if utf8.RuneCountInString(s) > maxModelLabelRunes {
		s = strings.TrimSpace(string([]rune(s)[:maxModelLabelRunes]))
	}
	return s
}

func readBoundedLocalFile(path string, limit int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, false
	}
	return b, true
}

type claudeModelEntry struct {
	ID    string
	Label string
}

type claudeSettingsData struct {
	Model                  string
	DefaultEnvModel        string
	HasAvailableModels     bool
	AvailableModels        []claudeModelEntry
	HasPickerOptions       bool
	PickerOptions          []claudeModelEntry
	EnvModels              []string
	Labels                 map[string]string
	EnforceAvailableModels *bool
	ReplaceBuiltInOptions  *bool
}

func (d claudeSettingsData) allModelIDs() []string {
	var out []string
	if d.Model != "" {
		out = append(out, d.Model)
	}
	for _, e := range d.AvailableModels {
		out = append(out, e.ID)
	}
	for _, e := range d.PickerOptions {
		out = append(out, e.ID)
	}
	out = append(out, d.EnvModels...)
	return out
}

type claudeSettingsCacheEntry struct {
	stamp string
	data  claudeSettingsData
	ok    bool
}

var claudeSettingsDataCache = struct {
	mu      sync.Mutex
	entries map[string]claudeSettingsCacheEntry
}{}

func cloneClaudeSettingsData(d claudeSettingsData) claudeSettingsData {
	out := d
	if d.AvailableModels != nil {
		out.AvailableModels = slices.Clone(d.AvailableModels)
	}
	if d.PickerOptions != nil {
		out.PickerOptions = slices.Clone(d.PickerOptions)
	}
	if d.EnvModels != nil {
		out.EnvModels = slices.Clone(d.EnvModels)
	}
	if d.Labels != nil {
		out.Labels = maps.Clone(d.Labels)
	}
	if d.EnforceAvailableModels != nil {
		v := *d.EnforceAvailableModels
		out.EnforceAvailableModels = &v
	}
	if d.ReplaceBuiltInOptions != nil {
		v := *d.ReplaceBuiltInOptions
		out.ReplaceBuiltInOptions = &v
	}
	return out
}

func readClaudeModelSettings(path string) (claudeSettingsData, bool) {
	info, statErr := os.Stat(path)
	if statErr != nil || !info.Mode().IsRegular() || info.Size() > maxModelDiscoveryBytes {
		return claudeSettingsData{}, false
	}
	stamp := taskFileStamp(info)
	claudeSettingsDataCache.mu.Lock()
	if cached, hit := claudeSettingsDataCache.entries[path]; hit && cached.stamp == stamp {
		claudeSettingsDataCache.mu.Unlock()
		return cloneClaudeSettingsData(cached.data), cached.ok
	}
	claudeSettingsDataCache.mu.Unlock()

	b, ok := readBoundedLocalFile(path, maxModelDiscoveryBytes)
	var parsed claudeSettingsData
	if ok {
		parsed, ok = parseClaudeModelSettings(b)
	}
	if after, aerr := os.Stat(path); aerr == nil && after.Mode().IsRegular() && taskFileStamp(after) == stamp && StampTranscript(after).Stable() {
		claudeSettingsDataCache.mu.Lock()
		if claudeSettingsDataCache.entries == nil || len(claudeSettingsDataCache.entries) >= maxDefaultModelCacheEntries {
			claudeSettingsDataCache.entries = make(map[string]claudeSettingsCacheEntry)
		}
		claudeSettingsDataCache.entries[path] = claudeSettingsCacheEntry{
			stamp: stamp,
			data:  cloneClaudeSettingsData(parsed),
			ok:    ok,
		}
		claudeSettingsDataCache.mu.Unlock()
	}
	return parsed, ok
}

func parseClaudeModelSettings(b []byte) (claudeSettingsData, bool) {
	var doc struct {
		Model                  string          `json:"model"`
		AvailableModels        json.RawMessage `json:"availableModels"`
		EnforceAvailableModels *bool           `json:"enforceAvailableModels"`
		ModelPicker            *struct {
			Options               json.RawMessage `json:"options"`
			ReplaceBuiltInOptions *bool           `json:"replaceBuiltInOptions"`
		} `json:"modelPicker"`
		Env map[string]any `json:"env"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return claudeSettingsData{}, false
	}

	res := claudeSettingsData{
		Labels:                 map[string]string{},
		EnforceAvailableModels: doc.EnforceAvailableModels,
	}
	if id, valid := validDiscoveredModel(doc.Model); valid {
		res.Model = id
	}
	if raw := bytes.TrimSpace(doc.AvailableModels); len(raw) > 0 && raw[0] == '[' {
		var list []any
		if json.Unmarshal(raw, &list) == nil {
			res.HasAvailableModels = true
			for _, elem := range list {
				switch v := elem.(type) {
				case string:
					if id, valid := validDiscoveredModel(v); valid {
						res.AvailableModels = append(res.AvailableModels, claudeModelEntry{ID: id})
					}
				case map[string]any:
					if id, valid := validDiscoveredModel(firstNonEmpty(str(v["id"]), str(v["model"]))); valid {
						lbl := cleanModelLabel(str(v["label"]))
						if lbl != "" && res.Labels[id] == "" {
							res.Labels[id] = lbl
						}
						res.AvailableModels = append(res.AvailableModels, claudeModelEntry{ID: id, Label: lbl})
					}
				}
			}
		}
	}
	if doc.ModelPicker != nil {
		res.ReplaceBuiltInOptions = doc.ModelPicker.ReplaceBuiltInOptions
		if raw := bytes.TrimSpace(doc.ModelPicker.Options); len(raw) > 0 && raw[0] == '[' {
			var options []struct {
				Model string `json:"model"`
				ID    string `json:"id"`
				Label string `json:"label"`
			}
			if json.Unmarshal(raw, &options) == nil {
				res.HasPickerOptions = true
				for _, opt := range options {
					if id, valid := validDiscoveredModel(firstNonEmpty(opt.Model, opt.ID)); valid {
						lbl := cleanModelLabel(opt.Label)
						if lbl != "" {
							// modelPicker.options[].label is the explicit picker label.
							res.Labels[id] = lbl
						}
						res.PickerOptions = append(res.PickerOptions, claudeModelEntry{ID: id, Label: lbl})
					}
				}
			}
		}
	}
	if doc.Env != nil {
		for _, k := range claudeModelEnvKeys {
			if s, ok := doc.Env[k].(string); ok {
				if id, valid := validDiscoveredModel(s); valid {
					res.EnvModels = append(res.EnvModels, id)
					if k == "ANTHROPIC_MODEL" && res.DefaultEnvModel == "" {
						res.DefaultEnvModel = id
					}
				}
			}
		}
	}
	return res, true
}

type wrapperClaudeSettingsCacheEntry struct {
	stamp     string
	direct    []string
	templates []string
}

var wrapperClaudeSettingsCache = struct {
	mu      sync.Mutex
	entries map[string]wrapperClaudeSettingsCacheEntry
}{}

// wrapperStaticClaudeSettings statically extracts local .json settings file
// paths passed to Claude's --settings flag (directly or via a template JSON
// variable used to generate the runtime --settings file) from a shell wrapper
// script. It returns direct --settings paths (highest priority first) and
// template fallback paths separately, never executes commands, and never reads
// non-script binaries.
func wrapperStaticClaudeSettings(path, cwd, home string) (direct, templates []string) {
	info, statErr := os.Stat(path)
	if statErr != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	stamp := taskFileStamp(info)
	key := path + "\x00" + cwd + "\x00" + home
	wrapperClaudeSettingsCache.mu.Lock()
	if cached, hit := wrapperClaudeSettingsCache.entries[key]; hit && cached.stamp == stamp {
		wrapperClaudeSettingsCache.mu.Unlock()
		return slices.Clone(cached.direct), slices.Clone(cached.templates)
	}
	wrapperClaudeSettingsCache.mu.Unlock()

	var hdr [shebangHeaderMax]byte
	shebang, body, isScript, keep := readScriptCandidate(path, info.Size(), &hdr, shellOrNodeShebang)
	if isScript && keep && !nodeShebang(shebang) {
		direct, templates = wrapperStaticClaudeSettingsBytes(path, body, cwd, home)
	}
	if after, aerr := os.Stat(path); aerr == nil && after.Mode().IsRegular() && taskFileStamp(after) == stamp && StampTranscript(after).Stable() {
		wrapperClaudeSettingsCache.mu.Lock()
		if wrapperClaudeSettingsCache.entries == nil || len(wrapperClaudeSettingsCache.entries) >= maxDefaultModelCacheEntries {
			wrapperClaudeSettingsCache.entries = make(map[string]wrapperClaudeSettingsCacheEntry)
		}
		wrapperClaudeSettingsCache.entries[key] = wrapperClaudeSettingsCacheEntry{
			stamp:     stamp,
			direct:    slices.Clone(direct),
			templates: slices.Clone(templates),
		}
		wrapperClaudeSettingsCache.mu.Unlock()
	}
	return direct, templates
}

// wrapperStaticClaudeSettingsBytes is wrapperStaticClaudeSettings on script
// bytes already read (bounded by the caller), so callers that cache file reads
// can avoid re-opening the script.
func wrapperStaticClaudeSettingsBytes(path string, body []byte, cwd, home string) (direct, templates []string) {
	text := body
	if i := bytes.IndexByte(body, '\n'); i >= 0 {
		text = body[i+1:]
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	vars := newScriptVars()
	if home != "" {
		vars.env = map[string]string{"HOME": home}
	}

	lines := shellLines(string(text))
	jsonVars := map[string]string{}
	var jsonVarOrder []string
	var directSettings []string
	hasSettingsFlag := false
	settingsTargetVars := map[string]bool{}
	settingsTargetRaw := map[string]bool{}

	recordSettingsArg := func(rawVal, expandedVal string) {
		hasSettingsFlag = true
		if p, ok := resolveSettingsPath(expandedVal, cwd, home); ok && isJSONFilePath(p) {
			directSettings = append(directSettings, p)
		}
		for _, name := range extractShellVarRefs(rawVal) {
			if !isSystemEnvVar(name) {
				settingsTargetVars[name] = true
			}
		}
		if trimmed := strings.TrimSpace(rawVal); trimmed != "" {
			settingsTargetRaw[trimmed] = true
		}
	}

	scanArgsForSettings := func(rawArgs, expandedArgs []string) {
		for i := 0; i < len(rawArgs); i++ {
			ra := rawArgs[i]
			ea := ra
			if i < len(expandedArgs) {
				ea = expandedArgs[i]
			}
			if ra == "--" {
				break
			}
			if ra == "--settings" {
				if i+1 < len(rawArgs) && !strings.HasPrefix(rawArgs[i+1], "-") {
					i++
					ev := rawArgs[i]
					if i < len(expandedArgs) {
						ev = expandedArgs[i]
					}
					recordSettingsArg(rawArgs[i], ev)
				}
				continue
			}
			if rawVal, ok := strings.CutPrefix(ra, "--settings="); ok {
				expVal := rawVal
				if ev, eok := strings.CutPrefix(ea, "--settings="); eok {
					expVal = ev
				}
				recordSettingsArg(rawVal, expVal)
			}
		}
	}

	expandSlice := func(toks []string) []string {
		out := make([]string, len(toks))
		for i, t := range toks {
			if x, ok := vars.expand(t); ok {
				out[i] = x
			} else {
				out[i] = t
			}
		}
		return out
	}

	for _, line := range lines {
		if name, ok := staticScriptDirAssignment(line, path); ok {
			vars.vals[name] = filepath.Dir(path)
			delete(vars.unknown, name)
			continue
		}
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
				name, raw, ok := strings.Cut(t, "=")
				if !ok {
					continue
				}
				if v, expanded := vars.expand(raw); expanded {
					if p, rok := resolveSettingsPath(v, cwd, home); rok && isJSONFilePath(p) {
						if _, seen := jsonVars[name]; !seen {
							jsonVarOrder = append(jsonVarOrder, name)
						}
						jsonVars[name] = p
					}
				}
			}
		}
		// Inspect array assignments like ARGS=(--settings "$SETTINGS_FILE") and ARGS+=(--settings "$SETTINGS_FILE").
		if len(assignToks) >= 3 && (strings.HasSuffix(assignToks[0], "=") || strings.HasSuffix(assignToks[0], "+=")) && assignToks[1] == "(" {
			end := slices.Index(assignToks[2:], ")")
			if end > 0 {
				inner := assignToks[2 : 2+end]
				scanArgsForSettings(inner, expandSlice(inner))
			}
		}
		// Inspect `set -- ... --settings ...`.
		if len(toks) >= 3 && toks[0] == "set" && toks[1] == "--" {
			scanArgsForSettings(toks[2:], expandSlice(toks[2:]))
		}

		vars.assign(line)

		for _, inv := range lineCommands(line) {
			if inv.word == "" || !isWrapperModelCommand(inv.word) {
				continue
			}
			expanded := vars.invocation(inv)
			if !isWrapperModelCommand(expanded.word) {
				continue
			}
			scanArgsForSettings(inv.args, expanded.args)
		}
	}

	if !hasSettingsFlag {
		return nil, nil
	}

	// Preserve CLI last-flag-wins precedence: later --settings paths come first.
	for i := len(directSettings) - 1; i >= 0; i-- {
		p := directSettings[i]
		if p != "" && isJSONFilePath(p) && !slices.Contains(direct, p) {
			direct = append(direct, p)
		}
	}

	// Linked template discovery: inspect command segments that reference a
	// --settings target variable or path (excluding the --settings invocation
	// itself so unrelated flags like --mcp-config are never mistaken for a
	// settings template) and also reference a static local .json template file.
	addTemplate := func(p string) {
		if p != "" && isJSONFilePath(p) && !slices.Contains(direct, p) && !slices.Contains(templates, p) {
			templates = append(templates, p)
		}
	}
	for _, line := range lines {
		for _, seg := range splitShellCommandSegments(shellTokens(line)) {
			if tokensContainSettingsFlag(seg) || !tokensReferenceSettingsTarget(seg, settingsTargetVars, settingsTargetRaw) {
				continue
			}
			for _, tok := range seg {
				backupRef := false
				for _, name := range extractShellVarRefs(tok) {
					if isBackupSettingsVarName(name) {
						backupRef = true
						break
					}
				}
				if backupRef {
					continue
				}
				for _, name := range extractShellVarRefs(tok) {
					if settingsTargetVars[name] {
						continue
					}
					if p := jsonVars[name]; p != "" {
						addTemplate(p)
					}
				}
				if assignmentWord(tok) || strings.HasPrefix(tok, "-") {
					continue
				}
				cand := strings.TrimLeft(tok, "<>")
				if cand == "" || settingsTargetRaw[cand] {
					continue
				}
				if expanded, ok := vars.expand(cand); ok {
					if p, rok := resolveSettingsPath(expanded, cwd, home); rok && isJSONFilePath(p) {
						addTemplate(p)
					}
				}
			}
		}
	}

	// Fallback when --settings uses a runtime target generated outside a single
	// shell command segment (for example via an inline heredoc reading exported env).
	if len(direct) == 0 && len(templates) == 0 {
		for _, name := range jsonVarOrder {
			if !settingsTargetVars[name] && !isBackupSettingsVarName(name) && isLikelySettingsVarName(name) {
				addTemplate(jsonVars[name])
			}
		}
	}

	return direct, templates
}

func splitShellCommandSegments(toks []string) [][]string {
	var segs [][]string
	start := 0
	for i := 0; i < len(toks); i++ {
		if toks[i] == ";" || (toks[i] == "&" && i+1 < len(toks) && toks[i+1] == "&") || (toks[i] == "|" && i+1 < len(toks) && toks[i+1] == "|") {
			if i > start {
				segs = append(segs, toks[start:i])
			}
			if toks[i] != ";" {
				i++
			}
			start = i + 1
		}
	}
	if start < len(toks) {
		segs = append(segs, toks[start:])
	}
	return segs
}

func tokensContainSettingsFlag(toks []string) bool {
	for _, t := range toks {
		if t == "--settings" || strings.HasPrefix(t, "--settings=") {
			return true
		}
	}
	return false
}

func staticScriptDirAssignment(line, scriptPath string) (string, bool) {
	if !filepath.IsAbs(scriptPath) {
		return "", false
	}
	s := strings.TrimSpace(line)
	for _, kw := range []string{"export ", "readonly ", "local "} {
		if strings.HasPrefix(s, kw) {
			s = strings.TrimSpace(strings.TrimPrefix(s, kw))
		}
	}
	name, rhs, ok := strings.Cut(s, "=")
	if !ok || !shellName(name) {
		return "", false
	}
	rhs = strings.TrimSpace(rhs)
	if len(rhs) >= 2 && rhs[0] == '"' && rhs[len(rhs)-1] == '"' {
		rhs = strings.TrimSpace(rhs[1 : len(rhs)-1])
	}
	switch rhs {
	case `$(dirname "$0")`, `$(dirname $0)`,
		`$(dirname "${BASH_SOURCE[0]}")`, `$(dirname ${BASH_SOURCE[0]})`,
		`$(cd "$(dirname "$0")" && pwd)`, `$(cd $(dirname $0) && pwd)`,
		`$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)`, `$(cd $(dirname "${BASH_SOURCE[0]}") && pwd)`:
		return name, true
	}
	return "", false
}

func extractShellVarRefs(s string) []string {
	var out []string
	add := func(name string) {
		if shellName(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			continue
		}
		if s[i+1] == '{' {
			start := i + 2
			j := start
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || j > start && s[j] >= '0' && s[j] <= '9') {
				j++
			}
			if j > start {
				add(s[start:j])
			}
			continue
		}
		start := i + 1
		j := start
		for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || j > start && s[j] >= '0' && s[j] <= '9') {
			j++
		}
		if j > start {
			add(s[start:j])
		}
	}
	return out
}

func isSystemEnvVar(name string) bool {
	switch name {
	case "HOME", "USER", "UID", "EUID", "TMPDIR", "XDG_RUNTIME_DIR",
		"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
		"PATH", "PWD", "OLDPWD", "SHELL", "TERM":
		return true
	}
	return false
}

func tokensReferenceSettingsTarget(toks []string, targetVars, targetRaw map[string]bool) bool {
	for _, tok := range toks {
		for _, ref := range extractShellVarRefs(tok) {
			if targetVars[ref] {
				return true
			}
		}
		if targetRaw[tok] || targetRaw[strings.TrimLeft(tok, "<>")] {
			return true
		}
		if name, _, ok := strings.Cut(tok, "="); ok && targetVars[name] {
			return true
		}
	}
	if len(toks) > 1 && toks[0] == "export" {
		for _, tok := range toks[1:] {
			name, _, _ := strings.Cut(tok, "=")
			if targetVars[name] {
				return true
			}
		}
	}
	return false
}

// isBackupSettingsVarName recognizes variables used to save or restore the
// user's main settings (for example MAIN_SETTINGS) rather than a wrapper
// template. They must not become settings templates.
func isBackupSettingsVarName(name string) bool {
	for _, token := range strings.FieldsFunc(strings.ToUpper(name), func(r rune) bool { return r < 'A' || r > 'Z' }) {
		switch token {
		case "MAIN", "BACKUP", "ORIG", "ORIGINAL", "RESTORE", "SAVE", "SAVED", "OLD":
			return true
		}
	}
	return false
}

func isLikelySettingsVarName(name string) bool {
	upper := strings.ToUpper(name)
	if strings.Contains(upper, "MCP") {
		return false
	}
	for _, kw := range []string{"TEMPLATE", "SETTING", "CONFIG", "PROFILE", "MODEL", "CLAUDE"} {
		if strings.Contains(upper, kw) {
			return true
		}
	}
	return false
}

func codexConfigModels(path string) []string {
	b, ok := readBoundedLocalFile(path, maxModelDiscoveryBytes)
	if !ok {
		return nil
	}
	return parseCodexConfigModels(b)
}

// parseCodexConfigModels statically extracts top-level `model = "..."` and
// `[profiles.*]` `model = "..."` string values from Codex's config.toml,
// ignoring comments and all unrelated sections/keys.
func parseCodexConfigModels(data []byte) []string {
	var out []string
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") {
				// Array-of-tables: neither top-level nor a [profiles.<name>] table.
				section = "[]"
				continue
			}
			if header, ok := parseTOMLTableHeader(line); ok {
				section = header
			}
			continue
		}
		if section != "" && !isCodexProfileSection(section) {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "model" {
			continue
		}
		if s, ok := parseTOMLStringValue(strings.TrimSpace(val)); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseTOMLTableHeader(line string) (string, bool) {
	// Walk past the opening '[' until the matching ']' outside quotes.
	var quote byte
	escaped := false
	for i := 1; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && escaped {
				escaped = false
				continue
			}
			if quote == '"' && c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case ']':
			rest := strings.TrimSpace(line[i+1:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", false
			}
			return strings.TrimSpace(line[1:i]), true
		case '#':
			return "", false
		}
	}
	return "", false
}

// isCodexProfileSection matches `[profiles.<name>]` (single sub-table under
// `profiles`) and rejects deeper sub-tables like `[profiles.fast.mcp_servers]`.
func isCodexProfileSection(section string) bool {
	rest, ok := strings.CutPrefix(section, "profiles.")
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return false
	}
	// Quoted single profile key: profiles."my.profile" or profiles.'my.profile'
	if rest[0] == '"' || rest[0] == '\'' {
		q := rest[0]
		escaped := false
		for i := 1; i < len(rest); i++ {
			if q == '"' && escaped {
				escaped = false
				continue
			}
			if q == '"' && rest[i] == '\\' {
				escaped = true
				continue
			}
			if rest[i] == q {
				return i == len(rest)-1 && i > 1
			}
		}
		return false
	}
	return !strings.ContainsAny(rest, ". \t")
}

// parseTOMLStringValue decodes a single-line TOML basic ("...") or literal
// ('...') string value, ignoring any trailing # comment.
func parseTOMLStringValue(val string) (string, bool) {
	if len(val) < 2 {
		return "", false
	}
	// Reject multiline triple-quoted strings.
	if strings.HasPrefix(val, `"""`) || strings.HasPrefix(val, `'''`) {
		return "", false
	}
	switch val[0] {
	case '\'':
		end := strings.IndexByte(val[1:], '\'')
		if end < 0 {
			return "", false
		}
		rest := strings.TrimSpace(val[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", false
		}
		return val[1 : end+1], true
	case '"':
		var b strings.Builder
		escaped := false
		for i := 1; i < len(val); i++ {
			c := val[i]
			if escaped {
				switch c {
				case '"', '\\':
					b.WriteByte(c)
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case 'r':
					b.WriteByte('\r')
				default:
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				rest := strings.TrimSpace(val[i+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", false
				}
				return b.String(), true
			}
			b.WriteByte(c)
		}
		return "", false
	}
	return "", false
}

func isAllowlistedModelEnv(engine, name string) bool {
	switch engine {
	case "claude":
		return slices.Contains(claudeModelEnvKeys, name)
	case "codex":
		return slices.Contains(codexModelEnvKeys, name)
	}
	return false
}

func wrapperStaticModels(path, engine string) []string {
	var hdr [shebangHeaderMax]byte
	shebang, body, isScript, keep := readScriptCandidate(path, -1, &hdr, shellOrNodeShebang)
	if !isScript || !keep || nodeShebang(shebang) {
		return nil
	}
	text := body
	if i := bytes.IndexByte(body, '\n'); i >= 0 {
		text = body[i+1:]
	}
	vars := newScriptVars()
	var out []string
	recordEnvAssign := func(t string) {
		name, raw, ok := strings.Cut(t, "=")
		if !ok || !isAllowlistedModelEnv(engine, name) {
			return
		}
		if v, expanded := vars.expand(raw); expanded && v != "" {
			out = append(out, v)
		}
	}
	for _, line := range shellLines(string(text)) {
		// Record allowlisted model env assignments per line before vars.assign
		// collapses conflicting branches (e.g. if/case) to unknown.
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
				recordEnvAssign(t)
			}
		}
		vars.assign(line)
		for _, inv := range lineCommands(line) {
			for _, envAssign := range inv.env {
				recordEnvAssign(envAssign)
			}
			if inv.word == "" || !isWrapperModelCommand(inv.word) {
				continue
			}
			inv = vars.invocation(inv)
			if _, name := splitModelArgs(inv.args, engine); name != "" {
				out = append(out, name)
			}
		}
	}
	names := make([]string, 0, len(vars.vals))
	for name := range vars.vals {
		if isAllowlistedModelEnv(engine, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		out = append(out, vars.vals[name])
	}
	return out
}

func allAssignmentWords(toks []string) bool {
	for _, t := range toks {
		if !assignmentWord(t) {
			return false
		}
	}
	return true
}

func isWrapperModelCommand(word string) bool {
	switch filepath.Base(word) {
	case "", "echo", "printf", "export", "unset", "set", "shift", "cd", "return", "exit",
		"true", "false", "test", "[", "[[", "grep", "egrep", "fgrep", "rg", "sed", "awk",
		"cat", "head", "tail", "ls", "mkdir", "rm", "cp", "mv", "ln", "chmod", "chown", "sleep",
		"curl", "wget", "python", "python3", "perl", "ruby", "git", "install", "uname", "sysctl",
		"jq", "find", "xargs", "date", "mktemp", "stat", "touch", "dirname", "basename",
		"readlink", "realpath", "tar", "gzip", "unzip", "ssh", "scp", "rsync", "timeout", "nc",
		"ps", "pgrep", "pkill", "kill", "id", "whoami", "tee", "tr", "cut", "sort", "uniq",
		"wc", "which", "command", "env":
		return false
	}
	return true
}
