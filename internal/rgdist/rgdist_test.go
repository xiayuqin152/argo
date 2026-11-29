package rgdist

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/fetch"
)

func tarball(t *testing.T, name string, typ byte, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	h := &tar.Header{Name: name, Mode: 0755, Size: int64(len(body)), Typeflag: typ}
	if typ == tar.TypeSymlink {
		h.Size, h.Linkname = 0, "/etc/passwd"
		body = nil
	}
	tw.WriteHeader(h)
	tw.Write(body)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func pin(t *testing.T, data []byte) *httptest.Server {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	h := sha256.Sum256(data)
	old, oldBase := Releases, URLBase
	Releases = map[string]Release{"amd64": {Triple: "x86_64-unknown-linux-musl", SHA256: hex.EncodeToString(h[:])}}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	URLBase = s.URL + "/"
	t.Cleanup(func() { Releases, URLBase = old, oldBase; s.Close() })
	return s
}

const member = "ripgrep-" + Version + "-x86_64-unknown-linux-musl/rg"

func TestInstallDownloads(t *testing.T) {
	pin(t, tarball(t, member, tar.TypeReg, []byte("#!/bin/sh\necho rg\n")))
	var progressed bool
	dest, err := Install(context.Background(), Options{GOARCH: "amd64", Progress: func(int64, int64) { progressed = true }})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0755 || filepath.Base(dest) != "rg" || !progressed {
		t.Fatalf("installed %s %v %v", dest, info, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(dest)); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestInstallRefusesUnpinned(t *testing.T) {
	pin(t, tarball(t, member, tar.TypeReg, []byte("good")))
	bad := filepath.Join(t.TempDir(), "rg.tar.gz")
	os.WriteFile(bad, tarball(t, member, tar.TypeReg, []byte("evil")), 0600)
	_, err := Install(context.Background(), Options{GOARCH: "amd64", Tarball: bad})
	if !errors.Is(err, fetch.ErrChecksum) {
		t.Fatalf("want checksum error, got %v", err)
	}
	dest, _ := Dest()
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("rg installed from an unpinned tarball")
	}
}

func TestInstallOfflineTarball(t *testing.T) {
	data := tarball(t, member, tar.TypeReg, []byte("ok"))
	s := pin(t, data)
	s.Close() // offline
	file := filepath.Join(t.TempDir(), "rg.tar.gz")
	os.WriteFile(file, data, 0600)
	if _, err := Install(context.Background(), Options{GOARCH: "amd64", Tarball: file}); err != nil {
		t.Fatal(err)
	}
}

func TestInstallRejectsNonRegularMember(t *testing.T) {
	pin(t, tarball(t, member, tar.TypeSymlink, nil))
	if _, err := Install(context.Background(), Options{GOARCH: "amd64"}); err == nil {
		t.Fatal("symlink member installed")
	}
}

func TestUnknownArch(t *testing.T) {
	if _, err := For("mips"); err == nil {
		t.Fatal("mips accepted")
	}
	for _, a := range []string{"amd64", "arm64"} {
		if r, err := For(a); err != nil || len(r.SHA256) != 64 {
			t.Fatal(a)
		}
	}
}

func TestFindFallsBackToTheInstallLocation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir()) // no rg on PATH
	if p := FindIn(home); p != "" {
		t.Fatalf("found %q with no rg anywhere", p)
	}
	dest := filepath.Join(home, ".local", "bin", "rg")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := FindIn(home); p != "" {
		t.Fatalf("found a non-executable file %q", p)
	}
	os.Chmod(dest, 0o755)
	if p := FindIn(home); p != dest {
		t.Fatalf("FindIn = %q, want %q", p, dest)
	}
	bin := t.TempDir()
	onPath := filepath.Join(bin, "rg")
	os.WriteFile(onPath, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin)
	if p := FindIn(home); p != onPath {
		t.Fatalf("PATH must win: %q", p)
	}
}
