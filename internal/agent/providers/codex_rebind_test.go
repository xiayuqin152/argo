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

func TestCodexDeclaredHomeSurvivesFirstBindingAndExit(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "declared-home")
	m.NativeHome, m.Profile.NativeHome = "", home
	other := t.TempDir()
	t.Setenv("CODEX_HOME", other)
	path, hold := codexRollout(t, home, "same")
	copyPath, holdCopy := codexRollout(t, other, "same")
	hold()
	holdCopy()
	if got := RunSessionHome(m); got != home {
		t.Fatalf("home before binding = %q, want %q", got, home)
	}
	if got := RunSessionHomeFor(m, Binding{Transcript: filepath.Join(other, "export.jsonl")}); got != home {
		t.Fatalf("home with unrecognised transcript layout = %q, want %q", got, home)
	}
	if got := LiveCodexThread(m); got != "same" || !sameFile(BindExplicit(m).Transcript, path) {
		t.Fatalf("first binding = %+v", BindExplicit(m))
	}
	// A stale observer had saved the copy. A live confirmation must
	// correct the path even though the ID did not change.
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "same", Transcript: copyPath}); err != nil {
		t.Fatal(err)
	}
	if _, err := ForkManifest(m); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &now}); err != nil {
		t.Fatal(err)
	}
	if f, err := ForkManifest(m); err != nil || f.NativeHome != home || f.ForkSourceID != "same" {
		t.Fatalf("fork after exit = %q in %q, err=%v", f.ForkSourceID, f.NativeHome, err)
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
	otherHome := t.TempDir()
	other, _ := codexRollout(t, otherHome, "saved")
	manual := model.Manifest{Profile: m.Profile, Transcript: saved}
	if f, err := ForkManifest(manual); err != nil || f.ForkSourceID != "saved" || f.NativeHome != home {
		t.Errorf("manual source: forked %q in %q, err=%v", f.ForkSourceID, f.NativeHome, err)
	}
	t.Setenv("CODEX_HOME", home)
	archived := filepath.Join(t.TempDir(), "archived_sessions", "rollout-saved.jsonl")
	exported := filepath.Join(t.TempDir(), "rollout-saved.jsonl")
	backup := saved + ".bak"
	for _, path := range []string{archived, exported, backup} {
		writeLines(t, path, codexMeta("saved", "", ""))
	}
	manual.Transcript = archived
	if f, err := ForkManifest(manual); err != nil || f.NativeHome != filepath.Dir(filepath.Dir(archived)) {
		t.Errorf("archived source: home=%q, err=%v", f.NativeHome, err)
	}
	// A saved rollout may be the only evidence of both the home and ID.
	if err := store.Write(m.ID, "binding.json", Binding{Transcript: other}); err != nil {
		t.Fatal(err)
	}
	pathOnly := model.Manifest{ID: m.ID, Profile: m.Profile}
	if f, err := ForkManifest(pathOnly); err != nil || f.ForkSourceID != "saved" || f.NativeHome != otherHome {
		t.Errorf("path-only binding: home=%q, err=%v", f.NativeHome, err)
	}
	if got := LiveCodexThread(pathOnly); got != "saved" {
		t.Errorf("path-only delivery target = %q", got)
	}
	if got := LiveCodexThread(m); got != "" {
		t.Errorf("path-only binding from a different home routed to %q", got)
	}
	child, _ := codexRollout(t, home, "child")
	writeLines(t, child, codexMeta("child", "saved", "/root/member"))
	link := filepath.Join(home, "sessions", "rollout-link.jsonl")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	corrupt, _ := codexRollout(t, home, "corrupt")
	if err := os.WriteFile(corrupt, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	option, _ := codexRollout(t, home, "--last")
	for _, tc := range []struct{ id, path, want string }{
		{"saved", saved, "saved"},
		{"saved", other, ""},
		{"saved", archived, ""},
		{"saved", exported, ""},
		{"saved", backup, ""},
		{"saved", link, ""},
		{"corrupt", corrupt, ""},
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

func TestCodexSpawnWithoutParentIsNotARoot(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "spawn-no-parent")
	path, hold := codexRollout(t, home, "member")
	writeLines(t, path, native("session_meta", object{
		"id": "member", "cwd": home,
		"source": object{"subagent": object{"thread_spawn": object{"agent_path": "/root/member"}}},
	}, 0))
	hold()
	if got := LiveCodexThread(m); got != "" || BindExplicit(m) != (Binding{}) {
		t.Errorf("subagent became the live root: %q", got)
	}
	if _, err := ForkManifest(model.Manifest{Profile: m.Profile, Transcript: path}); err == nil {
		t.Error("subagent was accepted as a saved fork source")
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
	if _, err := discoverCodexProcess(m); err == nil || BindExplicit(m).SessionID != "" {
		t.Error("observer recorded a source that the fork rejected as ambiguous")
	}
}

func TestCodexForkParentAppliesOnlyToFirstRoot(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "fork-lineage")
	m.ForkSourceID = "parent"
	t.Run("first", func(t *testing.T) {
		path, hold := codexRollout(t, home, "fork")
		writeLines(t, path, native("session_meta", object{"id": "fork", "forked_from_id": "parent"}, 0))
		hold()
		if got := LiveCodexThread(m); got != "fork" {
			t.Fatalf("first fork binding = %q", got)
		}
	})
	_, hold := codexRollout(t, home, "after-new")
	hold()
	if f, err := ForkManifest(m); err != nil || f.ForkSourceID != "after-new" {
		t.Fatalf("fork after /new = %q, err=%v", f.ForkSourceID, err)
	}
}

func TestCodexPreviousLaunchCannotRebind(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "previous-launch")
	_, hold := codexRollout(t, home, "previous")
	hold()
	m.LaunchID = "restarted"
	// The previous wrapper still owns its session until it exits.
	if roots, _, err := codexRootsOfProcess(m, false); err != nil || roots["previous"].SessionID != "previous" {
		t.Fatalf("previous wrapper lost ownership: %v, %v", roots, err)
	}
	if b, err := discoverCodexProcess(m); err != nil || b != (Binding{}) || LiveCodexThread(m) != "" {
		t.Fatalf("previous wrapper supplied the initial binding: %+v, %v", b, err)
	}
	path, _ := codexRollout(t, home, "current")
	bound := Binding{SessionID: "current", Transcript: path}
	if err := store.Write(m.ID, "binding.json", bound); err != nil {
		t.Fatal(err)
	}
	if got := LiveCodexThread(m); got == "previous" || BindExplicit(m) != bound {
		t.Fatalf("previous wrapper replaced a current binding: %q, %+v", got, BindExplicit(m))
	}
	if _, err := ForkManifest(m); err == nil {
		t.Fatal("fork accepted a wrapper from the previous launch")
	}
}

func TestCodexDuplicateRootFilesDoNotIdentifyAThread(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "duplicate-roots")
	_, hold := codexRollout(t, home, "new")
	copyPath, holdCopy := codexRollout(t, home, "copy")
	writeLines(t, copyPath, codexMeta("new", "", ""))
	hold()
	holdCopy()
	if _, err := discoverCodexProcess(m); err == nil || BindExplicit(m) != (Binding{}) {
		t.Fatal("two different files with the same ID were treated as one root")
	}
	old, _ := codexRollout(t, home, "old")
	bound := Binding{SessionID: "old", Transcript: old}
	if err := store.Write(m.ID, "binding.json", bound); err != nil {
		t.Fatal(err)
	}
	if got := LiveCodexThread(m); got != "" {
		t.Errorf("ambiguous roots routed delivery to %q", got)
	}
	if _, err := ForkManifest(m); err == nil || BindExplicit(m) != bound {
		t.Fatal("duplicate roots changed the binding or allowed a fork")
	}
}

func TestCodexRebindStaysInBoundHome(t *testing.T) {
	if isolate(t) {
		return
	}
	m, launch := codexRebindRun(t, "rebind-home")
	bound := t.TempDir()
	old, _ := codexRollout(t, bound, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: old}); err != nil {
		t.Fatal(err)
	}
	copyPath, holdCopy := codexRollout(t, launch, "old")
	holdCopy()
	next, hold := codexRollout(t, bound, "new")
	hold()
	if got := LiveCodexBinding(m); got.SessionID != "old" || !sameFile(got.Transcript, copyPath) {
		t.Fatalf("an unrelated binding overrode the launch home: %+v", got)
	}
	// A legacy run may have recorded its home only in binding.json.
	m.NativeHome = ""
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: old}); err != nil {
		t.Fatal(err)
	}
	if thread := LiveCodexThread(m); thread != "new" {
		t.Fatalf("rollout from another home masked /new in bound home: %q", thread)
	}
	next, err := filepath.EvalSymlinks(next)
	if err != nil {
		t.Fatal(err)
	}
	if got := BindExplicit(m); got.SessionID != "new" || got.Transcript != next {
		t.Fatalf("wrong new binding: %+v, want %s", got, next)
	}
}

func TestCodexSnapshotReadsBoundHome(t *testing.T) {
	if isolate(t) {
		return
	}
	m, launch := codexRebindRun(t, "snapshot-home")
	bound := t.TempDir()
	root := filepath.Join(bound, "sessions", "2026", "01", "01", "rollout-root.jsonl")
	writeLines(t, root, codexMeta("root", "", ""), activity("spawn", "started", "child", "/root/worker", 1))
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "root", Transcript: root}); err != nil {
		t.Fatal(err)
	}
	child := func(home string) string {
		return filepath.Join(home, "sessions", "2026", "01", "02", "rollout-child.jsonl")
	}
	for home, title := range map[string]string{launch: "launch", bound: "bound"} {
		writeLines(t, filepath.Join(home, "session_index.jsonl"), object{"id": "root", "thread_name": title})
		writeLines(t, child(home), codexMeta("child", "root", "/root/worker"))
	}
	snap := Load(m)
	if snap.Title != "bound" {
		t.Errorf("Codex title from another home: %q", snap.Title)
	}
	if len(snap.Agents) != 2 {
		t.Fatalf("agent count = %d, want 2", len(snap.Agents))
	}
	if got := snap.Agents[1].Source; got != child(bound) {
		t.Errorf("Codex child from another home: %q, want %q", got, child(bound))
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
	// An ID from another home cannot address a copy in the launch home.
	m.NativeHome = t.TempDir()
	other, _ := codexRollout(t, t.TempDir(), "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: other}); err != nil {
		t.Fatal(err)
	}
	if got := LiveCodexThread(m); got != "" {
		t.Fatalf("foreign binding routed native delivery to %q", got)
	}
}

func TestCodexKeepsSavedBindingWhenWrapperProcessIsUnobservable(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "unobservable-wrapper")
	path, _ := codexRollout(t, home, "old")
	bound := Binding{SessionID: "old", Transcript: path}
	if err := store.Write(m.ID, "binding.json", bound); err != nil {
		t.Fatal(err)
	}
	// The recorded launch wrapper is gone (PID reused by this test process).
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: "not-this-process", Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := discoverCodexProcess(m); err == nil {
		t.Fatal("dead wrapper process was accepted for live discovery")
	}
	if got := LiveCodexBinding(m); got.SessionID != "old" || !sameFile(got.Transcript, path) {
		t.Fatalf("LiveCodexBinding dropped saved binding: %+v", got)
	}
	if got := ObserveCodexBinding(m, bound); got.SessionID != "old" || !sameFile(got.Transcript, path) {
		t.Fatalf("ObserveCodexBinding dropped saved binding: %+v", got)
	}
	// A binding from another home is still refused.
	otherHome := t.TempDir()
	other, _ := codexRollout(t, otherHome, "old")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: other}); err != nil {
		t.Fatal(err)
	}
	if got := LiveCodexThread(m); got != "" {
		t.Fatalf("foreign binding routed native delivery to %q", got)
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
