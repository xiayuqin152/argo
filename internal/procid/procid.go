// Package procid reads process identity and the small amount of process
// metadata Loom needs on the local machine: start time (to distinguish a
// reused pid), parent/process-group/foreground-group ids, command line, cwd
// and open files, plus selected environment keys for confirmed identities.
// Linux reads /proc; Darwin uses the public sysctl process
// APIs and, only when a pid is already a confirmed same-user candidate,
// /usr/sbin/lsof for cwd/open files.
//
// Darwin has no /proc. Both implementations restrict argv/cwd/fds and
// environment reads to the current user.
package procid

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// UnreadableProcess is one live same-user process whose working directory
// could not be read during SnapshotProcesses. SnapshotProcesses still returns
// a non-nil error carrying every such process, so callers that already know
// the process is theirs (or excluded) can decide whether occupancy is really
// unknown. It is an error value so callers can extract it with errors.As.
type UnreadableProcess struct {
	PID  int
	Comm string
	Err  error
}

func (p *UnreadableProcess) Error() string {
	if p == nil {
		return ""
	}
	who := fmt.Sprintf("%d", p.PID)
	if p.Comm != "" {
		who = fmt.Sprintf("%d(%s)", p.PID, p.Comm)
	}
	msg := fmt.Sprintf("无法读取进程 %s 的工作目录", who)
	if p.Err != nil {
		msg += "：" + p.Err.Error()
	}
	return msg
}

func (p *UnreadableProcess) Unwrap() error {
	if p == nil {
		return nil
	}
	return p.Err
}

// UnreadableProcesses returns every UnreadableProcess carried by err.
func UnreadableProcesses(err error) []UnreadableProcess {
	var out []UnreadableProcess
	collectUnreadable(err, &out)
	return out
}

func collectUnreadable(err error, out *[]UnreadableProcess) {
	if err == nil {
		return
	}
	if up, ok := err.(*UnreadableProcess); ok {
		if up != nil {
			*out = append(*out, *up)
		}
		return
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			collectUnreadable(child, out)
		}
		return
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		collectUnreadable(single.Unwrap(), out)
	}
}

// Info is one process's identity and scheduling metadata. Session is 0 on
// platforms where the kernel does not expose it as a number (Darwin).
type Info struct {
	PID     int
	PPID    int
	PGID    int
	TPGID   int
	Session int
	UID     uint32
	Start   string
	Name    string
	Argv    []string
	Zombie  bool
	// TTY is the controlling terminal's device number; 0 means none.
	TTY uint64
	// CPUTicks is the process's cumulative user+system CPU ticks. Callers
	// sample it between scans to tell a working process from an idle one; the
	// tick unit is platform-specific and only differences matter.
	CPUTicks uint64
}

// Snapshot is one bounded read of this user's live processes and their
// working directories. Cwds holds the directory of every Process whose cwd
// could be read and whose start identity still matched afterwards.
type Snapshot struct {
	Processes []Info
	Cwds      map[int]string
}

// TreeSnapshot is one point-in-time parent->children map of processes,
// allowing multi-root callers to resolve multiple subtrees from one
// process-table pass.
type TreeSnapshot struct {
	ok       bool
	pids     []int
	children map[int][]int
}

// PIDs returns every process id observed in the snapshot. ok is false when
// the snapshot could not be taken. The returned slice is a copy so callers
// sharing a coalesced snapshot cannot mutate its internals.
func (s TreeSnapshot) PIDs() ([]int, bool) {
	if !s.ok {
		return nil, false
	}
	return append([]int(nil), s.pids...), true
}

// Tree returns pid and every descendant present in the snapshot.
func (s TreeSnapshot) Tree(pid int) []int {
	if !s.ok || pid <= 0 {
		return nil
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
		queue = append(queue, s.children[p]...)
	}
	return out
}

// sameUser reports whether uid is this process's user. Every metadata read
// that could expose another user's command line, cwd, files or environment
// must go through this fence.
func sameUser(uid uint32) bool { return uid == uint32(os.Getuid()) }

// Env returns only the requested keys from a same-user process's launch
// environment. The caller must supply its observed start identity; checking
// it on both sides of the read prevents associating a reused pid's settings
// with the old process. The full environment is never retained or returned.
func Env(pid int, start string, keys ...string) (map[string]string, bool) {
	if start == "" || Start(pid) != start {
		return nil, false
	}
	raw, ok := readEnvironment(pid)
	if !ok || Start(pid) != start {
		return nil, false
	}
	selected := make(map[string]string, len(keys))
	for _, entry := range bytes.Split(raw, []byte{0}) {
		key, value, found := bytes.Cut(entry, []byte{'='})
		if !found {
			continue
		}
		for _, want := range keys {
			if string(key) == want {
				selected[want] = string(value)
				break
			}
		}
	}
	return selected, true
}

// pidPath reads the answer of proc_info(PROC_PIDPATHINFO) (Darwin). xnu's
// proc_pidpathinfo leaves the return value unused (0 on success) and writes
// a NUL-terminated path; libproc's proc_pidpath strlen()s the buffer for the
// same reason (BG89-01). Only errno tells a failure, so ret is not read.
func pidPath(_ uintptr, errno syscall.Errno, buf []byte) string {
	if errno != 0 {
		return ""
	}
	path := string(buf)
	if i := strings.IndexByte(path, 0); i >= 0 {
		path = path[:i]
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}

// Darwin <sys/proc_info.h> ABI constants for PROC_PIDVNODEPATHINFO.
// sizeof(struct proc_vnodepathinfo) == 2352, with pvi_cdir.vip_path (MAXPATHLEN
// == 1024 bytes) at offset 152 (sizeof(struct vnode_info) == 152).
const (
	procPIDVnodePathInfoSize = 2352
	vnodePathOffset          = 152
	vnodePathMaxLen          = 1024
)

// vnodeCwd parses the NUL-terminated current working directory from a
// proc_info(PROC_PIDVNODEPATHINFO) buffer. Unlike PROC_PIDPATHINFO, xnu's
// PROC_PIDVNODEPATHINFO returns sizeof(struct proc_vnodepathinfo) (2352) on
// success.
func vnodeCwd(ret uintptr, errno syscall.Errno, buf []byte) string {
	if errno != 0 || ret != procPIDVnodePathInfoSize || len(buf) < vnodePathOffset+vnodePathMaxLen {
		return ""
	}
	raw := buf[vnodePathOffset : vnodePathOffset+vnodePathMaxLen]
	if i := bytes.IndexByte(raw, 0); i >= 0 {
		raw = raw[:i]
	}
	path := string(raw)
	if !filepath.IsAbs(path) {
		return ""
	}
	return filepath.Clean(path)
}
