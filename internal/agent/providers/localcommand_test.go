package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// The records real Claude Code 2.1.289 wrote for `/model claude-sonnet-5-5`
// (err_proto-evidence/ft100/model_switch_probe.py): the caveat and the
// output, both when the model check came back. Only an output after the
// send counts.
func TestClaudeLocalCommandAfter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	m := model.Manifest{ID: "r", CWD: dir, Transcript: path}
	caveat := `{"type":"user","message":{"role":"user","content":"<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a request, and its output goes straight to the user. It's recorded here as context for later messages.</local-command-caveat>"},"isMeta":true,"timestamp":"2026-11-06T03:38:49.585Z"}`
	stdout := `{"type":"user","message":{"role":"user","content":"<local-command-stdout>Set model to ` + "`Sonnet 5.5`" + ` and saved as your default for new sessions</local-command-stdout>"},"timestamp":"2026-11-06T03:38:49.584Z"}`
	answer := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"<local-command-stdout>quoted</local-command-stdout>"}]},"timestamp":"2026-11-06T03:39:00Z"}`
	if err := os.WriteFile(path, []byte(caveat+"\n"+stdout+"\n"+answer+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for since, want := range map[time.Time]string{
		time.Date(2026, 11, 6, 3, 38, 45, 0, time.UTC): "Set model to `Sonnet 5.5` and saved as your default for new sessions",
		time.Date(2026, 11, 6, 3, 38, 50, 0, time.UTC): "",
	} {
		got, ok := ClaudeLocalCommandAfter(m, since)
		if got != want || ok != (want != "") {
			t.Errorf("since %v: %q %v, want %q", since, got, ok, want)
		}
	}
	if _, ok := ClaudeLocalCommandAfter(model.Manifest{ID: "none", CWD: dir, Transcript: filepath.Join(dir, "missing.jsonl")}, time.Time{}); ok {
		t.Error("a missing transcript has no command output")
	}

	// Newer Claude Code 2.1.289 system local_command record with ANSI escapes
	// and a trailing <forked-skill-launch> tag.
	sysPath := filepath.Join(dir, "sys.jsonl")
	sysLine := `{"type":"system","subtype":"local_command","content":"<local-command-stdout>\u001b[2mSet model to ` + "`Opus 4.6`" + `\u001b[22m</local-command-stdout>\n<forked-skill-launch>extra</forked-skill-launch>","timestamp":"2026-11-06T03:40:00Z"}`
	if err := os.WriteFile(sysPath, []byte(sysLine+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, ok := ClaudeLocalCommandAfter(model.Manifest{ID: "sys", CWD: dir, Transcript: sysPath}, time.Date(2026, 11, 6, 3, 39, 0, 0, time.UTC))
	if !ok || got != "Set model to `Opus 4.6`" {
		t.Fatalf("system local_command = %q %v, want %q", got, ok, "Set model to `Opus 4.6`")
	}

	// Direct path helper used by unmanaged Claude model switching.
	if got, ok := ClaudeLocalCommandAfterPath(sysPath, time.Date(2026, 11, 6, 3, 39, 0, 0, time.UTC)); !ok || got != "Set model to `Opus 4.6`" {
		t.Fatalf("ClaudeLocalCommandAfterPath(sys) = %q %v, want %q", got, ok, "Set model to `Opus 4.6`")
	}
	if got, ok := ClaudeLocalCommandAfterPath(path, time.Date(2026, 11, 6, 3, 38, 45, 0, time.UTC)); !ok || got != "Set model to `Sonnet 5.5` and saved as your default for new sessions" {
		t.Fatalf("ClaudeLocalCommandAfterPath(user) = %q %v", got, ok)
	}
	if _, ok := ClaudeLocalCommandAfterPath("", time.Time{}); ok {
		t.Fatal("empty path must return false")
	}
	if _, ok := ClaudeLocalCommandAfterPath(filepath.Join(dir, "nope.jsonl"), time.Time{}); ok {
		t.Fatal("missing path must return false")
	}
}
