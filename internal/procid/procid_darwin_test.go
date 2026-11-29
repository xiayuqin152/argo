//go:build darwin

package procid

import (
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
