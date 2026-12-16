package index

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// WF-12: git-ignored generated code is indexed only from the directories
// Include names, counted in Status and capped by MaxGenerated.
func TestIncludeIndexesNamedIgnoredDirectories(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".gitignore":                        "kitex_gen/\nbuild/\napi/gen-cpp/\n",
		"main.go":                           "package main\nfunc Main() {}\n",
		"kitex_gen/svc/client.go":           "package svc\nfunc KitexClient() {}\n",
		"kitex_gen/svc/server.go":           "package svc\nfunc KitexServer() {}\n",
		"build/out.go":                      "package build\nfunc BuildOut() {}\n",
		"api/gen-cpp/svc.h":                 "int GenCpp();\n",
		"svc/kitex_gen/deep.go":             "package kg\nfunc DeepKitex() {}\n",
		"svc/kitex_gen/node_modules/x/m.go": "package m\nfunc InNodeModules() {}\n",
	})
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "init")

	plain := newTestManager(t, "")
	build(t, plain, root)
	if n := names(plain, root); has(n, "KitexClient") || !has(n, "Main") {
		t.Fatalf("without include: %v", n)
	}
	if st := plain.Status([]string{root})[0]; st.Generated != 0 {
		t.Fatalf("without include: %+v", st)
	}

	m := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), Workers: 2, SaveDelay: 20 * time.Millisecond, HeadCheckInterval: time.Millisecond,
		Include: []string{"kitex_gen", "api/gen-cpp"}})
	t.Cleanup(func() { m.Close() })
	build(t, m, root)
	n := names(m, root)
	for _, want := range []string{"Main", "KitexClient", "KitexServer", "GenCpp", "DeepKitex"} {
		if !has(n, want) {
			t.Fatalf("missing %s: %v", want, n)
		}
	}
	if has(n, "BuildOut") || has(n, "InNodeModules") {
		t.Fatalf("an ignored directory not in Include was indexed: %v", n)
	}
	if st := m.Status([]string{root})[0]; st.Generated != 4 || st.GeneratedTruncated {
		t.Fatalf("status: %+v", st)
	}

	capped := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), Workers: 2, HeadCheckInterval: time.Millisecond, Include: []string{"kitex_gen"}, MaxGenerated: 1})
	t.Cleanup(func() { capped.Close() })
	build(t, capped, root)
	if st := capped.Status([]string{root})[0]; st.Generated != 1 || !st.GeneratedTruncated {
		t.Fatalf("capped: %+v", st)
	}
}

func TestFirstGeneratedFileNotification(t *testing.T) {
	needGit(t)
	for _, tc := range []struct {
		event, include string
	}{
		{"pkg/kitex_gen/svc/client.go", "kitex_gen"},
		{"pkg/kitex_gen", "pkg/kitex_gen"},
		{"pkg", "kitex_gen"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			root := t.TempDir()
			git(t, root, "init", "-q")
			writeFiles(t, root, map[string]string{".gitignore": "kitex_gen/\n", "old.go": "package p\n"})
			m := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), Include: []string{tc.include}})
			defer m.Close()
			build(t, m, root)
			writeFiles(t, root, map[string]string{
				"pkg/kitex_gen/svc/client.go": "package p\nfunc NewClient() {}\n",
				"pkg/sibling.go":              "package p\nfunc Sibling() {}\n",
			})
			if err := m.Invalidate(root, tc.event, filepath.Join(root, "pkg/sibling.go")); err != nil {
				t.Fatal(err)
			}
			waitRoots(t, m, root)
			st := m.Status([]string{root})[0]
			if st.State != StateReady || st.Generated != 1 || st.Files != 3 || st.Total != 2 ||
				!slices.Equal(names(m, root), []string{"NewClient", "Sibling"}) {
				t.Fatalf("want only the two new files examined: %+v %v", st, names(m, root))
			}
		})
	}
}

func TestGeneratedFilesAtLimit(t *testing.T) {
	needGit(t)
	root := t.TempDir()
	git(t, root, "init", "-q")
	writeFiles(t, root, map[string]string{
		".gitignore": "gen/\n",
		"main.go":    "package p\n",
		"gen/0.go":   "package p\n",
		"gen/a.go":   "package p\nfunc First() {}\n",
		"gen/b.go":   "package p\nfunc Extra() {}\n",
	})
	// An unstaged deletion must free a slot even when ordinary files
	// alone fall below MaxFiles.
	git(t, root, "add", "main.go")
	m := newTestManagerWithOptions(t, Options{CacheDir: t.TempDir(), Include: []string{"gen"}, MaxFiles: 2, MaxGenerated: 2})
	defer m.Close()
	build(t, m, root)
	notify := func(p string, truncated bool) Status {
		t.Helper()
		if err := m.Invalidate(root, p); err != nil {
			t.Fatal(err)
		}
		waitRoots(t, m, root)
		st := m.Status([]string{root})[0]
		if st.State != StateReady || st.Generated != 2 || st.GeneratedTruncated != truncated || !has(names(m, root), "First") {
			t.Fatalf("after notifying %s: %+v %v", p, st, names(m, root))
		}
		return st
	}
	if err := os.Remove(filepath.Join(root, "main.go")); err != nil {
		t.Fatal(err)
	}
	notify("main.go", true)
	writeFiles(t, root, map[string]string{"gen/c.go": "package p\nfunc Later() {}\n"})
	if st := notify("gen/c.go", true); st.Total != 0 {
		t.Fatalf("a later candidate rechecked %d files at capacity", st.Total)
	}
	for _, p := range []string{"gen/b.go", "gen/c.go"} {
		if err := os.Remove(filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
		notify(p, p == "gen/b.go")
	}
}

func TestIncludeEntriesAreRelativeDirectories(t *testing.T) {
	for _, bad := range []string{"", "/abs", "../up", "a/../b", "*_gen", "a/", "."} {
		if _, err := NewManager(Options{CacheDir: t.TempDir(), Include: []string{bad}}); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"index":{"include":["kitex_gen","**/gen"]}}`), 0o600)
	if _, err := LoadInclude(); err == nil || !strings.Contains(err.Error(), "**/gen") {
		t.Fatalf("glob in config: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"index":{"include":["kitex_gen"]}}`), 0o600)
	if got, err := LoadInclude(); err != nil || len(got) != 1 || got[0] != "kitex_gen" {
		t.Fatalf("load: %v %v", got, err)
	}
}
