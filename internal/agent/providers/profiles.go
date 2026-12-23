package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// it. Unmatched hide overrides wait for discovery. Configured profiles come
// first, in their order, then the remaining detected ones. Source says how
// it was found: path, wrapper, alias, usage or config.
func Catalog() ([]ProfileInfo, error) {
	configured, err := configuredProfiles()
	if err != nil {
		return nil, err
	}
	snap := detectCLIs(false, configured)
	return mergeCatalog(configured, snap.clis, snap.cold)
}

// CachedCatalog reads configured profiles and the existing detector result.
// It never starts discovery, probes a CLI or writes the detector cache.
func CachedCatalog() ([]ProfileInfo, error) {
	configured, err := configuredProfiles()
	if err != nil {
		return nil, err
	}
	return catalog(configured, cachedDetectedCLIs(configured))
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

// A manually configured file may have no detectable agent signature. It
// still owns the bare command for both profile selection and editing.
func hasConfiguredFile(configured []model.Profile, command string) bool {
	return slices.ContainsFunc(configured, func(p model.Profile) bool {
		return !p.Alias && p.Name != "" && p.Engine != "" && p.Command == command
	})
}

func (d CLI) profile(p model.Profile, configured []model.Profile) ProfileInfo {
	p.NamedAlias = d.Alias && p.Name != ""
	if p.Name == "" && d.Alias && d.Name == d.Command && hasConfiguredFile(configured, d.Command) {
		d.Name += aliasProfileSuffix
	}
	p.Name = firstNonEmpty(p.Name, d.Name)
	p.Engine = firstNonEmpty(p.Engine, d.Engine)
	p.Links = slices.Clone(d.Links)
	// Detection groups symlinks under one command, but a wrapper may use
	// its invocation path to select an account.
	if !d.Alias && filepath.IsAbs(p.Command) {
		d.Path = p.Command
		// Only an explicitly configured path identifies this account. A
		// bare command may resolve to that same path with a different home.
		p.Links = append(p.Links, p.Command)
	} else if link := d.linkPaths[p.Command]; link != "" {
		d.Path = link
	} else if p.Command != "" && p.Command != d.Command {
		// matchCLI also recognizes links without a wrapper signature.
		if path, err := resolveCommand(p.Command); err == nil {
			d.Path = path
			p.Links = append(p.Links, p.Command)
		}
	}
	p.Command, p.Path, p.Alias = d.Command, d.Path, d.Alias
	return ProfileInfo{Profile: p, Version: d.Version, Available: d.Available, Source: firstNonEmpty(d.Source, "path")}
}

func catalog(configured []model.Profile, detected []CLI) ([]ProfileInfo, error) {
	return mergeCatalog(configured, detected, false)
}

func mergeCatalog(configured []model.Profile, detected []CLI, cold bool) ([]ProfileInfo, error) {
	used := make([]bool, len(detected))
	var out []ProfileInfo
	for _, p := range configured {
		if i := matchConfiguredCLI(detected, used, configured, p); i >= 0 {
			used[i] = true
			out = append(out, detected[i].profile(p, configured))
			continue
		}
		if p.Name == "" || p.Engine == "" {
			// Discovery supplies missing fields. Unmatched hide overrides
			// also survive uninstallation after discovery has finished.
			if cold || p.Hidden {
				continue
			}
			return nil, fmt.Errorf("profile %q is not a detected CLI, so it requires name and engine", p.Command)
		}
		p.NamedAlias = p.Alias
		info := ProfileInfo{Profile: p, Source: "config"}
		if !p.Alias {
			if path, err := resolveCommand(p.Command); err == nil {
				info.Path, info.Available = path, true
			}
		}
		out = append(out, info)
	}
	for i, d := range detected {
		if !used[i] {
			out = append(out, d.profile(model.Profile{}, configured))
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
	var stamp string
	if statErr == nil && profileConfigStable(info, time.Now()) {
		stamp = taskFileStamp(info)
		configuredProfilesCache.RLock()
		if configuredProfilesCache.path == path && configuredProfilesCache.stamp == stamp {
			cloned := cloneProfiles(configuredProfilesCache.profiles)
			configuredProfilesCache.RUnlock()
			return cloned, nil
		}
		configuredProfilesCache.RUnlock()
	}

	// Use config.json's empty-file and version rules without migrating on read.
	doc, err := configfile.Kind.LoadReadOnly(path)
	if err != nil || doc.Data == nil {
		profileClearConfiguredCache(path)
		return nil, err
	}
	var cfg struct {
		Profiles []model.Profile `json:"profiles"`
	}
	if err := json.Unmarshal(doc.Data, &cfg); err != nil {
		profileClearConfiguredCache(path)
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := validateProfiles(cfg.Profiles); err != nil {
		profileClearConfiguredCache(path)
		return nil, err
	}
	// LoadReadOnly opens by name. Only cache a file stable across that read.
	if stamp == "" {
		profileClearConfiguredCache(path)
		return cfg.Profiles, nil
	}
	if current, err := os.Stat(path); err == nil && taskFileStamp(current) == stamp {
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
	return SetFallbackModelsContext(context.Background(), command, models)
}

func SetFallbackModelsContext(ctx context.Context, command string, models []string) error {
	command = strings.TrimSpace(command)
	models, err := cleanFallbackModels(models)
	if err != nil {
		return err
	}
	profiles, detected, err := modelEditProfiles(ctx, command)
	if err != nil {
		return err
	}
	target, ok := CommandProfile(profiles, command)
	if !ok {
		return fmt.Errorf("%w：没有命令为 %q 的 Agent CLI", ErrInvalidFallback, command)
	}
	if target.Engine != "claude" {
		return fmt.Errorf("%w：%s 不是 Claude 系 CLI，没有这个参数", ErrInvalidFallback, command)
	}
	return editProfiles(func(list []model.Profile, index int) ([]model.Profile, error) {
		if index < 0 {
			if len(models) == 0 {
				return nil, configfile.ErrNoChange
			}
			return append(list, model.Profile{Command: command, Alias: target.Alias, FallbackModels: models}), nil
		}
		list[index].Alias = target.Alias
		list[index].FallbackModels = models
		return list, nil
	}, command, !target.Alias, detected)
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
	return SetModelsContext(context.Background(), command, models)
}

func SetModelsContext(ctx context.Context, command string, models []string) error {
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
	profiles, detected, err := modelEditProfiles(ctx, command)
	if err != nil {
		return err
	}
	target, ok := CommandProfile(profiles, command)
	if !ok || target.Engine != "claude" && target.Engine != "codex" {
		return fmt.Errorf("%w：没有命令为 %q 的 Claude/Codex CLI", ErrInvalidModels, command)
	}
	// Profiles of the same executable may declare different native homes.
	homeKinds := map[string]WrapperHomeKind{}
	if len(models) > 0 {
		for _, p := range profiles {
			kind := WrapperOwnHome
			if (p.Engine == "claude" || p.Engine == "codex") && p.NativeHome == "" && !IsNativeCommand(p) {
				kind, _ = WrapperUsageHome(p)
			}
			homeKinds[p.Name] = kind
		}
		switch homeKinds[target.Name] {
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
				if i == index || len(other.Models) == 0 {
					continue
				}
				if other.Name == "" {
					// An unnamed path override is listed by the detected command.
					if j := matchConfiguredCLI(detected, nil, list, other); j >= 0 {
						other.Command, other.Alias = detected[j].Command, detected[j].Alias
					}
					if j := commandProfileIndex(profiles, other.Command, other.Alias); j >= 0 {
						other.Name = profiles[j].Name
					}
				}
				if kind, found := homeKinds[other.Name]; !found || kind != WrapperSharedHome {
					continue
				}
				for _, pattern := range other.Models {
					matched, err := pathpkg.Match(pattern, name)
					if err == nil && matched {
						return nil, fmt.Errorf("%w：%q 已由 %s 的规则 %q 匹配，不能同时归到 %s；请先移除原归属", ErrModelConflict, name, ProfileID(other), pattern, target.Name)
					}
				}
			}
		}
		if index < 0 {
			if len(models) == 0 {
				return nil, configfile.ErrNoChange
			}
			return append(list, model.Profile{Command: command, Alias: target.Alias, Models: models}), nil
		}
		if slices.Equal(previous, models) {
			return nil, configfile.ErrNoChange
		}
		list[index].Alias = target.Alias
		list[index].Models = models
		return list, nil
	}, command, !target.Alias, detected)
}

// emptyEntry is a config entry that changes nothing about its detected CLI.
func emptyEntry(p model.Profile) bool {
	return p.Name == "" && p.Engine == "" && len(p.Args) == 0 && p.NativeHome == "" && len(p.Models) == 0 && !p.Hidden && len(p.FallbackModels) == 0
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
	return EditProfileContext(context.Background(), action, command, patch)
}

// An incomplete catalog can assign a file's edit to a same-name alias.
func editCLIs(ctx context.Context, command string, configured []model.Profile) ([]CLI, error) {
	snap := detectCLIs(false, configured)
	if snap.pending != nil && (snap.cold || matchCLI(snap.clis, nil, command) < 0) {
		if err := waitCLIPass(ctx, snap.pending); err != nil {
			return nil, err
		}
		return cachedDetectedCLIs(configured), nil
	}
	return snap.clis, ctx.Err()
}

func modelEditProfiles(ctx context.Context, command string) ([]model.Profile, []CLI, error) {
	configured, err := configuredProfiles()
	if err != nil {
		return nil, nil, err
	}
	detected, err := editCLIs(ctx, command, configured)
	if err != nil {
		return nil, nil, err
	}
	list, err := catalog(configured, detected)
	return ProfilesFromCatalog(list), detected, err
}

// EditProfileContext lets the caller leave discovery before taking the config lock.
func EditProfileContext(ctx context.Context, action, command string, patch ProfileEdit) error {
	command = strings.TrimSpace(command)
	if err := validateProfiles([]model.Profile{{Command: command}}); err != nil {
		return invalidProfile("%v", err)
	}
	// An existing file and a shell alias can share a name. Resolve their
	// order before editing either one. A manual addition needs no discovery.
	var detected []CLI
	if action == "hide" || action == "show" || action == "set" {
		var err error
		detected, err = editCLIs(ctx, command, aliasHints())
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch action {
	case "hide", "show":
		return setProfileHidden(command, action == "hide", detected)
	case "add", "set":
		i := matchCLI(detected, nil, command)
		alias := i >= 0 && detected[i].Alias
		return editProfiles(func(list []model.Profile, index int) ([]model.Profile, error) {
			if action == "add" && (patch.Name == nil || *patch.Name == "" || patch.Engine == nil || *patch.Engine == "") {
				return nil, invalidProfile("手动添加需要 name 和 engine")
			}
			if action == "set" && patch.Name == nil && patch.Engine == nil && patch.Args == nil {
				return nil, invalidProfile("set 需要 name、engine 或 args")
			}
			isDetected := i >= 0
			if action == "set" && index < 0 && !isDetected {
				return nil, invalidProfile("没有命令为 %q 的 Agent CLI；用 worker add 添加", command)
			}
			if index < 0 {
				list = append(list, model.Profile{Command: command, Alias: alias})
				index = len(list) - 1
			} else if alias && !hasConfiguredFile(list, command) {
				// Preserve a legacy alias when adding a name and engine.
				list[index].Alias = true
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
			return list, nil
		}, command, action == "add" || i >= 0 && !alias, detected)
	default:
		return invalidProfile("未知操作 %q", action)
	}
}

// setProfileHidden only changes hidden. Keep extension fields on this entry
// and every other profile, including fields this version does not understand.
func setProfileHidden(command string, hidden bool, detected []CLI) error {
	target := matchCLI(detected, nil, command)
	alias := target >= 0 && detected[target].Alias
	return updateProfiles(func(list []model.Profile, entries profileEntries) (profileEntries, error) {
		if err := validateProfiles(list); err != nil {
			return nil, err
		}
		index := profileEditIndex(list, command, detected, target, false)
		wasHidden := index >= 0 && list[index].Hidden
		if wasHidden == hidden {
			return nil, configfile.ErrNoChange
		}
		if index < 0 && target < 0 {
			return nil, invalidProfile("没有命令为 %q 的 Agent CLI；请重新检测或用 worker add 添加", command)
		}
		if index < 0 {
			name, err := json.Marshal(command)
			if err != nil {
				return nil, err
			}
			index = len(entries)
			entries = append(entries, map[string]json.RawMessage{"command": name})
		}
		entry := entries[index]
		for key := range entry {
			if strings.EqualFold(key, "hidden") {
				delete(entry, key)
			}
		}
		if hidden {
			if alias && !hasConfiguredFile(list, command) {
				entry["alias"] = json.RawMessage("true")
			}
			entry["hidden"] = json.RawMessage("true")
		} else {
			p := list[index]
			p.Hidden = false
			if emptyEntry(p) && !hasProfileExtensions(entry) {
				entries = slices.Delete(entries, index, index+1)
			} else if (p.Name == "" || p.Engine == "") && target < 0 {
				return nil, invalidProfile("未检测到 %q；请重新检测或补全 name 和 engine 后再显示", command)
			}
		}
		return entries, nil
	})
}

// Keep local extension fields out of the exported Profile but preserve them
// when a different profile is imported or a known field is edited.
type profileEntries []map[string]json.RawMessage

func profileExtension(key string) bool {
	switch strings.ToLower(key) {
	case "command", "name", "engine", "args", "models", "fallback_models", "alias", "native_home", "path", "hidden":
		return false
	}
	return true
}

func hasProfileExtensions(entry map[string]json.RawMessage) bool {
	for key := range entry {
		if profileExtension(key) {
			return true
		}
	}
	return false
}

func (entries profileEntries) put(index int, p model.Profile) (profileEntries, error) {
	if index < 0 {
		index = len(entries)
		entries = append(entries, nil)
	}
	for key := range entries[index] {
		if !profileExtension(key) {
			delete(entries[index], key)
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return entries, json.Unmarshal(raw, &entries[index])
}

// CommandProfile is the target of a command-only edit. A file takes
// precedence over a shell entry, then the first profile of that kind wins.
func CommandProfile(list []model.Profile, command string) (model.Profile, bool) {
	i := commandProfileIndex(list, command, false)
	if i < 0 {
		return model.Profile{}, false
	}
	return list[i], true
}

// Command-only edits prefer a file in the catalog. When editing an alias
// in config, prefer its explicit override over a legacy command-only entry.
func commandProfileIndex(list []model.Profile, command string, preferAlias bool) int {
	fallback := -1
	for i, p := range list {
		if p.Command != command && !slices.Contains(p.Links, command) {
			continue
		}
		if p.Alias == preferAlias {
			return i
		}
		if fallback < 0 {
			fallback = i
		}
	}
	return fallback
}

// Catalog lists the detected command even if the first matching profile
// names an absolute path or another symlink to the same executable.
func profileEditIndex(list []model.Profile, command string, detected []CLI, target int, hasFile bool) int {
	if filepath.IsAbs(command) {
		if i := slices.IndexFunc(list, func(p model.Profile) bool { return !p.Alias && p.Command == command }); i >= 0 {
			return i
		}
	}
	if target >= 0 && !detected[target].Alias {
		return slices.IndexFunc(list, func(p model.Profile) bool {
			return matchConfiguredCLI(detected, nil, list, p) == target
		})
	}
	hasFile = hasFile || hasConfiguredFile(list, command)
	i := commandProfileIndex(list, command, !hasFile)
	if i >= 0 && hasFile && list[i].Alias {
		return -1 // the file has no override yet
	}
	return i
}

// An edit changes one profile or appends it. Keep unrelated entries intact.
func editProfiles(edit func(list []model.Profile, index int) ([]model.Profile, error), command string, hasFile bool, detected []CLI) error {
	target := matchCLI(detected, nil, command)
	return updateProfiles(func(list []model.Profile, entries profileEntries) (profileEntries, error) {
		index := profileEditIndex(list, command, detected, target, hasFile)
		list, err := edit(list, index)
		if err != nil {
			return nil, err
		}
		if err := validateProfiles(list); err != nil {
			return nil, invalidProfile("%v", err)
		}
		if index < 0 {
			return entries.put(-1, list[len(list)-1])
		}
		if emptyEntry(list[index]) && !hasProfileExtensions(entries[index]) {
			return slices.Delete(entries, index, index+1), nil
		}
		return entries.put(index, list[index])
	})
}

// Read and validate typed fields, then write only the edited JSON entries
// under the shared config lock.
func updateProfiles(edit func([]model.Profile, profileEntries) (profileEntries, error)) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		var list []model.Profile
		var entries profileEntries
		if raw, ok := cfg["profiles"]; ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("读取 %s 的 profiles 失败：%w", path, err)
			}
			if err := json.Unmarshal(raw, &entries); err != nil {
				return err
			}
		}
		entries, err := edit(list, entries)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(entries)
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
// command for an unnamed override. An alias override and a file override
// for the same command can coexist in an exported configuration.
func ProfileID(p model.Profile) string {
	if p.Name != "" {
		return p.Name
	}
	if p.Alias {
		return p.Command + aliasProfileSuffix
	}
	return p.Command
}

// ImportProfiles merges imported profiles into config.json (FT28-01): an
// entry with the same identity (ProfileID, the export's key) is replaced,
// any other is appended; unrelated profiles and top-level keys stay. One
// write under the shared lock.
func ImportProfiles(in []model.Profile) error {
	return updateProfiles(func(list []model.Profile, entries profileEntries) (profileEntries, error) {
		for _, p := range in {
			p.Path = ""
			i := profileIndex(list, p)
			var err error
			entries, err = entries.put(i, p)
			if err != nil {
				return nil, err
			}
			if i < 0 {
				list = append(list, p)
			} else {
				list[i] = p
			}
		}
		return entries, validateProfiles(list)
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

// An explicit alias must never inherit a same-name file's launch path or
// permissions. Conversely, a second profile of a file still runs the file.
func matchConfiguredCLI(detected []CLI, used []bool, configured []model.Profile, p model.Profile) int {
	if p.Alias {
		for i, d := range detected {
			if d.Alias && d.Command == p.Command {
				return i
			}
		}
		return -1
	}
	// Complete profiles can share a detected executable. Falling back to
	// the daemon's PATH for the second account can select a different file.
	complete := p.Name != "" && p.Engine != ""
	if complete {
		used = nil
	}
	i := matchCLI(detected, used, p.Command)
	if i >= 0 && detected[i].Alias {
		for j, d := range detected {
			if !d.Alias && (d.Command == p.Command || slices.Contains(d.Links, p.Command)) {
				return j
			}
		}
		// Only a legacy override that needs discovery can bind to a sole
		// alias. A complete command profile always runs the file.
		if complete || slices.ContainsFunc(configured, func(other model.Profile) bool {
			return other.Alias && other.Command == p.Command
		}) {
			return -1
		}
	}
	return i
}

// matchCLI finds the unused detected CLI a configured command names: its
// file name, its path, or a path resolving to the same file. A nil used
// slice searches all entries.
func matchCLI(detected []CLI, used []bool, command string) int {
	direct := -1
	hasEarlierReal := false
	for i, d := range detected {
		if used != nil && used[i] {
			continue
		}
		if d.Command == command || d.Path == command || slices.Contains(d.Links, command) {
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
				if (used == nil || !used[i]) && detected[i].real == real {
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
	if p.Alias {
		return "", fmt.Errorf("%q is a login-shell alias or function, not an executable", p.Command)
	}
	if p.Path != "" {
		if info, err := os.Stat(p.Path); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return p.Path, nil
		}
	}
	return resolveCommand(p.Command)
}

func Available(p model.Profile) bool {
	if p.Alias {
		return slices.ContainsFunc(cachedDetectedCLIs(aliasHints()), func(d CLI) bool {
			return d.Alias && d.Command == p.Command && d.Available
		})
	}
	_, err := Executable(p)
	return err == nil
}
