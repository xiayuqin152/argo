package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/statefile"
)

func TestStoreCacheHitsAndWriteInvalidation(t *testing.T) {
	dir := t.TempDir()
	rootDir := t.TempDir()
	wtDir := t.TempDir()
	wsPath := filepath.Join(dir, "workspaces.json")

	s := OpenAt(wsPath)
	p, w, err := s.CreateProject("Alpha", rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if s.wsCache.valid {
		t.Fatal("CreateProject write should leave wsCache invalid")
	}

	got, err := s.Get(w.ID)
	if err != nil || got.ID != w.ID {
		t.Fatalf("Get failed: %+v %v", got, err)
	}
	if !s.wsCache.valid || !s.wsCache.stamp.exists {
		t.Fatalf("Get should populate wsCache: %+v", s.wsCache)
	}
	if !s.tgCache.valid || s.tgCache.stamp.exists {
		t.Fatalf("Get should cache absent task-groups.json: %+v", s.tgCache)
	}
	firstStamp := s.wsCache.stamp

	// Read-only queries hit the populated cache without disturbing its stamp.
	if name := s.ProjectName(w.ID); name != "Alpha" {
		t.Fatalf("ProjectName = %q, want Alpha", name)
	}
	if ok, err := s.ExistsReadOnly(w.ID); err != nil || !ok {
		t.Fatalf("ExistsReadOnly = %v, %v", ok, err)
	}
	if layout, err := s.ProjectLayout(); err != nil || len(layout.Groups) != 0 {
		t.Fatalf("ProjectLayout = %+v, %v", layout, err)
	}
	if ro, err := s.GetReadOnly(w.ID); err != nil || ro.ID != w.ID {
		t.Fatalf("GetReadOnly = %+v, %v", ro, err)
	}
	if gp, err := s.GetProject(p.ID); err != nil || gp.ID != p.ID {
		t.Fatalf("GetProject = %+v, %v", gp, err)
	}
	if ps, err := s.Projects(); err != nil || len(ps) != 1 || ps[0].ID != p.ID {
		t.Fatalf("Projects = %+v, %v", ps, err)
	}
	if list, _, err := s.ListWithRevision(); err != nil || len(list) != 1 || list[0].ID != w.ID {
		t.Fatalf("ListWithRevision = %+v, %v", list, err)
	}
	if !s.wsCache.valid || s.wsCache.stamp != firstStamp {
		t.Fatalf("cache stamp changed unexpectedly across read queries")
	}

	// Store.write invalidates wsCache.
	if _, err := s.SetNotify(w.ID, "all"); err != nil {
		t.Fatal(err)
	}
	if s.wsCache.valid {
		t.Fatal("SetNotify should invalidate wsCache")
	}
	got, err = s.Get(w.ID)
	if err != nil || got.Notify != "all" {
		t.Fatalf("Get after SetNotify: %+v %v", got, err)
	}
	if !s.wsCache.valid {
		t.Fatal("Get after write should repopulate wsCache")
	}

	// SetTaskOf invalidates tgCache and subsequent read caches existing task-groups.json.
	s.SetLinked(func(proj Project) []Root {
		return append(proj.Roots, Root{Path: wtDir, Kind: discover.KindWorktree, Worktree: "wt-1", Linked: rootDir})
	})
	if _, err := s.SetTaskOf(w.ID, wtDir, "manual-task"); err != nil {
		t.Fatal(err)
	}
	if s.tgCache.valid {
		t.Fatal("SetTaskOf should invalidate tgCache")
	}
	got, err = s.Get(w.ID)
	if err != nil || got.TaskOf[wtDir] != "manual-task" {
		t.Fatalf("Get after SetTaskOf: TaskOf=%v err=%v", got.TaskOf, err)
	}
	if !s.tgCache.valid || !s.tgCache.stamp.exists {
		t.Fatalf("tgCache should cache existing task-groups.json: %+v", s.tgCache)
	}
}

func TestStoreCacheInvalidationHooksAndChmod(t *testing.T) {
	dir := t.TempDir()
	rootDir := t.TempDir()
	wsPath := filepath.Join(dir, "workspaces.json")

	s := OpenAt(wsPath)
	_, w, err := s.CreateProject("Beta", rootDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	if !s.wsCache.valid || !s.tgCache.valid {
		t.Fatal("expected caches to be populated")
	}

	// LockText invalidates both caches after fn() while s.mu is held.
	if err := stateKind.WithTextLock(wsPath, func() error {
		raw, err := os.ReadFile(wsPath)
		if err != nil {
			return err
		}
		var f file
		if err := json.Unmarshal(raw, &f); err != nil {
			return err
		}
		f.Projects[0].Name = "Gamma"
		out, err := json.Marshal(f)
		if err != nil {
			return err
		}
		return os.WriteFile(wsPath, out, 0600)
	}); err != nil {
		t.Fatal(err)
	}
	if s.wsCache.valid || s.tgCache.valid {
		t.Fatal("LockText should invalidate wsCache and tgCache")
	}
	if name := s.ProjectName(w.ID); name != "Gamma" {
		t.Fatalf("ProjectName after LockText = %q, want Gamma", name)
	}

	// OnTextRewritten invalidates all open stores.
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	if !s.wsCache.valid || !s.tgCache.valid {
		t.Fatal("expected caches to be repopulated")
	}
	statefile.TextRewritten()
	if s.wsCache.valid || s.tgCache.valid {
		t.Fatal("TextRewritten should invalidate wsCache and tgCache")
	}

	// chmod changes mode/ctime, invalidating cached stamp.
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wsPath, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	if s.wsCache.stamp.mode.Perm() != 0640 {
		t.Fatalf("wsCache stamp mode = %o, want 0640", s.wsCache.stamp.mode.Perm())
	}

	if os.Geteuid() != 0 {
		t.Cleanup(func() { _ = os.Chmod(wsPath, 0600) })
		if err := os.Chmod(wsPath, 0000); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get(w.ID); err == nil {
			t.Fatal("Get succeeded on 0000 file; stale cache hit")
		}
		if s.wsCache.valid {
			t.Fatal("failed load should leave wsCache invalid")
		}
	}
}

func TestStoreCacheReadOnlyIsolation(t *testing.T) {
	// Case 1: legacy v3 file with an orphan workspace must not be cached by read-only
	// queries, so a subsequent mutating read still upgrades and quarantines it.
	dir := t.TempDir()
	rootDir := t.TempDir()
	wsPath := filepath.Join(dir, "workspaces.json")
	legacy := file{
		Version: 3,
		Projects: []Project{
			{ID: "p1", Name: "Legacy", Path: rootDir, Roots: []Root{{Path: rootDir, Kind: KindFolder}}},
		},
		Workspaces: []Workspace{
			{ID: "w1", ProjectID: "p1", Name: "main"},
			{ID: "orphan", ProjectID: "missing-proj", Name: "bad"},
		},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	s := OpenAt(wsPath)
	ro, err := s.GetReadOnly("w1")
	if err != nil || ro.ID != "w1" {
		t.Fatalf("GetReadOnly(w1) = %+v, %v", ro, err)
	}
	if s.wsCache.valid {
		t.Fatal("read-only load of v3/isolated file must not populate wsCache")
	}
	if exists, err := s.ExistsReadOnly("orphan"); err != nil || exists {
		t.Fatalf("ExistsReadOnly(orphan) = %v, %v; want false, nil", exists, err)
	}
	if s.wsCache.valid {
		t.Fatal("ExistsReadOnly on v3/isolated file must not populate wsCache")
	}

	// Now mutating Get upgrades to v5 and quarantines the orphan.
	got, err := s.Get("w1")
	if err != nil || got.ID != "w1" {
		t.Fatalf("Get(w1) = %+v, %v", got, err)
	}
	disk, err := os.ReadFile(wsPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved file
	if err := json.Unmarshal(disk, &saved); err != nil || saved.Version != stateKind.Current || len(saved.Workspaces) != 1 {
		t.Fatalf("mutating Get did not upgrade/quarantine: version=%d ws=%d err=%v", saved.Version, len(saved.Workspaces), err)
	}

	// Case 2: absent workspaces.json returns early in read-only queries even if task-groups.json is corrupt;
	// present workspaces.json with corrupt task-groups.json fails GetProjectReadOnly but allows ExistsReadOnly.
	dir2 := t.TempDir()
	wsPath2 := filepath.Join(dir2, "workspaces.json")
	tgPath2 := filepath.Join(dir2, "task-groups.json")
	if err := os.WriteFile(tgPath2, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	s2 := OpenAt(wsPath2)
	if _, err := s2.GetProjectReadOnly("p1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent workspaces.json GetProjectReadOnly = %v, want ErrNotFound", err)
	}
	if _, err := s2.GetReadOnly("w1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent workspaces.json GetReadOnly = %v, want ErrNotFound", err)
	}

	// Now create a valid v5 workspaces.json alongside corrupt task-groups.json.
	validV5, err := json.Marshal(file{
		Version:    stateKind.Current,
		Projects:   []Project{{ID: "p1", Name: "P1", Path: rootDir, Roots: []Root{{Path: rootDir, Kind: KindFolder}}}},
		Workspaces: []Workspace{{ID: "w1", ProjectID: "p1", Name: "W1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsPath2, validV5, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.GetProjectReadOnly("p1"); err == nil {
		t.Fatal("GetProjectReadOnly must refuse corrupt task-groups.json when workspaces.json exists")
	}
	if exists, err := s2.ExistsReadOnly("w1"); err != nil || !exists {
		t.Fatalf("ExistsReadOnly should ignore task-groups.json: %v, %v", exists, err)
	}
}

func TestStoreCacheConcurrentMutationIsolation(t *testing.T) {
	dir := t.TempDir()
	rootA := t.TempDir()
	rootB := t.TempDir()
	wtPath := t.TempDir()
	wsPath := filepath.Join(dir, "workspaces.json")
	tgPath := filepath.Join(dir, "task-groups.json")

	now := time.Now().UTC().Truncate(time.Second)
	doc := file{
		Version: stateKind.Current,
		Projects: []Project{
			{
				ID:               "p1",
				Name:             "ProjectOne",
				Path:             rootA,
				Roots:            []Root{{Path: rootA, Name: "rootA", Kind: KindFolder}},
				HiddenTasks:      []string{"old-task"},
				TaskRequirements: map[string]Requirement{"task-a": {Text: "spec", URL: "https://example.com/spec"}},
				TaskNonces:       map[string]string{"wt-1": "nonce-1"},
				ScanRoots:        []string{rootB},
				ExternalWorktrees: []ExternalWorktree{
					{Path: wtPath, Adopted: true},
				},
			},
		},
		Workspaces: []Workspace{
			{
				ID:        "w1",
				ProjectID: "p1",
				Name:      "WS1",
				Updated:   now,
				Focus:     []string{rootA},
				Links:     []Link{{ID: "l1", Kind: LinkDoc, Title: "Doc", URL: "https://example.com/doc"}},
				Consults: []Consultation{{
					ID:       "c1",
					Question: "why?",
					Created:  now,
					Targets: []ConsultTarget{{
						Run:    "r1",
						Name:   "agent",
						Engine: "codex",
						Replies: []ConsultReply{{
							ID:      "rep1",
							Status:  ConsultAnswered,
							Answer:  "original-answer",
							Created: now,
							Updated: now,
						}},
					}},
				}},
			},
			{
				ID:        "w2",
				ProjectID: "p1",
				Name:      "WS2",
				Updated:   now,
				Focus:     []string{rootA},
			},
		},
		Groups:           []ProjectGroup{{ID: "g1", Name: "Group1", ProjectIDs: []string{"p1"}}},
		PinnedProjects:   []string{"p1"},
		PinnedWorkspaces: []string{"w1"},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	tgRaw, err := json.Marshal(taskGroupsFile{Version: 1, Projects: taskGroups{"p1": {wtPath: "grouped"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tgPath, tgRaw, 0600); err != nil {
		t.Fatal(err)
	}

	s := OpenAt(wsPath)
	s.SetLinked(func(p Project) []Root {
		// Deliberately append to p.Roots to verify Roots is clipped [:len:len].
		return append(p.Roots, Root{Path: wtPath, Kind: discover.KindWorktree, Worktree: "wt-1", Linked: rootA})
	})

	// Prime cache.
	if _, err := s.Get("w1"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				w, err := s.Get("w1")
				if err != nil {
					t.Errorf("Get: %v", err)
					return
				}
				w.Focus[0] = "mutated"
				w.Links[0].Title = "mutated"
				w.Consults[0].Targets[0].Replies[0].Answer = "mutated"
				w.Roots[0].Name = "mutated"
				w.HiddenTasks[0] = "mutated"
				w.TaskRequirements["task-a"] = Requirement{Text: "mutated"}
				w.TaskOf[wtPath] = "mutated"
				w.TaskNonces["wt-1"] = "mutated"

				list, _, err := s.ListReadOnlyWithRevision()
				if err != nil || len(list) != 2 {
					t.Errorf("ListReadOnlyWithRevision: %d %v", len(list), err)
					return
				}
				list[0].Focus[0] = "mutated-list"
				list[0].Roots[0].Name = "mutated-list"

				p, err := s.GetProject("p1")
				if err != nil {
					t.Errorf("GetProject: %v", err)
					return
				}
				p.Roots[0].Name = "mutated-proj"
				p.HiddenTasks[0] = "mutated-proj"
				p.TaskRequirements["task-a"] = Requirement{Text: "mutated-proj"}
				p.TaskNonces["wt-1"] = "mutated-proj"
				p.ScanRoots[0] = "mutated-proj"
				p.ExternalWorktrees[0].Path = "mutated-proj"

				layout, err := s.ProjectLayout()
				if err != nil {
					t.Errorf("ProjectLayout: %v", err)
					return
				}
				layout.Groups[0].ProjectIDs[0] = "mutated"
				layout.PinnedProjects[0] = "mutated"
				layout.PinnedWorkspaces[0] = "mutated"
			}
		}()
	}
	wg.Wait()

	// Verify cached values remain pristine.
	w, err := s.Get("w1")
	if err != nil {
		t.Fatal(err)
	}
	if w.Focus[0] != rootA ||
		w.Links[0].Title != "Doc" ||
		w.Consults[0].Targets[0].Replies[0].Answer != "original-answer" ||
		w.HiddenTasks[0] != "old-task" ||
		w.TaskRequirements["task-a"].Text != "spec" ||
		w.TaskOf[wtPath] != "grouped" ||
		w.TaskNonces["wt-1"] != "nonce-1" {
		t.Fatalf("workspace cache mutated by caller: %+v", w)
	}
	p, err := s.GetProject("p1")
	if err != nil {
		t.Fatal(err)
	}
	if p.ScanRoots[0] != rootB || p.ExternalWorktrees[0].Path != wtPath {
		t.Fatalf("project cache mutated by caller: %+v", p)
	}
	layout, err := s.ProjectLayout()
	if err != nil {
		t.Fatal(err)
	}
	if layout.Groups[0].ProjectIDs[0] != "p1" || layout.PinnedProjects[0] != "p1" || layout.PinnedWorkspaces[0] != "w1" {
		t.Fatalf("layout cache mutated by caller: %+v", layout)
	}
}

func TestDeleteProjectWriteFailurePreservesPinnedProjectsCache(t *testing.T) {
	// 1. cloneFileRaw must deep-copy PinnedProjects.
	orig := file{
		PinnedProjects:   []string{"p1", "p2"},
		PinnedWorkspaces: []string{"w1"},
	}
	cloned := cloneFileRaw(orig)
	cloned.PinnedProjects[0] = "mutated"
	if orig.PinnedProjects[0] != "p1" {
		t.Fatalf("cloneFileRaw aliased PinnedProjects: orig=%v", orig.PinnedProjects)
	}

	// 2. unpinID must allocate a fresh slice instead of mutating its input backing array.
	in := []string{"p1", "p2", "p3"}
	out := unpinID(in, "p1")
	if len(out) != 2 || out[0] != "p2" || out[1] != "p3" {
		t.Fatalf("unpinID = %v, want [p2 p3]", out)
	}
	if in[0] != "p1" || in[1] != "p2" || in[2] != "p3" {
		t.Fatalf("unpinID mutated input slice in place: %v", in)
	}
	sole := []string{"only"}
	if got := unpinID(sole, "only"); got != nil || sole[0] != "only" {
		t.Fatalf("unpinID sole: got=%v sole=%v", got, sole)
	}

	// 3. Failed DeleteProject write must not corrupt cached PinnedProjects.
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root1 := t.TempDir()
	root2 := t.TempDir()
	s := OpenAt(filepath.Join(stateDir, "workspaces.json"))
	p1, w1, err := s.CreateProject("P1", root1)
	if err != nil {
		t.Fatal(err)
	}
	p2, _, err := s.CreateProject("P2", root2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(w1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetProjectPinned(p1.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetProjectPinned(p2.ID, true, ""); err != nil {
		t.Fatal(err)
	}
	layout, err := s.ProjectLayout()
	if err != nil {
		t.Fatal(err)
	}
	if len(layout.PinnedProjects) != 2 || layout.PinnedProjects[0] != p1.ID || layout.PinnedProjects[1] != p2.ID {
		t.Fatalf("initial PinnedProjects = %v, want [%s %s]", layout.PinnedProjects, p1.ID, p2.ID)
	}
	if !s.wsCache.valid {
		t.Fatal("expected ProjectLayout to populate wsCache")
	}

	if os.Geteuid() == 0 {
		t.Skip("chmod 0500 does not block root writes")
	}
	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

	if err := s.DeleteProject(p1.ID); err == nil {
		t.Fatal("DeleteProject into read-only state dir unexpectedly succeeded")
	}
	// Subsequent ProjectLayout hits wsCache and must still see [p1, p2].
	after, err := s.ProjectLayout()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.PinnedProjects) != 2 || after.PinnedProjects[0] != p1.ID || after.PinnedProjects[1] != p2.ID {
		t.Fatalf("PinnedProjects corrupted after failed DeleteProject: got %v, want [%s %s]", after.PinnedProjects, p1.ID, p2.ID)
	}
}

type countingErrContext struct {
	context.Context
	checks atomic.Int64
}

func (c *countingErrContext) Err() error {
	c.checks.Add(1)
	return c.Context.Err()
}

func TestResolveContextLazyMatchingRoot(t *testing.T) {
	base := t.TempDir()
	firstRoot := filepath.Join(base, "r0")
	if err := os.Mkdir(firstRoot, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(firstRoot, "file.txt")
	if err := os.WriteFile(target, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}

	roots := []Root{{Path: firstRoot}}
	for i := 1; i <= 40; i++ {
		dir := filepath.Join(base, "extra", string(rune('a'+(i%26))), filepath.Base(t.TempDir()))
		roots = append(roots, Root{Path: dir})
	}
	lastRoot := filepath.Join(base, "last")
	if err := os.Mkdir(lastRoot, 0700); err != nil {
		t.Fatal(err)
	}
	lastTarget := filepath.Join(lastRoot, "last.txt")
	if err := os.WriteFile(lastTarget, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	roots = append(roots, Root{Path: lastRoot})
	w := Workspace{Roots: roots}

	// Both root 0 and root 41 resolve in O(1) via clean-prefix hint-then-verify,
	// avoiding the O(R) full scan needed only when no root matches.
	ctxFirst := &countingErrContext{Context: context.Background()}
	res, err := w.ResolveContext(ctxFirst, target)
	if err != nil || res.Root == "" {
		t.Fatalf("ResolveContext(first) = %+v, %v", res, err)
	}
	ctxLast := &countingErrContext{Context: context.Background()}
	resLast, err := w.ResolveContext(ctxLast, lastTarget)
	if err != nil || resLast.Root == "" {
		t.Fatalf("ResolveContext(last) = %+v, %v", resLast, err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("no"), 0600); err != nil {
		t.Fatal(err)
	}
	ctxOutside := &countingErrContext{Context: context.Background()}
	if _, err := w.ResolveContext(ctxOutside, outside); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ResolveContext(outside) = %v, want ErrForbidden", err)
	}
	if ctxFirst.checks.Load() >= ctxOutside.checks.Load()/2 || ctxLast.checks.Load() >= ctxOutside.checks.Load()/2 {
		t.Fatalf("expected O(1) hint-then-verify root resolution: firstChecks=%d lastChecks=%d outsideChecks=%d",
			ctxFirst.checks.Load(), ctxLast.checks.Load(), ctxOutside.checks.Load())
	}

	// Missing files under both root 0 and root 41 also resolve in O(1).
	ctxMissingFirst := &countingErrContext{Context: context.Background()}
	if _, err := w.ResolveContext(ctxMissingFirst, filepath.Join(firstRoot, "missing.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing under first root = %v, want os.ErrNotExist", err)
	}
	ctxMissingLast := &countingErrContext{Context: context.Background()}
	if _, err := w.ResolveContext(ctxMissingLast, filepath.Join(lastRoot, "missing.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing under last root = %v, want os.ErrNotExist", err)
	}
	if ctxMissingFirst.checks.Load() >= ctxOutside.checks.Load()/2 || ctxMissingLast.checks.Load() >= ctxOutside.checks.Load()/2 {
		t.Fatalf("expected O(1) missing-root resolution: firstChecks=%d lastChecks=%d outsideChecks=%d",
			ctxMissingFirst.checks.Load(), ctxMissingLast.checks.Load(), ctxOutside.checks.Load())
	}

	// Deleted root must NOT match lexically.
	deleted := filepath.Join(base, "deleted-root")
	wDeleted := Workspace{Roots: []Root{{Path: deleted}}}
	if _, err := wDeleted.ResolveContext(context.Background(), filepath.Join(deleted, "child")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("deleted root matched lexically: %v, want ErrForbidden", err)
	}

	// Pre-canceled context returns context.Canceled immediately.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.ResolveContext(canceled, target); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ResolveContext = %v, want context.Canceled", err)
	}
}

func TestResolveSymlinkRepointInvalidatesHintAndBlocksEscape(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "dirA")
	dirB := filepath.Join(base, "dirB")
	for _, d := range []string{dirA, dirB} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	fileA := filepath.Join(dirA, "a.txt")
	fileB := filepath.Join(dirB, "b.txt")
	if err := os.WriteFile(fileA, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("b"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "root-link")
	if err := os.Symlink(dirA, alias); err != nil {
		t.Fatal(err)
	}
	w := Workspace{Roots: []Root{{Path: alias}}}

	// Warm the root hint pointing alias -> dirA.
	if res, err := w.Resolve(fileA); err != nil || res.Root == "" {
		t.Fatalf("initial resolve(fileA): %+v %v", res, err)
	}
	if _, err := w.Resolve(fileB); !errors.Is(err, ErrForbidden) {
		t.Fatalf("initial resolve(fileB) = %v, want ErrForbidden", err)
	}

	// Atomically repoint alias -> dirB.
	tmpLink := filepath.Join(base, "root-link-tmp")
	if err := os.Symlink(dirB, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, alias); err != nil {
		t.Fatal(err)
	}

	// Stale hint must NEVER admit old dirA, and fallback must immediately find dirB.
	if _, err := w.Resolve(fileA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("after repoint resolve(fileA) = %v, want ErrForbidden", err)
	}
	if res, err := w.Resolve(fileB); err != nil || res.Root == "" {
		t.Fatalf("after repoint resolve(fileB) = %+v %v", res, err)
	}
}

func TestStoreConcurrentReadsAndWritesRaceFree(t *testing.T) {
	base := t.TempDir()
	root1 := filepath.Join(base, "r1")
	root2 := filepath.Join(base, "r2")
	for _, r := range []string{root1, root2} {
		if err := os.Mkdir(r, 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	p, w, err := s.CreateProject("concurrent", root1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoot(p.ID, root2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				if _, err := s.Get(w.ID); err != nil {
					errs <- err
					return
				}
				if _, _, err := s.ListWithRevision(); err != nil {
					errs <- err
					return
				}
				if _, err := s.GetProject(p.ID); err != nil {
					errs <- err
					return
				}
				if _, err := s.Projects(); err != nil {
					errs <- err
					return
				}
				_ = s.ProjectName(w.ID)
				_, _ = s.ExistsReadOnly(w.ID)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 10 {
			name := fmt.Sprintf("ws-%d", i)
			if _, err := s.Update(w.ID, &name, nil); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func BenchmarkStoreGetAndResolve200Roots(b *testing.B) {
	base := b.TempDir()
	roots := make([]string, 200)
	for i := range roots {
		roots[i] = filepath.Join(base, fmt.Sprintf("repo-%03d", i))
		if err := os.Mkdir(roots[i], 0700); err != nil {
			b.Fatal(err)
		}
	}
	target := filepath.Join(roots[199], "main.go")
	if err := os.WriteFile(target, []byte("package main\n"), 0600); err != nil {
		b.Fatal(err)
	}
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	p, w, err := s.CreateProject("bench", roots[0])
	if err != nil {
		b.Fatal(err)
	}
	if _, _, err := s.AddProjectRoots(p.ID, roots[1:]); err != nil {
		b.Fatal(err)
	}
	ws, err := s.Get(w.ID)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("StoreGet", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := s.Get(w.ID); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("WorkspaceResolve", func(b *testing.B) {
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := ws.Resolve(target); err != nil {
				b.Fatal(err)
			}
		}
	})
}
