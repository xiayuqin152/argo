package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/codexqueue"
)

var _ NativeDeliverer = (*CodexDeliverer)(nil)

// codexFakeScript is both the fake agent CLI and its `queue` subcommand. It
// records the arguments and the executable path that ran it (ID_OUT), so a
// test can tell which codex was used.
const codexFakeScript = `#!/bin/sh
if [ "$1" = queue ] && [ "$2" = --help ]; then
  echo "Usage: codex queue [OPTIONS] --thread <THREAD> --message <TEXT>"
  exit 0
fi
if [ "$1" = queue ]; then
  : > "$ARGS_OUT"
  for a in "$@"; do printf '%s\036' "$a" >> "$ARGS_OUT"; done
  [ -n "$ENV_OUT" ] && printf '%s' "$CODEX_HOME" > "$ENV_OUT"
  [ -n "$DIR_OUT" ] && printf '%s' "$PWD" > "$DIR_OUT"
  [ -n "$ID_OUT" ] && printf '%s' "$0" > "$ID_OUT"
  exit 0
fi
exit 2
`

func writeCodexFake(t *testing.T, dir, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "codex")
	if err := os.WriteFile(path, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func codexFake(t *testing.T) string {
	t.Helper()
	return writeCodexFake(t, t.TempDir(), codexFakeScript)
}

func codexArgs(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(b), "\x1e")
	if len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// codexFixture stores one run; path is the profile's detected executable and
// bind writes the native thread binding.
func codexFixture(t *testing.T, engine, path, nativeHome string, bind bool) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	run := store.NewID()
	m := model.Manifest{
		Version: 1, ID: run, Created: time.Now().UTC(), CWD: t.TempDir(),
		Profile: model.Profile{Name: "Codex", Engine: engine, Command: "codex", Path: path}, NativeHome: nativeHome,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if bind {
		if err := store.Write(run, "binding.json", providers.Binding{SessionID: "thread-9"}); err != nil {
			t.Fatal(err)
		}
	}
	return run
}

func fixtureDeliverer(t *testing.T, script string) *CodexDeliverer {
	t.Helper()
	return &CodexDeliverer{Queue: codexqueue.NewWith(codexqueue.Options{
		LookPath: func(string) (string, error) { return script, nil },
	})}
}

func TestCodexQueueUsesDeclaredHomeBeforeBinding(t *testing.T) {
	if isolate(t) {
		return
	}
	home, other := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", other)
	m := model.Manifest{Profile: model.Profile{Engine: "codex", NativeHome: home}}
	env := codexEnvironment(m)
	if !slices.Contains(env, "CODEX_HOME="+home) || slices.Contains(env, "CODEX_HOME="+other) {
		t.Fatal("queue command did not use the declared Codex home")
	}
}

func TestCodexDelivererUsesNativeQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	argsOut := filepath.Join(t.TempDir(), "args")
	envOut := filepath.Join(t.TempDir(), "env")
	dirOut := filepath.Join(t.TempDir(), "dir")
	t.Setenv("ARGS_OUT", argsOut)
	t.Setenv("ENV_OUT", envOut)
	t.Setenv("DIR_OUT", dirOut)
	home := filepath.Join(t.TempDir(), "codex-home")
	script := codexFake(t)
	run := codexFixture(t, "codex", script, home, true)
	d := fixtureDeliverer(t, script)

	handled, err := d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: "fix the failing test", Submit: true})
	if err != nil || !handled {
		t.Fatalf("DeliverNative: handled=%v err=%v", handled, err)
	}
	want := []string{"queue", "--thread=thread-9", "--message=fix the failing test"}
	if got := codexArgs(t, argsOut); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("args: %q, want %q", got, want)
	}
	if b, _ := os.ReadFile(envOut); string(b) != home {
		t.Fatalf("CODEX_HOME: %q, want %q", b, home)
	}
	m, _ := store.Manifest(run)
	if b, _ := os.ReadFile(dirOut); string(b) != m.CWD {
		t.Fatalf("cwd: %q, want %q", b, m.CWD)
	}
}

// The Agent was started from providers.Executable(profile): its detected
// absolute Path wins over a different codex on PATH.
func TestCodexDelivererUsesProfilePathOutsidePATH(t *testing.T) {
	if isolate(t) {
		return
	}
	argsOut := filepath.Join(t.TempDir(), "args")
	idOut := filepath.Join(t.TempDir(), "id")
	t.Setenv("ARGS_OUT", argsOut)
	t.Setenv("ID_OUT", idOut)
	profilePath := codexFake(t)
	otherDir := t.TempDir()
	writeCodexFake(t, otherDir, codexFakeScript)
	t.Setenv("PATH", otherDir+":"+os.Getenv("PATH"))
	run := codexFixture(t, "codex", profilePath, "", true)

	handled, err := NewCodexDeliverer().DeliverNative(context.Background(), NativeMessage{Run: run, Text: "hello", Submit: true})
	if err != nil || !handled {
		t.Fatalf("DeliverNative: handled=%v err=%v", handled, err)
	}
	if b, _ := os.ReadFile(idOut); string(b) != profilePath {
		t.Fatalf("ran %q, want the profile path %q", b, profilePath)
	}
}

// A profile without a detected Path resolves like the Agent launch does:
// PATH first, then ~/.local/bin.
func TestCodexDelivererResolvesLocalBin(t *testing.T) {
	if isolate(t) {
		return
	}
	argsOut := filepath.Join(t.TempDir(), "args")
	idOut := filepath.Join(t.TempDir(), "id")
	t.Setenv("ARGS_OUT", argsOut)
	t.Setenv("ID_OUT", idOut)
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin")
	local := writeCodexFake(t, bin, codexFakeScript)
	t.Setenv("PATH", t.TempDir()) // nothing on PATH: ~/.local/bin is next
	run := codexFixture(t, "codex", "", "", true)

	handled, err := NewCodexDeliverer().DeliverNative(context.Background(), NativeMessage{Run: run, Text: "hello", Submit: true})
	if err != nil || !handled {
		t.Fatalf("DeliverNative: handled=%v err=%v", handled, err)
	}
	if b, _ := os.ReadFile(idOut); string(b) != local {
		t.Fatalf("ran %q, want %q", b, local)
	}
}

func TestCodexDelivererFallsBack(t *testing.T) {
	if isolate(t) {
		return
	}
	cases := []struct {
		name   string
		engine string
		bind   bool
		submit bool
	}{
		{name: "another engine", engine: "claude", bind: true, submit: true},
		{name: "no bound thread", engine: "codex", bind: false, submit: true},
		{name: "editable paste", engine: "codex", bind: true, submit: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsOut := filepath.Join(t.TempDir(), "args")
			t.Setenv("ARGS_OUT", argsOut)
			script := codexFake(t)
			run := codexFixture(t, tc.engine, script, "", tc.bind)
			d := fixtureDeliverer(t, script)
			handled, err := d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: "hello", Submit: tc.submit})
			if err != nil || handled {
				t.Fatalf("DeliverNative: handled=%v err=%v", handled, err)
			}
			if _, err := os.Stat(argsOut); err == nil {
				t.Fatal("codex was called although the message must fall back to the PTY")
			}
		})
	}
}

func TestCodexDelivererMissingExecutableFallsBack(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	run := codexFixture(t, "codex", "", "", true)
	handled, err := NewCodexDeliverer().DeliverNative(context.Background(), NativeMessage{Run: run, Text: "hello", Submit: true})
	if err != nil || handled {
		t.Fatalf("DeliverNative: handled=%v err=%v", handled, err)
	}
}

func TestCodexDelivererUnknownRun(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	d := fixtureDeliverer(t, codexFake(t))
	handled, err := d.DeliverNative(context.Background(), NativeMessage{Run: "missing-run", Text: "hello", Submit: true})
	if handled || err == nil {
		t.Fatalf("DeliverNative: handled=%v err=%v", handled, err)
	}
}

func TestNewCodexDeliverer(t *testing.T) {
	t.Parallel()
	if d := NewCodexDeliverer(); d == nil || d.Queue == nil {
		t.Fatal("NewCodexDeliverer returned no deliverer")
	}
}

// The final native destination resolution must honor the same immutable
// identity as the queue: a /new between queue selection and this call may
// never turn the old message into an instruction for the replacement thread.
func TestCodexDelivererSessionIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	argsOut := filepath.Join(t.TempDir(), "args")
	t.Setenv("ARGS_OUT", argsOut)
	script := codexFake(t)
	run := codexFixture(t, "codex", script, t.TempDir(), true)
	m, _ := store.Manifest(run)
	expected := managedOrigin(m)
	d := fixtureDeliverer(t, script)
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: "replacement-thread"}); err != nil {
		t.Fatal(err)
	}
	handled, err := d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: "original conversation only", Submit: true, Target: &expected})
	if handled || !errors.Is(err, errWakeOrigin) {
		t.Fatalf("native queue accepted replacement: handled=%v err=%v", handled, err)
	}
	if b, _ := os.ReadFile(argsOut); len(b) > 0 {
		t.Fatalf("replacement thread got command: %q", b)
	}
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: expected.Session}); err != nil {
		t.Fatal(err)
	}
	handled, err = d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: "original home only", Submit: true, Target: &expected, Home: "/synthetic-other-native-home"})
	if handled || !errors.Is(err, errWakeOrigin) {
		t.Fatalf("native home switch accepted: %v %v", handled, err)
	}
	if b, _ := os.ReadFile(argsOut); len(b) > 0 {
		t.Fatalf("replacement native home received command: %q", b)
	}
	handled, err = d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: "original conversation only", Submit: true, Target: &expected})
	if err != nil || !handled {
		t.Fatalf("original thread refused: %v %v", handled, err)
	}
	if got := strings.Join(codexArgs(t, argsOut), " "); !strings.Contains(got, "--thread="+expected.Session) {
		t.Fatalf("wrong native target: %s", got)
	}
}

func TestCodexDelivererFollowsBoundHome(t *testing.T) {
	if isolate(t) {
		return
	}
	a, b := t.TempDir(), t.TempDir()
	script := codexFake(t)
	run := codexFixture(t, "codex", script, a, true)
	m, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	original := managedOrigin(m)
	var path string
	for _, home := range []string{a, b} {
		path = filepath.Join(home, "sessions", "rollout-"+original.Session+".jsonl")
		write(t, path, `{"type":"session_meta","payload":{"id":"`+original.Session+`","cwd":"`+m.CWD+`"}}`+"\n")
	}
	if err := store.Write(run, "binding.json", providers.Binding{SessionID: original.Session, Transcript: path}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "env")
	t.Setenv("ARGS_OUT", filepath.Join(t.TempDir(), "args"))
	t.Setenv("ENV_OUT", out)
	d := fixtureDeliverer(t, script)
	msg := NativeMessage{Run: run, Text: "selected home only", Submit: true, Target: &original, Home: a}
	if sent, err := d.DeliverNative(context.Background(), msg); sent || !errors.Is(err, errWakeOrigin) {
		t.Errorf("stale launch home accepted: sent=%v err=%v", sent, err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale destination executed codex queue")
	}
	msg.Home = b
	if sent, err := d.DeliverNative(context.Background(), msg); sent || !errors.Is(err, errWakeOrigin) {
		t.Fatalf("foreign binding overrode the launch home: sent=%v err=%v", sent, err)
	}
	if got := manifestTranscriptPath(m); got != "" {
		t.Fatalf("queue cursor used rejected binding: %q", got)
	}
	// Reopening updates the launch home as well as the observed binding.
	m.NativeHome = b
	if err := store.Write(run, "manifest.json", m); err != nil {
		t.Fatal(err)
	}
	if got := manifestTranscriptPath(m); got != path {
		t.Fatalf("reopened queue cursor = %q, want %q", got, path)
	}
	hub := &queueHub{s: &Server{Native: d, agents: &agentHub{}}}
	item := queueItem{ID: queueID(), Text: msg.Text, Submit: true, Target: &original}
	var q runQueue
	q.mu.Lock()
	sent, _, err := hub.nativeDeliver(run, &q, target{run: run, engine: "codex"}, item)
	q.mu.Unlock()
	if !sent || err != nil {
		t.Errorf("bound home refused: sent=%v err=%v", sent, err)
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != b {
		t.Errorf("queue CODEX_HOME = %q, want %q, err=%v", got, b, err)
	}
	var stored runQueue
	if err := stored.loadSession(run); err != nil || len(stored.doc.Items) != 1 || !stored.doc.Items[0].nativeAccepted() || stored.doc.Items[0].Native.home != b {
		t.Fatalf("queue receipt lost the selected home: %+v, %v", stored.doc.Items, err)
	}
}

func TestCodexDelivererSlashCommandBypass(t *testing.T) {
	if isolate(t) {
		return
	}
	script := codexFake(t)
	run := codexFixture(t, "codex", script, t.TempDir(), true)
	d := fixtureDeliverer(t, script)

	for _, slash := range []string{"/compact", "/new", "/clear", "/my-skill", "/custom:cmd arg1 arg2"} {
		argsOut := filepath.Join(t.TempDir(), "args")
		t.Setenv("ARGS_OUT", argsOut)
		handled, err := d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: slash, Submit: true})
		if err != nil || handled {
			t.Fatalf("slash %q: handled=%v err=%v, want bypass (false, nil)", slash, handled, err)
		}
		if _, statErr := os.Stat(argsOut); statErr == nil {
			t.Fatalf("slash %q invoked codex queue instead of bypassing to TUI", slash)
		}
	}

	for _, nonSlash := range []string{"/tmp/foo", "/Users/a/b", "/etc/hosts", "/my-skill\nsecond line"} {
		argsOut := filepath.Join(t.TempDir(), "args")
		t.Setenv("ARGS_OUT", argsOut)
		handled, err := d.DeliverNative(context.Background(), NativeMessage{Run: run, Text: nonSlash, Submit: true})
		if err != nil || !handled {
			t.Fatalf("non-slash %q: handled=%v err=%v, want native delivery (true, nil)", nonSlash, handled, err)
		}
		if _, statErr := os.Stat(argsOut); statErr != nil {
			t.Fatalf("non-slash %q did not invoke codex queue: %v", nonSlash, statErr)
		}
	}
}
