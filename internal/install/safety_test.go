package install

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func installVersion(t *testing.T, l Layout, version string) string {
	t.Helper()
	dir, err := l.Install(binary(t, version), version)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func requireVersion(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "argo")); err != nil {
		t.Fatalf("version must survive: %s: %v", dir, err)
	}
}

func TestPrivateLinkCannotPruneAnotherHomeStore(t *testing.T) {
	l := layout(t)
	a := installVersion(t, l, "live-version")
	private := l
	private.Link = filepath.Join(t.TempDir(), "inst", "argo")
	installVersion(t, private, "test-build")
	requireVersion(t, a)
	if got := target(t, l); got != filepath.Join(a, "argo") {
		t.Fatalf("original link changed: %s", got)
	}
}

// The incident's real-Base/private-Link layout is reproduced entirely under
// t.TempDir. Losing the previous link must never authorise deleting the store.
func TestInstallWithoutOwnedPreviousLinkDoesNotPrune(t *testing.T) {
	for _, kind := range []string{"missing", "plain-file", "external", "broken"} {
		t.Run(kind, func(t *testing.T) {
			l := layout(t)
			a := installVersion(t, l, "old")
			if err := os.Remove(l.Link); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "plain-file":
				if err := os.WriteFile(l.Link, []byte("legacy"), 0755); err != nil {
					t.Fatal(err)
				}
			case "external":
				if err := os.Symlink(binary(t, "foreign"), l.Link); err != nil {
					t.Fatal(err)
				}
			case "broken":
				if err := os.Symlink(filepath.Join(l.Base, "missing", "argo"), l.Link); err != nil {
					t.Fatal(err)
				}
			}
			installVersion(t, l, "new")
			requireVersion(t, a)
		})
	}
}

func TestInstallMixedHomeContextDoesNotPrune(t *testing.T) {
	for _, kind := range []string{"private-link", "external-data", "unexpected-base", "symlinked-link-parent"} {
		t.Run(kind, func(t *testing.T) {
			l := layout(t)
			a := installVersion(t, l, "old")
			installVersion(t, l, "previous")
			other := t.TempDir()
			switch kind {
			case "private-link":
				l.Link = filepath.Join(other, "argo")
				if err := os.Symlink(filepath.Join(a, "argo"), l.Link); err != nil {
					t.Fatal(err)
				}
			case "external-data":
				// The Base is still selected by XDG, but belongs to another HOME.
				t.Setenv("HOME", other)
				l.Link = filepath.Join(other, "argo")
				if err := os.Symlink(filepath.Join(a, "argo"), l.Link); err != nil {
					t.Fatal(err)
				}
			case "unexpected-base":
				t.Setenv("XDG_DATA_HOME", filepath.Join(other, "data"))
			case "symlinked-link-parent":
				alias := filepath.Join(os.Getenv("HOME"), "alias")
				if err := os.Symlink(other, alias); err != nil {
					t.Fatal(err)
				}
				l.Link = filepath.Join(alias, "argo")
				if err := os.Symlink(filepath.Join(a, "argo"), l.Link); err != nil {
					t.Fatal(err)
				}
			}
			installVersion(t, l, "new")
			requireVersion(t, a)
			// a is previous for the custom link, so also check a different old version.
			if len(dirs(t, l)) != 3 {
				t.Fatalf("cross-context install pruned versions: %v", dirs(t, l))
			}
		})
	}
}

func TestInstallPreservesRunningVersions(t *testing.T) {
	for _, pidFile := range []string{"loomd.pid", "supervise/supervisor.pid", "no-pid-file"} {
		t.Run(pidFile, func(t *testing.T) {
			l := layout(t)
			t.Setenv("XDG_STATE_HOME", filepath.Join(os.Getenv("HOME"), ".local", "state"))
			// Use a native executable so the kernel exe is the installed file.
			sleep, err := exec.LookPath("sleep")
			if err != nil {
				t.Fatal(err)
			}
			a, err := l.Install(sleep, "running")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(filepath.Join(a, "argo"), "300")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			if pidFile != "no-pid-file" {
				p := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", pidFile)
				if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			installVersion(t, l, "middle")
			installVersion(t, l, "latest")
			requireVersion(t, a)
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
			installVersion(t, l, "after-exit")
			if _, err := os.Stat(a); !os.IsNotExist(err) {
				t.Fatalf("exited version was not reclaimed: %v", err)
			}
		})
	}
}

func TestInstallLeavesUnmanagedDirectories(t *testing.T) {
	l := layout(t)
	installVersion(t, l, "old")
	foreign := filepath.Join(l.Base, "notes")
	if err := os.Mkdir(foreign, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "keep"), []byte("user file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "argo"), []byte("user's custom binary"), 0755); err != nil {
		t.Fatal(err)
	}
	installVersion(t, l, "middle")
	installVersion(t, l, "latest")
	if _, err := os.Stat(filepath.Join(foreign, "keep")); err != nil {
		t.Fatal(err)
	}
}

func TestRelativePreviousLinkStillKeepsPreviousVersion(t *testing.T) {
	l := layout(t)
	a := installVersion(t, l, "old")
	b := installVersion(t, l, "previous")
	rel, err := filepath.Rel(filepath.Dir(l.Link), filepath.Join(b, "argo"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(l.Link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rel, l.Link); err != nil {
		t.Fatal(err)
	}
	installVersion(t, l, "new")
	requireVersion(t, b)
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatalf("unused version remains: %v", err)
	}
}

// Concurrent installers must not prune a version between its copy and Switch.
func TestConcurrentInstallsLeaveUsableLink(t *testing.T) {
	if os.Getenv("LOOM_INSTALL_TEST_CHILD") == "1" {
		if os.Getenv("LOOM_INSTALL_TEST_READY") == "1" {
			_, _ = os.Stdout.WriteString("installing\n")
		}
		l, err := DefaultLayout()
		if err == nil {
			_, err = l.Install(os.Getenv("LOOM_INSTALL_TEST_SRC"), os.Getenv("LOOM_INSTALL_TEST_VERSION"))
		}
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	l := layout(t)
	installVersion(t, l, "initial")
	var cmds []*exec.Cmd
	for i := 0; i < 8; i++ {
		v := "concurrent-" + strconv.Itoa(i)
		cmd := exec.Command(os.Args[0], "-test.run=^TestConcurrentInstallsLeaveUsableLink$")
		cmd.Env = append(os.Environ(), "LOOM_INSTALL_TEST_CHILD=1", "LOOM_INSTALL_TEST_SRC="+binary(t, v), "LOOM_INSTALL_TEST_VERSION="+v)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(l.Link); err != nil || !strings.HasPrefix(string(b), "concurrent-") {
		t.Fatalf("unusable current link: %q, %v", b, err)
	}
}

func TestInstallWaitsForStoreLock(t *testing.T) {
	l := layout(t)
	installVersion(t, l, "initial")
	lock, err := os.OpenFile(filepath.Join(l.Base, ".install.lock"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConcurrentInstallsLeaveUsableLink$")
	cmd.Env = append(os.Environ(), "LOOM_INSTALL_TEST_CHILD=1", "LOOM_INSTALL_TEST_READY=1", "LOOM_INSTALL_TEST_SRC="+binary(t, "next"), "LOOM_INSTALL_TEST_VERSION=next")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(stdout)
	if !scan.Scan() || scan.Text() != "installing" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("child did not reach install")
	}
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	select {
	case <-done:
		t.Fatalf("install completed while another process held the store lock: %v", waitErr)
	case <-time.After(500 * time.Millisecond):
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if waitErr != nil {
			t.Fatal(waitErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("install did not continue after releasing store lock")
	}
}
