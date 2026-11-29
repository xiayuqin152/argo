package skills

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func targetLink(t *testing.T, real, alias string) {
	t.Helper()
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(alias), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
}

func TestSkillsLinkedRootInstallUpdateRollback(t *testing.T) {
	for _, kind := range []string{"home-ancestor", "root-link", "workspace-ancestor"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			realBase, err := filepath.EvalSymlinks(base)
			if err != nil {
				t.Fatal(err)
			}
			var requested, real, alias string
			switch kind {
			case "home-ancestor":
				alias = filepath.Join(base, "home/u")
				targetLink(t, filepath.Join(base, "data/u"), alias)
				requested = filepath.Join(alias, ".claude/skills")
				real = filepath.Join(realBase, "data/u/.claude/skills")
			case "root-link":
				alias = filepath.Join(base, "home/u/.codex/skills")
				targetLink(t, filepath.Join(base, "dotfiles/skills"), alias)
				requested = alias
				real = filepath.Join(realBase, "dotfiles/skills")
			case "workspace-ancestor":
				alias = filepath.Join(base, "workspace")
				targetLink(t, filepath.Join(base, "data/workspace"), alias)
				requested = filepath.Join(alias, ".agents/skills")
				real = filepath.Join(realBase, "data/workspace/.agents/skills")
			}
			target := Target{Scope: "global", CLI: "claude", Root: requested}
			s := Store{Dir: filepath.Join(base, "state")}
			source := filepath.Join(base, "source")
			fixture(t, source, "v1")
			prepare := func(rollback bool) Review {
				t.Helper()
				r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, rollback)
				if err != nil {
					t.Fatal(err)
				}
				if r.Target.Root != real || r.Target.RequestedRoot != requested {
					t.Fatalf("unbound root: %+v; expected %s / %s", r.Target, real, requested)
				}
				return r
			}
			apply := func(r Review, version string) {
				t.Helper()
				record, err := s.Apply(r.ID)
				if err != nil {
					t.Fatal(err)
				}
				if record.Target.Root != real {
					t.Fatal("record lost real root", record.Target)
				}
				b, err := os.ReadFile(filepath.Join(real, "demo/SKILL.md"))
				if err != nil || !strings.Contains(string(b), version) {
					t.Fatal("wrong installed bytes", string(b), err)
				}
			}
			first := prepare(false)
			if _, err := os.Stat(filepath.Join(real, "demo")); !os.IsNotExist(err) {
				t.Fatal("preview wrote target", err)
			}
			apply(first, "v1")
			fixture(t, source, "v2")
			apply(prepare(false), "v2")
			// Re-read the persisted preview, as a daemon restart would.
			rb := prepare(true)
			s = Store{Dir: s.Dir}
			apply(rb, "v1")
			h, err := s.History(target, "demo")
			if err != nil || len(h) != 3 {
				t.Fatal("history lookup through selected path", h, err)
			}
			st, err := os.Lstat(alias)
			if err != nil || st.Mode()&os.ModeSymlink == 0 {
				t.Fatal("replaced user's root link", err)
			}
		})
	}
}

func TestSkillsRefuseRootRedirectBetweenPrepareAndApply(t *testing.T) {
	for _, kind := range []string{"missing-root-ancestor", "root-link", "previously-real-root"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			source := filepath.Join(base, "source")
			fixture(t, source, "new")
			s := Store{Dir: filepath.Join(base, "state")}
			old, newRoot := filepath.Join(base, "old"), filepath.Join(base, "new")
			alias := filepath.Join(base, "selected")
			targetLink(t, old, alias)
			requested := alias
			if kind == "missing-root-ancestor" {
				requested = filepath.Join(alias, ".claude/skills")
			} else {
				fixture(t, filepath.Join(old, "demo"), "same")
				fixture(t, filepath.Join(newRoot, "demo"), "same")
			}
			if kind == "previously-real-root" {
				requested = old
			}
			r, err := s.Prepare(context.Background(), Target{Root: requested}, "demo", Source{Kind: "local", Path: source}, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "previously-real-root" {
				if err = os.Rename(old, filepath.Join(base, "parked")); err != nil {
					t.Fatal(err)
				}
				targetLink(t, newRoot, old)
			} else {
				if err = os.Remove(alias); err != nil {
					t.Fatal(err)
				}
				targetLink(t, newRoot, alias)
			}
			if _, err = s.Apply(r.ID); err == nil || !strings.Contains(err.Error(), "真实路径已变更") || !strings.Contains(err.Error(), "重新预览") {
				t.Fatal("root redirect accepted or checked too late", err)
			}
			if _, err = os.Stat(filepath.Join(s.Dir, "versions", r.ID)); !os.IsNotExist(err) {
				t.Fatal("redirect performed install work", err)
			}
			if kind == "missing-root-ancestor" {
				if _, err = os.Stat(filepath.Join(newRoot, ".claude")); !os.IsNotExist(err) {
					t.Fatal("wrote redirected root", err)
				}
			} else {
				b, err := os.ReadFile(filepath.Join(newRoot, "demo/SKILL.md"))
				if err != nil || !strings.Contains(string(b), "same") {
					t.Fatal("modified redirected target", err)
				}
			}
		})
	}
}

func TestSkillsResolveTargetRejectsUnresolvableRoots(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"relative/skills", file, filepath.Join(file, "skills"), dangling, filepath.Join(dangling, "skills")} {
		if _, err := ResolveTarget(Target{Root: root}); err == nil {
			t.Fatal("invalid root accepted", root)
		}
	}
}

func TestSkillsRefuseChildLinkCreatedAfterPrepare(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "new")
	outside := filepath.Join(base, "outside")
	fixture(t, outside, "sentinel")
	target := Target{Root: filepath.Join(base, "target")}
	s := Store{Dir: filepath.Join(base, "state")}
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	targetLink(t, outside, filepath.Join(target.Root, "demo"))
	if _, err = s.Apply(r.ID); err == nil || !strings.Contains(err.Error(), "链接") {
		t.Fatal("followed child link", err)
	}
	b, err := os.ReadFile(filepath.Join(outside, "SKILL.md"))
	if err != nil || !strings.Contains(string(b), "sentinel") {
		t.Fatal("overwrote linked directory", err)
	}
}

func TestSkillsRequireSelectedRootInPersistedReview(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	fixture(t, source, "new")
	s := Store{Dir: filepath.Join(base, "state")}
	target := Target{Root: filepath.Join(base, "selected")}
	r, err := s.Prepare(context.Background(), target, "demo", Source{Kind: "local", Path: source}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// Reviews persisted by the preceding version lack this binding. They must
	// request a fresh preview rather than apply under a newly redirected root.
	r.Target.RequestedRoot = ""
	doc := newReviewDoc(r)
	doc.Target.RequestedRoot = ""
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.Dir, "reviews", r.ID, "review.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(r.ID); err == nil || !strings.Contains(err.Error(), "缺少目标选择路径") || !strings.Contains(err.Error(), "重新预览") {
		t.Fatal("unbound review accepted", err)
	}
	if _, err = os.Stat(target.Root); !os.IsNotExist(err) {
		t.Fatal("unbound review wrote target", err)
	}
}
