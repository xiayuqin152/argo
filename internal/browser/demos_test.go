package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const demoBody = `{"version":1,"url":"https://a.test/","steps":[{"action":"click","target":{"role":"button","name":"登录","framePath":[]}},{"action":"fill","target":{"role":"textbox","name":"客户","framePath":[]},"text":"{{customer}}"}]}`

func (e *brokerEnv) demoCall(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var raw string
	if body != nil {
		b, _ := json.Marshal(body)
		raw = string(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+brokerToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func demoSave(id, name string) map[string]any {
	return map[string]any{"id": id, "name": name, "demo": json.RawMessage(demoBody), "markdown": "# 演示\nargo browser replay demo:" + id + "\n"}
}

// FT127-02: a demo handed to an Agent is kept per workspace outside the
// upload directory, listed newest first, replayable by demo:<id> or its
// unique name, and gone with Delete or the workspace.
func TestDemoLibrarySaveListRefDelete(t *testing.T) {
	e := newBrokerEnv(t)
	code, saved := e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d1234abcd", "  结算 [*?] 2026-11-06  "))
	if code != 200 {
		t.Fatalf("save = %d %v", code, saved)
	}
	dir := filepath.Join(e.h.layout.State, "demos", "w1", "d1234abcd")
	if saved["json"] != filepath.Join(dir, "demo.json") || saved["markdown"] != filepath.Join(dir, "demo.md") || saved["name"] != "结算 [*?] 2026-11-06" {
		t.Fatalf("saved %v", saved)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "demo.md")); !strings.Contains(string(b), "replay demo:d1234abcd") {
		t.Fatalf("md %q", b)
	}
	e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d5678efgh", "第二个"))
	_, list := e.demoCall(t, "GET", "/api/browser/demos?ws=w1", nil)
	demos, _ := list["demos"].([]any)
	if len(demos) != 2 || demos[0].(map[string]any)["id"] != "d5678efgh" || demos[1].(map[string]any)["steps"] != 2.0 || fmt.Sprint(demos[1].(map[string]any)["vars"]) != "[customer]" {
		t.Fatalf("list %v", list)
	}
	if _, other := e.demoCall(t, "GET", "/api/browser/demos?ws=w2", nil); len(other["demos"].([]any)) != 0 {
		t.Fatalf("another workspace sees %v", other)
	}
	for _, ref := range []string{"demo:d1234abcd", "demo:结算 [*?] 2026-11-06"} {
		d, err := LoadDemoRef(e.h.layout, "w1", ref)
		if err != nil || len(d.Steps) != 2 || d.Steps[0].Target.Name != "登录" {
			t.Fatalf("%s: %v %+v", ref, err, d)
		}
	}
	e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d9999zzzz", "第二个"))
	for ref, want := range map[string]string{"demo:第二个": "d5678efgh", "demo:nope": "没有", "demo:../w2/x": "没有"} {
		if _, err := LoadDemoRef(e.h.layout, "w1", ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	if _, err := LoadDemoRef(e.h.layout, "w2", "demo:d1234abcd"); err == nil {
		t.Fatal("another workspace replays w1's demo")
	}
	if code, _ := e.demoCall(t, "DELETE", "/api/browser/demos/d1234abcd?ws=w1", nil); code != 200 {
		t.Fatalf("delete = %d", code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("deleted demo still on disk: %v", err)
	}
}

// Deleting a workspace moves its demo library into the backup and
// restoring brings it back (FT15-01, D68); a save that passed its
// workspace check before the deletion does not start a new library.
func TestDemoLibraryBackupAndRestore(t *testing.T) {
	e := newBrokerEnv(t)
	e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d1234abcd", "结算"))
	lib := e.h.Demos()
	if sum, err := lib.Summary(context.Background(), "w1"); err != nil || sum.Count != 1 || sum.Bytes <= 0 || sum.Keys[0] != "d1234abcd" {
		t.Fatalf("summary %+v %v", sum, err)
	}
	root := filepath.Join(e.h.layout.State, "demos", "w1")
	backup := t.TempDir()
	if err := lib.BackupData("w1", backup, "b1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("library kept after the backup: %v", err)
	}
	gone := func(string) error { return context.Canceled }
	if _, err := storeDemo(e.h.layout, "w1", DemoEntry{ID: "d5678efgh"}, []byte(demoBody), "m", gone); err == nil {
		t.Fatal("a save after the deletion succeeded")
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("a late save started a library under the deleted id: %v", err)
	}
	if err := lib.RestoreData("w1", backup); err != nil {
		t.Fatal(err)
	}
	if d, err := LoadDemoRef(e.h.layout, "w1", "demo:结算"); err != nil || len(d.Steps) != 2 {
		t.Fatalf("restored demo %+v %v", d, err)
	}
	if err := lib.RestoreData("w1", backup); err != nil {
		t.Fatalf("restoring an empty backup: %v", err)
	}
}

func TestDemoLibraryRejectsAndLeavesNothingHalfWritten(t *testing.T) {
	e := newBrokerEnv(t)
	bad := []map[string]any{
		{"id": "../x", "name": "a", "demo": json.RawMessage(demoBody), "markdown": "m"},
		{"id": "d1234abcd", "name": "a", "demo": json.RawMessage(`{"version":1,"url":"https://a.test/","steps":[]}`), "markdown": "m"},
		{"id": "d1234abcd", "name": "a", "demo": json.RawMessage(`{"version":2}`), "markdown": "m"},
	}
	for _, b := range bad {
		if code, out := e.demoCall(t, "POST", "/api/browser/demos?ws=w1", b); code != 400 {
			t.Fatalf("%v = %d %v", b["id"], code, out)
		}
	}
	if code, _ := e.demoCall(t, "POST", "/api/browser/demos?ws=nope", demoSave("d1234abcd", "a")); code != 404 {
		t.Fatalf("unknown workspace = %d", code)
	}
	e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d1234abcd", "a"))
	if code, _ := e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d1234abcd", "b")); code != 409 {
		t.Fatalf("same id twice = %d", code)
	}
	// A write that fails midway (the library cannot take a new entry) keeps no temp entry.
	root := filepath.Join(e.h.layout.State, "demos", "w1")
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	code, _ := e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d0000aaaa", "c"))
	_ = os.Chmod(root, 0o700)
	entries, _ := os.ReadDir(root)
	if code != 500 || len(entries) != 1 || entries[0].Name() != "d1234abcd" {
		t.Fatalf("failed save = %d, left %v", code, entries)
	}
	if code, _ := e.demoCall(t, "DELETE", "/api/browser/demos/"+url.PathEscape("..")+"?ws=w1", nil); code != 400 && code != 404 {
		t.Fatalf("delete .. = %d", code)
	}
}

// The library keeps the newest maxDemos per workspace.
func TestDemoLibraryKeepsTheNewest(t *testing.T) {
	e := newBrokerEnv(t)
	base := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	const keep = 100
	for i := 0; i <= keep; i++ {
		e.h.now = func() time.Time { return base.Add(time.Duration(i) * time.Second) }
		if code, out := e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave(fmt.Sprintf("d%08d", i), "a")); code != 200 {
			t.Fatalf("save %d = %d %v", i, code, out)
		}
	}
	list, _ := ListDemos(e.h.layout, "w1")
	if len(list) != keep || list[0].ID != fmt.Sprintf("d%08d", keep) || list[len(list)-1].ID != "d00000001" {
		t.Fatalf("kept %d, newest %s, oldest %s", len(list), list[0].ID, list[len(list)-1].ID)
	}
}

// FT127-02 ③: replay args may name a library demo; the hub loads it for the
// caller's own workspace before anything runs.
func TestReplayResolvesALibraryRef(t *testing.T) {
	e := newBrokerEnv(t)
	e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d1234abcd", "登录演示"))
	raw, _ := json.Marshal(ReplayArgs{Ref: "demo:登录演示", DryRun: true})
	_, err := e.h.Do(context.Background(), Caller{WS: "w2", Run: "r"}, Params{Op: "replay", Args: raw})
	if err == nil || !strings.Contains(err.Error(), "没有") {
		t.Fatalf("w2 replays w1's demo: %v", err)
	}
	a := ReplayArgs{Ref: "demo:登录演示"}
	if err := a.resolve(e.h.layout, "w1"); err != nil || len(a.Demo.Steps) != 2 || a.Ref != "" {
		t.Fatalf("resolve: %v %+v", err, a)
	}
}

func TestStoreDemoSkipsFullScanUnderMaxDemosAndExcludesSymlinks(t *testing.T) {
	e := newBrokerEnv(t)
	root, err := demoRoot(e.h.layout, "w1")
	if err != nil {
		t.Fatal(err)
	}
	// Plant one matching demo dir with corrupt meta.json: if listDemosLocked runs,
	// demoEntry quarantines meta.json into meta.json.invalid-*.
	corruptDir := filepath.Join(root, "d0000corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	corruptMeta := filepath.Join(corruptDir, "meta.json")
	if err := os.WriteFile(corruptMeta, []byte(`{"version":1,"id":`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Plant >maxDemos symlinks whose names match demoIDPattern and non-matching dirs.
	// d.IsDir() excludes symlinks, so count must stay <= maxDemos and skip listDemosLocked.
	target := t.TempDir()
	for i := 0; i < maxDemos+5; i++ {
		link := filepath.Join(root, fmt.Sprintf("d99%06d", i))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "not-a-demo-id"), 0o700); err != nil {
		t.Fatal(err)
	}

	if code, out := e.demoCall(t, "POST", "/api/browser/demos?ws=w1", demoSave("d1234abcd", "ok")); code != 200 {
		t.Fatalf("save = %d %v", code, out)
	}
	// Corrupt meta.json was NOT touched/quarantined because listDemosLocked was skipped.
	if _, err := os.Stat(corruptMeta); err != nil {
		t.Fatalf("corrupt meta.json was touched (listDemosLocked ran prematurely): %v", err)
	}
	if q, _ := filepath.Glob(corruptMeta + ".invalid-*"); len(q) != 0 {
		t.Fatalf("unexpected quarantine files (listDemosLocked ran prematurely): %v", q)
	}
}
