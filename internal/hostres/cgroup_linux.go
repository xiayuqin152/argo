//go:build linux

package hostres

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// cgroupV1Unlimited is the smallest value a cgroup v1 "no limit" file uses
// (9223372036854771712 is the common page-aligned sentinel). Anything at or
// above it means the controller has no effective cap.
const cgroupV1Unlimited = uint64(1) << 60

// cgroupLayout is where this process's cgroup controllers live. Roots are
// mount directories (default /sys/fs/cgroup, remapped to an injected root in
// tests); paths are relative to their controller mount.
type cgroupLayout struct {
	v2Root        string
	v2Path        string
	memRoot       string
	memPath       string
	cpuRoot       string
	cpuPath       string
	cpuMountRoot  string
	acctRoot      string
	acctPath      string
	acctMountRoot string
}

// discoverCgroup resolves the current process's cgroup v2 unified directory
// and the cgroup v1 memory/cpu/cpuacct directories from proc/self/cgroup and
// proc/self/mountinfo. When those files are absent (or the injected tree only
// lays out controller files directly under root), controller directories are
// probed under root instead so unit tests stay deterministic.
func discoverCgroup(proc, root string) cgroupLayout {
	if root == "" {
		root = defaultCgroupRoot
	}
	root = filepath.Clean(root)
	layout := cgroupLayout{
		v2Root:        root,
		v2Path:        "/",
		memRoot:       root,
		memPath:       "/",
		cpuRoot:       root,
		cpuPath:       "/",
		cpuMountRoot:  "/",
		acctRoot:      root,
		acctPath:      "/",
		acctMountRoot: "/",
	}

	if b, err := readProcFileRaw(filepath.Join(proc, "self", "cgroup")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
			if len(parts) != 3 {
				continue
			}
			id, controllers, path := parts[0], parts[1], parts[2]
			if id == "0" && controllers == "" {
				layout.v2Path = path
				continue
			}
			if controllers == "" {
				continue
			}
			has := func(name string) bool {
				for _, c := range strings.Split(controllers, ",") {
					if strings.TrimSpace(c) == name {
						return true
					}
				}
				return false
			}
			if has("memory") {
				layout.memPath = path
			}
			if has("cpu") {
				layout.cpuPath = path
			}
			if has("cpuacct") {
				layout.acctPath = path
			}
		}
	}

	mounts := parseCgroupMountinfo(proc)
	if mp, _, rel, ok := matchCgroupMount(mounts, "cgroup2", "", layout.v2Path, root); ok {
		layout.v2Root, layout.v2Path = mp, rel
	} else {
		layout.v2Root = root
	}
	if mp, _, rel, ok := matchCgroupMount(mounts, "cgroup", "memory", layout.memPath, root); ok {
		layout.memRoot, layout.memPath = mp, rel
	} else {
		layout.memRoot = firstExistingDir(filepath.Join(root, "memory"), root)
	}
	if mp, mroot, rel, ok := matchCgroupMount(mounts, "cgroup", "cpu", layout.cpuPath, root); ok {
		layout.cpuRoot, layout.cpuPath, layout.cpuMountRoot = mp, rel, mroot
	} else {
		layout.cpuRoot = firstExistingDir(
			filepath.Join(root, "cpu,cpuacct"),
			filepath.Join(root, "cpuacct,cpu"),
			filepath.Join(root, "cpu"),
			root,
		)
	}
	if mp, mroot, rel, ok := matchCgroupMount(mounts, "cgroup", "cpuacct", layout.acctPath, root); ok {
		layout.acctRoot, layout.acctPath, layout.acctMountRoot = mp, rel, mroot
	} else {
		layout.acctRoot = firstExistingDir(
			filepath.Join(root, "cpu,cpuacct"),
			filepath.Join(root, "cpuacct,cpu"),
			filepath.Join(root, "cpuacct"),
			filepath.Join(root, "cpu"),
			root,
		)
	}
	return layout
}

type cgroupMount struct {
	root, point string
	fs, opts    string
}

// parseCgroupMountinfo parses the mountinfo fields we need: the mount root
// (field 3, the source cgroup path in the hierarchy) and mount point
// (field 4), both octal-unescaped, along with fstype and super options.
func parseCgroupMountinfo(proc string) []cgroupMount {
	b, err := readProcFileRaw(filepath.Join(proc, "self", "mountinfo"))
	if err != nil {
		return nil
	}
	var out []cgroupMount
	for _, line := range strings.Split(string(b), "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		f, g := strings.Fields(pre), strings.Fields(post)
		if len(f) < 5 || len(g) < 3 {
			continue
		}
		out = append(out, cgroupMount{
			root:  unescapeMountInfo(f[3]),
			point: unescapeMountInfo(f[4]),
			fs:    g[0],
			opts:  g[2],
		})
	}
	return out
}

// matchCgroupMount returns the first matching mount whose mount root contains
// cgroupPath, translated to rel within that mount. A bind-mounted container
// cgroup (mount root /docker/abc at /sys/fs/cgroup/memory) therefore maps
// cgroup path /docker/abc/sub to <mountpoint>/sub, not
// <mountpoint>/docker/abc/sub.
func matchCgroupMount(mounts []cgroupMount, fs, controller, cgroupPath, injectedRoot string) (mountPoint, mountRoot, rel string, ok bool) {
	for _, m := range mounts {
		if m.fs != fs {
			continue
		}
		if fs == "cgroup" && !hasMountOption(m.opts, controller) {
			continue
		}
		r, matched := cutCgroupRoot(cgroupPath, m.root)
		if !matched {
			continue
		}
		return remapMount(m.point, injectedRoot), cleanAbsCgroupPath(m.root), r, true
	}
	return "", "", "", false
}

func hasMountOption(opts, name string) bool {
	for _, o := range strings.Split(opts, ",") {
		if strings.TrimSpace(o) == name {
			return true
		}
	}
	return false
}

func cleanAbsCgroupPath(path string) string {
	return filepath.Clean("/" + path)
}

// cutCgroupRoot strips mountRoot from cgroupPath when mountRoot is an
// ancestor of (or equal to) cgroupPath and returns the remaining path rooted
// at "/". The boolean is false when the mount does not cover cgroupPath.
func cutCgroupRoot(cgroupPath, mountRoot string) (string, bool) {
	cgroupPath = cleanAbsCgroupPath(cgroupPath)
	mountRoot = cleanAbsCgroupPath(mountRoot)
	if mountRoot == "/" {
		return cgroupPath, true
	}
	if cgroupPath == mountRoot {
		return "/", true
	}
	prefix := mountRoot + "/"
	if strings.HasPrefix(cgroupPath, prefix) {
		return "/" + strings.TrimPrefix(cgroupPath, prefix), true
	}
	return "", false
}

func firstExistingDir(candidates ...string) string {
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return filepath.Clean(c)
		}
	}
	return filepath.Clean(candidates[len(candidates)-1])
}

// remapMount maps a mountinfo mount point under the real default root into an
// injected root. A custom cgroupRoot used in tests may lay controllers out
// under its own path, mirroring /sys/fs/cgroup.
func remapMount(mp, root string) string {
	mp = filepath.Clean(mp)
	root = filepath.Clean(root)
	if root == defaultCgroupRoot || mp == root || strings.HasPrefix(mp, root+string(filepath.Separator)) {
		return mp
	}
	if mp == defaultCgroupRoot || strings.HasPrefix(mp, defaultCgroupRoot+string(filepath.Separator)) {
		rel := strings.TrimPrefix(mp, defaultCgroupRoot)
		rel = strings.TrimPrefix(rel, string(filepath.Separator))
		return filepath.Join(root, rel)
	}
	base := filepath.Base(mp)
	if base == "memory" || base == "cpu" || base == "cpuacct" || base == "cpu,cpuacct" || base == "cpuacct,cpu" {
		return filepath.Join(root, base)
	}
	return mp
}

// unescapeMountInfo decodes the octal escapes mountinfo uses for spaces and
// special characters.
func unescapeMountInfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func cleanCgroupRel(path string) string {
	path = filepath.Clean("/" + path)
	rel := strings.TrimPrefix(path, "/")
	if rel == "" {
		return "."
	}
	return rel
}

func cgroupDir(root, rel string) string {
	return filepath.Join(filepath.Clean(root), cleanCgroupRel(rel))
}

// cgroupAncestors lists dir and every ancestor up to and including root.
func cgroupAncestors(dir, root string) []string {
	dir, root = filepath.Clean(dir), filepath.Clean(root)
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return []string{dir}
	}
	var out []string
	for cur := dir; ; cur = filepath.Dir(cur) {
		out = append(out, cur)
		if cur == root || filepath.Dir(cur) == cur {
			break
		}
	}
	return out
}

func readUintFile(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readCgroupLimitV2(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 || v >= cgroupV1Unlimited {
		return 0, false
	}
	return v, true
}

func readCgroupLimitV1(path string) (uint64, bool) {
	v, ok := readUintFile(path)
	if !ok || v == 0 || v >= cgroupV1Unlimited {
		return 0, false
	}
	return v, true
}

func readMemoryStat(path string) map[string]uint64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	out := map[string]uint64{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if v, err := strconv.ParseUint(f[1], 10, 64); err == nil {
			out[f[0]] = v
		}
	}
	return out
}

type cgroupMemorySample struct {
	limit, working, available uint64
	percent                   float64
}

func newCgroupMemorySample(limit, current, inactive uint64) cgroupMemorySample {
	working := uint64(0)
	if current > inactive {
		working = current - inactive
	}
	if working > limit {
		working = limit
	}
	return cgroupMemorySample{
		limit:     limit,
		working:   working,
		available: limit - working,
		percent:   percent(working, limit),
	}
}

// applyCgroupMemory replaces host memory figures with the tightest effective
// container cgroup limit when one is stricter than host memory. Each
// constrained ancestor contributes its own limit, current usage and
// reclaimable inactive_file cache, so a child cgroup with "max" still sees a
// constrained parent pod, and a constrained child still sees its own cap.
func applyCgroupMemory(mem Memory, proc, cgroupRoot string) Memory {
	if mem.TotalBytes == 0 {
		return mem
	}
	layout := discoverCgroup(proc, cgroupRoot)
	var best *cgroupMemorySample
	consider := func(c cgroupMemorySample) {
		if c.limit == 0 || c.limit >= mem.TotalBytes {
			return
		}
		if best == nil ||
			c.available < best.available ||
			(c.available == best.available && c.percent > best.percent) ||
			(c.available == best.available && c.percent == best.percent && c.limit < best.limit) {
			cc := c
			best = &cc
		}
	}

	v2Dir := cgroupDir(layout.v2Root, layout.v2Path)
	for _, dir := range cgroupAncestors(v2Dir, layout.v2Root) {
		limit, ok := readCgroupLimitV2(filepath.Join(dir, "memory.max"))
		if !ok || limit >= mem.TotalBytes {
			continue
		}
		current, ok := readUintFile(filepath.Join(dir, "memory.current"))
		if !ok {
			continue
		}
		stats := readMemoryStat(filepath.Join(dir, "memory.stat"))
		consider(newCgroupMemorySample(limit, current, stats["inactive_file"]))
	}

	v1Dir := cgroupDir(layout.memRoot, layout.memPath)
	for _, dir := range cgroupAncestors(v1Dir, layout.memRoot) {
		limit, ok := readCgroupLimitV1(filepath.Join(dir, "memory.limit_in_bytes"))
		if !ok || limit >= mem.TotalBytes {
			continue
		}
		current, ok := readUintFile(filepath.Join(dir, "memory.usage_in_bytes"))
		if !ok {
			continue
		}
		stats := readMemoryStat(filepath.Join(dir, "memory.stat"))
		inactive, hasTotal := stats["total_inactive_file"]
		if !hasTotal {
			inactive = stats["inactive_file"]
		}
		consider(newCgroupMemorySample(limit, current, inactive))
	}

	if best == nil {
		return mem
	}
	return Memory{
		TotalBytes:     best.limit,
		UsedBytes:      best.working,
		AvailableBytes: best.available,
		UsedPercent:    percent(best.working, best.limit),
	}
}

type cgroupCPU struct {
	quotaCores float64
	usageNS    uint64
}

func readCPUMax(path string) (quota, period uint64, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	f := strings.Fields(string(b))
	if len(f) < 2 || f[0] == "max" {
		return 0, 0, false
	}
	q, err := strconv.ParseUint(f[0], 10, 64)
	if err != nil || q == 0 {
		return 0, 0, false
	}
	p, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil || p == 0 {
		return 0, 0, false
	}
	return q, p, true
}

func readCgroupV1Quota(dir string) (quota, period uint64, ok bool) {
	qb, err := os.ReadFile(filepath.Join(dir, "cpu.cfs_quota_us"))
	if err != nil {
		return 0, 0, false
	}
	q, err := strconv.ParseInt(strings.TrimSpace(string(qb)), 10, 64)
	if err != nil || q <= 0 {
		return 0, 0, false
	}
	p, ok := readUintFile(filepath.Join(dir, "cpu.cfs_period_us"))
	if !ok || p == 0 {
		return 0, 0, false
	}
	return uint64(q), p, true
}

func readCPUStatUsage(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "usage_usec" {
			continue
		}
		v, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil || v > ^uint64(0)/1000 {
			return 0, false
		}
		return v * 1000, true
	}
	return 0, false
}

func v1CPUAcctDir(layout cgroupLayout, cpuLayerDir string) (string, bool) {
	rel, err := filepath.Rel(layout.cpuRoot, cpuLayerDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	// Translate the cpu layer to its absolute cgroup path, then to the
	// cpuacct mount's own root and relative path. This keeps ancestor layers
	// aligned when cpu and cpuacct are separate (possibly bind-mounted) mounts.
	layerPath := layout.cpuMountRoot
	if rel != "." && rel != "" {
		layerPath = filepath.Join(layerPath, rel)
	}
	acctRel, ok := cutCgroupRoot(layerPath, layout.acctMountRoot)
	if !ok {
		return "", false
	}
	return cgroupDir(layout.acctRoot, acctRel), true
}

// hostCPUCount counts the logical CPUs in proc/stat (cpu0, cpu1, ...), which
// reflects the host's CPU count rather than the process's cpuset affinity
// returned by runtime.NumCPU. Fake proc trees with only the aggregate "cpu "
// line fall back to runtime.NumCPU.
func hostCPUCount(proc string) int {
	b, err := readProcFileRaw(filepath.Join(proc, "stat"))
	if err == nil {
		n := 0
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) == 0 || !strings.HasPrefix(f[0], "cpu") || len(f[0]) == 3 {
				continue
			}
			if _, err := strconv.Atoi(f[0][3:]); err == nil {
				n++
			}
		}
		if n > 0 {
			return n
		}
	}
	return runtime.NumCPU()
}

// readCgroupCPU returns the tightest ancestor CPU quota in cores together with
// the cumulative usage of that constrained layer. Use only when the quota is
// stricter than the CPU count covered by proc/stat.
func readCgroupCPU(proc, cgroupRoot string) (cgroupCPU, bool) {
	layout := discoverCgroup(proc, cgroupRoot)

	var v2Quota float64
	var v2Dir string
	v2 := cgroupDir(layout.v2Root, layout.v2Path)
	for _, dir := range cgroupAncestors(v2, layout.v2Root) {
		q, p, ok := readCPUMax(filepath.Join(dir, "cpu.max"))
		if !ok {
			continue
		}
		cores := float64(q) / float64(p)
		if cores > 0 && (v2Dir == "" || cores < v2Quota) {
			v2Quota, v2Dir = cores, dir
		}
	}

	var v1Quota float64
	var v1Dir string
	cpuDir := cgroupDir(layout.cpuRoot, layout.cpuPath)
	for _, dir := range cgroupAncestors(cpuDir, layout.cpuRoot) {
		q, p, ok := readCgroupV1Quota(dir)
		if !ok {
			continue
		}
		cores := float64(q) / float64(p)
		if cores > 0 && (v1Dir == "" || cores < v1Quota) {
			v1Quota, v1Dir = cores, dir
		}
	}

	var quota float64
	var usageNS uint64
	var ok bool
	switch {
	case v2Dir != "" && (v1Dir == "" || v2Quota <= v1Quota):
		quota = v2Quota
		usageNS, ok = readCPUStatUsage(filepath.Join(v2Dir, "cpu.stat"))
	case v1Dir != "":
		quota = v1Quota
		if acctDir, mapped := v1CPUAcctDir(layout, v1Dir); mapped {
			usageNS, ok = readUintFile(filepath.Join(acctDir, "cpuacct.usage"))
		}
	}
	if !ok || quota <= 0 {
		return cgroupCPU{}, false
	}
	statCPUs := hostCPUCount(proc)
	if statCPUs > 0 && quota >= float64(statCPUs) {
		return cgroupCPU{}, false
	}
	return cgroupCPU{quotaCores: quota, usageNS: usageNS}, true
}

// attachCgroupCPU records the container CPU counters when a tighter quota is
// active. Any missing or unreadable cgroup file leaves the counters untouched
// so callers seamlessly fall back to /proc/stat.
func attachCgroupCPU(c *counters, proc, cgroupRoot string) {
	cc, ok := readCgroupCPU(proc, cgroupRoot)
	if !ok {
		return
	}
	c.cgroupCPUUsageNS = cc.usageNS
	c.cgroupQuotaCores = cc.quotaCores
	c.cgroupSampleAt = time.Now()
}
