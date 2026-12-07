package checkpoints

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretName(t *testing.T) {
	for name, want := range map[string]bool{
		".env": true, ".env.local": true, "conf/.env.production": true, ".ENV": true,
		"server.pem": true, "tls/server.KEY": true, "id_rsa": true, "keys/id_rsa.pub": true, "id_ed25519": true,
		"gcp-credentials.json": true, "aws_credentials_prod.json": true, "cert.p12": true, "a[1].key": true, "*.pem": true,
		"env.go": false, "environment.md": false, "keyboard.txt": false, "credentials.yaml": false, "src/key.go": false, "monkey.js": false,
	} {
		if got := secretName(name); got != want {
			t.Errorf("secretName(%q) = %v, want %v", name, got, want)
		}
	}
}

// FT14-03 ①②: an untracked file with a secret-like name is not recorded (a
// tracked one is: the user chose to commit it); every recorded untracked
// file is listed; a restore neither rewrites nor deletes an unrecorded one.
func TestSnapshotLeavesOutUntrackedSecrets(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	writeFile(t, filepath.Join(api, "tracked.pem"), "public cert\n")
	gitRun(t, api, "add", "tracked.pem")
	gitRun(t, api, "commit", "-qm", "cert")
	writeFile(t, filepath.Join(api, "prod.env"), "not matched: no leading dot\n")
	writeFile(t, filepath.Join(api, ".env"), "TOKEN=secret\n")
	writeFile(t, filepath.Join(api, "keys", "a[1].key"), "secret\n")
	writeFile(t, filepath.Join(api, "notes.txt"), "keep\n")
	cp := f.create(TriggerManual)
	r := repoOf(t, cp, api)
	if strings.Join(r.SkippedSecrets, ",") != ".env,keys/a[1].key" {
		t.Fatalf("skipped secrets: %v", r.SkippedSecrets)
	}
	tree := gitRun(t, api, "ls-tree", "-r", "--name-only", r.Tree)
	for _, want := range []string{"tracked.pem", "notes.txt", "prod.env"} {
		if !strings.Contains(tree, want) {
			t.Fatalf("%s missing from %s", want, tree)
		}
	}
	for _, name := range strings.Split(tree, "\n") {
		if name == ".env" || name == "keys/a[1].key" {
			t.Fatalf("secret recorded: %s", tree)
		}
	}
	if strings.Join(r.Untracked, ",") != "notes.txt,prod.env" || r.UntrackedCount != 2 {
		t.Fatalf("untracked list: %v (%d)", r.Untracked, r.UntrackedCount)
	}
	// Restoring an older checkpoint: the secret is neither deleted (it is
	// absent there too) nor overwritten, and it is reported as left alone.
	writeFile(t, filepath.Join(api, ".env"), "TOKEN=changed\n")
	writeFile(t, filepath.Join(api, ".env.local"), "only now\n") // cp never saw it
	plan, err := f.svc.PlanRestore(f.ws.ID, cp.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rp := repoPlan(t, plan, api)
	for _, c := range append(rp.Rewrite, rp.Delete...) {
		if c.Rel == ".env" {
			t.Fatalf("plan touches the unrecorded secret: %+v", c)
		}
	}
	reasons := map[string]string{}
	for _, s := range rp.Skipped {
		reasons[s.Rel] = s.Reason
	}
	if !strings.Contains(reasons[".env"], "创建检查点时是疑似密钥文件") || !strings.Contains(reasons[".env.local"], "恢复不会改动它") {
		t.Fatalf("secrets not reported as left alone: %+v", rp.Skipped)
	}
	// The review snapshot still records it: a reviewer sees what was written.
	c, _, err := WorktreeCommit(t.Context(), api, 0, nil)
	if err != nil || !strings.Contains("\n"+gitRun(t, api, "ls-tree", "-r", "--name-only", c)+"\n", "\n.env\n") {
		t.Fatalf("review snapshot left the file out: %v", err)
	}
}

// FT14-03 ③: removing one file rewrites every checkpoint of every workspace
// that recorded it, drops the compare ref, and deletes the now unreachable
// loose blob; a checkpoint created after the preview is covered too.
func TestRemovePathFromAllCheckpoints(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	writeFile(t, filepath.Join(api, "token*.txt"), "secret-token-value\n")
	writeFile(t, filepath.Join(api, "token1.txt"), "unrelated\n")
	first := f.create(TriggerManual)
	gitRun(t, api, "add", "--", ":(literal)token*.txt") // staged too: the index tree has it
	writeFile(t, filepath.Join(api, "a.txt"), "two\n")
	second := f.create(TriggerManual)
	other, err := f.store.Create("另一个", f.ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	third, err := f.svc.Create(other.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CompareCheckpoint(f.ws.ID, first.ID, api); err != nil {
		t.Fatal(err)
	}
	blob := gitRun(t, api, "rev-parse", repoOf(t, first, api).Tree+":token*.txt")

	preview, err := f.svc.PlanRemovePath(api, "token*.txt")
	if err != nil || preview.Checkpoints != 3 {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	// Created after the preview: still covered at execution.
	writeFile(t, filepath.Join(api, "a.txt"), "three\n")
	late := f.create(TriggerManual)
	gitRun(t, api, "rm", "-q", "--cached", "--", ":(literal)token*.txt")
	if err := os.Remove(filepath.Join(api, "token*.txt")); err != nil {
		t.Fatal(err)
	}

	res, err := f.svc.RemovePath(api, "token*.txt")
	if err != nil {
		t.Fatal(err)
	}
	if res.Checkpoints != 4 || !res.ObjectDeleted || res.StillReachable {
		t.Fatalf("result: %+v", res)
	}
	for _, c := range []struct {
		ws string
		id string
	}{{f.ws.ID, first.ID}, {f.ws.ID, second.ID}, {other.ID, third.Checkpoint.ID}, {f.ws.ID, late.ID}} {
		cp, err := f.svc.Get(c.ws, c.id)
		if err != nil {
			t.Fatal(err)
		}
		r := repoOf(t, cp, api)
		for _, tree := range []string{r.Tree, r.Index, r.Commit + "^{tree}", r.Commit + "^2^{tree}"} {
			if tree == "" {
				continue
			}
			if out, err := gitTry(t, api, "ls-tree", "-r", "--name-only", tree); err == nil && strings.Contains(out, "token*.txt") {
				t.Fatalf("%s still has the file in %s", c.id, tree)
			}
		}
		if got := gitRun(t, api, "rev-parse", repoRef(c.ws, c.id, r)); got != r.Commit {
			t.Fatalf("ref %s = %s, record says %s", repoRef(c.ws, c.id, r), got, r.Commit)
		}
		if out := gitRun(t, api, "ls-tree", "-r", "--name-only", r.Tree); !strings.Contains(out, "token1.txt") {
			t.Fatalf("a similarly named file was removed too: %s", out)
		}
	}
	if _, err := gitTry(t, api, "rev-parse", "--verify", refPrefix(f.ws.ID)+compareRef); err == nil {
		t.Fatal("the compare ref still holds the old snapshot")
	}
	if _, err := gitTry(t, api, "cat-file", "-e", blob); err == nil {
		t.Fatal("the blob is still in the object store")
	}
	if entries, _ := os.ReadDir(filepath.Join(f.base, "state", "loom", "checkpoints", "tmp")); len(entries) != 0 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

// The blob is only deleted when nothing else reaches it. Between the preview
// and the removal the same content became reachable: committed by the user,
// or staged in a linked worktree's index.
func TestRemovePathKeepsReachableObject(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reach func(t *testing.T, api string)
	}{
		{"committed", func(t *testing.T, api string) {
			gitRun(t, api, "add", "cfg.txt")
			gitRun(t, api, "commit", "-qm", "keep it")
		}},
		{"staged in a linked worktree", func(t *testing.T, api string) {
			wt := api + "-wt"
			gitRun(t, api, "worktree", "add", "-q", "--detach", wt)
			writeFile(t, filepath.Join(wt, "cfg.txt"), "value\n")
			gitRun(t, wt, "add", "cfg.txt")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, Options{})
			api := realPath(t, f.repos[0])
			writeFile(t, filepath.Join(api, "cfg.txt"), "value\n")
			cp := f.create(TriggerManual)
			blob := gitRun(t, api, "rev-parse", repoOf(t, cp, api).Tree+":cfg.txt")
			if _, err := f.svc.PlanRemovePath(api, "cfg.txt"); err != nil {
				t.Fatal(err)
			}
			tc.reach(t, api)
			res, err := f.svc.RemovePath(api, "cfg.txt")
			if err != nil {
				t.Fatal(err)
			}
			if res.ObjectDeleted || !res.StillReachable {
				t.Fatalf("result: %+v", res)
			}
			if _, err := gitTry(t, api, "cat-file", "-e", blob); err != nil {
				t.Fatal("content still in use was deleted")
			}
		})
	}
}

// A ref that cannot be updated stops the removal for that checkpoint with an
// error, leaves record and ref consistent, and a retry finishes the job.
func TestRemovePathFailureAndRetry(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	writeFile(t, filepath.Join(api, "s.txt"), "secret\n")
	a := f.create(TriggerManual)
	writeFile(t, filepath.Join(api, "a.txt"), "two\n")
	b := f.create(TriggerManual)
	// Records are newest first: b is rewritten, then a's ref is locked.
	lock := filepath.Join(api, ".git", filepath.FromSlash(refName(f.ws.ID, a.ID))+".lock")
	writeFile(t, lock, "")
	if _, err := f.svc.RemovePath(api, "s.txt"); err == nil {
		t.Fatal("removal with a locked ref reported success")
	}
	for _, id := range []string{a.ID, b.ID} {
		cp, _ := f.svc.Get(f.ws.ID, id)
		r := repoOf(t, cp, api)
		if got := gitRun(t, api, "rev-parse", repoRef(f.ws.ID, id, r)); got != r.Commit {
			t.Fatalf("%s: ref %s, record %s", id, got, r.Commit)
		}
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.RemovePath(api, "s.txt")
	if err != nil || res.Checkpoints != 1 {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if _, err := f.svc.RemovePath(api, "../outside"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("path outside the repository: %v", err)
	}
}

// After a rollback the file may be a newer loomd's (schema version above
// this one's): its records are not rewritten, and the removal says so.
func TestRemovePathLeavesANewerLoomdsRecords(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	writeFile(t, filepath.Join(api, "s.txt"), "secret\n")
	cp := f.create(TriggerManual)
	path, err := f.svc.statePath(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, strings.Replace(readFile(t, path), `"version": 1`, `"version": 2`, 1))
	before := readFile(t, path)
	if _, err := f.svc.RemovePath(api, "s.txt"); !errors.Is(err, ErrBusy) {
		t.Fatalf("removal over a newer file: %v", err)
	}
	if readFile(t, path) != before {
		t.Fatal("a newer Argo's record was rewritten")
	}
	if got := gitRun(t, api, "show", repoOf(t, cp, api).Commit+":s.txt"); got != "secret" {
		t.Fatalf("checkpoint content changed: %q", got)
	}
}

// `git gc --prune=now` also drops other unreachable objects, so it is
// refused while an Agent works in the repository, and when the Agent list
// cannot be read at all (BG60-01's rule: an unreadable list is not "none").
func TestGCPruneRefusesUnknownOrBusyWriters(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	cmd := exec.Command("git", "hash-object", "-w", "--stdin")
	cmd.Dir, cmd.Stdin = api, strings.NewReader("dangling but maybe someone's\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	dangling := strings.TrimSpace(string(out))
	for _, busy := range []func() ([]BusyAgent, error){
		func() ([]BusyAgent, error) { return nil, errors.New("ptyd 没有回应") },
		func() ([]BusyAgent, error) {
			return []BusyAgent{{Run: "r1", Title: "改代码", Cwd: filepath.Join(api, "sub")}}, nil
		},
	} {
		f.svc.busy = busy
		if err := f.svc.GCPrune(api); !errors.Is(err, ErrBusy) {
			t.Fatalf("gc with unknown or busy writers: %v", err)
		}
		if _, err := gitTry(t, api, "cat-file", "-e", dangling); err != nil {
			t.Fatal("a refused gc still pruned the repository")
		}
	}
	f.svc.busy = func() ([]BusyAgent, error) { return nil, nil }
	if err := f.svc.GCPrune(api); err != nil {
		t.Fatal(err)
	}
	if _, err := gitTry(t, api, "cat-file", "-e", dangling); err == nil {
		t.Fatal("gc --prune=now kept an unreachable object")
	}
}

func TestRemovePathRejectsDirectoriesAndAllowsSymlinksAndMixedHistory(t *testing.T) {
	t.Run("directory_paths_return_ErrInvalid_without_mutating_refs_or_counts", func(t *testing.T) {
		f := newFixture(t, Options{})
		api := realPath(t, f.repos[0])
		writeFile(t, filepath.Join(api, "secrets", "a.txt"), "top-secret\n")
		writeFile(t, filepath.Join(api, "secrets", "b.txt"), "also-secret\n")
		cp := f.create(TriggerManual)
		beforeRepo := repoOf(t, cp, api)
		beforeRef := gitRun(t, api, "rev-parse", repoRef(f.ws.ID, cp.ID, beforeRepo))

		// Also create an empty directory on disk not present in any checkpoint tree.
		if err := os.MkdirAll(filepath.Join(api, "empty_dir"), 0755); err != nil {
			t.Fatal(err)
		}

		for _, dirArg := range []string{"secrets", "secrets/", "empty_dir", "empty_dir/"} {
			if _, err := f.svc.PlanRemovePath(api, dirArg); !errors.Is(err, ErrInvalid) {
				t.Fatalf("PlanRemovePath(%q) = %v, want ErrInvalid", dirArg, err)
			}
			if _, err := f.svc.RemovePath(api, dirArg); !errors.Is(err, ErrInvalid) {
				t.Fatalf("RemovePath(%q) = %v, want ErrInvalid", dirArg, err)
			}
		}

		afterCP, err := f.svc.Get(f.ws.ID, cp.ID)
		if err != nil {
			t.Fatal(err)
		}
		afterRepo := repoOf(t, afterCP, api)
		afterRef := gitRun(t, api, "rev-parse", repoRef(f.ws.ID, cp.ID, afterRepo))
		if afterRef != beforeRef || afterRepo.Commit != beforeRepo.Commit || afterRepo.Tree != beforeRepo.Tree || afterRepo.UntrackedCount != beforeRepo.UntrackedCount {
			t.Fatalf("directory rejection mutated checkpoint: before=%+v ref=%s, after=%+v ref=%s", beforeRepo, beforeRef, afterRepo, afterRef)
		}

		// treeWithout itself must reject unchanged trees (directory or missing path).
		common := filepath.Join(api, ".git")
		if _, err := f.svc.treeWithout(context.Background(), common, beforeRepo.Tree, "secrets"); err == nil {
			t.Fatal("treeWithout on directory path returned nil error")
		}
		if _, err := f.svc.treeWithout(context.Background(), common, beforeRepo.Tree, "missing.txt"); err == nil {
			t.Fatal("treeWithout on missing path returned nil error")
		}
	})

	t.Run("symlink_to_directory_blob_succeeds", func(t *testing.T) {
		f := newFixture(t, Options{})
		api := realPath(t, f.repos[0])
		writeFile(t, filepath.Join(api, "targetdir", "k.txt"), "val\n")
		if err := os.Symlink("targetdir", filepath.Join(api, "dirlink")); err != nil {
			t.Fatal(err)
		}
		cp := f.create(TriggerManual)
		blob := gitRun(t, api, "rev-parse", repoOf(t, cp, api).Tree+":dirlink")
		if err := os.Remove(filepath.Join(api, "dirlink")); err != nil {
			t.Fatal(err)
		}

		prev, err := f.svc.PlanRemovePath(api, "dirlink")
		if err != nil || prev.Checkpoints != 1 {
			t.Fatalf("PlanRemovePath(dirlink) = (%+v, %v), want 1 checkpoint", prev, err)
		}
		res, err := f.svc.RemovePath(api, "dirlink")
		if err != nil || res.Checkpoints != 1 || !res.ObjectDeleted {
			t.Fatalf("RemovePath(dirlink) = (%+v, %v), want Checkpoints=1 ObjectDeleted=true", res, err)
		}
		if _, err := gitTry(t, api, "cat-file", "-e", blob); err == nil {
			t.Fatal("symlink blob was not deleted")
		}
	})

	t.Run("mixed_file_then_dir_history_rewrites_only_blob_checkpoint", func(t *testing.T) {
		f := newFixture(t, Options{})
		api := realPath(t, f.repos[0])
		writeFile(t, filepath.Join(api, "entry"), "secret-blob-content\n")
		cpBlob := f.create(TriggerManual)
		blobOID := gitRun(t, api, "rev-parse", repoOf(t, cpBlob, api).Tree+":entry")

		if err := os.Remove(filepath.Join(api, "entry")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(api, "entry", "nested.txt"), "keep-me\n")
		cpDir := f.create(TriggerManual)
		dirRepoBefore := repoOf(t, cpDir, api)
		dirRefBefore := gitRun(t, api, "rev-parse", repoRef(f.ws.ID, cpDir.ID, dirRepoBefore))

		prev, err := f.svc.PlanRemovePath(api, "entry")
		if err != nil || prev.Checkpoints != 1 {
			t.Fatalf("PlanRemovePath(mixed) = (%+v, %v), want 1 checkpoint", prev, err)
		}
		res, err := f.svc.RemovePath(api, "entry")
		if err != nil || res.Checkpoints != 1 || !res.ObjectDeleted {
			t.Fatalf("RemovePath(mixed) = (%+v, %v), want Checkpoints=1 ObjectDeleted=true", res, err)
		}

		// Blob checkpoint had `entry` removed and its blob deleted.
		gotBlobCP, err := f.svc.Get(f.ws.ID, cpBlob.ID)
		if err != nil {
			t.Fatal(err)
		}
		if out := gitRun(t, api, "ls-tree", "-r", "--name-only", repoOf(t, gotBlobCP, api).Tree); strings.Contains(out, "entry") {
			t.Fatalf("blob checkpoint still contains entry: %s", out)
		}
		if _, err := gitTry(t, api, "cat-file", "-e", blobOID); err == nil {
			t.Fatal("removed blob OID still exists")
		}

		// Dir checkpoint was completely untouched.
		gotDirCP, err := f.svc.Get(f.ws.ID, cpDir.ID)
		if err != nil {
			t.Fatal(err)
		}
		dirRepoAfter := repoOf(t, gotDirCP, api)
		dirRefAfter := gitRun(t, api, "rev-parse", repoRef(f.ws.ID, cpDir.ID, dirRepoAfter))
		if dirRefAfter != dirRefBefore || dirRepoAfter.Commit != dirRepoBefore.Commit || dirRepoAfter.Tree != dirRepoBefore.Tree || dirRepoAfter.UntrackedCount != dirRepoBefore.UntrackedCount {
			t.Fatalf("dir checkpoint unexpectedly mutated: before=%+v ref=%s after=%+v ref=%s", dirRepoBefore, dirRefBefore, dirRepoAfter, dirRefAfter)
		}
	})
}
