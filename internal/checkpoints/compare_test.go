package checkpoints

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCompareSnapshotsRefsAndStaging(t *testing.T) {
	f := newFixture(t, Options{})
	api, web := f.repos[0], f.repos[1]
	writeFile(t, filepath.Join(api, "a.txt"), "stage-A\n")
	gitRun(t, api, "add", "a.txt")
	writeFile(t, filepath.Join(api, "a.txt"), "work-A\n")
	a, err := f.svc.CreateFor(f.ws.ID, TriggerAuto, "good", "", Origin{Run: "agent-A", AgentInfo: AgentInfo{Turn: 2, Prompt: "first turn"}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(api, "a.txt"), "stage-B\n")
	writeFile(t, filepath.Join(api, "new.txt"), "new in B\n")
	if err := os.Remove(filepath.Join(api, "sub/b.txt")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, api, "add", "-A")
	writeFile(t, filepath.Join(api, "a.txt"), "work-B\n")
	writeFile(t, filepath.Join(web, "w.txt"), "web-B\n")
	b, err := f.svc.CreateFor(f.ws.ID, TriggerAuto, "bad", "", Origin{Run: "agent-B", AgentInfo: AgentInfo{Turn: 7, Prompt: "regression turn"}})
	if err != nil {
		t.Fatal(err)
	}
	// Later live edits, staging, commits and locks are irrelevant to A→B.
	writeFile(t, filepath.Join(api, "a.txt"), "LIVE-NOT-A-SNAPSHOT\n")
	gitRun(t, api, "add", "a.txt")
	gitRun(t, api, "commit", "-qm", "live commit after B")
	writeFile(t, filepath.Join(api, "untracked-live.txt"), "live only\n")
	writeFile(t, filepath.Join(api, ".git/index.lock"), "user lock")
	type state struct{ head, branch, status, index, refs, objects string }
	readState := func(repo string) state {
		return state{head(t, repo), branch(t, repo), status(t, repo), indexHash(t, repo), checkpointRefs(t, repo), gitRun(t, repo, "count-objects", "-v")}
	}
	before := [2]state{readState(api), readState(web)}
	cmp, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.Checkpoint.ID, b.Checkpoint.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.Base.Run != "agent-A" || cmp.Base.Turn != 2 || cmp.Head.Run != "agent-B" || cmp.Head.Turn != 7 {
		t.Fatalf("both endpoint turns must survive: %+v / %+v", cmp.Base, cmp.Head)
	}
	if len(cmp.Repos) != 2 || cmp.Truncated {
		t.Fatalf("two-repo comparison: %+v", cmp)
	}
	var apiCmp, webCmp SnapshotRepoCompare
	for _, r := range cmp.Repos {
		if r.Path == realPath(t, api) {
			apiCmp = r
		} else {
			webCmp = r
		}
	}
	for _, d := range []*SnapshotDiff{apiCmp.Worktree, apiCmp.Staged, webCmp.Worktree, webCmp.Staged} {
		if d == nil || d.Spec.Kind != "refs" || d.Spec.Mode != "direct" || d.Spec.Base == d.Spec.Head {
			t.Fatalf("every scope needs two exact refs: %+v", d)
		}
	}
	for _, want := range []string{"-work-A", "+work-B", "new file mode", "deleted file mode", "new in B", "-bee"} {
		if !strings.Contains(apiCmp.Worktree.Text, want) {
			t.Errorf("worktree missing %q: %s", want, apiCmp.Worktree.Text)
		}
	}
	for _, want := range []string{"-stage-A", "+stage-B", "new file mode", "deleted file mode"} {
		if !strings.Contains(apiCmp.Staged.Text, want) {
			t.Errorf("index missing %q: %s", want, apiCmp.Staged.Text)
		}
	}
	if !strings.Contains(webCmp.Worktree.Text, "+web-B") || strings.Contains(apiCmp.Worktree.Text+apiCmp.Staged.Text, "LIVE-NOT") {
		t.Fatal("comparison must use the two snapshots in every repository")
	}
	if got := gitRun(t, api, "show", apiCmp.Staged.Spec.Head+":a.txt"); got != "stage-B" {
		t.Fatalf("staged review must show staged content, got %q", got)
	}
	if after := [2]state{readState(api), readState(web)}; before != after {
		t.Fatalf("comparison wrote repository state:\nbefore %+v\nafter %+v", before, after)
	}
	reverse, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, b.Checkpoint.ID, a.Checkpoint.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reverse.Repos[0].Worktree.Text, "-work-B") || !strings.Contains(reverse.Repos[0].Worktree.Text, "+work-A") {
		t.Fatalf("A/B can be chosen in either order: %+v", reverse)
	}
}

func TestCompareSnapshotsMissingAndHTTP(t *testing.T) {
	f := newFixture(t, Options{})
	a := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "B\n")
	b := f.create(TriggerManual)
	mux := http.NewServeMux()
	f.svc.Register(mux)
	request := func(base, target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"target": target})
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/checkpoints/"+base+"/compare?ws="+f.ws.ID, strings.NewReader(string(body))))
		return w
	}
	if w := request(a.ID, b.ID); w.Code != 200 || !strings.Contains(w.Body.String(), `"staged"`) {
		t.Fatalf("pair HTTP: %d %s", w.Code, w.Body.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.svc.CompareSnapshots(ctx, f.ws.ID, a.ID, b.ID); !errors.Is(err, context.Canceled) || errors.Is(err, ErrNotFound) {
		t.Fatalf("a canceled Git read must retain its cause, not claim cleanup: %v", err)
	}
	refs := checkpointRefs(t, f.repos[0])
	if w := request(a.ID, ""); w.Code != 404 || checkpointRefs(t, f.repos[0]) != refs {
		t.Fatalf("an empty target must never snapshot the live worktree: %d %s", w.Code, w.Body.String())
	}
	for _, ids := range [][2]string{{"cleaned", b.ID}, {a.ID, "cleaned"}} {
		w := request(ids[0], ids[1])
		if w.Code != 404 || !strings.Contains(w.Body.String(), "清理") {
			t.Fatalf("missing snapshot must be explicit: %d %s", w.Code, w.Body.String())
		}
	}
	// A missing ref is an error even when another ref still retains its commit.
	gitRun(t, f.repos[0], "update-ref", "-d", repoRef(f.ws.ID, a.ID, repoOf(t, a, realPath(t, f.repos[0]))))
	if w := request(a.ID, b.ID); w.Code != 404 || !strings.Contains(w.Body.String(), "引用已被清理") {
		t.Fatalf("missing ref must be explicit: %d %s", w.Code, w.Body.String())
	}
	if _, err := f.svc.CompareSnapshots(context.Background(), "no-workspace", a.ID, b.ID); err == nil {
		t.Fatal("unknown workspace accepted")
	}
	// Real retention cleanup must also invalidate the selected endpoint.
	if _, err := f.svc.Prune(f.ws.ID, 0, []string{a.ID, b.ID}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.ID, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cleaned metadata: %v", err)
	}
}

func TestCompareSnapshotsBoundsAndMissingRepo(t *testing.T) {
	f := newFixture(t, Options{})
	a := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), strings.Repeat("a large change\n", 1200))
	writeFile(t, filepath.Join(f.repos[1], "w.txt"), "web B\n")
	b := f.create(TriggerManual)
	cmp, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.ID, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	lines, size := 0, 0
	for _, r := range cmp.Repos {
		for _, d := range []*SnapshotDiff{r.Worktree, r.Staged} {
			lines += strings.Count(d.Text, "\n")
			size += len(d.Text)
		}
	}
	if !cmp.Truncated || !cmp.Repos[0].Worktree.Truncated || !cmp.Repos[1].Worktree.Truncated || lines > MaxCompareLines || size > MaxCompareBytes {
		t.Fatalf("global preview budget: lines=%d bytes=%d %+v", lines, size, cmp)
	}
	// Byte-bound an enormous single line, including fragmented Write calls.
	budget := compareBudget{lines: MaxCompareLines, bytes: MaxCompareBytes}
	w := compareWriter{budget: &budget}
	for i := 0; i < 100; i++ {
		_, _ = w.Write([]byte(strings.Repeat("x", 10000)))
	}
	if w.buf.Len() != MaxCompareBytes || !w.cut {
		t.Fatalf("single-line limit: %d %v", w.buf.Len(), w.cut)
	}
	// A repo absent at one endpoint is not a fabricated all-added/deleted diff.
	st, err := f.svc.readState(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.Checkpoints[0].Repos = st.Checkpoints[0].Repos[:1]
	if err := f.svc.writeState(f.ws.ID, st); err != nil {
		t.Fatal(err)
	}
	cmp, err = f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.ID, b.ID)
	if err != nil || len(cmp.Repos) != 2 || !strings.Contains(cmp.Repos[1].Reason, "B 未收录") || cmp.Repos[1].Worktree != nil {
		t.Fatalf("missing repository: %+v %v", cmp, err)
	}
}

func TestCompareSnapshotsUnbornIndex(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	gitRun(t, repo, "checkout", "--orphan", "unborn")
	gitRun(t, repo, "rm", "--cached", "-r", ".")
	writeFile(t, filepath.Join(repo, "a.txt"), "index before first commit\n")
	gitRun(t, repo, "add", "a.txt")
	a := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "a.txt"), "new unborn index\n")
	gitRun(t, repo, "add", "a.txt")
	b := f.create(TriggerManual)
	cmp, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.ID, b.ID)
	if err != nil || !strings.Contains(cmp.Repos[0].Staged.Text, "+new unborn index") {
		t.Fatalf("the index of an unborn snapshot is its first parent: %+v %v", cmp, err)
	}
}

func TestCompareSnapshotsDistinctWorktreesAndUnknownIndex(t *testing.T) {
	f := newFixture(t, Options{})
	ws, _, trees := worktreeFixture(t, f, "one", "two")
	a, err := f.svc.Create(ws.ID, TriggerManual, "A", "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(trees[0], "m.txt"), "first worktree B\n")
	writeFile(t, filepath.Join(trees[1], "m.txt"), "second worktree B\n")
	b, err := f.svc.Create(ws.ID, TriggerManual, "B", "")
	if err != nil {
		t.Fatal(err)
	}
	cmp, err := f.svc.CompareSnapshots(context.Background(), ws.ID, a.Checkpoint.ID, b.Checkpoint.ID)
	if err != nil || len(cmp.Repos) != 2 {
		t.Fatalf("worktrees must not collapse by commonDir: %+v %v", cmp, err)
	}
	for _, r := range cmp.Repos {
		want := "+first worktree B"
		if r.Path == realPath(t, trees[1]) {
			want = "+second worktree B"
		}
		if !strings.Contains(r.Worktree.Text, want) {
			t.Fatalf("wrong worktree: %+v", r)
		}
	}
	st, err := f.svc.readState(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.Checkpoints[0].Repos[0].Index = ""
	if err := f.svc.writeState(ws.ID, st); err != nil {
		t.Fatal(err)
	}
	cmp, err = f.svc.CompareSnapshots(context.Background(), ws.ID, a.Checkpoint.ID, b.Checkpoint.ID)
	if err != nil || cmp.Repos[0].Staged != nil || !strings.Contains(cmp.Repos[0].StagedReason, "没有记录暂存区") {
		t.Fatalf("unknown index must be explicit: %+v %v", cmp, err)
	}
}

func TestCompareSnapshotsReleasesOpMuAndAbortsGitOnBudgetCut(t *testing.T) {
	f := newFixture(t, Options{})
	a := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "changed\n")
	b := f.create(TriggerManual)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	binDir := t.TempDir()
	entered := filepath.Join(binDir, "entered")
	release := filepath.Join(binDir, "release")
	wrapper := filepath.Join(binDir, "git")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"diff\" ]; then\n" +
		"    : > \"" + entered + "\"\n" +
		"    while [ ! -f \"" + release + "\" ]; do sleep 0.01; done\n" +
		"    break\n" +
		"  fi\n" +
		"done\n" +
		"exec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	done := make(chan error, 1)
	go func() {
		_, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.ID, b.ID)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("git diff did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Acquire opMu while git diff is running: must succeed without blocking.
	lockCh := make(chan struct{})
	go func() {
		unlock := f.svc.lock(f.ws.ID)
		unlock()
		close(lockCh)
	}()
	select {
	case <-lockCh:
	case <-time.After(2 * time.Second):
		_ = os.WriteFile(release, []byte("go"), 0600)
		t.Fatal("CompareSnapshots held opMu across git diff")
	}
	if err := os.WriteFile(release, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("CompareSnapshots after releasing diff: %v", err)
	}

	// compareWriter triggers onCut immediately on overflow, and snapshotDiff
	// aborts a streaming git diff child instead of waiting for it to finish.
	cutCalls := 0
	bgt := compareBudget{lines: 2, bytes: 100}
	cw := compareWriter{budget: &bgt, onCut: func() { cutCalls++ }}
	_, _ = cw.Write([]byte("line1\nline2\nline3\n"))
	if !cw.cut || cutCalls != 1 {
		t.Fatalf("compareWriter onCut: cut=%v calls=%d, want true/1", cw.cut, cutCalls)
	}

	streamDir := t.TempDir()
	quietLog := filepath.Join(streamDir, "quiet.log")
	streamWrapper := filepath.Join(streamDir, "git")
	streamScript := "#!/bin/sh\n" +
		"is_diff=0\n" +
		"is_quiet=0\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$arg\" = \"diff\" ]; then is_diff=1; fi\n" +
		"  if [ \"$arg\" = \"--quiet\" ]; then is_quiet=1; fi\n" +
		"done\n" +
		"if [ \"$is_diff\" = \"1\" ] && [ \"$is_quiet\" = \"1\" ]; then\n" +
		"  echo quiet >> \"" + quietLog + "\"\n" +
		"  exec \"" + realGit + "\" \"$@\"\n" +
		"fi\n" +
		"if [ \"$is_diff\" = \"1\" ]; then\n" +
		"  i=0\n" +
		"  while [ $i -lt 500 ]; do\n" +
		"    printf '+overflow line %d\\n' \"$i\"\n" +
		"    i=$((i+1))\n" +
		"  done\n" +
		"  exec sleep 30\n" +
		"fi\n" +
		"exec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(streamWrapper, []byte(streamScript), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", streamDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	cmp, err := f.svc.CompareSnapshots(context.Background(), f.ws.ID, a.ID, b.ID)
	if err != nil {
		t.Fatalf("CompareSnapshots with streaming overflow: %v", err)
	}
	if !cmp.Truncated || !cmp.Repos[0].Worktree.Truncated {
		t.Fatalf("expected clean truncation on aborted child: %+v", cmp)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("CompareSnapshots waited %v instead of aborting git diff on cut", elapsed)
	}
	qlog, err := os.ReadFile(quietLog)
	if err != nil || strings.Count(string(qlog), "quiet") < 3 {
		t.Fatalf("expected exhausted budget diffs to use --quiet, log=%q err=%v", string(qlog), err)
	}
}
