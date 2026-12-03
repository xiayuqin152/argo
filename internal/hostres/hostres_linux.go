//go:build linux

package hostres

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// readProcFileRaw reads a procfs file via raw open/read/close syscalls so the
// descriptor is never registered with Go's netpoller (avoiding epoll_ctl EPERM).
func readProcFileRaw(path string) ([]byte, error) {
	var fd int
	var err error
	for {
		fd, err = syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer syscall.Close(fd)
	var buf [4096]byte
	var out []byte
	for {
		n, rerr := syscall.Read(fd, buf[:])
		if rerr == syscall.EINTR {
			continue
		}
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if rerr != nil {
			return nil, &os.PathError{Op: "read", Path: path, Err: rerr}
		}
		if n == 0 {
			return out, nil
		}
	}
}

// readStatmFile is readProcFileRaw for /proc/<pid>/statm; a variable so tests
// can inject transient kernel exit errors like syscall.ESRCH.
var readStatmFile = readProcFileRaw

func isProcGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// readLoad parses /proc/loadavg: "0.50 0.25 0.10 2/345 6789".
func readLoad(proc string) (Load, error) {
	b, err := readProcFileRaw(filepath.Join(proc, "loadavg"))
	if err != nil {
		return Load{}, fmt.Errorf("读取负载失败：%w", err)
	}
	f := strings.Fields(string(b))
	if len(f) < 3 {
		return Load{}, errors.New("读取负载失败：/proc/loadavg 格式不对")
	}
	parse := func(s string) (float64, error) { return strconv.ParseFloat(s, 64) }
	one, err1 := parse(f[0])
	five, err2 := parse(f[1])
	fifteen, err3 := parse(f[2])
	if err := errors.Join(err1, err2, err3); err != nil {
		return Load{}, fmt.Errorf("读取负载失败：%w", err)
	}
	return Load{One: one, Five: five, Fifteen: fifteen}, nil
}

// readMemory parses /proc/meminfo. Values there are in kB.
func readMemory(proc string) (Memory, error) {
	b, err := readProcFileRaw(filepath.Join(proc, "meminfo"))
	if err != nil {
		return Memory{}, fmt.Errorf("读取内存失败：%w", err)
	}
	var total, available, free uint64
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(f[0], ":") {
		case "MemTotal":
			total = n * 1024
		case "MemAvailable":
			available = n * 1024
		case "MemFree":
			free = n * 1024
		}
	}
	if total == 0 {
		return Memory{}, errors.New("读取内存失败：/proc/meminfo 没有 MemTotal")
	}
	if available == 0 {
		available = free
	}
	if available > total {
		available = total
	}
	used := total - available
	return Memory{TotalBytes: total, UsedBytes: used, AvailableBytes: available, UsedPercent: percent(used, total)}, nil
}

func hasProcChildren(proc string) bool {
	self := strconv.Itoa(os.Getpid())
	_, err := os.Stat(filepath.Join(proc, self, "task", self, "children"))
	return err == nil
}

func readTaskChildren(proc string, pid int) []int {
	taskDir := filepath.Join(proc, strconv.Itoa(pid), "task")
	tasks, _ := os.ReadDir(taskDir)
	var kids []int
	for _, t := range tasks {
		b, err := readProcFileRaw(filepath.Join(taskDir, t.Name(), "children"))
		if err != nil {
			continue
		}
		for _, f := range strings.Fields(string(b)) {
			if k, err := strconv.Atoi(f); err == nil {
				kids = append(kids, k)
			}
		}
	}
	return kids
}

// readProcessTree returns the RSS (and process count) of pid, or of pid and
// every descendant when tree is set. running is false when pid is gone.
func readProcessTree(proc string, pid int, tree bool) (rss uint64, count int, running bool, err error) {
	pages, err := readRSSPages(proc, pid)
	if err != nil {
		if isProcGone(err) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	page := uint64(os.Getpagesize())
	running, count = true, 1
	rss = pages * page
	if !tree {
		return rss, count, running, nil
	}
	var nextChildren func(int) []int
	if hasProcChildren(proc) {
		nextChildren = func(cur int) []int { return readTaskChildren(proc, cur) }
	} else {
		children, err := readChildren(proc)
		if err != nil {
			return rss, count, running, nil // the root's number is still right
		}
		nextChildren = func(cur int) []int { return children[cur] }
	}
	seen := map[int]bool{pid: true}
	queue := []int{pid}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range nextChildren(cur) {
			if seen[child] {
				continue
			}
			seen[child] = true
			queue = append(queue, child)
			childPages, err := readRSSPages(proc, child)
			if err != nil {
				if isProcGone(err) {
					continue // exited while we were walking
				}
				return rss, count, running, fmt.Errorf("读取子进程 %d 内存失败：%w", child, err)
			}
			rss += childPages * page
			count++
		}
	}
	return rss, count, running, nil
}

// readRSSPages reads the resident field of /proc/<pid>/statm (in pages).
func readRSSPages(proc string, pid int) (uint64, error) {
	b, err := readStatmFile(filepath.Join(proc, strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, errors.New("statm 格式不对")
	}
	return strconv.ParseUint(f[1], 10, 64)
}

// readChildren maps parent pid to its direct children by scanning
// /proc/<pid>/stat. The comm field is in parentheses and may contain spaces;
// the fields after the closing parenthesis are state, ppid, pgrp, ...
func readChildren(proc string) (map[int][]int, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, err
	}
	children := map[int][]int{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := readProcFileRaw(filepath.Join(proc, e.Name(), "stat"))
		if err != nil {
			continue
		}
		end := strings.LastIndexByte(string(b), ')')
		if end < 0 {
			continue
		}
		f := strings.Fields(string(b[end+1:]))
		if len(f) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	return children, nil
}

// unsupported lists the Point fields this platform cannot measure.
var unsupported []string

func (m *Module) read() (counters, error) { return readCounters(m.o.Proc, m.o.Sys) }

// readCPUCounters reads only the aggregate CPU line of /proc/stat, the same
// source the monitor's CPU rate comes from. Task admission (ReadUsage) needs
// no network or disk counters, so their absence cannot hold a task.
func readCPUCounters(proc string) (counters, error) {
	var c counters
	if err := readCPUStat(proc, &c); err != nil {
		return counters{}, fmt.Errorf("读取 CPU 失败：%w", err)
	}
	return c, nil
}

// readCounters reads the cumulative CPU, network and disk counters. CPU is
// required; a missing /proc/net/dev or /proc/diskstats only leaves those rates
// out (hasNet/hasDisk false) so the rest of the monitor keeps working.
func readCounters(proc, sys string) (counters, error) {
	var c counters
	if err := readCPUStat(proc, &c); err != nil {
		return counters{}, fmt.Errorf("读取 CPU 失败：%w", err)
	}
	physical := physicalNames(filepath.Join(sys, "class", "net"))
	if err := readNetDev(proc, physical, &c); err != nil && !errors.Is(err, os.ErrNotExist) {
		return counters{}, fmt.Errorf("读取网络失败：%w", err)
	}
	disks := physicalNames(filepath.Join(sys, "block"))
	if err := readDiskStats(proc, disks, &c); err != nil && !errors.Is(err, os.ErrNotExist) {
		return counters{}, fmt.Errorf("读取磁盘 I/O 失败：%w", err)
	}
	return c, nil
}

// readCPUStat parses the aggregate line of /proc/stat:
// "cpu  user nice system idle iowait irq softirq steal guest guest_nice".
// guest and guest_nice are already counted in user and nice, so the total is
// the first eight fields. Kernels before 2.5.41 have no iowait column.
func readCPUStat(proc string, c *counters) error {
	b, err := readProcFileRaw(filepath.Join(proc, "stat"))
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		var v [8]uint64
		n := len(f) - 1
		if n > 8 {
			n = 8
		}
		for i := 0; i < n; i++ {
			x, err := strconv.ParseUint(f[i+1], 10, 64)
			if err != nil {
				return fmt.Errorf("/proc/stat 第 %d 列：%w", i+1, err)
			}
			v[i] = x
		}
		for _, x := range v {
			c.cpuTotal += x
		}
		c.cpuIdle = v[3]
		c.cpuIOWait = v[4]
		c.hasCPU, c.hasIOWait = true, n >= 5
		return nil
	}
	return errors.New("/proc/stat 没有 cpu 行")
}

// physicalNames returns the entries of a sysfs class directory (net or
// block) that are real devices: their symlink does not point under
// /devices/virtual/. That drops lo, docker0, bridges and veth pairs (which
// carry the same bytes as the NIC a second time) and loop/dm/md/zram disks
// (whose I/O also lands on the physical disk). nil means the directory could
// not be read.
func physicalNames(dir string) map[string]bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil || strings.Contains(target, "/devices/virtual/") {
			continue
		}
		out[e.Name()] = true
	}
	return out
}

// readNetDev sums receive/transmit bytes of /proc/net/dev. With physical
// interfaces known, only those count. A container whose only NIC is a veth
// has no physical interface; then every interface except lo counts, which is
// that container's own traffic.
func readNetDev(proc string, physical map[string]bool, c *counters) error {
	b, err := readProcFileRaw(filepath.Join(proc, "net", "dev"))
	if err != nil {
		return err
	}
	type row struct{ in, out uint64 }
	rows := map[string]row{}
	for _, line := range strings.Split(string(b), "\n") {
		name, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		f := strings.Fields(rest)
		if name == "" || name == "lo" || len(f) < 9 {
			continue
		}
		in, err1 := strconv.ParseUint(f[0], 10, 64)
		out, err2 := strconv.ParseUint(f[8], 10, 64)
		if err := errors.Join(err1, err2); err != nil {
			return fmt.Errorf("/proc/net/dev %s：%w", name, err)
		}
		rows[name] = row{in, out}
	}
	havePhysical := false
	for name := range rows {
		if physical[name] {
			havePhysical = true
			break
		}
	}
	for name, r := range rows {
		if havePhysical && !physical[name] {
			continue
		}
		c.netIn += r.in
		c.netOut += r.out
	}
	c.hasNet = true
	return nil
}

// readDiskStats sums the physical whole disks of /proc/diskstats: completed
// reads (field 4), sectors read (6), completed writes (8), sectors written
// (10). diskstats sectors are always 512 bytes. Partitions are not in
// /sys/block, so a disk is never counted twice through its partitions.
// Without /sys/block (nil) physical disks are unknown and the rates stay out.
func readDiskStats(proc string, disks map[string]bool, c *counters) error {
	if disks == nil {
		return nil
	}
	b, err := readProcFileRaw(filepath.Join(proc, "diskstats"))
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 10 || !disks[f[2]] {
			continue
		}
		var v [4]uint64
		for i, col := range []int{3, 5, 7, 9} {
			x, err := strconv.ParseUint(f[col], 10, 64)
			if err != nil {
				return fmt.Errorf("/proc/diskstats %s：%w", f[2], err)
			}
			v[i] = x
		}
		c.diskReads += v[0]
		c.diskRead += v[1] * 512
		c.diskWrites += v[2]
		c.diskWrite += v[3] * 512
	}
	c.hasDisk = true
	return nil
}

// procUnsupported: loomd starts no browser processes; browser panes are
// rendered by the Mac shell (WKWebView) or by the user's own browser.
var procUnsupported = []string{"browser"}

// procTree is the lazy tree when the kernel lists children per thread
// (CONFIG_PROC_CHILDREN; checked on our own process), else a full scan.
func procTree(proc string) (*tree, error) {
	if !hasProcChildren(proc) {
		procs, err := scanProcs(proc)
		if err != nil {
			return nil, err
		}
		return newTree(procs), nil
	}
	page := uint64(os.Getpagesize())
	return newLazyTree(func(pid int) (procSample, []int, bool) {
		p, ok := readStat(filepath.Join(proc, strconv.Itoa(pid), "stat"), page)
		if !ok {
			return p, nil, false
		}
		// Children are listed per thread: a Go process forks from any of them.
		return p, readTaskChildren(proc, pid), true
	}), nil
}

// readStat parses one /proc/<pid>/stat (see scanProcs); false for a process
// that is gone, a zombie, or a line it cannot read.
func readStat(path string, page uint64) (procSample, bool) {
	b, err := readProcFileRaw(path)
	if err != nil {
		return procSample{}, false
	}
	open := strings.IndexByte(string(b), '(')
	end := strings.LastIndexByte(string(b), ')')
	if open < 0 || end < open {
		return procSample{}, false
	}
	f := strings.Fields(string(b[end+1:]))
	if len(f) < 22 || f[0] == "Z" || f[0] == "X" {
		return procSample{}, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	ut, err2 := strconv.ParseUint(f[11], 10, 64)
	st, err3 := strconv.ParseUint(f[12], 10, 64)
	rss, err4 := strconv.ParseUint(f[21], 10, 64)
	if errors.Join(err1, err2, err3, err4) != nil {
		return procSample{}, false
	}
	return procSample{ppid: ppid, start: f[19], ticks: ut + st, hasTicks: true, rss: rss * page, comm: string(b[open+1 : end])}, true
}

// procCwd is the process's working directory, "" when it cannot be read.
func procCwd(proc string, pid int) string {
	dir, err := os.Readlink(filepath.Join(proc, strconv.Itoa(pid), "cwd"))
	if err != nil {
		return ""
	}
	return dir
}

// scanProcs reads /proc/<pid>/stat of every process: after the last ')' the
// fields are state(0) ppid(1) … utime(11) stime(12) … starttime(19)
// vsize(20) rss(21, pages). A process that exits during the scan is skipped.
func scanProcs(proc string) (map[int]procSample, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, fmt.Errorf("读取进程列表失败：%w", err)
	}
	page := uint64(os.Getpagesize())
	out := make(map[int]procSample, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !e.IsDir() {
			continue
		}
		if p, ok := readStat(filepath.Join(proc, e.Name(), "stat"), page); ok {
			out[pid] = p
		}
	}
	return out, nil
}
