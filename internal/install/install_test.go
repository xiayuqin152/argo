package install

import (
	"os"
	"path/filepath"
	"testing"
)

func layout(t *testing.T) Layout {
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("XDG_DATA_HOME", filepath.Join(d, ".local", "share"))
	l, err := DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func binary(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(p, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func target(t *testing.T, l Layout) string {
	p, err := os.Readlink(l.Link)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func dirs(t *testing.T, l Layout) []string {
	entries, _ := os.ReadDir(l.Base)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestVersionedInstallKeepsPrevious(t *testing.T) {
	l := layout(t)
	// An old v1.4 install: a plain file at the link path.
	os.MkdirAll(filepath.Dir(l.Link), 0755)
	os.WriteFile(l.Link, []byte("old"), 0755)

	a, err := l.Install(binary(t, "A"), "0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if target(t, l) != filepath.Join(a, "argo") {
		t.Fatalf("link -> %s", target(t, l))
	}
	if got, _ := os.ReadFile(l.Link); string(got) != "A" {
		t.Fatal("link does not run A")
	}
	b, _ := l.Install(binary(t, "B"), "0.2.0")
	c, _ := l.Install(binary(t, "C"), "0.3.0")
	if target(t, l) != filepath.Join(c, "argo") {
		t.Fatal("link not switched to C")
	}
	got := dirs(t, l)
	if len(got) != 2 || filepath.Join(l.Base, got[0]) != b && filepath.Join(l.Base, got[1]) != b {
		t.Fatalf("want C and previous B kept, got %v", got)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatal("A not pruned")
	}
	// Two Macs alternating: B again keeps C as previous.
	if _, err := l.Install(binary(t, "B"), "0.2.0"); err != nil {
		t.Fatal(err)
	}
	if len(dirs(t, l)) != 2 {
		t.Fatalf("%v", dirs(t, l))
	}
	if info, _ := os.Stat(filepath.Join(b, "argo")); info.Mode().Perm() != 0755 {
		t.Fatal("mode")
	}
}

func TestDirNameAndBadVersion(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if n, err := DirName("0.1.0+dev", sha); err != nil || n != "0.1.0+dev-01234567" {
		t.Fatal(n, err)
	}
	for _, v := range []string{"", "../x", "a/b", ".hidden", "x y"} {
		if _, err := DirName(v, sha); err == nil {
			t.Fatalf("version %q accepted", v)
		}
	}
	l := layout(t)
	if _, err := l.Install(binary(t, "A"), "../../etc"); err == nil {
		t.Fatal("path in version accepted")
	}
}

func TestReinstallSameIsNoop(t *testing.T) {
	l := layout(t)
	src := binary(t, "A")
	a, _ := l.Install(src, "0.1.0")
	info1, _ := os.Stat(filepath.Join(a, "argo"))
	a2, err := l.Install(src, "0.1.0")
	info2, _ := os.Stat(filepath.Join(a2, "argo"))
	if err != nil || a != a2 || !os.SameFile(info1, info2) || len(dirs(t, l)) != 1 {
		t.Fatal("reinstall replaced the file or added a directory")
	}
}

func TestInstallRetriesAfterLinkSwitchFailure(t *testing.T) {
	for _, existing := range []string{"none", "directory", "binary"} {
		t.Run(existing, func(t *testing.T) {
			const version, contents = "0.1.0", "argo executable"
			l := layout(t)
			src := binary(t, contents)
			sha, err := FileSHA(src)
			if err != nil {
				t.Fatal(err)
			}
			name, err := DirName(version, sha)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(l.Base, name)
			bin := filepath.Join(dir, "argo")
			if existing != "none" {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if existing == "binary" {
				if err := os.WriteFile(bin, []byte(contents), 0755); err != nil {
					t.Fatal(err)
				}
			}
			// A directory at the link path forces the rename to fail even as root.
			if err := os.MkdirAll(l.Link, 0755); err != nil {
				t.Fatal(err)
			}
			if _, err := l.Install(src, version); err == nil {
				t.Fatal("switched link over a directory")
			}
			if existing == "binary" {
				if data, err := os.ReadFile(bin); err != nil || string(data) != contents {
					t.Fatalf("existing binary changed: %q, %v", data, err)
				}
			} else if _, err := os.Lstat(bin); !os.IsNotExist(err) {
				t.Fatalf("failed install left an unpublished binary: %v", err)
			}
			if _, err := os.Stat(dir); (existing == "none" && !os.IsNotExist(err)) || (existing != "none" && err != nil) {
				t.Fatalf("unexpected version directory state: %v", err)
			}
			if err := os.Remove(l.Link); err != nil {
				t.Fatal(err)
			}
			if got, err := l.Install(src, version); err != nil || got != dir {
				t.Fatalf("retry: %s, %v", got, err)
			}
			if got := target(t, l); got != bin {
				t.Fatalf("retry linked %s instead of %s", got, bin)
			}
		})
	}
}
