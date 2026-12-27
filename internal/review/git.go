// Package review is the dev-machine side of Loom's native review
// (docs/api.md v1.9, v1.11, v1.12): what to compare, diff statistics split
// into production and test code, git grep in a compared version, local
// discussion threads (notes) that can be sent to an Agent, and MR access
// through an optional code-host backend (MRBackend). Every git command is read-only (GIT_OPTIONAL_LOCKS=0,
// no checkout, no index writes); the exceptions are an explicitly requested
// MR fetch, which only updates remote-tracking refs, and the review's
// working-tree snapshots (since.go: 已看 content, review points, an Agent's
// start), which write git objects only — no ref, index or work-tree change.
package review

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/gitx"
)

// refPattern is the v1.1 ref rule (docs/api.md「接口增补」/api/git/show).
var refPattern = regexp.MustCompile(`^[A-Za-z0-9._/@^~-]{1,100}$`)

// ValidRef reports whether ref may be passed to git: v1.1 characters and
// length, never starting with "-" (so it can not become an option).
func ValidRef(ref string) bool {
	return refPattern.MatchString(ref) && !strings.HasPrefix(ref, "-")
}

func checkRef(ref string) error {
	if !ValidRef(ref) {
		return invalid("引用 %q 不合法（只允许字母、数字和 ._/@^~-，不以 - 开头，最长 100）", ref)
	}
	return nil
}

// hash-object without -w uses the repository's object format (SHA-1 or SHA-256).
func emptyTreeOID(ctx context.Context, repo string) (string, error) {
	return gitLine(ctx, repo, "hash-object", "-t", "tree", "--stdin")
}

// A shallow boundary can also hide the parent from git log. In the raw
// commit only a root has an author line immediately after the tree line.
func isRootCommit(ctx context.Context, repo, sha string) bool {
	header, err := gitLimited(ctx, repo, 128, "cat-file", "commit", sha)
	_, rest, _ := bytes.Cut(header, []byte{'\n'})
	return err == nil && bytes.HasPrefix(rest, []byte("author "))
}

// literalPaths makes every pathspec a literal path: Agent-changed file names
// such as "app/[id]/page.tsx" or "a*.txt" contain glob characters, and a
// leading ":" would otherwise be parsed as pathspec magic.
const literalPaths = "--literal-pathspecs"

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitx.Run(ctx, dir, nil, append([]string{literalPaths}, args...)...)
}

// Test hooks for verifying that review git process-group signals are never
// sent concurrently with or after cmd.Wait reaps the leader PID.
var (
	killReviewGitProcessGroup = func(pid int, sig syscall.Signal) error {
		return syscall.Kill(-pid, sig)
	}
	waitReviewGitCmd = func(cmd *exec.Cmd) error {
		return cmd.Wait()
	}
)

type reviewGitGroup struct {
	mu          sync.Mutex
	pid         int
	reaped      bool
	killedByCtx bool
}

func (g *reviewGitGroup) kill(fromCtx bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	if fromCtx {
		g.killedByCtx = true
	}
	_ = killReviewGitProcessGroup(g.pid, syscall.SIGKILL)
}

func (g *reviewGitGroup) killIfAlive(p *os.Process, fromCtx bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaped || g.pid <= 0 {
		return
	}
	if p != nil && errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return
	}
	if fromCtx {
		g.killedByCtx = true
	}
	_ = killReviewGitProcessGroup(g.pid, syscall.SIGKILL)
}

func (g *reviewGitGroup) finishAndRelease(killRemaining bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.reaped {
		if killRemaining && g.pid > 0 {
			_ = killReviewGitProcessGroup(g.pid, syscall.SIGKILL)
		}
		g.reaped = true
	}
	return g.killedByCtx
}

// Both bounded readers can stop Git mid-command. Even with optional locks
// off, an auto-refresh interrupted on the way out can leave index.lock.
func readGitCmd(dir string, env, args []string) *exec.Cmd {
	flags := gitx.WithoutHooks("--no-optional-locks", "-c", "diff.autoRefreshIndex=false")
	cmd := exec.Command("git", append(flags, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"), env...)
	// A clean filter can outlive Git and keep the patch's pipes open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	return cmd
}

func startReadGitWatch(cmdCtx context.Context, cmd *exec.Cmd) (*reviewGitGroup, chan struct{}, <-chan struct{}) {
	group := &reviewGitGroup{pid: cmd.Process.Pid}
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-cmdCtx.Done():
			if hasWaitReviewChildExitNoReap {
				group.kill(true)
			} else {
				group.killIfAlive(cmd.Process, true)
			}
		case <-stopWatch:
		}
	}()
	return group, stopWatch, watchDone
}

func finishReadGitCmd(cmdCtx context.Context, cmd *exec.Cmd, stdout io.ReadCloser, group *reviewGitGroup, stopEarly bool, stopWatch chan struct{}, watchDone <-chan struct{}) error {
	if stopEarly {
		_ = stdout.Close()
		if hasWaitReviewChildExitNoReap {
			group.kill(false)
		} else {
			group.killIfAlive(cmd.Process, false)
		}
	}
	if hasWaitReviewChildExitNoReap {
		waitNoReapErr := waitReviewChildExitNoReap(group.pid)
		close(stopWatch)
		// While the git leader PID is still an unreaped zombie pinning PGID
		// pid, kill any surviving filter children and disable further signals
		// before cmd.Wait reaps pid.
		killedByCtx := group.finishAndRelease(waitNoReapErr == nil)
		<-watchDone
		err := waitReviewGitCmd(cmd)
		if !stopEarly && killedByCtx && err == nil && cmdCtx.Err() != nil {
			return cmdCtx.Err()
		}
		return err
	}
	done := make(chan error, 1)
	go func() {
		werr := waitReviewGitCmd(cmd)
		group.finishAndRelease(false)
		done <- werr
	}()
	err := <-done
	close(stopWatch)
	<-watchDone
	killedByCtx := group.finishAndRelease(false)
	if !stopEarly && killedByCtx && err == nil && cmdCtx.Err() != nil {
		return cmdCtx.Err()
	}
	return err
}

// gitLimited runs a read-only git command and reads at most maxBytes+1 bytes of
// stdout, cancelling git immediately if the output exceeds maxBytes so huge
// blobs never allocate hundreds of megabytes in memory before checking size.
func gitLimited(ctx context.Context, dir string, maxBytes int64, args ...string) ([]byte, error) {
	return gitLimitedEnv(ctx, dir, nil, maxBytes, append([]string{literalPaths}, args...)...)
}

// gitLimitedEnv accepts a private index and explicit pathspecs.
func gitLimitedEnv(ctx context.Context, dir string, env []string, maxBytes int64, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cmdCtx.Err(); err != nil {
		return nil, err
	}
	cmd := readGitCmd(dir, env, args)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	group, stopWatch, watchDone := startReadGitWatch(cmdCtx, cmd)
	b, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes+1))
	exceeded := int64(len(b)) > maxBytes
	waitErr := finishReadGitCmd(cmdCtx, cmd, stdout, group, exceeded, stopWatch, watchDone)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if exceeded {
		return b, nil
	}
	if cmdCtx.Err() != nil {
		return nil, cmdCtx.Err()
	}
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, &gitx.Error{Dir: dir, Args: args, Err: waitErr, Stderr: strings.TrimSpace(stderr.String())}
	}
	return b, nil
}

// gitLine runs git and returns its trimmed output.
func gitLine(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := git(ctx, dir, args...)
	return strings.TrimSpace(string(out)), err
}

// commitOf resolves a validated ref to a commit id.
func commitOf(ctx context.Context, repo, ref string) (string, error) {
	if err := checkRef(ref); err != nil {
		return "", err
	}
	return commitOfRef(ctx, repo, ref, ref)
}

// commitOfBranchOrRef resolves a validated ref to a commit id, preferring local
// branches and remote-tracking refs over same-named tags while preserving the
// original ref text in error messages.
func commitOfBranchOrRef(ctx context.Context, repo, ref string) (string, error) {
	if err := checkRef(ref); err != nil {
		return "", err
	}
	return commitOfRef(ctx, repo, resolveBaseRef(ctx, repo, ref), ref)
}

func commitOfRef(ctx context.Context, repo, ref, label string) (string, error) {
	sha, err := gitLine(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil || sha == "" {
		return "", invalid("找不到引用 %s", label)
	}
	return sha, nil
}

// hasCommit reports whether the object exists locally as a commit.
func hasCommit(ctx context.Context, repo, sha string) bool {
	if !ValidRef(sha) {
		return false
	}
	return hasCommitRef(ctx, repo, sha)
}

func hasCommitRef(ctx context.Context, repo, ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return false
	}
	_, err := git(ctx, repo, "cat-file", "-e", ref+"^{commit}")
	return err == nil
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// resolveBaseRef qualifies ref so a same-named tag cannot shadow a local branch
// or remote-tracking ref (git resolves refs/tags/ before refs/heads/ and
// refs/remotes/). Explicit full refs (refs/...), HEAD, tag-only names, rev
// expressions, and commit OIDs pass through unchanged.
func resolveBaseRef(ctx context.Context, repo, ref string) string {
	if ref == "" || ref == "HEAD" || ref == "@" || strings.HasPrefix(ref, "refs/") || isHexOID(ref) || strings.ContainsAny(ref, "^~") || !ValidRef(ref) {
		return ref
	}
	if _, err := git(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+ref); err == nil {
		return "refs/heads/" + ref
	}
	if _, err := git(ctx, repo, "show-ref", "--verify", "--quiet", "refs/remotes/"+ref); err == nil {
		return "refs/remotes/" + ref
	}
	return ref
}

// Where a default base came from (DefaultBaseInfo.Source).
const (
	BaseTask       = "task"        // the ref an Argo task worktree started from
	BaseTaskCommit = "task-commit" // that ref is gone: the commit it was then
	BaseBranch     = "branch-base" // the start commit Argo recorded on the branch (WF-10)
	BaseOrigin     = "origin"      // refs/remotes/origin/HEAD
	BaseMain       = "main"
	BaseMaster     = "master"
)

// DefaultBaseInfo is the base a review compares against when none is given.
type DefaultBaseInfo struct {
	Ref      string `json:"ref"` // a ref, or a commit (task-commit)
	Source   string `json:"source"`
	TaskBase string `json:"taskBase,omitempty"` // task-commit: the recorded ref that is gone
	Label    string `json:"label"`              // the value and its source in user words
}

func (b DefaultBaseInfo) label() string {
	switch b.Source {
	case BaseTask:
		return b.Ref + "（任务创建时的基准）"
	case BaseTaskCommit:
		return short(b.Ref) + "（任务创建时的基准 " + b.TaskBase + " 已不存在）"
	case BaseBranch:
		return "任务基线 " + short(b.Ref) + "（创建分支时记录的提交）"
	case BaseOrigin:
		return b.Ref + "（origin/HEAD）"
	}
	return b.Ref + "（默认分支）"
}

// DefaultBase is the ref DefaultBaseOf picks.
func DefaultBase(ctx context.Context, repo string) (string, error) {
	b, err := DefaultBaseOf(ctx, repo)
	return b.Ref, err
}

// DefaultBaseOf is the base a review compares against when none is given
// (FT71-01): for a checkout Argo created for a task, the ref the task
// started from (compared at the merge base, it follows the task's merges of
// that ref); else the start commit Argo recorded on the branch (WF-10,
// branch.<b>.argoBase), or the task's recorded commit when its ref is gone;
// otherwise the branch refs/remotes/origin/HEAD points to, else local main,
// else master.
func DefaultBaseOf(ctx context.Context, repo string) (DefaultBaseInfo, error) {
	b, err := defaultBaseOf(ctx, repo)
	b.Label = b.label()
	return b, err
}

func defaultBaseOf(ctx context.Context, repo string) (DefaultBaseInfo, error) {
	w := taskWorktreeOf(repo)
	if w != nil && ValidRef(w.Base) && hasCommitRef(ctx, repo, resolveBaseRef(ctx, repo, w.Base)) {
		return DefaultBaseInfo{Ref: w.Base, Source: BaseTask}, nil
	}
	if sha := gitx.BranchBase(ctx, repo, currentBranch(ctx, repo)); sha != "" && hasCommit(ctx, repo, sha) {
		return DefaultBaseInfo{Ref: sha, Source: BaseBranch}, nil
	}
	if w != nil && hasCommit(ctx, repo, w.BaseCommit) {
		return DefaultBaseInfo{Ref: w.BaseCommit, Source: BaseTaskCommit, TaskBase: w.Base}, nil
	}
	if target, err := gitLine(ctx, repo, "symbolic-ref", "-q", "refs/remotes/origin/HEAD"); err == nil && target != "" {
		if name, ok := strings.CutPrefix(target, "refs/remotes/"); ok && ValidRef(name) {
			if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", target); err == nil {
				return DefaultBaseInfo{Ref: name, Source: BaseOrigin}, nil
			}
		}
	}
	for _, b := range []string{"main", "master"} {
		if _, err := git(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+b); err == nil {
			return DefaultBaseInfo{Ref: b, Source: b}, nil
		}
	}
	return DefaultBaseInfo{}, invalid("找不到默认基准分支（origin/HEAD、main、master 都不存在），请指定 base")
}

// taskWorktreeOf is the newest Argo task worktree that is repo (paths
// compared resolved), nil when there is none. A task that started on its
// own branch (Base is the branch) records no base to compare against.
func taskWorktreeOf(repo string) *providers.TaskWorktree {
	tasks, _ := providers.ListTasksLenient() // a damaged record does not hide the others
	want := resolvedPath(repo)
	for _, t := range tasks { // newest first
		w := t.Worktree
		if w == nil || w.Path == "" || w.RemovedAt != nil || w.Base == "" || w.Base == w.Branch {
			continue
		}
		if resolvedPath(w.Path) == want {
			return w
		}
	}
	return nil
}

func resolvedPath(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// currentBranch is the checked-out branch name, "" when detached.
// Uses full symbolic-ref (not --short) so a same-named tag does not cause git
// to return "heads/<branch>".
func currentBranch(ctx context.Context, repo string) string {
	ref, err := gitLine(ctx, repo, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return ""
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" {
		return ""
	}
	return branch
}

// streamGit runs a read-only git command and hands each NUL- or
// newline-separated record to fn until fn returns false; the process is
// killed once fn stops, so a huge output is never read in full.
func streamGit(ctx context.Context, dir string, sep byte, fn func([]byte) bool, args ...string) error {
	return streamGitEnv(ctx, dir, nil, sep, fn, args...)
}

func streamGitEnv(ctx context.Context, dir string, env []string, sep byte, fn func([]byte) bool, args ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cmdCtx.Err(); err != nil {
		return err
	}
	cmd := readGitCmd(dir, env, append([]string{literalPaths}, args...))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	group, stopWatch, watchDone := startReadGitWatch(cmdCtx, cmd)
	const maxRecordBytes = 1 << 20
	r := bufio.NewReaderSize(out, 64<<10)
	var rec []byte
	discarding := false
	stopped := false
	for !stopped {
		frag, rerr := r.ReadSlice(sep)
		if rerr == bufio.ErrBufferFull {
			if !discarding {
				if len(rec)+len(frag) > maxRecordBytes {
					rec = rec[:0]
					discarding = true
				} else {
					rec = append(rec, frag...)
				}
			}
			continue
		}
		hasSep := len(frag) > 0 && frag[len(frag)-1] == sep
		if hasSep {
			frag = frag[:len(frag)-1]
		}
		if discarding {
			if hasSep {
				discarding = false
			}
			if rerr != nil {
				break
			}
			continue
		}
		var full []byte
		if len(rec) == 0 {
			full = frag
		} else {
			if len(rec)+len(frag) > maxRecordBytes {
				rec = rec[:0]
				if rerr != nil {
					break
				}
				continue
			}
			rec = append(rec, frag...)
			full = rec
		}
		if len(full) > maxRecordBytes {
			rec = rec[:0]
		} else if hasSep || len(full) > 0 {
			if !fn(full) {
				stopped = true
				break
			}
			rec = rec[:0]
		}
		if rerr != nil {
			break
		}
	}
	waitErr := finishReadGitCmd(cmdCtx, cmd, out, group, stopped, stopWatch, watchDone)
	if stopped {
		return ctx.Err()
	}
	if waitErr != nil {
		if cmdCtx.Err() != nil {
			return cmdCtx.Err()
		}
		var exit *exec.ExitError
		if len(args) > 0 && args[0] == "grep" && errors.As(waitErr, &exit) && exit.ExitCode() == 1 && stderr.Len() == 0 {
			return nil // git grep: no match
		}
		return &gitx.Error{Dir: dir, Args: args, Err: waitErr, Stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

var errInvalid = errors.New("请求无效")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w：%s", errInvalid, fmt.Sprintf(format, args...))
}
