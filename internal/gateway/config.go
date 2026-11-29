package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"loom/internal/paths"
)

// DefaultListen is where the gateway listens unless config.json says
// otherwise.
const DefaultListen = "0.0.0.0:6779"

// Dir is the gateway's private directory: $XDG_CONFIG_HOME/loom/gateway
// (default ~/.config/loom/gateway), created 0700.
func Dir() (string, error) {
	base, err := paths.ConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "gateway")
	if err := paths.PrivateDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// ListenAddress reads gateway.listen from ~/.config/loom/config.json; a
// missing file or key means DefaultListen.
func ListenAddress() (string, error) {
	base, err := paths.ConfigDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(base, "config.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultListen, nil
	}
	if err != nil {
		return "", err
	}
	var cfg struct {
		Gateway struct {
			Listen string `json:"listen"`
		} `json:"gateway"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return "", fmt.Errorf("读取 %s：%w", path, err)
	}
	if cfg.Gateway.Listen == "" {
		return DefaultListen, nil
	}
	if _, _, err := net.SplitHostPort(cfg.Gateway.Listen); err != nil {
		return "", fmt.Errorf("%s 的 gateway.listen %q 不是 <地址>:<端口>", path, cfg.Gateway.Listen)
	}
	return cfg.Gateway.Listen, nil
}
