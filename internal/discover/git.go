package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// GitHead is the HEAD state of one checkout.
type GitHead struct {
	Branch   string `json:"branch"`           // branch name ("feat/x"); "" when detached
	Detached bool   `json:"detached"`         // HEAD holds a commit id
	Commit   string `json:"commit,omitempty"` // abbreviated commit id when detached
}

// GitInfo reads HEAD of each path concurrently (at most 16 at a time) without
// starting git: <path>/.git/HEAD, or HEAD in the git dir named by a .git file
// (worktrees, submodules). Paths that are not checkouts or whose HEAD cannot
// be read are absent from the result.
func GitInfo(paths []string) map[string]GitHead {
	out := make(map[string]GitHead, len(paths))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for _, p := range paths {
		wg.Add(1)
		sem <- struct{}{}
		go func(p string) {
			defer wg.Done()
			defer func() { <-sem }()
			h, err := ReadHead(p)
			if err != nil {
				return
			}
			mu.Lock()
			out[p] = h
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return out
}

// ReadHead reads HEAD of the checkout at dir.
func ReadHead(dir string) (GitHead, error) {
	gd, err := gitDir(dir)
	if err != nil {
		return GitHead{}, err
	}
	return readHeadFromGitDir(gd, dir)
}

func readHeadFromGitDir(gd, dir string) (GitHead, error) {
	b, err := os.ReadFile(filepath.Join(gd, "HEAD"))
	if err != nil {
		return GitHead{}, err
	}
	s := strings.TrimSpace(string(b))
	if ref, ok := strings.CutPrefix(s, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		if br, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return GitHead{Branch: br}, nil
		}
		return GitHead{Branch: strings.TrimPrefix(ref, "refs/")}, nil
	}
	if isHex(s) && (len(s) == 40 || len(s) == 64) {
		return GitHead{Detached: true, Commit: s[:8]}, nil
	}
	return GitHead{}, fmt.Errorf("无法解析 HEAD: %s", dir)
}

// gitDir returns the git directory of the checkout at dir.
func gitDir(dir string) (string, error) {
	dotGit := filepath.Join(dir, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return dotGit, nil
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s", ErrNotCheckout, dir)
	}
	return gitDirFromFile(dir)
}

// gitDirFromFile parses <dir>/.git as a "gitdir: <path>" file; a relative
// path is relative to dir. The target must be an existing directory.
func gitDirFromFile(dir string) (string, error) {
	f, err := os.Open(filepath.Join(dir, ".git"))
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, 4096) // a gitdir line is a single path
	n, err := f.Read(buf)
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(buf[:n]), "\n")
	target, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	target = strings.TrimSpace(target)
	if !ok || target == "" {
		return "", fmt.Errorf("%w: %s", ErrNotCheckout, dir)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	fi, err := os.Stat(target)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("gitdir 不是目录: %s", target)
	}
	return target, nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != ""
}
