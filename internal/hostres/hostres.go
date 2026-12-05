// Package hostres reports the dev machine's resources (docs/api.md v1.26
// item 6, U164/D71): load average, CPU, memory, disk and the RSS of loomd,
// ptyd and VS Code for the status bar item, and the machine monitor's
// minute history (metrics.go). Linux reads /proc, /sys and statfs; Darwin
// reads native sysctls and process info without starting an external command.
//
// GET /api/host/resources and GET /api/host/metrics are plain
// request/response endpoints. The web page fetches resources only while it is
// visible (web/js/hostres.js) and metrics only while the monitor is open
// (web/js/hostmetrics.js); the gateway control heartbeat stays a
// Mac-shell/loomd liveness channel.
package hostres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"loom/internal/apierr"
	"loom/internal/binname"
)

// Options configure a Module. Zero values select platform defaults.
type Options struct {
	Proc     string // Linux procfs root; ignored on Darwin
	DiskPath string // the one disk looked at when DiskUses is nil; / when empty
	// DiskUses lists the paths Argo writes to (FT47-01: state dir, temp dir,
	// project roots); each request stats them. nil: DiskPath only.
	DiskUses func() []DiskUse
	LoomdPID int               // loomd's own pid; os.Getpid() when zero
	PTYD     func() int        // ptyd's pid, 0 when it is not running; may be nil
	VSCode   func() int        // VS Code supervisor pid, 0 when not running; may be nil
	Index    func() IndexStats // code index counters; nil omits the index object
	Now      func() time.Time  // test hook
	CPUs     func() int        // usable CPUs; nil selects runtime.NumCPU
	Hostname func() (string, error)
	Sys      string                     // Linux sysfs root (physical NICs and disks); ignored on Darwin
	Interval time.Duration              // history spacing; DefaultInterval when zero
	Keep     int                        // history points kept; DefaultKeep when zero
	StateDir string                     // FT25-01: where minute points are persisted; empty: memory only
	Owners   func() (ProcOwners, error) // U166 process owners; nil: /api/host/processes is 503
	// Limits returns the dispatch limits (FT25-02: tasks.maxCPU, tasks.maxMem,
	// 0–1; tasks.maxLoad, 0 = off) from the one place they are configured.
	// nil: answers carry no levels.
	Limits func() (cpu, mem, maxLoad float64, err error)
}

// Load is the 1/5/15 minute load average and the CPUs it is measured
// against, so the page can show 「负载 26/64」 (OR-027).
type Load struct {
	One     float64 `json:"one"`
	Five    float64 `json:"five"`
	Fifteen float64 `json:"fifteen"`
	CPUs    int     `json:"cpus"`
}

// CPU is the busy share of all CPUs together over SpanSec seconds, the
// status bar's one reading (D71). IOWait is nil where the platform has no
// such counter (Darwin).
type CPU struct {
	Percent float64  `json:"percent"`
	IOWait  *float64 `json:"iowait"`
	SpanSec float64  `json:"spanSec"`
}

// Memory is physical memory in bytes. Used is Total - Available. On Linux
// Available is /proc/meminfo MemAvailable; on Darwin it is the kernel's free
// plus inactive page counts multiplied by the page size.
type Memory struct {
	TotalBytes     uint64  `json:"totalBytes"`
	UsedBytes      uint64  `json:"usedBytes"`
	AvailableBytes uint64  `json:"availableBytes"`
	UsedPercent    float64 `json:"usedPercent"`
}

// Disk is one filesystem Argo writes to (Path is its mount point).
// AvailableBytes is what an unprivileged process can still write; Users
// says what is on it (「状态目录」, 「12 个仓库」); Low is under 5 % or 5 GiB
// free (disks.go).
type Disk struct {
	Path           string   `json:"path"`
	TotalBytes     uint64   `json:"totalBytes"`
	UsedBytes      uint64   `json:"usedBytes"`
	AvailableBytes uint64   `json:"availableBytes"`
	UsedPercent    float64  `json:"usedPercent"`
	Users          []string `json:"users,omitempty"`
	Low            bool     `json:"low,omitempty"`
}

// Process is one Loom process. RSSBytes is the resident set of the process
// itself for loomd and ptyd, and of the whole process tree for VS Code (its
// server, extension host and helpers), which is what a user means by "VS
// Code's memory". ProcessCount is the number of processes summed.
type Process struct {
	Name         string `json:"name"`
	PID          int    `json:"pid,omitempty"`
	RSSBytes     uint64 `json:"rssBytes"`
	ProcessCount int    `json:"processCount"`
	Running      bool   `json:"running"`
}

// IndexStats are the counters the index manager exposes.
type IndexStats struct {
	Roots          int
	Files          int
	Symbols        int
	EstimatedBytes uint64
}

// Index reports loomd's code index (docs/api.md v1.26). The index runs in
// the loomd process, so the host resource reader cannot attribute a separate
// RSS to it: RSSBytes is deliberately null and SharedProcess says why. Roots,
// Files and Symbols are exact counts of the in-memory snapshots;
// EstimatedBytes is the documented estimate of the structures the index owns.
type Index struct {
	SharedProcess  bool    `json:"sharedProcess"`
	RSSBytes       *uint64 `json:"rssBytes"` // always null; see Estimate
	Roots          int     `json:"roots"`
	Files          int     `json:"files"`
	Symbols        int     `json:"symbols"`
	EstimatedBytes uint64  `json:"estimatedBytes"`
	Estimate       string  `json:"estimate"`
}

// IndexEstimate explains the formula behind Index.EstimatedBytes and the
// missing RSS in one string, so every client shows the same caveat.
const IndexEstimate = "根/文件/符号为当前内存索引的精确计数；内存估算按索引条目计算：每个文件 80 B + 文件路径字节 + 每个符号 64 B + 符号名与容器名字节。未去重 main/worktree 之间可能共享的符号 slice，也未计 Go 分配器、map/slice 扩容和字符串头等开销；它是索引条目的公式估算，不是真实内存、下界或 RSS。索引运行在 Argo 进程内，宿主资源接口无法单列它的真实 RSS。"

// Level is a 「偏高」 (Warn) and 「过高」 (Bad) percentage.
type Level struct {
	Warn float64 `json:"warn"`
	Bad  float64 `json:"bad"`
}

// Levels are what the status bar and the monitor colour with (FT25-02). The
// 偏高 line of CPU and memory is the dispatch limit; 过高 and the disk
// levels are fixed, and 过高 is never below 偏高. MaxLoad is tasks.maxLoad
// (load per CPU, 0 = off). Error says the config could not be read and the
// defaults are shown instead.
type Levels struct {
	CPU     Level   `json:"cpu"`
	Mem     Level   `json:"mem"`
	Disk    Level   `json:"disk"`
	MaxLoad float64 `json:"maxLoad,omitempty"`
	Error   string  `json:"error,omitempty"`
}

const (
	badCPU, badMem    = 90, 95
	warnDisk, badDisk = 85, 95
)

func (m *Module) levels() *Levels {
	if m.o.Limits == nil {
		return nil
	}
	cpu, mem, load, err := m.o.Limits()
	pct := func(v float64) float64 { return round(v*100, 1) }
	lv := &Levels{
		CPU:     Level{pct(cpu), max(pct(cpu), badCPU)},
		Mem:     Level{pct(mem), max(pct(mem), badMem)},
		Disk:    Level{warnDisk, badDisk},
		MaxLoad: load,
	}
	if err != nil {
		lv.Error = err.Error()
	}
	return lv
}

// Snapshot is one reading of the host.
type Snapshot struct {
	Host         string    `json:"host,omitempty"`
	At           time.Time `json:"at"`
	Load         Load      `json:"load"`
	CPU          *CPU      `json:"cpu"` // null until two readings at least a second apart exist
	Levels       *Levels   `json:"levels,omitempty"`
	Memory       Memory    `json:"memory"`
	Disk         Disk      `json:"disk"`  // the disk with the least room (Disks[0])
	Disks        []Disk    `json:"disks"` // every disk Argo writes to, least room first
	DiskProblems []string  `json:"diskProblems,omitempty"`
	Processes    []Process `json:"processes"`
	Index        *Index    `json:"index,omitempty"`
}

// Module serves the reading over HTTP (it is a server.Registrar).
type Module struct {
	o Options

	mu         sync.Mutex
	history    *ring
	minuteBase *counters    // the previous minute point's counters
	recent     [2]*counters // the last two readings of any kind, newest last
	current    *Point       // the last current reading, reused for currentReuse
	stop, done chan struct{}
	flushed    time.Time // newest point already in the store
	ticks      int       // minute points since the last flush
	topMu      sync.Mutex
	topPrev    map[procKey]uint64 // FT25-03: the previous minute's process ticks
	topPrevAt  time.Time
	procMu     sync.Mutex
	procPrev   map[procKey]uint64 // the previous /api/host/processes scan's CPU ticks
	procPrevAt time.Time
}

// New returns a module. It reads nothing until a request arrives or Start
// begins the minute sampler.
func New(o Options) *Module {
	if o.Proc == "" {
		o.Proc = "/proc"
	}
	if o.DiskPath == "" {
		o.DiskPath = "/"
	}
	if o.LoomdPID == 0 {
		o.LoomdPID = os.Getpid()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.CPUs == nil {
		o.CPUs = runtime.NumCPU
	}
	if o.Hostname == nil {
		o.Hostname = os.Hostname
	}
	if o.Sys == "" {
		o.Sys = "/sys"
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
		if runtime.GOOS == "darwin" {
			o.Interval = 30 * time.Second
		}
	}
	if o.Keep <= 0 {
		o.Keep = DefaultKeep
		if runtime.GOOS == "darwin" {
			o.Keep = 2880 // 24 hours at one point every 30 seconds
		}
	}
	return &Module{o: o, history: newRing(o.Keep)}
}

// Register mounts GET /api/host/resources, /api/host/metrics and
// /api/host/processes. The
// caller wraps the mux in the token auth guard like every other route.
func (m *Module) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/host/resources", m.handle)
	mux.HandleFunc("GET /api/host/metrics", m.handleMetrics)
	mux.HandleFunc("GET /api/host/processes", m.handleProcesses)
}

func (m *Module) handle(w http.ResponseWriter, r *http.Request) {
	s, err := m.Snapshot()
	if err != nil {
		apierr.Write(w, http.StatusInternalServerError, err)
		return
	}
	// Resource numbers are only useful fresh; never let a proxy or the
	// WebView reuse an older response.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ReadLoad reads the machine's load average once, without a Module. Task
// admission (tasks.maxLoad) uses it.
func ReadLoad() (Load, error) { return readLoad("/proc") }

// Snapshot reads the current host state. CPU comes from the same current
// reading the monitor uses (Current), so the bar and the monitor agree.
func (m *Module) Snapshot() (Snapshot, error) {
	cur, disks, problems, err := m.currentWithDisks()
	if err != nil {
		return Snapshot{}, err
	}
	mem, err := readMemory(m.o.Proc)
	if err != nil {
		return Snapshot{}, err
	}
	if disks == nil {
		disks, problems, err = m.disks()
		if err != nil {
			return Snapshot{}, err
		}
	}
	host, _ := m.o.Hostname()
	s := Snapshot{Host: host, At: m.o.Now().UTC(), Load: cur.Load, Memory: mem, Disk: disks[0], Disks: disks, DiskProblems: problems, Levels: m.levels()}
	if cur.CPU != nil {
		s.CPU = &CPU{Percent: *cur.CPU, IOWait: cur.IOWait, SpanSec: cur.SpanSec}
	}
	for _, spec := range []struct {
		name string
		pid  int
		tree bool
	}{
		{binname.Name, m.o.LoomdPID, false},
		{"ptyd", pidOf(m.o.PTYD), false},
		{"vscode", pidOf(m.o.VSCode), true},
	} {
		p, err := m.readProcess(spec.name, spec.pid, spec.tree)
		if err != nil {
			return Snapshot{}, fmt.Errorf("读取 %s 进程资源失败：%w", spec.name, err)
		}
		s.Processes = append(s.Processes, p)
	}
	if m.o.Index != nil {
		st := m.o.Index()
		s.Index = &Index{
			SharedProcess:  true,
			Roots:          st.Roots,
			Files:          st.Files,
			Symbols:        st.Symbols,
			EstimatedBytes: st.EstimatedBytes,
			Estimate:       IndexEstimate,
		}
	}
	return s, nil
}

func pidOf(f func() int) int {
	if f == nil {
		return 0
	}
	return f()
}

// readProcess reports one process, or the tree below it when tree is set.
func (m *Module) readProcess(name string, pid int, tree bool) (Process, error) {
	p := Process{Name: name, PID: pid}
	if pid <= 0 {
		return p, nil
	}
	rss, count, running, err := readProcessTree(m.o.Proc, pid, tree)
	if err != nil {
		// A process that exited is reported as not running by readProcessTree.
		// Any other error, including permission/visibility failures, is
		// surfaced instead of being disguised as a stopped process with 0 B.
		return p, err
	}
	p.RSSBytes, p.ProcessCount, p.Running = rss, count, running
	if !running {
		p.PID = 0
	}
	return p, nil
}

// disks reads every disk Argo writes to; an error only when none could be
// read.
func (m *Module) disks() ([]Disk, []string, error) {
	uses := []DiskUse{{Path: m.o.DiskPath, Role: "根目录"}}
	if m.o.DiskUses != nil {
		uses = m.o.DiskUses()
	}
	byDev := make(map[uint64]fsStat, 4)
	cachedStatFS := func(path string) (fsStat, error) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return fsStat{}, err
		}
		dev, err := devOf(real)
		if err != nil {
			return fsStat{}, err
		}
		if st, ok := byDev[dev]; ok {
			return st, nil
		}
		st, err := statFS(real)
		if err != nil {
			return fsStat{}, err
		}
		byDev[dev] = st
		return st, nil
	}
	disks, problems := readDisks(uses, cachedStatFS)
	if len(disks) == 0 {
		return nil, problems, fmt.Errorf("读取磁盘失败：%v", problems)
	}
	return disks, problems, nil
}

func percent(part, whole uint64) float64 {
	if whole == 0 {
		return 0
	}
	return float64(int64(float64(part)/float64(whole)*1000+0.5)) / 10
}
