package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"loom/internal/agent/model"
	"loom/internal/configfile"
)

func ConfigPath() (string, error) { return configfile.Path() }

// ProfileInfo is a profile as GET /api/agents/profiles lists it.
type ProfileInfo struct {
	model.Profile
	Version   string
	Available bool
	Source    string // detected or config
}

// Catalog is the detected agent CLIs with ~/.config/loom/config.json applied
// on top (api.md v1.21). A configured profile whose command is a detected CLI
// (same name or same file) renames, re-engines, hides or adds arguments to
// it; any other configured profile is added. Configured profiles come first,
// in their order, then the remaining detected ones. Source says how it was
// found: path, wrapper, alias, usage or config.
func Catalog() ([]ProfileInfo, error) {
	return catalog(DetectedCLIs)
}

// CachedCatalog reads configured profiles and the existing detector result.
// It never starts discovery, probes a CLI or writes the detector cache.
func CachedCatalog() ([]ProfileInfo, error) {
	return catalog(cachedDetectedCLIs)
}

// SnapshotProfiles reads configured and already discovered CLIs without
// scheduling a probe or starting a shell. Detail-only navigation uses it.
func SnapshotProfiles() ([]model.Profile, error) {
	list, err := CachedCatalog()
	if err != nil {
		return nil, err
	}
	return ProfilesFromCatalog(list), nil
}

func catalog(detect func() []CLI) ([]ProfileInfo, error) {
	configured, err := configuredProfiles()
	if err != nil {
		return nil, err
	}
	detected := detect()
	used := make([]bool, len(detected))
	var out []ProfileInfo
	for _, p := range configured {
		if i := matchCLI(detected, used, p.Command); i >= 0 {
			used[i] = true
			d := detected[i]
			source := d.Source
			if source == "" {
				source = "path"
			}
			info := ProfileInfo{Profile: model.Profile{Name: d.Name, Engine: d.Engine, Command: d.Command, Path: d.Path, Args: p.Args, Models: p.Models, FallbackModels: p.FallbackModels, Hidden: p.Hidden, NativeHome: p.NativeHome, Alias: d.Alias}, Version: d.Version, Available: d.Available, Source: source}
			if p.Name != "" {
				info.Name = p.Name
			}
			if p.Engine != "" {
				info.Engine = p.Engine
			}
			out = append(out, info)
			continue
		}
		if p.Name == "" || p.Engine == "" {
			return nil, fmt.Errorf("profile %q is not a detected CLI, so it requires name and engine", p.Command)
		}
		info := ProfileInfo{Profile: p, Source: "config"}
		if p.Alias {
			info.Available = true
		} else if path, err := resolveCommand(p.Command); err == nil {
			info.Path, info.Available = path, true
		}
		out = append(out, info)
	}
	for i, d := range detected {
		if !used[i] {
			source := d.Source
			if source == "" {
				source = "path"
			}
			out = append(out, ProfileInfo{Profile: model.Profile{Name: d.Name, Engine: d.Engine, Command: d.Command, Path: d.Path, Alias: d.Alias}, Version: d.Version, Available: d.Available, Source: source})
		}
	}
	seen := map[string]bool{}
	for i := range out {
		if seen[out[i].Name] {
			if out[i].Source == "config" {
				return nil, fmt.Errorf("duplicate profile name %q", out[i].Name)
			}
			out[i].Name += " (" + out[i].Command + ")"
		}
		seen[out[i].Name] = true
	}
	return out, nil
}

// Profiles is every profile of the catalog, hidden ones included.
func Profiles() ([]model.Profile, error) {
	list, err := Catalog()
	if err != nil {
		return nil, err
	}
	return ProfilesFromCatalog(list), nil
}

// ProfilesFromCatalog extracts the profiles of a catalog the caller already
// loaded, keeping its order and names. A caller that needs both the catalog
// and the profile list reads the configuration once and uses this instead of
// calling Profiles again.
func ProfilesFromCatalog(list []ProfileInfo) []model.Profile {
	out := make([]model.Profile, len(list))
	for i, p := range list {
		out[i] = p.Profile
	}
	return out
}

var configuredProfilesCache struct {
	sync.RWMutex
	path     string
	stamp    string
	profiles []model.Profile
}

func cloneProfiles(src []model.Profile) []model.Profile {
	if src == nil {
		return nil
	}
	out := make([]model.Profile, len(src))
	for i, p := range src {
		p.Args = slices.Clone(p.Args)
		p.Models = slices.Clone(p.Models)
		p.FallbackModels = slices.Clone(p.FallbackModels)
		out[i] = p
	}
	return out
}

func profileClearConfiguredCache(path string) {
	configuredProfilesCache.Lock()
	if configuredProfilesCache.path == path {
		configuredProfilesCache.path = ""
		configuredProfilesCache.stamp = ""
		configuredProfilesCache.profiles = nil
	}
	configuredProfilesCache.Unlock()
}

func profileConfigStable(info os.FileInfo, now time.Time) bool {
	return info.Mode().IsRegular() &&
		now.Sub(info.ModTime()) >= taskLimitsStatStableAge &&
		now.Sub(taskMetaCtime(info)) >= taskLimitsStatStableAge
}

func configuredProfiles() ([]model.Profile, error) {
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	info, statErr := os.Stat(path)
	if os.IsNotExist(statErr) {
		profileClearConfiguredCache(path)
		return nil, nil
	}
	now := time.Now()
	if statErr == nil && profileConfigStable(info, now) {
		stamp := taskFileStamp(info)
		configuredProfilesCache.RLock()
		if configuredProfilesCache.path == path && configuredProfilesCache.stamp == stamp {
			cloned := cloneProfiles(configuredProfilesCache.profiles)
			configuredProfilesCache.RUnlock()
			return cloned, nil
		}
		configuredProfilesCache.RUnlock()
	} else {
		profileClearConfiguredCache(path)
	}

	f, err := os.Open(path)
	if os.IsNotExist(err) {
		profileClearConfiguredCache(path)
		return nil, nil
	}
	if err != nil {
		profileClearConfiguredCache(path)
		return nil, err
	}
	fdInfo, fdStatErr := f.Stat()
	fdNow := time.Now()
	b, readErr := io.ReadAll(f)
	f.Close()
	if readErr != nil {
		profileClearConfiguredCache(path)
		return nil, readErr
	}
	var cfg struct {
		Profiles []model.Profile `json:"profiles"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		profileClearConfiguredCache(path)
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := validateProfiles(cfg.Profiles); err != nil {
		profileClearConfiguredCache(path)
		return nil, err
	}
	if fdStatErr == nil && profileConfigStable(fdInfo, fdNow) {
		stamp := taskFileStamp(fdInfo)
		configuredProfilesCache.Lock()
		configuredProfilesCache.path = path
		configuredProfilesCache.stamp = stamp
		configuredProfilesCache.profiles = cloneProfiles(cfg.Profiles)
		configuredProfilesCache.Unlock()
	} else {
		profileClearConfiguredCache(path)
	}
	return cfg.Profiles, nil
}

// validateProfiles is the schema check shared by the read path and the
// hide/show/add endpoint.
func validateProfiles(list []model.Profile) error {
	seen := map[string]bool{}
	for _, p := range list {
		if p.Command == "" {
			return fmt.Errorf("profile requires a command")
		}
		if p.Engine != "" && p.Engine != "codex" && p.Engine != "claude" && p.Engine != "other" {
			return fmt.Errorf("profile %q: engine must be claude, codex or other", p.Command)
		}
		if model.OneLine(p.Name) != p.Name || model.OneLine(p.Command) != p.Command {
			return fmt.Errorf("profile name and command cannot contain controls")
		}
		if p.Name != "" && seen[p.Name] {
			return fmt.Errorf("duplicate profile name %q", p.Name)
		}
		seen[p.Name] = true
		if p.Path != "" {
			return fmt.Errorf("profile %q: set command, not path", p.Command)
		}
		if p.Engine != "" && p.Engine != "claude" && len(p.FallbackModels) > 0 {
			return fmt.Errorf("profile %q: fallback_models needs a Claude-engine CLI", p.Command)
		}
		if clean, err := cleanFallbackModels(p.FallbackModels); err != nil {
			return fmt.Errorf("profile %q: %w", p.Command, err)
		} else if len(clean) != len(p.FallbackModels) {
			return fmt.Errorf("profile %q: fallback_models has an empty name", p.Command)
		}
	}
	return nil
}

// ErrInvalidFallback is a fallback-model edit the user has to change.
var ErrInvalidFallback = errors.New("备用模型无效")

// cleanFallbackModels trims the names the user typed and drops empty ones.
// A name is one argument value of --fallback-model: no comma, space or
// control, and no leading "-" the CLI would read as another flag.
func cleanFallbackModels(list []string) ([]string, error) {
	var out []string
	for _, name := range list {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if len(name) > 200 || strings.HasPrefix(name, "-") || strings.ContainsFunc(name, func(r rune) bool { return r == ',' || unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return nil, fmt.Errorf("%w：%q 不能含逗号、空白或以 - 开头", ErrInvalidFallback, model.Clip(name, 60))
		}
		out = append(out, name)
	}
	return out, nil
}

// fallbackArgs is --fallback-model for a profile with fallback models
// (FT150-01). Only the Claude launch and task paths call it: other engines
// have no such flag.
func fallbackArgs(p model.Profile) []string {
	if len(p.FallbackModels) == 0 {
		return nil
	}
	return []string{"--fallback-model", strings.Join(p.FallbackModels, ",")}
}

// SetFallbackModels stores the fallback models of the Claude-engine CLI
// command (FT150-01); an empty list removes them. Like EditProfile it keeps
// every other key and profile and creates the entry for a detected CLI.
func SetFallbackModels(command string, models []string) error {
	command = strings.TrimSpace(command)
	models, err := cleanFallbackModels(models)
	if err != nil {
		return err
	}
	catalog, err := Catalog()
	if err != nil {
		return err
	}
	engine := ""
	for _, p := range catalog {
		if p.Command == command {
			engine = p.Engine
			break
		}
	}
	if engine == "" {
		return fmt.Errorf("%w：没有命令为 %q 的 Agent CLI", ErrInvalidFallback, command)
	}
	if engine != "claude" {
		return fmt.Errorf("%w：%s 不是 Claude 系 CLI，没有这个参数", ErrInvalidFallback, command)
	}
	return editProfiles(func(list []model.Profile, index int) ([]model.Profile, error) {
		if index < 0 {
			if len(models) == 0 {
				return nil, configfile.ErrNoChange
			}
			return append(list, model.Profile{Command: command, FallbackModels: models}), nil
		}
		list[index].FallbackModels = models
		if emptyEntry(list[index]) {
			list = append(list[:index], list[index+1:]...)
		}
		return list, nil
	}, command)
}

// ErrInvalidModels is a model-attribution edit the user has to change.
var ErrInvalidModels = errors.New("模型归属无效")

// ErrModelConflict means another profile already owns the exact model.
var ErrModelConflict = errors.New("模型归属冲突")

// SetModels stores the model patterns usage statistics attribute to a CLI.
// Only wrappers in the engine's shared home can receive new declarations;
// declarations left on an own-home wrapper by an older version neither match
// usage nor block a valid shared wrapper. Clearing any profile is allowed.
// The usage page adds exact model names; a new wildcard is refused because a
// shared prefix such as ark/ does not identify one wrapper. Patterns already
// declared by hand stay valid and are checked when an exact name is added.
func SetModels(command string, models []string) error {
	command = strings.TrimSpace(command)
	var cleaned []string
	for _, name := range models {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if len(name) > 200 || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return fmt.Errorf("%w：%q 不能含空白或控制字符", ErrInvalidModels, model.Clip(name, 60))
		}
		if !slices.Contains(cleaned, name) {
			cleaned = append(cleaned, name)
		}
	}
	models = cleaned
	catalog, err := Catalog()
	if err != nil {
		return err
	}
	targetName, engine := command, ""
	for _, p := range catalog {
		if p.Command == command {
			targetName, engine = p.Name, p.Engine
			break
		}
	}
	if engine != "claude" && engine != "codex" {
		return fmt.Errorf("%w：没有命令为 %q 的 Claude/Codex CLI", ErrInvalidModels, command)
	}
	homeKinds := map[string]WrapperHomeKind{}
	if len(models) > 0 {
		for _, p := range catalog {
			kind := WrapperOwnHome
			if (p.Engine == "claude" || p.Engine == "codex") && p.NativeHome == "" && filepath.Base(p.Command) != p.Engine {
				kind, _ = WrapperUsageHome(p.Profile)
			}
			homeKinds[p.Command] = kind
		}
		switch homeKinds[command] {
		case WrapperSharedHome:
			// Only a wrapper in the engine's shared home is visible to cliOf.
		case WrapperUnresolvedHome:
			return fmt.Errorf("%w：这个 CLI 的目录无法确定，不能认领；请先声明 native_home", ErrInvalidModels)
		default:
			return fmt.Errorf("%w：这个 CLI 有自己的目录，用量已单独统计，不需要认领", ErrInvalidModels)
		}
	}
	return editProfiles(func(list []model.Profile, index int) ([]model.Profile, error) {
		var previous []string
		if index >= 0 {
			previous = list[index].Models
		}
		for _, name := range models {
			// An unchanged hand-written pattern is preserved; the page's new
			// attribution must always be one complete model name.
			if strings.ContainsAny(name, "*?[\\") && !slices.Contains(previous, name) {
				return nil, fmt.Errorf("%w：%q 含通配符；认领必须精确到完整模型名", ErrInvalidModels, name)
			}
			for i, other := range list {
				if i == index || homeKinds[other.Command] != WrapperSharedHome {
					continue
				}
				for _, pattern := range other.Models {
					matched, err := pathpkg.Match(pattern, name)
					if err == nil && matched {
						return nil, fmt.Errorf("%w：%q 已由 %s 的规则 %q 匹配，不能同时归到 %s；请先移除原归属", ErrModelConflict, name, ProfileID(other), pattern, targetName)
					}
				}
			}
		}
		if index < 0 {
			if len(models) == 0 {
				return nil, configfile.ErrNoChange
			}
			return append(list, model.Profile{Command: command, Models: models}), nil
		}
		if slices.Equal(previous, models) {
			return nil, configfile.ErrNoChange
		}
		list[index].Models = models
		if emptyEntry(list[index]) {
			list = append(list[:index], list[index+1:]...)
		}
		return list, nil
	}, command)
}

// emptyEntry is a config entry that changes nothing about its detected CLI.
func emptyEntry(p model.Profile) bool {
	return p.Name == "" && p.Engine == "" && len(p.Args) == 0 && p.NativeHome == "" && len(p.Models) == 0 && !p.Alias && !p.Hidden && len(p.FallbackModels) == 0
}

// ErrInvalidProfile is an edit the caller must correct, rather than an I/O error.
var ErrInvalidProfile = errors.New("Agent CLI 配置无效")

// ProfileEdit distinguishes an omitted field from an explicit empty value.
type ProfileEdit struct {
	Name   *string   `json:"name"`
	Engine *string   `json:"engine"`
	Args   *[]string `json:"args"`
}

func invalidProfile(format string, args ...any) error {
	return fmt.Errorf("%w：%s", ErrInvalidProfile, fmt.Sprintf(format, args...))
}

// EditProfile applies a small, explicit change to the profiles array in
// config.json, keeping every other top-level key and every unrelated profile:
//
//	hide: {command, hidden:true} (creates the entry when the CLI was detected)
//	show: hidden:false, and removes an entry that has nothing left to say
//	add:  {command, name, engine, args}; set: only the supplied fields
//
// The file is rewritten atomically under the shared config.json lock.
func EditProfile(action, command string, patch ProfileEdit) error {
	command = strings.TrimSpace(command)
	if command == "" {
		return invalidProfile("profile requires a command")
	}
	return editProfiles(func(list []model.Profile, index int) ([]model.Profile, error) {
		switch action {
		case "hide":
			if index < 0 {
				list = append(list, model.Profile{Command: command, Hidden: true})
			} else {
				list[index].Hidden = true
			}
		case "show":
			if index < 0 {
				return nil, configfile.ErrNoChange
			}
			list[index].Hidden = false
			if emptyEntry(list[index]) {
				list = append(list[:index], list[index+1:]...)
			}
		case "add", "set":
			if action == "add" && (patch.Name == nil || *patch.Name == "" || patch.Engine == nil || *patch.Engine == "") {
				return nil, invalidProfile("手动添加需要 name 和 engine")
			}
			if action == "set" && patch.Name == nil && patch.Engine == nil && patch.Args == nil {
				return nil, invalidProfile("set 需要 name、engine 或 args")
			}
			detected := DetectedCLIs()
			isDetected := matchCLI(detected, make([]bool, len(detected)), command) >= 0
			if action == "set" && index < 0 && !isDetected {
				return nil, invalidProfile("没有命令为 %q 的 Agent CLI；用 worker add 添加", command)
			}
			if index < 0 {
				list = append(list, model.Profile{Command: command})
				index = len(list) - 1
			}
			if patch.Name != nil {
				list[index].Name = *patch.Name
			}
			if patch.Engine != nil {
				list[index].Engine = *patch.Engine
			}
			if patch.Args != nil {
				list[index].Args = *patch.Args
			}
			if !isDetected && (list[index].Name == "" || list[index].Engine == "") {
				return nil, invalidProfile("未检测到的 CLI 需要 name 和 engine")
			}
		default:
			return nil, invalidProfile("未知操作 %q", action)
		}
		return list, nil
	}, command)
}

// editProfiles rewrites the profiles array of config.json atomically under
// the shared lock: edit gets the list and the index of command's entry (-1
// without one) and returns the new list.
func editProfiles(edit func(list []model.Profile, index int) ([]model.Profile, error), command string) error {
	if command == "" {
		return fmt.Errorf("profile requires a command")
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		var list []model.Profile
		if raw, ok := cfg["profiles"]; ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("读取 %s 的 profiles 失败：%w", path, err)
			}
		}
		index := -1
		for i := range list {
			if list[i].Command == command {
				index = i
				break
			}
		}
		list, err := edit(list, index)
		if err != nil {
			return err
		}
		if err := validateProfiles(list); err != nil {
			return invalidProfile("%v", err)
		}
		raw, err := json.Marshal(list)
		if err != nil {
			return err
		}
		cfg["profiles"] = raw
		return nil
	})
}

// ValidateProfiles is the configured-profile schema check (FT28-01 import).
func ValidateProfiles(list []model.Profile) error { return validateProfiles(list) }

// ConfiguredProfiles is the profiles array of config.json as written.
func ConfiguredProfiles() ([]model.Profile, error) { return configuredProfiles() }

// ProfileID is a configured profile's identity (BG482-01): its name, or its
// command for an unnamed entry that only adjusts a detected CLI. Profiles of
// one command with other arguments are different profiles.
func ProfileID(p model.Profile) string {
	if p.Name != "" {
		return p.Name
	}
	return p.Command
}

// ImportProfiles merges imported profiles into config.json (FT28-01): an
// entry with the same identity (ProfileID, the export's key) is replaced,
// any other is appended; unrelated profiles and top-level keys stay. One
// write under the shared lock.
func ImportProfiles(in []model.Profile) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		var list []model.Profile
		if raw, ok := cfg["profiles"]; ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("读取 %s 的 profiles 失败：%w", path, err)
			}
		}
		for _, p := range in {
			p.Path = ""
			i := profileIndex(list, p)
			if i < 0 {
				list = append(list, p)
			} else {
				list[i] = p
			}
		}
		if err := validateProfiles(list); err != nil {
			return err
		}
		raw, err := json.Marshal(list)
		if err != nil {
			return err
		}
		cfg["profiles"] = raw
		return nil
	})
}

func profileIndex(list []model.Profile, p model.Profile) int {
	for i := range list {
		if ProfileID(list[i]) == ProfileID(p) {
			return i
		}
	}
	return -1
}

// matchCLI finds the unused detected CLI a configured command names: its
// file name, its path, or a path resolving to the same file.
func matchCLI(detected []CLI, used []bool, command string) int {
	direct := -1
	hasEarlierReal := false
	for i, d := range detected {
		if used[i] {
			continue
		}
		if d.Command == command || d.Path == command {
			if d.real != "" || !hasEarlierReal {
				return i
			}
			direct = i
			break
		}
		if d.real != "" {
			hasEarlierReal = true
		}
	}
	if !hasEarlierReal {
		return direct
	}
	limit := len(detected)
	if direct >= 0 {
		limit = direct
	}
	if path, err := resolveCommand(command); err == nil {
		if real, err := filepath.EvalSymlinks(path); err == nil && real != "" {
			for i := 0; i < limit; i++ {
				if !used[i] && detected[i].real == real {
					return i
				}
			}
		}
	}
	return direct
}

// Executable is the file a profile starts: its detected path while it is
// still there, else its command looked up on PATH and in ~/.local/bin.
func Executable(p model.Profile) (string, error) {
	if p.Path != "" {
		if info, err := os.Stat(p.Path); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return p.Path, nil
		}
	}
	return resolveCommand(p.Command)
}

func Available(p model.Profile) bool {
	if p.Alias {
		return true
	}
	_, err := Executable(p)
	return err == nil
}
