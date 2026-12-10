package checkpoints

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/statefile"
)

// Bug #4: restoring the oldest automatic checkpoint at the retention limit must
// not prune and delete the target checkpoint itself when creating the
// pre-restore snapshot.
func TestRestorePreservesTargetCheckpointAtRetentionLimit(t *testing.T) {
	t.Run("keep 1 preserves target and pre-restore", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 1})
		repo := f.repos[0]
		writeFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		cp1 := f.create(TriggerAuto)

		writeFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		res, err := f.restoreConfirmed(f.ws.ID, cp1.ID, "", nil, RestoreOptions{})
		if err != nil {
			t.Fatalf("restore failed: %v", err)
		}
		if res.PreCheckpoint.Trigger != TriggerRestore || res.PreCheckpoint.RestoreOf != cp1.ID {
			t.Fatalf("unexpected pre-restore checkpoint: %+v", res.PreCheckpoint)
		}

		// Target checkpoint metadata and Git ref must survive.
		if _, err := f.svc.Get(f.ws.ID, cp1.ID); err != nil {
			t.Fatalf("target checkpoint deleted from metadata: %v", err)
		}
		if _, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, cp1.ID)); err != nil {
			t.Fatalf("target checkpoint git ref deleted: %v", err)
		}
		// Follow-up snapshot compare between the restored target and pre-restore must succeed.
		if _, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, cp1.ID, res.PreCheckpoint.ID); err != nil {
			t.Fatalf("compare against restored target failed: %v", err)
		}
	})

	t.Run("keep 2 restoring oldest preserves target while restoring newest still prunes oldest", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 2})
		repo := f.repos[0]
		writeFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		cp1 := f.create(TriggerAuto)
		writeFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		cp2 := f.create(TriggerAuto)

		writeFile(t, filepath.Join(repo, "a.txt"), "v3\n")
		if _, err := f.restoreConfirmed(f.ws.ID, cp1.ID, "", nil, RestoreOptions{}); err != nil {
			t.Fatalf("restore oldest failed: %v", err)
		}
		if _, err := f.svc.Get(f.ws.ID, cp1.ID); err != nil {
			t.Fatalf("oldest target checkpoint deleted: %v", err)
		}
		if _, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, cp1.ID)); err != nil {
			t.Fatalf("oldest target git ref deleted: %v", err)
		}

		// Restoring cp2 (already within keep=2) should prune unrelated oldest cp1.
		writeFile(t, filepath.Join(repo, "a.txt"), "v4\n")
		if _, err := f.restoreConfirmed(f.ws.ID, cp2.ID, "", nil, RestoreOptions{}); err != nil {
			t.Fatalf("restore newest failed: %v", err)
		}
		if _, err := f.svc.Get(f.ws.ID, cp2.ID); err != nil {
			t.Fatalf("target cp2 deleted: %v", err)
		}
		if _, err := f.svc.Get(f.ws.ID, cp1.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unrelated over-limit cp1 should have been pruned, got err=%v", err)
		}
	})

	t.Run("restoring target after lowering keep still preserves target", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 5})
		repo := f.repos[0]
		writeFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		cp1 := f.create(TriggerAuto)
		writeFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		cp2 := f.create(TriggerAuto)
		writeFile(t, filepath.Join(repo, "a.txt"), "v3\n")
		cp3 := f.create(TriggerAuto)

		one := 1
		if _, err := f.svc.UpdateSettings(nil, &one, false); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(repo, "a.txt"), "v4\n")
		if _, err := f.restoreConfirmed(f.ws.ID, cp1.ID, "", nil, RestoreOptions{}); err != nil {
			t.Fatalf("restore after lowering keep failed: %v", err)
		}
		if _, err := f.svc.Get(f.ws.ID, cp1.ID); err != nil {
			t.Fatalf("target cp1 deleted after lowering keep: %v", err)
		}
		if _, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, cp1.ID)); err != nil {
			t.Fatalf("target cp1 ref deleted after lowering keep: %v", err)
		}
		for _, dropped := range []Checkpoint{cp2, cp3} {
			if _, err := f.svc.Get(f.ws.ID, dropped.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("excess checkpoint %s was not pruned: err=%v", dropped.ID, err)
			}
		}
	})
}

// Bug #30: createLocked and Prune must persist updated metadata before deleting
// pruned checkpoints' Git refs, so a failed state write leaves retained
// checkpoints and their Git refs intact.
func TestCreateAndPruneKeepOldRefsWhenWriteStateFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based writeState failure test requires non-root")
	}

	t.Run("createLocked preserves old refs when writeState fails", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 1})
		repo := f.repos[0]
		writeFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		cp1 := f.create(TriggerManual)

		stPath, err := f.svc.statePath(f.ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		wsDir := filepath.Dir(stPath)
		if err := os.Chmod(wsDir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(wsDir, 0700) })

		writeFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		if _, err := f.svc.Create(f.ws.ID, TriggerManual, "should fail", ""); err == nil {
			t.Fatal("expected Create to fail when state directory is read-only")
		}

		// cp1 must still be listed on disk AND its Git ref must still exist.
		if _, err := f.svc.Get(f.ws.ID, cp1.ID); err != nil {
			t.Fatalf("cp1 missing from metadata: %v", err)
		}
		if _, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, cp1.ID)); err != nil {
			t.Fatalf("cp1 git ref was deleted despite writeState failure: %v", err)
		}
	})

	t.Run("Prune preserves refs when writeState fails", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 5})
		repo := f.repos[0]
		writeFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		cp1 := f.create(TriggerManual)
		writeFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		cp2 := f.create(TriggerManual)

		stPath, err := f.svc.statePath(f.ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		wsDir := filepath.Dir(stPath)
		if err := os.Chmod(wsDir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(wsDir, 0700) })

		if _, err := f.svc.Prune(f.ws.ID, 1, []string{cp1.ID}, false); err == nil {
			t.Fatal("expected Prune to fail when state directory is read-only")
		}

		for _, cp := range []Checkpoint{cp1, cp2} {
			if _, err := f.svc.Get(f.ws.ID, cp.ID); err != nil {
				t.Fatalf("checkpoint %s missing from metadata: %v", cp.ID, err)
			}
			if _, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, cp.ID)); err != nil {
				t.Fatalf("checkpoint %s git ref was deleted despite writeState failure: %v", cp.ID, err)
			}
		}
	})
}

// Bug #33: UpdateSettings must validate keep and persist settings before
// mutating in-memory s.settings, preventing split-brain state on validation or
// persistence errors.
func TestUpdateSettingsDoesNotMutateOnValidationOrWriteError(t *testing.T) {
	t.Run("invalid keep does not mutate auto or hintAnswered", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 10})
		before := f.svc.Settings()
		if before.Auto || before.HintAnswered || before.Keep != 10 {
			t.Fatalf("unexpected initial settings: %+v", before)
		}

		autoOn := true
		badKeep := 0
		if _, err := f.svc.UpdateSettings(&autoOn, &badKeep, true); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
		after := f.svc.Settings()
		if after.Auto != before.Auto || after.HintAnswered != before.HintAnswered || after.Keep != before.Keep {
			t.Fatalf("in-memory settings mutated on validation error: before=%+v after=%+v", before, after)
		}

		tooHigh := 201
		if _, err := f.svc.UpdateSettings(&autoOn, &tooHigh, true); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got err=%v, want ErrInvalid", err)
		}
		after = f.svc.Settings()
		if after.Auto != before.Auto || after.HintAnswered != before.HintAnswered || after.Keep != before.Keep {
			t.Fatalf("in-memory settings mutated on keep>200 error: before=%+v after=%+v", before, after)
		}
	})

	t.Run("persistence failure does not mutate in-memory settings", func(t *testing.T) {
		f := newFixture(t, Options{Keep: 10})
		before := f.svc.Settings()

		// Place a newer-version settings.json on disk so settingsKind.Write fails
		// with statefile.ReadOnlyError even as root.
		p, err := f.svc.settingsPath()
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, p, `{"version": 99, "auto": false, "keep": 10}`)

		autoOn := true
		keep := 25
		if _, err := f.svc.UpdateSettings(&autoOn, &keep, true); err == nil {
			t.Fatal("expected UpdateSettings to fail on read-only newer-version settings file")
		} else {
			var ro *statefile.ReadOnlyError
			if !errors.As(err, &ro) {
				t.Fatalf("got err=%v, want ReadOnlyError", err)
			}
		}

		after := f.svc.Settings()
		if after.Auto != before.Auto || after.HintAnswered != before.HintAnswered || after.Keep != before.Keep {
			t.Fatalf("in-memory settings mutated on write error: before=%+v after=%+v", before, after)
		}
	})
}
