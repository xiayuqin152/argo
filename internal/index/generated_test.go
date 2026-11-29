package index

import (
	"os"
	"path/filepath"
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

	m, err := NewManager(Options{CacheDir: t.TempDir(), Workers: 2, SaveDelay: 20 * time.Millisecond, HeadCheckInterval: time.Millisecond,
		Include: []string{"kitex_gen", "api/gen-cpp"}})
	if err != nil {
		t.Fatal(err)
	}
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

	capped, err := NewManager(Options{CacheDir: t.TempDir(), Workers: 2, HeadCheckInterval: time.Millisecond, Include: []string{"kitex_gen"}, MaxGenerated: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { capped.Close() })
	build(t, capped, root)
	if st := capped.Status([]string{root})[0]; st.Generated != 1 || !st.GeneratedTruncated {
		t.Fatalf("capped: %+v", st)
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
