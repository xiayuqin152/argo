//go:build linux

package hostres

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeSys links class/net and block entries the way sysfs does: physical
// devices point into /devices/pci…, virtual ones into /devices/virtual/.
func fakeSys(t *testing.T, net, block map[string]bool) string {
	t.Helper()
	root := t.TempDir()
	for dir, set := range map[string]map[string]bool{"class/net": net, "block": block} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
		for name, physical := range set {
			target := "../../devices/virtual/net/" + name
			if physical {
				target = "../../devices/pci0000:00/0000:00:0d.0/virtio8/" + name
			}
			if err := os.Symlink(target, filepath.Join(root, dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

type counterFiles struct {
	user, nice, system, idle, iowait, irq, softirq, steal  uint64
	ethIn, ethOut, dockerIn, vethIn                        uint64
	vdaReads, vdaSectorsRead, vdaWrites, vdaSectorsWritten uint64
}

func (c counterFiles) write(t *testing.T, proc string) {
	t.Helper()
	stat := fmt.Sprintf("cpu  %d %d %d %d %d %d %d %d 7 0\ncpu0 1 2 3 4 5 6 7 8 0 0\nintr 1 2 3\n",
		c.user, c.nice, c.system, c.idle, c.iowait, c.irq, c.softirq, c.steal)
	dev := "Inter-|   Receive                                                |  Transmit\n" +
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n" +
		fmt.Sprintf("    lo: 999999 10 0 0 0 0 0 0 999999 10 0 0 0 0 0 0\n") +
		fmt.Sprintf("  eth0: %d 10 0 0 0 0 0 0 %d 10 0 0 0 0 0 0\n", c.ethIn, c.ethOut) +
		fmt.Sprintf("docker0: %d 10 0 0 0 0 0 0 %d 10 0 0 0 0 0 0\n", c.dockerIn, c.dockerIn) +
		fmt.Sprintf("veth1a2b: %d 10 0 0 0 0 0 0 %d 10 0 0 0 0 0 0\n", c.vethIn, c.vethIn)
	disk := fmt.Sprintf(" 253       0 vda %d 0 %d 0 %d 0 %d 0 0 0 0\n", c.vdaReads, c.vdaSectorsRead, c.vdaWrites, c.vdaSectorsWritten) +
		// A partition and a loop device: never counted.
		" 253       1 vda1 500 0 9000 0 500 0 9000 0 0 0 0\n" +
		"   7       0 loop0 77 0 7777 0 77 0 7777 0 0 0 0\n"
	for name, body := range map[string]string{"stat": stat, "net/dev": dev, "diskstats": disk} {
		p := filepath.Join(proc, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func baseCounters() counterFiles {
	return counterFiles{
		user: 1000, nice: 100, system: 500, idle: 8000, iowait: 400, irq: 0, softirq: 0, steal: 0,
		ethIn: 1_000_000, ethOut: 2_000_000, dockerIn: 500_000, vethIn: 500_000,
		vdaReads: 100, vdaSectorsRead: 2000, vdaWrites: 50, vdaSectorsWritten: 1000,
	}
}

func standardSys(t *testing.T) string {
	return fakeSys(t,
		map[string]bool{"lo": false, "eth0": true, "docker0": false, "veth1a2b": false},
		map[string]bool{"vda": true, "loop0": false})
}

func TestReadCountersUsesPhysicalDevicesOnly(t *testing.T) {
	proc := t.TempDir()
	baseCounters().write(t, proc)
	c, err := readCounters(proc, standardSys(t))
	if err != nil {
		t.Fatal(err)
	}
	// user+nice+system+idle+iowait+irq+softirq+steal; guest (7) is inside user.
	if !c.hasCPU || !c.hasIOWait || c.cpuTotal != 10000 || c.cpuIdle != 8000 || c.cpuIOWait != 400 {
		t.Fatalf("cpu: %+v", c)
	}
	// eth0 only: lo, the docker bridge and the veth carry the same bytes again.
	if !c.hasNet || c.netIn != 1_000_000 || c.netOut != 2_000_000 {
		t.Fatalf("net: %+v", c)
	}
	// vda only: vda1 is its partition and loop0 is virtual.
	if !c.hasDisk || c.diskReads != 100 || c.diskRead != 2000*512 || c.diskWrites != 50 || c.diskWrite != 1000*512 {
		t.Fatalf("disk: %+v", c)
	}
}

func TestReadCountersInAContainerCountsEveryNICButLo(t *testing.T) {
	proc := t.TempDir()
	baseCounters().write(t, proc)
	sys := fakeSys(t, map[string]bool{"lo": false, "eth0": false, "docker0": false, "veth1a2b": false}, map[string]bool{"vda": true})
	c, err := readCounters(proc, sys)
	if err != nil {
		t.Fatal(err)
	}
	if c.netIn != 2_000_000 {
		t.Fatalf("net in without a physical NIC = %d, want eth0+docker0+veth (lo excluded)", c.netIn)
	}
}

func TestReadCountersWithoutNetOrDiskFilesKeepsCPU(t *testing.T) {
	proc := t.TempDir()
	if err := os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu  1 2 3 4\n"), 0644); err != nil {
		t.Fatal(err)
	}
	c, err := readCounters(proc, standardSys(t))
	if err != nil {
		t.Fatal(err)
	}
	if !c.hasCPU || c.hasIOWait || c.hasNet || c.hasDisk || c.cpuTotal != 10 {
		t.Fatalf("%+v", c)
	}
	if _, err := readCounters(t.TempDir(), standardSys(t)); err == nil {
		t.Fatal("missing /proc/stat must be an error")
	}
}

func TestFillRates(t *testing.T) {
	t0 := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	a := counters{at: t0, cpuTotal: 10000, cpuIdle: 8000, cpuIOWait: 400, hasCPU: true, hasIOWait: true,
		netIn: 1000, netOut: 2000, hasNet: true, diskRead: 0, diskWrite: 0, diskReads: 10, diskWrites: 10, hasDisk: true}
	b := a
	b.at = t0.Add(10 * time.Second)
	b.cpuTotal += 1000 // 1000 ticks: 600 idle, 100 iowait, 300 busy
	b.cpuIdle += 600
	b.cpuIOWait += 100
	b.netIn += 10_000
	b.netOut += 5_000
	b.diskRead += 1 << 20
	b.diskWrite += 2 << 20
	b.diskReads += 30
	b.diskWrites += 70
	var p Point
	fillRates(&p, a, b)
	want := map[string]float64{"cpu": 30, "iowait": 10, "netIn": 1000, "netOut": 500,
		"diskRead": 104857.6, "diskWrite": 209715.2, "diskReadOps": 3, "diskWriteOps": 7, "span": 10}
	got := map[string]float64{"cpu": *p.CPU, "iowait": *p.IOWait, "netIn": *p.NetIn, "netOut": *p.NetOut,
		"diskRead": *p.DiskRead, "diskWrite": *p.DiskWrite, "diskReadOps": *p.DiskReadOps, "diskWriteOps": *p.DiskWriteOps, "span": p.SpanSec}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}

	// A counter that went backwards (an interface went away) is unknown, never
	// a negative or a zero rate; the others still count.
	c := b
	c.at = b.at.Add(10 * time.Second)
	c.netIn = 0
	c.cpuTotal += 100
	c.cpuIdle += 100
	var q Point
	fillRates(&q, b, c)
	if q.NetIn != nil || q.NetOut == nil || *q.NetOut != 0 || q.CPU == nil || *q.CPU != 0 {
		t.Fatalf("backwards counter: %+v", q)
	}
	// No time between readings: no rates at all.
	var r Point
	fillRates(&r, b, b)
	if r.CPU != nil || r.NetIn != nil || r.SpanSec != 0 {
		t.Fatalf("zero span: %+v", r)
	}
}

func TestRingKeepsTheNewestPointsInOrder(t *testing.T) {
	r := newRing(3)
	t0 := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Minute) }
	for i := 0; i < 5; i++ {
		r.push(Point{At: at(i)})
	}
	got := r.after(time.Time{})
	if len(got) != 3 || !got[0].At.Equal(at(2)) || !got[2].At.Equal(at(4)) {
		t.Fatalf("%+v", got)
	}
	if got := r.after(at(3)); len(got) != 1 || !got[0].At.Equal(at(4)) {
		t.Fatalf("after: %+v", got)
	}
	// The ring never grows past its capacity however long it runs.
	for i := 5; i < 1000; i++ {
		r.push(Point{At: at(i)})
	}
	if r.n != 3 || len(r.buf) != 3 {
		t.Fatalf("n=%d len=%d", r.n, len(r.buf))
	}
}

// clock is a settable Now for Module tests.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func metricsModule(t *testing.T, keep int) (*Module, string, *clock) {
	t.Helper()
	proc := fakeProc(t)
	baseCounters().write(t, proc)
	clk := &clock{t: time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)}
	m := New(Options{
		Proc: proc, Cgroup: t.TempDir(), Sys: standardSys(t), DiskPath: t.TempDir(), LoomdPID: 100,
		Now: clk.now, CPUs: func() int { return 64 }, Keep: keep,
		Hostname: func() (string, error) { return "devbox", nil },
	})
	return m, proc, clk
}

func TestMinuteTicksBuildHistoryFromTheirOwnBaseline(t *testing.T) {
	m, proc, clk := metricsModule(t, 3)
	m.tick(clk.now()) // baseline only
	if got := m.history.after(time.Time{}); len(got) != 0 {
		t.Fatalf("first tick made a point: %+v", got)
	}
	c := baseCounters()
	for i := 1; i <= 4; i++ {
		clk.add(time.Minute)
		c.user += 600 // 600 busy of 6000 ticks a minute = 10%
		c.idle += 5400
		c.ethIn += 60 * 1000
		c.write(t, proc)
		// A current poll between minute points must not shorten the minute
		// point's span: minute rates come from the previous minute point.
		if i == 2 {
			clk.add(-30 * time.Second)
			if _, err := m.Current(); err != nil {
				t.Fatal(err)
			}
			clk.add(30 * time.Second)
		}
		m.tick(clk.now())
	}
	got := m.history.after(time.Time{})
	if len(got) != 3 {
		t.Fatalf("keep 3, got %d points", len(got))
	}
	for _, p := range got {
		if p.SpanSec != 60 || p.CPU == nil || *p.CPU != 10 || p.NetIn == nil || *p.NetIn != 1000 || p.Load.CPUs != 64 || p.MemTotal != 16384000*1024 {
			t.Fatalf("point %+v (cpu %v netIn %v)", p, deref(p.CPU), deref(p.NetIn))
		}
	}
	if !got[2].At.Equal(clk.now()) {
		t.Fatalf("newest point at %v, want %v", got[2].At, clk.now())
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestCurrentIsReusedBrieflyAndMeasuredSinceTheLastPoll(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	m.tick(clk.now())
	c := baseCounters()
	clk.add(40 * time.Second)
	c.user += 4000 // 4000 busy of 4000+? → set idle so the share is clear
	c.idle += 4000
	c.write(t, proc)
	first, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if first.SpanSec != 40 || deref(first.CPU) != 50.0 {
		t.Fatalf("first current against the minute baseline: span %v cpu %v", first.SpanSec, deref(first.CPU))
	}
	// Another window asks 1 s later: same reading, no new read.
	clk.add(time.Second)
	c.user += 1_000_000
	c.write(t, proc)
	again, _ := m.Current()
	if !again.At.Equal(first.At) || deref(again.CPU) != 50.0 {
		t.Fatalf("not reused: %+v", again)
	}
	// The next 5 s poll measures over the 6 s since the previous poll.
	clk.add(5 * time.Second)
	c.idle += 1_000_000
	c.write(t, proc)
	next, _ := m.Current()
	if next.SpanSec != 6 || deref(next.CPU) != 50.0 {
		t.Fatalf("next poll: span %v cpu %v", next.SpanSec, deref(next.CPU))
	}
}

func TestARateLessReadingIsNotReused(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	m.tick(clk.now())
	// Asked right after start: the minute baseline is too fresh for a rate.
	clk.add(300 * time.Millisecond)
	first, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if first.CPU != nil {
		t.Fatalf("rate from a 0.3 s baseline: %v", *first.CPU)
	}
	c := baseCounters()
	c.user += 100
	c.idle += 100
	c.write(t, proc)
	clk.add(time.Second)
	next, _ := m.Current()
	// Measured since the rate-less reading (the newest one at least 1 s old).
	if next.CPU == nil || next.SpanSec != 1 || *next.CPU != 50 {
		t.Fatalf("a second later the rate must be measured, got span %v cpu %v", next.SpanSec, deref(next.CPU))
	}
}

func TestSubMinSpanPollsKeepAgingBaselineAndRecoverFromBackwardsClock(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	c := baseCounters()
	advanceCounters := func() {
		t.Helper()
		c.user += 100
		c.iowait += 50
		c.idle += 350
		c.ethIn += 1200
		c.ethOut += 2400
		c.vdaReads += 6
		c.vdaSectorsRead += 24
		c.vdaWrites += 12
		c.vdaSectorsWritten += 48
		c.write(t, proc)
	}

	// t = 0.0s: initial baseline, no rates yet.
	p0, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if p0.SpanSec != 0 || p0.CPU != nil || p0.IOWait != nil || p0.NetIn != nil || p0.DiskRead != nil {
		t.Fatalf("t=0.0s: unexpected rates: %+v", p0)
	}

	// t = 0.4s and t = 0.8s: sub-minSpan polls must not evict t=0.0s from recent[0].
	for _, label := range []string{"0.4s", "0.8s"} {
		clk.add(400 * time.Millisecond)
		advanceCounters()
		p, err := m.Current()
		if err != nil {
			t.Fatal(err)
		}
		if p.SpanSec != 0 || p.CPU != nil {
			t.Fatalf("t=%s: got span=%v cpu=%v, want 0/nil", label, p.SpanSec, deref(p.CPU))
		}
	}

	// t = 1.2s: aged baseline from t=0.0s reaches >= minSpan and produces full rates.
	clk.add(400 * time.Millisecond)
	advanceCounters()
	p3, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if p3.SpanSec < 1.0 || p3.SpanSec != 1.2 {
		t.Fatalf("t=1.2s: SpanSec = %v, want 1.2", p3.SpanSec)
	}
	if p3.CPU == nil || p3.IOWait == nil || p3.NetIn == nil || p3.NetOut == nil ||
		p3.DiskRead == nil || p3.DiskWrite == nil || p3.DiskReadOps == nil || p3.DiskWriteOps == nil {
		t.Fatalf("t=1.2s: missing rates: %+v", p3)
	}
	if *p3.CPU != 20.0 || *p3.IOWait != 10.0 {
		t.Fatalf("t=1.2s: cpu=%v iowait=%v, want 20/10", *p3.CPU, *p3.IOWait)
	}

	// t = 1.6s: within currentReuse of t=1.2s, so the cached reading is returned.
	clk.add(400 * time.Millisecond)
	c.user += 1_000_000
	c.write(t, proc)
	p4, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !p4.At.Equal(p3.At) || p4.SpanSec != p3.SpanSec || p4.CPU == nil || *p4.CPU != *p3.CPU {
		t.Fatalf("t=1.6s did not hit currentReuse cache: got %+v, want %+v", p4, p3)
	}

	// Backwards clock step: must drop stale future baselines and recover cleanly
	// once minSpan elapses from the new baseline, even under 400ms polling.
	clk.add(-10 * time.Second)
	advanceCounters()
	back0, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if back0.SpanSec != 0 || back0.CPU != nil {
		t.Fatalf("after backwards clock step: got span=%v cpu=%v, want 0/nil", back0.SpanSec, deref(back0.CPU))
	}
	for _, label := range []string{"+0.4s", "+0.8s"} {
		clk.add(400 * time.Millisecond)
		advanceCounters()
		p, err := m.Current()
		if err != nil {
			t.Fatal(err)
		}
		if p.SpanSec != 0 || p.CPU != nil {
			t.Fatalf("backwards recovery %s: got span=%v cpu=%v, want 0/nil", label, p.SpanSec, deref(p.CPU))
		}
	}
	clk.add(400 * time.Millisecond)
	advanceCounters()
	back3, err := m.Current()
	if err != nil {
		t.Fatal(err)
	}
	if back3.SpanSec < 1.0 || back3.SpanSec != 1.2 {
		t.Fatalf("backwards recovery +1.2s: SpanSec = %v, want 1.2", back3.SpanSec)
	}
	if back3.CPU == nil || back3.IOWait == nil || back3.NetIn == nil || back3.NetOut == nil ||
		back3.DiskRead == nil || back3.DiskWrite == nil || back3.DiskReadOps == nil || back3.DiskWriteOps == nil {
		t.Fatalf("backwards recovery +1.2s: missing rates: %+v", back3)
	}
}

func TestNothingButTheMinutePointRunsWithoutClients(t *testing.T) {
	proc := fakeProc(t)
	baseCounters().write(t, proc)
	m := New(Options{Proc: proc, Cgroup: t.TempDir(), Sys: standardSys(t), DiskPath: t.TempDir(), LoomdPID: 100, Interval: 20 * time.Millisecond})
	m.Start()
	m.Start() // idempotent
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		n := m.history.n
		m.mu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d minute points", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.Close()
	m.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current != nil {
		t.Fatalf("a current reading was taken with nobody asking: %+v", m.current)
	}
	n := m.history.n
	m.mu.Unlock()
	time.Sleep(60 * time.Millisecond)
	m.mu.Lock()
	if m.history.n != n {
		t.Fatal("sampler kept running after Close")
	}
}

func TestMetricsEndpoint(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	m.tick(clk.now())
	c := baseCounters()
	for i := 0; i < 3; i++ {
		clk.add(time.Minute)
		c.user += 60
		c.idle += 540
		c.write(t, proc)
		m.tick(clk.now())
	}
	mux := http.NewServeMux()
	m.Register(mux)
	get := func(q string) (*httptest.ResponseRecorder, Metrics) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/host/metrics"+q, nil))
		var out Metrics
		if rec.Code == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return rec, out
	}
	rec, all := get("")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if all.Host != "devbox" || all.CPUs != 64 || all.IntervalSec != 60 || all.RefreshSec != 5 || all.Keep != 10 || len(all.History) != 3 || all.Unsupported != nil {
		t.Fatalf("%+v", all)
	}
	if all.Current.CPU == nil || *all.Current.CPU != 10 {
		t.Fatalf("current %+v", all.Current)
	}
	_, tail := get(fmt.Sprintf("?since=%d", all.History[1].At.UnixMilli()))
	if len(tail.History) != 1 || !tail.History[0].At.Equal(all.History[2].At) {
		t.Fatalf("since: %+v", tail.History)
	}
	// A JSON array even when empty, so the page never sees null.
	rec, _ = get(fmt.Sprintf("?since=%d", all.History[2].At.UnixMilli()))
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if string(raw["history"]) != "[]" {
		t.Fatalf("empty history = %s", raw["history"])
	}
	for _, bad := range []string{"?since=abc", "?since=-1"} {
		if rec, _ := get(bad); rec.Code != 400 {
			t.Fatalf("%s: %d", bad, rec.Code)
		}
	}
}

func TestSnapshotCarriesCPUAndCores(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.CPU != nil || s.Load.CPUs != 64 {
		t.Fatalf("first snapshot has no baseline yet: %+v", s)
	}
	clk.add(30 * time.Second)
	c := baseCounters()
	c.user += 250
	c.iowait += 250
	c.idle += 500
	c.write(t, proc)
	s, err = m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.CPU == nil || s.CPU.Percent != 25 || s.CPU.IOWait == nil || *s.CPU.IOWait != 25 || s.CPU.SpanSec != 30 {
		t.Fatalf("cpu %+v", s.CPU)
	}
	b, _ := json.Marshal(s)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	if _, ok := raw["cpu"].(map[string]any)["percent"]; !ok {
		t.Fatalf("json %s", b)
	}
}

// BenchmarkSampleRealProc measures one sample of this machine (the minute
// point or one current reading): /proc/stat, /proc/net/dev, /proc/diskstats,
// /sys/class/net, /sys/block, loadavg, meminfo and statfs.
//
//	go test -run '^$' -bench SampleRealProc -benchmem ./internal/hostres
func BenchmarkSampleRealProc(b *testing.B) {
	m := New(Options{})
	var base *counters
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, c, err := m.sampleAt(time.Now(), base)
		if err != nil {
			b.Fatal(err)
		}
		base = &c
	}
}

// TestRingMemoryIsFixed pins what a day of minute points costs: the ring is
// allocated once at its capacity and pushes never allocate.
func TestRingMemoryIsFixed(t *testing.T) {
	r := newRing(DefaultKeep)
	v := 1.0
	p := Point{CPU: &v, IOWait: &v, NetIn: &v, NetOut: &v, DiskRead: &v, DiskWrite: &v, DiskReadOps: &v, DiskWriteOps: &v}
	allocs := testing.AllocsPerRun(1000, func() { r.push(p) })
	if allocs != 0 {
		t.Fatalf("push allocates %v times", allocs)
	}
}

// A resident loop that fails midway: a minute whose read fails records
// nothing (no zero point), keeps the old baseline, and the next minute
// measures over both minutes.
func TestAFailedMinuteReadIsRetriedWithoutAPoint(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	m.tick(clk.now())
	stat := filepath.Join(proc, "stat")
	good, _ := os.ReadFile(stat)
	os.Remove(stat)
	clk.add(time.Minute)
	m.tick(clk.now())
	if n := len(m.history.after(time.Time{})); n != 0 {
		t.Fatalf("a failed read left %d points", n)
	}
	os.WriteFile(stat, good, 0644)
	c := baseCounters()
	c.user += 1200
	c.idle += 10800
	c.write(t, proc)
	clk.add(time.Minute)
	m.tick(clk.now())
	got := m.history.after(time.Time{})
	if len(got) != 1 || got[0].SpanSec != 120 || deref(got[0].CPU) != 10.0 {
		t.Fatalf("after the retry: %+v", got)
	}
}

// FT25-02: both answers carry the levels the page colours with, read from
// one place (Options.Limits = the tasks config). A broken config is shown,
// not silently replaced; without a source there are no levels at all.
func TestLevelsComeFromTheDispatchLimits(t *testing.T) {
	m, _, _ := metricsModule(t, 10)
	if s, _ := m.Snapshot(); s.Levels != nil {
		t.Fatalf("no source, no levels: %+v", s.Levels)
	}
	for _, c := range []struct {
		cpu, mem, load float64
		err            error
		want           Levels
	}{
		{0.75, 0.5, 0, nil, Levels{CPU: Level{75, 90}, Mem: Level{50, 95}, Disk: Level{85, 95}}},
		{0.97, 0.6, 0.7, nil, Levels{CPU: Level{97, 97}, Mem: Level{60, 95}, Disk: Level{85, 95}, MaxLoad: 0.7}},
		{0.75, 0.5, 0, fmt.Errorf("tasks.maxMem 必须在 0 到 1 之间"), Levels{CPU: Level{75, 90}, Mem: Level{50, 95}, Disk: Level{85, 95}, Error: "tasks.maxMem 必须在 0 到 1 之间"}},
	} {
		m.o.Limits = func() (float64, float64, float64, error) { return c.cpu, c.mem, c.load, c.err }
		s, _ := m.Snapshot()
		mt, _ := m.Metrics(time.Time{}, time.Minute)
		if s.Levels == nil || *s.Levels != c.want || mt.Levels == nil || *mt.Levels != c.want {
			t.Errorf("%v/%v: snapshot %+v metrics %+v, want %+v", c.cpu, c.mem, s.Levels, mt.Levels, c.want)
		}
	}
}

func TestFreshSampleCallsDiskUsesOnce(t *testing.T) {
	m, proc, clk := metricsModule(t, 10)
	dir := t.TempDir()
	var diskCalls int
	m.o.DiskUses = func() []DiskUse {
		diskCalls++
		return []DiskUse{{Path: dir, Role: "test"}}
	}

	// Fresh Metrics() sample (no reuse) should call DiskUses once, not twice.
	mt, err := m.Metrics(time.Time{}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if diskCalls != 1 || len(mt.Disks) != 1 {
		t.Fatalf("first Metrics: diskCalls=%d disks=%d, want 1/1", diskCalls, len(mt.Disks))
	}

	// Advance past minSpan so second sample produces rates and becomes reusable.
	clk.add(2 * time.Second)
	c := baseCounters()
	c.user += 100
	c.idle += 900
	c.write(t, proc)

	diskCalls = 0
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if diskCalls != 1 || len(s.Disks) != 1 {
		t.Fatalf("fresh Snapshot: diskCalls=%d disks=%d, want 1/1", diskCalls, len(s.Disks))
	}

	// Within currentReuse: current point is reused, m.disks() is called once
	// freshly (never sharing cached slices across callers).
	clk.add(500 * time.Millisecond)
	diskCalls = 0
	mt2, err := m.Metrics(time.Time{}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if diskCalls != 1 || len(mt2.Disks) != 1 {
		t.Fatalf("reused Metrics: diskCalls=%d disks=%d, want 1/1", diskCalls, len(mt2.Disks))
	}
}

func TestAggregateMergeBucketFullFieldParity(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p1 := Point{
		At:           base.Add(1 * time.Minute),
		SpanSec:      60,
		CPU:          ptr(10.0),
		IOWait:       ptr(2.0),
		Load:         Load{One: 1.11, Five: 2.22, Fifteen: 3.33, CPUs: 8},
		MemUsed:      1000,
		MemTotal:     4000,
		MemPercent:   25.0,
		DiskUsed:     500,
		DiskTotal:    2000,
		DiskPercent:  25.0,
		NetIn:        ptr(100.0),
		NetOut:       ptr(200.0),
		DiskRead:     ptr(300.0),
		DiskWrite:    ptr(400.0),
		DiskReadOps:  ptr(10.0),
		DiskWriteOps: ptr(20.0),
		Top:          []TopUse{{Name: "a", CPU: 10}},
	}
	p2 := Point{
		At:           base.Add(2 * time.Minute),
		SpanSec:      60,
		CPU:          ptr(40.0),
		IOWait:       nil, // nil optional field in same bucket
		Load:         Load{One: 2.22, Five: 3.33, Fifteen: 4.44, CPUs: 8},
		MemUsed:      3000,
		MemTotal:     4000,
		MemPercent:   75.0,
		DiskUsed:     600,
		DiskTotal:    2000,
		DiskPercent:  30.0,
		NetIn:        ptr(500.0),
		NetOut:       ptr(100.0),
		DiskRead:     nil,
		DiskWrite:    ptr(800.0),
		DiskReadOps:  ptr(30.0),
		DiskWriteOps: nil,
		Top:          []TopUse{{Name: "busiest", CPU: 40}},
	}
	p3 := Point{
		At:           base.Add(3 * time.Minute),
		SpanSec:      60,
		CPU:          ptr(70.0), // highest CPU, but empty Top -> must keep p2's Top
		IOWait:       ptr(6.0),
		Load:         Load{One: 3.33, Five: 4.44, Fifteen: 5.55, CPUs: 16},
		MemUsed:      2000,
		MemTotal:     8000,
		MemPercent:   50.0,
		DiskUsed:     700,
		DiskTotal:    2000,
		DiskPercent:  35.0,
		NetIn:        nil,
		NetOut:       ptr(600.0),
		DiskRead:     ptr(900.0),
		DiskWrite:    ptr(600.0),
		DiskReadOps:  ptr(50.0),
		DiskWriteOps: ptr(40.0),
	}
	// Second bucket (single point with all optional pointers nil)
	p4 := Point{
		At:          base.Add(6 * time.Minute),
		SpanSec:     60,
		Load:        Load{One: 0.5, Five: 0.6, Fifteen: 0.7, CPUs: 16},
		MemUsed:     1500,
		MemTotal:    8000,
		MemPercent:  18.8,
		DiskUsed:    800,
		DiskTotal:   2000,
		DiskPercent: 40.0,
	}

	got := aggregate([]Point{p1, p2, p3, p4}, 5*time.Minute, time.Minute)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}

	b0 := got[0]
	if !b0.At.Equal(base.Add(5*time.Minute)) || b0.SpanSec != 180 {
		t.Fatalf("b0 time/span = %v / %v", b0.At, b0.SpanSec)
	}
	if deref(b0.CPU) != 40.0 || deref(b0.IOWait) != 4.0 {
		t.Fatalf("b0 cpu/iowait = %v / %v", b0.CPU, b0.IOWait)
	}
	if b0.Load != (Load{One: 2.22, Five: 3.33, Fifteen: 4.44, CPUs: 16}) {
		t.Fatalf("b0 load = %+v", b0.Load)
	}
	if b0.MemUsed != 2000 || b0.MemTotal != 8000 || b0.MemPercent != 50.0 {
		t.Fatalf("b0 mem = %d/%d %.1f", b0.MemUsed, b0.MemTotal, b0.MemPercent)
	}
	if b0.DiskUsed != 700 || b0.DiskTotal != 2000 || b0.DiskPercent != 35.0 {
		t.Fatalf("b0 disk = %d/%d %.1f", b0.DiskUsed, b0.DiskTotal, b0.DiskPercent)
	}
	if deref(b0.NetIn) != 300.0 || deref(b0.NetOut) != 300.0 ||
		deref(b0.DiskRead) != 600.0 || deref(b0.DiskWrite) != 600.0 ||
		deref(b0.DiskReadOps) != 30.0 || deref(b0.DiskWriteOps) != 30.0 {
		t.Fatalf("b0 rates = %+v", b0)
	}
	if b0.Max == nil || deref(b0.Max.CPU) != 70.0 || b0.Max.MemUsed != 3000 ||
		deref(b0.Max.NetIn) != 500.0 || deref(b0.Max.NetOut) != 600.0 {
		t.Fatalf("b0 max = %+v", b0.Max)
	}
	if !reflect.DeepEqual(b0.Top, p2.Top) {
		t.Fatalf("b0 top = %+v, want %+v", b0.Top, p2.Top)
	}

	b1 := got[1]
	if !b1.At.Equal(base.Add(10*time.Minute)) || b1.CPU != nil || b1.IOWait != nil ||
		b1.NetIn != nil || b1.NetOut != nil || b1.DiskRead != nil || b1.DiskWrite != nil ||
		b1.DiskReadOps != nil || b1.DiskWriteOps != nil || b1.Max == nil ||
		b1.Max.CPU != nil || b1.Max.NetIn != nil || b1.Max.NetOut != nil ||
		b1.Max.MemUsed != 1500 || len(b1.Top) != 0 {
		t.Fatalf("b1 = %+v (max=%+v)", b1, b1.Max)
	}
}

func TestRoundZeroAllocAndEdgeCases(t *testing.T) {
	cases := []struct {
		v      float64
		digits int
		want   float64
	}{
		{0, 0, 0}, {0, 1, 0}, {0, 2, 0},
		{1.25, 1, 1.2}, {1.35, 1, 1.4}, {2.5, 0, 2}, {3.5, 0, 4}, {-2.5, 0, -2}, {-3.5, 0, -4},
		{12.344, 2, 12.34}, {12.346, 2, 12.35}, {12.345, 2, 12.34}, {12.355, 2, 12.36},
		{99.996, 2, 100.0}, {-0.001, 1, 0},
		{1234.5678, 3, 1234.568}, {1234.5678, 4, 1234.5678},
	}
	for _, tc := range cases {
		if got := round(tc.v, tc.digits); got != tc.want {
			t.Errorf("round(%v, %d) = %v, want %v", tc.v, tc.digits, got, tc.want)
		}
	}
	// Fallback cases (|v| >= (1<<52)/scale or digits outside {0,1,2}) match FormatFloat+ParseFloat.
	for _, tc := range []struct {
		v      float64
		digits int
	}{
		{1234.5678, 3}, {1234.5678, 4},
		{1e15 + 0.5, 1}, {1e16, 2}, {-1e16, 2},
	} {
		s := strconv.FormatFloat(tc.v, 'f', tc.digits, 64)
		want, _ := strconv.ParseFloat(s, 64)
		if got := round(tc.v, tc.digits); got != want {
			t.Errorf("fallback round(%v, %d) = %v, want %v", tc.v, tc.digits, got, want)
		}
	}
	if !math.IsNaN(round(math.NaN(), 1)) {
		t.Fatal("round(NaN) should be NaN")
	}
	if !math.IsInf(round(math.Inf(1), 1), 1) || !math.IsInf(round(math.Inf(-1), 2), -1) {
		t.Fatal("round(Inf) should preserve sign")
	}

	var sink float64
	if allocs := testing.AllocsPerRun(1000, func() {
		sink = round(12.345, 0) + round(12.345, 1) + round(12.345, 2) + round(12.345, 3) + round(1e15, 2)
	}); allocs != 0 {
		t.Fatalf("round allocates %v times, want 0 (sink=%v)", allocs, sink)
	}
}
