package devicetools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestConcurrentInstallArtifactSerializesAndNeverDestroysLiveInstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	z1 := makeZip(t, map[string]string{"platform-tools/adb": "#!/bin/sh\necho v1\n"})
	z2 := makeZip(t, map[string]string{"platform-tools/adb": "#!/bin/sh\necho v2\n"})
	a1 := artifactFor(t, z1)
	a2 := artifactFor(t, z2)

	s := Spec{
		ID:          "platform-tools",
		PublicID:    "adb",
		Version:     "37.0.1",
		ArchiveRoot: "platform-tools",
		BinRelPaths: []string{"adb"},
	}
	if _, err := s.InstallArtifact(z1, a1); err != nil {
		t.Fatalf("seed install: %v", err)
	}

	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			zipPath, art := z1, a1
			if idx%2 == 1 {
				zipPath, art = z2, a2
			}
			for j := 0; j < 3; j++ {
				if _, err := s.InstallArtifact(zipPath, art); err != nil {
					errs <- fmt.Errorf("worker %d iter %d: %w", idx, j, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	adb := s.InstalledBinary("adb")
	if adb == "" {
		t.Fatal("installed adb missing after concurrent installs")
	}
	dataDir, err := DataDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			t.Fatalf("lock file must not live inside DataDir: %s", e.Name())
		}
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("leftover temporary/backup dir in DataDir: %s", e.Name())
		}
	}
}

func TestReplaceDirRollsBackLiveInstallOnRenameFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	oldZip := makeZip(t, map[string]string{"platform-tools/adb": "#!/bin/sh\necho old-live\n"})
	newZip := makeZip(t, map[string]string{"platform-tools/adb": "#!/bin/sh\necho new-broken\n"})
	s := Spec{
		ID:          "platform-tools",
		PublicID:    "adb",
		Version:     "37.0.1",
		ArchiveRoot: "platform-tools",
		BinRelPaths: []string{"adb"},
	}
	dest, err := s.InstallArtifact(oldZip, artifactFor(t, oldZip))
	if err != nil {
		t.Fatalf("initial install: %v", err)
	}

	// Inject a failure on the second rename (tmp -> dest) to verify rollback
	// restores backup -> dest without leaving dest missing.
	oldRename := renameDir
	t.Cleanup(func() { renameDir = oldRename })
	calls := 0
	renameDir = func(oldpath, newpath string) error {
		calls++
		if calls == 2 && newpath == dest {
			return errors.New("injected rename failure")
		}
		return oldRename(oldpath, newpath)
	}

	if _, err := s.InstallArtifact(newZip, artifactFor(t, newZip)); err == nil {
		t.Fatal("expected injected rename failure")
	}
	raw, err := os.ReadFile(s.InstalledBinary("adb"))
	if err != nil {
		t.Fatalf("live install was not restored on rename failure: %v", err)
	}
	if !strings.Contains(string(raw), "old-live") {
		t.Fatalf("restored binary content = %q, want old-live", string(raw))
	}
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(dest) {
		t.Fatalf("unexpected entries after rollback: %+v", entries)
	}
}

func TestAcquireLockHonorsContextCancellationAndCrossProcessFlock(t *testing.T) {
	t.Run("in-process-cancellation-and-per-tool-independence", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("XDG_DATA_HOME", t.TempDir())

		l1, err := AcquireLock(context.Background(), "adb")
		if err != nil {
			t.Fatal(err)
		}
		defer l1.Release()

		if _, err := TryAcquireLock("adb"); !errors.Is(err, ErrToolBusy) {
			t.Fatalf("TryAcquireLock while held = %v, want ErrToolBusy", err)
		}

		// Independent tool ID must not block.
		other, err := TryAcquireLock("ios-screenshot")
		if err != nil {
			t.Fatalf("independent tool lock blocked: %v", err)
		}
		other.Release()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := AcquireLock(ctx, "adb")
			errCh <- err
		}()
		time.Sleep(30 * time.Millisecond)
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled AcquireLock = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("AcquireLock did not abort promptly on ctx cancel")
		}
	})

	t.Run("cross-process-flock-contention-and-cancellation", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("XDG_DATA_HOME", t.TempDir())

		lockPath, err := toolLockPath("adb")
		if err != nil {
			t.Fatal(err)
		}
		// Simulate another process (e.g. `argo adb install`) holding flock on the lock file.
		extFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer extFile.Close()
		if err := syscall.Flock(int(extFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}

		if _, err := TryAcquireLock("adb"); !errors.Is(err, ErrToolBusy) {
			t.Fatalf("TryAcquireLock against external flock = %v, want ErrToolBusy", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		if _, err := AcquireLock(ctx, "adb"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("AcquireLock against external flock = %v, want DeadlineExceeded", err)
		}

		// Releasing external flock lets AcquireLock succeed.
		if err := syscall.Flock(int(extFile.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		l, err := AcquireLock(context.Background(), "adb")
		if err != nil {
			t.Fatalf("AcquireLock after external unlock: %v", err)
		}
		l.Release()
	})
}
