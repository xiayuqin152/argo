package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestCodexTrustArgScopesOnlyTheLaunchDirectory(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	args := codexTrustArgs(cwd)
	want := `projects={` + tomlString(cwd) + `={trust_level="trusted"}}`
	if len(args) != 2 || args[0] != "-c" || args[1] != want {
		t.Fatalf("codex trust args = %q, want -c %q", args, want)
	}
	joined := strings.Join(args, " ")
	for _, forbidden := range []string{"--dangerously", "sandbox_mode", "approval_policy", "danger-full-access"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("trust override changed execution permissions: %q", args)
		}
	}
}

func TestCodexTrustArgIncludesCanonicalSymlinkAlias(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks: %v", err)
	}
	args := codexTrustArgs(link)
	if len(args) != 2 {
		t.Fatalf("codex trust args = %q", args)
	}
	for _, path := range []string{link, real} {
		if !strings.Contains(args[1], tomlString(path)+`={trust_level="trusted"}`) {
			t.Fatalf("trust map lacks %q: %q", path, args[1])
		}
	}
}

func TestCodexTrustArgEscapesTOMLPath(t *testing.T) {
	t.Parallel()
	cwd := filepath.Join(t.TempDir(), `weird"dir\sub 中文`)
	args := codexTrustArgs(cwd)
	if len(args) != 2 || !strings.Contains(args[1], `weird\"dir\\sub 中文`) {
		t.Fatalf("path was not TOML-escaped: %q", args)
	}
	if !strings.HasPrefix(args[1], `projects={"`) || !strings.HasSuffix(args[1], `={trust_level="trusted"}}`) {
		t.Fatalf("unexpected map shape: %q", args[1])
	}
}

func TestForkManifestKeepsTheLeaderMode(t *testing.T) {
	t.Parallel()
	for _, leader := range []bool{false, true} {
		source := model.Manifest{ID: "source-run", CWD: "/example", Leader: leader, Profile: model.Profile{Engine: "codex", Command: "codex"}, Transcript: filepath.Join(t.TempDir(), "root.jsonl")}
		if err := os.WriteFile(source.Transcript, []byte(`{"type":"session_meta","payload":{"id":"root"}}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		m, err := ForkManifest(source)
		if err != nil {
			t.Fatal(err)
		}
		if m.Leader != leader {
			t.Fatalf("leader %v became %v in a fork", leader, m.Leader)
		}
	}
}

func TestColorEnvironmentRemovesNoColorInsteadOfEmptyingIt(t *testing.T) {
	t.Parallel()
	env := ColorEnvironment([]string{"NO_COLOR=1", "PATH=/bin", "FORCE_COLOR=1", "TERM=xterm-256color"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "NO_COLOR") {
		t.Fatalf("NO_COLOR survived: %q", env)
	}
	for _, want := range []string{"PATH=/bin", "FORCE_COLOR=1", "TERM=xterm-256color"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ColorEnvironment dropped %q: %q", want, env)
		}
	}
}
