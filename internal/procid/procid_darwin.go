//go:build darwin

package procid

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Supported reports that this platform can observe processes.
func Supported() bool { return true }

// Darwin's <sys/proc.h> status. A process in SZOMB has exited but its parent
// has not reaped it yet; it must not count as alive.
const statZombie = 5

func kinfo(pid int) (*unix.KinfoProc, bool) {
	if pid <= 0 {
		return nil, false
	}
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k == nil {
		return nil, false
	}
	return k, true
}

func startFromKinfo(k *unix.KinfoProc) string {
	if k == nil || k.Proc.P_stat == statZombie {
		return ""
	}
	return fmt.Sprintf("%d.%06d", k.Proc.P_starttime.Sec, k.Proc.P_starttime.Usec)
}

func sameUserKinfo(k *unix.KinfoProc) bool {
	return k != nil && sameUser(k.Eproc.Ucred.Uid)
}

func comm(k *unix.KinfoProc) string {
	if k == nil {
		return ""
	}
	b := k.Proc.P_comm[:]
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// Start returns the process start time with microsecond precision. The pair
// (pid, start) changes when a pid is reused.
func Start(pid int) string {
	k, ok := kinfo(pid)
	if !ok || !sameUserKinfo(k) {
		return ""
	}
	return startFromKinfo(k)
}

// UID returns the process's real uid.
func UID(pid int) (uint32, bool) {
	k, ok := kinfo(pid)
	if !ok {
		return 0, false
	}
	return k.Eproc.Ucred.Uid, true
}

// procargs2 returns the kernel executable path, argv and the remaining raw
// environment buffer. Only Env selects environment keys; Args and Executable
// discard the buffer. Other users' processes are refused.
func procargs2(pid int) (string, []string, []byte) {
	k, ok := kinfo(pid)
	if !ok || !sameUserKinfo(k) {
		return "", nil, nil
	}
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 4 || len(b) > 1<<20 {
		return "", nil, nil
	}
	argc := int(int32(binary.LittleEndian.Uint32(b[:4])))
	if argc < 0 || argc > 4096 {
		return "", nil, nil
	}
	rest := b[4:]
	// The executable path comes first, then zero padding, then argv.
	n := bytes.IndexByte(rest, 0)
	if n < 0 {
		return "", nil, nil
	}
	exec := string(rest[:n])
	rest = rest[n+1:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	argv := make([]string, 0, argc)
	for len(argv) < argc && len(rest) > 0 {
		n := bytes.IndexByte(rest, 0)
		if n < 0 {
			return "", nil, nil
		}
		argv = append(argv, string(rest[:n]))
		rest = rest[n+1:]
	}
	if len(argv) != argc {
		return "", nil, nil
	}
	return exec, argv, rest
}

func readEnvironment(pid int) ([]byte, bool) {
	_, _, raw := procargs2(pid)
	return raw, raw != nil
}

// Args returns argv without the environment.
func Args(pid int) []string {
	_, argv, _ := procargs2(pid)
	return argv
}

// Executable returns the kernel executable path from KERN_PROCARGS2,
// independent of argv[0].
func Executable(pid int) string {
	exec, _, _ := procargs2(pid)
	if !filepath.IsAbs(exec) {
		return ""
	}
	return filepath.Clean(exec)
}

// Stat reads one same-user process. Session is unavailable as a number on
// Darwin and stays 0; TPGID is the terminal foreground process group.
func Stat(pid int) (Info, bool) {
	k, ok := kinfo(pid)
	if !ok || !sameUserKinfo(k) {
		return Info{}, false
	}
	st := Info{
		PID:   pid,
		PPID:  int(k.Eproc.Ppid),
		PGID:  int(k.Eproc.Pgid),
		TPGID: int(k.Eproc.Tpgid),
		UID:   k.Eproc.Ucred.Uid,
		Start: startFromKinfo(k),
		Name:  comm(k),
		Argv:  Args(pid),
	}
	if k.Eproc.Tdev != -1 {
		st.TTY = uint64(uint32(k.Eproc.Tdev))
	}
	st.CPUTicks = k.Proc.P_uticks + k.Proc.P_sticks
	st.Zombie = k.Proc.P_stat == statZombie
	return st, st.Start != ""
}

// SnapshotProcesses combines one process-table snapshot with one bounded lsof
// listing of every current-user cwd. Reading a cwd per process would start one
// lsof per pid; here it is a single process with one deadline, and each cwd is
// tied to the start identity read before it.
func SnapshotProcesses(ctx context.Context) (Snapshot, error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return Snapshot{}, fmt.Errorf("无法读取进程列表：%w", err)
	}
	uid := uint32(os.Getuid())
	snap := Snapshot{Processes: make([]Info, 0, len(all)), Cwds: map[int]string{}}
	var scanErr error
	for i := range all {
		if err := ctx.Err(); err != nil {
			return snap, err
		}
		k := &all[i]
		if k.Proc.P_stat == statZombie || k.Eproc.Ucred.Uid != uid {
			continue
		}
		pid := int(k.Proc.P_pid)
		info := Info{
			PID: pid, PPID: int(k.Eproc.Ppid), PGID: int(k.Eproc.Pgid), TPGID: int(k.Eproc.Tpgid),
			UID: uid, Start: startFromKinfo(k), Name: comm(k),
			TTY: uint64(uint32(k.Eproc.Tdev)), CPUTicks: k.Proc.P_uticks + k.Proc.P_sticks,
		}
		if k.Eproc.Tdev == -1 {
			info.TTY = 0
		}
		if pid <= 0 || info.Start == "" {
			continue
		}
		snap.Processes = append(snap.Processes, info)
	}
	cwds, cwdErr := allCwds(ctx)
	// A partial lsof read keeps the cwds it did return: a known Agent stays
	// visible (and refuses removal) while the error still marks the rest of
	// the table unknown. Returning an empty Snapshot here would hide it.
	scanErr = errors.Join(scanErr, mergeCwds(&snap, cwds, Start, cwdErr))
	return snap, scanErr
}

// allCwds reads every current-user process's working directory with one
// bounded lsof invocation (-d cwd selects the directory handle).
func allCwds(ctx context.Context) (map[int]string, error) {
	lsof := lsofPath()
	if lsof == "" {
		return nil, fmt.Errorf("找不到 lsof，无法读取进程的工作目录")
	}
	ctx, cancel := context.WithTimeout(ctx, lsofTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, lsof, "-nP", "-a", "-d", "cwd", "-u", strconv.Itoa(os.Getuid()), "-Fpn")
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b, readErr := io.ReadAll(io.LimitReader(stdout, maxLsofBytes+1))
	truncated := len(b) > maxLsofBytes
	if truncated {
		// Stop lsof instead of letting it block on a full pipe, but keep the
		// complete records already read.
		b = b[:maxLsofBytes]
		cancel()
	}
	if truncated || readErr != nil {
		// We stopped reading mid-line; a truncated path must not be guessed.
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			b = b[:i+1]
		} else {
			b = nil
		}
	}
	var errs []error
	if truncated {
		errs = append(errs, fmt.Errorf("lsof 输出过大，只读取了前面能读到的进程"))
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		errs = append(errs, waitErr)
	}
	if readErr != nil {
		errs = append(errs, readErr)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		errs = append(errs, ctxErr)
	}
	out := map[int]string{}
	for pid, dir := range parseLsofCwds(b) {
		if cwd := validCwd(dir); cwd != "" {
			out[pid] = cwd
		}
	}
	return out, errors.Join(errs...)
}

// StartedAt is when the process started.
// Started is when a process with this start identity (Start) started.
func Started(start string) (time.Time, bool) {
	sec, usec, ok := strings.Cut(start, ".")
	s, err1 := strconv.ParseInt(sec, 10, 64)
	u, err2 := strconv.ParseInt(usec, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		return time.Time{}, false
	}
	return time.Unix(s, u*1000), true
}

func StartedAt(pid int) (time.Time, bool) {
	k, ok := kinfo(pid)
	if !ok || k.Proc.P_stat == statZombie {
		return time.Time{}, false
	}
	return time.Unix(int64(k.Proc.P_starttime.Sec), int64(k.Proc.P_starttime.Usec)*1000), true
}

// Tree returns pid and every descendant, using one KERN_PROC_ALL snapshot.
func Tree(pid int) []int {
	if pid <= 0 {
		return nil
	}
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil || len(all) == 0 {
		return nil
	}
	children := make(map[int][]int, len(all))
	for i := range all {
		children[int(all[i].Eproc.Ppid)] = append(children[int(all[i].Eproc.Ppid)], int(all[i].Proc.P_pid))
	}
	seen := map[int]bool{}
	queue := []int{pid}
	var out []int
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if p <= 0 || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		queue = append(queue, children[p]...)
	}
	return out
}

// Cwd returns the process's current working directory. Darwin has no
// /proc/<pid>/cwd; lsof is used only after the pid has been confirmed as a
// same-user candidate.
func Cwd(pid int) string {
	_, _, cwd, ok := observe(pid)
	if !ok {
		return ""
	}
	return cwd
}

// FDs returns the paths of a process's open files. As with Cwd, this is
// scoped to confirmed same-user candidates and bounded.
func FDs(pid int) []string {
	_, fds, _, ok := observe(pid)
	if !ok {
		return nil
	}
	out := make([]string, len(fds))
	copy(out, fds)
	return out
}

// Zombie reports whether the process has exited but has not been reaped.
func Zombie(pid int) bool {
	k, ok := kinfo(pid)
	return ok && k.Proc.P_stat == statZombie
}

const (
	lsofTimeout  = 2 * time.Second
	maxLsofBytes = 256 << 10
)

// observe runs one lsof and returns cwd and all open paths together, then
// rechecks the start identity so a recycled pid cannot be associated with
// another process's files. Manual-session detection calls Observe once per
// candidate, so cwd and fds share one process-table read.
func observe(pid int) (start string, fds []string, cwd string, ok bool) {
	start = Start(pid)
	if start == "" {
		return "", nil, "", false
	}
	k, found := kinfo(pid)
	if !found || !sameUserKinfo(k) {
		return "", nil, "", false
	}
	fds, cwd, err := readLsof(pid)
	if err != nil {
		return "", nil, "", false
	}
	if Start(pid) != start {
		return "", nil, "", false
	}
	return start, fds, cwd, true
}

// Observe returns the start identity, cwd and open files from one same-user
// observation.
func Observe(pid int) (start, cwd string, fds []string, ok bool) {
	start, fds, cwd, ok = observe(pid)
	return start, cwd, fds, ok
}

func lsofPath() string {
	if info, err := os.Stat("/usr/sbin/lsof"); err == nil && !info.IsDir() {
		return "/usr/sbin/lsof"
	}
	path, _ := exec.LookPath("lsof")
	return path
}

// readLsof parses lsof's -Ffn output: f<cwd or fd> followed by n<name>.
func readLsof(pid int) (fds []string, cwd string, err error) {
	lsof := lsofPath()
	if lsof == "" {
		return nil, "", fmt.Errorf("lsof not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, lsof, "-nP", "-p", strconv.Itoa(pid), "-Ffn")
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", err
	}
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	b, readErr := io.ReadAll(io.LimitReader(stdout, maxLsofBytes+1))
	if len(b) > maxLsofBytes {
		cancel()
		_ = cmd.Wait()
		return nil, "", fmt.Errorf("lsof output too large")
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return nil, "", waitErr
	}
	if readErr != nil {
		return nil, "", readErr
	}
	seen := map[string]bool{}
	fd := ""
	for _, line := range strings.Split(string(b), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'f':
			fd = line[1:]
		case 'n':
			name := line[1:]
			if name == "" {
				continue
			}
			if fd == "cwd" {
				cwd = name
			}
			if !seen[name] {
				seen[name] = true
				fds = append(fds, name)
			}
		}
	}
	return fds, validCwd(cwd), nil
}

func validCwd(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// ImagePath is the file the process runs as the kernel resolved it
// (proc_pidpath on its text vnode), not the path it was started by: Argo
// starts its components through ~/.local/bin/loomd, a link that an upgrade
// points at another build, so that spelling names the new build for a
// process still running the old one (BG60-03). Identity records keep
// using Executable, the spelling older builds recorded too.
func ImagePath(pid int) string {
	if k, ok := kinfo(pid); !ok || !sameUserKinfo(k) {
		return ""
	}
	const (
		procInfoCallPIDInfo = 2    // PROC_INFO_CALL_PIDINFO
		procPIDPathInfo     = 11   // PROC_PIDPATHINFO
		pathMax             = 4096 // PROC_PIDPATHINFO_MAXSIZE
	)
	buf := make([]byte, pathMax)
	ret, errno := procInfo(procInfoCallPIDInfo, pid, procPIDPathInfo, buf)
	return pidPath(ret, errno, buf)
}

// procInfo is the proc_info system call (a var so a test can stand in).
var procInfo = func(call, pid, flavor int, buf []byte) (uintptr, syscall.Errno) {
	ret, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, uintptr(call), uintptr(pid), uintptr(flavor), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return ret, errno
}

// PIDs, PIDsBetween, Exists, LastPID and Read are not implemented on Darwin:
// incremental process observation remains unsupported for existing callers.
// SnapshotProcesses is the bounded full read for worktree occupancy.
type Listing struct {
	PIDs []int
	Step int64
}

func PIDs() (Listing, bool)                     { return Listing{}, false }
func PIDsBetween(int, int, int64) ([]int, bool) { return nil, false }
func Exists(int) bool                           { return false }
func LastPID() (int, bool)                      { return 0, false }
func Read(int, func(Info) bool) (Info, bool)    { return Info{}, false }
