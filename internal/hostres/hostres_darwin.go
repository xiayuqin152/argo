//go:build darwin

package hostres

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

var (
	libSystemErr         error
	machHostSelfSymbol   uintptr
	hostStatisticsSymbol uintptr
	hostPortOnce         sync.Once
	hostPort             uint32
	hostPortErr          error
	darwinMemTotal       atomic.Uint64
)

const (
	// HOST_VM_INFO and its natural_t counter array are public
	// mach/vm_statistics.h ABI. The Mac shell uses host_statistics64, but the
	// v1 struct is the API exercised by the mature gopsutil Darwin reader and
	// provides the same free/inactive page counters without a private ABI.
	hostVMInfo      = 2
	hostVMInfoCount = 15
	// Darwin <sys/proc.h> SZOMB status.
	statZombie = 5
)

func init() {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW)
	if err != nil {
		libSystemErr = fmt.Errorf("打开 libSystem 失败：%w", err)
		return
	}
	if machHostSelfSymbol, err = purego.Dlsym(lib, "mach_host_self"); err != nil {
		libSystemErr = fmt.Errorf("查找 mach_host_self 失败：%w", err)
		return
	}
	if hostStatisticsSymbol, err = purego.Dlsym(lib, "host_statistics"); err != nil {
		libSystemErr = fmt.Errorf("查找 host_statistics 失败：%w", err)
		return
	}
}

// vmStatistics is the public vm_statistics_data_t used by host_statistics
// (HOST_VM_INFO). Only the first counters are needed; keeping the complete
// 15 natural_t array ensures the kernel has the exact ABI-sized buffer.
type vmStatistics struct {
	FreeCount        uint32
	ActiveCount      uint32
	InactiveCount    uint32
	WireCount        uint32
	ZeroFillCount    uint32
	Reactivations    uint32
	Pageins          uint32
	Pageouts         uint32
	Faults           uint32
	CowFaults        uint32
	Lookups          uint32
	Hits             uint32
	Purges           uint32
	PurgeableCount   uint32
	SpeculativeCount uint32
}

func darwinHostPort() (uint32, error) {
	hostPortOnce.Do(func() {
		if machHostSelfSymbol == 0 {
			hostPortErr = errors.New("libSystem mach_host_self 不可用")
			return
		}
		r, _, _ := purego.SyscallN(machHostSelfSymbol)
		if r == 0 {
			hostPortErr = errors.New("mach_host_self 返回 0")
			return
		}
		hostPort = uint32(r)
	})
	return hostPort, hostPortErr
}

func readVMStatistics() (freePages, inactivePages uint64, err error) {
	if libSystemErr != nil {
		return 0, 0, libSystemErr
	}
	if hostStatisticsSymbol == 0 {
		return 0, 0, errors.New("libSystem host_statistics 不可用")
	}
	host, err := darwinHostPort()
	if err != nil {
		return 0, 0, err
	}
	var stats vmStatistics
	count := uint32(hostVMInfoCount)
	kern, _, _ := purego.SyscallN(hostStatisticsSymbol,
		uintptr(host), uintptr(hostVMInfo), uintptr(unsafe.Pointer(&stats)),
		uintptr(unsafe.Pointer(&count)))
	runtime.KeepAlive(&stats)
	if kern != 0 {
		return 0, 0, fmt.Errorf("host_statistics 返回 kern_return_t %d", int32(kern))
	}
	if count != hostVMInfoCount {
		return 0, 0, fmt.Errorf("host_statistics 返回 count %d，期望 %d", count, hostVMInfoCount)
	}
	return uint64(stats.FreeCount), uint64(stats.InactiveCount), nil
}

// readLoad reads vm.loadavg. The Darwin struct is
// { fixpt_t ldavg[3]; long fscale; }; on the supported 64-bit architectures
// the 12-byte fixed-point array is followed by 4 bytes of padding and an
// 8-byte scale. A 16-byte value is accepted for the 32-bit layout.
func readLoad(_ string) (Load, error) {
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return Load{}, fmt.Errorf("读取负载失败：%w", err)
	}
	var scale uint64
	switch len(b) {
	case 24:
		scale = binary.NativeEndian.Uint64(b[16:24])
	case 16:
		scale = uint64(binary.NativeEndian.Uint32(b[12:16]))
	default:
		return Load{}, fmt.Errorf("读取负载失败：vm.loadavg 返回 %d 字节", len(b))
	}
	if scale == 0 {
		return Load{}, errors.New("读取负载失败：vm.loadavg 的 fscale 为 0")
	}
	load := func(at int) float64 {
		return float64(binary.NativeEndian.Uint32(b[at:at+4])) / float64(scale)
	}
	return Load{One: load(0), Five: load(4), Fifteen: load(8)}, nil
}

func darwinTotalMemory() (uint64, error) {
	if total := darwinMemTotal.Load(); total != 0 {
		return total, nil
	}
	total, err := darwinSysctlUint("hw.memsize")
	if err != nil {
		return 0, fmt.Errorf("读取内存失败：hw.memsize：%w", err)
	}
	if total == 0 {
		return 0, errors.New("读取内存失败：hw.memsize 为 0")
	}
	darwinMemTotal.Store(total)
	return total, nil
}

// readMemory uses hw.memsize for total physical memory and the public
// host_statistics(HOST_VM_INFO) free/inactive page counters for available:
// available = (free + inactive) * page size; used = total - available. The
// counters come from libSystem through purego; no vm_stat process or guessed
// sysctl name is used. An unavailable counter is an error, not a fallback.
func readMemory(_ string) (Memory, error) {
	total, err := darwinTotalMemory()
	if err != nil {
		return Memory{}, err
	}
	free, inactive, err := readVMStatistics()
	if err != nil {
		return Memory{}, fmt.Errorf("读取内存失败：host_statistics：%w", err)
	}
	pageSize := unix.Getpagesize()
	if pageSize <= 0 {
		return Memory{}, fmt.Errorf("读取内存失败：页面大小 %d", pageSize)
	}
	freeBytes, err := pagesToBytes(free, pageSize)
	if err != nil {
		return Memory{}, fmt.Errorf("读取内存失败：free pages：%w", err)
	}
	inactiveBytes, err := pagesToBytes(inactive, pageSize)
	if err != nil {
		return Memory{}, fmt.Errorf("读取内存失败：inactive pages：%w", err)
	}
	available := freeBytes + inactiveBytes
	if available < freeBytes {
		return Memory{}, errors.New("读取内存失败：可用内存计数溢出")
	}
	if available > total {
		available = total
	}
	used := total - available
	return Memory{TotalBytes: total, UsedBytes: used, AvailableBytes: available, UsedPercent: percent(used, total)}, nil
}

func darwinSysctlUint(name string) (uint64, error) {
	b, err := unix.SysctlRaw(name)
	if err != nil {
		return 0, err
	}
	switch len(b) {
	case 4:
		return uint64(binary.NativeEndian.Uint32(b)), nil
	case 8:
		return binary.NativeEndian.Uint64(b), nil
	default:
		return 0, fmt.Errorf("%s 返回 %d 字节", name, len(b))
	}
}

func pagesToBytes(pages uint64, pageSize int) (uint64, error) {
	size := uint64(pageSize)
	n := pages * size
	if pages != 0 && n/pages != size {
		return 0, errors.New("页面计数乘以页面大小溢出")
	}
	return n, nil
}

// procTaskInfo is the Darwin struct proc_taskinfo returned by
// proc_pidinfo(PROC_PIDTASKINFO). ResidentSize is the kernel resident size in
// bytes; no ps/vm_stat process is started.
type procTaskInfo struct {
	VirtualSize      uint64
	ResidentSize     uint64
	TotalUser        uint64
	TotalSystem      uint64
	ThreadsUser      uint64
	ThreadsSystem    uint64
	Policy           int32
	Faults           int32
	Pageins          int32
	CowFaults        int32
	MessagesSent     int32
	MessagesReceived int32
	SyscallsMach     int32
	SyscallsUnix     int32
	CSW              int32
	Threadnum        int32
	Numrunning       int32
	Priority         int32
}

const (
	procInfoCallPIDInfo = 2
	procPIDTaskInfo     = 4
)

// readRSSDarwin uses the public proc_info syscall (the implementation behind
// libproc's proc_pidinfo). Darwin's kinfo_proc exposes only the old text RSS
// field, so it is not used as a substitute for the process resident size.
func readRSSDarwin(pid int) (uint64, error) {
	var info procTaskInfo
	size := unsafe.Sizeof(info)
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO,
		uintptr(procInfoCallPIDInfo), uintptr(pid), uintptr(procPIDTaskInfo),
		0, uintptr(unsafe.Pointer(&info)), size)
	runtime.KeepAlive(&info)
	if errno != 0 {
		return 0, errno
	}
	if n != size {
		return 0, fmt.Errorf("proc_pidinfo 返回 %d 字节，期望 %d", n, size)
	}
	return info.ResidentSize, nil
}

// readProcessTree mirrors the Linux semantics: the root must be a visible
// same-user process; an exited or zombie process is not running; permission or
// an unreadable live process is an explicit error. It reads kinfo_proc directly
// without touching kern.procargs2.
func readProcessTree(_ string, pid int, tree bool) (rss uint64, count int, running bool, err error) {
	if pid <= 0 {
		return 0, 0, false, nil
	}
	uid := uint32(os.Getuid())
	if !tree {
		k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil || k == nil {
			return 0, 0, false, nil
		}
		if k.Proc.P_stat == statZombie {
			return 0, 0, false, nil
		}
		if k.Eproc.Ucred.Uid != uid {
			return 0, 0, false, fmt.Errorf("进程 %d 属于其他用户，无法读取", pid)
		}
		rss, err = readRSSDarwin(pid)
		if err != nil {
			if errors.Is(err, unix.ESRCH) {
				return 0, 0, false, nil
			}
			return 0, 0, false, fmt.Errorf("读取进程 %d 内存失败：%w", pid, err)
		}
		return rss, 1, true, nil
	}

	list, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return 0, 0, false, fmt.Errorf("读取进程 %d 子进程失败：%w", pid, err)
	}
	byPID := make(map[int]*unix.KinfoProc, len(list))
	children := make(map[int][]int, len(list))
	for i := range list {
		k := &list[i]
		p := int(k.Proc.P_pid)
		if p <= 0 {
			continue
		}
		if _, dup := byPID[p]; dup {
			continue
		}
		byPID[p] = k
		ppid := int(k.Eproc.Ppid)
		children[ppid] = append(children[ppid], p)
	}
	root, ok := byPID[pid]
	if !ok {
		return 0, 0, false, nil
	}
	if root.Proc.P_stat == statZombie {
		return 0, 0, false, nil
	}
	if root.Eproc.Ucred.Uid != uid {
		return 0, 0, false, fmt.Errorf("进程 %d 属于其他用户，无法读取", pid)
	}
	rss, err = readRSSDarwin(pid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return 0, 0, false, nil
		}
		return 0, 0, false, fmt.Errorf("读取进程 %d 内存失败：%w", pid, err)
	}
	count = 1
	seen := map[int]bool{pid: true}
	queue := append([]int(nil), children[pid]...)
	for len(queue) > 0 {
		child := queue[0]
		queue = queue[1:]
		if child <= 0 || seen[child] {
			continue
		}
		seen[child] = true
		queue = append(queue, children[child]...)
		ck := byPID[child]
		if ck == nil || ck.Proc.P_stat == statZombie || ck.Eproc.Ucred.Uid != uid {
			continue
		}
		childRSS, err := readRSSDarwin(child)
		if err != nil {
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			return rss, count, true, fmt.Errorf("读取子进程 %d 内存失败：%w", child, err)
		}
		if childRSS > ^uint64(0)-rss {
			return rss, count, true, fmt.Errorf("进程树 %d 的 RSS 溢出", pid)
		}
		rss += childRSS
		count++
	}
	return rss, count, true, nil
}

// unsupported lists the Point fields Darwin does not report: there is no I/O
// wait CPU state, and per-disk byte counters need IOKit
// (IOBlockStorageDriver statistics), which loomd does not link. The page
// shows these as 「不支持」 instead of zero.
var unsupported = []string{"iowait", "diskio"}

const (
	// HOST_CPU_LOAD_INFO returns host_cpu_load_info_data_t: natural_t
	// cpu_ticks[CPU_STATE_MAX] with USER, SYSTEM, IDLE, NICE (mach/machine.h).
	hostCPULoadInfo      = 3
	hostCPULoadInfoCount = 4
)

func (m *Module) read() (counters, error) {
	c, err := readCPUCounters(m.o.Proc)
	if err != nil {
		return counters{}, err
	}
	// The routing MIB is numeric (CTL_NET, AF_ROUTE, 0, AF_UNSPEC,
	// NET_RT_IFLIST2, 0). Resolving "net.route" by name fails on macOS.
	// FetchRIB also retries when interface data grows between its two reads.
	b, err := route.FetchRIB(unix.AF_UNSPEC, route.RIBType(unix.NET_RT_IFLIST2), 0)
	if err != nil {
		return counters{}, fmt.Errorf("读取网络失败：%w", err)
	}
	in, out, ok := sumIfList2(b)
	if !ok {
		return counters{}, errors.New("读取网络失败：NET_RT_IFLIST2 消息被截断")
	}
	c.netIn, c.netOut, c.hasNet = in, out, true
	return c, nil
}

// readCPUCounters reads the CPU ticks the monitor's CPU rate uses. Task
// admission (ReadUsage) needs no network counters, so their absence cannot
// hold a task.
func readCPUCounters(_ string) (counters, error) {
	user, system, idle, nice, err := readCPULoadInfo()
	if err != nil {
		return counters{}, fmt.Errorf("读取 CPU 失败：%w", err)
	}
	return counters{cpuTotal: user + system + idle + nice, cpuIdle: idle, hasCPU: true}, nil
}

func readCPULoadInfo() (user, system, idle, nice uint64, err error) {
	if libSystemErr != nil {
		return 0, 0, 0, 0, libSystemErr
	}
	if hostStatisticsSymbol == 0 {
		return 0, 0, 0, 0, errors.New("libSystem host_statistics 不可用")
	}
	host, err := darwinHostPort()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var ticks [hostCPULoadInfoCount]uint32
	count := uint32(hostCPULoadInfoCount)
	kern, _, _ := purego.SyscallN(hostStatisticsSymbol,
		uintptr(host), uintptr(hostCPULoadInfo), uintptr(unsafe.Pointer(&ticks)),
		uintptr(unsafe.Pointer(&count)))
	runtime.KeepAlive(&ticks)
	if kern != 0 {
		return 0, 0, 0, 0, fmt.Errorf("host_statistics(HOST_CPU_LOAD_INFO) 返回 kern_return_t %d", int32(kern))
	}
	if count != hostCPULoadInfoCount {
		return 0, 0, 0, 0, fmt.Errorf("host_statistics(HOST_CPU_LOAD_INFO) 返回 count %d，期望 %d", count, hostCPULoadInfoCount)
	}
	return uint64(ticks[0]), uint64(ticks[1]), uint64(ticks[2]), uint64(ticks[3]), nil
}

// procUnsupported: per-process CPU time on Darwin is in Mach time units that
// need mach_timebase_info, which loomd does not read, so process CPU is
// unknown here (RSS is exact). loomd starts no browser processes; the Mac
// shell's WKWebView processes are not exposed by public API.
var procUnsupported = []string{"browser", "processCPU"}

// procCwd is not read on Darwin: without process CPU there are no top
// users to name (FT25-03).
func procCwd(string, int) string { return "" }

type darwinProcMeta struct {
	ppid      int
	startSec  int64
	startUsec int64
	sameUser  bool
}

func buildDarwinLazyTree(list []unix.KinfoProc, uid uint32, readRSS func(int) (uint64, error)) *tree {
	meta := make(map[int]darwinProcMeta, len(list))
	children := make(map[int][]int, len(list))
	for i := range list {
		k := &list[i]
		pid := int(k.Proc.P_pid)
		if pid <= 0 || k.Proc.P_stat == statZombie {
			continue
		}
		if _, dup := meta[pid]; dup {
			continue
		}
		ppid := int(k.Eproc.Ppid)
		meta[pid] = darwinProcMeta{
			ppid:      ppid,
			startSec:  int64(k.Proc.P_starttime.Sec),
			startUsec: int64(k.Proc.P_starttime.Usec),
			sameUser:  k.Eproc.Ucred.Uid == uid,
		}
		children[ppid] = append(children[ppid], pid)
	}
	for _, c := range children {
		sort.Ints(c)
	}
	return newLazyTree(func(pid int) (procSample, []int, bool) {
		m, ok := meta[pid]
		if !ok {
			return procSample{}, nil, false
		}
		p := procSample{
			ppid:  m.ppid,
			start: fmt.Sprintf("%d.%06d", m.startSec, m.startUsec),
		}
		if m.sameUser {
			p.rss, _ = readRSS(pid)
		}
		return p, children[pid], true
	})
}

// procTree snapshots kern.proc.all once and resolves RSS and formatted start
// times lazily only for Argo-claimed PIDs.
func procTree(_ string) (*tree, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("读取进程列表失败：%w", err)
	}
	return buildDarwinLazyTree(list, uint32(os.Getuid()), readRSSDarwin), nil
}

// scanProcs lists every process with kern.proc.all (ppid and start time)
// and reads each one's resident size with proc_pidinfo. A process of another
// user, or one that exits during the scan, has RSS 0.
func scanProcs(_ string) (map[int]procSample, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("读取进程列表失败：%w", err)
	}
	uid := uint32(os.Getuid())
	out := make(map[int]procSample, len(list))
	for i := range list {
		k := &list[i]
		pid := int(k.Proc.P_pid)
		if pid <= 0 || k.Proc.P_stat == statZombie {
			continue
		}
		p := procSample{ppid: int(k.Eproc.Ppid), start: fmt.Sprintf("%d.%06d", k.Proc.P_starttime.Sec, k.Proc.P_starttime.Usec)}
		if k.Eproc.Ucred.Uid == uid {
			p.rss, _ = readRSSDarwin(pid)
		}
		out[pid] = p
	}
	return out, nil
}
