package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/testisolate"
)

func TestShellAndFileProfileSelection(t *testing.T) {
	if isolate(t) {
		return
	}
	bin := t.TempDir()
	exe := filepath.Join(bin, "claude")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(bin, "linked-cc")
	if err := os.Symlink(exe, linked); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_CLI_PATH", bin)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	shell := filepath.Join(t.TempDir(), "shell")
	writeExec(t, shell, "#!/bin/sh\necho \"alias claude='command claude'\"\necho \"alias linked-cc='command claude'\"\n")
	t.Setenv("SHELL", shell)
	config, err := providers.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	home := paths.Canonical(t.TempDir())
	write(t, config, `{"profiles":[
		{"name":"Shell","engine":"claude","command":"claude","alias":true,"native_home":"`+home+`"},
		{"name":"File","engine":"claude","command":"claude"}]}`)
	providers.RescanCLIs()
	for _, tc := range []struct {
		alias     bool
		name, cli string
	}{{true, "Shell", "claude"}, {false, "File", exe}} {
		p, cli, reason := resolveAutoManageProfile("claude", bin, true, bin, tc.alias)
		if reason != "" || p.Name != tc.name || cli != tc.cli || p.Alias != tc.alias {
			t.Errorf("promote alias=%v: %+v %q %q", tc.alias, p, cli, reason)
		}
	}
	for _, name := range []string{"claude", "File", "Shell"} {
		first, err := findProfile(name)
		bg, bgErr := backgroundProfile(name)
		if err != nil || bgErr != nil || first.Name == "" || first.Name != bg.Name || first.Alias != (name == "Shell") {
			t.Errorf("launch/background profile %q: %+v %v, %+v %v", name, first, err, bg, bgErr)
		}
	}
	p := model.Profile{Engine: "claude", NativeHome: home}
	hint := paths.Canonical(t.TempDir())
	if got := resolveAutoManageHome(p, map[string]string{"CLAUDE_CONFIG_DIR": hint}); got != home {
		t.Errorf("terminal hint overrode declared home: %q", got)
	}
	p.NativeHome = ""
	if got := resolveAutoManageHome(p, map[string]string{"CLAUDE_CONFIG_DIR": hint}); got != hint {
		t.Errorf("undeclared home lost terminal hint: %q", got)
	}
	child := filepath.Join(hint, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(bin, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	if got := resolveAutoManageHome(p, map[string]string{"CLAUDE_CONFIG_DIR": link + "/.."}); got != hint {
		t.Errorf("terminal home through symlink parent = %q, want %q", got, hint)
	}
	profiles, err := providers.Profiles()
	if err != nil {
		t.Fatal(err)
	}
	bound := providers.ManualSession{Engine: "claude", CWD: bin}
	for _, word := range []string{exe, linked, "./claude"} {
		got, err := typedProfile(bound.StartupCommand(word+" --resume"), bound, profiles, nil)
		if err != nil || got == nil || got.Name != "File" {
			t.Errorf("explicit CLI path %q selected %+v instead of File: %v", word, got, err)
		}
	}
	if p, cli, reason := resolveAutoManageProfile("linked-cc", bin, true, bin, false); reason != "" || p.Name != "File" || cli != linked || p.Path != linked {
		t.Errorf("linked command lost its file profile: %+v %q %q", p, cli, reason)
	}
	writeExec(t, filepath.Join(hint, "linked-cc"), "#!/bin/sh\nexit 1\n")
	if _, _, reason := resolveAutoManageProfile("linked-cc", hint, true, bin, false); reason != "unknown_command" {
		t.Errorf("a different file inherited the link's profile: %q", reason)
	}
	want := filepath.Join(hint, "claude")
	writeExec(t, want, "#!/bin/sh\nexit 0\n")
	for _, path := range []string{link + "/..", "link/.."} {
		if got := providers.ExecutableInPath("claude", path, bin); got != want {
			t.Errorf("terminal PATH %q selected %q, want %q", path, got, want)
		}
	}
}

func TestAutoManageSettingsHTTP(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	// Default GET returns enabled=true and defaults.enabled=true.
	var got autoManageSettingsView
	e.api("GET", "/api/agents/auto-manage/settings", nil, &got)
	if !got.Enabled || !got.Defaults.Enabled {
		t.Fatalf("default GET = %+v, want enabled=true defaults.enabled=true", got)
	}

	// PUT enabled=false persists and reflects in subsequent GET.
	e.api("PUT", "/api/agents/auto-manage/settings", map[string]any{"enabled": false}, &got)
	if got.Enabled || !got.Defaults.Enabled {
		t.Fatalf("after PUT false: %+v", got)
	}

	// Invalid PUT missing enabled returns 400.
	badRec := e.do("PUT", "/api/agents/auto-manage/settings", map[string]any{}, bearer)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad PUT status=%d, want 400", badRec.Code)
	}
}

func TestPromoteControlRPC(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	// Fake claude and codex executables on a private PATH.
	binDir := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("\x7fELFfake"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	fakeArgo := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(fakeArgo, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	e.s.Exe = fakeArgo

	// Create a real plain bash terminal with a live foreground child process.
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash required")
	}
	term, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS:      "ws-promote",
		CWD:     e.home,
		Command: []string{bashBin, "--norc", "--noprofile", "-i"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Spawn a foreground sleep child inside the interactive bash PTY so kernel
	// TTY, PPID ancestry, and TPGID/PGID all match a real `argo _auto` caller!
	fgPidFile := filepath.Join(t.TempDir(), "fg.pid")
	if err := e.s.PTY.Input(term.ID, []byte(fmt.Sprintf("sh -c 'echo $$ > %s; exec sleep 60'\n", fgPidFile))); err != nil {
		t.Fatal(err)
	}
	var fgPID int
	var fgStart string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(fgPidFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
				if st, ok := procid.StatMeta(pid); ok && st.Start != "" && st.PGID == st.TPGID {
					fgPID, fgStart = pid, st.Start
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if fgPID == 0 {
		t.Fatal("timed out waiting for foreground child in interactive bash PTY")
	}
	_ = fgStart

	// Verify real kernel defaultVerifyPromoteCaller accepts this exact foreground child!
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	if start, reason := defaultVerifyPromoteCaller(fgPID, info); reason != "" || start == "" {
		t.Fatalf("defaultVerifyPromoteCaller rejected real foreground child: start=%q reason=%q", start, reason)
	}

	// Verify defaultVerifyPromoteCaller rejects a process on a different TTY (stranger).
	stranger := exec.Command("/bin/sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _ = stranger.Wait() })
	if _, reason := defaultVerifyPromoteCaller(stranger.Process.Pid, info); reason == "" {
		t.Fatal("defaultVerifyPromoteCaller accepted stranger on different TTY")
	}

	callHandler := func(fn func(context.Context, control.Request) (any, error), termID string, peer int, req promoteRequest) promoteResponse {
		t.Helper()
		raw, _ := json.Marshal(req)
		res, err := fn(context.Background(), control.Request{
			Terminal: termID,
			Peer:     peer,
			Params:   raw,
		})
		if err != nil {
			t.Fatalf("handler error: %v", err)
		}
		return res.(promoteResponse)
	}

	// 1. Non-interactive flags decline without touching terminal.
	for _, tc := range []struct {
		cmd  string
		args []string
	}{
		{"claude", []string{"-p", "hi"}},
		{"claude", []string{"doctor"}},
		{"codex", []string{"exec", "hi"}},
		{"codex", []string{"e", "hi"}},
	} {
		resp := callHandler(e.s.handlePromote, term.ID, fgPID, promoteRequest{
			Command:  tc.cmd,
			Args:     tc.args,
			CWD:      e.home,
			EnvHints: map[string]string{"PATH": binDir},
		})
		if resp.Promote {
			t.Fatalf("expected non-interactive %s %v to be declined, got %+v", tc.cmd, tc.args, resp)
		}
	}

	// 2. terminal.promote.check returns promote=true without attaching.
	chk := callHandler(e.s.handlePromoteCheck, term.ID, fgPID, promoteRequest{
		Command:  "claude",
		Args:     []string{"--model", "opus"},
		CWD:      e.home,
		EnvHints: map[string]string{"PATH": binDir},
	})
	if !chk.Promote {
		t.Fatalf("promote.check declined eligible claude: %+v", chk)
	}
	if cur, err := e.s.PTY.Get(term.ID); err != nil || len(cur.Agent) != 0 {
		t.Fatalf("promote.check unexpectedly mutated terminal: %+v %v", cur, err)
	}

	// 3. Disabled setting declines promotion.
	if err := providers.SetAutoManageEnabled(false); err != nil {
		t.Fatal(err)
	}
	disabled := callHandler(e.s.handlePromote, term.ID, fgPID, promoteRequest{
		Command:  "claude",
		CWD:      e.home,
		EnvHints: map[string]string{"PATH": binDir},
	})
	if disabled.Promote || disabled.Reason != "disabled" {
		t.Fatalf("disabled setting did not decline: %+v", disabled)
	}
	if err := providers.SetAutoManageEnabled(true); err != nil {
		t.Fatal(err)
	}

	// 4. Eligible Claude promotion returns pending launch, sets AutonomyWorkspace
	//    (not empty!), honors custom CLAUDE_CONFIG_DIR, caches non-bypass Permission,
	//    NEVER injects --dangerously-skip-permissions, and defers ptyd attach until
	//    terminal.promote.attach is called by _agent!
	altClaudeHome := filepath.Join(t.TempDir(), "alt-claude")
	resp := callHandler(e.s.handlePromote, term.ID, fgPID, promoteRequest{
		Command: "claude",
		Args:    []string{"--model", "opus", "fix auth"},
		CWD:     e.home,
		EnvHints: map[string]string{
			"PATH":              binDir,
			"CLAUDE_CONFIG_DIR": altClaudeHome,
		},
	})
	if !resp.Promote || resp.Run == "" || resp.Launch == "" || resp.ExecPath == "" || len(resp.Argv) < 5 {
		t.Fatalf("claude promote failed: %+v", resp)
	}
	if resp.Argv[1] != "_agent" || resp.Argv[2] != resp.Run || resp.Argv[3] != "--" {
		t.Fatalf("unexpected _agent argv shape: %v", resp.Argv)
	}
	if slices.Contains(resp.Argv, "--dangerously-skip-permissions") {
		t.Fatalf("in-place promote escalated permissions: %v", resp.Argv)
	}
	m, err := store.Manifest(resp.Run)
	if err != nil {
		t.Fatal(err)
	}
	if !m.InPlace || m.Leader || m.Autonomy != providers.AutonomyWorkspace || m.NativeHome != altClaudeHome {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	if perm := providers.LaunchPermission(m); perm.Level != providers.PermissionEdits || perm.From != "profile" {
		t.Fatalf("LaunchPermission(in-place plain claude) = %+v, want edits/profile", perm)
	}
	// Before terminal.promote.attach, terminal must STILL be plain (K05: no phantom attach).
	beforeAttach, err := e.s.PTY.Get(term.ID)
	if err != nil || len(beforeAttach.Agent) != 0 {
		t.Fatalf("terminal was prematurely attached before terminal.promote.attach: %+v %v", beforeAttach, err)
	}
	// Simulate _agent calling terminal.promote.attach.
	attachParams, _ := json.Marshal(promoteAttachRequest{Run: resp.Run, Launch: resp.Launch})
	if _, err := e.s.handlePromoteAttach(context.Background(), control.Request{
		Run:      resp.Run,
		Terminal: term.ID,
		Peer:     fgPID,
		Params:   attachParams,
	}); err != nil {
		t.Fatalf("handlePromoteAttach failed: %v", err)
	}
	afterAttach, err := e.s.PTY.Get(term.ID)
	if err != nil || len(afterAttach.Agent) == 0 {
		t.Fatalf("terminal missing attached Agent: %+v %v", afterAttach, err)
	}
	// Pending promotion is single-use: replaying attach must fail.
	if _, err := e.s.handlePromoteAttach(context.Background(), control.Request{
		Run:      resp.Run,
		Terminal: term.ID,
		Peer:     fgPID,
		Params:   attachParams,
	}); err == nil {
		t.Fatal("replayed handlePromoteAttach unexpectedly succeeded")
	}

	// 5. Already-attached terminal declines second promote.
	dup := callHandler(e.s.handlePromote, term.ID, fgPID, promoteRequest{
		Command:  "claude",
		CWD:      e.home,
		EnvHints: map[string]string{"PATH": binDir},
	})
	if dup.Promote {
		t.Fatalf("already-attached terminal promoted twice: %+v", dup)
	}

	// 6. Codex with -p profile and -C subdir promotes cleanly on a second terminal
	//    with a real foreground child (K07).
	term2, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS:      "ws-promote",
		CWD:     e.home,
		Command: []string{bashBin, "--norc", "--noprofile", "-i"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	fg2PidFile := filepath.Join(t.TempDir(), "fg2.pid")
	if err := e.s.PTY.Input(term2.ID, []byte(fmt.Sprintf("sh -c 'echo $$ > %s; exec sleep 60'\n", fg2PidFile))); err != nil {
		t.Fatal(err)
	}
	var fg2PID int
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(fg2PidFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
				if st, ok := procid.StatMeta(pid); ok && st.Start != "" && st.PGID == st.TPGID {
					fg2PID = pid
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if fg2PID == 0 {
		t.Fatal("timed out waiting for foreground child in term2")
	}

	subDir := filepath.Join(e.home, "subproj")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	altCodexHome := filepath.Join(t.TempDir(), "alt-codex")
	codexResp := callHandler(e.s.handlePromote, term2.ID, fg2PID, promoteRequest{
		Command: "codex",
		Args:    []string{"-p", "work", "-C", subDir},
		CWD:     e.home,
		EnvHints: map[string]string{
			"PATH":       binDir,
			"CODEX_HOME": altCodexHome,
		},
	})
	if !codexResp.Promote {
		t.Fatalf("codex -p work -C subdir declined: %+v", codexResp)
	}
	if slices.Contains(codexResp.Argv, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("codex promote escalated permissions: %v", codexResp.Argv)
	}
	cm, err := store.Manifest(codexResp.Run)
	if err != nil {
		t.Fatal(err)
	}
	if !cm.InPlace || cm.CWD != subDir || cm.NativeHome != altCodexHome || cm.Autonomy != providers.AutonomyWorkspace {
		t.Fatalf("unexpected codex manifest: %+v", cm)
	}
	codexAttachParams, _ := json.Marshal(promoteAttachRequest{Run: codexResp.Run, Launch: codexResp.Launch})
	if _, err := e.s.handlePromoteAttach(context.Background(), control.Request{
		Run:      codexResp.Run,
		Terminal: term2.ID,
		Peer:     fg2PID,
		Params:   codexAttachParams,
	}); err != nil {
		t.Fatalf("codex handlePromoteAttach failed: %v", err)
	}
}

func TestAutoManageRegressionsK01K02K05K08K10(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)

	// K10: isPlainInteractiveShell rejects scripts, -c, -s, and empty Argv.
	for _, tc := range []struct {
		name string
		info procid.Info
		want bool
	}{
		{"empty_argv", procid.Info{Name: "bash"}, false},
		{"script_arg", procid.Info{Name: "bash", Argv: []string{"/bin/bash", "script.sh"}}, false},
		{"dash_dash_script", procid.Info{Name: "bash", Argv: []string{"/bin/bash", "--", "script.sh"}}, false},
		{"dash_c", procid.Info{Name: "bash", Argv: []string{"/bin/bash", "-c", "claude"}}, false},
		{"dash_s", procid.Info{Name: "bash", Argv: []string{"/bin/bash", "-s"}}, false},
		{"init_file_interactive", procid.Info{Name: "bash", Argv: []string{"/bin/bash", "--init-file", "/tmp/rc.bash", "-i"}}, true},
		{"zsh_login", procid.Info{Name: "zsh", Argv: []string{"-zsh", "-l"}}, true},
		{"trailing_double_dash", procid.Info{Name: "bash", Argv: []string{"/bin/bash", "-il", "--"}}, true},
	} {
		if got := isPlainInteractiveShell(tc.info); got != tc.want {
			t.Errorf("isPlainInteractiveShell(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// K08: providers.ExecutableInPath handles relative and empty PATH entries against shellCWD,
	//      and resolveAutoManageProfile honors explicit empty PATH and updates prof.Path.
	projDir := t.TempDir()
	relBin := filepath.Join(projDir, "node_modules", ".bin")
	if err := os.MkdirAll(relBin, 0755); err != nil {
		t.Fatal(err)
	}
	relClaude := filepath.Join(relBin, "claude")
	if err := os.WriteFile(relClaude, []byte("#!/bin/sh\nexec real --settings /tmp/w.json \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if got := providers.ExecutableInPath("claude", "./node_modules/.bin", projDir); got != relClaude {
		t.Fatalf("relative PATH lookup = %q, want %q", got, relClaude)
	}
	if got := providers.ExecutableInPath("claude", ":", relBin); got != relClaude {
		t.Fatalf("empty PATH entry lookup = %q, want %q", got, relClaude)
	}
	// Explicit empty PATH must NOT fall back to daemon PATH.
	if _, _, reason := resolveAutoManageProfile("claude", "", true, projDir, false); reason != "executable_not_found" {
		t.Fatalf("explicit empty PATH reason = %q, want executable_not_found", reason)
	}
	// Relative PATH resolves and updates prof.Path to the resolved wrapper path!
	prof, cli, reason := resolveAutoManageProfile("claude", "./node_modules/.bin", true, projDir, false)
	if reason != "" || cli != relClaude || prof.Path != relClaude {
		t.Fatalf("resolveAutoManageProfile relative wrapper: prof=%+v cli=%q reason=%q", prof, cli, reason)
	}

	// Setup a plain terminal with foreground child for K01/K02/K05 handler checks.
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash required")
	}
	fakeArgo := filepath.Join(t.TempDir(), "argo")
	if err := os.WriteFile(fakeArgo, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	e.s.Exe = fakeArgo
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("\x7fELFfake"), 0755); err != nil {
		t.Fatal(err)
	}

	_, ws, err := e.s.WS.CreateProject("am-reg", e.home)
	if err != nil {
		t.Fatal(err)
	}
	term, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS:      ws.ID,
		CWD:     e.home,
		Command: []string{bashBin, "--norc", "--noprofile", "-i"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatal(err)
	}
	fgPidFile := filepath.Join(t.TempDir(), "fg.pid")
	if err := e.s.PTY.Input(term.ID, []byte(fmt.Sprintf("sh -c 'echo $$ > %s; exec sleep 60'\n", fgPidFile))); err != nil {
		t.Fatal(err)
	}
	var fgPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(fgPidFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
				if st, ok := procid.StatMeta(pid); ok && st.Start != "" && st.PGID == st.TPGID {
					fgPID = pid
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if fgPID == 0 {
		t.Fatal("timed out waiting for foreground child")
	}

	// K05: Canceled context declines without creating any run or attaching.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	rawPlan, _ := json.Marshal(promoteRequest{
		Command:  "claude",
		Args:     []string{"--permission-mode", "plan"},
		CWD:      e.home,
		EnvHints: map[string]string{"PATH": binDir},
	})
	res, err := e.s.handlePromote(canceledCtx, control.Request{Terminal: term.ID, Peer: fgPID, Params: rawPlan})
	if err != nil {
		t.Fatal(err)
	}
	if pr := res.(promoteResponse); pr.Promote || pr.Reason != "canceled" {
		t.Fatalf("canceled handlePromote = %+v, want canceled", pr)
	}

	// K05: Unactivated pending promotion expires and deletes its unused run dir.
	oldTTL := pendingPromoteTTL
	pendingPromoteTTL = 50 * time.Millisecond
	t.Cleanup(func() { pendingPromoteTTL = oldTTL })
	res, err = e.s.handlePromote(context.Background(), control.Request{Terminal: term.ID, Peer: fgPID, Params: rawPlan})
	if err != nil {
		t.Fatal(err)
	}
	expResp := res.(promoteResponse)
	if !expResp.Promote || expResp.Run == "" {
		t.Fatalf("expected promote for TTL test: %+v", expResp)
	}
	expDir, _ := store.Dir(expResp.Run)
	waitGone := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitGone) {
		if _, serr := os.Stat(expDir); os.IsNotExist(serr) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, serr := os.Stat(expDir); !os.IsNotExist(serr) {
		t.Fatalf("expired pending promotion did not clean up run dir %s", expDir)
	}
	pendingPromoteTTL = 10 * time.Second

	// K02: --session-id sets RootSessionID; -r doctor leaves RootSessionID == "".
	explicitUUID := "11111111-2222-3333-4444-555555555555"
	rawSID, _ := json.Marshal(promoteRequest{
		Command:  "claude",
		Args:     []string{"--session-id", explicitUUID, "--permission-mode", "plan"},
		CWD:      e.home,
		EnvHints: map[string]string{"PATH": binDir},
	})
	res, err = e.s.handlePromote(context.Background(), control.Request{Terminal: term.ID, Peer: fgPID, Params: rawSID})
	if err != nil {
		t.Fatal(err)
	}
	sidResp := res.(promoteResponse)
	if !sidResp.Promote {
		t.Fatalf("claude --session-id declined: %+v", sidResp)
	}
	mSID, err := store.Manifest(sidResp.Run)
	if err != nil {
		t.Fatal(err)
	}
	if mSID.RootSessionID != explicitUUID || mSID.Autonomy != providers.AutonomyReadonly {
		t.Fatalf("claude --session-id --permission-mode plan manifest: %+v", mSID)
	}
	// Verify ControlGate blocks this restricted in-place run from calling agent.fork!
	if err := store.Write(mSID.ID, "runtime.json", model.Runtime{
		LaunchID: mSID.LaunchID, PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	forkReq := control.Request{Method: "agent.fork", Run: mSID.ID}
	if err := e.s.ControlGate(os.Getpid(), &forkReq); err == nil {
		t.Fatal("ControlGate allowed restricted in-place run (AutonomyReadonly) to call agent.fork")
	}

	// K01: s.fork refuses legacy InPlace manifest with Autonomy == "" and no verified bypass!
	legacyID := "run-legacy-fork"
	if err := store.Create(model.Manifest{
		Version: 1, ID: legacyID, Created: time.Now().UTC(), CWD: e.home, WorkspaceID: ws.ID,
		LaunchID: "l-leg", InPlace: true,
		Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude", Path: filepath.Join(binDir, "claude")},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(legacyID, "runtime.json", model.Runtime{
		LaunchID: "l-leg", PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	legacyTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws.ID, CWD: e.home, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24,
		Agent: json.RawMessage(`{"run":"run-legacy-fork","launch":"l-leg","profile":"Claude Code","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = legacyTerm
	if _, err := e.s.fork(legacyID, forkRequest{Mode: "handoff", Prompt: "hi"}); err == nil {
		t.Fatal("s.fork allowed silent bypass escalation on legacy InPlace manifest with empty Autonomy")
	}

	// K02: -r doctor leaves RootSessionID == "".
	rawResume, _ := json.Marshal(promoteRequest{
		Command:  "claude",
		Args:     []string{"-r", "doctor"},
		CWD:      e.home,
		EnvHints: map[string]string{"PATH": binDir},
	})
	res, err = e.s.handlePromote(context.Background(), control.Request{Terminal: term.ID, Peer: fgPID, Params: rawResume})
	if err != nil {
		t.Fatal(err)
	}
	resResp := res.(promoteResponse)
	if !resResp.Promote {
		t.Fatalf("claude -r doctor declined: %+v", resResp)
	}
	mRes, err := store.Manifest(resResp.Run)
	if err != nil {
		t.Fatal(err)
	}
	if mRes.RootSessionID != "" {
		t.Fatalf("claude -r doctor should leave RootSessionID empty, got %q", mRes.RootSessionID)
	}
}

func TestAutoManagePageEvents(t *testing.T) {
	pinned := true
	attached := pageEvent(&ptyd.Event{
		Type:   "agent-attached",
		ID:     "t1",
		Run:    "r1",
		Agent:  json.RawMessage(`{"run":"r1","engine":"claude"}`),
		Title:  "Claude Code",
		Pinned: &pinned,
	})
	a, ok := attached.(pageAgentAttachedEvent)
	if !ok || a.Type != "agent-attached" || a.Run != "r1" || a.Title != "Claude Code" || !a.Pinned {
		t.Fatalf("pageEvent agent-attached: %#v", attached)
	}

	released := pageEvent(&ptyd.Event{
		Type:    "agent-released",
		ID:      "t1",
		Run:     "r1",
		Title:   "bash",
		Pinned:  &pinned,
		Command: []string{"/bin/bash", "-l"},
	})
	r, ok := released.(pageAgentReleasedEvent)
	if !ok || r.Type != "agent-released" || r.Run != "r1" || r.Title != "bash" || !r.Pinned {
		t.Fatalf("pageEvent agent-released: %#v", released)
	}
}

func TestAutoManageEndToEndWithControlGate(t *testing.T) {
	if isolate(t) {
		return
	}
	// A worker-exported task ID legitimately disables auto-manage; this fixture
	// models a fresh interactive shell rather than a nested task.
	t.Setenv("LOOM_TASK_ID", "")
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash required")
	}
	e := newEnv(t)

	goBin := "go"
	if root := runtime.GOROOT(); root != "" {
		if cand := filepath.Join(root, "bin", "go"); func() bool { _, err := os.Stat(cand); return err == nil }() {
			goBin = cand
		}
	}
	tmp := t.TempDir()
	argoBin := filepath.Join(tmp, "argo")
	build := exec.Command(goBin, "build", "-tags=argo_test_bin", "-o", argoBin, "../../cmd/loomd")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/loomd: %v\n%s", err, out)
	}
	e.s.Exe = argoBin

	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	recordFile := filepath.Join(tmp, "claude-record.txt")
	releaseFile := filepath.Join(tmp, "release.gate")
	claudeScript := fmt.Sprintf(`#!/bin/sh
printf 'RUN=%%s\nLAUNCH=%%s\nCUSTOM=%%s\nARGS=%%s\n' "$LOOM_RUN_ID" "$LOOM_LAUNCH_ID" "$USER_INLINE" "$*" > %q
while [ ! -f %q ]; do sleep 0.02; done
exit 7
`, recordFile, releaseFile)
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeScript), 0755); err != nil {
		t.Fatal(err)
	}

	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterAutoManageControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	term, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS:      "ws-e2e",
		CWD:     e.home,
		Command: []string{bashBin, "--norc", "--noprofile", "-i"},
		Env: []string{
			"HOME=" + e.home,
			"XDG_STATE_HOME=" + os.Getenv("XDG_STATE_HOME"),
			"XDG_CONFIG_HOME=" + os.Getenv("XDG_CONFIG_HOME"),
			"XDG_CACHE_HOME=" + os.Getenv("XDG_CACHE_HOME"),
			"PATH=" + testisolate.Path(binDir),
		},
		Cols: 80,
		Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}

	afterFile := filepath.Join(tmp, "after.txt")
	cmdLine := fmt.Sprintf("SHELL_PID=$$; USER_INLINE=myval %q _auto -- claude --model opus \"fix bug\"; echo \"EC=$? SAME_SHELL=$([ $$ -eq $SHELL_PID ] && echo yes || echo no)\" > %q\n", argoBin, afterFile)
	if err := e.s.PTY.Input(term.ID, []byte(cmdLine)); err != nil {
		t.Fatal(err)
	}

	var record string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(recordFile); err == nil && len(b) > 0 {
			record = string(b)
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if record == "" {
		t.Fatal("timed out waiting for fake claude via argo _auto")
	}
	if !strings.Contains(record, "CUSTOM=myval\n") {
		t.Fatalf("inline user env lost: %s", record)
	}
	if strings.Contains(record, "--dangerously-skip-permissions") {
		t.Fatalf("in-place promote escalated permissions: %s", record)
	}
	if !strings.Contains(record, "--plugin-dir") || !strings.Contains(record, "--model opus fix bug") {
		t.Fatalf("merged claude args missing expected flags: %s", record)
	}
	var runID string
	for _, line := range strings.Split(record, "\n") {
		if v, ok := strings.CutPrefix(line, "RUN="); ok {
			runID = strings.TrimSpace(v)
		}
	}
	if runID == "" {
		t.Fatalf("missing LOOM_RUN_ID in promoted CLI env: %s", record)
	}

	liveInfo, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	var liveAgent struct {
		Run    string `json:"run"`
		Engine string `json:"engine"`
	}
	if err := json.Unmarshal(liveInfo.Agent, &liveAgent); err != nil || liveAgent.Run != runID || liveAgent.Engine != "claude" {
		t.Fatalf("live terminal Agent metadata mismatch: raw=%s err=%v want run=%s", liveInfo.Agent, err, runID)
	}

	if err := os.WriteFile(releaseFile, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	var after string
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(afterFile); err == nil && len(b) > 0 {
			after = strings.TrimSpace(string(b))
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after != "EC=7 SAME_SHELL=yes" {
		t.Fatalf("after in-place exit: got %q, want \"EC=7 SAME_SHELL=yes\"", after)
	}

	afterInfo, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.Alive || len(afterInfo.Agent) != 0 || len(afterInfo.EndedAgent) == 0 {
		t.Fatalf("terminal did not cleanly demote: %+v", afterInfo)
	}
	var rt model.Runtime
	if err := store.Read(runID, "runtime.json", &rt); err != nil {
		t.Fatalf("read runtime.json: %v", err)
	}
	if rt.Exited == nil || rt.ExitCode == nil || *rt.ExitCode != 7 {
		t.Fatalf("runtime.json exit mismatch: %+v", rt)
	}
}
