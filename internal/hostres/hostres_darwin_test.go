//go:build darwin

package hostres

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestDarwinMetricsAndNetwork(t *testing.T) {
	m := New(Options{DiskPath: t.TempDir(), LoomdPID: os.Getpid()})
	c, err := m.read()
	if err != nil {
		t.Fatal(err)
	}
	if !c.hasCPU || c.cpuTotal == 0 || !c.hasNet {
		t.Fatalf("missing native counters: %+v", c)
	}
	m.tick(time.Now())
	time.Sleep(minSpan + 100*time.Millisecond)
	m.tick(time.Now())
	metrics, err := m.Metrics(time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := metrics.Current
	if p.CPU == nil || *p.CPU < 0 || *p.CPU > 100 || p.MemTotal == 0 || p.DiskTotal == 0 ||
		p.NetIn == nil || *p.NetIn < 0 || p.NetOut == nil || *p.NetOut < 0 || len(metrics.History) != 1 {
		t.Fatalf("incomplete Mac machine metrics: %+v history=%d", p, len(metrics.History))
	}
	mux := http.NewServeMux()
	m.Register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/host/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("metrics status %d: %s", rr.Code, rr.Body)
	}
	t.Logf("native Mac: CPU %.1f%%, memory %d/%d, disk %d/%d, network %.1f/%.1f bytes/s, history %d",
		*p.CPU, p.MemUsed, p.MemTotal, p.DiskUsed, p.DiskTotal, *p.NetIn, *p.NetOut, len(metrics.History))
}

func TestDarwinSnapshotAndHandler(t *testing.T) {
	if got := unsafe.Sizeof(procTaskInfo{}); got != 96 {
		t.Fatalf("proc_taskinfo ABI size = %d, want 96", got)
	}
	if got := unsafe.Sizeof(vmStatistics{}); got != 60 || hostVMInfoCount != 15 {
		t.Fatalf("vm_statistics ABI = size %d count %d, want 60/15", got, hostVMInfoCount)
	}
	dir := t.TempDir()
	m := New(Options{
		DiskPath: dir,
		LoomdPID: os.Getpid(),
		PTYD:     os.Getpid,
	})
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]float64{"load.one": s.Load.One, "load.five": s.Load.Five, "load.fifteen": s.Load.Fifteen} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("%s = %v", name, v)
		}
	}
	if s.Memory.TotalBytes == 0 || s.Memory.AvailableBytes > s.Memory.TotalBytes ||
		s.Memory.UsedBytes != s.Memory.TotalBytes-s.Memory.AvailableBytes ||
		s.Memory.UsedPercent < 0 || s.Memory.UsedPercent > 100 {
		t.Fatalf("memory: %+v", s.Memory)
	}
	if s.Disk.TotalBytes == 0 || s.Disk.UsedBytes > s.Disk.TotalBytes ||
		s.Disk.AvailableBytes > s.Disk.TotalBytes || s.Disk.UsedPercent < 0 || s.Disk.UsedPercent > 100 {
		t.Fatalf("disk: %+v", s.Disk)
	}
	if len(s.Processes) != 2 {
		t.Fatalf("processes: %+v", s.Processes)
	}
	for i, name := range []string{"argo", "ptyd"} {
		p := s.Processes[i]
		if p.Name != name || !p.Running || p.PID != os.Getpid() || p.RSSBytes == 0 || p.ProcessCount != 1 {
			t.Fatalf("%s: %+v", name, p)
		}
	}

	mux := http.NewServeMux()
	m.Register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/host/resources", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control %q", got)
	}
	var got Snapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Processes) != 2 || !got.Processes[0].Running || !got.Processes[1].Running {
		t.Fatalf("HTTP processes: %+v", got.Processes)
	}
}

func TestDarwinTopUsersSkipsProcessScan(t *testing.T) {
	var ownersCalls int
	m := New(Options{
		DiskPath: t.TempDir(),
		LoomdPID: os.Getpid(),
		Owners: func() (ProcOwners, error) {
			ownersCalls++
			return ProcOwners{}, nil
		},
	})
	now := time.Now()
	if got := m.topUsers(now); got != nil {
		t.Fatalf("first topUsers = %+v, want nil", got)
	}
	if got := m.topUsers(now.Add(30 * time.Second)); got != nil {
		t.Fatalf("second topUsers = %+v, want nil", got)
	}
	if ownersCalls != 0 {
		t.Fatalf("Owners called %d times on Darwin without processCPU, want 0", ownersCalls)
	}
	m.topMu.Lock()
	hasPrev := m.topPrev != nil
	m.topMu.Unlock()
	if hasPrev {
		t.Fatal("topPrev should remain nil when processCPU is unsupported")
	}
}

func TestDarwinLazyProcTreeReadsOnlyClaimedPIDs(t *testing.T) {
	mk := func(pid, ppid int32, uid uint32, stat int8, sec int64, usec int32) unix.KinfoProc {
		var k unix.KinfoProc
		k.Proc.P_pid = pid
		k.Proc.P_stat = stat
		k.Proc.P_starttime.Sec = sec
		k.Proc.P_starttime.Usec = usec
		k.Eproc.Ppid = ppid
		k.Eproc.Ucred.Uid = uid
		return k
	}
	uid := uint32(501)
	list := []unix.KinfoProc{
		mk(10, 1, uid, 2, 100, 5),         // terminal shell (claimed)
		mk(11, 10, uid, 2, 101, 6),        // child of terminal (claimed)
		mk(11, 10, uid, 2, 101, 6),        // duplicate entry from kern.proc.all must be deduplicated
		mk(12, 10, uid+1, 2, 102, 7),      // other user child (claimed, RSS 0, readRSS not called)
		mk(13, 10, uid, statZombie, 103, 8), // zombie child (excluded)
		mk(200, 1, uid, 2, 200, 9),        // unrelated host process (never queried)
		mk(201, 200, uid, 2, 201, 10),     // unrelated child (never queried)
	}
	rssCalls := map[int]int{}
	tr := buildDarwinLazyTree(list, uid, func(pid int) (uint64, error) {
		rssCalls[pid]++
		return uint64(pid) * 1024, nil
	})
	claimed := map[int]bool{}
	got := tr.claim(10, "100.000005", claimed)
	if len(got) != 3 || got[0] != 10 || got[1] != 11 || got[2] != 12 {
		t.Fatalf("claimed = %v, want [10 11 12]", got)
	}
	if rssCalls[10] != 1 || rssCalls[11] != 1 || len(rssCalls) != 2 {
		t.Fatalf("rssCalls = %v, want only claimed same-user pids 10 and 11", rssCalls)
	}
	if tr.procs[10].rss != 10*1024 || tr.procs[11].rss != 11*1024 || tr.procs[12].rss != 0 {
		t.Fatalf("procs RSS mismatch: %+v", tr.procs)
	}
	if _, loaded := tr.procs[200]; loaded {
		t.Fatal("unrelated pid 200 should not be materialized")
	}
}
