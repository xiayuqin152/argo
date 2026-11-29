package herdrcore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"loom/internal/fetch"
	"loom/internal/paths"
)

func buildFakeTarGz(t *testing.T, entries map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		mode := int64(0644)
		if strings.HasSuffix(name, "herdr-core") {
			mode = 0755
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     mode,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func writeFakeHC(t *testing.T, path, version string, generation int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	verLine := fmt.Sprintf("hc %s", version)
	if generation != 1 {
		verLine = fmt.Sprintf("hc %s (generation %d)", version, generation)
	}
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo %q\n  exit 0\nfi\nexit 0\n", verLine)
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestSeedConcurrentFlockExtractionLinuxAndDarwinBundle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	linuxArchive, _ := buildFakeTarGz(t, map[string]string{
		"herdr-core": "#!/bin/sh\necho 'hc 0.1.22'\n",
		"LICENSE":    "Apache-2.0\n",
	})

	const workers = 8
	var wg sync.WaitGroup
	results := make([]string, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = ensureSeedArchiveBytes(linuxArchive, PinnedVersion, "linux")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d returned %q != %q", i, results[i], results[0])
		}
	}
	if !strings.Contains(results[0], "seed-0.1.22-") || !isExecutableFile(results[0]) {
		t.Fatalf("unexpected extracted linux seed path: %q", results[0])
	}

	// Verify macOS Herdr Core.app bundle extraction layout.
	darwinArchive, _ := buildFakeTarGz(t, map[string]string{
		"herdr-core":                               "#!/bin/sh\necho 'hc 0.1.22'\n",
		"Herdr Core.app/Contents/Info.plist":       "<plist/>",
		"Herdr Core.app/Contents/MacOS/herdr-core": "#!/bin/sh\necho 'hc 0.1.22'\n",
	})
	darwinBin, err := ensureSeedArchiveBytes(darwinArchive, PinnedVersion, "darwin")
	if err != nil {
		t.Fatalf("darwin ensureSeedArchiveBytes: %v", err)
	}
	if !strings.HasSuffix(darwinBin, filepath.Join("Herdr Core.app", "Contents", "MacOS", "herdr-core")) {
		t.Fatalf("darwin seed did not prefer Herdr Core.app bundle binary: %q", darwinBin)
	}
}

func TestResolvePrioritySemVerAndGenerationGuard(t *testing.T) {
	invalidateProbeCache()
	home := t.TempDir()
	dataHome := filepath.Join(home, ".local", "share")
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("ARGO_HERDR_CORE_BIN", "")

	seedBin := filepath.Join(home, "seed", "herdr-core")
	writeFakeHC(t, seedBin, "0.1.22", 1)
	t.Setenv("ARGO_HERDR_CORE_SEED", seedBin)

	userBin := filepath.Join(home, ".local", "bin", "herdr-core")
	dataDir, err := paths.DataDir()
	if err != nil {
		t.Fatal(err)
	}
	currentBin := filepath.Join(dataDir, "herdr-core", "current", "herdr-core")

	// 1. User mutable path is older (0.1.19), seed is 0.1.22 -> seed (0.1.22) wins!
	writeFakeHC(t, userBin, "0.1.19", 1)
	got, err := Resolve()
	if err != nil || got != seedBin {
		t.Fatalf("Resolve with older userBin = (%q, %v), want seed %q", got, err, seedBin)
	}

	// 2. Tie (userBin == 0.1.22, currentBin == 0.1.22, seed == 0.1.22) -> mutable userBin wins!
	writeFakeHC(t, userBin, "0.1.22", 1)
	writeFakeHC(t, currentBin, "0.1.22", 1)
	invalidateProbeCache()
	got, err = Resolve()
	if err != nil || got != userBin {
		t.Fatalf("Resolve on tie = (%q, %v), want mutable userBin %q", got, err, userBin)
	}

	// 3. User installs 0.2.0 with unsupported generation 2 -> skipped, currentBin (0.1.22, gen 1) wins!
	writeFakeHC(t, userBin, "0.2.0", 2)
	invalidateProbeCache()
	got, err = Resolve()
	if err != nil || got != currentBin {
		t.Fatalf("Resolve with gen=2 userBin = (%q, %v), want currentBin %q", got, err, currentBin)
	}

	// 4. Explicit ARGO_HERDR_CORE_BIN override wins over higher versions, and fails explicitly if gen != 1.
	explicitOld := filepath.Join(home, "explicit-0.1.20")
	writeFakeHC(t, explicitOld, "0.1.20", 1)
	t.Setenv("ARGO_HERDR_CORE_BIN", explicitOld)
	got, err = Resolve()
	if err != nil || got != explicitOld {
		t.Fatalf("Resolve with ARGO_HERDR_CORE_BIN = (%q, %v), want %q", got, err, explicitOld)
	}
	t.Setenv("ARGO_HERDR_CORE_BIN", userBin) // gen 2
	if _, err := Resolve(); err == nil {
		t.Fatal("expected explicit ARGO_HERDR_CORE_BIN with generation 2 to fail")
	}
}

func TestUpdateManifestChecksumGenerationAndReadOnlyHomeFallback(t *testing.T) {
	invalidateProbeCache()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	dataHome := filepath.Join(root, "xdg-data")
	stateHome := filepath.Join(root, "xdg-state")
	cfgHome := filepath.Join(root, "xdg-cfg")
	for _, d := range []string{home, dataHome, stateHome, cfgHome} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("ARGO_HERDR_CORE_BIN", "")
	t.Setenv("ARGO_HC_SOCKET", filepath.Join(root, "no-active-hc.sock"))

	seedBin := filepath.Join(root, "seed", "herdr-core")
	writeFakeHC(t, seedBin, "0.1.22", 1)
	t.Setenv("ARGO_HERDR_CORE_SEED", seedBin)

	triple, err := TargetTriple(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}

	script0125 := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'hc 0.1.25'; exit 0; fi\nif [ \"$1\" = \"schema\" ]; then printf '{\"info\":{\"version\":\"0.1.25\",\"description\":\"Protocol generation 1.\"}}'; exit 0; fi\nexit 0\n"
	archiveBytes, archiveSHA := buildFakeTarGz(t, map[string]string{
		"herdr-core": script0125,
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/core/latest.json":
			_ = json.NewEncoder(w).Encode(ReleaseManifest{
				Version:    "0.1.25",
				Generation: 1,
				Targets: map[string]TargetAsset{
					triple: {URL: srv.URL + "/dl/hc.tar.gz", SHA256: archiveSHA},
				},
			})
		case "/core/0.1.24/manifest.json":
			_ = json.NewEncoder(w).Encode(ReleaseManifest{
				Version:    "0.1.24",
				Generation: 1,
				Targets: map[string]TargetAsset{
					triple: {URL: srv.URL + "/dl/hc.tar.gz", SHA256: strings.Repeat("0", 64)},
				},
			})
		case "/core/0.2.0/manifest.json":
			_ = json.NewEncoder(w).Encode(ReleaseManifest{
				Version:    "0.2.0",
				Generation: 2,
				Targets: map[string]TargetAsset{
					triple: {URL: srv.URL + "/dl/hc.tar.gz", SHA256: archiveSHA},
				},
			})
		case "/dl/hc.tar.gz":
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origBase := ReleasesBaseURL
	ReleasesBaseURL = srv.URL
	t.Cleanup(func() { ReleasesBaseURL = origBase })

	ctx := context.Background()

	// 1. Checksum mismatch rejected with fetch.ErrChecksum.
	if _, err := Update(ctx, UpdateOptions{Version: "0.1.24"}); !errors.Is(err, fetch.ErrChecksum) {
		t.Fatalf("Update checksum mismatch = %v, want fetch.ErrChecksum", err)
	}

	// 2. Generation != 1 rejected without Force.
	if _, err := Update(ctx, UpdateOptions{Version: "0.2.0"}); err == nil {
		t.Fatal("expected generation=2 manifest to be rejected without Force")
	}

	// 3. Normal update from latest.json installs to ~/.local/bin/herdr-core.
	res, err := Update(ctx, UpdateOptions{})
	if err != nil {
		t.Fatalf("Update latest: %v", err)
	}
	wantUserDest := filepath.Join(home, ".local", "bin", "herdr-core")
	if res.Version != "0.1.25" || res.Path != wantUserDest || res.Restarted {
		t.Fatalf("UpdateResult = %+v, want 0.1.25 at %s (Restarted=false)", res, wantUserDest)
	}

	// 4. Downgrade to 0.1.22 rejected without Force, allowed with Force when ~/.local/bin is read-only -> falls back to <DataDir()>/herdr-core/current/herdr-core!
	if _, err := Update(ctx, UpdateOptions{FromFile: seedBin}); err == nil {
		t.Fatal("expected downgrade 0.1.25 -> 0.1.22 without Force to fail")
	}

	roHome := filepath.Join(root, "ro-home")
	if err := os.MkdirAll(roHome, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roHome, 0700) })
	t.Setenv("HOME", roHome)
	invalidateProbeCache()

	resFallback, err := Update(ctx, UpdateOptions{FromFile: seedBin, Force: true})
	if err != nil {
		t.Fatalf("Update fallback to DataDir: %v", err)
	}
	dataDir, _ := paths.DataDir()
	wantFallback := filepath.Join(dataDir, "herdr-core", "current", "herdr-core")
	if resFallback.Path != wantFallback || resFallback.Version != "0.1.22" {
		t.Fatalf("UpdateResult fallback = %+v, want %s", resFallback, wantFallback)
	}
}
