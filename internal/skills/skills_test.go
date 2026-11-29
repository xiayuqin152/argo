package skills

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, dir, version string) {
	t.Helper()
	for name, text := range map[string]string{"SKILL.md": "---\nname: demo\n---\n# " + version, "scripts/run.py": "print('" + version + "')", "hooks/hooks.json": `{"hooks":{"SessionStart":[{"command":"echo hook"}]}}`, "bin/helper": "\x7fELF\x00test"} {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSkillsInspectSafetyAndVersion(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "v1")
	p, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := map[string]File{}
	for _, f := range p.Files {
		if f.Runnable {
			run[f.Path] = f
		}
	}
	if len(run) != 3 || !run["bin/helper"].Binary || !run["scripts/run.py"].Runnable || !run["hooks/hooks.json"].Runnable {
		t.Fatalf("missing executable previews: %+v", run)
	}
	b, err := p.Content("scripts/run.py")
	if err != nil || string(b) != "print('v1')" {
		t.Fatal(string(b), err)
	}
	if _, err = p.Content("../secret"); err == nil {
		t.Fatal("file traversal allowed")
	}
	fixture(t, dir, "v2")
	next, err := Inspect(dir)
	if err != nil || next.Version == p.Version {
		t.Fatal("changed bytes retain version", err)
	}
	if err = os.Symlink("SKILL.md", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err = Inspect(dir); err == nil {
		t.Fatal("package links must be rejected")
	}
	if _, err = Inspect(t.TempDir()); err == nil {
		t.Fatal("missing SKILL.md accepted")
	}
}

func TestSkillsSnapshotBackupUpdateRollback(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "codex", Root: filepath.Join(base, "selected")}
	preview := func(rollback bool) Review {
		t.Helper()
		r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, rollback)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	apply := func(r Review) {
		t.Helper()
		if _, err := s.Apply(r.ID); err != nil {
			t.Fatal(err)
		}
	}
	r := preview(false)
	if _, err := os.Stat(target.Root); !os.IsNotExist(err) {
		t.Fatal("preview touched target", err)
	}
	fixture(t, source, "changed-after-review")
	apply(r)
	got, err := Inspect(filepath.Join(target.Root, "demo"))
	if err != nil || got.Version != r.Version {
		t.Fatal("installed unreviewed source bytes", err)
	}
	if _, err = s.Apply(r.ID); err == nil {
		t.Fatal("review reuse accepted")
	}
	fixture(t, source, "v2")
	second := preview(false)
	apply(second)
	backup, err := Inspect(filepath.Join(s.Dir, "versions", second.ID, "before"))
	if err != nil || backup.Version != r.Version {
		t.Fatal("old version was not backed up", err)
	}
	rb := preview(true)
	if rb.Action != "rollback" || rb.Version != r.Version {
		t.Fatal("wrong rollback", rb)
	}
	apply(rb)
	got, err = Inspect(filepath.Join(target.Root, "demo"))
	if err != nil || got.Version != r.Version {
		t.Fatal("rollback bytes", err)
	}
	h, err := s.History(target, "demo")
	if err != nil || len(h) != 3 {
		t.Fatal("history", h, err)
	}
	// Restart uses persisted reviews/history; rollback of a rollback restores v2.
	s = Store{Dir: s.Dir}
	redo := preview(true)
	if redo.Version != second.Version {
		t.Fatal("rollback history is not reversible")
	}
	apply(redo)
	if _, err = s.History(target, "../escape"); err == nil {
		t.Fatal("invalid name")
	}
}

func TestSkillsRefuseChangedTargetAndUnreviewedBytes(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Scope: "global", CLI: "claude", Root: filepath.Join(base, "target")}
	fixture(t, filepath.Join(target.Root, "demo"), "original")
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	fixture(t, filepath.Join(target.Root, "demo"), "user-edit")
	if _, err = s.Apply(r.ID); err == nil || !strings.Contains(err.Error(), "目标在预览后") {
		t.Fatal("overwrote user edit", err)
	}
	r, err = s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	fixture(t, filepath.Join(s.Dir, "reviews", r.ID, "package"), "tampered")
	if _, err = s.Apply(r.ID); err == nil || !strings.Contains(err.Error(), "预览内容已变更") {
		t.Fatal("unreviewed snapshot accepted", err)
	}
	if _, err = s.ReadReview("../history"); err == nil {
		t.Fatal("invalid preview identity")
	}
}

func TestSkillsRejectChildLinksAndInvalidNames(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	outside := filepath.Join(base, "outside")
	fixture(t, outside, "outside")
	target := Target{Root: filepath.Join(base, "safe")}
	if err := os.MkdirAll(target.Root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(target.Root, "demo")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false); err == nil {
		t.Fatal("child link accepted")
	}
	for _, name := range []string{"../outside", ".", "..", "/abs", "a/b", ""} {
		if _, err := s.Prepare(context.Background(), target, name, Source{Kind: "local", Path: source}, nil, false); err == nil {
			t.Fatal("invalid name accepted", name)
		}
	}
	p, err := Inspect(outside)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := p.Content("SKILL.md")
	if !strings.Contains(string(b), "outside") {
		t.Fatal("modified unselected linked directory")
	}
}

func TestSkillsRefuseCheckoutCreatedAfterReview(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "new")
	target := Target{Root: filepath.Join(base, "target")}
	fixture(t, filepath.Join(target.Root, "demo"), "original")
	s := Store{Dir: filepath.Join(base, "state")}
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(target.Root, "demo/.git")
	if err = os.Mkdir(gitDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(r.ID); err == nil || !strings.Contains(err.Error(), "Git checkout") {
		t.Fatal("overwrote new repository metadata", err)
	}
	if _, err = os.Stat(gitDir); err != nil {
		t.Fatal("repository metadata lost", err)
	}
}

func TestSkillsExpiredPreviewAndHistoryFailurePreserveTarget(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "v1")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Root: filepath.Join(base, "target")}
	fixture(t, filepath.Join(target.Root, "demo"), "original")
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// An unreadable history destination aborts before any target write.
	if err = os.MkdirAll(filepath.Join(s.Dir, "history.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(r.ID); err == nil {
		t.Fatal("history failure swallowed")
	}
	p, err := Inspect(filepath.Join(target.Root, "demo"))
	if err != nil || p.Version != r.Previous {
		t.Fatal("failed write changed target", err)
	}
	r.Expires = r.At.Add(-1)
	b, err := json.Marshal(newReviewDoc(r))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.Dir, "reviews", r.ID, "review.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReadReview(r.ID); err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatal("expired review accepted", err)
	}
}

func TestSkillsGitArchiveNoCheckoutHooksOrFilters(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(os.Getenv("HOME"), 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	fixture(t, filepath.Join(repo, "skills/demo"), "git-v1")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, b, err)
		}
		return string(b)
	}
	run("init", repo)
	run("-C", repo, "add", ".")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "fixture")
	marker := filepath.Join(base, "executed")
	if err := os.WriteFile(filepath.Join(repo, ".git/hooks/post-checkout"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	run("config", "--global", "filter.evil.smudge", "touch "+marker)
	if err := os.WriteFile(filepath.Join(repo, "skills/demo/.gitattributes"), []byte("* filter=evil\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("-C", repo, "add", ".")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "filter fixture")
	p, err := FromGit(context.Background(), repo, "skills/demo")
	if err != nil || len(p.Commit) != 40 {
		t.Fatal("git import", err, p.Commit)
	}
	dest := filepath.Join(base, "installed-git")
	if err = p.Write(dest); err != nil {
		t.Fatal(err)
	}
	readback, err := Inspect(dest)
	if err != nil || readback.Version != p.Version {
		t.Fatal("git permissions changed across preview and install", p.Version, readback.Version, err)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed repository code", err)
	}
	if _, err = FromGit(context.Background(), repo, "../escape"); err == nil {
		t.Fatal("git path traversal")
	}
	if _, err = FromGit(context.Background(), "ext::sh -c touch "+marker, ""); err == nil {
		t.Fatal("external protocol accepted")
	}
	commit := strings.TrimSpace(run("-C", repo, "rev-parse", "HEAD"))
	run("-C", repo, "update-index", "--add", "--cacheinfo", "160000,"+commit+",skills/demo/dependency")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "submodule fixture")
	if _, err = FromGit(context.Background(), repo, "skills/demo"); err == nil || !strings.Contains(err.Error(), "子模块") {
		t.Fatal("silently omitted submodule", err)
	}
}
