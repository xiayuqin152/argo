package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"loom/internal/binname"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/supervise"
)

const localStatusSchema = 1

var (
	errLocalProcessGone  = errors.New("local process is gone")
	errLocalIdentity     = errors.New("local process identity mismatch")
	errLocalStartChanged = fmt.Errorf("%w: start changed", errLocalIdentity)
)

// localStatus is written by a running `loomd serve --local` after it owns the
// loopback listener. It contains no secret: the token stays in its 0600 file.
// A reader still verifies pid/start/argv before trusting any field.
type localStatus struct {
	Schema          int       `json:"schema"`
	PID             int       `json:"pid"`
	Start           string    `json:"start"`
	Port            int       `json:"port"`
	Bound           string    `json:"bound"`
	Exec            string    `json:"exec"`
	Mode            string    `json:"mode"`
	Version         string    `json:"version"`
	Commit          string    `json:"commit"`
	Build           int       `json:"build"`
	Supervisor      int       `json:"supervisor,omitempty"`
	SupervisorStart string    `json:"supervisorStart,omitempty"`
	SupervisorExec  string    `json:"supervisorExec,omitempty"`
	Updated         time.Time `json:"updated"`
}

func localStatusPath() (string, error) { return paths.State("serve-local.json") }

func readLocalStatus() (localStatus, error) {
	path, err := localStatusPath()
	if err != nil {
		return localStatus{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return localStatus{}, err
	}
	var s localStatus
	if err := json.Unmarshal(b, &s); err != nil {
		return localStatus{}, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func writeLocalStatus(s localStatus) error {
	path, err := localStatusPath()
	if err != nil {
		return err
	}
	s.Schema = localStatusSchema
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func publishLocalStatus(port int, bound string, supervisor int) error {
	start := procid.Start(os.Getpid())
	exec := procid.Executable(os.Getpid())
	if start == "" || exec == "" {
		return errors.New("无法读取本地 serve 的进程身份，拒绝发布本地状态")
	}
	supStart, supExec := "", ""
	if supervisor > 0 {
		supStart, supExec = procid.Start(supervisor), procid.Executable(supervisor)
		if supStart == "" || supExec == "" {
			return errors.New("无法读取本地看护进程身份，拒绝发布本地状态")
		}
	}
	return writeLocalStatus(localStatus{
		PID: os.Getpid(), Start: start, Exec: exec, Port: port, Bound: bound, Mode: "local",
		Version: server.Version, Commit: server.Commit, Build: server.Build,
		Supervisor: supervisor, SupervisorStart: supStart, SupervisorExec: supExec,
		Updated: time.Now().UTC(),
	})
}

var removeLocalStatusFile = os.Remove

// The caller holds the serve PID lock across the read and unlink. A launcher
// may already have replaced the record before we acquired the lock.
func removeOwnedLocalStatus(pid int, start string) error {
	s, err := readLocalStatus()
	if errors.Is(err, os.ErrNotExist) {
		return nil // serve already removed its own record on exit
	}
	if err != nil {
		return err
	}
	if s.PID != pid || s.Start != start || start == "" {
		return fmt.Errorf("本地状态已变化（pid %d），请检查后重试", s.PID)
	}
	path, err := localStatusPath()
	if err != nil {
		return err
	}
	return removeLocalStatusFile(path)
}

// verifyLoomdProcess authorizes a recorded local/serve process. The kernel
// executable, pid/start, current uid and the argv parsed by the real FlagSet
// must all agree; argv[0] text and substring matches are not evidence.
func verifyLoomdProcess(pid int, start, exec, role string, port int, requireLocal bool) error {
	_, err := verifyRecordedLoomdProcess(pid, start, exec, role, port, requireLocal)
	return err
}

func verifyRecordedLoomdProcess(pid int, start, exec, role string, port int, requireLocal bool) (recordedFlags, error) {
	if pid <= 0 || start == "" || exec == "" {
		return recordedFlags{}, fmt.Errorf("%w: pid %d record is incomplete", errLocalIdentity, pid)
	}
	current := procid.Start(pid)
	if current == "" {
		return recordedFlags{}, fmt.Errorf("%w: pid %d", errLocalProcessGone, pid)
	}
	if current != start {
		return recordedFlags{}, fmt.Errorf("pid %d: %w", pid, errLocalStartChanged)
	}
	uid, ok := procid.UID(pid)
	if !ok || int(uid) != os.Getuid() {
		return recordedFlags{}, fmt.Errorf("%w: pid %d uid", errLocalIdentity, pid)
	}
	actual := procid.Executable(pid)
	if actual == "" {
		return recordedFlags{}, fmt.Errorf("%w: pid %d executable unavailable", errLocalIdentity, pid)
	}
	if !binname.IsPath(actual) {
		return recordedFlags{}, fmt.Errorf("%w: pid %d executable %q", errLocalIdentity, pid, actual)
	}
	if filepath.Clean(actual) != filepath.Clean(exec) {
		layout, lerr := install.DefaultLayout()
		if lerr != nil || !layout.RelocatedPlain(exec, actual) {
			return recordedFlags{}, fmt.Errorf("%w: pid %d executable %q", errLocalIdentity, pid, actual)
		}
	}
	rec, err := parseRecordedLoomdArgs(procid.Args(pid))
	if err != nil {
		return recordedFlags{}, fmt.Errorf("%w: pid %d argv: %v", errLocalIdentity, pid, err)
	}
	if rec.role != role {
		return recordedFlags{}, fmt.Errorf("%w: pid %d role %q", errLocalIdentity, pid, rec.role)
	}
	if port > 0 && rec.port != port {
		return recordedFlags{}, fmt.Errorf("%w: pid %d port %d", errLocalIdentity, pid, rec.port)
	}
	if requireLocal && !rec.local {
		return recordedFlags{}, fmt.Errorf("%w: pid %d is not local mode", errLocalIdentity, pid)
	}
	if rec.local && !sameLocalState(pid, start) {
		return recordedFlags{}, fmt.Errorf("%w: pid %d local state directory", errLocalIdentity, pid)
	}
	return rec, nil
}

// A copied record can still describe a live local process under another
// runtime root. Check its launch environment before probing or signalling it.
func sameLocalState(pid int, start string) bool {
	env, ok := procid.Env(pid, start, "XDG_STATE_HOME", "HOME")
	if !ok {
		return false
	}
	base := env["XDG_STATE_HOME"]
	if base == "" {
		base = filepath.Join(env["HOME"], ".local", "state")
	}
	state, err := paths.StateDir()
	return err == nil && filepath.IsAbs(base) && paths.SameDir(base, filepath.Dir(state))
}

func verifyLocalServe(s localStatus) error {
	_, err := verifyRecordedLocalServe(s)
	return err
}

func verifyRecordedLocalServe(s localStatus) (recordedFlags, error) {
	if s.Schema != localStatusSchema || s.Mode != "local" || s.Port < 1 || s.Port > 65535 {
		return recordedFlags{}, fmt.Errorf("%w: malformed local status", errLocalIdentity)
	}
	if bound := net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port)); s.Bound != bound {
		return recordedFlags{}, fmt.Errorf("%w: bound %q", errLocalIdentity, s.Bound)
	}
	return verifyRecordedLoomdProcess(s.PID, s.Start, s.Exec, "serve", s.Port, true)
}

func verifyLocalSupervisor(s localStatus) error {
	if s.Supervisor <= 0 {
		return nil
	}
	if s.SupervisorStart == "" || s.SupervisorExec == "" {
		return fmt.Errorf("%w: supervisor identity missing", errLocalIdentity)
	}
	return verifyLoomdProcess(s.Supervisor, s.SupervisorStart, s.SupervisorExec, "_supervise", s.Port, true)
}

func reason(err error) string {
	switch {
	case goneForLocalStart(err):
		return "process_gone"
	case errors.Is(err, errLocalIdentity):
		return "identity_mismatch"
	default:
		return "unverified"
	}
}

// A different start token proves the recorded process exited. Status and
// startup treat it as stale. Stop must reject the new occupant of the PID.
func goneForLocalStart(err error) bool {
	return errors.Is(err, errLocalProcessGone) || errors.Is(err, errLocalStartChanged)
}

// All startup paths, including a supervisor restart, verify the same record
// before sending the token. A serve can outlive its supervisor.
func verifyLocalForStart(s localStatus, port int) error {
	if err := verifyLocalServe(s); err != nil {
		return err
	}
	if s.Port != port {
		return fmt.Errorf("本地 Argo 已在端口 %d 运行（请求 %d）", s.Port, port)
	}
	if err := verifyLocalSupervisor(s); err != nil && !goneForLocalStart(err) {
		return fmt.Errorf("看护进程身份无法验证：%w", err)
	}
	return nil
}

var portFree = func(port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// localRestartWait bounds how long start waits for an already-owned
// supervisor to bring its serve back. Tests shorten it; production uses the
// supervisor's own 1/2/30 s backoff window.
var localRestartWait = 5 * time.Second

func waitLocalRestart(o serveOptions, token string, s localStatus) bool {
	started := time.Now()
	deadline := started.Add(localRestartWait)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		<-timer.C
		if s2, err := readLocalStatus(); err == nil {
			if verifyLocalForStart(s2, o.port) == nil && probe(o.port, token) {
				return true
			}
		}
		if processGone(s.Supervisor, s.SupervisorStart) {
			return false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return false
		}
		wait := startupPollInterval(time.Since(started))
		if wait > rem {
			wait = rem
		}
		timer.Reset(wait)
	}
}

// resolveLocalRecordForStart decides whether a local daemon may be started
// without ever probing an unknown port or deleting a record that still names
// a live owned supervisor. It returns true only when the caller may spawn.
func resolveLocalRecordForStart(o serveOptions, token string) (bool, error) {
	s, err := readLocalStatus()
	if errors.Is(err, os.ErrNotExist) {
		return prepareLocalStart(o.port, nil)
	}
	if err != nil {
		return false, fmt.Errorf("读取本地 Argo 状态失败：%w", err)
	}

	serveErr := verifyLocalForStart(s, o.port)
	if serveErr == nil {
		if probe(o.port, token) {
			return false, nil
		}
		return false, fmt.Errorf("本地 Argo（pid %d）身份已验证但健康检查失败；请先 argo stop 再启动", s.PID)
	}
	if !goneForLocalStart(serveErr) {
		return false, fmt.Errorf("拒绝复用本地 Argo：%w", serveErr)
	}

	// Serve is gone. A live owned supervisor may be in its restart backoff;
	// wait for it rather than deleting its record and starting a second
	// daemon. An unverifiable supervisor is refused, never replaced.
	if s.Supervisor > 0 {
		supErr := verifyLocalSupervisor(s)
		switch {
		case supErr == nil:
			if waitLocalRestart(o, token, s) {
				return false, nil
			}
			if !processGone(s.Supervisor, s.SupervisorStart) {
				return false, fmt.Errorf("本地看护进程（pid %d）仍在运行，但 serve 在 %s 内没有恢复；拒绝启动第二个 daemon", s.Supervisor, localRestartWait)
			}
			// The verified supervisor exited while we waited; continue only
			// after the no-lock/no-port checks below.
		case goneForLocalStart(supErr):
			// Verified supervisor is gone; continue.
		default:
			return false, fmt.Errorf("拒绝启动：看护进程身份无法验证：%w", supErr)
		}
	}
	return prepareLocalStart(o.port, &s)
}

func prepareLocalStart(port int, stale *localStatus) (bool, error) {
	unlock, err := lockIdleLocalServe()
	if err != nil {
		return false, err
	}
	defer unlock()
	if !portFree(port) {
		return false, fmt.Errorf("端口 %d 已被未知进程占用；拒绝发送口令或结束该进程", port)
	}
	if stale != nil {
		if err := removeOwnedLocalStatus(stale.PID, stale.Start); err != nil {
			return false, err
		}
	}
	return true, nil
}

// startLocalDaemon is the safe local counterpart of startDaemon. It never
// sends the HTTP token to a port until the pid/start/kernel-executable/argv
// of a local serve have been verified. An owned supervisor that is already
// restarting is waited for, not replaced.
func startLocalDaemon(o serveOptions, token string) error {
	// Lock-free fast path only when serve-local.json already names a live,
	// verified, healthy serve on o.port. Check again under the launch lock
	// on a miss, since another launcher may have started it in the meantime.
	if s, err := readLocalStatus(); err == nil && verifyLocalForStart(s, o.port) == nil && probe(o.port, token) {
		return nil
	}
	return startLocalSupervisor(o, token)
}

// Foreground serves and supervisor restarts publish under the PID lock
// without taking the launch lock. Keep both PID locks until cleanup ends
// without publishing a PID for the caller.
func lockIdleLocalServe() (func(), error) {
	dir, err := superviseDir()
	if err != nil {
		return nil, err
	}
	f, err := lockServePID()
	if err != nil {
		return nil, err
	}
	sup, err := supervise.LockIdle(dir)
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { sup.Close(); f.Close() }, nil
}

func startLocalSupervisor(o serveOptions, token string) error {
	lf, err := lockLaunch()
	if err != nil {
		return err
	}
	defer lf.Close()
	// Another launcher may have won the lock while we waited.
	needStart, err := resolveLocalRecordForStart(o, token)
	if err != nil {
		return err
	}
	if !needStart {
		return nil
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
	superviseArgs := []string{"_supervise", "--port", strconv.Itoa(o.port), "--token-file", o.tokenFile, "--local"}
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
	started := time.Now()
	deadline := started.Add(20 * time.Second)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case err := <-exited:
			return fmt.Errorf("本地 Argo 启动失败（%v）：%s", err, logTail(logPath))
		case <-timer.C:
		}
		select {
		case err := <-exited:
			return fmt.Errorf("本地 Argo 启动失败（%v）：%s", err, logTail(logPath))
		default:
		}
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
	return fmt.Errorf("本地 Argo（看护进程 pid %d）20 秒内没有通过验证；查看 argo logs", cmd.Process.Pid)
}

type statusServeView struct {
	Running  bool   `json:"running"`
	Verified bool   `json:"verified"`
	PID      int    `json:"pid,omitempty"`
	Port     int    `json:"port,omitempty"`
	Mode     string `json:"mode,omitempty"`
	Version  string `json:"version,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Build    int    `json:"build"`
	Start    string `json:"start,omitempty"`
	Bound    string `json:"bound,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type statusSupervisorView struct {
	Running  bool   `json:"running"`
	Verified bool   `json:"verified"`
	PID      int    `json:"pid,omitempty"`
	Start    string `json:"start,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type statusPTYDView struct {
	Running   bool `json:"running"`
	Verified  bool `json:"verified"`
	PID       int  `json:"pid,omitempty"`
	Terminals int  `json:"terminals"`
	Alive     int  `json:"alive"`
}

type statusView struct {
	Schema     int                  `json:"schema"`
	Serve      statusServeView      `json:"serve"`
	Supervisor statusSupervisorView `json:"supervisor"`
	PTYD       statusPTYDView       `json:"ptyd"`
	Gateway    string               `json:"gateway"`
	Tailcat    string               `json:"tailcat"`
}

func buildStatus() statusView {
	v := statusView{Schema: 1, Gateway: "unknown", Tailcat: "unknown"}
	s, err := readLocalStatus()
	hasLocal := err == nil
	localFileExists := false
	if path, perr := localStatusPath(); perr == nil {
		if _, serr := os.Stat(path); serr == nil {
			localFileExists = true
		}
	}
	if err == nil {
		v.Serve.PID, v.Serve.Port, v.Serve.Mode = s.PID, s.Port, s.Mode
		// The Mac starter can reuse a verified status without calling
		// serve --daemon, so apply the same identity checks here.
		if verr := verifyLocalForStart(s, s.Port); verr == nil {
			v.Serve.Running, v.Serve.Verified = true, true
			v.Serve.Version, v.Serve.Commit = s.Version, s.Commit
			v.Serve.Build = s.Build
			v.Serve.Start, v.Serve.Bound = s.Start, s.Bound
			v.Gateway, v.Tailcat = "disabled", "disabled"
		} else {
			v.Serve.Reason = reason(verr)
		}
	}
	if !hasLocal {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			v.Serve.Reason = "status_unreadable"
		}
		if !localFileExists {
			if pid, port := readPID(); pid > 0 {
				if verr := verifyServePID(pid, port); verr == nil {
					v.Serve = statusServeView{Running: true, Verified: true, PID: pid, Port: port, Mode: "default", Start: procid.Start(pid), Bound: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
				} else {
					v.Serve.Reason = reason(verr)
				}
			}
		}
	}
	if sdir, err := superviseDir(); err == nil {
		if pid := supervise.Running(sdir); pid > 0 {
			v.Supervisor.PID = pid
			start, exec := supervise.Start(sdir), supervise.Exec(sdir)
			if start == "" || exec == "" {
				v.Supervisor.Running, v.Supervisor.Reason = true, "identity_mismatch"
			} else if err := verifyLoomdProcess(pid, start, exec, "_supervise", 0, false); err != nil {
				v.Supervisor.Running, v.Supervisor.Reason = true, reason(err)
			} else {
				v.Supervisor.Running, v.Supervisor.Verified, v.Supervisor.Start = true, true, start
			}
		}
	}
	if socket, err := ptyd.SocketPath(); err == nil {
		c := &ptyd.Client{Socket: socket}
		if list, pid, err := c.ListWithPID(); err == nil {
			v.PTYD.PID = pid
			v.PTYD.Verified = isLoomdSubcommand(pid, "ptyd")
			v.PTYD.Running = true
			v.PTYD.Terminals = len(list)
			for _, terminal := range list {
				if terminal.Alive {
					v.PTYD.Alive++
				}
			}
		}
	}
	return v
}

func statusJSON() error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(buildStatus())
}

func supervisorRunning() int {
	sdir, err := superviseDir()
	if err != nil {
		return 0
	}
	return supervise.Running(sdir)
}

func processGone(pid int, start string) bool {
	current := procid.Start(pid)
	return current == "" || current != start
}

func waitProcessGone(pid int, start string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if processGone(pid, start) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return processGone(pid, start)
}

// The Mac upgrades a specific status snapshot. An omitted supervisor means
// none, never "any". A missing local record must not fall through to stopCommand.
func stopIfLocal(args []string) error {
	usage := usageError(errors.New("usage: argo stop [--if-local PORT PID START [SUPERVISOR_PID SUPERVISOR_START]]"))
	if (len(args) != 4 && len(args) != 6) || args[0] != "--if-local" {
		return usage
	}
	port, portErr := strconv.Atoi(args[1])
	pid, pidErr := strconv.Atoi(args[2])
	if portErr != nil || port < 1 || port > 65535 || pidErr != nil || pid <= 0 || args[3] == "" {
		return usage
	}
	var supervisor int
	var supervisorStart string
	if len(args) == 6 {
		var err error
		supervisor, err = strconv.Atoi(args[4])
		supervisorStart = args[5]
		if err != nil || supervisor <= 0 || supervisorStart == "" {
			return usage
		}
	}

	s, err := readLocalStatus()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("拒绝停止：无法读取本地状态：%w", err)
	}
	if s.Mode != "local" || s.Port != port || s.PID != pid || s.Start != args[3] ||
		s.Supervisor != supervisor || s.SupervisorStart != supervisorStart ||
		verifyLocalServe(s) != nil || verifyLocalSupervisor(s) != nil {
		fmt.Println("local_changed")
		return errors.New("本地 Argo 身份已变化，拒绝停止")
	}
	return stopVerifiedLocal(s, true, supervisor > 0)
}

func stopLocal(s localStatus) error {
	serveErr := verifyLocalServe(s)
	serveAlive := serveErr == nil
	if serveErr != nil && !errors.Is(serveErr, errLocalProcessGone) {
		return fmt.Errorf("拒绝停止：本地服务身份无法验证：%w", serveErr)
	}
	supErr := verifyLocalSupervisor(s)
	supAlive := s.Supervisor > 0 && supErr == nil
	if s.Supervisor > 0 && supErr != nil && !errors.Is(supErr, errLocalProcessGone) {
		return fmt.Errorf("拒绝停止：看护进程身份无法验证：%w", supErr)
	}
	return stopVerifiedLocal(s, serveAlive, supAlive)
}

func stopVerifiedLocal(s localStatus, serveAlive, supAlive bool) error {
	if supAlive {
		if err := syscall.Kill(s.Supervisor, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		if !waitProcessGone(s.Supervisor, s.SupervisorStart, 10*time.Second) {
			return fmt.Errorf("本地看护进程（pid %d）10 秒内没有退出", s.Supervisor)
		}
		// The supervisor normally takes serve down with it. If a verified
		// serve is still alive, stop that exact process; if its identity
		// changed, do not signal the replacement.
		if serveAlive && !waitProcessGone(s.PID, s.Start, 5*time.Second) {
			if err := verifyLocalServe(s); err != nil {
				return fmt.Errorf("serve 在停止过程中身份变化，拒绝继续信号：%w", err)
			}
			if err := syscall.Kill(s.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
			if !waitProcessGone(s.PID, s.Start, 5*time.Second) {
				return fmt.Errorf("本地 argo serve（pid %d）5 秒内没有退出", s.PID)
			}
		}
	} else if serveAlive {
		if err := syscall.Kill(s.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		if !waitProcessGone(s.PID, s.Start, 5*time.Second) {
			return fmt.Errorf("本地 argo serve（pid %d）5 秒内没有退出", s.PID)
		}
	}

	// Serialize cleanup with launchers even when both processes were already
	// gone. Recheck the original record under the same locks as a cold start.
	launch, err := lockLaunch()
	if err != nil {
		return err
	}
	defer launch.Close()
	unlock, err := lockIdleLocalServe()
	if err != nil {
		return err
	}
	defer unlock()
	if err := removeOwnedLocalStatus(s.PID, s.Start); err != nil {
		return err
	}
	if supAlive {
		fmt.Printf("已停止本地 argo serve（pid %d）与看护进程（pid %d）；终端仍在 ptyd 中运行\n", s.PID, s.Supervisor)
	} else if serveAlive {
		fmt.Printf("已停止本地 argo serve（pid %d）；终端仍在 ptyd 中运行\n", s.PID)
	} else {
		fmt.Println("本地 argo serve 未在运行")
	}
	return nil
}
