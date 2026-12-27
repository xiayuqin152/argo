package tailtransport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"

	"loom/internal/control"
	"loom/internal/paths"
)

// Code is an explicit credential delivery envelope, never a URL or status field.
// Pair holds the existing argo1 code only for a new pairing; switching a saved
// host uses the fingerprint without issuing a new device token.
type Code struct {
	Address     string `json:"address"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Fingerprint string `json:"fingerprint"`
	Pair        string `json:"pair,omitempty"`
}

func (c Code) Encode() string {
	b, _ := json.Marshal(c)
	return "argotc1:" + base64.RawURLEncoding.EncodeToString(b)
}

type Status struct {
	Enabled bool   `json:"enabled"`
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
}
type Manager struct {
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	dir       string
	config    Config
	helper    func(string) (string, error)
	child     *Child
	address   string
	lastError string
	closed    bool
}

func New(dir string, gatewayAddr *net.TCPAddr) *Manager {
	dir = filepath.Join(dir, "tailcat")
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		ctx:    ctx,
		cancel: cancel,
		dir:    dir,
		config: Config{
			Mode:         "serve",
			Port:         gatewayAddr.Port,
			KeyFile:      filepath.Join(dir, "identity.json"),
			IPv6Loopback: gatewayAddr.IP.Equal(net.IPv6loopback),
		},
		helper: Helper,
	}
}
func (m *Manager) isClosed() bool {
	return m.closed || (m.ctx != nil && m.ctx.Err() != nil)
}
func (m *Manager) StartSaved() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isClosed() {
		return
	}
	if _, err := os.Stat(filepath.Join(m.dir, "enabled")); err == nil {
		ctx := m.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		if err = m.start(ctx); err != nil {
			m.lastError = err.Error()
		}
	}
}
func (m *Manager) start(ctx context.Context) error {
	if m.isClosed() {
		return errors.New("Tailcat manager closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.child != nil {
		select {
		case <-m.child.Done():
			m.child = nil
			m.address = ""
		default:
			return nil
		}
	}
	if err := paths.PrivateDir(m.dir); err != nil {
		return err
	}
	exe, err := m.helper(m.dir)
	if err != nil {
		return err
	}
	if m.isClosed() {
		return errors.New("Tailcat manager closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	child, r, err := Start(ctx, exe, m.config)
	if err != nil {
		return err
	}
	if m.isClosed() {
		child.Close()
		return errors.New("Tailcat manager closed")
	}
	m.child = child
	m.address = r.Address
	m.lastError = ""
	pruneHelpers(m.dir, exe)
	return nil
}
func (m *Manager) status() Status {
	enabled := false
	if _, err := os.Stat(filepath.Join(m.dir, "enabled")); err == nil {
		enabled = true
	}
	running := m.child != nil
	if running {
		select {
		case <-m.child.Done():
			running = false
			m.lastError = "Tailcat helper exited; use argo tailcat enable to retry"
		default:
		}
	}
	return Status{Enabled: enabled, Running: running, Error: m.lastError}
}
func (m *Manager) Register(ctl *control.Server) {
	ctl.Handle("gateway.tailcat", func(ctx context.Context, r control.Request) (any, error) {
		var p struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, errors.New("invalid Tailcat action")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		switch p.Action {
		case "enable":
			startCtx, cancel := context.WithCancel(ctx)
			var stop func() bool
			if m.ctx != nil {
				stop = context.AfterFunc(m.ctx, cancel)
			}
			err := m.start(startCtx)
			if stop != nil {
				stop()
			}
			cancel()
			if err != nil {
				m.lastError = err.Error()
				return nil, err
			}
			if m.isClosed() {
				if m.child != nil {
					m.child.Close()
					m.child = nil
				}
				m.address = ""
				err := errors.New("Tailcat manager closed")
				m.lastError = err.Error()
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(m.dir, "enabled"), []byte("enabled\n"), 0600); err != nil {
				m.child.Close()
				m.child = nil
				m.address = ""
				return nil, err
			}
		case "disable":
			if err := os.Remove(filepath.Join(m.dir, "enabled")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			if m.child != nil {
				m.child.Close()
				m.child = nil
			}
			m.address = ""
			m.lastError = ""
		case "address":
			if !m.status().Running {
				return nil, errors.New("Tailcat is not running; use argo tailcat enable")
			}
			return struct {
				Address string `json:"address"`
			}{m.address}, nil
		case "status":
		default:
			return nil, errors.New("unknown Tailcat action")
		}
		return m.status(), nil
	})
}
func (m *Manager) Close() {
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.child != nil {
		m.child.Close()
		m.child = nil
	}
	m.address = ""
}
