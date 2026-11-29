package adbtools

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestParseVersion(t *testing.T) {
	out := "Android Debug Bridge version 1.0.41\nVersion 37.0.1-15733141\nInstalled as /x/adb\n"
	if v, err := ParseVersion(out); err != nil || v != ProtocolVersion {
		t.Fatalf("%d %v", v, err)
	}
	if _, err := ParseVersion("adb: command not found"); err == nil {
		t.Fatal("garbage parsed")
	}
}

func makeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pt.zip")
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

// Verify must reject anything that does not match the pinned platform-tools
// checksum. The unpack/zip-slip behaviour now lives in internal/devicetools
// and is covered by its own tests.
func TestVerifyRejectsOtherArchives(t *testing.T) {
	if err := Verify(makeZip(t, map[string]string{"platform-tools/adb": "x"})); err == nil {
		t.Fatal("unpinned archive verified")
	}
}
