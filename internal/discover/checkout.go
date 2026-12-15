package discover

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrNotCheckout identifies an existing directory that has no usable Git metadata.
var ErrNotCheckout = errors.New("不是 Git 检出")

// Checkout describes Git's metadata, without enumerating or importing any
// other working tree. Common is the real Git common directory, the identity
// shared by linked worktrees; a submodule has its own Common.
type Checkout struct {
	Path, Common, Primary string
	Linked, HasWorktrees  bool
}

// Inspect recognises only a checkout's own .git entry. Directory names never
// imply Git relationships. Reading metadata outside Path does not add roots
// or grant access to those directories.
func Inspect(path string) (Checkout, error) {
	c, _, err := InspectWithHead(path)
	return c, err
}

// InspectWithHead inspects path and returns both Checkout and its parsed HEAD
// in a single pass without opening .git/gitdir twice.
func InspectWithHead(path string) (Checkout, GitHead, error) {
	c := Checkout{Path: path}
	gd, err := gitDir(path)
	if err != nil {
		return c, GitHead{}, err
	}
	head, err := readHeadFromGitDir(gd, path)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && !errors.Is(err, os.ErrNotExist) {
			return c, GitHead{}, err
		}
		return c, GitHead{}, ErrNotCheckout
	}
	gd, err = filepath.EvalSymlinks(gd)
	if err != nil {
		return c, GitHead{}, err
	}
	c.Common = gd
	c.Primary = path
	b, err := os.ReadFile(filepath.Join(gd, "commondir"))
	if err == nil {
		common := strings.TrimRight(string(b), "\r\n")
		if common == "" {
			return c, GitHead{}, fmt.Errorf("空 commondir: %s", gd)
		}
		if !filepath.IsAbs(common) {
			common = filepath.Join(gd, common)
		}
		common, err = filepath.EvalSymlinks(common)
		if err != nil {
			return c, GitHead{}, err
		}
		// The backlink distinguishes a real linked worktree from an unrelated
		// .git file (e.g. a submodule or --separate-git-dir checkout).
		backlink, err := os.ReadFile(filepath.Join(gd, "gitdir"))
		if err != nil {
			return c, GitHead{}, err
		}
		target := strings.TrimRight(string(backlink), "\r\n")
		if !filepath.IsAbs(target) {
			target = filepath.Join(gd, target)
		}
		real, err := filepath.EvalSymlinks(target)
		if err != nil {
			return c, GitHead{}, err
		}
		own, err := filepath.EvalSymlinks(filepath.Join(path, ".git"))
		if err != nil {
			return c, GitHead{}, err
		}
		if real != own {
			return c, GitHead{}, fmt.Errorf("worktree gitdir 不匹配: %s", path)
		}
		c.Common, c.Linked = common, true
		c.Primary = common
		if filepath.Base(common) == ".git" {
			c.Primary = filepath.Dir(common)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return c, GitHead{}, err
	}
	if !c.Linked {
		fi, err := os.Stat(filepath.Join(gd, "worktrees"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return c, GitHead{}, err
		}
		c.HasWorktrees = err == nil && fi.IsDir()
	}
	return c, head, nil
}

// Root describes only the selected checkout. Repository identity is an
// absolute primary path; names never serve as identity.
func (c Checkout) Root() Root {
	primary := c.Primary
	if (c.Linked || c.HasWorktrees) && filepath.Base(primary) == "main" {
		primary = filepath.Dir(primary)
	}
	kind, wt := KindRepo, ""
	if c.HasWorktrees {
		kind = KindMain
	}
	name := filepath.Base(primary)
	if c.Linked {
		kind, wt = KindWorktree, filepath.Base(c.Path)
		name += " · " + wt
	}
	return Root{Path: c.Path, Name: name, Repo: c.Primary, Kind: kind, Worktree: wt}
}

// LabelRoots uses an explicitly selected primary checkout for linked labels
// when Git metadata lives elsewhere (separate Git directory or submodule).
func LabelRoots(checkouts []Checkout) []Root {
	primary := map[string]string{}
	for _, c := range checkouts {
		if !c.Linked {
			primary[c.Common] = c.Path
		}
	}
	roots := make([]Root, len(checkouts))
	for i, c := range checkouts {
		if p, ok := primary[c.Common]; ok && c.Linked {
			c.Primary = p
		}
		roots[i] = c.Root()
	}
	return roots
}
