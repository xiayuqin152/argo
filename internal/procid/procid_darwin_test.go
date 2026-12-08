//go:build darwin

package procid

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// BG89-01 on a real Mac: this process's own image path is its executable
// with the links resolved (the call returns 0 on success).
func TestImagePathOfThisProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	if got := ImagePath(os.Getpid()); got != want {
		t.Fatalf("ImagePath(self) = %q, want %q", got, want)
	}
}

// The call ImagePath makes: PROC_INFO_CALL_PIDINFO / PROC_PIDPATHINFO for
// that pid into a PROC_PIDPATHINFO_MAXSIZE buffer; an error is no path.
func TestImagePathAsksForThePIDPath(t *testing.T) {
	real := procInfo
	t.Cleanup(func() { procInfo = real })
	var calls int
	procInfo = func(call, pid, flavor int, buf []byte) (uintptr, syscall.Errno) {
		calls++
		if call != 2 || pid != os.Getpid() || flavor != 11 || len(buf) != 4096 {
			t.Fatalf("proc_info(%d, %d, %d, %d bytes)", call, pid, flavor, len(buf))
		}
		copy(buf, "/Applications/Argo.app/Contents/Resources/argo\x00junk")
		return 0, 0
	}
	if got := ImagePath(os.Getpid()); got != "/Applications/Argo.app/Contents/Resources/argo" || calls != 1 {
		t.Fatalf("ImagePath = %q after %d calls", got, calls)
	}
	procInfo = func(int, int, int, []byte) (uintptr, syscall.Errno) { return ^uintptr(0), syscall.ESRCH }
	if got := ImagePath(os.Getpid()); got != "" {
		t.Fatalf("a failed call gave %q", got)
	}
}

func TestCwdAsksForVnodePathInfo(t *testing.T) {
	real := procInfo
	t.Cleanup(func() { procInfo = real })

	dir := t.TempDir()
	var calls int
	procInfo = func(call, pid, flavor int, buf []byte) (uintptr, syscall.Errno) {
		calls++
		if call != procInfoCallPIDInfo || pid != os.Getpid() || flavor != procPIDVnodePathInfo || len(buf) != procPIDVnodePathInfoSize {
			t.Fatalf("proc_info(%d, %d, %d, %d bytes)", call, pid, flavor, len(buf))
		}
		copy(buf[vnodePathOffset:vnodePathOffset+vnodePathMaxLen], dir+"\x00stale")
		return procPIDVnodePathInfoSize, 0
	}
	if got := Cwd(os.Getpid()); got != dir || calls != 1 {
		t.Fatalf("Cwd = %q after %d calls, want %q", got, calls, dir)
	}

	// Short return value (unlike PROC_PIDPATHINFO) must be rejected.
	procInfo = func(int, int, int, []byte) (uintptr, syscall.Errno) { return 0, 0 }
	if got := Cwd(os.Getpid()); got != "" {
		t.Fatalf("short return gave %q, want empty", got)
	}

	// Non-zero errno must be rejected.
	procInfo = func(int, int, int, []byte) (uintptr, syscall.Errno) { return ^uintptr(0), syscall.ESRCH }
	if got := Cwd(os.Getpid()); got != "" {
		t.Fatalf("failed call gave %q, want empty", got)
	}
}

func TestAllCwdsDeduplicatesValidCwdAndHonorsCancel(t *testing.T) {
	realProcInfo := procInfo
	realStatCwd := statCwd
	t.Cleanup(func() {
		procInfo = realProcInfo
		statCwd = realStatCwd
	})

	dirA := t.TempDir()
	dirB := t.TempDir()
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	statCalls := map[string]int{}
	statCwd = func(name string) (os.FileInfo, error) {
		statCalls[name]++
		return os.Stat(name)
	}

	pathsByPID := map[int]string{
		101: dirA,
		102: dirA,
		103: dirA,
		104: missing,
		105: missing,
		106: dirB,
	}
	procInfo = func(call, pid, flavor int, buf []byte) (uintptr, syscall.Errno) {
		if call != procInfoCallPIDInfo || flavor != procPIDVnodePathInfo || len(buf) != procPIDVnodePathInfoSize {
			t.Fatalf("unexpected proc_info(%d, %d, %d, %d)", call, pid, flavor, len(buf))
		}
		// Ensure the path slice was cleared before each call so stale bytes cannot bleed.
		for _, b := range buf[vnodePathOffset : vnodePathOffset+vnodePathMaxLen] {
			if b != 0 {
				t.Fatalf("stale non-zero byte in buffer for pid %d", pid)
			}
		}
		p, ok := pathsByPID[pid]
		if !ok {
			return ^uintptr(0), syscall.ESRCH
		}
		copy(buf[vnodePathOffset:vnodePathOffset+vnodePathMaxLen], p)
		return procPIDVnodePathInfoSize, 0
	}

	procs := []Info{{PID: 101}, {PID: 102}, {PID: 103}, {PID: 104}, {PID: 105}, {PID: 106}, {PID: 107}}
	got, err := allCwds(context.Background(), procs)
	if err != nil {
		t.Fatalf("allCwds error = %v", err)
	}
	if got[101] != dirA || got[102] != dirA || got[103] != dirA || got[106] != dirB {
		t.Fatalf("unexpected cwds: %v", got)
	}
	if _, ok := got[104]; ok {
		t.Fatalf("missing dir should be excluded: %v", got)
	}
	if _, ok := got[107]; ok {
		t.Fatalf("ESRCH pid should be excluded: %v", got)
	}
	if statCalls[dirA] != 1 || statCalls[missing] != 1 || statCalls[dirB] != 1 {
		t.Fatalf("expected deduplicated stat calls (1 each), got %v", statCalls)
	}

	// Cancellation mid-loop returns partial results plus ctx.Err().
	ctx, cancel := context.WithCancel(context.Background())
	var seen int
	procInfo = func(call, pid, flavor int, buf []byte) (uintptr, syscall.Errno) {
		seen++
		copy(buf[vnodePathOffset:vnodePathOffset+vnodePathMaxLen], dirA)
		if seen == 2 {
			cancel()
		}
		return procPIDVnodePathInfoSize, 0
	}
	partial, err := allCwds(ctx, procs)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(partial) != 2 || seen != 2 {
		t.Fatalf("partial = %v (seen=%d), want 2 entries before cancellation", partial, seen)
	}
}

func TestObserveFDsKeepsVnodeCwdWhenLsofFails(t *testing.T) {
	realProcInfo := procInfo
	realReadLsof := readLsofFn
	t.Cleanup(func() {
		procInfo = realProcInfo
		readLsofFn = realReadLsof
	})

	dir := t.TempDir()
	procInfo = func(call, pid, flavor int, buf []byte) (uintptr, syscall.Errno) {
		if call != procInfoCallPIDInfo || flavor != procPIDVnodePathInfo || len(buf) != procPIDVnodePathInfoSize {
			t.Fatalf("unexpected proc_info(%d, %d, %d, %d)", call, pid, flavor, len(buf))
		}
		copy(buf[vnodePathOffset:vnodePathOffset+vnodePathMaxLen], dir+"\x00")
		return procPIDVnodePathInfoSize, 0
	}
	readLsofFn = func(int) ([]string, string, error) {
		return nil, "", errors.New("lsof output too large")
	}

	start, cwd, fds, fdsOK, ok := ObserveFDs(os.Getpid())
	if !ok || start == "" || cwd != dir || fdsOK || fds != nil {
		t.Fatalf("ObserveFDs degraded = (%q, %q, %v, fdsOK=%v, ok=%v), want cwd=%q fdsOK=false ok=true", start, cwd, fds, fdsOK, ok, dir)
	}
	if got := FDs(os.Getpid()); got != nil {
		t.Fatalf("FDs on lsof failure = %v, want nil", got)
	}
}
