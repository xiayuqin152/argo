//go:build linux

package procid

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Supported reports that this platform can observe processes.
func Supported() bool { return true }

// statFields returns the fields after the command name and the name itself.
// /proc/<pid>/stat is "pid (comm) state ppid pgrp session tty_nr tpgid ...";
// comm may contain spaces and parentheses, so parsing starts after the last
// ')'.
func statFields(pid int) ([]string, string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil, "", false
	}
	text := string(b)
	open := strings.IndexByte(text, '(')
	close := strings.LastIndexByte(text, ')')
	if open < 0 || close <= open || close+1 >= len(text) {
		return nil, "", false
	}
	return strings.Fields(text[close+1:]), text[open+1 : close], true
}

func startLinux(pid int) (string, bool) {
	fields, _, ok := statFields(pid)
	if !ok || len(fields) <= 19 {
		return "", false
	}
	// A zombie has exited; its pid/start token must not keep it "alive" for
	// liveness, ownership or orphan-reaping decisions.
	if fields[0] == "Z" || fields[0] == "X" {
		return "", false
	}
	return fields[19], true
}

// Start returns the kernel start-time token used to distinguish pid reuse.
func Start(pid int) string {
	if !owned(pid) {
		return ""
	}
	s, _ := startLinux(pid)
	return s
}

// Called only inside Env's same-user/start-identity fence.
func readEnvironment(pid int) ([]byte, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	return b, err == nil
}

// StartedAt observes the process start on the wall clock with tick precision,
// for comparisons with file birth times and transcript events. It is not a
// persistent identity: readers independently observe the wall/boot clock offset.
// USER_HZ is 100 on every Linux ABI.
func StartedAt(pid int) (time.Time, bool) {
	start, ok := startLinux(pid)
	if !ok {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	boot, err := bootInstant()
	if err != nil {
		return time.Time{}, false
	}
	return boot.Add(time.Duration(ticks) * time.Second / 100), true
}

// bootInstant is when the machine booted by the wall clock: now minus the
// reading of CLOCK_BOOTTIME, the clock a start identity counts ticks of. It is
// used only for wall-clock observations. Persistent identities use Started's
// kernel-reported boot epoch instead.
//
// /proc/stat's btime is the same instant cut to whole seconds, which puts every
// start up to a second early: a file created just before a process started
// would read as created after it.
var bootInstant = sync.OnceValues(func() (time.Time, error) {
	now := time.Now().Round(0)
	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &up); err != nil {
		return time.Time{}, err
	}
	return now.Add(-time.Duration(up.Nano())), nil
})

var bootTime = sync.OnceValues(func() (int64, error) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			return strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
		}
	}
	return 0, errors.New("no btime in /proc/stat")
})

// Started is the stable absolute identity of a start token (Start, Info.Start).
// The kernel's btime and the exact tick token are identical across readers and
// daemon restarts; btime also distinguishes tokens from different boots. Its
// whole-second boot epoch is unsuitable for file birth comparisons: use
// StartedAt for those observations.
func Started(start string) (time.Time, bool) {
	ticks, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	boot, err := bootTime()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(boot, ticks*int64(time.Second)/100), true
}

// Executable returns the kernel's executable path, independent of argv[0].
// A binary replaced by an upgrade reports " (deleted)"; the path is still
// the running file's identity, so the suffix is removed for comparison.
func Executable(pid int) string {
	if pid <= 0 || !owned(pid) {
		return ""
	}
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return ""
	}
	path = strings.TrimSuffix(path, " (deleted)")
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// ImagePath is the file the process runs; on Linux the kernel already
// resolves /proc/<pid>/exe, so it is Executable.
func ImagePath(pid int) string { return Executable(pid) }

// Args returns argv without the environment. It reads /proc/<pid>/cmdline.
func Args(pid int) []string {
	if !owned(pid) {
		return nil
	}
	path := fmt.Sprintf("/proc/%d/cmdline", pid)
	// A freshly exec'd process can expose an empty cmdline for a moment even
	// though Start has returned: identity checks (loomd serve --local verifies
	// the pid it just spawned) must not read that as "this is not loomd".
	// Retry briefly while the pid exists; a gone process returns at once.
	for attempt := 0; attempt < 20; attempt++ {
		b, err := os.ReadFile(path)
		if err == nil {
			raw := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
			if len(raw) > 0 && raw[0] != "" {
				return raw
			}
		} else if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil
}

// UID returns the process's real uid from /proc/<pid>/status.
func UID(pid int) (uint32, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if !strings.HasPrefix(line, "Uid:") {
				continue
			}
			f := strings.Fields(line)
			if len(f) >= 2 {
				if n, err := strconv.ParseUint(f[1], 10, 32); err == nil {
					return uint32(n), true
				}
			}
		}
	}
	// procfs normally exposes the owner; this is only a fallback for a
	// platform with status hidden.
	info, statErr := os.Stat(fmt.Sprintf("/proc/%d", pid))
	if statErr != nil {
		return 0, false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Uid, true
	}
	return 0, false
}

// Stat reads one process. Other users' command lines are never returned.
func Stat(pid int) (Info, bool) {
	if pid <= 0 {
		return Info{}, false
	}
	fields, name, ok := statFields(pid)
	if !ok || len(fields) < 6 {
		return Info{}, false
	}
	uid, ok := UID(pid)
	if !ok || !sameUser(uid) {
		return Info{}, false
	}
	st := Info{PID: pid, Name: name, UID: uid}
	st.PPID, _ = strconv.Atoi(fields[1])
	st.PGID, _ = strconv.Atoi(fields[2])
	st.Session, _ = strconv.Atoi(fields[3])
	st.TPGID, _ = strconv.Atoi(fields[5])
	st.TTY = statUint(fields, 4)
	st.CPUTicks = statUint(fields, 11) + statUint(fields, 12)
	st.Zombie = fields[0] == "Z" || fields[0] == "X"
	if len(fields) > 19 && !st.Zombie {
		st.Start = fields[19]
	}
	st.Argv = Args(pid)
	return st, st.Start != ""
}

// statUint reads one numeric field of /proc/<pid>/stat; a missing or
// unparsable field is 0.
func statUint(fields []string, i int) uint64 {
	if i < 0 || i >= len(fields) {
		return 0
	}
	v, _ := strconv.ParseUint(fields[i], 10, 64)
	return v
}

// Tree returns pid and every descendant. It follows every thread's children
// file, because a process can be forked by a non-leader thread.
func Tree(pid int) []int {
	if pid <= 0 {
		return nil
	}
	seen := map[int]bool{}
	queue := []int{pid}
	var out []int
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", p))
		if err != nil {
			continue
		}
		for _, thread := range threads {
			b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/children", p, thread.Name()))
			if err != nil {
				continue
			}
			for _, field := range strings.Fields(string(b)) {
				if n, err := strconv.Atoi(field); err == nil {
					queue = append(queue, n)
				}
			}
		}
	}
	return out
}

func owned(pid int) bool {
	uid, ok := UID(pid)
	return ok && sameUser(uid)
}

// Cwd returns the process's current working directory, never a removed or
// non-directory path.
func Cwd(pid int) string {
	if pid <= 0 || !owned(pid) {
		return ""
	}
	dir, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil || !filepath.IsAbs(dir) {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// FDs returns the paths of a process's open descriptors. Errors are ordinary:
// a process can exit between scans.
func FDs(pid int) []string {
	if pid <= 0 || !owned(pid) {
		return nil
	}
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		path, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, entry.Name()))
		if err == nil && path != "" {
			out = append(out, path)
		}
	}
	return out
}

// Observe returns the start identity, cwd and open files for one same-user
// process. The start is rechecked after cwd/fds are read so callers can tie
// every returned value to the same process incarnation.
func Observe(pid int) (start, cwd string, fds []string, ok bool) {
	if pid <= 0 {
		return "", "", nil, false
	}
	st, ok := Stat(pid)
	if !ok {
		return "", "", nil, false
	}
	cwd, fds = Cwd(pid), FDs(pid)
	if Start(pid) != st.Start {
		return "", "", nil, false
	}
	return st.Start, cwd, fds, true
}

// Zombie reports whether the process has exited but has not been reaped.
func Zombie(pid int) bool {
	fields, _, ok := statFields(pid)
	return ok && len(fields) > 0 && (fields[0] == "Z" || fields[0] == "X")
}

// Listing is one read of the process ids in /proc, of every user.
type Listing struct {
	PIDs []int
	// Step is an entry's directory position minus its pid, when every entry
	// of a full listing agreed on it (Linux's TGID_OFFSET); 0 when it is
	// unknown. With it, PIDsBetween reads one range of /proc.
	Step int64
}

// PIDs lists every process id in /proc.
func PIDs() (Listing, bool) {
	var l Listing
	var prevOff int64 = -1
	uniform := true
	ok := readProcDir(0, 64<<10, func(pid int, off int64) bool {
		if prevOff >= 0 {
			// prevOff is the position of this entry: the d_off of the one
			// before it.
			if step := prevOff - int64(pid); l.Step == 0 {
				l.Step = step
			} else if step != l.Step {
				uniform = false
			}
		}
		prevOff = off
		l.PIDs = append(l.PIDs, pid)
		return true
	})
	if !uniform || l.Step <= 0 {
		l.Step = 0
	}
	return l, ok
}

// PIDsBetween lists the process ids in (min, max], starting the directory
// read at min's position (step from a full listing) and stopping past max.
// Linux allocates pids cyclically, so with min and max two readings of
// LastPID, and no wrap in between, these are every process started since.
func PIDsBetween(min, max int, step int64) ([]int, bool) {
	if step <= 0 || min < 0 || max < min {
		return nil, false
	}
	var out []int
	ok := readProcDir(int64(min)+1+step, 4<<10, func(pid int, _ int64) bool {
		if pid > max {
			return false
		}
		if pid > min {
			out = append(out, pid)
		}
		return true
	})
	return out, ok
}

// LastPID is the id the kernel allocated last, to a process or a thread
// (the last field of /proc/loadavg).
func LastPID() (int, bool) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) < 5 {
		return 0, false
	}
	pid, err := strconv.Atoi(f[4])
	return pid, err == nil && pid > 0
}

// readProcDir visits the numeric entries of /proc from directory position
// pos (0: the start), with each entry's d_off, until visit returns false. The
// kernel fills each read of size bytes, so a short visit wants a small one.
func readProcDir(pos int64, size int, visit func(pid int, off int64) bool) bool {
	fd, err := syscall.Open("/proc", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer syscall.Close(fd)
	if pos > 0 {
		if _, err := syscall.Seek(fd, pos, io.SeekStart); err != nil {
			return false
		}
	}
	buf := make([]byte, size)
	for {
		n, err := syscall.Getdents(fd, buf)
		if err != nil {
			return false
		}
		if n <= 0 {
			return true
		}
		// struct linux_dirent64: ino u64, off s64, reclen u16, type u8, name.
		for b := buf[:n]; len(b) >= 19; {
			reclen := int(binary.NativeEndian.Uint16(b[16:18]))
			if reclen < 19 || reclen > len(b) {
				return false
			}
			off := int64(binary.NativeEndian.Uint64(b[8:16]))
			name := b[19:reclen]
			if i := bytes.IndexByte(name, 0); i >= 0 {
				name = name[:i]
			}
			if pid, err := strconv.Atoi(string(name)); err == nil && pid > 0 && !visit(pid, off) {
				return true
			}
			b = b[reclen:]
		}
	}
}

// Exists reports that /proc has an entry for pid, of any user, a zombie
// included: one stat, for a caller that already knows which process the pid
// is and only asks whether it is still there.
func Exists(pid int) bool {
	var st syscall.Stat_t
	return pid > 0 && syscall.Stat("/proc/"+strconv.Itoa(pid), &st) == nil
}

// Read observes one process for a caller that keeps its own process table.
// Ownership comes from the /proc/<pid> directory before anything else is
// read: another user's process costs one stat and returns only its pid and
// uid. For the current user's live process it reads the stat fields and, when
// withArgv accepts them (it may compare the name and start with an earlier
// read), argv. ok is false for a process that is gone or a zombie.
func Read(pid int, withArgv func(Info) bool) (Info, bool) {
	dir := "/proc/" + strconv.Itoa(pid)
	var st syscall.Stat_t
	if pid <= 0 || syscall.Stat(dir, &st) != nil {
		return Info{}, false
	}
	p := Info{PID: pid, UID: st.Uid}
	if !sameUser(st.Uid) {
		return p, true
	}
	var buf [1024]byte
	fd, err := syscall.Open(dir+"/stat", syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return Info{}, false
	}
	n, err := syscall.Read(fd, buf[:])
	syscall.Close(fd)
	if err != nil || n <= 0 {
		return Info{}, false
	}
	text := string(buf[:n])
	open, close := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
	if open < 0 || close <= open || close+1 >= len(text) {
		return Info{}, false
	}
	fields := strings.Fields(text[close+1:])
	if len(fields) <= 19 || fields[0] == "Z" || fields[0] == "X" {
		return Info{}, false
	}
	p.Name, p.Start = text[open+1:close], fields[19]
	p.PPID, _ = strconv.Atoi(fields[1])
	p.PGID, _ = strconv.Atoi(fields[2])
	p.Session, _ = strconv.Atoi(fields[3])
	p.TPGID, _ = strconv.Atoi(fields[5])
	p.TTY = statUint(fields, 4)
	p.CPUTicks = statUint(fields, 11) + statUint(fields, 12)
	if withArgv != nil && withArgv(p) {
		if b, err := os.ReadFile(dir + "/cmdline"); err == nil {
			if raw := strings.TrimRight(string(b), "\x00"); raw != "" {
				p.Argv = strings.Split(raw, "\x00")
			}
		}
	}
	return p, true
}

// SnapshotProcesses lists this user's live processes with their working
// directories. Every cwd is tied to the start identity read before it, so a
// pid reused mid-scan is dropped rather than attributed to another process.
func SnapshotProcesses(ctx context.Context) (Snapshot, error) {
	listing, ok := PIDs()
	if !ok {
		return Snapshot{}, errors.New("无法读取进程列表")
	}
	uid := uint32(os.Getuid())
	snap := Snapshot{Processes: make([]Info, 0, 64), Cwds: make(map[int]string, len(listing.PIDs))}
	var scanErr error
	for _, pid := range listing.PIDs {
		if err := ctx.Err(); err != nil {
			return snap, errors.Join(scanErr, err)
		}
		info, ok := Read(pid, nil)
		if !ok || info.UID != uid || info.Start == "" {
			continue
		}
		// Keep parent metadata even when its cwd is unreadable: descendant
		// attribution and Argo-terminal exclusion still need the parent chain.
		snap.Processes = append(snap.Processes, info)
		cwd, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
		if Start(pid) != info.Start {
			continue
		}
		if err != nil || !filepath.IsAbs(cwd) {
			if scanErr == nil {
				scanErr = fmt.Errorf("无法读取进程 %d 的工作目录", pid)
			}
			continue
		}
		snap.Cwds[pid] = cwd
	}
	return snap, scanErr
}
