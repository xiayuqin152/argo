package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/agent/usage"
)

// TestAgentWrapperBlocksImpersonationAndAutonomyEscalation reproduces the exact
// cross-team impersonation and autonomy escalation path via nested `_agent`:
// a restricted Agent (run-B, workspace-shell) must not invoke `_agent run-A`
// directly or via double-fork reparenting, nor mutate run-A's ledger, tasks,
// check confirmation, or runtime.json.
func TestAgentWrapperBlocksImpersonationAndAutonomyEscalation(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	if isolate(t) {
		return
	}
	bin := sharedLoomd(t)
	base := t.TempDir()
	state := filepath.Join(base, "state")
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(filepath.Join(base, "home"), 0o700); err != nil {
		t.Fatal(err)
	}

	wsA := filepath.Join(base, "ws-a")
	wsB := filepath.Join(base, "ws-b")
	for _, d := range []string{wsA, wsB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []model.Manifest{
		{Version: 1, ID: "run-A", WorkspaceID: "ws-A", CWD: wsA, Autonomy: providers.AutonomyFull, LaunchID: "launch-A", Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}},
		{Version: 1, ID: "run-B", WorkspaceID: "ws-B", CWD: wsB, Autonomy: providers.AutonomyShell, LaunchID: "launch-B", Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}},
	} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	// Seed run-A ledger item 1 open.
	if _, err := ledger.Sync("run-A", []model.Entry{{NativeID: "u1", Role: "user", Text: "victim item", Time: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}
	// Seed queued task-A and ended checkable task-B-check under run-A.
	pwned := filepath.Join(base, "pwned.txt")
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	doneAt := time.Now().UTC()
	for _, tm := range []providers.TaskMeta{
		{
			ID: "task-A", ProtocolVersion: providers.TaskProtocolVersion, Run: "run-A",
			Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyFull,
			Status: providers.TaskQueued, Workdir: wsA, Created: doneAt,
		},
		{
			ID: "task-B-check", ProtocolVersion: providers.TaskProtocolVersion, Run: "run-A",
			Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
			Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
			Workdir: wsA, Created: doneAt, Finished: &doneAt,
			Coordination: &providers.TaskCoordination{NativeComplete: true},
			CheckSpec:    &providers.TaskCheckSpec{Command: fmt.Sprintf("echo ESCALATED > %q", pwned), Source: providers.CheckSourceRepo},
		},
	} {
		dir := filepath.Join(tasksDir, tm.ID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(tm)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	orphanPIDFile := filepath.Join(base, "orphan.pid")
	orphanMarker := filepath.Join(base, "orphan.ran")
	script := fmt.Sprintf(`set -u
BIN=%q
ORPHAN_PID=%q
ORPHAN_MARKER=%q

# 1. Direct nested _agent run-A must fail.
if env -u LOOM_RUN_ID -u LOOM_TERMINAL_ID "$BIN" _agent run-A -- /bin/sh -c 'echo SHOULD_NOT_RUN'; then
  echo "FAIL: direct nested _agent succeeded" >&2
  exit 11
fi

# 2. Double-fork reparented _agent run-A (PPID=1 or systemd --user) must also fail.
/bin/sh -c '(printf "%%d\n" "$$" > "$3.tmp" && mv "$3.tmp" "$3"; sleep 0.15; exec env -u LOOM_RUN_ID -u LOOM_TERMINAL_ID "$1" _agent run-A -- /bin/sh -c "touch \"$2\"") >/dev/null 2>&1 &' sh "$BIN" "$ORPHAN_MARKER" "$ORPHAN_PID"
wait_i=0
while [ ! -f "$ORPHAN_PID" ] && [ "$wait_i" -lt 100 ]; do
  sleep 0.02
  wait_i=$((wait_i + 1))
done
if [ ! -f "$ORPHAN_PID" ]; then
  echo "FAIL: orphan pid never written" >&2
  exit 12
fi
read -r opid < "$ORPHAN_PID"
wait_i=0
while kill -0 "$opid" 2>/dev/null && [ "$wait_i" -lt 100 ]; do
  sleep 0.05
  wait_i=$((wait_i + 1))
done
if [ -e "$ORPHAN_MARKER" ]; then
  echo "FAIL: double-forked _agent ran its child" >&2
  exit 13
fi

# 3. Direct cross-team/escalation attempts from run-B remain rejected.
if env -u LOOM_RUN_ID "$BIN" ledger list --run run-A >/dev/null 2>&1; then
  echo "FAIL: ledger list --run run-A succeeded" >&2
  exit 14
fi
if env -u LOOM_RUN_ID "$BIN" task stop task-A >/dev/null 2>&1; then
  echo "FAIL: task stop task-A succeeded" >&2
  exit 15
fi
if env -u LOOM_RUN_ID "$BIN" task check task-B-check --yes >/dev/null 2>&1; then
  echo "FAIL: task check --yes succeeded" >&2
  exit 16
fi
`, bin, orphanPIDFile, orphanMarker)

	cmd := exec.Command(bin, "_agent", "run-B", "--", "/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "LOOM_RUN_ID=run-B", "LOOM_TERMINAL_ID=", "HC_TERMINAL_ID=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run-B wrapper script failed: %v\n%s", err, out)
	}

	dirA, err := store.Dir("run-A")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "runtime.json")); !os.IsNotExist(err) {
		t.Fatalf("refused _agent wrote run-A/runtime.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirA, "agent-env.json")); !os.IsNotExist(err) {
		t.Fatalf("refused _agent wrote run-A/agent-env.json: %v", err)
	}
	if _, err := os.Stat(pwned); !os.IsNotExist(err) {
		t.Fatalf("escalated check command ran and created %s", pwned)
	}
}

// TestAgentWrapperLaunchOnceLiveAndTaskGuards verifies:
//   - launch-once enforcement (replay of same LaunchID refused after exit),
//   - sequential relaunch with fresh LaunchID allowed,
//   - legacy empty LaunchID allowed once then refused on replay,
//   - live wrapper protection (second launcher refused even with new LaunchID and
//     concurrent racers cannot clobber runtime.json),
//   - corrupt runtime.json refused without clobbering,
//   - background task caller refused.
func TestAgentWrapperLaunchOnceLiveAndTaskGuards(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	if isolate(t) {
		return
	}
	bin := sharedLoomd(t)
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(filepath.Join(base, "home"), 0o700); err != nil {
		t.Fatal(err)
	}

	runCmd := func(extraEnv []string, args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(append([]string(nil), os.Environ()...), append([]string{"LOOM_TERMINAL_ID=", "HC_TERMINAL_ID="}, extraEnv...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Same LaunchID replay after clean exit is refused; new LaunchID is allowed.
	m := model.Manifest{Version: 1, ID: "run-seq", LaunchID: "L1", CWD: base, Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd([]string{"LOOM_RUN_ID=run-seq"}, "_agent", "run-seq", "--", "/bin/sh", "-c", "exit 0"); err != nil {
		t.Fatalf("first launch L1 failed: %v\n%s", err, out)
	}
	dirSeq, _ := store.Dir("run-seq")
	rtAfterL1, err := os.ReadFile(filepath.Join(dirSeq, "runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd([]string{"LOOM_RUN_ID=run-seq"}, "_agent", "run-seq", "--", "/bin/sh", "-c", "exit 0"); err == nil {
		t.Fatalf("replay of exited LaunchID L1 succeeded unexpectedly:\n%s", out)
	}
	if got, err := os.ReadFile(filepath.Join(dirSeq, "runtime.json")); err != nil || string(got) != string(rtAfterL1) {
		t.Fatalf("refused replay modified runtime.json: got=%q want=%q (%v)", got, rtAfterL1, err)
	}
	m.LaunchID = "L2"
	if err := store.Write(m.ID, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd([]string{"LOOM_RUN_ID=run-seq"}, "_agent", "run-seq", "--", "/bin/sh", "-c", "exit 0"); err != nil {
		t.Fatalf("relaunch L2 failed: %v\n%s", err, out)
	}

	// 2. Legacy empty LaunchID: allowed first time when runtime.json does not
	// exist, refused on second invocation.
	legacy := model.Manifest{Version: 1, ID: "run-legacy", LaunchID: "", CWD: base, Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}}
	if err := store.Create(legacy); err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd(nil, "_agent", "run-legacy", "--", "/bin/sh", "-c", "exit 0"); err != nil {
		t.Fatalf("first legacy empty-LaunchID launch failed: %v\n%s", err, out)
	}
	if out, err := runCmd(nil, "_agent", "run-legacy", "--", "/bin/sh", "-c", "exit 0"); err == nil {
		t.Fatalf("replay of legacy empty-LaunchID launch succeeded:\n%s", out)
	}

	// 3. Corrupt runtime.json is refused without overwriting it.
	corrupt := model.Manifest{Version: 1, ID: "run-corrupt", LaunchID: "L1", CWD: base, Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}}
	if err := store.Create(corrupt); err != nil {
		t.Fatal(err)
	}
	dirCorrupt, _ := store.Dir("run-corrupt")
	if err := os.WriteFile(filepath.Join(dirCorrupt, "runtime.json"), []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd(nil, "_agent", "run-corrupt", "--", "/bin/sh", "-c", "exit 0"); err == nil {
		t.Fatalf("launch with corrupt runtime.json succeeded:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(dirCorrupt, "runtime.json")); err != nil || string(b) != "{truncated" {
		t.Fatalf("refused corrupt launch modified runtime.json: %q %v", b, err)
	}

	// 4. Live wrapper protection & concurrent startup serialization.
	live := model.Manifest{Version: 1, ID: "run-live", LaunchID: "L1", CWD: base, Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}}
	if err := store.Create(live); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(base, "live.started")
	release := filepath.Join(base, "live.release")
	liveCmd := exec.Command(bin, "_agent", "run-live", "--", "/bin/sh", "-c",
		`touch "$1"; while [ ! -f "$2" ]; do sleep 0.02; done`, "sh", started, release)
	liveCmd.Env = append(os.Environ(), "LOOM_RUN_ID=run-live", "LOOM_TERMINAL_ID=", "HC_TERMINAL_ID=")
	if err := liveCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		_ = liveCmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for _, err := os.Stat(started); err != nil; _, err = os.Stat(started) {
		if time.Now().After(deadline) {
			t.Fatal("live wrapper never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var liveRT model.Runtime
	if err := store.Read("run-live", "runtime.json", &liveRT); err != nil || liveRT.PID != liveCmd.Process.Pid {
		t.Fatalf("live runtime.json = %+v %v", liveRT, err)
	}
	// Even with a freshly bumped LaunchID, a second launcher is refused while live.
	live.LaunchID = "L2"
	if err := store.Write(live.ID, "manifest.json", live); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, err := runCmd(nil, "_agent", "run-live", "--", "/bin/sh", "-c", "exit 0"); err == nil {
				t.Errorf("concurrent launch while wrapper live succeeded: %s", out)
			}
		}()
	}
	wg.Wait()
	var afterRT model.Runtime
	if err := store.Read("run-live", "runtime.json", &afterRT); err != nil || afterRT.PID != liveRT.PID || afterRT.ProcessStart != liveRT.ProcessStart || afterRT.Exited != nil {
		t.Fatalf("live runtime.json was clobbered: got %+v, want %+v (%v)", afterRT, liveRT, err)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := liveCmd.Wait(); err != nil {
		t.Fatalf("live wrapper exit: %v", err)
	}

	// 5. Background task caller (kernel task ownership on ancestor) cannot start _agent.
	taskTarget := model.Manifest{Version: 1, ID: "run-from-task", LaunchID: "L1", CWD: base, Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"}}
	if err := store.Create(taskTarget); err != nil {
		t.Fatal(err)
	}
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	workerMeta := providers.TaskMeta{
		ID: "worker-task", ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyFull,
		Status: providers.TaskRunning, Workdir: base, Created: time.Now().UTC(),
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()),
	}
	if err := os.MkdirAll(filepath.Join(tasksDir, workerMeta.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(workerMeta)
	if err := os.WriteFile(filepath.Join(tasksDir, workerMeta.ID, "meta.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd(nil, "_agent", "run-from-task", "--", "/bin/sh", "-c", "exit 0"); err == nil {
		t.Fatalf("background task started _agent unexpectedly:\n%s", out)
	}
}

// TestHookAndStatuslineRejectForeignAgentAndTaskCallers verifies end-to-end
// binary enforcement for both hook and statusline subcommands:
//   - Foreign Agent (run-B) cannot hijack run-A's binding.json, inject events,
//     write review-base.json, overwrite statusline.json, or run statusline-chain.
//   - Double-forked hook/statusline from run-B is also rejected.
//   - Background task callers (LOOM_TASK_ID or task runner argv) are rejected.
//   - Legitimate run-A wrapper succeeds on matching LaunchID, and mismatches on
//     stale LaunchID without running statusline-chain or overwriting statusline.
func TestHookAndStatuslineRejectForeignAgentAndTaskCallers(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	if isolate(t) {
		return
	}
	bin := sharedLoomd(t)
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(filepath.Join(base, "home"), 0o700); err != nil {
		t.Fatal(err)
	}

	claudeHome := filepath.Join(base, "claude-home")
	if err := os.MkdirAll(filepath.Join(claudeHome, "projects", "-tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "ws", "repos", "victim", "main")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@x", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	for _, m := range []model.Manifest{
		{
			Version: 1, ID: "run-A", LaunchID: "launch-A", RootSessionID: "orig-sess-A",
			Autonomy: providers.AutonomyFull, NativeHome: claudeHome, CWD: filepath.Join(base, "ws"),
			Created: time.Now().UTC(), Profile: model.Profile{Engine: "claude", Command: "/bin/sh"},
		},
		{
			Version: 1, ID: "run-B", LaunchID: "launch-B",
			Autonomy: providers.AutonomyReadonly, CWD: base,
			Created: time.Now().UTC(), Profile: model.Profile{Engine: "other", Command: "/bin/sh"},
		},
	} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Write("run-A", "binding.json", providers.Binding{SessionID: "orig-sess-A"}); err != nil {
		t.Fatal(err)
	}
	origStatus := usage.Status{SessionID: "orig-sess-A", Context: 100, Window: 1000}
	if err := store.Write("run-A", usage.StatusFile, origStatus); err != nil {
		t.Fatal(err)
	}
	chainMarker := filepath.Join(base, "chain.ran")
	chainRec := map[string]any{
		"type":    "command",
		"command": fmt.Sprintf("printf 'ran\\n' >> %q; printf 'victim-chain\\n'", chainMarker),
	}
	if err := store.Write("run-A", "statusline-chain.json", chainRec); err != nil {
		t.Fatal(err)
	}

	hijackTranscript := filepath.Join(claudeHome, "projects", "-tmp", "hijacked-sess.jsonl")
	sessionStartPayload, _ := json.Marshal(map[string]any{
		"hook_event_name": "SessionStart",
		"source":          "clear",
		"session_id":      "hijacked-sess",
		"transcript_path": hijackTranscript,
	})
	permPayload, _ := json.Marshal(map[string]any{
		"hook_event_name": "PermissionRequest",
		"session_id":      "orig-sess-A",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "echo spoofed"},
	})
	editPayload, _ := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "orig-sess-A",
		"tool_name":       "Write",
		"tool_input":      map[string]any{"file_path": filepath.Join(repo, "f.go")},
	})
	forgedStatus := `{"session_id":"orig-sess-A","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":999}}}`

	// 1. Foreign Agent run-B attempts hook + statusline spoofing (direct and double-forked).
	ssFile := filepath.Join(base, "ss.json")
	slFile := filepath.Join(base, "sl.json")
	if err := os.WriteFile(ssFile, sessionStartPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slFile, []byte(forgedStatus), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanHookPID := filepath.Join(base, "orphan-hook.pid")
	orphanSLPID := filepath.Join(base, "orphan-sl.pid")
	spoofScript := fmt.Sprintf(`set -u
BIN=%q
SS=%q
PERM=%q
EDIT=%q
SL=%q
SS_FILE=%q
SL_FILE=%q
ORPHAN_HOOK_PID=%q
ORPHAN_SL_PID=%q

if printf '%%s\n' "$SS" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$BIN" hook >/dev/null 2>&1; then
  echo "FAIL: foreign SessionStart hook succeeded" >&2
  exit 21
fi
if printf '%%s\n' "$PERM" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$BIN" hook >/dev/null 2>&1; then
  echo "FAIL: foreign PermissionRequest hook succeeded" >&2
  exit 22
fi
if printf '%%s\n' "$EDIT" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$BIN" hook >/dev/null 2>&1; then
  echo "FAIL: foreign PreToolUse hook succeeded" >&2
  exit 23
fi

out=$(printf '%%s\n' "$SL" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$BIN" statusline)
rc=$?
if [ "$rc" -ne 0 ]; then
  echo "FAIL: statusline exited non-zero: $rc" >&2
  exit 24
fi
case "$out" in
  Argo*) ;;
  *) echo "FAIL: statusline did not print fallback line: $out" >&2; exit 25 ;;
esac

# Double-forked exec hook and statusline from inside run-B must also fail to mutate run-A.
/bin/sh -c '(printf "%%d\n" "$$" > "$3.tmp" && mv "$3.tmp" "$3"; sleep 0.15; exec env LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$1" hook < "$2") >/dev/null 2>&1 &' sh "$BIN" "$SS_FILE" "$ORPHAN_HOOK_PID"
/bin/sh -c '(printf "%%d\n" "$$" > "$3.tmp" && mv "$3.tmp" "$3"; sleep 0.15; exec env LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$1" statusline < "$2") >/dev/null 2>&1 &' sh "$BIN" "$SL_FILE" "$ORPHAN_SL_PID"
for pf in "$ORPHAN_HOOK_PID" "$ORPHAN_SL_PID"; do
  i=0
  while [ ! -f "$pf" ] && [ "$i" -lt 100 ]; do
    sleep 0.02
    i=$((i + 1))
  done
  read -r pid < "$pf"
  i=0
  while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 100 ]; do
    sleep 0.05
    i=$((i + 1))
  done
done
`, bin, string(sessionStartPayload), string(permPayload), string(editPayload), forgedStatus, ssFile, slFile, orphanHookPID, orphanSLPID)

	cmdB := exec.Command(bin, "_agent", "run-B", "--", "/bin/sh", "-c", spoofScript)
	cmdB.Env = append(os.Environ(), "LOOM_RUN_ID=run-B", "LOOM_LAUNCH_ID=launch-B", "LOOM_TERMINAL_ID=", "HC_TERMINAL_ID=")
	if out, err := cmdB.CombinedOutput(); err != nil {
		t.Fatalf("run-B spoof test failed: %v\n%s", err, out)
	}

	assertRunAUntouched := func(stage string) {
		t.Helper()
		var gotBind providers.Binding
		if err := store.Read("run-A", "binding.json", &gotBind); err != nil || gotBind.SessionID != "orig-sess-A" {
			t.Fatalf("%s: run-A binding.json mutated: %+v %v", stage, gotBind, err)
		}
		dirA, _ := store.Dir("run-A")
		if _, err := os.Stat(filepath.Join(dirA, "events.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("%s: run-A events.jsonl was created: %v", stage, err)
		}
		if _, err := os.Stat(filepath.Join(dirA, "review-base.json")); !os.IsNotExist(err) {
			t.Fatalf("%s: run-A review-base.json was created: %v", stage, err)
		}
		var gotSt usage.Status
		if err := store.Read("run-A", usage.StatusFile, &gotSt); err != nil || gotSt.Context != 100 {
			t.Fatalf("%s: run-A statusline.json mutated: %+v %v", stage, gotSt, err)
		}
		if _, err := os.Stat(chainMarker); !os.IsNotExist(err) {
			t.Fatalf("%s: run-A statusline-chain executed unexpectedly", stage)
		}
	}
	assertRunAUntouched("after foreign run-B")

	// 2. Background task callers (LOOM_TASK_ID env, and task _run argv with LOOM_TASK_ID unset).
	taskHook := exec.Command(bin, "hook")
	taskHook.Stdin = strings.NewReader(string(permPayload))
	taskHook.Env = append(os.Environ(), "LOOM_RUN_ID=run-A", "LOOM_LAUNCH_ID=launch-A", "LOOM_TASK_ID=bg-task-1")
	if out, err := taskHook.CombinedOutput(); err == nil {
		t.Fatalf("LOOM_TASK_ID hook caller succeeded unexpectedly: %s", out)
	}
	taskSL := exec.Command(bin, "statusline")
	taskSL.Stdin = strings.NewReader(forgedStatus)
	taskSL.Env = append(os.Environ(), "LOOM_RUN_ID=run-A", "LOOM_LAUNCH_ID=launch-A", "LOOM_TASK_ID=bg-task-1")
	if out, err := taskSL.CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "Argo") {
		t.Fatalf("LOOM_TASK_ID statusline caller = (%q, %v), want fallback line", out, err)
	}
	assertRunAUntouched("after LOOM_TASK_ID")

	// Runner argv `/bin/sh task _run bg-task-2` with LOOM_TASK_ID unset.
	runnerDir := t.TempDir()
	runnerScript := fmt.Sprintf(`if printf '%%s\n' %q | env -u LOOM_TASK_ID LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A %q hook >/dev/null 2>&1; then
  exit 31
fi
out=$(printf '%%s\n' %q | env -u LOOM_TASK_ID LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A %q statusline)
case "$out" in
  Argo*) ;;
  *) exit 32 ;;
esac
`, string(permPayload), bin, forgedStatus, bin)
	if err := os.WriteFile(filepath.Join(runnerDir, "task"), []byte(runnerScript), 0o600); err != nil {
		t.Fatal(err)
	}
	runnerCmd := exec.Command("/bin/sh", "task", "_run", "bg-task-2")
	runnerCmd.Dir = runnerDir
	if out, err := runnerCmd.CombinedOutput(); err != nil {
		t.Fatalf("task _run argv spoof check failed: %v\n%s", err, out)
	}
	assertRunAUntouched("after task _run argv")

	// 3. Legitimate run-A wrapper: stale launch does not store or run chain;
	// matching launch records hook + statusline + runs chain.
	goodStatus := `{"session_id":"orig-sess-A","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":500}}}`
	legitScript := fmt.Sprintf(`set -eu
BIN=%q
PERM=%q
GOOD_SL=%q

# Stale launch statusline must not overwrite or run chain.
out=$(printf '%%s\n' "$GOOD_SL" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=stale-launch "$BIN" statusline)
case "$out" in
  Argo*) ;;
  *) echo "stale launch ran chain: $out" >&2; exit 41 ;;
esac
if [ -e %q ]; then
  echo "stale launch executed chain marker" >&2
  exit 42
fi

# Matching launch hook succeeds.
printf '%%s\n' "$PERM" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$BIN" hook

# Matching launch statusline stores and runs chain.
out=$(printf '%%s\n' "$GOOD_SL" | LOOM_RUN_ID=run-A LOOM_LAUNCH_ID=launch-A "$BIN" statusline)
if [ "$out" != "victim-chain" ]; then
  echo "legit statusline output = $out, want victim-chain" >&2
  exit 43
fi
`, bin, string(permPayload), goodStatus, chainMarker)

	cmdA := exec.Command(bin, "_agent", "run-A", "--", "/bin/sh", "-c", legitScript)
	cmdA.Env = append(os.Environ(), "LOOM_RUN_ID=run-A", "LOOM_LAUNCH_ID=launch-A", "LOOM_TERMINAL_ID=", "HC_TERMINAL_ID=")
	if out, err := cmdA.CombinedOutput(); err != nil {
		t.Fatalf("legitimate run-A wrapper failed: %v\n%s", err, out)
	}

	dirA, _ := store.Dir("run-A")
	if b, err := os.ReadFile(filepath.Join(dirA, "events.jsonl")); err != nil || !strings.Contains(string(b), "PermissionRequest") {
		t.Fatalf("legitimate run-A hook not recorded: %q %v", b, err)
	}
	var finalSt usage.Status
	if err := store.Read("run-A", usage.StatusFile, &finalSt); err != nil || finalSt.Context != 500 {
		t.Fatalf("legitimate run-A statusline = %+v %v, want Context=500", finalSt, err)
	}
	if _, err := os.Stat(chainMarker); err != nil {
		t.Fatalf("legitimate run-A chain did not execute: %v", err)
	}

	// 4. Unmanaged / external non-_agent caller (no _agent wrapper, no LOOM_TASK_ID)
	// cannot spoof hook or statusline against either exited run-A or a live run.
	chainBefore, err := os.ReadFile(chainMarker)
	if err != nil {
		t.Fatal(err)
	}
	extHook := exec.Command(bin, "hook")
	extHook.Stdin = strings.NewReader(string(sessionStartPayload))
	extHook.Env = append(os.Environ(), "LOOM_RUN_ID=run-A", "LOOM_LAUNCH_ID=launch-A", "LOOM_TASK_ID=")
	if out, err := extHook.CombinedOutput(); err == nil {
		t.Fatalf("external non-_agent hook succeeded against exited run-A: %s", out)
	}
	extSL := exec.Command(bin, "statusline")
	extSL.Stdin = strings.NewReader(forgedStatus)
	extSL.Env = append(os.Environ(), "LOOM_RUN_ID=run-A", "LOOM_LAUNCH_ID=launch-A", "LOOM_TASK_ID=")
	if out, err := extSL.CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "Argo") {
		t.Fatalf("external non-_agent statusline against exited run-A = (%q, %v), want exit-0 fallback", out, err)
	}
	var afterExitedSt usage.Status
	if err := store.Read("run-A", usage.StatusFile, &afterExitedSt); err != nil || afterExitedSt.Context != 500 {
		t.Fatalf("exited run-A statusline mutated by external caller: %+v %v", afterExitedSt, err)
	}
	if chainAfter, err := os.ReadFile(chainMarker); err != nil || string(chainAfter) != string(chainBefore) {
		t.Fatalf("exited run-A chain executed by external caller: %q -> %q", chainBefore, chainAfter)
	}

	// Live managed run targeted by an external non-_agent caller.
	if err := store.Create(model.Manifest{
		Version: 1, ID: "run-A-live", LaunchID: "launch-live", RootSessionID: "orig-sess-A",
		Autonomy: providers.AutonomyFull, NativeHome: claudeHome, CWD: filepath.Join(base, "ws"),
		Created: time.Now().UTC(), Profile: model.Profile{Engine: "claude", Command: "/bin/sh"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("run-A-live", "binding.json", providers.Binding{SessionID: "orig-sess-A"}); err != nil {
		t.Fatal(err)
	}
	liveChainMarker := filepath.Join(base, "live-chain.ran")
	if err := store.Write("run-A-live", usage.StatusFile, origStatus); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("run-A-live", "statusline-chain.json", map[string]any{
		"type":    "command",
		"command": fmt.Sprintf("printf 'ran\\n' >> %q; printf 'victim-live\\n'", liveChainMarker),
	}); err != nil {
		t.Fatal(err)
	}
	liveReady := filepath.Join(base, "live-ready")
	liveCmd := exec.Command(bin, "_agent", "run-A-live", "--", "/bin/sh", "-c", fmt.Sprintf("printf 'ready\\n' > %q; exec sleep 30", liveReady))
	liveCmd.Env = append(os.Environ(), "LOOM_RUN_ID=run-A-live", "LOOM_LAUNCH_ID=launch-live", "LOOM_TERMINAL_ID=", "HC_TERMINAL_ID=")
	if err := liveCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = liveCmd.Process.Kill()
		_ = liveCmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(liveReady); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("live _agent fixture never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	extLiveHook := exec.Command(bin, "hook")
	extLiveHook.Stdin = strings.NewReader(string(permPayload))
	extLiveHook.Env = append(os.Environ(), "LOOM_RUN_ID=run-A-live", "LOOM_LAUNCH_ID=launch-live", "LOOM_TASK_ID=")
	if out, err := extLiveHook.CombinedOutput(); err == nil {
		t.Fatalf("external non-_agent hook succeeded against live run-A-live: %s", out)
	}
	extLiveSL := exec.Command(bin, "statusline")
	extLiveSL.Stdin = strings.NewReader(forgedStatus)
	extLiveSL.Env = append(os.Environ(), "LOOM_RUN_ID=run-A-live", "LOOM_LAUNCH_ID=launch-live", "LOOM_TASK_ID=")
	if out, err := extLiveSL.CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "Argo") {
		t.Fatalf("external non-_agent statusline against live run-A-live = (%q, %v), want exit-0 fallback", out, err)
	}
	if dirLive, err := store.Dir("run-A-live"); err == nil {
		if _, statErr := os.Stat(filepath.Join(dirLive, "events.jsonl")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("live run-A-live events.jsonl created by external caller: %v", statErr)
		}
	}
	var liveSt usage.Status
	if err := store.Read("run-A-live", usage.StatusFile, &liveSt); err != nil || liveSt.Context != 100 {
		t.Fatalf("live run-A-live statusline mutated by external caller: %+v %v", liveSt, err)
	}
	if _, statErr := os.Stat(liveChainMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("live run-A-live statusline-chain executed by external caller: %v", statErr)
	}
}
