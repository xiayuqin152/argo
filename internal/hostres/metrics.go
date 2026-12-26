package hostres

import (
	"log"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"time"
	"unsafe"
)

// Machine monitor (U164/D71): CPU busy and I/O wait, load, memory, the root
// filesystem, network in/out and disk read/write bytes and IOPS of this dev
// machine. Each loomd samples its own host.
//
// Cost model. loomd takes one point a minute on the wall-clock minute and
// keeps the last Keep points in memory (a ring, nothing is written to disk).
// Nothing else runs on a timer: the "current" reading is taken when a client
// asks for it (GET /api/host/metrics or /api/host/resources) and reused for
// currentReuse, so N windows polling every RefreshSec read the counters at
// most once per currentReuse. With no client asking there is no 5 s work at
// all, only the minute point.

const (
	// DefaultInterval is the spacing of history points.
	DefaultInterval = time.Minute
	// DefaultKeep points cover 24 hours (FT25-01); with about 20 numbers a
	// point that is a few hundred KB of memory.
	DefaultKeep = 1440
	// RefreshSec is how often an open monitor page asks for the current
	// reading. The server does not run anything at this cadence itself.
	RefreshSec = 5
	// A current reading this fresh answers every client.
	currentReuse = 2 * time.Second
	// A rate needs this much time between two readings to mean anything.
	minSpan = time.Second
)

// Point is one reading. Rates (CPU, IOWait, Net*, Disk*) are averages over
// SpanSec seconds ending at At; gauges (load, memory, disk usage) are the value
// at At. A nil rate is either unsupported on this platform (listed in
// Metrics.Unsupported) or has no baseline yet: the first reading after start,
// or a counter that went backwards (an interface or disk disappeared).
type Point struct {
	At           time.Time `json:"at"`
	SpanSec      float64   `json:"spanSec"`
	CPU          *float64  `json:"cpu"`    // busy percent of all CPUs together, 0–100
	IOWait       *float64  `json:"iowait"` // percent of CPU time idle while waiting for I/O
	Load         Load      `json:"load"`
	MemUsed      uint64    `json:"memUsed"`
	MemTotal     uint64    `json:"memTotal"`
	MemPercent   float64   `json:"memPercent"`
	DiskUsed     uint64    `json:"diskUsed"`
	DiskTotal    uint64    `json:"diskTotal"`
	DiskPercent  float64   `json:"diskPercent"` // df arithmetic, see readDisk
	NetIn        *float64  `json:"netIn"`       // bytes/s
	NetOut       *float64  `json:"netOut"`      // bytes/s
	DiskRead     *float64  `json:"diskRead"`    // bytes/s
	DiskWrite    *float64  `json:"diskWrite"`   // bytes/s
	DiskReadOps  *float64  `json:"diskReadOps"` // completed reads/s
	DiskWriteOps *float64  `json:"diskWriteOps"`
	Max          *PointMax `json:"max,omitempty"` // aggregated points only
	Top          []TopUse  `json:"top,omitempty"` // minute points: who used the CPU (FT25-03)
}

// PointMax is the largest reading inside an aggregated point's bucket.
type PointMax struct {
	CPU     *float64 `json:"cpu"`
	MemUsed uint64   `json:"memUsed"`
	NetIn   *float64 `json:"netIn"`
	NetOut  *float64 `json:"netOut"`
}

// Metrics is the GET /api/host/metrics answer.
type Metrics struct {
	Host         string   `json:"host,omitempty"`
	CPUs         int      `json:"cpus"`
	DiskPath     string   `json:"diskPath"` // the mount of Disks[0]
	Disks        []Disk   `json:"disks"`
	DiskProblems []string `json:"diskProblems,omitempty"` // paths whose disk could not be read
	IntervalSec  int      `json:"intervalSec"`
	RefreshSec   int      `json:"refreshSec"`
	StepSec      int      `json:"stepSec"` // spacing of History: intervalSec, or the asked-for step
	Keep         int      `json:"keep"`
	Unsupported  []string `json:"unsupported,omitempty"`
	Levels       *Levels  `json:"levels,omitempty"`
	Current      Point    `json:"current"`
	History      []Point  `json:"history"`
}

// counters are the raw cumulative values rates are computed from.
type counters struct {
	at                time.Time
	cpuTotal, cpuIdle uint64 // clock ticks; idle excludes iowait
	cpuIOWait         uint64
	hasCPU, hasIOWait bool
	// Container CPU quota sample: cumulative usage of the tightest constrained
	// cgroup layer, the wall sample time and its quota in cores. Zero values
	// mean no container quota is active and rates come from /proc/stat.
	cgroupCPUUsageNS uint64
	cgroupSampleAt   time.Time
	cgroupQuotaCores float64
	netIn, netOut    uint64 // bytes
	hasNet           bool
	diskRead         uint64 // bytes
	diskWrite        uint64
	diskReads        uint64 // completed operations
	diskWrites       uint64
	hasDisk          bool
}

// ring keeps the newest len(buf) points in arrival order.
type ring struct {
	buf   []Point
	start int
	n     int
}

func newRing(keep int) *ring { return &ring{buf: make([]Point, keep)} }

func (r *ring) push(p Point) {
	if r.n < len(r.buf) {
		r.buf[(r.start+r.n)%len(r.buf)] = p
		r.n++
		return
	}
	r.buf[r.start] = p
	r.start = (r.start + 1) % len(r.buf)
}

// after copies the points newer than since, oldest first.
func (r *ring) after(since time.Time) []Point {
	count := 0
	for i := 0; i < r.n; i++ {
		if r.buf[(r.start+i)%len(r.buf)].At.After(since) {
			count++
		}
	}
	out := make([]Point, 0, count)
	for i := 0; i < r.n; i++ {
		p := r.buf[(r.start+i)%len(r.buf)]
		if p.At.After(since) {
			out = append(out, p)
		}
	}
	return out
}

// sampleAtWithDisks reads counters and gauges once, returning the disks and
// disk problems read during the sample so callers do not re-stat them on fresh
// readings.
func (m *Module) sampleAtWithDisks(now time.Time, base *counters) (Point, counters, []Disk, []string, error) {
	load, err := readLoad(m.o.Proc)
	if err != nil {
		return Point{}, counters{}, nil, nil, err
	}
	load.CPUs = m.o.CPUs()
	mem, err := m.memory()
	if err != nil {
		return Point{}, counters{}, nil, nil, err
	}
	disks, problems, err := m.disks()
	if err != nil {
		return Point{}, counters{}, nil, nil, err
	}
	disk := disks[0] // the history follows the disk with the least room
	c, err := m.read()
	if err != nil {
		return Point{}, counters{}, nil, nil, err
	}
	c.at = now
	if c.cgroupQuotaCores > 0 {
		c.cgroupSampleAt = now
	}
	p := Point{
		At: now.UTC(), Load: load,
		MemUsed: mem.UsedBytes, MemTotal: mem.TotalBytes, MemPercent: mem.UsedPercent,
		DiskUsed: disk.UsedBytes, DiskTotal: disk.TotalBytes, DiskPercent: disk.UsedPercent,
	}
	if base != nil {
		fillRates(&p, *base, c)
	}
	return p, c, disks, problems, nil
}

// sampleAt reads counters and gauges once and computes rates against base
// (nil: no rates).
func (m *Module) sampleAt(now time.Time, base *counters) (Point, counters, error) {
	p, c, _, _, err := m.sampleAtWithDisks(now, base)
	return p, c, err
}

// fillRates sets every rate both readings support. A counter that went
// backwards leaves its rate nil instead of reporting a negative or a zero.
func fillRates(p *Point, a, b counters) {
	span := b.at.Sub(a.at).Seconds()
	if span <= 0 {
		return
	}
	p.SpanSec = round(span, 1)
	if busy, ok := cgroupCPUPercent(a, b); ok {
		p.CPU = ptr(round(clamp(busy), 1))
		// Container CPU counters have no iowait breakdown; keep it nil rather
		// than reporting the host's iowait against a constrained quota.
	} else if a.hasCPU && b.hasCPU && b.cpuTotal > a.cpuTotal && b.cpuIdle >= a.cpuIdle && b.cpuIOWait >= a.cpuIOWait {
		total := float64(b.cpuTotal - a.cpuTotal)
		idle := float64(b.cpuIdle - a.cpuIdle)
		wait := float64(b.cpuIOWait - a.cpuIOWait)
		busy := (total - idle - wait) / total * 100
		p.CPU = ptr(round(clamp(busy), 1))
		if a.hasIOWait && b.hasIOWait {
			p.IOWait = ptr(round(clamp(wait/total*100), 1))
		}
	}
	perSec := func(x, y uint64) *float64 {
		if y < x {
			return nil
		}
		return ptr(round(float64(y-x)/span, 1))
	}
	if a.hasNet && b.hasNet {
		p.NetIn, p.NetOut = perSec(a.netIn, b.netIn), perSec(a.netOut, b.netOut)
	}
	if a.hasDisk && b.hasDisk {
		p.DiskRead, p.DiskWrite = perSec(a.diskRead, b.diskRead), perSec(a.diskWrite, b.diskWrite)
		p.DiskReadOps, p.DiskWriteOps = perSec(a.diskReads, b.diskReads), perSec(a.diskWrites, b.diskWrites)
	}
}

// cgroupCPUPercent computes container CPU busy percent from two cgroup quota
// samples: delta usage divided by the quota capacity over the sampled wall
// span, clamped to [0, 100]. ok is false when either reading has no valid
// quota sample, usage went backwards, or the sample times do not advance, so
// callers fall back to /proc/stat.
func cgroupCPUPercent(a, b counters) (float64, bool) {
	if a.cgroupQuotaCores <= 0 || b.cgroupQuotaCores <= 0 {
		return 0, false
	}
	if a.cgroupSampleAt.IsZero() || b.cgroupSampleAt.IsZero() {
		return 0, false
	}
	if b.cgroupCPUUsageNS < a.cgroupCPUUsageNS {
		return 0, false
	}
	wall := b.cgroupSampleAt.Sub(a.cgroupSampleAt)
	if wall <= 0 {
		return 0, false
	}
	capacity := wall.Seconds() * float64(time.Second) * b.cgroupQuotaCores
	if capacity <= 0 {
		return 0, false
	}
	busy := float64(b.cgroupCPUUsageNS-a.cgroupCPUUsageNS) / capacity * 100
	return clamp(busy), true
}

func ptr(v float64) *float64 { return &v }

func clamp(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func round(v float64, digits int) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	var scale float64
	switch digits {
	case 0:
		scale = 1
	case 1:
		scale = 10
	case 2:
		scale = 100
	}
	if scale != 0 && math.Abs(v) < (1<<52)/scale {
		if scale == 1 {
			return math.RoundToEven(v)
		}
		return math.RoundToEven(v*scale) / scale
	}
	var buf [64]byte
	b := strconv.AppendFloat(buf[:0], v, 'f', digits, 64)
	r, _ := strconv.ParseFloat(unsafe.String(unsafe.SliceData(b), len(b)), 64)
	return r
}

// tick takes the minute point. The first tick after start only records the
// baseline; a failed read records nothing (no fabricated zero point) and the
// next tick measures over the longer span.
func (m *Module) tick(now time.Time) {
	top := m.topUsers(now) // outside m.mu: it asks loomd for the owners
	m.mu.Lock()
	defer m.mu.Unlock()
	p, c, err := m.sampleAt(now, m.minuteBase)
	if err != nil {
		log.Printf("hostres: 采样失败：%v", err)
		return
	}
	p.Top = top
	if m.minuteBase != nil {
		m.history.push(p)
		m.ticks++
	}
	m.minuteBase = &c
	m.rememberLocked(c)
}

// rememberLocked keeps two readings as bases for the current rate: recent[1]
// is the newest reading, while recent[0] stays anchored as an aging baseline
// until recent[1] is itself at least minSpan older than c.
func (m *Module) rememberLocked(c counters) {
	if m.recent[1] == nil || c.at.Before(m.recent[1].at) {
		m.recent[0], m.recent[1] = nil, &c
		return
	}
	if m.recent[0] == nil || c.at.Sub(m.recent[1].at) >= minSpan {
		m.recent[0] = m.recent[1]
	}
	m.recent[1] = &c
}

// currentWithDisks returns the reading of right now along with the disks read
// on a fresh sample. On a currentReuse hit, disks is nil so callers fetch disks
// independently without sharing mutable slices across concurrent callers.
func (m *Module) currentWithDisks() (Point, []Disk, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.o.Now()
	// A reading without rates (no baseline yet) is never reused: the next
	// request a second later can already measure them.
	if c := m.current; c != nil && c.SpanSec > 0 && now.Sub(c.At) >= 0 && now.Sub(c.At) < currentReuse {
		return *c, nil, nil, nil
	}
	var base *counters
	for i := len(m.recent) - 1; i >= 0; i-- {
		if r := m.recent[i]; r != nil && now.Sub(r.at) >= minSpan {
			base = r
			break
		}
	}
	p, c, disks, problems, err := m.sampleAtWithDisks(now, base)
	if err != nil {
		return Point{}, nil, nil, err
	}
	m.current = &p
	m.rememberLocked(c)
	return p, disks, problems, nil
}

// Current returns the reading of right now, reusing one taken within
// currentReuse. Its rates are measured since the newest earlier reading that
// is at least minSpan old (the previous poll, or the minute point).
func (m *Module) Current() (Point, error) {
	p, _, _, err := m.currentWithDisks()
	return p, err
}

// Metrics returns the current reading and the history points after since
// (the zero time: all of them), one per step (the interval: the points as
// taken; longer: bucket means with the bucket's largest readings in Max).
func (m *Module) Metrics(since time.Time, step time.Duration) (Metrics, error) {
	cur, disks, problems, err := m.currentWithDisks()
	if err != nil {
		return Metrics{}, err
	}
	if disks == nil {
		disks, problems, err = m.disks()
		if err != nil {
			return Metrics{}, err
		}
	}
	host, _ := m.o.Hostname()
	m.mu.Lock()
	history := m.history.after(since)
	m.mu.Unlock()
	refresh := RefreshSec
	if runtime.GOOS == "darwin" {
		refresh = 30
	}
	return Metrics{
		Host: host, CPUs: m.o.CPUs(), DiskPath: disks[0].Path, Disks: disks, DiskProblems: problems,
		IntervalSec: int(m.o.Interval / time.Second), RefreshSec: refresh, Keep: m.o.Keep,
		Unsupported: unsupported, Levels: m.levels(), Current: cur, History: aggregate(history, step, m.o.Interval),
		StepSec: int(max(step, m.o.Interval) / time.Second),
	}, nil
}

// Start begins the minute sampler. Close stops it.
func (m *Module) Start() {
	m.mu.Lock()
	if m.stop != nil {
		m.mu.Unlock()
		return
	}
	m.stop, m.done = make(chan struct{}), make(chan struct{})
	stop, done := m.stop, m.done
	m.mu.Unlock()
	go func() {
		defer close(done)
		for _, w := range m.load() {
			log.Printf("hostres: %s", w)
		}
		m.tick(m.o.Now())
		for {
			// Points sit on interval boundaries (:00 of every minute), so
			// two hosts' charts line up.
			now := m.o.Now()
			wait := now.Truncate(m.o.Interval).Add(m.o.Interval).Sub(now)
			t := time.NewTimer(wait)
			select {
			case <-stop:
				t.Stop()
				return
			case <-t.C:
				m.tick(m.o.Now())
				m.mu.Lock()
				due := m.ticks >= flushEvery
				if due {
					m.ticks = 0
				}
				m.mu.Unlock()
				if due {
					m.flushLogged()
				}
			}
		}
	}()
}

func (m *Module) Close() {
	m.mu.Lock()
	stop, done := m.stop, m.done
	m.stop = nil
	m.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
	m.flushLogged() // the minutes since the last append survive the restart
}

// handleMetrics serves GET /api/host/metrics[?since=<unix ms>]. since makes
// the 5 s poll of an open page carry only the points it does not have yet.
func (m *Module) handleMetrics(w http.ResponseWriter, r *http.Request) {
	var since time.Time
	if s := r.URL.Query().Get("since"); s != "" {
		ms, err := strconv.ParseInt(s, 10, 64)
		if err != nil || ms < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since 必须是毫秒时间戳"})
			return
		}
		since = time.UnixMilli(ms)
	}
	step := m.o.Interval
	if s := r.URL.Query().Get("step"); s != "" {
		sec, err := strconv.Atoi(s)
		d := time.Duration(sec) * time.Second
		if err != nil || d < m.o.Interval || d > time.Hour || d%m.o.Interval != 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "step 必须是 60 的倍数、不超过 3600 的秒数"})
			return
		}
		step = d
	}
	out, err := m.Metrics(since, step)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// aggregate folds points into buckets of step ending on step boundaries,
// stamped with the bucket end: means of every number, the largest CPU,
// memory and network reading in Max. A step of one interval is the points.
func aggregate(points []Point, step, interval time.Duration) []Point {
	if step <= interval || len(points) == 0 {
		return points
	}
	capHint := len(points)
	if interval > 0 {
		if perBucket := int(step / interval); perBucket > 1 {
			capHint = len(points)/perBucket + 1
		}
	}
	out := make([]Point, 0, capHint)
	bucketStart := 0
	end := points[0].At.Add(-time.Nanosecond).Truncate(step).Add(step)
	for i := 1; i < len(points); i++ {
		e := points[i].At.Add(-time.Nanosecond).Truncate(step).Add(step)
		if !e.Equal(end) {
			out = append(out, mergeBucket(points[bucketStart:i], end))
			bucketStart = i
			end = e
		}
	}
	out = append(out, mergeBucket(points[bucketStart:], end))
	return out
}

func mergeBucket(ps []Point, end time.Time) Point {
	var (
		cpuSum, ioWaitSum                       float64
		cpuN, ioWaitN                           int
		loadOneSum, loadFiveSum, loadFifteenSum float64
		memUsedSum, memPctSum                   float64
		netInSum, netOutSum                     float64
		netInN, netOutN                         int
		diskReadSum, diskWriteSum               float64
		diskReadN, diskWriteN                   int
		diskReadOpsSum, diskWriteOpsSum         float64
		diskReadOpsN, diskWriteOpsN             int
		maxCPU, maxNetIn, maxNetOut             *float64
		maxMemUsed                              uint64
		busiest                                 = -1.0
		top                                     []TopUse
		spanSum                                 float64
	)
	for i := range ps {
		p := &ps[i]
		spanSum += p.SpanSec
		if p.CPU != nil {
			v := *p.CPU
			cpuSum += v
			cpuN++
			if maxCPU == nil || v > *maxCPU {
				maxCPU = p.CPU
			}
			// The bucket names the users of its busiest minute.
			if v > busiest && len(p.Top) > 0 {
				busiest, top = v, p.Top
			}
		}
		if p.IOWait != nil {
			ioWaitSum += *p.IOWait
			ioWaitN++
		}
		loadOneSum += p.Load.One
		loadFiveSum += p.Load.Five
		loadFifteenSum += p.Load.Fifteen
		memUsedSum += float64(p.MemUsed)
		memPctSum += p.MemPercent
		if p.MemUsed > maxMemUsed {
			maxMemUsed = p.MemUsed
		}
		if p.NetIn != nil {
			netInSum += *p.NetIn
			netInN++
			if maxNetIn == nil || *p.NetIn > *maxNetIn {
				maxNetIn = p.NetIn
			}
		}
		if p.NetOut != nil {
			netOutSum += *p.NetOut
			netOutN++
			if maxNetOut == nil || *p.NetOut > *maxNetOut {
				maxNetOut = p.NetOut
			}
		}
		if p.DiskRead != nil {
			diskReadSum += *p.DiskRead
			diskReadN++
		}
		if p.DiskWrite != nil {
			diskWriteSum += *p.DiskWrite
			diskWriteN++
		}
		if p.DiskReadOps != nil {
			diskReadOpsSum += *p.DiskReadOps
			diskReadOpsN++
		}
		if p.DiskWriteOps != nil {
			diskWriteOpsSum += *p.DiskWriteOps
			diskWriteOpsN++
		}
	}
	n := float64(len(ps))
	last := &ps[len(ps)-1]
	out := Point{
		At:      end,
		SpanSec: round(spanSum, 1),
		Load: Load{
			One:     round(loadOneSum/n, 2),
			Five:    round(loadFiveSum/n, 2),
			Fifteen: round(loadFifteenSum/n, 2),
			CPUs:    last.Load.CPUs,
		},
		MemUsed:     uint64(memUsedSum / n),
		MemTotal:    last.MemTotal,
		MemPercent:  round(memPctSum/n, 1),
		DiskUsed:    last.DiskUsed,
		DiskTotal:   last.DiskTotal,
		DiskPercent: last.DiskPercent,
		Max: &PointMax{
			CPU:     maxCPU,
			MemUsed: maxMemUsed,
			NetIn:   maxNetIn,
			NetOut:  maxNetOut,
		},
		Top: top,
	}
	if cpuN > 0 {
		out.CPU = ptr(round(cpuSum/float64(cpuN), 1))
	}
	if ioWaitN > 0 {
		out.IOWait = ptr(round(ioWaitSum/float64(ioWaitN), 1))
	}
	if netInN > 0 {
		out.NetIn = ptr(round(netInSum/float64(netInN), 1))
	}
	if netOutN > 0 {
		out.NetOut = ptr(round(netOutSum/float64(netOutN), 1))
	}
	if diskReadN > 0 {
		out.DiskRead = ptr(round(diskReadSum/float64(diskReadN), 1))
	}
	if diskWriteN > 0 {
		out.DiskWrite = ptr(round(diskWriteSum/float64(diskWriteN), 1))
	}
	if diskReadOpsN > 0 {
		out.DiskReadOps = ptr(round(diskReadOpsSum/float64(diskReadOpsN), 1))
	}
	if diskWriteOpsN > 0 {
		out.DiskWriteOps = ptr(round(diskWriteOpsSum/float64(diskWriteOpsN), 1))
	}
	return out
}
