package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// statusProbeCLI probes like Claude Code 2.1.318 (OSC 7501 ; ? then DA1, the
// DA1 answer ends the wait) and records whether the 7501 answer came first.
// herdr-core includes "blocked" in its OSC capability list, so the first
// letter c on the wire may still be part of the OSC, before the DA1 CSI.
// Then it reports idle, and blocked / working / done on a / w / d; Ctrl+C
// clears and exits.
const statusProbeCLI = `#!/bin/sh
st() { printf '\033]7501;state=%s:app=claude-code\033\\' "$1"; }
saved=$(stty -g)
stty raw -echo
printf '\033]7501;?\033\\\033[c'
reply=''
osc=$(printf '\033]7501;?')
csi=$(printf '\033[')
while :; do
  c=$(dd bs=1 count=1 2>/dev/null)
  reply="$reply$c"
  case "$reply" in *"$csi"*"c") break ;; esac
done
case "$reply" in
  *"$osc"*"$csi"*) echo 7501-first > "$HOME/probe.txt" ;;
  *) echo da1-only > "$HOME/probe.txt" ;;
esac
st idle
ctrl=$(printf '\003')
while :; do
  c=$(dd bs=1 count=1 2>/dev/null)
  case "$c" in
    a) st blocked ;;
    w) st working ;;
    d) st done ;;
    "$ctrl") st clear; break ;;
  esac
done
stty "$saved"
exit 0
`

// UX-C01 end to end in a real browser: the terminal answers the probe, loomd
// reads the reports from the stream, the page shows them and reports
// waiting/done to the (stub) Mac shell.
func TestProgramStatusBrowserDOM(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	chrome := os.Getenv("LOOM_CHROME")
	if chrome == "" {
		home, _ := os.UserHomeDir()
		chrome = filepath.Join(home, ".cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell")
	}
	if info, err := os.Stat(chrome); err != nil || info.IsDir() {
		t.Skip("headless Chromium is not installed (set LOOM_CHROME)")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "web", "dev", "program-status-dom.mjs"))
	if err != nil {
		t.Fatal(err)
	}

	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	bin := filepath.Join(home, "bin")
	cwd := filepath.Join(home, "a")
	for _, dir := range []string{cwd, bin} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(statusProbeCLI), 0755); err != nil {
		t.Fatal(err)
	}

	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	var ws struct {
		ID string `json:"id"`
	}
	if c := e.project("Program status", []string{cwd}, &ws); c != http.StatusOK {
		t.Fatalf("workspace: %d", c)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, script,
		"--base", fmt.Sprintf("http://127.0.0.1:%d", e.port()),
		"--token", e.token,
		"--home", home,
		"--ws", ws.ID,
		"--cwd", cwd,
		"--shots", filepath.Join(t.TempDir(), "program-status"),
	)
	cmd.Env = append(os.Environ(), "LOOM_CHROME="+chrome)
	output, runErr := cmd.CombinedOutput()
	t.Logf("browser output:\n%s", output)
	if runErr != nil {
		for _, name := range []string{"loomd.log", "ptyd.log"} {
			if b, err := os.ReadFile(filepath.Join(e.base, "state", "loom", name)); err == nil {
				t.Logf("--- %s ---\n%s", name, b)
			}
		}
		t.Fatalf("browser flow: %v", runErr)
	}
	if !strings.Contains(string(output), "PROGRAM_STATUS_DOM_OK") {
		t.Fatalf("browser flow did not report success:\n%s", output)
	}
}
