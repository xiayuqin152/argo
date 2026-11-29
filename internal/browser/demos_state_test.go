package browser

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile"
)

// BG247-01 (D68): the demo library lives under the state root, so the
// tests put it where the backups and the inventory look for it.
func demoStateLayout(t *testing.T) (Layout, statefile.Dirs) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "config"))
	d, err := statefile.DefaultDirs()
	if err != nil {
		t.Fatal(err)
	}
	return Layout{State: filepath.Join(d.State, "browser")}, d
}

// installV0 copies the entry a build before BG247-01 wrote (meta.json
// without a version, the Agent guide only in demo.md) into ws.
func installV0(t *testing.T, l Layout, ws string) string {
	t.Helper()
	dir := filepath.Join(l.State, "demos", ws, "d0123456789")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"meta.json", "demo.json", "demo.md"} {
		b, err := os.ReadFile(filepath.Join("testdata", "demo-v0", n))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func live(string) error { return nil }

// Both record files of a demo are user state with message text: in the
// hourly snapshot, and rewritten by the purge.
func TestDemoLibraryIsBackedUpUserState(t *testing.T) {
	l, d := demoStateLayout(t)
	if _, err := storeDemo(l, "w1", DemoEntry{ID: "d1234abcd", Name: "结算"}, []byte(demoBody), "# 指南\n", live); err != nil {
		t.Fatal(err)
	}
	snap, err := statefile.TakeSnapshot(d, statefile.ReasonHourly, "", false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range snap.Files {
		if strings.HasPrefix(f.Rel, "browser/demos/") {
			got = append(got, f.Kind+":"+f.Rel)
		}
	}
	want := "browser-demo:browser/demos/w1/d1234abcd/demo.json,browser-demo-meta:browser/demos/w1/d1234abcd/meta.json"
	if strings.Join(got, ",") != want {
		t.Fatalf("snapshot holds %v", got)
	}
	for _, rel := range []string{"browser/demos/w1/d1234abcd/demo.json", "browser/demos/w1/d1234abcd/meta.json"} {
		if k := statefile.KindOf(statefile.StateRoot, rel); k == nil || k.Text != statefile.UserText || k.Class != "browser-demos" {
			t.Fatalf("%s: kind %+v", rel, k)
		}
	}
}

// An entry written before the library had a version is upgraded once,
// after a byte-for-byte copy, and keeps its guide text; it lists, replays
// and resolves as before.
func TestDemoLibraryUpgradesAnOldEntry(t *testing.T) {
	l, _ := demoStateLayout(t)
	dir := installV0(t, l, "w1")
	orig, _ := os.ReadFile(filepath.Join(dir, "meta.json"))
	guide, _ := os.ReadFile(filepath.Join(dir, "demo.md"))
	list, err := ListDemos(l, "w1")
	if err != nil || len(list) != 1 || list[0].Name != "登录" || list[0].Markdown != filepath.Join(dir, "demo.md") {
		t.Fatalf("list %+v %v", list, err)
	}
	copies, _ := filepath.Glob(filepath.Join(dir, "meta.json.pre-v1-*"))
	if len(copies) != 1 {
		t.Fatalf("upgrade copies %v", copies)
	}
	if b, _ := os.ReadFile(copies[0]); !bytes.Equal(b, orig) {
		t.Fatalf("copy %s differs from the original", copies[0])
	}
	m, _ := os.ReadFile(filepath.Join(dir, "meta.json"))
	if !strings.Contains(string(m), `"version": 1`) || !strings.Contains(string(m), "起始页面：https://example.test/login") {
		t.Fatalf("upgraded meta %s", m)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "demo.md")); !bytes.Equal(b, guide) {
		t.Fatalf("guide changed: %q", b)
	}
	if d, err := LoadDemoRef(l, "w1", "demo:登录"); err != nil || len(d.Steps) != 1 {
		t.Fatalf("replay ref %+v %v", d, err)
	}
}

// A record the library cannot read is set aside (bytes kept) and reported
// in the health warnings; the other demos stay usable.
func TestDemoLibrarySetsABrokenEntryAside(t *testing.T) {
	l, _ := demoStateLayout(t)
	for _, id := range []string{"d1234abcd", "d5678efgh", "d0000aaaa"} {
		if _, err := storeDemo(l, "w1", DemoEntry{ID: id, Name: id}, []byte(demoBody), "# 指南\n", live); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ id, file, body, ref string }{
		{"d1234abcd", "meta.json", `{"version":1,"name":`, ""},
		{"d0000aaaa", "meta.json", `{"version":1,"id":"dzzzzzzzz"}`, ""}, // JSON, but not this entry's record
		{"d5678efgh", "demo.json", `{"version":1,"name":`, "demo:d5678efgh"},
	} {
		p := filepath.Join(l.State, "demos", "w1", c.id, c.file)
		if err := os.WriteFile(p, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if c.ref == "" {
			list, err := ListDemos(l, "w1")
			for _, e := range list {
				if e.ID == c.id {
					t.Fatalf("a broken meta.json is still listed: %+v", list)
				}
			}
			if err != nil || len(list) == 0 {
				t.Fatalf("list with a broken meta.json: %+v %v", list, err)
			}
		} else if _, err := LoadDemoRef(l, "w1", c.ref); err == nil || !strings.Contains(err.Error(), "无法读取") {
			t.Fatalf("replaying a broken demo.json: %v", err)
		}
		set, _ := filepath.Glob(p + ".invalid-*")
		if b, _ := os.ReadFile(firstOf(set)); len(set) != 1 || string(b) != c.body {
			t.Fatalf("%s set aside as %v", c.file, set)
		}
		found := false
		for _, w := range statefile.Warnings() {
			found = found || strings.Contains(w.Message, p)
		}
		if !found {
			t.Fatalf("no health warning names %s: %+v", p, statefile.Warnings())
		}
	}
}

func firstOf(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// The guide the Agent reads (demo.md) follows meta.json: after the purge
// rewrote the text there, every library's demo.md is written again.
func TestDemoGuideFollowsRewrittenText(t *testing.T) {
	l, _ := demoStateLayout(t)
	h, err := New(Options{Layout: l})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	if _, err := storeDemo(l, "w1", DemoEntry{ID: "d1234abcd"}, []byte(demoBody), "打开 https://inner.example/x 登录\n", live); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(l.State, "demos", "w1", "d1234abcd", "meta.json")
	b, _ := os.ReadFile(p)
	out, ok := statefile.RedactStrings(b, func(s string) string { return strings.ReplaceAll(s, "https://inner.example/x", "[已清理]") })
	if !ok {
		t.Fatalf("meta.json does not hold the guide: %s", b)
	}
	if err := statefile.WriteAtomic(p, out); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(p)
	// The first rewrite fails (the entry's directory is read-only): the demo
	// stays listed and the next read writes the guide.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	statefile.TextRewritten()
	list, err := ListDemos(l, "w1")
	os.Chmod(dir, 0o700)
	if err != nil || len(list) != 1 {
		t.Fatalf("list while demo.md cannot be written: %+v %v", list, err)
	}
	statefile.TextRewritten()
	if md, _ := os.ReadFile(filepath.Join(dir, "demo.md")); string(md) != "打开 [已清理] 登录\n" {
		t.Fatalf("demo.md after the rewrite: %q", md)
	}
	// A demo.md that is a link is replaced, its target left alone.
	outside := filepath.Join(t.TempDir(), "elsewhere.md")
	os.WriteFile(outside, []byte("别人的文件"), 0o600)
	os.Remove(filepath.Join(dir, "demo.md"))
	if err := os.Symlink(outside, filepath.Join(dir, "demo.md")); err != nil {
		t.Fatal(err)
	}
	ListDemos(l, "w1")
	info, _ := os.Lstat(filepath.Join(dir, "demo.md"))
	if b, _ := os.ReadFile(outside); string(b) != "别人的文件" || info == nil || !info.Mode().IsRegular() {
		t.Fatalf("link target %q, demo.md %v", b, info)
	}
}
