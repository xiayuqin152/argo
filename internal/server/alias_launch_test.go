package server

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/restore"
)

// An alias/function profile has no executable file. It must be started through
// the login shell so the alias expands, including for engine "other".
func TestAliasProfileLaunchesThroughLoginShell(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, _ := e.repos()
	id := e.workspace(a)
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	os.MkdirAll(filepath.Dir(config), 0700)
	write(t, config, `{"profiles":[{"name":"Alias Agent","engine":"other","command":"myop","alias":true}]}`)

	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": a, "profile": "Alias Agent"}, &term)
	// Another engine is an Agent run too (cli_more 缺口 6): the login shell is
	// the process _agent supervises.
	inner := term.Command
	if i := slices.Index(inner, "--"); i >= 0 && len(inner) > 1 && inner[1] == "_agent" {
		inner = inner[i+1:]
	}
	if term.Agent == nil || len(inner) < 3 || inner[1] != "-ilc" || inner[2] != "myop" {
		t.Fatalf("alias launch command: %q", term.Command)
	}
	if inner[0] != os.Getenv("SHELL") {
		t.Fatalf("alias launch shell: %q, want %q", inner[0], os.Getenv("SHELL"))
	}
}

// Reopen uses the real launch path: a private login shell reads its RC files,
// expands the saved alias and resumes the native session with quoted arguments.
func TestReopenSavedAliasProfileExpandsInLoginShell(t *testing.T) {
	if isolate(t) {
		return
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	e := newEnv(t)
	fakeAgent(t, e)
	root, _ := e.repos()
	ws := e.workspace(root)
	log := filepath.Join(e.home, "reopened-alias-args.log")
	marker := filepath.Join(e.home, "reopened-alias-injected")
	write(t, filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+log+".tmp\nmv "+log+".tmp "+log+"\nexec sleep 60\n")
	if err := os.Chmod(filepath.Join(filepath.Dir(e.s.Exe), "fakecc"), 0755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.home, ".bashrc"), "alias fixture-ld="+filepath.Join(filepath.Dir(e.s.Exe), "fakecc")+"\n")
	write(t, filepath.Join(e.home, ".bash_profile"), ". \"$HOME/.bashrc\"\n")
	t.Setenv("SHELL", "/bin/bash")

	args := []string{"two words", "quote'; touch " + marker + "; #", "$(touch " + marker + ")"}
	home := filepath.Join(e.home, ".claude")
	m := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: root, WorkspaceID: ws,
		LaunchID: store.UUID(), RootSessionID: store.UUID(), NativeHome: home,
		Profile: model.Profile{Name: "Saved alias", Engine: "claude", Command: "fixture-ld", Alias: true, NativeHome: home, Args: args}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	write(t, providers.ClaudeTranscriptPath(home, root, m.RootSessionID), "{\"type\":\"user\"}\n")
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, Launch: e.s.LaunchAgent, WithManifest: e.s.WithManifest})
	_, resumed, err := rs.Reopen(ws, m.ID, "root:"+root, "", 80, 24, nil)
	if err != nil || !resumed {
		t.Fatalf("reopen saved alias: resumed=%t err=%v", resumed, err)
	}

	var got []byte
	for deadline := time.Now().Add(10 * time.Second); ; {
		got, err = os.ReadFile(log)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("reopened alias never launched its CLI: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	for _, arg := range append(slices.Clone(args), "--resume", m.RootSessionID) {
		if !slices.Contains(lines, arg) {
			t.Fatalf("reopened alias lost argument %q: %q", arg, got)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("reopened alias evaluated an argument as shell syntax: %v", err)
	}
}
