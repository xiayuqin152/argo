package restore

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

type endedFixture struct {
	s    *Service
	ws   workspace.Workspace
	root string
	cli  string
	now  time.Time
}

func newEndedFixture(t *testing.T) *endedFixture {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "loom-ended-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	root := filepath.Join(base, "proj")
	os.MkdirAll(root, 0700)
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	pty := ptydtest.Start(t, filepath.Join(base, "pty.sock"))
	s.o.PTY = func() *ptyd.Client { return pty }
	cli := filepath.Join(base, "fakecc")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return &endedFixture{s: s, ws: ws, root: root, cli: cli, now: time.Now().UTC()}
}

// run records one ended launch: engine, native session, end reason and how
// long ago it ended. created orders the runs (newest first in store.List).
func (f *endedFixture) run(t *testing.T, id, ws, engine, sid, reason string, ago time.Duration, created int) {
	t.Helper()
	m := model.Manifest{Version: 1, ID: id, WorkspaceID: ws, CWD: f.root, LaunchID: "L-" + id, RootSessionID: sid,
		Created: f.now.Add(time.Duration(created) * time.Minute), Profile: model.Profile{Name: "Fake", Command: "fakecc", Path: f.cli, Engine: engine}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	ended := f.now.Add(-ago)
	code := 129
	if err := store.Write(id, "runtime.json", model.Runtime{LaunchID: m.LaunchID, PID: 1, Started: ended.Add(-time.Hour), Exited: &ended, ExitCode: &code, EndReason: reason}); err != nil {
		t.Fatal(err)
	}
	if engine == "claude" && sid != "" {
		// A transcript with content: the session can be resumed.
		path := filepath.Join(os.Getenv("HOME"), ".claude", "projects", "x", sid+".jsonl")
		os.MkdirAll(filepath.Dir(path), 0700)
		os.WriteFile(path, []byte("{}\n"), 0600)
		store.Write(id, "binding.json", map[string]string{"session_id": sid, "transcript": path})
	}
}

func runsOf(list []EndedRun) []string {
	var out []string
	for _, x := range list {
		out = append(out, x.Run+":"+x.Reason)
	}
	sort.Strings(out)
	return out
}

// Only Agents ended by a ptyd restart or killed by the system (oom,
// signal:9; FT47-04) are offered, only the newest run of a native session,
// within the window, in this workspace, not live.
func TestEndedRunsOffersOnlyRestartEndedNewestRuns(t *testing.T) {
	// endedRuns reads records directly. No terminal daemon is involved.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	f := endedFixture{ws: workspace.Workspace{ID: "ended-workspace"}, root: t.TempDir(), now: time.Now().UTC()}
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 10)
	f.run(t, "b-older", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, 2*time.Hour, 1)
	f.run(t, "c-newer", f.ws.ID, "claude", "sid-b", model.EndExit, time.Hour, 2) // b's session continued here
	f.run(t, "d-stale", f.ws.ID, "claude", "sid-d", model.EndPTYDRestart, EndedWindow+time.Hour, 3)
	f.run(t, "e-closed", f.ws.ID, "claude", "sid-e", model.EndUserClose, time.Hour, 4)
	f.run(t, "e-restarted", f.ws.ID, "claude", "sid-r", model.EndUserRestart, time.Hour, 15) // FT13-02: 「重启」 reopens it itself
	f.run(t, "f-other", "other-ws", "claude", "sid-f", model.EndPTYDRestart, time.Hour, 5)
	f.run(t, "g-unrecorded", f.ws.ID, "claude", "sid-g", "", time.Hour, 6)
	f.run(t, "h-codex", f.ws.ID, "codex", "sid-h", model.EndPTYDRestart, time.Hour, 7)
	alias := filepath.Join(t.TempDir(), "codex home alias")
	if err := os.Symlink(codexHome, alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ id, home string }{{"h-alias", alias}, {"h-other-home", t.TempDir()}} {
		f.run(t, tc.id, f.ws.ID, "codex", "sid-h", model.EndPTYDRestart, 2*time.Hour, 6)
		m, err := store.Manifest(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		m.NativeHome = tc.home
		if err := store.Write(m.ID, "manifest.json", m); err != nil {
			t.Fatal(err)
		}
	}
	f.run(t, "i-live", f.ws.ID, "claude", "sid-i", model.EndPTYDRestart, time.Hour, 8)
	f.run(t, "j-plain", f.ws.ID, "other", "", model.EndPTYDRestart, time.Hour, 9)
	f.run(t, "l-oom", f.ws.ID, "codex", "sid-o", model.EndOOM, time.Hour, 14)
	f.run(t, "m-kill", f.ws.ID, "claude", "sid-p", model.EndSignal(9), time.Hour, 12)
	f.run(t, "n-abort", f.ws.ID, "claude", "sid-q", model.EndSignal(6), time.Hour, 13)
	f.run(t, "k-broken", f.ws.ID, "claude", "sid-k", model.EndPTYDRestart, time.Hour, 11)
	dir, _ := store.Dir("k-broken") // D68: an unreadable record hides only itself
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"id":"k-bro`), 0600); err != nil {
		t.Fatal(err)
	}
	list, err := endedRuns(f.ws.ID, map[string]bool{"i-live": true}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a-restart:ptyd_restart", "h-codex:ptyd_restart", "h-other-home:ptyd_restart", "l-oom:oom", "m-kill:signal:9"}
	if got := runsOf(list); !reflect.DeepEqual(got, want) {
		t.Fatalf("offered %v, want %v", got, want)
	}
	for _, x := range list {
		if x.Run == "a-restart" && (x.Session != "sid-a" || x.Ended.IsZero()) {
			t.Fatalf("entry %+v", x)
		}
	}
}

// 「全部续接」 reopens each offered Agent in its own run on its own session,
// in the context the restore list knew, and takes it off that list.
func TestReopenEndedRelaunchesInPlaceAndClearsTheRestoreList(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "b-codex", f.ws.ID, "codex", "sid-b", model.EndPTYDRestart, time.Hour, 1)
	f.run(t, "c-closed", f.ws.ID, "claude", "sid-c", model.EndUserClose, time.Hour, 3)
	// The restore list still has a's terminal (with its context) and an
	// unrelated shell that must stay.
	metaA, _ := json.Marshal(agentMeta{Run: "a-restart", Engine: "claude"})
	if err := ptyd.UpdateRestorable(f.s.o.Paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{
			{ID: "old-a", WS: f.ws.ID, Context: "task:t1", CWD: f.root, Agent: metaA, Created: f.now},
			{ID: "old-shell", WS: f.ws.ID, CWD: f.root, Created: f.now},
		}
	}); err != nil {
		t.Fatal(err)
	}
	type launch struct{ run, launch, session, context string }
	var launched []launch
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched = append(launched, launch{m.ID, m.LaunchID, m.RootSessionID, context})
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	body, _ := json.Marshal(map[string]any{"ws": f.ws.ID})
	w := httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var res result
	json.Unmarshal(w.Body.Bytes(), &res)
	if len(res.Restored) != 2 || len(res.Failed) != 0 {
		t.Fatalf("result %s", w.Body)
	}
	sort.Slice(launched, func(i, j int) bool { return launched[i].run < launched[j].run })
	if len(launched) != 2 || launched[0].run != "a-restart" || launched[0].session != "sid-a" || launched[0].context != "task:t1" ||
		launched[1].run != "b-codex" || launched[1].session != "sid-b" || launched[1].context != "root:"+f.root {
		t.Fatalf("launches %+v", launched)
	}
	for _, l := range launched {
		if l.launch == "L-"+l.run {
			t.Fatalf("%s relaunched with its old launch id", l.run)
		}
	}
	pending, _ := ptyd.Restorable(f.s.o.Paths)
	if len(pending) != 1 || pending[0].ID != "old-shell" {
		t.Fatalf("restore list after: %+v", pending)
	}
	// A run that is not offered is refused rather than silently ignored.
	body, _ = json.Marshal(map[string]any{"ws": f.ws.ID, "runs": []string{"c-closed"}})
	w = httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(body)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("user-closed run: status %d %s", w.Code, w.Body)
	}
}

// Continuing chosen runs reopens only those: the runs offered after the last
// chosen one stay offered.
func TestReopenEndedOnlyTheListedRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2) // listed first
	f.run(t, "b-restart", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, time.Hour, 1)
	var launched []string
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched = append(launched, m.ID)
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	body, _ := json.Marshal(map[string]any{"ws": f.ws.ID, "runs": []string{"a-restart"}})
	w := httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(body)))
	if w.Code != http.StatusOK || !reflect.DeepEqual(launched, []string{"a-restart"}) {
		t.Fatalf("status %d %s, launched %v", w.Code, w.Body, launched)
	}
}

func TestListEndedShape(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 1)
	w := httptest.NewRecorder()
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
	var v struct {
		Count  int `json:"count"`
		Agents []struct {
			Run, Reason, Engine, Session string
		} `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if v.Count != 1 || v.Agents[0].Run != "a-restart" || v.Agents[0].Reason != "ptyd_restart" || v.Agents[0].Engine != "claude" || v.Agents[0].Session != "sid-a" {
		t.Fatalf("view %s", w.Body)
	}
	w = httptest.NewRecorder()
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing ws: %d", w.Code)
	}
}

// FT166-02: the main page's bar offers the ended Agents too, with 「忽略」.
// Ignoring is the restore bar's dismissal (D69): only the chosen runs, never
// launched, and never offered again.
func TestDismissEndedHidesOnlyTheChosenRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "b-restart", f.ws.ID, "codex", "sid-b", model.EndPTYDRestart, time.Hour, 1)
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		t.Fatalf("dismiss launched %s", m.ID)
		return ptyd.Info{}, nil
	}
	post := func(body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(b)))
		return w
	}
	offered := func() []string {
		list, err := endedRuns(f.ws.ID, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return runsOf(list)
	}
	if w := post(map[string]any{"ws": f.ws.ID, "runs": []string{"a-restart"}, "dismiss": true}); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"dismissed":1`)) {
		t.Fatalf("dismiss a: %d %s", w.Code, w.Body)
	}
	if got := offered(); !reflect.DeepEqual(got, []string{"b-restart:ptyd_restart"}) {
		t.Fatalf("after dismissing a: %v", got)
	}
	// BG231-01: 「忽略」 names the runs the bar showed; without them nothing
	// is dismissed, and an Agent that ended after the bar was drawn stays.
	for _, runs := range [][]string{nil, {}} {
		if w := post(map[string]any{"ws": f.ws.ID, "runs": runs, "dismiss": true}); w.Code != http.StatusBadRequest {
			t.Fatalf("dismiss without runs %v: %d %s", runs, w.Code, w.Body)
		}
	}
	f.run(t, "c-later", f.ws.ID, "claude", "sid-c", model.EndPTYDRestart, time.Minute, 3)
	if w := post(map[string]any{"ws": f.ws.ID, "runs": []string{"b-restart"}, "dismiss": true}); w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"dismissed":1`)) {
		t.Fatalf("dismiss the shown one: %d %s", w.Code, w.Body)
	}
	if got := offered(); !reflect.DeepEqual(got, []string{"c-later:ptyd_restart"}) {
		t.Fatalf("after dismissing the shown one: %v", got)
	}
}

// BG263-02: a run the bar showed may have left the offer before the click
// (continued in another window, or past EndedWindow). The others are still
// dismissed; the missing ones come back as gone instead of failing the click.
func TestDismissEndedSkipsRunsGoneSinceTheBar(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "b-expired", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, EndedWindow+time.Minute, 1)
	f.run(t, "c-restart", f.ws.ID, "claude", "sid-c", model.EndPTYDRestart, time.Hour, 0)
	b, _ := json.Marshal(map[string]any{"ws": f.ws.ID, "runs": []string{"a-restart", "b-expired", "resumed-elsewhere"}, "dismiss": true})
	w := httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(b)))
	if w.Code != http.StatusOK || w.Body.String() != `{"dismissed":1,"gone":["b-expired","resumed-elsewhere"]}`+"\n" {
		t.Fatalf("dismiss: %d %q", w.Code, w.Body)
	}
	list, err := endedRuns(f.ws.ID, nil, time.Now())
	if err != nil || !reflect.DeepEqual(runsOf(list), []string{"c-restart:ptyd_restart"}) {
		t.Fatalf("after dismiss: %v %v", runsOf(list), err)
	}
}

// FT149-03: 「全部续接」 now confirms first and sends the runs the user kept
// checked. One that left the offer between the confirm and the click (resumed
// elsewhere, past the window) is reported as gone; the rest still resume.
func TestReopenEndedSkipsRunsGoneSinceTheConfirm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-restart", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "b-expired", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, EndedWindow+time.Minute, 1)
	var launched []string
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched = append(launched, m.ID)
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	body, _ := json.Marshal(map[string]any{"ws": f.ws.ID, "runs": []string{"a-restart", "b-expired", "resumed-elsewhere"}})
	w := httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(body)))
	var res struct {
		Gone []string `json:"gone"`
	}
	json.Unmarshal(w.Body.Bytes(), &res)
	if w.Code != http.StatusOK || !reflect.DeepEqual(launched, []string{"a-restart"}) || !reflect.DeepEqual(res.Gone, []string{"b-expired", "resumed-elsewhere"}) {
		t.Fatalf("status %d %s, launched %v", w.Code, w.Body, launched)
	}
}

// FT149-03: each offered Agent carries what resuming it re-reads: its last
// context and the latest resume's re-cache record, from loomd's own snapshot
// of the run. A run whose first read has not finished is listed without them.
func TestListEndedCarriesResumeCost(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-read", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "b-reading", f.ws.ID, "codex", "sid-b", model.EndPTYDRestart, time.Hour, 1)
	usd, expired := 1.8, true
	var asked []string
	f.s.o.Usage = func(run string, by time.Time) (model.Usage, bool) {
		if time.Until(by) <= 0 || time.Until(by) > time.Second {
			t.Errorf("Usage(%s) deadline %v from now", run, time.Until(by))
		}
		asked = append(asked, run)
		switch run {
		case "a-read":
			return model.Usage{Context: 480_000, Recache: &model.Recache{At: f.now, Tokens: 470_000, Expired: &expired, USD: &usd}}, true
		case "b-reading":
			return model.Usage{}, false
		}
		t.Errorf("Usage asked for %q, not an offered run", run)
		return model.Usage{}, false
	}
	w := httptest.NewRecorder()
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
	var v struct {
		Agents []map[string]any `json:"agents"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || len(v.Agents) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got := map[string]string{}
	for _, a := range v.Agents {
		b, _ := json.Marshal(map[string]any{"context": a["context"], "recache": a["recache"]})
		got[a["run"].(string)] = string(b)
	}
	at, _ := json.Marshal(f.now)
	want := map[string]string{
		"a-read":    `{"context":480000,"recache":{"at":` + string(at) + `,"expired":true,"tokens":470000,"usd":1.8}}`,
		"b-reading": `{"context":null,"recache":null}`,
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(asked, []string{"a-read", "b-reading"}) {
		t.Fatalf("agents %v, asked %v", got, asked)
	}
}

// Merge of FT149-03 with BG491-01: the confirm sends only the checked runs, so
// a pick whose record became unreadable can be the only one. It is reported
// failed (and stays offered), not refused as 「不在可续接列表里」.
func TestReopenEndedOnlyPickUnreadableIsFailedNotGone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-ok", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 1)
	f.run(t, "b-broken", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, time.Hour, 2)
	var launched []string
	f.s.o.Launch = func(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched = append(launched, m.ID)
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	w := httptest.NewRecorder() // the list the user confirms, which caches b's manifest
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
	dir, _ := store.Dir("b-broken")
	path := filepath.Join(dir, "manifest.json")
	info, _ := os.Stat(path) // corrupt with the same size and mtime: the listing still serves its cache
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), int(info.Size())), 0600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(path, info.ModTime(), info.ModTime())
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID, "runs": []string{"b-broken"}})
	if len(launched) != 0 || len(res.Gone) != 0 || len(res.Failed) != 1 || res.Failed[0].From != "run:b-broken" || !strings.HasPrefix(res.Failed[0].Error, "读不到这个 Agent 的记录：") {
		t.Fatalf("launched %v, result %+v", launched, res)
	}
}

func TestEndedTerminalsSingleAndAmbiguous(t *testing.T) {
	meta := func(run, launch string) json.RawMessage {
		b, _ := json.Marshal(agentMeta{Run: run, Launch: launch, Engine: "claude"})
		return b
	}
	pending := []ptyd.ManifestEntry{
		{ID: "t-uniq", WS: "w1", Agent: meta("r-uniq", "L1")},
		{ID: "t-dup", WS: "w1", Agent: meta("r-dup", "L1")},
		{ID: "t-two-a", WS: "w1", Agent: meta("r-two", "L1")},
		{ID: "t-two-b", WS: "w1", Agent: meta("r-two", "L1")},
		// 3-entry conflict [t1, t2, t1]: must stay permanently ambiguous "".
		{ID: "t-three-1", WS: "w1", Agent: meta("r-three", "L1")},
		{ID: "t-three-2", WS: "w1", Agent: meta("r-three", "L1")},
		{ID: "t-three-1", WS: "w1", Agent: meta("r-three", "L1")},
		// Ignored: wrong workspace, empty id, empty launch.
		{ID: "t-other-ws", WS: "w2", Agent: meta("r-uniq", "L1")},
		{ID: "", WS: "w1", Agent: meta("r-uniq", "L1")},
		{ID: "t-nolaunch", WS: "w1", Agent: meta("r-nolaunch", "")},
	}
	current := []ptyd.Info{
		// Same ID in exited current does not make r-dup ambiguous.
		{ID: "t-dup", WS: "w1", Alive: false, Agent: meta("r-dup", "L1")},
		// Alive terminal is ignored (neither populates nor conflicts).
		{ID: "t-live-conflict", WS: "w1", Alive: true, Agent: meta("r-uniq", "L1")},
		{ID: "t-live-only", WS: "w1", Alive: true, Agent: meta("r-live", "L1")},
		// Exited-only match.
		{ID: "t-exited", WS: "w1", Alive: false, Agent: meta("r-exited", "L1")},
	}
	got := endedTerminals("w1", pending, current)
	checks := map[runLaunchKey]string{
		{run: "r-uniq", launch: "L1"}:     "t-uniq",
		{run: "r-dup", launch: "L1"}:      "t-dup",
		{run: "r-two", launch: "L1"}:      "",
		{run: "r-three", launch: "L1"}:    "",
		{run: "r-nolaunch", launch: ""}:   "",
		{run: "r-live", launch: "L1"}:     "",
		{run: "r-exited", launch: "L1"}:   "t-exited",
	}
	for k, want := range checks {
		if got[k] != want {
			t.Errorf("endedTerminals[%+v] = %q, want %q", k, got[k], want)
		}
	}
}

func TestEndedRunsSkipsEndNoteForStaleAndNonOfferedRuns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "a-fresh", f.ws.ID, "claude", "sid-a", model.EndPTYDRestart, time.Hour, 5)
	f.run(t, "b-stale", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, EndedWindow+time.Hour, 4)
	f.run(t, "c-closed", f.ws.ID, "claude", "sid-c", model.EndUserClose, time.Hour, 3)
	// Older run of sid-live must stay suppressed by a newer live run of the same session.
	f.run(t, "d-older", f.ws.ID, "claude", "sid-live", model.EndPTYDRestart, 2*time.Hour, 1)
	f.run(t, "d-live", f.ws.ID, "claude", "sid-live", model.EndPTYDRestart, time.Hour, 2)

	// Write corrupt end_note.json for stale and non-offered runs: if endedRuns
	// reads them, store.ReadEndNote returns a JSON error.
	for _, id := range []string{"b-stale", "c-closed"} {
		dir, err := store.Dir(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "end_note.json"), []byte("{corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	list, err := endedRuns(f.ws.ID, map[string]bool{"d-live": true}, f.now)
	if err != nil {
		t.Fatalf("endedRuns returned error (likely read skipped end_note): %v", err)
	}
	if got := runsOf(list); !reflect.DeepEqual(got, []string{"a-fresh:ptyd_restart"}) {
		t.Fatalf("offered = %v, want [a-fresh:ptyd_restart]", got)
	}

	// Early return when nothing qualifies must still return a non-nil slice.
	empty, err := endedRuns("empty-ws", nil, f.now)
	if err != nil {
		t.Fatalf("empty endedRuns: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty endedRuns = %#v, want non-nil empty slice", empty)
	}
}

func TestListEndedAndReopenEndedSkipRestoreLockWhenEmpty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	lockPath := filepath.Join(t.TempDir(), "ptyd-v1-restore.lock")
	f.s.o.Paths = ptyd.RestorePaths{
		Manifest: filepath.Join(filepath.Dir(lockPath), "ptyd-v1-terminals.json"),
		Restore:  filepath.Join(filepath.Dir(lockPath), "ptyd-v1-restore.json"),
		Lock:     lockPath,
	}

	w := httptest.NewRecorder()
	f.s.listEnded(w, httptest.NewRequest(http.MethodGet, "/api/restore/ended?ws="+f.ws.ID, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("listEnded: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"agents":[]`) {
		t.Fatalf("expected non-null empty agents array, got %s", w.Body)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("listEnded touched restore lock when list was empty: %v", err)
	}

	body, _ := json.Marshal(map[string]any{"ws": f.ws.ID})
	w = httptest.NewRecorder()
	f.s.reopenEnded(w, httptest.NewRequest(http.MethodPost, "/api/restore/ended", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("reopenEnded: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("reopenEnded touched restore lock when list was empty: %v", err)
	}
}

func TestReopenEndedExplicitBrokenPickWithoutPriorListIsFailedNotGone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "b-broken", f.ws.ID, "claude", "sid-b", model.EndPTYDRestart, time.Hour, 1)
	dir, _ := store.Dir("b-broken")
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	res := postEnded(t, f, map[string]any{"ws": f.ws.ID, "runs": []string{"b-broken"}})
	if len(res.Gone) != 0 || len(res.Failed) != 1 || res.Failed[0].From != "run:b-broken" || !strings.HasPrefix(res.Failed[0].Error, "读不到这个 Agent 的记录：") {
		t.Fatalf("explicit broken pick without prior listEnded: %+v", res)
	}
}

func TestOfferedBrokenRunPrunedWhenSupersededLiveDismissedOrExpired(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := newEndedFixture(t)
	f.run(t, "r-sup", f.ws.ID, "claude", "sid-sup", model.EndPTYDRestart, time.Hour, 1)
	f.run(t, "r-live", f.ws.ID, "claude", "sid-live", model.EndPTYDRestart, time.Hour, 2)
	f.run(t, "r-dismiss", f.ws.ID, "claude", "sid-dismiss", model.EndPTYDRestart, time.Hour, 3)
	f.run(t, "r-old", f.ws.ID, "claude", "sid-old", model.EndPTYDRestart, EndedWindow-time.Minute, 4)

	// Initial offer records all four runs.
	list, err := endedRuns(f.ws.ID, nil, f.now)
	if err != nil || len(list) != 4 {
		t.Fatalf("initial offered: %v, %+v", err, list)
	}

	// Corrupt all four manifests with different size/mtime.
	for _, id := range []string{"r-sup", "r-live", "r-dismiss", "r-old"} {
		dir, _ := store.Dir(id)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{bad"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// All four stay offered while valid.
	list, err = endedRuns(f.ws.ID, nil, f.now)
	if err != nil || len(list) != 4 {
		t.Fatalf("broken runs should remain offered: %v, %+v", err, list)
	}

	// Supersede r-sup with a newer readable run of the same session.
	f.run(t, "r-sup-new", f.ws.ID, "claude", "sid-sup", model.EndExit, 10*time.Minute, 10)
	// Dismiss r-dismiss via end_note.json.
	if err := store.UpdateEndNote("r-dismiss", "L-r-dismiss", func(n *model.EndNote) { n.Dismissed = true }); err != nil {
		t.Fatal(err)
	}

	// Query with r-live running and now past r-old's EndedWindow.
	list, err = endedRuns(f.ws.ID, map[string]bool{"r-live": true}, f.now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("endedRuns after pruning conditions: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected all pruned, got %+v", list)
	}
}

