//go:build linux || darwin

package providers

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func codexRebindRun(t *testing.T, id string) (model.Manifest, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: id, NativeHome: home, Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return m, home
}

func codexRollout(t *testing.T, home, id string) (path string, hold func()) {
	t.Helper()
	path = filepath.Join(home, "sessions", "2026", "01", "01", "rollout-"+id+".jsonl")
	writeLines(t, path, codexMeta(id, "", ""))
	return path, func() {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
	}
}

// Audit #2: after /new the Codex process holds another root thread; the run
// follows it, and a queued message goes there, not to the conversation left.
func TestCodexNewThreadRebindsTheRun(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "rebind-run")
	oldPath, _ := codexRollout(t, home, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: oldPath}); err != nil {
		t.Fatal(err)
	}
	newPath, hold := codexRollout(t, home, "new")
	hold() // only the new rollout is open: Codex closed the old one
	if got := LiveCodexThread(m); got != "new" {
		t.Fatalf("LiveCodexThread = %q, want the thread after /new", got)
	}
	want, _ := filepath.EvalSymlinks(newPath)
	if b := BindExplicit(m); b.SessionID != "new" || b.Transcript != want {
		t.Fatalf("binding = %+v", b)
	}
}

func TestCodexRebindNeedsOneUnambiguousRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "rebind-ambiguous")
	oldPath, holdOld := codexRollout(t, home, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: oldPath}); err != nil {
		t.Fatal(err)
	}
	holdOld()
	_, holdNew := codexRollout(t, home, "new")
	holdNew()
	// the bound thread is still open next to another one: nothing says which is live
	if got := LiveCodexThread(m); got != "old" {
		t.Fatalf("both open → %q, want the bound thread", got)
	}
	if b := BindExplicit(m); b.SessionID != "old" {
		t.Fatalf("binding moved without evidence: %+v", b)
	}
	// two other roots, none of them the bound one: do not queue into the old thread
	m2, home2 := codexRebindRun(t, "rebind-neither")
	p, _ := codexRollout(t, home2, "old")
	if err := store.Write(m2.ID, "binding.json", Binding{SessionID: "old", Transcript: p}); err != nil {
		t.Fatal(err)
	}
	_, h1 := codexRollout(t, home2, "x")
	_, h2 := codexRollout(t, home2, "y")
	h1()
	h2()
	if got := LiveCodexThread(m2); got != "" {
		t.Fatalf("neither open → %q, want the terminal fallback", got)
	}
}

func TestCodexWithoutProcessEvidenceKeepsTheBinding(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: "no-process", Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: "/x"}); err != nil {
		t.Fatal(err)
	}
	if got := LiveCodexThread(m); got != "old" {
		t.Fatalf("LiveCodexThread = %q", got)
	}
}

func TestLoadFollowsACodexNewThread(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "rebind-load")
	oldPath, _ := codexRollout(t, home, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: oldPath}); err != nil {
		t.Fatal(err)
	}
	newPath, hold := codexRollout(t, home, "new")
	hold()
	s := Load(m)
	want, _ := filepath.EvalSymlinks(newPath)
	if s.Source != want || s.Agents[0].ID != "new" {
		t.Fatalf("Load source=%q lead=%q, want the new thread %q", s.Source, s.Agents[0].ID, want)
	}
}

func TestLoadUserTurnsFollowsACodexNewThread(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "rebind-ledger")
	oldPath, _ := codexRollout(t, home, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: oldPath}); err != nil {
		t.Fatal(err)
	}
	newPath, hold := codexRollout(t, home, "new")
	appendFile(t, newPath, jsonLine(t, ledgerTurnRecord("codex", "new-prompt", "new thread requirement", 1)))
	hold()
	turns, err := LoadUserTurns(m)
	if err != nil || len(turns) != 1 || turns[0].NativeID != "new-prompt" {
		t.Fatalf("new thread turns: %+v %v", turns, err)
	}
}

func TestCodexRebindIntervalPerPlatform(t *testing.T) {
	t.Parallel()
	if got := codexRebindInterval("linux"); got != 2*time.Second {
		t.Fatalf("linux = %v", got)
	}
	if got := codexRebindInterval("darwin"); got != 15*time.Second {
		t.Fatalf("darwin = %v", got)
	}
	if codexRebindEvery != codexRebindInterval(runtime.GOOS) {
		t.Fatalf("the running platform does not use its own interval: %v", codexRebindEvery)
	}
}
