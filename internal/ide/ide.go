// Package ide implements the Claude Code IDE protocol (docs/api.md v1.22
// item 10): one session-scoped WebSocket MCP server and lock file per
// Loom-launched Claude-family agent.
//
// Claude Code 2.1.289 discovers IDEs only through <config-home>/ide and, when
// CLAUDE_CONFIG_DIR is set, ~/.claude/ide. There is no lock-directory
// environment variable, so Loom writes its own <port>.lock there (never
// touching other lock files) and removes it when the agent's terminal goes
// away. The session is selected with session-scoped CLAUDE_CODE_SSE_PORT; no
// global Claude configuration is written.
package ide

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"loom/internal/apierr"
	"loom/internal/paths"
)

// Root is one directory the agent may read through IDE tools.
type Root struct{ Path string }

// SessionInfo is what loomd knows when it launches an agent.
type SessionInfo struct {
	WorkspaceID string
	Context     string
	CWD         string
	Roots       []Root
}

// Options configures a Manager.
type Options struct {
	// Bridge forwards tool calls to the workspace's editor. Required.
	Bridge Bridge
	// Live lists the runs whose agent terminal still exists; sessions of
	// other runs are stopped. An error (ptyd briefly unreachable) keeps
	// every session. nil keeps sessions until Close.
	Live func() (map[string]bool, error)
	// StartGrace keeps a new session that Live does not list yet (its
	// terminal is created after StartSession returns). Default 15s.
	StartGrace time.Duration
	// Followed reports whether the agent's changes open previews. nil is
	// false.
	Followed func(run string) bool
	// Version is reported in MCP serverInfo.
	Version string
}

// Manager owns every IDE session in one loomd.
type Manager struct {
	opts Options

	mu       sync.Mutex
	sessions map[string]*Session
	closed   bool
	stop     chan struct{}
	wg       sync.WaitGroup
}

// New starts the manager and removes stale Loom lock files left by a
// previous loomd.
func New(opts Options) (*Manager, error) {
	if opts.Bridge == nil {
		return nil, errors.New("ide.Options.Bridge is required")
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.StartGrace <= 0 {
		opts.StartGrace = 15 * time.Second
	}
	m := &Manager{opts: opts, sessions: map[string]*Session{}, stop: make(chan struct{})}
	m.sweep()
	if opts.Live != nil {
		m.wg.Add(1)
		go m.janitor()
	}
	return m, nil
}

// Session is one agent's IDE endpoint.
type Session struct {
	Run     string
	Port    int
	Token   string
	Roots   []Root
	WS      string
	Context string
	CWD     string

	started time.Time // the terminal is created after StartSession returns
	m       *Manager
	ln      net.Listener
	srv     *http.Server
	lock    string
	saved   string // record for Restore; kept when loomd shuts down

	mu    sync.Mutex
	conns map[*client]struct{}

	// Selections are coalesced and sent from one goroutine so a slow
	// Claude never blocks the editor; only the latest counts.
	selMu         sync.Mutex
	selNext       *Selection
	selAck        chan error
	selKick       chan struct{}
	manualContext bool
	manualMu      sync.Mutex
	record        saved
	done          chan struct{}
	closing       sync.Once
}

func (s *Session) isManualContext() bool {
	s.selMu.Lock()
	manual := s.manualContext
	s.selMu.Unlock()
	return manual
}

// queueSelection replaces any unsent selection with sel.
func (s *Session) queueSelection(sel Selection) {
	s.selMu.Lock()
	if s.manualContext {
		s.selMu.Unlock()
		return
	}
	s.selNext = &sel
	s.selMu.Unlock()
	select {
	case s.selKick <- struct{}{}:
	default:
	}
}

func (s *Session) selectionLoop() {
	for {
		select {
		case <-s.done:
			return
		case <-s.selKick:
		}
		s.selMu.Lock()
		sel := s.selNext
		ack := s.selAck
		s.selNext = nil
		s.selAck = nil
		s.selMu.Unlock()
		if sel != nil {
			err := s.notifySelection(*sel)
			if ack != nil {
				ack <- err
			}
		}
	}
}

// client is one WebSocket connection.
type client struct {
	c       *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	wmu     sync.Mutex
	calls   sync.Map // request ID -> context.CancelFunc, local to this client
	closing sync.Once
}

func (c *client) shutdown() {
	c.closing.Do(func() {
		c.cancel()
		_ = c.c.CloseNow()
	})
}

// send writes one JSON message.
func (c *client) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	return c.c.Write(ctx, websocket.MessageText, b)
}

// StartSession creates the lock file, WebSocket listener and MCP endpoint
// for run and returns the session-scoped environment for the CLI.
func (m *Manager) StartSession(run string, info SessionInfo) ([]string, error) {
	if run == "" || strings.ContainsAny(run, "/\\\x00") {
		return nil, errors.New("无效的 run")
	}
	dir, err := lockDir()
	if err != nil {
		return nil, err
	}
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	var ln net.Listener
	var port int
	for i := 0; i < 10; i++ {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port = ln.Addr().(*net.TCPAddr).Port
		lock := filepath.Join(dir, fmt.Sprintf("%d.lock", port))
		if _, statErr := os.Lstat(lock); errors.Is(statErr, os.ErrNotExist) {
			break
		}
		ln.Close()
		ln = nil
	}
	if ln == nil {
		return nil, errors.New("找不到可用的 IDE 端口")
	}
	token, err := randomToken()
	if err != nil {
		ln.Close()
		return nil, err
	}
	roots := info.Roots
	if len(roots) == 0 && info.CWD != "" {
		roots = []Root{{Path: info.CWD}}
	}
	sv := saved{Run: run, Port: port, Token: token, WS: info.WorkspaceID, Context: info.Context, CWD: info.CWD}
	for _, r := range roots {
		sv.Roots = append(sv.Roots, r.Path)
	}
	if _, err := m.open(sv, ln, dir, true); err != nil {
		return nil, err
	}
	return []string{
		fmt.Sprintf("CLAUDE_CODE_SSE_PORT=%d", port),
		"CLAUDE_CODE_AUTO_CONNECT_IDE=true",
		"ENABLE_IDE_INTEGRATION=true",
		"CLAUDE_CODE_IDE_SKIP_AUTO_INSTALL=true",
	}, nil
}

// saved is what a later loomd needs to reopen a running agent's endpoint
// with the same port and token: Claude Code retries only the address it
// has, for about 15 seconds, after loomd restarts or upgrades.
type saved struct {
	Run           string   `json:"run"`
	Port          int      `json:"port"`
	Token         string   `json:"token"`
	WS            string   `json:"ws"`
	Context       string   `json:"context"`
	CWD           string   `json:"cwd"`
	Roots         []string `json:"roots"`
	ManualContext bool     `json:"manualContext,omitempty"`
	ContextPath   string   `json:"contextPath,omitempty"`
}

// savedDir holds one <run>.json per session in Loom's private state.
func savedDir() (string, error) {
	base, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	if err := paths.PrivateDir(base); err != nil {
		return "", err
	}
	dir := filepath.Join(base, "ide")
	return dir, paths.PrivateDir(dir)
}

// open serves sv on ln, writes its lock file and its record, and registers
// the session. When replace is true (StartSession), an existing session for
// sv.Run is forgotten and closed atomically without racing on the shared saved
// record path; Restore passes replace=false so it never clobbers a newer session.
func (m *Manager) open(sv saved, ln net.Listener, lockDir string, replace bool) (*Session, error) {
	sdir, err := savedDir()
	if err != nil {
		ln.Close()
		return nil, err
	}
	roots := make([]Root, len(sv.Roots))
	for i, p := range sv.Roots {
		roots[i] = Root{Path: p}
	}
	s := &Session{
		Run: sv.Run, Port: sv.Port, Token: sv.Token, Roots: roots,
		WS: sv.WS, Context: sv.Context, CWD: sv.CWD,
		manualContext: sv.ManualContext, record: sv,
		started: time.Now(),
		m:       m, ln: ln, lock: filepath.Join(lockDir, fmt.Sprintf("%d.lock", sv.Port)),
		conns:   map[*client]struct{}{},
		selKick: make(chan struct{}, 1),
		done:    make(chan struct{}),
	}
	if err := s.writeLock(); err != nil {
		ln.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.serve)
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		s.close()
		return nil, errors.New("Argo 正在关闭")
	}
	var prev *Session
	if existing, dup := m.sessions[sv.Run]; dup {
		if !replace {
			m.mu.Unlock()
			s.close()
			return nil, errors.New("这个 Agent 已有 IDE 会话")
		}
		// Wake any pending manual-context clear and remove the prior saved
		// record under prev.manualMu before writing the replacement's record
		// at the same <state>/ide/<run>.json path.
		existing.signalClose()
		existing.manualMu.Lock()
		existing.forget()
		existing.manualMu.Unlock()
		prev = existing
	}
	// Serialize the initial record with manual context changes for this run.
	s.manualMu.Lock()
	m.sessions[sv.Run] = s
	m.mu.Unlock()
	b, _ := json.Marshal(sv)
	s.saved = filepath.Join(sdir, sv.Run+".json")
	err = writeAtomic(s.saved, b)
	s.manualMu.Unlock()
	if prev != nil {
		prev.close()
	}
	if err != nil {
		m.stopSessionIf(sv.Run, s)
		s.close()
		return nil, err
	}
	go func() { _ = s.srv.Serve(ln) }()
	go s.selectionLoop()
	return s, nil
}

// Restore reopens the endpoints of agents that outlived the previous loomd
// (live lists the runs whose agent is still running); records of other runs
// are dropped.
func (m *Manager) Restore(live map[string]bool) {
	sdir, err := savedDir()
	if err != nil {
		log.Printf("ide: %v", err)
		return
	}
	dir, err := lockDir()
	if err == nil {
		err = privateDir(dir)
	}
	if err != nil {
		log.Printf("ide: %v", err)
		return
	}
	entries, err := os.ReadDir(sdir)
	if err != nil {
		log.Printf("ide: %v", err)
		return
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(sdir, e.Name())
		var sv saved
		b, err := paths.ReadIdentity(path)
		if err != nil {
			log.Printf("ide: 无法读取 %s，保留原文件：%v", path, err)
			continue
		}
		err = json.Unmarshal(b, &sv)
		if err == nil && (sv.Run+".json" != e.Name() || sv.Port <= 0 || sv.Token == "") {
			err = errors.New("记录不完整")
		}
		if err != nil {
			log.Printf("ide: 丢弃 %s：%v", path, err)
			_ = os.Remove(path)
			continue
		}
		if !live[sv.Run] {
			_ = os.Remove(path)
			continue
		}
		m.mu.Lock()
		_, have := m.sessions[sv.Run]
		m.mu.Unlock()
		if have {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", sv.Port))
		if err != nil {
			log.Printf("ide: %s 的 IDE 端口 %d 无法重新监听，该 Agent 失去 IDE 集成：%v", sv.Run, sv.Port, err)
			_ = os.Remove(path)
			continue
		}
		if _, err := m.open(sv, ln, dir, false); err != nil {
			log.Printf("ide: 恢复 %s：%v", sv.Run, err)
		}
	}
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// StopSession ends one agent's endpoint and removes its lock file.
func (m *Manager) StopSession(run string) {
	m.stopSessionIf(run, nil)
}

func (m *Manager) stopSessionIf(run string, target *Session) {
	m.mu.Lock()
	s := m.sessions[run]
	if s != nil && (target == nil || s == target) {
		// Wake a pending clear before waiting for the last record write.
		// A replacement must not reuse the record until it is removed.
		s.signalClose()
		s.manualMu.Lock()
		s.forget()
		s.manualMu.Unlock()
		delete(m.sessions, run)
	} else {
		s = nil
	}
	m.mu.Unlock()
	if s != nil {
		s.close()
	}
}

// forget removes the record Restore would use: the agent is gone.
func (s *Session) forget() {
	if s.saved != "" {
		_ = os.Remove(s.saved)
		_ = os.Remove(s.saved + ".tmp")
	}
}

// Close stops every session; their records stay so the next loomd can
// reopen the endpoints of agents that keep running.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	close(m.stop)
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.sessions = map[string]*Session{}
	m.mu.Unlock()
	for _, s := range sessions {
		s.close()
	}
	m.wg.Wait()
	return nil
}

// janitor stops sessions whose terminal disappeared. One ptyd list per tick
// serves every session.
func (m *Manager) janitor() {
	defer m.wg.Done()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.reap()
		}
	}
}

func (m *Manager) reap() {
	now := time.Now()
	m.mu.Lock()
	check := false
	for _, s := range m.sessions {
		if now.Sub(s.started) > m.opts.StartGrace {
			check = true
			break
		}
	}
	m.mu.Unlock()
	if !check {
		return
	}
	live, err := m.opts.Live()
	if err != nil {
		return
	}
	m.mu.Lock()
	var gone []*Session
	for run, s := range m.sessions {
		if !live[run] && time.Since(s.started) > m.opts.StartGrace {
			gone = append(gone, s)
		}
	}
	m.mu.Unlock()
	for _, s := range gone {
		m.stopSessionIf(s.Run, s)
	}
}

// lockDir is where Claude Code looks for <port>.lock. The binary resolves
// <CLAUDE_CONFIG_DIR|~/.claude>/ide and also ~/.claude/ide when
// CLAUDE_CONFIG_DIR is set; ~/.claude/ide is always read. Tests and future
// versions can override it with LOOM_CLAUDE_IDE_LOCK_DIR.
func lockDir() (string, error) {
	if d := os.Getenv("LOOM_CLAUDE_IDE_LOCK_DIR"); d != "" {
		if !filepath.IsAbs(d) {
			return "", errors.New("LOOM_CLAUDE_IDE_LOCK_DIR 必须是绝对路径")
		}
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "ide"), nil
}

// privateDir creates dir 0700 when missing without changing an existing
// ~/.claude's permissions.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 不是目录", dir)
	}
	return nil
}

func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

type lockFile struct {
	PID              int      `json:"pid"`
	WorkspaceFolders []string `json:"workspaceFolders"`
	IDEName          string   `json:"ideName"`
	Transport        string   `json:"transport"`
	RunningInWindows bool     `json:"runningInWindows"`
	AuthToken        string   `json:"authToken"`
	// Extra fields are ignored by Claude Code; they let a later loomd find
	// and remove only its own stale files.
	LoomRun string `json:"loomRun,omitempty"`
}

// ideName is what Claude Code's /ide lists. Lock files an Argo 1.0.9 serve
// left behind (a kill -9, a reboot) are named legacyIDEName and must still be
// recognised as ours when stale locks are cleaned up.
const (
	ideName       = "Argo"
	legacyIDEName = "Loom"
)

func (s *Session) writeLock() error {
	// workspaceFolders stays empty: Claude Code matches a lock by
	// CLAUDE_CODE_SSE_PORT first and by folders only for auto-connect, so
	// an empty list keeps every Claude not launched by Loom (Orca, a plain
	// terminal with autoConnectIde on) from attaching to this endpoint and
	// having its edits auto-accepted.
	b, err := json.MarshalIndent(lockFile{
		PID: os.Getpid(), WorkspaceFolders: []string{}, IDEName: ideName,
		Transport: "ws", AuthToken: s.Token, LoomRun: s.Run,
	}, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.lock, b)
}

// The lock file exists only while no Claude is connected (OC-C5). Claude
// Code 2.1.289/2.1.318 reads <port>.lock to find the endpoint at start-up
// and on /ide, never while connected, and every Claude on the machine lists
// every lock it finds: in an Orca pane `/ide` showed "Loom" and the IDE tip
// counted it. After the authenticated client connects the file goes; when
// the last client leaves it is written again for the reconnect. Both run
// under s.mu, and close() removes it after done is closed, so a session
// that is closing never gets its lock back.
func (s *Session) hideLock() {
	if s.lock != "" {
		_ = os.Remove(s.lock)
	}
}

func (s *Session) showLock() {
	select {
	case <-s.done:
		return
	default:
	}
	if err := s.writeLock(); err != nil {
		log.Printf("ide: %s: lock 文件重写失败，下次断开时再试：%v", s.Run, err)
	}
}

func (s *Session) signalClose() {
	s.closing.Do(func() { close(s.done) })
}

func (s *Session) close() {
	s.signalClose()
	if s.srv != nil {
		_ = s.srv.Close()
	}
	if s.ln != nil {
		_ = s.ln.Close()
	}
	s.mu.Lock()
	if s.lock != "" {
		_ = os.Remove(s.lock)
		_ = os.Remove(s.lock + ".tmp")
	}
	for c := range s.conns {
		c.shutdown()
	}
	s.mu.Unlock()
}

// sweep removes lock files written by a previous Loom whose process is gone.
func (m *Manager) sweep() {
	dir, err := lockDir()
	if err != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := paths.ReadIdentity(path)
		if err != nil {
			continue
		}
		var lf lockFile
		if json.Unmarshal(b, &lf) != nil || lf.IDEName != ideName && lf.IDEName != legacyIDEName {
			continue
		}
		if lf.PID > 0 && processAlive(lf.PID) {
			continue
		}
		if err := os.Remove(path); err == nil {
			log.Printf("ide: 清理上次遗留的 lock 文件 %s", path)
		}
	}
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Selection is one selection change in an editor window. Lines are 1-based
// and EndLine/EndChar are the raw selection end (a selection ending at
// column 0 keeps that line); characters are 0-based. Empty Text clears the
// selection.
type Selection struct {
	Workspaces []string `json:"-"` // Set by the sender after checking the workspace.
	Path       string   `json:"path"`
	StartLine  int      `json:"startLine"`
	EndLine    int      `json:"endLine"`
	StartChar  int      `json:"startCharacter"`
	EndChar    int      `json:"endCharacter"`
	Text       string   `json:"text"`
}

// Selection reports an editor selection to the agents of the
// window's workspaces whose roots contain the file.
func (m *Manager) Selection(sel Selection) {
	if !filepath.IsAbs(sel.Path) || len(sel.Workspaces) == 0 {
		return
	}
	m.mu.Lock()
	if len(m.sessions) == 0 {
		m.mu.Unlock()
		return
	}
	var sessions []*Session
	if len(sel.Workspaces) == 1 {
		wantWS := sel.Workspaces[0]
		for _, s := range m.sessions {
			if s.WS == wantWS {
				sessions = append(sessions, s)
			}
		}
	} else {
		ws := make(map[string]bool, len(sel.Workspaces))
		for _, w := range sel.Workspaces {
			ws[w] = true
		}
		for _, s := range m.sessions {
			if ws[s.WS] {
				sessions = append(sessions, s)
			}
		}
	}
	m.mu.Unlock()
	if len(sessions) == 0 {
		return
	}
	n := 0
	for _, s := range sessions {
		if !s.isManualContext() {
			sessions[n] = s
			n++
		}
	}
	sessions = sessions[:n]
	if len(sessions) == 0 {
		return
	}
	sel.Path = filepath.Clean(sel.Path)
	real, err := resolveExisting(sel.Path)
	if err != nil {
		return
	}
	var resolvedRoots map[string]string
	if len(sessions) > 1 {
		resolvedRoots = make(map[string]string)
	}
	for _, s := range sessions {
		if s.containsResolved(real, resolvedRoots) {
			s.queueSelection(sel)
		}
	}
}

// Register mounts the IDE HTTP API.
func (m *Manager) Register(mux *http.ServeMux) {
	// An Argo code-context chip adopts just this managed Agent. Once adopted,
	// delivery owns references; native selection pushes would attach them twice.
	mux.HandleFunc("POST /api/agents/{run}/ide/manual-context", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			WS      string `json:"ws"`
			Context string `json:"context"`
			Path    string `json:"path"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil || v.WS == "" || v.Context == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "需要工作区和上下文"})
			return
		}
		m.mu.Lock()
		s := m.sessions[r.PathValue("run")]
		m.mu.Unlock()
		if s == nil || s.WS != v.WS || s.Context != v.Context {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Agent IDE 会话不属于当前上下文"})
			return
		}
		if _, err := s.checkPath(v.Path); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "路径不在 Agent 工作区根目录内"})
			return
		}
		if err := s.useManualContext(r.Context(), filepath.Clean(v.Path)); err != nil {
			if err == r.Context().Err() {
				writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "切换上下文的请求已取消"})
				return
			}
			apierr.Write(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"manualContext": true})
	})
	// BG202-01: 「Agent 改文件前要我确认」已去掉（BG169-01：openDiff 从不替用户
	// 接受，由 Claude 自己的权限模式决定）。旧页面写它时如实拒绝，不回 200。
	mux.HandleFunc("PUT /api/agents/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "「Agent 改文件前要我确认」已去掉：改文件由 Claude 自己的权限模式确认，Argo 不在编辑器里替你接受"})
	})
}

var errSessionClosed = errors.New("Agent IDE 会话已关闭")

func (s *Session) useManualContext(ctx context.Context, path string) error {
	s.manualMu.Lock()
	defer s.manualMu.Unlock()
	// The request may have been canceled while another clear was in flight.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return errSessionClosed
	default:
	}
	record := s.record
	record.ManualContext, record.ContextPath = true, path
	b, err := json.Marshal(record)
	if err == nil {
		err = writeAtomic(s.saved, b)
	}
	if err != nil {
		return err
	}
	// Always clear the native client, including one that remembers a selection
	// from before loomd restarted. The current, authorized path comes from the
	// chip; there is no dependency on a daemon-local last-selection cache.
	ack := make(chan error, 1)
	s.selMu.Lock()
	s.record, s.manualContext = record, true
	s.selNext, s.selAck = &Selection{Path: path, StartLine: 1, EndLine: 1}, ack
	s.selMu.Unlock()
	select {
	case s.selKick <- struct{}{}:
	default:
	}
	select {
	case err := <-ack:
		return err
	case <-s.done:
		return errSessionClosed
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Session) containsResolved(real string, resolvedRoots map[string]string) bool {
	for _, r := range s.Roots {
		cleaned := filepath.Clean(r.Path)
		var root string
		if resolvedRoots != nil {
			if cached, ok := resolvedRoots[cleaned]; ok {
				root = cached
			} else {
				if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
					root = resolved
				}
				resolvedRoots[cleaned] = root
			}
		} else {
			resolved, err := filepath.EvalSymlinks(cleaned)
			if err != nil {
				continue
			}
			root = resolved
		}
		if root == "" {
			continue
		}
		if within(real, root) {
			return true
		}
	}
	return false
}

func resolveExisting(p string) (string, error) {
	rest := ""
	cur := filepath.Clean(p)
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if _, lerr := os.Lstat(cur); lerr == nil {
			return "", fmt.Errorf("%s 是悬空的符号链接", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(filepath.Separator))
}

// authOK compares the handshake header with the lock token.
func (s *Session) authOK(r *http.Request) bool {
	got := r.Header.Get("X-Claude-Code-Ide-Authorization")
	if got == "" {
		got = r.Header.Get("X-Claude-Code-IDE-Authorization") // canonical form used by Go
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1
}
