package ptyd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/acceptloop"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/hostenv"
	"loom/internal/paths"
	"loom/internal/peercred"
	"loom/internal/perfmode"
	"loom/internal/procid"
	"loom/internal/userscope"
)

// ReplaySize is how much recent output each terminal keeps for reattach
// (4 MiB default in high mode; 1 MiB when ARGO_PERFORMANCE_MODE=eco).
var ReplaySize = perfmode.Pick(4<<20, 1<<20)

// killGrace is how long a hung-up process group gets before SIGKILL.
var killGrace = 3 * time.Second

// Server owns the terminals.
type Server struct {
	mu        sync.Mutex
	attachMu  sync.Mutex
	terms      map[string]*terminal
	creating   map[string]chan struct{} // in-flight creates; lookup(id) waits per-ID until registration & manifest flush finish
	subs       map[chan Event]net.Conn
	conns      map[net.Conn]struct{}
	unaryConns map[net.Conn]struct{}
	listener   net.Listener
	closed     bool
	detaching  bool
	closeOnce  sync.Once
	closeDone  chan struct{}
	wg         sync.WaitGroup
	uid                 int
	lockFile            *os.File
	socket              string
	socketInfo          os.FileInfo
	socketWatchInterval time.Duration
	baseEnv             []string
	loginArgv           []string
	backend             ptyBackend
	persist             *persister // the on-disk terminal list (manifest.go); nil until Listen
	verifiedDaemonPeer  func(peer peercred.Process, allowSupervisor bool) bool
	// searchGate, when set by a test, runs before each terminal of a search
	// is scanned (with the terminal's workspace), standing in for a slow buffer.
	searchGate func(ctx context.Context, ws string)
}

// NewServer returns a server with no terminals.
func NewServer() *Server {
	// ChildEnvironment also drops the launching terminal's identity
	// (hostenv): a ptyd started from an Orca or Herdr pane must not hand that
	// pane's session or HC_* coordinates to every terminal.
	env := hostenv.StripHC(providers.ChildEnvironment(os.Environ()))
	// ChildEnvironment augments existing PATH entries. A launcher with no
	// PATH still needs the user's local tools for bare command names.
	if _, ok := os.LookupEnv("PATH"); !ok {
		if path := hostenv.ToolPath(""); path != "" {
			env = append(env, "PATH="+path)
		}
	}
	kept := env[:0]
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if slices.Contains(hostenv.WorktreeKeys(), key) {
			continue
		}
		switch key {
		case "TERM", "COLORTERM", "NO_COLOR", "LOOM_TERMINAL_ID", "LOOM_CONTEXT", "LOOM_USER_ZDOTDIR":
		default:
			kept = append(kept, e)
		}
	}
	hcb := newHCBackend("")
	s := &Server{
		terms:      map[string]*terminal{},
		creating:   map[string]chan struct{}{},
		subs:       map[chan Event]net.Conn{},
		conns:      map[net.Conn]struct{}{},
		unaryConns: map[net.Conn]struct{}{},
		uid:        os.Getuid(),
		baseEnv:   append(kept, "TERM_PROGRAM="+hostenv.Program),
		loginArgv: []string{LoginShell(), "-l"},
		backend:   hcb,
	}
	hcb.BindServer(s)
	return s
}

// terminalScope is why terminals start unscoped on this host, "" when each
// gets its own scope; a variable so a test can probe again.
var terminalScope = userscope.Unavailable

var (
	peerScopeMembersMu   sync.RWMutex
	peerScopeMembers     = userscope.Members
	ignoreOuterScopeOnce sync.Once
	inheritedPtydScope   = func() string {
		unit, _, err := userscope.Members(os.Getpid())
		if err != nil {
			return ""
		}
		return unit
	}()
	extraInheritedPtydScopes map[string]bool
)

func callPeerScopeMembers(pid int) (string, []int, error) {
	peerScopeMembersMu.RLock()
	fn := peerScopeMembers
	peerScopeMembersMu.RUnlock()
	return fn(pid)
}

func isInheritedPtydScope(unit string) bool {
	if unit == "" {
		return false
	}
	peerScopeMembersMu.RLock()
	matched := unit == inheritedPtydScope || extraInheritedPtydScopes[unit]
	peerScopeMembersMu.RUnlock()
	return matched
}

// SetVerifiedDaemonPeer registers a per-peer kernel-verified daemon predicate
// (matching flock-verified loomd.pid / supervisor.pid + kernel start token) so
// pre-upgrade serve/_supervise daemons sitting inside an inherited argo-term-*
// scope remain admitted without whitelisting the entire scope unit for other PIDs.
func (s *Server) SetVerifiedDaemonPeer(fn func(peer peercred.Process, allowSupervisor bool) bool) {
	s.mu.Lock()
	s.verifiedDaemonPeer = fn
	s.mu.Unlock()
}

func (s *Server) isVerifiedDaemonPeer(peer peercred.Process, allowSupervisor bool) bool {
	s.mu.Lock()
	fn := s.verifiedDaemonPeer
	s.mu.Unlock()
	return fn != nil && fn(peer, allowSupervisor)
}

// IgnoreOuterScopeUnitForTest ignores an explicit inherited test-runner
// argo-term-*/loom-term-* scope unit in -tags=argo_test_bin subprocesses.
func IgnoreOuterScopeUnitForTest(unit string) {
	if !userscope.IsTerminalScopeUnit(unit) {
		return
	}
	peerScopeMembersMu.Lock()
	if extraInheritedPtydScopes == nil {
		extraInheritedPtydScopes = map[string]bool{}
	}
	extraInheritedPtydScopes[unit] = true
	peerScopeMembersMu.Unlock()
}

// IgnoreOuterScopeForTest ignores an inherited test-runner systemd user scope
// (matching internal/server/private_main_test.go) so `go test` run from inside
// an Argo terminal does not self-reject attach-agent calls.
func IgnoreOuterScopeForTest() {
	ignoreOuterScopeOnce.Do(func() {
		if outerUnit, _, err := userscope.Members(os.Getpid()); err == nil && outerUnit != "" {
			peerScopeMembersMu.Lock()
			orig := peerScopeMembers
			peerScopeMembers = func(pid int) (string, []int, error) {
				unit, pids, err := orig(pid)
				if err == nil && unit == outerUnit {
					return "", nil, errors.New("inherited outer test-runner scope")
				}
				return unit, pids, err
			}
			peerScopeMembersMu.Unlock()
		}
	})
}

func isManagedScopeUnit(unit string) bool {
	return strings.HasPrefix(unit, "argo-runner-") ||
		strings.HasPrefix(unit, "loom-runner-") ||
		strings.HasPrefix(unit, "argo-term-") ||
		strings.HasPrefix(unit, "loom-term-")
}

// SocketPath is the private, length-bounded daemon socket.
func SocketPath() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return paths.EnsureSocketPath(filepath.Join(dir, SocketName))
}

// LoginShell is the user's login shell from the passwd database, then
// $SHELL, then /bin/sh.
func LoginShell() string {
	if f, err := os.Open("/etc/passwd"); err == nil {
		defer f.Close()
		uid := fmt.Sprint(os.Getuid())
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			fields := strings.Split(scanner.Text(), ":")
			if len(fields) >= 7 && fields[2] == uid && fields[6] != "" {
				if _, err := os.Stat(fields[6]); err == nil {
					return fields[6]
				}
			}
		}
	}
	if sh := os.Getenv("SHELL"); filepath.IsAbs(sh) {
		return sh
	}
	return "/bin/sh"
}

// ErrRunning means another ptyd already serves the socket.
var ErrRunning = errors.New("ptyd is already running")

// daemonLockWait bounds the wait for a lock descriptor that a just-forked
// child inherited and has not closed at exec yet.
const daemonLockWait = 2 * time.Second

// Listen takes the daemon lock and listens on socket. The directory must be
// private (0700) and the socket is made 0600.
func (s *Server) Listen(socket string) error {
	dir := filepath.Dir(socket)
	if err := paths.PrivateSocketDir(dir); err != nil {
		return err
	}
	lock, err := os.OpenFile(socket+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(daemonLockWait)
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			lock.Close()
			return err
		}
		// A child forked while this descriptor was open shares the lock
		// until it execs (O_CLOEXEC closes it then), so flock can fail for
		// a moment after the previous daemon closed its own descriptor.
		// Likewise, a closing daemon with SetUnlinkOnClose(false) closes its
		// listener (yielding ECONNREFUSED) milliseconds before unlinking the
		// socket and releasing flock. Only treat an existing socket as a live
		// peer if a quick connect does not fail with ECONNREFUSED/ENOENT.
		if !time.Now().Before(deadline) {
			lock.Close()
			return ErrRunning
		}
		if _, statErr := os.Lstat(socket); statErr == nil {
			probeConn, dialErr := net.DialTimeout("unix", socket, 40*time.Millisecond)
			if dialErr == nil {
				probeConn.Close()
				lock.Close()
				return ErrRunning
			}
			if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, os.ErrNotExist) && !errors.Is(dialErr, syscall.ENOENT) {
				lock.Close()
				return ErrRunning
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Holding the lock, any socket file left is stale.
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return err
	}
	s.mu.Lock()
	s.lockFile, s.socket = lock, socket
	if s.backend != nil {
		s.backend.BindServer(s)
	}
	if hcb, ok := s.backend.(*hcBackend); ok {
		hcb.setInstanceID(instanceIDForSocket(socket))
	}
	s.mu.Unlock()
	// Populate readopted terminals BEFORE publishing the listening socket so no
	// client can observe a transient empty list or stall in the accept backlog.
	s.startPersist(socket)

	abortListen := func() {
		s.stopPersist()
		s.mu.Lock()
		terms := make([]*terminal, 0, len(s.terms))
		for _, t := range s.terms {
			terms = append(terms, t)
		}
		s.terms = map[string]*terminal{}
		backend := s.backend
		s.lockFile, s.socket, s.socketInfo = nil, "", nil
		s.mu.Unlock()
		for _, t := range terms {
			t.detaching.Store(true)
			t.close()
		}
		if backend != nil {
			backend.CloseDetach()
		}
		lock.Close()
	}

	ln, err := net.Listen("unix", socket)
	if err != nil {
		abortListen()
		return err
	}
	sockInfo, err := os.Lstat(socket)
	if err != nil {
		ln.Close()
		abortListen()
		return err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(socket, 0600); err != nil {
		ln.Close()
		if cur, statErr := os.Lstat(socket); statErr == nil && os.SameFile(cur, sockInfo) {
			_ = os.Remove(socket)
		}
		abortListen()
		return err
	}
	s.mu.Lock()
	s.listener, s.socketInfo = ln, sockInfo
	s.mu.Unlock()
	return nil
}

const defaultSocketWatchInterval = 30 * time.Second

func (s *Server) removeOwnedSocket() {
	if s.socket == "" || s.socketInfo == nil {
		return
	}
	if cur, err := os.Lstat(s.socket); err == nil && os.SameFile(cur, s.socketInfo) {
		_ = os.Remove(s.socket)
	}
}

func (s *Server) watchIdleUnlinkedSocket(stop <-chan struct{}) {
	s.mu.Lock()
	socket := s.socket
	wantInfo := s.socketInfo
	interval := s.socketWatchInterval
	s.mu.Unlock()
	if interval == 0 {
		interval = defaultSocketWatchInterval
	}
	if socket == "" || wantInfo == nil || interval < 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			cur, err := os.Lstat(socket)
			if err == nil && os.SameFile(cur, wantInfo) {
				continue
			}
			s.mu.Lock()
			if s.closed || s.closeDone != nil {
				s.mu.Unlock()
				return
			}
			if len(s.terms) > 0 || len(s.creating) > 0 || len(s.conns) > 0 || s.persist.unclaimedCount() > 0 {
				s.mu.Unlock()
				continue
			}
			done := make(chan struct{})
			s.closed = true
			s.closeDone = done
			s.mu.Unlock()
			log.Printf("ptyd: socket %s unlinked or replaced while idle; exiting", socket)
			s.CloseDetach()
			close(done)
			return
		}
	}
}

// Serve accepts clients until Close or CloseDetach.
func (s *Server) Serve() error {
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		s.watchIdleUnlinkedSocket(stopWatch)
	}()
	defer func() {
		close(stopWatch)
		<-watchDone
	}()
	for {
		conn, err := acceptloop.Next(s.listener, "ptyd")
		if err != nil {
			// Only a closed listener gets here; an accept failure never
			// ends the daemon (it would kill every terminal).
			s.mu.Lock()
			done := s.closeDone
			s.mu.Unlock()
			if done != nil {
				<-done
			}
			return nil
		}
		uc, ok := conn.(*net.UnixConn)
		if !ok {
			conn.Close()
			continue
		}
		if err := checkPeer(uc, s.uid); err != nil {
			log.Printf("ptyd: refused a client: %v", err)
			conn.Close()
			continue
		}
		peer := peercred.PeerProcess(uc)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				delete(s.unaryConns, conn)
				s.mu.Unlock()
				s.wg.Done()
			}()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("ptyd: recovered panic handling client pid=%d: %v\n%s", peer.PID, r, debug.Stack())
				}
			}()
			s.handle(uc, peer)
		}()
	}
}

// Close stops listening and ends every terminal (tests and shutdown).
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		ln := s.listener
		backend := s.backend
		terms := make([]*terminal, 0, len(s.terms))
		for _, t := range s.terms {
			terms = append(terms, t)
		}
		s.mu.Unlock()
		s.stopPersist() // the list keeps the terminals this shutdown ends
		if ln != nil {
			ln.Close()
		}
		s.disconnectClients()
		for _, t := range terms {
			if !t.meta.External {
				t.hangup()
			}
		}
		for _, t := range terms {
			if !t.meta.External {
				<-t.killDone
				select {
				case <-t.exited:
				case <-time.After(killGrace + time.Second):
				}
			}
			t.close()
		}
		s.wg.Wait()
		if backend != nil {
			backend.Close()
		}
		s.removeOwnedSocket()
		if s.lockFile != nil {
			s.lockFile.Close()
		}
	})
}

// CloseDetach stops accepting new requests, waits for in-flight RPCs to
// finish, flushes the frozen live manifest, and detaches without hanging up
// or killing any underlying herdr-core terminal, allowing a replacement ptyd
// to readopt every live terminal with zero terminal loss.
func (s *Server) CloseDetach() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.detaching = true
		ln := s.listener
		backend := s.backend
		s.mu.Unlock()
		if ln != nil {
			ln.Close()
		}
		// Close streaming and idle connections immediately while giving active
		// unary mutations (e.g. create / release-agent-safe) a short drain window
		// to flush their JSON reply before force-disconnecting stragglers.
		s.disconnectNonUnaryClients()
		for deadline := time.Now().Add(500 * time.Millisecond); s.hasUnaryConns() && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		s.disconnectClients()
		s.wg.Wait()
		s.stopPersist()
		s.mu.Lock()
		s.detaching = false
		allTerms := make([]*terminal, 0, len(s.terms))
		liveTerms := make([]*terminal, 0, len(s.terms))
		for _, t := range s.terms {
			allTerms = append(allTerms, t)
			if !t.removing {
				liveTerms = append(liveTerms, t)
			}
		}
		s.mu.Unlock()
		if err := s.flushDetachManifest(liveTerms); err != nil {
			log.Printf("ptyd: flush detach manifest: %v", err)
		}
		for _, t := range allTerms {
			t.detaching.Store(true)
			t.close()
		}
		if backend != nil {
			backend.CloseDetach()
		}
		s.removeOwnedSocket()
		if s.lockFile != nil {
			s.lockFile.Close()
		}
	})
}

func (s *Server) markUnaryConn(conn net.Conn, active bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unaryConns == nil {
		s.unaryConns = map[net.Conn]struct{}{}
	}
	if active {
		if s.closed {
			return false
		}
		s.unaryConns[conn] = struct{}{}
		return true
	}
	delete(s.unaryConns, conn)
	return true
}

func (s *Server) hasUnaryConns() bool {
	s.mu.Lock()
	n := len(s.unaryConns)
	s.mu.Unlock()
	return n > 0
}

func (s *Server) disconnectNonUnaryClients() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		if _, unary := s.unaryConns[conn]; !unary {
			conns = append(conns, conn)
		}
	}
	s.mu.Unlock()
	for _, conn := range conns {
		conn.Close()
	}
}

// disconnectClients interrupts handshakes, control requests and subscriptions.
// Both shutdown paths set closed before calling it, so Serve cannot add a new
// handler while the owner joins the existing ones.
func (s *Server) disconnectClients() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		conn.Close()
	}
}

// checkPeer requires the connecting process to be the same user. The
// platform implementation is shared by every local control surface.
func checkPeer(conn *net.UnixConn, uid int) error {
	if err := peercred.Check(conn, uid); err != nil {
		return fmt.Errorf("ptyd: %w", err)
	}
	return nil
}

func taskPeer(peer peercred.Process) error {
	if !peer.Alive() {
		return errors.New("发起连接的进程已退出或无法核实，ptyd 拒绝连接")
	}
	level, from, err := providers.TaskCapOf(peer.PID, "")
	if err != nil {
		return err
	}
	if !peer.Alive() {
		return errors.New("发起连接的进程已退出或无法核实，ptyd 拒绝连接")
	}
	if level != "" && level != providers.AutonomyFull {
		return fmt.Errorf("后台任务 %s（自主级别 %s）不能直接连接 ptyd 操作终端", from, level)
	}
	return nil
}

type peerRestriction struct {
	level       string
	from        string
	wrapperOnly bool
}

func isWrapperLifecycleOp(op string) bool {
	switch op {
	case "await-viewer", "viewer-started", "release-agent", "release-agent-safe", "detach-agent":
		return true
	default:
		return false
	}
}

func (s *Server) peerGate(peer peercred.Process) (peerRestriction, error) {
	if err := taskPeer(peer); err != nil {
		return peerRestriction{}, err
	}
	type rawTerm struct {
		t        *terminal
		removing bool
	}
	type termSnapshot struct {
		id            string
		run           string
		endedRun      string
		isAgent       bool
		hasEndedAgent bool
		alive         bool
		removing      bool
		pid           int
		start         string
		ownerPID      int
		ownerStart    string
	}
	s.mu.Lock()
	rawTerms := make([]rawTerm, 0, len(s.terms))
	for _, t := range s.terms {
		rawTerms = append(rawTerms, rawTerm{t: t, removing: t.removing})
	}
	s.mu.Unlock()
	terms := make([]termSnapshot, 0, len(rawTerms))
	for _, rt := range rawTerms {
		rt.t.mu.Lock()
		run, _ := rt.t.agentIdentityLocked()
		endedRun := rt.t.endedAgentRunLocked()
		terms = append(terms, termSnapshot{
			id:            rt.t.meta.ID,
			run:           run,
			endedRun:      endedRun,
			isAgent:       len(rt.t.meta.Agent) != 0 || rt.t.agentOwnerPID > 0,
			hasEndedAgent: len(rt.t.meta.EndedAgent) != 0,
			alive:         rt.t.meta.Alive,
			removing:      rt.removing,
			pid:           rt.t.meta.PID,
			start:         rt.t.shellStart,
			ownerPID:      rt.t.agentOwnerPID,
			ownerStart:    rt.t.agentOwnerStart,
		})
		rt.t.mu.Unlock()
	}

	var ancestors ancestorChain
	ancestorsWalked := false
	peerDescendsFrom := func(ancestorPID int, ancestorStart string) bool {
		if peer.PID <= 1 || ancestorPID <= 1 || peer.PID == ancestorPID {
			return false
		}
		if !ancestorsWalked {
			ancestors = walkAncestors(peer.PID)
			ancestorsWalked = true
		}
		return ancestors.contains(ancestorPID, ancestorStart)
	}

	isOwnWrapper := false
	var matchedRuns []string
	addRun := func(r string) {
		if r != "" && !slices.Contains(matchedRuns, r) {
			matchedRuns = append(matchedRuns, r)
		}
	}
	for _, lt := range terms {
		if !lt.isAgent && !lt.hasEndedAgent {
			continue
		}
		if lt.isAgent && lt.ownerPID > 0 && (lt.alive || lt.ownerStart != "") {
			if peer.PID == lt.ownerPID && lt.ownerStart != "" && peer.Start == lt.ownerStart {
				if lt.alive && !lt.removing {
					isOwnWrapper = true
				}
				if lt.run == "" {
					return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
				}
				addRun(lt.run)
				continue
			}
			if peerDescendsFrom(lt.ownerPID, lt.ownerStart) {
				if lt.run == "" {
					return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
				}
				addRun(lt.run)
			}
			continue
		}
		if lt.pid > 1 && (lt.alive || lt.start != "") {
			if peer.PID == lt.pid && lt.start != "" && peer.Start == lt.start {
				if lt.isAgent {
					if lt.alive && !lt.removing {
						isOwnWrapper = true
					}
					if lt.run == "" {
						return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
					}
					addRun(lt.run)
				}
				if lt.hasEndedAgent {
					if lt.endedRun == "" {
						return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
					}
					addRun(lt.endedRun)
				}
				continue
			}
			if peerDescendsFrom(lt.pid, lt.start) {
				if lt.isAgent {
					if lt.run == "" {
						return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
					}
					addRun(lt.run)
				}
				if lt.hasEndedAgent {
					if lt.endedRun == "" {
						return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
					}
					addRun(lt.endedRun)
				}
			}
		}
	}
	verifiedDaemon := !isOwnWrapper && len(matchedRuns) == 0 && s.isVerifiedDaemonPeer(peer, true)
	unmatchedTermScope := ""
	if unit, _, err := callPeerScopeMembers(peer.PID); err == nil && unit != "" && !isInheritedPtydScope(unit) {
		if strings.HasPrefix(unit, "argo-runner-") || strings.HasPrefix(unit, "loom-runner-") {
			return peerRestriction{}, fmt.Errorf("任务 scope %s 内的进程不能直接连接 ptyd 操作终端", unit)
		}
		if !verifiedDaemon && (strings.HasPrefix(unit, "argo-term-") || strings.HasPrefix(unit, "loom-term-")) {
			matchedLive := false
			for _, lt := range terms {
				if !userscope.IsTerminalUnit(unit, lt.id) {
					continue
				}
				if lt.alive && !lt.removing {
					matchedLive = true
				}
				if lt.isAgent {
					if lt.run == "" {
						return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
					}
					addRun(lt.run)
				}
				if lt.hasEndedAgent {
					if lt.endedRun == "" {
						return peerRestriction{}, errors.New("受管 Agent 终端缺少有效身份，ptyd 拒绝连接")
					}
					addRun(lt.endedRun)
				}
			}
			if !matchedLive {
				unmatchedTermScope = unit
			}
		}
	}

	limit, from := "", ""
	// Skip PeerIdentityReadOnly for an in-process test client dialing the same
	// PID (ptydtest runs ptyd inside the server test process, where tests bind
	// os.Getpid() to mock runs while still using ptyd for test setup/cleanup).
	// In production ptyd is always a standalone daemon, so peer.PID != os.Getpid().
	if peer.PID != os.Getpid() && !verifiedDaemon {
		// For a live terminal's own `argo _agent` wrapper, ptyd already verified
		// its exact (PID, Start, run) binding above. Its runtime.json is
		// legitimately absent during startup (await-viewer/viewer-started) and
		// legitimately marked Exited during teardown (release-agent/detach-agent),
		// which would trip AgentRunFromPeerReadOnly's live-runtime check on
		// peer.PID itself. Inspect peer's parent chain for any enclosing run while
		// checking the wrapper's own manifest directly via matchedRuns below.
		lookupPID := peer.PID
		if isOwnWrapper {
			lookupPID = 0
			if st, ok := procid.StatMeta(peer.PID); ok && st.PPID > 1 {
				lookupPID = st.PPID
			}
		}
		if lookupPID > 1 && lookupPID != os.Getpid() {
			peerID, err := providers.PeerIdentityReadOnly(lookupPID, "", "")
			if err != nil {
				return peerRestriction{}, err
			}
			if peerID.Limit != "" && peerID.Limit != providers.AutonomyFull {
				limit, from = peerID.Limit, peerID.From
			}
		}
	}
	for _, run := range matchedRuns {
		m, mErr := store.ManifestReadOnly(run)
		if mErr != nil {
			return peerRestriction{}, mErr
		}
		if m.Autonomy == "" || m.Autonomy == providers.AutonomyFull {
			continue
		}
		if !providers.ValidAutonomy(m.Autonomy) {
			return peerRestriction{}, fmt.Errorf("Agent %s 自主级别无效：%q", run, m.Autonomy)
		}
		if limit == "" {
			limit, from = m.Autonomy, run
		} else if combined := providers.StricterAutonomy(limit, m.Autonomy); combined != limit {
			limit, from = combined, run
		}
	}
	if !peer.Alive() {
		return peerRestriction{}, errors.New("发起连接的进程已退出或无法核实，ptyd 拒绝连接")
	}
	if limit != "" && limit != providers.AutonomyFull {
		if isOwnWrapper && unmatchedTermScope == "" {
			return peerRestriction{level: limit, from: from, wrapperOnly: true}, nil
		}
		return peerRestriction{}, fmt.Errorf("Agent %s（自主级别 %s）不能直接连接 ptyd 操作终端", from, limit)
	}
	if unmatchedTermScope != "" {
		return peerRestriction{}, fmt.Errorf("终端 scope %s 无对应的存活终端，ptyd 拒绝连接", unmatchedTermScope)
	}
	return peerRestriction{}, nil
}

// isScopePlainLiveUserTerminal returns true only when unit matches a live,
// non-removing plain terminal in s.terms with no managed Agent ownership (live
// or released EndedAgent) and no unmanaged Agent CLI anywhere in its process
// tree or scope members (foreground, stopped, backgrounded, or reparented).
// Removing, exited, deleted, unknown, managed-Agent, released-Agent, and
// unmanaged-Agent terminal scopes all fail closed.
func (s *Server) isScopePlainLiveUserTerminal(unit string, memberPIDs []int) bool {
	type rawTerm struct {
		t        *terminal
		removing bool
	}
	s.mu.Lock()
	rawTerms := make([]rawTerm, 0, len(s.terms))
	for _, t := range s.terms {
		rawTerms = append(rawTerms, rawTerm{t: t, removing: t.removing})
	}
	s.mu.Unlock()
	matchedPIDs := make([]int, 0, 1)
	matched := false
	for _, rt := range rawTerms {
		rt.t.mu.Lock()
		isUnit := userscope.IsTerminalUnit(unit, rt.t.meta.ID)
		alive := rt.t.meta.Alive
		isAgent := len(rt.t.meta.Agent) != 0 || len(rt.t.meta.EndedAgent) != 0 || rt.t.agentOwnerPID > 0
		pid := rt.t.meta.PID
		rt.t.mu.Unlock()
		if !isUnit {
			continue
		}
		if rt.removing || !alive || isAgent {
			return false
		}
		matched = true
		if pid > 0 {
			matchedPIDs = append(matchedPIDs, pid)
		}
	}
	if !matched {
		return false
	}
	if _, ok := providers.AnyAgentProcessInPIDs(memberPIDs); ok {
		return false
	}
	for _, pid := range matchedPIDs {
		if _, ok := providers.AnyAgentProcessInTree(pid); ok {
			return false
		}
	}
	return true
}

func (s *Server) isPeerInLiveAgentTerminal(pid int) bool {
	if pid <= 1 {
		return false
	}
	type rawTerm struct {
		t        *terminal
		removing bool
	}
	type termProc struct {
		pid        int
		start      string
		ownerPID   int
		ownerStart string
		isAgent    bool
		alive      bool
		removing   bool
	}
	s.mu.Lock()
	rawTerms := make([]rawTerm, 0, len(s.terms))
	for _, t := range s.terms {
		rawTerms = append(rawTerms, rawTerm{t: t, removing: t.removing})
	}
	s.mu.Unlock()
	procs := make([]termProc, 0, len(rawTerms))
	for _, rt := range rawTerms {
		rt.t.mu.Lock()
		procs = append(procs, termProc{
			pid:        rt.t.meta.PID,
			start:      rt.t.shellStart,
			ownerPID:   rt.t.agentOwnerPID,
			ownerStart: rt.t.agentOwnerStart,
			isAgent:    len(rt.t.meta.Agent) != 0 || len(rt.t.meta.EndedAgent) != 0 || rt.t.agentOwnerPID > 0,
			alive:      rt.t.meta.Alive,
			removing:   rt.removing,
		})
		rt.t.mu.Unlock()
	}
	var ancestors ancestorChain
	ancestorsWalked := false
	matchesProc := func(rootPID int, rootStart string) bool {
		if rootPID <= 1 {
			return false
		}
		if pid == rootPID {
			return rootStart == "" || procid.Start(pid) == rootStart
		}
		if !ancestorsWalked {
			ancestors = walkAncestors(pid)
			ancestorsWalked = true
		}
		return ancestors.contains(rootPID, rootStart)
	}
	for _, tp := range procs {
		inShell := (tp.alive || tp.start != "") && matchesProc(tp.pid, tp.start)
		inOwner := (tp.alive || tp.ownerStart != "") && matchesProc(tp.ownerPID, tp.ownerStart)
		if !inShell && !inOwner {
			continue
		}
		if tp.isAgent || tp.removing || !tp.alive {
			return true
		}
		if tp.pid > 1 {
			if _, ok := providers.AnyAgentProcessInTree(tp.pid); ok {
				return true
			}
		}
	}
	return false
}

func (s *Server) checkDetachShutdownPeer(peer peercred.Process) error {
	if !peer.Alive() {
		return errors.New("发起连接的进程已退出或无法核实，拒绝 detach-shutdown")
	}
	peerTask := providers.ResolveTaskPeer(peer.PID, "", true)
	if peerTask.CapErr != nil {
		return peerTask.CapErr
	}
	if peerTask.CallerErr != nil {
		return peerTask.CallerErr
	}
	if peerTask.HasCaller || peerTask.CapLevel != "" {
		return errors.New("后台任务不能执行 detach-shutdown")
	}
	verifiedServe := s.isVerifiedDaemonPeer(peer, false)
	if unit, memberPIDs, err := callPeerScopeMembers(peer.PID); err == nil && unit != "" && !isInheritedPtydScope(unit) {
		if strings.HasPrefix(unit, "argo-runner-") || strings.HasPrefix(unit, "loom-runner-") {
			return errors.New("任务 scope 内的进程不能执行 detach-shutdown")
		}
		if !verifiedServe && (strings.HasPrefix(unit, "argo-term-") || strings.HasPrefix(unit, "loom-term-")) && !s.isScopePlainLiveUserTerminal(unit, memberPIDs) {
			return errors.New("Agent 或非存活终端 scope 内的进程不能执行 detach-shutdown")
		}
	}
	if !verifiedServe {
		if peerRun, err := providers.AgentRunFromPeerReadOnly(peer.PID); err != nil {
			return err
		} else if peerRun != "" {
			return errors.New("受管 Agent 不能执行 detach-shutdown")
		}
	}
	if s.isPeerInLiveAgentTerminal(peer.PID) {
		return errors.New("Agent 或非存活终端进程树内的进程不能执行 detach-shutdown")
	}
	if _, ok := providers.PeerDescendsFromAgentCLI(peer.PID); ok {
		return errors.New("Agent 进程树内的进程不能执行 detach-shutdown")
	}
	if !peer.Alive() {
		return errors.New("发起连接的进程已退出或无法核实，拒绝 detach-shutdown")
	}
	return nil
}

func (s *Server) handle(conn net.Conn, peer peercred.Process) {
	defer conn.Close()
	var hello Request
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if err := readJSON(conn, &hello); err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})
	if hello.Op != "hello" || hello.Version != Version {
		WriteJSON(conn, Response{Error: fmt.Sprintf("protocol version %d required", Version), Version: Version})
		return
	}
	// Freeze the caller's task and interactive Agent capability before accepting
	// any ptyd operation, including raw attach input (BG492-02). Never judge an
	// exited peer as an unrestricted user (BG492-01).
	restriction, err := s.peerGate(peer)
	if err != nil {
		WriteJSON(conn, errResponse(err))
		return
	}
	if err := WriteJSON(conn, Response{
		OK:             true,
		Version:        Version,
		PID:            os.Getpid(),
		AwaitViewer:    true,
		DocEvents:      true,
		KeyboardGuard:  true,
		DetachShutdown: s.supportsDetachShutdown(),
	}); err != nil {
		return
	}
	var next []byte // a byte the search watcher read ahead
	for {
		var req Request
		var r io.Reader = conn
		if next != nil {
			r, next = io.MultiReader(bytes.NewReader(next), conn), nil
		}
		if err := readJSON(r, &req); err != nil {
			return
		}
		if restriction.wrapperOnly && !isWrapperLifecycleOp(req.Op) {
			if err := WriteJSON(conn, errResponse(fmt.Errorf("Agent %s（自主级别 %s）的包装进程仅允许自生命周期操作，拒绝 %s", restriction.from, restriction.level, req.Op))); err != nil {
				return
			}
			continue
		}
		switch req.Op {
		case "attach":
			s.attach(conn, req)
			return
		case "await-viewer":
			WriteJSON(conn, s.awaitViewer(conn, req, peer))
			return
		case "subscribe":
			s.subscribe(conn)
			return
		case "detach-shutdown":
			if err := s.checkDetachShutdownPeer(peer); err != nil {
				WriteJSON(conn, errResponse(err))
				return
			}
			if err := s.flushPersist(); err != nil {
				WriteJSON(conn, errResponse(err))
				return
			}
			s.mu.Lock()
			if s.closeDone == nil {
				s.closeDone = make(chan struct{})
				done := s.closeDone
				s.mu.Unlock()
				_ = WriteJSON(conn, Response{OK: true})
				_ = conn.Close()
				go func() {
					defer close(done)
					s.CloseDetach()
				}()
				return
			}
			s.mu.Unlock()
			_ = WriteJSON(conn, Response{OK: true})
			return
		}
		var resp Response
		unary := req.Op == "release-agent" || req.Op == "release-agent-safe" ||
			req.Op == "attach-agent" || req.Op == "detach-agent" ||
			req.Op == "viewer-started" || req.Op == "create" || req.Op == "create-await-viewer"
		if unary && !s.markUnaryConn(conn, true) {
			_ = WriteJSON(conn, errResponse(ErrUnavailable))
			return
		}
		switch {
		case req.Op == "release-agent", req.Op == "release-agent-safe":
			resp = s.releaseAgent(req, peer)
		case req.Op == "attach-agent":
			resp = s.attachAgent(req, peer)
		case req.Op == "detach-agent":
			resp = s.detachAgent(req, peer)
		case req.Op == "viewer-started":
			resp = s.viewerStarted(req, peer)
		case req.Op == "search":
			var gone bool
			if resp, next, gone = s.searchWatched(conn, req); gone {
				return
			}
		case req.Op == "input", req.Op == "input-agent":
			var gone bool
			if resp, next, gone = s.inputWatched(conn, req); gone {
				return
			}
		case req.Op == "create" || req.Op == "create-await-viewer":
			resp = s.createRequest(req, peer)
		default:
			resp = s.request(req)
		}
		err := WriteJSON(conn, resp)
		if unary {
			s.markUnaryConn(conn, false)
		}
		if err != nil {
			return
		}
	}
}

func (s *Server) supportsDetachShutdown() bool {
	s.mu.Lock()
	_, ok := s.backend.(*hcBackend)
	s.mu.Unlock()
	return ok
}

func (s *Server) unclaimedIDs() map[string]bool {
	s.mu.Lock()
	p := s.persist
	s.mu.Unlock()
	return p.unclaimedIDSet()
}

var fallbackStreamEpochSeq atomic.Uint64

func newStreamEpoch() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	seq := fallbackStreamEpochSeq.Add(1)
	return fmt.Sprintf("%x-%x-%x", os.Getpid(), time.Now().UnixNano(), seq)
}

func (s *Server) lookup(id string) (*terminal, error) {
	retriedUnclaimed := false
	for {
		s.mu.Lock()
		t := s.terms[id]
		if t != nil {
			removing := t.removing
			s.mu.Unlock()
			if removing {
				return nil, errors.New("terminal not found")
			}
			return t, nil
		}
		if wait := s.creating[id]; wait != nil {
			s.mu.Unlock()
			<-wait
			continue
		}
		backend := s.backend
		closed := s.closed
		p := s.persist
		s.mu.Unlock()
		if !closed && p.isUnclaimed(id) {
			if !retriedUnclaimed {
				retriedUnclaimed = true
				if hcb, ok := backend.(*hcBackend); ok && hcb.tryRetryUnclaimed(s, p) {
					continue
				}
			}
			return nil, ErrUnavailable
		}
		if closed || backend == nil || !strings.HasPrefix(id, externalTermIDPrefix) {
			return nil, errors.New("terminal not found")
		}
		backend.SyncExternal(s, id)
		s.mu.Lock()
		t = s.terms[id]
		removing := t == nil || t.removing
		s.mu.Unlock()
		if removing {
			return nil, errors.New("terminal not found")
		}
		return t, nil
	}
}

func errResponse(err error) Response { return Response{Error: err.Error()} }

// Observation replies from a closing daemon must not look authoritative:
// its manifest was frozen before the terminals were hung up.
func (s *Server) observationResponse(resp Response) Response {
	s.mu.Lock()
	closing := s.closed
	s.mu.Unlock()
	if closing {
		return errResponse(ErrUnavailable)
	}
	return resp
}

// creatorForPeer prevents a task connected directly to ptyd from forging the
// display-only creator in CreateSpec. An unowned loomd may still pass the
// server-verified creator of the original CLI peer or a restore record.
func creatorForPeer(peer int, supplied *TerminalCreator, resolve func(int) (providers.TaskMeta, bool, error)) (*TerminalCreator, error) {
	task, owned, err := resolve(peer)
	if err != nil {
		return nil, fmt.Errorf("确认终端创建任务失败，未创建终端：%w", err)
	}
	if owned {
		return &TerminalCreator{Execution: task.ID, Name: task.Name}, nil
	}
	return supplied, nil
}

func (s *Server) createRequest(req Request, peer peercred.Process) Response {
	if req.Spec == nil {
		return errResponse(errors.New("spec is required"))
	}
	creator, err := creatorForPeer(peer.PID, req.Spec.Creator, providers.TaskExecutionFromPeer)
	if err != nil {
		return errResponse(err)
	}
	req.Spec.Creator = creator
	req.Spec.AwaitViewer = req.Op == "create-await-viewer"
	t, err := s.create(*req.Spec)
	if err != nil {
		return errResponse(err)
	}
	info := t.info()
	return Response{OK: true, Terminal: &info}
}

func (s *Server) request(req Request) Response {
	switch req.Op {
	case "file-grant":
		return s.fileGrant(req)
	case "list":
		s.mu.Lock()
		backend := s.backend
		closed := s.closed
		p := s.persist
		s.mu.Unlock()
		if !closed && backend != nil {
			if hcb, ok := backend.(*hcBackend); ok && p.unclaimedCount() > 0 {
				hcb.tryRetryUnclaimed(s, p)
			}
			backend.SyncExternal(s, "")
		}
		// info() takes the terminal's lock and looks at the process; the
		// server's lock (every lookup needs it) is only held to copy the set.
		s.mu.Lock()
		terms := make([]*terminal, 0, len(s.terms))
		for _, t := range s.terms {
			if !t.removing {
				terms = append(terms, t)
			}
		}
		p = s.persist
		s.mu.Unlock()
		unclaimed := p.unclaimedCount()
		sortTerminals(terms)
		list := make([]Info, len(terms))
		if len(terms) == 1 {
			list[0] = terms[0].infoCached()
		} else if len(terms) > 1 {
			workers := min(len(terms), 8)
			var next atomic.Int64
			var wg sync.WaitGroup
			work := func() {
				for {
					idx := int(next.Add(1) - 1)
					if idx >= len(terms) {
						return
					}
					list[idx] = terms[idx].infoCached()
				}
			}
			wg.Add(workers - 1)
			for i := 1; i < workers; i++ {
				go func() {
					defer wg.Done()
					work()
				}()
			}
			work()
			wg.Wait()
		}
		// Close freezes the live manifest before hanging up children. A list
		// racing that shutdown must not expose those hangups as CLI failures.
		return s.observationResponse(Response{OK: true, Terminals: list, Unclaimed: unclaimed})
	case "get":
		t, err := s.lookup(req.ID)
		if err != nil {
			return s.observationResponse(errResponse(err))
		}
		info := t.info()
		t.mu.Lock()
		info.InputAt, info.Keyboard = t.inputAt, t.keyboardLocked()
		t.mu.Unlock()
		return s.observationResponse(Response{OK: true, Terminal: &info})
	case "screen":
		t, err := s.lookup(req.ID)
		if err != nil {
			return s.observationResponse(errResponse(err))
		}
		screen := t.screen()
		return s.observationResponse(Response{OK: true, Screen: &screen})
	case "input", "input-agent":
		return s.inputRequest(context.Background(), req)
	case "resize":
		t, err := s.lookup(req.ID)
		if err != nil {
			return errResponse(err)
		}
		if err := t.resize(req.Cols, req.Rows); err != nil {
			return errResponse(err)
		}
		return Response{OK: true}
	case "repaint":
		t, err := s.lookup(req.ID)
		if err != nil {
			return errResponse(err)
		}
		t.repaint()
		return Response{OK: true}
	case "rename":
		t, err := s.lookup(req.ID)
		if err != nil {
			return errResponse(err)
		}
		title := cleanTitle(req.Title)
		t.mu.Lock()
		t.meta.Title, t.pinned = title, title != ""
		if title == "" {
			t.meta.Title = t.autoTitle
		}
		title = t.meta.Title
		t.titleSig = titleSignature(title)
		t.queueLocked(Event{Type: "title", Title: title})
		sess := t.session()
		t.mu.Unlock()
		// OnRename can publish a newer peer title before it returns.
		s.publishFrom(t, Event{Type: "title", ID: t.meta.ID, Title: title})
		if sess != nil {
			sess.OnRename(title)
		}
		return Response{OK: true}
	case "sync-title":
		t, err := s.lookup(req.ID)
		if err != nil {
			return errResponse(err)
		}
		t.mu.Lock()
		sess := t.session()
		t.mu.Unlock()
		if sess != nil {
			sess.OnRename(cleanTitle(req.Title))
		}
		return Response{OK: true}
	case "sync-ws-name":
		s.mu.Lock()
		backend := s.backend
		s.mu.Unlock()
		if backend != nil {
			backend.SyncWorkspaceName(s, req.WS, req.Title, req.Folders)
		}
		return Response{OK: true}
	case "kill", "kill-verified":
		t, err := s.lookup(req.ID)
		if err != nil {
			return errResponse(err)
		}
		if req.Op == "kill-verified" {
			if err := t.verifyKill(req.PID, req.Start, req.NoClients); err != nil {
				return errResponse(err)
			}
		}
		if err := s.remove(t); err != nil {
			return errResponse(err)
		}
		return Response{OK: true}
	}
	return errResponse(fmt.Errorf("unknown op %q", req.Op))
}

// Created is immutable after publication. Sort the pointers before taking
// snapshots so ordering never moves the much larger Info values.
func sortTerminals(list []*terminal) {
	slices.SortStableFunc(list, func(a, b *terminal) int {
		return a.meta.Created.Compare(b.meta.Created)
	})
}

func newTerminalID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "t" + hex.EncodeToString(b)
}

func clampSize(cols, rows int) (int, int) {
	if cols < 2 || cols > 1000 {
		cols = 80
	}
	if rows < 1 || rows > 1000 {
		rows = 24
	}
	return cols, rows
}

// terminalEnvironment is the one environment boundary for a new terminal and
// for an Agent terminal returning to a shell. The caller's entries precede the
// terminal's own color declarations and identity; inherited colour/launcher
// markers are removed.
func (s *Server) terminalEnvironment(id, context string, extra []string) []string {
	env := append(append([]string(nil), s.baseEnv...), extra...)
	env = append(env, "TERM=xterm-256color", "COLORTERM=truecolor", "LOOM_TERMINAL_ID="+id, "LOOM_CONTEXT="+context)
	env = providers.ColorEnvironment(env)
	return hostenv.DropBlank(env)
}

// integratedLogin returns the same login-shell invocation as Create with no
// explicit command. argv remains the public Command recorded for restore.
func (s *Server) integratedLogin(argv, env []string) ([]string, []string) {
	command := append([]string(nil), argv...)
	if dir, err := shellIntegration(true); err != nil {
		log.Printf("ptyd: shell integration unavailable: %v", err)
	} else {
		command, env = integrateShell(dir, command, env)
	}
	return command, env
}

func (s *Server) create(spec CreateSpec) (*terminal, error) {
	viewer, err := viewerSpec(spec)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(spec.CWD) {
		return nil, errors.New("cwd must be absolute")
	}
	if info, err := os.Stat(spec.CWD); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("cwd %s is not a directory", spec.CWD)
	}
	argv := spec.Command
	if len(argv) == 0 {
		argv = s.loginArgv
	}
	for _, e := range spec.Env {
		if key, _, ok := strings.Cut(e, "="); !ok || key == "" {
			return nil, fmt.Errorf("invalid environment entry %q", e)
		}
	}
	if strings.IndexByte(spec.Context, 0) >= 0 {
		return nil, errors.New("context contains NUL")
	}
	cols, rows := clampSize(spec.Cols, spec.Rows)
	trust, err := newTrustObserver(spec.Trust, argv, spec.Agent, spec.CWD, cols, rows)
	if err != nil {
		return nil, err
	}
	id := newTerminalID()
	env := s.terminalEnvironment(id, spec.Context, spec.Env)
	isLoginShell := len(spec.Command) == 0
	command := append([]string(nil), argv...)
	if isLoginShell {
		command, env = s.integratedLogin(argv, env)
	}
	if resolved, ok := resolveExecInEnv(command[0], spec.CWD, env); ok {
		command[0] = resolved
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = spec.CWD
	cmd.Env = env
	// Its own systemd user scope (FT57-03, D75): what the terminal leaves
	// running after `nohup … &`, setsid or a subshell that exited stays in
	// it, so loomd can still tell which terminal a listener came from.
	why := terminalScope()
	if why == "" {
		why = userscope.Wrap(cmd, userscope.TerminalUnit(id))
	}
	if why != "" {
		log.Printf("ptyd: terminal %s unscoped: %s", id, why)
	}
	runArgv := append([]string(nil), cmd.Args...)
	auto := cleanTitle(spec.AutoTitle)
	if auto == "" {
		auto = filepath.Base(argv[0])
	}
	title := cleanTitle(spec.Title)
	displayTitle := title
	if displayTitle == "" {
		displayTitle = auto
	}

	// Initialize s.backend and register the per-ID create barrier under a brief
	// s.mu critical section, then run backend.Start outside s.mu so slow
	// herdr-core Start/Attach RPCs never stall concurrent list/get/screen/input
	// requests. HoldStartGate is always enabled so the child stays paused on the
	// ahc-gate FIFO until !s.closed is verified, s.terms[id] is registered,
	// s.flushPersist() has flushed the manifest, and readLoop/waitLoop/inputLoop
	// are live; s.creating[id] synchronizes lookup(id) if FIFO creation falls back.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if trust != nil {
			trust.close()
		}
		return nil, errors.New("ptyd is shutting down")
	}
	if s.backend == nil {
		hcb := newHCBackend("")
		hcb.BindServer(s)
		s.backend = hcb
	}
	backend := s.backend
	if s.creating == nil {
		s.creating = map[string]chan struct{}{}
	}
	createDone := make(chan struct{})
	s.creating[id] = createDone
	s.mu.Unlock()
	defer func() {
		if createDone != nil {
			s.mu.Lock()
			delete(s.creating, id)
			s.mu.Unlock()
			close(createDone)
		}
	}()

	sess, err := backend.Start(sessionStartSpec{
		ID:            id,
		WS:            spec.WS,
		WSName:        spec.WSName,
		Context:       spec.Context,
		CWD:           spec.CWD,
		Title:         displayTitle,
		OrigArgv0:     argv[0],
		Command:       runArgv,
		Env:           env,
		Cols:          cols,
		Rows:          rows,
		Display:       spec.Display,
		Agent:         spec.Agent,
		LoginShell:    isLoginShell,
		HoldStartGate: true,
	})
	if err != nil {
		if trust != nil {
			trust.close()
		}
		return nil, err
	}
	defer sess.ReleaseStartGate()

	pid := sess.PID()
	t := &terminal{
		server: s,
		meta: Info{
			ID: id, WS: spec.WS, HCAddr: sess.HCAddr(), CWD: spec.CWD, Command: append([]string(nil), argv...),
			Cols: cols, Rows: rows, Alive: true, Created: time.Now().UTC(), PID: pid, Agent: spec.Agent, EndedAgent: spec.EndedAgent,
			Title: title, Context: spec.Context, Creator: spec.Creator,
		},
		wsName:      strings.TrimSpace(spec.WSName),
		shellEnv:    append([]string(nil), spec.ShellEnv...),
		shellStart:  procid.Start(pid),
		streamEpoch: newStreamEpoch(),
		autoTitle:   auto,
		pinned:     title != "",
		sess:       sess,
		loginShell: isLoginShell,
		replay:     newRing(ReplaySize),
		vt:         newVT(),
		trust:      trust,
		viewer:     viewer,
		clients:    map[*client]struct{}{},
		exited:     make(chan struct{}),
		killDone:   make(chan struct{}),
		readDone:   make(chan struct{}),
		inq:        make(chan queuedInput, inputQueueLen),
	}
	t.vt.Resize(cols, rows)
	if t.meta.Title == "" {
		t.meta.Title = auto
	}
	if t.trust != nil {
		t.trust.term = t
		t.meta.StartupTrust = TrustPending
	}
	if viewer != nil {
		viewer.start = procid.Start(pid)
		t.meta.AwaitingViewer = true
		t.meta.ViewerDeadline = time.Now().UTC().Add(ViewerWaitTimeout)
	}
	t.titleSig = titleSignature(t.meta.Title)
	t.refreshAgentMetaCacheLocked()
	t.cond = sync.NewCond(&t.mu)
	sess.BindTerminal(t)
	s.mu.Lock()
	if s.closed {
		if createDone != nil {
			delete(s.creating, id)
		}
		s.mu.Unlock()
		if createDone != nil {
			close(createDone)
			createDone = nil
		}
		fgDone := t.hangupForeground()
		exited := make(chan struct{})
		stopPoll := make(chan struct{})
		if pid <= 0 || t.shellStart == "" {
			close(exited)
		} else {
			shellStart := t.shellStart
			go func() {
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					if procid.Start(pid) != shellStart {
						close(exited)
						return
					}
					select {
					case <-stopPoll:
						return
					case <-ticker.C:
					}
				}
			}()
		}
		<-sess.Hangup(pid, exited, fgDone)
		close(stopPoll)
		sess.ReleaseStartGate()
		_ = sess.Close()
		if trust != nil {
			trust.close()
		}
		return nil, errors.New("ptyd is shutting down")
	}
	s.terms[t.meta.ID] = t
	s.publishLocked(Event{Type: "created", ID: t.meta.ID})
	if createDone != nil {
		delete(s.creating, id)
	}
	s.mu.Unlock()
	if err := s.flushPersist(); err != nil {
		log.Printf("ptyd: flush created terminal %s manifest: %v", t.meta.ID, err)
	}
	go t.readLoop()
	go t.waitLoop()
	go t.inputLoop()
	if createDone != nil {
		close(createDone)
		createDone = nil
	}
	sess.ReleaseStartGate()
	return t, nil
}

func resolveExecInEnv(prog, cwd string, env []string) (string, bool) {
	if prog == "" || strings.ContainsRune(prog, filepath.Separator) {
		return "", false
	}
	pathVal := lookupEnv(env, "PATH")
	if pathVal == "" {
		return "", false
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			dir = cwd
		} else if !filepath.IsAbs(dir) && cwd != "" {
			dir = filepath.Join(cwd, dir)
		}
		cand := filepath.Join(dir, prog)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand, true
		}
	}
	return "", false
}

// releaseAgent converts a live Agent terminal to an ordinary login shell.
// Only the terminal's own _agent incarnation may do it: a CLI child, another
// Agent, or an API client cannot detach somebody else's Agent identity. The
// returned argv/env are executed by that wrapper in the same PTY and cwd.
func (s *Server) releaseAgent(req Request, peer peercred.Process) Response {
	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	// The same lock covers guarded Agent writes and the whole handoff. An
	// accepted write that the CLI did not consume must be discarded before a
	// shell can inherit the terminal; a later Agent write must be refused.
	t.inputMu.Lock()
	t.mu.Lock()
	if !t.meta.Alive || len(t.meta.Agent) == 0 || t.meta.PID != peer.PID || peer.Start == "" || procid.Start(peer.PID) != peer.Start {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return errResponse(errTerminalIdentityChanged)
	}
	sess := t.session()
	if sess == nil {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return errResponse(fmt.Errorf("清理 Agent 未消费的终端输入失败，没有续接 shell：%w", os.ErrClosed))
	}
	// Release t.mu while FlushInput drains/RPCs (keeping t.inputMu held so all
	// guarded Agent writes and handoffs stay serialized), preventing a 1s+ stall
	// on t.readLoop(), attached clients, and ptyd list.
	t.mu.Unlock()
	if err := sess.FlushInput(); err != nil {
		t.inputMu.Unlock()
		return errResponse(fmt.Errorf("清理 Agent 未消费的终端输入失败，没有续接 shell：%w", err))
	}
	t.mu.Lock()
	if !t.meta.Alive || len(t.meta.Agent) == 0 || t.meta.PID != peer.PID || procid.Start(peer.PID) != peer.Start {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return errResponse(errTerminalIdentityChanged)
	}
	argv := append([]string(nil), s.loginArgv...)
	env := s.terminalEnvironment(t.meta.ID, t.meta.Context, t.shellEnv)
	command, env := s.integratedLogin(argv, env)
	t.meta.EndedAgent = t.meta.Agent
	t.meta.Agent = nil
	t.refreshAgentMetaCacheLocked()
	t.meta.Command = argv
	t.loginShell = true
	t.inputHandoff++ // cancel the unwritten remainder of every in-flight input
	auto := ""
	if len(argv) > 0 {
		auto = cleanTitle(filepath.Base(argv[0]))
	}
	t.autoTitle = auto
	titleChanged := false
	if !t.pinned && auto != "" {
		titleChanged = t.meta.Title != auto
		t.meta.Title = auto
		t.titleSig = titleSignature(auto)
	}
	res := demoteResult{
		endedAgent:   t.meta.EndedAgent,
		title:        t.meta.Title,
		pinned:       t.pinned,
		titleChanged: titleChanged,
		command:      append([]string(nil), argv...),
	}
	t.mu.Unlock()
	t.inputMu.Unlock()
	sess.OnReleaseAgent()
	if titleChanged {
		go sess.OnRename(res.title)
	}
	if t.trust != nil {
		t.trust.close()
	}
	// The next ptyd must offer a shell, never restart the CLI. Unlike ordinary
	// coalesced metadata writes, this transition is acknowledged only once the
	// restore list has it; a failed write refuses the handoff explicitly.
	if err := s.flushPersist(); err != nil {
		return errResponse(fmt.Errorf("保存 Agent 退出后的 shell 状态失败：%w", err))
	}
	s.emitAgentReleased(t, res)
	return Response{OK: true, Command: command, Env: env}
}

// agentOwnerWatchInterval is how often watchAgentOwner checks liveness of an
// in-place Agent owner process in case OSC 133 is unavailable or disabled.
var agentOwnerWatchInterval = time.Second

func agentIdentityFromMeta(raw json.RawMessage) (run, launch string) {
	var meta struct {
		Run    string `json:"run"`
		Launch string `json:"launch"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &meta) != nil {
		return "", ""
	}
	return meta.Run, meta.Launch
}

// agentIdentityLocked returns the cached (run, launch) parsed from t.meta.Agent,
// re-parsing only when t.meta.Agent has changed. Caller must hold t.mu.
func (t *terminal) agentIdentityLocked() (run, launch string) {
	if len(t.meta.Agent) == 0 {
		if t.agentMetaValid {
			t.agentMetaCached = nil
			t.agentRunCached = ""
			t.agentLaunchCached = ""
			t.agentMetaValid = false
		}
		return "", ""
	}
	if t.agentMetaValid && bytes.Equal(t.agentMetaCached, t.meta.Agent) {
		return t.agentRunCached, t.agentLaunchCached
	}
	run, launch = agentIdentityFromMeta(t.meta.Agent)
	t.agentMetaCached = bytes.Clone(t.meta.Agent)
	t.agentRunCached = run
	t.agentLaunchCached = launch
	t.agentMetaValid = true
	return run, launch
}

// endedAgentRunLocked returns the cached run parsed from t.meta.EndedAgent,
// re-parsing only when t.meta.EndedAgent has changed. Caller must hold t.mu.
func (t *terminal) endedAgentRunLocked() string {
	if len(t.meta.EndedAgent) == 0 {
		if t.endedMetaValid {
			t.endedMetaCached = nil
			t.endedAgentRunCached = ""
			t.endedMetaValid = false
		}
		return ""
	}
	if t.endedMetaValid && bytes.Equal(t.endedMetaCached, t.meta.EndedAgent) {
		return t.endedAgentRunCached
	}
	run, _ := agentIdentityFromMeta(t.meta.EndedAgent)
	t.endedMetaCached = bytes.Clone(t.meta.EndedAgent)
	t.endedAgentRunCached = run
	t.endedMetaValid = true
	return run
}

// refreshAgentMetaCacheLocked refreshes cached agentRun/endedAgentRun strings
// immediately after t.meta.Agent or t.meta.EndedAgent changes. Caller must hold
// t.mu (or own t exclusively before registration).
func (t *terminal) refreshAgentMetaCacheLocked() {
	_, _ = t.agentIdentityLocked()
	_ = t.endedAgentRunLocked()
}

type ancestorEntry struct {
	pid   int
	start string
}

// ancestorChain holds up to 63 strict live non-zombie ancestors of a process
// collected in one procid.StatMeta walk with zero heap allocations.
type ancestorChain struct {
	entries [64]ancestorEntry
	n       int
}

func walkAncestors(pid int) ancestorChain {
	var chain ancestorChain
	if pid <= 1 {
		return chain
	}
	var seen [64]int
	seenN := 0
	cur := pid
	for hop := 0; hop < 64 && cur > 1; hop++ {
		for i := 0; i < seenN; i++ {
			if seen[i] == cur {
				return chain
			}
		}
		seen[seenN] = cur
		seenN++
		st, ok := procid.StatMeta(cur)
		if !ok || st.Zombie {
			return chain
		}
		if hop > 0 {
			chain.entries[chain.n] = ancestorEntry{pid: cur, start: st.Start}
			chain.n++
		}
		if st.PPID == cur {
			return chain
		}
		cur = st.PPID
	}
	return chain
}

func (c *ancestorChain) contains(ancestorPID int, ancestorStart string) bool {
	if ancestorPID <= 1 {
		return false
	}
	for i := 0; i < c.n; i++ {
		if c.entries[i].pid == ancestorPID {
			return ancestorStart == "" || c.entries[i].start == ancestorStart
		}
	}
	return false
}

// isDescendantOf reports whether pid is a live strict descendant of ancestorPID
// (verified against ancestorStart when non-empty).
func isDescendantOf(pid, ancestorPID int, ancestorStart string) bool {
	if pid <= 1 || ancestorPID <= 1 || pid == ancestorPID {
		return false
	}
	var seen [64]int
	seenN := 0
	cur := pid
	for hop := 0; hop < 64 && cur > 1; hop++ {
		for i := 0; i < seenN; i++ {
			if seen[i] == cur {
				return false
			}
		}
		seen[seenN] = cur
		seenN++
		st, ok := procid.StatMeta(cur)
		if !ok || st.Zombie {
			return false
		}
		if hop > 0 && cur == ancestorPID {
			return ancestorStart == "" || st.Start == ancestorStart
		}
		if st.PPID == cur {
			return false
		}
		cur = st.PPID
	}
	return false
}

type demoteResult struct {
	endedAgent   json.RawMessage
	title        string
	pinned       bool
	titleChanged bool
	command      []string
}

// isForegroundTerminalChild verifies that childPID/childStart is a live
// non-zombie foreground descendant of shellPID/shellStart on the exact same
// controlling TTY.
func isForegroundTerminalChild(childPID int, childStart string, shellPID int, shellStart string) bool {
	if childPID <= 1 || childStart == "" || shellPID <= 1 {
		return false
	}
	childInfo, ok := procid.StatMeta(childPID)
	if !ok || childInfo.Zombie || childInfo.Start == "" || childInfo.Start != childStart {
		return false
	}
	shellInfo, ok := procid.StatMeta(shellPID)
	if !ok || shellInfo.Zombie || shellInfo.Start == "" || (shellStart != "" && shellInfo.Start != shellStart) {
		return false
	}
	if childInfo.TTY == 0 || childInfo.TTY != shellInfo.TTY {
		return false
	}
	if childInfo.PGID <= 0 || childInfo.TPGID <= 0 || childInfo.PGID != childInfo.TPGID || shellInfo.TPGID != childInfo.PGID {
		return false
	}
	return isDescendantOf(childPID, shellPID, shellStart)
}

func (s *Server) isPeerInLiveTerminal(pid int) bool {
	if pid <= 1 {
		return false
	}
	type termProc struct {
		pid   int
		start string
	}
	s.mu.Lock()
	procs := make([]termProc, 0, len(s.terms))
	for _, t := range s.terms {
		t.mu.Lock()
		if t.meta.Alive && t.meta.PID > 1 {
			procs = append(procs, termProc{pid: t.meta.PID, start: t.shellStart})
		}
		t.mu.Unlock()
	}
	s.mu.Unlock()
	var ancestors ancestorChain
	ancestorsWalked := false
	for _, tp := range procs {
		if pid == tp.pid {
			if tp.start == "" || procid.Start(pid) == tp.start {
				return true
			}
			continue
		}
		if !ancestorsWalked {
			ancestors = walkAncestors(pid)
			ancestorsWalked = true
		}
		if ancestors.contains(tp.pid, tp.start) {
			return true
		}
	}
	return false
}

// attachAgent dynamically promotes a live non-external plain terminal to an
// in-place managed Agent bound to child process (req.PID, req.Start).
func (s *Server) attachAgent(req Request, peer peercred.Process) Response {
	if !peer.Alive() {
		return errResponse(errors.New("发起连接的进程已退出或无法核实，拒绝原位托管"))
	}
	peerTask := providers.ResolveTaskPeer(peer.PID, "", false)
	if peerTask.CapErr != nil {
		return errResponse(peerTask.CapErr)
	}
	if peerTask.CallerErr != nil {
		return errResponse(peerTask.CallerErr)
	}
	if peerTask.HasCaller || peerTask.CapLevel != "" {
		return errResponse(errors.New("后台任务不能执行原位托管"))
	}
	verifiedServe := s.isVerifiedDaemonPeer(peer, false)
	if unit, _, err := callPeerScopeMembers(peer.PID); err == nil && isManagedScopeUnit(unit) && !isInheritedPtydScope(unit) {
		if !verifiedServe || strings.HasPrefix(unit, "argo-runner-") || strings.HasPrefix(unit, "loom-runner-") {
			return errResponse(errors.New("终端或任务 scope 内的进程不能执行原位托管"))
		}
	}
	if !verifiedServe {
		if peerRun, err := providers.AgentRunFromPeer(peer.PID); err != nil {
			return errResponse(err)
		} else if peerRun != "" {
			return errResponse(errors.New("受管 Agent 不能执行原位托管"))
		}
	}
	if s.isPeerInLiveTerminal(peer.PID) {
		return errResponse(errors.New("终端进程树内的进程不能执行原位托管"))
	}
	if !peer.Alive() {
		return errResponse(errors.New("发起连接的进程已退出或无法核实，拒绝原位托管"))
	}

	if req.ID == "" || req.Run == "" || req.Launch == "" || req.PID <= 1 || req.Start == "" || len(req.Agent) == 0 {
		return errResponse(errors.New("attach-agent 缺少必要参数"))
	}
	metaRun, metaLaunch := agentIdentityFromMeta(req.Agent)
	if metaRun != req.Run || metaLaunch != req.Launch {
		return errResponse(errors.New("attach-agent 元数据与 run/launch 不匹配"))
	}
	m, err := store.Manifest(req.Run)
	if err != nil || m.LaunchID != req.Launch {
		return errResponse(errors.New("attach-agent manifest 不存在或 launch 不匹配"))
	}
	if !m.InPlace {
		return errResponse(errors.New("attach-agent 仅允许原位托管的 manifest"))
	}
	if rt, rerr := store.ReadLaunchRuntime(m); rerr == nil {
		if rt.Exited != nil || rt.PID != req.PID || rt.ProcessStart != req.Start {
			return errResponse(errors.New("attach-agent launch 已启动或已结束"))
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return errResponse(errors.New("attach-agent 无法读取 launch 运行状态"))
	}
	if procid.Start(req.PID) != req.Start {
		return errResponse(errTerminalIdentityChanged)
	}

	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	s.reapDeadAgentOwner(t)

	s.attachMu.Lock()
	s.mu.Lock()
	others := make([]*terminal, 0, len(s.terms))
	for _, other := range s.terms {
		others = append(others, other)
	}
	s.mu.Unlock()
	for _, other := range others {
		if other == t {
			continue
		}
		other.mu.Lock()
		alive := other.meta.Alive
		otherRun, _ := other.agentIdentityLocked()
		otherPID, otherStart := other.agentOwnerPID, other.agentOwnerStart
		other.mu.Unlock()
		if !alive {
			continue
		}
		if otherRun == req.Run || (otherPID == req.PID && otherStart == req.Start) {
			s.attachMu.Unlock()
			return errResponse(errTerminalIdentityChanged)
		}
	}

	t.inputMu.Lock()
	t.mu.Lock()
	if !t.meta.Alive || t.meta.External || len(t.meta.Agent) != 0 || t.agentOwnerPID != 0 {
		t.mu.Unlock()
		t.inputMu.Unlock()
		s.attachMu.Unlock()
		return errResponse(errTerminalIdentityChanged)
	}
	if m.WorkspaceID == "" || m.WorkspaceID != t.meta.WS {
		t.mu.Unlock()
		t.inputMu.Unlock()
		s.attachMu.Unlock()
		return errResponse(errors.New("attach-agent 工作区与终端不匹配"))
	}
	if !isForegroundTerminalChild(req.PID, req.Start, t.meta.PID, t.shellStart) {
		t.mu.Unlock()
		t.inputMu.Unlock()
		s.attachMu.Unlock()
		return errResponse(errTerminalIdentityChanged)
	}
	sess := t.session()
	if sess == nil {
		t.mu.Unlock()
		t.inputMu.Unlock()
		s.attachMu.Unlock()
		return errResponse(os.ErrClosed)
	}

	prevEnded := t.meta.EndedAgent
	prevAutoTitle := t.autoTitle
	prevTitle := t.meta.Title
	prevTitleSig := t.titleSig
	prevCmd := append([]string(nil), t.meta.Command...)
	prevLogin := t.loginShell

	agentRaw := append(json.RawMessage(nil), req.Agent...)
	t.prevAutoTitle = t.autoTitle
	t.meta.Agent = agentRaw
	t.meta.EndedAgent = nil
	t.refreshAgentMetaCacheLocked()
	t.agentOwnerPID = req.PID
	t.agentOwnerStart = req.Start
	t.inputHandoff++
	t.loginShell = true
	if len(s.loginArgv) > 0 && len(t.meta.Command) == 0 {
		t.meta.Command = append([]string(nil), s.loginArgv...)
	}
	auto := cleanTitle(req.AutoTitle)
	titleChanged := false
	if auto != "" {
		t.autoTitle = auto
		if !t.pinned {
			titleChanged = t.meta.Title != auto
			t.meta.Title = auto
			t.titleSig = titleSignature(auto)
		}
	}
	attachedTitle := t.meta.Title
	attachedPinned := t.pinned
	info := t.infoLocked()
	t.mu.Unlock()
	t.inputMu.Unlock()
	s.attachMu.Unlock()

	rollback := func() bool {
		t.inputMu.Lock()
		t.mu.Lock()
		clearLabel := false
		if t.agentOwnerPID == req.PID && t.agentOwnerStart == req.Start {
			t.meta.Agent = nil
			t.meta.EndedAgent = prevEnded
			t.refreshAgentMetaCacheLocked()
			t.agentOwnerPID = 0
			t.agentOwnerStart = ""
			t.prevAutoTitle = ""
			t.autoTitle = prevAutoTitle
			t.meta.Title = prevTitle
			t.titleSig = prevTitleSig
			t.meta.Command = prevCmd
			t.loginShell = prevLogin
			t.inputHandoff++
			clearLabel = true
		} else if t.meta.Alive && len(t.meta.Agent) == 0 && t.agentOwnerPID == 0 {
			clearLabel = true
		}
		t.mu.Unlock()
		t.inputMu.Unlock()
		return clearLabel
	}

	if err := sess.OnAttachAgent(req.Run, req.Launch); err != nil {
		rollback()
		return errResponse(fmt.Errorf("同步终端标签失败：%w", err))
	}
	if err := s.flushPersist(); err != nil {
		if rollback() {
			sess.OnReleaseAgent()
		}
		return errResponse(fmt.Errorf("保存原位托管状态失败：%w", err))
	}

	pinned := attachedPinned
	ev := Event{
		Type:   "agent-attached",
		ID:     t.meta.ID,
		Run:    req.Run,
		Agent:  agentRaw,
		Title:  attachedTitle,
		Pinned: &pinned,
	}
	t.mu.Lock()
	stillOwner := t.meta.Alive && t.agentOwnerPID == req.PID && t.agentOwnerStart == req.Start
	needClearLabel := !stillOwner && t.meta.Alive && len(t.meta.Agent) == 0 && t.agentOwnerPID == 0
	if stillOwner {
		t.queueLocked(ev)
		if titleChanged {
			t.queueLocked(Event{Type: "title", Title: attachedTitle})
		}
	}
	t.mu.Unlock()
	if !stillOwner {
		if needClearLabel {
			sess.OnReleaseAgent()
		}
		return errResponse(errTerminalIdentityChanged)
	}
	if titleChanged {
		go sess.OnRename(attachedTitle)
	}
	s.publish(ev)
	t.startAgentOwnerWatcher(req.PID, req.Start)
	return Response{OK: true, Terminal: &info}
}

// detachAgent atomically flushes unread input and demotes an in-place Agent
// terminal back to its live parent shell. Only the attached owner process may
// invoke it.
func (s *Server) detachAgent(req Request, peer peercred.Process) Response {
	if req.ID == "" || req.Run == "" || req.Launch == "" {
		return errResponse(errTerminalIdentityChanged)
	}
	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	t.inputMu.Lock()
	t.mu.Lock()
	metaRun, metaLaunch := t.agentIdentityLocked()
	if !t.meta.Alive || t.agentOwnerPID <= 0 || peer.PID != t.agentOwnerPID || peer.Start == "" || peer.Start != t.agentOwnerStart || procid.Start(peer.PID) != peer.Start || metaRun != req.Run || metaLaunch != req.Launch {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return errResponse(errTerminalIdentityChanged)
	}
	sess := t.session()
	if sess == nil {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return errResponse(fmt.Errorf("清理 Agent 未消费的终端输入失败：%w", os.ErrClosed))
	}
	// Release t.mu while FlushInput drains/RPCs, keeping t.inputMu held so
	// guarded Agent writes and demotion stay serialized.
	t.mu.Unlock()
	if err := sess.FlushInput(); err != nil {
		t.inputMu.Unlock()
		return errResponse(fmt.Errorf("清理 Agent 未消费的终端输入失败：%w", err))
	}
	t.mu.Lock()
	metaRun, metaLaunch = t.agentIdentityLocked()
	if !t.meta.Alive || t.agentOwnerPID <= 0 || peer.PID != t.agentOwnerPID || peer.Start != t.agentOwnerStart || procid.Start(peer.PID) != peer.Start || metaRun != req.Run || metaLaunch != req.Launch {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return errResponse(errTerminalIdentityChanged)
	}
	res := t.demoteInPlaceLocked()
	t.mu.Unlock()
	t.inputMu.Unlock()

	sess.OnReleaseAgent()
	if res.titleChanged {
		go sess.OnRename(res.title)
	}
	err = s.flushPersist()
	s.emitAgentReleased(t, res)
	if err != nil {
		return errResponse(fmt.Errorf("保存 Agent 退出后的 shell 状态失败：%w", err))
	}
	return Response{OK: true}
}

func (t *terminal) demoteInPlaceLocked() demoteResult {
	t.stopAgentOwnerWatcherLocked()
	t.meta.EndedAgent = t.meta.Agent
	t.meta.Agent = nil
	t.refreshAgentMetaCacheLocked()
	t.agentOwnerPID = 0
	t.agentOwnerStart = ""
	t.inputHandoff++
	restoredAuto := t.prevAutoTitle
	if restoredAuto == "" && len(t.meta.Command) > 0 {
		restoredAuto = cleanTitle(filepath.Base(t.meta.Command[0]))
	}
	t.prevAutoTitle = ""
	t.autoTitle = restoredAuto
	titleChanged := false
	if !t.pinned && restoredAuto != "" {
		titleChanged = t.meta.Title != restoredAuto
		t.meta.Title = restoredAuto
		t.titleSig = titleSignature(restoredAuto)
	}
	return demoteResult{
		endedAgent:   t.meta.EndedAgent,
		title:        t.meta.Title,
		pinned:       t.pinned,
		titleChanged: titleChanged,
		command:      append([]string(nil), t.meta.Command...),
	}
}

func (s *Server) emitAgentReleased(t *terminal, res demoteResult) {
	run, _ := agentIdentityFromMeta(res.endedAgent)
	pinned := res.pinned
	ev := Event{
		Type:    "agent-released",
		ID:      t.meta.ID,
		Run:     run,
		Title:   res.title,
		Pinned:  &pinned,
		Command: res.command,
	}
	// Persistence runs without the terminal lock. Another launch of the
	// same run may already have replaced or cleared this history.
	s.mu.Lock()
	defer s.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if s.terms[t.meta.ID] != t || !bytes.Equal(t.meta.EndedAgent, res.endedAgent) {
		return
	}
	if t.meta.Alive {
		t.queueLocked(ev)
		if res.titleChanged {
			t.queueLocked(Event{Type: "title", Title: res.title})
		}
	}
	s.publishLocked(ev)
}

// reapDeadAgentOwner self-heals a terminal whose in-place Agent owner process
// died unexpectedly (e.g. SIGKILL/OOM) without calling detach-agent.
func (s *Server) reapDeadAgentOwner(t *terminal) {
	t.mu.Lock()
	pid, start := t.agentOwnerPID, t.agentOwnerStart
	alive := t.meta.Alive
	t.mu.Unlock()
	if !alive || pid <= 0 {
		return
	}
	if start != "" && procid.Start(pid) == start {
		return
	}
	t.inputMu.Lock()
	t.mu.Lock()
	if !t.meta.Alive || t.agentOwnerPID != pid || t.agentOwnerStart != start || (start != "" && procid.Start(pid) == start) {
		t.mu.Unlock()
		t.inputMu.Unlock()
		return
	}
	sess := t.session()
	if sess != nil {
		// Release t.mu while FlushInput drains/RPCs, keeping t.inputMu held so
		// guarded Agent writes and demotion stay serialized.
		t.mu.Unlock()
		if err := sess.FlushInput(); err != nil {
			log.Printf("ptyd: reap dead agent owner flush input failed terminal=%s: %v", t.meta.ID, err)
		}
		t.mu.Lock()
		if !t.meta.Alive || t.agentOwnerPID != pid || t.agentOwnerStart != start || (start != "" && procid.Start(pid) == start) {
			t.mu.Unlock()
			t.inputMu.Unlock()
			return
		}
		sess = t.session()
	}
	res := t.demoteInPlaceLocked()
	t.mu.Unlock()
	t.inputMu.Unlock()
	if sess != nil {
		sess.OnReleaseAgent()
		if res.titleChanged {
			go sess.OnRename(res.title)
		}
	}
	if err := s.flushPersist(); err != nil {
		log.Printf("ptyd: reap dead agent owner flush failed terminal=%s: %v", t.meta.ID, err)
	}
	s.emitAgentReleased(t, res)
}

func (t *terminal) startAgentOwnerWatcher(pid int, start string) {
	t.mu.Lock()
	if !t.meta.Alive || t.agentOwnerPID != pid || t.agentOwnerStart != start {
		t.mu.Unlock()
		return
	}
	t.stopAgentOwnerWatcherLocked()
	stop := make(chan struct{})
	t.ownerWatchStop = stop
	t.mu.Unlock()
	go t.watchAgentOwner(pid, start, stop)
}

func (t *terminal) stopAgentOwnerWatcherLocked() {
	if t.ownerWatchStop != nil {
		close(t.ownerWatchStop)
		t.ownerWatchStop = nil
	}
}

func (t *terminal) watchAgentOwner(pid int, start string, stop <-chan struct{}) {
	interval := agentOwnerWatchInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.exited:
			return
		case <-ticker.C:
			if procid.Start(pid) != start {
				if t.server != nil {
					t.server.reapDeadAgentOwner(t)
				}
				return
			}
		}
	}
}

var errTerminalIdentityChanged = errors.New("terminal identity changed")

// verifyKill binds a resource action to the terminal's current shell. The
// process start check distinguishes pid reuse; NoClients protects an orphan
// that gained an attached window after the confirmation was shown.
func (t *terminal) verifyKill(pid int, start string, noClients bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if pid <= 0 || start == "" || !t.meta.Alive || t.meta.PID != pid || procid.Start(pid) != start || noClients && len(t.clients) != 0 {
		return errTerminalIdentityChanged
	}
	return nil
}

// remove ends a terminal and forgets it once its process has exited.
func (s *Server) remove(t *terminal) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("ptyd is shutting down")
	}
	if s.terms[t.meta.ID] != t {
		s.mu.Unlock()
		return errTerminalIdentityChanged
	}
	if t.removing {
		s.mu.Unlock()
		return nil
	}
	t.removing = true
	s.mu.Unlock()
	t.hangup()
	go func() {
		<-t.killDone
		<-t.exited
		s.mu.Lock()
		delete(s.terms, t.meta.ID)
		s.publishLocked(Event{Type: "removed", ID: t.meta.ID})
		s.mu.Unlock()
		t.close()
	}()
	return nil
}

func (s *Server) publish(ev Event) {
	s.publishFrom(nil, ev)
}

// External IDs can be reused while the previous reader or waiter is
// finishing. Check the binding under the same lock as subscriber delivery.
func (s *Server) publishFrom(t *terminal, ev Event) {
	s.mu.Lock()
	var overflowed []net.Conn
	if t == nil || s.terms[ev.ID] == t {
		overflowed = s.publishLocked(ev)
	}
	s.mu.Unlock()
	// The writer can be blocked on a partial frame and unable to see ch close.
	for _, conn := range overflowed {
		conn.Close()
	}
}

// Only command_failed overflow returns connections to close outside s.mu.
func (s *Server) publishLocked(ev Event) []net.Conn {
	var overflowed []net.Conn
	if ev.Type != "command_failed" && ev.Type != "agent-released" && ev.Type != "agent-attached" {
		s.changedLocked() // created, removed, title, exit
	}
	for ch, conn := range s.subs {
		select {
		case ch <- ev:
		default: // a subscriber that fell behind refetches the list
			if ev.Type == "command_failed" {
				delete(s.subs, ch)
				if conn != nil {
					overflowed = append(overflowed, conn)
				}
				close(ch) // a lost failure must surface as a broken subscription
			}
		}
	}
	return overflowed
}

func (s *Server) subscribe(conn net.Conn) {
	ch := make(chan Event, 256)
	s.mu.Lock()
	s.subs[ch] = conn
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	if err := WriteJSON(conn, Response{OK: true}); err != nil {
		return
	}
	gone := make(chan struct{})
	go func() {
		io.Copy(io.Discard, conn)
		close(gone)
	}()
	for {
		select {
		case <-gone:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if err := WriteJSON(conn, ev); err != nil {
				return
			}
		}
	}
}

type terminal struct {
	server *Server

	mu                  sync.Mutex
	meta                Info
	agentMetaCached     json.RawMessage
	agentRunCached      string
	agentLaunchCached   string
	agentMetaValid      bool
	endedMetaCached     json.RawMessage
	endedAgentRunCached string
	endedMetaValid      bool
	wsName              string
	shellEnv            []string
	shellStart          string
	autoTitle           string
	prevAutoTitle       string
	agentOwnerPID       int
	agentOwnerStart     string
	ownerWatchStop      chan struct{}
	pinned              bool       // renamed by the user; OSC titles no longer apply
	removing            bool       // guarded by server.mu
	cond                *sync.Cond // on mu: awaitViewer state changes
	readerWaiting       bool       // readLoop waits for flow-controlled clients
	readerNotify        chan struct{}
	mayStop             atomic.Bool
	streamEpoch         string
	readopted           bool
	replay              *ring
	outputTimes         outputTimes
	vt                  *vt
	titleSig            string   // the announced title without spinner glyphs
	oscCwd              string   // the shell's latest OSC 7 directory
	blocks              blockLog // command blocks (blocks.go)
	clients             map[*client]struct{}
	viewMu              sync.Mutex // orders focused resize/display through the backend write
	resizeMu            sync.Mutex // lock order: viewMu -> resizeMu -> reattachMu/tr.mu -> t.mu
	extResizeGen        uint64     // guarded by mu; bumped on every applyExternalResize
	resizeStartGen      uint64     // guarded by mu (written under resizeMu); extResizeGen when resize started
	closedClients       bool
	closing             atomic.Bool
	hangingUp           atomic.Bool
	detaching           atomic.Bool

	// Generic agent status signals (docs/api.md v1.21). They are estimates for
	// agents without native hooks; claude/codex keep their precise state.
	outputAt    time.Time
	inputAt     time.Time
	titleAt     time.Time
	notifyAt    time.Time
	bellAt      time.Time
	lastCommand string

	sess         ptySession
	pauseMu      sync.Mutex // lock order: pauseMu -> mu
	outputPaused atomic.Bool
	pauseTimer   *time.Timer // guarded by pauseMu
	pauseGen     uint64      // guarded by pauseMu
	loginShell   bool
	ptmx         *os.File
	cmd          *exec.Cmd
	exited       chan struct{}
	killDone     chan struct{}
	readDone     chan struct{}
	outputDone   bool   // guarded by mu; normal reader EOF, independently of Alive
	outputError  string // mutually exclusive with outputDone: abort or read failure
	killOnce     sync.Once

	// writeMu orders complete messages. Startup confirmation only tries this
	// lock: it must never wait for input while holding the trust observer lock.
	// inputMu makes each nonblocking part atomic with handoff. Poll waits hold
	// neither inputMu nor mu, so handoff can cancel a pending paste.
	writeMu      writeLock
	inputMu      sync.Mutex
	inputHandoff uint64 // guarded by inputMu; changes only at Agent → shell
	userInput    atomic.Bool
	keyboardSeq  uint64        // raw frames accepted, guarded by inputMu
	keyboard     KeyboardState // raw frames drained, guarded by mu
	interruptSeq atomic.Uint64
	interruptMu  sync.Mutex
	interruptCh  chan struct{}
	inq          chan queuedInput // input of attached clients, written by inputLoop
	startupStage int              // 0 none, 1 Down sent, 2 Enter sent
	trust        *trustObserver
	viewer       *viewerLaunch // ephemeral; never restored into an existing CLI
	cwdCache     cwdCache
	cwd          cwdLookup // foreground-directory lookup; zero value = platform defaults
	screenState  terminalScreen
}

// writeLock is a zero-value-usable cap-1 semaphore preserving Lock, TryLock,
// and Unlock while letting context-aware writers cancel on disconnect or exit.
type writeLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *writeLock) init() chan struct{} {
	l.once.Do(func() {
		l.ch = make(chan struct{}, 1)
	})
	return l.ch
}

func (l *writeLock) Lock() {
	l.init() <- struct{}{}
}

func (l *writeLock) TryLock() bool {
	select {
	case l.init() <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l *writeLock) LockContext(ctx context.Context, exited <-chan struct{}) error {
	ch := l.init()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	select {
	case <-exited:
		return errTerminalExited
	default:
	}
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	select {
	case ch <- struct{}{}:
		return nil
	case <-exited:
		return errTerminalExited
	case <-done:
		return ctx.Err()
	}
}

func (l *writeLock) Unlock() {
	<-l.init()
}

type ctxInputSession interface {
	WriteInputContext(ctx context.Context, t *terminal, in queuedInput, check func() error) error
}

var (
	errTerminalExited    = errors.New("terminal has exited")
	errInvalidSize       = errors.New("invalid size")
	errInputAlreadyStart = errors.New("terminal input already started")
	errStartupStage      = errors.New("startup trust stage mismatch")
	errSnapshotStale     = errors.New("startup trust snapshot changed")
	errInputStalled      = errors.New("terminal input stalled")
	errInputInterrupted  = errors.New("terminal input interrupted")
)

// info is the terminal with its current working directory: while the
// terminal's own process (the shell) is in the foreground, the directory it
// last reported with OSC 7; otherwise, or without OSC 7, that of the
// foreground process group's leader (what the shell or the program running
// in it has cd'ed to); else the start directory.
func (t *terminal) info() Info { return t.infoMode(true) }

// infoCached is info for bulk reads (list, manifest): it may reuse a freshly
// verified foreground directory for a short interval instead of probing every
// terminal's process on every scan.
func (t *terminal) infoCached() Info { return t.infoMode(false) }

func (t *terminal) infoMode(fresh bool) Info {
	t.mu.Lock()
	info := t.infoLocked()
	alive := t.meta.Alive
	osc := t.oscCwd
	t.mu.Unlock()
	info.CwdNow = info.CWD
	if alive {
		pgrp := t.foregroundGroup()
		if osc != "" && pgrp == info.PID && isDirectory(osc) {
			info.CwdNow = osc
		} else {
			var dir string
			if fresh {
				dir = t.foregroundCwdFresh(pgrp)
			} else {
				dir = t.foregroundCwd(pgrp)
			}
			if dir != "" {
				info.CwdNow = dir
			}
		}
	}
	return info
}

// cwdLookup overrides, for one terminal, how its foreground process directory
// is read: procCwd itself, whether reading another process's directory costs a
// subprocess (lsof on Darwin), and the cache TTL. The zero value keeps the
// production defaults, so every terminal created by the server is unchanged.
type cwdLookup struct {
	proc   func(pgrp int) string
	costly bool
	ttl    time.Duration
}

// cwdCacheTTL is how long a verified foreground directory is reused by bulk
// reads before probing the process again.
const cwdCacheTTL = 750 * time.Millisecond

func (l cwdLookup) resolve() (func(pgrp int) string, bool, time.Duration) {
	if l.proc == nil {
		if runtime.GOOS == "darwin" {
			return procCwd, true, 5 * time.Second
		}
		return procCwd, false, cwdCacheTTL
	}
	return l.proc, l.costly, l.ttl
}

// cwdCache is a terminal's last foreground-process directory.
type cwdCache struct {
	mu         sync.Mutex
	gen        uint64
	valid      bool
	refreshing bool
	pgrp       int
	start      string
	dir        string
	at         time.Time
}

func cwdStart(pgrp int) string {
	if pgrp <= 0 {
		return ""
	}
	return procid.Start(pgrp)
}

func cwdStartMatches(cached string, pgrp int) bool {
	if cached == "" {
		return true
	}
	current := cwdStart(pgrp)
	return current == "" || current == cached
}

// foregroundCwd is the directory of the foreground group's leader. Where that
// is costly it is looked up at once only when the foreground group changed;
// otherwise the cached directory is returned and, once older than cwdCacheTTL,
// refreshed in the background (a `cd` shows up one refresh later), so neither
// list nor the manifest writer ever waits for a lsof. On platforms where the
// probe is cheap the verified directory is reused for cwdCacheTTL before a
// synchronous refresh, while explicit single-terminal reads use
// foregroundCwdFresh.
func (t *terminal) foregroundCwd(pgrp int) string { return t.lookupForegroundCwd(pgrp, false) }

// foregroundCwdFresh probes the foreground group now and updates the short
// cache for subsequent bulk reads.
func (t *terminal) foregroundCwdFresh(pgrp int) string {
	return t.lookupForegroundCwd(pgrp, true)
}

func (t *terminal) lookupForegroundCwd(pgrp int, fresh bool) string {
	proc, costly, ttl := t.cwd.resolve()
	if !costly && ttl <= 0 {
		return proc(pgrp)
	}
	c := &t.cwdCache
	if !costly {
		now := time.Now()
		c.mu.Lock()
		if !fresh && c.valid && c.pgrp == pgrp && c.dir != "" && now.Sub(c.at) < ttl &&
			(c.start == "" || cwdStartMatches(c.start, pgrp)) {
			dir := c.dir
			c.mu.Unlock()
			return dir
		}
		c.mu.Unlock()
		dir := proc(pgrp)
		start := cwdStart(pgrp)
		c.mu.Lock()
		c.valid, c.pgrp, c.start, c.dir, c.at = true, pgrp, start, dir, time.Now()
		c.mu.Unlock()
		return dir
	}
	if fresh {
		dir := proc(pgrp)
		start := cwdStart(pgrp)
		c.mu.Lock()
		c.gen++
		c.valid, c.pgrp, c.start, c.dir, c.at = true, pgrp, start, dir, time.Now()
		c.mu.Unlock()
		return dir
	}
	c.mu.Lock()
	if c.valid && c.pgrp == pgrp && (c.start == "" || cwdStartMatches(c.start, pgrp)) {
		dir := c.dir
		if time.Since(c.at) >= ttl && !c.refreshing {
			c.refreshing = true
			gen := c.gen
			go func() {
				freshDir := proc(pgrp)
				start := cwdStart(pgrp)
				c.mu.Lock()
				if c.pgrp == pgrp && c.gen == gen {
					c.dir, c.start, c.at = freshDir, start, time.Now()
				}
				c.refreshing = false
				c.mu.Unlock()
			}()
		}
		c.mu.Unlock()
		return dir
	}
	c.mu.Unlock()
	dir := proc(pgrp)
	start := cwdStart(pgrp)
	c.mu.Lock()
	c.gen++
	c.valid, c.pgrp, c.start, c.dir, c.at = true, pgrp, start, dir, time.Now()
	c.mu.Unlock()
	return dir
}

func isDirectory(dir string) bool {
	st, err := os.Stat(dir)
	return err == nil && st.IsDir()
}

func (t *terminal) session() ptySession {
	if t.sess != nil {
		return t.sess
	}
	if t.ptmx != nil {
		return newPipeSession(t.ptmx, t.cmd)
	}
	return nil
}

func (t *terminal) closeSession() error {
	if t.sess != nil {
		return t.sess.Close()
	}
	if t.ptmx != nil {
		return t.ptmx.Close()
	}
	return nil
}

// foregroundGroup is the PTY's foreground process group (tcgetpgrp / TPGID), 0
// when unknown.
func (t *terminal) foregroundGroup() int {
	sess := t.session()
	if sess == nil {
		return 0
	}
	return sess.ForegroundPGRP()
}

// repaint sends a non-destructive same-size SIGWINCH to the foreground process
// group so full-screen TUIs redraw without altering Cols/Rows, vt.sizes, or
// emitting client resize events.
func (t *terminal) repaint() {
	t.mu.Lock()
	alive := t.meta.Alive
	awaiting := t.meta.AwaitingViewer
	trust := t.trust
	t.mu.Unlock()
	if !alive || awaiting || trust.active() {
		return
	}
	if pgrp := t.foregroundGroup(); pgrp > 0 {
		_ = syscall.Kill(-pgrp, syscall.SIGWINCH)
	}
}

// procCwd reads the foreground group leader's working directory. Linux uses
// /proc/<pid>/cwd; Darwin uses a bounded lsof for that already-confirmed
// process, so `cd` is correct even when OSC 7 is unavailable.
func procCwd(pgrp int) string {
	if pgrp <= 0 {
		return ""
	}
	return procid.Cwd(pgrp)
}

func (t *terminal) infoLocked() Info {
	info := t.meta
	info.Clients = len(t.clients)
	info.Pinned = t.pinned
	info.Command = append([]string(nil), t.meta.Command...)
	info.OutputAt, info.InputAt, info.TitleAt = t.outputAt, t.inputAt, t.titleAt
	info.NotifyAt, info.BellAt, info.LastCommand = t.notifyAt, t.bellAt, t.lastCommand
	info.StartupTrustActive = t.trust != nil && !t.trust.done.Load()
	if t.meta.ExitCode != nil {
		code := *t.meta.ExitCode
		info.ExitCode = &code
	}
	return info
}

func (t *terminal) readLoop() {
	defer close(t.readDone)
	sess := t.session()
	if sess == nil {
		t.finishOutput(os.ErrClosed)
		t.releaseScreenEmulator()
		return
	}
	buf := make([]byte, frameMax)
	firstChunk := true
	needWait := true
	for {
		if needWait || t.outputPaused.Load() || t.mayStop.Swap(false) {
			t.waitReaders()
			needWait = false
		}
		n, err := sess.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			isInitialRedraw := firstChunk && chunk[0] == 0x18
			firstChunk = false
			t.mu.Lock()
			now := time.Now()
			t.outputAt = now
			t.replay.Write(chunk)
			t.viewerOutputLocked(chunk)
			t.outputTimes.record(t.replay.End()-int64(n), t.replay.End(), now)
			t.vt.Feed(chunk)
			if t.vt.hasNotify {
				t.notifyAt = now
			}
			if t.vt.hasBell {
				t.bellAt = now
			}
			start := t.replay.Start()
			t.vt.Prune(start)
			cdDone := false
			if t.vt.cwd != "" && t.vt.cwd != t.oscCwd {
				t.oscCwd, cdDone = t.vt.cwd, true
			}
			marks := t.vt.marks
			if isInitialRedraw && t.loginShell && t.vt.cwd != "" && len(marks) == 0 && len(t.blocks.list) == 0 {
				marks = []oscMark{{kind: 'A', off: t.replay.End(), cwd: t.vt.lastCwd}}
			}
			reapOwner := false
			if t.agentOwnerPID > 0 {
				for _, m := range marks {
					if m.kind == 'D' || m.kind == 'A' {
						reapOwner = true
						break
					}
				}
			}
			failures := t.applyMarksAtLocked(marks, now)
			t.blocks.prune(start)
			title, changed := t.vt.title, false
			if t.vt.hasTitle && !t.pinned && title != "" {
				if sig, sigChanged := sameTitleSignature(title, t.titleSig); sigChanged {
					t.titleSig, t.meta.Title, changed = sig, title, true
					t.titleAt = now
					t.queueAtLocked(t.vt.titleEnd, Event{Type: "title", Title: title})
				}
			}
			end := t.replay.End()
			allStopped := false
			if !t.closedClients && !t.hangingUp.Load() {
				hasActiveFlow := false
				hasStoppedFlow := false
				for c := range t.clients {
					if c.gone {
						continue
					}
					if c.flow && !c.stalled {
						if !c.blocked && end-c.pos < int64(ReplaySize/2) {
							hasActiveFlow = true
						} else {
							hasStoppedFlow = true
						}
					}
					if !c.blocked && (!c.coalescing || end-c.pos >= frameMax || len(c.events) > 0 || c.resync || c.awaitBoundary || c.pos < start) {
						c.signalLocked()
					}
				}
				allStopped = hasStoppedFlow && !hasActiveFlow
			} else {
				t.signalAllClientsLocked()
			}
			t.mu.Unlock()
			if reapOwner && t.server != nil {
				go t.server.reapDeadAgentOwner(t)
			}
			needWait = allStopped
			if allStopped {
				t.syncOutputPaused()
			}
			if t.trust != nil {
				t.trust.observe(t, chunk, end)
			}
			for _, ev := range failures {
				t.server.publishFrom(t, ev)
			}
			if changed {
				t.server.publishFrom(t, Event{Type: "title", ID: t.meta.ID, Title: title})
			} else if cdDone && !t.meta.External {
				t.server.changed()
			}
		}
		if err != nil {
			t.finishOutput(err)
			t.releaseScreenEmulator()
			return
		}
	}
}

func (t *terminal) waitLoop() {
	code := 0
	if sess := t.session(); sess != nil {
		code = sess.Wait()
	}
	if t.detaching.Load() {
		close(t.exited)
		return
	}
	// A failed stream can leave us waiting for the original PID to disappear.
	// A new leader at that PID owns a different process group.
	if !t.meta.External && procid.Start(t.meta.PID) == "" {
		t.endGroup()
	}
	// Let the last output reach the buffer before announcing the exit;
	// a background process still holding the PTY may keep it open.
	select {
	case <-t.readDone:
	case <-time.After(200 * time.Millisecond):
	}
	if t.trust != nil {
		t.trust.close()
	}
	t.mu.Lock()
	detachedExternal := t.meta.External && t.closedClients
	if !detachedExternal {
		t.recordExitLocked(code)
	}
	t.mu.Unlock()
	if !detachedExternal {
		t.server.publishFrom(t, Event{Type: "exit", ID: t.meta.ID, Code: &code})
	}
	close(t.exited)
}

// Process exit and output completion are independent: waitLoop's grace period
// may end while flow control or a remaining PTY writer still holds the reader.
// Whichever finishes second queues the final marker, after all accepted bytes.
func (t *terminal) recordExitLocked(code int) {
	t.stopAgentOwnerWatcherLocked()
	t.meta.Alive = false
	t.meta.ExitCode = &code
	t.queueLocked(Event{Type: "exit", Code: &code})
	if t.outputDone {
		t.queueLocked(t.outputEndEventLocked())
	}
	if t.viewer != nil {
		t.cond.Broadcast()
	}
}

func (t *terminal) finishOutput(readErr error) {
	t.mu.Lock()
	if t.outputDone || t.outputError != "" {
		t.mu.Unlock()
		if t.outputPaused.Load() {
			t.syncOutputPaused()
		}
		return
	}
	switch {
	case t.closedClients || t.closing.Load():
		t.outputError = "aborted"
	case errors.Is(readErr, io.EOF), runtime.GOOS == "linux" && errors.Is(readErr, syscall.EIO):
		// Linux PTY masters report slave hangup as EIO. Other read errors,
		// including our own descriptor close, do not prove complete output.
		t.outputDone = true
	default:
		t.outputError = "read-failed"
	}
	if t.outputError != "" {
		t.queueLocked(Event{Type: "output-error", Reason: t.outputError})
	} else if !t.meta.Alive {
		t.queueLocked(t.outputEndEventLocked())
	}
	t.signalAllClientsLocked()
	if t.viewer != nil {
		t.cond.Broadcast()
	}
	t.mu.Unlock()
	t.syncOutputPaused()
}

func (t *terminal) outputEndEventLocked() Event {
	end := t.replay.End()
	return Event{Type: "output-end", End: &end}
}

// endGroup hangs up what the terminal's process left behind in its process
// group once the leader is gone (a job that ignores SIGHUP, a daemon that
// outlived the shell), then kills it after killGrace. It runs right at the
// exit, while the group's members still keep the id from being reused;
// hangup cannot do it later (the id may name another group by then).
func (t *terminal) endGroup() {
	pid := t.meta.PID
	if pid <= 0 {
		return
	}
	leaderStart := t.shellStart
	// A new process may reuse the leader's pid while its old group's signal
	// window is still open; its start token differs and it must not be hit.
	reused := func() bool {
		if leaderStart == "" {
			return false
		}
		current := procid.Start(pid)
		return current != "" && current != leaderStart
	}
	if reused() {
		return
	}
	if syscall.Kill(-pid, 0) != nil {
		return
	}
	syscall.Kill(-pid, syscall.SIGHUP)
	grace := killGrace
	go func() {
		deadline := time.Now().Add(grace)
		for {
			if reused() {
				return
			}
			if syscall.Kill(-pid, 0) != nil {
				return
			}
			if !time.Now().Before(deadline) {
				if !reused() {
					syscall.Kill(-pid, syscall.SIGKILL)
				}
				return
			}
			step := 50 * time.Millisecond
			if rem := time.Until(deadline); rem < step {
				step = rem
			}
			if step > 0 {
				time.Sleep(step)
			}
		}
	}()
}

// hangup sends SIGHUP to the process group, then SIGKILL after killGrace.
func (t *terminal) hangup() {
	t.cancelViewer() // closing must revoke startup before signalling the wrapper
	t.killOnce.Do(func() {
		t.hangingUp.Store(true)
		t.mu.Lock()
		t.signalReaderLocked()
		t.mu.Unlock()
		t.syncOutputPaused()
		pid := t.meta.PID
		select {
		case <-t.exited:
			if sess := t.session(); sess != nil {
				<-sess.Hangup(0, t.exited, nil)
			}
			close(t.killDone)
			return
		default:
		}
		foregroundDone := t.hangupForeground()
		sess := t.session()
		if sess == nil {
			close(t.killDone)
			return
		}
		sessDone := sess.Hangup(pid, t.exited, foregroundDone)
		go func() {
			<-sessDone
			close(t.killDone)
		}()
	})
}

// An interactive shell gives the foreground job its own process group.
// Capture its members before hanging up the shell: afterwards they may be
// reparented. The shell exiting must not cancel this group's kill grace.
func (t *terminal) hangupForeground() <-chan struct{} {
	done := make(chan struct{})
	pgid := t.foregroundGroup()
	var members []procid.Info
	if pgid > 0 && pgid != t.meta.PID {
		for _, pid := range procid.Tree(t.meta.PID) {
			if p, ok := procid.StatMeta(pid); ok && !p.Zombie && p.PGID == pgid {
				members = append(members, p)
			}
		}
	}
	if len(members) == 0 {
		close(done)
		return done
	}
	syscall.Kill(-pgid, syscall.SIGHUP)
	go func() {
		defer close(done)
		deadline := time.Now().Add(killGrace)
		for {
			alive := false
			for _, p := range members {
				if current, ok := procid.StatMeta(p.PID); ok && !current.Zombie && current.Start == p.Start && current.PGID == pgid {
					alive = true
					break
				}
			}
			if !alive {
				return
			}
			if time.Now().After(deadline) {
				syscall.Kill(-pgid, syscall.SIGKILL)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return done
}

// close releases the PTY and disconnects the attached clients once they
// have what is left to send (the exit), or after closeGrace.
func (t *terminal) close() {
	// Mark closing and close the underlying session first so any in-flight
	// blocking RPC or reconnect cancels immediately without waiting for t.mu,
	// while finishOutput still classifies the forced close as "aborted".
	t.closing.Store(true)
	_ = t.closeSession()
	t.mu.Lock()
	t.stopAgentOwnerWatcherLocked()
	t.closedClients = true
	for c := range t.clients {
		time.AfterFunc(closeGrace, func() {
			t.mu.Lock()
			t.dropLocked(c)
			t.mu.Unlock()
		})
	}
	t.signalAllClientsLocked()
	t.signalReaderLocked()
	if t.viewer != nil {
		t.cond.Broadcast()
	}
	t.mu.Unlock()
	t.syncOutputPaused()
	t.resetScreen()
}

// closeGrace bounds how long a removed terminal's clients keep the stream.
const closeGrace = time.Second

func (t *terminal) detach(c *client) {
	t.mu.Lock()
	t.dropLocked(c)
	delete(t.clients, c)
	t.signalReaderLocked()
	needPauseSync := c.flow || t.outputPaused.Load()
	t.mu.Unlock()
	if needPauseSync {
		t.syncOutputPaused()
	}
}

// inputQueueLen bounds the frames of attached clients waiting for the PTY.
const inputQueueLen = 256

type queuedInput struct {
	data     []byte
	user     bool
	delivery bool
	handoff  uint64
	intSeq   uint64
}

// inputWatched runs an input or input-agent RPC while watching its connection,
// so a client that disconnects (e.g. RPC deadline expiry) cancels any stalled
// multi-chunk Agent write instead of holding writeMu indefinitely.
func (s *Server) inputWatched(conn net.Conn, req Request) (resp Response, next []byte, gone bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type peek struct {
		b   []byte
		err error
	}
	watched := make(chan peek, 1)
	go func() {
		var b [1]byte
		n, err := conn.Read(b[:])
		if n == 0 && err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			cancel()
		}
		watched <- peek{b[:n], err}
	}()
	resp = s.inputRequest(ctx, req)
	conn.SetReadDeadline(time.Now())
	p := <-watched
	conn.SetReadDeadline(time.Time{})
	if len(p.b) > 0 {
		return resp, p.b, false
	}
	return resp, nil, p.err != nil && !errors.Is(p.err, os.ErrDeadlineExceeded)
}

func (s *Server) inputRequest(ctx context.Context, req Request) Response {
	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	user := req.User == nil || *req.User
	var inputErr error
	switch req.Op {
	case "input":
		if req.Delivery || req.Keyboard.ID != "" {
			in := queuedInput{data: req.Data, user: user, delivery: req.Delivery || user}
			inputErr = t.writeInputContext(ctx, in, func() error {
				return t.checkKeyboardLocked(req.Keyboard)
			})
		} else if user {
			inputErr = t.inputContext(ctx, req.Data)
		} else {
			inputErr = t.inputAutoContext(ctx, req.Data)
		}
	case "input-agent":
		inputErr = t.inputAgentRequest(ctx, req, user)
	default:
		return errResponse(fmt.Errorf("unknown op %q", req.Op))
	}
	if inputErr != nil {
		return errResponse(inputErr)
	}
	return Response{OK: true}
}

func isInterruptInput(data []byte) bool {
	return len(data) == 1 && (data[0] == 0x03 || data[0] == 0x1c || data[0] == 0x1b)
}

func (t *terminal) interruptSignal() (uint64, <-chan struct{}) {
	t.interruptMu.Lock()
	if t.interruptCh == nil {
		t.interruptCh = make(chan struct{})
	}
	seq := t.interruptSeq.Load()
	ch := t.interruptCh
	t.interruptMu.Unlock()
	return seq, ch
}

func (t *terminal) signalInterrupt() {
	t.interruptMu.Lock()
	t.interruptSeq.Add(1)
	if t.interruptCh != nil {
		close(t.interruptCh)
		t.interruptCh = make(chan struct{})
	}
	t.interruptMu.Unlock()
}

// enqueueInput hands a client's input frame to inputLoop and returns at once,
// so a write the program is slow to accept (a big paste into something that
// echoes it) never keeps readClient from reading that client's acks and
// resizes. Order is kept: one queue, one writer. The frame counts as user input
// from here on, as the startup confirmation must not follow a key already
// accepted.
func (t *terminal) enqueueInput(data []byte, user bool) {
	in := queuedInput{data: data, user: user}
	t.acceptInput(&in, true)
	if isInterruptInput(data) {
		t.signalInterrupt()
	}
	in.intSeq = t.interruptSeq.Load()
	select {
	case t.inq <- in:
	case <-t.exited:
	}
}

func (t *terminal) inputLoop() {
	for {
		select {
		case in := <-t.inq:
			t.writeInputAtContext(context.Background(), in, nil)
		case <-t.exited:
			return
		}
	}
}

func (t *terminal) input(data []byte) error {
	return t.inputContext(context.Background(), data)
}

func (t *terminal) inputContext(ctx context.Context, data []byte) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if isInterruptInput(data) {
		t.signalInterrupt()
	}
	return t.writeInputContext(ctx, queuedInput{data: data, user: true}, nil)
}

// inputAuto is terminal-generated input (DA/DSR/color replies from the real
// xterm viewer). It reaches the CLI but does not count as a user/model
// interaction and never cancels the startup trust protocol.
func (t *terminal) inputAuto(data []byte) error {
	return t.inputAutoContext(context.Background(), data)
}

func (t *terminal) inputAutoContext(ctx context.Context, data []byte) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if isInterruptInput(data) {
		t.signalInterrupt()
	}
	return t.writeInputContext(ctx, queuedInput{data: data}, nil)
}

// inputAgent binds every partial write to the captured launch. PID/start
// alone is insufficient: exec'ing the shell retains both.
func (t *terminal) inputAgent(run, launch string, data []byte, user bool) error {
	return t.inputAgentContext(context.Background(), run, launch, data, user)
}

func (t *terminal) inputAgentContext(ctx context.Context, run, launch string, data []byte, user bool) error {
	return t.inputAgentRequest(ctx, Request{Run: run, Launch: launch, Data: data}, user)
}

// Both backends run check under writeMu, inputMu and mu. A key already
// accepted into an attached client's queue must also win against Enter.
func (t *terminal) checkKeyboardLocked(keys KeyboardState) error {
	if keys.ID != "" && (keys != t.keyboard || keys.Seq != t.keyboardSeq) {
		return ErrKeyboardChanged
	}
	return nil
}

func (t *terminal) inputAgentRequest(ctx context.Context, req Request, user bool) error {
	run, launch, data := req.Run, req.Launch, req.Data
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	checkLaunch := func() error {
		var current struct {
			Run    string `json:"run"`
			Launch string `json:"launch"`
		}
		if run == "" || launch == "" || json.Unmarshal(t.meta.Agent, &current) != nil || current.Run != run || current.Launch != launch {
			return errTerminalIdentityChanged
		}
		return nil
	}
	if isInterruptInput(data) {
		t.mu.Lock()
		valid := checkLaunch() == nil
		t.mu.Unlock()
		if valid {
			t.signalInterrupt()
		}
	}
	return t.writeInputContext(ctx, queuedInput{data: data, user: user, delivery: true}, func() error {
		if err := checkLaunch(); err != nil {
			return err
		}
		return t.checkKeyboardLocked(req.Keyboard)
	})
}

func (t *terminal) writeInput(data []byte, user bool, check func() error) error {
	return t.writeInputContext(context.Background(), queuedInput{data: data, user: user}, check)
}

func (in queuedInput) keyboardInput() bool {
	return in.user && !in.delivery && len(in.data) > 0
}

func (t *terminal) acceptInput(in *queuedInput, attached bool) {
	t.inputMu.Lock()
	in.handoff = t.inputHandoff
	if attached && in.user {
		t.userInput.Store(true)
	}
	if in.keyboardInput() {
		t.keyboardSeq++
	}
	t.inputMu.Unlock()
}

func (t *terminal) writeInputContext(ctx context.Context, in queuedInput, check func() error) error {
	t.acceptInput(&in, false)
	in.intSeq = t.interruptSeq.Load()
	return t.writeInputAtContext(ctx, in, check)
}

func (t *terminal) writeInputAtContext(ctx context.Context, in queuedInput, check func() error) error {
	if in.keyboardInput() {
		// One frame, even across retries and partial writes. A failed write
		// may already have delivered a prefix.
		defer func() {
			t.mu.Lock()
			t.keyboard.Seq++
			t.mu.Unlock()
		}()
	}
	sess := t.session()
	if sess == nil {
		return errTerminalExited
	}
	if cs, ok := sess.(ctxInputSession); ok {
		return cs.WriteInputContext(ctx, t, in, check)
	}
	return sess.WriteInput(t, in.data, in.user, in.handoff, check)
}

// startupInput is the daemon-side atomic staged confirmation. Its snapshot
// and write share inputMu with ordinary input and the Agent → shell handoff.
func (t *terminal) startupInput(stage int, data []byte, path, run string, outputEnd int64, cols, rows int) error {
	sess := t.session()
	if sess == nil {
		return os.ErrClosed
	}
	return sess.WriteStartup(t, stage, data, path, run, outputEnd, cols, rows)
}

func (t *terminal) markResizeSend() {
	t.mu.Lock()
	t.resizeStartGen = t.extResizeGen
	t.mu.Unlock()
}

func (t *terminal) resize(cols, rows int) error {
	if cols < 2 || cols > 1000 || rows < 1 || rows > 1000 {
		return errInvalidSize
	}
	t.resizeMu.Lock()
	defer t.resizeMu.Unlock()
	t.mu.Lock()
	if !t.meta.Alive {
		t.mu.Unlock()
		return nil
	}
	if t.meta.Cols == cols && t.meta.Rows == rows {
		t.mu.Unlock()
		return nil
	}
	t.resizeStartGen = t.extResizeGen
	sess := t.session()
	t.mu.Unlock()
	if sess == nil {
		return os.ErrClosed
	}
	if err := sess.Resize(cols, rows); err != nil {
		return err
	}
	tr := t.trust
	var trustSlot *screenEmuSlot
	if tr != nil {
		tr.mu.Lock()
		defer func() {
			tr.mu.Unlock()
			releaseScreenEmulatorSlot(trustSlot)
		}()
	}
	t.mu.Lock()
	if !t.meta.Alive || t.extResizeGen != t.resizeStartGen || (t.meta.Cols == cols && t.meta.Rows == rows) {
		t.mu.Unlock()
		return nil
	}
	t.meta.Cols, t.meta.Rows = cols, rows
	t.vt.Resize(cols, rows)
	t.queueLocked(Event{Type: "resize", Cols: cols, Rows: rows})
	t.mu.Unlock()
	if tr != nil {
		// Do not feed or evaluate the old screen at the new boundary; wait for
		// real output after the resize.
		trustSlot = tr.resizeLocked(cols, rows)
	}
	return nil
}

func (t *terminal) applyExternalResize(cols, rows int) {
	if cols < 2 || cols > 1000 || rows < 1 || rows > 1000 {
		return
	}
	tr := t.trust
	var trustSlot *screenEmuSlot
	if tr != nil {
		tr.mu.Lock()
		defer func() {
			tr.mu.Unlock()
			releaseScreenEmulatorSlot(trustSlot)
		}()
	}
	t.mu.Lock()
	t.extResizeGen++
	if !t.meta.Alive || (t.meta.Cols == cols && t.meta.Rows == rows) {
		t.mu.Unlock()
		return
	}
	t.meta.Cols, t.meta.Rows = cols, rows
	t.vt.Resize(cols, rows)
	t.queueLocked(Event{Type: "resize", Cols: cols, Rows: rows})
	t.mu.Unlock()
	if tr != nil {
		trustSlot = tr.resizeLocked(cols, rows)
	}
}
