package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/paths"
)

// restartHub opens a new Hub over the state directory a previous Hub wrote,
// as a daemon restart does.
func restartHub(t *testing.T, dir string) *Hub {
	t.Helper()
	h, err := New(Options{
		Layout: Layout{State: dir},
		Workspace: func(ws string) error {
			if ws == "w1" || ws == "w2" {
				return nil
			}
			return context.Canceled
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func downloadsFor(t *testing.T, h *Hub, c Caller, tab string) map[string]any {
	t.Helper()
	v, err := h.Do(context.Background(), c, Params{Op: "downloads", Tab: tab, Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func oneDownload(t *testing.T, list map[string]any) map[string]any {
	t.Helper()
	items, _ := list["downloads"].([]any)
	if len(items) != 1 {
		t.Fatalf("downloads: %+v", list)
	}
	return items[0].(map[string]any)
}

// A completed download keeps its seq, name, state, path, size, tab and run
// across a restart, and the CLI formats it exactly like a live one.
func TestCompletedDownloadSurvivesRestart(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	status, out := e.postDownload(t, f.epoch, tab.ID, "d1", "report.csv", "a,b\n1,2\n", nil)
	if status != 200 {
		t.Fatalf("download %d %+v", status, out)
	}
	want := filepath.Join(dir, tab.ID, "report.csv")
	e.h.Close()

	h := restartHub(t, e.dir)
	d := oneDownload(t, downloadsFor(t, h, mustCaller("w1", "r1"), ""))
	if d["state"] != "completed" || d["name"] != "report.csv" || d["path"] != want ||
		d["size"] != 8.0 || d["seq"] != 1.0 || d["tab"] != tab.ID || d["run"] != "r1" {
		t.Fatalf("restarted record %+v", d)
	}
	text := Format("downloads", downloadsFor(t, h, mustCaller("w1", "r1"), ""))
	if !strings.Contains(text, "#1 "+tab.ID+" 已完成 report.csv 8 B "+want) {
		t.Fatalf("CLI text %q", text)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != "a,b\n1,2\n" {
		t.Fatalf("file changed: %q %v", b, err)
	}
}

// A record that was still downloading when the process stopped (it has no
// host, so no grant ending runs) ends as failed with the restart reason, and
// a second restart leaves it failed instead of rewriting the reason.
func TestUnfinishedDownloadFailsOnRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg"))
	stateDir := filepath.Join(dir, "state")
	h := restartHub(t, stateDir)
	h.mu.Lock()
	d := h.noteDownloadLocked("w1", "t1", "e_x/d1", "r1", "late.csv")
	d.Received, d.Total = 3, 9
	h.mu.Unlock()
	h.Close()

	h2 := restartHub(t, stateDir)
	got := oneDownload(t, e2eDownloadsMap(t, h2))
	if got["state"] != "failed" || got["error"] != downloadRestartReason || got["name"] != "late.csv" || got["run"] != "r1" {
		t.Fatalf("unfinished after restart %+v", got)
	}
	if _, ok := got["receivedBytes"]; ok {
		t.Fatalf("progress of a dead download survived: %+v", got)
	}
	h2.Close()

	h3 := restartHub(t, stateDir)
	got = oneDownload(t, e2eDownloadsMap(t, h3))
	if got["state"] != "failed" || got["error"] != downloadRestartReason || got["seq"] != 1.0 {
		t.Fatalf("second restart %+v", got)
	}
}

// Startup reconciliation drops completed records whose file the 7-day sweep
// already removed (or would remove on the next read), keeps records whose
// files are still there, and never deletes a file itself.
func TestRestartDropsRecordsWhoseFilesAreGoneOrExpired(t *testing.T) {
	e, f, tab, dir := downloadEnv(t)
	for i, name := range []string{"gone.csv", "kept.csv", "old.csv"} {
		status, out := e.postDownload(t, f.epoch, tab.ID, fmt.Sprintf("d%d", i+1), name, "x", nil)
		if status != 200 {
			t.Fatalf("%s: %d %+v", name, status, out)
		}
	}
	gone := filepath.Join(dir, tab.ID, "gone.csv")
	old := filepath.Join(dir, tab.ID, "old.csv")
	kept := filepath.Join(dir, tab.ID, "kept.csv")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-DownloadKeep - time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	e.h.Close()

	h := restartHub(t, e.dir)
	// Reconciliation itself never deletes a file; only the existing sweep on
	// the next list read may remove the expired one.
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("reconciliation deleted a file: %v", err)
	}
	list := downloadsFor(t, h, mustCaller("w1", "r1"), "")
	d := oneDownload(t, list)
	if d["name"] != "kept.csv" || d["path"] != kept || list["last"] != 3.0 {
		t.Fatalf("reconciled list %+v", list)
	}
}

// The persisted file keeps at most 200 records per workspace (the newest) and
// keeps the sequence so a later --since still means the same thing.
func TestDownloadRecordsTruncateOnLoad(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg"))
	var records []map[string]any
	for i := 1; i <= 205; i++ {
		records = append(records, map[string]any{
			"seq": i, "tab": "t1", "name": fmt.Sprintf("f%d.csv", i), "state": "failed",
			"error": "原因", "at": time.Now().UTC().Format(time.RFC3339Nano),
		})
	}
	doc, err := json.Marshal(map[string]any{"version": 1, "workspaces": map[string]any{"w1": map[string]any{"seq": 205, "records": records}}})
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")
	if err := paths.PrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "downloads.json"), doc, 0600); err != nil {
		t.Fatal(err)
	}

	h := restartHub(t, stateDir)
	v, err := h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "downloads", Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	var list struct {
		Downloads []Download `json:"downloads"`
		Last      int64      `json:"last"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Downloads) != maxDownloadRecords || list.Downloads[0].Seq != 6 || list.Downloads[len(list.Downloads)-1].Seq != 205 || list.Last != 205 {
		t.Fatalf("%d records, first %d, last %d/%d", len(list.Downloads), list.Downloads[0].Seq, list.Downloads[len(list.Downloads)-1].Seq, list.Last)
	}
}

// One malformed record is quarantined next to downloads.json and skipped;
// the records around it still load.
func TestBrokenDownloadRecordIsIsolated(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg"))
	stateDir := filepath.Join(dir, "state")
	if err := paths.PrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	doc := fmt.Sprintf(`{"version":1,"workspaces":{"w1":{"seq":3,"records":[
		{"seq":1,"tab":"t1","name":"good.csv","state":"failed","error":"原因","at":%q},
		{"seq":2,"tab":"t1","name":"bad.csv","state":"weird","at":%q},
		{"seq":3,"tab":"t1","name":"good2.csv","state":"failed","error":"原因","at":%q},
		{"seq":3,"tab":"t1","name":"dupe.csv","state":"failed","error":"原因","at":%q}
	]}}}`, at, at, at, at)
	if err := os.WriteFile(filepath.Join(stateDir, "downloads.json"), []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}

	h := restartHub(t, stateDir)
	list := e2eDownloads(t, h)
	if len(list) != 2 || list[0].Name != "good.csv" || list[1].Name != "good2.csv" {
		t.Fatalf("kept %+v", list)
	}
	items, err := filepath.Glob(filepath.Join(stateDir, "downloads.json.invalid-items-*"))
	if err != nil || len(items) != 1 {
		t.Fatalf("quarantined items %v %v", items, err)
	}
}

// A completely unreadable downloads.json is set aside; the browser still
// starts with an empty list instead of failing.
func TestBrokenDownloadFileStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "xdg"))
	stateDir := filepath.Join(dir, "state")
	if err := paths.PrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "downloads.json"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	h := restartHub(t, stateDir)
	if list := e2eDownloads(t, h); len(list) != 0 {
		t.Fatalf("records from a broken file: %+v", list)
	}
	if items, _ := filepath.Glob(filepath.Join(stateDir, "downloads.json.invalid-*")); len(items) != 1 {
		t.Fatalf("broken file not quarantined: %v", items)
	}
}

// The tab ownership rule and workspace scope are the same for records loaded
// from disk as for live ones.
func TestRestartedDownloadRecordsKeepOwnershipAndScope(t *testing.T) {
	e, f, tab, _ := downloadEnv(t)
	if status, out := e.postDownload(t, f.epoch, tab.ID, "d1", "report.csv", "x", nil); status != 200 {
		t.Fatalf("download %d %+v", status, out)
	}
	e.h.Close()
	h := restartHub(t, e.dir)

	// Another run cannot filter by this run's tab, exactly as before.
	_, err := h.Do(context.Background(), mustCaller("w1", "r2"), Params{Op: "downloads", Tab: tab.ID, Args: json.RawMessage(`{}`)})
	var fault *Fault
	if !asFault(err, &fault) || fault.Status != 403 {
		t.Fatalf("foreign tab: %v", err)
	}
	// Its owner and the user still can.
	if d := oneDownload(t, downloadsFor(t, h, mustCaller("w1", "r1"), tab.ID)); d["name"] != "report.csv" {
		t.Fatalf("owner tab %+v", d)
	}
	if d := oneDownload(t, downloadsFor(t, h, Caller{WS: "w1", User: true}, "")); d["name"] != "report.csv" {
		t.Fatalf("user %+v", d)
	}
	// Another workspace is a different list.
	if items, _ := downloadsFor(t, h, mustCaller("w2", "r9"), "")["downloads"].([]any); len(items) != 0 {
		t.Fatalf("w2 saw w1 records: %+v", items)
	}
}

// The page's first frame after (re)subscribe carries the restarted records,
// with the same state name and id shape the live download events use.
func TestSubscribeSnapshotCarriesRestartedDownloads(t *testing.T) {
	e, f, tab, _ := downloadEnv(t)
	if status, out := e.postDownload(t, f.epoch, tab.ID, "d1", "report.csv", "x", nil); status != 200 {
		t.Fatalf("download %d %+v", status, out)
	}
	e.h.Close()
	h := restartHub(t, e.dir)
	// A live record on the new process keeps the Mac id as the page row key,
	// so its later download events update the same row.
	h.mu.Lock()
	h.noteDownloadLocked("w1", tab.ID, "e_new/d9", "r2", "live.csv")
	h.mu.Unlock()

	sink := &frameSink{}
	sub, err := h.Open(events.Request{WS: "w1"}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if len(sink.frames) != 1 {
		t.Fatalf("subscribe frames: %d", len(sink.frames))
	}
	var frame struct {
		Type      string           `json:"type"`
		WS        string           `json:"ws"`
		Downloads []map[string]any `json:"downloads"`
	}
	if err := json.Unmarshal(sink.frames[0], &frame); err != nil {
		t.Fatal(err)
	}
	if frame.Type != "tabs" || frame.WS != "w1" || len(frame.Downloads) != 2 {
		t.Fatalf("frame %+v", frame)
	}
	byName := map[string]map[string]any{}
	for _, d := range frame.Downloads {
		byName[d["name"].(string)] = d
	}
	if d := byName["report.csv"]; d == nil || d["id"] != "seq:1" || d["state"] != "completed" || d["agent"] != true {
		t.Fatalf("restarted row %+v", byName)
	}
	if d := byName["live.csv"]; d == nil || d["id"] != "d9" || d["state"] != "inProgress" {
		t.Fatalf("live row %+v", byName)
	}
}

// e2eDownloadsMap lists ws "w1" through the Agent-facing command.
func e2eDownloadsMap(t *testing.T, h *Hub) map[string]any {
	t.Helper()
	v, err := h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "downloads", Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// e2eDownloads lists ws "w1" through the Agent-facing command.
func e2eDownloads(t *testing.T, h *Hub) []Download {
	t.Helper()
	v, err := h.Do(context.Background(), mustCaller("w1", "r1"), Params{Op: "downloads", Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	var list struct {
		Downloads []Download `json:"downloads"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	return list.Downloads
}

func asFault(err error, out **Fault) bool { return errors.As(err, out) }

type frameSink struct{ frames [][]byte }

func (s *frameSink) Send(b []byte) bool {
	s.frames = append(s.frames, append([]byte(nil), b...))
	return true
}
func (s *frameSink) End(string, string) {}
