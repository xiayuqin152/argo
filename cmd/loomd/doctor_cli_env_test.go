package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/clienv"
	"loom/internal/testisolate"
	"loom/internal/workspace"
)

func TestDoctorCLIEnvCheck(t *testing.T) {
	const token = "sk-ant-secret-value"
	t.Setenv("HOME", "/home/u")
	lost := &clienv.PathLoss{Tools: []string{"go", "gofmt"}, Missing: []string{"/usr/local/go/bin"}}
	for _, tc := range []struct {
		name        string
		rep         clienv.Report
		loginKnown  bool
		status      string
		words       []string
		notWords    []string
		wantRemedy  string
		wantNoFixer bool
	}{
		{name: "no settings file", rep: clienv.Report{}, status: "ok", words: []string{"没有找到 Claude Code 的 settings.json 或 Codex 的 config.toml"}},
		{name: "clean", rep: clienv.Report{Checked: 3}, status: "ok", words: []string{"检查了 3 个", "没有写成 $变量 或 ~ 的值"}},
		{name: "PATH with the literal $PATH",
			rep:        clienv.Report{Checked: 1, Files: []clienv.File{{Path: "/home/u/.claude/settings.json", Tool: "claude", Scope: "user", Keys: []string{"PATH", "TMPDIR"}, PATH: lost, Fixable: true}}},
			loginKnown: true, status: "warn",
			words:      []string{"~/.claude/settings.json（用户设置）的 PATH、TMPDIR", "不展开", "登录 shell 的 PATH 里 /usr/local/go/bin 不在其中", "go、gofmt 在 Claude 的 Bash 里找不到"},
			wantRemedy: "修复预览"},
		{name: "project files are not fixed",
			rep: clienv.Report{Checked: 5, Omitted: 2, Files: []clienv.File{
				{Path: "/w/a/.claude/settings.json", Tool: "claude", Scope: "project", Keys: []string{"FOO"}}, {Path: "/w/b/.claude/settings.json", Tool: "claude", Scope: "project", Keys: []string{"FOO"}},
				{Path: "/w/c/.claude/settings.json", Tool: "claude", Scope: "project", Keys: []string{"FOO"}}, {Path: "/w/d/.claude/settings.json", Tool: "claude", Scope: "project", Keys: []string{"FOO"}}}},
			loginKnown: true, status: "warn",
			words: []string{"（项目设置）的 FOO", "另有 3 个文件"}, notWords: []string{"/w/d/"}, wantRemedy: "绝对路径", wantNoFixer: true},
		{name: "login shell unreadable",
			rep:    clienv.Report{Checked: 1, Files: []clienv.File{{Path: "/home/u/.claude/settings.json", Tool: "claude", Scope: "user", Keys: []string{"PATH"}}}},
			status: "warn", words: []string{"没读到登录 shell 的环境，没有比对"}},
		{name: "a file Claude Code ignores",
			rep:    clienv.Report{Checked: 0, Unread: []clienv.Unread{{Path: "/home/u/.claude/settings.json", Tool: "claude", Reason: "不是有效的 JSON 对象，Claude Code 会整个忽略它"}}},
			status: "warn", words: []string{"~/.claude/settings.json 不是有效的 JSON 对象"}, wantRemedy: "JSON 语法", notWords: []string{"TOML"}},
		{name: "a Codex PATH with the literal $PATH",
			rep:        clienv.Report{Checked: 1, Files: []clienv.File{{Path: "/home/u/.codex/config.toml", Tool: "codex", Scope: "user", Keys: []string{"PATH"}, PATH: lost, Fixable: true}}},
			loginKnown: true, status: "warn",
			words:    []string{"Codex 不展开 shell_environment_policy.set 里的 $变量 和 ~", "~/.codex/config.toml（用户设置）的 PATH", "go、gofmt 在 Codex 的命令里找不到"},
			notWords: []string{"Claude"}, wantRemedy: "修复预览"},
		{name: "both CLIs share the three named files",
			rep: clienv.Report{Checked: 4, Files: []clienv.File{
				{Path: "/home/u/.claude/settings.json", Tool: "claude", Scope: "user", Keys: []string{"PATH"}, PATH: lost, Fixable: true},
				{Path: "/w/a/.claude/settings.json", Tool: "claude", Scope: "project", Keys: []string{"FOO"}},
				{Path: "/home/u/.codex/config.toml", Tool: "codex", Scope: "user", Keys: []string{"PATH"}, PATH: lost, Fixable: true},
				{Path: "/w/a/.codex/config.toml", Tool: "codex", Scope: "project", Keys: []string{"BAR"}}}},
			loginKnown: true, status: "warn",
			words:    []string{"Claude Code 不展开 env 里", "Codex 不展开 shell_environment_policy.set 里", "~/.codex/config.toml（用户设置）的 PATH", "另有 1 个文件", "在 Claude 的 Bash 里找不到", "在 Codex 的命令里找不到"},
			notWords: []string{"/w/a/.codex/"}, wantRemedy: "修复预览"},
		{name: "a Codex config that does not parse",
			rep:    clienv.Report{Unread: []clienv.Unread{{Path: "/home/u/.codex/config.toml", Tool: "codex", Reason: "不是有效的 TOML，Codex 读取时会报错退出"}}},
			status: "warn", words: []string{"~/.codex/config.toml 不是有效的 TOML"}, wantRemedy: "TOML 语法", notWords: []string{"JSON"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := doctorCLIEnv(tc.rep, tc.loginKnown)
			if c.ID != "cli-env" || c.Status != tc.status {
				t.Fatalf("check = %+v", c)
			}
			for _, w := range tc.words {
				if !strings.Contains(c.Detail, w) {
					t.Errorf("detail lacks %q: %s", w, c.Detail)
				}
			}
			for _, w := range tc.notWords {
				if strings.Contains(c.Detail, w) {
					t.Errorf("detail has %q: %s", w, c.Detail)
				}
			}
			if tc.wantRemedy != "" && !strings.Contains(c.Remedy, tc.wantRemedy) {
				t.Errorf("remedy = %q, want %q", c.Remedy, tc.wantRemedy)
			}
			if tc.wantNoFixer && strings.Contains(c.Remedy, "修复预览") {
				t.Errorf("a project file is never offered a fix: %q", c.Remedy)
			}
			if strings.Contains(c.Detail+c.Remedy, token) {
				t.Errorf("leaks a value: %+v", c)
			}
		})
	}
}

// cliEnvFixture is a private HOME with a Claude settings.json and a Codex
// config.toml whose PATH ends in a literal $PATH, a login shell that has a Go
// toolchain on its PATH, and one project of the workspace store with a
// project-level settings file.
type cliEnvFixture struct {
	home, settings, codex, goBin, project string
	login                                 func() ([]string, error)
}

func newCLIEnvFixture(t *testing.T) cliEnvFixture {
	t.Helper()
	home := setupTestHome(t)
	f := cliEnvFixture{home: home, settings: filepath.Join(home, ".claude", "settings.json"), codex: filepath.Join(home, ".codex", "config.toml"), goBin: filepath.Join(home, "sdk", "go", "bin"), project: filepath.Join(home, "repo")}
	for _, d := range []string{filepath.Dir(f.settings), filepath.Dir(f.codex), f.goBin, filepath.Join(f.project, ".claude")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(f.goBin, "go"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(f.settings, []byte("{\n  \"env\": {\n    \"ANTHROPIC_AUTH_TOKEN\": \"sk-ant-secret-value\",\n    \"PATH\": \""+home+"/.local/bin:$PATH\"\n  }\n}\n"), 0o600)
	os.WriteFile(f.codex, []byte("model = \"gpt-5\"\nexperimental_bearer_token = \"sk-codex-secret-value\"\n\n[shell_environment_policy]\ninherit = \"all\"\nset = { PATH = \""+home+"/.local/bin:$PATH\" }\n"), 0o600)
	os.WriteFile(filepath.Join(f.project, ".claude", "settings.local.json"), []byte(`{"env": {"CACHE": "~/cache"}}`), 0o644)
	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateProject("repo", f.project); err != nil {
		t.Fatal(err)
	}
	f.login = func() ([]string, error) {
		return []string{"HOME=" + home, "PATH=" + testisolate.Path(f.goBin)}, nil
	}
	return f
}

func TestCLIEnvInputCollectsHomesAndProjects(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIEnvFixture(t)
	bin := filepath.Join(f.home, ".local", "bin") // where Argo finds a profile command that is not on PATH
	own, declared := filepath.Join(f.home, ".claude-wrap"), filepath.Join(f.home, "declared-home")
	for _, d := range []string{bin, own, declared} {
		os.MkdirAll(d, 0o755)
	}
	// A wrapper that exports its own CLAUDE_CONFIG_DIR (the home a script names
	// is a home Claude Code reads), a profile that declares native_home, and a
	// codex profile with its own native_home, which is a Codex home and not a
	// Claude one; a wrapper of codex that exports its own CODEX_HOME.
	os.WriteFile(filepath.Join(bin, "wrapcx"), []byte("#!/bin/sh\nexport CODEX_HOME=\"$HOME/.codex-wrap\"\nexec codex \"$@\"\n"), 0o755)
	os.MkdirAll(filepath.Join(f.home, ".codex-wrap"), 0o755)
	os.WriteFile(filepath.Join(bin, "wrapcc"), []byte("#!/bin/sh\nexport CLAUDE_CONFIG_DIR=\"$HOME/.claude-wrap\"\nexec claude \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "plaincc"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "cx"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	cfg := `{"profiles":[{"command":"wrapcc","name":"wrap","engine":"claude"},{"command":"plaincc","name":"decl","engine":"claude","native_home":"` + declared + `"},{"command":"cx","name":"cx","engine":"codex","native_home":"` + f.home + `/codex-home"},{"command":"wrapcx","name":"wrapx","engine":"codex"}]}`
	os.MkdirAll(filepath.Join(f.home, "c", "loom"), 0o700)
	os.WriteFile(filepath.Join(f.home, "c", "loom", "config.json"), []byte(cfg), 0o600)

	in := cliEnvInput(true, f.login)
	want := []string{filepath.Join(f.home, ".claude"), declared, own}
	got := slices.Clone(in.ClaudeHomes)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("claude homes = %v, want %v", in.ClaudeHomes, want)
	}
	wantCodex := []string{filepath.Join(f.home, ".codex"), filepath.Join(f.home, "codex-home"), filepath.Join(f.home, ".codex-wrap")}
	gotCodex := slices.Clone(in.CodexHomes)
	slices.Sort(gotCodex)
	slices.Sort(wantCodex)
	if !slices.Equal(gotCodex, wantCodex) {
		t.Fatalf("codex homes = %v, want %v", in.CodexHomes, wantCodex)
	}
	if !slices.Contains(in.ProjectDirs, f.project) {
		t.Fatalf("project dirs = %v", in.ProjectDirs)
	}
	if in.Login == nil {
		t.Fatal("the login shell's environment was not passed on")
	}

	// The login shell's CLAUDE_CONFIG_DIR is what a terminal's claude reads.
	custom := filepath.Join(f.home, "custom-claude")
	customCodex := filepath.Join(f.home, "custom-codex")
	in = cliEnvInput(true, func() ([]string, error) {
		return []string{"HOME=" + f.home, "CLAUDE_CONFIG_DIR=" + custom, "CODEX_HOME=" + customCodex}, nil
	})
	if in.ClaudeHomes[0] != custom || in.CodexHomes[0] != customCodex {
		t.Fatalf("default homes = %s, %s, want the login shell's %s, %s", in.ClaudeHomes[0], in.CodexHomes[0], custom, customCodex)
	}
	// An unreadable login shell leaves Login nil: nothing is compared or fixed.
	in = cliEnvInput(true, func() ([]string, error) { return nil, os.ErrDeadlineExceeded })
	if in.Login != nil || in.ClaudeHomes[0] != filepath.Join(f.home, ".claude") || in.CodexHomes[0] != filepath.Join(f.home, ".codex") {
		t.Fatalf("no login shell: %+v", in)
	}
}

func cliEnvCall(t *testing.T, mux http.Handler, method, path string, body any) (int, map[string]any, string) {
	t.Helper()
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest(method, path, nil)
	} else {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

func TestCLIEnvRoutesPreviewAndFix(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newCLIEnvFixture(t)
	mux := http.NewServeMux()
	registerCLIEnv(mux, f.login)
	original, _ := os.ReadFile(f.settings)

	status, rep, raw := cliEnvCall(t, mux, "GET", "/api/doctor/cli-env", nil)
	files, _ := rep["files"].([]any)
	if status != 200 || len(files) != 3 || strings.Contains(raw, "sk-ant-secret-value") || strings.Contains(raw, "sk-codex-secret-value") {
		t.Fatalf("scan: %d %s", status, raw)
	}
	first := files[0].(map[string]any)
	if first["path"] != f.settings || first["tool"] != "claude" || first["scope"] != "user" || first["fixable"] != true {
		t.Fatalf("user file first and fixable: %v", first)
	}
	if second := files[1].(map[string]any); second["path"] != f.codex || second["tool"] != "codex" || second["scope"] != "user" || second["fixable"] != true {
		t.Fatalf("the Codex user file is reported and fixable too: %v", second)
	}
	if third := files[2].(map[string]any); third["scope"] != "project" || third["fixable"] != false {
		t.Fatalf("project file is reported, not fixable: %v", third)
	}

	// Only the user's own settings.json is fixable, whatever path is asked for.
	projectFile := filepath.Join(f.project, ".claude", "settings.local.json")
	for _, file := range []string{projectFile, "/etc/passwd", filepath.Join(f.home, ".claude", "..", "..", "etc", "x")} {
		if status, _, raw := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/preview", map[string]string{"file": file}); status != 400 {
			t.Fatalf("preview %s: %d %s", file, status, raw)
		}
		if status, _, raw := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/fix", map[string]string{"file": file, "revision": "x"}); status != 400 {
			t.Fatalf("fix %s: %d %s", file, status, raw)
		}
	}
	if status, _, _ := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/preview", nil); status != 400 {
		t.Fatalf("empty body: %d", status)
	}

	status, preview, raw := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/preview", map[string]string{"file": f.settings})
	if status != 200 || preview["key"] != "PATH" || !strings.Contains(raw, f.goBin) || strings.Contains(raw, "sk-ant-secret-value") {
		t.Fatalf("preview: %d %s", status, raw)
	}
	if now, _ := os.ReadFile(f.settings); !bytes.Equal(now, original) {
		t.Fatal("a preview wrote the file")
	}
	revision, _ := preview["revision"].(string)

	if status, body, raw := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/fix", map[string]string{"file": f.settings, "revision": "stale"}); status != 409 || body["code"] == nil && !strings.Contains(raw, "预览") {
		t.Fatalf("stale revision: %d %s", status, raw)
	}
	if now, _ := os.ReadFile(f.settings); !bytes.Equal(now, original) {
		t.Fatal("a stale confirmation wrote the file")
	}

	status, res, raw := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/fix", map[string]string{"file": f.settings, "revision": revision})
	if status != 200 || res["backup"] != f.settings+".bak" {
		t.Fatalf("fix: %d %s", status, raw)
	}
	now, _ := os.ReadFile(f.settings)
	want := strings.Replace(string(original), ":$PATH\"", ":"+testisolate.Path(f.goBin)+"\"", 1)
	if string(now) != want {
		t.Fatalf("settings after the fix:\n%s\nwant:\n%s", now, want)
	}
	if bak, _ := os.ReadFile(f.settings + ".bak"); !bytes.Equal(bak, original) {
		t.Fatalf("backup differs from the original: %s", bak)
	}
	// Fixed: the scan no longer lists the user file, and a second fix has nothing to do.
	_, rep, _ = cliEnvCall(t, mux, "GET", "/api/doctor/cli-env", nil)
	if files, _ := rep["files"].([]any); len(files) != 2 || files[0].(map[string]any)["tool"] != "codex" || files[1].(map[string]any)["scope"] != "project" {
		t.Fatalf("scan after the fix: %v", rep)
	}
	if status, _, _ := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/preview", map[string]string{"file": f.settings}); status != 400 {
		t.Fatalf("nothing left to fix: %d", status)
	}

	// The Codex config.toml goes through the same preview, confirmation and backup.
	codexOriginal, _ := os.ReadFile(f.codex)
	status, preview, raw = cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/preview", map[string]string{"file": f.codex})
	if status != 200 || preview["tool"] != "codex" || preview["key"] != "PATH" || !strings.Contains(raw, f.goBin) || strings.Contains(raw, "sk-codex-secret-value") {
		t.Fatalf("codex preview: %d %s", status, raw)
	}
	if now, _ := os.ReadFile(f.codex); !bytes.Equal(now, codexOriginal) {
		t.Fatal("a preview wrote config.toml")
	}
	revision, _ = preview["revision"].(string)
	if status, _, raw := cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/fix", map[string]string{"file": f.codex, "revision": "stale"}); status != 409 {
		t.Fatalf("codex stale revision: %d %s", status, raw)
	}
	status, res, raw = cliEnvCall(t, mux, "POST", "/api/doctor/cli-env/fix", map[string]string{"file": f.codex, "revision": revision})
	if status != 200 || res["backup"] != f.codex+".bak" {
		t.Fatalf("codex fix: %d %s", status, raw)
	}
	now, _ = os.ReadFile(f.codex)
	if want := strings.Replace(string(codexOriginal), ":$PATH\"", ":"+testisolate.Path(f.goBin)+"\"", 1); string(now) != want {
		t.Fatalf("config.toml after the fix:\n%s\nwant:\n%s", now, want)
	}
	if bak, _ := os.ReadFile(f.codex + ".bak"); !bytes.Equal(bak, codexOriginal) {
		t.Fatalf("codex backup differs from the original: %s", bak)
	}
	_, rep, _ = cliEnvCall(t, mux, "GET", "/api/doctor/cli-env", nil)
	if files, _ := rep["files"].([]any); len(files) != 1 || files[0].(map[string]any)["scope"] != "project" {
		t.Fatalf("scan after both fixes: %v", rep)
	}
}

// Each host checks the files of its own HOME: the Mac reads a remote host's
// check through that host's /api/doctor, which runs in that host's loomd.
func TestCLIEnvFollowsTheHostsOwnHome(t *testing.T) {
	if isolate(t) {
		return
	}
	a := newCLIEnvFixture(t)
	scan := func() clienv.Report {
		in := cliEnvInput(true, a.login)
		return clienv.Scan(in)
	}
	if rep := scan(); len(rep.Files) == 0 || rep.Files[0].Path != a.settings {
		t.Fatalf("host A: %+v", rep)
	}
	b := t.TempDir() // host B: another HOME with a clean settings.json
	os.MkdirAll(filepath.Join(b, ".claude"), 0o755)
	os.WriteFile(filepath.Join(b, ".claude", "settings.json"), []byte(`{"env": {"PATH": "/usr/bin"}}`), 0o600)
	t.Setenv("HOME", b)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(b, "c"))
	rep := clienv.Scan(cliEnvInput(true, func() ([]string, error) { return []string{"HOME=" + b, "PATH=/usr/bin"}, nil }))
	if len(rep.Files) != 0 || rep.Checked != 1 {
		t.Fatalf("host B reads its own clean file, not host A's: %+v", rep)
	}
}
