package providers

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
)

func ensureArgoCLISymlink(binDir, cli, executable string) error {
	if err := os.Symlink(executable, cli); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if old, readErr := os.Readlink(cli); readErr == nil && old == executable {
			return nil
		}
		var b [8]byte
		if _, rerr := rand.Read(b[:]); rerr != nil {
			return rerr
		}
		tmp := filepath.Join(binDir, ".argo-cli."+hex.EncodeToString(b[:]))
		if err := os.Symlink(executable, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, cli); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

// The session-local CLI survives upgrades through the stable loomd link.
// Its guide stays in the binary and is read only when requested; no skill
// catalog or full command list is added to an ordinary conversation.
func argoCLIContext(m model.Manifest, executable string, tools []model.KitTool) (string, error) {
	dir, err := store.Dir(m.ID)
	if err != nil {
		return "", err
	}
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		return "", err
	}
	cli := filepath.Join(binDir, "argo-cli")
	if err := ensureArgoCLISymlink(binDir, cli, executable); err != nil {
		return "", fmt.Errorf("创建会话 argo-cli：%w", err)
	}
	hint := "按需查 argo-cli <group> --help；"
	for _, tool := range tools {
		if tool.Name == browser.MCPServerName && tool.Registered {
			hint += "打开网页用 argo_browser 或 argo-cli open-url；"
			break
		}
	}
	return hint + "普通代码任务无需读取指南。", nil
}
