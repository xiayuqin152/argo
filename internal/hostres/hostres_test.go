//go:build linux

package hostres

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeProc writes a small procfs tree. PIDs 100/200/300 are loomd/ptyd/VS
// Code; 400 and 500 are children of VS Code, 600 is unrelated.
func fakeProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("loadavg", "0.50 0.25 0.10 2/345 6789\n")
	write("meminfo", "MemTotal:       16384000 kB\nMemFree:         2048000 kB\nMemAvailable:    8192000 kB\n")
	write("stat", "cpu  1000 100 500 8000 400 0 0 0 0 0\n")

	// statm: size resident shared text lib data dirty (pages).
	write("100/stat", "100 (Argo) S 1 100 100 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 100 2000000 300 18446744073709551615\n")
	write("100/statm", "2000 1000 500 10 0 200 0\n")
	write("200/stat", "200 (argo ptyd) S 1 200 200 0 -1 4194560 10 0 0 0 0 0 0 0 20 0 1 0 90 1000000 100\n")
	write("200/statm", "1000 250 100 10 0 200 0\n")
	write("300/stat", "300 (__supervise) S 1 300 300 0 -1 4194560 10 0 0 0 0 0 0 0 20 0 1 0 80 1000000 100\n")
	write("300/statm", "5000 500 300 10 0 200 0\n")
	// The comm field contains a ')' and spaces: the parser must use the last ')'.
	write("400/stat", "400 (node (extension host)) S 300 300 300 0 -1 4194560 10 0 0 0 0 0 0 0 20 0 1 0 70 2000000 200\n")
	write("400/statm", "8000 700 400 10 0 200 0\n")
	write("500/stat", "500 (helper) S 400 400 400 0 -1 4194560 10 0 0 0 0 0 0 0 20 0 1 0 60 1000000 100\n")
	write("500/statm", "300 30 10 10 0 200 0\n")
	write("600/stat", "600 (bash) S 1 600 600 0 -1 4194560 10 0 0 0 0 0 0 0 20 0 1 0 50 1000000 100\n")
	write("600/statm", "400 400 100 10 0 200 0\n")
	return root
}

func fixedModule(t *testing.T) (*Module, string) {
	t.Helper()
	proc := fakeProc(t)
	m := New(Options{
		Proc:     proc,
		DiskPath: t.TempDir(),
		LoomdPID: 100,
		PTYD:     func() int { return 200 },
		VSCode:   func() int { return 300 },
		Index: func() IndexStats {
			return IndexStats{Roots: 2, Files: 12, Symbols: 345, EstimatedBytes: 34567}
		},
		Now:      func() time.Time { return time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC) },
		CPUs:     func() int { return 64 },
		Hostname: func() (string, error) { return "devbox", nil },
	})
	return m, proc
}

func TestSnapshotReadsProc(t *testing.T) {
	m, _ := fixedModule(t)
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Host != "devbox" || !s.At.Equal(time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("host/at: %+v", s)
	}
	if s.Load != (Load{One: 0.5, Five: 0.25, Fifteen: 0.1, CPUs: 64}) {
		t.Fatalf("load: %+v", s.Load)
	}
	const kb = 1024
	if s.Memory.TotalBytes != 16384000*kb || s.Memory.AvailableBytes != 8192000*kb || s.Memory.UsedBytes != 8192000*kb {
		t.Fatalf("memory: %+v", s.Memory)
	}
	if s.Memory.UsedPercent != 50 {
		t.Fatalf("memory percent: %v", s.Memory.UsedPercent)
	}
	if s.Disk.Path == "" || s.Disk.TotalBytes == 0 || s.Disk.UsedPercent < 0 || s.Disk.UsedPercent > 100 {
		t.Fatalf("disk: %+v", s.Disk)
	}
	if len(s.Processes) != 3 {
		t.Fatalf("processes: %+v", s.Processes)
	}
	page := uint64(os.Getpagesize())
	loomd, ptyd, vscode := s.Processes[0], s.Processes[1], s.Processes[2]
	if !loomd.Running || loomd.PID != 100 || loomd.RSSBytes != 1000*page || loomd.ProcessCount != 1 {
		t.Fatalf("argo: %+v", loomd)
	}
	if !ptyd.Running || ptyd.PID != 200 || ptyd.RSSBytes != 250*page || ptyd.ProcessCount != 1 {
		t.Fatalf("ptyd: %+v", ptyd)
	}
	// VS Code's tree: itself, the extension host and its helper; not the
	// unrelated shell.
	if !vscode.Running || vscode.PID != 300 || vscode.RSSBytes != (500+700+30)*page || vscode.ProcessCount != 3 {
		t.Fatalf("vscode: %+v", vscode)
	}
	ix := s.Index
	if ix == nil || !ix.SharedProcess || ix.RSSBytes != nil {
		t.Fatalf("index must declare a shared process and no isolated RSS: %+v", ix)
	}
	if ix.Roots != 2 || ix.Files != 12 || ix.Symbols != 345 || ix.EstimatedBytes != 34567 {
		t.Fatalf("index stats: %+v", ix)
	}
	for _, want := range []string{"宿主资源接口", "Argo", "未去重", "不是真实内存、下界或 RSS"} {
		if !strings.Contains(ix.Estimate, want) {
			t.Fatalf("index estimate must state %q, got %q", want, ix.Estimate)
		}
	}
}

func TestNotRunningProcesses(t *testing.T) {
	m, _ := fixedModule(t)
	m.o.PTYD = func() int { return 999 } // exited before the read
	m.o.VSCode = nil
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if p := s.Processes[1]; p.Running || p.PID != 0 || p.RSSBytes != 0 {
		t.Fatalf("ptyd: %+v", p)
	}
	if p := s.Processes[2]; p.Running || p.PID != 0 {
		t.Fatalf("vscode: %+v", p)
	}
}

func TestProcessReadErrorIsNotHidden(t *testing.T) {
	m, proc := fixedModule(t)
	if err := os.WriteFile(filepath.Join(proc, "100", "statm"), []byte("broken\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(); err == nil || !strings.Contains(err.Error(), "argo") || !strings.Contains(err.Error(), "statm") {
		t.Fatalf("unreadable process must be an explicit error, got %v", err)
	}
}

func TestChildProcessReadErrorIsNotHidden(t *testing.T) {
	m, proc := fixedModule(t)
	if err := os.WriteFile(filepath.Join(proc, "400", "statm"), []byte("broken\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(); err == nil || !strings.Contains(err.Error(), "vscode") || !strings.Contains(err.Error(), "400") {
		t.Fatalf("unreadable child must be an explicit error, got %v", err)
	}
}

func TestSnapshotReportsMissingProc(t *testing.T) {
	m := New(Options{Proc: t.TempDir(), DiskPath: t.TempDir()})
	if _, err := m.Snapshot(); err == nil || !strings.Contains(err.Error(), "负载") {
		t.Fatalf("want load error, got %v", err)
	}
}

func TestHandler(t *testing.T) {
	m, _ := fixedModule(t)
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
	var s Snapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Host != "devbox" || len(s.Processes) != 3 {
		t.Fatalf("body: %+v", s)
	}
	var raw struct {
		Index map[string]json.RawMessage `json:"index"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if got := string(raw.Index["rssBytes"]); got != "null" {
		t.Fatalf("index.rssBytes = %s, want null (shared process)", got)
	}
	if got := string(raw.Index["sharedProcess"]); got != "true" {
		t.Fatalf("index.sharedProcess = %s, want true", got)
	}

	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/host/resources", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d", rr.Code)
	}
}

func TestIndexObjectIsOmittedWithoutProvider(t *testing.T) {
	proc := fakeProc(t)
	m := New(Options{Proc: proc, DiskPath: t.TempDir(), LoomdPID: 100})
	rr := httptest.NewRecorder()
	mux := http.NewServeMux()
	m.Register(mux)
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/host/resources", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["index"]; ok {
		t.Fatalf("index must be omitted when the server does not provide it: %s", rr.Body)
	}
}

func TestHandlerError(t *testing.T) {
	m := New(Options{Proc: t.TempDir(), DiskPath: t.TempDir()})
	mux := http.NewServeMux()
	m.Register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/host/resources", nil))
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "读取负载失败") {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
}

func TestPercentRounding(t *testing.T) {
	cases := []struct {
		part, whole uint64
		want        float64
	}{
		{0, 100, 0},
		{1, 3, 33.3},
		{2, 3, 66.7},
		{1, 0, 0},
		{5, 10, 50},
	}
	for _, c := range cases {
		if got := percent(c.part, c.whole); got != c.want {
			t.Errorf("percent(%d,%d)=%v want %v", c.part, c.whole, got, c.want)
		}
	}
}

// The page divides the load by this count (「负载 26/64」), so a module built
// without a hook must report the CPUs Go may schedule on, never 0.
func TestLoadReportsUsableCPUs(t *testing.T) {
	m := New(Options{Proc: fakeProc(t), DiskPath: t.TempDir(), LoomdPID: 100})
	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if s.Load.CPUs != runtime.NumCPU() || s.Load.CPUs < 1 {
		t.Fatalf("cpus = %d, want runtime.NumCPU() = %d", s.Load.CPUs, runtime.NumCPU())
	}
	b, err := json.Marshal(s.Load)
	if err != nil || !strings.Contains(string(b), fmt.Sprintf(`"cpus":%d`, runtime.NumCPU())) {
		t.Fatalf("load JSON must carry cpus: %s %v", b, err)
	}
}

func TestSnapshotUsesTaskChildrenFastPath(t *testing.T) {
	m, proc := fixedModule(t)
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(proc, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Enable CONFIG_PROC_CHILDREN detection via <proc>/<self>/task/<self>/children.
	self := fmt.Sprintf("%d", os.Getpid())
	write(filepath.Join(self, "task", self, "children"), "")

	// Remove stat files for 400 and 500 so a fallback full /proc scan could not find them.
	if err := os.Remove(filepath.Join(proc, "400", "stat")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(proc, "500", "stat")); err != nil {
		t.Fatal(err)
	}

	// Multi-thread parent 300: main tid 300 has no children; worker tid 301 spawns 400.
	// 400 spawns 500 (plus duplicate 400 to exercise cycle/dedup guard). 600 stays unrelated.
	write("300/task/300/children", "")
	write("300/task/301/children", "400\n")
	write("400/task/400/children", "500 300\n")
	write("500/task/500/children", "")
	write("600/task/600/children", "")

	s, err := m.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	page := uint64(os.Getpagesize())
	vscode := s.Processes[2]
	if !vscode.Running || vscode.PID != 300 || vscode.RSSBytes != (500+700+30)*page || vscode.ProcessCount != 3 {
		t.Fatalf("vscode via task/children: %+v", vscode)
	}

	// Corrupt child statm must still produce an explicit error naming vscode and 400.
	if err := os.WriteFile(filepath.Join(proc, "400", "statm"), []byte("broken\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Snapshot(); err == nil || !strings.Contains(err.Error(), "vscode") || !strings.Contains(err.Error(), "400") {
		t.Fatalf("corrupt child statm via task/children: got %v, want error containing vscode and 400", err)
	}
}

func TestReadProcessTreeTreatsESRCHAsGone(t *testing.T) {
	m, proc := fixedModule(t)
	orig := readStatmFile
	t.Cleanup(func() { readStatmFile = orig })

	mux := http.NewServeMux()
	m.Register(mux)

	// (a) Root PID returning ESRCH while exiting reports Running=false and HTTP 200 (never 500).
	ptydStatm := filepath.Join(proc, "200", "statm")
	readStatmFile = func(path string) ([]byte, error) {
		if path == ptydStatm {
			return nil, &os.PathError{Op: "read", Path: path, Err: syscall.ESRCH}
		}
		return orig(path)
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/host/resources", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("root ESRCH returned HTTP %d: %s", rr.Code, rr.Body)
	}
	var snap Snapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if p := snap.Processes[1]; p.Running || p.PID != 0 || p.RSSBytes != 0 {
		t.Fatalf("root ESRCH ptyd row = %+v, want not running", p)
	}

	// (b) Child PID returning ESRCH mid-walk is skipped cleanly and returns HTTP 200.
	childStatm := filepath.Join(proc, "400", "statm")
	readStatmFile = func(path string) ([]byte, error) {
		if path == childStatm {
			return nil, &os.PathError{Op: "read", Path: path, Err: syscall.ESRCH}
		}
		return orig(path)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/host/resources", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("child ESRCH returned HTTP %d: %s", rr.Code, rr.Body)
	}
	snap = Snapshot{}
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	page := uint64(os.Getpagesize())
	if v := snap.Processes[2]; !v.Running || v.ProcessCount != 2 || v.RSSBytes != (500+30)*page {
		t.Fatalf("child ESRCH vscode row = %+v, want 2 procs / %d bytes", v, (500+30)*page)
	}

	// (c) Real non-exit errors (EACCES) must still surface explicitly.
	readStatmFile = func(path string) ([]byte, error) {
		if path == childStatm {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
		}
		return orig(path)
	}
	if _, err := m.Snapshot(); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("child EACCES was hidden: %v", err)
	}
}
