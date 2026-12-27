package appupdate

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestPublishPrunesArchivesBeyondKeepLimitAndProtectsActiveRollback(t *testing.T) {
	dir := stateDir(t)
	src := t.TempDir()

	// Seed an unrelated non-archive file, an orphan high-build .json without .zip,
	// and amd64 releases to prove pruning only counts real .zip archives of the
	// published architecture.
	notePath := filepath.Join(dir, "README.local")
	if err := os.WriteFile(notePath, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanJSON := filepath.Join(dir, "Argo-macos-arm64-build999-0123456789abcdef.json")
	if err := os.WriteFile(orphanJSON, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		z := writeZipArch(t, src, "Argo-macos-amd64.zip", strconv.Itoa(i), "1.0."+strconv.Itoa(i), "", "amd64", nil)
		if _, err := Publish(z, "amd64", "", "", false); err != nil {
			t.Fatalf("Publish amd64 %d: %v", i, err)
		}
	}

	var published []Manifest
	for i := 1; i <= KeepArchives+4; i++ {
		z := writeZip(t, src, "Argo-macos-arm64.zip", strconv.Itoa(100+i), "1.0."+strconv.Itoa(i), "", nil)
		m, err := Publish(z, "arm64", "", "", false)
		if err != nil {
			t.Fatalf("Publish arm64 %d: %v", i, err)
		}
		published = append(published, m)
	}

	listArm64Zips := func() []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "Argo-macos-arm64-build") && strings.HasSuffix(e.Name(), ".zip") {
				out = append(out, e.Name())
			}
		}
		slices.Sort(out)
		return out
	}

	zips := listArm64Zips()
	if len(zips) != KeepArchives {
		t.Fatalf("arm64 zips kept = %d (%v), want %d", len(zips), zips, KeepArchives)
	}
	// Newest KeepArchives builds (105..109) must remain; older builds (101..104) must be gone.
	for i, m := range published {
		_, zipErr := os.Stat(filepath.Join(dir, m.File))
		jsonPath := filepath.Join(dir, strings.TrimSuffix(m.File, ".zip")+".json")
		_, jsonErr := os.Stat(jsonPath)
		wantKept := i >= len(published)-KeepArchives
		if wantKept && (zipErr != nil || jsonErr != nil) {
			t.Fatalf("newest archive %s missing: zip=%v json=%v", m.Build, zipErr, jsonErr)
		}
		if !wantKept && (!os.IsNotExist(zipErr) || !os.IsNotExist(jsonErr)) {
			t.Fatalf("expired archive %s still on disk: zip=%v json=%v", m.Build, zipErr, jsonErr)
		}
	}

	// Verify latest arm64 and amd64 are both intact, plus unrelated files.
	if v, err := Verify("arm64"); err != nil || v.Manifest.Build != "109" {
		t.Fatalf("Verify(arm64) = %+v, %v", v, err)
	}
	if v, err := Verify("amd64"); err != nil || v.Manifest.Build != "2" {
		t.Fatalf("Verify(amd64) = %+v, %v", v, err)
	}
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("unrelated file removed: %v", err)
	}

	// Forced rollback to an older build number (build 50) must protect the
	// rolled-back active archive unconditionally and keep total <= KeepArchives.
	rollbackZip := writeZip(t, src, "Argo-macos-arm64.zip", "50", "1.0.50", "", nil)
	rb, err := Publish(rollbackZip, "arm64", "", "", true)
	if err != nil {
		t.Fatalf("forced rollback Publish: %v", err)
	}
	if v, err := Verify("arm64"); err != nil || v.Manifest.File != rb.File {
		t.Fatalf("Verify after rollback = %+v, %v", v, err)
	}
	if got := listArm64Zips(); len(got) != KeepArchives || !slices.Contains(got, rb.File) {
		t.Fatalf("arm64 zips after rollback = %v, want %d containing %s", got, KeepArchives, rb.File)
	}
}
