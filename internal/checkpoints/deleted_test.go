package checkpoints

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FT15-01: deleting a workspace moves its checkpoints into the backup
// (refs renamed in place, metadata into the directory) and drops the
// runtime state; restoring puts both back; purging deletes the moved refs.
func TestBackupRestorePurgeCheckpoints(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	sum, err := f.svc.Summary(context.Background(), f.ws.ID)
	if err != nil || sum.Count != 1 || sum.Bytes < 0 || len(sum.Keys) != 1 || sum.Keys[0] != cp.ID {
		t.Fatalf("summary %+v %v", sum, err)
	}
	f.svc.lastAuto[autoKey(f.ws.ID, "run1")] = time.Now()
	f.svc.pending[autoKey(f.ws.ID, "run1")] = true
	dir := t.TempDir()
	if err := f.svc.BackupData(f.ws.ID, dir, "b1"); err != nil {
		t.Fatal(err)
	}
	if len(f.svc.locks) != 0 || len(f.svc.lastAuto) != 0 || len(f.svc.pending) != 0 {
		t.Fatal("deleted workspace kept checkpoint runtime state")
	}
	for _, r := range cp.Repos {
		if refs := checkpointRefs(t, r.Path); refs != "refs/argo/deleted/b1/"+cp.ID {
			t.Fatalf("%s: refs after backup %q", r.Name, refs)
		}
	}
	state, _ := f.svc.statePath(f.ws.ID)
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("metadata stayed: %v", err)
	}
	if err := f.svc.RestoreData(f.ws.ID, dir); err != nil {
		t.Fatal(err)
	}
	if list, err := f.svc.List(f.ws.ID); err != nil || len(list) != 1 || list[0].ID != cp.ID {
		t.Fatalf("restored list %+v %v", list, err)
	}
	for _, r := range cp.Repos {
		if got := gitRun(t, r.Path, "rev-parse", refName(f.ws.ID, cp.ID)); got != r.Commit {
			t.Fatalf("%s: restored ref %s, want %s", r.Name, got, r.Commit)
		}
	}
	purgeWorkspace(t, f.svc, f.ws.ID)
	for _, r := range cp.Repos {
		if refs := checkpointRefs(t, r.Path); refs != "" {
			t.Fatalf("%s: refs after purge %q", r.Name, refs)
		}
	}
}

// A repository whose ref transaction fails (a ref that blocks the backup
// namespace) leaves every repository as it was: the one already moved is
// moved back and the metadata stays.
func TestBackupFailureMovesNothing(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	if len(cp.Repos) != 2 {
		t.Fatalf("want two repositories: %+v", cp.Repos)
	}
	// refs/argo/deleted/b1 as a ref makes refs/argo/deleted/b1/<id> impossible.
	gitRun(t, cp.Repos[1].Path, "update-ref", "refs/argo/deleted/b1", cp.Repos[1].Commit)
	dir := t.TempDir()
	if err := f.svc.BackupData(f.ws.ID, dir, "b1"); err == nil {
		t.Fatal("backup succeeded over a blocked ref namespace")
	}
	for _, r := range cp.Repos {
		if got := gitRun(t, r.Path, "rev-parse", refName(f.ws.ID, cp.ID)); got != r.Commit {
			t.Fatalf("%s: ref %s after a failed backup, want %s", r.Name, got, r.Commit)
		}
		if refs := checkpointRefs(t, r.Path); strings.Contains(refs, "refs/argo/deleted/b1/") {
			t.Fatalf("%s: half-moved refs %q", r.Name, refs)
		}
	}
	if list, err := f.svc.List(f.ws.ID); err != nil || len(list) != 1 {
		t.Fatalf("metadata after a failed backup: %+v %v", list, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("backup directory not empty: %v", ents)
	}
}

func TestRestoreMetadataConflictPreservesBackupForRetry(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	dir := t.TempDir()
	if err := f.svc.BackupData(f.ws.ID, dir, "b1"); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, backupManifestName)
	backupStatePath := filepath.Join(dir, backupStateName)
	manifest := readFile(t, manifestPath)
	metadata := readFile(t, backupStatePath)
	statePath, err := f.svc.statePath(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Dir(statePath)
	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	// A regular file prevents recreating the metadata directory after moving refs.
	writeFile(t, stateDir, "blocking file")

	if err := f.svc.RestoreData(f.ws.ID, dir); err == nil {
		t.Error("restore succeeded with the metadata directory blocked")
	}
	for _, r := range cp.Repos {
		want := backupRefPrefix("b1") + cp.ID + " " + r.Commit
		if refs := gitRun(t, r.Path, "for-each-ref", "--format=%(refname) %(objectname)", "refs/argo/"); refs != want {
			t.Errorf("%s: refs after failed restore = %q, want %q", r.Name, refs, want)
		}
	}
	if got := readFile(t, backupStatePath); got != metadata {
		t.Fatal("backed-up metadata changed during failed restore")
	}
	if got := readFile(t, manifestPath); got != manifest {
		t.Fatal("backup manifest changed during failed restore")
	}

	if err := os.Remove(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RestoreData(f.ws.ID, dir); err != nil {
		t.Fatalf("retry restore: %v", err)
	}
	if got := readFile(t, statePath); got != metadata {
		t.Fatal("retry did not restore the checkpoint metadata")
	}
	for _, r := range cp.Repos {
		want := refName(f.ws.ID, cp.ID) + " " + r.Commit
		if refs := gitRun(t, r.Path, "for-each-ref", "--format=%(refname) %(objectname)", "refs/argo/"); refs != want {
			t.Errorf("%s: refs after retry = %q, want %q", r.Name, refs, want)
		}
	}
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("backup manifest after retry: %v", err)
	}
}

// Restore refuses over existing metadata and leaves the backup intact.
func TestRestoreRefusesExistingMetadata(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	dir := t.TempDir()
	if err := f.svc.BackupData(f.ws.ID, dir, "b1"); err != nil {
		t.Fatal(err)
	}
	f.create(TriggerManual)
	if err := f.svc.RestoreData(f.ws.ID, dir); err == nil {
		t.Fatal("restore overwrote existing checkpoints")
	}
	if _, err := os.Stat(filepath.Join(dir, backupStateName)); err != nil {
		t.Fatalf("backup lost: %v", err)
	}
	if refs := checkpointRefs(t, cp.Repos[0].Path); !strings.Contains(refs, "refs/argo/deleted/b1/"+cp.ID) {
		t.Fatalf("backup refs lost: %q", refs)
	}
}
