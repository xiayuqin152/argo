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

func TestVnodeCwdReadsTheKernelAnswer(t *testing.T) {
	vbuf := func(s string) []byte {
		b := make([]byte, procPIDVnodePathInfoSize)
		copy(b[vnodePathOffset:vnodePathOffset+vnodePathMaxLen], s)
		return b
	}
	nonNUL := make([]byte, procPIDVnodePathInfoSize)
	for i := vnodePathOffset; i < vnodePathOffset+vnodePathMaxLen; i++ {
		nonNUL[i] = 'a'
	}
	nonNUL[vnodePathOffset] = '/'
	wantFull := string(nonNUL[vnodePathOffset : vnodePathOffset+vnodePathMaxLen])

	trailingJunk := vbuf("/Users/u/work")
	trailingJunk[vnodePathOffset+len("/Users/u/work")] = 0
	copy(trailingJunk[vnodePathOffset+len("/Users/u/work")+1:], "stale-tail")

	for name, tc := range map[string]struct {
		ret   uintptr
		errno syscall.Errno
		buf   []byte
		want  string
	}{
		"success returns struct size": {procPIDVnodePathInfoSize, 0, vbuf("/Users/u/repo"), "/Users/u/repo"},
		"zero ret rejected":           {0, 0, vbuf("/Users/u/repo"), ""},
		"short ret rejected":          {procPIDVnodePathInfoSize - 1, 0, vbuf("/Users/u/repo"), ""},
		"errno failure":               {procPIDVnodePathInfoSize, syscall.ESRCH, vbuf("/Users/u/repo"), ""},
		"short buffer rejected":       {procPIDVnodePathInfoSize, 0, make([]byte, vnodePathOffset+vnodePathMaxLen-1), ""},
		"empty path":                  {procPIDVnodePathInfoSize, 0, make([]byte, procPIDVnodePathInfoSize), ""},
		"relative path rejected":      {procPIDVnodePathInfoSize, 0, vbuf("relative/path"), ""},
		"NUL stops before junk":       {procPIDVnodePathInfoSize, 0, trailingJunk, "/Users/u/work"},
		"cleaned multibyte path":      {procPIDVnodePathInfoSize, 0, vbuf("/Users/用户/./work/.."), "/Users/用户"},
		"max len without NUL":         {procPIDVnodePathInfoSize, 0, nonNUL, wantFull},
	} {
		if got := vnodeCwd(tc.ret, tc.errno, tc.buf); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
