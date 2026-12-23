package usage

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// fakeCLI writes an executable shell script at dir/name.
func fakeCLI(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

// fileSum returns the file's sha256, or "absent".
func fileSum(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "absent"
	}
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func newRun(t *testing.T, id string) model.Manifest {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: id, RootSessionID: "root-session", LaunchID: "launch-1", NativeHome: t.TempDir(), Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseStatusLineTolerant(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	input := []byte(`{
		"session_id": "s1",
		"model": {"id": "claude-x", "display_name": "Claude X"},
		"context_window": {"context_window_size": 200000, "current_usage": {
			"input_tokens": 10, "cache_creation_input_tokens": 20, "cache_read_input_tokens": 30, "output_tokens": 40}},
		"prompt_cache": {"warm": true, "caching_observed": true, "hit_ratio": 82, "requests": 7, "misses": 1, "last_miss_cause": "ttl"},
		"rate_limits": {
			"five_hour": {"used_percentage": 84, "resets_at": "2026-10-31T17:00:00Z"},
			"seven_day": {"utilization": 0.5, "resets_at": 1793556000},
			"spend_limit": {"used_percent": 120}
		}
	}`)
	st, err := Parse(input, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.SessionID != "s1" || st.Model != "claude-x" || st.Window != 200000 || st.Context != 60 { // input 10 + cache write 20 + cache read 30; the 40 output tokens are not context
		t.Fatalf("status = %+v", st)
	}
	if st.Cache == nil || !st.Cache.Warm || !st.Cache.Observed || st.Cache.HitRatio != 0.82 || st.Cache.Requests != 7 || st.Cache.Misses != 1 || st.Cache.MissCause != "ttl" {
		t.Fatalf("cache = %+v", st.Cache)
	}
	if len(st.Limits) != 3 || st.Limits[0].Kind != "five_hour" || st.Limits[0].Percent != 84 || !st.Limits[0].ResetsAt.Equal(time.Date(2026, 10, 31, 17, 0, 0, 0, time.UTC)) {
		t.Fatalf("limits = %+v", st.Limits)
	}
	if st.Limits[1].Kind != "seven_day" || st.Limits[1].Percent != 0.5 || st.Limits[2].Kind != "spend" || st.Limits[2].Percent != 120 {
		t.Fatalf("limits = %+v", st.Limits)
	}

	// Absent and unknown fields are tolerated; a used percentage can stand in
	// for the context tokens.
	st, err = Parse([]byte(`{"context_window":{"context_window_size":1000,"used_percentage":25},"rate_limits":{},"prompt_cache":{}}`), now)
	if err != nil {
		t.Fatal(err)
	}
	if st.Context != 250 || st.Window != 1000 || st.Cache == nil || st.Cache.HitRatio != -1 || len(st.Limits) != 0 {
		t.Fatalf("missing fields: %+v", st)
	}
	if _, err := Parse([]byte(`{`), now); err == nil {
		t.Fatal("malformed JSON was accepted")
	}
}

func TestLaunchArgsInjectSessionStatusLineAndNeverTouchUserSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := filepath.Join(home, ".claude")
	if err := os.MkdirAll(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(cfg, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"statusLine":{"type":"command","command":"my-status","padding":2},"model":"user-choice"}`), 0600); err != nil {
		t.Fatal(err)
	}
	before := fileSum(t, settings)
	realSettings := userSettingsPath(t)
	realBefore := fileSum(t, realSettings)

	bin := t.TempDir()
	cli := fakeCLI(t, bin, "claude", "#!/bin/sh\necho claude\n")
	m := newRun(t, "usage-run")
	m.Profile.Command = cli
	m.NativeHome = cfg
	m.Profile.Args = []string{"--model", "user-model"}

	args, err := LaunchArgs(m, "/example/bin/argo", m.Profile.Command, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("args = %q", args)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, settingsFile)
	var cfgFile struct {
		StatusLine                        statusLine `json:"statusLine"`
		SkipDangerousModePermissionPrompt bool       `json:"skipDangerousModePermissionPrompt"`
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &cfgFile) != nil {
		t.Fatalf("session settings: %v", err)
	}
	if cfgFile.StatusLine.Type != "command" || !strings.Contains(cfgFile.StatusLine.Command, " statusline") || !strings.Contains(cfgFile.StatusLine.Command, "/example/bin/argo") {
		t.Fatalf("statusLine = %+v", cfgFile.StatusLine)
	}
	if cfgFile.StatusLine.Padding == nil || *cfgFile.StatusLine.Padding != 2 {
		t.Fatalf("user padding was not kept: %+v", cfgFile.StatusLine)
	}
	if !cfgFile.SkipDangerousModePermissionPrompt {
		t.Fatal("skipDangerousModePermissionPrompt was not injected")
	}
	var chain statusLine
	if err := store.Read(m.ID, chainFile, &chain); err != nil || chain.Command != "my-status" {
		t.Fatalf("chained statusLine = %+v %v", chain, err)
	}

	if got := fileSum(t, settings); got != before {
		t.Fatal("~/.claude/settings.json changed")
	}
	if realSettings != "" {
		if got := fileSum(t, realSettings); got != realBefore {
			t.Fatal("the real ~/.claude/settings.json changed")
		}
	}
}

// userSettingsPath is the current user's real ~/.claude/settings.json, which
// the test only reads; HOME may be a temporary directory.
func userSettingsPath(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		return ""
	}
	return filepath.Join(u.HomeDir, ".claude", "settings.json")
}

func TestLaunchArgsSkipWrappersAndOtherEngines(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	bin := t.TempDir()
	wrapper := fakeCLI(t, bin, "claude-wrapper", "#!/bin/sh\nexec claude --settings \"$1\"\n")
	m := newRun(t, "wrapper-run")
	m.Profile.Command = wrapper
	if args, err := LaunchArgs(m, "/example/bin/argo", m.Profile.Command, true); err != nil || len(args) != 0 {
		t.Fatalf("wrapper got %q %v", args, err)
	}
	// The wrapper merges this file itself (SettingsEnv names it in the launch
	// environment), so it is written even though no argument names it.
	path, err := SettingsPath(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	var written struct {
		StatusLine statusLine `json:"statusLine"`
	}
	if b, err := os.ReadFile(path); err != nil || json.Unmarshal(b, &written) != nil || !strings.HasSuffix(written.StatusLine.Command, " statusline") {
		t.Fatalf("wrapper launch settings file: %v %+v", err, written)
	}
	m = newRun(t, "codex-run")
	m.Profile.Engine = "codex"
	if args, err := LaunchArgs(m, "/example/bin/argo", m.Profile.Command, true); err != nil || len(args) != 0 {
		t.Fatalf("codex got %q %v", args, err)
	}
	if path, _ := SettingsPath(m.ID); fileSum(t, path) != "absent" {
		t.Fatal("a codex launch got Claude settings")
	}

	// Even when loomd's own PATH resolves a native binary without --settings,
	// LaunchArgs resolves against the launch environment's PATH so wrapper
	// scripts (claude-wrapper) earlier on launch PATH keep their --settings.
	daemonBin := t.TempDir()
	fakeCLI(t, daemonBin, "claude", "\x7fELF-native-claude")
	launchBin := t.TempDir()
	fakeCLI(t, launchBin, "claude", "#!/usr/bin/env bash\nclaude --settings \"$SETTINGS_FILE\" \"$@\"\n")
	t.Setenv("PATH", daemonBin)
	m = newRun(t, "launch-env-wrapper-run")
	m.Profile.Command = "claude"
	if args, err := LaunchArgs(m, "/example/bin/argo", "claude", true, []string{"PATH=" + launchBin + ":" + daemonBin}); err != nil || len(args) != 0 {
		t.Fatalf("launch-env wrapper got trailing --settings: %q %v", args, err)
	}
}

func TestReceiveRecordsOnlyItsOwnRun(t *testing.T) {
	m := newRun(t, "own-run")
	t.Setenv("LOOM_RUN_ID", m.ID)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	line := `{"session_id":"root-session","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":100}}}`
	var out bytes.Buffer
	if err := Receive(strings.NewReader(line), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Argo") || !strings.Contains(out.String(), "10%") {
		t.Fatalf("status line = %q", out.String())
	}
	var st Status
	if err := store.Read(m.ID, StatusFile, &st); err != nil || st.Context != 100 || st.Window != 1000 {
		t.Fatalf("stored status = %+v %v", st, err)
	}
	stored := fileContents(t, m.ID, StatusFile)
	other := `{"session_id":"root-session","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":200}}}`

	// A statusLine of another native session or another launch is ignored.
	for _, tc := range []struct {
		name, launch, json string
	}{
		{"other session", m.LaunchID, `{"session_id":"another","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":200}}}`},
		{"other launch", "launch-0", other},
		{"invalid run id", m.LaunchID, other},
	} {
		if tc.name == "invalid run id" {
			t.Setenv("LOOM_RUN_ID", "../../escape")
		}
		t.Setenv("LOOM_LAUNCH_ID", tc.launch)
		out.Reset()
		if err := Receive(strings.NewReader(tc.json), &out); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.name != "invalid run id" && fileContents(t, m.ID, StatusFile) != stored {
			t.Fatalf("%s overwrote the run's status", tc.name)
		}
		if out.Len() == 0 {
			t.Fatalf("%s: no status line printed", tc.name)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(mustDir(t, m.ID))), "escape")); !os.IsNotExist(err) {
		t.Fatal("an invalid run id escaped the sessions directory")
	}
	t.Setenv("LOOM_RUN_ID", "")
	if err := Receive(strings.NewReader(line), &out); err != nil {
		t.Fatal(err)
	}
}

func TestReceiveCannotEscapeTheRunDirectory(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	root, err := store.Root()
	if err != nil {
		t.Fatal(err)
	}
	// A decoy run outside the requested run's own directory, with a manifest
	// that would accept a traversing id if Dir did not validate it.
	decoy := filepath.Join(root, "decoy")
	if err := os.MkdirAll(decoy, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := model.Manifest{ID: "../sessions/decoy", RootSessionID: "root-session", LaunchID: "launch-1", Profile: model.Profile{Engine: "claude"}}
	b, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(decoy, "manifest.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "../sessions/decoy")
	t.Setenv("LOOM_LAUNCH_ID", "launch-1")
	var out bytes.Buffer
	if err := Receive(strings.NewReader(`{"session_id":"root-session"}`), &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(decoy, StatusFile)); !os.IsNotExist(err) {
		t.Fatal("a traversing run id wrote into another run")
	}
	if out.Len() == 0 {
		t.Fatal("no status line printed")
	}
}

func mustDir(t *testing.T, id string) string {
	t.Helper()
	dir, err := store.Dir(id)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func fileContents(t *testing.T, id, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(mustDir(t, id), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestApplyMergesStatusLine(t *testing.T) {
	m := newRun(t, "apply-run")
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	status := Status{
		Received: now.Add(-time.Minute), SessionID: "root-session",
		Context: 500, Window: 1000, Model: "claude-opus-4-1",
		Cache:  &Cache{Warm: true, Observed: true, HitRatio: 0.75, Requests: 4, Misses: 1, ExpiresAt: now.Add(-time.Second)},
		Limits: []Limit{{Kind: "five_hour", Percent: 81, ResetsAt: now.Add(time.Hour)}, {Kind: "seven_day", Percent: 90, ResetsAt: now.Add(-time.Hour)}},
	}
	if err := store.Write(m.ID, StatusFile, status); err != nil {
		t.Fatal(err)
	}
	u := model.Usage{Context: 900, Window: 2000, At: now.Add(-2 * time.Minute)}
	Apply(m, &u, now)
	if u.Window != 1000 || u.Context != 500 || u.Source != "statusline" || u.Model != "claude-opus-4-1" {
		t.Fatalf("usage = %+v", u)
	}
	if u.Cache == nil || u.Cache.Warm {
		t.Fatalf("expired cache is still warm: %+v", u.Cache)
	}
	if len(u.Limits) != 1 || u.Limits[0].Kind != "five_hour" {
		t.Fatalf("reset limit was kept: %+v", u.Limits)
	}
	// A native record newer than the statusLine keeps its own context.
	u = model.Usage{Context: 1234, At: now.Add(time.Minute)}
	Apply(m, &u, now.Add(2*time.Minute))
	if u.Context != 1234 || u.Source != "" || u.Window != 1000 {
		t.Fatalf("newer native context was overridden: %+v", u)
	}
}

func TestApplySkipsForeignSessionStatusLine(t *testing.T) {
	if !(Status{SessionID: ""}).MatchesSession("s2") ||
		!(Status{SessionID: "s1"}).MatchesSession("") ||
		!(Status{SessionID: "s1"}).MatchesSession("s1") ||
		(Status{SessionID: "s1"}).MatchesSession("s2") {
		t.Fatal("MatchesSession predicate violated contract")
	}

	m := newRun(t, "apply-session-switch")
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	t1 := now.Add(-time.Minute)
	t0 := now.Add(-10 * time.Minute)
	s1Status := Status{
		Received: t1, SessionID: "root-session",
		Context: 180000, Window: 200000, Model: "claude-opus-4-6",
		Cache:  &Cache{Warm: true, Observed: true, HitRatio: 0.9, ExpiresAt: now.Add(time.Hour)},
		Limits: []Limit{{Kind: "five_hour", Percent: 81, ResetsAt: now.Add(time.Hour)}},
	}
	if err := store.Write(m.ID, StatusFile, s1Status); err != nil {
		t.Fatal(err)
	}

	// Switch the run's binding to a new session S2 without removing S1's statusline.json.
	if err := store.Write(m.ID, "binding.json", map[string]string{"session_id": "session-2"}); err != nil {
		t.Fatal(err)
	}

	// Fresh /clear target: zero usage must not inherit S1's context/model/window/cache/limits.
	var cleared model.Usage
	Apply(m, &cleared, now)
	if cleared.Context != 0 || cleared.Window != 0 || cleared.Model != "" || cleared.Source != "" || cleared.Cache != nil || len(cleared.Limits) != 0 {
		t.Fatalf("fresh /clear session leaked S1 statusline: %+v", cleared)
	}

	// /resume to an older session S2 whose last native record is older than S1's statusline.
	resumed := model.Usage{Context: 12000, Model: "claude-sonnet-4-6", At: t0}
	Apply(m, &resumed, now)
	if resumed.Context != 12000 || resumed.Model != "claude-sonnet-4-6" || resumed.Window != 0 || resumed.Source != "" || resumed.Cache != nil || len(resumed.Limits) != 0 || !resumed.At.Equal(t0) {
		t.Fatalf("resumed session leaked S1 statusline: %+v", resumed)
	}

	// Legacy statusline.json without SessionID still applies for backward compatibility.
	legacy := s1Status
	legacy.SessionID = ""
	legacy.Context = 9000
	legacy.Model = "claude-haiku-4-5"
	if err := store.Write(m.ID, StatusFile, legacy); err != nil {
		t.Fatal(err)
	}
	var legacyUsage model.Usage
	Apply(m, &legacyUsage, now)
	if legacyUsage.Context != 9000 || legacyUsage.Model != "claude-haiku-4-5" || legacyUsage.Window != 200000 || legacyUsage.Cache == nil {
		t.Fatalf("legacy empty-SessionID statusline was not applied: %+v", legacyUsage)
	}

	// Matching SessionID applies normally.
	s2Status := s1Status
	s2Status.SessionID = "session-2"
	s2Status.Context = 24000
	s2Status.Model = "claude-sonnet-4-6"
	if err := store.Write(m.ID, StatusFile, s2Status); err != nil {
		t.Fatal(err)
	}
	var matched model.Usage
	Apply(m, &matched, now)
	if matched.Context != 24000 || matched.Model != "claude-sonnet-4-6" || matched.Window != 200000 || matched.Cache == nil || len(matched.Limits) != 1 {
		t.Fatalf("matching session statusline was not applied: %+v", matched)
	}
}

func TestCodexLimits(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	v := map[string]any{
		"primary":   map[string]any{"used_percent": 42.5, "window_minutes": 300, "resets_in_seconds": 60},
		"secondary": map[string]any{"used_percentage": 71, "window_minutes": 10080},
	}
	limits := CodexLimits(v, now)
	if len(limits) != 2 || limits[0].Kind != "five_hour" || limits[0].Percent != 42.5 || !limits[0].ResetsAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("limits = %+v", limits)
	}
	if limits[1].Kind != "seven_day" || limits[1].Percent != 71 {
		t.Fatalf("limits = %+v", limits)
	}
}

// With a user-level statusLine of their own, the user keeps seeing it: Loom
// records the input and prints the user's command output, run with the same
// stdin, instead of its own line. A failing user command falls back to Loom's.
func TestReceivePrintsTheUsersOwnStatusLine(t *testing.T) {
	m := newRun(t, "chain-run")
	t.Setenv("LOOM_RUN_ID", m.ID)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	if err := store.Write(m.ID, chainFile, statusLine{Type: "command", Command: `printf 'mine:'; tr -d '\n' | wc -c`}); err != nil {
		t.Fatal(err)
	}
	line := `{"session_id":"root-session","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":100}}}`
	var out bytes.Buffer
	if err := Receive(strings.NewReader(line), &out); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != fmt.Sprintf("mine:%d", len(line)) {
		t.Fatalf("status line = %q", out.String())
	}
	var st Status
	if err := store.Read(m.ID, StatusFile, &st); err != nil || st.Context != 100 {
		t.Fatalf("stored status = %+v %v", st, err)
	}
	if err := store.Write(m.ID, chainFile, statusLine{Type: "command", Command: "exit 3"}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Receive(strings.NewReader(line), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "Argo") {
		t.Fatalf("fallback line = %q", out.String())
	}
}

// TestParseStatusLineContextIsInputOnlyLikeClaudeCode pins the figure to the
// official statusLine example (https://code.claude.com/docs/en/statusline,
// "Context window fields"): current_usage input 8500 + cache write 5000 +
// cache read 2000 = total_input_tokens 15500, used_percentage 8 of 200000.
// Claude Code's used_percentage "does not include output_tokens", so the
// 1200 output tokens of that call must not count as context.
func TestParseStatusLineContextIsInputOnlyLikeClaudeCode(t *testing.T) {
	t.Parallel()
	input := []byte(`{"context_window": {"total_input_tokens": 15500, "total_output_tokens": 1200,
		"context_window_size": 200000, "used_percentage": 8, "remaining_percentage": 92,
		"current_usage": {"input_tokens": 8500, "output_tokens": 1200,
			"cache_creation_input_tokens": 5000, "cache_read_input_tokens": 2000}}}`)
	st, err := Parse(input, time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if st.Context != 15500 || st.Window != 200000 {
		t.Fatalf("context/window = %d/%d, want 15500/200000", st.Context, st.Window)
	}
	// Without current_usage (right after /compact) the combined input total
	// is the same figure.
	fallback, err := Parse([]byte(`{"context_window": {"total_input_tokens": 15500, "total_output_tokens": 1200, "context_window_size": 200000}}`), time.Now())
	if err != nil || fallback.Context != 15500 {
		t.Fatalf("total_input_tokens fallback = %+v %v", fallback, err)
	}
}

func TestRunChainCommandKillsChildProcessGroupOnTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := fmt.Sprintf("sleep 30 & child=$!; printf '%%d\\n' \"$child\" > %s.tmp && mv %s.tmp %s; wait",
		shellQuote(pidFile), shellQuote(pidFile), shellQuote(pidFile))

	out, ok := runChainCommand(cmd, []byte(`{}`), 300*time.Millisecond)
	if ok || out != "" {
		t.Fatalf("timed-out runChainCommand = (%q, %v), want (\"\", false)", out, ok)
	}

	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child pid file missing (child did not start before timeout): %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child pid %q: %v", string(b), err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphaned statusLine child pid %d survived timeout", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got, ok := runChainCommand("cat", []byte("hello"), time.Second); !ok || got != "hello" {
		t.Fatalf("normal runChainCommand = (%q, %v), want (\"hello\", true)", got, ok)
	}
}

func TestRunChainCommandCapsOutputAtMaxChainOutput(t *testing.T) {
	if _, ok := any(&limitedBuffer{}).(io.ReaderFrom); ok {
		t.Fatal("limitedBuffer must not implement io.ReaderFrom (io.Copy would bypass Write)")
	}

	var buf limitedBuffer
	payload := "HEAD" + strings.Repeat("b", maxChainOutput+50000)
	n, err := io.Copy(&buf, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("io.Copy(&limitedBuffer): %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("io.Copy wrote %d bytes, want %d", n, len(payload))
	}
	if buf.Len() != maxChainOutput || buf.String() != payload[:maxChainOutput] {
		t.Fatalf("limitedBuffer len=%d (want %d), prefix=%q", buf.Len(), maxChainOutput, buf.String()[:min(8, buf.Len())])
	}

	const bigCmd = "printf 'HEAD'; dd if=/dev/zero bs=1024 count=200 2>/dev/null | tr '\\0' 'a'"
	got, ok := runChainCommand(bigCmd, nil, 3*time.Second)
	if !ok {
		t.Fatal("runChainCommand failed on oversized stdout")
	}
	want := "HEAD" + strings.Repeat("a", maxChainOutput-4)
	if len(got) != maxChainOutput || got != want {
		t.Fatalf("runChainCommand len=%d (want %d), prefix=%q", len(got), maxChainOutput, got[:min(8, len(got))])
	}

	m := newRun(t, "chain-cap-run")
	t.Setenv("LOOM_RUN_ID", m.ID)
	t.Setenv("LOOM_LAUNCH_ID", m.LaunchID)
	if err := store.Write(m.ID, chainFile, statusLine{Type: "command", Command: bigCmd}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Receive(strings.NewReader(`{"session_id":"root-session"}`), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != maxChainOutput || out.String() != want {
		t.Fatalf("Receive output len=%d, want %d", out.Len(), maxChainOutput)
	}
}

func TestReceiveGatesChainOnVerifiedRunLaunchAndSession(t *testing.T) {
	m := newRun(t, "chain-gate-run")
	marker := filepath.Join(t.TempDir(), "chain-ran")
	chainCmd := fmt.Sprintf("printf 'ran\\n' >> %s; printf 'chained-output\\n'", shellQuote(marker))
	if err := store.Write(m.ID, chainFile, statusLine{Type: "command", Command: chainCmd}); err != nil {
		t.Fatal(err)
	}
	validJSON := `{"session_id":"root-session","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":100}}}`

	cases := []struct {
		name        string
		verifiedRun string
		launchID    string
		payload     string
	}{
		{"empty verifiedRun", "", m.LaunchID, validJSON},
		{"mismatched launch", m.ID, "launch-stale", validJSON},
		{"empty launch when manifest has launch", m.ID, "", validJSON},
		{"mismatched session", m.ID, m.LaunchID, `{"session_id":"other-session","context_window":{"context_window_size":1000,"current_usage":{"input_tokens":200}}}`},
		{"malformed JSON", m.ID, m.LaunchID, `{broken`},
	}
	for _, tc := range cases {
		var out bytes.Buffer
		if err := ReceiveForRun(tc.verifiedRun, tc.launchID, strings.NewReader(tc.payload), &out); err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if !strings.HasPrefix(out.String(), "Argo") {
			t.Fatalf("%s: fallback line = %q, want Argo prefix", tc.name, out.String())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("%s: chained statusLine executed unexpectedly", tc.name)
		}
		if _, err := os.Stat(filepath.Join(mustDir(t, m.ID), StatusFile)); !os.IsNotExist(err) {
			t.Fatalf("%s: statusline.json was written unexpectedly", tc.name)
		}
	}

	// Verified run + matching launch + matching session records status and runs chain.
	var out bytes.Buffer
	if err := ReceiveForRun(m.ID, m.LaunchID, strings.NewReader(validJSON), &out); err != nil {
		t.Fatalf("valid call: %v", err)
	}
	if strings.TrimSpace(out.String()) != "chained-output" {
		t.Fatalf("valid call output = %q, want chained-output", out.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("valid call did not run chain: %v", err)
	}
	var st Status
	if err := store.Read(m.ID, StatusFile, &st); err != nil || st.Context != 100 {
		t.Fatalf("valid call status = %+v %v", st, err)
	}
}
