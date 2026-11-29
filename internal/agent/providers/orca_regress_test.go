package providers

// Regression tests for Orca problems (docs/api.md v1.15, TESTPLAN 第 12 节).

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// homeHash fingerprints every path, mode and content under the user's CLI
// configuration: ~/.claude, ~/.claude.json and ~/.codex.
func homeHash(t *testing.T, home string) string {
	t.Helper()
	var lines []string
	for _, root := range []string{".claude", ".claude.json", ".codex"} {
		filepath.WalkDir(filepath.Join(home, root), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				lines = append(lines, p+" "+err.Error())
				return nil
			}
			info, _ := d.Info()
			line := p + " " + info.Mode().String()
			if d.Type().IsRegular() {
				b, _ := os.ReadFile(p)
				sum := sha256.Sum256(b)
				line += " " + hex.EncodeToString(sum[:])
			}
			lines = append(lines, line)
			return nil
		})
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0700)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// OR-3: Orca wrote its managed hooks into ~/.claude/settings.json and wrote
// them back when the user removed them. Loom launches, observes, forks and
// ends Claude- and Codex-engine agents with session-scoped arguments only
// (--plugin-dir in the run directory, -c for Codex): the user's global
// configuration keeps its exact bytes.
//
// Mutation: put the observer plugin under $HOME/.claude in LaunchArgs → red.
func TestRegressOR3ForkAndHooksNeverWriteUserConfig(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	cwd := filepath.Join(home, "proj")
	os.MkdirAll(cwd, 0755)
	mustWrite(t, filepath.Join(home, ".claude", "settings.json"), `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo mine"}]}]}}`)
	mustWrite(t, filepath.Join(home, ".claude.json"), `{"numStartups":1}`)
	mustWrite(t, filepath.Join(home, ".codex", "config.toml"), "model = \"gpt-5\"\n")
	// Native records the CLIs themselves wrote before (fork sources).
	sid := store.UUID()
	transcript := filepath.Join(home, ".claude", "projects", ClaudeProjectPath(cwd), sid+".jsonl")
	mustWrite(t, transcript, `{"type":"user","sessionId":"`+sid+`","message":{"role":"user","content":"hi"},"timestamp":"2026-10-31T00:00:00Z"}`+"\n")
	codexID := store.UUID()
	codexFile := filepath.Join(home, ".codex", "sessions", "2026", "10", "31", "rollout-"+codexID+".jsonl")
	mustWrite(t, codexFile, `{"type":"session_meta","payload":{"id":"`+codexID+`","cwd":"`+cwd+`"}}`+"\n")
	before := homeHash(t, home)

	exe := filepath.Join(home, "bin", "argo")
	claude := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: cwd, LaunchID: store.UUID(), RootSessionID: sid,
		Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"}}
	codex := model.Manifest{Version: 1, ID: store.NewID(), Created: time.Now().UTC(), CWD: cwd, LaunchID: store.UUID(),
		Profile: model.Profile{Name: "Codex", Engine: "codex", Command: "codex"}}
	for _, m := range []model.Manifest{claude, codex} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		args, err := LaunchArgs(m, exe)
		if err != nil {
			t.Fatal(err)
		}
		if m.Profile.Engine == "claude" {
			i := slices.Index(args, "--plugin-dir")
			dir, _ := store.Dir(m.ID)
			if i < 0 || !strings.HasPrefix(args[i+1], dir+string(filepath.Separator)) {
				t.Fatalf("observer plugin is not session-scoped: %q", args)
			}
		}
	}
	// The observer receives hooks (start, subagents, stop) for the run.
	t.Setenv("LOOM_RUN_ID", claude.ID)
	t.Setenv("LOOM_LAUNCH_ID", claude.LaunchID)
	for _, in := range []string{
		`{"hook_event_name":"SessionStart","source":"startup","session_id":"` + sid + `","transcript_path":"` + transcript + `"}`,
		`{"hook_event_name":"SubagentStart","session_id":"` + sid + `","agent_id":"a1","agent_type":"worker"}`,
		`{"hook_event_name":"SubagentStop","session_id":"` + sid + `","agent_id":"a1","agent_type":"worker"}`,
		`{"hook_event_name":"Stop","session_id":"` + sid + `"}`,
	} {
		if err := ReceiveHook(strings.NewReader(in)); err != nil {
			t.Fatal(err)
		}
	}
	if s := Load(claude); len(s.Agents) < 2 {
		t.Fatalf("hooks not observed: %+v", s.Agents)
	}
	// Forks of both engines.
	if err := store.Write(codex.ID, "binding.json", Binding{SessionID: codexID, Transcript: codexFile}); err != nil {
		t.Fatal(err)
	}
	for _, src := range []model.Manifest{claude, codex} {
		f, err := ForkManifest(src)
		if err != nil {
			t.Fatalf("fork %s: %v", src.Profile.Engine, err)
		}
		if err := store.Create(f); err != nil {
			t.Fatal(err)
		}
		args, err := LaunchArgs(f, exe)
		if err != nil {
			t.Fatal(err)
		}
		if src.Profile.Engine == "claude" && !slices.Contains(args, "--fork-session") || src.Profile.Engine == "codex" && !slices.Contains(args, "fork") {
			t.Fatalf("fork args %q", args)
		}
		Load(f)
	}
	Load(codex)
	if after := homeHash(t, home); after != before {
		t.Fatal("launching, observing or forking agents changed ~/.claude, ~/.claude.json or ~/.codex")
	}
}

// OR-10: Orca (and the Feishu assistant on top of it) hid traex agents
// behind a fixed provider allowlist. Loom recognises agents from the
// configurable profiles: a profile added in config.json is offered for
// launching and its command typed by hand in a plain terminal is recognised
// as an agent of its engine.
//
// Mutation: drop the profile loop in UnmanagedEngine (only claude/codex
// remain) → red.
func TestRegressOR10ConfiguredProfilesAreRecognised(t *testing.T) {
	if isolate(t) {
		return
	}
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	if UnmanagedEngine("traex") != "" {
		t.Fatal("traex recognised without a profile")
	}
	mustWrite(t, filepath.Join(config, "loom", "config.json"), `{"profiles":[{"name":"Trae X","engine":"claude","command":"traex"},{"name":"My Codex","engine":"codex","command":"/opt/tools/bin/mycodex"}]}`)
	profiles, err := Profiles()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range profiles {
		names[p.Name] = true
	}
	// Claude Code itself is listed only when detected (api.md v1.21); the
	// test's PATH is empty.
	if !names["Trae X"] || !names["My Codex"] {
		t.Fatalf("profiles %+v", profiles)
	}
	for in, want := range map[string]string{"traex": "claude", "/home/u/.local/bin/traex": "claude", "mycodex": "codex", "claude": "claude", "bash": ""} {
		if got := UnmanagedEngine(in); got != want {
			t.Fatalf("UnmanagedEngine(%q) = %q, want %q", in, got, want)
		}
	}
}
