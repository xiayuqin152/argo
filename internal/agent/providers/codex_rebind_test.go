//go:build linux || darwin

package providers

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

func TestForkManifestFollowsCodexNewBeforeObserver(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "fork-new")
	old, holdOld := codexRollout(t, home, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: old}); err != nil {
		t.Fatal(err)
	}
	// No root in this home yet. A copy in another home is not the source.
	_, other := codexRollout(t, t.TempDir(), "old")
	other()
	if f, err := ForkManifest(m); err == nil {
		t.Errorf("no current root: forked %q", f.ForkSourceID)
	}
	_, holdNew := codexRollout(t, home, "new")
	holdNew()
	f, err := ForkManifest(m) // before Load or LiveCodexThread can refresh the binding
	if err != nil {
		t.Fatal(err)
	}
	if f.ForkSourceID != "new" || f.NativeHome != home || f.RootSessionID != "" || f.Transcript != "" {
		t.Errorf("fork after /new: source=%q home=%q", f.ForkSourceID, f.NativeHome)
	}
	if err := store.Create(f); err != nil {
		t.Fatal(err)
	}
	args, err := LaunchArgs(f, "/example/argo")
	if tail := args[max(0, len(args)-2):]; err != nil || !slices.Equal(tail, []string{"fork", "new"}) {
		t.Errorf("fork argv after /new: %q %v", tail, err)
	}
	holdOld()
	if f, err := ForkManifest(m); err == nil {
		t.Errorf("two open roots: forked %q", f.ForkSourceID)
	}
	if b := BindExplicit(m); b.SessionID != "new" {
		t.Errorf("binding after /new: %+v", b)
	}
}

func TestForkManifestChecksSavedCodexRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "fork-ended")
	now := time.Now()
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &now}); err != nil {
		t.Fatal(err)
	}
	m.RootSessionID = "launch"
	m.Transcript, _ = codexRollout(t, home, "launch")
	m.NativeHome = "" // the original rollout still establishes the home
	saved, _ := codexRollout(t, home, "saved")
	other, _ := codexRollout(t, t.TempDir(), "saved")
	manual := model.Manifest{Profile: m.Profile, Transcript: saved}
	if f, err := ForkManifest(manual); err != nil || f.ForkSourceID != "saved" || f.NativeHome != home {
		t.Errorf("manual source: forked %q in %q, err=%v", f.ForkSourceID, f.NativeHome, err)
	}
	child, _ := codexRollout(t, home, "child")
	writeLines(t, child, codexMeta("child", "saved", "/root/member"))
	option, _ := codexRollout(t, home, "--last")
	for _, tc := range []struct{ id, path, want string }{
		{"saved", saved, "saved"},
		{"saved", other, ""},
		{"wrong", saved, ""},
		{"child", child, ""},
		{"--last", option, ""},
		{"missing", saved + ".missing", ""},
	} {
		if err := store.Write(m.ID, "binding.json", Binding{SessionID: tc.id, Transcript: tc.path}); err != nil {
			t.Fatal(err)
		}
		if f, err := ForkManifest(m); (err == nil) != (tc.want != "") || f.ForkSourceID != tc.want {
			t.Errorf("saved root %q at %q: forked %q, err=%v", tc.id, tc.path, f.ForkSourceID, err)
		}
	}
	if err := store.WriteFile(m.ID, "binding.json", []byte("{")); err != nil {
		t.Fatal(err)
	}
	if f, err := ForkManifest(m); err == nil {
		t.Errorf("unreadable binding: forked %q", f.ForkSourceID)
	}
}

func TestForkManifestBeforeFirstCodexBinding(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "unbound-fork")
	m.ForkSourceID = "parent"
	_, holdNew := codexRollout(t, home, "new")
	holdNew()
	if _, err := ForkManifest(m); err == nil {
		t.Error("unrelated root accepted before the original fork bound")
	}
	old, holdOld := codexRollout(t, home, "old")
	writeLines(t, old, native("session_meta", object{"id": "old", "forked_from_id": "parent"}, 0))
	holdOld()
	if _, err := ForkManifest(m); err == nil || BindExplicit(m).SessionID != "" {
		t.Error("parent match resolved two open roots")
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
