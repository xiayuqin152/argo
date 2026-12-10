// Package desktop routes a local desktop UI to explicitly registered hosts.
// Execution state stays in each host's daemon. Credentials and live routes
// belong to the native registration connection, never to a browser session.
package desktop

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"loom/internal/auth"
)

const prefix = "/api/hosts"

var uuid = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Options are fixed before serving. Timeout bounds upstream connection
// acquisition and, for fast APIs, response headers. Audited slow APIs retain
// their leaf deadlines. Established streams never have a total proxy deadline.
type Options struct {
	Token        string
	Capabilities func() []string
	MediaSSE     []string
	Timeout      time.Duration
	EditorTTL    time.Duration
}

// Host is the public directory entry. It contains no upstream address or token.
type Host struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	State        string   `json:"state"`
	Capabilities []string `json:"capabilities"`
	EditorOrigin string   `json:"editorOrigin,omitempty"`
}

// Router is owned by one local serve. Close revokes native sessions and all
// their streams, including hijacked WebSockets and editor listeners.
type Router struct {
	o        Options
	mu       sync.Mutex
	hosts    map[string]*route
	sessions map[*session]struct{}
	localID  string
	closed   bool
	wg       sync.WaitGroup
}

func New(o Options) *Router {
	if o.Timeout <= 0 {
		o.Timeout = 15 * time.Second
	}
	if o.EditorTTL <= 0 {
		o.EditorTTL = 5 * time.Minute
	}
	o.MediaSSE = append([]string(nil), o.MediaSSE...)
	return &Router{o: o, hosts: make(map[string]*route), sessions: make(map[*session]struct{})}
}

// Embedded is the path prefix of the embedded VS Code. The leaf guard marks it
// so the workbench's requests carry the editor key in their path; the desktop
// guard in front of the leaf must mark the same prefix, or every workbench
// WebSocket upgrade is refused for a missing page key (F4, uxload1).
const Embedded = "/vscode/"

// IsPath identifies the reserved desktop API namespace, even on non-local
// daemons where the entire namespace must be absent.
func IsPath(path string) bool { return path == prefix || strings.HasPrefix(path, prefix+"/") }

// Handler wraps the existing, guarded leaf API. Local hosts re-enter that
// handler in-process, retaining its authentication and workspace checks.
// sessions are the leaf guard's browser sessions.
func (d *Router) Handler(sessions *auth.Sessions, leaf http.Handler) http.Handler {
	return auth.New(d.o.Token, sessions).Embed(Embedded).AllowMediaSSE(d.o.MediaSSE...).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == prefix && r.Method == http.MethodGet:
			d.list(w, r)
		case r.URL.Path == prefix+"/register":
			d.register(w, r)
		case IsPath(r.URL.Path):
			d.dispatch(w, r, leaf)
		default:
			leaf.ServeHTTP(w, r)
		}
	}))
}

type fault struct {
	HostID  string `json:"hostID"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Error   string `json:"error"`
	NotSent bool   `json:"notSent,omitempty"`
}

func fail(w http.ResponseWriter, status int, id, code, message string) {
	writeJSON(w, status, fault{HostID: id, Code: code, Message: message, Error: message})
}

func failNotSent(w http.ResponseWriter, status int, id, code, message string) {
	writeJSON(w, status, fault{HostID: id, Code: code, Message: message, Error: message, NotSent: true})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (d *Router) capabilities() []string {
	if d.o.Capabilities == nil {
		return []string{}
	}
	return append([]string{}, d.o.Capabilities()...)
}

func (d *Router) list(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, d.Hosts())
}

// Hosts is the same credential-free directory exposed to the desktop page.
func (d *Router) Hosts() []Host {
	d.mu.Lock()
	list := make([]Host, 0, len(d.hosts)+1)
	if d.localID == "" {
		list = append(list, Host{ID: "self", Name: "本地", Kind: "local", State: "online", Capabilities: d.capabilities()})
	}
	for _, rt := range d.hosts {
		h := rt.public()
		if h.Kind == "local" {
			h.Capabilities = d.capabilities()
		}
		list = append(list, h)
	}
	d.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		if list[i].Kind != list[j].Kind {
			return list[i].Kind == "local"
		}
		return list[i].ID < list[j].ID
	})
	return list
}

func splitPath(path string) (id, rest string) {
	tail := strings.TrimPrefix(path, prefix+"/")
	if path == prefix || tail == "" || strings.HasPrefix(tail, "/") {
		return "", ""
	}
	id, rest, _ = strings.Cut(tail, "/")
	return strings.ToLower(id), "/" + rest
}

func (d *Router) dispatch(w http.ResponseWriter, r *http.Request, leaf http.Handler) {
	id, rest := splitPath(r.URL.Path)
	if id == "" {
		failNotSent(w, 400, "", "host_missing", "缺少宿主标识")
		return
	}
	// The suffix is a leaf /api/ path, never an arbitrary URL or a second
	// desktop router. Reject before selecting either local or remote execution.
	if rest == "/" || path.Clean(rest) != rest || strings.ContainsAny(rest, "\\\x00") || strings.HasPrefix(rest, "//") ||
		rest == "/hosts" || strings.HasPrefix(rest, "/hosts/") {
		failNotSent(w, 400, id, "host_path_invalid", "宿主路径必须指向叶子接口，不能转发宿主注册或目录")
		return
	}
	d.mu.Lock()
	rt := d.hosts[id]
	d.mu.Unlock()
	if rt == nil {
		failNotSent(w, 404, id, "host_unknown", "宿主未登记或已移除")
		return
	}
	if !rt.online() {
		failNotSent(w, 503, id, "host_offline", "宿主已断线，请重新连接该宿主")
		return
	}
	if rest == "/editor" {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// A page renews a still-valid credential shortly before expiry so the
		// cookie store never has a gap; the server keeps the replaced value
		// valid until its own deadline.
		force := r.URL.Query().Get("refresh") == "1"
		info, err := d.editor(rt, force)
		if err != nil {
			fail(w, 503, id, "editor_unavailable", "无法创建编辑器来源，请通过原生连接重试")
			return
		}
		writeJSON(w, 200, info)
		return
	}
	request := r.Clone(r.Context())
	request.URL.Path = "/api" + rest
	request.URL.RawPath = ""
	if rt.kind == "local" {
		ctx, cancel := context.WithCancel(request.Context())
		stop := context.AfterFunc(rt.ctx, cancel)
		defer stop()
		defer cancel()
		if rt.ctx.Err() != nil {
			failNotSent(w, 503, id, "host_offline", "宿主已断线，请重新连接该宿主")
			return
		}
		leaf.ServeHTTP(&streamWriter{ResponseWriter: w, route: rt}, request.WithContext(ctx))
		return
	}
	rt.proxy(w, request, false)
}

func endpoint(s string) (string, error) {
	host, port, err := net.SplitHostPort(s)
	n, numberErr := strconv.Atoi(port)
	// Literal IPv4 loopback only: no DNS, URL, userinfo, path or alternate
	// spelling. Host and Origin on the remote guard use this same address.
	if err != nil || numberErr != nil || host != "127.0.0.1" || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", errors.New("endpoint 必须是 127.0.0.1:端口，端口范围 1–65535")
	}
	return s, nil
}

func (d *Router) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	for _, rt := range d.hosts {
		rt.close()
	}
	d.hosts = make(map[string]*route)
	d.localID = ""
	for s := range d.sessions {
		s.conn.CloseNow()
	}
	d.mu.Unlock()
	d.wg.Wait()
	return nil
}

func sameToken(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
