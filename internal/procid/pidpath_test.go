package procid

import (
	"syscall"
	"testing"
)

// BG89-01: xnu's proc_pidpathinfo leaves retval unused, so a successful
// PROC_PIDPATHINFO returns 0 with the NUL-terminated path in the buffer
// (libproc's proc_pidpath strlen()s it itself); only errno tells failure.
func TestPIDPathReadsTheKernelAnswer(t *testing.T) {
	buf := func(s string) []byte { b := make([]byte, 64); copy(b, s); return b }
	for name, tc := range map[string]struct {
		ret   uintptr
		errno syscall.Errno
		buf   []byte
		want  string
	}{
		"success returns 0":     {0, 0, buf("/Users/u/.local/share/loom/bin/0.1.0-aaaaaaaa/argo"), "/Users/u/.local/share/loom/bin/0.1.0-aaaaaaaa/argo"},
		"a length is fine too":  {9, 0, buf("/usr/bin/x"), "/usr/bin/x"},
		"failure":               {^uintptr(0), syscall.ESRCH, buf("/stale"), ""},
		"empty buffer":          {0, 0, make([]byte, 64), ""},
		"not absolute":          {0, 0, buf("argo"), ""},
		"not NUL-terminated":    {0, 0, []byte("/usr/bin/a"), "/usr/bin/a"},
		"multibyte path, clean": {0, 0, buf("/Users/用户/./bin/argo"), "/Users/用户/bin/argo"},
	} {
		if got := pidPath(tc.ret, tc.errno, tc.buf); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
