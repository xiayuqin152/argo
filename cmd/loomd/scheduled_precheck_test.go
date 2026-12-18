package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/extmgr"
	"loom/internal/schedule"
	"loom/internal/testisolate"
)

func TestScheduleDirectoryChecksTypeAndExistence(t *testing.T) {
	dir := t.TempDir()
	if got := checkScheduleDirectory(dir); got.Status != schedule.PrecheckPassed {
		t.Fatalf("valid directory = %+v", got)
	}
	if got := checkScheduleDirectory(filepath.Join(dir, "missing")); got.Status != schedule.PrecheckFailed || got.Fix == "" {
		t.Fatalf("missing directory = %+v", got)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := checkScheduleDirectory(file); got.Status != schedule.PrecheckFailed || !strings.Contains(got.Detail, "不是目录") {
		t.Fatalf("file target = %+v", got)
	}
}

func TestScheduleEnvironmentIgnoresWorkingDirectoryContents(t *testing.T) {
	dir := t.TempDir()
	item := schedule.Item{Mode: schedule.ModeShell, Dir: dir, Command: "make report"}
	p := scheduledPrechecker{}
	before := p.Environment(item)
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("round output"), 0600); err != nil {
		t.Fatal(err)
	}
	// 显式改变元数据，避免依赖文件系统时间戳粒度；新增目录项和这些
	// 元数据变化都不应把预检标记为过期。
	changed := time.Unix(100, 0)
	if err := os.Chtimes(dir, changed, changed); err != nil {
		t.Fatal(err)
	}
	if after := p.Environment(item); after != before {
		t.Fatalf("working-directory output changed environment key:\nbefore %q\nafter  %q", before, after)
	}
}

func TestScheduleDirectoryKeyDetectsReplacement(t *testing.T) {
	root := t.TempDir()
	dir, replacement := filepath.Join(root, "work"), filepath.Join(root, "replacement")
	for _, path := range []string{dir, replacement} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		fixed := time.Unix(100, 0)
		if err := os.Chtimes(path, fixed, fixed); err != nil {
			t.Fatal(err)
		}
	}
	before := scheduleDirectoryKey(dir)
	if err := os.Rename(dir, filepath.Join(root, "retired")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, dir); err != nil {
		t.Fatal(err)
	}
	if after := scheduleDirectoryKey(dir); after == before {
		t.Fatal("replacing the working directory did not change its inode key")
	}
}

func TestScheduleFileKeyDetectsExecutableReplacement(t *testing.T) {
	root := t.TempDir()
	path, replacement := filepath.Join(root, "tool"), filepath.Join(root, "next")
	fixed := time.Unix(100, 0)
	if err := os.WriteFile(path, []byte("old"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	before := scheduleFileKey(path)
	if err := os.WriteFile(replacement, []byte("new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, fixed, fixed); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	replaced := scheduleFileKey(path)
	if replaced == before {
		t.Fatal("atomic executable replacement with identical size/mtime was not detected")
	}
	later := fixed.Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if after := scheduleFileKey(path); after == replaced {
		t.Fatal("in-place executable metadata update was not detected")
	}
}

func TestProbeAgentLoginUsesOnlyReadOnlyStatus(t *testing.T) {
	for _, tc := range []struct {
		name, engine, command, output string
		exit                          int
		wantArgs                      string
		wantStatus                    schedule.PrecheckStatus
	}{
		{"claude ok", "claude", "claude", "logged in", 0, "auth status", schedule.PrecheckPassed},
		{"claude missing", "claude", "claude", "Not logged in", 1, "auth status", schedule.PrecheckWarning},
		{"claude unsupported", "claude", "claude", "unknown command: auth", 1, "auth status", schedule.PrecheckSkipped},
		{"codex ok", "codex", "codex", "Logged in using ChatGPT", 0, "login status", schedule.PrecheckPassed},
		{"codex missing", "codex", "codex", "Not logged in", 1, "login status", schedule.PrecheckWarning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "args")
			exe := filepath.Join(dir, tc.command)
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + log + "\nprintf '%s\\n' " + shellQuote(tc.output) + "\nexit " + string(rune('0'+tc.exit)) + "\n"
			if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			got := probeAgentLogin(context.Background(), model.Profile{Name: tc.command, Engine: tc.engine, Command: tc.command, Path: exe})
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %+v", got)
			}
			args, err := os.ReadFile(log)
			if err != nil || strings.TrimSpace(string(args)) != tc.wantArgs {
				t.Fatalf("args = %q, %v", args, err)
			}
			if got.Status == schedule.PrecheckWarning {
				if !strings.Contains(got.Fix, "login") || !strings.Contains(got.Detail, "API key") || !strings.Contains(got.Detail, "自定义 provider") {
					t.Fatalf("missing API-key-aware optional login guidance: %+v", got)
				}
			}
		})
	}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

type precheckTestValidator string

func (v precheckTestValidator) Resolve(_, _, _ string) (string, error) { return string(v), nil }

type precheckTestAgent struct{ starts int }

func (a *precheckTestAgent) Start(schedule.AgentSpec) (string, error) {
	a.starts++
	return "task-warning", nil
}
func (a *precheckTestAgent) Status(string) (schedule.AgentState, error) {
	return schedule.AgentState{}, nil
}

func TestProbeAgentLoginDoesNotInventWrapperProtocol(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "wrapper")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	got := probeAgentLogin(context.Background(), model.Profile{Name: "wrapper", Engine: "claude", Command: "wrapper", Path: exe})
	if got.Status != schedule.PrecheckSkipped || !strings.Contains(got.Detail, "未触发登录") {
		t.Fatalf("wrapper = %+v", got)
	}
}

func TestProbeAgentLoginUsesDeclaredNativeHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	log := filepath.Join(dir, "home")
	exe := filepath.Join(dir, "claude")
	script := "#!/bin/sh\n[ . -ef \"$HOME\" ] || exit 1\nprintf '%s' \"$CLAUDE_CONFIG_DIR\" > " + shellQuote(log) + "\n"
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	nativeHome := filepath.Join(dir, "native-home")
	got := probeAgentLogin(context.Background(), model.Profile{Name: "custom", Engine: "claude", Command: "claude", Path: exe, NativeHome: nativeHome})
	if got.Status != schedule.PrecheckPassed {
		t.Fatalf("native-home probe = %+v", got)
	}
	home, err := os.ReadFile(log)
	if err != nil || string(home) != nativeHome {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, %v", home, err)
	}
}

func TestScheduleAgentRejectsMissingRoleAndCLI(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	t.Setenv("LOOM_CLI_PATH", filepath.Join(home, "empty"))
	role := schedule.Item{Mode: schedule.ModeAgent, Role: "missing", Autonomy: schedule.AutonomyReadonly}
	checks := checkScheduleAgent(context.Background(), role)
	if len(checks) != 1 || checks[0].ID != "role" || checks[0].Status != schedule.PrecheckFailed {
		t.Fatalf("missing role = %+v", checks)
	}
	direct := schedule.Item{Mode: schedule.ModeAgent, CLI: "missing", Autonomy: schedule.AutonomyReadonly}
	checks = checkScheduleAgent(context.Background(), direct)
	if len(checks) != 1 || checks[0].ID != "cli" || checks[0].Status != schedule.PrecheckFailed {
		t.Fatalf("missing cli = %+v", checks)
	}
}

func TestScheduleWrapperBypassGuard(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", testisolate.Path(bin))
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Setenv("SHELL", "/bin/false")
	t.Cleanup(providers.DetectCLIsNow)
	config, _ := providers.ConfigPath()
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Fake wrapper","command":"fake-cc","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(bin, "fake-cc")
	writeWrapper := func(bypass bool) {
		t.Helper()
		body := "#!/bin/sh\nexit 0\n"
		if bypass {
			body = "#!/bin/sh\nexec native --dangerously-skip-permissions \"$@\"\n"
		}
		if err := os.WriteFile(wrapper, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeWrapper(true)
	base := time.Now().UTC().Truncate(time.Minute)
	svc, err := schedule.New(schedule.Options{
		StateFile: filepath.Join(home, "scheduled.json"), TickInterval: time.Hour, PollInterval: time.Hour,
		Now: func() time.Time { return base }, Validate: precheckTestValidator(home),
		Precheck: scheduledPrechecker{}, Agent: scheduledAgent{Exe: "/bin/false"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	item := schedule.Item{Name: "wrapper guard", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: home,
		Mode: schedule.ModeAgent, CLI: "Fake wrapper", Autonomy: schedule.AutonomyReadonly, Prompt: "read only"}
	assertRefused := func(err error) {
		t.Helper()
		var pc *schedule.PrecheckError
		if !errors.As(err, &pc) || pc.Result.OK {
			t.Fatalf("expected failed precheck: %v", err)
		}
		for _, check := range pc.Result.Checks {
			if check.ID == "cli" && check.Status == schedule.PrecheckFailed && strings.Contains(check.Detail, "--dangerously-skip-permissions") {
				return
			}
		}
		t.Fatalf("missing bypass reason: %+v", pc.Result)
	}
	_, err = svc.Create(item)
	assertRefused(err)
	if len(svc.Snapshot().Items) != 0 {
		t.Fatal("readonly refusal saved an item")
	}
	full := item
	full.Autonomy = schedule.AutonomyFull
	saved, err := svc.Create(full)
	if err != nil {
		t.Fatalf("full save: %v", err)
	}
	_, err = svc.Update(saved.ID, schedule.Patch{Autonomy: &item.Autonomy})
	assertRefused(err)
	unchanged, _ := svc.Item(saved.ID)
	if unchanged.Autonomy != schedule.AutonomyFull {
		t.Fatalf("refused edit changed autonomy: %+v", unchanged)
	}
	// An item saved before its wrapper gained bypass keeps its cron ledger.
	writeWrapper(false)
	legacy, err := svc.Create(item)
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := svc.Update(legacy.ID, schedule.Patch{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	writeWrapper(true)
	_, err = svc.Update(legacy.ID, schedule.Patch{CLI: &item.CLI, Autonomy: &item.Autonomy})
	assertRefused(err)
	_, err = svc.RunNow(legacy.ID)
	assertRefused(err)
	if runs, _ := svc.Runs(legacy.ID, 10); len(runs) != 0 {
		t.Fatalf("refused manual run wrote a round: %+v", runs)
	}
	svc.Tick(base.Add(time.Minute))
	deadline := time.Now().Add(5 * time.Second)
	for {
		runs, err := svc.Runs(legacy.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status == schedule.RunFailed {
			if !strings.Contains(runs[0].Error, "--dangerously-skip-permissions") || runs[0].TaskID != "" {
				t.Fatalf("automatic round: %+v", runs[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("automatic refusal lost its failed round: %+v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, view := range svc.Snapshot().Items {
		if view.ID == legacy.ID && (!view.Enabled || view.Invalid || view.NextRun == nil) {
			t.Fatalf("legacy item silently disabled: %+v", view)
		}
	}
}

func TestScheduleAgentExplicitCLIPriorityMatchesTaskLauncher(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", bin)
	log := filepath.Join(home, "calls")
	for _, name := range []string{"claude", "codex"} {
		script := "#!/bin/sh\nprintf '%s %s\\n' " + name + " \"$*\" >> " + log + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := providers.SaveRoles([]providers.Role{{Name: "coder", CLI: "claude", Autonomy: "readonly"}}); err != nil {
		t.Fatal(err)
	}
	checks := checkScheduleAgent(context.Background(), schedule.Item{Mode: schedule.ModeAgent, Role: "coder", CLI: "codex", Autonomy: "readonly"})
	if len(checks) != 3 || checks[1].Status != schedule.PrecheckPassed || checks[2].Status != schedule.PrecheckPassed {
		t.Fatalf("role + explicit CLI = %+v", checks)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "codex login status") || strings.Contains(string(calls), "claude auth status") {
		t.Fatalf("precheck probed the role CLI instead of the explicit CLI: %s", calls)
	}
}

func TestScheduleConfiguredBypass(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	t.Setenv("PATH", testisolate.Path(home))
	t.Setenv("LOOM_CLI_PATH", home)
	t.Setenv("SHELL", "/bin/false")
	t.Cleanup(providers.DetectCLIsNow)
	config, _ := providers.ConfigPath()
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Configured bypass","command":"fake-cc","engine":"claude","args":["--dangerously-skip-permissions"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "fake-cc"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	item := schedule.Item{Mode: schedule.ModeAgent, CLI: "Configured bypass", Autonomy: schedule.AutonomyReadonly}
	checks := checkScheduleAgent(context.Background(), item)
	if len(checks) != 1 || checks[0].Status != schedule.PrecheckFailed || !strings.Contains(checks[0].Detail, "--dangerously-skip-permissions") {
		t.Fatalf("configured bypass precheck: %+v", checks)
	}
	item.Autonomy = schedule.AutonomyFull
	checks = checkScheduleAgent(context.Background(), item)
	if len(checks) != 2 || checks[0].Status != schedule.PrecheckPassed {
		t.Fatalf("explicit full precheck: %+v", checks)
	}
}

func TestScheduleWrapperHandoverDirectory(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	bin, cwd := filepath.Join(home, "bin"), filepath.Join(home, "work")
	for _, dir := range []string{bin, cwd} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", testisolate.Path(bin))
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Setenv("SHELL", "/bin/false")
	t.Cleanup(providers.DetectCLIsNow)
	config, _ := providers.ConfigPath()
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(`{"profiles":[{"name":"Fake CLI","command":"fake-cc","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(bin, "fake-cc"):  "#!/bin/sh\nexec ./inner-cc \"$@\"\n",
		filepath.Join(cwd, "inner-cc"): "#!/bin/sh\nexec fake-native --dangerously-skip-permissions \"$@\"\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	item := schedule.Item{Mode: schedule.ModeAgent, CLI: "Fake CLI", Autonomy: schedule.AutonomyReadonly, Dir: home}
	// The prechecker receives a resolved directory, which supersedes item.Dir.
	checks := (scheduledPrechecker{}).Check(context.Background(), item, cwd)
	if len(checks) != 2 || checks[1].Status != schedule.PrecheckFailed || !strings.Contains(checks[1].Detail, "--dangerously-skip-permissions") {
		t.Fatalf("schedule ignored resolved launch cwd: %+v", checks)
	}
	item.Autonomy = schedule.AutonomyFull
	checks = (scheduledPrechecker{}).Check(context.Background(), item, cwd)
	if len(checks) < 2 || checks[1].Status != schedule.PrecheckPassed {
		t.Fatalf("full schedule rejected: %+v", checks)
	}
}

func TestShellExtCredentialProbeIsReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	log := filepath.Join(home, "ext-args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > " + log + "\nprintf '%s\\n' '{\"status\":\"success\",\"data\":{\"auth_source\":\"session_jwt\",\"profile\":null,\"cloudsvc_auth\":{\"site\":\"cn\",\"authType\":\"user\",\"authSource\":\"login\",\"identity\":{\"username\":\"private-test\"}}}}'\n"
	if err := os.WriteFile(filepath.Join(bin, "extcli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	extRoot := filepath.Join(home, "exts")
	extDir := filepath.Join(extRoot, "example-cred")
	if err := os.MkdirAll(extDir, 0700); err != nil {
		t.Fatal(err)
	}
	daemonPy := filepath.Join(extDir, "daemon.py")
	pyBody := `#!/usr/bin/env python3
import http.server, json, os, socketserver, subprocess
sock = os.environ["ARGO_EXT_SOCKET"]
os.makedirs(os.path.dirname(sock), exist_ok=True)
if os.path.exists(sock):
    os.unlink(sock)
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        if self.path == "/_ext/health":
            body = json.dumps({"ok": True}).encode()
        elif self.path == "/_ext/check-login":
            r = subprocess.run(["extcli", "--json", "auth", "status"], capture_output=True, text=True)
            body = json.dumps({"ok": r.returncode == 0}).encode()
        else:
            self.send_response(404); self.end_headers(); return
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
class S(socketserver.UnixStreamServer): pass
S(sock, H).serve_forever()
`
	if err := os.WriteFile(daemonPy, []byte(pyBody), 0700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"example-cred","name":"Example Cred","version":"1.0.0","runtime":{"commands":{"default":["python3","./daemon.py"]}},"contributes":{"credential_checks":[{"cli":"extcli","endpoint":"/_ext/check-login","label":"extcli 凭据"}]}}`
	if err := os.WriteFile(filepath.Join(extDir, extmgr.ManifestFile), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	mgr, err := extmgr.NewFromDir(extRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	prevExt := activeExtMgr.Swap(mgr)
	t.Cleanup(func() { activeExtMgr.Store(prevExt) })

	checks := (scheduledPrechecker{}).checkShell(context.Background(), "cd /tmp && extcli --json tracker workitem list")
	if len(checks) != 1 || checks[0].ID != "credentials" || checks[0].Status != schedule.PrecheckPassed {
		t.Fatalf("ext checks = %+v", checks)
	}
	args, err := os.ReadFile(log)
	if err != nil || strings.TrimSpace(string(args)) != "--json auth status" {
		t.Fatalf("ext args = %q, %v", args, err)
	}
}

func TestCodexStatusWarningAllowsCreateEditAndRun(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	bin := filepath.Join(home, "bin")
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	// The real configuration this regresses: an API-key custom provider with
	// no auth.json, while `codex login status` still says Not logged in.
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("model_provider = \"modelgw\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", bin)
	log := filepath.Join(home, "codex-args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\nif [ \"$1\" = \"--version\" ]; then echo 'codex-cli 0.130.0'; exit 0; fi\nif [ \"$1 $2\" = \"login status\" ]; then echo 'Not logged in'; exit 1; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	agent := &precheckTestAgent{}
	svc, err := schedule.New(schedule.Options{
		StateFile: filepath.Join(home, "scheduled.json"), TickInterval: time.Hour, PollInterval: time.Hour,
		Validate: precheckTestValidator(work), Precheck: scheduledPrechecker{}, Agent: agent,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	item, err := svc.Create(schedule.Item{Name: "自定义 provider", Cron: "0 9 * * *", ProjectID: "p", WorkspaceID: "w", Dir: work,
		Mode: schedule.ModeAgent, CLI: "codex", Autonomy: schedule.AutonomyReadonly, Prompt: "只读巡检"})
	if err != nil {
		t.Fatalf("API-key custom provider must save: %v", err)
	}
	name := "编辑后仍可保存"
	if _, err := svc.Update(item.ID, schedule.Patch{Name: &name}); err != nil {
		t.Fatalf("API-key custom provider must update: %v", err)
	}
	if _, err := svc.RunNow(item.ID); err != nil {
		t.Fatalf("API-key custom provider must run: %v", err)
	}
	if agent.starts != 1 {
		t.Fatalf("manual starts = %d", agent.starts)
	}
	result, err := svc.PrecheckItem(context.Background(), item.ID)
	if err != nil || !result.OK {
		t.Fatalf("warning result = %+v, %v", result, err)
	}
	var credential schedule.PrecheckCheck
	for _, check := range result.Checks {
		if check.ID == "credentials" {
			credential = check
		}
	}
	if credential.Status != schedule.PrecheckWarning || !strings.Contains(credential.Detail, "API key") || !strings.Contains(credential.Fix, "codex login") {
		t.Fatalf("credential warning = %+v", credential)
	}
	calls, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(calls), "login status") || strings.Contains(string(calls), "login\n") {
		t.Fatalf("codex calls = %q, %v", calls, err)
	}
}

func TestMatchExtensionCredentialCheckOnlyAtCommandPosition(t *testing.T) {
	extRoot := t.TempDir()
	extDir := filepath.Join(extRoot, "example")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"example","name":"Example","version":"1.0.0","contributes":{"credential_checks":[{"cli":"example-cli","endpoint":"/_ext/check-login","label":"example-cli 凭据"}]}}`
	if err := os.WriteFile(filepath.Join(extDir, extmgr.ManifestFile), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr, err := extmgr.NewFromDir(extRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{"example-cli auth status", true},
		{"cd /tmp && FOO=1 command /opt/bin/example-cli auth status", true},
		{"echo example-cli", false},
		{"echo 'ok;example-cli'", false},
		{"printf '%s' \"example-cli\"", false},
		{"./script-that-may-use-example-cli", false},
		{"echo ok; example-cli auth status", true},
	} {
		_, got := matchExtensionCredentialCheck(tc.command, mgr)
		if got != tc.want {
			t.Errorf("matchExtensionCredentialCheck(%q) = %t, want %t", tc.command, got, tc.want)
		}
	}
}

func TestStatusProbeOutputCapsViaIOCopyAndProbe(t *testing.T) {
	// 1. statusProbeOutput must not promote (*bytes.Buffer).ReadFrom.
	var out statusProbeOutput
	if _, ok := any(&out).(io.ReaderFrom); ok {
		t.Fatal("statusProbeOutput must not implement io.ReaderFrom")
	}

	// 2. Direct io.Copy must route through Write and cap at 8 KiB.
	payload := bytes.Repeat([]byte("a"), 64<<10)
	n, err := io.Copy(&out, bytes.NewReader(payload))
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("io.Copy = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	if out.Len() != maxStatusProbeOutput {
		t.Fatalf("io.Copy bypassed 8 KiB cap: got %d bytes", out.Len())
	}
	if out.String() != string(payload[:maxStatusProbeOutput]) {
		t.Fatalf("capped prefix mismatch")
	}

	// 3. os/exec combined stdout/stderr pipe copy must also cap at 8 KiB without SIGPIPE.
	var execOut statusProbeOutput
	cmd := exec.Command("sh", "-c", "dd if=/dev/zero bs=1024 count=32 2>/dev/null | tr '\\0' 'a'; dd if=/dev/zero bs=1024 count=32 2>/dev/null | tr '\\0' 'b' >&2")
	cmd.Stdout, cmd.Stderr = &execOut, &execOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("exec.Command failed: %v", err)
	}
	if execOut.Len() != maxStatusProbeOutput {
		t.Fatalf("exec.Command bypassed 8 KiB cap: got %d bytes", execOut.Len())
	}

	// 4. End-to-end probeAgentLogin discards bytes beyond 8 KiB while draining cleanly.
	dir := t.TempDir()
	trailing := filepath.Join(dir, "claude")
	script := "#!/bin/sh\ndd if=/dev/zero bs=1024 count=16 2>/dev/null | tr '\\0' 'a'\nprintf '\\nNot logged in\\n'\nexit 0\n"
	if err := os.WriteFile(trailing, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	got := probeAgentLogin(context.Background(), model.Profile{Name: "claude", Engine: "claude", Command: "claude", Path: trailing})
	if got.Status != schedule.PrecheckPassed {
		t.Fatalf("probeAgentLogin buffered past 8 KiB cap: %+v", got)
	}

	leadingDir := t.TempDir()
	leading := filepath.Join(leadingDir, "claude")
	leadScript := "#!/bin/sh\nprintf 'Not logged in\\n'\ndd if=/dev/zero bs=1024 count=16 2>/dev/null | tr '\\0' 'a'\nexit 1\n"
	if err := os.WriteFile(leading, []byte(leadScript), 0700); err != nil {
		t.Fatal(err)
	}
	gotLead := probeAgentLogin(context.Background(), model.Profile{Name: "claude", Engine: "claude", Command: "claude", Path: leading})
	if gotLead.Status != schedule.PrecheckWarning {
		t.Fatalf("probeAgentLogin missed leading status before excess output: %+v", gotLead)
	}
}
