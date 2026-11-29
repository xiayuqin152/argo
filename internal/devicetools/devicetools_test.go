package devicetools

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tool.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(0o755)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}

// artifactFor builds a pin whose checksum/size match the given archive, so
// Verify passes for the happy-path install test.
func artifactFor(t *testing.T, archive string) Artifact {
	t.Helper()
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		t.Fatal(err)
	}
	return Artifact{URL: "file://" + archive, SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}
}

func TestInstallUnpacksAndRefusesEscapes(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	good := makeZip(t, map[string]string{
		"platform-tools/adb":        "#!/bin/sh\n",
		"platform-tools/NOTICE.txt": "n",
	})
	s := Spec{
		ID:          "platform-tools",
		Version:     "9.9.9",
		ArchiveRoot: "platform-tools",
		BinRelPaths: []string{"adb"},
		Platforms:   map[Platform]Artifact{CurrentPlatform(): artifactFor(t, good)},
	}
	dir, err := s.Install(good)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	adb := s.InstalledBinary("adb")
	if adb == "" || !strings.HasSuffix(adb, filepath.Join("platform-tools", "adb")) {
		t.Fatalf("installed adb path wrong: %q", adb)
	}
	if !filepath.IsAbs(dir) {
		t.Fatalf("install dir not absolute: %q", dir)
	}

	// A zip-slip entry must be refused and must not replace the good install.
	evil := makeZip(t, map[string]string{"platform-tools/adb": "x", "../../escape": "x"})
	if err := extractZip(evil, t.TempDir()); err == nil || !strings.Contains(err.Error(), "越界") {
		t.Fatalf("zip slip not rejected: %v", err)
	}
	if s.InstalledBinary("adb") != adb {
		t.Fatal("a failed unpack removed the good install")
	}
}

func TestVerifyRejectsChecksumMismatch(t *testing.T) {
	p := makeZip(t, map[string]string{"x": "y"})
	a := Artifact{URL: "file://" + p, SHA256: "deadbeef", Size: 1}
	if err := a.Verify(p); err == nil {
		t.Fatal("bad checksum verified")
	}
}
