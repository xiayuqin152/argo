package index

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"loom/internal/configfile"
	"loom/internal/gitx"
)

// listing is the set of candidate files of a root, as root-relative paths
// with forward slashes.
type listing struct {
	paths    []string
	blobs    map[string]string // stage-0 regular files, from git ls-files -s
	overflow string            // first candidate excluded by maxFiles
	gitDir   string            // validated repository, empty for a plain walk
}

func isGitRoot(root string) bool {
	hasDotGit, _, _, err := gitx.InspectGitRoot(root)
	return hasDotGit && err == nil
}

// listFiles lists the indexable files under root: "git ls-files" (tracked
// plus untracked-but-not-ignored) when root holds its own valid .git,
// otherwise a directory walk that skips hidden directories, node_modules and
// nested git checkouts (those are roots of their own). Only files with a known
// language are returned. pathspec restricts git listings (nil: all).
func listFiles(ctx context.Context, root string, maxFiles, maxGenerated int, pathspec []string) (listing, error) {
	gitDir, hasDotGit, err := gitx.RootGitDir(ctx, root)
	if err != nil {
		if ctx.Err() != nil {
			return listing{}, ctx.Err()
		}
		var ge *gitx.Error
		if errors.As(err, &ge) && !isNotWorkTreeGitErr(err) {
			return listing{}, err
		}
		return walkPathspec(ctx, root, maxFiles, pathspec)
	}
	if hasDotGit {
		l, err := gitListFiles(ctx, root, gitDir, maxFiles, maxGenerated, pathspec)
		if err == nil {
			l.gitDir = gitDir
			return l, nil
		}
		if !isNotWorkTreeGitErr(err) {
			return listing{}, err
		}
	}
	return walkPathspec(ctx, root, maxFiles, pathspec)
}

func isNotWorkTreeGitErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "not a git repository") ||
		strings.Contains(msg, "must be run in a work tree") ||
		strings.Contains(msg, "invalid gitfile format") ||
		strings.Contains(msg, "no path in gitfile")
}

func hiddenPath(p string) bool {
	return strings.HasPrefix(p, ".") || strings.Contains(p, "/.")
}

func walkPathspec(ctx context.Context, root string, maxFiles int, pathspec []string) (listing, error) {
	if len(pathspec) == 0 {
		return walkFiles(ctx, root, "", maxFiles)
	}
	var out listing
	dirs := checkoutDirs{}
	for _, p := range pathspec {
		// A direct file event bypasses WalkDir's checks on its parents.
		if hiddenPath(p) || skipComponent(p) || dirs.nested(root, path.Dir(p)) != "" {
			continue
		}
		l, err := walkFiles(ctx, root, p, maxFiles-len(out.paths))
		if err != nil {
			return out, err
		}
		out.paths = append(out.paths, l.paths...)
		if l.overflow != "" {
			out.overflow = l.overflow
			break
		}
	}
	return out, nil
}

// Cache the outermost nested checkout for each directory in one batch.
// Git can still list tracked paths inside a nested checkout.
type checkoutDirs map[string]string

func (dirs checkoutDirs) nested(root, dir string) string {
	if dir == "." {
		return ""
	}
	if sub, ok := dirs[dir]; ok {
		return sub
	}
	sub := dirs.nested(root, path.Dir(dir))
	var st syscall.Stat_t
	if sub == "" && syscall.Lstat(filepath.Join(root, filepath.FromSlash(dir), ".git"), &st) == nil {
		sub = dir
	}
	dirs[dir] = sub
	return sub
}

func gitListFiles(ctx context.Context, root, gitDir string, maxFiles, maxGenerated int, pathspec []string) (listing, error) {
	// -t tags each record (H cached, S skip-worktree, ? untracked): files
	// outside a partial checkout's directory set are in the index but not on
	// disk, so they are not candidates.
	args := []string{"-c", "core.quotepath=off", "ls-files", "-s", "-t", "-z", "--cached", "--others", "--exclude-standard"}
	if len(pathspec) > 0 {
		args = append(args, "--")
		for _, p := range pathspec {
			// Literal pathspecs: file names with glob characters must not expand.
			args = append(args, ":(literal)"+p)
		}
	}
	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()
	resolved := gitx.RealPath(root)
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Dir = resolved
	// GIT_OPTIONAL_LOCKS=0 keeps git from refreshing (and locking) the index
	// of the user's checkout while they work in it. LC_ALL=C keeps error
	// classification stable and pinning GIT_DIR + GIT_WORK_TREE prevents climbing
	// to a parent repository even on a TOCTOU .git removal/corruption under paths
	// containing filepath.ListSeparator.
	cmd.Env = append(os.Environ(),
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_DIR="+gitDir,
		"GIT_WORK_TREE="+resolved,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return listing{}, err
	}
	if err := cmd.Start(); err != nil {
		return listing{}, fmt.Errorf("git ls-files: %w", err)
	}
	out := listing{blobs: map[string]string{}}
	seen := map[string]bool{}
	validDir := gitx.NewWorktreeDirCheck(resolved)
	dirs := checkoutDirs{}
	// --cached includes unstaged deletions. Let workers drop them unless
	// they could displace a live file, including a later generated file.
	checkFiles := false
	missing := func(p string) bool {
		if ctx.Err() != nil {
			return false
		}
		info, err := os.Lstat(filepath.Join(resolved, filepath.FromSlash(p)))
		if err == nil && info.Mode().IsRegular() {
			return false
		}
		delete(out.blobs, p)
		return true
	}
	r := bufio.NewReaderSize(stdout, 1<<16)
	var scratch []byte
	for {
		frag, err := r.ReadSlice(0)
		var rec []byte
		if err == bufio.ErrBufferFull {
			scratch = append(scratch[:0], frag...)
			for err == bufio.ErrBufferFull {
				frag, err = r.ReadSlice(0)
				scratch = append(scratch, frag...)
			}
			rec = scratch
		} else {
			rec = frag
		}
		if len(rec) > 0 && rec[len(rec)-1] == 0 {
			rec = rec[:len(rec)-1]
		}
		if len(rec) > 2 && rec[1] == ' ' {
			if rec[0] == 'S' {
				if err != nil {
					break
				}
				continue // skip-worktree: the file is not on disk
			}
			rec = rec[2:]
		}
		pBytes, blobBytes := stagedPathBytes(rec)
		if len(pBytes) > 0 && LangOf(string(pBytes)) != "" {
			p := string(pBytes)
			dir := path.Dir(p)
			if !seen[p] && !skipComponent(p) && validDir(dir) && dirs.nested(resolved, dir) == "" {
				if !checkFiles && len(out.paths)+1 >= maxFiles-maxGenerated {
					out.paths = slices.DeleteFunc(out.paths, missing)
					checkFiles = true
				}
				if checkFiles && missing(p) {
					continue
				}
				seen[p] = true // --cached lists unmerged files once per stage
				if len(out.paths) >= maxFiles {
					out.overflow = p
					cmdCancel()
					break
				}
				out.paths = append(out.paths, p)
				if len(blobBytes) > 0 {
					out.blobs[p] = string(blobBytes)
				}
			}
		}
		if err != nil {
			break
		}
	}
	if out.overflow != "" {
		_ = stdout.Close()
	}
	if err := cmd.Wait(); err != nil && out.overflow == "" {
		if ctx.Err() != nil {
			return listing{}, ctx.Err()
		}
		return listing{}, fmt.Errorf("git ls-files in %s: %v: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	if ctx.Err() != nil {
		return listing{}, ctx.Err()
	}
	return out, nil
}

// skipComponent reports whether a relative path runs through node_modules.
func skipComponent(p string) bool {
	return p == "node_modules" || strings.HasPrefix(p, "node_modules/") || strings.Contains(p, "/node_modules/")
}

func walkFiles(ctx context.Context, root, sub string, maxFiles int) (listing, error) {
	var out listing
	// WalkDir does not descend into a symlinked start (a root under macOS
	// /tmp, or added through a link): walk the directory it names.
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	start := root
	if sub != "" {
		start = filepath.Join(root, filepath.FromSlash(sub))
	}
	errStop := errors.New("stop")
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == start && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return nil // unreadable entries are skipped, not fatal
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := d.Name()
		if d.IsDir() {
			if p == root {
				return nil
			}
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				return fs.SkipDir
			}
			if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
				return fs.SkipDir // nested checkout: indexed as its own root
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasPrefix(name, ".") || LangOf(name) == "" {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		if len(out.paths) >= maxFiles {
			out.overflow = filepath.ToSlash(rel)
			return errStop
		}
		out.paths = append(out.paths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil && err != errStop {
		return listing{}, err
	}
	return out, nil
}

const binarySniff = 8 << 10

// readSource reads a candidate file. ok is false for files that are not
// regular, larger than maxSize, or binary (a NUL byte in the first 8 KiB).
func readSource(path string, maxSize int64) (content []byte, info os.FileInfo, ok bool, err error) {
	return readSourceInto(path, maxSize, nil)
}

func readSourceInto(path string, maxSize int64, buf *[]byte) (content []byte, info os.FileInfo, ok bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			info, _ = os.Lstat(path)
			return nil, info, false, nil
		}
		return nil, nil, false, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, nil, false, err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size > maxSize {
		return nil, info, false, nil
	}
	need := int(size) + 1
	var dst []byte
	if buf != nil && cap(*buf) >= need {
		dst = (*buf)[:need]
	} else {
		dst = make([]byte, need)
		if buf != nil && need <= int(maxSize)+1 {
			*buf = dst
		}
	}
	sniffCap := min(int(size), binarySniff)
	readN := 0
	for readN < sniffCap {
		m, rerr := f.Read(dst[readN:sniffCap])
		readN += m
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, info, false, rerr
		}
		if m == 0 {
			break
		}
	}
	if bytes.IndexByte(dst[:readN], 0) >= 0 {
		return nil, info, false, nil
	}
	for readN < len(dst) {
		m, rerr := f.Read(dst[readN:])
		readN += m
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, info, false, rerr
		}
		if m == 0 {
			break
		}
	}
	if int64(readN) > maxSize {
		return nil, info, false, nil
	}
	if readN == len(dst) {
		// File grew concurrently past initial Stat size; read up to maxSize+1.
		extra, rerr := io.ReadAll(io.LimitReader(f, maxSize+1-int64(readN)))
		if rerr != nil {
			return nil, info, false, rerr
		}
		dst = append(dst[:readN], extra...)
		if int64(len(dst)) > maxSize {
			return nil, info, false, nil
		}
		readN = len(dst)
	}
	sniffEnd := min(readN, binarySniff)
	if sniffEnd > sniffCap && bytes.IndexByte(dst[sniffCap:sniffEnd], 0) >= 0 {
		return nil, info, false, nil
	}
	return dst[:readN], info, true, nil
}

// gitHeadFingerprint identifies the checked-out commit and sparse-checkout
// state of a git root without running git: the HEAD file plus the ref it
// points to (loose ref in the worktree's or the common git dir, else
// packed-refs metadata), and stat metadata of sparse-checkout control files
// when info/sparse-checkout is present. It returns "" for non-git roots.
// Linked worktrees (".git" file with "gitdir:") are supported.
func gitHeadFingerprint(root string) string {
	hasDotGit, gitDir, commonDir, err := gitx.InspectGitRoot(root)
	if !hasDotGit || err != nil {
		return ""
	}
	head, ok := gitx.ReadGitFile(filepath.Join(gitDir, "HEAD"))
	if !ok {
		return ""
	}
	h := strings.TrimRight(string(head), " \t\r\n")
	fp := ""
	ref, ok := strings.CutPrefix(h, "ref:")
	if !ok {
		fp = h // detached HEAD: the commit itself
	} else {
		ref = strings.TrimLeft(ref, " \t")
		if !strings.HasPrefix(ref, "refs/") || strings.ContainsRune(ref, '\\') {
			return ""
		}
		dirs := []string{gitDir}
		if commonDir != "" && commonDir != gitDir {
			dirs = append(dirs, commonDir)
		}
		for _, d := range dirs {
			base := filepath.Clean(d)
			refPath := filepath.Clean(filepath.Join(base, filepath.FromSlash(ref)))
			rel, err := filepath.Rel(base, refPath)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				continue
			}
			if v, ok := gitx.ReadGitFile(refPath); ok {
				fp = h + "@" + strings.TrimSpace(string(v))
				break
			}
		}
		if fp == "" {
			for _, d := range dirs {
				if st, err := os.Stat(filepath.Join(d, "packed-refs")); err == nil {
					fp = fmt.Sprintf("%s@packed:%d:%d", h, st.ModTime().UnixNano(), st.Size())
					break
				}
			}
		}
		if fp == "" {
			fp = h
		}
	}
	if fp == "" {
		return ""
	}
	return fp + sparseCheckoutFingerprint(gitDir, commonDir)
}

func formatFileVersion(v fileVersion) string {
	return fmt.Sprintf("%d:%d:%d:%d:%d", v.dev, v.ino, v.size, v.mtime, v.ctime)
}

func sparseCheckoutFingerprint(gitDir, commonDir string) string {
	st, err := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout"))
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("|sparse:")
	b.WriteString(formatFileVersion(versionOf(st)))
	wtSt, wtErr := os.Stat(filepath.Join(gitDir, "config.worktree"))
	if wtErr == nil {
		b.WriteString("|wtcfg:")
		b.WriteString(formatFileVersion(versionOf(wtSt)))
	}
	cfgDir := gitDir
	if wtErr != nil && commonDir != "" && commonDir != gitDir {
		cfgDir = commonDir
	}
	if cfgSt, err := os.Stat(filepath.Join(cfgDir, "config")); err == nil {
		b.WriteString("|cfg:")
		b.WriteString(formatFileVersion(versionOf(cfgSt)))
	}
	return b.String()
}

// listGenerated lists the indexable files of the git-ignored directories
// include names (WF-12): an entry with a "/" is a root-relative directory,
// one without matches an ignored directory of that name at any depth. Only
// directories git itself reports as ignored are walked (the rest is in the
// ordinary listing already), with walkFiles' skip rules, at most limit files.
// A nil scope requests all included directories.
func listGenerated(ctx context.Context, root, gitDir string, include []string, limit int, scope map[string]bool) (listing, error) {
	args := []string{"ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory"}
	if scope != nil {
		if len(scope) == 0 {
			return listing{}, nil
		}
		args = append(args, "--")
		// An ignored ancestor can be shorter than Git's pathspec prefix.
		// Ask for its top-level tree and narrow the walk to scope below.
		seen := map[string]bool{}
		for p := range scope {
			top, _, _ := strings.Cut(p, "/")
			if !seen[top] {
				seen[top] = true
				args = append(args, ":(literal)"+top)
			}
		}
	}
	// Keep the same repository as the ordinary listing. An operational
	// error here must not turn an existing generated tree into a deletion.
	realRoot := gitx.RealPath(root)
	env := []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + realRoot}
	dirs, err := gitx.RunEnv(ctx, root, env, nil, args...)
	if err != nil {
		return listing{}, err
	}
	hasBare := false
	for _, in := range include {
		if !strings.Contains(in, "/") {
			hasBare = true
			break
		}
	}
	validDir := gitx.NewWorktreeDirCheck(realRoot)
	checkouts := checkoutDirs{}
	// Intersect the notified paths with Git's ignored entries. Either can be
	// the parent: a moved package, an ignored ancestor, or a file inside a
	// partially-tracked generated tree.
	var paths []string
	parents := map[string]bool{}
	for entry := range strings.SplitSeq(string(dirs), "\x00") {
		if entry == "" {
			continue
		}
		rel, isDir := strings.CutSuffix(entry, "/")
		if !isDir {
			// Individual ignored file emitted when an included directory holds
			// a tracked file (e.g. .gitkeep/.gitignore) or ignores contents via *.
			if LangOf(entry) != "" && !hiddenPath(entry) && !skipComponent(entry) &&
				underInclude(include, path.Dir(entry)) && (scope == nil || underPath(scope, entry)) {
				paths = append(paths, entry)
			}
			continue
		}
		if underInclude(include, rel) {
			if scope == nil || underPath(scope, rel) {
				paths = append(paths, rel)
			} else {
				parents[rel] = true
			}
			continue
		}
		// rel is a wholly-ignored directory that may be an ancestor of
		// configured include entries (e.g. .gitignore ignores build/ while
		// include names build/gen-cpp or bare gen-cpp).
		if hiddenPath(rel) || skipComponent(rel) || checkouts.nested(realRoot, rel) != "" {
			continue
		}
		prefix := rel + "/"
		for _, in := range include {
			if !strings.Contains(in, "/") || !strings.HasPrefix(in, prefix) {
				continue
			}
			if underInclude(include, path.Dir(in)) || hiddenPath(in) || skipComponent(in) {
				continue
			}
			if scope == nil || underPath(scope, in) {
				if validDir(in) {
					paths = append(paths, in)
				}
			} else {
				parents[in] = true
			}
		}
		if hasBare {
			if scope == nil || underPath(scope, rel) {
				if err := walkIgnoredBareIncludes(ctx, realRoot, rel, include, &paths); err != nil {
					return listing{}, err
				}
			} else {
				for p := range scope {
					if !strings.HasPrefix(p, prefix) || hiddenPath(p) || skipComponent(p) {
						continue
					}
					if underInclude(include, p) || underInclude(include, path.Dir(p)) {
						paths = append(paths, p)
						continue
					}
					if !validDir(p) || checkouts.nested(realRoot, p) != "" {
						continue
					}
					if err := walkIgnoredBareIncludes(ctx, realRoot, p, include, &paths); err != nil {
						return listing{}, err
					}
				}
			}
		}
	}
	for p := range scope {
		if underPath(parents, p) {
			paths = append(paths, p)
		}
	}
	paths = prunePaths(paths)
	if len(paths) == 0 {
		return listing{}, nil
	}
	return walkPathspec(ctx, root, limit, paths)
}

func walkIgnoredBareIncludes(ctx context.Context, realRoot, startRel string, include []string, out *[]string) error {
	start := filepath.Join(realRoot, filepath.FromSlash(startRel))
	fi, err := os.Lstat(start)
	if err != nil || !fi.IsDir() {
		return nil
	}
	return filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" {
			return fs.SkipDir
		}
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
			return fs.SkipDir
		}
		dRel := startRel
		if p != start {
			dRel = startRel + filepath.ToSlash(strings.TrimPrefix(p, start))
		}
		if includes(include, dRel) {
			*out = append(*out, dRel)
			return fs.SkipDir
		}
		return nil
	})
}

func prunePaths(paths []string) []string {
	if len(paths) <= 1 {
		return paths
	}
	slices.Sort(paths)
	kept := make(map[string]bool, len(paths))
	out := paths[:0]
	for _, p := range paths {
		if underPath(kept, p) {
			continue
		}
		kept[p] = true
		out = append(out, p)
	}
	return out
}

func underPath(paths map[string]bool, p string) bool {
	for ; p != "."; p = path.Dir(p) {
		if paths[p] {
			return true
		}
	}
	return false
}

// Git orders ignored directories by path, WalkDir orders their contents
// by component. Skip a candidate only when both orders place it later.
func afterGeneratedLimit(p, first string) bool {
	for p > first {
		a, rest, _ := strings.Cut(p, "/")
		b, tail, _ := strings.Cut(first, "/")
		if a != b {
			return a > b
		}
		p, first = rest, tail
	}
	return false
}

func includes(include []string, rel string) bool {
	for _, in := range include {
		if strings.Contains(in, "/") {
			if rel == in {
				return true
			}
		} else if path.Base(rel) == in {
			return true
		}
	}
	return false
}

// IncludesGeneratedDir reports whether an ignored, slash-separated directory
// under a root is part of (or an ancestor on the path to) a configured
// generated tree. Its descendants need watches too, even before the first
// source file exists.
func (m *Manager) IncludesGeneratedDir(rel string) bool {
	if rel == "" || rel == "." || hiddenPath(rel) || skipComponent(rel) {
		return false
	}
	return underInclude(m.cfg.include, rel) || ancestorOfInclude(m.cfg.include, rel)
}

func ancestorOfInclude(include []string, rel string) bool {
	prefix := rel + "/"
	for _, in := range include {
		if strings.HasPrefix(in, prefix) {
			return true
		}
	}
	return false
}

func underInclude(include []string, dir string) bool {
	for ; len(include) > 0 && dir != "."; dir = path.Dir(dir) {
		if includes(include, dir) {
			return true
		}
	}
	return false
}

// Ordinary Git listings already cover visible files, including those in
// non-ignored directories with the configured name.
func generatedScope(ctx context.Context, root string, include, paths, dirs []string, visible map[string]bool) (map[string]bool, error) {
	scope := map[string]bool{}
	for _, p := range paths {
		if !visible[p] && underInclude(include, path.Dir(p)) {
			scope[p] = true
		}
	}
	for _, dir := range dirs {
		if scope[dir] {
			continue
		}
		found, err := containsInclude(ctx, root, dir, include)
		if err != nil {
			return nil, err
		}
		if found {
			scope[dir] = true
		}
	}
	return scope, nil
}

// A directory moved into the root can have ignored children with no
// individual events. Probe only that subtree, stopping at the first match.
func containsInclude(ctx context.Context, root, rel string, include []string) (bool, error) {
	// Root-relative entries can only occur beneath their own ancestors.
	search := false
	for _, in := range include {
		if !strings.Contains(in, "/") {
			search = true
		} else if in == rel || strings.HasPrefix(in, rel+"/") {
			return true, nil
		}
	}
	if !search {
		return false, nil
	}
	start := filepath.Join(root, filepath.FromSlash(rel))
	found := false
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" {
			return fs.SkipDir
		}
		if includes(include, rel+filepath.ToSlash(strings.TrimPrefix(p, start))) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

// checkInclude refuses entries that are not plain relative directories.
func checkInclude(include []string) error {
	for _, in := range include {
		c := path.Clean(in)
		if in == "" || c != in || c == "." || path.IsAbs(c) || c == ".." || strings.HasPrefix(c, "../") || strings.ContainsAny(c, "*?[\\") {
			return fmt.Errorf("index.include 里的 %q 不是相对目录（例如 kitex_gen 或 api/gen-cpp，不支持通配符）", in)
		}
	}
	return nil
}

// LoadInclude reads index.include from config.json: a list of git-ignored
// directories to index anyway (WF-12). Missing means none.
func LoadInclude() ([]string, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return nil, err
	}
	raw, ok := cfg["index"]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var v struct {
		Include []string `json:"include"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("config.json 里的 \"index\" 格式不对：%v", err)
	}
	if err := checkInclude(v.Include); err != nil {
		return nil, err
	}
	return v.Include, nil
}
