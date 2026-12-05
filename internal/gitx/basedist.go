package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
		if after := refStamp(repo, base, branch); after == stamp {
			distCache.Lock()
			if len(distCache.m) >= 1024 {
				clear(distCache.m)
			}
			distCache.m[key] = distEntry{stamp: stamp, dist: d}
			distCache.Unlock()
		}
	}
	return d, err
}

func cacheableRefInput(ref string, isBase bool) bool {
	if ref == "" || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "//") {
		return false
	}
	if strings.HasPrefix(ref, "main-worktree/") || strings.HasPrefix(ref, "worktrees/") {
		return false
	}
	if isBase && (ref == "@" || strings.Contains(ref, "@{")) {
		return false
	}
	if !isBase && strings.Contains(ref, "@{") {
		return false
	}
	if strings.Contains(ref, "..") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c <= ' ' || c == 0x7f || c == '~' || c == '^' || c == ':' || c == '\\' {
			return false
		}
	}
	return true
}

func refFilePath(gitDir, common, ref string) string {
	rel := filepath.FromSlash(ref)
	if !strings.Contains(ref, "/") ||
		strings.HasPrefix(ref, "refs/bisect/") ||
		strings.HasPrefix(ref, "refs/worktree/") ||
		strings.HasPrefix(ref, "refs/rewritten/") {
		return filepath.Join(gitDir, rel)
	}
	return filepath.Join(common, rel)
}

func validSymrefTarget(target string) bool {
	if !cacheableRefInput(target, false) || target == "refs/heads/.invalid" {
		return false
	}
	return true
}

func appendRefChainStamp(b *strings.Builder, gitDir, common, startRef string) bool {
	cur := startRef
	var seen [8]string
	for hop := 0; hop < 8; hop++ {
		for k := 0; k < hop; k++ {
			if seen[k] == cur {
				return false
			}
		}
		seen[hop] = cur
		p := refFilePath(gitDir, common, cur)
		linfo, err := os.Lstat(p)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				b.WriteString("-;")
				return true
			}
			return false
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if linfo.IsDir() {
			b.WriteString("-;")
			return true
		}
		if !linfo.Mode().IsRegular() {
			return false
		}
		f, err := os.Open(p)
		if err != nil {
			if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
				b.WriteString("-;")
				return true
			}
			return false
		}
		info, statErr := f.Stat()
		var buf [4097]byte
		n, readErr := io.ReadFull(f, buf[:])
		_ = f.Close()
		if statErr != nil || !info.Mode().IsRegular() {
			return false
		}
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return false
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			fmt.Fprintf(b, "%d/%d/%d/%d;", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano())
		} else {
			fmt.Fprintf(b, "%d/%d;", info.Size(), info.ModTime().UnixNano())
		}
		raw := bytes.TrimSpace(buf[:n])
		if !bytes.HasPrefix(raw, []byte("ref:")) {
			return true
		}
		if n > 4096 {
			return false
		}
		target := strings.TrimSpace(string(raw[len("ref:"):]))
		if !validSymrefTarget(target) {
			return false
		}
		b.WriteString("->")
		b.WriteString(target)
		b.WriteByte(';')
		cur = target
	}
	return false
}

// refStamp is the inode, size and mtime of every file that can hold base or branch
// in repo's git/common directories (following symbolic refs); "" when the directory
// cannot be found, uses reftable, or names a dynamic revision expression (never cached).
func refStamp(repo, base, branch string) string {
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return ""
	}
	if !cacheableRefInput(base, true) || !cacheableRefInput(branch, false) {
		return ""
	}
	gitDir, common, ok := Dirs(repo)
	if !ok {
		return ""
	}
	if _, err := os.Stat(filepath.Join(common, "reftable")); err == nil {
		return ""
	}
	if gitDir != common {
		if _, err := os.Stat(filepath.Join(gitDir, "reftable")); err == nil {
			return ""
		}
	}
	var b strings.Builder
	packedPath := filepath.Join(common, "packed-refs")
	if pinfo, err := os.Lstat(packedPath); err != nil {
		if !os.IsNotExist(err) {
			return ""
		}
		b.WriteString("-;")
	} else if pinfo.Mode()&os.ModeSymlink != 0 || pinfo.IsDir() {
		return ""
	} else if st, ok := pinfo.Sys().(*syscall.Stat_t); ok {
		fmt.Fprintf(&b, "%d/%d/%d/%d;", st.Dev, st.Ino, pinfo.Size(), pinfo.ModTime().UnixNano())
	} else {
		fmt.Fprintf(&b, "%d/%d;", pinfo.Size(), pinfo.ModTime().UnixNano())
	}

	var refs []string
	refs = append(refs, "refs/heads/"+branch)
	if strings.HasPrefix(base, "refs/") {
		refs = append(refs, base)
	} else {
		// rev-parse's lookup order for a short name (gitrevisions(7)).
		refs = append(refs, base, "refs/"+base, "refs/tags/"+base, "refs/heads/"+base, "refs/remotes/"+base, "refs/remotes/"+base+"/HEAD")
	}
	for _, r := range refs {
		if !appendRefChainStamp(&b, gitDir, common, r) {
			return ""
		}
	}
	return b.String()
}
