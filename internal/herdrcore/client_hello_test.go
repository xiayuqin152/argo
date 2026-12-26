package herdrcore

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func helloReplyLine(id json.RawMessage, generation uint32, framed bool) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"generation":%d,"version":"0.1.22","core":{"id":"c1","name":"mock"},"framed":%t}}`,
		strings.TrimSpace(string(id)), generation, framed)
}

func performHelloWithReply(t *testing.T, reply func(id json.RawMessage) string, wantFramed bool) (*HelloResult, error) {
	t.Helper()
	clientRaw, srv := net.Pipe()
	t.Cleanup(func() {
		_ = clientRaw.Close()
		_ = srv.Close()
	})
	go func() {
		br := bufio.NewReader(srv)
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		if _, err := io.WriteString(srv, reply(req.ID)+"\n"); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, br)
	}()
	c, err := NewClient(ClientOptions{Socket: "/tmp/unused-stage61-hello.sock"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, res, err := c.performHello(ctx, clientRaw, wantFramed)
	return res, err
}

func TestPerformHelloValidatesGenerationAndFramed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation uint32
		framed     bool
		wantFramed bool
		wantErr    string
	}{
		{name: "matching framed hello", generation: RequiredGeneration, framed: true, wantFramed: true},
		{name: "legacy stub generation zero accepted", generation: 0, framed: true, wantFramed: true},
		{name: "future generation rejected", generation: RequiredGeneration + 1, framed: true, wantFramed: true, wantErr: "generation"},
		{name: "framed request needs framed reply", generation: RequiredGeneration, framed: false, wantFramed: true, wantErr: "framed"},
		{name: "plain request accepts unframed reply", generation: RequiredGeneration, framed: false, wantFramed: false},
		{name: "plain request rejects future generation", generation: RequiredGeneration + 1, framed: false, wantFramed: false, wantErr: "generation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := performHelloWithReply(t, func(id json.RawMessage) string {
				return helloReplyLine(id, tc.generation, tc.framed)
			}, tc.wantFramed)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("performHello err = %v, want error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("performHello err = %v", err)
			}
			if res == nil || res.Generation != tc.generation || res.Framed != tc.framed {
				t.Fatalf("performHello result = %+v", res)
			}
		})
	}
}

func TestFramedClientRejectsIncompatibleHello(t *testing.T) {
	var dials int
	fc, err := NewFramedClient(ClientOptions{
		Socket: "/tmp/unused-stage61-framed.sock",
		DialFunc: func(context.Context, string) (net.Conn, error) {
			dials++
			client, srv := net.Pipe()
			go func() {
				defer srv.Close()
				br := bufio.NewReader(srv)
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				_, _ = io.WriteString(srv, helloReplyLine(req.ID, RequiredGeneration+1, true)+"\n")
				_, _ = io.Copy(io.Discard, br)
			}()
			return client, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := fc.Connect(ctx); err == nil || !strings.Contains(err.Error(), "generation") {
		t.Fatalf("Connect err = %v, want protocol generation error", err)
	}
	if dials != 1 {
		t.Fatalf("dials = %d, want 1", dials)
	}
}

func envMapOf(t *testing.T, env []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func clearArgoRunContextEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TASK_ID", "LOOM_RUN_DIR", "LOOM_LAUNCH_ID", "ARGO_CLI_COMMAND"} {
		t.Setenv(key, "")
	}
}

func TestBuildServerStartEnvSharedKeepsUserCLIConfig(t *testing.T) {
	clearArgoRunContextEnv(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/user/.claude-alt")
	t.Setenv("CODEX_HOME", "/home/user/.codex-alt")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "claude-session")
	t.Setenv("CODEX_SESSION_ID", "codex-session")

	shared, err := buildServerStartEnv(filepath.Join(t.TempDir(), "shared.sock"), false)
	if err != nil {
		t.Fatalf("buildServerStartEnv(owned=false): %v", err)
	}
	sharedMap := envMapOf(t, shared)
	if sharedMap["CLAUDE_CONFIG_DIR"] != "/home/user/.claude-alt" || sharedMap["CODEX_HOME"] != "/home/user/.codex-alt" {
		t.Fatalf("shared core dropped user CLI config: CLAUDE_CONFIG_DIR=%q CODEX_HOME=%q",
			sharedMap["CLAUDE_CONFIG_DIR"], sharedMap["CODEX_HOME"])
	}
	for _, key := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID"} {
		if _, ok := sharedMap[key]; ok {
			t.Errorf("shared core inherited session variable %s", key)
		}
	}

	owned, err := buildServerStartEnv(filepath.Join(t.TempDir(), "owned.sock"), true)
	if err != nil {
		t.Fatalf("buildServerStartEnv(owned=true): %v", err)
	}
	ownedMap := envMapOf(t, owned)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID"} {
		if _, ok := ownedMap[key]; ok {
			t.Errorf("owned core inherited variable %s", key)
		}
	}
}

func TestBuildServerStartEnvSharedIsolatesArgoHomesAndRunContext(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	stateBase := filepath.Join(base, "state")
	configBase := filepath.Join(base, "config")
	for _, dir := range []string{home, stateBase, configBase} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name     string
		key      string
		val      string
		env      map[string]string
		wantKept bool
	}{
		{
			name:     "user external claude home kept",
			key:      "CLAUDE_CONFIG_DIR",
			val:      filepath.Join(home, ".claude-work"),
			wantKept: true,
		},
		{
			name:     "user external codex home kept",
			key:      "CODEX_HOME",
			val:      filepath.Join(home, ".codex-custom"),
			wantKept: true,
		},
		{
			name: "run context strips user claude home",
			key:  "CLAUDE_CONFIG_DIR",
			val:  filepath.Join(home, ".claude-work"),
			env:  map[string]string{"LOOM_RUN_ID": "run-1"},
		},
		{
			name: "task context strips user codex home",
			key:  "CODEX_HOME",
			val:  filepath.Join(home, ".codex-custom"),
			env:  map[string]string{"LOOM_TASK_ID": "task-1"},
		},
		{
			name: "local runtime path stripped",
			key:  "CLAUDE_CONFIG_DIR",
			val:  filepath.Join(home, "Library", "Application Support", "Argo", "runtime", "config"),
		},
		{
			name: "state profiles path stripped",
			key:  "CODEX_HOME",
			val:  filepath.Join(stateBase, "loom", "profiles", "p1"),
		},
		{
			name: "config runs path stripped",
			key:  "CLAUDE_CONFIG_DIR",
			val:  filepath.Join(configBase, "loom", "runs", "r1"),
		},
		{
			name: "home argo state path stripped",
			key:  "CODEX_HOME",
			val:  filepath.Join(home, ".local", "state", "argo", "profiles", "p1"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearArgoRunContextEnv(t)
			t.Setenv("HOME", home)
			t.Setenv("XDG_STATE_HOME", stateBase)
			t.Setenv("XDG_CONFIG_HOME", configBase)
			t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("CODEX_HOME", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			t.Setenv(tc.key, tc.val)
			env, err := buildServerStartEnv(filepath.Join(base, "shared.sock"), false)
			if err != nil {
				t.Fatalf("buildServerStartEnv(owned=false): %v", err)
			}
			got := envMapOf(t, env)
			_, kept := got[tc.key]
			if kept != tc.wantKept {
				t.Fatalf("%s present=%v, want %v (value=%q)", tc.key, kept, tc.wantKept, got[tc.key])
			}
		})
	}
}

func TestBuildServerStartEnvForRestartOwnedStripsNativeHomes(t *testing.T) {
	clearArgoRunContextEnv(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/user/.claude-work")
	t.Setenv("CODEX_HOME", "/home/user/.codex-custom")
	sock := filepath.Join(t.TempDir(), "owned.sock")
	preserved := map[string]string{
		"HOME":              "/home/user",
		"HC_SOCKET":         sock,
		"HC_SESSION":        "argo",
		"CLAUDE_CONFIG_DIR": "/home/user/.claude-work",
		"CODEX_HOME":        "/home/user/.codex-custom",
		"XDG_CONFIG_HOME":   filepath.Join(t.TempDir(), "cfg"),
		"XDG_STATE_HOME":    filepath.Join(t.TempDir(), "state"),
		"XDG_RUNTIME_DIR":   filepath.Join(t.TempDir(), "run"),
	}
	env, err := buildServerStartEnvForRestart(sock, true, preserved, true, "argo")
	if err != nil {
		t.Fatalf("buildServerStartEnvForRestart(owned=true): %v", err)
	}
	got := envMapOf(t, env)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if v, ok := got[key]; ok {
			t.Errorf("owned restart inherited %s=%q", key, v)
		}
	}
	if got["HC_SOCKET"] != sock || got["HC_SESSION"] != "argo" {
		t.Fatalf("owned restart lost socket/session: HC_SOCKET=%q HC_SESSION=%q", got["HC_SOCKET"], got["HC_SESSION"])
	}

	env, err = buildServerStartEnvForRestart(sock, true, nil, false, "custom-session")
	if err != nil {
		t.Fatalf("buildServerStartEnvForRestart(owned=true, no preserved): %v", err)
	}
	got = envMapOf(t, env)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if v, ok := got[key]; ok {
			t.Errorf("owned restart (no preserved) inherited %s=%q", key, v)
		}
	}
	if got["HC_SESSION"] != "custom-session" {
		t.Fatalf("owned restart session = %q", got["HC_SESSION"])
	}
}

func TestBuildServerStartEnvForRestartSharedPreservesOldCoreUserHomes(t *testing.T) {
	clearArgoRunContextEnv(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/user/.claude-current")
	t.Setenv("CODEX_HOME", "/home/user/.codex-current")
	sock := filepath.Join(t.TempDir(), "shared.sock")
	preserved := map[string]string{
		"HOME":              "/home/user",
		"HC_SOCKET":         sock,
		"HC_SESSION":        "default",
		"CLAUDE_CONFIG_DIR": "/home/user/.claude-work",
		"CODEX_HOME":        "/home/user/.codex-custom",
		"XDG_CONFIG_HOME":   filepath.Join(t.TempDir(), "cfg"),
		"XDG_STATE_HOME":    filepath.Join(t.TempDir(), "state"),
		"XDG_RUNTIME_DIR":   filepath.Join(t.TempDir(), "run"),
	}
	env, err := buildServerStartEnvForRestart(sock, false, preserved, true, "default")
	if err != nil {
		t.Fatalf("buildServerStartEnvForRestart(owned=false): %v", err)
	}
	got := envMapOf(t, env)
	if got["CLAUDE_CONFIG_DIR"] != "/home/user/.claude-work" || got["CODEX_HOME"] != "/home/user/.codex-custom" {
		t.Fatalf("shared restart lost old core user homes: CLAUDE_CONFIG_DIR=%q CODEX_HOME=%q",
			got["CLAUDE_CONFIG_DIR"], got["CODEX_HOME"])
	}

	// An old isolated home must not be carried into the replacement shared core.
	isolated := filepath.Join(t.TempDir(), "loom", "profiles", "p1")
	preserved["CLAUDE_CONFIG_DIR"] = isolated
	preserved["CODEX_HOME"] = isolated
	env, err = buildServerStartEnvForRestart(sock, false, preserved, true, "default")
	if err != nil {
		t.Fatalf("buildServerStartEnvForRestart(owned=false, isolated): %v", err)
	}
	got = envMapOf(t, env)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if v, ok := got[key]; ok {
			t.Errorf("shared restart carried isolated %s=%q", key, v)
		}
	}

	// A key absent from the old core is not inherited from the current process.
	delete(preserved, "CLAUDE_CONFIG_DIR")
	delete(preserved, "CODEX_HOME")
	env, err = buildServerStartEnvForRestart(sock, false, preserved, true, "default")
	if err != nil {
		t.Fatalf("buildServerStartEnvForRestart(owned=false, absent): %v", err)
	}
	got = envMapOf(t, env)
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		if v, ok := got[key]; ok {
			t.Errorf("shared restart inherited current %s=%q absent from old core", key, v)
		}
	}
}
