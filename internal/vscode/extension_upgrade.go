package vscode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"loom/internal/statefile"
)

// Allow an existing extension host to reconnect after loomd replaces its
// bridge listener (the extension's maximum reconnect delay is 10 seconds).
var bridgeReconnectWait = 12 * time.Second

func extensionManifest(src fs.FS, root string) (bridgeManifest, error) {
	var m bridgeManifest
	raw, err := fs.ReadFile(src, path.Join(root, "package.json"))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("loom-bridge package.json: %w", err)
	}
	if m.Name == "" || m.Publisher == "" || m.Version == "" {
		return m, errors.New("loom-bridge package.json 缺少 name/publisher/version")
	}
	return m, nil
}

// Same algorithm as loom-bridge/content-hash.js: sorted relative file paths,
// NUL, file bytes, NUL. The hash covers content changes without a version bump.
func extensionHash(src fs.FS, root string) (string, error) {
	files, err := extensionFiles(src, root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, name := range files {
		b, err := fs.ReadFile(src, path.Join(root, name))
		if err != nil {
			return "", err
		}
		h.Write([]byte(name + "\x00"))
		h.Write(b)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type bridgeUpgrade struct {
	m       *Manager
	hash    string
	active  bool
	changed bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	ready   chan struct{}
	seen    sync.Once
	restart sync.Once
}

// prepareBridge runs at loomd startup, including when the detached VS Code
// supervisor is reused. Do not wait for a /vscode/ request to install updates.
func prepareBridge(m *Manager) (*bridgeUpgrade, error) {
	return prepareBridgeFS(m, embeddedBridge())
}

func prepareBridgeFS(m *Manager, src fs.FS) (*bridgeUpgrade, error) {
	manifest, err := extensionManifest(src, "loom-bridge")
	if err != nil {
		return nil, err
	}
	want, err := extensionHash(src, "loom-bridge")
	if err != nil {
		return nil, err
	}
	registry := filepath.Join(m.layout.Extensions, "extensions.json")
	if b, err := os.ReadFile(registry); err == nil {
		var entries []map[string]any
		if err := json.Unmarshal(b, &entries); err != nil {
			backup, backupErr := statefile.Quarantine(registry)
			if backupErr != nil {
				return nil, fmt.Errorf("编辑器扩展记录无效（%v），备份失败：%w", err, backupErr)
			}
			m.warning = &statefile.Warning{Component: "vscode", Reason: err.Error(), Backup: backup,
				Message: fmt.Sprintf("编辑器扩展记录无效（%v），已备份为 %s，扩展列表已重置并重新注册内置桥接", err, backup)}
			log.Print(m.warning.Message)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	installed, err := extensionHash(os.DirFS(m.layout.Extensions), manifest.id()+"-"+manifest.Version)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	changed := installed != want || m.warning != nil
	if changed {
		if err := m.layout.prepareData(); err != nil {
			return nil, err
		}
		if err := installExtensionFS(m.layout.Extensions, src, "loom-bridge"); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &bridgeUpgrade{m: m, hash: want, active: supervisorPID(m.layout) > 0, changed: changed,
		ctx: ctx, cancel: cancel, ready: make(chan struct{})}, nil
}

func (u *bridgeUpgrade) start() {
	if !u.active || !u.changed {
		return
	}
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		timer := time.NewTimer(bridgeReconnectWait)
		defer timer.Stop()
		select {
		case <-u.ready:
		case <-u.ctx.Done():
		case <-timer.C:
			u.restartServer()
		}
	}()
}

// Called once per connected host. A new host reports the hash captured when
// its JavaScript loaded, so reconnecting after reload never causes a loop.
func (u *bridgeUpgrade) hello(w *extWindow, hash string) {
	if !u.active {
		return
	}
	if hash == u.hash {
		u.seen.Do(func() { close(u.ready) })
		return
	}
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		res, err := u.m.hub.call(w, extMsg{Type: "reload"})
		if (err != nil || res.Error != "") && u.ctx.Err() == nil {
			log.Printf("vscode extension reload: %v %s; restarting server", err, res.Error)
			u.restartServer()
		}
	}()
}

func (u *bridgeUpgrade) restartServer() {
	u.restart.Do(func() {
		if u.ctx.Err() != nil {
			return
		}
		u.m.startMu.Lock()
		u.m.up.Store(false)
		err := StopServer(u.m.layout, stopGrace+time.Second)
		u.m.startMu.Unlock()
		if err == nil && u.ctx.Err() == nil {
			err = u.m.ensure(u.ctx)
		}
		if err != nil && u.ctx.Err() == nil {
			log.Printf("vscode extension upgrade: %v", err)
		}
	})
}
