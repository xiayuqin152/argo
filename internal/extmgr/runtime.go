package extmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/heal"
	"loom/internal/paths"
)

// Manager discovers installed extensions, supervises their out-of-process
// daemons, mounts their HTTP/Web routes, and exposes host bridge interfaces.
type Manager struct {
	mu      sync.RWMutex
	exts    []*Extension
	byID    map[string]*Extension
	started bool
	closed  bool
}

// Extension is one discovered extension and its optional running daemon.
type Extension struct {
	Installed
	web *webBundle

	mu       sync.Mutex
	cmd      *exec.Cmd
	sockPath string
	client   *http.Client
	proxy    *httputil.ReverseProxy
	done     chan struct{}
}

// New discovers installed extensions without starting daemons yet. Call Start
// to spawn daemons and Close to terminate them cleanly.
func New() (*Manager, error) {
	list, err := Discover()
	if err != nil {
		return nil, err
	}
	return newManagerFromList(list), nil
}

// NewFromDir discovers installed extensions from dir.
func NewFromDir(dir string) (*Manager, error) {
	list, err := DiscoverIn(dir)
	if err != nil {
		return nil, err
	}
	return newManagerFromList(list), nil
}

func newManagerFromList(list []Installed) *Manager {
	m := &Manager{byID: make(map[string]*Extension, len(list))}
	for _, inst := range list {
		ext := &Extension{Installed: inst}
		if inst.Manifest.Contributes.Web != nil {
			wb, err := loadWebBundle(inst.Manifest.ID, inst.Dir, *inst.Manifest.Contributes.Web)
			if err != nil {
				log.Printf("extmgr: %s web bundle skipped: %v", inst.Manifest.ID, err)
			} else {
				ext.web = wb
			}
		}
		m.exts = append(m.exts, ext)
		m.byID[inst.Manifest.ID] = ext
	}
	return m
}

// Extensions returns the discovered extensions in ID order.
func (m *Manager) Extensions() []*Extension {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Extension, len(m.exts))
	copy(out, m.exts)
	return out
}

// Start spawns every discovered extension's runtime daemon and registers
// declarative CLI rules, lead prompt appendices, and default heal rules.
func (m *Manager) Start(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	exts := append([]*Extension(nil), m.exts...)
	m.mu.Unlock()

	var loadedCLIRules bool
	for _, ext := range exts {
		if ext.Manifest.Contributes.CLIRules != "" {
			if p, err := safeSubpath(ext.Dir, ext.Manifest.Contributes.CLIRules); err == nil {
				if b, err := os.ReadFile(p); err == nil {
					var rules providers.CLIRuleSet
					if err := json.Unmarshal(b, &rules); err == nil {
						providers.RegisterCLIRules(rules)
						loadedCLIRules = true
					} else {
						log.Printf("extmgr: %s cli_rules.json invalid: %v", ext.Manifest.ID, err)
					}
				}
			}
		}
		if ext.Manifest.Contributes.HealRulesFile != "" {
			if p, err := safeSubpath(ext.Dir, ext.Manifest.Contributes.HealRulesFile); err == nil {
				if b, err := os.ReadFile(p); err == nil {
					var rules []heal.Rule
					if err := json.Unmarshal(b, &rules); err == nil && len(rules) > 0 {
						heal.RegisterExtraDefaults(rules)
					}
				}
			}
		}
		if err := ext.start(ctx); err != nil {
			log.Printf("extmgr: start %s failed: %v", ext.Manifest.ID, err)
		}
	}
	if loadedCLIRules {
		providers.SetCommandReader(providers.RuleCommandReader{
			Enabled: func() bool { return len(m.Capabilities()) > 0 },
		})
	}
	if extra := m.LeadPromptExtra(); extra != "" {
		providers.SetLeadPromptExtra(m.LeadPromptExtra)
	}
	return nil
}

// Close terminates all supervised extension daemons and removes their sockets.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	exts := append([]*Extension(nil), m.exts...)
	m.mu.Unlock()

	for _, ext := range exts {
		ext.stop()
	}
}

func (e *Extension) start(ctx context.Context) error {
	argv, ok := platformCommand(e.Dir, e.Manifest.Runtime.Commands)
	if !ok {
		return nil
	}
	sockDir := os.TempDir()
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		sockDir = rt
	} else if st, err := paths.StateDir(); err == nil {
		sockDir = st
	}
	sockPath, err := paths.ResolveSocketPath(filepath.Join(sockDir, fmt.Sprintf("argo-ext-%s-%d.sock", e.Manifest.ID, os.Getpid())))
	if err != nil {
		sockPath = filepath.Join(os.TempDir(), fmt.Sprintf("ae-%s-%d.sock", e.Manifest.ID, os.Getpid()))
	}
	_ = os.Remove(sockPath)

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = e.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	env := append(os.Environ(),
		"ARGO_EXT_SOCKET="+sockPath,
		"ARGO_EXT_DIR="+e.Dir,
		"ARGO_EXT_ID="+e.Manifest.ID,
	)
	if cs, err := control.SocketPath(); err == nil {
		env = append(env, "ARGO_CONTROL_SOCKET="+cs)
	}
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, max: 4096}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn %s: %w", argv[0], err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dctx, "unix", sockPath)
		},
	}
	client := &http.Client{Transport: tr}
	target, _ := url.Parse("http://ext.local")
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = tr
	proxy.FlushInterval = -1 // stream SSE without buffering

	e.mu.Lock()
	e.cmd = cmd
	e.sockPath = sockPath
	e.client = client
	e.proxy = proxy
	e.done = done
	e.mu.Unlock()

	healthPath := e.Manifest.Runtime.HealthPath
	if healthPath == "" {
		healthPath = "/_ext/health"
	}
	if err := e.waitHealthy(ctx, client, healthPath, done); err != nil {
		e.stop()
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("health check failed: %w (stderr: %s)", err, msg)
		}
		return fmt.Errorf("health check failed: %w", err)
	}
	return nil
}

func (e *Extension) waitHealthy(ctx context.Context, client *http.Client, healthPath string, done <-chan struct{}) error {
	deadline := time.Now().Add(8 * time.Second)
	for {
		select {
		case <-done:
			return errors.New("extension exited before becoming healthy")
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		reqCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://ext.local"+healthPath, nil)
		resp, err := client.Do(req)
		cancel()
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return errors.New("timed out waiting for healthy response")
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func (e *Extension) stop() {
	e.mu.Lock()
	cmd := e.cmd
	done := e.done
	sock := e.sockPath
	client := e.client
	e.cmd = nil
	e.client = nil
	e.proxy = nil
	e.mu.Unlock()
	if client != nil {
		client.CloseIdleConnections()
	}

	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	if sock != "" {
		_ = os.Remove(sock)
	}
}

func (e *Extension) runningClient() (*http.Client, bool) {
	e.mu.Lock()
	c, done := e.client, e.done
	e.mu.Unlock()
	if c == nil || done == nil {
		return nil, false
	}
	select {
	case <-done:
		return nil, false
	default:
		return c, true
	}
}

func (e *Extension) callJSON(ctx context.Context, method, endpoint string, reqBody, respOut any) error {
	client, ok := e.runningClient()
	if !ok {
		return errors.New("extension is not running")
	}
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://ext.local"+endpoint, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("extension HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, respOut)
	}
	return nil
}

// FindCLI returns the extension whose manifest declares contributes.cli.command == name.
func FindCLI(name string) (*Installed, []string, bool) {
	list, err := Discover()
	if err != nil {
		return nil, nil, false
	}
	for i := range list {
		c := list[i].Manifest.Contributes.CLI
		if c == nil || c.Command != name {
			continue
		}
		argv, ok := platformCommand(list[i].Dir, list[i].Manifest.Runtime.CLICommands)
		if !ok {
			return nil, nil, false
		}
		return &list[i], argv, true
	}
	return nil, nil, false
}

// CLIHelpLines returns help lines declared by installed extensions.
func CLIHelpLines() []string {
	list, err := Discover()
	if err != nil {
		return nil
	}
	var out []string
	for _, inst := range list {
		if c := inst.Manifest.Contributes.CLI; c != nil && c.Help != "" {
			out = append(out, c.Help)
		}
	}
	return out
}

// CLICommandNames returns top-level command names declared by installed extensions.
func CLICommandNames() []string {
	list, err := Discover()
	if err != nil {
		return nil
	}
	var out []string
	for _, inst := range list {
		if c := inst.Manifest.Contributes.CLI; c != nil && c.Command != "" {
			out = append(out, c.Command)
		}
	}
	return out
}

// RunCLI executes an extension's CLI command forwarding stdin/stdout/stderr and
// preserving its exact exit status via *control.Error.
func RunCLI(inst Installed, argv, args []string) error {
	full := append(append([]string(nil), argv[1:]...), args...)
	cmd := exec.Command(argv[0], full...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "ARGO_EXT_DIR="+inst.Dir, "ARGO_EXT_ID="+inst.Manifest.ID)
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return &control.Error{Msg: "", Code: ee.ExitCode()}
	}
	return err
}

type limitedWriter struct {
	w   *bytes.Buffer
	max int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if room := l.max - l.w.Len(); room > 0 {
		l.w.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
