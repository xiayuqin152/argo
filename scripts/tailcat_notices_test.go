package scripts

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// TestTailcatNoticesRebuildIsSafeForGoTraversal runs the collector against a
// fixture module graph. The fixture covers the notice names used by the locked
// Tailcat graph and a source file with a notice prefix (license_test.go). A
// source file in the output would make Go resolve the generated
// '<module>@<version>' directory as a package, so `go list ./...` and
// `go vet ./...` would fail in an otherwise valid build tree.
func TestTailcatNoticesRebuildIsSafeForGoTraversal(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required for the Tailcat build")
	}
	goTool := testGoCommand(t)
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	for _, d := range []string{"home", "tmp", "modcache"} {
		if err := os.MkdirAll(filepath.Join(tmp, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(root, name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile("tailcat-notices.py")
	if err != nil {
		t.Fatal(err)
	}
	write(repo, "scripts/tailcat-notices.py", string(script))
	write(repo, "tools/tailcat-helper/build-tags.txt", "fixture\n")
	write(repo, "tools/tailcat-helper/go.mod", "module argo-tailcat-helper\n\ngo 1.21\n\nrequire example.com/licensed v0.0.0\n\nreplace example.com/licensed => ../licensed\n")
	write(repo, "tools/tailcat-helper/main.go", "package main\n\nimport _ \"example.com/licensed\"\n\nfunc main() {}\n")
	write(repo, "tools/licensed/go.mod", "module example.com/licensed\n\ngo 1.21\n")
	write(repo, "tools/licensed/licensed.go", "package licensed\n")
	notices := map[string]string{
		"LICENSE":         "fixture license\n",
		"PATENTS":         "fixture patents\n",
		"NOTICE":          "fixture notice\n",
		"LICENSE.md":      "fixture markdown license\n",
		"COPYING":         "fixture copying\n",
		"license_test.go": "package licensed\n\nimport \"testing\"\n\nfunc TestLicense(t *testing.T) {}\n",
	}
	for name, content := range notices {
		write(repo, filepath.Join("tools/licensed", name), content)
	}
	out := filepath.Join(tmp, "licenses")
	env := collectorEnv(tmp, goTool)
	run := func() []byte {
		t.Helper()
		cmd := exec.Command(python, filepath.Join(repo, "scripts/tailcat-notices.py"), out)
		cmd.Env = env
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("collect notices: %v\n%s", err, b)
		}
		manifest, err := os.ReadFile(filepath.Join(out, "modules.json"))
		if err != nil {
			t.Fatal(err)
		}
		return manifest
	}
	first := run()

	var entries []struct {
		Module  string
		Version string
		Files   []string
	}
	if err := json.Unmarshal(first, &entries); err != nil {
		t.Fatalf("modules.json: %v\n%s", err, first)
	}
	var licensed *struct {
		Module  string
		Version string
		Files   []string
	}
	for i := range entries {
		if entries[i].Module == "example.com/licensed" {
			licensed = &entries[i]
		}
	}
	if licensed == nil {
		t.Fatalf("licensed module missing from %s", first)
	}
	var names []string
	for _, file := range licensed.Files {
		names = append(names, filepath.Base(file))
		want, ok := notices[filepath.Base(file)]
		if !ok {
			t.Errorf("unexpected notice %s", file)
			continue
		}
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	sort.Strings(names)
	if want := []string{"COPYING", "LICENSE", "LICENSE.md", "NOTICE", "PATENTS"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("collected notices %v, want %v", names, want)
	}
	if err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".go") {
			t.Errorf("source file reached the license output: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A repeat run must not keep files from an older collector or from a
	// module that is no longer in the graph.
	stale := filepath.Join(out, filepath.Dir(filepath.FromSlash(licensed.Files[0])), "license_test.go")
	if err := os.WriteFile(stale, []byte("package licensed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	staleModule := filepath.Join(out, "stale.example_mod@v1.0.0")
	if err := os.MkdirAll(staleModule, 0755); err != nil {
		t.Fatal(err)
	}
	second := run()
	if !bytes.Equal(first, second) {
		t.Fatalf("modules.json changed between identical runs:\n%s\n%s", first, second)
	}
	for _, path := range []string{stale, staleModule} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("stale output survived a rebuild: %s (%v)", path, err)
		}
	}

	// The generated tree must coexist with a real Go module: the original
	// failure was `go list ./...` / `go vet ./...` on the built repository.
	probe := filepath.Join(tmp, "probe")
	if err := copyTree(out, filepath.Join(probe, "bin/tailcat-licenses")); err != nil {
		t.Fatal(err)
	}
	write(probe, "go.mod", "module probe\n\ngo 1.21\n")
	write(probe, "main.go", "package main\n\nfunc main() {}\n")
	runGo := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(goTool, args...)
		cmd.Dir = probe
		cmd.Env = env
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		return b
	}
	if listed := runGo("list", "./..."); strings.Contains(string(listed), "tailcat-licenses") {
		t.Fatalf("go list traversed the license output:\n%s", listed)
	}
	runGo("vet", "./...")
}

func collectorEnv(tmp, goTool string) []string {
	drop := map[string]bool{
		"TAILCAT_MODCACHE": true, "GOOS": true, "GOARCH": true,
		"CGO_ENABLED": true, "GOFLAGS": true, "GOMODCACHE": true,
		"GOPROXY": true, "GOTOOLCHAIN": true, "GOCACHE": true, "GOWORK": true,
		"HOME": true, "XDG_CONFIG_HOME": true, "XDG_CACHE_HOME": true, "TMPDIR": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !drop[name] {
			env = append(env, kv)
		}
	}
	return append(env,
		"TAILCAT_GO="+goTool,
		"GOFLAGS=-buildvcs=false",
		"GOTOOLCHAIN=local",
		"GOPROXY=off",
		"GOMODCACHE="+filepath.Join(tmp, "modcache"),
		"GOCACHE="+filepath.Join(tmp, "gocache"),
		"HOME="+filepath.Join(tmp, "home"),
		"TMPDIR="+filepath.Join(tmp, "tmp"),
	)
}

func testGoCommand(t *testing.T) string {
	t.Helper()
	if path, err := exec.LookPath("go"); err == nil {
		return path
	}
	path := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	t.Skip("go command not found")
	return ""
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0644)
	})
}
