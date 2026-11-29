package worktreesetup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"loom/internal/gitx"
)

// sharedLinkMap returns only links that still point at the exact configured
// main-checkout directory. A replaced link or a real directory is ordinary
// disposable work and never gets the shared-link deletion exemption.
func sharedLinkMap(worktree string) (map[string]string, error) {
	c, err := Resolve(worktree)
	if err != nil {
		return nil, err
	}
	if !c.Worktree {
		return nil, nil
	}
	cfg, _, err := LoadConfig(c.Repo)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(c.Path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	out := map[string]string{}
	for _, pattern := range cfg.Copy {
		if cfg.copyMode(pattern) != CopyModeShared {
			continue
		}
		matches, err := globPaths(c.Repo, pattern)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			continue
		}
		if hasGlob(pattern) || len(matches) != 1 {
			return nil, fmt.Errorf("共享配置必须精确匹配一个目录：%s", pattern)
		}
		rel, realSrc, info, _, err := resolveCopySource(c.Repo, matches[0])
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("共享配置不是目录：%s", rel)
		}
		target, ok, err := inspectedSharedLink(root, rel)
		if err != nil {
			return nil, err
		}
		if ok && filepath.Clean(target) == filepath.Clean(realSrc) {
			out[filepath.ToSlash(rel)] = realSrc
		}
	}
	return out, nil
}

// inspectedSharedLink reads a final symlink without following it or accepting
// a symlink in any parent. It performs no writes and creates no directories.
func inspectedSharedLink(root *os.Root, rel string) (string, bool, error) {
	parts := strings.Split(rel, string(filepath.Separator))
	for i := range parts {
		p := filepath.Join(parts[:i+1]...)
		last := i == len(parts)-1
		info, err := root.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if last {
			if info.Mode()&os.ModeSymlink == 0 {
				return "", false, nil
			}
			target, err := readSharedLink(root, rel)
			return target, true, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", false, nil
		}
	}
	return "", false, nil
}

// SharedLinks lists verified shared links relative to worktree.
func SharedLinks(worktree string) ([]string, error) {
	links, err := sharedLinkMap(worktree)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(links))
	for rel := range links {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

// ReadWorkTreeStatus applies the shared-link exemption to the common Git
// cleanliness/fingerprint reader used by every protected task removal path.
func ReadWorkTreeStatus(ctx context.Context, worktree string, maxChanged, maxIgnoredTop int) (gitx.WorkTreeStatus, error) {
	links, sharedErr := SharedLinks(worktree)
	if sharedErr != nil {
		// Keep the conservative Git snapshot (with no shared exemptions) so the
		// manager can fingerprint the setup-unknown refusal. The error remains
		// attached and every task deletion path refuses before detaching anything.
		st, err := gitx.ReadWorkTreeStatus(ctx, worktree, maxChanged, maxIgnoredTop)
		if err != nil {
			return gitx.WorkTreeStatus{}, err
		}
		return st, fmt.Errorf("读取共享路径失败：%w", sharedErr)
	}
	return gitx.ReadWorkTreeStatusWithShared(ctx, worktree, maxChanged, maxIgnoredTop, links)
}

// DetachSharedLinks removes only the symlink objects, immediately before git
// removes their worktree. It never calls RemoveAll and never traverses a link.
func DetachSharedLinks(worktree string) error {
	if _, err := os.Lstat(worktree); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	links, err := sharedLinkMap(worktree)
	if err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer root.Close()
	for rel, expected := range links {
		if err := removeSharedLink(root, filepath.FromSlash(rel), expected); err != nil {
			return fmt.Errorf("删除共享软链 %s 失败，工作树保留：%w", rel, err)
		}
	}
	return nil
}
