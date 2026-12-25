//go:build darwin

package procid

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Supported reports that this platform can observe processes.
func Supported() bool { return true }

// Darwin's <sys/proc.h> status and <sys/proc_info.h> syscall constants.
// A process in SZOMB has exited but its parent has not reaped it yet; it must
// not count as alive.
const (
	statZombie           = 5
	procInfoCallPIDInfo  = 2    // PROC_INFO_CALL_PIDINFO
	procPIDVnodePathInfo = 9    // PROC_PIDVNODEPATHINFO
	procPIDPathInfo      = 11   // PROC_PIDPATHINFO
	pathMax              = 4096 // PROC_PIDPATHINFO_MAXSIZE
)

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
// environment buffer for a same-user process. Only the requested parts are
// allocated. Other users' processes are refused.
func procargs2(pid int, wantExec, wantArgv, wantEnv bool) (string, []string, []byte) {
	k, ok := kinfo(pid)
	if !ok || !sameUserKinfo(k) {
		return "", nil, nil
	}
	return procargs2Verified(pid, wantExec, wantArgv, wantEnv)
}

// procargs2Verified parses KERN_PROCARGS2 for a pid already verified as
// belonging to the current user.
func procargs2Verified(pid int, wantExec, wantArgv, wantEnv bool) (string, []string, []byte) {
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
	var execPath string
	if wantExec {
		execPath = string(rest[:n])
	}
	if !wantArgv && !wantEnv {
		return execPath, nil, nil
	}
	rest = rest[n+1:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	var argv []string
	if wantArgv {
		argv = make([]string, 0, argc)
	}
	parsed := 0
	for parsed < argc && len(rest) > 0 {
		n := bytes.IndexByte(rest, 0)
		if n < 0 {
			return "", nil, nil
		}
		if wantArgv {
			argv = append(argv, string(rest[:n]))
		}
		rest = rest[n+1:]
		parsed++
	}
	if parsed != argc {
		return "", nil, nil
	}
	var env []byte
	if wantEnv {
		// rest is sliced from non-nil b, preserving a non-nil empty slice when
		// no environment bytes follow argv.
		env = rest
	}
	return execPath, argv, env
}

func readEnvironment(pid int) ([]byte, bool) {
	_, _, raw := procargs2(pid, false, false, true)
	return raw, raw != nil
}

// Args returns argv without the environment.
func Args(pid int) []string {
	_, argv, _ := procargs2(pid, false, true, false)
	return argv
}

// Executable returns the kernel executable path from KERN_PROCARGS2,
// independent of argv[0].
func Executable(pid int) string {
	execPath, _, _ := procargs2(pid, true, false, false)
	if !filepath.IsAbs(execPath) {
		return ""
	}
	return filepath.Clean(execPath)
}

// StatMeta reads one same-user process without fetching KERN_PROCARGS2.
// Session is unavailable as a number on Darwin and stays 0; TPGID is the
// terminal foreground process group.
func StatMeta(pid int) (Info, bool) {
	k, ok := kinfo(pid)
	if !ok || !sameUserKinfo(k) {
		return Info{}, false
	}
	st := Info{
		PID:      pid,
		PPID:     int(k.Eproc.Ppid),
		PGID:     int(k.Eproc.Pgid),
		TPGID:    int(k.Eproc.Tpgid),
		UID:      k.Eproc.Ucred.Uid,
		Start:    startFromKinfo(k),
		Name:     comm(k),
		CPUTicks: k.Proc.P_uticks + k.Proc.P_sticks,
		Zombie:   k.Proc.P_stat == statZombie,
	}
	if k.Eproc.Tdev != -1 {
		st.TTY = uint64(uint32(k.Eproc.Tdev))
	}
	if st.Start == "" {
		return st, false
	}
	return st, true
}

// Stat reads one same-user process. Session is unavailable as a number on
// Darwin and stays 0; TPGID is the terminal foreground process group.
func Stat(pid int) (Info, bool) {
	st, ok := StatMeta(pid)
	if !ok {
		return st, false
	}
	_, st.Argv, _ = procargs2Verified(pid, false, true, false)
	return st, true
}

type procStartStamp struct {
	sec  int64
	usec int64
	str  string
}

// SnapshotProcesses combines one process-table snapshot with direct
// proc_info(PROC_PIDVNODEPATHINFO) cwd reads for every current-user process,
// verified against a single post-read kern.proc.all snapshot so a reused pid
// cannot inherit another process's directory.
func SnapshotProcesses(ctx context.Context) (Snapshot, error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return Snapshot{}, fmt.Errorf("无法读取进程列表：%w", err)
	}
	uid := uint32(os.Getuid())
	snap := Snapshot{Processes: make([]Info, 0, len(all)), Cwds: map[int]string{}}
	beforeStarts := make(map[int]procStartStamp, len(all))
	for i := range all {
		if err := ctx.Err(); err != nil {
			return snap, err
		}
		k := &all[i]
		if k.Proc.P_stat == statZombie || k.Eproc.Ucred.Uid != uid {
			continue
		}
		pid := int(k.Proc.P_pid)
		start := startFromKinfo(k)
		if pid <= 0 || start == "" {
			continue
		}
		info := Info{
			PID: pid, PPID: int(k.Eproc.Ppid), PGID: int(k.Eproc.Pgid), TPGID: int(k.Eproc.Tpgid),
			UID: uid, Start: start, Name: comm(k),
			TTY: uint64(uint32(k.Eproc.Tdev)), CPUTicks: k.Proc.P_uticks + k.Proc.P_sticks,
		}
		if k.Eproc.Tdev == -1 {
			info.TTY = 0
		}
		snap.Processes = append(snap.Processes, info)
		beforeStarts[pid] = procStartStamp{
			sec:  int64(k.Proc.P_starttime.Sec),
			usec: int64(k.Proc.P_starttime.Usec),
			str:  start,
		}
	}
	cwds, cwdErr := allCwds(ctx, snap.Processes)
	startOf := Start
	if afterAll, err := unix.SysctlKinfoProcSlice("kern.proc.all"); err == nil {
		afterStarts := make(map[int]procStartStamp, len(afterAll))
		for i := range afterAll {
			k := &afterAll[i]
			if k.Proc.P_stat == statZombie || k.Eproc.Ucred.Uid != uid {
				continue
			}
			pid := int(k.Proc.P_pid)
			if pid <= 0 {
				continue
			}
			afterStarts[pid] = procStartStamp{
				sec:  int64(k.Proc.P_starttime.Sec),
				usec: int64(k.Proc.P_starttime.Usec),
			}
		}
		startOf = func(pid int) string {
			after, ok := afterStarts[pid]
			if !ok {
				return ""
			}
			if before, ok := beforeStarts[pid]; ok && before.sec == after.sec && before.usec == after.usec {
				return before.str
			}
			return fmt.Sprintf("%d.%06d", after.sec, after.usec)
		}
	}
	return snap, mergeCwds(&snap, cwds, startOf, cwdErr)
}

// allCwds reads the working directory of each already-filtered same-user
// process via proc_info(PROC_PIDVNODEPATHINFO), reusing one stack buffer and
// deduplicating directory stat validation across processes sharing a cwd.
func allCwds(ctx context.Context, procs []Info) (map[int]string, error) {
	out := make(map[int]string, len(procs))
	validDirs := make(map[string]bool, 32)
	var buf [procPIDVnodePathInfoSize]byte
	for i := range procs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		pid := procs[i].PID
		clear(buf[vnodePathOffset : vnodePathOffset+vnodePathMaxLen])
		ret, errno := procInfo(procInfoCallPIDInfo, pid, procPIDVnodePathInfo, buf[:])
		dir := vnodeCwd(ret, errno, buf[:])
		if dir == "" {
			continue
		}
		ok, seen := validDirs[dir]
		if !seen {
			ok = validCwd(dir) != ""
			validDirs[dir] = ok
		}
		if ok {
			out[pid] = dir
		}
	}
	return out, nil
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

// StartedAtToken converts a Darwin start-time token (Start, Info.Start) to a
// wall-clock observation.
func StartedAtToken(start string) (time.Time, bool) {
	return Started(start)
}

func StartedAt(pid int) (time.Time, bool) {
	k, ok := kinfo(pid)
	if !ok || k.Proc.P_stat == statZombie {
		return time.Time{}, false
	}
	return time.Unix(int64(k.Proc.P_starttime.Sec), int64(k.Proc.P_starttime.Usec)*1000), true
}

var treeSnapshots = newTreeSnapshotCoordinator(scanTreeSnapshot)

// TakeTreeSnapshot builds a parent->children map using one KERN_PROC_ALL snapshot.
// Concurrent calls are coalesced in flight with batch-next semantics: a caller
// always receives a snapshot taken after it called, never a completed snapshot
// cached from an earlier call.
func TakeTreeSnapshot() TreeSnapshot {
	return treeSnapshots.take()
}

func scanTreeSnapshot() TreeSnapshot {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil || len(all) == 0 {
		return TreeSnapshot{}
	}
	pids := make([]int, 0, len(all))
	children := make(map[int][]int, len(all))
	for i := range all {
		pid := int(all[i].Proc.P_pid)
		if pid > 0 {
			pids = append(pids, pid)
		}
		ppid := int(all[i].Eproc.Ppid)
		if ppid > 0 {
			children[ppid] = append(children[ppid], pid)
		}
	}
	return TreeSnapshot{ok: true, pids: pids, children: children}
}

// Tree returns pid and every descendant, using one KERN_PROC_ALL snapshot.
func Tree(pid int) []int {
	if pid <= 0 {
		return nil
	}
	return TakeTreeSnapshot().Tree(pid)
}

func procVnodeCwd(pid int) string {
	var buf [procPIDVnodePathInfoSize]byte
	ret, errno := procInfo(procInfoCallPIDInfo, pid, procPIDVnodePathInfo, buf[:])
	cwd := vnodeCwd(ret, errno, buf[:])
	if cwd == "" {
		return ""
	}
	return validCwd(cwd)
}

// Cwd returns the process's current working directory via
// proc_info(PROC_PIDVNODEPATHINFO), fenced before and after by Start(pid) so
// other users' processes are refused and a reused pid cannot inherit an older
// process's directory.
func Cwd(pid int) string {
	start := Start(pid)
	if start == "" {
		return ""
	}
	cwd := procVnodeCwd(pid)
	if cwd == "" {
		return ""
	}
	if Start(pid) != start {
		return ""
	}
	return cwd
}

// FDs returns the paths of a process's open files. As with Cwd, this is
// scoped to confirmed same-user candidates and bounded.
func FDs(pid int) []string {
	_, _, fds, fdsOK, ok := ObserveFDs(pid)
	if !ok || !fdsOK {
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
	maxLsofBytes = 512 << 10
)

var readLsofFn = readLsof

// ObserveFDs returns the start identity, cwd and open files from one same-user
// observation. Process cwd is resolved independently via PROC_PIDVNODEPATHINFO
// so a transient lsof truncation or timeout still yields a valid cwd with
// fdsOK=false instead of dropping the whole observation.
func ObserveFDs(pid int) (start, cwd string, fds []string, fdsOK, ok bool) {
	start = Start(pid)
	if start == "" {
		return "", "", nil, false, false
	}
	cwd = procVnodeCwd(pid)
	lsofFDs, lsofCwd, err := readLsofFn(pid)
	if err == nil && cwd == "" {
		cwd = lsofCwd
	}
	if Start(pid) != start {
		return "", "", nil, false, false
	}
	if err != nil {
		if cwd != "" {
			return start, cwd, nil, false, true
		}
		return "", "", nil, false, false
	}
	return start, cwd, lsofFDs, true, true
}

// Observe returns the start identity, cwd and open files from one same-user
// observation.
func Observe(pid int) (start, cwd string, fds []string, ok bool) {
	start, cwd, fds, _, ok = ObserveFDs(pid)
	return start, cwd, fds, ok
}

var (
	lsofPathOnce sync.Once
	lsofPathVal  string
)

func lsofPath() string {
	lsofPathOnce.Do(func() {
		if info, err := os.Stat("/usr/sbin/lsof"); err == nil && !info.IsDir() {
			lsofPathVal = "/usr/sbin/lsof"
			return
		}
		lsofPathVal, _ = exec.LookPath("lsof")
	})
	return lsofPathVal
}

// HoldsLock checks this user and incarnation against the exclusively locked
// inode. Our lifetime locks are opened read-write (lsof access field "au").
// A process merely reading another installation's PID file must not match.
func HoldsLock(pid int, start string, f *os.File) bool {
	if start == "" || Start(pid) != start {
		return false
	}
	out, err := lsofOutput(pid, "-Ffa", "--", f.Name())
	if err != nil || !bytes.Contains(out, []byte("\nau\n")) {
		return false
	}
	want, err := f.Stat()
	if err != nil {
		return false
	}
	got, err := os.Stat(f.Name())
	return err == nil && os.SameFile(want, got) && Start(pid) == start
}

func lsofOutput(pid int, selectFiles ...string) ([]byte, error) {
	lsof := lsofPath()
	if lsof == "" {
		return nil, fmt.Errorf("lsof not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	args := append([]string{"-nP", "-a", "-p", strconv.Itoa(pid)}, selectFiles...)
	cmd := exec.CommandContext(ctx, lsof, args...)
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b, readErr := io.ReadAll(io.LimitReader(stdout, maxLsofBytes+1))
	if len(b) > maxLsofBytes {
		cancel()
		_ = cmd.Wait()
		return nil, fmt.Errorf("lsof output too large")
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return nil, waitErr
	}
	if readErr != nil {
		return nil, readErr
	}
	return b, nil
}

// readLsof parses lsof's -Ffn output: f<cwd or fd> followed by n<name>.
func readLsof(pid int) (fds []string, cwd string, err error) {
	b, err := lsofOutput(pid, "-d", "cwd,0-65535", "-Ffn")
	if err != nil {
		return nil, "", err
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

var statCwd = os.Stat

func validCwd(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	if info, err := statCwd(dir); err != nil || !info.IsDir() {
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
