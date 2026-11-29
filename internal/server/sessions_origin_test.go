package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func TestOriginProfile(t *testing.T) {
	t.Parallel()
	profiles := []model.Profile{
		{Name: "claude", Engine: "claude"},
		{Name: "dscc", Engine: "claude"},
		{Name: "mycc", Engine: "claude", NativeHome: "/h/kiro"},
		{Name: "traecodex", Engine: "codex"},
	}
	run := func(name, engine string) model.Manifest {
		return model.Manifest{Profile: model.Profile{Name: name, Engine: engine}}
	}
	for _, c := range []struct {
		desc          string
		engine, home  string
		run           model.Manifest
		hasRun        bool
		name, missing string
	}{
		{"the newest run's profile wins", "claude", "/h/.claude", run("dscc", "claude"), true, "dscc", ""},
		{"a run's profile beats a native-home match", "claude", "/h/kiro", run("dscc", "claude"), true, "dscc", ""},
		{"a removed run profile is reported, not replaced", "claude", "", run("gemcc", "claude"), true, "", "gemcc"},
		{"the one profile declaring the native home", "claude", "/h/kiro/", model.Manifest{}, false, "mycc", ""},
		{"several CLIs and no evidence: undecided", "claude", "/h/.claude", model.Manifest{}, false, "", ""},
		{"the only CLI of the engine", "codex", "/h/.codex", model.Manifest{}, false, "traecodex", ""},
		{"no CLI of the engine", "codex", "", run("codex", "codex"), true, "", "codex"},
	} {
		name, missing := originProfile(profiles, c.engine, c.home, c.run, c.hasRun)
		if name != c.name || missing != c.missing {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.desc, name, missing, c.name, c.missing)
		}
	}
}

// The history library resumes and forks a session with the CLI that started
// it (cli_gaps 缺口 1): a dscc session is not handed to the official claude,
// a traecodex session not to codex, and an undecided or removed original is
// the user's choice, not a silent fallback.
func TestHistoryResumeKeepsTheOriginalCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	for _, name := range []string{"claude", "fakedscc", "fakekiro", "codex", "faketraecodex"} {
		writeExec(t, filepath.Join(bin, name), "#!/bin/sh\necho \"$0 $*\"\nexec sleep 60\n")
	}
	kiroHome := filepath.Join(e.home, ".kiro-claude")
	defaultHome := filepath.Join(e.home, ".claude")
	codexHome := filepath.Join(e.home, ".codex")
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[`+
		`{"name":"Fake CC","engine":"claude","command":"fakecc","native_home":"`+defaultHome+`"},`+
		`{"name":"dscc","engine":"claude","command":"fakedscc","native_home":"`+defaultHome+`"},`+
		`{"name":"mycc","engine":"claude","command":"fakekiro","native_home":"`+kiroHome+`"},`+
		`{"name":"traecodex","engine":"codex","command":"faketraecodex","native_home":"`+codexHome+`"}]}`)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)

	owned := "5f0c6a7e-3333-4000-8000-000000000001"
	writeClaudeSession(t, e.home, root, owned, "dscc 的会话", "dscc 标题")
	orphan := "5f0c6a7e-3333-4000-8000-000000000002"
	writeClaudeSession(t, e.home, root, orphan, "手敲的会话", "无 run")
	gone := "5f0c6a7e-3333-4000-8000-000000000003"
	writeClaudeSession(t, e.home, root, gone, "已删除 CLI 的会话", "旧 CLI")
	kiro := "5f0c6a7e-3333-4000-8000-000000000004"
	writeClaudeSession(t, e.home, root, kiro, "kiro 的会话", "kiro")
	// writeClaudeSession writes under <home>/.claude; move the kiro record into
	// the wrapper's own native home.
	from := filepath.Join(e.home, ".claude", "projects")
	if err := os.MkdirAll(filepath.Join(kiroHome, "projects"), 0700); err != nil {
		t.Fatal(err)
	}
	moveSession(t, from, filepath.Join(kiroHome, "projects"), kiro)
	codexID := "01a191b3-fd10-7ea1-8ee9-e6ed61760003"
	write(t, filepath.Join(e.home, ".codex", "sessions", "2026", "11", "01", "rollout-"+codexID+".jsonl"),
		`{"type":"session_meta","timestamp":"2026-11-01T00:00:00Z","payload":{"id":"`+codexID+`","cwd":"`+root+`"}}`+"\n"+
			`{"type":"response_item","timestamp":"2026-11-01T00:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"traecodex 的会话"}]}}`+"\n")

	runFor := func(sid string, p model.Profile) {
		t.Helper()
		m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: root, Profile: p, WorkspaceID: ws, RootSessionID: sid}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	runFor(owned, model.Profile{Name: "dscc", Engine: "claude", Command: "fakedscc"})
	runFor(gone, model.Profile{Name: "gemcc", Engine: "claude", Command: "gemcc"})
	runFor(codexID, model.Profile{Name: "traecodex", Engine: "codex", Command: "faketraecodex"})

	var list []sessionView
	e.api(http.MethodGet, "/api/sessions?ws="+ws, nil, &list)
	got := map[string][2]string{}
	for _, s := range list {
		got[s.ID] = [2]string{s.Profile, s.ProfileMissing}
	}
	want := map[string][2]string{
		owned: {"dscc", ""}, orphan: {"", ""}, gone: {"", "gemcc"}, kiro: {"mycc", ""}, codexID: {"traecodex", ""},
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("session %s: profile/missing %v, want %v (list %+v)", id, got[id], w, got)
		}
	}

	runs := func() int {
		list, err := store.List()
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	// Undecided and removed originals are refused without side effects.
	for _, c := range []struct{ id, text string }{{orphan, "选择用哪个 CLI"}, {gone, "gemcc"}} {
		before := runs()
		w := e.do(http.MethodPost, "/api/sessions/"+c.id+"/resume", map[string]any{"ws": ws}, bearer)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), c.text) {
			t.Fatalf("resume %s without a CLI: %d %s", c.id, w.Code, w.Body)
		}
		if runs() != before {
			t.Fatalf("refused resume %s created a run", c.id)
		}
	}

	launched := func(path, id string, body map[string]any, wantProfile, wantCmd string) {
		t.Helper()
		var v terminalView
		body["ws"] = ws
		e.api(http.MethodPost, "/api/sessions/"+id+"/"+path, body, &v)
		m, err := store.Manifest(v.Agent.Run)
		if err != nil {
			t.Fatal(err)
		}
		if m.Profile.Name != wantProfile || !strings.Contains(strings.Join(v.Command, " "), wantCmd) {
			t.Fatalf("%s %s: profile %q command %v, want %q/%s", path, id, m.Profile.Name, v.Command, wantProfile, wantCmd)
		}
	}
	launched("resume", owned, map[string]any{}, "dscc", "fakedscc")
	launched("fork", owned, map[string]any{}, "dscc", "fakedscc")
	launched("fork", kiro, map[string]any{}, "mycc", "fakekiro")
	// The user's pick is used as given; it must match the engine.
	launched("resume", orphan, map[string]any{"profile": "Fake CC"}, "Fake CC", "fakecc")
	if w := e.do(http.MethodPost, "/api/sessions/"+gone+"/resume", map[string]any{"ws": ws, "profile": "traecodex"}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("codex CLI on a claude session: %d %s", w.Code, w.Body)
	}
	launched("resume", gone, map[string]any{"profile": "dscc"}, "dscc", "fakedscc")
}

func moveSession(t *testing.T, from, to, id string) {
	t.Helper()
	dirs, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		src := filepath.Join(from, d.Name(), id+".jsonl")
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.MkdirAll(filepath.Join(to, d.Name()), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(src, filepath.Join(to, d.Name(), id+".jsonl")); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("session %s not under %s", id, from)
}
