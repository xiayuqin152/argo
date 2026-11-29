package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func scopeCard(dir string, paths ...string) *taskCard {
	return &taskCard{Workdir: dir, Report: &providers.TaskReport{Changed: paths}}
}

func scopeRepoFixture(t *testing.T, root string) {
	t.Helper()
	write(t, filepath.Join(root, "one"), "one\n")
	write(t, filepath.Join(root, "two"), "two\n")
	git(t, root, "init", "-q")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "initial")
}

func scopeGitWrapper(t *testing.T, body string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	path := filepath.Join(bin, "git")
	write(t, path, "#!/bin/sh\n"+body)
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCOPE_TEST_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

func assertScopeStrings(t *testing.T, got []pathScope, want ...string) {
	t.Helper()
	actual := make([]string, len(got))
	for i, s := range got {
		actual[i] = scopeString(s)
	}
	if !reflect.DeepEqual(actual, want) {
		t.Fatalf("scopes = %v, want %v", actual, want)
	}
}

// Different cards introduce different paths in the same checkout. A detail
// response asks HEAD once per worktree, including the lead's changes.
func TestWithScopesBatchesHEADQueries(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	scopeRepoFixture(t, a)
	scopeRepoFixture(t, b)
	log := filepath.Join(base, "git-calls")
	t.Setenv("SCOPE_TEST_CALLS", log)
	scopeGitWrapper(t, "printf '%s\\n' \"$PWD\" >> \"$SCOPE_TEST_CALLS\"\nexec \"$SCOPE_TEST_GIT\" \"$@\"\n")
	v := teamView{CWD: a, Changes: []fileView{{Path: filepath.Join(a, "one")}}}
	for _, dir := range []string{a, b} {
		for _, name := range []string{"two", "missing", "one"} {
			v.Members = append(v.Members, memberView{Task: scopeCard(dir, name, name)})
		}
	}
	got := withScopes(context.Background(), v)
	assertScopeStrings(t, []pathScope{got.Changes[0].pathScope}, "checkout/head")
	for i, member := range got.Members {
		want := "checkout/head"
		if i%3 == 1 {
			want = "checkout/new"
		}
		assertScopeStrings(t, member.Task.ChangedScopes, want, want)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, root := range strings.Fields(string(raw)) {
		counts[root]++
	}
	if counts[a] != 1 || counts[b] != 1 || len(counts) != 2 {
		t.Fatalf("HEAD queries per worktree = %v, want one each", counts)
	}
}

func TestMemberWithScopesBatchesHEADQueries(t *testing.T) {
	root := t.TempDir()
	scopeRepoFixture(t, root)
	log := filepath.Join(t.TempDir(), "git-calls")
	t.Setenv("SCOPE_TEST_CALLS", log)
	scopeGitWrapper(t, "printf 'call\\n' >> \"$SCOPE_TEST_CALLS\"\nexec \"$SCOPE_TEST_GIT\" \"$@\"\n")
	v := memberDetail{checkout: root, Task: scopeCard(root, "two"), Changes: []changeView{{Path: filepath.Join(root, "one")}}}
	got := memberWithScopes(context.Background(), v)
	assertScopeStrings(t, got.Task.ChangedScopes, "checkout/head")
	raw, err := os.ReadFile(log)
	if err != nil || string(raw) != "call\n" {
		t.Fatalf("HEAD calls = %q, err = %v; want one", raw, err)
	}
}

func TestWithScopesPreservesPositionsAndCopies(t *testing.T) {
	base := t.TempDir()
	a, b, nested := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "a", "nested")
	scopeRepoFixture(t, a)
	for _, name := range []string{"gone/old", "line\nbreak", "line\rbreak"} {
		write(t, filepath.Join(a, name), "tracked\n")
	}
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "names")
	git(t, a, "worktree", "add", "-qb", "other", b)
	git(t, b, "rm", "-q", "one")
	git(t, b, "commit", "-qm", "remove one")
	scopeRepoFixture(t, nested)
	if err := os.RemoveAll(filepath.Join(a, "gone")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	for name, target := range map[string]string{link: a, filepath.Join(a, "linked-file"): filepath.Join(b, "two")} {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	card := scopeCard(link, "one", filepath.Join(a, "one"), "gone/old", "linked-file", "line\nbreak", "line\rbreak", "../outside", "nested/one", filepath.Join(b, "one"))
	v := teamView{CWD: a, Changes: []fileView{{Path: filepath.Join(a, "one")}, {Path: filepath.Join(b, "two")}, {Path: "relative"}},
		Members: []memberView{{Task: card}, {Task: card}, {Task: scopeCard(b, filepath.Join(a, "one"), "one")}, {Task: scopeCard("", "relative", filepath.Join(a, "two"))}, {}}}
	before, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	got := withScopes(context.Background(), v)
	for _, i := range []int{0, 1} {
		assertScopeStrings(t, got.Members[i].Task.ChangedScopes, "checkout/head", "checkout/head", "checkout/head", "repo/head", "checkout/?", "checkout/?", "outside/new", "repo/head", "repo/new")
	}
	assertScopeStrings(t, got.Members[2].Task.ChangedScopes, "repo/head", "checkout/new")
	assertScopeStrings(t, got.Members[3].Task.ChangedScopes, "/?", "repo/head")
	assertScopeStrings(t, []pathScope{got.Changes[0].pathScope, got.Changes[1].pathScope, got.Changes[2].pathScope}, "checkout/head", "repo/head", "/?")
	if got.Members[0].Task == card || got.Members[0].Task == got.Members[1].Task {
		t.Fatal("response shares mutable task cards")
	}
	*got.Members[0].Task.ChangedScopes[0].Head = false
	got.Members[0].Task.ChangedScopes[1].Scope = "mutated"
	got.Changes[0].Scope = "mutated"
	got.Members[0].Name = "mutated"
	assertScopeStrings(t, got.Members[1].Task.ChangedScopes[:2], "checkout/head", "checkout/head")
	after, err := json.Marshal(v)
	if err != nil || string(before) != string(after) {
		t.Fatalf("cached view changed: %v", err)
	}
}

// A failed batch must not hide a previously cached complete card, nor expose
// partial HEAD results for a card whose original per-root query would fail.
func TestWithScopesRetainsCachedGroupsOnGitFailure(t *testing.T) {
	root := t.TempDir()
	scopeRepoFixture(t, root)
	withScopes(context.Background(), teamView{Members: []memberView{{Task: scopeCard(root, "one")}}})
	v := teamView{Members: []memberView{{Task: scopeCard(root, "one")}, {Task: scopeCard(root, "two")}, {Task: scopeCard(root, "one", "two")}, {Task: scopeCard(root, "one", "line\nbreak")}}}
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	got := withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[0].Task.ChangedScopes, "checkout/head")
	assertScopeStrings(t, got.Members[1].Task.ChangedScopes, "checkout/?")
	assertScopeStrings(t, got.Members[2].Task.ChangedScopes, "checkout/?", "checkout/?")
	assertScopeStrings(t, got.Members[3].Task.ChangedScopes, "checkout/head", "checkout/?")
	t.Setenv("PATH", path)
	got = withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[1].Task.ChangedScopes, "checkout/head")
	assertScopeStrings(t, got.Members[2].Task.ChangedScopes, "checkout/head", "checkout/head")
}

func TestWithScopesRefreshesBetweenRequests(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	scopeRepoFixture(t, a)
	scopeRepoFixture(t, b)
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(a, "one"), link); err != nil {
		t.Fatal(err)
	}
	v := teamView{Members: []memberView{{Task: scopeCard(a, link, "new")}}}
	got := withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[0].Task.ChangedScopes, "checkout/head", "checkout/new")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b, "one"), link); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(a, "new"), "new\n")
	git(t, a, "add", "new")
	git(t, a, "commit", "-qm", "new")
	got = withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[0].Task.ChangedScopes, "repo/head", "checkout/head")
	if err := os.RemoveAll(filepath.Join(b, ".git")); err != nil {
		t.Fatal(err)
	}
	got = withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[0].Task.ChangedScopes, "outside/new", "checkout/head")
}

func TestWithScopesDoesNotCacheHeadMovedDuringQuery(t *testing.T) {
	root := t.TempDir()
	scopeRepoFixture(t, root)
	old := git(t, root, "rev-parse", "HEAD")
	write(t, filepath.Join(root, "new"), "new\n")
	git(t, root, "add", "new")
	git(t, root, "commit", "-qm", "new")
	t.Setenv("SCOPE_TEST_TARGET", old)
	t.Setenv("SCOPE_TEST_RESULT", filepath.Join(t.TempDir(), "result"))
	path := os.Getenv("PATH")
	scopeGitWrapper(t, "\"$SCOPE_TEST_GIT\" \"$@\" > \"$SCOPE_TEST_RESULT\" || exit $?\n\"$SCOPE_TEST_GIT\" update-ref HEAD \"$SCOPE_TEST_TARGET\" || exit $?\ncat \"$SCOPE_TEST_RESULT\"\n")
	v := teamView{Members: []memberView{{Task: scopeCard(root, "new")}}}
	got := withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[0].Task.ChangedScopes, "checkout/head")
	t.Setenv("PATH", path)
	got = withScopes(context.Background(), v)
	assertScopeStrings(t, got.Members[0].Task.ChangedScopes, "checkout/new")
}

func TestWithScopesKeepsHeadCacheBound(t *testing.T) {
	root := t.TempDir()
	scopeRepoFixture(t, root)
	paths := make([]string, maxHeadPaths+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("missing-%d", i)
	}
	v := teamView{Members: []memberView{{Task: scopeCard(root, paths[:maxHeadPaths]...)}, {Task: scopeCard(root, paths[maxHeadPaths:]...)}}}
	got := withScopes(context.Background(), v)
	for _, m := range got.Members {
		for _, s := range m.Task.ChangedScopes {
			if scopeString(s) != "checkout/new" {
				t.Fatalf("large response lost a scope: %s", scopeString(s))
			}
		}
	}
	headObjects.mu.Lock()
	defer headObjects.mu.Unlock()
	if entry := headObjects.repos[root]; entry != nil && len(entry.has) > maxHeadPaths {
		t.Fatalf("response retained %d paths in shared HEAD cache (max %d)", len(entry.has), maxHeadPaths)
	}
}
