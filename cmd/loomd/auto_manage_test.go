package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/server"
	"loom/internal/testisolate"
	"loom/internal/workspace"
)

func TestAutoManageParseArgs(t *testing.T) {
	check, alias, cmd, rest, err := parseAutoManageArgs([]string{"--", "claude", "--model", "opus"})
	if err != nil || check || alias || cmd != "claude" || !slices.Equal(rest, []string{"--model", "opus"}) {
		t.Fatalf("plain parse: check=%v alias=%v cmd=%q rest=%v err=%v", check, alias, cmd, rest, err)
	}
	check, alias, cmd, rest, err = parseAutoManageArgs([]string{"--check", "--alias", "--", "mycc", "-r"})
	if err != nil || !check || !alias || cmd != "mycc" || !slices.Equal(rest, []string{"-r"}) {
		t.Fatalf("check+alias parse: check=%v alias=%v cmd=%q rest=%v err=%v", check, alias, cmd, rest, err)
	}
	for _, bad := range [][]string{nil, {"claude"}, {"--"}, {"--unknown", "--", "claude"}} {
		if _, _, _, _, err := parseAutoManageArgs(bad); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}
}

func TestAutoManageMergeEnvPreservesUserVars(t *testing.T) {
	base := []string{
		"PATH=/venv/bin:/usr/bin",
		"VIRTUAL_ENV=/venv",
		"HTTP_PROXY=http://127.0.0.1:8080",
		"LOOM_TERMINAL_ID=t123",
		"HC_TERMINAL_ID=hc-1",
	}
	overlay := []string{
		"LOOM_RUN_ID=run-abc",
		"LOOM_LAUNCH_ID=launch-xyz",
		"CLAUDE_CODE_TASK_LIST_ID=run-abc",
	}
	merged := mergeEnv(base, overlay)
	want := map[string]string{
		"PATH":                     "/venv/bin:/usr/bin",
		"VIRTUAL_ENV":              "/venv",
		"HTTP_PROXY":               "http://127.0.0.1:8080",
		"LOOM_TERMINAL_ID":         "t123",
		"HC_TERMINAL_ID":           "hc-1",
		"LOOM_RUN_ID":              "run-abc",
		"LOOM_LAUNCH_ID":           "launch-xyz",
		"CLAUDE_CODE_TASK_LIST_ID": "run-abc",
	}
	got := map[string]string{}
	for _, e := range merged {
		k, v, _ := strings.Cut(e, "=")
		got[k] = v
	}
	for k, wv := range want {
		if got[k] != wv {
			t.Errorf("%s = %q, want %q", k, got[k], wv)
		}
	}
}

func TestAutoManageLocalGuards(t *testing.T) {
	// Under go test, stdin/stdout are pipes (not TTY), so local eligibility is false.
	t.Setenv("LOOM_TERMINAL_ID", "t1")
	t.Setenv("ARGO_NO_AUTO_MANAGE", "")
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	t.Setenv("TMUX", "")
	t.Setenv("STY", "")
	if autoManageLocalEligible() {
		t.Fatal("non-TTY test harness should not pass autoManageLocalEligible")
	}
}

func TestAutoManageFallbackExecAndCheckMode(t *testing.T) {
	// Use sharedLoomd so cmd/loomd tests reuse one build and clean up via TestMain.
	tmp := t.TempDir()
	argoBin := sharedLoomd(t)

	fakeDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(fakeDir, 0755); err != nil {
		t.Fatal(err)
	}
	fakeCLI := filepath.Join(fakeDir, "fakecli")
	script := "#!/bin/sh\necho \"FALLBACK:$CUSTOM_VAR:$*\"\nexit 42\n"
	if err := os.WriteFile(fakeCLI, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	// 1. Normal mode: non-TTY / unreachable daemon falls back transparently,
	//    preserving env, arguments, and exact exit code 42.
	cmd := exec.Command(argoBin, "_auto", "--", "fakecli", "hello", "world")
	cmd.Env = []string{
		"PATH=" + testisolate.Path(fakeDir),
		"HOME=" + tmp,
		"XDG_STATE_HOME=" + filepath.Join(tmp, "state"),
		"LOOM_TERMINAL_ID=t-test",
		"CUSTOM_VAR=kept",
	}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !strings.Contains(string(out), "FALLBACK:kept:hello world") {
		t.Fatalf("fallback output=%q err=%v", string(out), err)
	}
	if !execErrExitCode(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("fallback exit code: err=%v, want exit 42", err)
	}

	// 2. Relative PATH (exec.ErrDot): falls back and executes ./bin/fakecli
	//    instead of exiting 127.
	relCmd := exec.Command(argoBin, "_auto", "--", "fakecli", "rel-arg")
	relCmd.Dir = tmp
	relCmd.Env = []string{
		"PATH=./bin:" + testisolate.Path(),
		"HOME=" + tmp,
		"XDG_STATE_HOME=" + filepath.Join(tmp, "state"),
		"LOOM_TERMINAL_ID=t-test",
		"CUSTOM_VAR=rel",
	}
	relOut, relErr := relCmd.CombinedOutput()
	var relExit *exec.ExitError
	if relErr == nil || !strings.Contains(string(relOut), "FALLBACK:rel:rel-arg") {
		t.Fatalf("relative PATH fallback output=%q err=%v", string(relOut), relErr)
	}
	if !execErrExitCode(relErr, &relExit) || relExit.ExitCode() != 42 {
		t.Fatalf("relative PATH fallback exit code: err=%v, want exit 42", relErr)
	}

	// 3. --check mode exits 1 without executing fakecli.
	chk := exec.Command(argoBin, "_auto", "--check", "--", "fakecli", "hello")
	chk.Env = cmd.Env
	chkOut, chkErr := chk.CombinedOutput()
	if chkErr == nil {
		t.Fatalf("--check unexpectedly exited 0: %q", string(chkOut))
	}
	if strings.Contains(string(chkOut), "FALLBACK") {
		t.Fatalf("--check executed fallback command: %q", string(chkOut))
	}
}

func TestAutoManageEndToEndInPlacePromoteAndDemote(t *testing.T) {
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash required")
	}

	// Short path under /tmp for Unix socket path length limits.
	base, err := os.MkdirTemp("/tmp", "argo-e2e-am-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	home := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	configDir := filepath.Join(base, "config")
	cacheDir := filepath.Join(base, "cache")
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{home, stateDir, configDir, cacheDir, binDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	argoBin := sharedLoomd(t)

	// Fake claude script that records its env, argv, and waits briefly before exiting 7.
	recordFile := filepath.Join(base, "claude-record.txt")
	releaseFile := filepath.Join(base, "release.gate")
	fakeClaude := filepath.Join(binDir, "claude")
	claudeScript := fmt.Sprintf(`#!/bin/sh
printf 'RUN=%%s\nLAUNCH=%%s\nCUSTOM=%%s\nARGS=%%s\n' "$LOOM_RUN_ID" "$LOOM_LAUNCH_ID" "$USER_INLINE" "$*" > %q
while [ ! -f %q ]; do sleep 0.02; done
exit 7
`, recordFile, releaseFile)
	if err := os.WriteFile(fakeClaude, []byte(claudeScript), 0755); err != nil {
		t.Fatal(err)
	}

	// Start real ptyd.Server.
	ptyd.IgnoreOuterScopeForTest()
	ptySock, err := ptyd.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	ps := ptyd.NewServer()
	if err := ps.Listen(ptySock); err != nil {
		t.Fatal(err)
	}
	go ps.Serve()
	t.Cleanup(ps.Close)
	ptyClient := &ptyd.Client{Socket: ptySock}

	// Start real server.Server + control.Server with ControlGate & RegisterAutoManageControl.
	wsStore, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New("test-token", wsStore, ptyClient, nil, argoBin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	ctrl := control.NewServer()
	// ControlGate's full cgroup-isolated check is covered in internal/server's
	// TestAutoManageEndToEndWithControlGate; here we verify cmd/loomd's _auto +
	// _agent InPlace exec/detach/exit loop directly against real ptyd + server.
	srv.RegisterAutoManageControl(ctrl)
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	// Create a real plain interactive bash terminal.
	term, err := ptyClient.Create(ptyd.CreateSpec{
		WS:      "ws-e2e",
		CWD:     home,
		Command: []string{bashBin, "--norc", "--noprofile", "-i"},
		Env: []string{
			"HOME=" + home,
			"XDG_STATE_HOME=" + stateDir,
			"XDG_CONFIG_HOME=" + configDir,
			"XDG_CACHE_HOME=" + cacheDir,
			"PATH=" + testisolate.Path(binDir),
		},
		Cols: 80,
		Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Capture parent shell PID & run argo _auto in foreground with inline env var, then record $? and $$ after exit.
	afterFile := filepath.Join(base, "after.txt")
	cmdLine := fmt.Sprintf("SHELL_PID=$$; USER_INLINE=myval %q _auto -- claude --model opus \"fix bug\"; echo \"EC=$? SAME_SHELL=$([ $$ -eq $SHELL_PID ] && echo yes || echo no)\" > %q\n", argoBin, afterFile)
	if err := ptyClient.Input(term.ID, []byte(cmdLine)); err != nil {
		t.Fatal(err)
	}

	// Wait until fake claude starts and writes its record.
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
		t.Fatalf("timed out waiting for fake claude to start via argo _auto")
	}

	// Verify promoted run metadata while CLI is still live.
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

	liveInfo, err := ptyClient.Get(term.ID)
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

	// Let fake claude exit with code 7 and wait for the parent shell to resume seamlessly!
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

	// Verify terminal cleanly demoted back to plain shell (Agent cleared, EndedAgent set) and runtime.json recorded exit 7!
	afterInfo, err := ptyClient.Get(term.ID)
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

func execErrExitCode(err error, dst **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*dst = ee
		return true
	}
	return false
}
