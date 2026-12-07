package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"loom/internal/procid"
)

func TestEnrichManualSessionModes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Codex: always populates stat-cached thread title; scans rollout usage only when wantUsage is true.
	codexHome := filepath.Join(dir, ".codex")
	codexSID := "01a191b3-fd10-7ea1-8ee9-e6ed6176r291"
	rollout := filepath.Join(codexHome, "sessions", "2026", "12", "01", "rollout-"+codexSID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte(strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"` + codexSID + `","cwd":"` + dir + `"}}`,
		`{"type":"event_msg","timestamp":"2026-12-01T00:00:01Z","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":50000},"model_context_window":200000}}}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "session_index.jsonl"),
		[]byte(`{"id":"`+codexSID+`","thread_name":"Codex 线程标题"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	codexBase := ManualSession{Engine: "codex", ID: codexSID, Transcript: rollout}
	noUsage := EnrichManualSession(codexBase, false)
	if noUsage.Title != "Codex 线程标题" || noUsage.HasUsage || noUsage.Usage.Context != 0 {
		t.Fatalf("codex wantUsage=false = %+v, want title only and no usage", noUsage)
	}
	withUsage := EnrichManualSession(codexBase, true)
	if withUsage.Title != "Codex 线程标题" || !withUsage.HasUsage || withUsage.Usage.Context != 50000 {
		t.Fatalf("codex wantUsage=true = %+v, want title and context=50000", withUsage)
	}

	// Claude: skips manualAnalysis when wantUsage is false, populates title+usage when wantUsage is true.
	claudeSID := "11111111-2222-4333-8444-55555555r291"
	claudeFile := filepath.Join(dir, ".claude", "projects", ClaudeProjectPath(dir), claudeSID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(claudeFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeFile, []byte(strings.Join([]string{
		`{"type":"user","sessionId":"` + claudeSID + `","cwd":"` + dir + `","message":{"content":"hi"}}`,
		`{"type":"assistant","sessionId":"` + claudeSID + `","cwd":"` + dir + `","timestamp":"2026-12-01T00:00:01Z","message":{"model":"claude-opus-4","usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":25},"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"custom-title","sessionId":"` + claudeSID + `","customTitle":"Claude 改名"}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeBase := ManualSession{Engine: "claude", ID: claudeSID, Transcript: claudeFile}
	cNoUsage := EnrichManualSession(claudeBase, false)
	if cNoUsage.HasUsage || cNoUsage.Title != "" || cNoUsage.TitleManual {
		t.Fatalf("claude wantUsage=false unexpectedly ran manualAnalysis: %+v", cNoUsage)
	}
	cWithUsage := EnrichManualSession(claudeBase, true)
	if !cWithUsage.HasUsage || cWithUsage.Usage.Context != 175 || cWithUsage.Title != "Claude 改名" || !cWithUsage.TitleManual {
		t.Fatalf("claude wantUsage=true = %+v", cWithUsage)
	}
}

func TestRefreshManualSessionProcess(t *testing.T) {
	t.Parallel()

	// No-op when configDir is empty or engine != claude.
	plain := ManualSession{Engine: "claude", ID: "s1", PID: 123, ProcessStatus: "busy"}
	if got, ok := RefreshManualSessionProcess(plain); !ok || got.ID != plain.ID || got.ProcessStatus != plain.ProcessStatus {
		t.Fatalf("empty configDir should be no-op: got=%+v ok=%v", got, ok)
	}

	configDir := t.TempDir()
	cwd := t.TempDir()
	cmd := exec.Command("sleep", "60")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+configDir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	pid := cmd.Process.Pid
	start := procid.Start(pid)
	wantStart := start
	if runtime.GOOS == "darwin" {
		st, ok := procid.Started(start)
		if !ok {
			t.Fatal("could not decode process start")
		}
		wantStart = st.UTC().Format(time.ANSIC)
	}
	sidA := "aaaaaaaa-1111-4222-8333-bbbbbbbbbbb1"
	sidB := "aaaaaaaa-1111-4222-8333-bbbbbbbbbbb2"
	sessPath := filepath.Join(configDir, "sessions", fmt.Sprint(pid)+".json")
	writeRec := func(sid, status string, at time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(sessPath), 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(map[string]any{
			"pid":             pid,
			"procStart":       wantStart,
			"sessionId":       sid,
			"cwd":             cwd,
			"status":          status,
			"statusUpdatedAt": at.UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sessPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t1 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(3 * time.Second)
	writeRec(sidA, "busy", t1)
	bound, ok := BindManualSessionWithManaged("claude", []ForegroundProcess{{PID: pid, Start: start, Name: "claude", Argv: []string{"claude"}, CWD: cwd}})
	if !ok || bound.ID != sidA || bound.configDir != configDir || bound.ProcessStatus != "busy" {
		t.Fatalf("BindManualSessionWithManaged = %+v ok=%v", bound, ok)
	}

	// busy -> idle updates ProcessStatus and ProcessStatusAt in place.
	writeRec(sidA, "idle", t2)
	refreshed, ok := RefreshManualSessionProcess(bound)
	if !ok || refreshed.ID != sidA || refreshed.ProcessStatus != "idle" || !refreshed.ProcessStatusAt.Equal(t2) {
		t.Fatalf("busy->idle refresh = %+v ok=%v", refreshed, ok)
	}

	// SessionID change invalidates cached binding.
	writeRec(sidB, "busy", t2.Add(time.Second))
	if _, ok := RefreshManualSessionProcess(refreshed); ok {
		t.Fatal("sessionId switch did not invalidate cached ManualSession")
	}

	// Deleted session file invalidates process-session-file binding,
	// while non-process-session-file binding stays valid with cleared status.
	if err := os.Remove(sessPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := RefreshManualSessionProcess(bound); ok {
		t.Fatal("deleted sessions/<pid>.json did not invalidate process-session-file binding")
	}
	fdBound := bound
	fdBound.Binding = "process-fd"
	fdRefreshed, ok := RefreshManualSessionProcess(fdBound)
	if !ok || fdRefreshed.ProcessStatus != "" || !fdRefreshed.ProcessStatusAt.IsZero() {
		t.Fatalf("deleted sessions/<pid>.json on process-fd = %+v ok=%v", fdRefreshed, ok)
	}
}
