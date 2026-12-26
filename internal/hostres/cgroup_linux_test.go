//go:build linux

package hostres

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func procStatContent(cpus int) string {
	var b strings.Builder
	b.WriteString("cpu  1000 100 500 8000 400 0 0 0 0 0\n")
	for i := 0; i < cpus; i++ {
		b.WriteString("cpu")
		b.WriteString(strconv.Itoa(i))
		b.WriteString(" 10 1 5 80 4 0 0 0 0 0\n")
	}
	return b.String()
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func fakeCgroupProc(t *testing.T, meminfo string) string {
	t.Helper()
	proc := t.TempDir()
	if meminfo == "" {
		meminfo = "MemTotal:       16777216 kB\nMemFree:         8388608 kB\nMemAvailable:    8388608 kB\n"
	}
	writeTestFile(t, filepath.Join(proc, "meminfo"), meminfo)
	writeTestFile(t, filepath.Join(proc, "stat"), procStatContent(64))
	return proc
}

func TestCgroupV2MemoryLimitDeductsInactiveFile(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/app\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	const gib = uint64(1) << 30
	writeTestFile(t, filepath.Join(cg, "app", "memory.max"), "1073741824\n")
	writeTestFile(t, filepath.Join(cg, "app", "memory.current"), "943718400\n") // 900 MiB
	writeTestFile(t, filepath.Join(cg, "app", "memory.stat"),
		"anon 629145600\ninactive_file 314572800\nactive_file 10485760\n")

	mem, err := readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	// working = 900 MiB - 300 MiB inactive_file = 600 MiB; page cache is not used.
	if mem.TotalBytes != gib || mem.UsedBytes != 600<<20 || mem.AvailableBytes != gib-600<<20 {
		t.Fatalf("memory = %+v", mem)
	}
	if mem.UsedPercent != 58.6 {
		t.Fatalf("used percent = %v, want 58.6", mem.UsedPercent)
	}
}

func TestCgroupV2MaxFallsBackToHostMeminfo(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	writeTestFile(t, filepath.Join(cg, "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(cg, "memory.current"), "524288000\n")

	mem, err := readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	const gib = uint64(1) << 30
	if mem.TotalBytes != 16*gib || mem.AvailableBytes != 8*gib || mem.UsedBytes != 8*gib || mem.UsedPercent != 50 {
		t.Fatalf("memory = %+v", mem)
	}
}

func TestCgroupV2NestedAncestorLimit(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/kubepods/pod/ctr\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	base := filepath.Join(cg, "kubepods", "pod")
	const gib = uint64(1) << 30
	// Child has no own limit; its pod parent is capped at 4 GiB and 3.5 GiB used.
	writeTestFile(t, filepath.Join(base, "ctr", "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(base, "ctr", "memory.current"), "104857600\n")
	writeTestFile(t, filepath.Join(base, "ctr", "memory.stat"), "inactive_file 0\n")
	writeTestFile(t, filepath.Join(base, "memory.max"), "4294967296\n")
	writeTestFile(t, filepath.Join(base, "memory.current"), "3758096384\n") // 3.5 GiB
	writeTestFile(t, filepath.Join(base, "memory.stat"), "inactive_file 0\n")

	mem, err := readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if mem.TotalBytes != 4*gib || mem.UsedBytes != 3758096384 || mem.AvailableBytes != 536870912 || mem.UsedPercent != 87.5 {
		t.Fatalf("parent-limited memory = %+v", mem)
	}

	// A tighter child limit wins over the parent's roomier remaining space.
	writeTestFile(t, filepath.Join(base, "ctr", "memory.max"), "1073741824\n")
	writeTestFile(t, filepath.Join(base, "ctr", "memory.current"), "943718400\n") // 900 MiB
	mem, err = readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if mem.TotalBytes != gib || mem.UsedBytes != 900<<20 || mem.AvailableBytes != 124<<20 || mem.UsedPercent != 87.9 {
		t.Fatalf("child-limited memory = %+v", mem)
	}
}

func TestCgroupV1MemoryLimitAndUnlimitedSentinel(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"),
		"12:memory:/docker/abc\n11:cpu,cpuacct:/docker/abc\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n"+
			"31 25 0:27 / /sys/fs/cgroup/cpu,cpuacct rw - cgroup cgroup rw,cpu,cpuacct\n")
	cg := t.TempDir()
	memDir := filepath.Join(cg, "memory", "docker", "abc")
	writeTestFile(t, filepath.Join(memDir, "memory.limit_in_bytes"), "2147483648\n")
	writeTestFile(t, filepath.Join(memDir, "memory.usage_in_bytes"), "1073741824\n")
	writeTestFile(t, filepath.Join(memDir, "memory.stat"),
		"total_inactive_file 536870912\ninactive_file 104857600\n")

	mem, err := readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	const gib = uint64(1) << 30
	if mem.TotalBytes != 2*gib || mem.UsedBytes != 512<<20 || mem.AvailableBytes != 1536<<20 || mem.UsedPercent != 25 {
		t.Fatalf("v1 memory = %+v", mem)
	}

	// The v1 page-aligned sentinel means unlimited: fall back to host memory.
	writeTestFile(t, filepath.Join(memDir, "memory.limit_in_bytes"), "9223372036854771712\n")
	mem, err = readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if mem.TotalBytes != 16*gib || mem.AvailableBytes != 8*gib || mem.UsedBytes != 8*gib || mem.UsedPercent != 50 {
		t.Fatalf("v1 unlimited memory = %+v", mem)
	}
}

func TestMeminfoFallbackWithoutMemAvailable(t *testing.T) {
	proc := fakeCgroupProc(t,
		"MemTotal:       1000000 kB\n"+
			"MemFree:         100000 kB\n"+
			"Buffers:          50000 kB\n"+
			"Cached:          200000 kB\n"+
			"SReclaimable:     30000 kB\n")
	mem, err := readMemoryFor(proc, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const kb = uint64(1024)
	// available = free + buffers + cached + sreclaimable = 380000 kB.
	if mem.TotalBytes != 1000000*kb || mem.AvailableBytes != 380000*kb || mem.UsedBytes != 620000*kb || mem.UsedPercent != 62 {
		t.Fatalf("missing MemAvailable memory = %+v", mem)
	}
}

func TestMeminfoAvailableZeroIsNotMissing(t *testing.T) {
	proc := fakeCgroupProc(t,
		"MemTotal:       1000000 kB\n"+
			"MemFree:         100000 kB\n"+
			"Buffers:          50000 kB\n"+
			"Cached:          200000 kB\n"+
			"SReclaimable:     30000 kB\n"+
			"MemAvailable:         0 kB\n")
	mem, err := readMemoryFor(proc, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const kb = uint64(1024)
	if mem.TotalBytes != 1000000*kb || mem.AvailableBytes != 0 || mem.UsedBytes != 1000000*kb || mem.UsedPercent != 100 {
		t.Fatalf("MemAvailable=0 memory = %+v", mem)
	}
}

func TestCgroupCPUQuotaPercentDifferential(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/app\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	app := filepath.Join(cg, "app")
	writeTestFile(t, filepath.Join(app, "cpu.max"), "200000 100000\n") // 2 cores
	writeTestFile(t, filepath.Join(app, "cpu.stat"), "usage_usec 1000000\n")

	a, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if a.cgroupQuotaCores != 2 || a.cgroupCPUUsageNS != 1_000_000*1000 || a.cgroupSampleAt.IsZero() {
		t.Fatalf("first cgroup CPU counters = %+v", a)
	}

	// 10 s later one full core was consumed: 10s / (10s * 2 cores) = 50%.
	writeTestFile(t, filepath.Join(app, "cpu.stat"), "usage_usec 11000000\n")
	b, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1000, 0)
	a.cgroupSampleAt, b.cgroupSampleAt = t0, t0.Add(10*time.Second)
	a.at, b.at = t0, t0.Add(10*time.Second)
	// Keep /proc/stat unchanged so only the cgroup path can produce a rate.
	if b.cpuTotal != a.cpuTotal {
		t.Fatalf("/proc/stat moved: %d -> %d", a.cpuTotal, b.cpuTotal)
	}
	var p Point
	fillRates(&p, a, b)
	if p.CPU == nil || *p.CPU != 50 || p.IOWait != nil {
		t.Fatalf("fillRates cgroup CPU = %v iowait=%v, want 50/nil", deref(p.CPU), deref(p.IOWait))
	}
	mem := Memory{TotalBytes: 16 << 30, UsedBytes: 8 << 30, AvailableBytes: 8 << 30, UsedPercent: 50}
	u, err := usageFrom(a, b, mem)
	if err != nil {
		t.Fatal(err)
	}
	if u.CPUPercent != 50 || u.SpanSec != 10 {
		t.Fatalf("usageFrom cgroup = %+v", u)
	}
}

func TestCgroupV1CPUQuotaPercentDifferential(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"),
		"12:memory:/docker/abc\n11:cpu,cpuacct:/docker/abc\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n"+
			"31 25 0:27 / /sys/fs/cgroup/cpu,cpuacct rw - cgroup cgroup rw,cpu,cpuacct\n")
	cg := t.TempDir()
	dir := filepath.Join(cg, "cpu,cpuacct", "docker", "abc")
	writeTestFile(t, filepath.Join(dir, "cpu.cfs_quota_us"), "200000\n")
	writeTestFile(t, filepath.Join(dir, "cpu.cfs_period_us"), "100000\n")
	writeTestFile(t, filepath.Join(dir, "cpuacct.usage"), "1000000000\n")

	a, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if a.cgroupQuotaCores != 2 || a.cgroupCPUUsageNS != 1_000_000_000 {
		t.Fatalf("first v1 cgroup CPU counters = %+v", a)
	}
	writeTestFile(t, filepath.Join(dir, "cpuacct.usage"), "11000000000\n")
	b, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(2000, 0)
	a.cgroupSampleAt, b.cgroupSampleAt = t0, t0.Add(10*time.Second)
	a.at, b.at = t0, t0.Add(10*time.Second)
	var p Point
	fillRates(&p, a, b)
	if p.CPU == nil || *p.CPU != 50 || p.IOWait != nil {
		t.Fatalf("v1 fillRates cgroup CPU = %v iowait=%v, want 50/nil", deref(p.CPU), deref(p.IOWait))
	}
	u, err := usageFrom(a, b, Memory{TotalBytes: 1 << 30, UsedPercent: 10})
	if err != nil || u.CPUPercent != 50 {
		t.Fatalf("v1 usageFrom cgroup = %+v %v", u, err)
	}
}

func TestCgroupCPUMaxFallsBackToProcStat(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	writeTestFile(t, filepath.Join(cg, "cpu.max"), "max 100000\n")
	writeTestFile(t, filepath.Join(cg, "cpu.stat"), "usage_usec 1000000\n")

	a, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if a.cgroupQuotaCores != 0 || !a.cgroupSampleAt.IsZero() || a.cgroupCPUUsageNS != 0 {
		t.Fatalf("max quota must not enable cgroup CPU: %+v", a)
	}
	t0 := time.Unix(3000, 0)
	a.at = t0
	b := a
	b.at = t0.Add(10 * time.Second)
	b.cpuTotal += 1000 // 250 busy, 750 idle → 25% via /proc/stat
	b.cpuIdle += 750
	b.cpuIOWait += 0
	var p Point
	fillRates(&p, a, b)
	if p.CPU == nil || *p.CPU != 25 {
		t.Fatalf("fallback CPU = %v, want 25", deref(p.CPU))
	}

	// v1 quota -1 is also unlimited and falls back to /proc/stat.
	proc2 := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc2, "self", "cgroup"), "11:cpu,cpuacct:/\n")
	writeTestFile(t, filepath.Join(proc2, "self", "mountinfo"),
		"31 25 0:27 / /sys/fs/cgroup/cpu,cpuacct rw - cgroup cgroup rw,cpu,cpuacct\n")
	cg2 := t.TempDir()
	dir := filepath.Join(cg2, "cpu,cpuacct")
	writeTestFile(t, filepath.Join(dir, "cpu.cfs_quota_us"), "-1\n")
	writeTestFile(t, filepath.Join(dir, "cpu.cfs_period_us"), "100000\n")
	writeTestFile(t, filepath.Join(dir, "cpuacct.usage"), "1000000000\n")
	c, err := readCPUCountersFor(proc2, cg2)
	if err != nil {
		t.Fatal(err)
	}
	if c.cgroupQuotaCores != 0 || !c.cgroupSampleAt.IsZero() {
		t.Fatalf("v1 unlimited quota must not enable cgroup CPU: %+v", c)
	}
}

func TestCgroupCPUUnreadableFallsBackWithoutError(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/app\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	writeTestFile(t, filepath.Join(cg, "app", "cpu.max"), "100000 100000\n")
	// cpu.stat is missing: no error, counters stay on /proc/stat.
	c, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if !c.hasCPU || c.cgroupQuotaCores != 0 || !c.cgroupSampleAt.IsZero() {
		t.Fatalf("missing cpu.stat must fall back cleanly: %+v", c)
	}
}

func TestModuleSnapshotUsesCgroupMemory(t *testing.T) {
	proc := fakeProc(t)
	baseCounters().write(t, proc)
	cg := t.TempDir()
	writeTestFile(t, filepath.Join(cg, "memory.max"), "1073741824\n")
	writeTestFile(t, filepath.Join(cg, "memory.current"), "943718400\n")
	writeTestFile(t, filepath.Join(cg, "memory.stat"), "inactive_file 314572800\n")
	clk := &clock{t: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)}
	m := New(Options{
		Proc: proc, Cgroup: cg, Sys: standardSys(t), DiskPath: t.TempDir(), LoomdPID: 100,
		Now: clk.now, CPUs: func() int { return 64 }, Hostname: func() (string, error) { return "test-host", nil },
	})
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Memory.TotalBytes != 1<<30 || s.Memory.UsedBytes != 600<<20 || s.Memory.AvailableBytes != (1<<30)-(600<<20) {
		t.Fatalf("snapshot memory = %+v", s.Memory)
	}
}

func TestCgroupV1MemorySubpathBindMount(t *testing.T) {
	cases := []struct {
		name, cgroupPath, rel string
	}{
		{"exact root", "/docker/abc", ""},
		{"subpath", "/docker/abc/sub", "sub"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proc := fakeCgroupProc(t, "")
			writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "12:memory:"+tc.cgroupPath+"\n")
			// The host bind-mounts /sys/fs/cgroup/memory/docker/abc at the
			// container's /sys/fs/cgroup/memory; mount root is /docker/abc.
			writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
				"30 25 0:26 /docker/abc /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n")
			cg := t.TempDir()
			dir := filepath.Join(cg, "memory", tc.rel)
			writeTestFile(t, filepath.Join(dir, "memory.limit_in_bytes"), "1073741824\n")
			writeTestFile(t, filepath.Join(dir, "memory.usage_in_bytes"), "943718400\n")
			writeTestFile(t, filepath.Join(dir, "memory.stat"), "total_inactive_file 314572800\n")

			mem, err := readMemoryFor(proc, cg)
			if err != nil {
				t.Fatal(err)
			}
			const gib = uint64(1) << 30
			if mem.TotalBytes != gib || mem.UsedBytes != 600<<20 || mem.AvailableBytes != gib-600<<20 || mem.UsedPercent != 58.6 {
				t.Fatalf("bind-mounted v1 memory = %+v", mem)
			}
			if _, err := os.Stat(filepath.Join(cg, "memory", "docker", "abc")); err == nil {
				t.Fatal("must not look under the duplicate full cgroup path")
			}
		})
	}
}

func TestCgroupV2SubpathBindMountSkipsUnrelatedMountRoot(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/kubepods/pod/ctr\n")
	// The first cgroup2 mount does not cover the process path and must be
	// skipped; the second mount root /kubepods/pod maps /kubepods/pod/ctr to
	// <mountpoint>/ctr.
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"29 25 0:25 /other /sys/fs/cgroup/other rw - cgroup2 cgroup rw\n"+
			"30 25 0:26 /kubepods/pod /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	dir := filepath.Join(cg, "ctr")
	writeTestFile(t, filepath.Join(dir, "memory.max"), "1073741824\n")
	writeTestFile(t, filepath.Join(dir, "memory.current"), "943718400\n")
	writeTestFile(t, filepath.Join(dir, "memory.stat"), "inactive_file 314572800\n")

	mem, err := readMemoryFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	const gib = uint64(1) << 30
	if mem.TotalBytes != gib || mem.UsedBytes != 600<<20 || mem.AvailableBytes != gib-600<<20 || mem.UsedPercent != 58.6 {
		t.Fatalf("bind-mounted v2 memory = %+v", mem)
	}
	if _, err := os.Stat(filepath.Join(cg, "kubepods", "pod", "ctr")); err == nil {
		t.Fatal("must not look under the duplicate full cgroup path")
	}
}

func TestCgroupCPUQuotaUsesProcStatCPUCount(t *testing.T) {
	proc := fakeCgroupProc(t, "") // includes cpu0..cpu63 lines
	if got := hostCPUCount(proc); got != 64 {
		t.Fatalf("hostCPUCount = %d, want 64", got)
	}
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"), "0::/app\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup rw\n")
	cg := t.TempDir()
	app := filepath.Join(cg, "app")
	// A 2-core quota on a 64-CPU /proc/stat must be enabled even if the
	// process's own cpuset/runtime.NumCPU is only 2 cores.
	writeTestFile(t, filepath.Join(app, "cpu.max"), "200000 100000\n")
	writeTestFile(t, filepath.Join(app, "cpu.stat"), "usage_usec 1000000\n")
	a, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if a.cgroupQuotaCores != 2 || a.cgroupCPUUsageNS != 1_000_000*1000 {
		t.Fatalf("2-core quota on 64-CPU stat: %+v", a)
	}

	// Aggregate-only fake proc/stat falls back to runtime.NumCPU.
	procOnlyAggregate := t.TempDir()
	writeTestFile(t, filepath.Join(procOnlyAggregate, "stat"), "cpu  1000 100 500 8000 400 0 0 0 0 0\n")
	if got := hostCPUCount(procOnlyAggregate); got != runtime.NumCPU() {
		t.Fatalf("aggregate-only hostCPUCount = %d, want runtime.NumCPU() = %d", got, runtime.NumCPU())
	}
}

func TestCgroupV1CPUSeparateMountRootsAncestorMapping(t *testing.T) {
	proc := fakeCgroupProc(t, "")
	writeTestFile(t, filepath.Join(proc, "self", "cgroup"),
		"12:memory:/docker/abc/sub\n"+
			"11:cpu:/docker/abc/sub\n"+
			"10:cpuacct:/docker/abc/sub\n")
	writeTestFile(t, filepath.Join(proc, "self", "mountinfo"),
		"30 25 0:26 /docker/abc/sub /sys/fs/cgroup/memory rw - cgroup cgroup rw,memory\n"+
			"31 25 0:27 /docker/abc /sys/fs/cgroup/cpu rw - cgroup cgroup rw,cpu\n"+
			"32 25 0:28 / /sys/fs/cgroup/cpuacct rw - cgroup cgroup rw,cpuacct\n")
	cg := t.TempDir()
	// The quota lives on the cpu mount's root layer (cgroup path
	// /docker/abc), whose cpuacct usage is at /docker/abc/cpuacct.usage.
	cpuMount := filepath.Join(cg, "cpu")
	writeTestFile(t, filepath.Join(cpuMount, "cpu.cfs_quota_us"), "200000\n")
	writeTestFile(t, filepath.Join(cpuMount, "cpu.cfs_period_us"), "100000\n")
	writeTestFile(t, filepath.Join(cpuMount, "sub", "cpu.cfs_quota_us"), "-1\n")

	acctAncestor := filepath.Join(cg, "cpuacct", "docker", "abc", "cpuacct.usage")
	acctCurrent := filepath.Join(cg, "cpuacct", "docker", "abc", "sub", "cpuacct.usage")
	writeTestFile(t, acctAncestor, "1000000000\n")
	writeTestFile(t, acctCurrent, "999999999999\n") // decoy: wrong layer

	a, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	if a.cgroupQuotaCores != 2 || a.cgroupCPUUsageNS != 1_000_000_000 {
		t.Fatalf("first v1 separate-mount CPU counters = %+v", a)
	}
	writeTestFile(t, acctAncestor, "11000000000\n")
	writeTestFile(t, acctCurrent, "999999999999\n")
	b, err := readCPUCountersFor(proc, cg)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(4000, 0)
	a.cgroupSampleAt, b.cgroupSampleAt = t0, t0.Add(10*time.Second)
	a.at, b.at = t0, t0.Add(10*time.Second)
	var p Point
	fillRates(&p, a, b)
	if p.CPU == nil || *p.CPU != 50 || p.IOWait != nil {
		t.Fatalf("v1 separate-mount fillRates CPU = %v iowait=%v, want 50/nil", deref(p.CPU), deref(p.IOWait))
	}
}
