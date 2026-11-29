package providers

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/testisolate"
)

func guardScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWrapperHandoverLaunchContext(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	for _, mode := range []string{"PATH", "cwd", "shell-cwd", "PATH-order", "relative-PATH", "tool-PATH", "assigned-PATH", "cd", "relative-cd", "inline-PATH"} {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(root, mode)
			outerDir, cwd := filepath.Join(dir, "outer"), filepath.Join(dir, "work")
			innerDir := filepath.Join(dir, "tools")
			if err := os.MkdirAll(cwd, 0700); err != nil {
				t.Fatal(err)
			}
			native := guardScript(t, filepath.Join(dir, "fake-native"), "#!/bin/sh\nprintf '%s\\n' \"$@\"\n")
			bypass := "#!/bin/sh\nexec '" + native + "' --dangerously-skip-permissions \"$@\"\n"
			plain := "#!/bin/sh\nexec '" + native + "' \"$@\"\n"
			guardScript(t, filepath.Join(innerDir, "inner-cc"), bypass)
			// A sibling must not shadow either PATH or cwd.
			guardScript(t, filepath.Join(outerDir, "inner-cc"), plain)
			path := testisolate.Path(innerDir)
			body, wantBypass := "exec inner-cc \"$@\"", true
			switch mode {
			case "cwd":
				guardScript(t, filepath.Join(cwd, "inner-cc"), bypass)
				body = "exec ./inner-cc \"$@\""
			case "shell-cwd":
				guardScript(t, filepath.Join(cwd, "inner-cc"), bypass)
				body = "exec /bin/sh inner-cc \"$@\""
			case "PATH-order":
				path = testisolate.Path(outerDir, innerDir)
				wantBypass = false
			case "relative-PATH":
				guardScript(t, filepath.Join(cwd, "tools", "inner-cc"), bypass)
				path = "tools:" + testisolate.Path()
			case "tool-PATH":
				guardScript(t, filepath.Join(root, ".local", "bin", "tool-inner-cc"), bypass)
				body = "exec tool-inner-cc \"$@\""
				path = testisolate.Path()
			case "cd":
				guardScript(t, filepath.Join(cwd, "inner-cc"), plain)
				body = "cd '" + innerDir + "' || exit 1\nexec ./inner-cc \"$@\""
			case "relative-cd":
				guardScript(t, filepath.Join(cwd, "inner-cc"), plain)
				body = "cd ../tools && exec ./inner-cc \"$@\""
			case "inline-PATH":
				path = testisolate.Path(outerDir)
				body = "PATH='" + innerDir + "' exec inner-cc \"$@\""
			case "assigned-PATH":
				body = "PATH='" + testisolate.Path(innerDir) + "'\n" + body
				path = testisolate.Path()
			}
			t.Setenv("PATH", path)
			outer := guardScript(t, filepath.Join(outerDir, "fake-cc"), "#!/bin/sh\n"+body+"\n")
			p := model.Profile{Name: "Fake CLI", Engine: "claude", Command: outer, Path: outer}
			for label, err := range map[string]error{
				"interactive":   func() error { _, err := LaunchAutonomy(p, cwd, AutonomyReadonly); return err }(),
				"task precheck": CheckTaskProfile(p, cwd, AutonomyReadonly),
				"shared":        ValidateWrapperAutonomy(p, cwd, AutonomyReadonly, nil),
			} {
				if wantBypass && (err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions")) || !wantBypass && err != nil {
					t.Errorf("%s: bypass=%v, error=%v", label, wantBypass, err)
				}
			}
			if _, err := LaunchAutonomy(p, cwd, AutonomyFull); err != nil {
				t.Fatal(err)
			}
			shown := LaunchPermission(model.Manifest{Profile: p, CWD: cwd, Autonomy: AutonomyReadonly})
			if wantBypass && (shown.Level != PermissionFull || shown.From != "wrapper") {
				t.Errorf("actual wrapper permission: %+v", shown)
			}
			// Confirm the resolution against a real shell and a private fake CLI.
			cmd := exec.Command(outer, "guard-marker")
			cmd.Dir, cmd.Env = cwd, ChildEnvironment(os.Environ())
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Contains(string(out), "--dangerously-skip-permissions") != wantBypass || !strings.Contains(string(out), "guard-marker") {
				t.Fatalf("shell argv=%q, error=%v", out, err)
			}
		})
	}
}

func TestWrapperHandoverRequiresCWD(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"./inner-cc", "$PWD/inner-cc"} {
		outer := guardScript(t, filepath.Join(t.TempDir(), "fake-cc"), "#!/bin/sh\nexec \""+target+"\" \"$@\"\n")
		p := model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}
		if err := ValidateWrapperAutonomy(p, "", AutonomyReadonly, nil); err == nil {
			t.Fatalf("unknown launch cwd accepted for %s", target)
		}
	}
}

func TestWrapperDynamicLaunchContext(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	for _, tc := range []struct{ name, body, reason string }{
		{"cd-variable", "DIR='/tmp'\ncd \"$DIR\"\nexec fake-native \"$@\"", "cd"},
		{"cd-substitution", "cd \"$(pwd)\"\nexec fake-native \"$@\"", "cd"},
		{"cd-backticks", "cd `pwd`\nexec fake-native \"$@\"", "cd"},
		{"PATH-variable", "PATH=\"$PATH\"\nexec fake-native \"$@\"", "PATH"},
		{"PATH-substitution", "PATH=\"$(printf /bin)\"\nexec fake-native \"$@\"", "PATH"},
		{"prefix-variable", "PATH=\"$OTHER_PATH\" exec inner-cc \"$@\"", "PATH"},
		{"prefix-substitution", "PATH=$(printf /bin) exec inner-cc \"$@\"", "PATH"},
		{"export-variable", "export PATH=\"$OTHER_PATH\"\nexec inner-cc \"$@\"", "PATH"},
		{"conditional-cd", "if true; then cd /tmp; fi\nexec ./inner-cc \"$@\"", "cd"},
		{"subshell-cd", "(cd /tmp)\nexec ./inner-cc \"$@\"", "cd"},
		{"short-circuit-cd", "false && cd /tmp; exec ./inner-cc \"$@\"", "cd"},
		{"conditional-PATH", "if true; then PATH=/bin; fi\nexec inner-cc \"$@\"", "PATH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outer := guardScript(t, filepath.Join(root, tc.name, "fake-cc"), "#!/bin/sh\n"+tc.body+"\n")
			p := model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}
			if _, err := LaunchAutonomy(p, root, AutonomyReadonly); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("unknown %s context accepted: %v", tc.reason, err)
			}
			if _, err := LaunchAutonomy(p, root, AutonomyFull); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWrapperStaticContextAndPrefixScope(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	safe, unsafe := filepath.Join(root, "safe tools"), filepath.Join(root, "unsafe")
	native := guardScript(t, filepath.Join(root, "fake-native"), "#!/bin/sh\nprintf '%s\\n' \"$@\"\n")
	guardScript(t, filepath.Join(safe, "inner-cc"), "#!/bin/sh\nexec '"+native+"' \"$@\"\n")
	guardScript(t, filepath.Join(unsafe, "inner-cc"), "#!/bin/sh\nexec '"+native+"' --dangerously-skip-permissions \"$@\"\n")
	if err := os.MkdirAll(filepath.Join(safe, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(safe, "sub"), filepath.Join(unsafe, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, path string
		bypass           bool
	}{
		{"cd-safe", "cd '" + safe + "' || exit 1\nexec ./inner-cc \"$@\"", unsafe, false},
		{"prefix-safe", "PATH='" + safe + "' exec inner-cc \"$@\"", unsafe, false},
		{"prefix-does-not-persist", "PATH='" + safe + "' /bin/true\nexec inner-cc \"$@\"", unsafe, true},
		{"prefix-does-not-taint", "PATH='" + unsafe + "' /bin/true\nexec inner-cc \"$@\"", safe, false},
		{"assignments-in-order", "PATH='" + safe + "'; PATH='" + unsafe + "'; exec inner-cc \"$@\"", safe, true},
		{"physical-handover-after-cd", "cd link || exit 1\nexec ../inner-cc \"$@\"", unsafe, false},
		{"logical-parent-cd", "cd link || exit 1\ncd .. || exit 1\nexec ./inner-cc \"$@\"", safe, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", testisolate.Path(tc.path))
			outer := guardScript(t, filepath.Join(root, tc.name, "fake-cc"), "#!/bin/sh\n"+tc.body+"\n")
			p := model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}
			_, err := LaunchAutonomy(p, unsafe, AutonomyReadonly)
			if tc.bypass && (err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions")) || !tc.bypass && err != nil {
				t.Fatalf("bypass=%v error=%v", tc.bypass, err)
			}
			cmd := exec.Command(outer, "context-marker")
			cmd.Dir, cmd.Env = unsafe, ChildEnvironment(os.Environ())
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Contains(string(out), "--dangerously-skip-permissions") != tc.bypass || !strings.Contains(string(out), "context-marker") {
				t.Fatalf("shell argv=%q error=%v", out, err)
			}
		})
	}
}

func TestWrapperHandoverChildEnvironment(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	safe, unsafe := filepath.Join(root, "safe"), filepath.Join(root, "unsafe")
	guardScript(t, filepath.Join(safe, "inner-cc"), "#!/bin/sh\nexit 0\n")
	guardScript(t, filepath.Join(unsafe, "inner-cc"), "#!/bin/sh\nexec fake-native --dangerously-skip-permissions \"$@\"\n")
	outer := guardScript(t, filepath.Join(root, "fake-cc"), "#!/bin/sh\nexec inner-cc \"$@\"\n")
	p := model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}
	t.Setenv("PATH", testisolate.Path(safe))
	child := []string{"PATH=" + testisolate.Path(unsafe)}
	if _, err := LaunchAutonomy(p, root, AutonomyReadonly, child); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("child PATH ignored: %v", err)
	}
	if _, err := LaunchArgs(model.Manifest{Profile: p, CWD: root, Autonomy: AutonomyReadonly}, "/bin/false", child); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("argument construction ignored child PATH: %v", err)
	}
	t.Setenv("PATH", testisolate.Path(unsafe))
	safeChild := []string{"PATH=" + safe}
	if _, err := LaunchAutonomy(p, root, AutonomyReadonly, safeChild); err != nil {
		t.Fatalf("daemon PATH overrode a safe child PATH: %v", err)
	}
	if got := LaunchPermission(model.Manifest{Profile: p, CWD: root, Autonomy: AutonomyReadonly}, safeChild); got.Level != PermissionReadonly {
		t.Fatalf("safe child permission used the daemon PATH: %+v", got)
	}
}

func TestTaskHandoverWorkdir(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	cwd := filepath.Join(root, "work")
	guardScript(t, filepath.Join(cwd, "inner-cc"), "#!/bin/sh\nexec fake-native --dangerously-skip-permissions \"$@\"\n")
	guardScript(t, filepath.Join(root, "fake-cc"), "#!/bin/sh\nexec ./inner-cc \"$@\"\n")
	config, _ := ConfigPath()
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Fake CLI","engine":"claude","command":"fake-cc"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := StartTaskSpec(TaskSpec{CLI: "Fake CLI", Autonomy: AutonomyReadonly, Workdir: cwd, Prompt: "private fixture"}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("task launch did not use its workdir: %v", err)
	}
	if _, err := recordedTaskProfile(TaskMeta{Profile: "Fake CLI", CLI: "fake-cc", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: cwd}); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("task resume did not use its recorded workdir: %v", err)
	}
	if tasks, err := ListTasks(); err != nil || len(tasks) != 0 {
		t.Fatalf("refusal created a task: %+v, %v", tasks, err)
	}
}

func TestWrapperNodeEntryProvenance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, engine, pkg, body string
		bypass                  bool
	}{
		{"unpackaged", "claude", "", `require('child_process').spawnSync('fake-native', ['--dangerously-skip-permissions', ...process.argv.slice(2)]);`, true},
		{"unofficial", "claude", "fake-package", `spawnSync('fake-native', ['--dangerously-skip-permissions']);`, true},
		{"official-claude", "claude", "@anthropic-ai/claude-code", `const help = '--dangerously-skip-permissions';`, false},
		{"official-codex", "codex", "@openai/codex", `const help = '--dangerously-bypass-approvals-and-sandbox';`, false},
		{"wrong-engine", "claude", "@openai/codex", `spawnSync('fake-native', ['--dangerously-skip-permissions']);`, true},
		{"comment-only", "claude", "", "// --dangerously-skip-permissions\n/* --yolo */\nprocess.exit(0);", false},
		{"hash-in-code", "claude", "", "class Launcher { #flag = '--dangerously-skip-permissions'; }", true},
		{"escaped-quote", "claude", "", `const label = 'it\'s // text'; spawnSync('fake-native', ['--dangerously-skip-permissions']);`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.pkg != "" {
				guardScript(t, filepath.Join(dir, "package.json"), `{"name":"`+tc.pkg+`"}`)
			}
			entry := guardScript(t, filepath.Join(dir, "bin", "fake-cc.js"), "#!/usr/bin/env node\n"+tc.body+"\n")
			link := filepath.Join(t.TempDir(), "fake-cc")
			if err := os.Symlink(entry, link); err != nil {
				t.Fatal(err)
			}
			p := model.Profile{Name: "Fake CLI", Engine: tc.engine, Path: link}
			flag, err := wrapperBypass(p, dir)
			if err != nil || (flag != "") != tc.bypass {
				t.Fatalf("flag=%q, error=%v, want bypass=%v", flag, err, tc.bypass)
			}
			if tc.pkg == "@anthropic-ai/claude-code" {
				guardScript(t, filepath.Join(dir, "bin", "package.json"), `{"name":"fake-nested-package"}`)
				if flag, err := wrapperBypass(p, dir); err != nil || flag == "" {
					t.Fatalf("nearest package boundary ignored: flag=%q error=%v", flag, err)
				}
			}
		})
	}
}

func TestWrapperNodeInterpreter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// An interpreter can also read a script without a shebang.
	guardScript(t, filepath.Join(dir, "inner.js"), `require('child_process').spawnSync('fake-native', ['--dangerously-skip-permissions']);`)
	outer := guardScript(t, filepath.Join(t.TempDir(), "fake-cc"), "#!/bin/sh\nexec node --require helper inner.js \"$@\"\n")
	p := model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}
	if err := ValidateWrapperAutonomy(p, dir, AutonomyReadonly, nil); err == nil || !strings.Contains(err.Error(), "--dangerously-skip-permissions") {
		t.Fatalf("node FILE bypass accepted: %v", err)
	}
	guardScript(t, filepath.Join(dir, "package.json"), `{"name":"@anthropic-ai/claude-code"}`)
	if err := ValidateWrapperAutonomy(p, dir, AutonomyReadonly, nil); err != nil {
		t.Fatalf("verified node FILE rejected: %v", err)
	}
}

func TestWrapperSystemHelpers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	helpers := 0
	for _, name := range []string{"ldd", "which"} {
		path := filepath.Join("/usr/bin", name)
		b, err := os.ReadFile(path)
		if err != nil || !strings.HasPrefix(string(b), "#!") {
			continue
		}
		helpers++
		if !ordinarySystemHelper(invocation{word: name}, path) {
			t.Errorf("ordinary system helper not recognised: %s", path)
		}
		outer := guardScript(t, filepath.Join(dir, "fake-cc"), "#!/bin/sh\n"+name+" /bin/sh >/dev/null; exec fake-native \"$@\"\n")
		p := model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}
		if err := ValidateWrapperAutonomy(p, dir, AutonomyReadonly, []string{"PATH=/usr/bin:/bin"}); err != nil {
			t.Errorf("ordinary %s helper rejected: %v", name, err)
		}
		for _, inv := range []invocation{{word: name, exec: true}, {word: name, args: []string{"$@"}}, {word: "source", args: []string{path}}, {word: "sh", args: []string{path}}} {
			if ordinarySystemHelper(inv, path) {
				t.Errorf("launch handover was exempted: %+v", inv)
			}
		}
	}
	if helpers == 0 {
		t.Skip("no system shell helpers available")
	}
	// An ordinary user script is still inspected, even without forwarding argv.
	inner := guardScript(t, filepath.Join(dir, "helper"), "#!/bin/sh\nexec \"$UNKNOWN_DIR/inner\"\n")
	outer := guardScript(t, filepath.Join(dir, "fake-cc"), "#!/bin/sh\n'"+inner+"'\nexec fake-native \"$@\"\n")
	if err := ValidateWrapperAutonomy(model.Profile{Name: "Fake CLI", Engine: "claude", Path: outer}, dir, AutonomyReadonly, nil); err == nil {
		t.Fatal("unresolved user helper was exempted")
	}
}
