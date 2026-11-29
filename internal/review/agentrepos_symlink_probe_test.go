package review

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// A .git symlink is a supported checkout form. The checkout top stays local,
// while Git's common object store is canonical. The original implementation
// used that canonical value for object-store deduplication.
func TestReviewerDotGitSymlinkCommonMatchesRevParse(t *testing.T) {
	e := newRootEnv(t)
	linked := filepath.Join(e.root, "repos/link/main")
	if err := os.MkdirAll(linked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.pack, ".git"), filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m := model.Manifest{Version: 1, ID: "run-dotgit-symlink", CWD: e.root, Created: now.Add(-time.Hour)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-time.Minute)}}, Seen: now,
		Changes: []model.Change{{Path: filepath.Join(linked, "new.go")}},
	}}}})
	got, err := TouchedRepos(context.Background(), e.ws, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Repo != linked {
		t.Fatalf("fixture did not reach the .git symlink checkout: %+v", got)
	}
	want := run(t, linked, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if got[0].Common != want {
		t.Fatalf("Common=%q, rev-parse=%q; object-store identity and reflog cache keys diverge", got[0].Common, want)
	}

	// The same canonical identity keys the reflog cache even when the checkout
	// reached it through its .git symlink.
	write(t, filepath.Join(linked, "new.go"), "package linked\n")
	gitAt(t, linked, now, "add", "new.go")
	gitAt(t, linked, now, "commit", "-q", "-m", "linked")
	spans := []span{{now.Add(-time.Minute), now.Add(time.Minute)}}
	if !committedIn(context.Background(), linked, spans) {
		t.Fatal("commit through the .git symlink was not found")
	}
	canonical := filepath.Join(e.pack, ".git", "logs", "HEAD")
	alias := filepath.Join(linked, ".git", "logs", "HEAD")
	reflogs.Lock()
	_, hasCanonical := reflogs.by[canonical]
	_, hasAlias := reflogs.by[alias]
	reflogs.Unlock()
	if !hasCanonical || hasAlias {
		t.Fatalf("reflog cache canonical[%q]=%v alias[%q]=%v", canonical, hasCanonical, alias, hasAlias)
	}
}

func TestAgentRepoCommonForSubmoduleMatchesRevParse(t *testing.T) {
	e := newRootEnv(t)
	source := newRepo(t, filepath.Join(e.base, "submodule-source"))
	run(t, e.pack, "-c", "protocol.file.allow=always", "submodule", "add", source, "sub")
	submodule := filepath.Join(e.pack, "sub")
	now := time.Now()
	m := model.Manifest{Version: 1, ID: "run-submodule", CWD: e.root, Created: now.Add(-time.Hour)}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	fakeSnapshots(t, map[string]model.Snapshot{m.ID: {Agents: []model.Agent{{
		Status: model.Active, UserTurns: []model.Entry{{Time: now.Add(-time.Minute)}}, Seen: now,
		Changes: []model.Change{{Path: filepath.Join(submodule, "new.go")}},
	}}}})
	got, err := TouchedRepos(context.Background(), e.ws, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Repo != submodule {
		t.Fatalf("fixture did not reach the submodule checkout: %+v", got)
	}
	want := run(t, submodule, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if got[0].Common != want {
		t.Fatalf("Common=%q, rev-parse=%q", got[0].Common, want)
	}
}
