package vscode

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func extractEntries(t *testing.T, entries []tarEntry) (string, error) {
	t.Helper()
	base := t.TempDir()
	dest := filepath.Join(base, "dest")
	if err := os.Mkdir(dest, 0755); err != nil {
		t.Fatal(err)
	}
	return base, extractTarGz(bytes.NewReader(makeTarGz(t, entries)), dest, nil)
}

func TestExtractRefusesEscapes(t *testing.T) {
	cases := map[string][]tarEntry{
		"dotdot":          {{name: "a/../../evil", typ: tar.TypeReg, body: "x"}},
		"dotdot-leading":  {{name: "../evil", typ: tar.TypeReg, body: "x"}},
		"absolute":        {{name: "/tmp/evil", typ: tar.TypeReg, body: "x"}},
		"symlink-abs":     {{name: "l", typ: tar.TypeSymlink, linkname: "/etc"}},
		"symlink-dotdot":  {{name: "d/l", typ: tar.TypeSymlink, linkname: "../../outside"}},
		"symlink-dangle":  {{name: "l", typ: tar.TypeSymlink, linkname: "missing"}},
		"write-via-link":  {{name: "sub/", typ: tar.TypeDir}, {name: "l", typ: tar.TypeSymlink, linkname: "sub"}, {name: "l/f", typ: tar.TypeReg, body: "x"}},
		"link-via-dot":    {{name: "s", typ: tar.TypeSymlink, linkname: "."}, {name: "t", typ: tar.TypeSymlink, linkname: "s/.."}},
		"hardlink-dotdot": {{name: "h", typ: tar.TypeLink, linkname: "../outside"}},
		"hardlink-via-link": {
			{name: "s", typ: tar.TypeSymlink, linkname: "."},
			{name: "t", typ: tar.TypeSymlink, linkname: "s/.."},
			{name: "h", typ: tar.TypeLink, linkname: "t/outside"},
		},
		"duplicate-over-link": {{name: "f", typ: tar.TypeReg, body: "a"}, {name: "l", typ: tar.TypeSymlink, linkname: "f"}, {name: "l", typ: tar.TypeReg, body: "b"}},
		"device":              {{name: "dev", typ: tar.TypeChar}},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			base, err := extractEntries(t, entries)
			if err == nil {
				t.Fatalf("extraction succeeded; want refusal")
			}
			for _, f := range []string{"evil", "outside", "f"} {
				if _, err := os.Lstat(filepath.Join(base, f)); err == nil {
					t.Fatalf("%s was written outside the destination", f)
				}
			}
		})
	}
}

func TestExtractWritesNothingThroughSymlink(t *testing.T) {
	base, err := extractEntries(t, []tarEntry{
		{name: "s", typ: tar.TypeSymlink, linkname: "."},
		{name: "s/../outside", typ: tar.TypeReg, body: "x"},
	})
	if err == nil {
		t.Fatal("extraction succeeded")
	}
	if _, err := os.Lstat(filepath.Join(base, "outside")); err == nil {
		t.Fatal("wrote outside the destination")
	}
}

func TestExtractKeepsModesAndInnerLinks(t *testing.T) {
	base, err := extractEntries(t, []tarEntry{
		{name: "top/", typ: tar.TypeDir},
		{name: "top/bin/", typ: tar.TypeDir},
		{name: "top/bin/run", typ: tar.TypeReg, body: "#!/bin/sh\n", mode: 04777},
		{name: "top/lib/", typ: tar.TypeDir, mode: 0700},
		{name: "top/lib/a.js", typ: tar.TypeReg, body: "a", mode: 0666},
		{name: "top/link", typ: tar.TypeSymlink, linkname: "lib/a.js"},
		{name: "top/bin/up", typ: tar.TypeSymlink, linkname: "../lib"},
		{name: "top/hard", typ: tar.TypeLink, linkname: "top/lib/a.js"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(base, "dest", "top")
	info, err := os.Stat(filepath.Join(dest, "bin", "run"))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode() & (os.ModePerm | os.ModeSetuid); got != 0755 {
		t.Fatalf("bin/run mode %v; want 0755 (exec kept, setuid and group/other write dropped)", got)
	}
	info, _ = os.Stat(filepath.Join(dest, "lib", "a.js"))
	if info.Mode().Perm() != 0644 {
		t.Fatalf("lib/a.js mode %v; want 0644", info.Mode().Perm())
	}
	if b, err := os.ReadFile(filepath.Join(dest, "link")); err != nil || string(b) != "a" {
		t.Fatalf("inner symlink: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "hard")); err != nil || string(b) != "a" {
		t.Fatalf("hard link: %q %v", b, err)
	}
}

func TestInstallVerifiesHashAndArch(t *testing.T) {
	l := testEnv(t)
	data := makeTarGz(t, fakeRelease(filepath.Base(l.Install)))
	if _, err := Install(l, writeTemp(t, data)); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("unpinned tarball: %v", err)
	}
	other := "arm64"
	if l.Arch == "arm64" {
		other = "x64"
	}
	allowRelease(t, data, other)
	if _, err := Install(l, writeTemp(t, data)); err == nil || !strings.Contains(err.Error(), "linux-") {
		t.Fatalf("wrong-arch tarball: %v", err)
	}
	if _, err := os.Stat(l.Install); err == nil {
		t.Fatal("install directory created by a refused tarball")
	}
}

func TestInstallIsAtomic(t *testing.T) {
	l := testEnv(t)
	top := filepath.Base(l.Install)
	// A release whose last member is malicious: nothing may be installed.
	bad := makeTarGz(t, append(fakeRelease(top), tarEntry{name: top + "/../../evil", typ: tar.TypeReg, body: "x"}))
	allowRelease(t, bad, l.Arch)
	if _, err := Install(l, writeTemp(t, bad)); err == nil {
		t.Fatal("malicious tarball installed")
	}
	if _, err := os.Stat(l.Install); err == nil {
		t.Fatal("partial install left behind")
	}
	if left, _ := filepath.Glob(filepath.Join(l.Root, ".install-*")); len(left) != 0 {
		t.Fatalf("temporary directories left: %v", left)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(l.Root), "evil")); err == nil {
		t.Fatal("wrote outside the install root")
	}

	good := makeTarGz(t, fakeRelease(top))
	allowRelease(t, good, l.Arch)
	dir, err := Install(l, writeTemp(t, good))
	if err != nil {
		t.Fatal(err)
	}
	if dir != l.Install || !l.Installed() {
		t.Fatalf("installed %q, Installed()=%v", dir, l.Installed())
	}
	if left, _ := filepath.Glob(filepath.Join(l.Root, ".install-*")); len(left) != 0 {
		t.Fatalf("temporary directories left: %v", left)
	}
	// Installing again keeps the existing install.
	marker := filepath.Join(l.Install, "marker")
	os.WriteFile(marker, nil, 0600)
	if _, err := Install(l, writeTemp(t, good)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("reinstall replaced the existing install")
	}
}

func TestInstallRejectsTarballWithoutServer(t *testing.T) {
	l := testEnv(t)
	data := makeTarGz(t, []tarEntry{{name: "other/", typ: tar.TypeDir}, {name: "other/x", typ: tar.TypeReg, body: "x"}})
	allowRelease(t, data, l.Arch)
	if _, err := Install(l, writeTemp(t, data)); err == nil {
		t.Fatal("installed a tarball without the server")
	}
	if _, err := os.Stat(l.Install); err == nil {
		t.Fatal("install directory created")
	}
}
