package server

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/ptyd"
)

// The history library's resume and native fork must use a CLI whose native
// records are the session's, exactly as an online Agent's native fork does
// (providers.CheckForkHome). A CLI that declares another native_home would
// start a terminal that cannot find the conversation (or restores a same-id
// copy of it) while the run still claims the session's home. The copied
// resume command injects the session's own home, so the button and the
// command must accept the same CLIs.
func TestVaultResumeAndForkRequireTheSessionsNativeHome(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	other := t.TempDir()
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"),
		`{"profiles":[{"name":"Fake CC","engine":"claude","command":"fakecc"},{"name":"Declared","engine":"claude","command":"fakecc","native_home":"`+filepath.Join(e.home, ".claude")+`"},{"name":"Wrapper","engine":"claude","command":"fakecc","native_home":"`+other+`"}]}`)
	root := sessionRoot(t, e, "vault-home")
	ws := e.workspace(root)
	id := "vault-home-session"
	writeClaudeSession(t, e.home, root, id, "hello native home", "native home")
	if err := e.s.sessions.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	refusal := func(action sessionAction, fork bool) error {
		t.Helper()
		_, refused := e.s.prepareSession(context.Background(), action, id, fork)
		if refused == nil {
			return nil
		}
		return refused.err
	}
	if err := refusal(sessionAction{WS: ws, Engine: "claude", Profile: "Wrapper", Mode: "native"}, true); err == nil || !strings.Contains(err.Error(), "会话目录") {
		t.Fatalf("native fork into another native home: %v", err)
	}
	if err := refusal(sessionAction{WS: ws, Engine: "claude", Profile: "Wrapper"}, false); err == nil || !strings.Contains(err.Error(), "会话目录") {
		t.Fatalf("resume with another native home: %v", err)
	}
	// An undeclared wrapper uses the default Claude home for both native resume
	// and fork. A declared alias of that home follows the same rule.
	for _, fork := range []bool{false, true} {
		plan, refused := e.s.prepareSession(context.Background(), sessionAction{WS: ws, Engine: "claude", Profile: "Fake CC", Mode: "native"}, id, fork)
		if refused != nil {
			t.Fatalf("default-home wrapper (fork=%v): %v", fork, refused.err)
		}
		if !paths.SameDir(plan.m.NativeHome, filepath.Join(e.home, ".claude")) {
			t.Fatalf("default wrapper run records native home %q", plan.m.NativeHome)
		}
	}
	plan, refused := e.s.prepareSession(context.Background(), sessionAction{WS: ws, Engine: "claude", Profile: "Declared"}, id, false)
	if refused != nil {
		t.Fatalf("resume with a declared matching home: %v", refused.err)
	}
	if !paths.SameDir(plan.m.NativeHome, filepath.Join(e.home, ".claude")) {
		t.Fatalf("resumed run records native home %q", plan.m.NativeHome)
	}
	// A handoff fork starts a new session with handoff text and reads no
	// native records: another home does not make it fail.
	for _, target := range []struct{ profile, home string }{
		{"Fake CC", filepath.Join(e.home, ".claude")},
		{"Declared", filepath.Join(e.home, ".claude")},
		{"Wrapper", other},
	} {
		plan, refused := e.s.prepareSession(context.Background(), sessionAction{WS: ws, Engine: "claude", Profile: target.profile, Mode: "handoff"}, id, true)
		if refused != nil {
			t.Fatalf("handoff fork with %s: %v", target.profile, refused.err)
		}
		if !paths.SameDir(plan.m.NativeHome, target.home) || plan.m.Profile.Name != target.profile {
			t.Errorf("handoff fork with %s: profile=%s home=%q, want %q", target.profile, plan.m.Profile.Name, plan.m.NativeHome, target.home)
		}
		if plan.m.Resume || plan.m.ForkSourceID != "" || plan.m.RootSessionID == "" || plan.m.RootSessionID == id {
			t.Fatalf("handoff reused the source session: %+v", plan.m)
		}
	}

	// The details page offers the copied resume command only when the same
	// check accepts the selected CLI.
	var detail vaultDetails
	e.api("GET", "/api/sessions/"+id+"/details?engine=claude&profile="+url.QueryEscape("Wrapper"), nil, &detail)
	if detail.ResumeCommand != "" || !strings.Contains(detail.ResumeError, "会话目录") {
		t.Fatalf("copied resume command for another home: command=%q error=%q", detail.ResumeCommand, detail.ResumeError)
	}
	for _, name := range []string{"Fake CC", "Declared"} {
		e.api("GET", "/api/sessions/"+id+"/details?engine=claude&profile="+url.QueryEscape(name), nil, &detail)
		if detail.ResumeError != "" || !strings.Contains(detail.ResumeCommand, "--resume "+id) {
			t.Fatalf("copied resume command for %s: command=%q error=%q", name, detail.ResumeCommand, detail.ResumeError)
		}
	}

	// The page marks the CLIs a resume/fork cannot use: the row lists only the
	// ones whose home is the session's.
	var page struct {
		Sessions []vaultRow `json:"sessions"`
	}
	e.api("GET", "/api/sessions/vault?engine=claude&limit=200", nil, &page)
	var row *vaultRow
	for i := range page.Sessions {
		if page.Sessions[i].ID == id {
			row = &page.Sessions[i]
		}
	}
	if row == nil {
		t.Fatalf("session %s missing from the vault page", id)
	}
	if !slices.Contains(row.ResumeProfiles, "Declared") || !slices.Contains(row.ResumeProfiles, "Fake CC") || slices.Contains(row.ResumeProfiles, "Wrapper") {
		t.Fatalf("resumeProfiles = %v, want the matching CLI only", row.ResumeProfiles)
	}

	// Keep a source run visible without starting a CLI. Both handoff entry
	// points must reject an unresolved target before creating another run.
	source := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, WorkspaceID: ws,
		Profile:    model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc"},
		NativeHome: filepath.Join(e.home, ".claude"), RootSessionID: id}
	if err := store.Create(source); err != nil {
		t.Fatal(err)
	}
	e.s.restarting.Store(source.ID, ptyd.Info{ID: "source-terminal", WS: ws, CWD: root})
	before, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"claude", "codex"} {
		target := model.Profile{Name: "Unresolved", Engine: engine, Command: "fakecc", NativeHome: "relative/home"}
		config, err := json.Marshal(map[string]any{"profiles": []model.Profile{target}})
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), string(config))
		want := providers.EffectiveHomeError(target).Error()
		if _, refused := e.s.startSession(context.Background(), sessionAction{WS: ws, Engine: "claude", Profile: target.Name, Mode: "handoff"}, id, true); refused == nil || refused.err == nil || refused.err.Error() != want {
			t.Fatalf("%s session handoff refusal: %+v, want %q", engine, refused, want)
		}
		if _, err := e.s.fork(source.ID, forkRequest{CLI: target.Name, Mode: "handoff"}); err == nil || err.Error() != want {
			t.Fatalf("%s agent handoff error: %v, want %q", engine, err, want)
		}
	}
	if after, err := store.List(); err != nil || !slices.EqualFunc(before, after, func(a, b model.Manifest) bool { return a.ID == b.ID }) {
		t.Fatalf("refused handoff changed the manifests: before=%+v after=%+v err=%v", before, after, err)
	}
	if terms, err := e.s.PTY.List(); err != nil || len(terms) != 0 {
		t.Fatalf("refused handoff started a terminal: %+v, err=%v", terms, err)
	}
}
