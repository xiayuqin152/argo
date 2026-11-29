package worktreesetup

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// FT128-03: what a fresh worktree of an unconfigured repository lacks.
func TestHintListsMissingUntrackedFilesAndDependencyCommands(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".env.example"), "tracked")
	writeFile(t, filepath.Join(repo, "package-lock.json"), "{}")
	writeFile(t, filepath.Join(repo, "uv.lock"), "")
	gitRun(t, repo, "add", ".env.example", "package-lock.json", "uv.lock")
	gitRun(t, repo, "commit", "-qm", "tracked candidates")
	for _, f := range []string{".env", ".env.docker", ".env[1]", ".env.本地", "app.local.yaml", "config/local.json", "notes.txt", "node_modules/x/index.js", ".venv/pyvenv.cfg"} {
		writeFile(t, filepath.Join(repo, f), "x")
	}
	outside := filepath.Join(t.TempDir(), "secret")
	writeFile(t, outside, "x")
	if err := os.Symlink(outside, filepath.Join(repo, ".env.out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(repo, ".env.link")); err != nil {
		t.Fatal(err)
	}
	wt := testWorktree(t, repo, "feat/hint")
	writeFile(t, filepath.Join(wt, ".env.docker"), "already here")
	// Tracked, gone from the worktree: still not something to copy.
	if err := os.Remove(filepath.Join(wt, ".env.example")); err != nil {
		t.Fatal(err)
	}
	// Reach the worktree through a symlinked parent, as macOS /tmp does.
	link := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(filepath.Dir(wt), link); err != nil {
		t.Fatal(err)
	}

	h, err := HintFor(filepath.Join(link, filepath.Base(wt)))
	if err != nil {
		t.Fatal(err)
	}
	want := Hint{
		Repo: realPath(t, repo), Show: true,
		Files: []string{".env", ".env.link", ".env.本地", ".env[1]", "app.local.yaml", "config/local.json"},
		Copy:  []string{".env", ".env.link", ".env.本地", `.env\[1]`, "app.local.yaml", "config/local.json"},
		Deps:  []Dep{{Dir: ".venv", Init: "uv sync"}, {Dir: "node_modules", Init: "npm ci"}},
	}
	if !reflect.DeepEqual(h, want) {
		t.Fatalf("hint\n got %#v\nwant %#v", h, want)
	}
}

// The suggested pattern must copy exactly the listed file, even when its name
// is also a glob that matches a tracked sibling.
func TestHintPatternCopiesGlobNamedFileOnly(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".env1"), "tracked")
	gitRun(t, repo, "add", ".env1")
	gitRun(t, repo, "commit", "-qm", "glob sibling")
	writeFile(t, filepath.Join(repo, ".env[1]"), "SECRET=1")
	wt := testWorktree(t, repo, "feat/glob")

	h, err := HintFor(wt)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.Files, []string{".env[1]"}) {
		t.Fatalf("files %v", h.Files)
	}
	results, err := copyWorktreeFiles(repo, wt, Config{Copy: h.Copy})
	if err != nil {
		t.Fatalf("copy: %v %+v", err, results)
	}
	if got := readFile(t, filepath.Join(wt, ".env[1]")); got != "SECRET=1" {
		t.Fatalf(".env[1] = %q, results %+v", got, results)
	}
}

func TestHintSilentWhenConfiguredDismissedOrNothingMissing(t *testing.T) {
	testEnv(t)
	cases := []struct {
		name   string
		setup  func(t *testing.T, repo string)
		reason string
	}{
		{"configured", func(t *testing.T, repo string) {
			if _, err := SaveConfig(repo, Config{Init: "make"}); err != nil {
				t.Fatal(err)
			}
		}, "configured"},
		{"dismissed", func(t *testing.T, repo string) {
			if err := DismissHint(repo); err != nil {
				t.Fatal(err)
			}
			// Clearing the settings later keeps the choice.
			if _, err := SaveConfig(repo, Config{}); err != nil {
				t.Fatal(err)
			}
		}, "dismissed"},
		{"nothing", func(t *testing.T, repo string) {}, "nothing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := testRepo(t)
			if c.name != "nothing" {
				writeFile(t, filepath.Join(repo, ".env"), "x")
			}
			wt := testWorktree(t, repo, "feat/"+c.name)
			c.setup(t, repo)
			h, err := HintFor(wt)
			if err != nil {
				t.Fatal(err)
			}
			if h.Show || h.Reason != c.reason || h.Files != nil {
				t.Fatalf("%+v", h)
			}
		})
	}
	repo := testRepo(t)
	if h, err := HintFor(repo); err != nil || h.Show || h.Reason != "not_worktree" {
		t.Fatalf("primary checkout: %+v %v", h, err)
	}
}

// A failed write reports the error, leaves nothing behind, and a retry works.
func TestDismissHintWriteFailureLeavesNoResidue(t *testing.T) {
	base := testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".env"), "x")
	wt := testWorktree(t, repo, "feat/dismiss")
	if _, err := PortBase(); err != nil { // creates the state dir and lock
		t.Fatal(err)
	}
	dir := filepath.Join(base, "state", "loom")
	before, _ := os.ReadDir(dir)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	err := DismissHint(wt)
	os.Chmod(dir, 0700) //nolint:errcheck
	if err == nil {
		t.Fatal("dismiss into a read-only state dir succeeded")
	}
	if after, _ := os.ReadDir(dir); len(after) != len(before) {
		t.Fatalf("residue: %v -> %v", before, after)
	}
	if h, _ := HintFor(wt); !h.Show {
		t.Fatalf("failed dismiss took effect: %+v", h)
	}
	if err := DismissHint(wt); err != nil {
		t.Fatal(err)
	}
	if h, _ := HintFor(wt); h.Show || h.Reason != "dismissed" {
		t.Fatalf("retry: %+v", h)
	}
}
