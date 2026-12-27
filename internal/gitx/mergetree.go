package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// ErrMergeTreeUnsupported is a git older than 2.38, which has no
// `merge-tree --write-tree`; callers report that instead of merging for real.
var ErrMergeTreeUnsupported = errors.New("merge-tree --write-tree needs git 2.38 or newer")

var gitVersion = regexp.MustCompile(`git version (\d+)\.(\d+)`)

// mergeTreeOK reports whether `git version` output names a git with
// `merge-tree --write-tree` (2.38+).
func mergeTreeOK(version string) bool {
	m := gitVersion.FindStringSubmatch(version)
	if m == nil {
		return false
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return major > 2 || major == 2 && minor >= 38
}

var versionCache struct {
	sync.Mutex
	text string
	ok   bool
}

// Version is this host's `git version` line. A successful answer is cached
// for the process; a failure is not. The precheck passes the HTTP request's
// cancelable context here, so caching a canceled probe would make every later
// request report merge prediction as unsupported until loomd restarts.
func Version(ctx context.Context) (string, error) {
	versionCache.Lock()
	if versionCache.ok {
		text := versionCache.text
		versionCache.Unlock()
		return text, nil
	}
	versionCache.Unlock()
	out, err := Run(ctx, "", nil, "version")
	text := strings.TrimSpace(string(out))
	if err != nil {
		return text, err
	}
	versionCache.Lock()
	versionCache.text, versionCache.ok = text, true
	versionCache.Unlock()
	return text, nil
}

// MergeTreeSupported reports whether this host's git has
// `merge-tree --write-tree`, with its version line.
func MergeTreeSupported(ctx context.Context) (bool, string, error) {
	version, err := Version(ctx)
	return err == nil && mergeTreeOK(version), version, err
}

// MergeTree reports the files a merge of commits a and b in repo would leave
// conflicted, nil when it merges cleanly. Nothing in the repository changes:
// the work tree and index are never read, and the trees and blobs git writes
// while merging go to a temporary object directory that is removed after.
func MergeTree(ctx context.Context, repo, a, b string) ([]string, error) {
	ok, version, err := MergeTreeSupported(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w（%s）", ErrMergeTreeUnsupported, version)
	}
	var common string
	if os.Getenv("GIT_DIR") == "" && os.Getenv("GIT_COMMON_DIR") == "" {
		if abs, absErr := filepath.Abs(repo); absErr == nil {
			if gitDir, c, ok := Dirs(abs); ok && IsGitDir(gitDir, c) {
				common = c
			}
		}
	}
	if common == "" {
		out, err := Run(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return nil, err
		}
		common = strings.TrimSuffix(string(out), "\n")
	}
	tmp, err := os.MkdirTemp("", "loom-merge-tree-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_OBJECT_DIRECTORY=" + tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(common, "objects")}
	out, err := RunEnv(ctx, repo, env, nil, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", "--end-of-options", a, b)
	if err != nil && ExitCode(err) != 1 {
		return nil, err
	}
	// -z output: the tree id, then each conflicted path, NUL-terminated.
	fields := strings.Split(string(out), "\x00")
	var files []string
	seen := map[string]bool{}
	for _, f := range fields[min(1, len(fields)):] {
		if f != "" && !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	if err != nil && len(files) == 0 {
		return nil, err // exit 1 without a path is not a conflict report
	}
	return files, nil
}

// mergeTreeCache keeps merge-tree answers by repository and commit pair: a
// result changes only when one side's commit changes. The task board
// preflight and the worktree merge precheck share this one cache, so the same
// branch pair is never merged twice in one process. A failed merge is not
// cached.
var mergeTreeCache = struct {
	sync.Mutex
	m map[string][]string
}{m: map[string][]string{}}

// MergeTreeCacheMax bounds the cached answers; the table is reset wholesale
// at the limit (the same policy the task preflight used).
const MergeTreeCacheMax = 1024

// MergeTreeCached is MergeTree with a process-wide cache keyed by repo and
// the two commit ids. The key is order-independent, so either call direction
// shares one answer.
func MergeTreeCached(ctx context.Context, repo, a, b string) ([]string, error) {
	if b < a {
		a, b = b, a
	}
	keyRepo := repo
	if _, common, ok := Dirs(repo); ok && common != "" {
		keyRepo = common
	}
	key := keyRepo + "\x00" + a + "\x00" + b
	mergeTreeCache.Lock()
	files, ok := mergeTreeCache.m[key]
	mergeTreeCache.Unlock()
	if ok {
		return append([]string(nil), files...), nil
	}
	files, err := MergeTree(ctx, repo, a, b)
	if err != nil {
		return nil, err
	}
	stored := append([]string(nil), files...)
	mergeTreeCache.Lock()
	if len(mergeTreeCache.m) >= MergeTreeCacheMax {
		mergeTreeCache.m = map[string][]string{}
	}
	mergeTreeCache.m[key] = stored
	mergeTreeCache.Unlock()
	return files, nil
}
