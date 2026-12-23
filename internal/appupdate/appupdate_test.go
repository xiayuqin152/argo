package appupdate

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeMachO is a valid thin Mach-O header (no load commands) for arch.
func fakeMachO(arch string) []byte {
	cpu := uint32(0x0100000c) // CPU_TYPE_ARM64
	if arch == "amd64" {
		cpu = 0x01000007 // CPU_TYPE_X86_64
	}
	b := make([]byte, 32)
	binary.LittleEndian.PutUint32(b[0:], 0xfeedfacf)
	binary.LittleEndian.PutUint32(b[4:], cpu)
	binary.LittleEndian.PutUint32(b[12:], 2) // MH_EXECUTE
	return b
}

// stateDir isolates the package directory for one test.
func stateDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	dir, err := Dir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeZip builds the same layout mac/build.sh puts in the zip:
// Argo.app/Contents/Info.plist and Resources/local/manifest.json.
func writeZip(t *testing.T, dir, name, build, version, commit string, extra map[string]string) string {
	t.Helper()
	arch := normalizeArch(detectArch(name))
	if arch == "" {
		arch = "arm64"
	}
	return writeZipArch(t, dir, name, build, version, commit, arch, extra)
}

func writeZipArch(t *testing.T, dir, name, build, version, commit, exeArch string, extra map[string]string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>dev.loom.Loom</string>
<key>CFBundleName</key><string>Argo</string>
<key>CFBundleExecutable</key><string>Argo</string>
<key>CFBundleShortVersionString</key><string>` + version + `</string>
<key>CFBundleVersion</key><string>` + build + `</string>
<key>NSAppTransportSecurity</key><dict><key>NSAllowsLocalNetworking</key><true/></dict>
</dict></plist>`
	writeBytes := func(name string, body []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) { writeBytes(name, []byte(body)) }
	write("Argo.app/Contents/Info.plist", plist)
	writeBytes("Argo.app/Contents/MacOS/Argo", fakeMachO(exeArch))
	if commit != "" {
		write("Argo.app/Contents/Resources/local/manifest.json",
			`{"loomd":{"version":"`+version+`","commit":"`+commit+`","ptyd":1}}`)
	}
	for n, body := range extra {
		write(n, body)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPublishLatestAndOpen(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	zipPath := writeZip(t, src, "Argo-macos-arm64.zip", "1234", "0.1.0", "abc123def456", nil)
	wantSum := fileSum(t, zipPath)

	m, err := Publish(zipPath, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if m.Arch != "arm64" || m.Build != "1234" || m.Version != "0.1.0" || m.Commit != "abc123def456" {
		t.Fatalf("manifest: %+v", m)
	}
	if m.SHA256 != wantSum || m.Size <= 0 || !strings.HasPrefix(m.File, "Argo-macos-arm64-") {
		t.Fatalf("manifest digest: %+v", m)
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}

	got, err := Latest("arm64")
	if err != nil {
		t.Fatal(err)
	}
	if got != m {
		t.Fatalf("latest = %+v, want %+v", got, m)
	}
	_, f, err := Open("arm64")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	body, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if fileSumBytes(body) != wantSum {
		t.Fatal("served zip differs from the published one")
	}
}

func TestPublishArchivesVersionsAndAdvancesLatest(t *testing.T) {
	dir := stateDir(t)
	src := t.TempDir()
	old := writeZip(t, src, "Argo-macos-arm64.zip", "10", "0.1.0", "", nil)
	if _, err := Publish(old, "", "", "", false); err != nil {
		t.Fatal(err)
	}
	oldManifest, err := Latest("arm64")
	if err != nil {
		t.Fatal(err)
	}
	newer := writeZip(t, src, "Argo-macos-arm64.zip", "11", "0.1.1", "", nil)
	if _, err := Publish(newer, "", "", "", false); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var zips []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".zip") {
			zips = append(zips, e.Name())
		}
	}
	if len(zips) != 2 {
		t.Fatalf("zips after replace: %v", zips)
	}
	if _, err := os.Stat(filepath.Join(dir, oldManifest.File)); err != nil {
		t.Fatalf("old package archive lost: %v", err)
	}
	if m, err := Latest("arm64"); err != nil || m.Build != "11" {
		t.Fatalf("latest did not advance: %+v %v", m, err)
	}
	if n, err := NextBuild("arm64", 5); err != nil || n != 12 {
		t.Fatalf("next build: %d %v", n, err)
	}
}

func TestNextVersionFollowsPublishedPatch(t *testing.T) {
	stateDir(t)
	if version, err := NextVersion("arm64"); err != nil || version != "1.0.1" {
		t.Fatalf("first version: %q %v", version, err)
	}
	src := t.TempDir()
	for i, c := range []struct{ published, next string }{
		{"1.0.1", "1.0.2"},
		{"1.0.2", "1.0.3"},
		{"1.0.9", "1.0.10"},
		{"2.3.999", "2.3.1000"},
	} {
		build := strconv.Itoa(i + 1)
		if _, err := Publish(writeZip(t, src, "Argo-macos-arm64.zip", build, c.published, "", nil), "", "", "", false); err != nil {
			t.Fatal(err)
		}
		for read := 0; read < 2; read++ {
			if version, err := NextVersion("arm64"); err != nil || version != c.next {
				t.Fatalf("after publishing %s: %q %v, want %s", c.published, version, err, c.next)
			}
		}
		if m, err := Latest("arm64"); err != nil || m.Version != c.published {
			t.Fatalf("reading next version advanced the release: %+v %v", m, err)
		}
	}
	if version, err := NextVersion("amd64"); err != nil || version != "1.0.1" {
		t.Fatalf("unpublished architecture: %q %v", version, err)
	}
}

func TestNextVersionRefusesMalformedPublishedVersion(t *testing.T) {
	for _, version := range []string{"1.0", "1.0.x", "1.0.-1", "1.0.18446744073709551615", "1.0.18446744073709551616"} {
		t.Run(version, func(t *testing.T) {
			stateDir(t)
			if _, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "1", version, "", nil), "", "", "", false); err != nil {
				t.Fatal(err)
			}
			if _, err := NextVersion("arm64"); err == nil {
				t.Fatal("invalid or overflowing patch version accepted")
			}
		})
	}
	if _, err := NextVersion("mips"); !errors.Is(err, ErrInvalidArch) {
		t.Fatalf("invalid architecture: %v", err)
	}
}

func TestPublishRefusesBuildNotGreaterThanPublished(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	first, err := Publish(writeZip(t, src, "Argo-macos-arm64.zip", "20", "0.1.0", "", nil), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, build := range []string{"19", "20"} {
		_, err := Publish(writeZip(t, src, "Argo-macos-arm64.zip", build, "0.1.1", "", nil), "", "", "", false)
		if err == nil || !strings.Contains(err.Error(), "拒绝发布") ||
			!strings.Contains(err.Error(), "build "+build) || !strings.Contains(err.Error(), "build 20") {
			t.Fatalf("build %s was not refused with both builds: %v", build, err)
		}
		got, err := Latest("arm64")
		if err != nil || got != first {
			t.Fatalf("refused publish changed the release: %+v %v", got, err)
		}
	}
	// --force exists for a deliberate re-publish or rollback.
	forced, err := Publish(writeZip(t, src, "Argo-macos-arm64.zip", "19", "0.1.1", "", nil), "", "", "", true)
	if err != nil || forced.Build != "19" {
		t.Fatalf("forced publish: %+v %v", forced, err)
	}
	if got, err := Latest("arm64"); err != nil || got.Build != "19" {
		t.Fatalf("forced publish not served: %+v %v", got, err)
	}
}

func TestPublishWaitsForAnotherPublishersLock(t *testing.T) {
	dir := stateDir(t)
	zipPath := writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "20", "1.0.5", "", nil)
	lock, err := os.OpenFile(filepath.Join(dir, ".publish-arm64.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	done := make(chan error, 1)
	go func() {
		_, err := Publish(zipPath, "", "", "", false)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("publish bypassed the held lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publish did not resume after the lock was released")
	}
}

func TestConcurrentPublishCannotRollLatestBack(t *testing.T) {
	stateDir(t)
	const count = 16
	paths := make([]string, count)
	for i := range paths {
		paths[i] = writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", strconv.Itoa(100+i), "1.0.5", "", nil)
	}
	start := make(chan struct{})
	done := make(chan error, count)
	for _, zipPath := range paths {
		go func(path string) {
			<-start
			_, err := Publish(path, "", "", "", false)
			done <- err
		}(zipPath)
	}
	close(start)
	for range paths {
		if err := <-done; err != nil && !errors.Is(err, ErrNotNewer) {
			t.Error(err)
		}
	}
	latest, err := Latest("arm64")
	if err != nil || latest.Build != strconv.Itoa(100+count-1) {
		t.Fatalf("concurrent publishers lost the newest release: %+v %v", latest, err)
	}
}

func TestCompareBuilds(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1234", "1235", -1},
		{"1235", "1234", 1},
		{"1234", "1234", 0},
		{"1.2", "1.10", -1},
		{"1.10", "1.2", 1},
		{"12", "12.0", 0},
		{"12.0.1", "12", 1},
	}
	for _, c := range cases {
		if got := compareBuilds(c.a, c.b); got != c.want {
			t.Errorf("compareBuilds(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestPublishDetectsArchAndAcceptsFlags(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	aarch := writeZip(t, src, "anything-aarch64.zip", "1", "0.1.0", "", nil)
	if m, err := Publish(aarch, "", "", "", false); err != nil || m.Arch != "arm64" {
		t.Fatalf("aarch64: %+v %v", m, err)
	}
	x86 := writeZip(t, src, "Argo-macos-x86_64.zip", "1", "0.1.0", "", nil)
	if m, err := Publish(x86, "", "", "", false); err != nil || m.Arch != "amd64" {
		t.Fatalf("x86_64: %+v %v", m, err)
	}
	plain := writeZip(t, src, "Argo-macos.zip", "2", "0.1.0", "", nil)
	if _, err := Publish(plain, "", "", "", false); err == nil {
		t.Fatal("zip without an arch should fail")
	}
	if m, err := Publish(plain, "arm64", "deadbeef", "", false); err != nil || m.Arch != "arm64" || m.Commit != "deadbeef" {
		t.Fatalf("override: %+v %v", m, err)
	}
	embedded := writeZip(t, src, "Argo-macos-arm64.zip", "3", "0.1.0", "abc", nil)
	if _, err := Publish(embedded, "", "deadbeef", "", false); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("commit mismatch: %v", err)
	}
}

func TestPublishRejectsBadZips(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	notZip := filepath.Join(src, "Argo-macos-arm64.zip")
	if err := os.WriteFile(notZip, []byte("not a zip"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(notZip, "", "", "", false); err == nil {
		t.Fatal("non-zip accepted")
	}

	noPlist := filepath.Join(src, "noplist.zip")
	f, err := os.Create(noPlist)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("Argo.app/Contents/MacOS/Argo")
	w.Write([]byte("x"))
	zw.Close()
	f.Close()
	if _, err := Publish(noPlist, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "Info.plist") {
		t.Fatalf("missing plist: %v", err)
	}

	noBuild := writeZip(t, src, "nobuild.zip", "", "0.1.0", "", nil)
	if _, err := Publish(noBuild, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "CFBundleVersion") {
		t.Fatalf("missing build: %v", err)
	}
	badBuild := writeZip(t, src, "badbuild.zip", "1.x", "0.1.0", "", nil)
	if _, err := Publish(badBuild, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "点分数字") {
		t.Fatalf("bad build: %v", err)
	}
	noVersion := writeZip(t, src, "noversion.zip", "1", "", "", nil)
	if _, err := Publish(noVersion, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "CFBundleShortVersionString") {
		t.Fatalf("missing version: %v", err)
	}
}

func TestLatestAndOpenRejectUnknownOrCorruptState(t *testing.T) {
	dir := stateDir(t)
	if _, err := Latest("arm64"); err == nil {
		t.Fatal("empty state should have no release")
	}
	if _, err := Latest("mips"); err == nil {
		t.Fatal("unknown arch accepted")
	}
	src := t.TempDir()
	zipPath := writeZip(t, src, "Argo-macos-arm64.zip", "7", "0.1.0", "", nil)
	m, err := Publish(zipPath, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	// A manifest that names another arch is not served as arm64.
	m.Arch = "amd64"
	data, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "Argo-macos-arm64.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Latest("arm64"); err == nil {
		t.Fatal("cross-arch manifest accepted")
	}
}

func TestManifestValidate(t *testing.T) {
	good := Manifest{Arch: "arm64", Build: "1.2.3", Version: "0.1.0", Size: 10,
		SHA256: strings.Repeat("a", 64), PublishedAt: "2026-11-04T00:00:00Z", File: "Argo-macos-arm64-x.zip"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Manifest){
		"arch":    func(m *Manifest) { m.Arch = "mips" },
		"build":   func(m *Manifest) { m.Build = "1.a" },
		"version": func(m *Manifest) { m.Version = " " },
		"size":    func(m *Manifest) { m.Size = 0 },
		"sha":     func(m *Manifest) { m.SHA256 = strings.Repeat("A", 64) },
		"time":    func(m *Manifest) { m.PublishedAt = "yesterday" },
		"file":    func(m *Manifest) { m.File = "../escape.zip" },
		"zipCPU":  func(m *Manifest) { m.File = "Argo-macos-amd64.zip" },
		"commit":  func(m *Manifest) { m.Commit = "a b" },
		"conflicting commits": func(m *Manifest) {
			m.Commit = "0123456789ab"
			m.LocalLoomd = LoomdInfo{Version: "0.2.0", PTYD: 2, Commit: "abcdef012345"}
		},
	} {
		m := good
		mutate(&m)
		if err := m.Validate(); err == nil {
			t.Errorf("%s: invalid manifest accepted", name)
		}
	}
}

func fileSum(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileSumBytes(data)
}

func fileSumBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type zipEntry struct {
	name    string
	body    []byte
	symlink bool
}

// writeRawZip lets a test create entries the normal helper never does
// (traversal names, symlinks, a missing top-level app).
func writeRawZip(t *testing.T, dir, filename string, entries []zipEntry) string {
	t.Helper()
	path := filepath.Join(dir, filename)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name}
		if e.symlink {
			h.SetMode(os.ModeSymlink | 0o777)
		} else {
			h.SetMode(0o644)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func validEntries(build, version, commit, exeArch string) []zipEntry {
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>` +
		`<key>CFBundleExecutable</key><string>Argo</string>` +
		`<key>CFBundleShortVersionString</key><string>` + version + `</string>` +
		`<key>CFBundleVersion</key><string>` + build + `</string></dict></plist>`
	entries := []zipEntry{
		{name: "Argo.app/Contents/Info.plist", body: []byte(plist)},
		{name: "Argo.app/Contents/MacOS/Argo", body: fakeMachO(exeArch)},
	}
	if commit != "" {
		entries = append(entries, zipEntry{name: "Argo.app/Contents/Resources/local/manifest.json",
			body: []byte(`{"loomd":{"version":"` + version + `","commit":"` + commit + `","ptyd":1}}`)})
	}
	return entries
}

func TestPublishRejectsTraversalAndEscapingSymlinks(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	cases := map[string][]zipEntry{
		"dotdot": {
			{name: "../evil", body: []byte("x")},
		},
		"inside-dotdot": {
			{name: "Argo.app/../../evil", body: []byte("x")},
		},
		"absolute": {
			{name: "/tmp/evil", body: []byte("x")},
		},
		"escaping-symlink": append(validEntries("1", "0.1.0", "", "arm64"),
			zipEntry{name: "Argo.app/Contents/link", body: []byte("../../outside"), symlink: true}),
		"absolute-symlink": append(validEntries("1", "0.1.0", "", "arm64"),
			zipEntry{name: "Argo.app/Contents/link", body: []byte("/etc/passwd"), symlink: true}),
	}
	for name, entries := range cases {
		path := writeRawZip(t, src, name+".zip", entries)
		if _, err := Publish(path, "arm64", "", "", false); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	inside := append(validEntries("1", "0.1.0", "", "arm64"),
		zipEntry{name: "Argo.app/", body: nil},
		zipEntry{name: "Argo.app/Contents/link", body: []byte("MacOS/Argo"), symlink: true})
	if _, err := Publish(writeRawZip(t, src, "inside.zip", inside), "arm64", "", "", false); err == nil {
		t.Errorf("symlink inside the bundle should be rejected to match Mac AppUpdateZipInspector")
	}
}

func TestPublishRequiresExactlyOneTopLevelAppAndIgnoresNestedBundles(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	ok := writeZip(t, src, "Argo-macos-arm64.zip", "1", "0.1.0", "", map[string]string{
		"Argo.app/Contents/PlugIns/X.appex/Contents/Info.plist": "<plist/>",
		"Argo.app/Contents/Frameworks/Y.framework/Info.plist":   "<plist/>",
	})
	if _, err := Publish(ok, "", "", "", false); err != nil {
		t.Fatalf("nested bundles must be ignored: %v", err)
	}
	two := writeZip(t, src, "two.zip", "1", "0.1.0", "", map[string]string{
		"Evil.app/Contents/Info.plist": "<plist/>",
	})
	if _, err := Publish(two, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "顶层") {
		t.Fatalf("two top-level apps: %v", err)
	}
	deep := writeRawZip(t, src, "deep.zip", []zipEntry{
		{name: "foo/Argo.app/Contents/Info.plist", body: []byte("<plist/>")},
		{name: "foo/Argo.app/Contents/MacOS/Argo", body: fakeMachO("arm64")},
	})
	if _, err := Publish(deep, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "顶层") {
		t.Fatalf("deep app: %v", err)
	}
}

func TestPublishChecksExecutableArchitecture(t *testing.T) {
	stateDir(t)
	src := t.TempDir()
	wrong := writeZipArch(t, src, "Argo-macos-arm64.zip", "1", "0.1.0", "", "amd64", nil)
	if _, err := Publish(wrong, "", "", "", false); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("arch mismatch: %v", err)
	}
	if m, err := Publish(wrong, "amd64", "", "", false); err != nil || m.Arch != "amd64" {
		t.Fatalf("explicit amd64: %+v %v", m, err)
	}
	noExe := writeRawZip(t, src, "noexe.zip", []zipEntry{
		{name: "Argo.app/Contents/Info.plist", body: []byte(`<plist version="1.0"><dict>` +
			`<key>CFBundleVersion</key><string>1</string>` +
			`<key>CFBundleShortVersionString</key><string>0.1.0</string></dict></plist>`)},
		{name: "Argo.app/Contents/MacOS/Argo", body: fakeMachO("arm64")},
	})
	if _, err := Publish(noExe, "arm64", "", "", false); err == nil || !strings.Contains(err.Error(), "CFBundleExecutable") {
		t.Fatalf("missing executable key: %v", err)
	}
}

// FT45-01: notes are plain text the LD writes; the limits count characters
// (runes), not bytes, and are the same on the Mac.
func TestNormalizeNotes(t *testing.T) {
	cjk80 := strings.Repeat("修", 80)
	lines := func(n int) string { return strings.TrimSuffix(strings.Repeat("修好：切回不卡\n", n), "\n") }
	for _, c := range []struct {
		name, in, want, err string
	}{
		{"empty", "", "", ""},
		{"blank lines only", "\n \r\n\n", "", ""},
		{"crlf, trailing spaces, outer blank lines", "\r\n修好：切回不卡  \r\n新增：⌃⌘J\r\n\r\n", "修好：切回不卡\n新增：⌃⌘J", ""},
		{"inner blank line kept", "a\n\nb", "a\n\nb", ""},
		{"80 characters of 3 bytes", cjk80, cjk80, ""},
		{"30 lines", lines(30), lines(30), ""},
		{"81 characters", cjk80 + "修", "", "第 1 行有 81 个字"},
		{"31 lines", lines(31), "", "31 行"},
		{"tab", "a\tb", "", "第 1 行含控制字符"},
		{"bidi override", "ok\n\u202egnp.exe", "", "第 2 行含控制字符"},
		{"nul", "a\x00", "", "控制字符"},
		{"not utf-8", "a\xffb", "", "UTF-8"},
	} {
		got, err := NormalizeNotes(c.in)
		if c.err == "" && (err != nil || got != c.want) {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: err %v, want it to mention %q", c.name, err, c.err)
		}
	}
}

// Notes ride along in the manifest. A refused publish leaves the published
// package and its notes untouched and no file behind; a forced re-publish of
// the same bytes replaces the notes.
func TestPublishCarriesNotesAndRefusalsLeaveNothing(t *testing.T) {
	dir := stateDir(t)
	src := t.TempDir()
	zip10 := writeZip(t, src, "Argo-macos-arm64.zip", "10", "0.1.0", "", nil)
	m, err := Publish(zip10, "", "", "修好：切回不卡\n", false)
	if err != nil || m.Notes != "修好：切回不卡" {
		t.Fatalf("publish: %+v %v", m, err)
	}
	before, _ := os.ReadDir(dir)
	zip11 := writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "11", "0.1.1", "", nil)
	if _, err := Publish(zip11, "", "", strings.Repeat("长", 81), false); err == nil || !strings.Contains(err.Error(), "更新说明") {
		t.Fatalf("over-long notes accepted: %v", err)
	}
	if after, _ := os.ReadDir(dir); len(after) != len(before) {
		t.Fatalf("refused publish left files: %v → %v", before, after)
	}
	if got, err := Latest("arm64"); err != nil || got != m {
		t.Fatalf("refused publish changed the release: %+v %v", got, err)
	}
	forced, err := Publish(zip10, "", "", "修好：切回不卡\n新增：⌃⌘J", true)
	if err != nil || forced.SHA256 != m.SHA256 {
		t.Fatalf("forced re-publish: %+v %v", forced, err)
	}
	if got, _ := Latest("arm64"); got.Notes != "修好：切回不卡\n新增：⌃⌘J" {
		t.Fatalf("notes after re-publish: %q", got.Notes)
	}
}

// A hand-edited manifest with bad notes is refused when read back, like any
// other field.
func TestLatestRefusesAManifestWithBadNotes(t *testing.T) {
	dir := stateDir(t)
	m, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "10", "0.1.0", "", nil), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	m.Notes = "ok\n\u202eevil"
	body, _ := json.Marshal(m)
	if err := os.WriteFile(manifestPath(dir, "arm64"), body, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Latest("arm64"); err == nil || !strings.Contains(err.Error(), "更新说明") {
		t.Fatalf("bad notes served: %v", err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPublishRecordsTheBundledLocalLoomd(t *testing.T) {
	const local = "Argo.app/Contents/Resources/local/manifest.json"
	const remote = "Argo.app/Contents/Resources/remote/manifest.json"
	for _, c := range []struct {
		name, manifest string
		want           LoomdInfo
		err            string
	}{
		{"current", `{"loomd":{"version":"0.2.0","commit":" abc1234 ","ptyd":2,"build":130},"files":{}}`, LoomdInfo{Version: "0.2.0", Commit: "abc1234", PTYD: 2, Build: 130}, ""},
		{"before build numbers", `{"loomd": {"version": "0.1.0", "commit": "f5c7b162218a", "ptyd": 1},"files":{}}`, LoomdInfo{Version: "0.1.0", Commit: "f5c7b162218a", PTYD: 1}, ""},
		{"no local manifest", "", LoomdInfo{}, ""},
		{"damaged", `{"loomd":`, LoomdInfo{}, "local/manifest.json"},
		{"no ptyd", `{"loomd":{"version":"0.2.0"}}`, LoomdInfo{}, "ptyd"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := stateDir(t)
			extra := map[string]string{}
			if c.manifest != "" {
				extra[local] = c.manifest
			} else {
				extra[remote] = `{"loomd":`
			}
			m, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "130", "0.2.0", "", extra), "", "", "", false)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.LocalLoomd != c.want || m.Commit != c.want.Commit {
				t.Fatalf("localLoomd = %+v, commit = %q, want %+v", m.LocalLoomd, m.Commit, c.want)
			}
			if got, err := Latest("arm64"); err != nil || got != m {
				t.Fatalf("latest = %+v, %v", got, err)
			}
			body := mustRead(t, manifestPath(dir, "arm64"))
			wantLocal := c.want != (LoomdInfo{})
			if bytes.Contains(body, []byte(`"localLoomd"`)) != wantLocal || bytes.Contains(body, []byte(`"remoteLoomd"`)) {
				t.Fatalf("stored manifest: %s", body)
			}
		})
	}
}

func TestReadLegacyManifestIgnoresRemoteLoomd(t *testing.T) {
	dir := stateDir(t)
	want, err := Publish(writeZip(t, t.TempDir(), "Argo-macos-arm64.zip", "10", "0.1.0", "", nil), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	legacy := struct {
		Manifest
		RemoteLoomd LoomdInfo `json:"remoteLoomd"`
	}{want, LoomdInfo{Version: "0.9.0", Commit: "old123", PTYD: 2, Build: 8}}
	body, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	index := manifestPath(dir, "arm64")
	if err := os.WriteFile(index, body, 0600); err != nil {
		t.Fatal(err)
	}
	got, f, err := Open("arm64")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got != want {
		t.Fatalf("open = %+v, want %+v", got, want)
	}
	if got, err := Verify("arm64"); err != nil || got.Manifest != want {
		t.Fatalf("verify = %+v, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, index), body) {
		t.Fatal("reading the legacy manifest rewrote it")
	}
}
