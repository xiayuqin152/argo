// Package gitx runs the few git commands loomd needs. It never parses
// gitignore files itself: ignore decisions come from git.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loom/internal/apierr"
)

const timeout = 20 * time.Second

// Run runs git in dir with optional locks off, so loomd's own reads never
// rewrite the index (which loomd watches) or contend with the user's git.
func Run(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	return RunEnv(ctx, dir, nil, stdin, args...)
}

// RunEnv is Run with extra environment variables (GIT_INDEX_FILE…).
func RunEnv(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"), env...)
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
	return strings.TrimSpace(string(out)), nil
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
		dotgit := filepath.Join(d, ".git")
		if info, err := os.Stat(dotgit); err == nil {
			if info.IsDir() {
				return []string{dotgit}
			}
			b, err := os.ReadFile(dotgit)
			gd, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
			if err != nil || !ok {
				return nil
			}
			if !filepath.IsAbs(gd) {
				gd = filepath.Join(d, gd)
			}
			dirs := []string{gd}
			if c, err := os.ReadFile(filepath.Join(gd, "commondir")); err == nil {
				common := strings.TrimSpace(string(c))
				if !filepath.IsAbs(common) {
					common = filepath.Join(gd, common)
				}
				dirs = append(dirs, common)
			}
			return dirs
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
	out, err := Run(context.Background(), dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// GitDir is the absolute git directory of the work tree at dir (for a
// linked worktree, its own directory under the main repository).
func GitDir(dir string) (string, error) {
	out, err := Run(context.Background(), dir, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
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
	s := Status{Files: []FileStatus{}}
	records := strings.Split(string(out), "\x00")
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
	result := map[string]bool{}
	if len(names) == 0 {
		return result
	}
	input := strings.Join(names, "\x00") + "\x00"
	out, err := Run(ctx, dir, []byte(input), "check-ignore", "-z", "--stdin")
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
	out, err := Run(ctx, root, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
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

// Unpushed counts the commits of HEAD in the repo at dir that are on no
// remote-tracking branch (WF-18): for a branch with an upstream this is close
// to ahead, and a new branch that was never pushed counts all its own work.
// ok is false when the repository has no remote-tracking refs at all (then
// every commit would count) or git fails.
func Unpushed(ctx context.Context, dir string) (n int, ok bool) {
	out, err := Run(ctx, dir, nil, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return 0, false
	}
	out, err = Run(ctx, dir, nil, "rev-list", "--count", "HEAD", "--not", "--remotes")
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

// SetBranchBase records commit as the start of branch in the repo at dir.
func SetBranchBase(dir, branch, commit string) error {
	_, err := Run(context.Background(), dir, nil, "config", "branch."+branch+"."+BranchBaseKey, commit)
	return err
}

// BranchBase is the recorded start commit of branch, "" when none is
// recorded or it is not a full commit id.
func BranchBase(ctx context.Context, dir, branch string) string {
	if branch == "" {
		return ""
	}
	out, err := Run(ctx, dir, nil, "config", "--get", "branch."+branch+"."+BranchBaseKey)
	if err != nil {
		return ""
	}
	sha := strings.TrimSpace(string(out))
	if len(sha) != 40 && len(sha) != 64 {
		return ""
	}
	for _, c := range sha {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return sha
}

// DeleteCreatedBranch removes a branch a failed creation made (WT-RB): only
// while refs/heads/<branch> still points at commit (an atomic
// `update-ref -d <ref> <old>`) and no worktree has it checked out, so a
// branch the user created or moved in the meantime is never deleted. Its
// branch.<name>.argoBase record goes with it. kept is why it stayed ("" when
// deleted or already gone); err is a git failure.
func DeleteCreatedBranch(ctx context.Context, dir, branch, commit string) (kept string, err error) {
	ref := "refs/heads/" + branch
	out, err := Run(ctx, dir, nil, "rev-parse", "--verify", "--quiet", ref)
	tip := strings.TrimSpace(string(out))
	if err != nil || tip == "" {
		return "", nil // already gone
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
	if _, err := Run(ctx, dir, nil, "update-ref", "-d", ref, commit); err != nil {
		// Moved between the check and the delete: the compare kept it.
		if now, _ := Run(ctx, dir, nil, "rev-parse", "--verify", "--quiet", ref); strings.TrimSpace(string(now)) != commit {
			return fmt.Sprintf("分支 %s 刚刚被改动，保留", branch), nil
		}
		return "", err
	}
	// Only Argo's own key; a missing key exits 5, which is fine.
	if _, err := Run(ctx, dir, nil, "config", "--unset", "branch."+branch+"."+BranchBaseKey); err != nil && ExitCode(err) != 5 {
		return "", err
	}
	return "", nil
}
