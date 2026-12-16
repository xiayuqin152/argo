package discover

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/gitx"
)

// ErrNotCheckout identifies an existing directory that has no usable Git metadata.
var ErrNotCheckout = errors.New("不是 Git 检出")

// Checkout describes Git's metadata, without enumerating or importing any
// other working tree. Common is the real Git common directory, the identity
// shared by linked worktrees; a submodule has its own Common.
type Checkout struct {
	Path, GitDir, Common, Primary string
	Linked, HasWorktrees          bool
	// A symlink in a metadata pointer can change the checkout's identity
	// without changing the pointer or any files in its previous target.
	Indirect bool `json:"-"`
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
	gd, lookup, err := gitDir(path)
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
	c.GitDir, c.Common = gd, gd
	c.Indirect = indirectGitPath(path, lookup, gd)
	c.Primary = path
	b, err := gitx.ReadGitFileWithError(filepath.Join(gd, "commondir"))
	if err == nil {
		common, commonLookup, ok := gitx.ParseGitPath(gd, b, "")
		if !ok {
			return c, GitHead{}, fmt.Errorf("无效的 commondir: %s", gd)
		}
		common, err = filepath.EvalSymlinks(common)
		if err != nil {
			return c, GitHead{}, err
		}
		// The backlink distinguishes a real linked worktree from an unrelated
		// .git file (e.g. a submodule or --separate-git-dir checkout).
		backlink, err := gitx.ReadGitFileWithError(filepath.Join(gd, "gitdir"))
		if err != nil {
			return c, GitHead{}, err
		}
		target, backLookup, ok := gitx.ParseGitPath(gd, backlink, "")
		if !ok {
			return c, GitHead{}, fmt.Errorf("无效的 worktree gitdir: %s", gd)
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
		c.Indirect = c.Indirect || indirectGitPath(gd, commonLookup, common) || indirectGitPath(gd, backLookup, own)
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

// Accept the direct absolute and relative spellings (usually "../.." for
// commondir). Cleaning the lookup first would erase a symlink followed by
// ".." that currently leads to the same directory but can be repointed.
func indirectGitPath(base, lookup, resolved string) bool {
	if lookup == resolved {
		return false
	}
	rel, err := filepath.Rel(base, resolved)
	return err != nil || lookup != base+string(filepath.Separator)+rel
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
