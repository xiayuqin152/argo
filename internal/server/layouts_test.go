package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// layoutEnv is a server with workspaces "w1" and "w2" and the path of w1's
// layout cache file.
func layoutEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json"), fmt.Sprintf(
		`{"version":3,"projects":[{"id":"p1","name":"p","path":%q,"roots":[{"path":%q,"name":"home","kind":"folder"}]}],"workspaces":[{"id":"w1","projectId":"p1","name":"p"},{"id":"w2","projectId":"p1","name":"q"}]}`, e.home, e.home))
	return e, filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "layouts", "w1.json")
}

type layoutList struct {
	Devices []struct {
		Device  string          `json:"device"`
		SavedAt int64           `json:"savedAt"`
		Layout  json.RawMessage `json:"layout"`
	} `json:"devices"`
}

func (e *env) layouts() layoutList {
	e.t.Helper()
	var l layoutList
	e.api(http.MethodGet, "/api/workspaces/w1/layouts", nil, &l)
	return l
}

func putLayout(e *env, device string, at int64, layout string) *http.Response {
	e.t.Helper()
	return putLayoutIn(e, "w1", device, at, layout)
}

func putLayoutIn(e *env, ws, device string, at int64, layout string) *http.Response {
	e.t.Helper()
	w := e.do(http.MethodPut, "/api/workspaces/"+ws+"/layouts/"+device, map[string]any{"savedAt": at, "layout": json.RawMessage(layout)}, bearer)
	return w.Result()
}

// Each device keeps its latest snapshot; a delayed older save of the same
// device never replaces a later one; the list is newest first.
func TestLayoutsKeepLatestPerDevice(t *testing.T) {
	e, _ := layoutEnv(t)
	for _, c := range []struct {
		device string
		at     int64
		layout string
		stored bool
	}{
		{"mac-a", 100, `{"n":1}`, true},
		{"mac-b", 200, `{"n":2}`, true},
		{"mac-a", 300, `{"n":3}`, true},
		{"mac-a", 250, `{"n":"late"}`, false}, // arrived after the 300 save
		{"mac-a", 300, `{"n":"same"}`, false},
	} {
		res := putLayout(e, c.device, c.at, c.layout)
		var out struct {
			Stored bool `json:"stored"`
		}
		json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode != http.StatusOK || out.Stored != c.stored {
			t.Fatalf("PUT %s@%d: %d stored=%v, want stored=%v", c.device, c.at, res.StatusCode, out.Stored, c.stored)
		}
	}
	got := e.layouts()
	if len(got.Devices) != 2 || got.Devices[0].Device != "mac-a" || got.Devices[0].SavedAt != 300 || string(got.Devices[0].Layout) != `{"n":3}` ||
		got.Devices[1].Device != "mac-b" || got.Devices[1].SavedAt != 200 {
		t.Fatalf("layouts = %+v", got)
	}
}

// The trust boundary: same auth as every route, and only well-formed device
// ids (no glob or path characters), times and object layouts are stored.
func TestLayoutsRejectInvalidRequests(t *testing.T) {
	e, path := layoutEnv(t)
	if w := e.do(http.MethodPut, "/api/workspaces/w1/layouts/mac-a", map[string]any{"savedAt": 1, "layout": map[string]any{}}); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/workspaces/w1/layouts", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("GET without token: %d", w.Code)
	}
	big := `{"x":"` + strings.Repeat("a", layoutMaxBytes) + `"}`
	for _, c := range []struct {
		name, ws, device string
		at               int64
		layout           string
		want             int
	}{
		{"glob star", "w1", "mac%2A", 1, `{}`, 400},
		{"glob question", "w1", "mac%3F", 1, `{}`, 400},
		{"glob bracket", "w1", "mac%5B1%5D", 1, `{}`, 400},
		{"dot dot", "w1", "%2E%2E", 1, `{}`, 400},
		{"zero time", "w1", "mac-a", 0, `{}`, 400},
		{"array layout", "w1", "mac-a", 1, `[1]`, 400},
		{"string layout", "w1", "mac-a", 1, `"x"`, 400},
		{"too big", "w1", "mac-a", 1, big, 400},
		{"unknown workspace", "nope", "mac-a", 1, `{}`, 404},
	} {
		w := e.do(http.MethodPut, "/api/workspaces/"+c.ws+"/layouts/"+c.device, map[string]any{"savedAt": c.at, "layout": json.RawMessage(c.layout)}, bearer)
		if w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a rejected request wrote %s (%v)", path, err)
	}
}

// A write that fails midway (the directory refuses the temp file) answers an
// error, leaves the stored snapshot byte for byte, leaves no temp file, and
// the next save after the directory recovers is stored.
func TestLayoutWriteFailureKeepsPreviousAndRetries(t *testing.T) {
	e, path := layoutEnv(t)
	if res := putLayout(e, "mac-a", 100, `{"n":1}`); res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	if res := putLayout(e, "mac-a", 200, `{"n":2}`); res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("write into a read-only directory: %s", res.Status)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("failed write changed the file:\n%s\nwas\n%s", after, before)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
	if res := putLayout(e, "mac-a", 200, `{"n":2}`); res.StatusCode != http.StatusOK {
		t.Fatalf("retry: %s", res.Status)
	}
	if got := e.layouts(); len(got.Devices) != 1 || got.Devices[0].SavedAt != 200 {
		t.Fatalf("after retry: %+v", got)
	}
}

// Bytes that are not a snapshot list are set aside (D68), the read shows
// none, and the next save starts a new file.
func TestLayoutsUnreadableFileIsSetAside(t *testing.T) {
	e, path := layoutEnv(t)
	write(t, path, `{"version":1,"devices":"oops"}`)
	if got := e.layouts(); len(got.Devices) != 0 {
		t.Fatalf("unreadable file listed: %+v", got)
	}
	matches, _ := filepath.Glob(path + ".invalid-*")
	if len(matches) != 1 {
		t.Fatalf("not set aside: %v", matches)
	}
	if res := putLayout(e, "mac-a", 1, `{}`); res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	if got := e.layouts(); len(got.Devices) != 1 {
		t.Fatalf("after save: %+v", got)
	}
}

// At most layoutMaxDevices are kept; the device that saves always stays and
// the least recent other goes.
func TestLayoutsDropLeastRecentDevice(t *testing.T) {
	e, _ := layoutEnv(t)
	for i := 0; i < layoutMaxDevices; i++ {
		putLayout(e, fmt.Sprintf("mac-%d", i), int64(1000+i), `{}`)
	}
	putLayout(e, "mac-new", 1, `{}`) // its clock is behind the others
	got := e.layouts()
	seen := map[string]bool{}
	for _, d := range got.Devices {
		seen[d.Device] = true
	}
	if len(got.Devices) != layoutMaxDevices || !seen["mac-new"] || seen["mac-0"] {
		t.Fatalf("devices = %v", seen)
	}
}

// names lists dir's entries.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// BG281-01: deleting a workspace removes its snapshots and what the cache
// framework left beside them (a set-aside copy, a temp file of a cut write);
// another workspace's file stays.
func TestDeletingWorkspaceRemovesItsLayouts(t *testing.T) {
	e, path := layoutEnv(t)
	putLayoutIn(e, "w1", "mac-a", 1, `{}`)
	putLayoutIn(e, "w2", "mac-a", 1, `{}`)
	dir := filepath.Dir(path)
	write(t, path+".invalid-20261106T000000Z-1", "x")
	write(t, filepath.Join(dir, ".w1.json.tmp-123"), "x")
	write(t, filepath.Join(dir, "w10.json"), "{}") // another id with w1 as a prefix
	e.api(http.MethodDelete, "/api/workspaces/w1", nil, nil)
	if got := strings.Join(names(t, dir), " "); got != "w10.json w2.json" {
		t.Fatalf("after deleting w1: %s", got)
	}
}

// A removal that fails does not fail the workspace deletion; the file stays
// and the start-up sweep removes it later. The sweep removes only files of
// workspaces that no longer exist, by literal name: glob-like names, files
// it does not name, and the target of a symlink are left alone.
func TestLayoutRemovalFailureIsSweptAtStart(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e, path := layoutEnv(t)
	putLayoutIn(e, "w1", "mac-a", 1, `{}`)
	putLayoutIn(e, "w2", "mac-a", 1, `{}`)
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	e.api(http.MethodDelete, "/api/workspaces/w1", nil, nil) // 200 although the file could not go
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file gone despite the refused removal: %v", err)
	}
	if err := e.s.SweepLayouts(); err == nil {
		t.Fatal("sweep in a read-only directory reported success")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(e.home, "keep.json")
	write(t, outside, "mine")
	if err := os.Symlink(outside, filepath.Join(dir, "gone.json")); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"*.json", "w[2].json", "?.json", "notes.txt"} {
		write(t, filepath.Join(dir, n), "x")
	}
	if err := e.s.SweepLayouts(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(t, dir), " "); got != "*.json ?.json notes.txt w2.json w[2].json" {
		t.Fatalf("after the sweep: %s", got)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "mine" {
		t.Fatalf("symlink target: %q %v", b, err)
	}
}

// A save that passed the workspace check while the workspace is being
// deleted cannot leave a file behind: the removal waits for the write.
func TestLayoutSaveDuringWorkspaceDeleteLeavesNothing(t *testing.T) {
	e, path := layoutEnv(t)
	done := make(chan struct{})
	layoutBeforeWrite = func() {
		layoutBeforeWrite = nil
		go func() { e.api(http.MethodDelete, "/api/workspaces/w1", nil, nil); close(done) }()
		for {
			if _, err := e.s.WS.Get("w1"); err != nil {
				return // deleted; its removal now waits for this save
			}
			time.Sleep(time.Millisecond)
		}
	}
	t.Cleanup(func() { layoutBeforeWrite = nil })
	putLayout(e, "mac-a", 1, `{}`)
	<-done
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("snapshot of the deleted workspace left: %v", err)
	}
}

// The cache is listed in Settings › 数据与隐私 with its own item.
func TestStorageListsLayouts(t *testing.T) {
	e, path := layoutEnv(t)
	putLayout(e, "mac-a", 1, `{"n":1}`)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	got := e.storage(t)["layouts"]
	if got.Path != filepath.Dir(path) || got.Files != 1 || got.Bytes != info.Size() || got.Keep.Newest != layoutMaxDevices || got.Keep.Per != "workspace" {
		t.Fatalf("layouts item: %+v", got)
	}
}

// When the workspace list cannot be read, the sweep cannot tell which
// workspaces are gone and removes nothing.
func TestLayoutSweepKeepsFilesWhenWorkspacesUnreadable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	e, path := layoutEnv(t)
	putLayout(e, "mac-a", 1, `{}`)
	list := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json")
	if err := os.Chmod(list, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(list, 0600) })
	if err := e.s.SweepLayouts(); err == nil {
		t.Fatal("sweep without a workspace list reported success")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("snapshot removed without a workspace list: %v", err)
	}
}
