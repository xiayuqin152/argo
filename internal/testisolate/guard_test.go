package testisolate

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate repository")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func TestReadOnlyHomeSentinel(t *testing.T) {
	for _, tc := range []struct{ pkg, test string }{
		{"./cmd/loomd", "TestDefaultInstallUsesPrivateTestContext"},
		{"./internal/workspace", "TestDefaultWorktreeSetupUsesPrivateTestContext"},
	} {
		t.Run(tc.pkg, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			bin := filepath.Join(tmp, "package.test")
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			build := exec.CommandContext(ctx, "go", "test", "-c", "-o", bin, tc.pkg)
			build.Dir = repoRoot(t)
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("compile sentinel case: %v\n%s", err, out)
			}
			sentinel := filepath.Join(tmp, "real-home-sentinel")
			roots := map[string]string{"HOME": sentinel}
			for key, dir := range map[string]string{"XDG_DATA_HOME": ".local/share", "XDG_STATE_HOME": ".local/state", "XDG_CONFIG_HOME": ".config", "XDG_CACHE_HOME": ".cache", "XDG_RUNTIME_DIR": "run"} {
				roots[key] = filepath.Join(sentinel, dir)
				if err := os.MkdirAll(roots[key], 0700); err != nil {
					t.Fatal(err)
				}
			}
			marker := filepath.Join(sentinel, "do-not-write")
			if err := os.WriteFile(marker, []byte("sentinel\n"), 0400); err != nil {
				t.Fatal(err)
			}
			if err := filepath.WalkDir(sentinel, func(p string, e os.DirEntry, err error) error {
				if err == nil && e.IsDir() {
					return os.Chmod(p, 0500)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = filepath.WalkDir(sentinel, func(p string, e os.DirEntry, err error) error {
					if err == nil && e.IsDir() {
						return os.Chmod(p, 0700)
					}
					return err
				})
			})
			before := snapshot(t, sentinel)
			cmd := exec.CommandContext(ctx, bin, "-test.v", "-test.run=^"+tc.test+"$")
			for _, entry := range os.Environ() {
				key, _, _ := strings.Cut(entry, "=")
				if _, replace := roots[key]; !replace && key != "LOOM_TEST_HOME" && key != "LOOM_TEST_CLIS" {
					cmd.Env = append(cmd.Env, entry)
				}
			}
			for key, value := range roots {
				cmd.Env = append(cmd.Env, key+"="+value)
			}
			// An inherited CLI marker must not bypass HOME/XDG isolation.
			cmd.Env = append(cmd.Env, "LOOM_TEST_CLIS="+sentinel)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("private default-path case: %v\n%s", err, out)
			}
			if after := snapshot(t, sentinel); !reflect.DeepEqual(before, after) {
				t.Fatalf("read-only HOME sentinel changed: before=%v after=%v", before, after)
			}
		})
	}
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		out[p] = info.Mode().String() + "/" + info.ModTime().String()
		if !e.IsDir() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[p] += "/" + string(b)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// Every package with tests runs them under Main: a private HOME/XDG and no
// reachable agent CLI or model account. A package whose test, or the code it
// tests, starts a process or touches the default directories would otherwise
// reach the developer's real ones.
func TestEveryTestPackageUsesPrivateMain(t *testing.T) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = repoRoot(t)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	type pkg struct {
		ImportPath, Dir           string
		TestGoFiles, XTestGoFiles []string
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	checked := 0
	for {
		var p pkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 || p.ImportPath == "loom/internal/testisolate" || strings.HasPrefix(p.ImportPath, "loom/research/") {
			continue
		}
		checked++
		found := false
		for _, file := range append(p.TestGoFiles, p.XTestGoFiles...) {
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(p.Dir, file), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != "TestMain" {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
							if id, ok := sel.X.(*ast.Ident); ok && id.Name == "testisolate" && sel.Sel.Name == "Main" {
								found = true
							}
						}
					}
					return true
				})
			}
		}
		if !found {
			t.Errorf("%s has tests but no TestMain calling testisolate.Main (add a private_main_test.go)", p.ImportPath)
		}
	}
	if checked < 50 {
		t.Fatalf("only %d test packages found; go list changed shape?", checked)
	}
}

// systemPathLiteral finds a PATH built for a subprocess from the system
// directories spelled out: such a PATH finds whatever agent CLI the machine
// has installed there (/usr/bin/claude), which Path never does.
var systemPathLiteral = regexp.MustCompile(`(?:Setenv\("PATH"|"PATH=" ?\+).*(?:/usr/(?:local/)?s?bin|:/s?bin\b|"/s?bin\b)|(?:\bEnv\s*(?:=|:)|append\(os\.Environ\(\),).*"PATH=[^"]*(?:/usr/(?:local/)?s?bin|:/s?bin\b|=/s?bin\b)`)

// A test that builds a subprocess PATH from /usr/bin and friends instead of
// testisolate.Path would let a fake it forgot to write fall through to the
// developer's real CLI. A line that only holds a value to compare or to feed a
// pure function says so with `testisolate:data`.
func TestSubprocessPathsComeFromTestisolate(t *testing.T) {
	root := repoRoot(t)
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "mac", "web", "vscode-ext":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		rel, _ := filepath.Rel(root, path)
		// This file's own examples are not constructions.
		if rel == filepath.Join("internal", "testisolate", "guard_test.go") {
			return nil
		}
		for i, line := range strings.Split(string(b), "\n") {
			if systemPathLiteral.MatchString(line) && !strings.Contains(line, "testisolate.") && !strings.Contains(line, "testisolate:data") {
				t.Errorf("%s:%d builds a PATH from system directories; use testisolate.Path(dirs...): %s", rel, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 200 {
		t.Fatalf("only %d test files scanned", scanned)
	}
}

func TestSystemPathLiteralMatches(t *testing.T) {
	for line, want := range map[string]bool{
		`t.Setenv("PATH", bin+":/usr/bin:/bin")`:                true,
		`t.Setenv("PATH", "/usr/bin:/bin")`:                     true,
		`e.env[i] = "PATH=" + bin + ":/usr/bin:/bin"`:           true,
		`t.Setenv("PATH", dir+":/usr/local/bin:/usr/bin")`:      true,
		`t.Setenv("PATH", testisolate.Path(bin))`:               false,
		`t.Setenv("PATH", bin+":"+os.Getenv("PATH"))`:           false,
		`t.Setenv("PATH", t.TempDir())`:                         false,
		`env := []string{"PATH=/usr/bin:/bin", "HOME=/home/u"}`: false, // a value for a pure function
		`cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin")`:  true,
		`cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin"}`:   true,
		`Env: []string{"PATH=/usr/local/bin"},`:                 true,
	} {
		if got := systemPathLiteral.MatchString(line); got != want {
			t.Errorf("%s: matched %v, want %v", line, got, want)
		}
	}
}
