//go:build darwin

package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestProtectVersionDetectsSymlinkLaunchedProcessAfterRetarget verifies that a
// process launched through the managed install symlink stays protected even
// after later upgrades retarget that symlink to newer versions.
func TestProtectVersionDetectsSymlinkLaunchedProcessAfterRetarget(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("direct-running-version", func(t *testing.T) {
		l := layout(t)
		v1, err := l.Install(sleep, "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(l.Link, "300")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

		// Upgrade twice so l.Link points to v3 and prune attempts removeVersion(v1).
		v2 := installVersion(t, l, "2.0.0")
		installVersion(t, l, "3.0.0")
		requireVersion(t, v1)

		if release, inUse, err := protectVersion(v1); err != nil || !inUse || release != nil {
			if release != nil {
				release()
			}
			t.Fatalf("running symlink-launched version was not protected: inUse=%v err=%v", inUse, err)
		}
		release, inUse, err := protectVersion(v2)
		if err != nil || inUse || release == nil {
			if release != nil {
				release()
			}
			t.Fatalf("unused version: inUse=%v err=%v", inUse, err)
		}
		release()

		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()

		release, inUse, err = protectVersion(v1)
		if err != nil || inUse || release == nil {
			if release != nil {
				release()
			}
			t.Fatalf("exited version stayed protected: inUse=%v err=%v", inUse, err)
		}
		release()

		installVersion(t, l, "4.0.0")
		if _, err := os.Stat(v1); !os.IsNotExist(err) {
			t.Fatalf("exited version was not reclaimed: %v", err)
		}
	})

	t.Run("rollback-predecessor-of-running-version", func(t *testing.T) {
		l := layout(t)
		v0 := installVersion(t, l, "0.9.0")
		v1, err := l.Install(sleep, "1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(l.Link, "300")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

		installVersion(t, l, "2.0.0")
		installVersion(t, l, "3.0.0")
		requireVersion(t, v0)
		requireVersion(t, v1)

		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = cmd.Wait()

		installVersion(t, l, "4.0.0")
		if _, err := os.Stat(v0); !os.IsNotExist(err) {
			t.Fatalf("obsolete rollback predecessor was not reclaimed: %v", err)
		}
		if _, err := os.Stat(v1); !os.IsNotExist(err) {
			t.Fatalf("exited version was not reclaimed: %v", err)
		}
	})
}

// TestProtectVersionMatchesSymlinkedParentDir verifies that protectVersion
// canonicalizes dir before comparing against the kernel image path (such as
// /var -> /private/var or an explicit symlinked parent directory).
func TestProtectVersionMatchesSymlinkedParentDir(t *testing.T) {
	l := layout(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	v1, err := l.Install(sleep, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(v1, "argo"), "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	aliasParent := filepath.Join(t.TempDir(), "alias-base")
	if err := os.Symlink(filepath.Dir(v1), aliasParent); err != nil {
		t.Fatal(err)
	}
	aliasedDir := filepath.Join(aliasParent, filepath.Base(v1))
	if release, inUse, err := protectVersion(aliasedDir); err != nil || !inUse || release != nil {
		if release != nil {
			release()
		}
		t.Fatalf("running version via symlinked parent was not protected: inUse=%v err=%v", inUse, err)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	if release, inUse, err := protectVersion(missing); !errors.Is(err, os.ErrNotExist) || inUse || release != nil {
		if release != nil {
			release()
		}
		t.Fatalf("missing dir: inUse=%v err=%v, want os.ErrNotExist", inUse, err)
	}
}

// TestProtectVersionEmptyImagePathHandling verifies that an exited process
// returning an empty image path does not fall through to "." and falsely match
// cwd, while a live same-user process with an unreadable image path returns an
// error to skip pruning conservatively.
func TestProtectVersionEmptyImagePathHandling(t *testing.T) {
	oldList := listDarwinProcs
	oldStart := darwinProcStart
	oldImage := darwinProcImagePath
	t.Cleanup(func() {
		listDarwinProcs = oldList
		darwinProcStart = oldStart
		darwinProcImagePath = oldImage
	})

	dir := t.TempDir()
	t.Chdir(dir)

	var kp unix.KinfoProc
	kp.Eproc.Ucred.Uid = uint32(os.Getuid())
	kp.Proc.P_pid = 4242
	listDarwinProcs = func() ([]unix.KinfoProc, error) {
		return []unix.KinfoProc{kp}, nil
	}

	// Process exits between first Start and ImagePath: second Start differs,
	// so protectVersion must continue instead of resolving filepath.Dir("").
	calls := 0
	darwinProcStart = func(pid int) string {
		calls++
		if calls == 1 {
			return "100.000001"
		}
		return ""
	}
	darwinProcImagePath = func(pid int) string { return "" }

	release, inUse, err := protectVersion(dir)
	if err != nil || inUse || release == nil {
		if release != nil {
			release()
		}
		t.Fatalf("exited pid fell through: inUse=%v err=%v", inUse, err)
	}
	release()

	// Process remains live with unreadable image path: must return an error.
	darwinProcStart = func(pid int) string { return "100.000001" }
	if release, inUse, err := protectVersion(dir); err == nil || inUse || release != nil {
		if release != nil {
			release()
		}
		t.Fatalf("live unreadable pid should fail: inUse=%v err=%v", inUse, err)
	}
}
