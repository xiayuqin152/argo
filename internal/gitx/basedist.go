package gitx

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// FT30-03: a task worktree's branch has no upstream, so git status's
// ahead/behind stay 0; what matters is how far it is from the base it was
// made from. Only local refs are compared: nothing is fetched.

// Distance is how far branch is from base: Behind counts the commits base
// has that branch lacks, Ahead the branch's own.
type Distance struct {
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`
}

type distEntry struct {
	stamp string
	dist  Distance
	err   error
}

// distCache keeps one answer per (repo, base, branch) until a file that can
// move one of the two refs changes: their loose ref files and packed-refs.
// Task cards are built for every Agent snapshot; this keeps that stat-only.
var distCache = struct {
	sync.Mutex
	m map[string]distEntry
}{m: map[string]distEntry{}}

// BaseDistance compares the local branch with base (a branch, remote-tracking
// branch, tag, full ref or commit) in the repository at repo.
func BaseDistance(ctx context.Context, repo, base, branch string) (Distance, error) {
	key := repo + "\x00" + base + "\x00" + branch
	stamp := refStamp(repo, base, branch)
	distCache.Lock()
	e, ok := distCache.m[key]
	distCache.Unlock()
	if ok && stamp != "" && e.stamp == stamp {
		return e.dist, e.err
	}
	var d Distance
	out, err := Run(ctx, repo, nil, "rev-list", "--left-right", "--count", "--end-of-options", base+"...refs/heads/"+branch)
	if err == nil {
		f := strings.Fields(string(out))
		if len(f) == 2 {
			d.Behind, _ = strconv.Atoi(f[0])
			d.Ahead, _ = strconv.Atoi(f[1])
		} else {
			err = fmt.Errorf("git rev-list：无法解析 %q", out)
		}
	}
	// A timed-out or failed read is not a permanent answer to keep.
	if err == nil && ctx.Err() == nil && stamp != "" {
		distCache.Lock()
		if len(distCache.m) >= 1024 {
			clear(distCache.m)
		}
		distCache.m[key] = distEntry{stamp: stamp, dist: d}
		distCache.Unlock()
	}
	return d, err
}

// refStamp is the inode, size and mtime of every file that can hold base or branch
// in repo's common directory; "" when the directory cannot be found or uses reftable (never
// cached).
func refStamp(repo, base, branch string) string {
	_, common, ok := Dirs(repo)
	if !ok {
		return ""
	}
	if _, err := os.Stat(filepath.Join(common, "reftable")); err == nil {
		return ""
	}
	files := []string{"packed-refs", "refs/heads/" + branch}
	if strings.HasPrefix(base, "refs/") {
		files = append(files, base)
	} else {
		// rev-parse's lookup order for a short name (gitrevisions(7)).
		files = append(files, base, "refs/"+base, "refs/tags/"+base, "refs/heads/"+base, "refs/remotes/"+base, "refs/remotes/"+base+"/HEAD")
	}
	var b strings.Builder
	for _, f := range files {
		info, err := os.Stat(filepath.Join(common, filepath.FromSlash(f)))
		if err != nil || info.IsDir() {
			b.WriteString("-;")
			continue
		}
		// git replaces a ref by rename: a new inode even within one mtime tick.
		fmt.Fprintf(&b, "%d/%d/%d;", info.Sys().(*syscall.Stat_t).Ino, info.Size(), info.ModTime().UnixNano())
	}
	return b.String()
}
