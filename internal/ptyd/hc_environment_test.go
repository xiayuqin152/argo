package ptyd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/herdrcore"
)

// terminal.run overlays env on the core's login environment. Run the actual
// argv with that overlay, independently of a socket, holder or interactive rc.
func hcChildCommand(ctx context.Context, core []string, params herdrcore.RunParams) *exec.Cmd {
	cmd := exec.CommandContext(ctx, params.Argv[0], params.Argv[1:]...)
	cmd.Dir = params.Cwd
	cmd.Env = slices.Clone(core)
	for k, v := range params.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd
}

func runHCChild(t *testing.T, core []string, params herdrcore.RunParams) string {
	t.Helper()
	cmd := hcChildCommand(t.Context(), core, params)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run child: %v: %s", err, out)
	}
	return string(out)
}

func TestHCSharedChildEnvironment(t *testing.T) {
	persona, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	core := []string{"SHELL=/persona/sh", "HOME=" + persona, "PATH=" + persona,
		"PWD=" + persona, "CODEX_HOME=" + persona + "/codex", "CLAUDE_CONFIG_DIR=" + persona + "/claude", "TERM=dumb", "NO_COLOR=1", "HC_TERMINAL_ID=t42",
		"ARGO_PORT=30000", "ARGO_PORT_RANGE=30000-30009", "ARGO_ROOT_PATH=" + persona, "ARGO_WORKTREE_PATH=" + persona + "/tree"}
	startup := []string{"ENV", "BASH_ENV", "ZDOTDIR", "LOOM_USER_ZDOTDIR", "LOOM_DEVICE_ENV", "HISTFILE", "BROWSER",
		"TMUX", "TMUX_PANE", "STY", "ZELLIJ", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "ORCA_TERMINAL_HANDLE",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"}
	for _, key := range startup {
		core = append(core, key+"="+filepath.Join(persona, key))
	}
	server := &Server{baseEnv: []string{"PWD=" + home, "TERM_PROGRAM=Argo"}}
	gate := filepath.Join(home, "start gate")
	if err := os.WriteFile(gate, []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// An absent CWD must be rejected before terminal.run can default to
	// the external core's working directory.
	if _, err := server.create(CreateSpec{Command: []string{"/usr/bin/env"}}); err == nil || err.Error() != "cwd must be absolute" {
		t.Fatalf("create without cwd: %v", err)
	}
	// Compare whole entries so an explicit KEY= differs from no key.
	entry := func(env []string, key string) string {
		for _, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				return kv
			}
		}
		return ""
	}
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"different", []string{"SHELL=/bin/sh", "HOME=" + home, "PATH=" + home, "CODEX_HOME=" + home + "/codex", "CLAUDE_CONFIG_DIR=" + home + "/claude", "TERM=vt100"}},
		{"worktree", []string{"ARGO_PORT=31000", "ARGO_PORT_RANGE=31000-31009", "ARGO_ROOT_PATH=" + home, "ARGO_WORKTREE_PATH=" + work}},
		{"startup", []string{"ZDOTDIR=" + home, "BASH_ENV=", "XDG_CONFIG_HOME=" + home, "HISTFILE=" + home + "/history"}},
		{"partial", []string{"HOME=" + home, "PATH=" + home}},
		{"unset", nil},
		{"empty", []string{"SHELL=", "HOME=", "PATH=", "CODEX_HOME=", "CLAUDE_CONFIG_DIR=", "TERM="}},
	} {
		for name, f := range map[string]string{"gate": gate, "no-gate": ""} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				env := server.terminalEnvironment("argo-id", "ctx", tc.extra)
				params := buildHCRunParams("instance", sessionStartSpec{
					CWD: work, Command: []string{"/usr/bin/env"}, Env: env,
				}, f)
				out := strings.Split(runHCChild(t, core, params), "\n")
				for _, key := range append(startup, "SHELL", "HOME", "PATH", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "NO_COLOR",
					"ARGO_PORT", "ARGO_PORT_RANGE", "ARGO_ROOT_PATH", "ARGO_WORKTREE_PATH") {
					if got, want := entry(out, key), entry(tc.extra, key); got != want {
						t.Errorf("%s: got %q, want %q", key, got, want)
					}
				}
				for _, want := range []string{"PWD=" + work, "TERM=xterm-256color", "TERM_PROGRAM=Argo", "HC_TERMINAL_ID=t42"} {
					if !slices.Contains(out, want) {
						t.Errorf("missing %s in child %q", want, out)
					}
				}
			})
		}
	}
}

func TestHCSharedLocalCLI(t *testing.T) {
	persona, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	script(t, filepath.Join(persona, "local-tool"), `printf 'persona|%s|%s' "$HOME" "$CODEX_HOME"`)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	script(t, filepath.Join(bin, "local-tool"), `printf '%s|%s|%s|%s' "$HOME" "$(pwd -P)" "${CODEX_HOME-unset}" "$1"`)
	core := []string{"PATH=" + persona, "HOME=" + persona, "CODEX_HOME=" + persona + "/codex"}
	checkPersona := func() {
		t.Helper()
		probe := herdrcore.RunParams{Cwd: persona, Argv: []string{"/bin/sh", "-c", "local-tool"}}
		if got, want := runHCChild(t, core, probe), "persona|"+persona+"|"+persona+"/codex"; got != want {
			t.Fatalf("Persona CLI got %q, want %q", got, want)
		}
	}
	checkPersona()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ARGO_WORKTREE_PATH", persona)
	t.Setenv("ARGO_PORT", "30000")
	physical, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"minimal-path", "unset-path"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PATH", work)
			if name == "unset-path" {
				if err := os.Unsetenv("PATH"); err != nil {
					t.Fatal(err)
				}
			}
			env := NewServer().terminalEnvironment("argo-id", "ctx", nil)
			if lookupEnv(env, "ARGO_WORKTREE_PATH") != "" || lookupEnv(env, "ARGO_PORT") != "" {
				t.Fatal("new terminal inherited ptyd's launch worktree")
			}
			prog, ok := resolveExecInEnv("local-tool", work, env)
			if !ok {
				t.Fatal("local-tool missing from Argo PATH")
			}
			const arg = "space and $HOME"
			params := buildHCRunParams("instance", sessionStartSpec{
				CWD: work, Command: []string{prog, arg}, Env: env,
			}, "")
			if got, want := runHCChild(t, core, params), home+"|"+physical+"|unset|"+arg; got != want {
				t.Fatalf("local CLI got %q, want %q", got, want)
			}
		})
	}
	checkPersona()
}

// Exercise the real Start path, including its FIFO and terminal.run encoding.
// The private HC peer starts a real child with Persona's environment as base.
func TestHCExternalPersonaEnvironment(t *testing.T) {
	persona, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	script(t, filepath.Join(persona, "local-tool"), `echo persona`)
	script(t, filepath.Join(home, "local-tool"), `echo argo`)
	core := []string{"HOME=" + persona, "PATH=" + persona, "SHELL=/bin/bash", "CODEX_HOME=" + persona + "/codex", "TERM=dumb", "HC_TERMINAL_ID=t42"}
	probe := []string{"/bin/sh", "-c", `test -f ready || exit 9; printf '%s|%s|%s|%s|%s|%s|%s|%s' "$$" "$SHELL" "$HOME" "$PWD" "${CODEX_HOME-unset}" "$TERM" "$(local-tool)" "$HC_TERMINAL_ID"`}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var output bytes.Buffer
	var ht herdrcore.Terminal
	var fifo string
	wait := make(chan error, 1)
	s, _ := newHCReadoptServer(t, hcPipe(t, func(method string, raw json.RawMessage) any {
		switch method {
		case "terminal.run":
			var params herdrcore.RunParams
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Error(err)
				return nil
			}
			if len(params.Argv) <= len(probe)+4 {
				t.Error("terminal.run omitted the FIFO")
				return nil
			}
			fifo = params.Argv[4]
			cmd := hcChildCommand(ctx, core, params)
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Error(err)
				return nil
			}
			ht = herdrcore.Terminal{Address: "t42", PID: &cmd.Process.Pid, State: "live", Labels: params.Labels}
			go func() { wait <- cmd.Wait() }()
			return ht
		case "terminal.attach":
			return herdrcore.AttachResult{Terminal: ht, Channel: 1}
		case "doc.get":
			return &herdrcore.Error{Kind: "denied", Message: "private layout"}
		}
		t.Errorf("unexpected HC RPC %s", method)
		return nil
	}))
	s.baseEnv = []string{"HOME=" + home, "PATH=" + home, "SHELL=/bin/sh"}
	sess, err := s.backend.Start(sessionStartSpec{
		ID: "argo", CWD: work, Command: probe, Env: s.terminalEnvironment("argo", "ctx", nil),
		HoldStartGate: true, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	select {
	case err := <-wait:
		t.Fatalf("child exited before gate release: %v, output=%s", err, &output)
	case <-sess.(*hcSession).placementDone:
	}
	if fi, err := os.Stat(fifo); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("startup gate is not an open FIFO: %v", err)
	}
	if err := os.WriteFile(filepath.Join(work, "ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	sess.ReleaseStartGate()
	if err := <-wait; err != nil {
		t.Fatalf("child: %v, output=%s", err, &output)
	}
	want := fmt.Sprintf("%d|/bin/sh|%s|%s|unset|xterm-256color|argo|t42", sess.PID(), home, work)
	if got := output.String(); got != want {
		t.Fatalf("child got %q, want %q", got, want)
	}
	if _, err := os.Stat(fifo); !os.IsNotExist(err) {
		t.Fatalf("gate not removed after release: %v", err)
	}
}
