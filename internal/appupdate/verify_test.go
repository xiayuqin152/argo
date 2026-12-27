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

func TestPublishCommitAbbreviation(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	stateDir(t)
	for _, tc := range []struct{ arch, embedded, override string }{
		{"arm64", sha[:12], sha},
		{"amd64", sha, sha[:12]},
	} {
		src := writeZip(t, t.TempDir(), "Argo-macos-"+tc.arch+".zip", "12", "1.2.3", tc.embedded, nil)
		m, err := Publish(src, "", tc.override, "", false)
		if err != nil || m.Commit != sha || m.LocalLoomd.Commit != tc.embedded {
			t.Errorf("%s: commit=%q local=%q err=%v", tc.arch, m.Commit, m.LocalLoomd.Commit, err)
			continue
		}
		if got, err := Verify(tc.arch); err != nil || got.Manifest != m {
			t.Errorf("%s: verify = %+v, %v", tc.arch, got, err)
		}
	}
}

func TestVerifySignedBundleIndex(t *testing.T) {
	dir := stateDir(t)
	const sha = "0123456789abcdef0123456789abcdef01234567"
	leaf := testCert(t, "release")
	entries := validEntries("12.1", "1.2.3", sha, "arm64")
	entries[1].body = signedMachO(berIndefiniteCMS(t, leaf))
	entries[2].body = []byte(`{"loomd":{"version":"0.2.0","commit":"` + sha + `","ptyd":2,"build":42}}`)
	src := writeRawZip(t, t.TempDir(), "Argo-macos-arm64.zip", entries)
	published, err := Publish(src, "", "", "", false)
	if err != nil || published.Signer != digest(leaf) {
		t.Fatalf("publish signer = %q, %v", published.Signer, err)
	}
	// A matching release filename cannot substitute for the Mach-O CPU.
	const x86 = "Argo-macos-amd64.zip"
	if err := os.Link(filepath.Join(dir, published.File), filepath.Join(dir, x86)); err != nil {
		t.Fatal(err)
	}
	// Only the index changes. The ZIP digest and every entry CRC still match.
	for _, tc := range []struct {
		name   string
		change func(*Manifest)
		valid  bool
	}{
		{"legacy", func(m *Manifest) { m.LocalLoomd, m.Signer, m.Commit = LoomdInfo{}, "", sha[:12] }, true},
		{"signed legacy", func(m *Manifest) { m.LocalLoomd = LoomdInfo{} }, true},
		{"optional fields", func(m *Manifest) { m.LocalLoomd.Build, m.LocalLoomd.Commit = 0, "" }, true},
		{"short local commit", func(m *Manifest) { m.LocalLoomd.Commit = sha[:12] }, true},
		{"version", func(m *Manifest) { m.Version = "1.2.4" }, false},
		{"build", func(m *Manifest) { m.Build = "13" }, false},
		{"arch", func(m *Manifest) { m.Arch, m.File = "amd64", x86 }, false},
		{"signer", func(m *Manifest) { m.Signer = strings.Repeat("b", 64) }, false},
		{"commit", func(m *Manifest) { m.LocalLoomd, m.Commit = LoomdInfo{}, "abcdef012345" }, false},
		{"shared prefix", func(m *Manifest) { m.LocalLoomd.Commit, m.Commit = sha[:12], sha[:39]+"0" }, false},
		{"local version", func(m *Manifest) { m.LocalLoomd.Version = "0.2.1" }, false},
		{"local ptyd", func(m *Manifest) { m.LocalLoomd.PTYD++ }, false},
		{"local build", func(m *Manifest) { m.LocalLoomd.Build++ }, false},
		{"local commit", func(m *Manifest) { m.Commit, m.LocalLoomd.Commit = "", "abcdef012345" }, false},
	} {
		m := published
		tc.change(&m)
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifestPath(dir, m.Arch), body, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := Verify(m.Arch)
		if tc.valid && (err != nil || got.Manifest != m) {
			t.Errorf("%s: verify = %+v, %v", tc.name, got, err)
		} else if !tc.valid && (err == nil || !strings.Contains(err.Error(), "不一致")) {
			t.Errorf("%s: expected mismatch, got %v", tc.name, err)
		}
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
