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

// Probe is why this host cannot start commands in user scopes, "" when it
// can: the manager's PID namespace, one empty scope, then lingering.
// Uncached; see Unavailable.
func Probe() string {
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		return "没有 systemd-run"
	}
	// The manager's PID namespace first: from another one a scope can "work"
	// by adopting whatever process of the user has our number on the host.
	if why := otherPIDNamespace(bin); why != "" {
		return why
	}
	// Then the scope: where there is no user manager (a container, the
	// tests) it fails at once, and loginctl, which can take long on a loaded
	// host, is not asked at all.
	out, err := exec.Command(bin, "--user", "--scope", "--quiet", "--collect", "--", "true").CombinedOutput()
	if err != nil {
		return "systemd 用户实例不可用：" + firstLine(string(out), err.Error())
	}
	return lingerMissing()
}

// otherPIDNamespace is why the user manager cannot be given this process's
// PIDs, "" when it can. systemd-run --scope (systemd 252) sends its own PID
// and the manager reads it in its own PID namespace: from inside another
// one (a container, a test sandbox) the scope fails with "Process … does
// not exist" or "is a kernel thread", or adopts whatever process of the
// user has that number on the host. A transient service started by the
// manager reports the manager's namespace without passing any PID.
func otherPIDNamespace(bin string) string {
	own, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return "读不到本进程的 PID 命名空间：" + err.Error()
	}
	out, err := exec.Command(bin, "--user", "--wait", "--pipe", "--quiet", "--collect", "--", "readlink", "/proc/self/ns/pid").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "systemd 用户实例不可用：" + firstLine(string(exit.Stderr), err.Error())
		}
		return "systemd 用户实例不可用：" + err.Error()
	}
	if theirs := strings.TrimSpace(string(out)); theirs != own {
		return "systemd 用户实例在另一个 PID 命名空间（" + theirs + "，本进程 " + own + "），进程号对不上，不能放进 scope"
	}
	return ""
}

// Unavailable is Probe once per process.
var Unavailable = sync.OnceValue(Probe)

// lingerMissing is why the user's systemd instance may stop under a scoped
// process, "" when lingering is on (BG176-01). Without lingering the
// instance ends about 10 s after the user's last session (the last ssh
// logout), and every scope in it with it: processes that loomd started from
// crontab used to survive that, so they must not move into it.
func lingerMissing() string {
	bin, err := exec.LookPath("loginctl")
	if err != nil {
		return "没有 loginctl，无法确认 lingering"
	}
	out, err := exec.Command(bin, "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "yes" {
		return "没有开启 lingering（loginctl enable-linger 后可隔离）：最后一次登出后 systemd 用户实例会停止，scope 里的进程会被一起结束"
	}
	return ""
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
	mi, err := os.ReadFile(procDir + "/self/mountinfo")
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
