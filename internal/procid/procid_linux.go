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

type procStat struct {
	comm     []byte
	zombie   bool
	ppid     int
	pgid     int
	session  int
	tty      uint64
	tpgid    int
	cpuTicks uint64
	start    []byte
	fields   int
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func openReadOnly(path string, flags int) (int, error) {
	for {
		fd, err := syscall.Open(path, flags, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func readOnce(fd int, buf []byte) (int, error) {
	for {
		n, err := syscall.Read(fd, buf)
		if err != syscall.EINTR {
			return n, err
		}
	}
}

func parseIntBytes(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	neg := false
	if b[0] == '-' {
		neg = true
		b = b[1:]
	} else if b[0] == '+' {
		b = b[1:]
	}
	if len(b) == 0 {
		return 0
	}
	const maxInt = ^uint(0) >> 1
	cutoff := maxInt
	if neg {
		cutoff = maxInt + 1
	}
	var n uint
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0
		}
		d := uint(c - '0')
		if n > (cutoff-d)/10 {
			return 0
		}
		n = n*10 + d
	}
	if neg {
		return -int(n)
	}
	return int(n)
}

func parseUintBytes(b []byte) uint64 {
	if len(b) == 0 {
		return 0
	}
	const maxUint64 = ^uint64(0)
	var n uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0
		}
		d := uint64(c - '0')
		if n > (maxUint64-d)/10 {
			return 0
		}
		n = n*10 + d
	}
	return n
}

func parseUint32Bytes(b []byte) (uint32, bool) {
	if len(b) == 0 {
		return 0, false
	}
	const maxUint32 = ^uint32(0)
	var n uint32
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint32(c - '0')
		if n > (maxUint32-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func parsePositivePIDBytes(name []byte) (int, bool) {
	if len(name) == 0 || name[0] < '0' || name[0] > '9' {
		return 0, false
	}
	const maxInt = ^uint(0) >> 1
	var n uint
	for _, c := range name {
		if c == 0 {
			break
		}
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint(c - '0')
		if n > (maxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	if n == 0 {
		return 0, false
	}
	return int(n), true
}

// parseProcStat parses /proc/<pid>/stat: "pid (comm) state ppid pgrp session tty_nr tpgid ...";
// comm may contain spaces and parentheses, so parsing starts after the last ')'.
// Only ASCII-space-delimited fields 0..19 are walked.
func parseProcStat(b []byte) (procStat, bool) {
	open := bytes.IndexByte(b, '(')
	close := bytes.LastIndexByte(b, ')')
	if open < 0 || close <= open || close+1 >= len(b) {
		return procStat{}, false
	}
	ps := procStat{comm: b[open+1 : close]}
	rest := b[close+1:]
	i := 0
	for field := 0; field <= 19; field++ {
		for i < len(rest) && isASCIISpace(rest[i]) {
			i++
		}
		if i >= len(rest) {
			break
		}
		start := i
		for i < len(rest) && !isASCIISpace(rest[i]) {
			i++
		}
		tok := rest[start:i]
		switch field {
		case 0:
			ps.zombie = len(tok) == 1 && (tok[0] == 'Z' || tok[0] == 'X' || tok[0] == 'x')
		case 1:
			ps.ppid = parseIntBytes(tok)
		case 2:
			ps.pgid = parseIntBytes(tok)
		case 3:
			ps.session = parseIntBytes(tok)
		case 4:
			ps.tty = parseUintBytes(tok)
		case 5:
			ps.tpgid = parseIntBytes(tok)
		case 11:
			ps.cpuTicks += parseUintBytes(tok)
		case 12:
			ps.cpuTicks += parseUintBytes(tok)
		case 19:
			ps.start = tok
		}
		ps.fields = field + 1
	}
	return ps, true
}

// readProcFileRaw reads a procfs file via raw open/read/close syscalls without
// registering the descriptor with Go's netpoller (avoiding epoll_ctl EPERM).
// When the file fits in scratch, the returned slice aliases scratch.
func readProcFileRaw(path string, scratch []byte, maxBytes int) ([]byte, error) {
	fd, err := openReadOnly(path, syscall.O_RDONLY|syscall.O_CLOEXEC)
	if err != nil {
		return nil, err
	}
	n, err := readOnce(fd, scratch)
	if err != nil {
		syscall.Close(fd)
		return nil, err
	}
	if n < len(scratch) {
		syscall.Close(fd)
		return scratch[:n], nil
	}
	out := make([]byte, n, n*2)
	copy(out, scratch[:n])
	for len(out) < maxBytes {
		m, rerr := readOnce(fd, scratch)
		if m > 0 {
			if len(out)+m > maxBytes {
				m = maxBytes - len(out)
			}
			out = append(out, scratch[:m]...)
		}
		if rerr != nil {
			syscall.Close(fd)
			return nil, rerr
		}
		if m == 0 {
			break
		}
	}
	syscall.Close(fd)
	return out, nil
}

func parseProcPPID(b []byte) (int, bool) {
	close := bytes.LastIndexByte(b, ')')
	if close < 0 || close+1 >= len(b) {
		return 0, false
	}
	rest := b[close+1:]
	i := 0
	// field 0: state
	for i < len(rest) && isASCIISpace(rest[i]) {
		i++
	}
	for i < len(rest) && !isASCIISpace(rest[i]) {
		i++
	}
	// field 1: ppid
	for i < len(rest) && isASCIISpace(rest[i]) {
		i++
	}
	if i >= len(rest) {
		return 0, false
	}
	start := i
	for i < len(rest) && !isASCIISpace(rest[i]) {
		i++
	}
	return parseIntBytes(rest[start:i]), true
}

func readProcPPID(pid int, buf *[1024]byte) (int, bool) {
	if pid <= 0 {
		return 0, false
	}
	b, err := readProcFileRaw("/proc/"+strconv.Itoa(pid)+"/stat", buf[:], 64<<10)
	if err != nil || len(b) == 0 {
		return 0, false
	}
	return parseProcPPID(b)
}

// readProcStat reads /proc/<pid>/stat into buf on the fast path via raw
// open/read/close syscalls (zero epoll_ctl).
func readProcStat(pid int, buf *[1024]byte) (procStat, bool) {
	if pid <= 0 {
		return procStat{}, false
	}
	b, err := readProcFileRaw("/proc/"+strconv.Itoa(pid)+"/stat", buf[:], 64<<10)
	if err != nil || len(b) == 0 {
		return procStat{}, false
	}
	return parseProcStat(b)
}

func startLinux(pid int) (string, bool) {
	var buf [1024]byte
	ps, ok := readProcStat(pid, &buf)
	if !ok || ps.fields <= 19 || ps.zombie {
		return "", false
	}
	return string(ps.start), true
}

func startMatchesLinux(pid int, want string) bool {
	var buf [1024]byte
	ps, ok := readProcStat(pid, &buf)
	if !ok || ps.fields <= 19 || ps.zombie {
		return false
	}
	return string(ps.start) == want
}

// Start returns the kernel start-time token used to distinguish pid reuse.
func Start(pid int) string {
	st, ok := StatMeta(pid)
	if !ok {
		return ""
	}
	return st.Start
}

// Called only inside Env's same-user/start-identity fence.
func readEnvironment(pid int) ([]byte, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	return b, err == nil
}

// StartedAtToken converts a start-time token (Info.Start / Start) to a
// wall-clock observation with tick precision using sub-second bootInstant()
// (never /proc/stat's whole-second btime). USER_HZ is 100 on every Linux ABI.
func StartedAtToken(start string) (time.Time, bool) {
	if start == "" {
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
	return boot.Add(time.Duration(ticks) * (time.Second / 100)), true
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
	return StartedAtToken(start)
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
	return argsOwned(pid)
}

func argsOwned(pid int) []string {
	path := "/proc/" + strconv.Itoa(pid) + "/cmdline"
	var buf [4096]byte
	// A freshly exec'd process can expose an empty cmdline for a moment even
	// though Start has returned: identity checks (loomd serve --local verifies
	// the pid it just spawned) must not read that as "this is not loomd".
	// Retry briefly while the live process exists; gone, inaccessible, or
	// zombie/dead processes return immediately without sleeping.
	for attempt := 0; attempt < 20; attempt++ {
		b, err := readProcFileRaw(path, buf[:], 1<<20)
		if err == nil {
			trimmed := bytes.TrimRight(b, "\x00")
			if len(trimmed) > 0 {
				raw := strings.Split(string(trimmed), "\x00")
				if len(raw) > 0 && raw[0] != "" {
					return raw
				}
			}
			var statBuf [1024]byte
			ps, ok := readProcStat(pid, &statBuf)
			if !ok || ps.fields <= 0 || ps.zombie {
				return nil
			}
		} else if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) ||
			errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) ||
			errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil
		} else {
			var statBuf [1024]byte
			ps, ok := readProcStat(pid, &statBuf)
			if !ok || ps.fields <= 0 || ps.zombie {
				return nil
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	return nil
}

func parseUIDFromStatus(b []byte) (uint32, bool) {
	for len(b) > 0 {
		var line []byte
		if nl := bytes.IndexByte(b, '\n'); nl >= 0 {
			line = b[:nl]
			b = b[nl+1:]
		} else {
			line = b
			b = nil
		}
		if len(line) < 4 || line[0] != 'U' || line[1] != 'i' || line[2] != 'd' || line[3] != ':' {
			continue
		}
		i := 4
		for i < len(line) && !isASCIISpace(line[i]) {
			i++
		}
		for i < len(line) && isASCIISpace(line[i]) {
			i++
		}
		if i >= len(line) {
			continue
		}
		start := i
		for i < len(line) && !isASCIISpace(line[i]) {
			i++
		}
		if v, ok := parseUint32Bytes(line[start:i]); ok {
			return v, true
		}
	}
	return 0, false
}

// UID returns the process's real uid from /proc/<pid>/status.
func UID(pid int) (uint32, bool) {
	if pid <= 0 {
		return 0, false
	}
	if fd, err := openReadOnly("/proc/"+strconv.Itoa(pid)+"/status", syscall.O_RDONLY|syscall.O_CLOEXEC); err == nil {
		var buf [1024]byte
		n, readErr := readOnce(fd, buf[:])
		syscall.Close(fd)
		if readErr == nil && n > 0 {
			data := buf[:n]
			truncated := n == len(buf)
			if truncated {
				if nl := bytes.LastIndexByte(data, '\n'); nl >= 0 {
					data = data[:nl+1]
				} else {
					data = nil
				}
			}
			if uid, ok := parseUIDFromStatus(data); ok {
				return uid, true
			}
			if truncated {
				if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status"); err == nil {
					if uid, ok := parseUIDFromStatus(b); ok {
						return uid, true
					}
				}
			}
		}
	}
	// procfs normally exposes the owner; this is only a fallback for a
	// platform with status hidden.
	var st syscall.Stat_t
	if syscall.Stat("/proc/"+strconv.Itoa(pid), &st) == nil {
		return st.Uid, true
	}
	return 0, false
}

// StatMeta reads one same-user process's scheduling and identity metadata
// without reading /proc/<pid>/status or /proc/<pid>/cmdline.
func StatMeta(pid int) (Info, bool) {
	if pid <= 0 {
		return Info{}, false
	}
	var dirStat syscall.Stat_t
	if syscall.Stat("/proc/"+strconv.Itoa(pid), &dirStat) != nil || !sameUser(dirStat.Uid) {
		return Info{}, false
	}
	var buf [1024]byte
	ps, ok := readProcStat(pid, &buf)
	if !ok || ps.fields < 6 {
		return Info{}, false
	}
	st := Info{
		PID:      pid,
		Name:     string(ps.comm),
		UID:      dirStat.Uid,
		PPID:     ps.ppid,
		PGID:     ps.pgid,
		Session:  ps.session,
		TPGID:    ps.tpgid,
		TTY:      ps.tty,
		CPUTicks: ps.cpuTicks,
		Zombie:   ps.zombie,
	}
	if ps.fields > 19 && !st.Zombie {
		st.Start = string(ps.start)
	}
	if st.Start == "" {
		return st, false
	}
	return st, true
}

// Stat reads one process. Other users' command lines are never returned.
func Stat(pid int) (Info, bool) {
	st, ok := StatMeta(pid)
	if !ok {
		return st, false
	}
	st.Argv = argsOwned(pid)
	return st, true
}

var treeSnapshots = newTreeSnapshotCoordinator(scanTreeSnapshot)

// TakeTreeSnapshot builds a parent->children map in a single /proc pass via
// raw open/read/close syscalls on /proc/<pid>/stat (zero /proc/<pid>/task
// thread directory walks and zero epoll_ctl errors). Linux do_task_stat()
// reports ppid = task_tgid_nr_ns(real_parent, ns), so children forked by any
// non-leader thread appear directly under their parent's TGID.
//
// Concurrent calls are coalesced in flight with batch-next semantics: a caller
// always receives a snapshot taken after it called, never a completed snapshot
// cached from an earlier call.
func TakeTreeSnapshot() TreeSnapshot {
	return treeSnapshots.take()
}

func scanTreeSnapshot() TreeSnapshot {
	listing, ok := PIDs()
	if !ok {
		return TreeSnapshot{}
	}
	children := make(map[int][]int, len(listing.PIDs)/2)
	var buf [1024]byte
	for _, pid := range listing.PIDs {
		ppid, ok := readProcPPID(pid, &buf)
		if !ok || ppid <= 0 {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	return TreeSnapshot{ok: true, pids: listing.PIDs, children: children}
}

// Tree returns pid and every descendant from a fresh /proc snapshot.
func Tree(pid int) []int {
	if pid <= 0 {
		return nil
	}
	return TakeTreeSnapshot().Tree(pid)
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
	return cwdOwned(pid)
}

func cwdOwned(pid int) string {
	dir, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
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
	return fdsOwned(pid)
}

// HoldsLock checks the candidate's own open file description. A copied PID
// record and an unrelated process locking its copy are not ownership.
func HoldsLock(pid int, start string, f *os.File) bool {
	var want unix.Stat_t
	if unix.Fstat(int(f.Fd()), &want) != nil || start == "" || Start(pid) != start {
		return false
	}
	base := "/proc/" + strconv.Itoa(pid)
	dir, err := openReadOnly(base+"/fd", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC)
	if err != nil {
		return false
	}
	defer syscall.Close(dir)
	// PID locks are acquired early. Keep getdents small so the kernel need
	// not enumerate hundreds of unrelated sockets to answer the first read.
	var buf [256]byte
	for {
		n, err := syscall.ReadDirent(dir, buf[:])
		if err == syscall.EINTR {
			continue
		}
		if err != nil || n == 0 {
			return false
		}
		_, _, names := syscall.ParseDirent(buf[:n], -1, nil)
		for _, fd := range names {
			var got unix.Stat_t
			if unix.Fstatat(dir, fd, &got, 0) != nil || want.Dev != got.Dev || want.Ino != got.Ino {
				continue
			}
			info, err := readProcFileRaw(base+"/fdinfo/"+fd, buf[:], 64<<10)
			if err != nil {
				continue
			}
			for line := range bytes.Lines(info) {
				if !bytes.HasPrefix(line, []byte("lock:")) {
					continue
				}
				// lock: <id>: FLOCK ADVISORY WRITE <pid> <dev:ino> ...
				fields := bytes.Fields(line)
				if len(fields) >= 5 && string(fields[2]) == "FLOCK" && string(fields[4]) == "WRITE" {
					return startMatchesLinux(pid, start)
				}
			}
		}
	}
}

func fdsOwned(pid int) []string {
	dir := "/proc/" + strconv.Itoa(pid) + "/fd"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	prefix := dir + "/"
	for _, entry := range entries {
		path, err := os.Readlink(prefix + entry.Name())
		if err == nil && path != "" {
			out = append(out, path)
		}
	}
	return out
}

// ObserveFDs returns the start identity, cwd, open files, and whether the FD
// listing succeeded for one same-user process. The start is rechecked after
// cwd/fds are read so callers can tie every returned value to the same process
// incarnation.
func ObserveFDs(pid int) (start, cwd string, fds []string, fdsOK, ok bool) {
	if pid <= 0 {
		return "", "", nil, false, false
	}
	start, ok = startLinux(pid)
	if !ok || !owned(pid) {
		return "", "", nil, false, false
	}
	cwd, fds = cwdOwned(pid), fdsOwned(pid)
	if !startMatchesLinux(pid, start) {
		return "", "", nil, false, false
	}
	return start, cwd, fds, fds != nil, true
}

// Observe returns the start identity, cwd and open files for one same-user
// process. The start is rechecked after cwd/fds are read so callers can tie
// every returned value to the same process incarnation.
func Observe(pid int) (start, cwd string, fds []string, ok bool) {
	start, cwd, fds, _, ok = ObserveFDs(pid)
	return start, cwd, fds, ok
}

// Zombie reports whether the process has exited but has not been reaped.
func Zombie(pid int) bool {
	var buf [1024]byte
	ps, ok := readProcStat(pid, &buf)
	return ok && ps.fields > 0 && ps.zombie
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

const procDirBufMax = 64 << 10

var procDirBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, procDirBufMax)
		return &b
	},
}

// readProcDir visits the numeric entries of /proc from directory position
// pos (0: the start), with each entry's d_off, until visit returns false. The
// kernel fills each read of size bytes, so a short visit wants a small one.
func readProcDir(pos int64, size int, visit func(pid int, off int64) bool) bool {
	fd, err := openReadOnly("/proc", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC)
	if err != nil {
		return false
	}
	defer syscall.Close(fd)
	if pos > 0 {
		if _, err := syscall.Seek(fd, pos, io.SeekStart); err != nil {
			return false
		}
	}
	var buf []byte
	if size <= procDirBufMax {
		bp := procDirBufPool.Get().(*[]byte)
		defer procDirBufPool.Put(bp)
		buf = (*bp)[:size]
	} else {
		buf = make([]byte, size)
	}
	for {
		n, err := syscall.Getdents(fd, buf)
		if err == syscall.EINTR {
			continue
		}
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
			if pid, ok := parsePositivePIDBytes(b[19:reclen]); ok {
				off := int64(binary.NativeEndian.Uint64(b[8:16]))
				if !visit(pid, off) {
					return true
				}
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
	if pid <= 0 {
		return Info{}, false
	}
	var st syscall.Stat_t
	if syscall.Stat("/proc/"+strconv.Itoa(pid), &st) != nil {
		return Info{}, false
	}
	p := Info{PID: pid, UID: st.Uid}
	if !sameUser(st.Uid) {
		return p, true
	}
	var buf [1024]byte
	ps, ok := readProcStat(pid, &buf)
	if !ok || ps.fields <= 19 || ps.zombie {
		return Info{}, false
	}
	p.Name = string(ps.comm)
	p.Start = string(ps.start)
	p.PPID = ps.ppid
	p.PGID = ps.pgid
	p.Session = ps.session
	p.TPGID = ps.tpgid
	p.TTY = ps.tty
	p.CPUTicks = ps.cpuTicks
	if withArgv != nil && withArgv(p) {
		var cmdBuf [4096]byte
		if b, err := readProcFileRaw("/proc/"+strconv.Itoa(pid)+"/cmdline", cmdBuf[:], 1<<20); err == nil {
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
	var scanErrs []error
	for _, pid := range listing.PIDs {
		if err := ctx.Err(); err != nil {
			return snap, errors.Join(errors.Join(scanErrs...), err)
		}
		info, ok := Read(pid, nil)
		if !ok || info.UID != uid || info.Start == "" {
			continue
		}
		// Keep parent metadata even when its cwd is unreadable: descendant
		// attribution and Argo-terminal exclusion still need the parent chain.
		snap.Processes = append(snap.Processes, info)
		cwd, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
		if !startMatchesLinux(pid, info.Start) {
			continue
		}
		if err != nil || !filepath.IsAbs(cwd) {
			if err == nil {
				err = errors.New("工作目录不是绝对路径")
			}
			scanErrs = append(scanErrs, &UnreadableProcess{PID: pid, Comm: info.Name, Err: err})
			continue
		}
		snap.Cwds[pid] = cwd
	}
	return snap, errors.Join(scanErrs...)
}
