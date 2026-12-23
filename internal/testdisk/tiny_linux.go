//go:build linux

package testdisk

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

const dirEnv = "LOOM_TEST_TINY_DISK"

// Tiny returns the mount point of a tmpfs of size (mount(8)'s "64k") in
// the namespaced re-run of the calling test; the caller's process runs that
// child, reports its failure as its own and gets "" (return then). Without
// user namespaces the test is skipped.
func Tiny(t *testing.T, size string) string {
	t.Helper()
	dir := os.Getenv(dirEnv)
	if dir == "" {
		dir = t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), dirEnv+"="+dir, "LOOM_TEST_ISOLATED_CHILD=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		out, err := cmd.CombinedOutput()
		switch {
		case err != nil && strings.Contains(string(out), "--- FAIL"):
			t.Fatalf("full-disk child: %v\n%s", err, out)
		case err != nil:
			t.Skipf("no user namespace here: %v\n%s", err, out)
		case strings.Contains(string(out), "--- SKIP: "+t.Name()):
			t.Skipf("full-disk child skipped:\n%s", out)
		case !strings.Contains(string(out), "--- PASS: "+t.Name()):
			t.Fatalf("child did not run the test:\n%s", out)
		}
		return ""
	}
	if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, "size="+size+",mode=0700"); err != nil {
		t.Skipf("cannot mount tmpfs: %v", err)
	}
	t.Cleanup(func() { syscall.Unmount(dir, syscall.MNT_DETACH) })
	return dir
}

// RemountReadOnly switches an existing tmpfs fixture in the test mount
// namespace to read-only, skipping if the kernel denies remounting.
func RemountReadOnly(t *testing.T, dir string) {
	t.Helper()
	if err := syscall.Mount("", dir, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		t.Skipf("cannot remount read-only: %v", err)
	}
}
