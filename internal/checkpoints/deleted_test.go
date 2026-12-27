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

func TestBackupKeepsBothStoresAtReusedPath(t *testing.T) {
	f := newFixture(t, Options{})
	ws, main, trees := worktreeFixture(t, f, "task")
	f.ws = ws
	first := f.create(TriggerManual)
	gitRun(t, main, "worktree", "remove", trees[0])
	other := filepath.Join(f.base, "other")
	initRepo(t, other, map[string]string{"m.txt": "main\n"})
	gitRun(t, other, "worktree", "add", "-q", "--detach", trees[0])
	second := f.create(TriggerManual)
	if first.ID == second.ID {
		t.Fatal("reused the previous repository's checkpoint")
	}
	dir := t.TempDir()
	f.requireOK(f.svc.BackupData(ws.ID, dir, "b1"))
	for repo, cp := range map[string]Checkpoint{main: first, other: second} {
		if got := checkpointRefs(t, repo); got != backupRefPrefix("b1")+cp.ID {
			t.Fatalf("%s after backup: %q", repo, got)
		}
	}
	f.requireOK(f.svc.RestoreData(ws.ID, dir))
}

func TestBackupResumesPartialMigration(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		f := newFixture(t, Options{})
		cp := f.create(TriggerManual)
		a, b := cp.Repos[0], cp.Repos[1]
		name := "20000101T000000.000000000Z-" + f.ws.ID
		dir := filepath.Join(f.base, name)
		writeFile(t, filepath.Join(dir, "workspace.json"), `{"version":1,"workspace":{"id":"`+f.ws.ID+`"}}`)
		f.requireOK(f.store.Delete(f.ws.ID))
		live, saved := refName(f.ws.ID, cp.ID), backupRefPrefix(name)+cp.ID
		if legacy {
			// v1 stopped after moving just b, before writing any manifest.
			gitRun(t, b.Path, "update-ref", saved, b.Commit, "")
			gitRun(t, b.Path, "update-ref", "-d", live, b.Commit)
		} else {
			f.requireOK(f.svc.BackupData(f.ws.ID, dir, name))
			gitRun(t, a.Path, "update-ref", live, a.Commit, "")
			gitRun(t, a.Path, "update-ref", "-d", saved, a.Commit)
		}
		offline := a.Path // hides a completed restore
		if legacy {
			offline = b.Path // hides the only evidence of migration
		}
		f.requireOK(os.Rename(offline, offline+".away"))
		if err := f.svc.PurgeData(f.ws.ID, dir); err == nil {
			t.Fatal("purged with a ref store offline")
		}
		if err := f.svc.RestoreData(f.ws.ID, dir); err == nil {
			t.Fatal("reported a complete restore with a ref store offline")
		}
		f.requireOK(os.Rename(offline+".away", offline))
		// A new repository at a's path has neither ref. It is not evidence
		// that a previous purge removed a's backup.
		f.requireOK(os.Rename(a.Path, a.Path+".old"))
		initRepo(t, a.Path, map[string]string{"other": "keep"})
		for range 2 {
			if err := f.svc.PurgeData(f.ws.ID, dir); err == nil || checkpointRefs(t, b.Path) != saved {
				t.Fatalf("purged the remaining backup during recovery (legacy %v)", legacy)
			}
		}
		if err := f.svc.RestoreData(f.ws.ID, dir); err == nil {
			t.Fatal("accepted a replacement repository")
		}
		f.requireOK(os.Rename(a.Path, a.Path+".new"))
		f.requireOK(os.Rename(a.Path+".old", a.Path))
		if err := f.svc.PurgeData(f.ws.ID, dir); err == nil {
			t.Fatal("purged a partially restored backup")
		}
		f.requireOK(f.svc.RestoreData(f.ws.ID, dir))
		for _, r := range cp.Repos {
			if got := gitRun(t, r.Path, "rev-parse", live); got != r.Commit {
				t.Fatalf("%s after retry: %s", r.Name, got)
			}
		}
		f.requireOK(f.svc.BackupData(f.ws.ID, dir, name))
		// An empty replacement can even reuse the old directory's inode.
		// Missing refs are expected only once a purge has actually begun.
		gitRun(t, a.Path, "update-ref", "-d", saved, a.Commit)
		if err := f.svc.PurgeData(f.ws.ID, dir); err == nil || checkpointRefs(t, b.Path) != saved {
			t.Fatal("treated a missing backup ref as an earlier purge")
		}
		gitRun(t, a.Path, "update-ref", saved, a.Commit, "")
		for range 2 {
			f.requireOK(f.svc.PurgeData(f.ws.ID, dir))
		}
	}
}

func TestRestoreKeepsConcurrentCheckpointFile(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	dir := t.TempDir()
	f.requireOK(f.svc.BackupData(f.ws.ID, dir, "b1"))
	live, err := f.svc.statePath(f.ws.ID)
	f.requireOK(err)
	t.Setenv("LIVE_STATE", live)
	f.afterRefCommit(cp.Repos[0], `if test ! -e "$LIVE_STATE.once"; then
  echo concurrent > "$LIVE_STATE"
  touch "$LIVE_STATE.once"
fi`)
	if err := f.svc.RestoreData(f.ws.ID, dir); err == nil || readFile(t, live) != "concurrent\n" {
		t.Fatal("overwrote metadata created while restoring refs")
	}
	f.requireOK(os.Remove(live))
	f.requireOK(f.svc.RestoreData(f.ws.ID, dir))
	state, err := f.svc.readState(f.ws.ID)
	f.requireOK(err)
	if len(state.Checkpoints) != 1 || state.Checkpoints[0].ID != cp.ID {
		t.Fatalf("restore retry lost the original checkpoint: %+v", state)
	}
}

func TestBackupLostTransactionResult(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	tools, dir := t.TempDir(), t.TempDir()
	real, err := findInPath("git", os.Getenv("PATH"))
	f.requireOK(err)
	t.Setenv("REAL_GIT", real)
	t.Setenv("FAIL_ONCE", filepath.Join(tools, "fail"))
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	f.requireOK(os.WriteFile(filepath.Join(tools, "git"), []byte(`#!/bin/sh
"$REAL_GIT" "$@" || exit $?
case " $* " in
  *" update-ref "*) if test -e "$FAIL_ONCE"; then rm "$FAIL_ONCE"; exit 1; fi ;;
esac
`), 0700))
	for _, op := range []string{"backup", "purge"} {
		if op == "purge" {
			f.requireOK(f.svc.BackupData(f.ws.ID, dir, "b1"))
		}
		writeFile(t, os.Getenv("FAIL_ONCE"), "")
		if op == "backup" {
			err = f.svc.BackupData(f.ws.ID, dir, "b1")
		} else {
			err = f.svc.PurgeData(f.ws.ID, dir)
		}
		if err == nil {
			t.Fatalf("lost %s result went unnoticed", op)
		}
		f.requireOK(f.svc.RestoreData(f.ws.ID, dir))
		for _, r := range cp.Repos {
			if got := checkpointRefs(t, r.Path); got != repoRef(f.ws.ID, cp.ID, r) {
				t.Fatalf("%s left %s in %s", op, got, r.Name)
			}
		}
	}
}

func TestBackupReusedByAnotherWorkspace(t *testing.T) {
	f := newFixture(t, Options{})
	dir := filepath.Join(f.base, "backup")
	f.requireOK(os.Mkdir(dir, 0700))
	f.requireOK(f.svc.BackupData(f.ws.ID, dir, "first"))
	f.requireOK(os.Rename(dir, dir+".old"))
	f.requireOK(os.Mkdir(dir, 0700))
	// No Git refs are available to identify the successor.
	f.requireOK(f.svc.writeState("next", stateFile{Checkpoints: []Checkpoint{{ID: "only"}}}))
	f.requireOK(f.svc.BackupData("next", dir, "second"))
	if f.svc.RestoreData(f.ws.ID, dir) == nil || f.svc.PurgeData(f.ws.ID, dir) == nil {
		t.Fatal("a stale request consumed another workspace's backup")
	}
	f.requireOK(f.svc.RestoreData("next", dir))
	st, err := f.svc.readState("next")
	f.requireOK(err)
	if len(st.Checkpoints) != 1 || st.Checkpoints[0].ID != "only" {
		t.Fatalf("successor lost its metadata: %+v", st)
	}
}
