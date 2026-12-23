package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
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

func localStatusPath() (string, error) { return identityPath("serve-local.json") }

func readLocalStatus() (localStatus, error) {
	path, err := localStatusPath()
	if err != nil {
		return localStatus{}, err
	}
	b, err := paths.ReadIdentity(path)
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
	return paths.WriteIdentity(path, b)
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

var removeLocalStatusFile = paths.RemoveIdentity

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
	if !ownsPIDLock(pid, start, rec.role) {
		return recordedFlags{}, fmt.Errorf("%w: pid %d state lock", errLocalIdentity, pid)
	}
	return rec, nil
}

// A launch-time HOME or XDG_STATE_HOME symlink may now point elsewhere.
// The open PID lock stays with the original installation in either mode.
func ownsPIDLock(pid int, start, role string) bool {
	name := "loomd.pid"
	if role == "_supervise" {
		name = supervise.PIDFile("supervise")
	}
	path, err := identityPath(name)
	if err != nil {
		return false
	}
	return paths.LockOwnedBy(path, pid, start)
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

// Bound the wait for an existing local serve to publish and answer, including
// when a verified supervisor is in restart backoff.
var localRestartWait = 5 * time.Second

func waitLocalReady(o serveOptions, token string, pid int, start string) bool {
	started := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), started.Add(localRestartWait))
	defer cancel()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		}
		if s2, err := readLocalStatus(); err == nil {
			if verifyLocalForStart(s2, o.port) == nil && probeContext(ctx, o.port, token) {
				return true
			}
		}
		if processGone(pid, start) {
			return false
		}
		timer.Reset(startupPollInterval(time.Since(started)))
	}
}

// resolveLocalRecordForStart decides whether a local daemon may be started
// without ever probing an unknown port or deleting a record that still names
// a live owned supervisor. It returns true only when the caller may spawn.
func resolveLocalRecordForStart(o serveOptions, token string) (bool, error) {
	s, err := readLocalStatus()
	if errors.Is(err, os.ErrNotExist) {
		return resolveUnpublishedLocalStart(o, token, nil)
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
			if waitLocalReady(o, token, s.Supervisor, s.SupervisorStart) {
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
	return resolveUnpublishedLocalStart(o, token, &s)
}

func resolveUnpublishedLocalStart(o serveOptions, token string, stale *localStatus) (bool, error) {
	s, err := lockedServe()
	if err != nil {
		return false, err
	}
	if s.local {
		if s.port != o.port {
			return false, fmt.Errorf("本地 Argo 正在端口 %d 启动（请求 %d）", s.port, o.port)
		}
		if waitLocalReady(o, token, s.pid, s.start) {
			return false, nil
		}
		if !processGone(s.pid, s.start) {
			return false, fmt.Errorf("本地 Argo（pid %d）在 %s 内没有通过启动检查", s.pid, localRestartWait)
		}
	}
	return prepareLocalStart(o.port, stale)
}

func prepareLocalStart(port int, stale *localStatus) (bool, error) {
	unlock, err := lockIdleServe()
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
	lf, err := lockLaunch()
	if err != nil {
		return err
	}
	defer lf.Close()
	// Another launcher may have won the lock while we waited.
	needStart, err := resolveLocalRecordForStart(o, token)
	if err != nil || !needStart {
		return err
	}
	return spawnSupervisor(o, token)
}

// Callers hold the launch lock for cleanup, restore or daemon launch.
// Shared PID locks exclude foreground starts and supervisor restarts
// without impersonating either exclusive owner to status and stop.
func lockIdleServe() (func(), error) {
	dir, err := superviseDir()
	if err != nil {
		return nil, err
	}
	f, err := lockServePID(syscall.LOCK_SH)
	if err != nil {
		return nil, err
	}
	sup, err := paths.LockFile(supervise.PIDFile(dir), syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("无法锁定看护进程状态：%w", err)
	}
	return func() { sup.Close(); f.Close() }, nil
}

const (
	stopLockReleaseWait = 300 * time.Millisecond
	stopLockReleaseStep = 10 * time.Millisecond
)

func isLockContended(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func hasLiveServeLockOwner(servePath string) bool {
	pid, _, _, err := readServeRecord()
	if err != nil || pid <= 0 {
		return false
	}
	start := procid.Start(pid)
	return start != "" && paths.LockOwnedBy(servePath, pid, start)
}

func hasLiveSupervisorLockOwner(dir string) bool {
	pid, err := supervise.RunningPID(dir)
	if err != nil || pid <= 0 {
		return false
	}
	start := procid.Start(pid)
	return start != "" && paths.LockOwnedBy(supervise.PIDFile(dir), pid, start)
}

// lockIdleServeAfterStop acquires the idle serve and supervisor locks after
// waitProcessGone reported the stopped process gone. On Linux, /proc/<pid>/stat
// can enter zombie state microseconds before the kernel finishes closing a dying
// multi-threaded Go process's file descriptors and releasing its flock, causing
// transient EWOULDBLOCK/EAGAIN. Retry briefly while no live process owns it.
func lockIdleServeAfterStop() (func(), error) {
	dir, err := superviseDir()
	if err != nil {
		return nil, err
	}
	servePath, err := pidFile()
	if err != nil {
		return nil, err
	}
	supPath := supervise.PIDFile(dir)
	deadline := time.Now().Add(stopLockReleaseWait)
	for {
		f, err := paths.LockFile(servePath, syscall.LOCK_SH|syscall.LOCK_NB)
		if err != nil {
			if isLockContended(err) {
				if time.Now().Before(deadline) && !hasLiveServeLockOwner(servePath) {
					time.Sleep(stopLockReleaseStep)
					continue
				}
				pid, p, _, rerr := readServeRecord()
				if rerr != nil {
					return nil, rerr
				}
				if pid == 0 {
					return nil, errors.New("argo serve 状态正在变更，请稍后重试")
				}
				return nil, fmt.Errorf("argo serve 已在运行（pid %d，端口 %d）", pid, p)
			}
			return nil, err
		}
		sup, err := paths.LockFile(supPath, syscall.LOCK_SH|syscall.LOCK_NB)
		if err != nil {
			f.Close()
			if isLockContended(err) && time.Now().Before(deadline) && !hasLiveSupervisorLockOwner(dir) {
				time.Sleep(stopLockReleaseStep)
				continue
			}
			return nil, fmt.Errorf("无法锁定看护进程状态：%w", err)
		}
		return func() { sup.Close(); f.Close() }, nil
	}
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

const serveStarting = "starting"

func servePIDStatus() statusServeView {
	live, err := lockedServe()
	if err != nil {
		return statusServeView{Reason: reason(err)}
	}
	if live.pid == 0 {
		return statusServeView{}
	}
	v := statusServeView{Verified: true, PID: live.pid, Port: live.port, Start: live.start}
	if live.local {
		// A local process is reusable only after it publishes its bound address.
		v.Mode, v.Reason = "local", serveStarting
		return v
	}
	v.Running, v.Mode = true, "default"
	v.Bound = net.JoinHostPort("127.0.0.1", strconv.Itoa(live.port))
	version, err := installedVersion(context.Background(), serveImage(live.pid))
	if processGone(live.pid, live.start) {
		return statusServeView{Reason: "process_gone"}
	}
	if err != nil {
		v.Reason = "version_unavailable"
	} else {
		v.Version, v.Commit, v.Build = version.Version, version.Commit, version.Build
	}
	return v
}

func buildServeStatus() statusServeView {
	s, err := readLocalStatus()
	if errors.Is(err, os.ErrNotExist) {
		return servePIDStatus()
	}
	if err != nil {
		return statusServeView{Reason: "status_unreadable"}
	}
	v := statusServeView{PID: s.PID, Port: s.Port, Mode: s.Mode}
	// The Mac starter can reuse a verified status without calling
	// serve --daemon, so apply the same identity checks here.
	if err := verifyLocalForStart(s, s.Port); err != nil {
		if goneForLocalStart(err) {
			if current := servePIDStatus(); current.Verified || current.Reason != "" {
				return current
			}
		}
		v.Reason = reason(err)
		return v
	}
	v.Running, v.Verified = true, true
	v.Version, v.Commit, v.Build = s.Version, s.Commit, s.Build
	v.Start, v.Bound = s.Start, s.Bound
	return v
}

func buildSupervisorStatus() statusSupervisorView {
	sdir, err := superviseDir()
	if err != nil {
		return statusSupervisorView{Reason: reason(err)}
	}
	pid, err := supervise.RunningPID(sdir)
	if err != nil {
		return statusSupervisorView{Reason: reason(err)}
	}
	if pid == 0 {
		return statusSupervisorView{}
	}
	v := statusSupervisorView{Running: true, PID: pid}
	start, err := verifySupervisorPID(pid, sdir)
	if err != nil {
		v.Reason = reason(err)
	} else {
		v.Verified, v.Start = true, start
	}
	return v
}

func buildStatus() statusView {
	v := statusView{Schema: 1, Serve: buildServeStatus(), Supervisor: buildSupervisorStatus(), Gateway: "unknown", Tailcat: "unknown"}
	if v.Serve.Verified && v.Serve.Mode == "local" {
		v.Gateway, v.Tailcat = "disabled", "disabled"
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

const stopUsage = "argo stop [--if-local PORT PID START [SUPERVISOR_PID SUPERVISOR_START]]"

func stopCLI(args []string) error {
	if len(args) == 0 {
		if err := requireOperatorCLI("argo stop", false, "停止本地 Argo 服务属于破坏性运维操作，仅允许用户交互终端直接执行"); err != nil {
			return err
		}
		return stopCommand()
	}
	if serviceHelpRequested(args, "--if-local") {
		return printServiceHelp(os.Stdout, stopUsage, "Stop serve and its supervisor while terminals keep running in ptyd.\n--if-local requires the verified process identities from argo status --json.")
	}
	// A guarded stop targets a specific local snapshot. An omitted supervisor
	// means the serve had none, and a missing record must never stop another serve.
	usage := usageError(errors.New("usage: " + stopUsage))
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
	if err := requireOperatorCLI("argo stop", false, "停止本地 Argo 服务属于破坏性运维操作，仅允许用户交互终端直接执行"); err != nil {
		return err
	}

	launch, err := lockLaunch()
	if err != nil {
		return err
	}
	defer launch.Close()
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
	if !serveAlive && !supAlive {
		// A crashed local serve may leave its record behind. A new local
		// serve must publish its own status before we can follow it.
		live, err := lockedServe()
		if err != nil {
			return fmt.Errorf("拒绝停止：serve 身份无法验证：%w", err)
		}
		if live.pid != 0 && !live.local {
			if err := stopRunningServe(&live); err != nil {
				return err
			}
			return cleanupStoppedLocal(s)
		}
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

	if err := cleanupStoppedLocal(s); err != nil {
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

// Recheck the original record under the same locks as a cold start.
func cleanupStoppedLocal(s localStatus) error {
	unlock, err := lockIdleServeAfterStop()
	if err != nil {
		return err
	}
	defer unlock()
	return removeOwnedLocalStatus(s.PID, s.Start)
}
