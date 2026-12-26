// Package userscope is the systemd user scope identity of D75: a process
// started in its own transient scope keeps that cgroup when it is adopted
// by init or the user manager (`nohup … &`, setsid, a shell that exited),
// while its parent chain is lost. Background tasks (providers/taskscope.go)
// and terminals (ptyd, FT57-03) use it the same way: one probe per process,
// `systemd-run --user --scope` in front of the command, and the systemd
// cgroup line of /proc/<pid>/cgroup to tell which scope a process is in.
//
// Measured on systemd 252 (cgroup v1 hybrid and v2 differ only in the
// line): an adopted process keeps its scope. A process can still leave on
// purpose (`systemd-run --user --scope …` puts it in a new run-*.scope).
// Hosts without a systemd user manager, or without lingering (BG176-01),
// start commands unscoped.
package userscope

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// probeTimeout bounds every probe command so a stuck user manager or D-Bus
// cannot block Unavailable (and every caller of it) forever.
const probeTimeout = 3 * time.Second

// Probe is why this host cannot start commands in user scopes, "" when it
// can: the manager's PID namespace, one empty scope, then lingering.
// Uncached; see Unavailable.
func Probe() string {
	why, _ := probe()
	return why
}

// probe is Probe plus whether the answer came from a command timeout, which
// Unavailable caches only briefly.
func probe() (why string, timedOut bool) {
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		return "没有 systemd-run", false
	}
	// The manager's PID namespace first: from another one a scope can "work"
	// by adopting whatever process of the user has our number on the host.
	if why, timedOut := otherPIDNamespaceProbe(bin); why != "" {
		return why, timedOut
	}
	// Then the scope: where there is no user manager (a container, the
	// tests) it fails at once, and loginctl, which can take long on a loaded
	// host, is not asked at all.
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--user", "--scope", "--quiet", "--collect", "--", "true")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "systemd 用户实例不可用：探测超时", true
		}
		return "systemd 用户实例不可用：" + firstLine(string(out), err.Error()), false
	}
	return lingerMissingProbe()
}

// otherPIDNamespace is why the user manager cannot be given this process's
// PIDs, "" when it can.
func otherPIDNamespace(bin string) string {
	why, _ := otherPIDNamespaceProbe(bin)
	return why
}

// otherPIDNamespaceProbe is otherPIDNamespace plus whether it timed out.
// systemd-run --scope (systemd 252) sends its own PID and the manager reads
// it in its own PID namespace: from inside another one (a container, a test
// sandbox) the scope fails with "Process … does not exist" or "is a kernel
// thread", or adopts whatever process of the user has that number on the
// host. A transient service started by the manager reports the manager's
// namespace without passing any PID.
func otherPIDNamespaceProbe(bin string) (string, bool) {
	own, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return "读不到本进程的 PID 命名空间：" + err.Error(), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--user", "--wait", "--pipe", "--quiet", "--collect", "--", "readlink", "/proc/self/ns/pid")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "systemd 用户实例不可用：探测超时", true
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "systemd 用户实例不可用：" + firstLine(string(exit.Stderr), err.Error()), false
		}
		return "systemd 用户实例不可用：" + err.Error(), false
	}
	if theirs := strings.TrimSpace(string(out)); theirs != own {
		return "systemd 用户实例在另一个 PID 命名空间（" + theirs + "，本进程 " + own + "），进程号对不上，不能放进 scope", false
	}
	return "", false
}

// unavailableTimeoutRetry is how long a timeout probe result is cached before
// the host is probed again.
const unavailableTimeoutRetry = 5 * time.Second

var (
	unavailableMu    sync.Mutex
	unavailableWhy   string
	unavailableDone  bool
	unavailableRetry time.Time
	probeFn          = probe
	unavailableNow   = time.Now
)

// Unavailable is Probe cached per process. Deterministic results (available,
// missing binary, PID namespace mismatch, lingering off) are cached for the
// process lifetime; a timeout is cached only for unavailableTimeoutRetry so a
// transient loaded-host timeout can recover.
func Unavailable() string {
	unavailableMu.Lock()
	defer unavailableMu.Unlock()
	if unavailableDone && (unavailableRetry.IsZero() || unavailableNow().Before(unavailableRetry)) {
		return unavailableWhy
	}
	why, timedOut := probeFn()
	unavailableWhy = why
	unavailableDone = true
	if timedOut {
		unavailableRetry = unavailableNow().Add(unavailableTimeoutRetry)
	} else {
		unavailableRetry = time.Time{}
	}
	return why
}

// lingerMissing is why the user's systemd instance may stop under a scoped
// process, "" when lingering is on (BG176-01).
func lingerMissing() string {
	why, _ := lingerMissingProbe()
	return why
}

// lingerMissingProbe is lingerMissing plus whether it timed out. Without
// lingering the instance ends about 10 s after the user's last session (the
// last ssh logout), and every scope in it with it: processes that loomd
// started from crontab used to survive that, so they must not move into it.
func lingerMissingProbe() (string, bool) {
	bin, err := exec.LookPath("loginctl")
	if err != nil {
		return "没有 loginctl，无法确认 lingering", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() == context.DeadlineExceeded {
		return "loginctl 查询 lingering 超时", true
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "无法确认 lingering：" + firstLine(string(exit.Stderr), err.Error()), false
		}
		return "无法确认 lingering：" + err.Error(), false
	}
	if strings.TrimSpace(string(out)) != "yes" {
		return "没有开启 lingering（loginctl enable-linger 后可隔离）：最后一次登出后 systemd 用户实例会停止，scope 里的进程会被一起结束", false
	}
	return "", false
}

func firstLine(s, fallback string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// Wrap rewrites cmd to start in the systemd user scope unit; "" or why not.
// The caller has already checked Unavailable. systemd-run --scope moves
// itself into the scope and then execs the command, so the PID, process
// group, controlling terminal, environment and directory stay the
// command's own; argv[0] becomes the command's path.
func Wrap(cmd *exec.Cmd, unit string) string {
	if cmd.Err != nil {
		return cmd.Err.Error()
	}
	// Wrapping replaces cmd.Path with systemd-run. Preserve synchronous exec
	// failures for missing/non-executable paths: otherwise only the wrapper
	// starts and terminal creation incorrectly reports success.
	program := cmd.Path
	if !filepath.IsAbs(program) && cmd.Dir != "" {
		program = filepath.Join(cmd.Dir, program)
	}
	if _, err := exec.LookPath(program); err != nil {
		return err.Error() // leave cmd intact so Start returns its native error
	}
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		return "没有 systemd-run"
	}
	args := []string{bin, "--user", "--scope", "--quiet", "--collect", "--unit=" + unit, "--", cmd.Path}
	cmd.Args = append(args, cmd.Args[1:]...)
	cmd.Path = bin
	return ""
}

// Scope names start with the product name: systemctl --user and ps show them.
// Argo 1.0.9 and older used the prefix "loom-"; a terminal or task started by
// an older ptyd or runner keeps its scope (and so its name) until it ends,
// which is why recognising a scope accepts both prefixes.
const (
	prefix       = "argo"
	legacyPrefix = "loom"
)

// TerminalUnit is the scope of one ptyd terminal (FT57-03).
func TerminalUnit(id string) string { return prefix + "-term-" + id + ".scope" }

// IsTerminalUnit reports whether unit is the scope of terminal id, under the
// current name or the one a 1.0.9 ptyd gave it.
func IsTerminalUnit(unit, id string) bool {
	return unit == TerminalUnit(id) || unit == legacyPrefix+"-term-"+id+".scope"
}

// IsTerminalScopeUnit reports whether unit is any Argo/Loom terminal scope
// (`argo-term-*.scope` or `loom-term-*.scope`).
func IsTerminalScopeUnit(unit string) bool {
	if !strings.HasSuffix(unit, ".scope") {
		return false
	}
	body := strings.TrimSuffix(unit, ".scope")
	if id, ok := strings.CutPrefix(body, prefix+"-term-"); ok && id != "" {
		return true
	}
	if id, ok := strings.CutPrefix(body, legacyPrefix+"-term-"); ok && id != "" {
		return true
	}
	return false
}

// CurrentUnit returns this process's systemd scope/service unit name on Linux,
// or "" outside Linux or when no systemd cgroup is present.
func CurrentUnit() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	b, err := os.ReadFile(procDir + "/self/cgroup")
	if err != nil {
		return ""
	}
	_, cg, ok := SystemdCgroup(b)
	if !ok {
		return ""
	}
	return Unit(cg)
}

var (
	daemonScopeSeq   atomic.Uint64
	daemonScopeProbe = Unavailable
	daemonScopeWrap  = Wrap
)

// DaemonUnit returns a unique non-terminal user scope unit name for a detached
// Argo daemon process (distinct from argo-term-*, argo-task-*, and argo-runner-*).
func DaemonUnit(role string) string {
	now := time.Now().UnixNano()
	if now < 0 {
		now = 0
	}
	return fmt.Sprintf("%s-daemon-%s-%d-%d-%d.scope", prefix, role, os.Getpid(), now, daemonScopeSeq.Add(1))
}

// LeaveTerminalScope rewrites cmd to start in a dedicated non-terminal user
// scope when the current process is inside an argo-term-*/loom-term-* scope on
// Linux and systemd user scopes are available. When not in a terminal scope or
// when user scopes are unavailable, cmd is left unchanged.
func LeaveTerminalScope(cmd *exec.Cmd, role string) (unit, why string) {
	if runtime.GOOS != "linux" || !IsTerminalScopeUnit(CurrentUnit()) {
		return "", ""
	}
	if why = daemonScopeProbe(); why != "" {
		return "", why
	}
	unit = DaemonUnit(role)
	if why = daemonScopeWrap(cmd, unit); why != "" {
		return "", why
	}
	return unit, ""
}

// SystemdCgroup returns the systemd hierarchy line of a /proc/<pid>/cgroup
// file: hierarchy is "name=systemd" on cgroup v1 (hybrid included, where
// the 0:: line is "/") and "" on v2, path the cgroup path in it.
func SystemdCgroup(file []byte) (hierarchy, cgroup string, ok bool) {
	sc := bufio.NewScanner(bytes.NewReader(file))
	for sc.Scan() {
		// The path is the third field and may itself contain ':'.
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[1] == "name=systemd":
			return parts[1], parts[2], true
		case parts[0] == "0" && parts[1] == "" && parts[2] != "/":
			hierarchy, cgroup, ok = "", parts[2], true
		}
	}
	return hierarchy, cgroup, ok
}

// Unit is the last element of a cgroup path: the scope or service name.
func Unit(cgroup string) string { return path.Base(cgroup) }

// procDir is /proc; a test points it at a fixture tree with the same shape
// (<pid>/cgroup, self/mountinfo).
var procDir = "/proc"

// mountinfoTTL bounds how long the real host mountinfo is reused so one
// ports.Scan over many terminals does not read it once per terminal.
const mountinfoTTL = time.Second

var (
	mountinfoMu    sync.Mutex
	mountinfoAt    time.Time
	mountinfoBytes []byte
)

// readMountinfo returns this process's mountinfo through a short cache so one
// ports.Scan over many terminals does not read it once per terminal. Only the
// real /proc is cached; a custom/test procDir is always read directly so
// rewritten fixtures never see stale data. Errors are never cached.
func readMountinfo() ([]byte, error) {
	if procDir != "/proc" {
		return os.ReadFile(procDir + "/self/mountinfo")
	}
	mountinfoMu.Lock()
	defer mountinfoMu.Unlock()
	if !mountinfoAt.IsZero() && time.Since(mountinfoAt) < mountinfoTTL {
		return mountinfoBytes, nil
	}
	b, err := os.ReadFile(procDir + "/self/mountinfo")
	if err != nil {
		return nil, err
	}
	mountinfoAt, mountinfoBytes = time.Now(), b
	return b, nil
}

// UnitOf returns the systemd unit named by pid's cgroup, reading only
// /proc/<pid>/cgroup: no mountinfo and no cgroup.procs. ok is false when the
// process cannot be read or has no systemd cgroup unit.
func UnitOf(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/cgroup", procDir, pid))
	if err != nil {
		return "", false
	}
	_, cgroup, ok := SystemdCgroup(b)
	if !ok || cgroup == "" {
		return "", false
	}
	unit := Unit(cgroup)
	if unit == "" || unit == "/" || unit == "." {
		return "", false
	}
	return unit, true
}

// Members returns the unit pid's systemd cgroup is named after and every
// process in that cgroup (its cgroup.procs), adopted ones included. The
// cgroup directory is found through this process's mountinfo, so a mount
// point under a symlinked or escaped path is read where it really is.
func Members(pid int) (unit string, pids []int, err error) {
	b, err := os.ReadFile(fmt.Sprintf("%s/%d/cgroup", procDir, pid))
	if err != nil {
		return "", nil, err
	}
	hierarchy, cgroup, ok := SystemdCgroup(b)
	if !ok {
		return "", nil, fmt.Errorf("进程 %d 没有 systemd cgroup", pid)
	}
	mi, err := readMountinfo()
	if err != nil {
		return "", nil, err
	}
	dir, ok := cgroupDir(mi, hierarchy, cgroup)
	if !ok {
		return "", nil, fmt.Errorf("找不到 cgroup %s 的挂载点", cgroup)
	}
	procs, err := os.ReadFile(dir + "/cgroup.procs")
	if err != nil {
		return "", nil, err
	}
	for _, f := range strings.Fields(string(procs)) {
		if n, err := strconv.Atoi(f); err == nil && n > 0 {
			pids = append(pids, n)
		}
	}
	return Unit(cgroup), pids, nil
}

// cgroupDir maps a cgroup path to its directory: the mount of the systemd
// hierarchy (cgroup v1 with name=systemd in its super options, or cgroup2)
// whose root contains the path.
func cgroupDir(mountinfo []byte, hierarchy, cgroup string) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(mountinfo))
	for sc.Scan() {
		// id parent major:minor root mountpoint options [optional…] - fstype source super
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		if !ok {
			continue
		}
		f, g := strings.Fields(pre), strings.Fields(post)
		if len(f) < 5 || len(g) < 3 {
			continue
		}
		match := hierarchy == "" && g[0] == "cgroup2"
		if hierarchy != "" && g[0] == "cgroup" {
			for _, o := range strings.Split(g[2], ",") {
				match = match || o == hierarchy
			}
		}
		if !match {
			continue
		}
		root, mnt := unescape(f[3]), unescape(f[4])
		rel, ok := strings.CutPrefix(cgroup, strings.TrimSuffix(root, "/"))
		if !ok || rel != "" && rel[0] != '/' {
			continue
		}
		return mnt + rel, true
	}
	return "", false
}

// unescape undoes mountinfo's octal escapes (\040 space, \011 tab, \012
// newline, \134 backslash).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
