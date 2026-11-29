package worktreesetup

import (
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Hint is what a new worktree of a repository without initialisation settings
// lacks compared with its primary checkout (FT128-03). It only reads: nothing
// is copied or run until the user saves settings.
type Hint struct {
	Repo string `json:"repo"`
	Show bool   `json:"show"`
	// Reason says why Show is false: not_worktree | configured | dismissed | nothing.
	Reason string `json:"reason,omitempty"`
	// Files are the missing untracked files, Copy the same entries as copy
	// patterns (glob characters escaped).
	Files []string `json:"files,omitempty"`
	Copy  []string `json:"copy,omitempty"`
	// Deps are dependency directories: suggested as an init command, never copied.
	Deps []Dep `json:"deps,omitempty"`
}

// Dep is one dependency directory and the command that recreates it ("" when
// no lock file says which).
type Dep struct {
	Dir  string `json:"dir"`
	Init string `json:"init,omitempty"`
}

// depDirs maps a dependency directory to lock files and their commands, the
// first present lock file winning.
var depDirs = []struct {
	dir   string
	locks [][2]string
}{
	{".venv", [][2]string{{"uv.lock", "uv sync"}, {"poetry.lock", "poetry install"}, {"requirements.txt", "python3 -m venv .venv && .venv/bin/pip install -r requirements.txt"}}},
	{"node_modules", [][2]string{{"pnpm-lock.yaml", "pnpm install"}, {"yarn.lock", "yarn install"}, {"package-lock.json", "npm ci"}, {"package.json", "npm install"}}},
}

// hintCandidate reports whether a file name at rel's directory is a local
// configuration file worth copying: .env*, *.local.* at the root, config/local*.
func hintCandidate(dir, name string) bool {
	if dir == "config" {
		return strings.HasPrefix(name, "local")
	}
	return strings.HasPrefix(name, ".env") || strings.Contains(name, ".local.")
}

// HintFor inspects the worktree that contains dir.
func HintFor(dir string) (Hint, error) {
	c, err := Resolve(dir)
	if err != nil {
		return Hint{}, err
	}
	h := Hint{Repo: c.Repo}
	if !c.Worktree {
		h.Reason = "not_worktree"
		return h, nil
	}
	err = withRead(func(f *file) error {
		switch {
		case !f.Repos[c.Repo].Empty():
			h.Reason = "configured"
		case f.HintOff[c.Repo]:
			h.Reason = "dismissed"
		}
		return nil
	})
	if err != nil || h.Reason != "" {
		return h, err
	}
	missing := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(c.Path, rel))
		return os.IsNotExist(err)
	}
	for _, sub := range []string{"", "config"} {
		entries, _ := os.ReadDir(filepath.Join(c.Repo, sub))
		for _, e := range entries {
			rel := path.Join(sub, e.Name())
			if e.IsDir() || !hintCandidate(sub, e.Name()) || !missing(rel) || !copyable(c.Repo, rel) {
				continue
			}
			h.Files = append(h.Files, rel)
		}
	}
	sort.Strings(h.Files)
	for _, rel := range h.Files {
		h.Copy = append(h.Copy, literalPattern(rel))
	}
	for _, d := range depDirs {
		if info, err := os.Stat(filepath.Join(c.Repo, d.dir)); err != nil || !info.IsDir() || !missing(d.dir) {
			continue
		}
		dep := Dep{Dir: d.dir}
		for _, l := range d.locks {
			if _, err := os.Stat(filepath.Join(c.Repo, l[0])); err == nil {
				dep.Init = l[1]
				break
			}
		}
		h.Deps = append(h.Deps, dep)
	}
	h.Show = len(h.Files) > 0 || len(h.Deps) > 0
	if !h.Show {
		h.Reason = "nothing"
	}
	return h, nil
}

// copyable applies copyOne's source rules: a regular file, untracked, and not
// a symlink leading out of the primary checkout.
func copyable(repo, rel string) bool {
	real, err := filepath.EvalSymlinks(filepath.Join(repo, rel))
	if err != nil || !strings.HasPrefix(real, repo+string(filepath.Separator)) {
		return false
	}
	if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
		return false
	}
	t, err := tracked(repo, rel)
	return err == nil && !t
}

// literalPattern turns a path into a copy pattern matching only itself.
// globPaths takes a segment without * ? [ literally and matches the others
// with path.Match, where a backslash escapes.
func literalPattern(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		if !strings.ContainsAny(p, "*?[") {
			continue
		}
		var b strings.Builder
		for _, r := range p {
			if strings.ContainsRune(`*?[\`, r) {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		parts[i] = b.String()
	}
	return strings.Join(parts, "/")
}

// DismissHint remembers 「不再提示」 for the repository path belongs to.
func DismissHint(path string) error {
	c, err := Resolve(path)
	if err != nil {
		return err
	}
	return withLock(func(f *file) error {
		if f.HintOff == nil {
			f.HintOff = map[string]bool{}
		}
		f.HintOff[c.Repo] = true
		return nil
	})
}
