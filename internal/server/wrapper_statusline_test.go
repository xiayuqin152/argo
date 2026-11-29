package server

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wrapperSnippet is the Python fragment docs/api.md tells wrapper authors to
// add; the test runs it exactly as documented.
func wrapperSnippet(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "api.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "<!-- loom-statusline-wrapper-snippet -->")
	block, _, ok2 := strings.Cut(rest, "<!-- /loom-statusline-wrapper-snippet -->")
	_, code, ok3 := strings.Cut(block, "```python\n")
	code, _, ok4 := strings.Cut(code, "```")
	if !ok || !ok2 || !ok3 || !ok4 {
		t.Fatal("docs/api.md has no wrapper statusLine snippet")
	}
	var out []string
	for _, line := range strings.Split(code, "\n") {
		out = append(out, strings.TrimPrefix(line, "   ")) // the list indent
	}
	return strings.Join(out, "\n")
}

// cli_more 缺口 2: a wrapper that passes its own --settings gets no Loom
// --settings, but its launch environment names Loom's session settings; the
// documented merge puts Loom's statusLine into the settings the wrapper hands
// to claude, and the wrapper's own keys stay.
func TestWrapperMergesLoomStatusLine(t *testing.T) {
	if isolate(t) {
		return
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	out := t.TempDir()
	render := filepath.Join(out, "render.py")
	write(t, render, "import json, os\ncfg = {\"model\": \"wrapper-model\", \"env\": {\"X\": \"1\"}}\n"+wrapperSnippet(t)+
		"\nwith open(os.environ[\"SETTINGS_FILE\"], \"w\") as fh:\n    json.dump(cfg, fh)\n")
	write(t, filepath.Join(bin, "fakeclaude"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+filepath.Join(out, "args")+"\nexec sleep 60\n")
	os.Chmod(filepath.Join(bin, "fakeclaude"), 0755)
	wrapper := "#!/bin/sh\nSETTINGS_FILE=" + filepath.Join(out, "rendered.json") + " " + python + " " + render + " || exit 1\n" +
		filepath.Join(bin, "fakeclaude") + " --settings " + filepath.Join(out, "rendered.json") + " \"$@\"\n"
	write(t, filepath.Join(bin, "fakewrap"), wrapper)
	os.Chmod(filepath.Join(bin, "fakewrap"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake Wrap","engine":"claude","command":"fakewrap"}]}`)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake Wrap"}, &term)
	if term.Agent == nil {
		t.Fatalf("not an Agent: %+v", term)
	}
	var args []byte
	deadline := time.Now().Add(10 * time.Second)
	for {
		if args, err = os.ReadFile(filepath.Join(out, "args")); err == nil && len(args) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the wrapper never started claude")
		}
		time.Sleep(20 * time.Millisecond)
	}
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	settings := 0
	for i, a := range lines {
		if a == "--settings" {
			settings++
			if i+1 >= len(lines) || lines[i+1] != filepath.Join(out, "rendered.json") {
				t.Fatalf("claude got Argo's --settings next to the wrapper's: %q", lines)
			}
		}
	}
	if settings != 1 {
		t.Fatalf("claude args: %q", lines)
	}
	b, err := os.ReadFile(filepath.Join(out, "rendered.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Model      string `json:"model"`
		StatusLine struct {
			Type, Command string
		} `json:"statusLine"`
		Skip bool `json:"skipDangerousModePermissionPrompt"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "wrapper-model" {
		t.Fatalf("the wrapper's own settings changed: %s", b)
	}
	if cfg.StatusLine.Type != "command" || !strings.HasSuffix(cfg.StatusLine.Command, " statusline") {
		t.Fatalf("Argo's statusLine was not merged: %s", b)
	}
}
