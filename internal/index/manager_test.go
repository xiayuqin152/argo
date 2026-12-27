package index

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func newTestManager(t *testing.T, cacheDir string) *Manager {
	t.Helper()
	if cacheDir == "" {
		cacheDir = t.TempDir()
	}
	m := newTestManagerWithOptions(t, Options{CacheDir: cacheDir, Workers: 2, SaveDelay: 20 * time.Millisecond, HeadCheckInterval: time.Millisecond})
	t.Cleanup(func() { m.Close() })
	return m
}

func newTestManagerWithOptions(t testing.TB, opts Options) *Manager {
	t.Helper()
	m, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func writeFiles(t testing.TB, root string, files map[string]string) {
	t.Helper()
	for p, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func waitRoots(t testing.TB, m *Manager, roots ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := m.Wait(ctx, roots...); err != nil {
		t.Fatal(err)
	}
}

func build(t testing.TB, m *Manager, roots ...string) {
	t.Helper()
	for _, r := range roots {
		if err := m.Ensure(r); err != nil {
			t.Fatal(err)
		}
	}
	waitRoots(t, m, roots...)
}

func updateAndWait(t *testing.T, m *Manager, root string, paths ...string) {
	t.Helper()
	if err := m.Update(root, paths); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
}

// names returns the symbol names of a root, sorted.
func names(m *Manager, root string) []string {
	r, _ := m.runner(root, false)
	if r == nil {
		return nil
	}
	var out []string
	for _, f := range r.idx.snap.Load().files {
		for _, e := range f.syms {
			out = append(out, e.name)
		}
	}
	sort.Strings(out)
	return out
}

func has(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

func git(t testing.TB, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// tree lists every path under root with size and mtime, to prove indexing
// writes nothing into the root.
func tree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			fmt.Fprintf(&b, "%s/\n", p)
			return nil
		}
		fmt.Fprintf(&b, "%s %d %d\n", p, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestWalkRootSkipRules(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"a.go":                    "package a\nfunc Visible() {}\n",
		"README.md":               "# Workspace Files\n",
		".hidden/h.go":            "package h\nfunc HiddenDir() {}\n",
		"node_modules/m/index.js": "function InNodeModules() {}\n",
		"repos/svc/main/.git":     "gitdir: /nowhere\n",
		"repos/svc/main/s.go":     "package s\nfunc NestedCheckout() {}\n",
		"repos/svc/notes.md":      "# Repo Notes\n",
		"bin.go":                  "package b\nfunc Binary() {}\x00\n",
		"big.go":                  "package big\nfunc TooBig() {}\n" + strings.Repeat("// pad\n", (1<<20)/7+1),
		"data.bin":                "func NoLanguage() {}",
	})
	if err := os.Symlink(filepath.Join(root, "a.go"), filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	before := tree(t, root)
	m := newTestManager(t, "")
	build(t, m, root)
	got := names(m, root)
	for _, want := range []string{"Visible", "Workspace Files", "Repo Notes"} {
		if !has(got, want) {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	for _, bad := range []string{"HiddenDir", "InNodeModules", "NestedCheckout", "Binary", "TooBig", "NoLanguage"} {
		if has(got, bad) {
			t.Errorf("unexpected %s", bad)
		}
	}
	if n := strings.Count(strings.Join(got, ","), "Visible"); n != 1 {
		t.Errorf("symlink followed: Visible x%d", n)
	}
	if after := tree(t, root); after != before {
		t.Errorf("index wrote into the root:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	st := m.Status([]string{root})[0]
	if st.State != StateReady || st.Symbols != len(got) || st.Done != st.Total || st.Updated.IsZero() {
		t.Errorf("status %+v", st)
	}
	// big.go and bin.go are recorded (no symbols) so they are not re-read.
	if st.Files != 5 {
		t.Errorf("files = %d, want 5 (a.go README.md notes.md bin.go big.go)", st.Files)
	}
}

func TestGitRootListing(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".gitignore":      "build/\n*.gen.go\n",
		"tracked.go":      "package p\nfunc Tracked() {}\n",
		"build/out.go":    "package b\nfunc IgnoredDir() {}\n",
		"x.gen.go":        "package p\nfunc IgnoredGlob() {}\n",
		"sub/untracked.h": "class Untracked {};\n",
	})
	git(t, root, "init", "-q")
	git(t, root, "add", "tracked.go", ".gitignore")
	git(t, root, "commit", "-q", "-m", "init")
	before := tree(t, root)
	m := newTestManager(t, "")
	build(t, m, root)
	got := names(m, root)
	if !has(got, "Tracked") || !has(got, "Untracked") {
		t.Errorf("missing tracked/untracked symbols: %v", got)
	}
	if has(got, "IgnoredDir") || has(got, "IgnoredGlob") {
		t.Errorf("ignored files indexed: %v", got)
	}
	if after := tree(t, root); after != before {
		t.Errorf("index wrote into the git root")
	}
	// Changing just the rules can both reveal and hide existing files.
	writeFiles(t, root, map[string]string{".gitignore": "sub/\n*.go\n!x.gen.go\n"})
	updateAndWait(t, m, root, ".gitignore")
	if got := names(m, root); !has(got, "Tracked") || !has(got, "IgnoredGlob") || has(got, "Untracked") || has(got, "IgnoredDir") {
		t.Errorf("symbol set stale after .gitignore change: %v", got)
	}
}

func TestEmptyAndInvalidDotGitFallsBackToPlainWalk(t *testing.T) {
	needGit(t)

	// Parent git repo ignores src/ to prove nested roots with invalid .git
	// neither climb into the parent repo nor inherit its ignore rules.
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{
		".gitignore": "src/\n",
		"parent.go":  "package p\nfunc ParentOnly() {}\n",
	})
	git(t, parent, "init", "-q")
	git(t, parent, "add", ".gitignore", "parent.go")
	git(t, parent, "commit", "-q", "-m", "init")

	cases := []struct {
		name  string
		root  string
		setup func(root string)
	}{
		{
			name: "standalone empty .git dir",
			root: filepath.Join(t.TempDir(), "empty-standalone"),
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "nested empty .git dir inside parent repo",
			root: filepath.Join(parent, "empty-nested"),
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "corrupt HEAD inside parent repo",
			root: filepath.Join(parent, "corrupt-head"),
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(root, ".git", "refs"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("corrupt-head\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "dangling .git file inside parent repo",
			root: filepath.Join(parent, "dangling-gitfile"),
			setup: func(root string) {
				if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: ./missing\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "empty .git file",
			root: filepath.Join(t.TempDir(), "empty-gitfile"),
			setup: func(root string) {
				if err := os.WriteFile(filepath.Join(root, ".git"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "broken .git symlink",
			root: filepath.Join(t.TempDir(), "broken-symlink"),
			setup: func(root string) {
				if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, ".git")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "core.bare=true fallback inside parent repo",
			root: filepath.Join(parent, "bare-worktree"),
			setup: func(root string) {
				git(t, root, "init", "-q")
				git(t, root, "config", "core.bare", "true")
			},
		},
		{
			name: "malformed gitfile missing space inside parent repo",
			root: filepath.Join(parent, "malformed-gitfile-nospace"),
			setup: func(root string) {
				if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir:"+filepath.Join(parent, ".git")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "malformed gitfile leading space inside parent repo",
			root: filepath.Join(parent, "malformed-gitfile-leadspace"),
			setup: func(root string) {
				if err := os.WriteFile(filepath.Join(root, ".git"), []byte("  gitdir: "+filepath.Join(parent, ".git")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeFiles(t, tc.root, map[string]string{
				"src/app.go": "package app\nfunc FallbackSymbol() {}\n",
				"README.md":  "# Synthetic Readme\n",
			})
			tc.setup(tc.root)

			m, err := NewManager(Options{
				CacheDir:          t.TempDir(),
				Workers:           2,
				SaveDelay:         20 * time.Millisecond,
				HeadCheckInterval: time.Millisecond,
				Include:           []string{"gen"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()

			build(t, m, tc.root)
			st := m.Status([]string{tc.root})[0]
			if st.State != StateReady || st.Error != "" || st.Files < 2 || st.Symbols < 2 {
				t.Fatalf("status = %+v, want ready with files/symbols and no error", st)
			}
			got := names(m, tc.root)
			if !has(got, "FallbackSymbol") || !has(got, "Synthetic Readme") {
				t.Fatalf("missing expected symbols: %v", got)
			}
			if has(got, "ParentOnly") {
				t.Fatalf("climbed into parent repository: %v", got)
			}

			// Incremental updates also keep using plain-folder fallback cleanly.
			writeFiles(t, tc.root, map[string]string{
				"src/added.go": "package app\nfunc IncrementalSymbol() {}\n",
			})
			if err := m.Update(tc.root, []string{filepath.Join(tc.root, "src/added.go")}); err != nil {
				t.Fatal(err)
			}
			waitRoots(t, m, tc.root)
			if got := names(m, tc.root); !has(got, "IncrementalSymbol") {
				t.Fatalf("incremental update missed symbol: %v", got)
			}
		})
	}
}

func TestIncrementalUpdate(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".gitignore": "*.log.go\n",
		"a.go":       "package a\nfunc Alpha() {}\n",
		"b.go":       "package a\nfunc Beta() {}\n",
	})
	git(t, root, "init", "-q")
	m := newTestManager(t, "")
	build(t, m, root)
	r, _ := m.runner(root, false)
	fileB := func() *fileData {
		for _, f := range r.idx.snap.Load().files {
			if f.path == "b.go" {
				return f
			}
		}
		return nil
	}
	oldB := fileB()

	// Modify a.go, add a new directory, add an ignored file, keep b.go.
	writeFiles(t, root, map[string]string{
		"a.go":          "package a\nfunc AlphaRenamed() {}\nfunc Gamma() {}\n",
		"newdir/n.py":   "def new_function():\n    pass\n",
		"skip.log.go":   "package a\nfunc Ignored() {}\n",
		"newdir/x.json": "{}",
	})
	if err := m.Update(root, []string{filepath.Join(root, "a.go"), filepath.Join(root, "b.go"), filepath.Join(root, "newdir"), "skip.log.go", "/elsewhere/outside.go"}); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	got := names(m, root)
	for _, want := range []string{"AlphaRenamed", "Gamma", "Beta", "new_function"} {
		if !has(got, want) {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if has(got, "Alpha") || has(got, "Ignored") {
		t.Errorf("stale or ignored symbols: %v", got)
	}
	if fileB() != oldB {
		t.Error("unchanged b.go was re-extracted")
	}

	// Delete through a directory event and a file event.
	if err := os.RemoveAll(filepath.Join(root, "newdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "b.go")); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(root, []string{filepath.Join(root, "newdir"), filepath.Join(root, "b.go")}); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	got = names(m, root)
	if has(got, "new_function") || has(got, "Beta") {
		t.Errorf("deleted files still indexed: %v", got)
	}
	if st := m.Status([]string{root})[0]; st.Files != 1 {
		t.Errorf("files = %d, want 1", st.Files)
	}
}

func TestRefreshAfterBranchSwitch(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"main.go": "package p\nfunc OnMain() {}\n"})
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "main")
	git(t, root, "checkout", "-q", "-b", "feature")
	git(t, root, "rm", "-q", "main.go")
	writeFiles(t, root, map[string]string{"feature.go": "package p\nfunc OnFeature() {}\n"})
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "feature")
	git(t, root, "checkout", "-q", "main")

	m := newTestManager(t, "")
	build(t, m, root)
	if got := names(m, root); !has(got, "OnMain") || has(got, "OnFeature") {
		t.Fatalf("on main: %v", got)
	}
	git(t, root, "checkout", "-q", "feature")
	time.Sleep(5 * time.Millisecond) // > HeadCheckInterval
	// No Update/Refresh call: Ensure notices that HEAD moved.
	if err := m.Ensure(root); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	if got := names(m, root); has(got, "OnMain") || !has(got, "OnFeature") {
		t.Fatalf("after checkout: %v", got)
	}
}

func TestGitHeadFingerprintWorktree(t *testing.T) {
	needGit(t)
	dir := t.TempDir()
	main := filepath.Join(dir, "main")
	writeFiles(t, main, map[string]string{"a.go": "package a\n"})
	git(t, main, "init", "-q")
	git(t, main, "add", ".")
	git(t, main, "commit", "-q", "-m", "one")
	wt := filepath.Join(dir, "wt")
	git(t, main, "worktree", "add", "-q", "-b", "task", wt)
	h1 := gitHeadFingerprint(wt)
	writeFiles(t, wt, map[string]string{"b.go": "package a\n"})
	git(t, wt, "add", ".")
	git(t, wt, "commit", "-q", "-m", "two")
	h2 := gitHeadFingerprint(wt)
	if h1 == "" || h1 == h2 {
		t.Fatalf("worktree fingerprint did not change: %q %q", h1, h2)
	}
	if gitHeadFingerprint(dir) != "" {
		t.Fatal("non-git dir has a fingerprint")
	}
}

func TestListFilesForeignWorktreeColonPathAndOperationalErrors(t *testing.T) {
	needGit(t)

	// 1. Foreign core.worktree via (a) .git file and (b) root/.git/config:
	//    must fall back to plain-folder walk and index root's own files, not other's.
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root, other string)
	}{
		{
			name: "gitfile pointing to foreign core.worktree",
			setup: func(t *testing.T, root, other string) {
				if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+filepath.Join(other, ".git")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "own .git/config setting foreign core.worktree",
			setup: func(t *testing.T, root, other string) {
				git(t, root, "init", "-q")
				git(t, root, "config", "core.worktree", other)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			other := filepath.Join(base, "other")
			writeFiles(t, other, map[string]string{
				"other.go": "package other\nfunc ForeignSymbol() {}\n",
			})
			git(t, other, "init", "-q")
			git(t, other, "config", "core.worktree", other)
			git(t, other, "add", "other.go")
			git(t, other, "commit", "-qm", "other init")

			root := filepath.Join(base, "mine")
			writeFiles(t, root, map[string]string{
				"mine.go": "package mine\nfunc OwnRootSymbol() {}\n",
			})
			tc.setup(t, root, other)

			m := newTestManager(t, "")
			build(t, m, root)
			st := m.Status([]string{root})[0]
			if st.State != StateReady || st.Error != "" || st.Files != 1 {
				t.Fatalf("status = %+v, want StateReady with 1 file", st)
			}
			got := names(m, root)
			if !has(got, "OwnRootSymbol") || has(got, "ForeignSymbol") {
				t.Fatalf("symbols = %v, want OwnRootSymbol only", got)
			}
		})
	}

	// 2. Colon-path parent repo (where GIT_CEILING_DIRECTORIES cannot be set):
	//    child with invalid HEAD or TOCTOU .git removal must NOT climb into parent.
	t.Run("colon path parent climb prevention", func(t *testing.T) {
		colonBase := filepath.Join(t.TempDir(), "a"+string(filepath.ListSeparator)+"b")
		parent := filepath.Join(colonBase, "parent")
		writeFiles(t, parent, map[string]string{
			".gitignore": "src/\n",
			"parent.go":  "package p\nfunc ParentSymbol() {}\n",
		})
		git(t, parent, "init", "-q")
		git(t, parent, "add", ".gitignore", "parent.go")
		git(t, parent, "commit", "-qm", "parent init")

		for _, hc := range []struct {
			name string
			head string
		}{
			{"non-refs HEAD", "ref: foo\n"},
			{"leading-space HEAD", " ref: refs/heads/main\n"},
		} {
			t.Run(hc.name, func(t *testing.T) {
				child := filepath.Join(parent, "child-"+strings.ReplaceAll(hc.name, " ", "-"))
				writeFiles(t, child, map[string]string{
					"src/app.go": "package app\nfunc ColonChildSymbol() {}\n",
					"README.md":  "# Child\n",
				})
				git(t, child, "init", "-q")
				if err := os.WriteFile(filepath.Join(child, ".git", "HEAD"), []byte(hc.head), 0o644); err != nil {
					t.Fatal(err)
				}
				m := newTestManager(t, "")
				build(t, m, child)
				st := m.Status([]string{child})[0]
				if st.State != StateReady || st.Error != "" {
					t.Fatalf("status = %+v, want StateReady", st)
				}
				got := names(m, child)
				if !has(got, "ColonChildSymbol") {
					t.Fatalf("climbed into colon-path parent and dropped src/app.go: %v", got)
				}
			})
		}

		// TOCTOU: gitListFiles with pinned GIT_DIR + GIT_WORK_TREE must not climb
		// to parent even if child/.git is removed after RootGitDir validated it.
		toctouChild := filepath.Join(parent, "child-toctou")
		writeFiles(t, toctouChild, map[string]string{
			"src/app.go": "package app\nfunc ToctouSymbol() {}\n",
		})
		git(t, toctouChild, "init", "-q")
		pinnedGitDir := filepath.Join(toctouChild, ".git")
		if err := os.RemoveAll(pinnedGitDir); err != nil {
			t.Fatal(err)
		}
		if _, err := gitListFiles(context.Background(), toctouChild, pinnedGitDir, 100, 0, nil); err == nil || !isNotWorkTreeGitErr(err) {
			t.Fatalf("gitListFiles after TOCTOU .git removal = %v, want non-worktree error (must not climb)", err)
		}
	})

	// 3. Genuine operational git error (corrupt .git/config) must still surface StateError.
	t.Run("corrupt git config preserves StateError", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "bad-config")
		writeFiles(t, root, map[string]string{
			"a.go": "package a\nfunc A() {}\n",
		})
		git(t, root, "init", "-q")
		if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core\n broken\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		m := newTestManager(t, "")
		build(t, m, root)
		st := m.Status([]string{root})[0]
		if st.State != StateError || st.Error == "" {
			t.Fatalf("corrupt .git/config status = %+v, want StateError", st)
		}
	})

	// 4. isNotWorkTreeGitErr recognizes gitfile format errors as defense in depth.
	for _, msg := range []string{
		"fatal: not a git repository",
		"fatal: this operation must be run in a work tree",
		"fatal: invalid gitfile format: /tmp/x/.git",
		"fatal: no path in gitfile: /tmp/x/.git",
	} {
		if !isNotWorkTreeGitErr(errors.New(msg)) {
			t.Errorf("isNotWorkTreeGitErr(%q) = false, want true", msg)
		}
	}
}

func TestGitHeadFingerprintHardening(t *testing.T) {
	makeRepo := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, ".git", "refs", "heads"), 0o755); err != nil {
			t.Fatal(err)
		}
		return root
	}

	// Traversal and invalid HEAD symrefs must return "" without touching external paths.
	for _, tc := range []struct {
		name string
		head string
	}{
		{"relative traversal", "ref: ../../../tmp/nonexistent\n"},
		{"refs traversal", "ref: refs/../../../../../../dev/zero\n"},
		{"non-refs symref", "ref: foo\n"},
		{"leading space symref", " ref: refs/heads/main\n"},
		{"backslash traversal", "ref: refs\\..\\..\\etc\\passwd\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := makeRepo(t)
			if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte(tc.head), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := gitHeadFingerprint(root); got != "" {
				t.Fatalf("gitHeadFingerprint(%s) = %q, want empty", tc.name, got)
			}
		})
	}

	// Oversized loose ref file (> 4 KiB) must not be read unboundedly.
	t.Run("oversized loose ref", func(t *testing.T) {
		root := makeRepo(t)
		if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/big\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "refs", "heads", "big"), bytes.Repeat([]byte("a"), 8192), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := gitHeadFingerprint(root); got != "ref: refs/heads/big" {
			t.Fatalf("gitHeadFingerprint(oversized ref) = %q, want \"ref: refs/heads/big\" without loose ref content", got)
		}
	})

	// FIFO loose ref file must not block.
	if runtime.GOOS != "windows" {
		t.Run("fifo loose ref does not block", func(t *testing.T) {
			root := makeRepo(t)
			if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/fifo\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(filepath.Join(root, ".git", "refs", "heads", "fifo"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := gitHeadFingerprint(root); got != "ref: refs/heads/fifo" {
				t.Fatalf("gitHeadFingerprint(fifo ref) = %q, want \"ref: refs/heads/fifo\"", got)
			}
		})
	}
}

func TestSameSizeAndMtimeEdits(t *testing.T) {
	needGit(t)
	for _, action := range []string{"Update", "Refresh", "Reopen"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			git(t, root, "init", "-q")
			write := func(path, name string) {
				t.Helper()
				writeFiles(t, root, map[string]string{path: "package p\nfunc " + name + "() {}\n"})
				stamp := time.Unix(1700000000, 123456789)
				if err := os.Chtimes(filepath.Join(root, path), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			write("replace.go", "OldFile")
			write("rewrite.go", "OldName")
			git(t, root, "add", ".")
			m := newTestManager(t, "")
			build(t, m, root)
			if got := names(m, root); !slices.Equal(got, []string{"OldFile", "OldName"}) {
				t.Fatalf("initial symbols: %v", got)
			}
			if action == "Reopen" {
				if err := m.Release(root); err != nil {
					t.Fatal(err)
				}
			}

			// Leave both staged blobs unchanged. Replace one inode and edit the other.
			write("replacement", "NewFile")
			write("rewrite.go", "NewName")
			if err := os.Rename(filepath.Join(root, "replacement"), filepath.Join(root, "replace.go")); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "Update":
				updateAndWait(t, m, root, "replace.go", "rewrite.go")
			case "Refresh":
				if err := m.Refresh(root); err != nil {
					t.Fatal(err)
				}
				waitRoots(t, m, root)
			case "Reopen":
				build(t, m, root)
			}
			if got := names(m, root); !slices.Equal(got, []string{"NewFile", "NewName"}) {
				t.Fatalf("symbols after equal-size edit with preserved mtime: %v", got)
			}
			dirty := indexedFile(t, m, root, "rewrite.go")
			if err := m.Refresh(root); err != nil {
				t.Fatal(err)
			}
			waitRoots(t, m, root)
			if dirty.blob != "" || indexedFile(t, m, root, "rewrite.go") != dirty {
				t.Fatal("unchanged worktree edit was shared as staged or re-indexed")
			}
		})
	}
}

func TestRecheckSameClockTick(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"x.go": "package p\nfunc Latest() {}\n"})
	info, err := os.Stat(filepath.Join(root, "x.go"))
	if err != nil {
		t.Fatal(err)
	}
	// Model a prior read in the same tick without depending on kernel timing.
	old := &fileData{path: "x.go", lang: LangGo, fileVersion: versionOf(info)}
	old.syms = toEntries(Extract(old.path, []byte("package p\nfunc Before() {}\n")))
	old.read.Store(readRecent)
	x := newRootIndex(root, &config{maxFileSize: 1 << 20})
	got := x.examine(syncJob{path: old.path, old: old})
	if !got.changed || got.fd == nil || len(got.fd.syms) != 1 || got.fd.syms[0].name != "Latest" {
		t.Fatalf("same-tick edit missed: %+v", got)
	}
}

func TestRecentReadSettlesAcrossReopens(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"x.go": "package p\nfunc Stable() {}\n"})
	m := newTestManager(t, "")
	x := newRootIndex(root, m.cfg)
	if err := x.sync(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	// Model a cache saved in the same clock tick as the write.
	f := x.files["x.go"]
	f.read.Store(readRecent)
	if err := writeAtomicStream(cachePath(m.cfg.cacheDir, root), func(w io.Writer) error {
		return writeIndexStream(w, root, x.dir, x.snap.Load().files)
	}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); fileClock() <= f.ctime; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Skip("no reliable file clock tick")
		}
	}
	build(t, m, root)
	if got := indexedFile(t, m, root, f.path); got.read.Load() != readComplete {
		t.Fatal("recent read was not rechecked")
	}
	if err := m.Release(root); err != nil {
		t.Fatal(err)
	}
	if ok, err := x.load(); err != nil || !ok || x.files[f.path].read.Load() != readComplete {
		t.Fatalf("next open would repeat the same read: loaded=%t, err=%v", ok, err)
	}
}

func TestRecreatedIndexRoot(t *testing.T) {
	needGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	create := func(name string) {
		writeFiles(t, root, map[string]string{"a.go": "package p\nfunc " + name + "() {}\n"})
		git(t, root, "init", "-q", "--template=")
		git(t, root, "add", "a.go")
	}
	create("First")
	m := newTestManager(t, "")
	build(t, m, root)

	// Deleting a repository and recreating it in place can recycle its
	// directory inode. The two unborn branches also have identical HEADs.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	create("Other")
	if loaded, err := newRootIndex(root, m.cfg).load(); err != nil || loaded {
		t.Fatalf("previous repository cache: loaded=%v, err=%v", loaded, err)
	}
	if got, n, err := m.Lookup(t.Context(), "First", nil, []string{root}); err != nil || n != 0 {
		t.Fatalf("previous repository visible on first lookup: %v, %v", got, err)
	}
	waitRoots(t, m, root)
	if got := names(m, root); !slices.Equal(got, []string{"Other"}) {
		t.Fatalf("recreated repository symbols: %v", got)
	}
}

func TestPersistence(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"a.go": "package a\nfunc Persisted() {}\n"})
	cache := t.TempDir()
	m := newTestManager(t, cache)
	build(t, m, root)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	path := cachePath(cache, root)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("cache mode %v", info.Mode().Perm())
	}
	if filepath.Dir(filepath.Dir(path)) != cache || len(filepath.Base(filepath.Dir(path))) != 16 {
		t.Errorf("cache path layout %s", path)
	}
	// A canceled write must leave only the previously published cache.
	if err := writeAtomicStream(path, func(io.Writer) error { return context.Canceled }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cache write: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 || entries[0].Name() != storeFile {
		t.Fatalf("cache after cancellation: %v, %v", entries, err)
	}

	// Reopening an unchanged root must not replace the persisted index.
	m2 := newTestManager(t, cache)
	build(t, m2, root)
	if got := names(m2, root); !has(got, "Persisted") {
		t.Fatalf("reloaded symbols: %v", got)
	}
	if after, err := os.Stat(path); err != nil || !os.SameFile(info, after) {
		t.Fatalf("unchanged cache replaced: %v", err)
	}
	if err := m2.Release(root); err != nil {
		t.Fatal(err)
	}

	// An in-place rewrite can preserve both size and mtime while idle.
	a := filepath.Join(root, "a.go")
	st, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, []byte("package a\nfunc Rewritten() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(a, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	build(t, m2, root)
	if got := names(m2, root); !slices.Equal(got, []string{"Rewritten"}) {
		t.Fatalf("stale symbols after reopening: %v", got)
	}
	m2.Close()

	// A previous extractor version must trigger a rebuild even with a
	// valid checksum and unchanged file metadata.
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old[len(storeMagic)] = formatVersion - 1
	binary.LittleEndian.PutUint32(old[len(old)-4:], crc32.ChecksumIEEE(old[:len(old)-4]))
	for kind, data := range map[string][]byte{"old": old, "corrupt": []byte("garbage")} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		m := newTestManager(t, cache)
		build(t, m, root)
		if got := names(m, root); !has(got, "Rewritten") {
			t.Fatalf("%s cache not rebuilt: %v", kind, got)
		}
		if rebuilt, err := os.ReadFile(path); err != nil || bytes.Equal(rebuilt, data) {
			t.Fatalf("%s cache not replaced: %v", kind, err)
		}
		m.Close()
	}
}

func TestReadFailureKeepsSymbolsAndRetries(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	git(t, root, "init", "-q")
	writeFiles(t, root, map[string]string{"edited.go": "package p\nfunc Old() {}\n"})
	git(t, root, "add", "edited.go")
	m := newTestManager(t, "")
	build(t, m, root)

	// A later path-only Update won't have the staged blob.
	path := filepath.Join(root, "edited.go")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{
		"edited.go": "package p\nfunc New() {}\n",
		"new.go":    "package p\nfunc Added() {}\n",
		"other.go":  "package p\nfunc Other() {}\n",
	})
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "edited.go")
	blocked := []string{path, filepath.Join(root, "new.go")}
	for _, path := range blocked {
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(path); err == nil {
			t.Skip("process can read mode 000 files")
		} else if !errors.Is(err, os.ErrPermission) {
			t.Fatal(err)
		}
	}
	if err := m.Refresh(root); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	if got := names(m, root); !slices.Equal(got, []string{"Old", "Other"}) {
		t.Errorf("symbols during read failure: %v", got)
	}

	// Restore access without changing size or mtime. Only the notified
	// path should be retried until the next full listing.
	for _, path := range blocked {
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}
	updateAndWait(t, m, root, "edited.go")
	if got := names(m, root); !slices.Equal(got, []string{"New", "Other"}) {
		t.Errorf("symbols after targeted update: %v", got)
	}
	if err := m.Release(root); err != nil {
		t.Fatal(err)
	}
	build(t, m, root)
	if got := names(m, root); !slices.Equal(got, []string{"Added", "New", "Other"}) {
		t.Errorf("symbols after reopening cache: %v", got)
	}
}

func TestMaxFileSizeCache(t *testing.T) {
	root := t.TempDir()
	const src = "package p\nfunc AtLimit() {}\n"
	const size = int64(len(src))
	writeFiles(t, root, map[string]string{"a.go": src, "b.go": "package p\nfunc B() {}\n"})
	for _, limits := range [][2]int64{{size, size - 1}, {size - 1, size}} {
		cache := t.TempDir()
		m := newTestManagerWithOptions(t, Options{CacheDir: cache, MaxFileSize: limits[0]})
		build(t, m, root)
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
		limit := limits[1]
		m = newTestManagerWithOptions(t, Options{CacheDir: cache, MaxFileSize: limit})
		// Queries can see the loaded snapshot before the first sync.
		x := newRootIndex(root, m.cfg)
		if ok, err := x.load(); err != nil || !ok || x.status().Symbols != 1 {
			t.Errorf("cache at limit %d: loaded=%v err=%v status=%+v", limit, ok, err, x.status())
		}
		build(t, m, root)
		if got := names(m, root); !has(got, "B") || has(got, "AtLimit") != (limit == size) {
			t.Errorf("limit %d: symbols %v", limit, got)
		}
		if err := m.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoreRoundTripAndValidation(t *testing.T) {
	const limit = 1 << 20
	files := []*fileData{
		{
			path: "a.go", lang: LangGo, staged: strings.Repeat("a", 40),
			fileVersion: fileVersion{dev: 3, ino: 4, mtime: 123, size: 45, ctime: 678},
			syms: toEntries([]Symbol{
				{Name: "Run", Kind: KindMethod, Container: "Node", Line: 3, Column: 7},
				{Name: "Node", Kind: KindStruct, Line: 1, Column: 6},
			}),
		},
		{path: "big.go", lang: LangGo, fileVersion: fileVersion{mtime: -1, size: 2 << 20}},
		{path: "empty.go", lang: LangGo, fileVersion: fileVersion{mtime: 123, size: 10}},
	}
	files[0].read.Store(readRecent)
	files[1].read.Store(readTooLarge)
	dir := directoryID{dev: 1, ino: 2, birth: 3}
	var buf bytes.Buffer
	if err := writeIndexStream(&buf, "/r", dir, files); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	got, err := decodeIndex("/r", dir, limit, data)
	if err != nil {
		t.Fatal(err)
	}
	a := got["a.go"]
	if len(got) != 3 || len(a.syms) != 2 || got["big.go"].size != 2<<20 || a.fileVersion != files[0].fileVersion ||
		a.read.Load() != readRecent || a.staged != files[0].staged || a.blob != "" {
		t.Fatalf("round trip: %+v", got)
	}
	e := a.syms[0]
	if e.name != "Run" || e.container != "Node" || e.kind != KindMethod || e.line != 3 || e.col != 7 || e.mask != charMask("run") {
		t.Fatalf("entry: %+v", e)
	}
	if _, err := decodeIndex("/other", dir, limit, data); !errors.Is(err, errIncompatible) {
		t.Error("root mismatch accepted")
	}
	recreated := dir
	recreated.birth++
	if _, err := decodeIndex("/r", recreated, limit, data); !errors.Is(err, errIncompatible) {
		t.Error("recycled directory inode accepted")
	}
	bad := bytes.Clone(data)
	bad[len(storeMagic)] = formatVersion + 1
	binary.LittleEndian.PutUint32(bad[len(bad)-4:], crc32.ChecksumIEEE(bad[:len(bad)-4]))
	if _, err := decodeIndex("/r", dir, limit, bad); !errors.Is(err, errIncompatible) {
		t.Error("version mismatch accepted")
	}
	for _, cut := range []int{0, 5, len(data) / 2, len(data) - 1} {
		if _, err := decodeIndex("/r", dir, limit, data[:cut]); !errors.Is(err, errIncompatible) {
			t.Errorf("truncated at %d accepted", cut)
		}
	}
	flip := bytes.Clone(data)
	flip[len(flip)/2] ^= 0xff
	if _, err := decodeIndex("/r", dir, limit, flip); !errors.Is(err, errIncompatible) {
		t.Error("bit flip accepted")
	}
}

func TestCancelAndResume(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{}
	for i := 0; i < 1500; i++ {
		files[fmt.Sprintf("d%02d/f%04d.go", i%20, i)] = fmt.Sprintf("package d\nfunc F%04d() {}\n", i)
	}
	writeFiles(t, root, files)
	cfg := &config{cacheDir: t.TempDir(), maxFiles: 200000, maxFileSize: 1 << 20, workers: 2, tokens: make(chan struct{}, 2)}
	x := newRootIndex(root, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for x.done.Load() < 50 {
			time.Sleep(100 * time.Microsecond)
		}
		cancel()
	}()
	err := x.sync(ctx, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sync = %v, want canceled", err)
	}
	st := x.status()
	if st.State == StateError || st.Total != 1500 || st.Done >= 1500 || st.Files == 0 {
		t.Fatalf("after cancel: %+v", st)
	}
	if err := x.sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if st := x.status(); st.State != StateReady || st.Files != 1500 || st.Symbols != 1500 {
		t.Fatalf("after resume: %+v", st)
	}

	// A deletion-only batch has no worker jobs to observe cancellation.
	before := x.snap.Load()
	deleted := before.files[0].path
	if err := os.Remove(filepath.Join(root, deleted)); err != nil {
		t.Fatal(err)
	}
	if err := x.sync(ctx, []string{deleted}); !errors.Is(err, context.Canceled) || x.snap.Load() != before {
		t.Fatalf("canceled deletion: %v, files=%d", err, x.status().Files)
	}
	if err := x.sync(t.Context(), []string{deleted}); err != nil || x.status().Files != 1499 {
		t.Fatalf("resumed deletion: %v, files=%d", err, x.status().Files)
	}

	// Close while a manager is indexing returns promptly.
	m := newTestManager(t, "")
	_ = m.Ensure(root)
	start := time.Now()
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close took %s", d)
	}
	if err := m.Ensure(root); !errors.Is(err, errClosed) {
		t.Fatalf("Ensure after Close = %v", err)
	}
}

func TestConcurrentQueriesDuringUpdates(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{}
	for i := 0; i < 200; i++ {
		files[fmt.Sprintf("p/f%03d.go", i)] = fmt.Sprintf("package p\nfunc Handle%03d() {}\ntype Arbiter%03d struct{ Field int }\n", i, i)
	}
	writeFiles(t, root, files)
	m := newTestManager(t, "")
	build(t, m, root)
	ctx := context.Background()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src := []byte("package p\nfunc x() { Handle001() }\n")
			for {
				select {
				case <-stop:
					return
				default:
				}
				if res, err := m.Symbols(ctx, "Handle", []string{root}, 20); err != nil || len(res) == 0 {
					t.Errorf("Symbols: %v %d", err, len(res))
					return
				}
				if _, err := m.Definition(ctx, filepath.Join(root, "p/q.go"), src, 2, 12, []string{root}); err != nil {
					t.Error(err)
					return
				}
				m.Status([]string{root})
			}
		}()
	}
	for i := 0; i < 30; i++ {
		p := filepath.Join(root, fmt.Sprintf("p/f%03d.go", i))
		writeFiles(t, root, map[string]string{fmt.Sprintf("p/f%03d.go", i): fmt.Sprintf("package p\nfunc Handle%03dV2() {}\n", i)})
		_ = m.Update(root, []string{p})
		if i%10 == 0 {
			_ = m.Refresh(root)
		}
	}
	waitRoots(t, m, root)
	close(stop)
	wg.Wait()
	if got := names(m, root); !has(got, "Handle029V2") || has(got, "Handle029") {
		t.Fatalf("updates lost")
	}
}

func TestSymbolsRanking(t *testing.T) {
	r1, r2 := t.TempDir(), t.TempDir()
	writeFiles(t, r1, map[string]string{
		"a.go": "package a\nfunc GetAd() {}\nfunc GetAdInfo() {}\nfunc GetAddress() {}\nfunc TargetAdGetter() {}\nfunc get_ad_list() {}\nfunc getad() {}\nfunc Unrelated() {}\n" +
			"type Node struct{}\nfunc (Node) Run() {}\ntype Other struct{}\nfunc (Other) Run() {}\n",
	})
	writeFiles(t, r2, map[string]string{"b.cpp": "int GetAdV2() { return 0; }\n"})
	m := newTestManager(t, "")
	build(t, m, r1, r2)
	ctx := context.Background()
	res, err := m.Symbols(ctx, "GetAd", []string{r1, r2}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res {
		got = append(got, r.Name)
	}
	want := []string{"GetAd", "getad", "GetAdV2", "GetAdInfo", "GetAddress", "get_ad_list", "TargetAdGetter"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("order:\n got %v\nwant %v", got, want)
	}
	if res[2].Root != r2 || res[2].Lang != LangCPP || res[2].Path != filepath.Join(r2, "b.cpp") || res[2].Line != 1 || res[2].Column != 5 {
		t.Errorf("multi-root match %+v", res[2])
	}
	if res, _ := m.Symbols(ctx, "GetAd", []string{r1, r2}, 2); len(res) != 2 {
		t.Errorf("limit: %d", len(res))
	}
	res, _ = m.Symbols(ctx, "node.run", []string{r1}, 10)
	if len(res) != 1 || res[0].Container != "Node" {
		t.Errorf("qualified query: %+v", res)
	}
	if res, _ := m.Symbols(ctx, "gal", []string{r1}, 1); len(res) != 1 || res[0].Name != "get_ad_list" {
		t.Errorf("boundary subsequence: %+v", res)
	}
	if res, _ := m.Symbols(ctx, "zzz", []string{r1}, 10); len(res) != 0 {
		t.Errorf("no match expected: %+v", res)
	}
}

func TestFuzzyScoreClasses(t *testing.T) {
	score := func(name, q string) int {
		s, ok := fuzzyScore(name, q, strings.ToLower(q))
		if !ok {
			return -1
		}
		return s
	}
	order := []string{"Handle", "handle", "HandleRequest", "HandlerFactory", "ReqHandle", "rehandle"}
	for i := 1; i < len(order); i++ {
		if a, b := score(order[i-1], "Handle"), score(order[i], "Handle"); a <= b {
			t.Errorf("%s (%d) should beat %s (%d)", order[i-1], a, order[i], b)
		}
	}
	if score("Hand", "Handle") >= 0 || score("Xyz", "Handle") >= 0 {
		t.Error("non-matches scored")
	}
	// A non-boundary match earlier in the name ("Th[read]") must not hide a
	// later word-boundary match ("[Read]").
	if a, b := score("ThreadRead", "Read"), score("xreadx", "Read"); a <= b || a < 5000 {
		t.Errorf("ThreadRead (%d) should hit boundary tier (>=5000) and beat xreadx (%d)", a, b)
	}
	if !isBoundary("HTTPServer", 4) || isBoundary("HTTPServer", 2) || !isBoundary("get_ad", 4) || !isBoundary("v2Name", 1) {
		t.Error("isBoundary")
	}
	if indexFold("abc", "") != 0 || indexFold("", "") != 0 || indexBoundaryFold("abc", "") != 0 || indexBoundaryFold("", "") != 0 {
		t.Error("empty ql fold guard")
	}
}

// refFuzzyScore is the unpruned reference implementation used to verify
// exact parity of fuzzyScoreMin and subsequenceScore.
func refFuzzyScore(name, q, ql string) (int, bool) {
	n, m := len(name), len(ql)
	if m == 0 || m > n {
		return 0, false
	}
	isSubseq := func(sub, s string) bool {
		j := 0
		for i := 0; i < len(s) && j < len(sub); i++ {
			if lowerByte(s[i]) == sub[j] {
				j++
			}
		}
		return j == len(sub)
	}
	short := 64 - min(n, 64)
	if n == m && hasPrefixFold(name, ql) {
		s := 10000 + short
		if name == q {
			s += 1000
		}
		return s, true
	}
	if hasPrefixFold(name, ql) {
		s := 8000 + short
		if strings.HasPrefix(name, q) {
			s += 500
		}
		if isBoundary(name, m) {
			s += 300
		}
		return s, true
	}
	if i := indexBoundaryFold(name, ql); i >= 0 {
		s := 5000 + short - min(i, 32)
		if name[i:i+m] == q {
			s += 200
		}
		return s, true
	}
	if !isSubseq(ql, name) {
		return 0, false
	}
	s := 1000 + short
	pos, prev := 0, -1
	for k := 0; k < m; k++ {
		c := ql[k]
		j := indexByteFold(name, pos, c)
		if !isBoundary(name, j) && j != prev+1 {
			for b := j + 1; b < n; b++ {
				if lowerByte(name[b]) == c && isBoundary(name, b) && isSubseq(ql[k+1:], name[b+1:]) {
					j = b
					break
				}
			}
		}
		if isBoundary(name, j) {
			s += 60
		}
		if j == prev+1 {
			s += 30
		} else if prev >= 0 {
			s -= min(j-prev-1, 15)
		}
		if name[j] == q[k] {
			s += 2
		}
		prev, pos = j, j+1
	}
	return s, true
}

func TestFuzzyScoreMinRandomizedParity(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	const alphabet = "abcdeABCDE_012"
	randStr := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	buf := make([]int, 0, 64)
	for iter := 0; iter < 4000; iter++ {
		n := 1 + rng.Intn(50)
		name := randStr(n)
		var q string
		switch iter % 5 {
		case 0:
			q = name
		case 1:
			q = name[:1+rng.Intn(n)]
		case 2:
			var sb strings.Builder
			for i := 0; i < n; i++ {
				if rng.Intn(3) == 0 {
					c := name[i]
					if rng.Intn(2) == 0 {
						c = lowerByte(c)
					}
					sb.WriteByte(c)
				}
			}
			if sb.Len() == 0 {
				sb.WriteByte(name[0])
			}
			q = sb.String()
		case 3:
			a := rng.Intn(n)
			b := a + 1 + rng.Intn(n-a)
			q = name[a:b]
		default:
			q = randStr(1 + rng.Intn(min(n, 40)))
		}
		ql := strings.ToLower(q)
		wantS, wantOK := refFuzzyScore(name, q, ql)
		gotS, gotOK := fuzzyScore(name, q, ql)
		if gotOK != wantOK || gotS != wantS {
			t.Fatalf("fuzzyScore(%q, %q) = (%d, %v), want (%d, %v)", name, q, gotS, gotOK, wantS, wantOK)
		}
		bounds := []int{math.MinInt, wantS - 1, wantS, wantS + 1, math.MaxInt}
		for _, minS := range bounds {
			s, ok := fuzzyScoreMin(name, q, ql, minS, buf)
			if !wantOK {
				if ok {
					t.Fatalf("fuzzyScoreMin(%q, %q, min=%d) = (%d, true), want false", name, q, minS, s)
				}
				continue
			}
			if wantS >= minS {
				if !ok || s != wantS {
					t.Fatalf("fuzzyScoreMin(%q, %q, min=%d) = (%d, %v), want (%d, true)", name, q, minS, s, ok, wantS)
				}
			} else if ok && s != wantS {
				t.Fatalf("fuzzyScoreMin(%q, %q, min=%d) returned wrong score %d, want %d or pruned", name, q, minS, s, wantS)
			}
		}
	}
}

func TestFuzzyScoreLongQueryPruningAndNegativeSubseq(t *testing.T) {
	// m = 60 (>= 46): maxSubseq = 1000 + short + 92*60 > maxBoundary = 5200 + short.
	// A boundary match must NOT fall through to subsequence when minScore > maxBoundary.
	q60 := strings.Repeat("a1", 30)
	boundaryName := "x_" + q60 + "_y"
	refS, refOK := refFuzzyScore(boundaryName, q60, q60)
	if !refOK || refS >= 5300 {
		t.Fatalf("unexpected boundary baseline: (%d, %v)", refS, refOK)
	}
	if s, ok := fuzzyScoreMin(boundaryName, q60, q60, 5300, make([]int, len(q60))); ok {
		t.Fatalf("m=60 boundary match leaked into subsequence tier: (%d, true)", s)
	}
	// A non-boundary mid-word subsequence of length 60 with letter/digit boundaries
	// scores > 5300 and must NOT be pruned.
	subseqName := "z" + q60
	subRefS, subRefOK := refFuzzyScore(subseqName, q60, q60)
	if !subRefOK || subRefS <= 5300 {
		t.Fatalf("unexpected subseq baseline: (%d, %v)", subRefS, subRefOK)
	}
	if s, ok := fuzzyScoreMin(subseqName, q60, q60, 5300, make([]int, len(q60))); !ok || s != subRefS {
		t.Fatalf("m=60 high-scoring subseq pruned: got (%d, %v), want (%d, true)", s, ok, subRefS)
	}

	// m = 90 (>= 85): maxSubseq = 1000 + short + 92*90 = 9280 + short > maxPrefix = 8800 + short.
	// A prefix match must NOT fall through to subsequence when minScore > maxPrefix.
	q90 := strings.Repeat("a1", 45)
	prefixName := q90 + "_tail"
	prefRefS, prefRefOK := refFuzzyScore(prefixName, q90, q90)
	if !prefRefOK || prefRefS >= 8900 {
		t.Fatalf("unexpected prefix baseline: (%d, %v)", prefRefS, prefRefOK)
	}
	if s, ok := fuzzyScoreMin(prefixName, q90, q90, 8900, make([]int, len(q90))); ok {
		t.Fatalf("m=90 prefix match leaked into subsequence tier: (%d, true)", s)
	}
	// A non-prefix, non-boundary subsequence of length 90 scoring > 8900 must still match.
	subseq90 := "z" + q90
	sub90S, sub90OK := refFuzzyScore(subseq90, q90, q90)
	if !sub90OK || sub90S <= 8900 {
		t.Fatalf("unexpected m=90 subseq baseline: (%d, %v)", sub90S, sub90OK)
	}
	if s, ok := fuzzyScoreMin(subseq90, q90, q90, 8900, make([]int, len(q90))); !ok || s != sub90S {
		t.Fatalf("m=90 high-scoring subseq pruned: got (%d, %v), want (%d, true)", s, ok, sub90S)
	}

	// Negative subsequence score (m >= 68 with large gaps): unfilled topK must still accept it.
	q80 := strings.Repeat("A", 80)
	ql80 := strings.ToLower(q80)
	negName := "z" + strings.Repeat(strings.Repeat("b", 20)+"a", 80)
	negS, negOK := fuzzyScore(negName, q80, ql80)
	if !negOK || negS >= 0 {
		t.Fatalf("expected negative subsequence score, got (%d, %v)", negS, negOK)
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"a.go": "package a\nfunc " + negName + "() {}\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)
	res, err := m.Symbols(context.Background(), q80, []string{root}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Name != negName || res[0].Score != negS {
		t.Fatalf("negative-score symbol lost in searchSymbols: %+v", res)
	}
}

func TestSearchSymbolsBatches(t *testing.T) {
	// Equal scores in two roots, with a partial final batch and an empty root.
	const count = 137
	s := &snapshot{symbols: count}
	for i := range count {
		s.files = append(s.files, &fileData{
			path: fmt.Sprintf("%03d.go", i),
			syms: []entry{newEntry("Shared", "", KindFunction, 1, 1)},
		})
	}
	snaps := []rootSnap{{"/z", s}, {"/empty", &snapshot{}}, {"/a", s}}
	got, err := searchSymbols(t.Context(), snaps, "Shared", 2*count, nil)
	if err != nil || len(got) != 2*count {
		t.Fatalf("got %d matches, want %d: %v", len(got), 2*count, err)
	}
	for i, file := range s.files {
		for j, root := range []string{"/z", "/a"} {
			if path, want := got[2*i+j].Path, filepath.Join(root, file.path); path != want {
				t.Fatalf("hit %d = %q, want %q", 2*i+j, path, want)
			}
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = searchSymbols(ctx, snaps, "Shared", 1, func(root string, f *fileData) string {
		cancel()
		return filepath.Join(root, f.path)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during search: %v", err)
	}
}

func TestSearchSymbolsResolveFinalFiles(t *testing.T) {
	s := &snapshot{symbols: 4, files: []*fileData{
		{path: "a.go", syms: []entry{newEntry("HitZ", "", KindFunction, 1, 1)}},
		{path: "b.go", syms: []entry{newEntry("HitB", "", KindFunction, 1, 1)}},
		{path: "c.go", syms: []entry{newEntry("HitA", "", KindFunction, 1, 1), newEntry("HitC", "", KindFunction, 2, 1)}},
	}}
	// Two winners share c.go. Only a stale b.go should bring a.go back.
	for _, tc := range []struct {
		missing string
		want    []string
		calls   int32
	}{
		{"", []string{"HitA", "HitB", "HitC"}, 2},
		{"/r/b.go", []string{"HitA", "HitC", "HitZ"}, 3},
	} {
		var calls atomic.Int32
		got, err := searchSymbols(t.Context(), []rootSnap{{"/r", s}}, "Hit", 3, func(root string, f *fileData) string {
			calls.Add(1)
			path := filepath.Join(root, f.path)
			if path == tc.missing {
				return ""
			}
			return path
		})
		var names []string
		for _, m := range got {
			names = append(names, m.Name)
		}
		if err != nil || !slices.Equal(names, tc.want) || calls.Load() != tc.calls {
			t.Errorf("missing=%q: got %v, %d checks, %v; want %v, %d checks", tc.missing, names, calls.Load(), err, tc.want, tc.calls)
		}
	}
}

func TestSearchSymbolsTieBreakingAndUnicodeContainer(t *testing.T) {
	root := t.TempDir()
	// Create many equal-score prefix matches across files so pruning hits the
	// exact minScore boundary and relies on strict '>' + topK heap tie-breaking.
	var sb strings.Builder
	sb.WriteString("package p\n")
	for i := 25; i >= 0; i-- {
		// Same length, same prefix "Foo", same boundary after "Foo": identical score.
		fmt.Fprintf(&sb, "func Foo_%c() {}\n", 'A'+i)
	}
	writeFiles(t, root, map[string]string{
		"b.go": sb.String(),
		"a.go": "package p\nfunc Foo_A() {}\nfunc Foo_B() {}\n",
		"u.go": "package p\ntype Café struct{}\nfunc (Café) Brew() {}\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)
	ctx := context.Background()
	res, err := m.Symbols(ctx, "Foo", []string{root}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 5 {
		t.Fatalf("got %d results, want 5", len(res))
	}
	// Exact tie-breaking: name ascending, then path ascending.
	want := []struct {
		name string
		base string
	}{
		{"Foo_A", "a.go"},
		{"Foo_A", "b.go"},
		{"Foo_B", "a.go"},
		{"Foo_B", "b.go"},
		{"Foo_C", "b.go"},
	}
	for i, w := range want {
		if res[i].Name != w.name || filepath.Base(res[i].Path) != w.base {
			t.Errorf("res[%d] = %s (%s), want %s (%s)", i, res[i].Name, filepath.Base(res[i].Path), w.name, w.base)
		}
	}
	// Non-ASCII container case folding via qualified query (upper-case É in Café -> café).
	res, err = m.Symbols(ctx, "CAFÉ.brew", []string{root}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Name != "Brew" || res[0].Container != "Café" {
		t.Errorf("unicode container query: %+v", res)
	}
}

func TestSearchSymbolsUnicodeQueriesAndSubsequenceBounds(t *testing.T) {
	// The bytes of 中 are a subsequence of 一语, but its rune isn't.
	if _, ok := fuzzyScore("一语", "中", "中"); ok {
		t.Error("matched bytes across different Chinese characters")
	}
	if _, ok := fuzzyScore("获取中文名", "取名", "取名"); !ok {
		t.Error("lost a valid Chinese subsequence")
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"notes.md": "# Ⱥ Heading\n# Ⱦ Heading\n# İ Heading\n# K Heading\n# Über Alles\n# CAFÉ Menu\n# prefix_ⱥ_subseq\n# prefix_ⱦ_subseq\n",
		"u.go":     "package p\nfunc ȺFunc() {}\nfunc ȾFunc() {}\nfunc İFunc() {}\nfunc ÜberFunc() {}\nfunc CAFÉFunc() {}\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)
	ctx := context.Background()

	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"Ⱥ", []string{"ȺFunc", "Ⱥ Heading"}},
		{"Ⱦ", []string{"ȾFunc", "Ⱦ Heading"}},
		{"İ", []string{"İFunc", "İ Heading"}},
		{"K", []string{"K Heading"}},
		{"Über", []string{"ÜberFunc", "Über Alles"}},
		{"über", nil}, // Only ASCII letters fold in symbol names.
		{"CAFÉ", []string{"CAFÉFunc", "CAFÉ Menu"}},
		{"cafÉ", []string{"CAFÉFunc", "CAFÉ Menu"}},
	} {
		res, err := m.Symbols(ctx, tc.query, []string{root}, 10)
		if err != nil {
			t.Fatalf("Symbols(%q): %v", tc.query, err)
		}
		got := make([]string, len(res))
		for i, r := range res {
			got[i] = r.Name
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("Symbols(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}

	// Direct fuzzyScore / fuzzyScoreMin with mismatched len(q) != len(ql)
	// (e.g., byte-expanding Unicode ToLower passed directly to subsequenceScore).
	for _, tc := range []struct {
		name, q, ql string
	}{
		{"x_ⱥ_y", "Ⱥ", strings.ToLower("Ⱥ")},
		{"x_ⱦ_y", "Ⱦ", strings.ToLower("Ⱦ")},
		{"x_i̇_y", "İ", strings.ToLower("İ")},
		{"x_k_y", "K", strings.ToLower("K")},
	} {
		s1, ok1 := fuzzyScore(tc.name, tc.q, tc.ql)
		s2, ok2 := fuzzyScoreMin(tc.name, tc.q, tc.ql, math.MinInt, make([]int, len(tc.ql)))
		if !ok1 || !ok2 || s1 != s2 {
			t.Errorf("mismatched q/ql (%q, %q, %q): fuzzyScore=(%d,%v), fuzzyScoreMin=(%d,%v)",
				tc.name, tc.q, tc.ql, s1, ok1, s2, ok2)
		}
	}

	// Verify lowerASCII zero-alloc fast path on already-lowercase strings.
	if allocs := testing.AllocsPerRun(50, func() {
		if lowerASCII("hello_café_Ⱥ") != "hello_café_Ⱥ" {
			t.Fatal("lowerASCII modified lowercase string")
		}
	}); allocs != 0 {
		t.Fatalf("lowerASCII fast path allocs = %v, want 0", allocs)
	}
}

func TestDefinitionOrdering(t *testing.T) {
	own, other := t.TempDir(), t.TempDir()
	writeFiles(t, own, map[string]string{
		"src/a.cpp":    "void target() {}\nint caller() { target(); return 0; }\n",
		"src/b.h":      "void target();\n",
		"src/b.cpp":    "void target() {}\n",
		"lib/c.cpp":    "void target() {}\n",
		"lib/deep/x.h": "class Item {};\n",
	})
	writeFiles(t, other, map[string]string{"d.cpp": "void target() {}\n", "item.cpp": "Item::Item() {}\n"})
	m := newTestManager(t, "")
	build(t, m, own, other)
	ctx := context.Background()
	path := filepath.Join(own, "src/a.cpp")
	content, _ := os.ReadFile(path)
	res, err := m.Definition(ctx, path, content, 2, 16, []string{other, own})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range res {
		rel, _ := filepath.Rel(filepath.Dir(own), r.Path)
		got = append(got, fmt.Sprintf("%s:%s:%d", strings.SplitN(rel, string(filepath.Separator), 2)[1], r.Kind, r.Line))
	}
	want := []string{"src/a.cpp:function:1", "src/b.cpp:function:1", "src/b.h:declaration:1", "lib/c.cpp:function:1", "d.cpp:function:1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("order:\n got %v\nwant %v", got, want)
	}
	if res[0].Root != own || res[4].Root != other {
		t.Errorf("roots: %s %s", res[0].Root, res[4].Root)
	}

	// The cursor on the definition itself yields the other candidates.
	res, _ = m.Definition(ctx, path, content, 1, 6, []string{own})
	if len(res) == 0 || res[0].Path == path {
		t.Errorf("self not dropped: %+v", res)
	}

	// Unsaved buffer content wins over the index for the current file.
	edited := []byte("\n\nvoid target() {}\nint caller() { target(); return 0; }\n")
	res, _ = m.Definition(ctx, path, edited, 4, 16, []string{own})
	if len(res) == 0 || res[0].Path != path || res[0].Line != 3 {
		t.Errorf("unsaved buffer: %+v", res)
	}

	// "Item::" prefers the class over its constructor.
	src := []byte("auto x = Item::make();\n")
	res, _ = m.Definition(ctx, filepath.Join(own, "src/use.cpp"), src, 1, 10, []string{own, other})
	if len(res) == 0 || res[0].Kind != KindClass {
		t.Errorf("scoped name: %+v", res)
	}

	// Nothing under the cursor.
	if res, _ := m.Definition(ctx, path, content, 2, 1000, []string{own}); len(res) != 0 {
		t.Errorf("past end of line: %+v", res)
	}
}

func TestDefinitionLimitKeepsLateMatchesAndStableTies(t *testing.T) {
	// The early candidates tie on every ranking key, including path and line.
	// Two late hits win by absolute path and directory proximity. The
	// declaration under the cursor must not consume a result slot.
	far := &fileData{path: "a/far.go", lang: LangGo}
	for i := range MaxDefinitions + 1 {
		far.syms = append(far.syms, newEntry("Open", "", KindFunction, 1, i+1))
	}
	near := &fileData{path: "z/near.go", lang: LangGo, syms: []entry{newEntry("Open", "", KindFunction, 2, 6)}}
	snaps := []rootSnap{
		{root: "/b", snap: &snapshot{files: []*fileData{far}}},
		{root: "/a", snap: &snapshot{files: []*fileData{near}}},
		{root: "/r", snap: &snapshot{files: []*fileData{near}}},
	}
	resolved := 0
	resolve := func(root string, f *fileData) string {
		resolved++
		return filepath.Join(root, f.path)
	}
	got, err := findDefinitions(t.Context(), snaps, "/r/z/use.go", []byte("package z\nfunc Open() {}\n"), 2, 6, MaxDefinitions, resolve)
	if err != nil || len(got) != MaxDefinitions || got[0].Path != "/r/z/near.go" || got[1].Path != "/a/z/near.go" {
		t.Fatalf("definitions: %+v, %v", got, err)
	}
	if resolved != 3 {
		t.Errorf("resolved %d paths, want one per indexed file", resolved)
	}
	for i, m := range got[2:] {
		if m.Path != "/b/a/far.go" || m.Column != i+1 {
			t.Fatalf("tie %d: %+v", i, m)
		}
	}
}

func TestDefinitionGoPackages(t *testing.T) {
	app, lib := t.TempDir(), t.TempDir()
	writeFiles(t, app, map[string]string{
		"go.mod":                       "module example.com/app\n",
		"internal/util/u.go":           "package util\nfunc Do() {}\ntype T struct{ Do int }\n",
		"other/util/u.go":              "package util\nfunc Do() {}\n",
		"vendor/github.com/x/y/y.go":   "package y\nfunc Y() {}\n",
		"tools/go.mod":                 "module example.com/tools\n",
		"tools/cmd/c.go":               "package cmd\nfunc Run() {}\n",
		"cmd/c.go":                     "package cmd\nfunc Run() {}\n",
		"fakefmt/fmt/p.go":             "package fmt\nfunc Sprint() {}\n",
		"main.go":                      "package main\n",
		"internal/util/u_internal.cpp": "void Do() {}\n",
	})
	writeFiles(t, lib, map[string]string{
		"go.mod":     "module example.com/lib/v2\n",
		"strs/s.go":  "package strs\nfunc Join() {}\n",
		"strs2/s.go": "package strs\nfunc Join() {}\n",
	})
	m := newTestManager(t, "")
	build(t, m, app, lib)
	src := `package main

import (
	"fmt"
	u2 "example.com/app/internal/util"
	"example.com/lib/v2/strs"
	"github.com/x/y"
	"example.com/tools/cmd"
	"example.com/app/cmd"
)

func main() {
	u2.Do(); strs.Join(); y.Y(); cmd.Run(); fmt.Println(); fmt.Sprint()
}
`
	path := filepath.Join(app, "main.go")
	def := func(col int) []string {
		res, err := m.Definition(context.Background(), path, []byte(src), 13, col, []string{app, lib})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range res {
			out = append(out, r.Path)
		}
		return out
	}
	line := strings.Split(src, "\n")[12]
	col := func(s string) int { return strings.Index(line, s) + 1 }
	if got := def(col("Do")); len(got) != 1 || got[0] != filepath.Join(app, "internal/util/u.go") {
		t.Errorf("alias import: %v", got)
	}
	if got := def(col("Join")); len(got) != 1 || got[0] != filepath.Join(lib, "strs/s.go") {
		t.Errorf("other root module: %v", got)
	}
	if got := def(col("Y()")); len(got) != 1 || got[0] != filepath.Join(app, "vendor/github.com/x/y/y.go") {
		t.Errorf("vendor: %v", got)
	}
	// Two imports named cmd: the later one wins in the import map; either
	// way the nested module must not be confused with app/tools/cmd.
	if got := def(col("Run")); len(got) != 1 || got[0] != filepath.Join(app, "cmd/c.go") {
		t.Errorf("module path: %v", got)
	}
	if got := def(col("Println")); len(got) != 0 {
		t.Errorf("stdlib symbol resolved to %v", got)
	}
	// Unresolvable import: fall back to a directory named like the package.
	if got := def(col("Sprint")); len(got) != 1 || got[0] != filepath.Join(app, "fakefmt/fmt/p.go") {
		t.Errorf("fallback: %v", got)
	}
	if !goDirMatches([]goModule{{0, "tools", "example.com/tools"}, {0, ".", "example.com/app"}}, 0, "tools/cmd", "example.com/tools/cmd") {
		t.Error("nested module")
	}
	if goDirMatches([]goModule{{0, "tools", "example.com/tools"}, {0, ".", "example.com/app"}}, 0, "tools/cmd", "example.com/app/tools/cmd") {
		t.Error("outer module claimed a nested module's directory")
	}
}

func TestDefinitionGoSelectors(t *testing.T) {
	app, lib := t.TempDir(), t.TempDir()
	writeFiles(t, app, map[string]string{
		"cmd/go.mod":    "module example.org/app\n",
		"cmd/a.go":      "package app\ntype Client struct{ Enabled bool }\nfunc (Client) Open() {}\n",
		"cmd/b.go":      "package app\ntype Store struct{ TLS *struct { Enabled bool } }\nfunc (Store) Open() {}\n",
		"store/fake.go": "package store\nfunc New() {}\n", // suffix only
	})
	writeFiles(t, lib, map[string]string{
		"go.mod":            "module example.org/mono\n",
		"v/go.mod":          "\ufeffmodule example.org/sdk/v2\n",
		"v/store/a_test.go": "package store_test\nfunc New() {}\ntype Result struct{ Value int }\n",
		"v/store/api.go":    "package store\ntype Client[K,V any] struct{}\nfunc (Client[K,V]) Open() {}\nfunc New() {}\ntype Result struct{ Value int }\n",
	})
	m := newTestManager(t, "")
	build(t, m, app, lib)
	file := filepath.Join(app, "cmd/use.go")
	src := "\ufeff" + `package app
import api "example.org/sdk/v2/store"
func shadow(api *Store) { api.Open() }
func create() { api.New() }
func use(客户 *api.Client[int,string]) { 客户.Open() }
func (s *Store) use() { s.Open() }
func local() { c := &Store{}; c.Open() }
func unknown() { client := getClient(); client.Open() }
func chain(x struct{ api Store }) { x.
    api.Open() }
func global() { late.Open() }
var late api.Client[int,string]
func before(c *Alias) { c.Open() }
type Alias = api.Client[int,string]
func aliased(c *Alias) { c.Open() }
func nested(s Store) { _ = s.TLS.Enabled }
`
	check := func(line int, want string, count int) {
		t.Helper()
		l := strings.Split(src, "\n")[line-1]
		col := utf16Len([]byte(l[:strings.LastIndexByte(l, '.')+1])) + 1
		got, err := m.Definition(t.Context(), file, []byte(src), line, col, []string{app, lib})
		if err != nil || len(got) != count || got[0].Path != want {
			t.Errorf("%s line %d: want %s first of %d, got %+v, %v", file, line, want, count, got, err)
		}
	}
	store, client := filepath.Join(app, "cmd/b.go"), filepath.Join(app, "cmd/a.go")
	api := filepath.Join(lib, "v/store/api.go")
	check(3, store, 3)
	check(4, api, 3)
	check(5, api, 3)
	check(6, store, 3)
	check(7, store, 3)
	check(8, client, 3)  // unknown type keeps the name heuristic
	check(10, client, 3) // a field named api is not an import
	check(11, api, 3)
	check(13, api, 3)
	check(15, api, 3)
	check(16, store, 2)

	file = filepath.Join(lib, "v/store/use_test.go")
	src = `package store_test
import api "example.org/sdk/v2/store"
func use() { var c api.Client[int,string]; c.Open() }
func create() { api.New() }
type Client struct{}
func (Client) Open() {}
func local(c Client) { c.Open() }
func field(r api.Result) { _ = r.Value }
`
	check(3, api, 4)
	check(4, api, 3)
	check(7, file, 4)
	check(8, api, 2)
	// The imported receiver is visited after a full page of local names.
	writeFiles(t, app, map[string]string{"cmd/many.go": "package app\n" + strings.Repeat("func (Store) Open() {}\n", MaxDefinitions)})
	updateAndWait(t, m, app, "cmd/many.go")
	check(3, api, MaxDefinitions)
	writeFiles(t, lib, map[string]string{"v/go.mod": "module example.org/changed\n"})
	updateAndWait(t, m, lib, "v/go.mod")
	check(4, filepath.Join(app, "store/fake.go"), 1)
}

func TestDefinitionAcrossLanguagesAfterUpdate(t *testing.T) {
	app, lib := t.TempDir(), t.TempDir()
	const decl = "\ufeffinterface 仓库<\r\n  T extends { id: number },\r\n> {\r\n  保存(\r\n    value: T,\r\n  ): void;\r\n}\r\n"
	writeFiles(t, lib, map[string]string{
		"store.ts": decl,
		"a.py":     "class 仓库:\n    def 保存(self): pass\n",
	})
	m := newTestManager(t, "")
	build(t, m, app, lib)
	check := func(name string, lang Lang, count int) {
		t.Helper()
		got, err := m.Definition(t.Context(), filepath.Join(app, "use.js"), []byte("\ufeff仓库."+name+"()"), 1, 5, []string{app, lib})
		if err != nil || len(got) != count || count > 0 && (got[0].Lang != lang || got[0].Container != "仓库") {
			t.Errorf("%s: want %s first of %d, got %+v, %v", name, lang, count, got, err)
		}
	}
	check("保存", LangTypeScript, 2)
	check("value", "", 0)
	writeFiles(t, lib, map[string]string{"store.ts": strings.Replace(decl, "保存", "更新", 1)})
	updateAndWait(t, m, lib, "store.ts")
	check("保存", LangPython, 1)
	check("更新", LangTypeScript, 1)

	buf := []byte("仓库.保存()\n" + strings.Repeat(strings.TrimPrefix(decl, "\ufeff"), MaxDefinitions+1))
	got, err := m.Definition(t.Context(), filepath.Join(app, "use.ts"), buf, 1, 4, []string{app, lib})
	if err != nil || len(got) != MaxDefinitions || got[len(got)-1].Root != app {
		t.Errorf("expected %d local definitions from unsaved text, got %d, %v", MaxDefinitions, len(got), err)
	}
}

func TestIdentAtCursor(t *testing.T) {
	if id, ok := identAtCursor([]byte("\ufeff仓库.保存()"), 1, 2); !ok || id.name != "仓库" || id.col != 2 || id.start != 3 {
		t.Errorf("identifier after BOM: %+v %v", id, ok)
	}
	src := []byte("  x := pkg.Name(a)\n  A::B::f(); p->m; ~Foo(); obj?.prop\n")
	for _, c := range []struct {
		line, col int
		name      string
		dotQ      string
		scopeQ    string
	}{
		{1, 13, "Name", "pkg", ""},
		{1, 16, "Name", "pkg", ""}, // just after the identifier
		{1, 9, "pkg", "", ""},
		{2, 9, "f", "", "A::B"},
		{2, 17, "m", "->", ""},
		{2, 21, "~Foo", "", ""},
		{2, 33, "prop", "obj", ""},
	} {
		id, ok := identAtCursor(src, c.line, c.col)
		if !ok || id.name != c.name || id.dotQ != c.dotQ || id.scopeQ != c.scopeQ {
			t.Errorf("%d:%d = %+v %v, want %s %q %q", c.line, c.col, id, ok, c.name, c.dotQ, c.scopeQ)
		}
	}
	if _, ok := identAtCursor(src, 9, 1); ok {
		t.Error("line out of range")
	}
}

func TestOutlineUsesContent(t *testing.T) {
	syms := Outline("/x/a.cpp", []byte("#define M 1\nnamespace n {\nclass C { void f() {} };\n}\n"))
	var got []string
	for _, s := range syms {
		got = append(got, fmt.Sprintf("%d:%s", s.Line, s.Name))
	}
	if strings.Join(got, " ") != "1:M 2:n 3:C 3:f" {
		t.Errorf("outline %v", got)
	}
}

func TestManagerValidation(t *testing.T) {
	m := newTestManager(t, "")
	if err := m.Ensure("relative/root"); err == nil {
		t.Error("relative root accepted")
	}
	if err := m.Ensure("/a/../b"); err == nil {
		t.Error("unclean root accepted")
	}
	if _, err := m.Definition(context.Background(), "rel.go", nil, 1, 1, nil); err == nil {
		t.Error("relative path accepted")
	}
	if st := m.Status([]string{"/never/seen"}); len(st) != 1 || st[0].State != StateIdle {
		t.Errorf("unknown root status %+v", st)
	}
	if _, err := NewManager(Options{CacheDir: "rel"}); err == nil {
		t.Error("relative cache dir accepted")
	}
	t.Setenv("XDG_CACHE_HOME", "relative")
	if _, err := NewManager(Options{}); err == nil {
		t.Error("relative XDG_CACHE_HOME accepted")
	}
}

func TestMaxFilesTruncates(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{}
	for i := 0; i < 30; i++ {
		files[fmt.Sprintf("f%02d.go", i)] = "package p\n"
	}
	writeFiles(t, root, files)
	m, err := NewManager(Options{CacheDir: t.TempDir(), MaxFiles: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	build(t, m, root)
	if st := m.Status([]string{root})[0]; st.Files != 10 || !st.Truncated {
		t.Errorf("status %+v", st)
	}
}

func TestIncrementalAtFileLimit(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"a.go": "package p\nfunc Original() {}\n"})
	m := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), MaxFiles: 1})
	defer m.Close()
	build(t, m, root)
	update := func(paths ...string) Status {
		t.Helper()
		updateAndWait(t, m, root, paths...)
		return m.Status([]string{root})[0]
	}
	if err := os.Rename(filepath.Join(root, "a.go"), filepath.Join(root, "b.go")); err != nil {
		t.Fatal(err)
	}
	if st := update("a.go", "b.go"); st.Files != 1 || st.Truncated || !has(names(m, root), "Original") {
		t.Errorf("rename at limit lost file: %+v", st)
	}
	writeFiles(t, root, map[string]string{"c.go": "package p\nfunc Extra() {}\n"})
	if st := update("c.go"); st.Files != 1 || !st.Truncated {
		t.Errorf("addition beyond limit: %+v", st)
	}
	if st := update("build.log", "gone.tmp"); st.Total != 0 || !st.Truncated {
		t.Errorf("unrelated churn rechecked a full index: %+v", st)
	}
	if err := os.Remove(filepath.Join(root, "c.go")); err != nil {
		t.Fatal(err)
	}
	if st := update("c.go"); st.Files != 1 || st.Truncated {
		t.Errorf("removing overflow file left stale truncation: %+v", st)
	}
	writeFiles(t, root, map[string]string{"c.go": "package p\nfunc Extra() {}\n"})
	update("c.go")
	if err := os.Remove(filepath.Join(root, "b.go")); err != nil {
		t.Fatal(err)
	}
	if st := update("b.go"); st.Files != 1 || st.Truncated || !has(names(m, root), "Extra") {
		t.Errorf("deletion did not free slot: %+v", st)
	}
	writeFiles(t, root, map[string]string{"spill/d.go": "package p\n"})
	if st := update("spill"); !st.Truncated {
		t.Fatalf("subtree beyond limit: %+v", st)
	}
	if err := os.RemoveAll(filepath.Join(root, "spill")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{"spill": "now a regular file\n"})
	if st := update("spill"); st.Truncated || st.Files != 1 {
		t.Errorf("overflow directory replaced by file: %+v", st)
	}
}

func TestLookupAfterDocumentEntersNestedGitRoot(t *testing.T) {
	needGit(t)
	parent := t.TempDir()
	child := filepath.Join(parent, "src")
	git(t, parent, "init", "-q")
	writeFiles(t, parent, map[string]string{
		"src/README.md": "# Guide\n",
		"src/lib/a.go":  "package p\nfunc Sibling() {}\n",
		"src2/keep.go":  "package p\nfunc Keep() {}\n",
	})
	git(t, parent, "add", "src/lib/a.go")
	m := newTestManager(t, "")
	build(t, m, parent)
	if _, n, err := m.Lookup(t.Context(), "Guide", nil, []string{parent}); err != nil || n != 1 {
		t.Fatalf("initial heading count = %d, %v", n, err)
	}

	// The file notification can arrive before the checkout's directory event.
	git(t, child, "init", "-q")
	writeFiles(t, child, map[string]string{"README.md": "\n# Guide\n"})
	git(t, child, "add", "README.md")
	build(t, m, child)
	updateAndWait(t, m, parent, "src/README.md")
	hits, total, err := m.Lookup(t.Context(), "Guide", []Kind{KindHeading}, []string{parent, child})
	if err != nil || total != 1 || len(hits) != 1 || hits[0].Root != child || hits[0].Line != 2 {
		t.Fatalf("nested heading must belong only to the child: %v, %v", hits, err)
	}
	if st := m.Status([]string{parent})[0]; st.Total != 0 || !slices.Equal(names(m, parent), []string{"Keep"}) {
		t.Fatalf("expected only the nested subtree to be dropped: %+v, %v", st, names(m, parent))
	}
	// A tracked path can still be returned by the parent's git ls-files.
	if err := m.Refresh(parent); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, parent)
	if got := names(m, parent); !slices.Equal(got, []string{"Keep"}) {
		t.Fatalf("parent reclaimed the nested checkout on refresh: %v", got)
	}
}

func TestLookupAfterTrackedDeletionAtFileLimit(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"a.go":   "package p\nfunc Open() {}\n",
		"alt.go": "package p\nfunc open() {}\n",
		"b.go":   "package p\ntype Z struct{ Open int }; type A struct{ Open int }\n",
	})
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	m := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), MaxFiles: 2})
	defer m.Close()
	build(t, m, root)
	roots := []string{root}
	batch, err := m.LookupBatch(t.Context(), []string{"Open"}, roots, 1)
	if err != nil || len(batch["Open"]) != 1 || batch["Open"][0].Path != filepath.Join(root, "a.go") {
		t.Fatalf("initial lookup: %+v, %v", batch, err)
	}

	// The unstaged deletion still appears in git ls-files --cached.
	if err := os.Remove(filepath.Join(root, "a.go")); err != nil {
		t.Fatal(err)
	}
	if err := m.Invalidate(root, "a.go"); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	hits, total, err := m.Lookup(t.Context(), "Open", nil, roots)
	if err != nil || total != 2 || len(hits) != 2 || hits[0].Container != "Z" || hits[1].Container != "A" {
		t.Fatalf("after deletion: got %d matches %+v, %v; want both fields in b.go in source order", total, hits, err)
	}
	if st := m.Status(roots)[0]; st.Files != 2 || st.Truncated {
		t.Errorf("only alt.go and b.go remain: %+v", st)
	}
}

func TestReleaseKeepsCache(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"a.go": "package a\nfunc Kept() {}\n"})
	cache := t.TempDir()
	m := newTestManager(t, cache)
	build(t, m, root)
	if err := m.Release(root); err != nil {
		t.Fatal(err)
	}
	if st := m.Status([]string{root})[0]; st.State != StateIdle {
		t.Errorf("released root still known: %+v", st)
	}
	if _, err := os.Stat(cachePath(cache, root)); err != nil {
		t.Fatal(err)
	}
	build(t, m, root)
	if !has(names(m, root), "Kept") {
		t.Error("re-ensure lost symbols")
	}
}

func TestStatsCountsEveryLoadedRoot(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	writeFiles(t, a, map[string]string{
		"a.go": "package a\nfunc Alpha() {}\nfunc Beta() {}\n",
	})
	writeFiles(t, b, map[string]string{
		"nested/b.go": "package b\nfunc Gamma() {}\n",
	})
	m := newTestManager(t, "")
	if st := m.Stats(); st != (Stats{}) {
		t.Fatalf("empty manager: %+v", st)
	}
	build(t, m, a, b)
	st := m.Stats()
	if st.Roots != 2 || st.Files < 2 || st.Symbols < 3 {
		t.Fatalf("stats: %+v", st)
	}
	if st.EstimatedBytes < uint64(st.Symbols)*symbolEstimateBytes {
		t.Fatalf("estimate %d is below the formula's per-symbol part for %d symbols", st.EstimatedBytes, st.Symbols)
	}
	// The estimate follows the snapshot: dropping a root removes its share.
	before := st.EstimatedBytes
	if err := m.Release(b); err != nil {
		t.Fatal(err)
	}
	after := m.Stats()
	if after.Roots != 1 || after.Files >= st.Files || after.EstimatedBytes >= before {
		t.Fatalf("after release: %+v (before %+v)", after, st)
	}
}

func refEstimatedBytes(m *Manager, roots ...string) uint64 {
	var total uint64
	for _, root := range roots {
		r, _ := m.runner(root, false)
		if r == nil {
			continue
		}
		snap := r.idx.snap.Load()
		if snap == nil {
			continue
		}
		for _, f := range snap.files {
			total += uint64(len(f.path)) + fileEstimateBytes
			for _, e := range f.syms {
				total += uint64(len(e.name)+len(e.container)) + symbolEstimateBytes
			}
		}
	}
	return total
}

func TestStatsEstimatedBytesExactParity(t *testing.T) {
	needGit(t)
	dir := t.TempDir()
	mainRoot := filepath.Join(dir, "main")
	writeFiles(t, mainRoot, map[string]string{
		"a.go":      "package a\ntype Server struct{}\nfunc (Server) Start() {}\nfunc Stop() {}\n",
		"sub/b.go":  "package sub\nfunc Helper() {}\n",
		"empty.bin": "\x00\x01",
	})
	git(t, mainRoot, "init", "-q")
	git(t, mainRoot, "add", ".")
	git(t, mainRoot, "commit", "-q", "-m", "init")

	wtRoot := filepath.Join(dir, "wt")
	git(t, mainRoot, "worktree", "add", "-q", "-b", "task", wtRoot)

	cache := t.TempDir()
	m := newTestManager(t, cache)

	// 1. Fresh build.
	build(t, m, mainRoot)
	if got, want := m.Stats().EstimatedBytes, refEstimatedBytes(m, mainRoot); got != want || got == 0 {
		t.Fatalf("after build: EstimatedBytes=%d, want %d", got, want)
	}

	// 2. Worktree blob-oid symbol reuse.
	build(t, m, wtRoot)
	if got, want := m.Stats().EstimatedBytes, refEstimatedBytes(m, mainRoot, wtRoot); got != want {
		t.Fatalf("after worktree reuse: EstimatedBytes=%d, want %d", got, want)
	}

	// 3. Incremental update (modify, add, delete).
	writeFiles(t, wtRoot, map[string]string{
		"a.go": "package a\ntype Server struct{}\nfunc (Server) StartV2() {}\nfunc NewFunc() {}\n",
		"c.go": "package a\nfunc Extra() {}\n",
	})
	if err := os.Remove(filepath.Join(wtRoot, "sub/b.go")); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(wtRoot, []string{"a.go", "c.go", "sub/b.go"}); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wtRoot)
	if got, want := m.Stats().EstimatedBytes, refEstimatedBytes(m, mainRoot, wtRoot); got != want {
		t.Fatalf("after incremental update: EstimatedBytes=%d, want %d", got, want)
	}

	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	// 4. Reload from disk cache.
	m2 := newTestManager(t, cache)
	build(t, m2, mainRoot, wtRoot)
	if got, want := m2.Stats().EstimatedBytes, refEstimatedBytes(m2, mainRoot, wtRoot); got != want || got == 0 {
		t.Fatalf("after cache reload: EstimatedBytes=%d, want %d", got, want)
	}
}

func TestHeadCheckOffloadedAndConcurrentWait(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"main.go": "package p\nfunc OnMain() {}\n"})
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "main")
	git(t, root, "checkout", "-q", "-b", "feature")
	git(t, root, "rm", "-q", "main.go")
	writeFiles(t, root, map[string]string{"feature.go": "package p\nfunc OnFeature() {}\n"})
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "feature")
	git(t, root, "checkout", "-q", "main")

	m := newTestManager(t, "")
	build(t, m, root)

	// Unchanged HEAD checks under rapid concurrent Ensure/Symbols must not starve Wait
	// or flash StateIndexing.
	stop := make(chan struct{})
	var queryWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		queryWG.Add(1)
		go func() {
			defer queryWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := m.Symbols(context.Background(), "On", []string{root}, 10); err != nil {
					t.Errorf("Symbols: %v", err)
					return
				}
				if st := m.Status([]string{root})[0]; st.State == StateIndexing {
					t.Errorf("unchanged head check flashed StateIndexing: %+v", st)
					return
				}
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	waitRoots(t, m, root)
	close(stop)
	queryWG.Wait()

	// Switch branch: concurrent Ensure + Wait callers all observe the new branch.
	git(t, root, "checkout", "-q", "feature")
	time.Sleep(5 * time.Millisecond) // > HeadCheckInterval
	if err := m.Ensure(root); err != nil {
		t.Fatal(err)
	}
	var waitWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		waitWG.Add(1)
		go func() {
			defer waitWG.Done()
			waitRoots(t, m, root)
			if got := names(m, root); has(got, "OnMain") || !has(got, "OnFeature") {
				t.Errorf("after branch switch wait: %v", got)
			}
		}()
	}
	waitWG.Wait()
}

func TestCloseConcurrentDirtyRoots(t *testing.T) {
	cache := t.TempDir()
	m, err := NewManager(Options{
		CacheDir:          cache,
		Workers:           2,
		SaveDelay:         time.Hour, // keep incremental updates dirty until Close
		HeadCheckInterval: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	const nRoots = 6
	roots := make([]string, nRoots)
	for i := 0; i < nRoots; i++ {
		r := t.TempDir()
		roots[i] = r
		writeFiles(t, r, map[string]string{
			"a.go": fmt.Sprintf("package p\nfunc Initial%d() {}\n", i),
		})
	}
	build(t, m, roots...)

	// Dirty every root via incremental Update (debounced by SaveDelay=1h).
	for i, r := range roots {
		writeFiles(t, r, map[string]string{
			"a.go": fmt.Sprintf("package p\nfunc Updated%d() {}\n", i),
		})
		if err := m.Update(r, []string{"a.go"}); err != nil {
			t.Fatal(err)
		}
	}
	waitRoots(t, m, roots...)

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify every root's dirty cache was flushed by Close.
	for i, r := range roots {
		data, err := os.ReadFile(cachePath(cache, r))
		if err != nil {
			t.Fatalf("root %d cache missing: %v", i, err)
		}
		dir, err := directoryOf(r)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeIndex(r, dir, m.cfg.maxFileSize, data)
		if err != nil {
			t.Fatalf("root %d decodeIndex: %v", i, err)
		}
		fd := decoded["a.go"]
		if fd == nil || len(fd.syms) != 1 || fd.syms[0].name != fmt.Sprintf("Updated%d", i) {
			t.Fatalf("root %d decoded %+v, want Updated%d", i, fd, i)
		}
		if fd.symBytes != sumSymbolBytes(fd.syms) {
			t.Fatalf("root %d symBytes=%d, want %d", i, fd.symBytes, sumSymbolBytes(fd.syms))
		}
	}
}

func TestLineAtParity(t *testing.T) {
	inputs := []string{
		"",
		"\n",
		"\n\n",
		"single",
		"single\n",
		"a\nb\nc",
		"a\nb\nc\n",
		"first\r\nsecond\r\n",
		"line1\n\nline3\n",
	}
	for _, s := range inputs {
		b := []byte(s)
		ls, starts := lines(b)
		if _, _, ok := lineAt(b, 0); ok {
			t.Errorf("lineAt(%q, 0) = ok, want false", s)
		}
		if _, _, ok := lineAt(b, -1); ok {
			t.Errorf("lineAt(%q, -1) = ok, want false", s)
		}
		for i := range ls {
			got, off, ok := lineAt(b, i+1)
			if !ok || !bytes.Equal(got, ls[i]) || off != starts[i] {
				t.Errorf("lineAt(%q, %d) = (%q, %d, %v), want (%q, %d, true)", s, i+1, got, off, ok, ls[i], starts[i])
			}
		}
		if _, _, ok := lineAt(b, len(ls)+1); ok {
			t.Errorf("lineAt(%q, %d) = ok, want false", s, len(ls)+1)
		}
	}
}

func TestCommonDirsParity(t *testing.T) {
	ref := func(a, b string) int {
		as := strings.Split(a, string(filepath.Separator))
		bs := strings.Split(b, string(filepath.Separator))
		n := 0
		for n < len(as) && n < len(bs) && as[n] == bs[n] {
			n++
		}
		return n
	}
	sep := string(filepath.Separator)
	paths := []string{
		"",
		sep,
		sep + "a",
		sep + "a" + sep,
		sep + "a" + sep + "b",
		sep + "a" + sep + "bc",
		sep + "a" + sep + "b" + sep + "c",
		sep + "x" + sep + "b",
		"a",
		"a" + sep + "b",
	}
	for _, a := range paths {
		for _, b := range paths {
			if got, want := commonDirs(a, b), ref(a, b); got != want {
				t.Errorf("commonDirs(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
}

func TestLastContainerSegmentParity(t *testing.T) {
	ref := func(s string) string {
		return lastSegment(strings.ReplaceAll(s, ".", "::"))
	}
	// Exhaustive check over all strings of length 0..6 from {'.', ':', 'a'}.
	const alpha = ".:a"
	var walk func(buf []byte, maxLen int)
	walk = func(buf []byte, maxLen int) {
		s := string(buf)
		if got, want := lastContainerSegment(s), ref(s); got != want {
			t.Fatalf("lastContainerSegment(%q) = %q, want %q", s, got, want)
		}
		if len(buf) == maxLen {
			return
		}
		for i := 0; i < len(alpha); i++ {
			walk(append(buf, alpha[i]), maxLen)
		}
	}
	walk(make([]byte, 0, 6), 6)
	for _, s := range []string{"A::B::C", "pkg.Type", "a.:b", ".:", "a::b.c", "plain", "ns:single"} {
		if got, want := lastContainerSegment(s), ref(s); got != want {
			t.Errorf("lastContainerSegment(%q) = %q, want %q", s, got, want)
		}
	}
}

func TestNameLikeNormParity(t *testing.T) {
	ref := func(recv, typ string) bool {
		norm := func(s string) string {
			s = strings.TrimPrefix(s, "m_")
			return strings.ToLower(strings.ReplaceAll(s, "_", ""))
		}
		r, ty := norm(recv), norm(typ)
		if len(r) < 3 || len(ty) < 3 {
			return false
		}
		return r == ty || strings.HasSuffix(r, ty) || strings.HasSuffix(ty, r)
	}
	cases := [][2]string{
		{"creative_meta_operator_", "CreativeMetaOperator"},
		{"m_handler", "RequestHandler"},
		{"M_handler", "Handler"},
		{"m_ab", "ab"},
		{"m_abc", "ABC"},
		{"abc", "m_abc"},
		{"abc", "M_abc"},
		{"ab_", "abc"},
		{"a_b", "a_b"},
		{"foo", "bar_foo"},
		{"my_very_long_receiver_" + strings.Repeat("x", 150), "VeryLongReceiver" + strings.Repeat("X", 150)},
		// Non-ASCII cases including 2-byte UTF-8 İ (U+0130) whose ToLower is 3 bytes (i̇).
		{"i̇", "İ"},
		{"m_café", "Café"},
		{"M_CAFÉ", "m_café"},
		{"café_srv", "Srv"},
		{"srv", "café_srv"},
		{"αβ", "αβ"},
	}
	for _, tc := range cases {
		want := ref(tc[0], tc[1])
		got := nameLikeNorm(normName(tc[0]), tc[1])
		if got != want {
			t.Errorf("nameLikeNorm(norm(%q), %q) = %v, want %v", tc[0], tc[1], got, want)
		}
		if got2 := nameLike(tc[0], tc[1]); got2 != want {
			t.Errorf("nameLike(%q, %q) = %v, want %v", tc[0], tc[1], got2, want)
		}
	}
}

func TestGoDirMatchesParity(t *testing.T) {
	ref := func(mods []goModule, ri int, dir, imp string) bool {
		if i := strings.LastIndex("/"+dir+"/", "/vendor/"); i >= 0 {
			v := ("/" + dir + "/")[i+len("/vendor/"):]
			if strings.TrimSuffix(v, "/") == imp {
				return true
			}
		}
		for _, m := range mods {
			if m.root != ri {
				continue
			}
			if m.dir != "." && dir != m.dir && !strings.HasPrefix(dir, m.dir+"/") {
				continue
			}
			rel := dir
			if m.dir != "." {
				rel = strings.TrimPrefix(strings.TrimPrefix(dir, m.dir), "/")
			} else if dir == "." {
				rel = ""
			}
			full := m.path
			if rel != "" {
				full += "/" + rel
			}
			return full == imp
		}
		return dir == imp || strings.HasSuffix(imp, "/"+dir)
	}
	mods := []goModule{
		{root: 0, dir: "tools/sub", path: "example.com/tools/sub"},
		{root: 0, dir: "tools", path: "example.com/tools"},
		{root: 0, dir: ".", path: "example.com/app"},
		{root: 1, dir: ".", path: "example.com/other"},
	}
	dirs := []string{
		".", "cmd", "tools", "tools/cmd", "tools/sub", "tools/sub/pkg", "tools2/cmd",
		"vendor", "vendor/github.com/x/y", "a/vendor/b", "a/vendor/b/vendor", "vendor/a/vendor/b",
		"github.com/x/y",
	}
	imps := []string{
		"", "example.com/app", "example.com/app/cmd", "example.com/tools",
		"example.com/tools/cmd", "example.com/tools/sub", "example.com/tools/sub/pkg",
		"example.com/app/tools/cmd", "github.com/x/y", "b", "b/vendor", "example.com/other/cmd",
		"foo/cmd",
	}
	for _, ri := range []int{-1, 0, 1, 2} {
		for _, dir := range dirs {
			for _, imp := range imps {
				if got, want := goDirMatches(mods, ri, dir, imp), ref(mods, ri, dir, imp); got != want {
					t.Errorf("goDirMatches(ri=%d, dir=%q, imp=%q) = %v, want %v", ri, dir, imp, got, want)
				}
			}
		}
	}
}

func TestGoModsInvalidation(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":         "module example.com/v1\n",
		"pkg/u.go":       "package pkg\nfunc Helper() {}\n",
		"main.go":        "package main\n",
		"sub/go.mod":     "module example.com/sub\n",
		"sub/inner/i.go": "package inner\nfunc Helper() {}\n",
	})
	m := newTestManager(t, "")
	build(t, m, root)

	srcV1 := []byte("package main\nimport \"example.com/v1/pkg\"\nfunc main() { pkg.Helper() }\n")
	srcV2 := []byte("package main\nimport \"example.com/v2/pkg\"\nfunc main() { pkg.Helper() }\n")
	mainPath := filepath.Join(root, "main.go")

	res, err := m.Definition(context.Background(), mainPath, srcV1, 3, 20, []string{root})
	if err != nil || len(res) != 1 || res[0].Path != filepath.Join(root, "pkg/u.go") {
		t.Fatalf("v1 before update: %+v %v", res, err)
	}

	// Update go.mod to a new module path and remove sub/go.mod.
	writeFiles(t, root, map[string]string{
		"go.mod": "module example.com/v2\n",
	})
	if err := os.Remove(filepath.Join(root, "sub/go.mod")); err != nil {
		t.Fatal(err)
	}
	if err := m.Update(root, []string{filepath.Join(root, "go.mod"), filepath.Join(root, "sub/go.mod")}); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)

	r, _ := m.runner(root, false)
	if got := len(r.idx.snap.Load().goMods); got != 1 {
		t.Fatalf("goMods len = %d, want 1 after deleting sub/go.mod", got)
	}
	res, err = m.Definition(context.Background(), mainPath, srcV2, 3, 20, []string{root})
	if err != nil || len(res) != 1 || res[0].Path != filepath.Join(root, "pkg/u.go") {
		t.Fatalf("v2 after update: %+v %v", res, err)
	}
}

func TestFindDefinitionsParallelTieBreakingAndGoFallback(t *testing.T) {
	// Build a multi-chunk synthetic snapshot (> 4096 files and > 32K symbols) to
	// exercise parallel workers, deterministic chunk merge order, and single-pass Go fallback.
	const nFiles = 9000
	files := make([]*fileData, 0, nFiles+2)
	for i := 0; i < nFiles; i++ {
		syms := make([]entry, 0, 6)
		for j := 0; j < 5; j++ {
			syms = append(syms, newEntry(fmt.Sprintf("Noise_%d_%d", i, j), "", KindFunction, j+1, 1))
		}
		if i%1000 == 0 {
			// Two symbols on the same line/path would tie on all keys; also test across files.
			syms = append(syms, newEntry("SharedTarget", "", KindFunction, 10, 1))
			syms = append(syms, newEntry("SharedTarget", "Alpha", KindMethod, 10, 1))
		}
		files = append(files, &fileData{
			path: fmt.Sprintf("d%02d/f%05d.go", i%10, i),
			lang: LangGo,
			syms: syms,
		})
	}
	// Fallback package directory named "mystd" with no matching go.mod import.
	files = append(files,
		&fileData{
			path: "vendor_like/mystd/a.go",
			lang: LangGo,
			syms: []entry{newEntry("FallbackFn", "", KindFunction, 5, 1), newEntry("FallbackFn", "T", KindMethod, 9, 1)},
		},
		&fileData{
			path: "go.mod",
			lang: LangGoMod,
			syms: []entry{newEntry("example.com/big", "", KindModule, 1, 1)},
		},
	)
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	var goMods []*fileData
	for _, f := range files {
		if f.lang == LangGoMod {
			goMods = append(goMods, f)
		}
	}
	snap := &snapshot{files: files, goMods: goMods}
	snaps := []rootSnap{{root: "/bigroot", snap: snap}}

	// Non-Go-import parallel lookup: run multiple times and verify exact deterministic order
	// including stable tie-breaking between symbols sharing path+line.
	src := []byte("package main\nfunc caller() { SharedTarget() }\n")
	want, err := findDefinitions(context.Background(), snaps, "/bigroot/caller.go", src, 2, 18, MaxDefinitions, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 9 {
		t.Fatalf("got %d matches, want >= 9", len(want))
	}
	for iter := 0; iter < 5; iter++ {
		got, err := findDefinitions(context.Background(), snaps, "/bigroot/caller.go", src, 2, 18, MaxDefinitions, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("iter %d len=%d, want %d", iter, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("iter %d [%d] = %+v, want %+v", iter, i, got[i], want[i])
			}
		}
	}

	// Package fallback can use a sibling's declaration, but never the
	// on-disk copy of a declaration removed from the current draft.
	fbSrc := []byte("package main\nimport \"example.org/ext/mystd\"\nfunc main() { mystd.FallbackFn() }\n")
	const saved = "/bigroot/vendor_like/mystd/a.go"
	fbRes, err := findDefinitions(t.Context(), snaps, "/bigroot/vendor_like/mystd/b.go", fbSrc, 3, 22, MaxDefinitions, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(fbRes) != 1 || fbRes[0].Path != saved || fbRes[0].Line != 5 {
		t.Fatalf("go fallback = %+v, want single package-level match at line 5", fbRes)
	}
	if got, err := findDefinitions(t.Context(), snaps, saved, fbSrc, 3, 22, MaxDefinitions, nil); err != nil || len(got) != 0 {
		t.Fatalf("go fallback after removal in draft = %+v, %v", got, err)
	}

	// Context cancellation before/during parallel scan returns ctx.Err().
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := findDefinitions(canceled, snaps, "/bigroot/caller.go", src, 2, 18, MaxDefinitions, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", err)
	}
}

func benchmarkSymbolSnapshots() []rootSnap {
	const nFiles = 10000
	files := make([]*fileData, 0, nFiles+1)
	for i := 0; i < nFiles; i++ {
		syms := make([]entry, 10)
		for j := 0; j < 10; j++ {
			syms[j] = newEntry(fmt.Sprintf("Sym_%d_%d", i, j), "Holder", KindMethod, j+1, 1)
		}
		if i == nFiles/2 {
			syms[0] = newEntry("TargetFunc", "", KindFunction, 12, 1)
		}
		files = append(files, &fileData{
			path: fmt.Sprintf("pkg%03d/file%05d.go", i/50, i),
			lang: LangGo,
			syms: syms,
		})
	}
	goMod := &fileData{
		path: "go.mod",
		lang: LangGoMod,
		syms: []entry{newEntry("example.com/bench", "", KindModule, 1, 1)},
	}
	files = append(files, goMod)
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	snap := &snapshot{files: files, goMods: []*fileData{goMod}, symbols: nFiles*10 + 1}
	return []rootSnap{{root: "/bench", snap: snap}}
}

func BenchmarkSearchSymbols(b *testing.B) {
	snaps := benchmarkSymbolSnapshots()
	for _, tc := range []struct {
		query string
		want  int
	}{{"S", 100}, {"Tar", 1}} {
		b.Run(tc.query, func(b *testing.B) {
			ctx := b.Context()
			for b.Loop() {
				if got, err := searchSymbols(ctx, snaps, tc.query, 100, nil); err != nil || len(got) != tc.want {
					b.Fatalf("got %d matches, want %d: %v", len(got), tc.want, err)
				}
			}
		})
	}
}

func BenchmarkFindDefinitions(b *testing.B) {
	snaps := benchmarkSymbolSnapshots()
	snaps[0].snap.ensureNameIndex()

	b.Run("Unqualified", func(b *testing.B) {
		src := []byte("package main\nfunc main() { TargetFunc() }\n")
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := findDefinitions(context.Background(), snaps, "/bench/main.go", src, 2, 16, MaxDefinitions, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("GoImport", func(b *testing.B) {
		src := []byte("package main\nimport \"example.com/bench/pkg100\"\nfunc main() { pkg100.TargetFunc() }\n")
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := findDefinitions(context.Background(), snaps, "/bench/main.go", src, 3, 24, MaxDefinitions, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestPendingPathsCoalesceAtLimit(t *testing.T) {
	r := &rootRunner{idx: newRootIndex(t.TempDir(), &config{}), wake: make(chan struct{}, 1)}
	paths := make([]string, minPendingPaths)
	for i := range paths {
		paths[i] = fmt.Sprintf("%d.go", i)
	}
	r.enqueue(paths)
	r.enqueue(paths)
	if r.refresh || len(r.paths) != len(paths) {
		t.Fatal("duplicate notifications exhausted the path budget")
	}
	r.idx.snap.Store(&snapshot{files: make([]*fileData, len(paths)+1)})
	r.enqueue([]string{"extra.go"})
	if r.refresh || len(r.paths) != len(paths)+1 {
		t.Fatal("a partial batch triggered a larger full listing")
	}
	r.enqueue([]string{"later.go"})
	if !r.refresh || len(r.paths) != 0 {
		t.Fatal("overflow should leave just one pending refresh")
	}
}

func TestInvalidateRecoversAfterListingFailure(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	git(t, root, "init", "-q")
	writeFiles(t, root, map[string]string{"a.go": "package p\nfunc Old() {}\n"})
	m := newTestManager(t, "")
	build(t, m, root)
	apply := func(paths ...string) Status {
		t.Helper()
		if err := m.Invalidate(root, paths...); err != nil {
			t.Fatal(err)
		}
		waitRoots(t, m, root)
		return m.Status([]string{root})[0]
	}
	writeFiles(t, root, map[string]string{
		".git/config": "[broken\n",
		"a.go":        "package p\nfunc Edited() {}\n",
		"b.go":        "package p\nfunc Added() {}\n",
	})
	if st := apply("a.go", "b.go"); st.State != StateError || !has(names(m, root), "Old") {
		t.Fatalf("failed batch lost the previous snapshot: %+v", st)
	}
	if st := apply("other.log"); st.State != StateError {
		t.Fatalf("unrelated event masked a persistent failure: %+v", st)
	}
	writeFiles(t, root, map[string]string{".git/config": ""})
	if st := apply("a.go"); st.State != StateReady || !slices.Equal(names(m, root), []string{"Added", "Edited"}) {
		t.Fatalf("failed batch was not recovered: %+v %v", st, names(m, root))
	}
	if st := apply("a.go"); st.Total != 1 {
		t.Fatalf("successful recovery left a full refresh pending: %+v", st)
	}
}

// Include the caller's wait and lookup so dropping a notification cannot
// make an edit look faster. A log and a removed temporary file share the batch.
func BenchmarkIndexEditBatch(b *testing.B) {
	root := b.TempDir()
	git(b, root, "init", "-q", "--template=")
	const count = 1024
	for i := range count {
		name := filepath.Join(root, fmt.Sprintf("file%04d.go", i))
		if err := os.WriteFile(name, []byte("package p\nfunc Fixture() {}\n"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "build.log"), nil, 0600); err != nil {
		b.Fatal(err)
	}
	m := newTestManagerWithOptions(b, Options{CacheDir: b.TempDir(), Workers: 2, HeadCheckInterval: time.Hour})
	defer m.Close()
	if err := m.Ensure(root); err != nil {
		b.Fatal(err)
	}
	if err := m.Wait(b.Context(), root); err != nil {
		b.Fatal(err)
	}
	roots := []string{root}
	paths := []string{"file0000.go", "build.log", "gone.tmp"}
	file := filepath.Join(root, paths[0])
	name, next := "Edit", "SecondEdit"
	b.ReportAllocs()
	for b.Loop() {
		if err := os.WriteFile(file, []byte("package p\nfunc "+name+"() {}\n"), 0600); err != nil {
			b.Fatal(err)
		}
		if err := m.Update(root, paths); err != nil {
			b.Fatal(err)
		}
		if err := m.Wait(b.Context(), root); err != nil {
			b.Fatal(err)
		}
		if _, n, err := m.Lookup(b.Context(), name, nil, roots); err != nil || n != 1 {
			b.Fatalf("%s count=%d error=%v", name, n, err)
		}
		name, next = next, name
	}
	if st := m.Status(roots)[0]; st.State != StateReady || st.Files != count || st.Symbols != count {
		b.Fatalf("after edits: %+v", st)
	}
}

func TestFileBatchListsOnlyNewIndexCandidates(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	git(t, root, "init", "-q")
	writeFiles(t, root, map[string]string{
		"known.go":            "package p\nfunc Before() {}\n",
		".gitignore":          "kitex_gen/\n",
		"kitex_gen/client.go": "package p\nfunc GeneratedClient() {}\n",
	})
	m := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), Include: []string{"kitex_gen"}})
	defer m.Close()
	build(t, m, root)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	logPath := filepath.Join(bin, "calls")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", logPath, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	apply := func(paths ...string) []string {
		t.Helper()
		if err := os.WriteFile(logPath, nil, 0600); err != nil {
			t.Fatal(err)
		}
		updateAndWait(t, m, root, paths...)
		out, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Collect(strings.Lines(string(out)))
	}

	writeFiles(t, root, map[string]string{
		"known.go": "package p\nfunc AfterEdit() {}\n",
		"log.txt":  "unindexed\n",
	})
	if calls := apply("known.go", "log.txt", "gone.tmp"); len(calls) != 0 {
		t.Errorf("known edit and log churn invoked git: %q", calls)
	}
	if got := names(m, root); !has(got, "AfterEdit") || has(got, "Before") {
		t.Fatalf("known edit: %v", got)
	}

	writeFiles(t, root, map[string]string{
		"new/sub/a.go": "package sub\nfunc InTree() {}\n",
		"new.go":       "package p\nfunc BesideTree() {}\n",
	})
	calls := apply("new/sub/a.go", "new.go", "new/sub", "new", "known.go")
	var listings []string
	for _, cmd := range calls {
		if strings.Contains(cmd, "ls-files") {
			listings = append(listings, cmd)
		}
	}
	if len(listings) != 1 || strings.Count(listings[0], ":(literal)") != 2 || strings.Contains(listings[0], "new/") {
		t.Errorf("expected one listing of new and new.go: %q", listings)
	}
	if got := names(m, root); !has(got, "InTree") || !has(got, "BesideTree") {
		t.Fatalf("new subtree: %v", got)
	}
	if err := os.Remove(filepath.Join(root, "known.go")); err != nil {
		t.Fatal(err)
	}
	if calls := apply("known.go"); len(calls) != 0 {
		t.Errorf("deleting ordinary source with generated files invoked git: %q", calls)
	}
	if got := names(m, root); has(got, "AfterEdit") || !has(got, "GeneratedClient") {
		t.Fatalf("unrelated deletion changed generated symbols: %v", got)
	}
	writeFiles(t, root, map[string]string{"kitex_gen/client.go": "package p\nfunc UpdatedClient() {}\n"})
	apply("kitex_gen")
	if got := names(m, root); !has(got, "UpdatedClient") || has(got, "GeneratedClient") {
		t.Fatalf("generated subtree update: %v", got)
	}
}

func TestPlainIncrementalListingHonorsHiddenAncestors(t *testing.T) {
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"replace/old.go": "package p\nfunc Original() {}\n"})
	m := newTestManager(t, "")
	build(t, m, root)
	writeFiles(t, root, map[string]string{
		"src/.cache/deep/b.go": "package p\nfunc HiddenSymbol() {}\n",
		"src/visible.go":       "package p\nfunc VisibleSymbol() {}\n",
		"nested/.git":          "gitdir: /nowhere\n",
		"nested/src/b.go":      "package p\nfunc NestedSymbol() {}\n",
	})
	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{
		"old.go": "package p\nfunc OutsideReplacement() {}\n",
		"new.go": "package p\nfunc OutsideNew() {}\n",
	})
	if err := os.RemoveAll(filepath.Join(root, "replace")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"replace", "link"} {
		if err := os.Symlink(outside, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	updateAndWait(t, m, root, "src/.cache/deep/b.go", "src/visible.go", "nested/src/b.go", "replace", "link/new.go")
	if got := names(m, root); len(got) != 1 || !has(got, "VisibleSymbol") {
		t.Fatalf("incremental listing disagrees with plain recursive walk: %v", got)
	}
	writeFiles(t, root, map[string]string{"src/.git": "gitdir: ../admin\n"})
	if err := m.Invalidate(root, "src/visible.go"); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	if got := names(m, root); len(got) != 0 {
		t.Fatalf("known file kept after its parent became a checkout: %v", got)
	}
}

func TestTrackedFileUnderReplacedDirectory(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	git(t, root, "init", "-q")
	writeFiles(t, root, map[string]string{"src/a.go": "package p\nfunc Before() {}\n"})
	git(t, root, "add", "src/a.go")
	m := newTestManager(t, "")
	build(t, m, root)
	outside := t.TempDir()
	writeFiles(t, outside, map[string]string{"a.go": "package p\nfunc OutsideReplacement() {}\n"})
	if err := os.RemoveAll(filepath.Join(root, "src")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "src")); err != nil {
		t.Fatal(err)
	}
	// Both a delayed file event and the tracked name in git ls-files can
	// outlive the original directory.
	updateAndWait(t, m, root, "src/a.go")
	if got := names(m, root); len(got) != 0 {
		t.Errorf("delayed file event followed directory symlink: %v", got)
	}
	if err := m.Refresh(root); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, root)
	if got := names(m, root); len(got) != 0 {
		t.Errorf("git listing followed directory symlink: %v", got)
	}
}
