package restore

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"loom/internal/workspace/workspacetest"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
	"loom/internal/workspace"
)

// The restore launches through the same path as create/resume/fork: the
// manifest it hands over resumes the native session, args come from LaunchArgs.
func TestResumeLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	claude := model.Manifest{ID: "r1", Profile: model.Profile{Engine: "claude", Command: "claude"}, RootSessionID: "sid-1", Resume: true, ForkSourceID: "src"}
	claude.Leader, claude.LeadPrompt = true, &model.LeadPromptSnapshot{Text: "saved restore LD template", Source: providers.LeadCustom}
	if err := store.Create(claude); err != nil {
		t.Fatal(err)
	}
	// even a run that was itself a resume or a fork resumes its own session
	args, err := providers.LaunchArgs(resumeLaunch(claude, "sid-1", "/w"), "/bin/argo")
	if !strings.Contains(strings.Join(args, " "), claude.LeadPrompt.Text) {
		t.Fatal("restore lost its LD prompt snapshot")
	}
	if err != nil || !strings.Contains(strings.Join(args, " "), "--resume sid-1 ") || strings.Contains(strings.Join(args, " "), "--fork-session") {
		t.Fatalf("claude resume: %v %q", err, args)
	}
	// no session to resume: a fresh start in place under the same id
	args, err = providers.LaunchArgs(resumeLaunch(claude, "", "/w"), "/bin/argo")
	if err != nil || !strings.Contains(strings.Join(args, " "), "--session-id sid-1 ") {
		t.Fatalf("claude fresh: %v %q", err, args)
	}
	codex := model.Manifest{ID: "r2", Profile: model.Profile{Engine: "codex", Command: "codex"}}
	codex.Leader, codex.LeadPrompt = true, claude.LeadPrompt
	if err := store.Create(codex); err != nil { // a Codex launch records its kit in the run (FT68-02)
		t.Fatal(err)
	}
	args, err = providers.LaunchArgs(resumeLaunch(codex, "cx-1", "/w"), "/bin/argo")
	if !strings.Contains(strings.Join(args, " "), codex.LeadPrompt.Text) {
		t.Fatal("Codex restore lost its LD prompt snapshot")
	}
	if err != nil || len(args) < 2 || strings.Join(args[len(args)-2:], " ") != "resume cx-1" {
		t.Fatalf("codex: %v %q", err, args)
	}
	if got := resumeLaunch(codex, "cx-1", "/w"); got.CWD != "/w" || !got.Resume {
		t.Fatalf("launch manifest = %+v", got)
	}
}

// Audit #1: after /clear the run is on a new native session; a restore resumes
// that one, not the session the run was launched with.
func TestRestoreFollowsTheClearedSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: t.TempDir(), Profile: model.Profile{Engine: "claude"}, RootSessionID: "old"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(home, "projects", "p", "new.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte(`{"type":"user"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", map[string]string{"session_id": "new", "transcript_path": transcript}); err != nil {
		t.Fatal(err)
	}
	sid, ok := session(m)
	if !ok || sid != "new" {
		t.Fatalf("session = %q %v, want the cleared-to session", sid, ok)
	}
	m.Profile.Command = "claude"
	args, err := providers.LaunchArgs(resumeLaunch(m, sid, "/w"), "/bin/argo")
	if err != nil || !strings.Contains(strings.Join(args, " "), "--resume new ") {
		t.Fatalf("args = %v %v", args, err)
	}
}

func TestCheckContext(t *testing.T) {
	if err := checkContext("ctx-a"); err != nil {
		t.Fatal(err)
	}
	// An empty context is the terminals outside any context.
	if err := checkContext(""); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"a\nb", "a\x00b", "a\x7fb", string([]byte{0xff, 0xfe}), strings.Repeat("x", 4097)} {
		if err := checkContext(c); err == nil {
			t.Fatalf("accepted %q", c)
		}
	}
}

func TestDirInStaysInTheWorkspace(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	sub := filepath.Join(root, "sub")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{sub, outside} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ws := workspace.Workspace{ID: "w", Roots: []workspace.Root{{Path: root, Kind: workspace.KindFolder}}}
	if got, err := dirIn(ws, sub); err != nil || got != sub {
		t.Fatalf("inside: %q %v", got, err)
	}
	for _, d := range []string{outside, filepath.Join(root, "missing"), "relative"} {
		if _, err := dirIn(ws, d); err == nil {
			t.Fatalf("accepted %q", d)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := dirIn(ws, filepath.Join(root, "file")); err == nil {
		t.Fatal("a file was accepted as a cwd")
	}
	// A symlink under the root that points outside is not a way out.
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlinks: %v", err)
	}
	if _, err := dirIn(ws, filepath.Join(root, "escape")); err == nil {
		t.Fatal("a symlink escaped the workspace")
	}
}

func TestAgentOf(t *testing.T) {
	for _, raw := range []string{"", "not json", `{"run":""}`} {
		if agentOf(ptyd.ManifestEntry{Agent: json.RawMessage(raw)}) != nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	a := agentOf(ptyd.ManifestEntry{Agent: json.RawMessage(`{"run":"r1","profile":"Claude","engine":"claude"}`)})
	if a == nil || a.Run != "r1" || a.Profile != "Claude" || a.Engine != "claude" {
		t.Fatalf("%+v", a)
	}
}

func TestSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	cwd := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: cwd, Profile: model.Profile{Engine: "claude"}, RootSessionID: "sid-1"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(home, "projects", providers.ClaudeProjectPath(cwd), "sid-1.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte(`{"type":"user"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if sid, ok := session(m); !ok || sid != "sid-1" {
		t.Fatalf("claude: %q %v", sid, ok)
	}
	// An empty transcript means the session never got a first message.
	if err := os.WriteFile(transcript, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if sid, ok := session(m); ok || sid != "" {
		t.Fatalf("empty transcript: %q %v", sid, ok)
	}

	// Codex records its session in binding.json, discovered by the observer.
	cx := model.Manifest{Version: 1, ID: store.NewID(), CWD: cwd, Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(cx); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(cx.ID, "binding.json", map[string]string{"session_id": "cx-1"}); err != nil {
		t.Fatal(err)
	}
	if sid, ok := session(cx); !ok || sid != "cx-1" {
		t.Fatalf("codex: %q %v", sid, ok)
	}
	if err := store.Write(cx.ID, "binding.json", map[string]string{"session_id": ""}); err != nil {
		t.Fatal(err)
	}
	if sid, ok := session(cx); ok || sid != "" {
		t.Fatalf("codex without session: %q %v", sid, ok)
	}
}

// Two entries for a native session in one cwd collapse even if they spell its
// home differently. A separate home can have a separate session with that ID.
func TestDedupKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	cwd := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "home alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	mk := func(cwd, sid, nativeHome string) model.Manifest {
		m := model.Manifest{Version: 1, ID: store.NewID(), CWD: cwd, Profile: model.Profile{Engine: "claude"}, NativeHome: nativeHome, RootSessionID: sid}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if sid != "" {
			p := providers.ClaudeTranscriptPath(providers.NativeHome(m), cwd, sid)
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(`{"type":"user"}`+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	a := mk(cwd, "sid-1", "") // legacy default home
	b := mk(cwd, "sid-1", alias)
	c := mk(cwd, "sid-2", home)
	d := mk(filepath.Join(cwd, "sub"), "sid-1", home)
	e := mk(cwd, "", home)
	f := mk(cwd, "sid-1", t.TempDir())
	if err := os.MkdirAll(filepath.Join(cwd, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	key := func(run string) string { return dedupKey(ptyd.ManifestEntry{}, &agentMeta{Run: run}) }
	if key(a.ID) != key(b.ID) {
		t.Fatalf("same cwd+session: %q != %q", key(a.ID), key(b.ID))
	}
	if key(a.ID) == key(c.ID) || key(a.ID) == key(d.ID) || key(a.ID) == key(e.ID) || key(a.ID) == key(f.ID) {
		t.Fatalf("different sessions, cwds or homes collapsed: %q %q %q %q", key(c.ID), key(d.ID), key(e.ID), key(f.ID))
	}
	other := mk(cwd, "sid-1", home)
	otherPath := providers.ClaudeTranscriptPath(t.TempDir(), cwd, other.RootSessionID)
	if err := os.MkdirAll(filepath.Dir(otherPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(other.ID, "binding.json", providers.Binding{SessionID: other.RootSessionID, Transcript: otherPath}); err != nil {
		t.Fatal(err)
	}
	if key(a.ID) == key(other.ID) {
		t.Error("restore collapsed copies in separate native homes")
	}
	codex := model.Manifest{Version: 1, ID: store.NewID(), CWD: cwd, NativeHome: home, Profile: model.Profile{Engine: "codex"}, RootSessionID: a.RootSessionID}
	if err := store.Create(codex); err != nil {
		t.Fatal(err)
	}
	if key(a.ID) == key(codex.ID) {
		t.Error("restore collapsed Claude and Codex")
	}
	first := key(codex.ID)
	codex.ID, codex.NativeHome = store.NewID(), alias
	if err := store.Create(codex); err != nil {
		t.Fatal(err)
	}
	if first != key(codex.ID) {
		t.Error("restore treated a home alias as a separate session")
	}
}

// newTestService returns a service whose restore list is an isolated file and
// whose workspace store holds w roots.
func newTestService(t *testing.T, root string) (*Service, *workspace.Store, ptyd.RestorePaths) {
	t.Helper()
	dir := t.TempDir()
	paths := ptyd.RestorePaths{
		Manifest: filepath.Join(dir, "ptyd-v1-terminals.json"),
		Restore:  filepath.Join(dir, "ptyd-v1-restore.json"),
		Lock:     filepath.Join(dir, "ptyd-v1-restore.lock"),
	}
	st := workspace.OpenAt(filepath.Join(dir, "workspaces.json"))
	var mu sync.Mutex // the server's manifest lock stand-in
	withManifest := func(run string, fn func() error) error { mu.Lock(); defer mu.Unlock(); return fn() }
	return New(Options{WS: st, Paths: paths, WithManifest: withManifest}), st, paths
}

func do(t *testing.T, s *Service, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/restore", body)
	w := httptest.NewRecorder()
	s.restore(w, r)
	return w
}

func TestRestoreRequestValidation(t *testing.T) {
	s, _, _ := newTestService(t, t.TempDir())
	for name, body := range map[string]string{
		"empty":      `{}`,
		"bad json":   `{"ws":`,
		"too large":  `{"ws":"` + strings.Repeat("x", 1<<16) + `"}`,
		"unknown ws": `{"ws":"nope"}`,
		"missing ws": `{"ids":["t1"]}`,
		"null body":  `null`,
	} {
		if w := do(t, s, strings.NewReader(body)); w.Code != http.StatusBadRequest && name != "unknown ws" {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// An unknown workspace is a 404 once the request itself is valid.
	if w := do(t, s, strings.NewReader(`{"ws":"nope"}`)); w.Code != http.StatusNotFound {
		t.Fatalf("unknown ws: %d %s", w.Code, w.Body)
	}
}

// The POST acts only on entries already in the restore list and only on those
// of its workspace: an id of another workspace or an id nobody offered is
// refused, and neither cwd nor command can come from the request.
func TestRestoreOnlyTouchesListedEntries(t *testing.T) {
	s, st, paths := newTestService(t, t.TempDir())
	rootA, rootB := t.TempDir(), t.TempDir()
	wsA, err := workspacetest.Create(st, "a", []workspace.Root{{Path: rootA, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := workspacetest.Create(st, "b", []workspace.Root{{Path: rootB, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ptyd.UpdateRestorable(paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{
			{ID: "a1", WS: wsA.ID, CWD: rootA, Context: "ctx"},
			{ID: "b1", WS: wsB.ID, CWD: rootB},
		}
	}); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"unknown id":   `{"ws":"` + wsA.ID + `","ids":["not-offered"]}`,
		"other ws id":  `{"ws":"` + wsA.ID + `","ids":["b1"]}`,
		"no ids of ws": `{"ws":"` + wsA.ID + `","ids":["b1","not-offered"]}`,
		"injected cwd": `{"ws":"` + wsA.ID + `","ids":["not-offered"],"cwd":"/etc","command":["sh","-c","touch /tmp/x"]}`,
	} {
		if w := do(t, s, strings.NewReader(body)); w.Code != http.StatusNotFound {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	pending, err := ptyd.Restorable(paths)
	if err != nil || len(pending) != 2 {
		t.Fatalf("a refused request changed the list: %+v %v", pending, err)
	}
	// BG231-01: 「忽略」 names the terminals the bar showed; without them
	// nothing is dismissed, and one filed after the bar was drawn stays.
	for _, body := range []string{`{"ws":"` + wsA.ID + `","dismiss":true}`, `{"ws":"` + wsA.ID + `","ids":[],"dismiss":true}`} {
		if w := do(t, s, strings.NewReader(body)); w.Code != http.StatusBadRequest {
			t.Fatalf("dismiss without ids %s: %d %s", body, w.Code, w.Body)
		}
	}
	if err := ptyd.UpdateRestorable(paths, func(list []ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return append(list, ptyd.ManifestEntry{ID: "a2", WS: wsA.ID, CWD: rootA})
	}); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Dismissed int `json:"dismissed"`
	}
	w := do(t, s, strings.NewReader(`{"ws":"`+wsA.ID+`","ids":["a1"],"dismiss":true}`))
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Dismissed != 1 {
		t.Fatalf("dismiss: %d %s", w.Code, w.Body)
	}
	if pending, err = ptyd.Restorable(paths); err != nil || len(pending) != 2 || pending[0].ID != "b1" || pending[1].ID != "a2" {
		t.Fatalf("after dismiss: %+v %v", pending, err)
	}
}

// BG263-02: 「忽略」 names what the bar showed, and another window may have
// restored or dismissed one of them between the bar being drawn and the
// click. The rest are still dismissed and the missing ones come back as gone;
// another workspace's entry counts as gone and stays untouched.
func TestDismissSkipsEntriesGoneSinceTheBar(t *testing.T) {
	s, st, paths := newTestService(t, t.TempDir())
	root := t.TempDir()
	wsA, err := workspacetest.Create(st, "a", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	set := func(list ...ptyd.ManifestEntry) {
		t.Helper()
		if err := ptyd.UpdateRestorable(paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry { return list }); err != nil {
			t.Fatal(err)
		}
	}
	// The bar showed a1, a2 and a3; a2 was handled elsewhere before the click.
	set(ptyd.ManifestEntry{ID: "a1", WS: wsA.ID, CWD: root}, ptyd.ManifestEntry{ID: "a3", WS: wsA.ID, CWD: root},
		ptyd.ManifestEntry{ID: "b1", WS: "other", CWD: root})
	var got struct {
		Dismissed int      `json:"dismissed"`
		Gone      []string `json:"gone"`
	}
	w := do(t, s, strings.NewReader(`{"ws":"`+wsA.ID+`","ids":["a1","a2","b1"],"dismiss":true}`))
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Dismissed != 1 || !reflect.DeepEqual(got.Gone, []string{"a2", "b1"}) {
		t.Fatalf("dismiss: %d %s", w.Code, w.Body)
	}
	pending, err := ptyd.Restorable(paths)
	if err != nil || len(pending) != 2 || pending[0].ID != "a3" || pending[1].ID != "b1" {
		t.Fatalf("after dismiss: %+v %v", pending, err)
	}
	// Everything shown is gone: nothing to do, still not an error.
	w = do(t, s, strings.NewReader(`{"ws":"`+wsA.ID+`","ids":["a1"],"dismiss":true}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"dismissed":0,"gone":["a1"]`) {
		t.Fatalf("all gone: %d %s", w.Code, w.Body)
	}
}

func TestListFiltersByWorkspace(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	s, st, paths := newTestService(t, t.TempDir())
	root := t.TempDir()
	wsA, err := workspacetest.Create(st, "a", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	wsB, err := workspacetest.Create(st, "b", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	run := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, Profile: model.Profile{Name: "Claude", Engine: "claude"}}
	if err := store.Create(run); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: run.ID, Profile: "Claude", Engine: "claude"})
	if err := ptyd.UpdateRestorable(paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{
			{ID: "s1", WS: wsA.ID, CWD: root, Context: "ctx"},
			{ID: "a1", WS: wsA.ID, CWD: root, Agent: meta},
			{ID: "b1", WS: wsB.ID, CWD: root},
		}
	}); err != nil {
		t.Fatal(err)
	}
	read := func(query string) listView {
		w := httptest.NewRecorder()
		s.list(w, httptest.NewRequest(http.MethodGet, "/api/restore"+query, nil))
		var v listView
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("list %q: %d %s", query, w.Code, w.Body)
		}
		return v
	}
	v := read("?ws=" + wsA.ID)
	if v.Count != 2 || v.Agents != 1 || v.Shells != 1 || len(v.Terminals) != 2 {
		t.Fatalf("%+v", v)
	}
	for _, e := range v.Terminals {
		if e.WS != wsA.ID {
			t.Fatalf("another workspace leaked: %+v", e)
		}
	}
	// FT63-04: the sidebar counts every workspace from one read without ws;
	// each entry names its workspace.
	all := read("")
	byWS := map[string]int{}
	for _, e := range all.Terminals {
		byWS[e.WS]++
	}
	if all.Count != 3 || byWS[wsA.ID] != 2 || byWS[wsB.ID] != 1 {
		t.Fatalf("without ws: %+v", all)
	}
}

func TestResultJSONShape(t *testing.T) {
	// The documented shape the page reads must not drift.
	res := result{
		Restored: []Restored{{From: "from", ID: "id", Kind: "agent", Resumed: true}},
		Skipped:  []Skipped{{From: "b", Reason: "duplicate", Of: "a"}},
		Failed:   []Failed{{From: "c", Error: "原因"}},
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"restored"`, `"from":"from"`, `"resumed":true`, `"skipped"`, `"reason":"duplicate"`, `"failed"`, `"error":"原因"`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("%s missing in %s", want, b)
		}
	}
}

// err_proto / audit S57: a reopen that the daemon cannot start reports a
// Chinese summary; the daemon's own text is the detail.
func TestFailedItemSplitsTheLaunchError(t *testing.T) {
	got := failedItem("c", &ptyd.RemoteError{Msg: "fork/exec /u/bin/claude: permission denied"})
	want := Failed{From: "c", Error: "没有执行权限：/u/bin/claude", Detail: "fork/exec /u/bin/claude: permission denied", Code: "exec_permission"}
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

// After repeated disconnects the pending list can contain several launches
// of the same run. Only the selected terminal for the current launch can win.
func TestRestorePrefersCurrentLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	root := t.TempDir()
	s, st, paths := newTestService(t, root)
	ws, err := workspacetest.Create(st, "restore", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Hour)
	for _, run := range []string{"a", "b"} {
		m := model.Manifest{Version: 1, ID: run, CWD: root, WorkspaceID: ws.ID, Created: start,
			LaunchID: "L-" + run, RootSessionID: store.UUID(),
			Profile: model.Profile{Engine: "codex", Command: "/bin/false"}}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(run, id, launch string, offset time.Duration) ptyd.ManifestEntry {
		meta, _ := json.Marshal(agentMeta{Run: run, Launch: launch, Engine: "codex"})
		return ptyd.ManifestEntry{ID: id, WS: ws.ID, CWD: root, Context: "task:" + id, Agent: meta, Created: start.Add(offset)}
	}
	if err := ptyd.UpdateRestorable(paths, func([]ptyd.ManifestEntry) []ptyd.ManifestEntry {
		return []ptyd.ManifestEntry{
			entry("a", "old-a", "prior-a", 0), entry("b", "current-b", "L-b", time.Minute),
			entry("a", "current-a", "L-a", 2*time.Minute), entry("b", "old-b", "prior-b", 3*time.Minute),
		}
	}); err != nil {
		t.Fatal(err)
	}
	s.o.PTY = func() *ptyd.Client { return &ptyd.Client{Socket: filepath.Join(root, "absent.sock")} }
	s.o.Gap = -1
	var launched []string
	fail := true
	s.o.Launch = func(m model.Manifest, _, _, _, context string, _, _ int, _ ...bool) (ptyd.Info, error) {
		launched = append(launched, context)
		if fail && m.ID == "b" {
			return ptyd.Info{}, errors.New("fixture launch failed")
		}
		return ptyd.Info{ID: "new-" + m.ID}, nil
	}
	post := func(status int, ids ...string) result {
		t.Helper()
		body, _ := json.Marshal(request{WS: ws.ID, IDs: ids})
		w := do(t, s, bytes.NewReader(body))
		var got result
		if w.Code != status || (status == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &got) != nil) {
			t.Fatalf("restore %v: %d %s", ids, w.Code, w.Body)
		}
		return got
	}
	if got := post(http.StatusOK, "old-a"); len(launched) != 0 || len(got.Failed) != 1 || got.Failed[0].From != "old-a" {
		t.Fatalf("stale selection: launched=%v result=%+v", launched, got)
	}
	got := post(http.StatusOK, "old-b", "current-a", "current-b", "old-a")
	if !reflect.DeepEqual(launched, []string{"task:current-a", "task:current-b"}) ||
		len(got.Restored) != 1 || got.Restored[0].From != "current-a" || got.Restored[0].ID != "new-a" || !got.Restored[0].Resumed ||
		len(got.Failed) != 1 || got.Failed[0].From != "current-b" || len(got.Skipped) != 2 {
		t.Fatalf("mixed batch: launched=%v result=%+v", launched, got)
	}
	if pending, err := ptyd.Restorable(paths); err != nil || len(pending) != 1 || pending[0].ID != "current-b" {
		t.Fatalf("pending after failure: %+v %v", pending, err)
	}
	fail = false
	if got := post(http.StatusOK, "current-b"); len(got.Restored) != 1 || got.Restored[0].From != "current-b" {
		t.Fatalf("retry: %+v", got)
	}
	post(http.StatusNotFound, "current-b")
	if got := post(http.StatusOK); len(got.Restored)+len(got.Skipped)+len(got.Failed) != 0 || len(launched) != 3 {
		t.Fatalf("repeat: launched=%v result=%+v", launched, got)
	}
}

func TestRestoreDropsStaleEndedAgent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "restore", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{
		Version: 1, ID: store.NewID(), CWD: root, WorkspaceID: ws.ID, LaunchID: "released",
		Profile: model.Profile{Name: "fixture", Engine: "codex", Command: "/bin/sh"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	ended, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Engine: m.Profile.Engine})
	released := ptyd.ManifestEntry{
		ID: "released-shell", WS: ws.ID, CWD: root, Context: "task:fixture", Title: "released shell", Pinned: true,
		EndedAgent: ended, Creator: &ptyd.TerminalCreator{Execution: "fixture"},
	}
	if spec, err := s.shellSpec(ws, released, 80, 24); err != nil || !bytes.Equal(spec.EndedAgent, ended) {
		t.Fatalf("current EndedAgent: %s, err %v", spec.EndedAgent, err)
	}
	legacyRun := m
	legacyRun.ID, legacyRun.LaunchID = store.NewID(), ""
	if err := store.Create(legacyRun); err != nil {
		t.Fatal(err)
	}
	for _, meta := range []agentMeta{{Run: m.ID}, {Run: legacyRun.ID, Launch: "unknown"}, {Run: store.NewID(), Launch: "unavailable"}} {
		legacy := released
		legacy.EndedAgent, _ = json.Marshal(meta)
		if spec, err := s.shellSpec(ws, legacy, 80, 24); err != nil || !bytes.Equal(spec.EndedAgent, legacy.EndedAgent) {
			t.Fatalf("lost released shell history without a superseding launch: %s, err %v", spec.EndedAgent, err)
		}
	}

	launch := m.LaunchID
	s.o.Launch = func(got model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		if got.ID != m.ID || got.LaunchID == "" || got.LaunchID == launch {
			t.Fatalf("expected a new launch of the same run, got %s/%s", got.ID, got.LaunchID)
		}
		launch = got.LaunchID
		return ptyd.Info{ID: "active-terminal", Alive: true}, nil
	}
	// Restart A after its original terminal has become a shell. After cold
	// start, restore the active Agent before restoring that retained shell.
	if _, _, err := s.Reopen(ws.ID, m.ID, "", "", 80, 24, nil); err != nil {
		t.Fatal(err)
	}
	active, _ := json.Marshal(agentMeta{Run: m.ID, Launch: launch, Engine: m.Profile.Engine})
	entry := ptyd.ManifestEntry{ID: "active-a", WS: ws.ID, CWD: root, Agent: active}
	if _, _, err := s.reopenAgent(ws, entry, agentOf(entry), 80, 24, nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.shellSpec(ws, released, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.EndedAgent) != 0 {
		t.Fatalf("superseded EndedAgent was restored: %s", got.EndedAgent)
	}
	want := ptyd.CreateSpec{
		WS: ws.ID, WSName: ws.Name, CWD: root, Cols: 80, Rows: 24,
		Context: released.Context, Title: released.Title, Creator: released.Creator,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored shell spec = %+v, want %+v", got, want)
	}
}

// Audit #6: a restored agent starts through the shared launch path, with the
// CLI the profile detected (not only what PATH finds).
func TestReopenAgentUsesTheSharedLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "wrapped-claude") // outside PATH, like ~/.local/bin
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, LaunchID: "old", Profile: model.Profile{Name: "Wrapped", Command: "wrapped-claude", Path: cli, Engine: "claude"}, RootSessionID: "sid-1"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var gotCLI string
	var got model.Manifest
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		gotCLI, got = c, lm
		return ptyd.Info{ID: "t1"}, nil
	}
	info, _, err := s.reopenAgent(ws, ptyd.ManifestEntry{ID: "e1", WS: ws.ID, CWD: root}, &agentMeta{Run: m.ID}, 80, 24, nil)
	if err != nil || info.ID != "t1" {
		t.Fatalf("reopen: %v %+v", err, info)
	}
	if gotCLI != cli || got.ID != m.ID || got.LaunchID == "old" || got.CWD != root {
		t.Fatalf("launch cli=%q manifest=%+v", gotCLI, got)
	}
	if saved, _ := store.Manifest(m.ID); saved.LaunchID != got.LaunchID {
		t.Fatalf("saved launch id %q != launched %q", saved.LaunchID, got.LaunchID)
	}
}

// cli_more 缺口 6: an Agent of another engine (Gemini CLI) is restored by its
// original command: there is no native session to resume, and the restore
// says so (resumed false).
func TestReopenOtherEngineStartsItsCommandAgain(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "gemini")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, LaunchID: "old", Profile: model.Profile{Name: "Gemini CLI", Command: "gemini", Path: cli, Engine: "other", Args: []string{"--yolo"}}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var got model.Manifest
	var gotCLI string
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		gotCLI, got = c, lm
		return ptyd.Info{ID: "t2"}, nil
	}
	info, resumed, err := s.reopenAgent(ws, ptyd.ManifestEntry{ID: "e2", WS: ws.ID, CWD: root}, &agentMeta{Run: m.ID, Engine: "other"}, 80, 24, nil)
	if err != nil || info.ID != "t2" || resumed {
		t.Fatalf("reopen: %v %+v resumed=%v", err, info, resumed)
	}
	if gotCLI != cli || got.ID != m.ID || got.Resume || got.RootSessionID != "" || got.Profile.Args[0] != "--yolo" {
		t.Fatalf("launch cli=%q manifest=%+v", gotCLI, got)
	}
}

// BG226-01: the new launch id is written under the manifest lock the purge
// and a rename hold, into the file as it is then. A purge holding the lock
// across its read and write neither loses its title nor puts the old launch
// id back, so the new CLI's hooks are not taken for late events.
func TestReopenAgentWritesTheLaunchUnderTheManifestLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, LaunchID: "old", Title: "修 http://x.in/a", Profile: model.Profile{Name: "C", Command: "sh", Path: "/bin/sh", Engine: "other"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var locked []string
	s.o.WithManifest = func(run string, fn func() error) error {
		mu.Lock()
		defer mu.Unlock()
		locked = append(locked, run)
		return fn()
	}
	launched := make(chan model.Manifest, 1)
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		launched <- lm
		return ptyd.Info{ID: "t1"}, nil
	}
	// The purge: read, (the resume runs), write back with the title cleaned.
	mu.Lock()
	purged, _ := store.Manifest(m.ID)
	done := make(chan error, 1)
	go func() {
		_, _, err := s.reopenAgent(ws, ptyd.ManifestEntry{ID: "e1", WS: ws.ID, CWD: root}, &agentMeta{Run: m.ID}, 80, 24, nil)
		done <- err
	}()
	select {
	case <-launched:
		t.Error("launched while the purge held the manifest lock")
	case <-time.After(200 * time.Millisecond):
	}
	purged.Title = "修 [已清理]"
	if err := store.Write(m.ID, "manifest.json", purged); err != nil {
		t.Fatal(err)
	}
	mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got model.Manifest
	select {
	case got = <-launched:
	default: // already taken above (the test failed there)
	}
	saved, _ := store.Manifest(m.ID)
	if saved.LaunchID == "old" || (got.ID != "" && saved.LaunchID != got.LaunchID) || saved.Title != "修 [已清理]" {
		t.Fatalf("saved %+v, launched %q", saved, got.LaunchID)
	}
	if len(locked) != 1 || locked[0] != m.ID {
		t.Fatalf("manifest lock taken for %v", locked)
	}
}

// 「切换 CLI」: a restart that names a profile starts the run on that CLI and
// records it with the new launch; a launch that fails puts both the launch id
// and the profile back, so the retry starts from the run as it was.
func TestReopenAgentOnAnotherProfile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	script := func(name string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nprintf '%s' \"$CLAUDE_CONFIG_DIR\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	from, to := script("claude-a"), script("claude-b")
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, LaunchID: "old", RootSessionID: "sid-1", NativeHome: t.TempDir(),
		Profile: model.Profile{Name: "A", Command: "claude-a", Path: from, Engine: "claude"}}
	// The observed conversation lives in a different home from the older
	// launch record. Reopening and the manifest commit must agree on it.
	home := paths.Canonical(t.TempDir())
	transcript := providers.ClaudeTranscriptPath(home, root, m.RootSessionID)
	m.Transcript = transcript
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{\"type\":\"user\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	target := model.Profile{Name: "B", Command: "claude-b", Path: to, Engine: "claude", NativeHome: home, Args: []string{"--model", "x"}}
	entry := ptyd.ManifestEntry{ID: "e1", WS: ws.ID, CWD: root}

	var gotCLI string
	var got model.Manifest
	fail := errors.New("没能启动")
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		gotCLI, got = c, lm
		return ptyd.Info{}, fail
	}
	if _, _, err := s.reopenAgent(ws, entry, &agentMeta{Run: m.ID}, 80, 24, &target); !errors.Is(err, fail) {
		t.Fatalf("failed launch: %v", err)
	}
	if gotCLI != to || got.Profile.Name != "B" || got.Profile.Args[1] != "x" || got.NativeHome != home {
		t.Fatalf("the failed attempt started cli=%q profile=%+v", gotCLI, got.Profile)
	}
	if saved, _ := store.Manifest(m.ID); saved.Profile.Name != "A" || saved.LaunchID != "old" || saved.NativeHome != m.NativeHome {
		t.Fatalf("a failed launch left profile %q launch %q home %q", saved.Profile.Name, saved.LaunchID, saved.NativeHome)
	}

	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		gotCLI, got = c, lm
		cmd := exec.Command(c)
		cmd.Env = providers.AgentHomeEnvironment(os.Environ(), lm)
		if out, err := cmd.Output(); err != nil || string(out) != home {
			t.Fatalf("fake CLI received CLAUDE_CONFIG_DIR=%q, want %q: %v", out, home, err)
		}
		return ptyd.Info{ID: "t1"}, nil
	}
	if _, _, err := s.reopenAgent(ws, entry, &agentMeta{Run: m.ID}, 80, 24, &target); err != nil {
		t.Fatalf("reopen on B: %v", err)
	}
	if saved, _ := store.Manifest(m.ID); saved.Profile.Name != "B" || saved.Profile.Command != "claude-b" || saved.LaunchID == "old" || saved.LaunchID != got.LaunchID || saved.NativeHome != home {
		t.Fatalf("saved %+v, launched %q", saved.Profile, got.LaunchID)
	}

	// No profile named: the manifest's own, as before.
	if _, _, err := s.reopenAgent(ws, entry, &agentMeta{Run: m.ID}, 80, 24, nil); err != nil || got.Profile.Name != "B" || gotCLI != to {
		t.Fatalf("plain reopen after the switch: %v cli=%q profile=%+v", err, gotCLI, got.Profile)
	}
}

func TestReopenInPlaceClearsFlagRollsBackAndRefusesUnverifiedLegacy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("PATH", testisolate.Path())
	root := t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(cli, []byte("\x7fELFfake"), 0755); err != nil {
		t.Fatal(err)
	}
	claudeHome := filepath.Join(t.TempDir(), ".claude")
	entry := ptyd.ManifestEntry{ID: "e-ip", WS: ws.ID, CWD: root}

	// 1. Legacy InPlace manifest with Autonomy == "" and no verified bypass must fail closed.
	legacy := model.Manifest{
		Version:       1,
		ID:            "run-ip-legacy",
		Created:       time.Now().UTC(),
		CWD:           root,
		WorkspaceID:   ws.ID,
		Profile:       model.Profile{Name: "Claude", Command: "claude", Path: cli, Engine: "claude"},
		NativeHome:    claudeHome,
		RootSessionID: "sess-legacy",
		LaunchID:      "old-legacy",
		InPlace:       true,
	}
	if err := store.Create(legacy); err != nil {
		t.Fatal(err)
	}
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		t.Fatalf("Launch must not be called for legacy unverified InPlace manifest: %+v", lm)
		return ptyd.Info{}, nil
	}
	if _, _, err := s.reopenAgent(ws, entry, &agentMeta{Run: legacy.ID}, 80, 24, nil); err == nil {
		t.Fatal("reopenAgent unexpectedly succeeded for legacy InPlace manifest with empty Autonomy")
	}

	// 2. Non-bypass InPlace manifest with AutonomyWorkspace clears InPlace on reopen
	//    (and rolls back InPlace=true when Launch fails).
	m := model.Manifest{
		Version:       1,
		ID:            "run-ip-ws",
		Created:       time.Now().UTC(),
		CWD:           root,
		WorkspaceID:   ws.ID,
		Profile:       model.Profile{Name: "Claude", Command: "claude", Path: cli, Engine: "claude"},
		NativeHome:    claudeHome,
		RootSessionID: "sess-ws",
		LaunchID:      "old-ws",
		Autonomy:      providers.AutonomyWorkspace,
		InPlace:       true,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}

	launchErr := errors.New("launch boom")
	var gotManifest model.Manifest
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		gotManifest = lm
		return ptyd.Info{}, launchErr
	}
	if _, _, err := s.reopenAgent(ws, entry, &agentMeta{Run: m.ID}, 80, 24, nil); !errors.Is(err, launchErr) {
		t.Fatalf("failed reopen err = %v, want %v", err, launchErr)
	}
	if gotManifest.InPlace || gotManifest.Autonomy != providers.AutonomyWorkspace {
		t.Fatalf("launched manifest had InPlace=%v Autonomy=%q", gotManifest.InPlace, gotManifest.Autonomy)
	}
	if saved, err := store.Manifest(m.ID); err != nil || !saved.InPlace || saved.LaunchID != "old-ws" {
		t.Fatalf("failed reopen did not roll back InPlace/LaunchID: %+v %v", saved, err)
	}

	// Succeeding reopen clears persisted InPlace=false so dedicated PTY uses ReleaseAgent.
	s.o.Launch = func(lm model.Manifest, c, w, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
		gotManifest = lm
		return ptyd.Info{ID: "t-reopened"}, nil
	}
	if _, _, err := s.reopenAgent(ws, entry, &agentMeta{Run: m.ID}, 80, 24, nil); err != nil {
		t.Fatalf("reopen in-place workspace run: %v", err)
	}
	if saved, err := store.Manifest(m.ID); err != nil || saved.InPlace || saved.Autonomy != providers.AutonomyWorkspace || saved.LaunchID == "old-ws" {
		t.Fatalf("reopened manifest mismatch: %+v %v", saved, err)
	}
}
