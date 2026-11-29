package vscode

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func nestedBridge(t *testing.T) fstest.MapFS {
	t.Helper()
	src := fstest.MapFS{}
	if err := fs.WalkDir(embeddedBridge(), "loom-bridge", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(embeddedBridge(), name)
		src[name] = &fstest.MapFile{Data: b}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ext/model.js", "ext/deep/module.js", "a.js", "a/module.js", "ext/_runtime.js", "ext/_shared/module.js", "ext/\ue000.js", "ext/\U00010000.js"} {
		src["loom-bridge/"+name] = &fstest.MapFile{Data: []byte("module.exports = 'v1';\n")}
	}
	for _, name := range []string{"test/root.js", "ext/test/a.js", "ext/tests/a.js", "ext/__tests__/a.js", "ext/node_modules/a/index.js", "ext/.hidden/a.js", "ext/dev.txt", "ext/model.test.js", "ext/model.spec.js", "ext/model.js.map", "README.md", "ext/package.json"} {
		src["loom-bridge/"+name] = &fstest.MapFile{Data: []byte("not published")}
	}
	return src
}

func writeBridgeTree(t *testing.T, dir string, src fstest.MapFS) {
	t.Helper()
	for name, file := range src {
		target := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(name, "loom-bridge/")))
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, file.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func loadedBridgeHash(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("node", "-p", "require(process.argv[1])", filepath.Join(dir, "content-hash.js")).CombinedOutput()
	if err != nil {
		t.Fatalf("loaded bridge hash: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func treeHash(t *testing.T, src fs.FS, root string) string {
	t.Helper()
	hash, err := extensionHash(src, root)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func TestExtensionHashChangesWhenOnlyNestedModuleChanges(t *testing.T) {
	src := bridgeFS("0.1.0", "unchanged entry point")
	src["loom-bridge/ext/model.js"] = &fstest.MapFile{Data: []byte("v1")}
	before := treeHash(t, src, "loom-bridge")
	src["loom-bridge/ext/model.js"] = &fstest.MapFile{Data: []byte("v2")}
	if treeHash(t, src, "loom-bridge") == before {
		t.Fatal("hash missed nested-only content change at the same package version")
	}
}

func TestExtensionTreeHashesNestedPublishedModulesInSameOrder(t *testing.T) {
	src := nestedBridge(t)
	raw := t.TempDir()
	writeBridgeTree(t, raw, src)
	before := treeHash(t, src, "loom-bridge")
	if got := loadedBridgeHash(t, raw); got != before {
		t.Fatalf("Go/JS hashes differ (including nested UTF-8 paths): %s != %s", before, got)
	}
	// Development files never affect either hash, even beside a module.
	for name, file := range src {
		if string(file.Data) == "not published" {
			src[name] = &fstest.MapFile{Data: []byte("changed development file")}
		}
	}
	writeBridgeTree(t, raw, src)
	if got := treeHash(t, src, "loom-bridge"); got != before || loadedBridgeHash(t, raw) != before {
		t.Fatal("non-published content changed the hash")
	}
	// This is the only published content changed; package.json stays fixed.
	src["loom-bridge/ext/deep/module.js"] = &fstest.MapFile{Data: []byte("module.exports = 'v2';\n")}
	writeBridgeTree(t, raw, src)
	after := treeHash(t, src, "loom-bridge")
	if after == before || loadedBridgeHash(t, raw) != after {
		t.Fatal("nested-only content change was missed or Go/JS order differs")
	}
}

func TestExtensionHashCoversPreviewAssets(t *testing.T) {
	src := nestedBridge(t)
	dir := t.TempDir()
	for _, name := range []string{"preview.css", "mermaid-LICENSE.txt", "MERMAID_VERSION"} {
		before := treeHash(t, src, "loom-bridge")
		src["loom-bridge/"+name] = &fstest.MapFile{Data: []byte("changed preview payload")}
		writeBridgeTree(t, dir, src)
		after := treeHash(t, src, "loom-bridge")
		if after == before || loadedBridgeHash(t, dir) != after {
			t.Fatalf("preview asset %s missed or hash mismatch", name)
		}
	}
}

func TestExtensionTreeInstallPrunesObsoleteNestedFiles(t *testing.T) {
	src := nestedBridge(t)
	extDir := t.TempDir()
	dest := filepath.Join(extDir, "loom.loom-bridge-0.1.0")
	other := filepath.Join(extDir, "other-extension", "keep.js")
	if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installExtensionFS(extDir, src, "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "ext", "deep", "module.js")); err != nil || string(b) != "module.exports = 'v1';\n" {
		t.Fatalf("deeply nested module not installed: %q %v", b, err)
	}
	// Delete subtrees and replace a file with nested modules across a
	// same-version update.
	delete(src, "loom-bridge/ext/deep/module.js")
	src["loom-bridge/ext/deep.js"] = &fstest.MapFile{Data: []byte("module.exports = 'new';")}
	delete(src, "loom-bridge/ext/model.js")
	src["loom-bridge/ext/model.js/value.js"] = &fstest.MapFile{Data: []byte("module.exports = 'v2';")}
	delete(src, "loom-bridge/a/module.js")
	src["loom-bridge/a"] = &fstest.MapFile{Data: []byte("not a published JS module")}
	if err := os.MkdirAll(filepath.Join(dest, "ext", "old-empty"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "ext", "obsolete.js"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installExtensionFS(extDir, src, "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	want, err := extensionFiles(src, "loom-bridge")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := fs.WalkDir(os.DirFS(dest), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			got = append(got, name)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// WalkDir is directory ordered, whereas the hash sorts full paths.
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("installed %v, want %v", got, want)
	}
	for _, name := range []string{"ext/deep", "ext/old-empty", "a", "ext/obsolete.js", "test"} {
		if _, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("obsolete entry %s survived: %v", name, err)
		}
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "keep" {
		t.Fatalf("other extension changed: %q %v", b, err)
	}
	if loadedBridgeHash(t, dest) != treeHash(t, src, "loom-bridge") {
		t.Fatal("installed tree differs from published payload")
	}
}

func TestExtensionTreeInstallDoesNotFollowDestinationSymlinks(t *testing.T) {
	for _, link := range []string{".", "ext", "ext/model.js"} {
		t.Run(link, func(t *testing.T) {
			src := nestedBridge(t)
			extDir := t.TempDir()
			dest := filepath.Join(extDir, "loom.loom-bridge-0.1.0")
			if err := installExtensionFS(extDir, src, "loom-bridge"); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			keep := filepath.Join(outside, "model.js")
			if err := os.WriteFile(keep, []byte("keep outside"), 0600); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dest, filepath.FromSlash(link))
			if err := os.RemoveAll(target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, target); err != nil {
				t.Fatal(err)
			}
			if err := installExtensionFS(extDir, src, "loom-bridge"); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 1 {
				t.Fatalf("wrote through symlink: %v %v", entries, err)
			}
			if b, err := os.ReadFile(keep); err != nil || string(b) != "keep outside" {
				t.Fatalf("outside file changed: %q %v", b, err)
			}
			if loadedBridgeHash(t, dest) != treeHash(t, src, "loom-bridge") {
				t.Fatal("symlink replacement did not install the payload")
			}
		})
	}
}

func TestPrepareBridgeDetectsNestedOnlyUpdateAndReloadsHost(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil)})
	pid, _ := fakePID(t, ts)
	sup := supervisorPID(l)
	src := nestedBridge(t)
	if err := installExtensionFS(l.Extensions, src, "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(l.Extensions, "loom.loom-bridge-0.1.0")
	loaded := loadedBridgeHash(t, dest)
	src["loom-bridge/ext/model.js"] = &fstest.MapFile{Data: []byte("module.exports = 'v2';\n")}
	ts.m.upgrade.cancel()
	ts.m.upgrade.wg.Wait()
	u, err := prepareBridgeFS(ts.m, src)
	if err != nil {
		t.Fatal(err)
	}
	ts.m.upgrade = u
	u.start()
	if !u.changed || !u.active || u.hash == loaded {
		t.Fatal("startup missed nested-only content change")
	}
	if b, err := os.ReadFile(filepath.Join(dest, "ext", "model.js")); err != nil || string(b) != "module.exports = 'v2';\n" {
		t.Fatalf("nested module not upgraded: %q %v", b, err)
	}
	old := upgradeExt(t, l, loaded)
	msg := old.read()
	if msg["type"] != "reload" {
		t.Fatalf("host did not receive reload: %v", msg)
	}
	old.send(map[string]any{"id": msg["id"], "result": map[string]bool{"ok": true}})
	old.conn.Close()
	current := loadedBridgeHash(t, dest)
	if current != u.hash {
		t.Fatalf("reloaded JS hash %s != Go hash %s", current, u.hash)
	}
	upgradeExt(t, l, current)
	select {
	case <-u.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("updated host was not recognized")
	}
	if got, _ := fakePID(t, ts); got != pid || supervisorPID(l) != sup {
		t.Fatal("online update restarted the server")
	}
	// Source and installed hashes now match: next startup does no copy.
	again, err := prepareBridgeFS(ts.m, src)
	if err != nil {
		t.Fatal(err)
	}
	defer again.cancel()
	if again.changed {
		t.Fatal("updated payload still appears stale")
	}
}
