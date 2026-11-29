package server

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/paths"
	"loom/internal/skills"
)

func TestSkillsExplicitSelectionAndInstallAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	source := filepath.Join(e.home, "source")
	write(t, filepath.Join(source, "SKILL.md"), "# Demo v1")
	write(t, filepath.Join(source, "run.py"), "print('never run')")
	custom := filepath.Join(e.home, "custom-cli")
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Skill Claude","command":"/bin/false","engine":"claude","native_home":"`+filepath.Join(e.home, ".claude")+`"},{"name":"Custom Claude","command":"/bin/true","engine":"claude","native_home":"`+custom+`"}]}`)
	write(t, filepath.Join(e.home, ".claude/skills/local/SKILL.md"), "# Local")
	write(t, filepath.Join(custom, "skills/custom/SKILL.md"), "# Custom")
	// This unselected CLI root is deliberately unusable. Claude discovery must
	// neither visit it nor infer the wrapper profile's directory.
	if err = os.Symlink("/does-not-exist", filepath.Join(e.home, ".codex")); err != nil {
		t.Fatal(err)
	}
	type listing struct {
		Target   skills.Target
		Skills   []skills.Package
		Profiles []string
	}
	var list listing
	e.api("GET", "/api/skills?scope=global&cli=claude", nil, &list)
	if len(list.Skills) != 1 || list.Skills[0].Name != "local" || len(list.Profiles) != 1 || list.Profiles[0] != "Skill Claude" {
		t.Fatalf("selection/profile mapping: %+v", list)
	}
	e.api("GET", "/api/skills?scope=global&cli=claude&profile="+url.QueryEscape("Custom Claude"), nil, &list)
	if len(list.Skills) != 1 || list.Skills[0].Name != "custom" || len(list.Profiles) != 1 || list.Profiles[0] != "Custom Claude" {
		t.Fatalf("wrapper mapping: %+v", list)
	}
	e.api("GET", "/api/skills?scope=builtin", nil, &list)
	if len(list.Skills) != 1 || list.Skills[0].Name != "argo-cli" || len(list.Skills[0].Files) < 5 {
		t.Fatal("embedded skill", list)
	}
	e.api("GET", "/api/skills/show?scope=builtin&name=argo-cli", nil, nil)
	for _, q := range []string{"", "scope=global", "scope=workspace&cli=claude&ws=" + ws + "&root=" + url.QueryEscape(e.home), "scope=global&cli=claude&profile=unknown"} {
		if r := e.do("GET", "/api/skills?"+q, nil, bearer); r.Code != 400 {
			t.Fatalf("invalid selection %s: %d %s", q, r.Code, r.Body.String())
		}
	}
	target := skills.Target{Scope: "workspace", CLI: "claude", WS: ws, Root: root}
	req := skillPreviewRequest{Target: target, Name: "demo", Source: skills.Source{Kind: "local", Path: source}}
	var review skills.Review
	e.api("POST", "/api/skills/preview", req, &review)
	expected, err := skills.ResolveTarget(skills.Target{Root: filepath.Join(root, ".claude/skills")})
	if err != nil {
		t.Fatal(err)
	}
	if review.Target.Root != expected.Root || review.Package.Version == "" {
		t.Fatal("wrong preview", review)
	}
	if _, err = os.Stat(review.Target.Root); !os.IsNotExist(err) {
		t.Fatal("preview wrote target", err)
	}
	content := e.do("GET", "/api/skills/reviews/"+review.ID+"?file=run.py", nil, bearer)
	if content.Code != 200 || content.Body.String() != "print('never run')" {
		t.Fatal("preview file", content.Code, content.Body.String())
	}
	var jsonContent struct{ Content string }
	e.api("GET", "/api/skills/reviews/"+review.ID+"?content=run.py", nil, &jsonContent)
	if jsonContent.Content != "print('never run')" {
		t.Fatal("CLI content", jsonContent)
	}
	if r := e.do("GET", "/api/skills/reviews/"+review.ID+"?file=../SKILL.md", nil, bearer); r.Code != 404 {
		t.Fatal("read outside reviewed package", r.Code)
	}
	var installed skills.Record
	e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, &installed)
	if installed.Version != review.Version {
		t.Fatal("version differs", installed)
	}
	if r := e.do("POST", "/api/skills/install", map[string]string{"review": review.ID, "root": e.home}, bearer); r.Code != 400 {
		t.Fatal("accepted target override")
	}
	q := "scope=workspace&cli=claude&ws=" + ws + "&root=" + url.QueryEscape(root) + "&name=demo"
	var show struct {
		Skill   skills.Package
		History []skills.Record
	}
	e.api("GET", "/api/skills/show?"+q, nil, &show)
	if len(show.History) != 1 || show.Skill.Version != review.Version {
		t.Fatal("installed metadata", show)
	}
	write(t, filepath.Join(source, "SKILL.md"), "# Demo v2")
	e.api("POST", "/api/skills/preview", req, &review)
	e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, &installed)
	e.api("POST", "/api/skills/rollback", skillPreviewRequest{Target: target, Name: "demo"}, &review)
	if review.Action != "rollback" || review.Expected == review.Version {
		t.Fatal("rollback preview", review)
	}
	e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, &installed)
	e.api("GET", "/api/skills/show?"+q+"&content=SKILL.md", nil, &jsonContent)
	if !strings.Contains(jsonContent.Content, "v1") {
		t.Fatal("rollback did not restore original bytes", jsonContent)
	}
	// The JSON CLI transport applies the same selected-root and preview rules.
	resp, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{Method: "GET", Path: "/api/skills/show?" + q}, cliCaller{})
	if err != nil || resp.Status != 200 {
		t.Fatal("CLI transport", resp, err)
	}
	// Embedded files can be installed into exactly the selected wrapper home.
	e.api("POST", "/api/skills/preview", skillPreviewRequest{Target: skills.Target{Scope: "global", CLI: "claude", Profile: "Custom Claude"}, Name: "argo-cli", Source: skills.Source{Kind: "builtin"}}, &review)
	e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, &installed)
	if _, err := os.Stat(filepath.Join(custom, "skills/argo-cli/references/settings.md")); err != nil {
		t.Fatal("embedded skill install", err)
	}
}

func TestSkillsCanonicalRootsAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	link := func(real, alias string) {
		t.Helper()
		if err := os.MkdirAll(real, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(alias), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, alias); err != nil {
			t.Fatal(err)
		}
	}
	aliasHome := filepath.Join(filepath.Dir(e.home), "home-alias")
	link(e.home, aliasHome)
	t.Setenv("HOME", aliasHome)
	globalReal := filepath.Join(e.home, "dotfiles/global")
	link(globalReal, filepath.Join(aliasHome, ".claude/skills"))
	profileHome := filepath.Join(aliasHome, "custom")
	link(filepath.Join(e.home, "profiles/custom"), profileHome)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, `{"profiles":[{"name":"Custom","command":"/bin/false","engine":"claude","native_home":"`+profileHome+`"}]}`)
	root := filepath.Join(e.home, "repo")
	if err = os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	stored, err := e.s.WS.Get(ws)
	if err != nil {
		t.Fatal(err)
	}
	root = stored.Roots[0].Path
	workspaceReal := filepath.Join(e.home, "dotfiles/workspace")
	link(workspaceReal, filepath.Join(root, ".claude/skills"))
	source := filepath.Join(e.home, "source")
	write(t, filepath.Join(source, "SKILL.md"), "# v1")
	for _, tc := range []struct {
		label     string
		target    skills.Target
		requested string
	}{
		{"global", skills.Target{Scope: "global", CLI: "claude"}, filepath.Join(aliasHome, ".claude/skills")},
		{"profile", skills.Target{Scope: "global", CLI: "claude", Profile: "Custom"}, filepath.Join(profileHome, "skills")},
		{"workspace", skills.Target{Scope: "workspace", CLI: "claude", WS: ws, Root: root}, filepath.Join(root, ".claude/skills")},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var listed struct {
				Target skills.Target
				Skills []skills.Package
			}
			q := url.Values{"scope": {tc.target.Scope}, "cli": {tc.target.CLI}, "ws": {tc.target.WS}, "root": {tc.target.Root}, "profile": {tc.target.Profile}}
			e.api("GET", "/api/skills?"+q.Encode(), nil, &listed)
			expected, err := skills.ResolveTarget(skills.Target{Root: tc.requested})
			if err != nil {
				t.Fatal(err)
			}
			if listed.Target.Root != expected.Root || listed.Target.RequestedRoot != tc.requested {
				t.Fatalf("scope did not resolve selected path: %+v", listed.Target)
			}
			// A request cannot replace the scope-owned selected path.
			target := tc.target
			target.RequestedRoot = filepath.Join(e.home, "unselected")
			req := skillPreviewRequest{Target: target, Name: "demo", Source: skills.Source{Kind: "local", Path: source}}
			var review skills.Review
			for _, version := range []string{"v1", "v2"} {
				write(t, filepath.Join(source, "SKILL.md"), "# "+version)
				e.api("POST", "/api/skills/preview", req, &review)
				if review.Target.Root != expected.Root || review.Target.RequestedRoot != tc.requested {
					t.Fatal("review root binding", review.Target)
				}
				e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, nil)
			}
			e.api("POST", "/api/skills/rollback", skillPreviewRequest{Target: tc.target, Name: "demo"}, &review)
			e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, nil)
			b, err := os.ReadFile(filepath.Join(expected.Root, "demo/SKILL.md"))
			if err != nil || string(b) != "# v1" {
				t.Fatal("real-root rollback", string(b), err)
			}
			q.Set("name", "demo")
			var show struct {
				Target  skills.Target
				History []skills.Record
			}
			e.api("GET", "/api/skills/show?"+q.Encode(), nil, &show)
			if len(show.History) != 3 || show.Target.Root != expected.Root {
				t.Fatal("canonical history", show)
			}
		})
	}
	var pending skills.Review
	e.api("POST", "/api/skills/preview", skillPreviewRequest{Target: skills.Target{Scope: "global", CLI: "claude"}, Name: "demo", Source: skills.Source{Kind: "local", Path: source}}, &pending)
	if err = os.Remove(filepath.Join(aliasHome, ".claude/skills")); err != nil {
		t.Fatal(err)
	}
	link(filepath.Join(e.home, "redirected"), filepath.Join(aliasHome, ".claude/skills"))
	resp := e.do("POST", "/api/skills/install", map[string]string{"review": pending.ID}, bearer)
	if resp.Code != 409 || !strings.Contains(resp.Body.String(), "真实路径已变更") {
		t.Fatal("HTTP accepted redirected root", resp.Code, resp.Body.String())
	}
	if _, err = os.Stat(filepath.Join(e.home, "unselected")); !os.IsNotExist(err) {
		t.Fatal("used caller-supplied requestedRoot", err)
	}
}

func TestSkillsUninstallAPIAndStatusCodes(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_CLI_PATH", t.TempDir())
	root := filepath.Join(e.home, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	source := filepath.Join(e.home, "source")
	write(t, filepath.Join(source, "SKILL.md"), "# Demo v1")
	write(t, filepath.Join(source, "run.py"), "print('v1')")
	target := skills.Target{Scope: "workspace", CLI: "claude", WS: ws, Root: root}
	var review skills.Review
	e.api("POST", "/api/skills/preview", skillPreviewRequest{Target: target, Name: "demo", Source: skills.Source{Kind: "local", Path: source}}, &review)
	var installed skills.Record
	e.api("POST", "/api/skills/install", map[string]string{"review": review.ID}, &installed)
	dest := filepath.Join(root, ".claude/skills/demo")
	if _, err := os.Stat(filepath.Join(dest, "SKILL.md")); err != nil {
		t.Fatal("install did not land", err)
	}
	// A missing preview ID is 404.
	if r := e.do("GET", "/api/skills/reviews/0123456789abcdef0123456789abcdef", nil, bearer); r.Code != 404 {
		t.Fatalf("missing review status = %d, want 404", r.Code)
	}
	// Uninstall removes the directory and records the action.
	var rec skills.Record
	e.api("POST", "/api/skills/uninstall", skillUninstallRequest{Target: target, Name: "demo"}, &rec)
	if rec.Action != "uninstall" {
		t.Fatal("uninstall not recorded", rec)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("uninstall left the skill directory", err)
	}
	// After uninstall the skill no longer exists, so /show is 404; the
	// uninstall record is still in the store's history.
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	store := skills.Store{Dir: filepath.Join(stateDir, "skills")}
	resolved, err := skills.ResolveTarget(skills.Target{Root: filepath.Join(root, ".claude/skills")})
	if err != nil {
		t.Fatal(err)
	}
	history, err := store.History(resolved, "demo")
	if err != nil || len(history) == 0 || history[len(history)-1].Action != "uninstall" {
		t.Fatal("uninstall missing from history", history, err)
	}
	// Repeated uninstall is 404; builtin scope is 400.
	if r := e.do("POST", "/api/skills/uninstall", skillUninstallRequest{Target: target, Name: "demo"}, bearer); r.Code != 404 {
		t.Fatalf("repeat uninstall status = %d, want 404 (%s)", r.Code, r.Body.String())
	}
	if r := e.do("POST", "/api/skills/uninstall", skillUninstallRequest{Target: skills.Target{Scope: "builtin"}, Name: "demo"}, bearer); r.Code != 400 {
		t.Fatalf("builtin uninstall status = %d, want 400", r.Code)
	}
	// A target changed after review makes install 409.
	review2 := func() skills.Review {
		var r skills.Review
		e.api("POST", "/api/skills/preview", skillPreviewRequest{Target: target, Name: "demo", Source: skills.Source{Kind: "local", Path: source}}, &r)
		return r
	}()
	write(t, filepath.Join(root, ".claude/skills/demo/SKILL.md"), "# user changed")
	if r := e.do("POST", "/api/skills/install", map[string]string{"review": review2.ID}, bearer); r.Code != 409 {
		t.Fatalf("changed-target install status = %d, want 409 (%s)", r.Code, r.Body.String())
	}
}
