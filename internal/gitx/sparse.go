package gitx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// Sparse worktrees (2026-11). A linked worktree can be created with only a
// chosen set of repository-relative directories on disk: git's cone-mode
// sparse checkout keeps the index complete (entries outside the set carry the
// skip-worktree bit), so `git status`, `git diff` and commits see the whole
// tree while the working tree holds only the set. Both Argo worktree creation
// paths — the page's workspace tasks and loomd's background tasks — use
// AddWorktree, so there is one implementation, one validation and one
// failure behaviour.

// ErrSparseInvalid marks a directory set a client must fix.
var ErrSparseInvalid = errors.New("稀疏检出目录不合法")

// ValidateSparseDirs checks a sparse directory set for repo and returns the
// cleaned, de-duplicated list. Entries are repository-relative paths: empty
// entries, absolute paths, "." , ".." anywhere, .git components, git's
// cone-mode pattern characters and symlinks resolving outside the repository
// are refused. A missing path is kept: it may exist in the branch being
// checked out (the working tree of repo is not that branch).
func ValidateSparseDirs(repo string, dirs []string) ([]string, error) {
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return nil, fmt.Errorf("%w：无法解析仓库 %s：%v", ErrSparseInvalid, repo, err)
	}
	var out []string
	seen := map[string]bool{}
	for _, raw := range dirs {
		p := strings.TrimSpace(raw)
		switch {
		case p == "":
			return nil, fmt.Errorf("%w：目录不能为空", ErrSparseInvalid)
		case strings.ContainsAny(p, "\x00\r\n"):
			return nil, fmt.Errorf("%w：%q 含控制字符", ErrSparseInvalid, raw)
		case filepath.IsAbs(p):
			return nil, fmt.Errorf("%w：%q 是绝对路径，需要仓库相对路径", ErrSparseInvalid, p)
		}
		slashed := filepath.ToSlash(p)
		for _, comp := range strings.Split(slashed, "/") {
			if comp == ".." {
				return nil, fmt.Errorf("%w：%q 含 ..，不能指向仓库外", ErrSparseInvalid, raw)
			}
		}
		p = path.Clean(slashed)
		switch {
		case p == ".":
			return nil, fmt.Errorf("%w：%q 是仓库根目录；完整检出请不选目录集", ErrSparseInvalid, raw)
		case hasGitComponent(p):
			return nil, fmt.Errorf("%w：%q 不能包含 .git", ErrSparseInvalid, raw)
		case strings.ContainsAny(p, `*?[]\`) || strings.HasPrefix(p, "!"):
			// Cone mode interprets these as a pattern instead of one literal
			// directory and refuses them without --skip-checks; a set that
			// silently widened to other directories would be worse.
			return nil, fmt.Errorf("%w：%q 含稀疏模式保留字符（* ? [ ] \\ 或以 ! 开头）", ErrSparseInvalid, raw)
		}
		if err := sparseInsideRepo(realRepo, p); err != nil {
			return nil, err
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// hasGitComponent reports whether the relative path runs through .git.
func hasGitComponent(p string) bool {
	for _, comp := range strings.Split(p, "/") {
		if comp == ".git" {
			return true
		}
	}
	return false
}

// sparseInsideRepo refuses a relative path that resolves outside repo through
// a symlink. Every existing component along the way is resolved; a component
// that does not exist ends the walk (nothing below it can escape). A dangling
// link is judged by its target, which also decides that case.
func sparseInsideRepo(realRepo, rel string) error {
	cur := realRepo
	for _, comp := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, comp)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%w：%q 无法解析：%v", ErrSparseInvalid, rel, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(cur)
		if err != nil {
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return fmt.Errorf("%w：%q 的软链无法读取：%v", ErrSparseInvalid, rel, rerr)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			if !insidePath(realRepo, filepath.Clean(target)) {
				return fmt.Errorf("%w：%q 通过软链指向仓库外（%s）", ErrSparseInvalid, rel, target)
			}
			return nil
		}
		if !insidePath(realRepo, real) {
			return fmt.Errorf("%w：%q 通过软链指向仓库外（%s）", ErrSparseInvalid, rel, real)
		}
		cur = real
	}
	return nil
}

func insidePath(repo, p string) bool {
	return p == repo || strings.HasPrefix(p, repo+string(filepath.Separator))
}

// AddWorktree adds a linked worktree of repo at dest. args are the arguments
// of `git worktree add` after the subcommand; they name dest and the branch
// or commit. dirs, when non-empty, makes it a partial checkout: the worktree
// is added without a checkout, the cone-mode sparse set is written, and only
// then is the checkout materialised.
func AddWorktree(ctx context.Context, repo, dest string, args, dirs []string) error {
	_, err := AddWorktreeID(ctx, repo, dest, args, dirs)
	return err
}

// AddWorktreeID is AddWorktree returning a non-empty identity for the checkout
// this call created, including when a later sparse step fails so the caller
// only rolls back its own checkout.
func AddWorktreeID(ctx context.Context, repo, dest string, args, dirs []string) (string, error) {
	// Reserve and pin the empty directory across Git's post-checkout hook.
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(dest, 0777); err != nil {
		return "", err
	}
	dir, err := os.Open(dest)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	owned, err := dir.Stat()
	if err != nil {
		return "", err
	}
	add := []string{"worktree", "add"}
	if len(dirs) > 0 {
		add = append(add, "--no-checkout")
	}
	_, err = Run(ctx, repo, nil, append(add, args...)...)
	current, statErr := os.Lstat(dest)
	if statErr != nil || !os.SameFile(owned, current) {
		return "", errors.Join(err, statErr, fmt.Errorf("创建期间工作树目录已变化：%s", dest))
	}
	if err != nil {
		// Only the empty reservation is ours after a failed add.
		return "", errors.Join(err, os.Remove(dest))
	}
	id, err := WorktreeID(dest)
	if err != nil || len(dirs) == 0 {
		return id, err
	}
	if _, err := Run(ctx, dest, nil, append([]string{"sparse-checkout", "set", "--cone", "--"}, dirs...)...); err != nil {
		return id, fmt.Errorf("设置稀疏检出失败：%w", err)
	}
	if err := CheckWorktreeID(dest, id); err != nil {
		return "", err
	}
	if _, err := Run(ctx, dest, nil, "checkout"); err != nil {
		return id, fmt.Errorf("检出稀疏目录失败：%w", err)
	}
	if err := CheckWorktreeID(dest, id); err != nil {
		return "", err
	}
	return id, nil
}

// SparseDirs reports the directory set of a sparse worktree, nil for a full
// checkout. A worktree without an active sparse checkout answers without
// running git, so a caller may read this for every checkout it lists.
func SparseDirs(ctx context.Context, dir string) ([]string, error) {
	gitDir, commonDir, err := worktreeGitDirs(dir)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if fi.Size() == 0 {
		return nil, nil
	}
	if sparseCheckoutExplicitlyDisabled(gitDir, commonDir) {
		return nil, nil
	}
	out, err := Run(ctx, dir, nil, "sparse-checkout", "list")
	if err != nil {
		var ge *Error
		if errors.As(err, &ge) && strings.Contains(ge.Stderr, "this worktree is not sparse") {
			return nil, nil
		}
		return nil, err
	}
	var dirs []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			dirs = append(dirs, line)
		}
	}
	return dirs, nil
}

const maxGitConfigBytes = 1 << 20 // 1 MiB

type sparseConfigState struct {
	hasSparse      bool
	sparse         bool
	hasWorktreeCfg bool
	worktreeCfg    bool
}

// sparseCheckoutExplicitlyDisabled reports whether repo/worktree config
// unambiguously sets core.sparseCheckout=false when no Git environment
// overrides are present. Any ambiguity (unset, include/includeIf, syntax
// error, or unreadable file) returns false so the caller falls back to git.
func sparseCheckoutExplicitlyDisabled(gitDir, commonDir string) bool {
	if !branchBaseEnvClean() {
		return false
	}
	var st sparseConfigState
	commonCfg, err := readGitConfigFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return false
	}
	if !parseSparseConfig(commonCfg, &st) {
		return false
	}
	if st.worktreeCfg {
		wtCfg, err := readGitConfigFile(filepath.Join(gitDir, "config.worktree"))
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return false
			}
		} else if !parseSparseConfig(wtCfg, &st) {
			return false
		}
	}
	return st.hasSparse && !st.sparse
}

func readGitConfigFile(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular git config file", p)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxGitConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxGitConfigBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", p, maxGitConfigBytes)
	}
	return b, nil
}

func parseSparseConfig(data []byte, st *sparseConfigState) bool {
	text := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	inSection := false
	curSection := ""
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimLeft(strings.TrimSuffix(rawLine, "\r"), " \t")
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			sec, hasSub, ok := parseGitConfigSection(line)
			if !ok || sec == "include" || sec == "includeif" {
				return false
			}
			inSection = true
			if !hasSub && (sec == "core" || sec == "extensions") {
				curSection = sec
			} else {
				curSection = ""
			}
			continue
		}
		if !inSection || !isASCIIAlpha(line[0]) {
			return false
		}
		i := 1
		for i < len(line) && isGitConfigNameChar(line[i]) {
			i++
		}
		key := strings.ToLower(line[:i])
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		var val string
		switch {
		case i >= len(line) || line[i] == '#' || line[i] == ';':
			val = "true"
		case line[i] == '=':
			var ok bool
			val, ok = parseGitConfigValue(line[i+1:])
			if !ok {
				return false
			}
		default:
			return false
		}
		if curSection == "core" && key == "sparsecheckout" {
			b, ok := parseGitBool(val)
			if !ok {
				return false
			}
			st.hasSparse = true
			st.sparse = b
		} else if curSection == "extensions" && key == "worktreeconfig" {
			b, ok := parseGitBool(val)
			if !ok {
				return false
			}
			st.hasWorktreeCfg = true
			st.worktreeCfg = b
		}
	}
	return true
}

func parseGitConfigSection(line string) (section string, hasSubsection, ok bool) {
	i := 1
	for i < len(line) && isGitConfigNameChar(line[i]) {
		i++
	}
	if i == 1 || i >= len(line) {
		return "", false, false
	}
	section = strings.ToLower(line[1:i])
	switch line[i] {
	case ']':
		i++
	case ' ', '\t':
		for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= len(line) || line[i] != '"' {
			return "", false, false
		}
		hasSubsection = true
		i++
		closed := false
		for i < len(line) {
			if line[i] == '\\' {
				if i+1 >= len(line) {
					return "", false, false
				}
				i += 2
				continue
			}
			if line[i] == '"' {
				closed = true
				i++
				break
			}
			i++
		}
		if !closed || i >= len(line) || line[i] != ']' {
			return "", false, false
		}
		i++
	case '.':
		hasSubsection = true
		i++
		start := i
		for i < len(line) && line[i] != ']' {
			if !isGitConfigNameChar(line[i]) && line[i] != '.' {
				return "", false, false
			}
			i++
		}
		if i == start || i >= len(line) {
			return "", false, false
		}
		i++
	default:
		return "", false, false
	}
	rest := strings.TrimLeft(line[i:], " \t")
	if rest != "" && rest[0] != '#' && rest[0] != ';' {
		return "", false, false
	}
	return section, hasSubsection, true
}

func parseGitConfigValue(s string) (string, bool) {
	s = strings.TrimLeft(s, " \t")
	var out strings.Builder
	var pending strings.Builder
	inQuote := false
	started := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			switch c {
			case '"':
				inQuote = false
			case '\\':
				if i+1 >= len(s) {
					return "", false
				}
				i++
				b, ok := gitConfigEscape(s[i])
				if !ok {
					return "", false
				}
				out.WriteByte(b)
			default:
				out.WriteByte(c)
			}
			continue
		}
		switch c {
		case '#', ';':
			return out.String(), true
		case '"':
			if pending.Len() > 0 {
				out.WriteString(pending.String())
				pending.Reset()
			}
			started = true
			inQuote = true
		case '\\':
			if i+1 >= len(s) {
				return "", false
			}
			if pending.Len() > 0 {
				out.WriteString(pending.String())
				pending.Reset()
			}
			i++
			b, ok := gitConfigEscape(s[i])
			if !ok {
				return "", false
			}
			started = true
			out.WriteByte(b)
		case ' ', '\t':
			if started {
				pending.WriteByte(c)
			}
		default:
			if pending.Len() > 0 {
				out.WriteString(pending.String())
				pending.Reset()
			}
			started = true
			out.WriteByte(c)
		}
	}
	if inQuote {
		return "", false
	}
	return out.String(), true
}

func gitConfigEscape(c byte) (byte, bool) {
	switch c {
	case '\\':
		return '\\', true
	case '"':
		return '"', true
	case 'n':
		return '\n', true
	case 't':
		return '\t', true
	case 'b':
		return '\b', true
	default:
		return 0, false
	}
}

func parseGitBool(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "true", "yes", "on", "1":
		return true, true
	case "false", "no", "off", "0", "":
		return false, true
	default:
		return false, false
	}
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isGitConfigNameChar(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '-'
}

// worktreeGitDirs returns the private git directory and common git directory
// of the work tree containing dir: dir itself when it is a work tree's top
// level, else the nearest enclosing one. A linked worktree's .git is a
// "gitdir: <path>" file, and its commondir points to the shared repository.
func worktreeGitDirs(dir string) (gitDir, commonDir string, err error) {
	cur := filepath.Clean(dir)
	for {
		dot := filepath.Join(cur, ".git")
		if fi, err := os.Lstat(dot); err == nil {
			if fi.IsDir() {
				gitDir = dot
			} else {
				b, err := ReadGitFileWithError(dot)
				if err != nil {
					return "", "", err
				}
				var ok bool
				gitDir, ok = ParseGitFile(cur, b)
				if !ok {
					return "", "", fmt.Errorf("%s 不是 git 工作树", dir)
				}
			}
			commonDir = gitDir
			cp := filepath.Join(gitDir, "commondir")
			if _, err := os.Lstat(cp); err == nil {
				raw, err := ReadGitFileWithError(cp)
				if err != nil {
					return "", "", err
				}
				var ok bool
				commonDir, _, ok = ParseGitPath(gitDir, raw, "")
				if !ok {
					return "", "", fmt.Errorf("%s 不是 git 工作树", dir)
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				return "", "", err
			}
			return gitDir, commonDir, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", fmt.Errorf("%s 不是 git 工作树", dir)
		}
		cur = parent
	}
}
