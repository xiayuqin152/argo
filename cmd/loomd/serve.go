package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom"
	"loom/internal/agent/providers"
	"loom/internal/auth"
	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/diag"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/peercred"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/supervise"
	"loom/internal/userscope"
	"loom/internal/workspace"
)

const defaultPort = 3430

var argoUpdateCapOnce sync.Once

type serveOptions struct {
	port      int
	daemon    bool
	tokenFile string
	// local runs the loopback HTTP API without the TLS gateway, pairing or
	// Tailcat. It is an explicit mode; the remote default is
	// unchanged.
	local bool
	// link is the symlink the supervisor rolls back to, as it passed it: the
	// loomd link from a supervisor of 1.0.9 (legacySupervised), the argo link
	// from a new one, empty when serve runs without a supervisor.
	link string
}

// Resolve the state home once, before choosing the token and starting any
// children. Restarts and deferred cleanup must stay with the PID lock even
// if an XDG or HOME symlink is retargeted.
func pinStateHome() error {
	dir, err := paths.State("")
	if err != nil {
		return err
	}
	base := filepath.Dir(dir)
	real, err := filepath.EvalSymlinks(base)
	if err != nil || real == base {
		return err
	}
	return os.Setenv("XDG_STATE_HOME", real)
}

func parseServeArgs(args []string) (serveOptions, error) {
	o, err := parseServeFlags("argo serve", args, os.Stdout)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return serveOptions{}, err
		}
		return serveOptions{}, usageError(fmt.Errorf("usage: argo serve [--port N] [--daemon] [--local] [--token-file FILE] [--link PATH]: %w", err))
	}
	if o.port < 1 || o.port > 65535 {
		return o, usageError(fmt.Errorf("invalid port %d", o.port))
	}
	return o, nil
}

func resolveServeOptions(o serveOptions) (serveOptions, error) {
	if err := pinStateHome(); err != nil {
		return o, err
	}
	if o.tokenFile == "" {
		path, err := defaultTokenPath()
		if err != nil {
			return o, err
		}
		o.tokenFile = path
	}
	abs, err := filepath.Abs(o.tokenFile)
	if err != nil {
		return o, err
	}
	o.tokenFile = abs
	if o.link != "" {
		// The supervisor starts in HOME. Keep the install link relative
		// to the caller, just as install and update do.
		o.link, err = install.AbsPath(o.link)
		if err != nil {
			return o, err
		}
	}
	return o, nil
}

func parseServe(args []string) (serveOptions, error) {
	o, err := parseServeArgs(args)
	if err != nil {
		return o, err
	}
	return resolveServeOptions(o)
}

var (
	daemonLeaveTermScope     = userscope.LeaveTerminalScope
	daemonParentPID          = os.Getppid
	hasAgentOrTaskInAncestry = providers.HasAgentOrTaskInAncestry
)

// ignoreInheritedTermScopeIfVerifiedSupervisor permits an already-running
// pre-upgrade `_supervise` sitting inside an inherited argo-term-*/loom-term-*
// scope to restart `argo serve` after kernel verification of supervisor.pid's
// exclusive flock, UID, start ticks, `_supervise` argv, and clean ancestry.
func ignoreInheritedTermScopeIfVerifiedSupervisor() bool {
	sup := peekSupervisedBy()
	if sup.pid <= 1 || sup.pid != daemonParentPID() {
		return false
	}
	sdir, err := superviseDir()
	if err != nil {
		return false
	}
	runningPID, err := supervise.RunningPID(sdir)
	if err != nil || runningPID != sup.pid {
		return false
	}
	if _, err := verifySupervisorPID(sup.pid, sdir); err != nil {
		return false
	}
	if hasAgentOrTaskInAncestry(os.Getpid()) {
		return false
	}
	providers.IgnoreInheritedTermScope()
	return true
}

// ignoreInheritedTermScopeIfVerifiedServeParent permits an already-running
// pre-upgrade `argo serve` sitting inside an inherited argo-term-*/loom-term-*
// scope to launch on-demand `argo ptyd` or `argo _restart-stack` after kernel
// verification of loomd.pid's exclusive flock, `argo serve` identity, and clean
// ancestry.
func isVerifiedServeParent() bool {
	ppid := daemonParentPID()
	if ppid <= 1 {
		return false
	}
	live, err := lockedServe()
	if err != nil || live.pid != ppid {
		return false
	}
	return !hasAgentOrTaskInAncestry(os.Getpid())
}

func ignoreInheritedTermScopeIfVerifiedServeParent() bool {
	if !isVerifiedServeParent() {
		return false
	}
	providers.IgnoreInheritedTermScope()
	return true
}

// isVerifiedLocalDaemonPeer verifies that peer is this state directory's exact
// flock-verified `argo serve` (or, when allowSupervisor is true, `argo _supervise`)
// incarnation with clean non-Agent/non-task ancestry, without whitelisting its
// outer terminal scope unit for any other process in that scope.
func isVerifiedLocalDaemonPeer(peer peercred.Process, allowSupervisor bool) bool {
	if peer.PID <= 1 || peer.Start == "" || !peer.Alive() || hasAgentOrTaskInAncestry(peer.PID) {
		return false
	}
	if live, err := lockedServe(); err == nil && live.pid == peer.PID && live.start == peer.Start {
		return peer.Alive()
	}
	if allowSupervisor {
		if sdir, err := superviseDir(); err == nil {
			if supPID, rerr := supervise.RunningPID(sdir); rerr == nil && supPID == peer.PID {
				if supStart, verr := verifySupervisorPID(supPID, sdir); verr == nil && supStart == peer.Start {
					return peer.Alive()
				}
			}
		}
	}
	return false
}

func serveCommand(args []string) error {
	o, err := parseServeArgs(args)
	if err != nil {
		return err
	}
	if !o.daemon {
		ignoreInheritedTermScopeIfVerifiedSupervisor()
	}
	if err := requireOperatorCLIWithTargets("argo serve", false, "启动本地 Argo 服务属于高权限运维操作，仅允许用户交互终端直接执行", o.tokenFile); err != nil {
		return err
	}
	return runServeOptions(o)
}

func runServeArgs(args []string) error {
	o, err := parseServeArgs(args)
	if err != nil {
		return err
	}
	return runServeOptions(o)
}

func runServeOptions(o serveOptions) error {
	o, err := resolveServeOptions(o)
	if err != nil {
		return err
	}
	// Serve outlives its launcher. Prepare only when actually starting it.
	hostenv.Scrub()
	hostenv.ScrubDaemonHC()
	hostenv.EnsureToolPath()
	// Clear inherited outer caller claims once requireOperatorCLIWithTargets
	// has passed so serve, restarted children, and spawned extensions never
	// carry stale terminal/run/task/workspace claims after leaving the launcher.
	for _, key := range supervise.CallerEnv {
		_ = os.Unsetenv(key)
	}
	supervisor := supervisedBy()
	token, err := auth.LoadToken(o.tokenFile)
	if err != nil {
		return err
	}
	if o.daemon {
		return startDaemon(o, token)
	}
	err = serve(o, token, supervisor)
	if errors.Is(err, errRestartServe) {
		// The supervised update has already persisted its handover record.
		os.Exit(supervise.ExitUpgrade)
	}
	return err
}

// pidFile is held (flock) by the running serve for its whole life and names
// its pid, port and kernel start token.
func pidFile() (string, error) { return identityPath("loomd.pid") }

// Identity reads do not create state. Writers create and check the private
// directory on the same descriptor they use to open the file.
func identityPath(name string) (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func lockLaunch() (*os.File, error) {
	// Stop may wait here while a launcher still owns the original root.
	if err := pinStateHome(); err != nil {
		return nil, err
	}
	path, err := identityPath("loomd.launch.lock")
	if err != nil {
		return nil, err
	}
	return paths.LockFile(path, syscall.LOCK_EX)
}

func lockServePID(how int) (*os.File, error) {
	path, err := pidFile()
	if err != nil {
		return nil, err
	}
	f, err := paths.LockFile(path, how|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		pid, p, _, err := readServeRecord()
		if err != nil {
			return nil, err
		}
		if pid == 0 {
			return nil, errors.New("argo serve 状态正在变更，请稍后重试")
		}
		return nil, fmt.Errorf("argo serve 已在运行（pid %d，端口 %d）", pid, p)
	}
	return f, err
}

// lockPID publishes this serve's identity while holding the pid lock.
func lockPID(port int) (*os.File, error) {
	f, err := lockServePID(syscall.LOCK_EX)
	if err != nil {
		return nil, err
	}
	// The executable can contain spaces. Keep it separate and publish
	// the PID only after its executable record is ready.
	pid := os.Getpid()
	start, exe := procid.Start(pid), procid.Executable(pid)
	if start == "" || exe == "" {
		f.Close()
		return nil, errors.New("无法读取 serve 进程身份")
	}
	if err = f.Truncate(0); err == nil {
		err = paths.WriteIdentity(filepath.Join(filepath.Dir(f.Name()), "loomd.exec"), []byte(exe+"\n"))
	}
	if err == nil {
		_, err = fmt.Fprintln(f, pid, port, start)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readServeRecord() (int, int, string, error) {
	path, err := pidFile()
	if err != nil {
		return 0, 0, "", err
	}
	fields, err := paths.LockedFields(path)
	if err != nil || fields == nil {
		return 0, 0, "", err
	}
	if len(fields) == 3 {
		pid, pErr := strconv.Atoi(fields[0])
		port, portErr := strconv.Atoi(fields[1])
		if pErr == nil && portErr == nil && pid > 0 && port > 0 && port <= 65535 {
			return pid, port, fields[2], nil
		}
	}
	return 0, 0, "", errors.New("serve 身份记录不完整，无法核验 argo serve 与看护进程的身份")
}

// serveRunning includes a serve still publishing its PID.
func serveRunning() (bool, error) {
	path, err := pidFile()
	if err != nil {
		return false, err
	}
	f, err := paths.OpenLocked(path)
	if err != nil || f == nil {
		return false, err
	}
	return true, f.Close()
}

func ptydClient(exe string) (*ptyd.Client, error) {
	socket, err := ptyd.SocketPath()
	if err != nil {
		return nil, err
	}
	logPath, err := paths.State("ptyd.log")
	if err != nil {
		return nil, err
	}
	return &ptyd.Client{Socket: socket, Spawn: func() error { return ptyd.SpawnDaemon(exe, logPath) }}, nil
}

func serve(o serveOptions, token string, parent supervisorInfo) error {
	// Ignore the daemon's own inherited outer terminal scope (matching
	// control_gate.go's inheritedDaemonScope) once operator auth has passed.
	providers.IgnoreInheritedTermScope()
	supervisor := parent.pid
	if supervisor != 0 {
		// Started by the supervisor with loomd.log as stdout/stderr: keep
		// writing it with rotation, panics included.
		logPath, err := paths.State("loomd.log")
		if err != nil {
			return err
		}
		if w, err := logrotate.TakeOverIfStderr(logPath, loomdLog); err != nil {
			return err
		} else if w != nil {
			defer w.Close()
		}
	}
	lock, err := lockPID(o.port)
	if err != nil {
		return err
	}
	defer lock.Close()
	// Hold the requested API port before any feature chooses a temporary
	// loopback port (notably telemetry), and release it on every startup error.
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(o.port)))
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("端口 %d 已被占用；用 --port 换一个端口", o.port)
		}
		return err
	}
	defer ln.Close()
	stopDiag, err := diag.Start(diag.ServeSocket)
	if err != nil {
		return err
	}
	defer stopDiag()
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	if !o.local {
		// Before callExe below: the argo names follow the link of the
		// supervisor, and callExe may call back through them.
		settleLinks(exe, o.link)
	}
	pty, err := ptydClient(exe)
	if err != nil {
		return err
	}
	cancelPTY := pty.PrepareObserve()
	defer cancelPTY()
	store, err := workspace.Open()
	if err != nil {
		return err
	}
	web, err := fs.Sub(loom.Web, "web")
	if err != nil {
		return err
	}
	sdir, err := superviseDir()
	if err != nil {
		return err
	}
	if o.local {
		// Advertise the mode so a client can require it before treating a
		// loopback listener as Argo's local daemon.
		server.AddCapabilities(func() []string { return []string{"serve.local"} })
	}
	if runtime.GOOS == "linux" {
		argoUpdateCapOnce.Do(func() {
			server.AddCapabilities(func() []string { return []string{"runtime.argo-update"} })
		})
	}
	// ptyd and the supervisor must run this exact version; everything the
	// daemon starts or records for a later restart calls back through the
	// install link, which survives pruning.
	callExe := install.StablePath(exe)
	if o.link != "" && !legacySupervised(o.link) && sameFile(o.link, exe) {
		// A private install can share the default store with a different
		// ~/.local/bin/argo. Its callbacks belong to its own stable link.
		callExe = o.link
	}
	// Only the process holding the PID lock and the listener owns the
	// opener. Extensions can start in newFeatures and inherit BROWSER.
	if err := setBrowser(callExe); err != nil {
		fmt.Fprintln(os.Stderr, "argo: BROWSER 未设置：", err)
	}
	feats, err := newFeatures(store, token, callExe, supervise.NewService(sdir, supervisor))
	if err != nil {
		return err
	}
	defer feats.close()
	upgraded := make(chan struct{}, 1)
	feats.argoUpdate = newArgoUpdateHandler(parent, sdir, &feats.updating, upgraded)
	// UD-03: 设置 › 关于 lists the components that still run an older build.
	if feats.drift, err = feats.newDrift(stackArgs{supervisor: supervisor, sdir: sdir, serveOptions: o}); err != nil {
		return err
	}
	newServer := server.New
	if o.local {
		newServer = server.NewLocal
	}
	s, err := newServer(token, store, pty, web, callExe, feats.registrars()...)
	if err != nil {
		return err
	}
	defer func() {
		if err := s.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "argo: closing: %v\n", err)
		}
	}()
	// Browser sessions outlive this process: the Mac shell keeps its page
	// and cookie across a same-version restart.
	if s.BrowserSessions, err = auth.OpenSessions(auth.SessionsFile(o.tokenFile), token); err != nil {
		return err
	}
	s.Components = func() any { return feats.drift.Cached() }
	if err := feats.start(s); err != nil {
		return err
	}
	driftCtx, stopDrift := context.WithCancel(context.Background())
	defer stopDrift()
	go feats.drift.Run(driftCtx, 10*time.Second)
	address := ln.Addr().String()
	feats.apiAddress.Store(&address)
	if !o.local {
		// The TLS gateway and Tailcat are a remote-mode feature. Local mode
		// must not open 0.0.0.0:6779 or start the relay at all.
		gw, err := feats.startGateway(o.port, token)
		if err != nil {
			return err
		}
		defer gw.Close()
	}
	if runtime.GOOS == "linux" && supervisor != 0 {
		feats.control.Handle(updateMethod, updateHandler(parent, &feats.updating, upgraded))
	}
	// Publish the control socket after the mode's handlers are registered, so
	// a pairing call cannot reach a remote daemon before its gateway is ready.
	path, err := control.SocketPath()
	if err != nil {
		return err
	}
	if err := feats.control.Listen(path); err != nil {
		return err
	}
	if o.local {
		if err := publishLocalStatus(o.port, address, supervisor); err != nil {
			return err
		}
		defer func(start string) {
			if err := removeOwnedLocalStatus(os.Getpid(), start); err != nil {
				fmt.Fprintf(os.Stderr, "argo: 清理本地状态失败：%v\n", err)
			}
		}(procid.Start(os.Getpid()))
	}
	s.WarmSessions()
	s.StartDependencies()
	// D68 rolling backups of the user state, one per hour when it changed.
	stopBackups := make(chan struct{})
	defer close(stopBackups)
	go hourlySnapshots(stopBackups)
	if !o.local && !legacySupervised(o.link) {
		if def, err := install.DefaultLayout(); err == nil && (o.link == "" || install.SameLink(o.link, def.Link)) {
			go sweepLegacy(stopBackups)
		}
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	return runHTTPServer(srv, ln, supervise.ServeDrainGrace, feats.ext.WaitReady, func() {
		fmt.Printf("%s argo %s pid %d on http://127.0.0.1:%d (token in %s)\n", time.Now().Format(time.RFC3339), server.Version, os.Getpid(), o.port, o.tokenFile)
	}, signals, upgraded)
}

func setBrowser(callExe string) error {
	dir, err := paths.StateDir()
	if err != nil {
		return err
	}
	path, err := hostenv.WriteBrowser(filepath.Join(dir, "bin"), callExe)
	if err != nil {
		return err
	}
	return os.Setenv("BROWSER", path)
}

var errRestartServe = errors.New("hand over to supervisor")

// runHTTPServer serves ln until signals or upgraded fires (or Serve fails),
// always stopping the signal watcher and waiting for srv.Shutdown + srv.Close
// before returning so callers never tear down backing services while HTTP
// handlers are still in flight.
func runHTTPServer(
	srv *http.Server,
	ln net.Listener,
	grace time.Duration,
	waitReady func(context.Context) error,
	onReady func(),
	signals <-chan os.Signal,
	upgraded <-chan struct{},
) error {
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	var shutdownErr error
	stopWatch := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-signals:
		case <-upgraded:
			shutdownErr = errRestartServe
		case <-stopWatch:
		}
		cancelWait()
		ctx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		srv.Shutdown(ctx)
		srv.Close() // WebSockets do not end on their own
	}()
	var serveErr error
	if err := waitReady(waitCtx); err == nil && waitCtx.Err() == nil {
		if onReady != nil {
			onReady()
		}
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	close(stopWatch)
	<-shutdownDone
	if serveErr != nil {
		return serveErr
	}
	return shutdownErr
}

func startupPollInterval(elapsed time.Duration) time.Duration {
	switch {
	case elapsed < 500*time.Millisecond:
		return 15 * time.Millisecond
	case elapsed < 1500*time.Millisecond:
		return 30 * time.Millisecond
	default:
		return 100 * time.Millisecond
	}
}

// probe reports whether a loomd with this token answers on the port.
func probe(port int, token string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return probeContext(ctx, port, token)
}

var probeHTTPClient = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

func probeContext(ctx context.Context, port int, token string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/health", port), nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := probeHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// A listener on the requested port may belong to a different installation.
func probeServe(port int, token string) int {
	live, err := lockedServe()
	if err == nil && live.pid != 0 && !live.local && live.port == port && probe(port, token) {
		return live.pid
	}
	return 0
}

// startDaemon starts serve's supervisor detached (setsid, output to
// loomd.log) and waits until serve answers, so `ssh host loomd serve
// --daemon` returns promptly and the daemon outlives the SSH session. The
// supervisor restarts serve when it crashes and rolls a failed upgrade back
// (docs/api.md v1.22 #9).
func startDaemon(o serveOptions, token string) error {
	if o.local {
		return startLocalDaemon(o, token)
	}
	if probeServe(o.port, token) > 0 {
		return nil
	}
	lf, err := lockLaunch()
	if err != nil {
		return err
	}
	defer lf.Close()
	if probeServe(o.port, token) > 0 {
		return nil // another launcher won the race
	}
	if _, err := prepareLocalStart(o.port, nil); err != nil {
		return err
	}
	return spawnSupervisor(o, token)
}

// Both modes keep the launch lock through the first verified health check.
func spawnSupervisor(o serveOptions, token string) error {
	exe, err := paths.Executable()
	if err != nil {
		return err
	}
	logPath, err := paths.State("loomd.log")
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devnull.Close()
	name := "argo serve"
	if o.local {
		name = "本地 Argo"
	}
	cmd := exec.Command(exe, append([]string{"_supervise"}, o.serveFlags()...)...)
	cmd.Env = stripDaemonCallerEnv(os.Environ())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logFile, logFile
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	daemonLeaveTermScope(cmd, "supervise")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// The supervisor gives serve's first start 15 s and then exits with
	// the reason.
	started := time.Now()
	deadline := started.Add(20 * time.Second)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("%s 启动失败（%v）：%s", name, err, logTail(logPath))
		case <-timer.C:
		}
		select {
		case err := <-exited:
			return fmt.Errorf("%s 启动失败（%v）：%s", name, err, logTail(logPath))
		default:
		}
		if o.local {
			if s, err := readLocalStatus(); err == nil {
				if verr := verifyLocalForStart(s, o.port); verr == nil {
					if probe(o.port, token) {
						fmt.Printf("argo serve 已在后台运行（本地模式，pid %d，端口 %d，看护进程 pid %d）\n", s.PID, s.Port, s.Supervisor)
						return nil
					}
				} else if !goneForLocalStart(verr) {
					return fmt.Errorf("本地 Argo 已启动但状态身份无法验证：%w", verr)
				}
			}
		} else if pid := probeServe(o.port, token); pid > 0 {
			fmt.Printf("argo serve 已在后台运行（pid %d，端口 %d，看护进程 pid %d）\n", pid, o.port, cmd.Process.Pid)
			return nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		wait := startupPollInterval(time.Since(started))
		if wait > rem {
			wait = rem
		}
		timer.Reset(wait)
	}
	if o.local {
		return fmt.Errorf("本地 Argo（看护进程 pid %d）20 秒内没有通过验证；查看 argo logs", cmd.Process.Pid)
	}
	return fmt.Errorf("argo serve（看护进程 pid %d）20 秒内没有响应；查看 argo logs", cmd.Process.Pid)
}

func logTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return path
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], " | ")
}

// isServe reports whether the kernel executable is a loomd and its argv parses
// as `serve` with the real FlagSet. The argv[0] text is never evidence: a
// non-loomd process can forge it.
func isServe(pid int) bool {
	if !isLoomdExecutable(pid) {
		return false
	}
	rec, err := parseRecordedLoomdArgs(procid.Args(pid))
	return err == nil && rec.role == "serve"
}

// isLoomdExecutable checks the kernel's executable path, not argv[0].
func isLoomdExecutable(pid int) bool {
	exec := procid.Executable(pid)
	return exec != "" && binname.IsPath(exec)
}

// isLoomdSubcommand covers simple loomd subcommands such as ptyd whose argv
// has no flag surface to parse.
func isLoomdSubcommand(pid int, sub string) bool {
	if !isLoomdExecutable(pid) {
		return false
	}
	args := procid.Args(pid)
	return len(args) > 1 && args[1] == sub
}

// Only supervisors predating both files qualify for the legacy path.
func verifySupervisorPID(pid int, sdir string) (string, error) {
	start, startErr := supervise.Start(sdir)
	if startErr != nil && !errors.Is(startErr, os.ErrNotExist) {
		return "", startErr
	}
	exe, execErr := supervise.Exec(sdir)
	if startErr != nil && errors.Is(execErr, os.ErrNotExist) {
		return "", errSupervisorUnrecorded
	}
	if execErr != nil {
		return "", execErr
	}
	if startErr != nil {
		return "", startErr
	}
	return start, verifyLoomdProcess(pid, start, exe, "_supervise", 0, false)
}

// errSupervisorUnrecorded is a held supervisor lock without supervisor.start
// and supervisor.exec. Supervisors from before those records existed run on
// after an upgrade, because a supervisor never replaces itself (D32).
var errSupervisorUnrecorded = errors.New("看护进程身份记录不完整")

// supervisorNextStep is what to do when stop refuses a supervisor (IN-09).
// Only a live `loomd _supervise` without records is named as the old one;
// stop still signals nothing it cannot verify, so the user ends it by PID.
// The old supervisor stops its serve on SIGTERM and leaves ptyd alone.
func supervisorNextStep(pid int, err error) string {
	if !errors.Is(err, errSupervisorUnrecorded) || !isLoomdSubcommand(pid, "_supervise") ||
		!ownsPIDLock(pid, procid.Start(pid), "_supervise") {
		return ""
	}
	return fmt.Sprintf("。这是升级前的旧版看护进程（pid %d），它不写身份记录，argo stop 不会替它发信号。"+
		"下一步：用 ps -o pid,lstart,args -p %d 确认是 argo _supervise 后执行 kill %d"+
		"（serve 随之退出，终端在 ptyd 里继续运行），再沿用原环境和启动参数执行 argo serve --daemon 由新版接管；详见 README「旧版看护进程」", pid, pid, pid)
}

type liveServe struct {
	pid   int
	start string
	recordedFlags
}

func (s liveServe) hasSupervisor(pid int) bool {
	info, ok := procid.StatMeta(s.pid)
	return ok && info.Start == s.start && pid > 1 && info.PPID == pid
}

// Resolve old relative flags from the running process, not the checking CLI.
func (s liveServe) resolvePath(flag, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if !filepath.IsAbs(path) {
		cwd := procid.Cwd(s.pid)
		if cwd == "" || procid.Start(s.pid) != s.start {
			return "", fmt.Errorf("无法解析 argo serve 的 %s 相对路径 %q", flag, path)
		}
		path = cwd + "/" + path
	}
	if flag == "--link" {
		return install.AbsPath(path)
	}
	return filepath.Clean(path), nil
}

// Read the locked record once. Status, restart and update must agree on
// the process that owns this state directory before using its port or image.
func lockedServe() (liveServe, error) {
	pid, port, start, err := readServeRecord()
	if err != nil || pid == 0 {
		return liveServe{}, err
	}
	path, err := identityPath("loomd.exec")
	if err != nil {
		return liveServe{}, err
	}
	exe, err := paths.ReadIdentityText(path)
	if err != nil {
		return liveServe{}, err
	}
	rec, err := verifyRecordedLoomdProcess(pid, start, exe, "serve", port, false)
	if err != nil {
		return liveServe{}, err
	}
	return liveServe{pid: pid, start: start, recordedFlags: rec}, nil
}

// App verification and digest use the same verified API endpoint. A local
// serve publishes its bound address only after it is ready for clients.
func runningServeTarget() (int, string, error) {
	s, err := readLocalStatus()
	var live liveServe
	if err == nil {
		rec, err := verifyRecordedLocalServe(s)
		if err == nil {
			live = liveServe{pid: s.PID, start: s.Start, recordedFlags: rec}
		} else if !goneForLocalStart(err) {
			return 0, "", fmt.Errorf("本地 serve 身份校验失败：%w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, "", fmt.Errorf("读取本地 serve 状态失败：%w", err)
	}
	// A crashed local serve can leave its status behind when a default
	// serve takes over. As in buildServeStatus, verify the current lock owner.
	if live.pid == 0 {
		live, err = lockedServe()
		if err != nil {
			return 0, "", fmt.Errorf("serve 身份校验失败：%w", err)
		}
		if live.pid == 0 {
			return 0, "", errors.New("argo serve 未运行；先启动 argo serve")
		}
		if live.local {
			return 0, "", errors.New("本地 serve 尚未就绪，等待状态发布后重试")
		}
	}
	var tokenPath string
	if live.tokenFile == "" {
		tokenPath, err = identityPath("token")
	} else {
		tokenPath, err = live.resolvePath("--token-file", live.tokenFile)
	}
	if err != nil {
		return 0, "", err
	}
	return live.port, tokenPath, nil
}

// CLI readers must not create a missing token or its parent directories.
func readServeToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("读取 serve token 失败：%w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("serve token 不是普通文件")
	}
	if info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("serve token 对其他用户可读（权限 %v）", info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", errors.New("serve token 属于其他用户")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 serve token 失败：%w", err)
	}
	token := strings.TrimSpace(string(body))
	if !auth.ValidToken(token) {
		return "", errors.New("serve token 内容无效")
	}
	return token, nil
}

// On Linux the kernel still names the running inode after a link switch.
func serveImage(pid int) string {
	if runtime.GOOS == "linux" {
		return fmt.Sprintf("/proc/%d/exe", pid)
	}
	return procid.ImagePath(pid)
}

func stopCommand() error {
	launch, err := lockLaunch()
	if err != nil {
		return err
	}
	defer launch.Close()
	if s, err := readLocalStatus(); err == nil {
		return stopLocal(s)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("拒绝停止：无法读取本地状态：%w", err)
	}
	return stopRunningServe(nil)
}

// The caller holds the launch lock. If a default serve replaced a stale
// local record, keep the stop bound to that verified replacement.
func stopRunningServe(replacement *liveServe) error {
	sdir, err := superviseDir()
	if err != nil {
		return err
	}
	sup, err := supervise.RunningPID(sdir)
	if err != nil {
		return fmt.Errorf("拒绝停止：%w", err)
	}
	if sup > 0 {
		// The supervisor stops serve and does not start it again.
		if _, err := verifySupervisorPID(sup, sdir); err != nil {
			return fmt.Errorf("拒绝停止：看护进程身份无法验证：%w%s", err, supervisorNextStep(sup, err))
		}
		pid, _, start, err := readServeRecord()
		if err != nil {
			return fmt.Errorf("拒绝停止：%w", err)
		}
		if replacement != nil && (pid != replacement.pid || start != replacement.start || !replacement.hasSupervisor(sup)) {
			return fmt.Errorf("拒绝停止：serve 与看护进程身份不符：%w", errLocalIdentity)
		}
		if err := syscall.Kill(sup, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			current, err := supervise.RunningPID(sdir)
			if err != nil {
				return err
			}
			if current != 0 {
				continue
			}
			if running, err := serveRunning(); err != nil {
				return err
			} else if !running {
				fmt.Printf("已停止 argo serve（pid %d）与看护进程（pid %d）；终端仍在 ptyd 中运行\n", pid, sup)
				return nil
			}
		}
		return fmt.Errorf("Argo 看护进程（pid %d）10 秒内没有退出", sup)
	}
	live, err := lockedServe()
	if err != nil {
		return fmt.Errorf("拒绝停止：serve 身份无法验证：%w", err)
	}
	if replacement != nil && live != *replacement {
		return fmt.Errorf("拒绝停止：serve 身份已变化：%w", errLocalIdentity)
	}
	pid := live.pid
	if pid == 0 {
		fmt.Println("argo serve 未在运行")
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if running, err := serveRunning(); err != nil {
			return err
		} else if !running {
			fmt.Printf("已停止 argo serve（pid %d）；终端仍在 ptyd 中运行\n", pid)
			return nil
		}
	}
	return fmt.Errorf("argo serve（pid %d）5 秒内没有退出", pid)
}

func statusCommand(args []string) error {
	f := flag.NewFlagSet("argo status", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "machine-readable status (no token)")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return usageError(errors.New("usage: argo status [--json]"))
	}
	if *asJSON {
		return statusJSON()
	}
	s := buildServeStatus()
	switch {
	case s.Reason == serveStarting:
		fmt.Printf("argo serve: 启动中（本地模式，pid %d，端口 %d）\n", s.PID, s.Port)
	case s.Verified && s.Mode == "local":
		fmt.Printf("argo serve: 运行中（本地模式，pid %d，端口 %d）\n", s.PID, s.Port)
	case s.Verified && s.Version != "":
		fmt.Printf("argo serve: 运行中（pid %d，端口 %d，版本 %s，build %d）\n", s.PID, s.Port, s.Version, s.Build)
	case s.Verified:
		fmt.Printf("argo serve: 运行中（pid %d，端口 %d，版本未知）\n", s.PID, s.Port)
	case s.Mode == "local":
		fmt.Printf("argo serve: 本地状态未验证（pid %d：%s）\n", s.PID, s.Reason)
	case s.Reason != "" && s.Reason != "process_gone":
		fmt.Printf("argo serve: 状态未验证（%s）\n", s.Reason)
	default:
		fmt.Println("argo serve: 未运行")
	}
	if sup := buildSupervisorStatus(); sup.Verified {
		fmt.Printf("看护进程:    运行中（pid %d）\n", sup.PID)
	} else if sup.Reason != "" {
		fmt.Printf("看护进程:    状态未验证（%s）\n", sup.Reason)
	} else {
		fmt.Println("看护进程:    未运行")
	}
	socket, err := ptyd.SocketPath()
	if err != nil {
		return err
	}
	c := &ptyd.Client{Socket: socket}
	pid, err := c.Ping()
	if err != nil {
		fmt.Println("ptyd:        未运行")
		return nil
	}
	list, err := c.List()
	if err != nil {
		return err
	}
	alive := 0
	for _, t := range list {
		if t.Alive {
			alive++
		}
	}
	fmt.Printf("ptyd:        运行中（pid %d），终端 %d 个，其中 %d 个仍在运行\n", pid, len(list), alive)
	return nil
}
