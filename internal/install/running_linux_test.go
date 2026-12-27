package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestUnusedVersionFencePreventsExecUntilRemoval(t *testing.T) {
	l := layout(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := l.Install(sleep, "fenced")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "argo")
	before, err := FileSHA(bin)
	if err != nil {
		t.Fatal(err)
	}
	release, inUse, err := protectVersion(dir)
	if err != nil || inUse {
		t.Fatalf("inactive version: inUse=%v err=%v", inUse, err)
	}
	defer release()
	if err := exec.Command(bin, "0").Run(); !errors.Is(err, syscall.ETXTBSY) {
		t.Fatalf("exec bypassed the deletion fence: %v", err)
	}
	release()
	if err := exec.Command(bin, "0").Run(); err != nil {
		t.Fatalf("exec after release: %v", err)
	}
	if after, err := FileSHA(bin); err != nil || before != after {
		t.Fatalf("fence modified binary: %s -> %s (%v)", before, after, err)
	}
	// The same open must refuse a currently executing inode.
	cmd := exec.Command(bin, "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if release, inUse, err := protectVersion(dir); err != nil || !inUse || release != nil {
		if release != nil {
			release()
		}
		t.Fatalf("running version was not protected: inUse=%v err=%v", inUse, err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal(err)
	}
}

func TestProtectVersionDoesNotFollowSiblingSymlink(t *testing.T) {
	dir := installVersion(t, layout(t), "current")
	if err := os.Symlink(binary(t, "unrelated"), filepath.Join(dir, "loomd")); err != nil {
		t.Fatal(err)
	}
	release, _, err := protectVersion(dir)
	if release != nil {
		release()
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("expected a refusal to open the symlink, got %v", err)
	}
}

// Two plain installations can be identical but have distinct inodes. A
// process still using the first saved one must keep a usable /proc/PID/exe.
func TestInstallPreservesRunningPlainBackup(t *testing.T) {
	l := layout(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	sha, err := FileSHA(sleep)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(l.Base, "previous-"+sha[:8], "argo")
	for _, dest := range []string{saved, l.Link} {
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			t.Fatal(err)
		}
		if err := copyAtomic(sleep, dest, sha); err != nil {
			t.Fatal(err)
		}
	}
	original, err := os.Stat(saved)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(saved, "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if _, err := l.Install(binary(t, "new"), "2"); err == nil {
		t.Fatal("replaced a running backup")
	}
	if got, err := os.Stat(saved); err != nil || !os.SameFile(original, got) {
		t.Fatalf("lost the running installation: %v", err)
	}
	if got, err := os.Lstat(l.Link); err != nil || !got.Mode().IsRegular() {
		t.Fatalf("refusal switched the link: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	installVersion(t, l, "retry")
}
