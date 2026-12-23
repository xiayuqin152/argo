package worktreesetup

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func testEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("SHELL", "/bin/sh")
	if err := os.MkdirAll(filepath.Join(base, "home"), 0700); err != nil {
		t.Fatal(err)
	}
	return base
}

func testRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(repo, "tracked.txt"), "tracked")
	gitRun(t, repo, "add", "tracked.txt")
	gitRun(t, repo, "commit", "-qm", "base")
	return repo
}

func testWorktree(t *testing.T, repo, branch string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), strings.ReplaceAll(branch, "/", "-"))
	gitRun(t, repo, "worktree", "add", "-q", "-b", branch, dest)
	return dest
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCopyRulesUntrackedGlobSymlinksAndExistingTargets(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), ".env\n")
	writeFile(t, filepath.Join(repo, ".env"), "SECRET=1\n")
	writeFile(t, filepath.Join(repo, "config", "app.local.yaml"), "local: true\n")
	writeFile(t, filepath.Join(repo, "config", "app.yaml"), "shared: true\n")
	writeFile(t, filepath.Join(repo, "exists.txt"), "from-main\n")
	gitRun(t, repo, "add", "config/app.yaml")
	gitRun(t, repo, "commit", "-qm", "config")

	wt := testWorktree(t, repo, "feat/copy")
	// The destination exists in the fresh worktree and must not be overwritten.
	writeFile(t, filepath.Join(wt, "exists.txt"), "kept\n")

	if _, err := SaveConfig(repo, Config{Copy: []string{".env", "config/*.local.yaml", "tracked.txt", "missing.txt", "exists.txt"}}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err != nil {
		t.Fatalf("run: %v (log: %s)", err, st.LogTail)
	}
	if st.State != StateSucceeded {
		t.Fatalf("state: %s", st.State)
	}
	if got := readFile(t, filepath.Join(wt, ".env")); got != "SECRET=1\n" {
		t.Fatalf(".env: %q", got)
	}
	if got := readFile(t, filepath.Join(wt, "config", "app.local.yaml")); got != "local: true\n" {
		t.Fatalf("glob result: %q", got)
	}
	if got := readFile(t, filepath.Join(wt, "exists.txt")); got != "kept\n" {
		t.Fatalf("existing target overwritten: %q", got)
	}
	// tracked.txt exists from the checkout and stays its committed content.
	if got := readFile(t, filepath.Join(wt, "tracked.txt")); got != "tracked" {
		t.Fatalf("tracked file changed: %q", got)
	}
	// config/app.yaml is tracked, so the glob must not have copied it (it is
	// already in the checkout, unchanged).
	if st.LogTail == "" || !strings.Contains(st.LogTail, "tracked.txt：tracked") {
		t.Fatalf("log does not record skipped tracked file:\n%s", st.LogTail)
	}
	if !strings.Contains(st.LogTail, "exists.txt：exists") {
		t.Fatalf("log does not record existing target:\n%s", st.LogTail)
	}
}

func TestSymlinkEscapingPrimaryCheckoutIsRefused(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	outside := filepath.Join(t.TempDir(), "outside.env")
	writeFile(t, outside, "outside\n")
	if err := os.Symlink(outside, filepath.Join(repo, ".env")); err != nil {
		t.Fatal(err)
	}
	wt := testWorktree(t, repo, "feat/link")
	if _, err := SaveConfig(repo, Config{Copy: []string{".env"}}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
	if st.State != StateFailed {
		t.Fatalf("state: %s", st.State)
	}
	if _, err := os.Stat(filepath.Join(wt, ".env")); !os.IsNotExist(err) {
		t.Fatalf("outside content copied: %v", err)
	}
}

func TestInitTimeoutAndFailureAreExplicit(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)

	timeoutWT := testWorktree(t, repo, "feat/timeout")
	if _, err := SaveConfig(repo, Config{Init: "sleep 5", TimeoutSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	st, err := RunSync(repo, timeoutWT)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("timeout error: %v", err)
	}
	if st.State != StateFailed || !strings.Contains(st.Error, "超时") {
		t.Fatalf("timeout state: %+v", st)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("timeout did not kill the command: %s", elapsed)
	}

	failWT := testWorktree(t, repo, "feat/fail")
	if _, err := SaveConfig(repo, Config{Init: "echo before-failure; exit 7"}); err != nil {
		t.Fatal(err)
	}
	st, err = RunSync(repo, failWT)
	if err == nil || !strings.Contains(err.Error(), "退出码 7") {
		t.Fatalf("failure error: %v", err)
	}
	if st.State != StateFailed || st.ExitCode == nil || *st.ExitCode != 7 {
		t.Fatalf("failure status: %+v", st)
	}
	if !strings.Contains(st.LogTail, "before-failure") || !strings.Contains(st.LogTail, "exit 7") {
		t.Fatalf("log tail lacks command output:\n%s", st.LogTail)
	}
}

func TestPortSegmentAllocationSkipAndReclaim(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	base := freeBase(t)
	if err := SetPortBase(base); err != nil {
		t.Fatal(err)
	}
	// Occupy the first candidate so the allocator must skip its segment.
	l, err := net.Listen("tcp4", "0.0.0.0:"+itoa(base))
	if err != nil {
		t.Skipf("cannot occupy %d: %v", base, err)
	}
	defer l.Close()

	w1 := testWorktree(t, repo, "feat/a")
	w2 := testWorktree(t, repo, "feat/b")
	s1, err := Begin(repo, w1)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Begin(repo, w2)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Port != base+10 || s2.Port != base+20 {
		t.Fatalf("segments: %d %d, want %d %d", s1.Port, s2.Port, base+10, base+20)
	}
	if s1.PortRange != itoa(base+10)+"-"+itoa(base+19) {
		t.Fatalf("range: %s", s1.PortRange)
	}
	if err := os.MkdirAll(filepath.Join(w1, "config"), 0755); err != nil {
		t.Fatal(err)
	}
	env := ParseEnvEntries(EnvForDir(filepath.Join(w1, "config")))
	if env["ARGO_PORT"] != itoa(base+10) || env["ARGO_ROOT_PATH"] != realPath(t, repo) || env["ARGO_WORKTREE_PATH"] != realPath(t, w1) {
		t.Fatalf("env: %v", env)
	}
	// A directory outside an Argo worktree has no segment variables.
	if env := EnvForDir(repo); len(env) != 0 {
		t.Fatalf("main checkout got worktree env: %v", env)
	}
	// Release returns the segment; the next worktree reuses the lowest free one.
	if err := Release(w1); err != nil {
		t.Fatal(err)
	}
	w3 := testWorktree(t, repo, "feat/c")
	s3, err := Begin(repo, w3)
	if err != nil {
		t.Fatal(err)
	}
	if s3.Port != base+10 {
		t.Fatalf("released segment not reused: %d", s3.Port)
	}
}

// Test processes running in the same network namespace (two concurrent
// `go test ./...` in one sandbox) must not share the fixed 30000+ range: one
// test's listening segment would make the other's allocator skip ahead. Each
// process reserves a 100-port chunk with an flock held until it exits; the
// production segment allocator itself is unchanged and still works inside it.
const (
	wtsPortLow  = 30000
	wtsPortHigh = 60000
	wtsPortSpan = 100
)

var (
	wtsPortOnce sync.Once
	wtsPortLo   int
	wtsPortFile *os.File // keeps the chunk flock open for the process lifetime
	wtsPortErr  string
)

func reserveWtsPorts() {
	dir := filepath.Join(os.TempDir(), "loom-wtsetup-ports-"+strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(dir, 0700); err != nil {
		wtsPortErr = err.Error()
		return
	}
	for lo := wtsPortLow; lo+wtsPortSpan <= wtsPortHigh; lo += wtsPortSpan {
		f, err := os.OpenFile(filepath.Join(dir, "chunk-"+strconv.Itoa(lo)), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			wtsPortErr = err.Error()
			return
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			continue
		}
		wtsPortFile = f
		wtsPortLo = lo
		return
	}
	wtsPortErr = "没有可用的工作树端口段"
}

func freeBase(t *testing.T) int {
	t.Helper()
	wtsPortOnce.Do(reserveWtsPorts)
	if wtsPortErr != "" {
		t.Fatal(wtsPortErr)
	}
	for base := wtsPortLo; base+30 <= wtsPortLo+wtsPortSpan; base += 10 {
		if segmentFree(base) && segmentFree(base+10) && segmentFree(base+20) {
			return base
		}
	}
	t.Skip("no free port segments for the test")
	return 0
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestArchiveRunsBeforeRemovalAndFailureBlocksIt(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "feat/archive")
	if _, err := SaveConfig(repo, Config{Archive: "echo archived > archive.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Begin(repo, wt); err != nil {
		t.Fatal(err)
	}
	if err := BeforeRemove(wt); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if got := readFile(t, filepath.Join(wt, "archive.txt")); !strings.Contains(got, "archived") {
		t.Fatalf("archive did not run: %q", got)
	}

	bad := testWorktree(t, repo, "feat/archive-fail")
	if _, err := SaveConfig(repo, Config{Archive: "exit 4"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Begin(repo, bad); err != nil {
		t.Fatal(err)
	}
	err := BeforeRemove(bad)
	if err == nil || !strings.Contains(err.Error(), "退出码 4") || !strings.Contains(err.Error(), "未删除") {
		t.Fatalf("expected blocking archive error, got %v", err)
	}
	if !strings.Contains(err.Error(), "exit 4") || !strings.Contains(err.Error(), "日志尾部") {
		t.Fatalf("archive error lacks command or log tail: %v", err)
	}
	var ae *ArchiveError
	if !errors.As(err, &ae) || ae.Detail()["kind"] != "archive" || ae.Detail()["exitCode"] != 4 {
		t.Fatalf("archive detail: %#v", ae)
	}
	if _, statErr := os.Stat(bad); statErr != nil {
		t.Fatalf("worktree removed despite archive failure: %v", statErr)
	}
}

func TestBeginRunsAsynchronouslyAndSurvivesWait(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "feat/async")
	if _, err := SaveConfig(repo, Config{Init: "echo ready > ready.txt"}); err != nil {
		t.Fatal(err)
	}
	st, err := Begin(repo, wt)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StatePending && st.State != StateRunning {
		t.Fatalf("begin state: %s", st.State)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	final, err := Wait(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != StateSucceeded {
		t.Fatalf("final: %+v", final)
	}
	if got := readFile(t, filepath.Join(wt, "ready.txt")); !strings.Contains(got, "ready") {
		t.Fatalf("init did not run: %q", got)
	}
	if final.PortRange == "" {
		t.Fatalf("no port range: %+v", final)
	}
}

func TestSkipAllocatesSegmentWithoutRunningInit(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "feat/skip")
	if _, err := SaveConfig(repo, Config{Init: "echo should-not-run > ran.txt"}); err != nil {
		t.Fatal(err)
	}
	st, err := Skip(repo, wt)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != StateSucceeded || st.Port == 0 || st.Command != "（已跳过初始化）" {
		t.Fatalf("skip status: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(wt, "ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("init ran despite skip: %v", err)
	}
	if env := ParseEnvEntries(EnvForDir(wt)); env["ARGO_PORT"] == "" {
		t.Fatalf("skipped worktree has no port env: %v", env)
	}
}

func TestConcurrentAllocationNeverSharesASegment(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	var wts []string
	for i := 0; i < 10; i++ {
		wts = append(wts, testWorktree(t, repo, "feat/c"+itoa(i)))
	}
	ports := make([]int, len(wts))
	errs := make([]error, len(wts))
	var wg sync.WaitGroup
	for i := range wts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st, err := Begin(repo, wts[i])
			ports[i], errs[i] = st.Port, err
		}(i)
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, p := range ports {
		if errs[i] != nil {
			t.Fatalf("worktree %d: %v", i, errs[i])
		}
		if p == 0 {
			t.Fatalf("worktree %d got no segment", i)
		}
		if seen[p] {
			t.Fatalf("segment %d assigned twice: %v", p, ports)
		}
		seen[p] = true
	}
}

// The command process exits normally, then the runner writes the terminal
// state. A status query in that window must not call the run an orphan: the
// owner (this process, with an active run) is still responsible for it.
func TestStatusDuringPostCommandWindowIsNotOrphan(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "feat/window")
	if err := saveAllocation(realPath(t, wt), Allocation{Repo: realPath(t, repo), Port: 20000, State: StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveConfig(repo, Config{Init: "true"}); err != nil {
		t.Fatal(err)
	}
	path, err := StatePath()
	if err != nil {
		t.Fatal(err)
	}
	previous := readFile(t, path)
	old := afterInitCommand
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	afterInitCommand = func(string) { once.Do(func() { close(entered) }); <-release }
	t.Cleanup(func() { afterInitCommand = old })

	type result struct {
		st  Status
		err error
	}
	done := make(chan result, 1)
	go func() {
		st, err := RunSync(repo, wt)
		done <- result{st, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("initialisation command did not reach the post-exit window")
	}
	running := readFile(t, path)
	for _, snapshot := range []string{running, `{"version":1}`, previous} {
		writeFile(t, path, snapshot)
		st, _ := StatusForDir(wt)
		if st.State != StateRunning && st.State != StatePending {
			t.Errorf("status in post-command window: %+v", st)
		}
		if busy, err := Busy(wt); !busy || err != nil {
			t.Errorf("busy during setup: %v, %v", busy, err)
		}
		if _, err := Retry(wt); !errors.Is(err, ErrConflict) {
			t.Errorf("concurrent retry: %v", err)
		}
	}
	writeFile(t, path, running)
	close(release)
	select {
	case r := <-done:
		if r.err != nil || r.st.State != StateSucceeded {
			t.Fatalf("run result: %+v %v", r.st, r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish")
	}
	if st := statusOf(wt); st.State != StateSucceeded {
		t.Fatalf("final status: %+v", st)
	}
}

func TestOrphanedOwnerFailsAndRetryRecovers(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "feat/orphan")
	if _, err := SaveConfig(repo, Config{Init: "echo retried > retried.txt"}); err != nil {
		t.Fatal(err)
	}
	a := Allocation{Repo: realPath(t, repo), Port: 20000}
	// The owner process is gone (pid and start token cannot both match a
	// live process).
	a.State = StateRunning
	a.Started = time.Now().UTC().Add(-time.Minute)
	a.OwnerPID = 999999
	a.OwnerStart = "dead-owner"
	if err := saveAllocation(wt, a); err != nil {
		t.Fatal(err)
	}
	st := statusOf(wt)
	if st.State != StateFailed || !strings.Contains(st.Error, "Argo 已退出") {
		t.Fatalf("orphan not detected: %+v", st)
	}
	// A recycled pid must not look alive: use a live process with a start
	// token that does not match the recorded owner identity.
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	if procid.Start(child.Process.Pid) == "" {
		t.Fatal("no start token for child")
	}
	a.State = StateRunning
	a.Finished = nil
	a.Error = ""
	a.OwnerPID = child.Process.Pid
	a.OwnerStart = "reused-pid-other-start"
	if err := saveAllocation(wt, a); err != nil {
		t.Fatal(err)
	}
	if st := statusOf(wt); st.State != StateFailed {
		t.Fatalf("a recycled pid was treated as the owner: %+v", st)
	}
	// Put back the dead owner so Retry starts from an explicit orphan state.
	a.OwnerPID, a.OwnerStart = 999999, "dead-owner"
	if err := saveAllocation(wt, a); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	recovered, err := Retry(wt)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if recovered.State != StatePending && recovered.State != StateRunning {
		t.Fatalf("retry start: %+v", recovered)
	}
	final, err := Wait(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != StateSucceeded {
		t.Fatalf("retry final: %+v", final)
	}
	if _, err := os.Stat(filepath.Join(wt, "retried.txt")); err != nil {
		t.Fatalf("retry did not run: %v", err)
	}
}

// Status reads run for every terminal list and poll; they must not rewrite
// the state file unless they reconcile an orphan.
func TestStatusReadDoesNotRewriteState(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "feat/read-only-status")
	if _, err := SaveConfig(repo, Config{Init: "true"}); err != nil {
		t.Fatal(err)
	}
	if st, err := RunSync(repo, wt); err != nil || st.State != StateSucceeded {
		t.Fatalf("run: %+v %v", st, err)
	}
	path, err := stateFile()
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if st := statusOf(wt); st.State != StateSucceeded {
			t.Fatalf("status: %+v", st)
		}
	}
	if st := statusOf(filepath.Join(t.TempDir(), "not-allocated")); st.State != StateNone {
		t.Fatalf("unallocated status: %+v", st)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("a status read replaced the state file")
	}
}

// BG83-01: the new worktree checks out a branch whose content the user does
// not control. A committed symlink at any level of the destination path must
// stop the copy before anything is written through it.
func TestCopyRefusesSymlinkOnDestinationPath(t *testing.T) {
	testEnv(t)
	cases := []struct {
		name, copy, link, target string // link is committed in the branch; target "" = outside dir
		wantDetail               string
	}{
		{"dir link outside", "config/.env", "config", "", "未复制：目标是符号链接（config）"},
		{"nested dir link outside", "a/b/.env", "a/b", "", "未复制：目标是符号链接（a/b）"},
		{"dir link inside worktree", "config/.env", "config", "inside", "未复制：目标是符号链接（config）"},
		{"file link outside", "config/.env", "config/.env", "", "未复制：目标是符号链接（config/.env）"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepo(t)
			writeFile(t, filepath.Join(repo, ".gitignore"), ".env\n")
			gitRun(t, repo, "add", ".gitignore")
			gitRun(t, repo, "commit", "-qm", "ignore")
			writeFile(t, filepath.Join(repo, tc.copy), "SECRET=1\n")
			outside := t.TempDir()
			wt := testWorktree(t, repo, "feat/link")
			target := outside
			if tc.link == "config/.env" {
				target = filepath.Join(outside, ".env") // dangling: O_EXCL alone would not catch it as "exists"
			}
			if tc.target != "" {
				target = tc.target
				if err := os.MkdirAll(filepath.Join(wt, tc.target), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, tc.link)), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(wt, tc.link)); err != nil {
				t.Fatal(err)
			}
			gitRun(t, wt, "add", "-f", tc.link)
			gitRun(t, wt, "commit", "-qm", "link")

			res, err := copyWorktreeFiles(repo, wt, Config{Copy: []string{tc.copy}})
			if err == nil || len(res) != 1 || res[0].Action != "outside" || res[0].Detail != tc.wantDetail {
				t.Fatalf("want refusal %q, got %+v err=%v", tc.wantDetail, res, err)
			}
			for _, dir := range []string{outside, filepath.Join(wt, "inside")} {
				if ents, _ := os.ReadDir(dir); len(ents) != 0 {
					t.Fatalf("written through the link into %s: %v", dir, ents)
				}
			}
		})
	}
}

// The refusal reaches the user through the run log, and once the branch no
// longer carries the link a retry copies the file (nothing left behind by
// the failed attempt blocks it).
func TestDestinationSymlinkFailsRunAndRetryRecovers(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), ".env\n")
	gitRun(t, repo, "add", ".gitignore")
	gitRun(t, repo, "commit", "-qm", "ignore")
	writeFile(t, filepath.Join(repo, "config", ".env"), "SECRET=1\n")
	outside := t.TempDir()
	// macOS-/tmp style alias: the worktree is reached through a symlinked
	// parent, which is the caller's path and must keep working.
	alias := filepath.Join(t.TempDir(), "alias")
	realParent := t.TempDir()
	if err := os.Symlink(realParent, alias); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(alias, "wt")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat/retry", wt)
	if err := os.Symlink(outside, filepath.Join(wt, "config")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "config")
	gitRun(t, wt, "commit", "-qm", "link")
	if _, err := SaveConfig(repo, Config{Copy: []string{"config/.env"}}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err == nil || st.State != StateFailed || !strings.Contains(st.LogTail, "未复制：目标是符号链接") {
		t.Fatalf("want failed run with refusal in log, got %v %+v", err, st)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 0 {
		t.Fatalf("written outside: %v", ents)
	}
	gitRun(t, wt, "rm", "-q", "config")
	gitRun(t, wt, "commit", "-qm", "unlink")
	if _, err := Retry(wt); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	final, err := Wait(ctx, wt)
	if err != nil || final.State != StateSucceeded {
		t.Fatalf("retry: %v %+v", err, final)
	}
	if got := readFile(t, filepath.Join(wt, "config", ".env")); got != "SECRET=1\n" {
		t.Fatalf("retry copy: %q", got)
	}
}

// BG88-01: a state file that cannot be read says nothing about the worktree.
// It must not read as "not an Argo worktree" (which lets an Agent start
// beside a running initialisation), and Wait must not poll it forever.
func TestUnreadableStateIsUnknownNotNone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(path string) error
	}{
		{"truncated", func(p string) error { return os.WriteFile(p, []byte(`{"version":1,"allocations":{"/x":`), 0600) }},
		{"wrong shape", func(p string) error { return os.WriteFile(p, []byte(`{"version":1,"allocations":[1]}`), 0600) }},
		{"unreadable", func(p string) error { return os.Chmod(p, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			wt := testWorktree(t, repo, "feat/unknown")
			if _, err := SaveConfig(repo, Config{Init: "true"}); err != nil {
				t.Fatal(err)
			}
			if st, err := RunSync(repo, wt); err != nil || st.State != StateSucceeded {
				t.Fatalf("run: %+v %v", st, err)
			}
			path, _ := stateFile()
			if err := tc.corrupt(path); err != nil {
				t.Fatal(err)
			}
			st, ok := StatusForDir(wt)
			if !ok || st.State != StateUnknown || !strings.Contains(st.Error, "初始化状态未知") {
				t.Fatalf("status: ok=%v %+v", ok, st)
			}
			if st, ok := StatusForPath(wt); !ok || st.State != StateUnknown {
				t.Fatalf("status by path: ok=%v %+v", ok, st)
			}
			// BG132-01: the delete guard reads it as busy, with the reason.
			if busy, err := Busy(wt); !busy || err == nil || !strings.Contains(err.Error(), "初始化状态未知") {
				t.Fatalf("busy: %v %v", busy, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if st, err := Wait(ctx, wt); err == nil || errors.Is(err, context.DeadlineExceeded) || st.State != StateUnknown {
				t.Fatalf("wait: %+v %v", st, err)
			}
		})
	}
}

func TestReleaseAndStatusForPathOnDeletedSymlinkedWorktree(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	if _, err := SaveConfig(repo, Config{Init: "echo init", Archive: "echo archive"}); err != nil {
		t.Fatal(err)
	}
	realParent := t.TempDir()
	aliasParent := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Fatal(err)
	}
	wtAlias := filepath.Join(aliasParent, "wt-sym")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat/sym-release", wtAlias)

	st, err := RunSync(repo, wtAlias)
	if err != nil || st.State != StateSucceeded {
		t.Fatalf("RunSync: st=%+v err=%v", st, err)
	}
	if err := BeforeRemove(wtAlias); err != nil {
		t.Fatalf("BeforeRemove: %v", err)
	}
	initLog, err := logPath(st.Worktree, "init")
	if err != nil {
		t.Fatal(err)
	}
	archiveLog, err := logPath(st.Worktree, "archive")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(initLog); err != nil {
		t.Fatalf("expected init log at %s: %v", initLog, err)
	}
	if _, err := os.Stat(archiveLog); err != nil {
		t.Fatalf("expected archive log at %s: %v", archiveLog, err)
	}

	// Remove the worktree directory before calling StatusForPath and Release via the symlink path.
	gitRun(t, repo, "worktree", "remove", "--force", wtAlias)
	if _, err := os.Stat(wtAlias); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still exists: %v", err)
	}

	got, ok := StatusForPath(wtAlias)
	if !ok || got.Port != st.Port || got.State != StateSucceeded {
		t.Fatalf("StatusForPath on deleted symlinked worktree = (%+v, %v), want port=%d", got, ok, st.Port)
	}
	// A restored row is not permission to unlink any path stored as its log.
	other := filepath.Join(t.TempDir(), "other.log")
	writeFile(t, other, "keep")
	if err := saveAllocation(st.Worktree, Allocation{Repo: st.Repo, Port: st.Port, Log: other}); err != nil {
		t.Fatal(err)
	}
	if err := Release(wtAlias); err != nil {
		t.Fatalf("Release(%s): %v", wtAlias, err)
	}
	if readFile(t, other) != "keep" {
		t.Fatal("release removed a different log")
	}
	if _, ok := StatusForPath(wtAlias); ok {
		t.Fatal("allocation leaked after Release via symlinked path")
	}
	if allocs, err := ListAllocations(); err != nil || len(allocs) != 0 {
		t.Fatalf("allocations remaining after Release: %+v err=%v", allocs, err)
	}
	if _, err := os.Stat(initLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("init log leaked at %s: %v", initLog, err)
	}
	if _, err := os.Stat(archiveLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("archive log leaked at %s: %v", archiveLog, err)
	}
}

func TestAllocateLockedAvoidsOverlappingPortSegments(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt1 := testWorktree(t, repo, "feat/port1")
	wt2 := testWorktree(t, repo, "feat/port2")

	if err := SetPortBase(20000); err != nil {
		t.Fatal(err)
	}
	st1, err := RunSync(repo, wt1)
	if err != nil {
		t.Fatalf("RunSync wt1: %v", err)
	}
	if err := SetPortBase(st1.Port + 5); err != nil {
		t.Fatal(err)
	}
	st2, err := RunSync(repo, wt2)
	if err != nil {
		t.Fatalf("RunSync wt2: %v", err)
	}
	if st1.Port < st2.Port+SegmentSize && st2.Port < st1.Port+SegmentSize {
		t.Fatalf("overlapping port segments: wt1=%d..%d wt2=%d..%d",
			st1.Port, st1.Port+SegmentSize-1, st2.Port, st2.Port+SegmentSize-1)
	}
}

func saveAllocation(worktree string, a Allocation) error {
	return withLock(func(f *file) error {
		f.Allocations[worktree] = a
		return nil
	})
}

func TestSetupStaysWithOriginalCheckout(t *testing.T) {
	for _, change := range []string{"other repo", "same repo", "before completion"} {
		t.Run(change, func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			wt := testWorktree(t, repo, "same")
			c, err := Resolve(wt)
			if err != nil {
				t.Fatal(err)
			}
			// Upgrade a pre-existing allocation without probing host ports.
			if err := saveAllocation(c.Path, Allocation{Repo: c.Repo, Port: 20000, State: StateFailed}); err != nil {
				t.Fatal(err)
			}
			st, err := Retry(wt)
			if err != nil || st.State != StateSucceeded || st.Port != 20000 {
				t.Fatalf("retry: %+v, %v", st, err)
			}
			replace := func(string) {
				gitRun(t, repo, "worktree", "remove", wt)
				if change == "other repo" {
					repo = testRepo(t)
					gitRun(t, repo, "branch", "same")
				}
				gitRun(t, repo, "worktree", "add", "-q", wt, "same")
			}
			if change == "before completion" {
				if _, err := SaveConfig(repo, Config{Init: "true"}); err != nil {
					t.Fatal(err)
				}
				old := afterInitCommand
				afterInitCommand = replace
				t.Cleanup(func() { afterInitCommand = old })
				if st, err := RunSync(repo, wt); !errors.Is(err, ErrConflict) || st.State != StateUnknown {
					t.Fatalf("stale completion: %+v, %v", st, err)
				}
			} else {
				replace(wt)
			}
			current, err := Resolve(wt)
			if err != nil {
				t.Fatal(err)
			}
			var listing SummaryReader
			got, _ := StatusForDir(wt)
			if got.State != StateUnknown || got.Port != 0 || len(EnvForDir(wt)) != 0 || len(c.Env()) != 0 || listing.ForCheckout(current).State != StateUnknown {
				t.Errorf("inherited setup: %+v", got)
			}
			if busy, err := Busy(wt); !busy || err == nil {
				t.Errorf("removal allowed: busy=%v err=%v", busy, err)
			}
			if got, err := Wait(t.Context(), wt); err == nil || got.State != StateUnknown {
				t.Errorf("wait inherited success: %+v, %v", got, err)
			}
			if _, err := Retry(wt); !errors.Is(err, ErrConflict) {
				t.Errorf("retry on replacement: %v", err)
			}
			if err := Release(wt); !errors.Is(err, ErrConflict) {
				t.Errorf("late release on replacement: %v", err)
			}
		})
	}
}

func TestStatusRetryAndCancelPinAttempt(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	wt := testWorktree(t, repo, "pin-attempt")
	c, err := Resolve(wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveAllocation(c.Path, Allocation{Repo: c.Repo, CheckoutID: c.ID, Port: 20000, State: StateFailed, Started: time.Now().UTC().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	first := c.Status()
	if _, err := SaveConfig(repo, Config{Init: "sleep 30"}); err != nil {
		t.Fatal(err)
	}
	second, err := first.Retry()
	if err != nil {
		t.Fatalf("first retry: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = Cancel(ctx, wt)
	})
	if _, err := first.Retry(); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale Status.Retry accepted newer attempt: %v", err)
	}
	if _, err := first.Cancel(t.Context()); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale Status.Cancel cancelled newer attempt: %v", err)
	}
	if st := c.Status(); st.State != StatePending && st.State != StateRunning {
		t.Fatalf("stale cancel affected newer attempt: %+v", st)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stopped, err := second.Cancel(ctx)
	if err != nil || stopped.State != StateFailed {
		t.Fatalf("current Status.Cancel: %+v, %v", stopped, err)
	}
}

func TestCancelOnPrimaryCheckoutReturnsStateNone(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	want := realPath(t, repo)
	sub := filepath.Join(repo, "nested")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"root": repo, "subdir": sub} {
		st, err := Cancel(t.Context(), dir)
		if err != nil {
			t.Fatalf("Cancel(%s): unexpected error %v", name, err)
		}
		if st.State != StateNone || st.Worktree != want {
			t.Fatalf("Cancel(%s) = %+v, want StateNone with Worktree %q", name, st, want)
		}
	}
}

func TestPortAllocationSkipsLoopbackListeners(t *testing.T) {
	t.Run("ipv4 loopback", func(t *testing.T) {
		testEnv(t)
		repo := testRepo(t)
		base := freeBase(t)
		if err := SetPortBase(base); err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("tcp4", "127.0.0.1:"+itoa(base))
		if err != nil {
			t.Skipf("cannot occupy 127.0.0.1:%d: %v", base, err)
		}
		defer l.Close()

		if segmentFree(base) {
			t.Fatalf("segmentFree(%d) = true while 127.0.0.1:%d is listening", base, base)
		}
		wt := testWorktree(t, repo, "feat/loopback-v4")
		st, err := Begin(repo, wt)
		if err != nil {
			t.Fatal(err)
		}
		if st.Port != base+SegmentSize {
			t.Fatalf("Begin allocated %d, want %d", st.Port, base+SegmentSize)
		}
	})

	t.Run("ipv6 loopback", func(t *testing.T) {
		if !bindFree("tcp6", "[::1]:0") {
			t.Skip("IPv6 loopback [::1] unavailable")
		}
		testEnv(t)
		repo := testRepo(t)
		base := freeBase(t)
		if err := SetPortBase(base); err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("tcp6", "[::1]:"+itoa(base))
		if err != nil {
			t.Skipf("cannot occupy [::1]:%d: %v", base, err)
		}
		defer l.Close()

		if segmentFree(base) {
			t.Fatalf("segmentFree(%d) = true while [::1]:%d is listening", base, base)
		}
		wt := testWorktree(t, repo, "feat/loopback-v6")
		st, err := Begin(repo, wt)
		if err != nil {
			t.Fatal(err)
		}
		if st.Port != base+SegmentSize {
			t.Fatalf("Begin allocated %d, want %d", st.Port, base+SegmentSize)
		}
	})
}

func TestPortFreeProbesWildcardAndLoopback(t *testing.T) {
	// Simulate macOS/BSD SO_REUSEADDR where wildcard binds succeed while an
	// explicit loopback listener holds the port.
	cases := []struct {
		name string
		busy map[string]bool
		want bool
	}{
		{"all free", nil, true},
		{"wildcard ipv4 busy", map[string]bool{"tcp4/0.0.0.0:20000": true}, false},
		{"loopback ipv4 busy while wildcard succeeds", map[string]bool{"tcp4/127.0.0.1:20000": true}, false},
		{"wildcard ipv6 busy", map[string]bool{"tcp6/[::]:20000": true}, false},
		{"loopback ipv6 busy while wildcard succeeds", map[string]bool{"tcp6/[::1]:20000": true}, false},
		{"ipv6 disabled", map[string]bool{"tcp6/[::]:20000": true, "tcp6/[::]:0": true}, true},
		{"ipv6 loopback unavailable", map[string]bool{"tcp6/[::1]:20000": true, "tcp6/[::1]:0": true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := portFreeWith(20000, func(network, addr string) bool {
				return !tc.busy[network+"/"+addr]
			})
			if got != tc.want {
				t.Fatalf("portFreeWith(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestCopyRulesExcludeDotGitMetadata(t *testing.T) {
	assertGitFileUnchanged := func(t *testing.T, wt, want string) {
		t.Helper()
		info, err := os.Lstat(filepath.Join(wt, ".git"))
		if err != nil {
			t.Fatalf("lstat worktree .git: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("worktree .git mode = %v, want regular file", info.Mode())
		}
		if got := readFile(t, filepath.Join(wt, ".git")); got != want {
			t.Fatalf("worktree .git modified:\ngot:  %q\nwant: %q", got, want)
		}
	}

	for _, pattern := range []string{".*", "*"} {
		t.Run("root-glob-"+pattern, func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			writeFile(t, filepath.Join(repo, ".env"), "SECRET=1\n")
			writeFile(t, filepath.Join(repo, ".npmrc"), "registry=https://example.invalid/\n")
			wt := testWorktree(t, repo, "feat/root-glob")
			origGit := readFile(t, filepath.Join(wt, ".git"))

			if _, err := SaveConfig(repo, Config{Copy: []string{pattern}, Init: "echo ok > init.txt"}); err != nil {
				t.Fatal(err)
			}
			st, err := RunSync(repo, wt)
			if err != nil || st.State != StateSucceeded {
				t.Fatalf("RunSync(%q): err=%v state=%s log=%s", pattern, err, st.State, st.LogTail)
			}
			if got := readFile(t, filepath.Join(wt, ".env")); got != "SECRET=1\n" {
				t.Fatalf(".env = %q", got)
			}
			if got := readFile(t, filepath.Join(wt, ".npmrc")); got != "registry=https://example.invalid/\n" {
				t.Fatalf(".npmrc = %q", got)
			}
			if got := strings.TrimSpace(readFile(t, filepath.Join(wt, "init.txt"))); got != "ok" {
				t.Fatalf("init.txt = %q", got)
			}
			assertGitFileUnchanged(t, wt, origGit)
		})
	}

	for _, pattern := range []string{"**/config", "**/*", "**"} {
		t.Run("recursive-glob-"+pattern, func(t *testing.T) {
			testEnv(t)
			repo := testRepo(t)
			writeFile(t, filepath.Join(repo, "services", "app", "config"), "mode=dev\n")
			wt := testWorktree(t, repo, "feat/recursive")
			origGit := readFile(t, filepath.Join(wt, ".git"))

			if _, err := SaveConfig(repo, Config{Copy: []string{pattern}, Init: "echo ok > init.txt"}); err != nil {
				t.Fatal(err)
			}
			st, err := RunSync(repo, wt)
			if err != nil || st.State != StateSucceeded {
				t.Fatalf("RunSync(%q): err=%v state=%s log=%s", pattern, err, st.State, st.LogTail)
			}
			if got := readFile(t, filepath.Join(wt, "services", "app", "config")); got != "mode=dev\n" {
				t.Fatalf("services/app/config = %q", got)
			}
			if got := strings.TrimSpace(readFile(t, filepath.Join(wt, "init.txt"))); got != "ok" {
				t.Fatalf("init.txt = %q", got)
			}
			assertGitFileUnchanged(t, wt, origGit)
		})
	}

	t.Run("dotgit-prefix-keeps-other-dotgit-files", func(t *testing.T) {
		testEnv(t)
		repo := testRepo(t)
		writeFile(t, filepath.Join(repo, ".gitconfig.local"), "[user]\nname = local\n")
		wt := testWorktree(t, repo, "feat/git-prefix")
		origGit := readFile(t, filepath.Join(wt, ".git"))

		if _, err := SaveConfig(repo, Config{Copy: []string{".git*"}}); err != nil {
			t.Fatal(err)
		}
		st, err := RunSync(repo, wt)
		if err != nil || st.State != StateSucceeded {
			t.Fatalf("RunSync(.git*): err=%v state=%s log=%s", err, st.State, st.LogTail)
		}
		if got := readFile(t, filepath.Join(wt, ".gitconfig.local")); got != "[user]\nname = local\n" {
			t.Fatalf(".gitconfig.local = %q", got)
		}
		assertGitFileUnchanged(t, wt, origGit)
	})

	t.Run("directory-walk-skips-nested-dotgit-dir-and-file", func(t *testing.T) {
		testEnv(t)
		repo := testRepo(t)
		writeFile(t, filepath.Join(repo, "vendor", "lib.txt"), "lib\n")
		writeFile(t, filepath.Join(repo, "vendor", "nested-repo", ".git", "HEAD"), "ref: refs/heads/main\n")
		writeFile(t, filepath.Join(repo, "vendor", "nested-repo", "code.go"), "package nested\n")
		writeFile(t, filepath.Join(repo, "vendor", "submod", ".git"), "gitdir: ../.git/modules/submod\n")
		writeFile(t, filepath.Join(repo, "vendor", "submod", "sub.txt"), "sub\n")
		wt := testWorktree(t, repo, "feat/vendor")

		if _, err := SaveConfig(repo, Config{Copy: []string{"vendor"}}); err != nil {
			t.Fatal(err)
		}
		st, err := RunSync(repo, wt)
		if err != nil || st.State != StateSucceeded {
			t.Fatalf("RunSync(vendor): err=%v state=%s log=%s", err, st.State, st.LogTail)
		}
		if got := readFile(t, filepath.Join(wt, "vendor", "lib.txt")); got != "lib\n" {
			t.Fatalf("vendor/lib.txt = %q", got)
		}
		if got := readFile(t, filepath.Join(wt, "vendor", "nested-repo", "code.go")); got != "package nested\n" {
			t.Fatalf("vendor/nested-repo/code.go = %q", got)
		}
		if got := readFile(t, filepath.Join(wt, "vendor", "submod", "sub.txt")); got != "sub\n" {
			t.Fatalf("vendor/submod/sub.txt = %q", got)
		}
		if _, err := os.Lstat(filepath.Join(wt, "vendor", "nested-repo", ".git")); !os.IsNotExist(err) {
			t.Fatalf("nested .git dir was copied: err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(wt, "vendor", "submod", ".git")); !os.IsNotExist(err) {
			t.Fatalf("nested .git file was copied: err=%v", err)
		}
	})

	t.Run("explicit-dotgit-and-symlink-into-dotgit-fail", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			pattern string
			setup   func(t *testing.T, repo string)
		}{
			{name: "explicit-dotgit", pattern: ".git"},
			{name: "explicit-dotgit-config", pattern: ".git/config"},
			{
				name:    "symlink-into-dotgit",
				pattern: "git-config-link",
				setup: func(t *testing.T, repo string) {
					t.Helper()
					if err := os.Symlink(filepath.Join(repo, ".git", "config"), filepath.Join(repo, "git-config-link")); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				testEnv(t)
				repo := testRepo(t)
				if tc.setup != nil {
					tc.setup(t, repo)
				}
				wt := testWorktree(t, repo, "feat/refuse")
				origGit := readFile(t, filepath.Join(wt, ".git"))

				if _, err := SaveConfig(repo, Config{Copy: []string{tc.pattern}}); err != nil {
					t.Fatal(err)
				}
				st, err := RunSync(repo, wt)
				if err == nil || !strings.Contains(err.Error(), ".git") {
					t.Fatalf("expected .git refusal for %q, got err=%v state=%s", tc.pattern, err, st.State)
				}
				if st.State != StateFailed {
					t.Fatalf("state = %s, want %s", st.State, StateFailed)
				}
				assertGitFileUnchanged(t, wt, origGit)
			})
		}
	})

	t.Run("repo-under-dotgit-ancestor-still-copies", func(t *testing.T) {
		testEnv(t)
		repo := filepath.Join(t.TempDir(), ".git", "repo")
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "init", "-q", "-b", "main")
		writeFile(t, filepath.Join(repo, "tracked.txt"), "tracked")
		gitRun(t, repo, "add", "tracked.txt")
		gitRun(t, repo, "commit", "-qm", "base")
		writeFile(t, filepath.Join(repo, ".env"), "ANCESTOR=1\n")
		wt := testWorktree(t, repo, "feat/ancestor")

		if _, err := SaveConfig(repo, Config{Copy: []string{".env"}}); err != nil {
			t.Fatal(err)
		}
		st, err := RunSync(repo, wt)
		if err != nil || st.State != StateSucceeded {
			t.Fatalf("RunSync under .git ancestor: err=%v state=%s log=%s", err, st.State, st.LogTail)
		}
		if got := readFile(t, filepath.Join(wt, ".env")); got != "ANCESTOR=1\n" {
			t.Fatalf(".env = %q", got)
		}
	})
}
