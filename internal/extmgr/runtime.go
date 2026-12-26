package extmgr

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/heal"
	"loom/internal/paths"
	"loom/internal/peercred"
)

// checkExtPeerCred verifies that an extension Unix socket belongs to this user;
// overridden in tests to exercise foreign-UID refusal.
var checkExtPeerCred = peercred.Check

// killExtProcessGroup signals an extension daemon's process group;
// overridden in tests to verify already-reaped PIDs are never signaled.
var killExtProcessGroup = func(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

// Manager discovers installed extensions, supervises their out-of-process
// daemons, mounts their HTTP/Web routes, and exposes host bridge interfaces.
type Manager struct {
	mu          sync.RWMutex
	exts        []*Extension
	started     bool
	closed      bool
	startCancel context.CancelFunc
	readyCh     chan struct{}
	wg          sync.WaitGroup

	capMu       sync.Mutex
	capCached   []string
	capExpires  time.Time
	capGen      uint64
	capInFlight chan struct{}
}

// Extension is one discovered extension and its optional running daemon.
type Extension struct {
	Installed
	web *webBundle
	mgr *Manager

	mu       sync.Mutex
	cmd      *exec.Cmd
	sockPath string
	client   *http.Client
	proxy    *httputil.ReverseProxy
	done     chan struct{}
	stopped  bool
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
	m := &Manager{}
	for _, inst := range list {
		ext := &Extension{Installed: inst, mgr: m}
		if inst.Manifest.Contributes.Web != nil {
			wb, err := loadWebBundle(inst.Manifest.ID, inst.Dir, *inst.Manifest.Contributes.Web)
			if err != nil {
				log.Printf("extmgr: %s web bundle skipped: %v", inst.Manifest.ID, err)
			} else {
				ext.web = wb
			}
		}
		m.exts = append(m.exts, ext)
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

// StartAsync synchronously registers declarative CLI rules, lead prompt
// appendices, and default heal rules, then spawns every discovered extension's
// runtime daemon in parallel. Call WaitReady to wait for all daemons to finish
// booting.
func (m *Manager) StartAsync(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.started = true
	exts := append([]*Extension(nil), m.exts...)
	startCtx, startCancel := context.WithCancel(ctx)
	m.startCancel = startCancel
	readyCh := make(chan struct{})
	m.readyCh = readyCh
	if len(exts) > 0 {
		m.wg.Add(len(exts) + 1)
	}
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
	}
	if loadedCLIRules {
		providers.SetCommandReader(providers.RuleCommandReader{
			Enabled: func() bool { return len(m.Capabilities()) > 0 },
		})
	}
	if extra := m.LeadPromptExtra(); extra != "" {
		providers.SetLeadPromptExtra(m.LeadPromptExtra)
	}

	if len(exts) == 0 {
		close(readyCh)
		return
	}

	var startWG sync.WaitGroup
	startWG.Add(len(exts))
	for _, ext := range exts {
		e := ext
		go func() {
			defer m.wg.Done()
			defer startWG.Done()
			if err := e.start(startCtx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("extmgr: start %s failed: %v", e.Manifest.ID, err)
			}
		}()
	}
	go func() {
		defer m.wg.Done()
		startWG.Wait()
		close(readyCh)
	}()
}

// WaitReady blocks until all extensions started by StartAsync have finished
// booting (or failed), or until ctx is cancelled.
func (m *Manager) WaitReady(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	ch := m.readyCh
	m.mu.RUnlock()
	if ch == nil {
		return nil
	}
	if ctx == nil {
		<-ch
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start spawns every discovered extension's runtime daemon and registers
// declarative CLI rules, lead prompt appendices, and default heal rules,
// waiting until all extensions finish booting.
func (m *Manager) Start(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.StartAsync(ctx)
	return m.WaitReady(ctx)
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
	cancel := m.startCancel
	exts := append([]*Extension(nil), m.exts...)
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, ext := range exts {
		ext.mu.Lock()
		ext.stopped = true
		ext.mu.Unlock()
	}
	m.wg.Wait()
	for _, ext := range exts {
		ext.stop()
	}
	m.invalidateCapabilities()
}

func (e *Extension) start(ctx context.Context) error {
	argv, ok := platformCommand(e.Dir, e.Manifest.Runtime.Commands)
	if !ok {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return context.Canceled
	}
	e.mu.Unlock()

	stateDir, err := paths.StateDir()
	if err != nil {
		return fmt.Errorf("resolve state dir: %w", err)
	}
	idHash := sha256.Sum256([]byte(e.Manifest.ID))
	sockName := fmt.Sprintf("ext-%x-%d.sock", idHash[:8], os.Getpid())
	sockPath, err := paths.EnsureSocketPath(filepath.Join(stateDir, "ext-sockets", sockName))
	if err != nil {
		return fmt.Errorf("prepare extension socket: %w", err)
	}
	if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", sockPath, err)
	}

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
	// A daemon child may inherit the stderr pipe; bound Wait after the main
	// process is killed so Close cannot block forever on the pipe EOF.
	cmd.WaitDelay = 2 * time.Second

	e.mu.Lock()
	if e.stopped || ctx.Err() != nil {
		e.mu.Unlock()
		return context.Canceled
	}
	if err := cmd.Start(); err != nil {
		e.mu.Unlock()
		return fmt.Errorf("spawn %s: %w", argv[0], err)
	}
	done := make(chan struct{})
	e.cmd = cmd
	e.sockPath = sockPath
	e.done = done
	e.mu.Unlock()

	go func() {
		_ = cmd.Wait()
		e.mu.Lock()
		var exitedClient *http.Client
		if e.done == done {
			exitedClient = e.client
			e.cmd = nil
			e.client = nil
			e.proxy = nil
		}
		e.mgr.invalidateCapabilities()
		close(done)
		e.mu.Unlock()
		if exitedClient != nil {
			exitedClient.CloseIdleConnections()
		}
	}()

	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			select {
			case <-done:
				return nil, errors.New("extension is not running")
			default:
			}
			var d net.Dialer
			conn, err := d.DialContext(dctx, "unix", sockPath)
			if err != nil {
				return nil, err
			}
			uc, ok := conn.(*net.UnixConn)
			if !ok {
				_ = conn.Close()
				return nil, errors.New("extension socket is not a unix connection")
			}
			if err := checkExtPeerCred(uc, os.Getuid()); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("extension socket peer check failed: %w", err)
			}
			return uc, nil
		},
	}
	client := &http.Client{Transport: tr}
	target, _ := url.Parse("http://ext.local")
	proxy := &httputil.ReverseProxy{
		Transport:     tr,
		FlushInterval: -1, // stream SSE without buffering
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			stripExtCredentials(pr.Out)
		},
	}

	healthPath := e.Manifest.Runtime.HealthPath
	if healthPath == "" {
		healthPath = "/_ext/health"
	}
	if err := e.waitHealthy(ctx, client, healthPath, done); err != nil {
		client.CloseIdleConnections()
		e.stop()
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("health check failed: %w (stderr: %s)", err, msg)
		}
		return fmt.Errorf("health check failed: %w", err)
	}

	e.mu.Lock()
	select {
	case <-done:
		e.mu.Unlock()
		client.CloseIdleConnections()
		e.stop()
		return errors.New("extension exited before becoming ready")
	default:
	}
	if e.stopped {
		e.mu.Unlock()
		client.CloseIdleConnections()
		e.stop()
		return context.Canceled
	}
	e.client = client
	e.proxy = proxy
	e.mgr.invalidateCapabilities()
	e.mu.Unlock()
	return nil
}

// stripExtCredentials removes Loom authentication headers, cookies, forwarding
// headers, and query credentials before proxying requests to an extension.
func stripExtCredentials(r *http.Request) {
	for name := range r.Header {
		lower := strings.ToLower(name)
		if lower == "cookie" || lower == "authorization" || lower == "forwarded" || strings.HasPrefix(lower, "x-forwarded-") || lower == strings.ToLower(auth.PageKeyHeader) {
			r.Header.Del(name)
		}
	}
	if r.URL != nil {
		q := r.URL.Query()
		if q.Has("t") || q.Has(auth.PageKeyQuery) || q.Has(auth.MediaKeyQuery) {
			q.Del("t")
			q.Del(auth.PageKeyQuery)
			q.Del(auth.MediaKeyQuery)
			r.URL.RawQuery = q.Encode()
		}
	}
}

func (e *Extension) waitHealthy(ctx context.Context, client *http.Client, healthPath string, done <-chan struct{}) error {
	deadline := time.Now().Add(8 * time.Second)
	backoff := 5 * time.Millisecond
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-done:
			return errors.New("extension exited before becoming healthy")
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			if err != nil {
				return err
			}
			return errors.New("timed out waiting for healthy response")
		}
		wait := backoff
		if wait > rem {
			wait = rem
		}
		if backoff < 40*time.Millisecond {
			backoff *= 2
			if backoff > 40*time.Millisecond {
				backoff = 40 * time.Millisecond
			}
		}
		timer.Reset(wait)
	}
}

func (e *Extension) stop() {
	e.mu.Lock()
	e.stopped = true
	cmd := e.cmd
	done := e.done
	sock := e.sockPath
	client := e.client
	e.cmd = nil
	e.sockPath = ""
	e.client = nil
	e.proxy = nil
	doneClosed := done == nil
	if !doneClosed {
		select {
		case <-done:
			doneClosed = true
		default:
		}
	}
	e.mgr.invalidateCapabilities()
	e.mu.Unlock()
	if client != nil {
		client.CloseIdleConnections()
	}

	if !doneClosed && cmd != nil && cmd.Process != nil && cmd.Process.Pid > 0 {
		if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
			_ = killExtProcessGroup(cmd.Process.Pid, syscall.SIGTERM)
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-done:
				timer.Stop()
			case <-timer.C:
				select {
				case <-done:
				default:
					if !errors.Is(cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
						_ = killExtProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
					}
					<-done
				}
			}
		} else {
			<-done
		}
	}
	if sock != "" {
		_ = os.Remove(sock)
	}
	e.mgr.invalidateCapabilities()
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
