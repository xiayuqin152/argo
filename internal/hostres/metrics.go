package hostres

import (
	"log"
	"net/http"
	"runtime"
	"strconv"
	"time"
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
	netIn, netOut     uint64 // bytes
	hasNet            bool
	diskRead          uint64 // bytes
	diskWrite         uint64
	diskReads         uint64 // completed operations
	diskWrites        uint64
	hasDisk           bool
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
	out := make([]Point, 0, r.n)
	for i := 0; i < r.n; i++ {
		p := r.buf[(r.start+i)%len(r.buf)]
		if p.At.After(since) {
			out = append(out, p)
		}
	}
	return out
}

// sampleAt reads counters and gauges once and computes rates against base
// (nil: no rates).
func (m *Module) sampleAt(now time.Time, base *counters) (Point, counters, error) {
	load, err := readLoad(m.o.Proc)
	if err != nil {
		return Point{}, counters{}, err
	}
	load.CPUs = m.o.CPUs()
	mem, err := readMemory(m.o.Proc)
	if err != nil {
		return Point{}, counters{}, err
	}
	disks, _, err := m.disks()
	if err != nil {
		return Point{}, counters{}, err
	}
	disk := disks[0] // the history follows the disk with the least room
	c, err := m.read()
	if err != nil {
		return Point{}, counters{}, err
	}
	c.at = now
	p := Point{
		At: now.UTC(), Load: load,
		MemUsed: mem.UsedBytes, MemTotal: mem.TotalBytes, MemPercent: mem.UsedPercent,
		DiskUsed: disk.UsedBytes, DiskTotal: disk.TotalBytes, DiskPercent: disk.UsedPercent,
	}
	if base != nil {
		fillRates(&p, *base, c)
	}
	return p, c, nil
}

// fillRates sets every rate both readings support. A counter that went
// backwards leaves its rate nil instead of reporting a negative or a zero.
func fillRates(p *Point, a, b counters) {
	span := b.at.Sub(a.at).Seconds()
	if span <= 0 {
		return
	}
	p.SpanSec = round(span, 1)
	if a.hasCPU && b.hasCPU && b.cpuTotal > a.cpuTotal && b.cpuIdle >= a.cpuIdle && b.cpuIOWait >= a.cpuIOWait {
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
	s := strconv.FormatFloat(v, 'f', digits, 64)
	r, _ := strconv.ParseFloat(s, 64)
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

// rememberLocked keeps the last two readings of any kind as bases for the
// current rate.
func (m *Module) rememberLocked(c counters) {
	m.recent[0], m.recent[1] = m.recent[1], &c
}

// Current returns the reading of right now, reusing one taken within
// currentReuse. Its rates are measured since the newest earlier reading that
// is at least minSpan old (the previous poll, or the minute point).
func (m *Module) Current() (Point, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.o.Now()
	// A reading without rates (no baseline yet) is never reused: the next
	// request a second later can already measure them.
	if c := m.current; c != nil && c.SpanSec > 0 && now.Sub(c.At) >= 0 && now.Sub(c.At) < currentReuse {
		return *c, nil
	}
	var base *counters
	for i := len(m.recent) - 1; i >= 0; i-- {
		if r := m.recent[i]; r != nil && now.Sub(r.at) >= minSpan {
			base = r
			break
		}
	}
	p, c, err := m.sampleAt(now, base)
	if err != nil {
		return Point{}, err
	}
	m.current = &p
	m.rememberLocked(c)
	return p, nil
}

// Metrics returns the current reading and the history points after since
// (the zero time: all of them), one per step (the interval: the points as
// taken; longer: bucket means with the bucket's largest readings in Max).
func (m *Module) Metrics(since time.Time, step time.Duration) (Metrics, error) {
	cur, err := m.Current()
	if err != nil {
		return Metrics{}, err
	}
	disks, problems, err := m.disks()
	if err != nil {
		return Metrics{}, err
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
	out := []Point{}
	var bucket []Point
	var end time.Time
	emit := func() {
		if len(bucket) > 0 {
			out = append(out, mergeBucket(bucket, end))
		}
		bucket = nil
	}
	for _, p := range points {
		e := p.At.Add(-time.Nanosecond).Truncate(step).Add(step)
		if !e.Equal(end) {
			emit()
			end = e
		}
		bucket = append(bucket, p)
	}
	emit()
	return out
}

func mergeBucket(ps []Point, end time.Time) Point {
	mean := func(get func(Point) *float64) *float64 {
		var sum float64
		n := 0
		for _, p := range ps {
			if v := get(p); v != nil {
				sum += *v
				n++
			}
		}
		if n == 0 {
			return nil
		}
		return ptr(round(sum/float64(n), 1))
	}
	top := func(get func(Point) *float64) *float64 {
		var best *float64
		for _, p := range ps {
			if v := get(p); v != nil && (best == nil || *v > *best) {
				best = v
			}
		}
		return best
	}
	fmean := func(get func(Point) float64) float64 {
		var sum float64
		for _, p := range ps {
			sum += get(p)
		}
		return sum / float64(len(ps))
	}
	last := ps[len(ps)-1]
	out := Point{
		At: end, SpanSec: round(float64(len(ps))*last.SpanSec, 1),
		CPU: mean(func(p Point) *float64 { return p.CPU }), IOWait: mean(func(p Point) *float64 { return p.IOWait }),
		Load: Load{One: round(fmean(func(p Point) float64 { return p.Load.One }), 2), Five: round(fmean(func(p Point) float64 { return p.Load.Five }), 2),
			Fifteen: round(fmean(func(p Point) float64 { return p.Load.Fifteen }), 2), CPUs: last.Load.CPUs},
		MemUsed: uint64(fmean(func(p Point) float64 { return float64(p.MemUsed) })), MemTotal: last.MemTotal,
		MemPercent: round(fmean(func(p Point) float64 { return p.MemPercent }), 1),
		DiskUsed:   last.DiskUsed, DiskTotal: last.DiskTotal, DiskPercent: last.DiskPercent,
		NetIn: mean(func(p Point) *float64 { return p.NetIn }), NetOut: mean(func(p Point) *float64 { return p.NetOut }),
		DiskRead: mean(func(p Point) *float64 { return p.DiskRead }), DiskWrite: mean(func(p Point) *float64 { return p.DiskWrite }),
		DiskReadOps: mean(func(p Point) *float64 { return p.DiskReadOps }), DiskWriteOps: mean(func(p Point) *float64 { return p.DiskWriteOps }),
		Max: &PointMax{CPU: top(func(p Point) *float64 { return p.CPU }), NetIn: top(func(p Point) *float64 { return p.NetIn }), NetOut: top(func(p Point) *float64 { return p.NetOut })},
	}
	busiest := -1.0
	for _, p := range ps {
		out.Max.MemUsed = max(out.Max.MemUsed, p.MemUsed)
		// The bucket names the users of its busiest minute.
		if p.CPU != nil && *p.CPU > busiest && len(p.Top) > 0 {
			busiest, out.Top = *p.CPU, p.Top
		}
	}
	return out
}
