package appupdate

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyChecksIndexZIPHashAndEntries(t *testing.T) {
	dir := stateDir(t)
	published, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "12", "1.2.3", "abc123", nil), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify("arm64")
	if err != nil {
		t.Fatal(err)
	}
	if got.Manifest != published || got.Directory != dir || got.Entries != 3 {
		t.Fatalf("verification = %+v, manifest = %+v", got, published)
	}
}

func TestVerifyDoesNotCreateMissingState(t *testing.T) {
	base := t.TempDir()
	state := filepath.Join(base, "missing", "state")
	t.Setenv("XDG_STATE_HOME", state)
	if _, err := Verify("arm64"); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("Verify error = %v, want ErrNoRelease", err)
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only verify created state directory: %v", err)
	}
}

func TestVerifyRejectsIndexSizeAndHashMismatch(t *testing.T) {
	t.Run("index", func(t *testing.T) {
		dir := stateDir(t)
		m, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "12", "1.2.3", "", nil), "", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		m.Build = "not-a-build"
		body, _ := json.Marshal(m)
		if err := os.WriteFile(manifestPath(dir, "arm64"), body, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify("arm64"); err == nil || !strings.Contains(err.Error(), "manifest 无效") {
			t.Fatalf("invalid index: %v", err)
		}
	})
	t.Run("size", func(t *testing.T) {
		dir := stateDir(t)
		m, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "12", "1.2.3", "", nil), "", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(filepath.Join(dir, m.File), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte{0}); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify("arm64"); err == nil || !strings.Contains(err.Error(), "大小与 manifest 不一致") {
			t.Fatalf("size mismatch: %v", err)
		}
	})
	t.Run("sha256", func(t *testing.T) {
		dir := stateDir(t)
		m, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "12", "1.2.3", "", nil), "", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(dir, m.File)
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		body[0] ^= 1
		if err := os.WriteFile(name, body, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify("arm64"); err == nil || !strings.Contains(err.Error(), "SHA-256 与 manifest 不一致") {
			t.Fatalf("hash mismatch: %v", err)
		}
	})
}

func TestVerifyReadsEveryEntryCRC(t *testing.T) {
	dir := stateDir(t)
	source := writeRawZip(t, t.TempDir(), "Argo-macos-arm64.zip", validEntries("1", "0.1.0", "", "arm64"))
	m, err := Publish(source, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, m.File)
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// writeRawZip stores entries without compression, so this changes the
	// Info.plist bytes without touching the central directory. Updating the
	// manifest hash isolates the CRC check from the outer SHA-256 check.
	at := bytes.Index(body, []byte("0.1.0"))
	if at < 0 {
		t.Fatal("stored Info.plist text not found")
	}
	body[at+2] = '2'
	if err := os.WriteFile(name, body, 0600); err != nil {
		t.Fatal(err)
	}
	m.SHA256 = fileSum(t, name)
	manifestBody, _ := json.Marshal(m)
	if err := os.WriteFile(manifestPath(dir, "arm64"), manifestBody, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify("arm64"); err == nil || !strings.Contains(err.Error(), "ZIP 条目") || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("bad entry CRC accepted: %v", err)
	}
}
