package providers

import (
	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Directory names Claude Code 2.1.289 itself reports: `claude purge --dry-run
// <path>` found a directory of exactly this name for each path (a private
// CLAUDE_CONFIG_DIR, no model call). Covers non-ASCII letters, an emoji (two
// UTF-16 units) and the 200-character cut with its hash suffix.
var claudeProjectVectors = [][2]string{
	{"/tmp/argo-audit-agents/purge/seg00_用户é/seg01_用户é/seg02_用户é/seg03_用户é/seg04_用户é/seg05_用户é/seg06_用户é/seg07_用户é/seg08_用户é/seg09_用户é/seg10_用户é/seg11_用户é/seg12_用户é/seg13_用户é/seg14_用户é/seg15_用户é/seg16_用户é/seg17_用户é/seg18_用户é/seg19_用户é/seg20_用户é/seg21_用户é/seg22_用户é/seg23_用户é/seg24_用户é/seg25_用户é/seg26_用户é/seg27_用户é/seg28_用户é/seg29_用户é", "-tmp-argo-audit-agents-purge-seg00-----seg01-----seg02-----seg03-----seg04-----seg05-----seg06-----seg07-----seg08-----seg09-----seg10-----seg11-----seg12-----seg13-----seg14-----seg15-----seg16-----s-pt3jjk"},
	{"/tmp/argo-audit-agents/purge/ascii000/ascii001/ascii002/ascii003/ascii004/ascii005/ascii006/ascii007/ascii008/ascii009/ascii010/ascii011/ascii012/ascii013/ascii014/ascii015/ascii016/ascii017/ascii018/ascii019/ascii020/ascii021/ascii022/ascii023/ascii024/ascii025/ascii026/ascii027/ascii028/ascii029/ascii030/ascii031/ascii032/ascii033/ascii034/ascii035/ascii036/ascii037/ascii038/ascii039", "-tmp-argo-audit-agents-purge-ascii000-ascii001-ascii002-ascii003-ascii004-ascii005-ascii006-ascii007-ascii008-ascii009-ascii010-ascii011-ascii012-ascii013-ascii014-ascii015-ascii016-ascii017-ascii018--ylu4o3"},
	{"/tmp/argo-audit-agents/purge/emoji😀00/emoji😀01/emoji😀02/emoji😀03/emoji😀04/emoji😀05/emoji😀06/emoji😀07/emoji😀08/emoji😀09/emoji😀10/emoji😀11/emoji😀12/emoji😀13/emoji😀14/emoji😀15/emoji😀16/emoji😀17/emoji😀18/emoji😀19/emoji😀20/emoji😀21/emoji😀22/emoji😀23/emoji😀24/emoji😀25/emoji😀26/emoji😀27/emoji😀28/emoji😀29", "-tmp-argo-audit-agents-purge-emoji--00-emoji--01-emoji--02-emoji--03-emoji--04-emoji--05-emoji--06-emoji--07-emoji--08-emoji--09-emoji--10-emoji--11-emoji--12-emoji--13-emoji--14-emoji--15-emoji--16-e-vcu7b2"},
	{"/tmp/argo-audit-agents/purge/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/用户", "-tmp-argo-audit-agents-purge-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-rzzr4o"},
	{"/tmp/argo-audit-agents/purge/xxxxxxxxxxxxxxxxxxxx0/xxxxxxxxxxxxxxxxxxxx1/xxxxxxxxxxxxxxxxxxxx2/xxxxxxxxxxxxxxxxxxxx3/xxxxxxxxxxxxxxxxxxxx4/xxxxxxxxxxxxxxxxxxxx5/xxxxxxxxxxxxxxxxxxxx6/xxxxxxxxxxxxxxxxxxxx7/xxxxxxxxxxxxxxxxxxxx8/xxxxxxxxxxxxxxxxxxxx9/xxxxxxxxxxxxxxxxxxxx10/xxxxxxxxxxxxxxxxxxxx11", "-tmp-argo-audit-agents-purge-xxxxxxxxxxxxxxxxxxxx0-xxxxxxxxxxxxxxxxxxxx1-xxxxxxxxxxxxxxxxxxxx2-xxxxxxxxxxxxxxxxxxxx3-xxxxxxxxxxxxxxxxxxxx4-xxxxxxxxxxxxxxxxxxxx5-xxxxxxxxxxxxxxxxxxxx6-xxxxxxxxxxxxxxxxx-g8qt4v"},
}

// Audit #9.
func TestClaudeProjectPathMatchesClaudeCode(t *testing.T) {
	t.Parallel()
	for _, v := range claudeProjectVectors {
		if got := ClaudeProjectPath(v[0]); got != v[1] {
			t.Errorf("ClaudeProjectPath(%q)\n got %q\nwant %q", v[0], got, v[1])
		}
	}
	for path, want := range map[string]string{
		"/data/用户/项目é": "-data-------",
		"/a/b-c_d.e":   "-a-b-c-d-e",
		"/x😀y":         "-x--y",
	} {
		if got := ClaudeProjectPath(path); got != want {
			t.Errorf("ClaudeProjectPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// A session whose id is known is found wherever Claude Code put it.
func TestClaudeTranscriptPathFindsAKnownSession(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"
	cwd := "/data/用户/项目"
	// stored under a directory name the guess would not produce
	stored := filepath.Join(home, "projects", "some-other-spelling", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(stored), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ClaudeTranscriptPath(home, cwd, id); got != stored {
		t.Fatalf("found %q, want %q", got, stored)
	}
	// not written yet: where Claude Code will create it
	if got, want := ClaudeTranscriptPath(home, cwd, "22222222-0000-0000-0000-000000000000"), filepath.Join(home, "projects", ClaudeProjectPath(cwd), "22222222-0000-0000-0000-000000000000.jsonl"); got != want {
		t.Fatalf("unwritten = %q, want %q", got, want)
	}
}

// A run in a directory with a non-ASCII name reads its transcript and can be
// forked even before any hook reported the transcript path.
func TestClaudeRunInANonASCIIDirectoryIsObserved(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	id := "11111111-2222-3333-4444-555555555555"
	cwd := "/data/用户/项目"
	transcript := filepath.Join(home, "projects", ClaudeProjectPath(cwd), id+".jsonl")
	writeLines(t, transcript, claudePrompt("2026-11-01T10:00:00Z", "hello"), claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "hi"}))
	m := model.Manifest{Version: 1, ID: "nonascii", CWD: cwd, NativeHome: home, Profile: model.Profile{Engine: "claude"}, RootSessionID: id}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if s := Load(m); s.Source != transcript || !s.Observed {
		t.Fatalf("Load source=%q observed=%v", s.Source, s.Observed)
	}
	if f, err := ForkManifest(m); err != nil || f.ForkSourceID != id {
		t.Fatalf("fork: %+v %v", f, err)
	}
}

func TestClaudeResumedInWorktreeResolvesOriginalProjectTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	id := "c668592e-6f57-4c3b-8b8d-71daadd499f3"
	origCWD := "/home/user/workspace"
	worktreeCWD := "/home/user/workspace/repos/app/worktrees/wt-1"
	realTranscript := filepath.Join(home, "projects", ClaudeProjectPath(origCWD), id+".jsonl")
	bogusHookTranscript := filepath.Join(home, "projects", ClaudeProjectPath(worktreeCWD), id+".jsonl")
	writeLines(t, realTranscript, claudePrompt("2026-11-01T10:00:00Z", "resume in worktree"), claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "ok"}))

	m := model.Manifest{
		Version:       2,
		ID:            "resumed-wt",
		CWD:           worktreeCWD,
		NativeHome:    home,
		Profile:       model.Profile{Engine: "claude"},
		RootSessionID: id,
		Transcript:    realTranscript,
		Resume:        true,
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// Simulate an existing binding.json written by a hook using the worktree CWD spelling.
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: id, Transcript: bogusHookTranscript}); err != nil {
		t.Fatal(err)
	}
	if got := ClaudeRunTranscript(m); got != realTranscript {
		t.Fatalf("ClaudeRunTranscript = %q, want %q", got, realTranscript)
	}
	if s := Load(m); s.Source != realTranscript || !s.Observed {
		t.Fatalf("Load source=%q observed=%v, want %q", s.Source, s.Observed, realTranscript)
	}
	if fork, err := ForkManifest(m); err != nil || fork.ForkSourceID != id || !SameSessionDir(fork.NativeHome, home) {
		t.Fatalf("worktree fork lost the resumed transcript: source=%q home=%q err=%v", fork.ForkSourceID, fork.NativeHome, err)
	}
}

func TestClaudeWorktreeFallbackStaysInBoundHome(t *testing.T) {
	t.Parallel()
	a, b := t.TempDir(), t.TempDir()
	id := "c668592e-6f57-4c3b-8b8d-71daadd499f3"
	path := func(home, project string) string {
		return filepath.Join(home, "projects", project, id+".jsonl")
	}
	m := model.Manifest{CWD: "/worktree", Profile: model.Profile{Engine: "claude"}, RootSessionID: id, NativeHome: a, Transcript: path(a, "orig")}
	writeLines(t, m.Transcript, claudePrompt("2026-11-01T10:00:00Z", "other copy"))
	hook := Binding{SessionID: id, Transcript: path(b, ClaudeProjectPath(m.CWD))}
	if got := claudeTranscript(m, hook); got != hook.Transcript {
		t.Errorf("unwritten hook in B read another home: %q", got)
	}
	real := path(b, "orig")
	writeLines(t, real, claudePrompt("2026-11-01T10:00:00Z", "right copy"))
	if got := claudeTranscript(m, hook); got != real {
		t.Errorf("worktree lookup left bound home: %q, want %q", got, real)
	}
}

func TestClaudeTranscriptPathResolvesSymlinkedCWDDirectly(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "claude-home")
	realDir := filepath.Join(base, "volume", "home", "user", "workspace")
	if err := os.MkdirAll(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	linkHome := filepath.Join(base, "home-user")
	if err := os.Symlink(filepath.Join(base, "volume", "home", "user"), linkHome); err != nil {
		t.Fatal(err)
	}
	symlinkCWD := filepath.Join(linkHome, "workspace")
	id := "33333333-4444-5555-6666-777777777777"
	realTranscript := filepath.Join(home, "projects", ClaudeProjectPath(realDir), id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(realTranscript), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realTranscript, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ClaudeTranscriptPath(home, symlinkCWD, id); got != realTranscript {
		t.Fatalf("ClaudeTranscriptPath(symlinkCWD) = %q, want %q", got, realTranscript)
	}
}

func TestClaudeProjectDirHasFileSeesNewTranscriptImmediately(t *testing.T) {
	home := t.TempDir()
	subDir := filepath.Join(home, "projects", "cached-other-spelling")
	if err := os.MkdirAll(subDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		claudeTranscriptCache.mu.Lock()
		delete(claudeTranscriptCache.projDirs, subDir)
		delete(claudeTranscriptCache.projList, filepath.Join(home, "projects"))
		claudeTranscriptCache.mu.Unlock()
	})

	existingFile := "existing-session.jsonl"
	if err := os.WriteFile(filepath.Join(subDir, existingFile), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-30 * time.Second)
	if err := os.Chtimes(subDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	newID := "44444444-5555-6666-7777-888888888888"
	newFile := newID + ".jsonl"
	if claudeProjectDirHasFile(subDir, newFile, now) {
		t.Fatal("expected negative lookup before new transcript exists")
	}
	if !claudeProjectDirHasFile(subDir, existingFile, now) {
		t.Fatal("expected cached positive lookup for existing transcript")
	}
	claudeTranscriptCache.mu.Lock()
	_, cached := claudeTranscriptCache.projDirs[subDir]
	claudeTranscriptCache.mu.Unlock()
	if !cached {
		t.Fatal("expected >5s-old project subdir to populate projDirs cache")
	}

	// Create a new transcript right after the negative lookup (well under 2s),
	// updating subDir's mtime to now.
	newPath := filepath.Join(subDir, newFile)
	if err := os.WriteFile(newPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	afterCreate := time.Now()
	if !claudeProjectDirHasFile(subDir, newFile, afterCreate) {
		t.Fatal("expected immediate positive discovery after new transcript creation in cached subdir")
	}
	if got := ClaudeTranscriptPath(home, "/workspace/other-cwd", newID); got != newPath {
		t.Fatalf("ClaudeTranscriptPath after immediate creation = %q, want %q", got, newPath)
	}

	// Also verify modNano invalidation when subDir is modified and its mtime is >5s old.
	laterFile := "55555555-6666-7777-8888-999999999999.jsonl"
	if err := os.WriteFile(filepath.Join(subDir, laterFile), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	differentOldTime := time.Now().Add(-15 * time.Second)
	if err := os.Chtimes(subDir, differentOldTime, differentOldTime); err != nil {
		t.Fatal(err)
	}
	if !claudeProjectDirHasFile(subDir, laterFile, time.Now()) {
		t.Fatal("expected modNano change on >5s-old subdir to refresh projDirs cache")
	}

	// Removing subDir must evict its stale cache entry and return false.
	if err := os.RemoveAll(subDir); err != nil {
		t.Fatal(err)
	}
	if claudeProjectDirHasFile(subDir, existingFile, time.Now()) {
		t.Fatal("expected false after removing project subdir")
	}
	claudeTranscriptCache.mu.Lock()
	_, stillCached := claudeTranscriptCache.projDirs[subDir]
	claudeTranscriptCache.mu.Unlock()
	if stillCached {
		t.Fatal("expected removed project subdir to be evicted from projDirs cache")
	}
}
