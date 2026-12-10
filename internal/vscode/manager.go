package vscode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/statefile"
	"loom/internal/watch"
)

// Options configures a Manager.
type Options struct {
	// ImagePath authorizes a terminal-scoped image outside workspace roots
	// and returns its canonical path, which is what the extension opens.
	ImagePath func(ws, terminal, path string) (string, error)
	// Roots returns the roots of a workspace (required).
	Roots RootsFunc
	// Index answers the extension's symbol and definition requests; nil
	// turns those off (outlines still work).
	Index Index
	// Review serves loom-bridge's /api/review/* requests in process (the
	// review package's routes, without the auth wrapper: the bridge socket
	// is same-uid only); nil answers them with an error. See review.go.
	Review http.Handler
	// ExtCall answers loom-bridge's {type:"ext", ext, method, params} requests
	// for the window whose workspace roots are given; nil answers them with an error.
	ExtCall func(ctx context.Context, ext, method string, params json.RawMessage, roots []string) (any, error)
	// Command starts the supervisor; default: <this executable> vscode _supervise.
	Command []string
	// StartTimeout bounds waiting for the server socket. Default: 60s.
	StartTimeout time.Duration
	// OnSelection receives selections reported by loom-bridge (v1.22: the
	// Claude Code IDE protocol's selection_changed), including clears with
	// empty Text. It must not block. Nil ignores them.
	OnSelection func(Selection)
	// Watch subscribes the review view's repositories to file and git
	// changes (watch.Hub.SubscribeFiles, the process's one fsnotify
	// instance); nil turns the push refresh off (WF-06, review_watch.go).
	Watch func(roots []string) (*watch.Sub, error)
	// NoteEvents subscribes to review thread changes, pushed to the windows
	// of their repository (RV-05, review_watch.go); stop ends the
	// subscription. nil: the extension only reads threads on its own.
	NoteEvents func() (events <-chan NoteEvent, stop func())
	// OnSaved is told about every file a window saved, after the same root
	// check as the index update (the review's Agent attribution, WF-06).
	OnSaved func(path string)
	// Env adds environment variables to the supervisor (and so to the
	// server and its extensions), e.g. ARGO_VSCODE_EXTENSIONS.
	Env []string
	// ExtraEnv, when set, is evaluated lazily in spawn() to append dynamic
	// environment variables without blocking Manager construction.
	ExtraEnv func() []string
}

// Manager runs Loom's VS Code: it starts the supervisor on demand, proxies
// /vscode/**, generates context URLs and runs the bridge hub.
type Manager struct {
	opts   Options
	layout Layout
	reg    *registry
	hub    *hub
	proxy  *httputil.ReverseProxy
	tr     *http.Transport

	upgrade *bridgeUpgrade
	warning *statefile.Warning

	up         atomic.Bool
	verifiedAt atomic.Int64
	startMu    sync.Mutex

	// E-07: identity of the running openvscode-server (its socket file); a
	// change means the server restarted and iframes loaded before it can no
	// longer reconnect.
	srvMu sync.Mutex
	srvID string

	bgCtx    context.Context // cancelled by Close; background jobs (prewarm, prune)
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

// N13 prewarm: loomd starts the editor server prewarmDelay after it starts
// when a workbench was loaded within prewarmWithin, so the first file or
// review opened does not wait for Node's cold start. The delay keeps it off
// loomd's own startup and off a page that is booting right now (which
// starts the server itself when its editor is visible).
const (
	prewarmDelay  = 10 * time.Second
	prewarmWithin = 14 * 24 * time.Hour

	ensureVerifyTTL = time.Second
	proxyBufSize    = 32 << 10
)

var monotonicEpoch = time.Now()

func monotonicNow() int64 {
	return time.Since(monotonicEpoch).Nanoseconds() + 1
}

type sliceBufPool struct {
	pool sync.Pool
}

func (p *sliceBufPool) Get() []byte {
	return (*p.pool.Get().(*[]byte))[:proxyBufSize]
}

func (p *sliceBufPool) Put(b []byte) {
	if cap(b) < proxyBufSize {
		return
	}
	b = b[:proxyBufSize]
	p.pool.Put(&b)
}

var proxyBufPool httputil.BufferPool = &sliceBufPool{
	pool: sync.Pool{
		New: func() any {
			b := make([]byte, proxyBufSize)
			return &b
		},
	},
}

func (m *Manager) markDown() {
	m.up.Store(false)
	m.verifiedAt.Store(0)
}

func (m *Manager) recentlyVerified() bool {
	if !m.up.Load() {
		return false
	}
	last := m.verifiedAt.Load()
	return last > 0 && monotonicNow()-last < ensureVerifyTTL.Nanoseconds()
}

// usedMarker is touched each time a workbench document is served.
func (l Layout) usedMarker() string { return filepath.Join(l.State, "editor-used") }

// after runs fn in the background once delay has passed, unless Close came
// first. Close waits for a running fn.
func (m *Manager) after(delay time.Duration, fn func(ctx context.Context)) {
	m.bgWG.Add(1)
	go func() {
		defer m.bgWG.Done()
		select {
		case <-m.bgCtx.Done():
			return
		case <-time.After(delay):
		}
		fn(m.bgCtx)
	}()
}

// Start schedules loomd's background editor jobs: the prewarm (see
// prewarmDelay) and the pruning of workspace files no tab uses any more
// (see pruneDelay). Close cancels jobs that have not run yet.
func (m *Manager) Start() {
	m.prewarm(prewarmDelay, time.Now)
	m.after(pruneDelay, func(context.Context) { m.pruneWorkspaces(time.Now()) })
}

// prewarm does nothing on a machine where the editor is not installed or
// was not used recently.
func (m *Manager) prewarm(delay time.Duration, now func() time.Time) {
	m.after(delay, func(ctx context.Context) {
		info, err := os.Stat(m.layout.usedMarker())
		if err != nil || now().Sub(info.ModTime()) > prewarmWithin || !m.layout.Ready() {
			return
		}
		if err := m.ensure(ctx); err != nil && ctx.Err() == nil {
			log.Printf("vscode: prewarm: %v", err)
		}
	})
}

// markUsed records that a workbench was opened (the prewarm signal).
func (m *Manager) markUsed() {
	p := m.layout.usedMarker()
	t := time.Now()
	if err := os.Chtimes(p, t, t); err == nil {
		return
	}
	if err := os.WriteFile(p, nil, 0600); err != nil {
		log.Printf("vscode: %v", err)
	}
}

// StartupWarning reports an extension registry reset without exposing mutable state.
func (m *Manager) StartupWarning() *statefile.Warning {
	if m.warning == nil {
		return nil
	}
	w := *m.warning
	return &w
}

// ErrNotInstalled means the platform's pinned editor release is missing.
var ErrNotInstalled = errors.New("VS Code 尚未安装")

// New creates the state directories, loads the context registry and starts
// serving the bridge socket. It does not start VS Code.
func New(opts Options) (*Manager, error) {
	if opts.Roots == nil {
		return nil, errors.New("vscode.Options.Roots is required")
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 60 * time.Second
	}
	if len(opts.Command) == 0 {
		exe, err := paths.Executable()
		if err != nil {
			return nil, err
		}
		// The editor supervisor is started on demand and restarted later, after
		// upgrades have pruned this version's directory: call through the link.
		opts.Command = []string{install.StablePath(exe), "vscode", "_supervise"}
	}
	l, err := DefaultLayout()
	if err != nil {
		return nil, err
	}
	return newManager(opts, l)
}

// newManager is the production constructor path after New resolves the
// layout. Tests use it with an explicit Darwin layout to exercise the same
// startup lock and extension mutation without changing host runtime state.
func newManager(opts Options, l Layout) (*Manager, error) {
	if err := l.prepareState(); err != nil {
		return nil, err
	}
	reg, err := openRegistry(filepath.Join(l.Workspaces, "index.json"))
	if err != nil {
		return nil, err
	}
	m := &Manager{opts: opts, layout: l, reg: reg}
	m.bgCtx, m.bgCancel = context.WithCancel(context.Background())
	// Connection sequences continue across loomd restarts (E-01): a page
	// that kept its iframe compares them with the `since` its URL reply
	// carried before the restart. Microseconds since the epoch exceed any
	// count one loomd could reach.
	m.hub = &hub{m: m, done: make(chan struct{}), windowSeq: uint64(time.Now().UnixMicro())}
	m.tr = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", l.ServerSocket)
		},
		Proxy:               nil,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	m.proxy = &httputil.ReverseProxy{
		Rewrite:        m.rewrite,
		Transport:      m.tr,
		BufferPool:     proxyBufPool,
		ModifyResponse: modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			m.markDown()
			if !errors.Is(err, context.Canceled) {
				writeEditorError(w, r, http.StatusBadGateway, "VS Code 服务暂时连不上", err.Error())
			}
		},
	}
	m.upgrade, err = prepareBridge(m)
	if err != nil {
		return nil, fmt.Errorf("更新 loom-bridge：%w", err)
	}
	if err := m.hub.listen(l.BridgeSocket); err != nil {
		m.upgrade.cancel()
		return nil, err
	}
	m.upgrade.start()
	return m, nil
}

// Register mounts /vscode/ and GET /api/vscode/url; Feed is the page side of the
// bridge (the "bridge" feed of the window socket). The
// caller wraps the mux in the token guard (auth.Wrap).
func (m *Manager) Register(mux *http.ServeMux) {
	editor := http.NewServeMux()
	editor.HandleFunc("GET /vscode/nls/{commit}/{version}/{locale}/nls.messages.js", m.serveLocaleNLS)
	editor.HandleFunc("/vscode/", m.serveProxy)
	mux.Handle("/vscode/", unkey(editor))
	mux.HandleFunc("GET /api/vscode/url", m.handleURL)
	mux.HandleFunc("POST /api/vscode/context", m.handleCodeContext)
	mux.HandleFunc("POST /api/vscode/editor", m.handleEditorWindow)
	mux.HandleFunc("POST /api/vscode/image", m.handleImage)
}

// Feed adds the "bridge" feed to the window socket: the page's window list,
// the editor's events and the page's operations for the editor.
func (m *Manager) Feed(mux *events.Mux) {
	mux.Add("bridge", m.hub, events.Options{Queue: pageQueue, MaxInbound: maxPageMessage})
}

// Close stops the bridge. VS Code itself keeps running (it outlives loomd
// restarts); use StopServer to end it.
func (m *Manager) Close() error {
	m.bgCancel()
	m.bgWG.Wait()
	m.upgrade.cancel()
	m.hub.close()
	m.upgrade.wg.Wait()
	m.tr.CloseIdleConnections()
	return nil
}

// Layout returns the paths in use.
func (m *Manager) Layout() Layout { return m.layout }

type keyPrefix struct{}

// unkey drops the page key segment of /vscode/~<page key>/… (BG27-01: the
// auth guard checks it, the page puts it in the iframe URL) before Loom's
// editor routes and openvscode-server, which runs with --server-base-path
// /vscode, see the request. The keyed prefix goes to VS Code as
// X-Forwarded-Prefix, so the workbench builds its URLs and its WebSocket
// under it and every later request carries the key again.
func unkey(next http.Handler) http.Handler {
	const base = "/vscode/" + auth.EmbeddedKeyMark
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, base)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		key, tail, _ := strings.Cut(rest, "/")
		prefix := base + key
		u := *r.URL
		u.Path = "/vscode/" + tail
		if raw, ok := strings.CutPrefix(u.RawPath, prefix); ok {
			u.RawPath = "/vscode" + raw
		} else {
			u.RawPath = ""
		}
		r = r.WithContext(context.WithValue(r.Context(), keyPrefix{}, prefix))
		r.URL = &u
		next.ServeHTTP(w, r)
	})
}

// rewrite forwards to the unix socket keeping the Host and VS Code's own
// headers, but not Loom's credentials. Linux openvscode runs with
// --server-base-path /vscode, so the path is kept; a keyed request names
// its prefix in X-Forwarded-Prefix, and no other request carries one.
func rewrite(pr *httputil.ProxyRequest) {
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = "vscode"
	pr.Out.Host = pr.In.Host
	pr.Out.Header.Del("Authorization")
	pr.Out.Header.Del("X-Forwarded-Prefix")
	if prefix, ok := pr.In.Context().Value(keyPrefix{}).(string); ok {
		pr.Out.Header.Set("X-Forwarded-Prefix", prefix)
	}
	if q := pr.Out.URL.Query(); q.Has("t") {
		q.Del("t")
		pr.Out.URL.RawQuery = q.Encode()
	}
	cookies := pr.Out.Cookies()
	pr.Out.Header.Del("Cookie")
	var kept []string
	for _, c := range cookies {
		if c.Name == "loom" || strings.HasPrefix(c.Name, "loom_") {
			continue
		}
		kept = append(kept, c.Name+"="+c.Value)
	}
	if len(kept) > 0 {
		pr.Out.Header.Set("Cookie", strings.Join(kept, "; "))
	}
	// The workbench picks its native NLS locale from the vscode.nls.locale
	// cookie first and Accept-Language second. Provide the default through the
	// header (not a synthetic cookie), and keep an explicit user cookie.
	if (pr.In.URL.Path == "/vscode/" || pr.In.URL.Path == "/vscode") && !hasCookie(cookies, "vscode.nls.locale") {
		pr.Out.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	}
	markWorkbenchDocument(pr)
}

func (m *Manager) rewrite(pr *httputil.ProxyRequest) {
	rewrite(pr)
}

func hasCookie(cookies []*http.Cookie, name string) bool {
	for _, c := range cookies {
		if c.Name == name {
			return true
		}
	}
	return false
}

// modifyResponse keeps VS Code framable only by Loom's own page.
func modifyResponse(resp *http.Response) error {
	if err := injectWorkbenchResponse(resp); err != nil {
		return err
	}
	if resp.Header.Get("X-Frame-Options") == "" {
		resp.Header.Set("X-Frame-Options", "SAMEORIGIN")
	}
	return nil
}

func isUpgrade(r *http.Request) bool {
	hasConnUpgrade := false
	for _, value := range r.Header.Values("Connection") {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
				hasConnUpgrade = true
				break
			}
		}
		if hasConnUpgrade {
			break
		}
	}
	if !hasConnUpgrade {
		return false
	}
	for _, v := range r.Header.Values("Upgrade") {
		if v != "" {
			return true
		}
	}
	return false
}

// serveProxy serves /vscode/** from openvscode-server.
func (m *Manager) serveProxy(w http.ResponseWriter, r *http.Request) {
	// The token guard sets headers for Loom's own pages; VS Code brings
	// its own CSP and caching, and runs inside Loom's iframe.
	h := w.Header()
	h.Del("X-Frame-Options")
	h.Del("Content-Security-Policy")
	h.Del("Cache-Control")
	upgrade := isUpgrade(r)
	if upgrade && r.Header.Get("Origin") != "http://"+r.Host {
		writeError(w, http.StatusForbidden, "拒绝跨站请求")
		return
	}
	workbenchDoc := isWorkbenchDocumentPath(r.URL.Path)
	if workbenchDoc || upgrade || !m.recentlyVerified() {
		if err := m.ensure(r.Context()); err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, ErrNotInstalled) {
				status = http.StatusServiceUnavailable
			}
			writeEditorError(w, r, status, err.Error(), errorDetail(err))
			return
		}
	}
	if r.Method == http.MethodGet && workbenchDoc {
		m.markUsed()
	}
	m.proxy.ServeHTTP(w, r)
}

func dialOK(socket string) bool {
	c, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// serverID names the running server instance: device, inode and mtime
// of the socket node creates at startup ("" when there is none).
func serverID(socket string) string {
	info, err := os.Stat(socket)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d", st.Dev, st.Ino, info.ModTime().UnixNano())
}

// observeServer records the current server identity and tells every page
// when it changed (E-07). It returns the identity.
func (m *Manager) observeServer() string {
	id := serverID(m.layout.ServerSocket)
	m.srvMu.Lock()
	changed := id != "" && id != m.srvID
	if id != "" {
		m.srvID = id
	}
	cur := m.srvID
	m.srvMu.Unlock()
	if changed {
		m.hub.toAllPages(serverEvent{Type: "vscodeServer", Server: cur})
	}
	return cur
}

// knownServer is the last identity observeServer saw.
func (m *Manager) knownServer() string {
	m.srvMu.Lock()
	defer m.srvMu.Unlock()
	return m.srvID
}

// ensure makes sure the server answers on its socket, starting the
// supervisor when none runs.
func (m *Manager) ensure(ctx context.Context) error {
	err := m.ensureUp(ctx)
	if err == nil {
		m.observeServer()
		if m.up.Load() {
			m.verifiedAt.Store(monotonicNow())
		}
	}
	return err
}

func (m *Manager) ensureUp(ctx context.Context) error {
	if m.up.Load() {
		// A live socket is not enough: if the supervisor was SIGKILLed, the
		// old server can still answer but nobody will restart it. Reconcile
		// the verified orphan and start one replacement supervisor.
		if supervisorPID(m.layout) > 0 {
			return nil
		}
		m.markDown()
	}
	m.startMu.Lock()
	defer m.startMu.Unlock()
	if m.up.Load() && supervisorPID(m.layout) > 0 {
		return nil
	}
	m.markDown()
	if dialOK(m.layout.ServerSocket) {
		m.up.Store(true)
		return nil
	}
	if !m.layout.Ready() {
		return fmt.Errorf("%w：%s 正在准备", ErrNotInstalled, m.layout.ServerName())
	}
	if supervisorPID(m.layout) == 0 {
		if err := m.spawn(); err != nil {
			return &startError{msg: "VS Code 没能启动", detail: err.Error()}
		}
	}
	deadline := time.Now().Add(m.opts.StartTimeout)
	missing := time.Time{}
	for time.Now().Before(deadline) {
		if dialOK(m.layout.ServerSocket) {
			m.up.Store(true)
			return nil
		}
		if supervisorPID(m.layout) == 0 {
			if missing.IsZero() {
				missing = time.Now()
			} else if time.Since(missing) > 3*time.Second {
				return &startError{msg: "VS Code 没能启动（进程退出）", detail: m.logTail(startLogLines)}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return &startError{msg: fmt.Sprintf("VS Code %d 秒内没启动好", int(m.opts.StartTimeout.Seconds())), detail: m.logTail(startLogLines)}
}

// spawn starts the supervisor detached from loomd (setsid), logging to
// vscode.log, so it survives loomd restarts and SSH disconnects.
func (m *Manager) spawn() error {
	// The supervisor takes the log over with size rotation.
	logFile, err := os.OpenFile(m.layout.LogFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devnull.Close()
	cmd := exec.Command(m.opts.Command[0], m.opts.Command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logFile, logFile
	cmd.Env = append(os.Environ(), m.opts.Env...)
	if m.opts.ExtraEnv != nil {
		cmd.Env = append(cmd.Env, m.opts.ExtraEnv()...)
	}
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() // reap while loomd lives; init adopts it afterwards
	return nil
}

// ERR-#3: a start failure says what happened in one short line; the log
// (path and last lines) is detail, shown folded, never the message itself.
type startError struct{ msg, detail string }

func (e *startError) Error() string { return e.msg }

const startLogLines = 20

// errorDetail is the detail of a start failure ("" for other errors).
func errorDetail(err error) string {
	var se *startError
	if errors.As(err, &se) {
		return se.detail
	}
	return ""
}

// writeEditorError answers a failed /vscode/ request: the workbench document
// gets a small page the user can act on (inside Loom's iframe), anything
// else the JSON error with its detail.
func writeEditorError(w http.ResponseWriter, r *http.Request, status int, msg, detail string) {
	if r.Method != http.MethodGet || !isWorkbenchDocumentPath(r.URL.Path) {
		writeJSON(w, status, map[string]string{"error": msg, "detail": detail})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	more := ""
	if detail != "" {
		more = `<details><summary>查看 VS Code 日志</summary><pre>` + html.EscapeString(detail) + `</pre></details>`
	}
	fmt.Fprintf(w, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>VS Code</title>
<style>body{margin:0;display:grid;place-items:center;min-height:100vh;background:#0a0a0a;color:#a1a1aa;font:13px -apple-system,BlinkMacSystemFont,"PingFang SC",sans-serif}
main{max-width:min(560px,90vw)}h1{font-size:14px;font-weight:600;color:#fafafa;margin:0 0 12px}
button{font:inherit;color:#fafafa;background:#27272a;border:1px solid #3f3f46;border-radius:6px;padding:4px 12px;cursor:pointer}
button:hover{background:#3f3f46}button:focus-visible{outline:2px solid #1447e6;outline-offset:1px}
details{margin-top:14px}summary{cursor:pointer}pre{white-space:pre-wrap;word-break:break-all;max-height:40vh;overflow:auto;background:#171717;padding:8px;border-radius:6px;font:11px ui-monospace,Menlo,monospace}</style>
<main role="alert"><h1>%s</h1><button type="button" onclick="location.reload()" autofocus>重试</button>%s</main></html>`, html.EscapeString(msg), more)
}

// logTail returns the path and last lines of vscode.log.
func (m *Manager) logTail(lines int) string {
	f, err := os.Open(m.layout.LogFile)
	if err != nil {
		return "（没有日志）"
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "（没有日志）"
	}
	off := max(info.Size()-16<<10, 0)
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return "（没有日志）"
	}
	b, _ := io.ReadAll(io.LimitReader(f, 32<<10))
	all := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(all) == 1 && all[0] == "" {
		return m.layout.LogFile + "（日志为空）"
	}
	return m.layout.LogFile + "\n" + strings.Join(all[max(len(all)-lines, 0):], "\n")
}

// Status describes the install and the running server.
type Status struct {
	Version    string `json:"version"`
	Installed  bool   `json:"installed"`
	Install    string `json:"install"`
	Running    bool   `json:"running"`
	PID        int    `json:"pid,omitempty"`
	ServerUp   bool   `json:"serverUp"`
	Socket     string `json:"socket"`
	BridgeUp   bool   `json:"bridgeUp"`
	BridgePath string `json:"bridge"`
}

// GetStatus reports the state of the layout without starting anything.
func GetStatus(l Layout) Status {
	pid := supervisorPID(l)
	return Status{
		Version:    Version,
		Installed:  l.Ready(),
		Install:    l.Install,
		Running:    pid > 0,
		PID:        pid,
		ServerUp:   dialOK(l.ServerSocket),
		Socket:     l.ServerSocket,
		BridgeUp:   dialOK(l.BridgeSocket),
		BridgePath: l.BridgeSocket,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// OpenWindows is how many editor windows are connected to the bridge.
func (m *Manager) OpenWindows() int {
	m.hub.mu.Lock()
	defer m.hub.mu.Unlock()
	return len(m.hub.windows)
}

// RestartIfIdle stops the editor's supervisor (and with it the server) when
// no editor window is open (UD-03): nothing is lost then, and the next
// editor request starts a supervisor from this binary. Editor requests wait
// meanwhile instead of reaching the server being stopped.
func (m *Manager) RestartIfIdle() error {
	m.startMu.Lock()
	defer m.startMu.Unlock()
	m.markDown()
	if n := m.OpenWindows(); n > 0 {
		return fmt.Errorf("%d 个编辑器窗口开着", n)
	}
	return StopServer(m.layout, 15*time.Second)
}
