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
	before, err := fileSHA(bin)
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
	if after, err := fileSHA(bin); err != nil || before != after {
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
