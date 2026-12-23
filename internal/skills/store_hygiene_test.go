package skills

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/statefile"
)

// installOnce runs one preview+apply cycle and returns the stored record.
func installOnce(t *testing.T, s Store, target Target, name string, source Source) Record {
	t.Helper()
	r, err := s.Prepare(context.Background(), target, name, source, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.Apply(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestSkillsAppliedReviewIsRemoved(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(s.Dir, "reviews", r.ID)); err != nil {
		t.Fatal("preview package missing", err)
	}
	if _, err = s.Apply(r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(s.Dir, "reviews", r.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("applied preview was not removed", err)
	}
	if _, err = s.Apply(r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("reused applied preview must be 404", err)
	}
}

func TestSkillsExpiredReviewsAreSwept(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Root: filepath.Join(base, "selected")}
	stale, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// Age the persisted preview beyond its 24h expiry.
	doc := newReviewDoc(stale)
	doc.Expires = time.Now().UTC().Add(-time.Minute)
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.Dir, "reviews", stale.ID, "review.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Prepare(context.Background(), target, "other", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(s.Dir, "reviews", stale.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("expired review not swept on next Prepare", err)
	}
	if _, err = os.Stat(filepath.Join(s.Dir, "reviews", fresh.ID)); err != nil {
		t.Fatal("fresh review removed by sweep", err)
	}
	if _, err = s.ReadReview(stale.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired preview read must be 404", err)
	}
}

func TestSkillsVersionBackupsAreCapped(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}
	const rounds = VersionKeep + 3
	var ids []string
	for i := 0; i < rounds; i++ {
		fixture(t, source, "v"+string(rune('A'+i)))
		rec := installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
		ids = append(ids, rec.ID)
	}
	entries, err := os.ReadDir(filepath.Join(s.Dir, "versions"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != VersionKeep {
		t.Fatalf("version dirs = %d, want cap %d", len(entries), VersionKeep)
	}
	survived := map[string]bool{}
	for _, e := range entries {
		survived[e.Name()] = true
	}
	// The newest VersionKeep records survive; the oldest ones are pruned.
	for i, id := range ids {
		want := i >= rounds-VersionKeep
		if survived[id] != want {
			t.Fatalf("version %s survival = %v, want %v", id[:8], survived[id], want)
		}
	}
	// The latest backup always remains, so rollback still works.
	rb, err := s.Prepare(context.Background(), target, "demo", Source{}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(rb.ID); err != nil {
		t.Fatal(err)
	}
}

func TestSkillsUninstallRemovesDirBackupsAndPreviews(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "claude", Root: filepath.Join(base, "selected")}
	installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
	dest := filepath.Join(target.Root, "demo")
	versionDir := filepath.Join(s.Dir, "versions")
	if vers, _ := os.ReadDir(versionDir); len(vers) != 1 {
		t.Fatalf("versions before uninstall = %d", len(vers))
	}
	// A pending preview of the same skill must be removed with it.
	pending, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.Uninstall(target, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Action != "uninstall" {
		t.Fatal("uninstall not recorded", rec)
	}
	if _, err = os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("skill directory left behind", err)
	}
	if vers, _ := os.ReadDir(versionDir); len(vers) != 0 {
		t.Fatalf("version backups left behind: %d", len(vers))
	}
	if _, err = os.Stat(filepath.Join(s.Dir, "reviews", pending.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("pending preview left behind", err)
	}
	history, err := s.History(target, "demo")
	if err != nil || len(history) != 2 || history[1].Action != "uninstall" {
		t.Fatal("uninstall history record missing", history, err)
	}
	// Uninstalling again is a 404, not a silent success.
	if _, err = s.Uninstall(target, "demo"); !errors.Is(err, ErrNotFound) {
		t.Fatal("repeated uninstall must be 404", err)
	}
}

func TestSkillsUninstallReusesLinkSafetyChecks(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	outside := filepath.Join(base, "outside")
	fixture(t, outside, "outside")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Root: filepath.Join(base, "safe")}
	if err := os.MkdirAll(target.Root, 0700); err != nil {
		t.Fatal(err)
	}
	installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
	if err := os.RemoveAll(filepath.Join(target.Root, "demo")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target.Root, "demo")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Uninstall(target, "demo"); err == nil || !strings.Contains(err.Error(), "链接") {
		t.Fatal("uninstall followed a symlinked skill directory", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("uninstall touched the link target", err)
	}
}

func TestSkillsSourceCredentialsNeverReachDiskOrReader(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	fixture(t, filepath.Join(repo, "skills/demo"), "v1")
	initGitRepo(t, repo)
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}
	// Local absolute git URLs are hostless, so they pass through RedactURL
	// unchanged; this exercises the full Prepare→Apply→History path offline.
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "git", Path: repo, Subdir: "skills/demo"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.Source.Path, "TOKEN") || strings.Contains(r.Package.Source, "TOKEN") {
		t.Fatalf("credential leaked into review: %+v", r)
	}
	if _, err = s.Apply(r.ID); err != nil {
		t.Fatal(err)
	}
	history, err := s.History(target, "demo")
	if err != nil || len(history) != 1 {
		t.Fatal("history missing", history, err)
	}

	// An HTTPS source with credentials must be redacted at the write point.
	// Build the on-disk review the way an older build could have left it (with
	// the token still inside), then prove ReadReview and History strip it.
	secretURL := "https://oauth2:TOKEN@host.example/repo.git"
	redactedURL := "https://host.example/repo.git"
	if got := SanitizeSource(Source{Kind: "git", Path: secretURL}).Path; got != redactedURL {
		t.Fatalf("SanitizeSource = %q", got)
	}
	// Build a valid local source so a package exists on disk.
	localSrc := filepath.Join(base, "source-local")
	fixture(t, localSrc, "v1")
	stale, err := s.Prepare(context.Background(), target, "stale", Source{Kind: "local", Path: localSrc}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	doc := newReviewDoc(stale)
	doc.Source = Source{Kind: "git", Path: secretURL}
	doc.Package.Source = secretURL
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	reviewPath := filepath.Join(s.Dir, "reviews", stale.ID, "review.json")
	if err = os.WriteFile(reviewPath, b, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadReview(stale.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Source.Path, "TOKEN") || strings.Contains(got.Package.Source, "TOKEN") {
		t.Fatalf("stale review returned credentials: %+v", got)
	}
	if got.Source.Path != redactedURL || got.Package.Source != redactedURL {
		t.Fatalf("stale review redaction = %q / %q", got.Source.Path, got.Package.Source)
	}

	// A history record written by an older build is redacted on read.
	all, err := s.loadHistory()
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, Record{ID: "legacyrecord0000000000000000000000", At: time.Now().UTC(), Action: "install", Target: target, Name: "legacy",
		Source: Source{Kind: "git", Path: "https://oauth2:OLDTOKEN@host.example/legacy.git"}})
	if err = s.saveHistory(all); err != nil {
		t.Fatal(err)
	}
	legacyHistory, err := s.History(target, "legacy")
	if err != nil || len(legacyHistory) != 1 || strings.Contains(legacyHistory[0].Source.Path, "OLDTOKEN") {
		t.Fatal("legacy record credential leak", legacyHistory, err)
	}
}

func TestSkillsReviewMissingIsNotFoundAndChangedTargetIsConflict(t *testing.T) {
	base := t.TempDir()
	if _, err := (Store{Dir: filepath.Join(base, "state")}).ReadReview("0123456789abcdef0123456789abcdef"); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing review must be ErrNotFound", err)
	}
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Root: filepath.Join(base, "target")}
	fixture(t, filepath.Join(target.Root, "demo"), "original")
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	fixture(t, filepath.Join(target.Root, "demo"), "user-edit")
	if _, err = s.Apply(r.ID); !errors.Is(err, ErrConflict) {
		t.Fatal("changed target must be ErrConflict", err)
	}
}

func TestSkillsHistoryV0BareArrayUpgrades(t *testing.T) {
	base := t.TempDir()
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Root: filepath.Join(base, "selected")}
	legacy := []Record{{ID: "0123456789abcdef0123456789abcdef", At: time.Now().UTC(), Action: "install", Target: target, Name: "demo",
		Source: Source{Kind: "local", Path: "/data/u/src"}, Version: "sha256:abc"}}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir, "history.json")
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := s.History(target, "demo")
	if err != nil || len(got) != 1 || got[0].Version != "sha256:abc" {
		t.Fatal("v0 history not upgraded", got, err)
	}
	// The next write is the version-1 envelope.
	if err = s.saveHistory(legacy); err != nil {
		t.Fatal(err)
	}
	doc, err := historyKind.Load(path)
	if err != nil || doc.From != 1 {
		t.Fatalf("history not rewritten at v1: from=%d err=%v", doc.From, err)
	}
}

func TestSkillsReviewV0FromPreviousBuildIsRejectedAndSwept(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	stateRoot := filepath.Join(base, "state")
	s := Store{Dir: filepath.Join(stateRoot, "skills")}
	target := Target{Root: filepath.Join(base, "selected")}
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// A previous build wrote the skill hash in "version" (a string), with no
	// statefile version field. This build cannot interpret it, so the preview
	// must fail closed as not-found rather than apply unreviewed bytes.
	old := map[string]any{
		"id": r.ID, "at": r.At, "action": r.Action, "target": r.Target, "name": r.Name,
		"source": r.Source, "version": r.Version, "package": r.Package,
		"expected": r.Expected, "expires": r.Expires,
	}
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	reviewDir := filepath.Join(s.Dir, "reviews", r.ID)
	if err = os.WriteFile(filepath.Join(reviewDir, "review.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadReview(r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("legacy preview must be ErrNotFound", err)
	}
	// The next Prepare sweeps the unusable legacy preview directory.
	if _, err = s.Prepare(context.Background(), target, "other", Source{Kind: "local", Path: source}, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(reviewDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("legacy preview not swept", err)
	}
}

func TestSkillsKindsEnterRollingBackupAndRestore(t *testing.T) {
	base := t.TempDir()
	stateRoot := filepath.Join(base, "state")
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(stateRoot, "skills")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}
	installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
	// An applied preview is removed, so keep one unapplied preview on disk to
	// prove the skills-review kind is backed up as well.
	pending, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Join(s.Dir, "reviews", pending.ID))
	dirs := statefile.Dirs{Config: filepath.Join(base, "config"), State: stateRoot}
	snap, err := statefile.TakeSnapshot(dirs, statefile.ReasonManual, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, f := range snap.Files {
		kinds[f.Kind] = true
	}
	if !kinds["skills-history"] || !kinds["skills-review"] {
		t.Fatalf("skills kinds missing from snapshot: %v", kinds)
	}
	// Damage history, then restore the class and prove the record comes back.
	historyPath := filepath.Join(s.Dir, "history.json")
	if err = os.Remove(historyPath); err != nil {
		t.Fatal(err)
	}
	res, err := statefile.Restore(dirs, "skills", time.Time{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) == 0 {
		t.Fatal("restore put no files back")
	}
	history, err := s.History(target, "demo")
	if err != nil || len(history) != 1 {
		t.Fatal("restored history unreadable", history, err)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func initGitRepo(t *testing.T, repo string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, b, err)
		}
	}
	run("init", repo)
	run("-C", repo, "add", ".")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture")
}

func TestSkillsPrepareDoesNotBlockConcurrentTransactions(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}

	entered := make(chan struct{})
	release := make(chan struct{})
	type prepResult struct {
		review Review
		err    error
	}
	done := make(chan prepResult, 1)
	go func() {
		r, err := s.Prepare(context.Background(), target, "slow", Source{Kind: "builtin", Path: "builtin:slow"}, func() (Package, error) {
			close(entered)
			<-release
			return Inspect(source)
		}, false)
		done <- prepResult{review: r, err: err}
	}()

	<-entered

	// While slow Prepare is inside its fetch callback, another Prepare, Apply,
	// and Uninstall on the same store must proceed without blocking on transactions.Lock.
	otherDone := make(chan error, 1)
	go func() {
		r, err := s.Prepare(context.Background(), target, "fast", Source{Kind: "local", Path: source}, nil, false)
		if err != nil {
			otherDone <- err
			return
		}
		if _, err := s.Apply(r.ID); err != nil {
			otherDone <- err
			return
		}
		if _, err := s.Uninstall(target, "fast"); err != nil {
			otherDone <- err
			return
		}
		otherDone <- nil
	}()

	select {
	case err := <-otherDone:
		if err != nil {
			close(release)
			t.Fatalf("concurrent Prepare/Apply/Uninstall failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("concurrent Prepare/Apply/Uninstall blocked while slow Prepare was fetching")
	}

	close(release)
	res := <-done
	if res.err != nil {
		t.Fatalf("slow Prepare failed: %v", res.err)
	}
	if _, err := s.Apply(res.review.ID); err != nil {
		t.Fatalf("Apply of slow Prepare review failed: %v", err)
	}
}

func TestSkillsStagingDirProtectedAndStaleStagingSwept(t *testing.T) {
	base := t.TempDir()
	s := Store{Dir: filepath.Join(base, "state")}
	reviewsDir := filepath.Join(s.Dir, "reviews")

	freshStage := filepath.Join(reviewsDir, stagingPrefix+"0123456789abcdef0123456789abcdef")
	staleStage := filepath.Join(reviewsDir, stagingPrefix+"fedcba9876543210fedcba9876543210")
	legacyV0 := filepath.Join(reviewsDir, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	for _, d := range []string{
		filepath.Join(freshStage, "package"),
		filepath.Join(staleStage, "package"),
		filepath.Join(legacyV0, "package"),
	} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().UTC().Add(-25 * time.Hour)
	if err := os.Chtimes(staleStage, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// Legacy v0 review has string "version" instead of integer version.
	legacyJSON := `{"version":"sha256:legacy","expires":"2099-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(legacyV0, "review.json"), []byte(legacyJSON), 0600); err != nil {
		t.Fatal(err)
	}

	s.pruneExpiredReviews(time.Now().UTC())

	if _, err := os.Stat(freshStage); err != nil {
		t.Fatalf("in-flight staging dir was removed by pruneExpiredReviews: %v", err)
	}
	if _, err := os.Stat(staleStage); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stale >24h staging dir was not swept: %v", err)
	}
	if _, err := os.Stat(legacyV0); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy v0 review dir was not swept: %v", err)
	}
}

func TestSkillsPrepareRejectsMidFetchSymlinkRedirectAndCleansStage(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	oldRoot := filepath.Join(base, "old")
	newRoot := filepath.Join(base, "new")
	alias := filepath.Join(base, "selected")
	if err := os.MkdirAll(oldRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(oldRoot, alias); err != nil {
		t.Fatal(err)
	}

	s := Store{Dir: filepath.Join(base, "state")}
	_, err := s.Prepare(context.Background(), Target{Root: alias}, "demo", Source{Kind: "builtin", Path: "builtin:demo"}, func() (Package, error) {
		if rmErr := os.Remove(alias); rmErr != nil {
			return Package{}, rmErr
		}
		if symErr := os.Symlink(newRoot, alias); symErr != nil {
			return Package{}, symErr
		}
		return Inspect(source)
	}, false)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "真实路径已变更") {
		t.Fatalf("mid-fetch symlink redirect err = %v, want ErrInvalid with 真实路径已变更", err)
	}
	entries, err := os.ReadDir(filepath.Join(s.Dir, "reviews"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging or review dirs left behind after rejected Prepare: %v", entries)
	}
}

func TestSkillsSecondUninstallPreservesOtherBackupsAndPruneIgnoresUninstalls(t *testing.T) {
	base := t.TempDir()
	srcKeep := filepath.Join(base, "src-keep")
	srcDemo := filepath.Join(base, "src-demo")
	srcChurn := filepath.Join(base, "src-churn")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}

	// Install and upgrade unrelated skill "keep" so it has rollbackable version backups.
	fixture(t, srcKeep, "keep-v1")
	keep1 := installOnce(t, s, target, "keep", Source{Kind: "local", Path: srcKeep})
	fixture(t, srcKeep, "keep-v2")
	keep2 := installOnce(t, s, target, "keep", Source{Kind: "local", Path: srcKeep})

	// Install and uninstall "demo" twice. The second uninstall sees the earlier
	// empty-ID uninstall record in history.json and must not wipe versions/.
	fixture(t, srcDemo, "demo-v1")
	installOnce(t, s, target, "demo", Source{Kind: "local", Path: srcDemo})
	if _, err := s.Uninstall(target, "demo"); err != nil {
		t.Fatal(err)
	}
	fixture(t, srcDemo, "demo-v2")
	installOnce(t, s, target, "demo", Source{Kind: "local", Path: srcDemo})
	if _, err := s.Uninstall(target, "demo"); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{keep1.ID, keep2.ID} {
		if _, err := os.Stat(filepath.Join(s.Dir, "versions", id)); err != nil {
			t.Fatalf("unrelated skill backup %s was wiped by second uninstall: %v", id, err)
		}
	}

	// Rollback of "keep" must still succeed and restore keep-v1.
	rb, err := s.Prepare(context.Background(), target, "keep", Source{}, nil, true)
	if err != nil {
		t.Fatalf("rollback Prepare of unrelated skill failed: %v", err)
	}
	if _, err := s.Apply(rb.ID); err != nil {
		t.Fatalf("rollback Apply of unrelated skill failed: %v", err)
	}
	if got := string(mustRead(t, filepath.Join(target.Root, "keep", "SKILL.md"))); !strings.Contains(got, "keep-v1") {
		t.Fatalf("rollback did not restore keep-v1: %q", got)
	}

	// Empty-ID uninstall records must not consume VersionKeep slots during pruneVersions.
	for i := 0; i < 3; i++ {
		fixture(t, srcChurn, "churn-pre-"+string(rune('0'+i)))
		installOnce(t, s, target, "churn", Source{Kind: "local", Path: srcChurn})
		if _, err := s.Uninstall(target, "churn"); err != nil {
			t.Fatal(err)
		}
	}
	var keptIDs []string
	for i := 0; i < VersionKeep; i++ {
		fixture(t, srcChurn, "churn-keep-"+string(rune('0'+i)))
		rec := installOnce(t, s, target, "churn", Source{Kind: "local", Path: srcChurn})
		keptIDs = append(keptIDs, rec.ID)
	}
	for _, id := range keptIDs {
		if _, err := os.Stat(filepath.Join(s.Dir, "versions", id)); err != nil {
			t.Fatalf("version backup %s prematurely evicted by uninstall records: %v", id, err)
		}
	}
}

func TestSkillsUninstallReadOnlyHistoryPreservesData(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}

	installed := installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
	dest := filepath.Join(target.Root, "demo")
	verDir := filepath.Join(s.Dir, "versions", installed.ID)
	pending, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	reviewDir := filepath.Join(s.Dir, "reviews", pending.ID)

	// Rewrite history.json as version 2 (written by a newer Argo build).
	historyPath := filepath.Join(s.Dir, "history.json")
	var doc map[string]any
	if err := json.Unmarshal(mustRead(t, historyPath), &doc); err != nil {
		t.Fatal(err)
	}
	doc["version"] = 2
	v2Bytes, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	v2Bytes = append(v2Bytes, '\n')
	if err := os.WriteFile(historyPath, v2Bytes, 0600); err != nil {
		t.Fatal(err)
	}

	// Read-only History queries still work against a newer-version file.
	hist, err := s.History(target, "demo")
	if err != nil || len(hist) != 1 || hist[0].ID != installed.ID {
		t.Fatalf("History on v2 file = %+v, err=%v", hist, err)
	}

	// Uninstall must fail fast with *statefile.ReadOnlyError before mutating disk.
	_, err = s.Uninstall(target, "demo")
	var ro *statefile.ReadOnlyError
	if !errors.As(err, &ro) || ro.Version != 2 {
		t.Fatalf("Uninstall on v2 history err = %v, want *statefile.ReadOnlyError(v2)", err)
	}
	if got := string(mustRead(t, filepath.Join(dest, "SKILL.md"))); !strings.Contains(got, "v1") {
		t.Fatalf("installed skill was altered or removed: %q", got)
	}
	if _, err := os.Stat(verDir); err != nil {
		t.Fatalf("version backup %s was deleted on read-only Uninstall: %v", installed.ID, err)
	}
	if _, err := os.Stat(reviewDir); err != nil {
		t.Fatalf("pending review %s was deleted on read-only Uninstall: %v", pending.ID, err)
	}
	if got := string(mustRead(t, historyPath)); got != string(v2Bytes) {
		t.Fatalf("read-only history.json was modified:\ngot:  %s\nwant: %s", got, v2Bytes)
	}
	if entries, err := os.ReadDir(target.Root); err != nil || len(entries) != 1 || entries[0].Name() != "demo" {
		t.Fatalf("unexpected entries left in target root: %v (err=%v)", entries, err)
	}

	// Apply must also fail fast with *statefile.ReadOnlyError without creating a version dir.
	_, err = s.Apply(pending.ID)
	ro = nil
	if !errors.As(err, &ro) || ro.Version != 2 {
		t.Fatalf("Apply on v2 history err = %v, want *statefile.ReadOnlyError(v2)", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "versions", pending.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Apply created version dir on read-only history: err=%v", err)
	}
	if _, err := os.Stat(reviewDir); err != nil {
		t.Fatalf("pending review was removed on read-only Apply: %v", err)
	}
}

func TestSkillsUninstallSaveHistoryFailureRestoresTargetAndPreservesBackups(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 is bypassed by root")
	}
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "claude", Root: filepath.Join(base, "selected")}

	installed := installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
	dest := filepath.Join(target.Root, "demo")
	verDir := filepath.Join(s.Dir, "versions", installed.ID)
	pending, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	reviewDir := filepath.Join(s.Dir, "reviews", pending.ID)

	// Make state dir read-only so loading v1 history succeeds, staging dest succeeds,
	// and saveHistory fails on atomic temp-file creation in s.Dir.
	t.Cleanup(func() { _ = os.Chmod(s.Dir, 0700) })
	if err := os.Chmod(s.Dir, 0500); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Uninstall(target, "demo"); err == nil {
		t.Fatal("expected Uninstall to fail when state dir is unwritable")
	}
	if err := os.Chmod(s.Dir, 0700); err != nil {
		t.Fatal(err)
	}

	// Target directory, version backups, and pending review must all remain intact.
	if p, err := Inspect(dest); err != nil || p.Version != installed.Version {
		t.Fatalf("target was not restored after saveHistory failure: version=%q want=%q err=%v", p.Version, installed.Version, err)
	}
	if _, err := os.Stat(verDir); err != nil {
		t.Fatalf("version backup was deleted before saveHistory succeeded: %v", err)
	}
	if _, err := os.Stat(reviewDir); err != nil {
		t.Fatalf("pending review was deleted before saveHistory succeeded: %v", err)
	}
	if entries, err := os.ReadDir(target.Root); err != nil || len(entries) != 1 || entries[0].Name() != "demo" {
		t.Fatalf("staging directory left behind after rollback: %v (err=%v)", entries, err)
	}

	// Retrying Uninstall after permissions are restored must succeed cleanly.
	rec, err := s.Uninstall(target, "demo")
	if err != nil {
		t.Fatalf("retry Uninstall failed: %v", err)
	}
	if rec.Action != "uninstall" {
		t.Fatalf("retry record = %+v", rec)
	}
	if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("skill dir survived retry Uninstall: %v", err)
	}
	if _, err := os.Stat(verDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("version backup survived retry Uninstall: %v", err)
	}
	if _, err := os.Stat(reviewDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending review survived retry Uninstall: %v", err)
	}
}

func TestSkillsUninstallUpgradesLegacyV0History(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}

	installed := installOnce(t, s, target, "demo", Source{Kind: "local", Path: source})
	pending, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	// Rewrite history.json as a legacy v0 bare array so Uninstall must upgrade
	// via historyKind.Load instead of failing a pre-Load Writable check.
	historyPath := filepath.Join(s.Dir, "history.json")
	v0Bytes, err := json.Marshal([]Record{installed})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(historyPath, v0Bytes, 0600); err != nil {
		t.Fatal(err)
	}

	rec, err := s.Uninstall(target, "demo")
	if err != nil {
		t.Fatalf("Uninstall on legacy v0 history failed: %v", err)
	}
	if rec.Action != "uninstall" {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(target.Root, "demo")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("skill dir not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "versions", installed.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("version backup not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "reviews", pending.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pending review not removed: %v", err)
	}
	doc, err := historyKind.Load(historyPath)
	if err != nil || doc.From != 1 || doc.ReadOnly {
		t.Fatalf("history not upgraded to v1: from=%d ro=%v err=%v", doc.From, doc.ReadOnly, err)
	}
	hist, err := s.History(target, "demo")
	if err != nil || len(hist) != 2 || hist[0].ID != installed.ID || hist[1].Action != "uninstall" {
		t.Fatalf("upgraded history = %+v, err=%v", hist, err)
	}
}
