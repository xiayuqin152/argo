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
	"strings"
	"syscall"

	"loom/internal/configfile"
	"loom/internal/gitx"
)

// listing is the set of candidate files of a root, as root-relative paths
// with forward slashes.
type listing struct {
	paths     []string
	blobs     map[string]string // stage-0 regular files, from git ls-files -s
	truncated bool              // more than maxFiles candidates existed
	usedGit   bool              // true when produced by gitListFiles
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
func listFiles(ctx context.Context, root string, maxFiles int, pathspec []string) (listing, error) {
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
		l, err := gitListFiles(ctx, root, gitDir, maxFiles, pathspec)
		if err == nil {
			l.usedGit = true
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

func walkPathspec(ctx context.Context, root string, maxFiles int, pathspec []string) (listing, error) {
	if len(pathspec) == 0 {
		return walkFiles(ctx, root, "", maxFiles)
	}
	var out listing
	for _, p := range pathspec {
		l, err := walkFiles(ctx, root, p, maxFiles-len(out.paths))
		if err != nil {
			return out, err
		}
		out.paths = append(out.paths, l.paths...)
		out.truncated = out.truncated || l.truncated
	}
	return out, nil
}

func gitListFiles(ctx context.Context, root, gitDir string, maxFiles int, pathspec []string) (listing, error) {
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
			if !seen[p] && !skipComponent(p) {
				seen[p] = true // --cached lists unmerged files once per stage
				if len(out.paths) >= maxFiles {
					out.truncated = true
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
	if out.truncated {
		_ = stdout.Close()
	}
	if err := cmd.Wait(); err != nil && !out.truncated {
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
			out.truncated = true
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

// gitHeadFingerprint identifies the checked-out commit of a git root
// without running git: the HEAD file plus the ref it points to (loose ref
// in the worktree's or the common git dir, else packed-refs metadata). It
// returns "" for non-git roots. Linked worktrees (".git" file with
// "gitdir:") are supported.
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
	ref, ok := strings.CutPrefix(h, "ref:")
	if !ok {
		return h // detached HEAD: the commit itself
	}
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
			return h + "@" + strings.TrimSpace(string(v))
		}
	}
	for _, d := range dirs {
		if st, err := os.Stat(filepath.Join(d, "packed-refs")); err == nil {
			return fmt.Sprintf("%s@packed:%d:%d", h, st.ModTime().UnixNano(), st.Size())
		}
	}
	return h
}

// listGenerated lists the indexable files of the git-ignored directories
// include names (WF-12): an entry with a "/" is a root-relative directory,
// one without matches an ignored directory of that name at any depth. Only
// directories git itself reports as ignored are walked (the rest is in the
// ordinary listing already), with walkFiles' skip rules, at most limit files.
func listGenerated(ctx context.Context, root string, include []string, limit int) (listing, error) {
	var out listing
	if limit <= 0 {
		return out, nil
	}
	for _, dir := range gitx.IgnoredDirs(ctx, root) {
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		if !includes(include, rel) {
			continue
		}
		l, err := walkFiles(ctx, root, rel, limit-len(out.paths))
		if err != nil {
			return out, err
		}
		out.paths = append(out.paths, l.paths...)
		if l.truncated {
			out.truncated = true
			break
		}
	}
	return out, nil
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
