package install

import (
	"bufio"
	"errors"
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

func TestStagedInstallPreservesOwnershipAndRollback(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new"
		if existing {
			name = "unowned"
		}
		t.Run(name, func(t *testing.T) {
			l := layout(t)
			running := installVersion(t, l, "1")
			current, err := l.Install(binary(t, "#!/bin/sh\nexit 0\n"), "2")
			if err != nil {
				t.Fatal(err)
			}
			src := binary(t, "3")
			sha, err := FileSHA(src)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(l.Base, "3-"+sha[:8])
			bin := filepath.Join(dir, "argo")
			if existing {
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			refusal := errors.New("ack failed")
			check := func(exe string) error {
				if exe != bin || target(t, l) != filepath.Join(current, "argo") {
					t.Fatalf("premature switch or wrong copy: %s", exe)
				}
				return refusal
			}
			if _, err := l.StageChecked(src, "3", sha, check); !errors.Is(err, refusal) {
				t.Fatalf("refusal: %v", err)
			}
			if _, err := os.Stat(bin); !os.IsNotExist(err) {
				t.Fatalf("left a refused copy: %v", err)
			}
			refusal = nil
			if _, err := l.StageChecked(src, "3", sha, check); err != nil {
				t.Fatal(err)
			}
			requireVersion(t, running)
			if _, err := l.InstallChecked(bin, "3", sha, nil, filepath.Join(running, "argo")); err != nil {
				t.Fatal(err)
			}
			requireVersion(t, running)
			ref := l.rollbackName()
			if existing {
				ref = ".shared" + ref
			}
			if prev, err := os.Readlink(filepath.Join(dir, ref)); err != nil || prev != filepath.Join("..", filepath.Base(current)) {
				t.Fatalf("wrong rollback reference %q: %v", prev, err)
			}
			// Reinstalling 3 releases the extra hold on 1, but 2 is still
			// the last distinct installation for this link.
			if _, err := l.Install(src, "3"); err != nil {
				t.Fatal(err)
			}
			if err := exec.Command(filepath.Join(current, "argo")).Run(); err != nil {
				t.Fatalf("lost rollback after reinstall: %v", err)
			}
			if _, err := os.Stat(running); !os.IsNotExist(err) {
				t.Fatalf("obsolete version survived reinstall: %v", err)
			}
			installVersion(t, l, "4")
			installVersion(t, l, "5")
			if existing {
				requireVersion(t, dir)
			} else if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("obsolete owned stage survived pruning: %v", err)
			}
		})
	}
}

func TestRestoreLinkRejectsReplacedTarget(t *testing.T) {
	l := layout(t)
	previous := filepath.Join(installVersion(t, l, "old"), "argo")
	image, err := os.Stat(previous)
	if err != nil {
		t.Fatal(err)
	}
	old := RollbackTarget{Path: previous, Image: image}
	failed := filepath.Join(installVersion(t, l, "failed"), "argo")
	if err := os.Rename(previous, previous+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(l.Link, previous); err != nil {
		t.Fatal(err)
	}
	// A later install takes precedence even when our old target is broken.
	if changed, err := l.RestoreLink(failed+".superseded", old, func() error {
		t.Fatal("restored state over a superseding install")
		return nil
	}); err != nil || changed || target(t, l) != failed {
		t.Fatalf("superseded rollback: changed=%v err=%v", changed, err)
	}
	if changed, err := l.RestoreLink(failed, old, nil); err == nil || changed || target(t, l) != failed {
		t.Fatalf("rollback would create a link cycle: changed=%v err=%v", changed, err)
	}
	if err := os.Rename(previous+".saved", previous); err != nil {
		t.Fatal(err)
	}
	// Neither a failed restore nor an overlapping install may expose an
	// older binary to incompatible state.
	stateErr := errors.New("state unavailable")
	prepare := func() error {
		lock, err := os.Open(filepath.Join(l.Base, ".install.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("concurrent install during restore: %v", err)
		}
		return stateErr
	}
	if changed, err := l.RestoreLink(failed, old, prepare); !errors.Is(err, stateErr) || changed || target(t, l) != failed {
		t.Fatalf("failed restore changed link: changed=%v err=%v", changed, err)
	}
	if changed, err := l.RestoreLink(failed, old, nil); err != nil || !changed || target(t, l) != previous {
		t.Fatalf("restore: changed=%v err=%v", changed, err)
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

func TestPrivateLinkCannotPruneDefaultInSameHome(t *testing.T) {
	l := layout(t)
	old := installVersion(t, l, "default")
	private := l
	private.Link = filepath.Join(os.Getenv("HOME"), "private", "argo")
	installVersion(t, private, "first")
	installVersion(t, private, "second")
	requireVersion(t, old)
	if got := target(t, l); got != filepath.Join(old, "argo") {
		t.Fatalf("default link changed: %s", got)
	}
}

func TestDefaultInstallKeepsIndependentLinks(t *testing.T) {
	l := layout(t)
	installVersion(t, l, "first")
	private := Layout{Base: l.Base, Link: filepath.Join(t.TempDir(), "bin", "argo")}
	shared := Layout{Base: l.Base, Link: filepath.Join(t.TempDir(), "bin", "argo")}
	installVersion(t, private, "private")
	installVersion(t, shared, "first")
	second := installVersion(t, l, "second")
	installVersion(t, l, "third")
	installVersion(t, l, "fourth")
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("unused default version not reclaimed: %v", err)
	}
	for path, version := range map[string]string{private.Link: "private", shared.Link: "first", l.Link: "fourth"} {
		for _, link := range []string{path, filepath.Join(filepath.Dir(path), "argo-cli")} {
			if got, err := os.ReadFile(link); err != nil || string(got) != version {
				t.Fatalf("%s: %q, %v", link, got, err)
			}
		}
	}
}

func TestMacRuntimePrunesOldVersions(t *testing.T) {
	public, l := macRuntimeLayouts(t)
	other := target(t, public)
	installVersion(t, l, "one")
	installVersion(t, l, "two")
	previous := installVersion(t, l, "three")
	current := installVersion(t, l, "four")
	requireVersion(t, previous)
	requireVersion(t, current)
	if got := dirs(t, l); len(got) != 2 {
		t.Fatalf("want current and previous, got %v", got)
	}
	if target(t, public) != other {
		t.Fatal("public link changed")
	}
}

func TestInstallCheckedPreservesPlainOnRefusal(t *testing.T) {
	l := layout(t)
	if err := os.MkdirAll(filepath.Dir(l.Link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Link, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(l.Link)
	if err != nil {
		t.Fatal(err)
	}
	src := binary(t, "new")
	sha, err := FileSHA(src)
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("preflight refused")
	var rollback string
	check := func(exe, saved string) error {
		rollback = saved
		if got, err := os.Lstat(l.Link); err != nil || !os.SameFile(got, old) {
			t.Fatalf("moved plain file before check: %v", err)
		}
		if got, err := FileSHA(exe); err != nil || got != sha {
			t.Fatalf("unverified copy: %q, %v", got, err)
		}
		return refused
	}
	if _, err := l.InstallChecked(src, "2", sha, check); !errors.Is(err, refused) {
		t.Fatalf("refusal: %v", err)
	}
	if got, err := os.Lstat(l.Link); err != nil || !os.SameFile(got, old) || len(dirs(t, l)) != 0 {
		t.Fatalf("refusal changed plain file or version store: %v, %v", err, dirs(t, l))
	}
	refused = nil
	if _, err := l.InstallChecked(src, "2", sha, check); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(rollback); err != nil || !os.SameFile(got, old) {
		t.Fatalf("recorded rollback path %s does not name the old inode: %v", rollback, err)
	}
}

func TestInstallRestoresPlainFileIfLinkCreationFails(t *testing.T) {
	l := layout(t)
	// The file fits, but adding the random suffix for the new symlink
	// exceeds NAME_MAX after the old plain file has been saved.
	l.Link = filepath.Join(t.TempDir(), strings.Repeat("a", 250))
	if err := os.WriteFile(l.Link, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(l.Link)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Install(binary(t, "replacement"), "2"); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("symlink creation: %v", err)
	}
	if info, err := os.Lstat(l.Link); err != nil || !os.SameFile(info, original) || len(dirs(t, l)) != 0 {
		t.Fatalf("previous install not restored: %v, %v", err, dirs(t, l))
	}
}

func TestInstallCheckedRejectsChangedOrCollidingBinary(t *testing.T) {
	for _, kind := range []string{"source changed", "different digest", "symlinked binary", "symlinked directory"} {
		t.Run(kind, func(t *testing.T) {
			l := layout(t)
			prev := installVersion(t, l, "previous")
			src := binary(t, "new")
			sha, err := FileSHA(src)
			if err != nil {
				t.Fatal(err)
			}
			name, err := DirName("2", sha)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(l.Base, name)
			bin := filepath.Join(dir, "argo")
			switch kind {
			case "source changed":
				err = os.WriteFile(src, []byte("substitute"), 0755)
			case "symlinked directory":
				err = os.Symlink(prev, dir)
			default:
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if kind == "different digest" {
					err = os.WriteFile(bin, []byte("other"), 0755)
				} else {
					err = os.Symlink(src, bin)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.InstallChecked(src, "2", sha, func(string, string) error {
				t.Fatal("unverified file reached preflight")
				return nil
			}); err == nil {
				t.Fatal("accepted unverified file")
			}
			if b, err := os.ReadFile(l.Link); err != nil || string(b) != "previous" || target(t, l) != filepath.Join(prev, "argo") {
				t.Fatalf("previous version changed: %q, %v", b, err)
			}
			if kind == "different digest" {
				if b, err := os.ReadFile(bin); err != nil || string(b) != "other" {
					t.Fatalf("existing binary overwritten: %q, %v", b, err)
				}
			}
		})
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

// A long-lived supervisor can run from a version older than the pair under
// observation. Only B is executing when another installer switches to C.
func TestInstallKeepsRollbackOfRunningVersion(t *testing.T) {
	l := layout(t)
	a := installVersion(t, l, "A")
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.Install(sleep, "B")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(b, "argo"), "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	installVersion(t, l, "C")
	requireVersion(t, a)
	installVersion(t, l, "D")
	requireVersion(t, a)
	if _, err := l.Install(sleep, "B"); err != nil {
		t.Fatal(err)
	}
	requireVersion(t, a)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	installVersion(t, l, "E")
	if got := dirs(t, l); len(got) != 2 {
		t.Fatalf("want only B and E after B exits, got %v", got)
	}
}

func TestInstallLeavesUnmanagedDirectories(t *testing.T) {
	l := layout(t)
	old := installVersion(t, l, "old")
	if err := os.WriteFile(filepath.Join(old, "notes"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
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
	if got, err := os.ReadFile(filepath.Join(old, "notes")); err != nil || string(got) != "keep" {
		t.Fatalf("unrelated file in version directory: %q, %v", got, err)
	}
}

func TestRelativePreviousLinkStillKeepsPreviousVersion(t *testing.T) {
	l := layout(t)
	a := installVersion(t, l, "old")
	b := installVersion(t, l, "previous")
	// Following step before .. reaches B in the store. Cleaning first
	// would select A through the identically named entry beside Link.
	for _, name := range []string{"step", filepath.Base(b)} {
		if err := os.Symlink(a, filepath.Join(filepath.Dir(l.Link), name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := symlinkAtomic("step/../"+filepath.Base(b)+"/argo", l.Link); err != nil {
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
