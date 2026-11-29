package devicetools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"loom/internal/configfile"
)

// Settings live in the runtime's existing config.json, shared with the Mac
// bridge. A verified install becomes active only after its directory exists.
type Settings struct {
	Disabled bool   `json:"disabled,omitempty"`
	Path     string `json:"path,omitempty"`
	Version  string `json:"version,omitempty"`
}

var component = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+\-]{0,95}$`)

func ReadSettings() (map[string]Settings, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return nil, err
	}
	return decodeSettings(cfg["deviceTools"])
}

func decodeSettings(raw json.RawMessage) (map[string]Settings, error) {
	settings := map[string]Settings{}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return nil, fmt.Errorf("设备插件配置损坏：%w", err)
		}
		if settings == nil {
			return nil, fmt.Errorf("设备插件配置必须是对象")
		}
	}
	for id, s := range settings {
		if !component.MatchString(id) || (s.Version != "" && !component.MatchString(s.Version)) || (s.Path != "" && !filepath.IsAbs(s.Path)) {
			return nil, fmt.Errorf("设备插件 %s 的路径或版本无效", id)
		}
	}
	return settings, nil
}

func editSettings(id string, edit func(*Settings)) error {
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		settings, err := decodeSettings(cfg["deviceTools"])
		if err != nil {
			return err
		}
		s := settings[id]
		edit(&s)
		settings[id] = s
		raw, err := json.Marshal(settings)
		if err == nil {
			cfg["deviceTools"] = raw
		}
		return err
	})
}

func Configure(id string, enabled bool, path string) error {
	if !component.MatchString(id) {
		return fmt.Errorf("插件 ID 无效")
	}
	if path != "" {
		info, err := os.Stat(path)
		if !filepath.IsAbs(path) || err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			return fmt.Errorf("请选择本地可执行文件的绝对路径")
		}
	}
	return editSettings(id, func(s *Settings) { s.Disabled = !enabled; s.Path = path })
}

func (s Spec) Active() (Spec, Settings, error) {
	settings, err := ReadSettings()
	if err != nil {
		return s, Settings{}, err
	}
	cfg := settings[s.PublicIDString()]
	if cfg.Version != "" {
		s.Version = cfg.Version
	}
	return s, cfg, nil
}

func (s Spec) Activate() error {
	if !component.MatchString(s.Version) || len(s.BinRelPaths) == 0 || s.InstalledBinary(s.BinRelPaths[0]) == "" {
		return fmt.Errorf("设备工具 %s 的版本 %s 尚未完整安装", s.ID, s.Version)
	}
	return editSettings(s.PublicIDString(), func(cfg *Settings) { cfg.Version = s.Version; cfg.Path = "" })
}
