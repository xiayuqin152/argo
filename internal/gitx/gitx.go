// Package gitx runs the few git commands loomd needs. It never parses
// gitignore files itself: ignore decisions come from git.
package gitx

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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/apierr"
)

const timeout = 20 * time.Second

// WithoutHooks disables both ordinary hooks (including post-index-change)
// and the separate fsmonitor hook that Git can run even on index reads.
func WithoutHooks(args ...string) []string {
	return append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)
}

// Run runs git in dir with optional locks off, so loomd's own reads never
// rewrite the index (which loomd watches) or contend with the user's git.
func Run(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	return RunEnv(ctx, dir, nil, stdin, args...)
}

// configureProcessGroup isolates git and its child helpers (ssh,
// git-remote-https, credential helpers) into their own process group so context
// cancellation or timeout kills the whole group instead of leaking orphans.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// RunEnv is Run with extra environment variables (GIT_INDEX_FILE…).
func RunEnv(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"), env...)
	configureProcessGroup(cmd)
	// A fetch's ssh/credential helper inherits the output pipes; once the
	// deadline kills git, stop waiting for them.
	cmd.WaitDelay = time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, &Error{Args: args, Dir: dir, Err: withDeadline(ctx, err), Stderr: strings.TrimSpace(stderr.String())}
	}
	return out, nil
}

// withDeadline makes errors.Is(err, context.DeadlineExceeded) true for a git
// that was killed by its time limit.
func withDeadline(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%w（%v）", context.DeadlineExceeded, err)
	}
	return err
}

// ErrNotWorkTree is the one answer that means "this directory is not in a
// git work tree"; every other failure is a real error.
var ErrNotWorkTree = errors.New("not a git work tree")

// TopLevel is Toplevel with the reason: ErrNotWorkTree only when git says so
// (not a repository, or a bare repository); a broken config, a timeout, a
// missing git or a permission error are returned as such.
func TopLevel(ctx context.Context, dir string) (string, error) {
	out, err := Run(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		var ge *Error
		if errors.As(err, &ge) && (strings.Contains(ge.Stderr, "not a git repository") || strings.Contains(ge.Stderr, "must be run in a work tree")) {
			return "", ErrNotWorkTree
		}
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// Error is a failed git command.
type Error struct {
	Args   []string
	Dir    string // where git ran; "" when unknown
	Err    error
	Stderr string
}

func (e *Error) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("git %s: %s", firstOr(e.Args), e.Stderr)
	}
	return fmt.Sprintf("git %s: %v", firstOr(e.Args), e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// The stderr lines of the four failures users meet most (git runs with
// LC_ALL=C, so the text is stable).
var (
	dubiousOwnership = regexp.MustCompile(`detected dubious ownership in repository at '([^']*)'`)
	branchInUse      = regexp.MustCompile(`'([^']+)' is already (?:used by worktree|checked out) at '([^']*)'`)
)

// Code is the stable machine code of the failure, "" when it is none of the
// classified ones.
func (e *Error) Code() string {
	if code := apierr.DiskCodeInText(e.Stderr); code != "" {
		return code
	}
	switch {
	case errors.Is(e.Err, exec.ErrNotFound):
		return "git_not_installed"
	case dubiousOwnership.MatchString(e.Stderr):
		return "git_dubious_ownership"
	case strings.Contains(e.Stderr, "contains modified or untracked files"):
		return "git_worktree_dirty"
	case branchInUse.MatchString(e.Stderr):
		return "git_branch_in_use"
	}
	return ""
}

// DiskPaths are where a write git could not make may have been aimed.
func (e *Error) DiskPaths() []string { return WritePaths(e.Dir, nil) }

// WritePaths are where a git command run in dir with env extra environment
// writes: the private index GIT_INDEX_FILE names, the git directory (and
// the shared one of a linked worktree) and dir itself. apierr names the one
// of them on the fullest disk (BG143-01).
func WritePaths(dir string, env []string) []string {
	var paths []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_INDEX_FILE="); ok && v != "" {
			paths = append(paths, v)
		}
	}
	if dir == "" {
		return paths
	}
	return append(append(paths, gitDirs(dir)...), dir)
}

// gitDirs are the git directory of the work tree holding dir and, for a
// linked worktree, the common one, read from .git without running git.
func gitDirs(dir string) []string {
	for d := dir; ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			gd, common, ok := Dirs(d)
			if !ok {
				return nil
			}
			if common == gd {
				return []string{gd}
			}
			return []string{gd, common}
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil
		}
		d = parent
	}
}

// Summary is the Chinese description shown in place of the stderr, which
// stays in the error response's detail. A refused write (disk full or
// read-only) is described by apierr from DiskPaths.
func (e *Error) Summary() string {
	switch e.Code() {
	case "git_not_installed":
		return "远程上没找到 git，请先安装 git"
	case "git_dubious_ownership":
		dir := dubiousOwnership.FindStringSubmatch(e.Stderr)[1]
		return fmt.Sprintf("Git 不信任这个仓库目录（属主不是当前用户），可执行 git config --global --add safe.directory %s", dir)
	case "git_worktree_dirty":
		return "工作树里有未提交的改动，没有删除"
	case "git_branch_in_use":
		m := branchInUse.FindStringSubmatch(e.Stderr)
		return fmt.Sprintf("分支 %s 已经在另一个工作树 %s 里用着", m[1], m[2])
	}
	return fmt.Sprintf("git %s 执行失败", firstOr(e.Args))
}

func firstOr(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// ExitCode is the exit status of a failed git command, -1 if it did not run.
func ExitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

// Toplevel is the work tree root containing dir, "" when dir is not in one.
func Toplevel(dir string) string {
	top, _ := TopLevel(context.Background(), dir)
	return top
}

// GitDir is the absolute git directory of the work tree at dir (for a
// linked worktree, its own directory under the main repository).
func GitDir(dir string) (string, error) {
	return GitDirContext(context.Background(), dir)
}

// GitDirContext resolves the work tree's absolute git directory using ctx.
func GitDirContext(ctx context.Context, dir string) (string, error) {
	out, err := Run(ctx, dir, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// RootGitDir validates real's own .git entry and asks git to confirm its
// work-tree top level and absolute git directory without climbing into an
// ancestor repository. Plain folders without .git return ("", false, nil).
// Any invalid own .git or git validation error (dubious ownership, corrupt
// config, core.bare=true, or a toplevel mismatch) returns ("", true, err).
func RootGitDir(ctx context.Context, real string) (gitDir string, hasDotGit bool, err error) {
	resolved := RealPath(real)
	hasDotGit, _, _, err = InspectGitRoot(resolved)
	if !hasDotGit || err != nil {
		return "", hasDotGit, err
	}
	out, err := RunEnv(ctx, resolved, CeilingEnv(resolved), nil, "rev-parse", "--show-toplevel", "--absolute-git-dir")
	if err != nil {
		return "", true, err
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	if len(lines) != 2 {
		return "", true, fmt.Errorf("git rev-parse: unexpected output %q", strings.TrimSpace(string(out)))
	}
	top := strings.TrimSuffix(lines[0], "\r")
	gd := strings.TrimSuffix(lines[1], "\r")
	if strings.TrimSpace(top) == "" || strings.TrimSpace(gd) == "" {
		return "", true, errors.New("git rev-parse: empty path in output")
	}
	if RealPath(top) != resolved {
		return "", true, fmt.Errorf(".git resolves to a different work tree root (%s)", top)
	}
	return filepath.Clean(gd), true, nil
}

// FileStatus is one changed path in a work tree.
type FileStatus struct {
	Path   string `json:"path"`   // absolute
	Status string `json:"status"` // M, A, D, R, U or ?
	Staged bool   `json:"staged"`
}

// Status is a parsed git status --porcelain=v2 --branch.
type Status struct {
	Branch string `json:"branch"`
	// Upstream is the branch's upstream ("origin/x"), "" when it has none;
	// Ahead/Behind are only meaningful with one.
	Upstream string       `json:"upstream,omitempty"`
	Ahead    int          `json:"ahead"`
	Behind   int          `json:"behind"`
	Files    []FileStatus `json:"files"`
}

// ParseStatus parses git status --porcelain=v2 -z --branch output; paths are
// relative to the work tree top and made absolute under top.
func ParseStatus(top string, out []byte) Status {
	return parseStatusRecords(top, strings.Split(string(out), "\x00"))
}

func parseStatusRecords(top string, records []string) Status {
	s := Status{Files: []FileStatus{}}
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if rec == "" {
			continue
		}
		switch rec[0] {
		case '#':
			fields := strings.Fields(rec)
			if len(fields) >= 3 && fields[1] == "branch.head" {
				s.Branch = fields[2]
				if s.Branch == "(detached)" {
					s.Branch = ""
				}
			}
			if len(fields) >= 3 && fields[1] == "branch.upstream" {
				s.Upstream = fields[2]
			}
			if len(fields) >= 4 && fields[1] == "branch.ab" {
				s.Ahead, _ = strconv.Atoi(strings.TrimPrefix(fields[2], "+"))
				s.Behind, _ = strconv.Atoi(strings.TrimPrefix(fields[3], "-"))
			}
		case '1', '2':
			// 1 XY sub mH mI mW hH hI path
			// 2 XY sub mH mI mW hH hI Xscore path\0origPath
			n := 9
			if rec[0] == '2' {
				n = 10
			}
			fields := strings.SplitN(rec, " ", n)
			if len(fields) < n {
				continue
			}
			xy := fields[1]
			path := fields[n-1]
			if rec[0] == '2' {
				i++ // the original path follows
			}
			status, staged := entryStatus(xy)
			if rec[0] == '2' {
				status = "R"
			}
			s.Files = append(s.Files, FileStatus{Path: filepath.Join(top, path), Status: status, Staged: staged})
		case 'u':
			fields := strings.SplitN(rec, " ", 11)
			if len(fields) == 11 {
				s.Files = append(s.Files, FileStatus{Path: filepath.Join(top, fields[10]), Status: "U"})
			}
		case '?':
			s.Files = append(s.Files, FileStatus{Path: filepath.Join(top, strings.TrimPrefix(rec, "? ")), Status: "?"})
		}
	}
	return s
}

// entryStatus maps an XY pair to one letter; the index side wins when staged.
func entryStatus(xy string) (string, bool) {
	if len(xy) != 2 {
		return "M", false
	}
	x, y := xy[0], xy[1]
	letter := func(c byte) string {
		switch c {
		case 'A':
			return "A"
		case 'D':
			return "D"
		case 'R', 'C':
			return "R"
		case 'U':
			return "U"
		}
		return "M"
	}
	if x != '.' {
		return letter(x), true
	}
	return letter(y), false
}

// Ignored returns which of names (entries of dir, "/" appended for
// directories) git ignores. Outside a repository nothing is ignored.
func Ignored(ctx context.Context, dir string, names []string) map[string]bool {
	return ignoredWithEnv(ctx, dir, nil, names)
}

// RootIgnored is Ignored scoped to the work tree rooted at root, without
// climbing into an ancestor repository if root's own .git is removed or
// corrupted at runtime.
func RootIgnored(ctx context.Context, root string, names []string) map[string]bool {
	if len(names) == 0 {
		return map[string]bool{}
	}
	if hasDotGit, _, _, err := InspectGitRoot(root); !hasDotGit || err != nil {
		return map[string]bool{}
	}
	return ignoredWithEnv(ctx, root, CeilingEnv(root), names)
}

func ignoredWithEnv(ctx context.Context, dir string, env []string, names []string) map[string]bool {
	result := map[string]bool{}
	if len(names) == 0 {
		return result
	}
	input := strings.Join(names, "\x00") + "\x00"
	out, err := RunEnv(ctx, dir, env, []byte(input), "check-ignore", "-z", "--stdin")
	if err != nil && ExitCode(err) != 1 {
		return result // 128: not a repository
	}
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" {
			result[name] = true
		}
	}
	return result
}

// IgnoredDirs lists the ignored directories of the work tree at root,
// absolute and without the trailing slash.
func IgnoredDirs(ctx context.Context, root string) []string {
	if hasDotGit, _, _, err := InspectGitRoot(root); !hasDotGit || err != nil {
		return nil
	}
	out, err := RunEnv(ctx, root, CeilingEnv(root), nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return nil
	}
	var dirs []string
	for _, p := range strings.Split(string(out), "\x00") {
		if strings.HasSuffix(p, "/") {
			dirs = append(dirs, filepath.Join(root, strings.TrimSuffix(p, "/")))
		}
	}
	return dirs
}

// ValidBranch checks a branch or base name with git check-ref-format
// --branch, and refuses names that read as options.
func ValidBranch(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") {
		return false
	}
	out, err := Run(context.Background(), os.TempDir(), nil, "check-ref-format", "--branch", name)
	return err == nil && strings.TrimSpace(string(out)) == name
}

// BranchExists reports whether refs/heads/<branch> exists in the repo at dir.
func BranchExists(dir, branch string) bool {
	_, err := Run(context.Background(), dir, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// hasRemoteRefsFast checks whether the repository at dir has any
// remote-tracking ref under refs/remotes/ without spawning git. decided is
// false whenever the repository layout is ambiguous (env overrides, reftable,
// symlinks, symrefs, or I/O errors) so the caller falls back to for-each-ref.
func hasRemoteRefsFast(dir string) (hasRefs, decided bool) {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return false, false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false, false
	}
	gitDir, common, ok := Dirs(abs)
	if !ok || !IsGitDir(gitDir, common) {
		return false, false
	}
	if _, err := os.Stat(filepath.Join(common, "reftable")); err == nil || !errors.Is(err, os.ErrNotExist) {
		return false, false
	}

	ambiguous := false
	remotesDir := filepath.Join(common, "refs", "remotes")
	if info, err := os.Lstat(remotesDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			ambiguous = true
		} else {
			stack := []string{remotesDir}
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				found, dirAmbiguous := scanLooseRemoteRefsDir(cur, &stack)
				if found {
					return true, true
				}
				if dirAmbiguous {
					ambiguous = true
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		ambiguous = true
	}

	pf, err := os.Open(filepath.Join(common, "packed-refs"))
	if err == nil {
		defer pf.Close()
		sc := bufio.NewScanner(pf)
		for sc.Scan() {
			line := strings.TrimSuffix(sc.Text(), "\r")
			if line == "" || line[0] == '#' || line[0] == '^' {
				continue
			}
			if oid, ref, ok := strings.Cut(line, " "); ok && isHexOID(oid) && strings.HasPrefix(ref, "refs/remotes/") {
				return true, true
			}
		}
		if sc.Err() != nil {
			ambiguous = true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		ambiguous = true
	}

	if ambiguous {
		return false, false
	}
	return false, true
}

func scanLooseRemoteRefsDir(dir string, stack *[]string) (found, ambiguous bool) {
	f, err := os.Open(dir)
	if err != nil {
		return false, true
	}
	defer f.Close()
	for {
		entries, readErr := f.ReadDir(32)
		for _, e := range entries {
			name := e.Name()
			if strings.HasSuffix(name, ".lock") {
				continue
			}
			typ := e.Type()
			if typ&os.ModeSymlink != 0 {
				ambiguous = true
				continue
			}
			p := filepath.Join(dir, name)
			if typ.IsDir() {
				*stack = append(*stack, p)
				continue
			}
			if !typ.IsRegular() {
				ambiguous = true
				continue
			}
			oid, ok := readLooseRefOID(p)
			if ok && isHexOID(oid) {
				return true, false
			}
			ambiguous = true
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			ambiguous = true
			break
		}
	}
	return false, ambiguous
}

func readLooseRefOID(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil || len(b) == 128 {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

// Unpushed counts the commits of HEAD in the repo at dir that are on no
// remote-tracking branch (WF-18): for a branch with an upstream this is close
// to ahead, and a new branch that was never pushed counts all its own work.
// ok is false when the repository has no remote-tracking refs at all (then
// every commit would count) or git fails.
func Unpushed(ctx context.Context, dir string) (n int, ok bool) {
	if hasRefs, decided := hasRemoteRefsFast(dir); decided {
		if !hasRefs {
			return 0, false
		}
	} else {
		out, err := Run(ctx, dir, nil, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/")
		if err != nil || strings.TrimSpace(string(out)) == "" {
			return 0, false
		}
	}
	out, err := Run(ctx, dir, nil, "rev-list", "--count", "HEAD", "--not", "--remotes")
	if err != nil {
		return 0, false
	}
	n, err = strconv.Atoi(strings.TrimSpace(string(out)))
	return n, err == nil
}

// BranchBaseKey is the git config key under branch.<name> that records the
// commit a branch Argo created started from (WF-10). git removes it with the
// branch's section when the branch is deleted.
const BranchBaseKey = "argoBase"

type fileStatStamp struct {
	ino   uint64
	size  int64
	mtime int64
	ok    bool
}

func statStamp(path string) fileStatStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStatStamp{}
	}
	var ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		ino = st.Ino
	}
	return fileStatStamp{
		ino:   ino,
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
		ok:    true,
	}
}

type branchConfigStamp struct {
	common   fileStatStamp
	worktree fileStatStamp
}

func readBranchConfigStamp(gitDir, common string) branchConfigStamp {
	return branchConfigStamp{
		common:   statStamp(filepath.Join(common, "config")),
		worktree: statStamp(filepath.Join(gitDir, "config.worktree")),
	}
}

type branchBaseKey struct {
	gitDir string
	common string
	branch string
}

type branchBaseEntry struct {
	stamp branchConfigStamp
	sha   string
}

const branchBaseCacheMax = 1024

var branchBaseCache = struct {
	sync.Mutex
	m map[branchBaseKey]branchBaseEntry
}{m: map[branchBaseKey]branchBaseEntry{}}

func branchBaseEnvClean() bool {
	return os.Getenv("GIT_DIR") == "" &&
		os.Getenv("GIT_WORK_TREE") == "" &&
		os.Getenv("GIT_COMMON_DIR") == "" &&
		os.Getenv("GIT_CONFIG_PARAMETERS") == "" &&
		os.Getenv("GIT_CONFIG_COUNT") == "" &&
		os.Getenv("GIT_CONFIG") == ""
}

func invalidateBranchBase(dir, branch string) {
	if branch == "" {
		return
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return
	}
	gitDir, common, ok := Dirs(abs)
	if !ok || !IsGitDir(gitDir, common) {
		top := WorkTreeOf(RealPath(abs))
		if top == "" {
			return
		}
		gitDir, common, ok = Dirs(top)
		if !ok || !IsGitDir(gitDir, common) {
			return
		}
	}
	branchBaseCache.Lock()
	for k := range branchBaseCache.m {
		if k.common == common && k.branch == branch {
			delete(branchBaseCache.m, k)
		}
	}
	branchBaseCache.Unlock()
}

// SetBranchBase records commit as the start of branch in the repo at dir.
func SetBranchBase(dir, branch, commit string) error {
	_, err := Run(context.Background(), dir, nil, "config", "branch."+branch+"."+BranchBaseKey, commit)
	invalidateBranchBase(dir, branch)
	return err
}

// BranchBase is the recorded start commit of branch, "" when none is
// recorded or it is not a full commit id.
func BranchBase(ctx context.Context, dir, branch string) string {
	if branch == "" {
		return ""
	}
	var key branchBaseKey
	var stamp branchConfigStamp
	cacheable := false
	if branchBaseEnvClean() {
		if abs, err := filepath.Abs(dir); err == nil {
			if gitDir, common, ok := Dirs(abs); ok && IsGitDir(gitDir, common) {
				stamp = readBranchConfigStamp(gitDir, common)
				if stamp.common.ok {
					key = branchBaseKey{gitDir: gitDir, common: common, branch: branch}
					cacheable = true
					branchBaseCache.Lock()
					entry, hit := branchBaseCache.m[key]
					branchBaseCache.Unlock()
					if hit && entry.stamp == stamp {
						return entry.sha
					}
				}
			}
		}
	}
	out, err := Run(ctx, dir, nil, "config", "--get", "branch."+branch+"."+BranchBaseKey)
	sha := ""
	if err == nil {
		candidate := strings.TrimSpace(string(out))
		if isHexOID(candidate) {
			sha = candidate
		}
	}
	if cacheable && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && (err == nil || ExitCode(err) == 1) {
		branchBaseCache.Lock()
		if len(branchBaseCache.m) >= branchBaseCacheMax {
			branchBaseCache.m = map[branchBaseKey]branchBaseEntry{}
		}
		branchBaseCache.m[key] = branchBaseEntry{stamp: stamp, sha: sha}
		branchBaseCache.Unlock()
	}
	return sha
}

// BranchTip reads the exact local branch and any symbolic target together.
// A missing branch (including a match on a child of ref) has an empty tip.
// When checkoutID is non-empty, dir's ref store must still match it.
func BranchTip(ctx context.Context, dir, branch, checkoutID string) (tip, target string, err error) {
	if checkoutID != "" {
		_, common, ok := Dirs(dir)
		if !ok {
			common = dir // bare repository
		}
		if !SameRefStore(common, checkoutID) {
			return "", "", fmt.Errorf("工作树原仓库已改变：%s", dir)
		}
	}
	ref := "refs/heads/" + branch
	out, err := Run(ctx, dir, nil, "for-each-ref", "--count=1", "--format=%(refname) %(objectname) %(symref)", "--", ref)
	if err != nil {
		return "", "", err
	}
	line, ok := strings.CutPrefix(string(out), ref+" ")
	if !ok {
		return "", "", nil
	}
	tip, target, _ = strings.Cut(strings.TrimSuffix(line, "\n"), " ")
	return tip, target, nil
}

// DeleteCreatedBranch removes a branch a failed creation made (WT-RB): only
// while refs/heads/<branch> still points at commit (an atomic
// `update-ref --no-deref -d <ref> <old>`) and no worktree has it checked out,
// so a branch the user created or moved in the meantime is never deleted. Its
// branch.<name>.argoBase record goes with it. kept is why it stayed ("" when
// deleted or already gone); err is a git failure.
func DeleteCreatedBranch(ctx context.Context, dir, branch, commit string) (kept string, err error) {
	return DeleteCreatedBranchFor(ctx, dir, branch, commit, "")
}

// DeleteCreatedBranchFor is DeleteCreatedBranch verifying that dir still
// resolves to checkoutID's original repository ref store.
func DeleteCreatedBranchFor(ctx context.Context, dir, branch, commit, checkoutID string) (kept string, err error) {
	ref := "refs/heads/" + branch
	tip, target, err := BranchTip(ctx, dir, branch, checkoutID)
	if err != nil || tip == "" {
		return "", err
	}
	if target != "" {
		return fmt.Sprintf("分支 %s 已改为符号引用，保留", branch), nil
	}
	if tip != commit {
		return fmt.Sprintf("分支 %s 已不在创建时的提交（现在是 %.8s），保留", branch, tip), nil
	}
	list, err := Run(ctx, dir, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(list), "\n") {
		if strings.TrimSpace(line) == "branch "+ref {
			return fmt.Sprintf("分支 %s 正在别的工作树里检出，保留", branch), nil
		}
	}
	if _, err := Run(ctx, dir, nil, "update-ref", "--no-deref", "-d", ref, commit); err != nil {
		// Moved between the check and the delete: the compare kept it.
		if now, _ := Run(ctx, dir, nil, "rev-parse", "--verify", "--quiet", ref); strings.TrimSpace(string(now)) != commit {
			return fmt.Sprintf("分支 %s 刚刚被改动，保留", branch), nil
		}
		return "", err
	}
	// Only Argo's own key; a missing key exits 5, which is fine.
	if _, err := Run(ctx, dir, nil, "config", "--unset", "branch."+branch+"."+BranchBaseKey); err != nil && ExitCode(err) != 5 {
		invalidateBranchBase(dir, branch)
		return "", err
	}
	invalidateBranchBase(dir, branch)
	return "", nil
}
