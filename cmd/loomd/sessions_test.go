package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"loom/internal/agent/providers"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/sessions"
)

func TestPrintExternal(t *testing.T) {
	rep := sessions.ExternalReport{Supported: true, Unrecognized: 2, Unbound: map[string]int{"claude": 1},
		Sessions: []sessions.External{
			{Engine: "claude", CLI: "mycc", ID: "a", Live: true, Status: "waiting", WaitingFor: "permission prompt", Evidence: "claude-registry", Transcript: "/h/.claude/projects/-w/a.jsonl", Home: "/h/.claude"},
			{Engine: "codex", CLI: "codex", ID: "b", Title: "修构建", Evidence: "transcript"},
		}}
	var out bytes.Buffer
	if err := printExternal(&out, rep, true); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Supported    bool             `json:"supported"`
		Unrecognized int              `json:"unrecognized"`
		Unbound      map[string]int   `json:"unbound"`
		Sessions     []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Supported || got.Unrecognized != 2 || got.Unbound["claude"] != 1 || len(got.Sessions) != 2 ||
		got.Sessions[0]["transcript"] != "/h/.claude/projects/-w/a.jsonl" || got.Sessions[0]["cli"] != "mycc" || got.Sessions[0]["waitingFor"] != "permission prompt" {
		t.Fatalf("json = %s", out.String())
	}
	if _, ok := got.Sessions[0]["Home"]; ok {
		t.Fatalf("json leaks the native home field: %s", out.String())
	}

	out.Reset()
	if err := printExternal(&out, rep, false); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "mycc ") {
		t.Errorf("the first column is not the CLI:\n%s", out.String())
	}
	for _, want := range []string{"waiting（permission prompt）", "已结束", "修构建", "新会话", "2 条 Claude 登记无法识别", "另有 1 个 claude 进程", "wrapper 改写原生环境"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text output lacks %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := printExternal(&out, sessions.ExternalReport{}, false); err != nil || !strings.Contains(out.String(), "此平台不支持") {
		t.Fatalf("unsupported = %q %v", out.String(), err)
	}
}

func TestSessionsCommandUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"list"}, {"external", "extra"}} {
		if err := sessionsCommand(args); err == nil || commandExitCode(err) != 2 {
			t.Errorf("sessions %v = %v", args, err)
		}
	}
}

// loomd links the outside-owner check into every resume path (task send and
// the runner's auto-continue run in this binary, not in serve): a live CLI
// registered for a session is found through providers.CheckExternalSession.
func TestExternalSessionCheckIsWiredIntoLoomd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	start := ""
	for deadline := time.Now().Add(5 * time.Second); start == "" && time.Now().Before(deadline); {
		start = providers.ProcessStart(pid)
	}
	id := "5f0c6a7e-4444-4000-8000-000000000004"
	dir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	entry := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"procStart":%q,"kind":"interactive","entrypoint":"cli","status":"idle"}`, pid, id, home, start)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", pid)), []byte(entry), 0600); err != nil {
		t.Fatal(err)
	}
	var owner providers.ExternalSessionError
	if err := providers.CheckExternalSession("claude", filepath.Join(home, ".claude"), id); !errors.As(err, &owner) || owner.PID != pid {
		t.Fatalf("CheckExternalSession = %v", err)
	}
}
