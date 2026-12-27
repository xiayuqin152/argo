package checkpoints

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
	"strconv"
	"strings"

	"loom/internal/apierr"
	"loom/internal/gitx"
	"loom/internal/paths"
)

// busyError explains why a repository is not in a safe state for a snapshot
// or a restore.
type busyError struct{ Reason string }

func (e *busyError) Error() string { return e.Reason }

// gitError is a failed git command, with its stderr.
type gitError struct {
	args   []string
	dir    string
	env    []string // the extra environment (GIT_INDEX_FILE)
	err    error
	stderr string
}

func (e *gitError) Error() string {
	cmd := ""
	if len(e.args) > 0 {
		for _, a := range e.args {
			if !strings.HasPrefix(a, "-") && !strings.Contains(a, "=") {
				cmd = a
				break
			}
		}
	}
	if e.stderr != "" {
		return fmt.Sprintf("git %s: %s", cmd, e.stderr)
	}
	return fmt.Sprintf("git %s: %v", cmd, e.err)
}

func (e *gitError) Unwrap() error { return e.err }

// Code names a refused write (git's own "No space left on device"); the
// error response then says which disk is full (apierr, FT47-02).
func (e *gitError) Code() string { return apierr.DiskCodeInText(e.stderr) }

// Summary keeps only the caller's prefix: git's stderr is the detail.
func (e *gitError) Summary() string { return "" }

// DiskPaths are the private index, the git directory and the repository.
func (e *gitError) DiskPaths() []string { return gitx.WritePaths(e.dir, e.env) }

// git runs one git command in dir. env entries are appended to the process
// environment; the command never prompts, never takes optional locks and
// never touches the user's real index unless the caller passes GIT_INDEX_FILE.
func (s *Service) git(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := s.runGit(ctx, dir, env, stdin, &out, args...)
	return out.Bytes(), err
}

// runGit also lets bounded readers drain a large diff without retaining it.
func (s *Service) runGit(ctx context.Context, dir string, env []string, stdin []byte, stdout io.Writer, args ...string) error {
	runCtx, cancel := context.WithTimeout(ctx, s.gitTimeout)
	defer cancel()
	full := append([]string{"--no-optional-locks"}, args...)
	cmd := exec.CommandContext(runCtx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		} else if cerr := runCtx.Err(); cerr != nil {
			err = cerr
		}
		return &gitError{args: args, dir: dir, env: env, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

// snapshot is one repository's working-tree tree.
type snapshot struct {
	GitDir     string
	CheckoutID string
	// CommonDir is the repository's shared git directory: the same as GitDir
	// for a main checkout, the main repository's .git for a linked worktree.
	// Checkpoint refs live there.
	CommonDir string
	Head      string
	// Branch is `git symbolic-ref -q HEAD` (refs/heads/<name>), or "HEAD"
	// when HEAD is detached.
	Branch string
	Tree   string
	// Index is the tree of the user's real index (the staged content) at the
	// same moment; empty when it could not be read (a concurrent writer or
	// unmerged entries).
	Index    string
	Files    int
	Oversize []string // repo-relative untracked paths left out for size
	// SkippedDirs are the untracked units left out because the untracked
	// total was over the limits; Excluded is every file below them.
	SkippedDirs []SkippedDir
	Excluded    map[string]bool
	// Secrets are untracked files with a secret-like name left out
	// (secretName); Untracked the untracked files recorded, both sorted.
	Secrets   []string
	Untracked []string
}

type snapshotOptions struct {
	allowBusy        bool
	copyIndex        bool
	needIndexTree    bool
	needChangedCount bool
}

// snapshot records the complete working tree in a private temporary index.
// When allowBusy is false, an in-progress merge/rebase/cherry-pick or an
// existing index.lock skips the repository with a *busyError instead of
// waiting for the lock.
func (s *Service) snapshot(ctx context.Context, repo string, allowBusy bool) (snapshot, error) {
	return s.snapshotWith(ctx, repo, allowBusy, true)
}

// snapshotWith's copyIndex chooses whether the temporary index starts as a
// byte copy of the user's real index (the normal, fast path: git only has to
// hash files whose stat data changed) or empty (benchmark/comparison only).
func (s *Service) snapshotWith(ctx context.Context, repo string, allowBusy, copyIndex bool) (snapshot, error) {
	return s.snapshotOpts(ctx, repo, snapshotOptions{
		allowBusy:        allowBusy,
		copyIndex:        copyIndex,
		needIndexTree:    copyIndex,
		needChangedCount: true,
	})
}

func (s *Service) snapshotOpts(ctx context.Context, repo string, opts snapshotOptions) (snapshot, error) {
	var snap snapshot
	if err := ctx.Err(); err != nil {
		return snap, err
	}
	var top, gitDir, commonDir string
	if info, err := os.Stat(repo); err == nil && info.IsDir() {
		if canon := paths.Canonical(repo); canon != "" {
			if wt := gitx.WorkTreeOf(canon); wt != "" {
				dotgit := filepath.Join(wt, ".git")
				if canon != dotgit && !strings.HasPrefix(canon, dotgit+string(filepath.Separator)) {
					if gd, cd, ok := gitx.Dirs(wt); ok && gitx.IsGitDir(gd, cd) {
						top = filepath.Clean(wt)
						gitDir = filepath.Clean(paths.Canonical(gd))
						commonDir = filepath.Clean(paths.Canonical(cd))
					}
				}
			}
		}
	}
	if top == "" || gitDir == "" {
		metaOut, err := s.git(ctx, repo, nil, nil, "rev-parse", "--show-toplevel", "--absolute-git-dir", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			if ctx.Err() != nil {
				return snap, ctx.Err()
			}
			return snap, fmt.Errorf("不是 Git 工作区：%s", repo)
		}
		lines := strings.Split(strings.TrimSuffix(string(metaOut), "\n"), "\n")
		if len(lines) != 3 {
			return snap, fmt.Errorf("不是 Git 工作区：%s", repo)
		}
		for i := range lines {
			lines[i] = strings.TrimSuffix(lines[i], "\r")
		}
		if lines[0] == "" || lines[1] == "" {
			return snap, fmt.Errorf("不是 Git 工作区：%s", repo)
		}
		top = filepath.Clean(lines[0])
		gitDir = filepath.Clean(lines[1])
		if lines[2] != "" {
			commonDir = filepath.Clean(lines[2])
		}
	}
	snap.GitDir = gitDir
	snap.CommonDir = commonDir
	id, err := gitx.WorktreeIDFromDirs(top, gitDir, commonDir)
	if err != nil {
		return snap, err
	}
	snap.CheckoutID = id
	if !opts.allowBusy {
		if reason := gitx.BusyReason(gitDir); reason != "" {
			return snap, &busyError{Reason: reason}
		}
	}
	headOID, branch, err := s.readHead(ctx, top, gitDir, snap.CommonDir)
	if err != nil {
		return snap, err
	}
	snap.Head = headOID
	snap.Branch = branch
	idx, err := s.tempIndex()
	if err != nil {
		return snap, err
	}
	defer os.Remove(idx)
	defer os.Remove(idx + ".lock")
	env := []string{"GIT_INDEX_FILE=" + idx}
	if opts.copyIndex {
		// The seeded copy is the staged content: its tree is recorded before
		// `git add -A` turns the copy into the working tree. Only an exact,
		// unlocked copy (or a repository without an index) counts for
		// snap.Index; when index.lock is observed, snap.Index stays empty
		// while the private index is still seeded so out-of-cone
		// sparse-checkout entries and force-tracked ignored files are never
		// dropped by `git add -A`.
		res, seedErr := seedIndexCause(gitDir, idx)
		switch res {
		case seedCopied, seedMissing:
			if opts.needIndexTree {
				if tree, err := s.gitTextEnv(ctx, top, env, "-c", "core.splitIndex=false", "-c", "index.sparse=false", "write-tree"); err == nil {
					snap.Index = tree
				} else if ctx.Err() != nil {
					return snap, ctx.Err()
				}
			}
		case seedSkipped:
			if !opts.allowBusy {
				if reason := gitx.BusyReason(gitDir); reason != "" {
					return snap, &busyError{Reason: reason}
				}
				var busy *busyError
				if errors.As(seedErr, &busy) {
					return snap, busy
				}
				return snap, fmt.Errorf("读取索引失败：%w", seedErr)
			}
			// opts.allowBusy: never fall back to an empty private index. Git
			// replaces .git/index atomically by renaming index.lock over it,
			// so copying the current index file preserves skip-worktree and
			// force-tracked entries while leaving snap.Index empty.
			if err := copyIndexFile(filepath.Join(gitDir, "index"), idx, true); err != nil {
				return snap, fmt.Errorf("读取索引失败：%w", err)
			}
		}
	}

	excludes, err := s.pickUntracked(ctx, top, nil, &snap)
	if err != nil {
		return snap, err
	}
	// `git add --sparse -A` respects .gitignore for untracked files while
	// leaving core.sparseCheckout active so Git clears CE_SKIP_WORKTREE on
	// present-on-disk out-of-cone tracked edits, admits out-of-cone untracked
	// files, and preserves absent CE_SKIP_WORKTREE entries. Oversize untracked
	// files, secret-like names and skipped directories are excluded by literal
	// pathspec, so their content is never hashed.
	var pathspec bytes.Buffer
	pathspec.WriteString(":/\x00")
	for _, rel := range excludes {
		pathspec.WriteString(":(exclude,literal)")
		pathspec.WriteString(rel)
		pathspec.WriteByte(0)
	}
	if _, err := s.git(ctx, top, env, pathspec.Bytes(), "-c", "core.splitIndex=false", "-c", "index.sparse=false", "add", "--sparse", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return snap, err
	}
	tree, err := s.gitTextEnv(ctx, top, env, "-c", "core.splitIndex=false", "-c", "index.sparse=false", "write-tree")
	if err != nil {
		return snap, err
	}
	snap.Tree = tree
	if opts.needChangedCount {
		snap.Files, err = s.changedCount(ctx, top, env, snap.Head, tree)
		if err != nil {
			return snap, err
		}
	}
	return snap, nil
}

// pickUntracked decides which untracked, not ignored files a snapshot of top
// records and fills snap's Oversize, Secrets, SkippedDirs, Excluded and
// Untracked; excludes are the pathspecs `git add -A` must leave out. Untracked
// is decided against the user's real index (read-only), so only genuinely
// untracked files can be skipped for size; a tracked large file is always
// part of the snapshot. WorktreeIndex uses the same choice, so a comparison
// through it lines up with the snapshot.
func (s *Service) pickUntracked(ctx context.Context, top string, env []string, snap *snapshot) ([]string, error) {
	args := gitx.WithoutHooks("ls-files", "-z", "--others", "--exclude-standard")
	untracked, err := s.git(ctx, top, env, nil, args...)
	if err != nil {
		return nil, err
	}
	var excludes []string
	var rest []untrackedFile
	var restBytes int64
	for _, rel := range splitZ(untracked) {
		if rel == "" || strings.HasSuffix(rel, "/") {
			continue // an embedded repository: git add records only its HEAD
		}
		info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(rel)))
		if err != nil {
			continue // vanished between listing and stat
		}
		if info.Mode().IsRegular() && info.Size() > s.maxFileSize {
			excludes = append(excludes, rel)
			snap.Oversize = append(snap.Oversize, rel)
			continue
		}
		if s.skipSecrets && secretName(rel) {
			excludes = append(excludes, rel)
			snap.Secrets = append(snap.Secrets, rel)
			continue
		}
		f := untrackedFile{rel: rel}
		if info.Mode().IsRegular() {
			f.size = info.Size()
		}
		rest = append(rest, f)
		restBytes += f.size
	}
	sort.Strings(snap.Oversize)
	maxBytes, maxFiles := s.untrackedLimits()
	if restBytes > maxBytes || len(rest) > maxFiles {
		dirs, err := s.git(ctx, top, env, nil, append(args, "--directory")...)
		if err != nil {
			return nil, err
		}
		skipped, files := pickSkippedDirs(rest, splitZ(dirs), maxBytes, maxFiles)
		snap.SkippedDirs = skipped
		snap.Excluded = map[string]bool{}
		for _, rel := range files {
			snap.Excluded[rel] = true
		}
		for _, d := range skipped {
			if !d.Loose {
				excludes = append(excludes, d.Dir)
			}
		}
		for _, rel := range files {
			if !underSkippedDir(rel, skipped) {
				excludes = append(excludes, rel)
			}
		}
	}
	if len(snap.Secrets) > 0 {
		if snap.Excluded == nil {
			snap.Excluded = map[string]bool{}
		}
		for _, rel := range snap.Secrets {
			snap.Excluded[rel] = true
		}
	}
	for _, f := range rest {
		if !snap.Excluded[f.rel] {
			snap.Untracked = append(snap.Untracked, f.rel)
		}
	}
	sort.Strings(snap.Untracked)
	return excludes, nil
}

// untrackedLimits are the untracked totals; a Service built without New
// (the review snapshot, WorktreeCommit) gets the defaults, not zero.
func (s *Service) untrackedLimits() (int64, int) {
	b, n := s.maxUntrackedBytes, s.maxUntrackedFiles
	if b <= 0 {
		b = DefaultMaxUntrackedBytes
	}
	if n <= 0 {
		n = DefaultMaxUntrackedFiles
	}
	return b, n
}

// secretPatterns are base-name patterns of files that usually hold keys or
// credentials. An untracked file matching one is left out of checkpoints:
// once hashed into a checkpoint it would stay in the repository's object
// store (and travel with `push --mirror`) after the user deletes it. A
// tracked file is recorded anyway; committing it was the user's choice.
var secretPatterns = []string{".env", ".env.*", "*.pem", "*.key", "*.p12", "*.pfx",
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*", "*credentials*.json"}

// secretName reports whether rel's base name (case-insensitive) matches a
// secret pattern. The name is matched as data, so a file literally named
// "a[1].key" or "*.pem" is judged by its suffix like any other.
func secretName(rel string) bool {
	base := strings.ToLower(rel[strings.LastIndexByte(rel, '/')+1:])
	for _, p := range secretPatterns {
		if ok, _ := path.Match(p, base); ok {
			return true
		}
	}
	return false
}

type untrackedFile struct {
	rel  string
	size int64
}

// pickSkippedDirs chooses which untracked units to leave out so the rest fits
// maxBytes and maxFiles. A unit is a wholly untracked directory as `git
// ls-files --others --directory` reports it (dirs, with a trailing slash), or
// the loose untracked files directly inside one tracked directory. The
// largest unit by the exceeded measure goes first. It returns the skipped
// units (sorted by Dir) and every file in them.
func pickSkippedDirs(files []untrackedFile, dirs []string, maxBytes int64, maxFiles int) ([]SkippedDir, []string) {
	roots := map[string]bool{}
	for _, d := range dirs {
		if strings.HasSuffix(d, "/") {
			roots[strings.TrimSuffix(d, "/")] = true
		}
	}
	type unit struct {
		SkippedDir
		files []string
	}
	units := map[string]*unit{}
	var totalBytes int64
	for _, f := range files {
		totalBytes += f.size
		key, loose := "", true
		// The outermost wholly untracked directory holding f.
		for i := 0; i < len(f.rel); i++ {
			if f.rel[i] == '/' && roots[f.rel[:i]] {
				key, loose = f.rel[:i], false
				break
			}
		}
		if loose {
			if i := strings.LastIndexByte(f.rel, '/'); i >= 0 {
				key = f.rel[:i]
			}
		}
		id := key
		if loose {
			id = "\x00" + key
		}
		u := units[id]
		if u == nil {
			u = &unit{SkippedDir: SkippedDir{Dir: key, Loose: loose}}
			units[id] = u
		}
		u.Bytes += f.size
		u.Files++
		u.files = append(u.files, f.rel)
	}
	list := make([]*unit, 0, len(units))
	for _, u := range units {
		list = append(list, u)
	}
	totalFiles := len(files)
	var out []SkippedDir
	var skippedFiles []string
	for len(list) > 0 && (totalBytes > maxBytes || totalFiles > maxFiles) {
		byBytes := totalBytes > maxBytes
		sort.Slice(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if byBytes && a.Bytes != b.Bytes {
				return a.Bytes > b.Bytes
			}
			if a.Files != b.Files {
				return a.Files > b.Files
			}
			if a.Bytes != b.Bytes {
				return a.Bytes > b.Bytes
			}
			return a.Dir < b.Dir
		})
		u := list[0]
		list = list[1:]
		totalBytes -= u.Bytes
		totalFiles -= u.Files
		out = append(out, u.SkippedDir)
		skippedFiles = append(skippedFiles, u.files...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir < out[j].Dir })
	sort.Strings(skippedFiles)
	return out, skippedFiles
}

// underSkippedDir reports whether rel lies below a skipped (non-loose)
// directory.
func underSkippedDir(rel string, dirs []SkippedDir) bool {
	for _, d := range dirs {
		if !d.Loose && strings.HasPrefix(rel, d.Dir+"/") {
			return true
		}
	}
	return false
}

// inSkippedUnit reports whether a path is covered by a skipped unit: below
// a skipped directory, or directly inside a loose unit's directory.
func inSkippedUnit(rel string, dirs []SkippedDir) (SkippedDir, bool) {
	parent := ""
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		parent = rel[:i]
	}
	for _, d := range dirs {
		if d.Loose && parent == d.Dir || !d.Loose && strings.HasPrefix(rel, d.Dir+"/") {
			return d, true
		}
	}
	return SkippedDir{}, false
}

// treeDelta counts added, modified (content or type) and deleted paths from
// tree a to tree b.
func (s *Service) treeDelta(ctx context.Context, repo, a, b string) (Delta, error) {
	var d Delta
	if a == b {
		return d, nil
	}
	out, err := s.git(ctx, repo, nil, nil, "diff-tree", "-r", "-z", "--name-status", "--no-renames", a, b)
	if err != nil {
		return d, err
	}
	fields := splitZ(out)
	for i := 0; i+1 < len(fields); i += 2 {
		switch fields[i] {
		case "A":
			d.Added++
		case "D":
			d.Deleted++
		default:
			d.Modified++
		}
	}
	return d, nil
}

// addedBlobBytes estimates the on-disk size of blobs introduced by tree
// relative to base (previous checkpoint tree if available, else HEAD; on an
// unborn first checkpoint, every blob in tree). It inspects only changed blobs
// via diff-tree + cat-file --batch-check instead of walking all 256 loose-object
// fanout directories via `git count-objects -v`.
func (s *Service) addedBlobBytes(ctx context.Context, repo, base, tree string) int64 {
	if tree == "" || base == tree {
		return 0
	}
	var oids []string
	seen := map[string]bool{}
	addOID := func(oid string) {
		if oid == "" || seen[oid] || strings.Trim(oid, "0") == "" {
			return
		}
		seen[oid] = true
		oids = append(oids, oid)
	}
	if base != "" {
		out, err := s.git(ctx, repo, nil, nil, "diff-tree", "-r", "-z", "--no-renames", base, tree)
		if err != nil {
			return 0
		}
		fields := splitZ(out)
		for i := 0; i+1 < len(fields); i += 2 {
			meta := strings.TrimPrefix(fields[i], ":")
			parts := strings.Fields(meta)
			if len(parts) < 5 {
				continue
			}
			dstMode, dstOID, status := parts[1], parts[3], parts[4]
			if status == "D" || dstMode == "000000" || dstMode == "160000" {
				continue
			}
			addOID(dstOID)
		}
	} else {
		out, err := s.git(ctx, repo, nil, nil, "ls-tree", "-r", "-z", tree)
		if err != nil {
			return 0
		}
		for _, rec := range splitZ(out) {
			meta, _, ok := strings.Cut(rec, "\t")
			if !ok {
				continue
			}
			parts := strings.Fields(meta)
			if len(parts) < 3 || parts[1] != "blob" {
				continue
			}
			addOID(parts[2])
		}
	}
	if len(oids) == 0 {
		return 0
	}
	var stdin bytes.Buffer
	for _, oid := range oids {
		stdin.WriteString(oid)
		stdin.WriteByte('\n')
	}
	out, err := s.git(ctx, repo, nil, stdin.Bytes(), "cat-file", "--batch-check=%(objectsize:disk)")
	if err != nil {
		return 0
	}
	var total int64
	for _, line := range strings.Split(string(out), "\n") {
		if n, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64); err == nil && n > 0 {
			total += n
		}
	}
	return total
}

// readHead returns HEAD's commit OID ("" on an unborn branch) and symbolic
// branch ref ("refs/heads/...", or "HEAD" when detached). For simple regular
// <gitDir>/HEAD + loose ref files it avoids spawning git, falling back to
// `rev-parse --verify --quiet HEAD` / `symbolic-ref` for packed-refs, unborn
// branches, symlinks, and Git 2.45+ reftable repos.
func (s *Service) readHead(ctx context.Context, top, gitDir, commonDir string) (headOID, branch string, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	headPath := filepath.Join(gitDir, "HEAD")
	if info, statErr := os.Lstat(headPath); statErr == nil && info.Mode().IsRegular() {
		if raw, readErr := os.ReadFile(headPath); readErr == nil {
			line := strings.TrimSpace(string(raw))
			if isHexOID(line) {
				return line, "HEAD", nil
			}
			if target, ok := strings.CutPrefix(line, "ref:"); ok {
				target = strings.TrimSpace(target)
				if target != "" && !strings.ContainsAny(target, "\r\n") && target != "refs/heads/.invalid" {
					branch = target
					if !strings.Contains(target, "..") && strings.HasPrefix(target, "refs/heads/") {
						refBase := commonDir
						if refBase == "" {
							refBase = gitDir
						}
						refPath := filepath.Join(refBase, filepath.FromSlash(target))
						if rinfo, rerr := os.Lstat(refPath); rerr == nil && rinfo.Mode().IsRegular() {
							if rraw, rerr := os.ReadFile(refPath); rerr == nil {
								oid := strings.TrimSpace(string(rraw))
								if isHexOID(oid) {
									return oid, branch, nil
								}
							}
						}
					}
					if head, gerr := s.gitText(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD"); gerr == nil {
						return head, branch, nil
					} else if ctx.Err() != nil {
						return "", "", ctx.Err()
					}
					return "", branch, nil
				}
			}
		}
	}
	if head, gerr := s.gitText(ctx, top, "rev-parse", "--verify", "--quiet", "HEAD"); gerr == nil {
		headOID = head
	} else if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	branch = s.readHeadBranch(ctx, top, gitDir)
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	return headOID, branch, nil
}

// looseBytes is the size of the repository's loose objects (`git
// count-objects`, which reads only the object directory), or -1.
func (s *Service) looseBytes(ctx context.Context, repo string) int64 {
	out, err := s.git(ctx, repo, nil, nil, "count-objects", "-v")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "size: "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return -1
			}
			return n << 10
		}
	}
	return -1
}

// readHeadBranch returns HEAD's symbolic branch ref (e.g. "refs/heads/main")
// or "HEAD" when detached, reading <gitDir>/HEAD directly when it is a normal
// regular file and falling back to `git symbolic-ref -q HEAD` for symlinks,
// Git 2.45+ reftable stubs, or unreadable/malformed files.
func (s *Service) readHeadBranch(ctx context.Context, top, gitDir string) string {
	headPath := filepath.Join(gitDir, "HEAD")
	if info, err := os.Lstat(headPath); err == nil && info.Mode().IsRegular() {
		if raw, err := os.ReadFile(headPath); err == nil {
			line := strings.TrimSpace(string(raw))
			if target, ok := strings.CutPrefix(line, "ref:"); ok {
				target = strings.TrimSpace(target)
				if target != "" && !strings.ContainsAny(target, "\r\n") && target != "refs/heads/.invalid" {
					return target
				}
			} else if isHexOID(line) {
				return "HEAD"
			}
		}
	}
	if ref, err := s.gitText(ctx, top, "symbolic-ref", "-q", "HEAD"); err == nil && ref != "" {
		return ref
	}
	return "HEAD"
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

// changedCount counts the recorded paths relative to HEAD (all paths on an
// unborn branch).
func (s *Service) changedCount(ctx context.Context, top string, env []string, head, tree string) (int, error) {
	if head == "" {
		out, err := s.git(ctx, top, env, nil, "ls-tree", "-r", "-z", "--name-only", tree)
		if err != nil {
			return 0, err
		}
		return len(splitZ(out)), nil
	}
	out, err := s.git(ctx, top, env, nil, "diff-tree", "-r", "-z", "--name-status", "--no-renames", head, tree)
	if err != nil {
		return 0, err
	}
	return len(splitZ(out)) / 2, nil
}

var commitEnv = []string{
	"GIT_AUTHOR_NAME=Argo Checkpoint", "GIT_AUTHOR_EMAIL=argo-checkpoint@localhost",
	"GIT_COMMITTER_NAME=Argo Checkpoint", "GIT_COMMITTER_EMAIL=argo-checkpoint@localhost",
}

// commit creates one commit for tree, with head as its parent. A non-empty
// index adds the staged tree the way `git stash` does: a commit of the index
// (parent head) becomes the second parent, so the recorded staging area stays
// reachable from the checkpoint ref and survives gc.
func (s *Service) commit(ctx context.Context, repo, tree, head, index, wsID, cpID string) (string, error) {
	var parents []string
	if head != "" {
		parents = append(parents, "-p", head)
	}
	if index != "" {
		args := append([]string{"commit-tree", index}, parents...)
		out, err := s.gitAt(ctx, repo, commitEnv, []byte(fmt.Sprintf("argo checkpoint index %s %s\n", wsID, cpID)), args...)
		if err != nil {
			return "", err
		}
		parents = append(parents, "-p", strings.TrimSpace(string(out)))
	}
	args := append([]string{"commit-tree", tree}, parents...)
	out, err := s.gitAt(ctx, repo, commitEnv, []byte(fmt.Sprintf("argo checkpoint %s %s\n", wsID, cpID)), args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// refPrefix is the private namespace of one workspace's checkpoints. Any ref
// under refs/ is listed by `git log --all` and pushed by `push --mirror`;
// a root ref (outside refs/) is hidden from both but is not a gc root, so
// there is no hidden place that also keeps the objects (docs/api.md v1.31).
func refPrefix(wsID string) string { return "refs/argo/checkpoints/" + wsID + "/" }

func refName(wsID, cpID string) string {
	return refPrefix(wsID) + cpID
}

const compareRef = "compare/current"

// Read only the specified ref store. A symbolic ref may point outside the
// workspace even if it currently resolves to the expected object.
func (s *Service) directRefs(ctx context.Context, common string, names ...string) (map[string]string, error) {
	args := []string{"--git-dir=" + common, "for-each-ref", "--format=%(refname) %(objectname) %(symref)", "--"}
	out, err := s.git(ctx, common, nil, nil, append(args, names...)...)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for line := range strings.Lines(string(out)) {
		ref, rest, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		oid, target, _ := strings.Cut(rest, " ")
		if target != "" {
			return nil, fmt.Errorf("%w：检查点引用 %s 是符号引用", ErrInvalid, ref)
		}
		refs[ref] = oid
	}
	return refs, nil
}

// refDir is where a checkpoint repository's refs can be changed: its shared
// git directory, even after a linked checkout goes away. Never fall back
// to another repository at or above the old working directory.
func refDir(r Repo) string {
	dir := r.CommonDir
	if dir == "" {
		_, dir, _ = gitx.Dirs(r.Path) // records before CommonDir
	}
	if !filepath.IsAbs(dir) || !gitx.IsGitDir(dir, dir) || r.CheckoutID != "" && !gitx.SameRefStore(dir, r.CheckoutID) {
		return ""
	}
	return dir
}

type refStore struct {
	dir, name      string
	id             paths.FileID
	refs, recorded map[string]string // observed and expected tips, respectively
}

// Backup and cleanup must agree on the stores and private names owned by
// the index. Read a shared store once even for several linked checkouts.
func (s *Service) checkpointStores(wsID string, st stateFile, extra ...string) ([]*refStore, error) {
	prefix := refPrefix(wsID)
	dirs := map[[3]string]string{}
	byDir := map[string]*refStore{}
	var stores []*refStore
	var errs []error
	for _, cp := range st.Checkpoints {
		for _, r := range cp.Repos {
			key := [3]string{r.Path, r.CommonDir, r.CheckoutID}
			dir, seen := dirs[key]
			if !seen {
				dir = refDir(r)
				dirs[key] = dir
				if dir == "" {
					errs = append(errs, fmt.Errorf("%w：%s 仓库目录不可用（%s）", ErrUnsafe, r.Name, r.Path))
				}
			}
			if dir == "" {
				continue
			}
			b := byDir[dir]
			if b == nil {
				id, err := paths.StatID(dir)
				if err != nil {
					return nil, err
				}
				refs, err := s.directRefs(context.Background(), dir, append([]string{prefix}, extra...)...)
				if err != nil {
					return nil, fmt.Errorf("%s：%w", r.Name, err)
				}
				b = &refStore{dir: dir, name: r.Name, id: id, refs: refs, recorded: map[string]string{}}
				byDir[dir] = b
				stores = append(stores, b)
			}
			ref := repoRef(wsID, cp.ID, r)
			if !strings.HasPrefix(ref, prefix) || !isHexOID(r.Commit) || b.recorded[ref] != "" && b.recorded[ref] != r.Commit {
				return nil, fmt.Errorf("%w：检查点 %s 的引用无效", ErrInvalid, cp.ID)
			}
			b.recorded[ref] = r.Commit
		}
	}
	return stores, errors.Join(errs...)
}

// refGit runs a ref command in dir; a git directory is addressed explicitly
// so it works without any work tree.
func (s *Service) refGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if !filepath.IsAbs(dir) {
		return nil, ErrNotFound
	}
	if !isGitDir(dir) {
		dir = refDir(Repo{Path: dir})
	}
	if dir == "" {
		return nil, ErrNotFound
	}
	return s.git(ctx, dir, nil, nil, append([]string{"--git-dir=" + dir}, args...)...)
}

// gitAt is git in dir, which may be a work tree or a bare git directory (a
// removed worktree's records only have the shared git directory left).
func (s *Service) gitAt(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	if isGitDir(dir) {
		args = append([]string{"--git-dir=" + dir}, args...)
	}
	return s.git(ctx, dir, env, stdin, args...)
}

func isGitDir(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "objects"))
	return err == nil
}

type refDeleteError struct {
	ref string
	err error
}

// deleteRefs uses the direct refs captured in the plan, including on
// fallback when only some are locked. A new tip must survive either path.
func (s *Service) deleteRefs(ctx context.Context, dir string, refs map[string]string) []refDeleteError {
	if len(refs) > 1 {
		var buf bytes.Buffer
		for ref, oid := range refs {
			fmt.Fprintf(&buf, "delete %s\x00%s\x00", ref, oid)
		}
		if _, err := s.git(ctx, dir, nil, buf.Bytes(), "--git-dir="+dir, "update-ref", "--no-deref", "--stdin", "-z"); err == nil {
			return nil
		}
	}
	var errs []refDeleteError
	for ref, oid := range refs {
		if _, err := s.git(ctx, dir, nil, nil, "--git-dir="+dir, "update-ref", "--no-deref", "-d", ref, oid); err != nil {
			errs = append(errs, refDeleteError{ref: ref, err: err})
		}
	}
	return errs
}

func (s *Service) listRefs(ctx context.Context, dir, wsID string) ([]string, error) {
	out, err := s.refGit(ctx, dir, "for-each-ref", "--format=%(refname)", refPrefix(wsID))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}

const indexLockBusyReason = "index.lock 存在，另一个 git 操作正在进行"

// seedIndex copies the user's real index bytes into the private temporary
// index. `git add -A` then only has to hash paths whose stat cache changed
// and preserves out-of-cone sparse-checkout entries and force-tracked ignored
// files that do not reappear from an empty index. The real index is only read.
// A missing index (new repository) returns seedMissing; a concurrent index.lock
// or read failure removes dest and returns seedSkipped so callers never trust
// it for snap.Index or fall back to an empty private index silently.
type seedResult int

const (
	seedCopied  seedResult = iota // dest is a byte copy of the real index
	seedMissing                   // the repository has no index file
	seedSkipped                   // locked or unreadable: dest was not seeded
)

func seedIndex(gitDir, dest string) seedResult {
	res, _ := seedIndexCause(gitDir, dest)
	return res
}

func seedIndexCause(gitDir, dest string) (seedResult, error) {
	if _, err := os.Lstat(filepath.Join(gitDir, "index.lock")); err == nil {
		return seedSkipped, &busyError{Reason: indexLockBusyReason} // a writer owns it now; do not race a torn read
	}
	src, err := os.Open(filepath.Join(gitDir, "index"))
	if errors.Is(err, os.ErrNotExist) {
		return seedMissing, nil
	}
	if err != nil {
		return seedSkipped, err
	}
	defer src.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return seedSkipped, err
	}
	_, copyErr := io.Copy(out, src)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		os.Remove(dest)
		return seedSkipped, errors.Join(copyErr, closeErr)
	}
	// A writer that took the lock while the bytes were copied may have
	// renamed a new index in place; the copy is still one complete file,
	// but only an unlocked index at the end proves nobody was mid-write.
	if _, err := os.Lstat(filepath.Join(gitDir, "index.lock")); err == nil {
		os.Remove(dest)
		return seedSkipped, &busyError{Reason: indexLockBusyReason}
	}
	// git trusts an entry's stat data only when the entry is older than the
	// index file; an entry written in the same timestamp tick as the index
	// is "racily clean" and gets its content rehashed. A fresh copy would be
	// newer than every entry and turn a same-size edit made in that tick
	// into "unchanged", so the copy keeps the real index's mtime.
	if err := keepIndexTime(src, dest); err != nil {
		os.Remove(dest)
		return seedSkipped, err
	}
	return seedCopied, nil
}

// keepIndexTime gives the copy dest the modification time of the index src
// (seedIndex, WorktreeIndex: see seedIndex for why).
func keepIndexTime(src *os.File, dest string) error {
	info, err := src.Stat()
	if err != nil {
		return err
	}
	return os.Chtimes(dest, info.ModTime(), info.ModTime())
}

// tempIndex creates a private index path outside every work tree.
func (s *Service) tempIndex() (string, error) {
	dir, err := s.dir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "tmp")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "index-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	// git requires to create the index itself.
	if err := os.Remove(name); err != nil {
		return "", err
	}
	return name, nil
}

func (s *Service) gitText(ctx context.Context, dir string, args ...string) (string, error) {
	return s.gitTextEnv(ctx, dir, nil, args...)
}

func (s *Service) gitTextEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	out, err := s.git(ctx, dir, env, nil, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func splitZ(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	parts := bytes.Split(b, []byte{0})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, string(p))
		}
	}
	return out
}
