package skills

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

func TestSkillsApplyFailureRemovesOrphanVersionDirAndAllowsRetry(t *testing.T) {
	t.Run("loadHistory_failure", func(t *testing.T) {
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
		// A directory at history.json makes loadHistory fail after versionDir is created
		// (works reliably even when tests run as root).
		historyPath := filepath.Join(s.Dir, "history.json")
		if err = os.MkdirAll(historyPath, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Apply(r.ID); err == nil {
			t.Fatal("expected Apply to fail when history.json is a directory")
		} else if errors.Is(err, ErrConflict) {
			t.Fatalf("unexpected ErrConflict on first failure: %v", err)
		}
		versionDir := filepath.Join(s.Dir, "versions", r.ID)
		if _, err = os.Stat(versionDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan versionDir %s remained after failed Apply: err=%v", versionDir, err)
		}
		if p, err := Inspect(filepath.Join(target.Root, "demo")); err != nil || p.Version != r.Previous {
			t.Fatalf("target changed after failed Apply: version=%q want=%q err=%v", p.Version, r.Previous, err)
		}

		// Clearing the transient error must allow retrying the same review ID.
		if err = os.Remove(historyPath); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Apply(r.ID)
		if err != nil {
			t.Fatalf("retry Apply(%s) failed: %v", r.ID, err)
		}
		if rec.ID != r.ID {
			t.Fatalf("retry record ID = %q, want %q", rec.ID, r.ID)
		}
		if p, err := Inspect(filepath.Join(target.Root, "demo")); err != nil || p.Version != r.Version {
			t.Fatalf("target after retry: version=%q want=%q err=%v", p.Version, r.Version, err)
		}
		if _, err = os.Stat(filepath.Join(versionDir, "before")); err != nil {
			t.Fatalf("missing version backup before after retry: %v", err)
		}
		if _, err = os.Stat(filepath.Join(versionDir, "after")); err != nil {
			t.Fatalf("missing version backup after after retry: %v", err)
		}
		if h, err := s.History(target, "demo"); err != nil || len(h) != 1 || h[0].ID != r.ID {
			t.Fatalf("history after retry = %+v, err=%v", h, err)
		}
	})

	t.Run("unwritable_target_root", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0500 is bypassed by root")
		}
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
		t.Cleanup(func() { _ = os.Chmod(target.Root, 0700) })
		if err = os.Chmod(target.Root, 0500); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Apply(r.ID); err == nil {
			t.Fatal("expected Apply to fail on unwritable target root")
		} else if errors.Is(err, ErrConflict) {
			t.Fatalf("unexpected ErrConflict on unwritable target root: %v", err)
		}
		versionDir := filepath.Join(s.Dir, "versions", r.ID)
		if _, err = os.Stat(versionDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan versionDir %s remained after unwritable target failure: err=%v", versionDir, err)
		}

		if err = os.Chmod(target.Root, 0700); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Apply(r.ID)
		if err != nil {
			t.Fatalf("retry Apply(%s) after restoring permissions failed: %v", r.ID, err)
		}
		if rec.ID != r.ID {
			t.Fatalf("retry record ID = %q, want %q", rec.ID, r.ID)
		}
		if p, err := Inspect(filepath.Join(target.Root, "demo")); err != nil || p.Version != r.Version {
			t.Fatalf("target after retry: version=%q want=%q err=%v", p.Version, r.Version, err)
		}
		if _, err = os.Stat(versionDir); err != nil {
			t.Fatalf("expected versionDir after successful retry: %v", err)
		}
	})

	t.Run("saveHistory_failure_rollback", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0500 is bypassed by root")
		}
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
		// Pre-create writable versions/ while making state dir read-only so
		// versionDir creation and target swap succeed, then saveHistory fails
		// and rolls back dest cleanly.
		if err = os.MkdirAll(filepath.Join(s.Dir, "versions"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(s.Dir, 0700) })
		if err = os.Chmod(s.Dir, 0500); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Apply(r.ID); err == nil {
			t.Fatal("expected Apply to fail when saveHistory cannot write to state dir")
		} else if errors.Is(err, ErrConflict) {
			t.Fatalf("unexpected ErrConflict on saveHistory failure: %v", err)
		}
		versionDir := filepath.Join(s.Dir, "versions", r.ID)
		if _, err = os.Stat(versionDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphan versionDir %s remained after rolled-back saveHistory failure: err=%v", versionDir, err)
		}
		if p, err := Inspect(filepath.Join(target.Root, "demo")); err != nil || p.Version != r.Previous {
			t.Fatalf("target was not restored after saveHistory failure: version=%q want=%q err=%v", p.Version, r.Previous, err)
		}

		if err = os.Chmod(s.Dir, 0700); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Apply(r.ID)
		if err != nil {
			t.Fatalf("retry Apply(%s) after saveHistory rollback failed: %v", r.ID, err)
		}
		if rec.ID != r.ID {
			t.Fatalf("retry record ID = %q, want %q", rec.ID, r.ID)
		}
		if p, err := Inspect(filepath.Join(target.Root, "demo")); err != nil || p.Version != r.Version {
			t.Fatalf("target after retry: version=%q want=%q err=%v", p.Version, r.Version, err)
		}
		if h, err := s.History(target, "demo"); err != nil || len(h) != 1 || h[0].ID != r.ID {
			t.Fatalf("history after retry = %+v, err=%v", h, err)
		}
	})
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

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestSkillsBoundedBufferAndFromGitCapOutput(t *testing.T) {
	// 1. boundedBuffer must not promote (*bytes.Buffer).ReadFrom.
	var bb boundedBuffer
	if _, ok := any(&bb).(io.ReaderFrom); ok {
		t.Fatal("boundedBuffer must not implement io.ReaderFrom")
	}

	// 2. Exact cap fits; one extra byte overflows via io.Copy.
	if n, err := io.Copy(&bb, io.LimitReader(zeroReader{}, maxGitOutputBytes)); err != nil || n != maxGitOutputBytes {
		t.Fatalf("io.Copy exact cap = (%d, %v), want (%d, nil)", n, err, maxGitOutputBytes)
	}
	if bb.overflow || bb.Len() != maxGitOutputBytes {
		t.Fatalf("exact cap state: overflow=%v len=%d", bb.overflow, bb.Len())
	}
	if _, err := io.Copy(&bb, bytes.NewReader([]byte{0})); !errors.Is(err, errGitOutputLimit) {
		t.Fatalf("io.Copy past cap err = %v, want %v", err, errGitOutputLimit)
	}
	if !bb.overflow || bb.Len() != maxGitOutputBytes {
		t.Fatalf("overflow state: overflow=%v len=%d", bb.overflow, bb.Len())
	}

	// 3. os/exec pipe copy must enforce the cap via Write rather than ReadFrom.
	var cmdOut boundedBuffer
	cmd := exec.Command("dd", "if=/dev/zero", "bs=1048576", "count=37")
	cmd.Stdout = &cmdOut
	if err := cmd.Run(); err == nil {
		t.Fatalf("expected oversized exec.Cmd to fail, buffered %d bytes", cmdOut.Len())
	}
	if !cmdOut.overflow || cmdOut.Len() > maxGitOutputBytes {
		t.Fatalf("exec.Cmd bypassed cap: overflow=%v len=%d max=%d", cmdOut.overflow, cmdOut.Len(), maxGitOutputBytes)
	}

	// 4. End-to-end FromGit rejects an archive exceeding the 36 MiB git output cap
	// inside git() before tar unpacking buffers the oversized archive.
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(os.Getenv("HOME"), 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	fixture(t, repo, "oversized")
	run := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, b, err)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", repo)
	run("-C", repo, "add", ".")
	hashCmd := exec.Command("git", "-C", repo, "hash-object", "-w", "--stdin")
	hashCmd.Stdin = io.LimitReader(zeroReader{}, maxGitOutputBytes+(1<<20))
	blobHashOut, err := hashCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git hash-object: %s %v", blobHashOut, err)
	}
	blobHash := strings.TrimSpace(string(blobHashOut))
	run("-C", repo, "update-index", "--add", "--cacheinfo", "100644,"+blobHash+",big.bin")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "oversized fixture")

	if _, err := FromGit(context.Background(), repo, ""); !errors.Is(err, errGitOutputLimit) {
		t.Fatalf("FromGit oversized archive err = %v, want %v", err, errGitOutputLimit)
	}
}

func TestSkillsUnpackGitArchiveSkipsPAXGlobalHeader(t *testing.T) {
	commit := strings.Repeat("a", 40)
	skillBody := []byte("---\nname: root-demo\n---\n# root demo\n")

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": commit},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:     "docs/",
		Typeflag: tar.TypeDir,
		Mode:     0755,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:     "SKILL.md",
		Typeflag: tar.TypeReg,
		Mode:     0644,
		Size:     int64(len(skillBody)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(skillBody); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	p, err := unpackGitArchive("/tmp/demo-repo", commit, buf.Bytes())
	if err != nil {
		t.Fatalf("unpackGitArchive with PAX global header: %v", err)
	}
	if p.Commit != commit || len(p.Files) != 1 || p.Files[0].Path != "SKILL.md" {
		t.Fatalf("unexpected unpacked package: %+v", p)
	}
	if got, err := p.Content("SKILL.md"); err != nil || !bytes.Equal(got, skillBody) {
		t.Fatalf("SKILL.md content = %q err=%v, want %q", got, err, skillBody)
	}

	// Non-regular entries after a PAX global header must still be rejected.
	var badBuf bytes.Buffer
	badTW := tar.NewWriter(&badBuf)
	if err := badTW.WriteHeader(&tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": commit},
	}); err != nil {
		t.Fatal(err)
	}
	if err := badTW.WriteHeader(&tar.Header{
		Name:     "SKILL.md",
		Typeflag: tar.TypeSymlink,
		Linkname: "/etc/passwd",
		Mode:     0777,
	}); err != nil {
		t.Fatal(err)
	}
	if err := badTW.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := unpackGitArchive("/tmp/demo-repo", commit, badBuf.Bytes()); err == nil || !strings.Contains(err.Error(), "拒绝 git 链接") {
		t.Fatalf("symlink tar entry err = %v, want rejection", err)
	}
}

func TestSkillsFromGitRootRepository(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	if err := os.MkdirAll(os.Getenv("HOME"), 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "root-skill")
	fixture(t, repo, "root-v1")
	if err := os.Chmod(filepath.Join(repo, "scripts/run.py"), 0755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, b, err)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", repo)
	run("-C", repo, "add", ".")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "root skill")
	headCommit := run("-C", repo, "rev-parse", "HEAD")

	// Verify git archive on commit-ish HEAD actually emits pax_global_header
	// and unpackGitArchive handles it directly as defense in depth.
	rawHeadArchive, err := git(context.Background(), "-C", repo, "archive", "--format=tar", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(rawHeadArchive))
	firstHdr, err := tr.Next()
	if err != nil || firstHdr.Typeflag != tar.TypeXGlobalHeader {
		t.Fatalf("expected git archive HEAD first entry TypeXGlobalHeader, got %+v err=%v", firstHdr, err)
	}
	fromHeadTar, err := unpackGitArchive(repo, headCommit, rawHeadArchive)
	if err != nil {
		t.Fatalf("unpackGitArchive on git archive HEAD: %v", err)
	}

	p, err := FromGit(context.Background(), repo, "")
	if err != nil {
		t.Fatalf("FromGit root repo (empty subdir): %v", err)
	}
	if p.Commit != headCommit {
		t.Fatalf("Commit = %q, want %q", p.Commit, headCommit)
	}
	if p.Version != fromHeadTar.Version {
		t.Fatalf("Version mismatch between HEAD^{tree} (%q) and HEAD archive (%q)", p.Version, fromHeadTar.Version)
	}
	dest := filepath.Join(base, "installed-root")
	if err := p.Write(dest); err != nil {
		t.Fatal(err)
	}
	readback, err := Inspect(dest)
	if err != nil || readback.Version != p.Version {
		t.Fatalf("root skill roundtrip: version=%q want=%q err=%v", readback.Version, p.Version, err)
	}

	// subdir "." normalizes to repository root cleanly.
	pDot, err := FromGit(context.Background(), repo, ".")
	if err != nil {
		t.Fatalf("FromGit root repo (subdir \".\"): %v", err)
	}
	if pDot.Version != p.Version || pDot.Commit != p.Commit {
		t.Fatalf("FromGit \".\" = (%q, %q), want (%q, %q)", pDot.Version, pDot.Commit, p.Version, p.Commit)
	}

	// Root-level symlink must still be rejected.
	if err := os.Symlink("SKILL.md", filepath.Join(repo, "alias.md")); err != nil {
		t.Fatal(err)
	}
	run("-C", repo, "add", "alias.md")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "add symlink")
	if _, err := FromGit(context.Background(), repo, ""); err == nil || !strings.Contains(err.Error(), "拒绝 git 链接") {
		t.Fatalf("root repo symlink err = %v, want rejection", err)
	}
	run("-C", repo, "rm", "alias.md")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "remove symlink")

	// Root-level submodule must still be rejected.
	subCommit := run("-C", repo, "rev-parse", "HEAD")
	run("-C", repo, "update-index", "--add", "--cacheinfo", "160000,"+subCommit+",dependency")
	run("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "add root submodule")
	if _, err := FromGit(context.Background(), repo, ""); err == nil || !strings.Contains(err.Error(), "子模块") {
		t.Fatalf("root repo submodule err = %v, want submodule rejection", err)
	}
}
