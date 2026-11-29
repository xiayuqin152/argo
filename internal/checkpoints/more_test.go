package checkpoints

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// randomFile writes n incompressible bytes (zlib would shrink a pattern).
func randomFile(t *testing.T, path string, n int) {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0644); err != nil {
		t.Fatal(err)
	}
}

func repoOf(t *testing.T, cp Checkpoint, path string) Repo {
	t.Helper()
	for _, r := range cp.Repos {
		if r.Path == path {
			return r
		}
	}
	t.Fatalf("检查点里没有仓库 %s", path)
	return Repo{}
}

// C-05: every checkpoint records +a ~m -d against the previous one.
func TestDeltaAgainstPreviousCheckpoint(t *testing.T) {
	f := newFixture(t, Options{})
	api, web := realPath(t, f.repos[0]), realPath(t, f.repos[1])
	first := f.create(TriggerManual)
	if first.Delta != nil {
		t.Fatalf("the first checkpoint has nothing to compare with: %+v", first.Delta)
	}
	writeFile(t, filepath.Join(api, "a.txt"), "two\n")
	writeFile(t, filepath.Join(api, "new.txt"), "new\n")
	if err := os.Remove(filepath.Join(api, "sub/b.txt")); err != nil {
		t.Fatal(err)
	}
	second := f.create(TriggerManual)
	if second.Delta == nil || *second.Delta != (Delta{Added: 1, Modified: 1, Deleted: 1}) {
		t.Fatalf("delta: %+v", second.Delta)
	}
	if d := repoOf(t, second, api).Delta; d == nil || *d != (Delta{1, 1, 1}) {
		t.Fatalf("api delta: %+v", d)
	}
	if d := repoOf(t, second, web).Delta; d == nil || *d != (Delta{}) {
		t.Fatalf("web delta: %+v", d)
	}
	// Relative to the previous checkpoint, not HEAD: one more edit is one
	// modification even though three paths differ from HEAD.
	writeFile(t, filepath.Join(api, "a.txt"), "three\n")
	third := f.create(TriggerManual)
	if *third.Delta != (Delta{Modified: 1}) || third.Files != 3 {
		t.Fatalf("third: delta %+v files %d", third.Delta, third.Files)
	}
}

// C-05: the pre-restore checkpoint's note is the user's, not the raw id.
func TestPreRestoreNoteIsNotTheID(t *testing.T) {
	f := newFixture(t, Options{})
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "two\n")
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.PreCheckpoint.Note != "" || res.PreCheckpoint.RestoreOf != base.ID || res.PreCheckpoint.Trigger != TriggerRestore {
		t.Fatalf("pre-restore: %+v", res.PreCheckpoint)
	}
}

// C-05: paths[] selects several files and whole directories, across repos.
func TestRestoreManyPathsAndDirectories(t *testing.T) {
	f := newFixture(t, Options{})
	api, web := realPath(t, f.repos[0]), realPath(t, f.repos[1])
	writeFile(t, filepath.Join(api, "sub/c.txt"), "cee\n")
	writeFile(t, filepath.Join(api, "sub2/d.txt"), "dee\n")
	base := f.create(TriggerManual)
	for _, p := range []string{"a.txt", "sub/b.txt", "sub/c.txt", "sub2/d.txt"} {
		writeFile(t, filepath.Join(api, p), "changed\n")
	}
	writeFile(t, filepath.Join(api, "sub/new.txt"), "new\n")
	writeFile(t, filepath.Join(web, "w.txt"), "changed\n")

	// A directory is everything below it; "sub" is not a prefix of "sub2".
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, api, []string{"sub"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Repos) != 1 {
		t.Fatalf("repos: %+v", plan.Repos)
	}
	rp := plan.Repos[0]
	if len(rp.Rewrite) != 2 || rp.Rewrite[0].Rel != "sub/b.txt" || rp.Rewrite[1].Rel != "sub/c.txt" || len(rp.Delete) != 1 || rp.Delete[0].Rel != "sub/new.txt" {
		t.Fatalf("directory plan: rewrite %+v delete %+v", rp.Rewrite, rp.Delete)
	}
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, api, []string{"sub"}, RestoreOptions{})
	if err != nil || res.Failures() {
		t.Fatalf("restore: %+v %v", res, err)
	}
	if readFile(t, filepath.Join(api, "sub/b.txt")) != "bee\n" || readFile(t, filepath.Join(api, "sub/c.txt")) != "cee\n" {
		t.Fatal("directory not restored")
	}
	if _, err := os.Stat(filepath.Join(api, "sub/new.txt")); !os.IsNotExist(err) {
		t.Fatal("new file in the directory not deleted")
	}
	if readFile(t, filepath.Join(api, "sub2/d.txt")) != "changed\n" || readFile(t, filepath.Join(api, "a.txt")) != "changed\n" {
		t.Fatal("restore went outside the directory")
	}

	// Absolute paths pick their repositories; the rest stays.
	res, err = f.restoreConfirmed(f.ws.ID, base.ID, "", []string{filepath.Join(api, "a.txt"), filepath.Join(web, "w.txt")}, RestoreOptions{})
	if err != nil || res.Failures() || len(res.Rewritten) != 2 {
		t.Fatalf("multi-repo restore: %+v %v", res, err)
	}
	if readFile(t, filepath.Join(api, "a.txt")) != "one\n" || readFile(t, filepath.Join(web, "w.txt")) != "web\n" || readFile(t, filepath.Join(api, "sub2/d.txt")) != "changed\n" {
		t.Fatal("multi-file restore wrong")
	}
}

func TestRestorePathsValidation(t *testing.T) {
	f := newFixture(t, Options{})
	base := f.create(TriggerManual)
	for _, paths := range [][]string{{"a.txt"}, {"/elsewhere/x"}, {filepath.Join(f.repos[0], "..", "x")}} {
		if _, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", paths); !errors.Is(err, ErrInvalid) {
			t.Fatalf("paths %v: %v", paths, err)
		}
	}
	if _, err := f.svc.PlanRestore(f.ws.ID, base.ID, f.repos[0], []string{"../web/w.txt"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("escape: %v", err)
	}
	// The old single "path" must not be ignored (that would restore all).
	mux := http.NewServeMux()
	f.svc.Register(mux)
	for _, ep := range []string{"plan", "restore"} {
		req := httptest.NewRequest("POST", "/api/checkpoints/"+base.ID+"/"+ep+"?ws="+f.ws.ID, strings.NewReader(`{"path":"a.txt","confirm":true}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "paths") {
			t.Fatalf("%s with path: %d %s", ep, rec.Code, rec.Body)
		}
		req = httptest.NewRequest("POST", "/api/checkpoints/"+base.ID+"/"+ep+"?ws="+f.ws.ID, strings.NewReader(`{"paths":[],"confirm":true}`))
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "没有选择") {
			t.Fatalf("%s with an empty selection: %d %s", ep, rec.Code, rec.Body)
		}
	}
}

// Every path handed to git is literal: "a*" must not also restore "ab".
func TestRestorePathsAreLiteral(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	for _, name := range []string{"a*", "ab", "f?.txt", "fx.txt", "[ab].md", "a.md"} {
		writeFile(t, filepath.Join(api, name), "orig\n")
	}
	gitRun(t, api, "add", "-A")
	gitRun(t, api, "commit", "-qm", "globs")
	base := f.create(TriggerManual)
	for _, name := range []string{"a*", "ab", "f?.txt", "fx.txt", "[ab].md", "a.md"} {
		writeFile(t, filepath.Join(api, name), "changed\n")
	}
	gitRun(t, api, "add", "-A")
	res, err := f.resetConfirmed(base.ID, api, []string{"a*", "f?.txt", "[ab].md"})
	if err != nil || res.Failures() {
		t.Fatalf("restore: %+v %v", res, err)
	}
	for name, want := range map[string]string{"a*": "orig\n", "f?.txt": "orig\n", "[ab].md": "orig\n", "ab": "changed\n", "fx.txt": "changed\n", "a.md": "changed\n"} {
		if got := readFile(t, filepath.Join(api, name)); got != want {
			t.Fatalf("work tree %s = %q, want %q", name, got, want)
		}
		if got := gitRun(t, api, "show", ":"+name) + "\n"; got != want {
			t.Fatalf("index %s = %q, want %q", name, got, want)
		}
	}
}

// C-09: pinned checkpoints survive the retention limit and a cleanup.
func TestPinnedSurvivesRetentionAndPrune(t *testing.T) {
	s := &Service{keep: 2}
	st := stateFile{}
	for i := 0; i < 4; i++ {
		st.Checkpoints = append(st.Checkpoints, Checkpoint{ID: fmt.Sprintf("m%d", i), Trigger: TriggerManual, Pinned: i == 3})
	}
	if err := s.pruneLocked("ws", &st); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, cp := range st.Checkpoints {
		ids = append(ids, cp.ID)
	}
	// The pinned one does not take a slot: the two newest stay too.
	if strings.Join(ids, ",") != "m0,m1,m3" {
		t.Fatalf("kept %v", ids)
	}

	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	pinned := f.create(TriggerManual)
	if _, err := f.svc.SetPinned(f.ws.ID, pinned.ID, true); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(api, "a.txt"), "two\n")
	f.create(TriggerManual)
	preview, err := f.svc.PlanPrune(f.ws.ID, 0)
	if err != nil || preview.PinnedKept != 1 || len(preview.Remove) != 1 || preview.Remove[0].ID == pinned.ID {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	left, err := pruneConfirmed(f, f.ws.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].ID != pinned.ID || !left[0].Pinned {
		t.Fatalf("left: %+v", left)
	}
	if _, err := gitTry(t, api, "rev-parse", "--verify", refName(f.ws.ID, pinned.ID)); err != nil {
		t.Fatal("pinned ref deleted")
	}
	if _, err := f.svc.SetPinned(f.ws.ID, "nope", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
}

// C-07: untracked content over the totals is left out by whole directories,
// the largest first, and a restore neither rewrites nor deletes below them.
func TestUntrackedTotalsSkipWholeDirectories(t *testing.T) {
	f := newFixture(t, Options{MaxUntrackedBytes: 64 << 10, MaxUntrackedFiles: 40})
	api := realPath(t, f.repos[0])
	randomFile(t, filepath.Join(api, "data/x/big1.bin"), 40<<10)
	randomFile(t, filepath.Join(api, "data/big2.bin"), 40<<10)
	randomFile(t, filepath.Join(api, "small/s.bin"), 4<<10)
	writeFile(t, filepath.Join(api, "notes.txt"), "keep me\n")
	// A few files of many/ fit the totals and are recorded by cp.
	for i := 0; i < 5; i++ {
		writeFile(t, filepath.Join(api, "many", fmt.Sprintf("f%02d.txt", i)), "x\n")
	}
	cp := f.create(TriggerManual)
	r := repoOf(t, cp, api)
	if len(r.SkippedDirs) != 1 || r.SkippedDirs[0].Dir != "data" || r.SkippedDirs[0].Files != 2 || r.SkippedDirs[0].Bytes != 80<<10 || r.SkippedDirs[0].Loose {
		t.Fatalf("skipped dirs: %+v", r.SkippedDirs)
	}
	ls := gitRun(t, api, "ls-tree", "-r", "--name-only", r.Tree)
	if strings.Contains(ls, "data/") || !strings.Contains(ls, "small/s.bin") || !strings.Contains(ls, "notes.txt") || !strings.Contains(ls, "many/f00.txt") {
		t.Fatalf("tree: %s", ls)
	}
	if r.Millis < 0 || r.AddedBytes <= 0 {
		t.Fatalf("cost not recorded: %d ms, %d bytes", r.Millis, r.AddedBytes)
	}

	// Many small files: the count limit picks the directory with most files.
	// many/f00–f04 now differ from cp only by being unrecorded: a restore of
	// cp must not rewrite them.
	for i := 0; i < 50; i++ {
		writeFile(t, filepath.Join(api, "many", fmt.Sprintf("f%02d.txt", i)), "x\n")
	}
	cp2 := f.create(TriggerManual)
	dirs := repoOf(t, cp2, api).SkippedDirs
	if len(dirs) != 2 || dirs[0].Dir != "data" || dirs[1].Dir != "many" || dirs[1].Files != 50 {
		t.Fatalf("count limit: %+v", dirs)
	}

	// Restoring cp (no data/ recorded): data/ is reported once, never deleted.
	plan, err := f.svc.PlanRestore(f.ws.ID, cp.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rp := repoPlan(t, plan, api)
	for _, d := range append(rp.Delete, rp.Rewrite...) {
		if strings.HasPrefix(d.Rel, "data/") || strings.HasPrefix(d.Rel, "many/") {
			t.Fatalf("plan touches an unrecorded path %s", d.Rel)
		}
	}
	var dataEntries int
	for _, s := range rp.Skipped {
		if strings.HasPrefix(s.Rel, "data") {
			dataEntries++
			if s.Rel != "data/" || !strings.Contains(s.Reason, ".gitignore") {
				t.Fatalf("skip entry: %+v", s)
			}
		}
	}
	var manyEntry bool
	for _, s := range rp.Skipped {
		manyEntry = manyEntry || s.Rel == "many/" && strings.Contains(s.Reason, "当前超过")
	}
	if dataEntries != 1 || !manyEntry {
		t.Fatalf("data entries: %d in %+v", dataEntries, rp.Skipped)
	}
	if _, err := f.restoreConfirmed(f.ws.ID, cp.ID, "", nil, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(api, "data/big2.bin")); err != nil {
		t.Fatalf("restore deleted a skipped directory: %v", err)
	}
	// many/ is over the limit now: the pre-restore checkpoint cannot record
	// it, so the restore must not delete or rewrite any of it.
	if _, err := os.Stat(filepath.Join(api, "many/f49.txt")); err != nil {
		t.Fatalf("restore deleted an unrecorded directory: %v", err)
	}

	// Now under the limits again: data/big2.bin is untracked and absent from
	// cp, which never recorded data/ — it must still not be deleted.
	for _, p := range []string{"many", "data/x"} {
		if err := os.RemoveAll(filepath.Join(api, p)); err != nil {
			t.Fatal(err)
		}
	}
	plan, err = f.svc.PlanRestore(f.ws.ID, cp.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range repoPlan(t, plan, api).Delete {
		if strings.HasPrefix(d.Rel, "data/") {
			t.Fatalf("would delete %s that the checkpoint left out", d.Rel)
		}
	}
}

func TestPickSkippedDirsLooseFiles(t *testing.T) {
	var files []untrackedFile
	for i := 0; i < 5; i++ {
		files = append(files, untrackedFile{rel: fmt.Sprintf("loose%d.txt", i), size: 1})
	}
	files = append(files, untrackedFile{rel: "src/gen.go", size: 1}, untrackedFile{rel: "u/a/b.txt", size: 1})
	dirs, skipped := pickSkippedDirs(files, []string{"u/", "src/gen.go", "loose0.txt"}, 100, 3)
	if len(dirs) != 1 || dirs[0] != (SkippedDir{Dir: "", Loose: true, Bytes: 5, Files: 5}) || len(skipped) != 5 {
		t.Fatalf("dirs %+v skipped %v", dirs, skipped)
	}
	if _, ok := inSkippedUnit("loose9.txt", dirs); !ok {
		t.Fatal("a root file is in the loose root unit")
	}
	if _, ok := inSkippedUnit("src/x.txt", dirs); ok {
		t.Fatal("a file in another directory is not")
	}
}

// C-05: the confirmation shows one file's diff without VS Code.
func TestDiffFile(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(api, "a.txt"), "two\n")
	writeFile(t, filepath.Join(api, "new.txt"), "brand new\n")
	if err := os.Remove(filepath.Join(api, "sub/b.txt")); err != nil {
		t.Fatal(err)
	}
	refsBefore := gitRun(t, api, "for-each-ref")
	looseBefore := gitRun(t, api, "count-objects")

	d, err := f.svc.DiffFile(f.ws.ID, base.ID, "", filepath.Join(api, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !d.Before || !d.After || !strings.HasPrefix(d.Diff, "@@") || !strings.Contains(d.Diff, "\n-one\n+two\n") {
		t.Fatalf("modified: %+v", d)
	}
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, "new.txt")
	if err != nil || d.Before || !d.After || !strings.Contains(d.Diff, "+brand new") {
		t.Fatalf("new: %+v %v", d, err)
	}
	d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, "sub/b.txt")
	if err != nil || !d.Before || d.After || !strings.Contains(d.Diff, "-bee") {
		t.Fatalf("deleted: %+v %v", d, err)
	}
	// git calls a file binary when it holds a NUL byte; random bytes have
	// none in about 2% of 1 KB samples, so write one explicitly.
	writeFile(t, filepath.Join(api, "blob.bin"), "PK\x03\x04\x00\x00binary\x00payload")
	if d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, "blob.bin"); err != nil || !d.Binary {
		t.Fatalf("binary: %+v %v", d, err)
	}
	randomFile(t, filepath.Join(api, "huge.bin"), MaxDiffSide+1)
	if d, err = f.svc.DiffFile(f.ws.ID, base.ID, api, "huge.bin"); err != nil || !d.TooLarge || d.Diff != "" {
		t.Fatalf("too large: %+v %v", d, err)
	}
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
	if err := os.Symlink(outside, filepath.Join(api, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.DiffFile(f.ws.ID, base.ID, api, "link/secret.txt"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlinked parent: %v", err)
	}
	if gitRun(t, api, "for-each-ref") != refsBefore || gitRun(t, api, "count-objects") != looseBefore {
		t.Fatal("a diff wrote refs or objects into the repository")
	}
}

// A same-size edit right after `git add`, in the same mtime tick as the
// index (git's "racy" entry), must still be recorded: the seeded copy keeps
// the real index's mtime so git re-checks such entries instead of trusting
// their stat data.
func TestSnapshotRecordsRacySameSizeEdit(t *testing.T) {
	f := newFixture(t, Options{})
	api := realPath(t, f.repos[0])
	a := filepath.Join(api, "a.txt")
	idx := filepath.Join(api, ".git", "index")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	// Index the file with mtime at, then give the index the same mtime: the
	// entry is racy (its mtime is not older than the index file's).
	if err := os.Chtimes(a, at, at); err != nil {
		t.Fatal(err)
	}
	gitRun(t, api, "add", "a.txt")
	if err := os.Chtimes(idx, at, at); err != nil {
		t.Fatal(err)
	}
	// Same size, same mtime, new content: only a content check finds it.
	writeFile(t, a, "two\n")
	if err := os.Chtimes(a, at, at); err != nil {
		t.Fatal(err)
	}
	cp := f.create(TriggerManual)
	if got := gitRun(t, api, "show", repoOf(t, cp, api).Tree+":a.txt"); got != "two" {
		t.Fatalf("snapshot recorded %q: the same-size edit was lost", got)
	}
}

// D73: the prompt's answer is kept by loomd; turning the switch on answers
// it, and nothing clears it (turning auto off again does not re-ask).
func TestAutoHintAnswerIsSticky(t *testing.T) {
	f := newFixture(t, Options{})
	on, off := true, false
	for _, step := range []struct {
		auto   *bool
		answer bool
		want   bool
	}{
		{nil, false, false},
		{&off, false, false},
		{&on, false, true},
		{&off, false, true},
	} {
		st, err := f.svc.UpdateSettings(step.auto, nil, step.answer)
		if err != nil || st.HintAnswered != step.want {
			t.Fatalf("after %+v: %+v %v", step, st, err)
		}
	}
	g := newFixture(t, Options{})
	if st, _ := g.svc.UpdateSettings(nil, nil, true); !st.HintAnswered || st.Auto {
		t.Fatalf("an explicit 「不用」: %+v", st)
	}
	if err := g.svc.loadSettings(); err != nil || !g.svc.Settings().HintAnswered {
		t.Fatalf("answer not persisted: %v", err)
	}
}
