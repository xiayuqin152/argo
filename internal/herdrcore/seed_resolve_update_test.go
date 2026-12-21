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

type tarEntrySpec struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
}

func buildCustomTarGz(t *testing.T, entries []tarEntrySpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			if e.typeflag == tar.TypeDir {
				mode = 0755
			} else {
				mode = 0644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     mode,
			Linkname: e.linkname,
			Size:     int64(len(e.body)),
		}
		if e.typeflag != tar.TypeReg && e.typeflag != tar.TypeRegA {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 && (e.typeflag == tar.TypeReg || e.typeflag == tar.TypeRegA) {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTarGzHardenedAgainstChainedSymlinkTarSlip(t *testing.T) {
	t.Run("chained_parent_symlink_escape", func(t *testing.T) {
		outer := t.TempDir()
		dst := filepath.Join(outer, "dst")
		if err := os.MkdirAll(dst, 0755); err != nil {
			t.Fatal(err)
		}
		archive := buildCustomTarGz(t, []tarEntrySpec{
			{name: "a", typeflag: tar.TypeDir},
			{name: "a/b", typeflag: tar.TypeSymlink, linkname: ".."},
			{name: "a/b/escape", typeflag: tar.TypeSymlink, linkname: ".."},
			{name: "escape/pwn", typeflag: tar.TypeReg, body: "pwned"},
		})
		if err := extractTarGzToDir(bytes.NewReader(archive), dst); err == nil {
			t.Fatal("expected chained parent symlink escape to fail")
		}
		if _, err := os.Stat(filepath.Join(outer, "pwn")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("escape wrote outside dst: stat err=%v", err)
		}
	})

	t.Run("target_dotdot_chain_both_orders", func(t *testing.T) {
		orders := [][]tarEntrySpec{
			{
				{name: "s", typeflag: tar.TypeSymlink, linkname: "."},
				{name: "t", typeflag: tar.TypeSymlink, linkname: "s/.."},
			},
			{
				{name: "t", typeflag: tar.TypeSymlink, linkname: "s/.."},
				{name: "s", typeflag: tar.TypeSymlink, linkname: "."},
			},
		}
		for i, entries := range orders {
			dst := t.TempDir()
			archive := buildCustomTarGz(t, entries)
			if err := extractTarGzToDir(bytes.NewReader(archive), dst); err == nil {
				t.Fatalf("order %d: expected s->. + t->s/.. escape to fail", i)
			}
		}
	})

	t.Run("symlink_overwrite_blocked_by_O_EXCL", func(t *testing.T) {
		outer := t.TempDir()
		dst := filepath.Join(outer, "dst")
		if err := os.MkdirAll(dst, 0755); err != nil {
			t.Fatal(err)
		}
		archive := buildCustomTarGz(t, []tarEntrySpec{
			{name: "real.txt", typeflag: tar.TypeReg, body: "orig"},
			{name: "link", typeflag: tar.TypeSymlink, linkname: "real.txt"},
			{name: "link", typeflag: tar.TypeReg, body: "overwrite"},
		})
		if err := extractTarGzToDir(bytes.NewReader(archive), dst); err == nil {
			t.Fatal("expected overwriting symlink with regular file to fail")
		}
		got, err := os.ReadFile(filepath.Join(dst, "real.txt"))
		if err != nil || string(got) != "orig" {
			t.Fatalf("real.txt modified through symlink: %q, err=%v", got, err)
		}
	})

	t.Run("basename_bounce_rejected", func(t *testing.T) {
		outer := t.TempDir()
		dst := filepath.Join(outer, "destBase")
		if err := os.MkdirAll(dst, 0755); err != nil {
			t.Fatal(err)
		}
		cases := [][]tarEntrySpec{
			{
				{name: "target", typeflag: tar.TypeReg, body: "ok"},
				{name: "bounce", typeflag: tar.TypeSymlink, linkname: "../destBase/target"},
			},
			{
				{name: "a", typeflag: tar.TypeDir},
				{name: "target", typeflag: tar.TypeReg, body: "ok"},
				{name: "a/bounce", typeflag: tar.TypeSymlink, linkname: "../../destBase/target"},
			},
		}
		for i, entries := range cases {
			d := filepath.Join(outer, fmt.Sprintf("destBase_%d", i))
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatal(err)
			}
			// Match the actual dir basename in the symlink target.
			entries[len(entries)-1].linkname = strings.ReplaceAll(entries[len(entries)-1].linkname, "destBase", filepath.Base(d))
			archive := buildCustomTarGz(t, entries)
			if err := extractTarGzToDir(bytes.NewReader(archive), d); err == nil {
				t.Fatalf("case %d: expected basename bounce symlink to fail", i)
			}
		}
	})

	t.Run("raw_dotdot_member_names_rejected", func(t *testing.T) {
		for _, badName := range []string{"a/../b", "./a/../b", "a/b/..", "../escape"} {
			dst := t.TempDir()
			archive := buildCustomTarGz(t, []tarEntrySpec{
				{name: badName, typeflag: tar.TypeReg, body: "x"},
			})
			if err := extractTarGzToDir(bytes.NewReader(archive), dst); err == nil {
				t.Fatalf("raw member name %q was not rejected", badName)
			}
		}
	})

	t.Run("dangling_and_loop_symlinks_rejected", func(t *testing.T) {
		dst1 := t.TempDir()
		dangling := buildCustomTarGz(t, []tarEntrySpec{
			{name: "dangling", typeflag: tar.TypeSymlink, linkname: "missing.txt"},
		})
		if err := extractTarGzToDir(bytes.NewReader(dangling), dst1); err == nil {
			t.Fatal("expected dangling symlink to fail")
		}
		dst2 := t.TempDir()
		loop := buildCustomTarGz(t, []tarEntrySpec{
			{name: "l1", typeflag: tar.TypeSymlink, linkname: "l2"},
			{name: "l2", typeflag: tar.TypeSymlink, linkname: "l1"},
		})
		if err := extractTarGzToDir(bytes.NewReader(loop), dst2); err == nil {
			t.Fatal("expected symlink loop to fail")
		}
	})

	t.Run("valid_internal_and_forward_symlinks_under_symlinked_parent", func(t *testing.T) {
		outer := t.TempDir()
		realParent := filepath.Join(outer, "private", "var")
		if err := os.MkdirAll(realParent, 0755); err != nil {
			t.Fatal(err)
		}
		varLink := filepath.Join(outer, "var")
		if err := os.Symlink(realParent, varLink); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(varLink, "extract")
		if err := os.MkdirAll(dst, 0755); err != nil {
			t.Fatal(err)
		}
		archive := buildCustomTarGz(t, []tarEntrySpec{
			{name: "./", typeflag: tar.TypeDir},
			{name: "bin/current", typeflag: tar.TypeSymlink, linkname: "../versions/v1/herdr-core"},
			{name: "./versions/v1/herdr-core", typeflag: tar.TypeReg, body: "#!/bin/sh\necho ok\n", mode: 0755},
			{name: "versions/latest", typeflag: tar.TypeSymlink, linkname: "v1"},
		})
		if err := extractTarGzToDir(bytes.NewReader(archive), dst); err != nil {
			t.Fatalf("valid extraction failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "bin", "current"))
		if err != nil || string(got) != "#!/bin/sh\necho ok\n" {
			t.Fatalf("forward symlink read = (%q, %v)", got, err)
		}
		info, err := os.Stat(filepath.Join(dst, "versions", "v1", "herdr-core"))
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("herdr-core mode = %v, err=%v", info.Mode().Perm(), err)
		}
	})
}

func TestProbeBinaryDoesNotCacheTransientFailure(t *testing.T) {
	invalidateProbeCache()
	t.Cleanup(invalidateProbeCache)

	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	bin := filepath.Join(dir, "herdr-core")
	script := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then\n  echo 'hc 0.1.22'\n  exit 0\nfi\nexit 1\n", marker)
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	// First probe fails transiently without altering bin's stat metadata.
	if _, err := ProbeBinary(bin); err == nil {
		t.Fatal("first ProbeBinary unexpectedly succeeded before marker existed")
	}

	// Transient condition clears while bin's stat metadata remains identical.
	if err := os.WriteFile(marker, []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}
	info, err := ProbeBinary(bin)
	if err != nil {
		t.Fatalf("second ProbeBinary failed (transient error was cached): %v", err)
	}
	if info.Version != "0.1.22" || info.Generation != RequiredGeneration {
		t.Fatalf("ProbeBinary info = %+v, want version 0.1.22 generation %d", info, RequiredGeneration)
	}

	// Successful probe remains cached even if the marker is removed.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	cached, err := ProbeBinary(bin)
	if err != nil || cached.Version != "0.1.22" {
		t.Fatalf("third ProbeBinary = (%+v, %v), want cached success", cached, err)
	}
}

// Regression (schp-5): Update() must stage and execute candidate binaries under
// <DataDir()>/herdr-core/.update-* rather than os.TempDir()/TMPDIR so Linux
// hosts with a noexec /tmp can still run both FromFile and network updates.
func TestUpdateStagesAndExecutesUnderDataDirNotTempDir(t *testing.T) {
	invalidateProbeCache()
	t.Cleanup(invalidateProbeCache)

	root := t.TempDir()
	home := filepath.Join(root, "home")
	dataHome := filepath.Join(root, "xdg-data")
	stateHome := filepath.Join(root, "xdg-state")
	cfgHome := filepath.Join(root, "xdg-cfg")
	fakeTmp := filepath.Join(root, "noexec-tmp")
	for _, d := range []string{home, dataHome, stateHome, cfgHome, fakeTmp} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("TMPDIR", fakeTmp)
	t.Setenv("ARGO_HERDR_CORE_BIN", "")
	t.Setenv("ARGO_HC_SOCKET", filepath.Join(root, "no-active-hc.sock"))

	seedBin := filepath.Join(root, "seed", "herdr-core")
	writeFakeHC(t, seedBin, "0.1.22", 1)
	t.Setenv("ARGO_HERDR_CORE_SEED", seedBin)

	dataDir, err := paths.DataDir()
	if err != nil {
		t.Fatal(err)
	}
	wantStagePrefix := filepath.Join(dataDir, "herdr-core", ".update-")

	localProbeLog := filepath.Join(root, "probed-local.log")
	netProbeLog := filepath.Join(root, "probed-net.log")
	makeScript := func(logPath, version string) string {
		return fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  printf '%%s\\n' \"$0\" >> %q\n  echo 'hc %s'\n  exit 0\nfi\nexit 0\n", logPath, version)
	}

	// 1. FromFile update with a 0644 binary stored inside TMPDIR must copy into
	// <DataDir()>/herdr-core/.update-* and execute the probe from there.
	localSrc := filepath.Join(fakeTmp, "herdr-core-candidate")
	if err := os.WriteFile(localSrc, []byte(makeScript(localProbeLog, "0.1.26")), 0644); err != nil {
		t.Fatal(err)
	}
	resLocal, err := Update(context.Background(), UpdateOptions{FromFile: localSrc})
	if err != nil {
		t.Fatalf("FromFile Update failed: %v", err)
	}
	if resLocal.Version != "0.1.26" {
		t.Fatalf("FromFile Update version = %q, want 0.1.26", resLocal.Version)
	}

	rawLog, err := os.ReadFile(localProbeLog)
	if err != nil {
		t.Fatalf("read localProbeLog after FromFile: %v", err)
	}
	localProbed := strings.TrimSpace(string(rawLog))
	if !strings.HasPrefix(localProbed, wantStagePrefix) {
		t.Fatalf("FromFile candidate executed at %q, want prefix %q (not TMPDIR %q)", localProbed, wantStagePrefix, fakeTmp)
	}
	if strings.HasPrefix(localProbed, fakeTmp) {
		t.Fatalf("FromFile candidate executed inside TMPDIR %q", localProbed)
	}

	// 2. Network release archive update must also extract and execute under
	// <DataDir()>/herdr-core/.update-* rather than TMPDIR.
	triple, err := TargetTriple(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	archiveBytes, archiveSHA := buildFakeTarGz(t, map[string]string{
		"herdr-core": makeScript(netProbeLog, "0.1.27"),
	})
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/core/latest.json":
			_ = json.NewEncoder(w).Encode(ReleaseManifest{
				Version:    "0.1.27",
				Generation: 1,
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

	resNet, err := Update(context.Background(), UpdateOptions{})
	if err != nil {
		t.Fatalf("network Update failed: %v", err)
	}
	if resNet.Version != "0.1.27" {
		t.Fatalf("network Update version = %q, want 0.1.27", resNet.Version)
	}

	rawLog, err = os.ReadFile(netProbeLog)
	if err != nil {
		t.Fatalf("read netProbeLog after network Update: %v", err)
	}
	netProbed := strings.TrimSpace(string(rawLog))
	if !strings.HasPrefix(netProbed, wantStagePrefix) {
		t.Fatalf("network candidate executed at %q, want prefix %q (not TMPDIR %q)", netProbed, wantStagePrefix, fakeTmp)
	}
	if strings.HasPrefix(netProbed, fakeTmp) {
		t.Fatalf("network candidate executed inside TMPDIR %q", netProbed)
	}

	// Verify staging directories were cleaned up.
	leftovers, err := filepath.Glob(filepath.Join(dataDir, "herdr-core", ".update-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("leftover update staging dirs = %v (err=%v)", leftovers, err)
	}
}
