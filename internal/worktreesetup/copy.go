package worktreesetup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// copyResult is one line of the copy report kept in the log.
type copyResult struct {
	Path   string
	Action string // copied | cloned | shared | exists | tracked | missing | outside | error
	Detail string
}

// hasGitComponent reports whether rel contains an exact ".git" path segment.
// Unrelated dot-git-prefixed names such as ".gitignore" or ".github" return false.
func hasGitComponent(rel string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

// globPaths expands pattern relative to root. It supports the filepath.Match
// syntax segment by segment and a "**" segment that matches any number of
// directories. Absolute patterns and paths escaping root are refused.
func globPaths(root, pattern string) ([]string, error) {
	if pattern == "" {
		return nil, nil
	}
	norm := filepath.ToSlash(strings.TrimSpace(pattern))
	if strings.HasPrefix(norm, "/") || filepath.IsAbs(pattern) {
		return nil, fmt.Errorf("复制路径必须是相对仓库根的路径：%s", pattern)
	}
	clean := path.Clean(norm)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return nil, fmt.Errorf("复制路径不能离开仓库根：%s", pattern)
	}
	if hasGitComponent(clean) {
		return nil, fmt.Errorf("复制路径不能包含 .git：%s", pattern)
	}
	parts := strings.Split(clean, "/")
	var out []string
	var walk func(dir string, idx int, allowFiles bool) error
	walk = func(dir string, idx int, allowFiles bool) error {
		if idx == len(parts) {
			return nil
		}
		part := parts[idx]
		if part == "**" {
			last := idx == len(parts)-1
			entries, err := os.ReadDir(dir)
			if err != nil {
				return nil // an unreadable subtree simply has no matches
			}
			if !last {
				// "**" may match zero directories: try the rest right here.
				if err := walk(dir, idx+1, allowFiles); err != nil {
					return err
				}
			}
			for _, e := range entries {
				if e.Name() == ".git" {
					continue
				}
				full := filepath.Join(dir, e.Name())
				if last && !e.IsDir() {
					out = append(out, full)
				}
				if e.IsDir() && e.Type()&os.ModeSymlink == 0 {
					if err := walk(full, idx, false); err != nil {
						return err
					}
				}
			}
			return nil
		}
		last := idx == len(parts)-1
		if !strings.ContainsAny(part, "*?[") {
			full := filepath.Join(dir, part)
			if last {
				if _, err := os.Lstat(full); err == nil {
					out = append(out, full)
				}
				return nil
			}
			info, err := os.Stat(full)
			if err != nil || !info.IsDir() {
				return nil
			}
			return walk(full, idx+1, allowFiles)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if e.Name() == ".git" {
				continue
			}
			ok, err := path.Match(part, e.Name())
			if err != nil || !ok {
				continue
			}
			full := filepath.Join(dir, e.Name())
			if last {
				out = append(out, full)
				continue
			}
			if e.IsDir() {
				if err := walk(full, idx+1, allowFiles); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root, 0, true); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return dedupeStrings(out), nil
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// hasGlob reports unescaped filepath.Match metacharacters. Shared mode names
// one explicit directory; an escaped bracket in a real file name is not a glob.
func hasGlob(pattern string) bool {
	escaped := false
	for _, r := range filepath.ToSlash(pattern) {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '*' || r == '?' || r == '[' {
			return true
		}
	}
	return false
}

// copyWorktreeFiles applies cfg.Copy and reports what happened. A symlink that
// resolves outside the primary checkout is an error, not a silent skip.
func copyWorktreeFiles(repoMain, worktree string, cfg Config) ([]copyResult, error) {
	return copyWorktreeFilesContext(context.Background(), repoMain, worktree, cfg)
}

func copyWorktreeFilesContext(ctx context.Context, repoMain, worktree string, cfg Config) ([]copyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	realRoot, err := filepath.EvalSymlinks(repoMain)
	if err != nil {
		return nil, fmt.Errorf("解析仓库路径失败：%v", err)
	}
	wtRoot, err := os.OpenRoot(worktree)
	if err != nil {
		return nil, fmt.Errorf("打开目标工作树失败：%v", err)
	}
	defer wtRoot.Close()

	var results []copyResult
	for _, pattern := range cfg.Copy {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		mode := cfg.copyMode(pattern)
		matches, err := globPaths(realRoot, pattern)
		if err != nil {
			return results, err
		}
		if len(matches) == 0 {
			results = append(results, copyResult{Path: pattern, Action: "missing", Detail: "没有匹配的文件"})
			continue
		}
		if mode == CopyModeShared {
			if hasGlob(pattern) || len(matches) != 1 {
				return results, fmt.Errorf("共享必须逐路径显式选择且精确匹配一个目录：%s", pattern)
			}
			r, err := shareOne(realRoot, worktree, matches[0])
			results = append(results, r)
			if err != nil {
				return results, err
			}
			continue
		}
		for _, src := range matches {
			if err := ctx.Err(); err != nil {
				return results, err
			}
			info, err := os.Lstat(src)
			if err != nil {
				results = append(results, copyResult{Path: src, Action: "error", Detail: err.Error()})
				return results, fmt.Errorf("读取 %s 失败：%v", src, err)
			}
			if info.IsDir() {
				relDir, relErr := filepath.Rel(realRoot, src)
				if relErr == nil && hasGitComponent(relDir) {
					r := copyResult{Path: relDir, Action: "outside", Detail: "不能复制 .git 元数据"}
					results = append(results, r)
					return results, fmt.Errorf("复制 %s 失败：不能复制 .git 元数据", relDir)
				}
				var trackedSet map[string]bool
				if relErr == nil && relDir != ".." && !strings.HasPrefix(relDir, ".."+string(filepath.Separator)) {
					trackedSet, err = trackedFilesUnder(ctx, realRoot, relDir)
					if err != nil {
						results = append(results, copyResult{Path: relDir, Action: "error", Detail: err.Error()})
						return results, err
					}
				}
				err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if cerr := ctx.Err(); cerr != nil {
						return cerr
					}
					if p == src {
						return nil
					}
					if d.Name() == ".git" {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
					if d.IsDir() && d.Type()&os.ModeSymlink == 0 {
						return nil
					}
					r, err := copyOneWith(ctx, realRoot, wtRoot, p, mode, trackedSet)
					results = append(results, r)
					return err
				})
				if err != nil {
					return results, err
				}
				continue
			}
			r, err := copyOneWith(ctx, realRoot, wtRoot, src, mode, nil)
			results = append(results, r)
			if err != nil {
				return results, err
			}
		}
	}
	return results, nil
}

func resolveCopySource(realRoot, src string) (rel, realSrc string, info os.FileInfo, result copyResult, err error) {
	rel, err = filepath.Rel(realRoot, src)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		result = copyResult{Path: src, Action: "outside", Detail: "不在主 checkout 内"}
		return rel, "", nil, result, fmt.Errorf("复制 %s 失败：不在主 checkout 内", src)
	}
	if hasGitComponent(rel) {
		result = copyResult{Path: rel, Action: "outside", Detail: "不能复制 .git 元数据"}
		return rel, "", nil, result, fmt.Errorf("复制 %s 失败：不能复制 .git 元数据", rel)
	}
	// Resolve symlinks before the containment check: a link pointing outside
	// must never be dereferenced out of the user's checkout.
	realSrc, err = filepath.EvalSymlinks(src)
	if err != nil {
		result = copyResult{Path: rel, Action: "error", Detail: err.Error()}
		return rel, "", nil, result, fmt.Errorf("复制 %s 失败：%v", rel, err)
	}
	if realSrc != realRoot && !strings.HasPrefix(realSrc, realRoot+string(filepath.Separator)) {
		result = copyResult{Path: rel, Action: "outside", Detail: "符号链接指向主 checkout 之外"}
		return rel, "", nil, result, fmt.Errorf("复制 %s 失败：符号链接指向主 checkout 之外", rel)
	}
	if realRel, relErr := filepath.Rel(realRoot, realSrc); relErr == nil && hasGitComponent(realRel) {
		result = copyResult{Path: rel, Action: "outside", Detail: "符号链接指向 .git 元数据"}
		return rel, "", nil, result, fmt.Errorf("复制 %s 失败：符号链接指向 .git 元数据", rel)
	}
	info, err = os.Stat(realSrc)
	if err != nil {
		result = copyResult{Path: rel, Action: "error", Detail: err.Error()}
		return rel, "", nil, result, fmt.Errorf("复制 %s 失败：%v", rel, err)
	}
	return rel, realSrc, info, copyResult{}, nil
}

type copyDestination struct {
	root         *os.Root
	exists       bool
	finalSymlink bool
	result       copyResult
}

// openCopyDestination creates missing parent directories without ever
// traversing a symlink. The final symlink is returned to the caller: ordinary
// copies refuse it, while shared mode may recognise its own idempotent link.
func openCopyDestination(worktree, rel string) (copyDestination, error) {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return copyDestination{result: copyResult{Path: rel, Action: "error", Detail: err.Error()}}, err
	}
	dest, err := prepareCopyDestination(root, rel)
	if err != nil {
		_ = root.Close()
		return copyDestination{result: dest.result}, err
	}
	dest.root = root
	return dest, nil
}

func prepareCopyDestination(root *os.Root, rel string) (copyDestination, error) {
	parts := strings.Split(rel, string(filepath.Separator))
	for i := range parts {
		p := filepath.Join(parts[:i+1]...)
		last := i == len(parts)-1
		fi, err := root.Lstat(p)
		if errors.Is(err, os.ErrNotExist) && !last {
			if err = root.Mkdir(p, 0755); err == nil || errors.Is(err, os.ErrExist) {
				fi, err = root.Lstat(p)
			}
		}
		if errors.Is(err, os.ErrNotExist) && last {
			break
		}
		if err != nil {
			return copyDestination{result: copyResult{Path: rel, Action: "error", Detail: err.Error()}}, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if last {
				return copyDestination{root: root, finalSymlink: true}, nil
			}
			r := copyResult{Path: rel, Action: "outside", Detail: "未复制：目标是符号链接（" + filepath.ToSlash(p) + "）"}
			return copyDestination{result: r}, fmt.Errorf("复制 %s 失败：目标 %s 是符号链接", rel, filepath.ToSlash(p))
		}
		if last {
			return copyDestination{root: root, exists: true}, nil
		}
		if !fi.IsDir() {
			r := copyResult{Path: rel, Action: "error", Detail: "目标 " + filepath.ToSlash(p) + " 不是目录"}
			return copyDestination{result: r}, fmt.Errorf("复制 %s 失败：目标 %s 不是目录", rel, filepath.ToSlash(p))
		}
	}
	return copyDestination{root: root}, nil
}

func destinationSymlinkResult(rel string) (copyResult, error) {
	r := copyResult{Path: rel, Action: "outside", Detail: "未复制：目标是符号链接（" + filepath.ToSlash(rel) + "）"}
	return r, fmt.Errorf("复制 %s 失败：目标 %s 是符号链接", rel, filepath.ToSlash(rel))
}

func copyOneWith(ctx context.Context, realRoot string, wtRoot *os.Root, src string, mode CopyMode, trackedSet map[string]bool) (copyResult, error) {
	rel, realSrc, info, result, err := resolveCopySource(realRoot, src)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return copyResult{Path: rel, Action: "missing", Detail: "不是普通文件"}, nil
	}
	var isTracked bool
	if trackedSet != nil {
		isTracked = trackedSet[filepath.ToSlash(rel)]
	} else {
		isTracked, err = trackedContext(ctx, realRoot, rel)
		if err != nil {
			return copyResult{Path: rel, Action: "error", Detail: err.Error()}, err
		}
	}
	if isTracked {
		return copyResult{Path: rel, Action: "tracked", Detail: "已被 git 跟踪，不复制"}, nil
	}
	dest, err := prepareCopyDestination(wtRoot, rel)
	if err != nil {
		return dest.result, err
	}
	if dest.finalSymlink {
		return destinationSymlinkResult(rel)
	}
	if dest.exists {
		return copyResult{Path: rel, Action: "exists", Detail: "目标已存在，未覆盖"}, nil
	}
	fallback := ""
	if mode == CopyModeClone {
		err = cloneFile(dest.root, rel, realSrc, info.Mode().Perm())
		if err == nil {
			return copyResult{Path: rel, Action: "cloned", Detail: "reflink 独立副本"}, nil
		}
		if errors.Is(err, os.ErrExist) {
			return copyResult{Path: rel, Action: "exists", Detail: "目标已存在，未覆盖"}, nil
		}
		if !errors.Is(err, errCloneUnsupported) {
			return copyResult{Path: rel, Action: "error", Detail: err.Error()}, err
		}
		fallback = "克隆复制不可用（" + strings.TrimPrefix(err.Error(), errCloneUnsupported.Error()+"：") + "），已退回普通复制"
	}
	if err := copyRegularFile(dest.root, rel, realSrc, info.Mode().Perm()); err != nil {
		if errors.Is(err, os.ErrExist) {
			return copyResult{Path: rel, Action: "exists", Detail: "目标已存在，未覆盖"}, nil
		}
		return copyResult{Path: rel, Action: "error", Detail: err.Error()}, err
	}
	return copyResult{Path: rel, Action: "copied", Detail: fallback}, nil
}

func copyRegularFile(root *os.Root, rel, realSrc string, mode os.FileMode) error {
	in, err := os.Open(realSrc)
	if err != nil {
		return err
	}
	defer in.Close()
	if mode == 0 {
		mode = 0600
	}
	out, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	}
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = root.Remove(rel)
		return copyErr
	}
	return closeErr
}

func shareOne(realRoot, worktree, src string) (copyResult, error) {
	rel, realSrc, info, result, err := resolveCopySource(realRoot, src)
	if err != nil {
		return result, err
	}
	if !info.IsDir() {
		r := copyResult{Path: rel, Action: "error", Detail: "共享只支持目录"}
		return r, fmt.Errorf("共享 %s 失败：共享只支持目录", rel)
	}
	isTracked, err := trackedTree(realRoot, rel)
	if err != nil {
		return copyResult{Path: rel, Action: "error", Detail: err.Error()}, err
	}
	if isTracked {
		return copyResult{Path: rel, Action: "tracked", Detail: "含已被 git 跟踪的文件，不共享整个目录"}, nil
	}
	dest, err := openCopyDestination(worktree, rel)
	if dest.root != nil {
		defer dest.root.Close()
	}
	if err != nil {
		return dest.result, err
	}
	if dest.finalSymlink {
		target, readErr := readSharedLink(dest.root, rel)
		if readErr == nil && filepath.Clean(target) == filepath.Clean(realSrc) {
			return copyResult{Path: rel, Action: "exists", Detail: "共享软链已存在"}, nil
		}
		return destinationSymlinkResult(rel)
	}
	if dest.exists {
		return copyResult{Path: rel, Action: "exists", Detail: "目标已存在，未覆盖"}, nil
	}
	if err := createSharedLink(dest.root, rel, realSrc); err != nil {
		if errors.Is(err, os.ErrExist) {
			return copyResult{Path: rel, Action: "exists", Detail: "目标已存在，未覆盖"}, nil
		}
		return copyResult{Path: rel, Action: "error", Detail: err.Error()}, err
	}
	return copyResult{Path: rel, Action: "shared", Detail: "软链到主检出；多个工作树共享写入同一目录"}, nil
}

// errCloneUnsupported marks a filesystem/API refusal after the source and a
// new destination were opened successfully. copyOne logs its cause and falls
// back to copyRegularFile; open, read and close failures remain hard errors.
var errCloneUnsupported = errors.New("克隆复制不可用")

var cloneRegularFile = platformCloneRegularFile

// cloneFile runs the platform clone and, when the filesystem refuses it,
// removes whatever the attempt created before copyOne falls back to a plain
// copy. Both platforms can leave a destination behind: darwin's Clonefileat
// creates it before failing, Linux opens it O_EXCL before the ioctl. Without
// that cleanup the fallback's O_EXCL sees os.ErrExist and reports a missing
// file as "already exists" (a success), permanently.
//
// A cleanup that fails is a hard error: the fallback cannot write the file,
// so the initialization must fail instead of reporting success.
func cloneFile(root *os.Root, rel, realSrc string, mode os.FileMode) error {
	err := cloneRegularFile(root, rel, realSrc, mode)
	if err == nil || errors.Is(err, os.ErrExist) || !errors.Is(err, errCloneUnsupported) {
		return err
	}
	if rmErr := root.Remove(rel); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("克隆复制 %s 失败（%v），且无法清理残留目标：%v", rel, err, rmErr)
	}
	return err
}

func gitReadEnv() []string {
	return append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
}

// trackedFilesUnder returns the set of git-tracked slash-separated paths under
// relDir in a single `git ls-files -z` invocation, avoiding one git spawn per
// file when copying large directories.
func trackedFilesUnder(ctx context.Context, repo, relDir string) (map[string]bool, error) {
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--literal-pathspecs", "-C", repo, "ls-files", "-z", "--", filepath.ToSlash(relDir))
	cmd.Env = gitReadEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("检查 %s 下是否有 git 跟踪文件失败：%v", relDir, err)
	}
	set := map[string]bool{}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) > 0 {
			set[string(entry)] = true
		}
	}
	return set, nil
}

// trackedTree reports whether rel itself or anything below it is tracked.
// Sharing such a directory would replace branch-owned content with the main
// checkout's content, so shareOne keeps the original tracked skip instead.
func trackedTree(repo, rel string) (bool, error) {
	cmd := exec.Command("git", "--no-optional-locks", "--literal-pathspecs", "-C", repo, "ls-files", "-z", "--", filepath.ToSlash(rel))
	cmd.Env = gitReadEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("检查 %s 下是否有 git 跟踪文件失败：%v", rel, err)
	}
	return len(out) != 0, nil
}

// trackedContext reports whether rel is tracked by git in repo. An untracked or
// ignored file is exactly what a new worktree lacks and what this feature
// copies. rel is a file name, not a pathspec: ".env[1]" must not match a
// tracked ".env1".
func tracked(repo, rel string) (bool, error) {
	return trackedContext(context.Background(), repo, rel)
}

func trackedContext(ctx context.Context, repo, rel string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--literal-pathspecs", "-C", repo, "ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
	cmd.Env = gitReadEnv()
	out, err := cmd.CombinedOutput()
	if err == nil {
		return strings.TrimSpace(string(out)) != "", nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("检查 %s 是否被 git 跟踪失败：%v", rel, err)
}
