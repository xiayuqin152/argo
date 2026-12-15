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
	"syscall"
	"time"

	"loom"
	"loom/internal/auth"
	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/diag"
	"loom/internal/gateway"
	"loom/internal/install"
	"loom/internal/logrotate"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/supervise"
	"loom/internal/workspace"
)

const defaultPort = 3430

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

func parseServe(args []string) (serveOptions, error) {
	v, err := parseServeFlags("argo serve", args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return serveOptions{}, err
		}
		return serveOptions{}, usageError(fmt.Errorf("usage: argo serve [--port N] [--daemon] [--local] [--token-file FILE] [--link PATH]: %w", err))
	}
	o := serveOptions{port: v.port, daemon: v.daemon, tokenFile: v.tokenFile, local: v.local, link: v.link}
	if o.port < 1 || o.port > 65535 {
		return o, usageError(fmt.Errorf("invalid port %d", o.port))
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
	return o, nil
}

func serveCommand(args []string) error {
	supervisor := supervisedBy()
	o, err := parseServe(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printHelp()
			return nil
		}
		return err
	}
	if _, err := paths.State(""); err != nil {
		return err
	}
	token, err := auth.LoadToken(o.tokenFile)
	if err != nil {
		return err
	}
	if o.daemon {
		return startDaemon(o, token)
	}
	err = serve(o, token, supervisor)
	var r *restartServe
	if errors.As(err, &r) {
		if supervisor != 0 {
			return upgradeExit(r) // the supervisor checks and runs it, and rolls back
		}
		return execServe(r.exe, args)
	}
	return err
}

// pidFile is held (flock) by the running serve for its whole life and names
// its pid, port and kernel start token.
func pidFile() (string, error) { return paths.State("loomd.pid") }

func lockServeFile(path string, flags int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), flags); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func lockLaunch() (*os.File, error) {
	path, err := paths.State("loomd.launch.lock")
	if err != nil {
		return nil, err
	}
	return lockServeFile(path, syscall.LOCK_EX)
}

// lockServePID takes the pid lock without waiting or changing the record.
func lockServePID() (*os.File, error) {
	path, err := pidFile()
	if err != nil {
		return nil, err
	}
	f, err := lockServeFile(path, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		pid, p := readPID()
		return nil, fmt.Errorf("argo serve 已在运行（pid %d，端口 %d）", pid, p)
	}
	return f, err
}

// lockPID publishes this serve's identity while holding the pid lock.
func lockPID(port int) (*os.File, error) {
	f, err := lockServePID()
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.WriteAt([]byte(fmt.Sprintf("%d %d %s\n", os.Getpid(), port, procid.Start(os.Getpid()))), 0); err != nil {
		f.Close()
		return nil, err
	}
	// The executable path is a separate file so paths containing spaces do
	// not have to be tokenized out of the pid line.
	if exec := procid.Executable(os.Getpid()); exec != "" {
		if p, err := paths.State("loomd.exec"); err == nil {
			_ = os.WriteFile(p, []byte(exec+"\n"), 0600)
		}
	}
	return f, nil
}

// readPID returns the pid and port recorded in the pid file.
func readPID() (int, int) {
	fields := readPIDFields()
	if len(fields) != 3 {
		return 0, 0
	}
	pid, _ := strconv.Atoi(fields[0])
	port, _ := strconv.Atoi(fields[1])
	return pid, port
}

// readPIDStart returns the start token written by a current serve. Older pid
// files have only pid and port; "" means the record is incomplete and the
// caller must fail closed.
func readPIDStart() string {
	fields := readPIDFields()
	if len(fields) < 3 {
		return ""
	}
	return fields[2]
}

// readPIDExec returns the kernel executable path recorded by a current serve.
func readPIDExec() string {
	dir, err := paths.StateDir()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, "loomd.exec"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readPIDFields() []string {
	path, err := pidFile()
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}

// serveRunning reports whether a serve holds the pid lock.
func serveRunning() bool {
	path, err := pidFile()
	if err != nil {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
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

func serve(o serveOptions, token string, supervisor int) error {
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
	// ptyd and the supervisor must run this exact version; everything the
	// daemon starts or records for a later restart calls back through the
	// install link, which survives pruning.
	callExe := install.StablePath(exe)
	if o.link != "" && !legacySupervised(o.link) && sameFile(o.link, exe) {
		// A private install can share the default store with a different
		// ~/.local/bin/argo. Its callbacks belong to its own stable link.
		callExe, err = filepath.Abs(o.link)
		if err != nil {
			return err
		}
	}
	feats, err := newFeatures(store, token, callExe, supervise.NewService(sdir, supervisor))
	if err != nil {
		return err
	}
	defer feats.close()
	// UD-03: 设置 › 关于 lists the components that still run an older build.
	if feats.drift, err = feats.newDrift(stackArgs{supervisor: supervisor, sdir: sdir, port: o.port, tokenFile: o.tokenFile, local: o.local, link: o.link}); err != nil {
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
	upgraded := make(chan restartServe, 1)
	guard := &gateway.UpgradeGuard{}
	if !o.local {
		// The TLS gateway and Tailcat are a remote-mode feature. Local mode
		// must not open 0.0.0.0:6779 or start the relay at all.
		layout, err := serveLayout(o.link)
		if err != nil {
			return err
		}
		gw, err := feats.startGateway(o.port, token, layout, func(exe, confirm string) {
			select {
			case upgraded <- restartServe{exe: exe, confirm: confirm}:
			default:
			}
		})
		if err != nil {
			return err
		}
		defer gw.Close()
		guard = &gw.UpgradeGuard
	}
	if runtime.GOOS == "linux" && supervisor != 0 {
		feats.control.Handle(updateMethod, updateHandler(supervisor, guard, upgraded))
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
		if def, err := install.DefaultLayout(); err == nil && (o.link == "" || o.link == def.Link) {
			go sweepLegacy(stopBackups)
		}
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	return runHTTPServer(srv, ln, 2*time.Second, feats.ext.WaitReady, func() {
		fmt.Printf("%s argo %s pid %d on http://127.0.0.1:%d (token in %s)\n", time.Now().Format(time.RFC3339), server.Version, os.Getpid(), o.port, o.tokenFile)
	}, signals, upgraded)
}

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
	upgraded <-chan restartServe,
) error {
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	next := make(chan restartServe, 1)
	stopWatch := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-signals:
		case r := <-upgraded:
			next <- r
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
	select {
	case r := <-next:
		return &r // deferred cleanup runs, then serveCommand execs
	default:
		return nil
	}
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

// startDaemon starts serve's supervisor detached (setsid, output to
// loomd.log) and waits until serve answers, so `ssh host loomd serve
// --daemon` returns promptly and the daemon outlives the SSH session. The
// supervisor restarts serve when it crashes and rolls a failed upgrade back
// (docs/api.md v1.22 #9).
func startDaemon(o serveOptions, token string) error {
	if o.local {
		return startLocalDaemon(o, token)
	}
	if probe(o.port, token) {
		return nil
	}
	lf, err := lockLaunch()
	if err != nil {
		return err
	}
	defer lf.Close()
	if probe(o.port, token) {
		return nil // another launcher won the race
	}
	if serveRunning() {
		pid, port := readPID()
		return fmt.Errorf("argo serve 已在运行（pid %d，端口 %d）但端口 %d 没有响应；先 argo stop", pid, port, o.port)
	}
	sdir, err := superviseDir()
	if err != nil {
		return err
	}
	if pid := supervise.Running(sdir); pid > 0 {
		return fmt.Errorf("Argo 看护进程（pid %d）在运行但 serve 没有在端口 %d 响应；查看 argo logs，或先 argo stop", pid, o.port)
	}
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
	superviseArgs := []string{"_supervise", "--port", strconv.Itoa(o.port), "--token-file", o.tokenFile}
	if o.link != "" {
		superviseArgs = append(superviseArgs, "--link", o.link)
	}
	cmd := exec.Command(exe, superviseArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logFile, logFile
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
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
			return fmt.Errorf("argo serve 启动失败（%v）：%s", err, logTail(logPath))
		case <-timer.C:
		}
		select {
		case err := <-exited:
			return fmt.Errorf("argo serve 启动失败（%v）：%s", err, logTail(logPath))
		default:
		}
		if probe(o.port, token) {
			pid, _ := readPID()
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

// verifySupervisorPID authorizes a stop only for this user's `loomd
// _supervise`, and compares the recorded start token when the supervisor
// wrote one. A held flock/pid file alone is never enough.
func verifySupervisorPID(pid int, sdir string) error {
	start, exec := supervise.Start(sdir), supervise.Exec(sdir)
	if start == "" || exec == "" {
		return errSupervisorUnrecorded
	}
	return verifyLoomdProcess(pid, start, exec, "_supervise", 0, false)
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
	if !errors.Is(err, errSupervisorUnrecorded) || !isLoomdSubcommand(pid, "_supervise") {
		return ""
	}
	return fmt.Sprintf("。这是升级前的旧版看护进程（pid %d），它不写身份记录，argo stop 不会替它发信号。"+
		"下一步：用 ps -o pid,lstart,args -p %d 确认是 argo _supervise 后执行 kill %d"+
		"（serve 随之退出，终端在 ptyd 里继续运行），再执行 argo serve --daemon 由新版接管；详见 README「旧版看护进程」", pid, pid, pid)
}

// verifyServePID is the equivalent check for a directly started serve.
func verifyServePID(pid, port int) error {
	start, exec := readPIDStart(), readPIDExec()
	if start == "" || exec == "" {
		return errors.New("serve 身份记录不完整")
	}
	return verifyLoomdProcess(pid, start, exec, "serve", port, false)
}

func stopCommand() error {
	if s, err := readLocalStatus(); err == nil {
		return stopLocal(s)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("拒绝停止：无法读取本地状态：%w", err)
	}
	sdir, err := superviseDir()
	if err != nil {
		return err
	}
	if sup := supervise.Running(sdir); sup > 0 {
		// The supervisor stops serve and does not start it again.
		if err := verifySupervisorPID(sup, sdir); err != nil {
			return fmt.Errorf("拒绝停止：看护进程身份无法验证：%w%s", err, supervisorNextStep(sup, err))
		}
		if err := syscall.Kill(sup, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		pid, _ := readPID()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if supervise.Running(sdir) == 0 && !serveRunning() {
				fmt.Printf("已停止 argo serve（pid %d）与看护进程（pid %d）；终端仍在 ptyd 中运行\n", pid, sup)
				return nil
			}
		}
		return fmt.Errorf("Argo 看护进程（pid %d）10 秒内没有退出", sup)
	}
	if !serveRunning() {
		fmt.Println("argo serve 未在运行")
		return nil
	}
	pid, port := readPID()
	if err := verifyServePID(pid, port); err != nil {
		return fmt.Errorf("拒绝停止：serve 身份无法验证：%w", err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return err
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !serveRunning() {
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
	if s, err := readLocalStatus(); err == nil {
		if verr := verifyLocalForStart(s, s.Port); verr == nil {
			fmt.Printf("argo serve: 运行中（本地模式，pid %d，端口 %d）\n", s.PID, s.Port)
		} else {
			fmt.Printf("argo serve: 本地状态未验证（pid %d：%s）\n", s.PID, reason(verr))
		}
	} else if serveRunning() {
		pid, port := readPID()
		fmt.Printf("argo serve: 运行中（pid %d，端口 %d）\n", pid, port)
	} else {
		fmt.Println("argo serve: 未运行")
	}
	if sdir, err := superviseDir(); err == nil {
		if sup := supervise.Running(sdir); sup > 0 {
			fmt.Printf("看护进程:    运行中（pid %d）\n", sup)
		} else {
			fmt.Println("看护进程:    未运行")
		}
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
